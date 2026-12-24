package quickjs

import (
	"context"
	"errors"
	"sync"
	"testing"
)

// onceCtx is a context of no kind of Go's own, which ends where its done
// is closed and counts its Done() calls.
type onceCtx struct {
	context.Context
	mu    sync.Mutex
	done  chan struct{}
	dones int
}

func (c *onceCtx) Done() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dones++
	return c.done
}

func (c *onceCtx) Err() error {
	select {
	case <-c.done:
		return context.Canceled
	default:
		return nil
	}
}

func (c *onceCtx) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dones
}

// AfterFunc makes onceCtx one that takes a callback of its own, as
// context.AfterFunc asks of a context of no kind of Go's own before it
// starts a goroutine to wait on it: so every ask of its Done() is made
// before AfterFunc and its stop return. It never calls f back.
func (c *onceCtx) AfterFunc(f func()) (stop func() bool) { return func() bool { return true } }

// afterFuncAsks is how many times context.AfterFunc and its stop ask a
// fresh onceCtx, ended or not, for its Done().
func afterFuncAsks(ended bool) int {
	c := &onceCtx{Context: context.Background(), done: make(chan struct{})}
	if ended {
		close(c.done)
	}
	stop := context.AfterFunc(c, func() {})
	stop()
	return c.count()
}

// TestEvalContextAsksDoneOnce runs a script under a context of no kind of
// Go's own, with the JIT and without, to its end and with its context
// ended: its Done() is asked once by the engine, where it installs it, and
// by the stop watcher what context.AfterFunc and its stop ask of such a
// context, counted apart (afterFuncAsks); a build with the race detector
// watches nothing.
func TestEvalContextAsksDoneOnce(t *testing.T) {
	t.Parallel()
	live, ended := afterFuncAsks(false), afterFuncAsks(true)
	if raceBuild {
		live, ended = 0, 0
	}
	for _, jit := range []bool{false, true} {
		var opts []Option
		if jit {
			opts = append(opts, WithJIT())
		}
		rt := New(opts...)
		defer rt.Close()
		c := &onceCtx{Context: context.Background(), done: make(chan struct{})}
		v, err := rt.EvalContext(c, "let s = 0; for (let i = 0; i < 3000000; i++) s = (s + i) | 0; '' + s")
		if err != nil || v.String() != "-1127226208" {
			t.Fatalf("jit %v: %v %v, want the script's end", jit, v, err)
		}
		if n := c.count(); n != 1+live {
			t.Errorf("jit %v: a run to its end asked Done() %d times, want once by the engine and %d by the watcher", jit, n, live)
		}
		c = &onceCtx{Context: context.Background(), done: make(chan struct{})}
		close(c.done)
		if _, err := rt.EvalContext(c, "for (;;) {}"); !errors.Is(err, context.Canceled) {
			t.Fatalf("jit %v: %v, want context.Canceled", jit, err)
		}
		if n := c.count(); n != 1+ended {
			t.Errorf("jit %v: a run its context had ended asked Done() %d times, want once by the engine and %d by the watcher", jit, n, ended)
		}
	}
}

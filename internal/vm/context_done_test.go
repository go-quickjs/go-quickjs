package vm

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// countingCtx is a context whose Done() gives first at its first call and
// later after, and which counts its Done() and Err() calls.
type countingCtx struct {
	context.Context
	mu           sync.Mutex
	first, later chan struct{}
	err          error
	dones, errs  int
}

func (c *countingCtx) Done() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dones++
	if c.dones == 1 {
		return c.first
	}
	return c.later
}

func (c *countingCtx) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.errs++
	return c.err
}

func (c *countingCtx) counts() (dones, errs int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dones, c.errs
}

// contextModes are the ways a runtime runs a program: the Go table, the
// native handlers and, where it is built, the JIT.
func contextModes() []struct {
	name string
	cfg  Config
} {
	modes := []struct {
		name string
		cfg  Config
	}{{"go table", Config{}.withNative(false)}, {"native", Config{}.withNative(true)}}
	if jitBuilt {
		modes = append(modes, struct {
			name string
			cfg  Config
		}{"jit", Config{JIT: true}.withNative(true)})
	}
	return modes
}

// TestContextDoneAskedOnce pins what a host sees of SetContext asking its
// context's Done() once, where it installs it, and its Err() once after
// that has closed: a context whose Done() gives another channel later is
// checked on the first; one whose Done() is nil is never checked; one
// already done stops the program at its first check; and the error is the
// context's Err(), its cause the host's to read.
func TestContextDoneAskedOnce(t *testing.T) {
	t.Parallel()
	const bounded = "let s = 0; for (let i = 0; i < 3000000; i++) s = (s + i) | 0; '' + s"
	const forever = "for (;;) {}"
	for _, m := range contextModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			run := func(ctx context.Context, src string) (string, error) {
				r := newTestRuntime(t, m.cfg)
				defer r.Close()
				r.SetContext(ctx)
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					return "", err
				}
				return r.strGo(v.String()), nil
			}
			// Another channel later, closed: the first, open, is what the
			// program is checked on, and it runs to its end.
			c := &countingCtx{Context: context.Background(), first: make(chan struct{}), later: make(chan struct{})}
			close(c.later)
			if v, err := run(c, bounded); err != nil || v != "-1127226208" {
				t.Errorf("Done() closed at its later calls: %v %v, want the program's end", v, err)
			}
			if d, e := c.counts(); d != 1 || e != 0 {
				t.Errorf("Done() closed at its later calls: Done() asked %d times, Err() %d; want 1 and 0", d, e)
			}
			// A long BigInt operation asks whether it can be stopped, and not
			// the context for that.
			c = &countingCtx{Context: context.Background(), first: make(chan struct{}), later: make(chan struct{})}
			if v, err := run(c, "'' + (7n ** 100000n * 3n ** 200000n) % 1000003n"); err != nil || v == "" {
				t.Errorf("a long BigInt operation: %v %v", v, err)
			}
			if d, e := c.counts(); d != 1 || e != 0 {
				t.Errorf("a long BigInt operation: Done() asked %d times, Err() %d; want 1 and 0", d, e)
			}
			// The first closed: the program stops at its first check, with
			// Err(), asked once.
			c = &countingCtx{Context: context.Background(), first: make(chan struct{}), later: make(chan struct{}), err: context.Canceled}
			close(c.first)
			if _, err := run(c, forever); !errors.Is(err, context.Canceled) {
				t.Errorf("Done() closed: %v, want context.Canceled", err)
			}
			if d, e := c.counts(); d != 1 || e != 1 {
				t.Errorf("Done() closed: Done() asked %d times, Err() %d; want 1 and 1", d, e)
			}
			// A nil Done(): never checked, the program runs to its end.
			c = &countingCtx{Context: context.Background()}
			if v, err := run(c, bounded); err != nil || v != "-1127226208" {
				t.Errorf("nil Done(): %v %v, want the program's end", v, err)
			}
			if d, e := c.counts(); d != 1 || e != 0 {
				t.Errorf("nil Done(): Done() asked %d times, Err() %d; want 1 and 0", d, e)
			}
			// Already ended, with a cause: the error is Err()'s, the cause
			// the host's.
			why := errors.New("the host's reason")
			ctx, cancel := context.WithCancelCause(context.Background())
			cancel(why)
			if _, err := run(ctx, forever); !errors.Is(err, context.Canceled) || errors.Is(err, why) {
				t.Errorf("a context already ended with a cause: %v, want context.Canceled", err)
			}
			if context.Cause(ctx) != why {
				t.Errorf("the cause: %v", context.Cause(ctx))
			}
		})
	}
}

// TestContextEndsWhileRunning ends the context of each of the programs
// whose work is checked apart from the interpreter's polls -- a loop, a
// BigInt's long arithmetic, a RegExp's backtracking, an array's search --
// while it runs, in each mode: each stops with the context's error.
func TestContextEndsWhileRunning(t *testing.T) {
	t.Parallel()
	programs := map[string]string{
		"poll":   "let s = 0; for (;;) s = (s + 1) | 0",
		"bigint": "let x = 7n ** 3000000n; for (;;) x = x * x % (10n ** 600000n)",
		"regexp": "const s = 'a'.repeat(40) + '!'; for (;;) /^(a+)+$/.test(s)",
		"search": "const a = new Array(1 << 22).fill(1); for (;;) a.indexOf(2)",
	}
	for _, m := range contextModes() {
		for name, src := range programs {
			t.Run(m.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, m.cfg)
				defer r.Close()
				ctx, cancel := context.WithCancel(context.Background())
				r.SetContext(ctx)
				timer := time.AfterFunc(50*time.Millisecond, cancel)
				defer timer.Stop()
				if _, err := r.Run(compileForTest(t, src)); !errors.Is(err, context.Canceled) {
					t.Errorf("%v, want context.Canceled", err)
				}
			})
		}
	}
}

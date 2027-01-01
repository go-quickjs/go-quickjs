package quickjs

import (
	"errors"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// idleLook has the looks at rt as an idle runtime be made where the test says: each
// call of what it returns is one, on another goroutine, which it waits for. A look
// collects, however little was allocated.
func idleLook(rt *Runtime) (look func() (again bool)) {
	next := make(chan func(), 1)
	rt.rt.IdleClock(func(_ time.Duration, f func()) { next <- f }, true)
	return func() bool {
		select {
		case f := <-next:
			done := make(chan struct{})
			go func() { defer close(done); f() }()
			<-done
			return true
		default:
			return false
		}
	}
}

// A panic of a collection that a timer makes is told to the host's next call, whichever
// that is, on the host's goroutine, and leaves the runtime as one within a call does. It
// ends no other runtime, and not the process.
func TestIdlePanicIsTheHosts(t *testing.T) {
	t.Parallel()
	const fault = "a fault of the collector's"
	other := New()
	t.Cleanup(func() { other.Close() })
	var others sync.Mutex // the cases take turns at it
	broken := func(t *testing.T, opts ...Option) (*Runtime, Value) {
		rt := New(opts...)
		o, err := rt.Eval("({ x: 1 })")
		if err != nil {
			t.Fatal(err)
		}
		look := idleLook(rt)
		rt.rt.Heap().RegisterWeakSweeper(func(bool, func(heap.Ref) bool) { panic(fault) })
		if !look() {
			t.Fatal("no look was asked for")
		}
		if look() {
			t.Error("a runtime whose collection panicked is looked at again")
		}
		select {
		case <-rt.rt.HostJobsReady():
		default:
			t.Error("a loop that waits is not woken")
		}
		others.Lock()
		defer others.Unlock()
		if v, err := other.Eval("[1, 2].join()"); err != nil || v.String() != "1,2" {
			t.Errorf("another runtime gives %v, %v", v, err)
		}
		return rt, o
	}
	panics := func(f func()) (p any) {
		defer func() { p = recover() }()
		f()
		return nil
	}
	internal := func(err error) bool {
		// The stack is the collection's.
		return errors.Is(err, ErrInternal) && strings.Contains(err.Error(), fault) && strings.Contains(err.Error(), "collectIdle")
	}
	for name, first := range map[string]func(t *testing.T, rt *Runtime, o Value) bool{
		"a script":       func(t *testing.T, rt *Runtime, o Value) bool { _, err := rt.Eval("1"); return internal(err) },
		"RunJobs":        func(t *testing.T, rt *Runtime, o Value) bool { return internal(rt.RunJobs()) },
		"RunJobsContext": func(t *testing.T, rt *Runtime, o Value) bool { return internal(rt.RunJobsContext(t.Context())) },
		"a module":       func(t *testing.T, rt *Runtime, o Value) bool { _, err := rt.EvalModule("m", "1"); return internal(err) },
		"RequireModule": func(t *testing.T, rt *Runtime, o Value) bool {
			_, err := rt.RequireModule("m", "n")
			return internal(err)
		},
		"a program": func(t *testing.T, rt *Runtime, o Value) bool {
			p, err := Compile("p", "1")
			if err != nil {
				t.Error(err)
				return false
			}
			_, err = rt.RunProgram(p)
			return internal(err)
		},
		"Try": func(t *testing.T, rt *Runtime, o Value) bool {
			return internal(rt.Try(func() error { rt.NewObject(); return nil }))
		},
		"a method that enters":   func(t *testing.T, rt *Runtime, o Value) bool { return panics(func() { o.Get("x") }) == any(fault) },
		"a method that does not": func(t *testing.T, rt *Runtime, o Value) bool { return panics(func() { rt.Global() }) == any(fault) },
		"Close":                  func(t *testing.T, rt *Runtime, o Value) bool { return rt.Close() == nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, opts := range [][]Option{nil, {WithJIT()}} {
				rt, o := broken(t, opts...)
				closed := 0
				rt.OnClose(func() { closed++ })
				if !first(t, rt, o) {
					t.Error("the first call after it does not have the panic")
				}
				if rt.Context().Err() == nil {
					t.Error("the runtime's context goes on")
				}
				if _, err := rt.Eval("1"); !errors.Is(err, ErrClosed) {
					t.Errorf("a script later gives %v, want %v", err, ErrClosed)
				}
				if err := rt.Close(); err != nil || closed != 1 {
					t.Errorf("Close: %v; its hook ran %d times", err, closed)
				}
			}
		})
	}
}

// Where the heap has no memory left as a timer collects, the runtime is closed, and
// nothing panics.
func TestIdleOutOfMemory(t *testing.T) {
	t.Parallel()
	for name, first := range map[string]func(t *testing.T, rt *Runtime, o Value){
		"a script": func(t *testing.T, rt *Runtime, o Value) {
			if _, err := rt.Eval("1"); !errors.Is(err, ErrClosed) {
				t.Errorf("a script gives %v, want %v", err, ErrClosed)
			}
		},
		"a method that enters": func(t *testing.T, rt *Runtime, o Value) {
			if _, err := o.Get("x"); !errors.Is(err, ErrClosed) {
				t.Errorf("Value.Get gives %v, want %v", err, ErrClosed)
			}
		},
		"a method that does not": func(t *testing.T, rt *Runtime, o Value) { rt.Global() },
		"Close":                  func(t *testing.T, rt *Runtime, o Value) {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := New(func(c *config) { c.heapHooks = &heap.ReserveHooks{MaxCageBytes: 64 << 20} })
			o, err := rt.Eval("({ x: 1 })")
			if err != nil {
				t.Fatal(err)
			}
			look := idleLook(rt)
			h := rt.rt.Heap()
			h.RegisterWeakSweeper(func(bool, func(heap.Ref) bool) {
				for {
					if _, err := h.AllocValueArray(heap.KindValueArray, 1<<17); err != nil {
						panic(err)
					}
				}
			})
			if !look() || look() {
				t.Fatal("not looked at once and no more")
			}
			if !h.Exhausted() {
				t.Fatal("the heap has memory left")
			}
			first(t, rt, o)
			if err := rt.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
			if _, err := rt.Eval("1"); !errors.Is(err, ErrClosed) {
				t.Errorf("a script after Close gives %v", err)
			}
		})
	}
}

// Close has the runtime to itself from its beginning: a collection's last step that is
// under way ends first. It would else find a sequence of the host's dropped once the
// runtime's jobs are closed, and run the sequence's end itself, on its goroutine.
func TestCloseWaitsForACollection(t *testing.T) {
	t.Parallel()
	for range 20 {
		if closeWaits(t) {
			return
		}
	}
	t.Error("each script had its garbage collected before it was dropped at rest")
}

func closeWaits(t *testing.T) bool {
	rt := New()
	const end = "the end of the host's sequence" // a panic of which comes to who ends it
	seq := iter.Seq[int](func(yield func(int) bool) {
		defer func() { panic(end) }()
		for i := 0; yield(i); i++ {
		}
	})
	if err := rt.Set("seq", seq); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval("(function () { const it = seq[Symbol.iterator](); it.next() })(); seq = null"); err != nil {
		return false // it ended there: a collection of the script's found it
	}
	told := make(chan struct{})
	rt.StartAsyncWork().Post(func(error) { close(told) }) // runs as the runtime's jobs are closed
	look := idleLook(rt)
	h := rt.rt.Heap()
	roots, collecting := h.TraceRoots, make(chan struct{})
	h.TraceRoots = func(v *heap.Visitor) {
		if collecting != nil {
			close(collecting)
			collecting = nil
			select {
			case <-told:
				t.Error("the runtime's jobs were closed while it was collected")
			case <-time.After(50 * time.Millisecond):
			}
		}
		roots(v)
	}
	begun, done := collecting, make(chan struct{})
	go func() { defer close(done); look() }()
	<-begun
	func() {
		defer func() {
			if p := recover(); p != any(end) {
				t.Errorf("Close ends with %v, want the panic of the sequence's end", p)
			}
		}()
		rt.Close()
	}()
	<-done
	if !rt.rt.HeapClosed() {
		t.Error("Close has not let go of the heap")
	}
	return true
}

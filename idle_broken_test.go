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
// collects, however little was allocated. One that is asked for at once is left out: it
// comes by what the process's other tests allocate (TestSettledByTheTurns).
func idleLook(rt *Runtime) (look func() (again bool)) {
	next := make(chan func(), 1)
	rt.rt.IdleClock(func(d time.Duration, f func()) {
		if d != 0 {
			next <- f
		}
	}, true)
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

// sweeper has each collection of rt's call f.
func sweeper(rt *Runtime, f func()) {
	rt.rt.BeginUse()
	defer rt.rt.EndUse()
	rt.rt.Heap().RegisterWeakSweeper(func(bool, func(heap.Ref) bool) { f() })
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
		o, err := rt.Eval("({ x: 1, get g() { return 1 } })")
		if err != nil {
			t.Fatal(err)
		}
		look := idleLook(rt)
		sweeper(rt, func() { panic(fault) })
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
		"a read of a getter":     func(t *testing.T, rt *Runtime, o Value) bool { return panics(func() { o.Get("g") }) == any(fault) },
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
			sweeper(rt, func() {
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

// A function of Try's that panics between its calls into the runtime has it closed by who
// has it: a collection of the runtime left alone comes to its step's end first, none
// begins meanwhile, and the panic of one that has ended by one is the first, which Try
// returns, with fn's own named after it.
func TestTryPanicBesideACollection(t *testing.T) {
	t.Parallel()
	const fault = "a fault of the collector's"
	// ends has rt end by fn's panic under Try, whose error is to begin with first, and to
	// name that panic after it if then is set.
	ends := func(t *testing.T, rt *Runtime, first string, then bool, fn func()) {
		t.Helper()
		err := rt.Try(func() error { fn(); panic("mine") })
		if !errors.Is(err, ErrInternal) || !strings.HasPrefix(err.Error(), ErrInternal.Error()+": "+first+"\n") || strings.HasSuffix(err.Error(), "\nthen a panic of: mine") != then {
			t.Errorf("Try gives %v, want ErrInternal of %q, and \"mine\" after it: %v", err, first, then)
		}
		if _, err := rt.Eval("1"); !errors.Is(err, ErrClosed) {
			t.Errorf("a script after it gives %v, want ErrClosed", err)
		}
		if err := rt.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}
	t.Run("begun before", func(t *testing.T) {
		t.Parallel()
		rt := New()
		look, h := idleLook(rt), rt.rt.Heap()
		roots, begun, done := h.TraceRoots, make(chan struct{}), make(chan struct{})
		h.TraceRoots = func(v *heap.Visitor) {
			select {
			case <-begun:
			default:
				close(begun)
				select {
				case <-rt.Context().Done():
					t.Error("the runtime was closed while it was collected")
				case <-time.After(50 * time.Millisecond):
				}
			}
			roots(v)
		}
		ends(t, rt, "mine", false, func() {
			go func() { defer close(done); look() }()
			<-begun
		})
		<-done
	})
	t.Run("due meanwhile", func(t *testing.T) {
		t.Parallel()
		rt := New()
		told := false
		rt.StartAsyncWork().Post(func(error) { // runs as the runtime's jobs are closed
			if told = true; !rt.rt.InUse() {
				t.Error("nobody has the runtime while it is closed")
			}
		})
		ends(t, rt, "mine", false, func() {})
		if !told {
			t.Error("the runtime's jobs were not closed")
		}
	})
	t.Run("broken before", func(t *testing.T) {
		t.Parallel()
		rt := New()
		look := idleLook(rt)
		sweeper(rt, func() { panic(fault) })
		ends(t, rt, fault, true, func() { look() })
	})
	t.Run("within a call", func(t *testing.T) {
		t.Parallel()
		rt := New()
		var look func() bool
		ran := false
		rt.Set("f", func() {
			if !look() {
				t.Error("no look was due")
			}
			// Each Try has the runtime as the function has it, waits for nobody and leaves
			// it to the function. The panic goes on to who called the script.
			defer func() {
				if ran = true; !rt.rt.InUse() {
					t.Error("the function has the runtime no more")
				}
			}()
			rt.Try(func() error {
				return rt.Try(func() error { panic("mine") })
			})
		})
		look = idleLook(rt) // one is due
		_, err := rt.Eval("f()")
		if !ran || !errors.Is(err, ErrInternal) || !strings.HasPrefix(err.Error(), ErrInternal.Error()+": mine\n") {
			t.Errorf("the script gives %v, want ErrInternal of \"mine\"", err)
		}
		if err := rt.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
}

package quickjs_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"math/bits"
	"os"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// fillHeap has a runtime's heap hold more than a closed heap may whose
// addresses are kept for the next one (512 KB), so that its mapping goes.
const fillHeap = `var filled = []; for (let i = 0; i < 4e4; i++) filled[i] = {i}; 0`

// mappedAt reports whether the process has memory mapped at addr, where the
// system says so (Linux).
func mappedAt(t *testing.T, addr uintptr) bool {
	t.Helper()
	f, err := os.Open("/proc/self/maps")
	if err != nil {
		return false
	}
	defer f.Close()
	for s := bufio.NewScanner(f); s.Scan(); {
		var from, to uintptr
		if _, err := fmt.Sscanf(s.Text(), "%x-%x", &from, &to); err != nil {
			t.Fatalf("%q: %v", s.Text(), err)
		}
		if from <= addr && addr < to {
			return true
		}
	}
	return false
}

// residentIn is how many KB of the process's memory lie in the size bytes at base, where the
// system says so (Linux).
func residentIn(t *testing.T, base uintptr, size uint64) (kb int) {
	t.Helper()
	f, err := os.Open("/proc/self/smaps")
	if err != nil {
		return 0
	}
	defer f.Close()
	in := false
	for s := bufio.NewScanner(f); s.Scan(); {
		var from, to uintptr
		var n int
		if _, err := fmt.Sscanf(s.Text(), "%x-%x ", &from, &to); err == nil {
			in = from < base+uintptr(size) && base < to
		} else if _, err := fmt.Sscanf(s.Text(), "Rss: %d kB", &n); err == nil && in {
			kb += n
		}
	}
	return kb
}

// unmappedAfter has Go's collector run until the process has nothing mapped at addr, and
// is after how many cycles at most that was, or 0 where twelve did not do.
func unmappedAfter(t *testing.T, addr uintptr) int {
	t.Helper()
	for n := 1; n <= 6; n++ {
		runtime.GC()
		// What the cycle queued has run once a cleanup queued after it has.
		ran := make(chan struct{})
		runtime.SetFinalizer(new([64]byte), func(*[64]byte) { close(ran) })
		runtime.GC()
		<-ran
		if !mappedAt(t, addr) {
			return 2 * n
		}
	}
	return 0
}

// wayOut is a runtime about to be ended, in TestEveryWayOutReleasesTheHeap.
type wayOut struct {
	rt *quickjs.Runtime
	vm *vm.Runtime
	t  *testing.T
}

// open fails the test where the heap has been released already.
func (e wayOut) open(where string) {
	e.t.Helper()
	if e.vm.HeapClosed() {
		e.t.Errorf("the heap was released %s", where)
	}
}

// eval is a script's value, which it must have.
func (e wayOut) eval(src string) quickjs.Value {
	e.t.Helper()
	v, err := e.rt.Eval(src)
	if err != nil {
		e.t.Fatal(err)
	}
	return v
}

// is fails the test where err is not want.
func (e wayOut) is(err, want error) {
	e.t.Helper()
	if !errors.Is(err, want) {
		e.t.Errorf("got %v, want %v", err, want)
	}
}

// set gives the script a function.
func (e wayOut) set(name string, fn any) {
	e.t.Helper()
	if err := e.rt.Set(name, fn); err != nil {
		e.t.Fatal(err)
	}
}

// panics is what fn panics with.
func (e wayOut) panics(fn func()) (p any) {
	defer func() { p = recover() }()
	fn()
	return nil
}

// TestEveryWayOutReleasesTheHeap ends a runtime in each way a host or its
// script has. The heap is released as the outermost call ends or in the
// Close, with no help of Go's collector, and not before the call ends: what
// is under way runs on the heap. Its memory is the system's again then, all of
// it; the addresses are once Go's collector has marked anew, which may have a
// pointer to them until then (internal/addrwait).
func TestEveryWayOutReleasesTheHeap(t *testing.T) {
	// Serial: reads the process's mappings.
	for _, tc := range []struct {
		name string
		opts []quickjs.Option
		run  func(e wayOut)
	}{
		{"Close", nil, func(e wayOut) { e.rt.Close() }},
		{"Close twice", nil, func(e wayOut) { e.rt.Close(); e.rt.Close() }},
		{"Close with a hook that panics", nil, func(e wayOut) {
			e.rt.OnClose(func() { panic("hook") })
			if p := e.panics(func() { e.rt.Close() }); p != "hook" {
				e.t.Errorf("Close panicked with %v, want the hook's", p)
			}
		}},
		{"in a call of the script's", nil, func(e wayOut) {
			_, err := e.rt.Eval(`stop(); 0`)
			e.is(err, quickjs.ErrClosed)
		}},
		{"in a call under Value.Call", nil, func(e wayOut) {
			_, err := e.eval(`(function () { stop() })`).Call()
			e.is(err, quickjs.ErrClosed)
		}},
		{"in a getter", nil, func(e wayOut) {
			_, err := e.eval(`({get x() { stop(); return 1 }})`).Get("x")
			e.is(err, quickjs.ErrClosed)
		}},
		{"in an Eval within an Eval", nil, func(e wayOut) {
			e.set("nested", func() {
				_, err := e.rt.Eval(`stop()`)
				e.is(err, quickjs.ErrClosed)
				e.open("as the inner Eval ended")
			})
			_, err := e.rt.Eval(`nested(); 0`)
			e.is(err, quickjs.ErrClosed)
		}},
		{"in a promise's job", nil, func(e wayOut) {
			_, err := e.rt.Eval(`Promise.resolve().then(() => stop()); 0`)
			if err == nil { // the Eval left the job to the host
				err = e.rt.RunJobs()
			}
			e.is(err, quickjs.ErrClosed)
		}},
		{"in a job of the host's", nil, func(e wayOut) {
			e.rt.EnqueueJob(func() { e.rt.Close(); e.open("in the job") })
			e.is(e.rt.RunJobs(), quickjs.ErrClosed)
		}},
		{"in what an AsyncWork posted", nil, func(e wayOut) {
			e.rt.StartAsyncWork().Complete(func(error) { e.rt.Close(); e.open("in the posted function") })
			e.is(e.rt.RunJobsContext(context.Background()), quickjs.ErrClosed)
		}},
		{"after a Go function's panic", nil, func(e wayOut) {
			e.set("boom", func() { panic("boom") })
			_, err := e.rt.Eval(`boom()`)
			e.is(err, quickjs.ErrInternal)
			e.rt.Close()
		}},
		{"deferred under a Go function's panic", nil, func(e wayOut) {
			e.set("boom", func() { defer e.rt.Close(); panic("boom") })
			if _, err := e.rt.Eval(`boom()`); err == nil {
				e.t.Error("Eval gave no error")
			}
		}},
		{"after a panic that went through Value.Call", nil, func(e wayOut) {
			e.set("boom", func() { panic("boom") })
			fn := e.eval(`(function () { boom() })`)
			if p := e.panics(func() { fn.Call() }); p != "boom" {
				e.t.Errorf("Call panicked with %v, want the function's", p)
			}
			e.rt.Close()
		}},
		{"after a fault of Go's", nil, func(e wayOut) {
			e.set("fault", func() { var m map[int]int; m[1] = 1 })
			_, err := e.rt.Eval(`[1].forEach(() => fault())`)
			e.is(err, quickjs.ErrInternal)
			e.rt.Close()
		}},
		{"after the goroutine exited under a call", nil, func(e wayOut) {
			e.set("exit", func() { runtime.Goexit() })
			done := make(chan struct{})
			go func() {
				defer close(done)
				e.rt.Eval(`exit()`)
			}()
			<-done
			e.rt.Close()
		}},
		{"past the memory limit", []quickjs.Option{quickjs.WithMemoryLimit(32 << 20)}, func(e wayOut) {
			_, err := e.rt.Eval(`let a = []; for (;;) a.push({a})`)
			e.is(err, quickjs.ErrMemoryLimit)
			e.rt.Close()
		}},
		{"with no memory at all", nil, func(e wayOut) {
			e.set("exhaust", func() { e.vm.Heap().OnExhausted() })
			_, err := e.rt.Eval(`exhaust()`)
			e.is(err, quickjs.ErrMemoryLimit)
			e.rt.Close()
		}},
		{"stopped by its context", nil, func(e wayOut) {
			ctx, cancel := context.WithCancel(context.Background())
			e.set("cancel", func() { cancel() })
			_, err := e.rt.EvalContext(ctx, `cancel(); for (;;) ;`)
			e.is(err, context.Canceled)
			e.rt.Close()
		}},
		{"with a realm of the host's", nil, func(e wayOut) {
			re, err := e.rt.NewRealm()
			if err != nil {
				e.t.Fatal(err)
			}
			if _, err := re.Eval(`var kept = {}; 0`); err != nil {
				e.t.Fatal(err)
			}
			e.rt.Close() // the realm's objects are in the same heap
		}},
		{"with a debugger", []quickjs.Option{quickjs.WithDebugger()}, func(e wayOut) { e.rt.Close() }},
		{"with the JIT", []quickjs.Option{quickjs.WithJIT()}, func(e wayOut) {
			e.eval(`function f(o) { return o.i + 1 } let s = 0; for (let i = 0; i < 1e5; i++) s += f({i}); s`)
			e.rt.Close()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Serial: reads the process's mappings.
			rt := quickjs.New(tc.opts...)
			defer rt.Close()
			e := wayOut{rt, hostaccess.VM(rt), t}
			e.eval(fillHeap)
			base, size := e.vm.Heap().Base(), e.vm.Heap().MemoryStats().ReservedAddressBytes
			if runtime.GOOS == "linux" && bits.UintSize == 64 && (!mappedAt(t, base) || residentIn(t, base, size) < 512) {
				t.Fatalf("the open runtime's heap is mapped: %t, with %d KB: the test tests nothing", mappedAt(t, base), residentIn(t, base, size))
			}
			e.set("stop", func() {
				rt.Close()
				e.open("under the script that closed its runtime")
			})
			tc.run(e)
			if n := e.vm.HeapUnmapCount(); !e.vm.HeapClosed() || n != 1 {
				t.Errorf("the heap closed: %v, released %d times, want once", e.vm.HeapClosed(), n)
			}
			if bits.UintSize == 64 {
				if kb := residentIn(t, base, size); kb != 0 {
					t.Errorf("%d KB of the heap's memory are the process's still", kb)
				}
				if unmappedAfter(t, base) == 0 {
					t.Error("the heap's addresses are still mapped after twelve cycles of Go's")
				}
			}
		})
	}
}

// TestDroppedRuntimeReleasesItsHeap: a runtime dropped without a Close has
// its heap released by a cleanup, once Go's collector has found it gone.
func TestDroppedRuntimeReleasesItsHeap(t *testing.T) {
	// Serial: forces collections and reads the process's mappings.
	if runtime.GOOS != "linux" || bits.UintSize != 64 {
		t.Skip("reads /proc/self/maps for a heap of one mapping")
	}
	base := func() uintptr {
		rt := quickjs.New()
		if _, err := rt.Eval(fillHeap); err != nil {
			t.Fatal(err)
		}
		return apitest.Heap(rt).Base()
	}()
	if !mappedAt(t, base) {
		t.Fatal("the heap is not mapped: the test tests nothing")
	}
	if n := unmappedAfter(t, base); n != 0 {
		t.Logf("released after %d cycles at most", n)
		return
	}
	t.Error("the heap of a runtime dropped twelve cycles ago is still mapped")
}

package quickjs_test

import (
	"errors"
	"runtime"
	"runtime/debug"
	"sync"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// TestClosedWithAMarkOpen: a runtime is closed while a collection marks in steps, and what
// its host or Go does with it from then on reads nothing of the heap that it gave up: to the
// system at once, or to the next runtime.
func TestClosedWithAMarkOpen(t *testing.T) {
	// Serial: Go's collections
	for _, unmaps := range []bool{false, true} {
		name := "its memory kept"
		if unmaps {
			name = "its memory unmapped"
		}
		for _, c := range []struct {
			name  string
			calls func(t *testing.T, h *closedHost)
		}{
			{"values released", func(t *testing.T, h *closedHost) {
				for range 2 {
					for _, v := range h.values {
						v.Release()
					}
				}
			}},
			{"values released by others", func(t *testing.T, h *closedHost) {
				for _, v := range h.values {
					var wg sync.WaitGroup // one after another: a runtime is not for two at once
					wg.Go(func() {
						defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
						v.Release()
					})
					wg.Wait()
				}
			}},
			{"values read", func(t *testing.T, h *closedHost) {
				for _, v := range h.values {
					_, _, _ = v.Kind(), v.String(), v.Float()
					if v.Len(); !v.StrictEqual(v) {
						t.Errorf("%v is not itself", v)
					}
					if !v.IsObject() {
						continue
					}
					_, got := v.Get("a")
					_, indexed := v.Index(0)
					_, called := v.Call()
					var to any
					for _, err := range []error{got, indexed, called, v.Set("a", 1), v.Decode(&to)} {
						if !errors.Is(err, quickjs.ErrClosed) {
							t.Errorf("%v answers %v", v, err)
						}
					}
				}
			}},
			{"a promise settled", func(t *testing.T, h *closedHost) {
				if err := h.promise.Resolve(1); !errors.Is(err, quickjs.ErrClosed) {
					t.Errorf("Resolve says %v", err)
				}
				if err := h.promise.Reject(1); !errors.Is(err, quickjs.ErrClosed) {
					t.Errorf("Reject says %v", err)
				}
			}},
			{"the runtime called", func(t *testing.T, h *closedHost) {
				if err := h.rt.Close(); err != nil {
					t.Error(err)
				}
				h.rt.GC()
				h.rt.NewObject()
				if _, err := h.rt.Eval(`1`); !errors.Is(err, quickjs.ErrClosed) {
					t.Errorf("Eval says %v", err)
				}
				if _, err := h.rt.NewRealm(); !errors.Is(err, quickjs.ErrClosed) {
					t.Errorf("NewRealm says %v", err)
				}
			}},
			{"values dropped", func(t *testing.T, h *closedHost) {
				h.values = nil
				// Another runtime, for which each of Go's cycles is told of.
				other := quickjs.New()
				defer other.Close()
				for range 4 {
					runtime.GC()
					other.GC()
				}
			}},
			{"a look that was asked for", func(t *testing.T, h *closedHost) {
				for n := len(h.looks); n > 0; n-- {
					var wg sync.WaitGroup
					look := <-h.looks
					wg.Go(func() {
						defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
						look()
					})
					wg.Wait()
				}
			}},
		} {
			for _, from := range []string{"", ", from within a call", ", with a memory limit"} {
				t.Run(c.name+"/"+name+from, func(t *testing.T) {
					// Serial: Go's collections
					defer debug.SetPanicOnFault(debug.SetPanicOnFault(true)) // a fault fails the test alone
					c.calls(t, newClosedHost(t, unmaps, from))
				})
			}
		}
	}
}

// closedHost is a host whose runtime was closed with a mark open.
type closedHost struct {
	rt      *quickjs.Runtime
	values  []quickjs.Value
	promise *quickjs.Promise
	looks   chan func()
}

func newClosedHost(t *testing.T, unmaps bool, from string) *closedHost {
	t.Helper()
	var opts []quickjs.Option
	if from == ", with a memory limit" {
		opts = append(opts, quickjs.WithMemoryLimit(8<<20))
	}
	h := &closedHost{rt: quickjs.New(opts...), looks: make(chan func(), 100)}
	r := hostaccess.VM(h.rt)
	r.IdleClock(func(_ time.Duration, f func()) {
		select {
		case h.looks <- f:
		default:
		}
	}, false)
	for _, src := range []string{`({ a: 1, b: [1, 2, 3] })`, `[1, { b: 2 }]`, `(function f() { return f })`, `"text " + Math.sqrt(2)`,
		`Symbol("s")`, `2n ** 200n`, `new Uint8Array(100)`, `new Map([[1, {}]])`, `new Error("e")`} {
		h.values = append(h.values, evalIn(t, h.rt, src))
	}
	h.promise = h.rt.NewPromise()
	older := func(n int) { // until n have a weak pointer of their own, and are known to have been alive
		for range 1000 {
			if heap.OlderForTest(r.Heap()) >= n {
				return
			}
			runtime.GC()
			evalIn(t, h.rt, `1`)
		}
		t.Errorf("%d of %d values are older ones: a test of nothing", heap.OlderForTest(r.Heap()), n)
	}
	older(len(h.values))
	r.BeginUse()
	r.Heap().SetSteps(heap.StepMode{On: true, Small: true, Every: 1, Hold: 1 << 20})
	if unmaps {
		c := r.Heap().Checks()
		c.Poison = true
		r.Heap().SetChecks(c) // such a heap is not kept for the next runtime
	}
	r.EndUse()
	closes := func() { // right after a mark was opened, which a cycle of Go's may have ended
		evalIn(t, h.rt, `for (let i = 0; i < 1e3; i++) globalThis.last = { i, last: [i] }`)
		r.BeginUse()
		r.Heap().CollectMinor()
		r.EndUse()
		if !r.Heap().MarkOpen() {
			t.Error("no mark is open: a test of nothing")
		}
		h.rt.Close()
	}
	if from == "" {
		closes()
		return h.closed(t, r.Heap())
	}
	// The context is a value that the call itself gives, and lets go of as it ends.
	h.rt.SetAsyncContext(h.values[0])
	n := heap.OlderForTest(r.Heap())
	h.rt.Set("close", func() {
		older(n + 1)
		closes()
	})
	if _, err := h.rt.Eval(`close(); for (;;) globalThis.last = [{}]`); !errors.Is(err, quickjs.ErrClosed) {
		t.Fatalf("the script that closed its runtime ends with %v", err)
	}
	return h.closed(t, r.Heap())
}

// closed is h, whose runtime's heap was on.
func (h *closedHost) closed(t *testing.T, on *heap.Heap) *closedHost {
	t.Helper()
	if !on.Closed() || on.MarkOpen() {
		t.Errorf("closed %t, a mark open %t", on.Closed(), on.MarkOpen())
	}
	return h
}

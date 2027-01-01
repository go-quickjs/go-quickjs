package vm

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestPromiseReactionAllocations pins what queueing a settled promise's
// reaction allocates: nothing, for an await's, a then's, an intrinsic
// promise's or a subclass's capability alike. A job's function that took the
// reaction's address had the reaction moved to the heap on every call,
// an await's included: an allocation more each await (async_chain's three
// a step).
func TestPromiseReactionAllocations(t *testing.T) {
	r := newTestRuntime(t, Config{})
	defer r.Close()
	settled := &promiseData{state: promiseFulfilled, value: Int(1)}
	handler, err := r.Run(compileForTest(t, `(v => v)`))
	if err != nil {
		t.Fatal(err)
	}
	result := r.newPromise()
	cap := &promiseCapability{promise: result, resolve: handler, reject: handler}
	for _, tt := range []struct {
		name string
		rc   reaction
		want float64
		// engine is what it takes of the engine's heap, in bytes.
		engine uint64
	}{
		{"await", reaction{ctx: Undefined, gen: &generator{}, resume: awaitAsync}, 0, 0},
		{"then", reaction{onFulfilled: handler, onRejected: handler, result: result, ctx: Undefined}, 0, 0},
		{"capability", reaction{onFulfilled: handler, onRejected: handler, cap: cap, ctx: Undefined}, 0, 0},
	} {
		r.enqueueReaction(settled, tt.rc) // the queue's memory and the job's
		at := r.heap.TotalAllocatedBytes()
		if n := testing.AllocsPerRun(100, func() {
			r.dropJobs()
			r.enqueueReaction(settled, tt.rc)
		}); n != tt.want {
			t.Errorf("%s: %v allocations, want %v", tt.name, n, tt.want)
		}
		if n := (r.heap.TotalAllocatedBytes() - at) / 101; n != tt.engine {
			t.Errorf("%s: %d bytes of the engine's heap, want %d", tt.name, n, tt.engine)
		}
	}
	r.dropJobs()
}

// TestPromiseDataSize pins what a promise takes of Go's heap: 32 bytes where a
// pointer has 32 bits, and 48 where it has 64. Four bytes more would be 16 on the
// former, since Go then gives it room for 48.
func TestPromiseDataSize(t *testing.T) {
	t.Parallel()
	want := uintptr(32)
	if unsafe.Sizeof(uintptr(0)) == 8 {
		want = 48
	}
	if got := unsafe.Sizeof(promiseData{}); got != want {
		t.Errorf("a promise's data takes %d bytes, want %d", got, want)
	}
}

// TestPromiseCombinatorElements pins what an element of a combinator takes, a value or a
// promise of the realm's, where nobody can see what resolve and then make: the functions
// its then is given, each combinator its own, and what those share. Beside them a promise
// for resolve's answer, one for then's, and a pair of functions to settle each had been
// made, that nothing got.
func TestPromiseCombinatorElements(t *testing.T) {
	// Serial: counts allocations.
	skipUnlessAllocsOrdinary(t)
	holdCollector(t)
	// Without checks: a heap with some makes one more function of each (watchHeld).
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}}})
	defer r.Close()
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	run := func(src string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		r.heap.PinValue(v.HeapValue())
		return v
	}
	for _, tt := range []struct {
		kind   string
		engine uint64
		most   float64 // allocations on Go's heap, the job's among them
	}{
		{"all", 64, 1.5}, {"allSettled", 128, 2.5}, {"race", 0, 0.1}, {"any", 64, 1.5},
	} {
		for _, of := range []string{"i", "Promise.resolve(i)"} {
			f := run(`a => { Promise.` + tt.kind + `(a) }`)
			took := func(n int) (uint64, float64) {
				a := run(fmt.Sprintf(`(() => { var a = []; for (var i = 0; i < %d; i++) a.push(%s); return a })()`, n, of))
				one := func() {
					if _, err := r.call(f, Undefined, []Value{a}); err != nil {
						t.Fatal(err)
					}
					r.dropJobs()
				}
				one()
				at := r.heap.TotalAllocatedBytes()
				one()
				at = r.heap.TotalAllocatedBytes() - at
				return at, testing.AllocsPerRun(5, one)
			}
			b, n := took(128)
			b2, n2 := took(256)
			if b, n := (b2-b)/128, (n2-n)/128; b != tt.engine || n > tt.most {
				t.Errorf("%s of %s: %d bytes of the engine's heap and %.2f allocations an element, want %d and at most %.2f", tt.kind, of, b, n, tt.engine, tt.most)
			}
		}
	}
}

// TestPromiseCombinatorElementsCount pins what an element that waits for its job counts
// against a memory limit: the job, the queue's place for it, and the function its then is
// given, with its data and the slot for that.
func TestPromiseCombinatorElementsCount(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		kind       string
		on64, on32 int64
	}{
		{"all", 310, 230}, {"allSettled", 310, 230}, {"any", 100, 90}, {"race", 100, 90},
	} {
		r := newTestRuntime(t, Config{MemoryLimit: 1 << 30})
		var live []int64
		r.defMethod(r.global, "look", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			err := r.measureMemory(0)
			live = append(live, r.meter.live)
			return Undefined, err
		})
		const n = 20000
		if _, err := r.Run(compileForTest(t, fmt.Sprintf(`var a = new Array(%d).fill(1); look(); Promise.%s(a); look()`, n, tt.kind))); err != nil {
			t.Fatal(err)
		}
		most := tt.on64
		if unsafe.Sizeof(uintptr(0)) != 8 {
			most = tt.on32
		}
		if each := (live[1] - live[0]) / n; each > most || each < most/2 {
			t.Errorf("%s: an element counts %d bytes, want at most %d", tt.kind, each, most)
		}
	}
}

// TestPromiseCombinatorsCollect: a combinator over many elements, whose resolve and then
// are not called, has the collector's turn come as those calls would, and what it has
// made so far lives through it; and it ends at a host's stop where that comes, not once
// it has gone over them all.
func TestPromiseCombinatorsCollect(t *testing.T) {
	t.Parallel()
	for _, of := range []string{"i", "{ i }", "Promise.resolve(i)", "Promise.resolve({ i })"} {
		r := newTestRuntime(t, Config{})
		sc := r.heap.OpenHandleScope()
		v, err := r.Run(compileForTest(t, `var a = []; for (var i = 0; i < 100000; i++) a.push(`+of+`); a`))
		if err != nil {
			t.Fatal(err)
		}
		r.heap.PinValue(v.HeapValue())
		stop := func() {}
		r.defMethod(r.global, "stop", 0, func(*Runtime, Value, []Value) (Value, error) {
			stop()
			return Undefined, nil
		})
		stopping, err := r.Run(compileForTest(t, `var b = [{ get then() { stop() } }]; for (var v of a) b.push(v); b`))
		if err != nil {
			t.Fatal(err)
		}
		r.heap.PinValue(stopping.HeapValue())
		for _, kind := range []combinatorKind{combinatorAll, combinatorAllSettled, combinatorRace, combinatorAny} {
			ctx, cancel := context.WithCancel(context.Background())
			r.SetContext(ctx)
			stop = func() {
				cancel()
				r.safepointGC() // whose request would have every count be a check
				r.fillCalls(interruptCheckInterval)
			}
			_, err := r.promiseCombinator(Obj(r.promiseCtor), stopping, kind)
			if n := len(r.microtasks) - r.jobHead; !errors.Is(err, context.Canceled) || n < 1 || n > interruptCheckInterval {
				t.Errorf("%s, combinator %d: %v after %d elements, want the stop within %d", of, kind, err, n, interruptCheckInterval)
			}
			r.dropJobs()
			r.ClearStop()
			r.SetContext(context.Background())
		}
		before := r.HeapStats()
		p, err := r.promiseCombinator(Obj(r.promiseCtor), v, combinatorAll)
		if err != nil {
			t.Fatal(err)
		}
		// Major ones where a run has all be that (QJS_GC_STRESS).
		after := r.HeapStats()
		if n := after.MinorGCs - before.MinorGCs + after.MajorGCs - before.MajorGCs; n < 2 {
			t.Errorf("%s: %d collections within it, want some", of, n)
		}
		r.heap.PinValue(p.HeapValue())
		r.objSetOwnRaw(r.global, r.atoms.intern("all"), p, propDefault)
		if err := r.DrainJobs(); err != nil {
			t.Fatal(err)
		}
		if v, err = r.Run(compileForTest(t, `var sum; all.then(a => sum = a.reduce((s, v) => s + (v.i ?? v), 0))`)); err == nil {
			err = r.DrainJobs()
		}
		if err != nil {
			t.Fatal(err)
		}
		if v, err = r.Run(compileForTest(t, `sum`)); err != nil || v.Number() != 4999950000 {
			t.Errorf("%s: %v, %v", of, v, err)
		}
		r.heap.CloseHandleScope(sc)
	}
}

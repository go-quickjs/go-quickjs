package vm

import (
	"runtime"
	"runtime/metrics"
	"testing"
)

// TestMemoryMeterAccuracy pins that the memory meter's measure of what a
// script holds is close to what Go's heap holds for it, for each kind of
// value a script can keep: a measure that undercounts one kind lets a script
// holding that kind get past its limit by as much (KI-62: regular
// expressions, whose compiled programs were not counted at all, and dates),
// and a measure of a struct's size where the allocator takes its size
// class undercounts on a 32-bit platform, whose structs fall further below
// their classes: short strings, BigInts and regular expressions were
// counted at 0.76 to 0.85 of what they held there.
// Each kind is built under a global, and the meter's walk and Go's live heap
// after a full collection are compared before and after.
func TestMemoryMeterAccuracy(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a hundred megabytes of values")
	}
	live := func() int64 {
		// What an earlier test left to cleanups and finalizers is freed
		// only once they have run, which at one P may be after both
		// collections: an earlier test's objects then went during a
		// case, whose heap grew by less than it made (5.35 MB of
		// objects, counted at 14.67, after TestJITSameWorkWhileMarking).
		for range 2 {
			runtime.GC()
			waitCleanups()
		}
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return int64(ms.HeapAlloc)
	}
	for _, c := range []struct{ name, build string }{
		{"objects", `for (let i = 0; i < 1e5; i++) keep.push({i, a: [1, 2, 3]})`},
		{"objects with index keys", `for (let i = 0; i < 1e5; i++) { let o = {i}; for (let k = 0; k < 12; k++) o[k] = k; keep.push(o) }`},
		{"objects with index keys in their own allocations", `function mk() { let o = {}; o.a = 1; for (let k = 0; k < 12; k++) o[k] = k; return o } for (let i = 0; i < 1e5; i++) keep.push(mk())`},
		{"objects of 20 properties", `for (let i = 0; i < 1e4; i++) { let o = {}; for (let k = 0; k < 20; k++) o["p" + k] = k; keep.push(o) }`},
		{"class instances", `class P { constructor(x, y) { this.x = x; this.y = y } } for (let i = 0; i < 1e5; i++) keep.push(new P(i, i))`},
		{"an array of numbers", `keep.push(new Array(1e6).fill(1.5))`},
		{"short strings", `for (let i = 0; i < 1e5; i++) keep.push("s" + i)`},
		{"long strings", `for (let i = 0; i < 1e4; i++) keep.push(("x".repeat(1000) + i).toUpperCase())`},
		{"a non-ASCII string", `keep.push("é漢".repeat(1e6).toUpperCase())`},
		{"a Map", `let m = new Map(); for (let i = 0; i < 1e5; i++) m.set("k" + i, i); keep.push(m)`},
		{"a Set of objects", `let s = new Set(); for (let i = 0; i < 5e4; i++) s.add({i}); keep.push(s)`},
		{"closures", `for (let i = 0; i < 5e4; i++) { let v = i; keep.push(() => v) }`},
		{"a typed array", `keep.push(new Float64Array(1e6))`},
		{"BigInts", `for (let i = 0; i < 5e4; i++) keep.push(2n ** 200n + BigInt(i))`},
		{"dates", `for (let i = 0; i < 1e5; i++) keep.push(new Date(i))`},
		{"regular expressions", `for (let i = 0; i < 1e4; i++) keep.push(new RegExp("a" + i + "b+c"))`},
		{"one regular expression many times", `for (let i = 0; i < 1e5; i++) keep.push(/a(b+)c[\p{L}\d]/u)`},
		{"generators suspended in loops", `function* h(n) { for (const x of [n, n + 1, {n}, [n, n]]) yield x } for (let i = 0; i < 2e4; i++) { const it = h(i); it.next(); keep.push(it) }`},
		{"generators suspended in for-in", `function* h(n) { for (const k in {a: n, b: [n, n], c: {n}}) yield k } for (let i = 0; i < 2e4; i++) { const it = h(i); it.next(); keep.push(it) }`},
	} {
		r := newTestRuntime(t, Config{MemoryLimit: 1 << 40})
		if _, err := r.Run(compileForTest(t, `var keep = []`)); err != nil {
			t.Fatal(err)
		}
		h0, e0 := live(), r.meter.walk(r)
		if _, err := r.Run(compileForTest(t, c.build)); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		h1, e1 := live(), r.meter.walk(r)
		held, counted := h1-h0, e1-e0
		if ratio := float64(counted) / float64(held); ratio < 0.85 || ratio > 1.15 {
			t.Errorf("%s: %.2f MB held, %.2f MB counted (%.2f)", c.name, float64(held)/1e6, float64(counted)/1e6, ratio)
		}
		r.Close()
	}
}

// TestMemoryMeterRecordApart counts an object whose record of one word
// has room of its own, its allocation none for it (recBlock 0): the
// record's room is counted as its own, at its capacity (with the layouts
// the stores made). The meter asked
// such an object for the address of its room in its allocation, past the
// allocation's end, which -d=checkptr=2 stopped at ("pointer arithmetic
// result points to invalid allocation") in a JIT test's run under a
// memory limit.
func TestMemoryMeterRecordApart(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		`var o = Object.create(null)`,
		`var o = {}`,
	} {
		r := newTestRuntime(t, Config{MemoryLimit: 1 << 30})
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		before := r.meter.walk(r)
		if _, err := r.Run(compileForTest(t, `o[0] = 1, o[1] = 2`)); err != nil {
			t.Fatal(err)
		}
		after := r.meter.walk(r)
		v, err := r.GetProp(Obj(r.Global()), r.Intern("o"))
		if err != nil {
			t.Fatal(err)
		}
		o := v.Object()
		if !o.hasRecord() {
			t.Fatalf("%s: no record", src)
		}
		b, vals, ok := o.recWordOf()
		if !ok || o.recBlock != 0 || b != 3 {
			t.Fatalf("%s: a record of one word with room apart expected: word %v, block %d, keys %#x", src, ok, o.recBlock, b)
		}
		if got, want := after-before, int64(cap(vals))*valueSize; got < want {
			t.Errorf("%s: the record counted at %d bytes, want at least its room's %d", src, got, want)
		}
		r.Close()
	}
}

// TestStoppedScriptLeavesNoRegisters stops a recursion that builds a tree
// at its runtime's memory limit and checks that ClearStop, as the host's
// next call begins, ends the stopped script's turn: nothing of it is left
// on the stack past its top. Left there, its registers were counted by the
// next call's measure wherever that call's frames covered the slots
// without writing them, and stopped at the limit a call that allocated
// almost nothing -- under -d=checkptr=2, whose allocations measure more
// often, TestJITRegNativeHonoursLimits' sum.
func TestStoppedScriptLeavesNoRegisters(t *testing.T) {
	r := newTestRuntime(t, Config{MemoryLimit: 16 << 20})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
function tree(d) {
	if (d == 0) return { v: 1, s: "x" + d };
	return { l: tree(d - 1), r: tree(d - 1), d: d };
}`)); err != nil {
		t.Fatal(err)
	}
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern("tree"))
	if _, err := r.Call(fn, Undefined, []Value{Float(30)}); err != ErrMemoryLimit {
		t.Fatalf("tree(30): %v, want the memory limit's error", err)
	}
	high := r.stackHigh
	if high == 0 {
		t.Fatal("the stopped script used no stack")
	}
	r.ClearStop()
	for i, v := range r.stack[r.stackTop:high] {
		if v != (Value{}) {
			t.Fatalf("slot %d of %d past the top holds %v after ClearStop", r.stackTop+i, high, v)
		}
	}
	if r.stackHigh != r.stackTop {
		t.Errorf("stackHigh %d, top %d after ClearStop", r.stackHigh, r.stackTop)
	}
}

// waitCleanups waits until every cleanup and finalizer the collector has
// queued so far has run: the runtime's counts of those queued and run
// (runtime/metrics) meet. Neither runs in any order -- cleanups run on
// several goroutines at once -- so a cleanup of one's own, waited for,
// would say nothing of the rest. Where Go has no such counts, it waits for
// nothing.
func waitCleanups() {
	s := []metrics.Sample{
		{Name: "/gc/cleanups/queued:cleanups"}, {Name: "/gc/cleanups/executed:cleanups"},
		{Name: "/gc/finalizers/queued:finalizers"}, {Name: "/gc/finalizers/executed:finalizers"},
	}
	count := func(i int) uint64 {
		if s[i].Value.Kind() != metrics.KindUint64 {
			return 0
		}
		return s[i].Value.Uint64()
	}
	for {
		metrics.Read(s)
		if count(1) >= count(0) && count(3) >= count(2) {
			return
		}
		runtime.Gosched()
	}
}

package vm

import (
	"errors"
	"reflect"
	"runtime"
	"runtime/metrics"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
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
	live := func(r *Runtime) int64 {
		// Collect Runtime.heap first so dead engine-heap objects and their
		// Go-side Extern payloads are released before measuring both heaps.
		r.heap.CollectMajor()
		for range 2 {
			runtime.GC()
			waitCleanups()
		}
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		st := r.heap.MemoryStats()
		// But for the collector's own lists, which grow with what lives and are
		// nothing that the script holds.
		return int64(ms.HeapAlloc) - int64(st.CollectorListBytes) + int64(st.LastMajorLiveBytes)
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
		{"function expressions", `for (let i = 0; i < 5e4; i++) { let v = i, w = i; keep.push(function () { return v + w }) }`},
		{"methods", `for (let i = 0; i < 5e4; i++) keep.push({m() { return i }})`},
		{"classes", `for (let i = 0; i < 1e4; i++) keep.push(class { static s = i; m() { return i } })`},
		{"bound functions", `function f() {} for (let i = 0; i < 5e4; i++) keep.push(f.bind(null, i))`},
		{"getters", `for (let i = 0; i < 5e4; i++) keep.push({get x() { return i }})`},
		{"symbols", `for (let i = 0; i < 1e5; i++) keep.push(Symbol("symbol " + i))`},
		{"generators", `function* g(a) { yield a } for (let i = 0; i < 5e4; i++) { const x = g(i); x.next(); keep.push(x) }`},
		{"async functions", `let never = new Promise(() => {}); async function f(a) { await never; return a } for (let i = 0; i < 5e4; i++) keep.push(f(i))`},
		{"arguments objects", `function f() { return arguments } for (let i = 0; i < 1e5; i++) keep.push(f(i, i))`},
		{"iterators", `for (let i = 0; i < 1e5; i++) keep.push([i][Symbol.iterator]())`},
		{"proxies", `for (let i = 0; i < 5e4; i++) keep.push(new Proxy({i}, {}))`},
		{"a WeakMap", `let m = new WeakMap(); for (let i = 0; i < 5e4; i++) { const k = {i}; keep.push(k); m.set(k, {i}) } keep.push(m)`},
		{"a WeakSet", `let m = new WeakSet(); for (let i = 0; i < 5e4; i++) { const k = {i}; keep.push(k); m.add(k) } keep.push(m)`},
		{"slices of strings", `const s = "abcdefghij".repeat(1000); for (let i = 0; i < 1e4; i++) keep.push(s.slice(i % 100, 9000 + i % 100))`},
		{"ropes", `for (let i = 0; i < 1e5; i++) keep.push("some text " + i + " and more of it")`},
		{"ropes written out", `for (let i = 0; i < 5e4; i++) { const s = "some text ".repeat(9) + i + " and more of it".repeat(9); s.charCodeAt(99); keep.push(s) }`},
		{"non-ASCII ropes written out", `for (let i = 0; i < 1e4; i++) { const s = "é漢".repeat(30) + i + "漢é".repeat(30); s.charCodeAt(80); keep.push(s) }`},
		{"a typed array", `keep.push(new Float64Array(1e6))`},
		{"BigInts", `for (let i = 0; i < 5e4; i++) keep.push(2n ** 200n + BigInt(i))`},
		{"dates", `for (let i = 0; i < 1e5; i++) keep.push(new Date(i))`},
		{"regular expressions", `for (let i = 0; i < 1e4; i++) keep.push(new RegExp("a" + i + "b+c"))`},
		{"one regular expression many times", `for (let i = 0; i < 1e5; i++) keep.push(/a(b+)c[\p{L}\d]/u)`},
		{"generators suspended in loops", `function* h(n) { for (const x of [n, n + 1, {n}, [n, n]]) yield x } for (let i = 0; i < 2e4; i++) { const it = h(i); it.next(); keep.push(it) }`},
		{"generators suspended in for-in", `function* h(n) { for (const k in {a: n, b: [n, n], c: {n}}) yield k } for (let i = 0; i < 2e4; i++) { const it = h(i); it.next(); keep.push(it) }`},
	} {
		r := newTestRuntime(t, Config{MemoryLimit: 1 << 40})
		r.heap.SetChecks(heap.Checks{}) // which keep records of what died
		if _, err := r.Run(compileForTest(t, `var keep = []`)); err != nil {
			t.Fatal(err)
		}
		h0, e0 := live(r), r.meter.walk(r)
		if _, err := r.Run(compileForTest(t, c.build)); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		h1, e1 := live(r), r.meter.walk(r)
		held, counted := h1-h0, e1-e0
		if ratio := float64(counted) / float64(held); ratio < 0.85 || ratio > 1.15 {
			t.Errorf("%s: %.2f MB held, %.2f MB counted (%.2f)", c.name, float64(held)/1e6, float64(counted)/1e6, ratio)
		}
		r.Close()
	}
}

// TestMemoryMeterFunctions holds that the walk counts a function's captured
// variables with what they hold, which nothing else may refer to, and that it
// knows each field of what it counts by name in place of by a plan of its type,
// a function's (memoryMeter's function), its code's and a layout's and what a
// few classes of objects have (data): one that is new, and may refer to more of
// the heap, is to be counted there, or not to be.
func TestMemoryMeterFunctions(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		`var keep = []; for (let i = 0; i < 200; i++) { let b = new Uint8Array(1 << 20); keep.push(() => b) }`,
		`var keep = []; for (let i = 0; i < 200; i++) { let b = new Uint8Array(1 << 20); keep.push(function () { return b = null }) }`,
		`var last; for (let i = 0; i < 200; i++) { let b = new Uint8Array(1 << 20), l = last; last = () => [b, l] }`,
		`var last; for (let i = 0; i < 200; i++) { const b = new Uint8Array(1 << 20), l = last; last = {get x() { return [b, l] }} }`,
		`function f(b, l) { arguments[2] = () => [b, l]; return arguments } var last; for (let i = 0; i < 200; i++) last = f(new Uint8Array(1 << 20), last)`,
		`function* g(b, l) { const f = () => [b, l]; yield f } var last; for (let i = 0; i < 200; i++) { const x = g(new Uint8Array(1 << 20), last); x.next(); last = x }`,
	} {
		r := newTestRuntime(t, Config{MemoryLimit: 32 << 20})
		if _, err := r.Run(compileForTest(t, src)); !errors.Is(err, ErrMemoryLimit) {
			t.Errorf("%s: %v, want %v", src, err, ErrMemoryLimit)
		}
		if made := r.meter.live; made < 24<<20 || made > 48<<20 {
			t.Errorf("%s: stopped at %d bytes, of a limit of %d", src, made, 32<<20)
		}
	}
	for _, c := range []struct {
		of    any
		known string
	}{
		{funcData{}, "closure name realm cls ctorRoot extra regCall"},
		{funcExtra{}, "thisAt lexThisRef rare"},
		{closure{}, "fn upvalues closureCode realm"},
		{closureCode{}, "names consts ic arrays regTyped made reg regCalls regEpochs fwd regSeen name ctorInit recordID codeRecordID recordRT someFn sharedFn jitCodeFields env"},
		{shape{}, "tree parent proto more side keys key nextKey next index num recordID"},
		{ordElems{}, "owner dense dict top ver wrote"},
		{jsMap{}, "rt owner entriesRef seqs index seq gen"},
		{weakMap{}, "owner tbl"},
		{symbolBox{}, "sym"},
		{finalizationData{}, "cleanup cells ctx seen"},
		{finalizationCell{}, "registry target held token"},
	} {
		typ := reflect.TypeOf(c.of)
		for i := range typ.NumField() {
			f := typ.Field(i)
			if mayHoldHeap(f.Type.Kind()) && !slices.Contains(strings.Fields(c.known), f.Name) {
				t.Errorf("the walk does not count %s.%s", typ.Name(), f.Name)
			}
		}
	}
}

// heldFrameForTest is something held that names a frame, as jitUnwind's
// levels do.
type heldFrameForTest struct{ f *frame }

func (heldFrameForTest) traceHeld(*heap.Visitor) {}

// TestMemoryMeterStaleWords measures with a reference to nothing in the field
// of a frame its maker does not write, the frame named by what is held
// besides. The walk read it by that name, a fault, or the size of whatever
// lay there.
func TestMemoryMeterStaleWords(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		if jit && !jitBuilt {
			break
		}
		r := newTestRuntime(t, Config{MemoryLimit: 1 << 30, JIT: jit})
		stale, frames := Obj(Object(0xfffffff0)), 0
		r.objSetOwnRaw(r.global, r.atoms.intern("measure"), Obj(r.newNativeFunc("measure", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
			held := rt.openHeld()
			defer rt.closeHeld(held)
			for d := range rt.frameDepth {
				f := rt.frameAt(d)
				if this, _ := f.wrote(); !this {
					was := f.this
					f.this = stale
					defer func() { f.this = was }()
					rt.hold(heldFrameForTest{f})
					frames++
				}
			}
			rt.meter.walk(rt)
			return Undefined, nil
		})), propDefault)
		stressRun(t, r, `
			function f(a) { return a + 1 }
			function g(n) { let s = 0; for (let i = 0; i < n; i++) s = f(s); return s }
			function h() { measure(); return 1 }
			g(5000); g(5000); h()`)
		if frames == 0 {
			t.Errorf("JIT %v: no frame has a field its maker does not write", jit)
		}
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
		if !r.objHasRecord(o) {
			t.Fatalf("%s: no record", src)
		}
		b, vals, ok := r.recWordOf(o)
		if !ok || b != 3 {
			t.Fatalf("%s: a record of one word expected: word %v, keys %#x", src, ok, b)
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
		if v != Undefined && v != 0 {
			t.Fatalf("slot %d of %d past the top holds %v after ClearStop", r.stackTop+i, high, v)
		}
	}
	if r.stackHigh != r.stackTop {
		t.Errorf("stackHigh %d, top %d after ClearStop", r.stackHigh, r.stackTop)
	}
}

// TestMemoryMeterStableAcrossMajorGC verifies that running a major engine-heap
// collection does not inflate the memory meter's walk by counting atomTable's
// GC bookkeeping slices (marks and free) as script memory.
func TestMemoryMeterStableAcrossMajorGC(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{MemoryLimit: 1 << 40})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `var o = { alpha: 1, beta: 2 };`)); err != nil {
		t.Fatal(err)
	}
	before := r.meter.walk(r)
	r.heap.CollectMajor()
	after := r.meter.walk(r)
	if after > before {
		t.Fatalf("CollectMajor inflated memory meter: before=%d after=%d (+%d bytes)", before, after, after-before)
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

//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// TestHeapJITPollSweepByHeapEpoch verifies that jitPollSweep sweeps stale
// stack slots and advances s.pollHeapEpoch when StickyImmix engine-heap
// collections advance r.heap.GCCycles() inside a native JIT loop even when
// no Go runtime GC occurs.
func TestHeapJITPollSweepByHeapEpoch(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	// Whatever QJS_JIT_STRESS says: under its budget native code leaves for Go
	// where it otherwise polls.
	jitDefaultsForTest(r)
	r.SetJITWarmUp(1, 1)
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		function pollLoop(n, doGC) {
			var acc = 0;
			for (var i = 0; i < n; i++) {
				acc += i & 7;
				if (doGC && i === 1000) {
					majorGC();
				}
			}
			return acc;
		}
		// Warm up and compile pollLoop.
		for (var k = 0; k < 20; k++) pollLoop(200, false);
		pollLoop(20000, true);
	`))
	if err != nil {
		t.Fatalf("pollLoop: %v", err)
	}
	if v.Number() <= 0 {
		t.Fatalf("pollLoop returned %v, want > 0", v)
	}
	if !jitHasCompiled(r, "pollLoop") {
		t.Fatal("pollLoop was not compiled by the JIT")
	}
	if r.jit.pollSweeps == 0 {
		t.Fatal("expected jitPollSweep to run after engine-heap majorGC inside native loop")
	}
	if r.jit.pollHeapEpoch != r.heap.GCCycles() {
		t.Fatalf("jit.pollHeapEpoch = %d, want %d", r.jit.pollHeapEpoch, r.heap.GCCycles())
	}
}

// TestHeapJITActiveStackExactTrace verifies that traceActiveStack keeps live
// objects in active JIT frames alive across minor and major collections while
// allowing overwritten unreachable temporaries in the same frame to be
// reclaimed rather than pinned by stale stack words.
func TestHeapJITActiveStackExactTrace(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		function makeBox(x) {
			return { v: x, pad: [x, x + 1, x + 2, x + 3] };
		}
		function work(n) {
			var keep = makeBox(100);
			var sum = 0;
			for (var i = 0; i < n; i++) {
				var tmp = makeBox(i);
				sum += tmp.v + tmp.pad[1];
				if (i % 15 === 0) {
					minorGC();
				}
				if (i === 40) {
					majorGC();
				}
			}
			return keep.v + keep.pad[3] + sum;
		}
		// Warm up and trigger JIT compilation, then run with collections active.
		var r1 = work(60);
		var r2 = work(60);
		r1 === r2 && r1 === (100 + 103 + 60 * 59 + 60);
	`))
	if err != nil {
		t.Fatalf("active stack trace: %v", err)
	}
	if v != True {
		t.Fatalf("active stack trace returned %v, want true", v)
	}
	if !jitHasCompiled(r, "work") {
		t.Fatal("work was not compiled by the JIT")
	}

	// Allocate a watched object inside a JIT frame, overwrite it before
	// calling a JS callee that triggers majorGC(), and verify that
	// traceActiveStack's SafepointMap does not pin the overwritten dead
	// temporary while deadTemp is still active on the stack.
	var watched *heapWeakObj
	armed := false
	watchFn := r.NewFunction("watchObj", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
		if armed && len(args) > 0 && args[0].IsObject() {
			watched = watchObject(rt, args[0].Object())
		}
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("watchObj"), watchFn); err != nil {
		t.Fatalf("install watchObj: %v", err)
	}
	maybeGCFn := r.NewFunction("maybeGC", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		if armed {
			collectApart(rt)
			collectApart(rt)
		}
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("maybeGC"), maybeGCFn); err != nil {
		t.Fatalf("install maybeGC: %v", err)
	}
	if _, err := r.Run(compileForTest(t, `
		function triggerGC(d) {
			if (d > 0) return triggerGC(d - 1);
			maybeGC();
			return 1;
		}
		function deadTemp() {
			var a = { tag: 1 };
			watchObj(a);
			a = { tag: 2 };
			// Overwrite watchObj's call-window argument slot before triggering GC.
			watchObj(null);
			triggerGC(2);
			return a.tag;
		}
		for (var i = 0; i < 40; i++) deadTemp();
	`)); err != nil {
		t.Fatalf("warmup deadTemp: %v", err)
	}
	if !jitHasCompiled(r, "deadTemp") {
		t.Fatal("deadTemp was not compiled by the JIT")
	}
	armed = true
	v2, err := r.Run(compileForTest(t, `deadTemp()`))
	if err != nil {
		t.Fatalf("deadTemp: %v", err)
	}
	if v2.Number() != 2 {
		t.Fatalf("deadTemp returned %v, want 2", v2)
	}
	if watched == nil || watched.alive() {
		t.Fatal("overwritten dead object in JIT frame survived major GC")
	}
}

// TestHeapJITSliceStringSubstring verifies that stringgen's RoutineSubstring
// preserves the dereferenced parent pointer and ByteOffset when slicing a
// KindSliceString (regression for emitDerefRef destination/temp register
// aliasing).
func TestHeapJITSliceStringSubstring(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)

	v, err := r.Run(compileForTest(t, `
		function cut(s, a, b) {
			return s.substring(a, b);
		}
		var base = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789";
		// Slice >= 32 bytes produces a KindSliceString in the engine heap.
		var sliced = base.slice(10, 62);
		var ok = true;
		for (var i = 0; i < 40; i++) {
			if (cut(sliced, 0, 5) !== "abcde") ok = false;
			if (cut(sliced, 26, 32) !== "ABCDEF") ok = false;
			if (cut(sliced, 5, 45) !== "fghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRS") ok = false;
		}
		ok;
	`))
	if err != nil {
		t.Fatalf("slice substring: %v", err)
	}
	if v != True {
		t.Fatalf("slice substring returned %v, want true", v)
	}
	if !jitHasCompiled(r, "cut") {
		t.Fatal("cut was not compiled by the JIT")
	}
}

// TestHeapJITInlinedClosureUpvalueSurvivesMajorGCAndPark verifies that
// closures and their upvalue cells referenced by JIT feedback (fb.cl,
// fb.inlined, fb.made, fb.linked) stay properly traced and swept across
// repeated major GCs with line poisoning and heap verification enabled.
func TestHeapJITInlinedClosureUpvalueSurvivesMajorGCAndPark(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	r.heap.SetChecks(heap.Checks{Poison: true, VerifyHeap: true})
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		function makeAdder(seed) {
			var k = seed;
			return function add(x) { return x + k; };
		}
		function runWith(fn, n) {
			var s = 0;
			for (var i = 0; i < n; i++) s += fn(i);
			return s;
		}
		// Warm up and inline a closure capturing upvalue k, then replace it
		// across 3 major GCs so any dead upvalue cell on a retained line is
		// swept cleanly rather than left as a 2-color zombie in feedback.
		var f1 = makeAdder(7);
		var a1 = 0;
		for (var i = 0; i < 20; i++) a1 = runWith(f1, 10);
		f1 = null;
		majorGC();
		majorGC();
		majorGC();
		var f2 = makeAdder(11);
		var a2 = runWith(f2, 10);
		majorGC();
		majorGC();
		a1 === (45 + 70) && a2 === (45 + 110);
	`))
	if err != nil {
		t.Fatalf("inlined closure major GC: %v", err)
	}
	if v != True {
		t.Fatalf("inlined closure major GC returned %v, want true", v)
	}
}

// TestHeapJITRegExpNamedGroupsPoolGC verifies that the native JIT RegExp exec
// glue pops pooled match and groups objects into GC-rooted scratch slots
// (saveArrObj/saveGrpObj) before fillLoop allocates capture substrings. If a
// GC fires during fillLoop, traceObjectPool drains groupsPools, so deferring
// the pop until after fillLoop underflows pool.Count and faults on RefNull.
func TestHeapJITRegExpNamedGroupsPoolGC(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	r.heap.SetChecks(heap.Checks{Poison: true, VerifyHeap: true})

	v, err := r.Run(compileForTest(t, `
		function runSmall() {
			var re = /(?<prefix>[a-z]{16})-(?<mid>[0-9]{16})-(?<tail>[a-z]{16})/;
			var s = "abcdefghijklmnop-0123456789012345-qrstuvwxyzabcdef";
			var ok = 0;
			for (var i = 0; i < 4000; i++) {
				var m = re.exec(s);
				if (m && m.groups &&
					m.groups.prefix === "abcdefghijklmnop" &&
					m.groups.mid === "0123456789012345" &&
					m.groups.tail === "qrstuvwxyzabcdef") {
					ok++;
				}
			}
			return ok;
		}
		function runLarge() {
			var re = /(?<a1>\w+)-(?<a2>\w+)-(?<a3>\w+)-(?<a4>\w+)-(?<a5>\w+)-(?<a6>\w+)-(?<a7>\w+)-(?<a8>\w+)-(?<a9>\w+)-(?<a10>\w+)/;
			var s = "one11111111-two22222222-three333333-four4444444-five5555555-six66666666-seven777777-eight888888-nine9999999-ten00000000";
			var ok = 0;
			for (var i = 0; i < 600; i++) {
				var m = re.exec(s);
				if (m && m.groups && m.groups.a1 === "one11111111" && m.groups.a10 === "ten00000000") {
					ok++;
				}
			}
			return ok;
		}
		runSmall() === 4000 && runLarge() === 600;
	`))
	if err != nil {
		t.Fatalf("JIT named groups exec under GC: %v", err)
	}
	if v != True {
		t.Fatalf("JIT named groups exec under GC returned %v, want true", v)
	}
}

// TestJITMapIntoOldArray has a collection while a map's loop runs, inline in
// optimized code, make the array it fills old: each element stored after it is
// young, and is kept by the array.
func TestJITMapIntoOldArray(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function each(x, i) { if (i === 3) minorGC(); return "v" + x + "," + i }
		function mapped(a) { return a.map(each) }
		function kept(a) { const r = []; for (let i = 0; i < 30; i++) r.push(a.filter((x, i) => { if (i === 3) minorGC(); return x.length > 0 })); return r }
		const from = Array.from({ length: 40 }, (_, i) => i * 7);
		function run(n) {
			let s = 0;
			for (let i = 0; i < n; i++) {
				const m = mapped(from);
				minorGC();
				for (let k = 0; k < m.length; k++) if (m[k] !== "v" + from[k] + "," + k) s++;
				s += m.length;
			}
			const names = mapped(from), k = kept(names);
			minorGC();
			return s + k.map(a => a.join()).join().length
		}
	`
	r := jitAgreesForTestMade(t, Config{}, jitStressConfig{}, func(r *Runtime) { installHeapGC(t, r) }, setup, "run(20)", "run(20)", "run(20)", "run(20)")
	if !jitHasCompiled(r, "mapped") && !jitHasCompiled(r, "run") {
		t.Error("the map ran in no optimized code")
	}
}

// TestJITCellsSlabOfAPoolStays: the memory of cells whose blocks wait in
// their pool stays when what is not in use is let go, and over a turn's end,
// since the frame that takes a block is all that will refer to it. A collection
// empties the pool, and the slab goes with its blocks.
func TestJITCellsSlabOfAPoolStays(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTest(t, cellsSetup, "drive(300)")
	e := jitCodeEntryNamedForTest(r, "mk")
	if e == nil || e.cellsPool == nil {
		t.Fatal("mk has no pool")
	}
	pool := e.cellsPool
	// A cycle of Go's while drive ran has the next run collect: this one.
	if _, err := r.Run(compileForTest(t, "0")); err != nil {
		t.Fatal(err)
	}
	r.jitFillCells(pool)
	cycles := r.heap.GCCycles()
	has := func() bool {
		return slices.ContainsFunc(r.jit.cellsSlabs, func(sl cellsSlab) bool {
			return unsafe.Pointer(unsafe.SliceData(sl.cells)) == pool.Objects[0]
		})
	}
	for range 3 * cellsSlabsLeast {
		r.jitPinCellsSlab(make([]upvalue, 4), nil)
	}
	if !has() {
		t.Error("the slab of a pool with blocks left was let go")
	}
	if n := len(r.jit.cellsSlabs); n > cellsSlabsLeast {
		t.Errorf("%d slabs stay, of %d nothing refers to", n, 3*cellsSlabsLeast)
	}
	if v, err := r.Run(compileForTest(t, "1")); err != nil || v.Number() != 1 {
		t.Fatal(v, err)
	}
	if collected := r.heap.GCCycles() != cycles; collected != (pool.Count == 0) {
		t.Errorf("%d blocks wait after a turn, collected %t", pool.Count, collected)
	} else if !collected && !has() {
		t.Error("the slab of a pool with blocks left was let go at a turn's end")
	}
	pool.Count = 0
	r.jitLetCellsSlabsGo()
	if has() {
		t.Error("the slab of an empty pool stays")
	}
}

// TestJITPinnedCodeKeepsWhatItNames: code with a pin on it, which a level of
// it that has left may leave behind, keeps the objects it names though its
// function and they are garbage else. The cache let go of it in the collection
// that found them dead, the pin kept it among the retired, and the next
// collection visited what the memory was by then.
func TestJITPinnedCodeKeepsWhatItNames(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress = jitStressConfig{threshold: true}
	if _, err := r.Run(compileForTest(t, `var P = {k: 1}, o = Object.create(P);
		function f(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.k; return s }
		for (var i = 0; i < 40; i++) f(o, 100)`)); err != nil {
		t.Fatal(err)
	}
	fv, err := r.GetProp(Obj(r.Global()), r.Intern("f"))
	if err != nil {
		t.Fatal(err)
	}
	e := r.jit.regCache[r.jitRegKeyOf(r.objFn(fv.Object()).closure)]
	if e == nil || e.code == nil || e.keep == nil || len(e.keep.holders) == 0 {
		t.Fatal("f has no code that names an object")
	}
	e.pins++
	if _, err := r.Run(compileForTest(t, `f = o = P = undefined`)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		collectApart(r)
	}
	for _, o := range e.keep.holders {
		if o != 0 && r.heap.Poisoned(heap.Ref(o)) {
			t.Errorf("object %#x, which pinned code names, is gone", uint32(o))
		}
	}
	e.pins--
	r.jit.regDropGone()
	r.jit.regUnpinLeft()
}

// TestJITCollectionUnderAView collects while Go goes on with a comparison that a
// native callee left to it once an operand's valueOf had answered, for which Go has views
// of the run's levels: what the run's own level has spilled over its call is
// found by that call's map, not by the comparison's.
func TestJITCollectionUnderAView(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		class Num { constructor(n) { this.n = n } valueOf() { return this.n } }
		class Late { constructor(n) { this.n = n } valueOf() { return {} } toString() { collect(); return String(this.n) } }
		function low(v, w) { let r = 0; while (v < w) { if (++r > 2) break } return r }
		var pairs = [[new Num(1), new Late(2)], [new Num(3), new Late(2)], [new Num(4), new Late(5)]];
		function one(v, w) { try { return live(v, w) } catch (e) { return -1 } }
		function live(v, w) { let r = 0; for (let i = 0; i < 2; i++) r += low(v, w); return r / 2 }
		function run(n) {
			const a = pairs[0], b = pairs[1], c = pairs[2], all = pairs.slice();
			let s = 0;
			for (let i = 0; i < n; i++) for (const p of all) { s += one(p[0], p[1]); s += a.length + b.length + c.length + all.length }
			return s
		}`
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.noInline = func(*bytecode.Function) bool { return true } })
	r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
	r.SetJITWarmUp(8, 8)
	r.jitBackground = jitOnSpot
	armed, made := false, 0
	collect := r.NewFunction("collect", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		if armed {
			if rt.jit.viewRunsUp != 0 {
				made++
			}
			collectBelow(rt, rt.heap.CollectMajor)
		}
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("collect"), collect); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	for _, armed = range []bool{false, true} {
		v, err := r.Run(compileForTest(t, "run(40)"))
		if err != nil || v.Number() != 40*33 {
			t.Fatalf("collecting %v: run(40) = %v, %v, want %d", armed, v.Number(), err, 40*33)
		}
	}
	if made == 0 {
		t.Error("no collection was made under a view")
	}
}

// TestJITMegaAdditionOfADeadLayout: an addition the megamorphic cache holds
// goes with the layout it leads to, though the layout added to lives. That
// layout's place was soon another's, and an object given x had the names of
// the other: {a0: 1} for {x: 1}.
func TestJITMegaAdditionOfADeadLayout(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.SetJITWarmUp(8, 8)
	r.jitBackground = jitOnSpot
	had := 0
	look := r.NewFunction("look", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		additions := func(f func(from, next *shape)) {
			if rt.jit.mega == nil {
				return
			}
			for i := range rt.jit.mega {
				if e := &rt.jit.mega[i]; e.Shape != 0 && e.Index&abi.MegaAbsent != 0 && e.Next != 0 {
					f(rt.shapeByID(e.Shape), megaAdded(e))
				}
			}
		}
		additions(func(from, next *shape) { had++ })
		collectApart(rt)
		additions(func(from, next *shape) {
			if next.recordDead {
				t.Errorf("the addition to layout %d stays, of a layout that is gone", from.recordID)
			}
		})
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("look"), look); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, `
		class Made {}
		var kept = [];
		function made(k) { const o = new Made(); for (let j = 0; j < k; j++) o['a' + j] = j; return o }
		function put(o, v) { for (let i = 0; i < 2; i++) v += i; o.x = v; return o }
		function warm(n) { let s = 0; for (let i = 0; i < n; i++) for (let k = 11; k >= 0; k--) s += put(made(k), i).x; return s }
		for (let k = 0; k < 12; k++) kept.push(made(k));
		warm(300);
		look();
		let bad = 0;
		for (let i = 0; i < 20; i++) {
			for (let k = 0; k < 12; k++) kept.push(Object.assign(made(k), {['y' + i]: 1}));
			for (let k = 0; k < 12; k++) if (!Object.hasOwn(put(made(k), i), 'x')) bad++;
		}
		bad`))
	if err != nil || v.Number() != 0 {
		t.Errorf("%v objects given x have none (%v)", v.Number(), err)
	}
	if had == 0 {
		countErrorf(t, "the megamorphic cache had no addition")
	}
}

// TestJITCollectionUnderAMadeFrame collects while a callee that code inlined
// has a frame Go made for script to read: what is in it stays, though the code
// has done with it -- the function g was given, which its arguments show, and
// the receiver a stack trace names m's class by.
func TestJITCollectionUnderAMadeFrame(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true, NodeQuirks: true})
	r.heap.SetChecks(heap.Checks{Stress: heap.StressMajor})
	got, want := stressRun(t, r, `
		var got = {}, seen = [];
		function big() { var t = 0; for (var i = 0; i < 3; i++) t += i; return t }
		function args(f) {
			var a
			try { a = f.arguments } catch (e) { seen.push(e.name); return 1 }
			seen.push(a.length + typeof a[0])
			return big()
		}
		function g(f) { args(g); return f(1) }
		function made(k) { return g(x => x + k) }
		function trace() { seen.push(new Error('b').stack.split('\n')[2].trim().split(' ')[1]); return big() }
		class P { m(n) { return trace(n) + 1 } }
		function viaP(p, n) { return p.m(n) }
		function run(n) {
			for (var i = 0, t = 0; i < n; i++) {
				t += made(i) + viaP(new P(), i)
				got[seen.join()] = 1
				seen = []
			}
			return t
		}
		run(3000);
		Object.keys(got).sort().join(' ')`), "1function,P.m"
	if got != want {
		t.Errorf("the frames showed %s, want %s", got, want)
	}
}

// TestForInCursorIsRemembered: native code's start of a for...in writes what
// the loop walks into the runtime's last cursor. An old one, which a loop
// inside the loop then takes the place of, is seen by the minor collections
// after all the same.
func TestForInCursorIsRemembered(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{Poison: true}}})
	r.SetJITBackground(false)
	collect := r.NewFunction("collect", 0, func(*Runtime, Value, []Value) (Value, error) {
		collectBelow(r, r.heap.CollectMinor)
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("collect"), collect); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, `
		function fill() { const a = []; for (let i = 0; i < 40; i++) a.push({ i, s: "fill" + i }); return a.length }
		function inner() { let s = ""; for (const k in { x: 1, y: 2 }) s += k; return s }
		function make(i) { return { a: i, b: i, c: i } }
		function outer(i, deep) {
			let s = "";
			for (const k in make(i)) {
				s += k;
				if (deep) { s += inner(); collect(); fill() }
			}
			return s;
		}
		for (let i = 0; i < 300; i++) { outer(i, false); if (i % 50 === 0) collect() }
		const out = [];
		for (let i = 0; i < 4; i++) { outer(i, false); collect(); out.push(outer(i, true)) }
		out.join()`))
	if err != nil {
		t.Fatal(err)
	}
	const one = "axybxycxy"
	if got, want := r.strGo(v.String()), strings.Join([]string{one, one, one, one}, ","); got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

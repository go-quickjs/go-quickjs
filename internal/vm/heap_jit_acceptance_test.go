//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

func init() { compiledForTest = jitHasCompiled }

// installHeapGC installs minorGC() and majorGC() host functions on r's global
// object so JIT-compiled scripts can trigger StickyImmix minor and major
// collections directly from native calls, exits, and callbacks without touching
// Go's process-wide runtime.GC.
// jitHasCompiled reports whether r has installed compiled native code for a
// function named name in r.jit.regCache.
func jitHasCompiled(r *Runtime, name string) bool {
	if r.jit == nil {
		return false
	}
	for key, e := range r.jit.regCache {
		if fn := key.Value(); fn != nil && fn.Name == name && e != nil && e.code != nil {
			return true
		}
	}
	return false
}

// TestHeapCodeCycleDropped verifies the compiled-code cycle
// collection invariant (docs/engine-heap-design.md, "Compiled code"):
// compiled JIT code that embeds references to its own function (a recursive
// closure whose code guards or calls itself) does not form an uncollectible
// cycle and is freed together with the function on major collection.
func TestHeapCodeCycleDropped(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)

	v, err := r.Run(compileForTest(t, `
		var holder = (function() {
			function selfRec(n) {
				if (n <= 0) return 0;
				return 1 + selfRec(n - 1);
			}
			for (let i = 0; i < 40; i++) selfRec(10);
			return selfRec;
		})();
		holder;
	`))
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	if !jitHasCompiled(r, "selfRec") {
		t.Fatal("selfRec was not compiled by the JIT")
	}
	w := watchObject(r, v.Object())
	v = Undefined

	if _, err := r.Run(compileForTest(t, `holder = null;`)); err != nil {
		t.Fatalf("drop holder: %v", err)
	}
	r.heap.CollectMajor()
	r.heap.CollectMajor()
	if w.alive() {
		t.Fatal("self-referencing JIT-compiled closure survived major GC")
	}
	if jitHasCompiled(r, "selfRec") {
		t.Fatal("selfRec's compiled code survived after selfRec was collected")
	}
}

// TestHeapOpenCellInNativeFrame verifies the open-cell tracing
// invariant (docs/engine-heap-design.md, "The value stack"):
// JIT code entered at a hot loop (OSR or hot call) with a captured variable
// assigned inside the loop keeps the variable's young heap object alive across
// minor and major collections during the loop and after the function returns.
func TestHeapOpenCellInNativeFrame(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		let reader;
		function loopCapture(n) {
			let box = { tag: -1 };
			reader = () => box;
			let sum = 0;
			for (let i = 0; i < n; i++) {
				box = { tag: i * 3 + 1 };
				if (i === n - 5) minorGC();
				if (i === n - 2) majorGC();
				sum += box.tag;
			}
			return sum;
		}
		// Warm up and run so the loop enters compiled native code.
		let s1 = loopCapture(200);
		let s2 = loopCapture(500);
		majorGC();
		reader().tag * 1000000 + s2;
	`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !jitHasCompiled(r, "loopCapture") {
		t.Fatal("loopCapture was not compiled by the JIT")
	}
	// Expected: sum_{i=0}^{499} (3i+1) = 3*(499*500/2) + 500 = 374750; last tag = 499*3+1 = 1498.
	want := float64(1498*1000000 + 374750)
	if v.Number() != want {
		t.Fatalf("got %v, want %v", v.Number(), want)
	}
	// Another major GC after the frame exited must still keep the closed cell's object.
	r.heap.CollectMajor()
	got, err := r.Run(compileForTest(t, `reader().tag`))
	if err != nil {
		t.Fatalf("post-GC read: %v", err)
	}
	if got.Number() != 1498 {
		t.Fatalf("post-GC reader().tag = %v, want 1498", got.Number())
	}
}

// TestHeapSavedRegisters verifies the saved-register snapshot
// invariant (docs/engine-heap-design.md, "The value stack"):
// live registers of every kind — float64, int32, 64-bit BigInts whose raw bit
// patterns match NaN-box tags, young objects, and strings — remain exact across
// Go calls that trigger minor and major collections, and a subsequent
// interpreter frame covering the same stack slots collects cleanly without
// decoding any raw register snapshot word as a heap reference.
func TestHeapSavedRegisters(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	if !r.jitEnabled {
		t.Skip("no code is compiled where no collection reads the goroutine's stack")
	}
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		function withSaved(a, b, tagObjBits, tagRecBits, s, doGC) {
			let f = a * 1.5 + 0.25;
			let k = (a | 0) ^ (b | 0);
			let obj = { v: a + b };
			let b1 = tagObjBits + 1n;
			let b2 = tagRecBits + 2n;
			if (doGC) {
				minorGC();
				majorGC();
			}
			let c = s.charCodeAt(1);
			return (f === a * 1.5 + 0.25) &&
				(k === ((a | 0) ^ (b | 0))) &&
				(obj.v === a + b) &&
				(b1 === tagObjBits + 1n) &&
				(b2 === tagRecBits + 2n) &&
				(c === 98);
		}
		const patObj = 0xFFF9010000001234n;
		const patRec = 0xFFF8000700000042n;
		let ok = true;
		for (let i = 0; i < 60; i++) {
			if (!withSaved(i, i + 7, patObj, patRec, "abc", i >= 50)) ok = false;
		}
		// Cover the same ValueStack slots with an interpreter frame and collect.
		function cover(x) {
			let t0 = x, t1 = x + 1, t2 = x + 2, t3 = x + 3;
			majorGC();
			return t0 + t1 + t2 + t3;
		}
		ok && cover(10) === 46;
	`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !v.BoolValue() {
		t.Fatal("saved register values corrupted across GC")
	}
	if !jitHasCompiled(r, "withSaved") {
		t.Fatal("withSaved was not compiled by the JIT")
	}
}

// TestHeapExitMakesObjects verifies the exit-materialization
// invariant (docs/engine-heap-design.md, "Maps of native frames"):
// an exit that materializes three escape-analyzed (unmade) objects right below
// the minor-GC trigger collects before or after materialization, never partway
// through, and both virtual-object markers and real heap Refs below 64 Ki held
// in the same exit frame are restored to their exact objects.
func TestHeapExitMakesObjects(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)

	// Use an immortal 1-char string ("a") whose compressed Ref lies below 65,536
	// so it exercises the low-Ref vs VirtualWord boundary in exit descriptions,
	// and verify abi.IsVirtualWord distinguishes virtual markers from low Refs.
	lowVal, err := r.Run(compileForTest(t, `var lowStr = "a"; lowStr;`))
	if err != nil {
		t.Fatalf("read lowStr: %v", err)
	}
	lowRef := uint32(lowVal.String())
	if lowRef == 0 || lowRef >= 65536 {
		t.Fatalf("lowStr ref = %d, expected in (0, 65536)", lowRef)
	}
	if _, _, ok := abi.IsVirtualWord(uint64(lowVal)); ok {
		t.Fatalf("lowStr (%#x) misclassified as virtual word", uint64(lowVal))
	}
	if _, _, ok := abi.IsVirtualWord(heap.TagObject | uint64(lowRef)); ok {
		t.Fatalf("low object Ref (%#x) misclassified as virtual word", heap.TagObject|uint64(lowRef))
	}
	if id, inline, ok := abi.IsVirtualWord(abi.VirtualWord(3, 1)); !ok || id != 3 || inline != 1 {
		t.Fatalf("VirtualWord(3, 1) decoded as (%d, %d, %v), want (3, 1, true)", id, inline, ok)
	}
	lowVal = Undefined

	if _, err := r.Run(compileForTest(t, `
		function makeThree(n, bail) {
			let s = 0;
			for (let i = 0; i < n; i++) {
				let o1 = { a: i, b: 1 };
				let o2 = { a: i, b: 2 };
				let o3 = { a: i, b: 3 };
				if (bail && i === n - 1) {
					// Exit with three virtual objects plus the low-Ref value live.
					return [o1, o2, o3, lowStr];
				}
				s += o1.a + o2.b + o3.b;
			}
			return s;
		}
		for (let i = 0; i < 20; i++) makeThree(50, false);
	`)); err != nil {
		t.Fatalf("warmup: %v", err)
	}
	if !jitHasCompiled(r, "makeThree") {
		countFatalf(t, "makeThree was not compiled by the JIT")
	}

	v, err := r.Run(compileForTest(t, `
		// Position allocSinceMinor just below the 4 MiB MinorTrigger so
		// materializing three virtual objects crosses the trigger during exit.
		let res = null;
		for (let k = 0; k < 4; k++) {
			let filler = "x".repeat((4 << 20) - 256);
			let out = makeThree(k + 11, true);
			let last = k + 10;
			if (out[0].a !== last || out[0].b !== 1 ||
				out[1].a !== last || out[1].b !== 2 ||
				out[2].a !== last || out[2].b !== 3 ||
				out[3] !== lowStr || filler.length === 0) {
				res = "mismatch at " + k;
				break;
			}
		}
		res === null;
	`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !v.BoolValue() {
		t.Fatal("exit object materialization failed")
	}
	if r.heap.MemoryStats().MinorGCs == 0 {
		countFatalf(t, "expected at least one minor GC during exit materialization")
	}
}

// TestHeapInlinedCalleeInExit verifies the inlined-callee exit
// invariant (docs/engine-heap-design.md, "Compiled code"):
// JIT code inlines callee K read from o.f; inside the inlined body, o.f is set
// to null and a major collection runs, then the code leaves via a deopt exit;
// K's closure survives (kept alive by the running frame's compiled code) and
// its materialized interpreter frame runs to completion.
func TestHeapInlinedCalleeInExit(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	if !r.jitEnabled {
		t.Skip("no code is compiled where no collection reads the goroutine's stack")
	}
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		function makeRunner() {
			let o = {
				f: function K(holder, dropAndBail, x) {
					if (dropAndBail) {
						holder.f = null;
						majorGC();
						// Type change forces an exit inside inlined K.
						return x.val + 100;
					}
					return x + 1;
				}
			};
			function caller(h, flag, x) {
				return h.f(h, flag, x);
			}
			for (let i = 0; i < 80; i++) {
				caller(o, false, i);
			}
			return caller(o, true, { val: 42 });
		}
		makeRunner();
	`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if v.Number() != 142 {
		t.Fatalf("got %v, want 142", v.Number())
	}
	if !jitHasCompiled(r, "caller") {
		t.Fatal("caller was not compiled by the JIT")
	}
}

// TestHeapRunningCodeGuards verifies the running-code guard rooting
// invariant (docs/engine-heap-design.md, "Compiled code"):
// while a loop is executing natively with a shape guard that only the running
// code references, a Go call collects and allocates an unrelated layout; the
// guarded shape's recordID is not reused for the new layout, so the new object
// is never mistaken for the first shape.
func TestHeapRunningCodeGuards(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		function readX(arr, swapAt) {
			let s = 0;
			for (let i = 0; i < arr.length; i++) {
				if (i === swapAt) {
					arr[i] = null;
					majorGC();
					// Allocate many fresh layouts to try to reuse any swept shape ID.
					for (let j = 0; j < 20; j++) {
						let tmp = {};
						tmp["other_" + j] = 999;
					}
					arr[i] = { otherA: 777, otherB: 888 };
				}
				let v = arr[i].x;
				if (v !== undefined) s += v;
			}
			return s;
		}
		// Warm up on a transient shape { x, y }.
		for (let w = 0; w < 60; w++) {
			readX([{ x: 1, y: 2 }, { x: 2, y: 3 }], -1);
		}
		// Drop all instances of { x, y } except the single one replaced mid-loop.
		let arr = [{ x: 5, y: 6 }, { x: 10, y: 20 }];
		readX(arr, 1);
	`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if v.Number() != 5 {
		t.Fatalf("got %v, want 5 (new layout must not match guarded {x,y} shape)", v.Number())
	}
	if !jitHasCompiled(r, "readX") {
		t.Fatal("readX was not compiled by the JIT")
	}
}

// TestHeapRetiredCodeExit verifies the retired-code exit invariant
// (docs/engine-heap-design.md, "Compiled code"):
// compiled code with K inlined calls a native callee that invalidates a
// dependency (retiring the caller's code) and drops K, optionally recompiling
// the caller's template before returning; on return, the retired code exits,
// reserves room for unmade objects (triggering GC), materializes K's frame,
// and runs K to completion.
func TestHeapRetiredCodeExit(t *testing.T) {
	t.Parallel()
	for _, recompile := range []bool{false, true} {
		t.Run(fmt.Sprintf("recompile=%v", recompile), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true})
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			r.SetJITWarmUp(1, 1)
			installHeapGC(t, r)

			src := fmt.Sprintf(`
				var dep = 10;
				var box = {
					k: function K(trigger, n) {
						let u1 = { a: n + 1 };
						let u2 = { b: n + 2 };
						let d = inner(trigger);
						if (trigger) {
							// Materialize unmade objects u1, u2 on deopt exit.
							return u1.a + u2.b + d + dep;
						}
						return u1.a + u2.b + d;
					}
				};
				function inner(trigger) {
					if (trigger) {
						// Mutate global dependency & drop box.k; trigger GC.
						dep = 500;
						box.k = null;
						majorGC();
						if (%v) {
							// Drive outer again on a new holder to compile fresh code
							// for outer's template while the retired code is on stack.
							let alt = { k: function(t, x) { return x; } };
							for (let i = 0; i < 40; i++) outer(alt, false, i);
						}
						return 7;
					}
					return 3;
				}
				function outer(h, trigger, n) {
					return h.k(trigger, n) + dep;
				}
				for (let i = 0; i < 80; i++) outer(box, false, i);
				let filler = "x".repeat((4 << 20) - 2048);
				let ans = outer(box, true, 10);
				filler.length > 0 ? ans : -1;
			`, recompile)

			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			// u1.a (11) + u2.b (12) + d (7) + dep (500) + outer's dep (500) = 1030.
			if v.Number() != 1030 {
				t.Fatalf("got %v, want 1030", v.Number())
			}
			if !jitHasCompiled(r, "outer") {
				t.Fatal("outer was not compiled by the JIT")
			}
		})
	}
}

// TestHeapTypedCodeUsers verifies the typed-code closure lifetime
// invariant (docs/engine-heap-design.md, "Compiled code"):
// when closures backed by typed/specialized JIT code die and their engine-heap
// Refs are reused by unrelated newly allocated closures or objects, the new
// closures do not inherit stale typed code or trigger erroneous recompilation
// for the dead closures' slots.
func TestHeapTypedCodeUsers(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		function makeTypedSum(arr) {
			return function sumTyped(n) {
				let s = 0;
				for (let i = 0; i < n; i++) s = (s + arr[i]) | 0;
				return s;
			};
		}
		let fns = [];
		for (let k = 0; k < 20; k++) {
			let a = new Int32Array(32);
			for (let i = 0; i < 32; i++) a[i] = i + k;
			let f = makeTypedSum(a);
			for (let w = 0; w < 20; w++) f(32);
			fns.push(f);
		}
		// Drop all specialized closures and collect so their Refs recycle.
		fns = null;
		majorGC();
		majorGC();
		// Allocate unrelated closures into the recycled heap lines.
		let others = [];
		for (let k = 0; k < 40; k++) {
			let tag = "s" + k;
			others.push(function otherFn(x) { return tag + ":" + x; });
		}
		let ok = true;
		for (let k = 0; k < others.length; k++) {
			if (others[k](k) !== "s" + k + ":" + k) ok = false;
		}
		ok;
	`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !v.BoolValue() {
		t.Fatal("recycled closures produced wrong results after typed closures were collected")
	}
}

// TestHeapDerivedPointerSafepoint verifies the derived-pointer
// safepoint invariant (docs/engine-heap-design.md, "Maps of native frames"):
// property and array element stores executed natively across a Go call that
// triggers minor and major collections write to the exact target object/array
// and keep newly stored young objects alive across subsequent collections.
func TestHeapDerivedPointerSafepoint(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		function mutateAcrossGC(obj, arr, n) {
			for (let i = 0; i < n; i++) {
				let child = { id: i * 2 + 1 };
				if (i === n - 3) minorGC();
				if (i === n - 2) majorGC();
				obj.last = child;
				arr[i & 15] = child;
			}
			return obj.last.id + arr[(n - 1) & 15].id;
		}
		let obj = { last: null };
		let arr = new Array(16).fill(null);
		let res = 0;
		for (let round = 0; round < 40; round++) {
			res = mutateAcrossGC(obj, arr, 64);
		}
		majorGC();
		res === (63 * 2 + 1) * 2 && obj.last.id === 127 && arr[15].id === 127;
	`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !v.BoolValue() {
		t.Fatal("property/element store across GC safepoint corrupted target")
	}
	if !jitHasCompiled(r, "mutateAcrossGC") {
		t.Fatal("mutateAcrossGC was not compiled by the JIT")
	}
}

// TestHeapCompileJobRoots verifies the background-compile root
// registration invariant (docs/engine-heap-design.md, "Background compiles"):
// running minor and major collections while background JIT compile jobs are
// in flight and being installed keeps every heap reference embedded in the
// installed code alive and race-free.
func TestHeapCompileJobRoots(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	r.SetJITBackground(true)
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		function Node(k, v) { this.k = k; this.v = v; }
		function readNode(n) { return n.k * 3 + n.v; }
		function workBg(n) {
			let s = 0;
			for (let i = 0; i < n; i++) {
				let node = new Node(i, i + 1);
				s = (s + readNode(node)) % 1000003;
				if ((i & 63) === 31) minorGC();
				if ((i & 127) === 63) majorGC();
			}
			return s;
		}
		let first = workBg(300);
		let ok = true;
		for (let round = 0; round < 10; round++) {
			majorGC();
			if (workBg(300) !== first) ok = false;
		}
		ok;
	`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !v.BoolValue() {
		t.Fatal("background-compiled function diverged across GCs")
	}
	if r.jit.bgSubmitted == 0 {
		t.Fatal("expected at least one background compile job")
	}
	// Verify every installed entry's constant/pool/shape references survive another major GC.
	r.heap.CollectMajor()
	got, err := r.Run(compileForTest(t, `workBg(300)`))
	if err != nil {
		t.Fatalf("post-GC workBg: %v", err)
	}
	if math.IsNaN(got.Number()) || got.Number() == 0 {
		t.Fatalf("unexpected post-GC workBg result: %v", got)
	}
}

// TestHeapCompileJobSnapshotTargetsPinned verifies that young function objects
// captured in a background compile's snapshot (call caches, call feeds, inline
// targets, and cloned learned-call lists) remain pinned in jitRegJob.list
// across minor and major collections while the worker compiles and after
// installation, without racing against sweepJITLearnedWeak.
func TestHeapCompileJobSnapshotTargetsPinned(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	r.jitState().unavailable = true
	if _, err := r.Run(compileForTest(t, `
		function makeAdder(k) {
			return function add(x) { return x + k; };
		}
		function applyTwo(fn, a, b) {
			let s = 0;
			for (let i = 0; i < 4; i++) {
				s += fn(a + i) + fn(b + i);
			}
			return s;
		}
		var youngFn = makeAdder(7);
		for (let i = 0; i < 20; i++) {
			applyTwo(youngFn, i, i + 1);
		}
	`)); err != nil {
		t.Fatalf("warmup: %v", err)
	}
	r.jitState().unavailable = false
	r.jitStress = jitStressConfig{background: true, checks: 20}

	cl := jitGlobalClosureForTest(r, "applyTwo")
	key := r.jitRegKeyOf(cl)
	// Trigger handover to a background worker with youngFn in the snapshot.
	for i := 0; i < 16 && r.jit.regPendingJobs[key] == nil; i++ {
		if _, err := r.Run(compileForTest(t, `applyTwo(youngFn, 1, 2)`)); err != nil {
			t.Fatalf("submit call %d: %v", i, err)
		}
	}
	if r.jit.regPendingJobs[key] == nil {
		countSkipf(t, "expected pending background compile job for applyTwo")
	}

	// Drop all JS references to youngFn while the background worker compiles,
	// then run minor and major GCs and verify the heap.
	if _, err := r.Run(compileForTest(t, `
		youngFn = null;
		let junk = [];
		for (let i = 0; i < 200; i++) junk.push({ a: i, b: i + 1 });
		junk = null;
	`)); err != nil {
		t.Fatalf("drop youngFn: %v", err)
	}
	r.heap.CollectMinor()
	r.heap.VerifyHeap()
	r.heap.CollectMajor()
	r.heap.VerifyHeap()

	// Drive enough checks for the background compile to install, then verify
	// that every holder copied into the installed entry's keep is live.
	var last Value
	for i := 0; i < 40 && r.jit.regPendingJobs[key] != nil; i++ {
		var err error
		last, err = r.Run(compileForTest(t, `applyTwo(makeAdder(3), 1, 2)`))
		if err != nil {
			t.Fatalf("drain call %d: %v", i, err)
		}
	}
	if r.jit.regPendingJobs[key] != nil {
		countFatalf(t, "background compile job did not install")
	}
	if got := last.Number(); got != 48 {
		t.Fatalf("applyTwo(makeAdder(3), 1, 2) = %v, want 48", got)
	}
	r.heap.CollectMinor()
	r.heap.VerifyHeap()
	r.heap.CollectMajor()
	r.heap.VerifyHeap()
}

// TestHeapStackHighWaterNative verifies the native-code clause of
// TestHeapStackHighWater (docs/engine-heap-design.md, "ValueStack and open
// cells"): an operand X behind the frame of a native Go call is dropped after
// a collection inside the call; a second call with fewer operands collects;
// an interpreter window covers the stale slot unwritten; and a third major
// collection reclaims X without visiting the stale slot.
func TestHeapStackHighWaterNative(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		var target = { secret: 42 };
		function wideNative(a, b, c, d, e, doGC) {
			let s = a.secret + b + c + d + e;
			if (doGC) majorGC();
			return s;
		}
		function narrowNative(doGC) {
			if (doGC) majorGC();
			return 1;
		}
		function coverInterp() {
			let v0, v1, v2, v3, v4, v5;
			majorGC();
			return 0;
		}
		for (let i = 0; i < 60; i++) {
			wideNative(target, 1, 2, 3, 4, false);
			narrowNative(false);
		}
		wideNative(target, 1, 2, 3, 4, true);
		target;
	`))
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	w := watchObject(r, v.Object())
	v = Undefined

	if _, err := r.Run(compileForTest(t, `
		target = null;
		narrowNative(true);
		coverInterp();
	`)); err != nil {
		t.Fatalf("collect: %v", err)
	}
	r.heap.CollectMajor()
	if w.alive() {
		t.Fatal("target survived major GC via stale native operand slot")
	}
	// Sanity-check heap verification passes cleanly.
	if r.heap.MemoryStats().MajorGCs == 0 {
		t.Fatal("expected major collections")
	}
	_ = heap.RefNull
}

// TestHeapParkedCodeDeadShapeNotUnparked verifies that when a parked JIT entry
// references a *shape whose engine-heap shapeRecord is collected by a major GC
// (even while Go's GC still keeps the Go *shape struct alive), sweepJITWeak
// marks the parked entry dead and jitRegUnpark drops and recompiles it instead
// of unparking machine code with a stale RecordShape ID.
func TestHeapParkedCodeDeadShapeNotUnparked(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	if !r.jitEnabled {
		t.Skip("no code is compiled where no collection reads the goroutine's stack")
	}
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)

	if _, err := r.Run(compileForTest(t, `
		var tmpProto = {};
		function makeObj(p, a, b, n) {
			let o;
			for (let i = 0; i < n; i++) {
				o = Object.create(p);
				o.uniqueParkedPropA = a + i;
				o.uniqueParkedPropB = b + i;
			}
			return o;
		}
	`)); err != nil {
		t.Fatalf("define: %v", err)
	}
	callMake := compileForTest(t, `makeObj(tmpProto, 1, 2, 20);`)
	for range 20 {
		if _, err := r.Run(callMake); err != nil {
			t.Fatalf("warmup: %v", err)
		}
	}
	if len(r.jit.regCache) == 0 {
		t.Fatal("expected compiled makeObj entry in regCache")
	}

	// Drop the custom prototype, park all compiled code, then run a major
	// engine-heap GC so the unreferenced tmpProto shapes are killed on the
	// engine heap while their Go *shape structs remain reachable through weak
	// pointers.
	if _, err := r.Run(compileForTest(t, `tmpProto = null;`)); err != nil {
		t.Fatalf("drop proto: %v", err)
	}
	r.jit.jitRegPark()
	if len(r.jit.regParked) == 0 {
		t.Fatal("expected parked entry after jitRegPark")
	}
	var parkedMakeObj *jitRegEntry
	for key, e := range r.jit.regParked {
		if fn := key.Value(); fn != nil && fn.Name == "makeObj" {
			parkedMakeObj = e
			break
		}
	}
	if parkedMakeObj == nil {
		t.Fatal("makeObj entry was not parked")
	}
	r.heap.CollectMajor()
	r.heap.VerifyHeap()
	if !parkedMakeObj.parked.heapDead {
		t.Fatal("parked makeObj entry remained alive after its shapeRecord died in major GC")
	}

	// Reuse freed shape IDs with unrelated shapes, then invoke makeObj again;
	// it must reject the dead parked entry, recompile cleanly, and produce
	// valid objects whose keys and values match.
	v, err := r.Run(compileForTest(t, `
		let churn = [];
		for (let i = 0; i < 32; i++) {
			let d = {};
			d["churnProp_" + i] = i;
			churn.push(d);
		}
		let res = makeObj({}, 10, 20, 1);
		Object.keys(res).join(",") + ":" + (res.uniqueParkedPropA + res.uniqueParkedPropB);
	`))
	if err != nil {
		t.Fatalf("after unpark rejection: %v", err)
	}
	if got := r.strCopyGo(v.String()); got != "uniqueParkedPropA,uniqueParkedPropB:30" {
		t.Fatalf("makeObj result = %q, want %q", got, "uniqueParkedPropA,uniqueParkedPropB:30")
	}
	r.heap.CollectMinor()
	r.heap.VerifyHeap()
	r.heap.CollectMajor()
	r.heap.VerifyHeap()
}

// TestHeapSavedRegistersLeaveNoWord: once a call of Go that saves every
// register is over, what it saved them in holds none of their words. A later
// frame laid there may read as a value a slot nothing has written, and a
// BigInt's 64 bits, or a reference whose object is gone since, are none.
func TestHeapSavedRegistersLeaveNoWord(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	if !r.jitEnabled {
		t.Skip("no code is compiled where no collection reads the goroutine's stack")
	}
	r.SetJITWarmUp(1, 1)
	const word = uint64(heap.TagObject | 0x7654321)
	v, err := r.Run(compileForTest(t, `
		function f(a, n) {
			let b = BigInt.asUintN(64, a + 1n), s = 0;
			for (let i = 0; i < n; i++) if ((b ^ BigInt.asUintN(64, BigInt(i))) !== 0n) s++;
			return s;
		}
		let r = 0;
		for (let i = 0; i < 4; i++) r += f(0xFFF9010007654320n, 50000);
		r`))
	if err != nil || v.Number() != 200000 || !jitHasCompiled(r, "f") {
		t.Fatalf("%v, %v, want 200000, compiled", v, err)
	}
	for i := range r.stack[:r.stackHigh] {
		if uint64(r.stack[i]) == word {
			t.Fatalf("slot %d of %d holds the BigInt's bits", i, r.stackHigh)
		}
	}
}

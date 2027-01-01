package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestHeapRegExpBorrowZeroCopy verifies that zero-copy engine-heap string
// borrowing in RegExp replace and split produces exact results across ASCII
// and non-ASCII subjects, plain/literal/class/capture/named-group templates,
// capturing and limiting splits, empty-match advancement, and tight memory
// limits (ensuring groupsLayoutOf runs before EnterNoGC).
func TestHeapRegExpBorrowZeroCopy(t *testing.T) {
	t.Parallel()

	t.Run("ReplaceVariants", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()

		v, err := r.Run(compileForTest(t, `
			var big = "alpha-123 beta-456 gamma-789 ".repeat(200);
			var r1 = big.replace(/beta/g, "BETA");
			var r2 = big.replace(/[0-9]/g, "#");
			var r3 = big.replace(/([a-z]+)-([0-9]+)/g, "$2:$1");
			var r4 = big.replace(/(?<w>[a-z]+)-(?<n>[0-9]+)/g, "$<n>/$<w>");
			var wide = "café-12 naïve-34 ".repeat(40);
			var r5 = wide.replace(/café/g, "CAFÉ");
			var r6 = wide.replace(/(?<w>café|naïve)-(?<n>[0-9]+)/g, "$<n>:$<w>");
			[
				r1.startsWith("alpha-123 BETA-456 gamma-789 "),
				r1.length === big.length,
				r2.startsWith("alpha-### beta-### gamma-### "),
				r3.startsWith("123:alpha 456:beta 789:gamma "),
				r4.startsWith("123/alpha 456/beta 789/gamma "),
				r5.startsWith("CAFÉ-12 naïve-34 "),
				r6.startsWith("12:café 34:naïve "),
			].every(Boolean);
		`))
		if err != nil {
			t.Fatalf("replace variants: %v", err)
		}
		if v != True {
			t.Fatalf("replace variants returned %v, want true", v)
		}
	})

	t.Run("NamedGroupReplaceUnderMemoryLimit", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{MemoryLimit: 16 << 20})
		defer r.Close()

		v, err := r.Run(compileForTest(t, `
			var s = "a=1,b=2,c=3,".repeat(1200);
			var out = s.replace(/(?<k>[a-z])=(?<v>[0-9])/g, "$<v>:$<k>");
			out.length === s.length && out.startsWith("1:a,2:b,3:c,") && out.endsWith("3:c,");
		`))
		if err != nil {
			t.Fatalf("named-group replace under memory limit: %v", err)
		}
		if v != True {
			t.Fatalf("named-group replace returned %v, want true", v)
		}
	})

	t.Run("SplitZeroCopy", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()

		v, err := r.Run(compileForTest(t, `
			var s = "one,two,,three;four";
			var a1 = s.split(/[,;]/);
			var a2 = s.split(/([,;])/, 4);
			var a3 = s.split(/[,;]/, 0);
			var a4 = "a😀b😀c".split(/😀/u);
			var a5 = "ab".split(/(?:)/);
			[
				a1.join("|") === "one|two||three|four",
				a2.join("|") === "one|,|two|,",
				a3.length === 0,
				a4.join("|") === "a|b|c",
				a5.join("|") === "a|b",
			].every(Boolean);
		`))
		if err != nil {
			t.Fatalf("split zero-copy: %v", err)
		}
		if v != True {
			t.Fatalf("split zero-copy returned %v, want true", v)
		}
	})

	t.Run("SplitComplexityErrorLeavesNoGC", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()

		_, err := r.Run(compileForTest(t, `
			("a".repeat(40) + "b").split(/(a+)+c/);
		`))
		if err == nil || !strings.Contains(err.Error(), "SyntaxError") {
			t.Fatalf("expected SyntaxError on catastrophic split, got %v", err)
		}
		if r.noGC != 0 || r.Heap().NoGC() != 0 {
			t.Fatalf("noGC leaked after complexity error: rt=%d heap=%d", r.noGC, r.Heap().NoGC())
		}
	})
}

// TestHeapNativeAllocFastPaths verifies native engine-heap bump-allocation and
// call/index fast paths along with their guard invalidations: RNewW with
// LeafSetThis inline initialization and prototype invalidation, RApplyArgs
// inside a Class.create()-style constructor, RNewArrayE/RNewArrayK with
// Array.prototype.push/pop, and RSetIndex fillHole/arrayAppend with a
// small-shape prototype setter guard.
func TestHeapNativeAllocFastPaths(t *testing.T) {
	t.Parallel()

	t.Run("NewWLeafSetThisAndProtoGuards", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()

		v, err := r.Run(compileForTest(t, `
			function Pair(a, b, c) {
				this.z = c;
				this.x = a;
				this.y = b;
			}
			var sum = 0;
			for (var i = 0; i < 40; i++) {
				var p = new Pair(i, i + 1);
				if (p.z !== undefined) throw new Error("missing arg should be undefined");
				sum += p.x + p.y;
			}
			// Installing a setter on Pair.prototype must invalidate the fast path.
			var setCalls = 0;
			Object.defineProperty(Pair.prototype, "x", {
				set: function(v) { setCalls += v; },
				configurable: true,
			});
			var p2 = new Pair(7, 8, 9);
			if (setCalls !== 7 || p2.y !== 8 || p2.z !== 9) {
				throw new Error("setter guard missed: " + setCalls);
			}
			// Reassigning Pair.prototype must also be respected.
			Pair.prototype = { tag: "newProto" };
			var p3 = new Pair(1, 2, 3);
			sum === (39 * 40) + 40 && p3.tag === "newProto" && p3.x === 1 && p3.y === 2 && p3.z === 3;
		`))
		if err != nil {
			t.Fatalf("newW leafSetThis: %v", err)
		}
		if v != True {
			t.Fatalf("newW leafSetThis returned %v, want true", v)
		}
	})

	t.Run("ApplyArgsInConstructorForwarder", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()

		v, err := r.Run(compileForTest(t, `
			function createClass() {
				return function() {
					this.initialize.apply(this, arguments);
				};
			}
			var Vec = createClass();
			Vec.prototype = {
				initialize: function(x, y, z) {
					this.x = x;
					this.y = y;
					this.z = z;
				},
			};
			var total = 0;
			for (var i = 0; i < 50; i++) {
				var v = new Vec(i, i * 2, i * 3);
				total += v.x + v.y + v.z;
			}
			// Replacing Function.prototype.apply must invalidate the fast path.
			var origApply = Function.prototype.apply;
			var customCalls = 0;
			Function.prototype.apply = function(t, a) {
				customCalls++;
				return origApply.call(this, t, a);
			};
			var v2 = new Vec(1, 2, 3);
			Function.prototype.apply = origApply;
			total === 6 * (49 * 50 / 2) && customCalls === 1 && v2.x === 1 && v2.y === 2 && v2.z === 3;
		`))
		if err != nil {
			t.Fatalf("applyArgs in constructor: %v", err)
		}
		if v != True {
			t.Fatalf("applyArgs returned %v, want true", v)
		}
	})

	t.Run("ArrayPushPopAndSetIndexProtoGuard", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()

		v, err := r.Run(compileForTest(t, `
			var ok = true;
			for (var i = 0; i < 40; i++) {
				var a = [];
				if (a.pop() !== undefined) ok = false;
				if (a.push(i) !== 1) ok = false;
				if (a.push(i + 1) !== 2) ok = false;
				if (a.pop() !== i + 1) ok = false;
				if (a.length !== 1 || a[0] !== i) ok = false;
				// Hole fill + append.
				var b = [1, , 3];
				b[1] = 2;
				b[3] = 4;
				if (b.length !== 4 || b[1] !== 2 || b[3] !== 4) ok = false;
			}
			// Small-shape Array.prototype setter at index 1 must be honored by
			// both fillHole (b[1] = ...) and arrayAppend (c[1] = ...).
			var setterHits = 0;
			Object.defineProperty(Array.prototype, 1, {
				set: function(v) { setterHits += v; },
				configurable: true,
			});
			var h = [10, , 30];
			h[1] = 20;
			var c = [10];
			c[1] = 5;
			delete Array.prototype[1];
			ok && setterHits === 25;
		`))
		if err != nil {
			t.Fatalf("array push/pop/setIndex: %v", err)
		}
		if v != True {
			t.Fatalf("array push/pop/setIndex returned %v, want true", v)
		}
	})
}

// TestHeapNativeExternASCIIStringIndexOf verifies that nativegen's flatASCIIData
// helper preserves the string pointer and length on ASCII KindExternString
// instances (regression for register aliasing in indexOf/includes).
func TestHeapNativeExternASCIIStringIndexOf(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	// Allocate an ASCII KindExternString directly on the engine heap and
	// expose it as a global so native String.prototype.indexOf executes on it.
	extText := "prefix-needle-suffix-needle-end"
	extRef, err := r.heap.AllocExternString(extText, uint32(len(extText)))
	if err != nil {
		t.Fatalf("AllocExternString: %v", err)
	}
	if r.heap.Header(extRef).Kind != heap.KindExternString {
		t.Fatalf("extRef kind = %v, want KindExternString", r.heap.Header(extRef).Kind)
	}
	if err := r.SetProp(Obj(r.Global()), r.Intern("extStr"), Str(String(extRef))); err != nil {
		t.Fatalf("SetProp(extStr): %v", err)
	}

	v, err := r.Run(compileForTest(t, `
		var ok = true;
		for (var i = 0; i < 40; i++) {
			if (extStr.indexOf("needle") !== 7) ok = false;
			if (extStr.indexOf("needle", 8) !== 21) ok = false;
			if (extStr.indexOf("missing") !== -1) ok = false;
			if (extStr.indexOf("end") !== 28) ok = false;
			if (!extStr.includes("suffix")) ok = false;
		}
		ok;
	`))
	if err != nil {
		t.Fatalf("extern ASCII indexOf: %v", err)
	}
	if v != True {
		t.Fatalf("extern ASCII indexOf returned %v, want true", v)
	}
}

// TestHeapIteratorZipAndIterResultAcrossGC verifies that iterResult pins its
// value across {value, done} object allocation, that Iterator.zip roots its
// open iterators, padding, and step results across GC, and that groupsObject
// and restShaped pin their operands across allocations under GC stress and
// line poisoning.
func TestHeapIteratorZipAndIterResultAcrossGC(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	r.heap.SetChecks(heap.Checks{Stress: heap.StressMinor, VerifyHeap: true})
	v, err := r.Run(compileForTest(t, `
		var inputs = [["a", "b"], ["e", "f", "g"], ["i", "j", "k", "l"]];
		var it = Iterator.zip(inputs, { mode: "longest", padding: ["p0", "p1", "p2"] });
		var out = [];
		for (var step of it) {
			out.push(step.join(":"));
		}
		var m = "alpha-42".match(/(?<word>[a-z]+)-(?<num>[0-9]+)/);
		var src = { a: "one", b: "two", c: "three", d: "four" };
		var { a, ...rest } = src;
		out.join("|") === "a:e:i|b:f:j|p0:g:k|p0:p1:l" &&
			m.groups.word === "alpha" && m.groups.num === "42" &&
			a === "one" && rest.b === "two" && rest.c === "three" && rest.d === "four";
	`))
	if err != nil {
		t.Fatalf("iterResult/zip/groups/rest under GC stress: %v", err)
	}
	if v != True {
		t.Fatalf("iterResult/zip/groups/rest returned %v, want true", v)
	}
}

// TestHeapAtomRecycledSlotInvalidatesKeyAtoms verifies that negative keyAtoms
// cache entries (none: true) are invalidated when major GC frees an atom and
// a subsequent intern recycles that atom slot without increasing atoms.next().
func TestHeapAtomRecycledSlotInvalidatesKeyAtoms(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		// Intern a temporary dynamic atom, then drop its only owner and run
		// major GC so its slot moves onto atomTable.free.
		(function() {
			var tmp = {};
			tmp["ephemeral_recycled_key_1"] = 1;
		})();
		majorGC();
		majorGC();

		// Probe targetKey via 'in' while it is not yet an atom, populating a
		// negative (none: true) keyAtoms entry for targetKey.
		var targetKey = "late_interned_key_" + "xyz";
		var probe = {};
		var before = (targetKey in probe);

		// Now assign targetKey as an own property: allocSlot recycles the freed
		// slot without growing len(entries), and must advance atoms.version()
		// so the cached negative entry is invalidated.
		probe[targetKey] = 99;
		var afterIn = (targetKey in probe);
		var afterGet = probe[targetKey];
		!before && afterIn && afterGet === 99;
	`))
	if err != nil {
		t.Fatalf("recycled atom keyAtoms: %v", err)
	}
	if v != True {
		t.Fatalf("recycled atom keyAtoms returned %v, want true", v)
	}
}

// TestHeapRegExpAnnexSourceSurvivesMinorGCAfterCacheEviction verifies that
// regexpAnnex.source (stored as a heap.TracedRef) stays alive across minor GC
// even after r.regexpCache overflows and resets, so reading re.source on an
// old RegExp never yields a reclaimed slot.
func TestHeapRegExpAnnexSourceSurvivesMinorGCAfterCacheEviction(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	r.heap.SetChecks(heap.Checks{Poison: true, VerifyHeap: true})
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		var re = new RegExp("alpha_beta_gamma_delta", "gi");
		// Promote re to old space (FlagLogged == 0).
		minorGC();
		// Evict re's compiled pattern from r.regexpCache (> 256 patterns).
		for (var i = 0; i < 300; i++) {
			new RegExp("evict_pattern_" + i, "g");
		}
		// Lazily populate regexpAnnex.source with a young string on the old re.
		var s1 = re.source;
		// Collect minor GC: annex.source must be promoted via TracedRef.
		minorGC();
		minorGC();
		var s2 = re.source;
		var re2 = new RegExp(s2, "gi");
		s1 === "alpha_beta_gamma_delta" && s2 === "alpha_beta_gamma_delta" && re2.test("ALPHA_BETA_GAMMA_DELTA");
	`))
	if err != nil {
		t.Fatalf("regexpAnnex.source across minor GC: %v", err)
	}
	if v != True {
		t.Fatalf("regexpAnnex.source returned %v, want true", v)
	}
}

// TestHeapDenseSpliceShiftUnshiftWriteBarriers verifies that in-place
// spliceDense, shiftDense, and unshiftDense maintain StickyImmix write
// barriers (StoreElemRange) on both small uncarded and large carded old dense
// arrays when inserting young heap references across minor GC.
func TestHeapDenseSpliceShiftUnshiftWriteBarriers(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	r.heap.SetChecks(heap.Checks{Poison: true, VerifyHeap: true, VerifyMinor: true})
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		// Small uncarded old array (len < CardThreshold).
		var small = [1, 2, 3, 4, 5, 6];
		// Large carded old array (len > CardThreshold = 512).
		var large = new Array(700);
		for (var i = 0; i < 700; i++) large[i] = i;
		// Promote both arrays and their backing stores to old space.
		minorGC();
		minorGC();

		// Mutate in place with freshly allocated young strings/objects.
		var sRemoved = small.splice(2, 2, { k: "sA" }, "sB_" + "young", { k: "sC" });
		var sShifted = small.shift();
		small.unshift({ k: "sHead" }, "sHead2_" + "young");

		var lRemoved = large.splice(600, 3, { k: "lA" }, "lB_" + "young");
		var lShifted = large.shift();
		large.unshift({ k: "lHead" });

		// Minor GC with VerifyMinor+Poison catches any missed card or object barrier.
		minorGC();
		minorGC();

		sRemoved.join(",") === "3,4" &&
			sShifted === 1 &&
			small[0].k === "sHead" && small[1] === "sHead2_young" &&
			small[3].k === "sA" && small[4] === "sB_young" && small[5].k === "sC" &&
			lRemoved.join(",") === "600,601,602" &&
			lShifted === 0 &&
			large[0].k === "lHead" &&
			large[600].k === "lA" && large[601] === "lB_young" &&
			large.length === 699;
	`))
	if err != nil {
		t.Fatalf("dense splice/shift/unshift barriers: %v", err)
	}
	if v != True {
		t.Fatalf("dense splice/shift/unshift barriers returned %v, want true", v)
	}
}

// TestFunctionPartsAreRemembered: what a function is given once script has run
// since it was made -- the initializer of its class's fields, made after their
// computed keys, and the this that a super() binds for an arrow made before
// it -- is kept by a function that a minor collection has promoted in between.
// The parents that return an object of their own have this bound to one newer
// than the function, not to the one that was made for the constructor.
func TestFunctionPartsAreRemembered(t *testing.T) {
	t.Parallel()
	const fill = `function fill() { let a = []; for (let i = 0; i < 40; i++) a.push({ i, s: "fill" + i }); return a.length }
		`
	for _, c := range []struct{ name, make, read, want string }{
		{"field initializer", `function make(k) { return class { [(wait(), "m")] = k; a = "field" + k; b = () => this.a } }`,
			`made.map(C => new C().b()).join()`, "field0,field1,field2,field3,field4,field5"},
		{"this of a super", `let f;
			class A { constructor(k) { this.k = "this" + k } }
			class B extends A { constructor(k) { f = () => this.k; wait(); super(k) } }
			function make(k) { new B(k); return f }`,
			`made.map(f => f()).join()`, "this0,this1,this2,this3,this4,this5"},
		{"this a built-in super made", `let f;
			class C extends Array { constructor(k) { f = () => this[0]; wait(); super("arr" + k, 1) } }
			function make(k) { new C(k); return f }`,
			`made.map(f => f()).join()`, "arr0,arr1,arr2,arr3,arr4,arr5"},
		{"this of a super an arrow calls later", `class A { constructor(k) { return { k: "this" + k } } }
			class B extends A { constructor(k) { return { bind: () => { super(k) }, get: () => this.k } } }
			function make(k) { return new B(k) }`,
			`made.map(o => (fill(), o.bind(), fill(), wait(), fill(), o.get())).join()`, "this0,this1,this2,this3,this4,this5"},
		{"this of a super an inner arrow calls", `class A { constructor(k) { return { k: "this" + k } } }
			class B extends A { constructor(k) { return { bind: () => (() => { super(k) })(), get: () => this.k } } }
			function make(k) { return new B(k) }`,
			`made.map(o => (fill(), o.bind(), fill(), wait(), fill(), o.get())).join()`, "this0,this1,this2,this3,this4,this5"},
		{"this of a super in an eval of an arrow", `class A { constructor(k) { return { k: "this" + k } } }
			class B extends A { constructor(k) { return { bind: () => eval('super(k)'), get: () => this.k } } }
			function make(k) { return new B(k) }`,
			`made.map(o => (fill(), o.bind(), fill(), wait(), fill(), o.get())).join()`, "this0,this1,this2,this3,this4,this5"},
		{"this of a super an async arrow calls", `class A { constructor(k) { return { k: "this" + k } } }
			class B extends A { constructor(k) { return { bind: async () => { wait(); super(k) }, get: () => this.k } } }
			function make(k) { return new B(k) }`,
			`made.map(o => (fill(), o.bind(), fill(), wait(), fill(), o.get())).join()`, "this0,this1,this2,this3,this4,this5"},
		{"this of a super the arrow of a constructor that threw calls", `class A { constructor(k) { return { k: "this" + k } } }
			class B extends A { constructor(k) { last = { bind: () => { super(k) }, get: () => this.k }; wait(); throw 1 } }
			let last;
			function make(k) { try { new B(k) } catch { return last } }`,
			`made.map(o => (fill(), o.bind(), fill(), wait(), fill(), o.get())).join()`, "this0,this1,this2,this3,this4,this5"},
		{"this of a super called over collections", `let kept;
			class P { constructor(k) { wait(); fill(); return { k: "this" + k } } }
			class B extends P { constructor(k) { kept = () => this.k; wait(); super(k) } }
			function make(k) { new B(k); return kept }`,
			`made.map(f => f()).join()`, "this0,this1,this2,this3,this4,this5"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			for _, native := range []bool{true, false} {
				r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true, VerifyHeap: true, VerifyMinor: true}}}.withNative(native))
				r.SetEvaluator(captureEvaluator)
				// wait is a minor collection, and fill writes over what one freed.
				if err := r.SetProp(Obj(r.Global()), r.Intern("wait"), r.NewFunction("wait", 0, func(*Runtime, Value, []Value) (Value, error) {
					collectBelow(r, r.heap.CollectMinor)
					return Undefined, nil
				})); err != nil {
					t.Fatal(err)
				}
				v, err := r.Run(compileForTest(t, fill+c.make+"\nconst made = []; for (let k = 0; k < 6; k++) { made.push(make(k)); fill(); wait(); fill() }\n"+c.read))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != c.want {
					t.Errorf("native handlers %v: %s, want %s", native, got, c.want)
				}
				r.heap.CollectMinor()
				if n := len(r.unboundThis); n > 0 {
					t.Errorf("%d bindings are listed still", n)
				}
				r.Close()
			}
		})
	}
}

// TestThisOfASuperDuringOpenMark has super() bind this to an old object that nothing
// else holds, for an arrow that an open mark has been through: by the constructor
// itself and by the arrow once that has returned. The next minor collection takes the
// binding off its list (traceUnboundThis), and what it then tells the mark is all that
// does.
func TestThisOfASuperDuringOpenMark(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, class, bind string }{
		{"by its constructor", `constructor() { made.push(() => this); wait(); super() }`, `for (let i = 0; i < n; i++) new C()`},
		{"by an arrow", `constructor() { made.push(() => this); binds.push(() => { super() }); return {} }`, `for (const b of binds) b()`},
	} {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, native handlers %v", c.name, native), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{test: &testConfig{
					heapSteps:  &heap.StepMode{On: true, Small: true, Every: 1, Objects: 100000, Hold: 1000},
					heapChecks: &heap.Checks{Poison: true, VerifyMinor: true, VerifyHeap: true},
				}}.withNative(native))
				noGoCycles(t, r) // a major collection between, for one, would free the objects
				const n = 20
				old := make([]Value, 0, n)
				r.defMethod(r.global, "give", 0, func(*Runtime, Value, []Value) (Value, error) {
					v := old[0]
					old = old[1:]
					return v, nil
				})
				minor := func() {
					r.heap.CollectMinor() // with a step after it, which reaches all there is
					if !r.heap.MarkOpen() {
						t.Error("no mark is open")
					}
				}
				r.defMethod(r.global, "wait", 0, func(*Runtime, Value, []Value) (Value, error) {
					minor()
					return Undefined, nil
				})
				stressRun(t, r, fmt.Sprintf(`var n = %d, made = [], binds = []; class P { constructor() { return give() } } class C extends P { %s }`, n, c.class))
				sc := r.heap.OpenHandleScope()
				for i := range n {
					o := r.newObj(0, ClassObject)
					r.heap.PinRef(heap.Ref(o))
					r.objSetOwnRaw(o, r.atoms.intern("id"), Int(i), propDefault)
					old = append(old, Obj(o))
				}
				r.heap.CollectMajor()
				r.heap.CloseHandleScope(sc) // no minor collection frees them
				if c.name == "by an arrow" {
					stressRun(t, r, `for (let i = 0; i < n; i++) new C()`)
				}
				for range 4 {
					minor()
				}
				stressRun(t, r, c.bind)
				minor()
				r.heap.CollectMajor()
				if got, want := stressRun(t, r, `made.map(function (f, i) { return f().id === i }).join()`), strings.Repeat(",true", n)[1:]; got != want {
					t.Errorf("the arrows' this: %s", got)
				}
			})
		}
	}
}

// TestRegistryOfAnotherRealmsCallback has a script let go of a FinalizationRegistry
// whose callback is another realm's, which keeps the registry for its target's sake
// (keepRegistry): over minor collections, with a mark open or none, that realm not
// being current. The callback is then called for each target that died.
func TestRegistryOfAnotherRealmsCallback(t *testing.T) {
	t.Parallel()
	for _, open := range []bool{false, true} {
		for _, old := range []bool{false, true} { // whether the registry is as it is let go of
			t.Run(fmt.Sprintf("mark open %v, registry old %v", open, old), func(t *testing.T) {
				t.Parallel()
				cfg := &testConfig{heapChecks: &heap.Checks{Poison: true, VerifyMinor: true, VerifyHeap: true}, heapSteps: &heap.StepMode{}}
				if open {
					cfg.heapSteps = &heap.StepMode{On: true, Small: true, Every: 1, Objects: 100000, Hold: 1000}
				}
				r := newTestRuntime(t, Config{test: cfg})
				noGoCycles(t, r)
				re := r.NewRealm()
				defer r.ReleaseHostRoot(r.NewRealmRoot(re))
				called, err := r.RunIn(re, compileForTest(t, `var told = []; (function (held) { told.push(held) })`))
				if err != nil {
					t.Fatal(err)
				}
				r.objSetOwnRaw(r.global, r.atoms.intern("called"), called, propDefault)
				r.defMethod(r.global, "minor", 0, func(*Runtime, Value, []Value) (Value, error) {
					collectBelow(r, r.heap.CollectMinor)
					return Undefined, nil
				})
				r.heap.CollectMajor()
				for range 3 {
					r.heap.CollectMinor()
				}
				if r.heap.MarkOpen() != open {
					t.Fatalf("a mark is open: %v", !open)
				}
				const n = 20
				stressRun(t, r, fmt.Sprintf(`var targets = []; function add(i) {
					const target = {}, reg = new FinalizationRegistry(called);
					targets.push(target);
					if (%v) minor();
					reg.register(target, i);
				}
				for (let i = 0; i < %d; i++) add(i)`, old, n))
				for range 3 {
					r.heap.CollectMinor()
				}
				r.heap.CollectMajor()
				if got := len(re.finalizing); got != n {
					t.Errorf("the realm keeps %d registries", got)
				}
				for reg := range re.finalizing {
					if _, ok := r.objData(reg).(*finalizationData); !ok {
						t.Fatal("a registry the realm keeps was freed")
					}
				}
				stressRun(t, r, `targets = null`)
				r.heap.CollectMajor()
				r.heap.CollectMajor()
				r.runCleanups()
				v, err := r.RunIn(re, compileForTest(t, `told.sort((a, b) => a - b).join()`))
				if err != nil {
					t.Fatal(err)
				}
				if got, want := r.strGo(v.String()), "0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19"; got != want {
					t.Errorf("called for %s", got)
				}
			})
		}
	}
}

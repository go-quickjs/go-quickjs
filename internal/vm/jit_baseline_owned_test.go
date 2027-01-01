//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"testing"
)

// TestBaselineOwnedCalls runs baseline code's calls -- call_w,
// call_method_w and their tail calls, which the owned variant's handlers
// make, entering a callee at its entry word and returning into the
// caller's code, and new_w -- of every kind of callee: baseline code, the
// interpreter's, a built-in, a leaf, a bound function, a proxy, a callee
// that throws to the caller's try, too few and too many arguments, a rest
// parameter, deep recursion, tail calls in strict code: the interpreter's
// answers, with the collector idle and marking.
func TestBaselineOwnedCalls(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `"use strict";
	function add(a, b) { return a + b }
	function three(a, b, c) { return String(a) + String(b) + String(c) }
	function rest(a, ...r) { return a + r.length }
	function thrower(x) { if (x % 7 === 3) throw new Error("e" + x); return x }
	function fib(n) { return n < 2 ? n : fib(n - 1) + fib(n - 2) }
	function cold(x) { return x * 3 }
	var o = { k: 5, m(x) { return this.k + x }, get g() { return this.k } };
	var bound = add.bind(null, 100);
	var px = new Proxy(add, { apply(t, th, args) { return t(args[0], args[1]) * 2 } });
	function even(n) { return n === 0 ? true : odd(n - 1) }
	function odd(n) { return n === 0 ? false : even(n - 1) }
	function sumTo(n, acc) { return n === 0 ? acc : sumTo(n - 1, acc + n) }
	function tailMethod(n) { return o.m(n) }
	function P(x) { this.x = x }
	function Q(x) { this.x = x; return { y: x } }
	class C { constructor(x) { this.x = x + 1 } }
	class D extends C { constructor(x) { super(x); this.z = 2 } }
	function Bad(x) { if (x % 11 === 5) throw new RangeError("c" + x); this.x = x }
	var BP = P.bind(null, 9);
	var PP = new Proxy(P, {});
	function f(i) {
		var s = add(i, 1);
		s += three(i);
		s += three(i, 2, 3, 4);
		s += rest(i, 1, 2, 3);
		s += Math.max(i, 3);
		s += o.m(i);
		s += bound(i);
		s += px(i, 2);
		try { s += thrower(i) } catch (e) { s += e.message }
		s += fib(i % 10);
		if (i % 50 === 49) s += cold(i);
		s += String(even(i % 30));
		s += sumTo(i % 40, 0);
		s += tailMethod(i);
		s += new P(i).x + new Q(i).y + new C(i).x + new D(i).z + new BP().x + new PP(i).x;
		s += new Array(i % 5).length + new Map([[i, 1]]).size;
		try { s += new Bad(i).x } catch (e) { s += e.message }
		return s;
	}
	var out = [];
	for (var i = 0; i < 400; i++) out.push(f(i));
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineOwnedCallWaits lets every way the tier lets code go -- the
// flush, makeRoom's victims, the memory limit's settle -- look while
// frames of a recursion wait, deep in calls its baseline code made, for
// their callees: each record returns into the code, which is kept, and
// each return then goes on in it with the right answer; the callee at the
// top, whose code no record returns into, may go, and goes on in the
// interpreter.
func TestBaselineOwnedCallWaits(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	for _, how := range []string{"flush", "victims", "limit"} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", how, marking), func(t *testing.T) {
				t.Parallel()
				nativeMarking(t, marking)
				baselineOwnedWait(t, how)
			})
		}
	}
}

func baselineOwnedWait(t *testing.T, how string) {
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	var rec *closureCode
	probes, kept := 0, 0
	r.objSetOwnRaw(r.global, r.atoms.intern("probe"), r.NewFunction("probe", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		if rec == nil {
			return Int(1), nil
		}
		probes++
		s := r.jit
		// Code that no record returns into may go: none does where a
		// collection is due at each call, which Go makes then.
		onStack := rec.jitBL != nil && s.blOnStack(rec.jitBL)
		if onStack {
			kept++
		}
		b := rec.jitBL
		blClearUsed(s)
		switch how {
		case "flush":
			s.blFlush(math.MaxUint64 / 2)
		case "victims":
			now := s.epoch() + 1<<20
			for _, v := range s.blVictims(nil, now) {
				s.reclaim(&v, now)
			}
		case "limit":
			lim := r.jitMemoryLimit
			r.jitMemoryLimit = 1
			s.keepWithin()
			r.jitMemoryLimit = lim
		}
		if onStack && rec.jitBL != b {
			t.Errorf("%s dropped code frames' records return into", how)
		}
		return Int(1), nil
	}), propDefault)
	const setup = `
		function rec(n) { if (n === 0) return probe(); return rec(n - 1) + n }
		function top(n) { var t = 0; for (var i = 0; i < 4; i++) t += rec(n); return t }`
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	for range 200 {
		if _, err := r.Run(compileForTest(t, `top(20)`)); err != nil {
			t.Fatal(err)
		}
	}
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern("rec"))
	rec = r.objFn(fn.Object()).closure.closureCode
	if rec.jitBL == nil {
		t.Fatal("rec has no baseline code")
	}
	v, err := r.Run(compileForTest(t, `top(20)`))
	if err != nil {
		t.Fatal(err)
	}
	if want := 4 * (1 + 20*21/2); v.Number() != float64(want) {
		t.Errorf("top(20) = %v, want %d", v, want)
	}
	if probes != 4 {
		t.Fatalf("probes = %d, want 4", probes)
	}
	if kept == 0 {
		countErrorf(t, "no record returned into rec's baseline code: its calls are not the owned variant's")
	}
	// Once every frame has returned, the code may go.
	blClearUsed(r.jit)
	r.jit.blFlush(math.MaxUint64 / 2)
	if rec.jitBL != nil {
		t.Error("the flush kept code no record returns into")
	}
	if v, err := r.Run(compileForTest(t, `top(20)`)); err != nil || v.Number() != float64(4*(1+20*21/2)) {
		t.Errorf("top(20) after the flush = %v, %v", v, err)
	}
}

// TestBaselineCallCounts counts the calls baseline code makes at each call
// site -- call_w, call_method_w, a tail call, a leaf, a built-in, a call
// that misses its cache; not new_w -- and its function's runs, as the
// feedback dispatcher counts them (jitRegCounts), which the optimizing
// tier's inlining reads, with the counts made at the compile where the
// function's first calls have not made them.
func TestBaselineCallCounts(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	src := `"use strict";
	function leaf(x) { return 1 }
	function body(x) { var s = 0; for (var i = 0; i < 3; i++) s += i; return s + x }
	function P(x) { this.x = x }
	var o = { m(x) { return x + 1 } };
	var fs = [function (x) { return x }, function (x) { return -x }, function (x) { return 2 * x }];
	function tail(x) { return body(x) }
	function f(n) {
		var s = 0;
		for (var i = 0; i < n; i++) {
			s += leaf(i) + body(i) + o.m(i) + new P(i).x + Math.max(i, 2) + fs[i % 3](i);
			if (i % 5 === 0) s += tail(i);
		}
		return s;
	}`
	run := func(baseline bool) []uint64 {
		var cfg Config
		cfg.JIT = true
		r := newTestRuntime(t, cfg.withNative(true))
		defer r.Close()
		r.jitState().blOnly = true
		r.jit.blFirst = baseline
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		cl := jitClosureOfForTest(t, r, "f")
		if _, err := r.Run(compileForTest(t, "f(200); f(300)")); err != nil {
			t.Fatal(err)
		}
		if baseline && cl.jitBL == nil {
			t.Fatal("no baseline code")
		}
		return append([]uint64(nil), cl.jitRegCounts...)
	}
	// f's two runs; each site's calls, 500, but the construction's, which
	// nothing counts, and the tail call's, 100. The interpreter's first
	// call at a site may count one less, a call Go made for it before the
	// site's cache held its callee.
	want := []uint64{2, 500, 500, 500, 0, 500, 500, 100}
	if got := run(true); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("counts in baseline code %v, want %v", got, want)
	}
	for i, n := range run(false) {
		if n > want[i] || n+1 < want[i] {
			t.Errorf("the interpreter's count %d is %d, want %d", i, n, want[i])
		}
	}
}

// TestBaselineCallbackEntry runs callbacks a built-in calls from Go --
// forEach's, map's, reduce's, sort's comparator, a getter's -- whose
// templates have baseline code, entered at their code's entry word
// (nativeEntryOf, by enterAt) rather than through the resume stub: arrows
// reading this and their captures, a callback that throws to its
// caller's try, one that calls back into a built-in; the interpreter's
// answers, idle and marking.
func TestBaselineCallbackEntry(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `
	class Tally { constructor() { this.sum = 0; this.items = [1, 2, 3, 4, 5, 6, 7, 8]; }
		total() { this.sum = 0; this.items.forEach((x) => { this.sum += x; }); return this.sum; } }
	var t = new Tally(), out = [];
	for (var i = 0; i < 300; i++) {
		out.push(t.total());
		out.push(t.items.map((x) => x * i).reduce((a, b) => a + b, 0));
		out.push([5, 1, 4, 2, 3].sort((a, b) => a - b).join(""));
		try { t.items.forEach((x) => { if (x === (i % 9)) throw new Error("at" + x); }); out.push("none") } catch (e) { out.push(e.message) }
		out.push(t.items.filter((x) => [x].some((y) => y > 4)).length);
		var o = { get v() { return i * 2 } }; out.push(Object.getOwnPropertyDescriptor(o, "v").get.call(o));
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineOwnedThrows throws across the calls baseline code makes
// (nativeThrowSrc): each throw a callee ends with goes to the second
// address of its caller's continuation in the caller's baseline code,
// the owned call's, or a handler's where the interpreter called; the
// interpreter's answers, idle and marking.
func TestBaselineOwnedThrows(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	baselineTierForTest(t)
	nativeCounting(t)
	baselineSameMarking(t, nativeThrowSrc)
	if nativeCountsOf(t).throws == 0 {
		t.Error("no throw met a continuation's second address")
	}
}

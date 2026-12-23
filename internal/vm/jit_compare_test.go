//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"weak"
)

// compareNativeSetup's comparisons each meet an object whose valueOf
// converts it: own (rel, the micro-benchmark's relational_objects), on a
// prototype and counting its calls (proto), one that answers a string and
// one an object, its toString's then (prims), one that throws, caught in
// the function and not (throws), one deep in a chain past two prototypes
// (deep), a loose equality with null and NaN's comparisons (odd), and
// one whose valueOf calls a built-in, which leaves its frame for Go
// (exits).
const compareNativeSetup = `
var res;
function rel(n) {
	var j, s = 0, o = { valueOf: function () { return 3; } }, p = { valueOf: function () { return 5; } };
	function inner(k) { return k < p ? 1 : 2; }
	for (j = 0; j < n; j++) {
		if (o < p) s += 1;
		if (p >= 4) s += 2;
		if (o == 3) s += 4;
		s += inner(j & 7);
	}
	return s;
}
var calls = 0;
function V(x) { this.x = x; }
V.prototype.valueOf = function () { calls++; return this.x * 2; };
function proto(n) {
	var a = new V(1), b = new V(2), s = 0;
	for (var i = 0; i < n; i++) { if (a < b) s++; if (b > 3) s += 2; if (a <= 2) s += 4; if (5 > a) s += 8; }
	return s + ":" + calls;
}
var w = { valueOf: function () { calls++; return "10"; } };
var z = { valueOf: function () { calls++; return {}; }, toString: function () { calls++; return "7"; } };
function prims(n) {
	var s = 0;
	for (var i = 0; i < n; i++) { if (w < 9) s++; if (z < 8) s += 2; if (w == 10) s += 4; if (z == "7") s += 8; if (z < w) s += 16; }
	return s + ":" + calls;
}
var t1 = { valueOf: function () { calls++; return 1; } };
var t2 = { valueOf: function () { calls++; throw new RangeError("v" + calls); } };
function throws(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		try { if ((i % 37 == 36 ? t2 : t1) < 5) s++; } catch (e) { s += e instanceof RangeError ? 100 : 1000; }
	}
	return s + ":" + calls;
}
function throwsOut(n) {
	var s = 0;
	for (var i = 0; i < n; i++) if ((i == n - 1 ? t2 : t1) < 5) s++;
	return s;
}
function A() {} A.prototype.valueOf = function () { calls++; return 4; };
function B() {} B.prototype = Object.create(A.prototype);
function C() {} C.prototype = Object.create(B.prototype);
function D() {} D.prototype = Object.create(C.prototype);
function deep(n) {
	var d = new D(), s = 0;
	for (var i = 0; i < n; i++) { if (d < 5) s++; if (d >= 4) s += 2; }
	return s + ":" + calls;
}
var nan = { valueOf: function () { calls++; return NaN; } };
function odd(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		if (nan < 1) s++; if (nan >= 1) s += 2; if (nan == nan) s += 4; if (t1 == null) s += 8; if (t1 == 1) s += 16;
	}
	return s + ":" + calls;
}
var ex = { valueOf: function () { calls++; return JSON.parse("[" + (calls & 3) + "]")[0]; } };
function exits(n) {
	var s = 0;
	for (var i = 0; i < n; i++) { if (ex < 2) s++; if (ex >= 1) s += 2; }
	return s + ":" + calls;
}
`

// A branch's comparison that may run script is made natively where the
// level has a native context (jitCompare): an object's valueOf, found by
// the comparison's caches, called by the native Call, a frame the
// handlers run past the level's; what it answers other than a number, and
// what throws or leaves for Go, Go goes on with, valueOf called once. The
// interpreter's answers, each valueOf's calls counted, with the collector
// idle and marking; and, where the runtime runs the native handlers,
// comparisons made and calls made natively.
func TestJITCompareNative(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			var rounds []string
			for range 12 {
				rounds = append(rounds, "rel(300)", "proto(300)", "prims(200)", "throws(200)", "deep(200)", "odd(200)", "exits(100)")
			}
			rounds = append(rounds, "(function () { try { return throwsOut(200) } catch (e) { return e.message } })()")
			r := jitAgreesForTest(t, compareNativeSetup, rounds...)
			made, calls, given := r.JITCompareCounts()
			t.Logf("comparisons made natively %d, calls %d, native contexts given %d; routines' calls of Go %d", made, calls, given, r.jit.goStub)
			if r.jitInOn() && (made == 0 || calls == 0) {
				t.Errorf("comparisons made natively %d, calls %d", made, calls)
			}
		})
	}
}

// compareChangeSetup's comparisons meet objects whose conversion changes
// under them: an own valueOf replaced, one added to a prototype that
// shadows the one past it, a Symbol.toPrimitive given the prototype every
// object has, and a Date, whose own conversion is its Symbol.toPrimitive.
const compareChangeSetup = `
var o = { valueOf: function () { return 3; } };
function P() {} P.prototype.valueOf = function () { return 1; };
function Q() {} Q.prototype = Object.create(P.prototype);
var q = new Q();
function cmp(n) {
	var s = 0;
	for (var i = 0; i < n; i++) { if (o < 4) s++; if (q < 2) s += 2; if (o == 3) s += 4; }
	return s;
}
function change(k) {
	if (k == 1) o.valueOf = function () { return 7; };
	if (k == 2) Q.prototype.valueOf = function () { return 9; };
	if (k == 3) Object.prototype[Symbol.toPrimitive] = function (h) { return h == "number" ? 0 : 3; };
	if (k == 4) delete Object.prototype[Symbol.toPrimitive];
	return k;
}
var d = new Date(5);
function dates(n) { var s = 0; for (var i = 0; i < n; i++) { if (d < 6) s++; if (d == 5) s += 2; } return s; }
`

// A comparison's caches follow what they answer by: an own valueOf
// replaced is read again, a prototype's shadowed one is found by the
// prototype's shape, a Symbol.toPrimitive given every object's prototype
// invalidates the chain's cell, and a Date's conversion is Go's. The
// interpreter's answers, the collector idle and marking.
func TestJITCompareChanges(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			var rounds []string
			for k := range 5 {
				for range 8 {
					rounds = append(rounds, "cmp(300)", "dates(100)")
				}
				rounds = append(rounds, fmt.Sprintf("change(%d)", k+1))
			}
			rounds = append(rounds, "cmp(300)")
			jitAgreesForTest(t, compareChangeSetup, rounds...)
		})
	}
}

// compareBridgeSetup's valueOf does work enough that its optimized code
// pays at each entry: the native Call enters that code by the bridge, a
// frame of the handlers' made past the level's and the code entered from
// it, its return the record's; heavy's is a loop that calls a built-in
// (Math.max), and throws at its 200th call, which the comparison's frame
// catches.
const compareBridgeSetup = `
var calls = 0;
function H(x) { this.x = x; }
H.prototype.valueOf = function () {
	calls++;
	var t = 0;
	for (var k = 0; k < 40; k++) t = Math.max(t, (t + k * this.x) % 97);
	if (calls % 200 == 0) throw new TypeError("h" + calls);
	return t;
};
function heavy(n) {
	var a = new H(3), b = new H(5), s = 0;
	for (var i = 0; i < n; i++) { try { if (a < b) s++; if (b >= 50) s += 2; } catch (e) { s += 1000; } }
	return s + ":" + calls;
}
`

// A comparison's valueOf whose optimized code the bridge may enter is
// entered so by the native Call: the interpreter's answers, the collector
// idle and marking, and, where the runtime runs the native handlers,
// entries by the bridge.
func TestJITCompareBridge(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			var rounds []string
			for range 40 {
				rounds = append(rounds, "heavy(300)")
			}
			r := jitAgreesForTest(t, compareBridgeSetup, rounds...)
			made, calls, _ := r.JITCompareCounts()
			ins, _, _ := r.JITBridgeCounts()
			t.Logf("comparisons made natively %d, calls %d, bridge entries %d", made, calls, ins)
			if r.jitInOn() && (made == 0 || ins == 0) {
				t.Errorf("comparisons made natively %d, bridge entries %d", made, ins)
			}
		})
	}
}

// compareAfterGensSetup links a generator's steps to native callers -- a
// for-of over a generator in a loop its code runs -- and then compares
// objects in a native callee's level, inner's, whose comparison calls
// valueOf, and calls a function with no optimized code, side, from
// another, outer's.
const compareAfterGensSetup = `
function* count(n) { for (var i = 0; i < n; i++) yield i; }
function gens(n) {
	var s = 0;
	for (var j = 0; j < n; j++) for (var v of count(100)) s += v;
	return s;
}
function rel(n) {
	var j, s = 0, o = { valueOf: function () { return 3; } }, p = { valueOf: function () { return 5; } };
	function inner(k) { return k < p ? 1 : 2; }
	for (j = 0; j < n; j++) {
		if (o < p) s += 1;
		if (p >= 4) s += 2;
		if (o == 3) s += 4;
		s += inner(j & 7);
		s += outer(j);
	}
	return s;
}
function side(i) { with ({}) {} return i & 1; }
function outer(i) { return side(i) + 1; }
`

// A native callee's level is refused the handlers' calls and the native
// comparison only where a generator's resumption is among the levels
// below it, not wherever a generator's steps have ever been linked to
// native callers (jitGensLinkedForTest): after a loop over a generator, a
// native callee's comparison of an object is made natively, and its call
// of a function with no optimized code by the handlers (jitIn). The
// interpreter's answers, the collector idle and marking.
func TestJITCompareAfterGenerators(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			var rounds []string
			for range 30 {
				rounds = append(rounds, "gens(20)")
			}
			for range 30 {
				rounds = append(rounds, "rel(2000)")
			}
			r := jitAgreesForTest(t, compareAfterGensSetup, rounds...)
			made, calls, _ := r.JITCompareCounts()
			_, fallbacks, _, _ := r.JITInCounts()
			ins := r.jitHandlerCallsForTest()
			t.Logf("generators linked %v; comparisons made natively %d, calls %d; calls by the handlers %d, left to Go %d", jitGensLinkedForTest(r), made, calls, ins, fallbacks)
			if !r.jitInOn() {
				return
			}
			if !jitGensLinkedForTest(r) {
				t.Fatal("no generator's steps linked to native callers: the test tests nothing")
			}
			// 240,000 comparisons, a quarter of them inner's: a few made by
			// Go before the code is compiled, none after.
			if made < 200000 {
				t.Errorf("comparisons made natively %d, of 240,000", made)
			}
			// 60,000 calls of side, from outer's level.
			if ins < 50000 {
				t.Errorf("calls made by the handlers %d, of 60,000", ins)
			}
		})
	}
}

// compareFramedSetup compares objects whose valueOf has a frame of its own
// (a loop), which the native comparison calls by the handlers, giving the
// native context back and taking it again around the call (jitcall's
// jitUnlevel and jitLevel), from the run's own level and from a native
// callee's.
const compareFramedSetup = `
function rel2(n) {
	var s = 0, o = { valueOf: function () { var t = 0; for (var k = 0; k < 2; k++) t += 1; return t + 1 } },
		p = { valueOf: function () { var t = 0; for (var k = 0; k < 3; k++) t += 1; return t + 2 } };
	function inner(k) { return k < p ? 1 : 2 }
	for (var j = 0; j < n; j++) {
		if (o < p) s += 1;
		if (p >= o) s += 2;
		s += inner(j & 7);
	}
	return s + ":" + arguments.length;
}`

// The native comparison takes its loop's native context (jitTake) with the
// call's state whole: In's InFramed, which a call of a level the bridge
// entered leaves set in its context's words (jitLevel), cleared, so that
// giving the context back before its call of valueOf (jitUnlevel) puts
// back no count of frames it did not take. Left set from a bridged level's
// call in the same context, it had lowered the loop's count of the frames
// Go has made below the frames it had made, and the call of valueOf was
// refused for the frame Go had not made. Every context's InFramed is set
// before each round, as such calls leave it; the answers are the
// interpreter's, idle and marking, and the calls of valueOf native.
func TestJITCompareTakesItsStateWhole(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			want := newTestRuntime(t, Config{})
			t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
			r := jitRuntimeForTest(t, Config{JIT: true})
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, compareFramedSetup)); err != nil {
					t.Fatal(err)
				}
			}
			for round := range 40 {
				if s := r.jit; s != nil {
					for _, c := range s.ssaCtxs {
						if c.In != 0 {
							c.Ins().InFramed = 1
						}
					}
				}
				src := fmt.Sprintf("rel2(%d, 1)", 200+round)
				w, err := want.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatalf("round %d: %v", round, err)
				}
				if v.String().Go() != w.String().Go() {
					t.Fatalf("round %d: %s, want %s", round, v.String().Go(), w.String().Go())
				}
			}
			made, calls, _ := r.JITCompareCounts()
			t.Logf("comparisons made natively %d, their calls %d", made, calls)
			// About 44,000 calls of valueOf over the rounds, nearly all made
			// natively once the code is compiled. With InFramed left set, the
			// count put back made jitLevel refuse the call (the loop's top
			// frame's Go frame not made): 892 of them.
			if r.jitInOn() && calls < 35000 {
				t.Errorf("comparisons' calls of valueOf made natively %d, of about 44,000", calls)
			}
		})
	}
}

// An operand still to be converted is alive while the other one's valueOf
// runs, though that drops the binding, the property or the element it was
// read from and a collection comes: native code hands the routine an
// operand's words, which the collector does not scan, and keeps the operand
// itself in its frame (ssa's ReadsAfterScript). A branch's bound read from
// a captured binding (`k < p`), which no register holds, had been kept
// nowhere, and Go read a freed object's words. By the object itself, in
// each tier, each operator that converts two operands, the comparison in its
// function and in an inlined one; and so is what the first one answers, a
// string or a BigInt, while the second one is converted.
func TestJITCompareKeepsOperands(t *testing.T) {
	// Serial: it forces collections.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
var at = 0, on = false;
var fns = (function () {
	var p = null;
	const box = { a: null, b: null }, arr = [null, null];
	function A(v) { this.v = v; }
	A.prototype.valueOf = function () { p = null; box.b = null; arr[1] = null; if (on && (at & 7) == 0) collect(); return this.v; };
	function B(v) { this.v = v; }
	B.prototype.valueOf = function () { return this.v; };
	function S(v) { this.v = v; }
	S.prototype.valueOf = function () { const s = "0" + this.v + ".25000000000000000000"; if ((at & 7) == 0) hold(s); return s; };
	function G(v) { this.v = v; }
	G.prototype.valueOf = function () { const s = (1n << 90n) + BigInt(this.v); if ((at & 7) == 0) hold(s); return s; };
	function C(v) { this.v = v; }
	C.prototype.valueOf = function () { if (on && (at & 7) == 0) collect(); return this.v; };
	function mk(v) { at = v; const b = new B(v + 1); if ((v & 7) == 0) hold(b); return b; }
	function below(k) { if (k OP p) return 1; return 0; }
	function set(v) { p = mk(v); }
	function put(v) { box.a = new A(v); box.b = mk(v); arr[0] = new A(v); arr[1] = box.b; }
	return {
		bound(n) { let s = 0; for (let i = 0; i < n; i++) { apart(set, i); const k = new A(i); if (k OP p) s++; } return s; },
		inlined(n) { let s = 0; for (let i = 0; i < n; i++) { apart(set, i); s += below(new A(i)); } return s; },
		props(n) { let s = 0; for (let i = 0; i < n; i++) { apart(put, i); if (box.a OP box.b) s++; } return s; },
		elems(n) { let s = 0; for (let i = 0; i < n; i++) { apart(put, i); if (arr[0] OP arr[1]) s++; } return s; },
		strings(n) { let s = 0; for (let i = 0; i < n; i++) { at = i; const a = new S(i), b = new C(3); if (a OP b) s++; s += String(a OP b).length; } return s; },
		bigs(n) { let s = 0; for (let i = 0; i < n; i++) { at = i; const a = new G(i), b = new C(1n); try { if (a OP b) s++; s += String(a OP b).length; } catch (e) { s += e.message.length; } } return s; },
		value(n) { let s = 0; for (let i = 0; i < n; i++) { apart(set, i); s += +(new A(i) OP p); apart(put, i); s += +(box.a OP box.b); apart(put, i); s += +(arr[0] OP arr[1]); } return s; },
	};
})(); ""`
	ops := []string{"<", "<=", ">", ">=", "+", "-", "*", "/", "%", "**", "&", "|", "^", "<<", ">>", ">>>"}
	for _, tier := range []string{"optimized", "baseline"} {
		if tier == "baseline" {
			// Its operands are in registers of the frame, whatever the operator.
			ops = []string{"<", ">=", "+", "-"}
		}
		for _, op := range ops {
			t.Run(tier+"/"+op, func(t *testing.T) {
				// Serial: it forces collections.
				setTestSwitch(t, func(c *testConfig) {
					if tier == "baseline" {
						c.jit.baselineTier, c.jit.baselineOnly, c.jit.baselineFirst = true, true, false
					}
				})
				src := strings.ReplaceAll(setup, "OP", op)
				var held weak.Pointer[byte]
				met, lost := 0, 0
				install := func(r *Runtime) {
					native := func(name string, f func(args []Value)) {
						r.global.setOwnRaw(r.atoms.intern(name), Obj(r.newNativeFunc(name, 0, func(_ *Runtime, _ Value, args []Value) (Value, error) {
							f(args)
							return Undefined, nil
						})), propDefault)
					}
					native("hold", func(args []Value) { held = weak.Make((*byte)(args[0].ref)) })
					// Called by Go, and what it left past the running frames, which
					// the collector scans, cleared: no frame holds the operand but
					// for the operator.
					native("apart", func(args []Value) {
						if _, err := r.Call(args[0], Undefined, args[1:]); err != nil {
							t.Error(err)
						}
						if r.stackHigh > r.stackTop {
							clear(r.stack[r.stackTop:r.stackHigh])
						}
					})
					native("collect", func([]Value) {
						runtime.GC()
						if met++; held.Value() == nil {
							lost++
						}
					})
				}
				r, run := jitTierRuntimeWithForTest(t, jitInvocationsForFeedback, src, install)
				for _, fn := range []string{"bound", "inlined", "props", "elems", "value", "strings", "bigs"} {
					met, lost = 0, 0
					for i := range 6 {
						// The code is compiled by then: the collections, which
						// take the time, in the last run.
						run(`(on = ` + strconv.FormatBool(i == 5) + `, fns.` + fn + `(32))`)
					}
					if lost != 0 || met == 0 {
						t.Errorf("%s: %d of %d collections freed the operand still to be converted", fn, lost, met)
					}
				}
				if _, calls, _ := r.JITCompareCounts(); tier == "optimized" && strings.ContainsAny(op, "<>") && len(strings.Trim(op, "=")) == 1 && r.jitInOn() && calls == 0 {
					t.Error("no method called by the native routine")
				}
			})
		}
	}
}

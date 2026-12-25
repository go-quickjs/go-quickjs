//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
	"unsafe"
)

// bridgeGivenSetup is what TestBridgeGivenFrame's cases read: w and v,
// functions the interpreter runs (a with statement), which a level calls by
// the handlers, its frame made theirs there; key, whose read by a key is a
// call of Go that takes no level; px, whose property's read has Go take the
// level; down, the interpreted caller of X, past tailCallDepth where d is
// 40.
const bridgeGivenSetup = `
var o = { a: 1, b: 2, c: 3, d: 4, e: 5, f: 6, g: 7, h: 8, i: 9 };
var ks = ["a", "b", "c", "d", "e", "f", "g", "h", "i"];
var px = new Proxy({ v: 1 }, {});
function w(x) { var env = { x: x }; with (env) { return x + 1 } }
function v(x) { var env = { x: x }; with (env) { if (x % 7 === 3) throw new Error("v" + x); return x + 2 } }
function trace(x) { var env = { x: x }; with (env) { return new Error("t").stack.split("\n").slice(0, 5).map(function (l) { return l.trim().split(" ")[1] }).join() + x } }
function at(e) { return e.stack.split("\n").slice(0, 7).join() }
function atw(x) { var env = { x: x }; with (env) { return at(new Error("w" + x)) } }
var pt = new Proxy({}, { get: function (o, k) { return at(new Error(k)) } });
function mk(k) { return function () { return k } }
function loop(x) { "use strict"; var t = 0; for (var j = 0; j < 3; j++) t += j * x; return t }
function down(n, d) {
	if (d > 0) return down(n, d - 1);
	var s = "";
	for (var i = 0; i < n; i++) { try { s += run(i) + ";" } catch (e) { s += e.message + ";" } }
	return s;
}
function drive(n) { return down(n, 0) + "/" + down(n, 40) }
`

// bridgeGivenCases are TestBridgeGivenFrame's: run(i) is called from the
// interpreter, and has the bridge enter X, whose frame is the handlers' from
// its call of w, and is given to Y's code natively past tailCallDepth.
var bridgeGivenCases = []struct {
	name, src string
	// native says a native callee of the level gives its frame, not the
	// level its own; none, that no frame is given, as a generator
	// function's code is not a call's; tier, that one is with baseline code
	// first alone, the caller's then, optimized code's else.
	native, none, tier bool
}{
	{name: "a call by the handlers", src: `
function Y(x) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < 2; j++) t += j; t += w(x); t += w(t); return "Y" + t + px.v }
function X(x) { "use strict"; var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); return Y(x + t) }
function run(i) { mk(i); var s = X(i); return s }`},
	{name: "two gives, a call by the handlers", src: `
function Z(x, y) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < 2; j++) t += j; t += w(y); return "Z" + t + px.v + y }
function Y(x) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < 2; j++) t += j; return Z(t, x) }
function X(x) { "use strict"; var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); return Y(x + t) }
function run(i) { mk(i); var s = X(i); return s }`},
	{name: "a give after a give and a call", src: `
function Z(x, y) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < 2; j++) t += j; t += w(y); return "Z" + t + px.v + y }
function Y(x) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < 2; j++) t += j; t += w(x); return Z(t, x) }
function X(x) { "use strict"; var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); return Y(x + t) }
function run(i) { mk(i); var s = X(i); return s }`},
	{name: "a take", src: `
function Y(x) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < 2; j++) t += j; return "Y" + t + px.v + Object.keys(px).length }
function X(x) { "use strict"; var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); return Y(x + t) }
function run(i) { mk(i); var s = X(i); return s }`},
	{name: "a throw by the handlers' callee", src: `
function Y(x) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < 2; j++) t += j; return "Y" + v(x) + t }
function X(x) { "use strict"; var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); return Y(x + t) }
function run(i) { mk(i); var s = X(i); return s }`},
	{name: "a throw, caught in the callee", src: `
function Y(x) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < 2; j++) t += j; try { t += v(x) } catch (e) { t += e.message } return "Y" + t + px.v }
function X(x) { "use strict"; var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); return Y(x + t) }
function run(i) { mk(i); var s = X(i); return s }`},
	{name: "a throw of its own", src: `
function Y(x) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < 2; j++) t += j; if (x % 5 === 1) throw new Error("y" + x + px.v); return "Y" + t }
function X(x) { "use strict"; var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); return Y(x + t) }
function run(i) { mk(i); var s = X(i); return s }`},
	{name: "a stack trace", src: `
function Y(x) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < 2; j++) t += j; return "Y" + trace(x) + t + trace(t) }
function X(x) { "use strict"; var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); return Y(x + t) }
function run(i) { mk(i); var s = X(i); return s }`},
	{name: "captures", src: `
var seen = [];
function Y(x) { "use strict"; var a = o[ks[x % 9]], b = a * x; for (var j = 0; j < 2; j++) a += j; seen.push(function () { return a + ":" + b }); a += px.v; b += w(a); return "Y" + a }
function X(x) { "use strict"; var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); return Y(x + t) }
function run(i) { mk(i); var s = X(i); if (seen.length > 5) { for (var j = 0; j < seen.length; j++) s += seen[j]() + " "; seen = [] } return s }`},
	{name: "the arguments", src: `
function Y(x) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < arguments.length; j++) t += arguments[j]; t += w(x); return "Y" + t + px.v + arguments.length + arguments[0] }
function X(x) { "use strict"; var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); return Y(x + t, x, 3) }
function run(i) { mk(i); var s = X(i); return s }`},
	{name: "new.target", src: `
function Y(x) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < 2; j++) t += j; t += w(x); return "Y" + t + (new.target === undefined) + px.v }
function X(x) { "use strict"; var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); return Y(x + t) }
function run(i) { mk(i); var s = X(i); return s }`},
	{name: "a generator's call", tier: true, src: `
function Y(x) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < 2; j++) t += j; t += w(x); return "Y" + t + px.v }
function X(x) { "use strict"; var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); return Y(x + t) }
function* g(x) { "use strict"; yield X(x); return X(x + 1) }
function run(i) { mk(i); var it = g(i); return it.next().value + it.next().value }`},
	{name: "a generator's object", none: true, src: `
function* g(x) { "use strict"; var t = o[ks[x % 9]]; t += w(x); yield t + px.v; yield t + 1 }
function X(x) { "use strict"; var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); return g(x + t) }
function run(i) { mk(i); var it = X(i); return it.next().value + ":" + it.next().value }`},
	// The mark left set: Y returns with no call by the handlers and no take
	// after the give, and the next levels are entered in its context.
	{name: "the context used again", src: `
function Y(x) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < 2; j++) t += j; return "Y" + t }
function X(x) { "use strict"; var t = 0; for (var j = 0; j < 2; j++) t += j; t += w(x); return Y(x + t) }
function P(x) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < 2; j++) t += j; t += w(x); t += w(t); return "P" + t + px.v }
function C(x) { "use strict"; this.t = o[ks[x % 9]]; for (var j = 0; j < 2; j++) this.t += j; this.u = w(x) + w(this.t); this.n = new.target === C; this.p = px.v }
function A(x) { "use strict"; var t = o[ks[x % 9]]; for (var j = 0; j < arguments.length; j++) t += arguments[j]; t += w(x); t += w(t); return "A" + t + px.v + arguments[1] }
function run(i) { mk(i); var s = X(i) + P(i) + X(i); var c = new C(i); s += c.t + ":" + c.u + c.n + c.p + (c instanceof C); return s + X(i) + A(i, 5, 6) }`},
	// Marks of a native callee's: the level's own frame is as it was.
	{name: "a native callee's give", native: true, src: `
function N2(x, d) { "use strict"; var t = loop(x); return d > 0 ? N1(t, d - 1) : t + 1 }
function N1(x, d) { "use strict"; var t = loop(x + 1); return N2(t % 1000, d) }
function P(x) { "use strict"; var t = w(x); t += N1(x, 2); t += o[ks[x % 9]]; t += w(t); t += N1(t, 2); return "P" + t + px.v }
function C(x) { "use strict"; this.t = w(x); this.t += N1(x, 2); this.t += o[ks[x % 9]]; this.u = w(this.t) + N1(x, 2); this.n = new.target === C; this.p = px.v }
function A(x) { "use strict"; var t = w(x) + arguments.length; t += N1(x, 2); t += o[ks[x % 9]]; t += w(t); t += N1(t, 2); return "A" + t + px.v + arguments[1] }
function run(i) { mk(i); var c = new C(i); return P(i) + c.t + ":" + c.u + c.n + c.p + (c instanceof C) + A(i, 5, 6) }`},
	// The level's own line and column there: its frame's pc, which the state
	// made again leaves at none, is the call's or the throw's Go was asked
	// for by the time an error reads it.
	{name: "the position after a native callee's give", native: true, src: `
function N2(x, d) { "use strict"; var t = loop(x); return d > 0 ? N1(t, d - 1) : t + 1 }
function N1(x, d) { "use strict"; var t = loop(x + 1); return N2(t % 1000, d) }
function M2(x, d) { "use strict"; var t = loop(x); return d > 0 ? M1(t, d - 1) : at(new Error("m" + t)) + pt.m }
function M1(x, d) { "use strict"; var t = loop(x + 1); return M2(t % 1000, d) }
function P1(x) { "use strict"; var t = w(x); t += N1(x, 2); t += o[ks[x % 9]];
	return t + at(new Error("p" + t)) + 1 }
function P2(x) { "use strict"; var t = w(x); t += N1(x, 2); t += o[ks[x % 9]];
	return t + pt.q + 1 }
function P3(x) { "use strict"; var t = w(x); t += N1(x, 2); t += o[ks[x % 9]];
	return t + atw(t) + 1 }
function P4(x) { "use strict"; var t = w(x); t += N1(x, 2); t += o[ks[x % 9]];
	return t + M1(x, 2) + 1 }
function P5(x) { "use strict"; var t = w(x); t += N1(x, 2); t += o[ks[x % 9]];
	if (x % 9 === 5) t += null[ks[x % 9]];
	return t + 1 }
function P6(x) { "use strict"; var t = w(x); t += N1(x, 2); t += o[ks[x % 9]];
	if (x % 9 === 5) throw new Error("p" + t);
	return t + 1 }
var ps = [P1, P2, P3, P4, P5, P6];
function run(i) { mk(i); var s = ""; for (var j = 0; j < 6; j++) { try { s += (0, ps[j])(i) } catch (e) { s += at(e) } } return s }`},
}

// TestBridgeGivenFrame has a level the bridge entered, whose frame a call by
// the handlers made theirs, give the frame natively to another function's
// code, then call by the handlers, be taken by Go, leave its code or throw
// (bridgeGivenCases): the frame's state is that function's (abi.Context's
// Given), whatever closure's address the state holds. The test has it hold
// the window's: at each call of Go, a state whose frame was given away names
// the window's closure, its code still the giver's. The answers are the
// interpreter's, from the handlers and from baseline code, idle and while
// the collector marks.
func TestBridgeGivenFrame(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range bridgeGivenCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			setup := bridgeGivenSetup + c.src
			want := bridgeStackReference(t, setup, `drive(200)`)
			for _, baseline := range []bool{false, true} {
				for _, marking := range []bool{false, true} {
					t.Run(fmt.Sprintf("baseline=%v/marking=%v", baseline, marking), func(t *testing.T) {
						t.Parallel()
						bridgeGivenRun(t, setup, want, baseline, marking, c.native, c.none || c.tier && !baseline)
					})
				}
			}
		})
	}
}

// bridgeGivenRun is one run of TestBridgeGivenFrame's case of script setup.
func bridgeGivenRun(t *testing.T, setup, want string, baseline, marking, native, none bool) {
	t.Helper()
	if baseline {
		setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier, c.jit.baselineFirst = true, true })
	}
	if marking {
		jitMarkingForTest(t)
	}
	nativeMarking(t, marking)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.jitStress = jitStressConfig{}
	r.SetJITWarmUp(1, 1)
	r.SetJITBackground(false)
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	// The callers the interpreter's: the bridge enters what they call.
	for _, name := range []string{"down", "run"} {
		jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
	}
	for range 3 {
		if _, err := r.Run(compileForTest(t, `drive(20)`)); err != nil {
			t.Fatal(err)
		}
	}
	marks, others := 0, 0
	r.jitTest.goCallWork = func() {
		s := r.jit
		if len(s.bridges) == 0 {
			return
		}
		b := &s.bridges[len(s.bridges)-1]
		n := (*nativeCtx)(nativePtr(&b.nc))
		if b.framed == 0 || n.regs != uintptr(unsafe.Pointer(&r.stack[b.base])) {
			return
		}
		if s.ssaCtxs[b.slot].Given != 0 {
			marks++
		}
		if cl := r.stack[b.base].object().fn().closure; n.cl != uintptr(unsafe.Pointer(cl)) {
			others++
			n.cl = uintptr(unsafe.Pointer(cl))
		}
	}
	args := len(r.argStack)
	v, err := r.Run(compileForTest(t, `drive(200)`))
	if err != nil {
		t.Fatal(err)
	}
	r.jitTest.goCallWork = nil
	if got := v.String().Go(); got != want {
		t.Errorf("got %.400s, want %.400s", got, want)
	}
	bridgeStackEmptyForTest(t, r, args)
	if (marks < 100) != none || (others < 100) != (native || none) {
		t.Errorf("%d calls of Go of a level whose context is marked, %d of one whose frame was given", marks, others)
	}
}

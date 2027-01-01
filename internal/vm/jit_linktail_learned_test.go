//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// linkTailLearnedSetupForTest is the functions of the tests of calls in
// tail position deep in the stack whose site learned its callees (no more
// than jitCallTargets, a call compiled for them, not the generic call):
// three callees, whose code the tests let go of -- a plain one, one that
// loops, one that throws -- called in tail position by step, a native
// callee of deepA and of deepT: deepA makes no call in tail position,
// deepT does (where d is negative, which it never is), so that its
// function's calls in tail position are its level's (jitLevel).
const linkTailLearnedSetupForTest = `"use strict";
	function h0(x) { return x + 1 }
	function h1(x) { var t = 0; for (var k = 0; k < 3; k++) t += x; return t }
	function h2(x) { if (x % 50 === 7) throw new RangeError("t" + x); return x - 1 }
	var hs = [h0, h1, h2]
	function step(i) { return hs[i % 3](i) }
	function deepA(d, i) {
		if (d > 0) { var v = deepA(d - 1, i); return v + 0 }
		var w = step(i);
		return w;
	}
	function deepT(d, i) {
		if (d < 0) return deepT(-d, i);
		if (d > 0) { var v = deepT(d - 1, i); return v + 0 }
		var w = step(i);
		return w;
	}
	function run(n, t) {
		var s = 0, e = "";
		for (var i = 0; i < n; i++) {
			try { s += t ? deepT(40, i) : deepA(40, i) } catch (x) { e += x.constructor.name + x.message + "," }
		}
		return s + ":" + e;
	}`

// TestJITLinkTailLearnedCallees has a native callee's code deep in the
// stack make calls in tail position of the callees its site learned, whose
// code is let go of: their links have no body to jump to, so linkTail
// gives the frame up and the handlers make the call in its caller's
// call's place -- where the caller's function makes no call in tail
// position and where it does, whose level jitLevel takes. The
// interpreter's answers, idle and marking, with calls made by linkTail;
// before, each such call left native code at its guard.
func TestJITLinkTailLearnedCallees(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	letGo := []string{"h0", "h1", "h2"}
	for _, src := range []string{"run(400, false)", "run(400, true)"} {
		want := jitInWantForTest(t, linkTailLearnedSetupForTest, src)
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", src, marking), func(t *testing.T) {
				t.Parallel()
				regNoInline(t)
				got, _, tails, _ := linkInRunForTest(t, marking, linkTailLearnedSetupForTest, src, 3, letGo...)
				if got != want {
					t.Errorf("got %s, want %s", got, want)
				}
				if tails == 0 {
					countErrorf(t, "no call in tail position made by linkTail")
				}
				t.Logf("linkTail calls %d", tails)
			})
		}
	}
}

// linkInTailSetupForTest is linkInSetupForTest's callees called by
// functions that make calls in tail position themselves: loopT, the run's
// own level, and its native callees nest calls.
const linkInTailSetupForTest = `"use strict";
	function f0(x) { return x + 1 }
	function f1(x, y) { return (x | 0) * 2 + (y === undefined ? 0 : 1000) }
	function f2(x) { var t = 0; for (var k = 0; k < 3; k++) t += x; return t }
	function f3(x) { return String(x).length + Math.max(x, 3) }
	function f4(x) { if (x % 50 === 7) throw new RangeError("t" + x); return x - 1 }
	function f5(x) { try { return f4(x) } catch (e) { return -1 } }
	function f6(x) { return x === 399 ? new Error("s").stack.split("\n").length : x }
	var fs = [f0, f1, f2, f3, f4, f5, f6]
	function loopT(n, again) {
		var s = 0, t = "";
		for (var i = 0; i < n; i++) {
			try { s += fs[i % 7](i) } catch (e) { t += e.constructor.name + e.message + "," }
		}
		if (again) return loopT(n, false);
		return s + ":" + t;
	}
	function nest(n) { var a = loopT(n, false); return a + "|" + loopT(n, true) }`

// TestJITLinkInFromLevelWithTailCalls has the code of a function that
// makes calls in tail position -- the run's own level and a native callee's
// -- make native calls of functions with no optimized code, which the
// handlers make (linkIn), its level taken by jitLevel though its function
// may give its frame away; then its own call in tail position. The
// interpreter's answers, idle and marking, with calls made by linkIn;
// before, jitLevel refused such a level, and each call was Go's.
func TestJITLinkInFromLevelWithTailCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	letGo := []string{"f0", "f1", "f2", "f3", "f4", "f5", "f6"}
	for _, src := range []string{"loopT(400, true)", "nest(400)"} {
		want := jitInWantForTest(t, linkInTailSetupForTest, src)
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", src, marking), func(t *testing.T) {
				t.Parallel()
				regNoInline(t)
				got, ins, _, _ := linkInRunForTest(t, marking, linkInTailSetupForTest, src, 3, letGo...)
				if got != want {
					t.Errorf("got %s, want %s", got, want)
				}
				if ins == 0 {
					countErrorf(t, "no call made by linkIn")
				}
				t.Logf("linkIn calls %d", ins)
			})
		}
	}
}

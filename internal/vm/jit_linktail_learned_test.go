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
// callee of deepA.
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
	function run(n) {
		var s = 0, e = "";
		for (var i = 0; i < n; i++) {
			try { s += deepA(40, i) } catch (x) { e += x.constructor.name + x.message + "," }
		}
		return s + ":" + e;
	}`

// TestJITLinkTailLearnedCallees has a native callee's code deep in the
// stack make calls in tail position of the callees its site learned, whose
// code is let go of: their links have no body to jump to, so linkTail
// gives the frame up and the handlers make the call in its caller's
// call's place. The interpreter's answers, idle and marking, with calls
// made by linkTail; before, each such call left native code at its
// guard.
func TestJITLinkTailLearnedCallees(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	letGo := []string{"h0", "h1", "h2"}
	for _, src := range []string{"run(400)"} {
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
					t.Error("no call in tail position made by linkTail")
				}
				t.Logf("linkTail calls %d", tails)
			})
		}
	}
}

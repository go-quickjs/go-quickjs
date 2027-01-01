//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITInRebindUnderLoop has a native callee's level called by a
// built-in's loop -- forEach's callback, called natively by the loop of
// the function that calls forEach, itself a native callee of a run Go
// enters again and again -- call functions the handlers run (jitIn), a
// throw and a stack trace among them. Go puts the built-in's frame below
// the callback's level (jitRegNestedBegin); jitIn's depth of the level's
// frame had once not counted it, put the level's frame at the built-in's
// slot, the handlers' callees' frames over the one Go made for the level,
// and the call's end read a frame no one had made -- Web Tooling's buble
// with the baseline tier crashed in nativePop. Both count it, Go by
// jitInLoopBelow and jitIn by the level's depth word: the level's calls
// are jitIn's in every run, the ones whose callee throws ended by Go
// (jitInEnd), and no level's frame depth is off the one Go makes. The interpreter's answers,
// with the baseline tier and without, idle and marking.
func TestJITInRebindUnderLoop(t *testing.T) {
	t.Parallel()
	const setup = `
	function c(x) { if (x % 13 === 4) throw new RangeError("c" + x); return x + 1 }
	function stk(x) { try { null.p } catch (e) { return e.stack.split(String.fromCharCode(10)).slice(1, 6).map(l => l.trim().split(" ")[1]).join("/") } }
	function b(x) {
		var t = 0, arr = [x, x + 1, x + 2];
		arr.forEach(function (y) { try { t += c(y) } catch (e) { t -= 1 } if (y % 101 === 7) t += stk(y) });
		return t;
	}
	function a(n) { var s = ""; for (var i = 0; i < n; i++) s += b(i * 7 + n) + ","; return s }
	function drive(n) { var s = ""; for (var j = 0; j < n; j++) s += a.call(null, j % 5 + 1) + ";"; return s }`
	const src = "drive(400)"
	want := jitInWantForTest(t, setup, src)
	for _, tier := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("baselineTier=%v/marking=%v", tier, marking), func(t *testing.T) {
				t.Parallel()
				setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier = tier })
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				r.SetJITWarmUp(1, 1)
				if _, err := r.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"c", "stk", "drive"} {
					jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
				}
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != want {
					t.Errorf("got %.300s, want %.300s", got, want)
				}
				ins, fall, att, ends := r.JITInCounts()
				_, off := r.JITInRebinds()
				if off != 0 {
					t.Errorf("%d levels' frame depths off Go's", off)
				}
				// drive's 400 runs of a: the level's calls run by the
				// handlers in each, the throwing callees' ends Go's.
				if ends < 100 || ins < 1000 {
					countErrorf(t, "ends %d, calls %d: the level under the loop not taken natively", ends, ins)
				}
				if att != 0 {
					t.Errorf("%d native contexts given, want none", att)
				}
				t.Logf("calls %d, left to Go %d, ended by Go %d, refused %v", ins, fall, ends, r.JITInRefusals())
			})
		}
	}
}

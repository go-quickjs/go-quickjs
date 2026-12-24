//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// arrowFrameSetup calls a sloppy arrow that reads no this by
// Function.prototype.call with a receiver of the caller's, from a loop
// native code runs, the arrow calling a function whose stack trace reads
// the arrow's frame's receiver (CallSite's getThis): the this the arrow
// captured, the global object, as the interpreter's call gives it.
const arrowFrameSetup = `
var lexSelf = this, other = {tag: "other"};
function peekFrames() {
	var old = Error.prepareStackTrace;
	Error.prepareStackTrace = function (e, sites) { return sites };
	var sites = new Error().stack;
	Error.prepareStackTrace = old;
	var a = sites[1];
	return String(a.getThis() === lexSelf) + "," + String(a.getThis() === other) + "," + a.getFunctionName();
}
var peekArrow = () => peekFrames();
function viaSeen(n) {
	for (var i = 0, seen = ""; i < n; i++) {
		seen = peekArrow.call(other);
		if (seen.slice(0, 4) !== "true") break;
	}
	return seen + "," + i;
}
`

// TestJITArrowFrameThis runs arrowFrameSetup's calls against the
// interpreter, compiled at once and in the background, under the stress's
// budgets and deoptimizations, idle and with the collector marking. The
// frame Go makes of the arrow's level (jitRegPushLevel) gives it the this
// it captured: native code had called it with the call's receiver in its
// register 1, which no code of the arrow's reads, and the frame showed the
// stack trace that receiver -- "false,true,peekArrow" from the first or
// second call native code made, where the interpreter's is
// "true,false,peekArrow" at every call.
func TestJITArrowFrameThis(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	stresses := []jitStressConfig{{}, {background: true}, {threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}}
	for _, marking := range []bool{false, true} {
		for _, c := range stresses {
			t.Run(fmt.Sprintf("marking=%v/%+v", marking, c), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				jitAgreesForTestWith(t, c, arrowFrameSetup, `viaSeen(1)`, `viaSeen(500)`, `viaSeen(500)`)
			})
		}
	}
}

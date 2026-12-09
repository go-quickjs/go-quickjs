//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// jitScriptCallsSetup's loops make calls of Go that run script -- an
// argument's toString or an operand's valueOf -- which assigns a local a
// closure captures, read after the loop, or replaces or detaches the typed
// array the loop reads, read after the call.
const jitScriptCallsSetup = `
	function parse(n, odd) {
		var c = 0, v = 0
		var o = { toString() { v++; return '1' } }
		for (var i = 0; i < n; i++) c += parseInt(i === n - 1 || odd && i === n - 2 ? o : 2.5)
		return c + ':' + v
	}
	function parseTyped(n, odd) {
		var buf = new ArrayBuffer(8), a = new Uint8Array(buf), c = 0
		a[0] = 3
		var o = { toString() { buf.transfer(); return '1' } }
		for (var i = 0; i < n; i++) c += parseInt(odd && i === n - 2 ? o : 2.5) + a[0]
		return c
	}
	function work(i) { var t = 0; for (var j = 0; j < 8; j++) t = (t * 31 + i + j) | 0; return t & 1 }
	function equal(n, odd) {
		var c = 0, v = 0
		var o = { valueOf() { v++; return 1 } }
		for (var i = 0; i < n; i++) {
			if ((i === n - 1 || odd && i === n - 2 ? o : 2) == 1) c++
			c += work(i)
		}
		return c + ':' + v
	}
	function equalTyped(n, odd) {
		var a = new Uint8Array(8), c = 0
		a[0] = 3
		var o = { valueOf() { if (odd) { a = new Uint8Array(4); a[0] = 5 } return 1 } }
		for (var i = 0; i < n; i++) {
			if ((i === n - 2 ? o : 2) == 1 || i === 0) c += a[0]
			c += work(i)
		}
		return c
	}
	function joined(n) {
		var s = 'a', t = 0
		for (var i = 0; i < n; i++) { s = s + 'b'; t += s.charCodeAt(i & 7) }
		return t
	}
`

// TestJITCallsOfGoRunScript checks that a call of Go that may run script
// -- parseInt of an object, a loose equality of an object and a number --
// has native code read again what the script may change: a local a
// closure assigns, and the typed array a loop reads. Each answer is the
// interpreter's, idle and marking, the calls made natively. And a
// charCodeAt of a rope, whose unit Go reads for native code
// (ssa.GoCharCode) and which runs no script, reads its units.
func TestJITCallsOfGoRunScript(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		for _, fn := range []string{"parse", "parseTyped", "equal", "equalTyped", "joined"} {
			t.Run(fmt.Sprintf("%s/marking=%v", fn, marking), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				r, run := jitTierRuntimeForTest(t, jitInvocationsForFeedback, jitScriptCallsSetup)
				arg := func(odd bool) string {
					if fn == "joined" {
						return fmt.Sprintf("%s(300)", fn)
					}
					return fmt.Sprintf("%s(2000, %v)", fn, odd)
				}
				for range 20 {
					run(arg(false))
				}
				st := r.RegNativeStats()
				entries, stubs, strNat := r.JITStats().SSAEntries, r.jit.goStub, r.jit.strNative
				_, cmpCalls, _ := r.JITCompareCounts()
				for range 3 {
					run(arg(true))
				}
				if r.JITStats().SSAEntries == entries {
					t.Errorf("%s never ran natively", fn)
				}
				// The script run by a call of Go, or by the native comparison's
				// call of valueOf (jitCompare), which a level the handlers'
				// bridge entered makes: equal's code, entered by the bridge
				// from the script's own calls once its link is given.
				_, cmpCalls2, _ := r.JITCompareCounts()
				if a := r.RegNativeStats(); fn != "joined" && a.GoCalls == st.GoCalls && a.Hosts == st.Hosts && cmpCalls2 == cmpCalls {
					t.Errorf("%s's script ran at no call of Go nor by the native comparison", fn)
				}
				if fn == "joined" && r.jit.goStub == stubs && r.jit.strNative == strNat {
					t.Errorf("joined made no call of Go's or native string routines")
				}
			})
		}
	}
}

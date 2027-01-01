//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// applyFeedbackSrc is Box2D's forwarding constructor: K hands its
// arguments to K.init, a property of K itself, which no read just before
// the apply finds (jitRegForwardGuess); make constructs with it.
const applyFeedbackSrc = `
	function K() { K.init.apply(this, arguments) }
	K.init = function(x, y) { this.x = x; this.y = y }
	function make(i) { return new K(i, i + 1) }
	function drive(n) { var s = 0; for (var i = 0; i < n; i++) { var k = make(i); s += k.x * 2 + k.y } return s }
`

// The interpreter records what K's apply_args calls as the site's call
// feedback (jitRegApplyMet), so that its forward is settled on K.init
// before K is first compiled: no call of Go makes the forward, nor does
// native code leave there, and K's learning knows K.init from the
// interpreter's runs alone. Before, the forward was learned only at native
// code's calls of Go, each construction's until a compile for it was due:
// Box2D's 16 such forwarders made 203 of them a run. Answers are the
// interpreter's, with the collector idle and marking; the Go table records
// no lattice and feeds nothing.
func TestJITApplyFeedbackSettlesTheForward(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, native := range []bool{true, false} {
		for _, marking := range jitMarkingModes() {
			t.Run(fmt.Sprintf("native=%v/marking=%v", native, marking), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				events := jitTierTraceForTest(t)
				want := newTestRuntime(t, Config{}.withNative(native))
				t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
				r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
				r.jitCallThreshold, r.jitICThreshold = jitInvocationsForCompile, jitInvocationsAfterICUpdate
				r.SetJITReport(true)
				for _, rt := range []*Runtime{want, r} {
					if _, err := rt.Run(compileForTest(t, applyFeedbackSrc)); err != nil {
						t.Fatal(err)
					}
				}
				run := func(round int, src string) {
					wv, werr := want.Run(compileForTest(t, src))
					gv, gerr := r.Run(compileForTest(t, src))
					if werr != nil || gerr != nil {
						t.Fatalf("round %d %s: error %v, interpreter's %v", round, src, gerr, werr)
					}
					if gv.Number() != wv.Number() {
						t.Fatalf("round %d %s: got %v, interpreter %v", round, src, gv.Number(), wv.Number())
					}
				}
				k := jitGlobalClosure(r, "K")
				// A few constructions, which no compile follows: what the
				// interpreter's runs teach K's learning.
				run(0, `drive(8)`)
				rpc := -1
				for i, w := range k.reg.rc.Code {
					if w.Op() == bytecode.RApplyArgs {
						rpc = i
					}
				}
				if jitRegEntryOfForTest(r, k) != nil {
					t.Fatalf("K compiled after 8 constructions")
				}
				l := r.jit.regLearned[r.jitRegKeyOf(k)]
				fed := l != nil && jitCountAt(l.nativeCalls, rpc) == 1 && l.nativeCalls[0].obj.is(r.objGetOwn(r.objGetOwn(r.global, r.atoms.intern("K")).value().Object(), r.atoms.intern("init")).value().Object())
				if native && !fed {
					t.Errorf("K's forward not settled on K.init by the interpreter's runs")
				}
				if !native && l != nil && jitCountAt(l.nativeCalls, rpc) != 0 {
					t.Errorf("the Go table fed K's forward")
				}
				for i := range 40 {
					run(1+i, `drive(100)`)
				}
				st := r.RegNativeStats()
				withCode, noCode := uint64(0), uint64(0)
				for op, n := range st.GoCallOps {
					switch {
					case op == "apply_args->function with code":
						// A function with code that native code was not
						// compiled to call.
						withCode += n
					case strings.HasPrefix(op, "apply_args"):
						noCode += n
					}
				}
				t.Logf("tier trace:\n%s", jitTierLinesFull(*events))
				t.Logf("forwards of Go: %d of a function with code, %d of one with none; exits at apply_args %d", withCode, noCode, st.HostOps["apply_args"])
				if !native {
					return
				}
				if withCode != 0 {
					t.Errorf("%d forwards made by Go of a function with code; want none", withCode)
				}
				if noCode > 1 {
					// K's first code's first call of K.init, which had no
					// code yet, compiled as K's callee then.
					t.Errorf("%d forwards made by Go of a function with no code; want at most 1", noCode)
				}
				if n := st.HostOps["apply_args"]; n != 0 {
					t.Errorf("%d exits at apply_args; want none", n)
				}
			})
		}
	}
}

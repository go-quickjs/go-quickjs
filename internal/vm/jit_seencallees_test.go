//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// A method call whose method an element's read put in its window,
// o.table[k](o), has met no method of the get_method_w before it that
// wrote the same register for an earlier call (jitRegSeenCallees): the
// read before it is the last instruction to write the register, or there
// is none. Taking the earlier call's methods as its own, Gameboy's
// o.LINECONTROL[line](o) learned o.checkIRQMatching, read for the call
// before it, as a target, called it natively and inlined it behind a
// check its callee never passed. The live asking and a snapshot's site
// facts (jitCallSiteFacts) answer alike, and the compiled code learns no
// such target.
func TestJITSeenCalleesOfTheirOwnRead(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		function Core() { this.ime = 1; this.a = 3; this.b = 5; this.m = 0; this.line = 0; this.table = [] }
		function check() { if (this.ime) this.m = this.a & this.b & 31 }
		Core.prototype.check = check
		function step(o) { o.line = (o.line + 1) % 3; o.check(); o.table[o.line](o) }
		var c = new Core()
		c.table = [function (o) { o.a = (o.a + 1) & 255 }, function (o) { o.b = (o.b + 3) & 255 }, function (o) { o.a = (o.a + 7) & 255 }]
		function run(n) { let t = 0; for (let i = 0; i < n; i++) { step(c); t = (t + c.m) | 0 } return t }
	`
	r := jitAgreesForTest(t, setup, `run(300)`, `run(300)`, `run(300)`)
	cl, check := jitGlobalClosureForTest(r, "step"), jitGlobalClosureForTest(r, "check")
	rc := cl.reg.rc
	// The table's call, the function's last method call, and the premise:
	// a get_method_w of its window's register, the check's, before it.
	calls := jitPortCallPCs(r, cl)
	if len(calls) != 2 {
		t.Fatalf("step has %d method calls, want 2", len(calls))
	}
	rpc := calls[1]
	w := rc.Code[rpc]
	premise := false
	for q := rpc - 1; q >= 0; q-- {
		if x := rc.Code[q]; x.Op() == bytecode.RGetMethodW && x.A() == w.A() {
			premise = true
		}
	}
	if !premise {
		t.Fatalf("step's table call's register is written by no get_method_w before it")
	}
	for _, c := range r.jitRegSeenCallees(cl, rc, rpc, w) {
		if c.cl.fn == check.fn {
			t.Errorf("the table's call has seen check, the call before it's method")
		}
	}
	site := int(w.C())
	facts, _ := jitCallSiteFacts(r, cl, cl.regCalls)
	if site < len(facts) {
		for _, c := range facts[site].seen {
			if c.cl.fn == check.fn {
				t.Errorf("a snapshot's facts of the table's call have seen check")
			}
		}
	}
	// The check's own call has seen it.
	first := calls[0]
	if seen := r.jitRegSeenCallees(cl, rc, first, rc.Code[first]); len(seen) != 1 || seen[0].cl.fn != check.fn {
		t.Errorf("the check's call has seen %d callees, want check alone", len(seen))
	}
	// What step's code learned, compiled or inlined in run's.
	e := jitPortLife(r, cl)
	if e == nil {
		t.Fatalf("step has learned nothing")
	}
	for _, x := range e.nativeCalls {
		if cl := x.closure(); int(x.pc) == rpc && cl != nil && cl.fn == check.fn {
			t.Errorf("step's code learned check as a target at the table's call")
		}
	}
}

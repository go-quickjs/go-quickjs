//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestJITNativeCalleesCallsOfGoNotStretches has a function whose code Go
// enters and its native caller calls natively, each run making a call of
// Go, and has Go enter it a few times after the caller's tens of thousands
// of calls: the entries' judgment (jitRegStretchWork) counts its entries'
// stretches and the calls of Go made in them, not the calls it made as a
// native callee, whose work it does not count either (that is calleeWork,
// which jitRegCalleeProfit judges them by). Counted with them, those calls
// judged it slow at the next of Go's entries, 38,715 stretches against the
// entries' work: Typescript's IfStatement and VarDecl emit after their
// second entry.
func TestJITNativeCalleesCallsOfGoNotStretches(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		var o = {a: 1, b: 2}
		function fwd(x) { var s = 0; for (var i = 0; i < 20; i++) s += x.a; return s + Object.keys(x).length }
		function caller(n) { var t = 0; for (var i = 0; i < n; i++) t += fwd(o); return t }`
	var fwd *bytecode.Function
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool { return fn == fwd }
	})
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	jitDefaultsForTest(r)
	r.jitStress.background = false
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	global := func(name string) Value {
		v, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
		return v
	}
	fv, cv, o := global("fwd"), global("caller"), global("o")
	fwd = r.objFn(fv.Object()).closure.fn
	call := func(f, arg Value) {
		t.Helper()
		if _, err := r.Call(f, Undefined, []Value{arg}); err != nil {
			t.Fatal(err)
		}
	}
	// fwd's code, compiled for its own calls, which Go enters.
	for k := 0; ; k++ {
		if cc := r.objFn(fv.Object()).closure.closureCode; cc.jitReg != nil && cc.jitReg.code != nil {
			break
		}
		if k == 100*jitInvocationsForCompile {
			t.Fatal("fwd not compiled")
		}
		call(fv, o)
	}
	// Called natively by caller's code, most of 40,000 times.
	for range 40 {
		call(cv, Int32(1000))
	}
	_, e := regProfitEntry(t, r, "fwd")
	st := &e.life.ssaStats
	if e.life.entrySlow || st.nestedGoCalls < 30000 {
		t.Fatalf("fwd judged slow %v before Go's entries, %d calls of Go as a native callee: want not, and most of 40,000", e.life.entrySlow, st.nestedGoCalls)
	}
	// Entered by Go again.
	for range 4 {
		call(fv, o)
	}
	if e.life.entrySlow {
		t.Errorf("fwd judged slow by Go's entries: %d entries, %d calls of Go, %d of them as a native callee, work %d", st.entries, st.goCalls, st.nestedGoCalls, st.work)
	}
}

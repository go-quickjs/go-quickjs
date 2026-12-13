//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
)

// jitUnfedScript is TestJITUnfedCallDeoptimizes': a loop whose method
// call, behind a branch the warm-up never takes, the interpreter has never
// made -- nor read its method -- when the function is compiled; and, in
// h, a call of what is no function, behind such a branch too, which
// throws at every arrival.
const jitUnfedScript = `
	var helpers = { g: function (x) { return x * 2 + 1; } };
	function f(n, take) {
		var s = 0;
		for (var i = 0; i < n; i++) {
			s = (s + i) | 0;
			if (take && (i & 7) == 0) s = (s + helpers.g(i)) | 0;
		}
		return s;
	}
	var none = { g: 1 };
	function h(n, take) {
		var s = 0;
		for (var i = 0; i < n; i++) {
			s = (s + i) | 0;
			if (take && (i & 255) == 0) {
				try { s = (s + none.g(i)) | 0; } catch (e) { s = (s + 3) | 0; }
			}
		}
		return s;
	}`

// jitUnfedRuns runs src on r rounds times, each answer checked against
// want's, and returns how many deoptimizations, host exits and calls of Go
// at op the runs made.
func jitUnfedRuns(t *testing.T, r, want *Runtime, src string, rounds int, op string) (guards, hosts, gocalls uint64) {
	t.Helper()
	wv, err := want.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	before := r.RegNativeStats()
	for range rounds {
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if v.Number() != wv.Number() {
			t.Fatalf("%s = %v, the interpreter's %v", src, v.Number(), wv.Number())
		}
	}
	st := r.RegNativeStats()
	for k, n := range st.GoCallOps {
		if strings.HasPrefix(k, op+"->") {
			gocalls += n - before.GoCallOps[k]
		}
	}
	return st.Guards - before.Guards, st.HostOps[op] - before.HostOps[op], gocalls
}

// TestJITUnfedCallDeoptimizes checks that a call neither the interpreter
// nor native code made before the compile deoptimizes the code at its
// first arrival (ssa.CallSite's Unfed, jitRegUnfedSeen), as V8's code
// deoptimizes at a call of insufficient feedback, the interpreter giving
// the answers and learning the target, which the code compiled again
// after calls natively: no call of Go, no exit. Before, such a call was
// compiled as a call of Go, which learned its target at every call and
// had the code compiled again for it. A call of what is no function,
// which teaches the interpreter nothing, deoptimizes once (a property
// read of no feedback before it once too): the code compiled again makes
// it a call of Go, not a deoptimization at each compile.
func TestJITUnfedCallDeoptimizes(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTest(t, jitUnfedScript, "f(4000, false)", "f(4000, false)", "f(4000, false)", "f(4000, false)",
		"h(4000, false)", "h(4000, false)", "h(4000, false)", "h(4000, false)")
	want := newTestRuntime(t, Config{})
	defer want.Close()
	if _, err := want.Run(compileForTest(t, jitUnfedScript)); err != nil {
		t.Fatal(err)
	}
	if g, h, c := jitUnfedRuns(t, r, want, "f(4000, true)", 1, "call_method_w"); g == 0 || h != 0 || c != 0 {
		t.Errorf("f's first run past the unfed call: %d deoptimizations, %d host exits, %d calls of Go at call_method_w; want a deoptimization and neither", g, h, c)
	}
	jitUnfedRuns(t, r, want, "f(4000, true)", 4, "call_method_w")
	if g, h, c := jitUnfedRuns(t, r, want, "f(4000, true)", 4, "call_method_w"); g != 0 || h != 0 || c != 0 {
		t.Errorf("f compiled again: %d deoptimizations, %d host exits, %d calls of Go at call_method_w over 2,000 calls of g; want none", g, h, c)
	}
	if g, _, _ := jitUnfedRuns(t, r, want, "h(4000, true)", 1, "call_method_w"); g == 0 {
		t.Errorf("h's first run past the unfed call: no deoptimization")
	}
	jitUnfedRuns(t, r, want, "h(4000, true)", 4, "call_method_w")
	if g, _, _ := jitUnfedRuns(t, r, want, "h(4000, true)", 4, "call_method_w"); g != 0 {
		t.Errorf("h compiled again: %d deoptimizations; want none, the call Go's", g)
	}
}

// TestJITDeoptedFrameJudgedAsItsRun checks that a frame whose run, begun
// at the function's start, deoptimized at a call no run had made goes on
// natively, its code entered at its loop's header judged as that run
// (jitState's regLeftStart) -- as a run begun at the start whose call was
// fed is, which the test runs beside -- not by its calls of Go, which a
// run begun at the start is not judged by as it goes. Judged as on-stack
// replacement's, the loop's framed call of slice had it found slow
// (loopSlow) at once, and the rest of the call ran in the interpreter.
func TestJITDeoptedFrameJudgedAsItsRun(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `function f(s,n){let c=0;for(let i=0;i<n;i++)c+=s.slice(i%3).length+s.toUpperCase().length;return c}`
	want := newTestRuntime(t, Config{})
	wv, err := want.Run(compileForTest(t, setup+"\nf('abc',1000)"))
	want.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, native := range []bool{true, false} {
		// Fed: its calls made in the interpreter first.
		fed := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
		jitWarmForTest(t, fed, setup+"\nf('abc',3)")()
		if v, err := fed.Run(compileForTest(t, "f('abc',1000)")); err != nil || v.Number() != wv.Number() {
			t.Fatalf("native %v, fed: %v, %v; interpreter's %v", native, v, err, wv)
		}
		fl := jitNativeForTest(t, fed, "f")
		// Unfed: compiled at its first call.
		r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
		v, err := jitRunFirstSourceForTest(t, r, setup+"\nf('abc',1000)")
		if err != nil || v.Number() != wv.Number() {
			t.Fatalf("native %v: %v, %v; interpreter's %v", native, v, err, wv)
		}
		life := jitNativeForTest(t, r, "f")
		if life.loopSlow != fl.loopSlow || life.entrySlow != fl.entrySlow || r.jit.hosts != 0 || jitOtherGuards(r) != 0 || r.jit.interpreted > r.jit.shapeDeopts {
			t.Errorf("native %v: loopSlow %v entrySlow %v, fed %v %v; %+v", native, life.loopSlow, life.entrySlow, fl.loopSlow, fl.entrySlow, r.JITStats())
		}
	}
}

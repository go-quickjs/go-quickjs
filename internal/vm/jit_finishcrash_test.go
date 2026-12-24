//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
)

// jitFinishCrashHook has r's derivations panic at their first question
// (jitTestConfig's snapAsked, which a derivation calls as an asker), once:
// where no worker derived, the snapshot's finish derives on the runtime's
// goroutine. It reports how many times it panicked.
func jitFinishCrashHook(r *Runtime) *int {
	n := new(int)
	r.jitTest.snapAsked = func(s *jitSnapshot, _ jitSnapMethod, _ int64, _ bool, _ []any) {
		if s.root.deriving && *n == 0 {
			*n++
			panic("a crash of the snapshot's derivations, a test's")
		}
	}
	return n
}

// jitFinishCrashNoted fails t unless r noted one crash, the test's.
func jitFinishCrashNoted(t *testing.T, r *Runtime) {
	t.Helper()
	if n, list := r.JITCrashes(); n != 1 || len(list) != 1 || !strings.Contains(list[0].Message, "a crash of the snapshot's derivations") {
		t.Fatalf("crashes %d, %+v; want the derivations' noted once", n, list)
	}
	jitCrashesTaken(r)
}

// A crash of the derivations a dropped compile's lowering runs on the
// runtime's goroutine (jitRegDropStale), no worker having begun it, is
// noted, and the host's call goes on: the compile is dropped as any is,
// its function neither held nor refused, asked for again once hot.
func TestJITDroppedFinishCrash(t *testing.T) {
	t.Parallel()
	r := jitUnstartedForTest(t)
	r.jitTest.crashPanics = false
	crashed := jitFinishCrashHook(r)
	tick := uint64(0)
	r.jitTest.flushNow = func() uint64 { return tick }
	cl := jitGlobalClosureForTest(r, "loop")
	key := r.jitRegKeyOf(cl)
	for call := 1; r.jit == nil || r.jit.regPendingJobs[key] == nil; call++ {
		if call > 100 {
			t.Fatalf("no compile pending (%s)", jitBackgroundStateForTest(r, cl))
		}
		jitCallForTest(t, r, `loop(200)`, 19900)
	}
	j := r.jit.regPendingJobs[key]
	for range 2 {
		tick++
		r.jit.flush()
	}
	if *crashed != 1 || r.jit.regPendingJobs[key] != nil || r.jit.bgDropped != 1 || j.state.Load() != jitJobAbandoned {
		t.Fatalf("crashed %d, pending %v, dropped %d, state %d: want the compile dropped, its finish crashed",
			*crashed, r.jit.regPendingJobs[key] != nil, r.jit.bgDropped, j.state.Load())
	}
	jitFinishCrashNoted(t, r)
	if e := r.jit.regCache[key]; e != nil && (e.refusal != "" || e.code != nil) {
		t.Fatalf("the function's entry: refusal %q, code %v; want none", e.refusal, e.code != nil)
	}
	if l := r.jit.regLearned[key]; l != nil && l.busy != 0 {
		t.Fatalf("the function's state is busy (%d)", l.busy)
	}
	for call := 1; r.jit.regPendingJobs[key] == nil; call++ {
		if call > 100 {
			t.Fatal("not handed over again")
		}
		jitCallForTest(t, r, `loop(200)`, 19900)
	}
	if r.jit.bgSubmitted != 2 {
		t.Fatalf("submitted %d: want 2", r.jit.bgSubmitted)
	}
}

// A crash of the derivations the install's finish runs on the runtime's
// goroutine, where the compile's worker left it before them
// (QJS_JIT_STRESS's miss), is noted, and the compile built there from
// feedback asked anew, as every such compile is, installed and right. The
// compile is one gathered with its program, which the worker does not
// derive in its lowering: its hand-over's gather crashes first
// (jitRegSnapshotGuarded).
func TestJITMissedFinishCrash(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitBackgroundRuntime(t)
	r.jitStress = jitStressConfig{threshold: true, background: true, miss: true}
	r.jitTest.crashPanics = false
	gathered, derived := 0, 0
	r.jitTest.snapAsked = func(s *jitSnapshot, _ jitSnapMethod, _ int64, _ bool, _ []any) {
		switch {
		case !s.root.deriving && s.root.p == nil && gathered == 0:
			gathered++
			panic("a crash of the hand-over's gather, a test's")
		case s.root.deriving && derived == 0:
			derived++
			panic("a crash of the snapshot's derivations, a test's")
		}
	}
	if _, err := r.Run(compileForTest(t, jitGatherStopCases[0].src)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		jitCallForTest(t, r, `work(1000)`, 499500)
	}
	n, list := r.JITCrashes()
	if gathered != 1 || derived != 1 || n != 2 || len(list) != 2 || !strings.Contains(list[1].Message, "a crash of the snapshot's derivations") {
		t.Fatalf("gathers crashed %d, derivations %d; crashes %d, %+v: want one of each, noted", gathered, derived, n, list)
	}
	jitCrashesTaken(r)
	cl := jitGlobalClosureForTest(r, "work")
	if !jitHasCodeOfForTest(r, cl) {
		t.Fatalf("work has no code once its finish crashed: %s", jitBackgroundStateForTest(r, cl))
	}
	before := r.JITStats().SSAEntries
	jitCallForTest(t, r, `work(1000)`, 499500)
	if r.JITStats().SSAEntries == before {
		t.Error("work's code not run")
	}
}

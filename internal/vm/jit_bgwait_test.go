//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// A compile in the background that is done while a native call under way
// stands in a context that names no code of its -- a breach of the rule
// that every one does (jitRegCodeNamed), which this test builds by hand,
// its runtime's selfStrict off so that the breach is counted, not a panic
// -- waits for its install (jitRegInstallWaits): Go knows neither that
// level's function nor its code, which may be the code the compile
// replaces. Kept, no longer counted among the compiles the background has
// room for, it is installed at the first check after the breach is gone,
// not thrown away and asked again, built a second time and as often thrown
// away: AWFY's DeltaBlue had thrown away 77 of its 201 compiles so.
func TestJITBackgroundInstallWaitsForNativeCalls(t *testing.T) {
	r := jitBackgroundForTest(t, 1)
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.selfStrict = false })
	e, j := jitRegPendingRecompileForTest(t, r)
	cl := jitGlobalClosureForTest(r, "sum")
	<-j.done
	s := r.jit
	// The breach: a native call's context, a run under way, that names no
	// code (Code 0).
	if len(s.ssaCtxs) == 0 {
		s.ssaCtxs = append(s.ssaCtxs, new(abi.Context))
	}
	ctx := s.ssaCtxs[0]
	top, live, code := s.ctxTop, ctx.Live, ctx.Code
	s.ctxTop, ctx.Live, ctx.Code = 1, abi.LiveCall, 0
	reoptimized, unnamed := s.reoptimized, s.regUnnamed
	r.jitDrain()
	if !j.waiting || len(s.regJobs) != 1 || s.regPendingJobs[e.key] != j || s.jobsFull() || s.bgDiscarded != 0 || jitRegOfForTest(r, cl) != e {
		t.Errorf("under way: waiting %v, jobs %d, pending %v, full %v, discarded %d, replaced %v: want the compile kept, waiting, its room given back",
			j.waiting, len(s.regJobs), s.regPendingJobs[e.key] == j, s.jobsFull(), s.bgDiscarded, jitRegOfForTest(r, cl) != e)
	}
	if s.regUnnamed == unnamed {
		t.Error("the breach read and not counted (regUnnamed)")
	}
	s.ctxTop, ctx.Live, ctx.Code = top, live, code
	jitCallForTest(t, r, `sum(10)`, 45)
	if len(s.regJobs) != 0 || s.regPendingJobs[e.key] != nil || s.bgDiscarded != 0 || s.reoptimized != reoptimized+1 || jitRegOfForTest(r, cl) == e {
		t.Errorf("done: jobs %d, pending %v, discarded %d, reoptimized %d, replaced %v: want the compile installed at the next check",
			len(s.regJobs), s.regPendingJobs[e.key] != nil, s.bgDiscarded, s.reoptimized-reoptimized, jitRegOfForTest(r, cl) != e)
	}
	jitCallForTest(t, r, `sum(100)`, 4950)
}

// A compile waiting for its install (jitRegInstallWaits) is no reason for
// a run of the code it replaces to leave at a call of Go
// (jitRegCompileDueNow): the run goes on in its code, valid, and the
// install comes at the first check after the native calls it waits for --
// a run's own context names no code it would wait for. The run had left
// for it, its exit installing it (jitRegGoOnAt).
func TestJITBackgroundWaitingInstallStays(t *testing.T) {
	t.Parallel()
	r := jitBackgroundForTest(t, 1)
	e, j := jitRegPendingRecompileForTest(t, r)
	cl := jitGlobalClosureForTest(r, "sum")
	<-j.done
	s := r.jit
	run := &jitRegRun{f: &frame{cl: cl}, c: r.regOf(cl), e: e}
	j.waiting = true
	e.life.reopt = true
	r.jitBridgeWordsForTest()
	if r.jitRegCompileDueNow(run, 0) {
		t.Fatal("a compile waiting for the run's code is due at its call of Go")
	}
	reoptimized := s.reoptimized
	jitCallForTest(t, r, `sum(10)`, 45)
	if s.regPendingJobs[e.key] != nil || s.reoptimized != reoptimized+1 || s.bgDiscarded != 0 {
		t.Errorf("pending %v, reoptimized %d, discarded %d: want the waiting compile installed", s.regPendingJobs[e.key] != nil, s.reoptimized-reoptimized, s.bgDiscarded)
	}
}

// A native call under way whose level names the code it runs (its run's
// context's Code, Go's view of the level as it calls Go) does not hold an
// install back (jitRegInstallWaits): the compile is installed at the
// check, and the code it replaced, retired from the cache, stays open --
// not closed, its room not used again -- while that call is under way
// (regInUse), closed once it is done and another check comes. Waiting for
// it, a loop's callee called natively had waited to the loop's end. The
// call here is a loop's: outer's native calls of sumP, whose call of probe
// makes the check.
func TestJITBackgroundInstallNotHeldByNamedCalls(t *testing.T) {
	r := jitBackgroundForTest(t, 1)
	// sumP a level of its own, not inlined into outer's.
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "sumP" }
	})
	var (
		e, ne                     *jitRegEntry
		probed, named, open, used bool
		dropped                   bool
		reoptimized               uint64
	)
	probe := r.NewFunction("probe", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		if e == nil || probed {
			return Undefined, nil
		}
		probed = true
		s := r.jit
		// The check, in sumP's call of Go: its level the top's view, ended
		// before the call goes on.
		jitInViewForTest(r, s.ssaCtxs[0], func(v *abi.Context) { named = r.jitRegCodeNamed(v) == e })
		reoptimized = s.reoptimized
		r.jitStress.checks = 1
		r.jitDrain()
		ne = jitRegOfForTest(r, jitGlobalClosureForTest(r, "sumP"))
		dropped, open, used = e.dropped, e.code != nil, s.regInUse(e)
		reoptimized = s.reoptimized - reoptimized
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("probe"), probe); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(compileForTest(t, `
		function sumP(n) { let s = 0; for (let i = 0; i < n; i++) s += i; probe(); return s }
		function outer(n) { let t = 0; for (let k = 0; k < 3; k++) t += sumP(n); return t }`)); err != nil {
		t.Fatal(err)
	}
	// Both compiled on the spot, then sumP compiled again in the
	// background, the compile done and waiting for its check.
	stress := r.jitStress
	r.jitBackground, r.jitStress = jitOnSpot, jitStressConfig{}
	for range 3 {
		jitCallForTest(t, r, `outer(10)`, 135)
	}
	r.jitBackground, r.jitStress = jitInWorkers, stress
	s := r.jit
	cl := jitGlobalClosureForTest(r, "sumP")
	e0 := jitRegOfForTest(r, cl)
	if e0 == nil || e0.code == nil || e0.invalid || e0.self == 0 {
		t.Fatalf("sumP has no code with a name for contexts: %+v", e0)
	}
	if jitRegOfForTest(r, jitGlobalClosureForTest(r, "outer")) == nil {
		t.Fatal("outer has no code")
	}
	if x := r.jitRegReoptimize(cl, r.regOf(cl), e0, -1); x != nil {
		t.Fatal("compiled again on the spot")
	}
	j := s.regPendingJobs[e0.key]
	if j == nil {
		t.Fatal("not compiled again in the background")
	}
	<-j.done
	// Installed at the check probe makes, none before it.
	e, r.jitStress.checks = e0, math.MaxUint16
	jitCallForTest(t, r, `outer(10)`, 135)
	if !probed {
		t.Fatal("probe was not called")
	}
	if !named {
		t.Error("sumP's level at its call of Go names other code than its own: not a native call's")
	}
	if j.waiting || s.regPendingJobs[e.key] != nil || s.bgDiscarded != 0 || reoptimized != 1 || ne == e || ne == nil || ne.code == nil {
		t.Errorf("under way: waiting %v, pending %v, discarded %d, reoptimized %d, replaced %v: want the compile installed",
			j.waiting, s.regPendingJobs[e.key] != nil, s.bgDiscarded, reoptimized, ne != e)
	}
	if !dropped || !open || !used {
		t.Errorf("the replaced code: dropped %v, open %v, in use %v: want it kept for the call", dropped, open, used)
	}
	s.jitRegCloseRetired()
	if e.code != nil {
		t.Error("the replaced code still open once no call is in it")
	}
	jitCallForTest(t, r, `outer(100)`, 14850)
}

// A native caller's call Go makes of a callee whose compile in the
// background is done asks for its code (jitRegNativeCallee), and that ask
// installs it, as a call entering the callee is a check: native callers'
// calls of a callee Go makes enter none of its code, and AWFY's
// DeltaBlue called markUnsatisfied through Go 11,000 times with its
// compile done, between the checks that installed it.
//
// The test's compile is the only one: the function's own calls spend no
// budget it could compile at (jitRuntimeForTest's threshold of one had
// sum(10)'s call hand a compile of its own to the background, installed
// at whichever check came after it was done -- before the test looked on
// a slow runner, its code there), and the compile is waited for by its
// job's own signal, done, which no check installs.
func TestJITBackgroundCalleeAskInstalls(t *testing.T) {
	t.Parallel()
	r := jitBackgroundRuntime(t)
	r.jitCallThreshold, r.jitICThreshold = math.MaxUint16, math.MaxUint16
	if _, err := r.Run(compileForTest(t, `function sum(n){let s=0;for(let i=0;i<n;i++)s+=i;return s}`)); err != nil {
		t.Fatal(err)
	}
	cl := jitGlobalClosureForTest(r, "sum")
	jitCallForTest(t, r, `sum(10)`, 45)
	j := jitRegJobForTest(t, r, cl)
	r.jitRegSubmit(j)
	<-j.done
	if r.jit.regPendingJobs[j.key] != j || jitHasCodeOfForTest(r, cl) {
		t.Fatalf("pending %v, code %v: want the compile done, not installed", r.jit.regPendingJobs[j.key] == j, jitHasCodeOfForTest(r, cl))
	}
	e := r.jitRegForAs(cl, cl.reg, true)
	if e == nil || e.code == nil || r.jit.regPendingJobs[j.key] != nil || jitRegOfForTest(r, cl) != e {
		t.Fatalf("asked: entry %v, pending %v: want the compile installed and its code given", e != nil && e.code != nil, r.jit.regPendingJobs[j.key] != nil)
	}
	jitCallForTest(t, r, `sum(100)`, 4950)
}

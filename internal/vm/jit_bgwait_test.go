//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// A compile in the background that is done while the code it replaces is
// the callee of a native call under way whose context names no code (Go
// runs the callee) waits for its install (jitRegInstallWaits)
// -- kept, no longer counted among the compiles the background has room
// for -- and is installed at the first check after that call is done, not
// thrown away and asked again, built a second time and as often thrown
// away: AWFY's DeltaBlue had thrown away 77 of its 201 compiles so.
func TestJITBackgroundInstallWaitsForNativeCalls(t *testing.T) {
	r := jitBackgroundForTest(t, 1)
	e, j := jitRegPendingRecompileForTest(t, r)
	cl := jitGlobalClosureForTest(r, "sum")
	<-j.done
	s := r.jit
	// A native call of sum's code under way, its context naming no code
	// (regCalledUnnamed).
	if len(s.ssaCtxs) == 0 {
		s.ssaCtxs = append(s.ssaCtxs, new(abi.Context))
	}
	ctx := s.ssaCtxs[0]
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern("sum"))
	top, live, called, code := s.ctxTop, ctx.Live, ctx.EnterCallee, ctx.Code
	s.ctxTop, ctx.Live, ctx.EnterCallee, ctx.Code = 1, abi.LiveCall, uintptr(unsafe.Pointer(fn.Object())), 0
	reoptimized := s.reoptimized
	r.jitDrain()
	if !j.waiting || len(s.regJobs) != 1 || s.regPendingJobs[e.key] != j || s.jobsFull() || s.bgDiscarded != 0 || jitRegOfForTest(r, cl) != e {
		t.Errorf("under way: waiting %v, jobs %d, pending %v, full %v, discarded %d, replaced %v: want the compile kept, waiting, its room given back",
			j.waiting, len(s.regJobs), s.regPendingJobs[e.key] == j, s.jobsFull(), s.bgDiscarded, jitRegOfForTest(r, cl) != e)
	}
	s.ctxTop, ctx.Live, ctx.EnterCallee, ctx.Code = top, live, called, code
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

// A native call under way whose context names the code it runs
// (abi.Context's Code) does not hold an install back (jitRegInstallWaits):
// the compile is installed at the check, and the code it replaced, retired
// from the cache, stays open -- not closed, its room not used again --
// while that call is under way (regInUse), closed once it is done and
// another check comes. Waiting for it, a loop's callee called natively had
// waited to the loop's end.
func TestJITBackgroundInstallNotHeldByNamedCalls(t *testing.T) {
	r := jitBackgroundForTest(t, 1)
	e, j := jitRegPendingRecompileForTest(t, r)
	cl := jitGlobalClosureForTest(r, "sum")
	<-j.done
	s := r.jit
	if e.self == 0 {
		t.Fatal("sum's code has no name for contexts")
	}
	if len(s.ssaCtxs) == 0 {
		s.ssaCtxs = append(s.ssaCtxs, new(abi.Context))
	}
	ctx := s.ssaCtxs[0]
	top, live, stack, code, host := s.ctxTop, ctx.Live, ctx.Stack, ctx.Code, ctx.Host
	s.ctxTop, ctx.Live, ctx.Code, ctx.Host = 1, abi.LiveCall, uint64(e.self), unsafe.Pointer(r)
	// Its frame, whose header holds the closure where the code lays it:
	// past the stack's top in the VM's stack, where Go reads a native
	// frame's words (jitStackWord).
	at := r.stackTop + 16
	if n := at + 64 + int(e.code.Frame().Header[abi.LevelClosure]); n > len(r.stack) {
		t.Fatalf("a VM stack of %d slots, the frame needs %d", len(r.stack), n)
	}
	ctx.Stack = unsafe.Pointer(&r.stack[at])
	slot := (*unsafe.Pointer)(unsafe.Pointer(ctx.HeaderAt(e.code.Frame(), abi.LevelClosure)))
	*slot = unsafe.Pointer(cl)
	reoptimized := s.reoptimized
	r.jitDrain()
	ne := jitRegOfForTest(r, cl)
	if j.waiting || s.regPendingJobs[e.key] != nil || s.bgDiscarded != 0 || s.reoptimized != reoptimized+1 || ne == e || ne == nil || ne.code == nil {
		t.Errorf("under way: waiting %v, pending %v, discarded %d, reoptimized %d, replaced %v: want the compile installed",
			j.waiting, s.regPendingJobs[e.key] != nil, s.bgDiscarded, s.reoptimized-reoptimized, ne != e)
	}
	if !e.dropped || e.code == nil || !s.regInUse(e) || r.jitRegCodeNamed(ctx) != e {
		t.Errorf("the replaced code: dropped %v, open %v, in use %v, named %v: want it kept for the call",
			e.dropped, e.code != nil, s.regInUse(e), r.jitRegCodeNamed(ctx) == e)
	}
	*slot = nil
	s.ctxTop, ctx.Live, ctx.Stack, ctx.Code, ctx.Host = top, live, stack, code, host
	jitCallForTest(t, r, `sum(10)`, 45)
	s.jitRegCloseRetired()
	if e.code != nil {
		t.Error("the replaced code still open once no call is in it")
	}
	jitCallForTest(t, r, `sum(100)`, 4950)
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

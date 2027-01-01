//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"
)

// jitUnstartedForTest is a runtime that compiles in the background with no
// worker given its compiles (jitTestConfig's bgUnstarted), with loop, a
// function of a loop, defined: what every worker being busy leaves.
func jitUnstartedForTest(t *testing.T) *Runtime {
	t.Helper()
	r := jitBackgroundRuntime(t)
	r.jitTest.bgUnstarted = true
	// A budget a call does a fraction of: asks a few calls apart.
	r.jitCallThreshold = jitInvocationsForCompile
	if _, err := r.Run(compileForTest(t, `function loop(n){let s=0;for(let i=0;i<n;i++)s=(s+i)|0;return s}`)); err != nil {
		t.Fatal(err)
	}
	return r
}

// A function whose compile waits in the background counts a budget again,
// its loops' back edges and its calls, rather than asking at every one: a
// back edge's check is a call of Go, which had made the interpreter slower
// while the function waited than before it was hot.
func TestJITBackgroundWaitCountsABudget(t *testing.T) {
	t.Parallel()
	r := jitUnstartedForTest(t)
	cl := jitGlobalClosureForTest(r, "loop")
	key := r.jitRegKeyOf(cl)
	for call := 1; r.jit == nil || r.jit.regPendingJobs[key] == nil; call++ {
		if call > 100 {
			t.Fatalf("no compile pending (%s)", jitBackgroundStateForTest(r, cl))
		}
		jitCallForTest(t, r, `loop(200)`, 19900)
	}
	jitCallForTest(t, r, `loop(200)`, 19900)
	cc, life := cl.closureCode, r.jitRegLifeOf(cl)
	budget := jitRegBudget(r.jitCallThreshold, cl.reg)
	if cc.jitRegEdgesSet < 2 || life.tierBudget <= 0 || life.tierBudget > budget {
		t.Fatalf("back edges armed with %d, budget left %d: want a budget of %d counted while the compile waits", cc.jitRegEdgesSet, life.tierBudget, budget)
	}
}

// A compile in the background no worker has begun by its function's second
// ask after it was handed over, each a budget spent in the interpreter, is
// taken back and made on the spot, so that a runtime with no worker free
// waits for its code no longer than about twice what compiling on its own
// goroutine costs.
func TestJITBackgroundTakeBack(t *testing.T) {
	t.Parallel()
	jitOSRAtCompileForTest(t)
	r := jitUnstartedForTest(t)
	cl := jitGlobalClosureForTest(r, "loop")
	key := r.jitRegKeyOf(cl)
	var j *jitRegJob
	for call := 1; ; call++ {
		before := r.JITStats().SSAEntries
		jitCallForTest(t, r, `loop(200)`, 19900)
		if r.jit == nil {
			continue
		}
		if p := r.jit.regPendingJobs[key]; p != nil {
			if j != nil && p != j {
				t.Fatalf("call %d: another compile handed over while the first waits", call)
			}
			j = p
			if jitHasCodeOfForTest(r, cl) || j.asked >= jitTakeBackAsks || call > 100 {
				t.Fatalf("call %d: code %v, %d asks: want it waiting", call, jitHasCodeOfForTest(r, cl), j.asked)
			}
			continue
		}
		if j == nil {
			if call > 100 {
				t.Fatalf("call %d: never handed over (%s)", call, jitBackgroundStateForTest(r, cl))
			}
			continue
		}
		if !jitHasCodeOfForTest(r, cl) || r.jit.bgTakenBack != 1 || j.state.Load() != jitJobDone || j.asked != jitTakeBackAsks {
			t.Fatalf("call %d: code %v, taken back %d, state %d, asks %d: want it taken back at ask %d and installed",
				call, jitHasCodeOfForTest(r, cl), r.jit.bgTakenBack, j.state.Load(), j.asked, jitTakeBackAsks)
		}
		// Taken back at a check of the call's loop, which the function's
		// code has no entry at: entered at the next call's start.
		before = r.JITStats().SSAEntries
		jitCallForTest(t, r, `loop(200)`, 19900)
		if r.JITStats().SSAEntries == before {
			t.Fatalf("call %d: the code taken back not entered", call+1)
		}
		break
	}
	// A worker that comes to it after leaves it as it is.
	j.run()
	if j.state.Load() != jitJobDone || j.w != nil {
		t.Fatalf("state %d, workspace %v after a worker's run: want it left done, its workspace given back", j.state.Load(), j.w != nil)
	}
	// The code for the loop, asked for the frame the code was taken back
	// at (jitRegLoopCode), waits for a worker beside it.
	if s := r.jit; s.bgSubmitted != 2 || len(s.regJobs) != 1 || s.regJobs[0].osrAt == 0 || len(s.regPendingJobs) != 0 || s.compiled != 1 {
		t.Fatalf("submitted %d, jobs %d, pending %d, compiled %d: want 2, 1 (the loop's), 0, 1", s.bgSubmitted, len(s.regJobs), len(s.regPendingJobs), s.compiled)
	}
	jitCallForTest(t, r, `loop(100)`, 4950)
}

// jitTaskForTest is a queued compile whose function did waited work, of
// code for a loop where osr.
type jitTaskForTest struct {
	waited int64
	osr    bool
	ran    *[]int64
}

func (j jitTaskForTest) run()              { *j.ran = append(*j.ran, j.waited) }
func (j jitTaskForTest) waitedWork() int64 { return j.waited }
func (j jitTaskForTest) urgent() bool      { return j.osr }

// The workers take the queued compile whose function did most work waiting
// for it, the first queued of those that did as much, so that one no longer
// run waits behind those that are.
func TestJITBackgroundQueueMostWorkFirst(t *testing.T) {
	t.Parallel()
	var ran []int64
	p := &jitWorkerPool{running: 1}
	for _, w := range []int64{3, 0, 9, 9, 1} {
		p.queue = append(p.queue, jitTaskForTest{waited: w, ran: &ran})
	}
	p.work()
	if want := []int64{9, 9, 3, 1, 0}; !slices.Equal(ran, want) {
		t.Fatalf("ran %v: want %v", ran, want)
	}
	if p.running != 0 || len(p.queue) != 0 {
		t.Fatalf("running %d, queued %d after: want none", p.running, len(p.queue))
	}
}

// Code for a loop, a frame running the loop in the interpreter meanwhile,
// is urgent: the workers take the first queued of such compiles before any
// function's, however much work the functions waiting did -- queued
// behind them, NavierStokes' loops waited for every function's compile.
// The functions' then go by their work. The workers are the test's own:
// p.work runs the queue on the test's goroutine.
func TestJITBackgroundQueueLoopsFirst(t *testing.T) {
	t.Parallel()
	var ran []int64
	p := &jitWorkerPool{running: 1}
	for _, j := range []jitTaskForTest{{waited: 3}, {waited: -1, osr: true}, {waited: 9}, {waited: -2, osr: true}, {waited: 1}, {waited: -3, osr: true}} {
		j.ran = &ran
		p.queue = append(p.queue, j)
	}
	p.work()
	if want := []int64{-1, -2, -3, 9, 3, 1}; !slices.Equal(ran, want) {
		t.Fatalf("ran %v: want %v", ran, want)
	}
}

// A compile no worker has begun whose function went unused for an epoch,
// from one of the flush's ticks to the next, is dropped, and asked for
// again once the function is hot again; one whose function ran meanwhile
// stays queued.
func TestJITBackgroundDropsStale(t *testing.T) {
	t.Parallel()
	r := jitUnstartedForTest(t)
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
	look := func() {
		tick++
		r.jit.flush()
	}
	look()
	jitCallForTest(t, r, `loop(200)`, 19900)
	look()
	if r.jit.regPendingJobs[key] != j || r.jit.bgDropped != 0 {
		t.Fatalf("pending %v, dropped %d: want the compile of a function run meanwhile kept", r.jit.regPendingJobs[key] == j, r.jit.bgDropped)
	}
	look()
	if r.jit.regPendingJobs[key] != nil || len(r.jit.regJobs) != 0 || r.jit.bgDropped != 1 || j.state.Load() != jitJobAbandoned || cl.closureCode.jitEnters {
		t.Fatalf("pending %v, jobs %d, dropped %d, state %d, enters %v: want the compile dropped",
			r.jit.regPendingJobs[key] != nil, len(r.jit.regJobs), r.jit.bgDropped, j.state.Load(), cl.closureCode.jitEnters)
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

// A compile in the background is placed by its worker, apart from the code
// the runtime runs meanwhile, and installed as that code; one thrown away
// at its install has it closed.
func TestJITBackgroundPlacesOnTheWorker(t *testing.T) {
	t.Parallel()
	r := jitBackgroundForTest(t, 1)
	e, j := jitRegPendingRecompileForTest(t, r)
	cl := jitGlobalClosureForTest(r, "sum")
	<-j.done
	placed := j.placed
	if placed == nil || len(placed.Text()) == 0 {
		t.Fatalf("placed %v: want the code placed by its worker (err %v)", placed != nil, j.err)
	}
	jitCallForTest(t, r, `sum(10)`, 45)
	if ne := jitRegOfForTest(r, cl); ne == e || ne == nil || ne.code != placed || j.placed != nil {
		t.Fatalf("installed %v, its code the worker's %v: want the placed code installed", ne != e, ne != nil && ne.code == placed)
	}
	_, j = jitRegPendingRecompileForTest(t, r)
	<-j.done
	placed = j.placed
	if placed == nil {
		t.Fatal("not placed by its worker")
	}
	jitRegOfForTest(r, cl).life.deopts++
	jitCallForTest(t, r, `sum(10)`, 45)
	if r.jit.bgDiscarded != 1 || len(placed.Text()) != 0 {
		t.Fatalf("discarded %d, placed code open %v: want it thrown away and closed", r.jit.bgDiscarded, len(placed.Text()) != 0)
	}
}

// A runtime that compiles in the background where GOMAXPROCS is more than 1
// (SetJITBackgroundAuto, WithJIT's default) compiles on the spot where it is
// 1, decided at each compile: with one P, a worker runs only when the
// runtime's goroutine is preempted, which native code never is.
func TestJITBackgroundAutoOneP(t *testing.T) {
	t.Parallel()
	for _, procs := range []int{1, 4} {
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.SetJITBackgroundAuto()
		r.jitTest.procs = procs
		if _, err := r.Run(compileForTest(t, `function loop(n){let s=0;for(let i=0;i<n;i++)s=(s+i)|0;return s}`)); err != nil {
			t.Fatal(err)
		}
		cl := jitGlobalClosureForTest(r, "loop")
		jitCallForTest(t, r, `loop(1000)`, 499500)
		if got, want := r.JITBackground(), procs > 1; got != want || r.jit.bgSubmitted == 0 != !want {
			t.Fatalf("GOMAXPROCS %d: in the background %v, handed over %d: want %v", procs, got, r.jit.bgSubmitted, want)
		}
		if procs == 1 && !jitHasCodeOfForTest(r, cl) {
			t.Fatalf("GOMAXPROCS 1: no code compiled on the spot (%s)", jitBackgroundStateForTest(r, cl))
		}
	}
}

// twoLoopsForTest is two(n, m)'s value: m turns of its first loop, n of
// its second, each wrapping as an int32.
func twoLoopsForTest(n, m int) float64 {
	var s int32
	for i := 0; i < m; i++ {
		s += int32(i)
	}
	for j := 0; j < n; j++ {
		s += int32(j) * 3
	}
	return float64(s)
}

const twoLoopsSrc = `function two(n, m) {
	var s = 0
	for (var i = 0; i < m; i++) s = (s + i) | 0
	for (var j = 0; j < n; j++) s = (s + j * 3) | 0
	return s
}`

// Code for a frame's loop alone (jitRegEntry's frameOnly) waiting in the
// background is never taken back, as code kept beside a function's for a
// loop is not: its frame goes on in the interpreter. Nor do the frame's
// checks meanwhile ask for it again, nor raise its function's urgency, and
// a call meanwhile keeps the function's code asked for. Asked again at each
// raise, it had been taken back onto the runtime's goroutine at the second;
// a call had ended the request, the function warming up a fresh budget.
func TestJITBackgroundFrameOnlyNotTakenBack(t *testing.T) {
	t.Parallel()
	r := jitBackgroundRuntime(t)
	r.jitTest.bgUnstarted = true
	r.SetJITWarmUp(10, 10)
	if _, err := r.Run(compileForTest(t, twoLoopsSrc)); err != nil {
		t.Fatal(err)
	}
	cl := jitGlobalClosureForTest(r, "two")
	key := r.jitRegKeyOf(cl)
	for call := 1; call <= 2; call++ {
		jitCallForTest(t, r, `two(200000, 1)`, twoLoopsForTest(200000, 1))
		j := r.jit.regPendingJobs[key]
		if j == nil || !j.e.frameOnly {
			t.Fatalf("call %d: pending %+v, want the code for the frame's loop alone waiting", call, j)
		}
		life := r.jitRegLifeOf(cl)
		if s := r.jit; s.bgTakenBack != 0 || j.asked != 0 || s.bgSubmitted != 1 || !life.requested || jitHasCodeOfForTest(r, cl) {
			t.Fatalf("call %d: taken back %d, asks %d, submitted %d, asked for %v, code %v: want it waiting, asked for once, the function's code still asked for",
				call, s.bgTakenBack, j.asked, s.bgSubmitted, life.requested, jitHasCodeOfForTest(r, cl))
		}
	}
}

// While the function's code is compiled in the background, in place of
// the code for a frame's loop alone that its first call ran in, its second
// call's frame has no code compiled beside the code for the loop at its
// other loop: the install of the function's code threw such code away.
// The frame goes on in the interpreter there, and has code for that loop
// compiled beside the function's once it is installed.
func TestJITBackgroundNoLoopCodeBesideAPendingCompile(t *testing.T) {
	t.Parallel()
	r := jitBackgroundRuntime(t)
	r.jitStress = jitStressConfig{background: true, checks: 3}
	r.SetJITWarmUp(10, 10)
	if _, err := r.Run(compileForTest(t, twoLoopsSrc)); err != nil {
		t.Fatal(err)
	}
	cl := jitGlobalClosureForTest(r, "two")
	key := r.jitRegKeyOf(cl)
	jitCallForTest(t, r, `two(200000, 1)`, twoLoopsForTest(200000, 1))
	if e := r.jit.regCache[key]; e == nil || e.code == nil || !e.frameOnly || e.life.ssaStats.entries == 0 {
		t.Fatalf("after the first call: %+v, want code for its frame's second loop alone, entered", e)
	}
	jitCallForTest(t, r, `two(1, 200000)`, twoLoopsForTest(1, 200000))
	e := r.jit.regCache[key]
	if e == nil || e.code == nil || e.frameOnly || e.life.ssaSerial != 1 {
		t.Fatalf("after the second call: %+v, want the function's code, compiled once", e)
	}
	if s := r.jit; s.bgDiscarded != 0 || len(s.regJobs) != 0 {
		t.Fatalf("discarded %d, jobs %d: want no compile thrown away, none left", s.bgDiscarded, len(s.regJobs))
	}
	// The first loop's header, the first of those the function's code has
	// no entry at.
	pc := slices.Min(e.unentered)
	if o := e.osrFor(pc); o == nil || o.code == nil {
		t.Fatalf("no code for the first loop (header %d) beside the function's: %+v", pc, e.unentered)
	}
}

// A call that cannot hand the requested compile to the background
// still wants code for entry at the start. A short loop in that call
// must not spend the last frame's remaining OSR budget.
func TestJITBackgroundRequestAtFullQueue(t *testing.T) {
	t.Parallel()
	r := jitUnstartedForTest(t)
	r.jitStress = jitStressConfig{} // No scheduled wait for the jobs below.
	jitCallForTest(t, r, "loop(3)", 3)
	cl := jitGlobalClosureForTest(r, "loop")
	c, s := cl.reg, r.jitState()
	life := r.jitRegLifeOf(cl)
	q := int(c.rc.BackLive[0])
	header := q + 1 + int(regJumpOff(regAt(c.code, q)))
	life.requested, life.osrBudget, life.osrRequestPC = true, 1, uint32(header)
	r.jitRegArmEdges(cl, c)
	// The workers are busy. None of the jobs is this function's.
	for range jitJobsMax {
		s.regJobs = append(s.regJobs, &jitRegJob{})
	}
	e := r.jitRegHot(cl, c, regWork(c))
	s.regJobs = nil
	budget := jitRegBudget(r.jitCallThreshold, c)
	if e != nil || !life.requested || life.osrBudget != budget || cl.closureCode.jitRegEdges != budget {
		t.Fatalf("full queue: request %v, OSR budget %d, back edges %d, want a request with %d left", life.requested, life.osrBudget, cl.closureCode.jitRegEdges, budget)
	}
	r.jitFrameFn, r.jitFramePC = cl.fn, header
	r.jitRegHot(cl, c, r.jitRegOSRBudget(c))
	r.jitFrameFn = nil
	if s.bgSubmitted != 0 {
		t.Fatal("short loop took the queue slot")
	}
	r.jitRegHot(cl, c, regWork(c))
	if j := s.regPendingJobs[r.jitRegKeyOf(cl)]; j == nil || j.e.frameOnly {
		t.Fatal("next call did not queue code for function entry")
	}
}

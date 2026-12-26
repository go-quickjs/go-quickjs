//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
)

// osrWaiting is a runtime whose function sum, in a loop its code has no
// entry at, has that loop's compile waiting in the background for a worker,
// and the compile. each is what the loop calls at each turn.
func osrWaiting(t *testing.T, each string) (r *Runtime, run func(src string), setEpoch func(uint64), j *jitRegJob) {
	t.Helper()
	setEpoch = jitFlushForTest(t)
	jitNoFlushForTest(t)
	r = jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress.primLeave = true
	r.SetJITBackground(true)
	r.jitTest.bgDone = true
	run = func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(osrSetup + `
		function leaf(x) { let s = x; for (let i = 0; i < 3; i++) s = (s * 3 + i) | 0; return s }
		function sum(n, k) {
			const one = new P(1)
			let s = new P(0), l = 0
			for (let i = 0; i < n; i++) {
				const o = i === k ? 1 : obj
				o.a = 1
				s = s.add(one)
				` + each + `
			}
			return s.v
		}`)
	rounds := osrRounds("sum", "")
	for _, s := range rounds[:len(rounds)-1] {
		run(s)
	}
	cl := jitGlobalClosure(r, "sum")
	key := r.jitRegKeyOf(cl)
	s := r.jit
	e := s.regCache[key]
	if e == nil || e.code == nil || len(e.unentered) == 0 {
		t.Fatalf("no code of sum's, or one with an entry at its loop: %+v", e)
	}
	// Asked for as jitRegLoopCode asks for a frame waiting there, no worker
	// free from here.
	s.regDropOSR(e)
	r.jitTest.bgUnstarted, r.jitTest.bgDone = true, false
	r.jitRegCompile(cl, cl.reg, key, false, e.unentered[0], e)
	if j = e.life.osrJob; j == nil {
		t.Fatal("no compile of the loop's waits")
	}
	r.jitTest.bgUnstarted, r.jitTest.bgDone = false, true
	return r, run, setEpoch, j
}

// osrAllRoom reclaims all the cache may at an epoch long after the last
// use, as a full budget's makeRoom does what it needs: the code, then the
// states left with none.
func osrAllRoom(s *jitState, setEpoch func(uint64)) {
	for range 2 {
		s.regAge(s.epoch())
		now := s.epoch() + 10*jitCodeAge
		setEpoch(now)
		for _, x := range s.regVictims(nil, now) {
			s.reclaim(&x, now)
		}
	}
}

// TestJITLoopCompileKeepsItsState has the cache, full, let go of a
// function's code while the compile of a loop of its waits in the
// background, and the function compiled anew before a worker comes to the
// loop's: the state the loop's code will be the function's by stays, so
// that the code is one the cache can let go of again. Let go of, it was
// kept by a state no table named, counted in what the JIT holds until the
// runtime was closed.
func TestJITLoopCompileKeepsItsState(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, run, setEpoch, j := osrWaiting(t, "")
	s := r.jit
	life := j.e.life
	osrAllRoom(s, setEpoch)
	if e := s.regCache[j.key]; e != nil && e.code != nil {
		t.Fatal("sum's code was not let go of")
	}
	if s.regLearned[j.key] != life {
		t.Error("sum's state was let go of while the compile of its loop waits")
	}
	for i := 0; i < 400 && (s.regCache[j.key] == nil || s.regCache[j.key].code == nil); i++ {
		run("sum(2000, -1)")
		runtime.Gosched()
	}
	if e := s.regCache[j.key]; e == nil || e.code == nil {
		t.Fatal("sum was not compiled anew")
	}
	j.run()
	run("sum(20, -1); sum(20, -1)")
	if life.osrJob == j {
		t.Fatal("the loop's compile was not installed or dropped")
	}
	if left := jitHoldsLeft(r); len(left) != 0 {
		t.Errorf("held for nothing once the loop's compile is installed: %v", left)
	}
	run("sum(200000, 5)")
	osrAllRoom(s, setEpoch)
	if j.e.code != nil {
		t.Errorf("the loop's code, %d bytes, is not let go of with its function's", j.e.bytes)
	}
}

// TestJITLoopCompileKeepsItsLinks has the cache let go of the code and the
// state of a function the loop calls while the loop's compile waits: the
// link its code will call through stays the function's.
func TestJITLoopCompileKeepsItsLinks(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, _, setEpoch, j := osrWaiting(t, "l = leaf(l + i)")
	s := r.jit
	key := r.jitRegKeyOf(jitGlobalClosure(r, "leaf"))
	l := s.regLinks[key]
	if l == nil || !j.holdsLink(l) {
		t.Fatalf("the loop's compile asked for no link of leaf's: %v, its %d", l != nil, len(j.links))
	}
	osrAllRoom(s, setEpoch)
	s.regPruneLinks()
	if s.regCache[key] != nil {
		t.Fatal("the cache still holds leaf's code")
	}
	if s.regLinks[key] != l {
		t.Error("leaf's link was let go of while the compile of a loop that calls it waits")
	}
}

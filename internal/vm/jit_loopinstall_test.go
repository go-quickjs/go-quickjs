//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
)

// loopInstallForms are functions whose first call runs an inner loop under
// outer ones: code for the inner loop, made first, leaves at each turn of
// the loop around it, in which it has no entry.
var loopInstallForms = map[string]string{
	"two loops": `function g(n) {
	let s = 0
	for (let j = 0; j < n; j++) {
		let lo = 0, k = j & 1023
		for (let hi = 1024; lo < hi; ) { const m = (lo + hi) >> 1; if (m < k) lo = m + 1; else hi = m }
		s += lo
	}
	return s
}`,
	"three loops": `function g(n) {
	let s = 0
	for (let h = 0; h < n / 3; h++) {
		s ^= h
		for (let j = 0; j < 3; j++) {
			let lo = 0, k = j & 1023
			for (let hi = 1024; lo < hi; ) { const m = (lo + hi) >> 1; if (m < k) lo = m + 1; else hi = m }
			s += lo
		}
	}
	return s
}`,
	// The loop's code leaves at each turn too, at the built-in's call, until
	// the function's own code, compiled again for what that taught, is
	// installed.
	"a built-in's loop": `const r = []
for (let i = 0; i < 100; i++) r[i] = i
function g(n) {
	let sum = 0
	const add = x => { sum += x }
	for (let j = 0; j < n / 4; j++) { sum = 0; r.forEach(add) }
	return sum
}`,
	// The rest of each turn left to the interpreter calls a function with a
	// loop of its own, the interpreter's for good (loopInstallRuntimes): the
	// frame's check waits below that loop's (jitRegLoop).
	"a callee's loop between": `function interpreted(x) { let s = x; for (let i = 0; i < 3; i++) s += i; return s }
function g(n) {
	let s = 0
	for (let j = 0; j < n; j++) {
		let lo = 0, k = j & 1023
		for (let hi = 1024; lo < hi; ) { const m = (lo + hi) >> 1; if (m < k) lo = m + 1; else hi = m }
		s += lo + interpreted(j)
	}
	return s
}`,
}

// loopInstallRuntimes is regNativeRuntimesWith of a form, whose function
// named interpreted the JIT refuses.
func loopInstallRuntimes(t *testing.T, src string, setup func(*Runtime)) [2]*Runtime {
	t.Helper()
	rts := regNativeRuntimesWith(t, src, setup)
	if fd := rts[0].objGetOwn(rts[0].global, rts[0].atoms.intern("interpreted")).value(); fd.IsObject() {
		jitClosureOfForTest(t, rts[0], "interpreted").closureCode.jitRegRefused = true
	}
	return rts
}

// TestJITOuterLoopEnteredOnceCompiled: a frame whose code leaves it at each
// turn of an outer loop goes on in the code compiled for it -- the outer
// loop's, or its function's again -- once that is done, in the background
// too: of the turns of three calls the interpreter is left the few until the
// install. The checks that take the frame back into the code that left it
// (jitRegLoop's forced ones) had installed nothing, and no other check came:
// each turn left the code and entered it again, to the call's end.
func TestJITOuterLoopEnteredOnceCompiled(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for form, src := range loopInstallForms {
		for mode, setup := range map[string]func(*Runtime){
			"on the spot": func(r *Runtime) { r.SetJITBackground(false) },
			"in the background": func(r *Runtime) {
				r.SetJITBackground(true)
				r.jitTest.bgDone = true
			},
			"at the third check": func(r *Runtime) { r.jitStress.background, r.jitStress.checks = true, 3 },
		} {
			t.Run(form+"/"+mode, func(t *testing.T) {
				t.Parallel()
				rts := loopInstallRuntimes(t, src, setup)
				for range 3 {
					sameInBoth(t, rts, "g(60000)")
				}
				s := rts[0].jit
				if s.osrLearned == 0 {
					t.Fatal("no code for a loop: the form does not come to one")
				}
				if n := s.interpreted; n > 100 {
					t.Errorf("%d turns left to the interpreter: code compiled for the frame was not entered once done", n)
				}
				if left := jitHoldsLeft(rts[0]); len(left) != 0 {
					t.Errorf("held for nothing after the call: %v", left)
				}
			})
		}
	}
}

// TestJITOuterLoopRefusedOnce: an outer loop whose code the compiler
// refuses in the background is asked for once for each code of its
// function, not at each turn that leaves the inner loop's.
func TestJITOuterLoopRefusedOnce(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for form, src := range loopInstallForms {
		for mode, setup := range map[string]func(*Runtime){
			"in the background":  func(r *Runtime) { r.SetJITBackground(true); r.jitTest.bgDone = true },
			"at the third check": func(r *Runtime) { r.jitStress.background, r.jitStress.checks = true, 3 },
		} {
			t.Run(form+"/"+mode, func(t *testing.T) {
				t.Parallel()
				refused := 0
				rts := loopInstallRuntimes(t, src, func(r *Runtime) {
					setup(r)
					// The refusal is a crash made on purpose, which ends in
					// one outside a test.
					r.jitTest.crashPanics = false
					r.jitTest.bgReplayed = func(j *jitRegJob) {
						if j.osrAt != 0 {
							refused++
							panic("a refusal of a loop's code, a test's")
						}
					}
				})
				for range 3 {
					sameInBoth(t, rts, "g(20000)")
				}
				s := rts[0].jit
				if refused == 0 {
					countFatalf(t, "no loop's code was refused")
				}
				// Three loops at most, by the function's code for its first
				// frame's loop and its own after.
				if s.bgSubmitted > 10 {
					t.Errorf("%d compiles, %d of them of a loop's code refused before", s.bgSubmitted, refused)
				}
				jitCrashesTaken(rts[0])
			})
		}
	}
}

// TestJITLoopRefusalKeptAndLifted: the refusal of an outer loop's code is
// kept, on the spot and in the background alike, for as long as its
// function's code is the code it was asked beside, and no longer: a hundred
// turns that leave the inner loop's code after it ask for nothing, and once
// the function is deoptimized and compiled anew the loop's code is asked for
// again, made and entered, in the same call.
func TestJITLoopRefusalKeptAndLifted(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, bg := range []bool{false, true} {
		name := "on the spot"
		if bg {
			name = "in the background"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// asked counts the compiles asked of a loop's code, refused those
			// refused, left the exits since the first refusal; refusing has
			// them refused, lifted says the function was deoptimized since.
			asked, refused, left, atLift := 0, 0, 0, 0
			refusing, lifted := true, false
			rts := loopInstallRuntimes(t, loopInstallForms["two loops"], func(r *Runtime) {
				r.SetJITBackground(bg)
				r.jitTest.bgDone = bg
				r.jitTest.crashPanics = false
				r.jitTest.compileNote = func(r *Runtime, _ *closure, osrAt int) {
					// On the spot refused here (noteOnly), and by a crash of
					// the worker's in the background, which waits for it.
					r.jitTest.noteOnly = !bg && osrAt != 0 && refusing
					if osrAt != 0 {
						asked++
						if refusing {
							refused++
						}
					}
				}
				r.jitTest.bgReplayed = func(j *jitRegJob) {
					if j.osrAt != 0 && refusing {
						panic("a refusal of a loop's code, a test's")
					}
				}
				r.jitTest.leftNote = func(r *Runtime, e *jitRegEntry, _, _ int) {
					if refused == 0 || lifted {
						return
					}
					if left++; left < 100 {
						return
					}
					if asked != 1 {
						t.Errorf("a loop's code asked for %d times in %d turns, refused at the first", asked, left)
					}
					cl := jitGlobalClosure(r, "g")
					refusing, lifted, atLift = false, true, int(r.jit.interpreted)
					r.jitRegInvalidate(cl, cl.closureCode.jitReg, "test", jitTierSite{cl, -1, -1})
				}
			})
			sameInBoth(t, rts, "g(60000)")
			if !lifted {
				t.Fatalf("%d refused, %d turns left the code after: the form does not come to it", refused, left)
			}
			if asked < 2 {
				t.Error("the loop's code was not asked for again once its function was compiled anew")
			}
			if n := int(rts[0].jit.interpreted) - atLift; n > 30 {
				t.Errorf("%d turns left to the interpreter after the refusal was lifted", n)
			}
			jitCrashesTaken(rts[0])
		})
	}
}

// TestJITLoopInstallWithoutRoom: a loop's code there is no room for at its
// install is no refusal: nothing is kept of it, and once the cache has let
// code go it is asked for again, made and entered, in the same call.
func TestJITLoopInstallWithoutRoom(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := loopInstallMeanwhile(t, func(_ *testing.T, r *Runtime, _ *closure, _ *jitRegJob) {
		r.jitMemoryLimit = 1
	}, func(_ *testing.T, r *Runtime, cl *closure, j *jitRegJob) {
		r.jitMemoryLimit = 0
		l := j.e.life
		if j.e.code != nil || !l.deferred || len(l.osr) > 1 {
			t.Errorf("not short of room: code %v, deferred %v, %d kept of its loops", j.e.code != nil, l.deferred, len(l.osr))
		}
		for _, o := range l.osr {
			if o.code == nil {
				t.Error("kept as a refusal")
			}
		}
		// As the cache does where it lets code go.
		r.jit.generation++
	})
	if n := r.jit.interpreted; n > 30 {
		t.Errorf("%d turns left to the interpreter", n)
	}
}

// loopInstallMeanwhile runs the first call of two loops, the compile of its
// outer loop kept from the workers until the next exit from the inner
// loop's code, which makes it, and calls do, before the check that installs
// it. in, where set, is called inside that compile's install, by the drain.
// It holds the call's result to the interpreter's, and that nothing is held
// for nothing after.
func loopInstallMeanwhile(t *testing.T, do, in func(t *testing.T, r *Runtime, cl *closure, j *jitRegJob)) *Runtime {
	t.Helper()
	did, installed := false, false
	var job *jitRegJob
	rts := loopInstallRuntimes(t, loopInstallForms["two loops"], func(r *Runtime) {
		r.SetJITBackground(true)
		r.jitTest.bgDone = true
	})
	r := rts[0]
	r.jitTest.compileNote = func(r *Runtime, _ *closure, osrAt int) {
		if osrAt != 0 && !did {
			r.jitTest.bgUnstarted, r.jitTest.bgDone = true, false
		}
	}
	r.jitTest.leftNote = func(r *Runtime, e *jitRegEntry, _, _ int) {
		if did || e.life == nil || e.life.osrJob == nil {
			return
		}
		did, job = true, e.life.osrJob
		r.jitTest.bgUnstarted, r.jitTest.bgDone = false, true
		job.run()
		if do != nil {
			do(t, r, job.cl, job)
		}
	}
	r.jitTest.workspaceBack = func(j *jitRegJob) {
		if job != nil && j == job && !installed {
			installed = true
			if in != nil {
				in(t, r, j.cl, j)
			}
		}
	}
	sameInBoth(t, rts, "g(20000)")
	if !did || !installed {
		t.Fatalf("the outer loop's compile made at an exit %v, installed or dropped %v", did, installed)
	}
	if job.e.life.osrJob == job {
		t.Error("the outer loop's compile still waits after the call")
	}
	for range 3 {
		sameInBoth(t, rts, "g(20000)")
	}
	if left := jitHoldsLeft(r); len(left) != 0 {
		t.Errorf("held for nothing after the calls: %v", left)
	}
	return r
}

// TestJITLoopInstallReplacesTheCode: the install at the check that takes a
// frame back into the code that left it may install code in that code's
// place, find it invalid, or have it invalidated: the check goes on in none
// that is gone, and what it goes on in gives the interpreter's result.
func TestJITLoopInstallReplacesTheCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	own := func(t *testing.T, r *Runtime, cl *closure, j *jitRegJob) {
		r.jitRegCompile(cl, cl.reg, j.key, false, 0, nil)
		if r.jit.regPendingJobs[j.key] == nil {
			t.Error("the function's own compile was not handed over")
		}
	}
	invalidate := func(_ *testing.T, r *Runtime, cl *closure, _ *jitRegJob) {
		r.jitRegInvalidate(cl, cl.closureCode.jitReg, "test", jitTierSite{cl, -1, -1})
	}
	t.Run("its function's code done with it", func(t *testing.T) {
		t.Parallel()
		r := loopInstallMeanwhile(t, own, nil)
		if n := r.jit.interpreted; n > 30 {
			t.Errorf("%d turns left to the interpreter", n)
		}
	})
	t.Run("invalidated before", func(t *testing.T) {
		t.Parallel()
		r := loopInstallMeanwhile(t, invalidate, nil)
		if r.jit.bgDiscarded == 0 {
			t.Error("the loop's code, compiled before its function was deoptimized, was kept")
		}
	})
	t.Run("invalidated in the install", func(t *testing.T) {
		t.Parallel()
		loopInstallMeanwhile(t, nil, invalidate)
	})
	t.Run("invalidated, its function's code done with it", func(t *testing.T) {
		t.Parallel()
		loopInstallMeanwhile(t, own, invalidate)
	})
}

// TestJITLoopInstallLetsGo is TestJITLoopInstallReplacesTheCode where the
// collectors, Go's and the runtime's, run inside the install and the cache
// lets go of all the code it may, that of the frame's loop among it.
func TestJITLoopInstallLetsGo(t *testing.T) {
	// Serial: forces collections, and has the cache let its code go.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setEpoch := jitFlushForTest(t)
	jitNoFlushForTest(t)
	for name, flush := range map[string]bool{"collected": false, "collected and let go of": true} {
		t.Run(name, func(t *testing.T) {
			// Serial: as the test.
			closed := false
			loopInstallMeanwhile(t, nil, func(_ *testing.T, r *Runtime, cl *closure, _ *jitRegJob) {
				e := cl.closureCode.jitReg
				if flush {
					osrAllRoom(r.jit, setEpoch)
					closed = e.code == nil
				}
				runtime.GC()
				r.heap.CollectAll()
			})
			if flush && !closed {
				t.Error("the code the frame was to go on in was not let go of: nothing was tried")
			}
		})
	}
}

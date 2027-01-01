//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// fwdWaitSrc is Box2D's forwarding constructor, V, whose classes' each
// hand their arguments to an initializer (V.init.apply(this, arguments)):
// made by mk's loop, or by one, a longer function whose budget is spent
// after the forwarder's, which drive's loop calls.
const fwdWaitSrc = `
function V(x, y) { V.init.apply(this, arguments) }
V.init = function (x, y) { this.x = x; this.y = y };
function mk(n) { var s = 0; for (var i = 0; i < n; i++) { var v = new V(i, 1); s += v.x + v.y } return s }
function one(i) {
	var v = new V(i, 1);
	var a = i + 1, b = a * 2, c = b - 3, d = c + a, e = d * b, f = e - c, g = f + d, h = g * 2;
	var j = h - a, k = j + b, l = k * c, m = l - d, o = m + e, p = o - f, q = p + g, r = q - h;
	return v.x + v.y + (r & 1);
}
function drive(i, k) { var s = 0; for (var j = 0; j < k; j++) s += one(i + j); return s }
`

// fwdCompiledAlone reports whether the forwarder V has code compiled on
// its own budget, not for a native caller.
func fwdCompiledAlone(r *Runtime) bool {
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern("V"))
	e := r.objFn(fn.Object()).closure.closureCode.jitReg
	return e != nil && e.code != nil && !e.callee
}

func fwdClosure(r *Runtime, name string) *closure {
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
	return r.objFn(fn.Object()).closure
}

// TestJITForwarderWaitsForItsCaller checks that a forwarder whose forward
// is settled, constructed by a loop warming toward its compile, is not
// compiled on its own budget first: the loop's code takes it as its
// callee. Compiled alone, Go entered its code from the interpreter at each
// construction, a few instructions a call, judged slow, until the loop's
// compile inlined it: Box2D's constructors, six compiles more a run.
func TestJITForwarderWaitsForItsCaller(t *testing.T) {
	t.Parallel()
	test := func(t *testing.T) {
		rts := regNativeRuntimes(t, fwdWaitSrc)
		tailGiveRun(t, rts, "mk", Float(5000))
		if fwdCompiledAlone(rts[0]) {
			t.Errorf("the forwarder compiled on its own budget before its caller's compile took it")
		}
		if e := fwdClosure(rts[0], "mk").closureCode.jitReg; e == nil || e.code == nil {
			t.Errorf("mk not compiled")
		}
	}
	t.Run("native", func(t *testing.T) { regBothMarking(t, test) })
	t.Run("nonative", func(t *testing.T) {
		nativeForTest(t, false)
		regBothMarking(t, test)
	})
}

// TestBaselineForwarderWaitsForItsCaller checks that the forwarder waits
// for its caller with both tiers, as with the optimizing tier alone
// (TestJITForwarderWaitsForItsCaller): the baseline tier's checks at a
// call that makes no frame -- a construction of the forwarder, which
// answers it without one (leafForward) -- are made in the caller's frame,
// the top one, where the wait had looked one below it, at the caller's
// caller, and the forwarder was compiled on its own budget.
func TestBaselineForwarderWaitsForItsCaller(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 || !jitSSABackend {
		t.Skip("no baseline code in this build")
	}
	setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier = true })
	nativeForTest(t, true)
	regBothMarking(t, func(t *testing.T) {
		rts := regNativeRuntimes(t, fwdWaitSrc)
		tailGiveRun(t, rts, "mk", Float(5000))
		if fwdCompiledAlone(rts[0]) {
			t.Errorf("the forwarder compiled on its own budget before its caller's compile took it")
		}
		if e := fwdClosure(rts[0], "mk").closureCode.jitReg; e == nil || e.code == nil {
			t.Errorf("mk not compiled")
		}
	})
}

// TestJITForwarderWaitEnds checks the wait's ends: a forwarder called by
// Go, or by a caller whose warm-up is over -- refused, put off for want of
// room, compiled in the background, deoptimized since the wait began --
// waits no more and is compiled on its own budget, unless the caller's own
// compile comes first; while the caller warms, it is not.
//
// The calls' runs counted as the native handlers' feedback dispatcher
// counts them (regTickRet), which the counts of calls here are written
// for: the Go table's samples spend the budgets at other calls.
func TestJITForwarderWaitEnds(t *testing.T) {
	t.Parallel()
	nativeForTest(t, true)
	cases := []struct {
		name string
		// set ends the caller's warm-up, before the calls (at 0) or after
		// the forwarder has waited (at 1).
		set   func(r *Runtime, cl *closure)
		at    int
		alone bool
	}{
		{"live", nil, 0, false},
		{"refused", func(r *Runtime, cl *closure) { cl.closureCode.jitRegRefused = true }, 0, true},
		{"put off", func(r *Runtime, cl *closure) {
			life := r.jitRegLifeOf(cl)
			life.deferred, life.generation = true, r.jitState().generation
		}, 1, true},
		{"background", func(r *Runtime, cl *closure) {
			// A job a worker has taken, its compile under way: none to
			// take back (jitRegTakeBack), every real job's entry made.
			j := &jitRegJob{e: &jitRegEntry{}}
			j.state.Store(jitJobTaken)
			r.jitState().regPendingJobs[r.jitRegKeyOf(cl)] = j
		}, 1, true},
		{"deoptimized", func(r *Runtime, cl *closure) {
			// As a deoptimization leaves it: invalid, warming a fresh
			// budget (jitRegInvalidate).
			life := r.jitRegLifeOf(cl)
			life.deopts++
			life.invalid, life.tierBudget = true, jitRegBudget(r.jitCallThreshold, cl.reg)
		}, 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Nothing inlined: one, called by drive's code through Go
			// while it has none, is V's caller until it is compiled.
			regNoInline(t)
			rts := regNativeRuntimes(t, fwdWaitSrc)
			r := rts[0]
			if r.jitState().regPendingJobs == nil {
				r.jitState().regPendingJobs = map[jitKey]*jitRegJob{}
			}
			one := fwdClosure(r, "one")
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern("drive"))
			waited := false
			for i := 0; i < 40000; i += 10 {
				if tc.set != nil && (tc.at == 0 && i == 0 || tc.at == 1 && !waited && len(r.jitRegLifeOf(fwdClosure(r, "V")).fwdWaited) != 0) {
					waited = tc.at == 1
					tc.set(r, one)
					if tc.at == 0 {
						waited = true
					}
				}
				if fwdCompiledAlone(r) || one.closureCode.jitReg != nil {
					break
				}
				v, err := r.Call(fn, Undefined, []Value{Float(float64(i)), Float(10)})
				if err != nil {
					t.Fatal(err)
				}
				_ = v
			}
			delete(r.jitState().regPendingJobs, r.jitRegKeyOf(one))
			if tc.at == 1 && !waited {
				t.Errorf("the forwarder never waited for its caller")
			}
			if tc.set == nil && one.closureCode.jitReg == nil {
				t.Errorf("the caller never compiled")
			}
			if tc.at == 1 {
				// The wait for the caller over, for good.
				over := false
				for _, w := range r.jitRegLifeOf(fwdClosure(r, "V")).fwdWaited {
					over = over || w.fn == one.fn && w.over
				}
				if !over {
					t.Errorf("the wait for the caller not over")
				}
			}
			if got := fwdCompiledAlone(r); got != tc.alone && (got || one.closureCode.jitReg == nil) {
				t.Errorf("compiled alone %v, want %v (waited %v, caller %v)", got, tc.alone, waited, fmt.Sprint(one.closureCode.jitReg != nil))
			}
		})
	}
	t.Run("go", func(t *testing.T) {
		// Constructed by Go: no caller to wait for.
		rts := regNativeRuntimes(t, fwdWaitSrc)
		r := rts[0]
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern("V"))
		for i := range 4000 {
			if fwdCompiledAlone(r) {
				break
			}
			if _, err := r.Construct(fn, []Value{Float(float64(i)), Float(1)}); err != nil {
				t.Fatal(err)
			}
		}
		if !fwdCompiledAlone(r) {
			t.Errorf("a forwarder Go constructs not compiled on its own budget")
		}
	})
}

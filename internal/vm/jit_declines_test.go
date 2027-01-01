//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"testing"
)

// retryAfterForTest has Go enter l's code, judged slow, again after
// jitNativeRetry<<backoff calls declined from now on, as a retry leaves it
// (jitRegRetrySlow).
func (l *jitEntry) retryAfterForTest(backoff uint8) {
	l.slowBackoff, l.slowFrom = backoff, l.slowCalls+jitNativeRetry<<backoff-jitNativeRetry
}

// TestJITDeclinedCallsCounted has a function whose code is judged slow at
// its entries (entrySlow) run in the interpreter, by each way Go comes to
// run it: a call, one whose compile again is not due yet, a built-in's
// callback, one given a this at each call, a comparator, a replacer, a
// generator's resumptions and an await gone on past in place, which it is
// where the frame's own job runs it and no other waits. The handlers count
// the calls they make in place, and a loop's check counts itself. The
// runners, which have a with statement, are never compiled: native code
// would make the calls itself. Each run counts toward the code's retry
// (jitRegDeclines), and the one that comes to it has Go enter the
// code again.
func TestJITDeclinedCallsCounted(t *testing.T) {
	t.Parallel()
	const src = `
var made = 0, arr = [];
function f(x) { made++; for (var i = 0, s = 0; i < 2; i++) s += x; return s }
function calls(n) { with ({}) {} for (var i = 0; i < n; i++) f(i) }
function fill(n) { arr.length = 0; for (var i = 0; i < n; i++) arr.push(i); return arr }
function map(n) { with ({}) {} fill(n).map(f) }
function each(n) { with ({}) {} fill(n).forEach(f) }
function reduce(n) { with ({}) {} fill(n + 1).reduce(f) }
function sort(n) { with ({}) {} fill(n + 1).sort(f) }
function from(n) { with ({}) {} Array.from(fill(n), f) }
function replace(n) { with ({}) {} "x".repeat(n).replace(/x/g, f) }
function revive(n) { with ({}) {} JSON.parse(JSON.stringify(fill(n)), f) }
function* g(n) { for (var i = 0; i < n; i++) { made++; yield i } }
function resume(n) { with ({}) {} for (var i = 0; i < n; i += 4) { var it = g(4); while (!it.next().done); } }
async function a(x) { for (var i = 0, s = 0; i < 2; i++) s += x; await x; made++; await x; made++; await x; made++; await x; made++; await x; made++; await x; made++; await x; made++; await x; made++; return x }
function awaits(n) { with ({}) {} for (var i = 8, p = a(0); i < n; i += 8) p = p.then(a) }
`
	for _, c := range []struct {
		run, fn string
		// batch is how many runs a look at the code stands for.
		batch uint64
		// learning says the code is due to be compiled again for what it
		// learned, its budget until then not spent.
		learning bool
	}{
		{run: "calls", fn: "f", batch: 1}, {run: "calls", fn: "f", batch: 1, learning: true},
		{run: "map", fn: "f", batch: 1}, {run: "map", fn: "f", batch: 1, learning: true},
		{run: "each", fn: "f", batch: 1}, {run: "reduce", fn: "f", batch: 1}, {run: "sort", fn: "f", batch: 1},
		{run: "from", fn: "f", batch: 1}, {run: "replace", fn: "f", batch: 1}, {run: "revive", fn: "f", batch: 1},
		{run: "resume", fn: "g", batch: jitSSAProbe + 1}, {run: "awaits", fn: "a", batch: jitSSAProbe + 1},
	} {
		name := c.run
		if c.learning {
			name += "Learning"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			regFourParallel(t, func(t *testing.T) {
				regNoInline(t)
				r := regNativeRuntimes(t, src)[0]
				r.SetJITWarmUp(1, 1)
				run := func(n int) (made uint64) {
					t.Helper()
					count := func() uint64 {
						v, err := r.GetProp(Obj(r.Global()), r.Intern("made"))
						if err != nil {
							t.Fatal(err)
						}
						return uint64(v.Number())
					}
					before := count()
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern(c.run))
					if _, err := r.Call(fn, Undefined, []Value{Float(float64(n))}); err != nil {
						t.Fatal(err)
					}
					if err := r.DrainJobs(); err != nil {
						t.Fatal(err)
					}
					return count() - before
				}
				for range 20 {
					run(30)
				}
				fv, _ := r.GetProp(Obj(r.Global()), r.Intern(c.fn))
				cl := r.objFn(fv.Object()).closure
				e := cl.closureCode.jitReg
				if e == nil {
					// Its runs too few to be compiled for.
					if e = r.jitRegFor(cl, cl.reg); e != nil {
						cl.closureCode.setJITReg(e)
					}
				}
				if e == nil || e.code == nil || e.life == nil {
					countSkipf(t, "%s not compiled", c.fn)
				}
				life := e.life
				life.entrySlow, life.loopSlow, life.reopt = true, false, false
				r.jitBridgeWordsForTest()
				life.retryAfterForTest(0)
				if c.learning {
					r.SetJITWarmUp(0xffff, 0xffff)
					life.reopt, life.learning, life.reoptNow = true, false, false
				}
				before := life.slowCalls
				made := run(300)
				got := life.slowCalls - before
				if !life.entrySlow || got+c.batch <= made || got > 2*made+c.batch {
					countErrorf(t, "%d of %d runs counted toward the retry, slow %v", got, made, life.entrySlow)
				}
				if c.batch == 1 && got != made {
					countErrorf(t, "%d of %d calls counted toward the retry, want each", got, made)
				}
				if life.reopt != c.learning {
					countFatalf(t, "due to be compiled again %v, want %v", life.reopt, c.learning)
				}
				entries := life.ssaStats.entries + life.starts
				life.slowCalls = life.slowFrom + jitNativeRetry - 1
				cl.closureCode.jitResumeSkip = 0
				run(3)
				if life.entrySlow || life.slowBackoff != 1 {
					countErrorf(t, "not retried: slow %v, backoff %d", life.entrySlow, life.slowBackoff)
				}
				if run(30); life.ssaStats.entries+life.starts == entries {
					countErrorf(t, "retried, its code not entered")
				}
			})
		})
	}
	// A loop's check, in a frame the interpreter runs for the verdict: one
	// count a check, and the frame enters the code at the one that comes to
	// the retry.
	t.Run("loop", func(t *testing.T) {
		t.Parallel()
		regFourParallel(t, func(t *testing.T) {
			r := regNativeRuntimes(t, `function loop(n) { for (var i = 0, s = 0; i < n; i++) s = (s + i * 3) | 0; return s }`)[0]
			run := func(n int) {
				t.Helper()
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern("loop"))
				if _, err := r.Call(fn, Undefined, []Value{Float(float64(n))}); err != nil {
					t.Fatal(err)
				}
			}
			r.SetJITWarmUp(1, 1)
			for range 20 {
				run(3000)
			}
			fv, _ := r.GetProp(Obj(r.Global()), r.Intern("loop"))
			e := r.objFn(fv.Object()).closure.closureCode.jitReg
			if e == nil || e.code == nil || e.life == nil {
				countSkipf(t, "loop not compiled")
			}
			life := e.life
			slow := func(left uint64) {
				life.entrySlow, life.loopSlow, life.reopt = true, true, false
				life.retryAfterForTest(0)
				life.slowCalls = life.slowFrom + jitNativeRetry - left
				r.jitBridgeWordsForTest()
			}
			slow(jitNativeRetry)
			const turns = 100 * backEdgeCheckInterval
			before, entries := life.slowCalls, life.ssaStats.entries
			run(turns)
			// A budget is within half the interval of it (backEdgeBudget),
			// and as short as its stress makes it.
			if got := life.slowCalls - before; got < 1+turns/(2*backEdgeCheckInterval) || r.jit.stressBudget == 0 && got > 1+2*turns/backEdgeCheckInterval {
				countErrorf(t, "a call and its loop's checks over %d turns counted %d toward the retry", turns, got)
			}
			if r.jit.stressBudget == 0 && (!life.loopSlow || life.ssaStats.entries != entries) {
				countErrorf(t, "judged slow at its loop, entered there %d times", life.ssaStats.entries-entries)
			}
			// The call counts one, the loop's first check the other.
			slow(2)
			entries = life.ssaStats.entries
			run(turns)
			if life.loopSlow || life.slowBackoff != 1 || life.ssaStats.entries == entries {
				countErrorf(t, "not retried at the loop's check: slow %v, backoff %d, %d entries", life.loopSlow, life.slowBackoff, life.ssaStats.entries-entries)
			}
		})
	})
}

// TestJITDeclinedBatches holds the count of the calls a built-in's callback
// makes for its code's verdict, which it looks at once in jitSSAProbe calls
// (jitCallbackDeclined): each call counts, once, where the callback throws
// inside a batch, where it sorts with itself, calls itself or is called
// beside it while one is open, and where one is open for a state the
// function has no longer; the count never goes back; and the retry comes at
// the call it is due at, or, where other batches are open, before each of
// them has ended.
func TestJITDeclinedBatches(t *testing.T) {
	t.Parallel()
	const src = `
var made = 0, arr = [], stop = -1, nest = 0, each = null;
function f(a, b) {
	made++;
	if (made === stop) throw made;
	if (nest > 0) { nest--; var n = nest; nest = 0; if (n & 1) f(a, b); else [3, 1, 2].sort(f); nest = n }
	if (each !== null) each();
	for (var i = 0, s = 0; i < 2; i++) s += a - b;
	return s;
}
function fill(n) { arr.length = 0; for (var i = 0; i < n; i++) arr.push(i * 7 % n); return arr }
function sort(n) { with ({}) {} fill(n).sort(f) }
function throws(n, at) { with ({}) {} stop = made + at; try { fill(n).sort(f) } catch (e) { if (e !== stop) throw e } stop = -1 }
function nested(n, k) { with ({}) {} nest = k; fill(n).sort(f); nest = 0 }
function watched(n, g) { with ({}) {} each = g; fill(n).sort(f); each = null }
`
	regFourParallel(t, func(t *testing.T) {
		regNoInline(t)
		r := regNativeRuntimes(t, src)[0]
		r.SetJITWarmUp(1, 1)
		prop := func(name string) Value {
			v, err := r.GetProp(Obj(r.Global()), r.Intern(name))
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		run := func(name string, args ...Value) uint64 {
			t.Helper()
			before := prop("made").Number()
			if _, err := r.Call(prop(name), Undefined, args); err != nil {
				t.Fatal(name, err)
			}
			return uint64(prop("made").Number() - before)
		}
		num := func(n int) Value { return Float(float64(n)) }
		// Every way first, so that nothing below is new to f's code, and no
		// compile after.
		calls := uint64(0)
		var watching func()
		watch := r.NewFunction("watch", 0, func(*Runtime, Value, []Value) (Value, error) {
			if calls++; watching != nil {
				watching()
			}
			return Undefined, nil
		})
		keepValue(t, r, watch)
		for range 20 {
			run("sort", num(20))
			run("throws", num(20), num(9))
			run("nested", num(20), num(8))
			run("watched", num(20), watch)
		}
		r.SetJITWarmUp(0xffff, 0xffff)
		var life *jitEntry
		slow := func(left uint64) {
			t.Helper()
			e := jitRegCode(r.objFn(prop("f").Object()).closure)
			if e == nil || e.code == nil || e.invalid || e.life == nil {
				t.Fatal("f not compiled")
			}
			life = e.life
			life.entrySlow, life.loopSlow, life.reopt = true, false, false
			r.jitBridgeWordsForTest()
			life.retryAfterForTest(0)
			life.slowCalls = life.slowFrom + jitNativeRetry - left
		}
		counted := func(name string, args ...Value) {
			t.Helper()
			slow(jitNativeRetry)
			before := life.slowCalls
			made := run(name, args...)
			if got := life.slowCalls - before; got != made || made == 0 || !life.entrySlow {
				t.Errorf("%s%v: %d of %d calls counted, slow %v", name, args, got, made, life.entrySlow)
			}
		}
		counted("sort", num(40))
		for _, at := range []int{1, 2, 64, 65, 100} {
			counted("throws", num(60), num(at))
		}
		for _, k := range []int{1, 2, 3, 8} {
			counted("nested", num(40), num(k))
		}
		// Watched at each call: the count goes up, and what is not counted
		// yet is a batch at most.
		slow(jitNativeRetry)
		start, last := life.slowCalls, life.slowCalls
		calls, watching = 0, func() {
			if at := life.slowCalls; at < last || at-start > calls || calls-(at-start) >= jitSSAProbe {
				t.Errorf("at call %d the count went from %d to %d", calls, last-start, at-start)
			}
			last = life.slowCalls
		}
		run("watched", num(40), watch)
		if watching = nil; calls == 0 {
			t.Error("no call watched")
		}
		// The retry at its call, and with batches open within them.
		for _, left := range []uint64{1, 2, 63, 64, 65, 130} {
			slow(left)
			before := life.slowCalls
			run("sort", num(60))
			if at := life.slowFrom + jitNativeRetry - jitNativeRetry<<1; life.slowBackoff != 1 || at-before != left {
				t.Errorf("due after %d calls, retried after %d, backoff %d", left, at-before, life.slowBackoff)
			}
			slow(left)
			if run("nested", num(60), num(6)); life.slowBackoff != 1 {
				t.Errorf("due after %d calls, not retried in a nested sort", left)
			}
		}
		// Code for native callers alone has no retry of Go's: its count,
		// brought past the call one would come at by the handlers' own,
		// stays where it is, whatever is asked for it.
		slow(1)
		e := jitRegCode(r.objFn(prop("f").Object()).closure)
		e.callee = true
		life.slowCalls += 5
		before := life.slowCalls
		if run("sort", num(60)); life.slowCalls != before || !life.entrySlow {
			t.Errorf("for native callers alone, %d calls counted past the retry, slow %v", life.slowCalls-before, life.entrySlow)
		}
		e.callee = false
		// f's code and its state let go of inside a batch: the calls made of
		// it count in the state it was given for, none in the one made since.
		slow(jitNativeRetry)
		old, fresh := life, (*jitEntry)(nil)
		before = old.slowCalls
		calls, watching = 0, func() {
			if calls != 5 {
				return
			}
			cl := r.objFn(prop("f").Object()).closure
			key := r.jitRegKeyOf(cl)
			cl.closureCode.setJITReg(nil)
			r.jit.dropReg(key, e)
			r.jit.regDropLife(key, old)
			fresh = r.jit.regLearnedOf(key)
		}
		made := run("watched", num(10), watch)
		watching = nil
		if made <= 5 || made > jitSSAProbe || fresh == nil || fresh == old {
			t.Fatalf("%d calls, f's state let go of inside their batch: %v", made, fresh != nil && fresh != old)
		}
		if got := old.slowCalls - before; got != made || fresh.slowCalls != 0 {
			t.Errorf("of %d calls %d counted in the state let go of and %d in the new one", made, got, fresh.slowCalls)
		}
	})
}

// TestJITDeclinedCallInstallsLoopCode has a call of a function judged slow,
// which has no code as the call begins, install code compiled in the
// background for a frame's loop alone (jitRegEntry's frameOnly) at the
// budget's check the call makes: not the function's code, it answers no
// call, and the call is the interpreter's. The verdict was read of the code
// just installed and the call counted on the entry read before, nil: an
// internal error.
func TestJITDeclinedCallInstallsLoopCode(t *testing.T) {
	t.Parallel()
	r := jitBackgroundRuntime(t)
	jitDefaultsForTest(r)
	// Installed at no check till the test says at which.
	r.jitStress = jitStressConfig{background: true, checks: math.MaxUint16}
	if _, err := r.Run(compileForTest(t, `function sum(n) { var s = 0; for (var i = 0; i < n; i++) s += i; return s }`)); err != nil {
		t.Fatal(err)
	}
	sum := func(n float64) {
		t.Helper()
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern("sum"))
		v, err := r.Call(fn, Undefined, []Value{Float(n)})
		if err != nil || v.Number() != n*(n-1)/2 {
			t.Fatalf("sum(%v) = %v, %v", n, v.Number(), err)
		}
	}
	cl := jitGlobalClosureForTest(r, "sum")
	cc := cl.closureCode
	for n := 1000.0; r.jitRegFrameOnlyJob(cl) == nil; n *= 2 {
		if n > 1e7 || cc.jitReg != nil {
			t.Fatalf("no compile for a frame's loop alone (%s)", jitBackgroundStateForTest(r, cl))
		}
		sum(n)
	}
	j := r.jitRegFrameOnlyJob(cl)
	l := r.jitRegLifeOf(cl)
	l.entrySlow, l.reopt = true, false
	l.retryAfterForTest(0)
	slow := l.slowCalls
	// The call's second check, past the one jitRegEnter begins with, which
	// reads the function's code again after it.
	r.jitStress.checks = uint16(j.checks + 2)
	sum(10)
	if e := cc.jitReg; e == nil || e != j.e || !e.frameOnly || e.code == nil || j.checks != int(r.jitStress.checks) {
		t.Fatalf("the call installed the loop's code: %v, at check %d, want %d", e != nil && e == j.e, j.checks, r.jitStress.checks)
	}
	if !l.entrySlow || l.slowCalls != slow {
		t.Errorf("after the call: judged slow %v, %d calls counted, want true and 0", l.entrySlow, l.slowCalls-slow)
	}
	sum(20)
}

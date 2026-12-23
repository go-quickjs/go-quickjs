//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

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
				cl := fv.Object().fn().closure
				e := cl.closureCode.jitReg
				if e == nil {
					// Its runs too few to be compiled for.
					if e = r.jitRegFor(cl, cl.reg); e != nil {
						cl.closureCode.setJITReg(e)
					}
				}
				if e == nil || e.code == nil || e.life == nil {
					t.Fatalf("%s not compiled", c.fn)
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
					t.Errorf("%d of %d runs counted toward the retry, slow %v", got, made, life.entrySlow)
				}
				if c.batch == 1 && got != made {
					t.Errorf("%d of %d calls counted toward the retry, want each", got, made)
				}
				if life.reopt != c.learning {
					t.Fatalf("due to be compiled again %v, want %v", life.reopt, c.learning)
				}
				entries := life.ssaStats.entries + life.starts
				life.slowCalls = life.slowFrom + jitNativeRetry - 1
				cl.closureCode.jitResumeSkip = 0
				run(3)
				if life.entrySlow || life.slowBackoff != 1 {
					t.Errorf("not retried: slow %v, backoff %d", life.entrySlow, life.slowBackoff)
				}
				if run(30); life.ssaStats.entries+life.starts == entries {
					t.Errorf("retried, its code not entered")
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
			e := fv.Object().fn().closure.closureCode.jitReg
			if e == nil || e.code == nil || e.life == nil {
				t.Fatal("loop not compiled")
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
				t.Errorf("a call and its loop's checks over %d turns counted %d toward the retry", turns, got)
			}
			if r.jit.stressBudget == 0 && (!life.loopSlow || life.ssaStats.entries != entries) {
				t.Errorf("judged slow at its loop, entered there %d times", life.ssaStats.entries-entries)
			}
			// The call counts one, the loop's first check the other.
			slow(2)
			entries = life.ssaStats.entries
			run(turns)
			if life.loopSlow || life.slowBackoff != 1 || life.ssaStats.entries == entries {
				t.Errorf("not retried at the loop's check: slow %v, backoff %d, %d entries", life.loopSlow, life.slowBackoff, life.ssaStats.entries-entries)
			}
		})
	})
}

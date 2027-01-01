//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"
)

// A function's runs in baseline code count toward its tier-up as its runs
// in the interpreter do: baseline code has no return of its own, its ret
// and ret_undef run the feedback dispatcher's handlers (the baseline
// table's slots of them, baseline.Layout's Handler), which count the run
// -- the runs left of the budget (closureCode's jitRegTick), counts[0]
// and, at none left, the next call Go's (jitEnters). A run is counted as
// its work, its return's position plus one: f and g return at their ends,
// so each of their runs is their whole work (regWork), and the runs are the
// budget's work spent over it, which must divide it exactly. f and g, a return of
// a value and one of undefined, are run the same number of times in each:
// the same counts. jitIn's callees ran by the feedback table because the
// context's table had been the calling level's tier (jitInAttach), not
// for want of this count.
func TestBaselineReturnsCountRuns(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	const src = `
		function f(x) { var s = 0; for (var i = 0; i < 3; i++) s = (s + x * i) | 0; return s }
		function g(o, x) { o.v = (o.v + x) | 0 }
		var o = { v: 0 };
		function drive(n) { var t = 0; for (var i = 0; i < n; i++) { t = (t + f(i)) | 0; g(o, i) } return t + o.v }`
	type counted struct {
		runs, counts0 int64
		enters        bool
		bl            bool
	}
	regBothMarking(t, func(t *testing.T) {
		run := func(baseline bool, n int) map[string]counted {
			var cfg Config
			cfg.JIT = true
			r := newTestRuntime(t, cfg.withNative(true))
			defer r.Close()
			if r.jitStress.threshold {
				t.Skip("the runtime compiles eagerly (QJS_JIT_STRESS)")
			}
			r.jitState().blFirst = baseline
			// The optimizing tier's budget far past the runs: counted, never
			// spent.
			r.jitCallThreshold, r.jitICThreshold = 60000, 60000
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Run(compileForTest(t, "drive(20)")); err != nil {
				t.Fatal(err)
			}
			out := map[string]counted{}
			before := map[string]int64{}
			for _, name := range []string{"f", "g"} {
				cc := jitClosureOfForTest(t, r, name).closureCode
				before[name] = cc.jitRegTick
			}
			if _, err := r.Run(compileForTest(t, "drive("+itoaForTest(n)+")")); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"f", "g"} {
				cc := jitClosureOfForTest(t, r, name).closureCode
				var c0 int64
				if len(cc.jitRegCounts) != 0 {
					c0 = int64(cc.jitRegCounts[0])
				}
				spent, per := before[name]-cc.jitRegTick, regWork(cc.reg)
				if spent%per != 0 {
					t.Fatalf("%s: %d of its budget spent, no whole number of runs of %d", name, spent, per)
				}
				out[name] = counted{runs: spent / per, counts0: c0, enters: cc.jitEnters, bl: cc.jitBL != nil}
			}
			return out
		}
		const n = 300
		want, got := run(false, n), run(true, n)
		for _, name := range []string{"f", "g"} {
			w, g := want[name], got[name]
			if !g.bl {
				countFatalf(t, "%s: no baseline code", name)
			}
			if w.bl {
				countFatalf(t, "%s: baseline code in the interpreter's run", name)
			}
			// counts[0] where both have the counts made (jitRegCounts),
			// which a run in the interpreter makes later.
			if g.runs != w.runs || g.enters != w.enters || g.counts0 != 0 && w.counts0 != 0 && g.counts0 != w.counts0 {
				countErrorf(t, "%s in baseline code: %d runs counted, counts[0] %d, jitEnters %v; in the interpreter %d, %d, %v",
					name, g.runs, g.counts0, g.enters, w.runs, w.counts0, w.enters)
			}
			if w.runs < n-1 || w.runs > n {
				countErrorf(t, "%s: %d runs counted of %d", name, w.runs, n)
			}
			t.Logf("%s: %d runs counted, counts[0] %d, in baseline code and in the interpreter", name, g.runs, g.counts0)
		}
	})
}

// TestRunsCountedAcrossARelease: a pure body's call that misses its
// site's cache and is answered without a frame (pureCall) counts the run
// as the cached call's frame counts it, in the native handlers and in
// baseline code alike: the first call of a turn, whose cache the last
// turn's end let go of, and the first after a collector's cycle let the
// caches go mid-turn (releaseRegCallsAtCycle), at the next back edge
// whose budget runs out. Each run is counted as its work, g's whole
// (regWork), since g returns at its end: the runs are the budget's work
// spent over it. g's 3,000 runs, a cycle forced before its
// 101st, are 3,000 counted in both tiers. Uncounted, the misses were
// runs the budget never saw, one for each of the collector's cycles
// that fell in the turn and one for the turn's start: 2,998.
func TestRunsCountedAcrossARelease(t *testing.T) {
	// Serial: holds the collector (holdCollector) and forces collections
	// (nativeSettled).
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	holdCollector(t)
	nativeSettled()
	const src = `
		function g(o, x) { o.v = (o.v + x) | 0 }
		var o = { v: 0 };
		function drive(n) { for (var i = 0; i < n; i++) { if (i == 100) cycle(); g(o, i) } return o.v }`
	for _, baseline := range []bool{false, true} {
		var cfg Config
		cfg.JIT = true
		r := newTestRuntime(t, cfg.withNative(true))
		if r.jitStress.threshold {
			t.Skip("the runtime compiles eagerly (QJS_JIT_STRESS)")
		}
		r.jitState().blFirst = baseline
		// The optimizing tier's budget far past the runs: counted, never
		// spent.
		r.jitCallThreshold, r.jitICThreshold = 60000, 60000
		cycles := 0
		r.objSetOwnRaw(r.global, r.atoms.intern("cycle"), Obj(r.newNativeFunc("cycle", 0, func(*Runtime, Value, []Value) (Value, error) {
			if cycles > 0 {
				nativeSettled()
			}
			cycles++
			return Undefined, nil
		})), propDefault)
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(compileForTest(t, "drive(200)")); err != nil {
			t.Fatal(err)
		}
		cl := jitClosureOfForTest(t, r, "g")
		if cl.reg == nil || cl.reg.leaf != regLeafPure {
			t.Fatalf("baseline %v: g is no pure body", baseline)
		}
		before, epoch := cl.closureCode.jitRegTick, r.weakMapRegistry().calls.epoch
		if _, err := r.Run(compileForTest(t, "drive(3000)")); err != nil {
			t.Fatal(err)
		}
		if r.weakMapRegistry().calls.epoch == epoch {
			countFatalf(t, "baseline %v: no collector's cycle let the caches go mid-turn", baseline)
		}
		if baseline && cl.closureCode.jitBL == nil {
			countFatalf(t, "g: no baseline code")
		}
		spent, per := before-cl.closureCode.jitRegTick, regWork(cl.reg)
		if runs := spent / per; spent%per != 0 || runs != 3000 {
			countErrorf(t, "baseline %v: g's 3,000 runs, a cycle among them, counted %d of its work %d (%d spent)", baseline, runs, per, spent)
		}
		r.Close()
	}
}

//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// blDropForTest lets go of the baseline code of cl's function, as the
// flush and the cache's reclaim do (jitBLDrop).
func blDropForTest(t *testing.T, r *Runtime, cl *closure) {
	t.Helper()
	for k, u := range r.jit.blCodes {
		if k.Value() == cl.reg && u.b != nil {
			r.jit.jitBLDrop(k, u)
			return
		}
	}
	t.Fatalf("%s has no baseline code to let go of", cl.fn.Name)
}

// TestBaselineDroppedComesBack lets go of a function's baseline code, as
// the flush does code unused for a while, and runs the function again
// past the baseline tier's budget: the dropped code is given back to its
// arena, and its baseline code is made again, for a function the
// optimizing tier refused too, and with the baseline tier alone, by its
// calls and by its loop.
// Its budget left spent and its counts as they were -- of no end for a
// refused function -- it had stayed on the handlers for good.
func TestBaselineDroppedComesBack(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no baseline code in this build")
	}
	const src = `function f(o) { var a = [o.x, o]; return a[0] + a.length }
	function g(n) { var s = 0; for (var i = 0; i < n; i++) s = s + i; return s }
	var o = {x: 1}; "0"`
	for _, mode := range []string{"both", "refused", "alone"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			refused := mode == "refused"
			r := blTierRuntime(t, true)
			if mode == "alone" {
				setTestSwitch(t, func(c *testConfig) { c.jit.baselineOnly = true })
				r = newTestRuntime(t, Config{JIT: true}.withNative(true))
			}
			// The tiers' own budgets, not QJS_JIT_STRESS's, which
			// compiles at the first call before any baseline code.
			r.jitStress = jitStressConfig{}
			blRun(t, r, src)
			f, g := jitGlobalClosure(r, "f"), jitGlobalClosure(r, "g")
			for i := 0; i <= jitBLRuns; i++ {
				blRun(t, r, "String(f(o))")
			}
			if got := blRun(t, r, "String(g(5000))"); got != "12497500" {
				t.Fatalf("g(5000) = %s", got)
			}
			if f.closureCode.jitBL == nil || g.closureCode.jitBL == nil {
				t.Fatalf("no baseline code before the drop: f %v, g %v", f.closureCode.jitBL != nil, g.closureCode.jitBL != nil)
			}
			if refused {
				// As a refusal leaves a function: its counts of no end.
				for _, cl := range []*closure{f, g} {
					cc := cl.closureCode
					cc.jitRegRefused = true
					cc.jitRegTick, cc.jitRegTickSet = 1<<63-1, 1<<63-1
					cc.jitRegEdges, cc.jitRegEdgesSet = 1<<63-1, 1<<63-1
				}
			}
			fcode, gcode := f.closureCode.jitBL.code, g.closureCode.jitBL.code
			blDropForTest(t, r, f)
			blDropForTest(t, r, g)
			if f.closureCode.jitBL != nil || g.closureCode.jitBL != nil {
				t.Fatal("baseline code kept after the drop")
			}
			// The code given back to the arena, not only forgotten: a
			// drop that cleared the use before closing its code had left
			// the code mapped while the tier counted it freed.
			if fcode.Size() != 0 || gcode.Size() != 0 {
				t.Fatalf("dropped code still held: f %d bytes, g %d", fcode.Size(), gcode.Size())
			}
			for i := 0; i <= 2*jitBLRuns; i++ {
				if got := blRun(t, r, "String(f(o))"); got != "3" {
					t.Fatalf("f(o) = %s", got)
				}
			}
			if f.closureCode.jitBL == nil {
				t.Errorf("f was not given baseline code again in %d runs", 2*jitBLRuns+1)
			}
			if got := blRun(t, r, "String(g(5000))"); got != "12497500" {
				t.Fatalf("g(5000) = %s", got)
			}
			if g.closureCode.jitBL == nil {
				t.Errorf("g's loop did not give it baseline code again")
			}
		})
	}
}

// TestBaselineStressCountedPerRuntime runs baseline code under the stress
// mode in one runtime beside another: each counts its own code's owned
// instructions (jitState's blStressCount), so that which instruction the
// stress makes a miss follows a runtime's own runs. Counted once for the
// process, a test's turns had moved with the runs of the tests beside it
// (TestBaselineCappedLoopCheckSpends, 9 turns past its 8 under qemu).
func TestBaselineStressCountedPerRuntime(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no baseline code in this build")
	}
	setTestSwitch(t, func(c *testConfig) { c.jit.baselineOnly, c.jit.blStress = true, 3 })
	const src = `function g(n) { var s = 0; for (var i = 0; i < n; i++) s = s + i; return s }; "0"`
	run := func(r *Runtime) {
		r.jitStress = jitStressConfig{}
		blRun(t, r, src)
		for i := 0; i <= jitBLRuns; i++ {
			if got := blRun(t, r, "String(g(500))"); got != "124750" {
				t.Fatalf("g(500) = %s", got)
			}
		}
		if jitGlobalClosure(r, "g").closureCode.jitBL == nil {
			t.Fatal("g was not given baseline code")
		}
	}
	// count is r's count, which its code takes down from the stress's 3
	// and sets again at each miss: never 0 once code has run under it.
	count := func(r *Runtime) int64 {
		if r.jit == nil {
			return 0
		}
		return r.jit.blStressCount
	}
	a := newTestRuntime(t, Config{JIT: true}.withNative(true))
	b := newTestRuntime(t, Config{JIT: true}.withNative(true))
	run(a)
	if count(a) == 0 {
		t.Fatal("the stress mode counted nothing of the runtime's code")
	}
	if count(b) != 0 {
		t.Fatalf("a runtime that ran no baseline code counted %d", count(b))
	}
	before := count(a)
	run(b)
	if count(a) != before || count(b) == 0 {
		t.Fatalf("counts after the second runtime's runs: the first's %d (was %d), the second's %d", count(a), before, count(b))
	}
}

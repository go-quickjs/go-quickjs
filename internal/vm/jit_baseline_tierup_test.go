//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// A function whose callees have baseline code is compiled for its calls
// as one whose callees have the optimizing tier's: a call of baseline code
// is a native one (jitRegCallsNatively), as V8's optimized code calls a
// function with Sparkplug code without leaving it. Taken for a call of Go,
// a function of host operations whose calls were all of baseline code was
// refused at every budget's end, and so were its callees, each of them
// host operations calling the other: fs, warm's callee 20,000 times, had
// baseline code and never the optimizing tier's.
func TestBaselineCalleesCountNative(t *testing.T) {
	// Serial: holds the collector off (jitFreqBothForTest).
	if !blArch() || nativeBaselineTable == 0 || !jitSSABackend {
		t.Skip("no baseline code in this build")
	}
	// Both tiers: the baseline tier beside the optimizing one.
	setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier = true })
	both := jitFreqBothForTest(t, jitPolyWholeSetup())
	both.agree(t, `warm(4000)`)
	r := both.jit
	for _, name := range []string{"S.prototype.f", "P.prototype.f"} {
		cl := jitClosureOfForTest(t, r, name)
		if e := cl.closureCode.jitReg; e == nil || e.code == nil {
			t.Errorf("%s, called 2,000 times from code that is not compiled, has no code of the optimizing tier's (baseline code %v)", cl.fn.Name, cl.closureCode.jitBL != nil)
		}
	}
}

// The JIT's state is held to its budget from its making. With both tiers
// on, the baseline tier makes the state at a template's first run, before
// any compile of the optimizing tier's, which had set the budget: until
// that compile it was 0, every byte the state held past it.
func TestBaselineStateHasBudget(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 || !jitSSABackend {
		t.Skip("no baseline code in this build")
	}
	setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier = true })
	r := jitRuntimeForTest(t, Config{JIT: true, JITMemoryLimit: 1 << 20}.withNative(true))
	if _, err := r.Run(compileForTest(t, `function f(x) { return x + 1 } f(1)`)); err != nil {
		t.Fatal(err)
	}
	if r.jit == nil {
		t.Fatal("no JIT state made at the first run with both tiers")
	}
	if got, want := r.jit.budget, r.jitBudget(); got != want {
		t.Errorf("the state's budget %d before any optimizing compile, want %d", got, want)
	}
}

// A loop's back-edge check that the baseline tier's budget armed alone
// re-arms the back edges as the optimizing tier arms them now
// (jitRegArmEdges), not with what it had armed when the cap was made:
// that was a count of no end for code compiled then and invalidated
// since (a call with a string for k), so the frame's loop -- 300,000
// turns -- checked never again and never went on in code for its loop.
// V8's baseline JumpLoop reads the feedback vector's OSR state at every
// turn; here the check's arming is that state.
func TestBaselineCappedLoopCheckReArms(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 || !jitSSABackend {
		t.Skip("no baseline code in this build")
	}
	setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier = true })
	// Code for the loop compiled at the check that compiles the function's
	// (TestJITOSRIntoAPeeledLoop's), so that the loop's code is the
	// question, not when its urgency rises.
	jitOSRAtCompileForTest(t)
	setup := `
		function long(a, k, n) {
			var s = 0
			for (var i = 0; i < n; i++) s += a[i % a.length] * k
			return s
		}
		var nums = []
		for (var i = 0; i < 100; i++) nums.push(i)
	`
	r := jitAgreesForTestWith(t, jitStressConfig{}, setup, `long(nums, 2, 300000)`, `long(nums, 3, 2)`, `long(nums, 3, 100)`,
		`long(nums, 'k', 5)`, `long(nums, 2, 300000)`)
	e := regEntryNamedForTest(r, "long")
	if e == nil || !slices.ContainsFunc(e.loopCodes(), func(o *jitRegEntry) bool { return o.code != nil }) {
		t.Fatalf("long: no code compiled for its loop with both tiers: %v", e != nil)
	}
}

// A call's check that the baseline tier's budget armed alone spends the
// runs it counted of the optimizing tier's budget too, as that tier's own
// check spends them: a function Go calls is compiled at the call after
// its budget's runs with both tiers, as with the optimizing tier alone
// (TestJITRegCountedTierUp). Unspent, the runs were lost to it, and the
// call after the capped check, sent to Go by the count it had ended,
// began a check of one run: f, its budget 50 runs, was compiled at its
// 58th call.
func TestBaselineCappedCallCheckSpends(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 || !jitSSABackend {
		t.Skip("no baseline code in this build")
	}
	setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier = true })
	const src = `
function f(o) { return o[0] + o[1] }
var o = [1, 2];
`
	regBothMarkingNative(t, func(t *testing.T) {
		r := regNativeRuntimes(t, src)[0]
		r.jitStress = jitStressConfig{}
		const calls = 50
		r.SetJITWarmUp(calls, calls)
		fv, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
		ov, _ := r.GetProp(Obj(r.Global()), r.Intern("o"))
		cc := r.objFn(fv.Object()).closure.closureCode
		at := 0
		for k := 1; k <= calls+8 && at == 0; k++ {
			v, err := r.Call(fv, Undefined, []Value{ov})
			if got := regNativeShow(r, v, err); got != "3" {
				t.Fatalf("call %d: %q, want 3", k, got)
			}
			if cc.jitReg != nil {
				at = k
			}
		}
		if at != calls+1 {
			t.Fatalf("compiled at call %d (0 for none), want %d: the call after the %d runs of its budget", at, calls+1, calls)
		}
	})
}

// A loop's back-edge check that the baseline tier's budget armed alone
// spends the work it counted of the optimizing tier's budget too: one call
// of the loop's function asks for its code after as many turns with both
// tiers as with the optimizing tier alone. Unspent, the work was lost to
// it, its check as late as the baseline's budget is long.
func TestBaselineCappedLoopCheckSpends(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 || !jitSSABackend {
		t.Skip("no baseline code in this build")
	}
	// A long function with a short loop: the baseline tier's budget, its
	// length eight times, is not spent by the loop's first work, before
	// its function's budget begins (jitBudgetForFeedback), and caps the
	// back edges' arming.
	var b strings.Builder
	b.WriteString("function lp(n) { var s = 0, a0 = n")
	for i := 1; i <= 60; i++ {
		fmt.Fprintf(&b, ", a%d = a%d * 3 + %d", i, i-1, i)
	}
	b.WriteString("; for (var i = 0; i < n; i++) s += i; return s + (a60 & 1) }")
	src := b.String()
	// asked reports whether one call of lp(n), in a runtime of its own,
	// asks for lp's code.
	asked := func(t *testing.T, n int) bool {
		r := regNativeRuntimes(t, src)[0]
		r.jitStress = jitStressConfig{}
		r.SetJITWarmUp(400, 400)
		fv, _ := r.GetProp(Obj(r.Global()), r.Intern("lp"))
		cl := r.objFn(fv.Object()).closure
		if _, err := r.Call(fv, Undefined, []Value{Int32(int32(n))}); err != nil {
			t.Fatal(err)
		}
		life := r.jitRegLifeIfAny(cl)
		return cl.closureCode.jitReg != nil || life != nil && life.requested
	}
	// turns is the fewest turns of lp's loop whose one call asks for it.
	turns := func(t *testing.T) int {
		hi := 1
		for !asked(t, hi) {
			if hi *= 2; hi > 1<<22 {
				t.Fatal("lp never asked for")
			}
		}
		lo := hi / 2
		for lo+1 < hi {
			if m := (lo + hi) / 2; asked(t, m) {
				hi = m
			} else {
				lo = m
			}
		}
		return hi
	}
	var alone, both int
	t.Run("alone", func(t *testing.T) {
		// Serial: the test compares the cases' turns (alone, both)
		// after them.
		nativeForTest(t, true)
		alone = turns(t)
	})
	t.Run("both", func(t *testing.T) {
		// Serial: the test compares the cases' turns (alone, both)
		// after them.
		nativeForTest(t, true)
		setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier = true })
		both = turns(t)
	})
	// Within a few turns: each check lands at the back edge whose jump
	// ends its count, past it by up to a turn, and the baseline tier's
	// check is one more. Unspent, the cap's work put it 53 turns late.
	if both < alone-8 || both > alone+8 {
		t.Fatalf("asked for after %d turns with both tiers, %d with the optimizing tier alone", both, alone)
	}
}

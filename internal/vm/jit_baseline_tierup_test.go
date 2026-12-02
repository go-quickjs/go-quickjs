//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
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

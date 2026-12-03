//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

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

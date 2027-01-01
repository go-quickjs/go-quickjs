//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// blCallExits runs src's calls of f in a runtime whose tiers are both, or
// the optimizing tier alone, counting the call handlers' exits to Go, and
// reports them with whether f was given baseline code.
func blCallExits(t *testing.T, both bool, src string) (int64, bool) {
	t.Helper()
	nativeCounting(t)
	setTestSwitch(t, func(c *testConfig) { c.jit.noBaseline = !both; c.jit.blBatch = -1 })
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.jitStress = jitStressConfig{}
	r.SetJITWarmUp(1000, 1000)
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	c := nativeCountsOf(t)
	fv, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
	return c.exits[bytecode.RCallW] + c.exits[bytecode.RCallMW], r.objFn(fv.Object()).closure.closureCode.jitBL != nil
}

// TestBaselineDueLeavesNoCall warms a function through the baseline
// tier's budget by its calls and by its loop, short of the optimizing
// tier's: it is given baseline code, and its calls leave native code for
// Go no more often than with the optimizing tier alone. The handlers count
// the tier's budget in a word of its own (blLeft) and note a template whose
// budget they spent in the runtime's ring, which Go reads at its next poll
// (blDrain); the tier had armed the optimizing tier's count with its own
// budget, and each such check was a call through Go.
func TestBaselineDueLeavesNoCall(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no baseline code in this build")
	}
	for name, src := range map[string]string{
		"calls": `function f(o) { return o.x + 1 }
var o = {x: 1}, s = 0; for (var i = 0; i < 200; i++) s += f(o); s`,
		"loops": `function f(n) { var s = 0; for (var i = 0; i < n; i++) s += i; return s }
var s = 0; for (var i = 0; i < 30; i++) s += f(40); s`,
	} {
		t.Run(name, func(t *testing.T) {
			var alone, both int64
			var code bool
			t.Run("alone", func(t *testing.T) { alone, _ = blCallExits(t, false, src) })
			t.Run("both", func(t *testing.T) { both, code = blCallExits(t, true, src) })
			if !code {
				countFatalf(t, "f was given no baseline code")
			}
			if both > alone {
				countErrorf(t, "the calls left for Go %d times with both tiers, %d with the optimizing tier alone", both, alone)
			}
		})
	}
}

// TestBaselineDueRingFull has more templates spend their baseline budget
// between two of Go's stops than the runtime's ring holds (blDueRoom),
// beside the optimizing tier, whose checks are the stops: each is noted,
// or comes due again a little later, and every one is given baseline code
// by the program's second run; the ring never holds more than its room.
// Idle and while the collector marks, whose barrier the handlers' notes
// store through.
func TestBaselineDueRingFull(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no baseline code in this build")
	}
	const n = 2*blDueRoom + 5
	var src strings.Builder
	for i := range n {
		fmt.Fprintf(&src, "function f%d(x) { return x + %d }\n", i, i)
	}
	src.WriteString("var s = 0;\nfor (var k = 0; k < 100; k++) {\n")
	for i := range n {
		fmt.Fprintf(&src, "s += f%d(k);\n", i)
	}
	src.WriteString("}\ns")
	regBothMarkingNative(t, func(t *testing.T) {
		setTestSwitch(t, func(c *testConfig) { c.jit.blBatch = -1 })
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		r.jitStress = jitStressConfig{}
		r.SetJITWarmUp(1000, 1000)
		want := 0
		for k := range 100 {
			for i := range n {
				want += k + i
			}
		}
		// Twice: a template the full ring left to come due again may do so
		// past the first run's last poll, and is asked for in the second.
		p := compileForTest(t, src.String())
		for range 2 {
			v, err := r.Run(p)
			if err != nil || v.Number() != float64(want) {
				t.Fatalf("%v, %v, want %d", v, err, want)
			}
			if r.blDueN > blDueRoom {
				t.Fatalf("the ring holds %d, past its room", r.blDueN)
			}
		}
		missing := 0
		for i := range n {
			fv, _ := r.GetProp(Obj(r.Global()), r.Intern(fmt.Sprintf("f%d", i)))
			if r.objFn(fv.Object()).closure.closureCode.jitBL == nil {
				missing++
			}
		}
		if missing != 0 {
			t.Errorf("%d of %d functions given no baseline code", missing, n)
		}
	})
}

// blTailSrc has f's every run end at a call in tail position from deeper
// than tailCallDepth, which gives its frame to g in place: no return ends
// them, and f has no loop. Each stores, so that neither is a leaf, which
// runs without a frame.
const blTailSrc = `"use strict";
var o = { v: 0, w: 0 };
function g(x) { o.v = x; return x * 2 + 1 }
function f(x) { o.w = x; return g(x + 1) }
function run(n) { var s = 0; for (var i = 0; i < n; i++) s += f(i); return s }
function deep(d, n) { if (d === 0) return run(n); var v = deep(d - 1, n); return v }
`

// TestBaselineTailEndedRunsSpend runs a function whose runs all end at a
// call in tail position that gives its frame to the callee in place, with
// the baseline tier alone: its runs spend its baseline budget, on the
// native handlers, whose tail call adds the run's work to the count as a
// return adds it, and on the Go table, whose regTickTail adds it, alike.
// On the native handlers the budget spent sends its next call to Go, which
// asks for its baseline code. The native handlers' tail call had counted
// the optimizing tier's budget alone: such a function's baseline budget
// was never spent there, and it never had baseline code.
func TestBaselineTailEndedRunsSpend(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no baseline code in this build")
	}
	for _, native := range []bool{true, false} {
		t.Run(map[bool]string{true: "native", false: "nonative"}[native], func(t *testing.T) {
			t.Parallel()
			setTestSwitch(t, func(c *testConfig) {
				c.jit.baselineTier, c.jit.baselineOnly, c.jit.blBatch = true, true, -1
			})
			r := newTestRuntime(t, Config{JIT: true}.withNative(native))
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			r.jitStress = jitStressConfig{}
			if _, err := r.Run(compileForTest(t, blTailSrc)); err != nil {
				t.Fatal(err)
			}
			// Run once, shallow, for its register code.
			fv, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
			if _, err := r.Call(fv, Undefined, []Value{Float(0)}); err != nil {
				t.Fatal(err)
			}
			cc := r.objFn(fv.Object()).closure.closureCode
			if cc == nil || cc.reg == nil {
				t.Fatal("f has no register code")
			}
			// Armed, as its first run on the native handlers arms it
			// (jitBLFirstRun): the Go table, which has no baseline code,
			// arms none.
			blArm(cc, cc.reg)
			deep, _ := r.GetProp(Obj(r.Global()), r.Intern("deep"))
			const n = 200
			v, err := r.Call(deep, Undefined, []Value{Float(40), Float(n)})
			if err != nil || v.Number() != float64(n*n+2*n) {
				t.Fatalf("deep gave %v, %v, want %d", v, err, n*n+2*n)
			}
			if native {
				if cc.jitBL == nil {
					t.Errorf("f given no baseline code: %d left of its budget of %d", math.MaxInt64-cc.blLeft+1, jitBLWork(cc.reg))
				}
			} else if cc.blLeft >= 0 {
				t.Errorf("f's budget not spent: %d left of %d", math.MaxInt64-cc.blLeft+1, jitBLWork(cc.reg))
			}
		})
	}
}

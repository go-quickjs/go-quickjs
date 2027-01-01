//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// baselineSharedSrc is a program whose function f a run takes one way or
// the other by the global mode: the first way with objects of one shape,
// whose k is their prototype's, and numbers; the second with objects of
// another, whose k is their own, and strings; the third as the second,
// once.
const baselineSharedSrc = `
	function P(x) { this.x = x }
	P.prototype.k = function () { return 2 };
	var base = 10;
	function f(o, a, b) { return o.x + o.k() + (a + b) + base }
	var out = "";
	for (var i = 0; i < (mode === 3 ? 1 : 100); i++) {
		var v = mode === 1 ? f(new P(i), i, 1) : f({ k() { return 3 }, z: 0, x: i + 0.5 }, "p", "q");
		if (i % 25 === 0) out += v + ",";
	}
	out`

// TestBaselineSharedTemplates runs one program twice, each run's f a
// template of its own of one function, with feedback of its own: the
// function is compiled once, at the first run's budget, from the first
// template's feedback, and the second run's template is given that code
// at its first run. Its other shapes, its own method and its strings only
// miss into the handlers -- each run's answers exact -- and what it has of
// its own (its caches, its global sites' epochs, its counts, its lattice)
// is its own: the code reads them through the context. A drop of the code
// takes it from both templates.
func TestBaselineSharedTemplates(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	baselineTierForTest(t)
	setTestSwitch(t, func(c *testConfig) { c.jit.blCount, c.jit.blStress, c.jit.blBatch = true, -1, -1 })
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	prog := compileForTest(t, baselineSharedSrc)
	run := func(mode int, want string) *closureCode {
		t.Helper()
		if _, err := r.Run(compileForTest(t, "var mode = "+string(rune('0'+mode)))); err != nil {
			t.Fatal(err)
		}
		v, err := r.Run(prog)
		if err != nil || r.strGo(v.String()) != want {
			t.Fatalf("run %d: %v, %v, want %s", mode, v, err, want)
		}
		return jitGlobalClosure(r, "f").closureCode
	}
	s := func() *jitState { return r.jitState() }
	misses := func() (n uint64) {
		for _, m := range s().blMisses {
			n += m
		}
		return n
	}
	first := run(1, "13,63,113,163,")
	b := first.jitBL
	if b == nil {
		t.Fatal("the first run's f has no baseline code")
	}
	compiles, missed := s().blCompiles, misses()
	second := run(2, "3.5pq10,28.5pq10,53.5pq10,78.5pq10,")
	if second == first {
		t.Fatal("the second run's f is the first's template")
	}
	if second.jitBL != b {
		t.Fatal("the second run's f was not given the function's baseline code")
	}
	if n := s().blCompiles; n != compiles {
		t.Errorf("the second run compiled %d templates, want none", n-compiles)
	}
	if misses() == missed {
		t.Error("the second run's other feedback missed nothing")
	}
	if len(second.regEpochs) == 0 || &second.regEpochs[0] == &first.regEpochs[0] {
		t.Error("the second template has no global sites' epochs of its own")
	}
	if &second.jitRegOps[0] == &first.jitRegOps[0] {
		t.Error("the second template shares the first's lattice")
	}
	// Each template's answers again, the first's after the second's.
	run(1, "13,63,113,163,")
	run(2, "3.5pq10,28.5pq10,53.5pq10,78.5pq10,")
	// A template is given the code at its first run, its tables the
	// code's: one call of f, short of any budget.
	if once := run(3, "3.5pq10,"); once.jitBL != b {
		t.Error("a template run once was not given the function's code")
	}
	// A drop of the code takes it from every template given it.
	last := jitGlobalClosure(r, "f").closureCode
	blClearUsed(s())
	s().blFlush(math.MaxUint64 / 2)
	for i, cc := range []*closureCode{first, second, last} {
		if cc.jitBL != nil || cc.jitBLMap != 0 || cc.jitBLEntry != 0 {
			t.Errorf("template %d keeps the dropped code", i)
		}
	}
	if n := len(s().blCodes); n != 0 {
		t.Errorf("the tier holds %d functions' code after the flush", n)
	}
	run(2, "3.5pq10,28.5pq10,53.5pq10,78.5pq10,")
	run(1, "13,63,113,163,")
}

// baselineEpochsSrc is a loop whose global reads straddle a call that
// deletes and defines the global it reads, the global epoch moving under
// it, and whose callee reads globals of its own: the code holds its
// template's epochs' base within a block, and finds it again after the
// call, which may have set it to the callee's; and whose setter, run by
// a store's handler at its miss within the block, does the same, the
// block going on at the next instruction's entry; and whose addition,
// compiled for numbers, meets in the later runs an object whose valueOf
// does the same, run by the addition's handler at its miss.
const baselineEpochsSrc = `
	globalThis.G = 1;
	var HA = 1, HB = 2, HC = 3;
	function h(k) {
		if (k % 7 === 3) { delete globalThis.G; globalThis.G = k; globalThis.Z = k }
		return HA + HB * HC
	}
	var w = typeof useObj !== "undefined" && useObj ?
		{ valueOf() { delete globalThis.G; globalThis.G = 7; globalThis.Z = 0; return 1 } } : 1;
	var o = { set p(k) { if (k % 5 === 1) { delete globalThis.G; globalThis.G = k; globalThis.Z = k } } };
	function f(n) {
		var s = 0;
		for (var i = 0; i < n; i++) {
			s += G;
			s += h(i);
			s += G + HA;
			o.p = i;
			s += G;
			s += w;
			s += G;
		}
		return s;
	}
	String(f(300)) + "," + String(f(50))`

// TestBaselineEpochsAfterCalls runs baselineEpochsSrc three times in one
// runtime, the later runs' templates given the first's code at their
// first run, their epochs made then, and checks each answer against the
// interpreter's, and that the loop's global reads missed: the callee's
// redefinition moves the global epoch, which the block's next read finds
// again rather than keeping what it found before the call.
func TestBaselineEpochsAfterCalls(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	plain := newTestRuntime(t, Config{})
	defer plain.Close()
	plainProg := compileForTest(t, baselineEpochsSrc)
	var wants []string
	for run := range 3 {
		if run == 1 {
			if _, err := plain.Run(compileForTest(t, "var useObj = true")); err != nil {
				t.Fatal(err)
			}
		}
		v, err := plain.Run(plainProg)
		if err != nil {
			t.Fatal(err)
		}
		wants = append(wants, plain.strGo(v.String()))
	}
	baselineTierForTest(t)
	setTestSwitch(t, func(c *testConfig) { c.jit.blBatch, c.jit.blCount, c.jit.blStress = -1, true, -1 })
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	prog := compileForTest(t, baselineEpochsSrc)
	var first *closureCode
	for run := range 3 {
		if run == 1 {
			if _, err := r.Run(compileForTest(t, "var useObj = true")); err != nil {
				t.Fatal(err)
			}
		}
		missed := r.jitState().blMisses[bytecode.RGetGlobal]
		v, err := r.Run(prog)
		if err != nil || r.strGo(v.String()) != wants[run] {
			t.Fatalf("run %d: %v, %v, want %v", run, v, err, wants[run])
		}
		cc := jitGlobalClosure(r, "f").closureCode
		if cc.jitBL == nil || len(cc.regEpochs) == 0 {
			t.Fatalf("run %d: f has no baseline code or no epochs", run)
		}
		if run == 0 {
			first = cc
		} else if cc.jitBL != first.jitBL {
			t.Fatalf("run %d: f's template was not given the first's code", run)
		}
		if r.jitState().blMisses[bytecode.RGetGlobal] == missed {
			t.Errorf("run %d: no global read missed after the callee moved the global epoch", run)
		}
	}
}

// TestBaselineTierLeavesOptimizingChecks runs a function as many times in
// a runtime whose baseline tier counts its budget beside the optimizing
// tier's as in one with the optimizing tier alone, short of the optimizing
// tier's warm-up: the optimizing tier's budget is as unspent in both --
// what its last check left, less the runs counted since. A check the
// baseline's budget armed alone (jitBLRearm) had ended the optimizing
// tier's warm-up early, its budget spent from there, and a function a
// bundle runs a few hundred times was compiled with the tier and not
// without it; and, until it spent what it counted of the optimizing
// tier's budget, had left the budget that much less spent.
func TestBaselineTierLeavesOptimizingChecks(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	setTestSwitch(t, func(c *testConfig) { c.jit.blBatch = -1 })
	const src = `function f(a) { var s = (a * 31 + 7) | 0; s = (s ^ (s >>> 3)) | 0; return (s + a) | 0 }
		var t = 0; for (var j = 0; j < 300; j++) t = (t + f(j)) | 0; String(t)`
	budget := func(t *testing.T, tier bool) (int64, int64, int64, bool) {
		if tier {
			setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier = true })
		}
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		// The tiers' own budgets and warm-up, not QJS_JIT_STRESS's, which
		// compiles at the first call before any baseline code.
		r.jitStress = jitStressConfig{}
		r.jitCallThreshold, r.jitICThreshold = jitInvocationsForCompile, jitInvocationsAfterICUpdate
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		cl := jitGlobalClosure(r, "f")
		life := r.jitRegLifeOf(cl)
		n := int64(len(cl.reg.rc.Code))
		left := life.tierBudget - jitRegTicked(cl.closureCode)*n
		return left, jitRegInvoked(cl, life), n, cl.closureCode.jitBL != nil
	}
	var alone, both, invAlone, invBoth, n int64
	var bl bool
	t.Run("alone", func(t *testing.T) {
		// Serial: the test compares the cases' budgets and runs (alone,
		// tier) after them.
		alone, invAlone, _, _ = budget(t, false)
	})
	t.Run("tier", func(t *testing.T) {
		// Serial: the test compares the cases' budgets and runs (alone,
		// tier) after them.
		both, invBoth, n, bl = budget(t, true)
	})
	if !bl {
		t.Fatal("f has no baseline code with the tier")
	}
	// Within one run's work: the call whose check the baseline's arming
	// made is counted once more than the optimizing tier's own would.
	if d := both - alone; d < -n || d > n {
		t.Errorf("the optimizing tier's budget left: %d with the baseline tier, %d without (a run is %d)", both, alone, n)
	}
	// Its runs as many, which the optimizing tier's ratio of a callee's
	// runs to its native callers' reads (jitRegCalledOften).
	if d := invBoth - invAlone; d < -1 || d > 1 {
		t.Errorf("the function's runs counted: %d with the baseline tier, %d without", invBoth, invAlone)
	}
}

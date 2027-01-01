//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"maps"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// What a function learned goes with the flush where it came back from parking without
// its code: a deoptimization had made the code invalid, the turn ended and the code was
// parked, and the function, called again, was never hot again. What it learned names the
// code of the methods it called, and a method that of the function its class was made
// in, so that nothing else let go of either: a program that makes functions from text
// kept some of each for good.
func TestJITLearningUnparkedWithoutCodeGoes(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	jitDefaultsForTest(r)
	r.SetJITBackground(false)
	r.SetEvaluator(captureEvaluator)
	flushAge := jitStepFlushForTest(r)
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(`var seq = 0, made = [];
		function make(n) {
			for (let k = 0; k < n; k++) {
				const f = new Function("a", "class C { constructor() { this.v = a } m() { return this.v } } let s = 0; for (let i = 0; i < 4; i++) s = s + new C().m(); return s // " + seq++);
				for (let i = 0; i < 3000; i++) f(i);
				f("x");
				made.push(f);
			}
		}`)
	const n = 20
	run("make(20)")
	invalid := 0
	for _, e := range r.jit.regCache {
		if fn := e.key.Value(); e.invalid && fn != nil && fn.Name == "anonymous" {
			invalid++
		}
	}
	r.jit.jitRegPark()
	if invalid < n/2 || len(r.jit.regParked) < invalid {
		t.Fatalf("%d functions of %d have code found invalid, %d codes are parked: the test does not come to what it is about", invalid, n, len(r.jit.regParked))
	}
	// As a call of each has it back, in the tier's check of a function that has no
	// code (jitRegCallTier).
	for _, e := range maps.Clone(r.jit.regParked) {
		if back := r.jit.jitRegUnpark(e); back && e.invalid {
			t.Error("invalid code is back in the cache")
		}
	}
	run("made = []")
	// methods is how many of the classes' methods have their code yet.
	methods := func() (n int) {
		for id := range uint32(1 << 12) {
			if rec, _ := r.heap.GetRecord(heap.RecordTemplate, id).(*templateRecord); rec != nil && rec.cl != nil && rec.cl.fn.Name == "m" {
				n++
			}
		}
		return n
	}
	if methods() < n {
		t.Fatalf("%d methods are there, want at least %d", methods(), n)
	}
	for range 4 {
		flushAge()
		run("0") // the host's turn, at which what is parked ages
		r.heap.CollectMajor()
	}
	if got := methods(); got != 0 {
		t.Errorf("the code of %d methods is left, of %d functions that nothing has", got, n)
	}
}

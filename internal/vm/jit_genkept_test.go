//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestJITGenFinishedByGoKeepsYoung has Go finish the step of a generator that
// native code called, whose code took an exit in it, up to its next yield:
// Go writes the frame's registers back to the generator, which is old by
// then, a new object among them. It told the collector nothing of the
// generator, and the next minor collection freed the object.
func TestJITGenFinishedByGoKeepsYoung(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{
		heapChecks: &heap.Checks{Stress: heap.StressMinor, Every: 3, Poison: true, VerifyMinor: true},
	}})
	regStressForTest(r, jitStressConfig{budget: 3, deopt: 7})
	missing := 0
	r.heap.OnMinorVerify = func(refs []heap.Ref) { missing += len(refs) }
	minor := r.NewFunction("minor", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		collectBelow(r, r.heap.CollectMinor)
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("minor"), minor); err != nil {
		t.Fatal(err)
	}
	got := stressRun(t, r, `
		let bad = 0;
		function twice(x) { return x * 2 }
		function* gen(n) {
			let o = { v: 0 };
			for (let i = 0; i < n; i++) {
				const k = twice(i % 50 === 49 ? "7" : i);
				o = { v: i, k };
				yield i;
				if (o.v !== i) bad++;
			}
		}
		const held = gen(1e9);
		function next(n) { let s = 0; for (let i = 0; i < n; i++) { s += held.next().value; work(4); minor() } return s }
		function loop(n) { let s = 0; for (const x of gen(n)) { s += x; work(4); minor() } return s }
		function work(n) { for (let a = [], i = 0; i < n; i++) a[i & 7] = { i } }
		for (let i = 0; i < 2; i++) { next(100); loop(100) }
		String(bad)`)
	if missing != 0 || got != "0" {
		t.Errorf("minor collections freed %d objects still held; %s values read were others", missing, got)
	}
}

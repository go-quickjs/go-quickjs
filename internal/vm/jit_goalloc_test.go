//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A call of Go native code makes allocates nothing of its own: the
// write of a number's property on every other turn, a call of Go each
// (set_prop), allocates the wrapper object it writes to, two allocations
// a write, and no more. A test hook's call taking the call's run by its
// address (jitTestConfig's inLevel) had made the run of every call of Go
// escape, an allocation each: the micro-benchmarks' carried_every_2 26%
// slower.
func TestJITGoCallAllocatesNothing(t *testing.T) {
	// Serial: holds the collector off (holdCollector) and counts the
	// process's allocations.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	skipUnlessAllocsOrdinary(t)
	holdCollector(t)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	// Its own schedule whatever QJS_JIT_STRESS says, which compiles at
	// every call and deoptimizes on a count: the loop's code compiled
	// and warmed before the measure, and held through it.
	r.jitStress = jitStressConfig{}
	r.jitCallThreshold, r.jitICThreshold = 2, 2
	r.SetJITBackground(false)
	if _, err := r.Run(compileForTest(t, `
		class V { constructor(x) { this.x = x } add(d) { return new V(this.x + d.x) } }
		const obj = { a: 0 };
		function turns(n) {
			let s = new V(0); const d = new V(1);
			for (let i = 0; i < n; i++) { const o = i % 2 === 0 ? 1 : obj; o.a = 1; s = s.add(d) }
			return s.x
		}`)); err != nil {
		t.Fatal(err)
	}
	run := func() {
		if v, err := r.Run(compileForTest(t, `turns(2000)`)); err != nil || v.Number() != 2000 {
			t.Fatalf("turns(2000) = %v, %v", v, err)
		}
	}
	for range 20 {
		run()
	}
	const n = 10
	before := figuresOf(r)
	for range n {
		run()
	}
	after := before.since(t, r, n*1000*heap.ExoticHdrSize+few) // the wrapper of each write
	writes := float64(n * 1000)
	per := float64(after.mallocs) / writes
	if per > 2.5 {
		countErrorf(t, "%.2f allocations a write of a number's property; want 2, the wrapper's", per)
	}
	t.Logf("%.2f allocations a write", per)
}

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestFewSurvivorsShareLines: a script that keeps one small object of twenty
// it makes has the heap take a few times what they are and not a line for
// each, which was more than four times, and all of them are as it made them.
func TestFewSurvivorsShareLines(t *testing.T) {
	t.Parallel()
	for i := range 4 {
		native, steps := i&1 != 0, i&2 != 0
		if native && !jitBuilt {
			continue
		}
		t.Run(fmt.Sprintf("jit=%v,steps=%v", native, steps), func(t *testing.T) {
			t.Parallel()
			heavy(t)
			r := newTestRuntime(t, Config{JIT: native, test: &testConfig{heapSteps: &heap.StepMode{On: steps}}})
			if !r.heap.ScansStack() {
				t.Skip("gaps are filled where the goroutine's stack is scanned")
			}
			got := stressRun(t, r, `
				var last; // which each object is stored to: none is left unmade
				function run(n) {
					var kept = [];
					for (var i = 0; i < n; i++) { var o = last = { a: i }; if (i % 20 === 0) kept.push(o) }
					return kept;
				}
				var kept = run(6e6), wrong = 0;
				for (var i = 0; i < kept.length; i++) if (kept[i].a !== 20 * i) wrong++;
				kept.length + ':' + wrong`)
			if want := "300000:0"; got != want {
				t.Fatalf("objects kept and wrong: %s, want %s", got, want)
			}
			st := r.heap.MemoryStats()
			t.Logf("%d KB of lines, %d KB committed, %d collections, gaps filled after %d", st.OccupiedLineBytes>>10, st.CommittedHeapBytes>>10, st.MajorGCs, st.GapMajors)
			// 300,000 objects of 32 bytes. A line each is 38 MB.
			// With a mark that did not keep up with the script, on a slow machine, the
			// heap grew until its rest was made at once: too few collections, then,
			// for the gaps to have been used.
			if limit := uint64(26 << 20); st.OccupiedLineBytes > limit && r.heap.Steps().Hurried == 0 {
				countErrorf(t, "%d KB of lines are in use for 9,400 KB of objects, want %d at most", st.OccupiedLineBytes>>10, limit>>10)
			}
			if st.GapMajors == 0 {
				countErrorf(t, "no major collection had gaps filled")
			}
		})
	}
}

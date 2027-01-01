//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Optimized code's allocations are their functions' too, those of callees
// inlined in it included (TestHeapSamplerStacks). A pool counts when it is filled,
// so that a stack is off by a pool's room.
func TestJITHeapSamplerStacks(t *testing.T) {
	t.Parallel()
	if !newTestRuntime(t, Config{JIT: true}).jitEnabled {
		t.Skip("no code is compiled where no collection reads the goroutine's stack")
	}
	const n = 20000
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			nativeForTest(t, native)
			for _, p := range heapStackPrograms {
				t.Run(p.name, func(t *testing.T) {
					t.Parallel()
					r := newTestRuntime(t, Config{JIT: true})
					runForTest(t, r, p.src)
					runForTest(t, r, "work(50000)")
					s := r.SampleHeap(HeapSamplerConfig{})
					runForTest(t, r, "work(20000)")
					got, want, main := stackCounts(s), p.want, " <main>:1"
					if p.jit != nil {
						want = p.jit
					}
					if len(r.nativeCtxs) == 0 {
						// The Go table's handlers note fewer places, and what they
						// have learned has other callees inlined: the string num makes
						// of a number counts as work's then (docs/debugging.md).
						got, want, main = withoutLines(got), withoutLines(want), " <main>"
						if want["num work"] != 0 && got["num work <main>"] == 0 {
							want["work"] += want["num work"]
							delete(want, "num work")
						}
					}
					checkStacks(t, got, want, main, n, n/10)
				})
			}
		})
	}
}

// A sample may be taken as Go ends what native code left, or enters it, where a
// run's context has the words of a level that is no more: read as a closure, one
// was a fault. So each allocation of programs that leave native code everywhere,
// entered and left at loops and in inlined callees, is sampled; and they answer
// as they do otherwise.
func TestJITHeapSamplerWhereCodeLeaves(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	if !newTestRuntime(t, Config{JIT: true}).jitEnabled {
		t.Skip("no code is compiled where no collection reads the goroutine's stack")
	}
	programs := map[string]string{"literals": literalTestSrc, "pushes": pushTestSrc, "cursors": forInCursorTestSrc,
		"growth": strings.NewReplacer("r < 3", "r < 2", "16384, 16385, 18433, 40000", "16385, 18433", "b = pushes3(n)", "b = pushes3(n / 3 | 0)").Replace(arrayGrowthTestSrc)}
	for _, p := range heapStackPrograms {
		programs[p.name] = p.src + "\nwork(300); 1"
	}
	for name, src := range programs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want, _ := jitRunWithin(t, newTestRuntime(t, Config{}), src, time.Minute)
			entries := uint64(0)
			for _, c := range []jitStressConfig{
				{threshold: true},
				{threshold: true, budget: 1},
				{threshold: true, budget: 5, deopt: 2},
				{threshold: true, budget: 3, deopt: 7},
				{threshold: true, background: true, checks: 4, budget: 3, deopt: 7},
			} {
				r := newTestRuntime(t, Config{JIT: true})
				r.jitCallThreshold, r.jitICThreshold = 1, 1
				r.jitStress = c
				r.SampleHeap(HeapSamplerConfig{})
				if got, _ := jitRunWithin(t, r, src, time.Minute); got != want {
					t.Errorf("%+v: %q sampled, want %q", c, got, want)
				}
				entries += uint64(r.JITStats().SSAEntries)
			}
			if entries == 0 {
				t.Error("no native code ran")
			}
		})
	}
}

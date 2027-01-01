//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Optimized code's allocations are their functions' too, those of callees
// inlined in it included (TestHeapSamplerStacks). A pool counts when it is filled,
// so that a stack is off by a pool's room.
//
// Under stress native code is left everywhere: a caller then waits at a native
// call whose callee Go goes on with, and was taken to be on the line its
// function begins on. How many objects are made differs there -- a string is one
// joined before, a closure that was optimized away is made -- and a built-in has
// a frame in some calls and none in others, so what is asked is which stacks
// there are, each at its lines, and about how many objects each has. (With code
// left at every poll, budget=1, which no lane has, a closure made at each turn
// takes cb past even that.)
func TestJITHeapSamplerStacks(t *testing.T) {
	t.Parallel()
	if !newTestRuntime(t, Config{JIT: true}).jitEnabled {
		t.Skip("no code is compiled where no collection reads the goroutine's stack")
	}
	builtIn := regexp.MustCompile(`\b(map|next|sort|split)(:0)? `)
	for _, stress := range []jitStressConfig{
		jitStressDefault,
		{threshold: true, budget: 3, deopt: 7},
		{threshold: true, budget: 3, deopt: 7, background: true, checks: 3},
	} {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("%+v/native=%v", stress, native), func(t *testing.T) {
				t.Parallel()
				nativeForTest(t, native)
				for _, p := range heapStackPrograms {
					t.Run(p.name, func(t *testing.T) {
						t.Parallel()
						r := newTestRuntime(t, Config{JIT: true})
						r.jitStress = stress
						// Fewer turns under stress, which take ten times as long each.
						n, off := 20000, 0.1
						if stress != (jitStressConfig{}) {
							n, off = 4000, 0.75
						}
						if stress.threshold {
							r.jitCallThreshold, r.jitICThreshold = 1, 1
						}
						runForTest(t, r, p.src)
						runForTest(t, r, fmt.Sprintf("work(%d)", n*5/2))
						s := r.SampleHeap(HeapSamplerConfig{})
						runForTest(t, r, fmt.Sprintf("work(%d)", n))
						got, want, main := stackCounts(s), p.want, " <main>:1"
						if p.jit != nil {
							want = p.jit
						}
						if stress != (jitStressConfig{}) {
							got, want = without(builtIn, got), without(builtIn, want)
						}
						if len(r.nativeCtxs) == 0 {
							// The Go table's handlers note fewer places, and what they
							// have learned has other callees inlined: the string num makes
							// of a number counts as work's then (docs/debugging.md).
							got, want, main = withoutLines(got), withoutLines(want), " <main>"
							if want["num work"] != 0 {
								want["work"] += want["num work"]
								got["work <main>"] += got["num work <main>"]
								delete(want, "num work")
								delete(got, "num work <main>")
							}
						}
						checkStacks(t, got, want, main, float64(n), off*float64(n), float64(n)/10)
					})
				}
			})
		}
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

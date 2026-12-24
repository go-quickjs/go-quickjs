//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64)) && !quickjs_nativelayout

package vm

import (
	"fmt"
	"sync"
	"testing"
)

// BenchmarkTypedBaselineRuntimes runs one loop of an asm.js function's
// baseline code, the optimizing tier off, in one runtime and in sixteen at
// once, each with its own goroutine: where the machine has a core for
// each, the time is the same, unless the code writes to a word they share.
func BenchmarkTypedBaselineRuntimes(b *testing.B) {
	if nativeTypedBaselineTable == 0 || !blArch() {
		b.Skip("no typed baseline table in this build")
	}
	const turns = 1_000_000
	for _, n := range []int{1, 16} {
		b.Run(fmt.Sprintf("runtimes=%d", n), func(b *testing.B) {
			setTestSwitch(b, func(c *testConfig) {
				c.jit.baselineTier, c.jit.baselineOnly = true, true
			})
			run := make([]func() (Value, error), n)
			for i := range run {
				r := newTestRuntime(b, Config{JIT: true}.withNative(true))
				if v, err := r.Run(compileForTest(b, typedAndNotSource)); err != nil || v.Number() != 50 {
					b.Fatalf("%v, %v, want 50", v, err)
				}
				again := compileForTest(b, fmt.Sprintf("f(%d)", turns))
				run[i] = func() (Value, error) { return r.Run(again) }
			}
			b.ResetTimer()
			var all sync.WaitGroup
			for _, run := range run {
				all.Add(1)
				go func() {
					defer all.Done()
					for range b.N {
						if _, err := run(); err != nil {
							b.Error(err)
							return
						}
					}
				}()
			}
			all.Wait()
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/turns, "ns/turn")
		})
	}
}

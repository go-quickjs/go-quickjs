package vm

import "testing"

// TestBuiltinChecksOnceABudget: a built-in that runs long checks for an interrupt once
// in some thousand counts of its work, whether or not the heap wants a collection
// meanwhile, which cannot come before its end, and whether or not the script has run a
// loop.
func TestBuiltinChecksOnceABudget(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		`Array.from({length: 3e5}, () => 1.5).length`,
		`[...new Array(3e5).keys()].length`,
		`for (let i = 0; i < 5000; i++); Array.from({length: 3e5}, () => 1.5).length`,
	} {
		r := newTestRuntime(t, Config{MemoryLimit: 256 << 20})
		before := r.meter.reads // one a check, and one a measurement
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		if n := r.meter.reads - before; n > 1000 {
			t.Errorf("%s: %d checks", src, n)
		}
	}
}

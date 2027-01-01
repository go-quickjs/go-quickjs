package vm

import "testing"

// TestBuiltinChecksOnceABudget: a built-in that runs long checks for an interrupt once
// in some thousand counts of its work, whether or not the heap wants a collection
// meanwhile, which cannot come before its end, and whether or not the script has run a
// loop. A collection that does come, at a safepoint of the script's, was brought by a
// check of its own: under the collector's stress each turn of the loop makes one, and
// those are not the built-in's.
func TestBuiltinChecksOnceABudget(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		`Array.from({length: 3e5}, () => 1.5).length`,
		`[...new Array(3e5).keys()].length`,
		`for (let i = 0; i < 5000; i++); Array.from({length: 3e5}, () => 1.5).length`,
	} {
		r := newTestRuntime(t, Config{MemoryLimit: 256 << 20})
		checks := func() int { // one a check, and one a measurement
			return int(r.meter.reads) - int(r.HeapStats().MinorGCs)
		}
		before := checks()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		if n := checks() - before; n > 1000 {
			t.Errorf("%s: %d checks beside the collections'", src, n)
		}
	}
}

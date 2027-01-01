package vm

import "testing"

// An insertion run needs no buffer, nor do two runs already in order.
// A merge of an odd number of values needs room for the smaller half.
func TestStableSortBuffer(t *testing.T) {
	// Serial: AllocsPerRun counts allocations across the process.
	less := func(a, b Value) (bool, error) { return a.Number() < b.Number(), nil }
	for _, n := range []int{insertionRun, insertionRun + 1, 4 * insertionRun, 4*insertionRun + 1} {
		v := make([]Value, n)
		for i := range v {
			v[i] = Float(float64(n - i))
		}
		if err := stableSort(v, less); err != nil {
			t.Fatal(err)
		}
		for i, x := range v {
			if x.Number() != float64(i+1) {
				t.Fatalf("length %d, value %d: got %v, want %d", n, i, x, i+1)
			}
		}
		if allocsOrdinary() {
			// Go's alone: what is sorted is a slice of Go's.
			allocs := testing.AllocsPerRun(20, func() {
				if n == insertionRun {
					v[0], v[1] = v[1], v[0]
				}
				if err := stableSort(v, less); err != nil {
					t.Fatal(err)
				}
			})
			if allocs != 0 {
				t.Errorf("length %d: %g allocations without a merge", n, allocs)
			}
		}
	}
}

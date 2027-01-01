package vm

import (
	"strconv"
	"testing"
)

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

// The default comparison of numbers allocates nothing: a longer sort makes no
// more allocations of Go's than a shorter one, whose strings are all kept.
func TestDefaultSortAllocs(t *testing.T) {
	// Serial: AllocsPerRun counts allocations across the process.
	skipUnlessAllocsOrdinary(t)
	r := newTestRuntime(t, Config{})
	defer r.Close()
	allocs := func(n int) float64 {
		v := make([]Value, n)
		sort := func() {
			for i := range v {
				v[i] = Float(float64((i * 379) % 1009))
			}
			if err := r.sortValues(v, Undefined); err != nil {
				t.Fatal(err)
			}
		}
		sort()
		for i := 1; i < n; i++ {
			a, b := strconv.Itoa(int(v[i-1].Number())), strconv.Itoa(int(v[i].Number()))
			if a > b {
				t.Fatalf("length %d: %s before %s", n, a, b)
			}
		}
		// Go's alone: the numbers' strings, the engine's, are kept from the first sort.
		return testing.AllocsPerRun(20, sort)
	}
	if short, long := allocs(50), allocs(500); long > short {
		t.Errorf("%g allocations for 500 numbers, %g for 50", long, short)
	}
}

// A comparator called through callDirect is given one list of arguments, written
// again at each comparison: one that kept the list itself would see the last
// pair, so whoever is called copies what it keeps. A sort within a comparison
// has a list of its own.
func TestSortCallsWithOneList(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	var lists [][]Value
	var last [2]Value
	nested := false
	var cmp Value
	cmp = r.NewFunction("", 2, func(r *Runtime, _ Value, args []Value) (Value, error) {
		x, y := args[0], args[1]
		if !nested {
			nested = true
			inner := []Value{Int(30), Int(10), Int(20)}
			if err := r.sortValues(inner, cmp); err != nil {
				return Undefined, err
			}
			if inner[0] != Int(10) || inner[1] != Int(20) || inner[2] != Int(30) {
				t.Errorf("the sort within gave %v", inner)
			}
			nested = false
			if args[0] != x || args[1] != y {
				t.Errorf("a sort within a comparison wrote its arguments")
			}
			lists, last = append(lists, args), [2]Value{x, y}
		}
		return Float(x.Number() - y.Number()), nil
	})
	v := []Value{Int(5), Int(3), Int(9), Int(1), Int(7)}
	if err := r.sortValues(v, cmp); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(v); i++ {
		if v[i-1].Number() > v[i].Number() {
			t.Fatalf("sorted to %v", v)
		}
	}
	if len(lists) < len(v)-1 {
		t.Fatalf("%d comparisons of %d values", len(lists), len(v))
	}
	for i, l := range lists {
		if len(l) != 2 || l[0] != last[0] || l[1] != last[1] {
			t.Errorf("comparison %d has a list of its own", i)
		}
	}
}

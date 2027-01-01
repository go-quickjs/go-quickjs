package heap

import (
	"math"
	"testing"
	"unsafe"
)

// TestNumbersFrom has a run of numbers end at every place, by each kind of word
// that is none.
func TestNumbersFrom(t *testing.T) {
	t.Parallel()
	numbers := []Value{Value(math.Float64bits(0)), Value(math.Float64bits(math.Inf(-1))), Value(math.Float64bits(-1.5)), Value(math.Float64bits(math.MaxFloat64)), Value(0x7FF8_0000_0000_0000)}
	for _, end := range []uint64{TagBase, TagUndefined, TagHole, TagRecordNumber, TagObject, TagElemsRecordSlot, ShortBigIntBase, math.MaxUint64} {
		for n := 0; n <= 13; n++ {
			for at := 0; at <= n; at++ {
				vals := make([]Value, n+1)
				for i := range vals {
					vals[i] = numbers[i%len(numbers)]
				}
				vals[at] = Value(end) // at n it is past what is asked about
				if got, want := numbersFrom(unsafe.Pointer(&vals[0]), n), at&^3; got != want {
					t.Errorf("%d values, %#x at %d: %d, want %d", n, end, at, got, want)
				}
			}
		}
	}
}

// TestMarkPassesNumbers marks arrays that hold objects between runs of numbers of
// every length up to nine, at a stroke and in steps: each object is kept.
func TestMarkPassesNumbers(t *testing.T) {
	t.Parallel()
	for _, steps := range []bool{false, true} {
		h, root := stepsHeap(t, StepMode{On: steps})
		for k, n := range []uint32{60, stepLargeArray + 60} {
			a := stepsArray(t, h, KindValueArray, n)
			h.StoreElem(root, uint32(k), ObjectValue(a))
			for i := range n {
				h.StoreElem(a, i, Value(math.Float64bits(float64(i)-7.5)))
			}
			var objects []Ref
			for at, run := n-60, uint32(0); at < n; at, run = at+run+1, run+1 {
				o, err := h.AllocObject(0, 0)
				if err != nil {
					t.Fatal(err)
				}
				h.StoreElem(a, at, ObjectValue(o))
				objects = append(objects, o)
			}
			if steps {
				h.markOpened()
			}
			h.CollectMajor()
			for i, o := range objects {
				if !h.IsLive(o) {
					t.Errorf("in steps %v, an array of %d: object %d, past %d numbers, is dead", steps, n, i, i)
				}
			}
			h.VerifyHeap()
		}
	}
}

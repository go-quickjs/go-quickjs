package mir

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestSpillPoisonIsOneSlots: each slot of each code has a word of its own, a
// reference past any object there can be. Where two had one, a register of the
// frame that held another code's was copied to a slot that had the same, and a
// check that found it there (PoisonSpills) took the slot for one that nothing had
// written.
func TestSpillPoisonIsOneSlots(t *testing.T) {
	t.Parallel()
	const codes = 1 << 14
	seen := make([]bool, codes*poisonedSlots)
	for self := range uint64(codes) {
		for i := range poisonedSlots {
			w := SpillPoison(self, i)
			if v := heap.Value(w); !v.IsHeapRef() || v.Ref() < heap.RefsEnd || !IsSpillPoison(w) {
				t.Fatalf("slot %d of code %d has %#x: a reference %v, past any object %v, told as such %v", i, self, w, v.IsHeapRef(), v.Ref() >= heap.RefsEnd, IsSpillPoison(w))
			}
			// By its tag and the reference's place, one of as many as there are slots.
			n := (w>>40-0xfff901)<<20 | w&(1<<20-1)
			if seen[n] {
				t.Fatalf("slot %d of code %d has %#x, as another has", i, self, w)
			}
			seen[n] = true
		}
	}
	first := SpillPoison(0, 0)
	for _, w := range []uint64{0, 1, first - 1, first - 1<<40, first + 4<<40, uint64(heap.Undefined), uint64(heap.ObjectValue(1 << 20))} {
		if IsSpillPoison(w) {
			t.Errorf("%#x is taken for a slot's word", w)
		}
	}
}

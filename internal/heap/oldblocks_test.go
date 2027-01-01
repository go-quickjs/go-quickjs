package heap

import (
	"math/rand"
	"slices"
	"testing"
)

// TestInOldBlock makes and drops objects over collections of both kinds: no
// object made since the last is ever in a block that inOldBlock names, every
// block is one after a collection, and what the tables of a program hold, which
// a minor collection asks of each block alone (isLiveMinor), lives as its marks
// say.
func TestInOldBlock(t *testing.T) {
	t.Parallel()
	if is64Bit == 0 {
		t.Skip("the blocks of a 32-bit system are not told by number")
	}
	h, err := New(Config{MinorTrigger: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	rng := rand.New(rand.NewSource(1))
	var kept, weak []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range kept {
			v.VisitRef(r)
		}
	}
	h.TraceWeak = func(isMajor bool, isLive func(Ref) bool) {
		left := weak[:0]
		for _, r := range weak {
			if isLive(r) != h.IsLive(r) {
				t.Errorf("%#x is alive to a weak table: %v, and by its color: %v", r, isLive(r), h.IsLive(r))
			}
			if isLive(r) {
				left = append(left, r)
			}
		}
		weak = left
	}
	old := 0
	for round := range 60 {
		var young []Ref
		for range rng.Intn(3000) {
			ref, err := h.AllocRawArray(uint32(8 + rng.Intn(400)))
			if err != nil {
				t.Fatal(err)
			}
			young = append(young, ref)
		}
		for _, r := range young {
			if h.inOldBlock(r) {
				t.Fatalf("round %d: %#x, made since the last collection, is in an old block", round, r)
			}
			if rng.Intn(4) == 0 {
				kept = append(kept, r)
			}
			if rng.Intn(4) == 0 {
				weak = append(weak, r)
			}
		}
		for _, r := range kept {
			if h.inOldBlock(r) {
				old++
			}
		}
		if rng.Intn(6) == 0 {
			rng.Shuffle(len(kept), func(i, j int) { kept[i], kept[j] = kept[j], kept[i] })
			kept = kept[:len(kept)/2]
			h.CollectMajor()
		} else {
			h.CollectMinor()
		}
		for _, r := range kept {
			if !h.IsLive(r) || !h.inOldBlock(r) {
				t.Fatalf("round %d: %#x after a collection: alive %v, in an old block %v", round, r, h.IsLive(r), h.inOldBlock(r))
			}
		}
	}
	if old == 0 {
		t.Error("no object was found old by its block")
	}
}

// TestTakenAgain: a block that a collection left is taken to allocate in again
// for one of its holes, for what fits in no hole (the overflow), and whole. What
// is made there is young, and a minor collection that meets it by VisitRef
// alone keeps it. The heap poisons nothing, so that a block that was not noted
// as taken would lose the object, and nothing would say so.
func TestTakenAgain(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if h.poisons() {
		t.Skip("the heaps of this run poison")
	}
	rng := rand.New(rand.NewSource(1))
	var kept []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range kept {
			v.VisitRef(r)
		}
	}
	const (
		aHole = iota
		overflow
		whole
		ways
	)
	left := map[uintptr]bool{} // the blocks that a collection has left
	var again [ways]int
	for round := range 40 {
		first := len(kept)
		for range 2500 {
			size := 8 + rng.Intn(100)
			if rng.Intn(8) == 0 {
				size = 1000 + rng.Intn(3000) // seldom fits in a hole
			}
			ref, err := h.AllocRawArray(uint32(size))
			if err != nil {
				t.Fatal(err)
			}
			at := h.cage.addrOf(ref) &^ BlockMask
			i := slices.IndexFunc(h.usedSinceGCBlocks, func(b *blockMeta) bool { return b.baseAddr == at })
			if i < 0 {
				t.Fatalf("round %d: %#x was made in a block that is not noted as taken", round, ref)
			}
			if h.inOldBlock(ref) {
				t.Fatalf("round %d: %#x, just made, is in an old block", round, ref)
			}
			if b := h.usedSinceGCBlocks[i]; left[at] {
				switch {
				case b.inOverflow:
					again[overflow]++
				case b.markedLines != 0:
					again[aHole]++
				default:
					again[whole]++
				}
			}
			if rng.Intn(5) == 0 {
				kept = append(kept, ref)
			}
		}
		for _, b := range h.usedSinceGCBlocks {
			left[b.baseAddr] = true
		}
		h.CollectMinor()
		h.cage.unfence(0) // the blocks are to be used again at once
		for _, r := range kept[first:] {
			if !h.IsLive(r) {
				t.Fatalf("round %d: %#x, a root, was not kept by the minor collection", round, r)
			}
		}
		if round%6 == 5 {
			rng.Shuffle(len(kept), func(i, j int) { kept[i], kept[j] = kept[j], kept[i] })
			kept = kept[:len(kept)/4*(round/6%2)] // the odd times none, and every block is whole again
			h.CollectMajor()
			h.cage.unfence(0)
		}
	}
	for way, name := range [ways]string{"in a hole", "in the overflow", "in the whole block"} {
		if again[way] == 0 {
			t.Errorf("no object was made %s of a block that a collection had left", name)
		}
	}
}

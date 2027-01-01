package heap

import (
	"math/rand"
	"slices"
	"testing"
	"unsafe"
)

// TestSweepLines compares the holes a sweep finds among a block's lines, and how
// many it counts as used, with those of a walk of each line's mark, and with
// what the sweep of a heap that poisons finds, whose walk is one.
func TestSweepLines(t *testing.T) {
	t.Parallel()
	mem := make([]uint64, 2*BlockSize/8)
	base := (uintptr(unsafe.Pointer(&mem[0])) + BlockSize - 1) &^ (BlockSize - 1)
	at := unsafe.Pointer(&mem[(base-uintptr(unsafe.Pointer(&mem[0])))/8])
	rng := rand.New(rand.NewSource(1))
	for round := range 2000 {
		const lines, first = LinesPerBlock, firstLine
		b := &blockMeta{baseAddr: base, basePtr: at, hdr: (*blockHeader)(at)}
		b.clearLineMarks()
		// Runs of marked and unmarked lines, of any length up to most.
		most := 1 + rng.Intn(1+rng.Intn(lines))
		for l, mark := int(first), byte(rng.Intn(2)); l < lines; mark ^= 1 {
			for n := 1 + rng.Intn(most); n > 0 && l < lines; n-- {
				b.hdr.lineMarks[l] = mark
				l++
			}
		}
		var want []hole
		used := 0
		for l := first; l < lines; l++ {
			start := base + uintptr(l)*LineSize
			switch n := len(want); {
			case b.hdr.lineMarks[l] != 0:
				used++
			case n != 0 && want[n-1].end == start:
				want[n-1].end += LineSize
			default:
				want = append(want, hole{start, start + LineSize})
			}
		}
		for _, poison := range []bool{false, true} {
			got, free := b.sweepLines(poison)
			if got != used || free != uint64(lines-first-used)*LineSize || !slices.Equal(b.holes, want) {
				t.Fatalf("round %d, poison %v: %d lines used, %d bytes free, holes %v, want %d and %v", round, poison, got, free, b.holes, used, want)
			}
			if state := b.state; state != map[bool]blockState{true: blockFree, false: blockRecyclable}[used == 0] && (len(want) != 0 || state != blockFull) {
				t.Fatalf("round %d: %d lines used and %d holes, state %d", round, used, len(want), state)
			}
		}
	}
}

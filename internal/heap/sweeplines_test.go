package heap

import (
	"math/rand"
	"runtime"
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
	defer runtime.KeepAlive(mem) // of which a block has the address alone
	rng := rand.New(rand.NewSource(1))
	for round := range 2000 {
		const lines, first = LinesPerBlock, firstLine
		b := &blockMeta{baseAddr: base}
		b.clearLineMarks()
		// Runs of marked and unmarked lines, of any length up to most.
		most := 1 + rng.Intn(1+rng.Intn(lines))
		for l, mark := int(first), byte(rng.Intn(2)); l < lines; mark ^= 1 {
			for n := 1 + rng.Intn(most); n > 0 && l < lines; n-- {
				b.hdr().lineMarks[l] = mark
				l++
			}
		}
		var want []hole
		used := 0
		for l := first; l < lines; l++ {
			start := base + uintptr(l)*LineSize
			switch n := len(want); {
			case b.hdr().lineMarks[l] != 0:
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

// TestMarkBlockLines checks the first and last bytes of spans ending on
// either side of a line boundary, including the last line of the block.
func TestMarkBlockLines(t *testing.T) {
	t.Parallel()
	for _, off := range []uintptr{BlockHeaderSize, BlockHeaderSize + LineSize - 8, BlockSize - 2*LineSize} {
		for _, size := range []uintptr{8, 16, LineSize, LineSize + 8, 2 * LineSize, BlockSize - off} {
			var b blockHeader
			for i := range b.lineMarks {
				b.lineMarks[i] = 1
			}
			b.markBlockLines(off, size, 2)
			for i, got := range b.lineMarks {
				start := uintptr(i) * LineSize
				want := byte(1)
				if start < off+size && start+LineSize > off {
					want |= 2
				}
				if got != want {
					t.Fatalf("offset %d, size %d, line %d: got %d, want %d", off, size, i, got, want)
				}
			}
		}
	}
}

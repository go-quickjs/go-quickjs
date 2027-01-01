package heap

import "testing"

// TestBlocksMadeAsUsed fills chunks, gives them back and fills them again:
// a chunk's blocks are made one by one as they are first used, each once.
func TestBlocksMadeAsUsed(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	roots := liveRoots(h)
	for round, blocks := range []int{3, blocksPerChunk + 5, 2, 3*blocksPerChunk + 1} {
		*roots = nil
		h.cage.spent = true // which keeps no chunk warm
		h.CollectMajor()
		for range blocks {
			ref, err := h.AllocRawArray(8000)
			for range 3 {
				if err != nil {
					t.Fatal(err)
				}
				*roots = append(*roots, ref)
				ref, err = h.AllocRawArray(8000)
			}
		}
		h.CollectMajor()
		used, seen := 0, map[uintptr]bool{}
		for _, ch := range h.cage.chunks {
			used += ch.usedBlks
			for i, blk := range ch.blocks {
				if seen[blk.baseAddr] || blk.baseAddr != ch.base+uintptr(i)*BlockSize || blk.chunk != ch {
					t.Fatalf("round %d: block %d of its chunk is at %#x", round, i, blk.baseAddr)
				}
				seen[blk.baseAddr] = true
			}
		}
		if used < blocks {
			t.Errorf("round %d: %d blocks in use hold what filled %d", round, used, blocks)
		}
		if n := h.unmadeBlocks(); n < 0 || n >= blocksPerChunk {
			t.Errorf("round %d: %d blocks of the open chunk are not made", round, n)
		}
	}
}

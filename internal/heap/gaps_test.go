package heap

import (
	"fmt"
	"sort"
	"testing"
	"time"
)

// gapsHeap is a heap that checks what it does and has filled its blocks'
// gaps since its first collection.
func gapsHeap(t *testing.T) *Heap {
	t.Helper()
	if goStackError() != nil {
		t.Skip("a heap that does not scan does not know where its objects begin")
	}
	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Poison: true, VerifyHeap: true, VerifyMinor: true, Gaps: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

// TestGapsFilled: one string of 32 bytes in 16 is kept, so that every fourth
// line has one, and what is allocated after lies in the gaps between them, on
// their lines too. Over minor and major collections those kept are as they
// were, old and young, what died in a gap is allocated in again, and neither
// the lines in use nor the blocks grow.
func TestGapsFilled(t *testing.T) {
	t.Parallel()
	for _, major := range []bool{false, true} {
		t.Run(fmt.Sprintf("major=%v", major), func(t *testing.T) {
			t.Parallel()
			h := gapsHeap(t)
			sc := h.OpenHandleScope()
			defer h.CloseHandleScope(sc)
			kept := map[Ref]string{}
			fill := func(n, keep, of int, name string) {
				t.Helper()
				for i := range n {
					s := fmt.Sprintf("%s%06d", name, i)
					ref, err := h.AllocFlatASCIIString(s)
					if err != nil {
						t.Fatal(err)
					}
					if i%of < keep {
						h.PinRef(ref)
						kept[ref] = s
					}
				}
			}
			check := func(when string) {
				t.Helper()
				for ref, want := range kept {
					if h.Poisoned(ref) {
						t.Fatalf("%s: %q was freed", when, want)
					}
					if got := h.CopyGo(ref); got != want {
						t.Fatalf("%s: %q is %q", when, want, got)
					}
				}
			}
			fill(1<<16, 1, 16, "old")
			h.CollectMajor()
			check("the first")
			if n := h.MemoryStats().GapMajors; n != 1 {
				t.Fatalf("gaps are filled after %d major collections, want 1", n)
			}
			lines, blocks := h.occupiedLineBytes, h.HoleSummary()
			shared := 0
			for i := range 8 {
				before := len(kept)
				fill(1<<13, 1, 32, fmt.Sprintf("new%d_", i))
				if len(kept) == before {
					t.Fatal("nothing was kept: an address was given out twice")
				}
				if major {
					h.CollectMajor()
				} else {
					h.CollectMinor()
				}
				check(fmt.Sprintf("round %d", i))
			}
			byLine := map[uintptr]string{}
			for ref, s := range kept {
				line := h.cage.addrOf(ref) / LineSize
				if other, ok := byLine[line]; ok && other[:3] != s[:3] {
					shared++
				}
				byLine[line] = s
			}
			if shared == 0 {
				t.Error("no line has an object kept by the first collection and one made after")
			}
			now := h.HoleSummary()
			if used, was := now.RecyclableBlocks+now.FullBlocks, blocks.RecyclableBlocks+blocks.FullBlocks; used > was {
				t.Errorf("%d blocks are in use, %d before what fits their gaps", used, was)
			}
			t.Logf("%d KB of lines in use, %d before; %d lines shared", h.occupiedLineBytes>>10, lines>>10, shared)
		})
	}
}

// TestHolesOfTheBlock: the holes that are left of the block allocated in when
// a collection comes are not a later block's. Every second line of a block is
// kept, one of the holes between is allocated in, and all of them are kept by
// then: no hole is left in the heap, and what is made after lies in none.
func TestHolesOfTheBlock(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Poison: true, VerifyHeap: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	sc := h.OpenHandleScope()
	defer h.CloseHandleScope(sc)
	line := string(make([]byte, LineSize-StringHdrSize))
	var block []Ref
	for i := range MaxBlockPayload / LineSize {
		ref, err := h.AllocFlatASCIIString(line)
		if err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			h.PinRef(ref)
		}
		block = append(block, ref)
	}
	h.CollectMajor()
	for range 2 {
		if _, err := h.AllocFlatASCIIString("in a hole"); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.holes) == 0 {
		t.Fatal("no hole is left of the block: the test shows nothing")
	}
	// A block of its own, whole, is what is left to allocate in.
	h.recyclableBlocks = h.recyclableBlocks[:0]
	h.curBlock = nil
	h.cursor, h.limit, h.blockEnd, h.cursorAtReconcile = 0, 0, 0, 0
	first, last := block[0], block[len(block)-1]
	for range 2 * MaxBlockPayload / LineSize {
		ref, err := h.AllocFlatASCIIString(line)
		if err != nil {
			t.Fatal(err)
		}
		if ref >= first && ref <= last {
			t.Fatalf("%#x was allocated in a hole of the block %#x..%#x, which a collection had taken", ref, first, last)
		}
	}
}

// TestGapsDenseBlocks: an allocation does not look through all of a heap whose
// blocks have no gap, and those it leaves are looked at by the ones after.
func TestGapsDenseBlocks(t *testing.T) {
	t.Parallel()
	h := gapsHeap(t)
	sc := h.OpenHandleScope()
	defer h.CloseHandleScope(sc)
	const blocks = 100
	for range blocks * MaxBlockPayload / 32 {
		ref, err := h.AllocFlatASCIIString("0123456789")
		if err != nil {
			t.Fatal(err)
		}
		h.PinRef(ref)
	}
	h.CollectMajor()
	was := len(h.recyclableBlocks)
	if was < blocks {
		t.Fatalf("%d blocks to fill, want %d", was, blocks)
	}
	for i := range 3 {
		if err := h.refillBump(32); err != nil {
			t.Fatal(err)
		}
		if looked, want := was-len(h.recyclableBlocks), gapLooks*(i+1); looked != want {
			t.Fatalf("%d allocations have looked at %d blocks, want %d", i+1, looked, want)
		}
	}
}

// TestGapsLargerObjects: an object larger than the least gap is not allocated
// in one, and does not have those it passes by lost to smaller ones.
func TestGapsLargerObjects(t *testing.T) {
	t.Parallel()
	h := gapsHeap(t)
	sc := h.OpenHandleScope()
	defer h.CloseHandleScope(sc)
	small, large := "small789", string(make([]byte, 3*gapMin))
	for i := range 1 << 16 {
		ref, err := h.AllocFlatASCIIString(small)
		if err != nil {
			t.Fatal(err)
		}
		if i%16 == 0 {
			h.PinRef(ref)
		}
	}
	h.CollectMajor()
	was := h.HoleSummary()
	for i := range 1 << 13 {
		for _, s := range []string{small, large} {
			if i%64 != 0 && s == large {
				continue
			}
			if _, err := h.AllocFlatASCIIString(s); err != nil {
				t.Fatal(err)
			}
		}
	}
	if now := h.HoleSummary(); was.FreeBlocks-now.FreeBlocks > 2 {
		t.Errorf("%d free blocks were taken for what fits the gaps, and a block of larger objects", was.FreeBlocks-now.FreeBlocks)
	}
}

// ownDue is how many bytes in the heap's own lines and large objects, with onGo on
// Go's heap, have a major collection be due.
func (h *Heap) ownDue(onGo uint64) uint64 {
	return uint64(sort.Search(1<<30, func(n int) bool { return h.dueAt(uint64(n), onGo) }))
}

// TestMajorGoesByWhatDied: with nothing on Go's heap a major collection is due when as
// much is dead as the last left in use, as much of the growth taken to die as before
// that one, and at three times what it left at the latest.
func TestMajorGoesByWhatDied(t *testing.T) {
	t.Parallel()
	const mb = 1 << 20
	h := gapsHeap(t)
	h.gapped = false
	h.lastMajorLiveBytes = 20 * mb
	for _, tc := range []struct {
		name            string
		last, was, left uint64
		want            uint64
	}{
		{"all of the growth died", 20 * mb, 40 * mb, 20 * mb, 40 * mb},
		{"three quarters of it", 20 * mb, 40 * mb, 25 * mb, 20*mb + 20*mb + 20*mb/3},
		{"half of it", 20 * mb, 40 * mb, 30 * mb, 60 * mb},
		{"a tenth of it", 20 * mb, 40 * mb, 38 * mb, 60 * mb},
		{"none of it", 20 * mb, 40 * mb, 40 * mb, 60 * mb},
		{"more than it, of what was old", 20 * mb, 40 * mb, 10 * mb, 40 * mb},
	} {
		h.keptOf = 0
		h.noteDied(tc.was, tc.last, tc.left)
		h.lastMajorOwn, h.lastMajorOnGo = 20*mb, 0
		if got := h.ownDue(0); got < tc.want-1024 || got > tc.want+1024 {
			t.Errorf("%s: due at %d bytes in use, want %d", tc.name, got, tc.want)
		}
	}
	h.keptOf = 0.5
	if h.noteDied(20*mb+100, 20*mb, h.inUse()); h.keptOf != 0.5 {
		t.Errorf("a collection after 100 bytes made changed what is expected to live, to %v", h.keptOf)
	}
}

// TestMajorGoesByGosHeap: what the heap has on Go's counts twice in how much it may
// grow by before the next major collection, and once in the least it has to grow by.
func TestMajorGoesByGosHeap(t *testing.T) {
	t.Parallel()
	const mb = 1 << 20
	h := gapsHeap(t)
	h.gapped = false
	for _, tc := range []struct {
		name            string
		own, onGo, live uint64 // what the last left, and what of own was alive
		grows           uint64 // on Go's heap, and nothing else, until it is due
	}{
		{"none there", 20, 0, 20, 20},
		{"as much there", 20, 20, 20, 60},
		{"most there", 5, 40, 5, 85},
		{"holes for the most part", 100, 0, 10, 20},
		{"little of either", 1, 1, 1, 4},
		{"a new heap", 0, 0, 0, 4},
	} {
		h.keptOf = 1
		h.lastMajorOwn, h.lastMajorOnGo, h.lastMajorLiveBytes = tc.own*mb, tc.onGo*mb, tc.live*mb
		got := sort.Search(1<<30, func(n int) bool { return h.dueAt(tc.own*mb, tc.onGo*mb+uint64(n)) })
		if uint64(got) != tc.grows*mb {
			t.Errorf("%s: due after a growth of %d bytes, want %d MB", tc.name, got, tc.grows)
		}
		// Less than was left, of either, is no growth, and what grows beside it counts alone.
		if h.dueAt(0, 0) || h.dueAt(0, tc.onGo*mb+uint64(got)-1) || !h.dueAt(0, tc.onGo*mb+uint64(got)) {
			t.Errorf("%s: that the heap's own memory has shrunk changes when it is due", tc.name)
		}
	}
}

// TestMajorNearTheLimit pins when a major collection is due in a process near
// the limit its host has set for Go's memory: after a quarter's growth, but not
// so soon after the last that a runtime living there does nothing else.
func TestMajorNearTheLimit(t *testing.T) {
	t.Parallel()
	const mb = 1 << 20
	h := gapsHeap(t)
	h.gapped, h.lastMajorOwn, h.lastMajorOnGo, h.lastMajorLiveBytes, h.keptOf = false, 0, 0, 0, 0
	if got := h.ownDue(0); got != 4*mb {
		t.Errorf("a new heap's first is due at %d MB in use, want 4", got/mb)
	}
	h.cfg.MinorTrigger = 4 * mb
	for _, tc := range []struct {
		name  string
		near  bool
		inUse uint64
		ago   time.Duration // since the last one's end, which took a minute
		want  uint64
	}{
		{"far from it", false, 100 * mb, time.Hour, 200 * mb},
		{"near it", true, 100 * mb, time.Hour, 125 * mb},
		{"a small heap", true, 6 * mb, time.Hour, 10 * mb},
		{"near it, the last just over", true, 100 * mb, 0, 200 * mb},
	} {
		h.nearLimit, h.lastMajorOwn, h.lastMajorLiveBytes = tc.near, tc.inUse, tc.inUse
		h.majorTook, h.majorEnd = time.Minute, time.Now().Add(-tc.ago)
		if got := h.ownDue(0); got != tc.want {
			t.Errorf("%s: due at %d MB in use, want %d", tc.name, got/mb, tc.want/mb)
		}
	}
	h.nearLimit = false
}

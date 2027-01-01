package heap

import (
	"math"
	"runtime"
	"testing"
)

// TestKnownIsKept: no value is taken for kept but one that is, nor more of the heap than those
// have: while groups that were found alive are to be broken up yet, or are in part, as their
// values have new numbers, and as a mark was opened in any of these and ends in a later one. In
// the end each that is kept is known.
//
// How much was known is how much the heap may be given before the next cycle of Go's is asked
// for. The values of a group counted once it was found alive, of which one is kept: a host that
// kept one in five had the distance, and so the dropped, go up and up.
func TestKnownIsKept(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	const size, room = 2 << 10, 32 << 10 // of each value, and what the heap has by itself
	stages := []struct {
		what string
		do   func(h *Heap)
	}{
		{"given", func(h *Heap) {}},
		{"its groups found alive", func(h *Heap) {
			h.CycleSeen()
			runtime.GC()
			h.CycleSeen()
			h.SweepDroppedSinceCycle()
		}},
		{"some of them broken up", func(h *Heap) { h.breakSome(h.hostRoots.groups.left / 2) }},
		{"all broken up", func(h *Heap) { h.breakSome(math.MaxInt) }},
		{"each found by itself", func(h *Heap) {
			h.CycleSeen()
			runtime.GC()
			h.CycleSeen()
			h.SweepDroppedSinceCycle()
		}},
	}
	for _, one := range []int{1, 5, groupMost, 0} { // in so many is kept
		for opened := -1; opened < len(stages); opened++ { // after which stage a mark is opened, or none is
			g := newGroupedHost(t)
			h := g.h
			kept := cellList(0)
			for i := range 20 * groupMost {
				s, err := h.AllocFlatASCIIString(string(make([]byte, size)))
				if err != nil {
					t.Fatal(err)
				}
				if c := h.NewHostRoot(StringValue(s)); one != 0 && i%one == 0 {
					kept = append(kept, c)
				}
			}
			is := make(map[*hostRootSlot]bool)
			for _, c := range kept {
				is[h.hostRoots.at(c.slot)] = true
			}
			known := func(what string) (n int) {
				for c := range h.hostRoots.chunks {
					for i := range h.hostRoots.chunks[c].slots {
						if s := &h.hostRoots.chunks[c].slots[i]; s.inUse && !h.hostRoots.isYoung(s) {
							if n++; !is[s] {
								t.Errorf("one in %d kept, a mark opened after stage %d: %s: a value that was dropped is taken for kept", one, opened, what)
								return n
							}
						}
					}
				}
				return n
			}
			for i, s := range stages {
				s.do(h)
				h.noteLook()
				if sure := h.hostRoots.sure; sure > len(kept) {
					t.Errorf("one in %d kept, a mark opened after stage %d: %s: %d values are taken for kept by their weak pointers, want %d at the most", one, opened, s.what, sure, len(kept))
				}
				if known(s.what); i == opened {
					h.collectMinor()
					h.openMark()
					continue // it ends in the next stage
				}
				h.CollectMajor()
				if own, most := h.hostRoots.own, uint64(len(kept))*(size+size/4)+room; own > most {
					t.Errorf("one in %d kept, a mark opened after stage %d: %s: %d KB are taken for kept, want %d at the most", one, opened, s.what, own>>10, most>>10)
				}
			}
			if n := known("in the end"); n != len(kept) {
				t.Errorf("one in %d kept, a mark opened after stage %d: %d values are known to be kept in the end, want %d", one, opened, n, len(kept))
			}
			runtime.KeepAlive(kept)
			h.Close()
		}
	}
}

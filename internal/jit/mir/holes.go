package mir

import (
	"math/bits"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// liveRange is an inclusive span [from, to] of linear positions where a
// cross-block value is live. Values without holes have no entries in
// scanState.ranges (rangeRef.n == 0) and use their interval [start, end].
type liveRange struct{ from, to int32 }

// rangeRef locates a value's live ranges in scanState.ranges.
type rangeRef struct{ off, n int32 }

// buildLiveRanges builds exact multi-range lifetimes (skipping holes) for
// cross-block values when dense liveness has detected holes (live.hasHoles).
// Single-range values keep rangeRef.n == 0 so the scan and coalescer stay on
// their O(1) fast paths.
//
// A value's ranges follow the layout's runs of blocks it is live into or
// made in, each run's last block taken to its end: a range ends at the end
// of the last block of a run, and the next begins at the start of the
// first block after the run's gap that the value is live into. A run that
// begins with the value's definition, after a gap -- a block laid out
// before the definition's that it is live into, round a loop -- joins the
// range before it, the gap included, as does a run past the eighth range,
// the last. The first range begins at the value's interval's start and
// the last ends at its end. So the walk reads each block's live-in and
// made sets alone, and looks at a value only where its run ends or a range
// begins: the values whose holes the dense liveness found (holeMask), each
// with two ranges or more.
func (c *core) buildLiveRanges(live blockSets, rec []useRec, iv []interval, start, end []int, nf int) ([]liveRange, []rangeRef, bool) {
	if !live.hasHoles || live.words == 0 || len(c.order) <= 1 || live.words*len(c.order) > 4096 {
		return nil, nil, false
	}
	nb := len(start)
	words := live.words
	var rref []rangeRef
	var ranges []liveRange
	var defRow valueSet
	var segBuf *[64][8]liveRange
	hasHoles := false

	var segLen [64]uint8
	// gapFrom is, of a value in a gap, the end of the last block of the
	// run before it.
	var gapFrom [64]int32
	var touched [64]int32

	rows := live.rows
	order := c.order
	for j := range words {
		mask := live.holeMask[j]
		if mask == 0 {
			continue
		}
		base := j * 64
		nTouched := 0
		for w := mask; w != 0; w &= w - 1 {
			k := bits.TrailingZeros64(w)
			id := int(live.ids[base+k])
			if id >= nf || iv[id].v == nil {
				mask &^= 1 << k
				continue
			}
			if defRow == nil {
				defRow = c.words(nb)
			}
			segLen[k] = 0
			if d := rec[id].def - 1; d >= 0 {
				if defRow[d] == 0 {
					touched[nTouched] = d
					nTouched++
				}
				defRow[d] |= 1 << k
			}
		}
		if mask == 0 {
			continue
		}
		if rref == nil {
			rref = c.rangeRefs(nf)
			ranges = c.rangesBuf()
			if c.ws != nil {
				segBuf = &c.ws.holeSegs
			} else {
				segBuf = new([64][8]liveRange)
			}
		}

		// prev is the values live into or made in the block before b,
		// whose ID is prevID, and gap those in a gap after a run.
		var prev, gap uint64
		prevID := 0
		for _, b := range order {
			bid := b.ID
			l := (rows[2*bid*words+j] | defRow[bid]) & mask
			if w := prev &^ l; w != 0 {
				// A run ends with the block before b.
				prevEnd := int32(end[prevID])
				for ; w != 0; w &= w - 1 {
					gapFrom[bits.TrailingZeros64(w)] = prevEnd
				}
			}
			if w := rows[2*bid*words+j] & gap; w != 0 {
				// A range begins at b's start.
				bStart := int32(start[bid])
				for ; w != 0; w &= w - 1 {
					k := bits.TrailingZeros64(w)
					s := &segBuf[k]
					switch n := segLen[k]; {
					case n == 0:
						s[0] = liveRange{int32(iv[live.ids[base+k]].start), gapFrom[k]}
						s[1].from = bStart
						segLen[k] = 2
					case n < 8:
						s[n-1].to = gapFrom[k]
						s[n].from = bStart
						segLen[k] = n + 1
					}
				}
			}
			gap = (gap | prev) &^ l
			prev, prevID = l, bid
		}

		for i := range nTouched {
			defRow[touched[i]] = 0
		}

		for w := mask; w != 0; w &= w - 1 {
			k := bits.TrailingZeros64(w)
			n := int(segLen[k])
			if n < 2 {
				continue
			}
			s := segBuf[k][:n]
			id := int(live.ids[base+k])
			s[n-1].to = int32(iv[id].end)
			off := int32(len(ranges))
			ranges = append(ranges, s...)
			rref[id] = rangeRef{off: off, n: int32(n)}
			hasHoles = true
		}
	}
	if !hasHoles {
		return nil, nil, false
	}
	c.keepRangesBuf(ranges)
	return ranges, rref, true
}

// rangesOf returns v's exact live ranges when v has holes, or nil if v is
// a single contiguous interval [start, end].
func (sc *scanState) rangesOf(id int) []liveRange {
	if sc.rref == nil || id >= len(sc.rref) {
		return nil
	}
	r := sc.rref[id]
	if r.n == 0 {
		return nil
	}
	return sc.ranges[r.off : r.off+r.n]
}

// rangesHold reports whether one of rs, a value's live ranges, holds every
// position from from to to: the value is live, in its location, across the
// whole stretch, with no hole in it.
func rangesHold(rs []liveRange, from, to int) bool {
	for _, r := range rs {
		if int(r.from) <= from && to <= int(r.to) {
			return true
		}
	}
	return false
}

// rangesOverlap reports whether two sorted, disjoint inclusive range lists meet.
func rangesOverlap(a, b []liveRange) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if a[len(a)-1].to < b[0].from || b[len(b)-1].to < a[0].from {
		return false
	}
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i].to < b[j].from:
			i++
		case b[j].to < a[i].from:
			j++
		default:
			return true
		}
	}
	return false
}

// intervalsOverlap reports whether intervals for values ida and idb meet in
// their exact live ranges.
func (sc *scanState) intervalsOverlap(ida, idb int) bool {
	ia, ib := &sc.iv[ida], &sc.iv[idb]
	if ia.start > ib.end || ib.start > ia.end {
		return false
	}
	if !sc.hasHoles {
		return true
	}
	ra := sc.rangesOf(ida)
	rb := sc.rangesOf(idb)
	if ra == nil && rb == nil {
		return true
	}
	var ba, bb [1]liveRange
	if ra == nil {
		ba[0] = liveRange{int32(ia.start), int32(ia.end)}
		ra = ba[:]
	}
	if rb == nil {
		bb[0] = liveRange{int32(ib.start), int32(ib.end)}
		rb = bb[:]
	}
	return rangesOverlap(ra, rb)
}

// inHoleAt reports whether value id is in a live-range hole across a call at
// position last (call position for savingCall, call position - 1 for goesLive).
func (sc *scanState) inHoleAt(id, last int) bool {
	rs := sc.rangesOf(id)
	if rs == nil {
		return false
	}
	p := int32(last)
	for _, r := range rs {
		if r.from > p {
			return true
		}
		if r.to > p {
			return false
		}
	}
	return true
}

// rangeInit returns the end of its first live range, and the starting range
// index (0 if it has holes, -1 otherwise).
func (sc *scanState) rangeInit(it *interval, v *ssa.Value) (end int, cur int32) {
	if rs := sc.rangesOf(v.ID); rs != nil {
		return int(rs[0].to), 0
	}
	return it.end, -1
}

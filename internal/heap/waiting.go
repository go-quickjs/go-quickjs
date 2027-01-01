package heap

import (
	"fmt"
	"math/bits"
	"unsafe"
)

// Pairs of weak tables.
//
// The value of a pair is alive once its key is. So when all else is marked, the tables
// that were met are gone over: the value of each key that lives is marked, with what it
// refers to, which may have keys among it. Two passes do for nearly every program, the
// second of which finds nothing. Where it does find something, the pairs that are left wait
// for their keys (waiting): each is looked at once more, and after that only what is
// marked is looked up.

// weakPasses is how many passes a collection makes at the most before the pairs wait,
// whoever asks for them (markAll does so a few times).
const weakPasses = 8

// waiting is what a collection marks once it has marked the key that goes with it: the
// values of weak tables, and what the runtime gives with Await. It is filled and emptied
// within one collection, or the last step of a mark, where no program runs: no pair is
// written in between, and nothing allocated.
type waiting struct {
	on     bool // a pair whose key is not marked is put here, and looked at no more
	passes int  // that the collection has made
	tables int  // how many of the heap's ephemerons have their pairs here
	left   int  // how many of pairs still wait: what is marked is looked up until none does
	linked int  // how many of pairs first has (ready)
	pairs  []waitingPair
	// first is open-addressed by key, a power of two long: one more than the number of
	// the key's last pair, 0 for none.
	first []uint32

	looked, waited uint64 // WeakPairs
}

type waitingPair struct {
	val  Value // 0 once it was visited
	key  Ref
	next uint32 // as in first, the key's pair before this one
}

// slot is where key is in first, or would be.
func (w *waiting) slot(key Ref) uint32 {
	mask := uint32(len(w.first) - 1)
	i := uint32(key) * 0x9E3779B9
	for i = (i ^ i>>16) & mask; ; i = (i + 1) & mask {
		if n := w.first[i]; n == 0 || w.pairs[n-1].key == key {
			return i
		}
	}
}

// add has val wait for key.
func (w *waiting) add(key Ref, val Value) {
	w.pairs = append(w.pairs, waitingPair{val: val, key: key})
	w.left++
}

// ready puts what was added since into first, before what is marked is looked up.
func (w *waiting) ready() {
	if n := len(w.pairs); n > len(w.first)/2 {
		w.first, w.linked = make([]uint32, max(64, 2<<bits.Len(uint(n-1)))), 0
	}
	for ; w.linked < len(w.pairs); w.linked++ {
		p := &w.pairs[w.linked]
		at := &w.first[w.slot(p.key)]
		p.next, *at = *at, uint32(w.linked+1)
	}
}

// wake visits what waits for ref, which is marked now.
func (w *waiting) wake(ref Ref, v *Visitor) {
	for n := w.first[w.slot(ref)]; n != 0; {
		p := &w.pairs[n-1]
		n = p.next
		if val := p.val; val != 0 {
			p.val = 0
			w.left--
			v.VisitValue(val)
		}
	}
}

// Await visits val, a reference or a record, once the major collection under way has
// marked key, which it may have by now, and at once where there is no key.
func (v *Visitor) Await(key Ref, val Value) {
	if key == RefNull || v.h.IsLive(key) {
		v.VisitValue(val)
		return
	}
	v.h.waiting.on = true
	v.h.waiting.add(key, val)
}

// WeakPairs is how many pairs of weak tables the collections, and what checks them, have
// looked at so far, each as often as it was, and how many waited for their key to be
// marked, with what Await was given.
func (h *Heap) WeakPairs() (looked, waited uint64) { return h.waiting.looked, h.waiting.waited }

// endWait is the end of what waits, whose keys are dead, or are asked for again by
// another collection. What it took on Go's heap goes too, if that is much.
func (h *Heap) endWait() {
	w := &h.waiting
	w.waited += uint64(len(w.pairs))
	w.on, w.passes, w.tables, w.left, w.linked = false, 0, 0, 0, 0
	if cap(w.pairs) > 1<<10 {
		w.pairs, w.first = nil, nil
	} else if len(w.pairs) != 0 {
		w.pairs = w.pairs[:0]
		clear(w.first)
	}
}

// pairsDone ends the marking of the pairs of weak tables, the heap's ephemerons and
// more, and in a heap that is checked fails where a key is marked and its value is not.
// That neither is lost goes by the order in which things are marked: a key that is
// marked while pairs wait passes the worklist after that, whatever it is and whoever
// visits it.
func (h *Heap) pairsDone(v *Visitor, more []Ref) {
	h.endWait()
	if !h.lists() && !h.cfg.VerifyMinor {
		return
	}
	isLive := h.IsLive
	if v.isMajor {
		isLive = h.isLiveMajor
	}
	for _, tables := range [...][]Ref{h.ephemerons, more} {
		for _, tbl := range tables {
			h.eachPair(tbl, func(key, val Ref) {
				if isLive(key) && !isLive(val) {
					panic(fmt.Sprintf("heap: the weak table %s has the key %s, which is marked, and its value %s, which is not",
						h.nameObject(tbl), h.nameObject(key), h.nameObject(val)))
				}
			})
		}
	}
	Ran.WeakPairs.Add(1)
}

// eachPair gives f the pairs of tbl whose key and value are both references.
func (h *Heap) eachPair(tbl Ref, f func(key, val Ref)) {
	base, n := unsafe.Add(h.cage.ptrAt(tbl), ValueArrayHdrSize), uintptr(h.ValueArrayHeader(tbl).InitLen&^1)
	h.waiting.looked += uint64(n / 2)
	for i := uintptr(0); i < n; i += 2 {
		key, val := *(*Value)(unsafe.Add(base, i*ValueSize)), *(*Value)(unsafe.Add(base, (i+1)*ValueSize))
		if key.IsHeapRef() && val.IsHeapRef() {
			f(key.Ref(), val.Ref())
		}
	}
}

// processEphemerons marks the values of the weak tables' live keys, and all that those
// lead to. remEphemerons are old tables that were written since the last collection, of
// which a minor one is told.
func (h *Heap) processEphemerons(v *Visitor, remEphemerons []Ref) {
	w := &h.waiting
	for n := 1; !w.on; n++ {
		if w.passes++; n > 2 || w.passes > weakPasses {
			w.on = true
			break
		}
		found := false
		for _, tbl := range h.ephemerons {
			found = h.scanWeak(tbl, v) || found
		}
		for _, tbl := range remEphemerons {
			found = h.scanWritten(tbl, v) || found
		}
		if !found && len(h.worklist)+len(h.recordWorklist) == 0 {
			return
		}
		h.drainWorklist(v)
	}
	for _, tbl := range remEphemerons {
		h.scanWritten(tbl, v)
	}
	for {
		// A table that is met from here on has its pairs looked at once.
		for ; w.tables < len(h.ephemerons); w.tables++ {
			h.scanWeak(h.ephemerons[w.tables], v)
		}
		if len(h.worklist)+len(h.recordWorklist) == 0 {
			return
		}
		h.drainWorklist(v)
	}
}

// drainWaiting is drainMarks for as long as a pair waits. What is marked is looked up as
// it passes the worklist: visit lists whatever may be a key, where drainWorklistFast
// leaves out an array that has nothing to scan. Once as many were as there are pairs, it
// costs no more to mark the rest as ever and then to ask for the key of each pair.
func (h *Heap) drainWaiting(v *Visitor) {
	w := &h.waiting
	w.ready()
	isLive := h.IsLive
	if v.isMajor {
		isLive = h.isLiveMajor
	}
	for w.left != 0 && len(h.worklist)+len(h.recordWorklist) != 0 {
		for most := max(len(w.pairs), 64); most != 0 && w.left != 0; most-- {
			n := len(h.worklist) - 1
			if n < 0 {
				if len(h.recordWorklist) == 0 {
					return
				}
				h.drainRecordWorklist(v)
				continue
			}
			ref := h.worklist[n]
			h.worklist = h.worklist[:n]
			w.wake(ref, v)
			h.scan(ref, v)
		}
		h.drainAll(v)
		for i := range w.pairs {
			if p := &w.pairs[i]; p.val != 0 && isLive(p.key) {
				w.wake(p.key, v)
			}
		}
	}
}

// scanWeak looks at every pair of tbl, or, in the last step of a mark, at those that are
// not settled, and reports whether it visited a value.
func (h *Heap) scanWeak(tbl Ref, v *Visitor) bool {
	if h.steps.on && v.isMajor {
		return h.scanPairs(tbl, v, 0, ^uint32(0))
	}
	return h.scanEphemeronAllPairs(tbl, v)
}

// scanWritten is scanWeak for the pairs of tbl, which is old, that were written since
// the last collection, as far as its cards say.
func (h *Heap) scanWritten(tbl Ref, v *Visitor) bool {
	if h.Header(tbl).IsCarded() {
		return h.scanEphemeronDirtyCards(tbl, v)
	}
	return h.scanEphemeronAllPairs(tbl, v)
}

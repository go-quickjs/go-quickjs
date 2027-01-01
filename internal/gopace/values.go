package gopace

import (
	"sync"
	"sync/atomic"
)

// Values is what the hosts of many heaps have been given. A value's cell, its slot and its
// weak pointer lie on Go's heap, which all of them share: so what is given counts for the
// next cycle whoever gives it, and there is one distance to that for all. Each heap tells of
// its part once it has given so much (Tell), not at each value.
//
// What a heap has given and not told of when a mark begins counts for the next cycle, which
// so comes early by that, less than one step of each heap's. Nothing is left out: what was
// told of before a mark began that mark has seen.
type Values struct {
	_        [0]func() // no equality function: nobody compares two
	mu       sync.Mutex
	given    given  // ever, by heaps that are gone too
	began    given  // what that was as the last mark that is known of began, or a little less,
	before   given  // and as last told of while Go did not mark,
	cycles   uint64 // which had ended so many cycles then
	held     ValuesHeld
	reckoned uint64 // the bytes there were since began as the distance was last reckoned, 0 for none
	distance uint64 // and that distance, 0 with GOGC=off
}

// AllValues is the process's.
var AllValues Values

type given struct{ values, bytes uint64 }

// ValuesHeld is what a heap's values, or all heaps', take now.
type ValuesHeld struct {
	Kept    uint64 // of Go's heap, those that are known to be kept,
	Unknown uint64 // and the others, with the room between them
	Objects uint64 // what those others name in the engine's heaps, at the least to speak of
	Own     uint64 // what the heaps have alive that is known not to be by the host's values alone
}

func (v *ValuesHeld) add(o ValuesHeld) {
	v.Kept += o.Kept
	v.Unknown += o.Unknown
	v.Objects += o.Objects
	v.Own += o.Own
}

func (v *ValuesHeld) take(o ValuesHeld) {
	v.Kept -= o.Kept
	v.Unknown -= o.Unknown
	v.Objects -= o.Objects
	v.Own -= o.Own
}

// valuesShare is a heap's part of a Values, whose lock is held for it.
type valuesShare struct {
	of   atomic.Pointer[Values] // once it has told of any
	held ValuesHeld
	gave uint64 // how many values it has told of since a cycle was last known to have ended
	in   uint64 // (Gave), which was the one of this number
	gone bool
}

// Tell brings h's part up to date: it has given so many values more, of so many bytes with
// what was allocated with them, and holds held. marks is whether Go's collector marks, if it
// can be known. A cycle that has ended since any heap last told of values while none marked
// had its whole mark after that. So that this is right for what the others tell as well, the
// collector is asked here, with the lock held, and for its marks first: a mark that begins
// and ends between the two has the values count once more, and none is left out.
func (v *Values) Tell(h *Heap, values, bytes uint64, held ValuesHeld, marks func() bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	s := &h.values
	if s.gone {
		return
	}
	s.of.Store(v)
	v.held.take(s.held)
	v.held.add(held)
	s.held = held
	v.given.values += values
	v.given.bytes += bytes
	if marks == nil || !marks() {
		if n := Cycles(); n > v.cycles {
			v.cycles, v.reckoned = n, 0
			if v.before.bytes > v.began.bytes {
				v.began = v.before
			}
		}
		v.before = v.given
	}
	if s.in != v.cycles {
		s.in, s.gave = v.cycles, 0
	}
	s.gave += values
}

// Since is how many bytes have been given since the last mark began, and whether the
// distance is to be reckoned: there are least of them at the least and so many values, and
// again more than the last time. Of many heaps that come by at once one is told so.
func (v *Values) Since(least, values, again uint64) (n uint64, reckon bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	n = v.given.bytes - v.began.bytes
	if v.given.values-v.began.values < values || n < least || v.reckoned != 0 && n-min(n, v.reckoned) < again {
		return n, false
	}
	v.reckoned = n
	return n, true
}

// Held is what the values of all heaps take.
func (v *Values) Held() ValuesHeld {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.held
}

// Gave is how many values h has told of since a cycle was last known to have ended.
func (v *Values) Gave(h *Heap) uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	if s := &h.values; s.in == v.cycles {
		return s.gave
	}
	return 0
}

// SetDistance notes the distance as it was reckoned.
func (v *Values) SetDistance(n uint64) {
	v.mu.Lock()
	v.distance = n
	v.mu.Unlock()
}

// Distance is SetDistance's last.
func (v *Values) Distance() uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.distance
}

// Ask has ask called, which asks for a cycle, where so much as distance has been given since
// the last mark began, and reports whether it did. What is given from then on counts for the
// next: that is noted first, so that of many heaps that come by at once one asks. Where ask
// reports false, as one is under way, all counts as before.
func (v *Values) Ask(distance uint64, ask func() bool) bool {
	v.mu.Lock()
	was, now := v.began, v.given
	if now.bytes-was.bytes < distance {
		v.mu.Unlock()
		return false
	}
	reckoned, cycles := v.reckoned, v.cycles
	v.began, v.reckoned = now, 0
	v.mu.Unlock()
	if ask() {
		return true
	}
	v.mu.Lock()
	if v.began == now && v.cycles == cycles { // else a mark has seen what there was
		v.began, v.reckoned = was, reckoned
	}
	v.mu.Unlock()
	return false
}

// Began is how many values had been given as the last mark that is known of began.
func (v *Values) Began() uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.began.values
}

// leave takes back what a heap that is gone holds. What it has given stays, which is garbage
// on Go's heap now.
func (s *valuesShare) leave() {
	v := s.of.Load()
	if v == nil {
		return // it has told of nothing, and tells of nothing more: it is closed, or dropped
	}
	v.mu.Lock()
	v.held.take(s.held)
	s.held, s.gone = ValuesHeld{}, true
	v.mu.Unlock()
}

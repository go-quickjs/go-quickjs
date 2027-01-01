package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// An empty array literal learns the length its arrays grow to, so repeated
// results need not allocate every buffer on the way there.
//
// How room is learned. Each time a site runs, it looks at the array it made
// the time before, by then as long as it is going to get if it was a result,
// and the room is the smaller of that length and the one before it. Two
// samples must agree, so one long result among short ones sizes nothing: an
// occasional large array must not size every small one, and what room a hint
// gives is memory a short result would waste. Nothing below arrayRoomLeast
// is worth learning, and an array past arrayRoomLimit counts as no length at
// all, which is ordinary growth: a hint it had outgrown would only change the
// capacities it passes through. A short result drops the room at once and
// pauses sampling for 31 executions, which keeps the common small literal off
// this path; a probe that grows resumes samples in a row.
//
// What it costs to hold. A site's sample is a whole result, so it is strong
// only until the next literal or until a collection has run
// (arraySamplesLetGo), and weak after that: a long render can still teach its
// final length without keeping its result alive. At a turn's end only the
// counts remain. Sampling starts on the second execution: an array made by
// code loaded only once must not keep that load's object graph until a
// sweep.
//
// Where it lives. A site's state is on the closureCode: a template's closures
// in one realm of one runtime. Nothing is on the bytecode.Function, which
// runtimes share, and a metered runtime makes its arrays as ever, since room
// is memory it has not been told of.

const (
	// arrayRoomLeast is the shortest length a site learns.
	arrayRoomLeast = 256
	// arrayRoomLimit is the longest.
	arrayRoomLimit = 65536
	// arrayRoomPause is how many executions a short result skips.
	arrayRoomPause = 31
)

// arrayRoom is an empty literal's site.
type arrayRoom struct {
	// sample is the array the site last made, while it is held strongly,
	// and weak what is left of it after a collection (swept by
	// sweepWeakCollections): at most one is set.
	sample Object
	weak   Object
	// room is the capacity the site's next array is made with, 0 for
	// ordinary growth; previous is the last length seen.
	room, previous int
	// listed says the site is in Runtime.arraySamples, once at most.
	listed bool
	// wait is how many executions are left to skip before the next sample.
	wait uint8
	// pc is the literal's instruction, which names the site to native code:
	// the site's ordinal does not, and an inlined callee has its own.
	pc int32
	// confirmed is the room as the last turn's end confirmed it: what a
	// result came to, not what a callback's growing array had reached.
	// Native code's literal takes only that room (jitLiteralArraySource).
	confirmed int32
	// shapeID caches the ClassArray root shape's RecordID for native bump
	// allocation in RNewArrayE while wait > 0 and room == 0 (fits in the
	// 4-byte tail padding so arrayRoom stays 40 bytes).
	shapeID uint32
}

// arrayObserve notes a's length as s's latest sample.
func arrayObserve[_ any](r *Runtime, s *arrayRoom, a Object) {
	n := len(r.objElems(a))
	if n > arrayRoomLimit {
		n = 0
	}
	if n < arrayRoomLeast {
		s.room, s.previous, s.wait = 0, 0, arrayRoomPause
		return
	}
	s.room = min(n, s.previous)
	s.previous = n
}

// arrayConfirm notes a's length as s's latest sample at a turn's end,
// where it is what a result came to, the room that confirms
// (arrayRoom's confirmed). It is no generic function, which the layout
// lock does not hold among the others.
func arrayConfirm(r *Runtime, s *arrayRoom, a Object) {
	arrayObserve[struct{}](r, s, a)
	s.confirmed = int32(s.room)
}

// arraySamplesLetGo is clearReturnedFrames' release of what a turn kept: the
// last for...in's cursor, and the sites' samples. In a turn, which is a
// collection having run, a sample goes weak; at a turn's end it is read once
// more, as the result it now is, and let go.
//
//go:noinline
func arraySamplesLetGo[_ any](r *Runtime) {
	forInLetGo[struct{}](r)
	keep := r.arraySamples[:0]
	for _, s := range r.arraySamples {
		if r.frameDepth != 0 {
			if s.sample != 0 {
				// A sample may disappear before the next literal. Give
				// unused room back now, even if its final length is lost.
				if n := len(r.objElems(s.sample)); n < s.room {
					s.room = n
					if n < arrayRoomLeast {
						s.room = 0
					}
				}
				s.weak = s.sample
				s.sample = 0
			}
			if s.weak != 0 {
				keep = append(keep, s)
				continue
			}
		} else {
			a := s.sample
			if a == 0 {
				a = s.weak
			}
			if a != 0 {
				arrayConfirm(r, s, a)
			}
		}
		s.sample, s.weak, s.listed = 0, 0, false
	}
	clear(r.arraySamples[len(keep):])
	r.arraySamples = keep
	jitLiteralArraysLetGo[struct{}](r)
}

// arrayEmptyNode is an empty literal, as regNewArrayE makes it: its site's
// index in closureCode.arrays, the register compiler's count of them, and
// its instruction.
type arrayEmptyNode[_ any] struct {
	site int
	pc   int32
}

// arraySites is cl's empty array literals' sites, nil where none has
// run.
func (cl *closureCode) arraySites() []*arrayRoom {
	if cl.arrays == nil {
		return nil
	}
	return *cl.arrays
}

// arraySiteNew makes cl's site, on the first execution of its literal, the
// one that takes no sample.
func arraySiteNew[_ any](cl *closureCode, site int, pc int32) *arrayRoom {
	if cl.arrays == nil {
		cl.arrays = new([]*arrayRoom)
	}
	as := cl.arrays
	for len(*as) <= site {
		*as = append(*as, nil)
	}
	s := &arrayRoom{wait: 1, pc: pc}
	(*as)[site] = s
	return s
}

// noteLayout keeps the number of sh, the layout of an array the site of cc has just
// made, for the site's next ones, if objects share it.
func (s *arrayRoom) noteLayout(r *Runtime, cc *closureCode, sh *shape) {
	if sh = sharedLayout(sh); sh != nil && sh.recordID != 0 && sh.recordID != s.shapeID {
		r.heap.NamesLayout(heap.RecordTemplate, cc.recordID, sh.recordID)
		s.shapeID = sh.recordID
	}
}

// make is the node: the array, with the site's room, and the sample taken
// and the last one looked at where the site is sampling.
func (n *arrayEmptyNode[_]) make(r *Runtime, cc *closureCode) Value {
	if r.meter != nil {
		return Obj(r.newArrayFrom(nil))
	}
	var s *arrayRoom
	if as := cc.arrays; as != nil && n.site < len(*as) {
		s = (*as)[n.site]
	}
	if s == nil {
		s = arraySiteNew[struct{}](cc, n.site, n.pc)
	}
	track := s.wait == 0
	if track {
		previous := s.sample
		if previous == 0 {
			previous = s.weak
			s.weak = 0
		}
		if previous != 0 {
			arrayObserve[struct{}](r, s, previous)
			if s.wait != 0 {
				s.sample = 0
				track = false
			}
		}
	} else {
		s.wait--
	}
	var a Object
	if s.room == 0 {
		a = r.newObj(r.proto.array, ClassArray)
		if a != 0 {
			s.noteLayout(r, cc, r.objShape(a))
		}
	} else {
		a = r.newArrRoom(r.proto.array, s.room)
	}
	if track {
		if !s.listed {
			r.arraySamples = append(r.arraySamples, s)
			s.listed = true
		}
		s.sample = a
	}
	return Obj(a)
}

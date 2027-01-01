package gopace

import (
	"runtime"
	"testing"
)

// valuesTold is a Values that a test tells of values of a byte each, for heaps of its own.
type valuesTold struct {
	t     *testing.T
	v     Values
	ended uint64 // how many cycles the test has had run
	from  uint64 // and how many had ended before
}

func newValuesTold(t *testing.T) *valuesTold {
	s := &valuesTold{t: t, from: Cycles()}
	return s
}

func (s *valuesTold) heap() *Heap {
	h := NewHeap()
	s.t.Cleanup(h.Close)
	return h
}

func (s *valuesTold) tell(h *Heap, n uint64, marks bool) {
	s.v.Tell(h, n, n, ValuesHeld{}, func() bool { return marks })
}

// ask asks for a cycle, which another that is under way may keep from being had.
func (s *valuesTold) ask(had bool) {
	s.t.Helper()
	if s.v.Ask(0, func() bool { return had }) != had {
		s.t.Errorf("whether a cycle was had is not told, want %t", had)
	}
}

func (s *valuesTold) cycle() {
	runtime.GC()
	s.ended++
}

// own reports whether Go had a cycle of its own, by which nothing here is as it should be.
func (s *valuesTold) own() bool { return Cycles() != s.from+s.ended }

// since has so many values count for the next cycle.
func (s *valuesTold) since(what string, want uint64) {
	s.t.Helper()
	if n, _ := s.v.Since(0, 0, 0); n != want && !s.own() {
		s.t.Errorf("%s: %d values count for the next cycle, want %d", what, n, want)
	}
}

// TestValuesCountFromTheLastMark: what any heap has told of before one of Go's marks began is
// done with by that, and everything else counts for the next: what is told of while it marks,
// and after, and what a heap had been given before and tells of later. None is left out
// whatever comes between, and one counts twice at the most, where a whole mark goes by as it is
// told of.
func TestValuesCountFromTheLastMark(t *testing.T) {
	// Serial: forces collections (runtime.GC), and counts them.
	for range 20 {
		s := newValuesTold(t)
		a, b := s.heap(), s.heap()
		s.tell(a, 100, false)
		s.tell(b, 50, false)
		s.since("before any cycle", 150)
		s.cycle()
		s.tell(a, 10, false)
		s.since("what was told of after the first", 10)
		s.tell(b, 20, true)
		s.since("and in the mark of the second", 30)
		s.cycle()
		s.tell(a, 5, false)
		s.since("and after it", 25)
		if n := s.v.Gave(a); n != 5 && !s.own() {
			t.Errorf("one heap has given %d since the second, want 5", n)
		}
		if n := s.v.Gave(b); n != 0 && !s.own() {
			t.Errorf("the other has given %d since, want 0", n)
		}

		// The third runs from its beginning to its end as a heap asks whether Go marks.
		s.v.Tell(b, 7, 7, ValuesHeld{}, func() bool { s.cycle(); return false })
		s.since("what was told of as the third went by", 7)
		s.cycle()
		s.tell(a, 1, false)
		s.since("and once the fourth has ended", 1)

		s.tell(a, 40, false)
		s.ask(false)
		s.since("as a cycle is asked for that is not had", 41)
		s.v.Ask(42, func() bool { t.Error("a cycle is asked for after 41 values, want it after 42"); return true })
		s.ask(true)
		s.since("as a cycle is asked for", 0)
		s.tell(b, 30, false)
		s.since("until it marks", 30)
		s.cycle()
		s.tell(a, 2, false)
		s.since("and once it has", 2)
		if !s.own() {
			return
		}
	}
	t.Error("Go's collector had cycles of its own in each of 20 tries")
}

// TestOneAsksForAll: of the heaps that come to the distance at the same time one asks for a
// cycle, whatever lies between what it is told and what it does; and one that has none, for
// another is under way, leaves all that was given to count, but for what a mark has seen that
// has ended meanwhile.
func TestOneAsksForAll(t *testing.T) {
	// Serial: forces collections (runtime.GC), and counts them.
	for range 20 {
		s := newValuesTold(t)
		a, b := s.heap(), s.heap()
		s.tell(a, 100, false)
		asked := 0
		s.v.Ask(100, func() bool {
			asked++
			s.tell(b, 50, false)
			s.v.Ask(100, func() bool { asked++; return true })
			return true
		})
		if asked != 1 && !s.own() {
			t.Errorf("%d cycles were asked for, want 1", asked)
		}
		s.since("what was given as one was asked for", 50)
		s.v.Ask(50, func() bool {
			s.cycle()
			s.tell(b, 20, false)
			return false
		})
		s.since("what was given since a mark that ended as one was refused", 20)
		if !s.own() {
			return
		}
	}
	t.Error("Go's collector had cycles of its own in each of 20 tries")
}

// TestDistanceIsReckonedOnce: of the heaps that come to the floor of the distance one is to
// reckon it, which reads Go's figures, and another once so much more has been given.
func TestDistanceIsReckonedOnce(t *testing.T) {
	// Serial: forces collections (runtime.GC), and counts them.
	for range 20 {
		s := newValuesTold(t)
		h := s.heap()
		asks := func(n uint64, want bool) {
			t.Helper()
			s.tell(h, n, false)
			for range 3 {
				if _, got := s.v.Since(1000, 500, 100); got != want && !s.own() {
					t.Errorf("after %d more the distance is to be reckoned: %t, want %t", n, got, want)
				}
				want = false
			}
		}
		asks(999, false)
		asks(1, true)
		asks(99, false)
		asks(1, true)
		asks(250, true)
		s.cycle()
		asks(500, false)
		asks(500, true)
		s.ask(true)
		asks(999, false)
		asks(1, true)
		s.v.Tell(h, 0, 5000, ValuesHeld{}, nil)
		s.ask(true)
		s.v.Tell(h, 499, 5000, ValuesHeld{}, nil)
		if _, got := s.v.Since(1000, 500, 100); got && !s.own() {
			t.Error("the distance is to be reckoned for 499 values, want 500 at the least")
		}
		if !s.own() {
			return
		}
	}
	t.Error("Go's collector had cycles of its own in each of 20 tries")
}

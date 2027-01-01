package heap

import (
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/spanclock"
)

// costHeap is a heap of a list of objects that a test makes longer or shorter.
type costHeap struct {
	*Heap
	t    *testing.T
	arrs []Ref
}

func newCostHeap(t *testing.T, steps bool, clock func() time.Duration) *costHeap {
	t.Helper()
	h, err := New(Config{MinorTrigger: 1 << 30, MajorMinBytes: 1 << 30, Steps: StepMode{On: steps}, Hooks: &ReserveHooks{Clock: clock}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	c := &costHeap{Heap: h, t: t}
	h.TraceRoots = func(v *Visitor) {
		for _, r := range c.arrs {
			v.VisitRef(r)
		}
	}
	return c
}

// size has the heap hold n arrays of a thousand objects.
func (c *costHeap) size(n int) {
	c.t.Helper()
	c.arrs = c.arrs[:min(n, len(c.arrs))]
	for len(c.arrs) < n {
		arr, err := c.AllocValueArray(KindValueArray, 1000)
		if err != nil {
			c.t.Fatal(err)
		}
		c.arrs = append(c.arrs, arr)
		for i := range uint32(1000) {
			obj, err := c.AllocObject(0, 4)
			if err != nil {
				c.t.Fatal(err)
			}
			c.ValueArrayHeader(arr).InitLen = i + 1
			c.StoreElem(arr, i, ObjectValue(obj))
		}
	}
}

// collect makes a major collection as the heap makes them, in steps or not, and
// returns what it is thought from then on that one takes.
func (c *costHeap) collect(steps bool) time.Duration {
	c.t.Helper()
	if !steps {
		c.collectMajor()
	} else {
		c.steps.hold = true
		c.collectMinor()
		c.steps.hold = false
		c.openMark()
		for i := 0; c.steps.on; i++ {
			if i == 10000 {
				c.t.Fatal("the mark does not end")
			}
			c.collectMinor()
		}
	}
	return time.Duration(c.turnCost * float64(max(c.lastInUse(), c.occupiedLineBytes)))
}

// TestCostFollowsTheHeap: what a major collection is thought to take follows a
// heap of 2 to 25 MB that grows and shrinks, whether it marks at a stroke or in
// steps, as does stepsWorth's guess (stroke).
func TestCostFollowsTheHeap(t *testing.T) {
	t.Parallel()
	for _, steps := range []bool{false, true} {
		c := newCostHeap(t, steps, nil)
		for _, n := range []int{40, 400, 30, 150} {
			c.size(n)
			var thought, guess, takes time.Duration
			for range 8 { // the machine may have other work
				thought, guess = c.collect(steps), c.stroke()
				takes = time.Hour
				for range 3 {
					start := spanclock.Now()
					c.collectMajor()
					takes = min(takes, spanclock.Now()-start)
				}
				if thought > takes/4 && thought < 8*takes+time.Millisecond && guess > takes/8 && guess < 16*takes+time.Millisecond {
					break
				}
				thought = -thought
			}
			if thought <= 0 {
				t.Errorf("steps %v, %d thousand objects: a collection is thought to take %v and %v, and takes %v", steps, n, -thought, guess, takes)
			}
		}
	}
}

// TestCostsByACoarseClock: with a clock that moves in steps of 15 ms, as Go's own
// may on Windows, no cost is learned as nothing for good, and marks in steps end.
func TestCostsByACoarseClock(t *testing.T) {
	t.Parallel()
	const tick = 15 * time.Millisecond
	for _, steps := range []bool{false, true} {
		// The first collections take no time by it, those of the larger heap one
		// tick each: it moves with what the test says, not with the machine.
		now := time.Duration(0)
		c := newCostHeap(t, steps, func() time.Duration { return now / tick * tick })
		c.size(1)
		for range 5 {
			if got := c.collect(steps); got != 0 {
				t.Fatalf("steps %v: one that took no time is thought to take %v", steps, got)
			}
		}
		c.size(200)
		marks := c.TraceRoots
		c.TraceRoots = func(v *Visitor) {
			if v.IsMajor() {
				now += tick
			}
			marks(v)
		}
		for range 5 {
			c.collect(steps)
		}
		if got := c.collect(steps); got < tick/2 || got > 20*tick {
			t.Errorf("steps %v: one that takes %v or more is thought to take %v", steps, tick, got)
		}
		if got := c.stroke(); got < tick/8 || got > 20*tick {
			t.Errorf("steps %v: stepsWorth thinks that it takes %v", steps, got)
		}
	}
}

// TestFirstStepInTheOpeningPause: the pause that a mark is opened in makes the
// first step too where it has time left, and none where it has not.
func TestFirstStepInTheOpeningPause(t *testing.T) {
	t.Parallel()
	for _, late := range []time.Duration{0, time.Second} {
		now := time.Hour // the process has run for long
		c := newCostHeap(t, true, func() time.Duration { now += time.Microsecond; return now })
		c.size(20)
		c.minorOnly() // a mark is opened where nothing is young
		c.steps.began = c.stepNow()
		c.openMark()
		now += late
		was := c.steps.stats
		c.firstStep()
		if got := c.steps.stats.Steps - was.Steps; (got != 0) != (late == 0) {
			t.Errorf("%v after the pause began: %d steps", late, got)
		}
		for c.steps.on {
			c.collectMinor()
		}
	}
}

// TestRoundsGoByWhatTheyFind: a mark in steps whose roots take long to read makes
// one round of them where that finds nothing, and not one after another because
// none is short.
func TestRoundsGoByWhatTheyFind(t *testing.T) {
	t.Parallel()
	h, err := New(Config{Steps: StepMode{On: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	reads := 0
	h.TraceRoots = func(v *Visitor) {
		if v.IsMajor() {
			reads++
			time.Sleep(3 * stepShort)
		}
	}
	least := 1 << 30
	for range 10 { // a round may be interrupted for longer than a short one takes
		reads = 0
		h.steps.hold = true
		h.collectMinor()
		h.steps.hold = false
		h.openMark()
		for h.steps.on {
			h.collectMinor()
		}
		// As it is opened, in one round, and in the last step.
		if least = min(least, reads); least <= 3 {
			return
		}
	}
	t.Errorf("the roots were read %d times at the least, want 3", least)
}

// TestDiedBehind: of what came to be old while a mark in steps was open as large a
// part is thought to have died as of what had come before it, but for a quarter of the
// heap, and an eighth of the heap at the least, if as much came.
func TestDiedBehind(t *testing.T) {
	t.Parallel()
	const mb = 1 << 20
	for _, tc := range []struct {
		name                       string
		from, was, last, now, want uint64
	}{
		{"nothing came", 100 * mb, 100 * mb, 50 * mb, 60 * mb, 0},
		{"little came, all of it dead", 100 * mb, 104 * mb, 50 * mb, 54 * mb, 4 * mb},
		{"much came, all of it dead", 100 * mb, 150 * mb, 50 * mb, 100 * mb, 25 * mb},
		{"most of it", 100 * mb, 200 * mb, 50 * mb, 120 * mb, 70 * mb},
		{"half of it", 100 * mb, 150 * mb, 50 * mb, 125 * mb, 125 * mb / 8},
		{"a program that loads", 100 * mb, 150 * mb, 50 * mb, 150 * mb, 150 * mb / 8},
		{"more died than came before", 100 * mb, 150 * mb, 50 * mb, 60 * mb, 35 * mb},
		{"the heap had not grown", 50 * mb, 90 * mb, 60 * mb, 80 * mb, 10 * mb},
		{"more came than is left", 4 * mb, 5 * mb, mb / 8, mb / 4, mb / 4},
		{"nothing is left", 4 * mb, 5 * mb, 0, 0, 0},
	} {
		if got := (&stepMark{from: tc.from}).diedBehind(tc.was, tc.last, tc.now); got != tc.want {
			t.Errorf("%s: %d KB, want %d", tc.name, got>>10, tc.want>>10)
		}
	}
}

// TestOutrunMarksSettle has every mark in steps be outrun by a program with 40 MB
// alive that drops all else it makes, by the heap's own rules for when a collection is
// due: what one counts of what it leaves settles at twice what is alive or less, and
// the heap at nine times (diedBehind).
func TestOutrunMarksSettle(t *testing.T) {
	t.Parallel()
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	const live = 40 << 20
	for _, first := range []uint64{live, 10 * live} {
		h.lastMajorInUse, h.keptOf, h.lastMajorLiveBytes = first, 1, live
		var was uint64
		for range 60 {
			last := h.lastInUse()
			h.lastMajorOwn = last
			from := h.ownDue(0)
			was = from + from/2
			now := live + was - from // what came during the mark is dead, and kept
			behind := (&stepMark{from: from}).diedBehind(was, last, now)
			h.noteDied(was, last, now-behind)
			h.lastMajorInUse = now - behind
		}
		t.Logf("from %d MB: %d counted, %d in use at the most", first>>20, h.lastMajorInUse>>20, was>>20)
		if h.lastMajorInUse > 2*live || was > 9*live {
			t.Errorf("from %d MB: %d are counted and %d in use, want %d and %d at the most", first>>20, h.lastMajorInUse>>20, was>>20, 2*live>>20, 9*live>>20)
		}
	}
}

// TestNoteLeft: an estimate that is more than what is in use has no size wrap round.
// A heap that is checked panics for it.
func TestNoteLeft(t *testing.T) {
	t.Parallel()
	for _, poison := range []bool{false, true} {
		h, err := New(Config{Checks: Checks{Poison: poison}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		if _, err := h.AllocRawArray(1 << 20); err != nil {
			t.Fatal(err)
		}
		in := h.inUse()
		for _, tc := range []struct{ behind, left uint64 }{{0, in}, {in / 4, in - in/4}, {in, 0}} {
			if h.noteLeft(tc.behind); h.lastMajorInUse != tc.left {
				t.Errorf("%d of %d bytes thought dead: %d are left, want %d", tc.behind, in, h.lastMajorInUse, tc.left)
			}
		}
		panicked := func() (p any) {
			defer func() { p = recover() }()
			h.noteLeft(in + 1)
			return nil
		}()
		if (panicked != nil) != poison {
			t.Errorf("poison %v: one byte more thought dead than there is: panic %v", poison, panicked)
		}
		if h.lastMajorInUse != 0 || h.lastMajorOwn != 0 || h.lastMajorOnGo != 0 || h.ownDue(0) != h.cfg.MajorMinBytes {
			t.Errorf("poison %v: then %d are left, %d of its own and %d on Go's heap, and the next is due at %d", poison, h.lastMajorInUse, h.lastMajorOwn, h.lastMajorOnGo, h.ownDue(0))
		}
	}
}

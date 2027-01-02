package heap

import (
	"math"
	"runtime"
	"runtime/metrics"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// asking is a groupedHost whose cycles are counted as they are asked for, and made by the
// test alone.
type asking struct {
	*groupedHost
	v Value // what it is given again and again: nothing is allocated here for that
}

func newAsking(t *testing.T) *asking {
	t.Helper()
	if goMemory {
		t.Skip("the heap lies on Go's, whose collector is paced by it")
	}
	if gopace.Goal(0, 0) > 1<<40 {
		t.Skip("Go's collector is off")
	}
	keepGoOff(t)
	return newAskingOf(t, new(gopace.Values))
}

// keepGoOff keeps Go's collector from cycles of its own while the test runs, of which it would
// have one for each 4 MB with next to nothing alive: by eight times the distance's floor that
// is, which for the distance is as good as dropped.
func keepGoOff(t *testing.T) {
	ballast, other := make([]byte, 8*askLeast), gopace.NewHeap()
	other.MayBeDropped(uint64(len(ballast)))
	t.Cleanup(func() {
		other.Close()
		runtime.KeepAlive(ballast)
	})
	runtime.GC()
}

// goPercent is GOGC, read for itself: two of Go's goals differ by what its last cycle found
// alive as well, where one ends between them.
func goPercent() uint64 {
	s := []metrics.Sample{{Name: "/gc/gogc:percent"}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}

// newAskingOf is one whose values count in v.
func newAskingOf(t *testing.T, v *gopace.Values) *asking {
	t.Helper()
	g := newGroupedHostOf(t, nil, v)
	cell := g.give(1)
	runtime.GC()
	return &asking{g, g.h.hostRoots.at(cell[0].slot).val}
}

// read gives the host the value, as the runtime does (Runtime.newHostRoot).
func (a *asking) read() *RootCell {
	if !a.h.Joins() {
		a.h.AskOften()
	}
	return a.h.NewHostRoot(a.v)
}

// distance is how many bytes of values are due a cycle now.
func (a *asking) distance() uint64 {
	a.h.tellValues()
	dist, _ := a.h.valuesDistance()
	return dist
}

// asked is how many cycles were asked for, once none is under way.
func (a *asking) asked() uint64 {
	for gopace.Collecting() {
		runtime.Gosched()
	}
	return a.h.hostRootGoGCs.Load()
}

// until gives the host values until the next cycle is asked for, most at the most, and
// returns how many that were.
func (a *asking) until(most int, keep func(*RootCell)) int {
	was := a.asked()
	for n := range most {
		if cell := a.read(); keep != nil {
			keep(cell)
		}
		if n%64 == 0 && a.asked() != was {
			return n
		}
	}
	return most
}

// untilItsOwn is until where how many it takes is judged. A cycle that another asks for, as
// for what a test before has left dropped, has what was given before it done with: it begins
// anew then, five times at the most. What a asks for runs none here.
func (a *asking) untilItsOwn(t *testing.T, most int) int {
	t.Helper()
	for range 5 {
		cycles := gopace.Cycles()
		if n := a.until(most, nil); gopace.Cycles() == cycles {
			return n
		}
	}
	t.Fatal("a cycle that was not asked for here came amid each of five rounds")
	return 0
}

// slack is by how many bytes a cycle may be asked for late: the distance is reckoned again
// at each askAgain, as a value begins a group or askEvery is spent.
const slack = askAgain + 2*askEvery + 128*256

// TestValuesAskForACycle: a cycle of Go's is asked for as what the values given since the
// last cost comes to the distance, though nothing is allocated for them in the heap.
func TestValuesAskForACycle(t *testing.T) {
	// Serial: forces collections (runtime.GC), and counts cycles asked for.
	a := newAsking(t)
	a.cycle()
	for round := range 3 {
		dist := a.distance()
		if dist < askLeast || dist > 2*askLeast {
			t.Fatalf("round %d: the distance is %d with next to nothing alive, want %d or little more", round, dist, askLeast)
		}
		n := uint64(a.untilItsOwn(t, 1<<20)) * a.h.hostRoots.weight()
		if n+slack < dist || n > dist+slack {
			t.Errorf("round %d: a cycle was asked for after %d bytes of values, want %d", round, n, dist)
		}
	}
}

// TestValuesOfAMarkCountForTheNext: what was given before a cycle began to mark is done
// with by it, and what came after counts for the next.
func TestValuesOfAMarkCountForTheNext(t *testing.T) {
	// Serial: forces collections (runtime.GC), and counts cycles asked for.
	const n = 20_000
	a := newAsking(t)
	for range 20 {
		a.cycle()
		for range n {
			a.read()
		}
		before, cycles := a.h.hostRoots.made, gopace.Cycles()
		runtime.GC()
		for range n {
			a.read()
		}
		if gopace.Cycles() != cycles+1 {
			continue // Go had one of its own
		}
		a.h.SweepDroppedSinceCycle()
		if from := a.h.values().Began(); from > before || before-from > askEvery/cellBytes+groupMost {
			t.Errorf("values count for the next cycle from number %d on, want %d or a few before", from, before)
		}
		return
	}
	t.Error("Go's collector had a cycle of its own in each of 20 tries")
}

// TestValuesWeighTheirWeakPointers: a value counts for the weak pointers that the host's
// values had of late: where none is kept for a small part of one, where each is for one and
// its part of the group's, and for no more where one was made for many given before.
func TestValuesWeighTheirWeakPointers(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	const n = 20_000
	a := newAsking(t)
	kept := cellList(5 * n)
	weighs := func(what string, least, most uint64) {
		t.Helper()
		a.cycle()
		if w := a.h.hostRoots.weight() - cellBytes; w < least || w > most {
			t.Errorf("%s: a value counts for %d bytes of weak pointers, want %d to %d", what, w, least, most)
		}
	}
	a.cycle()
	for range n {
		a.read()
	}
	weighs("none kept", weakBytes/groupMost, weakBytes/groupMost+1)
	for range 4 {
		for range n {
			kept = append(kept, a.read())
		}
		a.cycle()
	}
	weighs("each kept", weakBytes-weakBytes/16, weakBytes+weakBytes/groupFirst)
	for range 4 * n {
		kept = append(kept, a.read())
	}
	a.cycle() // breaks up the groups after it has looked
	for range n / 4 {
		a.read()
	}
	weighs("many kept and few given since", weakBytes, weakBytes+weakBytes/groupFirst)
	runtime.KeepAlive(kept)
}

// TestKeptValuesPutOffTheNext: values that are known to be kept put off the next cycle to
// twice what they cost, and those not known to be do not, which Go's own goal has for
// alive.
func TestKeptValuesPutOffTheNext(t *testing.T) {
	// Serial: forces collections (runtime.GC), and counts cycles asked for.
	const n = 500_000
	a := newAsking(t)
	kept := cellList(n)
	for range n {
		kept = append(kept, a.h.NewHostRoot(a.v))
	}
	a.h.CycleSeen()
	runtime.GC()
	if live, dist := gopace.Live(), a.distance(); live < n*48 || dist > askLeast+1<<20 {
		t.Errorf("the distance is %d with %d values of which nothing is known, and %d bytes alive on Go's heap; want %d", dist, n, live, askLeast)
	}
	a.h.CycleSeen()
	a.h.SweepDroppedSinceCycle()
	runtime.GC()
	a.h.breakSome(math.MaxInt) // after that has marked
	a.h.CycleSeen()
	a.h.SweepDroppedSinceCycle()
	if single := a.h.hostRoots.groups.single; single < n {
		t.Fatalf("%d values have a weak pointer of their own, want %d", single, n)
	}
	if sure := a.h.hostRoots.sure; sure != 0 {
		t.Errorf("%d values are known to be kept before a cycle has told of each", sure)
	}
	a.cycle()
	want := 2 * uint64(n) * (cellBytes + weakBytes)
	if sure, dist := a.h.hostRoots.sure, a.distance(); sure != n || dist < want {
		t.Errorf("%d values are known to be kept and the distance is %d, want %d and %d", sure, dist, n, want)
	}
	if got := uint64(a.untilItsOwn(t, 1<<22)) * a.h.hostRoots.weight(); got+slack < want || got > want+want/4 {
		t.Errorf("the next cycle is asked for after %d bytes of values, want %d", got, want)
	}
	runtime.KeepAlive(kept)
	kept = nil
	a.cycle()
	a.cycle()
	if sure, dist := a.h.hostRoots.sure, a.distance(); sure > 64 || dist > askLeast+1<<20 {
		t.Errorf("once they are dropped %d are known to be kept and the distance is %d, want 0 and %d", sure, dist, askLeast)
	}
}

// TestDroppedGoBeforeTheNextCycle: where most of the values there were have been found
// dropped, the heap is collected as the next cycle is asked for, and is not where they are
// kept. One that marks in steps has a mark opened, and one that is open goes on.
func TestDroppedGoBeforeTheNextCycle(t *testing.T) {
	// Serial: forces collections (runtime.GC), and counts cycles asked for.
	for _, keeps := range []bool{false, true} {
		a := newAsking(t)
		h := a.h
		kept := cellList(1 << 20)
		keep := func(c *RootCell) {
			if keeps {
				kept = append(kept, c)
			}
		}
		h.CollectMajor()
		majors := h.stats.MajorGCs
		a.until(1<<20, keep)
		a.cycle() // which finds these dropped, or not
		if h.Safepoint(); h.stats.MajorGCs != majors {
			t.Fatal("the heap is collected before the next cycle is due")
		}
		if n := a.until(1<<20, keep); n == 1<<20 {
			t.Fatal("no cycle was asked for")
		}
		h.Safepoint()
		if got := h.stats.MajorGCs != majors; got == keeps {
			t.Errorf("kept=%t: the heap was collected as the next cycle was asked for: %t", keeps, got)
		}
		runtime.KeepAlive(kept)
	}

	// A heap that marks in steps. What one step is enough for may have ended by then.
	a := newAsking(t)
	h := a.h
	h.cfg.Steps = StepMode{On: true, Small: true}
	s, err := h.AllocFlatASCIIString(string(make([]byte, 2*stepsLeast)))
	if err != nil {
		t.Fatal(err)
	}
	h.PinValue(StringValue(s))
	h.CollectMajor()
	drop := func(*RootCell) {}
	a.until(1<<20, drop)
	a.cycle()
	for _, open := range []bool{false, true} {
		if open && !h.steps.on {
			h.CollectMinor()
			h.openMark()
		}
		if h.steps.on != open {
			t.Fatalf("a mark is open %t, want %t", h.steps.on, open)
		}
		majors, steps := h.stats.MajorGCs, h.steps.stats
		if n := a.until(1<<20, drop); n == 1<<20 {
			t.Fatal("no cycle was asked for")
		}
		h.Safepoint()
		now := h.steps.stats
		ended := now.Finished - steps.Finished
		if strokes := h.stats.MajorGCs - majors - ended; strokes != 0 || now.Hurried != steps.Hurried {
			t.Errorf("with a mark open %t: %d collections were made at a stroke, and %d marks ended so", open, strokes, now.Hurried-steps.Hurried)
		}
		if opened := now.Opened - steps.Opened; !open && opened != 1 || open && (opened != 0 || now.Steps == steps.Steps && ended == 0) {
			t.Errorf("with a mark open %t: %d were opened, and %d steps made", open, opened, now.Steps-steps.Steps)
		}
		a.cycle()
	}
}

// TestDistanceGoesByTheHeap: what the script keeps puts off the cycles for the host's values,
// by as much as it is.
func TestDistanceGoesByTheHeap(t *testing.T) {
	// Serial: forces collections (runtime.GC), and goes by Go's goal.
	a := newAsking(t)
	h := a.h
	h.CollectMajor() // knows of the values there are
	const own = 40 << 20
	s, err := h.AllocFlatASCIIString(string(make([]byte, own)))
	if err != nil {
		t.Fatal(err)
	}
	h.PinValue(StringValue(s))
	h.CollectMajor()
	runtime.GC()
	if dist, want := a.distance(), own*goPercent()/100; dist < want || dist > want+want/4 {
		t.Errorf("the distance is %d with %d bytes of the script's own, want %d or little more", dist, own, want)
	}
}

// TestLargeValuesHaveCyclesSooner: where the values a host is given are large, less of what its
// heap keeps puts off the next cycle for them: half, and no less, of values however large. That
// goes by what each leads to, and not by what a script has allocated meanwhile.
func TestLargeValuesHaveCyclesSooner(t *testing.T) {
	// Serial: forces collections (runtime.GC), and goes by Go's goal.
	a := newAsking(t)
	h := a.h
	const own = 128 << 20
	s, err := h.AllocFlatASCIIString(string(make([]byte, own)))
	if err != nil {
		t.Fatal(err)
	}
	h.PinValue(StringValue(s))
	percent := goPercent()
	for _, c := range []struct{ size, want int }{
		{0, own}, {128, own}, {640, own / 4 * 3}, {1024, own / 2}, {8 << 10, own / 2},
	} {
		var given []*RootCell
		for range 1000 {
			v := a.v
			if c.size != 0 {
				s, err := h.AllocFlatASCIIString(string(make([]byte, c.size-int(StringHdrSize))))
				if err != nil {
					t.Fatal(err)
				}
				v = StringValue(s)
			} else if _, err := h.AllocFlatASCIIString(string(make([]byte, 8<<10))); err != nil {
				t.Fatal(err) // which is the script's own garbage
			}
			given = append(given, h.NewHostRoot(v))
		}
		a.cycle()
		h.noteLook()
		h.CollectMajor()
		if dist, want := a.distance(), uint64(c.want)*percent/100; dist < want || dist > want+want/16 {
			t.Errorf("the distance is %d KB where values of %d bytes are given, want %d or little more", dist>>10, c.size, want>>10)
		}
		for _, cell := range given {
			h.ReleaseHostRoot(cell)
		}
	}
}

// TestEndedCyclesAreReadOnce: how many cycles have ended is not read at each safepoint, for
// which it takes a lock of the process's and allocates: not while Go marks and there is to be
// no look, and once where the last look came before its cycle was told of.
func TestEndedCyclesAreReadOnce(t *testing.T) {
	// Serial: counts allocations.
	h := newGroupedHost(t).h
	h.NewHostRoot(Undefined)
	marks := false
	h.GoMarks = func() bool { return marks }
	r := &h.hostRoots
	untold := func(ended uint64) { r.sawCycle, r.lookedAt, r.when.at = ended, gopace.Passed()-1, math.MaxUint64 }
	for range 100 {
		ended, passed := gopace.Cycles(), gopace.Passed()
		untold(ended)
		if !h.CycleWaits() {
			t.Fatal("no cycle waits to be seen")
		}
		h.LookDropped()
		waits := h.CycleWaits()
		if gopace.Cycles() != ended || gopace.Passed() != passed {
			continue // one of Go's own, or one from before was told of only now
		}
		if waits {
			t.Error("a cycle that a look saw before it was told of is asked for again")
		}
		marks = true
		if untold(ended - 1); testing.AllocsPerRun(100, func() { h.LookDropped() }) != 0 {
			t.Error("a safepoint in a mark reads how many cycles have ended")
		}
		return
	}
	t.Error("cycle after cycle")
}

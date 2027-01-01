package heap

import (
	"math"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// groupedHost gives a host small values, which are in groups.
type groupedHost struct {
	t *testing.T
	h *Heap
}

func newGroupedHost(t *testing.T) *groupedHost {
	t.Helper()
	h, err := New(Config{GoGC: func() {}, MajorMinBytes: math.MaxInt64 / 4, Checks: Checks{VerifyHeap: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	return &groupedHost{t, h}
}

func (g *groupedHost) give(n int) (cells []*RootCell) {
	g.t.Helper()
	for range n {
		ref, err := g.h.AllocObject(1, 0)
		if err != nil {
			g.t.Fatal(err)
		}
		cells = append(cells, g.h.NewHostRoot(ObjectValue(ref)))
	}
	return cells
}

// giveLarge gives a value that has a group to itself.
func (g *groupedHost) giveLarge() *RootCell {
	g.t.Helper()
	s, err := g.h.AllocFlatASCIIString(string(make([]byte, groupBytes)))
	if err != nil {
		g.t.Fatal(err)
	}
	return g.h.NewHostRoot(StringValue(s))
}

// cycle is a cycle of Go's, and all that the heap does for it by and by.
func (g *groupedHost) cycle() {
	g.h.CycleSeen()
	runtime.GC()
	g.h.CycleSeen()
	g.h.SweepDroppedSinceCycle()
	g.h.breakSome(math.MaxInt)
}

func (g *groupedHost) left(what string, want int) {
	g.t.Helper()
	if n := g.h.HostRootsLiveCount(); n != want {
		g.t.Errorf("%s: %d values are held, want %d", what, n, want)
	}
	in := g.h.hostRoots.groups.single
	for i := range g.h.hostRoots.groups.list {
		e := &g.h.hostRoots.groups.list[i]
		for j := range e.n {
			if g.h.hostRoots.slotOf(e, j) != nil {
				in++
			}
		}
	}
	if in != want {
		g.t.Errorf("%s: %d values are in groups or have a weak pointer, want %d", what, in, want)
	}
}

// TestGroupsHoldNothingForGood: values given one after another go in one cycle of Go's
// where the host keeps none of them, and in one more where it keeps one in each group. A
// value kept has a weak pointer of its own then.
func TestGroupsHoldNothingForGood(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	const n = 40 * groupMost
	g := newGroupedHost(t)
	g.give(n)
	g.cycle()
	g.left("none kept, after a cycle", 0)
	var kept []*RootCell
	cells := g.give(n)
	for i := 0; i < n; i += groupMost {
		kept = append(kept, cells[i])
	}
	cells = nil
	g.cycle()
	g.cycle()
	g.left("one in each group kept, after two", len(kept))
	if single := g.h.hostRoots.groups.single; single != len(kept) {
		t.Errorf("%d values have a weak pointer of their own, want %d", single, len(kept))
	}
	for i, c := range kept {
		if v, ok := g.h.ReadHostRoot(c); !ok || !v.IsObject() {
			t.Fatalf("the value kept of group %d is gone", i)
		}
	}
	runtime.KeepAlive(kept)
	kept = nil
	g.cycle()
	g.left("those dropped too", 0)
}

// TestReleaseLeavesTheGroup: a value let go of by hand leaves its group: a copy of it that
// the host keeps holds none of the others, whose slots are free after one cycle, and its
// own may have been given again before.
func TestReleaseLeavesTheGroup(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	g := newGroupedHost(t)
	g.give(groupFirst + 2*groupFirst + 4*groupFirst) // the next group is of the most
	cells := g.give(groupMost)
	first := cells[3]
	g.h.ReleaseHostRoot(first)
	again := g.give(1)[0] // in the slot of first, and another group
	if again.Slot() != first.Slot() {
		t.Fatalf("slot %d was given again, want %d", again.Slot(), first.Slot())
	}
	cells = nil
	g.cycle()
	g.left("after a cycle", 1)
	if _, ok := g.h.ReadHostRoot(again); !ok {
		t.Error("the value in the slot given again is gone")
	}
	g.h.ReleaseHostRoot(first)
	g.left("after it was let go of again", 1)
	runtime.KeepAlive(first)
	runtime.KeepAlive(again)
}

// TestLargeValuesHaveNoNeighbours: a value of more than groupBytes is held by none that is
// kept beside it.
func TestLargeValuesHaveNoNeighbours(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	g := newGroupedHost(t)
	var kept []*RootCell
	for i := range 32 {
		if c := g.giveLarge(); i%4 == 0 {
			kept = append(kept, c)
		}
	}
	g.cycle()
	g.left("after a cycle", len(kept))
	runtime.KeepAlive(kept)
}

// TestGroupsAreBrokenUpAsTheHostGoesOn: no more groups wait to be broken up than Go's last
// cycle has left, and none after as many values more, or safepoints, as there were groups.
func TestGroupsAreBrokenUpAsTheHostGoesOn(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	const n = 1000 * groupMost
	for _, by := range []string{"values given", "safepoints"} {
		g := newGroupedHost(t)
		h := g.h
		kept := g.give(n)
		h.CycleSeen()
		runtime.GC()
		h.CycleSeen()
		h.SweepDroppedSinceCycle()
		left := h.hostRoots.groups.left
		if left < 1000 || h.Quiet() {
			t.Fatalf("%d groups are to be broken up, want 1000 or a few more", left)
		}
		steps := 0
		for ; h.hostRoots.groups.left != 0 && steps <= left; steps++ {
			if by == "safepoints" {
				h.Safepoint()
			} else {
				kept = append(kept, g.give(1)...)
			}
		}
		if h.hostRoots.groups.left != 0 {
			t.Errorf("%d groups of %d are left after %d %s", h.hostRoots.groups.left, left, steps, by)
		}
		g.left("kept", len(kept))
		runtime.KeepAlive(kept)
	}
}

// TestOlderGroupsAreBrokenUpToo: where each cycle brings as many groups as are broken up
// until the next, those that were there before come to it as well.
func TestOlderGroupsAreBrokenUpToo(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	const older, each = 16, 4
	g := newGroupedHost(t)
	h := g.h
	var kept []*RootCell
	for i, c := range g.give(older * groupMost) {
		if i%groupMost == 0 {
			kept = append(kept, c)
		}
	}
	for range 2*older/each + 4 {
		for range each {
			kept = append(kept, g.giveLarge()) // which breaks up one
		}
		h.CycleSeen()
		runtime.GC()
		h.CycleSeen()
		h.SweepDroppedSinceCycle()
	}
	if n := h.HostRootsLiveCount(); n != len(kept) {
		t.Errorf("%d values are held, want %d: some lie beside one that is kept, in a group from before", n, len(kept))
	}
	runtime.KeepAlive(kept)
}

// TestBrokenUpIsNotKnownToBeKept: what a value of a group holds that was broken up is not
// taken for kept before a cycle of Go's has told of it by itself.
func TestBrokenUpIsNotKnownToBeKept(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	g := newGroupedHost(t)
	t.Cleanup(func() { runtime.KeepAlive(g) })
	kept := g.give(3 * groupFirst)
	h := g.h
	g.cycle()
	h.noteLook()
	h.CollectMajor()
	if n := h.hostRoots.young.own; n == 0 {
		t.Error("the values of groups just broken up count as kept")
	}
	g.cycle()
	h.noteLook()
	h.CollectMajor()
	if n := h.hostRoots.young.own; n != 0 {
		t.Errorf("%d bytes are not known to be kept once a cycle has told of each value", n)
	}
	runtime.KeepAlive(kept)
}

// TestPassedMarksGroups: that Go has marked since a group was begun is known by the cycles
// counted too, for a heap that no turn of the host's comes to.
func TestPassedMarksGroups(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	g := newGroupedHost(t)
	h := g.h
	kept := g.give(4 * groupMost)
	for n := 0; h.hostRoots.groups.single != len(kept); n++ {
		if n == 1000 {
			t.Fatalf("%d of %d values were broken out of their groups after %d cycles counted", h.hostRoots.groups.single, len(kept), gopace.Passed())
		}
		runtime.GC()
		for more := true; more; {
			_, more = h.LookDropped()
		}
	}
	runtime.KeepAlive(kept)
}

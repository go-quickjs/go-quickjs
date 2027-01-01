package heap

import (
	"fmt"
	"maps"
	"math"
	"runtime"
	"slices"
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
	return newGroupedHostWith(t, nil)
}

func newGroupedHostWith(t *testing.T, hooks *ReserveHooks) *groupedHost {
	t.Helper()
	return newGroupedHostOf(t, hooks, new(gopace.Values))
}

// newGroupedHostOf is a host whose values count in v, which is its own but where the test has
// several.
func newGroupedHostOf(t *testing.T, hooks *ReserveHooks, v *gopace.Values) *groupedHost {
	t.Helper()
	h, err := New(Config{GoGC: func() {}, MajorMinBytes: math.MaxInt64 / 4, Checks: Checks{VerifyHeap: true}, Hooks: hooks, Values: v})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	return &groupedHost{t, h}
}

func (g *groupedHost) give(n int) []*RootCell {
	g.t.Helper()
	cells := cellList(n)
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
	if held, in := g.count(); held != want || in != want {
		g.t.Errorf("%s: %d values are held and %d are in groups or have a weak pointer, want %d", what, held, in, want)
	}
}

// cycles has cycles go by until want values are held: a word left in a register may hold one
// or a group for some.
func (g *groupedHost) cycles(what string, want int) {
	g.t.Helper()
	for n := 0; n < 10 && g.h.HostRootsLiveCount() > want; n++ {
		g.cycle()
	}
	g.left(what, want)
}

// count is how many values are held, and how many are in groups or have a weak pointer.
func (g *groupedHost) count() (held, in int) {
	in = g.h.hostRoots.groups.single
	for i := range g.h.hostRoots.groups.list {
		e := &g.h.hostRoots.groups.list[i]
		for j := range e.n {
			if g.h.hostRoots.slotOf(e, j) != nil {
				in++
			}
		}
	}
	return g.h.HostRootsLiveCount(), in
}

// TestGroupsHoldNothingForGood: values given one after another go in one cycle of Go's
// where the host keeps none of them, and in one more where it keeps one in each group. A
// value kept has a weak pointer of its own then.
//
// The counts are exact, and are wanted in one of five tries. A word left in the registers of
// a thread is a pointer to Go's collector where it stops another goroutine there, and one
// word is enough for a value, a group or the whole list, which is one object: so no number
// can be allowed for. What the heap itself holds too long it holds in each try.
func TestGroupsHoldNothingForGood(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	var said string
	for range 5 {
		if said = holdsForGood(t); said == "" {
			return
		}
		t.Log(said)
	}
	t.Error("so in each of five tries")
}

// holdsForGood is what a heap holds too much, or too little, in one try.
func holdsForGood(t *testing.T) string {
	const n = 40 * groupMost
	g := newGroupedHost(t)
	said := func(what string, want int) string {
		if held, in := g.count(); held != want || in != want {
			return fmt.Sprintf("%s: %d values are held and %d are in groups or have a weak pointer, want %d", what, held, in, want)
		}
		return ""
	}
	g.give(n)
	g.cycle()
	if s := said("none kept, after a cycle", 0); s != "" {
		return s
	}
	kept := cellList(n / groupMost)
	cells := g.give(n)
	for i := 0; i < n; i += groupMost {
		kept = append(kept, cells[i])
	}
	cells = nil
	g.cycle()
	g.cycle()
	if s := said("one in each group kept, after two", len(kept)); s != "" {
		return s
	}
	if single := g.h.hostRoots.groups.single; single != len(kept) {
		return fmt.Sprintf("%d values have a weak pointer of their own, want %d", single, len(kept))
	}
	for i, c := range kept {
		if v, ok := g.h.ReadHostRoot(c); !ok || !v.IsObject() {
			t.Fatalf("the value kept of group %d is gone", i)
		}
	}
	runtime.KeepAlive(kept)
	kept = nil
	g.cycle()
	return said("those dropped too", 0)
}

// TestReleaseLeavesTheGroup: a value let go of by hand leaves its group: a copy of it that
// the host keeps holds none of the others, whose slots are free after one cycle, and its
// own may have been given again before. The group's first stays in it, and holds them until
// that is broken up.
func TestReleaseLeavesTheGroup(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for _, at := range []int{0, 1, 3, groupMost - 1} {
		g := newGroupedHost(t)
		g.give(groupFirst + 2*groupFirst + 4*groupFirst) // the next group is of the most
		cells := g.give(groupMost)
		released := cells[at]
		g.h.ReleaseHostRoot(released)
		again := g.give(1)[0] // in the slot of released, and another group
		if again.Slot() != released.Slot() {
			t.Fatalf("slot %d was given again, want %d", again.Slot(), released.Slot())
		}
		cells = nil
		g.cycle()
		if at == 0 {
			g.cycle()
		}
		g.left(fmt.Sprintf("number %d let go of, after a cycle", at), 1)
		if _, ok := g.h.ReadHostRoot(again); !ok {
			t.Errorf("number %d let go of: the value in the slot given again is gone", at)
		}
		g.h.ReleaseHostRoot(released)
		g.left(fmt.Sprintf("number %d let go of again", at), 1)
		runtime.KeepAlive(released)
		runtime.KeepAlive(again)
	}
}

// TestReleasedOfAGroupHoldNothing: what is left of a group, of which more and more are let
// go of by hand, is kept as it was, whichever of them go and in whatever order, and goes
// with the last.
func TestReleasedOfAGroupHoldNothing(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for _, step := range []int{1, 3, 7, 11} { // through all of a group: none divides 32
		g := newGroupedHost(t)
		g.give(groupFirst + 2*groupFirst + 4*groupFirst)
		g.cycle()
		cells := g.give(groupMost)
		for i := range groupMost - 1 {
			at := (i*step + step) % groupMost
			g.h.ReleaseHostRoot(cells[at])
			cells[at] = nil
			if i%8 == 0 {
				g.h.SweepDroppedSinceCycle()
			}
			for k, c := range cells {
				if c == nil {
					continue
				}
				if _, ok := g.h.ReadHostRoot(c); !ok {
					t.Fatalf("by steps of %d: number %d is gone with number %d", step, k, at)
				}
			}
			g.left("some let go of", groupMost-1-i)
		}
		g.cycle()
		g.cycles("one kept", 1)
		if n := g.h.hostRoots.singles.n; n != 1 {
			t.Errorf("by steps of %d: %d cells are in no group, want 1", step, n)
		}
		runtime.KeepAlive(cells)
	}
}

// TestLookBegunAnew: a look at the cells in no group that ends before the last of them, for
// another that begins with the first, has each there once, and none that was let go of.
func TestLookBegunAnew(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	const n = 2*lookEach + 5*singlesEach
	g := newGroupedHost(t)
	h, table := g.h, &g.h.hostRoots
	cells := g.give(n)
	g.cycle()
	if table.singles.n != n {
		t.Fatalf("%d cells are in no group, want %d", table.singles.n, n)
	}
	kept := cellList(n / 3)
	for i, c := range cells {
		if i%3 == 0 {
			kept = append(kept, c)
		} else if i%3 == 1 {
			h.ReleaseHostRoot(c)
		}
	}
	cells = nil
	runtime.GC()
	table.beginLook()
	if _, all := h.freeDropped(lookEach); all {
		t.Fatal("a part of a look has looked at all")
	}
	clear(kept[len(kept)-1000:]) // whom that part has looked at: the youngest are first
	kept = kept[:len(kept)-1000]
	runtime.GC()
	h.SweepDroppedSinceCycle() // from the first again
	if held := h.HostRootsLiveCount(); held > len(kept)+10 {
		t.Errorf("%d values are held, want %d and hardly more: the part before is not looked at again", held, len(kept))
	}
	more := g.give(1)
	g.cycle()
	g.cycles("after a look begun anew", len(kept)+len(more))
	if held := table.singles.n; held != len(kept)+len(more) {
		t.Errorf("%d cells are in no group, want %d", held, len(kept)+len(more))
	}
	if held, want := len(table.singles.parts), (len(kept)+len(more)+singlesEach-1)/singlesEach; held != want {
		t.Errorf("they have %d parts of %d, want %d", held, singlesEach, want)
	}
	seen := map[uint32]bool{}
	for i := range table.singles.n {
		if e := table.singles.at(i); table.single(e) == nil || seen[e.idx] {
			t.Fatalf("the entry %d is of slot %d, which is free, given again or there twice", i, e.idx)
		} else {
			seen[e.idx] = true
		}
	}
	runtime.KeepAlive(kept)
	runtime.KeepAlive(more)
}

// TestHostCollectsThoughGoMarks: a host that has Go collect, and then the heap, has back what
// it dropped beside values it keeps by the third time, also where Go marks again each time.
func TestHostCollectsThoughGoMarks(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	const n, each = 40 * groupMost, 8
	g := newGroupedHost(t)
	g.h.GoMarks = func() bool { return true }
	kept := cellList(n / each)
	for i, c := range g.give(n) {
		if i%each == 0 {
			kept = append(kept, c)
		}
	}
	for range 3 {
		runtime.GC()
		g.h.HostCollects()
	}
	// A word left in a register may hold a group for one cycle more.
	if held := g.h.HostRootsLiveCount(); held > len(kept)+groupMost {
		t.Errorf("%d values are held, want %d and hardly more", held, len(kept))
	}
	runtime.KeepAlive(kept)
}

// TestLargeValuesHaveNoNeighbours: a value of more than groupBytes is held by none that is
// kept beside it.
func TestLargeValuesHaveNoNeighbours(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	g := newGroupedHost(t)
	kept := cellList(32 / 4)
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

// TestCloseVisitsErrorsAlone: as the heap is to be closed those values alone are visited of
// which the host has an error of Go's yet, each once, in a group or after it was broken up. No
// weak pointer is made for these or for any other, none of them holds the next after that, and
// then all slots are let go of.
func TestCloseVisitsErrorsAlone(t *testing.T) {
	t.Parallel()
	for _, every := range []int{0, 1, 7} { // each so many-th value is an error's
		for _, broken := range []bool{false, true} {
			g := newGroupedHost(t)
			table := &g.h.hostRoots
			cells := cellList(1000)
			want := map[*RootCell]Value{}
			for i := range 1000 {
				ref, err := g.h.AllocObject(1, 0)
				if err != nil {
					t.Fatal(err)
				}
				c := g.h.NewHostRoot(ObjectValue(ref))
				if cells = append(cells, c); every != 0 && i%every == 0 {
					if g.h.NoteThrown(c); i%2 == 0 {
						g.h.ReleaseHostRoot(c)
					} else {
						want[c] = ObjectValue(ref)
					}
				}
			}
			if broken {
				g.h.BreakGroups()
			}
			if table.thrown != len(want) {
				t.Errorf("each %d, broken up %t: %d errors are counted of %d there are", every, broken, table.thrown, len(want))
			}
			kept, weaks := slices.Collect(maps.Keys(want)), table.groups.weaks
			g.h.VisitThrown(func(c *RootCell, v Value) {
				if w, ok := want[c]; !ok || w != v {
					t.Errorf("each %d, broken up %t: slot %d was visited with %#x, want %#x, once: %t", every, broken, c.slot, v, w, ok)
				}
				delete(want, c)
			})
			if len(want) != 0 || table.groups.weaks != weaks {
				t.Errorf("each %d, broken up %t: %d errors were not visited, and %d weak pointers made", every, broken, len(want), table.groups.weaks-weaks)
			}
			for _, c := range kept {
				if c.next != nil {
					t.Fatalf("each %d, broken up %t: an error holds another's cell", every, broken)
				}
			}
			g.h.Close()
			if n := g.h.HostRootsLiveCount(); n != 0 || table.slots != 0 || len(table.singles.parts) != 0 || len(table.groups.list) != 0 || table.thrown != 0 {
				t.Errorf("each %d, broken up %t: %d values, %d slots, %d groups, %d parts of those in none and %d errors are held yet",
					every, broken, n, table.slots, len(table.groups.list), len(table.singles.parts), table.thrown)
			}
			runtime.KeepAlive(cells)
		}
	}
}

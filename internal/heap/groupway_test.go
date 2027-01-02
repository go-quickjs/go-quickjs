package heap

import (
	"fmt"
	"math"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// halveFor has h's groups halved, and for good: nothing it is given is worth more.
func halveFor(h *Heap) {
	w := &h.hostRoots.groups.way
	w.halves, w.saves = true, math.MaxFloat64
}

// wayAfter has looks go by, at each of which the host has been given values of which 100 are
// found kept, and stay so for life looks, and returns how many changes of the way there were.
func wayAfter(w *groupWay, made *uint32, looks, life int) int {
	return wayAfterPart(w, made, looks, life, 100)
}

// wayAfterPart is wayAfter where of the 100 so many stay for life looks, and the others for 4.
func wayAfterPart(w *groupWay, made *uint32, looks, life, part int) int {
	was := w.changes
	type batch struct {
		no     uint32
		n, end int
	}
	var all []batch
	for i := range looks {
		*made += 1000
		if w.came[0] = 100; w.halves {
			w.came[0] = 50
		}
		for _, b := range all {
			if i < b.end {
				for range b.n {
					w.known(b.no)
				}
			}
		}
		if !w.halves {
			all = append(all, batch{*made - 1, part, i + life}, batch{*made - 1, 100 - part, i + 4})
		} else if i >= wayHalved && life > wayHalved { // it was given so many looks ago
			all = append(all, batch{*made - 1, part, i + life - wayHalved})
		}
		w.looked(*made, wayCount{uint64(*made), uint64(*made) / 4 * 3, 0})
	}
	return w.changes - was
}

// TestGroupWay: a host whose kept values are dropped within a few looks has its groups
// halved, one that keeps them for many does not, and one between the two does not have them
// change to and fro.
func TestGroupWay(t *testing.T) {
	t.Parallel()
	var w groupWay
	made := uint32(0)
	if n := wayAfter(&w, &made, 200, 1000); n != 0 || w.halves {
		t.Errorf("kept for good: %d changes, halves %v, want none", n, w.halves)
	}
	if n := wayAfter(&w, &made, 200, 11); n != 0 || w.halves {
		t.Errorf("kept for %d looks: %d changes, halves %v, want none", 11, n, w.halves)
	}
	if n := wayAfter(&w, &made, 200, 4); n != 1 || !w.halves {
		t.Errorf("kept for 4 looks: %d changes, halves %v, want one, to halves", n, w.halves)
	}
	if n := wayAfter(&w, &made, 200, 7); n != 0 || !w.halves {
		t.Errorf("kept for 7 looks: %d changes, halves %v, want none", n, w.halves)
	}
	if n := wayAfter(&w, &made, 200, 1000); n != 1 || w.halves {
		t.Errorf("kept for good again: %d changes, halves %v, want one, back", n, w.halves)
	}
	// One that keeps a part of them for good has its groups as they are.
	if n := wayAfterPart(&w, &made, 200, 1000, 25); n != 0 || w.halves {
		t.Errorf("25 of 100 kept for good: %d changes, halves %v, want none", n, w.halves)
	}
	if n := wayAfter(&w, &made, 200, 4); n != 1 || !w.halves {
		t.Errorf("kept for 4 looks again: %d changes, halves %v, want one, to halves", n, w.halves)
	}
	if n := wayAfterPart(&w, &made, 200, 1000, 25); n != 0 || !w.halves {
		t.Errorf("25 of 100 kept for good, in halves: %d changes, halves %v, want none", n, w.halves)
	}
	wayAfter(&w, &made, 200, 1000)
	// One that changes its own after a while is followed each time.
	for i := range 10 {
		if n := wayAfter(&w, &made, 200, 4); n != 1 || !w.halves {
			t.Errorf("time %d, kept for 4 looks: %d changes, halves %v, want one, to halves", i, n, w.halves)
		}
		if n := wayAfter(&w, &made, 200, 1000); n != 1 || w.halves {
			t.Errorf("time %d, kept for good: %d changes, halves %v, want one, back", i, n, w.halves)
		}
	}
	// One that does so all the time is not.
	n := 0
	for range 200 {
		n += wayAfter(&w, &made, 30, 4) + wayAfter(&w, &made, 30, 1000)
	}
	if n > 20 {
		t.Errorf("%d changes in 200 times to and fro, want 20 at the most", n)
	}
	t.Logf("%d changes in 200 times to and fro", n)
}

// TestHalvesStayUntilTwiceTheWeight: groups that are halved are so until what halves hold longer,
// a value and what was allocated for it, weighs more than twice the weak pointers they save:
// a host between once and twice has its way changed by neither.
func TestHalvesStayUntilTwiceTheWeight(t *testing.T) {
	t.Parallel()
	const saves = uint64(weakBytes)
	for _, holds := range []uint64{saves, saves * 5 / 4, saves * 19 / 10, saves * 21 / 10, saves * 4} {
		w := groupWay{halves: true, saves: float64(saves)}
		for i := range uint64(2 * wayOld) {
			given := (i + 1) * 1000
			w.looked(uint32(given), wayCount{given: given, bytes: given * (holds - cellBytes)})
			if !w.halves {
				break
			}
		}
		if want := holds <= 2*saves; w.halves != want {
			t.Errorf("halves that hold %d bytes a value and save %d: halved still %t, want %t", holds, saves, w.halves, want)
		}
	}
}

// TestGroupWayOfAHost: the same as a heap counts it, for a host that reads one value and keeps
// one of five reads until it has kept so many more; for one that keeps one in 32, whose groups
// cost little; and for one that is given values for which much is allocated.
func TestGroupWayOfAHost(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	const each = 4096 // values a cycle
	g := newGroupedHost(t)
	h := g.h
	way := &h.hostRoots.groups.way
	read := h.hostRoots.at(g.give(1)[0].slot).val
	kept := cellList(0)
	goOn := func(cycles, life, one, size int) (changed int) {
		was := way.changes
		kept = append(make([]*RootCell, 0, life*each/one+len(kept)+each), kept...)
		for n := range cycles {
			for i := range each {
				v := read
				if size != 0 {
					s, err := h.AllocFlatASCIIString(string(make([]byte, size)))
					if err != nil {
						t.Fatal(err)
					}
					v = StringValue(s)
				}
				if c := h.NewHostRoot(v); i%one == 0 {
					kept = append(kept, c)
				}
			}
			if over := len(kept) - life*each/one; over > 0 {
				clear(kept[copy(kept, kept[over:]):])
				kept = kept[:len(kept)-over]
			}
			if g.cycle(); way.changes != was && changed == 0 {
				changed = n + 1
			}
		}
		return changed
	}
	for _, c := range []struct {
		what         string
		cycles, life int
		one, size    int
		halves       bool
		changes      int
		within       int // cycles until the change
	}{
		{"kept for 30 cycles", 60, 30, 5, 0, false, 0, 0},
		{"kept for 3", 60, 3, 5, 0, true, 1, 60},
		{"kept for 30 again", 90, 30, 5, 0, false, 2, 90},
		{"and on", 60, 30, 5, 0, false, 2, 0},
		{"one in 32, kept for 3", 60, 3, 32, 0, false, 2, 0},
		{"one in 5, kept for 3", 60, 3, 5, 0, true, 3, 6},
		{"one in 32, kept for 3 again", 60, 3, 32, 0, false, 4, 60},
		{"one in 5, kept for 3 once more", 60, 3, 5, 0, true, 5, 6},
		{"each of 300 bytes", 30, 3, 5, 300, false, 6, 3},
		{"and on", 60, 3, 5, 300, false, 6, 0},
	} {
		if at := goOn(c.cycles, c.life, c.one, c.size); way.halves != c.halves || way.changes != c.changes || at > c.within {
			t.Errorf("%s: after %d cycles halves %v, %d changes, the first after %d cycles, want %v, %d and %d at the most; %.0f of %.0f stayed, %.0f of %.0f lone, %.0f bytes saved",
				c.what, c.cycles, way.halves, way.changes, at, c.halves, c.changes, c.within, way.stayed, way.of, way.lone, way.pairs, way.saves)
		} else if at != 0 {
			t.Logf("%s: halves %v after %d cycles", c.what, way.halves, at)
		}
	}
	runtime.KeepAlive(kept)
}

// TestHostCollectsHalves: a host that has Go's collector run and then the heap collected, three
// times, has all go that it dropped beside what it keeps, though groups are halved, and more
// of them between two of those.
func TestHostCollectsHalves(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for _, before := range []int{0, 1, 2, 4} { // cycles, each of which halves the groups once more
		var said int
		for try := 0; ; try++ {
			g := newGroupedHost(t)
			h := g.h
			halveFor(h)
			kept := cellList(40)
			for i, c := range g.give(40 * groupMost) {
				if i%groupMost == 0 {
					kept = append(kept, c)
				}
			}
			for range before {
				g.cycle()
			}
			if n := h.HostRootsLiveCount(); n < 2*len(kept) {
				t.Fatalf("%d values are held after %d cycles, want those beside %d kept too", n, before, len(kept))
			}
			for range 3 {
				runtime.GC()
				h.HostCollects()
				h.CollectAll()
				h.breakSome(20)
			}
			said = h.HostRootsLiveCount() - len(kept)
			for i, c := range kept {
				if v, ok := h.ReadHostRoot(c); !ok || !v.IsObject() {
					t.Fatalf("the value kept of group %d is gone", i)
				}
			}
			runtime.KeepAlive(kept)
			if said == 0 {
				break
			}
			if try == 4 { // a word left in a register may hold a group
				t.Errorf("%d cycles before: %d values more than the host keeps are held, in each of five tries", before, said)
				break
			}
		}
	}
}

// TestOlderHalvesAreBrokenUpToo: where each value given is a group to be broken up, those
// there were before are halved as well until each that is kept is alone.
func TestOlderHalvesAreBrokenUpToo(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	const older, each = 16, 4
	g := newGroupedHost(t)
	h := g.h
	halveFor(h)
	kept := cellList(1000)
	for i, c := range g.give(older * groupMost) {
		if i%groupMost == 0 {
			kept = append(kept, c)
		}
	}
	for range 2*older/each*wayHalved + 10 {
		for range each {
			kept = append(kept, g.giveLarge()) // which breaks up one, and one of the halves
		}
		h.CycleSeen()
		runtime.GC()
		h.CycleSeen()
		h.SweepDroppedSinceCycle()
	}
	if n := h.HostRootsLiveCount(); n != len(kept) || !h.hostRoots.groups.way.halves {
		t.Errorf("%d values are held, want %d: some lie beside one that is kept, in a half from before", n, len(kept))
	}
	runtime.KeepAlive(kept)
}

// TestHalvedGroupsCountForNoValue: nor does a group that is halved count as a value given.
func TestHalvedGroupsCountForNoValue(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	keepGoOff(t)
	a := newAskingOf(t, new(gopace.Values))
	halveFor(a.h)
	kept := a.give(4 * groupMost)
	a.h.CycleSeen()
	runtime.GC()
	a.h.CycleSeen()
	a.h.SweepDroppedSinceCycle()
	since := func() uint64 {
		a.h.tellValues()
		n, _ := a.h.values().Since(0, 0, 0)
		return n
	}
	was := since()
	for range 8 {
		if _, err := a.h.AllocFlatASCIIString(string(make([]byte, groupBytes))); err != nil {
			t.Fatal(err)
		}
	}
	a.h.breakSome(4)
	if n := len(a.h.hostRoots.groups.halves.list); n == 0 {
		t.Fatal("no group was halved")
	}
	if n := since(); n != was {
		t.Errorf("%d bytes count for values, %d before the groups were halved, and none was given", n, was)
	}
	runtime.KeepAlive(kept)
}

// TestHalvesWeighWhatTheyCost: a value whose group is halved counts for the weak pointers made
// for it, which come over as many cycles as it takes until it is alone: for next to none of
// them while groups are in two and in four, and, once as many become single in each cycle as
// are given, for one as where groups are broken up at once. The list of the halves is given
// back as they are done with.
func TestHalvesWeighWhatTheyCost(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	const n = 20_000
	a := newAsking(t)
	halveFor(a.h)
	g := &a.h.hostRoots.groups
	kept := cellList(9 * n)
	for i := range 9 { // before it is seen that they are kept for good
		for range n {
			kept = append(kept, a.read())
		}
		was := g.weaks
		a.cycle()
		w := a.h.hostRoots.weight() - cellBytes
		if i == 1 && w > weakBytes/8 {
			t.Errorf("groups in two: a value counts for %d bytes of weak pointers, want %d at the most", w, weakBytes/8)
		}
		if i >= wayHalved+1 && (w < weakBytes-weakBytes/16 || w > weakBytes+weakBytes/16) {
			t.Errorf("cycle %d: a value counts for %d bytes of weak pointers, want %d", i+1, w, weakBytes)
		}
		t.Logf("cycle %d: %d bytes, %.3f weak pointers a value given made since", i+1, w, float64(g.weaks-was)/n)
	}
	for range wayHalved + 2 {
		a.cycle()
	}
	if len(g.halves.list) != 0 || cap(g.halves.list) > 64 {
		t.Errorf("there are %d halves, and room for %d, want none", len(g.halves.list), cap(g.halves.list))
	}
	runtime.KeepAlive(kept)
}

// TestHalfIsNotKnownToBeKept: of a half that Go finds alive no value is known to be kept, and
// so nothing of what they hold, before it is alone and has been told of so.
func TestHalfIsNotKnownToBeKept(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	g := newGivingHost(t, StepMode{})
	halveFor(g.h)
	boxes := g.boxes(groupFirst)
	kept := cellList(groupFirst)
	for _, v := range boxes {
		kept = append(kept, g.h.NewHostRoot(v))
	}
	gs := &g.h.hostRoots.groups
	halved := false
	for range 8 {
		n := gs.single
		g.cycle(func() {})
		g.look()
		g.ownBuffers(fmt.Sprintf("%d of %d values are alone", n, len(kept)), n)
		g.h.breakSome(groupFirst)
		halved = halved || len(gs.halves.list) == 2
	}
	if !halved || gs.single != len(kept) {
		t.Errorf("%d values are alone at the end, want %d; they were in two halves: %v", gs.single, len(kept), halved)
	}
	runtime.KeepAlive(kept)
}

// TestWeaksMadeWithNoValueGivenCount: where groups are broken up and the host is given nothing
// meanwhile, a value counts for the weak pointers made, and the next cycle is not put off.
func TestWeaksMadeWithNoValueGivenCount(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	const n = 200_000
	a := newAsking(t)
	kept := cellList(n)
	for range n {
		kept = append(kept, a.read())
	}
	for range 3 {
		a.cycle()
		a.h.breakSome(math.MaxInt)
	}
	if w := a.h.hostRoots.weight() - cellBytes; w < weakBytes {
		t.Errorf("a value counts for %d bytes of weak pointers, want %d or more: each had one made of late", w, weakBytes)
	}
	runtime.KeepAlive(kept)
}

// TestHalvesCountOneKeptEach: what puts off the next cycle is one cell and one weak pointer for
// each half, and each value alone, that a whole mark has found alive.
func TestHalvesCountOneKeptEach(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	a := newGroupedHostOf(t, nil, new(gopace.Values))
	halveFor(a.h)
	g := &a.h.hostRoots.groups
	kept := a.give(4 * groupMost)
	for range wayHalved + 2 {
		n := g.single
		for _, e := range append(g.list[:len(g.list):len(g.list)], g.halves.list...) {
			if e.n != 0 {
				n++
			}
		}
		a.cycle()
		a.h.tellValues()
		if got := a.h.values().Held().Kept; got != uint64(n)*(cellBytes+weakBytes) {
			t.Errorf("%d bytes are known to be kept where there were %d groups, halves and values alone, want %d", got, n, uint64(n)*(cellBytes+weakBytes))
		}
		a.h.breakSome(math.MaxInt)
	}
	runtime.KeepAlive(kept)
}

// TestBreakGroupsTakesHalves: a caller that is to be told of each value by itself, as where a
// limit is met, has all that lies in halves told of by one cycle.
func TestBreakGroupsTakesHalves(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	said := 0
	for range 5 { // a word left in a register may hold a group
		g := newGroupedHost(t)
		h := g.h
		halveFor(h)
		kept := cellList(40)
		for i, c := range g.give(40 * groupMost) {
			if i%groupMost == 0 {
				kept = append(kept, c)
			}
		}
		for range 2 {
			g.cycle()
			h.breakSome(math.MaxInt)
		}
		if len(h.hostRoots.groups.halves.list) == 0 {
			t.Fatal("there are no halves")
		}
		if !h.BreakGroups() {
			t.Error("there were none to break up")
		}
		g.cycle()
		said = h.HostRootsLiveCount() - len(kept)
		runtime.KeepAlive(kept)
		if said == 0 {
			return
		}
	}
	t.Errorf("%d values more than the host keeps are held after one cycle, in each of five tries", said)
}

// TestCloseTakesHalves: as the heap is to be closed, an error of Go's that is in a half is
// visited, once, and holds no other's cell after that; and of a closed heap nothing in halves
// is held or answers.
func TestCloseTakesHalves(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for _, every := range []int{0, 1, 7} { // each so many-th value is an error's
		g := newGroupedHost(t)
		h := g.h
		halveFor(h)
		table := &h.hostRoots
		cells := cellList(40 * groupMost)
		thrown := map[*RootCell]bool{}
		for i := range 40 * groupMost {
			ref, err := h.AllocObject(1, 0)
			if err != nil {
				t.Fatal(err)
			}
			c := h.NewHostRoot(ObjectValue(ref))
			if cells = append(cells, c); every != 0 && i%every == 0 {
				h.NoteThrown(c)
				thrown[c] = true
			}
		}
		for range 2 {
			g.cycle()
			h.breakSome(math.MaxInt)
		}
		if len(table.groups.halves.list) == 0 || table.thrown != len(thrown) {
			t.Fatalf("each %d: %d halves, and %d errors are counted of %d", every, len(table.groups.halves.list), table.thrown, len(thrown))
		}
		left := len(thrown)
		h.VisitThrown(func(c *RootCell, v Value) {
			if !thrown[c] {
				t.Errorf("each %d: slot %d was visited, which is no error's or was before", every, c.slot)
			}
			thrown[c] = false
			left--
		})
		if left != 0 {
			t.Errorf("each %d: %d errors were not visited", every, left)
		}
		for c := range thrown {
			if c.next != nil {
				t.Fatalf("each %d: an error holds another's cell", every)
			}
		}
		h.Close()
		if n := h.HostRootsLiveCount(); n != 0 || table.slots != 0 || table.groups.halves.list != nil || table.groups.halves.left != 0 || table.kept() != 0 {
			t.Errorf("each %d: %d values, %d slots and %d halves are held yet, %d known to be kept", every, n, table.slots, len(table.groups.halves.list), table.kept())
		}
		for _, c := range cells {
			if _, ok := h.ReadHostRoot(c); ok {
				t.Fatalf("each %d: slot %d of a closed heap answers", every, c.slot)
			}
		}
		if h.SweepDroppedHostRoots(); table.groups.toBreak() {
			t.Errorf("each %d: there are groups to break up in a closed heap", every)
		}
		runtime.KeepAlive(cells)
	}
}

// TestHalvesOfWhatAScopeHas: a value that a scope was lent, and that the host has released, is
// there until the scope ends, however often its group is halved meanwhile; then its slot is let
// go of, and those beside it that are kept stay.
func TestHalvesOfWhatAScopeHas(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for times := range wayHalved + 2 {
		g := newGroupedHost(t)
		h := g.h
		halveFor(h)
		kept := g.give(8 * groupMost)
		var scopes []*Scope
		var lent []*RootCell
		for i, c := range kept {
			if i%3 != 0 {
				continue
			}
			s := new(Scope)
			s.Begin()
			if !s.Cell().Lend(c) {
				t.Fatalf("value %d is not lent", i)
			}
			h.ReleaseHostRoot(c)
			scopes, lent = append(scopes, s), append(lent, c)
		}
		for range times {
			g.cycle()
			h.breakSome(math.MaxInt)
		}
		g.cycle()
		for _, c := range lent {
			if s := h.hostRoots.at(c.slot); s == nil || !s.inUse || s.gen != c.gen || !s.val.IsObject() {
				t.Fatalf("halved %d times: slot %d is let go of within the scope", times, c.slot)
			}
		}
		for i, s := range scopes {
			if h.CloseScope(s.Cell()); h.HostRootsLiveCount() != len(kept)-i-1 {
				t.Fatalf("halved %d times: %d values are held after %d of the scopes have ended, want %d", times, h.HostRootsLiveCount(), i+1, len(kept)-i-1)
			}
		}
		for range wayHalved + 2 {
			g.cycle()
			h.breakSome(math.MaxInt)
		}
		if n := h.HostRootsLiveCount(); n != len(kept)-len(scopes) {
			t.Errorf("halved %d times: %d values are held, want the %d that were not released", times, n, len(kept)-len(scopes))
		}
		for i, c := range kept {
			if _, ok := h.ReadHostRoot(c); ok != (i%3 != 0) {
				t.Fatalf("halved %d times: value %d answers: %t", times, i, ok)
			}
		}
		runtime.KeepAlive(kept)
	}
}

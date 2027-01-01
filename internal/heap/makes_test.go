package heap

import (
	"runtime"
	"testing"
	"time"
)

// TestMakesAsksForAll: whatever waits for the safepoint at the end of a call of the host's
// has one that makes an object come to it, but for groups that are to be broken up.
func TestMakesAsksForAll(t *testing.T) {
	t.Parallel()
	h := newGroupedHost(t).h
	h.IdleWanted()
	if !h.Makes(true) || !h.called {
		t.Fatalf("a heap at rest has the call enter, or does not note it (%t)", h.called)
	}
	for _, c := range []struct {
		name string
		set  func(on bool)
	}{
		{"a minor collection", func(on bool) { h.gcDue = on }},
		{"a major one", func(on bool) { h.majorDue = on }},
		{"a mark to be opened", func(on bool) { h.markDue = on }},
		{"a collection of a quiet heap", func(on bool) { h.quietDue = on }},
		{"a mark in steps", func(on bool) { h.steps.on = on }},
		{"a look at an idle runtime", func(on bool) { h.idleWanted = on }},
		{"a cycle of Go's", func(on bool) { h.bgGoGCDone.Store(on) }},
		{"a check at every safepoint", func(on bool) {
			h.cfg.Stress = 0
			if on {
				h.cfg.Stress = StressMinor
			}
		}},
	} {
		c.set(true)
		if h.Makes(true) {
			t.Errorf("%s waits, and the call does not come to it", c.name)
		}
		c.set(false)
		if !h.Makes(true) {
			t.Errorf("%s waits no more, and the call enters", c.name)
		}
	}
	h.hostRoots.groups.left = 1
	if !h.Makes(true) {
		t.Error("groups are to be broken up, and the call enters")
	}
	h.hostRoots.groups.left = 0
}

// TestWaitsForWhatIsAsked: whatever comes to wait for a safepoint says so, for a call that
// ends within another, which asks no more than that; and after a safepoint nothing waits
// that was done there.
func TestWaitsForWhatIsAsked(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for _, c := range []struct {
		name string
		ask  func(g *groupedHost)
		more bool // there is more after a safepoint
	}{
		{"a minor collection", func(g *groupedHost) { g.h.setDue() }, false},
		{"a major one", func(g *groupedHost) { g.h.RequestMajorGC() }, false},
		{"a mark", func(g *groupedHost) { g.h.RequestMark() }, false},
		{"a collection of a quiet heap", func(g *groupedHost) {
			g.h.turns, g.h.majorEnd = quietTurns-1, time.Now().Add(-24*time.Hour)
			g.h.Polled()
		}, false},
		{"a mark in steps", func(g *groupedHost) { g.h.openMark() }, false},
		{"a cycle of Go's", func(g *groupedHost) { g.h.LookSoon() }, false},
		{"groups that lived", func(g *groupedHost) {
			cells := g.give(4 * groupMost)
			if g.h.Waits() {
				g.t.Error("groups that no cycle has gone by for wait")
			}
			g.h.CycleSeen()
			runtime.GC()
			g.h.CycleSeen()
			g.h.SweepDroppedSinceCycle()
			if g.h.hostRoots.groups.left == 0 {
				g.t.Error("no group is to be broken up")
			}
			runtime.KeepAlive(cells)
		}, false},
		{"a check at every safepoint", func(g *groupedHost) {
			g.h.SetChecks(Checks{Stress: StressMinor, Every: 1})
		}, true},
	} {
		// By a clock that stands still a step ends where there is no more to mark, however
		// long the machine has the goroutine wait.
		h := newGroupedHostWith(t, &ReserveHooks{Clock: func() time.Duration { return 0 }})
		h.h.Safepoint()
		h.h.Waited()
		if h.h.Waits() {
			t.Errorf("%s: something waits before it is asked for", c.name)
		}
		c.ask(h)
		if !h.h.Waits() || h.h.Quiet() {
			t.Errorf("%s is asked for, and waits: %t; quiet: %t", c.name, h.h.Waits(), h.h.Quiet())
		}
		if h.h.Waited(); !h.h.Waits() {
			t.Errorf("%s waits no more, though no safepoint was made", c.name)
		}
		h.h.breakSome(1 << 20)
		h.h.Safepoint()
		h.h.Waited()
		if h.h.Waits() != c.more {
			t.Errorf("%s: after the safepoint more waits: %t, want %t", c.name, !c.more, c.more)
		}
	}
}

// TestObjectInRoom: an object made so is the one that AllocObjectWithFlags makes, next to
// it, counted as it is; and none is made past the room's end.
func TestObjectInRoom(t *testing.T) {
	t.Parallel()
	a, b := newGroupedHost(t).h, newGroupedHost(t).h
	none := 0
	// Its place in its block: where a reference is an address the two heaps lie apart.
	place := func(ref Ref) uintptr { return placeOf(ref) & BlockMask }
	for i := range uint32(100_000) {
		want, err := a.AllocObjectWithFlags(i, 0, 3)
		if err != nil {
			t.Fatal(err)
		}
		got := b.ObjectInRoom(i, 3)
		if got == RefNull {
			none++
			if got, err = b.AllocObjectWithFlags(i, 0, 3); err != nil {
				t.Fatal(err)
			}
		}
		words := func(h *Heap, ref Ref) [2]uint64 { return *(*[2]uint64)(h.cage.ptrAt(ref)) }
		if place(got) != place(want) || words(b, got) != words(a, want) {
			t.Fatalf("object %d is %x at %d, want %x at %d", i, words(b, got), got, words(a, want), want)
		}
		if a.gcDue != b.gcDue || a.TotalAllocatedBytes() != b.TotalAllocatedBytes() {
			t.Fatalf("after %d objects a collection is due: %t, want %t; %d bytes allocated, want %d", i+1, b.gcDue, a.gcDue, b.TotalAllocatedBytes(), a.TotalAllocatedBytes())
		}
	}
	if none == 0 || none > 10_000 {
		t.Errorf("%d of 100,000 objects had no room, want some few", none)
	}
}

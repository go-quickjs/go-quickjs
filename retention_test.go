package quickjs_test

import (
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"runtime"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// collect runs the collector enough for what it frees to be finalized, and a
// turn for the FinalizationRegistry callbacks it queued to run.
func collect(t *testing.T, rt *quickjs.Runtime) {
	t.Helper()
	for i := 0; i < 3; i++ {
		runtime.GC()
	}
	if _, err := rt.Eval(`0`); err != nil {
		t.Fatal(err)
	}
}

// TestObjectsKeepNothingTheyLetGoOf pins that an object keeps alive only what
// it holds now: not what the room for its first properties held before they
// outgrew it -- a node's old link, which kept every node a splay tree removed
// -- and not, once the turn is over, the receiver of a method it returned
// from.
func TestObjectsKeepNothingTheyLetGoOf(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval(`
		var collected = 0;
		var registry = new FinalizationRegistry(function () { collected++; });
		function Node(key) { this.key = key; this.value = null; }
		var kept = [];
		for (var i = 0; i < 100; i++) {
			var n = new Node(i);
			var old = {};
			registry.register(old, "old");
			n.link = old;     // the third property, in the object's own room
			n.more = 1;       // the fourth, which moves them all out of it
			n.link = null;    // what the room held is garbage now
			kept.push(n);
		}
		old = null;`); err != nil {
		t.Fatal(err)
	}
	collect(t, rt)
	if v, err := rt.Eval(`collected`); err != nil || v.Int() != 100 {
		t.Errorf("collected %v of 100 old links, %v", v, err)
	}

	if _, err := rt.Eval(`
		collected = 0;
		function Tree() {}
		Tree.prototype.size = function () { return 0; };
		(function () {
			var tree = new Tree();
			registry.register(tree, "tree");
			tree.size();
		})();`); err != nil {
		t.Fatal(err)
	}
	collect(t, rt)
	if v, err := rt.Eval(`collected`); err != nil || v.Int() != 1 {
		t.Errorf("a method's receiver was collected %v times, want 1, %v", v, err)
	}
}

// TestStaleStackSlotsAreSwept pins that a value left on the stack by code
// that has moved on becomes collectable within the same evaluation, once the
// collector has run and the interpreter has checked in: a program whose turn
// lasts as long as it does -- a server's loop -- keeps no garbage for good.
func TestStaleStackSlotsAreSwept(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	h := apitest.Heap(rt)
	// What both heaps hold, two minutes later: the engine's is not collected
	// for the question, but as the script runs on.
	rt.Set("liveMB", func() float64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		h.AgeForTest(2 * time.Minute)
		s := h.MemoryStats()
		return float64(m.HeapAlloc+s.OccupiedLineBytes+s.LargeObjectBytes) / (1 << 20)
	})
	// waits is whether to give it another round: until a second major collection
	// has ended, in ten rounds at most, or twice the eleven that a mark in steps
	// was seen to take under the race detector. The first of the two is what
	// has the stale slots cleared, at the next back edge. Where a mark was open
	// as the array was let go of, the end of that one may be followed by a
	// collection at a stroke at the same safepoint, no back edge between them,
	// so that it takes a third.
	rounds, ended, enough := 0, uint64(0), uint64(2)
	rt.Set("waits", func() bool {
		s, most := h.MemoryStats(), 10
		if rounds == 0 {
			ended = s.MajorGCs
			if h.MarkOpen() {
				enough = 3
			}
		}
		if h.Steps().Opened != 0 {
			most = 22
		}
		rounds++
		return rounds <= most && s.MajorGCs < ended+enough
	})
	v, err := rt.Eval(`
		var before = liveMB();
		function ignore() {}
		// The array is the fifth argument, deeper on this frame's operand
		// stack than anything after it reaches, so nothing writes over it.
		ignore(0, 0, 0, 0, new Array(2e6).fill(0));
		if (liveMB() - before < 8) throw new Error("the array is in no figure");
		// This frame runs on, allocating nothing that would have the engine's
		// heap collected for its size, and checks in, which is when it is
		// for the time gone by (heap.Heap.Polled): in steps, a part at each.
		var grown;
		while (waits()) {
			for (var i = 0; i < 100000; i++) {}
			grown = liveMB() - before;
			if (grown <= 8) break;
		}
		grown`)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOARCH == "wasm" && v.Float() > 8 {
		// A function's values lie in memory there, and its frame has words
		// that an earlier call wrote: such a one may keep the array for as
		// long as the loop's functions run, and no longer.
		rt.GC()
		if v, err = rt.Eval(`liveMB() - before`); err != nil {
			t.Fatal(err)
		}
	}
	if grown := v.Float(); grown > 8 {
		t.Errorf("%.1f MB is still live after the 16 MB array was let go of, %d rounds and %d major collections ago", grown, rounds, h.MemoryStats().MajorGCs-ended)
	}
}

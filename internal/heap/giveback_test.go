package heap

import (
	"math"
	"runtime"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// peaked is a heap that has had 64 MB of small objects alive, with a payload
// for each of the last 100,000, and has let go of them all but one.
func peaked(t *testing.T) (h *Heap, kept *Ref) {
	t.Helper()
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	var roots []Ref
	kept = new(Ref)
	h.TraceRoots = func(v *Visitor) {
		v.VisitRef(*kept)
		for _, r := range roots {
			v.VisitRef(r)
		}
	}
	for range 500_000 {
		ref, err := h.AllocRawArray(112)
		if err != nil {
			t.Fatal(err)
		}
		roots = append(roots, ref)
		h.Safepoint()
	}
	for range 100_000 {
		ref, err := h.AllocExotic(KindExotic, 1, 0, ObjFlagHasExt)
		if err != nil {
			t.Fatal(err)
		}
		h.AttachExtern(ref, nil, 8)
		roots = append(roots, ref)
		h.Safepoint()
	}
	*kept = roots[len(roots)-1]
	roots = nil
	return h, kept
}

// TestCollectAllGivesBack: after a peak, CollectMajor keeps blocks for a script
// that goes on so; CollectAll gives the system all but what is alive and the
// first nursery's, and Go's heap the tables' room, and the heap works as before.
func TestCollectAllGivesBack(t *testing.T) {
	t.Parallel()
	unfenced(t, "what it freed waits, neither given back nor used")
	const mb = 1 << 20
	h, kept := peaked(t)
	h.CollectMajor()
	if n := h.cage.committedBytes; n < 8*mb {
		t.Errorf("%d MB committed after a major collection, want a reserve", n/mb)
	}
	h.CollectAll()
	if n := h.cage.committedBytes - h.cage.stackBytes; n > 6*mb {
		t.Errorf("%d MB committed after all was collected, want at most 6", n/mb)
	}
	if n := len(h.externs.chunks); h.ExternCount() != 1 || n != 100_000/externChunk+1 {
		// The one that lives is the last.
		t.Errorf("%d payloads in %d chunks of slots", h.ExternCount(), n)
	}
	*kept = RefNull
	// What a parser pins at once, and the holes of blocks where every other
	// object lived.
	scope := h.OpenHandleScope()
	for range 50_000 {
		h.PinValue(Undefined)
	}
	h.CloseHandleScope(scope)
	for _, ch := range h.cage.chunks {
		for _, blk := range ch.blocks {
			blk.holes = make([]hole, 0, 512)
		}
	}
	h.CollectAll()
	if n := cap(h.handleVals); n > 1<<10 {
		t.Errorf("room for %d handles, and none is open", n)
	}
	for _, ch := range h.cage.chunks {
		for _, blk := range ch.blocks {
			if n := cap(blk.holes); n > 2*max(len(blk.holes), len(blk.holeBuf)) {
				t.Fatalf("a block of %d holes has room for %d", len(blk.holes), n)
			}
		}
	}
	if n := len(h.externs.chunks); h.ExternCount() != 0 || n != 1 {
		t.Errorf("no payload in %d chunks of slots", n)
	}
	if n := h.cage.numBlocks() * blockStarts; h.goStack.on && is64Bit == 1 && len(h.goStack.starts) > n/4 {
		t.Errorf("the marks' table has %d words of %d", len(h.goStack.starts), n)
	}

	// The next peak, checked.
	var roots []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range roots {
			v.VisitRef(r)
		}
	}
	for i := range 200_000 {
		ref, err := h.AllocExotic(KindExotic, 1, 0, ObjFlagHasExt)
		if err != nil {
			t.Fatal(err)
		}
		h.AttachExtern(ref, i, 8)
		roots = append(roots, ref)
		h.Safepoint()
	}
	h.CollectAll()
	h.VerifyHeap()
	for i, ref := range roots {
		if got := h.externOf(ref, h.Header(ref)).Data; got != i {
			t.Fatalf("payload %d is %v", i, got)
		}
	}
}

// TestCollectedAsTurnsEnd: a heap with turnLarge of large objects allocated
// since its last major collection is collected as the turn ends, as long as that
// takes no more than a small part of the time.
func TestCollectedAsTurnsEnd(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 1 << 30, MajorMinBytes: 1 << 30}) // what makes a collection else
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var held []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range held {
			v.VisitRef(r)
		}
	}
	turn := func(bytes uint32, hold bool) bool {
		t.Helper()
		for ; bytes != 0; bytes -= 1 << 20 {
			ref, err := h.AllocRawArray(1 << 20)
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, ref)
		}
		if !hold {
			held = nil
		}
		n := h.stats.MajorGCs
		h.TurnEnded()
		h.Safepoint()
		return h.stats.MajorGCs != n
	}
	if turn(turnLarge/2, true) {
		t.Error("collected with half as much")
	}
	if !turn(turnLarge/2, false) || h.largeObjectBytes != 0 {
		t.Errorf("%d bytes of dead large objects are left after the turn", h.largeObjectBytes)
	}
	// With nothing left to spend, only time gives any, and it is not asked for at
	// each turn.
	h.turnTime, h.turnLook = -time.Hour, time.Now()
	if turn(turnLarge, true) {
		t.Error("collected with no time left for it")
	}
	h.turnTime, h.turnLook = 0, h.turnLook.Add(-turnShare*turnMost)
	for i := range quietTurns {
		if got, want := turn(0, true), i == quietTurns-1; got != want {
			t.Fatalf("collected %d turns later: %v, want %v", i+1, got, want)
		}
	}
	// What a collection is thought to take is above the most.
	h.turnCost = 1e6
	h.turnTime, h.turnLook = turnMost, time.Now().Add(-time.Hour)
	if turn(turnLarge, true) || h.turnTime != turnMost {
		t.Errorf("collected for more than %v, or %v are left", turnMost, h.turnTime)
	}
}

// TestTurnsEndAfterSteps: what a collection at a turn's end is thought to take is
// learned from a mark in steps too, all its steps and not the last alone. A heap
// that had no other had its script stand still for a whole mark at a stroke, 60
// to 95 ms, as a turn with large objects ended.
func TestTurnsEndAfterSteps(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 1 << 30, MajorMinBytes: 1 << 30, Steps: StepMode{On: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var held []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range held {
			v.VisitRef(r)
		}
	}
	hold := func() {
		t.Helper()
		for range turnLarge >> 20 {
			ref, err := h.AllocRawArray(1 << 20)
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, ref)
		}
	}
	turnEnds := func() bool {
		t.Helper()
		hold()
		h.turnTime, h.turnLook, h.turnNext = turnMost, time.Now(), h.turns
		n := h.stats.MajorGCs
		h.TurnEnded()
		h.Safepoint()
		return h.stats.MajorGCs != n
	}
	mark := func(steps time.Duration) {
		h.steps.hold = true
		h.collectMinor()
		h.steps.hold = false
		h.openMark()
		h.steps.spent = steps
		h.lastStep()
	}
	hold()
	h.turnCost, h.stats.MajorGCs = 0, 1 // one that took no time by the clock
	mark(time.Second)
	if turnEnds() {
		t.Error("a turn's end collected at a stroke what a mark in steps took a second for")
	}
	for range 64 { // a cost that was too high is not kept
		mark(0)
	}
	if !turnEnds() {
		t.Errorf("a turn's end did not collect what takes %v", time.Duration(h.turnCost*float64(h.lastInUse())))
	}
}

// TestCollectedWhereQuiet: once two minutes have passed since the last major
// collection, the end of a turn has the heap collected, whatever it has allocated,
// and each that finds nothing doubles the wait, to half an hour.
func TestCollectedWhereQuiet(t *testing.T) {
	t.Parallel()
	h, kept := peaked(t)
	h.CollectMajor()
	*kept = RefNull
	ref, err := h.AllocRawArray(112)
	if err != nil {
		t.Fatal(err)
	}
	var many []Ref
	h.TraceRoots = func(v *Visitor) {
		v.VisitRef(ref)
		for _, r := range many {
			v.VisitRef(r)
		}
	}
	for range 100_000 {
		r, err := h.AllocRawArray(112)
		if err != nil {
			t.Fatal(err)
		}
		many = append(many, r)
	}
	h.CollectMajor()
	after := func(d time.Duration) bool {
		h.majorEnd = time.Now().Add(-d)
		n := h.stats.MajorGCs
		for range quietTurns {
			h.Polled()
		}
		h.Safepoint()
		return h.stats.MajorGCs != n
	}
	for _, step := range []struct {
		after time.Duration
		want  bool
	}{
		{time.Minute, false}, {quietFirst, true}, // finds nothing
		{quietFirst, false}, {2 * quietFirst, true},
		{2 * quietFirst, false}, {4 * quietFirst, true}, {8 * quietFirst, true}, {16 * quietFirst, true}, {16 * quietFirst, true},
	} {
		if got := after(step.after); got != step.want {
			t.Fatalf("%v after the last collection there is another: %v, want %v", step.after, got, step.want)
		}
	}
	many = nil
	if !after(quietMost) || h.occupiedLineBytes > 1<<20 {
		t.Errorf("%d bytes of lines are in use, all but one object let go of", h.occupiedLineBytes)
	}
	if h.quiet != quietFirst {
		t.Errorf("the next is due after %v, want %v", h.quiet, quietFirst)
	}
}

// TestFoundWhileAMarkIsOpen: what a value led to that was found dropped while a mark was open
// has been found alive by that. So one that is left alone has something to collect, one near
// its runtime's limit is due another, and so is any two minutes after that mark, however
// little the collections before have freed. Where it was found before, there is none of that
// once the mark has ended, which frees it. But while it is open the one at rest is worth a
// look, which goes on with it, and the one near the limit is due its end.
func TestFoundWhileAMarkIsOpen(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for _, c := range []struct {
		name              string
		opened, end, more bool // a mark is open as the value is found; it is ended; there is more to collect
	}{
		{"found in a mark", true, true, true},
		{"found before a mark", false, true, false},
		{"found before a mark that is open", false, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: forces collections (runtime.GC).
			g := newGroupedHost(t)
			h, cells := g.h, g.give(1)
			s, err := h.AllocFlatASCIIString(string(make([]byte, 2*idleLeast)))
			if err != nil {
				t.Fatal(err)
			}
			h.PinValue(StringValue(s))
			h.CollectAll()
			if c.opened {
				h.openMark()
			}
			runtime.KeepAlive(cells)
			cells = nil
			found := h.hostRoots.found
			for range 3 {
				g.cycle()
			}
			if h.hostRoots.found == found {
				t.Fatal("the value was not found dropped")
			}
			if !c.opened {
				h.openMark()
			}
			if c.end {
				h.lastStep()
			}
			if h.IdleWorth() != c.more || h.FoundDropped(idleLeast) != c.more || h.FoundDropped(math.MaxUint64) {
				t.Errorf("worth a look at rest %t, due one near the limit %t, and far from it %t",
					h.IdleWorth(), h.FoundDropped(idleLeast), h.FoundDropped(math.MaxUint64))
			}
			if !c.end {
				return
			}
			h.quiet, h.majorEnd = quietMost, time.Now().Add(-quietFirst)
			n := h.stats.MajorGCs
			for range quietTurns {
				h.Polled()
			}
			if h.Safepoint(); (h.stats.MajorGCs != n) != c.more {
				t.Errorf("there is another two minutes later: %t", !c.more)
			}
		})
	}
}

// TestLargeObjectsMemoryIsUsedAgain has a script make one large object after
// another, each dead with the next: they lie where those before did, with no
// memory asked of the system for each; and once it makes none, a major
// collection keeps none of their memory.
func TestLargeObjectsMemoryIsUsedAgain(t *testing.T) {
	unfenced(t, "what it freed waits, neither given back nor used")
	if is64Bit != 1 {
		t.Skip("on 32 bits each is a mapping of its own")
	}
	t.Parallel()
	for _, size := range []uint32{64 << 10, 1 << 20, 16 << 20} {
		commits := 0
		h, err := New(Config{Hooks: &ReserveHooks{Commit: func(mem []byte) error {
			if uint32(len(mem)) >= size/2 {
				commits++
			}
			return nil
		}}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		var last Ref
		h.TraceRoots = func(v *Visitor) { v.VisitRef(last) }
		made := int(max(64<<20/size, 20))
		for range made {
			ref, err := h.AllocRawArray(size)
			if err != nil {
				t.Fatal(err)
			}
			last = ref
			h.Safepoint()
		}
		if most := int(16<<20/size) + 4; commits > most {
			t.Errorf("%d objects of %d KB, one alive: the system was asked for memory %d times, want at most %d", made, size>>10, commits, most)
		}
		last = RefNull
		h.CollectMajor()
		for h.allocSinceMinor < h.cfg.MinorTrigger/2 {
			if _, err := h.AllocRawArray(112); err != nil {
				t.Fatal(err)
			}
			h.reconcileConsumed()
		}
		h.CollectMajor()
		if n := h.cage.warmBytes(); n != 0 {
			t.Errorf("%d KB are kept for large objects that are made no more", n>>10)
		}
	}
}

// TestGrownObjectsMemoryIsUsedAgain has a script grow one array after another,
// each step a large object half as large again as the one it copies: most of
// what died is found by the major collections, and lies ready for the arrays that
// grow next. What a round allocates it takes less than two thirds of from the
// system anew, once some have shown how much that is.
func TestGrownObjectsMemoryIsUsedAgain(t *testing.T) {
	t.Parallel()
	unfenced(t, "what it freed waits, neither given back nor used")
	if is64Bit != 1 {
		t.Skip("on 32 bits each is a mapping of its own")
	}
	var committed uint64
	h, err := New(Config{Hooks: &ReserveHooks{Commit: func(mem []byte) error {
		committed += uint64(len(mem))
		return nil
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var last Ref
	h.TraceRoots = func(v *Visitor) { v.VisitRef(last) }
	var made uint64
	for round := range 24 {
		if round == 8 {
			committed, made = 0, 0
		}
		for size := uint32(16 << 10); size < 8<<20; size += size / 2 {
			ref, err := h.AllocRawArray(size)
			if err != nil {
				t.Fatal(err)
			}
			last, made = ref, made+uint64(size)
			h.Safepoint()
		}
	}
	if committed > made/3*2 {
		t.Errorf("%d MB of the system for %d MB of large objects, want at most two thirds", committed>>20, made>>20)
	}
	t.Logf("%d MB of the system for %d MB of large objects", committed>>20, made>>20)
}

// TestDroppedAfterGoCycleFreed: what a heap lets go of once a cycle of Go's has
// run, as a realm its host has dropped, was alive to that cycle. The next is not
// left to wait until Go's heap has doubled over it, which a host that has nothing
// more to do never brings about.
//
// One cycle is asked for, and a word on a stack that Go reads as it finds it, that of a
// goroutine stopped between two calls, may keep the payload over that one. So once it
// has ended the test makes the next itself: what the heap promises is that it asks.
func TestDroppedAfterGoCycleFreed(t *testing.T) {
	// Serial: forces Go's collections.
	h, err := New(Config{MajorMinBytes: 128 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	type payload [64 << 20]byte
	p := new(payload)
	ref, err := h.AllocExotic(KindExotic, 1, 0, ObjFlagHasExt)
	if err != nil {
		t.Fatal(err)
	}
	h.AttachExtern(ref, p, uint64(len(p)))
	// No weak pointer says so: read while Go marks, it would keep the payload.
	freed := make(chan struct{})
	runtime.AddCleanup(p, func(freed chan struct{}) { close(freed) }, freed)
	p = nil
	h.TraceRoots = func(v *Visitor) { v.VisitRef(ref) }
	h.CollectMajor()
	runtime.GC()
	h.TraceRoots = nil
	runtime.GC()
	begun, ended := gopace.Begun(), gopace.Ended()
	if !h.AfterGoCycle() {
		t.Fatal("a small heap was not collected after a cycle of Go's")
	}
	if n := h.ExternCount(); n != 0 {
		t.Fatalf("%d payloads left", n)
	}
	for end := time.Now().Add(20 * time.Second); ; {
		select {
		case <-freed:
			return
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(end) {
			t.Fatalf("a payload of 64 MB, dead, is on Go's heap still: %d cycles have been asked for since, %d have ended", gopace.Begun()-begun, gopace.Ended()-ended)
		}
		if gopace.Ended() != ended {
			runtime.GC()
		}
	}
}

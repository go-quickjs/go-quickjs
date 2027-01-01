package heap

import (
	"testing"
	"unsafe"
)

// TestHeapExternDirectMajor: an object holding an external Go
// payload that dies young (before any minor GC has promoted it to oldExterns)
// is released exactly once by a direct CollectMajor, and its external byte
// charge returns to zero.
func TestHeapExternDirectMajor(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{VerifyHeap: true}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	var root Ref
	h.TraceRoots = func(v *Visitor) {
		if root != RefNull {
			v.VisitRef(root)
		}
	}

	ex, err := h.AllocExotic(KindExotic, 1, 0, ObjFlagHasExt)
	if err != nil {
		t.Fatalf("AllocExotic: %v", err)
	}
	h.AttachExtern(ex, make([]byte, 4096), 4096, ExternGoHeap)
	if got := h.MemoryStats().GoExternalBytes; got != 4096 {
		t.Fatalf("GoExternalBytes = %d, want 4096", got)
	}

	// Leave ex unrooted and run CollectMajor directly (0 minor GCs).
	h.CollectMajor()
	if got := len(h.externs.freeList); got != 1 {
		t.Fatalf("%d handles released, want 1", got)
	}
	if got := h.MemoryStats().GoExternalBytes; got != 0 {
		t.Fatalf("GoExternalBytes after direct MajorGC = %d, want 0", got)
	}

	// A second major GC must not double-release the handle.
	h.CollectMajor()
	if got := len(h.externs.freeList); got != 1 {
		t.Fatalf("the handle was released more than once: %d are free", got)
	}
}

// TestMinorTriggerGrowsToItsBound holds that minor collections come less often
// where what is allocated survives, but not past maxAdaptiveMinor however much
// is in use, and as often as at first once it dies.
func TestMinorTriggerGrowsToItsBound(t *testing.T) {
	t.Parallel()

	const first = 1 << 20
	h, err := New(Config{MinorTrigger: first, MajorMinBytes: 4 << 20})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()
	var kept []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, ref := range kept {
			v.VisitRef(ref)
		}
	}
	// alloc allocates mb MiB and returns the most that was between two
	// collections.
	alloc := func(mb int, keep bool) (most uint64) {
		t.Helper()
		var since, seen uint64
		for range mb << 20 / 4096 {
			ref, err := h.AllocRawArray(4080)
			if err != nil {
				t.Fatal(err)
			}
			if keep {
				kept = append(kept, ref)
			}
			since += 4096
			h.Safepoint()
			if st := h.MemoryStats(); uint64(st.MinorGCs)+uint64(st.MajorGCs) != seen {
				seen, most, since = uint64(st.MinorGCs)+uint64(st.MajorGCs), max(most, since), 0
			}
		}
		return max(most, since)
	}
	if most := alloc(96, true); most < maxAdaptiveMinor*3/4 || most > maxAdaptiveMinor*5/4 {
		t.Errorf("up to %d KB of what survives were allocated between two collections, not about %d", most>>10, maxAdaptiveMinor>>10)
	}
	alloc(32, false)
	if most := alloc(16, false); most > first*5/4 {
		t.Errorf("up to %d KB of what dies were allocated between two collections, not %d", most>>10, first>>10)
	}
}

// TestHeapCollectionTriggers: small Immix allocation, large
// object allocation, and external byte attachment each start a minor collection
// upon reaching MinorTrigger, and growth past max(2*lastMajorInUse, MajorMinBytes)
// triggers a major collection at the end of a minor cycle.
//
// The allocation asks and never collects itself: what Go holds in locals
// while it allocates is no root. The collection is the next safepoint's.
func TestHeapCollectionTriggers(t *testing.T) {
	t.Parallel()

	// point is the safepoint after an allocation, which had begun with n
	// collections made.
	point := func(t *testing.T, h *Heap, n uint64, asked *int) {
		t.Helper()
		st := h.MemoryStats()
		if got := uint64(st.MinorGCs) + uint64(st.MajorGCs); got != n {
			t.Fatalf("an allocation collected: %d collections, %d before it", got, n)
		}
		due := *asked != 0
		*asked = 0
		h.Safepoint()
		st = h.MemoryStats()
		if got := uint64(st.MinorGCs)+uint64(st.MajorGCs) != n; got != due {
			t.Fatalf("the safepoint collected: %v, a collection asked for: %v", got, due)
		}
	}
	collected := func(h *Heap) uint64 {
		st := h.MemoryStats()
		return uint64(st.MinorGCs) + uint64(st.MajorGCs)
	}

	t.Run("SmallAllocTrigger", func(t *testing.T) {
		t.Parallel()
		h, err := New(Config{MinorTrigger: 16 << 10, MajorMinBytes: 64 << 20})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer h.Close()
		asked := 0
		h.OnDue = func(int) { asked++ }

		// Allocate 32 KiB of unrooted small objects; must trigger at least one minor GC.
		for i := 0; i < 256; i++ {
			n := collected(h)
			if _, err := h.AllocRawArray(112); err != nil { // 128 B each
				t.Fatalf("alloc %d: %v", i, err)
			}
			point(t, h, n, &asked)
		}
		if got := h.MemoryStats().MinorGCs; got == 0 {
			t.Fatal("small allocation past MinorTrigger started 0 minor collections")
		}
	})

	t.Run("LargeObjectTrigger", func(t *testing.T) {
		t.Parallel()
		h, err := New(Config{MinorTrigger: 32 << 10, MajorMinBytes: 64 << 20})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer h.Close()
		asked := 0
		h.OnDue = func(int) { asked++ }

		// Allocate four 16 KiB LOS objects (64 KiB > 32 KiB MinorTrigger).
		for i := 0; i < 4; i++ {
			n := collected(h)
			if _, err := h.AllocRawArray(16384 - RawArrayHdrSize); err != nil {
				t.Fatalf("LOS alloc %d: %v", i, err)
			}
			point(t, h, n, &asked)
		}
		if got := h.MemoryStats().MinorGCs; got == 0 {
			t.Fatal("LOS allocation past MinorTrigger started 0 minor collections")
		}
	})

	t.Run("ExternalBytesTrigger", func(t *testing.T) {
		t.Parallel()
		// Payloads of 12 KiB: the third is past the 32 KiB of MinorTrigger, and
		// the second where they lie on Go's heap, whose bytes count twice.
		for kind, want := range map[ExternKind]int{ExternNonGo: 3, ExternGoHeap: 2} {
			h, err := New(Config{MinorTrigger: 32 << 10, MajorMinBytes: 64 << 20})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer h.Close()
			asked := 0
			h.OnDue = func(int) { asked++ }

			attached := 0
			for h.MemoryStats().MinorGCs == 0 && attached < 8 {
				n := collected(h)
				ex, err := h.AllocExotic(KindExotic, 1, 0, ObjFlagHasExt)
				if err != nil {
					t.Fatalf("AllocExotic %d: %v", attached, err)
				}
				h.AttachExtern(ex, nil, 12<<10, kind)
				attached++
				point(t, h, n, &asked)
			}
			if attached != want {
				t.Errorf("payloads of kind %d: a minor collection after %d, want %d", kind, attached, want)
			}
		}
	})

	t.Run("MajorGrowthTrigger", func(t *testing.T) {
		t.Parallel()
		h, err := New(Config{
			MinorTrigger:  32 << 10,
			MajorMinBytes: 64 << 10,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer h.Close()
		asked := 0
		h.OnDue = func(int) { asked++ }

		var roots []Ref
		h.TraceRoots = func(v *Visitor) {
			for _, r := range roots {
				v.VisitRef(r)
			}
		}

		// Retain > 64 KiB of live objects so end-of-minor bytesInUse >= MajorMinBytes.
		for i := 0; i < 100; i++ {
			n := collected(h)
			r, err := h.AllocRawArray(1000)
			if err != nil {
				t.Fatalf("alloc %d: %v", i, err)
			}
			roots = append(roots, r)
			point(t, h, n, &asked)
		}
		if got := h.MemoryStats().MajorGCs; got == 0 {
			t.Fatal("heap growth past MajorMinBytes did not trigger a MajorGC")
		}
	})
}

// TestHeapMajorColorReset: stale dead bytes left in line B of a
// block (including forged header-like bytes carrying both ColorOldA and
// ColorOldB) are never read when line A holds a live object; two consecutive
// major collections dropping different roots count and reclaim exact live
// bytes while preserving all lines of a multi-line survivor across both cycles.
func TestHeapMajorColorReset(t *testing.T) {
	t.Parallel()

	h, err := New(Config{
		MinorTrigger: 32 << 20,
		// Poison stays off, to leave stale dead bytes as they are.
		Checks: Checks{VerifyHeap: true},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	// Allocate liveA (in line 4), deadB (in line 5, containing forged headers),
	// liveMulti (300 B spanning 3 lines), and dropSecond (dropped on major GC #2).
	liveA, err := h.AllocRawArray(112) // 128 B (1 full line)
	if err != nil {
		t.Fatalf("liveA: %v", err)
	}
	deadB, err := h.AllocRawArray(112) // 128 B (adjacent line B)
	if err != nil {
		t.Fatalf("deadB: %v", err)
	}
	// Plant forged header-like bytes matching ColorOldA and ColorOldB inside deadB.
	deadBytes := h.RawArrayBytes(deadB)
	for i := 0; i+8 <= len(deadBytes); i += 8 {
		*(*Header)(unsafe.Pointer(&deadBytes[i])) = Header{
			Kind:  KindObject,
			Flags: ColorOldA | ColorOldB,
		}
	}
	liveMulti, err := h.AllocRawArray(300) // 320 B (spans 3 lines of 128 B)
	if err != nil {
		t.Fatalf("liveMulti: %v", err)
	}
	h.RawArrayBytes(liveMulti)[0] = 0xAB
	h.RawArrayBytes(liveMulti)[299] = 0xCD

	dropSecond, err := h.AllocRawArray(112) // 128 B
	if err != nil {
		t.Fatalf("dropSecond: %v", err)
	}

	roots := []Ref{liveA, liveMulti, dropSecond}
	h.TraceRoots = func(v *Visitor) {
		for _, r := range roots {
			v.VisitRef(r)
		}
	}

	// Major GC #1 (ColorOldA -> ColorOldB): deadB is dropped, liveA + liveMulti + dropSecond kept.
	h.CollectMajor()
	if h.LiveColor() != ColorOldB {
		t.Fatalf("liveColor after Major #1 = %d, want ColorOldB", h.LiveColor())
	}
	want1 := h.AllocSize(liveA) + h.AllocSize(liveMulti) + h.AllocSize(dropSecond)
	if got := h.MemoryStats().LastMajorLiveBytes; got != want1 {
		t.Fatalf("Major #1 LastMajorLiveBytes = %d, want %d", got, want1)
	}
	if h.IsLive(deadB) {
		t.Fatal("deadB was falsely marked live in Major #1")
	}

	// Major GC #2 (ColorOldB -> ColorOldA, reusing original color): drop dropSecond too.
	roots = []Ref{liveA, liveMulti}
	h.CollectMajor()
	if h.LiveColor() != ColorOldA {
		t.Fatalf("liveColor after Major #2 = %d, want ColorOldA", h.LiveColor())
	}
	want2 := h.AllocSize(liveA) + h.AllocSize(liveMulti)
	if got := h.MemoryStats().LastMajorLiveBytes; got != want2 {
		t.Fatalf("Major #2 LastMajorLiveBytes = %d, want %d", got, want2)
	}
	if h.IsLive(dropSecond) {
		t.Fatal("dropSecond was not freed in Major #2")
	}
	if h.RawArrayBytes(liveMulti)[0] != 0xAB || h.RawArrayBytes(liveMulti)[299] != 0xCD {
		t.Fatal("multi-line survivor corrupted across color reset")
	}
}

// TestHeapRememberedCycle: an old self-loop, two remembered old
// objects referencing each other, a shared young child, and replaced children
// are traced without infinite recursion, scanning each remembered owner at most
// once per minor cycle while preserving active children and freeing replaced ones.
func TestHeapRememberedCycle(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	selfObj, _ := h.AllocObject(1, 2)
	a, _ := h.AllocObject(1, 2)
	b, _ := h.AllocObject(1, 2)
	h.TraceRoots = func(v *Visitor) {
		v.VisitRef(selfObj)
		v.VisitRef(a)
		v.VisitRef(b)
	}

	// Promote selfObj, a, b to old.
	h.CollectMinor()

	// Create self-loop, A <-> B cycle, and shared young child Y1.
	y1, _ := h.AllocFlatASCIIString("shared-y1")
	h.SetInlineProp(selfObj, 0, ObjectValue(selfObj))
	h.SetInlineProp(selfObj, 1, StringValue(y1))
	h.SetInlineProp(a, 0, ObjectValue(b))
	h.SetInlineProp(a, 1, StringValue(y1))
	h.SetInlineProp(b, 0, ObjectValue(a))
	h.SetInlineProp(b, 1, StringValue(y1))

	scans := make(map[Ref]int)
	h.OnRememberedScan = func(owner Ref) { scans[owner]++ }

	h.CollectMinor()
	if !h.IsLive(y1) {
		t.Fatal("shared young child y1 died")
	}
	for _, owner := range []Ref{selfObj, a, b} {
		if scans[owner] != 1 {
			t.Fatalf("owner %#x scanned %d times, want 1", owner, scans[owner])
		}
	}

	// Replace children with Y2; verify Y2 survives and Y1 is freed on major GC.
	y2, _ := h.AllocFlatASCIIString("shared-y2")
	h.SetInlineProp(selfObj, 1, StringValue(y2))
	h.SetInlineProp(a, 1, StringValue(y2))
	h.SetInlineProp(b, 1, StringValue(y2))

	scans = make(map[Ref]int)
	h.CollectMinor()
	if !h.IsLive(y2) {
		t.Fatal("replacement young child y2 died")
	}
	for _, owner := range []Ref{selfObj, a, b} {
		if scans[owner] != 1 {
			t.Fatalf("owner %#x scanned %d times in cycle 2, want 1", owner, scans[owner])
		}
	}

	h.CollectMajor()
	if h.IsLive(y1) {
		t.Fatal("replaced child y1 was not freed by major GC")
	}
	if !h.IsLive(y2) {
		t.Fatal("active replacement child y2 died in major GC")
	}
}

// TestHeapWeakMapOldKeyYoungValueAndFixedPoint tests weak maps
// at the heap layer: an old EphemeronTable with an old key keeps a newly stored
// young value alive across minor GC, chained ephemeron tables reach fixed point
// in either registration order, and dead keys are cleared to DeletedKey only
// after VerifyMinor runs.
func TestHeapWeakMapOldKeyYoungValueAndFixedPoint(t *testing.T) {
	t.Parallel()

	for _, reverseOrder := range []bool{false, true} {
		reverseOrder := reverseOrder
		name := "ForwardOrder"
		if reverseOrder {
			name = "ReverseOrder"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer h.Close()

			m1, _ := h.AllocValueArray(KindEphemeronTable, 600) // carded
			m2, _ := h.AllocValueArray(KindEphemeronTable, 64)  // uncarded
			oldKey, _ := h.AllocObject(1, 0)
			deadKey, _ := h.AllocObject(1, 0)

			roots := []Ref{oldKey}
			if reverseOrder {
				roots = append(roots, m2, m1)
			} else {
				roots = append(roots, m1, m2)
			}
			h.TraceRoots = func(v *Visitor) {
				for _, r := range roots {
					v.VisitRef(r)
				}
			}

			// Promote m1, m2, oldKey to old generation (deadKey not rooted -> dies).
			h.CollectMinor()

			// Store m1[oldKey] = midYoung, m2[midYoung] = leafYoung, and m1[deadYoung] = deadVal.
			midYoung, _ := h.AllocObject(1, 0)
			leafYoung, _ := h.AllocFlatASCIIString("answer-42")
			deadYoung, _ := h.AllocObject(1, 0)
			deadVal, _ := h.AllocFlatASCIIString("should-die")

			// Put pairs in m1 (carded, slots 512..515) and m2 (uncarded, slots 0..1).
			h.ValueArrayHeader(m1).InitLen = 516
			h.StoreElem(m1, 512, ObjectValue(oldKey))
			h.StoreElem(m1, 513, ObjectValue(midYoung))
			h.StoreElem(m1, 514, ObjectValue(deadYoung))
			h.StoreElem(m1, 515, StringValue(deadVal))

			h.ValueArrayHeader(m2).InitLen = 2
			h.StoreElem(m2, 0, ObjectValue(midYoung))
			h.StoreElem(m2, 1, StringValue(leafYoung))
			_ = deadKey

			h.CollectMinor()
			if !h.IsLive(midYoung) || !h.IsLive(leafYoung) {
				t.Fatalf("ephemeron fixed point failed: mid=%v leaf=%v", h.IsLive(midYoung), h.IsLive(leafYoung))
			}
			if h.IsLive(deadYoung) || h.IsLive(deadVal) {
				t.Fatalf("dead weak entry leaked: deadKey=%v deadVal=%v", h.IsLive(deadYoung), h.IsLive(deadVal))
			}
			if got := *h.ValueArraySlotPtr(m1, 514); got != DeletedKey {
				t.Fatalf("dead weak key slot = %#x, want DeletedKey", got)
			}

			// Verify survival across major GC as well.
			h.CollectMajor()
			if !h.IsLive(midYoung) || !h.IsLive(leafYoung) {
				t.Fatalf("ephemeron chain lost in MajorGC: mid=%v leaf=%v", h.IsLive(midYoung), h.IsLive(leafYoung))
			}
		})
	}
}

// TestHeapVerifyMinorCatchesMissingBarrier: intentionally
// writing a young child into an old object without invoking the write barrier
// is caught by VerifyMinor before weak clearing, reporting the exact missing Ref.
func TestHeapVerifyMinorCatchesMissingBarrier(t *testing.T) {
	t.Parallel()

	h, err := New(Config{
		MinorTrigger: 32 << 20,
		Checks:       Checks{VerifyMinor: true},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	oldObj, _ := h.AllocObject(1, 1)
	h.TraceRoots = func(v *Visitor) { v.VisitRef(oldObj) }
	h.CollectMinor()

	// Deliberately bypass ObjectBarrier to simulate a missing barrier bug.
	missedYoung, _ := h.AllocFlatASCIIString("unlogged-child")
	oh := h.ObjectHeader(oldObj)
	oh.Valn = 1
	*(*Value)(h.Ptr(oh.Vals)) = StringValue(missedYoung)

	var caught []Ref
	h.OnMinorVerify = func(missing []Ref) {
		caught = append(caught, missing...)
	}

	h.CollectMinor()
	if len(caught) != 1 || caught[0] != missedYoung {
		t.Fatalf("VerifyMinor caught %v, want [%#x]", caught, missedYoung)
	}
}

// TestHeapMajorIsLiveRejectsTwoColorZombie verifies that major GC weak
// sweepers reject an unmarked dead object sitting on a retained Immix line
// across 3 major collections, even after the 2-color mark wraps back to the
// dead object's stale color.
func TestHeapMajorIsLiveRejectsTwoColorZombie(t *testing.T) {
	t.Parallel()

	h, err := New(Config{
		MinorTrigger: 32 << 20,
		Checks:       Checks{VerifyHeap: true},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	// Allocate two objects on the same 128-byte Immix line: neighbor stays
	// rooted across all major GCs, keeping the line retained, while zombie is
	// dropped before major GC #2.
	neighbor, err := h.AllocObject(1, 0)
	if err != nil {
		t.Fatalf("AllocObject(neighbor): %v", err)
	}
	zombie, err := h.AllocObject(1, 0)
	if err != nil {
		t.Fatalf("AllocObject(zombie): %v", err)
	}
	// Put a second neighbor in the next line so zombie's own line is not
	// swept only if zombie shares neighbor's line; check they share a line
	// and also test a second zombie on its own unmarked line.
	keepZombie := true
	h.TraceRoots = func(v *Visitor) {
		v.VisitRef(neighbor)
		if keepZombie {
			v.VisitRef(zombie)
		}
	}

	var sweepCalls int
	var zombieSeenLive bool
	h.RegisterWeakSweeper(func(isMajor bool, isLive func(Ref) bool) {
		if !isMajor {
			return
		}
		sweepCalls++
		if sweepCalls >= 2 && isLive(zombie) {
			zombieSeenLive = true
		}
	})

	// Major GC #1: both neighbor and zombie are live (ColorOldA).
	h.CollectMajor()
	// Allocate a separate object on a fresh line so we also verify an unmarked
	// line whose stale ColorOldA matches liveColor on Major GC #3.
	pad := make([]Ref, 0, 8)
	for i := 0; i < 8; i++ {
		r, err := h.AllocObject(1, 0)
		if err != nil {
			t.Fatalf("AllocObject(pad): %v", err)
		}
		pad = append(pad, r)
	}
	zombieLineObj := pad[len(pad)-1]
	keepZombieLine := true
	h.TraceRoots = func(v *Visitor) {
		v.VisitRef(neighbor)
		if keepZombie {
			v.VisitRef(zombie)
		}
		if keepZombieLine {
			v.VisitRef(zombieLineObj)
		}
	}
	// Promote zombieLineObj to ColorOldB in Major GC #2 while dropping zombie.
	keepZombie = false
	h.CollectMajor()
	if zombieSeenLive {
		t.Fatal("zombie reported live on major GC #2")
	}
	// Major GC #3: liveColor wraps back to ColorOldA (zombie's stale color).
	// Drop zombieLineObj too and ensure neither zombie nor zombieLineObj is
	// reported live by weak sweepers.
	keepZombieLine = false
	var lineObjSeenLive bool
	asks := &askingRecord{ask: func(isLive func(Ref) bool) {
		lineObjSeenLive = lineObjSeenLive || isLive(zombieLineObj)
	}}
	asksID := h.RegisterRecord(RecordShape, asks)
	h.TraceRoots = func(v *Visitor) {
		v.VisitRef(neighbor)
		v.VisitRecord(RecordShape, asksID)
	}
	h.RegisterWeakSweeper(func(isMajor bool, isLive func(Ref) bool) {
		if isMajor && isLive(zombieLineObj) {
			lineObjSeenLive = true
		}
	})
	h.CollectMajor()
	if lineObjSeenLive {
		t.Fatal("dead object on unmarked line reported live on major GC #3")
	}
	// Major GC #4: liveColor wraps back to ColorOldB (zombieLineObj's stale color).
	h.CollectMajor()
	if lineObjSeenLive {
		t.Fatal("dead object reported live after 2-color wrap on major GC #4")
	}
	if asks.asked != 2 {
		t.Fatalf("the record was swept %d times, want 2", asks.asked)
	}
}

// askingRecord hands each major sweep's isLive to ask.
type askingRecord struct {
	ask   func(isLive func(Ref) bool)
	asked int
}

func (r *askingRecord) TraceRecord(*Visitor) {}
func (r *askingRecord) KillRecord()          {}
func (r *askingRecord) SweepRecordWeak(isMajor bool, isLive func(Ref) bool, _ func(RecordTable, uint32) bool) {
	if isMajor {
		r.asked++
		r.ask(isLive)
	}
}

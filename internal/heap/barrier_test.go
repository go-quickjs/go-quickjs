package heap

import "testing"

// TestHeapRememberedRearm: after a first minor collection clears
// FlagLogged on an old remembered owner, storing a second young child into the
// same old owner re-enters the remembered set and keeps the second child alive
// through the second minor collection.
func TestHeapRememberedRearm(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	oldObj, err := h.AllocObject(1, 2)
	if err != nil {
		t.Fatalf("AllocObject: %v", err)
	}
	h.TraceRoots = func(v *Visitor) {
		v.VisitRef(oldObj)
	}

	// Promote oldObj to old generation.
	h.CollectMinor()
	if h.Header(oldObj).IsLogged() {
		t.Fatal("promoted oldObj must start with FlagLogged == 0")
	}

	// Cycle 1: store first young child and collect minor.
	y1, err := h.AllocFlatASCIIString("young-1")
	if err != nil {
		t.Fatalf("AllocFlatASCIIString y1: %v", err)
	}
	h.SetInlineProp(oldObj, 0, StringValue(y1))
	if !h.Header(oldObj).IsLogged() {
		t.Fatal("oldObj should be logged after first old->young write")
	}
	h.CollectMinor()
	if !h.IsLive(y1) {
		t.Fatal("y1 died during first minor GC")
	}
	if h.Header(oldObj).IsLogged() {
		t.Fatal("FlagLogged was not rearmed to 0 at end of first minor GC")
	}

	// Cycle 2: store second young child into the SAME oldObj and collect minor.
	y2, err := h.AllocFlatASCIIString("young-2")
	if err != nil {
		t.Fatalf("AllocFlatASCIIString y2: %v", err)
	}
	h.SetInlineProp(oldObj, 1, StringValue(y2))
	if !h.Header(oldObj).IsLogged() {
		t.Fatal("oldObj was not re-logged on second old->young write")
	}
	h.CollectMinor()
	if !h.IsLive(y2) {
		t.Fatal("y2 died during second minor GC (barrier failed to rearm)")
	}
}

// TestHeapDirtyMultipleCards: storing young children
// into two different 64-slot cards of an old carded ValueArray in the same
// minor cycle keeps both children alive.
func TestHeapDirtyMultipleCards(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	store, err := h.AllocValueArray(KindValueArray, 1024)
	if err != nil {
		t.Fatalf("AllocValueArray: %v", err)
	}
	h.ValueArrayHeader(store).InitLen = 1024
	h.TraceRoots = func(v *Visitor) { v.VisitRef(store) }

	// Promote store to old.
	h.CollectMinor()

	// Write young refs into card 0 (slot 5) and card 12 (slot 780).
	c1, err := h.AllocFlatASCIIString("card-0")
	if err != nil {
		t.Fatalf("c1: %v", err)
	}
	c2, err := h.AllocFlatASCIIString("card-12")
	if err != nil {
		t.Fatalf("c2: %v", err)
	}
	h.StoreElem(store, 5, StringValue(c1))
	h.StoreElem(store, 780, StringValue(c2))

	h.CollectMinor()
	if !h.IsLive(c1) || !h.IsLive(c2) {
		t.Fatalf("children survival: c1=%v c2=%v, want both true", h.IsLive(c1), h.IsLive(c2))
	}
	if got := h.MemoryStats().CardsScanned; got != 2 {
		t.Fatalf("CardsScanned = %d, want exactly 2 dirty cards", got)
	}
}

// TestHeapElementBarrierCards: the carded element barrier checks
// FlagCarded BEFORE FlagLogged, so a second write to a different card on an
// already-logged old store still marks the second card and preserves both young
// children across minor GC.
func TestHeapElementBarrierCards(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	store, err := h.AllocValueArray(KindValueArray, 1024)
	if err != nil {
		t.Fatalf("AllocValueArray: %v", err)
	}
	h.ValueArrayHeader(store).InitLen = 1024
	h.TraceRoots = func(v *Visitor) { v.VisitRef(store) }

	h.CollectMinor()

	// First write marks card 1 (slot 64) and sets FlagLogged = 1.
	y1, err := h.AllocFlatASCIIString("first-card")
	if err != nil {
		t.Fatalf("y1: %v", err)
	}
	h.StoreElem(store, 64, StringValue(y1))
	if !h.Header(store).IsLogged() {
		t.Fatal("store must have FlagLogged set after first write")
	}

	// Second write sees FlagLogged == 1 already, and MUST still mark card 15 (slot 1000).
	y2, err := h.AllocFlatASCIIString("second-card-while-logged")
	if err != nil {
		t.Fatalf("y2: %v", err)
	}
	h.StoreElem(store, 1000, StringValue(y2))

	h.CollectMinor()
	if !h.IsLive(y1) || !h.IsLive(y2) {
		t.Fatalf("carded barrier while logged failed: y1=%v y2=%v", h.IsLive(y1), h.IsLive(y2))
	}
}

// TestHeapArrayMixedEdgesAndCards: on an old Array backed by a
// carded 1,024-element ValueArray, writing an indexed element, an inline named
// property, an out-of-line PropStore property, and replacing the backing store
// with a new young store in one cycle (in either write order) keeps every child
// alive while scanning each remembered owner at most once.
func TestHeapArrayMixedEdgesAndCards(t *testing.T) {
	t.Parallel()

	for _, order := range []string{"ElemThenNamed", "NamedThenElem", "WithNewStore"} {
		order := order
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer h.Close()

			arr, err := h.AllocArrayWithFlags(1, 2, 0)
			if err != nil {
				t.Fatalf("AllocArray: %v", err)
			}
			store, err := h.AllocValueArray(KindValueArray, 1024)
			if err != nil {
				t.Fatalf("AllocValueArray: %v", err)
			}
			h.ValueArrayHeader(store).InitLen = 1024
			h.ObjSetElems(arr, store)
			h.TraceRoots = func(v *Visitor) { v.VisitRef(arr) }

			// Promote arr and store to old.
			h.CollectMinor()

			scanCounts := make(map[Ref]int)
			h.OnRememberedScan = func(owner Ref) { scanCounts[owner]++ }

			yElem, _ := h.AllocFlatASCIIString("young-elem")
			yNamed, _ := h.AllocFlatASCIIString("young-named")
			ySym, _ := h.AllocFlatASCIIString("young-sym-prop")

			var expectedNewStore Ref
			switch order {
			case "ElemThenNamed":
				h.StoreElem(store, 900, StringValue(yElem))
				h.SetInlineProp(arr, 0, StringValue(yNamed))
				h.SetInlineProp(arr, 1, StringValue(ySym))
			case "NamedThenElem":
				h.SetInlineProp(arr, 0, StringValue(yNamed))
				h.SetInlineProp(arr, 1, StringValue(ySym))
				h.StoreElem(store, 900, StringValue(yElem))
			case "WithNewStore":
				// Also test migrating named props to an out-of-line PropStore + replacing Elems store.
				propStore, err := h.AllocValueArray(KindPropStore, 8)
				if err != nil {
					t.Fatalf("AllocValueArray PropStore: %v", err)
				}
				h.PushValueArray(propStore, StringValue(yNamed))
				h.PushValueArray(propStore, StringValue(ySym))
				h.SetObjectPropStore(arr, propStore)

				newStore, err := h.AllocValueArray(KindValueArray, 1024)
				if err != nil {
					t.Fatalf("newStore: %v", err)
				}
				h.ValueArrayHeader(newStore).InitLen = 1024
				h.StoreElem(newStore, 900, StringValue(yElem))
				h.ObjSetElems(arr, newStore)
				expectedNewStore = newStore
			}

			h.CollectMinor()
			if !h.IsLive(yElem) || !h.IsLive(yNamed) || !h.IsLive(ySym) {
				t.Fatalf("%s: lost child: elem=%v named=%v sym=%v",
					order, h.IsLive(yElem), h.IsLive(yNamed), h.IsLive(ySym))
			}
			if expectedNewStore != RefNull && !h.IsLive(expectedNewStore) {
				t.Fatal("new backing store died during minor GC")
			}
			for owner, cnt := range scanCounts {
				if cnt != 1 {
					t.Fatalf("%s: owner %#x scanned %d times, want 1", order, owner, cnt)
				}
			}
		})
	}
}

// TestHeapSmallAndCardedStores goes across the exact carding
// threshold: stores of 1, 511, 512 (uncarded) and 513 (carded) slots keep a
// young child written to the last slot alive via both single-slot and range
// writes, across two consecutive minor cycles, scanning each owner once per cycle.
func TestHeapSmallAndCardedStores(t *testing.T) {
	t.Parallel()

	for _, capSlots := range []uint32{1, 511, 512, 513} {
		capSlots := capSlots
		for _, useRange := range []bool{false, true} {
			useRange := useRange
			mode := "Single"
			if useRange {
				mode = "Range"
			}
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer h.Close()

				store, err := h.AllocValueArray(KindValueArray, capSlots)
				if err != nil {
					t.Fatalf("AllocValueArray(%d): %v", capSlots, err)
				}
				wantCarded := capSlots > CardThreshold
				if got := h.Header(store).IsCarded(); got != wantCarded {
					t.Fatalf("cap=%d IsCarded=%v, want %v", capSlots, got, wantCarded)
				}
				h.ValueArrayHeader(store).InitLen = capSlots
				h.TraceRoots = func(v *Visitor) { v.VisitRef(store) }

				// Promote to old.
				h.CollectMinor()

				// Run two consecutive minor cycles writing a fresh young child to the last slot.
				for cycle := 1; cycle <= 2; cycle++ {
					scans := 0
					h.OnRememberedScan = func(owner Ref) {
						if owner == store {
							scans++
						}
					}
					child, err := h.AllocFlatASCIIString("tail")
					if err != nil {
						t.Fatalf("child cycle %d: %v", cycle, err)
					}
					last := capSlots - 1
					if useRange {
						*h.ValueArraySlotPtr(store, last) = StringValue(child)
						h.StoreElemRange(store, last, last+1)
					} else {
						h.StoreElem(store, last, StringValue(child))
					}

					h.CollectMinor()
					if !h.IsLive(child) {
						t.Fatalf("cap=%d mode=%s cycle=%d: last-slot child died", capSlots, mode, cycle)
					}
					if scans != 1 {
						t.Fatalf("cap=%d mode=%s cycle=%d: scans=%d, want 1", capSlots, mode, cycle, scans)
					}
				}
			})
		}
	}
}

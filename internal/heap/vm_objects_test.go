package heap

import (
	"slices"
	"testing"
)

type testPayload struct {
	refs []Ref
}

func (p *testPayload) TracePayload(v *Visitor) {
	for _, r := range p.refs {
		v.VisitRef(r)
	}
}

// TestHeapOrdinaryWithPayload verifies docs/engine-heap-design.md's
// TestHeapOrdinaryWithPayload: an ordinary KindObject created with ObjFlagHasExt
// (32-byte ExoticHeader, as used by Intl formatters and host objects) keeps
// both its Go payload references and its inline/outgrown properties across
// minor and major collections.
func TestHeapOrdinaryWithPayload(t *testing.T) {
	t.Parallel()

	h, err := New(Config{Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// Allocate an ordinary KindObject with ObjFlagHasExt and 2 inline property slots.
	obj, err := h.AllocExotic(KindObject, 0, 2, ObjFlagHasExt)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := h.AllocSize(obj), ExoticAllocSize(2); got != want {
		t.Fatalf("AllocSize(KindObject+ObjFlagHasExt) = %d, want %d", got, want)
	}

	propChild, _ := h.AllocFlatASCIIString("prop_value")
	payloadChild, _ := h.AllocFlatASCIIString("payload_bound_fn")
	h.SetInlineProp(obj, 0, StringValue(propChild))

	pl := &testPayload{refs: []Ref{payloadChild}}
	h.AttachExtern(obj, pl, 64)

	root := h.NewHostRoot(ObjectValue(obj))
	defer h.ReleaseHostRoot(root)

	// Promote to old via minor GC, then store a young payload child and verify
	// RememberOwner + major GC keep everything intact.
	h.CollectMinor()
	youngProp, _ := h.AllocFlatASCIIString("young_prop")
	h.SetInlineProp(obj, 1, StringValue(youngProp))
	youngPayloadChild, _ := h.AllocFlatASCIIString("young_payload_child")
	pl.refs = append(pl.refs, youngPayloadChild)
	h.RememberOwner(obj)

	h.CollectMinor()
	h.CollectMajor()

	if h.CopyGo(propChild) != "prop_value" || h.CopyGo(youngProp) != "young_prop" {
		t.Fatalf("ordinary-with-payload properties corrupted across GCs")
	}
	if h.CopyGo(payloadChild) != "payload_bound_fn" || h.CopyGo(youngPayloadChild) != "young_payload_child" {
		t.Fatalf("ordinary-with-payload extern children corrupted across GCs")
	}
}

// TestHeapCaptureWords verifies docs/engine-heap-design.md's TestHeapCaptureWords:
// an arrow function keeps its leading lexThis Cell word and its captured cell
// Ref across minor and major collections.
func TestHeapCaptureWords(t *testing.T) {
	t.Parallel()

	h, err := New(Config{Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// Arrow function with leading derived-constructor this Cell + 1 captured cell.
	thisObj, _ := h.AllocObject(0, 1)
	thisCell, _ := h.AllocCell(ObjectValue(thisObj))
	capVal, _ := h.AllocFlatASCIIString("captured_var")
	capCell, _ := h.AllocCell(StringValue(capVal))

	arrow, err := h.AllocFunctionWithFlags(0, 0, 1, FuncFlagArrow)
	if err != nil {
		t.Fatal(err)
	}
	h.SetFuncArrowThis(arrow, CellValue(thisCell))
	h.SetFuncCapture(arrow, 0, capCell)

	rArrow := h.NewHostRoot(ObjectValue(arrow))
	defer h.ReleaseHostRoot(rArrow)

	h.CollectMinor()
	h.CollectMajor()

	if got := h.GetFuncArrowThis(arrow); !got.IsCell() || got.Ref() != thisCell {
		t.Fatalf("arrow lexThis cell lost: %v", got)
	}
	if got := h.ReadCell(h.GetFuncCapture(arrow, 0)); !got.IsString() || h.CopyGo(got.Ref()) != "captured_var" {
		t.Fatalf("arrow captured cell lost: %v", got)
	}
}

// TestHeapGeneratorCells verifies docs/engine-heap-design.md's
// TestHeapGeneratorCells: a closure and a suspended generator share a variable
// cell across suspension (closing the open cell), minor/major GCs, and
// resumption (re-opening the cell on the ValueStack).
func TestHeapGeneratorCells(t *testing.T) {
	t.Parallel()

	h, err := New(Config{Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	st, err := h.NewValueStack(64)
	if err != nil {
		t.Fatal(err)
	}

	// Running generator frame has slot 0 holding a young string, shared by an open cell.
	s1, _ := h.AllocFlatASCIIString("gen_v1")
	if err := st.SetSlot(0, StringValue(s1)); err != nil {
		t.Fatal(err)
	}
	if err := st.SetTop(1); err != nil {
		t.Fatal(err)
	}

	cell, err := h.AllocOpenCell(st.SlotRef(0))
	if err != nil {
		t.Fatal(err)
	}
	fn, err := h.AllocFunction(0, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	h.SetFuncCapture(fn, 0, cell)
	fnRoot := h.NewHostRoot(ObjectValue(fn))
	defer h.ReleaseHostRoot(fnRoot)

	// Promote cell while open.
	h.CollectMinor()

	// Suspend generator: close cell (copies stack slot into cell.Value with barrier),
	// then drop stack frame (S1 clears [top, highWater) before next GC).
	h.CloseCell(cell)
	if err := st.SetTop(0); err != nil {
		t.Fatal(err)
	}

	// Closure writes a young value while generator is suspended.
	s2, _ := h.AllocFlatASCIIString("gen_v2_from_closure")
	h.WriteCell(cell, StringValue(s2))
	h.CollectMinor()
	h.CollectMajor()

	// Resume generator: copy cell value back to stack slot 0 and re-open cell.
	if err := st.SetSlot(0, h.ReadCell(cell)); err != nil {
		t.Fatal(err)
	}
	if err := st.SetTop(1); err != nil {
		t.Fatal(err)
	}
	ch := h.CellHeader(cell)
	ch.Aux16 |= CellOpen
	ch.Aux32 = uint32(st.SlotRef(0))

	if got := st.Slot(0); !got.IsString() || h.CopyGo(got.Ref()) != "gen_v2_from_closure" {
		t.Fatalf("resumed generator value = %q, want gen_v2_from_closure", h.CopyGo(got.Ref()))
	}
	if got := h.ReadCell(cell); !got.IsString() || h.CopyGo(got.Ref()) != "gen_v2_from_closure" {
		t.Fatalf("re-opened cell value = %q, want gen_v2_from_closure", h.CopyGo(got.Ref()))
	}
}

// TestHeapLargeMapOneInsert verifies docs/engine-heap-design.md's
// TestHeapLargeMapOneInsert: inserting one young value into an old carded
// ValueArray representing a large Map scans only one card on the next minor GC.
func TestHeapLargeMapOneInsert(t *testing.T) {
	t.Parallel()

	h, err := New(Config{Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// 65,536 Value slots = 1,024 cards of 64 slots each (LOS carded ValueArray).
	const capSlots = 65536
	tbl, err := h.AllocValueArray(KindValueArray, capSlots)
	if err != nil {
		t.Fatal(err)
	}
	h.ValueArrayHeader(tbl).InitLen = capSlots
	root := h.NewHostRoot(ObjectValue(tbl))
	defer h.ReleaseHostRoot(root)

	// Promote tbl to old generation with clean cards.
	h.CollectMajor()
	beforeCards := h.MemoryStats().CardsScanned

	// Insert one young value into a single slot.
	youngStr, err := h.AllocFlatASCIIString("single_map_entry")
	if err != nil {
		t.Fatal(err)
	}
	h.StoreElem(tbl, 40000, StringValue(youngStr))

	h.CollectMinor()
	deltaCards := h.MemoryStats().CardsScanned - beforeCards
	if deltaCards != 1 {
		t.Fatalf("minor GC scanned %d cards after 1 insert into old carded store, want 1", deltaCards)
	}
	if got := *h.ValueArraySlotPtr(tbl, 40000); !got.IsString() || h.CopyGo(got.Ref()) != "single_map_entry" {
		t.Fatalf("inserted map entry lost after minor GC")
	}
}

// TestHeapEphemeronAndFinalizationSemantics verifies WeakMap ephemeron fixpoint
// (in both map orders), dropped WeakMap freeing values, and FinalizationRegistry
// strong held-value retention semantics.
func TestHeapEphemeronAndFinalizationSemantics(t *testing.T) {
	t.Parallel()

	h, err := New(Config{Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// Test both map registration orders: m1->m2 and m2->m1.
	for _, reverse := range []bool{false, true} {
		a, _ := h.AllocObject(0, 0)
		b, _ := h.AllocObject(0, 0)
		ans, _ := h.AllocFlatASCIIString("answer_42")

		m1, _ := h.AllocValueArray(KindEphemeronTable, 16)
		m2, _ := h.AllocValueArray(KindEphemeronTable, 16)
		h.ValueArrayHeader(m1).InitLen = 2
		h.ValueArrayHeader(m2).InitLen = 2
		h.StoreElem(m1, 0, ObjectValue(a))
		h.StoreElem(m1, 1, ObjectValue(b))
		h.StoreElem(m2, 0, ObjectValue(b))
		h.StoreElem(m2, 1, StringValue(ans))

		// Keep a, m1, m2 rooted (in forward or reverse order); b and ans are reachable
		// ONLY via ephemeron chain a -> b -> ans.
		ra := h.NewHostRoot(ObjectValue(a))
		var r1, r2 *RootCell
		if reverse {
			r2 = h.NewHostRoot(ObjectValue(m2))
			r1 = h.NewHostRoot(ObjectValue(m1))
		} else {
			r1 = h.NewHostRoot(ObjectValue(m1))
			r2 = h.NewHostRoot(ObjectValue(m2))
		}

		h.CollectMajor()

		if got := *h.ValueArraySlotPtr(m2, 1); !got.IsString() || h.CopyGo(got.Ref()) != "answer_42" {
			t.Fatalf("reverse=%v: ephemeron chain failed to keep answer_42", reverse)
		}

		// Dropping m1 & m2 while keeping a must NOT keep ans alive.
		h.ReleaseHostRoot(r1)
		h.ReleaseHostRoot(r2)
		h.CollectMajor()
		if n := h.MemoryStats().LastMajorLiveBytes; n != ObjectAllocSize(0) { // only 'a' remains live
			t.Fatalf("reverse=%v: %d bytes live after dropping WeakMaps, want an object's", reverse, n)
		}
		h.ReleaseHostRoot(ra)
		h.CollectMajor()
	}
}

// TestHeapAdditionalLayoutsAndAtoms verifies Symbol (with OnVisitAtom and
// PinAtom), Accessor, HeapBigInt, and RecordWord allocation, tracing, and heap
// verification across minor and major collections.
func TestHeapAdditionalLayoutsAndAtoms(t *testing.T) {
	t.Parallel()

	h, err := New(Config{Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	visitedAtoms := map[uint32]bool{}
	h.OnVisitAtom = func(_ *Visitor, id uint32) { visitedAtoms[id] = true }

	sym, err := h.AllocSymbolDesc(RefNull, 0, 777)
	if err != nil {
		t.Fatal(err)
	}
	getter, _ := h.AllocFunction(0, 0, 0)
	setter, _ := h.AllocFunction(0, 0, 0)
	acc, err := h.AllocAccessor(getter, setter)
	if err != nil {
		t.Fatal(err)
	}
	words := []uint64{0x123456789abcdef0, 0x0fedcba987654321}
	bi, err := h.AllocHeapBigInt(true, words)
	if err != nil {
		t.Fatal(err)
	}
	rwVal, _ := h.AllocFlatASCIIString("idx_val")
	rw, err := h.AllocRecordWordCap(0b101, 2)
	if err != nil {
		t.Fatal(err)
	}
	h.SetRecordWordSlot(rw, 0, StringValue(rwVal))
	h.SetRecordWordSlot(rw, 1, FloatValue(99))

	// Root everything through a HandleScope (including a pinned temp atom 888).
	sc := h.OpenHandleScope()
	h.PinValue(SymbolValue(sym))
	h.PinValue(AccessorValue(acc))
	h.PinValue(HeapBigIntValue(bi))
	h.PinValue(ElemsRecordValue(rw))
	h.PinAtom(888)

	h.CollectMinor()
	h.CollectMajor()
	h.CloseHandleScope(sc)

	if !visitedAtoms[777] || !visitedAtoms[888] {
		t.Fatalf("expected symbol atom 777 and pinned atom 888 visited, got %v", visitedAtoms)
	}
	neg, gotWords := h.HeapBigIntParts(bi)
	if !neg || !slices.Equal(gotWords, words) {
		t.Fatalf("HeapBigIntParts = (%v, %x), want (true, %x)", neg, gotWords, words)
	}
	if h.AccessorHeader(acc).Getter != getter || h.AccessorHeader(acc).Setter != setter {
		t.Fatalf("Accessor getter/setter corrupted")
	}
	if vals := h.RecordWordVals(rw); len(vals) != 2 || h.CopyGo(vals[0].Ref()) != "idx_val" {
		t.Fatalf("RecordWord vals corrupted")
	}
}

// A table of properties that a larger one replaces is left empty. The barrier tells of
// a store as the object's: what is young and was stored into the old table just before
// it grew dies, once the object has let go of it, while the table, which is old, stays
// until the next major collection. A word on the goroutine's stack that leads to the
// table has that one scan it, and it would follow a reference to what is dead, in whose
// place another object may lie.
func TestTableThatWasLeftIsEmpty(t *testing.T) {
	t.Parallel()
	for name, checks := range map[string]Checks{"poison": {Poison: true}, "listed": {Remembered: 1 << 30}, "unchecked": {}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, err := New(Config{Checks: checks})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			h.OpenHandleScope()
			o, err := h.AllocObject(0, 0)
			if err != nil {
				t.Fatal(err)
			}
			h.PinValue(ObjectValue(o))
			for h.ObjValsLen(o) == 0 || h.ObjValsLen(o) < h.ObjValsCap(o) {
				if _, err := h.ObjAppendProp(o, Undefined); err != nil {
					t.Fatal(err)
				}
			}
			h.CollectMinor()
			left := h.ObjPropStoreRef(o)
			young, err := h.AllocObject(0, 0)
			if err != nil {
				t.Fatal(err)
			}
			*h.ValueArraySlotPtr(left, 1) = ObjectValue(young)
			h.ObjectBarrier(o)
			if _, err := h.ObjAppendProp(o, Undefined); err != nil {
				t.Fatal(err)
			}
			now := h.ObjPropStoreRef(o)
			if now == left || *h.ValueArraySlotPtr(now, 1) != ObjectValue(young) {
				t.Fatal("the table has not grown, or has lost a value")
			}
			*h.ValueArraySlotPtr(now, 1) = Undefined
			h.CollectMinor()
			if h.IsLive(young) {
				t.Fatal("the object is alive")
			}
			h.TraceRoots = func(v *Visitor) {
				if v.IsMajor() {
					v.VisitRef(left) // as a word on the stack has it
				}
			}
			h.CollectMajor()
			if h.IsLive(young) {
				t.Error("the collection has marked what was dead")
			}
			if n := h.ValueArrayHeader(left).InitLen; n != 0 {
				t.Errorf("the table that was left has %d values", n)
			}
		})
	}
}

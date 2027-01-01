package heap

import (
	"math"
	"testing"
	"unsafe"
)

// TestHeapLayoutOffsets verifies every field offset and struct size of all
// engine-heap object layouts against docs/engine-heap-design.md so Go code,
// native handlers, and JIT emitters share one exact binary ABI.
func TestHeapLayoutOffsets(t *testing.T) {
	t.Parallel()

	check := func(name string, got, want uintptr) {
		t.Helper()
		if got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}

	// Common Header (8 B)
	check("Header.Kind", unsafe.Offsetof(Header{}.Kind), 0)
	check("Header.Flags", unsafe.Offsetof(Header{}.Flags), 1)
	check("Header.Aux16", unsafe.Offsetof(Header{}.Aux16), 2)
	check("Header.Aux32", unsafe.Offsetof(Header{}.Aux32), 4)
	check("sizeof(Header)", unsafe.Sizeof(Header{}), 8)

	// ObjectHeader (16 B)
	check("ObjectHeader.Vals", unsafe.Offsetof(ObjectHeader{}.Vals), 8)
	check("ObjectHeader.InlineCap", unsafe.Offsetof(ObjectHeader{}.InlineCap), 12)
	check("ObjectHeader.Valn", unsafe.Offsetof(ObjectHeader{}.Valn), 13)
	check("sizeof(ObjectHeader)", unsafe.Sizeof(ObjectHeader{}), 16)

	// ArrayHeader (32 B)
	check("ArrayHeader.Elems", unsafe.Offsetof(ArrayHeader{}.Elems), 16)
	check("ArrayHeader.Length", unsafe.Offsetof(ArrayHeader{}.Length), 20)
	check("ArrayHeader.ArrayLen", unsafe.Offsetof(ArrayHeader{}.ArrayLen), 24)
	check("ArrayHeader.DensifyAt", unsafe.Offsetof(ArrayHeader{}.DensifyAt), 28)
	check("sizeof(ArrayHeader)", unsafe.Sizeof(ArrayHeader{}), 32)

	// ExoticHeader (32 B)
	check("ExoticHeader.Elems", unsafe.Offsetof(ExoticHeader{}.Elems), 16)
	check("ExoticHeader.Length", unsafe.Offsetof(ExoticHeader{}.Length), 20)
	check("ExoticHeader.Extern", unsafe.Offsetof(ExoticHeader{}.Extern), 24)
	check("sizeof(ExoticHeader)", unsafe.Sizeof(ExoticHeader{}), 32)

	// FunctionHeader (48 B)
	check("FunctionHeader.Elems", unsafe.Offsetof(FunctionHeader{}.Elems), 16)
	check("FunctionHeader.Length", unsafe.Offsetof(FunctionHeader{}.Length), 20)
	check("FunctionHeader.Extern", unsafe.Offsetof(FunctionHeader{}.Extern), 24)
	check("FunctionHeader.Template", unsafe.Offsetof(FunctionHeader{}.Template), 32)
	check("FunctionHeader.FuncFlags", unsafe.Offsetof(FunctionHeader{}.FuncFlags), 36)
	check("FunctionHeader.Realm", unsafe.Offsetof(FunctionHeader{}.Realm), 44)
	check("sizeof(FunctionHeader)", unsafe.Sizeof(FunctionHeader{}), 48)

	// CellHeader (16 B)
	check("CellHeader.Value", unsafe.Offsetof(CellHeader{}.Value), 8)
	check("sizeof(CellHeader)", unsafe.Sizeof(CellHeader{}), 16)

	// ValueArrayHeader & RawArrayHeader (16 B)
	check("ValueArrayHeader.AllocCap", unsafe.Offsetof(ValueArrayHeader{}.AllocCap), 8)
	check("ValueArrayHeader.InitLen", unsafe.Offsetof(ValueArrayHeader{}.InitLen), 12)
	check("sizeof(ValueArrayHeader)", unsafe.Sizeof(ValueArrayHeader{}), 16)
	check("RawArrayHeader.ByteCap", unsafe.Offsetof(RawArrayHeader{}.ByteCap), 8)
	check("RawArrayHeader.ByteLen", unsafe.Offsetof(RawArrayHeader{}.ByteLen), 12)
	check("sizeof(RawArrayHeader)", unsafe.Sizeof(RawArrayHeader{}), 16)

	// String headers (16 B / 24 B / 32 B)
	check("StringHeader.Length", unsafe.Offsetof(StringHeader{}.Length), 8)
	check("StringHeader.ByteLen", unsafe.Offsetof(StringHeader{}.ByteLen), 12)
	check("sizeof(StringHeader)", unsafe.Sizeof(StringHeader{}), 16)
	check("ConsStringObj.Left", unsafe.Offsetof(ConsStringObj{}.Left), 16)
	check("ConsStringObj.Right", unsafe.Offsetof(ConsStringObj{}.Right), 20)
	check("sizeof(ConsStringObj)", unsafe.Sizeof(ConsStringObj{}), 24)
	check("ExternStringObj.DataPtr", unsafe.Offsetof(ExternStringObj{}.DataPtr), 16)
	check("ExternStringObj.Extern", unsafe.Offsetof(ExternStringObj{}.Extern), 24)
	check("ExternStringObj.Units16", unsafe.Offsetof(ExternStringObj{}.Units16), 28)
	check("sizeof(ExternStringObj)", unsafe.Sizeof(ExternStringObj{}), 32)
	check("AccessorObj.Getter", unsafe.Offsetof(AccessorObj{}.Getter), 8)
	check("AccessorObj.Setter", unsafe.Offsetof(AccessorObj{}.Setter), 12)
	check("sizeof(AccessorObj)", unsafe.Sizeof(AccessorObj{}), 16)

	// Immix blockHeader (512 B)
	check("sizeof(blockHeader)", unsafe.Sizeof(blockHeader{}), BlockHeaderSize)
}

// TestHeapNaNBoxIngress verifies that every reserved negative-NaN tag pattern
// (DataView, Float64Array, WebAssembly, or host float64 ingress) is
// canonicalized by FloatValue to CanonicalNaNBits and never decodes as a
// HeapRef, RecordNumber, ShortBigInt, or VirtualWord.
func TestHeapNaNBoxIngress(t *testing.T) {
	t.Parallel()

	patterns := []uint64{
		CanonicalNaNBits,
		TagBase,
		TagUndefined,
		TagNull,
		TagBool | 1,
		TagUninitialized,
		TagBase | 5<<32 | 0x12345678, // of no kind
		TagDeletedKey,
		TagRecordNumber | 0x00001234,
		TagHole,
		TagObject | 0x00000040,
		TagString | 0x00000080,
		TagSymbol | 0x000000C0,
		TagHeapBigInt | 0x00000100,
		TagAccessor | 0x00000140,
		TagCell | 0x00000180,
		TagElemsRecordSlot | 0x000001C0,
		TagWasmRef | 0x00000200,
		VirtualWordPrefix<<48 | 0x42,
		ShortBigIntBase | 0x12345,
		0xFFFF_FFFF_FFFF_FFFF,
		0x7FF0_0000_0000_0001, // signaling +NaN
		0xFFF0_0000_0000_0001, // signaling -NaN
	}

	for _, bits := range patterns {
		f := math.Float64frombits(bits)
		v := FloatValue(f)
		if uint64(v) != CanonicalNaNBits {
			t.Fatalf("FloatValue(bits=%#x) = %#x, want CanonicalNaNBits (%#x)", bits, uint64(v), CanonicalNaNBits)
		}
		if !v.IsNumber() || v.IsHeapRef() || v.IsRecordNumber() || v.IsShortBigInt() || v.IsVirtualWord() || v.IsReservedNaN() {
			t.Fatalf("canonicalized NaN %#x misclassified", uint64(v))
		}
	}
}

// TestHeapRawWordsNeverDecode verifies invariant S2 for spilled raw words on
// the value stack: zero-extended 32-bit integers/Refs/record numbers, canonical
// float64, 57-bit code/data addresses, and half-split 64-bit integers (even
// when the original 64-bit word matches any NaN-box tag) never decode as a
// HeapRef, RecordNumber, ShortBigInt, or VirtualWord.
func TestHeapRawWordsNeverDecode(t *testing.T) {
	t.Parallel()

	checkSafe := func(label string, word Value) {
		t.Helper()
		if word.IsHeapRef() || word.IsRecordNumber() || word.IsShortBigInt() || word.IsVirtualWord() || word.IsReservedNaN() {
			t.Fatalf("%s (%#x) decoded as tagged non-float word", label, uint64(word))
		}
	}

	// Zero-extended 32-bit values (int32, bool, Ref, record number).
	for _, u := range []uint32{0, 1, 0x7FFF_FFFF, 0x8000_0000, 0xFFFF_FFFF} {
		checkSafe("zero-extended u32", Value(uint64(u)))
	}

	// 57-bit addresses (highest bit 56 set -> 0x01FF_FFFF_FFFF_FFFF < TagBase).
	for _, addr := range []uint64{
		0x0000_7FFF_FFFF_FFF8, // 47-bit Linux user space
		0x0000_FFFF_FFFF_FFF8, // 48-bit
		0x00FF_FFFF_FFFF_FFF8, // 56-bit
		0x01FF_FFFF_FFFF_FFF8, // 57-bit Linux LA57 max user space
	} {
		checkSafe("57-bit address", Value(addr))
	}

	// Half-split 64-bit words (saved registers / unboxed int64) for every tag pattern.
	for _, raw64 := range []uint64{
		TagBase,
		TagObject | 0xABCD,
		TagRecordNumber | 99,
		ShortBigIntBase | 7,
		VirtualWordPrefix<<48 | 1,
		0xFFFF_FFFF_FFFF_FFFF,
	} {
		lo := Value(raw64 & 0xFFFF_FFFF)
		hi := Value(raw64 >> 32)
		checkSafe("half-split lo", lo)
		checkSafe("half-split hi", hi)
	}
}

// TestHeapTracedRefsMinorAndMajor verifies TracedRefTable (used by WebAssembly
// before D13):
//  1. Newly allocated TracedRefs ("new part") survive Minor GC without needing
//     a write barrier or full external graph walk.
//  2. Major GC keeps only TracedRefs visited via Visitor.VisitTracedRef, frees
//     unvisited slots, increments their generation so stale TracedRefs fail
//     ReadTracedRef deterministically, and collects the unreferenced heap object.
func TestHeapTracedRefsMinorAndMajor(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	keptObj, err := h.AllocObject(0, 1)
	if err != nil {
		t.Fatalf("AllocObject keptObj: %v", err)
	}
	droppedObj, err := h.AllocObject(0, 1)
	if err != nil {
		t.Fatalf("AllocObject droppedObj: %v", err)
	}

	trKept := h.AllocTracedRef(ObjectValue(keptObj))
	trDrop := h.AllocTracedRef(ObjectValue(droppedObj))

	// External graph holds ONLY trKept (trDrop was dropped from the external graph).
	h.TraceRoots = func(v *Visitor) {
		v.VisitTracedRef(trKept)
	}

	// Minor GC visits the new part (both trKept and trDrop) as roots.
	h.CollectMinor()
	if !h.IsLive(keptObj) || !h.IsLive(droppedObj) {
		t.Fatal("new TracedRef objects did not survive Minor GC")
	}
	if h.TracedRefsLiveCount() != 2 {
		t.Fatalf("TracedRefsLiveCount after Minor GC = %d, want 2", h.TracedRefsLiveCount())
	}

	// Major GC traces only trKept via TraceRoots, freeing trDrop and bumping its gen.
	h.CollectMajor()
	if !h.IsLive(keptObj) {
		t.Fatal("visited TracedRef object died during Major GC")
	}
	if h.IsLive(droppedObj) {
		t.Fatal("unvisited TracedRef object survived Major GC")
	}
	if h.TracedRefsLiveCount() != 1 {
		t.Fatalf("TracedRefsLiveCount after Major GC = %d, want 1", h.TracedRefsLiveCount())
	}
	if _, ok := h.ReadTracedRef(trDrop); ok {
		t.Fatal("stale TracedRef still readable after Major GC swept it")
	}
	if val, ok := h.ReadTracedRef(trKept); !ok || val != ObjectValue(keptObj) {
		t.Fatalf("ReadTracedRef(trKept) = (%#x, %v), want (%#x, true)", val, ok, ObjectValue(keptObj))
	}
}

// TestHeapWeakTableSweep verifies that a registered WeakTable sweeps dead
// entries on both Minor GC and Major GC while preserving entries whose Refs
// remain alive.
func TestHeapWeakTableSweep(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	wt := NewWeakTable[string](h)

	scope := h.OpenHandleScope()
	defer h.CloseHandleScope(scope)

	liveObj, err := h.AllocObject(0, 0)
	if err != nil {
		t.Fatalf("AllocObject liveObj: %v", err)
	}
	deadYoung, err := h.AllocObject(0, 0)
	if err != nil {
		t.Fatalf("AllocObject deadYoung: %v", err)
	}
	h.PinRef(liveObj)

	wt.Set("live", liveObj)
	wt.Set("dead", deadYoung)

	// Minor GC must sweep "dead" while keeping "live".
	h.CollectMinor()
	if _, ok := wt.Get("dead"); ok {
		t.Fatal("WeakTable did not sweep dead young entry on Minor GC")
	}
	if got, ok := wt.Get("live"); !ok || got != liveObj {
		t.Fatalf("WeakTable lost live entry on Minor GC: (%#x, %v)", got, ok)
	}

	// Unpin liveObj and run Major GC: "live" must now be swept too.
	h.CloseHandleScope(scope)
	h.CollectMajor()
	if wt.Len() != 0 {
		t.Fatalf("WeakTable.Len() = %d after Major GC dropped all objects, want 0", wt.Len())
	}
}

// TestHeapTracedRefReused: a slot that is free and taken again is another's:
// what still names it as it was is told that its value is gone, however often
// the slot is taken, and is never given the new one's.
func TestHeapTracedRefReused(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Poison: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var kept TracedRef
	h.TraceRoots = func(v *Visitor) { v.VisitTracedRef(kept) }
	var old []TracedRef
	for i := range 20 {
		tr := h.AllocTracedRef(FloatValue(float64(i)))
		if len(old) != 0 && tr.Slot != old[0].Slot {
			t.Fatalf("slot %d is taken, not %d again: the test tests nothing", tr.Slot, old[0].Slot)
		}
		for _, was := range old {
			if v, ok := h.ReadTracedRef(was); ok {
				t.Fatalf("a freed TracedRef gives %#x after its slot was taken again", v)
			}
		}
		if v, ok := h.ReadTracedRef(tr); !ok || v != FloatValue(float64(i)) {
			t.Fatalf("the slot's own TracedRef gives %#x, %v", v, ok)
		}
		// Visited by its last name, the slot is kept no longer.
		h.CollectMajor()
		if n := h.TracedRefsLiveCount(); n != 0 {
			t.Fatalf("%d slots are in use after a collection that came to none by its present name", n)
		}
		old, kept = append(old, tr), tr
	}
}

// TestHeapTracedRefsAskForACollection: slots are freed by a major collection
// alone, and the objects they name may be few and old: their number asks for
// one, so that a loop that hands the same object over ends with few of them.
func TestHeapTracedRefsAskForACollection(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 32 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	most := 0
	for range 20 * tracedLeast {
		h.AllocTracedRef(Undefined)
		h.Safepoint()
		most = max(most, h.TracedRefsLiveCount())
	}
	if most > 2*tracedLeast {
		t.Errorf("%d slots were in use at once, want no more than %d", most, 2*tracedLeast)
	}
}

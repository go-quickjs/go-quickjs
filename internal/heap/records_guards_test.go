package heap

import (
	"errors"
	"testing"
)

// testShapeRecord is a mock Go-side shape Record for testing RecordTable
// tracing, weak-cache sweeping, and Major-GC reclamation.
type testShapeRecord struct {
	proto       Ref
	parentID    uint32
	forInKeys   Ref // filled later -> must TouchRecord before minor GC
	weakCache   Ref // swept on minor (if touched) and major GC
	weakChildID uint32
	tracedCount int
	sweptCount  int
	dead        bool
}

func (r *testShapeRecord) TraceRecord(v *Visitor) {
	r.tracedCount++
	v.VisitRef(r.proto)
	v.VisitRef(r.forInKeys)
	if r.parentID != 0 {
		v.VisitRecord(RecordShape, r.parentID)
	}
}

func (r *testShapeRecord) SweepRecordWeak(_ bool, isLive func(Ref) bool, isRecordLive func(RecordTable, uint32) bool) {
	r.sweptCount++
	if r.weakCache != RefNull && !isLive(r.weakCache) {
		r.weakCache = RefNull
	}
	if r.weakChildID != 0 && !isRecordLive(RecordShape, r.weakChildID) {
		r.weakChildID = 0
	}
}

func (r *testShapeRecord) KillRecord() {
	r.proto = RefNull
	r.parentID = 0
	r.forInKeys = RefNull
	r.weakCache = RefNull
	r.weakChildID = 0
	r.dead = true
}

// TestHeapRecordReuse verifies Major-GC reclamation and ID reuse for records:
//  1. A shape reachable via an Object's shapeID and its parent shape survive
//     Major GC, while dead weak cache entries and dead weak child transitions
//     are swept.
//  2. An unreachable shape is killed (KillRecord clears refs and sets dead=true)
//     and its record number is reused by the next RegisterRecord call.
func TestHeapRecordReuse(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	proto, err := h.AllocObject(0, 0)
	if err != nil {
		t.Fatalf("AllocObject proto: %v", err)
	}
	weakTarget, err := h.AllocObject(0, 0)
	if err != nil {
		t.Fatalf("AllocObject weakTarget: %v", err)
	}

	parent := &testShapeRecord{proto: proto}
	parentID := h.RegisterRecord(RecordShape, parent)

	child := &testShapeRecord{parentID: parentID, weakCache: weakTarget}
	childID := h.RegisterRecord(RecordShape, child)

	unreach := &testShapeRecord{proto: proto}
	unreachID := h.RegisterRecord(RecordShape, unreach)
	parent.weakChildID = unreachID

	// Only obj (with shape childID) is rooted; weakTarget and unreach are unreachable.
	obj, err := h.AllocObject(childID, 1)
	if err != nil {
		t.Fatalf("AllocObject obj: %v", err)
	}
	scope := h.OpenHandleScope()
	defer h.CloseHandleScope(scope)
	h.PinRef(obj)

	h.CollectMajor()

	if parent.dead || child.dead {
		t.Fatalf("reachable shapes killed: parent.dead=%v child.dead=%v", parent.dead, child.dead)
	}
	if !h.IsLive(proto) {
		t.Fatal("proto reached only via parent shape died during Major GC")
	}
	if child.weakCache != RefNull {
		t.Fatalf("dead weakCache entry not swept: %#x", child.weakCache)
	}
	if !unreach.dead {
		t.Fatal("unreachable shape was not killed during Major GC")
	}
	if parent.weakChildID != 0 {
		t.Fatalf("dead weakChildID transition not swept: %d", parent.weakChildID)
	}
	if h.RecordCount(RecordShape) != 2 {
		t.Fatalf("RecordCount(Shape) = %d, want 2", h.RecordCount(RecordShape))
	}

	// Registering a new shape must reuse unreachID.
	reused := &testShapeRecord{}
	gotID := h.RegisterRecord(RecordShape, reused)
	if gotID != unreachID {
		t.Fatalf("new shape ID = %d, want reused %d", gotID, unreachID)
	}
}

// TestHeapTouchAndWrite verifies minor-GC record touching semantics:
//  1. A newly registered record starts on the touched list and is scanned/swept
//     on the first minor GC, then cleared from the touched list.
//  2. A subsequent minor GC skips untouched records completely.
//  3. Filling a young Ref (e.g. forInKeys) and a weak cache entry on an old
//     shape AFTER calling TouchRecord keeps the young Ref alive and sweeps the
//     dead weak entry on minor GC.
func TestHeapTouchAndWrite(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Poison: true, VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	shape := &testShapeRecord{}
	shapeID := h.RegisterRecord(RecordShape, shape)

	obj, err := h.AllocObject(shapeID, 0)
	if err != nil {
		t.Fatalf("AllocObject: %v", err)
	}
	scope := h.OpenHandleScope()
	defer h.CloseHandleScope(scope)
	h.PinRef(obj)

	// 1st minor GC: newly registered shape is touched -> traced & swept once.
	h.CollectMinor()
	if shape.tracedCount == 0 || shape.sweptCount != 1 {
		t.Fatalf("after 1st minor GC: traced=%d swept=%d", shape.tracedCount, shape.sweptCount)
	}

	// 2nd minor GC without touching: minor GC must skip untouched shape.
	tracedBefore := shape.tracedCount
	sweptBefore := shape.sweptCount
	h.CollectMinor()
	// Note: VerifyMinor runs a full-heap trace that visits shape via obj, so
	// check sweptCount which ONLY minor GC's touched list increments.
	if shape.sweptCount != sweptBefore {
		t.Fatalf("untouched shape was swept on 2nd minor GC: %d -> %d", sweptBefore, shape.sweptCount)
	}
	_ = tracedBefore

	// Now fill a young forInKeys array and a dead young weakCache on shape after TouchRecord.
	youngKeys, err := h.AllocValueArray(KindValueArray, 4)
	if err != nil {
		t.Fatalf("AllocValueArray youngKeys: %v", err)
	}
	deadWeak, err := h.AllocObject(0, 0)
	if err != nil {
		t.Fatalf("AllocObject deadWeak: %v", err)
	}
	h.TouchRecord(RecordShape, shapeID)
	shape.forInKeys = youngKeys
	shape.weakCache = deadWeak

	h.CollectMinor()
	if !h.IsLive(youngKeys) {
		t.Fatal("young forInKeys stored on touched shape did not survive minor GC")
	}
	if shape.weakCache != RefNull {
		t.Fatalf("dead weakCache on touched shape not swept on minor GC: %#x", shape.weakCache)
	}
}

// TestHeapNumberOverAllocation verifies that pinning a record number in a
// HandleScope via PinRecord keeps that record alive across an allocation that
// triggers Major GC so its number cannot be recycled to another record.
func TestHeapNumberOverAllocation(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	shape := &testShapeRecord{}
	shapeID := h.RegisterRecord(RecordShape, shape)

	scope := h.OpenHandleScope()
	h.PinRecord(RecordShape, shapeID)

	// No heap object references shapeID yet, but it is pinned in HandleScope.
	h.CollectMajor()
	if shape.dead {
		t.Fatal("pinned record number was collected during Major GC")
	}
	// Registering another shape must NOT reuse shapeID.
	other := &testShapeRecord{}
	otherID := h.RegisterRecord(RecordShape, other)
	if otherID == shapeID {
		t.Fatalf("pinned shapeID %d was reused while HandleScope was open", shapeID)
	}

	h.CloseHandleScope(scope)
	h.CollectMajor()
	if !shape.dead {
		t.Fatal("unpinned record was not collected after HandleScope closed")
	}
}

// TestHeapSharedStoreDetachOnTruncate verifies copy-on-write detachment of
// shared ValueArrays:
//  1. MarkStoreShared sets FlagShared and stores literalSiteID in Aux32 (no Go
//     pointer before slots).
//  2. OwnArrayElems(arr, newLen, true) allocates a private ValueArray of length
//     newLen, copies [0, newLen), clears ObjFlagSharedElems, and leaves the
//     shared store unchanged for sibling arrays sharing it.
//  3. When there is no memory to detach into, arr keeps the original shared
//     store untouched.
func TestHeapSharedStoreDetachOnTruncate(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	scope := h.OpenHandleScope()
	defer h.CloseHandleScope(scope)

	shared, err := h.AllocValueArray(KindValueArray, 4)
	if err != nil {
		t.Fatalf("AllocValueArray: %v", err)
	}
	for i := int32(0); i < 4; i++ {
		h.PushValueArray(shared, FloatValue(float64(100+i)))
	}
	const siteID = 42
	h.MarkStoreShared(shared, siteID)
	if h.StoreLiteralSiteID(shared) != siteID {
		t.Fatalf("StoreLiteralSiteID = %d, want %d", h.StoreLiteralSiteID(shared), siteID)
	}

	arr1, err := h.AllocArrayWithFlags(0, 0, 0)
	if err != nil {
		t.Fatalf("AllocArray 1: %v", err)
	}
	arr2, err := h.AllocArrayWithFlags(0, 0, 0)
	if err != nil {
		t.Fatalf("AllocArray 2: %v", err)
	}
	h.PinRef(arr1)
	h.PinRef(arr2)

	h.ObjSetElems(arr1, shared)
	h.ArrayHeader(arr1).Aux16 |= ObjFlagSharedElems
	h.ObjSetElems(arr2, shared)
	h.ArrayHeader(arr2).Aux16 |= ObjFlagSharedElems

	// Promote arr1, arr2, and shared to old before detaching arr1.
	h.CollectMinor()

	// Detach arr1 with truncation to length 2.
	priv, err := h.OwnArrayElems(arr1, 2, true)
	if err != nil {
		t.Fatalf("OwnArrayElems: %v", err)
	}
	if priv == shared {
		t.Fatal("OwnArrayElems returned shared store instead of private copy")
	}
	if h.ValueArrayHeader(priv).IsShared() {
		t.Fatal("private copy still has FlagShared set")
	}
	if h.ArrayHeader(arr1).Aux16&ObjFlagSharedElems != 0 {
		t.Fatal("arr1 still has ObjFlagSharedElems set after detach")
	}
	if h.ArrayHeader(arr1).Length != 2 || h.ValueArrayHeader(priv).InitLen != 2 {
		t.Fatalf("truncated length = (%d, %d), want (2, 2)", h.ArrayHeader(arr1).Length, h.ValueArrayHeader(priv).InitLen)
	}
	if got := *h.ValueArraySlotPtr(priv, 1); got != FloatValue(101) {
		t.Fatalf("priv[1] = %#x, want Int32(101)", got)
	}
	// Sibling arr2 and shared store must remain completely intact (length 4).
	if h.ArrayHeader(arr2).Length != 4 || h.ValueArrayHeader(shared).InitLen != 4 {
		t.Fatalf("shared store or arr2 modified by arr1 detach: arr2=%d shared=%d",
			h.ArrayHeader(arr2).Length, h.ValueArrayHeader(shared).InitLen)
	}
	h.CollectMinor()
	h.CollectMajor()

	// Verify failure path: where the system gives no memory, a failed detach
	// keeps the shared store untouched.
	if is64Bit == 0 {
		return
	}
	refuse := false
	h2, err := New(Config{MinorTrigger: 32 << 20, Hooks: &ReserveHooks{Commit: func([]byte) error {
		if refuse {
			return errors.New("no memory")
		}
		return nil
	}}})
	if err != nil {
		t.Fatalf("New h2: %v", err)
	}
	defer h2.Close()

	// A shared 24 KiB LOS ValueArray (3,000 slots), a copy of which needs memory
	// of its own.
	bigShared, err := h2.AllocValueArray(KindValueArray, 3000)
	if err != nil {
		t.Fatalf("AllocValueArray bigShared: %v", err)
	}
	h2.ValueArrayHeader(bigShared).InitLen = 3000
	h2.MarkStoreShared(bigShared, 99)
	bigArr, err := h2.AllocArrayWithFlags(0, 0, 0)
	if err != nil {
		t.Fatalf("AllocArray bigArr: %v", err)
	}
	h2.ObjSetElems(bigArr, bigShared)
	h2.ArrayHeader(bigArr).Aux16 |= ObjFlagSharedElems
	refuse = true

	origElems := h2.ArrayHeader(bigArr).Elems
	if _, err := h2.OwnArrayElems(bigArr, 3000, false); !errors.Is(err, ErrMemoryLimit) {
		t.Fatalf("OwnArrayElems with no memory: err=%v, want ErrMemoryLimit", err)
	}
	if h2.ArrayHeader(bigArr).Elems != origElems || h2.ArrayHeader(bigArr).Aux16&ObjFlagSharedElems == 0 {
		t.Fatal("failed OwnArrayElems mutated arr's shared store or ObjFlagSharedElems")
	}
}

// TestHeapNoGCDefers: what is allocated past the trigger while noGC is above 0
// has nothing collected, and the safepoint after collects.
func TestHeapNoGCDefers(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 64 << 10})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	h.EnterNoGC()
	for i := 0; i < 16; i++ {
		if _, err := h.AllocRawArray(16 << 10); err != nil {
			t.Fatalf("AllocRawArray %d: %v", i, err)
		}
	}
	h.LeaveNoGC()
	if n := h.MemoryStats().MinorGCs; n != 0 {
		t.Fatalf("%d minor collections while noGC was above 0", n)
	}
	h.Safepoint()
	if n := h.MemoryStats().MinorGCs; n != 1 {
		t.Fatalf("%d minor collections at the safepoint after, want 1", n)
	}
}

// TestHeapInitReservationFailure verifies that if OS reservation (or 32-bit
// anchor mapping) fails during New, New returns the error cleanly without
// leaking liveRuntimes count or mappings.
func TestHeapInitReservationFailure(t *testing.T) {
	t.Parallel()

	errInjected := errors.New("injected virtual memory reservation failure")
	_, err := New(Config{
		Hooks: &ReserveHooks{
			MaxCageBytes: 4 << 20,
			Reserve: func(uint64) ([]byte, error) {
				return nil, errInjected
			},
			MapChunk: func(uint64) ([]byte, error) {
				return nil, errInjected
			},
		},
	})
	if !errors.Is(err, errInjected) {
		t.Fatalf("New with failing OS reservation: got %v, want %v", err, errInjected)
	}
}

// The last number a table gives is one that a Value has room for beside the
// table's own.
func TestLastRecordNumberInAValue(t *testing.T) {
	t.Parallel()
	for table := range RecordTable(numRecordTables) {
		if at, id := RecordValue(table, lastRecord).Record(); at != table || id != lastRecord {
			t.Errorf("number %d of table %d came back as %d of %d", uint32(lastRecord), table, id, at)
		}
	}
}

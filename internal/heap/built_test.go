package heap

import (
	"runtime"
	"slices"
	"testing"
)

// TestBuiltIsOld has something built for the host: a chain of objects over
// several blocks, one of them with a payload, a store too large for a block,
// and a record. One of the objects refers to a young one made before, which is
// old with them. The next minor collection marks none of it, and one after a
// store into what was built keeps what was stored. So it is where no stack is read.
func TestBuiltIsOld(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]Config{
		"checked":            {Checks: Checks{Poison: true, VerifyMinor: true, VerifyHeap: true}},
		"unchecked":          {},
		"the stack not read": {NoStackScan: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testBuiltIsOld(t, cfg)
		})
	}
}

func testBuiltIsOld(t *testing.T, cfg Config) {
	cfg.MinorTrigger = 32 << 20
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	object := func() Ref {
		t.Helper()
		ref, err := h.AllocObject(1, 2)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	array := func(n uint32) Ref {
		t.Helper()
		ref, err := h.AllocValueArray(KindValueArray, n)
		if err != nil {
			t.Fatal(err)
		}
		h.ValueArrayHeader(ref).InitLen = n
		return ref
	}
	before, dead := object(), object()

	h.EnterNoGC()
	from := h.BeginBuilt()
	top := object()
	last := top
	var built []Ref
	for range 4000 {
		ref := object()
		h.ObjStoreProp(ref, 0, Undefined)
		h.ObjSetValn(ref, 2)
		h.ObjStoreProp(ref, 0, ObjectValue(last))
		built = append(built, ref)
		last = ref
	}
	large := array(3000)
	for i := range uint32(3000) {
		h.StoreElem(large, i, Undefined)
	}
	h.StoreElem(large, 2999, ObjectValue(built[7]))
	h.ObjSetValn(top, 2)
	h.ObjStoreProp(top, 0, ObjectValue(before))
	id := h.RegisterRecord(RecordShape, &testShapeRecord{proto: built[5], weakCache: built[6]})
	weak := &testShapeRecord{weakCache: dead}
	h.RegisterRecord(RecordShape, weak)
	root := h.NewHostRoot(ObjectValue(last))
	h.EndBuilt(from, root)
	h.LeaveNoGC()

	for _, ref := range []Ref{top, built[0], built[3999], large, before} {
		if h.IsYoung(ref) {
			t.Errorf("%#x is young", ref)
		}
	}
	if h.records[RecordShape].slots[id].touched {
		t.Error("the record is the next collection's to look at")
	}
	h.CollectMinor()
	if got := h.MemoryStats().MinorSurvivorBytes; got != 0 {
		t.Errorf("the minor collection marked %d bytes, want none", got)
	}
	if weak.weakCache != RefNull {
		t.Error("a record keeps the weak reference to an object that is gone")
	}
	if h.IsLive(dead) || !h.IsLive(before) {
		t.Errorf("live: %v for an object nothing refers to, %v for one that what was built refers to", h.IsLive(dead), h.IsLive(before))
	}

	stored := object()
	h.ObjStoreProp(built[9], 1, ObjectValue(stored))
	h.CollectMinor()
	if !h.IsLive(stored) || h.Header(stored).Kind != KindObject {
		t.Error("a minor collection lost what was stored in an object that was built")
	}
	h.CollectMajor()
	// The large object's memory may be the system's again: its header is not read.
	kept := slices.ContainsFunc(h.oldLOS, func(e *losEntry) bool { return e.ref == large })
	if !h.IsLive(stored) || !h.IsLive(built[0]) || !h.IsLive(before) || kept {
		t.Error("a major collection keeps something else than what the root leads to")
	}
	runtime.KeepAlive(root)
}

// TestBuiltStoresOfOthers has objects made before something is built given, as
// it is, property tables that hold young objects: one that is old by then, one
// that is young. The tables are old with what was built, whose own objects have
// theirs looked through; theirs are the next collection's to look at, by the
// barrier and by their object's age.
func TestBuiltStoresOfOthers(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Poison: true, VerifyMinor: true, VerifyHeap: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	object := func() Ref {
		t.Helper()
		ref, err := h.AllocObject(1, 0)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	var held []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, ref := range held {
			v.VisitRef(ref)
		}
	}
	old := object()
	held = append(held, old)
	h.CollectMinor()
	young := object()
	held = append(held, young)
	h.EnterNoGC()
	from := h.BeginBuilt()
	top := object()
	var stored []Ref
	for _, owner := range []Ref{old, young, top} {
		for range 100 { // past what a table has cards for
			stored = append(stored, object())
			if _, err := h.ObjAppendProp(owner, ObjectValue(stored[len(stored)-1])); err != nil {
				t.Fatal(err)
			}
		}
	}
	root := h.NewHostRoot(ObjectValue(top))
	h.EndBuilt(from, root)
	h.LeaveNoGC()
	var later []Ref
	for _, owner := range []Ref{old, young, top} {
		later = append(later, object())
		h.ObjStoreProp(owner, 7, ObjectValue(later[len(later)-1]))
	}
	h.CollectMinor()
	h.CollectMinor()
	for i, ref := range append(stored, later...) {
		if !h.IsLive(ref) && i%100 != 7 {
			t.Fatalf("object %d of a property table is gone", i)
		}
	}
	h.CollectMajor()
	runtime.KeepAlive(root)
}

// TestEndBuiltSkippedDuringSteps verifies that EndBuilt skips tenure while an
// incremental major mark is open (h.steps.on), keeping newly touched records
// on h.touchedRecords with s.touched set so the next minor GC hands them on.
func TestEndBuiltSkippedDuringSteps(t *testing.T) {
	t.Parallel()
	h, err := New(Config{
		MinorTrigger: 32 << 20,
		Steps:        StepMode{On: true, Small: true, Objects: 1},
		Checks:       Checks{Poison: true, VerifyMinor: true, VerifyHeap: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	obj, err := h.AllocObject(1, 0)
	if err != nil {
		t.Fatal(err)
	}
	rec := &testShapeRecord{proto: obj}
	id := h.RegisterRecord(RecordShape, rec)
	h.TraceRoots = func(v *Visitor) {
		v.VisitRef(obj)
		v.VisitRecord(RecordShape, id)
	}
	h.CollectMajor()
	// Start an incremental major mark and verify h.steps.on is active.
	h.steps.on = true
	h.EnterNoGC()
	from := h.BeginBuilt()
	h.TouchRecord(RecordShape, id)
	top, err := h.AllocObject(1, 0)
	if err != nil {
		t.Fatal(err)
	}
	root := h.NewHostRoot(ObjectValue(top))
	h.EndBuilt(from, root)
	h.LeaveNoGC()

	if !h.records[RecordShape].slots[id].touched {
		t.Error("EndBuilt cleared s.touched while an incremental mark was open")
	}
	if !h.IsYoung(top) {
		t.Error("EndBuilt tenured objects while an incremental mark was open")
	}
	h.steps.on = false
	runtime.KeepAlive(root)
}

// TestMakingIsNoGrowth: what was there as the making of a heap's runtime ended is what its
// growth is measured against, until a major collection has found what is alive.
func TestMakingIsNoGrowth(t *testing.T) {
	t.Parallel()
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	for range 64 {
		if _, err := h.AllocValueArray(KindValueArray, 500); err != nil {
			t.Fatal(err)
		}
	}
	h.externs.goBytes += 1000
	defer func() { h.externs.goBytes -= 1000 }()
	made, least := h.built().bytes, h.cfg.MajorMinBytes
	if made < 64*500*ValueSize+1000 || h.lastInUse() != 0 {
		t.Fatalf("%d bytes are made, and %d were there last", made, h.lastInUse())
	}
	h.EndMaking()
	own := made - h.recordBytes
	if last := h.lastInUse(); last != made || h.madeAll() != h.hostRoots.madeThen {
		t.Errorf("once it is made %d bytes were there last, want %d, and %d have been made since, want none", last, made, h.madeAll()-h.hostRoots.madeThen)
	}
	if h.dueAt(own+least-1, h.recordBytes) || !h.dueAt(own+least, h.recordBytes) {
		t.Errorf("a major collection is due once the heap has grown by %d: %v, and by one byte less: %v; want the first alone", least, h.dueAt(own+least, h.recordBytes), h.dueAt(own+least-1, h.recordBytes))
	}
	h.CollectMajor()
	if last := h.lastInUse(); last != h.inUse() {
		t.Errorf("after a major collection %d bytes were there last, want the %d that it left", last, h.inUse())
	}
}

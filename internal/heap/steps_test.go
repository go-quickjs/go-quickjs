package heap

import (
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// stepsHeap is a heap that marks in steps, small as it is, and looks at each,
// with an array of 100 slots held by a handle.
func stepsHeap(t *testing.T, mode StepMode) (*Heap, Ref) {
	t.Helper()
	mode.On, mode.Small = true, true
	h, err := New(Config{Checks: Checks{Poison: true}, Steps: mode})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	h.OpenHandleScope()
	root := stepsArray(t, h, KindValueArray, 100)
	h.PinValue(ObjectValue(root))
	return h, root
}

func stepsArray(t *testing.T, h *Heap, kind Kind, n uint32) Ref {
	t.Helper()
	a, err := h.AllocValueArray(kind, n)
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		h.StoreElem(a, i, Undefined)
	}
	h.ValueArrayHeader(a).InitLen = n
	return a
}

// minorOnly makes a minor collection with no step after it.
func (h *Heap) minorOnly() {
	h.steps.hold = true
	h.CollectMinor()
	h.steps.hold = false
}

// markOpened opens a mark and has it reach all there is. One that the heap has open
// by itself is ended first.
func (h *Heap) markOpened() {
	h.minorOnly()
	if h.steps.on {
		h.lastStep()
	}
	h.openMark()
	for h.steps.marksLeft() {
		h.step(stepLeast)
	}
}

// The mark that one in steps is compared with goes by the words of the
// goroutine's stack that the last step read. A word that is another by then,
// as each address of the stack in it is once the stack has grown, had the
// comparison say that the steps missed what it looks like a reference to.
func TestStepsComparedByTheSameStack(t *testing.T) {
	t.Parallel()
	h, _ := stepsHeap(t, StepMode{})
	if !h.ScansStack() {
		t.Skip("the heap does not read the stack")
	}
	h.InFrame = func() bool { return true }
	word := [1]uintptr{1}
	hidden, looks := scanOldAndDead(t, h), 0
	_, top := goStackTop() // from which the word is as far wherever the stack is moved
	far := top - uintptr(unsafe.Pointer(&word))
	scanWipe()
	h.TraceRoots = func(*Visitor) {}
	h.TraceLast = func(*Visitor, func()) {
		looks++
		_, top := goStackTop()
		scanPoke(top-far, uintptr(^hidden))
	}
	h.markOpened()
	h.minorOnly()
	h.lastStep()
	if looks != 2 {
		t.Errorf("what is marked last was asked for %d times, want by the last step and by the comparison", looks)
	}
	if scanUse(&word); word[0] == 1 {
		t.Error("the word was not written")
	}
}

// scanOldAndDead makes an old object that nothing refers to, and returns its
// reference inverted, which looks like none.
//
//go:noinline
func scanOldAndDead(t *testing.T, h *Heap) uint64 {
	scope := h.OpenHandleScope()
	defer h.CloseHandleScope(scope)
	old := stepsArray(t, h, KindValueArray, 4)
	h.PinValue(ObjectValue(old))
	h.minorOnly()
	return ^uint64(old)
}

//go:noinline
func scanUse(*[1]uintptr) {}

// scanPoke writes w to the goroutine's stack at the address at. Checkptr takes
// an address made of a number for none.
//
//go:nocheckptr
//go:norace
//go:noinline
func scanPoke(at, w uintptr) { *(*uintptr)(unsafe.Add(unsafe.Pointer(nil), at)) = w }

// A store into an object that an open mark has been through is found by the
// look after a step where no barrier told of it, and the mark comes to what was
// stored where one did: in each place an object, or a record, has for a
// reference.
func TestStepsHearOfStores(t *testing.T) {
	t.Parallel()
	type holders struct {
		obj, grown, arr, carded, large, cell, fn, ext Ref
		payload                                       *testPayload
		rec                                           *testShapeRecord
		recID                                         uint32
	}
	raw := func(h *Heap, store Ref, i uint32, v Ref) { *h.ValueArraySlotPtr(store, i) = ObjectValue(v) }
	for name, c := range map[string]struct {
		store func(h *Heap, e *holders, v Ref)
		tell  func(h *Heap, e *holders)
	}{
		"inline property": {func(h *Heap, e *holders, v Ref) {
			*(*Value)(h.cage.ptrAt(h.ObjectHeader(e.obj).Vals)) = ObjectValue(v)
		}, func(h *Heap, e *holders) { h.ObjectBarrier(e.obj) }},
		"property of a table": {func(h *Heap, e *holders, v Ref) { raw(h, h.ObjPropStoreRef(e.grown), 9, v) },
			func(h *Heap, e *holders) { h.ObjectBarrier(e.grown) }},
		"element": {func(h *Heap, e *holders, v Ref) { raw(h, e.arr, 3, v) },
			func(h *Heap, e *holders) { h.ElementBarrierRef(e.arr, 3) }},
		"element of many": {func(h *Heap, e *holders, v Ref) { raw(h, e.carded, 700, v) },
			func(h *Heap, e *holders) { h.ElementBarrierRef(e.carded, 700) }},
		"element of more than a step scans": {func(h *Heap, e *holders, v Ref) { raw(h, e.large, 2, v) },
			func(h *Heap, e *holders) { h.ElementBarrierRef(e.large, 2) }},
		"captured variable": {func(h *Heap, e *holders, v Ref) { h.CellHeader(e.cell).Value = ObjectValue(v) },
			func(h *Heap, e *holders) { h.ObjectBarrier(e.cell) }},
		"function's capture": {func(h *Heap, e *holders, v Ref) {
			*(*Ref)(unsafe.Add(h.cage.ptrAt(e.fn), FunctionHdrSize)) = v
		}, func(h *Heap, e *holders) { h.ObjectBarrier(e.fn) }},
		"payload": {func(h *Heap, e *holders, v Ref) { e.payload.refs = append(e.payload.refs, v) },
			func(h *Heap, e *holders) { h.ObjectBarrier(e.ext) }},
		"record": {func(h *Heap, e *holders, v Ref) { e.rec.forInKeys = v },
			func(h *Heap, e *holders) { h.TouchRecord(RecordShape, e.recID) }},
	} {
		for _, told := range []bool{false, true} {
			t.Run(name+map[bool]string{false: ", untold", true: ", told"}[told], func(t *testing.T) {
				t.Parallel()
				h, root := stepsHeap(t, StepMode{})
				n := uint32(0)
				held := func(ref Ref, err error) Ref {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
					h.StoreElem(root, n, ObjectValue(ref))
					n++
					return ref
				}
				e := &holders{payload: &testPayload{}, rec: &testShapeRecord{}}
				e.recID = h.RegisterRecord(RecordShape, e.rec)
				e.obj = held(h.AllocObject(e.recID, 2))
				h.SetInlineProp(e.obj, 0, Undefined)
				e.grown = held(h.AllocObject(0, 0))
				for range 20 {
					if _, err := h.ObjAppendProp(e.grown, Undefined); err != nil {
						t.Fatal(err)
					}
				}
				e.arr = held(stepsArray(t, h, KindValueArray, 8), nil)
				e.carded = held(stepsArray(t, h, KindValueArray, 1000), nil)
				e.large = held(stepsArray(t, h, KindValueArray, 3*stepLargeArray), nil)
				e.cell = held(h.AllocCell(Undefined))
				e.fn = held(h.AllocFunction(0, 0, 1))
				e.ext = held(h.AllocExotic(KindObject, 0, 0, ObjFlagHasExt))
				h.AttachExtern(e.ext, e.payload, 64)
				h.markOpened()

				v, err := h.AllocObject(0, 0)
				if err != nil {
					t.Fatal(err)
				}
				h.PinValue(ObjectValue(v)) // which the last step alone reads
				h.minorOnly()
				if c := h.Header(v).Color(); c == h.alsoLive {
					t.Fatal("the mark has reached an object that nothing it knows refers to")
				}
				c.store(h, e, v)
				if told {
					c.tell(h, e)
				}
				h.minorOnly()
				found := ""
				func() {
					defer func() {
						if p := recover(); p != nil {
							found = p.(string)
						}
					}()
					h.checkStep()
				}()
				if told && found != "" || !told && !strings.Contains(found, "not reached") {
					t.Fatalf("the look after a step found %q", found)
				}
				if told {
					h.CollectMajor()
					if !h.IsLive(v) {
						t.Error("the object is dead")
					}
				}
			})
		}
	}
}

// A store that no barrier told of, and no look after a step, is found at the end
// of a mark, which is compared with one at a stroke.
func TestStepsAreCompared(t *testing.T) {
	t.Parallel()
	for _, told := range []bool{false, true} {
		h, root := stepsHeap(t, StepMode{})
		h.markOpened()
		scope := h.OpenHandleScope()
		o, err := h.AllocObject(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		h.PinValue(ObjectValue(o))
		h.minorOnly()
		h.CloseHandleScope(scope)
		*h.ValueArraySlotPtr(root, 7) = ObjectValue(o)
		if told {
			h.ElementBarrierRef(root, 7)
		}
		h.minorOnly()
		found := ""
		func() {
			defer func() {
				if p := recover(); p != nil {
					found = p.(string)
				}
			}()
			h.lastStep()
		}()
		if told && found != "" || !told && !strings.Contains(found, "a mark in steps has not reached") {
			t.Errorf("told %v: the end of the mark found %q", told, found)
		}
	}
}

// What is made while a mark is open and given to what the mark has been through
// lives: a record, by the barrier of what is given its number, and with no word
// a traced reference, with its value. A record that nothing has goes.
func TestStepsKeepWhatIsMade(t *testing.T) {
	t.Parallel()
	h, root := stepsHeap(t, StepMode{})
	o, err := h.AllocObject(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	h.StoreElem(root, 0, ObjectValue(o))
	lost, _ := h.AllocObject(0, 0)
	gone := h.AllocTracedRef(ObjectValue(lost)) // which nothing visits
	h.markOpened()
	proto, _ := h.AllocObject(0, 0)
	rec := &testShapeRecord{proto: proto}
	h.ObjectHeader(o).Aux32 = h.RegisterRecord(RecordShape, rec)
	h.ObjectBarrier(o)
	drop := &testShapeRecord{}
	h.RegisterRecord(RecordShape, drop)
	target, _ := h.AllocObject(0, 0)
	tr := h.AllocTracedRef(ObjectValue(target))
	h.minorOnly()
	h.minorOnly()
	h.checkStep()
	h.collectMajor()
	if h.steps.stats.Finished != 1 || h.steps.on {
		t.Fatal("the mark is not finished")
	}
	if rec.dead || !h.IsLive(proto) {
		t.Error("a record made while the mark was open is dead, or its prototype")
	}
	if !drop.dead {
		t.Error("a record made while the mark was open that nothing was given is alive")
	}
	if v, ok := h.ReadTracedRef(tr); !ok || !h.IsLive(v.Ref()) {
		t.Error("a traced reference made while the mark was open is dead")
	}
	if _, ok := h.ReadTracedRef(gone); ok {
		t.Error("a traced reference that nothing had when the mark was opened is alive")
	}
	h.VerifyHeap()
}

// A table of properties that the mark has reached by a word on the stack, and
// not its object, is read again where the object was written.
func TestStepsReadATableAgain(t *testing.T) {
	t.Parallel()
	h, _ := stepsHeap(t, StepMode{})
	h.markOpened()
	o, _ := h.AllocObject(0, 0)
	h.PinValue(ObjectValue(o))
	for range 20 {
		if _, err := h.ObjAppendProp(o, Undefined); err != nil {
			t.Fatal(err)
		}
	}
	h.minorOnly()
	store := h.ObjPropStoreRef(o)
	h.beginStep()
	h.visit(store, &Visitor{h: h, isMajor: true, stepping: true})
	h.endStep(&Visitor{h: h})
	for h.steps.marksLeft() {
		h.step(stepLeast)
	}
	v, _ := h.AllocObject(0, 0)
	*h.ValueArraySlotPtr(store, 9) = ObjectValue(v)
	h.ObjectBarrier(o)
	h.minorOnly()
	for h.steps.marksLeft() {
		h.step(stepLeast)
	}
	if h.Header(o).Color() == h.alsoLive {
		t.Fatal("the mark has reached the object, which only the last step can")
	}
	if h.Header(v).Color() != h.alsoLive {
		t.Error("the mark has reached the table and not what was stored in it")
	}
}

// Objects are made, linked, moved about and dropped at random while marks are
// open, and each step, and each end of a mark, is looked at by the heap's own
// checks; what a list of the test's own says is alive is.
func TestStepsRandom(t *testing.T) {
	t.Parallel()
	for seed := range int64(24) {
		t.Run("", func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(seed))
			h, root := stepsHeap(t, StepMode{Every: 1 + rng.Intn(3), Objects: 20 + rng.Intn(200), Hold: 1 + rng.Intn(6)})
			big := stepsArray(t, h, KindValueArray, 2*stepLargeArray+100)
			h.StoreElem(root, 0, ObjectValue(big))
			at := func(store Ref) (Ref, uint32) {
				// The slot of an object some way down from store.
				for range rng.Intn(6) {
					v := *h.ValueArraySlotPtr(store, uint32(rng.Intn(int(h.ValueArrayHeader(store).InitLen))))
					if !v.IsHeapRef() || h.Header(v.Ref()).Kind != KindValueArray {
						break
					}
					store = v.Ref()
				}
				return store, uint32(rng.Intn(int(h.ValueArrayHeader(store).InitLen)))
			}
			for range 4000 {
				store, i := at(root)
				if store == root && i == 0 {
					continue
				}
				switch rng.Intn(8) {
				case 0, 1, 2:
					n := uint32(1 + rng.Intn(12))
					if rng.Intn(40) == 0 {
						n = 900
					}
					h.StoreElem(store, i, ObjectValue(stepsArray(t, h, KindValueArray, n)))
				case 3, 4: // from one place to another, and gone from the first
					from, j := at(root)
					if from == root && j == 0 {
						continue
					}
					v := *h.ValueArraySlotPtr(from, j)
					h.StoreElem(from, j, Undefined)
					h.StoreElem(store, i, v)
				case 5: // a part of an array moved along in it
					n := h.ValueArrayHeader(store).InitLen
					if store == root || n < 2 {
						continue
					}
					s := unsafe.Slice(h.ValueArraySlotPtr(store, 0), n)
					copy(s, s[1:])
					s[n-1] = Undefined
					h.StoreElemRange(store, 0, n)
				case 6:
					h.StoreElem(store, i, Undefined)
				default:
					if rng.Intn(4) == 0 {
						h.CollectMinor()
					}
				}
			}
			h.minorOnly()
			h.VerifyHeap()
			if s := h.Steps(); s.Finished == 0 || s.Steps == 0 {
				t.Fatalf("no mark in steps was finished: %+v", s)
			}
			h.CollectMajor()
			h.VerifyHeap()
		})
	}
}

// What the runtime has every minor collection visit, with no barrier, is given
// to an open mark, records and atoms too, but for what it says it only holds
// until a major one.
func TestStepsAreGivenWhatMinorsVisit(t *testing.T) {
	t.Parallel()
	h, root := stepsHeap(t, StepMode{})
	rec := &testShapeRecord{}
	id := h.RegisterRecord(RecordShape, rec)
	var a, b Ref
	for i, to := range []*Ref{&a, &b} {
		o, err := h.AllocObject(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		*to = o
		h.StoreElem(root, uint32(i), ObjectValue(o))
	}
	h.minorOnly()
	h.StoreElem(root, 0, Undefined)
	h.StoreElem(root, 1, Undefined)
	atoms := map[uint32]bool{}
	h.markOpened()
	h.OnVisitAtom = func(_ *Visitor, id uint32) { atoms[id] = true }
	h.TraceRoots = func(v *Visitor) {
		if !v.IsMajor() {
			v.VisitRecord(RecordShape, id)
			v.VisitRef(a)
			v.VisitPassing(b)
			v.VisitAtom(7)
		}
	}
	h.minorOnly()
	for h.steps.marksLeft() {
		h.step(stepLeast)
	}
	if h.records[RecordShape].slots[id].mark != h.recordMarkGen || h.Header(a).Color() != h.alsoLive || !atoms[7] {
		t.Errorf("the mark was given: the record %v, the object %v, the atom %v; want all",
			h.records[RecordShape].slots[id].mark == h.recordMarkGen, h.Header(a).Color() == h.alsoLive, atoms[7])
	}
	if h.Header(b).Color() == h.alsoLive {
		t.Error("the mark was given what a minor collection alone holds")
	}
}

// An open mark does not go on by steps where memory has come to be short: the
// cage's reserve open, or the process near its limit.
func TestStepsEndWhereMemoryIsShort(t *testing.T) {
	t.Parallel()
	for name, short := range map[string]func(h *Heap){
		"the reserve": func(h *Heap) { h.cage.spent = true },
		"the limit":   func(h *Heap) { h.nearLimit = true },
		"nothing":     func(h *Heap) {},
	} {
		h, _ := stepsHeap(t, StepMode{})
		h.minorOnly()
		h.openMark()
		h.steps.rounds = 0
		short(h)
		h.steps.began = h.stepNow()
		h.afterMinor()
		if s := h.Steps(); (s.Hurried == 1) != (name != "nothing") || s.Hurried == 1 && h.steps.on {
			t.Errorf("%s: the mark is open %v, %+v", name, h.steps.on, s)
		}
	}
}

// RequestMark ends the mark that is open and makes no second one, opens one
// where none is and the heap is worth it, and is a collection at a stroke in a
// heap that does not mark in steps.
func TestRequestMark(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{false, true} {
		h, err := New(Config{Steps: StepMode{On: on, Small: true}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		h.OpenHandleScope()
		for range 3 {
			h.PinValue(ObjectValue(stepsArray(t, h, KindValueArray, 150_000)))
		}
		h.CollectMajor()
		majors := h.MemoryStats().MajorGCs
		h.RequestMark()
		h.Safepoint()
		if n := h.MemoryStats().MajorGCs - majors; h.steps.on != on || (n == 1) != !on {
			t.Fatalf("steps %v: the mark is open %v, %d major collections; want one or the other", on, h.steps.on, n)
		}
		if !on {
			continue
		}
		h.RequestMark()
		h.Safepoint()
		if n := h.MemoryStats().MajorGCs - majors; h.steps.on || n != 1 {
			t.Errorf("asked again: the mark is open %v, %d major collections, want it ended, and one", h.steps.on, n)
		}
	}
}

// The cards of a table of weak keys whose keys are all reached are read once,
// and again where they were written, and the others in each round.
func TestStepsSettlePairs(t *testing.T) {
	t.Parallel()
	const pairs = 500
	h, root := stepsHeap(t, StepMode{})
	table := stepsArray(t, h, KindEphemeronTable, 2*pairs)
	h.StoreElem(root, 0, ObjectValue(table))
	keys := stepsArray(t, h, KindValueArray, pairs)
	h.StoreElem(root, 1, ObjectValue(keys))
	object := func() Ref {
		t.Helper()
		o, err := h.AllocObject(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	const lost = 70 // whose key nothing has
	for i := range uint32(pairs) {
		k := object()
		h.StoreElem(table, 2*i, ObjectValue(k))
		h.StoreElem(table, 2*i+1, ObjectValue(object()))
		h.StoreElem(keys, i, ObjectValue(k))
	}
	h.minorOnly()
	h.StoreElem(keys, lost, Undefined)
	h.markOpened()
	round := func() {
		h.steps.rounds++
		h.stepRoots()
		for h.steps.marksLeft() {
			h.step(stepLeast)
		}
	}
	value := func(i uint32) Ref { return (*h.ValueArraySlotPtr(table, 2*i+1)).Ref() }
	settled := func(i uint32) bool {
		card := 2 * i >> CardShift
		return h.steps.settled[table][card/64]&(1<<(card%64)) != 0
	}
	round()
	for i := range uint32(pairs) {
		if got := h.Header(value(i)).Color() == h.alsoLive; got != (i != lost) {
			t.Fatalf("the value of pair %d is reached: %v", i, got)
		}
	}
	round()
	if !settled(3) || !settled(400) || settled(lost) {
		t.Errorf("settled: %v %v, and the card of the key that nothing has %v", settled(3), settled(400), settled(lost))
	}
	v := object()
	h.StoreElem(table, 2*400+1, ObjectValue(v))
	h.minorOnly()
	if settled(400) || !settled(3) {
		t.Errorf("after a write into pair 400 its card is settled: %v, that of pair 3: %v", settled(400), settled(3))
	}
	round()
	if h.Header(v).Color() != h.alsoLive {
		t.Error("the value written meanwhile is not reached")
	}
	h.lastStep()
	h.VerifyHeap()
	if k := *h.ValueArraySlotPtr(table, 2*lost); k.IsHeapRef() {
		t.Error("the pair whose key nothing had is there")
	}
	if !h.IsLive(value(3)) || !h.IsLive(v) {
		t.Error("a value whose key is alive is dead")
	}
}

// A mark opened for Polled is one, and still open and known to be Polled's, also
// where the minor collection before it finds a major one due and opens it: in a
// heap this small a first step would come to its end.
func TestStepsOpenedForQuietOnce(t *testing.T) {
	t.Parallel()
	h, root := stepsHeap(t, StepMode{})
	for i := uint32(0); h.inUse() < 5<<19; i++ {
		h.StoreElem(root, i%100, ObjectValue(stepsArray(t, h, KindValueArray, 1000)))
		if i%8 == 7 {
			h.minorOnly()
		}
	}
	if h.steps.on {
		t.Fatal("a mark is open already")
	}
	h.cfg.MajorMinBytes = 1
	if h.inUse() < h.nextMajor() {
		t.Fatalf("no major collection is due at %d, but at %d", h.inUse(), h.nextMajor())
	}
	before := h.steps.stats
	if !h.openedFor(true) {
		t.Fatal("the collection is not made in steps")
	}
	if n := h.steps.stats.Opened - before.Opened; n != 1 || !h.steps.on || !h.steps.quiet || h.steps.stats.Steps != before.Steps {
		t.Errorf("%d marks opened, open %v, for Polled %v, %d steps made; want one, open, for Polled and with none", n, h.steps.on, h.steps.quiet, h.steps.stats.Steps-before.Steps)
	}
	for i := 0; h.steps.on; i++ {
		if i == 1000 {
			t.Fatal("the mark does not end")
		}
		h.CollectMinor()
	}
	if n := h.steps.stats.Finished - before.Finished; n != 1 {
		t.Errorf("%d marks came to their end, want one", n)
	}
}

// A heap marks in steps where a stroke would be longer than a step may be in a
// small one, by what collections have taken in it, a byte: not a small heap, and
// one of many records before one of large arrays. One about as large as that
// stays with what it did last.
func TestStepsWorth(t *testing.T) {
	t.Parallel()
	const us = time.Microsecond
	h, err := New(Config{Steps: StepMode{On: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	m := &h.steps
	inUse := func(n uint64) { h.occupiedLineBytes = n }
	defer inUse(h.occupiedLineBytes)
	if inUse(stepsUnknown - 1); h.inSteps() {
		t.Error("a small heap that had no major collection marks in steps")
	}
	if inUse(stepsUnknown); !h.inSteps() {
		t.Error("one of 6 MB does not")
	}
	h.stats.MajorGCs = 1
	for _, c := range []struct {
		name        string
		mark, sweep time.Duration // of 8 MB, of which 2 are alive
		at          [2]uint64     // where it is a stroke yet, and where not, in KB
	}{
		{"objects", 1000 * us, 200 * us, [2]uint64{5600, 6100}},
		{"large arrays", 100 * us, 100 * us, [2]uint64{46000, 52000}},
		{"records", 4000 * us, 400 * us, [2]uint64{1400, 1600}},
	} {
		m.last = false
		m.noteCosts(c.mark, c.sweep, 8<<20, 2<<20, true)
		for i, want := range []bool{false, true} {
			if inUse(c.at[i] << 10); h.inSteps() != want {
				t.Errorf("%s, %d KB in use: in steps %v, want %v", c.name, c.at[i], !want, want)
			}
		}
		// A few percent more and less in use, by turns: one change at the most.
		changes := 0
		for i := range 20 {
			inUse((c.at[0] + c.at[1]) << 9 * uint64(97+6*(i%2)) / 100)
			if in := h.inSteps(); in != m.last {
				changes++
				m.last = in
			}
		}
		if changes != 1 {
			t.Errorf("%s: %d changes between the two ways, want one", c.name, changes)
		}
	}
	// The minor collection before is a part of the pause.
	m.last = false
	m.noteCosts(1000*us, 200*us, 8<<20, 2<<20, true)
	if inUse(4 << 20); h.inStepsAfter(500*us) || !h.inStepsAfter(1500*us) {
		t.Error("a stroke of 2 ms is not told by the minor collection before it")
	}
	// One collection that took ten times as long is forgotten after a few.
	m.noteCosts(10000*us, 2000*us, 8<<20, 2<<20, false)
	for range 5 {
		m.noteCosts(1000*us, 200*us, 8<<20, 2<<20, false)
	}
	if h.inSteps() {
		t.Errorf("a stroke is thought to take %v after one collection that took long", h.stroke())
	}
}

// Small heaps collect at a stroke with the steps on, and a large one in steps.
func TestStepsOfLargeHeapsOnly(t *testing.T) {
	t.Parallel()
	h, err := New(Config{Steps: StepMode{On: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.OpenHandleScope()
	const rootCap = 1 << 14
	root := stepsArray(t, h, KindValueArray, rootCap)
	h.PinValue(ObjectValue(root))
	var idx uint32
	grow := func(to uint64, cost float64) {
		for h.inUse() < to {
			if idx >= rootCap {
				t.Fatalf("root array exhausted at %d slots before inUse reached %d (got %d)", rootCap, to, h.inUse())
			}
			// What a byte takes is given, for the machine may be slow, or busy.
			h.steps.markCost, h.steps.sweepCost = cost, 0
			h.StoreElem(root, idx, ObjectValue(stepsArray(t, h, KindValueArray, 1000)))
			idx++
			h.Safepoint()
		}
	}
	grow(5<<20, 0.3)
	if h.steps.stats.Opened != 0 {
		t.Errorf("%d marks in steps in a heap of 5 MB, where a stroke takes 1.5 ms", h.steps.stats.Opened)
	}
	grow(24<<20, 3)
	if h.steps.stats.Opened == 0 {
		t.Error("no mark in steps in a heap of 24 MB, where a stroke takes 72 ms")
	}
}

// A nursery of a test's own size has a heap that allocates little open marks at
// its own collections, with none forced.
func TestStepsNursery(t *testing.T) {
	t.Parallel()
	for _, kb := range []int32{0, 64} {
		h, _ := stepsHeap(t, StepMode{Every: 1, Objects: 1000, Hold: 2, Nursery: kb})
		for range 8 << 10 {
			if _, err := h.AllocRawArray(112); err != nil {
				t.Fatal(err)
			}
			h.Safepoint()
		}
		if s := h.Steps(); (s.Finished != 0) != (kb != 0) {
			t.Errorf("a nursery of %d KB, 1 MB allocated: %+v", kb, s)
		}
	}
}

// A look ahead lets go of nothing: what a record names weakly that the mark has not
// reached by then may be reached yet. The last step passes by neither, keeps the one
// that is, and has the other forgotten.
func TestLookAheadSweepsNothing(t *testing.T) {
	t.Parallel()
	h, root := stepsHeap(t, StepMode{})
	dies, lives := &testShapeRecord{}, &testShapeRecord{}
	ids := []uint32{h.RegisterRecord(RecordTemplate, dies), h.RegisterRecord(RecordTemplate, lives)}
	h.TraceRoots = func(v *Visitor) {
		for _, id := range ids {
			v.VisitRecord(RecordTemplate, id)
		}
	}
	var a, b Ref
	func() {
		scope := h.OpenHandleScope()
		defer h.CloseHandleScope(scope)
		a, b = stepsArray(t, h, KindValueArray, 4), stepsArray(t, h, KindValueArray, 4)
		h.PinValue(ObjectValue(a))
		h.PinValue(ObjectValue(b))
		h.minorOnly()
		dies.weakCache, lives.weakCache = a, b
	}()
	h.markOpened()
	for !h.stepOn(time.Hour) {
	}
	if dies.weakCache != a || lives.weakCache != b {
		t.Errorf("after the look the records name %#x and %#x, want %#x and %#x", dies.weakCache, lives.weakCache, a, b)
	}
	h.StoreElem(root, 0, ObjectValue(b))
	was := h.Steps()
	h.minorOnly()
	h.lastStep()
	if s := h.Steps(); s.Swept != was.Swept+2 {
		t.Errorf("the last step swept %d records, want 2", s.Swept-was.Swept)
	}
	if dies.weakCache != RefNull || lives.weakCache != b {
		t.Errorf("after the last step the records name %#x and %#x, want none and %#x", dies.weakCache, lives.weakCache, b)
	}
}

// The payloads' owners are looked at ahead: of the old ones the last step asks those
// that the mark had not reached, and those that came to be old, or got a payload,
// since. The payloads of the dead are gone, and one that nobody listed is found.
func TestLookAheadAtPayloads(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		h, root := stepsHeap(t, StepMode{})
		n := uint32(0)
		owner := func(keep, payload bool) Ref {
			o, err := h.AllocExotic(KindExotic, 1, 0, ObjFlagHasExt)
			if err != nil {
				t.Fatal(err)
			}
			if payload {
				h.AttachExtern(o, new([4]uint64), 32)
			}
			if keep {
				h.StoreElem(root, n, ObjectValue(o))
				n++
			}
			return o
		}
		var late Ref
		func() {
			scope := h.OpenHandleScope()
			defer h.CloseHandleScope(scope)
			for i := range 60 {
				h.PinRef(owner(i%3 == 0, true))
			}
			late = owner(true, false)
			h.minorOnly()
		}()
		h.markOpened()
		for !h.stepOn(time.Hour) {
		}
		if m := &h.steps; len(m.externs) != 40 || m.lookExtern != 60 {
			t.Fatalf("the look has been at %d owners and lists %d, want 60 and 40", m.lookExtern, len(m.externs))
		}
		h.AttachExtern(late, new([4]uint64), 32)
		owner(true, true)
		owner(false, true)
		if plant {
			h.steps.externs = h.steps.externs[1:]
		}
		found := func() (found any) {
			defer func() { found = recover() }()
			h.minorOnly()
			h.lastStep()
			return nil
		}()
		if plant {
			if s, _ := found.(string); !strings.Contains(s, "whose payload dies") {
				t.Errorf("the planted fault is not found: %v", found)
			}
			h.EndCollections()
			continue
		}
		if found != nil {
			t.Fatal(found)
		}
		if got := len(h.oldExterns); got != 22 {
			t.Errorf("%d owners of payloads are left, want 22", got)
		}
		for _, o := range h.oldExterns {
			if h.externOf(o, h.Header(o)) == nil {
				t.Errorf("%s has lost its payload", h.nameObject(o))
			}
		}
	}
}

// What a program makes and keeps while the look ahead is under way is marked by a
// further round of the roots, not by the last step, unless it is little.
func TestLastStepFindsLittleNew(t *testing.T) {
	t.Parallel()
	for _, much := range []bool{false, true} {
		h, _ := stepsHeap(t, StepMode{})
		h.markOpened()
		for !h.stepOn(time.Hour) {
		}
		h.steps.ready = false // as in a pause that has time left
		// A chain that a handle alone has.
		n, next := 10, Ref(0)
		if much {
			n = stepFresh/(100*ValueSize) + 100
		}
		for range n {
			a := stepsArray(t, h, KindValueArray, 100)
			if next != 0 {
				h.StoreElem(a, 0, ObjectValue(next))
			}
			next = a
			h.PinValue(ObjectValue(a))
		}
		h.minorOnly()
		for steps := h.steps.stats.Steps; !h.stepOn(time.Hour); {
			if h.steps.stats.Steps > steps+100 {
				t.Fatal("the steps have no end")
			}
		}
		reached := h.Header(next).Color() == h.alsoLive
		if got := h.steps.anew != 0; got != much || reached != much {
			t.Errorf("%d arrays made: the roots read again %v, want %v, the chain marked before the last step %v", n, got, much, reached)
		}
		h.minorOnly()
		h.lastStep()
		if !h.IsLive(next) {
			t.Error("the chain is gone")
		}
	}
}

// The collector's own lists are counted, each of them, and are small beside the heap:
// the longest have one reference of 4 bytes for each object that lives, and what
// append adds, and the map of where objects start is a 64th of the blocks. Of all that
// only the map is left once the heap was left alone, and what lives goes as it does.
func TestCollectorsLists(t *testing.T) {
	t.Parallel()
	h, err := New(Config{Steps: StepMode{On: true, Small: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.OpenHandleScope()
	root := stepsArray(t, h, KindValueArray, 1)
	h.PinValue(ObjectValue(root))
	const n = 400_000 // objects of an array, which are found at once
	fan := stepsArray(t, h, KindValueArray, n)
	h.StoreElem(root, 0, ObjectValue(fan))
	for i := range uint32(n) {
		h.StoreElem(fan, i, ObjectValue(stepsArray(t, h, KindValueArray, 3)))
		h.Safepoint()
	}
	h.markOpened()
	h.minorOnly()
	h.lastStep()

	lists := uint64(0)
	for _, of := range []reflect.Value{reflect.ValueOf(&h.steps).Elem(), reflect.ValueOf(&h.goStack).Elem()} {
		for i := range of.NumField() {
			if f := of.Field(i); f.Kind() == reflect.Slice {
				lists += uint64(f.Cap()) * uint64(f.Type().Elem().Size())
			}
		}
	}
	rest := room(h.remSet) + room(h.worklist) + room(h.recordWorklist) + room(h.touchedRecords) + room(h.deadRecords) +
		room(h.ephemerons) + room(h.loose) + room(h.youngExterns) + room(h.oldExterns)
	if got := h.listBytes(); got != lists+rest {
		t.Errorf("%d bytes of lists are counted, want %d: one is not among them", got, lists+rest)
	}
	if room(h.steps.work) < 4*n/100 {
		t.Fatalf("a mark's list has room for %d bytes: a test of nothing", room(h.steps.work))
	}
	blocks := h.cage.committedBytes
	starts := func() uint64 {
		if is64Bit == 1 { // else the map stays as large as it was
			blocks = h.cage.committedBytes
		}
		return blocks/64 + 16<<10
	}
	most := uint64(n * 4 * 5 / 4)
	for name, l := range map[string][]Ref{"the mark's list": h.steps.work, "the list": h.worklist, "the remembered": h.remSet} {
		if room(l) > most {
			t.Errorf("%s has room for %d bytes with %d objects alive, want %d at most", name, room(l), n, most)
		}
	}
	if got := h.listBytes(); got > 2*most+2*starts() {
		t.Errorf("%d bytes of lists after a mark, want %d at most", got, 2*most+2*starts())
	}
	alone := func(what string) {
		for h.CollectIdle(time.Hour) {
		}
		h.GiveFree()
		if got := h.listBytes(); got > starts() {
			t.Errorf("%s: %d bytes of lists are left, want %d at most, a 64th of the blocks", what, got, starts())
		}
	}
	alone("left alone")
	h.StoreElem(root, 0, Undefined)
	alone("all dropped")
}

// The last step has a pause to itself, after a minor collection of little: the
// pause that ends the look ahead does not go on with it once it has taken a
// millisecond, and the next comes soon.
func TestLastStepHasAPauseToItself(t *testing.T) {
	t.Parallel()
	now := time.Duration(0)
	h, err := New(Config{Steps: StepMode{On: true}, Hooks: &ReserveHooks{Clock: func() time.Duration { now += 100 * time.Microsecond; return now }}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.OpenHandleScope()
	root := stepsArray(t, h, KindValueArray, 100)
	h.PinValue(ObjectValue(root))
	ends := 0
	for i := 0; ends < 5; i++ {
		if i == 1<<14 {
			t.Fatalf("%d marks have ended: %+v", ends, h.Steps())
		}
		h.steps.markCost, h.steps.sweepCost = 3, 0 // what a byte takes is given
		for range 10 {
			stepsArray(t, h, KindValueArray, 1000) // which dies young
		}
		if i%4 == 0 || i < 100 {
			h.StoreElem(root, uint32(i%100), ObjectValue(stepsArray(t, h, KindValueArray, 30000)))
		}
		ready, made, was := h.steps.ready, h.allocSinceMinor, h.steps.stats
		h.Safepoint()
		if s := h.steps.stats; s.Finished == was.Finished || s.Hurried != was.Hurried {
			continue
		}
		ends++
		if !ready {
			t.Errorf("mark %d ended in a pause that had other steps", ends)
		} else if most := h.cfg.MinorTrigger/16 + 1<<20; made > most {
			t.Errorf("mark %d ended after %d KB were allocated, want %d at most", ends, made>>10, most>>10)
		}
	}
}

// Ask names what the question it was given found dead, and says of what was gone
// before, an object of no reference, just that, whatever the question before it
// had found.
func TestAskNamesItsOwn(t *testing.T) {
	t.Parallel()
	h, _ := stepsHeap(t, StepMode{})
	h.CollectMajor()
	id := h.RegisterRecord(RecordTemplate, &testShapeRecord{}) // which nothing reaches
	record := func(_ func(Ref) bool, isRecordLive func(RecordTable, uint32) bool) { isRecordLive(RecordTemplate, id) }
	gone := func(isLive func(Ref) bool, _ func(RecordTable, uint32) bool) { isLive(RefNull) }
	nothing := func(func(Ref) bool, func(RecordTable, uint32) bool) {}
	want := fmt.Sprintf("the record %d of table %d", id, RecordTemplate)
	h.markOpened()
	for i, c := range []struct {
		ask  func(func(Ref) bool, func(RecordTable, uint32) bool)
		want string
	}{{record, want}, {gone, GoneBefore}, {record, want}, {nothing, ""}, {gone, GoneBefore}} {
		if got := h.Ask(c.ask); got != c.want {
			t.Errorf("question %d: %q, want %q", i, got, c.want)
		}
	}
}

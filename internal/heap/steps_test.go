package heap

import (
	"fmt"
	"math/rand"
	"reflect"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// stepsHeap is a heap that marks in steps, small as it is, and looks at each,
// with an array of 100 slots held by a handle.
func stepsHeap(t *testing.T, mode StepMode) (*Heap, Ref) {
	t.Helper()
	return stepsHeapWith(t, mode, Checks{Poison: true})
}

func stepsHeapWith(t *testing.T, mode StepMode, checks Checks) (*Heap, Ref) {
	t.Helper()
	mode.On, mode.Small = true, true
	h, err := New(Config{Checks: checks, Steps: mode})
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

// letGo has made make an object, has it become old and lets go of it: a mark that
// is opened then does not come to it.
func letGo(t *testing.T, h *Heap, make func() (Ref, error)) Ref {
	t.Helper()
	scope := h.OpenHandleScope()
	defer h.CloseHandleScope(scope)
	ref, err := make()
	if err != nil {
		t.Fatal(err)
	}
	h.PinValue(ObjectValue(ref))
	h.minorOnly()
	return ref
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
	far := scanFar(&word)
	if far == 0 {
		t.Fatal("the word is not on the stack")
	}
	scanWipe()
	h.TraceRoots = func(*Visitor) {}
	h.TraceLast = func(*Visitor, func()) {
		looks++
		scanPoke(far, uintptr(^hidden))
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

// scanFar is how far below the end of the goroutine's stack word is, which it is
// wherever the stack is moved, and 0 if it is not there: scanPoke would then write to
// memory of something else. It is a function of its own because one that checkptr or the
// address sanitizer looks at has each variable on Go's heap whose address it makes an
// unsafe.Pointer.
//
//go:nosplit
//go:nocheckptr
//go:noinline
func scanFar(word *[1]uintptr) uintptr {
	_, top := goStackTop()
	if at := uintptr(unsafe.Pointer(word)); at >= goStackLow() && at < top {
		return top - at
	}
	return 0
}

// scanPoke writes w to the goroutine's stack, far below its end. It finds the
// end itself and calls nothing by which the stack could move before it writes:
// the end of before is then memory that Go has given to something else.
// Checkptr takes an address made of a number for none.
//
//go:nosplit
//go:nocheckptr
//go:norace
//go:noinline
func scanPoke(far, w uintptr) {
	_, top := goStackTop()
	*(*uintptr)(unsafe.Add(unsafe.Pointer(nil), top-far)) = w
}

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
				v := letGo(t, h, func() (Ref, error) { return h.AllocObject(0, 0) })
				h.markOpened()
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
		o := letGo(t, h, func() (Ref, error) { return h.AllocObject(0, 0) })
		h.markOpened()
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
	o := letGo(t, h, func() (Ref, error) {
		o, err := h.AllocObject(0, 0)
		h.PinValue(ObjectValue(o))
		for range 20 {
			if _, err := h.ObjAppendProp(o, Undefined); err != nil {
				t.Fatal(err)
			}
		}
		return o, err
	})
	h.markOpened()
	h.PinValue(ObjectValue(o)) // which the last step alone reads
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
// checks; what a list of the test's own says is alive is. Half of the heaps list no
// objects, as a script's do, which has the collector take its ordinary ways, and are
// looked through after each collection instead.
func TestStepsRandom(t *testing.T) {
	t.Parallel()
	for seed := range int64(24) {
		t.Run("", func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(seed))
			checks := Checks{Poison: true}
			if seed%2 == 1 {
				checks = Checks{VerifyHeap: true}
			}
			h, root := stepsHeapWith(t, StepMode{Every: 1 + rng.Intn(3), Objects: 20 + rng.Intn(200), Hold: 1 + rng.Intn(6)}, checks)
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
					var ref Ref
					var err error
					switch rng.Intn(6) {
					case 0: // an object of two values that others have
						if ref, err = h.AllocObject(0, 2); err == nil {
							for j := range uint8(2) {
								from, k := at(root)
								h.SetInlineProp(ref, j, *h.ValueArraySlotPtr(from, k))
							}
						}
					case 1:
						ref, err = h.AllocFlatASCIIString("0123456789"[:1+rng.Intn(9)])
					case 2: // an array with such a store
						var elems Ref
						if elems = stepsArray(t, h, KindValueArray, n); n > 1 {
							from, k := at(root)
							h.StoreElem(elems, 1, *h.ValueArraySlotPtr(from, k))
						}
						if ref, err = h.AllocArrayWithFlags(0, 0, 0); err == nil {
							h.ObjSetElems(ref, elems)
						}
					default:
						ref = stepsArray(t, h, KindValueArray, n)
					}
					if err != nil {
						t.Fatal(err)
					}
					h.StoreElem(store, i, ObjectValue(ref))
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

// A mark that is waited for on Go's account goes on by steps for all that Go's heap had
// as it was opened, though the cycle before had not found it: a cycle under way at the
// opening ends right after, and tells of it for the first time. What has come since has
// the rest done at once.
func TestStepsGoOnWhereGoHeapHadGrownBefore(t *testing.T) {
	// Serial: forces Go's collections.
	percent := []metrics.Sample{{Name: "/gc/gogc:percent"}}
	if metrics.Read(percent); percent[0].Value.Uint64() < 100 {
		t.Skip("with GOGC under 100 a cycle of Go's own is due for what the cases make before the opening")
	}
	const mb = 1 << 20
	// So much is alive that the next cycle, of Go's own accord, is not due for what
	// each case makes before the opening.
	base := make([]byte, 128*mb)
	for _, tc := range []struct {
		name                string
		before, dead, since int  // MB of Go's: alive at the opening, let go of right after it, made after that
		found               bool // before by a cycle that ended before the opening
		want                bool
	}{
		{"nothing", 0, 0, 0, false, false},
		{"found before", 72, 0, 0, true, false},
		{"not found before", 72, 0, 0, false, false},
		{"let go of", 0, 128, 0, true, false},
		{"grown since", 0, 0, 100, false, true},
		{"grown since, not found before", 72, 0, 128, false, true},
		{"grown since, by less than was let go of", 0, 128, 100, true, true},
	} {
		h, _ := stepsHeapWith(t, StepMode{}, Checks{})
		h.minorOnly()
		runtime.GC()
		cycles, _, _ := gopace.Now()
		before, dead := make([]byte, tc.before*mb), make([]byte, tc.dead*mb)
		if tc.found {
			runtime.GC()
		} else if now, _, _ := gopace.Now(); now != cycles {
			t.Fatalf("%s: a cycle of Go's has found what was made: a test of nothing", tc.name)
		}
		h.openMark()
		h.steps.forGo = true
		runtime.KeepAlive(dead)
		dead = nil
		runtime.GC()
		if h.steps.goGrew() {
			t.Errorf("%s: Go's heap is said to have grown since the opening by what was there", tc.name)
		}
		since := make([]byte, tc.since*mb)
		runtime.GC()
		h.steps.began = h.stepNow()
		h.afterMinor()
		if s := h.Steps(); (s.Hurried == 1) != tc.want {
			t.Errorf("%s: %d marks had their rest done at once, want that %v", tc.name, s.Hurried, tc.want)
		}
		runtime.KeepAlive(before)
		runtime.KeepAlive(since)
	}
	runtime.KeepAlive(base)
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
	if !h.grownDue(0) {
		t.Fatalf("no major collection is due at %d", h.inUse())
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

// A mark that is ended while its look ahead is half through finds no fault with a
// record that was clean and names a layout since that the mark had reached by then:
// such a name need not be told of (checkNames). One of a layout that it had not reached
// is found as after a look that was through, though the layout lives.
func TestLookAheadCutShort(t *testing.T) {
	t.Parallel()
	for _, reached := range []bool{true, false} {
		t.Run(fmt.Sprintf("reached %v", reached), func(t *testing.T) {
			t.Parallel()
			h, _ := stepsHeap(t, StepMode{})
			site := &testShapeRecord{}
			held := reached
			layout := h.RegisterRecord(RecordShape, &testShapeRecord{})
			templates := []uint32{h.RegisterRecord(RecordTemplate, site)}
			for range 100 {
				templates = append(templates, h.RegisterRecord(RecordTemplate, &testShapeRecord{}))
			}
			h.TraceRoots = func(v *Visitor) {
				for _, id := range templates {
					v.VisitRecord(RecordTemplate, id)
				}
				if held {
					v.VisitRecord(RecordShape, layout)
				}
			}
			h.minorOnly()
			h.markOpened()
			clean := func(i int) bool { return h.records[RecordTemplate].slots[templates[i]].clean }
			for !clean(0) {
				h.stepOn(0)
			}
			if clean(100) {
				t.Fatal("the look was through at once")
			}
			site.weakChildID, held = layout, true
			var found any
			func() {
				defer func() { found = recover() }()
				h.CollectMajor()
			}()
			if reached && found != nil {
				t.Errorf("the name of a layout that the mark had reached is found fault with: %v", found)
			} else if !reached && !strings.Contains(fmt.Sprint(found), "nobody told of") {
				t.Errorf("the name of one that it had not is not found: %v", found)
			}
		})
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
		// A chain that a handle alone has, of objects that a minor collection leaves
		// to the mark (promotable).
		n, next := 10, Ref(0)
		if much {
			n = stepFresh/(100*ValueSize) + 100
		}
		for range n {
			a, err := h.AllocExotic(KindExotic, 0, 100, ObjFlagHasExt)
			if err != nil {
				t.Fatal(err)
			}
			h.SetInlineProp(a, 0, Undefined)
			if next != 0 {
				h.SetInlineProp(a, 0, ObjectValue(next))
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
	unfenced(t, "what it freed waits, neither given back nor used")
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
		room(h.ephemerons) + room(h.loose) + room(h.youngExterns) + room(h.oldExterns) + room(h.waiting.pairs) + room(h.waiting.first)
	if got := h.listBytes(); got != lists+rest {
		t.Errorf("%d bytes of lists are counted, want %d: one is not among them", got, lists+rest)
	}
	if room(h.steps.work) < 4*n/100 {
		t.Fatalf("a mark's list has room for %d bytes: a test of nothing", room(h.steps.work))
	}
	blocks := h.cage.committedBytes
	starts := func() uint64 {
		if is64Bit == 0 { // the map stays as large as it was, and the next mark has its table (roomForChunk)
			return 2 * (blocks/64 + 16<<10)
		}
		return h.cage.committedBytes/64 + 16<<10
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
			t.Errorf("%s: %d bytes of lists are left, want %d at most, a 64th of the blocks for each table", what, got, starts())
		}
	}
	alone("left alone")
	h.StoreElem(root, 0, Undefined)
	alone("all dropped")
}

// What the goroutine's stack alone leads to, once the mark is ready for its last
// step, is marked in steps, each as long as it is given, and the last step comes
// when there is no more. It comes too where the stack leads to something else in
// every pause.
func TestLastStepLeavesTheStacksTreeToSteps(t *testing.T) {
	t.Parallel()
	for trees, objects := range map[int]int{1: 40000, 2 * stepRounds: 8000} {
		// A goroutine each, whose stack has nothing of the other's heap.
		t.Run(fmt.Sprint(trees), func(t *testing.T) {
			t.Parallel()
			scanWipe()
			lastStepAfterTrees(t, trees, objects)
		})
	}
}

// lastStepAfterTrees is that with so many trees, each of so many objects. It is called on a
// stack that is wiped: a word of its frame that it has not written yet may be what a
// goroutine before had there, a reference into its own heap, which names a tree here.
//
//go:noinline
func lastStepAfterTrees(t *testing.T, trees, objects int) {
	now := time.Duration(0)
	h, err := New(Config{MajorMinBytes: 1 << 30, Checks: Checks{Poison: true}, Steps: StepMode{On: true, Small: true}, Hooks: &ReserveHooks{Clock: func() time.Duration { now += 100 * time.Microsecond; return now }}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if !h.ScansStack() {
		t.Skip("the heap does not read the stack")
	}
	h.InFrame = func() bool { return true }
	h.OpenHandleScope()
	hidden := make([]uint64, trees+stepRounds)
	last := make([]uint64, len(hidden)) // the end of each, which is reached if any of it is
	for i := range hidden {
		hidden[i] = scanOldTree(t, h, objects)
		last[i] = scanLast(h, hidden[i])
	}
	scanWipe()
	h.markOpened()
	if n := h.stats.MajorGCs; n != 0 {
		t.Fatalf("%d major collections have let go of the trees", n)
	}
	for i := 0; !h.steps.ready; i++ {
		if i == 1000 {
			t.Fatal("the mark is not ready for its last step")
		}
		h.minorOnly()
		h.stepOn(time.Hour)
	}
	// The stack may lead into a tree before it has its word. On a 32-bit system a
	// number counts as a distance from the first chunk, and return addresses and
	// times are such numbers. The next tree is one that nothing has led into.
	at := -1
	next := func() {
		for at++; at < len(hidden) && h.reachedYet(Ref(^last[at])); at++ {
		}
		if at == len(hidden) {
			t.Fatalf("the stack led into all of %d trees before it had their words", at)
		}
	}
	word := [1]uintptr{1}
	pauses, steps := 0, h.steps.stats.Steps
	for i := 0; ; i++ {
		if i < trees {
			next()
			word[0] = uintptr(^hidden[at])
		}
		scanUse(&word)
		h.minorOnly()
		before := h.steps.liveCount
		if h.stepOn(2 * time.Millisecond) {
			break
		}
		if n := h.steps.liveCount - before; n > 21*stepObjects {
			t.Errorf("a step of 2 ms, by a clock of 0.1 ms a look, marked %d objects", n)
		}
		if pauses++; pauses > 100*trees {
			t.Fatalf("the last step has not come after %d pauses", pauses)
		}
	}
	if h.steps.marksLeft() {
		t.Error("the last step comes with marks left to it")
	}
	if n := h.steps.stats.Steps - steps; n < uint64(objects/(21*stepObjects))+1 {
		t.Errorf("%d steps marked from the stack, fewer than its %d objects take", n, objects)
	}
	if n := h.steps.late; n > stepRounds {
		t.Errorf("the stack was read %d times, more than %d", n, stepRounds)
	} else if trees > 1 && n < stepRounds {
		t.Errorf("the stack was read %d times, fewer than %d, though it led to more each time", n, stepRounds)
	}
	first := Ref(word[0])
	h.lastStep()
	if n := scanChain(h, first); n != objects {
		t.Errorf("%d objects are left of the one that the stack leads to, want %d", n, objects)
	}
	scanUse(&word)
}

// scanOldTree makes n old objects of which each refers to the next, and nothing to
// the first, and returns the first's reference inverted.
//
//go:noinline
func scanOldTree(t *testing.T, h *Heap, n int) uint64 {
	scope := h.OpenHandleScope()
	defer h.CloseHandleScope(scope)
	root := stepsArray(t, h, KindValueArray, 1)
	h.PinValue(ObjectValue(root))
	for range n {
		a := stepsArray(t, h, KindValueArray, 1)
		h.StoreElem(a, 0, *h.ValueArraySlotPtr(root, 0))
		h.StoreElem(root, 0, ObjectValue(a))
	}
	first := h.ValueArraySlotPtr(root, 0).Ref()
	h.minorOnly()
	return ^uint64(first)
}

// scanChain counts the objects of scanOldTree's from first on.
func scanChain(h *Heap, first Ref) (n int) {
	for v := ObjectValue(first); v.IsObject(); v = *h.ValueArraySlotPtr(v.Ref(), 0) {
		n++
	}
	return n
}

// scanLast is the last object of the tree that scanOldTree returned, inverted too.
//
//go:noinline
func scanLast(h *Heap, tree uint64) uint64 {
	last := Ref(^tree)
	for v := ObjectValue(last); v.IsObject(); v = *h.ValueArraySlotPtr(last, 0) {
		last = v.Ref()
	}
	return ^uint64(last)
}

// reachedYet reports whether the open mark has come to ref.
func (h *Heap) reachedYet(ref Ref) bool {
	h.beginStep()
	defer h.endStep(&Visitor{h: h})
	return h.isLiveMajor(ref)
}

// What a stroke would take is told from a mark in steps without the rounds of the roots
// that this one makes and a stroke does not: a heap about as large as is worth steps
// would else mark in steps again and again, for they cost more.
func TestStrokeIsToldWithoutTheRounds(t *testing.T) {
	t.Parallel()
	const read = time.Millisecond // what reading the roots takes, and all else nothing
	now, reads := time.Duration(0), 0
	h, err := New(Config{Steps: StepMode{On: true, Small: true}, Hooks: &ReserveHooks{Clock: func() time.Duration { return now }}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var root Ref
	h.TraceRoots = func(v *Visitor) {
		if v.VisitRef(root); v.isMajor {
			now, reads = now+read, reads+1
		}
	}
	h.OpenHandleScope()
	root = stepsArray(t, h, KindValueArray, 4)
	h.CollectMajor()
	for range 2 {
		h.markOpened()
		reads = 1 // as it was opened
		for i := 0; !h.stepOn(time.Hour); i++ {
			if i == 100 {
				t.Fatal("the mark is not ready for its last step")
			}
			h.minorOnly()
		}
		h.minorOnly()
		h.stats.MajorGCs = 0 // so that its cost is taken as it is (noteCosts)
		h.lastStep()
		// The last step reads them too, as a stroke does.
		took := time.Duration(h.steps.markCost * float64(max(h.inUse(), 1<<16)))
		if reads < 3 || took < read || took > 2*read+read/10 {
			t.Errorf("the roots were read %d times, and marking at a stroke is thought to take %v, want 1 to 2 ms", reads, took)
		}
	}
}

// A program that keeps what it allocates, on a machine too slow for the mark to keep up
// with: once the mark is behind there are more steps and none is longer, and the heap
// grows by half, or 32 MB, and what one minor collection sees more, before the rest is
// done at once.
func TestOutrunMarkIsBounded(t *testing.T) {
	t.Parallel()
	const mb = 1 << 20
	for _, alive := range []int{40, 100} {
		const look = 5 * time.Millisecond // between two looks of a step at the clock
		var h *Heap
		now := time.Duration(0)
		h, err := New(Config{Steps: StepMode{On: true}, Hooks: &ReserveHooks{Clock: func() time.Duration {
			if h != nil && h.recordMajorActive {
				now += look
			} else {
				now += 10 * time.Microsecond
			}
			return now
		}}})
		if err != nil {
			t.Fatal(err)
		}
		h.OpenHandleScope()
		root := stepsArray(t, h, KindValueArray, 1)
		h.PinValue(ObjectValue(root))
		grow := func(n int) {
			for range n / 1024 {
				a, err := h.AllocValueArray(KindValueArray, 126)
				if err != nil {
					t.Fatal(err)
				}
				va := h.ValueArrayHeader(a)
				for i := range uint32(126) {
					*h.ValueArraySlotPtr(a, i) = Undefined
				}
				va.InitLen = 126
				h.StoreElem(a, 0, *h.ValueArraySlotPtr(root, 0))
				h.StoreElem(root, 0, ObjectValue(a))
				h.Safepoint()
			}
		}
		grow(alive * mb)
		h.CollectMajor()
		h.minorOnly()
		if !h.steps.on {
			h.openMark()
		}
		from, most, nursery, last := h.inUse(), time.Duration(0), uint64(0), h.steps.stats
		for i := 0; h.steps.on; i++ {
			if i == 400*64 {
				t.Fatal("the mark is not at its end")
			}
			grow(16 << 10)
			if h.steps.on {
				if h.steps.stats.Over > last.Over+1 {
					nursery = max(nursery, h.minorTrigger)
				}
				most = max(most, h.steps.took)
			}
			if n, bound := h.inUse()+h.smallAllocSinceGC, from+max(from/2, 32*mb)+h.cfg.MinorTrigger/4+mb; n > bound {
				t.Fatalf("%d MB in use of %d as the mark was opened, want %d at the most", n/mb, from/mb, bound/mb)
			}
		}
		s := h.steps.stats
		if s.Over-last.Over < 3 || s.Hurried == last.Hurried {
			t.Errorf("%d MB: the mark was behind at %d steps, hurried %d times: a test of nothing", alive, s.Over-last.Over, s.Hurried-last.Hurried)
		}
		if nursery != h.cfg.MinorTrigger/8 {
			t.Errorf("%d MB: a nursery of %d KB while the mark is behind", alive, nursery>>10)
		}
		if limit := h.steps.pace.cap + 2*look; most > limit {
			t.Errorf("%d MB: a pause of %v, want %v at the most", alive, most, limit)
		}
		h.Close()
	}
}

// Both bounds at work at once: a program that lets go of what it made some time ago, on
// a machine too slow for its marks, which are behind, have more steps for that (behind)
// and are ended by the heap's growth, while each leaves much that is dead, of which a
// quarter of the heap may count as alive (diedBehind). No mark lets the heap grow by
// more than its bound, and the heap settles at nine times what is alive at the most.
func TestOutrunMarksAreBoundedTogether(t *testing.T) {
	t.Parallel()
	const mb, kept, aging = 1 << 20, 24, 8 // MB alive for good, and for some time
	const look = 6 * time.Millisecond      // between two looks of a step at the clock
	var h *Heap
	now := time.Duration(0)
	h, err := New(Config{Steps: StepMode{On: true, Small: true}, Hooks: &ReserveHooks{Clock: func() time.Duration {
		if h != nil && h.recordMajorActive {
			now += look
		} else {
			now += 10 * time.Microsecond
		}
		return now
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var roots []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range roots {
			v.VisitRef(r)
		}
	}
	add := func(slots uint32) Ref {
		ref, err := h.AllocValueArray(KindValueArray, slots)
		if err != nil {
			t.Fatal(err)
		}
		for i := range slots {
			*h.ValueArraySlotPtr(ref, i) = Undefined
		}
		h.ValueArrayHeader(ref).InitLen = slots
		return ref
	}
	// What lives for good is small, so that a step, which looks at the clock after so
	// many objects, marks less of it than is allocated until the next: what lives for
	// some time the minor collections mark.
	for range kept {
		all := add(mb / 128)
		roots = append(roots, all)
		for i := range uint32(mb / 128) {
			h.StoreElem(all, i, ObjectValue(add(14)))
			h.Safepoint()
		}
	}
	for range aging << 10 {
		roots = append(roots, add(126))
		h.Safepoint()
	}
	h.CollectMajor()
	alive, was := h.inUse(), h.steps.stats
	most, behind, marks := uint64(0), uint64(0), 0
	next, open, bound := kept, h.steps.on, uint64(0)
	for i := 0; marks < 12; i++ {
		if i == 4<<20 {
			t.Fatalf("%d marks have ended after %d objects", marks, i)
		}
		roots[next] = add(126) // in place of the oldest
		if next++; next == len(roots) {
			next = kept
		}
		h.Safepoint()
		n := h.inUse() + h.smallAllocSinceGC
		most = max(most, n)
		switch m := &h.steps; {
		case m.on && !open:
			bound = m.from + max(m.from/2, 32*mb) + h.cfg.MinorTrigger/4 + mb
		case !m.on && open:
			marks++
			if h.inUse() < h.lastInUse() {
				t.Fatalf("%d bytes count of %d", h.lastInUse(), h.inUse())
			}
			behind = max(behind, h.inUse()-h.lastInUse())
		}
		if open = h.steps.on; open && n > bound {
			t.Fatalf("mark %d: %d MB in use, want %d at the most", marks, n/mb, bound/mb)
		}
	}
	s := h.steps.stats
	t.Logf("%d MB alive, %d in use at the most; %d of %d marks hurried, %d steps behind, %d MB at the most thought dead", alive/mb, most/mb, s.Hurried-was.Hurried, marks, s.Over-was.Over, behind/mb)
	if s.Hurried-was.Hurried < 6 || s.Over-was.Over < 30 || behind == 0 {
		t.Error("the marks keep up with the program: a test of nothing")
	}
	if most > 9*alive {
		t.Errorf("%d MB in use with %d alive, want nine times at the most", most/mb, alive/mb)
	}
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

// Between two turns a step is due once four times as long has passed as the last took.
// That is asked several times a turn, and of the clock once.
func TestStepDueLooksOnceATurnAtTheClock(t *testing.T) {
	t.Parallel()
	now, reads := time.Duration(0), 0
	h, err := New(Config{Steps: StepMode{On: true, Small: true}, Hooks: &ReserveHooks{Clock: func() time.Duration { reads++; return now }}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.OpenHandleScope()
	h.PinValue(ObjectValue(stepsArray(t, h, KindValueArray, 10)))
	h.minorOnly()
	h.openMark()
	if !h.stepDue() {
		t.Error("no step is due at the turn after the mark was opened")
	}
	h.steps.took, h.steps.ended, reads = time.Millisecond, now, 0
	for turn := 1; turn <= 40; turn++ {
		now += 100 * time.Microsecond
		h.Polled()
		for range 3 {
			if due := h.stepDue(); due != (turn == 40) {
				t.Fatalf("after %d turns of 0.1 ms a step is due: %v", turn, due)
			}
		}
		if turn < 40 && reads != turn {
			t.Fatalf("%d looks at the clock in %d turns", reads, turn)
		}
	}
	h.steps.ended = now // a step in the same turn, after which it is asked anew
	reads = 0
	if h.stepDue() || reads != 1 {
		t.Errorf("a step is due right after one, or the clock was not asked: %d looks", reads)
	}
}

// TestCallsEndsLookAtTheClock: the host's calls make an open mark's steps due though no turn
// ends, and look at the clock once in quietTurns calls and no more.
func TestCallsEndsLookAtTheClock(t *testing.T) {
	t.Parallel()
	now, reads := time.Duration(0), 0
	h, err := New(Config{Steps: StepMode{On: true, Small: true}, Hooks: &ReserveHooks{Clock: func() time.Duration { reads++; return now }}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if h.DueAtEnd() || reads != 0 {
		t.Fatalf("with no mark open the clock is looked at %d times", reads)
	}
	h.openMark()
	h.steps.ended, h.steps.took = h.stepNow(), time.Millisecond
	const calls = 40 * quietTurns
	reads = 0
	for n := range calls {
		if h.DueAtEnd() {
			t.Fatalf("a step is due after %d calls and no time", n)
		}
	}
	if most := calls/quietTurns + 1; reads > most {
		t.Errorf("the clock was looked at %d times in %d calls, want %d at the most", reads, calls, most)
	}
	now += 4 * time.Millisecond
	n := 1
	for ; !h.DueAtEnd() && n < calls; n++ {
	}
	if n > quietTurns {
		t.Errorf("the step that had its time was due after %d calls, want %d at the most", n, quietTurns)
	}
}

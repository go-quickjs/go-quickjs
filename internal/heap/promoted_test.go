package heap

import (
	"strings"
	"testing"
	"unsafe"
)

// What a minor collection keeps with a mark open counts as reached if all it refers
// to is seen there: of each such kind, a young object and an old one that the mark had
// not come to are reached with it, and its layout and other records are. One of
// another kind is left to the mark, which is given it by whatever refers to it.
// Nothing of it is scanned twice, and the end of the mark finds what a stroke does.
func TestPromotedCountsAsReached(t *testing.T) {
	t.Parallel()
	type parts struct {
		old, young             Ref
		shape, realm, template uint32
	}
	array := func(h *Heap, vals ...Ref) (Ref, error) {
		a, err := h.AllocValueArray(KindValueArray, uint32(len(vals)))
		for i, v := range vals {
			*h.ValueArraySlotPtr(a, uint32(i)) = ObjectValue(v)
		}
		h.ValueArrayHeader(a).InitLen = uint32(len(vals))
		return a, err
	}
	for name, c := range map[string]struct {
		make   func(h *Heap, p *parts) (Ref, error)
		passes bool // is left to the mark
		shaped bool
	}{
		"object": {make: func(h *Heap, p *parts) (Ref, error) {
			o, err := h.AllocObject(p.shape, 2)
			h.SetInlineProp(o, 0, ObjectValue(p.old))
			h.SetInlineProp(o, 1, ObjectValue(p.young))
			return o, err
		}, shaped: true},
		"object with a table": {make: func(h *Heap, p *parts) (Ref, error) {
			o, err := h.AllocObject(p.shape, 0)
			for _, v := range []Ref{p.old, p.young, p.old, p.old, p.old, p.young} {
				if _, err := h.ObjAppendProp(o, ObjectValue(v)); err != nil {
					return o, err
				}
			}
			return o, err
		}, shaped: true},
		"array": {make: func(h *Heap, p *parts) (Ref, error) {
			store, err := array(h, p.old, p.young)
			if err != nil {
				return store, err
			}
			a, err := h.AllocArrayWithFlags(p.shape, 0, 0)
			ah := h.ArrayHeader(a)
			ah.Elems, ah.Length = h.cage.refOf(h.cage.addrOf(store)+ValueArrayHdrSize), 2
			return a, err
		}, shaped: true},
		"arrow function": {make: func(h *Heap, p *parts) (Ref, error) {
			fn, err := h.AllocFunctionWithFlags(p.shape, 0, 1, FuncFlagArrow)
			*(*Ref)(unsafe.Add(h.cage.ptrAt(fn), FunctionHdrSize)) = p.young
			*h.FuncArrowThis(fn) = ObjectValue(p.old)
			f := h.FunctionHeader(fn)
			f.Realm, f.Template = p.realm, p.template
			return fn, err
		}, shaped: true},
		"function of Go's": {make: func(h *Heap, p *parts) (Ref, error) {
			fn, err := h.AllocFunctionWithFlags(p.shape, 0, 2, FuncFlagValues)
			vals := h.FuncValues(fn)
			vals[0], vals[1] = ObjectValue(p.old), ObjectValue(p.young)
			f := h.FunctionHeader(fn)
			f.Realm, f.Template = p.realm, p.template
			return fn, err
		}, shaped: true},
		"values": {make: func(h *Heap, p *parts) (Ref, error) { return array(h, p.old, p.young) }},
		"captured variable": {make: func(h *Heap, p *parts) (Ref, error) {
			v, _ := array(h, p.old, p.young)
			return h.AllocCell(ObjectValue(v))
		}},
		"rope": {make: func(h *Heap, p *parts) (Ref, error) { return h.AllocConsStringFlags(p.old, p.young, 2, 2, 0) }},
		"exotic object": {make: func(h *Heap, p *parts) (Ref, error) {
			o, err := h.AllocExotic(KindExotic, p.shape, 2, ObjFlagHasExt)
			h.SetInlineProp(o, 0, ObjectValue(p.old))
			h.SetInlineProp(o, 1, ObjectValue(p.young))
			return o, err
		}, passes: true, shaped: true},
		"payload": {make: func(h *Heap, p *parts) (Ref, error) {
			o, err := h.AllocExotic(KindObject, p.shape, 0, ObjFlagHasExt)
			h.AttachExtern(o, &testPayload{refs: []Ref{p.old, p.young}}, 64)
			return o, err
		}, passes: true, shaped: true},
		"accessor": {make: func(h *Heap, p *parts) (Ref, error) { return h.AllocAccessor(p.old, p.young) }, passes: true},
	} {
		for _, poison := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "", true: ", poisoned"}[poison], func(t *testing.T) {
				t.Parallel()
				h, err := New(Config{Checks: Checks{Poison: poison}, Steps: StepMode{On: true, Small: true}})
				if err != nil {
					t.Fatal(err)
				}
				defer h.Close()
				h.OpenHandleScope()
				one := func() (Ref, error) { return h.AllocFlatASCIIString("some text") }
				p := &parts{old: letGo(t, h, one)}
				tables := [3]RecordTable{RecordShape, RecordRealm, RecordTemplate}
				for i, id := range []*uint32{&p.shape, &p.realm, &p.template} {
					*id = h.RegisterRecord(tables[i], &testShapeRecord{})
				}
				h.markOpened()
				if h.Header(p.old).Color() == h.alsoLive || h.isRecordReached(RecordShape, p.shape) {
					t.Fatal("the mark has reached what nothing refers to")
				}
				if p.young, err = one(); err != nil {
					t.Fatal(err)
				}
				o, err := c.make(h, p)
				if err != nil {
					t.Fatal(err)
				}
				holder, err := array(h, o)
				if err != nil {
					t.Fatal(err)
				}
				scope := h.OpenHandleScope()
				h.PinValue(ObjectValue(holder))
				h.minorOnly()
				h.CloseHandleScope(scope)

				reached := func(ref Ref) bool { return h.Header(ref).Color() == h.alsoLive }
				if !reached(holder) || !reached(o) {
					t.Fatalf("the array is reached %v, what it holds %v", reached(holder), reached(o))
				}
				if s := &h.goStack; s.on && is64Bit == 1 {
					// The map of where objects begin, that of the mark too, by which a word
					// of the stack is found to lead to one.
					for _, ref := range []Ref{holder, o, p.young} {
						at, bit := uint32(ref-h.cage.firstRef)>>6, uint64(1)<<(ref&63)
						if s.starts[at]&bit == 0 || (h.steps.starts[at]&bit != 0) != reached(ref) {
							t.Errorf("%#x, reached %v, begins by the map %v, by the mark's %v", ref, reached(ref), s.starts[at]&bit != 0, h.steps.starts[at]&bit != 0)
						}
					}
				}
				for h.steps.marksLeft() {
					if !c.passes {
						if n := len(h.steps.work); n != 0 {
							t.Errorf("%d objects are to be scanned that the minor collection was through", n)
						}
					}
					h.step(stepLeast)
				}
				if !reached(p.old) || !reached(p.young) {
					t.Errorf("the old object is reached %v, the young one %v", reached(p.old), reached(p.young))
				}
				if got := h.isRecordReached(RecordShape, p.shape); got != c.shaped {
					t.Errorf("the layout is reached %v", got)
				}
				if fn := strings.Contains(name, "function"); h.isRecordReached(RecordRealm, p.realm) != fn || h.isRecordReached(RecordTemplate, p.template) != fn {
					t.Errorf("the realm is reached %v, the template %v", h.isRecordReached(RecordRealm, p.realm), h.isRecordReached(RecordTemplate, p.template))
				}
				if poison {
					h.checkStep()
				}
				// Nothing has any of it, and the mark that is open keeps it all the
				// same: whole, so that a word that leads to it then finds it so.
				h.minorOnly()
				h.lastStep()
				h.VerifyHeap()
				for _, ref := range []Ref{holder, o, p.old, p.young} {
					if !h.IsLive(ref) {
						t.Errorf("%#x is dead, and what refers to it is not", ref)
					}
				}
				count := h.stats.LastMajorLiveCount
				h.CollectMajor()
				h.minorOnly()
				if h.steps.on {
					h.lastStep()
				}
				if n := h.stats.LastMajorLiveCount; n > count-4 {
					t.Errorf("%d objects were left, %d after the next collection: what died behind the mark is not gone", count, n)
				}
			})
		}
	}
}

// What has died behind a mark is kept by it, and may refer to nothing that the sweep
// frees: a word that leads to it later would have a collection follow that. The look
// at the end of the mark finds a reference that no barrier told of there too, where
// marking once more, at a stroke, does not come.
func TestWhatDiedBehindAMarkIsWhole(t *testing.T) {
	t.Parallel()
	for _, table := range []bool{false, true} {
		for _, told := range []bool{false, true} {
			h, _ := stepsHeap(t, StepMode{})
			lost := letGo(t, h, func() (Ref, error) { return h.AllocObject(0, 0) })
			h.markOpened()
			dead := letGo(t, h, func() (Ref, error) {
				o, err := h.AllocObject(0, 1)
				h.SetInlineProp(o, 0, Undefined)
				for range 20 {
					if _, err := h.ObjAppendProp(o, Undefined); err != nil {
						t.Fatal(err)
					}
				}
				return o, err
			})
			at := h.ObjPropStoreRef(dead)
			if table {
				// The object goes, as a stale word leads to its table alone.
				h.Header(dead).Flags = h.Header(dead).Flags&^ColorMask | h.liveColor
			}
			*h.ValueArraySlotPtr(at, 9) = ObjectValue(lost)
			if told {
				h.ObjectBarrier(dead)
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
			if told && (found != "" || !h.IsLive(lost)) || !told && !strings.Contains(found, "not reached") {
				t.Errorf("a table alone %v, told %v: the end of the mark found %q", table, told, found)
			}
		}
	}
}

// A minor collection gives the mark each of many old objects that what it keeps refers
// to, though it remembers only the last few it has given (stepMark.told), and one that
// is named again and again once.
func TestPromotedNamesManyOld(t *testing.T) {
	t.Parallel()
	h, err := New(Config{Steps: StepMode{On: true, Small: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.OpenHandleScope()
	const n = 3 * toldRefs
	var old []Ref
	letGo(t, h, func() (Ref, error) {
		all := stepsArray(t, h, KindValueArray, n)
		for i := range uint32(n) {
			o, err := h.AllocObject(0, 1)
			if err != nil {
				t.Fatal(err)
			}
			h.SetInlineProp(o, 0, Undefined)
			h.StoreElem(all, i, ObjectValue(o))
			old = append(old, o)
		}
		return all, nil
	})
	h.markOpened()
	young := stepsArray(t, h, KindValueArray, 3*n)
	for i := range uint32(3 * n) {
		o := old[0]
		if i%3 == 0 {
			o = old[i/3]
		}
		h.StoreElem(young, i, ObjectValue(o))
	}
	h.PinValue(ObjectValue(young))
	h.minorOnly()
	if got := len(h.steps.work); got > n+1 {
		t.Errorf("the mark has %d objects to scan, want each of the %d once", got, n)
	}
	for h.steps.marksLeft() {
		h.step(stepLeast)
	}
	for i, o := range old {
		if h.Header(o).Color() != h.alsoLive {
			t.Fatalf("the old object %d of %d is not reached", i, n)
		}
	}
}

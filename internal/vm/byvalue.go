package vm

import (
	"math/bits"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A closure may take by value what its maker never assigns once the
// closure is made (bytecode.UpvalueDesc's ByValue): a const initialized
// by then, a parameter nothing stores to or aliases through arguments. It
// copies the value into a closed cell of its own, which no frame keeps open
// and closes as it returns.

// newClosureByValue is newClosureIn for the template tmpl, some of whose
// captures are by value, made in f, whose captured locals are on its slots.
//
// Register code's captured locals are its window's registers, caps the
// register of each of tmpl's upvalues (bytecode.RegCode's Caps) and wb the
// window's base; caps is nil where newClosureIn makes it.
func newClosureByValue[_ any](r *Runtime, f *frame, tmpl *closure, caps []uint16, wb int) Object {
	r.EnterNoGC()
	defer r.LeaveNoGC()
	descs := tmpl.fn.Upvalues
	o, fd, upvalues := r.newFunction(f, tmpl)
	for i, desc := range descs {
		if !desc.FromParent {
			upvalues[i] = r.captures(f.callee)[desc.Index]
			continue
		}
		if desc.ByValue {
			upvalues[i] = r.newClosedUpval(*capturedSlot(r, f, desc, i, caps, wb))
			continue
		}
		slot := capturedSlot(r, f, desc, i, caps, wb)
		u := r.openOn(f, slot)
		if u == 0 {
			u = r.newOpenUpvalPtr(slot)
			f.openUpvalues = append(f.openUpvalues, u)
		}
		upvalues[i] = u
	}

	made := r.finishClosure(f, tmpl, o, fd)
	if verifyShapes {
		checkScopes(tmpl.fn, fd.extra)
	}
	return made
}

// capturedSlot is where f keeps the local upvalue i of a closure it makes
// captures, desc: its slot, or for register code (caps not nil) its
// register.
func capturedSlot(r *Runtime, f *frame, desc bytecode.UpvalueDesc, i int, caps []uint16, wb int) *Value {
	if caps != nil {
		return &r.stack[wb+int(caps[i])]
	}
	return &f.locals[desc.Index]
}

// openMany is how many upvalues a frame has open for openOn to look for one in
// the runtime's index.
const openMany = 16

// openOn is the upvalue of f's that is open on slot, 0 where there is none: a
// cell is asked for the slot it is open on, not for the slot's address. A
// function that holds a program's others has thousands open, asks for each
// binding of each function it makes, and learns most often that it is the
// first to capture it: that is asked of an index of the list (openIndex).
func (r *Runtime) openOn(f *frame, slot *Value) upvalue {
	at := uint32(r.heap.RefOf(uintptr(unsafe.Pointer(slot))))
	if len(f.openUpvalues) > openMany {
		if u, ok := r.openIndex.find(r.heap, f.openUpvalues, at); ok {
			if r.heap.Checked() && u != openIn(r.heap, f.openUpvalues, at) {
				panic("vm: the index of a frame's open upvalues is not its list's")
			}
			return u
		}
	}
	return openIn(r.heap, f.openUpvalues, at)
}

// openIn is the upvalue of list that is open on the slot at, 0 for none.
func openIn(h *heap.Heap, list []upvalue, at uint32) upvalue {
	for _, u := range list {
		// 0 is one not made, the memory limit met.
		if u != 0 && openAt(h, u, at) {
			return u
		}
	}
	return 0
}

func openAt(h *heap.Heap, u upvalue, at uint32) bool {
	c := h.CellHeader(heap.Ref(u))
	return c.Aux32 == at && c.Aux16&heap.CellOpen != 0
}

// An openIndex finds in a frame's list of its open upvalues the one that is
// open on a slot, or that there is none, without going through the list. It is
// of one list at a time, the last that was asked twice in a row, and is brought
// up to date as it is asked: what opens an upvalue adds it at the list's end,
// and what closes some takes them out, wherever it does so. As an upvalue is
// in a list once, the list up to a place is as it was where the same one is at
// that place still. (An arguments object's own cell, which goes before the
// others, is open on no slot.) A closed upvalue is known by itself. The next
// collection may free those, and the index begins anew (reset).
type openIndex struct {
	seen   []upvalue  // the list, as it is in slots
	slots  []openSlot // by the slot, the last opened on it; the next free place where another's is taken
	used   int        // the places taken
	missed uintptr    // the list that was asked for last and is not the index's
}

type openSlot struct {
	at uint32
	u  upvalue
}

// find is list's upvalue open on at, 0 for none, where list is x's or becomes
// it.
func (x *openIndex) find(h *heap.Heap, list []upvalue, at uint32) (upvalue, bool) {
	n := min(len(x.seen), len(list))
	if n == 0 || list[n-1] != x.seen[n-1] {
		// Frames that ask by turns do not each make the index anew.
		if of := uintptr(unsafe.Pointer(&list[0])); of != x.missed {
			x.missed = of
			return 0, false
		}
		n = 0
	}
	x.missed = 0
	if n < len(list) {
		if n == 0 || 2*(x.used+len(list)-n) > len(x.slots) {
			n = 0
			x.used = 0
			// Of the room there is, what the list needs: another's may have
			// been far longer.
			if size := 1 << bits.Len(uint(4*len(list))); size <= cap(x.slots) {
				x.slots = x.slots[:size]
				clear(x.slots)
			} else {
				x.slots = make([]openSlot, size)
			}
		}
		for _, u := range list[n:] {
			if u == 0 {
				continue
			}
			c := h.CellHeader(heap.Ref(u))
			if c.Aux16&heap.CellOpen == 0 {
				continue
			}
			s := x.place(c.Aux32)
			if s.u == 0 {
				x.used++
			}
			*s = openSlot{c.Aux32, u}
		}
	}
	x.seen = append(x.seen[:n], list[n:]...)
	if u := x.place(at).u; u != 0 && openAt(h, u, at) {
		return u, true
	}
	return 0, true
}

// place is at's place, or the free one it would take.
func (x *openIndex) place(at uint32) *openSlot {
	mask := uint32(len(x.slots) - 1)
	for i := at; ; i++ {
		if s := &x.slots[i&mask]; s.u == 0 || s.at == at {
			return s
		}
	}
}

// reset has x forget the list, before a collection frees an upvalue; a major
// one gives its room back too. Nothing of it is left to name what the
// collection frees: what walks the runtime's memory reads the places too.
func (x *openIndex) reset(major bool) {
	if major {
		*x = openIndex{}
		return
	}
	clear(x.seen)
	clear(x.slots)
	x.seen, x.used, x.missed = x.seen[:0], 0, 0
}

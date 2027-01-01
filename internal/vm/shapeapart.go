package vm

import (
	"fmt"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// objectRoom is the offset of inline property slots in an ordinary engine-heap Object.
const objectRoom = heap.ObjectHdrSize

type apartWhy uint8

const (
	apartGrown apartWhy = iota
	apartReserved
	apartMade
	apartMoved
	apartWhys
)

func (r *Runtime) noteApart(o Object, why apartWhy) {
	h := r.head(o)
	if s := r.headShape(h); s != nil && !s.apart && !headHoldsValues(h) {
		r.noteApartSlow(o, why)
	}
}

//go:noinline
func (r *Runtime) noteApartSlow(o Object, why apartWhy) {
	if r.objValc(o) != 0 {
		r.markApart(r.objShape(o), why)
	}
}

//go:noinline
func (r *Runtime) markApart(s *shape, why apartWhy) {
	if s == nil || s.unique || s.loose || s.apart {
		return
	}
	news := !s.isApart()
	s.apart = true
	if s.side != nil && s.side.inside != nil {
		insideBroken[struct{}](s)
	}
	if news && s.tree != nil {
		s.tree.stats.Apart[why]++
	}
	if s.parent == nil && s.rootClass == ctorRootClass && s.proto != 0 {
		if ps := r.objShape(s.proto); ps != nil && ps.unique {
			for i := 0; ; i++ {
				k := rootAt[struct{}](ps, i)
				if k == nil {
					break
				}
				if k != s && k.rootClass == ctorRootClass && k.tree == s.tree {
					r.markApart(k, why)
				}
			}
		}
	}
}

func (s *shape) isApart() bool {
	for ; s != nil; s = s.parent {
		if s.apart {
			return true
		}
	}
	return false
}

func (s *shape) valuesInside() bool {
	if s == nil || s.unique || s.loose {
		return false
	}
	root := s
	for p := s; p != nil; p = p.parent {
		if p.apart {
			s.apart = true
			return false
		}
		root = p
	}
	return root.rootClass == ClassObject || root.rootClass == ctorRootClass || root.rootClass == emptyRootClass
}

func (r *Runtime) holdsValues(o Object) bool {
	return headHoldsValues(r.head(o))
}

// headHoldsValues is holdsValues of the object of the header h, whose count of
// values is 255 where they lie in a store of their own.
func headHoldsValues(h *heap.ObjectHeader) bool { return h.Vals != 0 && h.Valn != 255 }

func (r *Runtime) checkApart(o Object) error {
	if r.head(o).Aux32 == 0 {
		return fmt.Errorf("an object of class %d, flags %#x, has the number of an empty cache's layout", r.objClass(o), r.objFlags(o))
	}
	s := r.objShape(o)
	if !s.valuesInside() || r.objValc(o) == 0 && r.objValn(o) == 0 || r.holdsValues(o) {
		return nil
	}
	return fmt.Errorf("an object of class %d, flags %#x, has %d values of room for %d in a table apart, and its layout of keys %v, from a root of class %d and room %d, is not marked",
		r.objClass(o), r.objFlags(o), r.objValn(o), r.objValc(o), s.keys[:s.n], s.root().rootClass, s.root().slack)
}

type ApartHeap struct {
	Objects, Inside, Promised int
	Unmarked                  int
	First                     error
}

func (r *Runtime) ApartHeap() ApartHeap {
	var h ApartHeap
	if r == nil || r.heap == nil || r.heapClosed {
		return h
	}
	m := r.meter
	if m == nil {
		r.shapes.walks++
		m = &memoryMeter{seen: map[unsafe.Pointer]struct{}{}, epoch: r.shapes.walks}
	}
	m.visit = func(o Object) { // gcroot: its error is checkApart's, of text alone
		if err := r.checkApart(o); err != nil {
			if h.Unmarked++; h.First == nil {
				h.First = err
			}
		}
		if r.objClass(o) != ClassObject || r.objValn(o) == 0 {
			return
		}
		h.Objects++
		if r.holdsValues(o) {
			h.Inside++
		}
		if r.objShape(o).valuesInside() {
			h.Promised++
		}
	}
	m.walk(r)
	m.visit = nil
	return h
}

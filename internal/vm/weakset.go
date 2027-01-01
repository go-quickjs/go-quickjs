package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// WeakSet backed by Runtime.heap's KindEphemeronTable (via weakMap storing
// (member, True) pairs). Dead members are cleared to DeletedKey during minor
// and major GC with zero Go weak.Pointers.

type weakSet struct {
	m weakMap
}

func newWeakSet(owner Object) *weakSet {
	return &weakSet{m: weakMap{owner: owner}}
}

func (s *weakSet) TracePayload(v *heap.Visitor) {
	if s != nil {
		s.m.TracePayload(v)
	}
}

func (s *weakSet) add(r *Runtime, v Value) bool {
	return s.m.set(r, v, True)
}

func (s *weakSet) has(r *Runtime, v Value) bool {
	_, ok := s.m.get(r, v)
	return ok
}

func (s *weakSet) delete(r *Runtime, v Value) bool {
	return s.m.delete(r, v)
}

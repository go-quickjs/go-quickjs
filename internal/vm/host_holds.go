package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// HostHeld is memory of a host package's own, the owner of a buffer (HostArrayBuffer,
// HostSharedMemory), that goes once nothing reaches it, whatever slices of it there are. Hold
// keeps its bytes until Drop is called as many times.
type HostHeld interface {
	Hold()
	Drop()
}

// HeldBytes is Bytes for a host to have for as long as it has not released the value, whose
// root is root, nor closed the runtime.
//
// The bytes of most buffers are Go's, which a slice keeps. Memory of a host package's is held:
// once in the runtime (holds), with how many values have asked for its bytes and were not
// released, each of which its root knows; the values of a scope are one of these
// (holdsInScope). So a value that is dropped leaves nothing of its own behind, however many
// there are, and the memory stays until the runtime is closed.
func (r *Runtime) HeldBytes(v Value, root *heap.RootCell) ([]byte, bool) {
	b, has := r.Bytes(v)
	if has && root != nil && (root.IsScope() || !root.Holds()) {
		if m := r.holdable(v); m != nil && (!root.IsScope() || r.holdsInScope(root, m)) {
			if r.holds == nil {
				r.holds = make(map[HostHeld]int)
			}
			if r.holds[m] == 0 {
				m.Hold()
			}
			r.holds[m]++
			root.SetHolds(true)
		}
	}
	return b, has
}

// holdsInScope notes that a value of the scope whose cell root is has asked for the bytes of m,
// and reports whether none has before. The values of a scope share the cell, and those of one
// may have asked for the bytes of many memories: each is held once for all of them.
func (r *Runtime) holdsInScope(root *heap.RootCell, m HostHeld) bool {
	of := r.scopeHolds[root]
	if _, has := of[m]; has {
		return false
	}
	if of == nil {
		if r.scopeHolds == nil {
			r.scopeHolds = make(map[*heap.RootCell]map[HostHeld]struct{})
		}
		of = make(map[HostHeld]struct{})
		r.scopeHolds[root] = of
	}
	of[m] = struct{}{}
	return true
}

// dropScopeHolds takes back what HeldBytes has given of the values of the scope whose cell root
// is, as the scope ends.
func (r *Runtime) dropScopeHolds(root *heap.RootCell) {
	if !root.Holds() {
		return
	}
	root.SetHolds(false)
	for m := range r.scopeHolds[root] {
		r.dropOne(m)
	}
	delete(r.scopeHolds, root)
}

// dropOne takes back one hold of m.
func (r *Runtime) dropOne(m HostHeld) {
	if r.holds[m]--; r.holds[m] == 0 {
		delete(r.holds, m)
		m.Drop()
	}
}

// dropHold takes back what HeldBytes has given of v, whose root is root and has not been
// released. A heap that a panic has broken is not read: closing the runtime takes it back.
func (r *Runtime) dropHold(v Value, root *heap.RootCell) {
	if !root.Holds() || r.heapClosed || r.heap.Broken() {
		return
	}
	root.SetHolds(false)
	r.dropOne(r.holdable(v)) // the one it was: a buffer that is detached keeps its owner
}

// dropHolds takes back all that HeldBytes has given, as the runtime is closed.
func (r *Runtime) dropHolds() {
	for m := range r.holds {
		m.Drop()
	}
	r.holds, r.scopeHolds = nil, nil
}

// BytesHeld is how many memories are held for values whose bytes the host was given, and how many
// values that were not released they are held for.
func (r *Runtime) BytesHeld() (memories, values int) {
	for _, n := range r.holds {
		values += n
	}
	return len(r.holds), values
}

// holdable is the memory of a host package's that the bytes of v, a buffer or a view of one, lie
// in, or nil for bytes that are Go's.
func (r *Runtime) holdable(v Value) HostHeld {
	var b *arrayBufferData
	switch d := r.objData(v.Object()).(type) {
	case *arrayBufferData:
		b = d
	case *typedArrayData:
		b, _ = r.objData(d.buffer).(*arrayBufferData)
	case *dataViewData:
		b, _ = r.objData(d.buffer).(*arrayBufferData)
	}
	if b == nil {
		return nil
	}
	var owner any
	switch {
	case b.host != nil:
		owner = b.host.owner
	case b.block != nil && b.block.host != nil:
		owner = b.block.host.owner
	}
	m, _ := owner.(HostHeld)
	return m
}

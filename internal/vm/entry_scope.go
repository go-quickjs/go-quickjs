package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// KeepInScope has the scope of cell keep v, unless it has ended. The caller has r.
func (r *Runtime) KeepInScope(cell *heap.RootCell, v Value) {
	if !r.heapClosed && !cell.Released() {
		r.heap.KeepInScope(cell, v.HeapValue())
	}
}

// CloseScope ends the scope of cell. The caller has r.
func (r *Runtime) CloseScope(cell *heap.RootCell) {
	if r.heapClosed {
		cell.End()
		return
	}
	r.dropScopeHolds(cell)
	r.heap.CloseScope(cell)
}

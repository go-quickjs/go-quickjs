package vm

import "fmt"

// watchLeaf is native, the own function of the native leaf op, in a heap that checks the code
// round it: it panics where a collection came while it ran without a frame. Whoever calls it
// so has its arguments in variables alone, and where it fails calls the built-in again
// with them (callDirect). The function is replaced where the leaf is made, so that every
// way to call it asks, and a heap with no checks asks nothing. It sees a collection that ended,
// not a safepoint with nothing due: a run that collects at every safepoint shows that none
// is reached.
func (r *Runtime) watchLeaf(op uint8, native NativeFunc) NativeFunc {
	if !r.heap.Checked() {
		return native
	}
	return func(r *Runtime, this Value, args []Value) (Value, error) {
		n := r.heap.GCCycles()
		v, err := native(r, this, args)
		if r.heap.GCCycles() != n && !r.runs(op) {
			panic(fmt.Sprintf("vm: the leaf %d, called without a frame, came to a collection", op))
		}
		return v, err
	}
}

// runs reports whether the top frame is the built-in's whose leaf is op.
func (r *Runtime) runs(op uint8) bool {
	if r.frameDepth == 0 {
		return false
	}
	fd := r.objFn(r.frameAt(r.frameDepth - 1).callee)
	return fd != nil && fd.elemOp == op
}

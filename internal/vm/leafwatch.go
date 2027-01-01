package vm

import (
	"fmt"
	"unsafe"
)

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
	native = r.watchHeld(fmt.Sprintf("leaf %d", op), native)
	return func(r *Runtime, this Value, args []Value) (Value, error) {
		n := r.heap.GCCycles()
		v, err := native(r, this, args)
		if r.heap.GCCycles() != n && !r.runs(op) {
			panic(fmt.Sprintf("vm: the leaf %d, called without a frame, came to a collection", op))
		}
		return v, err
	}
}

// watchHeld is native, a built-in's function or a leaf's of native code's, in a heap that
// checks the code round it: it panics where that comes back with more held than there was,
// or less, by whichever way out. Nobody that calls a built-in closes a scope for it
// (heldrefs.go). Every function of Go's an object is made of is given this (TestBuiltinsAreWatched),
// and a heap with no checks asks nothing.
func (r *Runtime) watchHeld(name string, native NativeFunc) NativeFunc {
	if !r.heap.Checked() {
		return native
	}
	return heldWatched(name, native)
}

// heldWatched is watchHeld's function round native. It is known to hold nothing by its name
// (holdsNothing), so that it is not inlined: this and args are the built-in's frame's, and
// what that gives is in no variable before it is back.
//
//go:noinline
func heldWatched(name string, native NativeFunc) NativeFunc {
	w := &heldWatch{name, native}
	return func(r *Runtime, this Value, args []Value) (Value, error) {
		was := r.heldNow()
		v, err := w.inner(r, this, args)
		if is := r.heldNow(); is != was {
			panic(fmt.Sprintf("vm: the built-in %q came back with what is held changed: %v values, atoms and lists, and %v before", w.name, is, was))
		}
		return v, err
	}
}

// heldWatch is what a function of heldWatched's has.
type heldWatch struct {
	name  string
	inner NativeFunc
}

// unwatched is the function that watchHeld was given for f, or f.
func unwatched(f NativeFunc) NativeFunc {
	type closure struct { // as Go lays one out that has a pointer alone
		code  uintptr
		watch *heldWatch
	}
	of := func(f *NativeFunc) *closure { return *(**closure)(unsafe.Pointer(f)) }
	for none := heldWatched("", nil); f != nil && of(&f).code == of(&none).code; {
		f = of(&f).watch.inner
	}
	return f
}

// runs reports whether the top frame is the built-in's whose leaf is op.
func (r *Runtime) runs(op uint8) bool {
	if r.frameDepth == 0 {
		return false
	}
	fd := r.objFn(r.frameAt(r.frameDepth - 1).callee)
	return fd != nil && fd.elemOp == op
}

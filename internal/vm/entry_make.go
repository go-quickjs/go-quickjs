package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// MakeObject makes an empty object for the host, and the root of its value, where that is
// all there is to do, and reports whether it was. As a read of ReadProp's it has the
// runtime for as long as it takes, and needs nothing of what an entry holds off and puts
// back (EnterGuard): the object lies in room that is there, so that no collection comes
// while only a variable here names it.
//
// Whatever would be more it leaves alone before any of that has begun, for its caller to
// enter and make the object from the start: no room, a prototype that takes more than the
// number of its layout, a runtime that has unwound, whatever waits for the safepoint at
// an entry's end (heap.Heap.Makes).
func (r *Runtime) MakeObject() (v Value, root *heap.RootCell, made bool) {
	if r.entryDepth == 0 {
		r.take()
	}
	r.entryDepth++
	if r.unwound != nil || r.awaitsEnd() || r.heap == nil || r.heapClosed || !r.heap.Makes(r.entryDepth == 1) {
		r.leaveRead()
		return Undefined, nil, false
	}
	done := false
	defer func() {
		if !done {
			r.readBroke(recover())
		}
	}()
	if s := r.plainLayout(); s != nil {
		if ref := r.heap.ObjectInRoom(s.recordID, uint16(objExtensible)); ref != 0 {
			v = Obj(Object(ref))
			root, made = r.newHostRoot(v.HeapValue()), true
		}
	}
	done = true
	r.leaveRead()
	return v, root, made // gcroot: as ReadProp's
}

// plainLayout is the layout of an object just made with Object.prototype for its
// prototype, or nil where there is none yet, or making one takes more than its number. It
// takes what rootFor would at once and nothing else: only a unique layout is the
// prototype's own, whose parent is the first of the empty layouts of those it is the
// prototype of. Another's parent is a layout with one property less, of objects like the
// prototype. No test shows an object made with one of those, so this says what the check is
// for.
func (r *Runtime) plainLayout() *shape {
	if p := r.proto.object; p != 0 {
		if ps := r.headShape(r.head(p)); ps != nil && ps.unique {
			if s := ps.protoRoot(); s != nil && s.rootClass == ClassObject && s.tree != nil && s.recordID != 0 {
				return s
			}
		}
	}
	return nil
}

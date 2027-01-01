package vm

import (
	"unsafe"
)

// frameRoom is what a call asks whose window's end is past stackEnd or which is as
// deep as frames may go: whether its frame may be made all the same.
func (r *Runtime) frameRoom(top int) bool { return r.frameDepth < r.maxFrames && r.windowRoom(top) }

// windowRoom reports whether a window that ends at top may be used, more of the stack
// asked for first where a call there would.
func (r *Runtime) windowRoom(top int) bool { return top <= r.stackEnd || r.growStack(top) }

// stackRoom reports whether the stack has room for slots up to end, grown for them if
// need be. It is for code that has counted what it takes past its window, and for a body
// answered without a frame: refused for the stack's end alone, it is made with one, which
// at the frame limit is a RangeError.
func (r *Runtime) stackRoom(end int) bool { return end <= len(r.stack) || r.growStack(end) }

// growStack is asked where a window's end is past stackEnd. It asks the system for
// more of the stack, at least twice what it had, unless it has all of it, and reports
// whether the window fits. It does not where the stack may grow no more, or where the
// system refuses, and the call then throws the RangeError that ends a recursion.
//
//go:noinline
func (r *Runtime) growStack(end int) bool {
	n := len(r.stack)
	if n < r.stackMax && r.heapStack != nil {
		need := end + n - r.stackEnd
		for _, size := range [2]int{max(2*n, need), need} {
			// The least that will do, where the system has no more.
			if size = min(size, r.stackMax); r.heapStack.Commit(uint32(size)) == nil {
				r.setStack(size)
				break
			}
		}
	}
	return end <= len(r.stack)
}

// setStack has the stack be the first n slots of what is reserved for it, which the
// system has been asked for. Its base is where it was.
func (r *Runtime) setStack(n int) {
	r.stack = unsafe.Slice((*Value)(r.heapStack.BasePtr()), n) // elems: the value stack's, no object's
	r.stackEnd = n
	if jitBuilt {
		r.jitStackRoom()
	}
}

// giveStack lets go of what a deep recursion had of the stack past its first slots, of
// a runtime at rest that has just been collected: nothing past stackHigh is in use.
// Heap.GiveFree has given the pages back, but on Windows they stay charged until then.
func (r *Runtime) giveStack() {
	if len(r.stack) > stackFirst && max(r.stackTop, r.stackHigh) <= stackFirst && r.heapStack.Shrink(stackFirst) {
		r.setStack(stackFirst)
	}
}

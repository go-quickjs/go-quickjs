package heap

import "unsafe"

// A host that calls the engine has frames of its own above, and those of whatever
// called it: no reference lies there that nothing else has, since what the public
// API gives a host has a root. But a word there that is a number, or that no
// function under way has written, may look like a reference for as long as the host
// makes that one call, which may be all of a program's run. So the outermost entry
// says where the stack ends for the collections within it (HostEnters), and
// whatever is under way between it and a collection is read as ever.

// ArgumentHomes is how many words above the frame that has an entry's guard are read
// too, as many as any method of the public API has of arguments and results
// (internal/cmd/rootcheck, TestArgumentHomes). An argument that comes in a register has
// its home there, in the frame of the method's caller, and may be all that is left of a
// value whose cell Go's collector has let go of since the method last asked for it.
const ArgumentHomes = 14

// HostEnters says that the frame that has the variable at g, and what it calls, are all
// that may hold a reference on the goroutine's stack alone, until HostLeft. It returns
// Goroutine's answer.
func (h *Heap) HostEnters(g unsafe.Pointer) uintptr {
	if !EndsStack {
		return goRecord()
	}
	s := &h.goStack
	record, border := framePointer()
	if s.on {
		s.host, s.hostEnd = record, wordsAbove(uintptr(g), border, wordAt(record+recordBounds+wordSize))
	}
	return record
}

// HostLeft says that the entry of HostEnters has ended.
func (h *Heap) HostLeft() { h.goStack.hostEnd = 0 }

// unread is how many of the outermost words the collection that runs leaves alone.
func (s *goStack) unread() int {
	if s.hostEnd == 0 || s.host != goRecord() {
		return 0
	}
	return s.hostEnd
}

// wordsAbove is how many words of the goroutine's stack, which ends at top, lie further
// out than the frame that has the variable at p, whichever function that frame is, and
// its arguments' homes: a number that stays as it is where Go moves the stack. border is
// a frame's further in. It is 0 where the frames' own list of each other does not lead
// from there past p, which is so where p is no variable of this stack.
//
// The first border above p is a word that has the next one's address, and above it lies
// one more word before the caller's: on amd64 where the frame's function returns to, and
// on arm64, whose frames have their caller's border as their last word, where the caller
// keeps what the next function returns to.
//
//go:nosplit
//go:norace
//go:nocheckptr
func wordsAbove(p, border, top uintptr) int {
	if p < border || p >= top {
		return 0
	}
	for border <= p { // and so below top
		next := wordAt(border)
		if next <= border {
			return 0
		}
		border = next
	}
	if border >= top {
		return 0
	}
	return max(int((top-border)/wordSize)-2-ArgumentHomes, 0)
}

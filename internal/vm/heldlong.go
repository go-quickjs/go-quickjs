package vm

// A built-in that comes back with something held has it kept for good, and called again and
// again fills Go's memory with it. A heap that is checked names one at once (watchHeld), and
// the tests any entry that leaves something (checkEntryExit). Elsewhere nothing asks, as
// that would cost every call or every entry: what is held is looked at where a check for an
// interrupt comes, each few thousand calls or back edges, and where it is heldLong or more
// that is noted, and the outermost entry under way lets go of it as it ends.
//
// What grows after the entry's last check is not noted, nor what has come and gone between two.
//
// So many are no fault by themselves. A built-in may hold as much for its own work, and has
// let go of it as the entry ends, which then finds nothing to do.

// heldLong is how many values, atoms or lists held are noted.
const heldLong = 1 << 16

// What Runtime.atEnd says waits for the outermost entry's end.
//
// Either has a read or a new object of the host's made by an entry (beginRead, MakeObject),
// whose end does what waits; no answer is another for it. Within another call dueHeld has
// not, as only that call's end does it (awaitsEnd). dueRelease alone has an entry
// within another collect nothing as it ends (nestedSafepoint), and is what a use's end asks
// about (EndUse): a use has no marks to go back to, and leaves dueHeld to the next entry,
// which lets go of nothing that was held before it.
const (
	dueRelease uint8 = 1 << iota // ReleaseClosed
	dueHeld                      // cutHeld
)

// awaitsEnd reports whether a read or a new object of the host's, under way, is to be made
// by an entry for what atEnd says.
func (r *Runtime) awaitsEnd() bool {
	return r.atEnd != 0 && (r.entryDepth == 1 || r.atEnd&dueRelease != 0)
}

// longHeld is how many were held where a check found heldLong or more, and the function
// that ran there: the one that holds them, or one that is called beside it.
type longHeld struct {
	n  int
	in string
}

// heldMost is the longest of the handles, of values and of atoms, and of what is held.
func (r *Runtime) heldMost() int {
	n := r.heldNow()
	return max(n[0], n[1], n[2])
}

// noteHeld notes that n are held, for cutHeld and for the tests: once in an outermost entry.
//
//go:noinline
func (r *Runtime) noteHeld(n int) {
	r.atEnd |= dueHeld
	r.longHeld = longHeld{n: n}
	if r.frameDepth == 0 {
		return
	}
	if f := r.topFrame(); f.cl != nil {
		r.longHeld.in = f.cl.fn.Name
	} else {
		r.longHeld.in = f.native
	}
}

// cutHeld lets go, at the end of g, of all that was not held as g began. g is an outermost
// entry, and neither a frame nor a call of the host's waits: whoever held something within
// it is back, and what it gives has a root. What the host held before it is before g's marks.
// A generator or an async function that waits has what it needs in its own record, and
// neither a handle nor a list.
func (r *Runtime) cutHeld(g *EntryGuard) {
	r.atEnd &^= dueHeld
	r.longHeld = longHeld{}
	r.heap.RestoreHandleMarks(g.prevHandleValMark, g.prevHandleAtomMark)
	if g.prevHeld < len(r.held) {
		r.dropHeld(g.prevHeld)
	}
}

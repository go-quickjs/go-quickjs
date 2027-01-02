package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// Read is what became of a read that ReadProp or ReadIndex was asked for.
type Read uint8

const (
	// ReadNot is a read that was not made: its caller enters and reads from the start.
	ReadNot Read = iota
	// ReadMade is one that was: it gives the value, and the value's root if that needs one.
	ReadMade
	// ReadGetter is one that gives the getter it has found, and with it the runtime, which
	// its caller has until it enters with both (EnterFound) or lets go (LeaveFound).
	ReadGetter
)

// ReadProp is GetProp for a read of the host's that finds a value and does nothing
// else but to make its root, if it needs one, and tells whether this was one. Such a
// read runs no script, makes nothing in the engine's heap and brings about no collection,
// so that it needs nothing of what an entry holds off and puts back (EnterGuard): it has
// the runtime for as long as it takes, and that is all.
//
// Whatever would be more it leaves alone before any of that has begun, having changed
// nothing, and its caller enters and reads from the start: a getter within another call,
// a class that answers for itself, a name nobody has used yet, a collection that waits for
// a safepoint, a runtime that has unwound.
//
// An outermost read that finds a getter hands it on (ReadGetter), so that nothing is taken
// and looked up a second time. As the runtime is not given back between, no collection
// comes before the entry, and what was found still holds.
func (r *Runtime) ReadProp(v Value, of *heap.RootCell, name string) (got Value, root *heap.RootCell, how Read) {
	if !v.IsObject() || !r.beginRead() {
		return Undefined, nil, ReadNot
	}
	read := false
	defer r.endRead(&read)
	if key, known := r.atoms.hostAtomKnown(name); known {
		if got, how = r.readPlain(v.Object(), key); how == ReadMade && got.NeedsHostRoot() {
			root, how = r.readRoot(got, of)
		}
	}
	read = true
	return got, root, how // gcroot: root has it, and nothing collects before unless this panics, which gives nothing
}

// ReadIndex is ReadProp of an index.
func (r *Runtime) ReadIndex(v Value, of *heap.RootCell, i uint32) (got Value, root *heap.RootCell, how Read) {
	if i >= atomIndexTag || !v.IsObject() || !r.beginRead() {
		return Undefined, nil, ReadNot
	}
	read := false
	defer r.endRead(&read)
	if got, how = r.readPlain(v.Object(), indexAtomOf(i)); how == ReadMade && got.NeedsHostRoot() {
		root, how = r.readRoot(got, of)
	}
	read = true
	return got, root, how // gcroot: as ReadProp's
}

// readOn is readPlain's answer where it has found an accessor, whose pair is pair: its
// getter, where there is one and the entry that is to follow is an outermost one. The
// read's end then leaves the caller the runtime, for it is not the outermost use any more
// (endRead).
//
//go:noinline
func (r *Runtime) readOn(pair Value) (Value, Read) {
	if r.entryDepth != 1 || r.frameDepth != 0 || r.atCall || !r.heap.ScansStack() {
		return Undefined, ReadNot
	}
	getter, _, ok := r.accessorOf(pair)
	if !ok || getter == 0 {
		return Undefined, ReadNot
	}
	r.entryDepth++
	return Obj(getter), ReadGetter
}

// EnterFound is EnterGuard of an audited entry, by a read that has handed on a getter: it
// has the runtime already, and counts as one that is under way.
func (r *Runtime) EnterFound(g *EntryGuard, onAbnormal func()) {
	g.outermost = true
	r.EnterGuard(true, g, onAbnormal)
	r.heap.Entered()
	g.open = true
	r.entryDepth = 1
}

// LeaveFound ends a read that has handed on a getter, which nobody calls.
func (r *Runtime) LeaveFound() { r.leaveRead() }

// GetFound is GetProp of v where a read has handed on getter.
func (r *Runtime) GetFound(getter, v Value) (Value, error) { return r.getByGetter(getter, v) }

// ReadRoot makes another root for v, which the host has in a scope, as ReadProp makes one for
// what it reads, and reports whether it did: else its caller enters and makes it there.
func (r *Runtime) ReadRoot(v Value) (root *heap.RootCell, ok bool) {
	if !r.beginRead() {
		return nil, false
	}
	read := false
	defer r.endRead(&read)
	root, how := r.readRoot(v, nil)
	read = true
	return root, how == ReadMade
}

// readRoot is the root of got, which a read has found and gives to the host.
//
// A host may read and do nothing else, and the collection that its values ask for, or
// the cycle of Go's that is to tell which of them it has dropped, comes at the end of an
// entry. So none is made here while that is late (Behind), and what is asked for from now
// on has the next read enter (beginRead): it waits for one call and no more.
func (r *Runtime) readRoot(got Value, of *heap.RootCell) (*heap.RootCell, Read) {
	if of != nil && of.IsScope() {
		r.heap.KeepInScope(of, got.HeapValue())
		return of, ReadMade
	}
	if r.entryDepth == 1 && r.heap.Behind() {
		return nil, ReadNot
	}
	return r.newHostRoot(got.HeapValue()), ReadMade
}

// ReadBytes is HeldBytes, as ReadProp is GetProp, and reports in read whether it was made.
func (r *Runtime) ReadBytes(v Value, root *heap.RootCell) (b []byte, has, read bool) {
	if !v.IsObject() || !r.beginRead() {
		return nil, false, false
	}
	defer r.endRead(&read)
	b, has = r.HeldBytes(v, root)
	read = true
	return b, has, read
}

// WriteProp is SetProp where that is a store and nothing else, as ReadProp is of a read,
// and reports whether this was one: of a value that is no reference, to a property that
// an ordinary object has as its own and that may be written. If define is set it is
// DefineProp, and the property is to have the attributes that one gives.
func (r *Runtime) WriteProp(v Value, name string, val Value, define bool) bool {
	if !v.IsObject() || val.NeedsHostRoot() || !r.beginRead() {
		return false
	}
	read, wrote := false, false
	defer r.endRead(&read)
	if key, known := r.atoms.hostAtomKnown(name); known && !key.IsIndex() {
		wrote = r.writePlain(v.Object(), key, val, define)
	}
	read = true
	return wrote
}

func (r *Runtime) writePlain(o Object, key Atom, val Value, define bool) bool {
	h := r.head(o)
	n := r.refs.PropsLen(h)
	if headClass(h) != ClassObject || n == 0 {
		return false
	}
	s := r.headShape(h)
	i := s.find(int(n), key)
	if i < 0 {
		return false
	}
	flags := s.keys[i].flags
	if flags&(propPrivate|propAccessor|propUninit|propWritable) != propWritable || define && flags != propDefault {
		return false
	}
	r.objWritten(o, i, val)
	r.storeProp(o, i, val)
	return true
}

// beginRead has the runtime for a read of ReadProp's, until endRead, and reports false,
// having given it up again, where a call is to enter instead: what waits for the end of
// an entry would else wait for as long as the host only reads. It asks once it has the
// runtime, since until then a collection may be changing what it asks about
// (CollectIdle, on another goroutine). Within another call it waits for less: a look at
// the runtime at rest comes at the end of that one alone (heap.Heap.Makes), and so does
// letting go of what is held (awaitsEnd).
func (r *Runtime) beginRead() bool {
	if r.entryDepth == 0 {
		r.take()
	}
	r.entryDepth++
	if r.unwound != nil || r.atEnd != 0 || r.heap == nil || r.heapClosed || !r.heap.Quiet() {
		return r.beginWithin()
	}
	return true
}

// beginWithin is beginRead's answer where something waits: within another call it may be for
// that one's end alone.
//
//go:noinline
func (r *Runtime) beginWithin() bool {
	if r.entryDepth != 1 && r.unwound == nil && !r.awaitsEnd() && r.heap != nil && !r.heapClosed && r.heap.Makes(false) {
		return true
	}
	r.leaveRead()
	return false
}

func (r *Runtime) leaveRead() {
	if r.entryDepth--; r.entryDepth == 0 {
		r.giveUp()
	}
}

// endRead, deferred, ends what beginRead began. A read that has not come to its end has
// panicked, which none does but for a fault of the engine's: it is then an entry that
// ended abnormally, for all that follows (EntryGuard.Exit).
func (r *Runtime) endRead(read *bool) {
	if *read {
		if r.entryDepth--; r.entryDepth == 0 {
			r.giveUp()
		}
		return
	}
	r.readBroke(recover())
}

// readBroke is endRead of a read that panicked with p, which goes on.
//
//go:noinline
func (r *Runtime) readBroke(p any) {
	g := EntryGuard{r: r, active: true, audited: true, prevNoGC: r.noGC, prevFrameDepth: r.frameDepth,
		prevHeld: len(r.held), prevG: r.scanG, prevEntered: r.entered, prevBelow: r.below, onAbnormal: r.OnUnwound}
	g.prevHandleValMark, g.prevHandleAtomMark = r.heap.HandleMarks()
	g.ended(p)
	g.exitEnded()
	panic(p)
}

// readPlain is key of o, or of the first of its prototypes that has it, where that is a
// value in a table or an element; undefined where none of them has it. Where the
// answer takes more it is ReadNot, or a getter handed on (readOn).
func (r *Runtime) readPlain(o Object, key Atom) (Value, Read) {
	for o != 0 {
		h := r.head(o)
		class := headClass(h)
		switch {
		case class != ClassObject && class != ClassArray:
			if t := r.headTyped(h); t != nil && key.IsIndex() {
				if v, ok := t.read(float64(key.Index())); ok {
					return v, ReadMade
				}
			}
			return Undefined, ReadNot
		case key.IsIndex():
			f := headFlags(h)
			if f&(objElemRecord|objMappedArguments) != 0 {
				return Undefined, ReadNot
			}
			if i := key.Index(); f&objHasExt != 0 && i < r.refs.ElemsLen(h) {
				if v := Value(r.refs.Elem(h, i)); !isHole(v) {
					return v, ReadMade
				}
			}
		case class == ClassArray && key == atomLength:
			return Uint32(r.objArrayLen(o)), ReadMade
		}
		s := r.headShape(h)
		if n := r.refs.PropsLen(h); n != 0 {
			if i := s.find(int(n), key); i >= 0 {
				if f := s.keys[i].flags; f&(propAccessor|propPrivate|propUninit) != 0 {
					if f&(propPrivate|propUninit) != 0 {
						return Undefined, ReadNot
					}
					return r.readOn(r.headVal(h, i))
				}
				return r.headVal(h, i), ReadMade
			}
		}
		o = r.headProto(h, s)
	}
	return Undefined, ReadMade
}

package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// ReadProp is GetProp for a read of the host's that finds a value and does nothing
// else but to make its root, if it needs one, and reports whether this was one. Such a
// read runs no script, makes nothing in the engine's heap and brings about no collection,
// so that it needs nothing of what an entry holds off and puts back (EnterGuard): it has
// the runtime for as long as it takes, and that is all.
//
// Whatever would be more it leaves alone before any of that has begun, having changed
// nothing, and its caller enters and reads from the start: a getter, a class that
// answers for itself, a name nobody has used yet, a collection that waits for a
// safepoint, a runtime that has unwound.
func (r *Runtime) ReadProp(v Value, of *heap.RootCell, name string) (got Value, root *heap.RootCell, ok bool) {
	if !v.IsObject() || !r.beginRead() {
		return Undefined, nil, false
	}
	read := false
	defer r.endRead(&read)
	if key, known := r.atoms.hostAtomKnown(name); known {
		if got, ok = r.readPlain(v.Object(), key); ok && got.NeedsHostRoot() {
			root, ok = r.readRoot(got, of)
		}
	}
	read = true
	return got, root, ok // gcroot: root has it, and nothing collects before unless this panics, which gives nothing
}

// ReadIndex is ReadProp of an index.
func (r *Runtime) ReadIndex(v Value, of *heap.RootCell, i uint32) (got Value, root *heap.RootCell, ok bool) {
	if i >= atomIndexTag || !v.IsObject() || !r.beginRead() {
		return Undefined, nil, false
	}
	read := false
	defer r.endRead(&read)
	if got, ok = r.readPlain(v.Object(), indexAtomOf(i)); ok && got.NeedsHostRoot() {
		root, ok = r.readRoot(got, of)
	}
	read = true
	return got, root, ok // gcroot: as ReadProp's
}

// ReadRoot makes another root for v, which the host has in a scope, as ReadProp makes one for
// what it reads, and reports whether it did: else its caller enters and makes it there.
func (r *Runtime) ReadRoot(v Value) (root *heap.RootCell, ok bool) {
	if !r.beginRead() {
		return nil, false
	}
	read := false
	defer r.endRead(&read)
	root, ok = r.readRoot(v, nil)
	read = true
	return root, ok
}

// readRoot is the root of got, which a read has found and gives to the host.
//
// A host may read and do nothing else, and the collection that its values ask for, or
// the cycle of Go's that is to tell which of them it has dropped, comes at the end of an
// entry. So none is made here while that is late (Behind), and what is asked for from now
// on has the next read enter (beginRead): it waits for one call and no more.
func (r *Runtime) readRoot(got Value, of *heap.RootCell) (root *heap.RootCell, ok bool) {
	if of != nil && of.IsScope() {
		r.heap.KeepInScope(of, got.HeapValue())
		return of, true
	}
	if r.entryDepth == 1 && r.heap.Behind() {
		return nil, false
	}
	return r.newHostRoot(got.HeapValue()), true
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
// value in a table or an element; undefined where none of them has it. It reports false
// where the answer takes more.
func (r *Runtime) readPlain(o Object, key Atom) (Value, bool) {
	for o != 0 {
		h := r.head(o)
		class := headClass(h)
		switch {
		case class != ClassObject && class != ClassArray:
			if t := r.headTyped(h); t != nil && key.IsIndex() {
				return t.read(float64(key.Index()))
			}
			return Undefined, false
		case key.IsIndex():
			f := headFlags(h)
			if f&(objElemRecord|objMappedArguments) != 0 {
				return Undefined, false
			}
			if i := key.Index(); f&objHasExt != 0 && i < r.refs.ElemsLen(h) {
				if v := Value(r.refs.Elem(h, i)); !isHole(v) {
					return v, true
				}
			}
		case class == ClassArray && key == atomLength:
			return Uint32(r.objArrayLen(o)), true
		}
		s := r.headShape(h)
		if n := r.refs.PropsLen(h); n != 0 {
			if i := s.find(int(n), key); i >= 0 {
				if s.keys[i].flags&(propAccessor|propPrivate|propUninit) != 0 {
					return Undefined, false
				}
				return r.headVal(h, i), true
			}
		}
		o = r.headProto(h, s)
	}
	return Undefined, true
}

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A for...in's cursor, used again. A loop's cursor is a 160-byte object no
// script can reach, and rendering a page makes thousands of them, a loop
// over each element's props: 15% of the bytes the SSR benchmark's render
// allocates. So the runtime keeps the last cursor it made
// (Runtime.forInLast), and the next loop takes it if its loop has finished.
// It keeps the one before too (forInObject's spare), which the next loop
// takes where the last's loop is still running, as the loop around it is:
// that one is the last then, and the other its spare. A loop inside a loop
// had made a cursor at each turn of the outer one's own loop.
//
// A cursor's done is set at its last step, by iterNext or native code's
// forInStep, and, in register code, by the iter_close that a break, a
// continue or a return leaving the loop runs on its way out (rhIterClose
// and its native handler): that is the whole of its release. After its
// last step what is left of the loop is iter_close, which leaves a
// for...in's cursor alone, and a drop; after a leaving iter_close, the
// jump out. So nothing reads the cursor again, whenever the next loop
// takes it.
// Every loop's start comes through here, the interpreter's and native code's by
// jitForInPlain, or takes the last cursor as newForInObject does, native
// code's own start (mir's forInStart), so native code needs no release of
// its own.
//
// What that rests on. No script reaches a cursor, so its loop is its only
// reader, and a loop that is running is not done: a nested loop, a generator
// suspended in one, a proxy's trap in the middle of a step and a recursive
// call all find the last cursor not done, and make their own. Unwinding never
// marks a for...in's cursor done (iterClose and its kin pass it by), so
// a loop left and re-entered by a finally's continue keeps its own. Only done
// and idx change in a loop's life: iter, next and arr are a for-of's, so that
// a used cursor needs nothing but those two and what it walks made again.
//
// A cursor made done, of null or undefined, is not kept: it is done before
// its loop's first step, which a statement's debugger pause may come ahead
// of. One whose loop was left by a throw is not done, and is the collector's; the next cursor takes its place.
//
// The cursor holds the object its loop walked, so the runtime lets both go
// each time the collector has run and when its turn ends
// (clearReturnedFrames), as it does a stale slot's value. While it is the
// runtime's, a collection visits it (traceHeapRoots), and native code's start
// needs no barrier for what it writes there: the barrier is run as the
// runtime lets go of it, for a loop still under way (forInLeave).
//
// The code here is generic, instantiated with struct{}, laid out after
// every function and closure of the package, and newForInObject checks
// the last in place: 32 bytes off it for the 32 clearReturnedFrames gains,
// so that the hot paths, past both, stay where they were.

// forInCursor is newForInObject's new cursor over in, kept unless it is
// made done.
//
//go:noinline
func forInCursor[_ any](r *Runtime, in *forInState, done bool) Value {
	fo := &forInObject{iterObject: iterObject{st: iterState{forIn: true, done: done}}, in: *in}
	o := r.newStateWith(ClassCursor, 0, fo, unsafe.Sizeof(*fo))
	fo.obj = o
	if !done {
		if last := r.forInLast; last != nil {
			// Under way, as is its spare, if it has one: the runtime keeps
			// the last beside the new one, and no more.
			forInLeave[struct{}](r, last.spare)
			fo.spare, last.spare = last, fo
		}
		r.forInLast = fo
	}
	return Obj(o)
}

//go:noinline
func forInAgain[_ any](fo *forInObject, in *forInState) { fo.in = *in }

//go:noinline
func forInLetGo[_ any](r *Runtime) {
	if fo := r.forInLast; fo != nil {
		forInLeave[struct{}](r, fo.spare)
		forInLeave[struct{}](r, fo)
	}
	r.forInLast, r.ofLast, r.genLast, r.dictKeys = nil, nil, nil, dictKeys{}
}

// forInLeave has the next minor collection look at the cursor fo, if any,
// which the runtime keeps no longer, and parts it from its spare: a loop
// under way for long, a generator's, would keep every cursor made after its
// own, each the next one's spare.
//
//go:noinline
func forInLeave[_ any](r *Runtime, fo *forInObject) {
	if fo == nil {
		return
	}
	fo.spare = nil
	if !r.heapClosed {
		r.heap.ObjectBarrier(heap.Ref(fo.obj))
	}
}

// arrCursor is startForOf's cursor over o, an array iterated by the
// intrinsic iterator: the last one made (Runtime.ofLast), where its loop or
// pattern has released it (iterState.released), or a new one, kept.
//
// It is released by what is the last of its loop or pattern to read it: the
// loop's step that finds the array's end (loopEnded), and iter_close and
// iter_close_throw, by which a break and a throw leave a loop and every pattern
// ends. No script reaches a cursor, so that the register it was made in is its one
// reader, and a loop or a pattern entered again makes its own.
//
//go:noinline
func arrCursor[_ any](r *Runtime, o Object) Value {
	if io := r.ofLast; io != nil && io.st.released && (r.cursorTurn == 0 || !r.cursorGone(&r.ofLast)) {
		io.st = iterState{arr: o}
		r.heap.ObjectBarrier(heap.Ref(io.obj))
		return Obj(io.obj)
	}
	io := &iterObject{st: iterState{arr: o}}
	co := r.newStateWith(ClassCursor, 0, io, unsafe.Sizeof(*io))
	io.obj = co
	r.ofLast = io
	return Obj(co)
}

// lastGenCursor is arrCursor for a loop or a pattern over o, a generator that
// next steps, which takes the last cursor made for one (Runtime.genLast).
//
//go:noinline
func lastGenCursor[_ any](r *Runtime, o, next Object) Value {
	if io := r.genLast; io != nil && io.st.released && (r.cursorTurn == 0 || !r.cursorGone(&r.genLast)) {
		// The rest of the state is as it was made: a generator's steps leave it.
		io.st.iter, io.st.next = Obj(o), Obj(next)
		io.st.delegation, io.st.done, io.st.released = false, false, false
		if co := heap.Ref(io.obj); r.heap.Header(co).Flags&heap.FlagLogged == 0 {
			// ObjectBarrier's test, in place.
			r.heap.RememberOwner(co)
		}
		return Obj(io.obj)
	}
	v := r.newIterObject(iterState{iter: Obj(o), next: Obj(next)})
	r.genLast, _ = r.objData(v.Object()).(*iterObject)
	return v
}

// mapWalk is what the realm knows of the iteration of its Maps, or its Sets.
type mapWalk struct {
	_ [0]func() // nothing compares two
	// iterFn is the prototype's [Symbol.iterator] as the realm made it, in
	// the prototype's own slot, whose iterators yield what kind says.
	iterFn Object
	slot   int32
	kind   mapIterKind
	// next is the iterators' prototype's next as the realm made it, and
	// found where it and %IteratorPrototype%'s [Symbol.iterator] were found
	// last, kept while it holds.
	// nextSlot is where it was made on the iterators' prototype.
	next     Object
	nextSlot int32
	found    genIterationCache
}

// noteMapWalk notes the methods the realm has just made on p, the Maps' (k 0)
// or the Sets' (1) prototype, and on ip, their iterators'.
func noteMapWalk[_ any](r *Runtime, k int, p, ip Object, kind mapIterKind) {
	w := &r.mapWalks[k]
	w.slot, w.kind = r.objFindOwn(p, r.atoms.internSymbol(r.wellKnown.iterator)), kind
	w.iterFn = r.objValAt(p, int(w.slot)).Object()
	w.nextSlot = r.objFindOwn(ip, atomNext)
	w.next = r.objValAt(ip, int(w.nextSlot)).Object()
}

// mapCursorOf is startForOf's cursor over o, a Map's or a Set's iterator of
// this realm, or a Map or a Set, whose iterator it makes, where the methods
// the loop would look up are the intrinsics: nothing could see them looked
// up or called. It is Undefined of any other. A cursor a loop has released
// is taken again, as arrCursor takes it.
//
//go:noinline
func mapCursorOf[_ any](r *Runtime, o Object) Value {
	var d *mapIterData
	iter, k := o, 0
	switch class := r.objClass(o); class {
	case ClassIterator:
		var ok bool
		if d, ok = r.objData(o).(*mapIterData); !ok || r.objValn(o) != 0 {
			return Undefined
		}
		p := r.objProto(o)
		if p == r.proto.setIter {
			k = 1
		} else if p != r.proto.mapIter {
			return Undefined
		}
		if !mapNextKept[struct{}](r, &r.mapWalks[k], p) {
			return Undefined
		}
	case ClassMap, ClassSet:
		p, ip := r.proto.mapProto, r.proto.mapIter
		if class == ClassSet {
			k, p, ip = 1, r.proto.setProto, r.proto.setIter
		}
		w := &r.mapWalks[k]
		if r.objValn(o) != 0 || r.objProto(o) != p ||
			!r.intrinsicSlot(p, w.slot, r.atoms.internSymbol(r.wellKnown.iterator), w.iterFn) ||
			!mapNextKept[struct{}](r, w, ip) {
			return Undefined
		}
		m, ok := r.objData(o).(*jsMap)
		if !ok {
			return Undefined
		}
		sc := r.heap.OpenHandleScope()
		defer r.heap.CloseHandleScope(sc)
		v := r.newMapIterator(m, w.kind, ip)
		r.heap.PinValue(v.HeapValue())
		iter = v.Object()
		d = r.objData(iter).(*mapIterData)
	default:
		return Undefined
	}
	st := iterState{iter: Obj(iter), next: Obj(r.mapWalks[k].next)}
	if d.kind != mapIterEntries {
		st.mapStep = d
	}
	if io := r.ofLast; io != nil && io.st.released && (r.cursorTurn == 0 || !r.cursorGone(&r.ofLast)) {
		io.st = st
		r.heap.ObjectBarrier(heap.Ref(io.obj))
		return Obj(io.obj)
	}
	c := r.newIterObject(st)
	r.ofLast = r.objData(c.Object()).(*iterObject)
	return c
}

// mapNextKept reports whether the iterators that inherit from p, the Maps' or
// the Sets' iterators' prototype, whose walk is w, still have the intrinsic
// next and [Symbol.iterator].
func mapNextKept[_ any](r *Runtime, w *mapWalk, p Object) bool {
	if w.found.from != 0 && w.found.holds(r, w.next) {
		return true
	}
	up, key := r.objProto(p), r.atoms.internSymbol(r.wellKnown.iterator)
	if w.next == 0 || up == 0 || r.objClass(p) != ClassObject || r.objClass(up) != ClassObject || r.objGetOwn(p, key).ok() {
		return false
	}
	next, iter := r.objGetOwn(p, atomNext), r.objGetOwn(up, key)
	const other = propAccessor | propPrivate | propDeleted
	if !next.ok() || next.flags()&other != 0 || !next.value().isObjPtr(w.next) ||
		!iter.ok() || iter.flags()&other != 0 || !iter.value().isObjPtr(r.genIterFn) {
		return false
	}
	if cell := r.chainCell(p); cell != nil {
		w.found = genIterationCache{from: p, cell: cell, next: next, iter: iter}
	}
	return true
}

// mapStepOf steps st, a cursor of mapCursorOf's or one regStepNext has found
// to be the like: the value, or false at its end. Its last is false where st
// is another's, not stepped. It runs no script and throws nothing.
//
//go:noinline
func mapStepOf[_ any](r *Runtime, st *iterState) (Value, bool, bool) {
	d := st.mapStep
	if d == nil {
		if n := st.next; !n.isObjPtr(r.mapWalks[0].next) && !n.isObjPtr(r.mapWalks[1].next) || !st.iter.IsObject() || r.meter != nil {
			return Undefined, false, false
		}
		var ok bool
		if d, ok = r.objData(st.iter.Object()).(*mapIterData); !ok {
			return Undefined, false, false
		}
	}
	v, more := r.mapIterStep(d)
	return v, more, true
}

// loopEnded releases the cursor of a loop whose step has found its end: the loop
// reads it no more. iter_next is that step and no other instruction's: it lies
// outside the range of the loop's handler, which would close the cursor, and
// jumps past the loop's code, to where a break that has closed it goes on. A
// pattern's steps go on past the end (iter_step), and a yield*'s are
// iter_resume's. Which of the cursors released are taken again, iterState's
// released says.
//
//go:noinline
func (r *Runtime) loopEnded(cursor Value) {
	if st := r.cursorOf(cursor); st != nil {
		st.released = true
	}
}

// goneCursor is the place (iterState.idx) of a cursor that cursorGone has
// written over.
const goneCursor = -1

// cursorGone is for the runs that look for a cursor read after it was released,
// which finds another loop's place in it: in a heap that poisons it writes over
// *last, the last cursor of a kind (iterState's released), which is released, and
// lets it go, so that the instruction that reads it panics (cursorOf) -- a
// native handler and compiled code leave to Go one that is neither done nor over
// an array -- and reports that it did. It does so of every other cursor, so that
// those runs take
// cursors again too, and before each collection, which a stress makes at
// every safepoint (sweepWeakCollections).
//
//go:noinline
func (r *Runtime) cursorGone(last **iterObject) bool {
	if r.cursorTurn = 3 - r.cursorTurn; r.cursorTurn == 2 {
		return false
	}
	(*last).st = iterState{idx: goneCursor}
	*last = nil
	return true
}

// forInChain is a prototype chain a for...in found no enumerable key on,
// by its first object, while its validity cell is valid. above is the
// prototype above that one, 0 where there is none, or proto again where the
// chain goes on past it: it is what it was while the cell is valid, so that
// a loop's start, which looks at each prototype's elements, finds a chain of
// one or two without a layout, each by its number in the table of layouts,
// three loads each waiting for the one before.
// Native code finds it right after proto (abi.Encoding's ChainProto).
type forInChain struct {
	proto Object
	above Object
	cell  *protoCell
}

// protosNoEnum reports whether nothing on the prototype chain from p on has an
// enumerable key, as noEnumerableKeys finds of each: then a for...in over an
// object of it walks its own keys alone. The answer is kept for the chain, in the
// realm, while its validity cell (chainCell) is valid: a key added to an
// object of it, deleted or redefined, or a prototype changed, invalidates
// it. What a cell does not see, an element added to a prototype, is
// looked at each time: the objects' elements, or records of their index
// keys (ordelems.go), no more than a few words.
//
//go:noinline
func protosNoEnum[_ any](r *Runtime, p Object) bool {
	if p == 0 {
		return true
	}
	re := r.Realm
	for i := range re.forInChains {
		if e := &re.forInChains[i]; e.proto == p && e.cell.valid {
			for cur := p; cur != 0; {
				h := r.head(cur)
				if f := headFlags(h); f&objElemRecord != 0 || f&objHasExt != 0 && r.refs.ElemsLen(h) != 0 {
					return false // objHasIndexed
				}
				cur = r.headProto(h, r.headShape(h))
			}
			return true
		}
	}
	for cur := p; cur != 0; cur = r.objProto(cur) {
		if !r.noEnumerableKeys(cur) {
			return false
		}
	}
	if cell := r.chainCell(p); cell != nil {
		re.forInChains[1] = re.forInChains[0]
		above := r.objProto(p)
		if above != 0 && r.objProto(above) != 0 {
			above = p
		}
		re.forInChains[0] = forInChain{proto: p, above: above, cell: cell}
	}
	return true
}

// dictKeys is a dictionary's keys for a for...in, by the layout they are
// of (Runtime.dictKeys).
type dictKeys struct {
	// Nothing compares two: a hole past word would give the type an
	// equality function of its own among vm's code (layouteq.txt).
	_     [0]func()
	shape *shape
	keys  *forInKeys
	// rec and ver are, for an ordinary object's record's keys and its
	// names (recordForIn), the record and its version they were made of;
	// word and bits, for a record of one word, its indices.
	rec  *ordElems
	ver  uint32
	word bool
	bits uint64
	// at and n are, of a record of one word, the offset in an object's
	// table of the value the record is in, -1 where the layout's places
	// may move (a loose one's), and how many indices bits has: the JIT's
	// forInStart reads them (abi.Encoding's DictAt, DictN).
	at, n int
}

// dictForIn is the keys a for...in visits on o, a plain object with no
// elements whose layout, s, is its own (a dictionary), or
// nil where its table has an index key (tableKeys). They are made once
// for the layout and kept, the last dictionary's (Runtime.dictKeys), the
// layout remembered as a cache remembers one: a layout remembered is
// given a new identity, rather than changed, when a key is added, deleted
// or changes its attributes (layoutChanged), so that while the object
// keeps it its keys are these -- what a loop's steps then hand out
// without looking each up again, as they do a shared layout's
// (forInState.shape). A loose layout, which changes in place whatever
// remembers it, is not one.
//
//go:noinline
func dictForIn[_ any](r *Runtime, o Object, s *shape) *forInKeys {
	if s == nil || !s.unique || s.loose {
		return nil
	}
	if d := &r.dictKeys; d.shape == s && s.seen() && d.rec == nil {
		return d.keys
	}
	ks, ok := r.tableKeys(o)
	if !ok {
		return nil
	}
	r.dictKeys = dictKeys{shape: remember(s), keys: &ks}
	return &ks
}

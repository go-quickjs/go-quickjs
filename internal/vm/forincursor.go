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
// The cursor holds the object its loop walked, so the runtime lets it go
// each time the collector has run and when its turn ends
// (clearReturnedFrames), as it does a stale slot's value. While it is the
// runtime's, a collection visits it (traceHeapRoots), and native code's start
// needs no barrier for what it writes there: the barrier is run as the
// runtime lets go of it or takes another, for a loop still under way
// (forInLeave).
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
		forInLeave[struct{}](r)
		r.forInLast = fo
	}
	return Obj(o)
}

//go:noinline
func forInAgain[_ any](fo *forInObject, in *forInState) { fo.in = *in }

//go:noinline
func forInLetGo[_ any](r *Runtime) {
	forInLeave[struct{}](r)
	r.forInLast, r.ofLast, r.dictKeys = nil, nil, dictKeys{}
}

// forInLeave has the next minor collection look at the runtime's last cursor,
// which is to be its last no more.
//
//go:noinline
func forInLeave[_ any](r *Runtime) {
	if fo := r.forInLast; fo != nil && !r.heapClosed {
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
	if io := r.ofLast; io != nil && io.st.released && (r.cursorTurn == 0 || !r.cursorGone()) {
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

// loopEnded releases the cursor of a loop whose step has found its end, where
// it is over an array: the loop reads it no more. iter_next is that step and no
// other instruction's: it lies outside the range of the loop's handler, which
// would close the cursor, and jumps past the loop's code, to where a break
// that has closed it goes on. A pattern's steps go on past the end
// (iter_step), and a yield*'s are iter_resume's.
//
//go:noinline
func (r *Runtime) loopEnded(cursor Value) {
	if st := r.cursorOf(cursor); st != nil && st.arr != 0 {
		st.released = true
	}
}

// goneCursor is the place (iterState.idx) of a cursor that cursorGone has
// written over.
const goneCursor = -1

// cursorGone is for the runs that look for a cursor read after it was released,
// which finds another loop's place in it: in a heap that poisons it writes over
// the last cursor over an array, if released, and lets it go, so that the
// instruction that reads it panics (cursorOf) -- a native handler and compiled
// code leave to Go one that is neither done nor over an array -- and reports
// that it did. It does so of every other cursor, so that those runs take
// cursors again too, and before each collection, which a stress makes at
// every safepoint (sweepWeakCollections).
//
//go:noinline
func (r *Runtime) cursorGone() bool {
	if r.cursorTurn = 3 - r.cursorTurn; r.cursorTurn == 2 {
		return false
	}
	r.ofLast.st = iterState{idx: goneCursor}
	r.ofLast = nil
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

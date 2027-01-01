package vm

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// The array-like view.
//
// Nearly every Array.prototype method is generic: it works on anything with a
// length and numeric keys. That is what lets
// Array.prototype.map.call(arguments, f) work, what makes the methods usable on
// a NodeList or a jQuery object, and what most of test262 exercises.
//
// Reading the dense element slice directly skips all of it. A plain object with
// a length looks empty; a hole does not fall through to the prototype, so
// Array.prototype[1] = "x" is invisible to join; and an index redefined as an
// accessor is never called.
//
// So reads go through the property protocol, with a fast path for the case that
// dominates: a dense array whose element really is there. A dense element
// shadows anything on the prototype and cannot be an accessor -- defining one
// vacates the slot -- so taking it directly is not observable.

// maxArrayLength is the largest length an array-like may report. It is one less
// than 2**53, the point past which consecutive integers stop being
// representable, so an index beyond it could not be distinguished from its
// neighbour.
const maxArrayLength = 1<<53 - 1

// arrayLike is a receiver an Array method operates on.
type arrayLike struct {
	r *Runtime
	o Object
	// n is the length read once at the start, as the specification requires:
	// an element the callback appends is not visited, and one it removes is
	// skipped. Re-reading it each step would also let a callback that pushes
	// loop forever.
	n int64
}

// commaString is ",", the runtime's own: join uses it whenever it is given
// no separator.
func (r *Runtime) commaString() String {
	if r.comma == 0 {
		r.comma = r.newString(",")
	}
	return r.comma
}

// joinSize is about how many bytes joining a's elements with sep makes, for
// the builder to start with: the separators, the strings among a dense
// array's elements, and a few bytes for anything else. It looks only at what
// is stored, so it asks nothing a getter or a toString would be asked. A
// guess too small just means the builder grows; anything it cannot guess,
// or that could not be a string, is 0.
func joinSize(r *Runtime, a *arrayLike, sep String) int {
	o := a.o
	if r.objClass(o) != ClassArray || a.n == 0 || int64(len(r.objElems(o))) != a.n || a.n > 1<<16 {
		return 0
	}
	size := int64(r.strByteLen(sep)) * (a.n - 1)
	for _, v := range r.objElems(o) {
		if v.IsString() {
			size += int64(r.strByteLen(v.String()))
		} else {
			size += 8
		}
	}
	if size > maxStringLength {
		return 0
	}
	return int(size)
}

// viewArrayLike coerces a receiver and reads its length.
//
// It is small enough to be inlined, so that the view of a method that keeps
// it to itself is on the method's stack rather than the heap: the work is
// readArrayLike's.
func (r *Runtime) viewArrayLike(this Value) (*arrayLike, error) {
	a := new(arrayLike) // gcroot: nothing is put in it before the last call that may collect
	return a, r.readArrayLike(a, this)
}

// readArrayLike is viewArrayLike's work, into a. An object keeps itself, as
// this: what is made here of anything else is held until the caller's scope
// is closed.
func (r *Runtime) readArrayLike(a *arrayLike, this Value) error {
	o, err := r.toObject(this)
	if err != nil {
		return err
	}
	if !this.IsObject() {
		// The object made of a primitive is nobody's but the view's.
		r.heap.PinRef(heap.Ref(o))
	}
	n, err := r.lengthOf(o)
	if err != nil {
		return err
	}
	a.viewOf(r, o, n)
	return nil
}

// viewOf makes a the view of o, of n elements.
func (a *arrayLike) viewOf(r *Runtime, o Object, n int64) { a.r, a.o, a.n = r, o, n }

// errPrimitive is viewReceiver's answer for a receiver that is no object and that one can
// be made of. Nothing a script throws is this error, and nobody but onPrimitive is given it.
var errPrimitive = errors.New("vm: the receiver is a primitive, and nothing made an object of it (onPrimitive)")

// viewReceiver is viewArrayLike for a built-in's own receiver, before the built-in has done
// anything a script can see. It holds nothing: of a primitive it makes no object, and its
// error, errPrimitive there, is for onPrimitive, which has the built-in begin again with one.
func (r *Runtime) viewReceiver(this Value) (*arrayLike, error) {
	a := new(arrayLike) // gcroot: nothing is put in it before the last call that may collect
	return a, r.readReceiver(a, this)
}

// readReceiver is viewReceiver's work, into a.
func (r *Runtime) readReceiver(a *arrayLike, this Value) error {
	if !this.IsObject() {
		if this.IsNullish() {
			_, err := r.toObject(this)
			return err
		}
		return errPrimitive
	}
	o := this.Object()
	n, err := r.lengthOf(o)
	if err != nil {
		return err
	}
	a.viewOf(r, o, n)
	return nil
}

// onPrimitive is how a built-in returns where viewReceiver gave err: with the error, or, for
// a primitive, with what the built-in itself makes of an object of it. That is in no frame,
// and is pinned while the built-in runs.
//
// The built-in is the frame's, which so must be its own. A leaf that is applied without one
// (leafChecks) is never one of these on a primitive: of Array.prototype's methods indexOf,
// lastIndexOf, includes and join are leaves, whose checks take an array alone.
//
//go:noinline
func (r *Runtime) onPrimitive(this Value, args []Value, err error) (Value, error) {
	if err != errPrimitive {
		return Undefined, err
	}
	defer r.closeHeld(r.openHeld())
	o, err := r.toObject(this)
	if err != nil {
		return Undefined, err
	}
	r.heap.PinRef(heap.Ref(o))
	fd := r.objFn(r.currentCallee())
	if r.heap.Checked() {
		checkUnderWay(fd)
	}
	return r.callNative(fd, Obj(o), args)
}

// checkUnderWay panics, in a heap that checks the code round it, where the function fd,
// the frame's, is not the built-in that runs: one applied without a frame has come to what
// it may not.
func checkUnderWay(fd *funcData) {
	want, ran := "no built-in's", ""
	if fd != nil && fd.native != nil {
		want = goFuncName(unwatched(fd.native))
	}
	var pcs [32]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs[:])])
	for more := true; more; {
		var f runtime.Frame
		f, more = frames.Next()
		if f.Function == want {
			return
		}
		if strings.HasSuffix(f.Function, ".callNative") || strings.HasSuffix(f.Function, ".jitLeafGo") {
			break
		}
		if ran == "" {
			ran = f.Function
		}
	}
	panic(fmt.Sprintf("vm: %s came to a primitive receiver, and the frame is %s", ran, want))
}

// lengthOf reads an object's length as the specification's ToLength does:
// truncated towards zero and clamped to the representable range, so a negative
// or absent length is simply zero rather than an error.
func (r *Runtime) lengthOf(o Object) (int64, error) {
	if h := r.head(o); headClass(h) == ClassArray {
		if headFlags(h)&objHasSparseElements == 0 {
			return int64(r.refs.ElemsLen(h)), nil
		}
		return int64(r.objArrayLen(o)), nil
	}
	v, err := r.getProp(o, atomLength, Obj(o))
	if err != nil {
		return 0, err
	}
	f, err := r.toInteger(v)
	if err != nil {
		return 0, err
	}
	switch {
	case math.IsNaN(f) || f <= 0:
		return 0, nil
	case f > maxArrayLength:
		return maxArrayLength, nil
	}
	return int64(f), nil
}

// indexKey returns the property key for an integer index.
//
// Beyond 2**32-1 an index is no longer an array index and becomes an ordinary
// string key, which only an array-like with a length that large can reach.
func (r *Runtime) indexKey(i int64) Atom {
	if i >= 0 && i < 1<<32-1 {
		return r.atoms.indexAtom(uint32(i))
	}
	return r.atoms.intern(formatIndex(i))
}

// knownIndexKey is indexKey for reading an index or deleting it, which need
// not make a key: an index above what an atom encodes, whose name was never
// interned, is a property of no object. Walking an array-like of length
// 2^32 must not intern four billion names to learn that it holds none.
//
// That is only so of objects that hold their properties. A proxy's trap is
// asked about any key, and an exotic object answers for keys it computes, so
// a chain with anything else on it is given the key.
func (r *Runtime) knownIndexKey(o Object, i int64) (Atom, bool) {
	if i >= 0 && i < atomIndexTag {
		return Atom(atomIndexTag | uint32(i)), true
	}
	name := formatIndex(i)
	if a, ok := r.atoms.lookup(name); ok {
		return a, true
	}
	for p := o; p != 0; p = r.objProto(p) {
		if r.objClass(p) != ClassObject && r.objClass(p) != ClassArray || r.objClass(p) == ClassObject && r.objData(p) != nil {
			return r.atoms.intern(name), true
		}
	}
	return 0, false
}

func formatIndex(i int64) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	neg := i < 0
	if neg {
		i = -i
	}
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}

// has reports whether the index is present, which is what distinguishes a hole
// from an element holding undefined.
func (a *arrayLike) has(r *Runtime, i int64) (bool, error) {
	if _, fast := a.dense(i); fast {
		return true, nil
	}
	if a.holeAbsent(i) {
		return false, nil
	}
	key, ok := r.knownIndexKey(a.o, i)
	if !ok {
		return false, nil
	}
	return r.hasPropErr(a.o, key)
}

// at reads the index, reporting whether it was present at all.
func (a *arrayLike) at(r *Runtime, i int64) (Value, bool, error) {
	// An array-like may report a length of 2**53-1 while holding nothing,
	// and walking it is a loop the interpreter never sees; and a dense one,
	// walked by a script again and again -- a.slice() in a loop -- is one
	// step of the script's each time. Either way the walk counts towards
	// the next check for an interrupt, or a deadline waits on it.
	if err := r.tick(); err != nil {
		return Undefined, false, err
	}
	if v, fast := a.dense(i); fast {
		return v, true, nil
	}
	present, err := a.has(r, i)
	if err != nil || !present {
		return Undefined, false, err
	}
	v, err := r.getProp(a.o, r.indexKey(i), Obj(a.o))
	return v, true, err
}

// get reads the index, treating a missing one as undefined. Methods that do not
// distinguish holes use this and avoid the extra HasProperty call.
func (a *arrayLike) get(r *Runtime, i int64) (Value, error) {
	if err := r.tick(); err != nil {
		return Undefined, err
	}
	// dense, without its call.
	if h := r.head(a.o); headClass(h) == ClassArray && uint64(i) < uint64(r.refs.ElemsLen(h)) {
		if v := Value(r.refs.Elem(h, uint32(i))); !isHole(v) {
			return v, nil
		}
	}
	key, ok := r.knownIndexKey(a.o, i)
	if !ok {
		return Undefined, nil
	}
	return r.getProp(a.o, key, Obj(a.o))
}

// set writes the index. Writing need not run the script, and a method that
// writes every index of a length of 2^53 - 1 checks for an interrupt here.
func (a *arrayLike) set(r *Runtime, i int64, v Value) error {
	if err := r.tick(); err != nil {
		return err
	}
	_, err := r.setProp(a.o, r.indexKey(i), v, Obj(a.o), true)
	return err
}

// remove deletes the index, which is how a method leaves a hole behind.
func (a *arrayLike) remove(r *Runtime, i int64) error {
	key, ok := r.knownIndexKey(a.o, i)
	if !ok {
		// Nothing to delete; and nothing refuses deleting what is not there.
		return nil
	}
	_, err := r.deleteProp(a.o, key, true)
	return err
}

// put writes a value, or deletes the index when the source position was a hole.
func (a *arrayLike) put(r *Runtime, i int64, v Value, present bool) error {
	if !present {
		return a.remove(r, i)
	}
	return a.set(r, i, v)
}

// setLength writes the length, which a method that shortens or grows the
// receiver must do explicitly on anything that is not a real array.
func (a *arrayLike) setLength(r *Runtime, n int64) error {
	_, err := r.setProp(a.o, atomLength, Float(float64(n)), Obj(a.o), true)
	return err
}

// dense returns the element at i when it can be read without consulting the
// property protocol.
//
// The conditions are that the receiver is a real array, the index is inside its
// dense storage, and the slot is not a hole. A hole has to fall through to the
// prototype chain, and an index that was redefined with attributes or as an
// accessor has already been moved out of dense storage, so anything still here
// is a plain data property that shadows whatever the prototype holds.
//
// The array methods read each element by it, so it is written to be inlined
// (intendedInlining): the header's fields are read here, not by their
// readers, which would take it past Go's bound.
func (a *arrayLike) dense(i int64) (v Value, ok bool) {
	h := (*heap.ArrayHeader)(a.r.refs.Ptr(heap.Ref(a.o)))
	v = elemHole
	if Class(h.Kind) == ClassArray && uint64(i) < uint64(h.Length) {
		v = *(*Value)(unsafe.Add(a.r.refs.Ptr(h.Elems), uintptr(i)*heap.ValueSize))
	}
	return v, !isHole(v)
}

// holeAbsent reports whether index i of an array is a hole in its dense
// storage that nothing up its prototype chain fills in, so that HasProperty
// answers false without looking the key up anywhere: the array keeps every
// index it has in its dense storage, and each object up the chain is an
// ordinary object or array with no index of its own -- no proxy, no exotic
// object, nothing a lookup could run code for.
func (a *arrayLike) holeAbsent(i int64) bool {
	r, o := a.r, a.o
	e := r.objElems(o)
	if r.objClass(o) != ClassArray || i < 0 || i >= int64(len(e)) || !isHole(e[i]) ||
		r.objFlags(o)&(objHasSparseElements|objMappedArguments) != 0 || !r.objNoIndexKeys(o) {
		return false
	}
	for p := r.objProto(o); p != 0; p = r.objProto(p) {
		c := r.objClass(p)
		if c != ClassObject && c != ClassArray || len(r.objElems(p)) != 0 || !r.objNoIndexKeys(p) {
			return false
		}
	}
	return true
}

// newArrayOfLength builds an array to hold a method's result.
func (r *Runtime) newArrayOfLength(n int64) Object {
	if n <= 16 {
		return r.newArrRoom(r.proto.array, int(n))
	}
	o := r.newObj(r.proto.array, ClassArray)
	if n > 0 && n <= min(1<<16, int64(r.heap.MaxElems())) {
		r.objEnsureElemsCap(o, int(n))
	}
	return o
}

// relativeIndex64 resolves an index argument that may be negative, as slice and
// its relatives accept, against a length that may exceed an int.
func (r *Runtime) relativeIndex64(v Value, length, def int64) (int64, error) {
	if v.IsUndefined() {
		return def, nil
	}
	n, err := r.toInteger(v)
	if err != nil {
		return 0, err
	}
	if n < 0 {
		n += float64(length)
	}
	switch {
	case n < 0:
		return 0, nil
	case n > float64(length):
		return length, nil
	}
	return int64(n), nil
}

// clampCount64 is f, an integer or an infinity, clamped to 0 through
// size: a count of an array-like's elements, whose length may be past
// what an int holds on a 32-bit platform, where clampFloatIndex's int had
// cut 2^53 - 1 to -1.
func clampCount64(f float64, size int64) int64 {
	if !(f > 0) {
		return 0
	}
	if f > float64(size) {
		return size
	}
	return int64(f)
}

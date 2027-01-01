package vm

import (
	"encoding/binary"
	"math"
	"unsafe"
)

// ArrayBuffer, typed arrays and DataView.
//
// An ArrayBuffer is a flat byte slice. A typed array is a view over one with an
// element type, an offset and a length; every element access converts between
// the element type and a JavaScript number, which is where the wrapping and
// clamping rules live.
//
// The views share the buffer's bytes rather than copying, so writing through
// one view is visible through another over the same region. That aliasing is
// the reason typed arrays exist.

// arrayBufferData is an ArrayBuffer's storage.
type arrayBufferData struct {
	bytes []byte
	// detached marks a buffer whose storage has been transferred away. Every
	// access through a view then throws, which is what makes transfer safe.
	detached bool
	// immutable marks a buffer made by transferToImmutable or
	// sliceToImmutable, whose contents never change: every write through a
	// view is refused, and it can be neither detached nor transferred.
	immutable bool
	// external marks memory the host made the buffer over, which it keeps
	// using: the buffer is never transferred to another agent, which would
	// share the memory with another goroutine.
	external bool
	// resizable marks a buffer made with a maxByteLength, which resize may
	// grow or shrink up to that bound. Its length is len(bytes) whatever it
	// is at the moment, and a view reads it afresh each time.
	resizable     bool
	maxByteLength int64
	// shared marks a SharedArrayBuffer. It is never detached, and a
	// resizable one -- growable, in its terms -- only grows. Its bytes are
	// block's, which other runtimes may be looking at too.
	shared bool
	block  *SharedMemory
	// host is a buffer's over memory a host package owns (see
	// HostArrayBuffer), which script cannot detach, and which the host
	// resizes.
	host *hostBuffer
}

// maxBufferLength bounds how large a buffer may actually be. A resizable
// buffer may declare a larger maximum, since nothing is reserved for it, but
// is refused when it tries to grow past this -- and on a 32-bit platform
// the most bytes a slice can hold.
const maxBufferLength = min(1<<31, math.MaxInt)

// resize changes a resizable buffer's length. What it gains reads as zero,
// including bytes it had before a shrink took them away.
func (b *arrayBufferData) resize(n int) {
	old := len(b.bytes)
	if n <= cap(b.bytes) {
		b.bytes = b.bytes[:n]
		if n > old {
			clear(b.bytes[old:n])
		}
		return
	}
	grown := make([]byte, n)
	copy(grown, b.bytes)
	b.bytes = grown
}

// elemType identifies a typed array's element type.
type elemType uint8

const (
	elemInt8 elemType = iota
	elemUint8
	elemUint8Clamped
	elemInt16
	elemUint16
	elemInt32
	elemUint32
	elemFloat16
	elemFloat32
	elemFloat64
	elemBigInt64
	elemBigUint64
)

// elemShifts is each element type's size as a power of two, sixteen long
// so that indexing it with a kind masked to four bits needs no bounds check.
var elemShifts = [16]uint8{
	elemInt8: 0, elemUint8: 0, elemUint8Clamped: 0,
	elemInt16: 1, elemUint16: 1, elemFloat16: 1,
	elemInt32: 2, elemUint32: 2, elemFloat32: 2,
	elemFloat64: 3, elemBigInt64: 3, elemBigUint64: 3,
}

// elemInfo describes one element type.
type elemInfo struct {
	name string
	size int
	// big marks the two types whose elements are BigInts rather than numbers.
	big bool
}

var elemInfos = [...]elemInfo{
	elemInt8:         {"Int8Array", 1, false},
	elemUint8:        {"Uint8Array", 1, false},
	elemUint8Clamped: {"Uint8ClampedArray", 1, false},
	elemInt16:        {"Int16Array", 2, false},
	elemUint16:       {"Uint16Array", 2, false},
	elemInt32:        {"Int32Array", 4, false},
	elemUint32:       {"Uint32Array", 4, false},
	elemFloat16:      {"Float16Array", 2, false},
	elemFloat32:      {"Float32Array", 4, false},
	elemFloat64:      {"Float64Array", 8, false},
	elemBigInt64:     {"BigInt64Array", 8, true},
	elemBigUint64:    {"BigUint64Array", 8, true},
}

// typedArrayData is a view over a buffer.
//
// Its first fields are what reaches an element: the address of its first
// element and how many elements it has, copied from its buffer by cacheView.
// Native code reads them of the object, which has them too (heap.View), as
// V8's JSTypedArray has its data pointer and its length. The copy holds while
// epoch is the runtime's typedEpoch, which everything that moves a buffer's
// bytes or changes its length advances (bufferChanged): native code compares
// the two, then the index with length, and loads the element at data, with no
// load of the buffer's. A view detached or out of its buffer has length 0, so
// that every index fails its bounds check and Go decides.
type typedArrayData struct {
	_ [0]func() // no equality function: nothing compares two
	// data is the address of the first element, in the buffer's bytes, or
	// nil where length is 0. It keeps those bytes alive, which the object's
	// copy does not: a buffer may have let go of them.
	data unsafe.Pointer
	// length is how many elements there are at data: the view's count, as
	// of epoch.
	length int
	epoch  uint64
	kind   elemType
	// readonly is set, as of epoch, where the buffer is immutable.
	readonly bool
	// noLength is set, as of epoch, where length is no answer to a read of
	// the typed array's length: where gone or ownLength is, and where the
	// getter such a read runs is not a realm's own (plainLength). Native
	// code then reads elements up to length, but leaves a read of the length
	// to Go.
	noLength bool
	// gone is set, as of epoch, for a view detached or out of its buffer,
	// whose length Go gives and whose methods throw, and for one that
	// tracks the length of a shared buffer, which another agent may grow at
	// any moment, so that length is no more than its count.
	gone bool
	// tracking is set for a view made over a resizable buffer with no length of
	// its own (fixedLength).
	tracking bool
	// ownLength is set once the typed array has been given a property of
	// its own named length (ownLengthAdded), which a read of its length
	// finds before its prototype's getter. It holds whatever the epoch, and
	// stays where the property is deleted: Go answers either way.
	ownLength bool

	buffer     Object
	byteOffset int
	// fixedLength is the view's length in elements, unless tracking is set:
	// a view made over a resizable buffer with no length of its own covers
	// whatever the buffer holds past its offset, however that changes.
	fixedLength int
	// st and end are, for a view of a fixed length, its buffer's storage and
	// the byte past its last element, which typedWrite fills in the
	// first time it looks: buffer.data never changes, and neither
	// does what end is made of.
	st  *arrayBufferData
	end int
	rt  *Runtime
}

func (t *typedArrayData) info() elemInfo { return elemInfos[t.kind] }

func (t *typedArrayData) storage() *arrayBufferData {
	b := t.st
	if b == nil {
		b, _ = t.rt.objData(t.buffer).(*arrayBufferData)
	}
	if b != nil && b.block != nil {
		b.sharedMemory()
	}
	return b
}

// searchStart converts a forward search's starting point, reporting whether
// there is any element left to look at.
//
// The length is read before the conversion, which is what makes an empty array
// answer without running a valueOf at all.
func (r *Runtime) searchStart(v Value, length int) (int, bool, error) {
	if length == 0 {
		return 0, false, nil
	}
	if v.IsUndefined() {
		return 0, true, nil
	}
	n, err := r.toInteger(v)
	if err != nil {
		return 0, false, err
	}
	switch {
	case math.IsInf(n, 1):
		return 0, false, nil
	case math.IsInf(n, -1):
		return 0, true, nil
	case n < 0:
		n += float64(length)
		if n < 0 {
			return 0, true, nil
		}
	case n >= float64(length):
		return 0, false, nil
	}
	return int(n), true, nil
}

// count is how many elements are actually there.
//
// It is measured afresh each time: the buffer can go away or change length
// underneath a view at any point -- a valueOf called while a method is running
// is enough -- and every read and write has to be measured against what is
// there now rather than against what was there when the view was made.
// Answering zero is what turns a detached or shrunk buffer into an
// out-of-range access instead of a crash.
func (t *typedArrayData) count() int {
	return t.countIn(t.storage())
}

// countIn is count over the storage the caller has already looked up, which
// is outOfBounds and the length in one pass: every element access asks.
func (t *typedArrayData) countIn(b *arrayBufferData) int {
	if b == nil || b.detached {
		return 0
	}
	n := len(b.bytes) - t.byteOffset
	switch {
	case n < 0:
		return 0
	case t.tracking:
		return n / elemInfos[t.kind].size
	case t.fixedLength*elemInfos[t.kind].size > n:
		return 0
	}
	return t.fixedLength
}

// outOfBounds reports whether the view no longer fits its buffer: the buffer
// has been detached, or shrunk past the view's start -- or, for a view of a
// fixed length, past its end. A view that is out of bounds has no elements,
// and a method that needs it to have them throws, as for a detached buffer;
// growing the buffer back brings it into bounds again.
func (t *typedArrayData) outOfBounds() bool {
	b := t.storage()
	if b == nil || b.detached {
		return true
	}
	n := len(b.bytes)
	if t.byteOffset > n {
		return true
	}
	return !t.tracking && t.byteOffset+t.fixedLength*t.info().size > n
}

// typedArrayDataOf recovers a view from a receiver without insisting that its
// buffer is still there, which the size getters need: a detached view is empty
// rather than an error.
func (r *Runtime) typedArrayDataOf(this Value, name string) (*typedArrayData, error) {
	if !this.IsObject() || r.objClass(this.Object()) != ClassTypedArray {
		return nil, r.throwTypeError("%s called on an incompatible receiver", name)
	}
	t, ok := r.objData(this.Object()).(*typedArrayData)
	if !ok {
		return nil, r.throwTypeError("%s called on an uninitialized typed array", name)
	}
	return t, nil
}

// typedArrayOf recovers a view from a receiver.
func (r *Runtime) typedArrayOf(this Value, name string) (*typedArrayData, error) {
	t, err := r.typedArraySlot(this, name)
	if err != nil {
		return nil, err
	}
	if err := r.requireInBounds(t); err != nil {
		return nil, err
	}
	return t, nil
}

// requireInBounds refuses a view with no buffer left under it, which is what
// ValidateTypedArray checks once it knows it has a typed array.
func (r *Runtime) requireInBounds(t *typedArrayData) error {
	if t.storage().detached {
		return r.throwTypeError("the underlying ArrayBuffer has been detached")
	}
	if t.outOfBounds() {
		return r.throwTypeError("the typed array is out of bounds of its ArrayBuffer")
	}
	return nil
}

// typedArrayWritable recovers a view a method is about to write into, which
// its buffer has to allow: one over an immutable buffer is refused before any
// argument is converted, as ValidateTypedArray does for write access.
func (r *Runtime) typedArrayWritable(this Value, name string) (*typedArrayData, error) {
	t, err := r.typedArraySlot(this, name)
	if err != nil {
		return nil, err
	}
	if err := r.requireMutable(t); err != nil {
		return nil, err
	}
	if err := r.requireInBounds(t); err != nil {
		return nil, err
	}
	return t, nil
}

// requireMutable refuses a view whose buffer is immutable.
func (r *Runtime) requireMutable(t *typedArrayData) error {
	if t.storage().immutable {
		return r.throwTypeError("the typed array's ArrayBuffer is immutable")
	}
	return nil
}

// typedArraySlot is typedArrayOf without the detachment check, for the few
// methods that convert an argument first and only then look at the buffer.
func (r *Runtime) typedArraySlot(this Value, name string) (*typedArrayData, error) {
	if !this.IsObject() || r.objClass(this.Object()) != ClassTypedArray {
		return nil, r.throwTypeError("%s called on an incompatible receiver", name)
	}
	t, ok := r.objData(this.Object()).(*typedArrayData)
	if !ok {
		return nil, r.throwTypeError("%s called on an uninitialized typed array", name)
	}
	return t, nil
}

// getElem reads one element as a JavaScript value.
func (t *typedArrayData) getElem(i int) Value {
	// A fixed view keeps its storage and end, as for read. A
	// callback can resize or detach the buffer, so check that the
	// whole view still fits and take its bytes anew on every read.
	var b []byte
	if st := t.st; st != nil {
		if uint(i) >= uint(t.fixedLength) || t.end > len(st.bytes) {
			return Undefined
		}
		b = st.bytes[t.byteOffset:t.end]
	} else {
		// A length-tracking view, or a fixed view whose storage has
		// not been cached, as one made by the host may be.
		st := t.storageNow()
		if uint(i) >= uint(t.countIn(st)) {
			return Undefined
		}
		b = st.bytes[t.byteOffset:]
	}
	switch t.kind {
	case elemInt8:
		return Int(int(int8(b[i])))
	case elemUint8, elemUint8Clamped:
		return Int(int(b[i]))
	case elemInt16:
		return Int(int(int16(binary.LittleEndian.Uint16(b[i<<1:]))))
	case elemUint16:
		return Int(int(binary.LittleEndian.Uint16(b[i<<1:])))
	case elemInt32:
		return Int32(int32(binary.LittleEndian.Uint32(b[i<<2:])))
	case elemUint32:
		return Uint32(binary.LittleEndian.Uint32(b[i<<2:]))
	case elemFloat16:
		return Float(float16frombits(binary.LittleEndian.Uint16(b[i<<1:])))
	case elemFloat32:
		return Float(float64(math.Float32frombits(binary.LittleEndian.Uint32(b[i<<2:]))))
	case elemFloat64:
		return Float(math.Float64frombits(binary.LittleEndian.Uint64(b[i<<3:])))
	case elemBigInt64:
		return t.rt.shortBig(int64(binary.LittleEndian.Uint64(b[i<<3:])))
	case elemBigUint64:
		return t.rt.bigFromUint64(binary.LittleEndian.Uint64(b[i<<3:]))
	}
	return Undefined
}

// setElem writes one element, applying the conversion its type requires.
func (r *Runtime) setElem(t *typedArrayData, i int, v Value) error {
	// The conversion comes first and happens whether or not the write lands:
	// a valueOf can detach the buffer, and the specification orders the
	// coercion before the bounds check precisely so that it still runs.
	var (
		n  float64
		bv Value
	)
	big := t.kind >= elemBigInt64
	if big {
		// ToBigInt, not a type check: a string or a boolean converts, and only
		// a Number is refused -- mixing the two kinds is almost always a
		// mistake rather than a request to convert.
		var err error
		if bv, err = toBigIntOperandValue[struct{}](r, v); err != nil {
			return err
		}
	} else if v.IsNumber() {
		n = v.Number()
	} else {
		var err error
		if n, err = r.toNumber(v); err != nil {
			return err
		}
	}

	// Re-measured after the conversion, because the conversion may have taken
	// the buffer away.
	st, _ := r.objData(t.buffer).(*arrayBufferData)
	shift := elemShifts[t.kind&15] & 7
	var off int
	if st != nil && !t.tracking && uint(i) < uint(t.fixedLength) && t.byteOffset+t.fixedLength<<shift <= len(st.bytes) {
		// countIn's answer for a view of a fixed length, as in getElem.
		off = t.byteOffset + i<<shift
	} else if st = t.storageNow(); i < 0 || i >= t.countIn(st) {
		// Writing out of range is silently ignored, which is what makes a
		// typed array not grow.
		return nil
	} else {
		off = t.byteOffset + i*elemInfos[t.kind].size
	}
	b := st.bytes

	if big {
		binary.LittleEndian.PutUint64(b[off:], r.bigLow64(bv))
		return nil
	}

	switch t.kind {
	case elemInt8:
		b[off] = byte(int8(toInt32Wrap(n)))
	case elemUint8:
		b[off] = byte(toInt32Wrap(n))
	case elemUint8Clamped:
		// The clamped type saturates and rounds half to even, unlike every
		// other type, which wraps.
		b[off] = clampUint8(n)
	case elemInt16:
		binary.LittleEndian.PutUint16(b[off:], uint16(toInt32Wrap(n)))
	case elemUint16:
		binary.LittleEndian.PutUint16(b[off:], uint16(toInt32Wrap(n)))
	case elemInt32, elemUint32:
		binary.LittleEndian.PutUint32(b[off:], uint32(toInt32Wrap(n)))
	case elemFloat16:
		binary.LittleEndian.PutUint16(b[off:], float16bits(n))
	case elemFloat32:
		binary.LittleEndian.PutUint32(b[off:], math.Float32bits(float32(n)))
	case elemFloat64:
		binary.LittleEndian.PutUint64(b[off:], math.Float64bits(n))
	}
	return nil
}

// The kinds of typedArrayCallback's methods.
const (
	tcForEach = iota
	tcMap
	tcFilter
	tcFind
	tcFindIndex
	tcFindLast
	tcFindLastIndex
	tcSome
	tcEvery
)

// typedArrayCallback runs the typed arrays' methods that take a callback but
// reduce: forEach, map, filter, find, findIndex, findLast, findLastIndex,
// some and every, by kind, method being its name and full its name on the
// prototype. They are named functions rather than the closures that call
// them so that the layout lock holds their loops with the element reads
// (TA's range, docs/optimizing.md): the closures are laid out after every
// function, and any closure added before them had moved them.
//
// The methods that take a callback are written against the view directly
// rather than delegated to the Array versions. The callback receives the
// view as its third argument and, with no thisArg, as nothing else -- a
// temporary array standing in for it would be observable, and is what
// several hundred tests check.
//
// The length is read once, as everywhere else: an element the callback
// writes is seen, but the view cannot grow underneath the loop.
//
// The callback is called as Array.prototype's forEach and the others call
// theirs, by callDirect, its arguments in one list made once rather than
// per element: a callee may not keep it, any more than it may keep the
// interpreter's own stack. Each element had been called through call,
// with a list of its own. The setup is here, once; the loops are two, as
// each method's own would be: forEach's and map's, whose turn is the call
// and map's store (typedArrayEach), and the predicates', whose turn tests
// the answer (typedArrayTest). Neither lays a path its turns rarely take
// among the ones they take: a callback that is not kept ready is called
// out of their line (typedArrayCallDirect).
func (rt *Runtime) typedArrayCallback(this Value, args []Value, kind int, method, full string) (Value, error) {
	t, err := rt.typedArrayOf(this, full)
	if err != nil {
		return Undefined, err
	}
	cb := arg(args, 0)
	if !rt.isCallable(cb) {
		return Undefined, rt.throwTypeError("%s requires a function", method)
	}
	thisArg := arg(args, 1)
	n := t.count()

	// map builds its result before it runs anything: the species is
	// consulted first, so a constructor that refuses stops the mapping
	// before the callback is called even once. filter is the other way
	// round -- it cannot know how long its result is until it has run.
	var mapped Value
	var mappedArr *typedArrayData
	if kind == tcMap {
		var err error
		mapped, mappedArr, err = rt.newTypedArrayLike(this, t, n)
		if err != nil {
			return Undefined, err
		}
	}
	ready := rt.regCallbackOf(cb, thisArg)
	if ready != nil {
		defer ready.end()
	}
	switch kind {
	case tcForEach:
		return Undefined, rt.typedArrayEach(t, ready, cb, thisArg, this, n, nil)
	case tcMap:
		if err := rt.typedArrayEach(t, ready, cb, thisArg, this, n, mappedArr); err != nil {
			return Undefined, err
		}
		return mapped, nil
	}
	if kind != tcFilter {
		return rt.typedArrayTest(t, ready, cb, thisArg, this, n, kind, nil)
	}
	sc := rt.openHeld()
	kept := rt.newHeldList()
	v, err := rt.typedArrayTest(t, ready, cb, thisArg, this, n, kind, &kept)
	rt.closeHeld(sc)
	return v, err
}

// typedArrayEach is forEach's and map's loop over the n elements of t, each
// passed to the callback cb (ready, where it is kept ready) with its index
// and the view this; map's answers stored in mappedArr, nil for forEach. A
// write past the end of a result that has since shrunk is dropped, as any
// such write is.
func (rt *Runtime) typedArrayEach(t *typedArrayData, ready *regCallback, cb, thisArg, this Value, n int, mappedArr *typedArrayData) error {
	argv, direct := elementArgs(ready, this)
	for i := 0; i < n; i++ {
		el := t.getElem(i)
		var res Value
		var err error
		if ready != nil {
			argv[0] = el
			if ready.reads > 1 {
				argv[1] = Int(i)
			}
			res, err = ready.call(argv[:])
		} else {
			res, err = typedArrayCallDirect(rt, cb, thisArg, direct, el, i, this)
		}
		if err != nil {
			return err
		}
		if mappedArr != nil {
			if err := rt.setElem(mappedArr, i, res); err != nil {
				return err
			}
		}
	}
	return nil
}

// typedArrayTest is the predicates' loop -- filter, find, findIndex,
// findLast, findLastIndex, some and every, by kind -- over the n elements
// of t, as typedArrayEach calls the callback, and its answer. Only every
// stops at a false result; the other predicates have nothing to do for
// that element.
func (rt *Runtime) typedArrayTest(t *typedArrayData, ready *regCallback, cb, thisArg, this Value, n, kind int, kept *heldList) (Value, error) {
	backwards := kind == tcFindLast || kind == tcFindLastIndex
	argv, direct := elementArgs(ready, this)
	for k := 0; k < n; k++ {
		i := k
		if backwards {
			i = n - 1 - k
		}
		el := t.getElem(i)
		var res Value
		var err error
		if ready != nil {
			argv[0] = el
			if ready.reads > 1 {
				argv[1] = Int(i)
			}
			res, err = ready.call(argv[:])
		} else {
			res, err = typedArrayCallDirect(rt, cb, thisArg, direct, el, i, this)
		}
		if err != nil {
			return Undefined, err
		}
		if !rt.Truthy(res) {
			if kind == tcEvery {
				return False, nil
			}
			continue
		}
		switch kind {
		case tcFilter:
			kept.add(el)
		case tcFind, tcFindLast:
			return el, nil
		case tcFindIndex, tcFindLastIndex:
			return Int(i), nil
		case tcSome:
			return True, nil
		}
	}
	switch kind {
	case tcFilter:
		return rt.fillTypedArrayLike(this, t, kept.values())
	case tcSome:
		return False, nil
	case tcEvery:
		return True, nil
	case tcFindIndex, tcFindLastIndex:
		return Int(-1), nil
	}
	return Undefined, nil
}

// typedArrayCallDirect calls cb, a callback that is not kept ready, for the
// element el at i of the view this, out of the loops' line.
//
//go:noinline
func typedArrayCallDirect(rt *Runtime, cb, thisArg Value, argv *[3]Value, el Value, i int, this Value) (Value, error) {
	argv[0], argv[1], argv[2] = el, Int(i), this
	return rt.callDirect(cb, thisArg, argv[:])
}

package vm

import (
	"cmp"
	"context"
	"encoding/binary"
	"math"
	"slices"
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
// Its first fields are what native code reads of it to reach an element,
// as V8's JSTypedArray keeps its data pointer and its length in the object:
// the address of its first element and how many elements it has, copied
// from its buffer by cacheView. The copy holds while epoch is the
// runtime's typedEpoch, which everything that moves a buffer's bytes or
// changes its length advances (bufferChanged): native code compares the
// two, then the index with length, and loads the element at data, with no
// load of the buffer's. A view detached or out of its buffer has length 0,
// so that every index fails its bounds check and Go decides.
type typedArrayData struct {
	// data is the address of the first element, in the buffer's bytes, or
	// nil where length is 0. It keeps those bytes alive: native code reads
	// through it, and a buffer may have let go of them.
	data unsafe.Pointer
	// length is how many elements there are at data: the view's count, as
	// of epoch.
	length int
	epoch  uint64
	kind   elemType
	// readonly is set, as of epoch, where the buffer is immutable: native
	// code reads kind and readonly as one 16-bit word, the kind's alone
	// where it may store.
	readonly bool
	// noLength is set, as of epoch, where length is no length to give:
	// for a view detached or out of its buffer, whose length Go gives and
	// whose methods throw, and for one that tracks the length of a shared
	// buffer, which another agent may grow at any moment, so that length
	// is no more than its count. Native code then reads elements up to
	// length, but leaves the view's length to Go.
	noLength bool

	buffer     *Object
	byteOffset int
	// fixedLength is the view's length in elements, unless tracking is set:
	// a view made over a resizable buffer with no length of its own covers
	// whatever the buffer holds past its offset, however that changes.
	fixedLength int
	tracking    bool
	// st and end are, for a view of a fixed length, its buffer's storage and
	// the byte past its last element, which typedWrite fills in the
	// first time it looks: buffer.data never changes, and neither
	// does what end is made of.
	st  *arrayBufferData
	end int
}

func (t *typedArrayData) info() elemInfo { return elemInfos[t.kind] }

func (t *typedArrayData) storage() *arrayBufferData {
	b, _ := t.buffer.dataOf().(*arrayBufferData)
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
	if !this.IsObject() || this.Object().class != ClassTypedArray {
		return nil, r.throwTypeError("%s called on an incompatible receiver", name)
	}
	t, ok := this.Object().dataOf().(*typedArrayData)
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
	if !this.IsObject() || this.Object().class != ClassTypedArray {
		return nil, r.throwTypeError("%s called on an incompatible receiver", name)
	}
	t, ok := this.Object().dataOf().(*typedArrayData)
	if !ok {
		return nil, r.throwTypeError("%s called on an uninitialized typed array", name)
	}
	return t, nil
}

// getElem reads one element as a JavaScript value.
func (t *typedArrayData) getElem(i int) Value {
	// A fixed view keeps its storage and end, as for typedRead. A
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
		st, _ := t.buffer.dataOf().(*arrayBufferData)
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
		return shortBig(int64(binary.LittleEndian.Uint64(b[i<<3:])))
	case elemBigUint64:
		return bigFromUint64(binary.LittleEndian.Uint64(b[i<<3:]))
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
		n = v.num
	} else {
		var err error
		if n, err = r.toNumber(v); err != nil {
			return err
		}
	}

	// Re-measured after the conversion, because the conversion may have taken
	// the buffer away.
	st, _ := t.buffer.dataOf().(*arrayBufferData)
	shift := elemShifts[t.kind&15] & 7
	var off int
	if st != nil && !t.tracking && uint(i) < uint(t.fixedLength) && t.byteOffset+t.fixedLength<<shift <= len(st.bytes) {
		// countIn's answer for a view of a fixed length, as in getElem.
		off = t.byteOffset + i<<shift
	} else if i < 0 || i >= t.countIn(st) {
		// Writing out of range is silently ignored, which is what makes a
		// typed array not grow.
		return nil
	} else {
		off = t.byteOffset + i*elemInfos[t.kind].size
	}
	b := st.bytes

	if big {
		binary.LittleEndian.PutUint64(b[off:], bigLow64(bv))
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
// with a list of its own.
func (rt *Runtime) typedArrayCallback(this Value, args []Value, kind int, method, full string) (Value, error) {
	t, err := rt.typedArrayOf(this, full)
	if err != nil {
		return Undefined, err
	}
	cb := arg(args, 0)
	if !isCallable(cb) {
		return Undefined, rt.throwTypeError("%s requires a function", method)
	}
	thisArg := arg(args, 1)
	n := t.count()

	var kept []Value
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
	backwards := kind == tcFindLast || kind == tcFindLastIndex
	var argv [3]Value
	ready := rt.regCallbackOf(cb, thisArg)
	if ready != nil {
		// A kept callback copies its arguments to its own window.
		// The view is the same on every call.
		argv[2] = this
		defer ready.end()
	}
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
			if ready.c.params > 1 {
				argv[1] = Int(i)
			}
			res, err = ready.call(argv[:])
		} else {
			argv[0], argv[1], argv[2] = el, Int(i), this
			res, err = rt.callDirect(cb, thisArg, argv[:])
		}
		if err != nil {
			return Undefined, err
		}
		switch kind {
		case tcForEach:
			continue
		case tcMap:
			// A write past the end of a result that has since shrunk
			// is dropped, as any such write is.
			if err := rt.setElem(mappedArr, i, res); err != nil {
				return Undefined, err
			}
			continue
		}
		// Only every stops at a false result. The other predicates
		// have nothing to do for this element.
		if !truthy(res) {
			if kind == tcEvery {
				return False, nil
			}
			continue
		}
		switch kind {
		case tcFilter:
			kept = append(kept, el)
		case tcFind, tcFindLast:
			return el, nil
		case tcFindIndex, tcFindLastIndex:
			return Int(i), nil
		case tcSome:
			return True, nil
		}
	}
	switch kind {
	case tcMap:
		return mapped, nil
	case tcFilter:
		return rt.fillTypedArrayLike(this, t, kept)
	case tcSome:
		return False, nil
	case tcEvery:
		return True, nil
	case tcFindIndex, tcFindLastIndex:
		return Int(-1), nil
	}
	return Undefined, nil
}

// typedArrayReduce runs reduce and, reversed, reduceRight, name being the
// method's name and full its name on the prototype; a named function for
// the reason typedArrayCallback is.
func (rt *Runtime) typedArrayReduce(this Value, args []Value, reversed bool, name, full string) (Value, error) {
	t, err := rt.typedArrayOf(this, full)
	if err != nil {
		return Undefined, err
	}
	cb := arg(args, 0)
	if !isCallable(cb) {
		return Undefined, rt.throwTypeError("%s requires a function", name)
	}
	n := t.count()
	k := 0
	var acc Value
	seeded := len(args) > 1
	if seeded {
		acc = args[1]
	} else {
		if n == 0 {
			return Undefined, rt.throwTypeError(
				"%s of an empty typed array with no initial value", name)
		}
		i := 0
		if reversed {
			i = n - 1
		}
		acc, k = t.getElem(i), 1
	}
	var argv [4]Value
	ready := rt.regCallbackOf(cb, Undefined)
	if ready != nil {
		defer ready.end()
	}
	for ; k < n; k++ {
		i := k
		if reversed {
			i = n - 1 - k
		}
		argv[0], argv[1], argv[2], argv[3] = acc, t.getElem(i), Int(i), this
		if ready != nil {
			acc, err = ready.call(argv[:])
		} else {
			acc, err = rt.callDirect(cb, Undefined, argv[:])
		}
		if err != nil {
			return Undefined, err
		}
	}
	return acc, nil
}

// toInt32Wrap converts a number to a 32-bit value with the wrapping the
// integer element types use.
// It is ToInt32, whose low bits are what every narrower type keeps.
func toInt32Wrap(n float64) int32 {
	return toInt32(n)
}

// clampUint8 implements the Uint8ClampedArray conversion: saturate to the
// range and round half to even.
func clampUint8(n float64) byte {
	switch {
	case math.IsNaN(n) || n <= 0:
		return 0
	case n >= 255:
		return 255
	}
	f := math.Floor(n)
	if n-f > 0.5 {
		return byte(f + 1)
	}
	if n-f < 0.5 {
		return byte(f)
	}
	// Exactly half rounds to the even neighbour.
	if int64(f)%2 == 0 {
		return byte(f)
	}
	return byte(f + 1)
}

func (r *Runtime) initArrayBufferBuiltins() {
	abProto := newObject(r.proto.object, ClassObject)
	r.arrayBufferProto = abProto

	ctor := r.newCtor("ArrayBuffer", 1, abProto, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if err := rt.requireNew("ArrayBuffer"); err != nil {
			return Undefined, err
		}
		n, err := rt.toIndex(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		// A maxByteLength in the options makes the buffer resizable up to
		// it; an options argument that is not an object, or has none, is
		// no options at all.
		max := int64(-1)
		if opts := arg(args, 1); opts.IsObject() {
			mv, err := rt.getProp(opts.Object(), rt.atoms.intern("maxByteLength"), opts)
			if err != nil {
				return Undefined, err
			}
			if !mv.IsUndefined() {
				if max, err = rt.toIndex(mv); err != nil {
					return Undefined, err
				}
				if n > max {
					return Undefined, rt.throwRangeError("the ArrayBuffer length exceeds its maxByteLength")
				}
			}
		}
		// The object exists before its storage does, so a prototype getter
		// that throws is reported rather than an allocation failure.
		proto, err := rt.protoFromNewTargetErr(abProto)
		if err != nil {
			return Undefined, err
		}
		if n > maxBufferLength {
			return Undefined, rt.throwRangeError("the ArrayBuffer length is too large")
		}
		if max > maxBufferLength {
			return Undefined, rt.throwRangeError("the ArrayBuffer maxByteLength is too large")
		}
		if err := rt.reserveMemory(int(n)); err != nil {
			return Undefined, err
		}
		o := newObject(proto, ClassArrayBuffer)
		b := &arrayBufferData{bytes: make([]byte, n)}
		if max >= 0 {
			b.resizable, b.maxByteLength = true, max
		}
		o.setData(b)
		return Obj(o), nil
	})
	r.defSpecies(ctor)

	r.defMethod(ctor, "isView", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v := arg(args, 0)
		if !v.IsObject() {
			return False, nil
		}
		c := v.Object().class
		return Bool(c == ClassTypedArray || c == ClassDataView), nil
	})

	r.defGetter(abProto, "byteLength", func(rt *Runtime, this Value, args []Value) (Value, error) {
		b, err := rt.bufferOf(this, "ArrayBuffer.prototype.byteLength")
		if err != nil {
			return Undefined, err
		}
		if b.detached {
			return Int(0), nil
		}
		return Int(len(b.bytes)), nil
	})

	// detached is how a script tells a transferred buffer from a live one
	// without provoking a TypeError by touching it.
	r.defGetter(abProto, "detached", func(rt *Runtime, this Value, args []Value) (Value, error) {
		b, err := rt.bufferOf(this, "ArrayBuffer.prototype.detached")
		if err != nil {
			return Undefined, err
		}
		return Bool(b.detached), nil
	})

	// resizable and maxByteLength describe how far a buffer may grow. A
	// buffer made without a maxByteLength is fixed at its length, which is
	// then its maximum too.
	r.defGetter(abProto, "resizable", func(rt *Runtime, this Value, args []Value) (Value, error) {
		b, err := rt.bufferOf(this, "ArrayBuffer.prototype.resizable")
		if err != nil {
			return Undefined, err
		}
		return Bool(b.resizable), nil
	})
	r.defGetter(abProto, "maxByteLength", func(rt *Runtime, this Value, args []Value) (Value, error) {
		b, err := rt.bufferOf(this, "ArrayBuffer.prototype.maxByteLength")
		if err != nil {
			return Undefined, err
		}
		switch {
		case b.detached:
			return Int(0), nil
		case b.resizable:
			return Float(float64(b.maxByteLength)), nil
		}
		return Int(len(b.bytes)), nil
	})

	// resize grows or shrinks a resizable buffer in place. Every view over it
	// sees the new length at once: one that tracks the buffer's length grows
	// and shrinks with it, and one of a fixed length that no longer fits is
	// out of bounds until it fits again.
	r.defMethod(abProto, "resize", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		const name = "ArrayBuffer.prototype.resize"
		b, err := rt.bufferOf(this, name)
		if err != nil {
			return Undefined, err
		}
		if !b.resizable {
			return Undefined, rt.throwTypeError("%s requires a resizable ArrayBuffer", name)
		}
		n, err := rt.toIndex(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		if b.detached {
			return Undefined, rt.throwTypeError("the ArrayBuffer has been detached")
		}
		if b.host != nil && b.host.resize != nil {
			return Undefined, b.host.resize(int(min(n, maxBufferLength+1)))
		}
		if n > b.maxByteLength {
			return Undefined, rt.throwRangeError("the new length exceeds the ArrayBuffer's maxByteLength")
		}
		if n > maxBufferLength {
			return Undefined, rt.throwRangeError("the ArrayBuffer length is too large")
		}
		if err := rt.reserveMemory(int(n) - len(b.bytes)); err != nil {
			return Undefined, err
		}
		b.resize(int(n))
		rt.bufferChanged()
		return Undefined, nil
	})

	// immutable is how a script tells a buffer whose contents can never
	// change from one it may write to.
	r.defGetter(abProto, "immutable", func(rt *Runtime, this Value, args []Value) (Value, error) {
		b, err := rt.bufferOf(this, "ArrayBuffer.prototype.immutable")
		if err != nil {
			return Undefined, err
		}
		return Bool(b.immutable), nil
	})

	// transfer hands the storage to a new buffer and detaches this one, which
	// is what makes passing a large buffer around cost nothing: there is only
	// ever one owner, so nothing has to be copied and nothing can be read
	// through a stale view.
	//
	// The new length is converted before anything about the buffer is
	// checked, as ArrayBufferCopyAndDetach orders it. An immutable buffer
	// cannot be detached, so it cannot be transferred either.
	transfer := func(rt *Runtime, this Value, args []Value, name string, keepResizable, immutable bool) (Value, error) {
		b, err := rt.bufferOf(this, name)
		if err != nil {
			return Undefined, err
		}
		n := int64(-1)
		if lv := arg(args, 0); !lv.IsUndefined() {
			if n, err = rt.toIndex(lv); err != nil {
				return Undefined, err
			}
		}
		if b.detached {
			return Undefined, rt.throwTypeError("the ArrayBuffer has already been detached")
		}
		if b.immutable {
			return Undefined, rt.throwTypeError("an immutable ArrayBuffer cannot be transferred")
		}
		if b.host != nil {
			return Undefined, rt.throwTypeError("ArrayBuffer is not detachable and could not be cloned.")
		}
		if n < 0 {
			n = int64(len(b.bytes))
		}
		resizable := keepResizable && b.resizable
		if resizable && n > b.maxByteLength {
			return Undefined, rt.throwRangeError("the new length exceeds the ArrayBuffer's maxByteLength")
		}
		if n > maxBufferLength {
			return Undefined, rt.throwRangeError("the ArrayBuffer length is too large")
		}
		// A longer target is zero-filled; a shorter one drops the tail.
		if err := rt.reserveMemory(int(n)); err != nil {
			return Undefined, err
		}
		out := make([]byte, n)
		copy(out, b.bytes)
		max := b.maxByteLength
		b.detached, b.bytes = true, nil
		rt.bufferChanged()

		o := newObject(abProto, ClassArrayBuffer)
		nb := &arrayBufferData{bytes: out, immutable: immutable}
		if resizable {
			nb.resizable, nb.maxByteLength = true, max
		}
		o.setData(nb)
		return Obj(o), nil
	}
	r.defMethod(abProto, "transfer", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return transfer(rt, this, args, "ArrayBuffer.prototype.transfer", true, false)
	})
	r.defMethod(abProto, "transferToFixedLength", 0,
		func(rt *Runtime, this Value, args []Value) (Value, error) {
			// Unlike transfer, the result is of fixed length even when the
			// buffer was resizable.
			return transfer(rt, this, args, "ArrayBuffer.prototype.transferToFixedLength", false, false)
		})
	r.defMethod(abProto, "transferToImmutable", 0,
		func(rt *Runtime, this Value, args []Value) (Value, error) {
			return transfer(rt, this, args, "ArrayBuffer.prototype.transferToImmutable", false, true)
		})

	// sliceToImmutable copies part of a buffer into a new immutable one,
	// leaving the source as it was. It is always a plain ArrayBuffer: there
	// is no species to consult, since nothing could be written into what one
	// returned.
	r.defMethod(abProto, "sliceToImmutable", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		const name = "ArrayBuffer.prototype.sliceToImmutable"
		b, err := rt.bufferOf(this, name)
		if err != nil {
			return Undefined, err
		}
		if b.detached {
			return Undefined, rt.throwTypeError("the ArrayBuffer has been detached")
		}
		n := len(b.bytes)
		start, err := rt.relativeIndex(arg(args, 0), n, 0)
		if err != nil {
			return Undefined, err
		}
		end, err := rt.relativeIndex(arg(args, 1), n, n)
		if err != nil {
			return Undefined, err
		}
		// The conversions may have detached the buffer; the bounds were worked
		// out against the length it had before them.
		if b.detached {
			return Undefined, rt.throwTypeError("the ArrayBuffer has been detached")
		}
		if len(b.bytes) < end {
			return Undefined, rt.throwRangeError("the ArrayBuffer is shorter than the slice")
		}
		if err := rt.reserveMemory(end - start); err != nil {
			return Undefined, err
		}
		out := make([]byte, max(end-start, 0))
		copy(out, b.bytes[start:max(start, end)])
		o := newObject(abProto, ClassArrayBuffer)
		o.setData(&arrayBufferData{bytes: out, immutable: true})
		return Obj(o), nil
	})

	r.arrayBufferCtor = ctor

	r.defMethod(abProto, "slice", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		b, err := rt.bufferOf(this, "ArrayBuffer.prototype.slice")
		if err != nil {
			return Undefined, err
		}
		if b.detached {
			return Undefined, rt.throwTypeError("the ArrayBuffer has been detached")
		}
		start, err := rt.relativeIndex(arg(args, 0), len(b.bytes), 0)
		if err != nil {
			return Undefined, err
		}
		end, err := rt.relativeIndex(arg(args, 1), len(b.bytes), len(b.bytes))
		if err != nil {
			return Undefined, err
		}
		if start > end {
			start = end
		}
		// A subclass decides what its slice returns, which is what the species
		// protocol is for. Everything it hands back is checked, because the
		// copy is written into it.
		ctor, err := rt.speciesConstructor(this.Object(), rt.arrayBufferCtor)
		if err != nil {
			return Undefined, err
		}
		res, err := rt.construct(ctor, []Value{Int(end - start)})
		if err != nil {
			return Undefined, err
		}
		if !res.IsObject() || res.Object().class != ClassArrayBuffer {
			return Undefined, rt.throwTypeError("the species did not return an ArrayBuffer")
		}
		out, ok := res.Object().dataOf().(*arrayBufferData)
		if !ok || out.detached {
			return Undefined, rt.throwTypeError("the species returned a detached ArrayBuffer")
		}
		if out.immutable {
			return Undefined, rt.throwTypeError("the species returned an immutable ArrayBuffer")
		}
		if out.shared {
			return Undefined, rt.throwTypeError("the species returned a SharedArrayBuffer")
		}
		if res.Object() == this.Object() {
			return Undefined, rt.throwTypeError("the species returned the buffer being sliced")
		}
		if len(out.bytes) < end-start {
			return Undefined, rt.throwTypeError("the species returned too small a buffer")
		}
		// Running the constructor may have detached the source, or shrunk
		// it, in which case what is copied is what is left.
		if b.detached {
			return Undefined, rt.throwTypeError("the ArrayBuffer has been detached")
		}
		if start < len(b.bytes) {
			copy(out.bytes, b.bytes[start:min(end, len(b.bytes))])
		}
		return res, nil
	})

	r.defToStringTag(abProto, "ArrayBuffer")
}

// DetachArrayBuffer releases a buffer's storage, as a transfer does.
//
// Every view over it then throws, which is what makes handing a buffer to
// another owner safe: the original holder cannot keep reading through a view it
// made earlier.
func (r *Runtime) DetachArrayBuffer(v Value) error {
	if !v.IsObject() || v.Object().class != ClassArrayBuffer {
		return r.throwTypeError("an ArrayBuffer is required")
	}
	b, ok := v.Object().dataOf().(*arrayBufferData)
	if !ok {
		return r.throwTypeError("the ArrayBuffer is uninitialized")
	}
	// What an immutable buffer holds is promised never to change, and
	// taking it away would be a change; and another agent may still be using
	// a shared one.
	if b.shared {
		return r.throwTypeError("a SharedArrayBuffer cannot be detached")
	}
	if b.immutable {
		return r.throwTypeError("an immutable ArrayBuffer cannot be detached")
	}
	if b.host != nil {
		return r.throwTypeError("ArrayBuffer is not detachable and could not be cloned.")
	}
	b.detached = true
	b.bytes = nil
	r.bufferChanged()
	return nil
}

func (r *Runtime) bufferOf(this Value, name string) (*arrayBufferData, error) {
	if !this.IsObject() || this.Object().class != ClassArrayBuffer {
		return nil, r.throwTypeError("%s called on an incompatible receiver", name)
	}
	b, ok := this.Object().dataOf().(*arrayBufferData)
	if !ok {
		return nil, r.throwTypeError("%s called on an uninitialized ArrayBuffer", name)
	}
	// A SharedArrayBuffer has methods of its own, and these are not them.
	if b.shared {
		return nil, r.throwTypeError("%s called on a SharedArrayBuffer", name)
	}
	return b, nil
}

func (r *Runtime) initTypedArrayBuiltins() {
	// The shared prototype holds every method; each concrete constructor's
	// prototype inherits from it, which is how %TypedArray% works.
	base := newObject(r.proto.object, ClassObject)
	r.typedArrayProto = base
	keyOrder[struct{}](r, nil, base, "%TypedArray%")
	r.defineTypedArrayMethods(base)

	// %TypedArray% itself is abstract: it exists to hold the shared methods and
	// to be the prototype of the nine concrete constructors, never to be
	// called.
	abstract := newObject(r.proto.function, ClassFunction)
	*abstract.dataSlot() = &funcData{
		name: "TypedArray", length: 0, ctorKind: ctorBase, realm: r.Realm,
		native: func(rt *Runtime, this Value, args []Value) (Value, error) {
			return Undefined, rt.throwTypeError("TypedArray is abstract and cannot be constructed")
		},
	}
	abstract.setOwnRaw(atomPrototype, Obj(base), 0)
	base.setOwnRaw(atomConstructor, Obj(abstract), propWritable|propConfigurable)
	r.typedArrayCtor = abstract
	r.defSpecies(abstract)
	r.initTypedArrayStatics(abstract)

	for kind := elemInt8; int(kind) < len(elemInfos); kind++ {
		info := elemInfos[kind]
		proto := newObject(base, ClassObject)
		k := kind
		r.typedArrayProtos[kind] = proto

		ctor := r.newCtor(info.name, 3, proto, func(rt *Runtime, this Value, args []Value) (Value, error) {
			if err := rt.requireNew(info.name); err != nil {
				return Undefined, err
			}
			// A length rather than a source is converted before anything
			// else: an argument that cannot be a length is refused before
			// new.target is asked what prototype the view should have.
			length := int64(-1)
			if first := arg(args, 0); len(args) > 0 && !first.IsObject() {
				n, err := rt.toIndex(first)
				if err != nil {
					return Undefined, err
				}
				length = int64(n)
			}
			// A subclass's instances get its prototype, which new.target
			// names -- unless it says something that is not an object, where
			// the intrinsic one stands in.
			p := proto
			if nt := rt.newTarget(); nt.IsObject() {
				custom, err := rt.getValueProp(nt, atomPrototype)
				if err != nil {
					return Undefined, err
				}
				if custom.IsObject() {
					p = custom.Object()
				}
			}
			if length >= 0 {
				o := newObject(p, ClassTypedArray)
				if _, err := rt.allocTypedArrayChecked(o, k, length); err != nil {
					return Undefined, err
				}
				return Obj(o), nil
			}
			return rt.constructTypedArray(k, p, args)
		})
		r.typedArrayCtors[kind] = ctor
		// The concrete constructors inherit the statics from %TypedArray%.
		ctor.setProto(abstract)
		r.defConst(ctor, "BYTES_PER_ELEMENT", Int(info.size))
		r.defConst(proto, "BYTES_PER_ELEMENT", Int(info.size))

		if kind == elemUint8 {
			// The base64 and hex conversions live only on Uint8Array: they are
			// about bytes, and a view of wider elements would leave the caller
			// reasoning about byte order.
			r.uint8Proto = proto
			r.initBase64Builtins(ctor, proto)
		}
	}
}

// constructTypedArray builds a view from the several argument shapes the
// constructor accepts.
func (r *Runtime) constructTypedArray(kind elemType, proto *Object, args []Value) (Value, error) {
	info := elemInfos[kind]
	o := newObject(proto, ClassTypedArray)

	first := arg(args, 0)
	switch {
	case first.IsObject() && first.Object().class == ClassArrayBuffer:
		// A view over an existing buffer, which aliases rather than copies.
		buf := first.Object()
		b := buf.dataOf().(*arrayBufferData)
		// Measured as it is now: another agent may have grown it.
		b.sharedMemory()
		off, err := r.toIndex(arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		if off%int64(info.size) != 0 {
			return Undefined, r.throwRangeError("the byte offset must be a multiple of %d", info.size)
		}
		var explicit int64 = -1
		if lv := arg(args, 2); !lv.IsUndefined() {
			n, err := r.toIndex(lv)
			if err != nil {
				return Undefined, err
			}
			explicit = int64(n)
		}
		// Both arguments are coerced before the buffer is looked at: either
		// coercion can run a valueOf that detaches it, and a detached buffer is
		// what the view would have been over.
		if b.detached {
			return Undefined, r.throwTypeError("the buffer is detached")
		}
		if off > int64(len(b.bytes)) {
			return Undefined, r.throwRangeError("the byte offset is out of range")
		}
		if explicit < 0 && b.resizable {
			// No length of its own over a buffer that can change length: the
			// view covers whatever the buffer holds past its offset.
			o.setData(r.cacheView(&typedArrayData{buffer: buf, kind: kind, byteOffset: int(off), tracking: true}))
			return Obj(o), nil
		}
		if explicit < 0 && len(b.bytes)%info.size != 0 {
			// A view with no length of its own covers the rest of the buffer,
			// which it can only do if what is left divides into elements.
			return Undefined, r.throwRangeError(
				"the buffer length must be a multiple of %d", info.size)
		}
		length := (len(b.bytes) - int(off)) / info.size
		if explicit >= 0 {
			if int64(off)+explicit*int64(info.size) > int64(len(b.bytes)) {
				return Undefined, r.throwRangeError("the view extends past the end of the buffer")
			}
			length = int(explicit)
		}
		t := &typedArrayData{buffer: buf, kind: kind, byteOffset: int(off), fixedLength: length}
		// Its storage at once, as Go's first access would fill it in, and
		// the copy native code reads (cacheView): a view only ever read, as
		// PDF.js's subarrays are, had had every read of its length leave
		// native code before Go had looked at it.
		t.fixedStorage()
		o.setData(r.cacheView(t))
		return Obj(o), nil

	case first.IsObject() && first.Object().class == ClassTypedArray:
		// Take the source length once, even for a view another agent
		// can grow. The new buffer is exactly that many target elements.
		src, err := r.typedArrayOf(first, "the TypedArray constructor")
		if err != nil {
			return Undefined, err
		}
		st := src.storage()
		n := src.countIn(st)
		// Its elements may be wider than the source's.
		t, err := r.allocTypedArrayChecked(o, kind, int64(n))
		if err != nil {
			return Undefined, err
		}
		if kind.copiesBits(src.kind) {
			// A copy of the same type must keep even a NaN's payload.
			copy(t.st.bytes, st.bytes[src.byteOffset:])
			return Obj(o), nil
		}
		if info.big != src.info().big {
			return Undefined, r.typedArrayContentError(kind)
		}
		for i := 0; i < n; i++ {
			if err := r.setElem(t, i, src.getElem(i)); err != nil {
				return Undefined, err
			}
		}
		return Obj(o), nil

	case first.IsObject():
		// From an iterable when it has one, and from the array-like protocol
		// otherwise -- the same order Array.from uses.
		var items typedSource
		method, err := r.getValueProp(first, r.atoms.internSymbol(r.wellKnown.iterator))
		if err != nil {
			return Undefined, err
		}
		if !method.IsNullish() && !isCallable(method) {
			// Something is there to iterate with and it cannot be called, which
			// is a mistake rather than a reason to fall back to the array-like
			// protocol.
			return Undefined, r.throwTypeError("the source's Symbol.iterator is not a function")
		}
		if isCallable(method) {
			if elems, ok := r.denseTypedSource(kind, first, method); ok {
				t, err := r.allocTypedArrayChecked(o, kind, int64(len(elems)))
				if err != nil {
					return Undefined, err
				}
				t.storePrimitives(elems)
				return Obj(o), nil
			} else {
				collected := r.newTypedSource()
				if err := r.iterateWith(first, method, collected.add); err != nil {
					return Undefined, err
				}
				items = *collected
			}
		} else {
			// The array-like path allocates from the reported length before it
			// reads anything, which is what stops {length: 2**32} from being
			// walked -- and what makes the refusal a RangeError rather than an
			// exhausted machine.
			src, err := r.viewArrayLike(first)
			if err != nil {
				return Undefined, err
			}
			t, err := r.allocTypedArrayChecked(o, kind, src.n)
			if err != nil {
				return Undefined, err
			}
			for i := int64(0); i < src.n; i++ {
				v, err := src.get(r, i)
				if err != nil {
					return Undefined, err
				}
				if err := r.setElem(t, int(i), v); err != nil {
					return Undefined, err
				}
			}
			return Obj(o), nil
		}
		t, err := r.allocTypedArrayChecked(o, kind, items.n)
		if err != nil {
			return Undefined, err
		}
		if err := items.each(func(i int, v Value) error { return r.setElem(t, i, v) }); err != nil {
			return Undefined, err
		}
		return Obj(o), nil

	default:
		n, err := r.toIndex(first)
		if err != nil {
			return Undefined, err
		}
		if _, err := r.allocTypedArrayChecked(o, kind, int64(n)); err != nil {
			return Undefined, err
		}
		return Obj(o), nil
	}
}

const typedSnapshot elemType = 255 // from collects before the result kind is known.

// denseTypedSource is src's elements as the list its iteration by method
// would give, where that can be read in place: src a plain array, method
// this realm's values with its array iterator's next, no meter, the frame
// limit not reached and no interrupt that can run user code within the
// iterator's calls and reads, which it charges. For a view of kind,
// every element must be a Number, or a BigInt for a BigInt view, so
// that converting it runs no script. For typedSnapshot, every element
// must be present and the array at most a chunk long. Then from copies
// the list before a constructor or mapper can change it (typedFromList).
func (r *Runtime) denseTypedSource(kind elemType, src, method Value) ([]Value, bool) {
	a := r.plainArray(src)
	if a == nil || method.Object() != r.arrayValuesFn || r.meter != nil || r.frameDepth >= r.maxFrames ||
		!intrinsicSlot(r.proto.arrayIter, r.arrayNextSlot, atomNext, r.arrayIterNextFn) {
		return nil, false
	}
	elems := a.elemsOf()
	// One call to values, next and an indexed read per element, then
	// the final next. A snapshot may be used with an arbitrary mapper
	// or constructor. Keep its existing limit of one uninterrupted walk.
	if int64(len(elems)) > maxTypedSourceLength || r.interruptCounter <= 2 {
		return nil, false
	}
	if len(elems) > (r.interruptCounter-3)/2 {
		return checkTypedSource[struct{}](r, kind, elems)
	}
	if kind == typedSnapshot {
		if len(elems) > typedSourceChunk {
			return nil, false
		}
		for _, v := range elems {
			if isHole(v) {
				return nil, false
			}
		}
	} else if !kind.acceptsPrimitives(elems) {
		return nil, false
	}
	r.interruptCounter -= 2*len(elems) + 2
	return elems, true
}

// checkTypedSource checks a list spanning polls. A debugger or a host's
// Context.Done can change the array at a poll, so leave those walks to
// the iterator. The abort channel and the collector still get their polls.
//
// Keep the budget local until the whole list is known to be dense. A
// hole or a value requiring conversion sends the original list through
// the iterator, which charges its own calls and reads from the start.
// The type parameter lays the walk out with typedFromList.
func checkTypedSource[_ any](r *Runtime, kind elemType, list []Value) ([]Value, bool) {
	elems := list
	if kind == typedSnapshot || r.debug != nil || r.ctx != nil && r.ctx != context.Background() {
		return nil, false
	}
	budget := r.interruptCounter
	left := budget
	for 2*len(elems)+2 >= left {
		// One tick for values, then two per element for next and the read.
		n := (left - 1) / 2
		if !kind.acceptsPrimitives(elems[:n]) || r.checkInterruptNow() != nil {
			// A stop leaves the counter at zero, so the iterator's
			// first call returns the interrupt.
			return nil, false
		}
		r.interruptCounter = budget
		elems = elems[n:]
		left += interruptCheckInterval - 2*n
	}
	if !kind.acceptsPrimitives(elems) {
		return nil, false
	}
	r.interruptCounter = left - 2*len(elems) - 2
	return list, true
}

// acceptsPrimitives reports whether all the values can be stored as
// Numbers or BigInts without coercion. A hole is neither.
func (kind elemType) acceptsPrimitives(vals []Value) bool {
	if kind >= elemBigInt64 {
		for _, v := range vals {
			if !v.IsBigInt() {
				return false
			}
		}
	} else {
		for _, v := range vals {
			if !v.IsNumber() {
				return false
			}
		}
	}
	return true
}

// storePrimitives fills a validated view with room for vals. Once
// acceptsPrimitives has checked the list, no conversion can run script
// and take the buffer away. Choose the conversion once for the list.
func (t *typedArrayData) storePrimitives(vals []Value) {
	b := t.storage().bytes[t.byteOffset:]
	switch t.kind {
	case elemInt8, elemUint8:
		for i, v := range vals {
			b[i] = byte(toInt32Wrap(v.num))
		}
	case elemUint8Clamped:
		for i, v := range vals {
			b[i] = clampUint8(v.num)
		}
	case elemInt16, elemUint16:
		for i, v := range vals {
			binary.LittleEndian.PutUint16(b[i*2:], uint16(toInt32Wrap(v.num)))
		}
	case elemInt32, elemUint32:
		for i, v := range vals {
			binary.LittleEndian.PutUint32(b[i*4:], uint32(toInt32Wrap(v.num)))
		}
	case elemFloat16:
		for i, v := range vals {
			binary.LittleEndian.PutUint16(b[i*2:], float16bits(v.num))
		}
	case elemFloat32:
		for i, v := range vals {
			binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(float32(v.num)))
		}
	case elemFloat64:
		for i, v := range vals {
			binary.LittleEndian.PutUint64(b[i*8:], math.Float64bits(v.num))
		}
	case elemBigInt64, elemBigUint64:
		for i, v := range vals {
			// Unpack a short BigInt in the loop. Only a larger one
			// needs its words read.
			var bits uint64
			if v.isShortBig() {
				bits = v.shortBigLow()
			} else {
				bits = bigLow64(v)
			}
			binary.LittleEndian.PutUint64(b[i*8:], bits)
		}
	}
}

// typedSource collects the values an iterable gives a typed array before
// the view is made, as IterableToList does: the constructor's and from's.
// They are Go slices, which the memory limit's walk cannot see, so they are
// charged to the limit as they grow (charge); and they are bounded as a buffer is,
// at maxBufferLength bytes of values (maxTypedSourceLength), so that an
// iterable that never ends is a RangeError in a runtime without a limit
// too, rather than the end of the process. The iterable is not asked how
// long it is: the refusal has to come from the count.
//
// The values are kept in chunks of typedSourceChunk, not in one slice
// grown by copying: near the bound such a slice needed a block of 1.25
// times its length beside the one it was copied from, each a block larger
// than any the heap had freed, and a 32-bit process's address space -- 2
// GB on Windows -- had none left at 1.47 GB of heap, 0.6 GB of it live,
// where the RangeError was due (TestTypedArrayFromEndlessIterable, in
// internal/vm's run on Windows/386).
type typedSource struct {
	r       *Runtime
	chunks  [][]Value // completed chunks
	current []Value
	// n is how many values the chunks hold, and held the bytes they take.
	n, held int64
	// charged is what of held was charged, as of the heap's measurement
	// numbered epoch.
	charged int64
	epoch   uint16
}

// typedSourceChunk is how many values a typedSource's chunk holds: its
// first grows to it, as a slice does, so that a short source takes little,
// and the next are made whole.
const typedSourceChunk = 1 << 16

// maxTypedSourceLength is how many values a typedSource holds at most:
// maxBufferLength bytes of them on a 64-bit platform, and an eighth of that
// on a 32-bit one, whose address space, 2 to 4 GB for all the process
// holds, could not hold 2 GiB of values, and the process would end there
// instead.
const maxTypedSourceLength = maxBufferLength >> ((8 - unsafe.Sizeof(uintptr(0))) * 3 / 4) / int64(unsafe.Sizeof(Value{}))

func (r *Runtime) newTypedSource() *typedSource {
	return &typedSource{r: r}
}

// add appends v, the iterable's next value.
func (c *typedSource) add(v Value) error {
	if c.n >= maxTypedSourceLength {
		return c.r.throwRangeError("the typed array length is too large")
	}
	if len(c.current) == typedSourceChunk {
		c.chunks = append(c.chunks, c.current)
		c.current = make([]Value, 0, typedSourceChunk)
		c.held += typedSourceChunk * valueSize
	}
	had := cap(c.current)
	c.current = append(c.current, v)
	c.held += int64(cap(c.current)-had) * valueSize
	c.n++
	return c.charge()
}

// charge charges what the chunks hold, each builderChunk more, as
// chargeElems charges an array a built-in fills: a measurement of the heap
// made since the last charge, by the interrupt check, which no value lets
// reach the chunks, let go of what had been charged for them, which is
// charged again. Charged by their growth alone, chunks a measurement had
// let go of each time were never over a limit: under 8 MB an iterable that
// never ends ran to the count's RangeError, 256 MiB of values.
func (c *typedSource) charge() error {
	m := c.r.meter
	if m == nil || c.held-c.charged < builderChunk {
		return nil
	}
	from := c.charged
	if c.epoch != m.epoch {
		from = 0
	}
	err := c.r.chargeValue(Undefined, c.held-from, c.held)
	c.charged, c.epoch = c.held, m.epoch
	return err
}

// each calls f with each value the source gave, in order, and its index.
func (c *typedSource) each(f func(i int, v Value) error) error {
	i := 0
	for k := 0; k <= len(c.chunks); k++ {
		chunk := c.current
		if k < len(c.chunks) {
			chunk = c.chunks[k]
		}
		for _, v := range chunk {
			if err := f(i, v); err != nil {
				return err
			}
			i++
		}
	}
	return nil
}

// allocTypedArrayChecked allocates a view's buffer, refusing a length that
// could not be held. A view made by its length is bounded as a buffer is,
// at maxBufferLength bytes: the specification allows up to 2**53-1
// elements, which no machine can hold, and a request past what a buffer
// may be is refused before anything is allocated, so that a script asking
// for one gets a RangeError rather than taking the process down with it.
func (r *Runtime) allocTypedArrayChecked(o *Object, kind elemType, n int64) (*typedArrayData, error) {
	if n < 0 || n > maxBufferLength/int64(elemInfos[kind].size) {
		return nil, r.throwRangeError("the typed array length is too large")
	}
	if err := r.reserveMemory(int(n) * elemInfos[kind].size); err != nil {
		return nil, err
	}
	return r.allocTypedArray(o, kind, int(n)), nil
}

// allocTypedArray gives a view its own freshly allocated buffer.
func (r *Runtime) allocTypedArray(o *Object, kind elemType, length int) *typedArrayData {
	buf := newObject(r.arrayBufferProto, ClassArrayBuffer)
	buf.setData(&arrayBufferData{bytes: make([]byte, length*elemInfos[kind].size)})
	t := &typedArrayData{buffer: buf, kind: kind, fixedLength: length}
	// Its storage at once (constructTypedArray).
	t.fixedStorage()
	o.setData(r.cacheView(t))
	return t
}

// copiesBits reports whether converting a source element to dst leaves
// its bytes alone. Signed and unsigned integers of one width wrap to the
// same bits. Clamping a negative Int8 instead gives zero.
func (dst elemType) copiesBits(src elemType) bool {
	if dst == src {
		return true
	}
	if dst == elemUint8Clamped {
		return src == elemUint8
	}
	return dst <= elemUint32 && src <= elemUint32 && elemShifts[dst] == elemShifts[src] ||
		dst >= elemBigInt64 && src >= elemBigInt64
}

// typedArrayContentError is the conversion error for a source and a
// destination of different content types, even for an empty source.
func (r *Runtime) typedArrayContentError(dst elemType) error {
	if elemInfos[dst].big {
		return r.throwTypeError("cannot convert a number to a BigInt")
	}
	return r.throwTypeError("cannot convert a BigInt to a number")
}

// setFromTypedArray copies between validated views. Check the range before
// the content types, even when there are no elements to convert.
func (r *Runtime) setFromTypedArray(t *typedArrayData, length int, offset int64, from *typedArrayData) error {
	src := from.storage()
	n := from.countIn(src)
	if offset+int64(n) > int64(length) {
		return r.throwRangeError("the source is too long for this typed array")
	}
	dst := t.storage()
	start := t.byteOffset + int(offset)*t.info().size
	end := start + n*t.info().size
	first := from.byteOffset
	last := first + n*from.info().size
	if t.kind.copiesBits(from.kind) {
		// copy handles overlap and preserves even a signalling NaN.
		copy(dst.bytes[start:end], src.bytes[first:last])
		return nil
	}
	if t.info().big != from.info().big {
		return r.typedArrayContentError(t.kind)
	}
	// Reading a typed element and converting the number runs no script.
	// Only a write that may change a later read needs a snapshot. Two
	// distinct buffers can share storage supplied by the host or an agent.
	alias := dst.shared || src.shared || dst.external || src.external || dst.host != nil || src.host != nil
	if src == dst {
		alias = start < last && first < end
		if alias && !src.shared {
			// If both ends move right, a backward copy cannot reach
			// an earlier source element. The reverse holds going left.
			// If one range encloses the other neither order is assured.
			if start >= first && end >= last {
				for i := n - 1; i >= 0; i-- {
					if err := r.setElem(t, int(offset)+i, from.getElem(i)); err != nil {
						return err
					}
				}
				return nil
			}
			alias = start > first || end > last
		}
	}
	if alias {
		items := make([]Value, n)
		for i := range items {
			items[i] = from.getElem(i)
		}
		for i, v := range items {
			if err := r.setElem(t, int(offset)+i, v); err != nil {
				return err
			}
		}
		return nil
	}
	for i := range n {
		if err := r.setElem(t, int(offset)+i, from.getElem(i)); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runtime) defineTypedArrayMethods(p *Object) {
	// The three size getters answer zero for a detached view rather than
	// throwing. A view over a buffer that has gone is empty, not broken, and a
	// script asking how long it is deserves that answer.
	r.defGetter(p, "length", func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.typedArrayDataOf(this, "length")
		if err != nil {
			return Undefined, err
		}
		return Int(t.count()), nil
	})
	r.defGetter(p, "byteLength", func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.typedArrayDataOf(this, "byteLength")
		if err != nil {
			return Undefined, err
		}
		return Int(t.count() * t.info().size), nil
	})
	r.defGetter(p, "byteOffset", func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.typedArrayDataOf(this, "byteOffset")
		if err != nil {
			return Undefined, err
		}
		if t.outOfBounds() {
			return Int(0), nil
		}
		return Int(t.byteOffset), nil
	})
	r.defGetter(p, "buffer", func(rt *Runtime, this Value, args []Value) (Value, error) {
		// The buffer is reported whether or not it is still attached: it is
		// the object the view was made over, and asking which one that was is
		// how a caller finds out that it has gone.
		t, err := rt.typedArraySlot(this, "buffer")
		if err != nil {
			return Undefined, err
		}
		return Obj(t.buffer), nil
	})

	r.defMethod(p, "set", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		// The receiver only has to be a typed array to begin with: converting
		// the offset runs user code, which may detach the buffer, and that is
		// checked afterwards rather than before.
		t, err := rt.typedArraySlot(this, "TypedArray.prototype.set")
		if err != nil {
			return Undefined, err
		}
		if err := rt.requireMutable(t); err != nil {
			return Undefined, err
		}
		off, err := rt.toIndex(arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		if err := rt.requireInBounds(t); err != nil {
			return Undefined, err
		}
		tlen := t.count()
		src := arg(args, 0)
		if src.IsObject() && src.Object().class == ClassTypedArray {
			// The source is looked at only now, for the same reason: coercing
			// the offset may have detached it.
			from, err := rt.typedArrayOf(src, "TypedArray.prototype.set")
			if err != nil {
				return Undefined, err
			}
			return Undefined, rt.setFromTypedArray(t, tlen, off, from)
		}

		a, err := rt.viewArrayLike(src)
		if err != nil {
			return Undefined, err
		}
		if off+a.n > int64(tlen) {
			return Undefined, rt.throwRangeError("the source is too long for this typed array")
		}
		// Each element is read and written before the next is read, so a getter
		// on the source sees the writes that preceded it -- and a getter that
		// throws leaves the earlier ones in place.
		for i := int64(0); i < a.n; i++ {
			v, err := a.get(rt, i)
			if err != nil {
				return Undefined, err
			}
			if err := rt.setElem(t, int(off+i), v); err != nil {
				return Undefined, err
			}
		}
		return Undefined, nil
	})

	r.defMethod(p, "subarray", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		// A view over a buffer that has gone is empty rather than broken here:
		// the range is still worked out, and what refuses is the construction
		// of a new view over the detached buffer.
		t, err := rt.typedArraySlot(this, "TypedArray.prototype.subarray")
		if err != nil {
			return Undefined, err
		}
		length := t.count()
		start, err := rt.relativeIndex(arg(args, 0), length, 0)
		if err != nil {
			return Undefined, err
		}
		// subarray shares the buffer, unlike slice, which copies. It is built
		// through the species from that buffer rather than assembled here, so
		// that a subclass gets an instance of itself over the same bytes.
		begin := Int(t.byteOffset + start*t.info().size)
		if t.tracking && arg(args, 1).IsUndefined() {
			// A view that tracks its buffer's length, asked for everything
			// from start on, gives one that tracks it too.
			res, _, err := rt.typedArraySpeciesCreate(this, t, []Value{Obj(t.buffer), begin})
			return res, err
		}
		end, err := rt.relativeIndex(arg(args, 1), length, length)
		if err != nil {
			return Undefined, err
		}
		// The new view starts where the range started, whatever the range
		// turned out to be: an end before the beginning makes it empty, not
		// shorter at the front.
		count := end - start
		if count < 0 {
			count = 0
		}
		res, _, err := rt.typedArraySpeciesCreate(this, t, []Value{Obj(t.buffer), begin, Int(count)})
		return res, err
	})

	r.defMethod(p, "slice", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.typedArrayOf(this, "TypedArray.prototype.slice")
		if err != nil {
			return Undefined, err
		}
		length := t.count()
		start, err := rt.relativeIndex(arg(args, 0), length, 0)
		if err != nil {
			return Undefined, err
		}
		end, err := rt.relativeIndex(arg(args, 1), length, length)
		if err != nil {
			return Undefined, err
		}
		if start > end {
			start = end
		}
		res, nt, err := rt.newTypedArrayLike(this, t, end-start)
		if err != nil {
			return Undefined, err
		}
		if end == start {
			// Nothing to copy, so the source is never looked at again -- which
			// is why detaching it while the species ran is not an error here.
			return res, nil
		}
		// Building the result ran user code, which may have detached the
		// source out from under the copy, or shrunk it -- and the result has
		// to be able to hold what the source holds, which a BigInt array and a
		// Number one cannot do for each other.
		if err := rt.requireInBounds(t); err != nil {
			return Undefined, err
		}
		end = min(end, t.count())
		if elemInfos[nt.kind].big != elemInfos[t.kind].big {
			return Undefined, rt.throwTypeError(
				"a BigInt typed array and a Number one cannot stand in for each other")
		}
		if t.kind == nt.kind && t.buffer != nt.buffer && end > start {
			src, dst := t.storage(), nt.storage()
			// Separate engine-owned buffers cannot alias. Copying the bytes
			// preserves the representation of same-kind elements, including NaNs.
			if !src.shared && !dst.shared && !src.external && !dst.external && src.host == nil && dst.host == nil {
				size := t.info().size
				first := t.byteOffset + start*size
				n := min(end-start, nt.count()) * size
				copy(dst.bytes[nt.byteOffset:nt.byteOffset+n], src.bytes[first:first+n])
				return res, nil
			}
		}
		for i := 0; i < end-start && i < nt.count(); i++ {
			if err := rt.setElem(nt, i, t.getElem(start+i)); err != nil {
				return Undefined, err
			}
		}
		return res, nil
	})

	r.defMethod(p, "fill", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.typedArrayWritable(this, "TypedArray.prototype.fill")
		if err != nil {
			return Undefined, err
		}
		// The length is settled first, and the value converted once, before
		// the range is worked out: a valueOf that counts its calls must see
		// exactly one, however many elements are filled, and one that resizes
		// the buffer does not change which are.
		length := t.count()
		v, err := rt.toElementValue(t, arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		start, err := rt.relativeIndex(arg(args, 1), length, 0)
		if err != nil {
			return Undefined, err
		}
		end, err := rt.relativeIndex(arg(args, 2), length, length)
		if err != nil {
			return Undefined, err
		}
		// Any of those coercions can run a valueOf that detaches the buffer
		// or shrinks it, so the view is checked again before anything is
		// written, and only what is still there is filled.
		if err := rt.requireInBounds(t); err != nil {
			return Undefined, err
		}
		end = min(end, t.count())
		if start >= end {
			return this, nil
		}
		if err := rt.setElem(t, start, v); err != nil {
			return Undefined, err
		}
		if end-start > 1 && repeatTypedElement[struct{}](t, start, end) {
			return this, nil
		}
		for i := start + 1; i < end; i++ {
			if err := rt.setElem(t, i, v); err != nil {
				return Undefined, err
			}
		}
		return this, nil
	})

	// The searches read their elements after the starting point has been
	// converted, which a valueOf that detaches the buffer can tell: the length
	// was settled first, but every read past the detachment is undefined.
	//
	// searchStart is where a forward search begins, or reports that there is
	// nowhere to start from.
	r.defMethod(p, "indexOf", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.typedArrayOf(this, "TypedArray.prototype.indexOf")
		if err != nil {
			return Undefined, err
		}
		target := arg(args, 0)
		length := t.count()
		from, ok, err := rt.searchStart(arg(args, 1), length)
		if err != nil || !ok {
			return Int(-1), err
		}
		// indexOf asks whether each index is there before reading it, and a
		// detached or shrunk buffer leaves fewer of them: it reports nothing
		// found rather than finding undefined everywhere, which is where it
		// parts company with includes.
		avail := t.count()
		for i := from; i < length && i < avail; i++ {
			if t.getElem(i).StrictEquals(target) {
				return Int(i), nil
			}
		}
		return Int(-1), nil
	})

	r.defMethod(p, "includes", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.typedArrayOf(this, "TypedArray.prototype.includes")
		if err != nil {
			return Undefined, err
		}
		target := arg(args, 0)
		length := t.count()
		from, ok, err := rt.searchStart(arg(args, 1), length)
		if err != nil || !ok {
			return False, err
		}
		for i := from; i < length; i++ {
			if t.getElem(i).SameValueZero(target) {
				return True, nil
			}
		}
		return False, nil
	})

	r.defMethod(p, "with", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.typedArrayOf(this, "TypedArray.prototype.with")
		if err != nil {
			return Undefined, err
		}
		length := t.count()
		n, err := rt.toInteger(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		if n < 0 {
			n += float64(length)
		}
		// The value is converted before the index is checked, and before the
		// elements are copied: a valueOf that writes to the array is seen by
		// the copy.
		v, err := rt.toElementValue(t, arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		// The index is checked against the view as the conversion left it,
		// and the copy is as long as the view was to begin with.
		if n < 0 || n >= float64(t.count()) {
			return Undefined, rt.throwRangeError("the index is outside the typed array")
		}
		at := int(n)
		// A view of the same kind rather than of the receiver's species: the
		// copying methods do not consult it.
		o := newObject(rt.typedArrayProtoFor(t.kind), ClassTypedArray)
		dst := rt.allocTypedArray(o, t.kind, length)
		for i := 0; i < length; i++ {
			el := t.getElem(i)
			if i == at {
				el = v
			}
			if err := rt.setElem(dst, i, el); err != nil {
				return Undefined, err
			}
		}
		return Obj(o), nil
	})

	r.defMethod(p, "at", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.typedArrayOf(this, "TypedArray.prototype.at")
		if err != nil {
			return Undefined, err
		}
		// The length is the view's before the index is converted, and the
		// element is read after: a valueOf that shrinks the buffer leaves
		// the element undefined rather than someone else's.
		length := t.count()
		n, err := rt.toInteger(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		if n < 0 {
			n += float64(length)
		}
		if n < 0 || n >= float64(length) {
			return Undefined, nil
		}
		return t.getElem(int(n)), nil
	})

	r.defMethod(p, "copyWithin", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.typedArrayWritable(this, "TypedArray.prototype.copyWithin")
		if err != nil {
			return Undefined, err
		}
		length := t.count()
		to, err := rt.relativeIndex(arg(args, 0), length, 0)
		if err != nil {
			return Undefined, err
		}
		from, err := rt.relativeIndex(arg(args, 1), length, 0)
		if err != nil {
			return Undefined, err
		}
		final, err := rt.relativeIndex(arg(args, 2), length, length)
		if err != nil {
			return Undefined, err
		}
		count := final - from
		if n := length - to; n < count {
			count = n
		}
		if count > 0 {
			// Any of those conversions can detach the buffer, and a view over
			// one that has gone has nothing to copy within. There is nothing
			// to complain about when there was nothing to copy.
			if err := rt.requireInBounds(t); err != nil {
				return Undefined, err
			}
			// They can also have shrunk it, and nothing is read or written
			// past the view's end as it is now: the copy is as long as both
			// the source and the destination still are.
			now := t.count()
			count = min(count, now-from, now-to)
			if count > 0 {
				size := t.info().size
				b := t.storage().bytes
				dst := t.byteOffset + to*size
				src := t.byteOffset + from*size
				copy(b[dst:dst+count*size], b[src:src+count*size])
			}
		}
		return this, nil
	})

	r.defMethod(p, "lastIndexOf", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.typedArrayOf(this, "TypedArray.prototype.lastIndexOf")
		if err != nil {
			return Undefined, err
		}
		target := arg(args, 0)
		length := t.count()
		from := length - 1
		if length == 0 {
			return Int(-1), nil
		}
		if len(args) > 1 {
			n, err := rt.toInteger(args[1])
			if err != nil {
				return Undefined, err
			}
			switch {
			case math.IsInf(n, -1):
				return Int(-1), nil
			case n < 0:
				n += float64(length)
				if n < 0 {
					return Int(-1), nil
				}
				from = int(n)
			case n < float64(from):
				from = int(n)
			}
		}
		if avail := t.count(); from >= avail {
			from = avail - 1
		}
		for i := from; i >= 0; i-- {
			if t.getElem(i).StrictEquals(target) {
				return Int(i), nil
			}
		}
		return Int(-1), nil
	})

	r.defMethod(p, "join", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.typedArrayOf(this, "TypedArray.prototype.join")
		if err != nil {
			return Undefined, err
		}
		length := t.count()
		sep := ","
		if s := arg(args, 0); !s.IsUndefined() {
			ss, err := rt.toString(s)
			if err != nil {
				return Undefined, err
			}
			sep = ss.Go()
		}
		if !rt.joinOnce(this.Object()) {
			return Str(NewString("")), nil
		}
		defer rt.joinDone()
		// The length is the one the view had before the separator was
		// converted, and each element is read as it comes: a separator whose
		// toString detached or shrank the buffer leaves the elements past its
		// end undefined, and an undefined element contributes nothing rather
		// than the word.
		// The pieces go into one buffer: joined one at a time, each element
		// would be a rope node many times its own size.
		sb := rt.newParts()
		for i := 0; i < length; i++ {
			if i > 0 {
				sb.WriteString(sep)
			}
			el := t.getElem(i)
			if el.IsNullish() {
				continue
			}
			s, err := rt.toString(el)
			if err != nil {
				return Undefined, err
			}
			sb.WriteString(s.Go())
			if err := sb.check(); err != nil {
				return Undefined, err
			}
			if err := rt.tick(); err != nil {
				return Undefined, err
			}
		}
		return rt.builtString(sb.String())
	})

	r.defMethod(p, "toLocaleString", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.typedArrayOf(this, "TypedArray.prototype.toLocaleString")
		if err != nil {
			return Undefined, err
		}
		// The length is the view's own rather than a length property, which a
		// script may have defined over it.
		return rt.arrayLikeToLocaleString(this, int64(t.count()), args)
	})

	// %TypedArray%.prototype.toString is not merely equivalent to the Array
	// one, it is the same function object, which a script can check.
	if fn := r.proto.array.getOwn(atomToString); fn.ok() {
		p.setOwnRaw(atomToString, fn.value(), propWritable|propConfigurable)
	}

	// The methods that take a callback, typedArrayCallback and
	// typedArrayReduce: each closure here only names its method.
	for kind, method := range []string{
		tcForEach: "forEach", tcMap: "map", tcFilter: "filter", tcFind: "find", tcFindIndex: "findIndex",
		tcFindLast: "findLast", tcFindLastIndex: "findLastIndex", tcSome: "some", tcEvery: "every",
	} {
		full := "TypedArray.prototype." + method
		r.defMethod(p, method, 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
			return rt.typedArrayCallback(this, args, kind, method, full)
		})
	}

	for _, backwards := range []bool{false, true} {
		reversed := backwards
		name := "reduce"
		if reversed {
			name = "reduceRight"
		}
		full := "TypedArray.prototype." + name
		r.defMethod(p, name, 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
			return rt.typedArrayReduce(this, args, reversed, name, full)
		})
	}

	// reverse, sort, toReversed and toSorted work on the view's own values.
	// They once borrowed Array.prototype's methods, looked up as the script
	// had left them, which handed a replacement the engine's working array --
	// and a hole put in it reached places no hole may.
	sortValues := func(rt *Runtime, vals []Value, cmp Value) error {
		if !cmp.IsUndefined() {
			return rt.sortValues(vals, cmp)
		}
		// A typed array sorts numerically by default, where an
		// ordinary array sorts by string: [10, 9] is [9, 10] here.
		return stableSort(vals, func(x, y Value) (bool, error) {
			return compareNumeric(x, y) < 0, nil
		})
	}
	// comparator is sort's argument, which must be undefined or callable:
	// a mistake reported before the receiver is even looked at.
	comparator := func(rt *Runtime, args []Value) (Value, error) {
		c := arg(args, 0)
		if !c.IsUndefined() && !isCallable(c) {
			return Undefined, rt.throwTypeError("the comparator is not a function")
		}
		return c, nil
	}
	snapshot := func(t *typedArrayData) []Value {
		vals := make([]Value, t.count())
		for i := range vals {
			vals[i] = t.getElem(i)
		}
		return vals
	}
	// rebuilt is a new view of the same kind holding vals.
	rebuilt := func(rt *Runtime, t *typedArrayData, vals []Value) (Value, error) {
		o := newObject(rt.typedArrayProtoFor(t.kind), ClassTypedArray)
		nt := rt.allocTypedArray(o, t.kind, len(vals))
		for i, el := range vals {
			if err := rt.setElem(nt, i, el); err != nil {
				return Undefined, err
			}
		}
		return Obj(o), nil
	}
	r.defMethod(p, "reverse", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.typedArrayWritable(this, "TypedArray.prototype.reverse")
		if err != nil {
			return Undefined, err
		}
		for lo, hi := 0, t.count()-1; lo < hi; lo, hi = lo+1, hi-1 {
			a, b := t.getElem(lo), t.getElem(hi)
			if err := rt.setElem(t, lo, b); err != nil {
				return Undefined, err
			}
			if err := rt.setElem(t, hi, a); err != nil {
				return Undefined, err
			}
		}
		return this, nil
	})
	r.defMethod(p, "sort", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		cmp, err := comparator(rt, args)
		if err != nil {
			return Undefined, err
		}
		t, err := rt.typedArrayWritable(this, "TypedArray.prototype.sort")
		if err != nil {
			return Undefined, err
		}
		vals := snapshot(t)
		if err := sortValues(rt, vals, cmp); err != nil {
			return Undefined, err
		}
		// The comparator may have shrunk the buffer; what no longer fits is
		// dropped, as a write past the end of a view is.
		for i := 0; i < len(vals) && i < t.count(); i++ {
			if err := rt.setElem(t, i, vals[i]); err != nil {
				return Undefined, err
			}
		}
		return this, nil
	})
	r.defMethod(p, "toReversed", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		t, err := rt.typedArrayOf(this, "TypedArray.prototype.toReversed")
		if err != nil {
			return Undefined, err
		}
		vals := snapshot(t)
		slices.Reverse(vals)
		return rebuilt(rt, t, vals)
	})
	r.defMethod(p, "toSorted", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		cmp, err := comparator(rt, args)
		if err != nil {
			return Undefined, err
		}
		t, err := rt.typedArrayOf(this, "TypedArray.prototype.toSorted")
		if err != nil {
			return Undefined, err
		}
		vals := snapshot(t)
		if err := sortValues(rt, vals, cmp); err != nil {
			return Undefined, err
		}
		return rebuilt(rt, t, vals)
	})

	// The tag names the concrete type, so Object.prototype.toString reports
	// [object Uint8Array] rather than [object Object]. It is a getter on the
	// shared prototype because the nine types share it.
	tag := r.newNativeFunc("get [Symbol.toStringTag]", 0,
		func(rt *Runtime, this Value, args []Value) (Value, error) {
			if !this.IsObject() || this.Object().class != ClassTypedArray {
				return Undefined, nil
			}
			t, ok := this.Object().dataOf().(*typedArrayData)
			if !ok {
				return Undefined, nil
			}
			return Str(NewString(t.info().name)), nil
		})
	r.defineAccessor(p, r.atoms.internSymbol(r.wellKnown.toStringTag), tag, nil, propConfigurable)

	// entries, keys and values read the view as they go rather than copying
	// it, so that a typed array written to while it is iterated is seen
	// changing -- which is the whole point of a view over a buffer.
	for _, m := range []struct {
		name string
		kind arrayIterKind
	}{
		{"entries", iterEntries},
		{"keys", iterKeys},
		{"values", iterValues},
	} {
		kind := m.kind
		name := m.name
		full := "TypedArray.prototype." + name
		r.defMethod(p, name, 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
			if _, err := rt.typedArrayOf(this, full); err != nil {
				return Undefined, err
			}
			return rt.newArrayIteratorKind(this, kind)
		})
	}

	// Symbol.iterator is the values method itself rather than another function
	// that does the same thing, which a script can tell by comparing them.
	values, err := r.getProp(p, r.atoms.intern("values"), Obj(p))
	if err == nil && values.IsObject() {
		p.setOwnRaw(r.atoms.internSymbol(r.wellKnown.iterator), values,
			propWritable|propConfigurable)
	}
}

// typedArrayFromValues builds a view of the given kind holding the values of an
// array.
// typedArrayProtoFor returns the prototype a view of the given element type
// should have.
func (r *Runtime) typedArrayProtoFor(kind elemType) *Object {
	if p := r.typedArrayProtos[kind]; p != nil {
		return p
	}
	return r.typedArrayProto
}

// initTypedArrayStatics defines from and of on %TypedArray%, which the concrete
// constructors inherit.
func (r *Runtime) initTypedArrayStatics(abstract *Object) {
	r.defMethod(abstract, "of", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.typedArrayFromValues(this, args, typedSnapshot)
	})

	r.defMethod(abstract, "from", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if !isConstructor(this) {
			return Undefined, rt.throwTypeError(
				"%%TypedArray%%.from requires a constructor receiver")
		}
		mapFn := arg(args, 1)
		mapped := !mapFn.IsUndefined()
		if !isCallable(mapFn) && mapped {
			return Undefined, rt.throwTypeError("the map function is not callable")
		}
		// An iterable source is drained before the view is built, since its
		// length is not known until then. An array-like one is not: its
		// length is read, the view built, and only then are its elements
		// read, one at a time. Either way the view exists before the mapping
		// runs, because what the mapping does -- detaching the buffer, most
		// of all -- is visible in where the values land.
		source := arg(args, 0)
		thisArg := arg(args, 2)
		put := func(t *typedArrayData, i int64, el Value) error {
			if mapped {
				var err error
				if el, err = rt.callDirect(mapFn, thisArg, []Value{el, Float(float64(i))}); err != nil {
					return err
				}
			}
			return rt.setElem(t, int(i), el)
		}
		method, err := rt.getValueProp(source, rt.atoms.internSymbol(rt.wellKnown.iterator))
		if err != nil {
			return Undefined, err
		}
		if !method.IsNullish() {
			if !isCallable(method) {
				return Undefined, rt.throwTypeError("Symbol.iterator is not a function")
			}
			items := rt.newTypedSource()
			if values, checked, ok := typedFromList[struct{}](rt, source, method, this.object(), mapped); ok {
				if !mapped {
					return rt.typedArrayFromValues(this, values, checked)
				}
				items.current = values
				items.n = int64(len(values))
			} else {
				it, err := rt.call(method, source, nil)
				if err != nil {
					return Undefined, err
				}
				if !it.IsObject() {
					return Undefined, rt.throwTypeError("Symbol.iterator must return an object")
				}
				iter, next, err := rt.getIteratorDirect(it)
				if err != nil {
					return Undefined, err
				}
				if err := rt.iterateSteps(iter, next, items.add); err != nil {
					return Undefined, err
				}
			}
			// A collected list in one slice can use the same element
			// conversions as a dense array. Keep longer lists in chunks:
			// joining them would need room for the whole list twice.
			if !mapped && len(items.chunks) == 0 {
				return rt.typedArrayFromValues(this, items.current, typedSnapshot)
			}
			res, t, err := rt.typedArrayResultFor(this, items.n)
			if err != nil {
				return Undefined, err
			}
			if err := items.each(func(i int, el Value) error { return put(t, int64(i), el) }); err != nil {
				return Undefined, err
			}
			return res, nil
		}
		o, err := rt.toObject(source)
		if err != nil {
			return Undefined, err
		}
		n, err := rt.lengthOf(o)
		if err != nil {
			return Undefined, err
		}
		res, t, err := rt.typedArrayResultFor(this, n)
		if err != nil {
			return Undefined, err
		}
		for i := int64(0); i < n; i++ {
			el, err := rt.getProp(o, rt.indexKey(i), Obj(o))
			if err != nil {
				return Undefined, err
			}
			if err := put(t, i, el); err != nil {
				return Undefined, err
			}
		}
		return res, nil
	})
}

// typedFromList borrows the dense input only when construction and
// conversion cannot run script. The intrinsic's prototype property
// is fixed, and denseTypedSource checks every primitive against its
// element kind. Otherwise capture the list before calling user code.
// The second result is the kind the list was checked for, or
// typedSnapshot when the result still needs its elements checked.
func typedFromList[_ any](r *Runtime, src, method Value, ctor *Object, mapped bool) ([]Value, elemType, bool) {
	if method.Object() != r.arrayValuesFn {
		return nil, typedSnapshot, false
	}
	var elems []Value
	var ok bool
	if !mapped && r.debug == nil {
		for kind := range r.typedArrayCtors {
			if r.typedArrayCtors[kind] != ctor {
				continue
			}
			elems, ok = r.denseTypedSource(elemType(kind), src, method)
			// Leave room for the constructor's call. A due interrupt
			// must see an already collected list.
			if ok && r.interruptCounter > 1 {
				return elems, elemType(kind), true
			}
			break
		}
	}
	if !ok {
		elems, ok = r.denseTypedSource(typedSnapshot, src, method)
	}
	if !ok {
		return nil, typedSnapshot, false
	}
	values := make([]Value, len(elems))
	copy(values, elems)
	return values, typedSnapshot, true
}

// typedArrayFromValues builds a view of the given length with the constructor
// it was asked for, and fills it.
//
// The constructor is the receiver, so a subclass gets one of its own -- and
// whatever it returns has to be a typed array long enough to hold them.
func (r *Runtime) typedArrayFromValues(ctor Value, vals []Value, checked elemType) (Value, error) {
	res, t, err := r.typedArrayResultFor(ctor, int64(len(vals)))
	if err != nil {
		return Undefined, err
	}
	if t.kind == checked || t.kind.acceptsPrimitives(vals) {
		t.storePrimitives(vals)
		return res, nil
	}
	for i, el := range vals {
		if err := r.setElem(t, i, el); err != nil {
			return Undefined, err
		}
	}
	return res, nil
}

// typedArrayResultFor builds the view a static method returns, which is the
// receiver's own construction rather than a fresh intrinsic one.
//
// It is checked as soon as it is built: a constructor that hands back something
// that is not a typed array, or one too short to hold what is coming, is a
// mistake reported before any of it is written.
func (r *Runtime) typedArrayResultFor(ctor Value, n int64) (Value, *typedArrayData, error) {
	if !isConstructor(ctor) {
		return Undefined, nil, r.throwTypeError("a typed array constructor is required")
	}
	res, err := r.construct(ctor, []Value{Float(float64(n))})
	if err != nil {
		return Undefined, nil, err
	}
	t, err := r.typedArrayOf(res, "the result")
	if err != nil {
		return Undefined, nil, err
	}
	// The values are about to be written into it.
	if err := r.requireMutable(t); err != nil {
		return Undefined, nil, err
	}
	if int64(t.count()) < n {
		return Undefined, nil, r.throwTypeError("the result is too short")
	}
	return res, t, nil
}

// compareNumeric orders two elements of a typed array.
//
// A BigInt array's elements are BigInts, which have no finite float64 form, so
// they are compared as integers rather than converted.
func compareNumeric(x, y Value) int {
	if x.isInt64Big() && y.isInt64Big() {
		return cmp.Compare(x.int64Big(), y.int64Big())
	}
	if x.IsBigInt() && y.IsBigInt() {
		return x.BigInt().Cmp(y.BigInt())
	}
	a, b := x.Number(), y.Number()
	switch {
	case a != a:
		// NaN sorts last, and two NaNs are equal for this purpose.
		if b != b {
			return 0
		}
		return 1
	case b != b:
		return -1
	case a < b:
		return -1
	case a > b:
		return 1
	case a == 0 && b == 0:
		// The two zeros are distinct here, negative before positive, which is
		// the one place a numeric sort can tell them apart.
		switch {
		case math.Signbit(a) && !math.Signbit(b):
			return -1
		case !math.Signbit(a) && math.Signbit(b):
			return 1
		}
	}
	return 0
}

// repeatTypedElement copies the encoded first element over the rest of a
// validated range. Shared and host-backed buffers use individual stores.
func repeatTypedElement[_ any](t *typedArrayData, start, end int) bool {
	st := t.storage()
	if st.shared || st.external || st.host != nil {
		return false
	}
	size := t.info().size
	data := st.bytes[t.byteOffset+start*size : t.byteOffset+end*size]
	for written := size; written < len(data); {
		written += copy(data[written:], data[:written])
	}
	return true
}

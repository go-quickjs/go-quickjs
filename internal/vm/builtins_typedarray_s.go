package vm

import (
	"bytes"
	"encoding/binary"
	"math"
	"slices"
)

// typedArrayReduce runs reduce and, reversed, reduceRight, name being the
// method's name and full its name on the prototype; a named function for
// the reason typedArrayCallback is.
func (rt *Runtime) typedArrayReduce(this Value, args []Value, reversed bool, name, full string) (Value, error) {
	t, err := rt.typedArrayOf(this, full)
	if err != nil {
		return Undefined, err
	}
	cb := arg(args, 0)
	if !rt.isCallable(cb) {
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
	ready := rt.regCallbackOf(cb, Undefined)
	if ready != nil {
		defer ready.end()
	}
	argv, direct := reduceArgs(ready, this)
	for ; k < n; k++ {
		i := k
		if reversed {
			i = n - 1 - k
		}
		el := t.getElem(i)
		if ready != nil {
			argv[0], argv[1] = acc, el
			if ready.reads > 2 {
				argv[2] = Int(i)
			}
			acc, err = ready.call(argv[:])
		} else {
			acc, err = rt.reduceDirect(cb, direct, acc, el, int64(i), this)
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
	abProto := r.newObj(r.proto.object, ClassObject)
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
		proto, err := rt.protoFromNewTargetErr(rt.arrayBufferProto)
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
		b := &arrayBufferData{bytes: make([]byte, n)}
		if max >= 0 {
			b.resizable, b.maxByteLength = true, max
		}
		return Obj(rt.newBufferOf(proto, b)), nil
	})
	r.defSpecies(ctor)

	r.defMethod(ctor, "isView", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v := arg(args, 0)
		if !v.IsObject() {
			return False, nil
		}
		c := rt.objClass(v.Object())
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
		rt.bufferChanged(this.Object(), b)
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
		rt.bufferChanged(this.Object(), b)

		nb := &arrayBufferData{bytes: out, immutable: immutable}
		if resizable {
			nb.resizable, nb.maxByteLength = true, max
		}
		return Obj(rt.newBufferOf(rt.arrayBufferProto, nb)), nil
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
		return Obj(rt.newBufferOf(rt.arrayBufferProto, &arrayBufferData{bytes: out, immutable: true})), nil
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
		if !res.IsObject() || rt.objClass(res.Object()) != ClassArrayBuffer {
			return Undefined, rt.throwTypeError("the species did not return an ArrayBuffer")
		}
		out, ok := rt.objData(res.Object()).(*arrayBufferData)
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
	if !v.IsObject() || r.objClass(v.Object()) != ClassArrayBuffer {
		return r.throwTypeError("an ArrayBuffer is required")
	}
	b, ok := r.objData(v.Object()).(*arrayBufferData)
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
	r.bufferChanged(v.Object(), b)
	return nil
}

func (r *Runtime) bufferOf(this Value, name string) (*arrayBufferData, error) {
	if !this.IsObject() || r.objClass(this.Object()) != ClassArrayBuffer {
		return nil, r.throwTypeError("%s called on an incompatible receiver", name)
	}
	b, ok := r.objData(this.Object()).(*arrayBufferData)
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
	base := r.newObj(r.proto.object, ClassObject)
	r.typedArrayProto = base
	keyOrder[struct{}](r, 0, base, "%TypedArray%")
	r.defineTypedArrayMethods(base)

	// %TypedArray% itself is abstract: it exists to hold the shared methods and
	// to be the prototype of the nine concrete constructors, never to be
	// called.
	abstract := r.newObj(r.proto.function, ClassFunction)
	r.objSetData(abstract, &funcData{
		name: nameOf("TypedArray"), length: 0, ctorKind: ctorBase, realm: r.Realm,
		native: r.watchHeld("TypedArray", func(rt *Runtime, this Value, args []Value) (Value, error) {
			return Undefined, rt.throwTypeError("TypedArray is abstract and cannot be constructed")
		}),
	})
	r.objSetOwnRaw(abstract, atomPrototype, Obj(base), 0)
	r.objSetOwnRaw(base, atomConstructor, Obj(abstract), propWritable|propConfigurable)
	r.typedArrayCtor = abstract
	r.defSpecies(abstract)
	r.initTypedArrayStatics(abstract)

	for kind := elemInt8; int(kind) < len(elemInfos); kind++ {
		info := elemInfos[kind]
		proto := r.newObj(base, ClassObject)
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
			// names, read this once.
			p, err := rt.protoFromNewTargetErr(rt.typedArrayProtos[k])
			if err != nil {
				return Undefined, err
			}
			if length >= 0 {
				o, _, err := rt.newTypedArrayChecked(p, k, length)
				if err != nil {
					return Undefined, err
				}
				return Obj(o), nil
			}
			return rt.constructTypedArray(k, p, args)
		})
		r.typedArrayCtors[kind] = ctor
		// The concrete constructors inherit the statics from %TypedArray%.
		r.objSetProto(ctor, abstract)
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
func (r *Runtime) constructTypedArray(kind elemType, proto Object, args []Value) (Value, error) {
	info := elemInfos[kind]
	first := arg(args, 0)
	switch {
	case first.IsObject() && r.objClass(first.Object()) == ClassArrayBuffer:
		// A view over an existing buffer, which aliases rather than copies.
		buf := first.Object()
		b := r.objData(buf).(*arrayBufferData)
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
			return Obj(r.newViewOf(proto, &typedArrayData{buffer: buf, kind: kind, byteOffset: int(off), tracking: true})), nil
		}
		if explicit < 0 && len(b.bytes)%info.size != 0 {
			// A view with no length of its own covers the rest of the buffer,
			// which it can only do if what is left divides into elements.
			return Undefined, r.throwRangeError(
				"the buffer length must be a multiple of %d", info.size)
		}
		// Divided where it is needed alone: up to 1.27 Go's compiler for ppc64
		// and ppc64le keeps the flags of a comparison over a division, whose
		// check for -1 sets them (golang/go#81842), and took the other way out.
		var length int
		if explicit < 0 {
			length = (len(b.bytes) - int(off)) / info.size
		} else {
			if int64(off)+explicit*int64(info.size) > int64(len(b.bytes)) {
				return Undefined, r.throwRangeError("the view extends past the end of the buffer")
			}
			length = int(explicit)
		}
		t := &typedArrayData{rt: r, buffer: buf, kind: kind, byteOffset: int(off), fixedLength: length}
		// Its storage at once, as Go's first access would fill it in, and
		// the copy native code reads (cacheView): a view only ever read, as
		// PDF.js's subarrays are, had had every read of its length leave
		// native code before Go had looked at it.
		t.fixedStorage()
		return Obj(r.newViewOf(proto, t)), nil

	case first.IsObject() && r.objClass(first.Object()) == ClassTypedArray:
		// Take the source length once, even for a view another agent
		// can grow. The new buffer is exactly that many target elements.
		src, err := r.typedArrayOf(first, "the TypedArray constructor")
		if err != nil {
			return Undefined, err
		}
		st := src.storage()
		n := src.countIn(st)
		// Its elements may be wider than the source's.
		o, t, err := r.newTypedArrayChecked(proto, kind, int64(n))
		if err != nil {
			return Undefined, err
		}
		if kind.copiesBits(src.kind) {
			// A copy of the same type must keep even a NaN's payload.
			copy(t.st.bytes, st.bytes[src.byteOffset:])
			return Obj(o), r.countMove(len(t.st.bytes))
		}
		if info.big != src.info().big {
			return Undefined, r.typedArrayContentError(kind)
		}
		return Obj(o), r.convertElems(kind, t.st.bytes, src.kind, st.bytes[src.byteOffset:][:n*src.info().size])

	case first.IsObject():
		// From an iterable when it has one, and from the array-like protocol
		// otherwise -- the same order Array.from uses.
		method, err := r.getValueProp(first, r.atoms.internSymbol(r.wellKnown.iterator))
		if err != nil {
			return Undefined, err
		}
		if method.IsNullish() {
			return r.typedFromArrayLike(proto, kind, first)
		}
		if !r.isCallable(method) {
			// Something is there to iterate with and it cannot be called, which
			// is a mistake rather than a reason to fall back to the array-like
			// protocol.
			return Undefined, r.throwTypeError("the source's Symbol.iterator is not a function")
		}
		if elems, ok := r.denseTypedSource(kind, first, method); ok {
			o, t, err := r.newTypedArrayChecked(proto, kind, int64(len(elems)))
			if err != nil {
				return Undefined, err
			}
			t.storePrimitives(elems)
			return Obj(o), nil
		}
		return r.typedFromIteration(proto, kind, first, method)

	default:
		n, err := r.toIndex(first)
		if err != nil {
			return Undefined, err
		}
		o, _, err := r.newTypedArrayChecked(proto, kind, int64(n))
		if err != nil {
			return Undefined, err
		}
		return Obj(o), nil
	}
}

// typedFromIteration is the typed array of what src's iteration by method gives.
func (r *Runtime) typedFromIteration(proto Object, kind elemType, src, method Value) (Value, error) {
	defer r.closeHeld(r.openHeld())
	items := r.newTypedSource()
	if err := r.iterateWith(src, method, items.add); err != nil {
		return Undefined, err
	}
	o, t, err := r.newTypedArrayChecked(proto, kind, items.n)
	if err != nil {
		return Undefined, err
	}
	if err := items.store(t, nil); err != nil {
		return Undefined, err
	}
	return Obj(o), nil
}

// typedFromArrayLike is the typed array of the elements of an array-like. It
// allocates from the reported length before it reads anything, which is what
// stops {length: 2**32} from being walked -- and what makes the refusal a
// RangeError rather than an exhausted machine.
func (r *Runtime) typedFromArrayLike(proto Object, kind elemType, like Value) (Value, error) {
	defer r.closeHeld(r.openHeld())
	src, err := r.viewArrayLike(like)
	if err != nil {
		return Undefined, err
	}
	o, t, err := r.newTypedArrayChecked(proto, kind, src.n)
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
	if a == 0 || method.Object() != r.arrayValuesFn || r.meter != nil || r.frameDepth >= r.maxFrames ||
		!r.intrinsicSlot(r.proto.arrayIter, r.arrayNextSlot, atomNext, r.arrayIterNextFn) {
		return nil, false
	}
	elems := r.objElems(a)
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
	if kind == typedSnapshot || r.debug != nil || r.ctxDone != nil {
		return nil, false
	}
	budget := r.interruptCounter
	left := budget
	for 2*len(elems)+2 >= left {
		// One tick for values, then two per element for next and the read.
		n := (left - 1) / 2
		if !kind.acceptsPrimitives(elems[:n]) || r.checkInterruptWithin() != nil {
			// A stop leaves the counter at zero, so the iterator's
			// first call returns the interrupt.
			return nil, false
		}
		r.fillCalls(budget)
		elems = elems[n:]
		left += interruptCheckInterval - 2*n
	}
	if !kind.acceptsPrimitives(elems) {
		return nil, false
	}
	r.fillCalls(left - 2*len(elems) - 2)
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
// The loops step the bytes left rather than index them: one check a store
// where an index takes two.
func (t *typedArrayData) storePrimitives(vals []Value) {
	t.storePrimitivesAt(0, vals)
}

// storePrimitivesAt is storePrimitives into the view from element start on.
func (t *typedArrayData) storePrimitivesAt(start int, vals []Value) {
	b := t.storage().bytes[t.byteOffset+(start<<elemShifts[t.kind]):]
	switch t.kind {
	case elemInt8, elemUint8:
		for i, v := range vals {
			b[i] = byte(toInt32Wrap(v.Number()))
		}
	case elemUint8Clamped:
		for i, v := range vals {
			b[i] = clampUint8(v.Number())
		}
	case elemInt16, elemUint16:
		for _, v := range vals {
			binary.LittleEndian.PutUint16(b, uint16(toInt32Wrap(v.Number())))
			b = b[2:]
		}
	case elemInt32, elemUint32:
		for _, v := range vals {
			binary.LittleEndian.PutUint32(b, uint32(toInt32Wrap(v.Number())))
			b = b[4:]
		}
	case elemFloat16:
		for _, v := range vals {
			binary.LittleEndian.PutUint16(b, float16bits(v.Number()))
			b = b[2:]
		}
	case elemFloat32:
		for _, v := range vals {
			binary.LittleEndian.PutUint32(b, math.Float32bits(float32(v.Number())))
			b = b[4:]
		}
	case elemFloat64:
		for _, v := range vals {
			binary.LittleEndian.PutUint64(b, math.Float64bits(v.Number()))
			b = b[8:]
		}
	case elemBigInt64, elemBigUint64:
		for _, v := range vals {
			// Unpack a short BigInt in the loop. Only a larger one
			// needs its words read.
			var bits uint64
			if v.isShortBig() {
				bits = v.shortBigLow()
			} else {
				bits = t.rt.bigLow64(v)
			}
			binary.LittleEndian.PutUint64(b, bits)
			b = b[8:]
		}
	}
}

// allocTypedArrayChecked allocates a view's buffer, refusing a length that
// could not be held. A view made by its length is bounded as a buffer is,
// at maxBufferLength bytes: the specification allows up to 2**53-1
// elements, which no machine can hold, and a request past what a buffer
// may be is refused before anything is allocated, so that a script asking
// for one gets a RangeError rather than taking the process down with it.
func (r *Runtime) newTypedArrayChecked(proto Object, kind elemType, n int64) (Object, *typedArrayData, error) {
	if n < 0 || n > maxBufferLength/int64(elemInfos[kind].size) {
		return 0, nil, r.throwRangeError("the typed array length is too large")
	}
	if err := r.reserveMemory(int(n) * elemInfos[kind].size); err != nil {
		return 0, nil, err
	}
	o, t := r.newTypedArray(proto, kind, int(n))
	return o, t, nil
}

// newTypedArray is a typed array of the prototype proto over a buffer of its
// own, of zeros.
func (r *Runtime) newTypedArray(proto Object, kind elemType, length int) (Object, *typedArrayData) {
	b := &arrayBufferData{bytes: make([]byte, length*elemInfos[kind].size)}
	// Its storage at once (constructTypedArray).
	t := &typedArrayData{rt: r, buffer: r.newBufferOf(r.arrayBufferProto, b), kind: kind, fixedLength: length, st: b, end: len(b.bytes)}
	return r.newViewOf(proto, t), t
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
		return r.countMove(end - start)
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
					if err := r.tickAt(i); err != nil {
						return err
					}
				}
				return nil
			}
			alias = start > first || end > last
		}
	}
	if alias {
		items := make([]Value, n) // gcroot: numbers or BigInts, which setElem converts with no call
		for i := range items {
			items[i] = from.getElem(i)
			if err := r.tickAt(i); err != nil {
				return err
			}
		}
		for i, v := range items {
			if err := r.setElem(t, int(offset)+i, v); err != nil {
				return err
			}
			if err := r.tickAt(i); err != nil {
				return err
			}
		}
		return nil
	}
	return r.convertElems(t.kind, dst.bytes[start:end], from.kind, src.bytes[first:last])
}

func (r *Runtime) defineTypedArrayMethods(p Object) {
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
	r.typedLengthFn = r.accessorGetter(r.objGetOwn(p, atomLength).value().accessorPair())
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
		if src.IsObject() && rt.objClass(src.Object()) == ClassTypedArray {
			// The source is looked at only now, for the same reason: coercing
			// the offset may have detached it.
			from, err := rt.typedArrayOf(src, "TypedArray.prototype.set")
			if err != nil {
				return Undefined, err
			}
			return Undefined, rt.setFromTypedArray(t, tlen, off, from)
		}

		defer rt.closeHeld(rt.openHeld())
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
				return res, rt.countMove(n)
			}
		}
		for i := 0; i < end-start && i < nt.count(); i++ {
			if err := rt.setElem(nt, i, t.getElem(start+i)); err != nil {
				return Undefined, err
			}
			if err := rt.tickAt(i); err != nil {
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
			return this, rt.countMove((end - start) * t.info().size)
		}
		for i := start + 1; i < end; i++ {
			if err := rt.setElem(t, i, v); err != nil {
				return Undefined, err
			}
			if err := rt.tickAt(i); err != nil {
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
		i, err := rt.elemIndex(t, target, from, min(length, avail), false)
		return Int(i), err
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
		avail := t.count()
		if target.IsUndefined() {
			return Bool(avail < length), nil // as what is no longer there reads
		}
		if n := target; n.IsNumber() && n.Number() != n.Number() {
			// NaN, which is the same value as itself here, of any bits.
			for i := from; i < min(length, avail); i++ {
				if rt.SameValueZero(t.getElem(i), target) {
					return True, nil
				}
				if err := rt.tickAt(i); err != nil {
					return False, err
				}
			}
			return False, nil
		}
		i, err := rt.elemIndex(t, target, from, min(length, avail), false)
		return Bool(i >= 0), err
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
		o, dst := rt.newTypedArray(rt.typedArrayProtoFor(t.kind), t.kind, length)
		for i := 0; i < length; i++ {
			el := t.getElem(i)
			if i == at {
				el = v
			}
			if err := rt.setElem(dst, i, el); err != nil {
				return Undefined, err
			}
			if err := rt.tickAt(i); err != nil {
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
				if err := rt.countMove(count * size); err != nil {
					return Undefined, err
				}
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
		i, err := rt.elemIndex(t, target, 0, from+1, true)
		return Int(i), err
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
			sep = rt.strFlatView(ss)
		}
		if !rt.joinOnce(this.Object()) {
			return Str(rt.newString("")), nil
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
			sb.WriteString(rt.strFlatView(s))
			if err := sb.check(); err != nil {
				return Undefined, err
			}
			if err := rt.tick(); err != nil {
				return Undefined, err
			}
		}
		return sb.built()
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
	if fn := r.objGetOwn(r.proto.array, atomToString); fn.ok() {
		r.objSetOwnRaw(p, atomToString, fn.value(), propWritable|propConfigurable)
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
	// comparator is sort's argument, which must be undefined or callable:
	// a mistake reported before the receiver is even looked at.
	comparator := func(rt *Runtime, args []Value) (Value, error) {
		c := arg(args, 0)
		if !c.IsUndefined() && !rt.isCallable(c) {
			return Undefined, rt.throwTypeError("the comparator is not a function")
		}
		return c, nil
	}
	// snapshot is the view's values. BigInts are held one by one, since a
	// sort of the list has some in its buffer alone at times.
	snapshot := func(rt *Runtime, t *typedArrayData) ([]Value, error) {
		vals := make([]Value, t.count())
		for i := range vals {
			vals[i] = t.getElem(i)
			if err := rt.tickAt(i); err != nil {
				return nil, err
			}
		}
		if n := len(vals); n != 0 && vals[0].IsBigInt() {
			rt.holdValues(vals)
		}
		return vals, nil
	}
	// rebuilt is a new view of the same kind holding vals.
	rebuilt := func(rt *Runtime, t *typedArrayData, vals []Value) (Value, error) {
		o, nt := rt.newTypedArray(rt.typedArrayProtoFor(t.kind), t.kind, len(vals))
		for i, el := range vals {
			if err := rt.setElem(nt, i, el); err != nil {
				return Undefined, err
			}
			if err := rt.tickAt(i); err != nil {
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
			if err := rt.tickAt(lo); err != nil {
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
		if cmp.IsUndefined() {
			// By number, where an ordinary array sorts by string: [10, 9] is
			// [9, 10] here.
			return this, rt.sortInto(t, t)
		}
		defer rt.closeHeld(rt.openHeld())
		vals, err := snapshot(rt, t)
		if err != nil {
			return Undefined, err
		}
		if err := rt.sortValues(vals, cmp); err != nil {
			return Undefined, err
		}
		// The comparator may have shrunk the buffer; what no longer fits is
		// dropped, as a write past the end of a view is.
		for i := 0; i < len(vals) && i < t.count(); i++ {
			if err := rt.setElem(t, i, vals[i]); err != nil {
				return Undefined, err
			}
			if err := rt.tickAt(i); err != nil {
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
		defer rt.closeHeld(rt.openHeld())
		vals, err := snapshot(rt, t)
		if err != nil {
			return Undefined, err
		}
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
		if cmp.IsUndefined() {
			o, nt := rt.newTypedArray(rt.typedArrayProtoFor(t.kind), t.kind, t.count())
			return Obj(o), rt.sortInto(nt, t)
		}
		defer rt.closeHeld(rt.openHeld())
		vals, err := snapshot(rt, t)
		if err != nil {
			return Undefined, err
		}
		if err := rt.sortValues(vals, cmp); err != nil {
			return Undefined, err
		}
		return rebuilt(rt, t, vals)
	})

	// The tag names the concrete type, so Object.prototype.toString reports
	// [object Uint8Array] rather than [object Object]. It is a getter on the
	// shared prototype because the nine types share it.
	tag := r.newNativeFunc("get [Symbol.toStringTag]", 0,
		func(rt *Runtime, this Value, args []Value) (Value, error) {
			if !this.IsObject() || rt.objClass(this.Object()) != ClassTypedArray {
				return Undefined, nil
			}
			t, ok := rt.objData(this.Object()).(*typedArrayData)
			if !ok {
				return Undefined, nil
			}
			return Str(rt.newString(t.info().name)), nil
		})
	r.defineAccessor(p, r.atoms.internSymbol(r.wellKnown.toStringTag), tag, 0, propConfigurable)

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
		r.objSetOwnRaw(p, r.atoms.internSymbol(r.wellKnown.iterator), values, propWritable|propConfigurable)
	}
}

// typedArrayProtoFor returns the prototype a view of the given element type
// should have.
func (r *Runtime) typedArrayProtoFor(kind elemType) Object {
	if p := r.typedArrayProtos[kind]; p != 0 {
		return p
	}
	return r.typedArrayProto
}

// initTypedArrayStatics defines from and of on %TypedArray%, which the concrete
// constructors inherit.
func (r *Runtime) initTypedArrayStatics(abstract Object) {
	r.defMethod(abstract, "of", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.typedArrayFromValues(this, args, typedSnapshot)
	})

	r.defMethod(abstract, "from", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if !rt.isConstructor(this) {
			return Undefined, rt.throwTypeError(
				"%%TypedArray%%.from requires a constructor receiver")
		}
		mapFn := arg(args, 1)
		mapped := !mapFn.IsUndefined()
		if !rt.isCallable(mapFn) && mapped {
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
		method, err := rt.getValueProp(source, rt.atoms.internSymbol(rt.wellKnown.iterator))
		if err != nil {
			return Undefined, err
		}
		if !method.IsNullish() {
			if !rt.isCallable(method) {
				return Undefined, rt.throwTypeError("Symbol.iterator is not a function")
			}
			return rt.typedArrayFromIterable(this, source, method, mapFn, thisArg, mapped)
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
			if err := rt.typedArrayPutFrom(t, i, el, mapFn, thisArg, mapped); err != nil {
				return Undefined, err
			}
			if err := rt.tick(); err != nil {
				return Undefined, err
			}
		}
		return res, nil
	})
}

// typedArrayPutFrom puts el, mapped where there is a function to map it by, at i of t,
// which %TypedArray%.from makes.
func (rt *Runtime) typedArrayPutFrom(t *typedArrayData, i int64, el, mapFn, thisArg Value, mapped bool) error {
	if mapped {
		var err error
		if el, err = rt.callDirect(mapFn, thisArg, []Value{el, Float(float64(i))}); err != nil {
			return err
		}
	}
	return rt.setElem(t, int(i), el)
}

// typedArrayFromIterable is %TypedArray%.from, called on this, of a source that is iterated
// by method.
func (rt *Runtime) typedArrayFromIterable(this, source, method, mapFn, thisArg Value, mapped bool) (Value, error) {
	defer rt.closeHeld(rt.openHeld())
	values, checked, ok := typedFromList[struct{}](rt, source, method, this.object(), mapped)
	rt.holdValues(values)
	if ok && !mapped {
		return rt.typedArrayFromValues(this, values, checked) // elems: unmapped, they go to an intrinsic constructor and need no conversion, or are a copy
	}
	items := rt.newTypedSource()
	if ok {
		items.current = values // elems: mapped, they are a copy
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
	res, t, err := rt.typedArrayResultFor(this, items.n)
	if err != nil {
		return Undefined, err
	}
	var write func(int, Value) error
	if mapped {
		write = func(i int, el Value) error { return rt.typedArrayPutFrom(t, int64(i), el, mapFn, thisArg, mapped) }
	}
	if err := items.store(t, write); err != nil {
		return Undefined, err
	}
	return res, nil
}

// typedFromList borrows the dense input only when construction and
// conversion cannot run script. The intrinsic's prototype property
// is fixed, and denseTypedSource checks every primitive against its
// element kind. Otherwise capture the list before calling user code.
// The second result is the kind the list was checked for, or
// typedSnapshot when the result still needs its elements checked.
func typedFromList[_ any](r *Runtime, src, method Value, ctor Object, mapped bool) ([]Value, elemType, bool) {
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
	if !r.isConstructor(ctor) {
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

// walkStep is how many elements a walk over a view goes over between two counts of
// them towards the next check for a host's stop, some microseconds of work.
const walkStep = 1 << 10

// tickAt is tick for a walk whose turn is at i, a loop's variable that goes up or down
// by one: it counts walkStep turns at once, as a turn is little more than a count.
func (r *Runtime) tickAt(i int) error {
	if i&(walkStep-1) == walkStep-1 {
		return r.stepWalked()
	}
	return nil
}

// stepWalked is tickAt's count, out of line so that tickAt is inlined.
//
//go:noinline
func (r *Runtime) stepWalked() error { return r.countWalk(walkStep) }

// countMove is countWalk for bytes that were moved, set or copied at once, of which a
// machine does 64 KB in the time of some thousand steps of another walk.
func (r *Runtime) countMove(bytes int) error { return r.countWalk(int64(bytes >> 4)) }

// elemPattern is what an element of kind equal to v, as indexOf compares them, has
// for its bytes once mask is put over them; or it reports that none is equal: v is
// not of the kind's type, or is a value that no element can have. The mask leaves
// out a zero's sign, as 0 and -0 are equal.
func (r *Runtime) elemPattern(kind elemType, v Value) (want, mask uint64, ok bool) {
	mask = math.MaxUint64
	if elemInfos[kind].big {
		if !v.IsBigInt() {
			return 0, 0, false
		}
		want = r.bigLow64(v)
		as := r.bigFromUint64(want)
		if kind == elemBigInt64 {
			as = r.shortBig(int64(want))
		}
		return want, mask, r.StrictEquals(as, v)
	}
	if !v.IsNumber() {
		return 0, 0, false
	}
	n := v.Number()
	switch kind {
	case elemFloat64:
		want, ok = math.Float64bits(n), n == n
	case elemFloat32:
		f := float32(n)
		want, ok = uint64(math.Float32bits(f)), float64(f) == n
	case elemFloat16:
		h := float16bits(n)
		want, ok = uint64(h), float16frombits(h) == n
	default:
		bits := 8 * elemInfos[kind].size
		lo, hi := 0.0, float64(uint64(1)<<bits-1)
		if kind == elemInt8 || kind == elemInt16 || kind == elemInt32 {
			hi = float64(uint64(1)<<(bits-1) - 1)
			lo = -hi - 1
		}
		if !(n >= lo && n <= hi) || n != math.Trunc(n) {
			return 0, 0, false
		}
		return uint64(int64(n)) & (1<<bits - 1), mask, true
	}
	if n == 0 {
		want, mask = 0, 1<<(8*elemInfos[kind].size-1)-1
	}
	return want, mask, ok
}

// elemIndex is the first index from lo to before hi, or the last where back is set, at
// which t has an element equal to target, or -1. It compares the elements as they lie:
// to make a value of each took ten times as long, and for most BigInts an allocation,
// which a search of a long view had no collection for.
func (r *Runtime) elemIndex(t *typedArrayData, target Value, lo, hi int, back bool) (int, error) {
	want, mask, ok := r.elemPattern(t.kind, target)
	if !ok {
		return -1, nil
	}
	size := elemInfos[t.kind].size
	for {
		n := min(hi-lo, walkStep)
		if n <= 0 {
			return -1, nil
		}
		from := lo
		if back {
			from = hi - n
		}
		b := t.storage().bytes[t.byteOffset+from*size:][:n*size]
		if i := elemIn(b, size, want, mask, back); i >= 0 {
			return from + i, nil
		}
		if back {
			hi = from
		} else {
			lo += n
		}
		if size == 1 {
			n >>= 4 // bytes.IndexByte's, as countMove's
		}
		if err := r.countWalk(int64(n)); err != nil {
			return -1, err
		}
	}
}

// elemIn is the index of the first element of size bytes in b, or the last, that is
// want under mask, or -1.
func elemIn(b []byte, size int, want, mask uint64, back bool) int {
	if size == 1 { // integers alone, whose mask is whole
		if back {
			return bytes.LastIndexByte(b, byte(want))
		}
		return bytes.IndexByte(b, byte(want))
	}
	i, step := 0, size
	if back {
		i, step = len(b)-size, -size
	}
	switch size {
	case 2:
		for ; uint(i) < uint(len(b)); i += step {
			if uint64(binary.LittleEndian.Uint16(b[i:]))&mask == want {
				return i >> 1
			}
		}
	case 4:
		for ; uint(i) < uint(len(b)); i += step {
			if uint64(binary.LittleEndian.Uint32(b[i:]))&mask == want {
				return i >> 2
			}
		}
	default:
		for ; uint(i) < uint(len(b)); i += step {
			if binary.LittleEndian.Uint64(b[i:])&mask == want {
				return i >> 3
			}
		}
	}
	return -1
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

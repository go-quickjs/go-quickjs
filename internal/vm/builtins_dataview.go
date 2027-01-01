package vm

import (
	"encoding/binary"
	"math"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// DataView.
//
// A DataView reads and writes a buffer at an arbitrary byte offset in either
// endianness, where a typed array is fixed to one element type, native-endian
// and naturally aligned. That is what makes it the right tool for binary
// formats: a wire protocol chooses its own layout, and rarely the one the
// machine prefers.
//
// The endianness parameter defaults to big-endian, which is the opposite of
// every typed array and of every machine this runs on, but is what the
// specification says.

// dataViewData is a DataView's state.
type dataViewData struct {
	rt         *Runtime
	buffer     Object
	byteOffset int
	// byteLength is the view's length, unless tracking is set: a view made
	// over a resizable buffer with no length of its own covers whatever the
	// buffer holds past its offset, however that changes.
	byteLength int
	tracking   bool
}

func (d *dataViewData) TracePayload(v *heap.Visitor) {
	if d != nil && d.buffer != 0 {
		v.VisitRef(heap.Ref(d.buffer))
	}
}

// outOfBounds reports whether the view no longer fits its buffer, which a
// detached buffer, or a resizable one shrunk past it, makes true.
func (d *dataViewData) outOfBounds() bool {
	b := d.storage()
	if b == nil || b.detached {
		return true
	}
	n := len(b.bytes)
	if d.byteOffset > n {
		return true
	}
	return !d.tracking && d.byteOffset+d.byteLength > n
}

// viewByteLength is the view's length as the buffer stands now.
func (d *dataViewData) viewByteLength() int {
	if d.tracking {
		return len(d.storage().bytes) - d.byteOffset
	}
	return d.byteLength
}

// requireViewInBounds refuses a view with no buffer, or not enough of one,
// under it.
func (r *Runtime) requireViewInBounds(d *dataViewData) error {
	if d.storage().detached {
		return r.throwTypeError("the underlying ArrayBuffer has been detached")
	}
	if d.outOfBounds() {
		return r.throwTypeError("the DataView is out of bounds of its ArrayBuffer")
	}
	return nil
}

func (d *dataViewData) storage() *arrayBufferData {
	b, _ := d.rt.objData(d.buffer).(*arrayBufferData)
	if b != nil && b.block != nil {
		// Another agent may have grown shared memory since it was last
		// looked at here.
		b.sharedMemory()
	}
	return b
}

// dataViewOf recovers a view from a receiver.
//
// Whether the buffer is still there is a separate question, asked later: the
// index and the value are converted first, and a conversion can detach it, so
// checking here would answer about the wrong moment -- and would report a
// detached buffer where an out-of-range index should have been reported.
func (r *Runtime) dataViewOf(this Value, name string) (*dataViewData, error) {
	if !this.IsObject() || r.objClass(this.Object()) != ClassDataView {
		return nil, r.throwTypeError("%s called on an incompatible receiver", name)
	}
	d, ok := r.objData(this.Object()).(*dataViewData)
	if !ok {
		return nil, r.throwTypeError("%s called on an uninitialized DataView", name)
	}
	return d, nil
}

// dataViewLive recovers a view and requires its buffer to still be there, which
// the size getters need.
func (r *Runtime) dataViewLive(this Value, name string) (*dataViewData, error) {
	d, err := r.dataViewOf(this, name)
	if err != nil {
		return nil, err
	}
	if err := r.requireViewInBounds(d); err != nil {
		return nil, err
	}
	return d, nil
}

// dataViewBounds recovers a view for byteLength and byteOffset, which answer
// 0, reported by false, for one out of bounds of its buffer, where V8 throws
// as the other methods do.
func (r *Runtime) dataViewBounds(this Value, name string) (*dataViewData, bool, error) {
	if r.nodeQuirks {
		d, err := r.dataViewLive(this, name)
		return d, err == nil, err
	}
	d, err := r.dataViewOf(this, name)
	if err != nil {
		return nil, false, err
	}
	return d, !d.outOfBounds(), nil
}

func (r *Runtime) initDataViewBuiltins() {
	proto := r.newObj(r.proto.object, ClassObject)

	r.newCtorWith("DataView", 1, proto, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if !rt.Constructing() {
			return Undefined, rt.throwTypeError("DataView requires new")
		}
		bufArg := arg(args, 0)
		if !bufArg.IsObject() || rt.objClass(bufArg.Object()) != ClassArrayBuffer {
			return Undefined, rt.throwTypeError("DataView requires an ArrayBuffer")
		}
		buf := bufArg.Object()
		storage := rt.objData(buf).(*arrayBufferData)
		storage.sharedMemory()

		off, err := rt.toIndex(arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		// The length argument is read before the detach check below, because
		// its ToIndex conversion may itself detach the buffer.
		length := int64(-1)
		if lv := arg(args, 2); !lv.IsUndefined() {
			n, err := rt.toIndex(lv)
			if err != nil {
				return Undefined, err
			}
			length = n
		}
		if storage.detached {
			return Undefined, rt.throwTypeError("the ArrayBuffer has been detached")
		}
		total := int64(len(storage.bytes))
		if off > total {
			return Undefined, rt.throwRangeError("the offset is outside the buffer")
		}
		// With no length of its own, a view over a resizable buffer tracks
		// the buffer's length; over a fixed one it covers the rest of it.
		explicit := length >= 0
		tracking := !explicit && storage.resizable
		if !explicit {
			length = total - off
		} else if off+length > total {
			return Undefined, rt.throwRangeError("the view extends past the end of the buffer")
		}

		// Reading the prototype can run a getter, and that getter can detach
		// the buffer the view was about to describe -- so the check is made
		// again afterwards.
		viewProto, err := rt.protoFromNewTargetErr(rt.objFn(rt.currentCallee()).capture(0).Object())
		if err != nil {
			return Undefined, err
		}
		if storage.detached {
			return Undefined, rt.throwTypeError("the ArrayBuffer has been detached")
		}
		// It can also have resized the buffer out from under the offset or
		// the length asked for.
		total = int64(len(storage.bytes))
		if off > total {
			return Undefined, rt.throwRangeError("the offset is outside the buffer")
		}
		if explicit && off+length > total {
			return Undefined, rt.throwRangeError("the view extends past the end of the buffer")
		}
		o := rt.newObj(viewProto, ClassDataView)
		rt.objSetData(o, &dataViewData{rt: rt, buffer: buf, byteOffset: int(off), byteLength: int(length), tracking: tracking})
		return Obj(o), nil
	}, Obj(proto))

	r.defGetter(proto, "buffer", func(rt *Runtime, this Value, args []Value) (Value, error) {
		// buffer is readable on a detached view, unlike everything else, since
		// it is how a script observes the detachment.
		if !this.IsObject() || rt.objClass(this.Object()) != ClassDataView {
			return Undefined, rt.throwTypeError("DataView.prototype.buffer called on an incompatible receiver")
		}
		d, ok := rt.objData(this.Object()).(*dataViewData)
		if !ok {
			return Undefined, rt.throwTypeError("DataView.prototype.buffer called on an uninitialized DataView")
		}
		return Obj(d.buffer), nil
	})

	r.defGetter(proto, "byteLength", func(rt *Runtime, this Value, args []Value) (Value, error) {
		d, ok, err := rt.dataViewBounds(this, "DataView.prototype.byteLength")
		if !ok || err != nil {
			return Int(0), err
		}
		return Int(d.viewByteLength()), nil
	})

	r.defGetter(proto, "byteOffset", func(rt *Runtime, this Value, args []Value) (Value, error) {
		d, ok, err := rt.dataViewBounds(this, "DataView.prototype.byteOffset")
		if !ok || err != nil {
			return Int(0), err
		}
		return Int(d.byteOffset), nil
	})

	dataViewLeaves[struct{}](r, proto)
}

// dataViewType describes one of the element types a DataView understands.
type dataViewType struct {
	name string
	size int
	kind elemType
	// argc is 2 for the types that take an endianness flag and 1 for the
	// single-byte ones, where the byte order cannot be observed.
	//
	// It is not the declared length: that stops at the first optional
	// parameter, so every getter reports one and every setter two.
	argc int
}

var dataViewTypes = [...]dataViewType{
	{"Int8", 1, elemInt8, 1},
	{"Uint8", 1, elemUint8, 1},
	{"Int16", 2, elemInt16, 2},
	{"Uint16", 2, elemUint16, 2},
	{"Int32", 4, elemInt32, 2},
	{"Uint32", 4, elemUint32, 2},
	{"Float16", 2, elemFloat16, 2},
	{"Float32", 4, elemFloat32, 2},
	{"Float64", 8, elemFloat64, 2},
	{"BigInt64", 8, elemBigInt64, 2},
	{"BigUint64", 8, elemBigUint64, 2},
}

// resolve turns an index argument into a byte range within the view, or an
// error if it does not fit.
//
// The index is converted before the endianness flag, and both before the
// detached check, because each conversion can run user code that detaches the
// buffer.
func (r *Runtime) resolveViewIndex(d *dataViewData, idxArg Value, size int, name string) (int, error) {
	i, err := r.toIndex(idxArg)
	if err != nil {
		return 0, err
	}
	if err := r.requireViewInBounds(d); err != nil {
		return 0, err
	}
	if i+int64(size) > int64(d.viewByteLength()) {
		return 0, r.throwRangeError("%s reads past the end of the view", name)
	}
	return d.byteOffset + int(i), nil
}

func (r *Runtime) dataViewGetter(spec dataViewType) NativeFunc {
	name := "DataView.prototype.get" + spec.name
	return func(rt *Runtime, this Value, args []Value) (Value, error) {
		d, err := rt.dataViewOf(this, name)
		if err != nil {
			return Undefined, err
		}
		little := viewEndianness(args, spec)
		off, err := rt.resolveViewIndex(d, arg(args, 0), spec.size, name)
		if err != nil {
			return Undefined, err
		}
		return rt.decodeView(d.storage().bytes[off:off+spec.size], spec.kind, little), nil
	}
}

func (r *Runtime) dataViewSetter(spec dataViewType) NativeFunc {
	name := "DataView.prototype.set" + spec.name
	return func(rt *Runtime, this Value, args []Value) (Value, error) {
		d, err := rt.dataViewOf(this, name)
		if err != nil {
			return Undefined, err
		}
		// An immutable buffer is refused before anything is converted.
		if d.storage().immutable {
			return Undefined, rt.throwTypeError("the DataView's ArrayBuffer is immutable")
		}
		// The order here is the specification's: index, then value, then
		// endianness, each of which may run user code.
		i, err := rt.toIndex(arg(args, 0))
		if err != nil {
			return Undefined, err
		}

		var (
			num float64
			big Value
		)
		v := arg(args, 1)
		if spec.kind == elemBigInt64 || spec.kind == elemBigUint64 {
			bv, err := rt.toBigIntOperandVal(v)
			if err != nil {
				return Undefined, err
			}
			big = bv
		} else {
			num, err = rt.toNumber(v)
			if err != nil {
				return Undefined, err
			}
		}

		little := false
		if spec.argc == 2 {
			little = rt.Truthy(arg(args, 2))
		}

		if err := rt.requireViewInBounds(d); err != nil {
			return Undefined, err
		}
		if i+int64(spec.size) > int64(d.viewByteLength()) {
			return Undefined, rt.throwRangeError("%s writes past the end of the view", name)
		}
		off := d.byteOffset + int(i)
		rt.encodeView(d.storage().bytes[off:off+spec.size], spec.kind, little, num, big)
		return Undefined, nil
	}
}

// viewEndianness reads the littleEndian flag, which the single-byte accessors
// do not take.
func viewEndianness(args []Value, spec dataViewType) bool {
	if spec.argc != 2 {
		return false
	}
	return arg(args, 1).Truthy()
}

// decodeView reads one value out of a byte range.
func (r *Runtime) decodeView(b []byte, kind elemType, little bool) Value {
	u := readUint(b, little)
	switch kind {
	case elemInt8:
		return Int(int(int8(u)))
	case elemUint8:
		return Int(int(uint8(u)))
	case elemInt16:
		return Int(int(int16(u)))
	case elemUint16:
		return Int(int(uint16(u)))
	case elemInt32:
		return Int(int(int32(u)))
	case elemUint32:
		return Float(float64(uint32(u)))
	case elemFloat16:
		return Float(float16frombits(uint16(u)))
	case elemFloat32:
		return Float(float64(math.Float32frombits(uint32(u))))
	case elemFloat64:
		return Float(math.Float64frombits(u))
	case elemBigInt64:
		return r.shortBig(int64(u))
	case elemBigUint64:
		return r.bigFromUint64(u)
	}
	return Undefined
}

// encodeView writes one value into a byte range.
func (r *Runtime) encodeView(b []byte, kind elemType, little bool, num float64, big Value) {
	var u uint64
	switch kind {
	case elemInt8, elemUint8:
		u = uint64(uint8(toInt32Wrap(num)))
	case elemInt16, elemUint16:
		u = uint64(uint16(toInt32Wrap(num)))
	case elemInt32, elemUint32:
		u = uint64(uint32(toInt32Wrap(num)))
	case elemFloat16:
		u = uint64(float16bits(num))
	case elemFloat32:
		u = uint64(math.Float32bits(float32(num)))
	case elemFloat64:
		u = math.Float64bits(num)
	case elemBigInt64, elemBigUint64:
		u = r.bigLow64(big)
	}
	writeUint(b, u, little)
}

// readUint assembles the bytes of a range into an integer of the range's width.
func readUint(b []byte, little bool) uint64 {
	switch len(b) {
	case 1:
		return uint64(b[0])
	case 2:
		if little {
			return uint64(binary.LittleEndian.Uint16(b))
		}
		return uint64(binary.BigEndian.Uint16(b))
	case 4:
		if little {
			return uint64(binary.LittleEndian.Uint32(b))
		}
		return uint64(binary.BigEndian.Uint32(b))
	default:
		if little {
			return binary.LittleEndian.Uint64(b)
		}
		return binary.BigEndian.Uint64(b)
	}
}

func writeUint(b []byte, u uint64, little bool) {
	switch len(b) {
	case 1:
		b[0] = byte(u)
	case 2:
		if little {
			binary.LittleEndian.PutUint16(b, uint16(u))
		} else {
			binary.BigEndian.PutUint16(b, uint16(u))
		}
	case 4:
		if little {
			binary.LittleEndian.PutUint32(b, uint32(u))
		} else {
			binary.BigEndian.PutUint32(b, uint32(u))
		}
	default:
		if little {
			binary.LittleEndian.PutUint64(b, u)
		} else {
			binary.BigEndian.PutUint64(b, u)
		}
	}
}

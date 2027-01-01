// Package vm implements the JavaScript value representation, object model and
// interpreter.
//
// Values, objects, strings and the interpreter live in one package because they
// are mutually recursive: a property holds a value, a value may be an object,
// and an accessor property calls back into the interpreter. Splitting them
// would require either an interface boundary on the hottest paths or an import
// cycle.
package vm

import (
	"math"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Kind enumerates the JavaScript language types, plus the internal
// KindUninitialized used for bindings in their temporal dead zone.
type Kind uint8

const (
	KindNumber Kind = iota
	KindUndefined
	KindNull
	KindBool
	KindString
	KindSymbol
	KindBigInt
	KindObject
	// KindUninitialized marks a let or const binding that has been allocated
	// but not yet initialized. It never escapes into user code: reading such a
	// binding raises a ReferenceError.
	KindUninitialized
)

func (k Kind) String() string {
	switch k {
	case KindNumber:
		return "number"
	case KindUndefined:
		return "undefined"
	case KindNull:
		return "null"
	case KindBool:
		return "boolean"
	case KindString:
		return "string"
	case KindSymbol:
		return "symbol"
	case KindBigInt:
		return "bigint"
	case KindObject:
		return "object"
	}
	return "uninitialized"
}

// Value is an 8-byte NaN-boxed JavaScript value matching internal/heap.Value
// bit-for-bit (docs/engine-heap-design.md, "The 8-byte value"). Zero bits
// encode +0.0. Value contains no Go pointers.
type Value uint64

var _ [8]byte = [unsafe.Sizeof(Value(0))]byte{}

// Exact tag constants shared with internal/heap.Value.
const (
	canonicalNaN  = heap.CanonicalNaNBits
	tagBase       = heap.TagBase
	tagUndefined  = heap.TagUndefined
	tagNull       = heap.TagNull
	tagBool       = heap.TagBool
	tagUninit     = heap.TagUninitialized
	tagDeletedKey = heap.TagDeletedKey
	tagHole       = heap.TagHole

	objectBits   = heap.TagObject
	stringBits   = heap.TagString
	symbolBits   = heap.TagSymbol
	heapBigBits  = heap.TagHeapBigInt
	accessorBits = heap.TagAccessor
	cellBits     = heap.TagCell

	// ShortBigInt: 50-bit signed two's complement in [-2^49, 2^49-1].
	shortBigBase = heap.ShortBigIntBase
	shortBigMask = uint64(1<<50 - 1)
	shortBigMin  = int64(-(1 << 49))
	shortBigMax  = int64((1 << 49) - 1)
)

// accessorValue boxes an accessor Ref in Value.
func accessorValue(a accessor) Value {
	return Value(accessorBits | uint64(a))
}

// templateValueID boxes a RecordTemplate ID in Value (zero Go pointers).
func templateValueID(id uint32) Value {
	return Value(heap.RecordValue(heap.RecordTemplate, id))
}

// elemsRecordValue boxes a KindRecordWord or KindExotic(*ordElems) Ref in Value.
func elemsRecordValue(ref heap.Ref) Value {
	return Value(heap.ElemsRecordValue(ref))
}

// accessorPair returns the accessor Ref stored in an accessor property value,
// or 0 if v is not an accessor value.
func (v Value) accessorPair() accessor {
	if uint32(uint64(v)>>32) == uint32(accessorBits>>32) {
		return accessor(uint32(v))
	}
	return 0
}

// templateID returns the RecordTemplate ID if v is a function constant, or 0.
func (v Value) templateID() uint32 {
	if heap.Value(v).IsRecordNumber() {
		tbl, id := heap.Value(v).Record()
		if tbl == heap.RecordTemplate {
			return id
		}
	}
	return 0
}

// tryShortBig encodes i inline as a 50-bit signed ShortBigInt when in
// [-2^49, 2^49-1].
func tryShortBig(i int64) (Value, bool) {
	if i >= shortBigMin && i <= shortBigMax {
		return Value(shortBigBase | (uint64(i) & shortBigMask)), true
	}
	return Undefined, false
}

// shortBigConst encodes a small constant known to fit in [-2^49, 2^49-1]
// (e.g. 0, 1, -1) as an inline ShortBigInt.
func shortBigConst(i int64) Value {
	return Value(shortBigBase | (uint64(i) & shortBigMask))
}

// tryShortBigMag encodes (neg, mag) inline as a 50-bit signed ShortBigInt
// when it fits in [-2^49, 2^49-1].
func tryShortBigMag(neg bool, mag uint64) (Value, bool) {
	if !neg && mag <= uint64(shortBigMax) {
		return Value(shortBigBase | mag), true
	}
	if neg && mag <= uint64(1<<49) {
		return Value(shortBigBase | ((-mag) & shortBigMask)), true
	}
	return Undefined, false
}

// shortBigLow is a short BigInt's two's complement low 64 bits.
func (v Value) shortBigLow() uint64 {
	return uint64(v.int64Big())
}

// shortBigParts is a short BigInt's sign and magnitude.
func (v Value) shortBigParts() (bool, uint64) {
	if x := v.int64Big(); x < 0 {
		return true, -uint64(x)
	} else {
		return false, uint64(x)
	}
}

// heapBig boxes a HeapBigInt Ref in Value with zero Go pointer.
func heapBig(b BigInt) Value {
	return Value(heapBigBits | uint64(b))
}

// isHeapBig reports whether the value is a BigInt on the heap.
func (v Value) isHeapBig() bool { return uint32(uint64(v)>>32) == uint32(heapBigBits>>32) }

// isShortBig reports whether the value is a 50-bit ShortBigInt held inline.
func (v Value) isShortBig() bool { return uint64(v) >= shortBigBase }

// isInt64Big reports whether the value is a ShortBigInt (every 50-bit
// ShortBigInt fits in int64).
func (v Value) isInt64Big() bool { return uint64(v) >= shortBigBase }

// int64Big returns the signed 50-bit integer value of a ShortBigInt.
func (v Value) int64Big() int64 {
	return int64(uint64(v)<<14) >> 14
}

// Pre-built constants for the values that carry no payload.
const (
	Undefined     Value = Value(tagUndefined)
	Null          Value = Value(tagNull)
	True          Value = Value(tagBool | 1)
	False         Value = Value(tagBool | 0)
	uninitialized Value = Value(tagUninit)
)

// Kind returns the value's language type.
//
// A tag is compared as the uint32 it is, here and in the functions like
// IsObject: that is one instruction on amd64 where the word shifted down takes
// two, and Go's compiler for s390x, before Go 1.28, folds an ordered comparison
// of a uint64 shifted right, which a switch makes, with a constant of 2^31 to
// 2^32 as if the constant were negative.
func (v Value) Kind() Kind {
	b := uint64(v)
	if b < tagBase {
		return KindNumber
	}
	if b >= shortBigBase {
		return KindBigInt
	}
	switch uint32(b >> 32) {
	case uint32(tagUndefined >> 32):
		return KindUndefined
	case uint32(tagNull >> 32):
		return KindNull
	case uint32(tagBool >> 32):
		return KindBool
	case uint32(tagUninit >> 32):
		return KindUninitialized
	case uint32(objectBits >> 32):
		return KindObject
	case uint32(stringBits >> 32):
		return KindString
	case uint32(symbolBits >> 32):
		return KindSymbol
	case uint32(heapBigBits >> 32):
		return KindBigInt
	}
	return KindUndefined
}

// Float returns a number value, canonicalizing any NaN to CanonicalNaNBits.
func Float(f float64) Value {
	if f != f {
		return Value(canonicalNaN)
	}
	return Value(math.Float64bits(f))
}

// Int returns a number value for an integer.
func Int(i int) Value { return Value(math.Float64bits(float64(i))) }

// Int32 returns a number value for a signed 32-bit integer.
func Int32(i int32) Value { return Value(math.Float64bits(float64(i))) }

// Uint32 returns a number value for an unsigned 32-bit integer.
func Uint32(u uint32) Value { return Value(math.Float64bits(float64(u))) }

// Bool returns true or false.
func Bool(b bool) Value {
	if b {
		return True
	}
	return False
}

// Str returns a string value.
func Str(s String) Value {
	return Value(stringBits | uint64(s))
}

// Sym returns a symbol value.
func Sym(s Symbol) Value {
	return Value(symbolBits | uint64(s))
}

// Obj returns an object value.
func Obj(o Object) Value {
	return Value(objectBits | uint64(o))
}

// ---------------------------------------------------------------------------
// Predicates
// ---------------------------------------------------------------------------

// IsNumber reports whether the value is a number, a float64.
func (v Value) IsNumber() bool {
	return uint64(v) < tagBase
}

// IsUndefined reports whether the value is undefined.
func (v Value) IsUndefined() bool { return v == Undefined }

// IsNull reports whether the value is null.
func (v Value) IsNull() bool { return v == Null }

// IsNullish reports whether the value is null or undefined.
func (v Value) IsNullish() bool {
	return v == Undefined || v == Null
}

// IsBool reports whether the value is a boolean.
func (v Value) IsBool() bool { return uint32(uint64(v)>>32) == uint32(tagBool>>32) }

// IsString reports whether the value is a string.
func (v Value) IsString() bool { return uint32(uint64(v)>>32) == uint32(stringBits>>32) }

// IsSymbol reports whether the value is a symbol.
func (v Value) IsSymbol() bool { return uint32(uint64(v)>>32) == uint32(symbolBits>>32) }

// IsBigInt reports whether the value is a BigInt.
func (v Value) IsBigInt() bool {
	return uint64(v) >= shortBigBase || uint32(uint64(v)>>32) == uint32(heapBigBits>>32)
}

// IsObject reports whether the value is an object.
func (v Value) IsObject() bool { return uint32(uint64(v)>>32) == uint32(objectBits>>32) }

// IsUninitialized reports whether the value is a binding in its temporal dead zone.
func (v Value) IsUninitialized() bool { return v == uninitialized }

// IsNaN reports whether the value is the number NaN.
func (v Value) IsNaN() bool { return uint64(v) == canonicalNaN }

// IsHeapRef reports whether v carries a 32-bit engine-heap Ref.
func (v Value) IsHeapRef() bool { return heap.Value(v).IsHeapRef() }

// ---------------------------------------------------------------------------
// Accessors
// ---------------------------------------------------------------------------

// Number returns the numeric payload.
func (v Value) Number() float64 {
	return math.Float64frombits(uint64(v))
}

// BoolValue returns the boolean payload.
func (v Value) BoolValue() bool {
	return uint64(v)&1 != 0
}

// String returns the string payload (0 if not a string).
func (v Value) String() String {
	if v.IsString() {
		return String(uint32(v))
	}
	return 0
}

// Symbol returns the symbol payload (0 if not a symbol).
func (v Value) Symbol() Symbol {
	if v.IsSymbol() {
		return Symbol(uint32(v))
	}
	return 0
}

// Object returns the object payload (0 if not an object).
func (v Value) Object() Object {
	if v.IsObject() {
		return Object(uint32(v))
	}
	return 0
}

func (v Value) object() Object         { return Object(uint32(v)) }
func (v Value) isObjPtr(o Object) bool { return v.IsObject() && Object(uint32(v)) == o }
func (v Value) stringUnsafe() String   { return String(uint32(v)) }
func (v Value) heapBigInt() BigInt     { return BigInt(uint32(v)) }
func (v Value) isImm() bool            { return !heap.Value(v).IsHeapRef() }
func (v Value) isImmKey() bool         { return !v.isHeapBig() && !v.IsString() }
func (v Value) NeedsHostRoot() bool    { return heap.Value(v).IsHeapRef() }
func (v Value) IsHeapBigInt() bool     { return v.isHeapBig() }
func (v Value) HeapValue() heap.Value  { return heap.Value(v) }
func (v Value) sameRef(w Value) bool   { return v == w }
func (v Value) sameBits(w Value) bool  { return v == w }
func (v Value) immBits() uint64        { return uint64(v) }
func (v Value) refHashBits() uint64    { return uint64(v) * 0x9e3779b97f4a7c15 }
func (v Value) isWordKind() bool       { return regWordKind(uint64(v)) }
func (v Value) rawFloat() float64      { return math.Float64frombits(uint64(v)) }
func (p *Value) setRawFloat(f float64) { *p = Value(math.Float64bits(f)) }
func (v *Value) rawInt32() int32       { return int32(uint32(*v)) }
func (v *Value) setRawInt32(i int32)   { *v = Value(uint64(int64(i))) }

func (p *Value) setNum(f float64) {
	bits := math.Float64bits(f)
	if f != f {
		bits = canonicalNaN
	}
	*p = Value(bits)
}

func (p *Value) setImm(v Value) { *p = v }

// floatEq reports whether p's value is the number x: the word of anything else
// is a NaN's, which equals nothing. It is read as a float where it lies: read
// as a word, a search of an array moves each between registers.
func (p *Value) floatEq(x float64) bool { return *(*float64)(unsafe.Pointer(p)) == x }

func (r *Runtime) isTruthFast(v Value) bool {
	return uint64(v) == trueBits || uint64(v) != falseBits && r.Truthy(v)
}

func (r *Runtime) regTruth(v Value) (t, ok bool) {
	switch b := uint64(v); {
	case b == trueBits:
		return true, true
	case b == falseBits:
		return false, true
	case uint32(b>>32) == uint32(objectBits>>32):
		return r.objFlags(Object(uint32(b)))&objHTMLDDA == 0, true
	case b < tagBase:
		f := math.Float64frombits(b)
		return f != 0 && f == f, true
	}
	return false, false
}

// ---------------------------------------------------------------------------
// Equality
// ---------------------------------------------------------------------------

// StrictEquals implements the === operator for primitive/identity values.
// For content equality of strings and HeapBigInts use Runtime.StrictEquals.
func (v Value) StrictEquals(w Value) bool {
	vk, wk := v.Kind(), w.Kind()
	if vk != wk {
		return false
	}
	switch vk {
	case KindNumber:
		return v.Number() == w.Number()
	case KindUndefined, KindNull:
		return true
	case KindBool:
		return v.BoolValue() == w.BoolValue()
	case KindString, KindSymbol, KindObject:
		return v == w
	case KindBigInt:
		return v == w
	}
	return false
}

// SameValueZero implements the equality used by Array.prototype.includes and
// the keys of Map and Set: like ===, except that NaN equals itself.
func (v Value) SameValueZero(w Value) bool {
	if v.IsNumber() && w.IsNumber() {
		vf, wf := v.Number(), w.Number()
		if vf != vf && wf != wf {
			return true
		}
		return vf == wf
	}
	return v.StrictEquals(w)
}

// SameValue implements Object.is: like SameValueZero, except that +0 and -0
// are distinguished.
func (v Value) SameValue(w Value) bool {
	if v.IsNumber() && w.IsNumber() {
		vf, wf := v.Number(), w.Number()
		if vf != vf && wf != wf {
			return true
		}
		if vf == 0 && wf == 0 {
			return math.Signbit(vf) == math.Signbit(wf)
		}
		return vf == wf
	}
	return v.StrictEquals(w)
}

// Truthy implements ToBoolean for primitive values. For values that may be
// HTMLDDA objects, callers inside the VM use Runtime.Truthy.
func (v Value) Truthy() bool {
	switch v.Kind() {
	case KindNumber:
		f := v.Number()
		return f != 0 && f == f
	case KindUndefined, KindNull:
		return false
	case KindBool:
		return v.BoolValue()
	case KindString:
		ref := uint32(v)
		return ref != 0 && ref != uint32(heap.ImmortalEmptyString())
	case KindBigInt:
		if v.isShortBig() {
			return v.int64Big() != 0
		}
		// Every HeapBigInt lies strictly outside [-2^49, 2^49-1] and is non-zero.
		return true
	case KindObject:
		return true
	}
	return true
}

// TypeOf implements typeof for primitive values. For objects (which may be
// HTMLDDA or callable), use Runtime.TypeOf.
func (v Value) TypeOf() string {
	switch v.Kind() {
	case KindNumber:
		return "number"
	case KindUndefined:
		return "undefined"
	case KindNull:
		return "object"
	case KindBool:
		return "boolean"
	case KindString:
		return "string"
	case KindSymbol:
		return "symbol"
	case KindBigInt:
		return "bigint"
	case KindObject:
		return "object"
	}
	return "undefined"
}

const (
	trueBits  = uint64(True)
	falseBits = uint64(False)
)

var typeofNames = [8]string{"undefined", "object", "boolean", "number", "string", "symbol", "bigint", "function"}

func (r *Runtime) typeofString(v Value) String {
	name := r.TypeOf(v)
	i := 0
	switch name {
	case "object":
		i = 1
	case "boolean":
		i = 2
	case "number":
		i = 3
	case "string":
		i = 4
	case "symbol":
		i = 5
	case "bigint":
		i = 6
	case "function":
		i = 7
	}
	if typeofNames[i] == name {
		return typeofOfStr[struct{}](r, i)
	}
	return r.newString(name)
}

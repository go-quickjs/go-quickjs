package heap

import (
	"math"
	"reflect"
	"testing"
)

// TestHeapValueEncoding verifies the 8-byte NaN-boxed Value bit layout:
// float64 values (including +0.0, -0.0, and NaN canonicalization), reserved
// x86 NaN detection, primitives, Int32, RecordNumber (table + 29-bit ID),
// HeapRefPrefix tags, and 50-bit signed ShortBigInt range boundaries.
func TestHeapValueEncoding(t *testing.T) {
	t.Parallel()

	// +0.0 is zero bits; -0.0 preserves sign bit; NaN canonicalizes to 0x7FF8_0000_0000_0000.
	if v := FloatValue(0); uint64(v) != 0 || !v.IsNumber() {
		t.Fatalf("FloatValue(+0) = %#x, IsNumber=%v", v, v.IsNumber())
	}
	negZero := FloatValue(math.Copysign(0, -1))
	if !negZero.IsNumber() || !math.Signbit(negZero.Float64()) {
		t.Fatalf("FloatValue(-0) lost sign bit: %#x", negZero)
	}
	if v := FloatValue(math.NaN()); uint64(v) != CanonicalNaNBits || !v.IsNumber() {
		t.Fatalf("FloatValue(NaN) = %#x, want %#x", v, CanonicalNaNBits)
	}
	// Negative quiet NaN 0xFFF8_0000_0000_0000 must canonicalize away from TagBase.
	x86NaN := math.Float64frombits(TagBase)
	if v := FloatValue(x86NaN); uint64(v) != CanonicalNaNBits || v.IsReservedNaN() {
		t.Fatalf("FloatValue(x86NaN) = %#x, want canonical %#x", v, CanonicalNaNBits)
	}
	if !Value(TagBase).IsReservedNaN() {
		t.Fatal("TagBase not recognized as reserved NaN")
	}

	// An integer is a float like any other.
	for _, x := range []float64{math.MinInt32, -1, 0, 1, 42, math.MaxInt32} {
		if v := FloatValue(x); !v.IsNumber() || v.IsHeapRef() || v.Float64() != x {
			t.Fatalf("FloatValue(%v) = %#x, read as %v", x, v, v.Float64())
		}
	}

	// Each kind is made, and a word of no kind is found: the reserved NaN,
	// and an integer with a tag of its own, which no reader of a number
	// would know.
	for _, v := range []Value{FloatValue(1), Undefined, Null, True, RecordValue(RecordShape, 1), ObjectValue(64), Value(ShortBigIntBase)} {
		if !v.isMade() {
			t.Errorf("%#x is taken for no value", uint64(v))
		}
	}
	for _, w := range []uint64{TagBase, TagBase | 5<<32 | 7, VirtualWordPrefix << 48} {
		if v := Value(w); v.isMade() || v.IsNumber() {
			t.Errorf("%#x is taken for a value", w)
		}
	}

	// RecordValue round-trip across all tables and max 29-bit ID.
	for _, tbl := range []RecordTable{RecordShape, RecordTemplate, RecordRealm, RecordModule, RecordCode} {
		for _, id := range []uint32{0, 1, 12345, (1 << 29) - 1} {
			v := RecordValue(tbl, id)
			if !v.IsRecordNumber() || v.IsHeapRef() {
				t.Fatalf("RecordValue(%d, %d) bad classification: %#x", tbl, id, v)
			}
			gotTbl, gotID := v.Record()
			if gotTbl != tbl || gotID != id {
				t.Fatalf("RecordValue(%d, %d) decoded (%d, %d)", tbl, id, gotTbl, gotID)
			}
		}
	}

	// HeapRefPrefix tags classify uniformly as IsHeapRef().
	for _, tag := range []uint64{TagObject, TagString, TagSymbol, TagHeapBigInt, TagAccessor, TagCell, TagElemsRecordSlot, TagWasmRef} {
		v := RefValue(tag, 0x12345678)
		if !v.IsHeapRef() || v.IsNumber() || v.Ref() != 0x12345678 {
			t.Fatalf("RefValue(%#x) mismatch: %#x ref=%#x", tag, v, v.Ref())
		}
	}

	// 50-bit signed ShortBigInt range: [-2^49, 2^49-1].
	const (
		minShort = -(int64(1) << 49)
		maxShort = (int64(1) << 49) - 1
	)
	for _, x := range []int64{minShort, minShort + 1, -1, 0, 1, maxShort - 1, maxShort} {
		v, ok := ShortBigIntValue(x)
		if !ok || !v.IsShortBigInt() || v.IsHeapRef() || v.ShortBigInt() != x {
			t.Fatalf("ShortBigIntValue(%d): ok=%v v=%#x got=%d", x, ok, v, v.ShortBigInt())
		}
	}
	if _, ok := ShortBigIntValue(minShort - 1); ok {
		t.Fatal("ShortBigIntValue accepted minShort-1")
	}
	if _, ok := ShortBigIntValue(maxShort + 1); ok {
		t.Fatal("ShortBigIntValue accepted maxShort+1")
	}
}

// TestHeapLayoutsPointerFree statically verifies via reflect that every object
// and block header struct stored inside OS-mapped engine-heap memory contains
// zero Go pointer fields, ensuring Go's garbage collector never needs to scan
// engine-heap memory and no Go pointer can hide inside the cage.
func TestHeapLayoutsPointerFree(t *testing.T) {
	t.Parallel()

	types := []reflect.Type{
		reflect.TypeOf(Header{}),
		reflect.TypeOf(ValueArrayHeader{}),
		reflect.TypeOf(RawArrayHeader{}),
		reflect.TypeOf(ObjectHeader{}),
		reflect.TypeOf(ArrayHeader{}),
		reflect.TypeOf(ExoticHeader{}),
		reflect.TypeOf(FunctionHeader{}),
		reflect.TypeOf(CellHeader{}),
		reflect.TypeOf(StringHeader{}),
		reflect.TypeOf(ConsStringObj{}),
		reflect.TypeOf(ExternStringObj{}),
		reflect.TypeOf(AccessorObj{}),
		reflect.TypeOf(blockHeader{}),
	}

	var hasGoPointer func(rt reflect.Type) bool
	hasGoPointer = func(rt reflect.Type) bool {
		switch rt.Kind() {
		case reflect.Pointer, reflect.UnsafePointer, reflect.Slice, reflect.Map,
			reflect.Chan, reflect.Interface, reflect.String:
			return true
		case reflect.Func:
			// [0]func() is a zero-size non-comparable marker, not a runtime pointer.
			return rt.Size() > 0
		case reflect.Array:
			if rt.Len() == 0 {
				return false
			}
			return hasGoPointer(rt.Elem())
		case reflect.Struct:
			for i := 0; i < rt.NumField(); i++ {
				if hasGoPointer(rt.Field(i).Type) {
					return true
				}
			}
			return false
		default:
			return false
		}
	}

	for _, rt := range types {
		if hasGoPointer(rt) {
			t.Errorf("heap layout type %s contains a Go pointer field", rt.Name())
		}
	}
}

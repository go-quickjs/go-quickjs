package heap

import "unsafe"

// Ref is a 32-bit compressed engine-heap reference.
// On 64-bit targets it is (addr - heapBase) >> 3 (32 GiB span).
// On 32-bit targets it is the raw 32-bit address (heapBase == 0).
// Ref(0) is always null.
type Ref uint32

const RefNull Ref = 0

// Value is an 8-byte NaN-boxed JavaScript value (docs/engine-heap-design.md,
// "The 8-byte value"). Zero bits encode +0.0.
type Value uint64

const (
	// CanonicalNaNBits is the sole IEEE-754 NaN bit pattern stored in a Value.
	CanonicalNaNBits uint64 = 0x7FF8_0000_0000_0000

	// TagBase begins the negative quiet NaN range used for non-float values.
	// 0xFFF8_0000_0000_0000 itself is reserved to trap uncanonicalized x86 NaNs.
	TagBase uint64 = 0xFFF8_0000_0000_0000

	TagUndefined     uint64 = 0xFFF8_0001_0000_0000
	TagNull          uint64 = 0xFFF8_0002_0000_0000
	TagBool          uint64 = 0xFFF8_0003_0000_0000
	TagUninitialized uint64 = 0xFFF8_0004_0000_0000
	TagDeletedKey    uint64 = 0xFFF8_0006_0000_0000
	TagRecordNumber  uint64 = 0xFFF8_0007_0000_0000
	TagHole          uint64 = 0xFFF8_0008_0000_0000

	// HeapRefPrefix identifies every heap reference in one shift+compare:
	// v >> 48 == HeapRefPrefix.
	HeapRefPrefix uint64 = 0xFFF9

	TagObject          uint64 = 0xFFF9_0100_0000_0000
	TagString          uint64 = 0xFFF9_0200_0000_0000
	TagSymbol          uint64 = 0xFFF9_0300_0000_0000
	TagHeapBigInt      uint64 = 0xFFF9_0400_0000_0000
	TagAccessor        uint64 = 0xFFF9_0500_0000_0000
	TagCell            uint64 = 0xFFF9_0600_0000_0000
	TagElemsRecordSlot uint64 = 0xFFF9_0800_0000_0000
	TagWasmRef         uint64 = 0xFFF9_0900_0000_0000

	// VirtualWordPrefix marks unmade objects in exit descriptions only;
	// never valid in a slot scanned by the collector.
	VirtualWordPrefix uint64 = 0xFFFA

	// ShortBigIntBase begins 50-bit signed two's-complement BigInts: [-2^49, 2^49-1].
	ShortBigIntBase uint64 = 0xFFFC_0000_0000_0000
	shortBigMask    uint64 = (1 << 50) - 1
	shortBigMin     int64  = -(1 << 49)
	shortBigMax     int64  = (1 << 49) - 1
)

const (
	Undefined     Value = Value(TagUndefined)
	Null          Value = Value(TagNull)
	False         Value = Value(TagBool | 0)
	True          Value = Value(TagBool | 1)
	Uninitialized Value = Value(TagUninitialized)
	DeletedKey    Value = Value(TagDeletedKey)
	Hole          Value = Value(TagHole)
)

// RecordTable identifies which record table a RecordNumber names (3 bits).
type RecordTable uint8

const (
	RecordShape RecordTable = iota
	RecordTemplate
	RecordRealm
	RecordModule
	RecordCode
)

// RecordValue boxes a (table, id) record number (3 bits table, 29 bits id, of
// which no table gives more: lastRecord).
func RecordValue(table RecordTable, id uint32) Value {
	return Value(TagRecordNumber | uint64(table&7)<<29 | uint64(id&lastRecord))
}

// RefValue boxes a heap Ref with one of the Tag* heap reference tags.
func RefValue(tag uint64, ref Ref) Value {
	return Value(tag | uint64(ref))
}

func ObjectValue(ref Ref) Value      { return RefValue(TagObject, ref) }
func SymbolValue(ref Ref) Value      { return RefValue(TagSymbol, ref) }
func HeapBigIntValue(ref Ref) Value  { return RefValue(TagHeapBigInt, ref) }
func AccessorValue(ref Ref) Value    { return RefValue(TagAccessor, ref) }
func ElemsRecordValue(ref Ref) Value { return RefValue(TagElemsRecordSlot, ref) }

func (v Value) IsNumber() bool { return uint64(v) < TagBase }

// numbersLeast is how many values are to be left for numbersFrom to be worth asking:
// an object's few would cost more so.
const numbersLeast = 16

// numbersFrom is how many of the n values at p a collection passes over, being
// numbers: fours of them from p on. It is asked where one was found, since numbers
// come in runs, a long array's most of all.
func numbersFrom(p unsafe.Pointer, n int) int {
	i := 0
	for ; i+4 <= n; i += 4 {
		if q := (*[4]uint64)(unsafe.Add(p, i*ValueSize)); q[0] >= TagBase || q[1] >= TagBase || q[2] >= TagBase || q[3] >= TagBase {
			break
		}
	}
	return i
}

// A tag is compared as the 32 bits it is: a switch over uint64(v)>>32 goes
// wrong on s390x, where Go's compiler, before Go 1.28, folds an ordered
// comparison of a uint64 shifted right with a constant of 2^31 to 2^32 as if
// the constant were negative.

func (v Value) IsHeapRef() bool      { return uint64(v)>>48 == HeapRefPrefix }
func (v Value) IsObject() bool       { return uint32(uint64(v)>>32) == uint32(TagObject>>32) }
func (v Value) IsString() bool       { return uint32(uint64(v)>>32) == uint32(TagString>>32) }
func (v Value) IsSymbol() bool       { return uint32(uint64(v)>>32) == uint32(TagSymbol>>32) }
func (v Value) IsHeapBigInt() bool   { return uint32(uint64(v)>>32) == uint32(TagHeapBigInt>>32) }
func (v Value) IsRecordNumber() bool { return uint32(uint64(v)>>32) == uint32(TagRecordNumber>>32) }
func (v Value) IsShortBigInt() bool  { return uint64(v) >= ShortBigIntBase }
func (v Value) IsVirtualWord() bool  { return uint64(v)>>48 == VirtualWordPrefix }

// isMade reports whether v is of a kind that is made, one of those
// docs/engine-heap-design.md lists. Nothing asks but the heap's check of
// itself: a word of another is taken for undefined, or for no number.
func (v Value) isMade() bool {
	if v.IsNumber() || v.IsShortBigInt() {
		return true
	}
	switch uint64(v) >> 32 << 32 {
	case TagUndefined, TagNull, TagBool, TagUninitialized, TagDeletedKey, TagRecordNumber, TagHole,
		TagObject, TagString, TagSymbol, TagHeapBigInt, TagAccessor, TagCell, TagElemsRecordSlot, TagWasmRef:
		return true
	}
	return false
}

func (v Value) Ref() Ref { return Ref(uint32(v)) }

func (v Value) ShortBigInt() int64 {
	// Sign-extend bit 49.
	return int64(uint64(v)<<14) >> 14
}

func (v Value) Record() (RecordTable, uint32) {
	low := uint32(v)
	return RecordTable(low >> 29), low & lastRecord
}

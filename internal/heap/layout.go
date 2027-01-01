package heap

import (
	"math"
	"unsafe"
)

// Kind identifies an engine-heap object's layout and class.
// Kinds 0..63 are JS objects (with their class); 64+ are internal heap objects.
type Kind uint8

const (
	KindObject Kind = iota
	KindArray
	KindFunction
	KindExotic // Map, Date, RegExp, Promise, generator, arguments, ordinary w/ objHasExt, etc.
)

// KindTyped is the exotic kind of a typed array, which has a View behind its
// header.
const KindTyped Kind = 25

const (
	KindValueArray Kind = 64 + iota
	KindPropStore
	KindEphemeronTable
	KindRawArray
	KindCell
	_
	KindRecordWord
	KindHeapBigInt
	KindAccessor
	KindSymbol
	KindFlatASCIIString
	KindFlatUTF8String
	KindConsString
	KindThinString
	KindExternString
	KindSliceString
	_
	KindPrefixString
)

// GCFlags is byte 1 of every object header.
const (
	ColorMask     uint8 = 0x03
	ColorYoung    uint8 = 0x00
	ColorOldA     uint8 = 0x01
	ColorOldB     uint8 = 0x02
	ColorImmortal uint8 = 0x03

	FlagLogged    uint8 = 1 << 2
	FlagHasExtern uint8 = 1 << 4
	FlagLargeObj  uint8 = 1 << 5
	FlagCarded    uint8 = 1 << 6
	FlagShared    uint8 = 1 << 7
)

// Object flags stored in ObjectHeader.ObjFlags (matching vm.objFlags subset).
const (
	ObjFlagHasExt      uint16 = 1 << 4
	ObjFlagSharedElems uint16 = 1 << 7
	// ObjFlagInlineProps says that the object's values lie in it. Compiled code asks it
	// together with FlagLogged, in one load, so that it never stands where they do not
	// (SetObjectPropStore).
	ObjFlagInlineProps uint16 = 1 << 12
)

// Function flags stored in FunctionHeader.FuncFlags.
const (
	FuncFlagArrow uint32 = 1 << 0
	// FuncFlagValues says that Extra16 counts Values, which lie after the header
	// in place of captures' references: what a function of Go's was made with.
	FuncFlagValues uint32 = 1 << 1
	// FuncFlagMany says that Extra16 counts the captures by the 1024, the last
	// ones of which may be none: a function may have more than it can count.
	FuncFlagMany uint32 = 1 << 2
)

// Cell state flags stored in CellHeader.State.
const (
	CellOpen uint16 = 1 << 0
)

// Header is the 8-byte common header at offset 0 of every heap object.
type Header struct {
	_     [0]func()
	Kind  Kind
	Flags uint8
	Aux16 uint16
	Aux32 uint32
}

func (h *Header) Color() uint8    { return h.Flags & ColorMask }
func (h *Header) IsLogged() bool  { return h.Flags&FlagLogged != 0 }
func (h *Header) HasExtern() bool { return h.Flags&FlagHasExtern != 0 }
func (h *Header) IsLarge() bool   { return h.Flags&FlagLargeObj != 0 }
func (h *Header) IsCarded() bool  { return h.Flags&FlagCarded != 0 }
func (h *Header) IsShared() bool  { return h.Flags&FlagShared != 0 }

const (
	HeaderSize        = 8
	ValueArrayHdrSize = 16
	RawArrayHdrSize   = 16
	ObjectHdrSize     = 16
	ArrayHdrSize      = 32
	ExoticHdrSize     = 32
	FunctionHdrSize   = 48
	CellSize          = 16
	StringHdrSize     = 16

	CardShift          = 6   // 64 Value slots per card bit
	CardSlots          = 64  // 1 << CardShift
	CardThreshold      = 512 // allocCap > 512 => carded
	MaxImmixObjSize    = 8192
	MaxValueArrayCap32 = (MaxAllocSize32 - ValueArrayHdrSize) * 512 / (512*ValueSize + 1) // MaxAllocSize32 with its cards: 134,184,965
	MaxValueArrayCap64 = (1 << 29) - 4                                                    // < 4.3 GiB
	MaxValueArrayCap   = is64Bit*MaxValueArrayCap64 + (1-is64Bit)*MaxValueArrayCap32
	RecordWordHdrSize  = 16 // 8 B Header + 8 B bitmask
	AccessorSize       = 16 // 8 B Header + 2 x Ref (getter, setter)
	SymbolSize         = 16 // 8 B Header + Atom uint32 + Pad uint32
	HeapBigIntHdrSize  = 16 // 8 B Header + sign/len + words
	FlatUTF8DataOffset = 24
	ConsStringSize     = 24
	ExternStringSize   = 32
	SliceStringSize    = 32
	ValueSize          = 8
	CaptureRefSize     = 4
	MaxAllocSize32     = (1 << 30)
	MaxAllocSize64     = uint64(30) << 30 // below 32 GiB cage
	MaxAllocSize       = is64Bit*MaxAllocSize64 + (1-is64Bit)*MaxAllocSize32
)

// ValueArrayHeader is the 16-byte header of ValueArray, PropStore, and EphemeronTable.
type ValueArrayHeader struct {
	Header
	AllocCap uint32
	InitLen  uint32
}

// ValueArraySize is the single checked 64-bit size calculation for ValueArray,
// PropStore, and EphemeronTable used by allocation, LOS routing, line marking,
// and accounting.
func ValueArraySize(allocCap uint32) (allocSize uint64, carded bool, ok bool) {
	if uint64(allocCap) > uint64(MaxValueArrayCap) {
		return 0, false, false
	}
	carded = allocCap > CardThreshold
	var cardBytes uint64
	if carded {
		cardBytes = (uint64(allocCap) + 511) / 512
	}
	raw := uint64(ValueArrayHdrSize) + uint64(allocCap)*ValueSize + cardBytes
	allocSize = alignUp64(raw, 8)
	if allocSize > MaxAllocSize || allocSize > uint64(math.MaxInt) {
		return 0, false, false
	}
	return allocSize, carded, true
}

// RawArrayHeader is the 16-byte header of a noscan byte/uint16/int32 array.
type RawArrayHeader struct {
	Header
	ByteCap uint32
	ByteLen uint32
}

func RawArraySize(byteCap uint32) (uint64, bool) {
	allocSize := alignUp64(uint64(RawArrayHdrSize)+uint64(byteCap), 8)
	if allocSize > MaxAllocSize || allocSize > uint64(math.MaxInt) {
		return 0, false
	}
	return allocSize, true
}

// IsExoticKind reports whether k uses the 32-byte ExoticHeader layout (3..63).
func (k Kind) IsExoticKind() bool { return k >= KindExotic && k < 64 }

// ObjectHeader is the 16-byte header of an ordinary Object.
// Aux16 (+2) holds vm.objFlags across all JS object kinds (0..63), including
// KindFunction. Extra16 (+14) holds capture count on KindFunction, and on
// KindObject the room of the VM's record of its index keys (ObjRecordRoom).
type ObjectHeader struct {
	Header
	Vals      Ref
	InlineCap uint8
	Valn      uint8
	Extra16   uint16
}

// ArrayHeader is the 32-byte header of an Array.
type ArrayHeader struct {
	ObjectHeader
	Elems     Ref
	Length    uint32
	ArrayLen  uint32
	DensifyAt uint32
}

// ExoticHeader is the 32-byte header of an exotic object or ordinary object with ObjFlagHasExt.
type ExoticHeader struct {
	ObjectHeader
	Elems  Ref
	Length uint32
	Extern uint64 // the address of its payload's ExternSlot, or 0 (setExtern)
}

// View is what native code reads a typed array's elements by, behind the
// object's header (TypedView), so that it reads nothing of the payload, which
// is three loads away, each waiting for the one before. The payload's owner
// writes it, whole, from what the payload says, which keeps the bytes at Data
// alive: nothing here does.
type View struct {
	Data   uintptr // the address of the first element, or 0 where Length is 0
	Length int
	Epoch  uint64 // what the rest is as of; of another epoch it is not read
	Kind   uint8  // of the elements
	// Native code reads Kind and ReadOnly as one 16-bit word, the kind's alone
	// where it may store.
	ReadOnly bool
	NoLength bool // Length is no answer to a read of the length
}

// ViewSize is the room a View has, on any machine.
const ViewSize = 32

// TypedView is the View of the typed array ref.
func (h *Heap) TypedView(ref Ref) *View {
	return (*View)(unsafe.Add(h.cage.ptrAt(ref), ExoticHdrSize))
}

// exoticTail is the bytes an exotic object of kind k has behind its header.
func exoticTail(k Kind) uintptr {
	if k == KindTyped {
		return ViewSize
	}
	return 0
}

// FunctionHeader is the 48-byte header of a Function object. Its payload is its
// own, which FlagHasExtern says, or its template's, which all the functions
// share that the template has made and nothing has given what the others have
// not (Heap.ShareExtern): the function keeps the template, whose record's
// number it has.
type FunctionHeader struct {
	ObjectHeader
	Elems     Ref
	Length    uint32
	Extern    uint64 // the address of its payload's ExternSlot, or 0 (setExtern)
	Template  uint32
	FuncFlags uint32
	pad       uint32 // 0
	Realm     uint32
}

// CellHeader is the 16-byte captured-variable cell.
type CellHeader struct {
	Header
	Value Value
}

// StringHeader is the 16-byte common header of all string kinds.
type StringHeader struct {
	Header
	Length  uint32
	ByteLen uint32
}

// ConsStringObj is the 24-byte rope / thin string.
type ConsStringObj struct {
	StringHeader
	Left  Ref
	Right Ref
}

// ExternStringObj is the 32-byte Go-backed external string.
type ExternStringObj struct {
	StringHeader
	DataPtr uint64
	Extern  uint32
	Units16 Ref
}

// SliceStringObj is the 32-byte slice over a flat or external string.
// Parent is never another SliceString; slicing a slice unwraps to its root.
type SliceStringObj struct {
	StringHeader
	Parent     Ref
	Units16    Ref
	ByteOffset uint32
	UnitOffset uint32
}

// AccessorObj is the 16-byte getter/setter pair.
type AccessorObj struct {
	Header
	Getter Ref
	Setter Ref
}

// SymbolObj is the 16-byte Symbol object.
// Aux16 holds symbol flags (SymFlagHasDesc, SymFlagRegistered).
type SymbolObj struct {
	Header
	Atom uint32
	Desc Ref
}

const (
	SymFlagHasDesc    uint16 = 1 << 0
	SymFlagRegistered uint16 = 1 << 1
)

// RecordWordObj is the 16-byte header of an ordinary object's indexed-key record,
// followed by Aux16 8-byte Value slots.
type RecordWordObj struct {
	Header
	Mask uint64
}

// Vals is rw's slots, all it has room for.
func (rw *RecordWordObj) Vals() []Value {
	return unsafe.Slice((*Value)(unsafe.Add(unsafe.Pointer(rw), RecordWordHdrSize)), rw.Aux16)
}

// Val is the value at i of the record, which has as many (Vals).
func (rw *RecordWordObj) Val(i int) Value {
	return *(*Value)(unsafe.Add(unsafe.Pointer(rw), RecordWordHdrSize+uintptr(i)*ValueSize))
}

// HeapBigIntObj is the 16-byte header of a heap-allocated BigInt (outside the
// 50-bit ShortBigInt range), followed by Aux32 64-bit magnitude limbs.
// Aux16 bit 0 is 1 for negative.
type HeapBigIntObj struct {
	Header
	Pad uint64
}

// The bits of a HeapBigIntObj's Aux16: below zero, and held by nothing but
// what it was made for (SetHeapBigIntSole).
const (
	BigNeg  = 1
	BigSole = 2
)

// Words is where b's words lie.
func (b *HeapBigIntObj) Words() unsafe.Pointer {
	return unsafe.Add(unsafe.Pointer(b), HeapBigIntHdrSize)
}

// FunctionCaptures is how many captures a function has room for, of the given
// funcFlags and capture count (FuncFlagMany).
func FunctionCaptures(funcFlags uint32, captures uint16) int {
	switch {
	case funcFlags&FuncFlagValues != 0:
		return 0
	case funcFlags&FuncFlagMany != 0:
		return int(captures) * funcManyCaptures
	}
	return int(captures)
}

// FunctionValues is how many Values a function has at the end of its captures'
// region, of the given funcFlags and capture count: the this of an arrow, or
// what a function of Go's was made with (FuncFlagValues).
func FunctionValues(funcFlags uint32, captures uint16) int {
	switch {
	case funcFlags&FuncFlagValues != 0:
		return int(captures)
	case funcFlags&FuncFlagArrow != 0:
		return 1
	}
	return 0
}

const funcManyCaptures = 1024

// FunctionCaptureCount is the flags and the capture count of a function of n
// captures (FunctionCaptures).
func FunctionCaptureCount(n int) (funcFlags uint32, captures uint16) {
	if n <= math.MaxUint16 {
		return 0, uint16(n)
	}
	return FuncFlagMany, uint16((n + funcManyCaptures - 1) / funcManyCaptures)
}

// ArrowThisAt is where in an arrow of n captures the this it captured lies.
func ArrowThisAt(n int) uint32 {
	flags, count := FunctionCaptureCount(n)
	return uint32(FunctionHdrSize + FunctionCaptureBytes(flags|FuncFlagArrow, count) - ValueSize)
}

// FunctionCaptureBytes returns the 8-byte-aligned size of the captures region
// immediately following FunctionHeader for the given funcFlags and capture count.
func FunctionCaptureBytes(funcFlags uint32, captures uint16) uint64 {
	n := alignUp64(uint64(FunctionCaptures(funcFlags, captures))*CaptureRefSize, 8)
	return n + uint64(FunctionValues(funcFlags, captures))*ValueSize
}

func ObjectAllocSize(inlineCap uint8) uint64 {
	return alignUp64(uint64(ObjectHdrSize)+uint64(inlineCap)*ValueSize, 8)
}

func ArrayAllocSize(inlineCap uint8) uint64 {
	return alignUp64(uint64(ArrayHdrSize)+uint64(inlineCap)*ValueSize, 8)
}

func ExoticAllocSize(inlineCap uint8) uint64 {
	return alignUp64(uint64(ExoticHdrSize)+uint64(inlineCap)*ValueSize, 8)
}

// Verify struct sizes at compile time.
var (
	_ [HeaderSize]byte        = [unsafe.Sizeof(Header{})]byte{}
	_ [ValueArrayHdrSize]byte = [unsafe.Sizeof(ValueArrayHeader{})]byte{}
	_ [RawArrayHdrSize]byte   = [unsafe.Sizeof(RawArrayHeader{})]byte{}
	_ [ObjectHdrSize]byte     = [unsafe.Sizeof(ObjectHeader{})]byte{}
	_ [ArrayHdrSize]byte      = [unsafe.Sizeof(ArrayHeader{})]byte{}
	_ [ExoticHdrSize]byte     = [unsafe.Sizeof(ExoticHeader{})]byte{}
	_ [ViewSize - unsafe.Sizeof(View{})]byte
	_ [FunctionHdrSize]byte   = [unsafe.Sizeof(FunctionHeader{})]byte{}
	_ [CellSize]byte          = [unsafe.Sizeof(CellHeader{})]byte{}
	_ [StringHdrSize]byte     = [unsafe.Sizeof(StringHeader{})]byte{}
	_ [ConsStringSize]byte    = [unsafe.Sizeof(ConsStringObj{})]byte{}
	_ [ExternStringSize]byte  = [unsafe.Sizeof(ExternStringObj{})]byte{}
	_ [SliceStringSize]byte   = [unsafe.Sizeof(SliceStringObj{})]byte{}
	_ [AccessorSize]byte      = [unsafe.Sizeof(AccessorObj{})]byte{}
	_ [SymbolSize]byte        = [unsafe.Sizeof(SymbolObj{})]byte{}
	_ [RecordWordHdrSize]byte = [unsafe.Sizeof(RecordWordObj{})]byte{}
	_ [HeapBigIntHdrSize]byte = [unsafe.Sizeof(HeapBigIntObj{})]byte{}
)

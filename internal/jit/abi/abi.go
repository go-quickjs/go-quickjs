// Package abi fixes the contract between the JIT's generated code
// (internal/jit/mir) and the Go that runs it (the VM, through internal/jit):
// the context block native code is handed, and the value encoding the VM
// uses, which the JIT is given as data rather than by importing the VM.
// See internal/jit/README.md.
package abi

import (
	"math"
	"strconv"
	"unsafe"
)

// MaxRecords bounds the records of an exit that writes the frame itself,
// one per slot at most: the room the context has for them. A function of
// more slots is compiled where each such exit needs no more (mir's
// recordRoom); an exit described (ExitDescriptor) lists none, and a native
// call's past them are in memory of their own (LongRecords). Inlining,
// native loops of Array.prototype's methods and escape analysis keep
// every slot's number below it, and so take no part in such a function.
// 256 slots of what the functions themselves have, and as much again as the
// frame records take: every call window has its record's four registers
// (bytecode.RFrameRecRegs) below it, which inlined callee after callee
// carries, and which are room, not more code to compile. Without the 128 a
// chain of small callees is inlined a third less deep.
const MaxRecords = 384

// RecordRoom is how many slots a native level's frame has past what its
// code's values take -- its registers, scratch slots, loops' slots, homes
// and the inlined frames native calls are made from -- and its header, for
// its native calls' frame records: the frame's last four (the interpreter's
// RFrameRecRegs: continuation, caller's closure, call and caller's
// window), its callee's window past them, as the interpreter's record lies
// in its caller's register file below the window.
const RecordRoom = 4

// CallMarker is the call marker a code lays just before each native call's
// continuation and lazy prefix (abi.CallState's Cont, Lazy): the code's id,
// the VM's (Context's Code), and the call's index among the code's states
// (mir's Code.Calls), which Go reads at a frame record's continuation less
// CallMarkerSize to find the call's state with no search. Never run: a
// native call is a jump, and its callee returns to the continuation by
// another.
func CallMarker(code, index uint32) uint64 { return uint64(code) | uint64(index)<<32 }

// CallMarkerLinked marks, in a call marker's index (CallMarker), a
// continuation whose marker the call's description as the VM's linkIn
// reads it precedes (CallLinkSize bytes before the marker: the address of
// a GoCallState, the one the call passes linkIn): what a call in tail
// position of the call's callee reads to make its call natively in the
// callee's place (Encoding's LinkTailRoutine). A call marker of a lazy
// prefix never has it.
const CallMarkerLinked = 1 << 31

// CallMarkerOf is the code's id and the call's index of marker m.
func CallMarkerOf(m uint64) (code, index uint32) {
	return uint32(m), uint32(m>>32) &^ CallMarkerLinked
}

// CallMarkerHasLink reports whether marker m is preceded by its call's
// description (CallMarkerLinked).
func CallMarkerHasLink(m uint64) bool { return uint32(m>>32)&CallMarkerLinked != 0 }

// CallLinkSize is the bytes of the call's description's address a linked
// call marker is preceded by (CallMarkerLinked).
const CallLinkSize = 8

// CallMarkerSize is the bytes of a call marker.
const CallMarkerSize = 8

// NoRecordSlot is CallState's RecordSlot past the slots it can name.
const NoRecordSlot = 0xffff

// NoKeep is GoCallState's Keep, and Context's GoKeep, where the call has
// no keep cell.
const NoKeep = ^uint64(0)

// MaxSlot bounds the slots native code names, by number: a function's, an
// inlined callee's, and the homes of the objects escape analysis leaves
// unmade (VirtualWord), whose home has VirtualHomeShift bits. How many
// records one exit writes is MaxRecords' bound, not the slots': each
// state's are counted where the code is made.
const MaxSlot = 1 << VirtualHomeShift

// An object native code does not make (ssa's escape.go), as V8's escape
// analysis leaves one unmade, is named in a slot an exit writes by a word
// no value has: VirtualBase, a prefix of its own beside those of the VM's
// tags and references, with the first slot of the object's home -- past the
// frame's own -- shifted VirtualHomeShift bits, and how many properties the
// object has there in the bits below. At its home, the first slot's word is
// the address of the object's shape, which says its prototype, and its
// properties' values follow, VirtualFields on, in its table's order.
// Go makes the object of them where the exit wrote them, one for
// each home, which every slot naming it is given (the VM's
// jitRegMaterialize), as V8's deoptimizer materializes an object escape
// analysis removed.
const (
	// VirtualBase matches heap.VirtualWordPrefix (0xFFFA << 48), disjoint from
	// heap.TagBase (0xFFF8) and heap.HeapRefPrefix (0xFFF9).
	VirtualBase      = 0xFFFA000000000000
	VirtualHomeShift = 16
	VirtualFields    = 1
	// VirtualArray marks a VirtualWord whose unmade object is a dense Array
	// (ClassArray) of length w&(VirtualArray-1) rather than a plain Object.
	VirtualArray = 1 << 15
)

// VirtualWord is the word naming the object at home with fields
// properties.
func VirtualWord(home, fields int) uint64 {
	return VirtualBase | uint64(home)<<VirtualHomeShift | uint64(fields)
}

// VirtualArrayWord is the word naming the dense array at home with length
// elements.
func VirtualArrayWord(home, length int) uint64 {
	return VirtualBase | uint64(home)<<VirtualHomeShift | VirtualArray | uint64(length)
}

// IsVirtualWord reports whether w is a VirtualWord, and which: its home
// and how many properties (or elements, for a virtual array) it has.
func IsVirtualWord(w uint64) (home, fields int, ok bool) {
	if w&^(1<<(2*VirtualHomeShift)-1) != VirtualBase {
		return 0, 0, false
	}
	return int(w >> VirtualHomeShift & (1<<VirtualHomeShift - 1)), int(w & (VirtualArray - 1)), true
}

// IsVirtualArray reports whether virtual word w names a dense array.
func IsVirtualArray(w uint64) bool {
	return w&VirtualArray != 0
}

// Record is an exit's instruction to Go for one slot, which Go writes.
// Slot is the slot, and its flags say what to write there:
//   - RecordScalar: the value whose word is Word;
//   - RecordDirect: the value whose word is Word, as a native call read it
//     before the callee ran (ssa's OpCall).
//
// RecordVirtual, with RecordDirect, says Word is a VirtualWord the call's
// description gives: an object escape analysis left unmade, which Go makes
// (the VM's jitRegMaterialize) of the slots so marked alone, never of a
// slot whose bits merely look like one's.
//
// No record names a slot or an address to read its value from: what a value
// was read from may hold another by the time the code leaves.
type Record struct {
	Slot, _, Word, _ uint64
}

// Record flags.
const (
	RecordScalar = 1 << 63
	RecordDirect = 1 << 61
	// RecordVirtual marks a direct record whose Word is a VirtualWord.
	RecordVirtual = 1 << 60
	// RecordBigI64 marks a record whose Word is a signed int64 BigInt to box
	// into a 50-bit ShortBigInt or 1-limb HeapBigInt when Go applies the record.
	RecordBigI64 = 1 << 58
	// RecordBigU64 marks a record whose Word is an unsigned uint64 BigInt to box
	// into a 50-bit ShortBigInt or 1-limb HeapBigInt when Go applies the record.
	RecordBigU64 = 1 << 57
)

// Operands is what an arithmetic, comparison or bitwise site of register
// code met in the interpreter: a byte for each register instruction, into
// which the feedback dispatcher's handler of it ORs the kinds of its
// operands each time it runs (package vm's jit_lattice.go, nativegen's
// lattice), as V8's interpreter ORs a site's BinaryOperationHint and
// CompareOperationHint into its feedback vector. An immediate operand is
// an int32's number. None of the bits is none: a site that never ran.
type Operands uint8

// The kinds an operand is of, each a bit of Operands.
const (
	// OperandInt32 is a number that is an int32, not -0.
	OperandInt32 Operands = 1 << iota
	// OperandNumber is any other number.
	OperandNumber
	// OperandOddball is undefined, null or a boolean.
	OperandOddball
	// OperandBigInt64 is a BigInt in the int64 range, held in its Value.
	OperandBigInt64
	// OperandBigInt is any other BigInt.
	OperandBigInt
	// OperandString is a string.
	OperandString
	// OperandOther is anything else: an object, a symbol.
	OperandOther
)

// OperandRuns is how many runs to a return the interpreter makes of a
// function before its lattice says what a site that met nothing did:
// that it never ran. Its count is the lattice's last byte, which the
// feedback dispatcher's returns count up to it. V8 allocates a function's
// feedback vector after 8 invocations' worth of its bytecode, and
// optimizes it only after a budget of hundreds more.
const OperandRuns = 8

// ElemSeen is an element read's lattice byte (bytecode.ROp's ElemLattice):
// the kinds of receiver it met, and whether a key was a string, ORed in by
// the feedback dispatcher's handler of the read before plain's handler
// makes it, as V8's keyed load records the elements kinds and keyed
// handlers it met in its feedback slot. The JIT's first compile reads
// natively what it says the site met -- a typed array's element, a
// string's character, an object's property by its key -- which it had
// otherwise learned only where native code left at the site.
type ElemSeen uint8

// The kinds of an element read's receiver, and of its key, each a bit of
// ElemSeen.
const (
	// ElemSeenArray is an Array.
	ElemSeenArray ElemSeen = 1 << iota
	// ElemSeenTyped is a typed array.
	ElemSeenTyped
	// ElemSeenString is a string.
	ElemSeenString
	// ElemSeenObject is an ordinary object (class Object).
	ElemSeenObject
	// ElemSeenOther is any other receiver: an arguments object, a function,
	// a proxy, a primitive but a string.
	ElemSeenOther
	// ElemSeenKeyString is a key that was a string.
	ElemSeenKeyString
)

// A read that has met typed arrays, and Arrays at most, with no string
// key -- what the JIT reads as a typed array's element -- records their
// element type too: ElemSeenKinded says so, the type plus one
// in the bits of ElemSeenKindMask (where the other receivers' and the
// string key's bits are, none of which the byte has then), and
// ElemSeenSeveral that it met more than one type. Anything else the read
// meets clears them, the byte's bits then those above: the type matters
// only to a typed read. Where it met several, no type is recorded, and
// native code learns each it meets (ssa.GoTypedRead), the code compiled
// again for each. An update of an element in one instruction, whose read no
// handler of the feedback dispatcher records, has a byte of this form too,
// of the BigInt types alone, which Go writes as it makes the update.
const (
	ElemSeenKindShift          = 2
	ElemSeenKindMask  ElemSeen = 0x3C
	ElemSeenSeveral   ElemSeen = 0x40
	ElemSeenKinded    ElemSeen = 0x80
)

// Kinds is k's receivers' and key's bits (ElemSeenArray to
// ElemSeenKeyString), without the type it records.
func (k ElemSeen) Kinds() ElemSeen {
	if k&ElemSeenKinded != 0 {
		return k & (ElemSeenArray | ElemSeenTyped)
	}
	return k
}

// TypedKind is the element type k records its typed arrays had, where it
// met one alone.
func (k ElemSeen) TypedKind() (int, bool) {
	if k&ElemSeenKinded == 0 || k&ElemSeenSeveral != 0 || k&ElemSeenKindMask == 0 {
		return 0, false
	}
	return int(k&ElemSeenKindMask)>>ElemSeenKindShift - 1, true
}

// An element write's lattice byte (bytecode.ROp's ElemWriteLattice): the
// element type of the typed arrays it stored into, recorded by the
// feedback dispatcher's handler of the write before plain's handler makes
// it, as V8's keyed store records the elements kind it met. ElemWroteTyped
// says it met one, its type plus one in the low bits (ElemWroteKind);
// ElemWroteSeveral that it met typed arrays of more than one type. The
// JIT's first compile stores a type it says inline, which native code had
// otherwise learned at the site's first typed array (ssa.GoTypedRead),
// and the code compiled again for it.
//
// ElemWroteKeyed says it stored what native code has only Go store
// (ssa.GoKeyedWrite): an object's property, or an array's element its
// dense storage does not hold; ElemWroteName that its key was a string or
// a symbol. The interpreter's slow paths record both.
const (
	ElemWroteKind    = 0x0F
	ElemWroteName    = 0x10
	ElemWroteKeyed   = 0x20
	ElemWroteSeveral = 0x40
	ElemWroteTyped   = 0x80
)

// TypedCellOver is the bit of an element write's cell -- whose lower bits
// are the element types of the typed arrays it met, 1<<ElemInt8 and on --
// that says a number it stored has gone over an element that was no number
// and no hole (ssa.TypedSite's Over).
const TypedCellOver = 1 << 16

// The lattice's points, as the builder speculates on them: what the bits
// met allow, the least that holds them all.
const (
	// OperandsNumber are the numbers: int32s or not.
	OperandsNumber = OperandInt32 | OperandNumber
	// OperandsNumeric are the numbers and the oddballs, which convert to
	// numbers without running script.
	OperandsNumeric = OperandsNumber | OperandOddball
	// OperandsBigInt are the BigInts.
	OperandsBigInt = OperandBigInt64 | OperandBigInt
)

// Generic reports whether k is the lattice's top: it met a string or
// something else no number, oddball or BigInt is -- an object, a symbol --
// where the builder speculates nothing and Go makes the operation. A
// BigInt beside a number is not: the BigInts' own feedback, which knows
// the operation's results, decides it (ssa.BigIntFeedback).
func (k Operands) Generic() bool {
	return k&(OperandString|OperandOther) != 0
}

// The depth word's fields (LevelDepth): the frame depth from DepthShift
// up, the level's index in its run in the LevelIndexBits bits from
// LevelIndexShift up, below it DepthGens and, the low bit, the one Go's
// entry sets (DepthEntered). A native call's callee's word is its
// caller's, the low bit clear, plus CallDepthAdd(n) for the n frames the
// call makes -- one add of a constant, an immediate on either
// architecture's add (arm64's, two: the index's, unshifted, and the
// depth's, shifted by twelve). A run's levels are fewer than the frames
// the VM allows (its maxGoRecursion, at most 1<<LevelIndexBits).
//
// DepthGens says that a generator's resumption is among the levels of the
// run from the one past its own to this one: the native call that resumes
// a generator (a loop's step, a call of next) sets it in the word it gives
// the generator's level, and every callee's word has its caller's, so that
// each level's own word answers for all below it. The resumption's call
// sets both low bits, one OR where any other call clears one by an AND,
// and adds GenDepthAdd, which clears the low one again.
const (
	DepthEntered    = 1 << 0
	DepthGens       = 1 << 1
	LevelIndexShift = 2
	LevelIndexBits  = 16
	DepthShift      = LevelIndexShift + LevelIndexBits
)

// DepthWord is the depth word (LevelDepth) of a level at frame depth
// depth, index level in its run, which Go or the bridge entered where
// entered says.
func DepthWord(depth, level uint64, entered bool) uint64 {
	w := depth<<DepthShift | level<<LevelIndexShift
	if entered {
		w |= DepthEntered
	}
	return w
}

// DepthOf is the frame depth depth word w holds.
func DepthOf(w uint64) uint64 { return w >> DepthShift }

// LevelIndexOf is the level's index in its run depth word w holds.
func LevelIndexOf(w uint64) uint64 { return w >> LevelIndexShift & (1<<LevelIndexBits - 1) }

// DepthFrames is what n frames more add to a depth word: n DepthShift
// bits up.
func DepthFrames(n int64) int64 { return n << DepthShift }

// CallDepthAdd is what a native call that makes n frames -- its callee's,
// those of the frames inlined at the call, a built-in loop's -- adds to
// its caller's depth word, its low bit clear: n frames, and one level.
func CallDepthAdd(n int64) int64 { return DepthFrames(n) + 1<<LevelIndexShift }

// GenFrames is how many frames a generator's resumption has: the realm's
// next, which the step or the call calls, and the generator's own above it.
const GenFrames = 2

// GenDepthAdd is what a native call that resumes a generator and makes n
// frames, GenFrames of them the resumption's, adds to its caller's depth
// word with DepthGens and DepthEntered set: CallDepthAdd(n), the latter
// clear.
func GenDepthAdd(n int64) int64 { return CallDepthAdd(n) - DepthEntered }

// Bounds are how deep a run's native calls go, which depends on how deep
// the VM's frames were where Go entered the code, and which Go sets before
// every entry, once for every context, all of which point here
// (Context.Bounds): rewritten in each, an entry from code the interpreter
// runs recursively, its depth another at each call, would write the fields
// of every context there is -- 96 after a deep recursion. LevelLimit is how
// far the run's levels have contexts for Go's views of them: the contexts
// there are, or the level past the last the VM's frames allow where that is
// less. It limits no native call, which takes no context; Go reads it, to
// tell whether more contexts would serve the run. TailLevel is the first
// level whose code's calls in tail position give up its frame, as the
// interpreter's do from tailCallDepth frames deep: native code makes them
// as calls below it, and leaves for Go to make them at it and past
// (ssa.OpTailRoom). DepthLimit and DepthTail are the frame depths they
// stand for, as a level's depth word holds them (LevelDepth: the depth
// DepthShift bits up, DepthWord): a native call's callee may run below
// DepthLimit, a call in tail
// position gives its frame up from DepthTail -- the same for every run,
// which code compares a level's depth with where the contexts no longer
// count the frames (a call made from inlined frames).
type Bounds struct {
	LevelLimit, TailLevel uint64
	DepthLimit, DepthTail uint64
}

// HintTable is where the VM's hint table's slots are, and how many: a
// closure's hint, the uint32 at Encoding's ClosureHint, indexes it, and the
// slot holds its function's address and its link, at HintSlotFn and
// HintSlotLink, HintSlotSize bytes a slot -- what a generic call reads to
// call a function no call site was compiled for (Context.CallTarget), as
// V8's code calls a function through the code its object points to. Go
// writes it as the table grows; native code only reads it.
type HintTable struct {
	Slots unsafe.Pointer
	Len   uint64
}

// MegaCache is a runtime's megamorphic property cache, as V8's stub cache
// is: by a hash of a shape and a key (MegaSet), a set of MegaWays entries,
// an entry naming the data property of that key that objects of that shape
// have -- their own, with MegaWritable set if it may be written, or a
// prototype's (MegaFar) -- by its index in the table of the object that has
// it -- or a property a write adds, as V8's stub cache holds a store's
// transition. A property operation whose site met more shapes than it was
// compiled for, of a receiver whose own table does not have it, or too large
// to search (MaxScan), looks there before it leaves for Go, which fills the
// entry when it reads or writes one; a shape it names is remembered (the
// VM's), so it never changes, and an entry goes with the shapes it names, so
// that a number is never another's. Native code only reads it.
type MegaCache [MegaEntries]MegaEntry

// MegaEntry is an entry of a MegaCache. Key and Shape, the key and the
// number of the receiver's shape in its runtime's table of shapes (0, no
// object's, in an entry of none), are one word, which a probe compares at
// once. Index says where the property is: with none of the bits above
// MegaFar's, or MegaWritable alone, in the receiver's own table. With MegaFar
// set it is elsewhere:
//
//   - with MegaNear, in the receiver's prototype's table, Next being the
//     prototype and its shape (MegaNearNext): the receiver's shape settles
//     which object that is;
//   - with MegaCell, on the receiver's prototype chain, whose validity cell
//     (*protoCell) Chain is, valid while its byte at Encoding.CellValid is
//     non-zero, Next the holder;
//   - otherwise on that chain too, found by going along it, each prototype
//     of the shape that Chain, a *MegaChain, names, the last the holder.
//
// An Index with MegaAbsent set names a property none of them has, the chain
// all of the receiver's prototypes, the last's prototype none: a read finds
// undefined (Encoding's UndefinedCell), as V8's loads of a nonexistent
// property do. Such an entry with MegaWritable set too names an addition: a
// write adds the property, a plain data property, at the end of the table of
// an extensible receiver with room for it, which takes the shape Next, the
// transition the receiver's shape has by the key -- as the VM's
// appendTransition adds it, and as V8's megamorphic stores take a map's
// transition. Next is 0 on any other entry.
//
// The numbers name shapes, and Next an object, that nothing keeps alive for
// the entry: the VM's sweep empties an entry of one that died.
type MegaEntry struct {
	Key, Shape uint32
	Chain      unsafe.Pointer
	Index      uint32
	// The room to 24 bytes, whatever a pointer's size.
	_    [12 - unsafe.Sizeof(uintptr(0))]byte
	Next uint64
}

// MegaNearNext is the Next of an entry of a prototype's property (MegaNear):
// the reference to the prototype, and the number of its shape above it.
func MegaNearNext(proto, shape uint32) uint64 { return uint64(shape)<<32 | uint64(proto) }

// MegaChain records the shapes from the receiver's first prototype
// through the holder, or to the end for an absent property, by their numbers.
// A 0 ends the list. Native code follows the live objects between Go's fills.
type MegaChain [MegaDepth + 1]uint32

// MegaEntries is how many entries a MegaCache has, MegaWays to a set, both
// powers of two: one entry for each hash, as the shapes of a few dozen
// constructions are, had two of them share one, each displacing the other,
// in four runs of five; a set is 1<<MegaSetShift bytes. MegaWritable is the
// bit of an entry's Index set for a writable property, MegaAbsent for none,
// MegaCell, MegaNear and MegaFar for one that is not the receiver's own
// (MegaEntry), and MegaDepth how many prototypes a chain may hold.
const (
	MegaEntries  = 2048
	MegaWays     = 4
	MegaSets     = MegaEntries / MegaWays
	MegaSetShift = 7
	MegaWritable = 1 << 31
	MegaAbsent   = 1 << 30
	MegaCell     = 1 << 29
	MegaNear     = 1 << 28
	MegaFar      = 1 << 27
	MegaDepth    = 6
)

// Offsets of MegaEntry's fields, and its size; and of the shape in a Next of
// MegaNearNext's.
const (
	OffMegaKey       = int32(unsafe.Offsetof(MegaEntry{}.Key))
	OffMegaChain     = int32(unsafe.Offsetof(MegaEntry{}.Chain))
	OffMegaIndex     = int32(unsafe.Offsetof(MegaEntry{}.Index))
	OffMegaNext      = int32(unsafe.Offsetof(MegaEntry{}.Next))
	OffMegaNearShape = OffMegaNext + 4
	MegaSize         = int32(unsafe.Sizeof(MegaEntry{}))
	MegaLinkSize     = int32(unsafe.Sizeof(MegaChain{}[0]))
)

// Key and Shape are one word, Shape its upper half.
var (
	_ = [1]struct{}{}[unsafe.Offsetof(MegaEntry{}.Key)%8]
	_ = [1]struct{}{}[unsafe.Offsetof(MegaEntry{}.Shape)-unsafe.Offsetof(MegaEntry{}.Key)-4]
)

// A set is MegaWays entries, 1<<MegaSetShift bytes: native code finds one
// by a shift.
var _ = [1]struct{}{}[MegaWays*MegaSize-1<<MegaSetShift]

// MegaKeyHash is key's part of MegaSet's hash, which native code knows
// for a site's key as it is compiled.
func MegaKeyHash(key uint32) uint32 { return key * 0x9E3779B1 }

// MegaSet is the set of a MegaCache's entries for a shape, by its number in
// the runtime's table of shapes, and a key, its first entry's index: the
// number's low bits with the key's hash -- an exclusive or, which native
// code makes as cheaply. The number is what an object's header holds of its
// shape, so that a probe reads nothing of the shape. The same program's
// shapes take the same numbers from run to run, unlike addresses, so that the
// cache fills and evicts alike; and shapes made one after another mostly have
// numbers one apart, which the low bits spread over the sets as well as a
// multiply would, a multiply's latency less on the probe's path.
func MegaSet(shape, key uint32) uint32 {
	return (shape ^ MegaKeyHash(key)) & (MegaSets - 1) * MegaWays
}

// Offsets of HintTable's fields.
const (
	OffHintSlots = int32(unsafe.Offsetof(HintTable{}.Slots))
	OffHintLen   = int32(unsafe.Offsetof(HintTable{}.Len))
)

// A link's flags (Encoding's LinkFlags): LinkCoerce, a function whose
// receiver, if not an object, is made one, which Go does; LinkTail, one
// that makes calls in tail position, whose frame they may give up
// (Context.TailFrame); LinkNotGeneric, one a generic call does not make --
// a class's constructor, a getter's or a setter's, a generator's or an
// async function's body, one that reads new.target or runs a direct eval;
// LinkArrow, an arrow, which a generic call gives the this it captured
// (Encoding's FuncExtra), and leaves to Go where it shares a derived
// constructor's binding; LinkArgs, one that keeps its arguments -- reads
// arguments, has a rest parameter, hands them on -- which a generic call
// gives them and their count in its context (Context's Argc and Args), as
// a call compiled for it does, and leaves to Go where they are more than
// the context holds (MaxGoArgs). One byte holds them all, which amd64's
// code tests where it is.
const (
	LinkCoerce = 1 << iota
	LinkTail
	LinkNotGeneric
	LinkArrow
	LinkArgs
)

// LinkNoTail are the flags of a function whose code a generic call in tail
// position, deep in the stack, does not jump to in its frame's place (mir's
// genericWindowTailJump): the call leaves for Go, at each call, as it does
// for one of LinkCoerce whose receiver is no object. A call compiled for
// the function jumps to its code all the same. The VM asks it of an inlined
// function's call before it holds the call's exit against the inlining
// (jitRegTailTaken).
const LinkNoTail = LinkNotGeneric | LinkArrow

// Offsets of Bounds' fields.
const (
	OffBoundsLevelLimit = int32(unsafe.Offsetof(Bounds{}.LevelLimit))
	OffBoundsTailLevel  = int32(unsafe.Offsetof(Bounds{}.TailLevel))
	OffBoundsDepthLimit = int32(unsafe.Offsetof(Bounds{}.DepthLimit))
	OffBoundsDepthTail  = int32(unsafe.Offsetof(Bounds{}.DepthTail))
)

// Context is the block native code reaches through its context register.
// Go sets the frame's addresses before every entry; native code writes the
// exit record and spills, and, for a native call, the callee's context. The
// fields most code reads or writes -- the frame's, how an exit left, a
// return's and a native call's, and the constants -- come first, within a
// byte's displacement of the start.
type Context struct {
	// Not comparable: nothing compares contexts, and an equality function
	// made for it would move the code after it (the VM's layout lock).
	_ [0]func()
	// Locals and Stack are the frame's first local and first operand: each
	// slot is an Encoding.ValueSize-byte VM value.
	Locals unsafe.Pointer
	Stack  unsafe.Pointer
	// C2Turn, C2Base and C2Due are a loop's that polls by its induction
	// variable (mir's C2): the counter it keeps is the count a memory poll
	// keeps but for the turns since C2Base, the turn its count was last
	// charged at, which it charges on its way out -- an edge out of the
	// loop, an exit -- and where its back edge reaches C2Due, the turn the
	// count would be spent at or C2Span turns past C2Base, whichever comes
	// first, where it polls if spent, as the memory poll would there. A
	// call of Go from it leaves its turn i in C2Turn's low half, its byte
	// 4 set, which Go charges the turns of and makes the base (C2Take)
	// before anything reads the counter, and the due turn again from the
	// count as Go leaves it (C2Give) as it goes back into the code. C2Turn
	// is in the word Upvalues had, C2Base in Open's and C2Due in Loop's.
	C2Turn uint64
	// ObjCageBase is CageBase - TagObject<<3, kept within a byte's
	// displacement for amd64's objectAddr.
	ObjCageBase uintptr
	// Ret is a return's word.
	Ret uint64
	// A native call (mir's): a caller's code sets up its callee's frame in
	// the VM's stack, and its context, the next (Next), and jumps to its
	// code. ReturnTo is where a
	// return goes in its caller's code, or 0 for Run's caller in Go;
	// RetValue (below) is the value a call Go finished returns there.
	// Next and Prev
	// are the contexts a call from this one runs in and this one's caller
	// ran in, which Go links and never moves, adding more as calls need
	// them, as V8's frames take a stack that grows. Live marks a context
	// a native call runs in; Closure, Base and Level say whose
	// frame it is -- the VM's closure, the frame's index in the VM's stack,
	// and the context's in the array -- for Go to make the VM's frames from
	// when a callee leaves native code.
	// StackBase is the VM's stack's first value and StackEnd the end a
	// call's room is checked against: its length, less the most any
	// register code takes past its window, so that a call checks the room
	// for its callee's window alone. StackTop and StackHigh are its next
	// free and highest used indices, which a call moves. TailReturn is
	// where the records' tail goes on, in a caller's code, instead of
	// returning to Go: 0 but during a call, and no native code sets it now.
	//
	// The callee makes its own frame, as V8's does, at its call entry: the
	// code its link's LinkEntry holds (mir's Code.CallEntry). Its caller
	// writes the arguments to its parameters, past the VM's stack's top,
	// and what only the caller knows to the next context -- the receiver,
	// a construction's new.target, TailFrame -- then jumps there with its
	// own context in the context register, where the call returns to, the
	// callee's closure and its link in registers of their own (mir's
	// conventions). The callee's code takes the next context, sets Locals,
	// Stack, Base, Live, Open, ReturnTo, Closure and Upvalues there, moves
	// the VM's stack's top and high water past its frame, counts the call
	// (LinkIn), makes its locals past its parameters undefined and goes on
	// at its start. Its return puts the stack's top back at Base, clears
	// Live and ReturnTo, and jumps to ReturnTo in its caller's context, the
	// result's words in registers. Go goes on after a call it finished
	// through the caller's code's resume routine (mir's Code.Resume), which
	// reads the result from the callee's context's RetValue.
	ReturnTo uintptr
	// Consts are the words native code makes most, the tags of Encoding's
	// that ConstWords lists, which a load from here makes in four bytes
	// where a move of the constant takes ten. Go fills them in every
	// context it makes (SetConsts), and native code only reads them.
	Consts [NumConsts]uint64
	// CallState is the address of the description of a native call's state
	// (a *CallState, which the code holds), which the call writes before
	// it jumps to its callee: for Go to make the frame from if the callee
	// leaves native code (ExpandCall), what each call had written as
	// records and an exit's fields. Go clears it as it expands it, keeping
	// it in CallLast.
	CallState uintptr
	// CageBase is the address the heap's Refs count from (its Base: an
	// object is at CageBase + ref<<3). Here, within a byte's displacement,
	// since amd64's code adds it to each Ref it follows.
	CageBase uintptr
	// ExitKind is the exit record's kind, which every exit writes; the rest
	// of the record is past the constants. An exit at a native call
	// (ExitLazy, ExitJoinLeft) has its kind here until Go has taken it, and
	// no longer: while the run's levels run on, none is here.
	ExitKind uint64
	// The rest of the exit record, but for ExitPC (below). ExitSite is the
	// slot IR PC of the operation whose guard or exit this was, or -1 (all
	// ones) for a block's entry or loop header state -- an entry's
	// speculation, or a poll: what a policy that stops speculating where it
	// failed needs, since ExitPC is where the interpreter resumes, often the
	// start of the statement.
	ExitDepth uint64
	ExitSite  uint64
	// RetValue is the value a call Go finished returns to its native
	// caller (ReturnTo), both words.
	RetValue Slot
	// BackEdges is the interpreter's back-edge counter, which every native
	// back-edge decrements; at zero or below native code polls.
	BackEdges *int
	Live      uint64
	// ExitPC is the exit record's.
	ExitPC uint64
	Base   uint64
	Level  uint64
	// Code names the code a native call runs in the context, while Live
	// is LiveCall: the word the compile was given for it (ssa.Func's
	// Self), which the code's every entry that makes a native call's
	// frame stores -- its call entry, its tail entry, a generator's
	// resumption -- as V8's frame says what runs in it, so that Go reads
	// a level's code here rather than asking its function for its code
	// now. The VM's id of the code, a small number stored as an
	// immediate, never 0 for a native call. Read only while Live is
	// LiveCall. CodeKept marks it while the level's header
	// is kept apart from its frame (HeaderKept): CodeID is the id alone.
	Code       uint64
	Bounds     *Bounds
	StackBase  unsafe.Pointer
	StackEnd   uint64
	StackTop   *int
	StackHigh  *int
	TailReturn uintptr
	Next, Prev unsafe.Pointer
	// Global is the object a function's global names are read from, its
	// closure's scope, and LexNames the names script-level lexical bindings
	// have, which shadow them: a slice of uint64, a bit for each atom.
	// GlobalLex is the object those bindings are, when Global is the
	// realm's global scope, and nil otherwise. Go sets all three before
	// every entry; native code only reads them.
	Global    uintptr
	LexNames  unsafe.Pointer
	GlobalLex uintptr
	// StringMethods is the realm's String.prototype, where a string's
	// methods are read (ssa.OpStringProp). Go sets it before every entry.
	StringMethods uintptr
	// CharCodeAt is String.prototype.charCodeAt, the intrinsic, when Go has
	// found it still there before an entry of a function that reads it, and
	// otherwise nothing.
	CharCodeAt Slot
	// CharStrings is the runtime's strings of one character below 256, as
	// values by code unit, 256 of them, which an element read of a string
	// (ssa.OpStringChar) and String.fromCharCode (ssa.OpCodeChar) make, or
	// nil. Go sets it as it makes the context; no one writes them.
	CharStrings unsafe.Pointer
	// StringProto is String.prototype, StringShape the shape it had, held
	// so that no other is made at its address while a context has it, and
	// CharCodeAtOffset where its charCodeAt's value is in its table, in
	// bytes, when Go found the intrinsic there: native code reads the
	// method where it is now, its shape checked, and compares it with
	// CharCodeAt, so that a method replaced meanwhile -- by a call native
	// code made -- is found.
	StringProto      uintptr
	StringShape      unsafe.Pointer
	CharCodeAtOffset uint64
	// This is the receiver, laid out as a VM value, which Go sets before
	// every entry of a function that reads it; uninitialized in a derived
	// constructor before super() returns.
	This Slot
	// ExitInlines says which inlined callees' frames, written past their
	// callers' operands (ssa's InlineState), the level's exit -- or its
	// native call's expansion (jit's ExpandCall) -- describes: InlineAt<<16
	// | InlineN of its code's frame's Inlines (ExitFrame's), the outermost
	// first, or 0 for none. Every exit whose frames Go reads writes it --
	// a native exit's record (mir's exitThen), Go's table exit, a call's
	// expansion -- and Go clears it as it reads it and where a run begins
	// and ends. Each
	// entry has the frame's closure, its window's Base past ExitInlineFirst
	// -- where the first of the level's frame's slots is in the VM's stack
	// -- and where it left (ExitInline). Go makes the frames from them.
	ExitInlines, ExitInlineFirst uint64
	// ViewOf is, in a context Go fills as its view of a native callee's
	// level (no native code runs in it since every level runs in the
	// context it was entered with), the index plus one of the context
	// native code runs the level in (its Level), whose transit words Go
	// copied into the view and copies back (the VM's jitLevelViews): an
	// index, not a pointer, as Go names a run's context wherever it keeps
	// it across a run past it. 0 in any other: in one native code runs in,
	// and in one whose level has ended, which native code may be entered
	// in next (the VM's jitViewEnded).
	ViewOf uint64
	// ResumeBase is where the frame of a native callee Go finished began
	// (its window's index), which the resume routine (mir's resumeCall)
	// puts the stack's top back at: a transit word Go writes, not the
	// context's own level's Base.
	// A native call's return to its lazy prefix (ExitLazy) leaves the
	// address of that window here.
	ResumeBase uint64
	// A word kept so that the stride of the contexts' chunks stays as it
	// was timed (TestJITContextStride) until the contexts go.
	_ uint64
	// NewTarget is the function object a native construction called, its
	// callee's new.target, which the caller's code keeps alive: written by
	// a construction and a super() of a callee whose header keeps it
	// (LevelNewTarget), whose entry takes it and leaves 0, as the word is
	// at every other time, for a call's callee to find none.
	NewTarget uint64
	// Instance is, in a derived constructor's context, the object its
	// construction made, which its super() gives the parent as its
	// receiver and binds as its this (This holds the uninitialized value
	// until then), as the VM makes a derived construction's instance before
	// its body runs: its only reference once made, so a slot the engine
	// heap's collector visits. Function is the function object whose
	// code runs, whose [[Prototype]] its super() constructs with, which the
	// caller's code keeps alive: the class constructed, or the class whose
	// code a class with no constructor of its own runs. A native call of
	// any other function whose code reads its function object -- push_callee,
	// a super reference's home object, a mapped arguments object's callee
	// (ssa.CallSite's Function) -- writes that object here, which Go gives
	// the frames it makes of the callee's level.
	Instance Slot
	Function uint64
	// The room of a word no longer written, kept so that no offset past it
	// moves.
	_ uintptr
	// CallPool is the pool a construction that checks its function's code
	// takes its object from (ssa.CallSite's Rooms), its address in a number,
	// kept between its checks and its frame: in the room CallCallee had, the
	// level's header word now in its frame (LevelWord), so that no offset
	// past it moves. CallClosure is the closure of the function a native
	// call that checks its function (ssa.CallSite's ByCode) found
	// (LevelCallCallee): what the call gives its callee's context, kept here
	// between its checks and its frame, while the callee's operands keep the
	// object alive. The word after it is no longer written: its room is kept
	// so that no offset past it moves.
	CallPool       uint64
	CallClosure, _ uintptr
	// ExitBack is where an exit's code goes on once the code's routine
	// that keeps the level's header (mir's keepHeader) has: in the room
	// CallTarget had, the level's header word now in its frame, so that no
	// offset past it moves.
	ExitBack uintptr
	// CallLink is the link of the function a generic call found
	// (Encoding's Link fields), kept between its checks and its frame.
	CallLink uintptr
	// CallThis is the address of the this an arrow that reads it captured
	// (Encoding's ExtraThisAt), which a native call of it gives it in
	// place of the call's receiver (ssa.CallSite's ArrowThis).
	CallThis uintptr
	// Hints is the VM's hint table, shared by every context, which a
	// generic call finds its callee's link in (HintTable).
	Hints *HintTable
	// Mega is the VM's megamorphic cache, shared by every context, which a
	// property operation looks a receiver's property up in when the shapes
	// it was compiled for are not the receiver's (MegaCache).
	Mega *MegaCache
	// ProbeKey, ProbeHash and ProbeBack are a megamorphic probe's, which the
	// sites of a function's code share (mir's mega): the key a site looks
	// up, the key's part of the hash (MegaKeyHash), and where it goes back
	// to with the value's address, 0 for none found.
	ProbeKey, ProbeHash uint64
	ProbeBack           uintptr
	// C2Base and C2Due: C2Turn's.
	C2Base, C2Due uint64
	// The room Cells had, the level's header word now in its frame
	// (LevelWord), kept so that no offset past it moves until the
	// contexts go.
	_ uint64
	// The room CellsKept had, the level's header word now in its frame
	// (LevelWord), kept so that no offset past it moves until the
	// contexts go.
	_ uint64
	// The room the level's spill slots had, which are its frame's now
	// (mir's spillDisp): kept so that the contexts keep the stride a
	// native recursion's levels are apart by (the VM's jitContextStride),
	// until the contexts go.
	_ [2048]byte
	// The room the level's keep cells had, which are its frame's now
	// (KeepAt, mir's keepDisp): kept, as the spill slots' is, until the
	// contexts go.
	_ [4096]byte
	// ExitDesc is an ExitTable exit's description, an *ExitDescriptor,
	// which the code holds; Regs and XRegs are the registers the exit
	// saved, by number, whose words the description says where to find:
	// Go writes the frame from them (jit.ApplyExit), as V8's deoptimizer
	// reads a frame state's translation.
	ExitDesc uintptr
	Regs     [32]uint64
	XRegs    [32]uint64
	// A call of Go from native code (ssa.CallSite's Go), V8's call of a
	// runtime function: GoOp says what Go does, of GoArgs, the operands'
	// words -- which a collection visits only where Go holds them so (the
	// VM's jitGoArgsHeld) -- and GoResume is where the code goes on. Go
	// writes the result to the keep cell GoKeep (KeepAt), and GoStatus 0,
	// or 1 when it did nothing: the code then leaves for Go to make the
	// operation; 2 says Go did not make it either, because what the call
	// threw is the frame's handler's, the code going on there
	// (GoCallState's Catch).
	// Host is the runtime the context belongs to. For a call
	// (GoOpCall), GoOp's low byte is the operation, the next its
	// arguments' count, and the next its kind (GoCallMethod, GoCallNew):
	// what Go would otherwise read from the bytecode at the call.
	GoOp, GoKeep, GoStatus uint64
	GoResume               uintptr
	// GoSite is where a call of Go that saves every register goes on, in
	// the code that made it: the routine its code shares for such calls
	// (mir's goSaving) returns there.
	GoSite uintptr
	// GoState is the address of the description of the call of Go being
	// made (a *GoCallState, which the code holds), or 0: what the call's
	// code had written itself -- GoOp, GoKeep, the exit's PC and depth,
	// the operands -- Go reads there (jit.ExpandGoCall), and clears it.
	GoState uintptr
	GoArgs  [MaxGoArgs]GoArg
	Host    unsafe.Pointer
	// TailFrame is 1 when the frame is one the interpreter gives up for a
	// call in tail position -- no construction's, no arrow's sharing a
	// derived constructor's this -- and 0 otherwise: Go sets it, with
	// Closure, before every entry of a function that makes such a call,
	// and a native call of one sets it for the callee (ssa.CallSite's
	// Tail).
	TailFrame uint64
	// FrameThis is where the VM's frame keeps its receiver, which a call of
	// the function itself in tail position gives anew, for a frame Go
	// entered the code with; 0 for a native callee's, whose frame Go makes
	// from This.
	FrameThis unsafe.Pointer
	// GoLast is the description of the call of Go being made, GoState's,
	// which jit.ExpandGoCall leaves here as it clears that: what Go keeps
	// of the call (GoCallState's LeafSeen). At the end, so that no offset
	// native code uses moves.
	GoLast uintptr
	// A generator a loop's step resumes natively (ssa.CallSite's Gens)
	// runs in a native call's context, as a callee does, its frame the
	// generator's: GenObject is the VM's generator, GenCursor the loop's
	// cursor that steps it -- the addresses, which the caller's frame keeps
	// alive, its cursor holding both -- written by the step before it
	// jumps to the generator's code (mir's genEntry), which reads them
	// there and keeps them in its own. GenEntry, in the step's context, is
	// the address the step jumps to, kept between its checks and its call.
	// At the end, as GoLast.
	GenObject, GenCursor uint64
	GenEntry             uintptr
	// Native is, in the context of a level the register interpreter's
	// handlers entered (vm's bridge), their context, which the level's
	// return (ReturnTo, vm's adapter) finds through the context before its
	// own (Prev's Next) and goes on in: an address, which the handlers'
	// context's owner keeps alive. 0 in every other context.
	Native uintptr
	// A native call of a function whose code reads its call's arguments
	// past its parameters -- a rest parameter's, the arguments object's,
	// a super() of them (ir.Program's FrameArgs) -- writes their count to
	// its callee's context's Argc and their words to Args, as V8's call
	// pushes all of a call's arguments and their count: Go gives the frames
	// it makes for the callee's level (the VM's f.args) a copy of them. The
	// caller's records and frame keep them alive meanwhile, as they keep
	// every operand of the call. At the end, as GoLast.
	Argc uint64
	Args [MaxGoArgs]GoArg
	// GenSent is the value a native resumption of a generator sends in,
	// the result of the yield it was suspended at, written by the step or
	// the call of next before it jumps to the generator's code, which
	// reads it there (mir's genEntry): undefined for a loop's step, next's
	// argument for a call of next. A call of next (ssa.CallSite's Gens on
	// a method call) leaves GenCursor 0, and the generator's code tells
	// how the call ended by GenObject: 0 once its body has returned
	// (mir's genFinish), its value the call's; Go, finishing the
	// generator's level, makes it 1, the call's result object its
	// result. The caller's operands keep the value alive. At the end, as
	// GoLast.
	GenSent GoArg
	// GlobalEpoch is the VM's count of changes to the global object's
	// bindings other than appends, and of the script-level lexical
	// bindings declared of a name the global object has, which shadow
	// its binding: a global's read compiled with it (ssa.GlobalSite's
	// Epoch) finds the binding at its position while it is unchanged.
	GlobalEpoch *uint64
	// HighSeen is the VM stack's high water (StackHigh's) as a call entry
	// in this context last found it, never above it: a call entry whose
	// frame's top is no higher leaves the high water as it is, with no
	// load of it; a higher one raises it and this. Go zeroes it in every
	// context where it lowers the high water.
	HighSeen uint64
	// TypedEpoch is the VM's count of changes to where its buffers' bytes
	// are and how long they are: a typed array's copy of them (Encoding's
	// TypedElems and TypedLength) holds while its epoch is this. At the
	// end, as GoLast.
	TypedEpoch *uint64
	// The room of the spill slots' slice before, kept as the room above.
	_ [24]byte
	// SpillTemp is a word amd64's code keeps a scratch register in where
	// it needs one more (mir's digits).
	SpillTemp uint64
	// CallLast is the CallState Go expanded last (ExpandCall), which the
	// native call under way in the context wrote while CallState is 0:
	// where Go finds its callee (CallState's Callees). Native code never
	// reads it.
	CallLast uintptr
	// CallTable is the TableEntry of the function a call through a
	// function table of typed code calls (ssa's OpTableCallee), which the
	// call's checks read (ssa.CallSite's Table).
	CallTable uintptr
	// Given is not 0 once native code gave a level's frame in the context
	// to another function's code, by a call in tail position: that code's
	// tail entry (Code's TailEntry), where every such call goes on, sets
	// it. The VM clears it as it makes the state its handlers keep of the
	// frame of a level its bridge entered (nativegen's levelFrame, vm's
	// jitBridgeFrame), and makes the state again, of the function whose
	// code the level runs now, where it finds it set. One set by a native
	// callee's give, or left by a level before in the context, has the
	// state made again as it is.
	Given uint64
	// JobHead and JobCount are the VM's job queue's next job's index and
	// its length, which no job is queued while they are equal.
	JobHead  *int
	JobCount *int
	// Region is, where the VM's runs may call a callee with no optimized
	// code by the register interpreter's handlers, the VM's word for them
	// (its jitState: an address, its owner keeping it alive), which names
	// the native context of the native loop that runs the innermost run,
	// if any: a call of Go of such a callee goes to the VM's jitIn through
	// it, which runs the callee on that loop's native context, or goes on
	// to the call of Go where it may not; where it is 0, every call of Go
	// is one. At the end, as GoLast.
	Region uintptr
	// NumberSlots and NumberBack are a number's string's, the routine the
	// sites of a function's code share (mir's numberStringCall): in the
	// low 32 bits the context's offset of the value it converts, in the
	// high 32 the offset of the value its string goes to; and where the
	// routine goes back to.
	NumberSlots uint64
	NumberBack  uintptr
	// NumberTemps are a short string's sum's counts while its routine
	// makes it (mir's stringAddRoutine): integers, which nothing else
	// reads.
	NumberTemps [4]uint64
	// Records counts the Record entries an exit filled. Every other slot of
	// its state is in the frame already. The records are last, past the
	// words native code reads and writes at every turn -- Spill, Keep,
	// the registers' saves: 64 records more put them 2.5 KB further on,
	// and the fresh suite's ProgramBundle ran 11% slower.
	Records uint64
	Record  [MaxRecords]Record
	// LongRecords are the records where they are more than Record has room
	// for (MaxRecords), which only Go makes, nil otherwise.
	LongRecords []Record
	// LevelAt is where the VM's native loop enters the code of the level
	// whose context this is, once Go has handled how it left (the VM's
	// nativeLevelGoOn): an entry, the code's resume routine or where a call
	// of Go goes on; its In's LevelArg the context it enters it with.
	// Native code never reads it. In is the level's words besides the
	// context (InWords), apart from it so that the contexts, which native
	// calls run in one after another, are as long as they were before the
	// words: a native recursion reads and writes each level's context at
	// the same offsets, and contexts 112 bytes longer put the levels'
	// words on other lines and sets of the caches, and ran a recursion of
	// native calls 5% slower.
	//
	// In is the InWords' address, not a pointer: native code may point it
	// at another block (the VM's bridge does, a block for each level it
	// enters) with a plain store. Whoever makes a context keeps its blocks
	// alive (the VM's jitState holds them all), and a context is no longer
	// for them.
	LevelAt uintptr
	In      uintptr
	// Engine-heap fields:
	// AllocCursor and AllocLimit are the addresses of the engine heap's bump
	// cursor and of its limit, of two equal words where native code is to
	// allocate nothing itself;
	// RememberObj, ElemBarrier, and AllocSlow are non-collecting StickyImmix
	// trampolines; ShapeTable is the address of the first element of the runtime's
	// table of shapes, by their numbers, which Go writes anew where it grows; FrameMap is the description (a *GoCallState) of the call of Go
	// under way, whose Safepoint says what its code's registers and spills
	// hold: the routine the call goes through sets it and clears it.
	AllocCursor    uintptr
	AllocLimit     uintptr
	RememberObj    uintptr
	ElemBarrier    uintptr
	AllocSlow      uintptr
	ShapeTable     uintptr
	FrameMap       uintptr
	LevelCellsKeep unsafe.Pointer
}

// Ins is the InWords c's In names.
func (c *Context) Ins() *InWords { return *(**InWords)(unsafe.Pointer(&c.In)) }

// SetIns makes in c's In words. The caller keeps in alive, and has it on the
// heap: c holds its address alone, which no compiler sees escape and no
// move of a goroutine's stack changes.
func (c *Context) SetIns(in *InWords) { c.In = uintptr(unsafe.Pointer(in)) }

// InLevelWords are the context's offsets of the words InWords' InLevel
// keeps, in its order.
var InLevelWords = [len(InWords{}.InLevel)]int32{
	int32(unsafe.Offsetof(Context{}.GoState)),
	int32(unsafe.Offsetof(Context{}.GoResume)),
	int32(unsafe.Offsetof(Context{}.GoSite)),
	int32(unsafe.Offsetof(Context{}.GoStatus)),
	int32(unsafe.Offsetof(Context{}.Locals)),
	int32(unsafe.Offsetof(Context{}.Stack)),
	int32(unsafe.Offsetof(Context{}.Code)),
	int32(unsafe.Offsetof(Context{}.CallState)),
	int32(unsafe.Offsetof(Context{}.ExitKind)),
}

// InLevelGoState, InLevelCallState and InLevelExitKind are the indexes of
// GoState, CallState and ExitKind in InWords' InLevel.
const (
	InLevelGoState   = 0
	InLevelCallState = 7
	InLevelExitKind  = 8
)

// LevelBack writes back into c the words of its level its In's InLevel
// keeps, as the VM's native end of a call into the handlers does: Go's
// end of one.
func (c *Context) LevelBack() {
	w := &c.Ins().InLevel
	c.GoState, c.GoResume, c.GoSite, c.GoStatus = w[0], w[1], w[2], uint64(w[3])
	c.Locals, c.Stack = *(*unsafe.Pointer)(unsafe.Pointer(&w[4])), *(*unsafe.Pointer)(unsafe.Pointer(&w[5]))
	c.Code, c.CallState, c.ExitKind = uint64(w[6]), w[7], uint64(w[8])
}

// InSaveWords is how many words InWords' InSave holds.
const InSaveWords = 32

// InWords are a level's words besides its context (Context's In). LevelArg
// is the context the VM's native loop enters the level's code with
// (Context's LevelAt), in the context register -- the level's, or a native
// callee's whose call it goes on after. The In words are, while a callee
// the VM's handlers run for a call of Go the level's code makes (the VM's
// jitIn), that call's state, as jitIn found what it raised and changed --
// integers and addresses the VM's owners keep alive, put back where the
// callee returns (the VM's jitBack) or Go ends it: InNC, the native
// context the callee's frame is pushed on, the level's loop's; InPrevNL,
// the native context's level of the call before; InPrevL, the runtime's
// level whose callee the handlers ran before; InDepth0, InLazy0, InTop0,
// InBaseTop, InJitCtx and InShared, the frame depth, the depth below which
// Go makes frames, the next free context, the stack's top, the native
// context's level of its loop and the contexts' generation; InDepth, the
// frame depth of the level's frame; InRunAt, the run's root context past
// one; InLive, a call that came by JITInFast; InCmpSt, InCmpStage and
// InCmpWay, a native comparison's description, its stage and the method
// the stage called (the VM's jitCmpWay); and InFramed, that the
// level's frame -- one the bridge entered -- has no Go frame yet, which Go
// makes where it reads one (the VM's jitInMakeFrames), the native context
// counting it made while the call is under way; and InSnap, that the call
// came by JITIn, from the routine that saved the level's registers past its
// frame's end (mir's savingCall), so that the level's frame ends at the
// snapshot's link word, below the stack's top. A call native code made
// itself, not a call of Go -- the native call of a function with no
// optimized code, which goes to the VM's linkIn (Encoding's LinkInRoutine) --
// keeps two more: InLinkRet, the call's continuation in the level's code,
// where the callee's return goes on (the VM's linkBack), and InLinkFail,
// where the call goes on where linkIn does not make it, its call of Go;
// InLinkRet is 0 while no such call is under way. A call in tail position
// of a native callee's code whose callee has no optimized code, which
// goes to the VM's linkTail (Encoding's LinkTailRoutine), is such a call
// of its caller's, made in the callee's place: InLinkRet the continuation
// of the call that called the callee, InLinkFail the tail call's exit.
// Native code reaches them through the context's In.
type InWords struct {
	LevelArg                               uintptr
	InNC, InPrevNL, InPrevL                uintptr
	InDepth0, InDepth, InLazy0, InTop0     uintptr
	InBaseTop, InJitCtx, InShared, InRunAt uintptr
	InLive, InCmpSt, InCmpStage, InFramed  uintptr
	InCmpWay                               uintptr
	InSnap, InLinkRet, InLinkFail          uintptr
	// InLevel holds the words of the level a call into the handlers is
	// made from (the VM's jitIn, its native Call, linkIn and linkTail)
	// that code beneath the call may write in its context, from the
	// call's set-up to its end, which writes them back (InLevelWords):
	// its GoState, GoResume, GoSite, GoStatus, Locals, Stack, Code,
	// CallState and ExitKind, in that order. None is a pointer the
	// collector needs here: descriptions and code addresses the code
	// holds, addresses in the VM's stack, ids and counts.
	InLevel [9]uintptr
	// Kept is the level's header words as whatever expanded its frame --
	// an exit of its code, ApplyExit, ExpandCall -- found them, read
	// before it laid the interpreter's frame over them (KeptDisp, Go's
	// jit.KeepHeader).
	Kept HeaderKept
	// RootArgc and RootArgs hold the arguments of the run's own root level
	// entered by Go (the VM's jitForwardEntry), separate from Context.Argc
	// and Context.Args which native calls in the run share as a transit
	// buffer to each callee's callEntry/tailEntry.
	RootArgc uint64
	RootArgs [MaxGoArgs]GoArg
	// InSave is where linkIn and linkTail keep the registers of the
	// optimizing tier's code they may give back (the VM's linkSaved), and
	// linkTail the context's words it changes, until they make the call.
	// InSaveF is where linkTail keeps the float registers of the code
	// (the VM's linkSavedX), which an exit it goes back to may read. Both
	// last, so that the words before them keep their offsets, and the code
	// that reads those its encodings.
	InSave  [InSaveWords]uintptr
	InSaveF [InSaveWords]uint64
}

// HeaderKept is a level's header words kept apart from its frame (InWords'
// Kept): each word w at KeptDisp(w) past the InWords, the pointers into Go's
// memory (GoRef) where Go's collector sees them. Valid says they were kept,
// of the level
// whose window was at Locals and whose code was Code (Context's Locals
// and Code then, Code marked CodeKept in both), whose frame a native call
// entered with its parameters alone: they are its header while the
// context names that level and its frame is expanded (the VM's
// jitExpanded), until native code goes on in the level, which Go has
// it do with the header put back in its frame, or enters the context
// anew.
type HeaderKept struct {
	Refs   [NumLevelWords]unsafe.Pointer
	Nums   [NumLevelWords]uint64
	Valid  uint64
	Locals uintptr
	Code   uint64
}

// CodeKept, in a context's Code, says the level's header has been kept
// apart from its frame (HeaderKept) since native code last entered the
// context: whatever keeps the header sets it, in the context and in the
// copy, and the next entry of native code in the context, which stores
// its code's id, clears it. A copy whose Code is not the context's is
// then no level's header: a level whose frame an exit expanded, and which
// Go finished or unwound, does not leave its copy to answer for the frame
// of the next native call made at the same window to the same code.
const CodeKept = 1 << 63

// CodeID is the id of the code c names (Code), without CodeKept.
func (c *Context) CodeID() uint64 { return c.Code &^ CodeKept }

// Native code whose budget of back edges and entries is spent, with nothing
// having cut it, gives itself another, EdgeBudget, in place of a call of Go,
// for a while after the last poll (mir's edgeSpare). Time says how long, by the
// processor's counter, not turns: Go's collector waits for native code to come
// to a poll, and a turn may take a nanosecond or, missing the cache, a hundred.
// So a loop of long turns polls at every budget.
//
// The poll's code leaves the counter's low half, its lowest bit set, in the
// runtime's stamp, a uint32 EdgeStampDisp from the counter of back edges
// (Context.BackEdges), and Go leaves it there where it finds nothing to do; it
// is 0 where the next spent budget is a poll, as whatever makes a check due has
// it. The clock's credit, an int, is EdgeCreditDisp from the counter.
//
// EdgeTicks is the while in ticks of amd64's time-stamp counter, 28
// microseconds at 3.6 GHz, and EdgeTickShift what arm64's virtual counter's
// frequency is shifted by for its, 31 microseconds. Fewer than EdgeTickLeast
// ticks since the stamp are no budget's time: a counter that stands still, or
// is too coarse to tell, gives none.
const (
	EdgeBudget    = 1024
	EdgeTicks     = 100_000
	EdgeTickShift = 15
	EdgeTickLeast = 2

	EdgeStampDisp  = -4
	EdgeCreditDisp = 40
)

// The clocks of Encoding's EdgeClock: none, by which every spent budget is a
// poll; the processor's; and, for tests, one that stands still, one of steps
// longer than the while, and one that goes by the clock of back edges' credit,
// so that a poll comes after so many budgets, the same in every run: after one
// or two more, each back edge 1<<EdgeCreditShift ticks.
const (
	EdgeClockNone = iota
	EdgeClockCounter
	EdgeClockStopped
	EdgeClockCoarse
	EdgeClockCredit

	EdgeCreditShift = 6
)

// C2Span is the most turns a C2 loop goes between charges of its count
// (Context's C2Due), which keeps its due turn an int32 of its turns'.
const C2Span = 1 << 20

// c2Call and c2Charged are C2Turn's marks: a loop's call of Go has left its
// turn there, and Go has charged it (C2Take) and owes the due turn
// (C2Give).
const (
	c2Call    = 1 << 32
	c2Charged = 1 << 33
)

// C2Take charges the turns of a C2 loop's call of Go, from c's C2Base to
// the turn in C2Turn, to the counter, before Go reads it, and makes that
// turn the base.
func (c *Context) C2Take() {
	if t := c.C2Turn; t&c2Call != 0 {
		i := int32(uint32(t))
		*c.BackEdges -= int(i) - int(int32(uint32(c.C2Base)))
		c.C2Base, c.C2Turn = uint64(uint32(i)), c2Charged
	}
}

// C2Give sets c's due turn (C2Due) from the counter as Go leaves it, where
// C2Take charged a call's turns, as Go goes back into the loop's code.
func (c *Context) C2Give() {
	if c.C2Turn&c2Charged != 0 {
		c.C2Turn, c.C2Due = 0, uint64(uint32(C2DueAt(int32(uint32(c.C2Base)), *c.BackEdges)))
	}
}

// C2DueAt is the due turn of a C2 loop whose count was last charged at
// turn base, the counter then m: the turn a memory poll would find the
// count spent at -- the next, where it is spent already -- or C2Span turns
// on, whichever comes first, and no turn past the last an int32 holds.
func C2DueAt(base int32, m int) int32 {
	due := int64(base) + int64(min(max(m, 1), C2Span))
	return int32(min(due, math.MaxInt32))
}

// KeptDisp is the displacement past a level's InWords of its kept header
// word w (HeaderKept), the one layout the exits' copy (mir's keepHeader)
// and Go's (jit.KeepHeader) write and Go reads.
func KeptDisp(w LevelWord) int32 {
	base := int32(unsafe.Offsetof(InWords{}.Kept))
	if w.GoRef() {
		return base + int32(unsafe.Offsetof(HeaderKept{}.Refs)) + int32(w)*8
	}
	return base + int32(unsafe.Offsetof(HeaderKept{}.Nums)) + int32(w)*8
}

// OffKeptValid, OffKeptLocals and OffKeptCode are the displacements past
// a level's InWords of its kept header's Valid, Locals and Code.
var (
	OffKeptValid  = int32(unsafe.Offsetof(InWords{}.Kept)) + int32(unsafe.Offsetof(HeaderKept{}.Valid))
	OffKeptLocals = int32(unsafe.Offsetof(InWords{}.Kept)) + int32(unsafe.Offsetof(HeaderKept{}.Locals))
	OffKeptCode   = int32(unsafe.Offsetof(InWords{}.Kept)) + int32(unsafe.Offsetof(HeaderKept{}.Code))
)

// KeepAt is the keep cell of the level's frame at slot past its operands'
// first (GoCallState's Keep, Context's GoKeep, ExitFrame's KeepBase): where
// the code keeps a value past its call of Go, and Go writes the call's
// result. A slot of the frame in the VM's stack, which the engine heap's
// collector visits as it does the frame's other slots, and whose stores
// need no barrier. The frame's
// operands' first is the context's Stack while the code runs; Go reads a
// cell before it readies a frame a native call entered with its parameters
// alone for the interpreter (the VM's jitRegExpanded).
func (c *Context) KeepAt(slot int) *Slot {
	return (*Slot)(unsafe.Add(c.Stack, slot*int(unsafe.Sizeof(Slot{}))))
}

// CallRecords are the level's Records records.
func (c *Context) CallRecords() []Record {
	if n := c.Records; n <= MaxRecords {
		return c.Record[:n]
	}
	return c.LongRecords
}

// MakeCallRecords gives the level n records, for Go to write.
func (c *Context) MakeCallRecords(n int) []Record {
	c.Records, c.LongRecords = uint64(n), nil
	if n <= MaxRecords {
		return c.Record[:n]
	}
	c.LongRecords = make([]Record, n)
	return c.LongRecords
}

// FrameOffset is where a word of the level's frame off bytes past its
// operands' first (Context's Stack) is as GoCallArg's At and From say: the
// complement of off, negative, apart from the offsets into the context
// (Context.Word). A spill slot is one (mir's spillDisp).
func FrameOffset(off int32) int32 { return ^off }

// Word is the address of the word at GoCallArg's At or From: off bytes
// into c, or, for a negative off, ^off bytes past the frame's operands'
// first (FrameOffset).
func (c *Context) Word(off int32) unsafe.Pointer {
	if off >= 0 {
		return unsafe.Add(unsafe.Pointer(c), off)
	}
	return unsafe.Add(c.Stack, ^off)
}

// GoArg is an operand of a call of Go (Context.GoArgs): Num a value's word,
// and Ref, for the few calls that take one, the address of what Go has -- a
// pool, a cell of a cache -- as an integer. Whatever else a call's operand is,
// its Ref is what the slot had.
type GoArg struct {
	Num uint64
	Ref uintptr
}

// MaxGoArgs is how many operands a call of Go takes: a call's (ssa.GoCall)
// function, receiver and up to fourteen arguments -- a function a script
// compiled to JavaScript passes its state to, as EarleyBoyer's deriv_trees
// takes nine, had left native code at every call with eight.
const MaxGoArgs = 16

// GoCaught is the GoStatus Go gives a call of Go whose throw the frame's
// handler takes, while it runs it, reporting that it did not make the
// call: the call goes on at its catch continuation (GoCallState's Catch),
// what was thrown in its keep cell. A call Go makes is never asked it.
const GoCaught = 2

// GoCallState is a call of Go from native code as data (Context.GoState):
// its GoOp and GoKeep; for a call (GoCall), the exit's PC and depth it
// had written (SetsPC); and its operands, which Go reads into GoArgs as
// the call starts, where its code keeps them still -- the registers the
// call's routine saved (Context.Regs, XRegs), spill slots, constants --
// but for those Args says the call wrote itself (GoCallArg). If Go does nothing
// (GoStatus 1) and Fail is not 0, the call goes on Fail bytes past where
// it would have (GoSite): at its refusal's code, so that the call tests
// nothing. Where what the call ran threw and the frame's handler in force
// at the call takes it -- Go says so with GoStatus 2, what was thrown in
// the call's keep cell -- and Catch is not 0, the call goes on Catch bytes
// past where it would have: at its code's continuation at the handler
// (mir's catchStub), which writes the frame, gives the handler's register
// what was thrown and goes on at the handler's entry, never leaving
// native code. NumOffset is the encoding's, and
// True, False and NaN its words for booleans and the canonical NaN, for
// Go to read the operands with no more than the description.
type GoCallState struct {
	Op, Keep uint64
	// PC is written for every call, SetsPC for one whose PC, and Depth, Go
	// goes by. In a call without it, PC and InlinePC are read by the heap
	// profiler alone (the VM's jitStackFrames), to name what allocates: PC is
	// then the instruction of the code's own, and InlinePC, for a call inside
	// an inlined callee, one more than that of the callee's, 0 for a call of
	// the code's own, Inline 0 in both. A call made for no instruction's value
	// has 0 in both.
	PC, Depth uint32
	SetsPC    bool
	// Room, for an operator's or a comparison's routine (GoStubCompare),
	// is how many frames past the level's own the frames of a conversion
	// it answers with none may be, for the routine to ask whether they are
	// within the frame limit; 0 where the code's start has asked, once for
	// the level (ssa.Func's FrameLevels).
	Room  uint8
	Fail  int32
	Catch int32
	// Enc is the encoding the code was compiled for, shared by its calls
	// and exits (ExitFrame's Enc): Go reads the operands' words by it. A
	// call's state had kept its offsets and constant words, 36 of its 144
	// bytes.
	Enc  *Encoding
	Args []GoCallArg
	// BigScore is, for a BigInt's operator (Encoding's BigFast), the VM's
	// leaf's account of what it made and what it left to Go's call, which
	// costs more for having been tried; BigOff, set once the leaf has
	// left most, sends the call to CallGo from then on, as V8's feedback
	// gives up a speculation that does not pay.
	BigScore int32
	BigOff   bool
	// LeafSeen marks a call the VM has made without a frame, a leaf's,
	// and noted for the code's next compile (ssa.LeafFeedback), which
	// makes it a call of its own (ssa.GoLeaf): once a call. A call of a
	// Math function, no leaf, is so marked by its first, which the VM
	// makes with a frame.
	LeafSeen bool
	// Unused, for a leaf's call (Leaf), says that nothing reads its result
	// but, at most, whether it is truthy (ssa.CallSite's Unused): the leaf
	// may give back, for an object it would make, another that nothing
	// else reaches. It is beside the flags above, with which it takes a
	// word, where it had taken one of its own.
	Unused bool
	// Inline, for a call (GoCall) inside an inlined callee (ssa's
	// InlineState), is the callee's closure's address, and InlinePC the PC
	// in it of the instruction the call makes, whose names and caches are
	// its closure's: PC and Depth are its caller's at the call. Go makes
	// such a call only where it needs no frame of the VM's -- none of the
	// inlined frames has one -- and refuses any other, which leaves, the
	// exit making the frames (ssa.InlineState). 0 for a call of the code's
	// own.
	Inline   uintptr
	InlinePC uint32
	// Reuse, for a leaf's call of exec whose array may be made again in
	// the memory of the call's last (ssa.CallSite's Reuse), is the VM's
	// description of the call's site, its low bit set where the array's
	// pieces may be made again too; 0 for any other. It takes the word
	// InlinePC leaves.
	Reuse uint32
	// Leaf, for a leaf's call (ssa.GoLeaf), is the address of the leaf's
	// function object, which the code checked the call calls and holds
	// while it runs (ssa.CallSite's Leaf): Go takes the function from
	// here, and the code passes no operand for it. LeafForm is the VM's
	// own: what it made of the call at its first, which it keeps here for
	// the calls after -- a leaf's form, or, for a comparison
	// or an operator's (GoCallCompare, GoCallOperate), its caches, which
	// the VM's native routine of both reads.
	Leaf     uintptr
	LeafForm unsafe.Pointer
	// Give, for a leaf's call of a RegExp literal's RegExp that nothing
	// else reaches (ssa.CallSite's Give), is the address of the literal's
	// ObjectPool, which Go gives the RegExp back to once the leaf has
	// returned.
	Give uintptr
	// Rehome, for a poll at a loop's back edge (ssa.GoPoll) whose frame
	// Go may bring up to date there, is what it writes; nil for any other
	// call.
	Rehome *Rehome
	// JITInSeen, for a call of a function, is the functions Go has made
	// the call's site's calls of (JITInSeen), which the VM's jitIn
	// compares the callee's with: a call of one it may make by the
	// handlers, where Go learns nothing; of any other, the call of Go it
	// is, which learns its target (the VM's jitRegCallSeen) and writes it
	// there. The table is the site's, on its function's template (the
	// VM's closureCode.jitCallFB), the same for every copy of the call a
	// compile makes -- a loop's peeled copy, a callee's inlined in any
	// caller, an on-stack replacement's, the compiles after -- so that Go
	// learns each function once at a site; one of its own where the VM
	// finds no site. Set by the VM as the code is placed (jitWireInSeen);
	// nil for any other call, and until then, which jitIn answers no.
	JITInSeen *JITInSeen
	// Frame is the frame's layout (ExitFrame), which the code's
	// descriptions share: where a captured binding's cells are (its
	// header's Upvalues). Last, so that no offset native code reads moves.
	Frame *ExitFrame
	// Saved is set for a call through the routine that saves every register
	// past the frame's end (mir's savingCall): the stack's top is past the
	// snapshot while Go runs (ExitFrame's Snapshot), its link word below it.
	Saved bool
	// Fixed, for a call of Go of the built-in its site learned (Leaf,
	// GoStubBuiltin), is what the VM found of the site at a call there
	// that it does not find again at the next: GoFixedSettled once the
	// site's learning is done, which nothing undoes for a call of a
	// built-in, and GoFixedTail where the call is in tail position. 0
	// until then. The VM's alone, which native code does not read.
	Fixed uint8
	// Safepoint describes live engine-heap references in saved registers and
	// raw-Ref spill slots while this call of Go is active (Context.FrameMap).
	Safepoint *SafepointMap
}

// GoCallState's Fixed bits.
const (
	GoFixedSettled = 1 << iota
	GoFixedTail
)

// JITInSeen is a call site's functions Go has made its calls of, for the
// VM's jitIn: the addresses of the functions (the VM's
// bytecode.Function), in the order Go made them, as many as a site learns
// targets (the VM's jitCallTargets), the last JITInAny once the site has
// met more. Integers, not references: a function's address reused by
// another once the first is gone only has jitIn make the other's first
// call there, which Go would have learned, and nothing else.
type JITInSeen [4]uintptr

// JITInAny is JITInSeen's last word for a site that has
// met more functions than it holds, past what a site learns: the VM's
// jitIn makes the calls of every function there.
const JITInAny = ^uintptr(0)

// Rehome is what Go writes into a frame at a poll of a loop's back edge
// whose code goes on after it (ssa.GoPoll; jit.Rehome): the frame's
// registers given the values the loop's header has in them, as an exit
// to the header would write them (Desc, its state's description), where
// native code reads nothing of what that overwrites. Native code writes the
// frame only at its exits: a loop that reassigns a register kept the
// entry's object in its slot, unreachable from anything the loop reads, for
// as long as it ran natively.
//
// Marks says, for each of Slots, whether Go leaves the register as it is
// (RehomePinned): a value live at the poll and named by no register of the
// state reads its word from there, or another register's value is the one
// it was entered with, or the code writes the register where the loop
// assigns it.
type Rehome struct {
	Desc  *ExitDescriptor
	Slots []ExitSlot
	Marks []uint8
}

// Rehome's Marks.
const (
	RehomePinned uint8 = 1 << iota
	// RehomeStored marks, in a quickjs_verify build alone, a register the
	// code writes, for Go to check that it leaves it.
	RehomeStored
)

// GoCallArg is a GoCallState's operand, the i'th, laid out for Go to read
// at once (jit.ExpandGoCall). Its word is, by Kind: GoArgNone, the one the
// call wrote to GoArgs[i] itself; GoArgConst, Word; GoArgWord, the word At
// bytes into the Context (a saved register, a spill slot; Context.Word, for
// a slot past Spill's); GoArgF64 and GoArgBool, the double or the boolean
// there, boxed.
type GoCallArg struct {
	Word uint64
	At   int32
	Kind uint8
}

// GoCallArg's kinds.
const (
	GoArgNone uint8 = iota
	GoArgConst
	GoArgWord
	GoArgF64
	GoArgBool
)

// CalleePair, the high bit of a word of CallState's Callees, says the rest
// is the index of a pair of them; no 32-bit engine-heap Object Ref has it.
const CalleePair = ^(^uintptr(0) >> 1)

// CallState is a native call's state as data, as V8's deoptimization data
// describes a call's frame where a safepoint table says what is where: the
// state's PC, depth and site, and the records Go writes the frame with if
// the callee leaves native code (Context.CallState), each found where the
// caller's code keeps it still -- a spill slot, a constant of Frame's, a
// slot of the frame, a keep cell -- or where the call wrote it. The call
// writes only what is nowhere else; Go expands the rest (ExpandCall) into the
// abi.RecordDirect records and the exit's fields the call had written.
type CallState struct {
	PC, Depth uint32
	Site      int32
	// Which says the call's checks write which of its functions they found
	// to the context's CallTarget; with one function and no other, they
	// write none, and it is the first.
	Which bool
	// Through says the call calls its function through
	// Function.prototype.call (ssa.CallSite's Via): the frame Go makes of
	// the callee's level was given one argument less than the call's
	// instruction counts, its receiver among them. In the word's padding,
	// as RecordSlot.
	Through bool
	// RecordSlot is where the call's frame record lies, in slots past the
	// frame's operands' first (Context's Stack): the frame's last four, which
	// nothing the call's state reads may be (jit.ExpandCall checks); which
	// lie at the same place in a frame a native call entered and one Go
	// did, whose registers past the parameters only the latter has
	// (ExitFrame's CallRegs); NoRecordSlot past the slots it can name.
	// Beside Which, in the word's padding, so that no offset past it
	// moves.
	RecordSlot uint16
	// Frame is the frame's layout and the constant words (ExitFrame),
	// which the code's exit descriptions share.
	Frame   *ExitFrame
	Records []CallRecord
	// Callees is, for register code's native call that leaves its
	// function out of its callee's window (ssa.CallSite's ReadsFunction),
	// the function object each of the functions its checks find is, by
	// CallTarget's numbering -- or 0 for one checked by its code, whose
	// object they keep in the context's CallCallee -- which the caller's
	// code keeps alive: what Go gives a frame it makes of the callee's
	// level, as V8 finds a frame's function where it needs it. Nil where
	// the call writes the function to the window's register 0, but for a
	// construction with a class whose code is the class's it extends
	// (ssa.CallSite's Parent): the two do not fit a word, and are a pair
	// past the functions, the class constructed, then the one whose code
	// runs, its function's word here the first's index, CalleePair set
	// (jit.CalledFunctionOf, jit.ConstructedOf).
	Callees []uintptr
	// InlineN of Frame.Inlines from InlineAt on are, for a call made from
	// a callee the code inlined, the inlined frames it is in, the
	// outermost first, the innermost's Kind ExitCalled: Go makes their
	// frames where it needs them, as an exit's description has them made
	// (ExitDescriptor's Inlines); the callee runs in the context next to
	// the caller's, its depth past them.
	InlineN  uint16
	RecRefs  uint16 // number of ref call records written at [RecordsBase, RecordsBase+RecRefs)
	InlineAt uint32
	// Cont is the offset in the code of where the call returns to, its
	// continuation, and Lazy of its lazy prefix, the jump to the code's
	// lazy exit where Go sends the return once the code is invalid: the
	// frame record of the callee's level holds one of them, by which Go
	// finds the call's state (jit's SSACode.CallAt). Last, so that no
	// offset native code reads moves.
	Cont, Lazy uint32
	// Shared is the node of Frame's CallTree with the records the call
	// shares with others, besides Records, or 0: a state of more than
	// MaxRecords slots has the values every call finds in one place there.
	Shared uint32
	// Safepoint describes live raw-Ref spill slots while this native call is
	// suspended on the stack.
	Safepoint *SafepointMap
}

// SharesSlot reports whether slot's record is among those st shares.
func (st *CallState) SharesSlot(slot int) (shares bool) {
	if st.Shared != 0 {
		st.Frame.EachCall(st.Shared, func(rec *CallRecord) { shares = shares || int(rec.Slot) == slot })
	}
	return shares
}

// NumRecords is how many records st has, its own and those it shares.
func (st *CallState) NumRecords() int {
	n := len(st.Records)
	if st.Shared != 0 {
		st.Frame.EachCall(st.Shared, func(*CallRecord) { n++ })
	}
	return n
}

// Inlines are the inlined frames the call is made from (InlineN).
func (st *CallState) Inlines() []ExitInline {
	if st.InlineN == 0 {
		return nil
	}
	return st.Frame.Inlines[st.InlineAt : st.InlineAt+uint32(st.InlineN)]
}

// CallRecord is a CallState's record of one slot, its i'th: its value's word
// where Num says -- an unboxed BigInt's where Num is one's (ExitLoc's IsBig)
// -- or, for ExitNone, the word of the frame's slot At, which the call wrote.
// At is a slot past the frame's operands' first (CallRecordWordAt), one of
// the call's alone, -1 where the call writes none.
type CallRecord struct {
	// Not comparable: nothing compares records, and an equality function
	// made for it would move the code after it (the VM's layout lock).
	_        [0]func()
	Slot, At int32
	Num      ExitLoc
}

// SnapFloat marks a float register among ExitFrame's Snapshot.
const SnapFloat = 0x80

// SnapshotWord is the word of register r -- a float register's where float --
// that a call of Go of the code saved past the frame's end of the level whose
// operands' first is stack (ExitFrame's Snapshot): nil where the code saves no
// such register.
func SnapshotWord(stack unsafe.Pointer, f *ExitFrame, r int, float bool) *uint64 {
	want := uint8(r)
	if float {
		want |= SnapFloat
	}
	for i, x := range f.Snapshot {
		if x == want {
			return (*uint64)(unsafe.Add(stack, (int(f.SnapAt)+i)*int(f.Enc.ValueSize)+int(f.Enc.NumOffset)))
		}
	}
	return nil
}

// SnapshotRead reads the 64-bit word of register r from the register snapshot
// past the frame's end (SnapshotWord).
func SnapshotRead(stack unsafe.Pointer, f *ExitFrame, r int, float bool) (uint64, bool) {
	p := SnapshotWord(stack, f, r, float)
	if p == nil {
		return 0, false
	}
	return *p, true
}

// ExitDescriptor is an exit's frame state as data (an ExitTable exit): the
// slots to write and where each one's value is, the inlined callees'
// frames to describe, and the exit's own kind, PC, depth and site, which
// Go puts in the context once it has written the frame -- the frame as an
// exit's code would have written it, records and all.
type ExitDescriptor struct {
	Kind, PC, Depth uint32
	Site            int32
	// Frame is what every description of the code shares: its slots are
	// those of node Root of Frame's Tree, 0 for none (Slots).
	Frame *ExitFrame
	Root  uint32
	// The frame's locals are at LocalsReg's address, its operands at
	// StackReg's (ExitFrame's layout).
	LocalsReg, StackReg uint8
	// InlineN of Frame.Inlines from InlineAt on are the inlined callees'
	// frames, the outermost first, each in a context of its own past the
	// code's (Inlines): kept in the frame, which the descriptions share,
	// a description is 40 bytes, where a list of its own had made it 64,
	// and each exit inside a callee had made its list.
	InlineN  uint16
	RecRefs  uint16 // number of ref call records written at [RecordsBase, RecordsBase+RecRefs)
	InlineAt uint32
}

// Inlines are the inlined callees' frames the description writes, the
// outermost first.
func (d *ExitDescriptor) Inlines() []ExitInline {
	if d.InlineN == 0 {
		return nil
	}
	return d.Frame.Inlines[d.InlineAt : d.InlineAt+uint32(d.InlineN)]
}

// Slots calls fn with each of the description's slots, in order.
func (d *ExitDescriptor) Slots(fn func(*ExitSlot)) {
	if d.Root != 0 {
		d.Frame.each(d.Root, fn)
	}
}

// each calls fn with each slot of Tree's node off.
func (f *ExitFrame) each(off uint32, fn func(*ExitSlot)) {
	h := f.Tree[off]
	n := h >> 1
	for _, k := range f.Tree[off+1 : off+1+n] {
		if h&1 != 0 {
			fn(&f.Slots[k])
		} else {
			f.each(k, fn)
		}
	}
}

// ExitFrame is what a code's exit descriptions share: the frame's layout
// -- its locals, from a description's LocalsReg's address; the receiver's
// slot, in the context; the captured bindings, through their cells; the
// operands, from its StackReg's address -- and the values' encoding; the
// slots the descriptions write, each once; the nodes that list them for
// the descriptions (Tree); and the constant words their values are
// (ExitConst), each once. A function's slots repeat from exit to exit,
// the same slot at the same register or spill, and its descriptions had
// been as large as its code, each with every slot it writes and every
// field of the layout: five slots in six were another's.
//
// Tree holds the nodes, each a word of its length, n<<1, with 1 for a
// leaf, and its n entries: a leaf's slots' indices in Slots, in order, an
// inner node's children's offsets in Tree. They are the nodes of the
// frame states' slots (ssa's slots.go), which the states share as V8's
// frame states share their StateValues: a description is its state's
// tree, and the nodes it has of another's are the other's. A list of each
// description's every slot had made a function of n values live at once
// and an exit at each of its n instructions take n² of them. Tree[0] is
// the empty node.
type ExitFrame struct {
	FrameLocals, ThisSlot, Locals int32
	// CallRegs and Scratch are how many of the window's registers a frame
	// a native call entered has -- its parameters alone, where its code's
	// start reads no other (ssa.Func's ParamsOnly), else FrameLocals -- and
	// how many scratch slots are past them, below the operands: an exit
	// reads such a frame's operands where its code keeps them, past its
	// parameters, and writes them where the interpreter's frame has them,
	// past every register (ExitFrame's layout, the VM's jit.ApplyExit).
	CallRegs, Scratch int32
	// SpillBase is where the frame's spill slots begin, in slots past its
	// operands' first: slot n's word is the slot SpillBase+n past it
	// (mir's spillDisp; ExitLoc's ExitSpill kinds).
	SpillBase int32
	// KeepBase is where the frame's keep cells begin, in slots past its
	// operands' first, past its spill slots (mir's keepDisp): keep cell k
	// is KeepAt(KeepBase+k).
	KeepBase int32
	// ValuesEnd, RecordsBase, RecRefs, and HeaderBase partition pastStack for
	// precise GC stack tracing of active JIT levels: [0, ValuesEnd) holds the
	// operand and loop slots, then the homes and inlined frames that an exit
	// writes, or Go where script looks at a callee the code inlined
	// (mir's valuesEnd); [ValuesEnd, SpillBase)
	// holds RegHomes; [SpillBase, KeepBase) holds Spills (filtered by
	// SafepointMap); [KeepBase, RecordsBase) holds Keeps; [RecordsBase, HeaderBase)
	// holds call records (first RecRefs are ref records, rest are numbers); and
	// [HeaderBase, SnapAt) holds the level header and frame record.
	ValuesEnd   int32
	RecordsBase int32
	RecRefs     int32
	HeaderBase  int32
	// SnapAt and Snapshot are the register snapshot the code's calls of Go
	// that save every register push past the frame's end while Go runs
	// (mir's savingCall): its first slot, past the operands' first, and the
	// registers it holds in order, a general register by its number, a
	// float register by its number with SnapFloat set; the link word, the
	// frame's end, past them (SnapshotWord).
	SnapAt   int32
	Snapshot []uint8
	// RegHomes is, by register, where the code keeps a register past
	// CallRegs that it reads or writes in memory -- its index past the
	// operands' first -- or -1, nil where none is kept so (mir's
	// layRegHomes): an exit reads such a register there, and writes it
	// to the window, where the interpreter's frame has it.
	RegHomes []int32
	// Header is, by LevelWord, the slot past the operands' first that
	// holds the level's word, or -1 where the code keeps none: Go reads
	// and writes a level's header words there (Context's HeaderAt).
	Header [NumLevelWords]int32
	Enc    *Encoding
	// Kinds is, for typed code, its slots' kinds (ir's SlotValue,
	// SlotI32, SlotF64): a raw slot is written raw -- an int32's bits in
	// its word's low half, a float64's bits (RawWord). Nil otherwise.
	Kinds []uint8
	Slots []ExitSlot
	Tree  []uint32
	Words []uint64
	// Inlines are the inlined callees' frames the descriptions write, a
	// run for each (ExitDescriptor's Inlines), which descriptions alike
	// share. Left out of the frame's JSON, as a dump of the code's
	// descriptions lists each one's (v8bench's -jitcode).
	Inlines []ExitInline `json:"-"`
	// CallRecs are the records native calls' states share, and CallTree
	// the nodes that list them (CallState's Shared), as Tree lists Slots:
	// both nil in a code whose calls' states have no more than MaxRecords
	// slots, each of which lists its own.
	CallRecs []CallRecord `json:"-"`
	CallTree []uint32     `json:"-"`
	// InlineOnly says [0, ValuesEnd) has the slots of inlined frames and no
	// others (mir's inlineOnly): a native call made from none of them
	// (CallState's InlineN zero) leaves nothing there for the collector.
	InlineOnly bool `json:"-"`
}

// EachCall calls fn with each record of CallTree's node off.
func (f *ExitFrame) EachCall(off uint32, fn func(*CallRecord)) {
	h := f.CallTree[off]
	n := h >> 1
	for _, k := range f.CallTree[off+1 : off+1+n] {
		if h&1 != 0 {
			fn(&f.CallRecs[k])
		} else {
			f.EachCall(k, fn)
		}
	}
}

// LevelWord names a word of a level's header, which a level's code keeps
// in its frame, a slot each, past its keep cells and its native calls'
// records (internal/jit/README.md, "The frame"). LevelDepth and
// LevelClosure are its core, the two slots below the frame's last four,
// which its native calls' frame records take: at the same place below the
// frame's end in every code (CoreDisp), where generic code -- the
// handlers, Go's walk -- finds them without the level's code (CoreAt); the
// rest at the code's constants (ExitFrame's Header), each only where the
// code uses it.
type LevelWord int

const (
	// LevelClosure is the level's closure, of the core.
	LevelClosure LevelWord = iota
	// LevelLoop says a loop native code makes of a built-in's call -- a
	// forEach (ssa.ForEachSite) -- is under way in the frame: its kind<<32
	// | 1 plus the offset of its slots past the frame's operands' first
	// (the VM's f.base), where Go finds what it goes on from at an exit;
	// or 0. A word of code with such loops (ssa.Func's Loops), cleared at
	// its entries.
	LevelLoop
	// LevelUpvalues is the address of the function's captured bindings'
	// references: an array of references to their cells, each cell holding
	// the binding's value. Native code only reads them.
	LevelUpvalues
	// LevelOpen counts what closures captured of the frame's locals and
	// is not closed yet, which Go keeps: a scope's end, and a return,
	// call Go to close them only where one is (ssa.GoClose).
	LevelOpen
	// LevelCells is, for code whose captured locals are in cells of their
	// own (ir.Program's Cells), the address of their references, in their
	// locals' order, an array as LevelUpvalues' is, which Go makes at
	// the code's entry (ssa.GoCells). Native code only reads them.
	LevelCells
	// LevelCellsKept, nonzero, says something may hold LevelCells' cells
	// past the code's return, where they would otherwise go back to their
	// pool as it returns natively (ssa.Func's CellsKept).
	LevelCellsKept
	// LevelCallTarget is which of a native call's functions its checks
	// found, by its index among them, which its frame is made for: past
	// them, a function none of them is, which the call makes through its
	// link (CallLink), from the hint table (Hints).
	LevelCallTarget
	// LevelCallCallee is the function object a native call that checks
	// its function (ssa.CallSite's ByCode) found, its address as a
	// word: the caller's operands keep the object alive while the checks
	// and the call read it, its closure, which the callee's level keeps,
	// from then on. A callee that has given its frame to another function
	// keeps neither (jit.CalledFunction).
	LevelCallCallee
	// LevelAwaitJob is 1 where the frame Go entered an async function's
	// code with is its await's job resumed, 0 otherwise: Go sets it
	// before every run of such code, the only code that reads it
	// (ssa.OpAwaitReady).
	LevelAwaitJob
	// LevelThisNum is a derived constructor's this binding (ssa.Func's
	// This), a VM value: the uninitialized value until its super() binds
	// it. Its entries take it from the context's This, which its native
	// caller, or Go's entry, writes for it; its super()s bind it, and Go
	// reads it as the frame's binding (the VM's jitBindThis,
	// jitDerivedFrame).
	LevelThisNum
	// LevelInstanceNum is a derived constructor's instance, the object
	// made for its construction, which its super()s hand on to the parent:
	// from the context's Instance at its entries.
	LevelInstanceNum
	// LevelNewTarget is a derived constructor's new.target, or that of
	// any code that reads new.target (ssa.Func's NewTarget), 0 for undefined,
	// and LevelFunction a derived constructor's function its code runs as: from
	// the context's NewTarget and Function at its entries, read by its super()s,
	// by its reads of new.target (ssa.OpNewTarget) and by Go for the frames it
	// makes of the level.
	LevelNewTarget
	LevelFunction
	// LevelTailFrame, for code with calls of itself in tail position deep
	// in the stack (ssa.OpTailSelf), is 1 where the frame is one such a
	// call may give to the call in place, and LevelFrameThis the address of
	// the receiver's home of a frame Go entered, which such
	// a call writes too, or nil: from the context's TailFrame and
	// FrameThis at its entries.
	LevelTailFrame
	LevelFrameThis
	// LevelArgc, for code that keeps its call's arguments (ssa.Func's
	// FrameArgs), is how many it was called with, which its call entry
	// lays in its frame's argument area past its registers. LevelArgcRef
	// is 0 there, and in a frame Go entered or expanded, which has no such
	// area, an address that says so (the VM's jitNoArgArea).
	LevelArgc
	LevelArgcRef
	// LevelDepth is the level's depth word (DepthWord): its frame depth
	// as the interpreter counts it, DepthShift bits up; its index among
	// its run's levels -- 0 for the run's own, its caller's past one for a
	// native call's callee -- LevelIndexShift bits up; whether a
	// generator's resumption is among those levels up to it (DepthGens);
	// and the low bit set where Go, or the handlers' bridge, entered the
	// code (a run's level). Every entry writes it -- a
	// call entry from the word its caller passes it (mir's depth
	// register): the caller's, its low bit clear, plus CallDepthAdd, or a
	// resumption's, DepthGens set; a
	// call in tail position's the frame's; Go's entry its own. The
	// handlers read it without the level's code (CoreAt). Go finds the
	// level that left native code among its run's by its index, which no
	// walk of the levels below it then gives (the VM's jitLevelViews).
	LevelDepth
	// LevelGenObject and LevelGenCursor are, in the frame of a generator's
	// level a loop's step or a call of next resumed natively (mir's
	// genFrame), the generator and the step's cursor (0 for a call of
	// next), which the step's caller's operands keep alive.
	LevelGenObject
	LevelGenCursor
	// NumLevelWords counts the words.
	NumLevelWords
)

// HeaderAt is the address of the level's header word w, whose code's
// frame layout is f, in the frame whose operands' first is c's Stack; nil
// where the code keeps no such word.
func (c *Context) HeaderAt(f *ExitFrame, w LevelWord) *uint64 {
	return HeaderWord(c.Stack, f, w)
}

// HeaderWord is the address of the header word w of the level whose code's
// frame layout is f and whose operands' first is at stack; nil where the
// code keeps no such word.
func HeaderWord(stack unsafe.Pointer, f *ExitFrame, w LevelWord) *uint64 {
	slot := f.Header[w]
	if slot < 0 || stack == nil {
		return nil
	}
	return (*uint64)(unsafe.Add(stack, uintptr(slot)*uintptr(f.Enc.ValueSize)))
}

// CoreAt is the address of the core word w (LevelClosure or LevelDepth) of
// the level whose frame ends at end -- the stack's top while it runs on
// top, its native callee's window while one runs: two 8-byte slots below the
// frame's last four (32-byte frame record): LevelDepth at -48, LevelClosure
// at -40.
func CoreAt(end unsafe.Pointer, enc *Encoding, w LevelWord) *uint64 {
	off := -48
	if w == LevelClosure {
		off = -40
	}
	return (*uint64)(unsafe.Add(end, off))
}

// CoreDisp is the displacement of the core slot from the frame's end: 48
// bytes (4-slot 32-byte frame record plus 2-slot 16-byte core).
func CoreDisp(enc *Encoding) int32 {
	return -48
}

// ExitSlot is a slot an exit writes: its value's word, from Value. Origin is
// the slot whose value at the code's entry the value is, if it is one's
// (Load: the value is that slot's load). Where a slot is, the description's
// layout says. A function's descriptions had been as much as its code, at
// 64 bytes a slot, the addresses of Slot and Origin among them.
type ExitSlot struct {
	Slot, Origin int32
	Value        ExitLoc
	Load         bool
}

// ExitAddr is where a slot is: Off bytes into the locals or the operands,
// the receiver in the context, or the cell of captured binding Off.
type ExitAddr struct {
	Base uint8
	Off  int32
}

// ExitAddr's bases.
const (
	ExitInLocals uint8 = iota
	ExitInStack
	ExitInThis
	ExitInCell
)

// Context.Loop's kinds, one for each of Array.prototype's methods whose
// calls native code makes loops of: forEach, reduce, map, filter, some,
// every, find and findIndex. A loop's slots are the array, the callback,
// its this -- reduce's accumulator -- the index, the length, the array
// map or filter makes, the element filter or find gave the callback, and
// the callback's result once it has one at the index, the uninitialized
// value before.
const (
	LoopForEach = 1 + iota
	LoopReduce
	LoopMap
	LoopFilter
	LoopSome
	LoopEvery
	LoopFind
	LoopFindIndex
	// LoopSort is sort's by a comparator (ssa's sortCall), which sorts a
	// copy of the elements and writes them back once it is done: any exit
	// inside has Go sort them again from the first, its slots the array
	// and the comparator alone.
	LoopSort
	// LoopKinds is one past the last kind.
	LoopKinds
)

// A loop's kind, in Context.Loop's high half, is one of those in its low
// byte (LoopKindMask), and LoopTyped with it for %TypedArray%.prototype's
// method of that name, the typed array's element type (the VM's) at
// LoopTypedShift: no element is a hole, each one read where the view has
// it, and undefined where it no longer does.
const (
	LoopKindMask   = 0xff
	LoopTyped      = 1 << 8
	LoopTypedShift = 16
)

// ExitLoc is where an exit finds a word: in a register or a spill slot as
// it is, or boxed from a float or a boolean there; a constant, the
// description's word N (Words), or 0 for an N below 0; a slot's address;
// or none (ExitNone). Of a BigInt unboxed in a register or a spill slot, an
// int64 or a uint64, Go makes the value -- a word of its own, or a BigInt in
// the engine's heap where that is too short -- as V8's deoptimizer
// materializes an unboxed BigInt64.
type ExitLoc struct {
	N    int32
	Kind uint8
}

// IsBig reports whether l is an unboxed BigInt's (ExitI64Reg to
// ExitU64Spill), and whether a uint64's.
func (l ExitLoc) IsBig() (big, unsigned bool) {
	switch l.Kind {
	case ExitI64Reg, ExitI64Spill:
		return true, false
	case ExitU64Reg, ExitU64Spill:
		return true, true
	}
	return false, false
}

// ExitLoc's kinds.
const (
	ExitNone uint8 = iota
	ExitReg
	ExitSpill
	ExitConst
	ExitF64Reg
	ExitF64Spill
	ExitBoolReg
	ExitBoolSpill
	ExitSlotAddr
	ExitI64Reg
	ExitI64Spill
	ExitU64Reg
	ExitU64Spill
	// ExitI32Reg and ExitI32Spill are an int32 in a register or a spill
	// slot, its low 32 bits, boxed as the number it is: a number an int32
	// phi carries (ssa's intPhis), which a loop header's state names before
	// its conversion is made, or where it is not made at all.
	ExitI32Reg
	ExitI32Spill
	// ExitSlotWord is the word frame slot N holds: the value the
	// frame was entered with, in a slot no instruction writes, or what a
	// call's save wrote there; or, where the code keeps the slot (a
	// register's home, ExitFrame's RegHomes), a register's own load the
	// code leaves in its home, needing no location (mir's findLazy), which
	// an exit writes to the window. A call's description names it where the
	// value is there already, and the call stores no record of it.
	ExitSlotWord
	// ExitKeepWord is the word of the keep cell at slot N past the frame's
	// operands' first (Context.KeepWord), where a keep or a call other
	// than the one described wrote the value.
	ExitKeepWord
	// ExitObjectReg and ExitObjectSpill are an object's address in the
	// engine's heap, guarded, untagged, in register or spill slot N: the
	// value is the encoding's Object tag over the object's reference.
	ExitObjectReg
	ExitObjectSpill
)

// EntryHome is a register an entry Go makes at slot IR PC PC reads from
// its home (mir's layRegHomes), which Go copies there from the window
// before it enters (jit's SSACode.CopyHomes): register Reg, its home Home
// slots past the frame's operands' first (Context's Stack).
type EntryHome struct {
	PC, Reg, Home int32
}

// ExitInline is an inlined callee's frame an exit, or a native call made
// from it, describes (ExitFrame's Inlines, Context's ExitInlines): its
// closure's address, which the caller's code keeps alive and Go finds
// among those it inlined; its program's locals, past which its operands
// are; 1 plus its receiver's slot, or 0; the function object called,
// which a construction's frame has as its new.target; for a frame that
// keeps its call's arguments (ssa's InlineState Args), 1 plus their
// count, shifted 32 bits, and how far below Base the first is, or 0;
// where it left (Kind, PC, Depth, Site); and Base, where its window is,
// past the first of its level's frame's slots.
type ExitInline struct {
	Closure, Locals, ThisSlot, Callee, Args uint64
	Kind, PC, Depth                         uint64
	Site, Base                              int64
}

// NumConsts is how many words a context holds as constants
// (Context.Consts).
const NumConsts = 8

// ConstWords are the words a context holds as constants, in Consts'
// order: the tags native code makes most, by how many sites a corpus of
// npm packages' code makes each at (with Hole in slot 2 when set for the
// engine heap); then the write-barrier flag's address, which every store
// and keep of a pointer reads before it writes, ten bytes of instruction
// each as an immediate, among the code's hottest.
func (e *Encoding) ConstWords() [NumConsts]uint64 {
	slot2 := e.Uninitialized
	if e.Hole != 0 {
		slot2 = e.Hole
	}
	return [NumConsts]uint64{e.TagObject, e.TagString, slot2, NumberLimit, e.Undefined, e.True, e.False, e.WriteBarrier}
}

// SetConsts fills c's constants from e, which the code run in c was
// compiled for (Context.Consts).
func (c *Context) SetConsts(e *Encoding) {
	c.Consts = e.ConstWords()
	if e.CageBase != 0 {
		c.ObjCageBase = uintptr(e.CageBase - e.TagObject<<3)
	}
}

// Slot is room for a VM value in a context: its word, Num. Ref is spare, a
// pointer Go's collector sees.
type Slot struct {
	Num uint64
	Ref unsafe.Pointer
}

// Offsets of Context's fields, which generated code addresses.
var (
	OffLocals    = int32(unsafe.Offsetof(Context{}.Locals))
	OffC2Turn    = int32(unsafe.Offsetof(Context{}.C2Turn))
	OffC2Base    = int32(unsafe.Offsetof(Context{}.C2Base))
	OffC2Due     = int32(unsafe.Offsetof(Context{}.C2Due))
	OffStack     = int32(unsafe.Offsetof(Context{}.Stack))
	OffBackEdges = int32(unsafe.Offsetof(Context{}.BackEdges))
	OffConsts    = int32(unsafe.Offsetof(Context{}.Consts))
	OffThis      = int32(unsafe.Offsetof(Context{}.This))
	OffGlobal    = int32(unsafe.Offsetof(Context{}.Global))
	OffLexNames  = int32(unsafe.Offsetof(Context{}.LexNames))
	OffGlobalLex = int32(unsafe.Offsetof(Context{}.GlobalLex))
	// OffStringMethods locates Context's StringMethods.
	OffStringMethods = int32(unsafe.Offsetof(Context{}.StringMethods))
	OffCharCode      = int32(unsafe.Offsetof(Context{}.CharCodeAt))
	OffCharStrings   = int32(unsafe.Offsetof(Context{}.CharStrings))
	// OffStringProto, OffStringShape and OffCharCodeAtOffset locate what a
	// string's charCodeAt is read with (Context's StringProto).
	OffStringProto      = int32(unsafe.Offsetof(Context{}.StringProto))
	OffStringShape      = int32(unsafe.Offsetof(Context{}.StringShape))
	OffCharCodeAtOffset = int32(unsafe.Offsetof(Context{}.CharCodeAtOffset))
	OffExitKind         = int32(unsafe.Offsetof(Context{}.ExitKind))
	OffExitPC           = int32(unsafe.Offsetof(Context{}.ExitPC))
	OffExitDepth        = int32(unsafe.Offsetof(Context{}.ExitDepth))
	OffExitSite         = int32(unsafe.Offsetof(Context{}.ExitSite))
	OffRet              = int32(unsafe.Offsetof(Context{}.Ret))
	OffRecords          = int32(unsafe.Offsetof(Context{}.Records))
	OffRecord           = int32(unsafe.Offsetof(Context{}.Record))
	OffSpillTemp        = int32(unsafe.Offsetof(Context{}.SpillTemp))

	OffReturnTo    = int32(unsafe.Offsetof(Context{}.ReturnTo))
	OffRetValue    = int32(unsafe.Offsetof(Context{}.RetValue))
	OffLive        = int32(unsafe.Offsetof(Context{}.Live))
	OffBase        = int32(unsafe.Offsetof(Context{}.Base))
	OffLevel       = int32(unsafe.Offsetof(Context{}.Level))
	OffCode        = int32(unsafe.Offsetof(Context{}.Code))
	OffBounds      = int32(unsafe.Offsetof(Context{}.Bounds))
	OffTailFrame   = int32(unsafe.Offsetof(Context{}.TailFrame))
	OffGiven       = int32(unsafe.Offsetof(Context{}.Given))
	OffFrameThis   = int32(unsafe.Offsetof(Context{}.FrameThis))
	OffJobHead     = int32(unsafe.Offsetof(Context{}.JobHead))
	OffJobCount    = int32(unsafe.Offsetof(Context{}.JobCount))
	OffStackBase   = int32(unsafe.Offsetof(Context{}.StackBase))
	OffStackEnd    = int32(unsafe.Offsetof(Context{}.StackEnd))
	OffStackTop    = int32(unsafe.Offsetof(Context{}.StackTop))
	OffStackHigh   = int32(unsafe.Offsetof(Context{}.StackHigh))
	OffHighSeen    = int32(unsafe.Offsetof(Context{}.HighSeen))
	OffTypedEpoch  = int32(unsafe.Offsetof(Context{}.TypedEpoch))
	OffGlobalEpoch = int32(unsafe.Offsetof(Context{}.GlobalEpoch))
	OffTailReturn  = int32(unsafe.Offsetof(Context{}.TailReturn))
	OffNext        = int32(unsafe.Offsetof(Context{}.Next))
	OffPrev        = int32(unsafe.Offsetof(Context{}.Prev))

	OffExitDesc = int32(unsafe.Offsetof(Context{}.ExitDesc))
	OffRegs     = int32(unsafe.Offsetof(Context{}.Regs))
	OffXRegs    = int32(unsafe.Offsetof(Context{}.XRegs))

	OffExitInlines = int32(unsafe.Offsetof(Context{}.ExitInlines))
	OffInlineFirst = int32(unsafe.Offsetof(Context{}.ExitInlineFirst))
	OffResumeBase  = int32(unsafe.Offsetof(Context{}.ResumeBase))
	OffCallClosure = int32(unsafe.Offsetof(Context{}.CallClosure))
	OffCallPool    = int32(unsafe.Offsetof(Context{}.CallPool))
	OffCallLink    = int32(unsafe.Offsetof(Context{}.CallLink))
	OffCallTable   = int32(unsafe.Offsetof(Context{}.CallTable))
	OffCallThis    = int32(unsafe.Offsetof(Context{}.CallThis))
	OffHints       = int32(unsafe.Offsetof(Context{}.Hints))
	OffMega        = int32(unsafe.Offsetof(Context{}.Mega))
	OffProbeKey    = int32(unsafe.Offsetof(Context{}.ProbeKey))
	OffProbeHash   = int32(unsafe.Offsetof(Context{}.ProbeHash))
	OffProbeBack   = int32(unsafe.Offsetof(Context{}.ProbeBack))
	OffNewTarget   = int32(unsafe.Offsetof(Context{}.NewTarget))
	OffInstance    = int32(unsafe.Offsetof(Context{}.Instance))
	OffFunction    = int32(unsafe.Offsetof(Context{}.Function))

	OffGoOp     = int32(unsafe.Offsetof(Context{}.GoOp))
	OffGoKeep   = int32(unsafe.Offsetof(Context{}.GoKeep))
	OffGoStatus = int32(unsafe.Offsetof(Context{}.GoStatus))
	OffGoResume = int32(unsafe.Offsetof(Context{}.GoResume))
	OffGoSite   = int32(unsafe.Offsetof(Context{}.GoSite))
	OffGoArgs   = int32(unsafe.Offsetof(Context{}.GoArgs))

	OffHost      = int32(unsafe.Offsetof(Context{}.Host))
	OffCallState = int32(unsafe.Offsetof(Context{}.CallState))
	OffGoState   = int32(unsafe.Offsetof(Context{}.GoState))
	OffGoLast    = int32(unsafe.Offsetof(Context{}.GoLast))

	OffGenObject = int32(unsafe.Offsetof(Context{}.GenObject))
	OffNative    = int32(unsafe.Offsetof(Context{}.Native))
	OffRegion    = int32(unsafe.Offsetof(Context{}.Region))
	OffLevelAt   = int32(unsafe.Offsetof(Context{}.LevelAt))
	OffIn        = int32(unsafe.Offsetof(Context{}.In))
	OffExitBack  = int32(unsafe.Offsetof(Context{}.ExitBack))
	// The In words' offsets in InWords.
	OffLevelArg    = int32(unsafe.Offsetof(InWords{}.LevelArg))
	OffInNC        = int32(unsafe.Offsetof(InWords{}.InNC))
	OffInPrevNL    = int32(unsafe.Offsetof(InWords{}.InPrevNL))
	OffInPrevL     = int32(unsafe.Offsetof(InWords{}.InPrevL))
	OffInDepth0    = int32(unsafe.Offsetof(InWords{}.InDepth0))
	OffInDepth     = int32(unsafe.Offsetof(InWords{}.InDepth))
	OffInLazy0     = int32(unsafe.Offsetof(InWords{}.InLazy0))
	OffInTop0      = int32(unsafe.Offsetof(InWords{}.InTop0))
	OffInBaseTop   = int32(unsafe.Offsetof(InWords{}.InBaseTop))
	OffInJitCtx    = int32(unsafe.Offsetof(InWords{}.InJitCtx))
	OffInShared    = int32(unsafe.Offsetof(InWords{}.InShared))
	OffInRunAt     = int32(unsafe.Offsetof(InWords{}.InRunAt))
	OffInLive      = int32(unsafe.Offsetof(InWords{}.InLive))
	OffInCmpSt     = int32(unsafe.Offsetof(InWords{}.InCmpSt))
	OffInCmpStage  = int32(unsafe.Offsetof(InWords{}.InCmpStage))
	OffInCmpWay    = int32(unsafe.Offsetof(InWords{}.InCmpWay))
	OffInFramed    = int32(unsafe.Offsetof(InWords{}.InFramed))
	OffInSnap      = int32(unsafe.Offsetof(InWords{}.InSnap))
	OffInLinkRet   = int32(unsafe.Offsetof(InWords{}.InLinkRet))
	OffInLinkFail  = int32(unsafe.Offsetof(InWords{}.InLinkFail))
	OffInSave      = int32(unsafe.Offsetof(InWords{}.InSave))
	OffInLevel     = int32(unsafe.Offsetof(InWords{}.InLevel))
	OffInSaveF     = int32(unsafe.Offsetof(InWords{}.InSaveF))
	OffNumberSlots = int32(unsafe.Offsetof(Context{}.NumberSlots))
	OffNumberBack  = int32(unsafe.Offsetof(Context{}.NumberBack))
	OffNumberTemps = int32(unsafe.Offsetof(Context{}.NumberTemps))
	OffGenCursor   = int32(unsafe.Offsetof(Context{}.GenCursor))
	OffGenEntry    = int32(unsafe.Offsetof(Context{}.GenEntry))

	OffArgc       = int32(unsafe.Offsetof(Context{}.Argc))
	OffArgs       = int32(unsafe.Offsetof(Context{}.Args))
	OffInRootArgc = int32(unsafe.Offsetof(InWords{}.RootArgc))
	OffInRootArgs = int32(unsafe.Offsetof(InWords{}.RootArgs))

	OffGenSent = int32(unsafe.Offsetof(Context{}.GenSent))

	// OffGoCallBigOff is GoCallState's BigOff.
	OffGoCallBigOff = int32(unsafe.Offsetof(GoCallState{}.BigOff))
)

// ArgcInPlace is set in Context.Argc by a register native caller calling
// LinkEntry of a zero-parameter FrameArgs callee (callRegs == 2): the
// caller has already written the arguments in place at locals[2..2+argc-1],
// so callEntry skips copying them through Context.Args.
const ArgcInPlace = 1 << 30

// ObjectPool is the objects a construction site native code makes, `new
// C(...)`, takes for C's receiver: made by Go as the VM makes them for a
// construction -- C's prototype, its root shape, room for what its body
// adds -- the last Count of Objects, each cleared as native code takes it (but a
// blank string: Encoding's HostNumberPool);
// Proto is the prototype they were made with, which native code compares
// C's own with first. Go fills it when the site leaves native code for
// want of one. A construction known by C's code (ssa.CallSite's ByCode), any
// closure's, takes its objects from the runtime's pools of blank ones, one
// for each room (ssa.CallSite's Rooms), which have no prototype: over their
// layout, that of an object of no prototype and no properties, native code
// writes the one the closure it constructs with starts its objects from
// (mir's constructRoot).
type ObjectPool struct {
	Objects [PoolCapacity]unsafe.Pointer
	Count   uint64
	Proto   unsafe.Pointer
	// Size is how many objects Go makes when it fills the pool, which
	// native code does not read: PoolSize at first, twice as many each
	// time the pool runs out, up to PoolCapacity, and after a collection as
	// many as were taken since the one before (the VM's drainPool).
	Size uint64
	// Source is what Go fills the pool from, the VM's, which native code
	// does not read: one that has it is filled by a call of Go when it runs
	// out (Context's GoOp), native code going on.
	Source unsafe.Pointer
	// Room, for a pool of `new Array(n)`'s arrays, is how many elements
	// each has storage for, holes all, its length 0: native code takes one
	// for an n up to Room -- past PoolSmallRoom, more than half of it --
	// and makes n its length. Want is 1 plus an n that does not fit, past
	// Room or at most half a Room past PoolSmallRoom, that native code
	// asks Go to fill the pool for, at a refill, as V8's code allocates a
	// holey array of a length it checks. Room, for a pool of blank objects,
	// is how many properties each has room for, which native code does not
	// read. Both are 0 in any other pool.
	Room, Want uint64
	// Cells, for a pool of a function's cells (ssa.GoCells), is how many
	// each block has; 0 in any other pool.
	Cells uint64
	// Retargets, for a pool of Object.create's objects, which native code
	// does not read, is how many times in a row its site gave it another
	// prototype before it was filled for the last, the site's however
	// many of its calls the code makes (the VM's jitCreateForm).
	Retargets uint64
	// Refs and ProtoRef hold engine-heap object Refs (uint32) when the pool
	// serves JS objects under the 8-byte engine-heap ABI, avoiding storing
	// compressed Refs in unsafe.Pointer fields.
	Refs     [PoolCapacity]uint32
	ProtoRef uint32
	// Filled is how many objects Go has put in the pool since the last
	// collection, and Drained whether that one made Size what it is, for the
	// next filling (PoolDrained), or for the last (PoolFilledAgain). Native
	// code reads neither.
	Filled  uint16
	Drained uint8
	// Listed is whether the next collection looks at the pool (the VM's
	// jitYoung). Native code that gives an object back has Go list the pool
	// where it is not (regexpgen's giveAndReturn).
	Listed bool
}

// What ObjectPool's Drained says.
const (
	PoolDrained = 1 + iota
	PoolFilledAgain
)

// IterReleased is the offset of a cursor's released byte from its
// iteration state's done byte: the next (Encoding's IterDone).
const IterReleased = 1

// PoolSize is how many objects an ObjectPool is filled with at first, and
// PoolCapacity how many it may hold. A pool that runs out has native code
// leave, and every native caller's level with it (V8 allocates inline,
// from a space the collector refills): a site that constructs much is
// given more at a time.
const (
	PoolSize     = 16
	PoolCapacity = 128
)

// ObjectPool's offsets.
const (
	OffPoolObjects = int32(unsafe.Offsetof(ObjectPool{}.Objects))
	OffPoolCount   = int32(unsafe.Offsetof(ObjectPool{}.Count))
	OffPoolRoom    = int32(unsafe.Offsetof(ObjectPool{}.Room))
	OffPoolWant    = int32(unsafe.Offsetof(ObjectPool{}.Want))
)

// PoolRoomLimit is the most elements a pooled array has storage for
// (ObjectPool's Room): the longest `new Array(n)` the VM makes with its
// holes in dense storage. A longer n's array is its length alone, which
// Go makes.
//
// A room up to PoolSmallRoom is one of the sizes an array's own
// allocation has room for, its array taken for any n up to it; a room
// past it is a power of two, the size class of the n more than half of it,
// and its array is taken for those alone: a shorter n, as a longer one,
// has Go fill the pool again with arrays of n's class (Want), so that a
// pool's arrays have at most twice the room their lengths need.
const (
	PoolRoomLimit = 1 << 16
	PoolSmallRoom = 16
)

// What a context's Live says: a native call's callee runs in it.
const LiveCall = 1

// Exit kinds, written to Context.ExitKind.
const (
	// ExitReturn: Ret holds the result's word.
	ExitReturn uint64 = iota
	// ExitDeopt: a guard failed. The frame holds the state at ExitPC with
	// ExitDepth operands; the interpreter runs from there.
	ExitDeopt
	// ExitHost: the instruction at ExitPC is for Go to run. The frame holds
	// the state before it; native code can be entered again after it.
	ExitHost
	// ExitPoll: BackEdges ran out at a loop header. The frame holds the
	// state at ExitPC, the header, where native code can be entered again.
	ExitPoll
	// ExitTable: an exit that left its frame to Go to write, from
	// ExitDesc and the registers it saved; Go then puts the exit's own
	// kind here. No one but the code that runs native code sees it.
	ExitTable
	// The value of a kind no longer made, kept so that the kinds after it
	// keep theirs.
	_
	// ExitCalled is the kind of the innermost of the inlined frames a
	// native call's state describes (CallState's Inlines) once Go expands
	// it (ExpandCall): the frame left at the call, which its callee
	// answered, the answer Go finishes the frame with. Only Go writes it.
	ExitCalled
	// ExitNative: the level called a callee by the register interpreter's
	// handlers or its baseline code (vm's jitIn), whose frames run above
	// it in the native context its Region names, and something in them
	// left for Go: Go goes on in those frames until the callee's returns,
	// then resumes the level after the call as after a call of Go. The
	// call's own continuation clears it where the callee returns natively.
	ExitNative
	// ExitLazy: a native call returned into code that was invalidated while
	// the call was under way (a dependency it was compiled with broke),
	// at the routine the invalidation set its callee's ReturnTo to (mir's
	// Code.Lazy), which wrote the callee's answer to the callee's context
	// (RetValue): Go writes the level's frame from the call's state
	// (ExpandCall) and finishes the call with that answer in the
	// interpreter, as V8 deoptimizes an activation lazily at its call's
	// return.
	ExitLazy
	// ExitJoinLeft: a deep call's path that joins the code where the
	// stack is shallow found, past the call, a cell the callee wrote that
	// a value the code holds was read from (ssa's OpJoinCheck), and left
	// through the routine ExitLazy's leaves by, with the callee's answer in
	// the callee's context: Go goes on as at ExitLazy, the code still
	// valid.
	ExitJoinLeft
)

// Encoding is how the VM represents a value in memory: an 8-byte NaN-boxed
// word (a float64, a tag, a 50-bit ShortBigInt, or a 0xFFF9 heap reference).
type Encoding struct {
	// Nothing compares encodings: without the field, the compiler made the
	// type an equality function, laid out among the code before the layout
	// lock's anchor XJ, which every field added had grown or moved.
	_ [0]func()
	// ValueSize is the bytes per slot (8); NumOffset is 0.
	ValueSize, NumOffset int32
	// CodeReg is where a script function's template (ClosureCode, below)
	// holds the address of its register code, 0 until it has it.
	CodeReg int32
	// The tags are the high 32 bits of a value, its reference the low
	// ones: a value is of a kind where its high half is the tag's
	// (mir's heapCmpTag), never where the word is.
	HeapRefPrefix uint64
	TagBase       uint64
	TagObject     uint64
	TagString     uint64
	TagSymbol     uint64
	TagHeapBigInt uint64
	TagAccessor   uint64
	TagCell       uint64
	ShortBigBase  uint64
	HeaderKind    int32
	HeaderFlags   int32
	HeaderAux16   int32
	// HeapBigHead is the first word of a new BigInt of one digit on the
	// engine heap, not negative, and HeapBigSize its bytes; 0 where native
	// code makes none.
	HeapBigHead uint64
	HeapBigSize int32
	// CheckRefs has the code trap where what it takes for a Ref has more
	// than one in its register: the code of a heap that checks what is done
	// to it.
	CheckRefs bool
	// PlainStores has no store of the code's tell a barrier, whatever it
	// stores: a fault a test plants, that the heap's own check of what is
	// remembered is to find (heap.Checks).
	PlainStores bool
	// CageBase is the address the engine heap's Refs count from
	// (Context.CageBase), which never changes, for the addresses of objects a
	// compile knows.
	CageBase          uint64
	HeaderAux32       int32
	ObjVals           int32
	ObjValn           int32
	ObjInlineCap      int32
	ArrElems          int32
	ArrLen            int32
	ArrArrayLen       int32
	VAAllocCap        int32
	VAInitLen         int32
	ValueArrayHdrSize int32
	CellValue         int32
	StrLength         int32
	StrByteLen        int32
	StringHdrSize     int32
	KindFlatASCII     uint8
	KindRecordWord    uint8
	RecordWordMask    int32
	RecordWordHdrSize int32
	FuncExtern        int32
	ExternSlotData    int32
	ShapeRecordID     int32
	ShapeLen          int32
	ShapePristine     int32 // a write must invalidate protected methods
	FlagLogged        uint8
	FlagCarded        uint8
	FlagHasExtern     uint8
	CardShift         uint8
	MaxImmixObjSize   uint32
	// A value's word below NumberLimit is a number.
	// These are the words for the primitives that are not numbers.
	Undefined, Null, True, False, Uninitialized, Hole uint64
	// CanonicalNaN is the one NaN a value may hold.
	CanonicalNaN uint64
	// UndefinedCell is the address of a value that is undefined, which
	// nothing writes: the cell of an element a read finds absent, where
	// nothing up the chain has it (ssa.GoElemCell, GoStringAbsent).
	UndefinedCell uint64
	// BigDigits is the byte offset of a HeapBigInt's limb array past its
	// HeapBigIntHeader.
	BigDigits int32

	// What native code reads of an object, at these offsets from the
	// address a slot's reference names (internal/jit/README.md, "Reading the
	// heap in place").
	//
	// ObjectClass is the class byte, ClassArray an array's. ObjectFlags is
	// a flags byte, in which FlagSparse marks an array with elements kept as
	// properties past its dense ones, FlagExt an object of more fields than
	// an ordinary one, as an array and a function are, and FlagData one
	// whose fields have the data ObjectData finds. An array's elements are
	// ArrElems, its length ArrLen.
	ObjectClass, ObjectFlags                  int32
	ClassArray, FlagSparse, FlagExt, FlagData uint8
	// FlagPoly is the bit, in the byte after the flags byte, of an object
	// whose prototype is not its shape's but its first property's value:
	// the first ordinary object made on a prototype (the
	// VM's objPolyProto). 0 for an encoding with no such objects.
	FlagPoly uint8
	// ObjectData is the offset of an object's data in its side fields, an
	// interface.
	//
	// A for...of or for...in loop's cursor is an object of class
	// ClassCursor whose VM iteration state is IterState bytes past it (0
	// where native code does not step one), in the cursor's allocation:
	// the state's byte at IterDone says the loop is done, the pointer at
	// IterArr is the array a for...of walks in place, nil for any other
	// iteration, and the int at IterIdx the next element's index. Native
	// code writes nothing there but that index; as it steps a cursor to
	// its end, the done byte; and as a loop or a pattern closes a cursor,
	// the byte after the done byte (IterReleased), which lets the VM's next
	// cursor over an array take an array's place (the VM's arrCursor).
	//
	// A for...in's cursor has a nonzero byte at IterForIn, and its walk
	// ForInState bytes past the state: the slice of the keys it hands out
	// at ForInKeys, values, the object they are the keys of at ForInObj,
	// the identity of that object's shape (its header's at HeaderAux32) when
	// the keys are its layout's at ForInShapeID (one no object has
	// otherwise), and at ForInIndexKeys the int count of the array indices
	// walked before them, which IterIdx counts too (0 where native code does
	// not step one). Of an ordinary object with a record of its index keys,
	// the first ForInRecKeys keys, an int, are the record's indices, the
	// record at ForInRec, whose dense values are the slice at RecordDense,
	// holes where it has no index, and nil once it is a dictionary -- or,
	// for a record of one word, ForInRec nil, the record's reference at
	// ForInRecRef (0 for an ordElems record), whose word at RecordWordMask
	// has a bit for each index, and the uint64 at ForInRecWord that word as
	// the keys were made: each of its indices is still the object's while
	// the word is still it, a record the object has replaced having none.
	// The int at ForInLayoutEnd is where the keys walked as a layout's names
	// alone end: the keys' count where none is a record's index (an array's
	// indices' count where it walks those), so that a step there is the
	// end, and -1 where some are.
	ObjectData                                    int32
	IterState                                     int32
	ClassCursor                                   uint8
	EdgeClock                                     uint8
	ForInSpare                                    uint16
	IterDone, IterArr, IterIdx                    int32
	IterForIn                                     int32
	ForInState, ForInKeys, ForInObj, ForInShapeID int32
	ForInIndexKeys                                int32
	ForInRec, ForInRecKeys, RecordDense           int32
	ForInRecRef, ForInRecWord, ForInLayoutEnd     int32
	// The room a record's own allocation has for its dense values starts
	// RecordRoom bytes into it. An object keeps its record in a table slot whose value's
	// tag is RecordTag; the object's flags' second byte has
	// FlagRecord set where it has one, FlagWatched where it is a watched
	// prototype (the VM's objElemRecord, objElemsWatched).
	RecordRoom              int32
	RecordTag               uint64
	FlagRecord, FlagWatched uint8
	// A for...in's start (ssa.CallSite's ForIn) finds the keys it hands
	// out where the VM keeps them for an ordinary object's layout, as V8's
	// enum cache is its map's: the layout's side at ShapeSide, nil on most,
	// a shared layout's (the byte at ShapeUnique 0), and on it, at
	// SideForIn, the keys, two slices, values at EnumKeys and atoms at
	// EnumAtoms, nil until a loop has asked for them. The pointer to the
	// first atom of a cursor's walk, one a key, is at ForInAtoms, read only
	// for a key the walk has. A prototype chain a loop found no
	// enumerable key on is one of the realm's (HostRealm, the runtime's
	// pointer to it, abi.Context's Host the runtime) ForInChains entries,
	// ChainSize bytes each: the chain's first object at ChainProto, the
	// one above it right after that, 0 where there is none and the first
	// again where the chain goes on past it, and its validity cell at
	// ChainCell, valid while its byte at CellValid is not 0. The runtime's
	// last for...in cursor, which the next loop takes once it is done, is at
	// HostForInLast (0 where native code makes none), and that one's spare,
	// which it takes where the last is not done, ForInSpare bytes into it.
	// An ordinary object with a record of its index keys of one word, of a
	// shared layout, has its keys where the runtime keeps the last such
	// keys a loop asked for (the VM's dictKeys, at HostDictKeys): the
	// layout at DictShape, the keys at DictKeys (EnumKeys and EnumAtoms
	// within), of a record of one word where the byte at DictWord is not 0,
	// whose bits are the uint64 at DictBits, its place in an object's table
	// the int at DictAt (-1 where the layout's places may move) and its
	// count of indices the int at DictN.
	ShapeUnique, ShapeSide, SideForIn, EnumKeys, EnumAtoms int32
	ForInAtoms, HostForInLast, HostRealm                   int32
	ForInChains, ChainSize, ChainProto, ChainCell          int32
	CellValid                                              int32
	HostDictKeys, DictShape, DictKeys, DictWord, DictBits  int32
	DictAt, DictN                                          int32
	// Primitive prototypes on Realm (from HostRealm), for megamorphic reads
	// on string, number, and boolean receivers (0 where native code does
	// not probe the megamorphic cache for primitives).
	RealmProtoStr, RealmProtoNum, RealmProtoBool int32
	// The runtime's strings of numbers (the VM's numberString), which
	// native code takes a number's from, or makes, as V8's NumberToString
	// takes its preallocated table's and its SmiStringCache's and makes a
	// Smi's string on a miss: at HostIntStrings, a pointer to the strings
	// of the integers below IntStrings, each nil while none has been made;
	// at HostNumberStrings, the number string cache, NumberStrings entries
	// of NumberStringSize bytes -- the last number that missed at
	// NumberStringCandidate, the number's bits at NumberStringKey and its
	// string at NumberStringText -- an integer's entry at its low bits; at
	// HostNumberPool, a pointer to the runtime's ObjectPool of blank
	// strings, each with room for NumberStringRoom bytes from
	// NumberBlockBytes past it, its data pointer there already and ASCII,
	// which a string native code makes is taken from, and which holds it
	// until it is filled again. The offsets are from the context's Host; 0
	// where native code makes no number's string.
	HostIntStrings, HostNumberStrings, HostNumberPool, NumberBlockBytes int32
	// A for...of over a Map's or a Set's iterator has the iterator at
	// IterIter and its next at IterNext, values both; the iterator's data's
	// type word is then MapIterData (0 where native code does not step
	// one): its collection's pointer at MapIterMap, the byte at MapIterKind
	// its kind, MapKeys or MapValues for what native code steps, the byte
	// at MapIterDone whether it is done, and its place in the collection's
	// entries, the int at MapIterAt, the uint32 at MapIterGen the
	// collection's compactions it was found in, the uint64 at MapIterLast
	// the last entry's number. A collection's entries, a key and a value
	// each, are in the array the reference at MapEntries names, the int at
	// MapEntriesLen of them, their numbers, uint64s, at the pointer at
	// MapSeqs; a key whose word is MapDeleted is a deleted entry's. The
	// uint32 at MapGen counts the collection's compactions. Native code writes the place alone.
	IterIter, IterNext                   int32
	MapIterData                          uint64
	MapIterMap, MapIterKind, MapIterDone int32
	MapIterAt, MapIterGen, MapIterLast   int32
	MapEntries, MapEntriesLen, MapSeqs   int32
	MapGen                               int32
	MapKeys, MapValues                   uint8
	MapDeleted                           uint64
	// A for...of over a generator has the generator object at IterIter,
	// an object of class ClassGenerator whose VM generator is GenObject
	// bytes past it, in its allocation (0 where native code resumes
	// none), which native code resumes where it is (ssa.CallSite's Gens).
	// Its closure is the pointer at GenClosure, its receiver the value at
	// GenThis; its values -- its whole register file -- are the slice at
	// GenVals; the uint32 at GenPC is where it goes on, and the pointer at
	// GenRare what few generators need. The pointer at GenSaved is what
	// its suspensions left besides its place, the captures of its
	// registers, nil where none was ever left: native code resumes only a
	// generator with none. Its state is the byte at GenState --
	// GenSuspendedYield, GenExecuting or GenCompleted, or another for one
	// not begun -- the byte at GenStarted is set once its body has begun, and the
	// one at GenDelegating while it is suspended in a yield*. Native code
	// writes its state and its place.
	GenObject                           int32
	ClassGenerator                      uint8
	GenClosure, GenThis, GenVals        int32
	GenCallee                           int32
	GenPC, GenRare, GenSaved            int32
	GenState, GenStarted, GenDelegating int32
	GenSuspendedYield                   uint8
	GenExecuting, GenCompleted          uint8
	// A generator made with room for the cursor of the first loop over it
	// (the VM's generatorLoop) has the byte at GenRoom set until a loop
	// takes it, the cursor's object GenRoomCursor bytes past the
	// generator's, all of it zero till then (0 where native code makes
	// none). Whether a generator iterates as the intrinsics do the VM's
	// cache of it says (its genIterationCache): the pointer at GenIterFrom
	// the prototype the chain is held from, the pointer at GenIterCell the
	// chain's validity cell, whose first byte is set while it is valid, and
	// where next and Symbol.iterator are, an object's pointer at
	// GenIterNextObj and GenIterIterObj and its property's index, an
	// int32, at GenIterNextIdx and GenIterIterIdx.
	GenRoom, GenRoomCursor         int32
	GenIterFrom, GenIterCell       int32
	GenIterNextObj, GenIterNextIdx int32
	GenIterIterObj, GenIterIterIdx int32
	// A typed array is an object of class ClassTypedArray, whose data --
	// which every one has, from before any code sees it -- is its view, in
	// Go's memory: as V8's JSTypedArray holds its data pointer and
	// its length, the address of its first element is the pointer at
	// TypedElems and how many elements are there the int at TypedLength,
	// both of which hold while the uint64 at TypedEpoch is the one the
	// context's TypedEpoch points to. A view detached, or out of its
	// buffer, has 0 elements there (TypedElems nil). Its element type's
	// byte is at TypedKind (the Elem constants), and the byte after it is
	// set when its bytes may not be written, so that the 16-bit word at
	// TypedKind is the element type only for a view that may be written;
	// the byte after that is set when TypedLength is no answer to a read of
	// the typed array's length: a view detached or out of its buffer, whose
	// methods throw, one that tracks a shared buffer's length, which another
	// agent may grow under it, and one given a property of its own named
	// length. TypedEpoch is 0 for an encoding with no typed arrays.
	ClassTypedArray                                uint8
	TypedKind, TypedElems, TypedLength, TypedEpoch int32
	// An arguments object is an object of class ClassArguments, its
	// elements an array's; FlagMapped is the flags byte's
	// bit for a mapped one, whose elements alias its function's
	// parameters, which native code does not read. 0 for an encoding
	// with no arguments objects.
	ClassArguments, FlagMapped uint8
	// A function object made from script is one whose data's type word is
	// FuncData: the pointer at FuncClosure, in the data, is its closure,
	// whose function's address is at ClosureFn and its realm at
	// ClosureRealm; the references of its captured bindings' cells lie in
	// the object, from FuncCaptures on, and past them, in an arrow, the this
	// it captured, at the next multiple of 8 (ExtraThisAt); its
	// shared template at ClosureCode holds its environment at CodeEnv and
	// the address of its register code at CodeReg (above) -- what a native
	// call that checks the function, not the object (ssa.CallSite's
	// ByCode), reads.
	// The byte at FuncBound in the data is not 0 for a function
	// Function.prototype.bind made.
	FuncBound                                                   uint16
	FuncData                                                    uint64
	FuncClosure, ClosureFn, FuncCaptures, ClosureRealm, CodeEnv int32
	// FuncCtorRoot is where a function's data has the pointer to the layout
	// the objects it constructs start from, nil for none made yet: of the
	// prototype at the layout's ShapeProto, which is the function's
	// prototype property's until that is replaced. ShapePoolRoom is where
	// such a layout has the byte that says which of the runtime's pools of
	// blank objects its own are taken from (ssa.CallSite's Rooms): the
	// pool's index, 0 for none.
	FuncCtorRoot, ShapePoolRoom int32
	// A function answers its name and length itself, whatever its layout,
	// while the byte at FuncOwnProps of its data is 0: its length is the
	// int32 at FuncLength, and its name the value at FuncName, once that is
	// not 0 -- before, the VM makes it. Past that they are properties of its
	// table, the length its first unless it was deleted. FuncName is 0 for an
	// encoding with no such functions.
	FuncOwnProps, FuncLength, FuncName int32
	// A closure's hint is the uint32 at ClosureHint of what its template's
	// closures share, at ClosureCode, which indexes the hint table
	// (HintTable). A link is a function's, in its runtime: the
	// address of the code native callers call at LinkEntry, its call entry
	// (CallEntry), 0 for none; the address of its entry at its start,
	// which a call in tail position goes on at in the frame it gives up, at
	// LinkBody, 0 with LinkEntry; the count of their calls at LinkIn; the
	// function's parameters, and its locals and stack together, at
	// LinkParams and LinkFrame; and its flags (LinkCoerce...)
	// at LinkFlags -- each a uint64.
	ClosureCode, ClosureHint, HintSlotSize, HintSlotFn, HintSlotLink int32
	// An arrow's function data has, at FuncExtra, a pointer to what it
	// captured where it was made: at ExtraThisAt, a uint32, where in the
	// arrow itself the this lies, a value, and, at ExtraLexThisRef, the binding of a derived constructor's this it
	// shares, nil for none. That binding holds the value at
	// ThisBindingValue and, at ThisBindingInit, a byte, 1 once a super()
	// has bound it, after which it never changes.
	FuncExtra, ExtraThisAt, ExtraLexThisRef                       int32
	ThisBindingValue, ThisBindingInit                             int32
	LinkEntry, LinkBody, LinkIn, LinkParams, LinkFrame, LinkFlags int32
	// LinkGen is, in a generator's link, the address of its code's entry
	// for a loop's step that resumes it natively (mir's Code.GenEntry), a
	// uint64, 0 for none.
	LinkGen int32
	// Mega says contexts point to a megamorphic cache (Context.Mega).
	Mega bool
	// FlagHTMLDDA is the flags byte's bit for Annex B's [[IsHTMLDDA]],
	// which makes an object == null and == undefined.
	FlagHTMLDDA uint8
	// FlagShared is its bit for an array whose elements an array literal's
	// arrays share, which no store writes in place: a store, push, pop or
	// length's write tests it with FlagSparse, and leaves to Go, which
	// gives the array a copy of its own.
	FlagShared uint8
	// FlagExtensible is its bit for an object properties may be added to,
	// FlagLengthWritable an array's whose length may change.
	FlagExtensible, FlagLengthWritable uint8
	// LengthKey is length's atom, whose write to an array native code
	// makes itself where it shortens the array or leaves it as it is, and
	// a call of Go does the rest; 0 for none.
	LengthKey uint32

	// Math.random's cache (ssa.OpRandomF64): RandomCount is the offset of
	// how many numbers are left in it, an int64, and RandomNumbers of the
	// numbers, float64s, the next at that count less one.
	RandomCount, RandomNumbers int32

	// ExtraRare is, in what an arrow captured (FuncExtra), the pointer to
	// what few functions have, the new.target of a construction it was made
	// in among it: nil for one made in none (ssa.CallSite's
	// MakersNewTarget).
	ExtraRare int32

	// An accessor property's value (ssa.OpAccessorIs) is a reference of tag
	// Accessor to its pair: the reference of the getter's function object,
	// a uint32, at AccessorGetter, the setter's at AccessorSetter, 0 for
	// none.
	Accessor                       uint64
	AccessorGetter, AccessorSetter int32

	// An object's properties: ObjectShape is the offset of its shape
	// pointer, which says where each property is and what it is, and
	// ObjectProps of the pointer to their values, a value each, in order:
	// as many as the uint32 at ObjectPropsLen says. An object with properties has a shape,
	// and their keys and attributes are its: the slice at ShapeKeys, an
	// entry of KeySize bytes each, at the values' positions, with the key,
	// a uint32 atom, at PropertyKey and a flags byte at PropertyFlags.
	// An object's prototype is its shape's too, the pointer at ShapeProto,
	// so that a shape settles it: an object with a prototype has a shape,
	// and one with none and no properties has none, a nil pointer at
	// ObjectShape.
	ObjectShape, ObjectProps, ShapeKeys, KeySize, PropertyKey, PropertyFlags int32
	ObjectPropsLen                                                           int32
	// ObjectRoom is where the room an ordinary object carries for its
	// values starts in the object, where ObjectProps points while it holds
	// them (ssa.Func's Inside); 0 where code never relies on it.
	ObjectRoom int32
	ShapeProto int32
	// ShapeNum is the offset of a shape's number, a uint32, which the
	// caches but the megamorphic one hash a shape by.
	ShapeNum int32
	// A shared shape's first transition: the pointer at ShapeNext, the
	// shape a property added makes -- nil for none -- of the key, the
	// uint32 at ShapeNextKey, and the attributes, the byte at
	// ShapeNextFlags; the pointer at ShapeIndex the shape's index, nil
	// for a table of no more than LinearScan keys, which is searched.
	// PropDefault is the attributes byte of a property an assignment or a
	// literal's field makes.
	ShapeNext, ShapeNextKey, ShapeNextFlags, ShapeIndex, LinearScan int32
	PropDefault                                                     uint8
	CPU

	// WriteBarrier is the address of the byte compiled Go tests before it
	// stores a pointer: the Go runtime's write-barrier flag, set while Go's
	// collector marks. A store of a pointer of Go's into Go's memory goes
	// through StoreRef while it is set, and otherwise stores, as compiled Go
	// does; a store of a value has the engine heap's own barrier instead.
	// The flag cannot change between the test and the store: Go sets it only
	// with the world stopped, which native code, never a preemption point,
	// is not. A call of Go (Context.GoOp) is one, so nothing is taken for
	// the flag across it: every store tests it again.
	WriteBarrier uint64
	// CallGo is where native code jumps to call Go (Context.GoOp): the
	// address of jit's callGo, an assembly routine that, to the Go
	// runtime, the Go function that entered the code called.
	CallGo uint64
	// BigFast is where native code jumps, as to CallGo, for a BigInt's
	// addition, subtraction or product Go makes (ssa.CallSite's Big): the
	// VM's routine that makes it there -- of BigInts of a few words, its
	// result in a block the VM had been given back, as V8's code allocates
	// inline -- and goes on to CallGo for any other. 0 sends every such
	// call to CallGo.
	BigFast uint64
	// LeafFast is where native code jumps for a leaf's call (ssa.GoLeaf),
	// as V8's code calls a fast API function: the VM's routine that applies
	// the leaf from native code with no more than the call needs -- not
	// CallGo's expansion of a description, nor its dispatch of every kind
	// of call of Go. To the Go runtime it is, as CallGo is, a function the
	// Go function that entered the code called. Its inputs are the
	// context's register, the call's description (a *GoCallState) in
	// amd64's RCX and arm64's R17, and where the call goes on in amd64's
	// RAX and arm64's R15; it comes back there, or Fail bytes past it where
	// Go did nothing, with the result's word in amd64's R11 and arm64's
	// R16, and in the call's keep cell, as any call of Go leaves it -- and
	// every register but the context's and the stack's clobbered. 0 sends
	// every such call to CallGo.
	LeafFast uint64
	// GoFast is where native code jumps, as to LeafFast, for any other
	// call of Go whose live registers its site saves (mir's
	// goCallingLive): the VM's routine that reads the call's description
	// and makes the call as CallGo's would, but for the code's own routine
	// and the dispatch through jit.HostCall, and comes straight back, or
	// Fail bytes past, with every register but the context's and the
	// stack's clobbered. Its inputs are LeafFast's. It sets the context's
	// FrameMap for the call, as LeafFast and the routines of GoStubs that
	// take a description do. 0 sends every such call to CallGo.
	GoFast uint64
	// JITIn is where a call of Go that saves every register (mir's
	// savingCall) goes, in place of CallGo, while its level's context has a
	// Region: the VM's routine that calls a callee with no optimized code
	// by the register interpreter's handlers, natively, or goes on to
	// CallGo where it may not (Context's Region). Its inputs are CallGo's,
	// the call's description in GoState and GoSite and GoResume set. 0
	// sends every such call to CallGo.
	JITIn uint64
	// JITInFast is JITIn for a call of a function, a plain one or a
	// method's, that goes to GoFast (mir's goCallingLive), whose inputs
	// are GoFast's; 0 sends every such call to GoFast.
	JITInFast uint64
	// LinkInRoutine is where a native call goes whose callee has no optimized
	// code -- a link with no entry: baseline code, or the interpreter's --
	// where the level's context names a Region: the VM's routine that runs
	// the callee by the register interpreter's handlers on the level's
	// native loop and returns to the call's continuation as a native
	// callee returns (V8's Call builtin jumping to a function's baseline
	// code or InterpreterEntryTrampoline). Its inputs: the context in the
	// context register, the level's window and operands' first in the
	// context (Locals, Stack: frameOut), the callee's window past the VM's
	// stack's top, its function in register 0, a method call's receiver in
	// 1, the arguments from 2; the call of Go to go on to where the
	// routine does not make the call, which it reaches with every register
	// as it was, in the In words' InLinkFail; and, in the scratch
	// registers, the call's continuation and its description (a
	// GoCallState: its kind, arguments' count, PC and keep cell). 0: every
	// such call is that call of Go.
	LinkInRoutine uint64
	// LinkTailRoutine is where a call in tail position goes, in a native
	// callee's code deep in the stack, whose callee has no optimized code:
	// the VM's routine that gives the frame up -- the caller's frame on top
	// again, as the code's return leaves it -- and makes the call as
	// LinkInRoutine makes its caller's call of the code, returning to that
	// call's continuation, which the call's record names. Its inputs: the
	// context in the context register, the level's window and operands'
	// first in the context (frameOut); the call's operands staged in the
	// context's GoArgs, the function first, the receiver next, the
	// arguments past it; in the first scratch register the call's kind
	// (GoCallMethod where it gives a receiver, 0 for undefined) 8 bits up
	// and its arguments' count; and the call's exit in the In words'
	// InLinkFail, where the routine goes on with every register as it was
	// where it does not make the call. 0: every such call is the exit.
	LinkTailRoutine uint64
	// TypedRead and TypedWrite are where the read and the write of a typed
	// array's element go that find no case of its type in line, the process's
	// routines for every type native code makes (internal/jit/baseline's
	// layElemRoutines, which states their registers), and back by the context's
	// GoSite: the second where the site has no type to learn. 0: each such
	// element is Go's.
	TypedRead, TypedWrite [2]uint64
	// GoStubs are where native code jumps for the calls of Go that have a
	// routine of their own (GoStub), as V8's code calls a builtin at its own
	// entry with its descriptor's registers rather than one runtime entry
	// that decodes the call: each the VM's routine that calls the
	// operation's own Go, with no description to read nor dispatch of every
	// kind of call of Go. To the Go runtime each is, as CallGo is, a function
	// the Go function that entered the code called; each comes back with
	// every register but the context's and the stack's clobbered (and
	// arm64's link register kept). What each takes is its GoStub's. 0 sends
	// its calls the general way, GoFast or CallGo.
	GoStubs [MaxGoStubs]uint64
	// StoreRef is where native code jumps to store a pointer of Go's while
	// Go's collector marks, as V8's code calls its write barrier: the
	// address of jit's storeRef, which, as callGo, is to the Go runtime a
	// function the code's Go caller called, and stores with Go's write
	// barrier. Its inputs are amd64's RAX (the word's address), RCX (the
	// pointer) and R11 (where to go on), arm64's R15, R17 and R16; it keeps
	// only the context's register and arm64's link register. Code is
	// compiled only where it is set.
	StoreRef uint64
	// An ordinary object of class ClassObject, whose table has at most
	// MaxScan entries, may be searched for a key, as the VM's own small
	// objects are. A property is plain data when its flags have none of
	// PropNotData, and a plain writable one when they have PropWritable of
	// PropNotWritable. PropUninit marks a binding in its temporal dead zone.
	ClassObject, PropNotData, PropNotWritable, PropWritable, PropUninit uint8
	// ClassProxy is a proxy's class, whose prototype is its handler's to
	// say, which native code leaves to Go; ClassFunction a function's, every
	// object with a function's data.
	ClassProxy, ClassFunction uint8
	// StackRoom is where native code jumps to ask for more of the VM's stack
	// (mir's noRoom): the slot a call needs in amd64's R11, where to make the
	// call again in RAX, and where to go if there is no more in the context's
	// ExitBack; arm64's R16 and R15. It keeps every other register.
	StackRoom uint64
}

// MaxScan bounds the table native code searches for a key.
const MaxScan = 8

// MaxEqualUnits bounds the strings, in UTF-16 code units, native code
// compares by their bytes: it does not poll, and a longer comparison is
// Go's, which the collector can stop.
const MaxEqualUnits = 256

// The element types of a typed array, as its byte at TypedKind says: the
// VM's, which native code reads and writes all but Float16's of. The two
// BigInt types follow.
const (
	ElemInt8 = iota
	ElemUint8
	ElemUint8Clamped
	ElemInt16
	ElemUint16
	ElemInt32
	ElemUint32
	ElemFloat16
	ElemFloat32
	ElemFloat64
	ElemBigInt64
	ElemBigUint64
)

// NumberLimit bounds numbers: a value's word below it holds a number, and
// every tag is at or above it.
const NumberLimit = 0xFFF8000000000000

// A call's GoOp (Context.GoOp): the operation in its low byte, the
// arguments' count in the next, the kind in the next -- a method call's,
// with its receiver below its function, or a construction's; or an
// iterator's step (GoCallStep), its loop's cursor the one operand, the
// result its next value or, done, the uninitialized value; or a
// destructuring's step (GoCallFill), the result undefined once done; or a
// for...of's or a destructuring's cursor made (GoCallForOf) of its one
// operand, the iterable; or a property's read (GoCallGet), of its one
// operand, or write (GoCallSet), of its two, the object and the value,
// which Go makes as the instruction at the call's PC does, its key's atom
// in the high half (GoOpIndexShift); or a typeof's (GoCallTypeOf), of its
// one operand, the result its name; or an instanceof's
// (GoCallInstanceOf), of its two, the object and the constructor; or a
// derived constructor's super(...) (GoCallSuper), of the frame's this
// slot, unbound or not, then its arguments, the result the this it binds;
// or a destructuring's rest element (GoCallRest), of its one operand, the
// cursor, the result the array of what it has left; or a for...in's cursor
// made (GoCallForIn) of its one operand, the object; or an operation Go
// makes (GoCallOp, the lowering's GoOperands), the VM's opcode in the high
// half's low byte and its instruction's A operand in the 24 bits above, of
// the argument count's operands, the top of the stack, which its result
// replaces; or apply_arguments (GoCallForward), f.apply(x, arguments), of
// its three operands, f, apply and x, called with the arguments the frame
// was given (ssa.CallSite's Forward); or register code's instruction at the
// call's PC run whole on the register frame (GoCallWhole, ssa.CallSite's
// Whole), of the registers it reads, its result the one it writes; or a
// loop's step's answer (GoCallStepResult, ssa.CallSite's StepResult), of
// the cursor and the result of its iterator's next native code called,
// the iterator protocol on it, the result as GoCallStep's; or a branch's
// comparison Go makes whole (GoCallCompare, ssa.CallSite's Compare) of its
// two operands, its ir.Operator in the high half (GoOpIndexShift), its
// result a boolean; or an arithmetic, bitwise or shift operator of which an
// operand was an object (GoCallOperate, ssa.CallSite's Operate), its two
// operands -- an immediate among them -- and its operator as a
// comparison's; or a part of a for...of's start or of a cursor's close
// which one in the high half: IterMethod, the iterable's Symbol.iterator
// of its one operand, or IterReturn, the return method of the cursor's
// iterator, each a function written in script that native callers may
// call and a data property gives, or the uninitialized value for anything
// else, which Go then does whole; IterOpen, the cursor of its one operand,
// the iterator the method returned; IterReturned, the protocol on what the
// return method returned, its second operand, for the cursor, its first.
// GoClosurePool is the kind of a closure's (ssa.GoClosure) whose native
// code takes it from a pool, the pool's address the first operand's
// Ref: Go makes it, as it makes any, and fills the pool again if
// it ran out. An entry's cells (ssa.GoCells) taken from a pool are of the
// same kind.
//
// GoOpIndexShift is where a closure's (ssa.GoClosure) is the index of its
// function's constant, a scope's end's (ssa.GoClose) the first local it
// closes, and a comparison's (ssa.GoCompare) or a BigInt operator's
// (ssa.GoArith) its ir.Operator, in the high half.
const (
	GoOpArgcShift  = 8
	GoOpKindShift  = 16
	GoOpIndexShift = 32
	// GoOpFormShift is where an operator's (GoCallOperate) ir.Form is,
	// past its ir.Operator.
	GoOpFormShift = GoOpIndexShift + 8
	// GoOpOwned is the bit in an addition's word (ssa.GoAdd) that says its
	// result may be grown in place (ssa.CallSite's Owned).
	GoOpOwned = 1 << GoOpIndexShift
	// GoOpPrefix selects the right operand of an owned addition.
	GoOpPrefix = 2 << GoOpIndexShift
	// GoOpWindow is the bit in a call's word, of a function, plain or a
	// method's, or of a construction, that says its operands are not in
	// GoArgs but in the callee's window past the VM's stack's top, where
	// the stack's top is while Go runs: the function in its register 0, a
	// method call's receiver in 1, the arguments from 2, as the frame Go
	// makes for the call has them (mir's goCallWindow). A call of more
	// operands than GoArgs holds has it, and a call of a built-in its site
	// learned (ssa.CallSite's GoWindow), which Go calls on the window in
	// place, as V8's code calls a C++ builtin on its arguments on the
	// stack.
	GoOpWindow       = 1 << 24
	GoCallFunction   = 0
	GoCallMethod     = 1
	GoCallNew        = 2
	GoCallStep       = 3
	GoCallFill       = 4
	GoCallForOf      = 5
	GoCallGet        = 6
	GoCallSet        = 7
	GoCallTypeOf     = 8
	GoCallInstanceOf = 9
	GoCallSuper      = 10
	GoCallRest       = 11
	GoCallOp         = 12
	GoCallForIn      = 13
	GoCallForward    = 14
	GoCallWhole      = 15
	GoCallStepResult = 16
	GoCallCompare    = 17
	GoCallOperate    = 18
	GoCallIter       = 19
	GoClosurePool    = 1
)

// The parts of a for...of's start and of a cursor's close Go makes
// (GoCallIter), in the call's word's high half.
const (
	IterMethod = 1 + iota
	IterOpen
	IterReturn
	IterReturned
)

// GoCallOperands is how many operands the call of Go op has, a word of
// ssa.GoCall: the first of the context's GoArgs, unless they are in the
// callee's window (GoOpWindow). It is said here alone. The compiler writes
// as many (mir's goOperands), and as many of GoArgs a collection within the
// call takes for values and Go reads (the VM's jitGoArgsHeld and
// jitGoCallInstr): what lies past them may be a double's bits, or name what
// has died. It panics at a kind that is not here.
func GoCallOperands(op uint64) int {
	argc := int(op >> GoOpArgcShift & 0xff)
	switch op >> GoOpKindShift & 0xff {
	case GoCallFunction, GoCallNew:
		return 1 + argc // the function and the arguments
	case GoCallMethod:
		return 2 + argc // the receiver, the function and the arguments
	case GoCallSuper:
		return 1 + argc // the frame's this slot and the arguments
	case GoCallForward:
		return 3 // f, apply and its first argument
	case GoCallStep, GoCallFill, GoCallRest:
		return 1 // the cursor
	case GoCallStepResult:
		return 2 // the cursor and next's result
	case GoCallForOf, GoCallForIn:
		return 1 // the iterable, the object
	case GoCallGet, GoCallTypeOf:
		return 1
	case GoCallSet, GoCallInstanceOf:
		return 2 // the object and the value, or the constructor
	case GoCallOp, GoCallWhole, GoCallCompare, GoCallOperate:
		return argc // the instruction's, no function before them
	case GoCallIter:
		switch op >> GoOpIndexShift {
		case IterMethod, IterOpen, IterReturn:
			return 1 // the iterable, the iterator, the cursor
		case IterReturned:
			return 2 // the cursor and the method's result
		}
	}
	panic("jit: no count of the operands of a call of Go 0x" + strconv.FormatUint(op, 16))
}

// GoStub is a call of Go native code makes through a routine of its own
// (Encoding's GoStubs), with what it takes in registers of its own.
//
// The Math functions Go computes take no description of the call and are
// never refused, as V8's code calls its ieee754 functions: the operands in
// amd64's X0 and X1 and arm64's F0 and F1 -- one for GoStubMath, which
// function of unaryMath's in amd64's RCX and arm64's R17 (ssa.GoMath's
// operand) -- where to go on in amd64's RAX and arm64's R15, the context in
// its register; the result comes back in X0 or F0. GoStubPow is Math.pow's
// (ssa.GoPow), GoStubMod a remainder of numbers (ssa.GoMod), GoStubAtan2
// and GoStubHypot Math's functions of two (ssa.GoAtan2, ssa.GoHypot).
//
// The others take what LeafFast takes -- the call's description (a
// *GoCallState that describes no operand) in amd64's RCX and arm64's R17,
// where the call goes on in RAX and R15, the context in its register --
// and their operands in the context's GoArgs, as the call's code writes
// them: the routine reads no description of where they are. Each comes
// back there, or Fail bytes past it where Go did nothing, the context then
// as CallGo leaves it (GoOp, GoKeep, GoLast, GoStatus), and its result in
// the call's keep cell. GoStubAppend is a loop's string builder's s += x
// (ssa.GoAppend), GoStubAdd any other + Go makes (ssa.GoAdd), GoStubConcat
// a template's or a concatenation's parts joined (ssa.GoConcat);
// GoStubDelete a property's delete (ssa.GoDelete, GoDeleteStrict),
// GoStubIndexOf a string's or an array's search (ssa.GoIndexOf), GoStubIndex
// and GoStubKeyedWrite a read and a write by a key (ssa.GoIndex,
// GoKeyedWrite), GoStubHas the in operator (ssa.GoHas); and, of a call
// (ssa.GoCall) of a kind Go makes without a frame where that runs nothing
// and throws nothing, by its kind: a property's write (GoCallSet,
// GoStubSet), a for...of's cursor (GoCallForOf, GoStubForOf), a
// destructuring's rest (GoCallRest, GoStubRest), a loop's step
// (GoCallStep, GoStubStep), a for...in's cursor (GoCallForIn, GoStubForIn),
// a branch's comparison Go makes whole and an operator that met an object
// (GoCallCompare, GoCallOperate, GoStubCompare),
// each made with its frame where it cannot be without.
type GoStub int

const (
	GoStubPow GoStub = iota
	GoStubMod
	GoStubMath
	GoStubAtan2
	GoStubHypot
	GoStubAppend
	GoStubAdd
	GoStubConcat
	GoStubDelete
	GoStubIndexOf
	GoStubIndex
	GoStubKeyedWrite
	GoStubHas
	GoStubSet
	GoStubForOf
	GoStubRest
	GoStubStep
	GoStubForIn
	GoStubCompare
	GoStubRegExpExec
	GoStubRegExpTest
	GoStubRegExpReplace
	GoStubRegExpMatch
	GoStubRegExpSplit
	GoStubRegExpSearch
	GoStubRegExpReplaceAll
	GoStubArrayJoin
	// GoStubCharCode is ssa.GoCharCode: the string in GoArgs[MaxGoArgs-1].Ref
	// and its UTF-16 index in GoArgs[MaxGoArgs-1].Num, where to go on in RAX
	// or R15, the context in its register; the code unit comes back in
	// GoArgs[MaxGoArgs-1].Num.
	GoStubCharCode
	// GoStubCall is a call of a function, a plain one's or a method's
	// (ssa.GoCall of kind 0 or GoCallMethod), of no more operands than
	// GoArgs holds, or of its operands in the callee's window (GoOpWindow):
	// what GoFast takes, and goes where GoFast would go.
	GoStubCall
	// GoStubBuiltin is such a call, of its operands in the callee's window,
	// of the built-in its site learned, which the code compiled in
	// (ssa.CallSite's Builtin, GoCallState's Leaf) and found the call's
	// function to be: what GoStubCall takes, Go asking nothing of the site
	// nor of the built-in, and going where GoStubCall goes otherwise.
	GoStubBuiltin
	// GoStubSubstring is a leaf's call (ssa.GoLeaf) of String.prototype's
	// slice, substring or substr, which in the op's high half
	// (GoOpIndexShift: SubstringSlice, SubstringSubstring,
	// SubstringSubstr): what LeafFast takes, and goes where LeafFast would
	// go.
	GoStubSubstring
	// NumGoStubs is how many there are.
	NumGoStubs
)

// The method of a call of GoStubSubstring, in its op's high half.
const (
	SubstringSlice = 1 + iota
	SubstringSubstring
	SubstringSubstr
)

// MaxGoStubs is the room Encoding's GoStubs has, past NumGoStubs, so that a
// routine added changes neither the encoding's size nor the comparison the
// compiler makes of it.
const MaxGoStubs = 32

var _ [MaxGoStubs - NumGoStubs]struct{}

// The VM's object spreads by layout (its copies, the VM's jitCopyFast),
// which native code reads, never writes, before it calls Go for one
// (ssa.CallSite's Copies): 1<<CopyBits entries of CopyEntrySize bytes. A
// spread of a source whose shape -- the pointer at ObjectShape -- is s into
// a target whose shape is f is entry (s's number ^ f's number<<4) &
// (1<<CopyBits - 1), the numbers the uint32s at ShapeNum -- their low bits
// as they are, as MegaSet takes them, shapes made one after another having
// numbers one apart: no multiply's latency after the numbers' loads --
// which makes it where the pointers at CopySrc and CopyFrom are s and f:
// the source's values at the uint32 positions of the slice at
// CopySlots appended to the target's, in order, and the target given the
// shape at CopyTo, as the VM makes it. Where the int32 at CopyRec is not 0,
// the source keeps a record of its index keys at that position less one,
// which the target is given a copy of in a record taken from the pool at
// CopyPool, after its values, as the VM's jitCopyFast makes it.
const (
	CopyBits       = 8
	CopyEntryShift = 6
	CopyEntrySize  = 1 << CopyEntryShift
	CopySrc        = 0
	CopyFrom       = 8
	CopyTo         = 16
	CopySlots      = 24
	CopyRec        = 48
	CopyBlock      = 52 // the slot count when the slots are 0, 1, ... in order, else 0
	CopyPool       = 56
)

// An object pattern's rest the VM made by its source's layout (the VM's
// restLayout), one of the list at SideRest of the layout's side (Encoding's
// ShapeSide), nil for none, which native code reads before it calls Go for
// one (ssa.CallSite's ObjectRest): the addresses of the strings of the keys
// left out, the int32 at RestN of them, at RestKeys, RestMaxKeys at most;
// the next at RestNext, nil at the last; the rest's prototype at RestProto;
// the layout it reaches at RestTo; the source's values it copies, in order,
// those at the int32 positions of the slice at RestSlots, the first ones
// where the int32 at RestBlock, their count then, is not 0; and at RestPool
// an ObjectPool of objects of the layout, their length said, their values
// not given, nil until Go was called for one: native code takes the next.
const (
	SideRest    = 104
	RestMaxKeys = 8
	RestKeys    = 0
	RestNext    = 96
	RestProto   = 104
	RestTo      = 112
	RestSlots   = 120
	RestN       = 144
	RestBlock   = 148
	RestPool    = 152
)

// Where an array of the realm's prototype with no property of its own
// finds its iteration's methods (the VM's jitArrayIter, ssa.CallSite's
// ArrayIter), which native code reads, never writes: the pointers at
// IterCellArray and IterCellIter are the validity cells of the chains from
// Array.prototype and from %ArrayIteratorPrototype%, nil while there are
// none, each valid while its first byte is set; the objects at
// IterValuesObj and IterNextObj hold Array.prototype's Symbol.iterator and
// next at the int32 positions at IterValuesAt and IterNextAt of their
// values, which are the intrinsics where they are the functions at
// IterValuesFn and IterNextFn; and the object at IterProto is
// Array.prototype.
const (
	IterCellArray = 0
	IterCellIter  = 8
	IterValuesObj = 16
	IterNextObj   = 24
	IterValuesAt  = 32
	IterNextAt    = 36
	IterProto     = 40
	IterValuesFn  = 48
	IterNextFn    = 56
)

// The VM's cache of the in operator's answers (its hasCache), which native
// code reads, never writes, before it calls Go for one (ssa.GoHas): where
// the pointer at ssa.Func's HasCache says, 1<<HasCacheBits entries of HasEntrySize bytes, in
// sets of HasCacheWays, 1<<HasCacheWaysLog. A key string's, of pointer
// word k, in an object whose shape -- the pointer at ObjectShape -- is s
// is one of set ((k>>4 ^ s>>4) * HasCacheMul) >> (64 - HasCacheBits +
// HasCacheWaysLog), the entries HasCacheWays*set on, the newest first:
// slotted by address, as V8's stub caches are, and up to HasCacheWays
// keys of one layout keep their entries whatever their addresses. An
// entry answers where the pointer at HasEntryKey is k, the one at
// HasEntryShape s and the one at HasEntryProto the object's prototype, and
// the byte the pointer at HasEntryCell points to, its chain's validity
// cell's flag, is set: the answer is the byte at HasEntryHas, 1 for true.
const (
	HasCacheBits    = 8
	HasCacheWaysLog = 2
	HasCacheWays    = 1 << HasCacheWaysLog
	HasCacheMul     = 0x9E3779B97F4A7C15
	HasEntrySize    = 64
	HasEntryKey     = 0
	HasEntryShape   = 8
	HasEntryProto   = 16
	HasEntryCell    = 24
	HasEntryHas     = 32
)

// The VM's table of the key strings it has handed out with their atoms
// (its keyAtoms), which a for...in's step over an array's indices writes
// and an element read by a key string reads (ssa.Func's KeyAtoms): 1 <<
// KeyAtomsBits entries of KeyAtomSize bytes, in sets of 1 <<
// KeyAtomsWaysLog. A string k bytes into the heap is in set ((k >>
// KeyAtomsAddrShift) * KeyAtomsMul) >> (64 - KeyAtomsBits +
// KeyAtomsWaysLog), whose entries follow each other, in whichever of them
// names it: the uint32 at KeyAtomString is its reference. It names an atom
// where the byte at KeyAtomNone is 0: the uint32 at KeyAtomAtom, an array
// index i where it is AtomIndexTag|i. A string with no entry in its set is
// given the way the byte at KeyAtomNext of the set's first entry says,
// which then moves on to the next way, round: the oldest entry leaves. A
// key's entry is written in that order, its string's reference last; an
// entry of the string already only has its atom and none written.
//
// The VM's strings of the integers below IntStrings (ssa.Func's
// IntStrings), each a reference, 0 while none has been made, are those a
// for...in hands out for an array's indices.
const (
	KeyAtomsBits    = 8
	KeyAtomsWaysLog = 2
	KeyAtomsMul     = 0x9E3779B97F4A7C15
	// KeyAtomsAddrShift is how far a string's offset in the heap is shifted
	// down, to its 16-byte granule, before it is multiplied.
	KeyAtomsAddrShift = 4
	KeyAtomSize       = 16
	KeyAtomString     = 0
	KeyAtomAtom       = 8
	KeyAtomNone       = 12
	KeyAtomNext       = 13
	AtomIndexTag      = 0x80000000
	IntStrings        = 1024
)

// The number string cache's layout (Encoding's HostNumberStrings), and the
// room of a blank string of the runtime's pool (HostNumberPool): an
// int32's sign and ten digits fit.
const (
	NumberStrings         = 64
	NumberStringSize      = 24
	NumberStringCandidate = 0
	NumberStringKey       = 8
	NumberStringText      = 16
	NumberStringRoom      = 16
)

// HeapCell is where typed code's native heap accesses find their heap
// (ssa's OpHeapLoad and OpHeapStore): the address of its first byte and
// its length in bytes, which the VM keeps current as its buffer's bytes
// move or go (a detached heap has a length of 0 and a base that is no
// nil). Native code reads both at each access; the VM's heap begins with
// one.
type HeapCell struct {
	Base, Len uintptr
}

// TableEntry is a function of a function table of typed code, as a call
// through the table calls it natively (ssa.CallSite's Table): the
// function object, the closure whose code the call enters -- the
// function's typed code's -- and the link of that code (Encoding's Link fields). Native code finds the entry
// by the call's index into the table, which validation masks to the
// table's length, rather than by comparing the function with each.
type TableEntry struct {
	Callee, Closure, _, Link uintptr
}

// The offsets of TableEntry's fields, and its size's log2: four words, of
// a uintptr's size, 32 bytes where the JIT is built.
const (
	OffTableCallee  = int32(unsafe.Offsetof(TableEntry{}.Callee))
	OffTableClosure = int32(unsafe.Offsetof(TableEntry{}.Closure))
	OffTableLink    = int32(unsafe.Offsetof(TableEntry{}.Link))
	TableEntryShift = 3 + int(unsafe.Sizeof(uintptr(0)))/4
)

var _ [1<<TableEntryShift - unsafe.Sizeof(TableEntry{})]struct{}
var _ [unsafe.Sizeof(TableEntry{}) - 1<<TableEntryShift]struct{}

// The offsets of HeapCell's fields.
const (
	OffHeapBase = int32(unsafe.Offsetof(HeapCell{}.Base))
	OffHeapLen  = int32(unsafe.Offsetof(HeapCell{}.Len))
)

// ElemSize is the byte size of an element of type kind (ElemInt8 ...).
func ElemSize(kind int) int {
	switch kind {
	case ElemInt16, ElemUint16, ElemFloat16:
		return 2
	case ElemInt32, ElemUint32, ElemFloat32:
		return 4
	case ElemFloat64, ElemBigInt64, ElemBigUint64:
		return 8
	}
	return 1
}

// The slot kinds of typed code (ExitFrame's Kinds), as ir's.
const (
	SlotValue uint8 = iota
	SlotI32
	SlotF64
)

// RawWord is the word a typed code's raw slot of kind k is written
// with, of the value whose word is num: an int32 slot the low 32
// bits of the number's ToInt32 -- a number of a raw int32 is one already
// -- a float64 slot the number's bits, a NaN canonical as a value's is.
func RawWord(k uint8, num uint64) uint64 {
	if k != SlotI32 {
		return num
	}
	f := math.Float64frombits(num)
	if f != f || f >= 1<<63 || f <= -(1<<63) {
		return 0
	}
	return uint64(uint32(int64(f)))
}

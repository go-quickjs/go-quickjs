//go:build amd64 || arm64

// Package baseline is the baseline tier's compiler (internal/jit/README.md,
// "The baseline tier"): a template's register code compiled in one pass to
// amd64 code that runs on the register interpreter's frame, its pinned
// registers and its context, as the native handlers do, and does less
// than they do. It speculates nothing and never deoptimizes:
//
//   - Within a basic block, the number in a frame slot is kept in an XMM
//     register from its first load or definition to the block's end,
//     written back there, before any handler or call of Go, and at a miss
//     (cache). A slot held so is known to hold a number: the checks of it
//     after are not made.
//   - Operands are displacements, constants immediates, and a compare and
//     its branch one compare and a jump.
//   - A property's read and write is a compare of the object's shape with
//     its site's cache entry, read at the entry's fixed address, and a
//     load or a store at the entry's slot: the cache the interpreter fills
//     is the inline cache, and a miss is the handler's, which fills it.
//   - Feedback the interpreter would record again where the template's
//     lattice already has it is not recorded: an instruction whose byte
//     lacks what its fast path would record runs by its handler.
//
// What the compiler does not own -- an operation it has no template for, a
// miss, an exit -- runs by the native handler of the instruction, entered
// with RBX its address and RAX its word, which goes on, by the baseline
// table's resume stub, in this code at the pc it gives. Every pc has an
// entry the stub finds by the pc map: an instruction whose block holds
// slots in registers has an entry that loads them from the frame first,
// and where one is no number -- a site whose code holds a number meeting
// a string, an object or a BigInt -- runs the instruction by its handler,
// so that the rest of the block runs by the handlers, the frame in the
// baseline table, and the block after in this code again. No frame goes
// on in the interpreter's table.
//
// The package imports no part of package vm: vm gives it its layout as
// data (Layout), as abi.Encoding gives the optimizing tier its.
package baseline

import (
	"bytes"
	"errors"
	"fmt"
	"math/bits"
	"os"
	"runtime"
	"strings"
	"sync/atomic"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/crash"
	"github.com/go-quickjs/go-quickjs/internal/jit/propread"
	"github.com/go-quickjs/go-quickjs/internal/jit/zone"
)

// Layout is what the code reads of package vm's private layout: offsets
// in the native context, the objects and the caches, and the table's
// slots, which vm fills from its types.
type Layout struct {
	_ [0]func() // not comparable: no equality function (docs/optimizing.md)
	// The native context's fields (vm's nativeCtx).
	CtxIP, CtxRegs, CtxTable, CtxIC, CtxBudget, CtxTagBase, CtxStore, CtxObjBits, CtxNF int32
	// CtxStrBits and CtxEmptyStr are the context's words of a string's
	// tag and of the empty string.
	CtxStrBits, CtxEmptyStr int32
	// AtomLength is the atom of "length".
	AtomLength uint32
	// ClassCursor is a for-of's cursor's class; ItDone, ItArr and ItIdx
	// its iterState's done, its dense array and its index.
	ClassCursor          uint8
	ItDone, ItArr, ItIdx int32
	// StrAux and StrASCII are a String's code units (a flat string's not
	// ASCII, where made) and its flag of ASCII; FDElemOp and FDBound a
	// function's data's built-in kind and its flag of a bound function;
	// ElemStrCharCodeAt String.prototype.charCodeAt's kind.
	StrAux, StrASCII, FDElemOp, FDBound int32
	ElemStrCharCodeAt                   uint8
	// The context's word of the top frame's closure, and a closure's
	// upvalues (a slice).
	CtxCl, FuncCaptures int32
	// An object's shape and values, a cache entry's size, own shape and
	// slot index.
	ObjShape, ObjValp, CacheSize, CacheOwnShape, CacheIdx int32
	// A cache entry's other fields, a validity cell's flag, and the
	// context's scratch word a value is kept in across a barrier's store.
	CacheShape, CacheGetter, CacheCell, CacheP1, CacheP2, CacheS1, CacheS2, CellValid, CtxScratch int32
	// CtxBLX is the context's room for the cache's XMM registers while
	// the barrier's routine runs; CtxNaN, CtxTrue, CtxFalse and CtxUndef
	// its words of the canonical NaN, true, false and undefined.
	CtxBLX, CtxNaN, CtxTrue, CtxFalse, CtxUndef int32
	// CtxAbsentObj is the context's address of the object that stands for
	// the holder of a property that is nowhere, its first value undefined.
	CtxAbsentObj int32
	// CtxEpoch is the context's address of the runtime's global epoch,
	// and ObjValn an object's count of values.
	CtxEpoch, ObjValn int32
	// An addition's: a cache entry's transition, the context's transition
	// of a setter's entry, an object's room for values and flag of being
	// extensible, a shape's index, and the most values a shape of no index
	// has.
	CacheNext, CtxSetterNext, ObjValc, ShapeIndex int32
	// ShapeNum is a shape's number, a uint32, which the shared cache
	// hashes it by.
	ShapeNum        int32
	FlagExtensible  uint16
	LinearScanLimit int32
	// CtxNull is the context's word of null, and FlagHTMLDDA the flag of
	// an object that is == null.
	CtxNull     int32
	FlagHTMLDDA uint16
	// A typed array's: the context's type word of its data and address of
	// the views' epoch, the object's data (its extension's, past it), the
	// data's elements, length, epoch and kind, the flag of an object with
	// data, the class, the element lattice's bit, and the kinds' values.
	CtxTypedEpoch, ObjExtData, TData, TLength, TEpoch, TKind int32
	FlagHasData                                              uint16
	ClassTyped, ElemTyped                                    uint8
	// FlagShared is the flag of elements an array shares with a literal's
	// others until one is written.
	FlagShared uint16
	// ElemWroteTyped, ElemWroteKind and ElemWroteSeveral are an element
	// write's lattice bits: a typed array met, its kind plus one, and
	// more than one kind met.
	ElemWroteTyped, ElemWroteKind, ElemWroteSeveral uint8
	// An append's: the flags of an array whose length may be written and
	// of an object whose prototype is in its table, a shape's prototype, an
	// index's flag of index keys, and the class of an ordinary object.
	FlagLengthWritable, FlagPolyProto uint16
	ShapeProto, IdxIndexKeys          int32
	ClassObject                       uint8
	// The realm's shared cache of reads that have given up their own
	// (megamorphic): the context's runtime pointer and the realm's offset
	// from it, the realm's cache, an entry's size and fields, the cache's
	// index bits, a cache entry's fill count and the count at which a site
	// gives up.
	CtxRT, RtRealm, RealmShared, SharedSize                         int32
	SharedShape, SharedP1, SharedP2, SharedS1, SharedS2, SharedCell int32
	SharedKey, SharedIdx, SharedBits, CacheFills                    int32
	MaxFills                                                        uint8
	// RtEdgeCredit is, from the context's runtime pointer, the runtime's
	// credit of back edges, which a budget thrown away is taken off
	// (vm's setBackEdges).
	RtEdgeCredit int32
	// An own table's scan: a shape's keys (a slice), a key's size, atom
	// and flags, and the flags of a key a scan answers nothing of.
	ShapeKeys, KeySize, KeyKey, KeyFlags int32
	KeyOdd                               uint32
	// An index's lookup: the index's recent keys and its slots (a
	// slotTable's entries, a slice), a key's flag of deleted, the slots'
	// home multiplier and shift, and an empty slot's position.
	IdxRecent, IdxSlots                   int32
	KeyDeleted                            uint32
	SlotHomeMul, SlotHomeShift, SlotEmpty int32
	// A write's: a key's flags of writable and of a binding compiled code
	// took as constant (vm's propTaken), which is Go's to write, and a
	// shape's of a layout RegExp's fast paths trust.
	KeyWritable, KeyTaken uint32
	ShapePristine         int32
	// The realm's cache of additions: the realm's set of them, an entry's
	// size, key, depth, shapes from and next, prototypes and their shapes,
	// and the log of its ways.
	RealmDeep, DeepSize, DeepKey, DeepN, DeepFrom, DeepNext, DeepUp, DeepShapes, DeepWaysLog int32
	// A primitive's method: the context's offsets in the realm of its
	// string and number prototypes and of its cache of their properties, a
	// cache entry's size and fields, and a string's kind.
	CtxProtoStr, CtxProtoNum, CtxPrimProps, PrimSize, PrimKey, PrimIdx, PrimProto, PrimShape int32
	KindString                                                                               uint8
	// A string's text (a Go string: its bytes, its length) and its left
	// part, which a rope has.
	StrS, StrLeft int32
	// typeof's: the context's type words of a function's and a proxy's
	// data, and the bit of a jtypeof's X that says the jump is taken
	// where the type is the one named.
	CtxFuncType, CtxProxyType                                                     int32
	CmpTrue, KindUndefined                                                        uint8
	ElemF64, ElemI32, ElemU8, ElemU8C, ElemF32, ElemU32, ElemI16, ElemU16, ElemI8 uint8
	// ElemBigI64 and ElemBigU64 are the BigInt element types, and ElemF16
	// Float16Array's, whose elements are the handlers'.
	ElemBigI64, ElemBigU64, ElemF16 uint8
	// A cache entry's polymorphic entries, their count and where they
	// begin.
	CachePoly, PolyN, PolyEntries int32
	// The words of undefined, null, true and false, of a string, and of
	// an array's hole.
	UndefWord, NullWord, TrueWord, FalseWord, StringWord, HoleWord uint64
	// An object's class, flags and size (its extension's elements and
	// length past it), the class of an array, and the flags of sparse
	// elements, an extension and a mapped arguments object; a string's
	// length.
	ObjClass, ObjFlags, ObjSize, StrLen int32
	ClassArray                          uint8
	FlagSparse, FlagExt, FlagMapped     uint16
	// ElemArray is the element lattice's bit of an Array receiver.
	ElemArray uint8
	// ElemKinded, ElemSeveral and ElemKindMask are the element lattice's
	// bits of a typed array's element type (abi.ElemSeen's): the type
	// plus one, shifted by ElemKindShift, recorded, and several met.
	ElemKinded, ElemSeveral, ElemKindMask, ElemKindShift uint8
	// ElemKeyString is the element lattice's bit of a string key.
	ElemKeyString uint8
	// CanonNaN is the canonical NaN's word, which a number written to the
	// frame is made where it is a NaN.
	CanonNaN uint64
	// Handler is the byte offset in the baseline table of each
	// operation's feedback handler, a fused one's the handler that runs it
	// unfused.
	Handler [256]int32
	// TypedHandler is, of each operation, the byte offset in the typed
	// baseline table of its typed handler's slot.
	TypedHandler [256]int32
	// CtxHeapBase and CtxHeapLen are a typed entry's context's heap: its
	// base and its length in bytes.
	CtxHeapBase, CtxHeapLen int32
	// Plain is the address of each operation's plain handler, which
	// records nothing, or 0 where it has none (Go's).
	Plain [256]uint64
	// PlainTable is the plain dispatcher's table's address.
	PlainTable uintptr
	// CtxScrV0 is the context's scratch word in which get_method_w's
	// handler keeps the receiver across its read (MegaEntry's contract).
	CtxScrV0 int32
	// MegaEntry is the address of the megamorphic step of get_prop,
	// get_method_w and set_prop in the handlers' block (MegaOps), which a
	// miss of the site's entries enters, past the handler's own
	// checks (nativegen's noteMegaEntry, whose registers it sets), or 0.
	// The code reaches it by the plain dispatcher's table, at
	// PlainMegaSlot and the words after, whose address the context holds
	// (CtxPlainTable): the routines that enter it are laid before a
	// process places the handlers.
	MegaEntry [len(MegaOps)]uint64
	// PlainMegaSlot is the offset in the plain dispatcher's table of the
	// word of MegaOps[0]'s step, the others' after it.
	PlainMegaSlot int32
	// Props is what the reads of an object's own table and of a site's
	// entry for dictionary objects need (propread), as the handlers' are
	// emitted from it; CtxScrSite is the context's scratch word the read
	// of the entry for dictionary objects keeps the entry's address in
	// (dictRoutine), and CtxScrMiss the one the write of such an entry
	// keeps its miss's way in (dictWriteRoutine).
	Props                  propread.Layout
	CtxScrSite, CtxScrMiss int32
	// CtxRC and CtxCC are the context's words of the running code's
	// register code and closure code, RCSiteName the register code's
	// property sites' names and CCNames the closure code's names, as atoms
	// (past ccBase): a site's key, from its entry's place (siteKeyOf).
	CtxRC, RCSiteName, CtxCC, CCNames int32
	// CCOps, CCCounts, CCConsts and CCEpochs are where a closure code has,
	// past the context's CtxCC word, the data words of its operand
	// lattice, its counts, its constants and its global sites' epochs, and
	// CCEdges its count of its back edges' work: what shared code
	// (Template's Shared) reads of the template running it.
	CCOps, CCCounts, CCConsts, CCEpochs, CCEdges int32
	// CtxFV is the context's word of the top frame's feedback, which
	// shared code keeps its template's global sites' epochs' base in once
	// a block has found it (epochsHold), as Sparkplug reaches its feedback
	// through the frame once rather than through the closure at each
	// site.
	CtxFV int32
	// CtxEpochNext is the context's scratch word shared code keeps the
	// global epoch past one in beside CtxFV, for the block's global sites:
	// only Go moves the global epoch, at a call out of the block.
	CtxEpochNext int32
	// LatticeInt32 and LatticeNumber are the operand lattice's bits of an
	// int32 and of another number.
	LatticeInt32, LatticeNumber uint8
	// LatticeOther is the operand lattice's bits of what is no number.
	LatticeOther uint8
	// LatticeBig64 is the operand lattice's bit of a BigInt in the int64
	// range, held in its Value, and LatticeBigHeap of any other BigInt.
	LatticeBig64, LatticeBigHeap uint8
	// ExitSlot is the byte offset in the baseline table of the exit
	// stub's slot, which leaves the instruction at RBX to Go.
	ExitSlot int32
	// A call of Go with no exit, as the handlers' light calls make one:
	// the context's callH routine and the word of the code's address it
	// goes on at, which the code clears as it goes on: while it is set, the
	// runtime keeps the code (vm's blOnStack); BLBigFn the func value of the
	// BigInt operators' call (vm's nativeBLBig), 0 where there is none;
	// BLCompareFn that of a comparison of what is no number (vm's
	// nativeBLCompare); BLPropFn that of a megamorphic site's read or write
	// its probes found nothing for (vm's nativeBLProp).
	CtxCallH, CtxAfter int32
	BLBigFn            uint64
	BLCompareFn        uint64
	BLPropFn           uint64
	// The owned calls (vm's native_owned.go): Owned the owned variant's
	// handlers of call_w, call_method_w, call_w_t, call_mw_t and new_w, 0 where
	// there are none; OwnedCont its blCont routine, which a return into a
	// caller's code finishes the caller's state by, back at R14; CtxBLRet
	// and CtxBLNext the context's words the code gives the handler its
	// continuation and its code past the call in; CtxV0 the
	// scratch word a return leaves its 8-byte value in; BLTable the baseline
	// table's address, R13 once the code has it back.
	Owned               [5]uint64
	OwnedCont           uint64
	CtxBLRet, CtxBLNext int32
	CtxV0               int32
	BLTable             uint64
	// A BigInt held in its Value: a word from ShortIntBase up, and from
	// ShortBigBase, the same (heap.ShortBigIntBase), its low
	// ShortBigLowBits bits the BigInt, signed.
	ShortIntBase, ShortBigBase uint64
	ShortBigLowBits            uint8
	// TReadonly is a typed array's data's flag of a view that may not be
	// written.
	TReadonly int32
	// OptGoSite is the word of the optimizing tier's context (abi.Context's
	// GoSite) its element routines go back to its code by.
	OptGoSite int32
	// CtxCodeBase is the context's word of the top frame's code's first
	// instruction.
	CtxCodeBase int32
	// CtxPlainTable is the context's word of the plain dispatcher's
	// table, which the spill routine of a runtime that records no feedback
	// dispatches by (Template's Plain).
	CtxPlainTable int32
	// CtxRoutines is the context's array of the routines' addresses, by
	// routine (Routines'), which code jumps to a routine through; 0 where
	// the context has none, and a compile lays a word of each.
	CtxRoutines int32
	// Routines are the addresses of the process's routines
	// (BuildRoutines), by their numbers, all 0 where a compile lays its
	// own.
	Routines [NumRoutines]uint64
	// Engine-heap fields: cage base, externTable slice header, StickyImmix
	// write-barrier trampolines (rememberObj, elemBarrier), uninitialized
	// binding word, symbol and HeapBigInt tag words.
	CtxCageBase, CtxRememberObj, CtxElemBarrier, CtxUninit int32
	CtxSymBits, CtxHeapBigBits                             int32
	// ShapeRecordID is shape.recordID (uint32, matching ObjectHeader.Aux32)
	// and RtShapeTable is Runtime.shapeTable (past rtBase).
	ShapeRecordID, RtShapeTable int32
	// Engine-heap object/array/function/cell header offsets: Header.Flags,
	// ArrayHeader.Elems and Length, ValueArrayHeader size/AllocCap/InitLen,
	// FunctionHeader.Extern, and CellHeader.Aux32 (value slot Ref).
	ObjHdrFlags, ArrElems, ArrLen, VAHdrSize, VAAllocCap, VAInitLen, FuncExtern, CellSlot int32
	// ExternSlot's Data, the payload as an interface's two words.
	ESData int32
	// StickyImmix header flags and HeapRefPrefix (v >> 48 == HeapRefPrefix).
	HeapRefPrefix                                    uint32
	HeapColorMask, HeapFlagLogged, HeapFlagHasExtern uint8
	HeapFlagCarded                                   uint8
	// Engine-heap string kinds and byte/UTF-8 data offsets.
	KindFlatASCII, KindFlatUTF8 uint8
	StrByteLen, StrUTF8Data     int32
	// ClassFunction and ClassProxy identify callable/proxy objects in typeof.
	ClassFunction, ClassProxy uint8
	// High 32 bits of 8-byte NaN-boxed Value tags for fast tag checks.
	TagBoolHi, TagObjHi, TagStrHi, TagSymHi, TagHeapBigHi, ShortBigHi uint32
	// IterType is the interface type word of *iterObject (for iter_next),
	// and UninitWord the 8-byte TagUninitialized sentinel.
	IterType, UninitWord uint64
}

// Template is what one compile is of: a template's register code and the
// addresses of what its code records into and reads, all of which its
// template keeps for as long as the code lives.
type Template struct {
	Code []bytecode.RInstr
	// UsedAddr, where not 0, is the address of a word the code sets at
	// its function's entry from the table and where a back edge spends
	// its budget, which the cache clears at its looks: code unused
	// between two is let go of.
	UsedAddr uintptr
	// Typed says Code is the template's typed code (typed.go), Floats its
	// float constants.
	Typed  bool
	Floats []float64
	// Stress, where not 0, has every Stress-th instruction the code owns
	// that runs, by the count at StressAddr, run by its handler as a miss:
	// every pc's resumption, with the registers its block holds, taken
	// (QJS_BLSTRESS).
	Stress     int32
	StressAddr uintptr
	// CheckStamps has Compile make the code again with every sequence it
	// stamps emitted itself, and count a difference (StampMismatches): a
	// test's.
	CheckStamps bool
	// CodeAddr is Code's first instruction's address, RBX's at pc 0.
	CodeAddr uintptr
	// Lattice is the template's operand lattice as the compile finds it,
	// LatticeAddr its first byte's address, which the code records into.
	Lattice     []uint8
	LatticeAddr uintptr
	// ICAddr is the address of the template's first cache entry.
	ICAddr uintptr
	// ICSites is how many cache entries the template has.
	ICSites int
	// EpochsAddr is the address of the template's global sites' epochs
	// (closureCode's regEpochs), 0 while it has none, and Epochs how many.
	EpochsAddr uintptr
	Epochs     int
	// CountsAddr is the address of the template's counts of its runs and
	// of its call sites' calls (closureCode's jitRegCounts), 0 while it
	// has none, and Counts how many: where the code records feedback (not
	// Plain), a call it makes counts at 1+C, as the feedback dispatcher
	// counts it.
	CountsAddr uintptr
	Counts     int
	// ConstsAddr is the address of the template's constants, and Consts
	// how many.
	ConstsAddr uintptr
	Consts     int
	// Shared says the code is its function's register code's, which every
	// template of the function runs: what a template has of its own -- its
	// lattice, its counts, its back edges' work, its constants and its
	// global sites' epochs -- is read through the context's closure code
	// (Layout's CtxCC and CC offsets) as the code runs, not at the
	// compiling template's addresses (LatticeAddr, CountsAddr, ConstsAddr
	// and EpochsAddr, which it leaves 0). Code not Shared counts no work
	// of its back edges (countsEdges). Lattice, ICKind and SiteKey are
	// still the compiling template's: what the code makes of them is
	// guarded, so that another template's feedback only misses. Counts,
	// Consts and Epochs are how many every template has.
	Shared bool
	// WantAt asks for the instructions' offsets in the code's own path
	// (Stats' At).
	WantAt bool
	// Plain says the code runs the instructions it leaves to handlers by
	// their plain handlers, which record no feedback: a runtime whose
	// optimizing tier is off, which reads none.
	Plain bool
	// ICKind reports what cache entry C holds at the compile: ICOwn (an
	// own data property, or nothing the code reads in line), ICCell (a
	// property past the prototype found by a validity cell), ICProto1 or
	// ICProto2 (the prototype's, or its prototype's, by their shapes), or
	// ICDict (the entry for dictionary objects, vm's dictShape).
	ICKind func(C int) int
	// SiteKey reports the key, an atom, of site C (0 where it has none),
	// and whether the site's entry has been filled again by the compile
	// (megamorphic).
	SiteKey func(C int) (uint32, bool)
	// ICKinds and SiteKeys are ICKind's and SiteKey's answers as tables,
	// given together, by site (ICSites of each): ICKinds[C]'s low 7 bits
	// are site C's kind and its 0x80 bit its megamorphic mark, which only
	// ICKinds holds; SiteKeys[C] is its key. A site the tables have is
	// answered from them, not by the functions above, which remain for a
	// caller that gives no tables.
	ICKinds  []uint8
	SiteKeys []uint32
	// ConstNumber reports constant i's word, where it is a number
	// (canonical, a NaN the canonical one).
	ConstNumber func(i int) (uint64, bool)
	// BigMarks reports what the slow paths marked of the operator at pc
	// whose operands were BigInts (vm's regBigOf): one in the int64 range
	// whose result was one too (bigs), and any mark at all. Nil where
	// nothing reads the marks (Plain).
	BigMarks func(pc int) (bigs, any bool)
	// Room, where not nil, is told the largest piece the compile makes
	// (measure): a test's.
	Room *Room
	// Runs and Misses, where not 0, are the addresses of a tool's counts,
	// by operation, of the instructions run by their handlers and of the
	// owned instructions' misses into theirs ([256]uint64 each).
	Runs, Misses uintptr
	// MegaMisses, where not 0, is the address of a tool's counts, by
	// MegaOps' index, of the misses that go to the handlers' megamorphic
	// steps (megaMiss; [len(MegaOps)]uint64).
	MegaMisses uintptr
	// EntryFails, where not 0, is the address of a tool's count of the
	// entries whose loads found a slot their block holds no number, the
	// instruction run by its handler (cacheLoader).
	EntryFails uintptr
}

// The kinds of a cache entry a site's code reads in line (Template's
// ICKind).
const (
	ICOwn = iota
	ICCell
	ICProto1
	ICProto2
	ICDict
)

// Stats are what a compile made.
type Stats struct {
	// Owned is the instructions the compiler made code of its own for;
	// Handlers those run by their handlers.
	Owned, Handlers int
	// Hot is the bytes of the code's own path, before its cold part.
	Hot int
	// ZoneGrows counts the buffers that outgrew the room the compile
	// reserved for them, and grew within its zone (zone.Grow): a sign that
	// the reservation's estimates are too small for the function, not an
	// error.
	ZoneGrows int
	// Passes is how many times the template was compiled for the code: 1,
	// or 2 where the first compile's branch fell past its reach and the
	// compile was made again (Compile).
	Passes int
	// Steps counts the compile's steps in the loops whose length is not
	// the item's own: the scans of a loop's block for its head (loops,
	// prologue) and the assembler's rounds of shortening jumps (amd64's
	// Asm Steps; arm64's Finish walks its fixups once). A test judges a
	// compile's growth with its function's size by them, which the
	// machine's load does not change.
	Steps int
	// Outgrown says a buffer of the assembler's outgrew the room the
	// compiler made for the code it emitted next (ensure), and was made
	// again in the Go heap: a piece larger than the compiler's bound on
	// one, which the off-heap test of the micro suite never meets.
	Outgrown bool
	// At is, where the template asks (WantAt), the offset of each
	// instruction's code in the code's own path, for a tool's profile;
	// ColdAt and ColdTags the offsets in the cold part where each piece of
	// it begins and where in the compiler it was asked for.
	At       []uint32
	ColdAt   []uint32
	ColdTags []string
}

// Compiler compiles templates, reusing its memory from one to the next.
// It is not safe for concurrent use.
type Compiler struct {
	// cur is the instruction being emitted, -1 past the last, for a
	// crash's report (emitting).
	cur     int
	a       Asm
	l       *Layout
	t       *Template
	pcBase  Label
	nCode   int
	leader  []bool
	cold    []coldItem
	coldCap int
	stubs   []stub
	stubCap int
	cache   cache
	// memoLoad and memoDesc are the cache's last loader and descriptor
	// (cacheLoader, cacheSpill).
	memoLoad, memoDesc cacheMemo
	stats              Stats
	// closures are the cold code's closures (later), by their items.
	closures []func()
	// marks and markTags are a tool's marks of the cold pieces (WantAt).
	marks    []Label
	markTags []string
	// loaders are the shared loads of entries, keyed by (next<<24 | x<<16 | slot).
	loaders ltab[uint64]
	// pool holds the compile's snapshots of the cache's entries.
	pool []centry
	// loadDone is the loaders' last jump, loadFail their way into the
	// handler, and the shared routine labels, -1 until asked for.
	loadDone, loadFail, set, typed, typedStore, appendR, fillR, wide32, mega, megaW, setAdd, prim, strEq, epochs Label
	// dict and dictW are the read and the write of a site's entry for
	// dictionary objects (dictRoutine, dictWriteRoutine), -1 until asked
	// for.
	dict, dictW Label
	// dictMiss and dictWMiss are the same at a miss of an entry of another
	// kind, the key found from the entry (dictMissRoutine,
	// dictWriteMissRoutine), -1 until asked for.
	dictMiss, dictWMiss Label
	// maxX is the last of the cache's registers the compile uses.
	maxX XReg
	// wb is the shared write-back by a descriptor (wbRoutine), spill the
	// misses' ways into their handlers without and with one, -1 until
	// asked for; descs are the descriptors, by their words.
	wb    Label
	spill [2]Label
	descs descTab
	// plains are the words of the plain handlers' addresses, by operation.
	plains ltab[bytecode.ROp]
	// wbRegs is how many of the cache's registers the descriptors name,
	// which the write-back routine, laid last, looks at.
	wbRegs int
	wbLaid bool
	// learns are the shared learnings of a number's kind, by register.
	learns [len(cacheRegs)]Label
	// objBarrier, propBarrier and elemBarrier are the compile's shared
	// StickyImmix write-barrier routines (rObjBarrier, rPropBarrier,
	// rElemBarrier), and proto is the prototype/polymorphic lookup
	// routine, -1 until asked for.
	objBarrier, propBarrier, elemBarrier, proto Label
	// heads are the heads of the loops of one block, by pc: the slots
	// their prologue loads, which the loop's back edge keeps in the same
	// registers and jumps past it with.
	heads []int32
	// loopHeads are the heads heads indexes.
	loopHeads []loopHead
	// backs are the branches back, each its pc and its target (blocks).
	backs []int32
	// loadPrefix caches the active loader prefix labels for cache.e[:cache.loadN].
	loadPrefix [len(cacheRegs)]Label
	lastLoad   struct {
		key uint64
		l   Label
	}
	// globals is the last scan of a block for its last global site
	// (lastGlobalInBlock): the pcs from..end-1 it covers and the last
	// global site among them, which answers every later global site of
	// the same stretch without a scan of its own.
	globals struct{ from, end, last int32 }
	// blob says the compile lays the process's routines (BuildRoutines);
	// rlab are a compile's jumps to them, by routine, -1 until asked for,
	// and rused the routines it asked for, in order.
	blob  bool
	rlab  [NumRoutines]Label
	rword [NumRoutines]Label
	rused []uint8
	// lastDesc is the last write-back descriptor asked for (spillForDirty), which
	// the next ask most often is; descList the descriptors, laid with the data.
	lastDesc struct {
		_          [0]func()
		w0, w1, w2 uint64
		l          Label
	}
	descList []descWords
	// words8 are the compile's words of addresses its code reads (word),
	// by value.
	words8 ltab[uint64]
	// z is the memory of the compile's buffers -- the assembler's, the
	// labels, the cold pieces, the stubs and the pc map Compile returns
	// -- outside the collected heap, taken back at each compile (reset):
	// a compile allocates nothing the collector sees, so that a large
	// function's first compile starts no collection and pays no assist.
	z zone.Zone
	// at is where the last check of the room was (measure).
	at Room
	// tz is the memory of the compiler's tables (ltab), kept from one
	// compile to the next, as the tables are, which a table grows from.
	tz zone.Zone
	// compiles counts the compiles, and looked is what it was at the last
	// Idle.
	compiles, looked uint64
	// noStamps has the compiler emit its stamped sequences itself
	// (NoStamps).
	noStamps bool
	// unsized has the compile leave every jump's length to Finish, as it
	// does again after a near jump that is not (Compile), and make its
	// code with pools (arm64): at once for a function past a branch's
	// reach (archPastReach).
	unsized bool
	// into is, during CompileInto, the buffer whose room the code is made
	// in where it has the room a compile reserves (archReserve).
	into *[]byte
	// arch is what the architecture's templates keep of a compile (kept at
	// the end so large per-arch caches like arm64's literal table do not
	// push hot Compiler fields onto high offsets).
	arch archState
}

// loopHead is a loop of one block's head: the registers its prologue
// gives its slots, and where its body begins past them.
type loopHead struct {
	// regs are the registers the head's prologue leaves holding slots, a
	// snapshot of the pool's (snapRef).
	regs  uint64
	body  Label
	bound bool
	// ep says the prologue left the epochs' base found (cache's ep),
	// which a back edge to the body must have too.
	ep bool
}

// recorder readies sc, a stamp's recording compiler its pool gave back,
// for a recording with Layout l: a new compiler's state but for the
// assembler's buffers, which the recording reuses, so that nothing an
// earlier recording left -- the cache, the literals and their table, a
// routine's label -- reaches the next, which records what a new compiler
// would.
func (sc *Compiler) recorder(l *Layout) {
	a := sc.a
	*sc = Compiler{}
	sc.a, sc.l = a, l
}

// pcLabel is the label of instruction pc's own code. A pc past the code
// is the compiler's error, which refuses the function (compile's
// recover), rather than a label of another instruction's.
func (c *Compiler) pcLabel(pc int) Label {
	if uint(pc) >= uint(c.nCode) {
		panic("baseline: a label past the code")
	}
	return c.pcBase + Label(pc)
}

// pcEntry is the label of instruction pc's entry from a handler or Go.
func (c *Compiler) pcEntry(pc int) Label {
	if uint(pc) >= uint(c.nCode) {
		panic("baseline: an entry past the code")
	}
	return c.pcBase + Label(c.nCode+pc)
}

// headOf is the head of the loop of one block that pc heads, or nil.
func (c *Compiler) headOf(pc int) *loopHead {
	if len(c.heads) != 0 {
		if i := c.heads[pc]; i > 0 {
			return &c.loopHeads[i-1]
		}
	}
	return nil
}

// Compile compiles t's code: the machine code, the offset of each
// instruction's entry in it (the pc map), and what it made. The code and
// the map are the compiler's until its next compile.
//
// A template the compiler cannot compile -- a case no template of it
// handles, which a check of its own finds -- is refused: an error, and no
// code, so that the interpreter runs it.
func (c *Compiler) Compile(l *Layout, t *Template) (code []byte, offs []uint32, st Stats, err error) {
	// A function whose code the compile's estimate puts past a branch's
	// reach is compiled with pools at once (archPastReach), not again
	// after a first compile without them.
	c.unsized = c.archPastReach(len(t.Code))
	code, offs, st, err = c.compile(l, t)
	passes := 1
	if err != nil && !c.unsized && c.nearMissed(err) {
		// A jump its template made near, past a byte's reach of its
		// label (amd64), or a branch past its reach in code without
		// pools (arm64), the estimate short of the code: the compile
		// again, every jump's length Finish's, with pools.
		c.unsized = true
		code, offs, st, err = c.compile(l, t)
		passes++
		if Arch == "amd64" {
			NearRetries.Add(1)
		} else {
			PoolRetries.Add(1)
		}
	}
	c.unsized = false
	st.Passes = passes
	if t.CheckStamps && err == nil && !c.noStamps {
		ref := new(Compiler)
		ref.noStamps = true
		want, _, _, err := ref.Compile(l, t)
		StampChecks.Add(1)
		if err != nil || !bytes.Equal(code, want) {
			StampMismatches.Add(1)
		}
		ref.Release()
	}
	c.release()
	c.compiles++
	return code, offs, st, err
}

// ReserveBytes is the code buffer room to reserve for a batch of n
// instructions so compiles make their code in place without spilling or
// growing the batch buffer.
func ReserveBytes(n int) int { return archBytesPerInsn*n + 4096 }

// CompileInto is Compile with the code made in the room past dst's
// length and dst lengthened by it: a batch's code made where the batch
// gathers it, not copied there after. Where dst has less room than the
// compile reserves, or the assembler makes its code elsewhere (arm64),
// the code is copied to dst, grown within dz where it has too little room
// (zone.Grow) -- dst a slice of dz's -- or, where dz is nil, a buffer of a
// fixed size, not at all: the compile then answers ErrNoRoom with dst as
// it was, returning the already-compiled code and offs in the compiler's
// zone so the caller can spill and copy them without compiling again.
func (c *Compiler) CompileInto(l *Layout, t *Template, dst *[]byte, dz *zone.Zone) (code []byte, offs []uint32, st Stats, err error) {
	c.into = dst
	grows := dz.Grows()
	code, offs, st, err = c.Compile(l, t)
	c.into = nil
	if err != nil {
		return nil, nil, st, err
	}
	n := len(*dst)
	if len(code) > 0 && cap(*dst)-n >= len(code) && &code[0] == &(*dst)[:n+1][n] {
		*dst = (*dst)[:n+len(code)]
	} else {
		if dz == nil && cap(*dst)-n < len(code) {
			return code, offs, st, ErrNoRoom
		}
		*dst = append(zone.Grow(dz, *dst, len(code)), code...)
		IntoCopies.Add(1)
	}
	st.ZoneGrows += int(dz.Grows() - grows)
	return (*dst)[n : n+len(code) : n+len(code)], offs, st, nil
}

// ErrNoRoom is CompileInto's answer where its destination, of a fixed
// size, has no room for the code.
var ErrNoRoom = errors.New("baseline: no room for the code")

// Outgrown counts the compiles whose assembler's buffer outgrew its room
// (Stats' Outgrown).
var Outgrown atomic.Int64

// IntoCopies counts the compiles whose code CompileInto copied to its
// buffer rather than made there, which a test reads.
var IntoCopies atomic.Int64

// StampChecks and StampMismatches count the compiles a test's template
// had checked against code made without stamps (CheckStamps), and those
// whose code differed.
var StampChecks, StampMismatches atomic.Int64

// release lets go of what the compile held of its template -- the
// template, whose functions and addresses are its runtime's, and the cold
// code's closures -- so that a compiler a process keeps for its next
// compile keeps no runtime alive, and of the code's buffer, whose memory
// goes back with the code while the compiler stays (CompileInto).
func (c *Compiler) release() {
	c.t = nil
	c.a.LetGo()
	clear(c.closures)
	c.closures = c.closures[:0]
}

// Holds reports whether the compiler holds anything of a compile's
// template or its code's buffer, which it lets go of at the compile's end: a
// test's check that a compiler kept between compiles keeps no runtime alive,
// and no pointer to memory that has gone back.
func (c *Compiler) Holds() bool {
	return c.t != nil || len(c.closures) != 0 || c.into != nil || c.a.HoldsCode()
}

// NearRetries counts the compiles made again with every jump's length
// Finish's (Compile), which a test reads: a template's near jump that is
// not, which costs its compile twice.
var NearRetries atomic.Int64

// PoolRetries counts arm64's compiles made again with pools (Compile):
// a function's code past a megabyte, a conditional branch's reach, that
// the estimate (archPastReach) put within it.
var PoolRetries atomic.Int64

// emitting says what the compile was emitting, for its crash: the
// instruction, or, past the last, the cold code and the stubs.
func (c *Compiler) emitting() string {
	if c.t == nil {
		return "before its first instruction"
	}
	if c.cur < 0 || c.cur >= len(c.t.Code) {
		return fmt.Sprintf("in the cold code of %d instructions, %d pieces and %d stubs", len(c.t.Code), len(c.cold), len(c.stubs))
	}
	return fmt.Sprintf("at the instruction %d of %d, %v, compiled again: %v", c.cur, len(c.t.Code), c.t.Code[c.cur].Op(), c.unsized)
}

// compile is Compile, once.
func (c *Compiler) compile(l *Layout, t *Template) (code []byte, offs []uint32, st Stats, err error) {
	defer func() {
		if r := recover(); r != nil {
			e := crash.Of(r)
			e.Value = fmt.Sprintf("%v, %s", e.Value, c.emitting())
			if PanicOnRefusal {
				panic(fmt.Sprintf("baseline: %v\n%s", e.Value, e.Stack))
			}
			code, offs, st, err = nil, nil, Stats{}, e
		}
	}()
	c.l, c.t = l, t
	n := len(t.Code)
	grows := c.z.Grows()
	defer func() { st.ZoneGrows = int(c.z.Grows() - grows) }()
	c.reset(n)
	a := &c.a
	if t.Room != nil {
		c.at.Bytes = a.Len()
		c.at.Labels, c.at.Fixups = a.Counts()
	}
	c.blocks()
	c.loops()
	c.cache.reset()
	start := a.NewLabel()
	a.Bind(start)
	if t.UsedAddr != 0 {
		// The function entered: its code used.
		c.markUsed()
	}
	for pc := range n {
		w := t.Code[pc]
		c.cur = pc
		// ensure where the buffers lack a piece's room, or where a test
		// measures each piece (Room): the check in line, without a call.
		if t.Room != nil || !a.HasRoom(pieceBytes, pieceLabels, pieceFixups) {
			c.ensure()
		}
		if c.leader[pc] {
			c.endBlock()
		}
		a.Bind(c.pcLabel(pc))
		if c.cache.n == 0 && !c.cache.ep {
			a.Bind(c.pcEntry(pc))
			if h := c.headOf(pc); h != nil && !t.Typed {
				c.prologue(pc, h)
			}
		} else {
			// Entered from a miss or an exit, with the slots the block
			// holds in the frame alone.
			c.entryStub(pc, w)
		}
		if t.Stress > 0 && c.templated(w.Op()) {
			c.stress(pc, w)
		}
		n0 := a.Len()
		var owned bool
		if t.Typed {
			owned = c.typedOp(pc, w)
		} else {
			owned = c.op(pc, w)
		}
		if !owned {
			c.handler(pc, w)
		}
		if DebugX&4 != 0 {
			tag := "hot handler "
			if owned {
				tag = "hot owned "
			}
			debugSizes[tag+w.Op().String()] += a.Len() - n0
			debugSizes["count "+tag+w.Op().String()]++
		}
	}
	// Past the last instruction, which never falls through: a trap.
	c.cur = -1
	c.ensure()
	hot := a.NewLabel()
	a.Bind(hot)
	c.trap()
	c.layCold()
	c.layDescs()
	if t.WantAt && len(c.stubs) != 0 {
		lb := a.NewLabel()
		a.Bind(lb)
		c.marks = append(c.marks, lb)
		c.markTags = append(c.markTags, "stubs")
	}
	if t.Room != nil {
		for i := range c.stubs {
			c.ensure()
			c.layStub(&c.stubs[i])
		}
	} else {
		for i := range c.stubs {
			if i&31 == 0 {
				a.Ensure(32*64, 0, 32*4)
			}
			c.layStub(&c.stubs[i])
		}
	}
	c.ensure()
	if c.wb >= 0 && !c.shared() {
		// Last, once every descriptor is known.
		c.layWB()
	}
	if (c.objBarrier >= 0 || c.propBarrier >= 0 || c.elemBarrier >= 0) && !c.shared() {
		// Last, once every register the cache uses is known.
		c.ensure()
		c.layBarrier()
	}
	c.ensure()
	c.layRoutineJumps()
	if t.Room != nil {
		c.measure()
	}
	c.archFinish()
	code, err = c.archCode()
	c.stats.Steps += c.archSteps()
	if err != nil {
		return nil, nil, c.stats, err
	}
	if c.a.OutgrewRoom() {
		// A piece past what ensure made room for: a buffer made again
		// in the Go heap, which the next compile's reservation leaves.
		c.stats.Outgrown = true
		Outgrown.Add(1)
	}
	c.stats.Hot = a.Offset(hot)
	if DebugX&4 != 0 {
		debugSizes["hot (final)"] += c.stats.Hot
		debugSizes["all (final)"] += len(code)
		if f, err := os.Create(os.Getenv("QJS_BLSIZES")); err == nil {
			for k, v := range debugSizes {
				fmt.Fprintf(f, "%d %s\n", v, k)
			}
			f.Close()
		}
	}
	offs = zone.Alloc[uint32](&c.z, n)[:n]
	for pc := range n {
		offs[pc] = uint32(a.Offset(c.pcEntry(pc)))
	}
	if n > 0 {
		// The function's entry from the table, through its mark of use.
		offs[0] = uint32(a.Offset(start))
	}
	if t.WantAt {
		c.stats.At = make([]uint32, n)
		for pc := range n {
			c.stats.At[pc] = uint32(a.Offset(c.pcLabel(pc)))
		}
		for i, lb := range c.marks {
			c.stats.ColdAt = append(c.stats.ColdAt, uint32(a.Offset(lb)))
			c.stats.ColdTags = append(c.stats.ColdTags, c.markTags[i])
		}
	}
	return code, offs, c.stats, nil
}

// reset readies the compiler for a compile of n instructions, reusing
// its memory.
func (c *Compiler) reset(n int) {
	c.a.Reset()
	c.reserve(n)
	c.stats = Stats{}
	clear(c.closures)
	c.closures = c.closures[:0]
	c.marks, c.markTags = c.marks[:0], c.markTags[:0]
	a := &c.a
	// Shared compiles reserve labels 0..NumRoutines-1 for routine jumps so
	// routineOf needs no lookup table; the instructions' labels and entries
	// follow contiguously at pcBase..pcBase+2n-1.
	if c.shared() {
		a.NewLabels(NumRoutines)
		c.pcBase = Label(NumRoutines)
	} else {
		c.pcBase = 0
	}
	a.NewLabels(2 * n)
	c.nCode = n
	c.loaders.reset(&c.tz)
	c.objBarrier, c.propBarrier, c.elemBarrier, c.proto, c.loadDone, c.loadFail, c.set = -1, -1, -1, -1, -1, -1, -1
	c.dict, c.dictW, c.dictMiss, c.dictWMiss = -1, -1, -1, -1
	c.typed, c.typedStore, c.appendR, c.fillR, c.wide32, c.mega, c.megaW, c.prim, c.strEq, c.epochs = -1, -1, -1, -1, -1, -1, -1, -1, -1, -1
	c.maxX = cacheRegs[0]
	c.wb, c.spill, c.wbRegs, c.wbLaid = -1, [2]Label{-1, -1}, 0, false
	for i := range c.learns {
		c.learns[i] = -1
	}
	for i := range c.rlab {
		c.rlab[i] = -1
	}
	c.lastLoad.l, c.lastDesc.l = -1, -1
	c.globals.from, c.globals.end = 0, 0
	c.memoLoad.ok, c.memoDesc.ok = false, false
	c.words8.reset(&c.tz)
	c.descs.reset(&c.tz)
	c.plains.reset(&c.tz)
	c.archReset()
}

// The most code, labels and fixups the compiler makes between two of its
// checks of the assembler's room (ensure): of one instruction's own path,
// of a piece of its cold code, a stub or a routine -- the largest
// routine's, the megamorphic/dictionary lookup routines under the 8-byte
// engine heap, up to ~2.1 KB and ~98 fixups on amd64 and ~1.8 KB on
// arm64. The compile's reservation has room for one past its
// instructions' (reserve), so that a function's first check grows
// nothing.
const (
	pieceBytes  = 3072
	pieceLabels = 96
	pieceFixups = 128
)

// ensure has the assembler's buffers room for the code the compiler makes
// next, up to its next check, grown within the zone where they have less
// (Asm's Ensure), so that no buffer is made again in the Go heap.
func (c *Compiler) ensure() {
	if c.t.Room != nil {
		c.measure()
	}
	c.a.Ensure(pieceBytes, pieceLabels, pieceFixups)
}

// Room is the most code, labels and fixups one piece of a compile made --
// what the compiler made between two of its checks of the assembler's
// room (ensure) -- which a test measures (Template's Room): each must be
// within PieceRoom.
type Room struct{ Bytes, Labels, Fixups int }

// PieceRoom is the room the compiler makes for each piece.
var PieceRoom = Room{pieceBytes, pieceLabels, pieceFixups}

// measure notes in the template's Room the piece made since the last
// check, and starts the next.
func (c *Compiler) measure() {
	r := c.t.Room
	n := c.a.Len()
	l, f := c.a.Counts()
	r.Bytes = max(r.Bytes, n-c.at.Bytes)
	r.Labels = max(r.Labels, l-c.at.Labels)
	r.Fixups = max(r.Fixups, f-c.at.Fixups)
	c.at = Room{n, l, f}
}

// reserve makes the compiler's buffers for a compile of n instructions
// from its zone, about as large as they grow (bytes, labels, fixups, cold
// pieces and stubs an instruction, about the most a large function of the
// suites needs: 1.3 cold pieces and 1.4 stubs on average, 3 and 1.8 at
// most), so that few grow. A buffer that outgrows its room grows within
// the zone, as V8's ZoneVector does (zone.Grow): its contents copied to a
// piece twice as large, never to the Go heap. The estimates are the
// compile's speed alone. It sets coldCap and stubCap for the compile.
func (c *Compiler) reserve(n int) {
	c.z.Reset()
	c.archReserve(n)
	c.cold = zone.Alloc[coldItem](&c.z, 3*n+32)
	c.stubs = zone.Alloc[stub](&c.z, 2*n+32)
	c.coldCap, c.stubCap = 0, 0
	if DebugX&4 == 0 {
		c.stubCap = cap(c.stubs)
		if c.t == nil || !c.t.WantAt {
			c.coldCap = cap(c.cold)
		}
	}
	c.leader = zone.Alloc[bool](&c.z, n)[:n]
	clear(c.leader)
	c.pool = zone.Alloc[centry](&c.z, n+64)
	c.descList = zone.Alloc[descWords](&c.z, n/4+32)
	c.rused = zone.Alloc[uint8](&c.z, NumRoutines)
}

// Release gives back the memory of the compiler's buffers (its zone): a
// compiler the process keeps, idle (Idle), or past a large function's
// compile, holds none.
func (c *Compiler) Release() {
	c.a.Drop()
	c.cold, c.stubs, c.leader, c.pool = nil, nil, nil, nil
	c.coldCap, c.stubCap = 0, 0
	c.descList, c.rused, c.backs, c.heads, c.loopHeads = nil, nil, nil, nil, nil
	c.loaders, c.descs, c.plains, c.words8 = ltab[uint64]{}, descTab{}, ltab[bytecode.ROp]{}, ltab[uint64]{}
	c.archRelease()
	c.tz.Release()
	c.z.Release()
}

// Idle reports whether the compiler compiled nothing since the last time
// it was asked.
func (c *Compiler) Idle() bool {
	idle := c.compiles == c.looked
	c.looked = c.compiles
	return idle
}

// NoStamps has the compiler emit the sequences it stamps itself, as
// their stamps are made of (arm64_stamps.go): a test's, to compare the
// code with and without stamps.
func (c *Compiler) NoStamps() { c.noStamps = true }

// ZoneBytes is the memory the compiler's buffers keep (Release).
func (c *Compiler) ZoneBytes() int { return c.z.Bytes() }

// Trim gives back the oversized tail memory of the compiler's buffers
// where it is past what a compiler keeps (zoneKept), a large function's:
// called once the caller is done with the last compile's code and pc map,
// which are the zone's. The front warm chunks and table zone are kept
// unless the table zone itself outgrew half the bound, avoiding re-mapping
// and page-faulting fresh pages on the next compile.
func (c *Compiler) Trim() {
	if c.z.Bytes()+c.tz.Bytes() <= zoneKept {
		return
	}
	if c.tz.Bytes() > zoneKept/2 {
		c.Release()
		return
	}
	c.a.Drop()
	c.cold, c.stubs, c.leader, c.pool = nil, nil, nil, nil
	c.coldCap, c.stubCap = 0, 0
	c.descList, c.rused, c.backs, c.heads, c.loopHeads = nil, nil, nil, nil, nil
	c.z.Trim(zoneKept / 2)
}

// zoneKept is the most memory a compiler keeps for its buffers past a
// compile: one larger, a function's of some 15,000 instructions, is given
// back at once.
const zoneKept = 8 << 20

// blocks marks the instructions that begin a basic block: the targets of
// jumps, and those after a jump or after an instruction run by its
// handler, which may go on anywhere.
func (c *Compiler) blocks() {
	code := c.t.Code
	n := len(code)
	c.backs = zone.Alloc[int32](&c.z, n/4+16)
	leader := c.leader
	if c.t.Typed {
		// Typed code's jumps, whose operations are the typed ones
		// (typedTarget); the rest's by one lookup (jumpKinds).
		for pc, w := range code {
			if t, ok := typedTarget(pc, w); ok && t >= 0 && t < n {
				if t <= pc {
					c.backs = append(zone.Grow(&c.z, c.backs, 2), int32(pc), int32(t))
				}
				leader[t] = true
				if pc+1 < n {
					leader[pc+1] = true
				}
			}
		}
		return
	}
	for pc, w := range code {
		k := jumpKinds[w.Op()]
		if k == jumpNone {
			continue
		}
		var t int
		if k == jumpBC {
			t = pc + 1 + int(int32(w.BC()))
		} else {
			t = pc + 1 + int(w.SC())
		}
		if t >= 0 && t < n {
			if t <= pc {
				// A branch back, a loop's maybe (loops).
				c.backs = append(zone.Grow(&c.z, c.backs, 2), int32(pc), int32(t))
			}
			leader[t] = true
			if pc+1 < n {
				leader[pc+1] = true
			}
			if k == jumpStepSC && pc+2 < n {
				// Past the step's partner, which its way on skips.
				leader[pc+2] = true
			}
		}
	}
}

// loops finds the loops of one block: a backward branch to the start of
// its own block, with no other block's start between.
func (c *Compiler) loops() {
	c.heads = nil
	c.loopHeads = nil
	if len(c.backs) == 0 {
		return
	}
	code := c.t.Code
	// The branches back blocks found, each with its target.
	for i := 0; i < len(c.backs); i += 2 {
		pc, t := int(c.backs[i]), int(c.backs[i+1])
		// One block: no leader past its start, and no instruction in it
		// its handler runs, which ends a block wherever it is.
		one := true
		for j := t + 1; j <= pc; j++ {
			c.stats.Steps++
			if c.leader[j] || !c.templated(code[j-1].Op()) {
				one = false
				break
			}
		}
		if one {
			if c.heads == nil {
				c.heads = zone.Alloc[int32](&c.z, len(code))[:len(code)]
				clear(c.heads)
				c.loopHeads = zone.Alloc[loopHead](&c.z, len(code)/8+4)
			}
			if c.heads[t] == 0 {
				c.loopHeads = append(zone.Grow(&c.z, c.loopHeads, 1), loopHead{body: c.a.NewLabel()})
				c.heads[t] = int32(len(c.loopHeads))
			}
		}
	}
}

// prologue loads, at the head of a loop of one block, the slots its
// numeric instructions read, checked to be numbers, into the registers its
// back edge keeps them in: the loop's turns then read none of them from
// the frame. One that is no number has the head's instruction run by its
// handler, as a miss of it.
func (c *Compiler) prologue(pc int, h *loopHead) {
	// The slots the block's numeric instructions read. A site whose
	// lattice met other values than numbers is its handler's, and asks
	// nothing of the cache.
	var room [8]uint16
	slots := room[:0]
	has := func(list []uint16, r uint16) bool {
		for _, s := range list {
			if s == r {
				return true
			}
		}
		return false
	}
	add := func(r uint16) {
		if !has(slots, r) && len(slots) < 8 {
			slots = append(slots, r)
		}
	}
	for i := pc; i < len(c.t.Code); i++ {
		c.stats.Steps++
		w := c.t.Code[i]
		if c.notNumbers(i) {
		} else if k, ok := arithOps.get(w.Op()); ok {
			add(w.B())
			if k.operand == 0 {
				add(w.C())
			}
		} else if k, ok := cmpOps.get(w.Op()); ok {
			add(w.A())
			if !k.imm {
				add(w.B())
			}
		} else if k, ok := stepOps.get(w.Op()); ok {
			add(w.A())
			if k.bound == 0 {
				add(w.B())
			}
		}
		if i > pc && c.leader[i] || i > pc && target0(i, w) {
			break
		}
	}
	miss := c.miss(pc, c.t.Code[pc])
	for _, s := range slots {
		c.num(s, miss)
	}
	if c.blockEpochs(pc) {
		// The epochs' base found once, before the loop's turns.
		c.epochsHold()
		c.cache.epLoop = true
	}
	c.a.Bind(h.body)
	h.regs, h.bound, h.ep = c.snapRef(), true, c.cache.ep
}

// target0 reports whether w at pc is a branch the compiler owns.
func target0(pc int, w bytecode.RInstr) bool {
	_, ok := target(pc, w)
	return ok
}

// target is the pc a jump of w at pc goes to, where w is one of the jumps
// the compiler owns.
func target(pc int, w bytecode.RInstr) (int, bool) {
	switch jumpKinds[w.Op()] {
	case jumpBC:
		return pc + 1 + int(int32(w.BC())), true
	case jumpSC, jumpStepSC:
		return pc + 1 + int(w.SC()), true
	}
	return 0, false
}

// The jumps' kinds (jumpKinds): none, one of BC's offset, one of SC's, or a
// step-and-branch of SC's whose fallthrough skips the partner at pc+1.
const (
	jumpNone = iota
	jumpBC
	jumpSC
	jumpStepSC
)

// jumpKinds are, by operation, the kind of jump the compiler owns of it
// (target, blocks): one lookup for every instruction, several times a
// compile, of what the operation tables say. A step-and-branch (stepOps)
// is jumpStepSC, for which blocks makes pc+2 a block's start too.
var jumpKinds = func() (k [256]uint8) {
	for _, op := range []bytecode.ROp{bytecode.RJmp, bytecode.RJmpF, bytecode.RJmpT} {
		k[op] = jumpBC
	}
	for op := range 256 {
		o := bytecode.ROp(op)
		if _, ok := cmpOps.get(o); ok {
			k[op] = jumpSC
		}
		if _, ok := stepOps.get(o); ok {
			k[op] = jumpStepSC
		}
		if _, ok := eqOps.get(o); ok {
			k[op] = jumpSC
		}
		if _, ok := cmpUpvalOps.get(o); ok {
			k[op] = jumpSC
		}
	}
	for _, op := range []bytecode.ROp{bytecode.RIterNext, bytecode.RJNull, bytecode.RJNotNull, bytecode.RJTypeof} {
		k[op] = jumpSC
	}
	return
}()

// typedTarget is target of typed code, whose operations' values hold the
// typed operations (typed.go).
func typedTarget(pc int, w bytecode.RInstr) (int, bool) {
	if w.Op() == bytecode.RJmp {
		return pc + 1 + int(int32(w.BC())), true
	}
	if typedJumps[w.Op()] {
		return pc + 1 + int(w.SC()), true
	}
	return 0, false
}

// target is the pc a jump of w at pc goes to, where w is one of the jumps
// the compiler owns, by the template's kind of code.
func (c *Compiler) target(pc int, w bytecode.RInstr) (int, bool) {
	if c.t.Typed {
		return typedTarget(pc, w)
	}
	return target(pc, w)
}

// templated is the package's templated or typedTemplated, by the
// template's kind of code.
func (c *Compiler) templated(op bytecode.ROp) bool {
	if c.t.Typed {
		return typedTemplated(op)
	}
	return templated(op)
}

// handlerOff is the byte offset of op's handler's slot in the table the
// code runs with: the baseline table's, or the typed baseline table's.
func (c *Compiler) handlerOff(op bytecode.ROp) int32 {
	if c.t.Typed {
		return c.l.TypedHandler[op]
	}
	return c.l.Handler[op]
}

// later lays f's code after the function's own, its cold part.
func (c *Compiler) later(f func()) {
	if c.t.WantAt {
		// A tool's marks of where each piece begins.
		_, file, line, _ := runtime.Caller(1)
		tag := fmt.Sprintf("%s:%d", file[strings.LastIndexByte(file, '/')+1:], line)
		g := f
		f = func() {
			lb := c.a.NewLabel()
			c.a.Bind(lb)
			c.marks = append(c.marks, lb)
			c.markTags = append(c.markTags, tag)
			g()
		}
	}
	if DebugX&4 != 0 {
		_, file, line, _ := runtime.Caller(1)
		tag := fmt.Sprintf("%s:%d", file[strings.LastIndexByte(file, '/')+1:], line)
		g := f
		f = func() {
			n := c.a.Len()
			g()
			debugSizes[tag] += c.a.Len() - n
		}
	}
	c.closures = append(c.closures, f)
	c.cold = append(zone.Grow(&c.z, c.cold, 1), coldItem{n: uint64(len(c.closures) - 1)})
	if DebugX&4 == 0 && (c.t == nil || !c.t.WantAt) {
		c.coldCap = cap(c.cold)
	}
}

// coldItem is a piece of the compile's cold code: a function of the
// compiler and of the item's operands, f -- a function, not a closure,
// which the compile would allocate for every site -- or a closure g
// (later). Snapshots (snapRef) are packed into n when used, keeping
// coldItem to 48 bytes.
type coldItem struct {
	w  bytecode.RInstr
	n  uint64
	l  [5]int32
	pc int32
	r  [2]uint16
	f  coldKind
	x  XReg
	b  uint8
}

// coldKind is a coldItem's function, an index of coldFns: a number, not
// a func value, so that the compile's records hold no pointer, which Go's
// collector would scan and its barrier see stored while it marks.
type coldKind uint8

// The cold items' functions (coldFns), ckClosure a closure's (later).
const (
	ckClosure coldKind = iota
	ckEntry
	ckGoCompareMiss
	ckGoMiss
	ckLearn
	ckLoader
	ckMegaRead
	ckNaNWord
	ckOwnedCont
	ckPrimMethod
	ckRoutine2
	ckSpent
	ckToHandler
	ckWide32
	ckWord
	ckMissLate
	ckGoPropMiss
	ckBigGeneric
	ckToExit
	ckSpillOf
	ckSpillRoutine
	ckLoadDone
	ckLoadFail
	ckTypedOutZero
	ckTypedDivZero
	ckTypedOutNaN
	ckWide32Routine
	ckCharCodeWide
	ckStepEnd
	ckLearnRoutine
	ckSetRoutine
	ckStrEqRoutine
	ckAppendRoutine
	ckTypedStoreRoutine
	ckTypedRoutine
	ckMegaRoutine
	ckMegaWriteRoutine
	ckProtoRoutine
	ckPrimRoutine
	ckTypeofOdd
	ckStepBound
	ckSetPropOther
	ckLengthStr
	ckIndexTyped
	ckIndexLearn
	ckJmpTo
	ckIndexTypedStore
	ckDictRoutine
	ckDictWriteRoutine
	ckDictMissRoutine
	ckDictWriteMissRoutine
	ckDictHolder
	ckEpochs
	numColdKinds
)

// coldFns are the cold items' functions, by kind, each architecture's
// filled by its init (and the shared ones by this file's).
var coldFns [numColdKinds]func(c *Compiler, k *coldItem)

func init() {
	coldFns[ckGoMiss] = (*Compiler).layGoMiss
	coldFns[ckGoCompareMiss] = (*Compiler).layGoCompareMiss
	coldFns[ckMissLate] = (*Compiler).layMissLate
	coldFns[ckGoPropMiss] = (*Compiler).layGoPropMiss
	coldFns[ckBigGeneric] = (*Compiler).layBigGeneric
	coldFns[ckToExit] = (*Compiler).layToExit
}

// labs is up to five labels, as a coldItem keeps them.
func labs(l ...Label) (v [5]int32) {
	for i, x := range l {
		v[i] = int32(x)
	}
	return
}

// lab is k's label i.
func (k *coldItem) lab(i int) Label { return Label(k.l[i]) }

// snapRef is a snapshot of the cache's entries (snapshot) packed as a uint64:
// its place in the compile's pool in the low 32 bits and its length in the high 32.
func (c *Compiler) snapRef() uint64 {
	i := len(c.pool)
	c.pool = append(zone.Grow(&c.z, c.pool, c.cache.n), c.cache.e[:c.cache.n]...)
	return uint64(uint32(i)) | uint64(uint32(c.cache.n))<<32
}

// snapOf is the snapshot r refers to.
func (c *Compiler) snapOf(r uint64) []centry {
	i, n := uint32(r), uint32(r>>32)
	return c.pool[i : i+n]
}

// laterKSlow is laterK's way where the cold list has no room in line
// (coldCap): as a closure, which later marks, where the template WantAt
// or under DebugX&4; else the list grown in the zone, coldCap its new
// capacity. It is not inlined, so that laterK is.
//
//go:noinline
func (c *Compiler) laterKSlow(k coldItem) {
	if c.t != nil && c.t.WantAt || DebugX&4 != 0 {
		c.laterTagged(k)
		return
	}
	c.cold = zone.Grow(&c.z, c.cold, 1)
	c.coldCap = cap(c.cold)
	c.cold = append(c.cold, k)
}

// laterK lays k's code after the function's own, as later lays a
// closure's: appended in line while the list has room (coldCap), else by
// laterKSlow.
func (c *Compiler) laterK(k coldItem) {
	if len(c.cold) < c.coldCap {
		c.cold = append(c.cold, k)
		return
	}
	c.laterKSlow(k)
}

// laterTagged is laterK as a closure, which later marks with where it
// was asked for (a tool's).
func (c *Compiler) laterTagged(k coldItem) { c.later(func() { coldFns[k.f](c, &k) }) }

// layCold lays the cold code, in the order asked for, a piece's own asks
// laid after it.
func (c *Compiler) layCold() {
	a := &c.a
	room := c.t.Room
	for i := 0; i < len(c.cold); i++ {
		// The item where it is: a piece's own asks may grow the list,
		// whose earlier array keeps it.
		if room != nil || !a.HasRoom(pieceBytes, pieceLabels, pieceFixups) {
			c.ensure()
		}
		k := &c.cold[i]
		switch k.f {
		case ckEntry:
			c.layEntry(k)
		case ckRoutine2:
			c.layRoutine2(k)
		case ckOwnedCont:
			c.layOwnedCont(k)
		case ckPrimMethod:
			c.layPrimMethod(k)
		case ckSetPropOther:
			c.laySetPropOther(k)
		case ckIndexTyped:
			c.layIndexTyped(k)
		case ckIndexTypedStore:
			c.layIndexTypedStore(k)
		case ckLoader:
			c.layLoader(k)
		case ckWide32:
			c.layWide32(k)
		case ckNaNWord:
			c.layNaNWord(k)
		case ckToHandler:
			c.layToHandler(k)
		case ckSpent:
			c.laySpent(k)
		case ckLearn:
			c.layLearn(k)
		case ckSpillOf:
			c.laySpillOf(k)
		case ckJmpTo:
			c.layJmpTo(k)
		case ckIndexLearn:
			c.layIndexLearn(k)
		case ckClosure:
			c.closures[k.n]()
		default:
			coldFns[k.f](c, k)
		}
	}
}

// debugSizes are the cold code's bytes by where it was asked for
// (QJS_BLX's 4), written to QJS_BLSIZES at each compile.
var debugSizes = map[string]int{}

// handler runs the instruction at pc by its handler: the block's slots
// written back first, RBX its address, RAX its word, and a jump through
// the baseline table to its feedback handler, which goes on through the
// resume stub.
func (c *Compiler) handler(pc int, w bytecode.RInstr) {
	c.stats.Handlers++
	c.endBlock()
	c.count(c.t.Runs, w.Op())
	c.toHandler(pc, w)
	if pc+1 < len(c.t.Code) {
		c.leader[pc+1] = true
	}
}

// miss is the cold path of an owned instruction's fast path that fails:
// the block's slots written back as they are at the miss, and the
// instruction run by its handler, which finds the frame as the
// interpreter would and goes on at the instruction's successor's entry.
func (c *Compiler) miss(pc int, w bytecode.RInstr) Label {
	a := &c.a
	l := a.NewLabel()
	word, ok := c.missWord(pc, w)
	if !ok {
		c.laterK(coldItem{f: ckMissLate, l: [5]int32{int32(l)}, pc: int32(pc), w: w, n: c.snapRef()})
		return l
	}
	spill := c.cacheSpill()
	c.stub(stub{kind: stubMiss, at: int32(l), to: int32(spill), imm: word, op: w.Op()})
	return l
}

// layToExit is the way at k's label 0 to the exit of k.w at k.pc.
func (c *Compiler) layToExit(k *coldItem) {
	c.a.Bind(k.lab(0))
	c.toExit(int(k.pc), k.w)
}

// layMissLate is miss's way where its word cannot say the instruction
// (missWord): k.n's snapshot slots written back, and k.w at k.pc its handler's.
func (c *Compiler) layMissLate(k *coldItem) {
	c.a.Bind(k.lab(0))
	c.count(c.t.Misses, k.w.Op())
	c.writeBack(c.snapOf(k.n))
	c.toHandler(int(k.pc), k.w)
}

// megaMiss is the label of the miss of the entries of the site of w at
// pc, a get_prop's, a get_method_w's or a set_prop's whose object the
// code has found an ordinary object: a miss's stub, as miss's, whose word
// says the handler's megamorphic step (missMegaSlot) in place of its
// slot, which the misses' way (spillRoutine) enters past the write-back
// (Layout's MegaEntry), so that a miss costs what the handler's own does
// -- its shared cache, its own-table scan, a dictionary entry's read --
// with no second probe of the site's entries. Where the layout has no
// such step, for typed code, and where the word cannot say the pc, the
// handler's miss (miss).
func (c *Compiler) megaMiss(pc int, w bytecode.RInstr) Label {
	op := w.Op()
	i := megaIndex(op)
	if i < 0 || c.l.MegaEntry[i] == 0 || c.t.Typed {
		return c.miss(pc, w)
	}
	if c.handlerOff(op)/8 >= int32(missMegaSlot) || pc >= 1<<(32-missHandlerBits) {
		return c.miss(pc, w)
	}
	word := uint64(pc)<<missHandlerBits | uint64(missMegaSlot+i)
	l := c.a.NewLabel()
	c.stub(stub{kind: stubMiss, at: int32(l), to: int32(c.cacheSpill()), imm: word, op: op})
	return l
}

// megaSteps reports whether the misses' ways go to the megamorphic steps
// too (megaTails): where the layout has any.
func (c *Compiler) megaSteps() bool { return c.l.MegaEntry != [len(MegaOps)]uint64{} }

// missWord is the word the spill routine runs the instruction w at pc by
// its handler from: its pc above its handler's slot in the table
// (missHandlerBits). It reports false where either is past what the word
// holds.
func (c *Compiler) missWord(pc int, w bytecode.RInstr) (uint64, bool) {
	h := c.handlerOff(w.Op()) / 8
	if h >= int32(missMegaSlot) || pc >= 1<<(32-missHandlerBits) {
		return 0, false
	}
	return uint64(pc)<<missHandlerBits | uint64(h), true
}

// icKind is the kind of site C's entry at the compile (Template's
// ICKind): from ICKinds where it has C, the megamorphic bit left out, else
// ICKind's, else ICOwn.
func (c *Compiler) icKind(C int) int {
	if C < len(c.t.ICKinds) {
		return int(c.t.ICKinds[C] &^ 0x80)
	}
	if c.t.ICKind != nil {
		return c.t.ICKind(C)
	}
	return ICOwn
}

// siteKey is site C's key and whether it is megamorphic (Template's
// SiteKey): from SiteKeys, the mark from ICKinds, where SiteKeys has C,
// else SiteKey's, else 0 and false.
func (c *Compiler) siteKey(C int) (uint32, bool) {
	if C < len(c.t.SiteKeys) {
		return c.t.SiteKeys[C], C < len(c.t.ICKinds) && c.t.ICKinds[C]&0x80 != 0
	}
	if c.t.SiteKey != nil {
		return c.t.SiteKey(C)
	}
	return 0, false
}

// icInfo is icKind's and siteKey's answers but the key: site C's kind and
// whether it is megamorphic, both from ICKinds' one byte where the tables
// have C, as a stamped read asks.
func (c *Compiler) icInfo(C int) (kind int, mega bool) {
	if C < len(c.t.ICKinds) && C < len(c.t.SiteKeys) {
		b := c.t.ICKinds[C]
		return int(b &^ 0x80), b&0x80 != 0
	}
	_, mega = c.siteKey(C)
	return c.icKind(C), mega
}

// hasSiteKeys reports whether the template gives its sites' keys, by
// table or function, which a megamorphic site's code and a dictionary
// entry's need.
func (c *Compiler) hasSiteKeys() bool {
	return len(c.t.SiteKeys) > 0 || c.t.SiteKey != nil
}

// dictKey is the key of site C where its entry, at the compile, is the
// one for dictionary objects (ICDict) and the code reads and writes it
// itself (dictRoutine, dictWriteRoutine): a name's, not an index's nor
// length's; 0 where not.
func (c *Compiler) dictKey(C int) uint32 {
	if (len(c.t.ICKinds) == 0 && c.t.ICKind == nil) || !c.hasSiteKeys() || c.l.Props.CtxDictShape == 0 || c.icKind(C) != ICDict {
		return 0
	}
	if key, _ := c.siteKey(C); key>>31 == 0 && key != c.l.AtomLength {
		return key
	}
	return 0
}

// entryDiv is how the place of a site's entry past the first's is made
// its number: shifted right by shift, then multiplied by inv, the inverse
// of the entry's size's odd part modulo 2^64 -- an exact division, the
// place being a multiple of the size.
func entryDiv(size int32) (shift uint8, inv uint64) {
	odd := uint64(size)
	for odd&1 == 0 {
		odd >>= 1
		shift++
	}
	inv = odd
	for range 6 {
		inv *= 2 - odd*inv
	}
	return shift, inv
}

// MegaOps are the operations whose handlers' megamorphic steps a miss of
// the site's entries enters (Layout's MegaEntry), by their index there.
var MegaOps = [...]bytecode.ROp{bytecode.RGetProp, bytecode.RGetMethodW, bytecode.RSetProp}

// megaIndex is op's index in MegaOps, or -1.
func megaIndex(op bytecode.ROp) int {
	for i, o := range MegaOps {
		if o == op {
			return i
		}
	}
	return -1
}

// A stub is a piece of cold code of one site that a compile makes many
// of, kept as data rather than as a closure, which the compile would
// allocate for each (later). Packed into 24 bytes: stubLea stores its
// signed offset in imm.
type stub struct {
	imm          uint64
	at, back, to int32
	kind         uint8
	x            XReg
	op           bytecode.ROp
}

// stubAt, stubBack and stubTo are a stub's labels.
func (s *stub) stubAt() Label   { return Label(s.at) }
func (s *stub) stubBack() Label { return Label(s.back) }
func (s *stub) stubTo() Label   { return Label(s.to) }

// The stubs' kinds.
const (
	// stubNaN makes x the canonical NaN and goes back.
	stubNaN = iota
	// stubLink goes to the routine to, on at back.
	stubLink
	// stubMiss counts the miss of op where a tool counts them (and as a
	// miss to a megamorphic step where imm says one, megaMiss), puts imm
	// in RCX and goes to the spill routine to.
	stubMiss
)

// stubSlow is stub's way where the stubs have no room in line (stubCap):
// as a closure under DebugX&4, sized where it is asked for (stubTagged);
// else the list grown in the zone, stubCap its new capacity. It is not
// inlined, so that stub is.
//
//go:noinline
func (c *Compiler) stubSlow(s stub) {
	if DebugX&4 != 0 {
		// Sized where they are asked for, as later's code is.
		c.stubTagged(s)
		return
	}
	c.stubs = zone.Grow(&c.z, c.stubs, 1)
	c.stubCap = cap(c.stubs)
	c.stubs = append(c.stubs, s)
}

// stubTagged lays s, its own copy, as a closure of later's, whose code a
// debugging run (DebugX&4) sizes.
func (c *Compiler) stubTagged(s stub) { c.later(func() { c.layStub(&s) }) }

// stub adds s to the compile's cold code: appended in line while the
// stubs have room (stubCap), else by stubSlow.
func (c *Compiler) stub(s stub) {
	if len(c.stubs) < c.stubCap {
		c.stubs = append(c.stubs, s)
		return
	}
	c.stubSlow(s)
}

// missHandlerBits is the bits of a miss's word to its routine
// (spillRoutine) that say its handler's slot in the table; the
// instruction's pc is the bits above.
const missHandlerBits = 10

// missMegaSlot is the first of the slots a miss's word says that are no
// handler's but MegaOps' megamorphic steps (megaMiss), one for each, at
// the top of what the word holds.
const missMegaSlot = 1<<missHandlerBits - len(MegaOps)

// spillForDirty is the misses' way into their handlers that writes the
// cache's dirty slots first (spillRoutine), deduplicated directly by the
// incrementally maintained 3-word write-back descriptor (c.cache.dw), or
// the clean spillRoutine where no slot is dirty.
func (c *Compiler) spillForDirty() Label {
	dirty := c.cache.dirty
	if dirty == 0 {
		return c.spillRoutine(false)
	}
	n := 16 - bits.LeadingZeros16(dirty)
	if n > c.wbRegs {
		c.wbRegs = n
	}
	if c.wbLaid && !c.blob {
		panic("baseline: a write-back descriptor asked for after the routine was laid")
	}
	w0, w1, w2 := c.cache.dw[0], c.cache.dw[1], c.cache.dw[2]
	if c.lastDesc.l >= 0 && w0 == c.lastDesc.w0 && w1 == c.lastDesc.w1 && w2 == c.lastDesc.w2 {
		return c.lastDesc.l
	}
	hd := descHash(w0, w1, w2)
	if l, ok := c.descs.get(w0, w1, w2, hd); ok {
		c.lastDesc.w0, c.lastDesc.w1, c.lastDesc.w2, c.lastDesc.l = w0, w1, w2, l
		return l
	}
	l0 := c.a.NewLabels(2)
	desc, l := l0, l0+1
	c.descs.put(w0, w1, w2, hd, l)
	c.lastDesc.w0, c.lastDesc.w1, c.lastDesc.w2, c.lastDesc.l = w0, w1, w2, l
	c.descList = append(zone.Grow(&c.z, c.descList, 1), descWords{l: desc, w0: w0, w1: w1, w2: w2, n: uint16(n)})
	spill := c.spillRoutine(true)
	c.laterK(coldItem{f: ckSpillOf, l: [5]int32{int32(l), int32(desc), int32(spill)}})
	return l
}

// descWords is a write-back descriptor (spillForDirty) and its label, laid with
// the compile's data (layDescs).
type descWords struct {
	_          [0]func()
	l          Label
	w0, w1, w2 uint64
	n          uint16
}

// layDescs lays the compile's write-back descriptors.
//
// A descriptor is the slot plus one of each cache register it names, 16
// bits each, then, at descCount, twice the number of registers up to its
// last named, the write-back routine's bound: the registers past it are
// not looked at.
func (c *Compiler) layDescs() {
	if c.t.Room == nil {
		if n := len(c.descList); n != 0 {
			c.a.Ensure(n*32, 0, 0)
		}
		for _, e := range c.descList {
			c.words(e.l, e.w0, e.w1, e.w2, 2*uint64(e.n))
		}
		return
	}
	for _, e := range c.descList {
		c.ensure()
		c.words(e.l, e.w0, e.w1, e.w2, 2*uint64(e.n))
	}
}

// descCount is the offset of a write-back descriptor's bound (layDescs).
const descCount = int32(2 * len(cacheRegs))

// wbRoutine is the compile's shared write-back of the slots the
// descriptor at RDX names (spillForDirty), on at R14 after it: each register's
// number to its 8-byte NaN-boxed slot, a NaN made the canonical one (layWB).
func (c *Compiler) wbRoutine() Label {
	if c.wb < 0 && !c.sharedRoutine(&c.wb, rWB) {
		c.wb = c.a.NewLabel()
	}
	return c.wb
}

// loadDoneRoutine returns the loaders' terminal jump routine.
func (c *Compiler) loadDoneRoutine() Label {
	if c.loadDone < 0 && !c.sharedRoutine(&c.loadDone, rLoadDone) {
		c.loadDone = c.a.NewLabel()
		c.laterK(coldItem{f: ckLoadDone, l: [5]int32{int32(c.loadDone)}})
	}
	return c.loadDone
}

// loaderStep returns the shared loader routine that loads slot into register x
// and jumps to next (the routine for the prefix before it). Each step is keyed
// by (next<<24 | x<<16 | slot) in the uint64 trie table c.loaders.
func (c *Compiler) loaderStep(next Label, x XReg, slot uint16) Label {
	key := uint64(uint32(next))<<24 | uint64(x)<<16 | uint64(slot)
	if c.lastLoad.l >= 0 && key == c.lastLoad.key {
		return c.lastLoad.l
	}
	hk := hash64(key)
	if l, ok := c.loaders.get(key, hk); ok {
		c.lastLoad.key, c.lastLoad.l = key, l
		return l
	}
	l := c.a.NewLabel()
	c.loaders.put(key, hk, l)
	c.lastLoad.key, c.lastLoad.l = key, l
	fail := c.loadFailRoutine()
	c.laterK(coldItem{f: ckLoader, l: [5]int32{int32(l), int32(fail), int32(next)}, r: [2]uint16{slot}, x: x})
	return l
}

// descHash is a hash of a descriptor's three packed words, for descTab.
func descHash(w0, w1, w2 uint64) uint32 {
	h := w0 ^ (w1 * 0x9E3779B97F4A7C15) ^ (w2 * 0xBF58476D1CE4E5B9)
	return hash64(h)
}

// slotOff is the window's offset of register r's 8-byte Value slot.
func slotOff(r uint16) int32 { return int32(r) * 8 }

// PanicOnRefusal has a compile's refusal by a failed check panic, as the
// check did, rather than be an error: a test's switch, for the tests that
// would see a refusal as a bug.
var PanicOnRefusal bool

// errorf is a compile's refusal.
func errorf(format string, args ...any) error { return fmt.Errorf("baseline: "+format, args...) }

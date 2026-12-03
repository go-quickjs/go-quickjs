//go:build amd64 || arm64

// Package baseline is the baseline tier's compiler (internal/jit/README.md,
// "The baseline tier"): a template's register code compiled in one pass to
// amd64 code that runs on the register interpreter's frame, its pinned
// registers and its context, as the native handlers do, and does less
// than they do. It speculates nothing and never deoptimizes:
//
//   - Within a basic block, the number word of a frame slot is kept in an
//     XMM register from its first load or definition to the block's end,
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
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// Layout is what the code reads of package vm's private layout: offsets
// in the native context, the objects and the caches, and the table's
// slots, which vm fills from its types.
type Layout struct {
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
	CtxCl, ClUpvals int32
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
	// CtxEpoch is the context's address of the runtime's global epoch,
	// and ObjValn an object's count of values.
	CtxEpoch, ObjValn int32
	// An addition's: a cache entry's transition, the context's transition
	// of a setter's entry, an object's room for values and flag of being
	// extensible, a shape's index, and the most values a shape of no index
	// has.
	CacheNext, CtxSetterNext, ObjValc, ShapeIndex int32
	FlagExtensible                                uint16
	LinearScanLimit                               int32
	// CtxNull is the context's word of null, and FlagHTMLDDA the flag of
	// an object that is == null.
	CtxNull     int32
	FlagHTMLDDA uint16
	// A typed array's: the context's type word of its data and address of
	// the views' epoch, the object's data (its extension's, past it), the
	// data's elements, length, epoch and kind, the flag of an object with
	// data, the class, the element lattice's bit, and the kinds' values.
	CtxTypedType, CtxTypedEpoch, ObjExtData, TData, TLength, TEpoch, TKind int32
	FlagHasData                                                            uint16
	ClassTyped, ElemTyped                                                  uint8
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
	// A write's: a key's flag of writable, and a shape's of a layout
	// RegExp's fast paths trust.
	KeyWritable   uint32
	ShapePristine int32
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
	// goes on at; BLBigFn the func value of the BigInt operators' call
	// (vm's nativeBLBig), 0 where there is none; BLCompareFn that of a
	// comparison of what is no number (vm's nativeBLCompare); BLPropFn
	// that of a megamorphic site's read or write its probes found nothing
	// for (vm's nativeBLProp).
	CtxCallH, CtxAfter int32
	BLBigFn            uint64
	BLCompareFn        uint64
	BLPropFn           uint64
	// The owned calls (vm's native_owned.go): Owned the owned variant's
	// handlers of call_w, call_method_w, call_w_t, call_mw_t and new_w, 0 where
	// there are none; OwnedCont its blCont routine, which a return into a
	// caller's code finishes the caller's state by, back at R14; CtxBLRet
	// and CtxBLNext the context's words the code gives the handler its
	// continuation and its code past the call in; CtxV0 and CtxV1 the
	// scratch words a return leaves its value in; BLTable the baseline
	// table's address, R13 once the code has it back.
	Owned               [5]uint64
	OwnedCont           uint64
	CtxBLRet, CtxBLNext int32
	CtxV0, CtxV1        int32
	BLTable             uint64
	// A BigInt held in its Value: from ShortIntBase up, one of the int64
	// range, its low ShortBigLowBits bits in its number word and its high
	// ones the byte of the context's CtxBigHigh table its pointer word
	// points at; from ShortBigBase up, one past it, below 2^64 in
	// magnitude, its 65 bits' high ones the byte of CtxBigHighX's.
	ShortIntBase, ShortBigBase uint64
	ShortBigLowBits            uint8
	CtxBigHigh, CtxBigHighX    int32
	// TReadonly is a typed array's data's flag of a view that may not be
	// written.
	TReadonly int32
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
	// CodeAddr is Code's first instruction's address, RBX's at pc 0.
	CodeAddr uintptr
	// Lattice is the template's operand lattice as the compile finds it,
	// LatticeAddr its first byte's address, which the code records into.
	Lattice     []uint8
	LatticeAddr uintptr
	// EdgesAddr is the address of the template's count of its back edges'
	// work (closureCode's jitRegEdges); ICAddr its first cache entry's.
	EdgesAddr, ICAddr uintptr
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
	// ICProto2 (the prototype's, or its prototype's, by their shapes).
	ICKind func(C int) int
	// SiteKey reports the key, an atom, of site C (0 where it has none),
	// and whether the site's entry has been filled again by the compile
	// (megamorphic).
	SiteKey func(C int) (uint32, bool)
	// ConstNumber reports constant i's number word, where it is a number
	// (canonical, a NaN the canonical one).
	ConstNumber func(i int) (uint64, bool)
	// BigMarks reports what the slow paths marked of the operator at pc
	// whose operands were BigInts (vm's regBigOf): one in the int64 range
	// whose result was one too (bigs), and any mark at all. Nil where
	// nothing reads the marks (Plain).
	BigMarks func(pc int) (bigs, any bool)
	// Runs and Misses, where not 0, are the addresses of a tool's counts,
	// by operation, of the instructions run by their handlers and of the
	// owned instructions' misses into theirs ([256]uint64 each).
	Runs, Misses uintptr
	// EntryFails, where not 0, is the address of a tool's count of the
	// entries whose loads found a slot their block holds no number, the
	// instruction run by its handler (loaderOf).
	EntryFails uintptr
}

// The kinds of a cache entry a site's code reads in line (Template's
// ICKind).
const (
	ICOwn = iota
	ICCell
	ICProto1
	ICProto2
)

// Stats are what a compile made.
type Stats struct {
	// Owned is the instructions the compiler made code of its own for;
	// Handlers those run by their handlers.
	Owned, Handlers int
	// Hot is the bytes of the code's own path, before its cold part.
	Hot int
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
	a Asm
	// arch is what the architecture's templates keep of a compile.
	arch   archState
	l      *Layout
	t      *Template
	labels []Label
	entry  []Label
	leader []bool
	cold   []func()
	stubs  []stub
	// marks and markTags are a tool's marks of the cold pieces (WantAt).
	marks    []Label
	markTags []string
	cache    cache
	stats    Stats
	// loaders are the shared loads of entries, by the slots they load.
	loaders map[loadKey]Label
	// pool holds the compile's snapshots of the cache's entries.
	pool []centry
	// loadDone is the loaders' last jump, loadFail their way into the
	// handler, and clear the clearing of a pointer word, -1 until asked
	// for.
	loadDone, loadFail, clear, slotStore, set, typed, zero16, typedStore, appendR, fillR, wide32, mega, megaW, setAdd, prim, strEq Label
	// maxX is the last of the cache's registers the compile uses.
	maxX XReg
	// wb is the shared write-back by a descriptor (wbRoutine), spill the
	// misses' ways into their handlers without and with one, -1 until
	// asked for; descs are the descriptors, by their words.
	wb    Label
	spill [2]Label
	descs map[[len(cacheRegs)]uint16]Label
	// spills are the misses' ways into their handlers, by descriptor.
	spills map[Label]Label
	// plains are the words of the plain handlers' addresses, by operation.
	plains map[bytecode.ROp]Label
	// wbRegs is how many of the cache's registers the descriptors name,
	// which the write-back routine, laid last, looks at.
	wbRegs int
	wbLaid bool
	// learns are the shared learnings of a number's kind, by register.
	learns [len(cacheRegs)]Label
	// barrier and proto are the compile's shared routines of a pointer's
	// store while the collector marks and of a prototype's or a
	// polymorphic entry's lookup, -1 until asked for.
	barrier, proto Label
	// heads are the heads of the loops of one block, by pc: the slots
	// their prologue loads, which the loop's back edge keeps in the same
	// registers and jumps past it with.
	heads map[int]*loopHead
}

// loopHead is a loop of one block's head: the registers its prologue
// gives its slots, and where its body begins past them.
type loopHead struct {
	regs  []centry
	body  Label
	bound bool
}

// Compile compiles t's code: the machine code, the offset of each
// instruction's entry in it (the pc map), and what it made.
//
// A template the compiler cannot compile -- a case no template of it
// handles, which a check of its own finds -- is refused: an error, and no
// code, so that the interpreter runs it.
func (c *Compiler) Compile(l *Layout, t *Template) (code []byte, offs []uint32, st Stats, err error) {
	defer func() {
		if r := recover(); r != nil {
			if PanicOnRefusal {
				panic(r)
			}
			code, offs, st, err = nil, nil, Stats{}, errorf("%v", r)
		}
	}()
	c.a.Reset()
	c.l, c.t, c.stats, c.cold, c.pool, c.stubs = l, t, Stats{}, c.cold[:0], c.pool[:0], c.stubs[:0]
	c.marks, c.markTags = c.marks[:0], c.markTags[:0]
	n := len(t.Code)
	a := &c.a
	c.labels = grow(c.labels, n)
	c.entry = grow(c.entry, n)
	c.leader = growBool(c.leader, n)
	for pc := range n {
		c.labels[pc], c.entry[pc] = a.NewLabel(), a.NewLabel()
	}
	clear(c.loaders)
	c.barrier, c.proto, c.clear, c.loadDone, c.loadFail, c.slotStore, c.set = -1, -1, -1, -1, -1, -1, -1
	c.typed, c.zero16, c.typedStore, c.appendR, c.fillR, c.wide32, c.mega, c.megaW, c.prim, c.strEq = -1, -1, -1, -1, -1, -1, -1, -1, -1, -1
	c.maxX = cacheRegs[0]
	c.wb, c.spill, c.wbRegs, c.wbLaid = -1, [2]Label{-1, -1}, 0, false
	for i := range c.learns {
		c.learns[i] = -1
	}
	clear(c.descs)
	clear(c.spills)
	clear(c.plains)
	if c.loaders == nil {
		c.loaders = map[loadKey]Label{}
		c.descs = map[[len(cacheRegs)]uint16]Label{}
		c.spills = map[Label]Label{}
		c.plains = map[bytecode.ROp]Label{}
	}
	c.archReset()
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
		if c.leader[pc] {
			c.endBlock()
		}
		a.Bind(c.labels[pc])
		if c.cache.n == 0 {
			a.Bind(c.entry[pc])
			if h := c.heads[pc]; h != nil && !t.Typed {
				c.prologue(pc, h)
			}
		} else {
			// Entered from a miss or an exit, with the slots the block
			// holds in the frame alone.
			c.entryStub(pc)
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
	hot := a.NewLabel()
	a.Bind(hot)
	c.trap()
	for i := 0; i < len(c.cold); i++ {
		c.cold[i]()
	}
	if t.WantAt && len(c.stubs) != 0 {
		lb := a.NewLabel()
		a.Bind(lb)
		c.marks = append(c.marks, lb)
		c.markTags = append(c.markTags, "stubs")
	}
	for _, s := range c.stubs {
		c.layStub(s)
	}
	if c.wb >= 0 {
		// Last, once every descriptor is known.
		c.layWB()
	}
	if c.barrier >= 0 {
		// Last, once every register the cache uses is known.
		c.layBarrier()
	}
	c.archFinish()
	code, err = a.Finish()
	if err != nil {
		return nil, nil, c.stats, err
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
	offs = make([]uint32, n)
	for pc := range n {
		offs[pc] = uint32(a.Offset(c.entry[pc]))
	}
	if n > 0 {
		// The function's entry from the table, through its mark of use.
		offs[0] = uint32(a.Offset(start))
	}
	if t.WantAt {
		c.stats.At = make([]uint32, n)
		for pc := range n {
			c.stats.At[pc] = uint32(a.Offset(c.labels[pc]))
		}
		for i, lb := range c.marks {
			c.stats.ColdAt = append(c.stats.ColdAt, uint32(a.Offset(lb)))
			c.stats.ColdTags = append(c.stats.ColdTags, c.markTags[i])
		}
	}
	return code, offs, c.stats, nil
}

// blocks marks the instructions that begin a basic block: the targets of
// jumps, and those after a jump or after an instruction run by its
// handler, which may go on anywhere.
func (c *Compiler) blocks() {
	code := c.t.Code
	for pc, w := range code {
		if t, ok := c.target(pc, w); ok && t >= 0 && t < len(code) {
			c.leader[t] = true
			if pc+1 < len(code) {
				c.leader[pc+1] = true
			}
			if _, step := stepOps.get(w.Op()); step && pc+2 < len(code) {
				c.leader[pc+2] = true
			}
		}
	}
}

// loops finds the loops of one block: a backward branch to the start of
// its own block, with no other block's start between.
func (c *Compiler) loops() {
	clear(c.heads)
	if c.heads == nil {
		c.heads = map[int]*loopHead{}
	}
	code := c.t.Code
	for pc, w := range code {
		t, ok := c.target(pc, w)
		if !ok || t > pc || t < 0 {
			continue
		}
		// One block: no leader past its start, and no instruction in it
		// its handler runs, which ends a block wherever it is.
		one := true
		for i := t + 1; i <= pc; i++ {
			if c.leader[i] || !c.templated(code[i-1].Op()) {
				one = false
				break
			}
		}
		if one {
			c.heads[t] = &loopHead{body: c.a.NewLabel()}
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
	var slots []uint16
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
	c.a.Bind(h.body)
	h.regs, h.bound = c.snapshot(), true
}

// target0 reports whether w at pc is a branch the compiler owns.
func target0(pc int, w bytecode.RInstr) bool {
	_, ok := target(pc, w)
	return ok
}

// target is the pc a jump of w at pc goes to, where w is one of the jumps
// the compiler owns.
func target(pc int, w bytecode.RInstr) (int, bool) {
	switch w.Op() {
	case bytecode.RJmp, bytecode.RJmpF, bytecode.RJmpT:
		return pc + 1 + int(int32(w.BC())), true
	}
	if _, ok := cmpOps.get(w.Op()); ok {
		return pc + 1 + int(w.SC()), true
	}
	if _, ok := stepOps.get(w.Op()); ok {
		return pc + 1 + int(w.SC()), true
	}
	if _, ok := eqOps.get(w.Op()); ok {
		return pc + 1 + int(w.SC()), true
	}
	if _, ok := cmpUpvalOps.get(w.Op()); ok {
		return pc + 1 + int(w.SC()), true
	}
	switch w.Op() {
	case bytecode.RIterNext, bytecode.RJNull, bytecode.RJNotNull, bytecode.RJTypeof:
		return pc + 1 + int(w.SC()), true
	}
	return 0, false
}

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

func grow(s []Label, n int) []Label {
	if cap(s) < n {
		return make([]Label, n)
	}
	return s[:n]
}

func growBool(s []bool, n int) []bool {
	if cap(s) < n {
		return make([]bool, n)
	}
	s = s[:n]
	clear(s)
	return s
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
	c.cold = append(c.cold, f)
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
	snap := c.snapshot()
	word, ok := c.missWord(pc, w)
	if !ok {
		c.later(func() {
			a.Bind(l)
			c.count(c.t.Misses, w.Op())
			c.writeBack(snap)
			c.toHandler(pc, w)
		})
		return l
	}
	spill := c.spillOf(c.descOf(snap))
	c.stub(stub{kind: stubMiss, at: l, to: spill, imm: word, op: w.Op()})
	return l
}

// missWord is the word the spill routine runs the instruction w at pc by
// its handler from: its pc above its handler's slot in the table
// (missHandlerBits). It reports false where either is past what the word
// holds.
func (c *Compiler) missWord(pc int, w bytecode.RInstr) (uint64, bool) {
	h := c.handlerOff(w.Op()) / 8
	if h >= 1<<missHandlerBits || pc >= 1<<(32-missHandlerBits) {
		return 0, false
	}
	return uint64(pc)<<missHandlerBits | uint64(h), true
}

// A stub is a piece of cold code of one site that a compile makes many
// of, kept as data rather than as a closure, which the compile would
// allocate for each (later).
type stub struct {
	kind     uint8
	x        XReg
	op       bytecode.ROp
	at       Label
	back, to Label
	off      int32
	imm      uint64
}

// The stubs' kinds.
const (
	// stubNaN makes x the canonical NaN and goes back.
	stubNaN = iota
	// stubLea puts R12+off in RAX and goes to the routine to, on at back.
	stubLea
	// stubLink goes to the routine to, on at back.
	stubLink
	// stubImm puts imm in RAX and goes to the routine to, on at back.
	stubImm
	// stubStoreAt stores R8 at [RAX+8], a pointer word, where it differs,
	// by the barrier's routine to, on at back.
	stubStoreAt
	// stubMiss counts the miss of op where a tool counts them, puts imm
	// in RCX and goes to the spill routine to.
	stubMiss
)

// stub adds s to the compile's cold code.
func (c *Compiler) stub(s stub) {
	if DebugX&4 != 0 {
		// Sized where they are asked for, as later's code is.
		c.later(func() { c.layStub(s) })
		return
	}
	c.stubs = append(c.stubs, s)
}

// missHandlerBits is the bits of a miss's word to its routine
// (spillRoutine) that say its handler's slot in the table; the
// instruction's pc is the bits above.
const missHandlerBits = 10

// descOf is the label of the write-back descriptor of snap's dirty slots,
// or -1 where none is: for each cache register, the slot it holds dirty
// plus one, or 0, a 16-bit word. Descriptors are shared by every block
// that has the same.
func (c *Compiler) descOf(snap []centry) Label {
	var d [len(cacheRegs)]uint16
	any := false
	for _, e := range snap {
		if e.dirty {
			d[e.x-cacheRegs[0]] = e.slot + 1
			c.wbRegs = max(c.wbRegs, int(e.x-cacheRegs[0])+1)
			any = true
		}
	}
	if !any {
		return -1
	}
	if c.wbLaid {
		panic("baseline: a write-back descriptor asked for after the routine was laid")
	}
	if l, ok := c.descs[d]; ok {
		return l
	}
	a := &c.a
	l := a.NewLabel()
	c.descs[d] = l
	c.later(func() {
		var q [len(d) / 4]uint64
		for i := range q {
			q[i] = uint64(d[4*i]) | uint64(d[4*i+1])<<16 | uint64(d[4*i+2])<<32 | uint64(d[4*i+3])<<48
		}
		c.words(l, q[:]...)
	})
	return l
}

// wbRoutine is the compile's shared write-back of the slots the
// descriptor at RDX names (descOf), on at R14 after it: each register's
// number to its slot, a NaN made the canonical one, then each slot's
// pointer word cleared, by the barrier's routine while the collector
// marks (layWB).
func (c *Compiler) wbRoutine() Label {
	if c.wb < 0 {
		c.wb = c.a.NewLabel()
		c.barrierRoutine()
	}
	return c.wb
}

// loadKey is a key of the slots a snapshot's entries load and their
// registers, in order.
type loadKey struct {
	n    uint8
	x    [len(cacheRegs)]uint8
	slot [len(cacheRegs)]uint16
}

func loadKeyOf(snap []centry) loadKey {
	k := loadKey{n: uint8(len(snap))}
	for i, e := range snap {
		k.x[i], k.slot[i] = uint8(e.x), e.slot
	}
	return k
}

// slotOff is the window's offset of register r's number word.
func slotOff(r uint16) int32 { return int32(r) * 16 }

// PanicOnRefusal has a compile's refusal by a failed check panic, as the
// check did, rather than be an error: a test's switch, for the tests that
// would see a refusal as a bug.
var PanicOnRefusal bool

// errorf is a compile's refusal.
func errorf(format string, args ...any) error { return fmt.Errorf("baseline: "+format, args...) }

//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"encoding/binary"
	"errors"
	"iter"
	"math"
	"math/bits"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/fdlibm"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/baseline"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// jitSSABackend reports whether this architecture has the new pipeline.
const jitSSABackend = true

// jitEncoding is how a Value lies in memory, for generated code, and what
// of an Object it reads: an array's class, flags, length and elements,
// which no Go code changes while native code runs, since nothing else runs
// on a runtime's goroutine then and no other goroutine may use the runtime.
// TestJITObjectLayout holds the fields' widths to what native code loads.
var jitEncoding = abi.Encoding{
	ValueSize:         int32(unsafe.Sizeof(Value(0))),
	NumOffset:         0,
	HeapRefPrefix:     heap.HeapRefPrefix,
	TagBase:           heap.TagBase,
	TagObject:         heap.TagObject,
	TagString:         heap.TagString,
	TagSymbol:         heap.TagSymbol,
	TagHeapBigInt:     heap.TagHeapBigInt,
	TagAccessor:       heap.TagAccessor,
	TagCell:           heap.TagCell,
	ShortBigBase:      heap.ShortBigIntBase,
	HeaderKind:        int32(unsafe.Offsetof(heap.Header{}.Kind)),
	HeaderFlags:       int32(unsafe.Offsetof(heap.Header{}.Flags)),
	HeaderAux16:       int32(unsafe.Offsetof(heap.Header{}.Aux16)),
	HeapBigHead:       uint64(heap.KindHeapBigInt) | uint64(heap.ColorYoung|heap.FlagLogged)<<8 | 1<<32,
	HeapBigSize:       heap.HeapBigIntHdrSize + 8,
	HeaderAux32:       int32(unsafe.Offsetof(heap.Header{}.Aux32)),
	ObjVals:           int32(unsafe.Offsetof(heap.ObjectHeader{}.Vals)),
	ObjValn:           int32(unsafe.Offsetof(heap.ObjectHeader{}.Valn)),
	ObjInlineCap:      int32(unsafe.Offsetof(heap.ObjectHeader{}.InlineCap)),
	ArrElems:          int32(unsafe.Offsetof(heap.ArrayHeader{}.Elems)),
	ArrLen:            int32(unsafe.Offsetof(heap.ArrayHeader{}.Length)),
	ArrArrayLen:       int32(unsafe.Offsetof(heap.ArrayHeader{}.ArrayLen)),
	VAAllocCap:        int32(unsafe.Offsetof(heap.ValueArrayHeader{}.AllocCap)),
	VAInitLen:         int32(unsafe.Offsetof(heap.ValueArrayHeader{}.InitLen)),
	ValueArrayHdrSize: heap.ValueArrayHdrSize,
	CellValue:         int32(unsafe.Offsetof(heap.CellHeader{}.Value)),
	StrLength:         int32(unsafe.Offsetof(heap.StringHeader{}.Length)),
	StrByteLen:        int32(unsafe.Offsetof(heap.StringHeader{}.ByteLen)),
	StringHdrSize:     heap.StringHdrSize,
	KindFlatASCII:     uint8(heap.KindFlatASCIIString),
	KindRecordWord:    uint8(heap.KindRecordWord),
	RecordWordMask:    int32(unsafe.Offsetof(heap.RecordWordObj{}.Mask)),
	RecordWordHdrSize: heap.RecordWordHdrSize,
	FuncExtern:        int32(unsafe.Offsetof(heap.FunctionHeader{}.Extern)),
	ExternSlotData:    int32(unsafe.Offsetof(heap.ExternSlot{}.Data)),
	ShapeRecordID:     int32(unsafe.Offsetof(shape{}.recordID)),
	FlagLogged:        heap.FlagLogged,
	FlagCarded:        heap.FlagCarded,
	FlagHasExtern:     heap.FlagHasExtern,
	CardShift:         heap.CardShift,
	MaxImmixObjSize:   heap.MaxImmixObjSize,
	Undefined:         uint64(Undefined),
	Null:              uint64(Null),
	True:              uint64(True),
	False:             uint64(False),
	Uninitialized:     uint64(uninitialized),
	Hole:              uint64(elemHole),
	CanonicalNaN:      canonicalNaN,
	UndefinedCell:     uint64(uintptr(unsafe.Pointer(&jitUndefinedCell))),
	BigDigits:         heap.HeapBigIntHdrSize,
	RandomCount:       int32(unsafe.Offsetof(mathRandom{}.count)),
	RandomNumbers:     int32(unsafe.Offsetof(mathRandom{}.numbers)),
	ObjectShape:       int32(unsafe.Offsetof(heap.ObjectHeader{}.Aux32)),
	ObjectProps:       int32(unsafe.Offsetof(heap.ObjectHeader{}.Vals)),
	ObjectRoom:        int32(objectRoom),
	ObjectPropsLen:    int32(unsafe.Offsetof(heap.ObjectHeader{}.Valn)),
	ShapeProto:        int32(unsafe.Offsetof(shape{}.proto)),
	ShapeNum:          int32(unsafe.Offsetof(shape{}.num)),
	WriteBarrier:      jit.WriteBarrier(),
	CallGo:            jit.CallGo(),
	BigFast:           uint64(jitBigFastAddr()),
	LeafFast:          uint64(jitLeafFastAddr()),
	GoFast:            uint64(jitGoFastAddr()),
	JITIn:             jitInAddr(),
	JITInFast:         jitInFastAddr(),
	LinkInRoutine:     jitLinkInAddr(),
	TypedRead:         [2]uint64{blRoutineAddr(baseline.TypedElemRead), blRoutineAddr(baseline.TypedElemRead + 1)},
	TypedWrite:        [2]uint64{blRoutineAddr(baseline.TypedElemWrite), blRoutineAddr(baseline.TypedElemWrite + 1)},
	LinkTailRoutine:   jitLinkTailAddr(),
	GoStubs:           jitGoStubs(),
	StoreRef:          jit.StoreRef(),
	StackRoom:         jit.StackRoom(),
	CPU:               abi.HostCPU(),
	ShapeKeys:         int32(unsafe.Offsetof(shape{}.keys)),
	ShapeLen:          int32(unsafe.Offsetof(shape{}.n)),
	ShapeNext:         int32(unsafe.Offsetof(shape{}.next)),
	ShapeNextKey:      int32(unsafe.Offsetof(shape{}.nextKey)),
	ShapeNextFlags:    int32(unsafe.Offsetof(shape{}.nextFlags)),
	ShapeIndex:        int32(unsafe.Offsetof(shape{}.index)),
	LinearScan:        linearScanLimit,
	PropDefault:       uint8(propDefault),
	KeySize:           int32(unsafe.Sizeof(propKey{})),
	PropertyKey:       int32(unsafe.Offsetof(propKey{}.key)),
	PropertyFlags:     int32(unsafe.Offsetof(propKey{}.flags)),

	Accessor:       heap.TagAccessor,
	AccessorGetter: int32(unsafe.Offsetof(heap.AccessorObj{}.Getter)),
	AccessorSetter: int32(unsafe.Offsetof(heap.AccessorObj{}.Setter)),

	ClassObject:     uint8(ClassObject),
	ClassProxy:      uint8(ClassProxy),
	ClassFunction:   uint8(ClassFunction),
	PropNotData:     uint8(propAccessor | propPrivate | propDeleted),
	PropNotWritable: uint8(propAccessor | propPrivate | propDeleted | propUninit | propWritable),
	PropWritable:    uint8(propWritable),
	PropUninit:      uint8(propUninit),

	ObjectClass:        int32(unsafe.Offsetof(heap.ObjectHeader{}.Kind)),
	ObjectFlags:        int32(unsafe.Offsetof(heap.ObjectHeader{}.Aux16)),
	ObjectData:         int32(unsafe.Offsetof(heap.ExoticHeader{}.Extern)),
	IterState:          int32(unsafe.Offsetof(iterObject{}.st)),
	ClassCursor:        uint8(ClassCursor),
	IterDone:           int32(unsafe.Offsetof(iterState{}.done)),
	IterArr:            int32(unsafe.Offsetof(iterState{}.arr)),
	IterIdx:            int32(unsafe.Offsetof(iterState{}.idx)),
	IterForIn:          int32(unsafe.Offsetof(iterState{}.forIn)),
	ForInState:         int32(unsafe.Offsetof(forInObject{}.in) - unsafe.Offsetof(iterObject{}.st)),
	ForInKeys:          int32(unsafe.Offsetof(forInState{}.keys)),
	ForInObj:           int32(unsafe.Offsetof(forInState{}.obj)),
	ForInShapeID:       int32(unsafe.Offsetof(forInState{}.shapeID)),
	ForInIndexKeys:     int32(unsafe.Offsetof(forInState{}.indexKeys)),
	ForInRec:           int32(unsafe.Offsetof(forInState{}.rec)),
	ForInRecKeys:       int32(unsafe.Offsetof(forInState{}.recKeys)),
	ForInRecRef:        int32(unsafe.Offsetof(forInState{}.recRef)),
	ForInRecWord:       int32(unsafe.Offsetof(forInState{}.recWord)),
	ForInLayoutEnd:     int32(unsafe.Offsetof(forInState{}.layoutEnd)),
	RecordDense:        int32(unsafe.Offsetof(ordElems{}.dense)),
	RecordRoom:         int32(unsafe.Sizeof(ordElems{})),
	RecordTag:          heap.TagElemsRecordSlot,
	FlagRecord:         uint8(objElemRecord >> 8),
	FlagWatched:        uint8(objElemsWatched >> 8),
	ShapeUnique:        int32(unsafe.Offsetof(shape{}.unique)),
	ShapeSide:          int32(unsafe.Offsetof(shape{}.side)),
	SideForIn:          int32(unsafe.Offsetof(shapeSide{}.forIn)),
	EnumKeys:           int32(unsafe.Offsetof(forInKeys{}.keys)),
	EnumAtoms:          int32(unsafe.Offsetof(forInKeys{}.atoms)),
	ForInAtoms:         int32(unsafe.Offsetof(forInState{}.atoms)),
	EdgeClock:          abi.EdgeClockCounter,
	HostForInLast:      int32(unsafe.Offsetof(Runtime{}.forInLast)),
	ForInSpare:         uint16(unsafe.Offsetof(forInObject{}.spare)),
	HostDictKeys:       int32(unsafe.Offsetof(Runtime{}.dictKeys)),
	DictShape:          int32(unsafe.Offsetof(dictKeys{}.shape)),
	DictKeys:           int32(unsafe.Offsetof(dictKeys{}.keys)),
	DictWord:           int32(unsafe.Offsetof(dictKeys{}.word)),
	DictBits:           int32(unsafe.Offsetof(dictKeys{}.bits)),
	DictAt:             int32(unsafe.Offsetof(dictKeys{}.at)),
	DictN:              int32(unsafe.Offsetof(dictKeys{}.n)),
	HostIntStrings:     int32(unsafe.Offsetof(Runtime{}.intStrings)),
	HostNumberStrings:  int32(unsafe.Offsetof(Runtime{}.numberStrings)),
	HostNumberPool:     int32(unsafe.Offsetof(Runtime{}.jitNumbers)),
	NumberBlockBytes:   heap.StringHdrSize,
	HostRealm:          int32(unsafe.Offsetof(Runtime{}.Realm)),
	ForInChains:        int32(unsafe.Offsetof(Realm{}.forInChains)),
	ChainSize:          int32(unsafe.Sizeof(forInChain{})),
	ChainProto:         int32(unsafe.Offsetof(forInChain{}.proto)),
	ChainCell:          int32(unsafe.Offsetof(forInChain{}.cell)),
	CellValid:          int32(unsafe.Offsetof(protoCell{}.valid)),
	RealmProtoStr:      int32(unsafe.Offsetof(Realm{}.proto) + unsafe.Offsetof(intrinsics{}.str)),
	RealmProtoNum:      int32(unsafe.Offsetof(Realm{}.proto) + unsafe.Offsetof(intrinsics{}.number)),
	RealmProtoBool:     int32(unsafe.Offsetof(Realm{}.proto) + unsafe.Offsetof(intrinsics{}.boolean)),
	IterIter:           int32(unsafe.Offsetof(iterState{}.iter)),
	IterNext:           int32(unsafe.Offsetof(iterState{}.next)),
	MapIterData:        jitTypeWord((*mapIterData)(nil)),
	MapIterMap:         int32(unsafe.Offsetof(mapIterData{}.m)),
	MapIterKind:        int32(unsafe.Offsetof(mapIterData{}.kind)),
	MapIterDone:        int32(unsafe.Offsetof(mapIterData{}.done)),
	MapIterAt:          int32(unsafe.Offsetof(mapIterData{}.at) + unsafe.Offsetof(mapCursor{}.i)),
	MapIterGen:         int32(unsafe.Offsetof(mapIterData{}.at) + unsafe.Offsetof(mapCursor{}.gen)),
	MapIterLast:        int32(unsafe.Offsetof(mapIterData{}.at) + unsafe.Offsetof(mapCursor{}.last)),
	MapEntries:         int32(unsafe.Offsetof(jsMap{}.entriesRef)),
	MapEntriesLen:      int32(unsafe.Offsetof(jsMap{}.entriesLen)),
	MapSeqs:            int32(unsafe.Offsetof(jsMap{}.seqs)),
	MapGen:             int32(unsafe.Offsetof(jsMap{}.gen)),
	MapKeys:            uint8(mapIterKeys),
	MapValues:          uint8(mapIterValues),
	MapDeleted:         uint64(deletedKey),
	ClassGenerator:     uint8(ClassGenerator),
	GenClosure:         int32(unsafe.Offsetof(generator{}.cl)),
	GenCallee:          int32(unsafe.Offsetof(generator{}.callee)),
	GenThis:            int32(unsafe.Offsetof(generator{}.this)),
	GenVals:            int32(unsafe.Offsetof(generator{}.vals)),
	GenPC:              int32(unsafe.Offsetof(generator{}.pc)),
	GenRare:            int32(unsafe.Offsetof(generator{}.rare)),
	GenSaved:           int32(unsafe.Offsetof(generator{}.saved)),
	GenState:           int32(unsafe.Offsetof(generator{}.state)),
	GenStarted:         int32(unsafe.Offsetof(generator{}.started)),
	GenDelegating:      int32(unsafe.Offsetof(generator{}.delegating)),
	GenSuspendedYield:  uint8(genSuspendedYield),
	GenExecuting:       uint8(genExecuting),
	GenCompleted:       uint8(genCompleted),
	GenRoom:            int32(unsafe.Offsetof(generator{}.room)),
	GenRoomCursor:      int32(unsafe.Offsetof(genLoopBlock{}.cur)),
	GenIterFrom:        int32(unsafe.Offsetof(genIterationCache{}.from)),
	GenIterCell:        int32(unsafe.Offsetof(genIterationCache{}.cell)),
	GenIterNextObj:     int32(unsafe.Offsetof(genIterationCache{}.next) + unsafe.Offsetof(ownProp{}.o)),
	GenIterNextIdx:     int32(unsafe.Offsetof(genIterationCache{}.next) + unsafe.Offsetof(ownProp{}.i)),
	GenIterIterObj:     int32(unsafe.Offsetof(genIterationCache{}.iter) + unsafe.Offsetof(ownProp{}.o)),
	GenIterIterIdx:     int32(unsafe.Offsetof(genIterationCache{}.iter) + unsafe.Offsetof(ownProp{}.i)),
	FuncData:           jitTypeWord((*funcData)(nil)),
	FuncClosure:        int32(unsafe.Offsetof(funcData{}.closure)),
	FuncCtorRoot:       int32(unsafe.Offsetof(funcData{}.ctorRoot)),
	ShapePoolRoom:      int32(unsafe.Offsetof(shape{}.poolRoom)),
	FuncOwnProps:       int32(unsafe.Offsetof(funcData{}.propsMaterialized)),
	FuncLength:         int32(unsafe.Offsetof(funcData{}.length)),
	FuncName:           int32(unsafe.Offsetof(funcData{}.name) + unsafe.Offsetof(funcName{}.v)),
	FuncBound:          uint16(unsafe.Offsetof(funcData{}.bound)),
	ClosureFn:          int32(unsafe.Offsetof(closure{}.fn)),
	FuncCaptures:       heap.FunctionHdrSize,
	CodeEnv:            int32(unsafe.Offsetof(closureCode{}.env)),
	CodeReg:            int32(unsafe.Offsetof(closureCode{}.reg)),
	ClosureRealm:       int32(unsafe.Offsetof(closure{}.realm)),
	ClosureCode:        int32(unsafe.Offsetof(closure{}.closureCode)),
	ClosureHint:        int32(unsafe.Offsetof(closureCode{}.jitHint)),
	Mega:               true,
	FuncExtra:          int32(unsafe.Offsetof(funcData{}.extra)),
	ExtraThisAt:        int32(unsafe.Offsetof(funcExtra{}.thisAt)),
	ExtraLexThisRef:    int32(unsafe.Offsetof(funcExtra{}.lexThisRef)),
	ExtraRare:          int32(unsafe.Offsetof(funcExtra{}.rare)),
	ThisBindingValue:   int32(unsafe.Offsetof(thisBinding{}.value)),
	ThisBindingInit:    int32(unsafe.Offsetof(thisBinding{}.init)),
	HintSlotSize:       int32(unsafe.Sizeof(jitHintSlot{})),
	HintSlotFn:         int32(unsafe.Offsetof(jitHintSlot{}.fn)),
	HintSlotLink:       int32(unsafe.Offsetof(jitHintSlot{}.link)),
	LinkEntry:          int32(unsafe.Offsetof(jitLink{}.entry)),
	LinkBody:           int32(unsafe.Offsetof(jitLink{}.body)),
	LinkIn:             int32(unsafe.Offsetof(jitLink{}.in)),
	LinkParams:         int32(unsafe.Offsetof(jitLink{}.params)),
	LinkFrame:          int32(unsafe.Offsetof(jitLink{}.frame)),
	LinkFlags:          int32(unsafe.Offsetof(jitLink{}.flags)),
	LinkGen:            int32(unsafe.Offsetof(jitLink{}.gen)),
	ClassArray:         uint8(ClassArray),
	ClassTypedArray:    uint8(ClassTypedArray),
	ClassArguments:     uint8(ClassArguments),
	FlagMapped:         uint8(objMappedArguments),
	TypedKind:          int32(heap.ExoticHdrSize + unsafe.Offsetof(heap.View{}.Kind)),
	TypedElems:         int32(heap.ExoticHdrSize + unsafe.Offsetof(heap.View{}.Data)),
	TypedLength:        int32(heap.ExoticHdrSize + unsafe.Offsetof(heap.View{}.Length)),
	TypedEpoch:         int32(heap.ExoticHdrSize + unsafe.Offsetof(heap.View{}.Epoch)),
	FlagSparse:         uint8(objHasSparseElements),
	FlagExt:            uint8(objHasExt),
	FlagData:           uint8(objHasData),
	FlagPoly:           uint8(objPolyProto >> 8),
	FlagHTMLDDA:        uint8(objHTMLDDA),
	FlagShared:         uint8(objSharedElems),
	FlagExtensible:     uint8(objExtensible),
	LengthKey:          uint32(atomLength),
	FlagLengthWritable: uint8(objArrayLengthWritable),
}

// jitPolySite is a read that met objects of shapes the code was not
// compiled for (jitEntry.poly): where each had the property, as a cache
// filled for it has it (fillPropCache).
type jitPolySite struct {
	pc    uint32
	cases []propCache
	// reads are the reads' cases past what a cache holds (jitDeepRead).
	reads []jitDeepRead
	// adds, for a write, are additions along chains deeper than a cache
	// holds (jitDeepAdd).
	adds []jitDeepAdd
	// accessors are the getters a read, or the setters a write, found on
	// the prototypes of receivers of shapes the code was not compiled for
	// (jitAccessorCase), which it is compiled again for.
	accessors []jitAccessorCase
	// accessorFns are the functions its accessors had besides their cases'
	// own: a shape's accessor another than its case's (jitAccessorFns).
	accessorFns []jitAccessorFn
	// key is, on an element read's site that met a getter by a key string,
	// that key: one key, whose getters are accessors besides
	// (jitKeyedAccessorSeen). A second key makes the site mega. nil on any
	// other.
	key *jitSiteKey
	// mega marks a read that met what no case holds, which the
	// megamorphic cache has (ssa.PropertySite's Megamorphic), or a site
	// that met what the code cannot use (jitRegDeoptSeen); missed are the
	// receivers' shapes the site deoptimized for, each with the compile of
	// the code that did (jitEntry's ssaSerial).
	mega   bool
	missed []jitMissed
	// prim marks a read or a write that met a receiver that is a
	// primitive, but not undefined or null, whose read or write throws:
	// Go reads or writes such a receiver's property on the operation's
	// branch of its own (ssa.PropertySite's Primitives), rather than at an
	// exit.
	prim bool
	// length marks a get_length's site, its cases the plain objects whose
	// own length it reads (jitRegLengthSeen).
	length bool
}

// jitMissed is a shape a property site deoptimized for, serial the last
// compile's when it did (jitState's regSerial): code compiled after it,
// of a serial past it, could have been compiled for the shape, and code
// compiled no later -- the function's and its code for a loop, from the
// same feedback -- could not (jitPolySite's missed).
type jitMissed struct {
	shape  *shape
	serial uint32
}

// jitMissedShapes is how many shapes a site deoptimizes for before it is
// megamorphic: one more than its cases hold.
const jitMissedShapes = jitPropertyCases + 1

// jitDeepAdd is an addition of a property along a shared transition, from
// from to next, to an object whose prototype chain is up[:n], each with
// the shape at its index in shapes, none intercepting it: what
// fillStoreCache finds, but for a chain of up to jitAddDepth, which a
// cache, holding two, cannot. Arrays, so that an addition is one value
// with nothing of its own on the heap; of no comparable type (its _
// field, first, taking no room), which the compiler would make an
// equality function for.
type jitDeepAdd struct {
	_      [0]func()
	from   *shape
	next   *shape
	up     [jitAddDepth]Object
	shapes [jitAddDepth]*shape
	n      uint8
}

// jitAddDepth is how deep a prototype chain an addition is compiled for.
const jitAddDepth = 6

// jitDeepAddOf is the addition of key a write just made to o, of shape
// before then, if it took a shared transition along a chain of plain
// prototypes up to jitAddDepth that none intercepts, as fillStoreCache
// requires of a cache's -- or false, as for before a layout that does not
// say o's prototype (jitChainLayout).
func (r *Runtime) jitDeepAddOf(o Object, before *shape, key Atom) (jitDeepAdd, bool) {
	a, ok := r.jitDeepAddFrom(before, r.objShape(o), r.objProto(o), key)
	if !ok {
		return jitDeepAdd{}, false
	}
	if _, ok := r.jitChainLayout(o, before); !ok {
		return jitDeepAdd{}, false
	}
	return a, true
}

// jitDeepAddFrom is jitDeepAddOf's addition of key, from shape before to
// next, to an object whose prototype is proto, with the chain as it is now.
func (r *Runtime) jitDeepAddFrom(before, next *shape, proto Object, key Atom) (jitDeepAdd, bool) {
	const plain = propAccessor | propPrivate | propDeleted | propUninit
	if before == nil || before == noShape || before.unique || next == nil || next.unique || next.parent != before || next.key != key ||
		next.flags&(plain|propWritable) != propWritable {
		return jitDeepAdd{}, false
	}
	a := jitDeepAdd{from: before, next: next}
	for p := proto; p != 0; p = r.objProto(p) {
		if int(a.n) == jitAddDepth || r.ensureProtoShape(p) == nil || !shapeClass(r.objClass(p)) || r.objSynthesizes(p, key) || !r.passesWrite(p, key) {
			return jitDeepAdd{}, false
		}
		a.up[a.n], a.shapes[a.n] = p, r.objShape(p)
		a.n++
	}
	return a, true
}

// jitPolyWriteSeenOp is what jitRegWriteSeen learns in e: the write at
// pc, its site's cache cache, of key where named, to o, of shape
// before then.
func (r *Runtime) jitPolyWriteSeenOp(e *jitEntry, pc int, cache *propCache, key Atom, named bool, o Object, before *shape) {
	if o != 0 && named && !r.globalVaries(o, key) {
		// Written once: a constant binding, whose next write is Go's too,
		// and learned then (globalCells).
		return
	}
	p := jitPolySiteAt(e, pc)
	if o != 0 && named {
		// A setter on the object's prototypes, as for a read's getter: of
		// the shape the object had, which the setter may have changed.
		if a, ok := r.jitAccessorCaseOf(o, before, key, true); ok {
			if r.jitAddAccessorCase(p, a) {
				e.polyReopt = true
			}
			return
		}
	}
	if len(p.cases)+len(p.adds) >= jitPropertyCases {
		return
	}
	c := *cache
	if c.shape == nil || c.shape == noShape || c.getter || c.next == setterNext || c.idx < 0 || c.next == nil && c.p1 != 0 {
		// No cache: an addition along a chain deeper than one holds, as
		// the object took it.
		if o == 0 || !named {
			return
		}
		a, ok := r.jitDeepAddOf(o, before, key)
		if !ok || slices.ContainsFunc(p.adds, func(k jitDeepAdd) bool { return k.from == a.from }) {
			return
		}
		p.adds = append(p.adds, a)
		e.polyReopt = true
		return
	}
	if slices.ContainsFunc(p.cases, func(k propCache) bool { return k.shape == c.shape }) {
		return
	}
	// Not its earlier entries, which the interpreter changes in place and
	// no case's reader reads: a snapshot shares the cases (jitPolyTake).
	c.poly = nil
	p.cases = append(p.cases, c)
	e.polyReopt = true
}

// jitPropertyCases is how many shapes a read is compiled for, as V8's
// polymorphic inline caches keep: one more leaves for Go.
const jitPropertyCases = 4

// jitPropOp is a named property's operation as what the JIT learns at its
// exits sees it, of either form's code: its key, its receiver, its site's
// cache (nil where it has none), and whether it is a write or a method's
// read (get_prop_this's, get_method's), or add_prop's read (update), whose
// site is its store's.
type jitPropOp struct {
	key                   Atom
	recv                  Value
	c                     *propCache
	write, method, update bool
	// operator marks the read of Symbol.hasInstance an instanceof makes
	// (jitRegInstanceOp), no value of the program's: that it is no number
	// says nothing of the operator's code.
	operator bool
	// define marks a write that defines a class's field, which asks no
	// prototype and calls no setter.
	define bool
	// caught marks an operation a handler of its frame is in force at,
	// which takes what it throws: of undefined or null too, Go's from
	// native code, whose throw native code goes on at the handler with
	// (jitRegCaughtValue).
	caught bool
}

// plain reports whether op is a plain read: get_prop's, not a method's.
func (op *jitPropOp) plain() bool { return !op.write && !op.method }

// jitPolySeenOp is what jitRegReadSeen and jitRegHostSeen learn in e: the
// read op at pc that native code left to Go.
func (r *Runtime) jitPolySeenOp(e *jitEntry, pc int, op jitPropOp) {
	recv := op.recv
	if recv.IsString() && op.method && !slices.Contains(e.strSites, uint32(pc)) {
		// A string's method: read off String.prototype by the code
		// compiled again, as for a shape the read had not met.
		e.strSites = append(e.strSites, uint32(pc))
		e.polyReopt = true
		return
	}
	if recv.IsBigInt() && op.method && !slices.Contains(e.bigSites, uint32(pc)) {
		// A BigInt's: off BigInt.prototype, as a string's.
		e.bigSites = append(e.bigSites, uint32(pc))
		e.polyReopt = true
		return
	}
	if r.jitPrimitiveSeen(e, pc, &op) {
		// A number's or a boolean's: off Number.prototype or
		// Boolean.prototype, as a string's.
		e.polyReopt = true
		return
	}
	if !recv.IsObject() {
		if (!recv.IsNullish() || op.caught) && (op.plain() || op.method) {
			// A string's, a number's, a boolean's: native code probes
			// abi.MegaCache by its prototype (falling back to Go on a miss)
			// once the code is compiled again (prim) -- an element type,
			// React's createElement's a.defaultProps of "div", or PdfJS's
			// charAt on strings -- where it had left native code at each.
			// Of undefined or null where a handler takes the TypeError it
			// throws, which native code then goes on at (catchStub).
			if p := jitPolySiteAt(e, pc); !p.prim {
				p.prim = true
				e.polyReopt = true
			}
			r.jitMegaFillPrim(recv, op.key)
		}
		return
	}
	if own, learned := r.jitOwnNameSeen(&op); own {
		if learned {
			e.polyReopt = true
		}
		return
	}
	// At a read that learned a primitive's method (jitFeedback's
	// StringProperty), or one the code may have taken for a string's.
	if took := jitPrimitiveLearned(e, pc) || r.proto.str != 0 && r.objFindOwn(r.proto.str, op.key) >= 0; op.method && op.c != nil && took {
		if c := op.c; (c.shape == nil || c.shape == noShape) && c.fills == 0 {
			// An object's method, at a read the code took for a
			// primitive's, its cache knowing nothing: a function run once
			// leaves no read in the interpreter's cache, nor does one of
			// primitives. The cache takes the receiver, as the
			// interpreter's read would have, and the code is compiled
			// again for its shape beside the primitives'; it had left
			// there at every entry, and was judged slow for it.
			r.fillPropCache(c, recv.Object(), op.key, false)
			if c.shape != nil && c.shape != noShape {
				e.polyReopt = true
				return
			}
		} else if c.shape != nil && c.shape != noShape && c.shape == r.objShape(recv.Object()) {
			// So too where the interpreter filled the cache between the
			// compile and this exit, with the receiver's shape: the code
			// still takes the read for a string's, and had left at every
			// read -- [i, 1].at(1), the interpreter running the rest of
			// each iteration -- the exit learning nothing.
			e.polyReopt = true
			return
		}
	}
	if p := jitPolyAt(e.poly, pc); (op.plain() || op.method) && (p == nil || !p.mega || r.objFlags(recv.Object())&objPolyProto == 0) {
		// A getter on the receiver or its prototypes, which the code calls
		// once compiled again for the receiver's shape too (jitFeedback's
		// Accessor). Not on those of a receiver that keeps its prototype in
		// its table at a megamorphic site, which takes no case
		// (jitAddAccessorCase): looking had given each such receiver a
		// layout of its own (jitChainLayout), a factory's objects each one.
		if a, ok := r.jitAccessorCaseOf(recv.Object(), r.objShape(recv.Object()), op.key, false); ok {
			if r.jitAddAccessorCase(jitPolySiteAt(e, pc), a) {
				e.polyReopt = true
			}
			return
		}
	}
	r.jit.megaFill(recv.Object(), op.key)
	absent := r.jitMegaFillProto(recv.Object(), op.key)
	c := r.scratchOf(propCache{})
	r.fillScratch(c, recv.Object(), op.key, false)
	if c.shape == nil {
		// One a cache cannot hold, found past its two prototypes.
		if r.jitAddDeepReadOf(jitPolySiteAt(e, pc), recv.Object(), op.key) {
			e.polyReopt = true
		} else if p := jitPolySiteAt(e, pc); absent && !p.mega {
			// None its cases could hold -- a property nothing has, a leaf's
			// child -- which the megamorphic cache now says: the code is
			// compiled again to look there (ssa.PropertySite's
			// Megamorphic), rather than leave at every such read.
			p.mega = true
			e.polyReopt = true
		}
		return
	}
	if c.shape == noShape || c.getter || c.idx < 0 {
		return
	}
	holder := recv.Object()
	if c.p2 != 0 {
		holder = c.p2
	} else if c.p1 != 0 {
		holder = c.p1
	}
	if c.idx < int32(r.objValn(holder)) && !r.objVals(holder)[c.idx].IsNumber() {
		jitNumberMissed(e, pc)
	}
	// A shape it was not compiled for: at a megamorphic site, the
	// megamorphic cache, filled above, has it natively from now on.
}

// jitOwnNameSeen reports whether op, a read native code left to Go, is of
// the name of a function that answers it itself, and whether the site had
// read none before: it is marked then (siteOwnNames), for the code compiled
// again to look in the function.
func (r *Runtime) jitOwnNameSeen(op *jitPropOp) (own, learned bool) {
	if op.write || op.c == nil || op.key != atomName || !op.recv.IsObject() {
		return false, false
	}
	if o := op.recv.Object(); r.objClass(o) != ClassFunction || !r.objSynthesizes(o, atomName) {
		return false, false
	}
	if op.c.instanceProto == siteOwnNames {
		return true, false
	}
	op.c.instanceProto = siteOwnNames
	r.jitCacheLearned()
	return true, true
}

// jitPrimitiveSeen notes in e the method read in at pc, of f's function,
// as one that met recv, a number or a boolean, and reports whether it did:
// one whose key the prototype the realm fixed for recv's kind,
// Number.prototype or Boolean.prototype, or a prototype of its, has as a
// plain data property (jitPrimitiveChain), which the code compiled again
// reads off that prototype, as a string's off String.prototype
// (jitFeedback's StringProperty), beside the other kinds and the objects
// the site has met; a method none of them has, Go reads (jitPolySeenOp).
func (r *Runtime) jitPrimitiveSeen(e *jitEntry, pc int, op *jitPropOp) bool {
	var sites *[]uint32
	var proto Object
	switch recv := op.recv; {
	case recv.IsNumber():
		sites, proto = &e.numSites, r.proto.number
	case recv.IsBool():
		sites, proto = &e.boolSites, r.proto.boolean
	default:
		return false
	}
	if !op.method || proto == 0 {
		return false
	}
	at := uint32(pc)
	if slices.Contains(*sites, at) {
		return false
	}
	if _, _, _, ok := r.jitPrimitiveChain(proto, op.key); !ok {
		return false
	}
	*sites = append(*sites, at)
	return true
}

// jitPrimitiveLearned reports whether e's method read at pc learned a
// primitive's receivers, read off its prototype (jitFeedback's
// StringProperty).
func jitPrimitiveLearned(e *jitEntry, pc int) bool {
	at := uint32(pc)
	return slices.Contains(e.strSites, at) || slices.Contains(e.bigSites, at) || slices.Contains(e.numSites, at) || slices.Contains(e.boolSites, at)
}

// jitDeoptSeenOp is what jitRegDeoptSeen learns in e: the operation op at
// pc, which deoptimized in the code of compile serial, before the
// interpreter makes it.
func (r *Runtime) jitDeoptSeenOp(e *jitEntry, pc int, op jitPropOp, serial uint32) {
	if e == nil {
		// Nothing to note in: the cache learns what it can.
		e = &jitEntry{jitLearned: &jitLearned{}}
	}
	key, write, recv := op.key, op.write, op.recv
	if recv.IsBigInt() && op.method && !slices.Contains(e.bigSites, uint32(pc)) {
		// A BigInt's method: read off BigInt.prototype by the code compiled
		// again, the site no polymorphic one (jitFeedback's StringProperty).
		e.bigSites = append(e.bigSites, uint32(pc))
		return
	}
	if r.jitPrimitiveSeen(e, pc, &op) {
		// A number's or a boolean's: off Number.prototype or
		// Boolean.prototype, so.
		return
	}
	if own, _ := r.jitOwnNameSeen(&op); own {
		return
	}
	p := jitPolySiteAt(e, pc)
	if recv.IsString() && op.method && !slices.Contains(e.strSites, uint32(pc)) {
		// A string's method: read off String.prototype by the code
		// compiled again.
		e.strSites = append(e.strSites, uint32(pc))
		return
	}
	if !recv.IsObject() || op.c == nil {
		p.mega = true
		if !recv.IsObject() && (!recv.IsNullish() || op.caught) && (op.plain() || op.method || write && !r.jitStress.primLeave) {
			// A primitive's read or write, handled natively through
			// abi.MegaCache (or Go on a miss) in the code compiled again
			// (jitPolySite's prim): one compile, not one to be megamorphic
			// and another for the primitive.
			p.prim = true
			if !write {
				r.jitMegaFillPrim(recv, key)
			}
		}
		return
	}
	o := recv.Object()
	osh := r.objShape(o)
	dataSeen := op.c != nil && op.c.shape != nil && op.c.shape != noShape && !op.c.getter && op.c.idx >= 0 ||
		len(p.cases) != 0 || len(p.reads) != 0 || len(p.adds) != 0
	if !dataSeen && !p.mega && !op.define && (op.plain() || op.method || write) {
		if a, ok := r.jitAccessorCaseOf(o, osh, key, write); ok {
			// A getter or setter on the receiver or its prototypes: learn it
			// (or mark mega if more than jitPropertyCases shapes appear). Handled before p.missed so an ExitHost from an
			// inlined callee whose caller could not inline the getter does not
			// poison p.mega for the callee itself.
			r.jitAddAccessorCase(p, a)
			return
		}
	}
	i := slices.IndexFunc(p.missed, func(m jitMissed) bool { return m.shape == osh })
	if osh == nil || i >= 0 && p.missed[i].serial < serial || i < 0 && len(p.missed) >= jitMissedShapes {
		// An object with no shape, which the VM gives one only once a
		// cache asks -- an empty one, made anew each time; one of a shape
		// the site deoptimized for before, in code compiled since: what
		// its cache holds of it, the code cannot use; or more shapes than
		// its cases hold.
		p.mega = true
		if !write {
			r.jit.megaFill(o, key)
			r.jitMegaFillProto(o, key)
		}
		return
	}
	if i >= 0 {
		// Again in code compiled no later than the deoptimization for it:
		// the cache has it, and the code compiled again will.
		return
	}
	// A loose layout of o's own, which nothing remembers, only says here that
	// the site met it.
	remember(r.objCacheShape(o))
	osh = r.objShape(o)
	p.missed = append(p.missed, jitMissed{osh, max(serial, r.jit.regSerial)})
	if op.define {
		// The site's cache learns the layout as the interpreter defines
		// the field (siteDefine).
		return
	}
	if a, ok := r.jitAccessorCaseOf(o, osh, key, write); ok {
		// A getter, or a setter, on its prototypes, which the code calls
		// once compiled again for the receiver's shape too (Accessor).
		r.jitAddAccessorCase(p, a)
		return
	}
	if i := r.objFindOwn(o, key); i >= 0 && osh != nil && int(i) < int(osh.n) && osh.keys[i].flags&propAccessor != 0 {
		// An accessor the receiver has itself -- an object literal's get
		// x() -- which no cache holds: read or written by Go from native
		// code once compiled again, its getter or setter called there on
		// the frame, the run going on natively after it, as V8's
		// megamorphic loads and stores call the runtime for an accessor
		// they meet. It had left native code at each.
		p.mega = true
		return
	}
	c := op.c
	if write || c.fills >= maxCacheFills {
		// A write's cache learns as the interpreter writes -- an own
		// property, an addition, or, for one it cannot hold, a fill all the
		// same, toward giving up (setPropCached); a cache that has given
		// up is megamorphic.
		return
	}
	// The site's cache learns the receiver's shape here, as a cached read
	// would teach it (ownScan, cachedGet): the interpreter,
	// which makes the read after, reads an object's small table without
	// it (plainOwn).
	if r.cacheHolder(c, o) == 0 && !op.update {
		r.fillPropCache(c, o, key, op.plain())
	} else if r.cacheHolder(c, o) == 0 {
		// add_prop's read, whose site is its store's: the store, at its
		// shape, writes the entry's index in o's own table
		// (storeCached), so the site takes only an entry that is the
		// store's too, of a plain writable property o has itself. A
		// prototype's, a getter's, or one of a key nothing has -- which
		// had written o.n++'s NaN over o's first property, Box2D's
		// broadphase's m_tree at its first proxy -- the store fills as
		// it adds the property. Nor one whose write Go is told of (written),
		// a protected method (shape's pristine) or a constant global
		// (globalCells): a store that found the entry would tell nothing.
		// It fills one itself once it has told.
		if s := r.objShape(o); s != nil && s.pristine || !r.globalVaries(o, key) {
			return
		}
		n := r.scratchOf(*c)
		n.poly = nil
		r.fillScratch(n, o, key, op.plain())
		if n.shape == r.objShape(o) && n.fills > c.fills && ownOf(n) == n.shape && n.idx < n.shape.n &&
			n.shape.keys[n.idx].flags&(propAccessor|propPrivate|propDeleted|propUninit|propWritable) == propWritable {
			r.fillCache(c, propCache{shape: n.shape, idx: n.idx, fills: n.fills}, jitBuilt && r.jitOn())
		}
	}
	if c.fills >= maxCacheFills {
		return
	}
	if r.cacheHolder(c, o) == 0 {
		// One a cache cannot hold: past its two prototypes, or none of
		// them has it, or not of a shape the cache may hold.
		if r.jitAddDeepReadOf(p, o, key) {
			return
		}
		r.jit.megaFill(o, key)
		r.jitMegaFillProto(o, key)
		p.mega = true
		return
	}
	if c.getter || c.idx < 0 {
		return
	}
	holder := o
	if c.p2 != 0 {
		holder = c.p2
	} else if c.p1 != 0 {
		holder = c.p1
	}
	if c.idx < int32(r.objValn(holder)) && !r.objVals(holder)[c.idx].IsNumber() && !op.operator &&
		!(op.update && r.objVals(holder)[c.idx].IsBigInt()) { // jitRegUpdateMet's
		jitNumberMissed(e, pc)
	}
}

// megaFill has the megamorphic cache (abi.MegaCache) name o's own data
// property key, if it has one, for objects of its shape: a property
// operation that met more shapes than it was compiled for, of an object
// too large to search, finds it there natively. AST nodes of a dozen
// fields and twenty kinds, Octane's Typescript's, had their every read
// and write at such sites left to Go.
func (s *jitState) megaFill(o Object, key Atom) {
	r := s.rt
	sh := r.objShape(o)
	cls := r.objClass(o)
	valn := r.objValn(o)
	if sh == nil || sh.loose || cls != ClassObject && cls != ClassFunction || int(valn) <= abi.MaxScan {
		return
	}
	i := r.objFindOwn(o, key)
	if i < 0 || int(i) >= len(sh.keys) || int(i) >= int(valn) {
		return
	}
	flags := sh.keys[i].flags
	if flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
		return
	}
	idx := uint32(i)
	if flags&propWritable != 0 && !sh.pristine && r.globalVaries(o, key) {
		// Not a pristine object's, whose writes are left to Go, which
		// tells it it is no longer (shape's pristine); nor of a constant
		// global, which Go ends (globalCells).
		idx |= abi.MegaWritable
	}
	// Remembered, so that it never changes, as any cache's shape.
	remember(sh)
	s.megaPut(sh, abi.MegaEntry{Key: uint32(key), Index: idx}, nil)
}

// megaPut puts n, an entry of the shape sh, into its set of the megamorphic
// cache, first, the others moved down: an entry of its shape and key replaced,
// or, with none, the
// set's last let go. chain, if not nil, is n's chain, copied into a chain
// of the set's own (megaTables) that no entry left in it points to, which
// n then points to; the others' chains stay where they are. A fill so
// allocates nothing but the chains' table, once: a megamorphic site that
// meets a new prototype at each turn fills an entry at each, which had
// allocated a chain at each, and the collector marked them.
func (s *jitState) megaPut(sh *shape, n abi.MegaEntry, chain *abi.MegaChain) {
	if n.Shape = s.rt.ensureShapeRecord(sh); n.Shape == 0 {
		return
	}
	s.megaBack()
	base := abi.MegaSet(n.Shape, n.Key)
	set := s.mega[base:][:abi.MegaWays]
	at := len(set) - 1
	for w := range set {
		if set[w].Shape == n.Shape && set[w].Key == n.Key {
			at = w
			break
		}
	}
	var gone *abi.MegaChain
	if set[at].Index&abi.MegaCell == 0 {
		gone = (*abi.MegaChain)(set[at].Chain)
	}
	copy(set[1:at+1], set[:at])
	if chain != nil && gone != nil {
		// The entry being replaced owns its chain. None of the entries
		// moved down can point to it, so reuse it without searching.
		*gone, n.Chain = *chain, unsafe.Pointer(gone)
	} else if chain != nil {
		if s.megaHeld.chains == nil {
			s.megaHeld.chains = new([abi.MegaEntries]abi.MegaChain)
		}
		chains := s.megaHeld.chains[base:][:abi.MegaWays]
	slots:
		for w := range chains {
			c := &chains[w]
			for _, e := range set[1:] {
				if e.Index&abi.MegaCell == 0 && e.Chain == unsafe.Pointer(c) {
					continue slots
				}
			}
			*c, n.Chain = *chain, unsafe.Pointer(c)
			break
		}
	}
	if gone != nil && unsafe.Pointer(gone) != n.Chain {
		// The chain of the entry let go keeps nothing alive.
		*gone = abi.MegaChain{}
	}
	set[0] = n
}

// megaNone is the megamorphic cache of contexts whose runtime holds none:
// native code finds nothing in it. Nothing is ever written to it.
var megaNone abi.MegaCache

// megaTables are the megamorphic cache and its chains, which the JIT holds
// only while turns run (realm_caches.go).
type megaTables struct {
	// Compared by nothing: no equality function is made for it.
	_     [0]func()
	cache abi.MegaCache
	// chains are the cache's chains (abi.MegaChain), as many to a set as it
	// has entries, beside them: an entry along a chain points to one of its
	// set's, which megaPut writes in place, so that a fill allocates
	// nothing, as V8's stub cache's entries are written in place. Made at
	// the first entry with a chain.
	chains *[abi.MegaEntries]abi.MegaChain
}

// jitMegaHold has the JIT hold t, the megamorphic cache a turn's end let go
// of.
func (r *Runtime) jitMegaHold(t *megaTables) { r.jit.megaHold(t) }

// jitMegaClear is megaClear.
func (r *Runtime) jitMegaClear() { r.jit.megaClear() }

// jitMegaAway lets go of the megamorphic cache as a turn ends with no frame
// running: an idle runtime, whose cache no flush empties again, had kept
// what its entries hold -- a prototype of each, with its methods and all
// they captured -- for as long as it stayed idle.
func (r *Runtime) jitMegaAway() {
	s := r.jit
	s.megaHeld, s.mega = nil, nil
	s.megaShare(&megaNone)
}

// megaBack has the JIT hold a megamorphic cache, for a fill.
func (s *jitState) megaBack() {
	if s.mega == nil {
		if t := s.rt.turnTables(); s.mega == nil {
			t.mega = new(megaTables)
			s.megaHold(t.mega)
		}
	}
}

func (s *jitState) megaHold(t *megaTables) {
	s.megaHeld, s.mega = t, &t.cache
	s.megaShare(s.mega)
}

// megaShare has every context's code look in m: those past the running
// ones too, one of which may be a copy of a run's, Go's view of its top
// level (jitContextCopy).
func (s *jitState) megaShare(m *abi.MegaCache) {
	for _, c := range s.ssaCtxs {
		c.Mega = m
	}
	if s.rtCtx != nil {
		s.rtCtx.Mega = m
	}
}

// megaClear empties the megamorphic cache and its chains.
func (s *jitState) megaClear() {
	if t := s.megaHeld; t != nil {
		clear(t.cache[:])
		if t.chains != nil {
			clear(t.chains[:])
		}
	}
}

// megaAwayClear empties the megamorphic cache that a turn's end let go of, if
// it is still there, as shapes die: its entries name them by numbers that
// others are given (sweepJITWeak).
func (s *jitState) megaAwayClear() {
	if m := s.rt.weakMaps; m != nil {
		if t := m.turn.away.Value(); t != nil && t.mega != nil {
			clear(t.mega.cache[:])
		}
	}
}

// megaAnswers reports whether the megamorphic cache answers a read of key
// from o as native code reads it (mir's mega): an entry of o's shape and
// key, o's own property, or along a chain whose prototypes still
// have the shapes it names -- the last's prototype none, for a
// property none of them has.
func (s *jitState) megaAnswers(o Object, key Atom) bool {
	r := s.rt
	sh := r.objShape(o)
	if s.mega == nil || sh == nil || sh.recordID == 0 {
		return false
	}
	for _, e := range s.mega[abi.MegaSet(sh.recordID, uint32(key)):][:abi.MegaWays] {
		if e.Shape != sh.recordID || e.Key != uint32(key) {
			continue
		}
		if e.Index&(abi.MegaFar|abi.MegaAbsent) == 0 {
			return true
		}
		if e.Index&abi.MegaNear != 0 {
			proto := r.objProto(o)
			return proto != 0 && uint32(proto) == uint32(e.Next) && r.head(proto).Aux32 == uint32(e.Next>>32)
		}
		if e.Index&abi.MegaCell != 0 {
			return (*protoCell)(e.Chain).valid
		}
		p := o
		for _, l := range (*abi.MegaChain)(e.Chain) {
			if l == 0 {
				break
			}
			next := r.objProto(p)
			if next == 0 || r.head(next).Aux32 != l {
				return false
			}
			p = next
		}
		return e.Index&abi.MegaAbsent == 0 || r.objProto(p) == 0
	}
	return false
}

// jitNoteChainRead has the megamorphic cache name what a read of key from o
// found up its chain, or that nothing on it has the key, as an interpreter
// cache remembers the read by the chain's cell (fillChainCache): native
// code reads such a site megamorphically (jitFeedback.megamorphic), and
// finds it there from its first run, rather than after its first exit.
func (r *Runtime) jitNoteChainRead(o Object, key Atom) {
	if r.jit == nil {
		return
	}
	r.jitMegaFillProto(o, key)
}

// jitMegaFillProto has the megamorphic cache name the data property key a
// prototype of o has, or that none has, o having none of its own, for
// objects of o's shape:
// found along the chain from o's prototype on, up to abi.MegaDepth of
// them, each of a class with shapes that does not answer the key before
// it, as a cache's walk (fillPropCache, jitDeepReadOf) requires; each with
// its shape, remembered, which native code compares (mir's mega). A read
// whose site met more shapes than it was compiled for -- a method of a
// base class, read of objects of many subclasses -- then finds it
// natively, as V8's megamorphic loads do, where it had left native code.
func (r *Runtime) jitMegaFillProto(o Object, key Atom) (absent bool) {
	_, absent = r.jitMegaProtoSlot(o, key)
	return absent
}

// jitMegaProtoSlot returns the data slot the fill found, or reports that
// nothing on the chain has key. Neither on a chain it cannot cache.
func (r *Runtime) jitMegaProtoSlot(o Object, key Atom) (slot *Value, absent bool) {
	s := r.jit
	h := r.head(o)
	sh := r.headShape(h)
	cls := headClass(h)
	if sh == nil || sh == noShape || sh.loose || cls != ClassObject && (cls != ClassFunction || r.objSynthesizes(o, key)) ||
		key.IsIndex() || sh.find(int(r.refs.PropsLen(h)), key) >= 0 {
		return nil, false
	}
	var chain [abi.MegaDepth]*shape
	n := 0
	var holder Object
	foundIdx := int32(-1)
	for p := r.headProto(h, sh); p != 0; {
		r.settleOwnNames(p, key)
		// A MegaChain checks each link's shape and loads
		// its prototype from the object. Keep a prototype in its slot
		// until a longer chain needs a cell (chainCell).
		ph := r.head(p)
		psh := r.headShape(ph)
		if headFlags(ph)&objPolyProto == 0 {
			psh = r.ensureProtoShape(p)
		}
		if pcls := headClass(ph); psh == nil || psh.loose || !shapeClass(pcls) || pcls != ClassObject && r.objSynthesizes(p, key) {
			return nil, false
		}
		if n < abi.MegaDepth {
			chain[n] = psh
		}
		n++
		i := psh.find(int(r.refs.PropsLen(ph)), key)
		if i < 0 {
			p = r.headProto(ph, psh)
			continue
		}
		if psh.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
			return nil, false
		}
		holder, foundIdx = p, i
		slot = r.headSlot(ph, i)
		break
	}
	if n > abi.MegaDepth {
		// Past abi.MegaDepth: serve by the holder and the chain's validity cell
		// (abi.MegaCell). Only sound when o is not objPolyProto (so o.shape
		// fixes o.proto()); depoly o once if it still holds its prototype in
		// its table.
		if headFlags(h)&objPolyProto != 0 {
			r.depoly(o)
			sh = r.headShape(h)
			if sh == nil || sh.loose || headFlags(h)&objPolyProto != 0 {
				return nil, false
			}
		}
		cell := r.chainCell(r.headProto(h, sh))
		if cell == nil {
			return nil, false
		}
		remember(sh)
		if holder != 0 {
			s.megaPut(sh, megaCellEntry(key, cell, holder, foundIdx), nil)
			return slot, false
		}
		s.megaPut(sh, megaCellEntry(key, cell, 0, 0), nil)
		return nil, true
	}
	remember(sh)
	for _, l := range chain[:n] {
		remember(l)
	}
	if n == 1 && holder != 0 && headFlags(h)&objPolyProto == 0 {
		// The receiver's shape settles its prototype, which the entry names
		// with its shape: a method of a class, mostly.
		if id := r.ensureShapeRecord(chain[0]); id != 0 {
			s.megaPut(sh, abi.MegaEntry{Key: uint32(key), Index: uint32(foundIdx) | abi.MegaFar | abi.MegaNear,
				Next: abi.MegaNearNext(uint32(holder), id)}, nil)
		}
		return slot, false
	}
	links, ok := r.megaLinks(chain[:n])
	if !ok {
		return slot, holder == 0
	}
	if holder != 0 {
		s.megaPut(sh, abi.MegaEntry{Key: uint32(key), Index: uint32(foundIdx) | abi.MegaFar}, &links)
		return slot, false
	}
	// On none of them: the read's value is undefined, the chain all of
	// them (abi.MegaAbsent), as V8's loads of a nonexistent property find
	// it. Box2D's tree nodes, given a child only once they have one, read
	// a leaf's child1 so at every IsLeaf, which had left native code.
	s.megaPut(sh, abi.MegaEntry{Key: uint32(key), Index: abi.MegaAbsent | abi.MegaFar}, &links)
	return nil, true
}

// megaLinks is the chain of prototypes of the shapes in chain as an entry of
// the megamorphic cache names them, or not ok where one has no number.
func (r *Runtime) megaLinks(chain []*shape) (links abi.MegaChain, ok bool) {
	for i, sh := range chain {
		if links[i] = r.ensureShapeRecord(sh); links[i] == 0 {
			return links, false
		}
	}
	return links, true
}

// megaCellEntry is the megamorphic cache's entry of key by the validity cell
// of the receiver's prototype chain: holder's property at i, or, holder being
// none, absent.
func megaCellEntry(key Atom, cell *protoCell, holder Object, i int32) abi.MegaEntry {
	e := abi.MegaEntry{Key: uint32(key), Chain: unsafe.Pointer(cell), Index: abi.MegaFar | abi.MegaCell | abi.MegaAbsent}
	if holder != 0 {
		e.Index, e.Next = abi.MegaFar|abi.MegaCell|uint32(i), uint64(holder)
	}
	return e
}

// jitPrimProto is the realm's prototype a read of key on recv, a string, a
// number or a boolean, finds key on or past, which the megamorphic cache is
// probed by in its place; nil where the primitive answers itself (a
// string's length, an index) or is of another type (null, undefined, a
// symbol, a BigInt).
func (r *Runtime) jitPrimProto(recv Value, key Atom) Object {
	if key.IsIndex() {
		return 0
	}
	switch {
	case recv.IsString():
		if key == atomLength {
			return 0
		}
		return r.proto.str
	case recv.IsNumber():
		return r.proto.number
	case recv.IsBool():
		return r.proto.boolean
	}
	return 0
}

// jitMegaFillPrim fills abi.MegaCache for a read of key on a string, a
// number or a boolean, by its realm's prototype for it, which native code
// probes the cache with in the primitive's place (mir's PropPrim cold
// path): an entry of the prototype's own data property by its shape, read
// from the prototype; or, past it, one by the validity cell of the
// prototype's chain (abi.MegaCell), its holder's or absent. It reports
// whether it filled one.
func (r *Runtime) jitMegaFillPrim(recv Value, key Atom) bool {
	const plain = propAccessor | propPrivate | propDeleted | propUninit
	s := r.jit
	if s == nil {
		return false
	}
	proto := r.jitPrimProto(recv, key)
	if proto == 0 {
		return false
	}
	h := r.head(proto)
	sh := r.ensureProtoShape(proto)
	if sh == nil || sh.loose || headFlags(h)&objPolyProto != 0 || r.objSynthesizes(proto, key) {
		return false
	}
	if i := sh.find(int(r.refs.PropsLen(h)), key); i >= 0 {
		if sh.keys[i].flags&plain != 0 {
			return false
		}
		remember(sh)
		s.megaPut(sh, abi.MegaEntry{Key: uint32(key), Index: uint32(i)}, nil)
		return true
	}
	var holder Object
	foundIdx := int32(-1)
	for p := r.headProto(h, sh); p != 0; {
		ph := r.head(p)
		psh := r.ensureProtoShape(p)
		if psh == nil || psh.loose || !shapeClass(headClass(ph)) || r.objSynthesizes(p, key) {
			return false
		}
		i := psh.find(int(r.refs.PropsLen(ph)), key)
		if i < 0 {
			p = r.headProto(ph, psh)
			continue
		}
		if psh.keys[i].flags&plain != 0 {
			return false
		}
		holder, foundIdx = p, i
		break
	}
	cell := r.chainCell(r.headProto(h, sh))
	if cell == nil {
		return false
	}
	remember(sh)
	s.megaPut(sh, megaCellEntry(key, cell, holder, foundIdx), nil)
	return true
}

// jitMegaFillAdd has the megamorphic cache name the addition of key, a
// plain data property, that a store has just made to o, of shape from
// before it, along from's shared transition (abi.MegaEntry's Next): where
// none of o's prototypes has the key -- the chain all of them, up to
// abi.MegaDepth, each of a class with shapes that does not answer the key,
// as an absent read's entry has them (jitMegaFillProto) -- so that native
// code adds it to the next object of that shape, extensible and with room,
// as V8's megamorphic stores take a transition the stub cache holds. A
// write whose site met more shapes than it was compiled for -- o.y = j on
// objects Object.create made of a prototype each call of a function makes
// anew -- had had each addition made by Go.
func (r *Runtime) jitMegaFillAdd(o Object, from *shape, key Atom) {
	s := r.jit
	next := r.objShape(o)
	if s == nil || from == nil || from.loose || from.unique || from.tree == nil || next == nil || next.loose || next.unique ||
		next.parent != from || next.n != from.n+1 || int(r.objValn(o)) != int(next.n) || r.objClass(o) != ClassObject || o == r.global ||
		key.IsIndex() || next.keys[from.n] != (propKey{key: key, flags: propDefault}) {
		return
	}
	var chain [abi.MegaDepth]*shape
	n := 0
	for p := r.objProto(o); p != 0; p = r.objProto(p) {
		if n == abi.MegaDepth {
			return
		}
		// As in jitMegaFillProto, a slot needs no layout of its own.
		if r.objFlags(p)&objPolyProto == 0 && r.ensureProtoShape(p) == nil ||
			r.cacheShape(p) == nil || !shapeClass(r.objClass(p)) || r.objSynthesizes(p, key) ||
			r.objFindOwn(p, key) >= 0 {
			return
		}
		chain[n] = r.objShape(p)
		n++
	}
	remember(from)
	remember(next)
	for _, l := range chain[:n] {
		remember(l)
	}
	links, ok := r.megaLinks(chain[:n])
	if !ok {
		return
	}
	s.megaPut(from, abi.MegaEntry{Key: uint32(key), Index: abi.MegaWritable | abi.MegaAbsent | abi.MegaFar, Next: uint64(uintptr(unsafe.Pointer(next)))}, &links)
}

// jitNumberMissed notes that the read at pc met a value that is not a
// number. Lowering makes a read a number's where any use of its value
// wants one (ir.PropertyRead) -- a use on a branch never taken, too:
// RayTrace's setPixel multiplies options.pixelWidth, the string "5", only
// when it draws to a canvas -- and its code leaves for Go wherever the
// value is not, which no cache's shape changes. So the read is generic
// once it has (jitEntry.failed), as a failed guard's site is, and the code
// compiled again reads it as a value, as V8's code deoptimized for a
// value not a number reads it tagged once optimized again; its uses that
// want a number unbox it, each with its own guard.
func jitNumberMissed(e *jitEntry, pc int) {
	if e.reg {
		// A register instruction's: its every instruction built generic.
		jitHintInsert(&e.failed, int32(pc), &e.hintSteps)
	}
}

// jitPolySiteAt is e's site at pc (jitEntry.poly), made if it has none,
// for its writer: every write of a site gets it here. Where a snapshot
// holds the list (polyTaken), the list is made anew first, its sites
// copied, so that what the snapshot holds never changes under it: a
// write then changes the new list's site, and an append to a site's
// lists goes past the lengths the snapshot holds, which it never reads.
// What would change an element of a site's list in place makes the list
// anew itself (jitAddReadCase). The list is sorted by pc, one site at a
// pc, which jitPolyAt searches: a new site is inserted at its place,
// shifting those after it, so that a pointer returned before may then
// point at another pc's site; no caller holds one across another call.
func jitPolySiteAt(e *jitEntry, pc int) *jitPolySite {
	e.took()
	if e.polyTaken {
		e.poly, e.polyTaken = slices.Clone(e.poly), false
	}
	target := uint32(pc)
	lo, hi := 0, len(e.poly)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if e.poly[mid].pc < target {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(e.poly) && e.poly[lo].pc == target {
		return &e.poly[lo]
	}
	e.poly = slices.Insert(e.poly, lo, jitPolySite{pc: target})
	return &e.poly[lo]
}

// jitAddReadCase adds c to a read's cases (jitPolySite), up to
// jitPropertyCases, and reports whether it did. A shape another came from
// by adding properties -- an object's whose methods give it fields after
// its construction, as it moves on from its constructor's shape -- may be
// stale, no object of it left, or live, objects of it never given those
// properties; V8's inline caches keep both maps, deprecating only one whose
// field generalized. So it keeps its case while there is room, as a case
// costs only its check; where they are full, a case superseded -- by c, by
// now, the shape the site's cache holds, or by another case -- gives c its
// place, and c, superseded itself, takes none: the stale shapes had taken
// the cases, and the code left native code at every read of the live ones,
// compiled again and again for the same stale ones until its compiles ran
// out. Dropped where there was room, a shape that lived on deoptimized
// each of a function's reads of its objects in turn, one compile each --
// Typescript's Binder.bindSymbol, of symbols some of which are never given
// a type, nine times.
func jitAddReadCase(p *jitPolySite, c propCache, now *shape) bool {
	// Not its earlier entries, as jitPolyWriteSeenOp keeps a case.
	c.poly = nil
	if slices.ContainsFunc(p.cases, func(k propCache) bool { return k.shape == c.shape }) {
		return false
	}
	if len(p.cases) < jitPropertyCases {
		p.cases = append(p.cases, c)
		return true
	}
	stale := func(s *shape) bool {
		return jitSuperseded(s, now) || slices.ContainsFunc(p.cases, func(k propCache) bool { return jitSuperseded(s, k.shape) })
	}
	if stale(c.shape) {
		return false
	}
	i := slices.IndexFunc(p.cases, func(k propCache) bool { return jitSuperseded(k.shape, c.shape) || stale(k.shape) })
	if i < 0 {
		return false
	}
	// A list of its own, which a snapshot's list's site does not share.
	p.cases = append(slices.Delete(slices.Clone(p.cases), i, i+1), c)
	return true
}

// jitPolyTake is e's property sites for a snapshot to read as they are
// now, on the worker: the list cut to its length and marked taken, so that
// the next write of a site makes the list anew (jitPolySiteAt) rather than
// changing it under the snapshot.
func jitPolyTake(e *jitEntry) []jitPolySite {
	if e == nil || e.jitLearned == nil || len(e.poly) == 0 {
		return nil
	}
	e.polyTaken = true
	return slices.Clip(e.poly)
}

// jitSuperseded reports whether t came from s by adding properties: s is
// one of t's ancestors along the shapes' transitions. A nil t has none, and
// neither has a unique one, whose parent field is a prototype's root
// (protoRoot).
func jitSuperseded(s, t *shape) bool {
	for a := t; a != nil && !a.unique; {
		if a = a.parent; a == s {
			return a != nil
		}
	}
	return false
}

// jitCacheSeen is a cache's earlier entries (propPoly.seen), nil until
// the site has met objects of a second shape.
type jitCacheSeen = *propSeen

// hasSeen reports whether p carries any jitCacheSeen entries (so GC sweeping
// all poly entries must not discard p while p.seen is still present).
func (p *propPoly) hasSeen() bool { return p.seen != nil }

// seenOf is c's earlier entries (propPoly.seen), or nil.
func (c *propCache) seenOf() *propSeen {
	if c.poly == nil {
		return nil
	}
	return c.poly.seen
}

// setSeen makes s c's earlier entries, its poly made for them if it has
// none.
func (c *propCache) setSeen(s *propSeen) {
	if c.poly == nil {
		c.poly = &propPoly{}
	}
	c.poly.seen = s
}

// propSeen is a site's earlier cache entries, each of its own shape, the
// latest last.
type propSeen struct {
	n uint8
	// prim marks a write's site the interpreter has seen write a
	// primitive's property -- a number's, a string's, a boolean's
	// (jitNotePrimWrite) -- which code compiled for it makes Go's from
	// native code (ssa.PropertySite's Primitives) rather than deoptimize
	// at, as V8's store feedback holds a Smi receiver beside its maps.
	prim    bool
	entries [3]propCache
	// deep are the additions the write made along prototype chains deeper
	// than a cache holds (jitNoteDeepAdd), up to jitPropertyCases; reads,
	// the properties a read found so (jitNoteDeepRead).
	deep  []jitDeepSeen
	reads []jitDeepRead
	// accessors are the getters a read's receivers had themselves, by
	// their shapes, as the cache remembered them (jitNoteOwnAccessor),
	// or, at a private member's write, the setters.
	accessors []jitAccessorCase
}

// jitNotePrimWrite marks c, a write's site, as one the interpreter has
// seen write a primitive's property (propSeen's prim). Out of line, so that
// regSetProp, which calls it where the JIT runs, is as long as it is in a
// build without the JIT but for its test and this call.
//
//go:noinline
func (c *propCache) jitNotePrimWrite() {
	s := c.seenOf()
	if s == nil {
		s = &propSeen{}
		c.setSeen(s)
	}
	s.prim = true
}

// jitPrimWriteSeen reports whether c, a write's site, has seen a
// primitive's property written (jitNotePrimWrite).
func (c *propCache) jitPrimWriteSeen() bool {
	s := c.seenOf()
	return s != nil && s.prim
}

// jitDeepRead is a read of a plain data property an object of shape found
// on a prototype further up than a cache holds (jitDeepReadOf): at idx in
// the table of the last of up[:n], the prototypes from the object's on,
// each of the shape at its index in shapes when it was found, which the
// code checks. Arrays, as jitDeepAdd's are, so that a copy of a read is
// all its own: a function's learned state takes what its sites' caches
// hold, and a parking clears what the state holds (jitParked), which the
// caches go on being read for.
type jitDeepRead struct {
	_      [0]func()
	shape  *shape
	up     [jitAddDepth]Object
	shapes [jitAddDepth]*shape
	idx    int32
	n      uint8
}

// whole reports whether d names all it was found by: its object's shape,
// each prototype and each prototype's shape.
func (d *jitDeepRead) whole() bool {
	if d.shape == nil || d.n == 0 {
		return false
	}
	for i := range d.up[:d.n] {
		if d.up[i] == 0 || d.shapes[i] == nil {
			return false
		}
	}
	return true
}

// jitDeepReadOf is the read of key from o, if o's prototype chain answers
// it past the two prototypes a cache holds, up to jitAddDepth, with a
// plain data property, each object on the way of a class with shapes that
// does not answer the key itself, as fillPropCache requires of a cache's
// -- or false. A typed array, whose reads no cache holds, its key no
// numeric one, which names its elements, is read so at any depth: its
// methods, on its type's prototype and %TypedArray%.prototype. It is
// noted for the layout jitChainLayout gives o.
func (r *Runtime) jitDeepReadOf(o Object, key Atom) (jitDeepRead, bool) {
	cls := r.objClass(o)
	osh := r.objShape(o)
	typed := cls == ClassTypedArray && r.jitTypedNamed(o, key)
	if key.IsIndex() || osh == nil || osh == noShape || !shapeClass(cls) && !typed || r.objSynthesizes(o, key) || r.objFindOwn(o, key) >= 0 {
		return jitDeepRead{}, false
	}
	var up [jitAddDepth]Object
	var shapes [jitAddDepth]*shape
	n := 0
	for p := r.objProto(o); p != 0; p = r.objProto(p) {
		if n == jitAddDepth || r.ensureProtoShape(p) == nil || !shapeClass(r.objClass(p)) || r.objSynthesizes(p, key) {
			return jitDeepRead{}, false
		}
		psh := r.objShape(p)
		up[n], shapes[n] = p, psh
		n++
		if i := r.objFindOwn(p, key); i >= 0 {
			if psh.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 || n <= 2 && !typed {
				return jitDeepRead{}, false
			}
			if _, ok := r.jitChainLayout(o, osh); !ok {
				return jitDeepRead{}, false
			}
			d := jitDeepRead{shape: r.rememberObj(o), up: up, shapes: shapes, idx: int32(i), n: uint8(n)}
			for _, s := range shapes[:n] {
				remember(s)
			}
			return d, true
		}
	}
	return jitDeepRead{}, false
}

// jitTypedNamed reports whether key names, on o, a typed array, a
// property its prototypes answer: no canonical numeric string, which
// names an element or nothing (typedArrayIndex), nor a symbol of its own.
func (r *Runtime) jitTypedNamed(o Object, key Atom) bool {
	if key.IsIndex() || r.typedArrayIndex(o, key).numeric {
		return false
	}
	_, ok := r.objData(o).(*typedArrayData)
	return ok
}

// jitNoteDeepRead notes, in c's entries seen, the read of key from o a
// cache could not remember, its prototype chain deeper than one holds, if
// a prototype answers it (jitDeepReadOf): a method a class two levels
// below the one that has it inherits, as DeltaBlue's StayConstraint does
// isInput and addConstraint. Code compiled for the site reads it natively
// from the first (jitFeedback.Property); before, it left native code at
// every such read, learning nothing, until its callers stopped calling it
// natively.
func (r *Runtime) jitNoteDeepRead(c *propCache, o Object, key Atom) {
	s := c.seenOf()
	osh := r.objShape(o)
	if s != nil {
		for i := range s.reads {
			if s.reads[i].shape == osh {
				return
			}
		}
		if len(s.reads) >= jitPropertyCases {
			return
		}
	}
	d, ok := r.jitDeepReadOf(o, key)
	if !ok {
		return
	}
	if s == nil {
		s = &propSeen{}
		c.setSeen(s)
	}
	s.reads = append(s.reads, d)
	r.cacheListed(c)
	r.jitCacheLearned()
}

// jitAddDeepReadOf adds to p, a read's site, the read of key from o past
// the prototypes a cache holds (jitDeepReadOf), where p has room for it,
// and reports whether it did: one p cannot take is not looked for, which
// would give o a layout of its own for nothing (jitChainLayout).
func (r *Runtime) jitAddDeepReadOf(p *jitPolySite, o Object, key Atom) bool {
	if len(p.cases)+len(p.reads) >= jitPropertyCases {
		return false
	}
	d, ok := r.jitDeepReadOf(o, key)
	return ok && jitAddDeepRead(p, d)
}

// jitAddDeepRead adds d to a read's deep cases (jitPolySite.reads), up to
// jitPropertyCases with its others, and reports whether it did.
func jitAddDeepRead(p *jitPolySite, d jitDeepRead) bool {
	if len(p.cases)+len(p.reads) >= jitPropertyCases || slices.ContainsFunc(p.reads, func(k jitDeepRead) bool { return k.shape == d.shape }) ||
		slices.ContainsFunc(p.cases, func(k propCache) bool { return k.shape == d.shape }) {
		return false
	}
	p.reads = append(p.reads, d)
	return true
}

// jitDeepSeen is an addition a write made, from shape from to next, to an
// object whose prototype was proto: what jitDeepAddOf finds of it, the
// chain as it is when the code is compiled (jitDeepAddFrom).
type jitDeepSeen struct {
	from, next *shape
	proto      Object
}

// jitNoteDeepAdd notes, in c's entries seen, an addition a write made to an
// object whose prototype chain is deeper than a cache holds, which the
// cache cannot remember -- a constructor's this.x = v in a class two levels
// below another, as DeltaBlue's constraints' are -- for code compiled for
// the site to make it natively from the first (jitRegSeenFeedback). Before,
// native code learned such additions one exit and one compile at a time:
// a constructor's at each of its sites in turn, for each of its receivers'
// shapes.
func (r *Runtime) jitNoteDeepAdd(c *propCache, from, next *shape, proto Object) {
	s := c.seenOf()
	if s != nil {
		for _, d := range s.deep {
			if d.from == from {
				return
			}
		}
		if len(s.deep) >= jitPropertyCases {
			return
		}
	} else {
		s = &propSeen{}
		c.setSeen(s)
	}
	s.deep = append(s.deep, jitDeepSeen{from: remember(from), next: remember(next), proto: proto})
	r.cacheListed(c)
	r.jitCacheLearned()
}

// jitNoteSeen keeps old, what a cache remembered before it remembers n,
// among the entries it has seen, if it was of another shape: replacing
// the one of its shape, or the oldest when they are full.
func jitNoteSeen(p *propPoly, old, n propCache) *propPoly {
	if old.shape == nil || old.shape == noShape || old.shape == n.shape {
		return p
	}
	old.poly = nil
	if p == nil {
		p = &propPoly{}
	}
	s := p.seen
	if s == nil {
		s = &propSeen{}
		p.seen = s
	}
	for i := range s.n {
		if s.entries[i].shape == old.shape {
			s.entries[i] = old
			return p
		}
	}
	if int(s.n) < len(s.entries) {
		s.entries[s.n] = old
		s.n++
		return p
	}
	copy(s.entries[:], s.entries[1:])
	s.entries[len(s.entries)-1] = old
	return p
}

// jitSeenSite is what jitRegSeenFeedback learns in e: the site at pc, its
// cache, a write's or a read's, of key where named, the additions along
// chains deeper than a cache holds made by deep (jitDeepAddFrom's).
func jitSeenSite(e *jitEntry, pc int, cache *propCache, write bool, key Atom, named bool, deep func(from, next *shape, proto Object, key Atom) (jitDeepAdd, bool)) {
	if cache.poly == nil {
		return
	}
	seen, now := cache.seenOf(), cache.shape
	// What the site remembers besides its entry (poly), which the
	// interpreter's reads and writes fill, and what it met before that
	// (seen), in that order. A chain's cell is no entry the
	// code is compiled for (megamorphic). Taken where they are: copied
	// into a list of their own, they had been most of what a register
	// compile's asks of its inlined callees allocated.
	if seen != nil {
		for _, c := range seen.entries[:seen.n] {
			jitSeenCase(e, pc, c, write, now)
		}
	}
	if p := cache.poly; p != nil {
		for _, c := range p.entries[:p.n] {
			if c.cell == nil {
				jitSeenCase(e, pc, c, write, now)
			}
		}
	}
	if seen == nil {
		return
	}
	if !write {
		// The reads a cache could not hold, past its two prototypes.
		for _, d := range seen.reads {
			jitAddDeepRead(jitPolySiteAt(e, pc), d)
		}
		return
	}
	if len(seen.deep) == 0 || !named {
		return
	}
	// The additions along chains deeper than a cache holds, as the chain
	// is now; one that changed since is left to Go.
	p := jitPolySiteAt(e, pc)
	for _, d := range seen.deep {
		if len(p.cases)+len(p.adds) >= jitPropertyCases || slices.ContainsFunc(p.adds, func(k jitDeepAdd) bool { return k.from == d.from }) {
			continue
		}
		if a, ok := deep(d.from, d.next, d.proto, key); ok {
			p.adds = append(p.adds, a)
		}
	}
}

// jitSeenCase is jitSeenSite's of c, a case the site at pc met, a write's
// or a read's, whose cache holds now.
func jitSeenCase(e *jitEntry, pc int, c propCache, write bool, now *shape) {
	if c.shape == nil || c.shape == noShape || c.getter || c.idx < 0 || write && (c.next == setterNext || c.next == nil && c.p1 != 0) {
		return
	}
	p := jitPolySiteAt(e, pc)
	if !write {
		// What the site's objects were before they took the shape its
		// cache remembers now (now) is a case while there is room.
		jitAddReadCase(p, c, now)
		return
	}
	if len(p.cases)+len(p.adds) >= jitPropertyCases || slices.ContainsFunc(p.cases, func(k propCache) bool { return k.shape == c.shape }) {
		return
	}
	// Not its earlier entries, as jitPolyWriteSeenOp keeps a case.
	c.poly = nil
	p.cases = append(p.cases, c)
}

// jitLiteral is an object literal's site, at pc, that native code makes
// the objects of from pool, each of shape root, the literal's as the
// closure compiled for had it (shapeTree.siteRoot): its fields are
// compiled for the transitions out of it.
type jitLiteral struct {
	_    [0]func() // nothing compares two
	pc   int32
	root *shape
	pool *abi.ObjectPool
	// array marks an array literal's (new_array), whose arrays have room
	// for n elements and none yet -- but for shared's, a literal of
	// constants whose arrays are made whole, sharing them
	// (sharedLiteralArray).
	array  bool
	shared bool
	n      int
	// lit is a regular expression literal's pattern (new_regexp), whose
	// objects are its RegExps.
	lit *bytecode.Constant
	// tmpl is a closure's function template (closure), whose objects are
	// its functions, made as the VM makes them in the frames of the
	// function the literal is of, their captured bindings' cells unwritten
	// (jitFillClosures).
	tmpl Value
}

// jitLiteralRoom bounds the room learned from one array result. Larger
// buffers take two results that agree, or the interpreter's confirmed
// length (jitLiteralArrayRoom).
const jitLiteralRoom = 64

// jitObjectLiteral is the object literal at pc of cl's code, of either
// form, made in e, its site's cache cl's at site, room for n fields: native
// code makes its objects from a pool of the shape its site's objects start
// with (shapeTree.siteRoot).
func (r *Runtime) jitObjectLiteral(e *jitEntry, cl *closure, pc int, site uint32, n int) *jitLiteral {
	keySite[struct{}](r, cl, pc, site)
	was := siteHeldOf(&cl.ic[site])
	root := r.shapes.siteRoot(&cl.ic[site], r.proto.object)
	cl.siteLearned(&cl.ic[site], was)
	if root == nil {
		return nil
	}
	e.took()
	e.literals = append(e.literals, jitLiteral{pc: int32(pc), root: root, pool: new(abi.ObjectPool), n: n})
	l := &e.literals[len(e.literals)-1]
	// Its pool learns into its site's record (literalkeys.go).
	src := &jitPoolSource{root: root, n: l.n, site: &cl.ic[site]}
	l.pool.Source = unsafe.Pointer(src)
	r.jitFillLiteral(l)
	return l
}

// jitArrayLiteral is the array literal at pc of cl's code, of either form,
// of n elements, made in e: native code makes its arrays from a pool of
// arrays with room for them, none yet.
func (r *Runtime) jitArrayLiteral(e *jitEntry, cl *closure, pc, n int) *jitLiteral {
	e.took()
	e.literals = append(e.literals, jitLiteral{pc: int32(pc), pool: new(abi.ObjectPool), array: true, n: n})
	l := &e.literals[len(e.literals)-1]
	l.pool.Source = unsafe.Pointer(jitLiteralArraySource(r, cl, l.pool, pc, n))
	r.jitFillLiteral(l)
	return l
}

// jitRegExpLiteral is the regular expression literal at pc of cl's code,
// of either form, of pattern lit, made in e: native code takes fresh
// RegExps of the pattern, each with its lastIndex 0, from a pool -- what
// the literal makes at each evaluation. A pattern that does not compile
// has Go throw.
func (r *Runtime) jitRegExpLiteral(e *jitEntry, cl *closure, pc int, lit *bytecode.Constant) *jitLiteral {
	if _, err := r.newRegExpLiteral(lit); err != nil {
		return nil
	}
	e.took()
	e.literals = append(e.literals, jitLiteral{pc: int32(pc), pool: new(abi.ObjectPool), lit: lit})
	l := &e.literals[len(e.literals)-1]
	l.pool.Source = unsafe.Pointer(&jitPoolSource{lit: lit})
	r.jitFillLiteral(l)
	return l
}

// jitFillLiteral fills l's pool with objects as the literal makes them,
// room for its n fields: Size of them, as jitFillPool fills a pool. An
// array literal's are arrays with room for its elements, none yet, of the
// layout a property cache gives an array (ensureShape), as jitFillPool's
// for new Array() are.
func (r *Runtime) jitFillLiteral(l *jitLiteral) {
	pool := l.pool
	if pool.Size == 0 {
		pool.Size = abi.PoolSize
	}
	clear(pool.Objects[:])
	clear(pool.Refs[:])
	pool.Count = 0
	if r.jit != nil {
		defer r.jit.filled(r.jit.fill(pool))
	}
	if r.templateOf(l.tmpl) != nil {
		r.jitFillClosures(pool, l.tmpl)
		return
	}
	if l.lit != nil {
		for i := range int(pool.Size) {
			v, err := r.newRegExpLiteral(l.lit)
			if err != nil {
				pool.Count = 0
				return
			}
			pool.Refs[i] = uint32(v.Object())
			pool.Count = uint64(i + 1)
		}
		pool.ProtoRef = uint32(r.proto.regexp)
		return
	}
	if !l.array {
		n := l.n
		if l.root != nil {
			n = max(n, int(l.root.slack))
		}
		src := (*jitPoolSource)(pool.Source)
		if src == nil || src.site == nil {
			r.jitFillObjectPool(pool, r.proto.object, l.root, n)
			return
		}
		// A literal's, of the room its site learned, the sample before
		// read, and as many of the objects the pool gives as the site has
		// samples left the next sample, read once given out, as the
		// interpreter's site's next execution reads its last (siteMake):
		// at the site's first fill, those after the first it gives.
		first := src.site.idx == 0 || src.site.fills > slackTracking
		sample := siteLearns(src.site) && (siteLearn[struct{}](r, src.site) || first)
		n = siteNames(src.site, l.root, n)
		if rec := siteRecord(src.site); rec != 0 {
			// Each told the room its site learned for a record
			// (newShapedRecord).
			for i := range int(pool.Size) {
				pool.Refs[i] = uint32(r.newRoomyRecord(r.jitPoolRoot(l.root, r.proto.object, i), ClassObject, n, rec))
				pool.Count = uint64(i + 1)
			}
			pool.ProtoRef = uint32(r.proto.object)
		} else {
			r.jitFillObjectPool(pool, r.proto.object, l.root, n)
		}
		if k := min(int(src.site.fills), int(pool.Size)-1); sample && k > 0 {
			// The pool gives out from its highest index; the first, past
			// it, at the site's first fill, is the first object.
			hi := int(pool.Size)
			if first {
				hi--
			}
			lo := max(hi-k, 0)
			objs := make([]Object, hi-lo)
			for i := range objs {
				objs[i] = Object(pool.Refs[lo+i])
			}
			sitePoolSample[struct{}](r, src.site, objs, lo, &pool.Count)
		}
		return
	}
	n := l.n
	src := (*jitPoolSource)(pool.Source)
	if src != nil && src.sharedOf != nil {
		// A literal of constants: its arrays as the interpreter makes them,
		// each whole (sharedShare).
		ic := &src.sharedOf.ic[src.sharedPC]
		t := ic.p1
		store := r.heap.ObjElemsStore(heap.Ref(t))
		if ic.idx >= 0 && store != heap.RefNull && r.heap.StoreLiteralSiteID(store) < sharedGiveUp {
			s := sharedLayout(r.rootFor(ClassArray, r.proto.array))
			if s == nil {
				return // the pool stays empty, and each array is made alone
			}
			sid := r.layoutNumber(s)
			ah := r.heap.ArrayHeader(heap.Ref(t))
			if err := r.heap.AllocSharedArrayBatch(sid, ah.Elems, ah.Length, uint16(objExtensible|objArrayLengthWritable|objHasExt|objSharedElems), pool.Refs[:int(pool.Size)], &pool.Count); err != nil {
				pool.Count = 0
			}
		} else {
			for i := range int(pool.Size) {
				a := sharedShare(r, ic, ic.p1)
				r.ensureShape(a)
				pool.Refs[i] = uint32(a)
				pool.Count = uint64(i + 1)
			}
		}
		pool.ProtoRef = uint32(r.proto.array)
		return
	}
	if src != nil {
		if s := src.sample; s != 0 {
			// What the last array the pool gave came to: two in a row past
			// arrayRoomLeast, the smaller is the room, as the interpreter's
			// site learns it (arrayObserve) -- a literal native code makes
			// from its first turn on, the interpreter had never run, and
			// each of its arrays grew from nothing through Go, where the
			// interpreter's were made with the room at once.
			length := len(r.objElems(s))
			if length > arrayRoomLimit {
				length = 0
			}
			if src.room < arrayRoomLeast && length >= arrayRoomLeast && src.previous >= arrayRoomLeast {
				src.room = min(length, src.previous)
				if r.jit != nil && !src.listed {
					src.listed = true
					r.jit.arrayRooms = append(r.jit.arrayRooms, jit.WeakPool(pool))
				}
			}
			src.previous = length
		}
		if s := src.sample; s != 0 && len(r.objElems(s)) > n {
			// The last array the pool gave grew past the literal's
			// elements -- a spread's, an append's -- as the next will:
			// they are made with room for as many, as V8's allocation
			// sites size what their literals come to hold, so that native
			// code spreads into them.
			src.room = max(src.room, min(len(r.objElems(s)), jitLiteralRoom))
		}
		n = jitLiteralArrayRoomFor[struct{}](r, pool, n)
	}
	s := sharedLayout(r.rootFor(ClassArray, r.proto.array))
	if s == nil {
		return // the pool stays empty, and each array is made alone
	}
	sid := r.layoutNumber(s)
	if err := r.heap.AllocArrayBatch(sid, uint32(n), uint16(objExtensible|objArrayLengthWritable|objHasExt), pool.Refs[:int(pool.Size)], &pool.Count); err != nil {
		pool.Count = 0
	}
	if src != nil {
		// The pool gives its first last.
		src.sample = Object(pool.Refs[0])
	}
	pool.ProtoRef = uint32(r.proto.array)
}

// TypeofCells is ssa.TypeofFeedback's: the table of the runtime's strings
// typeof answers (jitState's typeofCells), made the first time a compile
// asks for it, as typeofString makes each, which the runtime keeps.
func (fb *jitFeedback) TypeofCells() (uintptr, bool) {
	if fb.r == nil || fb.r.jit == nil {
		return 0, false
	}
	s := fb.r.jit
	if s.typeofCells == nil {
		t := new([8]Value)
		for i := range t {
			t[i] = Str(typeofOfStr[struct{}](fb.r, i))
		}
		s.typeofCells = t
	}
	return uintptr(unsafe.Pointer(s.typeofCells)), true
}

// jitFillClosures fills pool with Size functions of the template tmpl as
// the VM makes them in a frame of the function whose site the pool is for:
// their captured bindings' cells nil, and an arrow's this, new.target and
// home object those of no frame, which native code writes as it takes one
// (mir's closureTake) -- the cells and the this; an arrow that reads the
// others its pool is not made for (jitFeedback's Closure).
//
// Each is newClosureIn's function, of no frame's bindings: what it
// captures, of its maker's cells or its maker's own captured bindings, is
// nil until native code writes it, so they are not looked for -- the
// object, its data, its closure and its bindings' room made in one
// (newFunction), and the rest as any closure's (finishClosure).
// Looking each binding up among the frame's locals (cellOfLocal) had been
// a sixth of EarleyBoyer's filling of its closures.
func (r *Runtime) jitFillClosures(pool *abi.ObjectPool, tmpl Value) {
	f := &frame{this: Undefined, newTarget: Undefined}
	t := r.templateOf(tmpl)
	pool.Count = 0
	if r.jit != nil {
		defer r.jit.filled(r.jit.fill(pool))
	}
	pool.ProtoRef = 0
	if r.sharedFunctions(t, pool.Refs[:pool.Size]) {
		pool.Count = pool.Size
		return
	}
	// Not the functions the JIT asks of: they capture nothing yet.
	some := t.closureCode.someFn
	defer func() { t.closureCode.someFn = some }()
	for i := range int(pool.Size) {
		o, fd, _ := r.newFunction(f, t)
		if r.heap.Checked() && fd.closure.upvalues != nil {
			// Native code writes what the function captures to its object alone.
			panic("vm: a function that native code gives its captures has a closure with some")
		}
		pool.Refs[i] = uint32(r.finishClosure(f, t, o, fd))
		pool.Count = uint64(i + 1)
	}
}

// reoptPending reports whether e's code is to be compiled again, for any
// of the reasons jitRegReoptimize takes: what it learned at its exits to
// make natively -- a speculation that failed, a shape, a call to inline, a
// callee that inlines more -- or that it leaves too often called natively.
// Code whose guard failed is invalidated (jitRegInvalidate) and compiled
// again on the interpreter's budget (jitRegWarmUp); code that learned
// runs on, and is compiled again once it has spent a budget itself
// (jitRegLearnedDue).
func (e *jitEntry) reoptPending() bool {
	return e.reopt || e.inlineReopt || e.polyReopt
}

// jitLearnedMark is jitFeedbackMark of cl's caches with what e's code has
// learned at its exits counted in: a change of either delays the compile
// for it (jitRegLearnedDue), as V8's NotifyICChanged does. Both counts
// only grow while the template's code lives, so the mark moves when
// either does.
func jitLearnedMark(cl *closure, e *jitEntry) uint64 {
	return jitFeedbackMark(cl)<<32 + uint64(uint32(jitLearnedCount(e)))
}

// jitLearnedCount is how much e's exits have learned, which grows as they
// learn more.
func jitLearnedCount(e *jitEntry) int {
	return len(e.failed) + len(e.failedEntries) + len(e.resumed) + len(e.bigints) + len(e.bigwide) + len(e.poly) + len(e.typedReads) + len(e.stringReads) +
		len(e.keyedReads) + len(e.keyedWrites) + len(e.keyedGetters) + len(e.strSites) + len(e.numSites) + len(e.boolSites) + len(e.nativeCalls) + len(e.genericCalls) + len(e.leafMissed) + len(e.unfedCalls) + len(e.viaLeaves) + len(e.inlines) + len(e.notInline) +
		len(e.literals) + int(e.letGo) + int(e.byCodes)
}

// jitFeedbackMark is what cl's function's caches have learned
// (jitLearned): it moves when one of them learns, and not when a cache is
// filled again with what it held before -- a fresh array's method, read
// again at each invocation -- nor with the order its entries came in.
// Counted where a cache learns, it is read in constant time, and two
// changes cannot cancel: a sum of the entries' addresses had stood still
// for three shapes learned at once whose layouts lay at a uniform stride,
// those leaving and those coming summing alike.
func jitFeedbackMark(cl *closure) uint64 {
	return uint64(cl.jitLearned)
}

// jitHeld is what a cache holds that the tier's mark counts
// (jitCacheLearned): each entry of another shape -- the entry, then its
// others (poly), then those it had before (seen), the first of each
// shape -- by what it checks and where it finds the property; whether it
// has given up (maxCacheFills); and how many reads and additions it noted
// past what an entry holds.
type jitHeld struct {
	n           int
	gaveUp      bool
	reads, deep int
	e           [1 + maxPolyEntries + len(propSeen{}.entries)]jitHeldEntry
}

// jitHeldEntry is an entry jitHeld counts. Entries are compared field by
// field (same): comparable, with a padding hole, the type had a
// compiler-made equality function among the package's code.
type jitHeldEntry struct {
	_                   [0]func()
	shape, s1, s2, next *shape
	p1, p2              Object
	idx                 int32
	getter              bool
}

// jitHeldOf puts in h what c holds.
func jitHeldOf(c *propCache, h *jitHeld) {
	h.n, h.gaveUp, h.reads, h.deep = 0, c.fills >= maxCacheFills, 0, 0
	h.add(c)
	if p := c.poly; p != nil {
		for k := range p.entries[:p.n] {
			h.add(&p.entries[k])
		}
	}
	if seen := c.seenOf(); seen != nil {
		for k := range seen.entries[:seen.n] {
			h.add(&seen.entries[k])
		}
		h.reads, h.deep = len(seen.reads), len(seen.deep)
	}
}

// add counts x among h's entries, unless an entry of its shape is.
func (h *jitHeld) add(x *propCache) {
	if x.shape == nil || x.shape == noShape {
		return
	}
	for i := range h.e[:h.n] {
		if h.e[i].shape == x.shape {
			return
		}
	}
	idx := x.idx
	if x.shape.n == 0 {
		// Of a layout with no keys: a new_object site's record, which
		// nothing compiled reads -- its pool reads it as it fills
		// (literalkeys.go) -- or a read's or a store's of such a layout,
		// whose idx the fields beside it say: the holder's layout or the
		// transition's.
		idx = 0
	}
	h.e[h.n] = jitHeldEntry{shape: x.shape, s1: x.s1, s2: x.s2, next: x.next, p1: x.p1, p2: x.p2, idx: idx, getter: x.getter}
	h.n++
}

// same reports whether h and g hold the same, in whatever order.
func (h *jitHeld) same(g *jitHeld) bool {
	if h.n != g.n || h.gaveUp != g.gaveUp || h.reads != g.reads || h.deep != g.deep {
		return false
	}
next:
	for i := range h.e[:h.n] {
		for j := range g.e[:g.n] {
			if g.e[j].shape == h.e[i].shape {
				if a, b := &g.e[j], &h.e[i]; a.s1 != b.s1 || a.s2 != b.s2 || a.next != b.next || a.p1 != b.p1 || a.p2 != b.p2 ||
					a.idx != b.idx || a.getter != b.getter {
					return false
				}
				continue next
			}
		}
		return false
	}
	return true
}

// siteLearned counts a learning of the function (jitLearned) whose literal
// site's cache ic holds another root or layout than it held, was
// (siteHeld): a compile plans the literal from them (jitObjectLiteral),
// and without them its code makes the site's objects through Go. Nothing
// else of the site's record counts: its room and samples (siteStart).
// Nothing is noted (jitICChanged): the function's budget is not raised at
// the change.
func (cc *closureCode) siteLearned(ic *propCache, was siteHeld) {
	if siteHeldOf(ic) != was {
		cc.jitLearned++
	}
}

// jitCacheLearned counts a learning of a site's cache for the function
// whose fill it is (jitLearns, regFilled).
func (r *Runtime) jitCacheLearned() {
	r.jitLearns++
}

// jitLearnsNow is r's count of learnings no fill has told its function
// of yet (jitLearns): what a fill's caller hands regFilled after it.
func (r *Runtime) jitLearnsNow() uint32 { return r.jitLearns }

// jitLearnsBack puts r's count of learnings back to learns, read before a
// fill of a cache of no site's -- one the JIT fills to learn an object's
// layout, or a write's own made into a site's after -- which teaches no
// function anything.
func (r *Runtime) jitLearnsBack(learns uint32) { r.jitLearns = learns }

// jitCountHeld counts a learning of c (jitCacheLearned) if it holds
// other than before, what it held before a fill.
func (r *Runtime) jitCountHeld(c *propCache, before *jitHeld) {
	var after jitHeld
	jitHeldOf(c, &after)
	if !before.same(&after) {
		r.jitCacheLearned()
	}
}

// jitFillCache is fillCache with the JIT's feedback on: c made n, what
// c learns by it counted (jitCacheLearned) where a compile reads it. A
// site that has met more shapes than its cases hold is compiled
// megamorphic whatever it holds (jitCacheMegamorphic, megamorphicOf): a
// fill there changes which shapes the code checks before the megamorphic
// cache, never whether the code leaves, and its function's mark
// (jitLearned) moves at the fill that takes the site past its cases,
// whatever it holds after, and at none after it. A private member's site
// is compiled from its entries however often it filled
// (jitPrivatePropertyOf): each of its fills that changes them counts.
func (r *Runtime) jitFillCache(c *propCache, n propCache, jit bool) {
	private := jitPrivateEntry(c) || jitPrivateEntry(&n)
	if !private && jitCacheMegamorphic(c) {
		c.refill(n, jit)
		return
	}
	var before jitHeld
	jitHeldOf(c, &before)
	c.refill(n, jit)
	if !private && jitCacheMegamorphic(c) {
		r.jitCacheLearned()
		return
	}
	r.jitCountHeld(c, &before)
}

// jitPrivateEntry reports whether e is a private member's site's entry:
// of a property of its shape whose key is private. A dictionary's entry
// is none: no compile of a private member's site reads one
// (jitPrivateCase), so its fills past the site's cases teach nothing. A
// private_in site whose last receivers are all dictionaries so gives up
// (maxCacheFills) uncounted, its compile megamorphic only when its
// function learns something else.
func jitPrivateEntry(e *propCache) bool {
	s := e.shape
	return s != nil && s != noShape && s != dictShape && e.idx >= 0 && e.idx < s.n && s.keys[e.idx].flags&propPrivate != 0
}

// jitFillKeyed is fillKeyed with the JIT's feedback on: keyed site c
// made n, what c learns by it counted.
func (r *Runtime) jitFillKeyed(c *propCache, n propCache) {
	var before jitHeld
	jitHeldOf(c, &before)
	c.refillKeyed(n)
	r.jitCountHeld(c, &before)
}

// JITCompileRepeat, if not 0, has every compile of the SSA backend that
// succeeds run that many times more, its build, optimization and backend,
// what each makes thrown away: for timing the compiler (mir.Timing) over
// the compiles a program makes, each as the program makes it, with
// clocks that read too coarsely for one compile. Their time and the
// collector's cycles they run are left out of the JIT cache's clocks
// (jitRepeatCycles), so that the program's code ages as without them. Set
// it before any runtime compiles; for one runtime at a time.
var JITCompileRepeat int

// jitGCCycles is how many cycles the collector has completed.
func jitGCCycles() uint64 {
	s := []metrics.Sample{{Name: "/gc/cycles/total:gc-cycles"}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}

// jitAllocated is what the heap has handed out so far, in bytes and
// objects, for the compiles JITCompileRepeat repeats.
func jitAllocated() (bytes, objects uint64) {
	s := []metrics.Sample{{Name: "/gc/heap/allocs:bytes"}, {Name: "/gc/heap/allocs:objects"}}
	metrics.Read(s)
	return s[0].Value.Uint64(), s[1].Value.Uint64()
}

// jitRefused is a compile's refusal of a program it does not compile:
// for good, unlike jit.ErrCodeBudget's, which the cache's releasing code
// may lift, or jit.ErrUnavailable's, which no compile will.
var jitRefused = errors.New("jit: the program is refused")

// jitFeedback is ssa.Feedback from a closure: its names' atoms, and its
// property caches. A site that has met objects of one shape, the property
// their own plain data -- and writable, for a write -- knows where it is in
// any object of that shape: the shape settles the table's layout and the
// attributes. A shape a cache remembers is marked seen, so the VM replaces
// it rather than change it when an object's layout changes; the code holds
// it by address, and the entry keeps it alive. Objects of other shapes, and
// of none -- the VM gives a small object a shape only when a cache asks --
// are searched for the key.
type jitFeedback struct {
	// found marks, by register pc, the calls whose targets a question of
	// this compile has found (jitCallSrc's targetsFound), which appends
	// what it finds to the learning: Resumed finds a call's before it
	// answers after it.
	found []bool
	// self marks, by register pc, the calls that call the function itself,
	// nil where none does, of the first selfSeen of the learning's native
	// calls and its inlined ones (callsItself).
	self     []bool
	selfSeen [2]int
	r        *Runtime
	// live is siteOf's source, the heap as it is, of the cache alone (its
	// f always nil): a field, so that siteFrom is given a pointer to it
	// and no copy is made on the heap for each question.
	live jitPropLive
	fn   *bytecode.Function
	cl   *closure
	// names, the root's, are those of the function whose code it is, from
	// its install until it is closed (jitState.holdNames). The code compares
	// keys with their numbers, and goes on after the template cl had, which
	// is not kept, has died. A callee's it inlines need no holding: the code
	// is let go of with the callee's template (jitRegKeepHasDead).
	names []Atom
	// learned, the root's, are the names its sites have learned and the
	// function's template may not have: while it compiles those its questions
	// were answered with, which a collection meanwhile visits, and of the code
	// the names of all the numbers in it, held as names is.
	learned []Atom
	// baked, the root's, are the names whose numbers the code has, as they were
	// at its install, in a heap with checks (checkCodeNames).
	baked  []codeName
	shapes []*shape
	// callee is, of an inlined callee's, the function the code checks it
	// calls, whose captured bindings the answers are of (jitCaptures),
	// where another of its template may hold others (jitApart); 0 where any
	// function of cl's code may run.
	callee Object
	// holders are the prototypes the code compares receivers' with
	// (ssa.Holder), held by address, which the entry keeps alive.
	cellSlab []Value
	holders  []Object
	cells    []*Value
	// chainCells are the validity cells of the prototype chains the code
	// takes as they were (ssa.Holder's Cell), held by address.
	chainCells []*protoCell
	// root is the function's feedback for an inlined callee's, which keeps
	// what the callee's sites hold for the code; nil for the function's
	// own. strings marks an inlined callee that calls charCodeAt. links
	// are those of the functions the code calls natively (jitLink), each
	// once where linksOnce says (jitLinksOnce), and those its compile
	// asked of callees it inlined; plainLinks, the root's, those of links
	// its placed code calls through at a plain call (jitRegPlainLinks).
	root       *jitFeedback
	links      []*jitLink
	plainLinks []*jitLink
	linksOnce  bool
	// inlined are the closures of the callees the code inlines, or that
	// its compile asked to inline, inlinedN how many it inlines (ssa.Func's
	// Inlined); pools the object pools its constructions take from.
	inlined []*closure
	// regSeen, the root's, are the register callees the compile asked to
	// inline whose sites' caches it has taken (jitRegSeenInlined), and
	// regCallees their feedback (jitRegCalleeOf).
	regSeen    []*closure
	regCallees []*jitRegFeedback
	pools      []*abi.ObjectPool
	// made are the templates of the closures the code may not make, the
	// loops' callbacks inlined where their callers make them (ForEachSite's
	// Made), which an exit's frame names in their places (jitRegMaterialize);
	// callbacks and unmade how many the code inlines, and does not make
	// (ssa.Func's Callbacks and Unmade).
	made              []*closure
	callbacks, unmade int
	// called is how many closures the code makes that it only calls and
	// does not make (ssa.Func's Called).
	called int
	// tables are the entries of the function tables typed code calls
	// through by index (regTableEntries), which native code reads.
	tables [][]abi.TableEntry
	// linked are the callees it calls through their links before they
	// have code, compiled after it, which native code then calls, the
	// caller's code as it is.
	linked []*closure
	// e is the entry being compiled again, whose failed speculations
	// (jitEntry.failed) are built generic; nil for a first compile.
	e *jitEntry
	// prog is the function lowered for inlining, its stack depths what
	// Intrinsic reads, made on first use.
	prog *ir.Program
	// virtualRoots are VirtualRoot's answers, by pool, held until the
	// compile keeps those escape analysis took (keepVirtuals).
	virtualRoots []jitVirtualRoot
	// scratch, the root's, is the compile scratch its compile's feedback
	// draws from (jitCompileScratch), from attachScratch to detachScratch
	// or the scratch's release; nil otherwise, and for a callee's, which
	// reaches it through its root (jitRegFeedback's scratch).
	scratch *jitCompileScratch
	// fns are the functions of links, whose register code, or whose own
	// address, the code compares callees with where it knows them by their
	// code (ssa.CallSite's ByCode, ssa.GenStep's Fn), held from its install
	// until it is closed (holdFns).
	fns []*bytecode.Function
}

// jitMathArgs is the most arguments a call of Math.max or Math.min is made
// natively with, as ssa takes them.
const jitMathArgs = 8

// jitUnaryMath is the op native code makes a Math function of one number
// with, named name: an instruction of its own -- the roundings SSE4.1's
// or, without it, SSE2's (mir's roundSD) -- or a call of Go
// (ssa.OpMathCall).
func jitUnaryMath(name string) ssa.Op {
	switch name {
	case "sqrt":
		return ssa.OpSqrtF64
	case "abs":
		return ssa.OpAbsF64
	case "sign":
		return ssa.OpSignF64
	case "fround":
		return ssa.OpFroundF64
	}
	switch name {
	case "floor":
		return ssa.OpFloorF64
	case "ceil":
		return ssa.OpCeilF64
	case "trunc":
		return ssa.OpTruncF64
	case "round":
		return ssa.OpRoundF64
	}
	return ssa.OpMathCall
}

// instanceOfSite is InstanceOf's site of an instanceof of the constructor
// ctor, the value the code reads before it, as either form's code finds it.
func (fb *jitFeedback) instanceOfSite(ctor Object) (ssa.InstanceOfSite, bool) {
	r := fb.r
	fd := r.objFn(ctor)
	if fd == nil || fd.bound || r.proxyOf(ctor) != nil {
		// A built-in is one too: sc_Vector is Array.
		return ssa.InstanceOfSite{}, false
	}
	// Its prototype property, made now if it is not yet, is in its table
	// from then on: the site is the constructor's shape and the index there,
	// which no cache keeps for a function (synthesized) -- the operator
	// checks it has this very function.
	r.materializeFunctionProto(ctor)
	var hc *propCache
	sc := fb.keep().scratch
	if sc != nil {
		sc.fwdCache = propCache{}
		hc = &sc.fwdCache
	} else {
		hc = new(propCache)
	}
	r.fillScratch(hc, ctor, r.hasInstanceAtom, false)
	has, _ := fb.siteOf(r.hasInstanceAtom, false, hc)
	i := r.objFindOwn(ctor, atomPrototype)
	csh := r.objShape(ctor)
	if has.Shape == 0 || has.Holders[0].Object == 0 || i < 0 || csh == nil || uintptr(unsafe.Pointer(csh)) != has.Shape ||
		csh.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
		if sc != nil {
			sc.fwdCache = propCache{}
		}
		return ssa.InstanceOfSite{}, false
	}
	proto := ssa.PropertySite{Key: uint32(atomPrototype), Shape: has.Shape, Index: int32(i)}
	h := hc.p1
	if hc.p2 != 0 {
		h = hc.p2
	}
	hv := r.objVals(h)[hc.idx]
	if sc != nil {
		sc.fwdCache = propCache{}
	}
	if !hv.IsObject() || hv.Object() != r.hasInstanceFn {
		return ssa.InstanceOfSite{}, false
	}
	k := fb.keep()
	k.holders = append(k.holders, ctor, r.hasInstanceFn)
	return ssa.InstanceOfSite{Ctor: uintptr(ctor), HasInstance: has,
		HasInstanceFn: uintptr(r.hasInstanceFn), Prototype: proto}, true
}

// instanceOfLayouts is InstanceOf's site of an instanceof whose
// constructors are known by the layouts its site has met: those its cache
// c, the operator's read of Symbol.hasInstance, holds or held, and p, what
// the code learned at its exits (jitRegInstanceOp), nil for nothing -- as a
// property read's cases are. Each is of a constructor whose prototype
// property is its own and plain, and whose Symbol.hasInstance the realm's,
// found on its prototypes; the operator checks the rest, that the
// constructor is a function and not bound. A site that met one of any other
// constructor, or more than jitPropertyCases, is Go's, and so is one whose
// checks failed for a layout it has (mega).
func (fb *jitFeedback) instanceOfLayouts(c *propCache, p *jitPolySite) (ssa.InstanceOfSite, bool) {
	none := ssa.InstanceOfSite{}
	if jitCacheMegamorphic(c) || p != nil && (p.mega || len(p.accessors) != 0) {
		return none, false
	}
	r := fb.r
	k := fb.keep()
	shapes, holders := len(k.shapes), len(k.holders)
	var cases []ssa.PropertyCase
	bad := false
	add := func(x ssa.PropertyCase, last Object, idx int32) {
		if bad || slices.ContainsFunc(cases, func(y ssa.PropertyCase) bool { return y.Shape == x.Shape }) {
			return
		}
		if len(cases) == jitPropertyCases || last == 0 || int(idx) >= int(r.objValn(last)) {
			bad = true
			return
		}
		if v := r.objVals(last)[idx]; !v.IsObject() || v.Object() != r.hasInstanceFn {
			bad = true
			return
		}
		cases = append(cases, x)
	}
	entry := func(e *propCache) {
		if e.shape == nil || e.shape == noShape || e.cell != nil ||
			e.p1 != 0 && r.objShape(e.p1) != e.s1 || e.p2 != 0 && r.objShape(e.p2) != e.s2 {
			// None; one past the two prototypes an entry holds, which the
			// reads the site noted have (jitDeepRead); or one of prototypes
			// that have changed since, which the site meets anew.
			return
		}
		site, _ := fb.siteOf(r.hasInstanceAtom, false, e)
		if site.Shape == 0 || e.p1 == 0 {
			bad = true
			return
		}
		last := e.p1
		if e.p2 != 0 {
			last = e.p2
		}
		add(ssa.PropertyCase{Shape: site.Shape, Index: site.Index, Holders: site.Holders}, last, e.idx)
	}
	deep := func(d *jitDeepRead) {
		c, ok := fb.deepCase(d)
		if !ok {
			return
		}
		for i, up := range d.up[:d.n] {
			if r.objShape(up) != d.shapes[i] {
				return
			}
		}
		add(c, d.up[d.n-1], d.idx)
	}
	entry(c)
	if c.poly != nil {
		for i := range c.poly.n {
			entry(&c.poly.entries[i])
		}
	}
	if s := c.seenOf(); s != nil {
		for i := range s.n {
			entry(&s.entries[i])
		}
		for i := range s.reads {
			deep(&s.reads[i])
		}
		bad = bad || len(s.accessors) != 0
	}
	if p != nil {
		for i := range p.cases {
			entry(&p.cases[i])
		}
		for i := range p.reads {
			deep(&p.reads[i])
		}
	}
	protos := make([]ssa.PropertyCase, 0, len(cases))
	for i := range cases {
		s := *(**shape)(unsafe.Pointer(&cases[i].Shape))
		at := slices.IndexFunc(s.keys[:s.n], func(k propKey) bool { return k.key == atomPrototype && k.flags&propDeleted == 0 })
		if at < 0 || s.keys[at].flags&(propAccessor|propPrivate|propUninit) != 0 {
			bad = true
			break
		}
		protos = append(protos, ssa.PropertyCase{Shape: cases[i].Shape, Index: int32(at)})
	}
	if bad || len(cases) == 0 {
		k.shapes, k.holders = k.shapes[:shapes], k.holders[:holders]
		return none, false
	}
	k.holders = append(k.holders, r.hasInstanceFn)
	first := cases[0]
	return ssa.InstanceOfSite{
		HasInstance: ssa.PropertySite{Key: uint32(r.hasInstanceAtom), Shape: first.Shape, Index: first.Index,
			Holders: first.Holders, More: first.More, Cases: cases[1:]},
		HasInstanceFn: uintptr(r.hasInstanceFn),
		Prototype:     ssa.PropertySite{Key: uint32(atomPrototype), Shape: first.Shape, Index: protos[0].Index, Cases: protos[1:]},
	}, true
}

// jitInstanceOfLearned reports whether native code answers the instanceof
// at register pc rpc of f's function, whose code e is and whose site's
// cache ic has just learned something, for what the site knows now
// (instanceOfLayouts): Go made it, called from code compiled knowing less.
func (r *Runtime) jitInstanceOfLearned(f *frame, e *jitRegEntry, ic *propCache, rpc int) bool {
	l := r.jitRegLearnedFor(f, e)
	if jitListHas(l.failed, int32(rpc)) {
		return false
	}
	fb := jitFeedback{r: r, cl: f.cl}
	_, ok := fb.instanceOfLayouts(ic, jitPolyAt(l.poly, rpc))
	return ok
}

// jitForwardFrame is the construction a forwarding constructor
// (bytecode.LeafForward) is inlined at: the constructor's function object,
// the pool its receivers come from, and the construction's argument count.
// What its code reads and calls is known from the receiver, as V8 knows a
// property of an object of a known map: this.k, found on the prototype; k's
// apply, the realm's; and the call, of k, inlined with the construction's
// arguments.
type jitForwardFrame struct {
	ctor Object
	argc int
}

// keep is the feedback that keeps what the code holds by address: the
// function's own, for an inlined callee's too.
func (fb *jitFeedback) keep() *jitFeedback {
	if fb.root != nil {
		return fb.root
	}
	return fb
}

// jitInline is a call jitRegCallSeen has seen call a function it may
// inline: the call's PC, the function, and how often native code has left
// the inlined callee for Go there.
//
// What it names of the program -- the function and its closure, a loop's
// callback, the classes -- it holds weakly (jitWeakObj, jitWeakClosure), as
// V8's call feedback holds a call's targets: the learning outlives the
// program's runs, and a function a run made, learned strongly, kept that
// run's objects for as long as its template's learning lived, each run's
// another. Code compiled for a target holds what it reads by address in its
// keep (jitFeedback's holders, links and pools) while it lives. A target
// that died is one the call never learned -- the learning lets it go when
// it is next read or added to (jitEntry's pruneTargets), and a question
// that meets it before then, finding it nil, passes over it -- but for
// what the call learned of its function's code, its function made anew
// (retirable): the call stays learned by its code, of the next closure it
// meets (jitLearnedByCode). Nothing compares
// one: it is of no comparable type (its _ field, first, taking no room),
// which the compiler would make an equality function for.
type jitInline struct {
	_     [0]func()
	pc    int32
	exits uint32
	cl    jitWeakClosure
	obj   jitWeakObj
	// pool, for a construction made natively, is where its objects come
	// from (abi.ObjectPool); via marks a call of Function.prototype.call
	// that calls cl's function (jitRegViaSeen).
	pool *abi.ObjectPool
	via  bool
	// forEach marks a call of Array.prototype.forEach, or another of
	// jitLoops, on an array (jitRegForEachSeen), cb the closure of the callback
	// it was given and cbObj its function object.
	forEach bool
	// cbLeft marks a loop whose callback, inlined in it, left native code
	// too often (jitInlineLeft): called natively since.
	cbLeft bool
	// byCode marks a function the call met two objects of, closures its
	// maker makes anew at each call: called by its code (jitRegSameCode).
	byCode bool
	cb     jitWeakClosure
	cbObj  jitWeakObj
	// proto is a typed array's loop's typed arrays' prototype
	// (jitLoopTyped), none for an array's.
	proto jitWeakObj
	// parent, for a construction with a class whose constructor is the
	// one a class without one has (jitRegDerivedBase), is the class it
	// extends, whose constructor cl is: the call checks obj's prototype is
	// still it (ssa.CallSite's Parent).
	parent jitWeakObj
	// super marks a super() native code makes: obj is the parent it
	// constructs with, whose code cl's is -- or, obj a class with no
	// constructor of its own, parent's (jitRegSuperTarget) -- whichever
	// class's constructor, a closure of the code that learned it, made it.
	super bool
	// tmpl is a closure of cl's template -- cb's, a loop's -- that
	// captures nothing (jitTemplateClosure), held strongly: what a compile
	// asks of the function a call learned by its code (byCode), whichever
	// closure of it the call met last is alive, and what the learning keeps
	// once the one it met has died (retirable). It holds the template's
	// prepared state, which its closures share, and none of theirs: of a
	// type of its own (jitTemplate), which parking holds as it is, the
	// learning's own, not the program's (jitParkWeak).
	tmpl *jitTemplate
}

// jitTemplate is a closure of a template that captures nothing, which the
// learning makes and holds (jitInline's tmpl).
type jitTemplate closure

// jitCallsToInline is how often a call leaves native code before it is
// looked at for inlining: a call seldom made is not worth compiling for.
// jitInlineReoptimizations is how many times a function's code is
// compiled again for its calls, apart from jitReoptimizations: a method
// whose calls are on different branches, as Richards' tasks' are, learns
// them at different times.
// jitCallsHot is how often a call leaves native code, its function past
// those compiles, before it is looked at all the same: up to twice as many.
const (
	jitCallsToInline         = 4
	jitInlineReoptimizations = 4
	jitCallsHot              = 128
)

// What jitRegCallSeen knows of a call (jitEntry.callSites), past its count:
// that it waits for its callee, too long to inline, to be compiled
// (jitRegCallSeen), that it is made natively, that it is neither that nor
// inlined, or that it is inlined.
const (
	jitCallWaiting = 252
	jitCallNative  = 253
	jitCallDone    = 254
	jitCallInlined = 255
)

// jitCallTargets is how many functions a call may call natively: one it
// calls that is not among them leaves for Go, which makes the call.
const jitCallTargets = 4

// jitInlineExits is how often native code may leave an inlined callee for
// Go before the call stops being inlined: each such exit has Go make the
// call over again.
const jitInlineExits = 16

// jitTarget is a call's target, at pc: the function object, and, for one
// called by its code (jitInline's byCode), its closure, held weakly as
// the learning holds them (jitInline): the code's keep holds what the
// code reads of them. Of no comparable type, as jitInline.
type jitTarget struct {
	_      [0]func()
	pc     int32
	byCode bool
	obj    jitWeakObj
	cl     jitWeakClosure
}

// jitNativeCallers is how many callers' entries an entry tells when it
// inlines more (jitEntry.nativeCallers).
const jitNativeCallers = 8

func init() {
	jit.HostCall, jit.HostRoom = jitHostCall, jitHostRoom
	jitStackHighLowered = jitForgetHighSeen
	jitReturnedToHost = jitReturned
}

// jitHostCall is Go's side of a call of Go from native code (jit.HostCall,
// ssa.CallSite's Go) by the runtime the context belongs to: it does what
// the call names, its result to the call's keep cell, and reports whether
// it did. What it refuses, the code leaves for Go to make; it may not run
// the script's code, which is the interpreter's then.
func jitHostCall(ctx *abi.Context) bool {
	r := (*Runtime)(ctx.Host)
	if r == nil || ctx.GoKeep == abi.NoKeep {
		return false
	}
	if ctx.GoOp&abi.GoOpWindow != 0 {
		// Operands native code wrote to the callee's window, read back to
		// the context where they fit (jitGoWindowArgs).
		r.jitGoWindowArgs(ctx)
	}
	op := ssa.GoOp(ctx.GoOp & 0xff)
	if r.jit.bridged == 0 && r.jitTest.topCheck == nil && r.jitTest.goCallWork == nil && (r.jitTest.noForcedViews || r.jitTest.walkCheck == nil) {
		switch op {
		case ssa.GoRandom:
			if verifyShapes && r.hostRandom() {
				panic("vm: native code draws Math.random's numbers from a host's source (jitRandomSourced)")
			}
			ctx.GoArgs[0].Num = math.Float64bits(r.random())
			return true
		case ssa.GoPow, ssa.GoMath, ssa.GoAtan2, ssa.GoHypot, ssa.GoMod:
			return jitGoMathOp(ctx, op)
		case ssa.GoCharCode:
			if r.gcYield.on && r.gcMarking() {
				r.gcYieldNow()
			}
			r.jitCharCode(ctx)
			return true
		}
		if ctx.ViewOf == 0 && r.jit.bridged == 0 {
			switch op {
			case ssa.GoCall:
				// A call of a function, a method, a property's read or write --
				// the most frequent -- with no level the bridge entered and no
				// view to make for it (jitHostNeedsView makes none for a call):
				// made at once, as jitGoDirect makes its own.
				return r.jitHostCallDirect(ctx)
			case ssa.GoLeaf:
				if r.gcYield.on && r.gcMarking() {
					r.gcYieldNow()
				}
				return r.jitLeafCall(ctx)
			case ssa.GoRefill:
				if r.gcYield.on && r.gcMarking() {
					r.gcYieldNow()
				}
				return r.jitGoRefill(ctx)
			case ssa.GoAdd:
				// String concatenation or BigInt addition: reads operands alone,
				// makes no frames or views.
				if r.gcYield.on && r.gcMarking() {
					r.gcYieldNow()
				}
				return r.jitGoAdd(ctx)
			case ssa.GoArith:
				// BigInt arithmetic: reads operands alone, makes no frames or views.
				if r.gcYield.on && r.gcMarking() {
					r.gcYieldNow()
				}
				bop, ok := jitArithOp(ir.Operator(ctx.GoOp >> abi.GoOpIndexShift))
				return ok && r.jitGoBig(ctx, bop, jitGoArg(ctx, 0), jitGoArg(ctx, 1))
			case ssa.GoAddProp:
				// An addition along a write's transition: reads operands alone,
				// makes no frames or views.
				if r.gcYield.on && r.gcMarking() {
					r.gcYieldNow()
				}
				return r.jitGoAddProp(ctx)
			case ssa.GoArgument:
				if ok, handled := r.jitHostArgDirect(ctx); handled {
					return ok
				}
			}
		}
	}
	// The stack's top as the code had it, its level's frame's end, which
	// the code goes on with where Go did what the call names: the
	// handlers find the level's core below it (abi.CoreAt), and its next
	// native callee's window starts there, its caller's core below that.
	// What Go ran for the call may have moved it: a poll's work, the
	// levels the bridge entered taken over (jitBridgeTake).
	top := r.stackTop
	// Levels the handlers' bridge entered, Go's first (jitBridgeTake): from
	// the frame records, writing no context, the run they make the one the
	// call is of. Where the records did not reach them, the take made the
	// levels' views, and the top's words are its view's. An operation that
	// reads its operands alone takes none, and reads and writes nothing
	// of any view (jitGoTakes).
	v := ctx
	if r.jit.bridged != 0 && !jitGoTakes(ctx.GoOp) {
		r.jit.bridgeUntaken++
		if h := jitBridgeUntakenCheck; h != nil {
			h(r, ctx)
		}
		ok := r.jitHostCallOf(ctx)
		if ok {
			r.stackTop = top
		}
		return ok
	}
	if r.jit.bridged != 0 {
		r.jitBridgeTakeAll(ctx)
		if r.jitRunViewsStand(ctx) {
			v = r.jitTopView(ctx)
		}
	}
	// The level that called, whose words the run's context holds: no view
	// of any level is made, but where the call reads the level and the
	// records do not reach it (jitHostNeedsView), or where the view checks
	// of the package's tests read the views (QJS_TEST_VIEWCHECKS).
	if v == ctx && (!r.jitTest.noForcedViews && (r.jitTest.topCheck != nil || r.jitTest.walkCheck != nil) || r.jitHostNeedsView(ctx)) {
		v = r.jitTopView(ctx)
	}
	if h := r.jitTest.topCheck; h != nil {
		h(r, v)
	}
	ok := r.jitHostCallOf(v)
	if ok {
		r.stackTop = top
		if op == ssa.GoCall && r.jit.spentArg != 0 {
			jitClearGoArgs(ctx)
			if v != ctx {
				jitClearGoArgs(v)
			}
		}
	}
	if v == ctx && r.jit.viewRunsUp != 0 {
		// A view what the call ran left, ended (jitViewBackRun): none where
		// no run's views stand.
		r.jitViewBackRun(ctx)
	}
	jitViewBack(v)
	return ok
}

// jitHostCallDirect is jitHostCall's call of Go of kind ssa.GoCall made
// in the run's context, with no level of the handlers' bridge to take and
// no view to make: what jitHostCallOf does first for it, the stack's top
// put back where it did, and a view what the call read made written back
// (jitViewBackRun).
func (r *Runtime) jitHostCallDirect(ctx *abi.Context) bool {
	r.jit.hostDirect++
	top := r.stackTop
	if h := r.jitTest.walkCheck; h != nil {
		h(r, jitWalkGoCall)
		if b := r.jitTest.breaks; b != nil {
			b.call(r, ctx, b.describedCall(ctx))
		}
	}
	if r.gcYield.on && r.gcMarking() {
		r.gcYieldNow()
	}
	ok := r.jitMaybePlain(ctx) && r.jitGoCallPlain(ctx) || r.jitGoCall(ctx)
	if ok {
		r.stackTop = top
		if r.jit.spentArg != 0 {
			jitClearGoArgs(ctx)
		}
	}
	if r.jit.viewRunsUp != 0 {
		r.jitViewBackRun(ctx)
	}
	return ok
}

// jitHostArgDirect is jitHostCall's fast path for a root-level ssa.GoArgument
// (arguments.length or arguments[i]), bypassing jitHostNeedsView, jitRunWindow,
// jitCellsHeld and jitRegFrameRun when the run's own level is on top.
func (r *Runtime) jitHostArgDirect(ctx *abi.Context) (ok, handled bool) {
	s := r.jit
	idx := int(jitLevelOf(ctx).Index())
	if jitLevelOf(ctx).Live() != 0 || idx >= len(s.regRuns) || s.regRuns[idx].f == nil ||
		idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx {
		return false, false
	}
	rr := &s.regRuns[idx]
	if rr.win == 0 || uintptr(jitLevelOf(ctx).Locals()) != rr.win {
		return false, false
	}
	if h := r.jitTest.walkCheck; h != nil {
		h(r, jitWalkGoCall)
	}
	if r.gcYield.on && r.gcMarking() {
		r.gcYieldNow()
	}
	v, ok := r.jitArgumentOf(ctx, rr.f.args, rr.f.cl.fn)
	if ok {
		*jitGoKept(ctx) = v
	}
	return ok, true
}

// jitGoOperandsOnly is the set of the operations of Go (ssa.GoOp, a bit
// each) whose Go reads their operands alone and runs no script: it reads no
// level's words, makes no view and no error, and refuses -- the code
// leaving at the call, for Go to make at the exit (regPending) -- what
// would call a getter, a setter, a proxy's trap, a conversion's valueOf
// or toString, throw, or pass a limit (the string length, the memory
// meter's). The frames it may read are the memory meter's walk's (a
// search's interrupt check, a typed array's reservation), those below the
// level, whose values the walk finds on the stack and the argument stack
// (TestBridgeOperationsMeterWalk). A level the handlers' bridge entered
// that makes one is not taken over (jitBridgeTake): Go needs nothing of
// the level that a
// native callee of a run of Go's, whose frame is not made either, does not
// have, and the take, a Go run made of the level and its frame and ended
// in Go, had been about 1,900 instructions of a call of a function the
// bridge entered that read an object's property by a key Go reads
// (GoIndex), three times what the read itself cost. Every other
// operation -- a call (GoCall), a leaf's, a poll's (its code replaced or
// due again, read from the level's run), a comparison's and Number's (an
// object's valueOf), those on the level's frame (jitHostNeedsView) -- takes
// the levels over first. TestGoOpsSorted holds every operation to one side
// or the other.
const jitGoOperandsOnly = 1<<ssa.GoAdd | 1<<ssa.GoRefill | 1<<ssa.GoPow | 1<<ssa.GoMath | 1<<ssa.GoAtan2 |
	1<<ssa.GoHypot | 1<<ssa.GoMod | 1<<ssa.GoElemWrite | 1<<ssa.GoElemCell | 1<<ssa.GoConcat |
	1<<ssa.GoTypedRead | 1<<ssa.GoElemStore | 1<<ssa.GoIndex | 1<<ssa.GoAppend | 1<<ssa.GoRandom |
	1<<ssa.GoHas | 1<<ssa.GoDelete | 1<<ssa.GoDeleteStrict | 1<<ssa.GoNewArray | 1<<ssa.GoIndexOf |
	1<<ssa.GoArith | 1<<ssa.GoKeyedWrite | 1<<ssa.GoBigString | 1<<ssa.GoStringAbsent | 1<<ssa.GoCharCode |
	1<<ssa.GoKeyFill | 1<<ssa.GoTypedView | 1<<ssa.GoAddProp | 1<<ssa.GoBigBox

// jitGoTakes reports whether a call of Go of the operation op (a
// context's GoOp, abi.GoCallState's Op) takes over the levels the handlers'
// bridge entered (jitBridgeTakeAll) where there are any: every one but
// those that read their operands alone (jitGoOperandsOnly).
func jitGoTakes(op uint64) bool {
	return jitGoOperandsOnly>>(op&0xff)&1 == 0 || op&0xff >= 64
}

// jitBridgeUntakenCheck, which the package's tests set
// (jit_bridgeuntaken_check_test.go) and production code leaves nil, is
// told of each call of Go made of an operation that takes no level the
// bridge entered (jitGoTakes), from ctx: that a level the bridge entered
// is there, at or below ctx's context, which no run of Go's claims -- its
// slot's run, stretch and views those of none -- what the call, which
// reads its operands alone, may then pass over.
var jitBridgeUntakenCheck func(r *Runtime, ctx *abi.Context)

// jitHostNeedsView reports whether the call of Go ctx describes is made in
// the view of the level that made it (jitTopView), where the run's
// context ctx holds the level's words. The operations on the level's frame
// (GoHost, GoArgument, GoCells, GoClosure, GoClose) read it: a native
// callee's from its window, its header and its frame record
// (jitRegFrameCallee), but a generator's, whose record lies elsewhere, in
// its view. A poll and a call in tail position ask only whether the level
// is the run's own (jitRegRunCallee). Every other operation reads its
// operands alone, writing its answer to the call's keep cell or operands
// -- or, learning, into the code that made it, which the context names by
// its id (jitRegCtxEntry) -- or makes what views it needs itself (jitGoCall,
// jitGoCallPlain). A context that is not its run's own, resumed natively
// in place (jitResumeIn), has its view made, as before.
func (r *Runtime) jitHostNeedsView(ctx *abi.Context) bool {
	switch ssa.GoOp(ctx.GoOp & 0xff) {
	case ssa.GoHost, ssa.GoArgument, ssa.GoCells, ssa.GoClosure, ssa.GoClose, ssa.GoPoll, ssa.GoTailTo:
	default:
		return false
	}
	s := r.jit
	idx := int(jitLevelOf(ctx).Index())
	if jitLevelOf(ctx).Live() != 0 || idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx {
		return true
	}
	if op := ssa.GoOp(ctx.GoOp & 0xff); op == ssa.GoPoll || op == ssa.GoTailTo {
		return false
	}
	if idx < len(s.regRuns) && s.regRuns[idx].win != 0 &&
		uintptr(jitLevelOf(ctx).Locals()) == s.regRuns[idx].win {
		return false
	}
	if !r.jitRegRunCallee(ctx) {
		return false
	}
	var l jitRegLevel
	_, _, ok := r.jitRegRunTop(ctx, idx, &l)
	return !ok
}

// jitRunViewsStand reports whether views of the levels of the run whose
// context is ctx stand: made by a take of a level the handlers' bridge
// entered that its frame records did not reach (jitBridgeTake), the run's
// context its own level's words again, the top's in its view.
func (r *Runtime) jitRunViewsStand(ctx *abi.Context) bool {
	idx := int(jitLevelOf(ctx).Index())
	return idx < len(r.jit.ssaCtxs) && r.jit.ssaCtxs[idx] == ctx && r.jitViewsTop(idx) > idx
}

// jitHostCallScriptFree is jitHostCallOf of a Go operation op, which native
// code's build takes to run no script (ssa's runsScript: all but a call
// and an instruction of the frame's), held so in the verifier's build:
// script entered under it, or a callback of the host's made, panics
// (verifyScriptEntered). The hold keeps the operation's number alone, so
// that it allocates nothing: the counts of allocations of the verifier's
// build are the engine's.
func (r *Runtime) jitHostCallScriptFree(ctx *abi.Context, op ssa.GoOp) bool {
	verifyScriptFreeHold(r, uint8(op))
	defer verifyScriptFreeRelease(r)
	return r.jitHostCallOf(ctx)
}

// jitHostCallOf is jitHostCall's work, for runtime r.
func (r *Runtime) jitHostCallOf(ctx *abi.Context) bool {
	if verifyWindows && !verifyScriptFreeHeld(r) {
		if op := ssa.GoOp(ctx.GoOp & 0xff); op != ssa.GoCall && op != ssa.GoHost {
			return r.jitHostCallScriptFree(ctx, op)
		}
	}
	if h := r.jitTest.walkCheck; h != nil {
		h(r, jitWalkGoCall)
		if b := r.jitTest.breaks; b != nil {
			b.call(r, ctx, b.describedCall(ctx))
		}
	}
	if r.gcYield.on && r.gcMarking() {
		r.gcYieldNow()
	}
	if ssa.GoOp(ctx.GoOp&0xff) == ssa.GoLeaf && r.jitTest.goCallWork == nil {
		// A leaf's call, its function checked by the code (jitLeafCall).
		return r.jitLeafCall(ctx)
	}
	if ssa.GoOp(ctx.GoOp&0xff) == ssa.GoCall && r.jitTest.goCallWork == nil {
		// The most frequent, asked first; one that runs nothing made
		// without a frame.
		return r.jitMaybePlain(ctx) && r.jitGoCallPlain(ctx) || r.jitGoCall(ctx)
	}
	if w := r.jitTest.goCallWork; w != nil {
		w()
	}
	switch ssa.GoOp(ctx.GoOp & 0xff) {
	case ssa.GoHost, ssa.GoArgument, ssa.GoCells, ssa.GoClosure, ssa.GoClose:
		if r.jitRegIsFrameOp(ctx) {
			// Register code's, whose frame is its window, not the stack
			// form's frame these read (jit_frame.go).
			r.jit.frameOps++
			if jitLevelOf(ctx).Live() == abi.LiveCall || r.jitRegRunCallee(ctx) {
				r.jit.calleeFrameOps++
			}
			return r.jitRegFrameOp(ctx)
		}
	}
	switch ssa.GoOp(ctx.GoOp & 0xff) {
	case ssa.GoLeaf:
		return r.jitLeafCall(ctx)
	case ssa.GoAdd:
		return r.jitGoAdd(ctx)
	case ssa.GoArith:
		// An operator of two BigInts that throws nothing.
		op, ok := jitArithOp(ir.Operator(ctx.GoOp >> abi.GoOpIndexShift))
		return ok && r.jitGoBig(ctx, op, jitGoArg(ctx, 0), jitGoArg(ctx, 1))
	case ssa.GoCompare:
		// A relational comparison of primitives, which converts them
		// without calling anything (jitPlainOperand) -- a BigInt too, which
		// compares with anything that is no symbol: its boolean.
		a, b := jitGoArg(ctx, 0), jitGoArg(ctx, 1)
		if !r.jitComparable(a) || !r.jitComparable(b) {
			return false
		}
		c, err := r.compare(a, b)
		if err != nil {
			return false
		}
		op := bytecode.OpGe
		switch ir.Operator(ctx.GoOp >> abi.GoOpIndexShift) {
		case ir.Lt:
			op = bytecode.OpLt
		case ir.Le:
			op = bytecode.OpLe
		case ir.Gt:
			op = bytecode.OpGt
		}
		*jitGoKept(ctx) = Bool(relationalResult(op, c))
		return true
	case ssa.GoAppend:
		return r.jitGoAppend(ctx)
	case ssa.GoConcat:
		return r.jitGoConcat(ctx)
	case ssa.GoRefill:
		return r.jitGoRefill(ctx)
	case ssa.GoIterResult:
		// A call of next's result object (mir's genNextCall), of the value
		// and the done; its pool, the code's, filled again if it ran out.
		if pool := *(**abi.ObjectPool)(unsafe.Pointer(&ctx.GoArgs[2].Ref)); pool != nil && pool.Count == 0 {
			r.jitRefillPool(pool)
		}
		// A boolean's word, which a NaN's comparison would not tell.
		done := ctx.GoArgs[1].Num == uint64(True)
		*jitGoKept(ctx) = Obj(r.iterResult(jitGoArg(ctx, 0), done))
		return true
	case ssa.GoCall:
		return r.jitMaybePlain(ctx) && r.jitGoCallPlain(ctx) || r.jitGoCall(ctx)
	case ssa.GoCells:
		if ctx.GoOp>>abi.GoOpKindShift&0xff == abi.GoClosurePool {
			// Cells native code takes from their pool where it can: run
			// out, filled again, with more.
			r.jitRefillCells(*(**abi.ObjectPool)(unsafe.Pointer(&ctx.GoArgs[0].Ref)))
		}
		return r.jitMakeCells(ctx)
	case ssa.GoClosure, ssa.GoClose:
		// On the frame whose locals are where native code assigns
		// captured ones: a native callee's, which its context stands for
		// (jitCalleeFrame).
		f := r.jitCalleeFrame(ctx)
		if f == nil {
			return false
		}
		i := int(ctx.GoOp >> abi.GoOpIndexShift)
		if ctx.GoOp>>abi.GoOpKindShift&0xff == abi.GoClosurePool {
			// One native code takes from its pool where it can, or the
			// cells a scope's end takes (mir's cellsClose): run out, filled
			// again, with more.
			if pool := *(**abi.ObjectPool)(unsafe.Pointer(&ctx.GoArgs[0].Ref)); pool.Cells != 0 {
				r.jitRefillCells(pool)
			} else {
				r.jitRefillPool(pool)
			}
		}
		if r.jitHeaderRef(ctx, abi.LevelCells) != nil {
			// Code whose captured locals are in cells of their own.
			return r.jitCellsClosure(ctx, f, i)
		}
		v := Undefined
		if ssa.GoOp(ctx.GoOp&0xff) == ssa.GoClosure {
			if i >= len(f.cl.consts) || !r.jitCalleeMakes(f, f.cl.consts[i]) {
				return false
			}
			v = Obj(r.makeClosure(f, f.cl.consts[i]))
		} else if len(f.openUpvalues) != 0 {
			r.closeUpvaluesFrom(f, i)
		}
		r.jit.calleeOpen[jitLevelOf(ctx).Index()] = f.openUpvalues
		r.jitSetHeader(ctx, abi.LevelOpen, uint64(len(f.openUpvalues)))
		if ssa.GoOp(ctx.GoOp&0xff) == ssa.GoClosure {
			// A close's writes none, so that one made with every cell
			// taken (ssa's goFrame) shares one.
			*jitGoKept(ctx) = v
		}
		return true
	case ssa.GoNewArray:
		form := int(ctx.GoOp >> abi.GoOpIndexShift)
		if form&ssa.NewArraySort != 0 {
			v, ok := r.jitSortCopy(form, jitGoArg(ctx, 0), jitGoArg(ctx, 1))
			if ok {
				*jitGoKept(ctx) = v
			}
			return ok
		}
		if form&ssa.NewArrayTyped != 0 {
			v, ok := r.jitNewTypedResult(form, jitGoArg(ctx, 0), jitGoArg(ctx, 1))
			if ok {
				*jitGoKept(ctx) = v
			}
			return ok
		}
		// map's or filter's array, of no length, room for the array's in
		// map's: where the array's species is Array's (plainSpecies), as
		// their ArraySpeciesCreate would make it.
		o := r.plainArray(jitGoArg(ctx, 0))
		n := jitGoArg(ctx, 1)
		if o == 0 || !n.IsNumber() || !r.plainSpecies(o) {
			return false
		}
		room := int64(0)
		if form&ssa.NewArrayRoom != 0 {
			room = int64(n.Number())
		}
		*jitGoKept(ctx) = Obj(r.newArrayOfLength(room))
		return true
	case ssa.GoElemCell:
		o := r.jitGoHeldObj(ctx, 0)
		if o == 0 {
			return false
		}
		n := math.Float64frombits(ctx.GoArgs[1].Num)
		return r.jitElemAbsent(o, n) || r.jitNegAbsent(o, n)
	case ssa.GoStringAbsent:
		s := jitGoStrArg(ctx, 0)
		return s != 0 && r.jitStringAbsent(s, math.Float64frombits(ctx.GoArgs[1].Num))
	case ssa.GoIndexOf:
		return r.jitGoIndexOf(ctx)
	case ssa.GoKeyedWrite:
		return r.jitGoKeyedWrite(ctx)
	case ssa.GoAddProp:
		return r.jitGoAddProp(ctx)
	case ssa.GoBigString:
		// x.toString() of a BigInt, its radix if the call gives one.
		var argv [1]Value
		args := argv[:0]
		if ctx.GoOp>>abi.GoOpIndexShift != 0 {
			args, argv[0] = argv[:1], jitGoArg(ctx, 1)
		}
		v, ok := r.jitBigString(jitGoArg(ctx, 0), args)
		if ok {
			*jitGoKept(ctx) = v
		}
		return ok
	case ssa.GoIndex:
		return r.jitGoIndex(ctx)
	case ssa.GoHost:
		return false
	case ssa.GoArgument:
		v, ok := r.jitArgument(ctx)
		if ok {
			*jitGoKept(ctx) = v
		}
		return ok
	case ssa.GoHas:
		return r.jitGoHas(ctx)
	case ssa.GoDelete, ssa.GoDeleteStrict:
		return r.jitGoDelete(ctx)
	case ssa.GoElemWrite:
		o := r.jitGoHeldObj(ctx, 0)
		k, v := math.Float64frombits(ctx.GoArgs[1].Num), Float(math.Float64frombits(ctx.GoArgs[2].Num))
		if ctx.GoOp>>abi.GoOpIndexShift&ssa.StoreFresh != 0 {
			return o != 0 && r.jitAppendFresh(o, k, v)
		}
		r.jitTypedLearn(ctx, o, jitGoCell(ctx, 3))
		over := r.jitElemOver(o, k)
		if o == 0 || !r.jitStoreElem(o, k, v) {
			return false
		}
		if over {
			r.jitOverSeen(ctx, jitGoCell(ctx, 3))
		}
		return true
	case ssa.GoElemStore:
		// Any value, by its words, which its source keeps alive.
		o := r.jitGoHeldObj(ctx, 0)
		if ctx.GoOp>>abi.GoOpIndexShift&ssa.StoreFresh != 0 {
			return o != 0 && r.jitAppendFresh(o, math.Float64frombits(ctx.GoArgs[1].Num), jitGoArg(ctx, 2))
		}
		v := jitGoArg(ctx, 2)
		if v.IsNumber() {
			r.jitTypedLearn(ctx, o, jitGoCell(ctx, 3))
		}
		if o == 0 || !r.jitStoreElem(o, math.Float64frombits(ctx.GoArgs[1].Num), v) {
			return false
		}
		if v.IsBigInt() {
			r.jitBigStoreSeen(ctx, o, jitGoCell(ctx, 3))
		}
		return true
	case ssa.GoEqual:
		// == or ===, what native code does not compare (OpEqTagged): no
		// conversion equality makes runs code but an object's to a
		// primitive, compared loosely with one not null or undefined.
		a, b := jitGoArg(ctx, 0), jitGoArg(ctx, 1)
		var eq bool
		if ctx.GoOp>>abi.GoOpIndexShift&1 != 0 {
			eq = r.StrictEquals(a, b)
		} else {
			if a.IsObject() != b.IsObject() && !a.IsNullish() && !b.IsNullish() {
				return false
			}
			var err error
			if eq, err = r.looseEquals(a, b); err != nil {
				return false
			}
		}
		ctx.GoArgs[0].Num = 0
		if eq {
			ctx.GoArgs[0].Num = 1
		}
		return true
	case ssa.GoNumber:
		// An arithmetic operand's number (OpOddballF64): a primitive's,
		// whose conversion runs nothing and does not throw -- a string's,
		// parsed. An object's, a symbol's or a BigInt's, Go makes the
		// operation of after the code leaves.
		v := jitGoArg(ctx, 0)
		if !r.jitPlainOperand(v) {
			return false
		}
		n, err := r.toNumber(v)
		if err != nil {
			return false
		}
		ctx.GoArgs[0].Num = math.Float64bits(n)
		return true
	case ssa.GoIterClose:
		return r.jitIterClose(ctx)
	case ssa.GoAwait:
		return r.jitAwaitSettled(ctx)
	case ssa.GoKeyFill:
		return r.jitKeyFill(ctx)
	case ssa.GoCharCode:
		r.jitCharCode(ctx)
		return true
	case ssa.GoTypedView:
		return r.jitTypedView(ctx)
	case ssa.GoTypedRead:
		o, k := r.jitGoHeldObj(ctx, 0), math.Float64frombits(ctx.GoArgs[1].Num)
		v, ok := r.jitTypedRead(ctx, o, k, jitGoCell(ctx, 2))
		if ok {
			ctx.GoArgs[0].Num = math.Float64bits(v)
		}
		return ok
	case ssa.GoTailTo:
		return r.jitRegTailTo(ctx)
	case ssa.GoBigBox:
		bits := ctx.GoArgs[0].Num
		if ctx.GoOp>>abi.GoOpIndexShift&1 != 0 {
			*jitGoKept(ctx) = r.bigFromUint64(bits)
		} else {
			*jitGoKept(ctx) = r.shortBig(int64(bits))
		}
		return true
	case ssa.GoPoll:
		// A debugger's interrupt may stop and show the frames, which the
		// exit makes; stress (QJS_JIT_STRESS's budget) wants the exits.
		s, stamp, own := r.jit, r.edgeStamp, false
		if r.debug != nil || r.jitStress.budget != 0 {
			return false
		}
		if idx := int(jitLevelOf(ctx).Index()); jitLevelOf(ctx).Live() == 0 && idx < len(s.regRuns) && s.regRuns[idx].f != nil && s.ssaCtxs[idx] == ctx && !r.jitRegRunCallee(ctx) {
			// The run's own level's poll, not a native callee's whose
			// words its context holds (jitRegRunCallee).
			run := &s.regRuns[idx]
			own = true
			if ne := r.jitRegReplacedBy(run.f, run.c, run.e); ne != nil {
				// The run's code replaced meanwhile: the loop leaves at its
				// header where the new code's code for it is there to go on
				// in (jitRegPollOSR), and goes on natively otherwise.
				if r.jitRegPollOSR(run, ne, ctx) {
					return false
				}
			} else if e := run.e; e != nil && e.life != nil && e.life.reopt && !e.invalid {
				// Register code that learned what to be compiled again for
				// (jitRegReopt), at a call of Go its loop goes on after: the
				// loop leaves at its header (abi.ExitPoll), where its work is
				// counted toward the code's budget and the code compiled again
				// once that is due, the loop going on in the new code
				// (jitRegLeft), as V8's back edges spend its interrupt
				// budget. Never leaving, a loop that runs a whole invocation
				// natively had made each construction it learned by Go to the
				// end.
				return false
			} else {
				run.awaited = 0
			}
		}
		r.fillEdges(s.backEdgeBudget())
		s.budgets++
		if r.checkInterruptPoll() != nil {
			return false
		}
		r.safepointGC()
		r.jitRegRehome(ctx)
		r.jitPollSweep(ctx)
		// The loop goes on without asking whether its code still holds, as
		// a call of Go that may run script does (jitLazyFrames): nothing a
		// poll does breaks a dependency of code (jitDepsBreak) -- neither
		// the budgets, the baseline tier's batches, the memory limit's walk
		// and the flush, nor a compile asked for or finished here, which
		// may give a prototype a layout of its own, one no chain's cell is
		// kept of yet. No script and no host's function runs but the
		// context's Err, which ends the run. A poll may leave the code
		// marked invalid all the same, with code for one of its loops a
		// dependency of which broke while it was compiled
		// (jitRegInvalidate): the loop goes on, rightly, as what its own
		// code depends on holds, and leaves at its next call of Go that may
		// run script.
		if jitPollCheck != nil {
			jitPollCheck(r, ctx)
		}
		if jitEdgesSpared[struct{}](r) && (own || !jitRunAwaitsPoll[struct{}](r)) {
			r.edgeStamp = stamp
		}
		return true
	case ssa.GoRandom:
		// Math.random's cache, found empty: filled again, its next number
		// the result -- never from a host's source, which invalidates the
		// code that draws from the cache (jitRandomSourced).
		if verifyShapes && r.hostRandom() {
			panic("vm: native code draws Math.random's numbers from a host's source (jitRandomSourced)")
		}
		ctx.GoArgs[0].Num = math.Float64bits(r.random())
		return true
	case ssa.GoPow, ssa.GoMath, ssa.GoAtan2, ssa.GoHypot, ssa.GoMod:
		return jitGoMathOp(ctx, ssa.GoOp(ctx.GoOp&0xff))
	}
	return false
}

// jitGoMathOp runs the pure math stub ops (GoPow, GoMath, GoAtan2, GoHypot, GoMod).
func jitGoMathOp(ctx *abi.Context, op ssa.GoOp) bool {
	// Two numbers' bits -- or one, and which function of it -- the
	// result's in the first's place.
	x, y := math.Float64frombits(ctx.GoArgs[0].Num), math.Float64frombits(ctx.GoArgs[1].Num)
	var z float64
	switch op {
	case ssa.GoPow:
		z = jsPow(x, y)
	case ssa.GoMath:
		fn := ctx.GoArgs[1].Num
		if fn == 0 || fn >= uint64(len(unaryMath)) {
			return false
		}
		z = unaryMath[fn](x)
	case ssa.GoAtan2:
		z = fdlibm.Atan2(x, y)
	case ssa.GoHypot:
		z = jsHypot([]float64{x, y})
	case ssa.GoMod:
		z = jsMod(x, y)
	}
	ctx.GoArgs[0].Num = math.Float64bits(z)
	return true
}

// jitGoRun is what a run of native code in a context has pinned
// (jitState's goRuns).
type jitGoRun struct {
	pinned bool
	// pinnedAt is where its pins start in goPinned: its own code, then
	// that of the native callees whose calls of Go it is suspended in
	// (jitRegGoCallNested), all released when its native code leaves.
	pinnedAt int
	// pinGen is this run's pin generation (jitState.pinGen), matched against
	// jitRegEntry.pinnedGen in jitRegPinLevel.
	pinGen uint64
}

// jitGoUnpin ends what calls of Go the run in context idx made: its code,
// which native code has left, may be closed now, and the code retired
// meanwhile that no other call is suspended in is.
func (r *Runtime) jitGoUnpin(idx int) {
	s := r.jit
	s.goRuns[idx].pinned = false
	s.goRuns[idx].pinGen = 0
	for i := s.goRuns[idx].pinnedAt; i < len(s.goPinned); i++ {
		e := s.goPinned[i]
		s.goPinned[i] = nil
		if e.pins--; e.pins == 0 && e.retiredAt != 0 {
			s.regRetiredDue(e)
		}
	}
	s.goPinned = s.goPinned[:s.goRuns[idx].pinnedAt]
	if h := r.jitTest.pinsCheck; h != nil {
		h(r)
	}
}

// jitGoPending is a call Go made from native code and left native code
// after (jitGoCall): at its exit, Go puts its result, or throws. ctx is the
// level of the code that made it: a run's own, or a native callee's
// (jitRegGoCallNested), which Go finishes at its exit (jitRegLeft).
type jitGoPending struct {
	// Nothing compares two: no equality function made for it among vm's
	// code (layouteq.txt).
	_   [0]func()
	set bool
	pc  int
	ctx int
	v   Value
	err error
	// whole marks an instruction Go ran whole (jitRegWhole), which goes on
	// at register pc next, v written to register reg, if not -1.
	whole     bool
	next, reg int
	// post marks a postfix step's answer: old, its operand's old value,
	// written to register oldReg before v.
	post   bool
	oldReg int
	old    Value
	// step marks v and err as what a loop's step's iterator's next, which
	// native code called (regStepSites), returned or threw: the step's
	// answer is made of them (jitRegStepCalled) once the frame is written.
	step bool
	// lazy marks the answer of a native call that returned to its lazy
	// prefix (jitLazyLeft), which the code would have gone on with: where
	// the call resumed a generator, what the generator's level answered
	// (jitPendingAnswer), and how that ended.
	lazy jitLazyAnswer
	// inline marks v and err as the answer of the call Go made for native
	// code from an inlined frame (jitRegGoCallInlined), at the call pc is
	// the code's own call the frame is inlined at: the innermost frame,
	// which the exit after it makes, goes on with it (jitRegInlined).
	inline bool
	// due marks a call of Go that left native code only because a compile
	// of the function is due (jitRegCompileDueNow), not for anything the
	// call or its answer needs (jitDrive's due).
	due bool
	// rest marks a comparison or an operator still to be made
	// (jitCompareLeft): its word in next, its operands in v and old, the
	// one whose conversion goes on in oldReg (jitCmpApply's after), and,
	// with inline, pc the innermost inlined callee's.
	rest bool
	// read marks, for the break stress alone (jitBreaks.pending), an answer
	// its exit has gone on with and left pending (jitRegInlined).
	read bool
}

// jitLazyAnswer is how a native call that returned to its lazy prefix was
// answered, where it resumed a generator by a call of next (abi.Context's
// GenObject): with a value yielded, with the value its body returned, or
// with the call's result object, which Go, ending the generator's level,
// made.
type jitLazyAnswer uint8

const (
	jitNotLazy jitLazyAnswer = iota
	jitLazyYielded
	jitLazyDone
	jitLazyMade
)

// jitGoCall makes, for native code, the call at its exit PC, from the
// operands it passed (ssa.GoCall), as an exit there would have Go make it:
// the operands past the VM's stack's top, which the call
// leaves above them -- not in the frame's own operand slots, where native
// code may read a value it never loaded -- its result in the call's keep
// cell. Native code goes on, as V8's goes on
// after a call of a function it has no code for, rather than leaving. Only
// at a run's own level: a native call's callee has no frame of the VM's
// for a stack trace to show. A call that threw, or after which the code
// is due to be compiled again, or the runtime stopped, is left for Go to
// finish at its exit (goPending).
func (r *Runtime) jitGoCall(ctx *abi.Context) bool {
	s := r.jit
	idx := int(jitLevelOf(ctx).Index())
	if ctx.ViewOf == 0 && jitLevelOf(ctx).Live() == 0 && s.jitBridgedCtx(ctx) == nil && s.viewRunsUp == 0 &&
		idx < len(s.regRuns) && s.regRuns[idx].win != 0 && s.ssaCtxs[idx] == ctx &&
		uintptr(jitLevelOf(ctx).Locals()) == s.regRuns[idx].win {
		// The run's own level, with no view standing: go straight to its
		// register call without asking jitRegGoCallFromRun or jitTopView.
		if jitGoInline(ctx) && !jitGoFrameCall(ctx) {
			if ssa.GoOp(ctx.GoOp&0xff) == ssa.GoCall {
				s.inlineGoLeft++
			}
			return false
		}
		if ctx.GoOp>>abi.GoOpKindShift&0xff == abi.GoCallWhole {
			run := &s.regRuns[idx]
			if r.jitRegPlainWhole(ctx, run.f.cl, run.c) {
				return true
			}
		} else if r.jitMegaMissMade(ctx) {
			return true
		}
		return r.jitRegGoCall(ctx, idx)
	}
	if ctx.ViewOf == 0 {
		// A native callee's call of a function, from the run's context:
		// with no view of any level (jitRegGoCallFromRun).
		if ok, handled := r.jitRegGoCallFromRun(ctx); handled {
			return ok
		}
	}
	if v := r.jitTopView(ctx); v != ctx {
		// The level's view, which Go reads making the call, made here for a
		// call of Go that made none (jitStubCall, jitHostNeedsView), and
		// ended here, its words the run's again (jitViewBack).
		ok := r.jitGoCall(v)
		jitViewBack(v)
		return ok
	}
	if jitGoInline(ctx) && !jitGoFrameCall(ctx) {
		// Inside an inlined callee, which has no frame for what Go would
		// run, nor its PC for what it would learn: the exit makes its
		// frame, and the interpreter the call. But a call of a function
		// made from the frame (ssa's frameCall), whose state describes the
		// frames it is in: Go makes them for it (jitRegGoCallInlined).
		if ssa.GoOp(ctx.GoOp&0xff) == ssa.GoCall {
			s.inlineGoLeft++
		}
		return false
	}
	if r.jitMegaMissMade(ctx) {
		return true
	}
	if jitLevelOf(ctx).Live() == abi.LiveCall {
		if len(s.regRuns) != 0 {
			if root := r.jitRegRootOf(idx); root >= 0 {
				// A native callee's of register code (jit_call.go):
				// an operation that runs nothing made without the levels'
				// frames (jitRegPlainWhole).
				if cl := r.jitCtxClosure(ctx); cl != nil && r.jitRegPlainWhole(ctx, cl, cl.reg) {
					return true
				}
				return r.jitRegGoCallNested(ctx, idx, root)
			}
		}
		return false
	}
	if jitLevelOf(ctx).Live() == 0 && idx < len(s.regRuns) && s.regRuns[idx].f != nil && s.ssaCtxs[idx] == ctx {
		// On a register frame (jit_native.go).
		return r.jitRegGoCall(ctx, idx)
	}
	return false
}

// jitCalleeFrame is a frame for the native callee running in ctx, which
// has none of the VM's, to make a closure on or close what closures
// captured (ssa.GoClosure, GoClose): its closure, its locals where its
// context has them, its receiver, and the upvalues its closures have
// captured of those locals, which its context keeps (calleeOpen) -- none
// once its context's Open says so, as a native call clears it. Its code
// closes them as it returns, and Go gives them to the frame it makes of
// the callee if it finishes it (jitRegUnwind). Or nil.
func (r *Runtime) jitCalleeFrame(ctx *abi.Context) *frame {
	s := r.jit
	cl := r.jitCtxClosure(ctx)
	if jitLevelOf(ctx).Live() != abi.LiveCall || cl == nil || jitLevelOf(ctx).Locals() == nil {
		return nil
	}
	idx := int(jitLevelOf(ctx).Index())
	if len(s.calleeOpen) < len(s.ssaCtxs) {
		s.calleeOpen = append(s.calleeOpen, make([][]upvalue, len(s.ssaCtxs)-len(s.calleeOpen))...)
	}
	if r.jitHeaderWord(ctx, abi.LevelOpen) == 0 {
		clear(s.calleeOpen[idx])
		s.calleeOpen[idx] = s.calleeOpen[idx][:0]
	}
	f := &s.calleeFrame
	*f = frame{}
	f.cl = cl
	f.locals = unsafe.Slice((*Value)(jitLevelOf(ctx).Locals()), cl.fn.LocalCount) // elems: registers, no object's
	f.openUpvalues = s.calleeOpen[idx]
	// Its receiver, its window's register 1, as jitRegFrameRun's stand-in
	// has it: not the context's This, the run's, every level's, which a
	// call the level made natively since wrote its callee's to.
	f.this, f.newTarget = Undefined, Undefined
	if wb, ok := r.jitStackIndex(uintptr(jitLevelOf(ctx).Locals())); ok && wb+1 < len(r.stack) {
		f.this = r.stack[wb+1]
	}
	return f
}

// jitCaptured counts fn's captured locals: the cells of native code whose
// captured locals are in cells of their own (ssa.GoCells).
func jitCaptured(fn *bytecode.Function) int {
	n := 0
	for _, l := range fn.Locals {
		if l.Captured {
			n++
		}
	}
	return n
}

// jitCellsOf is the context's cells (abi.Context's Cells), fn's code's,
// which Go then holds (jitCellsHeld).
func jitCellsOf(ctx *abi.Context, fn *bytecode.Function) []upvalue {
	jitCellsHeld(ctx)
	return unsafe.Slice((*upvalue)((*Runtime)(ctx.Host).jitHeaderRef(ctx, abi.LevelCells)), jitCaptured(fn))
}

// jitCellsHeld marks ctx's cells (abi.Context's Cells) as held past the
// code's return, where they would go back to their pool as it returns
// natively (ssa.Func's CellsKept, abi.Context's CellsKept), by every path
// of Go's that has them: the cells Go made (jitMakeCells,
// jitRegMakeCells), not the pool's; a closure Go makes of them, or a
// scope's end, on the frame (jitRegCellsClosure, jitCellsClosure); any
// operation on the frame (jitRegFrameOp), an arguments object among them;
// the frame Go makes of the code's level, its cells opened on its window
// (jitRegReopenCells). Native code sets it too, for a closure it makes of
// them (mir's closureTake), and clears it where it takes them from the
// pool (mir's cellsTake).
func jitCellsHeld(ctx *abi.Context) {
	(*Runtime)(ctx.Host).jitSetHeader(ctx, abi.LevelCellsKept, 1)
}

// jitMakeCells makes, at an entry of code whose captured locals are in
// cells of their own (ir.Program's Cells, ssa.GoCells), those cells, the
// context's, as V8's code allocates a function's context. For a native
// callee, whose frame Go does not keep, each is a cell of its own,
// closed, holding its parameter's argument or undefined, as the frame's
// slot is at the call: what a closure captures, and native code reads and
// assigns, from then on, and what Go puts in the frame it makes if the
// callee leaves native code (jitRegReopenCells).
func (r *Runtime) jitMakeCells(ctx *abi.Context) bool {
	cl := r.jitCtxClosure(ctx)
	if jitLevelOf(ctx).Live() != abi.LiveCall || cl == nil || jitLevelOf(ctx).Locals() == nil {
		return false
	}
	fn := cl.fn
	n := jitCaptured(fn)
	if n == 0 {
		return false
	}
	locals := unsafe.Slice((*Value)(jitLevelOf(ctx).Locals()), fn.LocalCount) // elems: registers, no object's
	cells := make([]upvalue, n)
	r.jitPinCellsSlab(cells, nil)
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	k := 0
	for slot, l := range fn.Locals {
		if !l.Captured {
			continue
		}
		v := Undefined
		if slot < fn.ParamCount {
			v = locals[slot]
		}
		u := r.newClosedUpval(v)
		r.heap.PinRef(heap.Ref(u))
		cells[k] = u
		k++
	}
	r.jitSetHeaderRef(ctx, abi.LevelCells, unsafe.Pointer(unsafe.SliceData(cells)))
	jitCellsHeld(ctx)
	return true
}

// jitCellsMax is how many cells code whose captured locals are in cells of
// their own may take from a pool natively (jitCellsPoolOf): the most
// jitNewCells makes in one block. EarleyBoyer's deriv_trees captures ten.
const jitCellsMax = 16

// jitRefillCells fills pool, a pool of cells (abi.ObjectPool's Cells),
// again, with more, if native code ran it out.
func (r *Runtime) jitRefillCells(pool *abi.ObjectPool) {
	if pool.Count == 0 {
		pool.Size = poolGrown(pool)
		r.jitFillCells(pool)
	}
}

// jitFillCells fills pool with Size blocks of its Cells cells, as
// jitNewCells makes them, each cell's pointer to the value it holds itself
// (upvalue's closed) and the block's pointers to its cells written, which
// native code takes at its function's entries and writes the values of
// (mir's cellsTake).
func (r *Runtime) jitFillCells(pool *abi.ObjectPool) {
	n := int(pool.Cells)
	pool.Count = 0
	if r.jit != nil {
		defer r.jit.filled(r.jit.fill(pool))
	}
	slab := make([]upvalue, int(pool.Size)*n)
	r.jitPinCellsSlab(slab, pool)
	for i := range int(pool.Size) {
		cells := slab[i*n : (i+1)*n]
		pool.Objects[i] = unsafe.Pointer(unsafe.SliceData(cells))
		pool.Count = uint64(i + 1)
		for k := range cells {
			cells[k] = r.newClosedUpval(Undefined)
		}
	}
}

// jitCellsClosure is GoClosure and GoClose for code whose captured locals
// are in cells of their own (abi.Context's Cells), on f, a native callee's
// stand-in (jitCalleeFrame): a closure, its constant i, capturing the
// cells; or a scope's end, from local i on, whose captured locals take
// fresh cells holding what they hold -- the closures that captured the old
// ones keep them, as closing an upvalue leaves them, and a loop's next
// iteration's capture new ones.
func (r *Runtime) jitCellsClosure(ctx *abi.Context, f *frame, i int) bool {
	fn := f.cl.fn
	cells := jitCellsOf(ctx, fn)
	v := Undefined
	if ssa.GoOp(ctx.GoOp&0xff) == ssa.GoClosure {
		if i >= len(f.cl.consts) || !r.jitCalleeMakes(f, f.cl.consts[i]) {
			return false
		}
		o := r.newClosureIn(f, f.cl.consts[i], cells)
		if fd := r.objFn(o); fd != nil && atomic.LoadPointer(&fd.closure.fn.VMCode) != nil {
			planCall(fd)
		}
		v = Obj(o)
	} else {
		k := 0
		for slot, l := range fn.Locals {
			if !l.Captured {
				continue
			}
			if slot >= i {
				cells[k] = r.newClosedUpval(r.getUpval(cells[k]))
			}
			k++
		}
	}
	if ssa.GoOp(ctx.GoOp&0xff) == ssa.GoClosure {
		*jitGoKept(ctx) = v
	}
	return true
}

// jitNeedsMaker reports whether the function template c makes is an arrow
// that reads, or whose arrows read, its maker's new.target or super, or
// has a direct eval, which may read either (bytecode.Function's
// ReadsMaker), which a native callee's context does not have
// (jitCalleeFrame).
func (r *Runtime) jitNeedsMaker(c Value) bool {
	t := r.templateOf(c)
	return t != nil && t.fn.ReadsMaker
}

// jitCalleeMakes reports whether Go may make the closure c on f, the
// stand-in for a native callee's frame (jitCalleeFrame), which has no
// function object, new.target or this binding of its own: not an arrow
// that reads its maker's new.target or super (jitNeedsMaker), nor one a
// derived constructor makes before its super() binds its this. The arrow
// shares that binding, which super() initializes later; once it has, the
// binding is fixed -- a second super() throws -- and the arrow captures
// its value, as one made after super() in a frame of the VM's reads it
// from the binding it shares. Refused, the operation leaves native code,
// and the frame Go makes of the callee, its this unbound, makes it.
func (r *Runtime) jitCalleeMakes(f *frame, c Value) bool {
	if r.jitNeedsMaker(c) {
		return false
	}
	t := r.templateOf(c)
	return t == nil || t.fn.Kind != bytecode.KindArrow || f.cl.fn.Kind != bytecode.KindDerivedConstructor || !f.this.IsUninitialized()
}

// jitStoreElem stores v at index n of o as an assignment would, where that
// runs no script and cannot throw (ssa.GoElemWrite): over an element in
// its dense storage, as the interpreter's own fast path does; into a hole
// there, at the array's length or past it, as setElem grows it, when it
// may grow and nothing up its chain could take the store -- a setter, a
// read-only element. Crypto's BigInteger fills its arrays from their ends
// down, and extends them at their lengths: native code had left for Go at
// each such store.
func (r *Runtime) jitStoreElem(o Object, n float64, v Value) bool {
	h := r.head(o)
	cls := headClass(h)
	if cls == ClassArray && n == float64(r.refs.ElemsLen(h)) && r.appendElem(o, n, v) {
		// At the length, grown as the interpreter's assignment grows it
		// (heap.ObjEnsureElemsCap).
		return true
	}
	i := uint32(n)
	if float64(i) != n || headFlags(h)&objMappedArguments != 0 {
		return false
	}
	if cls == ClassTypedArray {
		// What native code does not store: before the view's storage is
		// looked at, which typedWrite does, for native code's next store;
		// a Float16 element. A view out of its buffer, or past its length,
		// leaves for Go. A BigInt typed array's BigInt, its low 64 bits.
		if v.IsBigInt() {
			return r.jitStoreBigElem(o, i, v)
		}
		return r.typedWrite(o, i, v)
	}
	el := r.headElems(h)
	if uint(i) < uint(len(el)) && !isHole(el[i]) {
		r.objOwnElems(o)
		r.storeElem(o, i, v)
		return true
	}
	// Not a prototype the no-elements protector watches (objElemsWatched):
	// the element would break it, and the code that depends on it, which
	// may be the code that called -- whose store, once made, it would go
	// on from. Refused, the store is the interpreter's, at the exit the
	// code takes, in a frame of its own.
	const want = objExtensible | objArrayLengthWritable
	if cls != ClassArray || headFlags(h)&(want|objHasSparseElements|objElemsWatched) != want || !r.chainWatched(h) && !r.arrayUnindexed(h) {
		return false
	}
	// What setValueProp would do: setElem, unless the store is so far past
	// the end that the element is to be a property of its own.
	return r.objSetElem(o, i, v)
}

// jitAppendFresh appends v to o, an array a loop of map's or filter's made
// (ssa.StoreFresh), at n, its length, as CreateDataProperty defines it --
// as Go's arrayOut pushes it -- whatever its prototypes hold: the array is
// an Array no code but the loop's has. It refuses any other store.
func (r *Runtime) jitAppendFresh(o Object, n float64, v Value) bool {
	if r.objClass(o) != ClassArray || r.objFlags(o)&objHasSparseElements != 0 || n != float64(len(r.objElems(o))) {
		return false
	}
	return r.objAppendElem(o, v)
}

// jitGoCell is the cell of the element's site (ssa.TypedCellOf), a pointer of
// Go's, that a call of Go has in operand i's Ref, nil for none.
func jitGoCell(ctx *abi.Context, i int) *Value {
	return *(**Value)(unsafe.Pointer(&ctx.GoArgs[i].Ref))
}

// jitTypedRead reads element n of the typed array o where native code did
// not (ssa.GoTypedRead): a Float16 element, or one past what the view's
// copy of its length has where another agent has grown its shared
// buffer. An element that is not a number -- a BigInt, an index the view
// does not have -- it leaves for an exit. The site whose cell is given, or nil,
// learns the element's type as jitTypedLearn has it.
func (r *Runtime) jitTypedRead(ctx *abi.Context, o Object, n float64, cell *Value) (float64, bool) {
	t := r.headTyped(r.head(o))
	i, ok := typedElemIndex(n)
	if t == nil || !ok {
		return 0, false
	}
	if cell != nil && uint64(*cell)>>(t.kind&63)&1 == 0 {
		r.jitTypedMet(ctx, t, cell)
	}
	v := t.getElem(i)
	if !v.IsNumber() {
		return 0, false
	}
	return v.Number(), true
}

// jitUndefinedCell is the cell native code reads an absent element from
// (abi.Encoding's UndefinedCell): undefined, and nothing writes it.
var jitUndefinedCell = Undefined

// jitElemAbsent reports whether o[n] is undefined with nothing to ask
// (ssa.GoElemCell): n an index o has no element at -- past its length, a
// hole -- and neither o nor anything up its chain, each an ordinary object
// or array, has an element or an index of its own, which could hold a
// value or a getter. A lookup table read past what it holds,
// BI_RC[s.charCodeAt(i)], had left native code at each such read. An index
// past those an atom carries (atomIndexTag) it says nothing of: one is a
// name among an object's keys, which neither their look for an index nor
// the watch over the realm's prototypes counts.
func (r *Runtime) jitElemAbsent(o Object, n float64) bool {
	i := uint32(n)
	if float64(i) != n || i >= atomIndexTag {
		return false
	}
	for p := o; p != 0; {
		h := r.head(p)
		if headFlags(h)&objElemsWatched != 0 {
			// Array.prototype, mostly, or Object.prototype: neither has an
			// element or an index while they are watched (elemsWatch).
			return true
		}
		cls, f := headClass(h), headFlags(h)
		if cls != ClassObject && cls != ClassArray || f&(objHasSparseElements|objMappedArguments) != 0 {
			return false
		}
		if f&objHasExt != 0 {
			if n := r.refs.ElemsLen(h); p != o && n != 0 || i < n && !isHole(Value(r.refs.Elem(h, i))) {
				return false
			}
		}
		s := r.headShape(h)
		if !r.unindexedTable(h, s) {
			return false
		}
		p = r.headProto(h, s)
	}
	return true
}

// jitNegAbsent reports whether o[n] is undefined with nothing to ask
// (ssa.GoElemCell) for a number n that no atom carries as an index --
// negative, fractional, NaN, infinite or past the last of those
// (atomIndexTag), -0 being index 0 -- read of a plain array: one with no
// sparse elements, whose prototype is the realm's Array.prototype, whose
// prototype is the realm's Object.prototype, the last of the chain, none of
// the three with a key a number that is no index can be the name of. A stack's top read as
// s[s.length-1] once it is empty had left native code at each such read.
func (r *Runtime) jitNegAbsent(o Object, n float64) bool {
	if i := uint32(n); float64(i) == n && i < atomIndexTag {
		return false
	}
	ap, op := r.proto.array, r.proto.object
	// The class is what the code that calls this has checked already: an
	// array, or an unmapped arguments object, whose callee it cannot lose
	// is a key of its own and whose layout is loose, which jitNegOwn
	// refuses. No test reaches a receiver this refuses for it alone.
	if r.objClass(o) != ClassArray || r.objFlags(o)&(objHasSparseElements|objMappedArguments) != 0 ||
		ap == 0 || op == 0 || r.objProto(o) != ap || r.objProto(ap) != op || r.objProto(op) != 0 {
		return false
	}
	if r.objValn(o) != 0 && !r.jitNegOwn(o) {
		return false
	}
	s := &r.jit.negShapes
	aps, ops := r.objShape(ap), r.objShape(op)
	if aps != nil && ops != nil && s[0].Value() == aps && s[1].Value() == ops {
		return true
	}
	return r.jitNegHolders(ap, op)
}

// negOwnKeys is the most keys of its own, but its length, an array may
// have for jitNegOwn to look at them: a bound on the scan, where an
// array's own keys are a few, as a syntax tree's node lists' position and
// flags.
const negOwnKeys = 8

// jitNegOwn is jitNegAbsent's look at the keys of an array o of its own
// but its length: none may be a number's name. A shared layout found so is
// kept, whose keys never change; a unique one, which its array may change
// in place, is looked at each time, and a loose one, a dictionary's, not.
func (r *Runtime) jitNegOwn(o Object) bool {
	l := r.objShape(o)
	if l == nil || l.loose || r.objValn(o) > negOwnKeys {
		return false
	}
	c := &r.jit.negOwn
	if !l.unique && c.Value() == l {
		return true
	}
	if !r.noNumberNames(l.keys[:l.n]) {
		return false
	}
	if !l.unique {
		*c = weak.Make(l)
	}
	return true
}

// jitNegHolders is jitNegAbsent's look at the keys of Array.prototype, ap,
// and Object.prototype, op, whose layouts it remembers -- a remembered
// layout changes to another, not in place -- before it finds neither has
// a key that is a number's name, and then keeps as found.
func (r *Runtime) jitNegHolders(ap, op Object) bool {
	s := &r.jit.negShapes
	*s = [2]weak.Pointer[shape]{}
	aps, ops := r.objShape(ap), r.objShape(op)
	if aps == nil || ops == nil || aps.loose || ops.loose {
		return false
	}
	as, os := r.rememberObj(ap), r.rememberObj(op)
	if !r.noNumberNames(as.keys[:as.n]) || !r.noNumberNames(os.keys[:os.n]) {
		return false
	}
	s[0], s[1] = weak.Make(as), weak.Make(os)
	return true
}

// noNumberNames reports whether no key of keys is a string a number that
// no atom carries as an index could be the name of: none starting with a
// digit or a minus sign, nor NaN or Infinity.
func (r *Runtime) noNumberNames(keys []propKey) bool {
	for _, k := range keys {
		if k.key.IsIndex() {
			continue
		}
		e := r.atoms.entry(k.key)
		if e.sym != 0 {
			continue
		}
		if name := e.name; name == "NaN" || name == "Infinity" || name != "" && (name[0] == '-' || name[0] >= '0' && name[0] <= '9') {
			return false
		}
	}
	return true
}

// jitCharCode is ssa.GoCharCode: the code unit at an index, below its
// length, of a string native code does not read a unit of in place -- a
// rope, or a flat string whose code units are not made -- the string in
// ctx's first operand and the index, an integer, in the second; the unit
// written over the first. The string is flattened or
// its units made, as the interpreter's charCodeAt does, so that the reads
// after this one are native code's own: how a string is held is no reason
// to leave native code, nor anything to learn from.
func (r *Runtime) jitCharCode(ctx *abi.Context) {
	s := jitGoStrArg(ctx, 0)
	ctx.GoArgs[0].Num = uint64(r.strCharCodeAt(s, int(ctx.GoArgs[1].Num)))
}

// jitStringAbsent reports whether s[n] is undefined with nothing to ask
// (ssa.GoStringAbsent): n an index at or past s's end, which the string
// has no character at, and neither String.prototype -- the realm's, a
// wrapper of the empty string -- nor anything up its chain, each an
// ordinary object or array, has an element or an index of its own, as
// jitElemAbsent asks of an array's chain. As V8 loads an index past a
// string's end in its code once its feedback has met one, under its
// NoElementsProtector: a tokenizer's read one past its text's end,
// PDF.js's Type1 header's, had left native code at each.
func (r *Runtime) jitStringAbsent(s String, n float64) bool {
	i := uint32(n)
	if float64(i) != n || i >= atomIndexTag || int64(i) < int64(r.strLen(s)) {
		return false
	}
	p := r.proto.str
	if p == 0 || r.objFlags(p)&(objHasSparseElements|objMappedArguments) != 0 || len(r.objElems(p)) != 0 || !r.objNoIndexKeys(p) {
		return false
	}
	return r.objProto(p) == 0 || r.jitElemAbsent(r.objProto(p), n)
}

// jitConcatAdd is native code's + (ssa.GoAdd) of two strings, or of a
// string and a number of an integer's string, as add makes it -- the
// concatenation, without the conversions and checks add makes first for
// anything else -- and false for any other, or a string too long, which
// add's path then has.
func (r *Runtime) jitConcatAdd(a, b Value) (Value, bool) {
	switch {
	case a.IsString() && b.IsString():
		sa, sb := a.String(), b.String()
		if r.strLen(sa)+r.strLen(sb) > maxStringLength-64 {
			return Undefined, false
		}
		// What concat does where no meter counts.
		return Str(r.strConcat(sa, sb)), true
	case a.IsString() && b.IsNumber():
		if s, ok := r.concatInt(a.String(), b.Number(), false); ok {
			return Str(s), true
		}
	case b.IsString() && a.IsNumber():
		if s, ok := r.concatInt(b.String(), a.Number(), true); ok {
			return Str(s), true
		}
	}
	return Undefined, false
}

// jitPlainOperand reports whether v is a primitive + takes without a
// conversion that may throw or call anything: not an object, a symbol or a
// BigInt. A string and a number's, at most 25 code units, are below
// maxStringLength's margin unless the string is near it.
func (r *Runtime) jitPlainOperand(v Value) bool {
	return !v.IsObject() && !v.IsSymbol() && !v.IsBigInt() && (!v.IsString() || r.strLen(v.String()) <= maxStringLength-64)
}

// jitGoBigAdd is GoAdd's sum of two BigInts, a and b, to the call's keep
// cell, where it throws nothing (jitBigArithSafe).
func (r *Runtime) jitGoBigAdd(ctx *abi.Context, a, b Value) bool {
	return r.jitGoBig(ctx, bytecode.OpAdd, a, b)
}

// jitGoBig is op of a and b, BigInts, to the call's keep cell, where it
// throws nothing (jitBigArithSafe), and what of its operands the call
// gives back (jitBigRelease): Go's side of a BigInt's operator from
// native code, ssa.GoArith's, and GoAdd's and GoAppend's of two. A sum, a
// difference or a product -- the operators of BigInts on the heap that
// loops make most -- is checked here and made by bigOp: the checks
// jitBigArithSafe makes, the shortcut jitBigOp tries for two held in their
// values, and the release had each been a call of their own.
func (r *Runtime) jitGoBig(ctx *abi.Context, op bytecode.Op, a, b Value) bool {
	const limit = maxBigIntBits / bits.UintSize
	var v Value
	var err error
	switch {
	case !a.IsBigInt() || !b.IsBigInt() || r.meter != nil:
		return false
	case a.isShortBig() && b.isShortBig() || op != bytecode.OpAdd && op != bytecode.OpSub && op != bytecode.OpMul:
		if !r.jitBigArithSafe(op, a, b) {
			return false
		}
		v, err = r.jitBigOp(op, a, b)
	case op == bytecode.OpMul && r.jitBigWords(a)+r.jitBigWords(b) <= limit, op != bytecode.OpMul && max(r.jitBigWords(a), r.jitBigWords(b)) < limit:
		v, err = r.bigOp(op, a, b)
	default:
		return false
	}
	if err != nil {
		return false
	}
	if rel := uint8(ctx.GoOp >> abi.GoOpKindShift); rel != 0 {
		r.jitBigRelease(ctx, v, a, b)
	}
	*jitGoKept(ctx) = v
	return true
}

// jitBigOp is op of a and b, two BigInts, as the interpreter makes it,
// without its conversions, which a BigInt needs none of.
func (r *Runtime) jitBigOp(op bytecode.Op, a, b Value) (Value, error) {
	if a.isShortBig() && b.isShortBig() {
		if v, ok := r.shortArith(op, a, b); ok {
			return v, nil
		}
	}
	switch op {
	case bytecode.OpBitAnd, bytecode.OpBitOr, bytecode.OpBitXor, bytecode.OpShl, bytecode.OpShr:
		v, _, err := r.bigBitwise(op, a, b)
		return v, err
	}
	return r.bigOp(op, a, b)
}

// jitConcatOperand reports whether v, joined to a string, is converted
// without running anything or throwing: a primitive jitPlainOperand takes,
// or a BigInt whose digits are far fewer than a string may have.
func (r *Runtime) jitConcatOperand(v Value) bool {
	return r.jitPlainOperand(v) || v.IsBigInt() && r.jitBigWords(v) <= jitConcatBigWords
}

// jitConcatBigWords bounds the words of a BigInt joined to a string from
// native code: some 300,000 digits.
const jitConcatBigWords = 1 << 14

// jitAddOperand reports whether v, added to other, is converted without
// running anything or throwing (jitPlainOperand): a BigInt too, added to a
// string -- with a number it throws -- its digits and the string's well
// within a string's length.
func (r *Runtime) jitAddOperand(v, other Value) bool {
	if r.jitPlainOperand(v) {
		return true
	}
	return other.IsString() && r.jitConcatOperand(v) && r.strLen(other.String()) < maxStringLength-64-jitConcatBigWords*20
}

// jitComparable reports whether a relational comparison converts v
// without a conversion that may throw or call anything: a primitive, a
// BigInt too, that is no symbol.
func (r *Runtime) jitComparable(v Value) bool {
	return r.jitPlainOperand(v) || v.IsBigInt()
}

// jitArithOp is the bytecode operator of ir's arithmetic, bitwise or shift
// operator op.
func jitArithOp(op ir.Operator) (bytecode.Op, bool) {
	switch op {
	case ir.Add:
		return bytecode.OpAdd, true
	case ir.Sub:
		return bytecode.OpSub, true
	case ir.Mul:
		return bytecode.OpMul, true
	case ir.Div:
		return bytecode.OpDiv, true
	case ir.Mod:
		return bytecode.OpMod, true
	case ir.Pow:
		return bytecode.OpPow, true
	case ir.BitAnd:
		return bytecode.OpBitAnd, true
	case ir.BitOr:
		return bytecode.OpBitOr, true
	case ir.BitXor:
		return bytecode.OpBitXor, true
	case ir.Shl:
		return bytecode.OpShl, true
	case ir.Shr:
		return bytecode.OpShr, true
	}
	return 0, false
}

// jitBigArithSafe reports whether op of a and b, both BigInts, throws
// nothing, so that Go makes it from native code (ssa.GoAdd, GoArith):
// making an error may call anything (a getter of Error.stackTraceLimit).
// No result past maxBigIntBits, no division by zero, no memory limit (a
// meter) -- the checks bigArith and bigBitwise make, made before.
func (r *Runtime) jitBigArithSafe(op bytecode.Op, a, b Value) bool {
	if !a.IsBigInt() || !b.IsBigInt() || r.meter != nil {
		return false
	}
	const limit = maxBigIntBits / bits.UintSize
	switch op {
	case bytecode.OpAdd, bytecode.OpSub:
		return max(r.jitBigWords(a), r.jitBigWords(b)) < limit
	case bytecode.OpMul:
		return r.jitBigWords(a)+r.jitBigWords(b) <= limit
	case bytecode.OpDiv, bytecode.OpMod:
		// A BigInt on the heap is never zero.
		return !b.isInt64Big() || b.int64Big() != 0
	case bytecode.OpPow:
		// Of an exponent that is no negative, and a power as many bits as
		// its base's times it at most, within the limit.
		if !b.isInt64Big() {
			return false
		}
		y := b.int64Big()
		return y >= 0 && y < maxBigIntBits && int64(r.jitBigWords(a)*bits.UintSize)*y <= maxBigIntBits
	case bytecode.OpBitAnd, bytecode.OpBitOr, bytecode.OpBitXor:
		return true
	case bytecode.OpShl, bytecode.OpShr:
		// Either way a shift by at most what keeps a left shift's result
		// within the limit.
		if !b.isInt64Big() {
			return false
		}
		y := b.int64Big()
		return y > -maxBigIntBits && y < maxBigIntBits && r.jitBigWords(a)*bits.UintSize+int(max(y, -y)) <= maxBigIntBits
	}
	return false
}

// jitBigWords bounds how many words a BigInt's magnitude has: two for one
// held in its value, of 50 bits, which are two words on a 32-bit machine.
// The limit is far enough, maxBigIntBits, that bounding it refuses little.
func (r *Runtime) jitBigWords(v Value) int {
	if v.isShortBig() {
		return 2
	}
	return int((*heap.HeapBigIntObj)(r.heap.Ptr(heap.Ref(v.heapBigInt()))).Aux32)
}

// ArrayProtos is ssa.AppendFeedback's: the realm's Array.prototype and
// Object.prototype, as a push the code makes natively checks them, where
// neither has an index in its table (jitStoreElem's walk up the chain,
// which native code's checks of their shapes stand for).
func (fb *jitFeedback) ArrayProtos() ([2]ssa.Holder, bool) {
	r := fb.r
	ap, op := r.proto.array, r.proto.object
	aps, ops := r.objShape(ap), r.objShape(op)
	// Only while the realm's no-elements protector holds, which the code
	// that takes them depends on (jit.SSACode's NoElements), as for a
	// push's (jitArrayProtos).
	if aps == nil || ops == nil || aps.loose || ops.loose || r.objProto(ap) != op || r.objProto(op) != 0 ||
		(r.objFlags(ap)&r.objFlags(op))&objElemsWatched == 0 || !r.objNoIndexKeys(ap) || !r.objNoIndexKeys(op) {
		return [2]ssa.Holder{}, false
	}
	k := fb.keep()
	k.shapes = append(k.shapes, r.rememberObj(ap), r.rememberObj(op))
	k.holders = append(k.holders, ap, op)
	return [2]ssa.Holder{{Object: uintptr(ap), Shape: uintptr(unsafe.Pointer(aps))},
		{Object: uintptr(op), Shape: uintptr(unsafe.Pointer(ops))}}, true
}

// HasCache is ssa.HasCacheFeedback's: where the realm has its hasCache,
// which lives as long as the realm does, and so for as long as any code of
// its; the cache itself goes and comes back (realm_caches.go).
func (fb *jitFeedback) HasCache() uintptr { return uintptr(unsafe.Pointer(&fb.r.has)) }

// KeyAtoms is ssa.KeyAtomsFeedback's: the runtime's keyAtoms, and its
// intStrings, made if it has none, both of which it keeps for as long as it
// lives, and so for as long as any code of its does.
func (fb *jitFeedback) KeyAtoms() (uintptr, uintptr) {
	r := fb.r
	if r.intStrings == nil {
		r.intStrings = new([1024]String)
	}
	return uintptr(unsafe.Pointer(&r.keyAtoms)), uintptr(unsafe.Pointer(r.intStrings))
}

// keyAtoms' and intStrings' layouts are what native code reads and writes
// (abi.KeyAtomSize).
var _ [0]struct{} = [unsafe.Sizeof(keyAtom{}) - abi.KeyAtomSize]struct{}{}

var _ [0]struct{} = [abi.KeyAtomSize - unsafe.Sizeof(keyAtom{})]struct{}{}

var _ [0]struct{} = [unsafe.Offsetof(keyAtom{}.s) - abi.KeyAtomString]struct{}{}

var _ [0]struct{} = [unsafe.Offsetof(keyAtom{}.atom) - abi.KeyAtomAtom]struct{}{}

var _ [0]struct{} = [abi.KeyAtomAtom - unsafe.Offsetof(keyAtom{}.atom)]struct{}{}

var _ [0]struct{} = [unsafe.Offsetof(keyAtom{}.none) - abi.KeyAtomNone]struct{}{}

var _ [0]struct{} = [abi.KeyAtomNone - unsafe.Offsetof(keyAtom{}.none)]struct{}{}

var _ [0]struct{} = [len(Runtime{}.keyAtoms) - 1<<abi.KeyAtomsBits]struct{}{}

var _ [0]struct{} = [1<<abi.KeyAtomsBits - len(Runtime{}.keyAtoms)]struct{}{}

var _ [0]struct{} = [keySlotMul - abi.KeyAtomsMul]struct{}{}

var _ [0]struct{} = [abi.KeyAtomsMul - keySlotMul]struct{}{}

var _ [0]struct{} = [unsafe.Offsetof(keyAtom{}.next) - abi.KeyAtomNext]struct{}{}

var _ [0]struct{} = [abi.KeyAtomNext - unsafe.Offsetof(keyAtom{}.next)]struct{}{}

var _ [0]struct{} = [keyAddrShift - abi.KeyAtomsAddrShift]struct{}{}

var _ [0]struct{} = [abi.KeyAtomsAddrShift - keyAddrShift]struct{}{}

var _ [0]struct{} = [keyWaysLog - abi.KeyAtomsWaysLog]struct{}{}

var _ [0]struct{} = [abi.KeyAtomsWaysLog - keyWaysLog]struct{}{}

var _ [0]struct{} = [keyAtomsBits - abi.KeyAtomsBits]struct{}{}

var _ [0]struct{} = [abi.KeyAtomsBits - keyAtomsBits]struct{}{}

var _ [0]struct{} = [atomIndexTag - abi.AtomIndexTag]struct{}{}

var _ [0]struct{} = [abi.AtomIndexTag - atomIndexTag]struct{}{}

var _ [0]struct{} = [len(*Runtime{}.intStrings) - abi.IntStrings]struct{}{}

var _ [0]struct{} = [abi.IntStrings - len(*Runtime{}.intStrings)]struct{}{}

// The number string cache's layout is what native code reads and writes
// (abi.NumberStrings), and a blank string's room what it makes a string in
// (abi.NumberStringRoom).
var _ [0]struct{} = [numberStringsSize - abi.NumberStrings]struct{}{}

var _ [0]struct{} = [abi.NumberStrings - numberStringsSize]struct{}{}

var _ [0]struct{} = [unsafe.Sizeof(numberStringEntry{}) - abi.NumberStringSize]struct{}{}

var _ [0]struct{} = [abi.NumberStringSize - unsafe.Sizeof(numberStringEntry{})]struct{}{}

var _ [0]struct{} = [unsafe.Offsetof(numberStringEntry{}.candidate) - abi.NumberStringCandidate]struct{}{}

var _ [0]struct{} = [abi.NumberStringCandidate - unsafe.Offsetof(numberStringEntry{}.candidate)]struct{}{}

var _ [0]struct{} = [unsafe.Offsetof(numberStringEntry{}.key) - abi.NumberStringKey]struct{}{}

var _ [0]struct{} = [abi.NumberStringKey - unsafe.Offsetof(numberStringEntry{}.key)]struct{}{}

var _ [0]struct{} = [unsafe.Offsetof(numberStringEntry{}.text) - abi.NumberStringText]struct{}{}

var _ [0]struct{} = [abi.NumberStringText - unsafe.Offsetof(numberStringEntry{}.text)]struct{}{}

var _ [0]struct{} = [len(jitNumberBlock{}.b) - abi.NumberStringRoom]struct{}{}

var _ [0]struct{} = [abi.NumberStringRoom - len(jitNumberBlock{}.b)]struct{}{}

// hasCache's layout is what native code reads (abi.HasEntrySize).
var _ [0]struct{} = [unsafe.Sizeof(hasEntry{}) - abi.HasEntrySize]struct{}{}

var _ [0]struct{} = [abi.HasEntrySize - unsafe.Sizeof(hasEntry{})]struct{}{}

var _ [0]struct{} = [unsafe.Offsetof(hasEntry{}.key) - abi.HasEntryKey]struct{}{}

var _ [0]struct{} = [unsafe.Offsetof(hasEntry{}.shape) - abi.HasEntryShape]struct{}{}

var _ [0]struct{} = [unsafe.Offsetof(hasEntry{}.proto) - abi.HasEntryProto]struct{}{}

var _ [0]struct{} = [unsafe.Offsetof(hasEntry{}.cell) - abi.HasEntryCell]struct{}{}

var _ [0]struct{} = [unsafe.Offsetof(hasEntry{}.has) - abi.HasEntryHas]struct{}{}

var _ [0]struct{} = [hasCacheBits - abi.HasCacheBits]struct{}{}

var _ [0]struct{} = [abi.HasCacheBits - hasCacheBits]struct{}{}

var _ [0]struct{} = [hasCacheMul - abi.HasCacheMul]struct{}{}

var _ [0]struct{} = [abi.HasCacheMul - hasCacheMul]struct{}{}

var _ [0]struct{} = [hasCacheWaysLog - abi.HasCacheWaysLog]struct{}{}

var _ [0]struct{} = [abi.HasCacheWaysLog - hasCacheWaysLog]struct{}{}

// WalkedCloseCell is where native code finds the validity cell that says
// closing an array walked in place runs nothing (arrayIterNoReturn): the
// runtime's arrayIterCell, whose first byte is its valid flag. Asked now,
// so that the code finds a cell from its first run if there is one.
func (fb *jitFeedback) WalkedCloseCell() uintptr {
	fb.r.arrayIterNoReturn()
	return uintptr(unsafe.Pointer(&fb.r.arrayIterCell))
}

// A protoCell's valid flag is its first byte, which native code reads
// (WalkedCloseCell).
var _ [0]struct{} = [unsafe.Offsetof(protoCell{}.valid)]struct{}{}

// jitInstr is an operation a call of Go makes (jitGoCallInstr): an
// opcode of the shared vocabulary and its operands, as op.go documents
// them for the opcode.
type jitInstr struct {
	Op bytecode.Op
	A  uint32
	B  uint32
}

// jitGoCallInstr is the call a call of Go makes (abi.Context's GoOp, which
// native code writes): its operation, a call for one that is register code's
// instruction at the call's PC, or a part of one, and how many operands it
// takes (abi.GoCallOperands).
func jitGoCallInstr(op uint64) (jitInstr, int) {
	in := jitInstr{Op: bytecode.OpCall, A: uint32(op>>abi.GoOpArgcShift) & 0xff}
	switch op >> abi.GoOpKindShift & 0xff {
	case abi.GoCallMethod:
		in.Op = bytecode.OpCallMethod
	case abi.GoCallNew:
		in.Op = bytecode.OpNew
	case abi.GoCallStep:
		// A loop's step.
		in = jitInstr{Op: bytecode.OpIterNextOrJump}
	case abi.GoCallFill:
		// A destructuring's step.
		in = jitInstr{Op: bytecode.OpIterStep}
	case abi.GoCallForOf:
		// A cursor made, of the iterable.
		in = jitInstr{Op: bytecode.OpForOfStart}
	case abi.GoCallForIn:
		// A for...in's cursor made, of the object.
		in = jitInstr{Op: bytecode.OpForInStart}
	case abi.GoCallRest:
		// A destructuring's rest element.
		in = jitInstr{Op: bytecode.OpIterRest}
	case abi.GoCallGet:
		// A property's read, which the instruction at the call's PC says
		// (jitRegPropertyMade).
		in = jitInstr{Op: bytecode.OpGetProp, A: uint32(op >> abi.GoOpIndexShift)}
	case abi.GoCallSet:
		in = jitInstr{Op: bytecode.OpSetProp, A: uint32(op >> abi.GoOpIndexShift)}
	case abi.GoCallTypeOf:
		in = jitInstr{Op: bytecode.OpTypeOf}
	case abi.GoCallInstanceOf:
		in = jitInstr{Op: bytecode.OpInstanceOf}
	case abi.GoCallSuper:
		in.Op = bytecode.OpSuperCall
	case abi.GoCallForward:
		// f.apply(x, arguments), of f, apply and x (ssa.CallSite's
		// Forward): the frame's arguments are f's.
		in = jitInstr{Op: bytecode.OpApplyArguments}
	case abi.GoCallOp:
		// An operation's opcode and its A.
		in = jitInstr{Op: bytecode.Op(op >> abi.GoOpIndexShift), A: uint32(op >> (abi.GoOpIndexShift + 8))}
	}
	return in, abi.GoCallOperands(op)
}

// jitClearArgs clears the operands a call of Go put past the VM stack's
// top, from top to sp, so that they keep nothing: a few, each a plain
// store, which clear's call of the runtime costs more than.
func jitClearArgs(stack []Value, top, sp int) {
	for i := top; i < sp; i++ {
		stack[i] = 0
	}
}

// jitGoArg is a call of Go's operand i (abi.Context's GoArgs).
func jitGoArg(ctx *abi.Context, i int) Value {
	return Value(ctx.GoArgs[i].Num)
}

// jitGoObjArg is jitGoArg's object, or 0 where it is none.
func jitGoObjArg(ctx *abi.Context, i int) Object {
	if v := Value(ctx.GoArgs[i].Num); v.IsObject() {
		return v.Object()
	}
	return 0
}

// jitGoHeldObj is the object in operand i of a call of Go whose operand is
// always one, which native code writes as it holds it: untagged, or tagged
// where it holds the value (mir's storeGoArgAddr).
func (r *Runtime) jitGoHeldObj(ctx *abi.Context, i int) Object {
	if o := jitGoObjArg(ctx, i); o != 0 {
		return o
	}
	return Object(abi.UntagRef(ctx.GoArgs[i].Num, uint64(r.heap.Base())))
}

// jitGoStrArg is jitGoArg's string, or 0 where it is none.
func jitGoStrArg(ctx *abi.Context, i int) String {
	if v := Value(ctx.GoArgs[i].Num); v.IsString() {
		return v.String()
	}
	return 0
}

// jitClearGoArgs has all of ctx.GoArgs name nothing, in a checked heap by a
// word that a collection which takes one for a value panics at (jitSpentArg).
// A call of Go an instruction makes whole (ssa.GoCall) does it as it ends in a
// checked heap alone. In any other its operands stay where they are, as those
// of every other call of Go do, and of one that throws or is refused: no
// collection takes them for values once the call is over (jitGoArgsHeld), and
// each clears them before it frees anything (scrubJITContext), so that what
// stands there never names what has been freed.
func jitClearGoArgs(ctx *abi.Context) {
	spent := abi.GoArg{Num: (*Runtime)(ctx.Host).jit.spentArg}
	for i := range ctx.GoArgs {
		ctx.GoArgs[i] = spent
	}
}

// jitGoArgsInto copies n operands from ctx.GoArgs[i:] into buf and returns
// buf[:n] (or nil when n <= 0). Falls back to make only when n > len(buf).
func jitGoArgsInto(ctx *abi.Context, buf []Value, i, n int) []Value {
	if n <= 0 {
		return nil
	}
	out := buf
	if n > len(out) {
		out = make([]Value, n)
	} else {
		out = out[:n]
	}
	for k := range n {
		out[k] = Value(ctx.GoArgs[i+k].Num)
	}
	return out
}

// jitLeafArgs is the arguments of a leaf's call from native code: the n
// operands from the ith of ctx's GoArgs, which lie there two words apart, one
// alone where it lies and more put together in the JIT's own words. A leaf
// calls no script, so that nothing collects and no other leaf's call is made
// before it returns, and none keeps its arguments.
func (r *Runtime) jitLeafArgs(ctx *abi.Context, i, n int) []Value {
	if n <= 1 {
		if n <= 0 {
			return nil
		}
		return jitGoArgsView(ctx, i)
	}
	if n == 2 {
		// Most, with no loop.
		out, from := &r.jit.leafArgs, (*[2]abi.GoArg)(ctx.GoArgs[i:])
		out[0], out[1] = from[0].Num, from[1].Num
		return (*[2]Value)(unsafe.Pointer(out))[:] // elems: the JIT state's, no object's
	}
	out := r.jit.leafArgs[:n]
	for k, from := 0, ctx.GoArgs[i:i+n]; k < len(from) && k < len(out); k++ {
		out[k] = from[k].Num
	}
	return unsafe.Slice((*Value)(unsafe.Pointer(&out[0])), n) // elems: the JIT state's, no object's
}

// jitArgsInto copies the first n of ctx.Args into buf and returns buf[:n]
// (or nil when n <= 0). Falls back to make only when n > len(buf).
func jitArgsInto(ctx *abi.Context, buf []Value, n int) []Value {
	if n <= 0 {
		return nil
	}
	out := buf
	if n > len(out) {
		out = make([]Value, n)
	} else {
		out = out[:n]
	}
	for k := range n {
		out[k] = Value(ctx.Args[k].Num)
	}
	return out
}

// jitRootArgsInto copies the first n of ctx.Ins().RootArgs into buf and
// returns buf[:n] (or nil when n <= 0). Falls back to make only when n > len(buf).
func jitRootArgsInto(ctx *abi.Context, buf []Value, n int) []Value {
	if n <= 0 {
		return nil
	}
	ra := &ctx.Ins().RootArgs
	out := buf
	if n > len(out) {
		out = make([]Value, n)
	} else {
		out = out[:n]
	}
	for k := range n {
		out[k] = Value(ra[k].Num)
	}
	return out
}

// jitInlineLeft counts an exit from the callee inlined at pc, or from its
// call's checks: after jitInlineExits the call is not inlined but made
// natively, if the callee's code allows it, and the code is compiled
// again.
//
// The counts are kept in lists made anew, never written in place, as every
// write of the learned calls is (TestJITLearnedListsPersist): a snapshot's
// copy of a list, which a worker reads, holds its header. A call's count
// stops at jitInlineExits, so that a list is made anew at most so often for
// each of its calls.
func (r *Runtime) jitInlineLeft(e *jitEntry, pc int) {
	own := false
	for i := range e.nativeCalls {
		// A loop's callback inlined in it (jitFeedback's callbackInline),
		// called natively once it has left too often.
		if x := &e.nativeCalls[i]; int(x.pc) == pc && x.forEach && !x.cbLeft {
			if !own {
				e.nativeCalls, own = slices.Clone(e.nativeCalls), true
				x = &e.nativeCalls[i]
			}
			if x.exits++; x.exits >= jitInlineExits {
				x.cbLeft, e.inlineReopt = true, true
			}
		}
	}
	own = false
	for i := range e.inlines {
		if x := &e.inlines[i]; int(x.pc) == pc && !jitHintHas(e.notInline, x.pc, &e.hintSteps) {
			if !own {
				e.inlines, own = slices.Clone(e.inlines), true
				x = &e.inlines[i]
			}
			if x.exits++; x.exits >= jitInlineExits {
				jitHintInsert(&e.notInline, x.pc, &e.hintSteps)
				if e.callSites != nil {
					e.callSites[pc] = jitCallDone
					if cl := x.closure(); (x.object() != 0 || x.byCode) && cl != nil && cl.reg != nil {
						// A construction's with its pool. A callee inlined
						// by its closure alone, as register code's inlined
						// levels are learned, has no object to be called
						// natively by: its call is the generic one, which
						// regCallTargets had met as a native call of no
						// object and crashed on.
						e.took()
						e.nativeCalls = append(e.nativeCalls, jitInline{pc: x.pc, cl: x.cl, obj: x.obj, pool: x.pool, tmpl: x.tmpl, byCode: x.byCode})
						e.callSites[pc] = jitCallNative
					}
				}
				e.inlineReopt = true
			}
		}
	}
}

// jitInlineDepth is how many levels of calls are inlined: a callee, the
// calls it makes, theirs (ssa's maxInlineDepth).
const jitInlineDepth = 3

// jitCallee is a function object a call calls, and its closure.
type jitCallee struct {
	o  Object
	cl *closure
}

// jitCountAt is how many of calls are at pc, their targets alive or
// learned by their code (jitInline's learned).
func jitCountAt(calls []jitInline, pc int) int {
	n := 0
	for i := range calls {
		if x := &calls[i]; int(x.pc) == pc && x.learned() {
			n++
		}
	}
	return n
}

// jitCallableClosure is o and its closure, if a call in cl's code may make
// it natively or inline it, as jitRegCalled has a callee; or nil.
func (r *Runtime) jitCallableClosure(cl *closure, o Object) (Object, *closure) {
	return r.jitClosureFor(cl, o, false)
}

// jitClosureFor is jitCallableClosure for a call, or for a construction
// (jitNativeTargetOf).
func (r *Runtime) jitClosureFor(cl *closure, o Object, construct bool) (Object, *closure) {
	fd := r.objFn(o)
	if !r.jitNativeTargetOf(fd, cl, construct) {
		return 0, nil
	}
	return o, fd.closure
}

// jitNativeTargetOf reports whether native code of cl's may call fd's
// function, or construct with it: one of the script's, unbound, no
// generator's or async function's template, of cl's realm and scope; and
// a class's constructor only for a construction, as a call of one throws,
// which Go does -- a call, through call or apply too, had run its body.
func (r *Runtime) jitNativeTargetOf(fd *funcData, cl *closure, construct bool) bool {
	return fd != nil && fd.native == nil && !fd.bound && fd.closure != nil && !isGeneratorTemplate(fd.closure.fn) && fd.closure.realm == r.Realm &&
		fd.closure.scope() == cl.scope() && (construct || !isClassConstructorKind(fd.closure.fn.Kind))
}

// jitChainReads is how many reads a chain from a global follows: the global
// and the properties after it, Flog.RayTracer.Vector's three, and the five
// of Flog.RayTracer.Vector.prototype.subtract, a method's, with one to
// spare.
const jitChainReads = 6

// jitGlobalValue is the value of the global name, as a read of it in cl's
// code finds it now: the global object's data property of the name -- or
// the script's lexical binding that shadows it, in the realm's global
// scope -- looked up, not through the read's cache, which native code
// that reads it never fills.
func (r *Runtime) jitGlobalValue(cl *closure, name Atom) (Value, bool) {
	h := cl.scope()
	if h != 0 && r.objValn(r.globalLex) != 0 && r.lexShadows(name) {
		if !r.isGlobalScope(h) {
			return Undefined, false
		}
		h = r.globalLex
	}
	if h == 0 {
		return Undefined, false
	}
	prop := r.objGetOwnVisible(h, name)
	if !prop.ok() || prop.flags()&propAccessor != 0 || prop.value().IsUninitialized() {
		return Undefined, false
	}
	return prop.value(), true
}

// jitKeyedClass reports whether o's elements by a number Go reads from
// native code where an array's are not (ssa.GoIndex, jitKeyedRead): an
// ordinary object's, and an arguments object's: an unmapped one's, whose
// reads by an index it has are native code's own once learned
// (jitArgsRead), and a mapped one's, whose elements are its function's
// parameters; and an array's whose elements are all in its table, as a
// frozen one's are, a tagged template's strings among them. One with some of
// them apart meets those as odd keys (jitRegOddKeySeen).
func (r *Runtime) jitKeyedClass(o Object) bool {
	cls := r.objClass(o)
	return cls == ClassObject || cls == ClassArguments || cls == ClassArray && r.objFlags(o)&objHasSparseElements != 0 && len(r.objElems(o)) == 0
}

// jitKeyedRead is o[k] where reading it runs nothing (ssa.GoIndex): an
// object's data property by a string key, which the realm's shared
// property cache finds -- no getter, no proxy, no class that answers keys
// itself -- or a dense array's element, or an arguments object's, or a
// typed array's, by an integer, or a plain index held or absent along an
// ordinary prototype chain (indexData), or a primitive's property by a
// name (jitPrimitiveKeyedRead); and false for any other, which Go reads
// after an exit.
func (r *Runtime) jitKeyedRead(o, k Value) (Value, bool) {
	if !o.IsObject() {
		return r.jitPrimitiveKeyedRead(o, k)
	}
	obj := o.Object()
	if k.IsNumber() {
		kf := k.Number()
		i := uint32(kf)
		h := r.head(obj)
		if el := r.headElems(h); float64(i) == kf && uint(i) < uint(len(el)) {
			if v := el[i]; !isHole(v) {
				if headFlags(h)&objMappedArguments != 0 {
					if u := r.objArgumentBinding(obj, i); u != 0 {
						// The parameter's, as getElem reads it.
						return r.getUpval(u), true
					}
				}
				return v, true
			}
		}
		if headClass(h) == ClassTypedArray {
			t := r.headTyped(h)
			if i, ok := typedElemIndex(kf); ok && t != nil {
				return t.getElem(i), true
			}
			return Undefined, false
		}
		if float64(i) != kf || i >= atomIndexTag {
			return Undefined, false
		}
		return r.indexData(obj, i)
	}
	// A string's name or a symbol, found as it is: no conversion runs
	// anything, and no atom is made -- a key no atom has is no property's.
	a, ok, named := r.jitKeyName(k)
	if !named {
		return Undefined, false
	}
	if !ok {
		// A name no atom has, which no property has: undefined, if
		// nothing up the chain could answer it itself.
		if r.jitAbsentKey(obj, 0, false) {
			return Undefined, true
		}
		return Undefined, false
	}
	if a.IsIndex() {
		// A canonical index's name, "44": the element its number names,
		// read as by the number -- as V8's keyed loads take a string's
		// array index -- where a table of tokens indexed by the strings a
		// keyword table answers had left native code at every read.
		return r.jitKeyedRead(o, Uint32(a.Index()))
	}
	if v, ok := r.sharedProp(obj, a, false); ok {
		return v, true
	}
	if r.jitAbsentKey(obj, a, true) {
		return Undefined, true
	}
	// One the shared cache does not keep: a dictionary's own.
	return r.jitTableRead(obj, a)
}

// jitKeyName is the atom of key k, a string or a symbol, and whether it
// has one, made for neither; named is false for any other key.
func (r *Runtime) jitKeyName(k Value) (a Atom, ok, named bool) {
	if k.IsSymbol() {
		a, ok = r.atoms.ofSymbol(k.Symbol())
		return a, ok, true
	}
	if !k.IsString() {
		return 0, false, false
	}
	var n propertyName
	if err := r.toPropertyName(k, &n); err != nil {
		return 0, false, false
	}
	if !n.hasAtom {
		a, ok = n.lookup(r)
		return a, ok, true
	}
	return n.atom, true, true
}

// jitPrimitiveKeyedRead is o[k] of a string, a number or a boolean o by k,
// a symbol or a string that names no index, where reading it runs nothing: a string's
// length, or the plain data property its realm's prototype's chain holds
// (jitTableRead), as the interpreter finds it (protoOfPrimitive); false
// for any other, an index -- a string's character, which native code
// reads where the site met strings by numbers -- among them. Refused, a
// read of a name on a string, source-map's aChunk[isSourceNode] of every
// chunk, had left native code at every read.
func (r *Runtime) jitPrimitiveKeyedRead(o, k Value) (Value, bool) {
	if !o.IsString() && !o.IsNumber() && !o.IsBool() {
		return Undefined, false
	}
	a, ok, named := r.jitKeyName(k)
	if !named {
		return Undefined, false
	}
	proto := r.protoOfPrimitive(o)
	switch {
	case proto == 0:
		return Undefined, false
	case !ok:
		// A name no atom has, which no property has, nor is an index
		// (atomTable's lookup): String.prototype's own keys past its
		// table are its indices and length.
		if p := proto; r.objClass(p) == ClassStringWrapper {
			proto = r.objProto(p)
		}
		if proto == 0 || r.jitAbsentKey(proto, 0, false) {
			return Undefined, true
		}
		return Undefined, false
	case a.IsIndex():
		return Undefined, false
	case a == atomLength && o.IsString():
		return Int(r.strLen(o.String())), true
	}
	if r.objClass(proto) == ClassStringWrapper {
		// String.prototype, a String object of "", whose keys of its own
		// past its table are its indices and length, which a is not.
		if r.ensureShape(proto); r.objShape(proto) == nil || a == atomLength {
			return Undefined, false
		}
		if j := r.objFindOwn(proto, a); j >= 0 {
			if r.objShape(proto).keys[j].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
				return Undefined, false
			}
			return r.objVals(proto)[j], true
		}
		if proto = r.objProto(proto); proto == 0 {
			return Undefined, true
		}
	}
	return r.jitTableRead(proto, a)
}

// jitTableRead reads a named data property along a chain whose tables
// answer it without running script. indexData handles numeric keys.
// The global object keeps bindings beside its table.
func (r *Runtime) jitTableRead(o Object, a Atom) (Value, bool) {
	for h, depth := o, 0; h != 0; h, depth = r.objProto(h), depth+1 {
		hcls := r.objClass(h)
		if depth > maxChainDepth || !shapeClass(hcls) || h == r.global {
			return Undefined, false
		}
		// A dictionary's table -- its loose layout, which no cache
		// remembers (cacheShape) -- is its table as much as a layout's:
		// refused for it, a null-prototype object used as a map, read by
		// keys it has, had left native code at every read (Web Tooling's
		// chai, its flags; lebab, a table of fields).
		if r.ensureShape(h); r.objShape(h) == nil {
			return Undefined, false
		}
		if r.objSynthesizes(h, a) {
			return Undefined, false
		}
		if j := r.objFindOwn(h, a); j >= 0 {
			if r.objShape(h).keys[j].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
				return Undefined, false
			}
			return r.objVals(h)[j], true
		}
	}
	return Undefined, true
}

// jitHas is key in obj, as the interpreter answers it, where answering it
// runs nothing and throws nothing (ssa.GoHas): an object none of whose
// chain is a proxy, whose has trap would run, or a module namespace, which
// a key may make evaluate a deferred module, by a key that is no object,
// whose conversion would call its toString or Symbol.toPrimitive. Any
// other -- a right operand that is no object, which throws, included -- it
// refuses (ok false), and Go makes it after an exit.
func (r *Runtime) jitHas(key, obj Value) (has, ok bool) {
	if !obj.IsObject() || key.IsObject() {
		return false, false
	}
	o := obj.Object()
	if r.objFlags(o)&objPolyProto != 0 {
		// An object that keeps its prototype in its table, whose layout
		// says none, matches no entry native code's probe of hasCache
		// reads (mir's keyedHas reads the layout's prototype): asked again
		// by a key hasCache has, it is given a layout of its own holding
		// its prototype, as the interpreter's in gives it (hasCached), which
		// the entry hasNote then makes for it matches. Without this a loop
		// asking of such an object called here at every turn.
		if has, ok := hasCached(r, key, o); ok {
			return has, true
		}
	}
	if has, ok := hasQuick(r, key, o); ok {
		// Plain objects and arrays, which hold what they have.
		return has, true
	}
	for p, depth := o, 0; p != 0; p, depth = r.objProto(p), depth+1 {
		pcls := r.objClass(p)
		if depth > maxChainDepth || pcls == ClassProxy || pcls == ClassModuleNamespace {
			return false, false
		}
	}
	// A primitive's name, converted with nothing called: a number's, a
	// string's or a symbol's as it is, and a boolean's, null's,
	// undefined's or a BigInt's string.
	var n propertyName
	if err := r.toPropertyName(key, &n); err != nil {
		return false, false
	}
	k, known := r.keyFor(o, &n)
	if !known {
		// A name no atom has, which no property has.
		return false, true
	}
	has, err := r.hasPropErr(o, k)
	return has, err == nil
}

// jitDelete is delete obj[key], as the interpreter makes it (regDelete:
// toPropertyName, keyFor, deleteProp), where making it runs
// nothing and throws nothing (ssa.GoDelete): an object that is no proxy,
// whose deleteProperty trap would run, no module namespace, which a key
// may make evaluate a deferred module, and none whose own properties a
// class synthesizes -- a typed array's elements, a string wrapper's
// characters -- or ties to a binding -- a mapped arguments object's
// parameters -- and not a global object, whose binding the code that asks
// may take to be constant (globalCells), by a key that is no object, whose
// conversion would call its toString or Symbol.toPrimitive. An ordinary object's own
// configurable property is removed, its shape changed as the interpreter's
// deletion changes it; an array's element becomes a hole, its length
// unchanged; a property absent is gone already. Any other -- a base that
// is no object, which throws or converts, included -- it refuses (ok
// false), and Go makes it after an exit. So does a property
// strict code cannot delete, which throws: deleted as sloppy code deletes
// it, a property that cannot be deleted stays, nothing changed, and the
// interpreter's deletion throws after the exit.
func (r *Runtime) jitDelete(obj, key Value, strict bool) (gone, ok bool) {
	if !obj.IsObject() || key.IsObject() {
		return false, false
	}
	o := obj.Object()
	h := r.head(o)
	ocls := headClass(h)
	switch ocls {
	case ClassProxy, ClassModuleNamespace, ClassTypedArray, ClassStringWrapper:
		return false, false
	}
	if headFlags(h)&(objMappedArguments|objGlobalBindings) != 0 {
		return false, false
	}
	// A primitive's name, converted with nothing called, as jitHas's.
	var n propertyName
	if err := r.toPropertyName(key, &n); err != nil {
		return false, false
	}
	k := n.atom
	if !n.hasAtom {
		var known bool
		if k, known = r.keyFor(o, &n); !known {
			// A name no atom has, which no property has: deleting it succeeds.
			return true, true
		}
	}
	s := r.headShape(h)
	if s != nil && !s.unique && !s.loose && s.parent != nil && s.key == k {
		// The key last added to a shared layout, which the object goes back
		// from (dropLast).
		if headFlags(h)&objInlineProps == 0 && jitApartBreaks(s.parent) {
			// With its values apart, to a layout code relies on
			// (jitAddApart).
			return false, false
		}
		if ocls == ClassObject && !k.IsIndex() && s.flags&propConfigurable != 0 {
			// An ordinary object's, whose delete asks nothing else.
			r.objDropLast(o, h, s)
			return true, true
		}
	}
	if s != nil && s.side != nil && s.side.info != nil && r.jitDeleteBreaks(o, k) {
		// A prototype's, whose layout code depends on, which may be the
		// code that asks (jitWriteBreaks): the interpreter's, at the code's
		// exit. Such a layout has a cell, which few others have: told here,
		// where a call at each delete was a twentieth of it.
		return false, false
	}
	gone, err := r.deleteProp(o, k, false)
	if err != nil || !gone && strict {
		return false, false
	}
	return gone, true
}

// jitAbsentKey reports whether o's property of a name -- a, or, named
// false, a name no atom has -- is absent from o and from every object up
// its chain, each an ordinary object whose properties are its table's,
// none answering the name itself (synthesized): reading it is undefined,
// with nothing run. A table of strings read by keys it does not have --
// Typescript's StringHashTable, this.table[key] -- had left native code at
// each such read; V8's keyed loads answer a name nothing has through its
// chain's validity cell. Dictionary objects, as such tables become, are
// searched as any are (findOwn).
func (r *Runtime) jitAbsentKey(o Object, a Atom, named bool) bool {
	for depth := 0; o != 0; depth++ {
		h := r.head(o)
		s, cls := r.headShape(h), headClass(h)
		if depth > maxChainDepth || !shapeClass(cls) || named && (cls != ClassObject && r.objSynthesizes(o, a) || s.find(int(r.refs.PropsLen(h)), a) >= 0) {
			return false
		}
		o = r.headProto(h, s)
	}
	return true
}

// jitUpvalueCells is the function o, a closure of cl's code, whose captured
// bindings' cells an inlined frame of it reads (ssa.InlineSite's Upvalues), or
// 0 where it has none.
func jitUpvalueCells(o Object, cl *closure) uintptr {
	if len(cl.fn.Upvalues) == 0 {
		return 0
	}
	return uintptr(o)
}

// jitGlobalEpochs is the most changes of the global object's bindings
// (shapeTree's globalEpoch) after which a global's read is still compiled
// to check the count alone: a program that keeps deleting globals or
// declaring lexical bindings has each such read check the binding itself,
// rather than leave its code at every change.
const jitGlobalEpochs = 64

// jitLoopLocals is how many of a loop's slots Go goes on from (ssa's
// loopLocals): the array, the callback, this -- reduce's accumulator --
// the index, the length, the array map or filter makes, the element filter
// or find gave the callback, and its result, uninitialized if none yet.
const jitLoopLocals = 8

// jitSortLocals is how many slots a sort's loop has (ssa's sortLocals):
// the array and the comparator, which Go sorts again from, and the merge
// sort's own, which it clears.
const jitSortLocals = 9

// jitLoopFinishAt finishes the loop whose slots begin at at in the VM's
// stack, f's pc past its call fpc meanwhile: past the register frame's
// window and scratch slots (jitRegLoopFinish).
func (r *Runtime) jitLoopFinishAt(f *frame, at int, fpc uint32, loop uint64, after bool, v Value, err error) (Value, error) {
	slots := r.stack[at : at+jitLoopLocals]
	arr, cb, this, k, n, out, elem, res := slots[0], slots[1], slots[2], slots[3], slots[4], slots[5], slots[6], slots[7]
	clear(slots)
	if err != nil || r.stopped != nil {
		// A throw ends it, as Go's forEach ends at its callback's.
		return v, err
	}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.heap.PinValue(heap.Value(arr))
	r.heap.PinValue(heap.Value(cb))
	thisH := r.heap.PinValue(heap.Value(this))
	r.heap.PinValue(heap.Value(out))
	r.heap.PinValue(heap.Value(elem))
	r.heap.PinValue(heap.Value(res))
	r.heap.PinValue(heap.Value(v))
	elH := r.heap.PinValue(heap.Value(Undefined))
	resH := r.heap.PinValue(heap.Value(Undefined))
	fe := r.jitLoopFn(int(loop >> 32))
	typed := int(loop>>32)&abi.LoopTyped != 0
	kind := int(loop>>32) & abi.LoopKindMask
	if kind == abi.LoopSort {
		// A sort's exit, anywhere in it: Go sorts the array again from the
		// first, as the built-in sorts it. Nothing the code did shows --
		// its comparator does nothing a call made again could tell apart
		// (jitRegSortComparator), and the array is as it was until the copy
		// the code sorted is written back, which it is in one call of Go
		// after the last comparison (ssa's sortCall).
		if fe == 0 || !arr.IsObject() {
			panic("jit: a sort's slots are not a built-in's")
		}
		clear(r.stack[at+jitLoopLocals : at+jitSortLocals])
		r.jit.loopsFinished++
		r.jit.sortsRestarted++
		f.pc = fpc
		fd := r.objFn(fe)
		if err := r.nativeFrame(fe, fd, arr, []Value{cb}, Undefined); err != nil {
			return Undefined, err
		}
		defer func() { r.frameDepth-- }()
		return r.callNative(fd, arr, []Value{cb})
	}
	makes := kind == abi.LoopMap || kind == abi.LoopFilter
	var t *typedArrayData
	if typed {
		t, _ = r.objData(arr.Object()).(*typedArrayData)
	}
	if fe == 0 || !arr.IsObject() || !k.IsNumber() || !n.IsNumber() || makes && !out.IsObject() || typed && t == nil {
		panic("jit: a loop's slots are not a built-in's")
	}
	if !after && !res.IsUninitialized() {
		// An exit after the callback's call: its result the loop's.
		after, v = true, res
	}
	from := int64(k.Number())
	r.jit.loopsFinished++
	f.pc = fpc
	// The built-in's frame, as Go's has one (nativeFrame), which a stack
	// trace of what the callback throws shows.
	if err := r.nativeFrame(fe, r.objFn(fe), arr, []Value{cb, this}, Undefined); err != nil {
		return Undefined, err
	}
	defer func() { r.frameDepth-- }()
	a := &arrayLike{r: r, o: arr.Object(), n: int64(n.Number())}
	var o *arrayOut
	var mapped *typedArrayData
	switch {
	case typed && kind == abi.LoopMap:
		// The typed array of the length GoNewArray made, its elements
		// stored at their indices, as %TypedArray%.prototype.map stores
		// them.
		mapped, _ = r.objData(out.Object()).(*typedArrayData)
		if mapped == nil {
			panic("jit: a typed array's map has no typed array")
		}
	case makes:
		// The loop's array, of the realm's species, as GoNewArray made it:
		// a typed array's filter's, the elements it kept.
		o = &arrayOut{r: r, o: out.Object(), plain: true, n: int64(len(r.objElems(out.Object())))}
	}
	// use is what the built-in does with the callback's result res at index
	// i, of element el: whether it is done, and its result then.
	use := func(i int64, el, res Value) (bool, Value, error) {
		switch kind {
		case abi.LoopReduce:
			this = res
			thisH.Set(r.heap, heap.Value(this))
		case abi.LoopMap:
			if mapped != nil {
				// A write past the end of a result that has since shrunk is
				// dropped, as any such write is.
				if err := r.setElem(mapped, int(i), res); err != nil {
					return true, Undefined, err
				}
				break
			}
			if err := o.push(r, res); err != nil {
				return true, Undefined, err
			}
		case abi.LoopFilter:
			if res.Truthy() {
				if err := o.push(r, el); err != nil {
					return true, Undefined, err
				}
			}
		case abi.LoopSome:
			if res.Truthy() {
				return true, True, nil
			}
		case abi.LoopEvery:
			if !res.Truthy() {
				return true, False, nil
			}
		case abi.LoopFind:
			if res.Truthy() {
				return true, el, nil
			}
		case abi.LoopFindIndex:
			if res.Truthy() {
				return true, Float(float64(i)), nil
			}
		}
		return false, Undefined, nil
	}
	if after {
		if done, x, err := use(from, elem, v); done {
			return x, err
		}
		from++
	}
	// As Go's own: the arguments' list made once.
	var argv [4]Value
	for i := from; i < a.n; i++ {
		var el Value
		if typed {
			// As %TypedArray%.prototype's (builtins_typedarray.go): every
			// index, undefined where the view no longer has it.
			el = t.getElem(int(i))
		} else if kind == abi.LoopFind || kind == abi.LoopFindIndex {
			// A hole too, undefined.
			if el, err = a.get(r, i); err != nil {
				return Undefined, err
			}
		} else {
			var present bool
			if el, present, err = a.at(r, i); err != nil {
				return Undefined, err
			}
			if !present {
				if kind == abi.LoopMap {
					// A hole in the array stays a hole in map's.
					if err := o.pushHole(); err != nil {
						return Undefined, err
					}
				}
				continue
			}
		}
		elH.Set(r.heap, heap.Value(el))
		args, recv := argv[:3], this
		argv[0], argv[1], argv[2] = el, Float(float64(i)), arr
		if kind == abi.LoopReduce {
			args, recv = argv[:4], Undefined
			argv[0], argv[1], argv[2], argv[3] = this, el, Float(float64(i)), arr
		}
		res, err := r.callDirect(cb, recv, args)
		if err != nil {
			return Undefined, err
		}
		resH.Set(r.heap, heap.Value(res))
		if done, x, err := use(i, el, res); done {
			return x, err
		}
	}
	switch kind {
	case abi.LoopReduce:
		return this, nil
	case abi.LoopMap, abi.LoopFilter:
		switch {
		case mapped != nil:
			return out, nil
		case typed:
			// The typed array of the elements kept, of the species, as
			// the method makes it after its loop.
			kept := r.objElems(o.o)                                              // gcroot: an array that is pinned has them
			return r.fillTypedArrayLike(arr, t, kept[:min(int(o.n), len(kept))]) // elems: no script has o.o, which the loop has made
		}
		return o.value(), nil
	case abi.LoopSome:
		return False, nil
	case abi.LoopEvery:
		return True, nil
	case abi.LoopFindIndex:
		return Float(-1), nil
	}
	return Undefined, nil
}

// jitNewTypedResult is GoNewArray's for a typed array's map or filter
// (ssa.NewArrayTyped): map's result, a typed array of recv's type and the
// length n, as TypedArraySpeciesCreate makes it; filter's Array of no
// length, which its loop appends the elements it keeps to; and, with
// ssa.NewArrayFill, filter's result made of that Array, kept, as the
// method makes it after its loop. Each only where recv is a typed array a
// loop is made over (jitLoopTyped) whose species is its type's own
// constructor, as it was made (jitPlainTypedSpecies), so that making it
// runs nothing; anything else, and anything that would throw, is refused,
// for Go to make it after an exit.
func (r *Runtime) jitNewTypedResult(form int, recv, n Value) (Value, bool) {
	t := r.jitLoopTyped(recv)
	if t == nil || !r.jitPlainTypedSpecies(recv.Object(), t) {
		return Undefined, false
	}
	// The species its type's own constructor, which makes a view of a
	// buffer of its own, as one of the type is made here: with no frame,
	// which would be written over a native callee's level's, still to be
	// made (jitRegGoCallNested).
	made := func(length int) (Object, *typedArrayData, bool) {
		o, nt, err := r.newTypedArrayChecked(r.typedArrayProtoFor(t.kind), t.kind, int64(length))
		return o, nt, err == nil
	}
	switch {
	case form&ssa.NewArrayFill != 0:
		kept := r.plainArray(n)
		if kept == 0 {
			return Undefined, false
		}
		els := r.objElems(kept)
		if !t.kind.acceptsPrimitives(els) {
			return Undefined, false
		}
		o, nt, ok := made(len(els))
		if !ok {
			return Undefined, false
		}
		nt.storePrimitives(els)
		return Obj(o), true
	case form&ssa.NewArrayRoom != 0:
		if !n.IsNumber() || n.Number() != float64(t.count()) {
			return Undefined, false
		}
		o, _, ok := made(t.count())
		if !ok {
			return Undefined, false
		}
		return Obj(o), true
	}
	return Obj(r.newArrayOfLength(0)), true
}

// jitPlainTypedSpecies reports whether TypedArraySpeciesCreate of o, a
// typed array of t, makes one of its type's own constructor without
// running anything: o has no constructor of its own, its prototype's is
// the type's constructor, a data property, and that constructor's
// Symbol.species is %TypedArray%'s accessor as it was made -- as
// plainSpecies asks of an array.
func (r *Runtime) jitPlainTypedSpecies(o Object, t *typedArrayData) bool {
	proto := r.objProto(o)
	if proto == 0 || r.objFindOwn(o, atomConstructor) >= 0 {
		return false
	}
	ctor := r.typedArrayCtorFor(t.kind)
	if c := r.objGetOwn(proto, atomConstructor); !c.ok() || c.flags()&propAccessor != 0 || !c.value().IsObject() || c.value().Object() != ctor {
		return false
	}
	species := r.atoms.internSymbol(r.wellKnown.species)
	if r.objFindOwn(ctor, species) >= 0 || r.objProto(ctor) != r.typedArrayCtor || r.jitTypedSpecies == 0 {
		return false
	}
	sp := r.objGetOwn(r.typedArrayCtor, species)
	if !sp.ok() || sp.flags()&propAccessor == 0 {
		return false
	}
	g, _, ok := r.accessorOf(sp.value())
	return ok && g == r.jitTypedSpecies
}

// jitSortCopy is GoNewArray's for a sort native code makes (ssa's
// sortCall, ssa.NewArraySort): of recv, a typed array of a number type a
// loop is made over (jitLoopTyped), in bounds, its buffer not immutable --
// one the built-in would throw for is Go's to throw for -- or an Array
// whose every element is a number it has (jitSortArray), the Float64Array
// of twice its length whose first half holds its elements, as numbers --
// and, with ssa.NewArrayFill, x that Float64Array, whose first half is
// written back to recv's elements, in order, the result recv. Anything
// else is refused, before anything has run, for Go to make the call.
func (r *Runtime) jitSortCopy(form int, recv, x Value) (Value, bool) {
	var t *typedArrayData
	var arrObj Object
	// An array's elements are read once, here, not through the array in the
	// loops below: Go 1.27 hoists a.extAt(), an addition to a, out of the
	// loops and their branches, and with a nil -- a typed array's -- that
	// left 0x20 in a pointer's slot, live across the calls, which a
	// collection scanning the stack throws for.
	var elems []Value
	n := 0
	if form&ssa.NewArrayTyped != 0 {
		if t = r.jitLoopTyped(recv); t == nil || t.info().big || t.outOfBounds() || t.storage().immutable {
			return Undefined, false
		}
		n = t.count()
	} else {
		a := r.jitSortArray(recv)
		if a == 0 {
			return Undefined, false
		}
		r.objOwnElems(a)
		arrObj = a
		elems = r.objElems(a)
		n = len(elems)
	}
	if form&ssa.NewArrayFill == 0 {
		o, s, err := r.newTypedArrayChecked(r.typedArrayProtoFor(elemFloat64), elemFloat64, 2*int64(n))
		if err != nil {
			return Undefined, false
		}
		b := s.st.bytes[s.byteOffset:s.end]
		for i := range n {
			var v Value
			if t != nil {
				v = t.getElem(i)
			} else {
				v = elems[i]
			}
			binary.LittleEndian.PutUint64(b[i<<3:], math.Float64bits(v.Number()))
		}
		return Obj(o), true
	}
	if !x.IsObject() {
		return Undefined, false
	}
	s, ok := r.objData(x.Object()).(*typedArrayData)
	if !ok || s.kind != elemFloat64 || s.count() != 2*n || s.st == nil {
		// Refused before anything is written: the exit has Go sort the
		// array as it was.
		return Undefined, false
	}
	b := s.st.bytes[s.byteOffset:s.end]
	for i := range n {
		v := Float(math.Float64frombits(binary.LittleEndian.Uint64(b[i<<3:])))
		if t != nil {
			// A number of the array's own, converted back to its type
			// exactly, which no conversion of a number fails.
			if err := r.setElem(t, i, v); err != nil {
				panic("jit: a sorted element not stored back")
			}
		} else {
			r.storeElem(arrObj, uint32(i), v)
		}
	}
	return recv, true
}

// jitSortArray is recv if it is an Array a sort native code makes may
// sort (jitSortCopy): of the realm's, extensible, dense (plainArray: its
// length its elements'), whose prototypes have no element
// (noInheritedIndices), its every element a number -- no hole, nothing
// undefined -- so that reading and writing them back is
// what the property protocol would make of them, calling nothing; or nil.
func (r *Runtime) jitSortArray(recv Value) Object {
	o := r.plainArray(recv)
	if o == 0 || r.objFlags(o)&objExtensible == 0 || !r.noInheritedIndices(o) {
		return 0
	}
	for _, v := range r.objElems(o) {
		if !v.IsNumber() {
			return 0
		}
	}
	return o
}

// jitSearchKind is the kind of o among jitSearches, or -1.
func (r *Runtime) jitSearchKind(o Object) int {
	if o == 0 {
		return -1
	}
	return slices.Index(r.jitSearches[:], o)
}

// LeafKind is ssa.LeafKindFeedback's: which of the leaves native code
// makes itself where it can the leaf at fn is -- a function Leaf found,
// which the code checks it calls -- by its frameless application (elemOp):
// String.prototype's codePointAt and at, Number's isNaN, isFinite,
// isInteger and isSafeInteger, String and Number.prototype.toString; and
// what the leaf's call writes (jitLeafWrites).
func (fb *jitFeedback) LeafKind(fn uintptr) (ssa.LeafKind, ssa.Writes) {
	o := Object(fn)
	switch o {
	// A string and a RegExp, whose lastIndex alone they may write, a number
	// over a number (their leaves' checks); join reads its array.
	case fb.r.strReplaceFn:
		return ssa.LeafRegExpReplace, ssa.WritesNothing
	case fb.r.strReplaceAllFn:
		return ssa.LeafRegExpReplaceAll, ssa.WritesNothing
	case fb.r.strMatchFn:
		return ssa.LeafRegExpMatch, ssa.WritesNothing
	case fb.r.strSplitFn:
		return ssa.LeafRegExpSplit, ssa.WritesNothing
	case fb.r.strSearchFn:
		return ssa.LeafRegExpSearch, ssa.WritesNothing
	case fb.r.arrJoinFn:
		return ssa.LeafArrayJoin, ssa.WritesNothing
	}
	fd := fb.r.objFn(o)
	if fd == nil {
		return ssa.LeafOther, ssa.WritesUnsaid
	}
	writes := jitLeafWrites(fd.elemOp)
	switch fd.elemOp {
	case elemStrCodePointAt:
		return ssa.LeafCodePointAt, writes
	case elemStrAt:
		return ssa.LeafAt, writes
	case elemNumIsNaN:
		return ssa.LeafNumberIsNaN, writes
	case elemNumIsFinite:
		return ssa.LeafNumberIsFinite, writes
	case elemNumIsInteger:
		return ssa.LeafNumberIsInteger, writes
	case elemNumIsSafeInteger:
		return ssa.LeafNumberIsSafeInteger, writes
	case elemStringOf:
		return ssa.LeafStringOf, writes
	case elemNumToString:
		return ssa.LeafNumberToString, writes
	case elemRegExpExec:
		return ssa.LeafRegExpExec, writes
	case elemRegExpTest:
		return ssa.LeafRegExpTest, writes
	}
	return ssa.LeafOther, writes
}

// jitLeafWrites says what the call of the leaf of frameless application op
// (elemOp) writes to, or moves, of what native code may have read a value
// from before it (ssa.Writes). A leaf it says nothing of counts as one
// that writes anything; a new one is to be said here
// (TestJITLeafWritesSaid).
func jitLeafWrites(op uint8) ssa.Writes {
	if op >= elemViewFirst && op < elemStrAt {
		// A DataView's getter or setter: its buffer's bytes, no value's
		// cell, a BigInt's digits among them.
		return ssa.WritesNothing
	}
	switch op {
	case elemPush, elemPop:
		// A push moves the elements where it has no room or shares them
		// with a literal (objOwnElems), and a pop writes the cell
		// of the element it takes.
		return ssa.WritesElements
	case elemMapGet, elemMapHas, elemMapSet, elemMapDelete, elemSetHas, elemSetAdd, elemSetDelete,
		elemWeakMapGet, elemWeakMapHas, elemWeakMapSet, elemWeakMapDelete, elemWeakSetHas, elemWeakSetAdd, elemWeakSetDelete:
		// The collection's own entries, which no value native code holds is
		// read from: a lookup's result is in the call's cell, an iterator's
		// in its cursor's. A key gives a Map, Set, WeakMap or WeakSet its
		// address and is not written.
		return ssa.WritesNothing
	case elemRandom, elemDateNow, elemStringOf, elemNumberOf, elemBooleanOf, elemMapSize, elemSetSize:
		return ssa.WritesNothing
	case elemStrAt, elemStrCharAt, elemStrCharCodeAt, elemStrCodePointAt, elemStrIndexOf, elemStrLastIndexOf,
		elemStrIncludes, elemStrStartsWith, elemStrEndsWith, elemStrSlice, elemStrSubstring, elemStrSubstr,
		elemStrToUpperCase, elemStrToLowerCase, elemStrTrim, elemStrTrimStart, elemStrTrimEnd, elemStrIsWellFormed,
		elemStrToWellFormed, elemStrConcat, elemStrRepeat, elemStrPadStart, elemStrPadEnd, elemStrNormalize,
		elemStrLocaleCompare, elemStrFromCharCode, elemStrFromCodePoint:
		// Primitives alone (leafStrArgs). A rope they flatten keeps its
		// place, and no value is read from its halves.
		return ssa.WritesNothing
	case elemNumIsInteger, elemNumIsSafeInteger, elemNumIsFinite, elemNumIsNaN, elemIsNaN, elemIsFinite, elemParseInt,
		elemParseFloat, elemNumToString, elemNumValueOf, elemNumToFixed, elemNumToExponential, elemNumToPrecision:
		return ssa.WritesNothing
	case elemArrIndexOf, elemArrLastIndexOf, elemArrIncludes, elemArrIsArray:
		// They read.
		return ssa.WritesNothing
	case elemArrayNew:
		// The new array's.
		return ssa.WritesNothing
	case elemRegExpExec, elemRegExpTest:
		// lastIndex, a number over a number: their checks refuse any other
		// (statefulCheck). An exec that makes its last array again is
		// marked so (ssa.CallSite's Reuse).
		return ssa.WritesNothing
	case elemObjHasOwn:
		// It puts none of what a function's table is yet to have in it
		// (hasOwnProp), which would move the values there.
		return ssa.WritesNothing
	case elemObjCreate:
		// The new object's. Its prototype may be given a layout of its own
		// (optimizeAsPrototype), its values where they were: a slot that
		// held its own prototype, no property, is the one cell cleared.
		return ssa.WritesNothing
	}
	return ssa.WritesUnsaid
}

// jitSearch is the answer of the search of kind, one of jitSearches, on
// recv with args (Go's GoIndexOf): the built-in's own, by its Go function,
// where nothing it does can run script or throw -- a string searched for
// primitives that are no symbol, which convert with nothing called, and
// includes's search no regular expression; an array of the realm's, dense,
// whose prototypes hold no index, which it reads with nothing asked, and
// its position such a primitive. It refuses the rest.
func (r *Runtime) jitSearch(kind int, recv Value, args []Value) (Value, bool) {
	if kind < 0 || kind >= jitSearchKinds || r.jitSearches[kind] == 0 {
		return Undefined, false
	}
	if kind < jitSearchArrays {
		if !recv.IsString() {
			return Undefined, false
		}
		for _, a := range args {
			if !r.jitPlainOperand(a) {
				return Undefined, false
			}
		}
	} else {
		if o := r.plainArray(recv); o == 0 || !r.noInheritedIndices(o) || len(args) > 1 && !r.jitPlainOperand(args[1]) {
			return Undefined, false
		}
	}
	fd := r.objFn(r.jitSearches[kind])
	if fd == nil || fd.native == nil {
		return Undefined, false
	}
	v, err := r.callNative(fd, recv, args)
	if err != nil {
		return Undefined, false
	}
	return v, true
}

// jitBigString is GoBigString's string of recv, a BigInt, in the radix the
// call gives, if it gives one: BigInt.prototype.toString's, where it
// converts with nothing run and nothing thrown -- no radix, undefined, or
// a number that is an integer from 2 to 36. It refuses the rest.
func (r *Runtime) jitBigString(recv Value, args []Value) (Value, bool) {
	if !recv.IsBigInt() || r.bigLong(recv) {
		// A long one's digits are written by a conversion the host can
		// stop, which throws: the call's.
		return Undefined, false
	}
	radix := 10
	if len(args) > 0 && !args[0].IsUndefined() {
		if !args[0].IsNumber() {
			return Undefined, false
		}
		n := args[0].Number()
		if n != math.Trunc(n) || n < 2 || n > 36 {
			return Undefined, false
		}
		radix = int(n)
	}
	return Str(r.bigString(recv, radix)), true
}

// jitArrayRoom is the room a pooled array of `new Array(n)` is given for a
// length n (abi.ObjectPool's Room): the least of the sizes newArrayStorage
// makes an array's elements in its own allocation that n fits, as the
// interpreter would make it; past them, the least power of two n fits
// (abi.PoolSmallRoom), its elements a slice of their own, as the
// interpreter makes them; or 0 past abi.PoolRoomLimit, the longest n the Array
// constructor makes dense, an n Go makes.
func jitArrayRoom(n float64) int {
	for _, room := range [...]int{4, 6, 8, 10, 12, abi.PoolSmallRoom} {
		if n <= float64(room) {
			return room
		}
	}
	if n > abi.PoolRoomLimit {
		return 0
	}
	return 1 << bits.Len(uint(n)-1)
}

// jitArrayFillBytes bounds the elements' storage one filling of a pool of
// arrays of more than abi.PoolSmallRoom makes (jitFillPool): a fill of
// up to abi.PoolCapacity arrays of 32 elements, one of 4,096 or more.
var jitArrayFillBytes = abi.PoolCapacity * 32 * int(valueSize)

// jitNewArrayPool is jitNewPool's for new Array(n): its arrays with room
// for room elements (abi.ObjectPool's Room), each a hole.
func (r *Runtime) jitNewArrayPool(o Object, room int) *abi.ObjectPool {
	pool := &abi.ObjectPool{Source: unsafe.Pointer(&jitPoolSource{ctor: o}), Room: uint64(room)}
	r.jitFillPool(pool, o)
	return pool
}

// jitFillPool makes pool's objects for constructions with o, as
// constructWithTarget makes one -- o's prototype, its constructor's root
// shape, room for what its body adds -- while o's prototype is its own
// data property holding an object; the pool is left empty otherwise, and
// native code leaves every construction to Go.
func (r *Runtime) jitFillPool(pool *abi.ObjectPool, o Object) {
	src := (*jitPoolSource)(pool.Source)
	if o == r.proto.arrayCtor && pool.Room == 0 && src != nil {
		// `new Array()`'s: the room its arrays are made with learned from
		// the arrays of its last filling, which the pool still holds.
		r.jitLearnArrayRoom(src)
	}
	clear(pool.Objects[:])
	clear(pool.Refs[:])
	pool.Count, pool.Proto, pool.ProtoRef = 0, nil, 0
	if r.jit != nil {
		defer r.jit.filled(r.jit.fill(pool))
	}
	if pool.Size == 0 {
		pool.Size = abi.PoolSize
	}
	n := int(pool.Size)
	if src != nil && src.unmade {
		// One, for Go never to find the pool run out; native code takes
		// none (mir's constructGuards).
		pool.Count = 1
		return
	}
	if o == r.proto.arrayCtor {
		// `new Array()`: an empty array, of the realm's prototype, with the
		// layout a property cache gives an array it meets (ensureShape),
		// which native code compares receivers' with: a method read on one
		// it made, a.push, would leave for Go to give it. `new Array(n)`'s
		// has room for pool.Room elements, holes, in its own allocation, as
		// the interpreter makes one (newArrayObject), its length 0 until
		// native code makes it n.
		room := int(pool.Room)
		if room > abi.PoolSmallRoom {
			// As many as jitArrayFillBytes holds, at least one, which is
			// what the pool counts (jitPoolBytes).
			n = max(1, min(n, jitArrayFillBytes/(room*int(valueSize))))
			pool.Size = uint64(n)
		}
		for i := range n {
			has := room
			if room == 0 {
				has = jitArrayRoomOf(src)
			}
			a := r.jitNewArray(r.proto.array, has)
			r.ensureShape(a)
			pool.Refs[i] = uint32(a)
			pool.Count = uint64(i + 1)
		}
		if room == 0 && src != nil {
			r.jitSampleArrays(pool, src, n)
		}
		pool.ProtoRef = uint32(r.proto.array)
		return
	}
	if proto, root, props, ok := r.jitConstructLayout(o); ok {
		// Native code gives out the objects without a word: a filling
		// counts as one built, for a root whose room is not settled yet.
		root.noteBuilt(r.objFn(o), 0)
		r.jitFillObjectPool(pool, proto, root, props)
	}
}

// jitArrayRooms are the rooms `new Array()`'s arrays are made with, in
// their own allocation: one of Go's size classes each, 64 bytes for none
// to 128 for four, then newArrayStorage's.
var jitArrayRooms = [...]int{0, 1, 2, 4, 6, 8, 10, 12, abi.PoolSmallRoom}

// jitArraySamples is how many of a filling's arrays are sampled, its
// samples held to the next filling (jitLearnArrayRoom).
const jitArraySamples = 8

// jitArrayRoomOf is the room src's `new Array()` arrays are made with:
// the one learned (jitLearnArrayRoom), or four, an array literal's, until
// one is.
func jitArrayRoomOf(src *jitPoolSource) int {
	if src == nil || src.newRoom == 0 {
		return 4
	}
	return src.newRoom - 1
}

// jitSampleArrays samples the n arrays pool was just filled with, for the
// next filling to learn from (jitLearnArrayRoom): jitArraySamples of them,
// one in each of as many stretches of the order the pool gives them in,
// at a place in its stretch that varies from one to the next, so that
// arrays given in a pattern -- DeltaBlue's collections, one in four of
// which takes two elements -- are not all sampled where the pattern puts
// the same kind.
func (r *Runtime) jitSampleArrays(pool *abi.ObjectPool, src *jitPoolSource, n int) {
	k := n / jitArraySamples
	if k == 0 || r.jit == nil {
		return
	}
	for j := range jitArraySamples {
		src.samples[j] = Object(pool.Refs[n-1-(j*k+(j*11)%k)])
	}
	if !src.sampled {
		src.sampled = true
		r.jit.arraySampled = append(r.jit.arraySampled, jit.WeakPool(pool))
	}
}

// jitLearnArrayRoom learns the room of the arrays the next filling of
// src's pool, `new Array()`'s, makes, from the samples of its last (src's),
// let go of then: the least of jitArrayRooms that
// holds the largest length any of them came to -- its elements' room
// where they outgrew the array's own, else the last of its
// own room's slots written, the rest left holes (jitNewArray) -- but for
// those past the largest room, which grow as any array does whatever
// room it had, and size nothing; as an array literal's pool learns its
// room from its last filling's arrays (jitFillLiteral). Larger at once,
// for an array grown is an allocation more and a copy; smaller only where
// the filling before learned smaller too, the larger of the two, as an
// array literal's room needs two samples to agree (arrayObserve). So a
// site whose arrays take a push or two is not made with room for four,
// and one of arrays of six not grown at the fifth. A filling sampled
// short -- fewer than jitArraySamples arrays, or its samples let go of at
// a collection (jitArraySamplesLetGo) -- or most of whose samples grew
// past the largest room, learns nothing.
func (r *Runtime) jitLearnArrayRoom(src *jitPoolSource) {
	made, largest := jitArrayRoomOf(src), jitArrayRooms[len(jitArrayRooms)-1]
	most, n, far := 0, 0, 0
	for i, a := range src.samples {
		src.samples[i] = 0
		if a == 0 || r.objClass(a) != ClassArray || r.objFlags(a)&objHasExt == 0 {
			continue
		}
		n++
		e := r.objElemsRoom(a)
		need := cap(e)
		if need <= made {
			e = e[:cap(e)]
			for need > 0 && isHole(e[need-1]) {
				need--
			}
		}
		if need > largest {
			far++
			continue
		}
		most = max(most, need)
	}
	if n < jitArraySamples || 2*far > n {
		return
	}
	learned := made
	for _, room := range jitArrayRooms {
		if most <= room {
			learned = room
			break
		}
	}
	room := made
	switch previous := src.newPrevious - 1; {
	case learned > made:
		room = learned
	case learned < made && previous >= 0 && previous < made:
		room = max(learned, previous)
	}
	src.newRoom, src.newPrevious = room+1, learned+1
}

// jitNewArray is an array of a pool's, empty, of the prototype proto, with
// room for room elements, each a hole: what native code makes new Array(n)'s
// elements of by a length alone, and what says to the next filling of `new
// Array()`'s pool that it was never written (jitLearnArrayRoom).
func (r *Runtime) jitNewArray(proto Object, room int) Object {
	a := r.newArrRoom(proto, room)
	e := r.objElemsRoom(a)
	e = e[:cap(e)]
	for i := range e {
		e[i] = elemHole
	}
	return a
}

// jitConstructLayout is what an object a construction with o makes starts
// as, as constructWithTarget makes it: o's prototype, its own data
// property, which must hold an object (ok); its constructor's root shape;
// and room for the properties its body adds. A pool's refill looks it up
// once, not for each of its objects.
func (r *Runtime) jitConstructLayout(o Object) (proto Object, root *shape, props int, ok bool) {
	p := r.objGetOwnVisible(o, atomPrototype)
	fd := r.objFn(o)
	if !p.ok() || p.flags()&propAccessor != 0 || !p.value().IsObject() || fd == nil || fd.closure == nil {
		return 0, nil, 0, false
	}
	proto = p.value().Object()
	root = r.shapes.ctorRoot(o, fd, proto)
	if root == nil && r.polyable(proto) {
		// Its object is made with proto in its table (newOrdinary), which
		// no pool's is.
		return 0, nil, 0, false
	}
	if proto != 0 && (r.objFlags(proto)&objPolyProto != 0 || r.objShape(proto) != nil && !r.objShape(proto).unique) {
		r.optimizeAsPrototype(proto)
	}
	props = root.roomFor(fd)
	return proto, root, props, true
}

// jitFillObjectPool fills pool with objects of proto, of shape root, each
// with room for n properties, as newLiteralObject makes them: the layout
// chosen once for the refill, not for each object, unless it is unique.
// Each is an allocation of its own, so that keeping one keeps none of the
// others.
func (r *Runtime) jitFillObjectPool(pool *abi.ObjectPool, proto Object, root *shape, n int) {
	// The layout says the prototype: a constructor's or a literal's root,
	// or, where there is none, the class's for proto. Where the class's is
	// a layout of its own -- in a realm being made -- it is
	// its one object's, which changes it in place as it is given properties
	// (shapeAdded), and each object is given one, as newOrdinary gives each
	// it makes (jitPoolRoot): shared, each object's properties had been
	// added to the others' table, its own count of them left behind.
	root = r.orRoot(root, ClassObject, proto)
	if n == 0 {
		// None said, as for a constructor whose body adds nothing: the
		// room newLiteralObject gives it.
		n = 3
	}
	pool.Count = 0
	if r.jit != nil {
		defer r.jit.filled(r.jit.fill(pool))
	}
	if shared := sharedLayout(root); shared != nil {
		room := n
		if room > maxBlockRoom && jitApartBreaks(root) {
			room = maxBlockRoom
		}
		if room <= maxBlockRoom {
			sid := r.layoutNumber(shared)
			if err := r.heap.AllocObjectBatch(sid, uint8(room), uint16(objExtensible|objInlineProps), pool.Refs[:int(pool.Size)], &pool.Count); err != nil {
				pool.Count = 0
			}
			pool.ProtoRef = uint32(proto)
			return
		}
	}
	for i := range int(pool.Size) {
		pool.Refs[i] = uint32(r.newRoomyObject(r.jitPoolRoot(root, proto, i), ClassObject, n))
		pool.Count = uint64(i + 1)
	}
	pool.ProtoRef = uint32(proto)
}

// jitPoolRoot is the layout of the i-th object of a pool of proto's whose
// first is of root: root, or, where root is unique, a root of the object's
// own, the class's for proto as newOrdinary asks for it.
func (r *Runtime) jitPoolRoot(root *shape, proto Object, i int) *shape {
	if i == 0 || root == nil || sharedLayout(root) != nil {
		return root
	}
	return r.rootFor(ClassObject, proto)
}

// jitNewPool is a pool of objects for constructions with o, filled.
func (r *Runtime) jitNewPool(o Object) *abi.ObjectPool {
	fd := r.objFn(o)
	pool := &abi.ObjectPool{Source: unsafe.Pointer(&jitPoolSource{ctor: o,
		unmade: fd != nil && fd.ctorKind == ctorDerived && r.extendsNative(o)})}
	r.jitFillPool(pool, o)
	return pool
}

// jitPoolUnmade reports whether pool is a construction's that makes no
// object (jitPoolSource's unmade).
func jitPoolUnmade(pool *abi.ObjectPool) bool {
	src := (*jitPoolSource)(pool.Source)
	return src != nil && src.unmade
}

// jitPoolSource is what an object pool is filled from (abi.ObjectPool's
// Source): a construction's function, or a literal's root shape and how
// many fields or elements it has. Nothing compares one: it is of no
// comparable type (its _ field, first, taking no room), which the
// compiler would make an equality function for.
type jitPoolSource struct {
	_    [0]func()
	ctor Object
	root *shape
	n    int
	// array marks an array literal's pool; results, a call of next's pool
	// of result objects (jitFillResults); numbers, the runtime's pool of
	// blank strings (jitFillNumbers); sharedPC, with sharedOf, register
	// code's new_array_k of constants whose arrays share them, made whole,
	// sharedPC its site's index in sharedOf's caches (jitRegSharedLiteral);
	// listed says an array literal's pool is in the JIT's arrayRooms;
	// made, what a pool of rest parameters' arrays or of arguments objects
	// holds (jitFillMade), of realm's. The six share a word.
	array    bool
	results  bool
	numbers  bool
	listed   bool
	made     ssa.FrameMade
	sharedPC int32
	lit      *bytecode.Constant
	// tmpl is a closure's template (jitFillClosures).
	tmpl Value
	// room is how many elements an array literal's arrays are made with
	// room for, past its own, learned of sample, the last array of the
	// pool's last filling (jitFillLiteral); previous is the length the
	// sample before it came to, which a large room needs it to agree with,
	// as an interpreter's site's two samples do (arrayObserve).
	room, previous int
	sample         Object
	// newRoom is one more than the room `new Array()`'s arrays are made
	// with, learned of its last filling (jitLearnArrayRoom), 0 for none
	// learned yet; samples are arrays of that filling, spread over the
	// order the pool gives them in, held until the next filling learns
	// from them, as sample is.
	newRoom, newPrevious int
	samples              [jitArraySamples]Object
	// sampled says the pool is in the JIT's arraySampled, which lets go of
	// its samples at the turn's end (jitArraySamplesLetGo).
	sampled bool
	// unmade marks a construction's that makes no object before its class's
	// constructor runs, its super() to make it (ssa.CallSite's Unmade): the
	// pool, which only marks the site a construction, holds nothing. It is
	// decided when the pool is made and never again, for the code compiled
	// for either: a class given another parent since is constructed as
	// rightly, its super()'s object made by Go.
	unmade bool
	// blank marks a pool of blank objects, one of the runtime's
	// (jitRoomPools); byCode, what a construction known by its function's
	// code has for its pool (jitCodePool), which holds nothing, protoIndex
	// being where in the table of every closure of the code its prototype
	// property is.
	blank, byCode bool
	protoIndex    int32
	// gen is the generator function a call's pool of generators is of
	// (jitFillGens).
	gen Object
	// sharedOf is the state of sharedPC's literal's template that every
	// closure of it shares (closureCode), whose caches the site's entry
	// is in: not a closure, which with the bindings it captured -- a run's
	// state -- the pool, kept by its function's learned state, had kept
	// for as long as the function lived.
	sharedOf *closureCode
	// site is a {}'s site's cache entry, whose record of the room its
	// objects are made with the pool learns into (literalkeys.go), as the
	// interpreter's executions of the site do.
	site *propCache
	// realm is made's realm.
	realm *Realm
}

// jitHostRoom is jit.HostRoom: the stack grown for native code's call whose window
// ends at slot end.
func jitHostRoom(ctx *abi.Context, end uint64) bool {
	r := (*Runtime)(ctx.Host)
	// Up to the end native code checks, or it would ask again for ever.
	return r.growStack(int(end)) && end <= r.jitStackEnd()
}

// jitRefillPool fills pool again, run out, with more objects (ssa's
// GoRefill) -- or cells, a function's pool of them -- as an exit at its
// site has Go fill it, and reports whether it has one now: a
// construction's function whose prototype is no longer an object leaves
// it empty, and the site to Go.
func (r *Runtime) jitRefillPool(pool *abi.ObjectPool) bool {
	if r.gcYield.on && r.gcMarking() {
		r.gcYieldNow()
	}
	if pool.Cells != 0 {
		// A function's cells (abi.ObjectPool's Cells), which native code
		// takes again once they are made (mir's poolRefill).
		r.jitRefillCells(pool)
		return pool.Count != 0
	}
	if s := r.jit; s != nil && len(s.parkedPools) != 0 && s.parkedPools[pool] != nil {
		// Parked, its source cleared: no code that may run takes such a
		// pool (jitParked's pool), and none is filled from one; counted,
		// and its site's object left to Go.
		s.parkedRefills++
		return false
	}
	src := (*jitPoolSource)(pool.Source)
	if src != nil && src.numbers {
		// The runtime's blank strings (jitFillNumbers).
		return r.jitFillNumbers(pool)
	}
	if src != nil && src.blank {
		return r.jitFillBlank(pool)
	}
	if src != nil && src.made != ssa.MadeNone {
		// A rest parameter's arrays, or arguments objects (mir's
		// frameMade), of room for want less one where native code asked.
		return r.jitRefillMade(pool, src)
	}
	if want := pool.Want; want != 0 && src != nil && src.ctor != 0 {
		// A new Array(n) of an n past its arrays' room, or one less than
		// half of a room past abi.PoolSmallRoom: filled again, whatever it
		// holds, with arrays of n's room. One of a room past
		// abi.PoolSmallRoom, to or from, is filled with one array at first,
		// and more as it runs out, as a new pool is: a site whose lengths
		// change their room at each call is given an array a call, not a
		// pool's filling.
		pool.Want = 0
		room := jitArrayRoom(float64(want - 1))
		if room == 0 || uint64(room) == pool.Room {
			return false
		}
		if room > abi.PoolSmallRoom || pool.Room > abi.PoolSmallRoom {
			pool.Size = 1
		}
		pool.Room = uint64(room)
		r.jitFillPool(pool, src.ctor)
		return pool.Count != 0
	}
	if src == nil || pool.Count != 0 {
		return pool.Count != 0
	}
	pool.Size = poolGrown(pool)
	if src.ctor != 0 {
		r.jitFillPool(pool, src.ctor)
	} else if src.results {
		r.jitFillResults(pool)
	} else if src.gen != 0 {
		r.jitFillGens(pool)
	} else {
		r.jitFillLiteral(&jitLiteral{root: src.root, pool: pool, n: src.n, array: src.array, lit: src.lit, tmpl: src.tmpl})
	}
	return pool.Count != 0
}

// jitNumberBlock is a blank string of the runtime's pool (jitNumbers),
// in which native code makes a number's string, as formatNumber makes one
// in newStringBytes's room: its bytes after it, in one allocation of Go's
// size class of 64 bytes.
type jitNumberBlock struct {
	b [abi.NumberStringRoom]byte
}

// jitFillNumbers fills the runtime's pool of blank strings (jitNumbers),
// run out, as an object pool is filled again (jitRefillPool), and reports
// whether it has one now: none where a meter counts what the runtime
// makes. Each is made as native code finds it (abi.Encoding's
// HostNumberPool) -- its data pointer at its room, its length the room's,
// ASCII -- so that making a string of one writes no pointer: its bytes,
// and its length in bytes and in code units. Nothing sees one before then.
func (r *Runtime) jitFillNumbers(pool *abi.ObjectPool) bool {
	if r.meter != nil || pool.Count != 0 {
		return pool.Count != 0
	}
	pool.Size = poolGrown(pool)
	pool.Count = 0
	if r.jit != nil {
		defer r.jit.filled(r.jit.fill(pool))
	}
	if err := r.heap.AllocFlatASCIIBatch(abi.NumberStringRoom, pool.Refs[:int(pool.Size)], &pool.Count); err != nil {
		return pool.Count != 0
	}
	return true
}

// jitPoolObject is an object for a construction with o, of the layout
// jitFillPool gives a pool's (jitConstructLayout), or nil if o's prototype is not its own data property holding
// an object.
func (r *Runtime) jitPoolObject(o Object) Object {
	proto, root, props, ok := r.jitConstructLayout(o)
	if !ok {
		return 0
	}
	root.noteBuilt(r.objFn(o), 0)
	return r.newRoomyObject(r.orRoot(root, ClassObject, proto), ClassObject, props)
}

// jitRefillPoolsOf refills the pools of the construction at register pc pc
// of e's code that constructs with o: one run out, made larger, and one
// made for another prototype than o's. It reports whether one had run out.
func (r *Runtime) jitRefillPoolsOf(e *jitEntry, pc int, o Object) (refilled bool) {
	// Both lists, without making one of them: this runs at every exit at
	// a construction.
	for _, x := range jitTargets(e) {
		if int(x.pc) != pc || x.pool == nil || !x.obj.is(o) || x.byCode {
			// One by its code native code fills again itself.
			continue
		}
		if x.pool.Count == 0 {
			// Run out: more next time.
			x.pool.Size = poolGrown(x.pool)
			r.jitFillPool(x.pool, o)
			refilled = true
		} else if !x.cl.set() {
			// A built-in's, whose prototype the realm fixed.
		} else if p := r.objGetOwnVisible(o, atomPrototype); !p.ok() || !p.value().IsObject() || uint32(p.value().Object()) != x.pool.ProtoRef {
			r.jitFillPool(x.pool, o)
		}
	}
	return refilled
}

// jitInliningFrequency is, in hundredths, how many calls of a callee too
// long to inline each invocation of the caller deciding its call must have
// made for it to be compiled for that caller at once (jitRegCalledOften):
// V8's min_inlining_frequency as V8 runs, 0.05 (ssa.MinInliningFrequency).
const jitInliningFrequency = 5

// jitLowering is a function's programs for the new pipeline, each lowered
// once, as its kind says (jitLowerKind), and kept by the runtime: a
// compile asks for its function's and for each callee's it inlines, and a
// function is compiled again as it learns, and inlined into each of its
// callers -- lowering them again had been some 8% of a compile. A program
// is never changed once lowered.
//
// bytes is what the lowering holds, its programs' (ir.Program's
// Footprint), which the JIT counts (jitState.lowerBytes); used the epoch
// it was last asked for in, as of the cache's last look (age). The cache
// drops the lowerings of functions it has no entry for to make room
// (makeRoom), the least recently used first, before any code.
type jitLowering struct {
	done  [jitLowerKinds]bool
	progs [jitLowerKinds]*ir.Program
	errs  [jitLowerKinds]error
	bytes int
	used  uint64
	// hints are what its code's exits have shown it does that its
	// bytecode does not say (jitcompile.Hints): its programs are lowered
	// with them. treeAdds is how many additions its tree had marked
	// (treeSeen) when they were last taken into hints.
	hints jitcompile.Hints
	// serial counts its relowerings (relower): a lowering made in the
	// background from hints a later relowering replaced is stale. made
	// orders the lowerings by when they were made, numbered as the
	// functions' states are (jitState's serial), for the cache to let go
	// of the older of two used at one epoch first (listVictims).
	serial uint32
	made   uint64
	// busy counts the compiles of the function's register code under way,
	// which keep its programs (regLoweringSpare).
	busy uint8
	// typedCells are the cells of its element reads and writes of numbers,
	// by PC, that learn the element types of their typed arrays
	// (jit_typedkind.go).
	typedCells map[int32]*Value
}

// jitLowerKind is how a program is lowered: for a function's own code
// (jitcompile.LowerReg), for a callee inlined (LowerRegInline), for a
// forwarding constructor inlined (LowerRegForwardWith), for a function
// with no loop shown to be hot (LowerRegHot).
type jitLowerKind uint8

const (
	jitLowerSSA jitLowerKind = iota
	jitLowerInline
	jitLowerForward
	jitLowerHot
	jitLowerKinds
)

// lowering is fn's lowering, made if the runtime has none, and found used
// now.
func (s *jitState) lowering(fn *bytecode.Function) *jitLowering {
	key := weak.Make(fn)
	l := s.lowered[key]
	if l == nil {
		if s.lowered == nil {
			s.lowered = map[weak.Pointer[bytecode.Function]]*jitLowering{}
		}
		s.serial++
		l = &jitLowering{bytes: jitLoweringFixed, made: s.serial}
		s.lowered[key] = l
		s.lowerBytes += l.bytes
	}
	l.used = s.agedAt
	return l
}

// relower drops l's programs, which are lowered again with its hints as
// they are asked for (jitRegLower): what was compiled from them holds them.
func (s *jitState) relower(l *jitLowering) {
	n := l.footprint()
	l.bytes -= n
	s.lowerBytes -= n
	for k := range l.progs {
		l.done[k], l.progs[k], l.errs[k] = false, nil, nil
	}
	l.serial++
}

// footprint is what l's programs hold, each once: the kinds that share a
// program (jitRegLowerKinds) hold it once.
func (l *jitLowering) footprint() int {
	n := 0
	for k, p := range l.progs {
		if p != nil && l.done[k] && !slices.Contains(l.progs[:k], p) {
			n += p.Footprint()
		}
	}
	return n
}

// jitBigIntNote is jitRegBigIntSeen's learning: in, the instruction whose
// guard failed or which is generic, at key, its register pc, in e, its
// operands read by operand. What the interpreter saw of it (regBigSeen) is not
// asked: code compiled before it saw BigInts fails at the first as well, and
// taken for code compiled for them it had the site made generic. Asked so, a
// site fails once more at most before it is.
func (r *Runtime) jitBigIntNote(e *jitEntry, key int32, in ir.Instruction, operand func(ir.Operand) (Value, bool)) bool {
	generic := jitHintHas(e.failed, key, &e.hintSteps)
	native := false
	switch {
	case in.Op == ir.Binary && (in.Operator == ir.Add || in.Operator == ir.Sub || in.Operator == ir.Mul),
		(in.Op == ir.Binary || in.Op == ir.Branch) && (in.Operator == ir.Lt || in.Operator == ir.Le || in.Operator == ir.Gt || in.Operator == ir.Ge):
		// Generic, an addition is GoAdd's and a comparison GoCompare's,
		// whatever the site learns.
		native = !generic
		if generic && in.Operator != ir.Sub && in.Operator != ir.Mul {
			return false
		}
	case in.Op == ir.Binary && (in.Operator == ir.Div || in.Operator == ir.Mod || in.Operator == ir.Pow || in.Operator == ir.BitAnd || in.Operator == ir.BitOr ||
		in.Operator == ir.BitXor || in.Operator == ir.Shl || in.Operator == ir.Shr),
		in.Op == ir.Unary && (in.Operator == ir.Neg || in.Operator == ir.BitNot || in.Operator == ir.Pos), in.Op == ir.Update:
		native = !generic
	default:
		return false
	}
	right := in.Right
	if in.Op == ir.Unary || in.Op == ir.Update {
		// -x, ~x and x++: of x alone.
		right = in.Left
	}
	if in.Left.Slot < 0 || right.Slot < 0 {
		return false
	}
	a, aok := operand(in.Left)
	b, bok := operand(right)
	if !jitBothBig(a, aok, b, bok) {
		return false
	}
	// Of one not known the range is not: it is taken for as good as the other,
	// and the next failure of the code's guard tells.
	unsigned := func(v Value, known bool) bool { return !known || r.jitBigUnsigned(v) }
	learned := jitHintHas(e.bigints, key, &e.hintSteps)
	if learned {
		// Its speculation failed: made as one of BigInts from 0 to 2^64-1
		// where they are, once.
		if !native || jitHintHas(e.bigwide, key, &e.hintSteps) || !unsigned(a, aok) || !unsigned(b, bok) {
			return false
		}
		jitHintInsert(&e.bigwide, key, &e.hintSteps)
		e.reopt, r.edgeStamp = true, 0
		e.reoptAsks++
		return true
	}
	jitHintInsert(&e.bigints, key, &e.hintSteps)
	e.reopt, r.edgeStamp = true, 0
	e.reoptAsks++
	if !native {
		return false
	}
	x, ax := r.bigInt64Val(a)
	y, by := r.bigInt64Val(b)
	if in.Op == ir.Update {
		y = 1
	}
	if aok && !ax || bok && !by {
		if unsigned(a, aok) && unsigned(b, bok) {
			jitHintInsert(&e.bigwide, key, &e.hintSteps)
			return true
		}
		return false
	}
	switch {
	case !aok || !bok || jitBigFits(in.Operator, x, y):
		return true
	case (in.Operator == ir.Add || in.Operator == ir.Mul) && unsigned(a, aok) && unsigned(b, bok):
		// Grown past the int64 range.
		jitHintInsert(&e.bigwide, key, &e.hintSteps)
		return true
	}
	return false
}

// jitBigFits reports whether the operator op of x and y, two BigInts an int64
// holds, is one native code makes of int64s: its result one holds too, and
// nothing thrown.
func jitBigFits(op ir.Operator, x, y int64) bool {
	switch op {
	case ir.Neg:
		return x != math.MinInt64
	case ir.Add:
		if s := x + y; (x^s)&(y^s) < 0 {
			return false
		}
	case ir.Sub:
		if d := x - y; (x^y)&(x^d) < 0 {
			return false
		}
	case ir.Mul:
		hi, lo := bits.Mul64(uint64(x), uint64(y))
		// The signed product's high word: the unsigned one's, less each
		// operand where the other is negative.
		if x < 0 {
			hi -= uint64(y)
		}
		if y < 0 {
			hi -= uint64(x)
		}
		if hi != uint64(int64(lo)>>63) {
			return false
		}
	case ir.Div:
		if y == 0 || x == math.MinInt64 && y == -1 {
			return false
		}
	case ir.Mod:
		if y == 0 {
			return false
		}
	case ir.Pow:
		if y < 0 {
			return false
		}
		p, base := int64(1), x
		for ok := true; ; {
			if y&1 != 0 {
				if p, ok = mulInt64(p, base); !ok {
					return false
				}
			}
			if y >>= 1; y == 0 {
				return true
			}
			if base, ok = mulInt64(base, base); !ok {
				return false
			}
		}
	}
	return true
}

// jitBigRelease gives back what of a, b and the third operand, old, the
// call of Go that made v of them may give back (ssa.CallSite's Release),
// through bigRelease.
func (r *Runtime) jitBigRelease(ctx *abi.Context, v, a, b Value) {
	rel := uint8(ctx.GoOp >> abi.GoOpKindShift)
	if rel == 0 {
		return
	}
	flags := 0
	if rel&ssa.ReleaseLeft != 0 {
		flags |= treeFreshA
	}
	if rel&ssa.ReleaseRight != 0 {
		flags |= treeFreshB
	}
	old := Undefined
	if rel&ssa.ReleaseOld != 0 {
		flags |= treeOwnRes
		old = jitGoArg(ctx, 2)
	}
	r.bigRelease(v, a, b, old, flags)
}

// jitBigUnsigned reports whether v is a BigInt from 0 to 2^64-1, inline or
// a single-limb HeapBigInt.
func (r *Runtime) jitBigUnsigned(v Value) bool {
	_, ok := r.bigUint64Val(v)
	return ok
}

// jitGlobalEpoch has site, a read's or a write's of a binding of env, the
// global object, whose layout is s, check the count of its bindings'
// changes. The binding is plain, initialized data at its position,
// unshadowed, a write's writable: so while no binding of the global object
// has changed but by appends, and no script-level lexical binding of a name
// it has has been declared (globalEpoch), which the code checks rather than
// each of those.
func (r *Runtime) jitGlobalEpoch(site *ssa.GlobalSite, env Object, s *shape) {
	if r.objFlags(env)&objGlobalBindings != 0 && s.unique && !s.loose && s.tree == r.shapes && s.tree.globalEpoch < jitGlobalEpochs {
		site.Epoch, site.Scope = uint32(s.tree.globalEpoch)+1, uintptr(env)
		site.ScopeShape = uintptr(unsafe.Pointer(s))
	}
}

// globalSite is Global's site of a read of the global name, a write or a
// strict assignment's check, its cache site's index, or -1 for none:
// register code's (jitRegFeedback).
func (fb *jitFeedback) globalSite(name Atom, siteIdx int, write, check bool) (ssa.GlobalSite, bool) {
	r := fb.r
	env := fb.cl.scope()
	if env == 0 {
		return ssa.GlobalSite{}, false
	}
	if !r.isGlobalScope(env) {
		return fb.moduleGlobal(name, env, siteIdx, write, check)
	}
	if r.lexShadows(name) {
		return fb.lexGlobal(name, env, write)
	}
	envSh := r.objShape(env)
	i := int32(-1)
	if siteIdx >= 0 && siteIdx < len(fb.cl.ic) {
		i = fb.cl.ic[siteIdx].idx
	}
	if i < 0 || int(i) >= int(r.objValn(env)) || envSh == nil || envSh.keys[i].key != name {
		i = r.objFindOwn(env, name)
	}
	if i < 0 {
		return ssa.GlobalSite{}, false
	}
	site := ssa.GlobalSite{Key: uint32(name), Index: i}
	if check {
		// A strict assignment's check: data, which the cell's guard
		// finds is there.
		if envSh.keys[i].isAccessor() {
			return ssa.GlobalSite{}, false
		}
		return site, true
	}
	if write {
		// An assignment: a writable data property, which the code
		// checks it still is.
		if p := envSh.keys[i]; p.isAccessor() || p.flags&propWritable == 0 {
			return ssa.GlobalSite{}, false
		}
		r.jitWritesGlobal(&site, env, name, i)
		r.jitGlobalEpoch(&site, env, envSh)
		return site, true
	}
	if p := envSh.keys[i]; p.isAccessor() || p.flags&(propUninit|propPrivate|propDeleted) != 0 {
		// Not data the cell's guard finds, which deoptimizes where it
		// does not: Go reads it.
		return ssa.GlobalSite{}, false
	}
	r.jitGlobalEpoch(&site, env, envSh)
	ev := r.objVals(env)[i]
	site.Typed = r.jitTypedArray(ev)
	site.TypedKind = r.jitTypedKind(site.Typed, ev)
	if c := r.globalConstant(env, i, true); c != nil {
		r.jitConstantGlobal(&site, c)
		return site, true
	}
	if p := envSh.keys[i]; p.flags&(propWritable|propConfigurable) == 0 {
		switch {
		case ev.IsUndefined():
			site.Fixed, site.Constant = true, ir.Value{Kind: ir.Undefined}
		case ev.IsNumber():
			site.Fixed, site.Constant = true, ir.Float(ev.Number())
		}
	}
	return site, true
}

// moduleGlobal is Global's site for name in a module's code, whose scope,
// env, is the module's environment, as V8 reads a module's variables in its
// context and an import in its exporter's cell: the bindings are fixed once
// the module is linked, none added or removed -- nothing but the module's
// own code reaches the environment -- so a site reads the object that has
// the binding, at its address (GlobalSite's Holder), with no check that
// the scope is the one it was compiled for. A binding of the environment's
// own is read there, before any of a script's lexical bindings, as the
// interpreter reads it; an import, an accessor, where the binding it names
// is (jitImportedBinding); and a name the module does not declare where the
// global object, the environment's prototype, has it, if no script-level
// lexical binding of the name shadows it. The rest is Go's.
func (fb *jitFeedback) moduleGlobal(name Atom, env Object, siteIdx int, write, check bool) (ssa.GlobalSite, bool) {
	r := fb.r
	envSh := r.objShape(env)
	i := int32(-1)
	if siteIdx >= 0 && siteIdx < len(fb.cl.ic) {
		i = fb.cl.ic[siteIdx].idx
	}
	if i < 0 || int(i) >= int(r.objValn(env)) || envSh == nil || envSh.keys[i].key != name {
		i = r.objFindOwn(env, name)
	}
	holder := env
	shadowable := false
	switch {
	case i >= 0 && envSh.keys[i].isAccessor():
		// An import, which only a read reads: an assignment to one throws.
		if write || check {
			return ssa.GlobalSite{}, false
		}
		h, key, ok := r.jitImportedBinding(env, name)
		if !ok {
			return ssa.GlobalSite{}, false
		}
		if i = r.objFindOwn(h, key); i < 0 || r.objShape(h).keys[i].isAccessor() {
			return ssa.GlobalSite{}, false
		}
		holder, name = h, key
	case i < 0:
		g := r.objProto(env)
		if write || check || g == 0 || r.lexShadows(name) || r.proxyOf(g) != nil {
			return ssa.GlobalSite{}, false
		}
		if i = r.objFindOwn(g, name); i < 0 || r.objShape(g).keys[i].isAccessor() {
			return ssa.GlobalSite{}, false
		}
		holder, shadowable = g, true
	}
	p := r.objPropAt(holder, i)
	if write && p.flags&propWritable == 0 {
		return ssa.GlobalSite{}, false
	}
	site := ssa.GlobalSite{Key: uint32(name), Index: i, Holder: uintptr(holder), Shadowable: shadowable}
	site.Typed = !write && !check && r.jitTypedArray(p.value)
	site.TypedKind = r.jitTypedKind(site.Typed, p.value)
	if shadowable {
		if c := r.globalConstant(holder, i, true); c != nil {
			r.jitConstantGlobal(&site, c)
			return site, true
		}
	}
	if !write && !check && p.flags&(propWritable|propConfigurable) == 0 {
		// A const, or an import of one, once it has its value; or a
		// global that never changes, undefined, NaN or Infinity.
		switch {
		case p.value.IsUndefined() && p.flags&propUninit == 0:
			site.Fixed, site.Constant = true, ir.Value{Kind: ir.Undefined}
		case p.value.IsNumber():
			site.Fixed, site.Constant = true, ir.Float(p.value.Number())
		}
	}
	return site, true
}

// jitTypedArray reports whether v is a typed array (ssa.GlobalSite's
// Typed).
func (r *Runtime) jitTypedArray(v Value) bool {
	return v.IsObject() && r.objClass(v.Object()) == ClassTypedArray
}

// jitTypedKind is the element type plus one of v, a typed array if typed
// (ssa.GlobalSite's TypedKind), or 0.
func (r *Runtime) jitTypedKind(typed bool, v Value) uint8 {
	if !typed {
		return 0
	}
	if t, ok := r.objData(v.Object()).(*typedArrayData); ok {
		return uint8(t.kind) + 1
	}
	return 0
}

// jitImportedBinding is where the import name binds in a module's
// environment, env, reads its value: the binding of another module's
// environment, and its name there, as linking resolved it (bindImport,
// resolveExport) -- found again here, from the modules loaded already, and
// asking the host nothing; or false where it is not one this finds, a
// namespace's export or one a star re-exports, which Go reads.
func (r *Runtime) jitImportedBinding(env Object, name Atom) (Object, Atom, bool) {
	var m *Module
	for _, x := range r.modules {
		if x.env == env {
			m = x
			break
		}
	}
	if m == nil {
		return 0, 0, false
	}
	local := r.atoms.name(name)
	// The binding local of m is an import: where its module exports what
	// it names, re-exported along the way or not; and that is m's own
	// binding, or another import, followed in turn. A cycle, or a chain
	// past the steps, is Go's.
	for range 16 {
		i := slices.IndexFunc(m.imports, func(imp moduleImport) bool { return imp.local == local })
		if i < 0 {
			if m.env == env {
				return 0, 0, false
			}
			return m.env, r.atoms.intern(local), true
		}
		imp := m.imports[i]
		if imp.namespace {
			return 0, 0, false
		}
		src, want := r.jitLoadedModule(m, imp.specifier), imp.imported
		if imp.isDefault {
			want = "default"
		}
		for range 16 {
			if src == nil {
				return 0, 0, false
			}
			exported, ok := src.exports[want]
			if !ok || strings.HasPrefix(exported, nsExportPrefix) {
				return 0, 0, false
			}
			spec, imported, indirect := indirectSource(exported)
			if !indirect {
				m, local = src, exported
				break
			}
			// export { x } from "...".
			src, want = r.jitLoadedModule(src, spec), imported
		}
		if src == nil || m != src {
			return 0, 0, false
		}
	}
	return 0, 0, false
}

// jitLoadedModule is the module m's request of specifier loaded, as
// resolvedNameOf finds it without asking the host, or nil.
func (r *Runtime) jitLoadedModule(m *Module, specifier string) *Module {
	plain, _ := bytecode.SplitDeferRequest(specifier)
	plain, _ = bytecode.SplitSourceRequest(plain)
	if bare, typ := bytecode.SplitModuleRequest(plain); typ != "" || bare != specifier {
		return nil
	}
	return r.requested[[2]string{m.Specifier, specifier}]
}

// lexGlobal is Global's site for a script-level lexical binding of name,
// which a let, a const or a class declared: in the realm's global scope,
// env, where the interpreter reads it (globalLexProp). The binding stays
// where it is, and one written once has a constant's cell (globalCells), as
// a const's always is. A write to a const is Go's, which throws.
func (fb *jitFeedback) lexGlobal(name Atom, env Object, write bool) (ssa.GlobalSite, bool) {
	r := fb.r
	lex := r.globalLex
	if !r.isGlobalScope(env) {
		return ssa.GlobalSite{}, false
	}
	i := r.objFindOwn(lex, name)
	if i < 0 {
		return ssa.GlobalSite{}, false
	}
	p := r.objPropAt(lex, i)
	if write && p.flags&propWritable == 0 {
		return ssa.GlobalSite{}, false
	}
	site := ssa.GlobalSite{Key: uint32(name), Index: i, Lexical: true, Typed: !write && r.jitTypedArray(p.value)}
	site.TypedKind = r.jitTypedKind(site.Typed, p.value)
	if write {
		r.jitWritesGlobal(&site, lex, name, i)
		return site, true
	}
	if c := r.globalConstant(lex, i, true); c != nil {
		r.jitConstantGlobal(&site, c)
	}
	return site, true
}

// stringPropertyOf is StringProperty's: the method read at pc, its cache
// c, of key; big says the interpreter saw it meet a BigInt. Its receivers'
// kinds are those it learned at its exits (jitPrimitiveSeen,
// jitPolySeenOp) -- a string's first, then a BigInt's, a number's, a
// boolean's, the others the site's PrimitiveCases -- each read off its
// prototype where that has the method; or, at a read that learned none,
// a string's, guessed where the cache knows nothing. A read that has met
// objects too -- its cache holds a shape, or the code met others at its
// exits -- answers only for what it learned: the primitives' cases beside
// the objects', which the code tells apart by the receiver's word, as
// V8's load ICs keep the HeapNumber map or the String map among an
// object's maps.
func (fb *jitFeedback) stringPropertyOf(pc int, c *propCache, key Atom, big bool) (ssa.PropertySite, bool) {
	e := fb.e
	if !big && len(e.strSites) == 0 && len(e.bigSites) == 0 && len(e.numSites) == 0 && len(e.boolSites) == 0 &&
		(c.shape != nil && c.shape != noShape || c.fills != 0) {
		return ssa.PropertySite{}, false
	}
	at := uint32(pc)
	// By kind, in ssa.Primitive's order.
	learned := [...]bool{
		ssa.PrimitiveString:  slices.Contains(e.strSites, at),
		ssa.PrimitiveBigInt:  big || slices.Contains(e.bigSites, at),
		ssa.PrimitiveNumber:  slices.Contains(e.numSites, at),
		ssa.PrimitiveBoolean: slices.Contains(e.boolSites, at),
	}
	if key.IsIndex() || key == atomLength {
		return ssa.PropertySite{}, false
	}
	if learned == [len(learned)]bool{} {
		if c.shape != nil && c.shape != noShape || c.fills != 0 || slices.ContainsFunc(e.poly, func(p jitPolySite) bool { return p.pc == at }) ||
			fb.r.proto.object == 0 || fb.r.objFindOwn(fb.r.proto.object, key) >= 0 {
			return ssa.PropertySite{}, false
		}
		return fb.primitiveSiteOf(ssa.PrimitiveString, key)
	}
	var site ssa.PropertySite
	ok := false
	for kind, met := range learned {
		if !met {
			continue
		}
		k, kok := fb.primitiveSiteOf(ssa.Primitive(kind), key)
		switch {
		case !kok:
		case !ok:
			site, ok = k, true
		default:
			site.PrimitiveCases = append(site.PrimitiveCases, k)
		}
	}
	return site, ok
}

// primitiveSiteOf is the read of key off the prototype the realm fixed for
// a primitive of kind -- String.prototype, BigInt.prototype,
// Number.prototype, Boolean.prototype -- or off a prototype of its, where
// one has it as its own data (jitPrimitiveChain): Shape and Index are the
// one that has it, a BigInt's, a number's and a boolean's naming the
// prototypes from the kind's on as its holders, a string's too where
// String.prototype has it not or the chain has a validity cell, each with the
// shape it has. A number's hasOwnProperty, Object.prototype's, is read so as V8
// reads it off the HeapNumber map's prototype chain: the chain's objects
// checked, or, where it has a cell, the code left to that.
func (fb *jitFeedback) primitiveSiteOf(kind ssa.Primitive, key Atom) (ssa.PropertySite, bool) {
	r := fb.r
	proto := r.jitPrimitiveProto(kind)
	if proto == 0 {
		return ssa.PropertySite{}, false
	}
	chainBuf, nchain, i, ok := r.jitPrimitiveChain(proto, key)
	if !ok {
		return ssa.PropertySite{}, false
	}
	chain := chainBuf[:nchain]
	sh := r.objShape(chain[len(chain)-1])
	k := fb.keep()
	site := ssa.PropertySite{Key: uint32(key), Shape: uintptr(unsafe.Pointer(sh)), Index: i, Primitive: kind}
	cell := r.jitStableCell(proto)
	if cell == nil && kind == ssa.PrimitiveString && len(chain) == 1 {
		// String.prototype's own, which native code finds where Go put
		// it before the entry (abi.Context's StringMethods).
		k.shapes = append(k.shapes, remember(sh))
		return site, true
	}
	for j, p := range chain {
		k.holders, k.shapes = append(k.holders, p), append(k.shapes, r.rememberObj(p))
		h := ssa.Holder{Object: uintptr(p), Shape: uintptr(unsafe.Pointer(r.objShape(p)))}
		if j < len(site.Holders) {
			site.Holders[j] = h
		} else {
			site.More = append(site.More, h)
		}
	}
	if cell != nil {
		// Taken as it is (jitChainCells).
		k.chainCells = append(k.chainCells, cell)
		site.Holders[0].Cell = uintptr(unsafe.Pointer(cell))
	}
	r.jitVerifyPrimitiveChain(&site)
	return site, true
}

// jitPrimitiveChain is where a read of key finds it from proto, the
// prototype the realm fixed for a primitive's kind: the prototypes from
// proto up to the first that has it, as its own plain data at index idx
// of its table -- Number.prototype's toString, or Object.prototype's
// hasOwnProperty, past Number.prototype -- each given a shape a cache may
// hold (ensureProtoShape), of a class whose table is all there is to it
// for the key (String.prototype, a String wrapper, answers only
// indices and length itself), up to jitAddDepth of them; or false. The
// prototypes are chain[:n], in an array that needs no allocation.
func (r *Runtime) jitPrimitiveChain(proto Object, key Atom) (chain [jitAddDepth]Object, n int, idx int32, ok bool) {
	if key.IsIndex() || key == atomLength {
		return chain, 0, 0, false
	}
	for p := proto; p != 0; p = r.objProto(p) {
		pcls := r.objClass(p)
		if sh := r.ensureProtoShape(p); n == jitAddDepth || sh == nil || sh == noShape ||
			!shapeClass(pcls) && pcls != ClassStringWrapper || r.objSynthesizes(p, key) {
			return chain, 0, 0, false
		}
		chain[n] = p
		n++
		if i := r.objFindOwn(p, key); i >= 0 {
			if r.objShape(p).keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
				return chain, 0, 0, false
			}
			return chain, n, i, true
		}
	}
	return chain, 0, 0, false
}

// jitPrimitiveProto is the prototype the realm fixed for a primitive of
// kind, nil while it has none.
func (r *Runtime) jitPrimitiveProto(kind ssa.Primitive) Object {
	switch kind {
	case ssa.PrimitiveBigInt:
		return r.proto.bigint
	case ssa.PrimitiveNumber:
		return r.proto.number
	case ssa.PrimitiveBoolean:
		return r.proto.boolean
	}
	return r.proto.str
}

// writeCases are what the write whose learned site is p (nil for none)
// met at objects of shapes other than site's (jitPolyWriteSeenOp): an own
// property it wrote, or a transition it added the property along (fb.add),
// which the code tries in turn.
func (fb *jitFeedback) writeCases(p *jitPolySite, site ssa.PropertySite, src jitPropSrc) ([]ssa.PropertyCase, []*ssa.PropertyAdd) {
	if p == nil {
		return nil, nil
	}
	// Counted first, so that each list is made once at its size, from
	// the compile scratch where the keep has one.
	nCases, nAdds := 0, 0
	for i := range p.cases {
		c := &p.cases[i]
		from := uintptr(unsafe.Pointer(c.shape))
		if from == site.Shape || site.Add != nil && from == site.Add.From {
			continue
		}
		if c.next != nil {
			nAdds++
		} else if c.p1 == 0 && c.idx >= 0 && c.idx < c.shape.n {
			nCases++
		}
	}
	for i := range p.adds {
		from := uintptr(unsafe.Pointer(p.adds[i].from))
		if from == site.Shape || site.Add != nil && from == site.Add.From {
			continue
		}
		nAdds++
	}
	if nCases == 0 && nAdds == 0 {
		return nil, nil
	}
	k := fb.keep()
	var cases []ssa.PropertyCase
	var adds []*ssa.PropertyAdd
	if sc := k.scratch; sc != nil {
		if nCases > 0 {
			cases = sc.allocPropCases(nCases)
		}
		if nAdds > 0 {
			adds = sc.allocPropAddPtrs(nAdds)
		}
	} else {
		if nCases > 0 {
			cases = make([]ssa.PropertyCase, 0, nCases)
		}
		if nAdds > 0 {
			adds = make([]*ssa.PropertyAdd, 0, nAdds)
		}
	}
	for i := range p.cases {
		c := &p.cases[i]
		from := uintptr(unsafe.Pointer(c.shape))
		if from == site.Shape || site.Add != nil && from == site.Add.From {
			continue
		}
		if c.next != nil {
			if a := fb.add(c, src); a != nil {
				adds = append(adds, a)
			}
			continue
		}
		if c.p1 == 0 && c.idx >= 0 && c.idx < c.shape.n {
			k.shapes = append(k.shapes, src.keep(c.shape))
			cases = append(cases, ssa.PropertyCase{Shape: from, Index: c.idx})
		}
	}
	for i := range p.adds {
		d := p.adds[i]
		if from := uintptr(unsafe.Pointer(d.from)); from == site.Shape || site.Add != nil && from == site.Add.From {
			continue
		}
		if a := fb.deepAdd(d, src); a != nil {
			adds = append(adds, a)
		}
	}
	return cases, adds
}

// deepAdd is d, an addition along a prototype chain deeper than a cache
// holds, as ssa.PropertyAdd has it, the code keeping its shapes and
// prototypes; or nil where its next shape wants its table's index built,
// as fb.add leaves to Go.
func (fb *jitFeedback) deepAdd(d jitDeepAdd, src jitPropSrc) *ssa.PropertyAdd {
	if src.unindexed(d.next) {
		return nil
	}
	k := fb.keep()
	sc := k.scratch
	k.shapes = append(k.shapes, src.keep(d.from), src.keep(d.next))
	var a *ssa.PropertyAdd
	if sc != nil {
		a = sc.newPropAdd()
	} else {
		a = new(ssa.PropertyAdd)
	}
	*a = ssa.PropertyAdd{From: uintptr(unsafe.Pointer(d.from)), Next: uintptr(unsafe.Pointer(d.next)), Flags: uint8(d.next.flags), Slot: d.next.n}
	dn := int(d.n)
	if dn > len(a.Protos) {
		if sc != nil {
			a.More = sc.allocHolders(dn - len(a.Protos))
		} else {
			a.More = make([]ssa.Holder, 0, dn-len(a.Protos))
		}
	}
	for j := range dn {
		up := d.up[j]
		sh := d.shapes[j]
		h := ssa.Holder{Object: uintptr(up), Shape: uintptr(unsafe.Pointer(sh))}
		k.shapes, k.holders = append(k.shapes, src.keep(sh)), append(k.holders, up)
		if j < len(a.Protos) {
			a.Protos[j] = h
		} else {
			a.More = append(a.More, h)
		}
	}
	return a
}

// cases are the shapes other than first the read whose learned site is p
// (nil for none) met (jitPolySeenOp), as ssa.PropertyCase has them: the
// code keeps them and their holders.
func (fb *jitFeedback) cases(p *jitPolySite, first uintptr) []ssa.PropertyCase {
	if p == nil {
		return nil
	}
	// Counted first, so that the list is made once at its size, from the
	// compile scratch where the keep has one.
	n := 0
	for _, c := range p.cases {
		if uintptr(unsafe.Pointer(c.shape)) != first {
			n++
		}
	}
	for i := range p.reads {
		if uintptr(unsafe.Pointer(p.reads[i].shape)) != first {
			n++
		}
	}
	if n == 0 {
		return nil
	}
	// The shapes and the holders go to the root's feedback, as every
	// site's do: the placed code keeps it (jitRegPlaceWith), and with it
	// what the code compares with by address, while a callee's feedback,
	// and its own lists, are the compile's, dropped at the placement.
	keep := fb.keep()
	var cases []ssa.PropertyCase
	if sc := keep.scratch; sc != nil {
		cases = sc.allocPropCases(n)
	} else {
		cases = make([]ssa.PropertyCase, 0, n)
	}
	for _, c := range p.cases {
		if uintptr(unsafe.Pointer(c.shape)) == first {
			continue
		}
		k := ssa.PropertyCase{Shape: uintptr(unsafe.Pointer(c.shape)), Index: c.idx}
		keep.shapes = append(keep.shapes, c.shape)
		for i, h := range [2]struct {
			p Object
			s *shape
		}{{c.p1, c.s1}, {c.p2, c.s2}} {
			if h.p == 0 {
				break
			}
			k.Holders[i] = ssa.Holder{Object: uintptr(h.p), Shape: uintptr(unsafe.Pointer(h.s))}
			keep.shapes, keep.holders = append(keep.shapes, h.s), append(keep.holders, h.p)
		}
		cases = append(cases, k)
	}
	for i := range p.reads {
		if d := &p.reads[i]; uintptr(unsafe.Pointer(d.shape)) != first {
			if k, ok := fb.deepCase(d); ok {
				cases = append(cases, k)
			}
		}
	}
	return cases
}

// deepCase is a read's case past what a cache holds (jitDeepRead), whose
// shapes and prototypes the code keeps, or false for a read that does not
// name all of them (whole): a case without holders is one of a property
// the object has itself, so a read that lost its prototypes is no case.
// None does while what a parking clears is the parked state's own;
// jitDeepReadsRefused counts them, which the package's tests hold at none.
func (fb *jitFeedback) deepCase(d *jitDeepRead) (ssa.PropertyCase, bool) {
	if !d.whole() {
		jitDeepReadsRefused.Add(1)
		return ssa.PropertyCase{}, false
	}
	k := ssa.PropertyCase{Shape: uintptr(unsafe.Pointer(d.shape)), Index: d.idx}
	keep := fb.keep()
	keep.shapes = append(keep.shapes, d.shape)
	if n := int(d.n) - len(k.Holders); n > 0 {
		if sc := keep.scratch; sc != nil {
			k.More = sc.allocHolders(n)
		} else {
			k.More = make([]ssa.Holder, 0, n)
		}
	}
	for i, up := range d.up[:d.n] {
		h := ssa.Holder{Object: uintptr(up), Shape: uintptr(unsafe.Pointer(d.shapes[i]))}
		keep.shapes, keep.holders = append(keep.shapes, d.shapes[i]), append(keep.holders, up)
		if i < len(k.Holders) {
			k.Holders[i] = h
		} else {
			k.More = append(k.More, h)
		}
	}
	return k, true
}

// jitDeepReadsRefused counts the reads deepCase refused, on any goroutine.
var jitDeepReadsRefused atomic.Int64

// deepCasesOf is the cases of the read whose learned site is p (nil for
// none), its cache c (nil for none), whose property is past the two
// prototypes a cache holds: those the code met at its exits, and those the
// cache's reads met.
func (fb *jitFeedback) deepCasesOf(x *jitPropCtx, p *jitPolySite, c *propCache) []ssa.PropertyCase {
	var cases []ssa.PropertyCase
	if x.learned && !x.callee {
		cases = fb.cases(p, 0)
	}
	if c != nil && c.seenOf() != nil {
		reads := c.seenOf().reads
		for i := range reads {
			d := &reads[i]
			if len(cases) < jitPropertyCases && !slices.ContainsFunc(cases, func(k ssa.PropertyCase) bool { return k.Shape == uintptr(unsafe.Pointer(d.shape)) }) {
				if k, ok := fb.deepCase(d); ok {
					cases = append(cases, k)
				}
			}
		}
	}
	return cases
}

// siteOf is the site of a read of key, or a write, as cache c knows it,
// the heap as it is.
func (fb *jitFeedback) siteOf(key Atom, write bool, c *propCache) (ssa.PropertySite, bool) {
	fb.live.r = fb.r
	return fb.siteFrom(key, write, c, &fb.live)
}

// siteFrom is siteOf's, of the heap as src has it (jitPropSrc).
func (fb *jitFeedback) siteFrom(key Atom, write bool, c *propCache, src jitPropSrc) (ssa.PropertySite, bool) {
	site := ssa.PropertySite{Key: uint32(key)}
	k := fb.keep()
	if write && c.next != nil && c.next != setterNext && !c.getter {
		site.Add = fb.add(c, src)
		return site, true
	}
	if c.shape == nil || c.shape == noShape || c.shape == dictShape || c.cell != nil || c.getter || c.next != nil || c.idx < 0 {
		// Nothing native code is compiled for: an entry for dictionary
		// objects (dictShape) answers by a lookup in the object's table,
		// and one of a chain's cell (protoCell) by the cell.
		return site, true
	}
	if c.p1 == 0 {
		if c.idx < c.shape.n {
			k.shapes = append(k.shapes, src.keep(c.shape))
			site.Shape, site.Index = uintptr(unsafe.Pointer(c.shape)), c.idx
		}
		return site, true
	}
	// Found on a prototype (propCache.holder): the receiver's shape, then
	// each prototype's, which the code compares as the cache does, and
	// the index in the last one's table. A read only: a write makes a
	// property of the receiver's own.
	last := c.s1
	if c.p2 != 0 {
		last = c.s2
	}
	if write || c.s1 == nil || c.s1 == noShape || c.p2 != 0 && (c.s2 == nil || c.s2 == noShape) || c.idx >= last.n {
		return site, true
	}
	k.shapes = append(k.shapes, src.keep(c.shape), src.keep(c.s1))
	k.holders = append(k.holders, c.p1)
	site.Holders[0] = ssa.Holder{Object: uintptr(c.p1), Shape: uintptr(unsafe.Pointer(c.s1))}
	if c.p2 != 0 {
		k.shapes = append(k.shapes, src.keep(c.s2))
		k.holders = append(k.holders, c.p2)
		site.Holders[1] = ssa.Holder{Object: uintptr(c.p2), Shape: uintptr(unsafe.Pointer(c.s2))}
	}
	site.Shape, site.Index = uintptr(unsafe.Pointer(c.shape)), c.idx
	return site, true
}

// add is what a write whose cache adds its property adds (propCache.adds),
// as ssa.PropertyAdd has it, or nil for one native code leaves to Go: one
// whose next shape wants its table's index built (appendTransition). The
// code keeps the shapes and prototypes it compares.
func (fb *jitFeedback) add(c *propCache, src jitPropSrc) *ssa.PropertyAdd {
	next := c.next
	if c.shape == nil || c.shape == noShape || src.unindexed(next) {
		return nil
	}
	if c.cell != nil {
		// An addition past a chain longer than the entry holds, which it
		// checks by the chain's cell (fillChainStore): compiled as the
		// additions along such chains are, for each prototype as it is.
		if d, ok := src.cellAdd(c); ok {
			return fb.deepAdd(d, src)
		}
		return nil
	}
	val := ssa.PropertyAdd{From: uintptr(unsafe.Pointer(c.shape)), Next: uintptr(unsafe.Pointer(next)), Flags: uint8(next.flags), Slot: next.n}
	for i, h := range [2]struct {
		p Object
		s *shape
	}{{c.p1, c.s1}, {c.p2, c.s2}} {
		if h.p == 0 {
			break
		}
		if h.s == nil || h.s == noShape {
			return nil
		}
		val.Protos[i] = ssa.Holder{Object: uintptr(h.p), Shape: uintptr(unsafe.Pointer(h.s))}
	}
	k := fb.keep()
	var add *ssa.PropertyAdd
	if sc := k.scratch; sc != nil {
		add = sc.newPropAdd()
	} else {
		add = new(ssa.PropertyAdd)
	}
	*add = val
	k.shapes = append(k.shapes, src.keep(c.shape), src.keep(next))
	for i, h := range [2]struct {
		p Object
		s *shape
	}{{c.p1, c.s1}, {c.p2, c.s2}} {
		if add.Protos[i].Object != 0 {
			k.shapes, k.holders = append(k.shapes, src.keep(h.s)), append(k.holders, h.p)
		}
	}
	return add
}

// jitStringMethod is String.prototype.charCodeAt for native code: the
// intrinsic, while the prototype still has it as it was made; and
// otherwise nothing.
func (r *Runtime) jitStringMethod() Value {
	if !r.jitCharCodeAt.IsObject() {
		return 0
	}
	s := r.jit
	if !s.charCodeAtKnown {
		s.charCodeAtKey, s.charCodeAtKnown = r.atoms.intern("charCodeAt"), true
	}
	m := r.objGetOwn(r.proto.str, s.charCodeAtKey)
	if !m.ok() || m.flags()&^propDefault != 0 || !m.value().StrictEquals(r.jitCharCodeAt) {
		return 0
	}
	return r.jitCharCodeAt
}

// jitSSAStats counts what one function's new-pipeline code does. Each
// entry starts a native stretch, which ends in a return, an exit to Go or
// a failed guard (ended counts those two), or a poll; work estimates, in
// slot IR instructions, what the stretches did natively.
type jitSSAStats struct {
	entries, hosts, guards, polls uint64
	ended, work                   uint64
	// resumed counts the entries that went on after a poll (jitRegGoOnAt),
	// which goes on with the stretch it paused: no stretch of their own.
	resumed uint64
	// goCalls counts the calls native code had Go make (jitGoCall), and
	// caught those of them whose throw native code took at the frame's
	// handler (jitRegCaughtValue); nestedGoCalls and nestedCaught count
	// those of each the code made as a native callee (jitRegRun's own -1),
	// which its callers' stretches hold, not one of its own: their work is
	// calleeWork, and jitRegCalleeProfit judges them.
	goCalls, caught             uint64
	nestedGoCalls, nestedCaught uint64
	// calleeGoCalls counts those it made as a native callee
	// (jitRegGoCallNested), and calleeWork the work done before each since
	// the run's native code last went on from Go (jitRegCalleeProfit),
	// since its calls in (jitLink's in) were last counted from 0.
	calleeGoCalls, calleeWork uint64
	// runGoCalls counts those it made in runs begun at a loop that Go makes
	// for good, and runWork the work done before each since the run began or
	// last went on from one (jitRegRunGoProfit); osrStretches the stretches
	// begun at a loop by on-stack replacement, and osrWork the work they did
	// (jitRegStretchWork) -- each since Go last began entering the code again
	// (jitRegRetrySlow).
	runGoCalls, runWork   uint64
	osrStretches, osrWork uint64
	// judged is how many stretches, calls of Go included, there had been
	// when jitRegStretchWork last judged the code.
	judged uint64
	// workBase and stretchBase are the work the code is judged by
	// (jitEntry's judgedWork) and the stretches when Go last began
	// entering the code again (jitRegRetrySlow): it is judged by what it
	// has done since.
	workBase, stretchBase uint64
}

// jitSSAProbe is how many native stretches a function runs between looks
// at whether its native code pays (jitRegStretchWork), and jitSSAMinWork
// the work a stretch must do, on average, for it to: an entry, and the exit
// or return that ends the stretch, cost what the interpreter takes for
// about that many instructions. 20 came from the V8 suite's medians with
// an earlier interpreter (10 left Richards' task methods, called from the
// interpreter and calling out again, native at a loss). The crossing
// itself, measured: an interpreted loop calling a function of N register
// instructions -- an element read and N-2 additions, whose work a stretch
// counts one for one (other code's lowered instructions run to 1.4 times
// its register instructions) -- its code always entered against never
// compiled, ns a call, the best of two placements' runs, on a Ryzen 5
// 3600:
//
//	N    interpreted  native  native - interpreted
//	5         90.4     192.2        +101.8
//	10       100.6     196.0         +95.4
//	20       145.0     196.0         +51.0
//	40       198.7     203.6          +4.9
//	80       316.3     228.9         -87.4
//
// Native code pays from about 42 (40 + 40 × 4.9/92.3): the round trip from
// the interpreter costs some 190 ns, against the 75 ns of the interpreter's
// own call, and the interpreter about 3 ns an instruction of this kind,
// native code about 0.5. The threshold stays at 20 all the same, since
// the measure is blind where code calls natively. A stretch counts a
// native call only as its callee's start poll, a back edge at the
// caller's own loops' mean length, and none of the callee's work. Most
// of the code 42 judged slow was such code: of the functions Octane's
// Typescript first judged slow at 42, 55 of 66 call natively. A rule
// that left code with native call sites unjudged also left code whose
// calls went through Go or exited at every entry. What the round trip
// costs is the baseline tier's to remove, and what a stretch's native
// calls did is for a count per run.
const (
	jitSSAProbe   = 64
	jitSSAMinWork = 20
)

// jitDeclinedNum / jitDeclinedDen is what a native callee's call costs
// where native callers no longer call it and Go runs it in the interpreter
// (notNative), in calls of Go its native code makes: 2.5 of them, what a
// call in saves in the callee's judgment (jitRegCalleeProfit). Counted as
// user instructions, a Threadripper PRO 9985WX: a native loop calls a
// callee that makes k = 1 to 8 calls of one kind, the callee called
// natively against declined; the slopes over k are what one call of Go
// costs in native code and in the interpreter, the intercepts' difference
// what declining a call costs, and that over the slopes' difference the
// calls of Go a call in is worth, with both tiers and with the optimizing
// tier alone.
//
//	call of Go                    native  declined  a call declined  worth
//	Object(x)                      1,263       569            1,846  2.7  2.9
//	[1].forEach(Boolean)           2,399     1,681            1,888  2.6  3.1
//	[1,2,3].slice                  2,758     2,165            1,809  3.1  3.7
//	Object.keys                    2,274     1,754            1,759  3.4  4.0
//	apply of a script function     3,581     3,036            1,820  3.3  4.3
//	push and shift                 1,465       999            1,957  4.2  5.8
//	instanceof, by a method        2,253       856            1,908  1.4  1.4
//	an operator's toString         3,318     1,762            1,851  1.2  1.2
//	a bound function               3,610     1,000            2,517  1.0  0.8
//	new Map                        4,487     2,247            2,127  0.9  0.9
//	a proxy's property             3,504     1,008            2,044  0.8  0.8
//	a built-in getter              3,372       662            1,998  0.7  0.7
//	a script getter                4,167     1,318            2,068  0.7  0.7
//	new of a script function       4,430     1,399            2,094  0.7  0.7
//	a Map's size                   3,837       612            1,929  0.6  0.6
//
// It fits the first six, a built-in's calls made with the caller's frame
// put off (jitRegBuiltinPutOff), at the low end of their range. The others
// are made on the level's own frame, which Go makes for them, and a call in
// is worth 0.6 to 1.4 of those: a callee of one or two of them a call and
// little else stays native at a loss. A price for each kind ran no fewer
// instructions over Web Tooling than this one.
//
// arm64's prices are amd64's: counted alike, both under an emulator and
// over the first calls, Object's and Object.keys' are within 12 in 100 of
// each other's.
const (
	jitDeclinedNum = 5
	jitDeclinedDen = 2
)

// jitShared is what every context native code runs in shares with the one
// it was called from (abi.Context): where the global names are, the
// VM's stack. How deep calls may go they share in one place
// (jitState.bounds).
type jitShared struct {
	global, globalLex, strMethods uintptr
	lexNames, stackBase           unsafe.Pointer
	stackEnd                      uint64
	// charCodeAt is String.prototype.charCodeAt as native code calls it
	// (jitStringMethod), which every level's code reads in its own
	// context: written only into a run's own, a native callee's charCodeAt
	// left native code at every call -- Crypto's intAt, until its callers
	// stopped calling it natively, and then Go ran each of its calls.
	// The function's object, or nil, so that the struct compares: a
	// Value's word is a NaN, unequal to itself. strProto, strShape and
	// ccOffset are where it is in String.prototype (abi.Context's
	// StringProto), when it is there.
	charCodeAt Object
	strProto   Object
	strShape   *shape
	ccOffset   uint64
	// realm is, where global is a realm's scope -- its global object, or
	// the object a host made it a context of -- and not a module's
	// environment, that realm: a callee of the realm with no environment
	// of its own has the contexts' scope, which the bridge's check asks by
	// the realm (bridgeCheck), and which a host's making the realm a
	// context of another object lets go of (jitScopeChanged).
	realm unsafe.Pointer
}

// jitShareContexts writes what the contexts share into context idx, which
// code is entered in, and every one past it, which its native calls run
// in, when it is not what they hold: a native call then writes none of it.
// They hold it from the last time it was written (jitSharedContexts), if
// that was from idx or before, as nothing else writes it. How deep the
// calls may go from idx, which the VM's depth at the entry decides, is
// written once for them all (abi.Bounds).
func (r *Runtime) jitShareContexts(idx int, f *frame) {
	s := r.jit
	// The level past the deepest the VM's frames allow, and how many of the
	// levels have contexts so far (abi.Bounds' LevelLimit).
	// The level whose frame is tailCallDepth deep, the run's frame at
	// idx, the tail level (jitBoundsFor).
	bounds, levelBound := r.jitBoundsFor(idx, r.frameDepth)
	s.levelBound = levelBound
	s.jitBoundsWritten()
	if bounds != s.bounds {
		s.bounds = bounds
		s.ssaSharedGen++
	}
	if s.ssaSharedFrom <= idx && r.jitSharedHolds(&s.ssaShared, f) {
		return
	}
	s.sharedLooks++
	sh := jitShared{
		global: uintptr(f.cl.scope()), lexNames: unsafe.Pointer(&r.lexNames),
		stackBase: unsafe.Pointer(unsafe.SliceData(r.stack)), stackEnd: r.jitStackEnd(),
	}
	if f.cl.env == 0 {
		sh.realm = unsafe.Pointer(f.cl.realm)
	}
	if r.isGlobalScope(f.cl.scope()) {
		// The interpreter reads a script's lexical bindings where the
		// scope is the realm's (globalLexProp).
		sh.globalLex = uintptr(r.globalLex)
	}
	if p := r.proto.str; p != 0 {
		sh.strMethods = uintptr(p)
	}
	if m := r.jitStringMethod(); m.IsObject() {
		sh.charCodeAt = m.Object()
		if p := r.proto.str; r.objShape(p) != nil {
			if i := r.objFindOwn(p, s.charCodeAtKey); i >= 0 {
				// Its shape remembered: a change of its layout gives it
				// another, which native code's check then misses.
				sh.strProto, sh.strShape = p, r.rememberObj(p)
				sh.ccOffset = uint64(i) * uint64(jitEncoding.ValueSize)
			}
		}
	}
	if sh == s.ssaShared && s.ssaSharedFrom <= idx {
		return
	}
	// The job queue's words, read once, before the loops that share them:
	// the count is the length word of the queue's slice, a sum past a
	// field's address, which made in the loop is moved to before it.
	jobHead, jobCount := &r.jobHead, jitJobCount(r)
	cageBase := r.heap.Base()
	shapeTable := jitShapeTableAddr(r)
	rememberObj := jitRememberObjAddr()
	elemBarrier := jitElemBarrierAddr()
	cursor, limit := r.heap.BumpPtrs()
	if r.meter != nil {
		// What a limited heap allocates is Go's to count.
		cursor, limit = &jitNoBump, &jitNoBump
	}
	share := func(c *abi.Context) {
		c.StackBase, c.StackEnd = sh.stackBase, sh.stackEnd
		c.StackTop, c.StackHigh = &r.stackTop, &r.stackHigh
		c.BackEdges, c.GlobalEpoch, c.TypedEpoch = &r.backEdges, &r.shapes.globalEpoch, &r.typedEpoch
		c.JobHead, c.JobCount = jobHead, jobCount
		c.Global, c.LexNames, c.GlobalLex, c.StringMethods = sh.global, sh.lexNames, sh.globalLex, sh.strMethods
		c.CharCodeAt = abi.Slot{}
		if sh.charCodeAt != 0 {
			c.CharCodeAt.Num = uint64(Obj(sh.charCodeAt))
		}
		c.StringProto, c.StringShape, c.CharCodeAtOffset = uintptr(sh.strProto), unsafe.Pointer(sh.strShape), sh.ccOffset
		c.CageBase, c.ShapeTable = cageBase, shapeTable
		tagObj := heap.TagObject
		c.ObjCageBase = cageBase - uintptr(tagObj<<3)
		c.RememberObj, c.ElemBarrier = rememberObj, elemBarrier
		c.AllocCursor, c.AllocLimit = uintptr(unsafe.Pointer(cursor)), uintptr(unsafe.Pointer(limit))
		c.Consts[0], c.Consts[1] = heap.TagObject, heap.TagString
	}
	for _, c := range s.ssaCtxs[idx:] {
		share(c)
	}
	if s.rtCtx != nil {
		share(s.rtCtx)
	}
	s.ssaShared, s.ssaSharedFrom = sh, idx
	s.ssaSharedGen++
}

// jitShapeTableAddr is where native code finds the table of shapes: its
// first element's address (abi.Context's ShapeTable).
func jitShapeTableAddr(r *Runtime) uintptr {
	return uintptr(unsafe.Pointer(unsafe.SliceData(r.shapeTable)))
}

// jitShapeTableGrew has every context name the table of shapes made anew.
func (r *Runtime) jitShapeTableGrew() {
	if r.jit == nil {
		return
	}
	at := jitShapeTableAddr(r)
	for _, c := range r.jit.ssaCtxs {
		c.ShapeTable = at
	}
	if c := r.jit.rtCtx; c != nil {
		c.ShapeTable = at
	}
}

// jitNoBump is the bump cursor and its limit that native code sees in a
// runtime with a memory limit: no room, so that Go makes the allocation.
var jitNoBump uintptr

// jitContexts is how many contexts are made first: one for each run of
// native code (jitRegStretch), each native call another (abi.Context.Level);
// and as many more as there are each time they run out, as a stack grows, as
// deep as the VM's frames may go (jitContextsMost). A context is some 22 KB:
// the first jitContexts are of the JIT's budget (jitBudget), which every
// runtime that runs native code holds; the rest are the native levels'
// stack, as V8's optimized frames are on the machine stack and not in its
// code space, which a recursion takes as it deepens and gives back once it
// has returned (jitShrinkContexts). With at most 96 of them, AWFY's Havlak,
// whose depth-first search recurses deeper, ran its deeper levels in the
// interpreter, and EarleyBoyer's unifier had finished most of its calls in
// Go with no more than 24.
const jitContexts = 4

// jitContextsMost is how many contexts there may be: one for each frame the
// VM allows (Config.MaxCallDepth, N), and one past the last a run begins in,
// which its start needs (jitRegStretch). A run d frames deep begins in a
// context below d (jitRegStretchBegin asks in the tests), and each level of
// it, and each frame its code inlines (jitRegLevelsFit), is a frame past its
// own and has its view as many contexts past the run's: none lies past N.
// Where there is none for a run the interpreter runs the frame
// (jitRunContexts). A native call takes no context and asks for none: the
// frames' depth alone limits it (abi.Bounds' DepthLimit), and past it the
// call is Go's, which throws the interpreter's RangeError.
func (r *Runtime) jitContextsMost() int { return r.maxFrames + 2 }

// jitContextsFor makes the contexts up to context k, where Go makes its view
// of a native level or finds a level's own: a level that runs has its frame
// inside the limit, so its context is one there may be (jitContextsMost). One
// past that is no level's, and what named it is wrong. Asked at every start
// of code that inlines and at every call of Go from a native callee, it
// inlines, and calls only where there are fewer -- and, in the build with the
// checks, for the test's hook.
func (r *Runtime) jitContextsFor(k int) {
	if k >= len(r.jit.ssaCtxs) || verifyWindows && r.jit.noContextFor != nil {
		r.jitMakeContexts(k)
	}
}

// jitMakeContexts is jitContextsFor where context k is not made, or the
// test's hook is asked first.
func (r *Runtime) jitMakeContexts(k int) {
	s := r.jit
	if h := s.noContextFor; h != nil && h(r, k) {
		panic("vm: no context for a native level, a test's")
	}
	for len(s.ssaCtxs) <= k {
		if !r.jitGrowContexts() {
			panic("vm: a native level's context past those the frames allow: " + strconv.Itoa(k) + " of " + strconv.Itoa(len(s.ssaCtxs)))
		}
	}
}

// jitGrowTo is s with room for n elements, its length as it is.
func jitGrowTo[T any](s []T, n int) []T {
	if cap(s) >= n {
		return s
	}
	return append(make([]T, 0, n), s...)
}

// forgetStack clears the pointers into the value stack of what the runtime, which is being
// closed, has no more: as forgetStates does, for the contexts, their In words and what they
// share.
func (s *jitState) forgetStack() {
	for _, c := range s.ssaCtxs {
		*c = abi.Context{}
	}
	if s.rtCtx != nil {
		*s.rtCtx = abi.Context{}
	}
	for _, in := range s.inBlocks {
		clear(in)
	}
	s.rtIn = abi.InWords{}
	s.ssaShared.stackBase = nil
}

// jitGrowContexts adds a chunk of contexts -- jitContexts, or as many as
// there are -- if there are fewer than there may be (jitContextsMost), and
// reports whether it did.
func (r *Runtime) jitGrowContexts() bool {
	n := len(r.jit.ssaCtxs)
	return r.jitAddContexts(min(max(n, jitContexts), r.jitContextsMost()-n))
}

// jitAddContexts adds a chunk of add contexts, linked to the last, and
// reports whether it did: none if add is not above 0, and the
// first chunk if the JIT's budget has the room for it, the others
// whatever the budget holds, as a deeper recursion needs them. The others
// stay where they are, and native code may be running in them, its
// callers' ReturnTo and Prev pointing at them; each new one holds what they
// share (jitShareContexts).
func (r *Runtime) jitAddContexts(add int) bool {
	s := r.jit
	old := len(s.ssaCtxs)
	if add <= 0 {
		return false
	}
	if old < jitContexts {
		s.budget = r.jitBudget()
		if !s.makeRoom(add * jitContextShare) {
			return false
		}
	}
	// Each context's places in what is kept by context, made here in the
	// room made for them: grown as runs reach them, they took room no one
	// had made.
	s.ssaCtxs = jitGrowTo(s.ssaCtxs, old+add)
	s.goRuns = jitGrowTo(s.goRuns, old+add)
	s.calleeOpen = jitGrowTo(s.calleeOpen, old+add)
	chunk := make([]abi.Context, add)
	// Each context's In words, apart from the contexts (abi.Context's In).
	ins := make([]abi.InWords, add)
	s.inBlocks = append(s.inBlocks, ins)
	if s.charStrings == nil {
		s.charStrings = new([256]Value)
		for b := range s.charStrings {
			if b < 128 {
				s.charStrings[b] = Str(r.asciiCharString(byte(b)))
			} else {
				s.charStrings[b] = Str(r.latin1CharString(byte(b)))
			}
		}
	}
	mega := s.mega
	if mega == nil {
		mega = &megaNone
	}
	for i := range chunk {
		chunk[i].Host = unsafe.Pointer(r)
		chunk[i].CharStrings = unsafe.Pointer(s.charStrings)
		chunk[i].SetConsts(&s.enc)
		jitLevelOf(&chunk[i]).SetIndex(uint64(old + i))
		chunk[i].Bounds, chunk[i].Hints = &s.bounds, &s.hintTable
		chunk[i].Mega = mega
		// Its calls of Go of callees the handlers may run go to jitIn,
		// which makes them on the innermost run's loop's native context
		// where it has one (jitInRegion).
		chunk[i].Region = r.jitInRegion()
		chunk[i].SetIns(&ins[i])
		if s.spentArg != 0 {
			jitClearGoArgs(&chunk[i])
		}
		s.ssaCtxs = append(s.ssaCtxs, &chunk[i])
	}
	for i := max(old, 1); i < len(s.ssaCtxs); i++ {
		c, prev := s.ssaCtxs[i], s.ssaCtxs[i-1]
		prev.Next, c.Prev = unsafe.Pointer(c), unsafe.Pointer(prev)
	}
	if s.rtCtx == nil {
		// The runtime context, made with the first chunk, as each of its
		// contexts is.
		rt := &abi.Context{Host: unsafe.Pointer(r), CharStrings: unsafe.Pointer(s.charStrings), Bounds: &s.bounds,
			Hints: &s.hintTable, Mega: mega, Region: r.jitInRegion()}
		rt.SetIns(&s.rtIn)
		rt.SetConsts(&s.enc)
		if s.spentArg != 0 {
			jitClearGoArgs(rt)
		}
		s.rtCtx = rt
	}
	if old == 0 {
		// The first context's Prev: a stand-in whose Next is it, where a
		// level the handlers' bridge entered in it returns (mir's
		// returnTail reads the Prev's frame addresses, the bridge's
		// adapter its Next).
		stub := new(jitCtxStub)
		stub.next = unsafe.Pointer(s.ssaCtxs[0])
		s.ssaCtxs[0].Prev = unsafe.Pointer(stub)
	}
	s.ctxMost = max(s.ctxMost, len(s.ssaCtxs))
	s.runCtxs = len(s.ssaCtxs)
	if old == 0 {
		return true
	}
	n := uint64(len(s.ssaCtxs))
	last := s.ssaCtxs[old-1]
	for _, c := range s.ssaCtxs[old:] {
		c.StackBase, c.StackEnd, c.StackTop, c.StackHigh = last.StackBase, last.StackEnd, last.StackTop, last.StackHigh
		c.BackEdges, c.Global, c.LexNames, c.GlobalLex = last.BackEdges, last.Global, last.LexNames, last.GlobalLex
		c.GlobalEpoch, c.TypedEpoch = last.GlobalEpoch, last.TypedEpoch
		c.JobHead, c.JobCount = last.JobHead, last.JobCount
		c.StringMethods = last.StringMethods
		c.CharCodeAt = last.CharCodeAt
		c.StringProto, c.StringShape, c.CharCodeAtOffset = last.StringProto, last.StringShape, last.CharCodeAtOffset
		c.CageBase, c.ShapeTable = last.CageBase, last.ShapeTable
		c.ObjCageBase = last.ObjCageBase
		c.RememberObj, c.ElemBarrier = last.RememberObj, last.ElemBarrier
		c.AllocCursor, c.AllocLimit = last.AllocCursor, last.AllocLimit
		c.Consts[0], c.Consts[1] = last.Consts[0], last.Consts[1]
	}
	if s.bounds.LevelLimit == uint64(old) && s.levelBound > uint64(old) {
		// The levels that have contexts now, to the VM's frames' limit.
		s.bounds.LevelLimit = min(n, s.levelBound)
		s.ssaSharedGen++
		s.jitBoundsWritten()
	}
	return true
}

// jitShrinkContexts gives back the chunks of contexts (jitGrowContexts)
// past every one native code runs in now and every one it has run in
// since the last look, a flush's tick before (flush), as Go shrinks a
// goroutine's stack that has used less than it holds: a recursion that
// went deep once keeps none of its contexts, one that recurses as deep
// again within a tick keeps them all. One runs now below ctxTop, which
// a run Go begins, and a call of Go from native code, moves past every
// level it is under; or is a native level past it a call has made
// (abi.Context's Live), which Go has yet to finish or read: a call of Go
// that moves no ctxTop, a loop's poll in a callee (ssa.GoPoll), looks
// while the call is under way. One has run
// since if its frame's locals were set (Locals), which a run's entry and
// every native call's callee (mir's callEntry) set, and which the look
// clears in every context past those running, for the next to see. What
// stays ends where a chunk ends (inBlocks), one past the deepest kept, for a
// run begun there: a chunk is one array, kept whole or let go of whole.
// None of what native code runs in moves.
func (s *jitState) jitShrinkContexts() {
	n := len(s.ssaCtxs)
	if n <= jitContexts {
		return
	}
	// Past each, the contexts its code's exits may make its inlined
	// frames in, checked at its entry alone (jitState's regLevels).
	keep := s.ctxTop + 1 + s.regLevels
	for i := s.ctxTop; i < n; i++ {
		c := s.ssaCtxs[i]
		if jitLevelOf(c).Live() != 0 {
			keep = max(keep, i+2+s.regLevels)
			continue
		}
		if jitLevelOf(c).Locals() != nil {
			keep = max(keep, i+2+s.regLevels)
			jitLevelOf(c).SetLocals(nil)
		}
	}
	end, blocks := 0, 0
	for end < min(keep, n) {
		end += len(s.inBlocks[blocks])
		blocks++
	}
	if end >= n {
		return
	}
	for i := end; i < n; i++ {
		s.ssaCtxs[i] = nil
	}
	s.ssaCtxs[end-1].Next = nil
	s.ssaCtxs = append([]*abi.Context(nil), s.ssaCtxs[:end]...)
	clear(s.inBlocks[blocks:])
	s.inBlocks = s.inBlocks[:blocks]
	s.runCtxs = end
	s.goRuns = jitShrinkTo(s.goRuns, end, s.ctxTop == 0)
	s.regRuns = jitShrinkTo(s.regRuns, end, s.ctxTop == 0)
	s.calleeOpen = jitShrinkTo(s.calleeOpen, end, s.ctxTop == 0)
	if s.bounds.LevelLimit > uint64(end) {
		s.bounds.LevelLimit = uint64(end)
		s.ssaSharedGen++
		s.jitBoundsWritten()
	}
	if s.ssaSharedFrom > end {
		s.ssaSharedFrom = end
	}
	if c := s.ssaCtx; c != nil && jitLevelOf(c).Index() >= uint64(end) {
		// The context last entered, a run's that has ended: let go with
		// its chunk.
		s.ssaCtx = s.ssaCtxs[0]
	}
	s.ctxShrunk++
}

// jitShrinkTo is s with no more than n elements, what it held past them
// -- a run's by context, gone with the contexts (jitShrinkContexts) --
// cleared, in an array of its own if move says no run is under way: a run
// keeps a pointer to its own element across the calls of Go it makes.
func jitShrinkTo[T any](s []T, n int, move bool) []T {
	if len(s) > n {
		clear(s[n:])
		s = s[:n]
	}
	if !move || cap(s) <= n {
		return s
	}
	return append(make([]T, 0, n), s...)
}

// jitDerivedResult is a derived construction's result, from what its
// frame's run gave, as constructWithTarget makes it: an object; undefined
// returned before super(), a ReferenceError; anything else, a TypeError,
// thrown at the construction, which the constructor's own try does not
// catch.
func (r *Runtime) jitDerivedResult(v Value, err error) (Value, error) {
	switch {
	case err == errNoSuper:
		return Undefined, r.throwError(errReference, "%s", errNoSuper.Error())
	case err != nil:
		return Undefined, err
	case !v.IsObject():
		return Undefined, r.throwTypeError(errDerivedReturn)
	}
	return v, nil
}

// jitDerivedFrame gives f, a frame Go makes for a derived constructor's
// level l, which a native construction called (ssa.CallSite's Derived),
// what runFD gives a derived construction's frame, from its header h, read
// by the level itself (jitLevelHeaders): its function (abi.LevelFunction),
// new.target, instance, and a binding of its this, bound if its super()
// bound it (LevelThisNum): the runtime's cell for f's depth, the newest
// frame's, where nothing keeps it past the frame (regThisBinding).
func (r *Runtime) jitDerivedFrame(f *frame, l *jitRegLevel, h jitHeaders) {
	pfn, pnt := h.at(r, abi.LevelFunction), h.at(r, abi.LevelNewTarget)
	if pfn == nil || pnt == nil || *pfn == 0 || *pnt == 0 {
		return
	}
	value := func(num abi.LevelWord) Value {
		n := h.at(r, num)
		if n == nil {
			return Undefined
		}
		return Value(*n)
	}
	f.callee = Object(*pfn)
	f.newTarget = Obj(Object(*pnt))
	this := value(abi.LevelThisNum)
	bound := !this.IsUninitialized()
	if !bound {
		this = value(abi.LevelInstanceNum)
	}
	// f, made, is one below the depth now, a call's from it.
	r.frameDepth--
	f.this, f.thisRef = this, r.regThisBinding(l.c, this)
	r.frameDepth++
	f.thisRef.init = bound
}

// jitSuperBound binds f's this to what a super() native code made gave
// (ssa.CallSite's Super), its parent finished by Go: its result if an
// object, else the instance, as superCall binds it -- a second super()
// native code does not make (mir's superParent), and the class has no
// fields for it to give (jitRegSuperTarget). The binding is the result.
func jitSuperBound(f *frame, v Value) Value {
	if f.thisRef == nil {
		return v
	}
	if !v.IsObject() {
		v = f.thisRef.value
	}
	f.this, f.thisRef.value, f.thisRef.init = v, v, true
	return v
}

// jitBindThis binds the this of f, a derived constructor's frame Go
// entered its code with, as a super() native code made bound it (its
// header's LevelThisNum), where Go has not: as the interpreter's super()
// binds the frame's binding, which a closure Go makes on f, an arrow,
// shares. Native code made such a super() only where no arrow is made
// before it (jitRegArrowBeforeSuper): none shares the binding unbound.
func (r *Runtime) jitBindThis(f *frame, ctx *abi.Context) {
	if f.thisRef == nil || f.thisRef.init || f.cl.fn.Kind != bytecode.KindDerivedConstructor {
		return
	}
	r.jitBindThisSlow(f, ctx)
}

func (r *Runtime) jitBindThisSlow(f *frame, ctx *abi.Context) {
	if this, ok := r.jitHeaderValue(ctx, abi.LevelThisNum); ok && !this.IsUninitialized() {
		f.this, f.thisRef.value, f.thisRef.init = this, this, true
	}
}

// jitSuperCall is superCall for a super() Go makes for native code
// (abi.GoCallSuper).
func (r *Runtime) jitSuperCall(f *frame, args []Value) error {
	return r.superCall(f, args)
}

// jitTargets iterates over the calls e's code makes natively and those it
// inlines, each list in turn.
func jitTargets(e *jitEntry) iter.Seq2[int, *jitInline] {
	return func(yield func(int, *jitInline) bool) {
		i := 0
		for _, list := range [2][]jitInline{e.nativeCalls, e.inlines} {
			for k := range list {
				if !yield(i, &list[k]) {
					return
				}
				i++
			}
		}
	}
}

// jitUnwindProbe is how many times native code called natively leaves
// between looks at whether it leaves too often, and jitUnwindShare the
// share of its calls it may leave from, as one in so many: Go then finishes
// every native call outside it (jitRegUnwind), which costs more than Go
// making the call.
const (
	jitUnwindProbe = 64
	jitUnwindShare = 4
)

// jitLearning reports whether e's code has met, since it was compiled,
// what a compile would take that it was not compiled for: what is to be
// compiled again for (reoptPending), or a call it has left native code at
// but not yet decided, which the compile would decide if the interpreter
// has met its target.
func jitLearning(e *jitEntry) bool {
	if e.reoptPending() {
		return true
	}
	for _, n := range e.callSites {
		if n != 0 && n < jitCallWaiting {
			return true
		}
	}
	return false
}

// jitUnwindReopts is how many times code that leaves too often when called
// natively is compiled again for it before native callers stop calling it
// (jitRegUnwound).
const jitUnwindReopts = 3

// jitNativeRetry is how many calls Go makes to code native callers no
// longer call before they call it again, doubled for each time it was
// found to leave too often, up to jitNativeBackoffs times: code that left
// while it learned what to compile for, or whose callers' objects changed,
// may not now.
const (
	jitNativeRetry    = 1024
	jitNativeBackoffs = 8
)

// jitArgument is ssa.GoArgument's answer, for the code ctx runs, a native
// callee's, whose call wrote its arguments to its context: arguments[k] -- the first operand k, the second the local
// the arguments object is kept in once made -- or, of one operand, that
// local, arguments.length; and whether it answers. While the object is
// not made, an index of the arguments is the argument, as the arguments
// object reads it -- a mapped object's too, which aliases parameters the
// function never assigns (compile's argumentsOwn), or, where it or a closure
// assigns them, the parameter the index aliases, which the code passes past
// the two operands (ir.Program's ArgumentParams) -- and their count is how
// many there are. The rest it leaves to the code's exit, where Go makes it.
func (r *Runtime) jitArgument(ctx *abi.Context) (Value, bool) {
	// A native callee's, whose call wrote them to its context
	// (jitFrameArgs).
	cl := r.jitCtxClosure(ctx)
	if jitLevelOf(ctx).Live() != abi.LiveCall || cl == nil || !jitFrameArgs(cl.fn) {
		return Undefined, false
	}
	var argBuf [abi.MaxGoArgs]Value
	args, fn := r.jitContextArgsInto(ctx, argBuf[:]), cl.fn
	if ctx.GoOp>>abi.GoOpArgcShift&0xff == 1 {
		if jitGoArg(ctx, 0).IsObject() {
			return Undefined, false
		}
		return Int(len(args)), true
	}
	k := jitGoArg(ctx, 0)
	if jitGoArg(ctx, 1).IsObject() || !k.IsNumber() {
		return Undefined, false
	}
	if kf := k.Number(); func() bool { i := uint32(kf); return float64(i) == kf && uint(i) < uint(len(args)) }() {
		i := uint32(k.Number())
		if n := int(ctx.GoOp>>abi.GoOpArgcShift&0xff) - 2; uint(i) < uint(n) && mapsArgument(fn, int(i)) {
			// The parameter the mapped object would alias, as the code
			// has it now (ir.Program's ArgumentParams): one it, or a
			// closure, assigned.
			return jitGoArg(ctx, 2+int(i)), true
		}
		return args[i], true
	}
	return Undefined, false
}

// jitFrameArgs reports whether fn's code reads its call's arguments past
// its parameters, from the frame of the VM's: a rest parameter's, the
// arguments object's, a super() of them (bytecode.Function's
// SuperForwards). A native
// call of it writes them all to its callee's context (ssa.CallSite's
// FrameArgs, abi.Context's Args), where Go finds them for the frames it
// makes of the callee's level, as V8's call pushes all of a call's
// arguments, its callee reading them past its parameters.
func jitFrameArgs(fn *bytecode.Function) bool {
	return fn.HasRest || fn.UsesArguments || fn.MappedArguments || fn.Kind == bytecode.KindDerivedConstructor && fn.SuperForwards
}

// jitFrameCallee reports whether fn's frame must have its function object
// (bytecode.Function's FrameCallee, which the compiler records): its code
// reads it -- a super reference's home
// object, push_callee's, a mapped arguments object's callee -- or an arrow
// it makes takes the home object or new.target from it. A native call of
// it writes the object to its callee's context (ssa.CallSite's Function,
// abi.Context's Function), where Go finds it for the frames it makes of the
// callee's level, as V8's frame has its function.
func jitFrameCallee(fn *bytecode.Function) bool { return fn.FrameCallee }

// jitContextArgs is the arguments a native call gave its callee, the
// level in context c, in place: in its frame's argument area, which its
// call entry laid (jitArgArea), or, for a level Go entered or whose frame
// Go expanded, where the call wrote them in its context (abi.Context's
// Args): valid while the level runs.
func (r *Runtime) jitContextArgs(c *abi.Context) []Value {
	return r.jitContextArgsInto(c, nil)
}

// jitContextArgsInto is jitContextArgs backed by buf when copying out of
// ctx.Args or ctx.Ins().RootArgs, avoiding a Go-heap allocation when buf
// is large enough and does not escape.
func (r *Runtime) jitContextArgsInto(c *abi.Context, buf []Value) []Value {
	if args, ok := r.jitArgArea(c); ok {
		return args
	}
	if jitLevelOf(c).Live() == 0 && c.ViewOf == 0 && c.In != 0 {
		return jitRootArgsInto(c, buf, min(int(c.Ins().RootArgc), len(c.Ins().RootArgs)))
	}
	return jitArgsInto(c, buf, min(int(c.Argc), len(c.Args)))
}

// jitArgArea is the arguments of the level in context c that its code's
// call or tail entry laid in its frame's argument area, past its
// registers (mir's argsEntry; abi.ExitFrame's CallRegs), as many as the
// area holds of the count in its header (abi.LevelArgc), and whether there
// is such an area: a native call's level of code that keeps its arguments,
// whose frame Go has not expanded over it -- in its view, or in its run's
// context, which holds its words at a call of Go made with no view of it
// (jitRegRunCallee).
func (r *Runtime) jitArgArea(c *abi.Context) ([]Value, bool) {
	if jitLevelOf(c).Locals() == nil || jitLevelOf(c).Live() != abi.LiveCall && !r.jitRegRunCallee(c) {
		return nil, false
	}
	f := r.jitFrameOf(c)
	if f == nil || f.Header[abi.LevelArgc] < 0 || jitExpanded(c, f) {
		return nil, false
	}
	argc, mark := jitHeaderIn(c, f, abi.LevelArgc), jitHeaderIn(c, f, abi.LevelArgcRef)
	if argc == nil || mark == nil || *(*unsafe.Pointer)(unsafe.Pointer(mark)) == unsafe.Pointer(&jitNoArgArea) {
		return nil, false
	}
	n := min(int(*argc), abi.MaxGoArgs)
	// Within the VM's stack (jitStackWord): the window's index, the area
	// past its registers, its end.
	i := r.jitStackAt(jitLevelOf(c).Locals())
	if i < 0 || i+int(f.CallRegs)+n > len(r.stack) {
		return nil, false
	}
	at := i + int(f.CallRegs)
	return r.stack[at : at+n : at+n], true
}

// jitTypeWord is the type word an interface holding x has (abi.Encoding's
// MapIterData): what native code compares an object's data with to know
// what it holds.
// The element types native code reads are the VM's: either difference
// overflows, which does not compile, unless they are the same.
const (
	_ = uint8(elemInt8-abi.ElemInt8) + uint8(abi.ElemInt8-elemInt8)
	_ = uint8(elemUint8Clamped-abi.ElemUint8Clamped) + uint8(abi.ElemUint8Clamped-elemUint8Clamped)
	_ = uint8(elemUint16-abi.ElemUint16) + uint8(abi.ElemUint16-elemUint16)
	_ = uint8(elemUint32-abi.ElemUint32) + uint8(abi.ElemUint32-elemUint32)
	_ = uint8(elemFloat16-abi.ElemFloat16) + uint8(abi.ElemFloat16-elemFloat16)
	_ = uint8(elemFloat64-abi.ElemFloat64) + uint8(abi.ElemFloat64-elemFloat64)
	_ = uint8(elemBigInt64-abi.ElemBigInt64) + uint8(abi.ElemBigInt64-elemBigInt64)
	_ = uint8(elemBigUint64-abi.ElemBigUint64) + uint8(abi.ElemBigUint64-elemBigUint64)
)

func jitTypeWord(x any) uint64 {
	return uint64((*[2]uintptr)(unsafe.Pointer(&x))[0])
}

// jitForgetHighSeen is jitStackHighLowered: Go has lowered the VM stack's
// high water, and each context forgets what it last found it at
// (abi.Context's HighSeen), which a call entry trusts never to be above
// it; their next call entries raise it again where their frames reach
// past it.
func jitForgetHighSeen(r *Runtime) {
	if r.jit == nil {
		return
	}
	if r.jit.rtCtx != nil {
		r.jit.rtCtx.HighSeen = 0
	}
	for _, c := range r.jit.ssaCtxs {
		c.HighSeen = 0
	}
}

// A cursor's released byte is the one past its done byte, where native
// code's close writes it (abi.IterReleased).
var _ [unsafe.Offsetof(iterState{}.released) - unsafe.Offsetof(iterState{}.done) - abi.IterReleased]struct{}
var _ [abi.IterReleased - (unsafe.Offsetof(iterState{}.released) - unsafe.Offsetof(iterState{}.done))]struct{}

// The polls' stamp and the clock's credit are where native code finds them by the
// counter (abi.EdgeStampDisp).
var _ [unsafe.Offsetof(Runtime{}.edgeCredit) - unsafe.Offsetof(Runtime{}.backEdges) - abi.EdgeCreditDisp]struct{}
var _ [abi.EdgeCreditDisp - (unsafe.Offsetof(Runtime{}.edgeCredit) - unsafe.Offsetof(Runtime{}.backEdges))]struct{}
var _ [unsafe.Offsetof(Runtime{}.backEdges) - unsafe.Offsetof(Runtime{}.edgeStamp) - -abi.EdgeStampDisp]struct{}
var _ [-abi.EdgeStampDisp - (unsafe.Offsetof(Runtime{}.backEdges) - unsafe.Offsetof(Runtime{}.edgeStamp))]struct{}

// jitEdgesSpared reports whether the poll just made leaves native code to give
// itself budgets for a while (Runtime.edgeStamp): nothing is due, as a budget of 1 says;
// the memory limit, which only the checks see passed, is not set; and no test
// counts the polls or has work at each, as a heap has whose collections or
// marks are forced (heap.Heap.Forced). Whether the collector marks it does not
// ask: native code calls Go no more often for that.
func jitEdgesSpared[_ any](r *Runtime) bool {
	s, t := r.jit, &r.jitTest
	return r.backEdges > 1 && r.edgesHeld == 0 && r.stopped == nil && r.meter == nil &&
		s.stressBudget == 0 && t.goCallWork == nil && t.breaks == nil && !r.heap.Forced()
}

// jitRunAwaitsPoll reports whether the run whose native code runs now is to leave
// at a poll of a loop of its own (GoPoll): its code learned what to be compiled
// again for, or newer code replaced it. While it does, a poll made in a native
// callee's loop, or in a run that Go entered for it, leaves no budgets to be
// given: most back edges may be theirs, and with a poll only so often, by time,
// the run's own loop came to one after tens of thousands of turns, each with
// the call of Go that its code is compiled again to do without.
//
// It ends with the run, with its code found invalid, and with a compile refused
// (jitRegReoptimize) or put off for want of room (reoptStuck). A run that comes
// to no loop of its own, or whose loop the newer code has no code for, has it
// for jitPollsAwaited polls of its callees' loops and ends of runs Go entered
// for it, each counted here, and no more until its own loop polled with nothing
// to leave for.
func jitRunAwaitsPoll[_ any](r *Runtime) bool {
	s := r.jit
	at := s.regRunAt - 1
	if at < 0 || at >= len(s.regRuns) {
		return false
	}
	run := &s.regRuns[at]
	e := run.e
	if e == nil || e.life == nil || e.invalid || run.awaited == jitPollsAwaited ||
		!(e.life.reopt && !e.life.reoptStuck) && r.jitRegReplacedBy(run.f, run.c, e) == nil {
		return false
	}
	run.awaited++
	return true
}

// jitPollsAwaited is how many polls of its native callees' loops, and ends of
// runs that Go entered for it, a run waits for a poll of its own loop's
// (jitRunAwaitsPoll). A budget ends at the loop's own back edge as often as one
// in the back edges of a turn. So a loop whose turns are runs of Go's comes to
// its poll within some thousand turns, whatever they run; one of native callees
// that run more than some ten thousand back edges a turn may come to none in
// the while, and then leaves as late as by polls made by time.
const jitPollsAwaited = 1 << 14

// makeClosure builds a closure from a nested function template
// (newClosure), and plans its calls (planCall) where its function's
// register code is built: what planCall asks of it is settled when it is
// made.
func (r *Runtime) makeClosure(f *frame, c Value) Object {
	o := r.newClosure(f, c)
	if fd := r.objFn(o); fd != nil && atomic.LoadPointer(&fd.closure.fn.VMCode) != nil {
		planCall(fd)
	}
	return o
}

// typedWrite stores the number v in element i of a typed array of a fixed
// length that is inside its buffer, straight into the buffer, or reports
// false where setElem has to: a view that tracks its buffer's length, one
// whose buffer has been detached or has shrunk past its end, an index past
// its own end, a value that is not a number, a BigInt or Float16 element, an
// immutable buffer. It asks the object's data for the view, which is the
// class check too. A number
// converts without running code, so nothing can change the view between the
// check and the store.
func (r *Runtime) typedWrite(o Object, i uint32, v Value) bool {
	t := r.headTyped(r.head(o))
	return t != nil && t.store(float64(i), v)
}

// jitSharedHolds reports whether sh, what the contexts hold of what they
// share, is what jitShareContexts would write for an entry into f's code:
// the same scope, stack and String.prototype, and charCodeAt there as it
// was made, at the same place in the same layout with no attribute
// changed -- a few loads, where looking it up anew had been a third of an
// entry's cost from the interpreter. A replaced charCodeAt keeps the
// layout, which its value's check sees; a changed attribute changes the
// layout, or the key's flags where the layout changes in place. A
// charCodeAt that is not the intrinsic is looked up anew at every entry.
func (r *Runtime) jitSharedHolds(sh *jitShared, f *frame) bool {
	scope := f.cl.scope()
	if sh.global != uintptr(scope) || sh.stackBase != unsafe.Pointer(unsafe.SliceData(r.stack)) || sh.stackEnd != r.jitStackEnd() {
		return false
	}
	var lex uintptr
	if r.isGlobalScope(scope) {
		lex = uintptr(r.globalLex)
	}
	p := r.proto.str
	psh := r.objShape(p)
	if sh.globalLex != lex || p == 0 || sh.strMethods != uintptr(p) || sh.strProto != p || sh.charCodeAt == 0 ||
		psh == nil || psh != sh.strShape || !r.jitCharCodeAt.IsObject() || r.jitCharCodeAt.Object() != sh.charCodeAt {
		return false
	}
	i := sh.ccOffset / uint64(unsafe.Sizeof(Value(0)))
	if i >= uint64(r.objValn(p)) {
		return false
	}
	k, v := psh.keys[i], r.objVals(p)[i]
	return k.key == r.jit.charCodeAtKey && k.flags&^propDefault == 0 && v.IsObject() && v.Object() == sh.charCodeAt
}

// growAsked grows cur from sc's slab of answers when its room runs out:
// extending in place if cur sits at the active chunk's tail and space
// remains, or moving to a larger slab slice. Placed in jit_ssa.go (JS..KO) so
// jit_scratch.go keeps JS's headroom.
func (sc *jitCompileScratch) growAsked(cur []jitRegAsked) []jitRegAsked {
	n := max(2*cap(cur), 8)
	if cap(cur) > 0 && sc.askedCI < len(sc.asked) && sc.askedPos >= cap(cur) {
		chunk := sc.asked[sc.askedCI]
		if &cur[:cap(cur)][cap(cur)-1] == &chunk[sc.askedPos-1] && sc.askedPos+(n-cap(cur)) <= len(chunk) {
			start := sc.askedPos - cap(cur)
			sc.askedPos = start + n
			return chunk[start : start+len(cur) : start+n]
		}
	}
	next := sc.allocAsked(n)
	next = append(next, cur...)
	return next
}

// appendAsked appends an empty answer to f.asked, growing it in f's compile
// scratch when full. Out of line so jit_feedback's callers keep JG's page.
//
//go:noinline
func (f *jitRegFeedback) appendAsked() *jitRegAsked {
	if len(f.asked) == cap(f.asked) {
		if sc := f.scratch(); sc != nil {
			f.asked = sc.growAsked(f.asked)
		}
	}
	f.asked = append(f.asked, jitRegAsked{})
	return &f.asked[len(f.asked)-1]
}

// newDefineAdd returns a PropertyAdd describing a literal field addition, drawn
// from f's compile scratch when attached. Out of line so defineAt keeps JG's page.
//
//go:noinline
func (f *jitRegFeedback) newDefineAdd(s, next *shape, key Atom) *ssa.PropertyAdd {
	var add *ssa.PropertyAdd
	if sc := f.scratch(); sc != nil {
		add = sc.newPropAdd()
	} else {
		add = new(ssa.PropertyAdd)
	}
	*add = ssa.PropertyAdd{From: uintptr(unsafe.Pointer(s)), Next: uintptr(unsafe.Pointer(next)), Flags: uint8(next.flags), Slot: next.n, Define: true, Key: uint32(key), Inside: s.valuesInside()}
	return add
}

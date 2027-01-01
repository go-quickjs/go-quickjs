//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bignum"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/baseline"
	"github.com/go-quickjs/go-quickjs/internal/jit/crash"
	"github.com/go-quickjs/go-quickjs/internal/jit/propread"
	"github.com/go-quickjs/go-quickjs/internal/jit/zone"
	"github.com/go-quickjs/go-quickjs/internal/vm/baselineroutines"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// The baseline tier's compiler (internal/jit/baseline): a template's
// register code compiled by templates that hold the block's numbers in
// registers, prove their types locally and read the property caches at
// their fixed addresses, every operation it does not own run by its
// handler.

// blLayout is the compiler's view of the package's layout (baseline.Layout).
var blLayout = func() *baseline.Layout {
	var ctx nativeCtx
	var pc propCache
	l := &baseline.Layout{
		CtxIP:              int32(unsafe.Offsetof(ctx.ip)),
		CtxRegs:            int32(unsafe.Offsetof(ctx.regs)),
		CtxCodeBase:        int32(unsafe.Offsetof(ctx.codeBase)),
		CtxPlainTable:      int32(unsafe.Offsetof(ctx.plainTable)),
		CtxRoutines:        int32(unsafe.Offsetof(ctx.blRoutines)),
		CtxTable:           int32(unsafe.Offsetof(ctx.table)),
		CtxIC:              int32(unsafe.Offsetof(ctx.ic)),
		CtxBudget:          int32(unsafe.Offsetof(ctx.budget)),
		CtxTagBase:         int32(unsafe.Offsetof(ctx.tagBase)),
		CtxStore:           int32(unsafe.Offsetof(ctx.storeRef)),
		CtxObjBits:         int32(unsafe.Offsetof(ctx.objBits)),
		CtxStrBits:         int32(unsafe.Offsetof(ctx.strBits)),
		CtxEmptyStr:        int32(unsafe.Offsetof(ctx.emptyStrVal)),
		CtxCageBase:        int32(unsafe.Offsetof(ctx.cageBase)),
		CtxRememberObj:     int32(unsafe.Offsetof(ctx.rememberObj)),
		CtxElemBarrier:     int32(unsafe.Offsetof(ctx.elemBarrier)),
		CtxUninit:          int32(unsafe.Offsetof(ctx.uninit)),
		CtxSymBits:         int32(unsafe.Offsetof(ctx.symBits)),
		CtxHeapBigBits:     int32(unsafe.Offsetof(ctx.heapBigBits)),
		ShapeRecordID:      int32(unsafe.Offsetof(shape{}.recordID)),
		RtShapeTable:       int32(unsafe.Offsetof(Runtime{}.shapeTable)) - int32(rtBase),
		ObjHdrFlags:        int32(unsafe.Offsetof(heap.Header{}.Flags)),
		ArrElems:           int32(unsafe.Offsetof(heap.ArrayHeader{}.Elems)),
		ArrLen:             int32(unsafe.Offsetof(heap.ArrayHeader{}.Length)),
		VAHdrSize:          heap.ValueArrayHdrSize,
		VAAllocCap:         int32(unsafe.Offsetof(heap.ValueArrayHeader{}.AllocCap)),
		VAInitLen:          int32(unsafe.Offsetof(heap.ValueArrayHeader{}.InitLen)),
		FuncExtern:         int32(unsafe.Offsetof(heap.FunctionHeader{}.Extern)),
		CellSlot:           int32(unsafe.Offsetof(heap.Header{}.Aux32)),
		ESData:             int32(unsafe.Offsetof(heap.ExternSlot{}.Data)),
		HeapRefPrefix:      uint32(heap.HeapRefPrefix),
		HeapColorMask:      heap.ColorMask,
		HeapFlagLogged:     heap.FlagLogged,
		HeapFlagHasExtern:  heap.FlagHasExtern,
		HeapFlagCarded:     heap.FlagCarded,
		KindFlatASCII:      uint8(heap.KindFlatASCIIString),
		KindFlatUTF8:       uint8(heap.KindFlatUTF8String),
		StrByteLen:         int32(unsafe.Offsetof(heap.StringHeader{}.ByteLen)),
		StrUTF8Data:        heap.FlatUTF8DataOffset,
		ClassFunction:      uint8(ClassFunction),
		ClassProxy:         uint8(ClassProxy),
		TagBoolHi:          uint32(tagBool >> 32),
		TagObjHi:           uint32(objectBits >> 32),
		TagStrHi:           uint32(stringBits >> 32),
		TagSymHi:           uint32(symbolBits >> 32),
		TagHeapBigHi:       uint32(heapBigBits >> 32),
		ShortBigHi:         uint32(shortBigBase >> 32),
		IterType:           func() uint64 { var x any = (*iterObject)(nil); return uint64((*[2]uintptr)(unsafe.Pointer(&x))[0]) }(),
		UninitWord:         tagUninit,
		AtomLength:         uint32(atomLength),
		ClassCursor:        uint8(ClassCursor),
		ItDone:             int32(unsafe.Offsetof(iterObject{}.st) + unsafe.Offsetof(iterState{}.done)),
		ItArr:              int32(unsafe.Offsetof(iterObject{}.st) + unsafe.Offsetof(iterState{}.arr)),
		ItIdx:              int32(unsafe.Offsetof(iterObject{}.st) + unsafe.Offsetof(iterState{}.idx)),
		StrAux:             int32(unsafe.Offsetof(heap.StringHeader{}.Aux16)),
		StrASCII:           int32(unsafe.Offsetof(heap.StringHeader{}.Kind)),
		FDElemOp:           int32(unsafe.Offsetof(funcData{}.elemOp)),
		FDBound:            int32(unsafe.Offsetof(funcData{}.bound)),
		ElemStrCharCodeAt:  uint8(elemStrCharCodeAt),
		CtxNF:              int32(unsafe.Offsetof(ctx.nf)),
		CtxCl:              int32(unsafe.Offsetof(ctx.cl)),
		FuncCaptures:       heap.FunctionHdrSize,
		ObjShape:           int32(unsafe.Offsetof(heap.ObjectHeader{}.Aux32)),
		ObjValp:            int32(unsafe.Offsetof(heap.ObjectHeader{}.Vals)),
		CacheSize:          int32(unsafe.Sizeof(pc)),
		CacheOwnShape:      int32(unsafe.Offsetof(pc.ownShape)),
		CacheIdx:           int32(unsafe.Offsetof(pc.idx)),
		CacheShape:         int32(unsafe.Offsetof(pc.shape)),
		CacheGetter:        int32(unsafe.Offsetof(pc.getter)),
		CacheCell:          int32(unsafe.Offsetof(pc.cell)),
		CacheP1:            int32(unsafe.Offsetof(pc.p1)),
		CacheP2:            int32(unsafe.Offsetof(pc.p2)),
		CacheS1:            int32(unsafe.Offsetof(pc.s1)),
		CacheS2:            int32(unsafe.Offsetof(pc.s2)),
		CellValid:          int32(unsafe.Offsetof(protoCell{}.valid)),
		CtxScratch:         int32(unsafe.Offsetof(ctx.scratch)),
		CtxScrV0:           int32(unsafe.Offsetof(ctx.scratch)) + 8*sV0,
		CtxBLX:             int32(unsafe.Offsetof(ctx.blX)),
		CtxNaN:             int32(unsafe.Offsetof(ctx.nan)),
		CtxTrue:            int32(unsafe.Offsetof(ctx.trueB)),
		CtxFalse:           int32(unsafe.Offsetof(ctx.falseB)),
		CtxUndef:           int32(unsafe.Offsetof(ctx.undef)),
		CtxAbsentObj:       int32(unsafe.Offsetof(ctx.absentObj)),
		CtxEpoch:           int32(unsafe.Offsetof(ctx.epoch)),
		ObjValn:            int32(unsafe.Offsetof(heap.ObjectHeader{}.Valn)),
		CacheNext:          int32(unsafe.Offsetof(pc.next)),
		CtxSetterNext:      int32(unsafe.Offsetof(ctx.setterNext)),
		ObjValc:            int32(unsafe.Offsetof(heap.ObjectHeader{}.InlineCap)),
		ShapeIndex:         int32(unsafe.Offsetof(shape{}.index)),
		ShapeNum:           int32(unsafe.Offsetof(shape{}.num)),
		FlagExtensible:     uint16(objExtensible),
		LinearScanLimit:    linearScanLimit,
		CtxNull:            int32(unsafe.Offsetof(ctx.null)),
		FlagHTMLDDA:        uint16(objHTMLDDA),
		CtxTypedEpoch:      int32(unsafe.Offsetof(ctx.typedEpoch)),
		OptGoSite:          abi.OffGoSite,
		ObjExtData:         int32(unsafe.Offsetof(heap.ExoticHeader{}.Extern)),
		TData:              int32(heap.ExoticHdrSize + unsafe.Offsetof(heap.View{}.Data)),
		TLength:            int32(heap.ExoticHdrSize + unsafe.Offsetof(heap.View{}.Length)),
		TEpoch:             int32(heap.ExoticHdrSize + unsafe.Offsetof(heap.View{}.Epoch)),
		TKind:              int32(heap.ExoticHdrSize + unsafe.Offsetof(heap.View{}.Kind)),
		FlagHasData:        uint16(objHasData),
		ClassTyped:         uint8(ClassTypedArray),
		FlagShared:         uint16(objSharedElems),
		ElemWroteTyped:     uint8(abi.ElemWroteTyped),
		FlagLengthWritable: uint16(objArrayLengthWritable),
		FlagPolyProto:      uint16(objPolyProto),
		ShapeProto:         int32(unsafe.Offsetof(shape{}.proto)),
		IdxIndexKeys:       int32(unsafe.Offsetof(propIndex{}.indexKeys)),
		ClassObject:        uint8(ClassObject),
		CtxRT:              int32(unsafe.Offsetof(ctx.rt)),
		RtRealm:            int32(unsafe.Offsetof(Runtime{}.Realm)) - int32(rtBase),
		RtEdgeCredit:       int32(unsafe.Offsetof(Runtime{}.edgeCredit)) - int32(rtBase),
		RealmShared:        int32(unsafe.Offsetof(Realm{}.shared)),
		SharedSize:         int32(unsafe.Sizeof(sharedEntry{})),
		SharedShape:        int32(unsafe.Offsetof(sharedEntry{}.shape)),
		SharedP1:           int32(unsafe.Offsetof(sharedEntry{}.p1)),
		SharedP2:           int32(unsafe.Offsetof(sharedEntry{}.p2)),
		SharedS1:           int32(unsafe.Offsetof(sharedEntry{}.s1)),
		SharedS2:           int32(unsafe.Offsetof(sharedEntry{}.s2)),
		SharedCell:         int32(unsafe.Offsetof(sharedEntry{}.cell)),
		SharedKey:          int32(unsafe.Offsetof(sharedEntry{}.key)),
		SharedIdx:          int32(unsafe.Offsetof(sharedEntry{}.idx)),
		SharedBits:         sharedCacheBits,
		CacheFills:         int32(unsafe.Offsetof(pc.fills)),
		MaxFills:           maxCacheFills,
		ShapeKeys:          int32(unsafe.Offsetof(shape{}.keys)),
		KeySize:            int32(unsafe.Sizeof(propKey{})),
		KeyKey:             int32(unsafe.Offsetof(propKey{}.key)),
		KeyFlags:           int32(unsafe.Offsetof(propKey{}.flags)),
		KeyOdd:             uint32(propAccessor | propPrivate | propDeleted | propUninit),
		IdxRecent:          int32(unsafe.Offsetof(propIndex{}.recent)),
		IdxSlots:           int32(unsafe.Offsetof(propIndex{}.slots) + unsafe.Offsetof(slotTable{}.e)),
		KeyDeleted:         uint32(propDeleted),
		SlotHomeMul:        func() int32 { m := uint32(slotHomeMul); return int32(m) }(),
		SlotHomeShift:      slotHomeShift,
		SlotEmpty:          slotEmpty,
		KeyWritable:        uint32(propWritable),
		KeyTaken:           uint32(propTaken),
		ShapePristine:      int32(unsafe.Offsetof(shape{}.pristine)),
		RealmDeep:          int32(unsafe.Offsetof(Realm{}.deep)),
		DeepSize:           int32(unsafe.Sizeof(deepAdd{})),
		DeepKey:            int32(unsafe.Offsetof(deepAdd{}.key)),
		DeepN:              int32(unsafe.Offsetof(deepAdd{}.n)),
		DeepFrom:           int32(unsafe.Offsetof(deepAdd{}.from)),
		DeepNext:           int32(unsafe.Offsetof(deepAdd{}.next)),
		DeepUp:             int32(unsafe.Offsetof(deepAdd{}.up)),
		DeepShapes:         int32(unsafe.Offsetof(deepAdd{}.shapes)),
		DeepWaysLog:        deepWaysLog,
		CtxProtoStr:        int32(unsafe.Offsetof(ctx.protoStr)),
		CtxProtoNum:        int32(unsafe.Offsetof(ctx.protoNum)),
		CtxPrimProps:       int32(unsafe.Offsetof(ctx.primProps)),
		PrimSize:           int32(unsafe.Sizeof(primEntry{})),
		PrimKey:            int32(unsafe.Offsetof(primEntry{}.key)),
		PrimIdx:            int32(unsafe.Offsetof(primEntry{}.idx)),
		PrimProto:          int32(unsafe.Offsetof(primEntry{}.proto)),
		PrimShape:          int32(unsafe.Offsetof(primEntry{}.shape)),
		KindString:         uint8(KindString),
		StrS:               int32(heap.StringHdrSize),
		StrLeft:            int32(unsafe.Offsetof(heap.ConsStringObj{}.Left)),
		CtxFuncType:        int32(unsafe.Offsetof(ctx.funcType)),
		CtxProxyType:       int32(unsafe.Offsetof(ctx.proxyType)),
		CmpTrue:            uint8(bytecode.RCmpTrue),
		KindUndefined:      uint8(KindUndefined),
		ElemWroteKind:      uint8(abi.ElemWroteKind),
		ElemWroteSeveral:   uint8(abi.ElemWroteSeveral),
		ElemTyped:          uint8(abi.ElemSeenTyped),
		ElemF64:            uint8(elemFloat64),
		ElemI32:            uint8(elemInt32),
		ElemU8:             uint8(elemUint8),
		ElemU8C:            uint8(elemUint8Clamped),
		ElemF32:            uint8(elemFloat32),
		ElemU32:            uint8(elemUint32),
		ElemI16:            uint8(elemInt16),
		ElemU16:            uint8(elemUint16),
		ElemI8:             uint8(elemInt8),
		ElemBigI64:         uint8(elemBigInt64),
		ElemBigU64:         uint8(elemBigUint64),
		ElemF16:            uint8(elemFloat16),
		CachePoly:          int32(unsafe.Offsetof(pc.poly)),
		PolyN:              int32(unsafe.Offsetof(propPoly{}.n)),
		PolyEntries:        int32(unsafe.Offsetof(propPoly{}.entries)),
		UndefWord:          uint64(Undefined),
		NullWord:           uint64(Null),
		TrueWord:           trueBits,
		FalseWord:          falseBits,
		CanonNaN:           canonicalNaN,
		StringWord:         heap.TagString,
		HoleWord:           holeBits,
		ObjClass:           int32(unsafe.Offsetof(heap.Header{}.Kind)),
		ObjFlags:           int32(unsafe.Offsetof(heap.ObjectHeader{}.Aux16)),
		ObjSize:            heap.ObjectHdrSize,
		StrLen:             int32(unsafe.Offsetof(heap.StringHeader{}.Length)),
		ClassArray:         uint8(ClassArray),
		FlagSparse:         uint16(objHasSparseElements),
		FlagExt:            uint16(objHasExt),
		FlagMapped:         uint16(objMappedArguments),
		ElemArray:          uint8(abi.ElemSeenArray),
		ElemKinded:         uint8(abi.ElemSeenKinded),
		ElemSeveral:        uint8(abi.ElemSeenSeveral),
		ElemKindMask:       uint8(abi.ElemSeenKindMask),
		ElemKindShift:      uint8(abi.ElemSeenKindShift),
		ElemKeyString:      uint8(abi.ElemSeenKeyString),
		LatticeInt32:       uint8(abi.OperandInt32),
		LatticeNumber:      uint8(abi.OperandNumber),
		LatticeOther: uint8(abi.OperandOddball | abi.OperandBigInt64 | abi.OperandBigInt |
			abi.OperandString | abi.OperandOther),
		LatticeBig64:   uint8(abi.OperandBigInt64),
		LatticeBigHeap: uint8(abi.OperandBigInt),
		ExitSlot:       8 * blSlotExit,
		CtxCallH:       int32(unsafe.Offsetof(ctx.callH)),
		CtxAfter:       int32(unsafe.Offsetof(ctx.after)),

		ShortIntBase:    heap.ShortBigIntBase,
		ShortBigBase:    heap.ShortBigIntBase,
		ShortBigLowBits: 50,
		TReadonly:       int32(heap.ExoticHdrSize + unsafe.Offsetof(heap.View{}.ReadOnly)),
	}
	for op := range 256 {
		h := bytecode.ROp(op)
		if u := blUnfused[op]; u != 0 {
			h = bytecode.ROp(u)
		}
		l.Handler[op] = 8 * blHandlerSlot(h)
	}
	l.PlainTable = nativePlain.addr
	// Plain's table holds, after the operations', the handlers' megamorphic
	// steps of get_prop, get_method_w and set_prop (nativegen's
	// noteMegaEntry).
	l.PlainMegaSlot = 8 * 256
	// The reads of an object's own table and of a site's entry for
	// dictionary objects, the handlers' (nativegen's propLayout).
	var ix propIndex
	l.Props = propread.Layout{
		CacheShape: int32(unsafe.Offsetof(pc.shape)), CacheP1: int32(unsafe.Offsetof(pc.p1)),
		CacheS1: int32(unsafe.Offsetof(pc.s1)), CacheP2: int32(unsafe.Offsetof(pc.p2)),
		CacheS2: int32(unsafe.Offsetof(pc.s2)), CacheIdx: int32(unsafe.Offsetof(pc.idx)),
		ObjShape: l.ObjShape, ObjValp: l.ObjValp, ObjValn: l.ObjValn, ObjClass: l.ObjClass, ObjFlags: l.ObjFlags,
		ShapeKeys: l.ShapeKeys, ShapeIndex: l.ShapeIndex, ShapeProto: l.ShapeProto,
		ShapeUnique: int32(unsafe.Offsetof(shape{}.unique)), ShapeLoose: int32(unsafe.Offsetof(shape{}.loose)),
		ShapePristine: int32(unsafe.Offsetof(shape{}.pristine)),
		KeySize:       int32(unsafe.Sizeof(propKey{})), KeyKey: int32(unsafe.Offsetof(propKey{}.key)), KeyFlags: l.KeyFlags,
		IdxRecent: int32(unsafe.Offsetof(ix.recent)), IdxSlots: int32(unsafe.Offsetof(ix.slots) + unsafe.Offsetof(slotTable{}.e)),
		RecentSize: int32(unsafe.Sizeof(recentKey{})), RecentKey: int32(unsafe.Offsetof(recentKey{}.key)),
		RecentIdx: int32(unsafe.Offsetof(recentKey{}.idx)),
		SlotSize:  int32(unsafe.Sizeof(slotEntry{})), SlotKey: int32(unsafe.Offsetof(slotEntry{}.key)),
		SlotIdx:     int32(unsafe.Offsetof(slotEntry{}.idx)),
		SlotHomeMul: slotHomeMul, SlotHomeShift: slotHomeShift, SlotEmpty: slotEmpty,
		RealmGlobal: int32(unsafe.Offsetof(Realm{}.global)), CtxDictShape: int32(unsafe.Offsetof(ctx.dictShape)),
		CtxScratchKey: int32(unsafe.Offsetof(ctx.scratch)) + 8*sEnd,
		CtxCageBase:   l.CtxCageBase, CtxRT: l.CtxRT, RtShapeTable: l.RtShapeTable, ShapeRecordID: l.ShapeRecordID,
		VAHdrSize: l.VAHdrSize, VAInitLen: l.VAInitLen,
		ClassObject: int32(ClassObject), PolyProto: int32(objPolyProto),
		OddKey: int32(propAccessor | propPrivate | propDeleted | propUninit), Deleted: int32(propDeleted),
		Writable: int32(propWritable), Taken: int32(propTaken),
	}
	l.CtxScrSite = int32(unsafe.Offsetof(ctx.scratch)) + 8*sI
	l.CtxScrMiss = int32(unsafe.Offsetof(ctx.scratch)) + 8*sBase
	l.CtxRC, l.RCSiteName = int32(unsafe.Offsetof(ctx.rc)), int32(unsafe.Offsetof(regCode{}.siteName))
	l.CtxCC, l.CCNames = int32(unsafe.Offsetof(ctx.cc)), int32(unsafe.Offsetof(closureCode{}.names))-int32(ccBase)
	l.CCOps = int32(unsafe.Offsetof(closureCode{}.jitRegOps)) - int32(ccBase)
	l.CCCounts = int32(unsafe.Offsetof(closureCode{}.jitRegCounts)) - int32(ccBase)
	l.CCConsts = int32(unsafe.Offsetof(closureCode{}.consts)) - int32(ccBase)
	l.CCEpochs = int32(unsafe.Offsetof(closureCode{}.regEpochs)) - int32(ccBase)
	l.CCEdges = int32(unsafe.Offsetof(closureCode{}.jitRegEdges)) - int32(ccBase)
	l.CtxFV = int32(unsafe.Offsetof(ctx.fv))
	_ = ctx.scratch[sBLEpoch] // a word of the scratch
	l.CtxEpochNext = int32(unsafe.Offsetof(ctx.scratch)) + 8*sBLEpoch
	for i, e := range (*[256 + len(baseline.MegaOps)]uintptr)(nativePtr(&l.PlainTable))[256:] {
		if e != nativeExitAddr {
			l.MegaEntry[i] = uint64(e)
		}
	}
	plain := (*[256]uintptr)(nativePtr(&nativePlain.addr))
	for op := range 256 {
		if plain[op] != nativeExitAddr {
			l.Plain[op] = uint64(plain[op])
		}
	}
	for op := range 256 {
		l.TypedHandler[op] = int32(8 * (blTypedHandlerBase + op))
	}
	var tc nativeTypedCtx
	l.CtxHeapBase = int32(unsafe.Offsetof(tc.heapBase))
	l.CtxHeapLen = int32(unsafe.Offsetof(tc.heapLen))
	return l
}()

// nativeBLBigFn is nativeBLBig's func value, which baseline code calls
// through callH (baseline.Layout's BLBigFn), as nativeLitFn is
// nativeLit's: set by init, which a variable's initializer could not,
// nativeBLBig reaching the layout through the code it calls.
var nativeBLBigFn func(*[1 << 16]Value, bytecode.RInstr, int, *nativeCtx) int

// nativeBLCompareFn is nativeBLCompare's func value, which baseline code
// calls through callH (baseline.Layout's BLCompareFn).
var nativeBLCompareFn func(*[1 << 16]Value, bytecode.RInstr, int, *nativeCtx) int

// nativeBLPropFn is nativeBLProp's func value, which baseline code calls
// through callH (baseline.Layout's BLPropFn).
var nativeBLPropFn func(*[1 << 16]Value, bytecode.RInstr, int, *nativeCtx) int

// Each of these three has the back-edge budget its code left in the context,
// where the code reads it again after the call: the runtime's is set to it
// before what may run script or allocate (budgetTaken), and it to the runtime's
// after (budgetGiven), so that the back edges of the script are counted, and a check made due
// meanwhile -- a collection's (collectSoon) -- comes at the code's next back
// edge. Left apart, the check was lost, until the budget ran out, and the
// clock (edgeClock) went back by what the check had cut. The build with
// quickjs_verify panics there (codeBudget).
func init() {
	nativeBLBigFn = blCalled(nativeBLBig)
	blLayout.BLBigFn = uint64(*(*uintptr)(unsafe.Pointer(&nativeBLBigFn)))
	nativeBLCompareFn = blCalled(nativeBLCompare)
	blLayout.BLCompareFn = uint64(*(*uintptr)(unsafe.Pointer(&nativeBLCompareFn)))
	nativeBLPropFn = blCalled(nativeBLProp)
	blLayout.BLPropFn = uint64(*(*uintptr)(unsafe.Pointer(&nativeBLPropFn)))
	listHoldsNothing(nativeBLPropFn) // as nativeBLProp
	blRoutinesUse()
}

// budgetTaken has the runtime count the back edges, in place of the baseline code that
// called Go with ctx, and budgetGiven has the code count them again.
func (r *Runtime) budgetTaken(ctx *nativeCtx) {
	r.backEdges = int(ctx.budget)
	if verifyWindows {
		r.codeBudget = false
	}
}

func (r *Runtime) budgetGiven(ctx *nativeCtx) {
	ctx.budget = int64(r.backEdges)
	if verifyWindows {
		r.codeBudget = true
	}
}

// blCalled is f, a function that baseline code calls and that is to take the
// budget from it before what may set it. In the build with quickjs_verify it notes
// that the code has the budget when f begins.
func blCalled(f func(*[1 << 16]Value, bytecode.RInstr, int, *nativeCtx) int) func(*[1 << 16]Value, bytecode.RInstr, int, *nativeCtx) int {
	if !verifyWindows {
		return f
	}
	return func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) int {
		r := ctx.st.r
		r.codeBudget = true
		n := f(regs, w, pc, ctx)
		r.codeBudget = false
		return n
	}
}

// nativeBLProp is get_prop or set_prop at a site that has given up its
// own entries (megamorphic), as baseline code calls it through callH with
// no exit once its own probes -- the site's entries, the realm's shared
// cache, the object's own table and, for a store, the realm's cache of
// additions, the probes the instruction's handler makes -- have found
// nothing: the slow path the handler's miss would reach (rsGetProp's
// regGetProp, rsSetProp's regSetProp), the top frame's state made first
// as an exit makes it (nativeTop), the block written back before the call,
// and the code on after the instruction, with no handler run and no pc
// map looked up. The slow path may run script -- a getter, a setter, a
// proxy's trap. It reports 1 where it made the instruction; 3 where it
// threw, the error Go's to throw at the instruction's exit (toExit), where
// rsGetProp and rsSetProp throw it rather than run the instruction again
// (pend).
//
//go:nocheckptr
func nativeBLProp(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) int {
	r := ctx.st.r
	st := r.nativeTop(ctx.st, ctx)
	st.at(pc)
	if JITBaselineCount || r.jitTest.blCount {
		r.jit.blGoProps++
	}
	var err error
	r.budgetTaken(ctx)
	if w.Op() == bytecode.RSetProp {
		err = r.regSetProp(st.cl, st.c, w, regs[w.A()], regs[w.B()])
	} else {
		var v Value
		if v, err = r.regGetProp(st.cl, st.c, w, regs[w.B()]); err == nil {
			regs[w.A()] = v
		}
	}
	r.budgetGiven(ctx)
	if err != nil {
		st.pend, st.pendJump, st.pendPC = err, false, pc
		return 3
	}
	return 1
}

// regCompareRight is the right operand of compare-and-branch w, as its
// comparison reads it (regJumpCmp): the register of regs, the frame's
// window, w names; the binding callee captured that it names; or its
// immediate. Baseline code's comparison of what is no number
// (nativeBLCompare) and the optimizing tier's learning of a comparison
// that met an object (jitRegCompareSeen) read it alike. It reports false
// for a register or a binding past what regs or callee holds.
func (r *Runtime) regCompareRight(w bytecode.RInstr, regs []Value, callee Object) (Value, bool) {
	switch k := regJumpCmp[w.Op()]; {
	case k.reg:
		if int(w.B()) >= len(regs) {
			return Undefined, false
		}
		return regs[w.B()], true
	case k.upval:
		if up := r.captures(callee); int(w.B()) < len(up) {
			return r.getUpval(up[w.B()]), true
		}
		return Undefined, false
	}
	return Int32(w.SB()), true
}

// nativeBLCompare is a compare-and-branch -- a relational one of two
// registers, of a register and its immediate or of a register and an
// upvalue, or a loose equality -- as baseline code calls it, through
// callH with no exit, where an operand is no number: the comparison
// rsCompare makes, which may convert an object by its valueOf or
// toString and so run script, the top frame's state made first as an
// exit makes it (nativeTop), the block's slots written back before the
// call and read again after it. It reports 1 where the branch is taken,
// 2 where it is not, and 3 where it is Go's to finish at the
// instruction's exit (toExit), where rsCompare finishes it rather than
// compare again (pend): what the comparison threw, or a backward branch
// taken whose budget is spent, the back edges' work counted and the
// interrupt budget as baseline code's jumps leave them (jumpSpent). A
// backward branch taken within its budget is counted here, the code's
// budget, R11, read back from the context after the call.
//
//go:nocheckptr
func nativeBLCompare(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) int {
	r := ctx.st.r
	st := r.nativeTop(ctx.st, ctx)
	st.at(pc)
	if JITBaselineCount || r.jitTest.blCount {
		r.jit.blGoCompares++
	}
	k := regJumpCmp[w.Op()]
	a := regs[w.A()]
	b, _ := r.regCompareRight(w, regs[:], st.f.callee)
	if r.jitOn() && w.Op().Lattice() != bytecode.LatticeNone {
		// The operands' kinds, both (TestJITLatticeStepPartnerBaseline).
		cc := (*closureCode)(unsafe.Add(nativePtr(&ctx.cc), -int(ccBase)))
		if pc < len(cc.jitRegOps) {
			cc.jitRegOps[pc] |= uint8(jitLatticeKind(a) | jitLatticeKind(b))
		}
	}
	r.budgetTaken(ctx)
	res, err := r.regCompare(k.op, a, b)
	r.budgetGiven(ctx)
	if err != nil {
		st.pend, st.pendJump, st.pendPC = err, false, pc
		return 3
	}
	if r.jitOn() && b.IsBigInt() {
		// A comparison's, of the operands, as rsCompare marks it.
		r.regBigOf(st.c, pc, a, b, a)
	}
	if res == k.not {
		return 2
	}
	if off := w.SC(); off < 0 {
		cc := (*closureCode)(unsafe.Add(nativePtr(&ctx.cc), -int(ccBase)))
		cc.jitRegEdges += int64(off)
		if cc.jitRegEdges <= 0 {
			// The template's work for back edges spent: the interrupt
			// budget ended, as setBackEdges ends it, the jump Go's.
			r.edgeCredit += int(1 - ctx.budget)
			ctx.budget = 1
			st.pendJump, st.pendPC = true, pc
			return 3
		}
		if ctx.budget <= 1 {
			st.pendJump, st.pendPC = true, pc
			return 3
		}
		ctx.budget--
	}
	return 1
}

// nativeBLBig is an operator of two BigInts as baseline code calls it,
// through callH with no exit, where its code does not make it -- one on
// the heap, a result past 2^64 -- in its own code, returning to it with the
// registers its block holds: R[A] = R[B] op R[C] as the slow paths make
// it, the marks theirs where the runtime reads them (regBigOf). It
// reports 1 where it made it; 0, anything else -- an operand that is no
// BigInt, an operator that may throw or that the host may stop
// (blBigShift) -- leaves the instruction to its handler, nothing done. It
// throws nothing and runs no code: Go has made no frame for it, and an
// error's trace would read frames that are not made.
//
//go:nocheckptr
func nativeBLBig(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) int {
	r := ctx.st.r
	a, b := regs[w.B()], regs[w.C()]
	if !a.IsBigInt() || !b.IsBigInt() || r.blBigLong(a, b) {
		return 0
	}
	var op bytecode.Op
	bits := false
	switch w.Op() {
	case bytecode.RAdd:
		op = bytecode.OpAdd
	case bytecode.RSub:
		op = bytecode.OpSub
	case bytecode.RMul:
		op = bytecode.OpMul
	case bytecode.RBitAnd:
		op, bits = bytecode.OpBitAnd, true
	case bytecode.RBitOr:
		op, bits = bytecode.OpBitOr, true
	case bytecode.RBitXor:
		op, bits = bytecode.OpBitXor, true
	case bytecode.RShl, bytecode.RShr:
		if blBigShiftLeft(b) {
			return 0
		}
		op, bits = bytecode.OpShl, true
		if w.Op() == bytecode.RShr {
			op = bytecode.OpShr
		}
	case bytecode.RBin:
		op = bytecode.Op(w.X())
		if op != bytecode.OpDiv && op != bytecode.OpMod || blBigZero(b) {
			return 0
		}
	default:
		return 0
	}
	// Each allocates, and what the heap then asks for sets the budget
	// (collectSoon), which the code has in a register.
	r.budgetTaken(ctx)
	v, word := pureBigArith[struct{}](r, op, a, b)
	var err error
	if !word {
		// An operator that throws makes its error here, whose stack trace
		// reads the top frame: as in nativeBLProp, it is made first.
		r.nativeTop(ctx.st, ctx).at(pc)
		if bits {
			v, err = r.bigBits(op, a, b)
		} else {
			v, err = r.bigOp(op, a, b)
		}
	}
	r.budgetGiven(ctx)
	if err != nil {
		return 0
	}
	if r.jitOn() {
		// The feedback the slow paths make: the marks, and the operands'
		// kinds in the lattice, as the feedback dispatcher records them.
		if c := (*regCode)(nativePtr(&ctx.rc)); !word {
			r.regBigOf(c, pc, a, b, v)
		} else if m := c.bigSeen.Load(); m == nil || m.bigs[pc>>5].Load()&(1<<(pc&31)) == 0 {
			r.regBigOf(c, pc, a, b, v)
		}
		cc := (*closureCode)(unsafe.Add(nativePtr(&ctx.cc), -int(ccBase)))
		if pc < len(cc.jitRegOps) {
			cc.jitRegOps[pc] |= uint8(jitLatticeKind(a) | jitLatticeKind(b))
		}
	}
	if v.isHeapBig() && w.ArithMarks() != 0 && r.regBigGives(regs, w, v) {
		// The blocks the operands' marks give back, as the slow paths
		// give them (rsAdd).
		r.regBigRelease(regs, w, v)
	}
	regs[w.A()] = v
	return 1
}

// What nativeBLBig leaves to the handler: operands of bignum.Long words or
// more together (blBigLong), a division by zero (blBigZero), and a shift by
// blBigShift or more or by less than -blBigShift (blBigShiftLeft). What it
// makes has a result of fewer than 1<<16 bits, so it is within a BigInt's
// size, reserves no memory (reserveBigInt) and never asks whether the host
// has stopped it (bigCheck): it cannot throw.
const blBigShift = 1 << 15

func (r *Runtime) blBigLong(a, b Value) bool { return r.blBigWords(a)+r.blBigWords(b) >= bignum.Long }

// blBigZero reports whether the BigInt b is zero, which only one held in its
// Value is.
func blBigZero(b Value) bool { return b.isInt64Big() && b.int64Big() == 0 }

func blBigShiftLeft(b Value) bool {
	return !b.isInt64Big() || uint64(b.int64Big())+blBigShift >= 2*blBigShift
}

// blBigWords is how many words the BigInt v's magnitude takes, one for one
// held in its Value.
func (r *Runtime) blBigWords(v Value) uint {
	if v.isShortBig() {
		return 1
	}
	return uint((*heap.HeapBigIntObj)(r.heap.Ptr(heap.Ref(v.heapBigInt()))).Aux32)
}

// blSlotExit is the baseline table's slot of the exit stub, nativegen's
// slotExit, the first past the operations' (TestBaselineExitSlot).
const blSlotExit = 256

// jitBLTypedCompile gives t, the typed code linked for cl, whose twin tw
// typed call sites enter, baseline code of its own (the compiler's typed
// mode), on the spot: cl's template's and tw's typed pc map, which the
// typed baseline table's resume stub reads. It reports whether it did.
func (r *Runtime) jitBLTypedCompile(cl, tw *closure, t *regCode) bool {
	return r.blTypedCompile(cl, tw, t, nil)
}

// blTypedCompile is jitBLTypedCompile, the code noted in u where it is
// made again for an entry that holds none (blTypedDueOf), in a new entry
// where u is nil.
func (r *Runtime) blTypedCompile(cl, tw *closure, t *regCode, u *blTypedUse) bool {
	s := r.jit
	if s == nil || s.unavailable || !blArch() || nativeTypedBaselineTable == 0 || cl.closureCode == nil || tw.closureCode.jitBLTyped != nil {
		return false
	}
	clock := jitBLClock()
	t0 := clock()
	tw.closureCode.jitBLUsed = 0
	tm := baseline.Template{
		Code:     t.rc.Code,
		CodeAddr: uintptr(t.code),
		UsedAddr: uintptr(unsafe.Pointer(&tw.closureCode.jitBLUsed)),
		Typed:    true,
		Floats:   t.rc.Floats,
		WantAt:   blDebugDump != "",
	}
	if n := r.jitTest.blStress; n > 0 || n == 0 && blStressDefault > 0 {
		if n == 0 {
			n = blStressDefault
		}
		tm.Stress, tm.StressAddr = n, uintptr(unsafe.Pointer(&s.blStressCount))
	}
	tm.CheckStamps = r.jitTest.blCheckStamps
	out := blOutGet(len(t.rc.Code))
	in := blInput{t: tm, cc: tw.closureCode, c: t, serial: s.blSerial}
	if h := r.jitTest.blInputs; h != nil {
		h(in)
	}
	b, err := blCompile(&in, &out.b, &out.z)
	defer func() { blOutPut(out) }()
	s.blSerial++
	r.jitNoteCrash("baseline", nil, err)
	if err != nil || !s.blMakeRoom(len(b.code)+4*len(b.pcmap)) {
		return false
	}
	placed, err := jit.PlaceRaw(s.arena, b.code)
	if err != nil {
		return false
	}
	pcmap := b.pcmap
	binary.LittleEndian.PutUint64(unsafe.Slice((*byte)(unsafe.Pointer(&pcmap[0])), 8), uint64(placed.Base()))
	bl := &jitBaseline{code: placed, pcmap: pcmap, insns: len(t.rc.Code), bytes: len(b.code)}
	m := uintptr(unsafe.Pointer(&pcmap[0]))
	for _, cc := range []*closureCode{tw.closureCode, cl.closureCode} {
		cc.jitBLTyped, cc.jitBLTypedMap = bl, m
		blTypedOffSet(cc)
	}
	s.blBytes += bl.bytes + 4*len(pcmap)
	s.blCompiles++
	if u == nil {
		u = &blTypedUse{idx: len(s.blTypedCodes)}
		s.blTypedCodes = append(s.blTypedCodes, u)
	} else if u.dropped {
		u.dropped = false
		s.blTypedDropped--
	}
	u.tick, u.epoch, u.serial = s.flushNow(), s.epoch(), uint64(s.blCompiles)
	u.rc, u.b = weak.Make(t), bl
	u.users = [2]weak.Pointer[closureCode]{weak.Make(tw.closureCode), weak.Make(cl.closureCode)}
	u.cls = [2]weak.Pointer[closure]{weak.Make(tw), weak.Make(cl)}
	s.blZoneGrows += b.st.ZoneGrows
	if b.st.Outgrown {
		s.blOutgrown++
	}
	s.blTyped++
	s.blInsns += bl.insns
	s.blTime += clock() - t0
	return true
}

// blDebugRepeat is QJS_BLREPEAT: how many times a debugging run compiles
// each template again, its code thrown away, for a profile of the compile.
var blDebugRepeat, _ = strconv.Atoi(os.Getenv("QJS_BLREPEAT"))

// blRepeatC is the debugging repeats' compiler, kept as a runtime keeps its
// own.
var blRepeatC baseline.Compiler

// jitBLCompile makes the baseline code of c, cc's register code, and gives cc
// it. It reports whether it did: not where the arena or the budget has no room.
func (r *Runtime) jitBLCompile(cc *closureCode, c *regCode) bool {
	clock := jitBLClock()
	t0 := clock()
	in, ok := r.jitBLInput(cc, c)
	if !ok {
		return false
	}
	if h := r.jitTest.blInputs; h != nil {
		h(in)
	}
	s := r.jit
	t1 := clock()
	out := blOutGet(len(c.rc.Code))
	b, err := blCompile(&in, &out.b, &out.z)
	defer func() { blOutPut(out) }()
	if err != nil {
		r.jitNoteCrash("baseline", nil, err)
		return false
	}
	if !s.blMakeRoom(len(b.code) + 4*len(b.pcmap)) {
		return false
	}
	t2 := clock()
	placed, err := jit.PlaceRaw(s.arena, b.code)
	if err != nil {
		return false
	}
	t3 := clock()
	r.jitBLInstall(&b, placed)
	t4 := clock()
	s.blTime += t4 - t0
	s.blPhases[0] += t1 - t0
	s.blPhases[1] += t2 - t1
	s.blPhases[2] += t3 - t2
	s.blPhases[3] += t4 - t3
	return true
}

// blCompilers are the process's baseline compilers that no compile is
// using, kept across collections (a sync.Pool's are dropped at each).
var blCompilers = make(chan *baseline.Compiler, 8)

// blBuilt is a function's baseline code made for its template cc and not
// yet placed: u is the code's use, whose word the code sets, and t the
// template it was compiled from.
type blBuilt struct {
	cc    *closureCode
	c     *regCode
	u     *blUse
	code  []byte
	pcmap []uint32
	st    baseline.Stats
	t     *baseline.Template
}

// blInput is what a function's baseline compile reads: its register code,
// which never changes, and what the template it is made for has learned,
// copied on the runtime's goroutine (jitBLInput) -- the lattice, the kinds
// of its cache entries -- so that a worker compiles it apart from the
// runtime. u is the code's use, made for it.
type blInput struct {
	cc *closureCode
	c  *regCode
	u  *blUse
	t  baseline.Template
	// serial numbers the compile for a debugging run's dumps.
	serial int
}

// blArch reports whether the template compiler makes code on this
// architecture, whose feedback dispatcher has the baseline table and its
// resume stub: amd64's and arm64's.
func blArch() bool {
	return nativeBaselineTable != 0 && (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64")
}

// blRoutineAddr is where the binary holds the routine of number id, or 0 where it
// holds none, or ones of another count.
func blRoutineAddr(id int) uint64 {
	addr, _, off := baselineroutines.Code()
	if addr == 0 || len(off) != baseline.NumRoutines {
		return 0
	}
	return uint64(addr) + uint64(off[id])
}

// blRoutinesUse gives the layout the addresses of the routines the binary
// holds (baselineroutines, generated by baselinegen), as V8's embedded
// builtins are: none is laid at run time. Where the binary holds none, or holds ones of
// another count, each compile lays its own. It panics where they were laid from
// another layout than this build's, as the native handlers' check does
// (native_layoutcheck.go).
func blRoutinesUse() {
	if baseline.NumRoutines > blRoutineSlots {
		panic("vm: the context has no room for every baseline routine (blRoutineSlots)")
	}
	addr, _, off := baselineroutines.Code()
	if addr == 0 || len(off) != baseline.NumRoutines {
		return
	}
	if blLayout.Sum() != baselineroutines.Sum {
		panic("baseline routines generated for an older layout: run go generate ./internal/vm")
	}
	for i, o := range off {
		blLayout.Routines[i] = uint64(addr) + uint64(o)
		blRoutineAddrs[i] = addr + uintptr(o)
	}
}

// jitBLInput is the input of the baseline compile of c, the function's
// register code, made for its template cc, or false where it gets none.
// The code is the function's (baseline.Template's Shared), which reads
// what a template has of its own through the context: its compile reads
// cc's feedback, and how many counts, constants and epochs cc has, which
// every template given the code has (blGive).
func (r *Runtime) jitBLInput(cc *closureCode, c *regCode) (blInput, bool) {
	if !blArch() || len(cc.jitRegOps) < len(c.rc.Code)+2 {
		return blInput{}, false
	}
	s := r.jitState()
	if s.unavailable {
		return blInput{}, false
	}
	u := &blUse{names: cc.names}
	u.users = u.usersBuf[:0]
	t := baseline.Template{
		Code:     c.rc.Code,
		CodeAddr: uintptr(c.code),
		Lattice:  slices.Clone(cc.jitRegOps),
		Shared:   true,
		ICSites:  len(cc.ic),
		Plain:    !r.jitFeed,
		WantAt:   JITBaselineHook != nil || blDebugDump != "",
		UsedAddr: uintptr(unsafe.Pointer(&u.used)),
	}
	if !t.Plain {
		// The counts its calls count in: made now where its first calls
		// have not made them yet, once and kept (jitRegCountsMake), as
		// long as the code.
		r.jitRegCountsMake(cc, c.rc.CallSites)
		t.Counts = len(cc.jitRegCounts)
	}
	if n := r.jitTest.blStress; n > 0 || n == 0 && blStressDefault > 0 {
		if n == 0 {
			n = blStressDefault
		}
		t.Stress, t.StressAddr = n, uintptr(unsafe.Pointer(&s.blStressCount))
	}
	t.CheckStamps = r.jitTest.blCheckStamps
	if len(cc.ic) > 0 {
		// The sites' entries' kinds and keys, as the template's tables
		// (baseline.Template's ICKinds and SiteKeys), one of each a site.
		kinds := make([]uint8, len(cc.ic))
		if len(c.siteName) > 0 {
			// Each named site's key, and the megamorphic mark, kinds' 0x80
			// bit, of the read sites whose entries have been filled again,
			// as a site's are that meets more shapes than they hold, and
			// gives them up at its maxCacheFills-th: the realm's shared
			// cache, read by the key, holds what such sites have found.
			keys := make([]uint32, len(cc.ic))
			sn := c.siteName
			names := cc.names
			for C := range cc.ic {
				kind := uint8(blICKind(&cc.ic[C]))
				if C < len(sn) && int(sn[C]) < len(names) {
					k := uint32(names[sn[C]])
					keys[C] = k
					if cc.ic[C].fills >= 2 && k>>31 == 0 {
						// Not an index's, which the shared cache holds none of.
						kind |= 0x80
					}
				}
				kinds[C] = kind
			}
			t.SiteKeys = keys
		} else {
			for i := range cc.ic {
				kinds[i] = uint8(blICKind(&cc.ic[i]))
			}
		}
		t.ICKinds = kinds
	}
	if len(cc.consts) > 0 {
		// The constants never change.
		consts := cc.consts
		t.Consts = len(consts)
		hasNum := false
		for i := range consts {
			if consts[i].IsNumber() {
				hasNum = true
				break
			}
		}
		if hasNum {
			t.ConstNumber = func(i int) (uint64, bool) {
				v := consts[i]
				if !v.IsNumber() {
					return 0, false
				}
				if f := v.Number(); f != f {
					return canonicalNaN, true
				}
				return math.Float64bits(v.Number()), true
			}
		}
	}
	if len(cc.regEpochs) > 0 {
		// Made at a global site's first use, and kept: a template given
		// the code has them made by then (blGive).
		t.Epochs = len(cc.regEpochs)
	}
	if r.jitFeed {
		// The marks a runtime that reads them has its slow paths make
		// (regBigOf), as they are at the compile: they only grow.
		t.BigMarks = func(pc int) (bigs, any bool) {
			s := c.bigSeen.Load()
			if s == nil || pc>>5 >= len(s.bigs) {
				return false, false
			}
			bit := uint32(1) << (pc & 31)
			bigs = s.bigs[pc>>5].Load()&bit != 0
			return bigs, bigs || s.wide[pc>>5].Load()&bit != 0 || s.heap[pc>>5].Load()&bit != 0
		}
	}
	if JITBaselineCount || r.jitTest.blCount {
		t.Runs, t.Misses = uintptr(unsafe.Pointer(&s.blRuns)), uintptr(unsafe.Pointer(&s.blMisses))
		t.EntryFails = uintptr(unsafe.Pointer(&s.blEntryFails))
		t.MegaMisses = uintptr(unsafe.Pointer(&s.blMegaMisses))
	}
	s.blSerial++
	return blInput{cc: cc, c: c, u: u, t: t, serial: s.blSerial}, true
}

// blICKind is the kind of cache entry e at a compile (baseline's ICKind).
func blICKind(e *propCache) int {
	switch {
	case e.shape == dictShape:
		return baseline.ICDict
	case e.getter || e.shape == nil || e.ownShape == e.shape:
		return baseline.ICOwn
	case e.cell != nil:
		return baseline.ICCell
	case e.p1 != 0 && e.p2 == 0:
		return baseline.ICProto1
	case e.p1 != 0:
		return baseline.ICProto2
	}
	return baseline.ICOwn
}

// blCompilerGet borrows a baseline compiler from the process pool or creates
// a new one. Callers return it with blCompilerPut.
func blCompilerGet() *baseline.Compiler {
	select {
	case blc := <-blCompilers:
		return blc
	default:
		// A compiler made with nothing, which grows to what its compiles
		// need (baseline.Compiler's reserve).
		return new(baseline.Compiler)
	}
}

// blCompilerPut trims blc and returns it to the process pool.
func blCompilerPut(blc *baseline.Compiler) {
	// Its buffers' oversized memory (its zone) given back past a large
	// function's, or where the pool has no room for it.
	blc.Trim()
	select {
	case blCompilers <- blc:
	default:
		blc.Release()
	}
}

// blCompile compiles in's baseline code, the code appended to *out, where
// it stays until it is placed: the batch's code in one buffer, which its
// owner reuses, rather than a copy of each compile's. out is a slice of
// oz's, which it grows within, or, where oz is nil, a buffer of a fixed
// size, too small for the code where blCompile answers baseline's
// ErrNoRoom. It reads nothing of the runtime's but in and out, and runs on
// any goroutine.
func blCompile(in *blInput, out *[]byte, oz *zone.Zone) (blBuilt, error) {
	blc := blCompilerGet()
	defer blCompilerPut(blc)
	return blCompileWith(blc, in, out, oz, nil)
}

// blCompileWith compiles in using blc into *out/oz. When oz is nil and the
// compiled code does not fit in *out, if bt is non-nil it spills bt into a
// batch buffer and copies the already-compiled code there instead of
// discarding and recompiling the function.
func blCompileWith(blc *baseline.Compiler, in *blInput, out *[]byte, oz *zone.Zone, bt *blBatch) (blBuilt, error) {
	t := &in.t
	// The code made in the batch's buffer (CompileInto), where it is
	// placed from.
	code, offs, st, err := blc.CompileInto(blLayout, t, out, oz)
	if err == baseline.ErrNoRoom && bt != nil && len(code) > 0 {
		// Past the reservation's room: spill prior batch code out of the
		// reservation and copy this already-compiled code into bt.out
		// without recompiling the function.
		bt.spill(len(code))
		grows := bt.out.z.Grows()
		at := len(bt.out.b)
		bt.out.b = append(zone.Grow(&bt.out.z, bt.out.b, len(code)), code...)
		code = bt.out.b[at : at+len(code) : at+len(code)]
		st.ZoneGrows += int(bt.out.z.Grows() - grows)
		err = nil
	}
	if err != nil {
		return blBuilt{}, err
	}
	if d := blDebugDump; d != "" {
		// A debugging run's dump of each compile's code and pc map.
		name := fmt.Sprintf("%s/%d", d, in.serial)
		os.WriteFile(name+".bin", code, 0o644)
		os.WriteFile(name+".hot", fmt.Append(nil, st.Hot), 0o644)
		var m []byte
		at := offs
		if st.At != nil {
			at = st.At
		}
		for pc, o := range at {
			m = fmt.Appendf(m, "%d %d %s\n", pc, o, regAt(in.c.code, pc).Op())
		}
		os.WriteFile(name+".map", m, 0o644)
	}
	pcmap := make([]uint32, 2+len(in.c.rc.Code))
	copy(pcmap[2:], offs)
	if blDebugRepeat > 0 {
		blRepeatMu.Lock()
		for range blDebugRepeat {
			// A debugging run's repeats of the compile, for profiling it.
			blRepeatC.Compile(blLayout, t)
		}
		blRepeatMu.Unlock()
	}
	return blBuilt{cc: in.cc, c: in.c, u: in.u, code: code, pcmap: pcmap, st: st, t: t}, nil
}

// blOut is a batch buffer (blCompile's out), its memory a zone's,
// outside the collected heap, as the compilers' buffers are.
type blOut struct {
	z zone.Zone
	b []byte
	// used says a batch took it since the last idle look (blDropIdle).
	used bool
}

// blOutBufs are the process's batch buffers that no batch is using, kept
// as the compilers are: a runtime made for each request takes one rather
// than growing its own.
var blOutBufs = make(chan *blOut, 4)

// blOutKept is the most memory a batch buffer keeps past its batch.
const blOutKept = 4 << 20

// blOutGet is a batch buffer empty, with room for n instructions' code:
// the process's where it has one. Each compile makes its code in the
// room past the code before it where the room is what the compile
// reserves, the architecture's bytes an instruction and 3 KB
// (CompileInto): at the same bytes an instruction and 4 KB
// (baseline.ReserveBytes), the room the last compile finds is that while
// the code before it averages no more than the reservation's bytes an
// instruction, 256 on amd64 and 208 on arm64, as every suite's does
// (Mandreel's, the densest, about 190 to 215 on amd64).
func blOutGet(n int) *blOut {
	var o *blOut
	select {
	case o = <-blOutBufs:
	default:
		o = new(blOut)
	}
	o.z.Reset()
	o.b = zone.Alloc[byte](&o.z, baseline.ReserveBytes(n))
	o.used = true
	return o
}

// blOutPut gives o back to the process once its code is placed: its
// oversized tail memory given back past blOutKept, or all of it where the
// pool has no room for it.
func blOutPut(o *blOut) {
	o.b = nil
	o.z.Trim(blOutKept)
	select {
	case blOutBufs <- o:
	default:
		o.z.Release()
	}
}

// blDropIdle gives back the memory of the process's baseline compilers
// and batch buffers that no compile used since the last look, a flush's
// (flush): a process that compiled once and went quiet keeps none of it.
func blDropIdle() {
	for range len(blCompilers) {
		var c *baseline.Compiler
		select {
		case c = <-blCompilers:
		default:
			return
		}
		if c.Idle() {
			c.Release()
		}
		select {
		case blCompilers <- c:
		default:
			c.Release()
		}
	}
	for range len(blOutBufs) {
		var o *blOut
		select {
		case o = <-blOutBufs:
		default:
			return
		}
		if !o.used {
			o.z.Release()
		}
		o.used = false
		select {
		case blOutBufs <- o:
		default:
			o.z.Release()
		}
	}
}

// blStressDefault is QJS_BLSTRESS, the process's default of the stress
// mode (baseline.Template's Stress): every Nth instruction the baseline
// code owns that runs is run by its handler, as a miss, so that every
// pc's resumption is taken, counted by each runtime for its own code
// (jitState's blStressCount). A test sets its runtimes' (jitTestConfig's
// blStress).
var blStressDefault = func() int32 {
	n, _ := strconv.Atoi(os.Getenv("QJS_BLSTRESS"))
	return int32(n)
}()

// blDebugDump is QJS_BLDUMP: a directory a debugging run dumps each
// compile's code and map into.
var blDebugDump = os.Getenv("QJS_BLDUMP")

// blRepeatMu guards blRepeatC.
var blRepeatMu sync.Mutex

// jitBLInstall gives b's function its code, placed, and gives the code to
// the template it was made for. Where the function has code already, the code
// is given back.
func (r *Runtime) jitBLInstall(b *blBuilt, placed *jit.RawCode) {
	s := r.jit
	cc, c := b.cc, b.c
	if s.blCodes[weak.Make(c)] != nil {
		placed.Close()
		return
	}
	n := len(c.rc.Code)
	pcmap := b.pcmap
	binary.LittleEndian.PutUint64(unsafe.Slice((*byte)(unsafe.Pointer(&pcmap[0])), 8), uint64(placed.Base()))
	t := b.t
	b.u.bl = jitBaseline{code: placed, pcmap: pcmap, insns: n, bytes: len(b.code),
		lattice: t.Lattice, icSites: t.ICSites, consts: t.Consts, epochs: t.Epochs, counts: t.Counts}
	bl := &b.u.bl
	if h := JITBaselineHook; h != nil {
		ops := make([]bytecode.ROp, n)
		for pc := range n {
			ops[pc] = regAt(c.code, pc).Op()
		}
		at := b.st.At
		if at == nil {
			at = pcmap[2:]
		}
		h(placed.Base(), len(b.code), b.st.Hot, ops, at, b.st.ColdAt, b.st.ColdTags)
	}
	b.u.b = bl
	s.blInstalled(cc, c, b.u, t)
	s.blBytes += bl.bytes + 4*len(pcmap)
	s.blCompiles++
	s.blZoneGrows += b.st.ZoneGrows
	if b.st.Outgrown {
		s.blOutgrown++
	}
	s.blInsns += n
	s.blOwnedInsns += b.st.Owned
}

// jitBLBatch is how many instructions of templates due their baseline
// code the tier compiles together, placing their code at once: a
// placing makes the arena's pages writable and executable again, which
// costs more than compiling a small template, and a batch's compiles
// find the compiler's code and data warm where the interpreter's run
// between two batches had made them cold. V8-like: V8 compiles its
// batch once the functions enqueued reach 4 KB of estimated code
// (--baseline-batch-compilation-threshold), each function's estimate 7
// bytes a byte of its bytecode, about 585 bytes of bytecode in all, and
// counts a function again each time it is enqueued, as a template due
// again is counted here; a batch of 1,024 register instructions is some
// 145 KB of code, several of V8's. Against 256, the five first runs the
// compile gate times were 3 to 10% faster and their whole runs no
// slower; at 2,048 and 4,096 no whole run was faster than at 1,024.
var jitBLBatch = func() int {
	if v, err := strconv.Atoi(os.Getenv("QJS_BLBATCH")); err == nil {
		return v
	}
	return 1024
}()

// jitBLEnqueue has cc's template, due its baseline code, compiled with
// the batch it joins once the batch is big enough: its own instructions
// counted towards it each time it is due, so that a template due again
// and again compiles the batch itself.
func (r *Runtime) jitBLEnqueue(cc *closureCode, c *regCode) {
	s := r.jitState()
	batch := jitBLBatch
	if r.jitTest.blBatch != 0 {
		batch = r.jitTest.blBatch
	}
	if batch <= 0 || s.blFirst || JITBaselineFirst {
		r.jitBLCompile(cc, c)
		return
	}
	r.jitBLDrain()
	if cc.jitBL != nil || s.blPending[c] {
		return
	}
	wc := weak.Make(c)
	at := slices.IndexFunc(s.blQueue, func(q blQueued) bool { return q.c == wc })
	if at < 0 {
		at = len(s.blQueue)
		s.blQueue = append(s.blQueue, blQueued{c: wc})
	}
	// The template that asks, which runs: the one that asked before it may
	// have died, and the batch compiles no dead one.
	s.blQueue[at].cc = weak.Make(cc)
	s.blQueued += len(c.rc.Code)
	if s.blQueued >= batch {
		r.jitBLCompileBatch()
	}
}

// blQueued is a template waiting in the baseline queue, held weakly.
type blQueued struct {
	cc weak.Pointer[closureCode]
	c  weak.Pointer[regCode]
}

// jitBLCompileBatch compiles the queued templates and places their code
// together: in the background where the runtime compiles there
// (jitBackgroundNow, WithJITBackground's modes; at one P on the spot), the
// code installed at a later check (jitBLDrain), as V8 compiles Sparkplug's
// batches concurrently (flag-definitions.h's concurrent_sparkplug); on the
// spot otherwise.
func (r *Runtime) jitBLCompileBatch() {
	s := r.jit
	clock := jitBLClock()
	t0 := clock()
	queue := s.blQueue
	s.blQueue, s.blQueued = s.blQueue[:0], 0
	ins := make([]blInput, 0, len(queue))
	for _, q := range queue {
		cc, c := q.cc.Value(), q.c.Value()
		if cc == nil || c == nil || cc.recordDead {
			// Collected while it waited, or found dead by the engine's
			// collector, which has given its names' numbers to others.
			continue
		}
		if cc.jitBL != nil || s.blPending[c] || s.blCodes[q.c] != nil {
			continue
		}
		in, ok := r.jitBLInput(cc, c)
		if !ok {
			continue
		}
		if h := r.jitTest.blInputs; h != nil {
			h(in)
		}
		ins = append(ins, in)
	}
	clear(queue)
	if len(ins) == 0 {
		return
	}
	t1 := clock()
	s.blPhases[0] += t1 - t0
	if r.jitBackgroundNow() {
		j := &blJob{ins: ins, arena: s.arena, room: r.jitTest.blRoom, done: make(chan struct{})}
		if s.blPending == nil {
			s.blPending = map[*regCode]bool{}
		}
		for _, in := range ins {
			s.blPending[in.c] = true
			s.holdNames(in.u.names) // until jitBLDrain, or jitBLAbandon
		}
		s.blJobs = append(s.blJobs, j)
		jitWorkers.submit(j)
		s.blTime += clock() - t0
		if r.jitTest.bgDone {
			<-j.done
			r.jitBLDrain()
		}
		return
	}
	bt := blBatchCompile(ins, s.arena, r.jitTest.blRoom, nil)
	defer bt.done()
	for _, err := range bt.crashed {
		r.jitNoteCrash("baseline", nil, err)
	}
	if len(bt.built) == 0 || !s.blMakeRoom(bt.size) {
		return
	}
	built := bt.built
	t2 := clock()
	placed, err := bt.place(s.arena)
	if err != nil {
		return
	}
	t3 := clock()
	for i := range built {
		r.jitBLInstall(&built[i], placed[i])
	}
	t4 := clock()
	s.blTime += t4 - t0
	s.blPhases[1] += t2 - t1
	s.blPhases[2] += t3 - t2
	s.blPhases[3] += t4 - t3
}

// A blBatch is a batch's baseline code made and ready to place
// (blBatchCompile).
type blBatch struct {
	built []blBuilt
	codes [][]byte
	// size is the code's bytes and its pc maps', which the memory
	// bound counts.
	size int
	rsv  *jit.Reservation
	out  *blOut
	// crashed are the batch's compiles that crashed (crash.Error), which
	// the runtime notes (jitNoteCrash).
	crashed []error
}

// blBatchCompile compiles ins's baseline code: made where it will run, in
// a reservation of arena's (ReserveApart), so that placing seals it rather
// than copying it there; where the arena makes no code in place (darwin's
// write windows), or a compile's code is made elsewhere, in a batch
// buffer, the process's, copied in by placing (PlaceRawApart). done ends
// what place did not. room, where not 0, is the reservation's bytes
// (jitTestConfig.blRoom). stop, where it is not nil, is asked before each
// compile, and the batch ends where it says so, with nothing built.
func blBatchCompile(ins []blInput, arena *jit.Arena, room int, stop func() bool) *blBatch {
	bt := &blBatch{built: make([]blBuilt, 0, len(ins)), codes: make([][]byte, 0, len(ins))}
	n := (*jitState)(nil).blBatchInsns(ins)
	if room == 0 {
		room = baseline.ReserveBytes(n)
	}
	rsv, err := arena.ReserveApart(room)
	var buf *[]byte
	var bz *zone.Zone
	if err == nil {
		bt.rsv = rsv
		buf = &rsv.B
	} else {
		bt.out = blOutGet(n)
		buf, bz = &bt.out.b, &bt.out.z
	}
	blc := blCompilerGet()
	defer blCompilerPut(blc)
	for i := range ins {
		if stop != nil && stop() {
			bt.built, bt.codes = bt.built[:0], bt.codes[:0]
			return bt
		}
		if bt.rsv != nil && !bt.rsv.Start() {
			bt.spill(0)
			buf, bz = &bt.out.b, &bt.out.z
		}
		b, err := blCompileWith(blc, &ins[i], buf, bz, bt)
		if bt.rsv == nil && bt.out != nil {
			buf, bz = &bt.out.b, &bt.out.z
		}
		if err != nil {
			if errors.Is(err, crash.ErrCompilerCrash) { // noscript: the compile's own
				bt.crashed = append(bt.crashed, err)
			}
			continue
		}
		bt.built = append(bt.built, b)
		bt.codes = append(bt.codes, b.code)
		bt.size += len(b.code) + 4*len(b.pcmap)
	}
	if bt.rsv != nil {
		for _, code := range bt.codes {
			if !bt.rsv.Holds(code) {
				// A compile past the reservation's room: the batch copied.
				bt.spill(0)
				break
			}
		}
	}
	return bt
}

// blPlacedInPlace and blSpilled count the batches placed in their
// reservations and those whose code was copied out of one (spill), which
// tests read.
var blPlacedInPlace, blSpilled atomic.Int64

// spill moves bt's code out of its reservation into a batch buffer, the
// reservation given back, for PlaceRawApart to place. extra is additional
// code bytes about to be appended into bt.out.
func (bt *blBatch) spill(extra int) {
	if bt.rsv == nil {
		return
	}
	blSpilled.Add(1)
	n := extra
	for _, code := range bt.codes {
		n += len(code)
	}
	bt.out = blOutGet(n/160 + 1)
	for i, code := range bt.codes {
		at := len(bt.out.b)
		bt.out.b = append(zone.Grow(&bt.out.z, bt.out.b, len(code)), code...)
		bt.codes[i] = bt.out.b[at:len(bt.out.b):len(bt.out.b)]
		bt.built[i].code = bt.codes[i]
	}
	bt.rsv.Cancel()
	bt.rsv = nil
}

// place places bt's code: its reservation sealed, or its buffer's code
// copied into arena.
func (bt *blBatch) place(arena *jit.Arena) ([]*jit.RawCode, error) {
	if bt.rsv != nil {
		blPlacedInPlace.Add(1)
		return bt.rsv.Place(bt.codes)
	}
	return jit.PlaceRawApart(arena, bt.codes...)
}

// done gives back what bt holds that placing did not end: its
// reservation, its batch buffer.
func (bt *blBatch) done() {
	if bt.rsv != nil {
		bt.rsv.Cancel()
	}
	if bt.out != nil {
		blOutPut(bt.out)
	}
}

// blBatchInsns is how many instructions the batch ins compiles.
func (*jitState) blBatchInsns(ins []blInput) int {
	n := 0
	for i := range ins {
		n += len(ins[i].t.Code)
	}
	return n
}

// blJob is a batch of baseline compiles in the background: a worker
// compiles its inputs and places their code apart from the code running
// meanwhile (PlaceRawApart), touching nothing of the runtime's, and the
// runtime's goroutine installs it at a later check (jitBLDrain).
type blJob struct {
	ins   []blInput
	arena *jit.Arena
	// room is the runtime's jitTestConfig.blRoom.
	room int
	// built and placed are the worker's, the runtime's once done is
	// closed; took is the worker's time.
	built  []blBuilt
	placed []*jit.RawCode
	took   time.Duration
	// crashed is the batch's compiles that crashed (blBatch's).
	crashed []error
	// state is blJobRunning, then blJobDone (the worker's) or
	// blJobAbandoned (the runtime's, letting the job go): whichever comes
	// second gives the placed code back.
	state atomic.Int32
	done  chan struct{}
}

const (
	blJobRunning = iota
	blJobDone
	blJobAbandoned
)

func (j *blJob) run() {
	defer close(j.done)
	clock := jitBLClock()
	t0 := clock()
	bt := blBatchCompile(j.ins, j.arena, j.room, func() bool { return j.state.Load() == blJobAbandoned })
	defer bt.done()
	if j.state.Load() == blJobAbandoned {
		return
	}
	j.crashed = bt.crashed
	if len(bt.built) != 0 {
		placed, err := bt.place(j.arena)
		if err == nil {
			j.built, j.placed = bt.built, placed
		}
	}
	j.took = clock() - t0
	if !j.state.CompareAndSwap(blJobRunning, blJobDone) {
		j.release()
	}
}

// release gives j's placed code back to its arena.
func (j *blJob) release() {
	for _, p := range j.placed {
		p.Close()
	}
	j.placed, j.built = nil, nil
}

func (j *blJob) waitedWork() int64 { return 0 }
func (j *blJob) urgent() bool      { return false }

// jitBLDrain installs the baseline compiles done in the background, at a
// check of the runtime's goroutine: a template's budget check, a drain of
// the optimizing tier's.
func (r *Runtime) jitBLDrain() {
	s := r.jit
	if s == nil || len(s.blJobs) == 0 {
		return
	}
	clock := jitBLClock()
	t0 := clock()
	kept := s.blJobs[:0]
	var over []*blJob
	for _, j := range s.blJobs {
		select {
		case <-j.done:
		default:
			kept = append(kept, j)
			continue
		}
		over = append(over, j)
		for _, in := range j.ins {
			delete(s.blPending, in.c)
		}
		for _, err := range j.crashed {
			r.jitNoteCrash("baseline", nil, err)
		}
		size := 0
		for i := range j.built {
			size += len(j.built[i].code) + 4*len(j.built[i].pcmap)
		}
		// Room within the tier's own bound, as a batch compiled on the
		// spot makes it (blMakeRoom): the optimizing tier's (makeRoom)
		// counts none of this code, and had let it grow past its bound
		// while reclaiming optimized code for it.
		if len(j.placed) == 0 || !s.blMakeRoom(size) {
			j.release()
			continue
		}
		for i := range j.built {
			if b := &j.built[i]; b.cc.jitRegOps != nil && s.blCodes[weak.Make(b.c)] == nil {
				r.jitBLInstall(b, j.placed[i])
				s.blBgCompiles++
			} else {
				j.placed[i].Close()
			}
		}
		s.blBgTime += j.took
	}
	for _, j := range over {
		// What was installed holds its own.
		s.letGoJobNames(j)
	}
	clear(s.blJobs[len(kept):])
	s.blJobs = kept
	s.blTime += clock() - t0
}

// jitBLAbandon lets the runtime's baseline compiles in the background go,
// as it releases its JIT.
func (s *jitState) jitBLAbandon() {
	for _, j := range s.blJobs {
		s.letGoJobNames(j)
		if !j.state.CompareAndSwap(blJobRunning, blJobAbandoned) {
			<-j.done
			j.release()
		}
	}
	s.blJobs, s.blPending = nil, nil
}

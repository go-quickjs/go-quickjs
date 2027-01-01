package stringgen

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

type emitter struct {
	arch string
	m    masm
	r    *reader

	// Shared internal subroutines and exit labels.
	bailConcatEarly  label
	bailConcat       label
	bailAddEarly     label
	bailAdd          label
	bailAppendEarly  label
	bailAppend       label
	bailJoinEarly    label
	bailIndexOfEarly label
	bailJoin         label
	strDataSub       label
	copyBytesSub     label
	eqBytesSub       label
	formatInt32Sub   label
	memoHashSub      label
	finishReturn     label
	finishLeafReturn label

	// abi.Context offsets
	offCtxHost        int32
	offCtxGoArgs      int32
	offCtxStack       int32
	offCtxGoLast      int32
	offCtxGoState     int32
	offCtxGoStatus    int32
	offCtxGoOp        int32
	offCtxGoKeep      int32
	offCtxMarking     int32
	offCtxCageBase    int32
	offCtxRememberObj int32

	// abi.GoCallState offsets
	offStOp     int32
	offStKeep   int32
	offStSetsPC int32

	// abi.GoArg offsets
	offGoArgNum int32

	// abi.ObjectPool offsets
	offPoolRefs  int32
	offPoolCount int32

	// Runtime / jitState offsets
	offRtMeter       int32
	offRtJIT         int32
	offRtConcatMemo  int32
	offRtConcats     int32
	offRtConcatCount int32
	offRtJoinStack   int32
	offRtInterrupt   int32
	offRtYield       int32
	offRtHook        int32
	offJitStr        int32
	offJitStrNative  int32
	offJitAppended   int32

	// jitStringScratch offsets
	offSsRt         int32
	offSsSlowConcat int32
	offSsSlowAdd    int32
	offSsSlowAppend int32
	offSsSlowJoin   int32
	offSsSlowIndex  int32
	offSsRefillStub int32
	offSsCageBase   int32
	offSsEmptyStr   int32
	offSsCommaStr   int32
	offSsJoinOut    int32
	offSsSaveCtx    int32
	offSsSaveSt     int32
	offSsSaveBack   int32
	offSsSaveN      int32
	offSsSaveTotal  int32
	offSsSaveUnits  int32
	offSsSaveFlags  int32
	offSsSaveSlot   int32
	offSsTmp        int32
	offSsPartPtr    int32
	offSsPartLen    int32
	offSsNumBuf     int32
	offSsStrPools   int32
	offSsRopePool   int32
	offSsSlicePool  int32

	// Engine-heap StringHeader / ConsStringObj / ExternStringObj / SliceStringObj offsets
	offStrKind      int32
	offStrFlags     int32
	offStrAux16     int32
	offStrAux32     int32
	offStrLength    int32
	offStrByteLen   int32
	offConsLeft     int32
	offConsRight    int32
	offExternData   int32
	offSliceParent  int32
	offSliceUnits16 int32
	offSliceByteOff int32
	offSliceUnitOff int32

	// Engine-heap ArrayHeader offsets
	offArrKind     int32
	offArrFlags    int32
	offArrElems    int32
	offArrLen      int32
	offArrArrayLen int32

	// concatMemo / joinRecent / memoGate offsets
	offMemoSlots      int32
	offMemoRecent     int32
	offMemoRecentGate int32
	offMemoSeen       int32
	offMemoHits       int32
	offMemoOff        int32
	offRecentS        int32
	offRecentRefs     int32
	offRecentLens     int32
	offRecentN        int32
	offGateHits       int32
	offGateMisses     int32
	offGateSkip       int32

	// pairMemo / pairRecent offsets
	offPairTags       int32
	offPairStrs       int32
	offPairRecent     int32
	offPairRecentNext int32
	offPairGate       int32
	offPairRecentGate int32
	offPRecentA       int32
	offPRecentB       int32
	offPRecentS       int32

	// Constants
	stringBits        uint64
	objectBits        uint64
	undefBits         uint64
	nullBits          uint64
	numberLimit       uint64
	classArray        uint64
	objHasSparse      uint64
	jitJoinMaxElems   uint64
	jitJoinMaxBytes   uint64
	jitStrRefillJoin  uint64
	maxGoArgs         uint64
	goOpArgcShift     uint8
	goOpIndexShift    uint8
	trueBits          uint64
	falseBits         uint64
	searchIncludes    uint64
	indexOfMaxSubject int32
	goOpOwned         uint64
	goOpPrefix        uint64
	maxStringLength   uint64
	ropeThreshold     uint64
	strTailLongest    uint64
	longJoinPart      uint64
	concatMemoSlots   uint64
	concatMemoJudged  uint64
	pairMemoBits      uint64
	pairMemoWays      uint64
	pairMemoAfter     uint64
	memoWindow        uint64
	memoSkip          uint64
	memoSalt          uint64
	jitStrMaxRoom     uint64
	jitStrRefill0     uint64
	jitStrRefillRope  uint64
	jitStrRefillSlice uint64
	jitStrRefillMemo  uint64
	jitStrDisableMemo uint64
	jitStrRefillPair  uint64
	sizePairRecent    uint64

	// RoutineSubstring's: the context's one-character strings, and the
	// methods in a call's op (abi.SubstringSlice, SubstringSubstr).
	offCtxCharStrings int32
	substringSlice    uint64
	substringSubstr   uint64
}

// Bit flags packed into jitStringScratch.saveFlags.
// Bits 0..2 match heap.StrFlagASCII, heap.StrFlagEndsHigh, and
// heap.StrFlagStartsLow bit-for-bit so StringHeader.Aux16 can be compared and
// written directly.
const (
	flagASCII      = int32(heap.StrFlagASCII)     // 1 << 0
	flagEndsHigh   = int32(heap.StrFlagEndsHigh)  // 1 << 1
	flagStartsLow  = int32(heap.StrFlagStartsLow) // 1 << 2
	flagRecentOK   = 1 << 3
	flagTmpReady   = 1 << 4
	flagMemoActive = 1 << 5
	// bits 8..10 store the selected strPools class (0..5).
	flagClassShift = 8
)

func newEmitter(arch string, l *Layout) (*emitter, error) {
	m := newMasm(arch)
	if m == nil {
		return nil, fmt.Errorf("stringgen: unsupported arch %q", arch)
	}
	r := newReader(l)
	e := &emitter{arch: arch, m: m, r: r}

	e.offCtxHost = r.off("Context.Host")
	e.offCtxGoArgs = r.off("Context.GoArgs")
	e.offCtxStack = r.off("Context.Stack")
	e.offCtxGoLast = r.off("Context.GoLast")
	e.offCtxGoState = r.off("Context.GoState")
	e.offCtxGoStatus = r.off("Context.GoStatus")
	e.offCtxGoOp = r.off("Context.GoOp")
	e.offCtxGoKeep = r.off("Context.GoKeep")
	e.offCtxMarking = int32(r.konst("offCtxMarking"))
	e.offCtxCageBase = r.off("Context.CageBase")
	e.offCtxRememberObj = r.off("Context.RememberObj")
	e.offCtxCharStrings = r.off("Context.CharStrings")
	e.substringSlice = r.konst("substringSlice")
	e.substringSubstr = r.konst("substringSubstr")

	e.offStOp = r.off("GoCallState.Op")
	e.offStKeep = r.off("GoCallState.Keep")
	e.offStSetsPC = r.off("GoCallState.SetsPC")

	e.offGoArgNum = r.off("GoArg.Num")

	e.offPoolRefs = r.off("ObjectPool.Refs")
	e.offPoolCount = r.off("ObjectPool.Count")

	e.offRtMeter = r.off("Runtime.meter")
	e.offRtJIT = r.off("Runtime.jit")
	e.offRtConcatMemo = r.off("Runtime.concatMemo")
	e.offRtConcats = r.off("Runtime.concats")
	e.offRtConcatCount = r.off("Runtime.concatCount")
	e.offRtJoinStack = r.off("Runtime.joining")
	e.offRtInterrupt = r.off("Runtime.interruptCounter")
	e.offRtYield = int32(r.konst("offRuntimeYield"))
	e.offRtHook = int32(r.konst("offRuntimeHook"))
	e.offJitStr = r.off("jitState.str")
	e.offJitStrNative = r.off("jitState.strNative")
	e.offJitAppended = r.off("jitState.appended")

	e.offSsRt = r.off("jitStringScratch.rt")
	e.offSsSlowConcat = r.off("jitStringScratch.slowConcat")
	e.offSsSlowAdd = r.off("jitStringScratch.slowAdd")
	e.offSsSlowAppend = r.off("jitStringScratch.slowAppend")
	e.offSsSlowJoin = r.off("jitStringScratch.slowJoin")
	e.offSsSlowIndex = r.off("jitStringScratch.slowIndexOf")
	e.offSsRefillStub = r.off("jitStringScratch.refillStub")
	e.offSsCageBase = r.off("jitStringScratch.cageBase")
	e.offSsEmptyStr = r.off("jitStringScratch.emptyStr")
	e.offSsCommaStr = r.off("jitStringScratch.commaStr")
	e.offSsJoinOut = r.off("jitStringScratch.joinOut")
	e.offSsSaveCtx = r.off("jitStringScratch.saveCtx")
	e.offSsSaveSt = r.off("jitStringScratch.saveSt")
	e.offSsSaveBack = r.off("jitStringScratch.saveBack")
	e.offSsSaveN = r.off("jitStringScratch.saveN")
	e.offSsSaveTotal = r.off("jitStringScratch.saveTotal")
	e.offSsSaveUnits = r.off("jitStringScratch.saveUnits")
	e.offSsSaveFlags = r.off("jitStringScratch.saveFlags")
	e.offSsSaveSlot = r.off("jitStringScratch.saveSlot")
	e.offSsTmp = r.off("jitStringScratch.tmp")
	e.offSsPartPtr = r.off("jitStringScratch.partPtr")
	e.offSsPartLen = r.off("jitStringScratch.partLen")
	e.offSsNumBuf = r.off("jitStringScratch.numBuf")
	e.offSsStrPools = r.off("jitStringScratch.strPools")
	e.offSsRopePool = r.off("jitStringScratch.ropePool")
	e.offSsSlicePool = r.off("jitStringScratch.slicePool")

	e.offStrKind = r.off("StringHeader.Kind")
	e.offStrFlags = r.off("StringHeader.Flags")
	e.offStrAux16 = r.off("StringHeader.Aux16")
	e.offStrAux32 = r.off("StringHeader.Aux32")
	e.offStrLength = r.off("StringHeader.Length")
	e.offStrByteLen = r.off("StringHeader.ByteLen")
	e.offConsLeft = r.off("ConsStringObj.Left")
	e.offConsRight = r.off("ConsStringObj.Right")
	e.offExternData = r.off("ExternStringObj.DataPtr")
	e.offSliceParent = r.off("SliceStringObj.Parent")
	e.offSliceUnits16 = r.off("SliceStringObj.Units16")
	e.offSliceByteOff = r.off("SliceStringObj.ByteOffset")
	e.offSliceUnitOff = r.off("SliceStringObj.UnitOffset")

	e.offArrKind = r.off("ArrayHeader.Kind")
	e.offArrFlags = r.off("ArrayHeader.Aux16")
	e.offArrElems = r.off("ArrayHeader.Elems")
	e.offArrLen = r.off("ArrayHeader.Length")
	e.offArrArrayLen = r.off("ArrayHeader.ArrayLen")

	e.offMemoSlots = r.off("concatMemo.slots")
	e.offMemoRecent = int32(r.konst("offMemoRecent"))
	e.offMemoRecentGate = int32(r.konst("offMemoRecentGate"))
	e.offMemoSeen = r.off("concatMemo.seen")
	e.offMemoHits = r.off("concatMemo.hits")
	e.offMemoOff = r.off("concatMemo.off")
	e.offRecentS = int32(r.konst("offRecentS"))
	e.offRecentRefs = int32(r.konst("offRecentRefs"))
	e.offRecentLens = int32(r.konst("offRecentLens"))
	e.offRecentN = int32(r.konst("offRecentN"))
	e.offGateHits = r.off("memoGate.hits")
	e.offGateMisses = r.off("memoGate.misses")
	e.offGateSkip = r.off("memoGate.skip")

	e.offPairTags = r.off("pairMemo.tags")
	e.offPairStrs = r.off("pairMemo.strs")
	e.offPairRecent = r.off("pairMemo.recent")
	e.offPairRecentNext = r.off("pairMemo.recentNext")
	e.offPairGate = int32(r.konst("offPairGate"))
	e.offPairRecentGate = int32(r.konst("offPairRecentGate"))
	e.offPRecentA = r.off("pairRecent.a")
	e.offPRecentB = r.off("pairRecent.b")
	e.offPRecentS = r.off("pairRecent.s")

	e.stringBits = r.konst("stringBits")
	e.objectBits = r.konst("objectBits")
	e.undefBits = r.konst("undefBits")
	e.nullBits = r.konst("nullBits")
	e.numberLimit = r.konst("numberLimit")
	e.classArray = r.konst("classArray")
	e.objHasSparse = r.konst("objHasSparse")
	e.jitJoinMaxElems = r.konst("jitJoinMaxElems")
	e.jitJoinMaxBytes = r.konst("jitJoinMaxBytes")
	e.jitStrRefillJoin = r.konst("jitStrRefillJoin")
	e.maxGoArgs = r.konst("maxGoArgs")
	e.goOpArgcShift = uint8(r.konst("goOpArgcShift"))
	e.goOpIndexShift = uint8(r.konst("goOpIndexShift"))
	e.trueBits = r.konst("trueBits")
	e.falseBits = r.konst("falseBits")
	e.searchIncludes = r.konst("jitSearchIncludes")
	e.indexOfMaxSubject = int32(r.konst("indexOfMaxSubject"))
	e.goOpOwned = r.konst("goOpOwned")
	e.goOpPrefix = r.konst("goOpPrefix")
	e.maxStringLength = r.konst("maxStringLength")
	e.ropeThreshold = r.konst("ropeThreshold")
	e.strTailLongest = r.konst("strTailLongest")
	e.longJoinPart = r.konst("longJoinPart")
	e.concatMemoSlots = r.konst("concatMemoSlots")
	e.concatMemoJudged = r.konst("concatMemoJudged")
	e.pairMemoBits = r.konst("pairMemoBits")
	e.pairMemoWays = r.konst("pairMemoWays")
	e.pairMemoAfter = r.konst("pairMemoAfter")
	e.memoWindow = r.konst("memoWindow")
	e.memoSkip = r.konst("memoSkip")
	e.memoSalt = r.konst("memoSalt")
	e.jitStrMaxRoom = r.konst("jitStrMaxRoom")
	e.jitStrRefill0 = r.konst("jitStrRefill0")
	e.jitStrRefillRope = r.konst("jitStrRefillRope")
	e.jitStrRefillSlice = r.konst("jitStrRefillSlice")
	e.jitStrRefillMemo = r.konst("jitStrRefillMemo")
	e.jitStrDisableMemo = r.konst("jitStrDisableMemo")
	e.jitStrRefillPair = r.konst("jitStrRefillPair")
	e.sizePairRecent = r.konst("sizePairRecent")

	if err := r.err(); err != nil {
		return nil, err
	}
	return e, nil
}

// emitUnboxString checks whether the 8-byte NaN-boxed Value in valReg is a
// String (TagString | ref) and writes its zero-extended 32-bit heap.Ref to
// refDst; jumps to fail otherwise. tmpReg must differ from refDst.
func (e *emitter) emitUnboxString(valReg, refDst, tmpReg vreg, fail label) {
	m := e.m
	m.MovRR(refDst, valReg)
	m.MovImm(tmpReg, e.stringBits)
	m.Op(aluXor, refDst, tmpReg, true)
	m.MovRR(tmpReg, refDst)
	m.ShiftImm(shiftRight, tmpReg, 32, true)
	m.Op(aluTest, tmpReg, tmpReg, true)
	m.Jcc(condNE, fail)
}

// emitUnboxObject checks whether the 8-byte NaN-boxed Value in valReg is an
// Object (TagObject | ref) and writes its zero-extended 32-bit heap.Ref to
// refDst; jumps to fail otherwise. tmpReg must differ from refDst.
func (e *emitter) emitUnboxObject(valReg, refDst, tmpReg vreg, fail label) {
	m := e.m
	m.MovRR(refDst, valReg)
	m.MovImm(tmpReg, e.objectBits)
	m.Op(aluXor, refDst, tmpReg, true)
	m.MovRR(tmpReg, refDst)
	m.ShiftImm(shiftRight, tmpReg, 32, true)
	m.Op(aluTest, tmpReg, tmpReg, true)
	m.Jcc(condNE, fail)
}

// emitDerefRef computes ptrDst = cageReg + (uint64(refReg) << 3).
// ptrDst must differ from cageReg.
func (e *emitter) emitDerefRef(ptrDst, refReg, cageReg vreg) {
	if ptrDst == cageReg {
		panic("stringgen: emitDerefRef ptrDst aliases cageReg")
	}
	m := e.m
	m.MovRR(ptrDst, refReg)
	m.ShiftImm(shiftLeft, ptrDst, 3, true)
	m.Op(aluAdd, ptrDst, cageReg, true)
}

// emitLoadCageBase loads ss.cageBase into dst while rS holds *jitStringScratch.
func (e *emitter) emitLoadCageBase(dst vreg) {
	e.m.Load(dst, rS, e.offSsCageBase)
}

// emitPeekPoolRef loads poolReg.Refs[poolReg.Count - 1] (zero-extended uint32)
// into refDst. poolReg must differ from r2. Clobbers r2.
func (e *emitter) emitPeekPoolRef(refDst, poolReg vreg) {
	m := e.m
	m.Load(r2, poolReg, e.offPoolCount)
	m.OpImm(aluSub, r2, 1, true)
	m.ShiftImm(shiftLeft, r2, 2, true)
	m.Op(aluAdd, r2, poolReg, true)
	m.LoadU32(refDst, r2, e.offPoolRefs)
}

// emitPopPoolRef decrements poolReg.Count and clears poolReg.Refs[idx] = 0.
// poolReg must differ from r0 and r2. Clobbers r0, r2.
func (e *emitter) emitPopPoolRef(poolReg vreg) {
	m := e.m
	m.Load(r2, poolReg, e.offPoolCount)
	m.OpImm(aluSub, r2, 1, true)
	m.Store(poolReg, e.offPoolCount, r2)
	m.ShiftImm(shiftLeft, r2, 2, true)
	m.Op(aluAdd, r2, poolReg, true)
	m.MovImm(r0, 0)
	m.Store32(r2, e.offPoolRefs, r0)
}

// emitAcquireRope ensures ss.ropePool has a young (ColorYoung) or already
// logged (FlagLogged) ConsStringObj at its top.
func (e *emitter) emitAcquireRope(fail label) {
	e.emitAcquirePoolRef(e.offSsRopePool, e.jitStrRefillRope, fail)
}

// emitAcquireSlice ensures ss.slicePool has a young (ColorYoung) or already
// logged (FlagLogged) SliceStringObj at its top.
func (e *emitter) emitAcquireSlice(fail label) {
	e.emitAcquirePoolRef(e.offSsSlicePool, e.jitStrRefillSlice, fail)
}

// emitAcquirePoolRef ensures the pool at [rS + poolOff] has a young
// (ColorYoung) or already logged (FlagLogged) object at its top. When a pooled
// object has been promoted to old generation by a minor GC and is not yet
// logged, it logs the object via ctx.RememberObj (non-collecting StickyImmix
// barrier), or discards and refills when ctx.RememberObj is unset, so we never
// create an unlogged old->young edge.
// On success, leaves r3 = ref (uint32) and r1 = ptr (cage addr);
// the entry stays at pool.Refs[count-1] until popped after ctx.Keep is written.
// On failure (meter / noRopeRefill), jumps to fail.
// Preserves rS; clobbers r0..r3, r7, r11 (and r0..r11 if refill/barrier runs).
func (e *emitter) emitAcquirePoolRef(poolOff int32, refillCode uint64, fail label) {
	m := e.m
	scanLoop := m.NewLabel()
	doRefill := m.NewLabel()
	haveObj := m.NewLabel()

	m.Load(r7, rS, poolOff)
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, doRefill)

	m.Bind(scanLoop)
	m.Load(r11, r7, e.offPoolCount)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, doRefill)
	m.OpImm(aluSub, r11, 1, true)
	m.MovRR(r2, r11)
	m.ShiftImm(shiftLeft, r2, 2, true)
	m.Op(aluAdd, r2, r7, true)
	m.LoadU32(r3, r2, e.offPoolRefs) // r3 = objRef
	e.emitLoadCageBase(r0)
	e.emitDerefRef(r1, r3, r0) // r1 = objPtr
	// StickyImmix barrier check: young (ColorMask == ColorYoung) or FlagLogged.
	m.LoadU8(r0, r1, e.offStrFlags)
	m.MovRR(r2, r0)
	m.OpImm(aluAnd, r2, int32(heap.ColorMask), false)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condE, haveObj)
	m.OpImm(aluTest, r0, int32(heap.FlagLogged), false)
	m.Jcc(condNE, haveObj)
	// Unlogged old object: call ctx.RememberObj(ctx in rS, owner in r1,
	// retAddr in r8) when installed, else discard and retry.
	m.Load(r0, rS, e.offSsSaveCtx)
	m.Load(r2, r0, e.offCtxRememberObj)
	discardOld := m.NewLabel()
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, discardOld)
	m.MovRR(r1, r3) // owner Ref
	m.MovRR(rS, r0) // ctx (preserved by jitRememberObj)
	remBack := m.NewLabel()
	m.LeaLabel(r8, remBack)
	m.JmpReg(r2)
	m.Bind(remBack)
	// Restore rS = *jitStringScratch and reload objRef (r3) and objPtr (r1).
	e.emitScratchOf(rS)
	m.Load(r7, rS, poolOff)
	e.emitPeekPoolRef(r3, r7)
	e.emitLoadCageBase(r0)
	e.emitDerefRef(r1, r3, r0)
	m.Jmp(haveObj)

	m.Bind(discardOld)
	// Fallback when ctx.RememberObj == 0: pop/discard without mutating and retry.
	m.Store(r7, e.offPoolCount, r11)
	m.MovRR(r2, r11)
	m.ShiftImm(shiftLeft, r2, 2, true)
	m.Op(aluAdd, r2, r7, true)
	m.MovImm(r0, 0)
	m.Store32(r2, e.offPoolRefs, r0)
	m.Jmp(scanLoop)

	m.Bind(doRefill)
	e.emitCallRefillImm(refillCode)
	m.Load(r7, rS, poolOff)
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, fail)
	m.Load(r11, r7, e.offPoolCount)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, fail)
	m.OpImm(aluSub, r11, 1, true)
	m.MovRR(r2, r11)
	m.ShiftImm(shiftLeft, r2, 2, true)
	m.Op(aluAdd, r2, r7, true)
	m.LoadU32(r3, r2, e.offPoolRefs) // r3 = objRef
	e.emitLoadCageBase(r0)
	e.emitDerefRef(r1, r3, r0) // r1 = objPtr
	m.LoadU8(r0, r1, e.offStrFlags)
	m.MovRR(r2, r0)
	m.OpImm(aluAnd, r2, int32(heap.ColorMask), false)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condE, haveObj)
	m.OpImm(aluTest, r0, int32(heap.FlagLogged), false)
	m.Jcc(condE, fail)

	m.Bind(haveObj)
}

// emitCallRefill invokes jitStrRefillStub(rS, actionCode, next). Preserves rS;
// clobbers r0..r11.
func (e *emitter) emitCallRefill(codeReg vreg) {
	m := e.m
	back := m.NewLabel()
	m.MovRR(r1, codeReg)
	m.LeaLabel(r0, back)
	m.Load(r2, rS, e.offSsRefillStub)
	m.JmpReg(r2)
	m.Bind(back)
}

// emitCallRefillImm invokes jitStrRefillStub(rS, code, next).
func (e *emitter) emitCallRefillImm(code uint64) {
	e.m.MovImm(r1, code)
	e.emitCallRefill(r1)
}

// emitStoreKeepResult writes the 8-byte NaN-boxed Value (TagString | refReg)
// into the call's keep cell, the frame's slot st.Keep past ctx.Stack
// (abi.Context.KeepWord, 8 bytes per slot). Engine-heap Values hold no Go
// pointer, so no Go write barrier is needed.
// Preserves rS and r4..r11; clobbers r0..r3.
func (e *emitter) emitStoreKeepResult(refReg vreg) {
	m := e.m
	m.MovRR(r1, refReg)
	m.MovImm(r3, e.stringBits)
	m.Op(aluOr, r1, r3, true)
	m.Load(r0, rS, e.offSsSaveSt)
	m.Load(r0, r0, e.offStKeep)
	m.ShiftImm(shiftLeft, r0, 3, true)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r2, r2, e.offCtxStack)
	m.Op(aluAdd, r0, r2, true)
	m.Store(r0, 0, r1)
}

// emitLoadKeepResultRef reloads the 32-bit String Ref from the call's keep
// cell (emitStoreKeepResult) into dst (dst != r0). Clobbers r0.
func (e *emitter) emitLoadKeepResultRef(dst vreg) {
	m := e.m
	m.Load(dst, rS, e.offSsSaveSt)
	m.Load(dst, dst, e.offStKeep)
	m.ShiftImm(shiftLeft, dst, 3, true)
	m.Load(r0, rS, e.offSsSaveCtx)
	m.Load(r0, r0, e.offCtxStack)
	m.Op(aluAdd, dst, r0, true)
	m.LoadU32(dst, dst, 0)
}

// emitAll emits every native string routine and shared subroutines.
func (e *emitter) emitAll() ([]byte, []uint32, error) {
	m := e.m
	e.bailConcatEarly = m.NewLabel()
	e.bailConcat = m.NewLabel()
	e.bailAddEarly = m.NewLabel()
	e.bailAdd = m.NewLabel()
	e.bailAppendEarly = m.NewLabel()
	e.bailAppend = m.NewLabel()
	e.bailJoinEarly = m.NewLabel()
	e.bailIndexOfEarly = m.NewLabel()
	e.bailJoin = m.NewLabel()
	e.strDataSub = m.NewLabel()
	e.copyBytesSub = m.NewLabel()
	e.eqBytesSub = m.NewLabel()
	e.formatInt32Sub = m.NewLabel()
	e.memoHashSub = m.NewLabel()
	e.finishReturn = m.NewLabel()
	e.finishLeafReturn = m.NewLabel()

	lConcat := m.NewLabel()
	m.Bind(lConcat)
	e.emitRoutineConcat()

	m.Align(16)
	lAdd := m.NewLabel()
	m.Bind(lAdd)
	e.emitRoutineAdd()

	m.Align(16)
	lAppend := m.NewLabel()
	m.Bind(lAppend)
	e.emitRoutineAppend()

	m.Align(16)
	lJoin := m.NewLabel()
	m.Bind(lJoin)
	e.emitRoutineArrayJoin()

	m.Align(16)
	lIndexOf := m.NewLabel()
	m.Bind(lIndexOf)
	e.emitRoutineIndexOf()

	m.Align(16)
	lSubstring := m.NewLabel()
	m.Bind(lSubstring)
	e.emitRoutineSubstring()

	m.Align(16)
	e.emitSharedSubroutines()

	code, err := m.Finish()
	if err != nil {
		return nil, nil, err
	}
	offs := []uint32{
		uint32(m.Offset(lConcat)),
		uint32(m.Offset(lAdd)),
		uint32(m.Offset(lAppend)),
		uint32(m.Offset(lJoin)),
		uint32(m.Offset(lIndexOf)),
		uint32(m.Offset(lSubstring)),
	}
	return code, offs, nil
}

func (e *emitter) emitSharedSubroutines() {
	m := e.m

	// bailConcatEarly: rS=ctx, r0=back, r1=st untouched.
	m.Bind(e.bailConcatEarly)
	m.Load(r2, rS, e.offCtxHost)
	m.Load(r2, r2, e.offRtJIT)
	m.Load(r2, r2, e.offJitStr)
	m.Load(r2, r2, e.offSsSlowConcat)
	m.JmpReg(r2)

	// bailConcat: rS=ss -> restore ctx/st/back and jump to slowConcat.
	m.Bind(e.bailConcat)
	m.Load(r0, rS, e.offSsSaveBack)
	m.Load(r1, rS, e.offSsSaveSt)
	m.Load(r2, rS, e.offSsSlowConcat)
	m.Load(rS, rS, e.offSsSaveCtx)
	m.JmpReg(r2)

	// bailAddEarly: rS=ctx, r0=back, r1=st untouched.
	m.Bind(e.bailAddEarly)
	m.Load(r2, rS, e.offCtxHost)
	m.Load(r2, r2, e.offRtJIT)
	m.Load(r2, r2, e.offJitStr)
	m.Load(r2, r2, e.offSsSlowAdd)
	m.JmpReg(r2)

	// bailAdd: rS=ss -> restore ctx/st/back and jump to slowAdd.
	m.Bind(e.bailAdd)
	m.Load(r0, rS, e.offSsSaveBack)
	m.Load(r1, rS, e.offSsSaveSt)
	m.Load(r2, rS, e.offSsSlowAdd)
	m.Load(rS, rS, e.offSsSaveCtx)
	m.JmpReg(r2)

	// bailAppendEarly: rS=ctx, r0=back, r1=st untouched.
	m.Bind(e.bailAppendEarly)
	m.Load(r2, rS, e.offCtxHost)
	m.Load(r2, r2, e.offRtJIT)
	m.Load(r2, r2, e.offJitStr)
	m.Load(r2, r2, e.offSsSlowAppend)
	m.JmpReg(r2)

	// bailAppend: rS=ss -> restore ctx/st/back and jump to slowAppend.
	m.Bind(e.bailAppend)
	m.Load(r0, rS, e.offSsSaveBack)
	m.Load(r1, rS, e.offSsSaveSt)
	m.Load(r2, rS, e.offSsSlowAppend)
	m.Load(rS, rS, e.offSsSaveCtx)
	m.JmpReg(r2)

	// bailJoinEarly: rS=ctx, r0=back, r1=st untouched -> jump to jitLeafFast.
	m.Bind(e.bailJoinEarly)
	m.Load(r2, rS, e.offCtxHost)
	m.Load(r2, r2, e.offRtJIT)
	m.Load(r2, r2, e.offJitStr)
	m.Load(r2, r2, e.offSsSlowJoin)
	m.JmpReg(r2)

	// bailIndexOfEarly: rS=ctx, r0=back, r1=st untouched -> jump to
	// jitIndexOfStub, Go's routine.
	m.Bind(e.bailIndexOfEarly)
	m.Load(r2, rS, e.offCtxHost)
	m.Load(r2, r2, e.offRtJIT)
	m.Load(r2, r2, e.offJitStr)
	m.Load(r2, r2, e.offSsSlowIndex)
	m.JmpReg(r2)

	// bailJoin: rS=ss -> restore ctx/st/back and jump to jitLeafFast.
	m.Bind(e.bailJoin)
	m.Load(r0, rS, e.offSsSaveBack)
	m.Load(r1, rS, e.offSsSaveSt)
	m.Load(r2, rS, e.offSsSlowJoin)
	m.Load(rS, rS, e.offSsSaveCtx)
	m.JmpReg(r2)

	// strDataSub: resolves the inline/backing byte pointer of a non-rope
	// engine-heap string (KindFlatASCIIString, KindFlatUTF8String,
	// KindExternString, KindSliceString, or KindThinString forwarding to one).
	// Entry: r3=string ptr (preserved), r2=cageBase, r8=retAddr.
	// Returns r5=data ptr, r2=0 on success or r2=1 if KindConsString/other.
	// Preserves rS, r0, r1, r3, r4, r7, r9, r10, r11; clobbers r2, r5, r6.
	m.Bind(e.strDataSub)
	sdLoop := m.NewLabel()
	sdNotASCII := m.NewLabel()
	sdNotUTF8 := m.NewLabel()
	sdNotExtern := m.NewLabel()
	sdNotThin := m.NewLabel()
	sdFail := m.NewLabel()
	m.MovRR(r6, r3)
	m.Bind(sdLoop)
	m.LoadU8(r5, r6, e.offStrKind)
	m.OpImm(aluCmp, r5, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condNE, sdNotASCII)
	m.Lea(r5, r6, heap.StringHdrSize)
	m.MovImm(r2, 0)
	m.JmpReg(r8)

	m.Bind(sdNotASCII)
	m.OpImm(aluCmp, r5, int32(heap.KindFlatUTF8String), false)
	m.Jcc(condNE, sdNotUTF8)
	m.Lea(r5, r6, heap.FlatUTF8DataOffset)
	m.MovImm(r2, 0)
	m.JmpReg(r8)

	m.Bind(sdNotUTF8)
	m.OpImm(aluCmp, r5, int32(heap.KindExternString), false)
	m.Jcc(condNE, sdNotExtern)
	m.Load(r5, r6, e.offExternData)
	m.MovImm(r2, 0)
	m.JmpReg(r8)

	m.Bind(sdNotExtern)
	m.OpImm(aluCmp, r5, int32(heap.KindThinString), false)
	m.Jcc(condNE, sdNotThin)
	m.LoadU32(r6, r6, e.offConsLeft)
	m.ShiftImm(shiftLeft, r6, 3, true)
	m.Op(aluAdd, r6, r2, true)
	m.Jmp(sdLoop)

	m.Bind(sdNotThin)
	m.OpImm(aluCmp, r5, int32(heap.KindSliceString), false)
	m.Jcc(condNE, sdFail)
	// SliceString: Parent is always flat or external (never SliceString/ThinString).
	m.LoadU32(r5, r6, e.offSliceByteOff)
	m.LoadU32(r6, r6, e.offSliceParent)
	m.ShiftImm(shiftLeft, r6, 3, true)
	m.Op(aluAdd, r6, r2, true)
	m.LoadU8(r2, r6, e.offStrKind)
	sdSliceNotASCII := m.NewLabel()
	sdSliceNotUTF8 := m.NewLabel()
	m.OpImm(aluCmp, r2, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condNE, sdSliceNotASCII)
	m.Op(aluAdd, r5, r6, true)
	m.OpImm(aluAdd, r5, heap.StringHdrSize, true)
	m.MovImm(r2, 0)
	m.JmpReg(r8)
	m.Bind(sdSliceNotASCII)
	m.OpImm(aluCmp, r2, int32(heap.KindFlatUTF8String), false)
	m.Jcc(condNE, sdSliceNotUTF8)
	m.Op(aluAdd, r5, r6, true)
	m.OpImm(aluAdd, r5, heap.FlatUTF8DataOffset, true)
	m.MovImm(r2, 0)
	m.JmpReg(r8)
	m.Bind(sdSliceNotUTF8)
	m.OpImm(aluCmp, r2, int32(heap.KindExternString), false)
	m.Jcc(condNE, sdFail)
	m.Load(r6, r6, e.offExternData)
	m.Op(aluAdd, r5, r6, true)
	m.MovImm(r2, 0)
	m.JmpReg(r8)

	m.Bind(sdFail)
	m.MovImm(r2, 1)
	m.JmpReg(r8)

	// finishReturn: rS=ss, result already stored in ctx.KeepWord(st.Keep).
	// Nothing reads GoLast/GoOp/GoKeep/GoState of a succeeded routine call.
	m.Bind(e.finishReturn)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.StoreImm(r2, e.offCtxGoStatus, 0)
	// Increment r.jit.strNative.
	m.Load(r3, rS, e.offSsRt)
	m.Load(r3, r3, e.offRtJIT)
	m.Load(r4, r3, e.offJitStrNative)
	m.OpImm(aluAdd, r4, 1, true)
	m.Store(r3, e.offJitStrNative, r4)
	m.Load(r0, rS, e.offSsSaveBack)
	m.MovRR(rS, r2)
	m.JmpReg(r0)

	// finishLeafReturn: rS=ss, 8-byte NaN-boxed result Value already stored in
	// ctx.KeepWord(st.Keep). Returns the full 8-byte Value in r8 (R11 on
	// amd64, R16 on arm64) per jitLeafFast ABI.
	m.Bind(e.finishLeafReturn)
	m.Load(r3, rS, e.offSsRt)
	m.Load(r3, r3, e.offRtJIT)
	m.Load(r4, r3, e.offJitStrNative)
	m.OpImm(aluAdd, r4, 1, true)
	m.Store(r3, e.offJitStrNative, r4)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.StoreImm(r2, e.offCtxGoStatus, 0)
	m.Load(r8, rS, e.offSsSaveSt)
	m.Load(r8, r8, e.offStKeep)
	m.ShiftImm(shiftLeft, r8, 3, true)
	m.Load(r3, r2, e.offCtxStack)
	m.Op(aluAdd, r8, r3, true)
	m.Load(r8, r8, 0)
	m.Load(r0, rS, e.offSsSaveBack)
	m.MovRR(rS, r2)
	m.JmpReg(r0)

	// copyBytesSub: r4=dst, r5=src, r6=len (>= 0), r8=retAddr.
	// Uses overlapping tail loads/stores to avoid byte-by-byte loops.
	// Advances r4 by len; clobbers r2, r5, r6.
	m.Bind(e.copyBytesSub)
	cpLoop8 := m.NewLabel()
	cpSmall := m.NewLabel()
	cpLT4 := m.NewLabel()
	cpLT2 := m.NewLabel()
	cpDone := m.NewLabel()
	m.OpImm(aluCmp, r6, 8, true)
	m.Jcc(condB, cpSmall)
	// len >= 8: 8-byte loop while len > 8, then one overlapping 8-byte tail copy.
	m.Bind(cpLoop8)
	m.OpImm(aluCmp, r6, 8, true)
	cpTail8 := m.NewLabel()
	m.Jcc(condBE, cpTail8)
	m.Load(r2, r5, 0)
	m.Store(r4, 0, r2)
	m.OpImm(aluAdd, r4, 8, true)
	m.OpImm(aluAdd, r5, 8, true)
	m.OpImm(aluSub, r6, 8, true)
	m.Jmp(cpLoop8)
	m.Bind(cpTail8)
	// Final 1..8 bytes: load/store 8 bytes ending at src+len / dst+len.
	m.Op(aluAdd, r5, r6, true)
	m.Op(aluAdd, r4, r6, true)
	m.Load(r2, r5, -8)
	m.Store(r4, -8, r2)
	m.JmpReg(r8)

	// len in 0..7.
	m.Bind(cpSmall)
	m.OpImm(aluCmp, r6, 4, true)
	m.Jcc(condB, cpLT4)
	// len in 4..7: two overlapping 4-byte copies.
	m.LoadU32(r2, r5, 0)
	m.Store32(r4, 0, r2)
	m.Op(aluAdd, r5, r6, true)
	m.Op(aluAdd, r4, r6, true)
	m.LoadU32(r2, r5, -4)
	m.Store32(r4, -4, r2)
	m.JmpReg(r8)

	m.Bind(cpLT4)
	m.OpImm(aluCmp, r6, 2, true)
	m.Jcc(condB, cpLT2)
	// len in 2..3: two overlapping 2-byte copies.
	m.LoadU16(r2, r5, 0)
	m.Store16(r4, 0, r2)
	m.Op(aluAdd, r5, r6, true)
	m.Op(aluAdd, r4, r6, true)
	m.LoadU16(r2, r5, -2)
	m.Store16(r4, -2, r2)
	m.JmpReg(r8)

	m.Bind(cpLT2)
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condE, cpDone)
	m.LoadU8(r2, r5, 0)
	m.Store8(r4, 0, r2)
	m.OpImm(aluAdd, r4, 1, true)
	m.Bind(cpDone)
	m.JmpReg(r8)

	// eqBytesSub: r4=a, r5=b, r6=len (>= 0), r8=retAddr.
	// Returns r0=0 if equal, r0=1 if unequal. Clobbers r2, r3, r4, r5, r6.
	m.Bind(e.eqBytesSub)
	eqLoop8 := m.NewLabel()
	eqTail := m.NewLabel()
	eqLoop1 := m.NewLabel()
	eqMatch := m.NewLabel()
	eqMiss := m.NewLabel()
	// For eight bytes or more finish with the last full word.
	// It may overlap the previous word, but lies within both strings.
	m.OpImm(aluCmp, r6, 8, true)
	m.Jcc(condB, eqTail)
	eqLast := m.NewLabel()
	m.OpImm(aluSub, r6, 8, true)
	m.Jcc(condE, eqLast)
	m.Bind(eqLoop8)
	m.Load(r2, r4, 0)
	m.Load(r3, r5, 0)
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condNE, eqMiss)
	m.OpImm(aluAdd, r4, 8, true)
	m.OpImm(aluAdd, r5, 8, true)
	m.OpImm(aluSub, r6, 8, true)
	m.Jcc(condG, eqLoop8)
	m.Op(aluAdd, r4, r6, true)
	m.Op(aluAdd, r5, r6, true)
	m.Bind(eqLast)
	m.Load(r2, r4, 0)
	m.Load(r3, r5, 0)
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condNE, eqMiss)
	m.Jmp(eqMatch)
	m.Bind(eqTail)
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condE, eqMatch)
	m.Bind(eqLoop1)
	m.LoadU8(r2, r4, 0)
	m.LoadU8(r3, r5, 0)
	m.Op(aluCmp, r2, r3, false)
	m.Jcc(condNE, eqMiss)
	m.OpImm(aluAdd, r4, 1, true)
	m.OpImm(aluAdd, r5, 1, true)
	m.OpImm(aluSub, r6, 1, true)
	m.Jcc(condNE, eqLoop1)
	m.Bind(eqMatch)
	m.MovImm(r0, 0)
	m.JmpReg(r8)
	m.Bind(eqMiss)
	m.MovImm(r0, 1)
	m.JmpReg(r8)

	// formatInt32Sub: r4=signed int64 (in int32 range), r5=end of 16-byte buf, r8=retAddr.
	// Returns r4=start ptr, r5=digitLen (1..11). Clobbers r2, r3, r6, r7.
	m.Bind(e.formatInt32Sub)
	fmtPos := m.NewLabel()
	fmtLoop := m.NewLabel()
	fmtDone := m.NewLabel()
	m.MovRR(r6, r5) // r6 = end
	m.MovImm(r7, 0) // r7 = neg flag
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condNS, fmtPos)
	m.MovImm(r7, 1)
	m.MovImm(r2, 0)
	m.Op(aluSub, r2, r4, true) // unsigned abs: handles -2147483648 -> 0x80000000
	m.MovRR(r4, r2)
	m.Bind(fmtPos)
	m.Bind(fmtLoop)
	// q = (u * 0xcccccccd) >> 35 (exact for all uint32 u).
	m.MovImm(r3, 0xcccccccd)
	m.MovRR(r2, r4)
	m.Mul(r2, r3)
	m.ShiftImm(shiftRight, r2, 35, true) // r2 = q
	m.ImulImm(r3, r2, 10)                // r3 = q * 10
	m.Op(aluSub, r4, r3, true)           // r4 = rem (0..9)
	m.OpImm(aluAdd, r4, '0', true)
	m.OpImm(aluSub, r5, 1, true)
	m.Store8(r5, 0, r4)
	m.MovRR(r4, r2)
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condNE, fmtLoop)
	m.Op(aluTest, r7, r7, false)
	m.Jcc(condE, fmtDone)
	m.OpImm(aluSub, r5, 1, true)
	m.MovImm(r2, '-')
	m.Store8(r5, 0, r2)
	m.Bind(fmtDone)
	m.MovRR(r4, r5)            // start ptr
	m.Op(aluSub, r6, r5, true) // r6 = end - start = len
	m.MovRR(r5, r6)
	m.JmpReg(r8)

	// memoHashSub: r4=ptr, r5=len (>= 0), r8=retAddr.
	// Matches concatpair.go:memoHash exactly. Returns r0=hash.
	// Clobbers r1, r2, r3, r4, r5, r6, r7.
	m.Bind(e.memoHashSub)
	mhLoop8 := m.NewLabel()
	mhTail := m.NewLabel()
	mhLoop1 := m.NewLabel()
	mhFin := m.NewLabel()
	m.MovImm(r0, e.memoSalt)
	m.Op(aluXor, r0, r5, true) // h = memoSalt ^ len
	m.MovImm(r6, 0x9e3779b97f4a7c15)
	m.Bind(mhLoop8)
	m.OpImm(aluCmp, r5, 8, true)
	m.Jcc(condB, mhTail)
	m.Load(r2, r4, 0)
	m.Op(aluXor, r0, r2, true)
	m.Mul(r0, r6)
	m.OpImm(aluAdd, r4, 8, true)
	m.OpImm(aluSub, r5, 8, true)
	m.Jmp(mhLoop8)
	m.Bind(mhTail)
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condE, mhFin)
	m.MovImm(r2, 0) // w = 0
	m.MovImm(r1, 0) // shift = 0 (must be in r1 for amd64 ShiftReg)
	m.Bind(mhLoop1)
	m.LoadU8(r3, r4, 0)
	m.ShiftReg(shiftLeft, r3, r1, true)
	m.Op(aluOr, r2, r3, true)
	m.OpImm(aluAdd, r4, 1, true)
	m.OpImm(aluAdd, r1, 8, true)
	m.OpImm(aluSub, r5, 1, true)
	m.Jcc(condNE, mhLoop1)
	m.Op(aluXor, r0, r2, true)
	m.Mul(r0, r6)
	m.Bind(mhFin)
	m.MovRR(r2, r0)
	m.ShiftImm(shiftRight, r2, 29, true)
	m.Op(aluXor, r0, r2, true)
	m.MovImm(r6, 0xbf58476d1ce4e5b9)
	m.Mul(r0, r6)
	m.MovRR(r2, r0)
	m.ShiftImm(shiftRight, r2, 32, true)
	m.Op(aluXor, r0, r2, true)
	m.JmpReg(r8)
}

// emitRoutineConcat emits RoutineConcat for abi.GoStubConcat.
// Entry: rS=ctx, r1=st (*abi.GoCallState), r0=back.
func (e *emitter) emitRoutineConcat() {
	m := e.m

	// Pre-guards before switching rS from ctx to *jitStringScratch.
	m.LoadU8(r2, r1, e.offStSetsPC)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.bailConcatEarly)

	m.Load(r2, rS, e.offCtxHost) // r2 = *Runtime
	unmarked := m.NewLabel()
	m.LoadU8(r3, r2, e.offRtYield)
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condE, unmarked)
	m.Load(r3, rS, e.offCtxMarking)
	m.LoadU8(r3, r3, 0)
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condNE, e.bailConcatEarly)
	m.Bind(unmarked)

	m.Load(r3, r2, e.offRtHook)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, e.bailConcatEarly)

	m.Load(r3, r2, e.offRtMeter)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, e.bailConcatEarly)

	// Extract part count n = (st.Op >> GoOpArgcShift) & 0xff; require 2..MaxGoArgs.
	m.Load(r4, r1, e.offStOp)
	m.ShiftImm(shiftRight, r4, e.goOpArgcShift, true)
	m.OpImm(aluAnd, r4, 0xff, true)
	m.OpImm(aluCmp, r4, 2, true)
	m.Jcc(condB, e.bailConcatEarly)
	m.OpImm(aluCmp, r4, int32(e.maxGoArgs), true)
	m.Jcc(condA, e.bailConcatEarly)

	// Switch rS to *jitStringScratch and save ctx/st/back/n.
	m.Load(r3, r2, e.offRtJIT)
	m.Load(r3, r3, e.offJitStr)
	m.Store(r3, e.offSsSaveCtx, rS)
	m.Store(r3, e.offSsSaveSt, r1)
	m.Store(r3, e.offSsSaveBack, r0)
	m.Store(r3, e.offSsSaveN, r4)
	m.MovRR(rS, r3)

	// =========================================================================
	// Fast Path A: concatMemo.recent (joinRecent.find) — zero-alloc hit path
	// for repeated 2..4 flat ASCII string joins (e.g. Splay leaf strings).
	// Does not mutate memo state on miss so a subsequent bail to Go stays clean.
	// =========================================================================
	recentMiss := m.NewLabel()
	m.Load(r9, r2, e.offRtConcatMemo) // r9 = *concatMemo
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, recentMiss)
	m.LoadU32(r3, r9, e.offMemoOff)
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condNE, recentMiss)
	m.LoadU32(r3, r9, e.offMemoRecentGate+e.offGateSkip)
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condNE, recentMiss)
	m.LoadU32(r10, r9, e.offMemoRecent+e.offRecentS) // r10 = recent.s (String Ref)
	m.Op(aluTest, r10, r10, false)
	m.Jcc(condE, recentMiss)
	m.LoadU8(r3, r9, e.offMemoRecent+e.offRecentN)
	m.Op(aluCmp, r3, r4, true) // recent.n == n?
	m.Jcc(condNE, recentMiss)

	// Verify recent.s is KindFlatASCIIString so its bytes start at +StringHdrSize.
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r3, r10, r2)
	m.LoadU8(r0, r3, e.offStrKind)
	m.OpImm(aluCmp, r0, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condNE, recentMiss)

	// Loop i = 0..n-1 comparing GoArgs[i] against recent.refs[i], recent.lens[i],
	// and bytes in recent.s[at:at+wantLen].
	// r9 = *concatMemo, r10 = recent.s (Ref), r11 = i, r7 = at (byte offset in recent.s).
	m.MovImm(r11, 0)
	m.MovImm(r7, 0)
	recLoop := m.NewLabel()
	recCheckEnd := m.NewLabel()
	recHit := m.NewLabel()
	m.Bind(recLoop)
	m.Load(r2, rS, e.offSsSaveN)
	m.Op(aluCmp, r11, r2, true)
	m.Jcc(condAE, recCheckEnd)

	// Load GoArgs[i]: offset = offCtxGoArgs + i*16.
	m.MovRR(r3, r11)
	m.ShiftImm(shiftLeft, r3, 4, true)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Op(aluAdd, r3, r2, true)
	m.Load(r3, r3, e.offCtxGoArgs+e.offGoArgNum)
	e.emitUnboxString(r3, r3, r2, recentMiss) // r3 = sRef

	// Compare Ref with recent.refs[i].
	m.MovRR(r2, r11)
	m.ShiftImm(shiftLeft, r2, 2, true)
	m.Op(aluAdd, r2, r9, true)
	m.LoadU32(r0, r2, e.offMemoRecent+e.offRecentRefs)
	m.Op(aluCmp, r3, r0, false)
	m.Jcc(condNE, recentMiss)

	// Deref sRef -> sPtr (r3); must be flat, ASCII, non-building.
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r3, r3, r2)
	m.LoadU16(r0, r3, e.offStrAux16)
	m.OpImm(aluAnd, r0, int32(heap.StrFlagASCII|heap.StrFlagBuilding), false)
	m.OpImm(aluCmp, r0, int32(heap.StrFlagASCII), false)
	m.Jcc(condNE, recentMiss)

	// Compare byte length with recent.lens[i].
	m.Lea(r0, r9, e.offMemoRecent+e.offRecentLens)
	m.LoadIdx8(r6, r0, r11) // r6 = wantLen
	m.LoadU32(r0, r3, e.offStrByteLen)
	m.Op(aluCmp, r0, r6, true)
	m.Jcc(condNE, recentMiss)

	// Resolve s's byte pointer into r5 (fast path for KindFlatASCIIString).
	recGotData := m.NewLabel()
	m.LoadU8(r0, r3, e.offStrKind)
	m.OpImm(aluCmp, r0, int32(heap.KindFlatASCIIString), false)
	recSlowData := m.NewLabel()
	m.Jcc(condNE, recSlowData)
	m.Lea(r5, r3, heap.StringHdrSize)
	m.Jmp(recGotData)
	m.Bind(recSlowData)
	recDataBack := m.NewLabel()
	m.LeaLabel(r8, recDataBack)
	m.Jmp(e.strDataSub)
	m.Bind(recDataBack)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, recentMiss)
	m.LoadU32(r6, r3, e.offStrByteLen) // strDataSub clobbers r6 (wantLen)
	m.Bind(recGotData)

	// Compare bytes: r4 = recent.s bytes + at, r5 = s bytes, r6 = wantLen.
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r4, r10, r2)
	m.LoadU32(r0, r4, e.offStrByteLen)
	m.MovRR(r2, r7)
	m.Op(aluAdd, r2, r6, true)
	m.Op(aluCmp, r2, r0, true)
	m.Jcc(condA, recentMiss)
	m.Lea(r4, r4, heap.StringHdrSize)
	m.Op(aluAdd, r4, r7, true)
	m.MovRR(r7, r2) // advance at += wantLen
	recEqBack := m.NewLabel()
	m.LeaLabel(r8, recEqBack)
	m.Jmp(e.eqBytesSub)
	m.Bind(recEqBack)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condNE, recentMiss)

	m.OpImm(aluAdd, r11, 1, true)
	m.Jmp(recLoop)

	// Verify total matched bytes equals recent.s.ByteLen.
	m.Bind(recCheckEnd)
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r3, r10, r2)
	m.LoadU32(r0, r3, e.offStrByteLen)
	m.Op(aluCmp, r7, r0, true)
	m.Jcc(condNE, recentMiss)

	// Hit on joinRecent! Update recentGate.hits, seen, hits; store recent.s in Keep.
	m.Bind(recHit)
	m.LoadU32(r2, r9, e.offMemoRecentGate+e.offGateHits)
	m.OpImm(aluAdd, r2, 1, false)
	m.Store32(r9, e.offMemoRecentGate+e.offGateHits, r2)
	m.LoadU32(r2, r9, e.offMemoSeen)
	m.OpImm(aluAdd, r2, 1, false)
	m.Store32(r9, e.offMemoSeen, r2)
	m.LoadU32(r2, r9, e.offMemoHits)
	m.OpImm(aluAdd, r2, 1, false)
	m.Store32(r9, e.offMemoHits, r2)
	e.emitStoreKeepResult(r10)
	m.Jmp(e.finishReturn)

	// =========================================================================
	// Fast Path B: Parse all n parts (flat strings + int32s), check total <= 128
	// (or <= 120 for non-ASCII FlatUTF8String which needs 8 extra header bytes).
	// Registers across parse loop:
	//   r11 = i (0..n-1)
	//   r9  = totalBytes
	//   r10 = totalUnits
	//   r7  = flags (bit0: allASCII, bit1: lastEndsHigh, bit2: firstStartsLow,
	//                bit3: recentOK, bit4: prevHigh)
	// =========================================================================
	m.Bind(recentMiss)
	m.MovImm(r11, 0)
	m.MovImm(r9, 0)
	m.MovImm(r10, 0)
	m.MovImm(r7, uint64(flagASCII|flagRecentOK))
	// recentOK requires n <= 4.
	m.Load(r2, rS, e.offSsSaveN)
	m.OpImm(aluCmp, r2, 4, true)
	nOK4 := m.NewLabel()
	m.Jcc(condBE, nOK4)
	m.OpImm(aluAnd, r7, ^flagRecentOK, true)
	m.Bind(nOK4)

	parseLoop := m.NewLabel()
	parseDone := m.NewLabel()
	m.Bind(parseLoop)
	m.Load(r2, rS, e.offSsSaveN)
	m.Op(aluCmp, r11, r2, true)
	m.Jcc(condAE, parseDone)

	// Load GoArgs[i].Num (8-byte Value) into r3.
	m.MovRR(r0, r11)
	m.ShiftImm(shiftLeft, r0, 4, true)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Op(aluAdd, r0, r2, true)
	m.Load(r3, r0, e.offCtxGoArgs+e.offGoArgNum)

	parseNum := m.NewLabel()
	parseNext := m.NewLabel()
	// Check IsString: (r3 ^ stringBits) >> 32 == 0.
	m.MovRR(r4, r3)
	m.MovImm(r2, e.stringBits)
	m.Op(aluXor, r4, r2, true)
	m.MovRR(r2, r4)
	m.ShiftImm(shiftRight, r2, 32, true)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condNE, parseNum)

	// --- String part ---
	// r4 = sRef; deref to r3 = sPtr.
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r3, r4, r2)
	// Resolve data pointer into r5 (fast path for KindFlatASCIIString).
	pGotData := m.NewLabel()
	pSlowData := m.NewLabel()
	m.LoadU8(r0, r3, e.offStrKind)
	m.OpImm(aluCmp, r0, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condNE, pSlowData)
	m.Lea(r5, r3, heap.StringHdrSize)
	m.Jmp(pGotData)
	m.Bind(pSlowData)
	pDataBack := m.NewLabel()
	m.LeaLabel(r8, pDataBack)
	m.Jmp(e.strDataSub)
	m.Bind(pDataBack)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.bailConcat)
	m.Bind(pGotData)
	m.MovRR(r4, r5) // r4 = data ptr

	m.LoadU32(r5, r3, e.offStrByteLen) // r5 = byteLen
	m.OpImm(aluCmp, r5, int32(e.longJoinPart), true)
	m.Jcc(condAE, e.bailConcat)

	// Empty string parts contribute no bytes and do not affect surrogate/ASCII flags.
	strRecordPart := m.NewLabel()
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condE, strRecordPart)

	// Check surrogate join: prevHigh (bit4 of r7) && StrFlagStartsLow.
	m.LoadU16(r6, r3, e.offStrAux16)
	noSurr := m.NewLabel()
	m.OpImm(aluTest, r6, int32(heap.StrFlagStartsLow), false)
	m.Jcc(condE, noSurr)
	m.OpImm(aluTest, r7, 1<<4, true)
	m.Jcc(condNE, e.bailConcat)
	// If no non-empty bytes seen yet (totalBytes == 0), set flagStartsLow.
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condNE, noSurr)
	m.OpImm(aluOr, r7, flagStartsLow, true)
	m.Bind(noSurr)

	// Update prevHigh and lastEndsHigh from StrFlagEndsHigh.
	m.OpImm(aluAnd, r7, ^(flagEndsHigh | (1 << 4)), true)
	noEndH := m.NewLabel()
	m.OpImm(aluTest, r6, int32(heap.StrFlagEndsHigh), false)
	m.Jcc(condE, noEndH)
	m.OpImm(aluOr, r7, flagEndsHigh|(1<<4), true)
	m.Bind(noEndH)

	// Clear flagASCII if StrFlagASCII is not set.
	strIsASCII := m.NewLabel()
	m.OpImm(aluTest, r6, int32(heap.StrFlagASCII), false)
	m.Jcc(condNE, strIsASCII)
	m.OpImm(aluAnd, r7, ^flagASCII, true)
	m.Bind(strIsASCII)

	m.Bind(strRecordPart)
	// Clear flagRecentOK if StrFlagBuilding is set.
	m.LoadU16(r2, r3, e.offStrAux16)
	strNotBuild := m.NewLabel()
	m.OpImm(aluTest, r2, int32(heap.StrFlagBuilding), false)
	m.Jcc(condE, strNotBuild)
	m.OpImm(aluAnd, r7, ^flagRecentOK, true)
	m.Bind(strNotBuild)

	// Accumulate bytes & units and record partPtr[i], partLen[i].
	m.Op(aluAdd, r9, r5, true)
	m.LoadU32(r2, r3, e.offStrLength)
	m.Op(aluAdd, r10, r2, true)
	m.MovRR(r2, r11)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.Op(aluAdd, r2, rS, true)
	m.Store(r2, e.offSsPartPtr, r4)
	m.Store(r2, e.offSsPartLen, r5)
	m.Jmp(parseNext)

	// --- Number part (exact int32 only, not -0) ---
	m.Bind(parseNum)
	m.MovImm(r2, e.numberLimit)
	m.Op(aluCmp, r3, r2, true)
	m.Jcc(condAE, e.bailConcat)

	m.MovGPRToF(f0, r3)
	m.CvtFToI64Trunc(r4, f0)
	// Check int32 range: (r4 + 0x80000000) <= 0xffffffff unsigned.
	m.MovRR(r5, r4)
	m.MovImm(r2, 0x80000000)
	m.Op(aluAdd, r5, r2, true)
	m.MovImm(r2, 0xffffffff)
	m.Op(aluCmp, r5, r2, true)
	m.Jcc(condA, e.bailConcat)
	// Round-trip bit check (rejects -0, fractions, NaN, Inf).
	m.CvtI64ToF(f1, r4)
	m.MovFToGPR(r5, f1)
	m.Op(aluCmp, r3, r5, true)
	m.Jcc(condNE, e.bailConcat)

	// Format int32 into &ss.numBuf[i][16]. Preserve r7 across formatInt32Sub!
	m.Store(rS, e.offSsSaveFlags, r7)
	m.MovRR(r5, r11)
	m.ShiftImm(shiftLeft, r5, 4, true)
	m.Op(aluAdd, r5, rS, true)
	m.Lea(r5, r5, e.offSsNumBuf+16)
	fmtBack := m.NewLabel()
	m.LeaLabel(r8, fmtBack)
	m.Jmp(e.formatInt32Sub)
	m.Bind(fmtBack)
	// r4 = start ptr, r5 = digitLen.
	m.Load(r7, rS, e.offSsSaveFlags)
	m.OpImm(aluAnd, r7, ^(flagRecentOK | flagEndsHigh | (1 << 4)), true)
	m.Op(aluAdd, r9, r5, true)
	m.Op(aluAdd, r10, r5, true)
	m.MovRR(r2, r11)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.Op(aluAdd, r2, rS, true)
	m.Store(r2, e.offSsPartPtr, r4)
	m.Store(r2, e.offSsPartLen, r5)

	m.Bind(parseNext)
	m.OpImm(aluAdd, r11, 1, true)
	m.Jmp(parseLoop)

	// =========================================================================
	// Post-parse: empty result, >128B (or >120B UTF-8) bail, memo lookup/update,
	// pool alloc.
	// =========================================================================
	m.Bind(parseDone)
	// Empty string?
	notEmpty := m.NewLabel()
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condNE, notEmpty)
	m.Load(r3, rS, e.offSsEmptyStr)
	e.emitStoreKeepResult(r3)
	m.Jmp(e.finishReturn)

	m.Bind(notEmpty)
	// Clear internal prevHigh bit (bit4) and compute needed payload room:
	// ASCII uses StringHdrSize (16), UTF-8 uses FlatUTF8DataOffset (24, +8B).
	m.OpImm(aluAnd, r7, flagASCII|flagEndsHigh|flagStartsLow|flagRecentOK, true)
	m.MovRR(r2, r9)
	needReady := m.NewLabel()
	m.OpImm(aluTest, r7, flagASCII, false)
	m.Jcc(condNE, needReady)
	m.OpImm(aluAdd, r2, heap.FlatUTF8DataOffset-heap.StringHdrSize, true)
	m.Bind(needReady)
	m.OpImm(aluCmp, r2, int32(e.jitStrMaxRoom), true)
	m.Jcc(condA, e.bailConcat)

	// Encode pool size class (0..5) in bits 8..10:
	// cls = min((needBytes - 1) >> 4, 5) maps 1..16->0, 17..32->1, 33..48->2,
	// 49..64->3, 65..80->4, 81..128->5.
	m.OpImm(aluSub, r2, 1, true)
	m.ShiftImm(shiftRight, r2, 4, true)
	m.OpImm(aluCmp, r2, 5, true)
	clsOK := m.NewLabel()
	m.Jcc(condBE, clsOK)
	m.MovImm(r2, 5)
	m.Bind(clsOK)
	m.ShiftImm(shiftLeft, r2, flagClassShift, true)
	m.Op(aluOr, r7, r2, true)

	m.Store(rS, e.offSsSaveTotal, r9)
	m.Store(rS, e.offSsSaveUnits, r10)
	m.Store(rS, e.offSsSaveFlags, r7)

	// Check concatMemo (allocate if nil).
	m.Load(r2, rS, e.offSsRt)
	m.Load(r9, r2, e.offRtConcatMemo)
	memoReady := m.NewLabel()
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condNE, memoReady)
	e.emitCallRefillImm(e.jitStrRefillMemo)
	m.Load(r2, rS, e.offSsRt)
	m.Load(r9, r2, e.offRtConcatMemo)
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, e.bailConcat)
	m.Bind(memoReady)

	allocDirect := m.NewLabel()
	// If m.off != 0: decrement m.off and go straight to pool allocation.
	m.LoadU32(r2, r9, e.offMemoOff)
	memoOn := m.NewLabel()
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condE, memoOn)
	m.OpImm(aluSub, r2, 1, false)
	m.Store32(r9, e.offMemoOff, r2)
	m.Jmp(allocDirect)

	// Memo is active (m.off == 0). Update recentGate for the miss on Fast Path A.
	m.Bind(memoOn)
	m.LoadU32(r2, r9, e.offMemoRecentGate+e.offGateSkip)
	rgMiss := m.NewLabel()
	rgDone := m.NewLabel()
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condE, rgMiss)
	m.OpImm(aluSub, r2, 1, false)
	m.Store32(r9, e.offMemoRecentGate+e.offGateSkip, r2)
	m.Jmp(rgDone)
	m.Bind(rgMiss)
	m.LoadU32(r2, r9, e.offMemoRecentGate+e.offGateMisses)
	m.OpImm(aluAdd, r2, 1, false)
	m.OpImm(aluCmp, r2, int32(e.memoWindow), false)
	rgStoreMiss := m.NewLabel()
	m.Jcc(condNE, rgStoreMiss)
	// Window reached: if hits*7 < misses (1024), set skip = memoSkip.
	m.LoadU32(r3, r9, e.offMemoRecentGate+e.offGateHits)
	m.ImulImm(r3, r3, 7)
	m.Op(aluCmp, r3, r2, true)
	rgNoSkip := m.NewLabel()
	m.Jcc(condAE, rgNoSkip)
	m.MovImm(r3, e.memoSkip)
	m.Store32(r9, e.offMemoRecentGate+e.offGateSkip, r3)
	m.Bind(rgNoSkip)
	m.MovImm(r3, 0)
	m.Store32(r9, e.offMemoRecentGate+e.offGateHits, r3)
	m.Store32(r9, e.offMemoRecentGate+e.offGateMisses, r3)
	m.Jmp(rgDone)
	m.Bind(rgStoreMiss)
	m.Store32(r9, e.offMemoRecentGate+e.offGateMisses, r2)
	m.Bind(rgDone)

	// Only memoize joins <= 72 bytes (matching concatMemo's joinMemoized).
	m.Load(r2, rS, e.offSsSaveTotal)
	m.OpImm(aluCmp, r2, 72, true)
	m.Jcc(condA, allocDirect)

	// Assemble parts into ss.tmp[0..totalBytes).
	m.Lea(r4, rS, e.offSsTmp)
	m.MovImm(r11, 0)
	tmpLoop := m.NewLabel()
	tmpDone := m.NewLabel()
	m.Bind(tmpLoop)
	m.Load(r2, rS, e.offSsSaveN)
	m.Op(aluCmp, r11, r2, true)
	m.Jcc(condAE, tmpDone)
	m.MovRR(r2, r11)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.Op(aluAdd, r2, rS, true)
	m.Load(r5, r2, e.offSsPartPtr)
	m.Load(r6, r2, e.offSsPartLen)
	tmpCpBack := m.NewLabel()
	m.LeaLabel(r8, tmpCpBack)
	m.Jmp(e.copyBytesSub)
	m.Bind(tmpCpBack)
	m.OpImm(aluAdd, r11, 1, true)
	m.Jmp(tmpLoop)
	m.Bind(tmpDone)

	// Mark flagTmpReady | flagMemoActive in saveFlags.
	m.Load(r7, rS, e.offSsSaveFlags)
	m.OpImm(aluOr, r7, flagTmpReady|flagMemoActive, true)
	m.Store(rS, e.offSsSaveFlags, r7)

	// Hash ss.tmp[0..totalBytes) using memoHashSub.
	m.Lea(r4, rS, e.offSsTmp)
	m.Load(r5, rS, e.offSsSaveTotal)
	mhBack := m.NewLabel()
	m.LeaLabel(r8, mhBack)
	m.Jmp(e.memoHashSub)
	m.Bind(mhBack)
	m.OpImm(aluAnd, r0, int32(e.concatMemoSlots-1), true)
	m.Store(rS, e.offSsSaveSlot, r0)

	// Probe m.slots[slot] (uint32 String Ref) and increment m.seen.
	m.Load(r2, rS, e.offSsRt)
	m.Load(r9, r2, e.offRtConcatMemo)
	m.LoadU32(r2, r9, e.offMemoSeen)
	m.OpImm(aluAdd, r2, 1, false)
	m.Store32(r9, e.offMemoSeen, r2)

	m.MovRR(r2, r0)
	m.ShiftImm(shiftLeft, r2, 2, true)
	m.Op(aluAdd, r2, r9, true)
	m.LoadU32(r10, r2, e.offMemoSlots) // r10 = cand (String Ref)
	slotMiss := m.NewLabel()
	m.Op(aluTest, r10, r10, false)
	m.Jcc(condE, slotMiss)

	// Deref candRef -> r3 = candPtr.
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r3, r10, r2)

	// Check cand metadata: byte len, unit len, and StrFlagASCII|EndsHigh|StartsLow.
	m.LoadU32(r0, r3, e.offStrByteLen)
	m.Load(r4, rS, e.offSsSaveTotal)
	m.Op(aluCmp, r0, r4, true)
	m.Jcc(condNE, slotMiss)

	m.LoadU32(r0, r3, e.offStrLength)
	m.Load(r4, rS, e.offSsSaveUnits)
	m.Op(aluCmp, r0, r4, true)
	m.Jcc(condNE, slotMiss)

	m.Load(r7, rS, e.offSsSaveFlags)
	m.OpImm(aluAnd, r7, flagASCII|flagEndsHigh|flagStartsLow, false)
	m.LoadU16(r0, r3, e.offStrAux16)
	m.OpImm(aluAnd, r0, flagASCII|flagEndsHigh|flagStartsLow, false)
	m.Op(aluCmp, r0, r7, false)
	m.Jcc(condNE, slotMiss)

	// Resolve cand byte pointer into r5 (fast path for KindFlatASCIIString).
	slotGotData := m.NewLabel()
	slotSlowData := m.NewLabel()
	m.LoadU8(r0, r3, e.offStrKind)
	m.OpImm(aluCmp, r0, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condNE, slotSlowData)
	m.Lea(r5, r3, heap.StringHdrSize)
	m.Jmp(slotGotData)
	m.Bind(slotSlowData)
	slotDataBack := m.NewLabel()
	m.LeaLabel(r8, slotDataBack)
	m.Jmp(e.strDataSub)
	m.Bind(slotDataBack)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, slotMiss)
	m.Bind(slotGotData)

	// Compare bytes: cand bytes (r5) vs ss.tmp (r4).
	m.Lea(r4, rS, e.offSsTmp)
	m.Load(r6, rS, e.offSsSaveTotal)
	slotEqBack := m.NewLabel()
	m.LeaLabel(r8, slotEqBack)
	m.Jmp(e.eqBytesSub)
	m.Bind(slotEqBack)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condNE, slotMiss)

	// MEMO SLOT HIT! Increment m.hits, store cand in ctx.Keep, update m.recent, return!
	m.LoadU32(r2, r9, e.offMemoHits)
	m.OpImm(aluAdd, r2, 1, false)
	m.Store32(r9, e.offMemoHits, r2)
	e.emitStoreKeepResult(r10)
	updateRecentAndReturn := m.NewLabel()
	m.Jmp(updateRecentAndReturn)

	// Memo slot miss: check judgement threshold (m.seen >= concatMemoJudged).
	m.Bind(slotMiss)
	m.LoadU32(r2, r9, e.offMemoSeen)
	m.OpImm(aluCmp, r2, int32(e.concatMemoJudged), false)
	m.Jcc(condB, allocDirect)
	m.LoadU32(r3, r9, e.offMemoHits)
	m.MovRR(r4, r2)
	m.ShiftImm(shiftRight, r4, 3, false) // seen / 8
	m.Op(aluCmp, r3, r4, false)
	judgeKeep := m.NewLabel()
	m.Jcc(condAE, judgeKeep)
	// Too few hits: turn off memo via Go helper (clears slots + recent cleanly).
	e.emitCallRefillImm(e.jitStrDisableMemo)
	m.Jmp(allocDirect)
	m.Bind(judgeKeep)
	m.MovImm(r3, 0)
	m.Store32(r9, e.offMemoSeen, r3)
	m.Store32(r9, e.offMemoHits, r3)

	// =========================================================================
	// Allocate pooled flat String from ss.strPools[cls] and populate it.
	// =========================================================================
	m.Bind(allocDirect)
	m.Load(r7, rS, e.offSsSaveFlags)
	m.ShiftImm(shiftRight, r7, flagClassShift, true)
	m.OpImm(aluAnd, r7, 7, true) // r7 = cls (0..5)
	m.Lea(r2, rS, e.offSsStrPools)
	m.LoadIdx64(r9, r2, r7) // r9 = *abi.ObjectPool
	needRefill := m.NewLabel()
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, needRefill)
	m.Load(r10, r9, e.offPoolCount)
	poolHave := m.NewLabel()
	m.Op(aluTest, r10, r10, true)
	m.Jcc(condNE, poolHave)

	m.Bind(needRefill)
	m.OpImm(aluAdd, r7, int32(e.jitStrRefill0), true)
	e.emitCallRefill(r7)
	// Verify pool is now non-empty (else meter or failure -> bail).
	m.Load(r7, rS, e.offSsSaveFlags)
	m.ShiftImm(shiftRight, r7, flagClassShift, true)
	m.OpImm(aluAnd, r7, 7, true)
	m.Lea(r2, rS, e.offSsStrPools)
	m.LoadIdx64(r9, r2, r7)
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, e.bailConcat)
	m.Load(r10, r9, e.offPoolCount)
	m.Op(aluTest, r10, r10, true)
	m.Jcc(condE, e.bailConcat)

	m.Bind(poolHave)
	// Load outRef = pool.Refs[count-1] and deref -> r10 = outPtr.
	e.emitPeekPoolRef(r3, r9) // r3 = outRef
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r10, r3, r2) // r10 = outPtr

	// Compute payload destination: +StringHdrSize (16) for ASCII,
	// +FlatUTF8DataOffset (24) for UTF-8.
	m.Load(r7, rS, e.offSsSaveFlags)
	m.Lea(r4, r10, heap.StringHdrSize)
	dstReady := m.NewLabel()
	m.OpImm(aluTest, r7, flagASCII, false)
	m.Jcc(condNE, dstReady)
	m.Lea(r4, r10, heap.FlatUTF8DataOffset)
	m.Bind(dstReady)

	// Populate out's bytes: from ss.tmp if flagTmpReady, else directly from partPtr[0..n-1].
	copyFromParts := m.NewLabel()
	copyDone := m.NewLabel()
	m.OpImm(aluTest, r7, flagTmpReady, true)
	m.Jcc(condE, copyFromParts)
	m.Lea(r5, rS, e.offSsTmp)
	m.Load(r6, rS, e.offSsSaveTotal)
	cpTmpBack := m.NewLabel()
	m.LeaLabel(r8, cpTmpBack)
	m.Jmp(e.copyBytesSub)
	m.Bind(cpTmpBack)
	m.Jmp(copyDone)

	m.Bind(copyFromParts)
	m.MovImm(r11, 0)
	cpPartLoop := m.NewLabel()
	m.Bind(cpPartLoop)
	m.Load(r2, rS, e.offSsSaveN)
	m.Op(aluCmp, r11, r2, true)
	m.Jcc(condAE, copyDone)
	m.MovRR(r2, r11)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.Op(aluAdd, r2, rS, true)
	m.Load(r5, r2, e.offSsPartPtr)
	m.Load(r6, r2, e.offSsPartLen)
	cpPartBack := m.NewLabel()
	m.LeaLabel(r8, cpPartBack)
	m.Jmp(e.copyBytesSub)
	m.Bind(cpPartBack)
	m.OpImm(aluAdd, r11, 1, true)
	m.Jmp(cpPartLoop)

	m.Bind(copyDone)
	// Write StringHeader metadata on outPtr (r10): zero Go pointer writes,
	// and for FlatUTF8String Units16 is RefNull so no engine-heap barrier needed.
	m.Load(r7, rS, e.offSsSaveFlags)
	m.MovRR(r2, r7)
	m.OpImm(aluAnd, r2, flagASCII|flagEndsHigh|flagStartsLow, false)
	m.Store16(r10, e.offStrAux16, r2)
	m.MovImm(r2, 0)
	m.Store32(r10, e.offStrAux32, r2)
	m.Load(r2, rS, e.offSsSaveUnits)
	m.Store32(r10, e.offStrLength, r2)
	m.Load(r2, rS, e.offSsSaveTotal)
	m.Store32(r10, e.offStrByteLen, r2)
	outIsASCII := m.NewLabel()
	m.OpImm(aluTest, r7, flagASCII, false)
	m.Jcc(condNE, outIsASCII)
	m.MovImm(r2, uint64(heap.KindFlatUTF8String))
	m.Store8(r10, e.offStrKind, r2)
	m.StoreImm(r10, heap.StringHdrSize, 0) // Units16 = RefNull (+4B pad)
	m.Bind(outIsASCII)

	// Store outRef into ctx.KeepWord(st.Keep) first, then pop strPools[cls].
	e.emitStoreKeepResult(r3)
	e.emitPopPoolRef(r9)

	// If memo was active and still enabled (m.off == 0), store outRef into m.slots[slot]
	// and update m.recent.
	m.Load(r7, rS, e.offSsSaveFlags)
	m.OpImm(aluTest, r7, flagMemoActive, true)
	m.Jcc(condE, e.finishReturn)
	m.Load(r2, rS, e.offSsRt)
	m.Load(r9, r2, e.offRtConcatMemo)
	m.LoadU32(r2, r9, e.offMemoOff)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.finishReturn)

	// Store m.slots[saveSlot] = outRef (uint32, no Go write barrier).
	e.emitLoadKeepResultRef(r1)
	m.Load(r2, rS, e.offSsSaveSlot)
	m.ShiftImm(shiftLeft, r2, 2, true)
	m.Op(aluAdd, r2, r9, true)
	m.Store32(r2, e.offMemoSlots, r1)

	// Update m.recent if recentGate.skip == 0 && recentOK && allASCII.
	m.Bind(updateRecentAndReturn)
	m.Load(r7, rS, e.offSsSaveFlags)
	m.OpImm(aluAnd, r7, flagASCII|flagRecentOK, true)
	m.OpImm(aluCmp, r7, flagASCII|flagRecentOK, true)
	m.Jcc(condNE, e.finishReturn)
	m.Load(r2, rS, e.offSsRt)
	m.Load(r9, r2, e.offRtConcatMemo)
	m.LoadU32(r2, r9, e.offMemoOff)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.finishReturn)
	m.LoadU32(r2, r9, e.offMemoRecentGate+e.offGateSkip)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.finishReturn)

	// Copy GoArgs[0..n-1] String Refs -> m.recent.refs[0..n-1] and
	// partLen[0..n-1] -> m.recent.lens[0..n-1].
	m.Load(r3, rS, e.offSsSaveN)
	m.Store8(r9, e.offMemoRecent+e.offRecentN, r3)
	m.Load(r10, rS, e.offSsSaveCtx)
	m.MovImm(r11, 0)
	upRecLoop := m.NewLabel()
	upRecDone := m.NewLabel()
	m.Bind(upRecLoop)
	m.Op(aluCmp, r11, r3, true)
	m.Jcc(condAE, upRecDone)
	// Load GoArgs[i] String Ref (low 32 bits of GoArgs[i].Num).
	m.MovRR(r4, r11)
	m.ShiftImm(shiftLeft, r4, 4, true)
	m.Op(aluAdd, r4, r10, true)
	m.LoadU32(r5, r4, e.offCtxGoArgs+e.offGoArgNum)
	// Store into m.recent.refs[i] (4 bytes each).
	m.MovRR(r4, r11)
	m.ShiftImm(shiftLeft, r4, 2, true)
	m.Op(aluAdd, r4, r9, true)
	m.Store32(r4, e.offMemoRecent+e.offRecentRefs, r5)
	// Load partLen[i] and store into m.recent.lens[i].
	m.MovRR(r4, r11)
	m.ShiftImm(shiftLeft, r4, 3, true)
	m.Op(aluAdd, r4, rS, true)
	m.Load(r6, r4, e.offSsPartLen)
	m.MovRR(r4, r11)
	m.Op(aluAdd, r4, r9, true)
	m.Store8(r4, e.offMemoRecent+e.offRecentLens, r6)
	m.OpImm(aluAdd, r11, 1, true)
	m.Jmp(upRecLoop)
	m.Bind(upRecDone)

	// Store m.recent.s = outRef (uint32, no Go write barrier).
	e.emitLoadKeepResultRef(r1)
	m.Store32(r9, e.offMemoRecent+e.offRecentS, r1)
	m.Jmp(e.finishReturn)
}

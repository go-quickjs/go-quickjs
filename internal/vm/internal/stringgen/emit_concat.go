package stringgen

import "fmt"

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
	storePtrSlow     label
	copyBytesSub     label
	eqBytesSub       label
	formatInt32Sub   label
	memoHashSub      label
	finishReturn     label
	finishLeafReturn label

	// abi.Context offsets
	offCtxHost     int32
	offCtxGoArgs   int32
	offCtxStack    int32
	offCtxGoLast   int32
	offCtxGoState  int32
	offCtxGoStatus int32
	offCtxGoOp     int32
	offCtxGoKeep   int32
	offCtxMarking  int32

	// abi.GoCallState offsets
	offStOp     int32
	offStKeep   int32
	offStSetsPC int32

	// abi.ObjectPool offsets
	offPoolObjects int32
	offPoolCount   int32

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
	offJitEncStore   int32

	// jitStringScratch offsets
	offSsRt         int32
	offSsSlowConcat int32
	offSsSlowAdd    int32
	offSsSlowAppend int32
	offSsSlowJoin   int32
	offSsSlowIndex  int32
	offSsRefillStub int32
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

	// String / strTail / strPrefix offsets
	offStrS         int32
	offStrLeft      int32
	offStrAux       int32
	offStrLength    int32
	offStrASCII     int32
	offStrEndsHigh  int32
	offStrStartsLow int32
	offStrBuilding  int32
	offStrTailed    int32
	offStrRopes     int32
	offTailBuf      int32
	offPrefixBuf    int32

	// Object / arrayExt offsets
	offObjClass int32
	offObjFlags int32
	offObjExt   int32
	offExtElems int32

	// Value offsets
	offValNum int32
	offValRef int32

	// concatMemo / joinRecent / memoGate offsets
	offMemoSlots      int32
	offMemoRecent     int32
	offMemoRecentGate int32
	offMemoSeen       int32
	offMemoHits       int32
	offMemoOff        int32
	offRecentS        int32
	offRecentAddr     int32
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
	offPRecentPA      int32
	offPRecentPB      int32

	// Constants
	stringBits        uint64
	objectBits        uint64
	undefBits         uint64
	nullBits          uint64
	numberLimit       uint64
	classArray        uint64
	objHasSparse      uint64
	objHasExt         uint64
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
	strAppendRopes    uint64
	strTailLongest    uint64
	strPrefixMark     uint64
	strJITBuilderMark uint64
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
	jitStrRefillMemo  uint64
	jitStrDisableMemo uint64
	jitStrRefillPair  uint64
	sizeString        uint64
	sizePairRecent    uint64

	// RoutineSubstring's: the context's one-character strings, and the
	// methods in a call's op (abi.SubstringSlice, SubstringSubstr).
	offCtxCharStrings int32
	substringSlice    uint64
	substringSubstr   uint64
}

// Bit flags packed into jitStringScratch.saveFlags.
const (
	flagASCII      = 1 << 0
	flagStartsLow  = 1 << 1
	flagEndsHigh   = 1 << 2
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
	e.offCtxCharStrings = r.off("Context.CharStrings")
	e.substringSlice = r.konst("substringSlice")
	e.substringSubstr = r.konst("substringSubstr")

	e.offStOp = r.off("GoCallState.Op")
	e.offStKeep = r.off("GoCallState.Keep")
	e.offStSetsPC = r.off("GoCallState.SetsPC")

	e.offPoolObjects = r.off("ObjectPool.Objects")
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
	e.offJitEncStore = r.off("jitState.enc") + r.off("Encoding.StoreRef")

	e.offSsRt = r.off("jitStringScratch.rt")
	e.offSsSlowConcat = r.off("jitStringScratch.slowConcat")
	e.offSsSlowAdd = r.off("jitStringScratch.slowAdd")
	e.offSsSlowAppend = r.off("jitStringScratch.slowAppend")
	e.offSsSlowJoin = r.off("jitStringScratch.slowJoin")
	e.offSsSlowIndex = r.off("jitStringScratch.slowIndexOf")
	e.offSsRefillStub = r.off("jitStringScratch.refillStub")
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

	e.offStrS = r.off("String.s")
	e.offStrLeft = r.off("String.left")
	e.offStrAux = r.off("String.aux")
	e.offStrLength = r.off("String.length")
	e.offStrASCII = r.off("String.ascii")
	e.offStrEndsHigh = r.off("String.endsHigh")
	e.offStrStartsLow = r.off("String.startsLow")
	e.offStrBuilding = r.off("String.building")
	e.offStrTailed = r.off("String.tailed")
	e.offStrRopes = r.off("String.ropes")
	e.offTailBuf = r.off("strTail.buf")
	e.offPrefixBuf = r.off("strPrefix.buf")

	e.offObjClass = r.off("Object.class")
	e.offObjFlags = r.off("Object.flags")
	e.offObjExt = int32(r.konst("offObjExt"))
	e.offExtElems = r.off("arrayExt.elems")

	e.offValNum = r.off("Value.num")
	e.offValRef = r.off("Value.ref")

	e.offMemoSlots = r.off("concatMemo.slots")
	e.offMemoRecent = int32(r.konst("offMemoRecent"))
	e.offMemoRecentGate = int32(r.konst("offMemoRecentGate"))
	e.offMemoSeen = r.off("concatMemo.seen")
	e.offMemoHits = r.off("concatMemo.hits")
	e.offMemoOff = r.off("concatMemo.off")
	e.offRecentS = int32(r.konst("offRecentS"))
	e.offRecentAddr = int32(r.konst("offRecentAddr"))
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
	e.offPRecentPA = r.off("pairRecent.pa")
	e.offPRecentPB = r.off("pairRecent.pb")

	e.stringBits = r.konst("stringBits")
	e.objectBits = r.konst("objectBits")
	e.undefBits = r.konst("undefBits")
	e.nullBits = r.konst("nullBits")
	e.numberLimit = r.konst("numberLimit")
	e.classArray = r.konst("classArray")
	e.objHasSparse = r.konst("objHasSparse")
	e.objHasExt = r.konst("objHasExt")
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
	e.strAppendRopes = r.konst("strAppendRopes")
	e.strTailLongest = r.konst("strTailLongest")
	e.strPrefixMark = r.konst("strPrefixMark")
	e.strJITBuilderMark = r.konst("strJITBuilderMark")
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
	e.jitStrRefillMemo = r.konst("jitStrRefillMemo")
	e.jitStrDisableMemo = r.konst("jitStrDisableMemo")
	e.jitStrRefillPair = r.konst("jitStrRefillPair")
	e.sizeString = r.konst("sizeString")
	e.sizePairRecent = r.konst("sizePairRecent")

	if err := r.err(); err != nil {
		return nil, err
	}
	return e, nil
}

// emitStorePtr stores pointer valReg into *addrReg via StoreRef when the
// collector is marking. Preserves rS; clobbers r0..r11.
func (e *emitter) emitStorePtr(addrReg, valReg vreg) {
	m := e.m
	switch {
	case addrReg == r0 && valReg == r1:
	case addrReg == r1 && valReg == r0:
		m.MovRR(r2, r0)
		m.MovRR(r0, r1)
		m.MovRR(r1, r2)
	case valReg == r0:
		m.MovRR(r1, valReg)
		m.MovRR(r0, addrReg)
	default:
		m.MovRR(r0, addrReg)
		m.MovRR(r1, valReg)
	}
	done := m.NewLabel()
	slow := m.NewLabel()
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r2, r2, e.offCtxMarking)
	m.LoadU8(r2, r2, 0)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, slow)
	m.Store(r0, 0, r1)
	m.Jmp(done)
	m.Bind(slow)
	m.LeaLabel(r8, done)
	m.Jmp(e.storePtrSlow)
	m.Bind(done)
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

// emitStoreKeepResult writes Value{stringBits, strReg} into the call's keep
// cell, the frame's slot st.Keep past ctx.Stack (abi.Context.KeepAt).
// Preserves rS; clobbers r0..r11.
func (e *emitter) emitStoreKeepResult(strReg vreg) {
	m := e.m
	m.MovRR(r1, strReg)
	m.Load(r0, rS, e.offSsSaveSt)
	m.Load(r0, r0, e.offStKeep)
	m.ShiftImm(shiftLeft, r0, 4, true)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r2, r2, e.offCtxStack)
	m.Op(aluAdd, r0, r2, true)
	m.MovImm(r3, e.stringBits)
	m.Store(r0, e.offValNum, r3)
	m.Lea(r0, r0, e.offValRef)
	e.emitStorePtr(r0, r1)
}

// emitLoadKeepResult reloads *String from the call's keep cell's pointer
// word (emitStoreKeepResult) into dst. Clobbers r2.
func (e *emitter) emitLoadKeepResult(dst vreg) {
	m := e.m
	m.Load(dst, rS, e.offSsSaveSt)
	m.Load(dst, dst, e.offStKeep)
	m.ShiftImm(shiftLeft, dst, 4, true)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r2, r2, e.offCtxStack)
	m.Op(aluAdd, dst, r2, true)
	m.Load(dst, dst, e.offValRef)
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
	e.storePtrSlow = m.NewLabel()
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

	// storePtrSlow: r0=slot, r1=val, r8=retAddr, rS=ss -> jump to r.jit.enc.StoreRef.
	m.Bind(e.storePtrSlow)
	m.Load(r2, r0, 0)
	m.Op(aluCmp, r2, r1, true)
	skipWB := m.NewLabel()
	m.Jcc(condE, skipWB)
	m.Load(r2, rS, e.offSsRt)
	m.Load(r2, r2, e.offRtJIT)
	m.Load(r2, r2, e.offJitEncStore)
	m.JmpReg(r2)
	m.Bind(skipWB)
	m.JmpReg(r8)

	// finishReturn: rS=ss, result already stored in ctx.KeepAt(st.Keep).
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

	// finishLeafReturn: rS=ss, string result already stored in ctx.KeepAt(st.Keep).
	// Returns stringBits in r8 (R11 on amd64, R16 on arm64) per jitLeafFast ABI.
	m.Bind(e.finishLeafReturn)
	m.Load(r3, rS, e.offSsRt)
	m.Load(r3, r3, e.offRtJIT)
	m.Load(r4, r3, e.offJitStrNative)
	m.OpImm(aluAdd, r4, 1, true)
	m.Store(r3, e.offJitStrNative, r4)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.StoreImm(r2, e.offCtxGoStatus, 0)
	m.MovImm(r8, e.stringBits)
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
	m.Bind(eqLoop8)
	m.OpImm(aluCmp, r6, 8, true)
	m.Jcc(condB, eqTail)
	m.Load(r2, r4, 0)
	m.Load(r3, r5, 0)
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condNE, eqMiss)
	m.OpImm(aluAdd, r4, 8, true)
	m.OpImm(aluAdd, r5, 8, true)
	m.OpImm(aluSub, r6, 8, true)
	m.Jmp(eqLoop8)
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
	m.Load(r10, r9, e.offMemoRecent+e.offRecentS) // r10 = recent.s (*String)
	m.Op(aluTest, r10, r10, true)
	m.Jcc(condE, recentMiss)
	m.LoadU8(r3, r9, e.offMemoRecent+e.offRecentN)
	m.Op(aluCmp, r3, r4, true) // recent.n == n?
	m.Jcc(condNE, recentMiss)

	// Loop i = 0..n-1 comparing GoArgs[i] against recent.addr[i], recent.lens[i],
	// and bytes in recent.s.s[at:at+wantLen].
	// r9 = *concatMemo, r10 = recent.s, r11 = i, r7 = at (byte offset in recent.s).
	m.MovImm(r11, 0)
	m.MovImm(r7, 0)
	recLoop := m.NewLabel()
	recHit := m.NewLabel()
	m.Bind(recLoop)
	m.Load(r2, rS, e.offSsSaveN)
	m.Op(aluCmp, r11, r2, true)
	m.Jcc(condAE, recHit)

	// Load GoArgs[i]: offset = offCtxGoArgs + i*16.
	m.MovRR(r3, r11)
	m.ShiftImm(shiftLeft, r3, 4, true)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Op(aluAdd, r3, r2, true)
	m.Load(r2, r3, e.offCtxGoArgs+e.offValNum)
	m.MovImm(r0, e.stringBits)
	m.Op(aluCmp, r2, r0, true)
	m.Jcc(condNE, recentMiss)
	m.Load(r3, r3, e.offCtxGoArgs+e.offValRef) // r3 = *String
	// Must be flat, ASCII, non-building.
	m.LoadU8(r2, r3, e.offStrASCII)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condE, recentMiss)
	m.Load(r2, r3, e.offStrLeft)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condNE, recentMiss)
	m.LoadU8(r2, r3, e.offStrBuilding)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, recentMiss)

	// Compare length with recent.lens[i] and data ptr with recent.addr[i].
	m.Lea(r2, r9, e.offMemoRecent+e.offRecentLens)
	m.LoadIdx8(r6, r2, r11) // r6 = wantLen
	m.Load(r2, r3, e.offStrS+8)
	m.Op(aluCmp, r2, r6, true)
	m.Jcc(condNE, recentMiss)

	m.Lea(r2, r9, e.offMemoRecent+e.offRecentAddr)
	m.LoadIdx64(r0, r2, r11) // r0 = wantAddr
	m.Load(r5, r3, e.offStrS)
	m.Op(aluCmp, r5, r0, true)
	m.Jcc(condNE, recentMiss)

	// Compare bytes: r4 = recent.s.s.data + at, r5 = s.s.data, r6 = wantLen.
	m.Load(r4, r10, e.offStrS)
	m.Op(aluAdd, r4, r7, true)
	m.Op(aluAdd, r7, r6, true) // advance at += wantLen
	recEqBack := m.NewLabel()
	m.LeaLabel(r8, recEqBack)
	m.Jmp(e.eqBytesSub)
	m.Bind(recEqBack)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condNE, recentMiss)

	m.OpImm(aluAdd, r11, 1, true)
	m.Jmp(recLoop)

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
	// Fast Path B: Parse all n parts (flat strings + int32s), check total <= 128.
	// Registers across parse loop:
	//   r11 = i (0..n-1)
	//   r9  = totalBytes
	//   r10 = totalUnits
	//   r7  = flags (bit0: allASCII, bit1: firstStartsLow, bit2: lastEndsHigh,
	//                bit3: recentOK, bit4: prevHigh)
	// =========================================================================
	m.Bind(recentMiss)
	m.MovImm(r11, 0)
	m.MovImm(r9, 0)
	m.MovImm(r10, 0)
	m.MovImm(r7, flagASCII|flagRecentOK)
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

	// Load GoArgs[i].Num into r3.
	m.MovRR(r0, r11)
	m.ShiftImm(shiftLeft, r0, 4, true)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Op(aluAdd, r0, r2, true)
	m.Load(r3, r0, e.offCtxGoArgs+e.offValNum)

	parseNum := m.NewLabel()
	parseNext := m.NewLabel()
	m.MovImm(r2, e.stringBits)
	m.Op(aluCmp, r3, r2, true)
	m.Jcc(condNE, parseNum)

	// --- String part ---
	m.Load(r3, r0, e.offCtxGoArgs+e.offValRef) // r3 = *String
	m.Load(r2, r3, e.offStrLeft)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condNE, e.bailConcat)
	m.Load(r5, r3, e.offStrS+8) // r5 = len(s.s)
	m.OpImm(aluCmp, r5, int32(e.longJoinPart), true)
	m.Jcc(condAE, e.bailConcat)

	// Empty string parts contribute no bytes and do not affect surrogate/ASCII flags.
	strRecordPart := m.NewLabel()
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condE, strRecordPart)

	// Check surrogate join: prevHigh (bit4 of r7) && s.startsLow.
	m.LoadU8(r2, r3, e.offStrStartsLow)
	noSurr := m.NewLabel()
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condE, noSurr)
	m.OpImm(aluTest, r7, 1<<4, true)
	m.Jcc(condNE, e.bailConcat)
	// If no non-empty bytes seen yet (totalBytes == 0), set flagStartsLow.
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condNE, noSurr)
	m.OpImm(aluOr, r7, flagStartsLow, true)
	m.Bind(noSurr)

	// Update prevHigh and lastEndsHigh from s.endsHigh.
	m.OpImm(aluAnd, r7, ^(flagEndsHigh | (1 << 4)), true)
	m.LoadU8(r2, r3, e.offStrEndsHigh)
	noEndH := m.NewLabel()
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condE, noEndH)
	m.OpImm(aluOr, r7, flagEndsHigh|(1<<4), true)
	m.Bind(noEndH)

	// Clear flagASCII if !s.ascii.
	m.LoadU8(r2, r3, e.offStrASCII)
	strIsASCII := m.NewLabel()
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, strIsASCII)
	m.OpImm(aluAnd, r7, ^flagASCII, true)
	m.Bind(strIsASCII)

	m.Bind(strRecordPart)
	// Clear flagRecentOK if s.building.
	m.LoadU8(r2, r3, e.offStrBuilding)
	strNotBuild := m.NewLabel()
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condE, strNotBuild)
	m.OpImm(aluAnd, r7, ^flagRecentOK, true)
	m.Bind(strNotBuild)

	// Accumulate bytes & units and record partPtr[i], partLen[i].
	m.Op(aluAdd, r9, r5, true)
	m.Load(r2, r3, e.offStrLength)
	m.Op(aluAdd, r10, r2, true)
	m.Load(r4, r3, e.offStrS) // data ptr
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
	// Post-parse: empty result, >128B bail, memo lookup/update, pool alloc.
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
	m.OpImm(aluCmp, r9, int32(e.jitStrMaxRoom), true)
	m.Jcc(condA, e.bailConcat)

	// Clear internal prevHigh bit (bit4) and encode pool size class (0..5) in bits 8..10:
	// cls = min((totalBytes - 1) >> 4, 5) maps 1..16->0, 17..32->1, 33..48->2,
	// 49..64->3, 65..80->4, 81..128->5 (matching newStringBytes size classes).
	m.OpImm(aluAnd, r7, flagASCII|flagStartsLow|flagEndsHigh|flagRecentOK, true)
	m.MovRR(r2, r9)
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

	// Probe m.slots[slot] and increment m.seen.
	m.Load(r2, rS, e.offSsRt)
	m.Load(r9, r2, e.offRtConcatMemo)
	m.LoadU32(r2, r9, e.offMemoSeen)
	m.OpImm(aluAdd, r2, 1, false)
	m.Store32(r9, e.offMemoSeen, r2)

	m.Lea(r2, r9, e.offMemoSlots)
	m.LoadIdx64(r10, r2, r0) // r10 = cand (*String)
	slotMiss := m.NewLabel()
	m.Op(aluTest, r10, r10, true)
	m.Jcc(condE, slotMiss)

	// Check cand metadata: byte len, unit len, ascii, startsLow, endsHigh.
	m.Load(r2, r10, e.offStrS+8)
	m.Load(r3, rS, e.offSsSaveTotal)
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condNE, slotMiss)

	m.Load(r2, r10, e.offStrLength)
	m.Load(r3, rS, e.offSsSaveUnits)
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condNE, slotMiss)

	m.Load(r7, rS, e.offSsSaveFlags)
	m.LoadU8(r2, r10, e.offStrASCII)
	m.MovRR(r3, r7)
	m.OpImm(aluAnd, r3, 1, false)
	m.Op(aluCmp, r2, r3, false)
	m.Jcc(condNE, slotMiss)

	m.LoadU8(r2, r10, e.offStrStartsLow)
	m.MovRR(r3, r7)
	m.ShiftImm(shiftRight, r3, 1, false)
	m.OpImm(aluAnd, r3, 1, false)
	m.Op(aluCmp, r2, r3, false)
	m.Jcc(condNE, slotMiss)

	m.LoadU8(r2, r10, e.offStrEndsHigh)
	m.MovRR(r3, r7)
	m.ShiftImm(shiftRight, r3, 2, false)
	m.OpImm(aluAnd, r3, 1, false)
	m.Op(aluCmp, r2, r3, false)
	m.Jcc(condNE, slotMiss)

	// Compare bytes: cand.s.data vs ss.tmp.
	m.Load(r4, r10, e.offStrS)
	m.Lea(r5, rS, e.offSsTmp)
	m.Load(r6, rS, e.offSsSaveTotal)
	slotEqBack := m.NewLabel()
	m.LeaLabel(r8, slotEqBack)
	m.Jmp(e.eqBytesSub)
	m.Bind(slotEqBack)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condNE, slotMiss)

	// MEMO SLOT HIT! Increment m.hits, root cand in ctx.Keep, update m.recent, return!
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
	retryPool := m.NewLabel()
	m.Bind(retryPool)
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
	// Load out = pool.Objects[count-1] while keeping pool.Objects[count-1]
	// rooted until we finish populating out and store it into ctx.Keep.
	m.OpImm(aluSub, r10, 1, true)
	m.Lea(r2, r9, e.offPoolObjects)
	m.LoadIdx64(r10, r2, r10) // r10 = out (*String)

	// Populate out's bytes: from ss.tmp if flagTmpReady, else directly from partPtr[0..n-1].
	m.Load(r4, r10, e.offStrS) // r4 = &out.b[0]
	m.Load(r7, rS, e.offSsSaveFlags)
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
	// Write scalar metadata on out (zero pointer writes on out!).
	m.Load(r2, rS, e.offSsSaveTotal)
	m.Store(r10, e.offStrS+8, r2)
	m.Load(r2, rS, e.offSsSaveUnits)
	m.Store(r10, e.offStrLength, r2)
	m.Load(r7, rS, e.offSsSaveFlags)
	m.MovRR(r2, r7)
	m.OpImm(aluAnd, r2, 1, false)
	m.Store8(r10, e.offStrASCII, r2)
	m.MovRR(r2, r7)
	m.ShiftImm(shiftRight, r2, 1, false)
	m.OpImm(aluAnd, r2, 1, false)
	m.Store8(r10, e.offStrStartsLow, r2)
	m.MovRR(r2, r7)
	m.ShiftImm(shiftRight, r2, 2, false)
	m.OpImm(aluAnd, r2, 1, false)
	m.Store8(r10, e.offStrEndsHigh, r2)

	// Root out in ctx.KeepAt(st.Keep) first, then decrement pool.Count and clear
	// pool.Objects[idx] = nil via storeRef.
	e.emitStoreKeepResult(r10)

	m.Load(r7, rS, e.offSsSaveFlags)
	m.ShiftImm(shiftRight, r7, flagClassShift, true)
	m.OpImm(aluAnd, r7, 7, true)
	m.Lea(r2, rS, e.offSsStrPools)
	m.LoadIdx64(r9, r2, r7) // r9 = pool
	m.Load(r2, r9, e.offPoolCount)
	m.OpImm(aluSub, r2, 1, true)
	m.Store(r9, e.offPoolCount, r2)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.Op(aluAdd, r2, r9, true)
	m.Lea(r0, r2, e.offPoolObjects)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)

	// If memo was active and still enabled (m.off == 0), store out into m.slots[slot]
	// and update m.recent.
	m.Load(r7, rS, e.offSsSaveFlags)
	m.OpImm(aluTest, r7, flagMemoActive, true)
	m.Jcc(condE, e.finishReturn)
	m.Load(r2, rS, e.offSsRt)
	m.Load(r9, r2, e.offRtConcatMemo)
	m.LoadU32(r2, r9, e.offMemoOff)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.finishReturn)

	// Store m.slots[saveSlot] = out via storeRef.
	m.Load(r2, rS, e.offSsSaveSlot)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.Op(aluAdd, r2, r9, true)
	m.Lea(r0, r2, e.offMemoSlots)
	e.emitLoadKeepResult(r1)
	e.emitStorePtr(r0, r1)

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

	// Copy partPtr[0..n-1] -> m.recent.addr[0..n-1] and partLen[0..n-1] -> m.recent.lens[0..n-1].
	m.Load(r3, rS, e.offSsSaveN)
	m.Store8(r9, e.offMemoRecent+e.offRecentN, r3)
	m.MovImm(r11, 0)
	upRecLoop := m.NewLabel()
	upRecDone := m.NewLabel()
	m.Bind(upRecLoop)
	m.Op(aluCmp, r11, r3, true)
	m.Jcc(condAE, upRecDone)
	m.MovRR(r2, r11)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.MovRR(r4, r2)
	m.Op(aluAdd, r4, rS, true)
	m.Load(r5, r4, e.offSsPartPtr)
	m.Load(r6, r4, e.offSsPartLen)
	m.MovRR(r4, r2)
	m.Op(aluAdd, r4, r9, true)
	m.Store(r4, e.offMemoRecent+e.offRecentAddr, r5)
	m.MovRR(r4, r11)
	m.Op(aluAdd, r4, r9, true)
	m.Store8(r4, e.offMemoRecent+e.offRecentLens, r6)
	m.OpImm(aluAdd, r11, 1, true)
	m.Jmp(upRecLoop)
	m.Bind(upRecDone)

	// Store m.recent.s = out via storeRef.
	m.Lea(r0, r9, e.offMemoRecent+e.offRecentS)
	e.emitLoadKeepResult(r1)
	e.emitStorePtr(r0, r1)
	m.Jmp(e.finishReturn)
}

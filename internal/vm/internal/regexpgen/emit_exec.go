package regexpgen

import "math"

// Bit flags stored in jitRegExpScratch.saveFlag.
const (
	flagTest       = 1 << 0 // RegExp.prototype.test (vs exec)
	flagUnused     = 1 << 1 // st.Unused != 0 (RMarkDead: dummy array / truthy string on hit)
	flagWide       = 1 << 2 // subject is UTF-16 (subj.ascii == 0)
	flagReuse      = 1 << 3 // RMarkReuse entry hit
	flagStateful   = 1 << 4 // global or sticky flag set on pattern
	flagHasInt     = 1 << 5 // r.abort or r.ctxDone not nil
	flagReplaceAll = 1 << 6 // String.prototype.replaceAll (requires FlagGlobal)
	flagStopped    = 1 << 7 // a global loop found the runtime stopped (emitStopped)
)

const (
	rxPieceText   = 0
	rxPieceGroup  = 1
	rxPieceBefore = 2
	rxPieceAfter  = 3
	rxPieceNamed  = 4
)

type emitter struct {
	m masm
	r *reader

	// Shared internal subroutines and exit labels:
	bailEarly          label    // fallback to jitLeafFast before rRX switched
	bail               label    // fallback to jitLeafFast after rRX switched
	stopTo             label    // where a stop a tick finds goes: bail, or a global loop's emitStopped
	cold               []func() // code laid after every routine (emitCold), off the paths matches take
	laysCold           bool     // emitCold is laying e.cold: loop heads are not aligned
	returnMiss         label    // write miss result + optional literal pool return + jump back
	returnHit          label    // write hit result (r8 = value, result already in Keep) + Give + jump back
	giveAndReturn      label    // optional literal pool return (st.Give) then jump back (r8 = value)
	rememberObjSlow    label    // out-of-line StickyImmix object barrier trampoline caller
	elemBarrierSlow    label    // out-of-line StickyImmix element barrier trampoline caller
	strBytesPtrSub     label    // shared string bytes pointer resolver (r0=strRef -> r0=bytesPtr, r1=strPtr)
	strUnits16PtrSub   label    // shared string cached Units16 pointer resolver (r0=strRef -> r0=units16Ptr, r1=strPtr)
	allocStrSub        label    // shared pooled/refill flat string allocator (r0=needRoom -> r0=strRef)
	scanLitSub         label    // shared ASCII literal search
	scanLitWideSub     label    // shared UTF-16 ASCII-literal search
	scanLitUnitsSub    label    // shared UTF-16 []uint16 literal search
	scanFoldSub        label    // shared ASCII fold-literal search
	scanFoldWideSub    label    // shared UTF-16 ASCII fold-literal search
	copyBytesSub       label    // shared byte copy (r0=dst, r1=src, r2=n, r8=ret)
	utf16UnitToByteSub label    // shared UTF-16 unit -> WTF-8 byte converter
	countUTF16UnitsSub label    // shared WTF-8 byte slice -> UTF-16 unit counter
	checkSegUTF16Sub   label    // shared UTF-16 replace segment validator & meta accumulator
	fillArrAndReturn   label    // shared match/split result Array builder from spansPtr[0..2*K)
	execFromMatch      label    // shared non-global match -> exec entry after prologue guards
	returnEmptyArr     label    // shared empty Array return for split limit==0 / empty-string match
	afterNativeA       label    // return point from ASCII pattern native code

	// Cached layout offsets and constants:
	offCtxGoArgs       int32
	offCtxStack        int32
	offCtxHost         int32
	offCtxLocals       int32
	offCtxStatus       int32
	offCtxCageBase     int32
	offCtxRememberObj  int32
	offCtxElemBarrier  int32
	offStKeep          int32
	offStOp            int32
	offStUnused        int32
	offStReuse         int32
	offStInline        int32
	offStGive          int32
	offStLeafForm      int32
	offFormSite        int32
	offFormNone        int32
	offRTMeter         int32
	offRTJIT           int32
	offRTRealm         int32
	offRTAbort         int32
	offRTCtxDone       int32
	offRTStopped       int32
	offRTIntCtr        int32
	offRTDebug         int32
	offRTGoWork        int32
	offRTRxStop        int32
	offJITRx           int32
	offJITRxNative     int32
	offJITEncLeaf      int32
	offRealmRx         int32
	offRealmProtoR     int32
	offRealmProtoCtor  int32
	offRealmProtoA     int32
	offRealmProtoS     int32
	offRealmML         int32
	offRealmLegInv     int32
	offRealmLegIn      int32
	offRealmLegSub     int32
	offRealmLegBuf     int32
	offRealmLegWh      int32
	offRealmLegN       int32
	offRxRealmPool     int32
	offRxRealmArrPool  int32
	offRxRealmGrpPool  int32
	offRxRealmInit     int32
	offRxRealmInitID   int32
	offRxRealmProtoShp int32
	offRxRealmProtoPtr int32
	offRxRealmProtoSID int32
	offRxRealmDum      int32
	offRxRealmRTbl     int32
	offHdrKind         int32
	offHdrFlags        int32
	offHdrAux16        int32
	offHdrAux32        int32
	offObjHdrVals      int32
	offArrHdrElems     int32
	offArrHdrLen       int32
	offExoticExtern    int32
	offExternData      int32
	offRdRe            int32
	offRdInlineRe      int32
	offRdRealm         int32
	offAnnexR          int32
	offAnnexGrp        int32
	offGLRawNames      int32
	offGLGroups        int32
	offGLShape         int32
	offShapeProto      int32
	offShapePrist      int32
	offShapeRecID      int32
	offStrHdrLength    int32
	offStrHdrByteLen   int32
	offConsLeft        int32
	offExternDataPtr   int32
	offExternUnits16   int32
	offSliceParent     int32
	offSliceUnits16    int32
	offSliceByteOff    int32
	offSliceUnitOff    int32
	offPoolRefs        int32
	offPoolCount       int32
	offPoolSize        int32
	offPoolProtoRef    int32
	offPoolListed      int32
	offRTblEntries     int32
	offRTblClean       int32
	offREntSite        int32
	offREntN           int32
	offREntArr         int32
	offREntHeld        int32
	offREntCell        int32
	offSiteL           int32
	offSiteS           int32
	offSiteStrs        int32
	offSiteSlot        int32
	offCellValid       int32

	// NativeCtx offsets (relative to rRX, since ctx is at offset 0):
	offNCSubj    int32
	offNCEnd     int32
	offNCCaps    int32
	offNCCtrs    int32
	offNCMarks   int32
	offNCStkBase int32
	offNCStkLim  int32
	offNCTop     int32
	offNCCur     int32
	offNCLeft    int32
	offNCResume  int32
	offNCStatus  int32
	offNCSticky  int32
	offNCLitAt   int32
	offNCRetAddr int32

	// jitRegExpScratch offsets:
	offRxCounters    int32
	offRxMarks       int32
	offRxCurCaps     int32
	offRxLastCaps    int32
	offRxStack       int32
	offRxSpans       int32
	offRxPieces      int32
	offRxRT          int32
	offRxCageBase    int32
	offRxHeapBump    int32
	offRxCharStrs    int32
	offRxShapeTable  int32
	offRxLeafFast    int32
	offRxEmptyStr    int32
	offRxRefill      int32
	offRxAnnexType   int32
	offRxSaveCtx     int32
	offRxSaveSt      int32
	offRxSaveBack    int32
	offRxSaveRec     int32
	offRxSaveRd      int32
	offRxSaveVals    int32
	offRxSaveSubj    int32
	offRxSaveFast    int32
	offRxSaveArr     int32
	offRxSaveCaps    int32
	offRxSaveN       int32
	offRxSaveFlag    int32
	offRxSaveStt     int32
	offRxSaveIdx     int32
	offRxSaveStrs    int32
	offRxSaveWh      int32
	offRxSaveTv      int32
	offRxSaveOut     int32
	offRxSaveArrObj  int32
	offRxSaveStrsObj int32
	offRxSaveGrpObj  int32
	offRxSaveGL      int32
	offRxSaveGrp     int32
	offRxSaveCnt     int32
	offRxSaveWid     int32
	offRxSavePcs     int32
	offRxSaveOutLen  int32
	offRxSaveRunAt   int32
	offRxSavePos     int32
	offRxSaveLimit   int32
	offRxSaveP       int32
	offRxSaveHasLast int32
	offRxSaveNeed    int32
	offRxCurUnit     int32
	offRxCurByte     int32
	offRxSliceLo     int32
	offRxSliceHi     int32
	offRxOutUnits    int32
	offRxOutMeta     int32
	offRxSpansPtr    int32
	offRxSpansCap    int32
	offRxPollLeft    int32
	offRxPollRegs    int32

	// jitRxPiece offsets:
	sizeRxPiece  int32
	offPieceKind int32
	offPieceLo   int32
	offPieceHi   int32

	// NativeFast offsets:
	offFastFlags    int32
	offFastGrpCnt   int32
	offFastKind     int32
	offFastHasNamed int32
	offFastHasReq   int32
	offFastAnchored int32
	offFastTrimTail int32
	offFastTrimMin  int32
	offFastLitPtr   int32
	offFastLitLen   int32
	offFastLitRare  int32
	offFastClsASCII int32
	offFastReqPtr   int32
	offFastReqLen   int32
	offFastReqRare  int32
	offFastReqMin   int32
	offFastClsBits  int32
	offFastTrimBits int32
	offFastASCIIC   int32
	offFastWideC    int32
	offFastASCIIMP  int32
	offFastWideMP   int32
	offFastCounters int32
	offFastEmptyChk int32

	// Sizes & constants:
	sizePool           int32
	sizeREnt           int32
	poolCapacity       int32
	heapColorMask      int32
	heapFlagLogged     int32
	heapFlagCarded     int32
	heapKindFlatASCII  int32
	heapKindFlatUTF8   int32
	heapKindConsString int32
	heapKindThinString int32
	classRegExp        int32
	heapKindExternStr  int32
	heapKindSliceStr   int32
	heapFlatASCIIHdr0  uint64
	heapMaxImmixObj    int32
	heapStringHdrSize  int32
	heapFlatUTF8Off    int32
	heapRawArrayHdr    int32
	heapValArrayHdr    int32
	strFlagASCII       int32
	strFlagEndsHigh    int32
	strFlagStartsLow   int32
	objectBits         uint64
	stringBits         uint64
	nullBits           uint64
	undefBits          uint64
	trueBits           uint64
	falseBits          uint64
	numberLimit        uint64
	maxStrLen          uint64
	fastOffset         int32
	annexOffset        int32
	nativePoll         uint64
	nativeFailed       int32
	nativeMatched      int32
	nativeLit          int32
	kindCode           int32
	kindLitASCII       int32
	kindClassA         int32
	kindFoldA          int32
	kindLitNonA        int32
	flagGlobal         int32
	flagSticky         int32
	flagUnicode        int32
	flagHasIdx         int32
	capMax             int32
	poolMax            int32
	stackLen           int32
	spansMax           int32
	spansShrink        int32
	piecesMax          int32
	refillStrExact     int32
	arrPoolMax         int32
	refillArr0         int32
	refillPrepReplace  int32
	refillPrepMatch    int32
	refillPrepSubj     int32
	refillPrepTv       int32
	refillGrowSpans    int32
	refillGrowReplace  int32
	refillShrinkSpans  int32
	refillListPool     int32
	refillMatchAlloc   int32
	refillEmptyArr     int32
	refillGroupsLayout int32
	refillGrpAlloc     int32
	refillUTF16Slice   int32
	refillPoll         int32
	refillTick         int32
	groupsPoolMax      int32
	refillGrp0         int32
	goOpArgcShift      int32
	matchBlockMax      int32
	reuseTableLen      int32
}

func newEmitter(arch string, l *Layout) (*emitter, error) {
	m := newMasm(arch)
	r := newReader(l)
	e := &emitter{m: m, r: r}

	e.offCtxGoArgs = int32(r.konst("offContextGoArgs"))
	e.offCtxStack = int32(r.konst("offContextStack"))
	e.offCtxHost = int32(r.konst("offContextHost"))
	e.offCtxLocals = int32(r.konst("offContextLocals"))
	e.offCtxStatus = int32(r.konst("offContextStatus"))
	e.offCtxCageBase = r.off("Context.CageBase")
	e.offCtxRememberObj = r.off("Context.RememberObj")
	e.offCtxElemBarrier = r.off("Context.ElemBarrier")

	e.offStKeep = r.off("GoCallState.Keep")
	e.offStOp = r.off("GoCallState.Op")
	e.offStUnused = r.off("GoCallState.Unused")
	e.offStReuse = r.off("GoCallState.Reuse")
	e.offStInline = r.off("GoCallState.Inline")
	e.offStGive = r.off("GoCallState.Give")
	e.offStLeafForm = r.off("GoCallState.LeafForm")
	e.offFormSite = r.off("jitLeafForm.reuseSite")
	e.offFormNone = r.off("jitLeafForm.reuseNone")

	e.offRTMeter = r.off("Runtime.meter")
	e.offRTJIT = r.off("Runtime.jit")
	e.offRTRealm = r.off("Runtime.Realm")
	e.offRTAbort = r.off("Runtime.abort")
	e.offRTCtxDone = r.off("Runtime.ctxDone")
	e.offRTStopped = r.off("Runtime.stopped")
	e.offRTIntCtr = r.off("Runtime.interruptCounter")
	e.offRTDebug = r.off("Runtime.debug")
	e.offRTGoWork = r.off("Runtime.jitTest") + r.off("jitTestConfig.goCallWork")
	e.offRTRxStop = r.off("Runtime.jitTest") + r.off("jitTestConfig.rxStop")

	e.offJITRx = r.off("jitState.rx")
	e.offJITRxNative = r.off("jitState.rxNative")
	e.offJITEncLeaf = r.off("jitState.enc") + r.off("Encoding.LeafFast")

	e.offRealmRx = r.off("Realm.rx")
	e.offRealmProtoR = r.off("Realm.proto") + r.off("intrinsics.regexp")
	e.offRealmProtoCtor = r.off("Realm.proto") + r.off("intrinsics.regexpCtor")
	e.offRealmProtoA = r.off("Realm.proto") + r.off("intrinsics.array")
	e.offRealmProtoS = r.off("Realm.regexpProtoShape")
	e.offRealmML = r.off("Realm.matchLayout")
	leg := r.off("Realm.legacyRegExp")
	e.offRealmLegInv = leg + r.off("legacyRegExpStatics.invalid")
	e.offRealmLegIn = leg + r.off("legacyRegExpStatics.input")
	e.offRealmLegSub = leg + r.off("legacyRegExpStatics.subject")
	e.offRealmLegBuf = leg + r.off("legacyRegExpStatics.bufs")
	e.offRealmLegWh = leg + r.off("legacyRegExpStatics.which")
	e.offRealmLegN = leg + r.off("legacyRegExpStatics.n")

	e.offRxRealmPool = r.off("jitRegExpRealm.matchPools")
	e.offRxRealmArrPool = r.off("jitRegExpRealm.arrPools")
	e.offRxRealmGrpPool = r.off("jitRegExpRealm.groupsPools")
	e.offRxRealmInit = r.off("jitRegExpRealm.initShape")
	e.offRxRealmInitID = r.off("jitRegExpRealm.initShapeID")
	e.offRxRealmProtoShp = r.off("jitRegExpRealm.protoShape")
	e.offRxRealmProtoPtr = r.off("jitRegExpRealm.protoPtr")
	e.offRxRealmProtoSID = r.off("jitRegExpRealm.protoShapeID")
	e.offRxRealmDum = r.off("jitRegExpRealm.dummy")
	e.offRxRealmRTbl = r.off("jitRegExpRealm.reuseTable")

	e.offHdrKind = r.off("Header.Kind")
	e.offHdrFlags = r.off("Header.Flags")
	e.offHdrAux16 = r.off("Header.Aux16")
	e.offHdrAux32 = r.off("Header.Aux32")
	e.offObjHdrVals = r.off("ObjectHeader.Vals")
	e.offArrHdrElems = r.off("ArrayHeader.Elems")
	e.offArrHdrLen = r.off("ArrayHeader.Length")
	e.offExoticExtern = r.off("ExoticHeader.Extern")
	e.offExternData = r.off("ExternSlot.Data")
	e.offRdRe = r.off("regexpData.re")
	e.offRdInlineRe = r.off("regexpData.inlineRe")
	e.offRdRealm = r.off("regexpData.realm")
	e.offAnnexR = r.off("regexpAnnex.r")
	e.offAnnexGrp = r.off("regexpAnnex.groups")
	e.offGLRawNames = r.off("groupsLayout.rawNames")
	e.offGLGroups = r.off("groupsLayout.groups")
	e.offGLShape = r.off("groupsLayout.shape")
	e.offShapeProto = r.off("shape.proto")
	e.offShapePrist = r.off("shape.pristine")
	e.offShapeRecID = r.off("shape.recordID")

	e.offStrHdrLength = r.off("StringHeader.Length")
	e.offStrHdrByteLen = r.off("StringHeader.ByteLen")
	e.offConsLeft = r.off("ConsStringObj.Left")
	e.offExternDataPtr = r.off("ExternStringObj.DataPtr")
	e.offExternUnits16 = r.off("ExternStringObj.Units16")
	e.offSliceParent = r.off("SliceStringObj.Parent")
	e.offSliceUnits16 = r.off("SliceStringObj.Units16")
	e.offSliceByteOff = r.off("SliceStringObj.ByteOffset")
	e.offSliceUnitOff = r.off("SliceStringObj.UnitOffset")

	e.offPoolRefs = r.off("ObjectPool.Refs")
	e.offPoolCount = r.off("ObjectPool.Count")
	e.offPoolSize = r.off("ObjectPool.Size")
	e.offPoolProtoRef = r.off("ObjectPool.ProtoRef")
	e.offPoolListed = r.off("ObjectPool.Listed")

	e.offRTblEntries = r.off("execReuseTable.e")
	e.offRTblClean = r.off("execReuseTable.clean")
	e.offREntSite = r.off("execReuseEntry.site")
	e.offREntN = r.off("execReuseEntry.n")
	e.offREntArr = r.off("execReuseEntry.arr")
	e.offREntHeld = r.off("execReuseEntry.held")
	e.offREntCell = r.off("execReuseEntry.cell")
	e.offSiteL = r.off("execReuseSite.l")
	e.offSiteS = r.off("execReuseSite.s")
	e.offSiteStrs = r.off("execReuseSite.strs")
	e.offSiteSlot = r.off("execReuseSite.slot")
	e.offCellValid = r.off("protoCell.valid")

	e.offNCSubj = r.off("nativeCtx.subject")
	e.offNCEnd = r.off("nativeCtx.end")
	e.offNCCaps = r.off("nativeCtx.caps")
	e.offNCCtrs = r.off("nativeCtx.counters")
	e.offNCMarks = r.off("nativeCtx.marks")
	e.offNCStkBase = r.off("nativeCtx.stackBase")
	e.offNCStkLim = r.off("nativeCtx.stackLimit")
	e.offNCTop = r.off("nativeCtx.top")
	e.offNCCur = r.off("nativeCtx.cur")
	e.offNCLeft = r.off("nativeCtx.left")
	e.offRxPollLeft = r.off("jitRegExpScratch.pollLeft")
	e.offRxPollRegs = r.off("jitRegExpScratch.pollRegs")
	e.offNCResume = r.off("nativeCtx.resume")
	e.offNCStatus = r.off("nativeCtx.status")
	e.offNCSticky = r.off("nativeCtx.sticky")
	e.offNCLitAt = r.off("nativeCtx.litAt")
	e.offNCRetAddr = r.off("nativeCtx.retAddr")

	e.offRxCounters = r.off("jitRegExpScratch.counters")
	e.offRxMarks = r.off("jitRegExpScratch.marks")
	e.offRxCurCaps = r.off("jitRegExpScratch.curCaps")
	e.offRxLastCaps = r.off("jitRegExpScratch.lastCaps")
	e.offRxStack = r.off("jitRegExpScratch.stack")
	e.offRxSpans = r.off("jitRegExpScratch.spans")
	e.offRxPieces = r.off("jitRegExpScratch.pieces")
	e.offRxRT = r.off("jitRegExpScratch.rt")
	e.offRxCageBase = r.off("jitRegExpScratch.cageBase")
	e.offRxHeapBump = r.off("jitRegExpScratch.heapBump")
	e.offRxCharStrs = r.off("jitRegExpScratch.charStrings")
	e.offRxShapeTable = r.off("jitRegExpScratch.shapeTable")
	e.offRxLeafFast = r.off("jitRegExpScratch.leafFast")
	e.offRxEmptyStr = r.off("jitRegExpScratch.emptyStr")
	e.offRxRefill = r.off("jitRegExpScratch.refillMatch")
	e.offRxAnnexType = r.off("jitRegExpScratch.annexType")
	e.offRxSaveCtx = r.off("jitRegExpScratch.saveCtx")
	e.offRxSaveSt = r.off("jitRegExpScratch.saveSt")
	e.offRxSaveBack = r.off("jitRegExpScratch.saveBack")
	e.offRxSaveRec = r.off("jitRegExpScratch.saveRec")
	e.offRxSaveRd = r.off("jitRegExpScratch.saveRd")
	e.offRxSaveVals = r.off("jitRegExpScratch.saveVals")
	e.offRxSaveSubj = r.off("jitRegExpScratch.saveSubj")
	e.offRxSaveFast = r.off("jitRegExpScratch.saveFast")
	e.offRxSaveArr = r.off("jitRegExpScratch.saveArr")
	e.offRxSaveCaps = r.off("jitRegExpScratch.saveCaps")
	e.offRxSaveN = r.off("jitRegExpScratch.saveN")
	e.offRxSaveFlag = r.off("jitRegExpScratch.saveFlag")
	e.offRxSaveStt = r.off("jitRegExpScratch.saveStart")
	e.offRxSaveIdx = r.off("jitRegExpScratch.saveIdx")
	e.offRxSaveStrs = r.off("jitRegExpScratch.saveStrs")
	e.offRxSaveWh = r.off("jitRegExpScratch.saveWhich")
	e.offRxSaveTv = r.off("jitRegExpScratch.saveTv")
	e.offRxSaveOut = r.off("jitRegExpScratch.saveOut")
	e.offRxSaveArrObj = r.off("jitRegExpScratch.saveArrObj")
	e.offRxSaveStrsObj = r.off("jitRegExpScratch.saveStrsObj")
	e.offRxSaveGrpObj = r.off("jitRegExpScratch.saveGrpObj")
	e.offRxSaveGL = r.off("jitRegExpScratch.saveGL")
	e.offRxSaveGrp = r.off("jitRegExpScratch.saveGrp")
	e.offRxSaveCnt = r.off("jitRegExpScratch.saveCount")
	e.offRxSaveWid = r.off("jitRegExpScratch.saveWidth")
	e.offRxSavePcs = r.off("jitRegExpScratch.savePieces")
	e.offRxSaveOutLen = r.off("jitRegExpScratch.saveOutLen")
	e.offRxSaveRunAt = r.off("jitRegExpScratch.saveRunAt")
	e.offRxSavePos = r.off("jitRegExpScratch.savePos")
	e.offRxSaveLimit = r.off("jitRegExpScratch.saveLimit")
	e.offRxSaveP = r.off("jitRegExpScratch.saveP")
	e.offRxSaveHasLast = r.off("jitRegExpScratch.saveHasLast")
	e.offRxSaveNeed = r.off("jitRegExpScratch.saveNeed")
	e.offRxCurUnit = r.off("jitRegExpScratch.curUnit")
	e.offRxCurByte = r.off("jitRegExpScratch.curByte")
	e.offRxSliceLo = r.off("jitRegExpScratch.sliceLo")
	e.offRxSliceHi = r.off("jitRegExpScratch.sliceHi")
	e.offRxOutUnits = r.off("jitRegExpScratch.outUnits")
	e.offRxOutMeta = r.off("jitRegExpScratch.outMeta")
	e.offRxSpansPtr = r.off("jitRegExpScratch.spansPtr")
	e.offRxSpansCap = r.off("jitRegExpScratch.spansCap")

	e.sizeRxPiece = r.size("jitRxPiece")
	e.offPieceKind = r.off("jitRxPiece.kind")
	e.offPieceLo = r.off("jitRxPiece.lo")
	e.offPieceHi = r.off("jitRxPiece.hi")

	e.offFastFlags = r.off("NativeFast.Flags")
	e.offFastGrpCnt = r.off("NativeFast.GroupCount")
	e.offFastKind = r.off("NativeFast.Kind")
	e.offFastHasNamed = r.off("NativeFast.HasNamed")
	e.offFastHasReq = r.off("NativeFast.HasReqLit")
	e.offFastAnchored = r.off("NativeFast.Anchored")
	e.offFastTrimTail = r.off("NativeFast.TrimTail")
	e.offFastTrimMin = r.off("NativeFast.TrimMin")
	e.offFastLitPtr = r.off("NativeFast.LitPtr")
	e.offFastLitLen = r.off("NativeFast.LitLen")
	e.offFastLitRare = r.off("NativeFast.LitRare")
	e.offFastClsASCII = r.off("NativeFast.ClassASCIIOnly")
	e.offFastReqPtr = r.off("NativeFast.ReqLitPtr")
	e.offFastReqLen = r.off("NativeFast.ReqLitLen")
	e.offFastReqRare = r.off("NativeFast.ReqLitRare")
	e.offFastReqMin = r.off("NativeFast.ReqLitMinOff")
	e.offFastClsBits = r.off("NativeFast.ClassBits")
	e.offFastTrimBits = r.off("NativeFast.TrimBits")
	e.offFastASCIIC = r.off("NativeFast.ASCIICode")
	e.offFastWideC = r.off("NativeFast.WideCode")
	e.offFastASCIIMP = r.off("NativeFast.ASCIIMaxPush")
	e.offFastWideMP = r.off("NativeFast.WideMaxPush")
	e.offFastCounters = r.off("NativeFast.Counters")
	e.offFastEmptyChk = r.off("NativeFast.EmptyChecks")

	e.sizePool = r.size("ObjectPool")
	e.sizeREnt = r.size("execReuseEntry")
	e.poolCapacity = int32(r.konst("poolCapacity"))
	e.heapColorMask = int32(r.konst("heapColorMask"))
	e.heapFlagLogged = int32(r.konst("heapFlagLogged"))
	e.heapFlagCarded = int32(r.konst("heapFlagCarded"))
	e.heapKindFlatASCII = int32(r.konst("heapKindFlatASCII"))
	e.heapKindFlatUTF8 = int32(r.konst("heapKindFlatUTF8"))
	e.heapKindConsString = int32(r.konst("heapKindConsString"))
	e.heapKindThinString = int32(r.konst("heapKindThinString"))
	e.classRegExp = int32(r.konst("ClassRegExp"))
	e.heapKindExternStr = int32(r.konst("heapKindExternString"))
	e.heapKindSliceStr = int32(r.konst("heapKindSliceString"))
	e.heapFlatASCIIHdr0 = r.konst("heapFlatASCIIHdr0")
	e.heapMaxImmixObj = int32(r.konst("heapMaxImmixObj"))
	e.heapStringHdrSize = int32(r.konst("heapStringHdrSize"))
	e.heapFlatUTF8Off = int32(r.konst("heapFlatUTF8DataOffset"))
	e.heapRawArrayHdr = int32(r.konst("heapRawArrayHdrSize"))
	e.heapValArrayHdr = int32(r.konst("heapValueArrayHdrSize"))
	e.strFlagASCII = int32(r.konst("strFlagASCII"))
	e.strFlagEndsHigh = int32(r.konst("strFlagEndsHigh"))
	e.strFlagStartsLow = int32(r.konst("strFlagStartsLow"))
	e.objectBits = r.konst("objectBits")
	e.stringBits = r.konst("stringBits")
	e.nullBits = r.konst("nullBits")
	e.undefBits = r.konst("undefBits")
	e.trueBits = r.konst("trueBits")
	e.falseBits = r.konst("falseBits")
	e.numberLimit = r.konst("numberLimit")
	e.maxStrLen = r.konst("maxStringLength")
	e.fastOffset = int32(r.konst("nativeFastOffset"))
	e.annexOffset = int32(r.konst("nativeAnnexOffset"))
	e.nativePoll = r.konst("nativePoll")
	e.nativeFailed = int32(r.konst("nativeFailed"))
	e.nativeMatched = int32(r.konst("nativeMatched"))
	e.nativeLit = int32(r.konst("nativeLit"))
	e.kindCode = int32(r.konst("kindCode"))
	e.kindLitASCII = int32(r.konst("kindLitASCII"))
	e.kindClassA = int32(r.konst("kindClassASCII"))
	e.kindFoldA = int32(r.konst("kindFoldASCII"))
	e.kindLitNonA = int32(r.konst("kindLitNonASCII"))
	e.flagGlobal = int32(r.konst("flagGlobal"))
	e.flagSticky = int32(r.konst("flagSticky"))
	e.flagUnicode = int32(r.konst("flagUnicode"))
	e.flagHasIdx = int32(r.konst("flagHasIndices"))
	e.capMax = int32(r.konst("capMax"))
	e.poolMax = int32(r.konst("poolMax"))
	e.stackLen = int32(r.konst("stackLen"))
	e.spansMax = int32(r.konst("spansMax"))
	e.spansShrink = int32(r.konst("spansShrink"))
	e.piecesMax = int32(r.konst("piecesMax"))
	e.refillStrExact = int32(r.konst("refillStrExact"))
	e.arrPoolMax = int32(r.konst("arrPoolMax"))
	e.refillArr0 = int32(r.konst("refillArr0"))
	e.refillPrepReplace = int32(r.konst("refillPrepReplace"))
	e.refillPrepMatch = int32(r.konst("refillPrepMatch"))
	e.refillPrepSubj = int32(r.konst("refillPrepSubj"))
	e.refillPrepTv = int32(r.konst("refillPrepTv"))
	e.refillGrowSpans = int32(r.konst("refillGrowSpans"))
	e.refillGrowReplace = int32(r.konst("refillGrowReplace"))
	e.refillShrinkSpans = int32(r.konst("refillShrinkSpans"))
	e.refillListPool = int32(r.konst("refillListPool"))
	e.refillMatchAlloc = int32(r.konst("refillMatchAlloc"))
	e.refillEmptyArr = int32(r.konst("refillEmptyArr"))
	e.refillGroupsLayout = int32(r.konst("refillGroupsLayout"))
	e.refillGrpAlloc = int32(r.konst("refillGrpAlloc"))
	e.refillUTF16Slice = int32(r.konst("refillUTF16Slice"))
	e.refillPoll = int32(r.konst("refillPoll"))
	e.refillTick = int32(r.konst("refillTick"))
	if r.konst("flagHasInt") != flagHasInt || r.konst("flagStopped") != flagStopped {
		panic("regexpgen: flagHasInt constant mismatch")
	}
	e.groupsPoolMax = int32(r.konst("groupsPoolMax"))
	e.refillGrp0 = int32(r.konst("refillGrp0"))
	e.goOpArgcShift = int32(r.konst("goOpArgcShift"))
	e.matchBlockMax = int32(r.konst("matchBlockMax"))
	e.reuseTableLen = int32(r.konst("reuseTableLen"))

	if err := r.err(); err != nil {
		return nil, err
	}
	return e, nil
}

// emitRefToPtr converts a zero-extended uint32 heap.Ref in ref into its
// 64-bit cage pointer in dst (dst = rx.cageBase + (ref << 3)).
// Requires tmp != dst (and if dst == ref, tmp != ref).
func (e *emitter) emitRefToPtr(dst, ref, tmp vreg) {
	m := e.m
	if dst != ref {
		m.MovRR(dst, ref)
	}
	m.ShiftImm(shiftLeft, dst, 3, true)
	m.Load(tmp, rRX, e.offRxCageBase)
	m.Op(aluAdd, dst, tmp, true)
}

// emitCheckTagRef verifies that the 8-byte NaN-boxed Value in valReg carries
// tagBits (e.objectBits or e.stringBits) with a non-zero 32-bit heap.Ref,
// placing the zero-extended uint32 Ref in refDst and jumping to miss otherwise.
// Requires tmp != valReg && tmp != refDst.
func (e *emitter) emitCheckTagRef(refDst, valReg, tmp vreg, tagBits uint64, miss label) {
	m := e.m
	m.MovImm(tmp, tagBits)
	m.Op(aluXor, tmp, valReg, true)
	m.MovRR(refDst, tmp)
	m.ShiftImm(shiftRight, tmp, 32, true)
	m.Op(aluTest, tmp, tmp, true)
	m.Jcc(condNE, miss)
	m.Op(aluTest, refDst, refDst, true)
	m.Jcc(condE, miss)
}

// emitUnwrapThinStr unwraps any KindThinString forwarding chain starting at
// refReg (uint32 String Ref), leaving the unwrapped Ref in refReg, its cage
// pointer in ptrDst, and its Header.Kind in tmp. The common 1-hop ThinString
// (produced by FlattenString on ropes) is unwrapped inline to avoid cold jumps;
// longer chains fall back to e.rare. Requires ptrDst, refReg, tmp pairwise distinct.
func (e *emitter) emitUnwrapThinStr(refReg, ptrDst, tmp vreg) {
	m := e.m
	slow := m.NewLabel()
	done := m.NewLabel()
	e.emitRefToPtr(ptrDst, refReg, tmp)
	m.LoadU8(tmp, ptrDst, e.offHdrKind)
	m.OpImm(aluCmp, tmp, e.heapKindThinString, false)
	m.Jcc(condNE, done)
	// Inline 1-hop ThinString unwrap (the standard flattened rope layout).
	m.LoadU32(refReg, ptrDst, e.offConsLeft)
	e.emitRefToPtr(ptrDst, refReg, tmp)
	m.LoadU8(tmp, ptrDst, e.offHdrKind)
	m.OpImm(aluCmp, tmp, e.heapKindThinString, false)
	m.Jcc(condE, slow)
	m.Bind(done)
	e.rare(func() {
		m.Bind(slow)
		m.LoadU32(refReg, ptrDst, e.offConsLeft)
		e.emitRefToPtr(ptrDst, refReg, tmp)
		m.LoadU8(tmp, ptrDst, e.offHdrKind)
		m.OpImm(aluCmp, tmp, e.heapKindThinString, false)
		m.Jcc(condE, slow)
		m.Jmp(done)
	})
}

// emitLoadRegExpData resolves *regexpData from a ClassRegExp ExoticHeader at
// objPtr, whose layout is a RegExp's, jumping to fail if it is none after all:
// another object may have the layout, and no payload where a RegExp has its
// own. tmp must differ from dst and objPtr.
func (e *emitter) emitLoadRegExpData(dst, objPtr, tmp vreg, fail label) {
	m := e.m
	m.LoadU8(tmp, objPtr, e.offHdrKind)
	m.OpImm(aluCmp, tmp, e.classRegExp, false)
	m.Jcc(condNE, fail)
	m.Load(tmp, objPtr, e.offExoticExtern)
	m.Op(aluTest, tmp, tmp, true)
	m.Jcc(condE, fail)
	m.Load(dst, tmp, e.offExternData+8)
}

// emitCheckRegexpProtoPristine checks that RegExp.prototype (cached cage
// address in rxRealm.protoPtr) still has its cached initial shape in rxRealm
// (r6) and that shape.pristine != 0. Requires tmp1, tmp2 pairwise distinct and
// r6 = *jitRegExpRealm.
func (e *emitter) emitCheckRegexpProtoPristine(tmp1, tmp2 vreg, fail label) {
	m := e.m
	m.Load(tmp1, r6, e.offRxRealmProtoPtr)
	m.LoadU32(tmp1, tmp1, e.offHdrAux32)
	m.LoadU32(tmp2, r6, e.offRxRealmProtoSID)
	m.Op(aluCmp, tmp1, tmp2, false)
	m.Jcc(condNE, fail)
	m.Load(tmp1, r6, e.offRxRealmProtoShp)
	m.LoadU8(tmp1, tmp1, e.offShapePrist)
	m.Op(aluTest, tmp1, tmp1, false)
	m.Jcc(condE, fail)
}

// emitCheckProtoPristine checks that the object Ref in protoRefReg has a
// non-nil shape in rx.shapeTable with shape.pristine != 0. Requires tmp1,
// tmp2, tmp3 pairwise distinct (protoRefReg may equal tmp1).
func (e *emitter) emitCheckProtoPristine(protoRefReg, tmp1, tmp2, tmp3 vreg, fail label) {
	m := e.m
	m.Op(aluTest, protoRefReg, protoRefReg, false)
	m.Jcc(condE, fail)
	e.emitRefToPtr(tmp1, protoRefReg, tmp2)
	m.LoadU32(tmp1, tmp1, e.offHdrAux32)
	m.Op(aluTest, tmp1, tmp1, false)
	m.Jcc(condE, fail)
	m.Load(tmp2, rRX, e.offRxShapeTable)
	m.Load(tmp3, tmp2, 8)
	m.Op(aluCmp, tmp1, tmp3, true)
	m.Jcc(condAE, fail)
	m.Load(tmp2, tmp2, 0)
	m.LoadIdx64(tmp1, tmp2, tmp1)
	m.Op(aluTest, tmp1, tmp1, true)
	m.Jcc(condE, fail)
	m.LoadU8(tmp1, tmp1, e.offShapePrist)
	m.Op(aluTest, tmp1, tmp1, false)
	m.Jcc(condE, fail)
}

// emitCallStrBytesPtr resolves r0 (uint32 String Ref) into r0 (bytesPtr) and
// r1 (strPtr), handling KindFlatASCIIString inline and falling back to
// strBytesPtrSub out-of-line for UTF-8, slice, extern, or thin strings.
// Clobbers r0, r1, r2 (and r3, r8 on the slow path), matching strBytesPtrSub.
func (e *emitter) emitCallStrBytesPtr() {
	m := e.m
	slow := m.NewLabel()
	done := m.NewLabel()
	e.emitRefToPtr(r1, r0, r2)
	m.LoadU8(r2, r1, e.offHdrKind)
	m.OpImm(aluCmp, r2, e.heapKindFlatASCII, false)
	m.Jcc(condNE, slow)
	m.Lea(r0, r1, e.heapStringHdrSize)
	m.Bind(done)
	e.rare(func() {
		m.Bind(slow)
		m.LeaLabel(r8, done)
		m.Jmp(e.strBytesPtrSub)
	})
}

// emitObjBarrier runs the StickyImmix object write barrier on owner
// (objRefReg, objPtrReg) after storing a heap-ref Value into an inline
// property slot of owner. Preserves rRX; clobbers r2 on fast path and all
// scratch registers r0..r11 on the out-of-line slow path.
func (e *emitter) emitObjBarrier(objRefReg, objPtrReg vreg) {
	m := e.m
	done := m.NewLabel()
	slow := m.NewLabel()
	m.LoadU8(r2, objPtrReg, e.offHdrFlags)
	m.OpImm(aluTest, r2, e.heapFlagLogged, false)
	m.Jcc(condE, slow)
	m.Bind(done)
	e.rare(func() {
		m.Bind(slow)
		if objRefReg != r1 {
			m.MovRR(r1, objRefReg)
		}
		m.LeaLabel(r8, done)
		m.Jmp(e.rememberObjSlow)
	})
}

// emitUncardedElemBarrier runs the StickyImmix write barrier on an uncarded
// ValueArray (allocCap <= heap.CardThreshold=512, guaranteed for exec n<=32
// and match/split K<=256) after storing a non-immortal heap-ref Value.
func (e *emitter) emitUncardedElemBarrier(storeRefReg, storePtrReg vreg) {
	m := e.m
	done := m.NewLabel()
	slow := m.NewLabel()
	m.LoadU8(r2, storePtrReg, e.offHdrFlags)
	m.OpImm(aluTest, r2, e.heapFlagLogged, false)
	m.Jcc(condE, slow)
	m.Bind(done)
	e.rare(func() {
		m.Bind(slow)
		if storeRefReg != r1 {
			m.MovRR(r1, storeRefReg)
		}
		m.LeaLabel(r8, done)
		m.Jmp(e.rememberObjSlow)
	})
}

// emitFillLoopSetup hoists loop-invariant pointers for the match/exec result
// fill loops into dead scratch slots:
//
//	rx.saveRunAt  = elemsPtr (cage pointer to arr.Elems[0])
//	rx.saveP      = storeRef (ValueArrayHeader Ref = elemsRef - 2)
//	rx.saveOutLen = subj.Length
//	rx.saveStrs   = subjBytesPtr (for ASCII subjects only)
func (e *emitter) emitFillLoopSetup() {
	m := e.m
	m.Load(r8, rRX, e.offRxSaveArr)
	e.emitRefToPtr(r8, r8, r0)
	m.LoadU32(r9, r8, e.offArrHdrElems)
	e.emitRefToPtr(r8, r9, r0) // r8 = elemsPtr
	m.Store(rRX, e.offRxSaveRunAt, r8)
	m.OpImm(aluSub, r9, e.heapValArrayHdr>>3, false)
	m.Store(rRX, e.offRxSaveP, r9)

	// Always hoist subj.Length (and subjBytesPtr for ASCII subjects).
	wideSetup := m.NewLabel()
	setupDone := m.NewLabel()
	m.Load(r0, rRX, e.offRxSaveFlag)
	m.OpImm(aluTest, r0, flagWide, false)
	m.Jcc(condNE, wideSetup)
	m.Load(r0, rRX, e.offRxSaveSubj)
	e.emitCallStrBytesPtr()
	m.Store(rRX, e.offRxSaveStrs, r0) // subjBytesPtr
	m.LoadU32(r1, r1, e.offStrHdrLength)
	m.Store(rRX, e.offRxSaveOutLen, r1) // subjLen
	m.Jmp(setupDone)

	m.Bind(wideSetup)
	m.Load(r0, rRX, e.offRxSaveSubj)
	e.emitRefToPtr(r1, r0, r2)
	m.LoadU32(r1, r1, e.offStrHdrLength)
	m.Store(rRX, e.offRxSaveOutLen, r1)
	m.Bind(setupDone)
}

// emitFillASCII fills arr.Elems from the captures of an ASCII subject, after
// emitFillLoopSetup, and goes to done. What the loop reads at every group stays
// in registers, a piece of up to 16 bytes is copied in place, and the array's
// write barrier runs once, at the end: an allocation never collects, not even
// Go's of a piece with no room for it (heap's askIfDue). If one ever does, the
// barrier has to run before each call of allocStrSub here too.
//
//	r4 = lo, r0 = hi, then the length     r6 = the subject's bytes
//	r7 = &elems[i]                        r9 = rx.heapBump
//	r10 = &caps[2*i], r11 = past the last
func (e *emitter) emitFillASCII(done label) {
	m := e.m
	reload, loop, next := m.NewLabel(), m.NewLabel(), m.NewLabel()
	undef, small, empty, whole := m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel()
	noRoom, long, eight, copied := m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel()

	// From rx.saveIdx on: 0, or the group after one with no room.
	m.Bind(reload)
	m.Load(r0, rRX, e.offRxSaveIdx)
	m.Load(r10, rRX, e.offRxSaveCaps)
	m.Load(r11, rRX, e.offRxSaveN)
	m.ShiftImm(shiftLeft, r11, 4, true)
	m.Op(aluAdd, r11, r10, true)
	m.Load(r7, rRX, e.offRxSaveRunAt)
	m.MovRR(r1, r0)
	m.ShiftImm(shiftLeft, r1, 3, true)
	m.Op(aluAdd, r7, r1, true)
	m.ShiftImm(shiftLeft, r0, 4, true)
	m.Op(aluAdd, r10, r0, true)
	m.Load(r6, rRX, e.offRxSaveStrs)
	m.Load(r9, rRX, e.offRxHeapBump)
	finish := m.NewLabel()
	m.Op(aluCmp, r10, r11, true)
	m.Jcc(condAE, finish)

	e.loop(loop)
	m.Load(r4, r10, 0)
	m.Load(r0, r10, 8)
	m.MovRR(r1, r4)
	m.Op(aluOr, r1, r0, true)
	m.Op(aluTest, r1, r1, true)
	m.Jcc(condS, undef)
	m.Op(aluSub, r0, r4, true)
	m.OpImm(aluCmp, r0, 1, true)
	m.Jcc(condBE, small)
	m.Load(r1, rRX, e.offRxSaveOutLen)
	m.Op(aluCmp, r0, r1, true)
	m.Jcc(condE, whole)

	// Room for the header and the bytes, from the heap's cursor.
	m.OpImm(aluCmp, r0, e.heapMaxImmixObj-e.heapStringHdrSize, true)
	m.Jcc(condA, noRoom)
	m.Lea(r1, r0, e.heapStringHdrSize+7)
	m.OpImm(aluAnd, r1, -8, true)
	m.Load(r5, r9, 0)
	m.Load(r3, r9, 8)
	m.Op(aluAdd, r1, r5, true)
	m.Op(aluCmp, r1, r3, true)
	m.Jcc(condA, noRoom)
	m.Store(r9, 0, r1)
	m.MovImm(r3, e.heapFlatASCIIHdr0)
	m.Store(r5, 0, r3)
	m.Store32(r5, e.offStrHdrLength, r0)
	m.Store32(r5, e.offStrHdrByteLen, r0)

	// The bytes: the first and the last 8 or 4 of them, which may meet, or a
	// call for more than 16.
	m.Op(aluAdd, r4, r6, true)
	m.OpImm(aluCmp, r0, 16, true)
	m.Jcc(condA, long)
	m.OpImm(aluCmp, r0, 8, true)
	m.Jcc(condAE, eight)
	short := m.NewLabel()
	m.OpImm(aluCmp, r0, 4, true)
	m.Jcc(condB, short)
	m.LoadU32(r1, r4, 0)
	m.Store32(r5, e.heapStringHdrSize, r1)
	m.Op(aluAdd, r4, r0, true)
	m.LoadU32(r1, r4, -4)
	m.Op(aluAdd, r0, r5, true)
	m.Store32(r0, e.heapStringHdrSize-4, r1)
	m.Bind(copied)

	// Its reference, tagged.
	m.Load(r1, rRX, e.offRxCageBase)
	m.Op(aluSub, r5, r1, true)
	m.ShiftImm(shiftRight, r5, 3, true)
	m.MovImm(r1, e.stringBits)
	m.Op(aluOr, r5, r1, true)
	m.Store(r7, 0, r5)
	m.Bind(next)
	m.OpImm(aluAdd, r7, 8, true)
	m.OpImm(aluAdd, r10, 16, true)
	m.Op(aluCmp, r10, r11, true)
	m.Jcc(condB, loop)

	m.Bind(finish)
	m.Load(r9, rRX, e.offRxSaveP)
	m.Load(r10, rRX, e.offRxSaveRunAt)
	m.OpImm(aluSub, r10, e.heapValArrayHdr, true)
	e.emitUncardedElemBarrier(r9, r10)
	m.Jmp(done)

	m.Bind(eight)
	m.Load(r1, r4, 0)
	m.Store(r5, e.heapStringHdrSize, r1)
	m.Op(aluAdd, r4, r0, true)
	m.Load(r1, r4, -8)
	m.Op(aluAdd, r0, r5, true)
	m.Store(r0, e.heapStringHdrSize-8, r1)
	m.Jmp(copied)

	m.Bind(short) // 2 or 3
	m.LoadU16(r1, r4, 0)
	m.Store16(r5, e.heapStringHdrSize, r1)
	m.Op(aluAdd, r4, r0, true)
	m.LoadU8(r1, r4, -1)
	m.Op(aluAdd, r0, r5, true)
	m.Store8(r0, e.heapStringHdrSize-1, r1)
	m.Jmp(copied)

	m.Bind(long)
	m.MovRR(r1, r4)
	m.MovRR(r2, r0)
	m.Lea(r0, r5, e.heapStringHdrSize)
	m.LeaLabel(r8, copied)
	m.Jmp(e.copyBytesSub)

	// A piece of one byte is one of the 256 strings kept, one of none the
	// empty string: neither is young, nor any store's concern.
	m.Bind(small)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condE, empty)
	m.LoadIdx8(r0, r6, r4)
	m.Load(r2, rRX, e.offRxCharStrs)
	m.LoadIdx64(r0, r2, r0)
	m.Store(r7, 0, r0)
	m.Jmp(next)
	m.Bind(empty)
	m.Load(r0, rRX, e.offRxEmptyStr)
	m.MovImm(r1, e.stringBits)
	m.Op(aluOr, r0, r1, true)
	m.Store(r7, 0, r0)
	m.Jmp(next)
	m.Bind(undef)
	m.MovImm(r0, e.undefBits)
	m.Store(r7, 0, r0)
	m.Jmp(next)
	m.Bind(whole)
	m.Load(r0, rRX, e.offRxSaveSubj)
	m.MovImm(r1, e.stringBits)
	m.Op(aluOr, r0, r1, true)
	m.Store(r7, 0, r0)
	m.Jmp(next)

	e.rare(func() {
		m.Bind(noRoom)
		m.Store(rRX, e.offRxSliceLo, r4)
		m.Store(rRX, e.offRxSliceHi, r0)
		m.Load(r1, rRX, e.offRxSaveCaps)
		m.Op(aluSub, r10, r1, true)
		m.ShiftImm(shiftRight, r10, 4, true)
		m.Store(rRX, e.offRxSaveIdx, r10)
		back := m.NewLabel()
		m.LeaLabel(r8, back)
		m.Jmp(e.allocStrSub)
		m.Bind(back)
		m.MovRR(r9, r0) // the string's reference
		m.Load(r2, rRX, e.offRxSliceHi)
		e.emitRefToPtr(r5, r9, r1)
		m.Store32(r5, e.offStrHdrLength, r2)
		m.Store32(r5, e.offStrHdrByteLen, r2)
		m.Load(r1, rRX, e.offRxSaveStrs)
		m.Load(r0, rRX, e.offRxSliceLo)
		m.Op(aluAdd, r1, r0, true)
		m.Lea(r0, r5, e.heapStringHdrSize)
		copiedLong := m.NewLabel()
		m.LeaLabel(r8, copiedLong)
		m.Jmp(e.copyBytesSub)
		m.Bind(copiedLong)
		m.Load(r6, rRX, e.offRxSaveIdx)
		m.Load(r8, rRX, e.offRxSaveRunAt)
		m.MovRR(r3, r6)
		m.ShiftImm(shiftLeft, r3, 3, true)
		m.Op(aluAdd, r8, r3, true)
		m.MovImm(r0, e.stringBits)
		m.Op(aluOr, r9, r0, true)
		m.Store(r8, 0, r9)
		m.OpImm(aluAdd, r6, 1, true)
		m.Store(rRX, e.offRxSaveIdx, r6)
		m.Jmp(reload)
	})
}

// emitFillASCIIPiece fills arr.Elems[i] with the proper ASCII substring
// [lo, hi) (r4=lo, r5=hi, r8=&elems[i], r6=i, 0 < hi-lo < subjLen) and jumps
// to fillNext. Uses the immortal 1-char table for len==1, inline strPools[0]
// pop for 2..strRooms[0], and allocStrSub for longer slices.
func (e *emitter) emitFillASCIIPiece(fillNext label) {
	m := e.m
	// r0 = byteLen = hi - lo.
	m.MovRR(r0, r5)
	m.Op(aluSub, r0, r4, true)

	// 1-byte ASCII shortcut: immortal CharStrings[subjBytes[lo]], zero alloc/copy/barrier.
	notOne := m.NewLabel()
	m.OpImm(aluCmp, r0, 1, true)
	m.Jcc(condNE, notOne)
	m.Load(r1, rRX, e.offRxSaveStrs) // subjBytesPtr
	m.LoadIdx8(r0, r1, r4)           // b = subjBytes[lo]
	m.Load(r2, rRX, e.offRxCharStrs) // &[256]Value
	m.LoadIdx64(r0, r2, r0)          // tagged Str(charStrings[b])
	m.Store(r8, 0, r0)
	m.Jmp(fillNext)

	// 2..byteLen: inline exact-size StickyImmix bump allocation from rx.heapBump
	// (cursor/limit), falling back to allocStrSub only when the block/budget runs
	// out or byteLen exceeds MaxImmixObjSize - StringHdrSize.
	m.Bind(notOne)
	m.Store(rRX, e.offRxSliceLo, r4)
	m.Store(rRX, e.offRxSliceHi, r0)
	useSlowAlloc := m.NewLabel()
	haveStrPtr := m.NewLabel()
	m.OpImm(aluCmp, r0, e.heapMaxImmixObj-e.heapStringHdrSize, true)
	m.Jcc(condA, useSlowAlloc)
	m.Lea(r1, r0, e.heapStringHdrSize+7)
	m.OpImm(aluAnd, r1, -8, true) // r1 = alignUp(16 + byteLen, 8)
	m.Load(r2, rRX, e.offRxHeapBump)
	m.Load(r5, r2, 0) // r5 = cur (sPtr)
	m.Load(r3, r2, 8) // r3 = lim
	m.Op(aluAdd, r1, r5, true)
	m.Op(aluCmp, r1, r3, true)
	m.Jcc(condA, useSlowAlloc)
	m.Store(r2, 0, r1) // heap.cursor = cur + sz
	m.MovImm(r3, e.heapFlatASCIIHdr0)
	m.Store(r5, 0, r3)
	m.Store32(r5, e.offStrHdrLength, r0)
	m.Store32(r5, e.offStrHdrByteLen, r0)
	m.MovRR(r9, r5)
	m.Load(r3, rRX, e.offRxCageBase)
	m.Op(aluSub, r9, r3, true)
	m.ShiftImm(shiftRight, r9, 3, true) // r9 = sRef
	m.MovRR(r6, r0)                     // r6 = byteLen
	m.Jmp(haveStrPtr)

	e.rare(func() {
		m.Bind(useSlowAlloc)
		retAlloc := m.NewLabel()
		m.LeaLabel(r8, retAlloc)
		m.Jmp(e.allocStrSub)
		m.Bind(retAlloc)
		m.MovRR(r9, r0) // r9 = sRef
		m.Load(r6, rRX, e.offRxSliceHi)
		e.emitRefToPtr(r5, r9, r1) // r5 = sPtr
		m.Store32(r5, e.offStrHdrLength, r6)
		m.Store32(r5, e.offStrHdrByteLen, r6)
		m.Jmp(haveStrPtr)
	})

	m.Bind(haveStrPtr)
	// Copy byteLen bytes from cached subjBytesPtr + lo to sPtr + 16.
	m.Load(r1, rRX, e.offRxSaveStrs)
	m.Load(r0, rRX, e.offRxSliceLo)
	m.Op(aluAdd, r1, r0, true)         // src = subjBytesPtr + lo
	m.Lea(r0, r5, e.heapStringHdrSize) // dst = sPtr + 16
	m.MovRR(r2, r6)                    // len = byteLen
	retCopy := m.NewLabel()
	m.LeaLabel(r8, retCopy)
	m.Jmp(e.copyBytesSub)
	m.Bind(retCopy)
	// Store TagString | r9 into cached elemsPtr[i] and run uncarded barrier.
	m.Load(r6, rRX, e.offRxSaveIdx)
	m.Load(r8, rRX, e.offRxSaveRunAt) // elemsPtr
	m.Lea(r10, r8, -e.heapValArrayHdr)
	m.MovRR(r3, r6)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Op(aluAdd, r8, r3, true)
	m.MovImm(r0, e.stringBits)
	m.Op(aluOr, r9, r0, true)
	m.Store(r8, 0, r9)
	m.Load(r4, rRX, e.offRxSaveP) // storeRef
	e.emitUncardedElemBarrier(r4, r10)
	m.Jmp(fillNext)
}

// emitElemBarrier runs the StickyImmix element write barrier on ValueArray
// (storeRefReg, storePtrReg) for element slot idxReg after storing a heap-ref
// Value into elems[idx]. Preserves rRX; clobbers r2 on fast path and all
// scratch registers r0..r11 on the out-of-line slow path.
func (e *emitter) emitElemBarrier(storeRefReg, storePtrReg, idxReg vreg) {
	m := e.m
	done := m.NewLabel()
	carded := m.NewLabel()
	slow := m.NewLabel()
	m.LoadU8(r2, storePtrReg, e.offHdrFlags)
	m.OpImm(aluTest, r2, e.heapFlagCarded, false)
	m.Jcc(condNE, carded)
	m.OpImm(aluTest, r2, e.heapFlagLogged, false)
	m.Jcc(condE, slow)
	m.Bind(done)
	e.rare(func() {
		m.Bind(slow)
		if storeRefReg != r1 {
			m.MovRR(r1, storeRefReg)
		}
		m.LeaLabel(r8, done)
		m.Jmp(e.rememberObjSlow)

		m.Bind(carded)
		// Young carded store: its first scan covers every slot.
		m.OpImm(aluTest, r2, e.heapColorMask, false)
		m.Jcc(condE, done)
		// Move (storeRefReg, idxReg) into (r0, r1) without clobbering either.
		switch {
		case storeRefReg == r0 && idxReg == r1:
		case storeRefReg == r1 && idxReg == r0:
			m.MovRR(r2, r0)
			m.MovRR(r0, r1)
			m.MovRR(r1, r2)
		case idxReg == r0:
			m.MovRR(r1, idxReg)
			m.MovRR(r0, storeRefReg)
		default:
			m.MovRR(r0, storeRefReg)
			m.MovRR(r1, idxReg)
		}
		m.LeaLabel(r8, done)
		m.Jmp(e.elemBarrierSlow)
	})
}

// emitStrBytesPtr emits strBytesPtrSub: resolves the byte payload pointer of a
// flattened engine-heap string Ref.
// Inputs:  r0=strRef (uint32, non-Cons), r8=return addr.
// Outputs: r0=bytesPtr (64-bit host pointer), r1=strPtr (unwrapped StringHeader).
// Clobbers: r0, r1, r2, r3. Preserves: rRX, r4..r11.
func (e *emitter) emitStrBytesPtr() {
	m := e.m
	m.Align(16)
	m.Bind(e.strBytesPtrSub)
	m.Load(r2, rRX, e.offRxCageBase)
	unwrap := m.NewLabel()
	notASCII := m.NewLabel()
	notUTF8 := m.NewLabel()
	notThin := m.NewLabel()
	notExtern := m.NewLabel()
	sliceUTF8 := m.NewLabel()
	sliceExtern := m.NewLabel()

	m.Bind(unwrap)
	m.MovRR(r1, r0)
	m.ShiftImm(shiftLeft, r1, 3, true)
	m.Op(aluAdd, r1, r2, true) // r1 = strPtr
	m.LoadU8(r3, r1, e.offHdrKind)
	m.OpImm(aluCmp, r3, e.heapKindFlatASCII, false)
	m.Jcc(condNE, notASCII)
	m.Lea(r0, r1, e.heapStringHdrSize)
	m.JmpReg(r8)

	m.Bind(notASCII)
	m.OpImm(aluCmp, r3, e.heapKindFlatUTF8, false)
	m.Jcc(condNE, notUTF8)
	m.Lea(r0, r1, e.heapFlatUTF8Off)
	m.JmpReg(r8)

	m.Bind(notUTF8)
	m.OpImm(aluCmp, r3, e.heapKindThinString, false)
	m.Jcc(condNE, notThin)
	m.LoadU32(r0, r1, e.offConsLeft)
	m.Jmp(unwrap)

	m.Bind(notThin)
	m.OpImm(aluCmp, r3, e.heapKindExternStr, false)
	m.Jcc(condNE, notExtern)
	m.Load(r0, r1, e.offExternDataPtr)
	m.JmpReg(r8)

	// KindSliceString: Parent is always flat or external.
	m.Bind(notExtern)
	m.LoadU32(r0, r1, e.offSliceParent)
	m.ShiftImm(shiftLeft, r0, 3, true)
	m.Op(aluAdd, r0, r2, true) // r0 = parentPtr
	m.LoadU8(r3, r0, e.offHdrKind)
	m.OpImm(aluCmp, r3, e.heapKindFlatASCII, false)
	m.Jcc(condNE, sliceUTF8)
	m.OpImm(aluAdd, r0, e.heapStringHdrSize, true)
	m.LoadU32(r3, r1, e.offSliceByteOff)
	m.Op(aluAdd, r0, r3, true)
	m.JmpReg(r8)

	m.Bind(sliceUTF8)
	m.OpImm(aluCmp, r3, e.heapKindFlatUTF8, false)
	m.Jcc(condNE, sliceExtern)
	m.OpImm(aluAdd, r0, e.heapFlatUTF8Off, true)
	m.LoadU32(r3, r1, e.offSliceByteOff)
	m.Op(aluAdd, r0, r3, true)
	m.JmpReg(r8)

	m.Bind(sliceExtern)
	m.Load(r0, r0, e.offExternDataPtr)
	m.LoadU32(r3, r1, e.offSliceByteOff)
	m.Op(aluAdd, r0, r3, true)
	m.JmpReg(r8)
}

// emitStrUnits16Ptr emits strUnits16PtrSub: resolves the cached UTF-16 code
// units (*uint16) pointer of a flattened non-ASCII engine-heap string Ref, or
// returns 0 if not cached yet.
// Inputs:  r0=strRef (uint32), r8=return addr.
// Outputs: r0=units16Ptr (or 0), r1=strPtr (unwrapped StringHeader).
// Clobbers: r0, r1, r2, r3. Preserves: rRX, r4..r11.
func (e *emitter) emitStrUnits16Ptr() {
	m := e.m
	m.Align(16)
	m.Bind(e.strUnits16PtrSub)
	m.Load(r2, rRX, e.offRxCageBase)
	unwrap := m.NewLabel()
	notUTF8 := m.NewLabel()
	notSlice := m.NewLabel()
	notExtern := m.NewLabel()
	notThin := m.NewLabel()
	haveRef := m.NewLabel()
	noUnits := m.NewLabel()

	m.Bind(unwrap)
	m.MovRR(r1, r0)
	m.ShiftImm(shiftLeft, r1, 3, true)
	m.Op(aluAdd, r1, r2, true)
	m.LoadU8(r3, r1, e.offHdrKind)
	m.OpImm(aluCmp, r3, e.heapKindFlatUTF8, false)
	m.Jcc(condNE, notUTF8)
	m.LoadU32(r0, r1, e.heapStringHdrSize) // Units16 Ref at +16
	m.Jmp(haveRef)

	m.Bind(notUTF8)
	m.OpImm(aluCmp, r3, e.heapKindSliceStr, false)
	m.Jcc(condNE, notSlice)
	m.LoadU32(r0, r1, e.offSliceUnits16)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condNE, haveRef)
	// Share parent's cached Units16 at UnitOffset without per-slice copies.
	m.LoadU32(r0, r1, e.offSliceParent)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condE, noUnits)
	m.ShiftImm(shiftLeft, r0, 3, true)
	m.Op(aluAdd, r0, r2, true)
	m.LoadU8(r3, r0, e.offHdrKind)
	sliceParentExtern := m.NewLabel()
	sliceParentHaveRef := m.NewLabel()
	m.OpImm(aluCmp, r3, e.heapKindFlatUTF8, false)
	m.Jcc(condNE, sliceParentExtern)
	m.LoadU32(r0, r0, e.heapStringHdrSize)
	m.Jmp(sliceParentHaveRef)
	m.Bind(sliceParentExtern)
	m.OpImm(aluCmp, r3, e.heapKindExternStr, false)
	m.Jcc(condNE, notThin)
	m.LoadU32(r0, r0, e.offExternUnits16)
	m.Bind(sliceParentHaveRef)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condE, noUnits)
	m.ShiftImm(shiftLeft, r0, 3, true)
	m.Op(aluAdd, r0, r2, true)
	m.OpImm(aluAdd, r0, e.heapRawArrayHdr, true)
	m.LoadU32(r3, r1, e.offSliceUnitOff)
	m.ShiftImm(shiftLeft, r3, 1, true)
	m.Op(aluAdd, r0, r3, true)
	m.JmpReg(r8)

	m.Bind(notSlice)
	m.OpImm(aluCmp, r3, e.heapKindExternStr, false)
	m.Jcc(condNE, notExtern)
	m.LoadU32(r0, r1, e.offExternUnits16)
	m.Jmp(haveRef)

	m.Bind(notExtern)
	m.OpImm(aluCmp, r3, e.heapKindThinString, false)
	m.Jcc(condNE, notThin)
	m.LoadU32(r0, r1, e.offConsLeft)
	m.Jmp(unwrap)

	m.Bind(notThin)
	m.MovImm(r0, 0)
	m.JmpReg(r8)

	m.Bind(haveRef)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condE, noUnits)
	m.ShiftImm(shiftLeft, r0, 3, true)
	m.Op(aluAdd, r0, r2, true)
	m.OpImm(aluAdd, r0, e.heapRawArrayHdr, true)
	m.Bind(noUnits)
	m.JmpReg(r8)
}

// emitAllocStr emits allocStrSub: allocates a blank flat ASCII string Ref with
// r0 bytes of inline room past StringHdrSize via inline StickyImmix bump
// allocation from rx.heapBump, falling back to jitRxRefillStrExact when the
// current block/budget runs out or r0 exceeds MaxImmixObjSize - StringHdrSize.
// Inputs:  r0=needRoom (1..maxStringLength), r8=return addr.
// Outputs: r0=strRef (uint32, or 0 on failure).
// Clobbers: r0..r11. Preserves: rRX.
func (e *emitter) emitAllocStr() {
	m := e.m
	m.Align(16)
	m.Bind(e.allocStrSub)
	bumpSlow := m.NewLabel()
	m.OpImm(aluCmp, r0, e.heapMaxImmixObj-e.heapStringHdrSize, true)
	m.Jcc(condA, bumpSlow)
	m.Lea(r1, r0, e.heapStringHdrSize+7)
	m.OpImm(aluAnd, r1, -8, true) // aligned size
	m.Load(r2, rRX, e.offRxHeapBump)
	m.Load(r4, r2, 0) // cur
	m.Load(r5, r2, 8) // lim
	m.Op(aluAdd, r1, r4, true)
	m.Op(aluCmp, r1, r5, true)
	m.Jcc(condA, bumpSlow)
	m.Store(r2, 0, r1)
	m.MovImm(r3, e.heapFlatASCIIHdr0)
	m.Store(r4, 0, r3)
	m.Store32(r4, e.offStrHdrLength, r0)
	m.Store32(r4, e.offStrHdrByteLen, r0)
	m.MovRR(r0, r4)
	m.Load(r3, rRX, e.offRxCageBase)
	m.Op(aluSub, r0, r3, true)
	m.ShiftImm(shiftRight, r0, 3, true)
	m.JmpReg(r8)

	e.rare(func() {
		m.Bind(bumpSlow)
		m.Store(rRX, e.offRxPollRegs+8, r8)
		m.Store(rRX, e.offRxPollRegs+16, r0)
		m.MovImm(r1, uint64(e.refillStrExact))
		afterExact := m.NewLabel()
		m.LeaLabel(r0, afterExact)
		m.Load(r9, rRX, e.offRxRefill)
		m.JmpReg(r9)

		m.Bind(afterExact)
		m.LoadU32(r0, rRX, e.offRxSaveOut)
		m.MovImm(r1, 0)
		m.Store32(rRX, e.offRxSaveOut, r1)
		m.Load(r8, rRX, e.offRxPollRegs+8)
		m.JmpReg(r8)
	})
}

// emitPollStep sets up an entry of pattern code: nativePoll steps for the
// match, as each entry of the matcher's run is given, and a step of the
// routine's poll. A routine's loops make up to millions of matches without
// leaving native code, which is never a safe point, so that the steps the
// matches spend are counted (pollLeft, given nativePoll at the routine's
// entry), one more for each entry, and once they are spent the routine
// calls Go (jitRxRefillPoll), where the goroutine may be preempted and the
// collector stop it, its registers kept across the call in pollRegs, and
// goes on. Nothing of the routine's call changes: a match still has its own
// nativePoll steps, past which it goes to Go whole. It writes r7.
func (e *emitter) emitPollStep() {
	m := e.m
	tmp := e.offRxPollRegs + 8*int32(r8)
	keep, store, back := m.NewLabel(), m.NewLabel(), m.NewLabel()
	m.Store(rRX, tmp, r8)
	m.Load(r7, rRX, e.offNCLeft) // what the last entry left of its steps
	m.MovImm(r8, e.nativePoll+1)
	m.Op(aluSub, r8, r7, true) // its steps, and one for the entry
	m.Load(r7, rRX, e.offRxPollLeft)
	m.Op(aluSub, r7, r8, true)
	spent := m.NewLabel()
	m.Jcc(condLE, spent)
	m.Bind(keep)
	m.Load(r8, rRX, tmp)
	m.Bind(store)
	// The steps spent, once in millions of matches: Go's poll.
	e.rare(func() {
		m.Bind(spent)
		m.Load(r8, rRX, tmp)
		for v := r0; v <= r11; v++ {
			if v != r7 {
				m.Store(rRX, e.offRxPollRegs+8*int32(v), v)
			}
		}
		m.MovImm(r1, uint64(e.refillPoll))
		m.LeaLabel(r0, back)
		m.Load(r8, rRX, e.offRxRefill)
		m.JmpReg(r8)
		m.Bind(back)
		for v := r0; v <= r11; v++ {
			if v != r7 {
				m.Load(v, rRX, e.offRxPollRegs+8*int32(v))
			}
		}
		m.MovImm(r7, e.nativePoll)
		m.Jmp(store)
	})
	m.Store(rRX, e.offRxPollLeft, r7)
	m.MovImm(r7, e.nativePoll)
	m.Store(rRX, e.offNCLeft, r7)
}

// loopKind is how a routine's loop of matches meets a stop
// (emitInterruptSetup): which of the matches its ticks come between.
type loopKind uint8

const (
	loopNone       loopKind = iota // one match: no loop, no tick
	loopAfterFirst                 // a global match's or replace's: a tick before each match but the first
	loopTickFirst                  // a split's: a tick before each search, the first too
	loopIfGlobal                   // a replace's, r9 its flags: loopAfterFirst where global, else loopNone
)

// emitInterruptSetup sets a routine up for a runtime that can be
// interrupted -- an abort channel, or a context that can be cancelled (not
// nil, Background or TODO). Inline, it only finds whether the runtime can
// be: what follows, out of line (emitCold), goes to Go at once where the
// runtime is stopped already, and marks rx.saveFlag (and r7 where
// flagInR7) with flagHasInt, so that the global loops tick between their
// matches (emitLoopTick). The matches' steps are nativePoll an entry, as
// where the runtime cannot be interrupted: a match past them goes to Go,
// whose matcher asks the check, and a loop's ticks ask it between matches.
//
// A loop of matches reads a test's switch there, once (jitTestConfig's
// rxStop, the count of matches after which the runtime is to find a stop
// and one, Runtime.regexpLoopStop's in Go): it sets the interrupt counter
// so that its tick after that many matches makes the check, or, where the
// count is 0, goes to Go, which stops the loop before its first match. It
// expects r2 = rt (and r9 the flags for loopIfGlobal), and writes r6 and r8
// (and r7 where flagInR7).
func (e *emitter) emitInterruptSetup(flagInR7 bool, loop loopKind) {
	m := e.m
	noInt := m.NewLabel()
	hasInt := m.NewLabel()
	m.Load(r8, r2, e.offRTAbort)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condNE, hasInt)
	m.Load(r6, r2, e.offRTCtxDone) // the context's Done(), nil where it never ends
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condNE, hasInt)
	m.Bind(noInt)
	bail := e.bail
	e.cold = append(e.cold, func() {
		m.Bind(hasInt)
		m.Load(r8, r2, e.offRTStopped)
		m.Op(aluTest, r8, r8, true)
		m.Jcc(condNE, bail)
		if flagInR7 {
			m.OpImm(aluOr, r7, flagHasInt, false)
			m.Store(rRX, e.offRxSaveFlag, r7)
		} else {
			m.Load(r8, rRX, e.offRxSaveFlag)
			m.OpImm(aluOr, r8, flagHasInt, false)
			m.Store(rRX, e.offRxSaveFlag, r8)
		}
		if loop != loopNone {
			if loop == loopIfGlobal {
				m.OpImm(aluTest, r9, e.flagGlobal, false)
				m.Jcc(condE, noInt)
			}
			m.Load(r8, r2, e.offRTRxStop)
			m.OpImm(aluCmp, r8, 0, true)
			m.Jcc(condE, noInt)
			m.OpImm(aluCmp, r8, 1, true)
			m.Jcc(condE, bail)
			if loop != loopTickFirst {
				m.OpImm(aluSub, r8, 1, true)
			}
			m.Store(r2, e.offRTIntCtr, r8)
		}
		m.Jmp(noInt)
	})
}

// emitStopped is where a global loop's tick or poll that found the
// runtime stopped goes: the routine goes to Go with flagStopped in
// rx.saveFlag, its matches so far where Go reads them (rx.saveCount,
// rx.savePos, rx.lastCaps, rx.saveHasLast), and the leaf commits what Go's
// loop would have of them -- lastIndex and the legacy statics of the last
// -- before it returns the stop (jitRxStopped). A replace's matches are in
// the spans, which going to Go may give back: its last is copied to
// rx.lastCaps first (fromSpans).
func (e *emitter) emitStopped(fromSpans bool) {
	m := e.m
	if fromSpans {
		none := m.NewLabel()
		m.Load(r0, rRX, e.offRxSaveCnt)
		m.Op(aluTest, r0, r0, true)
		m.Jcc(condE, none)
		m.Load(r8, rRX, e.offRxSaveWid)
		m.Load(r1, rRX, e.offRxSaveIdx)
		m.Op(aluSub, r1, r8, true)
		m.ShiftImm(shiftLeft, r1, 3, true)
		m.Load(r0, rRX, e.offRxSpansPtr)
		m.Op(aluAdd, r0, r1, true) // the last match's first slot
		m.Lea(r1, rRX, e.offRxLastCaps)
		cp := m.NewLabel()
		e.loop(cp)
		m.Load(r2, r0, 0)
		m.Store(r1, 0, r2)
		m.OpImm(aluAdd, r0, 8, true)
		m.OpImm(aluAdd, r1, 8, true)
		m.OpImm(aluSub, r8, 1, true)
		m.OpImm(aluCmp, r8, 0, true)
		m.Jcc(condG, cp)
		m.Bind(none)
	}
	m.Load(r0, rRX, e.offRxSaveFlag)
	m.OpImm(aluOr, r0, flagStopped, false)
	m.Store(rRX, e.offRxSaveFlag, r0)
	m.Jmp(e.bail)
}

// emitLoopTick is Runtime.tick between the matches of a global replace,
// a global match and a split, where flagHasInt is set: inline only the
// flag's test, and out of line (emitCold) the counter decremented and,
// where it runs out, the check (jitRxRefillTick), after which a runtime
// stopped has the routine go to Go (e.stopTo). afterFirst skips the tick
// before the first match, as the replace's loop in Go does
// (jitReplaceMatches). Where the counter has not run out it writes r6, r7
// and r8; after the check it loads r4 (the subject), r3 (its length), r11
// (rx.savePos) and, where reloadSubjPtr, r2 (subj.s) again, the call of Go
// having kept none of them.
func (e *emitter) emitLoopTick(afterFirst, reloadSubjPtr bool) {
	m := e.m
	tick, tickDone := m.NewLabel(), m.NewLabel()
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.OpImm(aluTest, r7, flagHasInt, false)
	m.Jcc(condNE, tick)
	m.Bind(tickDone)
	stopTo := e.stopTo
	e.cold = append(e.cold, func() {
		m.Bind(tick)
		if afterFirst {
			m.Load(r8, rRX, e.offRxSaveCnt)
			m.Op(aluTest, r8, r8, true)
			m.Jcc(condE, tickDone)
		}
		m.Load(r6, rRX, e.offRxRT)
		m.Load(r8, r6, e.offRTIntCtr)
		m.OpImm(aluSub, r8, 1, true)
		m.Store(r6, e.offRTIntCtr, r8)
		m.OpImm(aluCmp, r8, 0, true)
		m.Jcc(condG, tickDone)
		m.MovImm(r1, uint64(e.refillTick))
		afterTick := m.NewLabel()
		m.LeaLabel(r0, afterTick)
		m.Load(r8, rRX, e.offRxRefill)
		m.JmpReg(r8)
		m.Bind(afterTick)
		m.Load(r6, rRX, e.offRxRT)
		m.Load(r8, r6, e.offRTStopped)
		m.Op(aluTest, r8, r8, true)
		m.Jcc(condNE, stopTo)
		m.Load(r4, rRX, e.offRxSaveSubj)
		if reloadSubjPtr {
			m.MovRR(r0, r4)
			retBytes := m.NewLabel()
			m.LeaLabel(r8, retBytes)
			m.Jmp(e.strBytesPtrSub)
			m.Bind(retBytes)
			m.MovRR(r2, r0)
			m.LoadU32(r3, r1, e.offStrHdrLength)
		} else {
			e.emitRefToPtr(r1, r4, r8)
			m.LoadU32(r3, r1, e.offStrHdrLength)
		}
		m.Load(r11, rRX, e.offRxSavePos)
		m.Jmp(tickDone)
	})
}

// emitCold lays the code the routines put off their paths (e.cold, rare),
// after every routine: each routine's hot code is one run, and the rare
// code all lies after every run, so that what the matches run is laid by
// itself, as mir's cold closures lay the JIT's. Code that cold code puts
// off in turn is laid after it.
func (e *emitter) emitCold() {
	e.laysCold = true
	for len(e.cold) > 0 {
		cold := e.cold
		e.cold = nil
		for _, f := range cold {
			f()
		}
	}
	e.laysCold = false
}

// loop binds l, the head of a loop, at the start of a 64-byte line in the
// routines' hot code, so that a loop shorter than a line is decoded from
// one line and a longer one from as few as it spans. Where the code before
// runs into the head, the padding is NOPs (flowMasm), which each entry
// runs, not a jump over them. The cold code's loops are laid where they
// fall.
func (e *emitter) loop(l label) {
	if !e.laysCold {
		e.m.Align(64)
	}
	e.m.Bind(l)
}

// rare puts f's code off its routine's path, to be laid after every
// routine (emitCold), with the emitter's state as it is where the path
// leaves for it: a path the routines rarely take -- a call of Go, a pattern
// or subject of a kind they meet seldom, a stop -- reached by a branch of
// the hot code, which f's code ends by jumping back from or leaving.
func (e *emitter) rare(f func()) {
	stopTo := e.stopTo
	e.cold = append(e.cold, func() {
		was := e.stopTo
		e.stopTo = stopTo
		f()
		e.stopTo = was
	})
}

// emitLoadGroupsLayout loads *groupsLayout for rx.saveRec's pattern from
// re.core.annex into rx.saveGL and r0, calling jitRxRefillGroupsLayout if not
// yet initialized for this runtime, and bailing if missing (or if needShape &&
// gl.shape == nil). Preserves rRX; clobbers r0..r11.
func (e *emitter) emitLoadGroupsLayout(needShape bool) {
	m := e.m
	miss := m.NewLabel()
	ok := m.NewLabel()
	check := func(fail label) {
		m.Load(r2, rRX, e.offRxSaveRd)
		m.Load(r2, r2, e.offRdRe)
		m.Load(r2, r2, 0) // *regexp.core
		m.Load(r3, r2, e.annexOffset)
		m.Load(r4, rRX, e.offRxAnnexType)
		m.Op(aluCmp, r3, r4, true)
		m.Jcc(condNE, fail)
		m.Load(r3, r2, e.annexOffset+8) // *regexpAnnex
		m.Op(aluTest, r3, r3, true)
		m.Jcc(condE, fail)
		m.Load(r4, r3, e.offAnnexR)
		m.Load(r5, rRX, e.offRxRT)
		m.Op(aluCmp, r4, r5, true)
		m.Jcc(condNE, fail)
		m.Load(r0, r3, e.offAnnexGrp) // *groupsLayout
		m.Op(aluTest, r0, r0, true)
		m.Jcc(condE, fail)
		if needShape {
			m.Load(r4, r0, e.offGLShape)
			m.Op(aluTest, r4, r4, true)
			m.Jcc(condE, fail)
			m.LoadU32(r4, r4, e.offShapeRecID)
			m.Op(aluTest, r4, r4, false)
			m.Jcc(condE, fail)
		}
	}
	check(miss)
	e.rare(func() {
		m.Bind(miss)
		m.MovImm(r1, uint64(e.refillGroupsLayout))
		afterGL := m.NewLabel()
		m.LeaLabel(r0, afterGL)
		m.Load(r8, rRX, e.offRxRefill)
		m.JmpReg(r8)
		m.Bind(afterGL)
		check(e.bail)
		m.Jmp(ok)
	})
	m.Bind(ok)
	m.Store(rRX, e.offRxSaveGL, r0)
}

// emitExecTest emits both RoutineExec and RoutineTest and returns their
// code offsets.
func (e *emitter) emitExecTest() (code []byte, offs []uint32, err error) {
	m := e.m
	lExec := m.NewLabel()
	lTest := m.NewLabel()
	lReplace := m.NewLabel()
	lReplaceAll := m.NewLabel()
	lMatch := m.NewLabel()
	lSplit := m.NewLabel()
	lSearch := m.NewLabel()
	common := m.NewLabel()
	e.bailEarly = m.NewLabel()
	e.bail = m.NewLabel()
	e.stopTo = e.bail
	e.returnMiss = m.NewLabel()
	e.returnHit = m.NewLabel()
	e.giveAndReturn = m.NewLabel()
	e.rememberObjSlow = m.NewLabel()
	e.elemBarrierSlow = m.NewLabel()
	e.strBytesPtrSub = m.NewLabel()
	e.strUnits16PtrSub = m.NewLabel()
	e.allocStrSub = m.NewLabel()
	e.scanLitSub = m.NewLabel()
	e.scanLitWideSub = m.NewLabel()
	e.scanLitUnitsSub = m.NewLabel()
	e.scanFoldSub = m.NewLabel()
	e.scanFoldWideSub = m.NewLabel()
	e.copyBytesSub = m.NewLabel()
	e.utf16UnitToByteSub = m.NewLabel()
	e.countUTF16UnitsSub = m.NewLabel()
	e.checkSegUTF16Sub = m.NewLabel()
	e.fillArrAndReturn = m.NewLabel()
	e.execFromMatch = m.NewLabel()
	e.returnEmptyArr = m.NewLabel()
	e.afterNativeA = m.NewLabel()

	// Entry 0: RegExp.prototype.exec (flag = 0)
	m.Bind(lExec)
	m.MovImm(r7, 0)
	m.Jmp(common)

	// Entry 1: RegExp.prototype.test (flag = flagTest)
	m.Align(16)
	m.Bind(lTest)
	m.MovImm(r7, flagTest)

	// ------------------------------------------------------------------
	// Common entry: rRX = ctx, r0 = back, r1 = st, r7 = initial flags
	// ------------------------------------------------------------------
	m.Bind(common)
	// Fast check for live exec on non-ASCII / rope / non-string subjects
	// before touching Runtime/jitRegExpScratch (0 stores on bailEarly).
	notLiveExec := m.NewLabel()
	m.OpImm(aluTest, r7, flagTest, false)
	m.Jcc(condNE, notLiveExec)
	m.LoadU8(r8, r1, e.offStUnused)
	m.Op(aluTest, r8, r8, false)
	m.Jcc(condE, notLiveExec)
	m.OpImm(aluOr, r7, flagUnused, false)
	m.Bind(notLiveExec)

	m.Load(r2, rRX, e.offCtxHost) // r2 = *Runtime
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, e.bailEarly)
	m.Load(r3, r2, e.offRTMeter)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, e.bailEarly)
	m.Load(r3, r2, e.offRTGoWork)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, e.bailEarly)
	m.Load(r3, r2, e.offRTJIT) // r3 = *jitState
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, e.bailEarly)
	m.Load(r4, r3, e.offJITRx) // r4 = *jitRegExpScratch
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condE, e.bailEarly)
	m.Load(r5, r2, e.offRTRealm) // r5 = *Realm
	m.Load(r6, r5, e.offRealmRx) // r6 = *jitRegExpRealm
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condE, e.bailEarly)

	// Switch rRX to *jitRegExpScratch (r4) and save caller registers.
	m.Store(r4, e.offRxSaveCtx, rRX)
	m.Store(r4, e.offRxSaveSt, r1)
	m.Store(r4, e.offRxSaveBack, r0)
	m.MovRR(r9, rRX) // r9 = ctx
	m.MovRR(rRX, r4) // rRX = *jitRegExpScratch
	m.StoreImm(rRX, e.offNCLeft, int32(e.nativePoll))
	m.StoreImm(rRX, e.offRxPollLeft, int32(e.nativePoll))

	// Check receiver GoArgs[1] is Object, arg0 GoArgs[2] is flat String.
	m.Load(r8, r9, e.offCtxGoArgs+16)
	e.emitCheckTagRef(r3, r8, r10, e.objectBits, e.bail) // r3 = o (Object Ref)
	m.Store(rRX, e.offRxSaveRec, r3)

	m.Load(r8, r9, e.offCtxGoArgs+32)
	e.emitCheckTagRef(r4, r8, r10, e.stringBits, e.bail) // r4 = subj (String Ref)
	e.emitUnwrapThinStr(r4, r8, r10)                     // r8 = subjPtr, r10 = Kind
	m.Store(rRX, e.offRxSaveSubj, r4)
	m.Store(rRX, e.offRxSaveFlag, r7)

	// Flatten rope subject in place via refill stub if Kind == KindConsString.
	subjFlat := m.NewLabel()
	m.OpImm(aluCmp, r10, e.heapKindConsString, false)
	subjPrep := m.NewLabel()
	m.Jcc(condE, subjPrep)
	e.rare(func() {
		m.Bind(subjPrep)
		m.MovImm(r1, uint64(e.refillPrepSubj))
		afterPrepExec := m.NewLabel()
		m.LeaLabel(r0, afterPrepExec)
		m.Load(r8, rRX, e.offRxRefill)
		m.JmpReg(r8)
		m.Bind(afterPrepExec)
		m.Load(r2, rRX, e.offRxRT)
		m.Load(r3, rRX, e.offRxSaveRec)
		m.Load(r4, rRX, e.offRxSaveSubj)
		e.emitUnwrapThinStr(r4, r8, r10)
		m.Store(rRX, e.offRxSaveSubj, r4)
		m.OpImm(aluCmp, r10, e.heapKindConsString, false)
		m.Jcc(condE, e.bail)
		m.Load(r5, r2, e.offRTRealm)
		m.Load(r6, r5, e.offRealmRx)
		m.Load(r7, rRX, e.offRxSaveFlag)
		m.Jmp(subjFlat)
	})
	m.Bind(subjFlat)
	// Cache flattened subjPtr in saveStrs (unused until fillLoop) to avoid
	// recomputing cageBase + (subjRef << 3) across ASCII/Length/BytesPtr checks.
	m.Store(rRX, e.offRxSaveStrs, r8)

	// Fast RegExp shape check: o.Aux32 == rxRealm.initShapeID && rd.realm != nil.
	e.emitRefToPtr(r9, r3, r10) // r9 = oPtr (ExoticHeader)
	m.LoadU32(r10, r6, e.offRxRealmInitID)
	m.Op(aluTest, r10, r10, false)
	m.Jcc(condE, e.bail)
	m.LoadU32(r8, r9, e.offHdrAux32)
	m.Op(aluCmp, r8, r10, false)
	m.Jcc(condNE, e.bail)
	// Cache o.Vals PropStore ptr in saveVals and *regexpData in saveRd while
	// r9 = oPtr is live, avoiding repeat Ref->ptr / externTable lookups.
	m.LoadU32(r8, r9, e.offObjHdrVals)
	e.emitRefToPtr(r8, r8, r10)
	m.Store(rRX, e.offRxSaveVals, r8)
	e.emitLoadRegExpData(r11, r9, r8, e.bail) // r11 = *regexpData
	m.Store(rRX, e.offRxSaveRd, r11)
	m.Load(r8, r11, e.offRdRealm)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, e.bail)

	// For test: require RegExp.prototype.shape.pristine != 0 (execIsBuiltin).
	protoOK := m.NewLabel()
	m.OpImm(aluTest, r7, flagTest, false)
	m.Jcc(condE, protoOK)
	e.emitCheckRegexpProtoPristine(r8, r10, e.bail)
	m.Bind(protoOK)

	// Load re = rd.re, core = *re, fast = core + fastOffset.
	m.Load(r8, r11, e.offRdRe)
	m.Load(r8, r8, 0)
	m.Lea(r10, r8, e.fastOffset) // r10 = *regexp.NativeFast
	m.Store(rRX, e.offRxSaveFast, r10)

	// Check groupCount, counters, emptyChecks bounds.
	m.LoadU32(r8, r10, e.offFastGrpCnt)
	m.OpImm(aluAdd, r8, 1, true) // n = groupCount + 1
	m.OpImm(aluCmp, r8, e.capMax/2, true)
	m.Jcc(condA, e.bail)
	m.Store(rRX, e.offRxSaveN, r8)

	m.LoadU32(r8, r10, e.offFastCounters)
	m.OpImm(aluCmp, r8, 32, false)
	m.Jcc(condA, e.bail)
	m.LoadU32(r8, r10, e.offFastEmptyChk)
	m.OpImm(aluCmp, r8, 32, false)
	m.Jcc(condA, e.bail)

	// Check subj.Aux16 & StrFlagASCII -> flagWide.
	isASCII := m.NewLabel()
	m.Load(r9, rRX, e.offRxSaveStrs) // cached subjPtr
	m.LoadU16(r8, r9, e.offHdrAux16)
	m.OpImm(aluTest, r8, e.strFlagASCII, false)
	m.Jcc(condNE, isASCII)
	m.OpImm(aluOr, r7, flagWide, false)
	m.Store(rRX, e.offRxSaveFlag, r7)
	// Materialize UTF-16 code units (Units16) if not yet cached.
	m.LoadU32(r8, r9, e.offStrHdrLength)
	m.Op(aluTest, r8, r8, false)
	m.Jcc(condE, isASCII)
	m.MovRR(r0, r4)
	retU16Check := m.NewLabel()
	m.LeaLabel(r8, retU16Check)
	m.Jmp(e.strUnits16PtrSub)
	m.Bind(retU16Check)
	m.Op(aluTest, r0, r0, true)
	widePrep := m.NewLabel()
	m.Jcc(condE, widePrep)
	// Restore r2=rt, r3=recRef, r4=subjRef, r5=realm, r7=flag, r10=fast (r2/r3 clobbered by strUnits16PtrSub).
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r3, rRX, e.offRxSaveRec)
	m.Jmp(isASCII)
	e.rare(func() {
		m.Bind(widePrep)
		m.MovImm(r1, uint64(e.refillPrepSubj))
		afterWidePrep := m.NewLabel()
		m.LeaLabel(r0, afterWidePrep)
		m.Load(r8, rRX, e.offRxRefill)
		m.JmpReg(r8)
		m.Bind(afterWidePrep)
		m.Load(r4, rRX, e.offRxSaveSubj)
		e.emitUnwrapThinStr(r4, r8, r10)
		m.Store(rRX, e.offRxSaveSubj, r4)
		m.Store(rRX, e.offRxSaveStrs, r8)
		m.MovRR(r0, r4)
		retU16After := m.NewLabel()
		m.LeaLabel(r8, retU16After)
		m.Jmp(e.strUnits16PtrSub)
		m.Bind(retU16After)
		m.Op(aluTest, r0, r0, true)
		m.Jcc(condE, e.bail)
		m.Load(r2, rRX, e.offRxRT)
		m.Load(r3, rRX, e.offRxSaveRec)
		m.Load(r5, r2, e.offRTRealm)
		m.Load(r7, rRX, e.offRxSaveFlag)
		m.Load(r10, rRX, e.offRxSaveFast)
		m.Jmp(isASCII)
	})
	m.Bind(isASCII)

	// Entry point shared by non-global RoutineMatch (r2=rt, r3=recRef, r4=subjRef,
	// r5=realm, r7=flag, r10=fast; saveRec/saveSubj/saveFast/saveN/saveStrs/saveRunAt stored).
	m.Bind(e.execFromMatch)

	// Live exec on /d (hasIndices) bails before matching to avoid double-matching.
	// Named groups load groupsLayout eagerly (bailing only if gl.shape == nil or unrecorded).
	liveShapeOK := m.NewLabel()
	m.OpImm(aluTest, r7, flagTest|flagUnused, false)
	m.Jcc(condNE, liveShapeOK)
	m.LoadU32(r8, r10, e.offFastFlags)
	m.OpImm(aluTest, r8, e.flagHasIdx, false)
	m.Jcc(condNE, e.bail)
	m.LoadU8(r8, r10, e.offFastHasNamed)
	m.Op(aluTest, r8, r8, false)
	m.Jcc(condE, liveShapeOK)
	e.emitLoadGroupsLayout(false)
	// Bound named-group count to 64 (matches jitRxRefillGrpAlloc); for 1..8
	// names require the shared template gl.shape != nil with recordID != 0.
	m.Load(r8, r0, e.offGLRawNames+8)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, e.bail)
	m.OpImm(aluCmp, r8, 64, true)
	m.Jcc(condA, e.bail)
	grpShapeOK := m.NewLabel()
	m.OpImm(aluCmp, r8, e.groupsPoolMax, true)
	m.Jcc(condA, grpShapeOK)
	m.Load(r9, r0, e.offGLShape)
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, e.bail)
	m.LoadU32(r9, r9, e.offShapeRecID)
	m.Op(aluTest, r9, r9, false)
	m.Jcc(condE, e.bail)
	m.Bind(grpShapeOK)
	// Reload live registers clobbered by emitLoadGroupsLayout.
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r3, rRX, e.offRxSaveRec)
	m.Load(r4, rRX, e.offRxSaveSubj)
	m.Load(r5, r2, e.offRTRealm)
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Bind(liveShapeOK)

	// Interrupt / deadline check: if r.abort or r.ctxDone is not nil, go to
	// Go where the runtime is stopped already.
	e.emitInterruptSetup(true, loopNone)

	// Check lastIndex (o.Vals[0]) is a number (num < numberLimit).
	m.Load(r8, rRX, e.offRxSaveVals)
	m.Load(r11, r8, 0) // r11 = lastIndex Value bits
	m.MovImm(r8, e.numberLimit)
	m.Op(aluCmp, r11, r8, true)
	m.Jcc(condAE, e.bail)

	// Check flags & (Global | Sticky) -> flagStateful, compute start.
	m.LoadU32(r9, r10, e.offFastFlags) // r9 = fast.Flags
	notStateful := m.NewLabel()
	haveStart := m.NewLabel()
	m.OpImm(aluTest, r9, e.flagGlobal|e.flagSticky, false)
	m.Jcc(condE, notStateful)

	m.OpImm(aluOr, r7, flagStateful, false)
	m.Store(rRX, e.offRxSaveFlag, r7)

	// ToLength(lastIndex) clamped to maxStringLength + 1:
	liZero := m.NewLabel()
	liClamp := m.NewLabel()
	m.MovGPRToF(f0, r11)
	m.FCmpLEZeroOrNaN(f0, liZero)
	m.MovImm(r8, math.Float64bits(float64(e.maxStrLen)))
	m.MovGPRToF(f1, r8)
	m.FCmpGT(f0, f1, liClamp)
	m.CvtFToI64Trunc(r11, f0) // r11 = start in [0, maxStringLength]
	m.Jmp(haveStart)

	m.Bind(liZero)
	m.MovImm(r11, 0)
	m.Jmp(haveStart)

	m.Bind(liClamp)
	m.MovImm(r11, e.maxStrLen+1)
	m.Jmp(haveStart)

	m.Bind(notStateful)
	m.Store(rRX, e.offRxSaveFlag, r7)
	m.MovImm(r11, 0)

	m.Bind(haveStart)
	// r11 = start, r4 = subjRef, r5 = realm, r7 = saveFlag, r9 = fast.Flags, r10 = fast.
	m.Load(r8, rRX, e.offRxSaveStrs)     // cached subjPtr
	m.LoadU32(r8, r8, e.offStrHdrLength) // r8 = subj.Length
	m.Op(aluCmp, r11, r8, true)
	inRange := m.NewLabel()
	m.Jcc(condBE, inRange)
	// start > subj.Length: reset lastIndex = 0 and return miss!
	m.Load(r3, rRX, e.offRxSaveVals) // cached o.Vals ptr
	m.StoreImm(r3, 0, 0)
	m.Jmp(e.returnMiss)

	m.Bind(inRange)
	// KI-39: if wide && (flags & FlagUnicode) && start > 0 && start < subj.Length:
	// if u16[start] is low surrogate (0xDC00..0xDFFF) && u16[start-1] is high (0xD800..0xDBFF): start--.
	pairDone := m.NewLabel()
	m.OpImm(aluTest, r7, flagWide, false)
	m.Jcc(condE, pairDone)
	m.OpImm(aluTest, r9, e.flagUnicode, false)
	m.Jcc(condE, pairDone)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, pairDone)
	m.Op(aluCmp, r11, r8, true)
	m.Jcc(condAE, pairDone)
	m.MovRR(r0, r4)
	retPairU16 := m.NewLabel()
	m.LeaLabel(r8, retPairU16)
	m.Jmp(e.strUnits16PtrSub)
	m.Bind(retPairU16)
	m.LoadU32(r8, r1, e.offStrHdrLength) // restore r8 = subjLen
	m.LoadIdx16(r1, r0, r11)             // u16[start]
	m.OpImm(aluAnd, r1, 0xFC00, false)
	m.OpImm(aluCmp, r1, 0xDC00, false)
	m.Jcc(condNE, pairDone)
	m.Lea(r2, r11, -1)
	m.LoadIdx16(r1, r0, r2) // u16[start-1]
	m.OpImm(aluAnd, r1, 0xFC00, false)
	m.OpImm(aluCmp, r1, 0xD800, false)
	m.Jcc(condNE, pairDone)
	m.OpImm(aluSub, r11, 1, true)
	m.Bind(pairDone)
	m.Store(rRX, e.offRxSaveStt, r11)

	// Prepare target capture buffer: realm.legacyRegExp.bufs[which ^ 1].
	m.LoadU8(r0, r5, e.offRealmLegWh)
	m.OpImm(aluXor, r0, 1, false)
	m.Store(rRX, e.offRxSaveWh, r0)
	// Slice header is 24 bytes: offset = target * 24. Check cap(bufs[target]) >= 2*n.
	m.ImulImm(r1, r0, 24)
	m.Lea(r2, r5, e.offRealmLegBuf)
	m.Op(aluAdd, r2, r1, true) // r2 = &realm.legacyRegExp.bufs[target]
	m.Load(r0, r2, 16)         // cap(bufs[target])
	m.Load(r1, rRX, e.offRxSaveN)
	m.ShiftImm(shiftLeft, r1, 1, true) // 2 * n
	m.Op(aluCmp, r0, r1, true)
	m.Jcc(condB, e.bail)
	m.Load(r0, r2, 0) // r0 = unsafe.SliceData(bufs[target])
	m.Store(rRX, e.offRxSaveCaps, r0)

	// ------------------------------------------------------------------
	// Match dispatch: ASCII vs UTF-16
	// At this point: r4 = subjRef, r7 = saveFlag, r8 = subjLen, r9 = fast.Flags,
	// r10 = fast, r11 = start, r0 = capsPtr.
	// ------------------------------------------------------------------
	matchHit := m.NewLabel()
	matchMiss := m.NewLabel()
	wideMatch := m.NewLabel()

	m.OpImm(aluTest, r7, flagWide, false)
	m.Jcc(condNE, wideMatch)

	// ==== ASCII match ====
	// Use cached subjPtr from rx.saveStrs (inline FlatASCII -> subjPtr + 16;
	// r8 already holds subjLen).
	m.Load(r1, rRX, e.offRxSaveStrs)
	m.LoadU8(r2, r1, e.offHdrKind)
	asciiBytesSlow := m.NewLabel()
	asciiBytesDone := m.NewLabel()
	m.OpImm(aluCmp, r2, e.heapKindFlatASCII, false)
	m.Jcc(condNE, asciiBytesSlow)
	m.Lea(r2, r1, e.heapStringHdrSize) // r2 = subjBytesPtr
	m.MovRR(r3, r8)                    // r3 = subjLen
	m.Bind(asciiBytesDone)
	e.rare(func() {
		m.Bind(asciiBytesSlow)
		m.MovRR(r0, r4)
		retSlowBytes := m.NewLabel()
		m.LeaLabel(r8, retSlowBytes)
		m.Jmp(e.strBytesPtrSub)
		m.Bind(retSlowBytes)
		m.MovRR(r2, r0)
		m.LoadU32(r3, r1, e.offStrHdrLength)
		m.Load(r0, rRX, e.offRxSaveCaps)
		m.Jmp(asciiBytesDone)
	})
	m.LoadU8(r1, r10, e.offFastKind)

	// Kind == ClassASCII (works for both sticky and non-sticky!)
	notClass := m.NewLabel()
	m.OpImm(aluCmp, r1, e.kindClassA, false)
	m.Jcc(condNE, notClass)
	// end = subjLen; if sticky && start < end { end = start + 1 }
	m.MovRR(r4, r3) // r4 = end
	classNotSticky := m.NewLabel()
	m.OpImm(aluTest, r9, e.flagSticky, false)
	m.Jcc(condE, classNotSticky)
	m.Lea(r5, r11, 1)
	m.Op(aluCmp, r5, r4, true)
	m.Jcc(condAE, classNotSticky)
	m.MovRR(r4, r5)
	m.Bind(classNotSticky)
	m.Load(r5, r10, e.offFastClsBits)   // b0
	m.Load(r6, r10, e.offFastClsBits+8) // b1
	m.MovRR(r7, r11)                    // i = start
	clsLoop := m.NewLabel()
	clsHit := m.NewLabel()
	clsHi := m.NewLabel()
	clsNext := m.NewLabel()
	e.loop(clsLoop)
	m.Op(aluCmp, r7, r4, true)
	m.Jcc(condAE, matchMiss)
	m.LoadIdx8(r1, r2, r7) // u = subjPtr[i] (r1 = RCX for ShiftReg!)
	m.OpImm(aluCmp, r1, 64, false)
	m.Jcc(condAE, clsHi)
	m.MovImm(r8, 1)
	m.ShiftReg(shiftLeft, r8, r1, true)
	m.Op(aluTest, r5, r8, true)
	m.Jcc(condNE, clsHit)
	m.Jmp(clsNext)
	m.Bind(clsHi)
	m.OpImm(aluSub, r1, 64, false)
	m.MovImm(r8, 1)
	m.ShiftReg(shiftLeft, r8, r1, true)
	m.Op(aluTest, r6, r8, true)
	m.Jcc(condNE, clsHit)
	m.Bind(clsNext)
	m.OpImm(aluAdd, r7, 1, true)
	m.Jmp(clsLoop)
	m.Bind(clsHit)
	m.Store(r0, 0, r7)
	m.OpImm(aluAdd, r7, 1, true)
	m.Store(r0, 8, r7)
	m.Jmp(matchHit)

	// Non-sticky literal fast kinds:
	m.Bind(notClass)
	asciiNative := m.NewLabel()
	m.OpImm(aluTest, r9, e.flagSticky, false)
	m.Jcc(condNE, asciiNative)

	// Kind == LitNonASCII -> always miss on ASCII
	m.OpImm(aluCmp, r1, e.kindLitNonA, false)
	m.Jcc(condE, matchMiss)

	// Kind == LitASCII
	notLitA := m.NewLabel()
	m.OpImm(aluCmp, r1, e.kindLitASCII, false)
	m.Jcc(condNE, notLitA)
	m.Load(r6, r10, e.offFastLitLen)
	m.Op(aluTest, r6, r6, true)
	litNonEmpty := m.NewLabel()
	m.Jcc(condNE, litNonEmpty)
	// Empty literal: matches (start, start) immediately.
	m.Store(r0, 0, r11)
	m.Store(r0, 8, r11)
	m.Jmp(matchHit)
	m.Bind(litNonEmpty)
	m.MovRR(r4, r11) // from = start
	m.Load(r5, r10, e.offFastLitPtr)
	m.LoadU32(r7, r10, e.offFastLitRare)
	litRet := m.NewLabel()
	m.LeaLabel(r8, litRet)
	m.Jmp(e.scanLitSub)
	m.Bind(litRet)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, matchMiss)
	m.Load(r1, rRX, e.offRxSaveCaps)
	m.Store(r1, 0, r0)
	m.Op(aluAdd, r0, r6, true)
	m.Store(r1, 8, r0)
	m.Jmp(matchHit)

	// Kind == FoldASCII
	m.Bind(notLitA)
	m.OpImm(aluCmp, r1, e.kindFoldA, false)
	m.Jcc(condNE, asciiNative)
	m.MovRR(r4, r11)
	m.Load(r5, r10, e.offFastLitPtr)
	m.Load(r6, r10, e.offFastLitLen)
	m.LoadU32(r7, r10, e.offFastLitRare)
	foldRet := m.NewLabel()
	m.LeaLabel(r8, foldRet)
	m.Jmp(e.scanFoldSub)
	m.Bind(foldRet)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, matchMiss)
	m.Load(r1, rRX, e.offRxSaveCaps)
	m.Store(r1, 0, r0)
	m.Op(aluAdd, r0, r6, true)
	m.Store(r1, 8, r0)
	m.Jmp(matchHit)

	// ==== ASCII compiled pattern code ====
	// r2 = subjPtr, r3 = subjLen, r9 = fast.Flags, r10 = fast, r11 = start, r0 = capsPtr
	m.Bind(asciiNative)
	// Effective sticky: 1 if FlagSticky or Anchored != 0.
	m.MovImm(r4, 0) // r4 = effSticky
	notSt := m.NewLabel()
	m.OpImm(aluTest, r9, e.flagSticky, false)
	m.Jcc(condE, notSt)
	m.MovImm(r4, 1)
	m.Bind(notSt)

	// Anchored check (prog.anchored):
	notAnch := m.NewLabel()
	m.LoadU8(r5, r10, e.offFastAnchored)
	m.Op(aluTest, r5, r5, false)
	m.Jcc(condE, notAnch)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condNE, matchMiss) // anchored && start != 0 -> miss!
	m.MovImm(r4, 1)          // effSticky = 1
	m.OpImm(aluCmp, r5, 2, false)
	m.Jcc(condNE, notAnch)
	// Anchored == 2: check first unit against ClassBits.
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, matchMiss)
	m.LoadU8(r1, r2, 0) // r1 = subjPtr[0] (RCX)
	anchHi := m.NewLabel()
	m.OpImm(aluCmp, r1, 64, false)
	m.Jcc(condAE, anchHi)
	m.Load(r6, r10, e.offFastClsBits)
	m.MovImm(r7, 1)
	m.ShiftReg(shiftLeft, r7, r1, true)
	m.Op(aluTest, r6, r7, true)
	m.Jcc(condE, matchMiss)
	m.Jmp(notAnch)
	m.Bind(anchHi)
	m.OpImm(aluSub, r1, 64, false)
	m.Load(r6, r10, e.offFastClsBits+8)
	m.MovImm(r7, 1)
	m.ShiftReg(shiftLeft, r7, r1, true)
	m.Op(aluTest, r6, r7, true)
	m.Jcc(condE, matchMiss)
	m.Bind(notAnch)

	// Required literal BEFORE ASCIICode check: patterns whose required
	// literal is absent miss natively even before native pattern code is made.
	m.Store(rRX, e.offNCSticky, r4)
	m.StoreImm(rRX, e.offNCLitAt, 0)
	reqDone := m.NewLabel()
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condNE, reqDone)
	m.LoadU8(r7, r10, e.offFastHasReq)
	m.Op(aluTest, r7, r7, false)
	m.Jcc(condE, reqDone)
	m.OpImm(aluCmp, r7, 2, false)
	m.Jcc(condE, matchMiss) // non-ASCII required literal -> miss on ASCII!
	// HasReqLit == 1: scan for ReqLit starting at start + ReqLitMinOff.
	m.LoadS32(r4, r10, e.offFastReqMin)
	m.Op(aluAdd, r4, r11, true) // from = start + minOff
	m.Load(r5, r10, e.offFastReqPtr)
	m.Load(r6, r10, e.offFastReqLen)
	m.LoadU32(r7, r10, e.offFastReqRare)
	reqRet := m.NewLabel()
	m.LeaLabel(r8, reqRet)
	m.Jmp(e.scanLitSub)
	m.Bind(reqRet)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, matchMiss)
	m.Store(rRX, e.offNCLitAt, r0)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r11, rRX, e.offRxSaveStt)
	m.Load(r0, rRX, e.offRxSaveCaps)
	m.Bind(reqDone)

	// Check ASCIICode != 0 and ASCIIMaxPush <= stackLen - 16.
	m.Load(r5, r10, e.offFastASCIIC)
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condE, e.bail)
	m.LoadU32(r6, r10, e.offFastASCIIMP)
	m.OpImm(aluCmp, r6, e.stackLen-16, false)
	m.Jcc(condA, e.bail)

	// Fill rx.ctx for ASCII compiled pattern code and jump!
	m.Store(rRX, e.offNCSubj, r2)
	m.MovRR(r7, r2)
	m.Op(aluAdd, r7, r3, true)
	m.Store(rRX, e.offNCEnd, r7)
	m.Store(rRX, e.offNCCaps, r0)
	m.Lea(r7, rRX, e.offRxCounters)
	m.Store(rRX, e.offNCCtrs, r7)
	m.Lea(r7, rRX, e.offRxMarks)
	m.Store(rRX, e.offNCMarks, r7)
	m.Lea(r7, rRX, e.offRxStack)
	m.Store(rRX, e.offNCStkBase, r7)
	m.MovImm(r8, uint64(e.stackLen))
	m.Op(aluSub, r8, r6, true)
	m.ShiftImm(shiftLeft, r8, 3, true)
	m.Op(aluAdd, r7, r8, true)
	m.Store(rRX, e.offNCStkLim, r7)
	m.StoreImm(rRX, e.offNCTop, 0)
	m.Store(rRX, e.offNCCur, r11)
	e.emitPollStep()
	m.StoreImm(rRX, e.offNCResume, 0)
	m.LeaLabel(r7, e.afterNativeA)
	m.Store(rRX, e.offNCRetAddr, r7)
	m.JmpReg(r5)

	// Return from ASCII compiled pattern code (rRX is still *jitRegExpScratch):
	m.Bind(e.afterNativeA)
	m.Load(r0, rRX, e.offNCStatus)
	m.OpImm(aluCmp, r0, e.nativeMatched, false)
	m.Jcc(condE, matchHit)
	m.OpImm(aluCmp, r0, e.nativeFailed, false)
	m.Jcc(condE, matchMiss)
	m.OpImm(aluCmp, r0, e.nativeLit, false)
	m.Jcc(condNE, e.bail) // nativeLimit / nativeGrow -> fallback to Go!
	// nativeLit: find next ReqLit from ctx.cur + ReqLitMinOff and resume!
	m.Load(r0, rRX, e.offRxSaveSubj)
	e.emitCallStrBytesPtr()
	m.MovRR(r2, r0)
	m.LoadU32(r3, r1, e.offStrHdrLength)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r4, rRX, e.offNCCur)
	m.LoadS32(r1, r10, e.offFastReqMin)
	m.Op(aluAdd, r4, r1, true)
	m.Load(r5, r10, e.offFastReqPtr)
	m.Load(r6, r10, e.offFastReqLen)
	m.LoadU32(r7, r10, e.offFastReqRare)
	reqNextRet := m.NewLabel()
	m.LeaLabel(r8, reqNextRet)
	m.Jmp(e.scanLitSub)
	m.Bind(reqNextRet)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, matchMiss)
	m.Store(rRX, e.offNCLitAt, r0)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r5, r10, e.offFastASCIIC)
	m.JmpReg(r5)

	// ==== UTF-16 match ====
	// r4 = subjRef, r8 = subjLen, r9 = fast.Flags, r10 = fast, r11 = start, r0 = capsPtr
	m.Bind(wideMatch)
	m.MovRR(r0, r4)
	retWideU16 := m.NewLabel()
	m.LeaLabel(r8, retWideU16)
	m.Jmp(e.strUnits16PtrSub)
	m.Bind(retWideU16)
	m.MovRR(r2, r0)                      // r2 = *uint16
	m.LoadU32(r3, r1, e.offStrHdrLength) // r3 = u16Len
	m.Load(r0, rRX, e.offRxSaveCaps)
	e.emitWideMatchStep(wideMatchCfg{
		allowSticky: true,
		preserveIdx: false,
		posOff:      e.offRxSaveStt,
		hit:         matchHit,
		miss:        matchMiss,
	})

	// ------------------------------------------------------------------
	// Match miss: update lastIndex = 0 if stateful, then returnMiss.
	// ------------------------------------------------------------------
	m.Bind(matchMiss)
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.OpImm(aluTest, r7, flagStateful, false)
	m.Jcc(condE, e.returnMiss)
	m.Load(r3, rRX, e.offRxSaveVals)
	m.StoreImm(r3, 0, 0)
	m.Jmp(e.returnMiss)

	// ------------------------------------------------------------------
	// Match hit: check result-building eligibility BEFORE mutating
	// lastIndex or legacyRegExp!
	// ------------------------------------------------------------------
	m.Bind(matchHit)
	commitHit := m.NewLabel()
	m.Load(r7, rRX, e.offRxSaveFlag)
	// test -> always infallible.
	m.OpImm(aluTest, r7, flagTest, false)
	m.Jcc(condNE, commitHit)
	// unused (dead) -> need rxRealm.dummy != 0.
	notUnused := m.NewLabel()
	m.OpImm(aluTest, r7, flagUnused, false)
	m.Jcc(condE, notUnused)
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r2, r2, e.offRTRealm)
	m.Load(r2, r2, e.offRealmRx)
	m.LoadU32(r3, r2, e.offRxRealmDum)
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condE, e.bail)
	m.Jmp(commitHit)

	// Live exec result array: check eligibility (no /d).
	m.Bind(notUnused)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.LoadU32(r0, r10, e.offFastFlags)
	m.OpImm(aluTest, r0, e.flagHasIdx, false)
	m.Jcc(condNE, e.bail)

	// Skip RMarkReuse for named-group patterns (matches regexpreuse.go).
	tryPool := m.NewLabel()
	m.LoadU8(r0, r10, e.offFastHasNamed)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condNE, tryPool)
	m.Load(r1, rRX, e.offRxSaveSt)
	m.LoadU32(r0, r1, e.offStReuse)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condE, tryPool)
	m.LoadU8(r0, r1, e.offStInline)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condNE, tryPool)
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r0, r2, e.offRTDebug)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condNE, tryPool)
	m.Load(r3, rRX, e.offRxSaveCtx)
	m.Load(r3, r3, e.offCtxLocals) // r3 = ctx.Locals
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, tryPool)
	m.Load(r4, r1, e.offStLeafForm) // r4 = *jitLeafForm
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condE, e.bail) // first call resolves reuseSite!
	m.LoadU8(r0, r4, e.offFormNone)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condNE, tryPool)
	m.Load(r5, r4, e.offFormSite) // r5 = *execReuseSite
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condE, e.bail)
	// Require site.strs != 0 and n <= matchBlockMax.
	m.LoadU8(r0, r5, e.offSiteStrs)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condE, tryPool)
	m.Load(r6, rRX, e.offRxSaveN) // r6 = n
	m.OpImm(aluCmp, r6, e.matchBlockMax, true)
	m.Jcc(condA, e.bail)

	// Load reuseTable, clean cell and match result shape.
	m.Load(r8, r2, e.offRTRealm) // r8 = *Realm
	m.Load(r9, r8, e.offRealmRx) // r9 = *jitRegExpRealm
	m.Load(r10, r9, e.offRxRealmRTbl)
	m.Op(aluTest, r10, r10, true)
	m.Jcc(condE, e.bail)
	m.Load(r11, r10, e.offRTblClean) // r11 = tb.clean
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, e.bail)
	m.LoadU8(r0, r11, e.offCellValid)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condE, e.bail)
	m.Load(r8, r8, e.offRealmML) // r8 = matchLayout
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, e.bail)

	// Index e = &tb.e[(site.slot ^ n) & (reuseTableLen-1)].
	m.LoadU8(r0, r5, e.offSiteSlot)
	m.Op(aluXor, r0, r6, true)
	m.OpImm(aluAnd, r0, e.reuseTableLen-1, true)
	m.ImulImm(r0, r0, e.sizeREnt)
	m.Lea(r10, r10, e.offRTblEntries)
	m.Op(aluAdd, r10, r0, true) // r10 = *execReuseEntry

	// Verify e.site == site, e.n == n, e.cell == clean, e.arr != 0, e.arr.Aux32 == ml.recordID.
	m.Load(r0, r10, e.offREntSite)
	m.Op(aluCmp, r0, r5, true)
	m.Jcc(condNE, e.bail)
	m.Load(r0, r10, e.offREntN)
	m.Op(aluCmp, r0, r6, true)
	m.Jcc(condNE, e.bail)
	m.Load(r0, r10, e.offREntCell)
	m.Op(aluCmp, r0, r11, true)
	m.Jcc(condNE, e.bail)
	m.LoadU32(r9, r10, e.offREntArr) // r9 = e.arr (Object Ref)
	m.Op(aluTest, r9, r9, false)
	m.Jcc(condE, e.bail)
	m.LoadU32(r1, r8, e.offShapeRecID)
	m.Op(aluTest, r1, r1, false)
	m.Jcc(condE, e.bail)
	e.emitRefToPtr(r4, r9, r0) // r4 = arrPtr
	m.LoadU32(r0, r4, e.offHdrAux32)
	m.Op(aluCmp, r0, r1, false)
	m.Jcc(condNE, e.bail)
	m.LoadU32(r0, r4, e.offArrHdrElems)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condE, e.bail)
	m.LoadU32(r0, r4, e.offArrHdrLen)
	m.Op(aluCmp, r0, r6, true)
	m.Jcc(condB, e.bail)

	// Verify e.held == &locals[site.l] (8-byte Value stride; this frame owns the reused entry).
	m.Load(r0, r5, e.offSiteL)
	m.ShiftImm(shiftLeft, r0, 3, true)
	m.Op(aluAdd, r0, r3, true) // r0 = held
	m.Load(r1, r10, e.offREntHeld)
	m.Op(aluCmp, r0, r1, true)
	m.Jcc(condNE, e.bail)

	// Reuse entry hit! Engine-heap strings are immutable refs, so pieces never
	// alias mutated String structs. Save arr Ref and mark flagReuse.
	m.Store(rRX, e.offRxSaveArr, r9)
	m.OpImm(aluOr, r7, flagReuse, false)
	m.Store(rRX, e.offRxSaveFlag, r7)
	m.Jmp(commitHit)

	// Fresh matchBlock pool (n = 1..4) or single-alloc refill (n = 5..32):
	// Pop immediately into saveArrObj (traced across any refill GC) so a
	// subsequent groups-pool refill cannot drain matchPools[n-1] before pop.
	m.Bind(tryPool)
	ensureGroups := m.NewLabel()
	popMatchPool := m.NewLabel()
	m.Load(r6, rRX, e.offRxSaveN) // r6 = n
	allocLargeMatch := m.NewLabel()
	m.OpImm(aluCmp, r6, e.poolMax, true)
	m.Jcc(condA, allocLargeMatch)

	// pool = &rxRealm.matchPools[n-1]
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r2, r2, e.offRTRealm)
	m.Load(r2, r2, e.offRealmRx)
	m.Lea(r3, r6, -1)
	m.ImulImm(r3, r3, e.sizePool)
	m.Lea(r4, r2, e.offRxRealmPool)
	m.Op(aluAdd, r4, r3, true) // r4 = pool
	m.Load(r5, r4, e.offPoolCount)
	m.Op(aluTest, r5, r5, true)
	matchPoolRefill := m.NewLabel()
	m.Jcc(condE, matchPoolRefill)
	e.rare(func() {
		m.Bind(matchPoolRefill)
		// Refill pool via jitRegExpRefillStub(rRX, n, returnLabel)!
		refillDone := m.NewLabel()
		m.MovRR(r1, r6) // r1 = n
		m.LeaLabel(r0, refillDone)
		m.Load(r2, rRX, e.offRxRefill)
		m.JmpReg(r2)
		m.Bind(refillDone)
		// Re-check pool.Count > 0.
		m.Load(r6, rRX, e.offRxSaveN)
		m.Load(r2, rRX, e.offRxRT)
		m.Load(r2, r2, e.offRTRealm)
		m.Load(r2, r2, e.offRealmRx)
		m.Lea(r3, r6, -1)
		m.ImulImm(r3, r3, e.sizePool)
		m.Lea(r4, r2, e.offRxRealmPool)
		m.Op(aluAdd, r4, r3, true)
		m.Load(r5, r4, e.offPoolCount)
		m.Op(aluTest, r5, r5, true)
		m.Jcc(condE, e.bail)
		m.Jmp(popMatchPool)

		// Large capture count (n = 5..32): allocate via jitRegExpRefillStub BEFORE commitHit.
		m.Bind(allocLargeMatch)
		m.MovImm(r1, uint64(e.refillMatchAlloc))
		afterMatchAlloc := m.NewLabel()
		m.LeaLabel(r0, afterMatchAlloc)
		m.Load(r2, rRX, e.offRxRefill)
		m.JmpReg(r2)
		m.Bind(afterMatchAlloc)
		m.LoadU32(r3, rRX, e.offRxSaveArrObj)
		m.Op(aluTest, r3, r3, false)
		m.Jcc(condE, e.bail)
		m.Jmp(ensureGroups)
	})

	m.Bind(popMatchPool)
	m.OpImm(aluSub, r5, 1, true) // cnt = pool.Count - 1
	m.Store(r4, e.offPoolCount, r5)
	m.ShiftImm(shiftLeft, r5, 2, true) // cnt * 4 (ObjectPool.Refs stride)
	m.Lea(r2, r4, e.offPoolRefs)
	m.Op(aluAdd, r2, r5, true)
	m.LoadU32(r3, r2, 0) // r3 = arrRef = pool.Refs[cnt]
	m.MovImm(r1, 0)
	m.Store32(r2, 0, r1) // clear pool.Refs[cnt] = 0
	m.Store32(rRX, e.offRxSaveArrObj, r3)

	// If HasNamed != 0, pop from groupsPools[m-1] (m = 1..8) or allocate
	// (m > 8) into saveGrpObj BEFORE commitHit so commitHit remains 100%
	// infallible and GC during fillLoop cannot drain groupsPools[m-1].
	m.Bind(ensureGroups)
	popGrpPool := m.NewLabel()
	m.Load(r10, rRX, e.offRxSaveFast)
	m.LoadU8(r0, r10, e.offFastHasNamed)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condE, commitHit)
	m.Load(r8, rRX, e.offRxSaveGL)
	m.Load(r6, r8, e.offGLRawNames+8) // r6 = m (1..64)
	allocLargeGrp := m.NewLabel()
	m.OpImm(aluCmp, r6, e.groupsPoolMax, true)
	m.Jcc(condA, allocLargeGrp)
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r2, r2, e.offRTRealm)
	m.Load(r2, r2, e.offRealmRx)
	m.Lea(r3, r6, -1)
	m.ImulImm(r3, r3, e.sizePool)
	m.Lea(r4, r2, e.offRxRealmGrpPool)
	m.Op(aluAdd, r4, r3, true)
	m.Load(r5, r4, e.offPoolCount)
	m.Op(aluTest, r5, r5, true)
	grpPoolRefill := m.NewLabel()
	m.Jcc(condE, grpPoolRefill)
	e.rare(func() {
		m.Bind(grpPoolRefill)
		m.Lea(r1, r6, e.refillGrp0-1)
		afterGrpRefill := m.NewLabel()
		m.LeaLabel(r0, afterGrpRefill)
		m.Load(r2, rRX, e.offRxRefill)
		m.JmpReg(r2)
		m.Bind(afterGrpRefill)
		m.Load(r8, rRX, e.offRxSaveGL)
		m.Load(r6, r8, e.offGLRawNames+8)
		m.Load(r2, rRX, e.offRxRT)
		m.Load(r2, r2, e.offRTRealm)
		m.Load(r2, r2, e.offRealmRx)
		m.Lea(r3, r6, -1)
		m.ImulImm(r3, r3, e.sizePool)
		m.Lea(r4, r2, e.offRxRealmGrpPool)
		m.Op(aluAdd, r4, r3, true)
		m.Load(r5, r4, e.offPoolCount)
		m.Op(aluTest, r5, r5, true)
		m.Jcc(condE, e.bail)
		m.Jmp(popGrpPool)

		m.Bind(allocLargeGrp)
		m.MovImm(r1, uint64(e.refillGrpAlloc))
		afterGrpAlloc := m.NewLabel()
		m.LeaLabel(r0, afterGrpAlloc)
		m.Load(r2, rRX, e.offRxRefill)
		m.JmpReg(r2)
		m.Bind(afterGrpAlloc)
		m.LoadU32(r3, rRX, e.offRxSaveGrpObj)
		m.Op(aluTest, r3, r3, false)
		m.Jcc(condE, e.bail)
		m.Jmp(commitHit)
	})

	m.Bind(popGrpPool)
	m.OpImm(aluSub, r5, 1, true)
	m.Store(r4, e.offPoolCount, r5)
	m.ShiftImm(shiftLeft, r5, 2, true)
	m.Lea(r2, r4, e.offPoolRefs)
	m.Op(aluAdd, r2, r5, true)
	m.LoadU32(r3, r2, 0) // r3 = grpRef
	m.MovImm(r1, 0)
	m.Store32(r2, 0, r1) // clear pool.Refs[cnt] = 0
	// Set grpObj.Aux32 = gl.shape.recordID before fillLoop may trigger GC.
	// gl.shape != nil and gl.shape.recordID != 0 are validated before matching.
	e.emitRefToPtr(r4, r3, r0)
	m.Load(r1, r8, e.offGLShape)
	m.LoadU32(r1, r1, e.offShapeRecID)
	m.Store32(r4, e.offHdrAux32, r1)
	m.Store32(rRX, e.offRxSaveGrpObj, r3)
	e.emitObjBarrier(r3, r4)

	// ------------------------------------------------------------------
	// Commit side effects (100% infallible from here!)
	// ------------------------------------------------------------------
	m.Bind(commitHit)
	// 1. Update lastIndex = caps[1] if stateful.
	m.Load(r7, rRX, e.offRxSaveFlag)
	skipLI := m.NewLabel()
	m.OpImm(aluTest, r7, flagStateful, false)
	m.Jcc(condE, skipLI)
	m.Load(r0, rRX, e.offRxSaveCaps)
	m.Load(r1, r0, 8) // caps[1]
	m.CvtI64ToF(f0, r1)
	m.MovFToGPR(r1, f0)
	m.Load(r3, rRX, e.offRxSaveVals)
	m.Store(r3, 0, r1)
	m.Bind(skipLI)

	// 2. Update legacyRegExp: invalid=0, which=saveWhich, n=2*saveN,
	// len(bufs[target])=2*saveN (cap was verified >= 2*saveN), input/subject=subj.
	m.Load(r5, rRX, e.offRxRT)
	m.Load(r5, r5, e.offRTRealm)
	m.MovImm(r0, 0)
	m.Store8(r5, e.offRealmLegInv, r0)
	m.Load(r0, rRX, e.offRxSaveWh)
	m.Store8(r5, e.offRealmLegWh, r0)
	m.Load(r1, rRX, e.offRxSaveN)
	m.ShiftImm(shiftLeft, r1, 1, true)
	m.Store(r5, e.offRealmLegN, r1)
	m.ImulImm(r2, r0, 24)
	m.Lea(r3, r5, e.offRealmLegBuf)
	m.Op(aluAdd, r3, r2, true)
	m.Store(r3, 8, r1) // len(bufs[target]) = 2*n

	// legacyRegExp.input = subj, legacyRegExp.subject = subj (4-byte String Refs).
	m.Load(r4, rRX, e.offRxSaveSubj)
	m.Store32(r5, e.offRealmLegIn, r4)
	m.Store32(r5, e.offRealmLegSub, r4)

	// ------------------------------------------------------------------
	// Build & store result into the call's keep cell
	// ------------------------------------------------------------------
	m.Load(r7, rRX, e.offRxSaveFlag)

	// Case A: test -> return True.
	notTestHit := m.NewLabel()
	m.OpImm(aluTest, r7, flagTest, false)
	m.Jcc(condE, notTestHit)
	e.emitStoreKeepScalar(e.trueBits)
	m.MovImm(r8, e.trueBits)
	m.Jmp(e.giveAndReturn)

	// Case B: unused (dead) -> return Obj(rxRealm.dummy).
	m.Bind(notTestHit)
	notDeadHit := m.NewLabel()
	m.OpImm(aluTest, r7, flagUnused, false)
	m.Jcc(condE, notDeadHit)
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r2, r2, e.offRTRealm)
	m.Load(r2, r2, e.offRealmRx)
	m.LoadU32(r3, r2, e.offRxRealmDum)
	e.emitStoreKeepObj(r3)
	m.Jmp(e.giveAndReturn)

	// Case C: live exec (reuseHit OR pooled fresh matchBlock).
	m.Bind(notDeadHit)
	isPool := m.NewLabel()
	fillArr := m.NewLabel()
	m.OpImm(aluTest, r7, flagReuse, false)
	m.Jcc(condE, isPool)

	// Reuse path: arr Ref is in saveArr. Root arr in Keep first.
	m.Load(r3, rRX, e.offRxSaveArr)
	e.emitStoreKeepObj(r3)
	m.Jmp(fillArr)

	// Fresh match array (popped from matchPools[n-1] or allocated via
	// jitRxRefillMatchAlloc in tryPool): root saveArrObj in Keep, clear it.
	m.Bind(isPool)
	m.LoadU32(r3, rRX, e.offRxSaveArrObj)
	m.Store(rRX, e.offRxSaveArr, r3)
	e.emitStoreKeepObj(r3)
	m.MovImm(r1, 0)
	m.Store32(rRX, e.offRxSaveArrObj, r1)

	// Shared fill loop for both reuseHit (n = 1..16) and fresh pool (n = 1..4) / large (5..32).
	m.Bind(fillArr)
	m.StoreImm(rRX, e.offRxSaveIdx, 0)
	m.StoreImm(rRX, e.offRxCurUnit, 0)
	m.StoreImm(rRX, e.offRxCurByte, 0)
	e.emitFillLoopSetup()
	fillLoop := m.NewLabel()
	fillDone := m.NewLabel()
	wideFill := m.NewLabel()
	m.Load(r0, rRX, e.offRxSaveFlag)
	m.OpImm(aluTest, r0, flagWide, false)
	m.Jcc(condNE, wideFill)
	e.emitFillASCII(fillDone)
	m.Bind(wideFill)
	fillNext := m.NewLabel()
	e.loop(fillLoop)
	m.Load(r6, rRX, e.offRxSaveIdx) // r6 = i
	m.Load(r7, rRX, e.offRxSaveN)   // r7 = n
	m.Op(aluCmp, r6, r7, true)
	m.Jcc(condAE, fillDone)

	// Load lo = caps[2*i], hi = caps[2*i+1].
	m.Load(r2, rRX, e.offRxSaveCaps)
	m.MovRR(r3, r6)
	m.ShiftImm(shiftLeft, r3, 4, true) // 2*i*8 = i*16
	m.Op(aluAdd, r2, r3, true)
	m.Load(r4, r2, 0) // r4 = lo
	m.Load(r5, r2, 8) // r5 = hi

	// r8 = &elems[i] from cached elemsPtr (rx.saveRunAt).
	m.Load(r8, rRX, e.offRxSaveRunAt)
	m.MovRR(r3, r6)
	m.ShiftImm(shiftLeft, r3, 3, true) // i * 8
	m.Op(aluAdd, r8, r3, true)         // r8 = &elems[i]

	// Case 1: lo < 0 || hi < 0 -> Undefined (no barrier needed).
	participated := m.NewLabel()
	m.MovRR(r0, r4)
	m.Op(aluOr, r0, r5, true)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condNS, participated)
	m.MovImm(r0, e.undefBits)
	m.Store(r8, 0, r0)
	m.Jmp(fillNext)

	// Case 2: lo == hi -> emptyString (ColorImmortal: no barrier needed).
	m.Bind(participated)
	notEmptyCap := m.NewLabel()
	m.Op(aluCmp, r4, r5, true)
	m.Jcc(condNE, notEmptyCap)
	m.Load(r0, rRX, e.offRxEmptyStr)
	m.MovImm(r1, e.stringBits)
	m.Op(aluOr, r0, r1, true)
	m.Store(r8, 0, r0)
	m.Jmp(fillNext)

	// Case 3: lo == 0 && hi == subj.Length -> subj itself.
	m.Bind(notEmptyCap)
	sliceCap := m.NewLabel()
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condNE, sliceCap)
	m.Load(r1, rRX, e.offRxSaveOutLen)
	m.Op(aluCmp, r5, r1, true)
	m.Jcc(condNE, sliceCap)
	m.Load(r0, rRX, e.offRxSaveSubj)
	m.MovImm(r1, e.stringBits)
	m.Op(aluOr, r0, r1, true)
	m.Store(r8, 0, r0)
	m.Load(r9, rRX, e.offRxSaveP)
	m.Load(r10, rRX, e.offRxSaveRunAt)
	m.OpImm(aluSub, r10, e.heapValArrayHdr, true)
	e.emitUncardedElemBarrier(r9, r10)
	m.Jmp(fillNext)

	// Case 4: proper substring [lo, hi), a slice of the UTF-16 subject.
	m.Bind(sliceCap)
	e.emitFillUTF16Slice(fillNext)

	m.Bind(fillNext)
	m.Load(r6, rRX, e.offRxSaveIdx)
	m.OpImm(aluAdd, r6, 1, true)
	m.Store(rRX, e.offRxSaveIdx, r6)
	m.Jmp(fillLoop)

	// Finish array fields: vals[0] = Int(caps[0]), vals[1] = Str(subj).
	m.Bind(fillDone)
	m.Load(r7, rRX, e.offRxSaveArr) // r7 = arrRef
	e.emitRefToPtr(r8, r7, r0)      // r8 = arrPtr
	m.LoadU32(r9, r8, e.offObjHdrVals)
	e.emitRefToPtr(r9, r9, r0) // r9 = arrValsPtr
	m.Load(r2, rRX, e.offRxSaveCaps)
	m.Load(r0, r2, 0) // caps[0]
	m.CvtI64ToF(f0, r0)
	m.MovFToGPR(r0, f0)
	m.Store(r9, 0, r0) // vals[0] = Int(caps[0]) (no barrier)
	m.Load(r1, rRX, e.offRxSaveSubj)
	m.MovImm(r0, e.stringBits)
	m.Op(aluOr, r1, r0, true)
	m.Store(r9, 8, r1) // vals[1] = Str(subj)
	e.emitObjBarrier(r7, r8)

	// Populate arr.Vals[2] = Obj(groups) if HasNamed != 0.
	// saveGrpObj was already popped (with gl.shape.recordID) or allocated in
	// ensureGroups so GC during fillLoop cannot drain groupsPools[m-1].
	namedDone := m.NewLabel()
	m.Load(r10, rRX, e.offRxSaveFast)
	m.LoadU8(r0, r10, e.offFastHasNamed)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condE, namedDone)

	m.LoadU32(r3, rRX, e.offRxSaveGrpObj)
	m.Store(rRX, e.offRxSaveGrp, r3)
	m.MovImm(r1, 0)
	m.Store32(rRX, e.offRxSaveGrpObj, r1)
	m.Load(r7, rRX, e.offRxSaveArr)
	e.emitRefToPtr(r4, r7, r0)
	m.LoadU32(r2, r4, e.offObjHdrVals)
	e.emitRefToPtr(r2, r2, r0)
	m.MovImm(r0, e.objectBits)
	m.Op(aluOr, r3, r0, true)
	m.Store(r2, 16, r3)
	e.emitObjBarrier(r7, r4)

	// Fill grpObj.Vals[j] for j = 0 .. m-1 from arr.Elems via gl.groups[j].
	m.StoreImm(rRX, e.offRxSaveIdx, 0)
	gFillLoop := m.NewLabel()
	gFillNext := m.NewLabel()
	e.loop(gFillLoop)
	m.Load(r6, rRX, e.offRxSaveIdx) // r6 = j
	m.Load(r8, rRX, e.offRxSaveGL)
	m.Load(r7, r8, e.offGLRawNames+8) // r7 = m
	m.Op(aluCmp, r6, r7, true)
	m.Jcc(condAE, namedDone)

	// Load slice gl.groups[j]: gsPtr = [base + j*24], gsLen = [base + j*24 + 8].
	m.ImulImm(r2, r6, 24)
	m.Load(r3, r8, e.offGLGroups)
	m.Op(aluAdd, r2, r3, true)
	m.Load(r4, r2, 0) // gsPtr
	m.Load(r5, r2, 8) // gsLen

	m.Load(r9, rRX, e.offRxSaveArr)
	e.emitRefToPtr(r9, r9, r0)
	m.LoadU32(r9, r9, e.offArrHdrElems)
	e.emitRefToPtr(r9, r9, r0) // r9 = &elems[0]
	m.MovImm(r10, e.undefBits)

	gsScan := m.NewLabel()
	gsNotFound := m.NewLabel()
	e.loop(gsScan)
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condE, gsNotFound)
	m.Load(r3, r4, 0) // k = gs[p]
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Op(aluAdd, r3, r9, true) // &elems[k]
	m.Load(r0, r3, 0)          // elems[k] (8-byte Value)
	m.Op(aluCmp, r0, r10, true)
	gsFound := m.NewLabel()
	m.Jcc(condNE, gsFound)
	m.OpImm(aluAdd, r4, 8, true)
	m.OpImm(aluSub, r5, 1, true)
	m.Jmp(gsScan)

	// No group for this name participated -> Undefined (no barrier needed).
	m.Bind(gsNotFound)
	m.Load(r7, rRX, e.offRxSaveGrp)
	e.emitRefToPtr(r2, r7, r1)
	m.LoadU32(r2, r2, e.offObjHdrVals)
	e.emitRefToPtr(r2, r2, r1)
	m.MovRR(r3, r6)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Op(aluAdd, r2, r3, true)
	m.Store(r2, 0, r10)
	m.Jmp(gFillNext)

	// Group k participated: copy 8-byte elems[k] into grpObj.Vals[j] + object barrier.
	m.Bind(gsFound)
	m.Load(r7, rRX, e.offRxSaveGrp)
	e.emitRefToPtr(r4, r7, r1) // r4 = grpPtr
	m.LoadU32(r2, r4, e.offObjHdrVals)
	e.emitRefToPtr(r2, r2, r1) // r2 = grpValsPtr
	m.MovRR(r3, r6)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Op(aluAdd, r2, r3, true)
	m.Store(r2, 0, r0)
	e.emitObjBarrier(r7, r4)

	m.Bind(gFillNext)
	m.Load(r6, rRX, e.offRxSaveIdx)
	m.OpImm(aluAdd, r6, 1, true)
	m.Store(rRX, e.offRxSaveIdx, r6)
	m.Jmp(gFillLoop)

	m.Bind(namedDone)
	m.Load(r8, rRX, e.offRxSaveArr)
	m.MovImm(r0, e.objectBits)
	m.Op(aluOr, r8, r0, true)
	m.Jmp(e.giveAndReturn)

	// ------------------------------------------------------------------
	// returnMiss: store False (test) or Null (exec) into Keep, then Give.
	// ------------------------------------------------------------------
	m.Bind(e.returnMiss)
	missExec := m.NewLabel()
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.OpImm(aluTest, r7, flagTest, false)
	m.Jcc(condE, missExec)
	e.emitStoreKeepScalar(e.falseBits)
	m.MovImm(r8, e.falseBits)
	m.Jmp(e.giveAndReturn)

	m.Bind(missExec)
	e.emitStoreKeepScalar(e.nullBits)
	m.MovImm(r8, e.nullBits)

	// ------------------------------------------------------------------
	// giveAndReturn: optional literal pool return (st.Give != 0), then
	// return to JIT caller with r8 = result Value bits, rRX = ctx.
	// ------------------------------------------------------------------
	m.Bind(e.giveAndReturn)
	fastRet := m.NewLabel()
	m.Load(r1, rRX, e.offRxSaveSt)
	m.Load(r2, r1, e.offStGive) // r2 = *abi.ObjectPool
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, fastRet)

	// Slow path: return RegExp literal receiver to its pool (jitRegExpLeafGive).
	m.Store(rRX, e.offRxSaveIdx, r8) // preserve result Value
	giveDone := m.NewLabel()
	m.Load(r3, r2, e.offPoolCount)
	m.Load(r4, r2, e.offPoolSize)
	m.Op(aluCmp, r3, r4, true)
	m.Jcc(condAE, giveDone)
	m.OpImm(aluCmp, r3, e.poolCapacity, true)
	m.Jcc(condAE, giveDone)
	// Check RegExp.prototype still has its cached pristine shape, pool.ProtoRef
	// matches r.proto.regexp, and cached rd.re == &rd.inlineRe && rd.realm == r.Realm.
	m.Load(r5, rRX, e.offRxRT)
	m.Load(r5, r5, e.offRTRealm)
	m.Load(r6, r5, e.offRealmRx)
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condE, giveDone)
	e.emitCheckRegexpProtoPristine(r9, r7, giveDone)
	m.LoadU32(r0, r5, e.offRealmProtoR)
	m.LoadU32(r9, r2, e.offPoolProtoRef)
	m.Op(aluCmp, r9, r0, false)
	m.Jcc(condNE, giveDone)
	m.Load(r7, rRX, e.offRxSaveRd)
	m.Load(r9, r7, e.offRdRe)
	m.Lea(r11, r7, e.offRdInlineRe)
	m.Op(aluCmp, r9, r11, true)
	m.Jcc(condNE, giveDone)
	m.Load(r9, r7, e.offRdRealm)
	m.Op(aluCmp, r9, r5, true)
	m.Jcc(condNE, giveDone)
	// Reset o.Vals[0] = 0.0, push oRef to pool.Refs[count], increment pool.Count.
	m.Load(r9, rRX, e.offRxSaveVals)
	m.StoreImm(r9, 0, 0)
	m.Load(r10, rRX, e.offRxSaveRec)
	m.Lea(r9, r3, 1)
	m.Store(r2, e.offPoolCount, r9)
	m.ShiftImm(shiftLeft, r3, 2, true)
	m.Lea(r0, r2, e.offPoolRefs)
	m.Op(aluAdd, r0, r3, true)
	m.Store32(r0, 0, r10)
	// The collector is told of the pool, as where Go gives the RegExp back
	// (jitRegExpPoolGive): a mark in steps may have found it clean while the RegExp
	// was out. Go lists it, the first time since a collection.
	listPool := m.NewLabel()
	m.LoadU8(r9, r2, e.offPoolListed)
	m.Op(aluTest, r9, r9, false)
	m.Jcc(condE, listPool)
	e.rare(func() {
		m.Bind(listPool)
		m.MovImm(r1, uint64(e.refillListPool))
		listed := m.NewLabel()
		m.LeaLabel(r0, listed)
		m.Load(r2, rRX, e.offRxRefill)
		m.JmpReg(r2)
		m.Bind(listed)
		m.Jmp(giveDone)
	})
	m.Bind(giveDone)
	m.Load(r8, rRX, e.offRxSaveIdx)

	m.Bind(fastRet)
	// Release oversized dynamic spansBuf (> spansShrink) so peak heap stays bounded.
	noShrinkSpans := m.NewLabel()
	m.Load(r2, rRX, e.offRxSpansCap)
	m.OpImm(aluCmp, r2, e.spansShrink, true)
	shrinkSpans := m.NewLabel()
	m.Jcc(condA, shrinkSpans)
	e.rare(func() {
		m.Bind(shrinkSpans)
		m.Store(rRX, e.offRxSaveIdx, r8)
		m.MovImm(r1, uint64(e.refillShrinkSpans))
		afterShrink := m.NewLabel()
		m.LeaLabel(r0, afterShrink)
		m.Load(r2, rRX, e.offRxRefill)
		m.JmpReg(r2)
		m.Bind(afterShrink)
		m.Load(r8, rRX, e.offRxSaveIdx)
		m.Jmp(noShrinkSpans)
	})
	m.Bind(noShrinkSpans)

	// Count native RegExp hit in r.jit.rxNative.
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r2, r2, e.offRTJIT)
	m.Load(r3, r2, e.offJITRxNative)
	m.OpImm(aluAdd, r3, 1, true)
	m.Store(r2, e.offJITRxNative, r3)
	m.Load(r0, rRX, e.offRxSaveBack)
	m.Load(rRX, rRX, e.offRxSaveCtx)
	m.StoreImm(rRX, e.offCtxStatus, 0)
	m.JmpReg(r0)

	// ------------------------------------------------------------------
	// Fallback paths to jitLeafFast
	// ------------------------------------------------------------------
	e.rare(func() {
		m.Bind(e.bail)
		m.MovImm(r1, 0)
		m.Store32(rRX, e.offRxSaveArrObj, r1)
		m.Store32(rRX, e.offRxSaveGrpObj, r1)
		// A call that goes to Go gives back a spans buffer it grew past
		// spansShrink, as one that returns does.
		bailShrunk := m.NewLabel()
		m.Load(r2, rRX, e.offRxSpansCap)
		m.OpImm(aluCmp, r2, e.spansShrink, true)
		m.Jcc(condBE, bailShrunk)
		m.MovImm(r1, uint64(e.refillShrinkSpans))
		m.LeaLabel(r0, bailShrunk)
		m.Load(r2, rRX, e.offRxRefill)
		m.JmpReg(r2)
		m.Bind(bailShrunk)
		m.Load(r2, rRX, e.offRxLeafFast)
		m.Load(r0, rRX, e.offRxSaveBack)
		m.Load(r1, rRX, e.offRxSaveSt)
		m.Load(rRX, rRX, e.offRxSaveCtx)
		m.JmpReg(r2)

		m.Bind(e.bailEarly)
		// rRX = ctx, r0 = back, r1 = st; load r.jit.enc.LeafFast.
		m.Load(r2, rRX, e.offCtxHost)
		m.Load(r2, r2, e.offRTJIT)
		m.Load(r2, r2, e.offJITEncLeaf)
		m.JmpReg(r2)
	})

	// ------------------------------------------------------------------
	// Shared out-of-line StickyImmix write barrier trampoline callers:
	//   rememberObjSlow: r1 = owner Ref, r8 = ret, rRX = *jitRegExpScratch.
	//   elemBarrierSlow: r0 = store Ref, r1 = idx, r8 = ret, rRX = *jitRegExpScratch.
	// ------------------------------------------------------------------
	e.rare(func() {
		m.Bind(e.rememberObjSlow)
		m.Load(r2, rRX, e.offRxSaveCtx)
		m.Load(r3, r2, e.offCtxRememberObj)
		m.Op(aluTest, r3, r3, true)
		noRemTramp := m.NewLabel()
		m.Jcc(condE, noRemTramp)
		m.Store(rRX, e.offRxPollRegs, r8)
		m.MovRR(r0, r1)
		m.MovRR(rRX, r2)
		afterRem := m.NewLabel()
		m.LeaLabel(r8, afterRem)
		m.JmpReg(r3)
		m.Bind(afterRem)
		m.Load(rRX, rRX, e.offCtxHost)
		m.Load(rRX, rRX, e.offRTJIT)
		m.Load(rRX, rRX, e.offJITRx)
		m.Load(r8, rRX, e.offRxPollRegs)
		m.Bind(noRemTramp)
		m.JmpReg(r8)

		m.Bind(e.elemBarrierSlow)
		m.Load(r2, rRX, e.offRxSaveCtx)
		m.Load(r3, r2, e.offCtxElemBarrier)
		m.Op(aluTest, r3, r3, true)
		noElemTramp := m.NewLabel()
		m.Jcc(condE, noElemTramp)
		m.Store(rRX, e.offRxPollRegs, r8)
		m.MovRR(rRX, r2)
		afterElem := m.NewLabel()
		m.LeaLabel(r8, afterElem)
		m.JmpReg(r3)
		m.Bind(afterElem)
		m.Load(rRX, rRX, e.offCtxHost)
		m.Load(rRX, rRX, e.offRTJIT)
		m.Load(rRX, rRX, e.offJITRx)
		m.Load(r8, rRX, e.offRxPollRegs)
		m.Bind(noElemTramp)
		m.JmpReg(r8)
	})

	// ------------------------------------------------------------------
	// Shared engine-heap string helpers:
	// ------------------------------------------------------------------
	e.emitStrBytesPtr()
	e.emitStrUnits16Ptr()
	e.emitAllocStr()

	// ------------------------------------------------------------------
	// Shared ASCII literal search subroutine (scanLitSub):
	// Inputs:  r2=subjPtr, r3=subjLen, r4=from, r5=litPtr, r6=litLen,
	//          r7=litRare, r8=return addr.
	// Output:  r0 = match offset (>= 0) or -1.
	// Preserves rRX, r2, r3, r5, r6, r7, r8.
	// ------------------------------------------------------------------
	e.emitScanLitASCII()

	// ------------------------------------------------------------------
	// Shared ASCII literal search over UTF-16 code units (scanLitWideSub):
	// Inputs:  r2=u16Ptr, r3=u16Len, r4=from, r5=litPtr (ASCII),
	//          r6=litLen (> 0), r7=litRare, r8=return addr.
	// Output:  r0 = match unit index (>= 0) or -1.
	// Preserves rRX, r2, r3, r5, r6, r7, r8.
	// ------------------------------------------------------------------
	e.emitScanLitWide()
	e.emitScanLitUnits()

	// ------------------------------------------------------------------
	// Shared ASCII case-insensitive literal search (scanFoldSub):
	// Inputs:  r2=subjPtr, r3=subjLen, r4=from, r5=litPtr (lowercase),
	//          r6=litLen, r7=litRare, r8=return addr.
	// Output:  r0 = match offset (>= 0) or -1.
	// Preserves rRX, r2, r3, r5, r6, r7, r8.
	// ------------------------------------------------------------------
	e.emitScanFoldASCII()
	e.emitScanFoldWide()

	// ------------------------------------------------------------------
	// Shared byte copy and UTF-16 WTF-8 helpers:
	// ------------------------------------------------------------------
	e.emitCopyBytes()
	e.emitUTF16UnitToByte()
	e.emitCountUTF16Units()
	e.emitCheckSegUTF16()

	// ------------------------------------------------------------------
	// Entry 2 & 6: String.prototype.replace / replaceAll(re, repl) native glue
	// ------------------------------------------------------------------
	e.emitReplace(lReplace, lReplaceAll)

	// ------------------------------------------------------------------
	// Shared result Array builder and Entries 3..5: match, split, search
	// ------------------------------------------------------------------
	e.emitFillArrAndReturn()
	e.emitMatch(lMatch)
	e.emitSplit(lSplit)
	e.emitSearch(lSearch)
	e.emitCold()

	code, err = m.Finish()
	if err != nil {
		return nil, nil, err
	}
	offs = []uint32{
		uint32(m.Offset(lExec)),
		uint32(m.Offset(lTest)),
		uint32(m.Offset(lReplace)),
		uint32(m.Offset(lMatch)),
		uint32(m.Offset(lSplit)),
		uint32(m.Offset(lSearch)),
		uint32(m.Offset(lReplaceAll)),
	}
	return code, offs, nil
}

// emitStoreKeepScalar stores a non-pointer 8-byte Value (numBits) into the
// call's keep cell (ctx.Stack + st.Keep * 8). Preserves rRX; clobbers r0..r3.
func (e *emitter) emitStoreKeepScalar(numBits uint64) {
	m := e.m
	m.Load(r2, rRX, e.offRxSaveCtx)
	m.Load(r3, rRX, e.offRxSaveSt)
	m.Load(r3, r3, e.offStKeep)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Load(r0, r2, e.offCtxStack)
	m.Op(aluAdd, r0, r3, true) // r0 = the keep cell, the frame slot st.Keep past ctx.Stack
	m.MovImm(r1, numBits)
	m.Store(r0, 0, r1)
}

// emitStoreKeepObj stores TagObject | objReg into the call's keep cell and
// leaves the boxed Value in r8. Preserves rRX; clobbers r0..r3, r8.
func (e *emitter) emitStoreKeepObj(objReg vreg) {
	m := e.m
	m.MovRR(r8, objReg)
	m.MovImm(r1, e.objectBits)
	m.Op(aluOr, r8, r1, true)
	m.Load(r2, rRX, e.offRxSaveCtx)
	m.Load(r3, rRX, e.offRxSaveSt)
	m.Load(r3, r3, e.offStKeep)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Load(r0, r2, e.offCtxStack)
	m.Op(aluAdd, r0, r3, true)
	m.Store(r0, 0, r8)
}

func (e *emitter) emitScanLitASCII() {
	m := e.m
	m.Bind(e.scanLitSub)
	miss := m.NewLabel()
	// Save r3 (subjLen) in saveIdx so r3 is free throughout the scan.
	m.Store(rRX, e.offRxSaveIdx, r3)
	// last = subjLen - litLen; if from < 0 || from > last -> miss.
	m.MovRR(r9, r3)
	m.Op(aluSub, r9, r6, true) // r9 = last
	m.Op(aluCmp, r4, r9, true)
	m.Jcc(condG, miss)
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condS, miss)

	// pos = from + litRare; endPos = last + litRare (inclusive).
	m.Op(aluAdd, r4, r7, true) // r4 = pos
	m.Op(aluAdd, r9, r7, true) // r9 = endPos

	reBroadcast := m.NewLabel()
	simdLoop := m.NewLabel()
	simdHit := m.NewLabel()
	byteLoop := m.NewLabel()
	checkCand := m.NewLabel()
	candMiss := m.NewLabel()

	m.LoadIdx8(r10, r5, r7)
	m.VSplat8(f0, r10)
	m.Jmp(simdLoop)

	m.Bind(reBroadcast)
	m.LoadIdx8(r10, r5, r7)

	// 32-byte SIMD scan loop (SSE2 / NEON).
	e.loop(simdLoop)
	m.Lea(r0, r4, 31)
	m.Op(aluCmp, r0, r9, true)
	m.Jcc(condG, byteLoop)
	m.MovRR(r1, r2)
	m.Op(aluAdd, r1, r4, true)
	m.VScan32Eq8(r1, f0, simdHit)
	m.OpImm(aluAdd, r4, 32, true)
	m.Jmp(simdLoop)

	e.loop(simdHit)
	m.LoadIdx8(r0, r2, r4)
	m.Op(aluCmp, r0, r10, false)
	m.Jcc(condE, checkCand)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(simdHit)

	// Tail byte loop (< 32 bytes remaining).
	e.loop(byteLoop)
	m.Op(aluCmp, r4, r9, true)
	m.Jcc(condG, miss)
	m.LoadIdx8(r0, r2, r4)
	m.Op(aluCmp, r0, r10, false)
	m.Jcc(condE, checkCand)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(byteLoop)

	// Candidate p = pos - litRare: compare litLen bytes (8-byte chunks + tail).
	m.Bind(checkCand)
	hit := m.NewLabel()
	m.OpImm(aluCmp, r6, 1, true)
	m.Jcc(condE, hit)
	m.MovRR(r0, r4)
	m.Op(aluSub, r0, r7, true)
	m.Op(aluAdd, r0, r2, true) // r0 = subjPtr + p
	m.MovRR(r1, r5)            // r1 = litPtr
	m.MovRR(r3, r6)            // r3 = remaining
	cmp8 := m.NewLabel()
	cmp1 := m.NewLabel()
	e.loop(cmp8)
	m.OpImm(aluCmp, r3, 8, true)
	m.Jcc(condB, cmp1)
	m.Load(r10, r0, 0)
	m.Load(r11, r1, 0)
	m.Op(aluCmp, r10, r11, true)
	m.Jcc(condNE, candMiss)
	m.OpImm(aluAdd, r0, 8, true)
	m.OpImm(aluAdd, r1, 8, true)
	m.OpImm(aluSub, r3, 8, true)
	m.Jmp(cmp8)
	e.loop(cmp1)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, hit)
	m.LoadU8(r10, r0, 0)
	m.LoadU8(r11, r1, 0)
	m.Op(aluCmp, r10, r11, false)
	m.Jcc(condNE, candMiss)
	m.OpImm(aluAdd, r0, 1, true)
	m.OpImm(aluAdd, r1, 1, true)
	m.OpImm(aluSub, r3, 1, true)
	m.Jmp(cmp1)

	m.Bind(candMiss)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(reBroadcast)

	m.Bind(hit)
	m.MovRR(r0, r4)
	m.Op(aluSub, r0, r7, true) // r0 = p
	m.Load(r3, rRX, e.offRxSaveIdx)
	m.JmpReg(r8)

	m.Bind(miss)
	m.MovImm(r0, ^uint64(0)) // -1
	m.Load(r3, rRX, e.offRxSaveIdx)
	m.JmpReg(r8)
}

func (e *emitter) emitScanLitWide() {
	m := e.m
	m.Bind(e.scanLitWideSub)
	miss := m.NewLabel()
	m.Store(rRX, e.offRxSaveIdx, r3)
	// last = u16Len - litLen; if from < 0 || from > last -> miss.
	m.MovRR(r9, r3)
	m.Op(aluSub, r9, r6, true)
	m.Op(aluCmp, r4, r9, true)
	m.Jcc(condG, miss)
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condS, miss)

	// pos = from + k; endPos = last + k (inclusive).
	m.Op(aluAdd, r4, r7, true)
	m.Op(aluAdd, r9, r7, true)

	reBroadcast := m.NewLabel()
	simdLoop := m.NewLabel()
	simdHit := m.NewLabel()
	unitLoop := m.NewLabel()
	checkCand := m.NewLabel()
	candMiss := m.NewLabel()
	hit := m.NewLabel()

	m.Bind(reBroadcast)
	m.LoadIdx8(r10, r5, r7)
	m.VSplat16(f0, r10)

	// 16-unit (32-byte) SIMD scan loop (SSE2 / NEON).
	e.loop(simdLoop)
	m.Lea(r0, r4, 15)
	m.Op(aluCmp, r0, r9, true)
	m.Jcc(condG, unitLoop)
	m.MovRR(r1, r4)
	m.ShiftImm(shiftLeft, r1, 1, true)
	m.Op(aluAdd, r1, r2, true)
	m.VScan32Eq16(r1, f0, simdHit)
	m.OpImm(aluAdd, r4, 16, true)
	m.Jmp(simdLoop)

	e.loop(simdHit)
	m.LoadIdx16(r0, r2, r4)
	m.Op(aluCmp, r0, r10, false)
	m.Jcc(condE, checkCand)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(simdHit)

	e.loop(unitLoop)
	m.Op(aluCmp, r4, r9, true)
	m.Jcc(condG, miss)
	m.LoadIdx16(r0, r2, r4)
	m.Op(aluCmp, r0, r10, false)
	m.Jcc(condE, checkCand)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(unitLoop)

	m.Bind(checkCand)
	m.OpImm(aluCmp, r6, 1, true)
	m.Jcc(condE, hit)
	m.MovRR(r0, r4)
	m.Op(aluSub, r0, r7, true)
	m.ShiftImm(shiftLeft, r0, 1, true)
	m.Op(aluAdd, r0, r2, true) // r0 = &u16[p]
	m.MovRR(r1, r5)            // r1 = litPtr
	m.MovRR(r3, r6)            // r3 = remaining
	cmpLoop := m.NewLabel()
	e.loop(cmpLoop)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, hit)
	m.LoadU16(r10, r0, 0)
	m.LoadU8(r11, r1, 0)
	m.Op(aluCmp, r10, r11, false)
	m.Jcc(condNE, candMiss)
	m.OpImm(aluAdd, r0, 2, true)
	m.OpImm(aluAdd, r1, 1, true)
	m.OpImm(aluSub, r3, 1, true)
	m.Jmp(cmpLoop)

	// Switch filter offset k to rejecting index j = litLen - remaining.
	m.Bind(candMiss)
	m.Op(aluSub, r4, r7, true) // p
	m.Op(aluSub, r9, r7, true) // last
	m.MovRR(r7, r6)
	m.Op(aluSub, r7, r3, true) // j
	m.OpImm(aluAdd, r4, 1, true)
	m.Op(aluAdd, r4, r7, true) // (p + 1) + j
	m.Op(aluAdd, r9, r7, true) // last + j
	m.Jmp(reBroadcast)

	m.Bind(hit)
	m.MovRR(r0, r4)
	m.Op(aluSub, r0, r7, true)
	m.Load(r3, rRX, e.offRxSaveIdx)
	m.JmpReg(r8)

	m.Bind(miss)
	m.MovImm(r0, ^uint64(0))
	m.Load(r3, rRX, e.offRxSaveIdx)
	m.JmpReg(r8)
}

func (e *emitter) emitScanFoldASCII() {
	m := e.m
	m.Bind(e.scanFoldSub)
	miss := m.NewLabel()
	m.Store(rRX, e.offRxSaveIdx, r3)
	// last = subjLen - litLen; if from < 0 || from > last -> miss.
	m.MovRR(r9, r3)
	m.Op(aluSub, r9, r6, true) // r9 = last
	m.Op(aluCmp, r4, r9, true)
	m.Jcc(condG, miss)
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condS, miss)

	// pos = from + k; endPos = last + k (inclusive).
	m.Op(aluAdd, r4, r7, true)
	m.Op(aluAdd, r9, r7, true)

	reLoad := m.NewLabel()
	simdLoop := m.NewLabel()
	simdHit := m.NewLabel()
	tailLoop := m.NewLabel()
	checkCand := m.NewLabel()
	candMiss := m.NewLabel()
	hit := m.NewLabel()

	m.LoadIdx8(r10, r5, r7) // r10 = lo
	m.MovRR(r11, r10)       // r11 = up
	notAlpha := m.NewLabel()
	m.Lea(r0, r10, -'a')
	m.OpImm(aluCmp, r0, 'z'-'a', false)
	m.Jcc(condA, notAlpha)
	m.OpImm(aluSub, r11, 32, false)
	m.Bind(notAlpha)
	m.VSplat8(f0, r10)
	m.VSplat8(f1, r11)
	m.Jmp(simdLoop)

	m.Bind(reLoad)
	m.LoadIdx8(r10, r5, r7)
	m.MovRR(r11, r10)
	notAlpha2 := m.NewLabel()
	m.Lea(r0, r10, -'a')
	m.OpImm(aluCmp, r0, 'z'-'a', false)
	m.Jcc(condA, notAlpha2)
	m.OpImm(aluSub, r11, 32, false)
	m.Bind(notAlpha2)

	// 32-byte SIMD pair scan (lo or up).
	e.loop(simdLoop)
	m.Lea(r0, r4, 31)
	m.Op(aluCmp, r0, r9, true)
	m.Jcc(condG, tailLoop)
	m.MovRR(r1, r2)
	m.Op(aluAdd, r1, r4, true)
	m.VScan32Eq8Pair(r1, f0, f1, simdHit)
	m.OpImm(aluAdd, r4, 32, true)
	m.Jmp(simdLoop)

	e.loop(simdHit)
	m.LoadIdx8(r0, r2, r4)
	m.Op(aluCmp, r0, r10, false)
	m.Jcc(condE, checkCand)
	m.Op(aluCmp, r0, r11, false)
	m.Jcc(condE, checkCand)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(simdHit)

	e.loop(tailLoop)
	m.Op(aluCmp, r4, r9, true)
	m.Jcc(condG, miss)
	m.LoadIdx8(r0, r2, r4)
	m.Op(aluCmp, r0, r10, false)
	m.Jcc(condE, checkCand)
	m.Op(aluCmp, r0, r11, false)
	m.Jcc(condE, checkCand)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(tailLoop)

	// Verify equalFoldASCII(subj[p:p+litLen], lit[0:litLen]).
	m.Bind(checkCand)
	m.OpImm(aluCmp, r6, 1, true)
	m.Jcc(condE, hit)
	m.MovRR(r0, r4)
	m.Op(aluSub, r0, r7, true)
	m.Op(aluAdd, r0, r2, true) // r0 = subjPtr + p
	m.MovRR(r1, r5)            // r1 = litPtr
	m.MovRR(r3, r6)            // r3 = remaining
	cmpLoop := m.NewLabel()
	cmpNext := m.NewLabel()
	e.loop(cmpLoop)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, hit)
	m.LoadU8(r10, r0, 0) // c = subj[p+k]
	m.LoadU8(r11, r1, 0) // l = lit[k]
	m.Op(aluCmp, r10, r11, false)
	m.Jcc(condE, cmpNext)
	// Require l in 'a'..'z' && c == l - 32.
	m.OpImm(aluSub, r11, 'a', false)
	m.OpImm(aluCmp, r11, 'z'-'a', false)
	m.Jcc(condA, candMiss)
	m.OpImm(aluSub, r10, 'A', false)
	m.Op(aluCmp, r10, r11, false)
	m.Jcc(condNE, candMiss)
	m.Bind(cmpNext)
	m.OpImm(aluAdd, r0, 1, true)
	m.OpImm(aluAdd, r1, 1, true)
	m.OpImm(aluSub, r3, 1, true)
	m.Jmp(cmpLoop)

	m.Bind(candMiss)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(reLoad)

	m.Bind(hit)
	m.MovRR(r0, r4)
	m.Op(aluSub, r0, r7, true)
	m.Load(r3, rRX, e.offRxSaveIdx)
	m.JmpReg(r8)

	m.Bind(miss)
	m.MovImm(r0, ^uint64(0))
	m.Load(r3, rRX, e.offRxSaveIdx)
	m.JmpReg(r8)
}

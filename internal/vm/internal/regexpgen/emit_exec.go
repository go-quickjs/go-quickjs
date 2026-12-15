package regexpgen

import (
	"math"
	"strconv"
)

// Bit flags stored in jitRegExpScratch.saveFlag.
const (
	flagTest       = 1 << 0 // RegExp.prototype.test (vs exec)
	flagUnused     = 1 << 1 // st.Unused != 0 (RMarkDead: dummy array / truthy string on hit)
	flagWide       = 1 << 2 // subject is UTF-16 (subj.ascii == 0)
	flagReuse      = 1 << 3 // RMarkReuse entry hit
	flagStateful   = 1 << 4 // global or sticky flag set on pattern
	flagHasInt     = 1 << 5 // r.abort != nil or cancellable r.ctx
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
	bailEarly          label            // fallback to jitLeafFast before rRX switched
	bail               label            // fallback to jitLeafFast after rRX switched
	stopTo             label            // where a stop a tick finds goes: bail, or a global loop's emitStopped
	cold               []func()         // code laid after every routine (emitCold), off the paths matches take
	pinPads            map[string]int   // the padding before each pin, Emit's to find (pin)
	pinAt              map[string]label // each pin's label, as this emit laid it
	pinOrder           []string         // the pins in the order laid
	pinGaps            []pinGap         // where each pin's padding starts (pin)
	pinLoose           string           // a pin laid before any jump (pin)
	returnMiss         label            // write miss result + optional literal pool return + jump back
	returnHit          label            // write hit result (r8 = num, result already in Keep) + Give + jump back
	giveAndReturn      label            // optional literal pool return (st.Give) then jump back (r8 = num)
	storePtrSlow       label            // out-of-line marking barrier for storePtr
	scanLitSub         label            // shared ASCII literal search
	scanLitWideSub     label            // shared UTF-16 ASCII-literal search
	scanLitUnitsSub    label            // shared UTF-16 []uint16 literal search
	scanFoldSub        label            // shared ASCII fold-literal search
	scanFoldWideSub    label            // shared UTF-16 ASCII fold-literal search
	copyBytesSub       label            // shared byte copy (r0=dst, r1=src, r2=n, r8=ret)
	utf16UnitToByteSub label            // shared monotonic UTF-16 unit -> WTF-8 byte converter
	countUTF16UnitsSub label            // shared WTF-8 byte slice -> UTF-16 unit counter
	checkSegUTF16Sub   label            // shared UTF-16 replace segment validator & meta accumulator
	fillArrAndReturn   label            // shared match/split result Array builder from spansPtr[0..2*K)
	execFromMatch      label            // shared non-global match -> exec entry after prologue guards
	returnEmptyArr     label            // shared empty Array return for split limit==0 / empty-string match
	afterNativeA       label            // return point from ASCII pattern native code

	// Cached layout offsets and constants:
	offCtxGoArgs      int32
	offCtxStack       int32
	offCtxHost        int32
	offCtxLocals      int32
	offCtxStatus      int32
	offCtxConsts7     int32
	offStKeep         int32
	offStOp           int32
	offStUnused       int32
	offStReuse        int32
	offStInline       int32
	offStGive         int32
	offStLeafForm     int32
	offFormSite       int32
	offFormNone       int32
	offRTMeter        int32
	offRTJIT          int32
	offRTRealm        int32
	offRTAbort        int32
	offRTCtx          int32
	offRTStopped      int32
	offRTIntCtr       int32
	offRTDebug        int32
	offRTGoWork       int32
	offRTRxStop       int32
	offJITRx          int32
	offJITRxNative    int32
	offJITEncLeaf     int32
	offJITEncStore    int32
	offRealmRx        int32
	offRealmProtoR    int32
	offRealmProtoCtor int32
	offRealmProtoA    int32
	offRealmProtoS    int32
	offRealmML        int32
	offRealmLegInv    int32
	offRealmLegIn     int32
	offRealmLegSub    int32
	offRealmLegBuf    int32
	offRealmLegWh     int32
	offRealmLegN      int32
	offRxRealmPool    int32
	offRxRealmArrPool int32
	offRxRealmGrpPool int32
	offRxRealmInit    int32
	offRxRealmDum     int32
	offRxRealmRTbl    int32
	offObjShape       int32
	offObjValp        int32
	offObjClass       int32
	offObjElems       int32
	offRORdRe         int32
	offRORdRealm      int32
	offRORe           int32
	offAnnexR         int32
	offAnnexGrp       int32
	offGLRawNames     int32
	offGLGroups       int32
	offGLShape        int32
	offShapeProto     int32
	offShapePrist     int32
	offStrS           int32
	offStrLeft        int32
	offStrAux         int32
	offStrLen         int32
	offStrASCII       int32
	offStrEndsH       int32
	offStrStartsL     int32
	offPoolObjects    int32
	offPoolCount      int32
	offPoolSize       int32
	offPoolProto      int32
	offRTblEntries    int32
	offRTblClean      int32
	offREntSite       int32
	offREntN          int32
	offREntArr        int32
	offREntStrs       int32
	offREntHeld       int32
	offREntSHeld      int32
	offREntCell       int32
	offSiteL          int32
	offSiteS          int32
	offSiteStrs       int32
	offSiteSlot       int32
	offCellValid      int32
	offMatchFields    int32
	offMatchInline    int32
	offArrInline      int32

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
	offRxStrPools    int32
	offRxRT          int32
	offRxLeafFast    int32
	offRxEmptyStr    int32
	offRxRefill      int32
	offRxBgCtx       int32
	offRxTodoCtx     int32
	offRxAnnexType   int32
	offRxSaveCtx     int32
	offRxSaveSt      int32
	offRxSaveBack    int32
	offRxSaveRec     int32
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
	sizeStr            int32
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
	strRooms           []int32
	sizeStrPool        int32
	offStrPoolCount    int32
	offStrPoolObjects  int32
	refillStr0         int32
	arrPoolMax         int32
	refillArr0         int32
	refillPrepReplace  int32
	refillPrepMatch    int32
	refillPrepSubj     int32
	refillPrepTv       int32
	refillGrowSpans    int32
	refillGrowReplace  int32
	refillShrinkSpans  int32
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
	m := &pinMasm{masm: newMasm(arch)}
	r := newReader(l)
	e := &emitter{m: m, r: r}

	e.offCtxGoArgs = int32(r.konst("offContextGoArgs"))
	e.offCtxStack = int32(r.konst("offContextStack"))
	e.offCtxHost = int32(r.konst("offContextHost"))
	e.offCtxLocals = int32(r.konst("offContextLocals"))
	e.offCtxStatus = int32(r.konst("offContextStatus"))
	e.offCtxConsts7 = int32(r.konst("offContextConsts7"))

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
	e.offRTCtx = r.off("Runtime.ctx")
	e.offRTStopped = r.off("Runtime.stopped")
	e.offRTIntCtr = r.off("Runtime.interruptCounter")
	e.offRTDebug = r.off("Runtime.debug")
	e.offRTGoWork = r.off("Runtime.jitTest") + r.off("jitTestConfig.goCallWork")
	e.offRTRxStop = r.off("Runtime.jitTest") + r.off("jitTestConfig.rxStop")

	e.offJITRx = r.off("jitState.rx")
	e.offJITRxNative = r.off("jitState.rxNative")
	e.offJITEncLeaf = r.off("jitState.enc") + r.off("Encoding.LeafFast")
	e.offJITEncStore = r.off("jitState.enc") + r.off("Encoding.StoreRef")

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
	e.offRxRealmDum = r.off("jitRegExpRealm.dummy")
	e.offRxRealmRTbl = r.off("jitRegExpRealm.reuseTable")

	e.offObjShape = r.off("Object.shape")
	e.offObjValp = r.off("Object.valp")
	e.offObjClass = r.off("Object.class")
	e.offObjElems = r.size("Object") + r.off("objectExt.elems")
	e.offRORdRe = r.off("regexpObject.rd") + r.off("regexpData.re")
	e.offRORdRealm = r.off("regexpObject.rd") + r.off("regexpData.realm")
	e.offRORe = r.off("regexpObject.re")
	e.offAnnexR = r.off("regexpAnnex.r")
	e.offAnnexGrp = r.off("regexpAnnex.groups")
	e.offGLRawNames = r.off("groupsLayout.rawNames")
	e.offGLGroups = r.off("groupsLayout.groups")
	e.offGLShape = r.off("groupsLayout.shape")
	e.offShapeProto = r.off("shape.proto")
	e.offShapePrist = r.off("shape.pristine")

	e.offStrS = r.off("String.s")
	e.offStrLeft = r.off("String.left")
	e.offStrAux = r.off("String.aux")
	e.offStrLen = r.off("String.length")
	e.offStrASCII = r.off("String.ascii")
	e.offStrEndsH = r.off("String.endsHigh")
	e.offStrStartsL = r.off("String.startsLow")

	e.offPoolObjects = r.off("ObjectPool.Objects")
	e.offPoolCount = r.off("ObjectPool.Count")
	e.offPoolSize = r.off("ObjectPool.Size")
	e.offPoolProto = r.off("ObjectPool.Proto")

	e.offRTblEntries = r.off("execReuseTable.e")
	e.offRTblClean = r.off("execReuseTable.clean")
	e.offREntSite = r.off("execReuseEntry.site")
	e.offREntN = r.off("execReuseEntry.n")
	e.offREntArr = r.off("execReuseEntry.arr")
	e.offREntStrs = r.off("execReuseEntry.strs")
	e.offREntHeld = r.off("execReuseEntry.held")
	e.offREntSHeld = r.off("execReuseEntry.sHeld")
	e.offREntCell = r.off("execReuseEntry.cell")
	e.offSiteL = r.off("execReuseSite.l")
	e.offSiteS = r.off("execReuseSite.s")
	e.offSiteStrs = r.off("execReuseSite.strs")
	e.offSiteSlot = r.off("execReuseSite.slot")
	e.offCellValid = r.off("protoCell.valid")

	e.offMatchFields = int32(r.konst("offMatchFields"))
	e.offMatchInline = int32(r.konst("offMatchInline"))
	e.offArrInline = int32(r.konst("offArrInline"))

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
	e.offRxStrPools = r.off("jitRegExpScratch.strPools")
	e.offRxRT = r.off("jitRegExpScratch.rt")
	e.offRxLeafFast = r.off("jitRegExpScratch.leafFast")
	e.offRxEmptyStr = r.off("jitRegExpScratch.emptyStr")
	e.offRxRefill = r.off("jitRegExpScratch.refillMatch")
	e.offRxBgCtx = r.off("jitRegExpScratch.bgCtxItab")
	e.offRxTodoCtx = r.off("jitRegExpScratch.todoCtxItab")
	e.offRxAnnexType = r.off("jitRegExpScratch.annexType")
	e.offRxSaveCtx = r.off("jitRegExpScratch.saveCtx")
	e.offRxSaveSt = r.off("jitRegExpScratch.saveSt")
	e.offRxSaveBack = r.off("jitRegExpScratch.saveBack")
	e.offRxSaveRec = r.off("jitRegExpScratch.saveRec")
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
	e.sizeStr = r.size("String")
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
	e.sizeStrPool = r.size("jitRxStrPool")
	e.offStrPoolCount = r.off("jitRxStrPool.count")
	e.offStrPoolObjects = r.off("jitRxStrPool.objects")
	e.strRooms = make([]int32, r.konst("strClasses"))
	for i := range e.strRooms {
		e.strRooms[i] = int32(r.konst("strRoom" + strconv.Itoa(i)))
	}
	e.refillStr0 = int32(r.konst("refillStr0"))
	e.arrPoolMax = int32(r.konst("arrPoolMax"))
	e.refillArr0 = int32(r.konst("refillArr0"))
	e.refillPrepReplace = int32(r.konst("refillPrepReplace"))
	e.refillPrepMatch = int32(r.konst("refillPrepMatch"))
	e.refillPrepSubj = int32(r.konst("refillPrepSubj"))
	e.refillPrepTv = int32(r.konst("refillPrepTv"))
	e.refillGrowSpans = int32(r.konst("refillGrowSpans"))
	e.refillGrowReplace = int32(r.konst("refillGrowReplace"))
	e.refillShrinkSpans = int32(r.konst("refillShrinkSpans"))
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

// emitStorePtr stores the pointer in valReg into [addrReg + 0], calling
// storeRef if the collector is marking and the slot value changes.
// Preserves rRX; clobbers all other vregs (safe under StoreRefClobber).
func (e *emitter) emitStorePtr(addrReg, valReg vreg) {
	m := e.m
	// Move into canonical (r0=addr, r1=val) without clobbering either.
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
	m.Load(r2, rRX, e.offRxSaveCtx)
	m.Load(r2, r2, e.offCtxConsts7)
	m.LoadU8(r2, r2, 0)
	m.Op(aluTest, r2, r2, false)
	slow := m.NewLabel()
	m.Jcc(condNE, slow)
	m.Store(r0, 0, r1)
	m.Jmp(done)
	m.Bind(slow)
	m.LeaLabel(r8, done)
	m.Jmp(e.storePtrSlow)
	m.Bind(done)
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
	m.Jcc(condG, keep)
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
	m.Bind(keep)
	m.Load(r8, rRX, tmp)
	m.Bind(store)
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
func (e *emitter) emitInterruptSetup(flagInR7 bool, loop loopKind, pin string) {
	m := e.m
	noInt := m.NewLabel()
	hasInt := m.NewLabel()
	m.Load(r8, r2, e.offRTAbort)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condNE, hasInt)
	m.Load(r6, r2, e.offRTCtx) // interface itab word of r.ctx
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condE, noInt)
	m.Load(r8, rRX, e.offRxBgCtx)
	m.Op(aluCmp, r6, r8, true)
	m.Jcc(condE, noInt)
	m.Load(r8, rRX, e.offRxTodoCtx)
	m.Op(aluCmp, r6, r8, true)
	if pin == "" {
		m.Jcc(condNE, hasInt)
		m.Bind(noInt)
	} else {
		// A pin's padding is laid after a jump, where no path runs.
		m.Jcc(condE, noInt)
		m.Jmp(hasInt)
		e.pin(pin, noInt)
	}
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
		m.Bind(cp)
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
			m.Load(r2, r4, e.offStrS)
		}
		m.Load(r3, r4, e.offStrLen)
		m.Load(r11, rRX, e.offRxSavePos)
		m.Jmp(tickDone)
	})
}

// pinTargets are where the routines' code that matches run through is laid
// in the routines' code (amd64's), modulo 4 KB: where it was at 8a18e84f1,
// where the timings of the routines were taken, so that code a change adds
// or takes away elsewhere moves none of it. The routines are laid at one
// place in the binary (layoutlock.txt's XR), but each of their points
// moved with everything a change laid before it: the interrupt check's
// work, laid within exec, had moved every routine and subroutine after
// it, and a replace of a literal was 9% slower on the Ryzen 5 3600 at
// every placement for it. Emit pads before each pin, where no path runs,
// until each is at its target (pin).
//
// A pin is a point the matches' paths run through on every call or every
// match: each routine's entry, the code after an interrupt check that a
// routine's every call passes, and the subroutines that every match of
// their kind calls. To pin a new point, call e.pin where it is laid, after
// an unconditional jump, and give it here the offset the routines had it
// at in the build the timings are of; to move a pinned point on purpose,
// change its target here, and time the routines' rows at the new place.
var pinTargets = map[string]int{
	// exec's and test's code after the interrupt check, which every call
	// of RegExp.prototype.exec and test runs to its match.
	"execSetup": 978,
	// The literal searches: a pattern that is a literal, or starts with
	// one, finds its matches with them -- over one-byte strings, over
	// UTF-16 strings for an ASCII literal and for any, and the same for
	// a literal that ignores case.
	"scanLitSub":      8447,
	"scanLitWideSub":  8751,
	"scanLitUnitsSub": 9040,
	"scanFoldSub":     9318,
	"scanFoldWideSub": 9696,
	// The copy every replace's result is built with.
	"copyBytesSub": 10073,
	// The UTF-16 subject's conversions and checks every match over one
	// runs: a unit index to its byte, a byte span's units, and a
	// replace's segments.
	"utf16UnitToByteSub": 10144,
	"countUTF16UnitsSub": 10304,
	"checkSegUTF16Sub":   10400,
	// replace's and replaceAll's entry, and their code after the
	// interrupt check, which every call runs to its first match.
	"replace":      10624,
	"replaceSetup": 11481,
	// The array of match's and split's results, which every call builds.
	"fillArrAndReturn": 20768,
	// match's, split's and search's entries.
	"match":  22784,
	"split":  27104,
	"search": 32512,
}

// pin binds l, the point name of pinTargets, after the padding Emit found
// for it (e.pinPads), and notes where it is (e.pinAt). It is laid after an
// unconditional jump, so that no path runs the padding: Emit fails where
// any instruction lies between the last jump and the padding (pinMasm).
func (e *emitter) pin(name string, l label) {
	m := e.m
	pm := m.(*pinMasm)
	if !pm.jumped && e.pinLoose == "" {
		e.pinLoose = name
	}
	from := m.NewLabel()
	m.Bind(from)
	e.pinGaps = append(e.pinGaps, pinGap{name, pm.afterJump, pm.alignFrom, pm.alignTo, from})
	if p := e.pinPads[name]; p > 0 {
		m.Pad(p)
	}
	m.Bind(l)
	e.pinAt[name] = l
	e.pinOrder = append(e.pinOrder, name)
}

// pinGap is where a pin's padding starts (from), where the last jump
// before it ended (afterJump) and where the last alignment began and ended:
// no path can run into the padding where from is afterJump, or where an
// alignment lies between the two and nothing else.
type pinGap struct {
	name               string
	afterJump          label
	alignFrom, alignTo label
	from               label
}

// loose reports whether an instruction a path runs lies between g's jump
// and its padding.
func (g pinGap) loose(m masm) bool {
	at, from := m.Offset(g.afterJump), m.Offset(g.from)
	if at == from {
		return false
	}
	return m.Offset(g.alignFrom) != at || m.Offset(g.alignTo) != from
}

// pinMasm lays the routines, binding a label after each unconditional jump
// (afterJump) and around each alignment, so that pin can tell that no
// instruction lies between that jump and its padding.
type pinMasm struct {
	masm
	afterJump          label
	jumped             bool
	alignFrom, alignTo label
}

func (m *pinMasm) Jmp(l label)   { m.masm.Jmp(l); m.mark() }
func (m *pinMasm) JmpReg(r vreg) { m.masm.JmpReg(r); m.mark() }

func (m *pinMasm) Align(n int) {
	m.alignFrom = m.masm.NewLabel()
	m.masm.Bind(m.alignFrom)
	m.masm.Align(n)
	m.alignTo = m.masm.NewLabel()
	m.masm.Bind(m.alignTo)
}

func (m *pinMasm) mark() {
	m.afterJump = m.masm.NewLabel()
	m.masm.Bind(m.afterJump)
	m.jumped = true
}

// emitCold lays the code the routines put off their paths (e.cold), after
// every routine, so that the paths' own code stays where it was.
func (e *emitter) emitCold() {
	for _, f := range e.cold {
		f()
	}
	e.cold = nil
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
		m.Load(r2, rRX, e.offRxSaveRec)
		m.Load(r2, r2, e.offRORdRe)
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
		}
	}
	check(miss)
	m.Jmp(ok)
	m.Bind(miss)
	m.MovImm(r1, uint64(e.refillGroupsLayout))
	afterGL := m.NewLabel()
	m.LeaLabel(r0, afterGL)
	m.Load(r8, rRX, e.offRxRefill)
	m.JmpReg(r8)
	m.Bind(afterGL)
	check(e.bail)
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
	e.pinAt = map[string]label{}
	e.returnMiss = m.NewLabel()
	e.returnHit = m.NewLabel()
	e.giveAndReturn = m.NewLabel()
	e.storePtrSlow = m.NewLabel()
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
	m.MovImm(r10, e.objectBits)
	m.Op(aluCmp, r8, r10, true)
	m.Jcc(condNE, e.bail)
	m.Load(r3, r9, e.offCtxGoArgs+24) // r3 = o (*Object / *regexpObject)
	m.Store(rRX, e.offRxSaveRec, r3)

	m.Load(r8, r9, e.offCtxGoArgs+32)
	m.MovImm(r10, e.stringBits)
	m.Op(aluCmp, r8, r10, true)
	m.Jcc(condNE, e.bail)
	m.Load(r4, r9, e.offCtxGoArgs+40) // r4 = subj (*String)
	m.Store(rRX, e.offRxSaveSubj, r4)
	m.Store(rRX, e.offRxSaveFlag, r7)

	// Flatten rope subject in place via refill stub if subj.left != nil.
	subjFlat := m.NewLabel()
	m.Load(r8, r4, e.offStrLeft)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, subjFlat)
	m.MovImm(r1, uint64(e.refillPrepSubj))
	afterPrepExec := m.NewLabel()
	m.LeaLabel(r0, afterPrepExec)
	m.Load(r8, rRX, e.offRxRefill)
	m.JmpReg(r8)
	m.Bind(afterPrepExec)
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r3, rRX, e.offRxSaveRec)
	m.Load(r4, rRX, e.offRxSaveSubj)
	m.Load(r5, r2, e.offRTRealm)
	m.Load(r6, r5, e.offRealmRx)
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.Bind(subjFlat)

	// Fast RegExp shape check: o.shape == rxRealm.initShape && ro.rd.realm != nil.
	m.Load(r8, r3, e.offObjShape)
	m.Load(r10, r6, e.offRxRealmInit)
	m.Op(aluCmp, r8, r10, true)
	m.Jcc(condNE, e.bail)
	m.Load(r8, r3, e.offRORdRealm)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, e.bail)

	// For test: require RegExp.prototype.shape.pristine != 0 (execIsBuiltin).
	protoOK := m.NewLabel()
	m.OpImm(aluTest, r7, flagTest, false)
	m.Jcc(condE, protoOK)
	m.Load(r8, r5, e.offRealmProtoR)
	m.Load(r8, r8, e.offObjShape)
	m.LoadU8(r8, r8, e.offShapePrist)
	m.Op(aluTest, r8, r8, false)
	m.Jcc(condE, e.bail)
	m.Bind(protoOK)

	// Load re = ro.rd.re, core = *re, fast = core + fastOffset.
	m.Load(r8, r3, e.offRORdRe)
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

	// Check subj.ascii -> flagWide.
	isASCII := m.NewLabel()
	m.LoadU8(r8, r4, e.offStrASCII)
	m.Op(aluTest, r8, r8, false)
	m.Jcc(condNE, isASCII)
	m.OpImm(aluOr, r7, flagWide, false)
	m.Store(rRX, e.offRxSaveFlag, r7)
	// Materialize UTF-16 code units (subj.aux) if not yet cached.
	m.Load(r8, r4, e.offStrLen)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, isASCII)
	m.Load(r8, r4, e.offStrAux)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condNE, isASCII)
	m.MovImm(r1, uint64(e.refillPrepSubj))
	afterWidePrep := m.NewLabel()
	m.LeaLabel(r0, afterWidePrep)
	m.Load(r8, rRX, e.offRxRefill)
	m.JmpReg(r8)
	m.Bind(afterWidePrep)
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r3, rRX, e.offRxSaveRec)
	m.Load(r4, rRX, e.offRxSaveSubj)
	m.Load(r5, r2, e.offRTRealm)
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r8, r4, e.offStrAux)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, e.bail)
	m.Bind(isASCII)

	// Entry point shared by non-global RoutineMatch (r2=rt, r3=rec, r4=subj,
	// r5=realm, r7=flag, r10=fast; saveRec/saveSubj/saveFast/saveN stored).
	m.Bind(e.execFromMatch)

	// Live exec on /d (hasIndices) bails before matching to avoid double-matching.
	// Named groups load groupsLayout eagerly (bailing only if gl.shape == nil, e.g. >16 names).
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
	// names require the shared template gl.shape != nil.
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
	m.Bind(grpShapeOK)
	// Reload live registers clobbered by emitLoadGroupsLayout.
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r3, rRX, e.offRxSaveRec)
	m.Load(r4, rRX, e.offRxSaveSubj)
	m.Load(r5, r2, e.offRTRealm)
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Bind(liveShapeOK)

	// Interrupt / deadline check: if r.abort != nil or r.ctx has a
	// cancellation channel, go to Go where the runtime is stopped already.
	e.emitInterruptSetup(true, loopNone, "execSetup")

	// Check lastIndex (o.valp[0]) is a number (num < numberLimit).
	m.Load(r8, r3, e.offObjValp)
	m.Load(r11, r8, 0) // r11 = lastIndex num bits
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
	// r11 = start, r4 = subj, r5 = realm, r7 = saveFlag, r9 = fast.Flags, r10 = fast.
	m.Load(r8, r4, e.offStrLen) // r8 = subj.length
	m.Op(aluCmp, r11, r8, true)
	inRange := m.NewLabel()
	m.Jcc(condBE, inRange)
	// start > subj.length: reset lastIndex = 0 and return miss!
	m.Load(r3, rRX, e.offRxSaveRec)
	m.Load(r3, r3, e.offObjValp)
	m.StoreImm(r3, 0, 0)
	m.Jmp(e.returnMiss)

	m.Bind(inRange)
	// KI-39: if wide && (flags & FlagUnicode) && start > 0 && start < subj.length:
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
	m.Load(r0, r4, e.offStrAux) // r0 = *uint16
	m.LoadIdx16(r1, r0, r11)    // u16[start]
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
	// At this point: r4 = subj, r7 = saveFlag, r8 = subjLen, r9 = fast.Flags,
	// r10 = fast, r11 = start, r0 = capsPtr.
	// ------------------------------------------------------------------
	matchHit := m.NewLabel()
	matchMiss := m.NewLabel()
	wideMatch := m.NewLabel()

	m.OpImm(aluTest, r7, flagWide, false)
	m.Jcc(condNE, wideMatch)

	// ==== ASCII match ====
	m.Load(r2, r4, e.offStrS) // r2 = subjPtr
	m.MovRR(r3, r8)           // r3 = subjLen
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
	m.Bind(clsLoop)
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
	m.Load(r4, rRX, e.offRxSaveSubj)
	m.Load(r2, r4, e.offStrS)
	m.Load(r3, r4, e.offStrLen)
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
	// r4 = subj, r8 = subjLen, r9 = fast.Flags, r10 = fast, r11 = start, r0 = capsPtr
	m.Bind(wideMatch)
	m.Load(r2, r4, e.offStrAux) // r2 = *uint16
	m.MovRR(r3, r8)             // r3 = u16Len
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
	m.Load(r3, rRX, e.offRxSaveRec)
	m.Load(r3, r3, e.offObjValp)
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
	// unused (dead) -> need rxRealm.dummy != nil.
	notUnused := m.NewLabel()
	m.OpImm(aluTest, r7, flagUnused, false)
	m.Jcc(condE, notUnused)
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r2, r2, e.offRTRealm)
	m.Load(r2, r2, e.offRealmRx)
	m.Load(r3, r2, e.offRxRealmDum)
	m.Op(aluTest, r3, r3, true)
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

	// Verify e.site == site, e.n == n, e.cell == clean, e.arr != nil, e.arr.shape == ml.shape.
	m.Load(r0, r10, e.offREntSite)
	m.Op(aluCmp, r0, r5, true)
	m.Jcc(condNE, e.bail)
	m.Load(r0, r10, e.offREntN)
	m.Op(aluCmp, r0, r6, true)
	m.Jcc(condNE, e.bail)
	m.Load(r0, r10, e.offREntCell)
	m.Op(aluCmp, r0, r11, true)
	m.Jcc(condNE, e.bail)
	m.Load(r9, r10, e.offREntArr) // r9 = e.arr
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, e.bail)
	m.Load(r0, r9, e.offObjShape)
	m.Op(aluCmp, r0, r8, true)
	m.Jcc(condNE, e.bail)

	// Verify e.held == &locals[site.l] (this frame owns the reused entry).
	m.Load(r0, r5, e.offSiteL)
	m.ShiftImm(shiftLeft, r0, 4, true)
	m.Op(aluAdd, r0, r3, true) // r0 = held
	m.Load(r1, r10, e.offREntHeld)
	m.Op(aluCmp, r0, r1, true)
	m.Jcc(condNE, e.bail)

	// Verify len(e.strs) >= n and !piecesIn(e.sHeld, e.strs).
	m.Load(r0, r10, e.offREntStrs+8) // len(e.strs)
	m.Op(aluCmp, r0, r6, true)
	m.Jcc(condB, e.bail)
	m.Load(r4, r10, e.offREntStrs) // r4 = &e.strs[0]

	piecesOK := m.NewLabel()
	m.Load(r1, r10, e.offREntSHeld) // r1 = e.sHeld
	m.Op(aluTest, r1, r1, true)
	m.Jcc(condE, piecesOK)
	m.Load(r0, r1, 0) // e.sHeld.num
	m.MovImm(r2, e.stringBits)
	m.Op(aluCmp, r0, r2, true)
	m.Jcc(condNE, piecesOK)
	m.Load(r0, r1, 8) // e.sHeld.ref (*String)
	m.Op(aluCmp, r0, r4, true)
	m.Jcc(condB, piecesOK)
	// last = &e.strs[len-1]
	m.Load(r2, r10, e.offREntStrs+8)
	m.OpImm(aluSub, r2, 1, true)
	m.ImulImm(r2, r2, e.sizeStr)
	m.Op(aluAdd, r2, r4, true)
	m.Op(aluCmp, r0, r2, true)
	m.Jcc(condBE, e.bail) // e.sHeld holds a piece of e.strs -> bail!
	m.Bind(piecesOK)

	// Reuse entry hit! Save arr and strs, mark flagReuse.
	m.Store(rRX, e.offRxSaveArr, r9)
	m.Store(rRX, e.offRxSaveStrs, r4)
	m.OpImm(aluOr, r7, flagReuse, false)
	m.Store(rRX, e.offRxSaveFlag, r7)
	m.Jmp(commitHit)

	// Fresh matchBlock pool (n = 1..4) or single-alloc refill (n = 5..32):
	m.Bind(tryPool)
	ensureGroups := m.NewLabel()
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
	m.Jcc(condNE, ensureGroups)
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
	m.Jmp(ensureGroups)

	// Large capture count (n = 5..32): allocate via jitRegExpRefillStub BEFORE commitHit.
	m.Bind(allocLargeMatch)
	m.MovImm(r1, uint64(e.refillMatchAlloc))
	afterMatchAlloc := m.NewLabel()
	m.LeaLabel(r0, afterMatchAlloc)
	m.Load(r2, rRX, e.offRxRefill)
	m.JmpReg(r2)
	m.Bind(afterMatchAlloc)
	m.Load(r3, rRX, e.offRxSaveArrObj)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, e.bail)

	// If HasNamed != 0, ensure groupsPools[m-1] (m = 1..8) or saveGrpObj (m > 8)
	// BEFORE commitHit so commitHit remains 100% infallible.
	m.Bind(ensureGroups)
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
	m.Jcc(condNE, commitHit)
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
	m.Jmp(commitHit)

	m.Bind(allocLargeGrp)
	m.MovImm(r1, uint64(e.refillGrpAlloc))
	afterGrpAlloc := m.NewLabel()
	m.LeaLabel(r0, afterGrpAlloc)
	m.Load(r2, rRX, e.offRxRefill)
	m.JmpReg(r2)
	m.Bind(afterGrpAlloc)
	m.Load(r3, rRX, e.offRxSaveGrpObj)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, e.bail)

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
	m.Load(r3, rRX, e.offRxSaveRec)
	m.Load(r3, r3, e.offObjValp)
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

	// legacyRegExp.input = subj (skip write if unchanged).
	m.Load(r4, rRX, e.offRxSaveSubj)
	skipLegIn := m.NewLabel()
	m.Load(r2, r5, e.offRealmLegIn)
	m.Op(aluCmp, r2, r4, true)
	m.Jcc(condE, skipLegIn)
	m.Lea(r0, r5, e.offRealmLegIn)
	e.emitStorePtr(r0, r4)
	m.Bind(skipLegIn)

	// legacyRegExp.subject = subj (skip write if unchanged).
	m.Load(r5, rRX, e.offRxRT)
	m.Load(r5, r5, e.offRTRealm)
	m.Load(r4, rRX, e.offRxSaveSubj)
	skipLegSub := m.NewLabel()
	m.Load(r2, r5, e.offRealmLegSub)
	m.Op(aluCmp, r2, r4, true)
	m.Jcc(condE, skipLegSub)
	m.Lea(r0, r5, e.offRealmLegSub)
	e.emitStorePtr(r0, r4)
	m.Bind(skipLegSub)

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
	m.Load(r3, r2, e.offRxRealmDum)
	e.emitStoreKeepObj(r3)
	m.MovImm(r8, e.objectBits)
	m.Jmp(e.giveAndReturn)

	// Case C: live exec (reuseHit OR pooled fresh matchBlock).
	m.Bind(notDeadHit)
	isPool := m.NewLabel()
	fillArr := m.NewLabel()
	m.OpImm(aluTest, r7, flagReuse, false)
	m.Jcc(condE, isPool)

	// Reuse path: arr is in saveArr, strs in saveStrs. Root arr in Keep first.
	m.Load(r3, rRX, e.offRxSaveArr)
	e.emitStoreKeepObj(r3)
	m.Jmp(fillArr)

	// Fresh pool path (n = 1..4) or pre-allocated large match (n = 5..32):
	m.Bind(isPool)
	m.Load(r6, rRX, e.offRxSaveN) // r6 = n
	useLargeMatch := m.NewLabel()
	m.OpImm(aluCmp, r6, e.poolMax, true)
	m.Jcc(condA, useLargeMatch)

	m.Load(r2, rRX, e.offRxRT)
	m.Load(r2, r2, e.offRTRealm)
	m.Load(r2, r2, e.offRealmRx)
	m.Lea(r3, r6, -1)
	m.ImulImm(r3, r3, e.sizePool)
	m.Lea(r4, r2, e.offRxRealmPool)
	m.Op(aluAdd, r4, r3, true) // r4 = pool
	m.Load(r5, r4, e.offPoolCount)
	m.OpImm(aluSub, r5, 1, true) // cnt = pool.Count - 1
	m.Lea(r2, r4, e.offPoolObjects)
	m.LoadIdx64(r3, r2, r5) // r3 = arr = pool.Objects[cnt]
	m.Store(rRX, e.offRxSaveArr, r3)
	// strs = arr + offMatchInline + n*16
	m.MovRR(r7, r6)
	m.ShiftImm(shiftLeft, r7, 4, true)
	m.Lea(r8, r3, e.offMatchInline)
	m.Op(aluAdd, r8, r7, true)
	m.Store(rRX, e.offRxSaveStrs, r8)
	// FIRST root arr in the call's keep cell before clearing the pool slot.
	e.emitStoreKeepObj(r3)
	// SECOND decrement pool.Count and clear pool.Objects[cnt] = nil.
	m.Load(r6, rRX, e.offRxSaveN)
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r2, r2, e.offRTRealm)
	m.Load(r2, r2, e.offRealmRx)
	m.Lea(r3, r6, -1)
	m.ImulImm(r3, r3, e.sizePool)
	m.Lea(r4, r2, e.offRxRealmPool)
	m.Op(aluAdd, r4, r3, true)
	m.Load(r5, r4, e.offPoolCount)
	m.OpImm(aluSub, r5, 1, true)
	m.Store(r4, e.offPoolCount, r5)
	m.ShiftImm(shiftLeft, r5, 3, true)
	m.Lea(r0, r4, e.offPoolObjects)
	m.Op(aluAdd, r0, r5, true)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)
	m.Jmp(fillArr)

	// Large match path (n = 5..32): root saveArrObj in Keep, clear saveArrObj.
	// Keep saveStrsObj rooted until fillDone completes.
	m.Bind(useLargeMatch)
	m.Load(r3, rRX, e.offRxSaveArrObj)
	m.Store(rRX, e.offRxSaveArr, r3)
	m.Load(r8, rRX, e.offRxSaveStrsObj)
	m.Store(rRX, e.offRxSaveStrs, r8)
	e.emitStoreKeepObj(r3)
	m.Lea(r0, rRX, e.offRxSaveArrObj)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)

	// Shared fill loop for both reuseHit (n = 1..16) and fresh pool (n = 1..4) / large (5..32).
	m.Bind(fillArr)
	m.StoreImm(rRX, e.offRxSaveIdx, 0)
	m.StoreImm(rRX, e.offRxCurUnit, 0)
	m.StoreImm(rRX, e.offRxCurByte, 0)
	fillLoop := m.NewLabel()
	fillDone := m.NewLabel()
	fillNext := m.NewLabel()
	m.Bind(fillLoop)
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

	// elemAddr = arr.extAt().elems + i*16.
	m.Load(r8, rRX, e.offRxSaveArr)
	m.Load(r8, r8, e.offObjElems)
	m.Op(aluAdd, r8, r3, true) // r8 = &elems[i]

	// Case 1: lo < 0 || hi < 0 -> Undefined.
	participated := m.NewLabel()
	m.MovRR(r0, r4)
	m.Op(aluOr, r0, r5, true)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condNS, participated)
	m.MovImm(r0, e.undefBits)
	m.Store(r8, 0, r0)
	m.Load(r1, r8, 8)
	m.Op(aluTest, r1, r1, true)
	m.Jcc(condE, fillNext)
	m.Lea(r0, r8, 8)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)
	m.Jmp(fillNext)

	// Case 2: lo == hi -> emptyString.
	m.Bind(participated)
	notEmptyCap := m.NewLabel()
	m.Op(aluCmp, r4, r5, true)
	m.Jcc(condNE, notEmptyCap)
	m.MovImm(r0, e.stringBits)
	m.Store(r8, 0, r0)
	m.Lea(r0, r8, 8)
	m.Load(r1, rRX, e.offRxEmptyStr)
	e.emitStorePtr(r0, r1)
	m.Jmp(fillNext)

	// Case 3: lo == 0 && hi == subj.length -> subj itself.
	m.Bind(notEmptyCap)
	sliceCap := m.NewLabel()
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condNE, sliceCap)
	m.Load(r9, rRX, e.offRxSaveSubj)
	m.Load(r10, r9, e.offStrLen)
	m.Op(aluCmp, r5, r10, true)
	m.Jcc(condNE, sliceCap)
	m.MovImm(r0, e.stringBits)
	m.Store(r8, 0, r0)
	m.Lea(r0, r8, 8)
	e.emitStorePtr(r0, r9)
	m.Jmp(fillNext)

	// Case 4: proper substring [lo, hi) in &strs[i] (or UTF-16 slice).
	m.Bind(sliceCap)
	wideSliceCap := m.NewLabel()
	m.Load(r0, rRX, e.offRxSaveFlag)
	m.OpImm(aluTest, r0, flagWide, false)
	m.Jcc(condNE, wideSliceCap)
	m.ImulImm(r9, r6, e.sizeStr)
	m.Load(r10, rRX, e.offRxSaveStrs)
	m.Op(aluAdd, r9, r10, true) // r9 = &strs[i]
	m.MovRR(r11, r5)
	m.Op(aluSub, r11, r4, true) // r11 = hi - lo
	m.Store(r9, e.offStrS+8, r11)
	m.Store(r9, e.offStrLen, r11)
	m.MovImm(r0, 1)
	m.Store8(r9, e.offStrASCII, r0)
	m.MovImm(r0, 0)
	m.Store8(r9, e.offStrEndsH, r0)
	m.Store8(r9, e.offStrStartsL, r0)

	// Clear strs[i].aux if non-nil (possible on reused String after UTF-16).
	auxClear := m.NewLabel()
	m.Load(r0, r9, e.offStrAux)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condE, auxClear)
	m.Lea(r0, r9, e.offStrAux)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)
	// Reload r6=i, r9=&strs[i], r4=lo after storePtr!
	m.Load(r6, rRX, e.offRxSaveIdx)
	m.ImulImm(r9, r6, e.sizeStr)
	m.Load(r10, rRX, e.offRxSaveStrs)
	m.Op(aluAdd, r9, r10, true)
	m.Load(r2, rRX, e.offRxSaveCaps)
	m.MovRR(r3, r6)
	m.ShiftImm(shiftLeft, r3, 4, true)
	m.Op(aluAdd, r2, r3, true)
	m.Load(r4, r2, 0) // lo
	m.Bind(auxClear)

	// strs[i].s.ptr = subj.s.ptr + lo (pointer store through barrier!).
	m.Load(r10, rRX, e.offRxSaveSubj)
	m.Load(r1, r10, e.offStrS)
	m.Op(aluAdd, r1, r4, true) // r1 = subj.s.ptr + lo
	m.Lea(r0, r9, e.offStrS)
	e.emitStorePtr(r0, r1)

	// elems[i] = Str(&strs[i]).
	m.Load(r6, rRX, e.offRxSaveIdx)
	m.MovRR(r3, r6)
	m.ShiftImm(shiftLeft, r3, 4, true)
	m.Load(r8, rRX, e.offRxSaveArr)
	m.Load(r8, r8, e.offObjElems)
	m.Op(aluAdd, r8, r3, true) // &elems[i]
	m.MovImm(r0, e.stringBits)
	m.Store(r8, 0, r0)
	m.ImulImm(r1, r6, e.sizeStr)
	m.Load(r10, rRX, e.offRxSaveStrs)
	m.Op(aluAdd, r1, r10, true) // &strs[i]
	m.Lea(r0, r8, 8)
	e.emitStorePtr(r0, r1)
	m.Jmp(fillNext)

	m.Bind(wideSliceCap)
	e.emitFillUTF16Slice(true, fillNext)

	m.Bind(fillNext)
	m.Load(r6, rRX, e.offRxSaveIdx)
	m.OpImm(aluAdd, r6, 1, true)
	m.Store(rRX, e.offRxSaveIdx, r6)
	m.Jmp(fillLoop)

	// Finish array fields: vals[0] = Int(caps[0]), vals[1] = Str(subj).
	m.Bind(fillDone)
	m.Load(r8, rRX, e.offRxSaveArr)
	m.Load(r9, r8, e.offObjValp)
	m.Load(r2, rRX, e.offRxSaveCaps)
	m.Load(r0, r2, 0) // caps[0]
	m.CvtI64ToF(f0, r0)
	m.MovFToGPR(r0, f0)
	m.Store(r9, 0, r0) // vals[0].num = Int(caps[0]); vals[0].ref already nil
	m.MovImm(r0, e.stringBits)
	m.Store(r9, 16, r0) // vals[1].num = stringBits
	m.Lea(r0, r9, 24)
	m.Load(r1, rRX, e.offRxSaveSubj)
	e.emitStorePtr(r0, r1)
	// Clear saveStrsObj if set (large match path n = 5..32).
	matchStrsDone := m.NewLabel()
	m.Load(r0, rRX, e.offRxSaveStrsObj)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condE, matchStrsDone)
	m.Lea(r0, rRX, e.offRxSaveStrsObj)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)
	m.Bind(matchStrsDone)

	// Populate arr.vals()[2] = Obj(groups) if HasNamed != 0.
	namedDone := m.NewLabel()
	m.Load(r10, rRX, e.offRxSaveFast)
	m.LoadU8(r0, r10, e.offFastHasNamed)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condE, namedDone)

	m.Load(r8, rRX, e.offRxSaveGL)
	m.Load(r6, r8, e.offGLRawNames+8) // r6 = m
	useLargeGrp := m.NewLabel()
	haveGrpObj := m.NewLabel()
	m.OpImm(aluCmp, r6, e.groupsPoolMax, true)
	m.Jcc(condA, useLargeGrp)

	// Pop blank groups object from rxRealm.groupsPools[m-1].
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r2, r2, e.offRTRealm)
	m.Load(r2, r2, e.offRealmRx)
	m.Lea(r3, r6, -1)
	m.ImulImm(r3, r3, e.sizePool)
	m.Lea(r4, r2, e.offRxRealmGrpPool)
	m.Op(aluAdd, r4, r3, true)
	m.Load(r5, r4, e.offPoolCount)
	m.OpImm(aluSub, r5, 1, true)
	m.Lea(r2, r4, e.offPoolObjects)
	m.LoadIdx64(r3, r2, r5) // r3 = grpObj
	m.Store(rRX, e.offRxSaveGrp, r3)
	// 1. Set grpObj.shape = gl.shape via storePtr.
	m.Lea(r0, r3, e.offObjShape)
	m.Load(r1, r8, e.offGLShape)
	e.emitStorePtr(r0, r1)
	// 2. Root grpObj in arr.vals()[2] BEFORE clearing pool slot.
	m.Load(r2, rRX, e.offRxSaveArr)
	m.Load(r2, r2, e.offObjValp)
	m.MovImm(r0, e.objectBits)
	m.Store(r2, 32, r0)
	m.Lea(r0, r2, 40)
	m.Load(r1, rRX, e.offRxSaveGrp)
	e.emitStorePtr(r0, r1)
	// 3. Decrement pool.Count and clear pool.Objects[cnt] = nil.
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
	m.OpImm(aluSub, r5, 1, true)
	m.Store(r4, e.offPoolCount, r5)
	m.ShiftImm(shiftLeft, r5, 3, true)
	m.Lea(r0, r4, e.offPoolObjects)
	m.Op(aluAdd, r0, r5, true)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)
	m.Jmp(haveGrpObj)

	// Large groups object (m > 8): use pre-allocated saveGrpObj (already carries
	// its own non-shared shape from jitRxRefillGrpAlloc).
	m.Bind(useLargeGrp)
	m.Load(r3, rRX, e.offRxSaveGrpObj)
	m.Store(rRX, e.offRxSaveGrp, r3)
	m.Load(r2, rRX, e.offRxSaveArr)
	m.Load(r2, r2, e.offObjValp)
	m.MovImm(r0, e.objectBits)
	m.Store(r2, 32, r0)
	m.Lea(r0, r2, 40)
	m.Load(r1, rRX, e.offRxSaveGrp)
	e.emitStorePtr(r0, r1)
	m.Lea(r0, rRX, e.offRxSaveGrpObj)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)

	// Fill grpObj.valp[j] for j = 0 .. m-1 from arr.elems via gl.groups[j].
	m.Bind(haveGrpObj)
	m.StoreImm(rRX, e.offRxSaveIdx, 0)
	gFillLoop := m.NewLabel()
	gFillNext := m.NewLabel()
	m.Bind(gFillLoop)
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
	m.Load(r9, r9, e.offObjElems) // r9 = &elems[0]
	m.MovImm(r10, e.undefBits)

	gsScan := m.NewLabel()
	gsNotFound := m.NewLabel()
	m.Bind(gsScan)
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condE, gsNotFound)
	m.Load(r3, r4, 0) // k = gs[p]
	m.ShiftImm(shiftLeft, r3, 4, true)
	m.Op(aluAdd, r3, r9, true) // &elems[k]
	m.Load(r0, r3, 0)          // elems[k].num
	m.Op(aluCmp, r0, r10, true)
	gsFound := m.NewLabel()
	m.Jcc(condNE, gsFound)
	m.OpImm(aluAdd, r4, 8, true)
	m.OpImm(aluSub, r5, 1, true)
	m.Jmp(gsScan)

	// No group for this name participated -> Undefined (ref is already nil).
	m.Bind(gsNotFound)
	m.Load(r2, rRX, e.offRxSaveGrp)
	m.Load(r2, r2, e.offObjValp)
	m.MovRR(r3, r6)
	m.ShiftImm(shiftLeft, r3, 4, true)
	m.Op(aluAdd, r2, r3, true)
	m.Store(r2, 0, r10)
	m.Jmp(gFillNext)

	// Group k participated: copy elems[k] into grpObj.valp[j].
	m.Bind(gsFound)
	m.Load(r1, r3, 8) // elems[k].ref (*String)
	m.Load(r2, rRX, e.offRxSaveGrp)
	m.Load(r2, r2, e.offObjValp)
	m.MovRR(r3, r6)
	m.ShiftImm(shiftLeft, r3, 4, true)
	m.Op(aluAdd, r2, r3, true)
	m.Store(r2, 0, r0) // num = stringBits
	m.Lea(r0, r2, 8)
	e.emitStorePtr(r0, r1)

	m.Bind(gFillNext)
	m.Load(r6, rRX, e.offRxSaveIdx)
	m.OpImm(aluAdd, r6, 1, true)
	m.Store(rRX, e.offRxSaveIdx, r6)
	m.Jmp(gFillLoop)

	m.Bind(namedDone)
	m.MovImm(r8, e.objectBits)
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
	// return to JIT caller with r8 = result num bits, rRX = ctx.
	// ------------------------------------------------------------------
	m.Bind(e.giveAndReturn)
	fastRet := m.NewLabel()
	m.Load(r1, rRX, e.offRxSaveSt)
	m.Load(r2, r1, e.offStGive) // r2 = *abi.ObjectPool
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, fastRet)

	// Slow path: return RegExp literal receiver to its pool (jitRegExpLeafGive).
	m.Store(rRX, e.offRxSaveIdx, r8) // preserve result num word across storePtr
	giveDone := m.NewLabel()
	m.Load(r3, r2, e.offPoolCount)
	m.Load(r4, r2, e.offPoolSize)
	m.Op(aluCmp, r3, r4, true)
	m.Jcc(condAE, giveDone)
	// Check r.proto.regexp.shape == r.regexpProtoShape && pristine != 0.
	m.Load(r5, rRX, e.offRxRT)
	m.Load(r5, r5, e.offRTRealm)
	m.Load(r6, r5, e.offRealmProtoR)
	m.Load(r7, r6, e.offObjShape)
	m.Load(r9, r5, e.offRealmProtoS)
	m.Op(aluCmp, r7, r9, true)
	m.Jcc(condNE, giveDone)
	m.LoadU8(r9, r7, e.offShapePrist)
	m.Op(aluTest, r9, r9, false)
	m.Jcc(condE, giveDone)
	// Check pool.Proto == r.proto.regexp, ro.rd.re == &ro.re, ro.rd.realm == r.Realm.
	m.Load(r9, r2, e.offPoolProto)
	m.Op(aluCmp, r9, r6, true)
	m.Jcc(condNE, giveDone)
	m.Load(r10, rRX, e.offRxSaveRec) // o (*regexpObject)
	m.Load(r9, r10, e.offRORdRe)
	m.Lea(r11, r10, e.offRORe)
	m.Op(aluCmp, r9, r11, true)
	m.Jcc(condNE, giveDone)
	m.Load(r9, r10, e.offRORdRealm)
	m.Op(aluCmp, r9, r5, true)
	m.Jcc(condNE, giveDone)
	// Reset o.valp[0] = 0.0, push o to pool.Objects[count], increment pool.Count.
	m.Load(r9, r10, e.offObjValp)
	m.StoreImm(r9, 0, 0)
	m.Lea(r9, r3, 1)
	m.Store(r2, e.offPoolCount, r9)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Lea(r0, r2, e.offPoolObjects)
	m.Op(aluAdd, r0, r3, true)
	e.emitStorePtr(r0, r10)
	m.Bind(giveDone)
	m.Load(r8, rRX, e.offRxSaveIdx)

	m.Bind(fastRet)
	// Release oversized dynamic spansBuf (> spansShrink) so peak heap stays bounded.
	noShrinkSpans := m.NewLabel()
	m.Load(r2, rRX, e.offRxSpansCap)
	m.OpImm(aluCmp, r2, e.spansShrink, true)
	m.Jcc(condBE, noShrinkSpans)
	m.Store(rRX, e.offRxSaveIdx, r8)
	m.MovImm(r1, uint64(e.refillShrinkSpans))
	afterShrink := m.NewLabel()
	m.LeaLabel(r0, afterShrink)
	m.Load(r2, rRX, e.offRxRefill)
	m.JmpReg(r2)
	m.Bind(afterShrink)
	m.Load(r8, rRX, e.offRxSaveIdx)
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
	m.Bind(e.bail)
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

	// ------------------------------------------------------------------
	// Shared out-of-line marking barrier for emitStorePtr:
	// r0 = slot addr, r1 = new ptr, r8 = return label, rRX = *jitRegExpScratch.
	// ------------------------------------------------------------------
	m.Bind(e.storePtrSlow)
	m.Load(r2, r0, 0)
	m.Op(aluCmp, r2, r1, true)
	skipWB := m.NewLabel()
	m.Jcc(condE, skipWB)
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r2, r2, e.offRTJIT)
	m.Load(r2, r2, e.offJITEncStore)
	m.JmpReg(r2) // storeRef(r0=addr, r1=val, r8=ret, rRX=preserved)
	m.Bind(skipWB)
	m.JmpReg(r8)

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

// emitStoreKeepScalar stores a non-pointer Value (numBits, ref=nil) into
// the call's keep cell, clearing any previous non-nil ref through storePtr.
func (e *emitter) emitStoreKeepScalar(numBits uint64) {
	m := e.m
	m.Load(r2, rRX, e.offRxSaveCtx)
	m.Load(r3, rRX, e.offRxSaveSt)
	m.Load(r3, r3, e.offStKeep)
	m.ShiftImm(shiftLeft, r3, 4, true)
	m.Load(r0, r2, e.offCtxStack)
	m.Op(aluAdd, r0, r3, true) // r0 = the keep cell, the frame slot st.Keep past ctx.Stack
	m.MovImm(r1, numBits)
	m.Store(r0, 0, r1)
	done := m.NewLabel()
	m.Load(r1, r0, 8)
	m.Op(aluTest, r1, r1, true)
	m.Jcc(condE, done)
	m.OpImm(aluAdd, r0, 8, true)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)
	m.Bind(done)
}

// emitStoreKeepObj stores Obj(objReg) into the call's keep cell via storePtr.
func (e *emitter) emitStoreKeepObj(objReg vreg) {
	m := e.m
	m.MovRR(r1, objReg)
	m.Load(r2, rRX, e.offRxSaveCtx)
	m.Load(r3, rRX, e.offRxSaveSt)
	m.Load(r3, r3, e.offStKeep)
	m.ShiftImm(shiftLeft, r3, 4, true)
	m.Load(r0, r2, e.offCtxStack)
	m.Op(aluAdd, r0, r3, true)
	m.MovImm(r4, e.objectBits)
	m.Store(r0, 0, r4)
	m.OpImm(aluAdd, r0, 8, true)
	e.emitStorePtr(r0, r1)
}

func (e *emitter) emitScanLitASCII() {
	m := e.m
	e.pin("scanLitSub", e.scanLitSub)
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
	m.Bind(simdLoop)
	m.Lea(r0, r4, 31)
	m.Op(aluCmp, r0, r9, true)
	m.Jcc(condG, byteLoop)
	m.MovRR(r1, r2)
	m.Op(aluAdd, r1, r4, true)
	m.VScan32Eq8(r1, f0, simdHit)
	m.OpImm(aluAdd, r4, 32, true)
	m.Jmp(simdLoop)

	m.Bind(simdHit)
	m.LoadIdx8(r0, r2, r4)
	m.Op(aluCmp, r0, r10, false)
	m.Jcc(condE, checkCand)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(simdHit)

	// Tail byte loop (< 32 bytes remaining).
	m.Bind(byteLoop)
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
	m.Bind(cmp8)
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
	m.Bind(cmp1)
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
	e.pin("scanLitWideSub", e.scanLitWideSub)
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
	m.Bind(simdLoop)
	m.Lea(r0, r4, 15)
	m.Op(aluCmp, r0, r9, true)
	m.Jcc(condG, unitLoop)
	m.MovRR(r1, r4)
	m.ShiftImm(shiftLeft, r1, 1, true)
	m.Op(aluAdd, r1, r2, true)
	m.VScan32Eq16(r1, f0, simdHit)
	m.OpImm(aluAdd, r4, 16, true)
	m.Jmp(simdLoop)

	m.Bind(simdHit)
	m.LoadIdx16(r0, r2, r4)
	m.Op(aluCmp, r0, r10, false)
	m.Jcc(condE, checkCand)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(simdHit)

	m.Bind(unitLoop)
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
	m.Bind(cmpLoop)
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
	e.pin("scanFoldSub", e.scanFoldSub)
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
	m.Bind(simdLoop)
	m.Lea(r0, r4, 31)
	m.Op(aluCmp, r0, r9, true)
	m.Jcc(condG, tailLoop)
	m.MovRR(r1, r2)
	m.Op(aluAdd, r1, r4, true)
	m.VScan32Eq8Pair(r1, f0, f1, simdHit)
	m.OpImm(aluAdd, r4, 32, true)
	m.Jmp(simdLoop)

	m.Bind(simdHit)
	m.LoadIdx8(r0, r2, r4)
	m.Op(aluCmp, r0, r10, false)
	m.Jcc(condE, checkCand)
	m.Op(aluCmp, r0, r11, false)
	m.Jcc(condE, checkCand)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(simdHit)

	m.Bind(tailLoop)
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
	m.Bind(cmpLoop)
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

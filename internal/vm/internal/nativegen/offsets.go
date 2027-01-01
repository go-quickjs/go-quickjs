package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The offsets the handlers read: the native context's (nc), the
// frame record's (rec), and the other types' (off, size), from vm's
// layout (loadOffsets). Runtime's and closureCode's are relative to
// the context's rt and cc (rtRel, ccRel).
var (
	ncIP          int32
	ncPC          int32
	ncTop         int32
	ncGoTable     int32
	ncSlowTable   int32
	ncCallH       int32
	ncAfter       int32
	ncCntExits    int32
	ncEnded       int32
	ncSt          int32
	ncStates      int32
	ncStatesLen   int32
	ncW           int32
	ncRegs        int32
	ncTable       int32
	ncIC          int32
	ncBudget      int32
	ncObjBits     int32
	ncTagBase     int32
	ncTagHi       int32
	ncOne         int32
	ncNaN         int32
	ncHole        int32
	ncUndef       int32
	ncTrue        int32
	ncFalse       int32
	ncWB          int32
	ncStore       int32
	ncEpoch       int32
	ncCodeBase    int32
	ncRC          int32
	ncNF          int32
	ncDepth       int32
	ncRT          int32
	ncCC          int32
	ncCCBase      int32
	ncMade        int32
	ncBaseTop     int32
	ncFramed      int32
	ncCl          int32
	ncUsed        int32
	ncTopOK       int32
	ncRetDone     int32
	ncStrBits     int32
	ncTypeofs     int32
	ncNull        int32
	ncUninit      int32
	ncSetterNx    int32
	ncPolyEnt     int32
	ncScratch     int32
	ncRCOff       int32
	ncFV          int32
	ncClosureFn   int32
	ncLitFn       int32
	ncBuiltinFn   int32
	ncCallMissFn  int32
	ncJITCallFn   int32
	ncNewFn       int32
	ncApplyFn     int32
	ncCallFn      int32
	ncThisRef     int32
	ncMiss        int32
	ncCageBase    int32
	ncFuncType    int32
	ncRememberObj int32
	ncElemBarrier int32
	ncEmptyStrVal int32
	ncSymBits     int32
	ncHeapBigBits int32
	ncShortBig    int32
	ncHeapCursor  int32
	ncHeapLimit   int32
	ncNoFastApply int32
	ncApplyAt     int32
	ncSuper       int32
	ncProtoStr    int32
	ncProtoNum    int32
	ncPrimProps   int32

	// Engine heap headers (internal/heap).
	offHdrKind       int32
	offHdrFlags      int32
	offHdrAux16      int32
	offHdrAux32      int32
	offObjVals       int32
	offObjInlineCap  int32
	offObjValn       int32
	offArrElems      int32
	offArrLen        int32
	offArrArrayLen   int32
	offVAAllocCap    int32
	offVAInitLen     int32
	offCellValue     int32
	offStrLength     int32
	offStrByteLen    int32
	offExternDataPtr int32
	offSymAtom       int32
	offFuncExtern    int32
	offExoticExtern  int32
	offTKind         int32 // of a typed array's heap.View, from its object
	offTData         int32
	offTLength       int32
	offTEpoch        int32
	offTReadOnly     int32
	offESData        int32
	offFDBound       int32
	offFDArrow       int32
	offFDExtra       int32
	offFDClosure     int32
	offFDElemOp      int32
	offShapeRecordID int32
	offShapeIndex    int32
	offShapeProto    int32
	offShapeKeys     int32
	offShapeN        int32
	offShapeNum      int32
	offShapeNext     int32
	offShapeSlack    int32
	offShapeMarks    int32
	offPKKey         int32
	offPKFlags       int32
	sizePropKey      int32
	offIdxIndexKeys  int32
	offCellValid     int32

	// hasCache / sharedCache entries.
	offHEKey         int32
	offHEShape       int32
	offHEProto       int32
	offHECell        int32
	offHEHas         int32
	sizeHasEntry     int32
	offSEShape       int32
	offSEP1          int32
	offSEP2          int32
	offSES1          int32
	offSES2          int32
	offSECell        int32
	offSEKey         int32
	offSEIdx         int32
	sizeSharedEntry  int32
	offRealmShared   int32
	offRealmHas      int32
	offRealmProtoObj int32
	offPEKey         int32
	offPEIdx         int32
	offPEProto       int32
	offPEShape       int32
	sizePrimEntry    int32

	// PropCache.
	offPCShape         int32
	offPCNext          int32
	offPCP1            int32
	offPCP2            int32
	offPCS1            int32
	offPCS2            int32
	offPCCell          int32
	offPCPoly          int32
	offPCIdx           int32
	offPCGetter        int32
	offPCFills         int32
	offPCOwnShape      int32
	offPCOwnShapeID    int32
	offPCShapeID       int32
	offPCInstanceProto int32
	sizePropCache      int32
	offPolyN           int32

	// Runtime (relative to rtBase).
	offRtStack      int32
	offRtStackTop   int32
	offRtStackHigh  int32
	offRtStackEnd   int32
	offRtFrameDepth int32
	offRtFrameBase  int32
	offRtFrameHigh  int32
	offRtMaxFrames  int32
	offRtInterrupt  int32
	offRtCur        int32
	offRtArgStack   int32
	offRtBackEdges  int32
	offRtEdgeCredit int32
	offRtFrames     int32
	offRtShapeTable int32
	offRtRealm      int32
	offRtNodeQuirks int32
	offRtMeter      int32
	// offFDOwnProps is whether the function has made its name and length
	// properties (propsMaterialized), offFDNameV the string value of its
	// name, 0 until one has asked for it (funcName).
	offFDOwnProps int32
	offFDNameV    int32

	// regState & frame.
	offStF       int32
	offStC       int32
	offStCl      int32
	offStWb      int32
	offStErr     int32
	offStRegs    int32
	offFCl       int32
	offFBase     int32
	offFPC       int32
	offFRegKind  int32
	offFCallee   int32
	offFArgs     int32
	offFLocals   int32
	offFNewTgt   int32
	offFOpenUp   int32
	offFThisRef  int32
	offFEvalVars int32
	offFWith     int32
	offFNative   int32
	offFThis     int32
	sizeFrame    int32

	// closure, closureCode, regCode, regCallCache.
	offClFn         int32
	offClCode       int32
	offClUpvals     int32
	offClRealm      int32
	offFnMappedArgs int32
	offFnParamCount int32
	offCCIC         int32
	offCCConsts     int32
	offCCRegEpochs  int32
	offCCRegCalls   int32
	offCCReg        int32
	offCCJITEnters  int32
	offCCNames      int32
	offCCArrays     int32
	offARRoom       int32
	offARWait       int32
	offARShapeID    int32
	offRCCode       int32
	offRCAux        int32
	offRCLocals     int32
	offRCNumRegs    int32
	offRCParams     int32
	offRCInits      int32
	offRCKeep       int32
	offRCNewTarget  int32
	offRCNcap       int32
	offRCLeaf       int32
	offRCArgs       int32
	offRCLeafArg    int32
	offRCLeafVal    int32
	offRCLeafUp     int32
	offRCLeafNative int32
	offRCTailTo     int32
	offRCApplyFast  int32
	offRCSiteName   int32
	offRCSwitches   int32

	offECallee     int32
	offECl         int32
	offERC         int32
	offEThis       int32
	offEKind       int32
	offEProtoShape int32
	offEProtoIdx   int32
	offECtor       int32
	offEElemOp     int32
	sizeE          int32

	offCFRoot          int32
	offCFFinal         int32
	offCFS1            int32
	offCFS2            int32
	offCFInitFnShape   int32
	offCFFnProtoShape  int32
	offCFInitCC        int32
	offCFArgIdx        int32
	offCFProto         int32
	offCFP1            int32
	offCFP2            int32
	offCFInitFn        int32
	offCFFnProto       int32
	offCFApplyFn       int32
	offCFInitMethodIdx int32
	offCFApplyIdx      int32
	offCFRoom          int32
	offCFInitN         int32
	offCFEnterDirect   int32
	offCFZeroMask      int32

	// Switch tables.
	offSwDense int32
	offSwLo    int32
	offSwHi    int32
	offSwFew   int32
	offSwNums  int32
	offSwOther int32
	offSCK     int32
	offSCTo    int32
	sizeSC     int32
)

// loadOffsets sets the offsets from the layout being generated from.
func loadOffsets() {
	ncIP = off("nativeCtx.ip")
	ncPC = off("nativeCtx.pc")
	ncTop = off("nativeCtx.top")
	ncGoTable = off("nativeCtx.goTable")
	ncSlowTable = off("nativeCtx.slowTable")
	ncCallH = off("nativeCtx.callH")
	ncAfter = off("nativeCtx.after")
	ncCntExits = off("nativeCtx.cntExits")
	ncEnded = off("nativeCtx.ended")
	ncSt = off("nativeCtx.st")
	ncStates = off("nativeCtx.states")
	ncStatesLen = ncStates + 8
	ncW = off("nativeCtx.w")
	ncRegs = off("nativeCtx.regs")
	ncTable = off("nativeCtx.table")
	ncIC = off("nativeCtx.ic")
	ncBudget = off("nativeCtx.budget")
	ncObjBits = off("nativeCtx.objBits")
	ncTagBase = off("nativeCtx.tagBase")
	ncTagHi = off("nativeCtx.tagHi")
	ncOne = off("nativeCtx.one")
	ncNaN = off("nativeCtx.nan")
	ncHole = off("nativeCtx.hole")
	ncUndef = off("nativeCtx.undef")
	ncTrue = off("nativeCtx.trueB")
	ncFalse = off("nativeCtx.falseB")
	ncWB = off("nativeCtx.wb")
	ncStore = off("nativeCtx.storeRef")
	ncEpoch = off("nativeCtx.epoch")
	ncCodeBase = off("nativeCtx.codeBase")
	ncRC = off("nativeCtx.rc")
	ncNF = off("nativeCtx.nf")
	ncDepth = off("nativeCtx.depth")
	ncRT = off("nativeCtx.rt")
	ncCC = off("nativeCtx.cc")
	ncCCBase = off("nativeCtx.ccBase")
	ncMade = off("nativeCtx.made")
	ncBaseTop = off("nativeCtx.baseTop")
	ncFramed = off("nativeCtx.framed")
	ncCl = off("nativeCtx.cl")
	ncUsed = off("nativeCtx.used")
	ncTopOK = off("nativeCtx.topOK")
	ncRetDone = off("nativeCtx.retDone")
	ncStrBits = off("nativeCtx.strBits")
	ncTypeofs = off("nativeCtx.typeofs")
	ncNull = off("nativeCtx.null")
	ncUninit = off("nativeCtx.uninit")
	ncSetterNx = off("nativeCtx.setterNext")
	ncPolyEnt = off("nativeCtx.polyEntries")
	ncScratch = off("nativeCtx.scratch")
	ncRCOff = off("nativeCtx.rcOff")
	ncFV = off("nativeCtx.fv")
	ncClosureFn = off("nativeCtx.closureFn")
	ncLitFn = off("nativeCtx.litFn")
	ncBuiltinFn = off("nativeCtx.builtinFn")
	ncCallMissFn = off("nativeCtx.callMissFn")
	ncJITCallFn = off("nativeCtx.jitCallFn")
	ncNewFn = off("nativeCtx.newFn")
	ncApplyFn = off("nativeCtx.applyFn")
	ncCallFn = off("nativeCtx.callFn")
	ncThisRef = off("nativeCtx.thisRef")
	ncMiss = off("nativeCtx.miss")
	ncCageBase = off("nativeCtx.cageBase")
	ncFuncType = off("nativeCtx.funcType")
	ncRememberObj = off("nativeCtx.rememberObj")
	ncElemBarrier = off("nativeCtx.elemBarrier")
	ncEmptyStrVal = off("nativeCtx.emptyStrVal")
	ncSymBits = off("nativeCtx.symBits")
	ncHeapBigBits = off("nativeCtx.heapBigBits")
	ncShortBig = off("nativeCtx.shortBig")
	ncHeapCursor = off("nativeCtx.heapCursor")
	ncHeapLimit = off("nativeCtx.heapLimit")
	ncNoFastApply = off("nativeCtx.noFastApply")
	ncApplyAt = off("nativeCtx.applyAt")
	ncSuper = off("nativeCtx.super")
	ncProtoStr = off("nativeCtx.protoStr")
	ncProtoNum = off("nativeCtx.protoNum")
	ncPrimProps = off("nativeCtx.primProps")

	offHdrKind = off("Header.Kind")
	offHdrFlags = off("Header.Flags")
	offHdrAux16 = off("Header.Aux16")
	offHdrAux32 = off("Header.Aux32")
	offObjVals = off("ObjectHeader.Vals")
	offObjInlineCap = off("ObjectHeader.InlineCap")
	offObjValn = off("ObjectHeader.Valn")
	offArrElems = off("ArrayHeader.Elems")
	offArrLen = off("ArrayHeader.Length")
	offArrArrayLen = off("ArrayHeader.ArrayLen")
	offVAAllocCap = off("ValueArrayHeader.AllocCap")
	offVAInitLen = off("ValueArrayHeader.InitLen")
	offCellValue = off("CellHeader.Value")
	offStrLength = off("StringHeader.Length")
	offStrByteLen = off("StringHeader.ByteLen")
	offExternDataPtr = off("ExternStringObj.DataPtr")
	offSymAtom = off("SymbolObj.Atom")
	offFuncExtern = off("FunctionHeader.Extern")
	offExoticExtern = off("ExoticHeader.Extern")
	view := int32(heap.ExoticHdrSize)
	offTKind, offTReadOnly = view+off("View.Kind"), view+off("View.ReadOnly")
	offTData, offTLength, offTEpoch = view+off("View.Data"), view+off("View.Length"), view+off("View.Epoch")
	offESData = off("ExternSlot.Data")
	offFDBound = off("funcData.bound")
	offFDArrow = off("funcData.arrow")
	offFDExtra = off("funcData.extra")
	offFDClosure = off("funcData.closure")
	offFDElemOp = off("funcData.elemOp")
	offShapeRecordID = off("shape.recordID")
	offShapeIndex = off("shape.index")
	offShapeProto = off("shape.proto")
	offShapeKeys = off("shape.keys")
	offShapeN = off("shape.n")
	offShapeNum = off("shape.num")
	offShapeNext = off("shape.next")
	offShapeSlack = off("shape.slack")
	offShapeMarks = off("shape.marks")
	offPKKey = off("propKey.key")
	offPKFlags = off("propKey.flags")
	sizePropKey = size("propKey")
	offIdxIndexKeys = off("propIndex.indexKeys")
	offCellValid = off("protoCell.valid")

	offHEKey = off("hasEntry.key")
	offHEShape = off("hasEntry.shape")
	offHEProto = off("hasEntry.proto")
	offHECell = off("hasEntry.cell")
	offHEHas = off("hasEntry.has")
	sizeHasEntry = size("hasEntry")
	offSEShape = off("sharedEntry.shape")
	offSEP1 = off("sharedEntry.p1")
	offSEP2 = off("sharedEntry.p2")
	offSES1 = off("sharedEntry.s1")
	offSES2 = off("sharedEntry.s2")
	offSECell = off("sharedEntry.cell")
	offSEKey = off("sharedEntry.key")
	offSEIdx = off("sharedEntry.idx")
	sizeSharedEntry = size("sharedEntry")
	offRealmShared = off("Realm.shared")
	offRealmHas = off("Realm.has")
	offRealmProtoObj = off("Realm.proto") + off("intrinsics.object")
	offPEKey = off("primEntry.key")
	offPEIdx = off("primEntry.idx")
	offPEProto = off("primEntry.proto")
	offPEShape = off("primEntry.shape")
	sizePrimEntry = size("primEntry")

	offPCShape = off("propCache.shape")
	offPCNext = off("propCache.next")
	offPCP1 = off("propCache.p1")
	offPCP2 = off("propCache.p2")
	offPCS1 = off("propCache.s1")
	offPCS2 = off("propCache.s2")
	offPCCell = off("propCache.cell")
	offPCPoly = off("propCache.poly")
	offPCIdx = off("propCache.idx")
	offPCGetter = off("propCache.getter")
	offPCFills = off("propCache.fills")
	offPCOwnShape = off("propCache.ownShape")
	offPCOwnShapeID = off("propCache.ownShapeID")
	offPCShapeID = off("propCache.shapeID")
	offPCInstanceProto = off("propCache.instanceProto")
	sizePropCache = size("propCache")
	offPolyN = off("propPoly.n")

	offRtStack = rtRel(off("Runtime.stack"))
	offRtStackTop = rtRel(off("Runtime.stackTop"))
	offRtStackHigh = rtRel(off("Runtime.stackHigh"))
	offRtStackEnd = rtRel(off("Runtime.stackEnd"))
	offRtFrameDepth = rtRel(off("Runtime.frameDepth"))
	offRtFrameBase = rtRel(off("Runtime.frameBase"))
	offRtFrameHigh = rtRel(off("Runtime.frameHigh"))
	offRtMaxFrames = rtRel(off("Runtime.maxFrames"))
	offRtInterrupt = rtRel(off("Runtime.interruptCounter"))
	offRtCur = rtRel(off("Runtime.cur"))
	offRtArgStack = rtRel(off("Runtime.argStack"))
	offRtBackEdges = rtRel(off("Runtime.backEdges"))
	offRtEdgeCredit = rtRel(off("Runtime.edgeCredit"))
	offRtFrames = rtRel(off("Runtime.frames"))
	offRtShapeTable = rtRel(off("Runtime.shapeTable"))
	offRtRealm = rtRel(off("Runtime.Realm"))
	offRtNodeQuirks = rtRel(off("Runtime.nodeQuirks"))
	offRtMeter = rtRel(off("Runtime.meter"))
	offFDOwnProps = off("funcData.propsMaterialized")
	offFDNameV = off("funcData.name") + off("funcName.v")
	offStF = off("regState.f")
	offStC = off("regState.c")
	offStCl = off("regState.cl")
	offStWb = off("regState.wb")
	offStErr = off("regState.err")
	offStRegs = off("regState.regs")

	offFCl = off("frame.cl")
	offFBase = off("frame.base")
	offFPC = off("frame.pc")
	offFRegKind = off("frame.regKind")
	offFCallee = off("frame.callee")
	offFArgs = off("frame.args")
	offFLocals = off("frame.locals")
	offFNewTgt = off("frame.newTarget")
	offFOpenUp = off("frame.openUpvalues")
	offFThisRef = off("frame.thisRef")
	offFEvalVars = off("frame.evalVars")
	offFWith = off("frame.withScopes")
	offFNative = off("frame.native")
	offFThis = off("frame.this")
	sizeFrame = size("frame")

	offClFn = off("closure.fn")
	offClCode = off("closure.closureCode")
	offClUpvals = off("closure.upvalues")
	offClRealm = off("closure.realm")
	offFnMappedArgs = off("Function.MappedArguments")
	offFnParamCount = off("Function.ParamCount")
	offCCIC = ccRel(off("closureCode.ic"))
	offCCConsts = ccRel(off("closureCode.consts"))
	offCCRegEpochs = ccRel(off("closureCode.regEpochs"))
	offCCRegCalls = ccRel(off("closureCode.regCalls"))
	offCCReg = ccRel(off("closureCode.reg"))
	offCCJITEnters = ccRel(off("closureCode.jitEnters"))
	offCCNames = ccRel(off("closureCode.names"))
	offCCArrays = ccRel(off("closureCode.arrays"))
	offARRoom = off("arrayRoom.room")
	offARWait = off("arrayRoom.wait")
	offARShapeID = off("arrayRoom.shapeID")

	offRCCode = off("regCode.code")
	offRCAux = off("regCode.aux")
	offRCLocals = off("regCode.locals")
	offRCNumRegs = off("regCode.numRegs")
	offRCParams = off("regCode.params")
	offRCInits = off("regCode.inits")
	offRCKeep = off("regCode.keep")
	offRCNewTarget = off("regCode.newTarget")
	offRCNcap = off("regCode.ncap")
	offRCLeaf = off("regCode.leaf")
	offRCArgs = off("regCode.args")
	offRCLeafArg = off("regCode.leafArg")
	offRCLeafVal = off("regCode.leafVal")
	offRCLeafUp = off("regCode.leafUp")
	offRCLeafNative = off("regCode.leafNative")
	offRCTailTo = off("regCode.tailTo")
	offRCApplyFast = off("regCode.applyFast")
	offRCSiteName = off("regCode.siteName")
	offRCSwitches = off("regCode.switches")

	offECallee = off("regCallCache.callee")
	offECl = off("regCallCache.cl")
	offERC = off("regCallCache.rc")
	offEThis = off("regCallCache.this")
	offEKind = off("regCallCache.kind")
	offEProtoShape = off("regCallCache.protoShape")
	offEProtoIdx = off("regCallCache.protoIdx")
	offECtor = off("regCallCache.ctor")
	offEElemOp = off("regCallCache.elemOp")
	sizeE = size("regCallCache")

	offCFRoot = off("ctorFast.root")
	offCFFinal = off("ctorFast.final")
	offCFS1 = off("ctorFast.s1")
	offCFS2 = off("ctorFast.s2")
	offCFInitFnShape = off("ctorFast.initFnShape")
	offCFFnProtoShape = off("ctorFast.fnProtoShape")
	offCFInitCC = off("ctorFast.initCC")
	offCFArgIdx = off("ctorFast.argIdx")
	offCFProto = off("ctorFast.proto")
	offCFP1 = off("ctorFast.p1")
	offCFP2 = off("ctorFast.p2")
	offCFInitFn = off("ctorFast.initFn")
	offCFFnProto = off("ctorFast.fnProto")
	offCFApplyFn = off("ctorFast.applyFn")
	offCFInitMethodIdx = off("ctorFast.initMethodIdx")
	offCFApplyIdx = off("ctorFast.applyIdx")
	offCFRoom = off("ctorFast.room")
	offCFInitN = off("ctorFast.initN")
	offCFEnterDirect = off("ctorFast.enterDirect")
	offCFZeroMask = off("ctorFast.zeroMask")

	offSwDense = off("regSwitchTable.dense")
	offSwLo = off("regSwitchTable.lo")
	offSwHi = off("regSwitchTable.hi")
	offSwFew = off("regSwitchTable.few")
	offSwNums = off("regSwitchTable.nums")
	offSwOther = off("regSwitchTable.other")
	offSCK = off("SwitchCase.K")
	offSCTo = off("SwitchCase.To")
	sizeSC = size("SwitchCase")
}

// scr is scratch word i.
func scr(i int) int32 { return ncScratch + int32(8*i) }

// rtRel and ccRel are a Runtime's and a closureCode's field's offset from
// the context's rt and cc (rtBase, ccBase).
func rtRel(off int32) int32 { return off - int32(rtBase) }

func ccRel(off int32) int32 { return off - int32(ccBase) }

// A native frame's record (vm's nativeRecord), the four 8-byte registers below
// its window that register code reserves (bytecode.RFrameRecRegs = 4):
// continuation code address, caller closure pointer, caller call instruction
// address, and caller window address.
const (
	recRet  = -8 * bytecode.RFrameRecRegs
	recClos = recRet + 8
	recPC   = recRet + 16
	recBase = recRet + 24

	// coreNum and coreRef are the displacements of a JIT level's core header
	// words -- its depth (abi.LevelDepth) and its closure (abi.LevelClosure)
	// -- from its frame's end (past the 4 frame record slots).
	coreRef = recRet - 8  // -40: slot frameEnd-5 (abi.LevelClosure)
	coreNum = recRet - 16 // -48: slot frameEnd-6 (abi.LevelDepth)
)

// jitCallSpec is what a builtin's native Call (jitCall) is given: the
// level's In word holding the builtin's call's description (an
// abi.GoCallState, which jitBack takes as a call of Go's: its keep cell,
// where the answer goes), the level's context's offset of the receiver's
// Value, the level's In word that says, while the callee's frames run,
// what the builtin was doing (stageAs, 0 where the call is refused or
// done), and the jitState's count of the calls it made.
type jitCallSpec struct {
	desc, recv, stage, stageAs, count int32
	// way is the level's In word whose low bit says the function is given
	// one argument, the Value at arg past the description's LeafForm.
	way, arg int32
	// check says the level's native context was only taken (jitTake):
	// once the callee is found to need a frame (no leaf), the level is
	// checked as jitIn checks one (jitLevel), taken again with its depth,
	// failing where it may not call by the handlers; and the inlined frames
	// it is made from are counted there, by its description (inlinedFrames).
	check bool
}

// The InSave words past the registers, linkTail's: the context's words it
// changes as it gives the frame up (Locals, Stack, Code, the VM's stack's
// top), the call's kind and argument count, and the code's depth word.
const (
	saveLocals = 24 + iota
	saveStack
	saveCode
	saveTop
	saveOp
	saveDepth
)

// saveAt is the offset in the In words of InSave's word i.
func saveAt(i int) int32 { return abi.OffInSave + int32(8*i) }

// The words past the registers lie in InSave.
var _ [abi.InSaveWords - 1 - saveDepth]struct{}

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The native handlers' context and frame records, the bases of the
// fields they read relative to it, the call handler's scratch words and
// a dispatcher's type: the layout the handlers' generator reads
// (internal/vm/internal/nativegen, NativeLayout), in every build, so that
// its helper runs on any host. The handlers themselves are amd64's and
// arm64's (native_run.go); every other architecture keeps a regState's
// context nil.

// nativeCtx is what the code reads and writes: ip in, where to start, and
// out, the instruction it left to Go; the top frame's registers, caches,
// constants and code; and depth, how many frames the code entered itself
// above the base frame, each with its frame record in the two registers
// below its window (nativeRecord). A frame's regState keeps one, made at
// its first native run and kept with the state.
type nativeCtx struct {
	ip uintptr
	// pc and w are, at an exit, the instruction's index in the top frame's
	// code and the instruction itself, which the exit stub writes beside
	// ip so that Go goes on from them at once.
	pc      int64
	w       uint64
	regs    uintptr
	table   uintptr
	ic      uintptr
	budget  int64
	objBits uint64
	// On amd64, the low bit caches the barrier flag between Go calls.
	tagBase uint64
	one     float64
	nan     uint64
	hole    uint64
	undef   uint64
	trueB   uint64
	falseB  uint64
	// wb is the runtime's write-barrier flag's address, storeRef the
	// routine that stores a pointer with the barrier (nativeStoreRef).
	wb       uintptr
	storeRef uintptr
	// epoch is the address of the runtime's global epoch.
	epoch uintptr
	// codeBase is the top frame's code's first instruction, rc its
	// regCode and nf its frame record, as addresses: what they point to
	// is kept alive elsewhere (the closure, the runtime's frame blocks).
	codeBase uintptr
	rc       uintptr
	nf       uintptr
	depth    int64
	// cc is the top frame's closure's code (closureCode): its constants,
	// global sites' epochs and call sites, read through it, always as Go
	// last made them.
	cc uintptr
	// rt is the address of the runtime's first field the code reads,
	// and ccBase how far a closureCode's is past its start (rtBase,
	// ccBase).
	rt     uintptr
	ccBase uintptr
	// made counts the calls the code made itself (a test's count).
	made int64
	// baseTop is the stack top a return to the base frame gives back: the
	// runtime's as the base frame's run was entered (nativeSetTop).
	baseTop int64
	// framed is how many of the frames the code entered Go has made the
	// frame of since it was entered (nativeMake): a call's frame (kind
	// regFrameCall) is made from its record when Go needs it, the code
	// writing only its kind and what its own handlers read; every other
	// kind's the code makes itself, but for its caller's pc. A return
	// below it lowers it.
	framed int64
	// topOK says states[depth-1] is the top frame's, made by nativeTop
	// since the last call or return.
	topOK int64
	// retDone says the base frame has returned (1) or yielded (2), its
	// value in the scratch's sV0 and sV1.
	retDone int64
	// strBits is a string's tag word; typeofs the runtime's strings typeof
	// answers (typeofStrs), nil where it has not made one yet; funcType,
	// proxyType and typedType the type words of a function's, a proxy's
	// and a typed array's internal slots (*funcData, *proxyData,
	// *typedArrayData); typedEpoch the address of the runtime's
	// typedEpoch, which a typed array's view is good for.
	strBits    uint64
	typeofs    uintptr
	funcType   uintptr
	proxyType  uintptr
	typedType  uintptr
	typedEpoch uintptr
	// has is where a Realm has its in cache (Realm.has): an offset from
	// the realm running now, as primProps is, never a realm's address,
	// which a context made in one realm and kept for the next would read
	// once the first was collected.
	has uintptr
	// bigHigh is shortBigHigh's address, which a short BigInt's ref
	// points into.
	bigHigh  uintptr
	bigHighX uintptr
	// null and uninit are null's and the uninitialized binding's words,
	// and emptyStr the empty string's.
	null     uint64
	uninit   uint64
	emptyStr uintptr
	// setterNext is the transition a site's entry has for a setter's
	// write, which is no addition.
	setterNext uintptr
	// polyEntries is where a site's propPoly has its entries, which the
	// JIT's tag moves.
	polyEntries uintptr
	// rcOff is where in a closureCode, past ccBase, the register code a
	// frame of this context runs is: its reg, or, in a typed code entry's,
	// its regTyped, its reg where that is nil (a twin's, asmTwin). A
	// return's continuation finds its caller's code by it.
	rcOff uintptr
	// cl is the top frame's closure, whose upvalues the code reads.
	cl uintptr
	// scratch is what a handler keeps across a store by storeRef, which
	// keeps no register but DI.
	scratch [16]uint64
	// The exit's call of Go (nativeCallH): the Go table's and the slow
	// table's addresses, the trampoline's, where the code goes on after
	// the call, the exits' counters' address where a test counts, and
	// ended, set where a handler ended the top frame, which the code
	// leaves to nativeRun.
	goTable   uintptr
	slowTable uintptr
	callH     uintptr
	after     uintptr
	cntExits  uintptr
	ended     int64
	// protoStr, protoNum and primProps are where a Realm has its string
	// and number prototypes and its cache of their properties (primProps),
	// which the JIT's tag moves: offsets from the realm running now.
	protoStr  uintptr
	protoNum  uintptr
	primProps uintptr
	// closureFn is the func value of nativeClosure, which closure_w's
	// handler calls through callH with no exit.
	closureFn uintptr
	// litFn is the func value of nativeLit, which new_object_lit's and
	// new_array_e's handler calls through callH with no exit.
	litFn uintptr
	// builtinFn is the func value of nativeBuiltin, which the call
	// handler calls through callH for a built-in its site cached.
	builtinFn uintptr
	// iterResFn is the func value of nativeIterRes, which a generator's
	// step that next() entered calls for its result object.
	iterResFn uintptr
	// callMissFn is the func value of nativeCallMiss, which the call
	// handler calls for a callee other than its site cached.
	callMissFn uintptr
	// jitCallFn is the func value of nativeJITCall, which the call handler
	// calls through callH with no exit for a callee whose calls go to the
	// JIT (closureCode's jitEnters).
	jitCallFn uintptr
	// miss asks the exit stub for nativeCallMiss rather than the
	// instruction's Go handler: the call handler's callee other than its
	// site cached.
	miss uintptr
	// fv is room for the top frame's feedback vector pinned in a
	// register, kept here and in the frame record, which a call switches
	// and a return gives back, and R14, which no handler uses, kept for
	// it: none yet. The feedback dispatcher reaches the operand lattice
	// through the frame's cc (jit_lattice.go) instead, as it does the
	// counts, since a pinned vector would have plain's call and return
	// handlers, which a runtime without the JIT runs, switch it; baseline
	// code, which has no plain variant, may pin it. Baseline code keeps
	// its template's global sites' epochs' base here within a block
	// (baseline's CtxFV), found again after anything that may run another
	// frame; the calls' handlers clear it.
	fv uintptr
	// tickAt and countsAt are where a closureCode has, past ccBase, its
	// budget's runs left (jitRegTick) and its counts (jitRegCounts), in a
	// context whose dispatcher counts them (the feedback dispatcher's,
	// nativeTickAt); tickAt 0 in every other. A call in tail position
	// that gives its frame to the callee counts the run it ends there, as
	// regTickTail counts it.
	tickAt   uintptr
	countsAt uintptr
	// blAt and blPollAt are where, in such a context, a closureCode has,
	// past ccBase, its baseline budget's count (blLeft), and the Runtime,
	// past rtBase, the poll a spent budget cuts the interrupt budget to
	// (blDuePoll); blAt 0 in every other context. The same tail call adds
	// the run's work to the count, as a return adds it.
	blAt     uintptr
	blPollAt uintptr

	// What only Go reads: the frame's state, and the states of the frames
	// above the base frame, made when an exit leaves one of them to Go
	// (nativeTop).
	st     *regState
	states []*regState
	// top is the top frame's state while topOK says so (nativeTop).
	top *regState
	// disp is the dispatcher whose table is table (nativeDispatch).
	disp *nativeTable
	// used is how many of states the run has given a frame, the deepest
	// depth nativeTop or the exit stub (makeTop) has made a state for:
	// what nativeLeave clears, so
	// that a context whose stack a deep recursion grew costs a callback's
	// entry no more than one never grown.
	used int64

	// newFn is the func value of nativeNew, which new_w's handler calls
	// through callH with no exit for the object it constructs: past the
	// words the code read before it, which it moves none of.
	newFn uintptr
	// hasInst is where a Realm has its Function.prototype[Symbol.hasInstance]
	// (hasInstanceFn): an offset from the realm running now, as has is.
	hasInst uintptr
	// superFn is the func value of nativeSuper, which super_call's and
	// super_forward's handler calls through callH with no exit, and super
	// the call cache entry it makes the parent constructor's, which the
	// handler enters as call_w enters its site's (nativeReset clears it).
	superFn uintptr
	super   regCallCache
	// thisRef is the this binding nativeNew or nativeSuper made last, which
	// the handler gives the frame it enters by the scratch's word: held
	// here too, so that it is made on the heap, as only a pointer the
	// collector sees can make it, and lives until the frame has it.
	thisRef *thisBinding
	// callFn is where a Realm has its Function.prototype.call (callFn): an
	// offset from the realm running now, as has is.
	callFn uintptr
	// applyFn is the func value of nativeApply, which apply_args's
	// handler calls through callH with no exit.
	applyFn uintptr
	// reflectFn is the func value of nativeReflect, which the call
	// handler calls through callH with no exit for a call of the site's
	// built-in Reflect.construct, and reflect where a Realm has it
	// (reflectConstructFn), an offset from the realm running now.
	reflectFn uintptr
	reflect   uintptr
	// applyAt is where a Realm has its Function.prototype.apply
	// (applyFn), an offset from the realm running now, as callFn is.
	applyAt uintptr
	// fwdArgs is where a construction through this.k.call(this, ...)
	// lays the arguments it hands on for the stores its method makes
	// (the native initializer): words the collector does not read, for
	// values the forwarder's window or code holds while they are here.
	fwdArgs [2 * 8]uint64
	// dictShape is the address of the shape a site's entry for dictionary
	// objects holds (dictShape), which the handlers' megamorphic reads and
	// writes compare the entry's with (nativegen's megaRead and megaWrite).
	dictShape uintptr
	// blX is where baseline code keeps the XMM registers its blocks hold
	// numbers in while the barrier's routine (storeRef), which keeps
	// none, runs.
	blX [12]uint64
	// blRet and blNext are, while baseline code makes a call by the owned
	// variant's handlers (nativegen's owned), the caller's continuation in
	// its code, which the callee's record returns to, and its code past
	// the call, where a call answered with no frame goes on.
	blRet, blNext uintptr
	// enterAt is, where set, where nativeEnter enters the code in place of
	// the entry it is given, the pinned registers loaded from the context
	// as the entry loads them, and nativeEnter clears it: a frame's
	// baseline code's entry word, where Go enters the frame at its start
	// (nativeEntryOf), and a frame record's continuation's second address,
	// where Go has a throw meet the caller (nativeThrow).
	enterAt uintptr
	// jitCtx and jitEdges are, while a level of the optimizing tier's code
	// the handlers entered by its call entry runs (the bridge, retDone 3),
	// its context (an *abi.Context, which the runtime's contexts keep) and
	// the interrupt budget it was entered with, which Go reads where the
	// level leaves its code for Go (nativeJITExit).
	jitCtx   uintptr
	jitEdges int64
	// bridge and bridgeIn are the bridge's routines a call handler jumps
	// to (jit_bridge.go): its check and its entry of the code -- the
	// feedback dispatcher's, in a context of a runtime that runs the JIT
	// (nativeBridgeFor), nativeBridgeNo, which sends every call to Go, in
	// every other.
	bridge, bridgeIn uintptr
	// plainTable is the plain dispatcher's table, which baseline code
	// whose runtime records no feedback runs an instruction's plain
	// handler from at a miss (the baseline routines' spill, which the
	// binary holds and so holds no address).
	plainTable uintptr
	// blRoutines are the baseline routines' addresses (baselineroutines), by
	// routine (baseline.Layout's CtxRoutines): baseline code jumps to a
	// routine by its word here, so that no compile lays a word or a
	// literal of each routine it goes to.
	blRoutines [blRoutineSlots]uintptr
	// jitL and jitFail are, while a level of the optimizing tier's code
	// whose Go frame is this context's base frame (its Region) calls a
	// callee by the handlers (jitIn), the level's context (an
	// *abi.Context) and the call of Go where jitIn does not enter the
	// callee (jit's callGo). jitE is the cache entry the callee's frame is
	// made from as a call handler makes one (enter): its closure and
	// register code.
	jitL, jitFail uintptr
	jitE          regCallCache
	// jitIns counts the callees jitIn entered (Runtime's JITInCounts).
	// jitLive says the call jitIn is making came by jitInFast, and
	// jitGoFast is where such a call goes where jitIn does not enter its
	// callee (the VM's GoFast).
	jitIns, jitLive uint64
	jitGoFast       uintptr
	// jitCode and jitLocals are the level's context's Code and Locals
	// when it was given this native context (jitInAttach), which jitIn
	// checks the level calling it still has: a context names its native
	// context past the level's end, for any level a later call runs in it.
	// jitDepth is the runtime's frame depth the level's frame is at the
	// top of, past the native levels' below it whose frames Go keeps the
	// depths of (jitRegGoCallNested); jitDepth0, jitTop0 and jitPrevL the
	// frame depth, the next free context (jitState's ctxTop) and the level
	// in a region (jitState's jitInL) jitIn found, which it raised, and
	// which jitBack and Go's end of the region put back.
	// jitFrom and jitRunAt are the runtime's frame depth and the run calls
	// of Go are of (jitState's regRunAt) while the level ran when it was
	// given it, which jitIn checks too: the same code at the same window
	// in a run that began elsewhere has the levels below it at other
	// depths.
	jitCode, jitLocals, jitDepth uintptr
	jitFrom, jitRunAt            uintptr
	jitDepth0, jitTop0, jitPrevL uintptr
	// jitLazy0 is the Runtime's jitLazyTop jitIn found, which it raised
	// past a native callee's level's frame -- the frames below the
	// callee's, which Go makes when it reads one (frameAt,
	// jitInMakeFrames) -- and which jitBack and Go's end of the region put
	// back.
	jitLazy0 uintptr
	// jitCmpAt is the native comparison's routine (nativegen's
	// jitCompare, in the feedback block), which the comparison's routine
	// of Go jumps to where the level has this native context
	// (jit_leaffast_*.s's jitCompareStub), and jitCmpGo the routine of Go
	// it goes on to for what it does not make itself (jitCompareRestStub).
	// jitCmpSt is the comparison's description while the routine makes
	// it; jitCmpStage, nonzero, that it has called the conversion of its
	// operand jitCmpStage-1 (its valueOf), whose result Go takes where the
	// call leaves for Go (jitInRegion) or the routine leaves the rest to
	// Go (jitCompareRestGo).
	jitCmpAt, jitCmpGo, jitCmpSt, jitCmpStage uintptr
	// jitCmps counts the comparisons the routine made whole, and
	// jitCmpCalls the calls of script it made for them (JITCompareCounts).
	jitCmps, jitCmpCalls uint64
	// inPlace says the bridge's check (bridgeCheck) found a callee whose
	// calls go to the JIT to run in place, by the handlers, rather than
	// by its code or by Go: a leaf, or code judged slow at its entries.
	// It is the address of the count the call counts toward the code's
	// retry in (jitRegRetrySlow's slowCalls), or 1 for none. The bridge's
	// routine (bridgeIn) counts the call once the frame is made,
	// dispatches its first instruction and clears it; the check clears
	// it first.
	inPlace uint64
}

// jitBridgeSample is how many calls of a code in a row the bridge
// (jit_bridge.go) enters it by before it leaves one to Go (jitRegEntry's
// bridgeLeft, which the bridge's check counts down and sets again), whose
// entry is a stretch judged as any (jitRegStretchWork): code that does not
// pay is judged so by a sample of its calls, wherever they are made, its
// calls then Go's, which declines it to the interpreter (entrySlow) until
// it retries it. A sampled call costs a round trip through Go, about
// 190 ns on a Ryzen 5 3600 (jitSSAMinWork), a 129th of it a call; the code
// is judged after jitSSAProbe samples, 8,256 calls.
const jitBridgeSample = 128

// blRoutineSlots is the room the context has for the baseline routines'
// addresses, at least baseline.NumRoutines (jit_baseline_tc.go checks).
const blRoutineSlots = 48

// blRoutineAddrs are the baseline routines' addresses, which each context
// is given (initNativeCtx): the binary's, set by blRoutinesUse where the
// JIT is built.
var blRoutineAddrs [blRoutineSlots]uintptr

// nativeTypedCtx is a typed code entry's context (native_typed.go):
// a nativeCtx, and past it the entry's heap -- its base and its length in
// bytes, which the typed handlers read, as of the runtime's typedEpoch,
// and the heap they are of, the entry's code's, nil where it has none --
// so that every other context stays the size it was.
type nativeTypedCtx struct {
	nativeCtx
	heapBase uintptr
	heapLen  uintptr
	heap     *asmHeap
}

// typedCtx is ctx's nativeTypedCtx, ctx a typed entry's.
func (ctx *nativeCtx) typedCtx() *nativeTypedCtx { return (*nativeTypedCtx)(unsafe.Pointer(ctx)) }

// A native frame's record (nativeRecord) is the two registers below its
// window, which register code reserves below every call's window
// (bytecode.RFrameRecRegs): in the first, the continuation its return
// goes to, a code address, and its caller's closure, whose state the
// continuation reloads; in the second, the caller's call instruction's
// address and the caller's window. A frame given to a callee in place
// keeps its record as it is: its caller is the same. Its words,
// from the window down, by their offsets from it.
const (
	recRet  = -16 * bytecode.RFrameRecRegs
	recClos = recRet + 8
	recPC   = recRet + 16
	recBase = recRet + 24
)

// The Runtime's and a closureCode's fields the code reads are at offsets
// that the JIT's tag changes: the context's rt and cc point at the first
// of them (rtBase, ccBase past the start), and the code reads them
// relative to it, which no tag changes, so that one block serves every
// build (TestRegNativeGenerated, under each tag, checks it is the same).
var (
	rtBase = unsafe.Offsetof(Runtime{}.stack)
	ccBase = min(unsafe.Offsetof(closureCode{}.ic), unsafe.Offsetof(closureCode{}.consts),
		unsafe.Offsetof(closureCode{}.regEpochs), unsafe.Offsetof(closureCode{}.regCalls))
)

// The call handler's scratch words.
const (
	sE = iota
	sWin
	sKind
	sRC
	sArgc
	sBase
	sTop
	sNF
	sSaved
	sI
	sEnd
	sV0
	sV1
	// sEnt says the callee is entered as regEnterW enters it, keeping its
	// arguments, which start at sKa on the argument stack.
	sEnt
	sKa
	// sBLEpoch is baseline code's: the global epoch past one, which its
	// block keeps beside its epochs' base (fv; baseline's CtxEpochNext).
	// No handler and no routine of the baseline code uses it.
	sBLEpoch
)

// A construction's and a super()'s entry (nativeNew, nativeSuper) are
// given to the call handler's entry in two of its words it does not use:
// the this binding of a derived class's frame, or 0, and super()'s
// new.target, an object.
const (
	sThisRef = sV0
	sNewTgt  = sV1
)

// nativeTable is a native dispatcher (internal/vm/internal/nativegen,
// "Variants"): its table's address, which a context gives the code
// (ctx.table), and which operations have a handler in it, every other's
// entry the exit stub's.
type nativeTable struct {
	addr uintptr
	has  [256]bool
}

package vm

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"sync/atomic"
	"time"

	intl "github.com/go-quickjs/go-intl"
	"github.com/go-quickjs/go-intl/date"
	"github.com/go-quickjs/go-intl/temporal"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Runtime holds all state for one JavaScript world: the intern table, the
// global object, the intrinsic prototypes and the interpreter stack.
//
// A Runtime is not safe for concurrent use. Embedding hosts that need
// parallelism create one Runtime per goroutine, which is also what isolates
// untrusted scripts from each other.
type Runtime struct {
	// Realm is the realm running now: the one the function executing
	// belongs to, or the one the host is evaluating in. Its fields are
	// promoted, so r.proto and r.global are the current realm's.
	*Realm
	// mainRealm is the runtime's primary realm, kept rooted across temporary
	// realm switches (RunIn, InRealm, cross-realm calls).
	mainRealm *Realm
	// realmStack pins outer realms saved on the Go call stack across nested
	// realm switches so major GC cannot reclaim an enclosing realm while an
	// inner realm executes.
	realmStack []*Realm

	atoms *atomTable

	// intlService is the Intl constructor reading its options, which V8's
	// messages about an option name; see enterIntl.
	intlService string
	// temporalLoaded is Temporal's calendars and zones, read when a
	// Temporal value first needs them.
	temporalLoaded *temporal.Data
	// normalizerLoaded is Unicode normalization, read when a string is
	// first normalized or a language's case rules first need it.
	normalizerLoaded *intl.Normalizer

	// usedNewTargetProto records that the built-in constructor now running has
	// read new.target's prototype for itself. It is saved and restored around
	// each one, so a construct nested inside another answers only for itself.
	usedNewTargetProto bool

	// stack backs every frame's locals and operands: the part of the value stack
	// that the system has been asked for, its first slots at first and more as calls
	// come past them (growStack), up to stackMax. It lies in an address range
	// reserved whole, so it never moves, which is what lets an upvalue safely hold
	// a pointer into a live frame's locals. Running out of the whole is exactly
	// "maximum call stack size exceeded".
	stack []Value
	// stackTop is the first unused slot of stack.
	stackTop int
	// stackHigh is the deepest the stack has been used since the last turn
	// ended, which is how much of it endTurn has to clear: every slot past
	// it is clear, which is what a closed runtime's stack goes back to the
	// pool with (ReleaseClosed), so what writes past the stack's top raises
	// it past what it writes first (stackWritten), or the frame it writes
	// does.
	stackHigh int
	// stackEnd is what a call's window is checked against, in Go, by the native
	// handlers and by the JIT's code (abi.Context's StackEnd): len(stack), less the
	// most any of the JIT's code takes past its window (jitState's regRoom). A call
	// past it is Go's to make, which has the stack grown first (growStack).
	stackEnd int
	// stackMax is how many slots the stack may have (Config's StackSize).
	stackMax int
	// frames is the call stack, held in blocks rather than in one array: a
	// frame is large, the depth limit is high, and a runtime that never
	// recurses should not pay for the whole limit up front. The blocks are
	// allocated as the depth grows and kept for later calls, and none of them
	// ever moves -- which is what lets the interpreter hold a *frame across
	// nested calls.
	frames [][]frame
	// frameDepth is how many frames are live, which is also where the next one
	// goes: the block is the depth divided by the block size and the frame is
	// the remainder.
	frameDepth int
	// cur is the block the next frame goes in and frameBase is the depth its
	// first frame sits at, so that a push needs no division.
	cur       []frame
	frameBase int

	// limits and their accounting.
	maxFrames int
	// meter measures the heap against the memory limit, and is nil when
	// there is none.
	meter *memoryMeter
	// stopped is the interrupt the script was stopped with; see stop.
	stopped error
	// nesting is how deep the engine is in recursion the frames do not
	// count; see nest.
	nesting    int
	nodeQuirks bool
	// cannotBlock is the host's agent policy: Atomics.wait validates its
	// arguments and then throws rather than suspending this agent.
	cannotBlock bool
	// runNative runs register frames by the native handlers
	// (regNativeDefault, testConfig): beside stopped, which runReg reads
	// before it, in the padding before regexpLits, so that it moves no
	// field.
	runNative bool
	// regTyped links typed code (regTypedDefault, testConfig).
	regTyped bool
	// regexpLits is the patterns of the RegExp literals the runtime has
	// evaluated, by their constants; see newRegExpLiteral.
	regexpLits [regexpLitCount]regexpLiteral
	// regexpCache is the patterns the runtime has compiled; see
	// compileRegExp.
	regexpCache map[regexpKey]*regexp.Regexp
	// argStack holds the arguments of the calls call1 and call2 make.
	argStack []Value
	// capsBuf holds the indices of each match a global replace or match, or
	// a split, is reading; exec reads its into the legacy statics' room
	// (legacyRegExpStatics.spare).
	capsBuf []int
	// sweptEpoch is the collector's cycle sweepStaleSlots last cleared in.
	sweptEpoch uint32
	// weakMaps holds the runtime's WeakMaps, for sweepStaleSlots and endTurn
	// to take the values of those that have gone off their keys, and
	// ReleaseClosed those of all of them; see weakmap.go.
	weakMaps *weakMapRegistry
	// frameHigh is the deepest the frames have reached since the frames past
	// the current depth were last cleared; see clearReturnedFrames.
	frameHigh int
	// joining is the objects a join or toLocaleString of Array or
	// TypedArray is under way on; see joinOnce.
	joining []Object

	// stackAccessor is the own stack property under WithNodeQuirks and for
	// Error.captureStackTrace, whose getter and setter are stackGetter and
	// stackSetter. stackSlot is the key an object that is not an error keeps
	// its frames under, which no script can name. preparingStack is set while
	// Error.prepareStackTrace runs.
	stackSlot      Atom
	preparingStack bool

	// ctx carries cancellation from the embedding host. The interpreter checks
	// it periodically, which is how a timeout or a cancelled request stops a
	// runaway script. It is the host's as the engine asks it (givenContext).
	ctx context.Context
	// abort stops whatever the runtime runs once it is closed, with or
	// without a context in force: it is how a host ends a worker, which may be
	// running a timer's callback rather than anything evaluated.
	abort <-chan struct{}
	// interruptCounter counts down to the next cancellation check, so that the
	// check costs one decrement per instruction rather than a context read.
	interruptCounter int

	// asyncModuleOrder numbers the modules that start waiting, which is the
	// order the ones waiting on them are run in when they finish.
	asyncModuleOrder int

	// symbolRegistry backs Symbol.for and Symbol.keyFor.
	symbolRegistry map[string]Symbol

	// wellKnown holds the well-known symbols, which the interpreter consults
	// for iteration, coercion and instanceof.
	wellKnown wellKnownSymbols
	// disposeAtom is Symbol.dispose's atom, which every using declaration
	// looks up.
	disposeAtom Atom
	// shapes is the runtime's tree of object layouts; see vm_shape.go.
	shapes *shapeTree
	// hasInstanceAtom is Symbol.hasInstance's atom, which every instanceof
	// looks up.
	hasInstanceAtom Atom
	// edgeStamp is when native code last polled, by the processor's counter,
	// where the poll found nothing to do: for a while after it the code gives
	// itself the budgets it spends (abi.EdgeStampDisp). It is 0, for the next
	// to be a poll, once anything but a back edge changes backEdges, a host's
	// function was called (hostFunc) or the host set what stops the runtime.
	edgeStamp uint32
	// backEdges counts down the backward jumps until the interpreter next
	// checks whether it has been interrupted. Whatever changes it but a
	// back edge says so in edgeCredit (setBackEdges).
	backEdges int
	// regexpFlagAtoms are the names of regExpFlagNames' getters.
	regexpFlagAtoms [len(regExpFlagNames)]Atom
	// edgeCredit is how much backEdges was changed by but by back edges:
	// each budget a check gives, less what was left, and, negative, what a
	// check made due at once threw away. backEdges less it is the clock
	// native code's work is counted by (edgeClock), which falls by one a
	// back edge whatever tier runs it and never otherwise.
	edgeCredit int
	// edgeOn is the clock (edgeClock) when native code of the run calls of
	// Go are of (jitState's regRunAt) last went on (jitRunOn): that run's
	// alone, set and put back with regRunAt (jitRunMark).
	edgeOn int
	// The rest of the room of the realm's argsLayouts, matchLayout and
	// iterResultShape, which were the runtime's, so that no field the
	// interpreter reads moves.
	_ [2]uintptr
	// comma is ",", join's separator when it is given none.
	comma String
	// splitBuf is where split collects its pieces before the array is made
	// of them, kept for the next split.
	splitBuf []Value
	// intStrings are the strings of the integers below len(intStrings),
	// each made the first time it is asked for: see intString.
	intStrings *[1024]String
	// charStrings are the strings of one ASCII character, and wordStrings
	// those of undefined, null, false and true, made the first time each is
	// asked for: see unitString and wordString.
	charStrings *[128]String
	// latin1Strings are those of one character from 128 to 255
	// (latin1CharString).
	latin1Strings *[128]String
	wordStrings   [4]String

	// keptAlive holds the values a WeakRef has handed out during the current
	// job. Two calls to deref in one turn have to answer the same way, so the
	// target cannot be collected between them; the list is released when the
	// job queue drains.
	keptAlive []Value
	// held is what Go code keeps references in, in memory of Go's own, for
	// as long as it is at work with it (heldrefs.go).
	held []heldEntry
	// onUncaughtException reports to the host an exception nothing in the
	// script can catch -- one a queueMicrotask callback or a finalization
	// callback throws, which runs as a job of its own with nothing to throw
	// at (see OnUncaughtException).
	onUncaughtException func(error)

	// maybeUnhandled holds the promises rejected with nothing waiting for
	// them, which the end of the turn decides about.
	maybeUnhandled []Object
	// onUnhandledRejection is what the host wants done about one.
	onUnhandledRejection func(reason Value, promise Value)

	// microtasks is the promise job queue, drained between turns. Reactions are
	// never run synchronously: that ordering guarantee is what makes a then
	// callback observe a consistent world.
	microtasks []*job
	// hostJobs is what other goroutines have finished for the runtime.
	hostJobs hostQueue
	// typeofStrs are the strings typeof answers, made once each: a program
	// that asks typeof in a loop otherwise makes a string every time. They
	// are the runtime's own, since a String caches its code units in itself.
	typeofStrs [8]String
	// asyncCtx is the async context: a value the host sets, which a job
	// carries from where it was queued -- a reaction, from where it was
	// registered -- to where it runs. See SetAsyncContext.
	asyncCtx Value
	// asyncWaits are the runtime's waiters in Atomics.waitAsync.
	asyncWaits asyncWaits

	// rnd is Math.random's cache and generator, made at its first use.
	rnd *mathRandom

	// Host is the embedding API's handle on this runtime, which a Go function
	// called from script is given back.
	Host any

	// moduleLoader fetches a module's source; the modules it makes are each
	// realm's own.
	moduleLoader ModuleLoader
	// onImportMeta fills in a module's import.meta, which is the host's to
	// decide the contents of.
	onImportMeta func(specifier string, meta Object)

	// evaluator compiles and runs source text for eval and the Function
	// constructor. It is nil when code generation is disabled.
	evaluator     Evaluator
	compileModule func(specifier, source string) (*Module, error)

	// dateRoom is read by nothing: it keeps the offsets of the fields after
	// it, which the interpreter's hot code and the native handlers read.
	dateRoom [3]uintptr

	// pendingTail is the call a frame ended in, for run to make in its place.
	pendingTail tailCall
	// treeTail is read by nothing: it keeps the room of the removed closure
	// trees' tail calls, so that no other field moves.
	treeTail bool
	// tailSwapDepth is read by nothing either. It is in the room after
	// treeTail, so that no other field moves.
	tailSwapDepth int32

	// locale is the language a program means when it does not say which: the
	// one the machine is set to, unless the host chose another.
	locale string
	// clock and timeZone supply Date with the current time and the local zone.
	// They are fields rather than direct calls to the time package so that a
	// host can give a sandboxed script a fixed clock, or none at all. A nil
	// timeZone is the host's.
	clock    func() time.Time
	timeZone *intl.TimeZone
	// dates is local time as Date reckons it, go-intl's Environment, made
	// from the three above when a Date first needs it and made again when
	// one of them changes.
	dates *date.Environment
	// intlData is go-intl's data with the locale as ICU's default, made when
	// first used (intlSource).
	intlData intl.Source

	// The caches below are tables of their own, kilobytes long, kept last
	// so that the fields the interpreter reads on every call and step stay
	// together at the front, a few cache lines apart rather than kilobytes.

	// The room of the realm's primProps, 64 entries of 24 bytes, which was
	// the runtime's: what follows stays where it was within its cache
	// lines and pages.
	_ [192]uintptr
	// keyAtoms remembers the atoms of key strings the runtime handed out,
	// in sets of keyWays; see keyString and keySet.
	keyAtoms [1 << keyAtomsBits]keyAtom
	// bigTmp is where BigInt arithmetic makes a result before it is held
	// in its Value or a BigInt of its own (bigint.go's bigRoom).
	bigTmp []uint
	// modfetch is the asynchronous module loader and its calls, made when a
	// loader is installed; see modulefetch.go.
	modfetch *moduleFetch
	// hostCalls counts the host's callbacks the runtime is inside while it
	// loads modules -- a loader, a synthetic module's evaluate -- with no
	// script running; see hostCall.
	hostCalls int
	// someFns are the templates whose someFn has been set since the last
	// collection.
	someFns []*closureCode
	// openIndex finds a frame's open upvalues where it has many (openOn).
	openIndex openIndex
	// layoutTables counts the tables of the layouts there are.
	layoutTables layoutTables
	// sharedChecked counts the comparisons of all the data that functions
	// share with what it was made (verifyShared).
	sharedChecked uint64
	// debug is the debugger of a runtime made for one, and nil for any
	// other; see debug.go.
	debug *debugState
	// The room of the realm's powFn, atan2Fn and hypotFn, which were the
	// runtime's, so that no field the interpreter reads moves.
	_ [3]uintptr
	// sourceMaps maps stack traces through scripts' source maps, once a
	// host gives a loader; see sourcemap.go.
	sourceMaps *sourceMaps
	// treeSuspend is read by nothing: it keeps the room of the removed
	// closure trees' suspension, so that no other field moves.
	treeSuspend *suspendSignal
	// treeSig is the suspension a yield or an await hands out (regSuspend,
	// jitRegSuspend), read by the resumption it ends before anything can
	// suspend again, so one serves them all, and a suspension allocates
	// nothing.
	treeSig suspendSignal
	// tailArgs is cleared at a turn's end (turnLeftovers) and written by
	// nothing: it kept the arguments the removed closure trees' calls in
	// tail position copied out of their frames' windows.
	tailArgs []Value
	// arraySamples are the literal sites holding a sample, which a
	// collection or the turn's end releases (arrayroom.go). They take the
	// room of the realm's leafFns, which was the runtime's, so that no later
	// field moves.
	arraySamples []*arrayRoom
	// thisCells hold the this bindings of derived constructors' frames
	// that no closure or eval can capture, by the frame's depth
	// (regRunFD): each construction of such a class had allocated
	// one. At the end, so that no field the interpreter reads moves.
	thisCells []thisBinding
	// keyStrings is the string keyString made for each atom that is no
	// index, by its number: made once, as a string is never changed, where
	// each loop over a dictionary's keys had made each of them anew. At the
	// end, so that no field the interpreter reads moves.
	keyStrings []String
	// forInLast is the last for...in's cursor made or taken, which the next
	// takes if its loop has finished, or its spare (forInCursor), and
	// clearReturnedFrames lets go.
	// Here, so that no field the interpreter reads moves.
	forInLast *forInObject
	// json is what JSON keeps from one call to the next.
	json *jsonState
	// typedEpoch counts the changes to where any of the runtime's buffers'
	// bytes are and how long they are: a detach, a resize, a growth. A
	// view's copy of where its elements are and how many it has
	// (typedArrayData's data and length), which native code reads, holds
	// while its epoch is this one. It starts at 1, so that a view never
	// filled in, whose epoch is 0, holds nothing. After everything the
	// interpreter reads, so that none of it moves.
	typedEpoch uint64
	// tailLoopDepth is the frame depth regTailLoop makes its calls at, or
	// -1: regCall leaves errTailCall to the loop that called it.
	tailLoopDepth int
	// regExtras is, by frame depth, the arguments past its parameters the
	// last register call made at that depth with more arguments than
	// parameters was given, which the callee's bindings overwrite in its
	// window: what f.arguments reads of them (regKeepWindow).
	regExtras []regExtra
	// regRestart is the register code a register frame was given in place
	// by a tail call (regTailInPlace), which runReg continues with.
	regRestart *regCode
	// regFree is the register frames' states not in use, a list by their
	// next (regEnter): a frame's handlers are given its state.
	regFree *regState
	// ofLast is the last cursor over an array or a Map's or a Set's
	// iterator made, which the next takes once its loop or pattern has
	// released it (arrCursor, mapCursorOf), and clearReturnedFrames lets go.
	ofLast *iterObject
	// dictKeys is the keys of the last dictionary a for...in walked, by
	// its layout (dictForIn), which clearReturnedFrames lets go.
	dictKeys dictKeys
	// strConsts are the strings the program's string constants were made,
	// by their text, held weakly (constString).
	strConsts map[string]String
	// caseMemo remembers the case conversions of short ASCII strings by
	// their text (asciiCaseMemo); made at the first.
	caseMemo *caseMemo
	// cbFree is the built-ins' callbacks not in use, a list by their next
	// (regCallbackOf).
	cbFree *regCallback
	// concats remembers short concatenations and repeats (concatpair.go),
	// made once concatCount of them have been made without it.
	concats     *pairMemo
	concatCount uint32
	// reuseQuiet counts Go's runs of an instruction or a call for native
	// code under way, whose frame's slots may not hold what its locals do:
	// exec's leaf is then told nothing of a call's locals (reuseCallRest).
	// It takes the word concatCount leaves.
	reuseQuiet int32
	// concatMemo is the short strings joins made, which a join making the
	// same text returns (joinShort), made by the first join.
	concatMemo *concatMemo
	// ctorsKnown is the constructors instanceof has answered for as
	// OrdinaryHasInstance does, and what proves it still would be
	// (instanceOfEntry).
	ctorsKnown [instanceOfEntries]instanceOfEntry
	// regFreeTyped is regFree's list for typed code's frames, whose
	// states keep native contexts of the typed table (regEnterTyped).
	regFreeTyped *regState
	// Room, so that no field past it moves.
	_ uintptr
	// typedRuns are the code entries running typed code, innermost last,
	// whose frames a stack trace finds the positions of in the typed
	// code (typedFrame), and whose contexts bufferChanged keeps current.
	typedRuns []typedRun
	// asmHeaps are the heaps of typed code native code reads, which
	// bufferChanged keeps current (asmHeapKeep), held weakly: a heap lives
	// as long as its typed code does (regCode's typedExt), and past its
	// buffer, which the engine heap frees, until Go's collector finds it:
	// a collection drops those of the buffers it frees (sweepAsmHeaps).
	asmHeaps []weak.Pointer[asmHeap]
	// gcYield is Config.GCYieldMode's state (writebarrier.go), after every field the
	// interpreter reads, so that it moves none of them.
	gcYield gcYieldState
	// nativeCounts is what a test counts of the native code's work in the
	// runtime (nativeCounters), nil but in a runtime made while one
	// counts: after every field the interpreter and the native code read,
	// so that it moves none of them.
	nativeCounts *nativeCounters
	// test is the switches a test made the runtime with (Config's test),
	// nil but in a test's runtime: after every field the interpreter and
	// the native code read, as nativeCounts is.
	test *testConfig
	// siteSamples is the new_object sites' samples, by site: the object each
	// learning site made last, or the objects its native code's pool is to
	// give (siteSampleOf), which its next execution reads, or a sweep or
	// the turn's end (siteSamplesLetGo), nil when none is held. After every
	// field the interpreter and the native code read, as test is.
	siteSamples map[*propCache]siteSampleOf
	// numberStrings is the number string cache (numberString): numbers
	// formatted again, past intStrings, its table here rather than behind a
	// pointer, and after every field the interpreter and native code read.
	numberStrings [numberStringsSize]numberStringEntry
	// gcYieldAuto is Config.GCYieldMode's GCYieldAuto's state
	// (writebarrier.go), past every field the native handlers read.
	gcYieldAuto gcYieldAutoState
	// caught is the Thrown a throw certain to be caught borrows (regThrow,
	// Thrown's local), given back empty by the handler that took its value
	// (releaseCaught); nil while one is lent.
	caught *Thrown
	// shapeTable maps RecordShape IDs to *shape; placed before jitFields so
	// native handlers read it at the same offset with and without quickjs_jit.
	shapeTable []*shape
	// cursorIs is the bits of the cursor that the native handlers stepped
	// last and cursorAt the address of its iterState, noCursor and 0 where
	// there is none: a loop's next step finds its state by comparing the
	// register with cursorIs, where following it takes three loads, each
	// waiting for the one before (nativegen's cursorState). Neither keeps the
	// cursor: a register that has it does. A collection, after which another
	// object may have its place, forgets both (sweepWeakCollections).
	cursorIs uint64
	cursorAt uintptr
	// jitFields is the optional native tier's state, empty in builds
	// without it. It comes after everything the interpreter reads, so that
	// a build with the tier moves none of their offsets, and before the last
	// field, so that an empty one adds no padding.
	jitFields
	runtimeTail
}

// runtimeTail is what follows the native tier's state in a Runtime: one
// field, whatever it comes to hold, so that nothing added to it moves a
// field the interpreter or generated code reads.
type runtimeTail struct {
	// hostHeld is what host packages keep references in (HoldUntil).
	hostHeld []*hostHeld
	// funcSlab is what the data of the built-in functions are cut from
	// while a realm is built.
	funcSlab []funcData
	// groupsMade is the groups' layouts made, or given their objects' layout,
	// since the last major collection, which visits them (groupsTold).
	groupsMade []*groupsLayout
	// jobHead is where the microtasks still to run begin: those before it
	// have run. The queue is reused from its start once it empties, rather
	// than each job taken from the front of the slice, which made an append
	// at its end reallocate it about once a job.
	jobHead int
	// nativeCtxs is every native context the runtime has made, each the
	// runtime's for its life with the state it is of (regFree): what the
	// sweep of a collector's cycle finds those running among
	// (endedStatesLetGo).
	nativeCtxs []*nativeCtx
	// absentObj is an object of no layout whose one value is undefined, made
	// the first time it is asked for: see absentObject.
	absentObj Object
	// ctxDone is ctx's Done(), asked once where SetContext installs ctx:
	// what every check of it reads, nil for a context that never ends
	// (context.Background's) or none. ctxErr is ctx's Err() once ctxDone
	// has closed, asked once and kept (ctxEnded).
	ctxDone <-chan struct{}
	ctxErr  error

	// waitAsyncPromises holds pending Atomics.waitAsync promises on the
	// runtime's goroutine so cross-goroutine notifiers capture only a numeric
	// slot ID (slot 0 unused; TestHeapWaitAsync).
	waitAsyncPromises []Object
	waitAsyncFree     []uint32

	// Entry guard, engine heap lifecycle, record tables, and collection-deferral state.
	heap            *heap.Heap
	refs            heap.Refs // heap's
	scratch         propCache // scratchOf's
	heapStack       *heap.ValueStack
	bigFree         *bigFreeList
	sweptHeapEpoch  uint64
	templateTable   []*closure
	realmTable      []*Realm
	moduleTable     []*Module
	codeTable       []*codeRecord
	weakRefs        []Object
	finalizers      []Object
	pendingCleanups []pendingCleanup
	objFinalizers   []objFinalizer
	heapUnmapCount  int
	noStackScan     bool               // built-ins hold collections off (a test's, before the heap is made)
	scanG           uintptr            // the goroutine whose stack has the frames, 0 if it is not known (EnterEntry)
	entered         string             // the function of the outermost entry, where no stack is read
	unlisted        map[uintptr]string // unlistedAt by where a call returns to
	heapClosed      bool
	initErr         error
	entryDepth      int
	noGC            int

	// goGCCanary detects Go garbage collections synchronously without a
	// cleanup goroutine: once Go collects the unreferenced canary, Value()
	// reads nil and PollGoGC frees the slots of what the host has dropped.
	// One that a word on the stack keeps is given up for the next (toldByGo).
	goGCCanary weak.Pointer[[4]uint64]
	// jobNow is the job under way, or nil, and those that wait for its end
	// after it (job.next): roots
	// while they are off the microtask queue or suspended on the Go stack.
	jobNow *job
	// freeJobs are jobs that have run, zero but for next, for newJob: nFreeJobs
	// of them.
	freeJobs  *job
	nFreeJobs int
	// draining is how many drains of the queue are under way, one within
	// another (DrainJobs).
	draining int

	// young are the functions' caches the next minor collection looks
	// through (youngCaches).
	young youngCaches
	// filled are those filled while a mark in steps is open (filledCaches).
	filled filledCaches
	// cachedShapes are the shapes a major collection under way has met in
	// the caches of the functions it reached (askCachedShapes).
	cachedShapes []*shape
	// unboundThis are the bindings that an arrow took before a super()
	// bound them (traceUnboundThis).
	unboundThis []weak.Pointer[thisBinding]

	// unwound is the first panic that unwound the runtime's frames
	// (Unwound), after which it runs no more script; OnUnwound, which its
	// host may set, is told so once, as it happens. Last, past what the
	// native handlers read.
	unwound   *Unwound
	OnUnwound func()
	// left says the outermost call into the runtime ended abnormally
	// (hostLeave): what its frames were in runs no more, though the depths
	// say otherwise. atEnd is what waits for the outermost entry to end: dueRelease,
	// which says ReleaseClosed was called before then, and dueHeld (noteHeld).
	left  bool
	atEnd uint8
	// cut says that a panic went through a use (BeginUse), and hostRuns that code of the
	// host's runs within one, or never returned (HostRuns). The runtime goes on, but what its
	// heap says of itself is not relied on as it is closed (closeHeap).
	cut, hostRuns bool
	// below is what the calls under way hold (entry_below.go).
	below uint32

	// keyStringsNew are the atoms whose keyStrings were made since the last
	// collection. The others' strings are old, and what a minor one keeps.
	keyStringsNew []Atom
	// stressEdges and stressCalls are where edgeClock and interruptCounter
	// stood at the last safepoint of a heap that collects after every so many
	// back edges or calls (heap.Checks.Stress; stressRan).
	stressEdges, stressCalls int

	// idle is what the runtime is collected by where its host leaves it alone.
	idle idleState
	// heapProf is what is kept for profiles and snapshots of the heap, nil
	// until one is asked for (heap_profile.go).
	heapProf *heapProfile
	// callsHeld and edgesHeld are what interruptCounter and backEdges are to
	// have once a safepoint has made the collection the heap wants, 0 where
	// nothing is held back (fillCalls).
	callsHeld, edgesHeld int
	// asked says that the heap asked for a collection and neither a safepoint
	// nor a stop has been since, and askedPolls how many checks at no safepoint
	// have, but for those of a built-in's own work (overdue).
	asked bool
	// atCall says that a collection is made at a call of Go's whose frame is not
	// there yet (callSafepoint).
	atCall bool
	// useDone says that the innermost use has done its work, and is the next to end (UseDone).
	useDone    bool
	askedPolls int
	// uses counts the BeginUse under way, whose callers may hold references in
	// variables while no frame runs.
	uses int
	// overdueAt is what had been allocated as overdue was last told, and
	// overduePiece the most between two times of those since a collection.
	overdueAt, overduePiece uint64
	// genLast is the last cursor over a generator made by itself, which the next
	// loop or pattern over one takes once its own has released it, as ofLast.
	genLast *iterObject
	// cursorTurn, in a heap that poisons, is 1 or 2, by turns: whether
	// cursorGone writes over the next released cursor. It is 0 in any other.
	cursorTurn uint8
	// looked is a look ahead at the runtime's own tables.
	looked tablesLook
	// told are the caches that the last step was told of, for a check (namesTold).
	told *toldCaches
	// conversions are how the objects converted last were, or nil.
	conversions *conversions
	// evalTrees are the templates of evaluated code that keep their syntax trees
	// since the last major collection began to mark (dropEvalTrees).
	evalTrees []*templateRecord
	// codeBudget says, in the build with quickjs_verify, that baseline code has
	// the budget of back edges while a function of Go's that it called runs: what
	// sets the runtime's then is lost (budgetTaken), and panics (setBackEdges).
	codeBudget bool
	// jobsSeen and unhandledSeen are how many of microtasks and of maybeUnhandled
	// the last collection visited (seenCount).
	jobsSeen, unhandledSeen seenCount
	// keptSeen is keptAlive's, and rootsNew what symbolRegistry and
	// waitAsyncPromises were given since the last collection.
	keptSeen seenCount
	rootsNew newRoots
	// weakRefsSeen, finalizersSeen and objFinalizersSeen are how many of these the
	// last collection looked through, and registered the registrations made since
	// (sweepWeakCollections).
	weakRefsSeen, finalizersSeen, objFinalizersSeen int
	registered                                      []pendingCleanup
	// given is the context that ctx leads to, where it is not nil.
	given givenContext
	// regStates are the states that Go's handlers run frames by (makeStates).
	regStates [][]regState
	// longHeld is what noteHeld found in the outermost entry under way.
	longHeld longHeld
	// sortList is an empty list that toSorted sorts a few values in, lent to
	// one sort at a time, nil while it is: nothing is in it between two.
	sortList []Value
	// holds is the memory of host packages' own that the host was given the
	// bytes of, each held once, by how many values that it has not released
	// (HeldBytes).
	holds map[HostHeld]int
	// scopeHolds is which of these the values of each open scope have asked for,
	// by the cell that they share.
	scopeHolds map[*heap.RootCell]map[HostHeld]struct{}
}

// Realm is a set of intrinsics and the global object that goes with them.
//
// A runtime has one it is made with, and may make more; they share
// everything else -- the stack, the job queue, the symbols. A function
// belongs to the realm it was made in, and runs in it whoever calls it.
type Realm struct {
	// agent is the runtime the realm belongs to.
	agent *Runtime
	// shadow marks a ShadowRealm's realm, which shares nothing with any
	// other: not its objects, and not through a stack trace either.
	shadow bool
	// names records the intrinsic prototypes by name, so that one realm's
	// can be found for another's: a constructor whose new.target names no
	// prototype falls back to the one of new.target's realm.
	names []namedIntrinsic

	// modules maps a resolved specifier to its module, so that importing the
	// same module twice in a realm yields the same instance. Each realm has its
	// own: a ShadowRealm that imports a module gets an instance of its own.
	modules map[string]*Module
	// requested remembers what a module a request of a referrer resolved to,
	// which the standard requires to be the same every time: linking asks
	// again for each import, and the host's loader is not asked again.
	requested map[[2]string]*Module

	// scope and sandbox are set for a context, as node:vm makes them: scope
	// is what its global code resolves names against, a proxy of the global
	// object that forwards to sandbox first. See contextify.go.
	scope   Object
	sandbox Object

	// global is the global object, and globalEnv is the scope that var and
	// function declarations at the top level bind into.
	global Object
	// intlProtos holds the prototypes of the Intl constructors, which are
	// built only if something asks for Intl at all.
	intlProtos map[string]Object
	// intlFallback is the symbol a formatter made without new is hidden under.
	intlFallback Symbol
	// intlNamespace is Intl, once it has been built.
	intlNamespace Object
	// lazyGlobals settles each global built when first read -- Intl,
	// Temporal -- into the data property it stands for; see
	// defineLazyGlobal.
	lazyGlobals map[Atom]*lazyGlobalEntry
	// temporalDurationProto is retained because Instant difference operations
	// create Duration results after the lazy Temporal namespace has been built.
	temporalNamespace     Object
	temporalDurationProto Object
	// PlainDateTime conversions create PlainDate results through the retained
	// intrinsic prototype rather than an observable constructor lookup.
	temporalInstantProto        Object
	temporalPlainDateProto      Object
	temporalPlainDateTimeProto  Object
	temporalPlainMonthDayProto  Object
	temporalPlainTimeProto      Object
	temporalPlainYearMonthProto Object
	temporalZonedDateTimeProto  Object
	// globalLex holds a script's top-level let, const and class bindings.
	//
	// They are not properties of the global object -- `let x = 1` does not make
	// globalThis.x -- but they outlive the script that declared them and are
	// visible to the next one and to eval, so they need somewhere of their own
	// to live. A binding still in its dead zone is stored uninitialized.
	globalLex Object
	// lexNames has a bit set for each name globalLex has a binding of, by
	// atom: whether a global's name is shadowed by one is asked at every
	// global read and write, and a binding, once declared, stays.
	lexNames []uint64
	// intrinsics holds the prototypes and constructors that the specification
	// requires to exist before any script runs.
	proto         intrinsics
	stackAccessor Value
	stackGetter   Object
	stackSetter   Object
	// frameless are the built-ins a trace passes over, as V8 runs them
	// without a frame: Function.prototype.call and apply, Reflect.apply and
	// Reflect.construct.
	frameless [4]Object
	// globalThis is the global object as a Value, held once because a sloppy
	// call with no receiver substitutes it on every call.
	globalThis Value
	// genFuncProto, asyncFuncProto and asyncGenFuncProto are the intrinsic
	// prototypes of the three kinds of function that are not ordinary.
	genFuncProto      Object
	asyncFuncProto    Object
	asyncGenFuncProto Object
	// typedArrayCtor is %TypedArray%, and typedArrayProtos and typedArrayCtors
	// hold one prototype and one constructor per element type.
	//
	// The constructors are recorded rather than read back from each prototype's
	// constructor property, which a script may redefine: the species protocol
	// falls back to the intrinsic, and an intrinsic that a script can replace
	// is not one.
	typedArrayCtor   Object
	typedArrayProtos [12]Object
	typedArrayCtors  [12]Object
	// collectionCtors are Map, Set, WeakMap and WeakSet, by collectionKind, and
	// collectionProtos their prototypes, for newCollection.
	collectionCtors, collectionProtos [collectionKinds]Object
	// promiseCtor is the intrinsic Promise, which the capability machinery
	// compares against to take its fast path.
	promiseCtor Object
	// throwTypeErrorFn is %ThrowTypeError%, the one function that both reading
	// and writing a restricted property calls. There is exactly one of it per
	// realm, which a script can observe.
	throwTypeErrorFn Object
	// hasInstanceFn and regexpExecFn are Function.prototype[Symbol.hasInstance]
	// and RegExp.prototype.exec, which instanceof and the RegExp methods call
	// with call1.
	hasInstanceFn, regexpExecFn Object
	// applyFn is Function.prototype.apply, which a call of apply given a
	// function's own arguments stands in for; see regApplyArgs.
	applyFn Object
	// callFn is Function.prototype.call, whose calls callDirect makes
	// itself; see callThrough.
	callFn Object
	// reflectConstructFn is Reflect.construct, whose calls the call
	// handler makes constructions it enters itself (nativeReflect).
	reflectConstructFn Object
	// regexpFlagProps is RegExp.prototype's flags getter and the getters it
	// reads, as the realm made them: see builtinFlags.
	regexpFlagProps []builtinProp
	// regexpExecProps is RegExp.prototype.exec as the realm made it.
	regexpExecProps []builtinProp
	// regexpReplaceProps is RegExp.prototype[Symbol.replace] as the realm
	// made it.
	regexpReplaceProps []builtinProp
	// regexpSplitProps is RegExp.prototype's constructor and Symbol.match,
	// and regexpSpeciesProps RegExp[Symbol.species], as the realm made them:
	// see splitDirect.
	regexpSplitProps, regexpSpeciesProps []builtinProp
	// objectToStringFn is Object.prototype.toString, which tells a structured
	// clone how V8 would name an object it refuses.
	objectToStringFn Object
	// arrayValuesFn is Array.prototype.values, which the iteration fast paths
	// compare against: an array iterates the way they assume only if this is
	// still what its Symbol.iterator resolves to.
	arrayValuesFn Object
	// arrayIterNextFn is %ArrayIteratorPrototype%.next, which for-of's fast
	// path stands in for only while it is still there.
	arrayIterNextFn Object
	// arrayIterCell is the validity cell of %ArrayIteratorPrototype%'s
	// chain as it was when nothing on it had a return method, or nil
	// (arrayIterNoReturn): while it is valid, closing an array walked in
	// place runs nothing.
	arrayIterCell *protoCell
	// uint8Proto is Uint8Array.prototype, which the base64 conversions need in
	// order to build their results.
	uint8Proto Object
	// iteratorCtor, helperProto and wrapProto back the iterator helpers.
	iteratorCtor Object
	helperProto  Object
	wrapProto    Object
	// pureRefused records, while a pure body is evaluated, that a store
	// below was refused for want of mayStore; see pureCallAt.
	pureRefused bool

	// building says whether the realm is still being initialized.
	building bool
	// templatesAt is how many entries templateCache is to have before it is
	// looked through for code since collected (newTemplateSites). In the
	// padding after building, so that no field the interpreter reads moves.
	templatesAt int32
	// evalFn is the intrinsic eval, which a call site compares its callee
	// against: a direct eval is one that actually reaches this function, and a
	// name that resolves to anything else is an ordinary call.
	evalFn Object
	// arrayBufferProto and typedArrayProto are held here rather than in
	// intrinsics because the typed array constructors are generated in a loop
	// and need to reach them by name.
	arrayBufferProto Object
	// sharedArrayBufferCtor is the intrinsic SharedArrayBuffer, which its
	// slice falls back to when a species gives none.
	sharedArrayBufferCtor Object
	// abstractModuleSource is %AbstractModuleSource%, which no global names.
	abstractModuleSource Object
	// legacyRegExp is what RegExp.$1 and the rest describe.
	legacyRegExp legacyRegExpStatics
	// arrayBufferCtor is the intrinsic ArrayBuffer, which slice falls back to
	// when the object names no species of its own.
	arrayBufferCtor Object
	typedArrayProto Object
	// templateCache keeps the object identity that tagged templates require:
	// the same template site must hand the same strings array to its tag on
	// every evaluation. It is by the address of the site's function, which
	// it holds weakly, so that code nothing can run goes (templateSites).
	templateCache map[uintptr]*templateSites
	// genIterFn and genNextFn are %IteratorPrototype%[Symbol.iterator] and
	// %GeneratorPrototype%.next, which a for-of loop over a generator need
	// not look up while they are what the generator inherits; see
	// generatorIteration.
	genIterFn Object
	// throwTypeErrorPair is the accessor pair of an unmapped arguments
	// object's callee, %ThrowTypeError% for both halves: one per realm, as
	// the function is, shared by every such object, since a
	// non-configurable pair is never changed in place.
	throwTypeErrorPair Value
	// genReturnFn is %GeneratorPrototype%.return, which closing a loop
	// over a generator need not call as a script calls it; see iterReturn.
	genReturnFn Object
	// genIteration is what generatorIteration found last, kept while it
	// holds.
	genIteration genIterationCache
	// spanBuf is the room a global replace or match keeps its matches'
	// indices in, lent to one at a time (takeSpans).
	spanBuf []int
	// regexpSpares holds, for each of the runtime's RegExp literals
	// (Runtime.regexpLits), a RegExp of the realm's it made that a call of
	// the built-in exec or test was done with, and that nothing else can
	// reach, for its next evaluation to be: see regexpLiteralDone.
	regexpSpares [regexpLitCount]regexpSpare
	// regexpTestFn is RegExp.prototype.test as the realm made it, and
	// regexpTestProps the property that holds it: with regexpExecFn, the
	// methods a call of a RegExp literal's may give the literal its RegExp
	// back after (regexpLiteralDone).
	regexpTestFn    Object
	regexpTestProps []builtinProp
	// regexpProtoShape is RegExp.prototype's layout as the realm was built
	// with it, which a script's change to it leaves for good.
	regexpProtoShape *shape
	// strReplaceFn, strSplitFn and strMatchFn are String.prototype.replace,
	// split and match as the realm made them, and regexpSymSplitProps and
	// regexpSymMatchProps RegExp.prototype[Symbol.split] and [Symbol.match]:
	// with strReplaceAllFn, strSearchFn and regexpSymSearchProps, what a call
	// given a RegExp literal may give the literal its RegExp back after
	// (regexpArgCall).
	strReplaceFn, strSplitFn, strMatchFn     Object
	regexpSymSplitProps, regexpSymMatchProps []builtinProp
	// regexpExecDead is where exec's leaf, the function regexpExecFn holds
	// (regexpLeaves), is told that nothing reads the result of the call
	// about to be made (regexpLeaf's dead).
	regexpExecDead *Object
	// strReplaceDead is where String.prototype.replace, the function
	// strReplaceFn holds, is told so of the call about to be made, of its
	// RegExp (replaceDead's dead).
	strReplaceDead *Object
	// regexpExecFD and strReplaceFD cache the funcData of regexpExecFn and
	// strReplaceFn to avoid repeated extern-table lookups in marked RegExp calls.
	regexpExecFD, strReplaceFD *funcData
	genNextFn                  Object

	// What follows had been the runtime's, each once for all its realms, but
	// each holds what a realm's own code made or found -- its built-ins, a
	// layout of one of its prototypes -- and nothing of the runtime's may
	// hold a realm (see realm.go). At the end, so that no field the
	// interpreter reads moves.

	// powFn is Math.pow, which the native tier computes itself where its
	// answer is exact (jitFeedback.Intrinsic).
	powFn Object
	// atan2Fn and hypotFn are Math.atan2 and Math.hypot, which native code
	// has Go compute.
	atan2Fn, hypotFn Object
	// randomFn is Math.random, which native code makes itself (a native
	// tier's intrinsic).
	randomFn Object
	// leafFns are the built-ins with a frameless application past
	// elemRandom (setElemOp), for the JIT to know them by (jitPlainSet).
	leafFns []Object
	// argsLayouts are the layouts of an unmapped and a mapped arguments
	// object, from the first of each made.
	argsLayouts [2]*shape
	// matchLayout is the layout of a match result made by a regexp without
	// the d flag, from the first one made.
	matchLayout *shape
	// iterResultShape is the shape of a { value, done } result, from the
	// first one made.
	iterResultShape *shape
	// shared is the cache of the reads that have given up their own, made
	// when one first does, or nil: none, or let go of (realm_caches.go).
	shared *sharedCache
	// deep is the cache of the additions made at the sites that have given
	// up their own (deepStore), made when one first is, or nil, as shared.
	deep *deepAdds
	// has is the cache of the in operator's answers (see reg_in.go),
	// made when one is first remembered, or hasNone, never nil: code
	// compiled for the operator reads it here.
	has *hasCache
	// finalizing are the FinalizationRegistry objects with this realm's
	// callbacks that have had cells, which keeps one a script has let go
	// of for its targets' sake, and finalizingAt how many of them there
	// are to be before they are looked through for those with no cell
	// left (keepRegistry).
	finalizing   map[Object]struct{}
	finalizingAt int
	// jsonHints is what JSON.parse has seen of the realm's documents.
	jsonHints *jsonHints
	// forInChains is what for...in loops found of the prototype chains
	// above the objects they walked: chains with no enumerable key, by
	// their first prototype and their validity cell (protosNoEnum).
	forInChains [2]forInChain
	// callerAccessors are the getter and setter of the realm's sloppy
	// functions' own caller in standards mode, made when first needed; see
	// legacyCallerAccessors.
	callerAccessors [2]Object
	// primAbsent remembers the keys found nowhere on a primitive's
	// prototype chain, with the chain's cell; see primData. Made when
	// first needed.
	primAbsent *[64]primAbsentEntry
	// Original own slots, checked against the current property layouts.
	arrayIteratorSlot, arrayNextSlot int32
	// strReplaceAllFn is String.prototype.replaceAll as the realm made it.
	strReplaceAllFn Object
	// arrJoinFn is Array.prototype.join as the realm made it.
	arrJoinFn Object
	// regexpInitShape is the layout of a RegExp the realm makes -- lastIndex
	// its one property, writable, the realm's RegExp.prototype its
	// prototype -- which native code takes a RegExp's layout for (the
	// interpreter's intrinsics, the JIT's routines): nil until the realm
	// makes its first RegExp (newRegExpObject, jitRegExpEnsure).
	regexpInitShape *shape
	// usingFree is one empty using scope, kept only after the last
	// disposer has returned. Its object is private to the register code.
	usingFree *usingScope
	// caches are what shared, deep and has are, while the realm holds them,
	// else nil (realm_caches.go).
	caches *realmTables
	// ranCode, in the verifier's build (verifyShapes), says code of the
	// realm has been prepared to run (prepareIn): Contextify panics after
	// it. warmContext says a test made the realm a context after its code
	// ran (contextifyAfterRunning), which no public path does.
	ranCode, warmContext bool
	// recordID is this realm's RecordRealm ID in Runtime.heap.
	recordID   uint32
	recordDead bool
	// typedLengthFn is the getter of %TypedArray%.prototype.length as the
	// realm made it, whose answer a read of a typed array's length takes
	// from the view (plainLength).
	typedLengthFn Object
	jitRealmFields
	realmLast
}

// realmLast is what lies past a realm's JIT fields, which are empty without the
// JIT and would add padding as the last.
type realmLast struct {
	// primProps remembers where methods of primitives were found on their
	// prototypes; see primData. Being kilobytes long, after what native
	// code reads often.
	primProps [64]primEntry
	// mapWalks is what a loop over a Map, or its iterator, and over a Set
	// need not look up; see mapCursorOf.
	mapWalks [2]mapWalk
	// arrayWalk is where usesIntrinsicArrayIterator found the realm's array
	// iteration last, kept while it holds.
	arrayWalk arrayWalk
	// promiseThenFn, promiseResolveFn and promiseSpecies are
	// Promise.prototype.then, Promise.resolve and the getter of Promise's
	// Symbol.species as the realm made them (plainThen).
	promiseThenFn, promiseResolveFn, promiseSpecies Object
	// strSearchFn is String.prototype.search as the realm made it, and
	// regexpSymSearchProps RegExp.prototype[Symbol.search]; see
	// regexpArgCall.
	strSearchFn          Object
	regexpSymSearchProps []builtinProp
	// realmRootsNew is what finalizing and templateCache were given since the last
	// collection.
	realmRootsNew newRoots
}

// intrinsics holds the built-in prototypes and constructors.
type intrinsics struct {
	object         Object
	function       Object
	array          Object
	str            Object
	number         Object
	boolean        Object
	symbol         Object
	bigint         Object
	err            Object
	date           Object
	regexp         Object
	mapProto       Object
	setProto       Object
	promise        Object
	generator      Object
	asyncGenerator Object
	iterator       Object
	// asyncIterator is %AsyncIteratorPrototype%, which every async iterator
	// inherits from and which exists to carry the one method that makes an
	// async iterator its own iterable.
	asyncIterator Object
	arrayIter     Object
	stringIter    Object
	// mapIter and setIter are the prototypes a Map's and a Set's iterators
	// inherit from, which differ only in the tag they report.
	mapIter Object
	setIter Object
	// regexpStringIter is the prototype matchAll's iterator inherits from.
	regexpStringIter Object
	// regexpCtor is %RegExp%, the fallback when a species lookup finds none.
	regexpCtor Object
	// arrayCtor is %Array%, which a species lookup compares against to decide
	// whether a plain array will do, and arraySpecies its Symbol.species
	// getter as it was made (plainSpecies).
	arrayCtor    Object
	arraySpecies Object

	// nativeErrors are the prototypes of TypeError, RangeError and friends,
	// indexed by errorKind.
	nativeErrors [errorKindCount]Object
	// errorCtors are the corresponding constructors.
	errorCtors [errorKindCount]Object
	// sharedArrayBuffer is SharedArrayBuffer.prototype, which a buffer over
	// memory another runtime shared is made with.
	sharedArrayBuffer Object
	// callSite is the prototype of the objects Error.prepareStackTrace is
	// given the frames of a stack trace as.
	callSite Object
	// hostIter is the prototype of the iterators a host's sequences are
	// handed to script as, made when one first is; see NewHostIterator.
	hostIter Object
}

// wellKnownSymbols are the symbols the language itself uses.
type wellKnownSymbols struct {
	iterator           Symbol
	asyncIterator      Symbol
	hasInstance        Symbol
	toPrimitive        Symbol
	toStringTag        Symbol
	species            Symbol
	isConcatSpreadable Symbol
	unscopables        Symbol
	match              Symbol
	matchAll           Symbol
	replace            Symbol
	search             Symbol
	split              Symbol
	dispose            Symbol
	asyncDispose       Symbol
}

// closureCode is the part of a closure its template's closures share.
type closureCode struct {
	// names maps the template's name table to atoms, resolved once so that
	// property access needs no interning. It, consts and ic are made as the
	// function first runs in the runtime, before reg is set (regExtend), and
	// are nil until then; a program's own code has them before (prepareIn).
	names []Atom
	// consts caches the materialized constant pool for the same reason.
	consts []Value
	// ic is the caches of the template's property reads, shared by every
	// closure made from it in the runtime; see propCache.
	ic []propCache
	// genLoops says a loop has stepped a generator of the template made
	// with no room for its cursor, which those made after have (genAlloc).
	genLoops bool
	// pureMiss counts the calls pureCall gave up on, for a body LeafPure
	// marks: past pureMissLimit it is not tried. It is the template's, so
	// that a function made anew at each call of its maker -- a callback,
	// as Typescript's binder passes one to each table's map -- stops trying
	// as one made once does; counted per closure, it was tried, and given
	// up on, at every call of every closure, each then made with a frame.
	pureMiss uint8
	// freshProtos says a closure of the template has constructed an object
	// on a prototype no object had: a second that does is a class a
	// factory makes for each call, and its objects keep their prototype in
	// their table (ctorRoot, newOrdinary). sharedProtos says one has
	// constructed a second object on such a prototype: its classes are
	// kept, and freshProtos is not set again.
	freshProtos, sharedProtos bool
	// jitEnters says the template's function has native code a call
	// enters (the JIT's jitReg), or a compile in the background that its
	// next call installs: rhCallW's hit and regEnterW, and the native call
	// handler's, which leaves such a call to rhCallW, go to the JIT
	// (jitRegEnter). Never set in a build without the JIT.
	jitEnters bool
	// regCallsHeld says regCalls holds what a call made in the running
	// turn filled, and the template is on the list of those whose caches
	// the turn's end lets go (regCallsHold, releaseRegCalls).
	regCallsHeld bool
	// asmTried says the template's typed code has been linked, or tried
	// (regTypedOf): only its first closure's link is tried. In the
	// padding after jitEnters.
	asmTried bool
	// regCallsYoung says the template is on the list of those whose call
	// caches were filled since the last collection (youngCaches's calls).
	// It implies regCallsHeld, so that a fill asks for it alone. In the
	// padding after asmTried.
	regCallsYoung bool
	// arrays are this template's empty array literals' sites, in this
	// realm, by the register compiler's count of them (regNewArrayE); nil
	// where one has not run. A pointer, and regTyped beside it, where the
	// slice had been, so that closureCode stays its size and every field
	// after them where it was.
	arrays *[]*arrayRoom
	// regTyped is the template's typed register code, where its function
	// has some and the runtime runs no JIT: what a call site of typed code
	// enters, and a crossing from ordinary code (regCallCross). reg stays
	// the ordinary code, which every other entry runs.
	regTyped *regCode
	// jitInKnown says Go has learned the template's function as its
	// native callers' callee (jitRegNativeCalleeN) -- what it compiles it
	// for them on is settled, or nothing is to be -- so that the
	// optimizing tier's code may call it by the handlers (jitIn), which
	// leave its calls to Go until then. In the padding before reg.
	jitInKnown bool
	// regTaken says a look for functions that no longer run took reg back,
	// which the function had and its next call finds again (idleLook).
	regTaken bool
	// constAt is, for a template of a function's constants, its index
	// among them, 65,535 for one past it; made is how many closures of the
	// template have been made, 2 for more than one (closureMade). In the
	// padding before reg.
	constAt uint16
	made    atomic.Uint32
	// reg is the template's register code, once a call has found it has
	// some, for the register interpreter's calls (see reg_call.go).
	reg *regCode
	// regCalls are the register code's call caches (rhCallW), made at its
	// first call.
	regCalls []regCallCache
	// regEpochs is the global epoch each global site of the register code
	// was filled at, plus one (regNoteGlobal), made at its first fill;
	// negated at an assignment's to a constant binding (globalCells), which
	// the handlers compare the value with and write nothing.
	regEpochs []uint64
	// fwd is a forwarder's caches of its method's read by the receiver's
	// shape (fwdCache), nil until its site gives up. Last, so that no
	// field before it moves.
	fwd *[fwdWays]propCache
	// regSeen is what regCalls held as a turn's end let it go, each callee
	// held weakly (regCallSeen), until regCallsRestored makes the entries
	// again from it; nil when there is none. A typed function's twin keeps
	// none: its caches are its closure's, whose template keeps the record
	// for both (regSeenOf, callsSeen).
	regSeen *[]regCallSeen
	// name is the template's name as its closures take it: its string
	// value, once a read of one's name has made it (nameValue). Beside
	// regSeen, a pointer, in what its slice had been, so that every field
	// after them is where it was.
	name funcName
	// ctorInit is, for a template whose register code has an initializer's
	// plan (regCode's initPlan), the layouts its last validated stores
	// went from and to (initCache), which the native initializer makes
	// them by without checking each; nil for any other. Last, so that no
	// field before it moves.
	ctorInit *initCache
	// Engine heap record metadata.
	recordID     uint32
	codeRecordID uint32
	recordRT     *Runtime
	recordDead   bool
	// someFn is a function of the template that lives, for the JIT, which asks
	// what a function's captured bindings hold (someCaptures), or 0: the one
	// that asked last to be compiled, or else the last that Go made with its
	// bindings. someFnListed says the next minor collection looks whether it
	// died (sweepSomeFns). sharedFn is what the functions share.
	someFnListed bool
	// ctorSpare is the most properties, up to spareRoom, that the objects of
	// the template's closures were found to have past what the constructor's
	// body and those of the classes it extends name, and ctorSeen how many
	// times they were looked at, up to slackTracking: the room the JIT gives
	// the first objects of the next closure (jitCodeRoom). In the
	// padding before someFn.
	ctorSpare, ctorSeen uint8
	someFn              Object
	sharedFn            *sharedFunc
	// jitCodeFields is what the JIT keeps for the template's closures
	// alike: the hint of the code their function has. Second to last, so
	// that every field before it, which the calls read, is where it is in
	// a build without the JIT, and the last field keeps the struct from a
	// zero-sized end's padding there (TestJITFieldLayout).
	jitCodeFields
	// env is the environment an unqualified name resolves against, bound
	// as the template is made and shared by every closure made from it and
	// its nested templates. It is nil for a script, whose names resolve
	// on the global object, and the module environment for module code --
	// which inherits from the global object, so the prototype chain
	// performs the scope lookup.
	env Object
}

// closure is a function template paired with the upvalues it captured.
type closure struct {
	fn *bytecode.Function
	// upvalues are the captured bindings, shared with the frames that own them
	// until those frames return, of a closure that is one function's and linked
	// to its typed code (takeCaptures), and of its twin. Any other has none:
	// the function has them (captures).
	upvalues []upvalue
	// closureCode is what every closure made from the template shares, held
	// once: each had kept its own copy of the three slices, 72 bytes of a
	// closure that DeltaBlue and Havlak make one of for each forEach.
	*closureCode
	// realm is the realm the closure belongs to. It is the closure's own,
	// not its template's, so that a call's realm check is one load.
	realm *Realm
}

// upvalue is a 32-bit compressed engine-heap reference to a 16-byte KindCell
// object inside Runtime.heap (docs/engine-heap-design.md, "Objects, arrays,
// functions and cells").
// While open, its Aux32 names a slot in Runtime.heapStack; when closed, its
// value is copied into CellHeader.Value and Aux32 points to cell+8.
type upvalue uint32

// frame is one activation record.
type frame struct {
	// The fields every call sets come first, and then the ones almost no
	// call has, which a call reads and leaves alone: a frame is five cache
	// lines, and a call touches the fewest of them it can.

	cl *closure
	// locals is a window into the runtime's shared local storage.
	locals []Value
	// base is the operand stack offset at which this frame's stack begins.
	base int
	pc   uint32
	// regKind says where a register frame keeps what the heap frame's this
	// and newTarget would (regFrameThis). It is a closure's frame's: what
	// makes one writes it, 0 where this and newTarget are the frame's own.
	// A built-in's frame, with no closure, has none, and what makes one
	// leaves here what the frame before it at its depth had, as an ended
	// frame may keep any: whatever reads it asks for the closure first --
	// or reads it of a frame the native handlers entered, a closure's always,
	// whose kind their call wrote and whose closure Go is to write
	// (nativeMake). locals, base, pc, thisRef, evalVars and withScopes go by
	// the same rule. The collector reads this and newTarget by the kind too
	// (wrote): what a maker does not write, it does not read.
	regKind uint8
	// paramsOnly runs the frame's parameter prologue and stops there, which is
	// how a generator binds its parameters when it is called rather than on
	// its first resumption.
	paramsOnly bool

	this      Value
	newTarget Value
	// callee is the function object being executed, which a named function
	// expression refers to by its own name.
	callee Object
	// args is the argument list as passed, which `arguments` and the rest
	// parameter both read.
	args []Value

	// openUpvalues lists the upvalues that point into this frame's locals and
	// must be closed when it returns.
	openUpvalues []upvalue

	// handlers is the exception handler stack for this frame.
	handlers []handler

	// thisRef is a derived constructor's `this`, which is a binding rather than
	// a value: it is unbound until super() runs, and reading it before then is
	// a ReferenceError -- which is what stops a subclass from touching an
	// object the base class has not finished building. It is shared with every
	// arrow created inside the constructor, so that binding it is visible
	// through them too. Nil for everything else, which is the common case.
	thisRef *thisBinding

	// evalVars holds the bindings a direct eval declared in this frame, which
	// have no slot because nothing in the source named them. It is nil for
	// almost every frame: only a sloppy function containing a direct eval gets
	// one, and one created in an enclosing function is its prototype, so a
	// single lookup finds whichever declared the name.
	evalVars Object

	// withScopes are the objects of the `with` statements this frame is inside,
	// outermost first. Nil for almost every frame: `with` is forbidden in
	// strict mode, so nothing modern has one.
	withScopes []Object

	// native names the Go function for a frame that is executing native code,
	// so that stack traces can show it.
	native string

	// savedSP records the operand stack depth at a suspension, so that a
	// generator saves exactly the live portion of its stack.
	savedSP int

	// scope is the first with object of a frame that does not suspend,
	// which withScopes is a slice over until a closure or a direct eval
	// captures the chain (captureScopes) or the last pop drops it. A frame
	// that returned inside a with keeps it, as it keeps its receiver, until
	// a push at its depth writes it again or the frames that returned are
	// let go of (clearReturnedFrames): nothing reads it but through
	// withScopes.
	scope [1]Object
}

// wrote reports whether f's this and new.target are f's, for what reads
// every frame, the collector and the memory meter: a register frame's kind
// (regKind) says which of them its maker wrote. The others are what the frame
// before f at its depth had, and refer to nothing that is held. The this of a
// frame whose window has it is f's too where it is a binding's.
func (f *frame) wrote() (this, newTarget bool) {
	if f.cl == nil {
		return true, true
	}
	switch f.regKind {
	case 0, regFrameAwaitJob, regFrameGenStep:
		return true, true
	}
	return f.thisRef != nil, f.regKind != regFrameCall
}

// handler is a registered catch or finally target.
type handler struct {
	pc uint32
	// stackDepth is the operand stack depth to restore before jumping, since an
	// exception can be thrown with a partly-built expression on the stack.
	//
	// It is counted from the frame's base rather than from the bottom of the
	// stack, because a generator's frame is rebuilt wherever there is room for
	// it: a handler registered in one resumption is restored in another, at a
	// base that need not be the same.
	stackDepth int
	// isFinally marks a handler that must re-throw after running.
	isFinally bool
}

// errorKind enumerates the standard error constructors.
type errorKind uint8

const (
	errError errorKind = iota
	errEval
	errRange
	errReference
	errSyntax
	errType
	errURI
	errAggregate
	errSuppressed
	errorKindCount
)

var errorKindNames = [errorKindCount]string{
	"Error", "EvalError", "RangeError", "ReferenceError",
	"SyntaxError", "TypeError", "URIError", "AggregateError", "SuppressedError",
}

// Thrown carries a JavaScript exception through Go's error mechanism.
//
// Native code signals a throw by returning an error. Wrapping the thrown value
// rather than formatting it keeps the original object identity, so that a
// script can catch and inspect exactly what it threw even when the throw passed
// through a Go implementation of a built-in.
type Thrown struct {
	Value Value
	rt    *Runtime
	// frames are captured at throw time, because they are gone by the time a
	// handler runs, and made a trace by Stack.
	frames []thrownFrame
	*errorDetails
	// debugSeen marks an exception a debugger has been told of, which it is
	// once however many frames it unwinds.
	debugSeen bool
	// local marks a Thrown the runtime lends (Runtime's caught) to a throw
	// a script handler is certain to take before it reaches Go: it has no
	// frames, and the handler gives it back once its value is in a register.
	local bool
}

// errorDetails lives in the Error object alongside its Thrown. A throw
// of any other value needs only the frames of the throw itself.
type errorDetails struct {
	// trace is an error's own stack: the frames it was made in, until its
	// stack property is first read.
	trace stackTrace
	// cause is the Go error an error object was made from, by ThrowError.
	cause error
}

// Cause is the Go error the thrown error object was made from, when a Go
// function's error was thrown as it; nil for anything else. The object keeps
// it however often the script catches and rethrows it.
func (t *Thrown) Cause() error {
	if t.errorDetails == nil {
		return nil
	}
	return t.cause
}

// thrownFrame is a frame a value was thrown in: its code and the
// instruction it was at, or the name of a function implemented in Go.
type thrownFrame struct {
	_      [0]func()
	fn     *bytecode.Function
	native string
	pc     uint32
}

// Stack is the JavaScript stack trace at the point of the throw, innermost
// first. Its lines and columns are found when it is asked for, not when the
// value is thrown: most throws are caught, and finding a position reads the
// function's table of them, which was most of the cost of a throw of
// anything but an error object.
func (t *Thrown) Stack() []StackEntry {
	if len(t.frames) == 0 {
		return nil
	}
	out := make([]StackEntry, len(t.frames))
	for i, fr := range t.frames {
		if fr.fn == nil {
			out[i] = StackEntry{Function: fr.native, Source: "native"}
			continue
		}
		line, col := fr.fn.PositionAt(fr.pc)
		out[i] = StackEntry{Function: fr.fn.Name, Source: fr.fn.Source, Line: line, Column: col}
	}
	return out
}

// StackEntry is one line of a JavaScript stack trace.
type StackEntry struct {
	Function string
	Source   string
	Line     int32
	Column   int32
}

func (t *Thrown) Error() string {
	if t.rt == nil || t.rt.heapClosed {
		return "Uncaught " + t.Value.Kind().String()
	}
	// Formatting must not call back into the interpreter, because an error may
	// be reported while the runtime is in an inconsistent state. Only the
	// already-materialized message is used.
	if t.Value.IsObject() {
		o := t.Value.Object()
		if p := t.rt.objGetOwn(o, atomMessage); p.ok() && !p.isAccessor() && p.value().IsString() {
			name := "Error"
			if np := t.rt.objGetOwn(o, atomName); np.ok() && !np.isAccessor() && np.value().IsString() {
				name = t.rt.strGo(np.value().String())
			} else if pr := t.rt.objProto(o); pr != 0 {
				if np := t.rt.objGetOwn(pr, atomName); np.ok() && !np.isAccessor() && np.value().IsString() {
					name = t.rt.strGo(np.value().String())
				}
			}
			return name + ": " + t.rt.strGo(p.value().String())
		}
	}
	if t.Value.IsString() {
		return "Uncaught " + t.rt.strGo(t.Value.String())
	}
	return "Uncaught " + t.Value.Kind().String()
}

// ---------------------------------------------------------------------------
// Throwing
// ---------------------------------------------------------------------------

// throw builds a Thrown for an already-constructed value.
func (r *Runtime) throw(v Value) error {
	// An error object already carries the trace, written into its stack
	// property where it was built, so snapshotting the frames again would be
	// the same walk twice -- and most throws are caught by the script, which
	// never looks at either.
	if v.IsObject() && r.objClass(v.Object()) == ClassError {
		if t, ok := r.objData(v.Object()).(*Thrown); ok {
			t.Value = v
			t.rt = r
			t.frames = t.frames[:0]
			return t
		}
		return &Thrown{Value: v, rt: r}
	}
	// Keep a shallow snapshot in the same allocation as the exception.
	// Both must survive a caller retaining the error across later throws.
	var t *Thrown
	var frames []thrownFrame
	switch r.frameDepth {
	case 1:
		x := new(struct {
			Thrown
			stack [1]thrownFrame
		})
		t, frames = &x.Thrown, x.stack[:0]
	case 2:
		x := new(struct {
			Thrown
			stack [2]thrownFrame
		})
		t, frames = &x.Thrown, x.stack[:0]
	case 3:
		x := new(struct {
			Thrown
			stack [3]thrownFrame
		})
		t, frames = &x.Thrown, x.stack[:0]
	case 4:
		x := new(struct {
			Thrown
			stack [4]thrownFrame
		})
		t, frames = &x.Thrown, x.stack[:0]
	default:
		return &Thrown{Value: v, rt: r, frames: r.captureFrames()}
	}
	t.Value = v
	t.rt = r
	t.frames = r.appendFrames(frames)
	return t
}

// throwError constructs and throws one of the standard error types, its
// message format with args applied as by fmt.Sprintf, which go vet checks its
// callers against. A format without a verb is the message as it stands, and
// is not parsed.
func (r *Runtime) throwError(kind errorKind, format string, args ...any) error {
	msg := format
	if len(args) > 0 || strings.IndexByte(format, '%') >= 0 {
		msg = fmt.Sprintf(format, args...)
	}
	o := r.newError(kind, msg)
	if kind == errRange && msg == msgStackOverflow {
		// The stack's exhaustion carries a mark a host tells it by, which
		// no error script makes has.
		HostSetSlot(r, o, HostStackOverflow{})
	}
	return r.throw(Obj(o))
}

// msgStackOverflow is the message of the RangeError the runtime throws when
// a call would exhaust the stack.
const msgStackOverflow = "maximum call stack size exceeded"

func (r *Runtime) throwTypeError(format string, args ...any) error {
	return r.throwError(errType, format, args...)
}

func (r *Runtime) throwRangeError(format string, args ...any) error {
	return r.throwError(errRange, format, args...)
}

func (r *Runtime) throwReferenceError(format string, args ...any) error {
	return r.throwError(errReference, format, args...)
}

func (r *Runtime) throwSyntaxError(format string, args ...any) error {
	return r.throwError(errSyntax, format, args...)
}

func (r *Runtime) throwEvalError(format string, args ...any) error {
	return r.throwError(errEval, format, args...)
}

func (r *Runtime) throwURIError(format string, args ...any) error {
	return r.throwError(errURI, format, args...)
}

// newError builds an error object of the given kind.
func (r *Runtime) newError(kind errorKind, msg string) Object {
	r.EnterNoGC()
	defer r.LeaveNoGC()
	// Room for the message, a cause and, under WithNodeQuirks, the own stack: an
	// error is built all at once, so the table is made with it rather than
	// grown twice on the way. The frames are captured now, because they are
	// unwound by the time anything reads the stack.
	o := r.newErrorObject(r.proto.nativeErrors[kind])
	r.attachStack(o, r.captureTrace(0, false))
	r.objSetOwnRaw(o, atomMessage, Str(r.newString(msg)), propWritable|propConfigurable)
	return o
}

// captureStack snapshots the current call stack.
func (r *Runtime) captureStack() []StackEntry {
	return (&Thrown{frames: r.captureFrames()}).Stack()
}

// captureFrames records each frame of the call stack, innermost first, for
// Thrown.Stack.
func (r *Runtime) captureFrames() []thrownFrame {
	if r.frameDepth == 0 {
		return nil
	}
	return r.appendFrames(make([]thrownFrame, 0, r.frameDepth))
}

// appendFrames appends the frames of the stack, innermost first, to out,
// as captureFrames takes them, for a throw that has room for them.
func (r *Runtime) appendFrames(out []thrownFrame) []thrownFrame {
	for i := r.frameDepth - 1; i >= 0; i-- {
		f := r.frameAt(i)
		if f.native != "" {
			out = append(out, thrownFrame{native: f.native})
			continue
		}
		if f.cl == nil {
			continue
		}
		// The saved pc is past the instruction the frame is at.
		out = append(out, thrownFrame{fn: f.cl.fn, pc: r.framePC(f, i)})
	}
	return out
}

func itoa32(v int32) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [12]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// ---------------------------------------------------------------------------
// Resource limits
// ---------------------------------------------------------------------------

// checkInterrupt reports whether the host has cancelled execution.
//
// The context is consulted only every interruptCheckInterval instructions,
// because reading a context's Done channel on every instruction would dominate
// the interpreter loop.
const interruptCheckInterval = 4096

// backEdgeCheckInterval is how many backward jumps the interpreter makes
// between checks, fewer than interruptCheckInterval counts of other work
// since each is at least a loop's worth of instructions.
const backEdgeCheckInterval = 1024

func (r *Runtime) checkInterrupt() error {
	if r.stopped != nil {
		return r.stopped
	}
	r.interruptCounter--
	if r.interruptCounter > 0 {
		return nil
	}
	return r.checkInterruptNow()
}

// stop records that the host has stopped the script -- a cancelled context,
// an abort, the memory limit -- and returns why.
//
// An interrupt is not an exception, but much of the engine turns a failure
// into a value: a promise reaction rejects with it, an iterator being closed
// on the way out drops it. So it is remembered, and every check after
// reports it at once, and the job queue stops at the job that met it: a
// script cannot catch it and carry on. The host's next call starts afresh.
// The interrupt counter is spent with it, and stays spent while the stop
// lasts (checkInterruptNow), so that a tick, which asks only the counter,
// reports it at its next turn as well: a call made again with a frame after
// a path without one met the stop and made nothing (errRegExpLeafAgain)
// stops at its first tick, rather than running on until the counter has
// run down again.
func (r *Runtime) stop(err error) error {
	r.stopped, r.interruptCounter, r.asked, r.edgeStamp = err, 0, false, 0
	return err
}

// regexpLoopStop is where a test's switch (testConfig.regexpStop) has a
// RegExp's global loop of matches, about to begin, find the runtime stopped
// once k of its matches are made, k the switch less one: the interrupt
// counter set so that the loop's tick after the k-th match makes the check,
// which the stop armed here has stop the runtime -- one more where the loop
// ticks before its first match too (tickFirst) -- or, where k is 0, the
// runtime stopped now. The RegExp routines read the
// switch at their entry the same way (regexpgen's emitInterruptSetup).
// Outside a test it does nothing.
func (r *Runtime) regexpLoopStop(tickFirst bool) error {
	if r.test == nil || r.test.regexpStop == 0 {
		return nil
	}
	k := r.test.regexpStop - 1
	if k == 0 {
		return r.stop(context.Canceled)
	}
	if tickFirst {
		k++
	}
	r.interruptCounter, r.test.regexpArmed = k, true
	return nil
}

// EndOwnStop ends the stop of a call the host made from within a run, a
// script's or the queue's, under a context of its own, which has ended: the
// call stops alone, and the run it was made from carries on, as the caller
// of node:vm's run that timed out does. The run's own context is in force
// again. A stop that is the run's stands: the memory limit, and, whichever
// came first, the run's context or the host's abort, whose error it then is.
// It reports whether the stop is one of these two.
func (r *Runtime) EndOwnStop() (runs bool) {
	if r.stopped == nil || errors.Is(r.stopped, ErrMemoryLimit) {
		return false
	}
	r.stopped = nil
	if err := r.aborted(); err != nil {
		r.stop(err)
		return true
	}
	return false
}

// Stopped is what has stopped the runtime, if anything has (stop), and
// SetStopped puts back what it was before the host asked for something that
// stops nothing where no script runs (ReserveMemory).
func (r *Runtime) Stopped() error       { return r.stopped }
func (r *Runtime) SetStopped(was error) { r.stopped = was }

// Draining reports whether the queue is being run: a call the host makes now
// is made by a job, a posted function or a handler, and is part of that run.
func (r *Runtime) Draining() bool { return r.draining > 0 }

// Running reports whether script is running: a call the host makes now is
// made from inside it, by a host function the script called. Loading modules
// is running too, while the host's loader or a synthetic module's evaluate
// is called: closing the runtime from there halts the load, as closing it
// from a Go function halts the script.
func (r *Runtime) Running() bool { return r.frameDepth > 0 || r.hostCalls > 0 }

// RunsNativeHandlers reports whether r runs register frames by the native
// handlers rather than the Go handler table: the build's default
// (QJS_NONATIVE, the verifier's build), or what a test chose.
func (r *Runtime) RunsNativeHandlers() bool { return r.runNative }

// hostCall calls fn, a host's callback made while the runtime loads modules,
// with the runtime counted as running meanwhile: a Close from fn halts what
// called it -- which looks at r.stopped when fn returns -- rather than freeing
// the stack it is still using.
func (r *Runtime) hostCall(fn func()) {
	r.hostCalls++
	defer func() {
		r.hostCalls--
		// A panic of the callback's unwinds what called it (Unwound).
		if p := recover(); p != nil {
			r.unwoundBy(p)
			panic(p)
		}
	}()
	depth := r.frameDepth
	fn()
	r.unwoundCheck(depth)
}

// Interrupted is why the host has stopped the runtime -- its context ended,
// or its abort -- or nil when it has not.
func (r *Runtime) Interrupted() error { return r.aborted() }

// Close lets go of what the runtime has left with other agents: its waiters
// in Atomics.waitAsync. It is safe to call from any goroutine.
func (r *Runtime) Close() {
	r.asyncWaits.close()
	if r.debug != nil {
		r.debug.close()
	}
}

// stackWritten raises the stack's high water past end, the end of what
// was written past the stack's top that no frame's entry raised it past:
// every slot past it is clear (endTurn, ReleaseClosed), which only holds
// where what writes there raises it first.
func (r *Runtime) stackWritten(end int) {
	if end > r.stackHigh || uint32(end) > r.heapStack.HighSeen {
		r.raiseStackHigh(end)
	}
}

//go:noinline
func (r *Runtime) raiseStackHigh(end int) {
	if end > r.stackHigh {
		r.stackHigh = min(end, len(r.stack))
	}
	if r.heapStack != nil {
		_ = r.heapStack.RaiseHighWater(uint32(min(end, len(r.stack))))
	}
}

// stackTopBack puts the stack's top back at top, the end of a frame that
// goes on below what ran meanwhile, the high water raised past it: what ran
// may have had the top lower -- a stretch of native code, or an inlined
// level's frame of the interpreter's, laid inside the frame's own slots
// (jitRegStretchBegin, jitRegInlined) -- and the collector's sweep, at a
// back edge there, lowered the high water to it (sweepStaleSlots). The
// frame's slots past the high water, which its code writes as it goes on,
// had been left there past the turn's end.
func (r *Runtime) stackTopBack(top int) {
	r.stackTop = top
	r.stackWritten(top)
}

// regEnterRefused is regEnterScoped's error where it refuses the frame
// regRunFD has written the window of -- past the stack's room or the
// frames' depth (err nil, the RangeError), or an interrupt due or the
// runtime stopped (err) -- the callee, its this and argc arguments at base,
// the stack's top: the high water raised past them, as the entry would
// have raised it past the frame. super() at the depth limit, and a script
// whose runtime was stopped before it ran, had left them past it.
//
//go:noinline
func (r *Runtime) regEnterRefused(base, argc int, err error) error {
	r.stackWritten(base + 2 + argc)
	if err == nil {
		err = r.throwRangeError("maximum call stack size exceeded")
	}
	return err
}

// ReleaseClosed lets go of what a closed runtime still holds: its engine
// heap, with its stack, and what the JIT keeps for it.
//
// It is called on the runtime's own goroutine, as everything but Close is,
// and does nothing while a script is running -- one closing its own runtime
// from a Go function it called, which runs on to its next interrupt check
// and must find its stack and its heap as they were; its caller calls this
// again once it has stopped. The stack is cleared below its high water
// (stackHigh), past which it holds nothing: what writes past the stack's top
// raises stackHigh past what it writes, which the collector's walk of the
// stack relies on too. A script that runs after this, from a function the
// host kept, finds no room on the stack and throws a RangeError.
//
// A runtime whose script a panic or its goroutine's exit unwound (Unwound)
// counts as running for good, its frames left; once the call that ran it
// has ended, nothing of them runs, and they are let go of (releaseLeft).
// Called before that, by a Go function's deferred Close under the call,
// or while an entry of the host's waits (EnterEntry), it does its work as
// that call ends (hostLeave, EntryGuard's exit).
func (r *Runtime) ReleaseClosed() {
	if r.entryDepth > 0 {
		r.atEnd |= dueRelease
		return
	}
	r.takeToClose()
	defer r.giveUp()
	r.releaseClosed()
}

// releaseClosed is ReleaseClosed for who has the runtime (take), as its last
// entry ends or none is under way.
func (r *Runtime) releaseClosed() {
	if !r.left && (r.frameDepth > 0 || r.hostCalls > 0) {
		r.atEnd |= dueRelease
		return
	}
	r.atEnd = 0
	r.keepThrown()
	r.dropHolds()
	if r.left {
		r.releaseLeft()
	}
	r.releaseJIT()
	clear(r.waitAsyncPromises)
	r.waitAsyncPromises, r.waitAsyncFree = nil, nil
	r.objFinalizers, r.objFinalizersSeen, r.registered = nil, 0, nil
	r.shapeTable, r.templateTable, r.realmTable, r.moduleTable, r.codeTable = nil, nil, nil, nil, nil
	if r.stack != nil {
		clear(r.stack[:max(r.stackHigh, r.stackTop)])
		if r.test != nil && r.test.released != nil {
			r.test.released(r.stack)
		}
		r.stackTop, r.stackHigh = 0, 0
		r.forgetStates()
		r.regFree, r.regFreeTyped, r.cbFree, r.nativeCtxs = nil, nil, nil, nil
	}
	r.closeHeap()
}

// Stop is stop, for a host function that reports its context cancelled.
func (r *Runtime) Stop(err error) error { return r.stop(err) }

// Halt stops the script running now with err, which nothing catches, at its
// next call or backward jump: the checks that poll for an interrupt are made
// due at once, so that the script runs no further than the straight-line code
// it is in. It is how closing a runtime from inside the script it runs ends
// that script, which would otherwise run on -- for ever, if it loops.
func (r *Runtime) Halt(err error) {
	r.stop(err)
	r.setBackEdges(0)
}

// setBackEdges sets the back-edge budget to n for a reason other than a
// back edge -- a check's new budget, or the next check made due at once --
// which the clock (edgeClock) does not count. Native code does the same
// where it cuts the budget: the handlers (nativegen's feedbackEdgeAMD64 and
// blDueAMD64) and the baseline tier's code (package baseline's laySpent,
// nativeBLCompare), and where a loop of its own gives itself a budget more
// (mir's edgeSpare). Only a host's stop from another goroutine writes the
// budget alone (OffsetBackEdges), as it ends the script. Every other write
// is a back edge's or puts back what the native code that had the budget
// in a register left of it (TestBackEdgesKeepClock).
func (r *Runtime) setBackEdges(n int) {
	if verifyWindows && r.codeBudget {
		panic("vm: the budget of back edges is set while baseline code has it (budgetTaken)")
	}
	r.edgeCredit += n - r.backEdges
	r.backEdges, r.edgesHeld, r.edgeStamp = n, 0, 0
}

// edgeClock falls by one at each back edge the runtime runs -- the
// interpreter's, the baseline tier's and optimized code's alike -- and at
// each poll optimized code makes at a function's start or in a call in tail
// position, which count the budget as a back edge does. A loop optimized
// code tests at its end takes one back edge fewer than it makes turns. The
// work of native code is how far the clock fell between two of its
// crossings with Go, so that each edge is credited once to each stretch it
// lies in and to no other, however the code that ran it was called
// (jitRegStretchWork, jitRegCalleeProfit, jitRegRunGoProfit;
// TestEdgeClockFallsByEdgesRun).
func (r *Runtime) edgeClock() int { return r.backEdges - r.edgeCredit }

// ClearStop forgets an interrupt the host's last call ended with, as its
// next call begins, and drops the jobs the stopped script left queued: they
// were its own, and running them now would be running it on. Called from
// within a script -- a host function calling back in -- or while the queue is
// being run -- a job of the host's making its second call -- it does nothing:
// what the call is part of is still stopped.
func (r *Runtime) ClearStop() {
	if r.stopped != nil {
		r.forgetStop()
	}
}

// forgetStop is ClearStop's work, where there is a stop to forget.
func (r *Runtime) forgetStop() {
	if r.frameDepth != 0 || r.draining != 0 {
		return
	}
	spent := errors.Is(r.stopped, ErrMemoryLimit)
	r.stopped = nil
	r.dropJobs()
	// Its turn is over too: what its frames left past the stack's top
	// and in the frames they returned from goes (endTurn). Left, its
	// registers outlived it, held for the collector and counted by the
	// next call's memory limit wherever that call's frames covered the
	// slots without writing them -- a frame stopped at the limit had
	// the next call, which allocated almost nothing, stopped there as
	// well.
	r.endTurn()
	if spent {
		// What filled the memory is collected before the next call has a
		// frame: a collection below one reads the goroutine's stack, any
		// word of which, what an earlier call left there above all, may
		// look like a reference into what the script built, and one is
		// enough to keep a list as long as the memory was, and to stop the
		// next call as well.
		r.GC()
	}
}

// checkInterruptPoll is checkInterruptNow at a back edge's check, which
// leaves the calls' counter as it is: a loop's checks,
// the interpreter's and native code's polls, rearming it every thousand
// back edges, had it run out only where calls outnumbered back edges four
// to one -- AWFY's Towers, whose interpreted callers called compiled code
// that polls, took a sample of them a second.
func (r *Runtime) checkInterruptPoll() error {
	n := max(r.interruptCounter, r.callsHeld)
	err := r.checkInterruptNow()
	if n > 0 {
		r.fillCalls(n)
	}
	return err
}

// checkInterruptWithin is checkInterruptNow at a poll of a built-in's own
// work, which runs no script: no place for the JIT's break stress. It is not
// inlined, so that its callers (tick, countWalk) stay cheap enough to be.
//
// While the heap wants a collection every count comes here and none can make
// it. The checks are made as often as at other times all the same, by what the
// fill held back (fillCalls): a join of a million numbers had taken a tenth more
// with one for each. A host's stop from another goroutine, which ends both
// counters (OffsetBackEdges), is met at once.
//
//go:noinline
func (r *Runtime) checkInterruptWithin() error {
	if n := 1 - r.interruptCounter; r.callsHeld > n && r.backEdges > 0 && r.stopped == nil {
		r.callsHeld -= n
		r.interruptCounter = 1
		return nil
	}
	if jitBuilt {
		r.jitBreakHold(true)
	}
	if r.backEdges <= 0 && r.callsHeld != 0 {
		// Spent, or a host's stop: the checks answer for either, and the
		// counts after them are to find it filled, or every one checks.
		r.fillEdges(backEdgeCheckInterval)
	}
	polls := r.askedPolls
	err := r.checkInterruptInside()
	r.askedPolls = polls
	if jitBuilt {
		r.jitBreakHold(false)
	}
	return err
}

// checkInterruptInside is checkInterruptNow in the middle of a built-in's own work,
// whose values may be in Go's hands alone. What a debugger has posted, which may run a
// script and collect, waits there for the next check between two instructions.
func (r *Runtime) checkInterruptInside() error {
	d := r.debug
	if d == nil {
		return r.checkInterruptNow()
	}
	was := d.inside
	d.inside = true
	err := r.checkInterruptNow()
	d.inside = was
	return err
}

// checkDue reports whether a call of c is to be made with a frame because the
// next call counted checks for an interrupt, and makes what collection the heap
// asked for. The evaluators that answer a call without a frame (regLeafRun,
// pureCallAt, leafCall) count nothing, and the call handlers leave every call
// to Go while a check is due: answered without a frame there, each later call
// of a loop went to Go as well, until one with a frame came. Where a frame
// would overflow the stack the call has none all the same: whether a script
// comes to the RangeError is no matter of the counter.
func (r *Runtime) checkDue(c *regCode) bool {
	return r.interruptCounter <= 1 && r.frameDepth < r.maxFrames && r.stackTop+2+int(c.numRegs) <= r.stackMax
}

// checkInterruptNow performs the actual check and rearms the counter.
//
// It is separate from the decrement so that the interpreter can inline the
// counter into its loop and call this only when it expires. The select is what
// makes it unsuitable for inlining.
//
// It is also where the runtime waits while the collector marks
// (Config.GCYieldMode). Native code reaches it at its polls: the interrupt
// budget its handlers and its baseline code spend (R11), a back edge's
// spent budget and the call handlers' budget. The JIT's code reaches the
// same wait where it returns to Go or calls it (jitStubEnter,
// jitHostCall). Some paths reach Go without waiting: nativeDrive's exits
// for an instruction Go runs, the light calls through nativeCallH
// (nativeBLProp, nativeBLCompare, nativeBLBig, the closure, literal and
// built-in calls) and nativeJITCall. Those calls are short and return to
// native code, which reaches a poll within its budget, so a mark phase
// waits at most one budget's work for the runtime. A check there would
// put a branch on nativeDrive's loop, which is layout-locked hot code,
// for no measured gain.
//
// While the heap wants a collection the next count comes here again, until
// one is at a safepoint (fillCalls).
func (r *Runtime) checkInterruptNow() error {
	r.fillCalls(interruptCheckInterval)
	if r.atEnd&dueHeld == 0 && r.heap != nil {
		if n := r.heldMost(); n >= heldLong {
			r.noteHeld(n)
		}
	}
	if jitBuilt {
		// The templates whose baseline budget the handlers spent (blDue),
		// asked for at this poll, as V8's tick enqueues them.
		r.jitBLDrainDue()
		r.jitBreakPolled()
	}
	if r.gcYield.on && r.gcMarking() {
		r.gcYieldNow()
	}
	if r.stopped != nil {
		r.interruptCounter = 0
		return r.stopped
	}
	if t := r.test; t != nil && t.regexpArmed {
		// A test's stop of a RegExp's loop (regexpLoopStop).
		t.regexpArmed = false
		return r.stop(context.Canceled)
	}
	if r.abort != nil {
		select {
		case <-r.abort:
			return r.stop(context.Canceled)
		default:
		}
	}
	if r.ctxDone != nil {
		if err := r.ctxEnded(); err != nil {
			return r.stop(err)
		}
	}
	if r.heap != nil {
		r.heap.Polled()
	}
	if r.debug != nil {
		r.debugInterrupt()
	}
	if r.meter != nil {
		return r.checkMemory()
	}
	return nil
}

// thisBinding is a derived constructor's `this`.
type thisBinding struct {
	value Value
	init  bool
	// arrows says that an arrow made before super() keeps it, listed that
	// unboundThis has it.
	arrows, listed bool
}

// thisValue returns the frame's `this`, or reports that it is not yet bound.
func (f *frame) thisValue() (Value, bool) {
	if f.thisRef != nil {
		return f.thisRef.value, f.thisRef.init
	}
	return f.this, true
}

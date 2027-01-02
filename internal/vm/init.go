package vm

import (
	"context"
	"fmt"
	"math/bits"
	"strconv"
	"time"

	intl "github.com/go-quickjs/go-intl"
	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Config configures a new Runtime.
type Config struct {
	// JIT enables the optional JIT when built with quickjs_jit.
	JIT bool
	// JITMemoryLimit bounds what the JIT holds for the runtime -- its code
	// and all that describes it, what it has learned, the programs it
	// lowered, the contexts its code runs in, not its compiler's working
	// memory -- apart from MemoryLimit, which never counts it. Zero or less
	// selects the default: 64 MiB, or an eighth of MemoryLimit when that is
	// set. What it learns of a function first run while the limit is
	// reached is kept on top of it (regLearnedOf), counted from the
	// function's compile or the cache's next look (regAge), within an epoch
	// (jitEpochTime): what one epoch's running brings up, measured at up to
	// 400 KB.
	JITMemoryLimit int64
	// JITNoBaseline turns the baseline tier off in a runtime with JIT: the
	// optimizing tier compiles alone. The zero value runs both
	// (jit_baseline.go), as WithJITBaseline's default does.
	JITNoBaseline bool
	// MemoryLimit caps the bytes the runtime may account for, or 0 for no
	// limit.
	MemoryLimit int64
	// StackSize is the number of value slots shared by all frames. Zero selects
	// the default.
	StackSize int
	// MaxCallDepth bounds recursion. Zero selects the default.
	MaxCallDepth int
	// Locale is the language a program means when it does not say which.
	// Empty takes the one the machine is set to.
	Locale string
	// NodeQuirks reproduces known observable Node.js divergences from the
	// standards where compatibility is more important than conformance.
	NodeQuirks bool
	// Debug makes the runtime for a debugger, which runs code compiled for
	// one; see debug.go.
	Debug bool
	// RandomSeeded starts Math.random's generator in the state RandomSeed
	// gives (seedRandom), the same in every runtime made with it, rather
	// than in one drawn from the process's source.
	RandomSeeded bool
	RandomSeed   int64
	// GCYieldMode is whether the runtime waits while the collector marks,
	// where the process has one P (writebarrier.go): GCYieldAuto, the
	// default, unless its waits find another goroutine wanting the P;
	// GCYieldOn whatever runs beside it; GCYieldOff never.
	GCYieldMode GCYieldMode
	// HeapHooks optionally overrides OS reservation/commit hooks in internal/heap
	// for testing reservation failure and initErr teardown.
	HeapHooks *heap.ReserveHooks

	// test is what a test makes the runtime with in place of the
	// process's defaults; nil is them.
	test *testConfig
}

// testConfig is what a test makes a runtime with in place of the
// process's defaults, which a process takes from its environment
// (QJS_NONATIVE, QJS_NOTYPED) for every runtime it makes: a test sets them
// for its runtimes alone, so that tests that run each mode run in
// parallel, each runtime as it was made.
type testConfig struct {
	// noCompare keeps the type from being compared, which would have the
	// compiler make it an equality function, laid out among the generics
	// after the native handlers' block, where it moved the string
	// appends (strAppend) 64 bytes.
	noCompare [0]func()
	// native and typed, where set, are whether the runtime runs register
	// frames by the native handlers (regNativeDefault), where the build
	// has them -- in a verifying build too, whose default is the Go
	// table's loop -- and links typed code (regTypedDefault).
	native, typed testSwitch
	// counters, if set, is what the runtime's native code counts its work
	// into (Runtime's nativeCounts).
	counters *nativeCounters
	// marking, if set, is the flag the runtime's native contexts read for
	// the collector's, so that native code stores as it does while the
	// collector marks, or not.
	marking *uint8
	// storeRef, if not 0, is the routine the runtime's native contexts
	// store pointers through while the collector marks, in place of
	// nativeStoreRef: nativeStoreRefClobber.
	storeRef uintptr
	// exits, if set, is the Go functions the runtime's native code's exits
	// call, in place of nativeExitTable.
	exits *[256]regHandler
	// jit is what the runtime's JIT is made with (jitTestConfig).
	jit jitTestConfig
	// regexpStop, where not 0, is one more than the matches after which a
	// RegExp's global loop -- a global match's, replace's or replaceAll's,
	// a split's -- is to find the runtime stopped, by Go's loops and the
	// routines alike (Runtime.regexpLoopStop): at the check the loop's tick
	// after that many matches makes, or, for none, before the first. The
	// runtime has an abort channel, open, so that the loops tick. A test
	// sets it on a runtime it has made, with the JIT's copy (jitTestConfig's
	// rxStop), once the runtime has run what it is not about. regexpArmed
	// is the stop Go's loop has set up, which the check makes
	// (checkInterruptNow).
	regexpStop  int
	regexpArmed bool
	// keepDeleted has the marks of deleted properties stay in their tables
	// (objCompact), to compare with.
	keepDeleted bool
	// compacted counts the tables they were taken out of.
	compacted int
	// gcYieldRead, gcYieldSleep and gcYieldClock, if set, are what
	// Config.GCYieldMode's waits read the collector's cycles and the P's
	// free time by, sleep by and are measured by, in place of gcReader,
	// time.Sleep and spanclock.Now.
	gcYieldRead  func() (cycles uint64, free time.Duration)
	gcYieldSleep func(d time.Duration)
	gcYieldClock func() time.Duration

	// making, if set, is called within New once the realm is made.
	making func()
	// gcYieldShared, if set, is the backoff the runtime shares in place of
	// the process's (gcYieldProcess).
	gcYieldShared *gcYieldShared
	// released, if set, is given the stack ReleaseClosed gives back, as
	// the pool takes it: cleared, before another runtime may take it.
	released func(stack []Value)
	// noStackScan has no collection read the goroutine's stack, as on a
	// build where it cannot (heap.ScansStack).
	noStackScan bool
	// leavesHeld says that the runtime's entries may leave something held, which
	// checkEntryExit does not ask about then.
	leavesHeld bool
	// heapChecks, if set, is the checks of the runtime's heap, in place of
	// the process's (heapChecksDefault).
	heapChecks *heap.Checks
	// heapSteps, if set, says how the heap's major collections mark in steps,
	// in place of the process's heapSteps.
	heapSteps *heap.StepMode
	// goDropped, if set, stands for the pace of Go's collector (heap.Config's
	// GoDropped).
	goDropped func(n uint64)
	// releasing, if set, is called as the runtime releases its JIT, before
	// its compiles in the background are let go.
	releasing func(*Runtime)
	// leaveFailed, if set, is given what the release of the JIT of a
	// runtime a panic unwound itself panicked with, and the stack of it,
	// which the release otherwise passes over (leaveJIT): a fault of the
	// engine's.
	leaveFailed func(p any, stack []byte)
}

// testSwitch is a switch of testConfig: the process's default, or on or
// off.
type testSwitch int8

const (
	switchDefault testSwitch = iota
	switchOn
	switchOff
)

// switchOf is the switch set to on.
func switchOf(on bool) testSwitch {
	if on {
		return switchOn
	}
	return switchOff
}

// or is whether the switch is on, def if it is the default.
func (s testSwitch) or(def bool) bool {
	return s == switchOn || s == switchDefault && def
}

// New creates a Runtime with the standard globals installed. Where the
// system gives its heap no address space, or no memory for the globals, the
// runtime runs nothing and InitErr says why; it holds no mapping then.
func New(cfg Config) *Runtime {
	stackSize := cfg.StackSize
	if stackSize <= 0 {
		stackSize = defaultStackSize
		if heap.StackInGo || bits.UintSize == 32 {
			stackSize = shortStackSize
		}
	}
	maxFrames := cfg.MaxCallDepth
	if maxFrames <= 0 {
		maxFrames = defaultCallDepthLimit
	}
	maxFrames = min(maxFrames, maxGoRecursion)

	r := &Runtime{
		cursorIs: noCursor,
		atoms:    newAtomTable(),
		shapes:   &shapeTree{stats: new(ShapeStats)},
		// The frames are allocated in blocks as the depth grows. None of the
		// blocks ever moves, which is what lets the interpreter hold a *frame
		// across nested calls; what bounds recursion is the depth limit
		// rather than the size of an array.
		frames:           make([][]frame, 0, 8),
		maxFrames:        maxFrames,
		tailLoopDepth:    -1,
		locale:           cfg.Locale,
		nodeQuirks:       cfg.NodeQuirks,
		interruptCounter: interruptCheckInterval,
		symbolRegistry:   make(map[string]Symbol),
		hostJobs:         hostQueue{ready: make(chan struct{}, 1)},
		asyncCtx:         Undefined,
		typedEpoch:       1,
		runNative:        regNativeDefault,
		regTyped:         regTypedDefault,
	}
	if NativeCountExits {
		r.nativeCounts = new(nativeCounters)
	}
	r.noStackScan = noStackScanDefault
	if t := cfg.test; t != nil {
		r.test, r.nativeCounts = t, t.counters
		r.runNative = regNativeBuilt && t.native.or(regNativeDefault)
		r.regTyped = t.typed.or(regTypedDefault)
		r.noStackScan = t.noStackScan || noStackScanDefault
	}
	if regNativeBuilt && !r.runNative {
		r.makeStates(maxFrames)
	}
	if cfg.Debug {
		r.debug = newDebugState()
	}
	r.atoms.rt = r
	checks := heapChecksDefault
	if cfg.test != nil && cfg.test.heapChecks != nil {
		checks = *cfg.test.heapChecks
	}
	steps := heapSteps
	if cfg.test != nil && cfg.test.heapSteps != nil {
		steps = *cfg.test.heapSteps
	}
	r.atoms.keepDead = checks.Stress != 0
	if err := r.initHeap(checks, steps, stackSize, cfg.HeapHooks, jitBuilt && cfg.JIT, cfg.GCYieldMode == GCYieldOff); err != nil {
		r.initErr = &noHeapError{what: "heap", err: err}
		return r
	}
	r.shapes.rt = r
	if r.makeMainRealm(); r.initErr != nil {
		return r
	}
	if cfg.test != nil && cfg.test.making != nil {
		cfg.test.making()
	}
	r.setMemoryLimit(cfg.MemoryLimit)
	r.initJIT(cfg.JIT, cfg.JITMemoryLimit, cfg.JITNoBaseline)
	r.gcYieldInit(cfg.GCYieldMode, cfg.test)
	if cfg.RandomSeeded {
		r.seedRandom(uint64(cfg.RandomSeed))
	}
	if idleEagerDefault {
		r.idle.after, r.idle.eager = idleSoon, true
		r.heap.WantIdle()
	}
	// Package vm's own tests are in the runtime without a call.
	r.idle.shuts = HeapsShut && cfg.test == nil
	r.idle.bubble = gopace.InBubble()
	r.heap.EndMaking()
	r.heap.Left()
	return r
}

// makeMainRealm makes the realm the runtime starts with. A heap that has no
// room for it is given back at once, and what stopped it is initErr; so is
// the heap under any other panic, which goes on: nothing has the runtime
// yet that could close it.
func (r *Runtime) makeMainRealm() {
	made := false
	defer func() {
		if made {
			return
		}
		r.heap.EndCollections() // it was cut short, as by a panic within a call
		r.closeHeap()
		if p := recover(); p == any(ErrMemoryLimit) {
			r.initErr = &noHeapError{what: "globals", err: r.heap.Refusal()}
		} else if p != nil {
			panic(p)
		}
	}()
	r.EnterNoGC()
	r.Realm = newRealm(r)
	r.mainRealm = r.Realm
	r.initWellKnownSymbols()
	r.initRealm()
	r.LeaveNoGC()
	made = true
}

// SetClock installs the source of the current time, which Date and Date.now
// read. A nil clock means the process clock. fn must never run script or use
// the runtime in any other way; the engine does not trust it to keep to that
// (leafOfHost).
func (r *Runtime) SetClock(fn func() time.Time) { r.clock, r.dates = fn, nil }

// SetTimeZone installs the zone local time is expressed in. A nil zone, or
// time.Local, means the host's, as ICU finds it. A zone is go-intl's by the
// location's name, so that its offsets and its names come from the same data
// as Intl's rather than from the host's possibly different zone files; a
// location with a name go-intl does not know is a zone of its offset now.
func (r *Runtime) SetTimeZone(loc *time.Location) {
	r.timeZone, r.dates = timeZoneOf(loc), nil
}

func timeZoneOf(loc *time.Location) *intl.TimeZone {
	if loc == nil || loc == time.Local {
		return nil
	}
	if tz, err := intl.LoadTimeZone(intl.Embedded, loc.String()); err == nil {
		return tz
	}
	_, offset := time.Now().In(loc).Zone()
	sign := '+'
	if offset < 0 {
		sign, offset = '-', -offset
	}
	tz, err := intl.LoadTimeZone(intl.Embedded, fmt.Sprintf("%c%02d:%02d", sign, offset/3600, offset/60%60))
	if err != nil {
		return nil
	}
	return tz
}

// SetLocale installs the language a program means when it does not say which.
// Passing nothing restores the one the machine is set to.
func (r *Runtime) SetLocale(tag string) { r.locale, r.dates, r.intlData = tag, nil, nil }

// Locale is the language this runtime formats in when a program does not say:
// the one the host chose, or the one the machine is set to, as V8 takes it
// from ICU (defaultLocale).
func (r *Runtime) Locale() string {
	if r.locale != "" {
		return r.locale
	}
	return defaultLocale(intl.HostLocale())
}

// defaultLocale is Isolate::DefaultLocale: ICU's default locale, but for
// its fallback en_US_POSIX -- what a "C" or "POSIX" environment, or none,
// gives on Linux and macOS -- which V8 makes "en-US".
func defaultLocale(host intl.Locale) string {
	if s := host.String(); s != "en-US-u-va-posix" {
		return s
	}
	return "en-US"
}

// SetContext installs the context the interpreter checks for cancellation.
//
// Its Done() is asked once, here, and its Err() once after that has closed
// (ctxEnded): a context whose Done() gives another channel later is checked
// on the first, and a context whose Done() is nil, which never ends, is not
// checked at all.
func (r *Runtime) SetContext(ctx context.Context) {
	var done <-chan struct{}
	if ctx != nil {
		done = ctx.Done()
	}
	if r.heap != nil {
		r.heap.LateUntil(r.ctxDone) // that of a call which ends here
	}
	r.ctx, r.ctxDone, r.ctxErr, r.edgeStamp = nil, done, nil, 0
	r.given = givenContext{ctx, done}
	if ctx != nil {
		r.ctx = &r.given
	}
	r.ClearStop()
}

// A givenContext is the host's context with the Done() it gave as it was
// installed. The engine asks for that in the middle of built-ins, where a
// method of the host's, which may call the runtime, must not run.
type givenContext struct {
	context.Context
	done <-chan struct{}
}

func (c *givenContext) Done() <-chan struct{} { return c.done }

// SetAbort makes the runtime stop whatever it is running, from then on, once
// done is closed, as a cancelled context stops what it was given to.
func (r *Runtime) SetAbort(done <-chan struct{}) { r.abort, r.edgeStamp = done, 0 }

// aborted reports whether the host has stopped the runtime, by its context
// or for good.
func (r *Runtime) aborted() error {
	if r.abort != nil {
		select {
		case <-r.abort:
			return context.Canceled
		default:
		}
	}
	return r.ctxEnded()
}

// ctxEnded is the error the host's context ended with, nil while it has
// not: its Err(), asked once its Done() has closed, and kept.
func (r *Runtime) ctxEnded() error {
	if r.ctxDone == nil {
		return nil
	}
	select {
	case <-r.ctxDone:
		if r.ctxErr == nil {
			depth := r.askingHost()
			r.ctxErr = r.given.Context.Err()
			r.hostAnswered(depth)
		}
		return r.ctxErr
	default:
		return nil
	}
}

// askingHost begins what asks a context or an error for something by a method that may be
// the host's own, and may call the runtime: in the middle of a built-in, which expects no
// collection, nor frames that such a call left behind (hostAnswered).
func (r *Runtime) askingHost() (depth int) {
	r.EnterNoGC()
	return r.frameDepth
}

// hostAnswered ends what askingHost began at frame depth depth.
func (r *Runtime) hostAnswered(depth int) {
	r.LeaveNoGC()
	if r.LeftSince(depth) {
		r.unwoundCheck(depth)
	}
}

// errText is err's text. What stopped the script may be an error of the host's, its
// context's.
func (r *Runtime) errText(err error) string {
	depth := r.askingHost()
	text := err.Error()
	r.hostAnswered(depth)
	return text
}

// Context returns the context the running code stops for, or nil for none.
func (r *Runtime) Context() context.Context { return r.given.Context }

// ContextDone is the Done() of the context the running code stops for,
// asked once, where SetContext installed it: nil where there is none, or
// where it never ends.
func (r *Runtime) ContextDone() <-chan struct{} { return r.ctxDone }

// Global returns the global object.
func (r *Runtime) Global() Object { return r.global }

// Atoms exposes the intern table so that the public API can build keys.
func (r *Runtime) Intern(name string) Atom { return r.atoms.hostAtom(name) }

// IndexKey is Intern of the number i, as an index is spelled.
func (r *Runtime) IndexKey(i int) Atom {
	if uint(i) < atomIndexTag {
		return indexAtomOf(uint32(i))
	}
	return r.Intern(strconv.Itoa(i))
}

// AtomName returns the string form of an atom.
func (r *Runtime) AtomName(a Atom) string { return r.atoms.name(a) }

func (r *Runtime) initWellKnownSymbols() {
	mk := func(name string) Symbol {
		return r.newSymbol("Symbol."+name, true)
	}
	r.wellKnown = wellKnownSymbols{
		iterator:           mk("iterator"),
		asyncIterator:      mk("asyncIterator"),
		hasInstance:        mk("hasInstance"),
		toPrimitive:        mk("toPrimitive"),
		toStringTag:        mk("toStringTag"),
		species:            mk("species"),
		isConcatSpreadable: mk("isConcatSpreadable"),
		unscopables:        mk("unscopables"),
		match:              mk("match"),
		matchAll:           mk("matchAll"),
		replace:            mk("replace"),
		search:             mk("search"),
		split:              mk("split"),
		dispose:            mk("dispose"),
		asyncDispose:       mk("asyncDispose"),
	}
	r.hasInstanceAtom = r.atoms.internSymbol(r.wellKnown.hasInstance)
	r.disposeAtom = r.atoms.internSymbol(r.wellKnown.dispose)
}

// initIntrinsics creates the prototype objects.
//
// The order matters: Object.prototype has no prototype of its own and must
// exist first, and Function.prototype must exist before any native function can
// be created.
func (r *Runtime) initIntrinsics() {
	r.proto.object = r.newObj(0, ClassObject)
	// The root of every ordinary chain has the first shape of the runtime's
	// tree, which every object inheriting from it joins.
	r.objSetShape(r.proto.object, newUniqueShape(r.shapes, 0, nil, nil))
	// Every ordinary chain ends here, so giving this object a prototype would
	// put whatever it was given above everything in the realm. It is refused
	// however extensible the object is.
	r.objAddFlags(r.proto.object, objImmutableProto)

	// Function.prototype is itself callable and returns undefined.
	r.proto.function = r.newObj(r.proto.object, ClassFunction)
	r.objSetData(r.proto.function, &funcData{
		realm: r.Realm,
		native: r.watchHeld("", func(*Runtime, Value, []Value) (Value, error) {
			return Undefined, nil
		}),
	})

	// %ThrowTypeError% is the one function both reading and writing a
	// restricted property calls. There is exactly one per realm, it is frozen,
	// and it has no own name -- all of which a script can check.
	r.throwTypeErrorFn = r.newNativeFunc("", 0,
		func(rt *Runtime, this Value, args []Value) (Value, error) {
			return Undefined, rt.throwTypeError(
				"this property may not be read or written")
		})
	r.objSetOwnRaw(r.throwTypeErrorFn, atomLength, Int(0), 0)
	r.objSetOwnRaw(r.throwTypeErrorFn, atomName, Str(r.newString("")), 0)
	if fd := r.objFn(r.throwTypeErrorFn); fd != nil {
		fd.propsMaterialized = true
	}
	r.objClearFlags(r.throwTypeErrorFn, objExtensible)
	r.throwTypeErrorPair = r.newAccessor(r.throwTypeErrorFn, r.throwTypeErrorFn)

	r.proto.array = r.newObj(r.proto.object, ClassArray)
	r.proto.str = r.newObj(r.proto.object, ClassStringWrapper)
	r.setStringWrapper(r.proto.str, r.emptyStr())
	r.proto.number = r.newObj(r.proto.object, ClassNumberWrapper)
	r.objSetData(r.proto.number, float64(0))
	r.proto.boolean = r.newObj(r.proto.object, ClassBooleanWrapper)
	r.objSetData(r.proto.boolean, false)
	r.proto.symbol = r.newObj(r.proto.object, ClassObject)
	r.proto.bigint = r.newObj(r.proto.object, ClassObject)
	r.proto.iterator = r.newObj(r.proto.object, ClassObject)
	r.proto.asyncIterator = r.newObj(r.proto.object, ClassObject)
	r.proto.arrayIter = r.newObj(r.proto.iterator, ClassObject)
	r.proto.mapIter = r.newObj(r.proto.iterator, ClassObject)
	r.proto.setIter = r.newObj(r.proto.iterator, ClassObject)
	r.proto.stringIter = r.newObj(r.proto.iterator, ClassObject)
	r.proto.regexpStringIter = r.newObj(r.proto.iterator, ClassObject)

	// Error.prototype and the native error prototypes chained from it.
	// The prototypes are ordinary objects: an Error is what the constructor
	// makes, and Error.prototype is not one -- Object.prototype.toString on it
	// says so.
	r.proto.err = r.newObj(r.proto.object, ClassObject)
	for k := errorKind(0); k < errorKindCount; k++ {
		if k == errError {
			r.proto.nativeErrors[k] = r.proto.err
			continue
		}
		r.proto.nativeErrors[k] = r.newObj(r.proto.err, ClassObject)
	}
}

// ---------------------------------------------------------------------------
// Helpers for defining built-ins
// ---------------------------------------------------------------------------

// newNativeFunc creates a callable object wrapping a Go function.
func (r *Runtime) newNativeFunc(name string, length int, fn NativeFunc) Object {
	o, fd := r.newGoFuncObject()
	*fd = funcData{native: r.watchHeld(name, fn), name: nameOf(name), length: int32(length), ctorKind: ctorNone, realm: r.Realm}
	return o
}

// newNativeFuncWith creates a callable object wrapping a non-capturing Go
// function with explicit captures, which lie in the function's object
// (docs/engine-heap-design.md, "Func values"). fn reads them by rt.capture(i).
func (r *Runtime) newNativeFuncWith(name string, length int, fn NativeFunc, captures ...Value) Object {
	o, fd := r.newGoFuncObject(captures...)
	*fd = funcData{native: r.watchHeld(name, fn), name: nameOf(name), length: int32(length), ctorKind: ctorNone, realm: r.Realm}
	return o
}

// currentCallee returns the active frame's callee object (used by native
// functions created with newNativeFuncWith to read their capture slots).
func (r *Runtime) currentCallee() Object {
	return r.frameAt(r.frameDepth - 1).callee
}

// newNativeFuncPairWith creates two callable objects of the same explicit
// captures, with non-capturing package functions.
func (r *Runtime) newNativeFuncPairWith(len1, len2 int, fn1, fn2 NativeFunc, captures ...Value) (Object, Object) {
	a, fda := r.newGoFuncObject(captures...)
	*fda = funcData{native: r.watchHeld("", fn1), length: int32(len1), ctorKind: ctorNone, realm: r.Realm}
	b, fdb := r.newGoFuncObject(captures...)
	*fdb = funcData{native: r.watchHeld("", fn2), length: int32(len2), ctorKind: ctorNone, realm: r.Realm}
	return a, b
}

// defBuiltin installs a property of an object the engine builds.
//
// The table is made with room for a few: a prototype is given its methods one
// after another, and growing from nothing costs an allocation per doubling.
func (r *Runtime) defBuiltin(target Object, key Atom, v Value, flags propFlags) {
	if r.building {
		r.objReserveProps(target, 8)
		r.objSetOwnRaw(target, key, v, flags)
		return
	}
	r.EnterNoGC()
	r.objReserveProps(target, 8)
	r.objSetOwnRaw(target, key, v, flags)
	r.LeaveNoGC()
}

// defMethod defines a built-in method, which is writable and configurable but
// not enumerable, as every specification-defined method is.
func (r *Runtime) defMethod(target Object, name string, length int, fn NativeFunc) Object {
	f := r.newNativeFunc(name, length, fn)
	r.defBuiltin(target, r.atoms.intern(name), Obj(f), propWritable|propConfigurable)
	return f
}

// defMethodWith defines a built-in method with explicit capture slots.
func (r *Runtime) defMethodWith(target Object, name string, length int, fn NativeFunc, captures ...Value) Object {
	f := r.newNativeFuncWith(name, length, fn, captures...)
	r.defBuiltin(target, r.atoms.intern(name), Obj(f), propWritable|propConfigurable)
	return f
}

// defSymbolMethod defines a method keyed by a well-known symbol.
func (r *Runtime) defSymbolMethod(target Object, sym Symbol, name string, length int, fn NativeFunc) Object {
	f := r.newNativeFunc(name, length, fn)
	r.defBuiltin(target, r.atoms.internSymbol(sym), Obj(f), propWritable|propConfigurable)
	return f
}

// defValue defines a non-enumerable data property.
func (r *Runtime) defValue(target Object, name string, v Value) {
	r.defBuiltin(target, r.atoms.intern(name), v, propWritable|propConfigurable)
}

// defConst defines a read-only, non-enumerable data property.
func (r *Runtime) defConst(target Object, name string, v Value) {
	r.defBuiltin(target, r.atoms.intern(name), v, 0)
}

// defToStringTag sets Symbol.toStringTag, which is what
// Object.prototype.toString reports for the object.
//
// The key must be the symbol itself; a property literally named
// "[Symbol.toStringTag]" is an ordinary string key that nothing consults.
func (r *Runtime) defToStringTag(target Object, name string) {
	r.defBuiltin(target, r.atoms.internSymbol(r.wellKnown.toStringTag),
		Str(r.newString(name)), propConfigurable)
}

// defGetter defines a non-enumerable accessor with only a getter.
func (r *Runtime) defGetter(target Object, name string, fn NativeFunc) {
	g := r.newNativeFunc("get "+name, 0, fn)
	r.defineAccessor(target, r.atoms.intern(name), g, 0, propConfigurable)
}

// newCtor creates a global constructor function with its prototype link
// established in both directions.
func (r *Runtime) newCtor(name string, length int, proto Object, fn NativeFunc) Object {
	c := r.newMemberCtor(name, length, proto, fn)
	r.defValue(r.global, name, Obj(c))
	return c
}

// newCtorWith creates a global constructor function with explicit capture slots.
func (r *Runtime) newCtorWith(name string, length int, proto Object, fn NativeFunc, captures ...Value) Object {
	c := r.newMemberCtor(name, length, proto, fn, captures...)
	r.defValue(r.global, name, Obj(c))
	return c
}

// newMemberCtor is newCtor for a constructor that is not a global but a
// member of a namespace, as Intl's are, which the caller puts there.
func (r *Runtime) newMemberCtor(name string, length int, proto Object, fn NativeFunc, captures ...Value) Object {
	c, fd := r.newGoFuncObject(captures...)
	*fd = funcData{native: r.watchHeld(name, fn), name: nameOf(name), length: int32(length), ctorKind: ctorBase, realm: r.Realm}
	// Both are about to be given their methods.
	r.objReserveProps(c, 8)
	r.objReserveProps(proto, 8)
	r.objSetOwnRaw(c, atomPrototype, Obj(proto), 0)
	r.registerIntrinsic(name, proto)
	// The keys of both in V8's order (keyorder.go), the prototype's from
	// its constructor on.
	keyOrder[struct{}](r, c, proto, name)
	r.objSetOwnRaw(proto, atomConstructor, Obj(c), propWritable|propConfigurable)
	return c
}

// requireNew reports an error when a constructor that has no call behaviour is
// invoked without new.
//
// Most built-in constructors double as conversion functions -- Number(x),
// String(x), Array(n) -- but the ones that carry internal slots do not: there
// is nothing sensible for Map(x) to return, so it is a mistake rather than a
// shorthand.
func (r *Runtime) requireNew(name string) error {
	if r.Constructing() {
		return nil
	}
	return r.throwTypeError("%s requires new", name)
}

// arg returns the i'th argument, or undefined when it was not supplied.
func arg(args []Value, i int) Value {
	if i < len(args) {
		return args[i]
	}
	return Undefined
}

// initGlobals installs the global object and the standard library.
func (r *Runtime) initGlobals() {
	r.global = r.newObj(r.proto.object, ClassObject)
	r.objAddFlags(r.global, objGlobalBindings)
	r.globalLex = r.newObj(0, ClassObject)
	r.globalThis = Obj(r.global)

	// The value properties of the global object.
	r.objSetOwnRaw(r.global, atomUndefined, Undefined, 0)
	r.defConst(r.global, "NaN", Float(nan()))
	r.defConst(r.global, "Infinity", Float(inf(1)))
	r.defValue(r.global, "globalThis", Obj(r.global))

	r.initObjectBuiltins()
	r.initFunctionBuiltins()
	r.initArrayBuiltins()
	r.initArrayExtras()
	r.initStringBuiltins()
	r.initNumberBuiltins()
	r.initBooleanBuiltins()
	r.initSymbolBuiltins()
	r.initBigIntBuiltins()
	r.initErrorBuiltins()
	r.initMathBuiltins()
	r.initArrayBufferBuiltins()
	r.initSharedArrayBufferBuiltins()
	r.initAtomicsBuiltins()
	r.initTypedArrayBuiltins()
	r.initDataViewBuiltins()
	r.initWeakRefBuiltins()
	r.initProxyBuiltins()
	r.initReflectBuiltins()
	r.initStackTraces()
	r.initGeneratorBuiltins()
	r.initAsyncGeneratorBuiltins()
	r.initGeneratorFunctionIntrinsics()
	r.initPromiseBuiltins()
	r.initRegExpBuiltins()
	r.initStringRegExpMethods()
	r.initDateBuiltins()
	r.initTemporalBuiltins()
	r.initMapBuiltins()
	r.initSetBuiltins()
	r.initWeakCollections()
	r.initJSONBuiltins()
	r.initIntlBuiltins()
	r.initGlobalFunctions()
	// Runs last, because each of its additions hangs off a constructor an
	// earlier step installed.
	r.initIteratorHelpers()
	r.initDisposeBuiltins()
	r.initRecentBuiltins()
	r.initExtraBuiltins()
	r.initAnnexB()
	r.initModuleSource()
	r.initShadowRealm()
	// Last, once every built-in the JIT knows by its object is made: the
	// leaves among them, Number's extras' too, which String's had come
	// before.
	r.recordJITSubstrings()
}

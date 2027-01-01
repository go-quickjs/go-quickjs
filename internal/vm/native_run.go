//go:build amd64 || arm64

package vm

import (
	"os"
	"sync/atomic"
	"unsafe"
	_ "unsafe" // linkname

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// The handlers' files, after the snapshot's (generate.go), before
// layoutpad's (z_layoutpad.go), which measures what they make.
//
//go:generate go run ./internal/nativegen/cmd
//go:generate go run ./internal/baselinegen/cmd
//go:generate go run ./internal/regexpgen/cmd
//go:generate go run ./internal/stringgen/cmd

// The register interpreter's native threaded handlers on amd64 and arm64
// (docs/register-interpreter.md, "Native handlers"): machine code for the
// hot operations, each handler ending in its own indirect jump through
// the native table, as V8's Ignition's do. What a handler's fast path
// does not answer -- an operation with no native handler, a value of
// another kind, a cache that missed, a call Go makes -- goes to the
// shared exit stub, which returns here: nativeRun runs the instruction by
// its Go handler from regTable (and its slow function), as runReg would,
// and enters the code again after it.
//
// The code is made offline by internal/vm/internal/nativegen, from the
// package's layout (native_layout.go), and assembled into the
// binary (native_handlers_<arch>.s, go generate): one block for
// every runtime and every build tag of an architecture, never patched,
// every address it needs given by the context. The trampolines that enter
// it and that it calls Go by are each architecture's own
// (native_<arch>.s).
//
// The machine registers on amd64, kept across the dispatch:
//
//	RBX  the instruction's address        R12  the frame's registers
//	R13  the native table                 R15  the closure's caches (ic)
//	R11  the back-edge budget             R10  tagBase, the tags' least
//	RDI  the context (nativeCtx)
//
// R10's low bit caches the barrier flag; its other low 32 bits are zero.
// All valid tags lie at or above tagBase+1, and numbers below tagBase.
// Exact tag tests ignore the low payload bits.
//
// and, in a handler, RAX the instruction word, RCX, RDX, RSI, R8, R9,
// X0, X1 and X3 its scratch. On arm64 (nativegen's arm64.go):
//
//	R19  the instruction's address        R20  the frame's registers
//	R21  the native table                 R22  the closure's caches (ic)
//	R23  the back-edge budget             R24  tagBase, the tags' least
//	R25  the context (nativeCtx)
//
// and R0 the instruction word, R1 to R6, R16, R17 and D0 to D3 a
// handler's scratch; R7 pins the barrier flag until the next Go return,
// and R30 holds the return to nativeRun throughout. A pointer of Go's is
// stored plainly while Go's collector does not mark and by the barrier's
// routine (nativeStoreRef) while it does: the same work marking or not but
// the barrier's, and no call of Go for the marking's sake (the JIT's
// marking rule). A value takes the engine heap's barrier where it goes into
// an object, and none in a register.

// regNativeDefault is whether a runtime runs register frames by the
// native handlers (Runtime's runNative). QJS_NONATIVE set in the
// environment, read once, leaves them to the Go table's loop, to compare
// the two and as an escape hatch; a test chooses for each runtime
// (testConfig). The quickjs_verify tag's shape checks are the Go
// handlers' alone, whose build runs the native ones for QJS_NONATIVE=0.
var regNativeDefault = os.Getenv("QJS_NONATIVE") == "" && !verifyShapes

// regNativeBuilt is whether the build has native handlers.
const regNativeBuilt = true

// nativeCounters are a test's counts of the native code's work in the
// runtimes that count into them (Runtime's nativeCounts).
// NativeCountExits has every runtime made while it is set count its
// native code's exits to Go by operation (NativeExits): a tool's switch
// (v8bench's -jitbaselinecount), which makes every exit a little dearer.
var NativeCountExits bool

// NativeExits is how many times r's native code left each operation to
// Go, by operation's name, where NativeCountExits had it count them.
func (r *Runtime) NativeExits() map[string]int64 {
	m := map[string]int64{}
	if c := r.nativeCounts; c != nil {
		for op, n := range c.exits {
			if n != 0 {
				m[bytecode.ROp(op).String()] = n
			}
		}
	}
	return m
}

type nativeCounters struct {
	// exits counts the exits to Go by operation: first, so that the
	// address the contexts' cntExits holds is its, which the exit's call
	// of Go counts at (nativeCallH).
	exits [256]int64
	// enters counts the code's entries: one, and one after each exit to
	// Go.
	enters int64
	// calls counts the calls the code made itself.
	calls int64
	// throws counts the throws Go had meet a caller at its continuation's
	// second address (nativeThrow).
	throws int64
	// cards counts the calls of Go for a store into an array with cards
	// (nativeElemBarrierGo).
	cards int64
}

// nativeExitTable is the Go functions the exit stub calls for an
// instruction the native code leaves (the context's goTable): regTable's
// handler, but for the operations whose native handler's fast path does
// all the Go handler's does (nativeSlowOnMiss), whose slow function it
// is. Their handler would only find again what the native code found
// and give back ^pc, a Go call more for each miss -- an addition of a
// string, a bitwise operator of one -- before the slow function's.
var nativeExitTable [256]regHandler

// nativeSlowOnMiss are the operations whose native handlers answer every
// case their Go handlers' fast paths answer, and more: the arithmetic --
// mul_imm and the int32 forms among it -- and the bitwise operators, of
// numbers (by ToInt32 where the Go handler takes int32s alone), into any
// register, where the Go handler's stores
// only into one that holds no pointer; and the property and global reads
// and writes by their sites, whose own entries, holders and, for a read,
// earlier shapes (propPoly) the native code reads as rhGetProp,
// rhSetProp, rhGetGlobal and rhSetGlobal do, and more; bin's division
// and int32 remainder (rhBin); the private members by their sites' own
// entries (rhGetPrivateSite, rhSetPrivateSite); and in by the realm's in
// cache, whose index keys' answers rsIn finds as rhIn does. A
// compare-and-branch is not among them: its Go handler counts a back
// edge's budget as the slow function does not.
var nativeSlowOnMiss = [...]bytecode.ROp{
	bytecode.RAdd, bytecode.RSub, bytecode.RMul, bytecode.RAddI, bytecode.RSubI,
	bytecode.RInc, bytecode.RDec, bytecode.RPostInc, bytecode.RPostDec,
	bytecode.RAndI, bytecode.ROrI, bytecode.RXorI, bytecode.RShlI, bytecode.RShrI, bytecode.RUShrI,
	bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr, bytecode.RUShr,
	bytecode.RGetProp, bytecode.RGetMethod, bytecode.RSetProp,
	bytecode.RGetPrivate, bytecode.RSetPrivate,
	bytecode.RGetGlobal, bytecode.RSetGlobal, bytecode.RGetGlobalInstanceOf,
	bytecode.RIn,
	bytecode.RBin,
	// A step-and-branch leaves native code only for a step its fast path
	// does not make, before it commits anything: rsStep's.
	bytecode.RStepJLt, bytecode.RStepJLe, bytecode.RStepJLtI, bytecode.RStepJGtI, bytecode.RStepJGeI, bytecode.RStepJLeU,
	bytecode.RMulI, bytecode.RAddI32, bytecode.RSubI32, bytecode.RAddII32,
}

// The Go functions native code calls; the exit table is reg_tables.go's,
// made once regTable is whole.
func init() {
	nativeClosureFn = nativeClosure
	nativeLitFn = nativeLit
	nativeBuiltinFn = nativeBuiltin
	nativeIterResFn = nativeIterRes
	nativeCallMissFn = nativeCallMiss
	nativeJITCallFn = nativeJITCall
	nativeNewFn = nativeNew
	nativeSuperFn = nativeSuper
	nativeApplyFn = nativeApply
	nativeReflectFn = nativeReflect
}

// nativeRun runs frame f as register code c, from instruction start, by
// the native handlers: runReg's work, the instructions the code leaves run
// by their Go handlers.
func (r *Runtime) nativeRun(f *frame, c *regCode, start int) (Value, error) {
	st := r.regEnter(f, c)
	ctx := st.native
	if ctx == nil {
		ctx = r.newNativeCtx(st)
	}
	ctx.epoch = uintptr(unsafe.Pointer(&r.shapes.globalEpoch))
	v, err := r.nativeLoop(st, ctx, f, c, start)
	r.nativeLeave(st, ctx)
	return v, err
}

// nativeCallback is a callback's code entry's state and context, which it
// keeps from one call to the next (regCallback): a state off the
// runtime's list, as regEnter takes one, given back by the callback's end.
func (r *Runtime) nativeCallback(c *regCode) (*regState, *nativeCtx) {
	st := r.regFree
	if st == nil {
		st = &regState{r: r}
	} else {
		r.regFree = st.next
	}
	ctx := st.native
	if ctx == nil {
		ctx = r.newNativeCtx(st)
	}
	ctx.epoch = uintptr(unsafe.Pointer(&r.shapes.globalEpoch))
	return st, ctx
}

// nativeLoop is nativeRun's run of frame f, the base frame of st, whose
// context ctx is, from instruction start: the code entered, and entered
// again after each instruction it leaves to Go, until the frame returns
// or throws (nativeDrive).
func (r *Runtime) nativeLoop(st *regState, ctx *nativeCtx, f *frame, c *regCode, start int) (Value, error) {
	ctx.depth, ctx.framed = 0, 0
	nativeSetTop(ctx, uintptr(unsafe.Pointer(st.regs)), f, c)
	ctx.ip = uintptr(c.code) + uintptr(start)*8
	ctx.top, ctx.topOK = st, 1
	return r.nativeDrive(st, ctx, false)
}

// nativeDrive is nativeLoop's loop: the code entered -- but the first
// time where entered says the caller has entered it -- and entered again
// after each instruction it leaves to Go, until the base frame of st
// returns or throws. Its exits do not wait while the collector marks
// (Config.GCYield): the code's polls do (checkInterruptNow says why).
func (r *Runtime) nativeDrive(st *regState, ctx *nativeCtx, entered bool) (Value, error) {
	// restarted says a tail call has given the frame to its callee in
	// place and the code goes on with the callee's (nativeRestart).
	restarted := false
	for {
		if !entered {
			ctx.budget = int64(r.backEdges)
			if n := r.nativeCounts; n != nil {
				atomic.AddInt64(&n.enters, 1)
			}
			nativeEnter(nativeEntryOf(ctx), unsafe.Pointer(ctx))
			if ctx.retDone != 3 {
				r.backEdges = int(ctx.budget)
			}
		}
		entered = false
		if d := ctx.retDone; d != 0 {
			if d == 3 {
				// The code of a level the bridge entered left for Go,
				// which goes on with it (nativeJITExit), the budget the
				// code counted in the runtime's.
				ctx.retDone = 0
				if v, done := r.nativeJITExit(st, ctx); done {
					if st.err == errRegRestart && r.nativeRestart(st, ctx) {
						restarted = true
						continue
					}
					return r.nativeFinish(st, ctx, v, restarted)
				}
				continue
			}
			// The base frame returned, or yielded (2): its value in the
			// scratch.
			ctx.retDone = 0
			v := Value(ctx.scratch[sV0])
			ctx.scratch[sV0] = 0
			ctx.scratch[sV1] = 0
			if d == 2 {
				// rhYield's suspension, which no handler takes.
				pc := int(ctx.pc)
				st.kept.pc = pc + 1
				st.err = r.regYield(st.f, v, pc+1)
				v = Undefined
			}
			return r.nativeFinish(st, ctx, v, restarted)
		}
		s := ctx.top
		if ctx.topOK == 0 {
			s = r.nativeTop(st, ctx)
		}
		if ctx.ended != 0 {
			// A Go handler the code called ended the top frame (regDone).
			ctx.ended = 0
			if v, done := r.nativeEnd(s, ctx, regDone, regAt(s.c.code, int(ctx.pc))); done {
				if st.err == errRegRestart && r.nativeRestart(st, ctx) {
					restarted = true
					continue
				}
				return r.nativeFinish(st, ctx, v, restarted)
			}
			continue
		}
		// The instruction the code left, run by its Go handler in the top
		// frame: only a frame's end goes further.
		pc, w := int(ctx.pc), bytecode.RInstr(ctx.w)
		op := w.Op()
		miss := ctx.miss != 0
		ctx.miss = 0
		if n := r.nativeCounts; n != nil {
			atomic.AddInt64(&n.exits[op], 1)
		}
		if miss {
			pc = nativeCallMiss(s.regs, w, pc, s)
		} else {
			pc = regTable[op](s.regs, w, pc, s)
		}
		// The instructions after it that have no native handler are run
		// here too, rather than each entering the code to exit at once.
		code := s.c.code
		for pc >= 0 {
			w = regAt(code, pc)
			op = w.Op()
			if ctx.disp.has[op] {
				break
			}
			if n := r.nativeCounts; n != nil {
				atomic.AddInt64(&n.exits[op], 1)
			}
			pc = regTable[op](s.regs, w, pc, s)
		}
		if pc >= 0 {
			ctx.ip = uintptr(code) + uintptr(pc)*8
			continue
		}
		if v, done := r.nativeEnd(s, ctx, pc, w); done {
			if st.err == errRegRestart && r.nativeRestart(st, ctx) {
				restarted = true
				continue
			}
			return r.nativeFinish(st, ctx, v, restarted)
		}
	}
}

// nativeCallbackRun runs a callback's frame f, its registers at regs, in
// its code entry kept from one call to the next (regCallback): where the
// last call left the state and the context's top frame made for the same
// frame record, only the code's first instruction and the budget are
// given before it is entered, and a return with no exit is read here.
// Anything else -- an exit, a throw, a frame given to a callee in place --
// goes on as nativeLoop does (nativeDrive), and the next call makes the
// state and the top frame again.
func (r *Runtime) nativeCallbackRun(cb *regCallback, f *frame, regs *[1 << 16]Value) (Value, error) {
	st, ctx, c := cb.st, cb.ctx, cb.c
	if cb.set != f {
		st.f, st.c, st.cl, st.err = f, c, cb.cl, nil
		st.wb = cb.base
		st.regs = regs
		ctx.depth, ctx.framed = 0, 0
		nativeSetTop(ctx, uintptr(unsafe.Pointer(regs)), f, c)
		cb.set = f
	}
	ctx.baseTop = int64(r.stackTop)
	// The base frame the top one: a call the last run made and returned
	// from natively left the deeper state's.
	if ctx.top != st {
		ctx.top = st
	}
	ctx.topOK = 1
	ctx.ip = uintptr(c.code)
	ctx.budget = int64(r.backEdges)
	if n := r.nativeCounts; n != nil {
		atomic.AddInt64(&n.enters, 1)
	}
	nativeEnter(nativeEntryOf(ctx), unsafe.Pointer(ctx))
	if ctx.retDone != 3 {
		r.backEdges = int(ctx.budget)
	}
	if ctx.retDone == 1 && ctx.used == 0 {
		// The frame returned with no exit: its value in the scratch.
		ctx.retDone = 0
		v := Value(ctx.scratch[sV0])
		ctx.scratch[sV0] = 0
		ctx.scratch[sV1] = 0
		if n := r.nativeCounts; n != nil {
			atomic.AddInt64(&n.calls, ctx.made)
			ctx.made = 0
		}
		return v, nil
	}
	cb.set = nil
	v, err := r.nativeDrive(st, ctx, true)
	nativeReset(ctx)
	return v, err
}

// nativeRestart goes on with the base frame given to a callee in place by
// a tail call (errRegRestart, regTailTo), as regRestartRun runs it again
// -- the interrupt counted, the code r.regRestart, from its first
// instruction -- but in this code entry, rather than in one of its own
// for each call. It reports false where the frame ends instead, with the
// error in st -- errRegRestart itself where the callee has native code made
// from its register code, whose caller's regRestartRun runs the frame in
// it (jitRegEnter), as regEnterW runs a call's.
func (r *Runtime) nativeRestart(st *regState, ctx *nativeCtx) bool {
	if ctx.nested || r.nativeRestartJIT(st.f) {
		r.nativeRestartEnds(st, ctx)
		return false
	}
	rc := r.regRestart
	r.regRestart = nil
	f := st.f
	st.err = nil
	st.c, st.cl = rc, f.cl
	st.wb = f.base - int(rc.locals)
	st.regs = regWindow(r.stack, st.wb)
	nativeSetTop(ctx, uintptr(unsafe.Pointer(st.regs)), f, rc)
	ctx.ip = uintptr(rc.code)
	ctx.top, ctx.topOK = st, 1
	if r.interruptCounter--; r.interruptCounter <= 0 {
		if err := r.checkInterruptNow(); err != nil {
			st.err = err
			return false
		}
	}
	if r.stopped != nil {
		st.err = r.stopped
		return false
	}
	r.checkedSafepoint()
	return true
}

// nativeRestartJIT reports whether frame f, given to a callee in place
// (r.regRestart), runs it in the callee's native code made from its
// register code, which regRestartRun enters (jitRegEnter): a recursion
// through calls in tail position past tailCallDepth had run in this code
// entry from there on, the functions' native code never entered.
func (r *Runtime) nativeRestartJIT(f *frame) bool {
	return jitBuilt && f.cl.jitEnters && f.cl.reg == r.regRestart
}

// nativeRestartDeep is nativeRestart's of a frame the code entered itself,
// s the top frame's state, given to a callee in place by Go (regTailTo):
// where the native tail call left it to Go -- the interrupt due, say --
// the frame goes on with the callee's code in this code entry, the frame
// the code's still, as regRestartRun runs it again, rather than ended for
// regRerun to run it, and every later call of its chain, in a code entry
// of its own. It reports false where the frame ends instead, with the
// error in s.
func (r *Runtime) nativeRestartDeep(s *regState, ctx *nativeCtx) bool {
	rc := r.regRestart
	r.regRestart = nil
	f := s.f
	s.err = nil
	s.c, s.cl = rc, f.cl
	s.wb = f.base - int(rc.locals)
	s.regs = regWindow(r.stack, s.wb)
	nativeSetTop(ctx, uintptr(unsafe.Pointer(s.regs)), f, rc)
	ctx.ip = uintptr(rc.code)
	ctx.top, ctx.topOK = s, 1
	if r.interruptCounter--; r.interruptCounter <= 0 {
		if err := r.checkInterruptNow(); err != nil {
			s.err = err
			return false
		}
	}
	if r.stopped != nil {
		s.err = r.stopped
		return false
	}
	r.checkedSafepoint()
	return true
}

// nativeFinish ends nativeLoop with v or st's error. A frame given to
// callees in place closes the captures of the last one's code, as
// regRestartRun closes them: its caller closes only the first's.
func (r *Runtime) nativeFinish(st *regState, ctx *nativeCtx, v Value, restarted bool) (Value, error) {
	if restarted && len(st.f.openUpvalues) != 0 {
		r.regCloseUpvalues(st.f)
	}
	err := st.err
	if err != nil {
		return Undefined, err
	}
	return v, nil
}

// newNativeCtx makes st's context, its words that are the runtime's and
// the build's set once.
//
// Not inlined, as it was not while it made the context itself: nativeRun
// and nativeCallback call it as before.
//
//go:noinline
func (r *Runtime) newNativeCtx(st *regState) *nativeCtx {
	ctx := new(nativeCtx)
	r.initNativeCtx(ctx, st)
	return ctx
}

// initNativeCtx makes ctx st's context, as newNativeCtx makes one.
func (r *Runtime) initNativeCtx(ctx *nativeCtx, st *regState) {
	if r.charStrings == nil {
		chars := &r.heap.ImmortalRefs().Chars
		var ascii, latin1 [128]String
		for i := range 128 {
			ascii[i] = String(chars[i])
			latin1[i] = String(chars[128+i])
		}
		r.charStrings = &ascii
		r.latin1Strings = &latin1
	}
	r.nativeCtxs = append(r.nativeCtxs, ctx)
	ctx.st = st
	// The runtime's counters, where a test counts (nativeCounts): fixed
	// for the context's life, as the runtime's are.
	ctx.cntExits = uintptr(unsafe.Pointer(r.nativeCounts))
	ctx.disp = r.nativeDispatch()
	ctx.bridge, ctx.bridgeIn = nativeBridgeFor(ctx.disp)
	ctx.levelEnd = nativeLevelEnd
	ctx.table = ctx.disp.addr
	ctx.tierAt = jitBLTierAt(false)
	ctx.objBits = objectBits
	ctx.tagBase, ctx.tagHi = tagBase, tagBase
	ctx.one = 1
	ctx.nan = canonicalNaN
	ctx.hole = tagHole
	ctx.undef = tagUndefined
	ctx.trueB, ctx.falseB = uint64(True), uint64(False)
	ctx.storeRef = nativeStoreRefAddr()
	ctx.ccBase = ccBase
	ctx.strBits = stringBits
	ctx.symBits = symbolBits
	ctx.heapBigBits = heapBigBits
	ctx.shortBig = shortBigBase
	ctx.cageBase = r.heap.Base()
	curPtr, limPtr := r.heap.BumpPtrs()
	ctx.heapCursor = uintptr(unsafe.Pointer(curPtr))
	ctx.heapLimit = uintptr(unsafe.Pointer(limPtr))
	if r.nodeQuirks || r.jitOn() {
		ctx.noFastApply = 1
	}
	var fdType any = (*funcData)(nil)
	ctx.funcType = (*[2]uintptr)(unsafe.Pointer(&fdType))[0]
	var prType any = (*proxyData)(nil)
	ctx.proxyType = (*[2]uintptr)(unsafe.Pointer(&prType))[0]
	ctx.rememberObj = nativeRememberObjAddr()
	ctx.elemBarrier = nativeElemBarrierAddr()
	ctx.null = tagNull
	ctx.uninit = tagUninit
	ctx.emptyStrVal = uint64(Str(r.emptyStr()))
	ctx.setterNext = uintptr(unsafe.Pointer(setterNext))
	ctx.polyEntries = unsafe.Offsetof(propPoly{}.entries)
	// The runtime's: a regState is of one runtime's list.
	ctx.rt = uintptr(unsafe.Pointer(r)) + rtBase
	ctx.wb = uintptr(unsafe.Pointer(&nativeWB.enabled))
	if t := r.test; t != nil && t.marking != nil {
		ctx.wb = uintptr(unsafe.Pointer(t.marking))
	}
	if t := r.test; t != nil && t.storeRef != 0 {
		ctx.storeRef = t.storeRef
	}
	for i := range r.typeofStrs {
		typeofOfStr[struct{}](r, i)
	}
	ctx.typeofs = uintptr(unsafe.Pointer(&r.typeofStrs[0]))
	ctx.typedEpoch = uintptr(unsafe.Pointer(&r.typedEpoch))
	ctx.goTable = uintptr(unsafe.Pointer(&nativeExitTable[0]))
	if t := r.test; t != nil && t.exits != nil {
		ctx.goTable = uintptr(unsafe.Pointer(&t.exits[0]))
	}
	ctx.slowTable = uintptr(unsafe.Pointer(&regSlowTable[0]))
	ctx.plainTable = nativePlain.addr
	ctx.blRoutines = blRoutineAddrs
	ctx.callH = nativeCallHAddr()
	ctx.protoStr = unsafe.Offsetof(Realm{}.proto) + unsafe.Offsetof(intrinsics{}.str)
	ctx.protoNum = unsafe.Offsetof(Realm{}.proto) + unsafe.Offsetof(intrinsics{}.number)
	ctx.primProps = unsafe.Offsetof(Realm{}.primProps)
	ctx.has = unsafe.Offsetof(Realm{}.has)
	ctx.closureFn = *(*uintptr)(unsafe.Pointer(&nativeClosureFn))
	ctx.litFn = *(*uintptr)(unsafe.Pointer(&nativeLitFn))
	ctx.builtinFn = *(*uintptr)(unsafe.Pointer(&nativeBuiltinFn))
	ctx.iterResFn = *(*uintptr)(unsafe.Pointer(&nativeIterResFn))
	ctx.callMissFn = *(*uintptr)(unsafe.Pointer(&nativeCallMissFn))
	ctx.jitCallFn = *(*uintptr)(unsafe.Pointer(&nativeJITCallFn))
	ctx.newFn = *(*uintptr)(unsafe.Pointer(&nativeNewFn))
	ctx.hasInst = unsafe.Offsetof(Realm{}.hasInstanceFn)
	ctx.superFn = *(*uintptr)(unsafe.Pointer(&nativeSuperFn))
	ctx.dictShape = uintptr(unsafe.Pointer(dictShape))
	ctx.callFn = unsafe.Offsetof(Realm{}.callFn)
	ctx.applyFn = *(*uintptr)(unsafe.Pointer(&nativeApplyFn))
	ctx.reflectFn = *(*uintptr)(unsafe.Pointer(&nativeReflectFn))
	ctx.reflect = unsafe.Offsetof(Realm{}.reflectConstructFn)
	ctx.applyAt = unsafe.Offsetof(Realm{}.applyFn)
	ctx.rcOff = unsafe.Offsetof(closureCode{}.reg) - ccBase
	if ctx.disp == nativeFeedback && nativeFeedback != nativePlain {
		ctx.tickAt, ctx.countsAt = nativeTickAt()
		ctx.blAt, ctx.blPollAt = nativeBLAt()
		ctx.absentObj = r.heap.Base() + uintptr(r.absentObject())<<3
	}
	if r.heapProf != nil {
		r.setSampleCalls(ctx)
	}
	ctx.states = make([]*regState, 8)
	st.native = ctx
}

// absentObject returns the object whose first value stands for a property
// that is nowhere: baseline code reads it as the holder of a cache entry
// whose holder is absentHolder, which is no object, so that such a read is
// one of a prototype's property like another. The runtime keeps it
// (traceHeapRoots), and the collector moves nothing, so that a context may
// hold its address.
func (r *Runtime) absentObject() Object {
	if r.absentObj == 0 {
		ref, err := r.heap.AllocObjectWithFlags(heap.NoLayout, 1, uint16(objInlineProps))
		if err != nil {
			panic(err)
		}
		r.heap.SetInlineProp(ref, 0, Undefined.HeapValue())
		r.heap.ObjSetValn(ref, 1)
		r.absentObj = Object(ref)
	}
	return r.absentObj
}

// nativeLeave ends nativeRun once the base frame has returned or thrown:
// the states made for the frames above it hold nothing of theirs. They
// are made only at the depths an exit left to Go (nativeTop), so that one
// below may be none: each the run gave a frame (ctx.used) is cleared, or a
// deep one would keep its frame's closure, and so its realm, for as long
// as the base frame's state. Those past it were cleared by the run that
// used them: a callback's entry clears what it used, not every state a
// recursion once grew the list to.
func (r *Runtime) nativeLeave(st *regState, ctx *nativeCtx) {
	nativeReset(ctx)
	r.regLeave(st)
}

// nativeReset lets go of what a run of ctx's code left: the states of the
// frames it entered, its top's, its count of calls, and what baseline
// code had Go make threw (regState's pend), which only a native run sets:
// cleared here, not as a state is given back (regLeave), which runReg's
// loop inlines.
func nativeReset(ctx *nativeCtx) {
	if n := ctx.st.r.nativeCounts; n != nil {
		atomic.AddInt64(&n.calls, ctx.made)
	}
	ctx.made = 0
	ctx.top = nil
	ctx.super = regCallCache{}
	ctx.thisRef = nil
	for _, s := range ctx.states[:ctx.used] {
		if s != nil {
			s.f, s.c, s.cl, s.err, s.pend, s.pendJump = nil, nil, nil, nil, nil, false
		}
	}
	if st := ctx.st; st != nil {
		st.pend, st.pendJump = nil, false
	}
	ctx.used = 0
}

// nativeSetTop makes frame f, running c with its registers at regs, the
// context's top frame, in its template's tier's table; the base frame's,
// at depth 0, with the stack top a return to it gives back.
func nativeSetTop(ctx *nativeCtx, regs uintptr, f *frame, c *regCode) {
	cl := f.cl
	nativeSetState(ctx, regs, f, cl, c)
	if ctx.depth == 0 {
		ctx.baseTop = int64(ctx.st.r.stackTop)
	}
	if jitBuilt {
		// The template's tier: its baseline code's table where it has
		// some (jit_baseline.go).
		ctx.table = jitBLTableOf(ctx, cl.closureCode)
	}
}

// nativeGiven makes the state native context n keeps of its top frame f
// -- its words of it and, the base frame, its base state -- that of
// closure cl, its register code rc, its window at wb: f given to cl's
// code in place (regGive) by a call in tail position -- the
// interpreter's, or a level's the bridge entered, natively (Go's take,
// jitBridgeFrame) or by Go (jitRegTailTo). The frame's end (nativeEndFrame:
// the captures it closes, by the code's rule), a stack trace and an exit
// read it. Left the giver's, a frame Go gave from NodePath.get, which
// captures nothing, to _getKey, whose cells an exit had opened on the
// window, ended with them open, the window's next frame writing what a
// closure of them read. The window is the caller's to say: f may be a
// frame Go has not made (nativeMake), whose fields are the last user's,
// its base too. The state made of the frame for Go (nativeTop) is made
// again from them.
func (r *Runtime) nativeGiven(n *nativeCtx, f *frame, cl *closure, rc *regCode, wb int) {
	nativeSetState(n, uintptr(unsafe.Pointer(&r.stack[wb])), f, cl, rc)
	if n.depth == 0 {
		st := n.st
		st.f, st.c, st.cl, st.wb, st.regs = f, rc, cl, wb, regWindow(r.stack, wb)
	}
	n.topOK = 0
}

// nativeRestartEnds makes the state of s, ctx's top frame, which Go gave
// to a callee in place (regTailTo) and the loop ends for Go to run the
// callee's native code (regRerun), the callee's, r.regRestart, as
// nativeRestart and nativeRestartDeep make it where the loop goes on
// with the frame: the frame's end, and the frames a read of the stack
// makes as it ends, find the callee's state, not the giver's. The window
// stays the one the frame's record lies below, and r.regRestart Go's to
// run.
func (r *Runtime) nativeRestartEnds(s *regState, ctx *nativeCtx) {
	if rc := r.regRestart; rc != nil && s.err == errRegRestart {
		s.c, s.cl = rc, s.f.cl
		nativeSetState(ctx, uintptr(unsafe.Pointer(s.regs)), s.f, s.f.cl, rc)
	}
}

// nativeSetState makes frame f, of closure cl, running c with its
// registers at regs, the context's top frame's state: what a return's
// continuation reloads. f may be one Go has not made (nativeMake).
func nativeSetState(ctx *nativeCtx, regs uintptr, f *frame, cl *closure, c *regCode) {
	ctx.regs = regs
	ctx.ic = 0
	if len(cl.ic) > 0 {
		ctx.ic = uintptr(unsafe.Pointer(&cl.ic[0]))
	}
	ctx.codeBase = uintptr(c.code)
	ctx.rc = uintptr(unsafe.Pointer(c))
	ctx.nf = uintptr(unsafe.Pointer(f))
	ctx.cl = uintptr(unsafe.Pointer(cl))
	ctx.cc = uintptr(unsafe.Pointer(cl.closureCode)) + ccBase
	ctx.fv = 0
}

// nativeTop is the top frame's state, depth above the base frame: one
// made from the context's top frame, its frame record, register code and
// window, for Go to run an instruction of it as runReg would. The one made
// is kept while the top frame is the same (topOK, which a call and a
// return of the code's and Go's clear). Each caller's pc its call wrote
// (the call handler's enter), as rhCallW writes it before runReg.
//
//go:nocheckptr
func (r *Runtime) nativeTop(st0 *regState, ctx *nativeCtx) *regState {
	d := ctx.depth
	if d == 0 {
		ctx.top, ctx.topOK = st0, 1
		return st0
	}
	if ctx.framed < d {
		r.nativeMake(ctx)
	}
	if int(d) > len(ctx.states) {
		states := make([]*regState, max(2*len(ctx.states), int(d)))
		copy(states, ctx.states)
		ctx.states = states
	}
	s := ctx.states[d-1]
	if ctx.topOK != 0 {
		ctx.top = s
		return s
	}
	if s == nil {
		s = &regState{r: r}
		ctx.states[d-1] = s
	}
	if d > ctx.used {
		ctx.used = d
	}
	nf := (*frame)(nativePtr(&ctx.nf))
	rc := (*regCode)(nativePtr(&ctx.rc))
	s.f, s.c, s.cl = nf, rc, nf.cl
	s.wb = nf.base - int(rc.locals)
	s.regs = regWindow(r.stack, s.wb)
	s.err = nil
	ctx.top = s
	ctx.topOK = 1
	return s
}

// nativeEnd goes on where an exit's handler left the top frame s, pc
// negative: the operation's slow function run, and the frame's end, a
// native frame's return or throw its caller's, as rhCallW's would be
// after runReg. It reports whether the base frame has returned or
// thrown, with what it returns (its error in its state).
func (r *Runtime) nativeEnd(s *regState, ctx *nativeCtx, pc int, w bytecode.RInstr) (Value, bool) {
	if pc != regDone {
		pc = ^pc
		w = regAt(s.c.code, pc)
		// The context's slow table: the typed table's in a code entry of
		// typed code (nativeRunTyped).
		pc = (*[256]regHandler)(nativePtr(&ctx.slowTable))[w.Op()](s.regs, w, pc, s)
	}
	if pc >= 0 {
		ctx.ip = uintptr(s.c.code) + uintptr(pc)*8
		return Undefined, false
	}
	// The frame is done: what ret returns the instruction it ended at
	// says, as runReg reads it.
	v := Undefined
	if s.err == nil && w.Op() == bytecode.RRet {
		v = s.regs[w.A()]
	}
	return r.nativeEndFrame(s, ctx, v)
}

// nativeEndFrame is nativeEnd's end of the top frame s, done with v, or
// with s.err: its caller goes on, or meets the throw, and each frame that
// ends with it in turn. It reports whether the base frame has returned or
// thrown, with what it returns (its error in its state).
func (r *Runtime) nativeEndFrame(s *regState, ctx *nativeCtx, v Value) (Value, bool) {
	var pc int
	var w bytecode.RInstr
	for {
		d := ctx.depth
		if d == 0 {
			return v, true
		}
		if s.err == errRegRestart && s.f.regKind == regFrameCall && !r.nativeRestartJIT(s.f) && r.nativeRestartDeep(s, ctx) {
			// Given to a callee in place by Go (regTailTo): the callee's
			// code goes on in the frame, which the code entered itself --
			// but code with native code, which the frame's end runs it in
			// (regCallWEnd, regRerun, regRestartRun).
			return Undefined, false
		}
		if s.err == errRegRestart {
			r.nativeRestartEnds(s, ctx)
		}
		if jitBuilt && uint64(r.stack[s.wb-bytecode.RFrameRecRegs]) == uint64(nativeJITLevelBack) {
			// The frame of a level Go unwound as a frame of the loop, its
			// record's continuation levelBack: ended, and its caller's
			// level goes on (jit_loopdrive.go's jitLevelEnd).
			return r.jitLevelEnd(s, ctx, v)
		}
		// Frame d is done: its caller goes on, as rhCallW does after
		// runReg, or meets the throw.
		if s.f.regKind == regFrameGenStep {
			s, pc, w = r.nativeGenEnd(s, ctx, v)
			if pc >= 0 {
				break
			}
			v = Undefined
			if s.err == nil && w.Op() == bytecode.RRet {
				v = s.regs[w.A()]
			}
			continue
		}
		nf, rc := s.f, s.c
		kind := nf.regKind
		nf.regKind = 0
		var parent Object
		derivedBad := false
		switch kind {
		case regFrameConstruct:
			// new_w's frame, ended as regEnterW ends one: what is not an
			// object returned gives its this, but a derived class's, whose
			// this binding is let go of, which throws once the frame is
			// gone, as constructWithTarget does.
			if nf.thisRef != nil {
				regEndThisRef(nf, rc)
				derivedBad = s.err == nil && !v.IsObject()
			} else if s.err == nil && !v.IsObject() {
				v = r.stack[nf.base+1]
			}
			kind = regFrameEnter
		case regFrameSuper:
			// super()'s call of the parent, whose return binds the
			// caller's this below.
			if nf.thisRef != nil {
				regEndThisRef(nf, rc)
			}
			parent = nf.callee
			kind = regFrameEnter
		case regFrameThrough:
			kind = regFrameEnter
		}
		if (rc.ncap != 0 || kind == regFrameEnter) && len(nf.openUpvalues) != 0 {
			r.regCloseUpvalues(nf)
		}
		r.frameDepth--
		if a := nf.args; kind == regFrameEnter && a != nil {
			// The arguments kept for it, the last on the argument stack,
			// as regEnterW gives them back.
			r.argStack = r.argStack[:len(r.argStack)-len(a)]
		}
		// The record's continuation, whose second address a throw goes
		// to, read before the record is the caller's stack again.
		ret := uintptr(r.stack[s.wb-bytecode.RFrameRecRegs])
		retPC, saved := r.nativePop(ctx, s.wb)
		if ctx.jitL != 0 && (ret == nativeJITBack || ret == nativeJITLinkBack) {
			// The frame a level of the optimizing tier's code called by the
			// handlers (jitIn, or its native call's linkIn), its record's
			// continuation jitBack or linkBack: its end the level's, Go's to
			// go on with.
			return r.nativeJITInEnd(s, ctx, nf, kind, saved, v)
		}

		caller := r.nativeTop(ctx.st, ctx)
		dst := caller.wb + nativeDst(regAt(caller.c.code, retPC))
		if derivedBad {
			caller.at(retPC)
			s.err = r.throwTypeError(errDerivedReturn)
		} else if s.err == errNoSuper {
			// A derived class's body that ended before super(): its
			// ReferenceError, once the frame is gone, as
			// constructWithTarget and callObject make it.
			caller.at(retPC)
			s.err = r.throwError(errReference, "%s", errNoSuper.Error())
		}
		bound := false
		if parent != 0 && s.err == nil {
			// super(): this bound to what the parent's construction gave,
			// as superCall binds it.
			caller.at(retPC)
			if s.err = r.superBind(caller.f, parent, v); s.err == nil {
				regSuperBound(caller.f, regAt(caller.c.code, retPC), caller.regs)
				bound = true
			}
		}
		if err := s.err; bound { // gcroot: a sentinel where anything is run for it (regCallWEnd)
			pc = retPC + 1
		} else if err == nil {
			r.stack[dst] = v
			pc = retPC + 1
		} else if kind == regFrameEnter {
			// regCallMiss's end of regEnterW's frame.
			if err = r.regMissEnd(err, dst); err == nil {
				pc = retPC + 1
			} else if regCatches(caller.c, retPC, err) {
				s.err = nil
				return r.nativeThrow(caller, ctx, ret, retPC, err), false
			} else {
				caller.kept.pc = retPC + 1
				pc = caller.fail(err)
			}
		} else if err = r.regCallWEnd(nf, regFrameCall, err, saved, dst); err == nil {
			pc = retPC + 1
		} else if regCatches(caller.c, retPC, err) {
			s.err = nil
			return r.nativeThrow(caller, ctx, ret, retPC, err), false
		} else {
			caller.kept.pc = retPC + 1
			pc = caller.fail(err)
		}
		s.err = nil
		s = caller
		w = regAt(s.c.code, retPC)
		if pc >= 0 {
			break
		}
		v = Undefined
		if s.err == nil && w.Op() == bytecode.RRet {
			v = s.regs[w.A()]
		}
	}
	ctx.ip = uintptr(s.c.code) + uintptr(pc)*8
	return Undefined, false
}

// nativeThrowAt is how many bytes before a frame record's continuation
// its second address is (nativegen's throwAt, baseline's): a jump to the
// continuation's handler search, which every continuation has before it.
const nativeThrowAt = 16

// regCatches reports whether a handler of c's catches err thrown at its
// instruction at pc (regCatch's). Go meets a throw at the continuation's
// second address of the frame that catches it alone: one with no handler
// there it ends with the throw itself, as an unwinder drops a frame whose
// handler table has none, the same in any tier, the table being the
// function's register code's.
func regCatches(c *regCode, pc int, err error) bool {
	if len(c.rc.Handlers) == 0 {
		return false
	}
	if _, ok := err.(*Thrown); !ok {
		return false
	}
	return c.rc.HandlerAt(pc) != nil
}

// nativeThrow has caller, whose call at retPC returned err, meet the throw
// at its frame record's continuation's second address (ret less
// nativeThrowAt), where nativeDrive enters the code next: the caller is
// the top frame, err pending on its state at the call (pend), and the
// context's miss set, so that the continuation's jump to the exit stub
// has the call's miss function (nativeCallMiss) throw it -- caught by a
// handler of the caller's, which the code goes on at (regCatches says it
// has one).
func (r *Runtime) nativeThrow(caller *regState, ctx *nativeCtx, ret uintptr, retPC int, err error) Value {
	if n := r.nativeCounts; n != nil {
		atomic.AddInt64(&n.throws, 1)
	}
	caller.pend, caller.pendJump, caller.pendPC = err, false, retPC
	ctx.ip = ctx.codeBase + uintptr(retPC)*8
	ctx.miss = 1
	ctx.enterAt = ret - nativeThrowAt
	return Undefined
}

// nativeGenEnd ends s, the frame of a generator the iter_next handler
// stepped (regFrameGenStep), where Go has ended it -- a suspension it
// made (a yield with captures open, a yield*), a return with v, a throw
// -- as regGenRun, regGenNext and regGenStep end a step, and goes on in
// the caller as regIterNext does with what the step gave: its caller's
// state, the pc it goes on at, and its iter_next. The generator is
// next's frame's this, the frame below the generator's.
//
//go:nocheckptr
func (r *Runtime) nativeGenEnd(s *regState, ctx *nativeCtx, v Value) (*regState, int, bytecode.RInstr) {
	f, c := s.f, s.c
	f.regKind = 0
	err := s.err
	s.err = nil
	g := r.genOf(r.frameAt(r.frameDepth - 2).this.Object())
	raw, done := false, false
	if sig, ok := err.(*suspendSignal); ok {
		err = nil
		n, from := int(c.numRegs), int(c.genFrom)
		g.pc = uint32(f.savedSP)
		g.saveWith(f.withScopes)
		saved := g.vals[: n-from : n-from]
		kept := r.stack[f.base+from : f.base+n]
		regCopyWindow(saved, kept)
		if ups := f.openUpvalues; len(ups) != 0 || g.saved != nil {
			r.suspendGenUpvalues(g, ups, kept)
		}
		r.heap.ObjectBarrier(heap.Ref(g.self))
		g.delegating = sig.delegate
		g.state = genSuspendedYield
		v, raw = sig.value, sig.raw
		sig.value = Undefined
	} else {
		for _, u := range f.openUpvalues {
			r.closeUpval(u)
		}
		g.saved = nil
		g.state = genCompleted
		done = true
	}
	f.savedSP = 0
	f.args = nil
	f.detachSuspended()
	// The generator's frame and next's.
	r.frameDepth -= 2
	retPC, _ := r.nativePop(ctx, s.wb)
	caller := r.nativeTop(ctx.st, ctx)
	w := regAt(caller.c.code, retPC)
	caller.kept.pc = retPC + 1
	if w.Op() == bytecode.RCallMW {
		// A step next() made (genNext): its result, as next makes it, or
		// its throw at the call.
		if err != nil {
			return caller, caller.fail(err), w
		}
		if raw && v.IsObject() {
			caller.regs[w.B()] = v
		} else {
			caller.regs[w.B()] = Obj(r.iterResult(v, done))
		}
		return caller, retPC + 1, w
	}
	st := r.cursorOf(caller.regs[w.B()])
	if err == nil && raw && v.IsObject() {
		// A delegate's own result, which a yield* hands out as it is.
		res := v
		var d Value
		if d, err = r.getValueProp(res, atomDone); err == nil {
			if done = r.Truthy(d); !done {
				v, err = r.getValueProp(res, atomValue)
			}
		}
	}
	switch {
	case err != nil:
		st.done = true
		return caller, caller.fail(err), w
	case done:
		st.done, st.released = true, true // the loop's last read (loopEnded)
		return caller, retPC + 1 + int(w.SC()), w
	}
	caller.regs[w.A()] = v
	return caller, retPC + 1, w
}

// nativeClosure is closure_w as its native handler calls it, through
// callH with no exit: the top frame's closure made as rsClosureW makes
// it (regClosure), with no state of the frame's, which nothing it does
// reads. The handler stores it in R[A].
//
//go:nocheckptr
func nativeClosure(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) Value {
	if ctx.framed < ctx.depth {
		ctx.st.r.nativeMakeTop(ctx)
	}
	f := (*frame)(nativePtr(&ctx.nf))
	c := (*regCode)(nativePtr(&ctx.rc))
	f.pc = uint32(pc) + 1
	return Obj(ctx.st.r.regClosure(f, c, w, f.base-int(c.locals)))
}

// nativeClosureFn is nativeClosure's func value, whose address a
// context gives the code (closureFn), set by init: nativeClosure reaches
// newNativeCtx, which reads it.
var nativeClosureFn func(*[1 << 16]Value, bytecode.RInstr, int, *nativeCtx) Value

// nativeLit is new_object_lit and new_array_e as their native handler
// calls them, through callH with no exit, as closure_w's calls
// nativeClosure: the top frame's literal made into R[A] as
// rhNewObjectLit and rhNewArrayE make it, which throws nothing, runs no
// code and reads no state of the frame's but its closure, the context's,
// its code and registers: a frame Go has not made stays Go's to make.
//
//go:nocheckptr
func nativeLit(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) {
	cl := (*closure)(nativePtr(&ctx.cl))
	c := (*regCode)(nativePtr(&ctx.rc))
	k := regKept{pc: pc + 1}
	if w.Op() == bytecode.RNewObjectLit {
		ctx.st.r.regNewObjectLit(cl, c, &k, regs)
		return
	}
	ctx.st.r.regNewArrayE(cl, c, &k, regs)
}

// nativeLitFn is nativeLit's func value, set by init, as
// nativeClosureFn is.
var nativeLitFn func(*[1 << 16]Value, bytecode.RInstr, int, *nativeCtx)

//go:build !quickjs_jit || android || ios || !((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
)

// jitBuilt is false: the hooks it guards are compiled out, so the
// interpreter's code is what it is without the JIT.
const jitBuilt = false

type jitFields struct{}

// jitTestConfig is testConfig's for the JIT: nothing, without one.
type jitTestConfig struct{}

// jitBLTableOf keeps ctx's table: no baseline tier without the JIT.
func jitBLTableOf(ctx *nativeCtx, _ *closureCode) uintptr { return ctx.table }
func jitBLTierAt(bool) uintptr                            { return 0 }

// jitBLTierOn reports false: no baseline tier without the JIT.
func (*Runtime) jitBLTierOn() bool { return false }

// megaTables is the JIT's megamorphic cache: none is made without it.
type megaTables struct{}

func (*Runtime) jitMegaAway()            {}
func (*Runtime) jitStackRoom()           {}
func (*Runtime) jitMegaHold(*megaTables) {}
func (*Runtime) jitMegaClear()           {}

type jitCodeFields struct{}

// jitIdleKeep is nothing without the JIT, whose hooks jitBuilt compiles out.
type jitIdleKeep struct{}

// jitLimitLook lets go of nothing: a look without the JIT comes at each cycle.
func (*Runtime) jitLimitLook() bool { return false }

func (*idleKeep) jitNote(*Runtime, *closureCode) {}
func (*Runtime) jitIdleLook(*idleKeep)           {}
func (*closureCode) jitRanFrameless()            {}

type jitRealmFields struct{}

// elemsWatch is the no-elements protector, which only the JIT's code
// depends on: without it nothing is watched (objElemsWatched).
type elemsWatch struct{}

func (*elemsWatch) trace(*heap.Visitor) {}

// armElemsWatch watches nothing without the JIT.
func (*Runtime) armElemsWatch() {}

// globalCells is what compiled code took of a global object's bindings,
// which only the JIT's code does.
type globalCells struct{}

// armGlobalCells keeps no cells without the JIT.
func (*Runtime) armGlobalCells() {}

// globalWritten and the others are of no cells without the JIT.
func (*Runtime) globalWritten(Object, int32, Value) {}
func (*Runtime) globalRedefined(Object, int32)      {}
func (*Runtime) globalDeleted(Object, int32)        {}
func (*Runtime) globalVaries(Object, Atom) bool     { return true }
func (*Runtime) globalShadowed(Object, Atom)        {}
func (*Runtime) globalsShadowed(Object)             {}
func (*Runtime) checkGlobalCells(Object)            {}

// elemsBroken is never called without the JIT: nothing is watched.
func (r *Runtime) elemsBroken(Object) {}

// jitDeps is the code a dependency has, which only the JIT's code is:
// none without it (protoCell's deps).
type jitDeps struct{}

// insideDeps is the code that relies on a layout's objects having their
// values in them, which only the JIT's code does.
type insideDeps struct{}

// insideBroken is never called without the JIT: no layout has code.
func insideBroken[_ any](*shape) {}

// JITInsideCounts are none without the JIT.
func (*Runtime) JITInsideCounts() (relied, broken, direct, loaded uint64) { return }

// cellBroken is never called without the JIT: no cell has code.
func cellBroken[_ any](*jitDeps) {}

// jitBreaksCode reports no code broken without the JIT: there is none.
func (*Runtime) jitBreaksCode(Object) bool { return false }

// jitApartBreaks and jitAddApart report the same of a layout no code relies
// on.
func jitApartBreaks(*shape) bool                    { return false }
func (*Runtime) jitAddApart(Object, shapeEdge) bool { return false }

// The memory meter names these types; builds without the JIT have none.
type jitState struct{}
type jitEntry struct{}
type jitRegEntry struct{}
type jitBaseline struct{}

// jitCacheSeen is nothing: a cache keeps no shapes for a JIT there is not
// (propCache.seen).
type jitCacheSeen struct{}

func (*propPoly) hasSeen() bool { return false }

func (*propPoly) sweepSeenWeak(bool, func(heap.Ref) bool, func(heap.RecordTable, uint32) bool) bool {
	return false
}

func jitNoteSeen(p *propPoly, _, _ propCache) *propPoly { return p }

func (*propCache) jitNotePrimWrite() {}

func (*Runtime) jitNoteDeepAdd(*propCache, *shape, *shape, Object) {}

func (*Runtime) jitNoteDeepRead(*propCache, Object, Atom) {}
func (*Runtime) jitNoteChainRead(Object, Atom)            {}

func (*Runtime) jitNoteOwnAccessor(*propCache, Object, int32, bool) {}

func (*Runtime) recordJITStringIntrinsic(Object) {}
func (*Runtime) recordJITSubstrings()            {}

func (*Runtime) jitOn() bool { return false }

func (*Runtime) jitStackFrames(*stackWalk, int) {}

// jitCounting reports false: no JIT, no budgets.
func (*Runtime) jitCounting() bool { return false }

// regBigOf marks nothing: no JIT reads the marks. The slow paths call it
// only where jitOn, which is false here, as they call the rest of these
// JIT's hooks: none is ever called.
func (*Runtime) regBigOf(*regCode, int, Value, Value, Value) {}

func (*Runtime) regColdWrapJIT(*closure, *regCode, *regKept, bytecode.RInstr, Object, *funcData, bytecode.Op, Value, Value) {
}

func (st *regState) addMark(pc int, a, b Value, big bool) (Value, error) { return st.r.add(a, b) }
func (*regState) stringMark(int, Value, Value)                           {}
func (st *regState) addImmMark(pc int, op bytecode.Op, a Value, imm int32) (Value, error) {
	return st.r.regBinImm(op, a, imm)
}
func (st *regState) addPropMark(pc int, w bytecode.RInstr, obj, b Value) error {
	return st.r.regAddProp(st.cl, st.c, pc, w, obj, b)
}

// newRegCallsCounted is newRegCalls: there are no counts to make.
func (r *Runtime) newRegCallsCounted(cc *closureCode, n int) []regCallCache {
	return r.newRegCalls(cc, n)
}

// regGenCaught catches nothing: there is no native code to resume.
func (*Runtime) regGenCaught(*frame, *regCode) int { return 0 }

// regBackEdgeJIT is the jump: no JIT samples it.
func (*Runtime) regBackEdgeJIT(_ *regState, target int) int { return target }

// JITBaselineFirst and JITBaselineOnly are the baseline tier's process
// defaults (jit_baseline.go), which a build without the JIT has, and which
// change nothing there.
var JITBaselineFirst, JITBaselineOnly bool

// Typed code has no native code (jit_typed.go).
func (*Runtime) jitTypedLinked(*closure, *regCode) {}

func (*closureCode) jitCallFeedRefs(func(int, Object)) {}

func (*propPoly) seenRefs(func(Object)) {}

func (*propPoly) seenShapes(func(*shape)) {}
func (*propPoly) askSharedSeen()          {}

// Engine-heap GC tracing and weak sweeping hooks are no-ops without the JIT.
func (*shape) traceJIT(*heap.Visitor)                 {}
func (*Realm) traceJIT(*Runtime, *heap.Visitor)       {}
func (*closureCode) traceJIT(*Runtime, *heap.Visitor) {}
func (*closureCode) sweepJITWeak(bool, func(heap.Ref) bool, func(heap.RecordTable, uint32) bool) {
}
func (*closureCode) jitNamesTold(bool, func(heap.Ref) bool, func(heap.RecordTable, uint32) bool) {
}
func (*Runtime) checkCodeNames()                                    {}
func (*Runtime) traceJITRoots(*heap.Visitor)                        {}
func (*Runtime) traceJITKeptTemplates(_ *heap.Visitor, mark func()) { mark() }
func (*Runtime) jitDrainRest(*restLayout)                           {}
func (*Runtime) jitMajorStarts()                                    {}
func (*Runtime) traceJITFilled(*heap.Visitor, func(*shape))         {}
func (*closureCode) jitApart() bool                                 { return false }
func (*Runtime) jitLookPart(*heap.Visitor, bool) bool               { return false }
func (*Runtime) sweepJITWeak(bool, func(heap.Ref) bool)             {}
func (*Runtime) checkJITListed()                                    {}

// The register tier's hooks (jit_tier.go), which jitBuilt's false
// compiles out.
func (*Runtime) jitRegResumed(*closure, *regCode) {}
func (*Runtime) jitRegHas(*closure) bool          { return false }
func jitResumeSkipped(*closure) bool              { return false }

// compiledBelow reports whether compiled code is under way.
func (*Runtime) compiledBelow() bool { return false }

func (*Runtime) jitRegEnter(*frame, *closure, *regCode, int, int) (Value, error) {
	return Undefined, nil
}
func (*Runtime) jitRegEnterHolding(*frame, *closure, *regCode, int, int) (Value, error) {
	return Undefined, nil
}
func (*Runtime) jitRegScopedTier(*closure, *regCode)          {}
func (*Runtime) jitRegLoop(st *regState, target int) int      { return target }
func (*Runtime) jitAwaitResume(st *regState) int              { return st.kept.pc }
func (*Runtime) jitRegCountsMake(*closureCode, int)           {}
func (*Runtime) jitLatticeMake(*closureCode, *regCode)        {}
func (*closureCode) jitRegUncount(int)                        {}
func (*Runtime) jitRegApplyMet(*frame, *regCode, int, Object) {}
func (*Runtime) jitNoteCallFeed(*closure, *regCode, int, *regCallCache, Object, *closure, bool, bool) {
}
func (*Runtime) jitNoteCallMet(*frame, *regCode, bytecode.RInstr, int, *regCallCache, Object) {}
func (*Runtime) jitNoteCallThrough(*[1 << 16]Value, bytecode.RInstr, int, *regState, *regCallCache) int {
	return 0
}
func (*Runtime) jitNoteCallKind(*closure, *regCode, int, *regCallCache, Object, *closure, uint8, bool) {
}

func regGenNative(*bytecode.Function, *regCode) bool { return false }

func (*Runtime) jitRegExpNative(*regexp.Regexp) {}
func (*Runtime) jitRecordObjectValueOf(Object)  {}

// JITStats is zero: a build without the JIT runs none of it.
func (*Runtime) JITStats() JITStats { return JITStats{} }

// SetJITWarmUp does nothing: there is no JIT to warm up.
func (*Runtime) SetJITWarmUp(int, int) {}

// SetJITBackground does nothing: there is no JIT to compile in the
// background.
func (*Runtime) SetJITBackground(bool) {}

// SetJITBackgroundAuto does nothing: there is no JIT to compile in the
// background.
func (*Runtime) SetJITBackgroundAuto() {}

// SetJITBaselineFirst does nothing: there is no JIT to give code.
func (*Runtime) SetJITBaselineFirst(bool) {}

// SetJITBaselineStress does nothing: there is no baseline code.
func (*Runtime) SetJITBaselineStress(int32) {}

// BaselineFrames is 0: there is no baseline code.
func (*Runtime) BaselineFrames() (int, bool) { return 0, false }

// JITBackground is false: there is no JIT to compile in the background.
func (*Runtime) JITBackground() bool      { return false }
func (*Runtime) JITBaselineEnabled() bool { return false }

func (*Runtime) initJIT(bool, int64, bool) {}
func (*Runtime) releaseJIT() bool          { return false }
func (*Runtime) leaveJIT()                 {}

// jitMeterValues counts nothing: no native code holds values.
func (*Runtime) jitMeterValues(*memoryMeter) {}

// meterActiveStack walks the active ValueStack for the memory meter.
func (r *Runtime) meterActiveStack(m *memoryMeter) {
	m.valueSlice(r.stack[:r.stackTop], false)
}

// jitWindows finds none: there is no optimized code to have a frame.
func (*Runtime) jitWindows() (native func(*frame, int) bool, ok bool) {
	return func(*frame, int) bool { return false }, true
}

// jitTopPutOff is 0: no native code puts a built-in's frame off.
func (*Runtime) jitTopPutOff() Object { return 0 }

// frameAt is the frame at a depth, counting from the bottom: no native
// code puts one off (jit_lazyframes.go's has them made first).
func (r *Runtime) frameAt(i int) *frame {
	u := uint(i)
	return &r.frames[u/frameBlockSize][u%frameBlockSize]
}

// regTickRet counts nothing: there is no budget.
func regTickRet(*closureCode, int64) {}

// blTick counts nothing: there is no baseline tier.
func (*Runtime) blTick(*closureCode, int64) {}

// jitBLDrainDue asks for nothing: there is no baseline tier.
func (*Runtime) jitBLDrainDue() {}

// JITBreakReport is empty: there is no JIT.
func JITBreakReport() (report string, ok bool) { return "", true }

// jitBreakPolled and the others break nothing: there is no JIT.
func (*Runtime) jitBreakPolled()   {}
func (*Runtime) jitBreakMarked()   {}
func (*Runtime) jitBreakHold(bool) {}

func (cb *regCallback) poll() error { return cb.r.checkInterruptNow() }

// regTickTail counts nothing: there is no budget.
func (*Runtime) regTickTail(*closureCode)        {}
func (*Runtime) regTickTailAt(*closureCode, int) {}

// regNewRan notes nothing: there is no call feedback.
func (*Runtime) regNewRan(*closure, *regCode, uint16) {}

// regNewMet notes nothing: there is no call feedback.
// jitCodeKept has nothing learn again.
func (*Runtime) jitCodeKept(*closure) {}

func (*Runtime) regNewMet(*closure, *regCode, uint16, Object) {}

func (*Runtime) regNewMeets(*closure, *regCode, uint16, Value) bool { return false }

// regTailRan notes nothing: there is no call feedback.
func (*Runtime) regTailRan(*closure, *regCode, bytecode.RInstr) {}

// regEdgeTick counts nothing: there is no budget.
func regEdgeTick(*regState, int32) {}

// regEdgesOff counts nothing: there is no budget.
func regEdgesOff(*closure) {}

// jitRegSlowEntered reports nothing: there is no code.
func jitRegSlowEntered(*closure) bool { return false }

// jitRegCode and jitRegDeclines answer nothing: there is no code.
func jitRegCode(*closure) *jitRegEntry { return nil }

func (*Runtime) jitRegDeclines(*jitRegEntry, uint64) bool { return false }

func (*Runtime) jitCallbackDeclined(*regCallback) bool { return false }

func (*regCallback) jitDeclinesMade() {}

// jitBLTypedCompile makes nothing: no baseline tier without the JIT.
func (*Runtime) jitBLTypedCompile(_, _ *closure, _ *regCode) bool { return false }

// jitBridgeLink is nothing: no optimized code to enter.
func (r *Runtime) jitBridgeLink(*closure, *regCode) {}

// JITBridgeCounts is none: no JIT.
func (r *Runtime) JITBridgeCounts() (ins, noContext, goNoContext uint64) { return 0, 0, 0 }

// JITBridgeNewToGo is none: no JIT.
func (r *Runtime) JITBridgeNewToGo() uint64 { return 0 }

// JITInCounts is none: no JIT.
func (r *Runtime) JITInCounts() (ins, fallbacks, attaches, regions uint64) { return 0, 0, 0, 0 }

// JITLinkCounts is the JIT's linkIn counts: none without the JIT.
func (r *Runtime) JITLinkCounts() (ins, tails, ends uint64) { return 0, 0, 0 }

// JITTailGiven is none: no JIT.
func (r *Runtime) JITTailGiven() uint64 { return 0 }

// JITInlineDueNow is none: no JIT.
func (r *Runtime) JITInlineDueNow() uint64 { return 0 }

// JITInRebinds is none: no JIT.
func (r *Runtime) JITInRebinds() (rebinds, depthOff uint64) { return 0, 0 }

// JITInRefusals is none: no JIT.
func (r *Runtime) JITInRefusals() map[string]uint64 { return nil }

// JITBridgeOff is the JIT build's switch, which nothing reads here.
var JITBridgeOff bool

// jitNoteCall, jitNoteThrough and jitNoteCallback name nothing: no JIT,
// no census of its entries.
func (*Runtime) jitNoteCall(*closure) {}

func (*Runtime) jitNoteThrough(*closure) {}

func (*Runtime) jitNoteCallback(*closure) {}

func (*Runtime) jitNoteDone() {}

// JITGoEntries is none: no JIT.
func (r *Runtime) JITGoEntries() map[string]uint64 { return nil }

// JITBridgeTakes is none: no JIT.
func (r *Runtime) JITBridgeTakes() (atCall, atExit uint64) { return 0, 0 }

// jitLevelsRecord: no frame record of a call of optimized code's.
func jitLevelsRecord(uintptr) bool { return false }

// jitInEnd ends nothing: no level's callee is run by the handlers
// without the JIT.
func (r *Runtime) jitInEnd(*regState, *nativeCtx, *frame, uint8, int, Value) (Value, bool) {
	return Undefined, true
}

// jitLevelEnd ends nothing: no level Go unwinds is a frame of the native
// loop without the JIT.
func (r *Runtime) jitLevelEnd(*regState, *nativeCtx, Value) (Value, bool) {
	return Undefined, true
}

// JITUnwoundLevels is none: no JIT.
func (r *Runtime) JITUnwoundLevels() (finished, resumed uint64) { return 0, 0 }

// JITLoopRuns is none: no JIT.
func (r *Runtime) JITLoopRuns() uint64 { return 0 }

// JITLoopUnneeded is none: no JIT.
func (r *Runtime) JITLoopUnneeded() uint64 { return 0 }

// JITLoopRunsBy is none: no JIT.
func (r *Runtime) JITLoopRunsBy() map[string]uint64 { return nil }

// JITSlowJudged is none: no JIT.
func (r *Runtime) JITTopDeopts() uint64 { return 0 }

// JITSlowJudged is none: no JIT.
func (r *Runtime) JITSlowJudged() (byStretches, byCallers uint64) { return 0, 0 }

// JITUnnamedLevels is none: no JIT.
func (r *Runtime) JITUnnamedLevels() uint64 { return 0 }

// JITNoEntryRefusals is none: no JIT.
func (r *Runtime) JITNoEntryRefusals() uint64 { return 0 }

// jitScopeChanged changes nothing: no contexts share a scope without the
// JIT.
func (r *Runtime) jitScopeChanged(*Realm) {}

// jitLoopPasses is -1: no loop is native code's.
func (*Realm) jitLoopPasses(Object) int { return -1 }

// CrashJITForTest does nothing without the JIT, which crashes nothing.
func (r *Runtime) CrashJITForTest() {}

// JITCrash is a crash of a compiler of the JIT's, which there is none of
// without it.
type JITCrash struct {
	_                  [0]func()
	Tier, Name, Script string
	Line, Column       int
	Message, Stack     string
	Count              int
}

// JITCrashes is none without the JIT.
func (r *Runtime) JITCrashes() (int, []JITCrash) { return 0, nil }

// JITCrashesAtEnd is none without the JIT.
func (r *Runtime) JITCrashesAtEnd() (int, []JITCrash) { return 0, nil }

// jitSweepNote tells no test anything: no JIT.
func (r *Runtime) jitSweepNote(int) {}

// jitICChanged notes nothing without the JIT.
func (r *Runtime) jitICChanged(*closure, uint32) {}

func (r *Runtime) jitRegExpLayoutKept() {}

// jitLearnsNow is 0: nothing learns for a JIT there is not.
func (*Runtime) jitLearnsNow() uint32 { return 0 }

// jitLearnsBack does nothing without the JIT.
func (*Runtime) jitLearnsBack(uint32) {}

// siteLearned counts nothing without the JIT.
func (*closureCode) siteLearned(*propCache, siteHeld) {}

// jitCacheLearned counts nothing without the JIT.
func (*Runtime) jitCacheLearned() {}

// jitHeld is nothing: no mark counts what a cache holds without the JIT.
type jitHeld struct{}

func jitHeldOf(*propCache, *jitHeld)               {}
func (*Runtime) jitCountHeld(*propCache, *jitHeld) {}

func (cc *closureCode) traceCallFeed(*heap.Visitor) {}

func (cc *closureCode) forgetHint() {}

// jitFillCache and jitFillKeyed are never called without the JIT
// (fillCache, fillKeyed).
func (*Runtime) jitFillCache(c *propCache, n propCache, jit bool) { c.refill(n, jit) }
func (*Runtime) jitFillKeyed(c *propCache, n propCache)           { c.refillKeyed(n) }

// jitShapeTableGrew has no context to tell without the JIT.
func (*Runtime) jitShapeTableGrew() {}

func (*Runtime) jitElemWroteSeen(*closure, int, Value, Value, Value) {}

func (*Runtime) jitElemUpdateSeen(*closure, int, Value) {}

// randomCell is nothing without the JIT: no code draws from Math.random's
// cache itself.
type randomCell struct{}

// jitRandomSourced has no code to invalidate without the JIT.
func jitRandomSourced(*mathRandom) {}

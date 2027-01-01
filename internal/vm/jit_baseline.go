//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"cmp"
	"math"
	"slices"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/baseline"
	"github.com/go-quickjs/go-quickjs/internal/spanclock"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// The baseline tier (internal/jit/README.md, "The baseline tier"): a
// template's register code compiled to machine code that does what the
// feedback dispatcher's handlers do, instruction by instruction, with no
// dispatch between them. Each instruction of an operation the compiler owns
// (internal/jit/baseline) is its template's code; every other's enters its
// handler, which goes on in baseline code through the baseline table's resume
// stub (nativegen's bltable.go). The code runs on
// the interpreter's frame, its pinned registers and its context: a frame
// whose template has baseline code runs in it from its next dispatch on,
// wherever that dispatch is -- a call's entry, a return, the end of an
// exit to Go, a back edge -- since the table the frame dispatches through
// is the baseline table there (nativeSetTop, and the feedback variant's
// returns and back edges), whose every operation's entry finds the
// instruction's code by the template's pc map (jitBLMap).

// jitBaseline is a function's baseline code: its register code's, in a
// runtime, which every template of the function runs (blGive); V8-like:
// Sparkplug's code is its SharedFunctionInfo's. What a template has of its
// own the code reads through the context's closure code as it runs
// (baseline.Template's Shared).
type jitBaseline struct {
	// code is the code placed in the runtime's arena.
	code *jit.RawCode
	// pcmap is the pc map the resume stub reads (closureCode's jitBLMap):
	// the code's address in its first two words, then each instruction's
	// offset in the code.
	pcmap []uint32
	// insns is how many register instructions it compiled, bytes how
	// many bytes of code it holds.
	insns, bytes int
	// lattice is the compiling template's operand lattice as the compile
	// read it, whose bits the code's guards take as recorded: ORed into
	// the lattice of each template given the code (blGive). icSites,
	// consts, epochs and counts are how many cache entries, constants,
	// global sites' epochs and counts the code reads of a template.
	lattice                         []uint8
	icSites, consts, epochs, counts int
}

// JITBaselineFirst gives every template baseline code at its function's
// first run, in a runtime that runs the JIT: a tool's switch, the
// process's default for its runs (v8bench's -jitbaseline,
// -conformance.baseline). A test sets its runtimes' (jitTestConfig's
// baselineFirst).
var JITBaselineFirst bool

// SetJITBaselineFirst, where on, gives every template of the runtime
// baseline code at its function's first run, the optimizing tier
// compiling nothing: the runtime's own JITBaselineFirst and
// JITBaselineOnly, which the test262 runner's -conformance.baseline sets on
// each runtime it makes before it runs any code.
func (r *Runtime) SetJITBaselineFirst(on bool) {
	r.jitTest.baselineFirst, r.jitTest.baselineOnly = on, on
	r.jitFeed = r.jitEnabled && !JITBaselineOnly && !on
	if s := r.jit; s != nil {
		s.blFirst, s.blOnly = on || JITBaselineFirst, on || JITBaselineOnly
		r.blDuePoll = math.MaxInt64
		if s.blOnly {
			r.blDuePoll = 1
		}
	}
}

// SetJITBaselineStress has every nth instruction of the baseline code compiled
// from now on run by its handler, QJS_BLSTRESS of the runtime's own.
func (r *Runtime) SetJITBaselineStress(n int32) { r.jitTest.blStress = n }

// BaselineFrames is how many of the frames under way are of functions that have
// baseline code, and whether any can: the handlers of the Go table run none.
func (r *Runtime) BaselineFrames() (n int, can bool) {
	for i := range r.frameDepth {
		if cl := r.frameAt(i).cl; cl != nil && cl.closureCode != nil && cl.closureCode.jitBLMap != 0 {
			n++
		}
	}
	return n, r.jitBaseline && r.runNative
}

// blAdopt gives cc, a template of c's function whose code is not the
// baseline tier's yet, the function's baseline code where the runtime has
// made it, as a closure of a function whose SharedFunctionInfo has
// Sparkplug code runs it in V8: a program run again, or a function's
// closures made anew, compile nothing. It reports whether it did.
func (r *Runtime) blAdopt(cc *closureCode, c *regCode) bool {
	s := r.jit
	if s == nil || len(s.blCodes) == 0 || cc.jitBL != nil {
		return false
	}
	if _, ok := s.blAt[uintptr(unsafe.Pointer(c))]; !ok {
		return false
	}
	u := s.blCodes[weak.Make(c)]
	return u != nil && r.blGive(cc, c, u)
}

// blGive gives cc, a template of c's function, the function's baseline
// code u: what the code reads of a template made where cc has none yet --
// its counts, its global sites' epochs, its lattice -- and the compile's
// lattice's bits ORed into its own, which the code's guards take as
// recorded (V8-like: Sparkplug code records feedback at every site, this
// code at the sites whose feedback the compile had not met). It reports
// whether it did: not where cc's tables are not those the code reads.
func (r *Runtime) blGive(cc *closureCode, c *regCode, u *blUse) bool {
	b := u.b
	if r.heap.Poisons() && !slices.Equal(cc.names, u.names) {
		panic("vm: a function's code is given to a template whose names have other numbers than the code's")
	}
	n := len(c.rc.Code)
	if b == nil || len(cc.ic) < b.icSites || len(cc.consts) < b.consts {
		return false
	}
	if b.counts > 0 {
		r.jitRegCountsMake(cc, c.rc.CallSites)
		if len(cc.jitRegCounts) < b.counts {
			return false
		}
	}
	if len(cc.regEpochs) < b.epochs {
		// Zero, an epoch never current: the sites' handlers fill them.
		r.newRegEpochs(cc, max(b.epochs, len(cc.ic)))
	}
	if cc.jitRegOps == nil {
		cc.jitRegOps = make([]uint8, n+2)
	}
	if len(cc.jitRegOps) < n+2 {
		return false
	}
	if cc.jitBL != b {
		ops := cc.jitRegOps[:n]
		for i, bits := range b.lattice[:min(n, len(b.lattice))] {
			ops[i] |= bits
		}
	}
	cc.jitBL = b
	cc.jitBLMap = uintptr(unsafe.Pointer(&b.pcmap[0]))
	cc.jitBLEntry = uintptr(b.code.Base()) + uintptr(b.pcmap[2])
	if nativeBaselineTable != 0 {
		cc.jitBLOff = nativeBaselineTable - nativeFeedback.addr
	}
	// Its budget counted no more.
	cc.blLeft = 0
	if len(u.users) == cap(u.users) {
		// The templates collected let go of before the slice grows.
		u.users = slices.DeleteFunc(u.users, func(k weak.Pointer[closureCode]) bool { return k.Value() == nil })
	}
	u.users = append(u.users, weak.Make(cc))
	return true
}

// JITBaselineOnly keeps the optimizing tier from compiling, in a runtime
// that runs the JIT, so that its code is the interpreter's and the
// baseline tier's alone: a tool's switch (v8bench's -jitbaselineonly),
// which the baseline tier's gate measures with.
var JITBaselineOnly bool

// JITBaselineHook, where set, is called with each template's baseline
// code as it is placed: its address and length, the start of its cold
// part, and each instruction's operation and offset in it (a tool's,
// v8bench's -jitbaselinecode, for joining a profile's samples with the
// operations whose code they fell in).
var JITBaselineHook func(base uintptr, size, cold int, ops []bytecode.ROp, offs []uint32, coldAt []uint32, coldTags []string)

// JITBaselineCount has the baseline compiles of every runtime count, in
// its JIT's state, each owned instruction's misses into its handler and each
// run of an instruction its handler runs, by operation (JITBaselineStats): a
// tool's switch (v8bench's -jitbaselinecount), which adds a count to each.
var JITBaselineCount bool

// JITBaselineStats is what the baseline tier did in a runtime: the
// templates it compiled, their register instructions and of those how many
// the compiler owns, the bytes of code and maps it holds, the time its compiles
// took, and, where JITBaselineCount counted them, by operation, the owned
// instructions' misses and the runs of instructions their handlers run.
type JITBaselineStats struct {
	Compiles, Insns, Owned, Bytes int
	Time                          time.Duration
	// BgTime is the background workers' time (Time is the runtime's
	// goroutine's).
	BgTime time.Duration
	// Dues counts the templates' budget checks, BgCompiles the compiles
	// made in the background.
	Dues, BgCompiles int
	// ZoneGrows counts the buffers the compiles grew within their zones
	// past what they reserved: a sign the reservation is too small, which
	// costs a copy, not memory of the Go heap; Outgrown the compiles whose
	// assembler's buffer outgrew the room made for its next piece and was
	// made again in the Go heap, which none should be.
	ZoneGrows, Outgrown int
	Misses, HandlerRuns [256]uint64
	// EntryFails counts the entries whose loads found a slot their block
	// holds no number, the instruction run by its handler.
	EntryFails uint64
	// Phases is the runtime goroutine's compile time by part: the input
	// copied from the template (jitBLInput), the compile with its code's
	// copy, the placing in the arena, and the install.
	Phases [4]time.Duration
}

// JITBaselineStats is what r's baseline tier did.
func (r *Runtime) JITBaselineStats() JITBaselineStats {
	if r.jit == nil {
		return JITBaselineStats{}
	}
	s := r.jit
	return JITBaselineStats{Compiles: s.blCompiles, Insns: s.blInsns, Owned: s.blOwnedInsns, Bytes: s.blBytes,
		Time: s.blTime, BgTime: s.blBgTime, Dues: s.blDues, BgCompiles: s.blBgCompiles, ZoneGrows: s.blZoneGrows, Outgrown: s.blOutgrown, Misses: s.blMisses, HandlerRuns: s.blRuns, EntryFails: s.blEntryFails, Phases: s.blPhases}
}

// jitBLFirstRun is the baseline tier's hook at a template's first run
// (regExtend, through jitLatticeMake): its baseline code made where the
// runtime gives every template some at once.
func (r *Runtime) jitBLFirstRun(cc *closureCode, c *regCode) {
	if !r.jitEnabled || !r.runNative || c.typed {
		return
	}
	s := r.jit
	if s == nil {
		// No state made for the tier where it is off, which a runtime
		// that never compiles would otherwise hold.
		t := &r.jitTest
		if !JITBaselineFirst && !JITBaselineOnly && !JITBaselineTier && !r.jitBaseline && !t.baselineFirst && !t.baselineOnly && !t.baselineTier {
			return
		}
		s = r.jitState()
	}
	s.blOnly = s.blOnly || JITBaselineOnly
	s.blTier = s.blTier || JITBaselineTier || r.jitBaseline
	r.blDuePoll = math.MaxInt64
	if s.blOnly {
		r.blDuePoll = 1
	}
	if s.blOnly {
		// The optimizing tier compiles nothing: no budget of its counted,
		// no call of the template sent to Go for one (jitRegCallTier's
		// refusal, made here at once).
		cc.jitRegRefused = true
		cc.jitRegTick, cc.jitRegTickSet = math.MaxInt64, math.MaxInt64
		cc.jitRegEdges, cc.jitRegEdgesSet = math.MaxInt64, math.MaxInt64
	}
	if r.blAdopt(cc, c) {
		return
	}
	if s.blTier {
		// The baseline tier's budget: its runs' 8 and its loops' 8 times
		// its length of work (V8-like: V8's invocation count for feedback
		// allocation, 8, starts Sparkplug's compile), counted by the
		// handlers apart from the optimizing tier's (blLeft).
		blArm(cc, c)
	}
	if (s.blFirst || JITBaselineFirst) && cc.jitBL == nil {
		if cc.jitRegOps == nil {
			cc.jitRegOps = make([]uint8, len(c.rc.Code)+2)
		}
		r.jitBLCompile(cc, c)
	}
}

// jitBLRuns is the baseline tier's budget, in its function's runs:
// V8's invocation_count_for_feedback_allocation, 8, the point at which a
// function's feedback vector is made and Sparkplug's compile of it asked
// for. Where the optimizing tier runs too, its budget is counted beside
// this one, unchanged: each in a word of its own (blLeft, jitRegTick).
const jitBLRuns = 8

// jitBLWork is the baseline tier's budget of register code c, in work:
// jitBLRuns runs of the work of one that returns at its end (regWork),
// which its returns charge (blTick) as they charge the optimizing tier's.
func jitBLWork(c *regCode) int64 { return jitBLRuns * regWork(c) }

// JITBaselineTier compiles each template to baseline code once it has
// spent jitBLRuns runs of its length, in its runs or its loops: alone in a
// runtime whose optimizing tier is off (JITBaselineOnly), or beside the
// optimizing tier, whose budget is counted as without it (blLeft): a
// tool's switch for every runtime of the process (v8bench's
// -jitbaselineonly). Each runtime runs the tier by default
// (Config.JITNoBaseline).
var JITBaselineTier bool

// JITBaselineEnabled reports whether the runtime runs the baseline tier
// beside the optimizing one (Config.JITNoBaseline, quickjs's
// WithJITBaseline).
func (r *Runtime) JITBaselineEnabled() bool { return r.jitBaseline }

// jitBLTierOn reports whether the runtime's templates are given baseline
// code at their budget point.
func (r *Runtime) jitBLTierOn() bool { return r.jit != nil && r.jit.blTier }

// blDueRoom is how many templates the handlers note as due (blDue)
// between two of Go's stops; a template past it comes due again after
// blDueRetry more work.
const (
	blDueRoom  = 32
	blDueRetry = 64
)

// blArm arms cc's count of the baseline tier's budget of its code c
// (closureCode's blLeft): the add that spends jitBLWork(c) overflows.
func blArm(cc *closureCode, c *regCode) {
	cc.blLeft = math.MaxInt64 - jitBLWork(c) + 1
}

// blTick counts work of cc's baseline budget in the Go table (and where Go
// ends a run the handlers do not, in regTickTail), as
// the feedback dispatcher's returns and back edges count it (nativegen's
// feedback.go): the add that overflows notes the template as due.
func (r *Runtime) blTick(cc *closureCode, work int64) {
	if cc == nil {
		return
	}
	n := cc.blLeft + work
	spent := n < cc.blLeft
	cc.blLeft = n
	if spent {
		r.blDueAdd(cc)
	}
}

// blDueAdd notes cc as due (blDue), as the handlers' routine does; where
// the ring is full, its count comes due again after blDueRetry more work.
// Either way Go's next poll reads the ring.
func (r *Runtime) blDueAdd(cc *closureCode) {
	if r.blDueN < len(r.blDue) {
		r.blDue[r.blDueN] = cc
		r.blDueN++
	} else {
		cc.blLeft = math.MaxInt64 - blDueRetry + 1
	}
	if r.blDuePoll == 1 {
		// The next back edge's check and the next call's poll read the
		// ring.
		r.setBackEdges(1)
		r.callsWithin(1)
	}
}

// blDrain asks for the code of every template noted as due (blDue), at a
// stop of Go's: a check of the optimizing tier's, an interrupt poll, a
// return to the host.
func (r *Runtime) blDrain() {
	n := r.blDueN
	r.blDueN = 0
	for i := range n {
		cc := r.blDue[i]
		r.blDue[i] = nil
		if cc != nil {
			r.blDueOf(cc)
		}
	}
}

// jitBLDrainDue is blDrain where any template is due: the interrupt
// poll's (checkInterruptNow).
func (r *Runtime) jitBLDrainDue() {
	if r.blDueN != 0 {
		r.blDrain()
	}
}

// poll checks for an interrupt and for a kept callback's baseline code.
// A callback whose optimized entry was too slow runs in the handlers
// without the optimizing tier's checks. Count the waiting template
// towards its batch here instead. The poll may have installed code,
// so resolve the callback's dispatch table again on its next entry.
func (cb *regCallback) poll() error {
	r := cb.r
	if err := r.checkInterruptNow(); err != nil || cb.st == nil {
		return err
	}
	cc := cb.cl.closureCode
	if cc.blLeft < 0 && cc.jitBL == nil && jitRegSlowEntered(cb.cl) {
		r.blDueOf(cc)
	}
	cb.set = nil
	return nil
}

// blDueOf is the baseline tier's ask for cc's code, its budget spent: the
// function's code where the runtime has it (blAdopt), else the template
// queued for its batch (jitBLEnqueue). With the tier alone, a template
// still waiting for its batch comes due again after as much work again,
// which counts towards the batch once more.
func (r *Runtime) blDueOf(cc *closureCode) {
	if cc.jitBLTypedMap == 0 && r.blTypedDueOf(cc) {
		// Its typed code's, let go of and asked for by its next call.
		return
	}
	c := cc.reg
	if c == nil || c.typed || cc.jitBL != nil || !r.jitEnabled || !r.runNative {
		return
	}
	s := r.jitState()
	s.blDues++
	if cc.jitRegOps == nil {
		// The lattice, where the template's first run made none.
		cc.jitRegOps = make([]uint8, len(c.rc.Code)+2)
	}
	if r.blAdopt(cc, c) {
		return
	}
	r.jitBLEnqueue(cc, c)
	if cc.jitBL == nil && s.blOnly {
		// With the tier alone, due again after as much work again, which
		// counts towards the batch once more. Beside the optimizing tier,
		// counted no more: the batch fills with other templates' asks.
		blArm(cc, c)
	}
}

// jitBLTableOf is the table a frame of cc's template dispatches through in
// ctx: past the context's own, the feedback dispatcher's or typed code's, by
// what the template keeps for its tier (jitBLOff, jitBLTypedOff), at ctx's
// tierAt -- its baseline table where it has baseline code. It is inlined
// into every entry of the handlers (nativeSetTop).
func jitBLTableOf(ctx *nativeCtx, cc *closureCode) uintptr {
	return ctx.disp.addr + *(*uintptr)(unsafe.Add(unsafe.Pointer(cc), ctx.tierAt))
}

// jitBLTierAt is where a closureCode keeps the word a context reads
// (nativeCtx's tierAt): typed code's, or ordinary code's.
func jitBLTierAt(typed bool) uintptr {
	if typed {
		return unsafe.Offsetof(closureCode{}.jitBLTypedOff)
	}
	return unsafe.Offsetof(closureCode{}.jitBLOff)
}

// blTypedOffSet writes cc's jitBLTypedOff by its map, just written.
func blTypedOffSet(cc *closureCode) {
	cc.jitBLTypedOff = 0
	if cc.jitBLTypedMap != 0 && nativeTypedBaselineTable != 0 {
		cc.jitBLTypedOff = nativeTypedBaselineTable - nativeTyped.addr
	}
}

// blHandlerSlot is the baseline table's slot of op's feedback handler
// (nativegen's blSlotHandler): past the feedback table's slots.
func blHandlerSlot(op bytecode.ROp) int32 {
	return int32(blHandlerBase + int(op))
}

// jitBLClock is the clock the baseline compiles are timed by: the
// runner's (JITCompileClock), or spanclock's.
func jitBLClock() func() time.Duration {
	if c := JITCompileClock; c != nil {
		return c
	}
	return spanclock.Now
}

// blTypedUse is a typed code's baseline code and the templates given it,
// the linked closure's and its twin's (jitBLTypedCompile): when it was
// last seen used -- the flush's tick and the cache's epoch -- the order
// it was made in, its typed register code (held weakly, so a collected
// module's code is given back as the tier next looks), the code, its
// templates, the closures it was made for, which a compile again is for
// (blTypedDueOf), and its index in jitState.blTypedCodes. Its code let go
// of while the module lives, the entry stays, dropped, with no code, until
// the code is made again; waiting marks one whose compile again found no
// room, which the next code let go of hands back (blTypedRequeue).
type blTypedUse struct {
	tick, epoch, serial uint64
	rc                  weak.Pointer[regCode]
	b                   *jitBaseline
	users               [2]weak.Pointer[closureCode]
	cls                 [2]weak.Pointer[closure]
	idx                 int
	dropped, waiting    bool
	_                   [0]func()
}

// blOnStack reports whether an address in baseline code b is held that Go
// returns to: by a frame's record, where a call the code made, whose callee
// has not returned, returns into it (the owned calls' continuations), or by
// a native context, where the code waits for a call of Go it makes with no
// exit (nativeCtx's after). Such code is kept -- its template's reference to
// it, which its pages' cleanup waits on, and so the code itself -- by every
// way the tier lets code go (the flush, makeRoom's victims, the drops of a
// typed layout's code and of dead code). A record's return address is the
// word of the register four below a window (bytecode.RFrameRecRegs); every
// word of the stack in use is looked at, a number that happens to fall in the code's
// range keeping it a while longer, which is harmless. A context's is that of
// the call under way: the code clears it as it goes on, and each run under
// the call, which may be a script's -- a getter's, a proxy's trap's, a
// valueOf's -- has a context of its own.
//
// Under a look at all the baseline code (blLookBegin) the second question
// has the stack and the contexts read once for all that follow
// (blReadHeld): the stack may be the whole of its limit, and the codes
// thousands. The first is answered as one alone is, by a read that ends at
// the first word found.
func (s *jitState) blOnStack(b *jitBaseline) bool {
	if b == nil || s.rt == nil || b.code == nil {
		return false
	}
	lo := uint64(b.code.Base())
	hi := lo + uint64(b.bytes)
	h := &s.blHeld
	if h.under && h.asked && !h.known {
		s.blReadHeld()
	}
	h.asked = h.under
	if !h.known || lo < h.lo || hi > h.hi {
		held, words := s.blHolds(lo, hi)
		h.words += uint64(words)
		return held
	}
	i, _ := slices.BinarySearch(h.addrs, lo)
	held := i < len(h.addrs) && h.addrs[i] < hi
	if blHeldCheck != nil {
		blHeldCheck(s, lo, hi, held)
	}
	return held
}

// blHeldLook is what a look at all the baseline code knows of what is held
// (blOnStack): under says one is under way, asked that it has asked of a
// code, known that it has read the stack and the contexts, and addrs are
// the words found there from lo to hi, the range all the baseline code
// lies in, sorted, each once. words counts the stack's words ever read for
// the question.
type blHeldLook struct {
	under, asked, known bool
	lo, hi              uint64
	addrs               []uint64
	words               uint64
}

// blHeldCheck, set in the verifier's build, panics unless held is what a
// fresh read of the stack and the contexts says of the code from lo to hi.
var blHeldCheck func(s *jitState, lo, hi uint64, held bool)

// blLookBegin begins a look at all the baseline code, which blLookEnd ends
// however the look does, given what this answers: false under another
// look, which ends itself. A look only lets go of code. It runs no script,
// makes no code and pushes no frame, so that nothing comes to be held
// between its read of the stack and its last question.
func (s *jitState) blLookBegin() bool {
	if s.blHeld.under {
		return false
	}
	s.blHeld.under = true
	return true
}

// blLookEnd ends the look own says blLookBegin began, and drops what it
// read: a question after it is answered by the stack as it is then.
func (s *jitState) blLookEnd(own bool) {
	if !own {
		return
	}
	h := &s.blHeld
	h.under, h.asked, h.known, h.lo, h.hi = false, false, false, 0, 0
	if h.addrs = h.addrs[:0]; cap(h.addrs) > blHeldKeep {
		h.addrs = nil
	}
}

// blHeldKeep is how many addresses' room a look leaves the next.
const blHeldKeep = 1024

// blReadHeld reads, for the look under way, the stack in use and the
// native contexts.
func (s *jitState) blReadHeld() {
	r, h := s.rt, &s.blHeld
	h.lo, h.hi = math.MaxUint64, 0
	in := func(b *jitBaseline) {
		if b != nil && b.code != nil {
			lo := uint64(b.code.Base())
			h.lo, h.hi = min(h.lo, lo), max(h.hi, lo+uint64(b.bytes))
		}
	}
	for _, u := range s.blCodes {
		in(u.b)
	}
	for _, u := range s.blTypedCodes {
		in(u.b)
	}
	lo, hi, last, addrs := h.lo, h.hi, uint64(0), h.addrs[:0]
	n := s.blStackWords()
	for i := range n {
		// A recursion's records mostly hold one address.
		if w := uint64(r.stack[i]); w >= lo && w < hi && w != last {
			addrs, last = append(addrs, w), w
		}
	}
	for _, c := range r.nativeCtxs {
		if w := uint64(c.after); w >= lo && w < hi {
			addrs = append(addrs, w)
		}
	}
	slices.Sort(addrs)
	h.addrs, h.known = slices.Compact(addrs), true
	h.words += uint64(n)
}

// blStackWords is how many of the stack's words a read of what is held
// looks at: those in use this turn, a record's past them.
func (s *jitState) blStackWords() int {
	r := s.rt
	return min(max(r.stackHigh, r.stackTop)+bytecode.RFrameRecRegs+1, len(r.stack))
}

// blHolds reports whether a word of the stack or a native context's address
// lies from lo to hi, and how many of the stack's words it read.
func (s *jitState) blHolds(lo, hi uint64) (held bool, words int) {
	r, n := s.rt, s.blStackWords()
	for i := range n {
		if w := uint64(r.stack[i]); w >= lo && w < hi {
			return true, i + 1
		}
	}
	for _, c := range r.nativeCtxs {
		if w := uint64(c.after); w >= lo && w < hi {
			return true, n
		}
	}
	return false, n
}

// jitBLDrop drops the baseline code u of the function whose register code
// is k's: the templates given it run in the interpreter from their frames'
// next dispatch (the resume stub's). No frame is in the code meanwhile,
// nor waits to go on in it: blOnStack, which every way to drop it asks,
// finds each address in it that is held while Go runs.
func (s *jitState) jitBLDrop(k weak.Pointer[regCode], u *blUse) {
	b := u.b
	if b == nil {
		return
	}
	for _, w := range u.users {
		cc := w.Value()
		if cc == nil || cc.jitBL != b {
			continue
		}
		// Not its typed code's: the link's, which a template of a module's
		// function made more than once has beside the ordinary code's that
		// the other instance's closures run (regTypedOf), and which
		// frames of the linked instance may be under way in. Typed code's
		// baseline code is tracked, flushed, and reclaimed on its own
		// (blTypedCodes, blFlushTyped, blTypedVictims, blReleaseTyped).
		cc.jitBL, cc.jitBLMap, cc.jitBLEntry, cc.jitBLOff = nil, 0, 0, 0
	}
	s.blBytes -= b.bytes + 4*len(b.pcmap)
	s.letGoNames(u.names)
	delete(s.blCodes, k)
	delete(s.blAt, u.at)
	if c := k.Value(); c != nil {
		s.blRearm(c, u.users)
	}
	// Closed before u is cleared: b is u's own jitBaseline where the
	// tier installed it (jitBLInstall), which the clearing zeroes.
	b.code.Close()
	u.b, u.bl, u.users, u.names, u.baked = nil, jitBaseline{}, nil, nil, nil
	u.usersBuf[0] = weak.Pointer[closureCode]{}
}

// blRearm gives c's function, whose baseline code was just let go of
// (jitBLDrop), its baseline budget again: users, the templates that had
// the code, count it from the start (blArm), and the tier's ask compiles
// it again once it is hot again, as V8 begins a function's budget anew
// once its code is flushed. Counting nothing more, the function -- one the
// optimizing tier refused or has code for among them -- had stayed on
// the handlers for good.
func (s *jitState) blRearm(c *regCode, users []weak.Pointer[closureCode]) {
	if c.typed || !s.blTier && !s.blOnly {
		return
	}
	for _, w := range users {
		if cc := w.Value(); cc != nil && cc.jitBL == nil {
			blArm(cc, c)
		}
	}
}

// blDropDead gives back what the baseline code u of a collected register
// code, k's, held: no template of it is left, nor a frame in it, whose
// state would hold the register code. It asks blOnStack all the same, as
// every way to drop baseline code does; a word that ended frames left in
// the stack keeps the code until a look after the turn's end, which clears
// the stack.
func (s *jitState) blDropDead(k weak.Pointer[regCode], u *blUse) {
	if s.blOnStack(u.b) {
		return
	}
	delete(s.blCodes, k)
	delete(s.blAt, u.at)
	if b := u.b; b != nil {
		s.blBytes -= b.bytes + 4*len(b.pcmap)
		s.letGoNames(u.names)
		b.code.Close()
	}
	u.b, u.bl, u.users, u.names, u.baked = nil, jitBaseline{}, nil, nil, nil
	u.usersBuf[0] = weak.Pointer[closureCode]{}
}

// blUse is a function's baseline code in a runtime (blCodes): when it was
// last seen used -- the flush's tick and the cache's epoch -- the order it
// was made in, the code, given back if its register code is collected
// (blDropDead), and the templates given it. bl and usersBuf are embedded
// inline so a compiled function's install avoids two heap allocations.
type blUse struct {
	_                   [0]func()
	tick, epoch, serial uint64
	b                   *jitBaseline
	// used is set by the code at its function's entry from the table and
	// at a back edge's spent budget (baseline.Template's UsedAddr), and
	// cleared by the cache's looks (blFlush, blVictims): code unused
	// between two is flushed, the least recently used reclaimed for room.
	used uint64
	// users are the templates given the code (blGive), whose words of it
	// a drop clears.
	users    []weak.Pointer[closureCode]
	usersBuf [1]weak.Pointer[closureCode]
	// names are those of the template the code was compiled from, whose
	// numbers it compares keys with (baseline.Template's SiteKeys), held
	// (holdNames) from its install until it is dropped: the code is given to
	// templates made after that one has died, whose names, the same ones,
	// must have the same numbers.
	names []Atom
	// baked is as jitFeedback's.
	baked []codeName
	// at is the register code's address, blAt's key.
	at uintptr
	bl jitBaseline
}

// blInstalled notes u, the baseline code of c just made, used now, and
// gives it to cc, the template it was made for.
func (s *jitState) blInstalled(cc *closureCode, c *regCode, u *blUse, t *baseline.Template) {
	if s.blCodes == nil {
		s.blCodes, s.blAt = make(map[weak.Pointer[regCode]]*blUse, 64), make(map[uintptr]struct{}, 64)
	}
	u.tick, u.epoch, u.serial = s.flushNow(), s.epoch(), uint64(s.blCompiles)
	s.blCodes[weak.Make(c)] = u
	u.at = uintptr(unsafe.Pointer(c))
	s.blAt[u.at] = struct{}{}
	s.holdNames(u.names)
	if s.rt.heap.Poisons() {
		for _, key := range t.SiteKeys {
			u.baked = s.rt.codeNamed(u.baked, Atom(key))
		}
	}
	s.rt.blGive(cc, c, u)
}

// blUsed reports whether u's code was used since the last look, and
// clears the word that says so.
func (u *blUse) blUsed() bool {
	used := u.used != 0
	u.used = 0
	return used
}

// blFlush drops, at the flush's look (flush), the baseline code no entry
// and no back edge's spent budget used since its last look: its frames go
// on in the interpreter, and the template is given code again once it is
// hot again.
func (s *jitState) blFlush(tick uint64) {
	defer s.blLookEnd(s.blLookBegin())
	for k, u := range s.blCodes {
		if k.Value() == nil {
			s.blDropDead(k, u)
			continue
		}
		if u.blUsed() {
			u.tick, u.epoch = tick, s.epoch()
			continue
		}
		if tick >= u.tick+s.flushAge() && !s.blOnStack(u.b) {
			s.jitBLDrop(k, u)
		}
	}
	if len(s.blTypedCodes) > 0 {
		s.blFlushTyped(tick)
	}
}

// blRelease gives back, as the state is released (releaseJIT), the baseline
// code nothing holds.
func (s *jitState) blRelease() {
	defer s.blLookEnd(s.blLookBegin())
	for k, u := range s.blCodes {
		if k.Value() == nil {
			s.blDropDead(k, u)
		} else if !s.blOnStack(u.b) {
			s.jitBLDrop(k, u)
		}
	}
	s.blReleaseTyped()
}

// jitBLShare is the baseline tier's bound as a share of the JIT's budget
// (jitBudget): a quarter of it, held apart from it. The baseline code
// never takes the optimizing tier's room, nor the optimizing tier its
// own, each bounded apart: counted in the one budget, the
// baseline code of every function a run had made hot -- 11.7 MiB of
// 32 by the end of Octane's run in one process, 107 to 166 bytes an
// instruction -- had the cache drop 1,725 functions' optimized code to
// make room in Typescript, none without the tier. A function its bound
// has no room for runs in the interpreter until it does.
const jitBLShare = 4

// blBudget is the baseline tier's bound on what its code holds, with its
// maps (blBytes).
func (s *jitState) blBudget() int { return s.rt.jitBudget() / jitBLShare }

// blMakeRoom makes room for need bytes of baseline code within the tier's
// own bound (blBudget), and reports whether it did: the code the cache may
// reclaim (blVictims) -- unused for jitCodeAge epochs, which count the
// collector's cycles (V8-like: V8's bytecode ages at its full collections),
// and none that is held (blOnStack) -- the least recently used first, as
// the flush ages the rest away (blFlush).
func (s *jitState) blMakeRoom(need int) bool {
	bound := s.blBudget()
	if s.blBytes+need <= bound {
		return true
	}
	if need > bound {
		return false
	}
	now := s.epoch()
	if s.blRoomFull && s.blRoomLook == now {
		// Nothing has aged since the last look found no room.
		return false
	}
	defer s.blLookEnd(s.blLookBegin())
	// The collected templates' code is given back as the look finds it,
	// the rest sorted only where that is not room enough.
	v := s.blVictims(s.blVictimBuf[:0], now)
	if s.blBytes+need > bound {
		slices.SortFunc(v, func(a, b jitVictim) int {
			if a.used != b.used {
				return cmp.Compare(a.used, b.used)
			}
			return cmp.Compare(a.serial, b.serial)
		})
		// Down to a low-water mark, a quarter of the bound below it, so
		// that one look makes room for the compiles after it too.
		low := min(bound-need, bound-bound/blRoomSlack)
		for i := range v {
			if s.blBytes <= low {
				break
			}
			s.reclaim(&v[i], now)
		}
	}
	clear(v)
	s.blVictimBuf = v[:0]
	ok := s.blBytes+need <= bound
	s.blRoomLook, s.blRoomFull = now, !ok
	return ok
}

// blRoomSlack is the share of the baseline tier's bound blMakeRoom makes
// room below it, once it must: a quarter.
const blRoomSlack = 4

// blVictims adds to v the baseline code the tier may reclaim at epoch now
// for room (blMakeRoom): what has gone unused for jitCodeAge epochs, or,
// settling, any; a template's code costs a compile of a fraction of a
// millisecond to make again.
//
// Code used since the last look is taken as used at that look's epoch,
// the latest it is known to have been unused at: what ran before a long
// quiet goes first.
func (s *jitState) blVictims(v []jitVictim, now uint64) []jitVictim {
	last := s.blLook
	s.blLook = now
	for k, u := range s.blCodes {
		if k.Value() == nil {
			s.blDropDead(k, u)
			continue
		}
		if u.blUsed() {
			u.epoch = max(u.epoch, last)
		}
		if u.epoch+jitCodeAge > now && !s.settling {
			continue
		}
		b := u.b
		v = append(v, jitVictim{bl: k, class: jitVictimBaseline, used: u.epoch, serial: u.serial, bytes: b.bytes + 4*len(b.pcmap)})
	}
	if len(s.blTypedCodes) > 0 {
		v = s.blTypedVictims(v, last, now)
	}
	return v
}

// jitBLStats is what the baseline tier did in r: the templates it
// compiled, the instructions, of those the owned ones, the bytes of code and
// map it holds, and the time its compiles took.
func (r *Runtime) jitBLStats() (compiles, insns, owned, bytes int, took time.Duration) {
	if r.jit == nil {
		return
	}
	s := r.jit
	return s.blCompiles, s.blInsns, s.blOwnedInsns, s.blBytes, s.blTime
}

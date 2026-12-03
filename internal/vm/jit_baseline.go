//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"cmp"
	"encoding/binary"
	"math"
	"os"
	"slices"
	"strings"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
)

// The baseline tier (internal/jit/README.md, "The baseline tier"): a
// template's register code compiled to machine code that does what the
// feedback dispatcher's handlers do, instruction by instruction, with no
// dispatch between them. Each instruction of an operation that has a
// stencil (jit_stencils_<arch>.go, nativegen's stencil.go) is its stencil,
// copied and patched; every other's enters its handler, which goes on in
// baseline code through the baseline table's resume stub. The code runs on
// the interpreter's frame, its pinned registers and its context: a frame
// whose template has baseline code runs in it from its next dispatch on,
// wherever that dispatch is -- a call's entry, a return, the end of an
// exit to Go, a back edge -- since the table the frame dispatches through
// is the baseline table there (nativeSetTop, and the feedback variant's
// returns and back edges), whose every operation's entry finds the
// instruction's code by the template's pc map (jitBLMap).

// blHole is a stencil's hole (nativegen's Hole): where it is in the
// stencil, its kind, and its kind's argument.
type blHole struct {
	at   int32
	kind uint8
	arg  int32
}

// blStencil is an operation's stencil: its code at off in blStencilCode,
// n bytes, of which the first hot are its own path's; its holes, nholes
// of blStencilHoles from holes.
type blStencil struct {
	off, n, hot, holes, nholes int32
}

// The holes' kinds (nativegen's stencil.go).
const (
	blHoleWord = 1 + iota
	blHoleNext
	blHoleBranchSC
	blHoleBranchBC
	blHoleRel
	blHoleNext2
	blHoleA16
	blHoleB16
	blHoleC16
	blHoleSB
	blHoleSC
	blHoleBC
	blHoleLattice
	blHoleMiss
)

// jitBaseline is a template's baseline code.
type jitBaseline struct {
	// code is the code placed in the runtime's arena.
	code *jit.RawCode
	// pcmap is the pc map the resume stub reads (closureCode's jitBLMap):
	// the code's address in its first two words, then each instruction's
	// offset in the code.
	pcmap []uint32
	// insns is how many register instructions it compiled, bytes how
	// many bytes of code it holds, stencils of the instructions how many
	// are stencils.
	insns, bytes, stencils int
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
	}
}

// JITBaselineOnly keeps the optimizing tier from compiling, in a runtime
// that runs the JIT, so that its code is the interpreter's and the
// baseline tier's alone: a tool's switch (v8bench's -jitbaselineonly),
// which the baseline tier's gate measures with.
var JITBaselineOnly bool

// blDebugSkip are operations whose stencils a debugging run leaves to
// their handlers (QJS_BLSKIP, a comma-separated list of names, or "all").
var blDebugSkip = func() (skip [256]bool) {
	v := os.Getenv("QJS_BLSKIP")
	for _, name := range strings.Split(v, ",") {
		for op := range 256 {
			if name == "all" || name != "" && bytecode.ROp(op).String() == name {
				skip[op] = true
			}
		}
	}
	return
}()

// JITBaselineHook, where set, is called with each template's baseline
// code as it is placed: its address and length, the start of its cold
// part, and each instruction's operation and offset in it (a tool's,
// v8bench's -jitbaselinecode, for joining a profile's samples with the
// operations whose code they fell in).
var JITBaselineHook func(base uintptr, size, cold int, ops []bytecode.ROp, offs []uint32, coldAt []uint32, coldTags []string)

// JITBaselineCount has the baseline compiles of every runtime count, in
// its JIT's state, each stencil's misses into its handler and each run of
// an instruction its handler runs, by operation (JITBaselineStats): a
// tool's switch (v8bench's -jitbaselinecount), which adds a count to each.
var JITBaselineCount bool

// JITBaselineStats is what the baseline tier did in a runtime: the
// templates it compiled, their register instructions and of those how many
// are stencils, the bytes of code and maps it holds, the time its compiles
// took, and, where JITBaselineCount counted them, by operation, the
// stencils' misses and the runs of instructions their handlers run.
type JITBaselineStats struct {
	Compiles, Insns, Stencils, Bytes int
	Time                             time.Duration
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
	return JITBaselineStats{Compiles: s.blCompiles, Insns: s.blInsns, Stencils: s.blStencilInsns, Bytes: s.blBytes,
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
		if !JITBaselineFirst && !JITBaselineOnly && !JITBaselineTier && !t.baselineFirst && !t.baselineOnly && !t.baselineTier {
			return
		}
		s = r.jitState()
	}
	s.blOnly = s.blOnly || JITBaselineOnly
	s.blTier = s.blTier || JITBaselineTier
	if s.blOnly {
		// The optimizing tier compiles nothing: no budget of its counted,
		// no call of the template sent to Go for one (jitRegCallTier's
		// refusal, made here at once).
		cc.jitRegRefused = true
		cc.jitRegTick, cc.jitRegTickSet = math.MaxInt64, math.MaxInt64
		cc.jitRegEdges, cc.jitRegEdgesSet = math.MaxInt64, math.MaxInt64
		if s.blTier {
			// The baseline tier's budget: its runs' 8 and its loops' 8
			// times its length of work (V8-like: V8's invocation count for
			// feedback allocation, 8, starts Sparkplug's compile). The
			// check that spends it compiles the template (jitBLDue).
			n := int64(max(len(c.rc.Code), 1))
			cc.jitRegTick, cc.jitRegTickSet = jitBLRuns, jitBLRuns
			cc.jitRegEdges, cc.jitRegEdgesSet = jitBLRuns*n, jitBLRuns*n
		}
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
// this one, unchanged (jitBLSpend).
const jitBLRuns = 8

// jitBLWork is the baseline tier's budget of register code c, in work:
// jitBLRuns runs of its length.
func jitBLWork(c *regCode) int64 { return jitBLRuns * int64(max(len(c.rc.Code), 1)) }

// jitBLSpend spends work of the baseline tier's budget of cl's function,
// its register code c, in a runtime whose optimizing tier runs beside it,
// at the checks the optimizing tier's budget makes, which are armed with
// no more than the baseline's has left (jitBLLeft): once its runs and its
// loops have done jitBLWork, its baseline code is asked for (jitBLDue),
// and at each check after until it is made, each counting it toward its
// batch again.
func (r *Runtime) jitBLSpend(cl *closure, c *regCode, work int64) {
	cc := cl.closureCode
	if cc == nil || cc.jitBL != nil || c.typed || cl.reg != c {
		return
	}
	life := r.jitRegLifeOf(cl)
	if life.blWork += work; life.blWork >= jitBLWork(c) {
		r.jitBLDue(cl, c)
	}
}

// jitBLLeft is the work left of the baseline tier's budget of cl's
// function, its register code c, where the optimizing tier's is counted
// beside it, which arms that one with no more (jitRegArm,
// jitRegArmEdges): math.MaxInt64 where none is left or none is counted --
// the tier off or alone, its code made, code it is not made for.
func (r *Runtime) jitBLLeft(cl *closure, c *regCode) int64 {
	s := r.jit
	if s == nil || !s.blTier || s.blOnly || !r.runNative || c.typed || cl.reg != c || cl.closureCode.jitBL != nil {
		return math.MaxInt64
	}
	var spent int64
	if life := r.jitRegLifeIfAny(cl); life != nil {
		spent = life.blWork
	}
	if left := jitBLWork(c) - spent; left > 0 {
		return left
	}
	return math.MaxInt64
}

// JITBaselineTier compiles each template to baseline code once it has
// spent jitBLRuns runs of its length, in its runs or its loops: alone in a
// runtime whose optimizing tier is off (JITBaselineOnly), or beside the
// optimizing tier, whose budget is counted as without it (jitBLSpend). A
// tool's switch until the tier-up policy is the default's (v8bench's
// -jitbaselinetier and -jitbaselineonly).
var JITBaselineTier bool

// jitBLTierOn reports whether the runtime's templates are given baseline
// code at their budget point.
func (r *Runtime) jitBLTierOn() bool { return r.jit != nil && r.jit.blTier }

// jitBLDue is the baseline tier's check of cl's template, c its register
// code: at the check its budget's end makes -- the call after its last
// run that counted it, or its loop's back edge -- its baseline code
// compiled, and its budget counted no more.
func (r *Runtime) jitBLDue(cl *closure, c *regCode) {
	cc := cl.closureCode
	if cc == nil {
		return
	}
	s := r.jit
	if c.typed || !r.jitEnabled || !r.runNative || cl.reg != c {
		if s != nil && s.blOnly {
			// No baseline code, and no other tier: its budget counted no
			// more, its calls the interpreter's, not sent to Go each time.
			cc.jitRegTick, cc.jitRegTickSet = math.MaxInt64, math.MaxInt64
			cc.jitRegEdges, cc.jitRegEdgesSet = math.MaxInt64, math.MaxInt64
			cc.jitEnters = false
		}
		return
	}
	s.blDues++
	if cc.jitRegOps == nil {
		// The lattice, where the template's first run made none.
		cc.jitRegOps = make([]uint8, len(c.rc.Code)+2)
	}
	if cc.jitBL == nil {
		r.jitBLEnqueue(cc, c)
	}
	if !s.blOnly {
		return
	}
	if cc.jitBL == nil && (s.blQueued > 0 || s.blPending[cc]) {
		// Waiting for its batch: due again after as much work again,
		// which counts towards the batch once more.
		n := int64(max(len(c.rc.Code), 1))
		cc.jitRegTick, cc.jitRegTickSet = jitBLRuns, jitBLRuns
		cc.jitRegEdges, cc.jitRegEdgesSet = jitBLRuns*n, jitBLRuns*n
		cc.jitEnters = false
		return
	}
	cc.jitRegTick, cc.jitRegTickSet = math.MaxInt64, math.MaxInt64
	cc.jitRegEdges, cc.jitRegEdgesSet = math.MaxInt64, math.MaxInt64
	cc.jitEnters = false
}

// jitBLTable is the table a frame of cc's template dispatches through, in
// a context whose dispatcher is the feedback one: the baseline table where
// the template has baseline code, the feedback table where not. Any other
// table (typed code's) is kept.
func jitBLTable(ctx *nativeCtx, cc *closureCode) uintptr {
	t := ctx.table
	if t == nativeTyped.addr || t == nativeTypedBaselineTable && t != 0 {
		// Typed code's: the typed baseline table where the template's
		// typed code has baseline code.
		if cc != nil && cc.jitBLTypedMap != 0 && nativeTypedBaselineTable != 0 {
			return nativeTypedBaselineTable
		}
		return nativeTyped.addr
	}
	if t != nativeFeedback.addr && t != nativeBaselineTable {
		return t
	}
	if cc != nil && cc.jitBLMap != 0 && nativeBaselineTable != 0 {
		return nativeBaselineTable
	}
	return ctx.disp.addr
}

// blHandlerSlot is the baseline table's slot of op's feedback handler
// (nativegen's blSlotHandler): past the feedback table's slots.
func blHandlerSlot(op bytecode.ROp) int32 {
	return int32(blHandlerBase + int(op))
}

// jitBLCompile makes cc's baseline code of c, its register code, and
// gives the template it. It reports whether it did: not where the
// architecture has no stencils, nor where the arena or the budget has no
// room.
func (r *Runtime) jitBLCompile(cc *closureCode, c *regCode) bool {
	if !JITBaselineStencils {
		return r.jitBLCompileTC(cc, c)
	}
	if len(blStencilCode) == 0 || nativeBaselineTable == 0 || len(cc.jitRegOps) < len(c.rc.Code)+2 {
		// The stencils record into the template's lattice by its bytes'
		// addresses: it is made at the template's first run.
		return false
	}
	s := r.jitState()
	if s.unavailable {
		return false
	}
	clock := jitBLClock()
	t0 := clock()
	n := len(c.rc.Code)
	hot, cold := s.blHot[:0], s.blCold[:0]
	pcmap := make([]uint32, 2+n)
	const coldBit, pcBit = 1 << 40, 1 << 41
	fix := s.blFix[:0]
	stencils := 0
	count := JITBaselineCount
	// misses are, where the compile counts, the stencils' misses in the
	// cold part, each sent through a count of its own past it.
	var misses []blMiss
	for pc := range n {
		pcmap[2+pc] = uint32(len(hot))
		w := regAt(c.code, pc)
		op := w.Op()
		st := blStencils[op]
		if blDebugSkip[op] {
			st.n = 0
		}
		if st.n == 0 {
			// Its handler: RBX is the instruction's address, RAX its
			// word; the handler's dispatch comes back by the resume stub.
			// A fused operation the feedback dispatcher runs unfused is
			// the handler of the operation it runs it as.
			hop := op
			if u := blUnfused[op]; u != 0 {
				hop = bytecode.ROp(u)
			}
			if count {
				hot = blCount(hot, &s.blRuns[op])
			}
			hot = append(hot, 0x48, 0x8B, 0x03, 0x41, 0xFF, 0xA5)
			hot = binary.LittleEndian.AppendUint32(hot, uint32(8*blHandlerSlot(hop)))
			continue
		}
		stencils++
		code := blStencilCode[st.off : st.off+st.n]
		hotBase, coldBase := len(hot), len(cold)
		hot = append(hot, code[:st.hot]...)
		cold = append(cold, code[st.hot:]...)
		// place is where the stencil's byte at is, by its part.
		place := func(at int) int {
			if at < int(st.hot) {
				return hotBase + at
			}
			return coldBit | (coldBase + at - int(st.hot))
		}
		// in is the code from a stencil's byte at, by its place.
		in := func(at int) []byte {
			if at&coldBit != 0 {
				return cold[at&^coldBit:]
			}
			return hot[at:]
		}
		drop := false
		for _, h := range blStencilHoles[st.holes : st.holes+st.nholes] {
			at := place(int(h.at))
			switch h.kind {
			case blHoleWord:
				binary.LittleEndian.PutUint64(hot[at:], uint64(w))
			case blHoleNext:
				if int(h.at) == int(st.hot)-4 && pc+1 < n {
					// The jump that ends the stencil's own path: the next
					// instruction's code follows.
					drop = true
					continue
				}
				fix = append(fix, blFixup{at, pcBit | (pc + 1)})
			case blHoleA16:
				binary.LittleEndian.PutUint32(in(at), uint32(w.A())*16)
			case blHoleB16:
				binary.LittleEndian.PutUint32(in(at), uint32(w.B())*16)
			case blHoleC16:
				binary.LittleEndian.PutUint32(in(at), uint32(w.C())*16)
			case blHoleSB:
				binary.LittleEndian.PutUint32(in(at), uint32(int32(int16(w.B()))))
			case blHoleSC:
				binary.LittleEndian.PutUint32(in(at), uint32(w.SC()))
			case blHoleBC:
				binary.LittleEndian.PutUint32(in(at), w.BC())
			case blHoleLattice:
				binary.LittleEndian.PutUint64(in(at), uint64(uintptr(unsafe.Pointer(&cc.jitRegOps[0])))+uint64(pc)+uint64(h.arg))
			case blHoleNext2:
				fix = append(fix, blFixup{at, pcBit | (pc + 2)})
			case blHoleBranchSC:
				fix = append(fix, blFixup{at, pcBit | (pc + 1 + int(w.SC()))})
			case blHoleBranchBC:
				fix = append(fix, blFixup{at, pcBit | (pc + 1 + int(int32(w.BC())))})
			case blHoleRel:
				fix = append(fix, blFixup{at, place(int(h.arg))})
			case blHoleMiss:
				if count {
					misses = append(misses, blMiss{at: at &^ coldBit, op: op, slot: h.arg})
				}
			}
		}
		if drop {
			hot = hot[:len(hot)-5]
		}
	}
	// Past the last instruction, which never falls through: a trap.
	hot = append(hot, 0x0F, 0x0B)
	for _, m := range misses {
		// The miss jumps to a count of its own, and on to the handler.
		thunk := len(cold)
		cold = blCount(cold, &s.blMisses[m.op])
		cold = append(cold, 0x48, 0x8B, 0x03, 0x41, 0xFF, 0xA5)
		cold = binary.LittleEndian.AppendUint32(cold, uint32(8*m.slot))
		cold[m.at] = 0xE9
		fix = append(fix, blFixup{coldBit | (m.at + 1), coldBit | thunk})
	}
	coldAt := len(hot)
	all := append(hot, cold...)
	resolve := func(p int) int {
		switch {
		case p&pcBit != 0:
			pc := p &^ pcBit
			if pc < 0 || pc >= n {
				return coldAt - 2
			}
			return int(pcmap[2+pc])
		case p&coldBit != 0:
			return coldAt + p&^coldBit
		}
		return p
	}
	for _, f := range fix {
		at, to := resolve(f.at), resolve(f.to)
		binary.LittleEndian.PutUint32(all[at:], uint32(int32(to-(at+4))))
	}
	s.blHot, s.blCold, s.blFix = hot[:0], cold[:0], fix[:0]
	if !s.blMakeRoom(len(all) + 4*len(pcmap)) {
		return false
	}
	placed, err := jit.PlaceRaw(s.arena, all)
	if err != nil {
		return false
	}
	binary.LittleEndian.PutUint64(unsafe.Slice((*byte)(unsafe.Pointer(&pcmap[0])), 8), uint64(placed.Base()))
	b := &jitBaseline{code: placed, pcmap: pcmap, insns: n, bytes: len(all), stencils: stencils}
	if h := JITBaselineHook; h != nil {
		ops := make([]bytecode.ROp, n)
		for pc := range n {
			ops[pc] = regAt(c.code, pc).Op()
		}
		h(placed.Base(), len(all), coldAt, ops, pcmap[2:], nil, nil)
	}
	cc.jitBL = b
	cc.jitBLMap = uintptr(unsafe.Pointer(&pcmap[0]))
	cc.jitBLEntry = uintptr(placed.Base()) + uintptr(pcmap[2])
	s.blInstalled(cc)
	s.blBytes += b.bytes + 4*len(pcmap)
	s.blCompiles++
	s.blInsns += n
	s.blStencilInsns += stencils
	s.blTime += clock() - t0
	return true
}

// blMiss is a stencil's miss a counting compile sends through a count:
// at, in the cold part, of op, whose handler is the baseline table's slot.
type blMiss struct {
	at   int
	op   bytecode.ROp
	slot int32
}

// blCount appends to code a count of one at *n: movabs rax, n; inc qword
// [rax]. RAX is the instruction's word again after it.
func blCount(code []byte, n *uint64) []byte {
	code = append(code, 0x48, 0xB8)
	code = binary.LittleEndian.AppendUint64(code, uint64(uintptr(unsafe.Pointer(n))))
	return append(code, 0x48, 0xFF, 0x00)
}

// jitBLClock is the clock the baseline compiles are timed by: the
// runner's (JITCompileClock), which a tool sets to one finer than
// time.Now's steps on Windows, or time's.
func jitBLClock() func() time.Duration {
	if c := JITCompileClock; c != nil {
		return c
	}
	start := time.Now()
	return func() time.Duration { return time.Since(start) }
}

// blFixup is a rel32 of baseline code to patch once its parts are laid:
// at, in its hot part or, with jitBLCompile's coldBit, its cold one; to
// the same, or, with pcBit, an instruction's code.
type blFixup struct{ at, to int }

// blOnStack reports whether a frame's record holds a return address in
// cc's baseline code: a call its code made, whose callee has not returned,
// returns into it (the owned calls' continuations). Such code is kept --
// its template's reference to it, which its pages' cleanup waits on, and
// so the code itself -- by every way the tier lets code go (the flush,
// makeRoom's victims), as V8's collector keeps the code a frame on the
// stack is in and its flushing skips it. A record's return address is the
// number word of the register two below a window; every such word of the
// stack in use is looked at, a number that happens to fall in the code's
// range keeping it a while longer, which is harmless.
func (s *jitState) blOnStack(cc *closureCode) bool {
	b := cc.jitBL
	r := s.rt
	if b == nil || r == nil || b.code == nil {
		return false
	}
	lo := uint64(b.code.Base())
	hi := lo + uint64(b.bytes)
	n := min(max(r.stackHigh, r.stackTop)+bytecode.RFrameRecRegs+1, len(r.stack))
	for i := range n {
		if w := math.Float64bits(r.stack[i].num); w >= lo && w < hi {
			return true
		}
	}
	return false
}

// jitBLDrop drops cc's baseline code: its frames go on in the interpreter
// at their next dispatch (the resume stub's), and no frame is in the code
// meanwhile, which holds no native pc across an exit or a call of Go that
// runs script.
func (s *jitState) jitBLDrop(cc *closureCode) {
	b := cc.jitBL
	if b == nil {
		return
	}
	cc.jitBL, cc.jitBLMap, cc.jitBLEntry = nil, 0, 0
	s.blBytes -= b.bytes + 4*len(b.pcmap)
	if tb := cc.jitBLTyped; tb != nil {
		// Its typed code's too.
		cc.jitBLTyped, cc.jitBLTypedMap = nil, 0
		s.blBytes -= tb.bytes + 4*len(tb.pcmap)
		tb.code.Close()
	}
	delete(s.blCodes, cc)
	b.code.Close()
}

// blUse is when a template's baseline code was last seen used -- the
// flush's tick and the cache's epoch -- and the order it was made in.
type blUse struct{ tick, epoch, serial uint64 }

// blInstalled notes cc's baseline code, just made, used now.
func (s *jitState) blInstalled(cc *closureCode) {
	if s.blCodes == nil {
		s.blCodes = map[*closureCode]*blUse{}
	}
	s.blCodes[cc] = &blUse{tick: s.flushNow(), epoch: s.epoch(), serial: uint64(s.blCompiles)}
}

// blFlush drops, at the flush's look (flush), the baseline code no entry
// and no back edge's spent budget used since its last look: its frames go
// on in the interpreter, and the template is given code again once it is
// hot again.
func (s *jitState) blFlush(tick uint64) {
	for cc, u := range s.blCodes {
		if cc.jitBLUsed != 0 {
			cc.jitBLUsed, u.tick, u.epoch = 0, tick, s.epoch()
			continue
		}
		if tick >= u.tick+s.flushAge() && !s.blOnStack(cc) {
			s.jitBLDrop(cc)
		}
	}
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
// and none a frame record returns into -- the least recently used first, as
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
	v := s.blVictims(nil, now)
	slices.SortFunc(v, func(a, b jitVictim) int {
		if a.used != b.used {
			return cmp.Compare(a.used, b.used)
		}
		return cmp.Compare(a.serial, b.serial)
	})
	for i := range v {
		if s.blBytes+need <= bound {
			break
		}
		s.reclaim(&v[i], now)
	}
	return s.blBytes+need <= bound
}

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
	for cc, u := range s.blCodes {
		if cc.jitBLUsed != 0 {
			cc.jitBLUsed, u.epoch = 0, max(u.epoch, last)
		}
		if u.epoch+jitCodeAge > now && !s.settling {
			continue
		}
		b := cc.jitBL
		v = append(v, jitVictim{bl: cc, class: jitVictimBaseline, used: u.epoch, serial: u.serial, bytes: b.bytes + 4*len(b.pcmap)})
	}
	return v
}

// jitBLStats is what the baseline tier did in r: the templates it
// compiled, the instructions, of those stencils, the bytes of code and
// map it holds, and the time its compiles took.
func (r *Runtime) jitBLStats() (compiles, insns, stencils, bytes int, took time.Duration) {
	if r.jit == nil {
		return
	}
	s := r.jit
	return s.blCompiles, s.blInsns, s.blStencilInsns, s.blBytes, s.blTime
}

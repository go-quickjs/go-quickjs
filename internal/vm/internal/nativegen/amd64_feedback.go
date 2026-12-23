package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// feedbackAMD64 is the feedback variant's own handlers on amd64
// (feedback.go): each counts, in the counts the top frame's cc has, or
// looks at its BigInts (feedbackBigAMD64), and goes on in plain's handler
// of its operation through the table, R13. At
// a handler's start RAX is the instruction and RCX its operation, and
// what plain's handler reads besides is pinned; the count uses RCX, R8
// and R9, which plain's handlers set before they read them.
func feedbackAMD64(v *variant) (*block, error) {
	a := &Asm{}
	at := map[bytecode.ROp]int{}
	labels := map[bytecode.ROp]Label{}
	for _, op := range handlerOps {
		if !v.has(op) {
			continue
		}
		a.Align(16)
		l := a.NewLabel()
		a.Bind(l)
		labels[op] = l
		if !feedbackPartAMD64(a, v, op, feedbackHooks{
			plain: func(bool) { a.JmpMem(R13, 8*int32(v.slotPlain(op))) },
			later: func(f func()) { f() },
		}) {
			a.JmpMem(R13, 8*int32(feedbackUnfused[op]))
		}
	}
	resume, typedResume := Label(-1), Label(-1)
	var stubs []Label
	bridgeLate, bridge := bridgeAMD64(a, v)
	if v.baseline {
		resume, stubs = blResumeAMD64(a)
		typedResume = blResumeTypedAMD64(a)
	}
	bridgeLate()
	code, err := a.Finish()
	if err != nil {
		return nil, err
	}
	for op, l := range labels {
		at[op] = a.Offset(l)
	}
	b := feedbackBlock(v, code, at)
	bridge(b)
	if v.baseline {
		b.resume = a.Offset(resume)
		b.typedResume = a.Offset(typedResume)
		for _, l := range stubs {
			b.resumes = append(b.resumes, a.Offset(l))
		}
	}
	return b, nil
}

// feedbackHooks are how feedbackPartAMD64's code goes on in plain's
// handler, and where it lays its out-of-line code.
type feedbackHooks struct {
	// plain goes on in plain's handler of the operation: from the end of
	// the part's own path where main, from its out-of-line code where not.
	plain func(main bool)
	// later lays out-of-line code: at once in the variant's block, after
	// the stencil's own path in a stencil (amd64_stencil.go).
	later func(func())
	// stencil says the part is a stencil's, whose frame runs in baseline
	// code already: a back edge has no table to switch.
	stencil bool
}

// feedbackPartAMD64 is the feedback variant's own part of op's handler:
// what it records before it goes on in plain's handler, by h.plain. It
// reports false for an unfused operation, whose handler is another's
// (feedbackUnfused), and makes nothing then. In the variant's block h.plain
// jumps through the table and h.later lays the code at once, so that the
// block is what it was before the stencils were made from the same code.
func feedbackPartAMD64(a *Asm, v *variant, op bytecode.ROp, h feedbackHooks) bool {
	if _, ok := feedbackUnfused[op]; ok {
		return false
	}
	counts, tick, enters := feedbackCounts(), feedbackTick(), feedbackEnters()
	// The baseline budget's due paths (blTickAMD64), laid out of line once
	// the part's own path has gone on in plain's handler.
	var cold []func()
	plain := h.plain
	h.plain = func(main bool) {
		plain(main)
		if main {
			for _, f := range cold {
				h.later(f)
			}
			cold = nil
		}
	}
	defer func() {
		if len(cold) != 0 {
			panic("nativegen: a baseline due path never laid")
		}
	}()
	keep := func(f func()) { cold = append(cold, f) }
	if jumps, bc := feedbackJumps(op); jumps {
		feedbackEdgeAMD64(a, bc, !h.stencil, keep)
	}
	if partner, ok := latticeStepPartner(op); ok {
		// A step-and-branch: its partner's lattice, which plain's
		// step compares for.
		tail := latticeStepAMD64(a, partner)
		h.plain(true)
		h.later(tail)
		return true
	}
	if elemWriteRecords(op) {
		// The element write's type, then plain's handler.
		elemWriteAMD64(a, op)
		h.plain(true)
		return true
	}
	if elemLatticeRecords(op) {
		// The element lattice, then plain's handler.
		elemLatticeAMD64(a, op)
		h.plain(true)
		return true
	}
	if latticeRecords(op) {
		// The lattice, then, for an operator that marks BigInts, the
		// marks, of the words the lattice loaded: numbers go on in
		// plain's handler at once.
		var x *latticeExitsAMD64
		big, ab := feedbackMarksBig(op)
		if big {
			x = &latticeExitsAMD64{none: a.NewLabel(), known: a.NewLabel(), check: a.NewLabel()}
		}
		tail := latticeAMD64(a, op, x)
		h.plain(true)
		if big {
			h.later(func() { feedbackBigAMD64(a, v, op, ab, x, h.plain) })
		}
		h.later(tail)
		return true
	}
	if big, ab := feedbackMarksBig(op); big {
		feedbackBigAMD64(a, v, op, ab, nil, h.plain)
		return true
	}
	if jumps, _ := feedbackJumps(op); jumps {
		h.plain(true)
		return true
	}
	skip := a.NewLabel()
	a.Load(R9, RDI, ncCC)
	if feedbackCountsReturn(op) {
		// counts[0]++, the function's runs.
		a.CmpMemImm8(R9, counts+8, 0)
		a.Jcc(CondE, skip)
		a.Load(R8, R9, counts)
		a.IncMem(R8, 0)
		// The budget's work left, less the run's -- the return's
		// position plus one, RCX -- and the next call Go's at none.
		a.Bind(skip)
		skip = a.NewLabel()
		blRunWorkAMD64(a)
		a.SubToMem(R9, tick, RCX)
		a.Jcc(CondG, skip)
		a.MovImm(R8, 1)
		a.Store8(R9, enters, R8)
		a.Bind(skip)
		skip = a.NewLabel()
		if !h.stencil {
			// The baseline tier's budget: the run's work, RCX still.
			blTickAMD64(a, false, keep)
		}
		// The lattice's last byte: the function has run to a return.
		latticeRanAMD64(a, skip)
		// The caller's tier: the baseline table where its template has
		// baseline code, for the return's dispatch to go on there.
		a.Bind(skip)
		skip = a.NewLabel()
		blCallerAMD64(a, skip)
	} else {
		// counts[1+C]++, the calls at site C.
		a.MovRR(RCX, RAX)
		a.ShiftImm(Shr, RCX, 48, true)
		a.OpImm(Add, RCX, 1, true)
		a.CmpMem(RCX, R9, counts+8, true)
		a.Jcc(CondAE, skip)
		a.Load(R8, R9, counts)
		a.LeaIdx(R8, R8, RCX, 8, 0)
		a.IncMem(R8, 0)
		if op == bytecode.RCallWT || op == bytecode.RCallMWT {
			feedbackDeepAMD64(a)
		}
		if !h.stencil {
			// The callee's tier, where the site's cache holds it.
			a.Bind(skip)
			skip = a.NewLabel()
			blCalleeAMD64(a, skip)
		}
	}
	a.Bind(skip)
	h.plain(true)
	return true
}

// blCalleeAMD64 makes R13, and the context's table, the baseline table
// where the callee call site C's cache holds has baseline code, so that
// the call handler's entry of it, through the table, goes on in that code.
// Another callee, or a call the handler leaves to Go, goes on through the
// resume stub, which finds the frame's tier whatever the table. It uses
// RCX, R8 and R9, and goes on at skip, which its caller binds after it.
// feedbackDeepAMD64 notes, on the count of a call in tail position at R8,
// that the call arrived where the stack is deep, where plain's handler
// gives the frame up (tailTo): the count's top bit (vm's jitCountDeep),
// which the JIT reads as the site's feedback. It uses RCX and R9.
func feedbackDeepAMD64(a *Asm) {
	shallow := a.NewLabel()
	a.Load(RCX, RDI, ncRT)
	a.Load(RCX, RCX, offRtFrameDepth)
	a.OpImm(Cmp, RCX, tailCallDepth, true)
	a.Jcc(CondL, shallow)
	countDeepAMD64(a, R8)
	a.Bind(shallow)
}

// countDeepAMD64 sets the top bit (vm's jitCountDeep) of the count at p,
// using RCX and R9.
func countDeepAMD64(a *Asm, p Reg) {
	a.Load(RCX, p, 0)
	a.MovImm(R9, lay.konst("jitCountDeep"))
	a.Op(Or, RCX, R9, true)
	a.Store(p, 0, RCX)
}

func blCalleeAMD64(a *Asm, skip Label) {
	a.MovRR(RCX, RAX)
	a.ShiftImm(Shr, RCX, 48, true)
	a.Load(R9, RDI, ncCC)
	a.CmpMem(RCX, R9, offCCRegCalls+8, true)
	a.Jcc(CondAE, skip)
	a.MovImm(R8, uint64(sizeE))
	a.Imul(RCX, R8)
	a.AddMem(RCX, R9, offCCRegCalls)
	a.Load(R8, RCX, offECl)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, skip)
	a.Load(R8, R8, offClCode)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, skip)
	a.AddMem(R8, RDI, ncCCBase)
	a.CmpMemImm8(R8, ccRel(off("closureCode.jitBLMap")), 0)
	a.Jcc(CondE, skip)
	a.Load(R13, R13, 8*int32(blSlotBL()))
	a.Store(RDI, ncTable, R13)
}

// feedbackEdgeAMD64 counts a backward jump, its offset int32(BC) where bc,
// else SC, of the work its function's budget has left for back edges
// (feedback.go, feedbackEdges), and, where none is left, ends the
// interrupt budget, R11, so that plain's handler, the jump taken, leaves
// it to Go's check, what was left of it taken off the runtime's credit
// (vm's setBackEdges): no back edge ran it out. It uses RCX, R8 and R9,
// which plain's handlers set before they read them.
func feedbackEdgeAMD64(a *Asm, bc, up bool, later func(func())) {
	fwd, toBL := a.NewLabel(), a.NewLabel()
	if st := latticeStencil; st != nil {
		// A stencil's offset, a constant of its instruction.
		kind := uint8(holeSC)
		if bc {
			kind = holeBC
		}
		a.MovImm(RCX, 0xFFFFFFFF80000000)
		st.cur.holes = append(st.cur.holes, stencilHolePos{pos: a.Len() - 4, kind: kind})
	} else {
		a.MovRR(RCX, RAX)
		if bc {
			a.ShiftImm(Sar, RCX, 32, true)
		} else {
			a.ShiftImm(Sar, RCX, 48, true)
		}
	}
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondNS, fwd)
	a.Load(R9, RDI, ncCC)
	a.Load(R8, R9, feedbackEdges())
	a.Op(Add, R8, RCX, true)
	a.Store(R9, feedbackEdges(), R8)
	a.Jcc(CondG, toBL)
	a.Load(R8, RDI, ncRT)
	a.OpImm(Sub, R11, 1, true)
	a.SubToMem(R8, offRtEdgeCredit, R11)
	a.MovImm(R11, 1)
	a.Bind(toBL)
	if up {
		// The baseline tier's budget: the back edge's distance.
		blTickAMD64(a, true, later)
	}
	// A frame of a template with baseline code goes on in it at its back
	// edge: the jump's dispatch, through the baseline table, finds the
	// target's code. Its loop entered so, it is the interpreter's no more.
	if up {
		a.CmpMemImm8(R9, ccRel(off("closureCode.jitBLMap")), 0)
		a.Jcc(CondE, fwd)
		a.Load(R13, R13, 8*int32(blSlotBL()))
		a.Store(RDI, ncTable, R13)
	}
	a.Bind(fwd)
}

// blCallerAMD64 makes R13, and the context's table, the baseline table
// where the caller a return goes back to has baseline code: its closure's
// template, the top frame's record's closure. The return's dispatch then
// goes on in the caller's code. At the base frame, Go picks the table
// (nativeSetTop). It uses R8 and R9, and goes on at skip, which its caller
// binds after it.
func blCallerAMD64(a *Asm, skip Label) {
	a.CmpMemImm8(RDI, ncDepth, 0)
	a.Jcc(CondE, skip)
	a.Load(R8, R12, recClos)
	a.Load(R8, R8, offClCode)
	a.AddMem(R8, RDI, ncCCBase)
	a.CmpMemImm8(R8, ccRel(off("closureCode.jitBLMap")), 0)
	a.Jcc(CondE, skip)
	a.Load(R13, R13, 8*int32(blSlotBL()))
	a.Store(RDI, ncTable, R13)
}

// blResumeAMD64 is the resume stub, every operation's entry of the
// baseline table (stencil.go): at a dispatch in a frame whose template
// has baseline code -- RBX the instruction, RAX its word -- it jumps to the
// instruction's code by the template's pc map (closureCode's jitBLMap: the
// code's address, then a 32-bit offset in it for each instruction), and
// keeps the baseline table the context's. Where the template has no
// baseline code (dropped), the frame goes on in the interpreter: R13 and
// the context's table the feedback table, the instruction dispatched again
// through it.
func blResumeAMD64(a *Asm) (Label, []Label) {
	resume, down := a.NewLabel(), a.NewLabel()
	a.Align(16)
	a.Bind(resume)
	a.Load(RDX, RDI, ncCC)
	a.Load(RDX, RDX, ccRel(off("closureCode.jitBLMap")))
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, down)
	a.MovRR(RCX, RBX)
	a.OpMem(Sub, RCX, RDI, ncCodeBase, true)
	a.ShiftImm(Shr, RCX, 1, true)
	a.LoadU32Idx(RCX, RDX, RCX, 8)
	a.AddMem(RCX, RDX, 0)
	a.Store(RDI, ncTable, R13)
	a.JmpReg(RCX)
	a.Bind(down)
	a.Load(R13, R13, 8*int32(blSlotInterp()))
	a.Store(RDI, ncTable, R13)
	a.MovZX8(RCX, RAX)
	a.JmpIdx(R13, RCX, 8, 0)
	return resume, nil
}

// blResumeTypedAMD64 is the typed baseline table's resume stub, every
// operation's entry of it (typedBaselineTable): blResumeAMD64's, by the
// template's typed pc map (closureCode's jitBLTypedMap) of its typed
// code; where the template has none, the frame goes on in the typed
// table, the instruction dispatched again through it. A template whose
// code was let go of while its module lives (the word blTypedDueMap) is
// noted as due first, out of line (blNoteTypedAMD64).
func blResumeTypedAMD64(a *Asm) Label {
	resume, down, note, back := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Align(16)
	a.Bind(resume)
	a.Load(RDX, RDI, ncCC)
	a.Load(RDX, RDX, ccRel(off("closureCode.jitBLTypedMap")))
	a.OpImm(Cmp, RDX, int32(lay.konst("blTypedDueMap")), true)
	a.Jcc(CondBE, down)
	a.MovRR(RCX, RBX)
	a.OpMem(Sub, RCX, RDI, ncCodeBase, true)
	a.ShiftImm(Shr, RCX, 1, true)
	a.LoadU32Idx(RCX, RDX, RCX, 8)
	a.AddMem(RCX, RDX, 0)
	a.Store(RDI, ncTable, R13)
	a.JmpReg(RCX)
	a.Bind(down)
	a.Jcc(CondE, note)
	a.Bind(back)
	a.Load(R13, R13, 8*int32(typedBLSlotInterp()))
	a.Store(RDI, ncTable, R13)
	a.MovZX8(RCX, RAX)
	a.JmpIdx(R13, RCX, 8, 0)
	a.Bind(note)
	blNoteTypedAMD64(a, back)
	return resume
}

// blNoteTypedAMD64 notes the template of a frame at a dispatch through the
// typed baseline table, whose typed code's code was let go of, as due
// (blDueAMD64), and clears its word, so that its next calls go on in the
// typed table until Go's next stop gives it the code again (package vm's
// blTypedDueOf); where the ring is full the word stays, and the next call
// notes it. It goes on at back, RAX the instruction.
func blNoteTypedAMD64(a *Asm, back Label) {
	a.Load(R8, RDI, ncRT)
	a.Load(RCX, R8, rtRel(off("Runtime.blDueN")))
	a.OpImm(Cmp, RCX, int32(lay.konst("blDueRoom")), true)
	a.Jcc(CondAE, back)
	a.Load(R9, RDI, ncCC)
	a.MovImm(RCX, 0)
	a.Store(R9, ccRel(off("closureCode.jitBLTypedMap")), RCX)
	// The table blDueAMD64's way through the barrier's routine reloads.
	a.Store(RDI, ncTable, R13)
	blDueAMD64(a)
	a.Jmp(back)
}

// feedbackBigAMD64 is the feedback variant's handler of op, an operator
// plain's handler makes of two BigInts held in their Values (feedback.go,
// feedbackBigOps), of R[A] and R[B] where ab, else of R[B] and R[C]: where
// both are such BigInts and the site's marks (regCode's bigSeen) have none
// of its register pc, the exit stub, through the table, for Go to make
// the operation and its mark; plain's handler of op otherwise. Where x is
// not nil, the lattice's code (latticeAMD64) comes in at its labels: at
// x.none the operands' words are loaded into RDX and R8, as the lattice
// loads them; at x.check, they are, and are looked at; at x.known, both
// are such BigInts. It uses RSI, RDX, RCX, R8 and R9, which plain's
// handlers and the exit stub set before they read them.
func feedbackBigAMD64(a *Asm, v *variant, op bytecode.ROp, ab bool, x *latticeExitsAMD64, plain func(main bool)) {
	plainOp, exit := a.NewLabel(), a.NewLabel()
	seen, kinds := feedbackBigSeen(), feedbackBigKinds()
	// The operands' registers' offsets in the window, as decA, decB and
	// decC make them: their 16-bit indexes times 16.
	shifts := [2]uint8{28, 44}
	if ab {
		shifts = [2]uint8{12, 28}
	}
	if x != nil {
		a.Bind(x.none)
	}
	for i, sh := range shifts {
		a.MovRR(RSI, RAX)
		a.ShiftImm(Shr, RSI, sh, true)
		a.OpImm(And, RSI, 0xFFFF0, false)
		a.LoadIdx(latticeWordsAMD64(2)[i], R12, RSI, 1, 0)
	}
	if x != nil {
		a.Bind(x.check)
	}
	a.MovImm(RCX, shortBigBase)
	for _, w := range latticeWordsAMD64(2) {
		a.Op(Cmp, w, RCX, true)
		a.Jcc(CondB, plainOp)
	}
	if x != nil {
		a.Bind(x.known)
	}
	// Two BigInts held in their Values: the site's marks, none yet.
	a.Load(R9, RDI, ncRC)
	a.Load(R9, R9, seen)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, exit)
	// The register pc, the word of its bit, and the bit.
	a.MovRR(RCX, RBX)
	a.Load(RDX, RDI, ncCodeBase)
	a.Op(Sub, RCX, RDX, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.MovRR(RSI, RCX)
	a.ShiftImm(Shr, RSI, 5, true)
	a.OpImm(And, RCX, 31, false)
	for i, k := range kinds {
		dst := R8
		if i > 0 {
			dst = RDX
		}
		a.Load(dst, R9, k)
		a.LeaIdx(dst, dst, RSI, 4, 0)
		a.LoadU32(dst, dst, 0)
		if i > 0 {
			a.Op(Or, R8, RDX, false)
		}
	}
	a.Bt(R8, RCX)
	a.Jcc(CondB, plainOp)
	a.Bind(exit)
	a.JmpMem(R13, 8*slotExit)
	a.Bind(plainOp)
	plain(x == nil)
}

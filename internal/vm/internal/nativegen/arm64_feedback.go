package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// feedbackARM64 is the feedback variant's own handlers on arm64, as
// feedbackAMD64 makes amd64's: each counts, in the counts the top frame's
// cc has, or looks at its BigInts (feedbackBigARM64), and goes on in
// plain's handler of its operation, through the
// table, R21, by a load into R16 and a jump through it. At a handler's
// start rW is the instruction and R16 the handler's address; the count
// uses rC, rD, rS, r8 and r9, which plain's handlers set before they read
// them.
func feedbackARM64(v *variant) (*block, error) {
	a := &Asm{}
	counts, tick, enters := feedbackCounts(), feedbackTick(), feedbackEnters()
	at := map[bytecode.ROp]int{}
	labels := map[bytecode.ROp]Label{}
	// The baseline budget's due paths (blTickARM64), laid after the
	// handlers.
	var cold []func()
	keep := func(f func()) { cold = append(cold, f) }
	for _, op := range handlerOps {
		if !v.has(op) {
			continue
		}
		l := a.NewLabel()
		a.Bind(l)
		labels[op] = l
		if unfused, ok := feedbackUnfused[op]; ok {
			a.Load(rJ, rTab, 8*int32(unfused))
			a.Br(rJ)
			continue
		}
		if jumps, bc := feedbackJumps(op); jumps {
			feedbackEdgeARM64(a, bc, keep)
		}
		if partner, ok := latticeStepPartner(op); ok {
			// A step-and-branch: its partner's lattice, as amd64's.
			tail := latticeStepARM64(a, partner)
			a.Load(rJ, rTab, 8*int32(v.slotPlain(op)))
			a.Br(rJ)
			tail()
			continue
		}
		if elemWriteRecords(op) {
			// The element write's type, then plain's handler.
			elemWriteARM64(a, op)
			a.Load(rJ, rTab, 8*int32(v.slotPlain(op)))
			a.Br(rJ)
			continue
		}
		if elemLatticeRecords(op) {
			// The element lattice, then plain's handler.
			elemLatticeARM64(a, op)
			a.Load(rJ, rTab, 8*int32(v.slotPlain(op)))
			a.Br(rJ)
			continue
		}
		if latticeRecords(op) {
			// The lattice, then, for an operator that marks BigInts, the
			// marks, of the words the lattice loaded: numbers go on in
			// plain's handler at once.
			var x *latticeExitsARM64
			big, ab := feedbackMarksBig(op)
			if big {
				x = &latticeExitsARM64{none: a.NewLabel(), known: a.NewLabel(), check: a.NewLabel()}
			}
			tail := latticeARM64(a, op, x)
			a.Load(rJ, rTab, 8*int32(v.slotPlain(op)))
			a.Br(rJ)
			if big {
				feedbackBigARM64(a, v, op, ab, x)
			}
			tail()
			continue
		}
		if big, ab := feedbackMarksBig(op); big {
			feedbackBigARM64(a, v, op, ab, nil)
			continue
		}
		if jumps, _ := feedbackJumps(op); jumps {
			a.Load(rJ, rTab, 8*int32(v.slotPlain(op)))
			a.Br(rJ)
			continue
		}
		skip := a.NewLabel()
		a.Load(r9, rCtx, ncCC)
		a.Load(rD, r9, counts+8)
		a.Load(r8, r9, counts)
		if feedbackCountsReturn(op) {
			// counts[0]++, the function's runs.
			a.Cbz(rD, skip, true)
		} else {
			// counts[1+C]++, the calls at site C.
			a.ShiftImm(Lsr, rC, rW, 48, true)
			a.AddImm(rC, rC, 1, true)
			a.Cmp(rC, rD, true)
			a.BCond(HS, skip)
			a.AddLsl(r8, r8, rC, 3)
		}
		a.Load(rS, r8, 0)
		a.AddImm(rS, rS, 1, true)
		a.Store(r8, 0, rS)
		if op == bytecode.RCallWT || op == bytecode.RCallMWT {
			feedbackDeepARM64(a)
		}
		a.Bind(skip)
		if !feedbackCountsReturn(op) {
			// The callee's tier, where the site's cache holds it.
			skip = a.NewLabel()
			blCalleeARM64(a, skip)
			a.Bind(skip)
		}
		if feedbackCountsReturn(op) {
			// The budget's work left, less the run's -- the return's
			// position plus one, rC -- and the next call Go's at none, as
			// amd64's.
			left := a.NewLabel()
			blRunWorkARM64(a)
			a.Load(rS, r9, tick)
			a.Op(Subs, rS, rS, rC, true)
			a.Store(r9, tick, rS)
			a.BCond(GT, left)
			a.MovImm(rD, 1)
			a.Store8(r9, enters, rD)
			a.Bind(left)
			// The baseline tier's budget: the run's work, rC still.
			blTickARM64(a, false, keep)
			// The lattice's last byte: the function has run to a return.
			latticeRanARM64(a)
			// The caller's tier: the baseline table where its template
			// has baseline code, for the return's dispatch to go on there.
			skip = a.NewLabel()
			blCallerARM64(a, skip)
			a.Bind(skip)
		}
		a.Load(rJ, rTab, 8*int32(v.slotPlain(op)))
		a.Br(rJ)
	}
	for _, f := range cold {
		f()
	}
	resume, typedResume := Label(-1), Label(-1)
	bridgeLate, bridge := bridgeARM64(a, v)
	if v.baseline {
		resume = blResumeARM64(a)
		typedResume = blResumeTypedARM64(a)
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
	}
	return b, nil
}

// blCalleeARM64 is blCalleeAMD64 on arm64: rTab, and the context's table,
// the baseline table where the callee call site C's cache holds has
// baseline code. It uses rC, rD, r8 and r9, and goes on at skip, which its
// caller binds after it.
// feedbackDeepARM64 is amd64's feedbackDeepAMD64: the count at r8 of a
// call in tail position noted where the stack is deep. It uses rC and rD.
func feedbackDeepARM64(a *Asm) {
	shallow := a.NewLabel()
	a.Load(rD, rCtx, ncRT)
	a.Load(rD, rD, offRtFrameDepth)
	a.CmpImm(rD, int64(tailCallDepth), true)
	a.BCond(LT, shallow)
	countDeepARM64(a, r8)
	a.Bind(shallow)
}

// countDeepARM64 sets the top bit (vm's jitCountDeep) of the count at p,
// using rC and rD.
func countDeepARM64(a *Asm, p Reg) {
	a.Load(rC, p, 0)
	a.MovImm(rD, lay.konst("jitCountDeep"))
	a.Op(Orr, rC, rC, rD, true)
	a.Store(p, 0, rC)
}

func blCalleeARM64(a *Asm, skip Label) {
	a.ShiftImm(Lsr, rC, rW, 48, true)
	a.Load(r9, rCtx, ncCC)
	a.Load(rD, r9, offCCRegCalls+8)
	a.Cmp(rC, rD, true)
	a.BCond(HS, skip)
	a.MovImm(r8, uint64(sizeE))
	a.Mul(rC, rC, r8)
	a.Load(rD, r9, offCCRegCalls)
	a.Op(Add, rC, rC, rD, true)
	a.Load(r8, rC, offECl)
	a.Cbz(r8, skip, true)
	a.Load(r8, r8, offClCode)
	a.Cbz(r8, skip, true)
	a.Load(rD, rCtx, ncCCBase)
	a.Op(Add, r8, r8, rD, true)
	a.Load(rD, r8, ccRel(off("closureCode.jitBLMap")))
	a.Cbz(rD, skip, true)
	a.Load(rTab, rTab, 8*int32(blSlotBL()))
	a.Store(rCtx, ncTable, rTab)
}

// blCallerARM64 is blCallerAMD64 on arm64: rTab, and the context's table,
// the baseline table where the caller a return goes back to has baseline
// code. It uses rD, r8 and r9, and goes on at skip, which its caller binds
// after it.
func blCallerARM64(a *Asm, skip Label) {
	a.Load(r8, rCtx, ncDepth)
	a.Cbz(r8, skip, true)
	a.Load(r9, rCtx, ncRC)
	a.LoadS32(rD, r9, offRCLocals)
	a.AddLsl(r8, rRegs, rD, 3)
	a.Load(r8, r8, recClos)
	a.Cbz(r8, skip, true)
	a.Load(r8, r8, offClCode)
	a.Load(rD, rCtx, ncCCBase)
	a.Op(Add, r8, r8, rD, true)
	a.Load(rD, r8, ccRel(off("closureCode.jitBLMap")))
	a.Cbz(rD, skip, true)
	a.Load(rTab, rTab, 8*int32(blSlotBL()))
	a.Store(rCtx, ncTable, rTab)
}

// blResumeARM64 is blResumeAMD64 on arm64, the resume stub: at a dispatch
// in a frame whose template has baseline code -- rIP the instruction, rW
// its word -- a jump to the instruction's code by the template's pc map,
// the baseline table kept the context's; where the template has none, the
// frame goes on in the interpreter, rTab and the context's table the
// feedback table, the instruction dispatched again through it.
func blResumeARM64(a *Asm) Label { return blResumeOfARM64(a, "closureCode.jitBLMap", blSlotInterp()) }

// blResumeTypedARM64 is blResumeTypedAMD64 on arm64: the typed baseline
// table's resume stub, by the template's typed pc map, a template whose
// code was let go of while its module lives (blTypedDueMap) noted as due
// first, out of line (blNoteTypedARM64).
func blResumeTypedARM64(a *Asm) Label {
	resume, down, note, back := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(resume)
	a.Load(rD, rCtx, ncCC)
	a.Load(rD, rD, ccRel(off("closureCode.jitBLTypedMap")))
	a.CmpImm(rD, int64(lay.konst("blTypedDueMap")), true)
	a.BCond(LS, down)
	a.Load(rT, rCtx, ncCodeBase)
	a.Op(Sub, rC, rIP, rT, true)
	a.ShiftImm(Lsr, rC, rC, 1, true)
	a.Op(Add, rC, rC, rD, true)
	a.LoadU32(rC, rC, 8)
	a.Load(rT, rD, 0)
	a.Op(Add, rC, rC, rT, true)
	a.Store(rCtx, ncTable, rTab)
	a.Br(rC)
	a.Bind(down)
	a.BCond(EQ, note)
	a.Bind(back)
	a.Load(rTab, rTab, 8*int32(typedBLSlotInterp()))
	a.Store(rCtx, ncTable, rTab)
	a.AndImm(rC, rW, 0xFF, true)
	a.LoadIdx(rJ, rTab, rC, true)
	a.Br(rJ)
	a.Bind(note)
	blNoteTypedARM64(a, back)
	return resume
}

// blNoteTypedARM64 is blNoteTypedAMD64 on arm64: the template noted as due
// (blDueARM64) and its word cleared, where the ring has room; it goes on
// at back, rW the instruction.
func blNoteTypedARM64(a *Asm, back Label) {
	a.Load(r8, rCtx, ncRT)
	a.Load(rC, r8, rtRel(off("Runtime.blDueN")))
	a.CmpImm(rC, int64(lay.konst("blDueRoom")), true)
	a.BCond(HS, back)
	a.Load(r9, rCtx, ncCC)
	a.Store(r9, ccRel(off("closureCode.jitBLTypedMap")), ZR)
	// The table blDueARM64's way through the barrier's routine reloads.
	a.Store(rCtx, ncTable, rTab)
	blDueARM64(a)
	a.B(back)
}

// blResumeOfARM64 is a resume stub by the pc map at the cc's field
// mapField, going back to the table at its table's slot interp where the
// template has none.
func blResumeOfARM64(a *Asm, mapField string, interp int) Label {
	resume, down := a.NewLabel(), a.NewLabel()
	a.Bind(resume)
	a.Load(rD, rCtx, ncCC)
	a.Load(rD, rD, ccRel(off(mapField)))
	a.Cbz(rD, down, true)
	a.Load(rT, rCtx, ncCodeBase)
	a.Op(Sub, rC, rIP, rT, true)
	a.ShiftImm(Lsr, rC, rC, 1, true)
	a.Op(Add, rC, rC, rD, true)
	a.LoadU32(rC, rC, 8)
	a.Load(rT, rD, 0)
	a.Op(Add, rC, rC, rT, true)
	a.Store(rCtx, ncTable, rTab)
	a.Br(rC)
	a.Bind(down)
	a.Load(rTab, rTab, 8*int32(interp))
	a.Store(rCtx, ncTable, rTab)
	a.AndImm(rC, rW, 0xFF, true)
	a.LoadIdx(rJ, rTab, rC, true)
	a.Br(rJ)
	return resume
}

// feedbackEdgeARM64 counts a backward jump, as amd64's feedbackEdgeAMD64:
// its offset int32(BC) where bc, else SC, of the work its function's
// budget has left for back edges, and, where none is left, the interrupt
// budget, rBud, ended. It uses rC, r8 and r9, which plain's handlers set
// before they read them.
func feedbackEdgeARM64(a *Asm, bc bool, later func(func())) {
	fwd := a.NewLabel()
	if bc {
		a.Sbfx(rC, rW, 32, 32)
	} else {
		a.Sbfx(rC, rW, 48, 16)
	}
	a.CmpImm(rC, 0, true)
	a.BCond(GE, fwd)
	a.Load(r9, rCtx, ncCC)
	a.Load(r8, r9, feedbackEdges())
	a.Op(Add, r8, r8, rC, true)
	a.Store(r9, feedbackEdges(), r8)
	toBL := a.NewLabel()
	a.CmpImm(r8, 0, true)
	a.BCond(GT, toBL)
	a.Load(r8, rCtx, ncRT)
	a.Load(rT, r8, offRtEdgeCredit)
	a.Op(Sub, rT, rT, rBud, true)
	a.AddImm(rT, rT, 1, true)
	a.Store(r8, offRtEdgeCredit, rT)
	a.MovImm(rBud, 1)
	a.Bind(toBL)
	// The baseline tier's budget: the back edge's distance.
	blTickARM64(a, true, later)
	// A frame of a template with baseline code goes on in it at its back
	// edge, as amd64's.
	a.Load(r8, r9, ccRel(off("closureCode.jitBLMap")))
	a.Cbz(r8, fwd, true)
	a.Load(rTab, rTab, 8*int32(blSlotBL()))
	a.Store(rCtx, ncTable, rTab)
	a.Bind(fwd)
}

// feedbackBigARM64 is feedbackBigAMD64's handler on arm64: where op's two
// operands, R[A] and R[B] where ab, else R[B] and R[C], are BigInts held
// in their Values and the site's marks have none of its register pc, the
// exit stub, through the table; plain's handler of op otherwise. Where x
// is not nil, the lattice's code (latticeARM64) comes in at its labels, as
// at feedbackBigAMD64's, the words in rK and r8. It uses rC, rD, rS, rK,
// r8, r9 and rJ, which plain's handlers and the exit stub set before they
// read them.
func feedbackBigARM64(a *Asm, v *variant, op bytecode.ROp, ab bool, x *latticeExitsARM64) {
	plainOp, exit := a.NewLabel(), a.NewLabel()
	seen, kinds := feedbackBigSeen(), feedbackBigKinds()
	// The operands' 16-bit register indexes' places in the instruction,
	// as regA, regB and regC read them.
	lsbs := [2]uint8{32, 48}
	if ab {
		lsbs = [2]uint8{16, 32}
	}
	words := latticeWordsARM64(2)
	if x != nil {
		a.Bind(x.none)
	}
	for i, lsb := range lsbs {
		a.Ubfx(rS, rW, lsb, 16)
		a.AddLsl(rS, rRegs, rS, 3)
		a.Load(words[i], rS, 0)
	}
	if x != nil {
		a.Bind(x.check)
	}
	a.MovImm(rC, shortBigBase)
	a.MovImm(rD, heapBigBits>>32)
	for _, w := range words {
		ok := a.NewLabel()
		a.Cmp(w, rC, true)
		a.BCond(HS, ok)
		a.ShiftImm(Lsr, rS, w, 32, true)
		a.Cmp(rS, rD, true)
		a.BCond(NE, plainOp)
		a.Bind(ok)
	}
	if x != nil {
		a.Bind(x.known)
	}
	// Two BigInts: the site's marks, none yet.
	a.Load(r9, rCtx, ncRC)
	a.Load(r9, r9, seen)
	a.Cbz(r9, exit, true)
	// The register pc, the word of its bit, and the bit.
	a.Load(rD, rCtx, ncCodeBase)
	a.Op(Sub, rC, rIP, rD, true)
	a.ShiftImm(Lsr, rC, rC, 3, true)
	a.ShiftImm(Lsr, rS, rC, 5, true)
	a.AndImm(rC, rC, 31, true)
	for i, k := range kinds {
		dst := r8
		if i > 0 {
			dst = rD
		}
		a.Load(dst, r9, k)
		a.AddLsl(dst, dst, rS, 2)
		a.LoadU32(dst, dst, 0)
		if i > 0 {
			a.Op(Orr, r8, r8, rD, true)
		}
	}
	a.ShiftReg(Lsr, r8, r8, rC, true)
	a.TstImm(r8, 1, true)
	a.BCond(NE, plainOp)
	a.Bind(exit)
	a.Load(rJ, rTab, 8*slotExit)
	a.Br(rJ)
	a.Bind(plainOp)
	a.Load(rJ, rTab, 8*int32(v.slotPlain(op)))
	a.Br(rJ)
}

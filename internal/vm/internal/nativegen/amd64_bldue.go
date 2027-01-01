package nativegen

import (
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// The baseline tier's budget (package vm's closureCode's blLeft): the
// feedback dispatcher's returns add the run's work, the returning
// instruction's position, as V8's Return spends a function's budget, and
// its back edges their distances; the add that overflows has spent it,
// and the template is noted as due in the runtime's ring (Runtime's blDue),
// which Go reads at its next stop (blDrain) -- never entered for it, as
// V8's tick enqueues a function for the batch compiler. Baseline
// code counts nothing: its template has it.

// blRunWorkAMD64 puts in RCX the work of the run a return at RBX ends: its
// position, plus one.
func blRunWorkAMD64(a *Asm) {
	a.MovRR(RCX, RBX)
	a.OpMem(Sub, RCX, RDI, ncCodeBase, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.OpImm(Add, RCX, 1, true)
}

// blTickAMD64 counts RCX's work of the budget of R9's template -- RCX
// added, or, where neg, the negative distance of a back edge taken away --
// and, where the count overflows, notes the template as due, out of line
// (later). It uses R8; on the due path RCX, R8 and R9 too, R9 the
// template again after it, and, where it stores through the barrier, every
// scratch register, the pinned ones put back from the context and RAX
// the instruction again.
func blTickAMD64(a *Asm, neg bool, later func(func())) {
	due, back := a.NewLabel(), a.NewLabel()
	left := ccRel(off("closureCode.blLeft"))
	a.Load(R8, R9, left)
	if neg {
		a.Op(Sub, R8, RCX, true)
	} else {
		a.Op(Add, R8, RCX, true)
	}
	a.Store(R9, left, R8)
	a.Jcc(CondO, due)
	a.Bind(back)
	later(func() {
		a.Bind(due)
		blDueAMD64(a)
		a.Jmp(back)
	})
}

// blDueAMD64 notes R9's template as due: its address appended to the
// runtime's ring through the barrier's routine while the collector marks;
// where the ring is full, its count armed to come due again after
// blDueRetry more work. Either way the interrupt budget, R11, is cut to
// the runtime's blDuePoll -- 1 with the baseline tier alone, so that Go's
// poll at the next back edge or call reads the ring: a poll, not a call
// through Go -- what is cut taken off the runtime's credit (vm's
// setBackEdges). The polls' stamp (vm's edgeStamp) stays: only optimized code
// reads it, and with the baseline tier alone there is none.
func blDueAMD64(a *Asm) {
	full, marking, cont, done := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	dueN, due := rtRel(off("Runtime.blDueN")), rtRel(off("Runtime.blDue"))
	a.Load(R8, RDI, ncRT)
	a.Load(RCX, R8, dueN)
	a.OpImm(Cmp, RCX, int32(lay.konst("blDueRoom")), true)
	a.Jcc(CondAE, full)
	a.IncMem(R8, dueN)
	a.LeaIdx(R8, R8, RCX, 8, due)
	// The template's address: the context's cc, less its base.
	a.MovRR(RCX, R9)
	a.OpMem(Sub, RCX, RDI, ncCCBase, true)
	a.MovRR32(R9, R10)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondNE, marking)
	a.Store(R8, 0, RCX)
	a.Jmp(done)
	a.Bind(marking)
	a.MovRR(RAX, R8)
	a.Store(RDI, ncIP, RBX)
	a.Store(RDI, ncBudget, R11)
	a.LeaLabel(R11, cont)
	a.JmpMem(RDI, ncStore)
	a.Bind(cont)
	a.Load(RBX, RDI, ncIP)
	a.Load(R12, RDI, ncRegs)
	a.Load(R13, RDI, ncTable)
	a.Load(R15, RDI, ncIC)
	a.Load(R11, RDI, ncBudget)
	a.Load(R10, RDI, ncTagBase)
	a.Load(RAX, RBX, 0)
	a.Jmp(done)
	a.Bind(full)
	a.Load(R9, RDI, ncCC)
	a.MovImm(R8, uint64(1<<63-1-lay.konst("blDueRetry")+1))
	a.Store(R9, ccRel(off("closureCode.blLeft")), R8)
	a.Bind(done)
	// The interrupt budget cut to the runtime's blDuePoll.
	keep := a.NewLabel()
	a.Load(R9, RDI, ncRT)
	a.Load(R8, R9, rtRel(off("Runtime.blDuePoll")))
	a.Op(Cmp, R11, R8, true)
	a.Jcc(CondLE, keep)
	a.Op(Sub, R11, R8, true)
	a.SubToMem(R9, offRtEdgeCredit, R11)
	a.MovRR(R11, R8)
	a.Bind(keep)
	a.Load(R9, RDI, ncCC)
}

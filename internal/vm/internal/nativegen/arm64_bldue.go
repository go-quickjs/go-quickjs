package nativegen

import (
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// blRunWorkARM64 puts in rC the work of the run a return at rIP ends, as
// amd64's blRunWorkAMD64. It uses rD.
func blRunWorkARM64(a *Asm) {
	a.Load(rD, rCtx, ncCodeBase)
	a.Op(Sub, rC, rIP, rD, true)
	a.ShiftImm(Lsr, rC, rC, 3, true)
	a.AddImm(rC, rC, 1, true)
}

// blTickARM64 counts rC's work of the budget of r9's template, as amd64's
// blTickAMD64: rC added, or, where neg, the negative distance of a back
// edge taken away; where the count overflows, the template noted as due,
// out of line (later). It uses r8; on the due path rC, rD, r8 and r9 too,
// r9 the template again after it, and, where it stores through the
// barrier, every scratch register, the pinned ones put back from the
// context and rW the instruction again.
func blTickARM64(a *Asm, neg bool, later func(func())) {
	due, back := a.NewLabel(), a.NewLabel()
	left := ccRel(off("closureCode.blLeft"))
	a.Load(r8, r9, left)
	if neg {
		a.Op(Subs, r8, r8, rC, true)
	} else {
		a.Op(Adds, r8, r8, rC, true)
	}
	a.Store(r9, left, r8)
	a.BCond(VS, due)
	a.Bind(back)
	later(func() {
		a.Bind(due)
		blDueARM64(a)
		a.B(back)
	})
}

// blDueARM64 notes r9's template as due, as amd64's blDueAMD64: its
// address appended to the runtime's ring, through nativeStoreRef while the
// collector marks (the slot in R0, rW, and the pointer in R1, rC, its way
// back in rJ); where the ring is full, its count armed to come due again
// after blDueRetry more work. Either way the interrupt budget, rBud, is
// cut to the runtime's blDuePoll, as amd64's.
func blDueARM64(a *Asm) {
	full, marking, cont, done := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	dueN, due := rtRel(off("Runtime.blDueN")), rtRel(off("Runtime.blDue"))
	left := ccRel(off("closureCode.blLeft"))
	a.Load(r8, rCtx, ncRT)
	a.Load(rC, r8, dueN)
	a.CmpImm(rC, int64(lay.konst("blDueRoom")), true)
	a.BCond(HS, full)
	a.AddImm(rD, rC, 1, true)
	a.Store(r8, dueN, rD)
	a.AddLsl(r8, r8, rC, 3)
	a.AddImm(r8, r8, int64(due), true)
	// The template's address: the context's cc, less its base.
	a.Load(rD, rCtx, ncCCBase)
	a.Op(Sub, rC, r9, rD, true)
	a.Cbnz(rWB, marking, false)
	a.Store(r8, 0, rC)
	a.B(done)
	a.Bind(marking)
	a.MovRR(rW, r8)
	a.Store(rCtx, ncIP, rIP)
	a.Store(rCtx, ncBudget, rBud)
	a.Adr(rJ, cont)
	a.Load(rK, rCtx, ncStore)
	a.Br(rK)
	a.Bind(cont)
	a.Load(rIP, rCtx, ncIP)
	a.Load(rRegs, rCtx, ncRegs)
	a.Load(rTab, rCtx, ncTable)
	a.Load(rIC, rCtx, ncIC)
	a.Load(rBud, rCtx, ncBudget)
	a.Load(rTag, rCtx, ncTagBase)
	a.Load(rCage, rCtx, ncCageBase)
	a.Load(rObjBits, rCtx, ncObjBits)
	a.Load(rW, rIP, 0)
	a.B(done)
	a.Bind(full)
	a.Load(r9, rCtx, ncCC)
	a.MovImm(r8, uint64(1<<63-1-lay.konst("blDueRetry")+1))
	a.Store(r9, left, r8)
	a.Bind(done)
	// The interrupt budget cut to the runtime's blDuePoll.
	keep := a.NewLabel()
	a.Load(r9, rCtx, ncRT)
	a.Load(r8, r9, rtRel(off("Runtime.blDuePoll")))
	a.Cmp(rBud, r8, true)
	a.BCond(LE, keep)
	a.Op(Sub, rBud, r8, rBud, true)
	a.Load(rC, r9, offRtEdgeCredit)
	a.Op(Add, rC, rC, rBud, true)
	a.Store(r9, offRtEdgeCredit, rC)
	a.MovRR(rBud, r8)
	a.Bind(keep)
	a.Load(r9, rCtx, ncCC)
}

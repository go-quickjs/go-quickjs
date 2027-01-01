package nativegen

import (
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// Closures and the upvalues they capture, as amd64's (amd64_closure.go)
// in arm64's instructions.

// closeUps closes the upvalues open on the top frame whose slots lie in
// [scratch sV0, scratch sV1), as amd64's.
func (g *armGen) closeUps() {
	a := g.a
	loop, chkRange, keep, moved, next, done, clr, clrDone, ret :=
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(),
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(rS, rCtx, ncNF)
	a.Load(rC, rS, offFOpenUp+8)
	a.Cbz(rC, ret, true)
	a.Store(rCtx, scr(sI), ZR)
	a.Store(rCtx, scr(sKa), ZR)
	a.Store(rCtx, scr(sEnd), rC)
	a.Bind(loop)
	a.Load(rC, rCtx, scr(sI))
	g.cmpMem(rC, rCtx, scr(sEnd))
	a.BCond(GE, done)
	a.Load(rS, rCtx, ncNF)
	a.Load(rD, rS, offFOpenUp)
	a.AddLsl(rT, rD, rC, 2)
	a.LoadU32(r8, rT, 0) // cellRef
	a.MovImm(r9, 0)
	a.Cbz(r8, chkRange, false)
	g.refToPtrFast(rS, r8) // cellPtr in rS
	a.LoadU32(r9, rS, offHdrAux32)
	g.refToPtrFast(r9, r9) // slotPtr in r9
	a.Bind(chkRange)
	g.cmpMem(r9, rCtx, scr(sV0))
	a.BCond(LO, keep)
	g.cmpMem(r9, rCtx, scr(sV1))
	a.BCond(HS, keep)
	// In range: close open cell in place (Heap.CloseCell).
	a.Cbz(r8, next, false)
	a.LoadU16(rT, rS, offHdrAux16)
	a.TstImm(rT, uint64(heapCellOpen), false)
	a.BCond(EQ, next)
	a.Load(rC, r9, 0)
	a.Store(rS, offCellValue, rC)
	a.AddImm(rT, r8, 1, false)
	a.Store32(rS, offHdrAux32, rT)
	a.LoadU16(rT, rS, offHdrAux16)
	a.AndImm(rT, rT, uint64(^uint16(heapCellOpen)), false)
	a.Store16(rS, offHdrAux16, rT)
	g.objBarrier(rS, r8, rC, next)
	a.B(next)
	// Kept: at the list's next kept place.
	a.Bind(keep)
	a.Load(rC, rCtx, scr(sKa))
	g.cmpMem(rC, rCtx, scr(sI))
	a.BCond(EQ, moved)
	a.AddLsl(rT, rD, rC, 2)
	a.Store32(rT, 0, r8)
	a.Bind(moved)
	a.AddImm(rC, rC, 1, true)
	a.Store(rCtx, scr(sKa), rC)
	a.Bind(next)
	a.Load(rC, rCtx, scr(sI))
	a.AddImm(rC, rC, 1, true)
	a.Store(rCtx, scr(sI), rC)
	a.B(loop)
	// The room past the kept cleared; the length the kept's.
	a.Bind(done)
	a.Load(rS, rCtx, ncNF)
	a.Load(rD, rS, offFOpenUp)
	a.Load(rC, rCtx, scr(sKa))
	a.Load(r9, rCtx, scr(sEnd))
	a.Bind(clr)
	a.Cmp(rC, r9, true)
	a.BCond(GE, clrDone)
	a.AddLsl(rT, rD, rC, 2)
	a.Store32(rT, 0, ZR)
	a.AddImm(rC, rC, 1, true)
	a.B(clr)
	a.Bind(clrDone)
	a.Load(rS, rCtx, ncNF)
	a.Load(rC, rCtx, scr(sKa))
	a.Store(rS, offFOpenUp+8, rC)
	a.Bind(ret)
}

// closeRegs is close_regs, as amd64's.
func (g *armGen) closeRegs() {
	a := g.a
	g.regA(rD)
	a.Store(rCtx, scr(sV0), rD)
	a.Ubfx(rC, rW, 32, 16)
	a.AddLsl(rC, rD, rC, 3)
	a.Store(rCtx, scr(sV1), rC)
	g.closeUps()
	g.next()
}

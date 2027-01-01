package nativegen

import (
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// Closures and the upvalues they capture (docs/register-interpreter.md,
// "Closures and upvalues"): close_regs and a return's closing of the
// upvalues open on a frame, done here as regCloseRegs and
// regCloseUpvalues do them, and closure_w's closure, made by Go's
// regClosure through a call of nativeClosure with no exit.

// closeUps closes the upvalues open on the top frame whose slots lie in
// [scratch sV0, scratch sV1), as regCloseRegs does: each one's value
// copied into its engine-heap KindCell (Heap.CloseCell) and its Aux32
// pointed at cell+8 with CellOpen cleared (plus StickyImmix object barrier),
// the others kept in order and the list's room past them cleared. On the
// engine heap frame.openUpvalues holds 4-byte uint32 heap.Refs (no Go
// pointers), so compacting and clearing need no Go write barrier; loop
// state stays in scratch (sI, sEnd, sKa) across any callRememberObj call.
func (g *nativeGen) closeUps() {
	a := g.a
	loop, chkRange, keep, moved, next, done, clr, clrDone, ret :=
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(),
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(RSI, RDI, ncNF)
	a.Load(RCX, RSI, offFOpenUp+8)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, ret)
	a.StoreImm(RDI, scr(sI), 0)
	a.StoreImm(RDI, scr(sKa), 0)
	a.Store(RDI, scr(sEnd), RCX)
	a.Bind(loop)
	a.Load(RCX, RDI, scr(sI))
	a.CmpMem(RCX, RDI, scr(sEnd), true)
	a.Jcc(CondGE, done)
	a.Load(RSI, RDI, ncNF)
	a.Load(RDX, RSI, offFOpenUp)
	a.LeaIdx(RAX, RDX, RCX, 4, 0)
	a.LoadU32(R8, RAX, 0) // cellRef
	a.Op(Xor, R9, R9, false)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, chkRange)
	g.refToPtr(RSI, R8, RAX) // cellPtr in RSI
	a.LoadU32(R9, RSI, offHdrAux32)
	g.refToPtr(R9, R9, RAX) // slotPtr in R9
	a.Bind(chkRange)
	a.CmpMem(R9, RDI, scr(sV0), true)
	a.Jcc(CondB, keep)
	a.CmpMem(R9, RDI, scr(sV1), true)
	a.Jcc(CondAE, keep)
	// In range: close open cell in place (Heap.CloseCell).
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, next)
	a.LoadU16(RAX, RSI, offHdrAux16)
	a.OpImm(And, RAX, int32(heapCellOpen), false)
	a.Jcc(CondE, next)
	a.Load(RCX, R9, 0)
	a.Store(RSI, offCellValue, RCX)
	a.MovRR32(RAX, R8)
	a.OpImm(Add, RAX, 1, false)
	a.Store32(RSI, offHdrAux32, RAX)
	a.LoadU16(RAX, RSI, offHdrAux16)
	a.OpImm(And, RAX, int32(^heapCellOpen), false)
	a.Store16(RSI, offHdrAux16, RAX)
	g.objBarrier(RSI, R8, RCX, RAX, next)
	a.Jmp(next)
	// Kept: at the list's next kept place.
	a.Bind(keep)
	a.Load(RCX, RDI, scr(sKa))
	a.CmpMem(RCX, RDI, scr(sI), true)
	a.Jcc(CondE, moved)
	a.LeaIdx(RAX, RDX, RCX, 4, 0)
	a.Store32(RAX, 0, R8)
	a.Bind(moved)
	a.OpImm(Add, RCX, 1, true)
	a.Store(RDI, scr(sKa), RCX)
	a.Bind(next)
	a.Load(RCX, RDI, scr(sI))
	a.OpImm(Add, RCX, 1, true)
	a.Store(RDI, scr(sI), RCX)
	a.Jmp(loop)
	// The room past the kept cleared, as clear clears it; the length the
	// kept's.
	a.Bind(done)
	a.Load(RSI, RDI, ncNF)
	a.Load(RDX, RSI, offFOpenUp)
	a.Load(RCX, RDI, scr(sKa))
	a.Load(R9, RDI, scr(sEnd))
	a.Op(Xor, R8, R8, false)
	a.Bind(clr)
	a.Op(Cmp, RCX, R9, true)
	a.Jcc(CondGE, clrDone)
	a.LeaIdx(RAX, RDX, RCX, 4, 0)
	a.Store32(RAX, 0, R8)
	a.OpImm(Add, RCX, 1, true)
	a.Jmp(clr)
	a.Bind(clrDone)
	a.Load(RSI, RDI, ncNF)
	a.Load(RCX, RDI, scr(sKa))
	a.Store(RSI, offFOpenUp+8, RCX)
	a.Bind(ret)
}

// closeRegs is close_regs: the upvalues open on the B registers from
// R[A] closed (closeUps).
func (g *nativeGen) closeRegs() {
	a := g.a
	g.decA(RDX)
	a.Op(Add, RDX, R12, true)
	a.Store(RDI, scr(sV0), RDX)
	a.MovRR(RCX, RAX)
	a.ShiftImm(Shr, RCX, 32, true)
	a.OpImm(And, RCX, 0xFFFF, false)
	a.ShiftImm(Shl, RCX, 3, true)
	a.Op(Add, RCX, RDX, true)
	a.Store(RDI, scr(sV1), RCX)
	g.closeUps()
	g.next()
}

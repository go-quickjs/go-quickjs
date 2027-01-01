package nativegen

import (
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// A cursor's close, a destructuring's step, and a for-of's step:
// amd64_cursor.go's, in arm64's instructions.

// exoticData loads the Go payload pointer from an ExoticHeader object at
// objPtr into dst, jumping to fail if it has none. dst may alias objPtr.
func (g *armGen) exoticData(dst, objPtr Reg, fail Label) {
	a := g.a
	a.Load(dst, objPtr, offExoticExtern)
	a.Cbz(dst, fail, true)
	a.Load(dst, dst, offESData+8)
}

// cursorState loads the *iterState of the ClassCursor Object at [addr] into
// dst, exiting where it holds none: the cursor stepped last by its bits, as
// amd64's. Clobbers rC, r9, rT, rJ; preserves rW.
func (g *armGen) cursorState(dst, addr Reg) {
	a := g.a
	is, at := rtRel(off("Runtime.cursorIs")), rtRel(off("Runtime.cursorAt"))
	another, found := a.NewLabel(), a.NewLabel()
	a.Load(r9, addr, 0)
	a.Load(rC, rCtx, ncRT)
	a.Load(rT, rC, is)
	a.Cmp(r9, rT, true)
	a.BCond(NE, another)
	a.Load(dst, rC, at)
	a.Bind(found)
	g.last = append(g.last, func() {
		a.Bind(another)
		a.Op(Eor, rT, r9, rObjBits, true)
		a.ShiftImm(Lsr, rJ, rT, 32, true)
		a.Cbnz(rJ, g.exit, true)
		a.AddUxtw(dst, rCage, r9, 3)
		a.LoadU8(rC, dst, offHdrKind)
		a.CmpImm(rC, int64(ClassCursor), false)
		a.BCond(NE, g.exit)
		g.exoticData(rC, dst, g.exit)
		a.AddImm(dst, rC, int64(off("iterObject.st")), true)
		a.Load(rC, rCtx, ncRT)
		a.Store(rC, is, r9)
		a.Store(rC, at, dst)
		a.B(found)
	})
}

// iterNext is amd64's iterNext.
func (g *armGen) iterNext(genStep Label) {
	a := g.a
	end := a.NewLabel()
	g.regB(rS)
	g.cursorState(rS, rS)
	a.LoadU8(rC, rS, off("iterState.done"))
	a.Cbnz(rC, g.exit, false)
	a.LoadU32(r8, rS, off("iterState.arr"))
	a.Cbz(r8, genStep, false)
	g.refToPtrFast(r8, r8)
	a.Load(rC, rS, off("iterState.idx"))
	// Past the end of an array of no sparse elements, its length: the
	// cursor done and released, and the loop left, as regIterNext leaves
	// it.
	a.LoadU16(rD, r8, offHdrAux16)
	a.AndImm(rD, rD, uint64(objHasExt|objHasSparseElements), false)
	a.CmpImm(rD, int64(objHasExt), false)
	a.BCond(NE, g.exit)
	a.LoadU32(rD, r8, offArrLen)
	a.Cmp(rC, rD, true)
	a.BCond(HS, end)
	a.LoadU32(rD, r8, offArrElems)
	g.refToPtrFast(rD, rD)
	a.AddLsl(rD, rD, rC, 3)
	a.Load(r9, rD, 0)
	a.Load(rT, rCtx, ncHole)
	a.Cmp(r9, rT, true)
	a.BCond(EQ, g.exit)
	g.incMem(rS, off("iterState.idx"), 1)
	g.storeRegA(r9)
	a.Bind(end)
	a.MovImm(rC, 1)
	a.Store8(rS, off("iterState.done"), rC)
	a.Store8(rS, off("iterState.released"), rC)
	g.immSC(rC)
	g.taken(rC)
}

// iterClose is amd64's iterClose.
func (g *armGen) iterClose() {
	a := g.a
	forIn, done, release, out := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.regB(rS)
	g.cursorState(rS, rS)
	a.LoadU8(rC, rS, off("iterState.forIn"))
	a.Cbnz(rC, forIn, false)
	a.LoadU32(r8, rS, off("iterState.arr"))
	a.LoadU8(rC, rS, off("iterState.done"))
	a.Cbnz(rC, done, false)
	// An array's cursor not done: nothing to call.
	a.Cbz(r8, g.exit, false)
	a.Load(rC, rCtx, ncRT)
	a.Load(rC, rC, offRtRealm)
	a.Load(rC, rC, off("Realm.arrayIterCell"))
	a.Cbz(rC, g.exit, true)
	a.LoadU8(rC, rC, offCellValid)
	a.Cbz(rC, g.exit, false)
	a.B(release)
	a.Bind(done)
	a.Cbz(r8, out, false)
	a.Bind(release)
	a.MovImm(rC, 1)
	a.Store8(rS, off("iterState.released"), rC)
	a.Bind(out)
	g.next()
	a.Bind(forIn)
	a.MovImm(rC, 1)
	a.Store8(rS, off("iterState.done"), rC)
	g.next()
}

// iterStep is amd64's iterStep.
func (g *armGen) iterStep() {
	a := g.a
	end, undef := a.NewLabel(), a.NewLabel()
	g.regB(rS)
	g.cursorState(rS, rS)
	a.LoadU8(rC, rS, off("iterState.done"))
	a.Cbnz(rC, undef, false)
	a.LoadU32(r8, rS, off("iterState.arr"))
	a.Cbz(r8, g.exit, false)
	g.refToPtrFast(r8, r8)
	a.Load(rC, rS, off("iterState.idx"))
	a.LoadU16(rD, r8, offHdrAux16)
	a.AndImm(rD, rD, uint64(objHasExt|objHasSparseElements), false)
	a.CmpImm(rD, int64(objHasExt), false)
	a.BCond(NE, g.exit)
	a.LoadU32(rD, r8, offArrLen)
	a.Cmp(rC, rD, true)
	a.BCond(HS, end)
	a.LoadU32(rD, r8, offArrElems)
	g.refToPtrFast(rD, rD)
	a.AddLsl(rD, rD, rC, 3)
	a.Load(r9, rD, 0)
	a.Load(rT, rCtx, ncHole)
	a.Cmp(r9, rT, true)
	a.BCond(EQ, g.exit)
	g.incMem(rS, off("iterState.idx"), 1)
	g.storeRegA(r9)
	a.Bind(end)
	a.MovImm(rC, 1)
	a.Store8(rS, off("iterState.done"), rC)
	a.Bind(undef)
	a.Load(r9, rCtx, ncUndef)
	g.storeRegA(r9)
}

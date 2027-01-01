package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

const (
	rW       Reg = 0
	rC       Reg = 1
	rD       Reg = 2
	rS       Reg = 3
	r8       Reg = 4
	r9       Reg = 5
	rT       Reg = 6
	rWB      Reg = 7
	rObjBits Reg = 13
	rCage    Reg = 14
	rV0      Reg = 15
	rJ       Reg = 16
	rK       Reg = 17
	rIP      Reg = 19
	rRegs    Reg = 20
	rTab     Reg = 21
	rIC      Reg = 22
	rBud     Reg = 23
	rTag     Reg = 24
	rCtx     Reg = 25
	rFn      Reg = 26
)

type cc int

const (
	ccA cc = iota
	ccAE
	ccB
	ccBE
	ccNE
)

func (c cc) f() Cond {
	return [...]Cond{ccA: GT, ccAE: GE, ccB: LT, ccBE: LE, ccNE: NE}[c]
}

// enterCall / enterNew / enterThrough / enterApply distinguish call entry modes
// in enter().
const (
	enterCall = iota
	enterNew
	enterThrough
	enterApply
)

// armGen emits arm64 native handlers for the 8-byte engine heap.
type armGen struct {
	a         *Asm
	v         *variant
	op        bytecode.ROp
	exit      Label
	exitRet   Label
	exitAfter Label
	contB     Label
	contA     Label
	contSuper Label
	genRet    Label
	genObj    Label
	initL     Label
	initMade  bool
	megaMiss  Label
	megaRet   Label
	megaEntry [len(megaEntryOps)]Label
	late      []func()
	calls     []func()
	near      []func()
	after     []func()
	final     []func()
	mega      []func()
	megaIdx   []func()
	// last is what is laid after all the other code: a path that came later,
	// which there moves none of what a loop's sets of the op cache were
	// counted with.
	last  []func()
	exits []Label

	owned, jitting, bridging, inPlace, linking, farBarrier bool
	callCount                                              int32

	blCont         Label
	bridgeCheckL   Label
	bridgeInL      Label
	levelEndL      Label
	jitInL         Label
	jitInFastL     Label
	jitBackL       Label
	levelBackL     Label
	cmpL           Label
	linkInL        Label
	linkTailL      Label
	linkBackL      Label
	jitInlineL     Label
	jitInlineBackL Label
	jitInFailL     Label
}

func (g *armGen) throwPrefix(cont Label) {
	g.a.Fixed(throwAt, cont, func() { g.a.B(g.exit) })
}

func (g *armGen) dispatch() {
	a := g.a
	a.Load(rW, rIP, 0)
	a.Ubfx(rJ, rW, 0, 8)
	a.LoadIdx(rJ, rTab, rJ, true)
	a.Br(rJ)
}

func (g *armGen) next() {
	if g.owned {
		// On after the call in the caller's baseline code.
		g.a.Load(rJ, rCtx, off("nativeCtx.blNext"))
		g.a.Br(rJ)
		return
	}
	g.a.AddImm(rIP, rIP, 8, true)
	g.dispatch()
}

// regA, regB, regC, regX put the address of operand register in r (8-byte Value).
func (g *armGen) regA(r Reg) { g.a.Ubfx(r, rW, 16, 16); g.a.AddLsl(r, rRegs, r, 3) }
func (g *armGen) regB(r Reg) { g.a.Ubfx(r, rW, 32, 16); g.a.AddLsl(r, rRegs, r, 3) }
func (g *armGen) regC(r Reg) { g.a.ShiftImm(Lsr, r, rW, 48, true); g.a.AddLsl(r, rRegs, r, 3) }
func (g *armGen) regX(r Reg) { g.a.Ubfx(r, rW, 8, 8); g.a.AddLsl(r, rRegs, r, 3) }

func (g *armGen) immSB(r Reg) { g.a.Sbfx(r, rW, 32, 16) }
func (g *armGen) immSC(r Reg) { g.a.ShiftImm(Asr, r, rW, 48, true) }
func (g *armGen) immBC(r Reg) { g.a.ShiftImm(Asr, r, rW, 32, true) }

func (g *armGen) storeImm(base Reg, disp int32, imm int64) {
	if imm == 0 {
		g.a.Store(base, disp, ZR)
		return
	}
	g.a.MovImm(rT, uint64(imm))
	g.a.Store(base, disp, rT)
}

func (g *armGen) incMem(base Reg, disp int32, by int64) {
	g.a.Load(rT, base, disp)
	g.a.AddImm(rT, rT, by, true)
	g.a.Store(base, disp, rT)
}

func (g *armGen) cmpMem(r, base Reg, disp int32) {
	g.a.Load(rT, base, disp)
	g.a.Cmp(r, rT, true)
}

func (g *armGen) cmpMemImm(base Reg, disp int32, imm int64) {
	g.a.Load(rT, base, disp)
	g.a.CmpImm(rT, imm, true)
}

func (g *armGen) addMem(r, base Reg, disp int32) {
	g.a.Load(rT, base, disp)
	g.a.Op(Add, r, r, rT, true)
}

func (g *armGen) outOfLine(fn func()) {
	g.late = append(g.late, fn)
}

func (g *armGen) ptrTo() {
	g.ptrStore()
}

// goFrame turns a 0-based frame index in idx (with runtime in r9) into the
// address of &r.frames[idx>>frameBlockShift][idx&(frameBlockSize-1)] in idx.
// Clobbers rC, rD, rT.
func (g *armGen) goFrame(idx Reg) {
	a := g.a
	a.ShiftImm(Lsr, rC, idx, uint8(frameBlockShift), true)
	a.AddLsl(rC, rC, rC, 1) // *3; LoadIdx scales by 8 -> *24
	a.Load(rD, r9, offRtFrames)
	a.LoadIdx(rD, rD, rC, true)
	a.AndImm(rT, idx, uint64(frameBlockSize-1), true)
	a.MovImm(rC, uint64(sizeFrame))
	a.Mul(rT, rT, rC)
	a.Op(Add, idx, rD, rT, true)
}

// valToFuncData validates that the 8-byte engine-heap Value in val is a
// ClassFunction Object with a valid *funcData extern slot, leaving *funcData
// in dst. Jumps to fail otherwise. Clobbers dst, tmp, rT.
func (g *armGen) valToFuncData(dst, val, tmp Reg, fail Label) {
	a := g.a
	a.Load(rT, rCtx, ncObjBits)
	a.Op(Eor, rT, val, rT, true)
	a.ShiftImm(Lsr, tmp, rT, 32, true)
	a.Cbnz(tmp, fail, true)
	a.Cbz(rT, fail, false)
	a.MovRR32(dst, rT)
	g.refToPtr(dst, dst, tmp)
	a.LoadU8(tmp, dst, offHdrKind)
	a.CmpImm(tmp, int64(ClassFunction), false)
	a.BCond(NE, fail)
	g.funcDataOf(dst, dst, tmp, fail)
}

// funcDataOf is amd64's: in dst the *funcData of the ClassFunction object at
// o, to fail where it has none; dst may be o. Clobbers tmp and rT.
func (g *armGen) funcDataOf(dst, o, tmp Reg, fail Label) {
	a := g.a
	a.Load(dst, o, offFuncExtern)
	a.Cbz(dst, fail, true)
	a.Load(tmp, dst, offESData)
	a.Load(rT, rCtx, ncFuncType)
	a.Cmp(tmp, rT, true)
	a.BCond(NE, fail)
	a.Load(dst, dst, offESData+8)
}

// valToClosure loads *closure from a known closure-function Value in val into
// dst, clobbering tmp (which may be rT).
func (g *armGen) valToClosure(dst, val, tmp Reg) {
	if tmp == dst {
		panic("nativegen: arm64 valToClosure: tmp must differ from dst")
	}
	a := g.a
	a.MovRR32(dst, val)
	g.refToPtr(dst, dst, tmp)
	a.Load(dst, dst, offFuncExtern)
	a.Load(dst, dst, offESData+8)
	a.Load(dst, dst, offFDClosure)
}

func (g *armGen) taken(off Reg) {
	a := g.a
	fwd := a.NewLabel()
	a.CmpImm(off, 0, true)
	a.BCond(GE, fwd)
	a.CmpImm(rBud, 1, true)
	a.BCond(LE, g.exit)
	a.AddImm(rBud, rBud, -1, true)
	a.Bind(fwd)
	a.AddImm(rIP, rIP, 8, true)
	a.AddLsl(rIP, rIP, off, 3)
	g.dispatch()
}

// num loads the float64 at addr into x, or exits if tagged. It leaves the
// word in r9, and reads x from memory rather than from r9, as amd64's does.
func (g *armGen) num(x FReg, addr Reg) {
	g.numOr(x, addr, g.exit)
}

func (g *armGen) numOr(x FReg, addr Reg, miss Label) {
	a := g.a
	a.Load(r9, addr, 0)
	a.Cmp(r9, rTag, true)
	a.BCond(HS, miss)
	a.LoadF(x, addr, 0)
}

func (g *armGen) canon(x FReg) {
	a := g.a
	ok := a.NewLabel()
	a.FCmp(x, x)
	a.BCond(VC, ok)
	a.LoadF(x, rCtx, ncNaN)
	a.Bind(ok)
}

func (g *armGen) storeA(x FReg) {
	g.regA(rD)
	g.a.StoreF(rD, 0, x)
	g.next()
}

func (g *armGen) storeRegA(src Reg) {
	g.regA(rD)
	g.a.Store(rD, 0, src)
	g.next()
}

func (g *armGen) noInt64(r Reg) {
	a := g.a
	a.CmpImm(r, 1, true)
	a.BCond(VS, g.exit)
	a.CmpImm(r, -1, true)
	a.BCond(VS, g.exit)
}

func (g *armGen) toInt32(dst Reg, x FReg) {
	g.a.Fcvtzs(dst, x)
	g.noInt64(dst)
}

// refToPtr converts zero-extended uint32 Ref in ref into pointer in dst.
func (g *armGen) refToPtr(dst, ref, tmp Reg) {
	a := g.a
	a.Load(tmp, rCtx, ncCageBase)
	a.AddLsl(dst, tmp, ref, 3)
}

// refToPtrFast converts 32-bit Ref in ref into pointer in dst using the pinned
// rCage register in one ADD (UXTW #3) instruction. Use only in handler paths
// where rCage is live.
func (g *armGen) refToPtrFast(dst, ref Reg) {
	g.a.AddUxtw(dst, rCage, ref, 3)
}

// objectFromVal validates val is TagObject, puts non-zero ref in refDst and ptr in ptrDst.
func (g *armGen) objectFromVal(ptrDst, refDst, val Reg, miss Label) {
	a := g.a
	a.Op(Eor, rT, val, rObjBits, true)
	a.ShiftImm(Lsr, rJ, rT, 32, true)
	a.Cbnz(rJ, miss, true)
	a.MovRR32(refDst, val)
	a.AddUxtw(ptrDst, rCage, val, 3)
}

// storeStackTop writes top to rt.stackTop and raises rt.stackHigh if top
// exceeds it, keeping stackHigh >= stackTop so GC always clears stale upper
// slots when a smaller callee lowers stackTop again.
func (g *armGen) storeStackTop(rt, top, tmp Reg) {
	a := g.a
	a.Store(rt, offRtStackTop, top)
	a.Load(tmp, rt, offRtStackHigh)
	a.Cmp(top, tmp, true)
	ok := a.NewLabel()
	a.BCond(LE, ok)
	a.Store(rt, offRtStackHigh, top)
	a.Bind(ok)
}

func (g *armGen) object(ptrDst, refDst, addr Reg) {
	g.a.Load(r9, addr, 0)
	g.objectFromVal(ptrDst, refDst, r9, g.exit)
}

// objectPtr validates [addr] is TagObject and puts its pointer in ptrDst
// without materializing a separate Ref register.
func (g *armGen) objectPtr(ptrDst, addr Reg) {
	a := g.a
	a.Load(r9, addr, 0)
	a.Op(Eor, rT, r9, rObjBits, true)
	a.ShiftImm(Lsr, rJ, rT, 32, true)
	a.Cbnz(rJ, g.exit, true)
	a.AddUxtw(ptrDst, rCage, r9, 3)
}

func (g *armGen) callRememberObj(owner Reg, done Label) {
	a := g.a
	if owner != rC {
		a.MovRR32(rC, owner)
	}
	a.Adr(rJ, done)
	a.Load(rK, rCtx, ncRememberObj)
	a.Br(rK)
}

func (g *armGen) callElemBarrier(store, idx Reg, done Label) {
	a := g.a
	if store != rW {
		a.MovRR32(rW, store)
	}
	if idx != rC {
		a.MovRR32(rC, idx)
	}
	a.Adr(rJ, done)
	a.Load(rK, rCtx, ncElemBarrier)
	a.Br(rK)
}

func (g *armGen) objBarrier(objPtr, objRef, val Reg, done Label) {
	a := g.a
	slow := a.NewLabel()
	a.LoadU8(rT, objPtr, offHdrFlags)
	a.TstImm(rT, uint64(heapFlagLogged), false)
	a.BCond(EQ, slow)
	g.late = append(g.late, func() {
		a.Bind(slow)
		a.Cmp(val, rTag, true)
		a.BCond(LO, done)
		a.ShiftImm(Lsr, rT, val, 48, true)
		a.CmpImm(rT, int64(heapRefPrefix), true)
		a.BCond(NE, done)
		g.callRememberObj(objRef, done)
	})
}

// layoutBarrier is amd64's.
func (g *armGen) layoutBarrier(objPtr Reg, done Label) {
	a := g.a
	slow := a.NewLabel()
	a.LoadU8(rT, objPtr, offHdrFlags)
	a.TstImm(rT, uint64(heapFlagLogged), false)
	a.BCond(EQ, slow)
	g.late = append(g.late, func() {
		a.Bind(slow)
		a.Load(rK, rCtx, ncCageBase)
		a.Op(Sub, rT, objPtr, rK, true)
		a.ShiftImm(Lsr, rT, rT, 3, true)
		g.callRememberObj(rT, done)
	})
}

// propBarrier is amd64's: a number's store falls through to done, bound after.
func (g *armGen) propBarrier(objPtr, idx, val Reg, done Label) {
	g.propBarrierTo(objPtr, idx, val, done, func() { g.a.B(done) })
}

// propStored is amd64's: propBarrier and the next instruction.
func (g *armGen) propStored(objPtr, idx, val Reg) {
	done := g.a.NewLabel()
	g.propBarrierTo(objPtr, idx, val, done, g.next)
	g.a.Bind(done)
	g.next()
}

// propBarrierTo is propBarrier with what follows a pointer's store that tells
// Go nothing.
func (g *armGen) propBarrierTo(objPtr, idx, val Reg, done Label, on func()) {
	a := g.a
	ptr, slow, ool := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Cmp(val, rTag, true)
	a.BCond(HS, ptr)
	g.late = append(g.late, func() {
		a.Bind(ptr)
		a.LoadU8(rT, objPtr, offObjValn)
		a.CmpImm(rT, 255, false)
		a.BCond(EQ, ool)
		a.LoadU8(rT, objPtr, offHdrFlags)
		a.TstImm(rT, uint64(heapFlagLogged), false)
		a.BCond(EQ, slow)
		on()
		a.Bind(slow)
		a.ShiftImm(Lsr, rT, val, 48, true)
		a.CmpImm(rT, int64(heapRefPrefix), true)
		a.BCond(NE, done)
		a.Load(rK, rCtx, ncCageBase)
		a.Op(Sub, rT, objPtr, rK, true)
		a.ShiftImm(Lsr, rT, rT, 3, true)
		g.callRememberObj(rT, done)
		a.Bind(ool)
		a.ShiftImm(Lsr, rT, val, 48, true)
		a.CmpImm(rT, int64(heapRefPrefix), true)
		a.BCond(NE, done)
		carded := a.NewLabel()
		a.LoadU32(rT, objPtr, offObjVals)
		a.AddImm(rT, rT, -int64(heapValueArrayHdrSize>>3), false)
		a.Store(rCtx, scr(sV0), rT)
		g.refToPtr(rJ, rT, rK)
		a.LoadU8(rK, rJ, offHdrFlags)
		a.TstImm(rK, uint64(heapFlagCarded), false)
		a.BCond(NE, carded)
		a.LoadU8(rT, objPtr, offHdrFlags)
		a.TstImm(rT, uint64(heapFlagLogged), false)
		a.BCond(NE, done)
		a.Load(rK, rCtx, ncCageBase)
		a.Op(Sub, rT, objPtr, rK, true)
		a.ShiftImm(Lsr, rT, rT, 3, true)
		g.callRememberObj(rT, done)
		a.Bind(carded)
		a.Load(rW, rCtx, scr(sV0))
		g.callElemBarrier(rW, idx, done)
	})
}

func (g *armGen) elemBarrier(storePtr, storeRef, idx, val Reg, done Label) {
	a := g.a
	carded, slow := a.NewLabel(), a.NewLabel()
	a.Cmp(val, rTag, true)
	a.BCond(LO, done)
	a.ShiftImm(Lsr, rT, val, 48, true)
	a.CmpImm(rT, int64(heapRefPrefix), true)
	a.BCond(NE, done)
	a.LoadU8(rT, storePtr, offHdrFlags)
	a.TstImm(rT, uint64(heapFlagCarded), false)
	a.BCond(NE, carded)
	a.TstImm(rT, uint64(heapFlagLogged), false)
	a.BCond(EQ, slow)
	g.late = append(g.late, func() {
		a.Bind(slow)
		g.callRememberObj(storeRef, done)
		a.Bind(carded)
		a.TstImm(rT, uint64(heapColorMask), false)
		a.BCond(EQ, done)
		g.callElemBarrier(storeRef, idx, done)
	})
}

// upvalSlot is amd64's.
func (g *armGen) upvalSlot(slotDst, cellPtrDst, cellRefDst, idx Reg) {
	a := g.a
	a.LoadU32(rT, rRegs, 0)
	a.AddUxtw(rT, rCage, rT, 3)
	a.AddLsl(rT, rT, idx, 2)
	a.LoadU32(cellRefDst, rT, heap.FunctionHdrSize)
	a.Cbz(cellRefDst, g.exit, false)
	a.AddUxtw(cellPtrDst, rCage, cellRefDst, 3)
	a.LoadU32(rT, cellPtrDst, offHdrAux32)
	a.AddUxtw(slotDst, rCage, rT, 3)
}

// site is amd64's.
func (g *armGen) site(dst Reg) {
	a := g.a
	a.ShiftImm(Lsr, dst, rW, 48, true)
	a.MovImm(rT, uint64(sizePropCache))
	a.Mul(dst, dst, rT)
	a.Op(Add, dst, rIC, dst, true)
}

func (g *armGen) ownSlot(slotDst, objPtr Reg, miss Label) {
	a := g.a
	a.LoadU32(r8, rC, offPCOwnShapeID)
	a.LoadU32(r9, objPtr, offHdrAux32)
	a.Cmp(r8, r9, false)
	a.BCond(NE, miss)
	a.LoadU32(r8, objPtr, offObjVals)
	a.LoadS32(r9, rC, offPCIdx)
	a.AddUxtw(slotDst, rCage, r8, 3)
	a.AddLsl(slotDst, slotDst, r9, 3)
}

// ptrStore stores Go pointer in rC into Go-heap slot at rW with Go's write barrier.
func (g *armGen) ptrStore() {
	a := g.a
	slow, done := a.NewLabel(), a.NewLabel()
	a.Cbnz(rWB, slow, false)
	a.Store(rW, 0, rC)
	a.Bind(done)
	g.late = append(g.late, func() {
		a.Bind(slow)
		a.Adr(rJ, done)
		a.Load(rK, rCtx, ncStore)
		a.Br(rK)
	})
}

// readSlot resolves property read at site rC on objPtr (rS), leaving slot ptr in rC.
// Preserves rW (instruction word).
func (g *armGen) readSlot(objPtr Reg) {
	g.readSlotOr(objPtr, g.exit)
}

func (g *armGen) readSlotOr(objPtr Reg, onMiss Label) {
	a := g.a
	miss, poly, checkEntry, hit, holder, checkCell, p2check, loadSlot :=
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(),
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()

	mega := onMiss
	if g.megaMiss != 0 {
		mega = g.megaMiss
		g.megaRet = hit
	}
	a.LoadU32(r9, objPtr, offHdrAux32)
	a.LoadU32(r8, rC, offPCOwnShapeID)
	a.Cmp(r8, r9, false)
	a.BCond(NE, miss)
	a.LoadU32(r8, objPtr, offObjVals)
	a.LoadS32(r9, rC, offPCIdx)
	a.AddUxtw(rC, rCage, r8, 3)
	a.AddLsl(rC, rC, r9, 3)

	g.late = append(g.late, func() {
		a.Bind(miss)
		a.Cbz(r9, mega, false)
		a.LoadU32(r8, rC, offPCShapeID)
		a.Cmp(r8, r9, false)
		a.BCond(EQ, checkEntry)

		a.Bind(poly)
		a.Load(r8, rC, offPCPoly)
		a.Cbz(r8, mega, true)
		a.LoadU8(rD, r8, offPolyN)
		a.Cbz(rD, mega, false)
		a.Load(rT, rCtx, ncPolyEnt)
		a.Op(Add, r8, r8, rT, true)
		loop := a.NewLabel()
		foundPoly := a.NewLabel()
		a.Bind(loop)
		a.LoadU32(rT, r8, offPCShapeID)
		a.Cmp(rT, r9, false)
		a.BCond(EQ, foundPoly)
		a.AddImm(r8, r8, int64(sizePropCache), true)
		a.SubsImm(rD, rD, 1, false)
		a.BCond(NE, loop)
		a.B(mega)

		a.Bind(foundPoly)
		a.MovRR(rC, r8)

		a.Bind(checkEntry)
		a.LoadU8(r8, rC, offPCGetter)
		a.Cbnz(r8, onMiss, false)
		a.Load(r8, rC, offPCNext)
		a.Cbnz(r8, onMiss, true)
		a.Load(r8, rC, offPCCell)
		a.Cbnz(r8, checkCell, true)
		a.LoadU32(r8, rC, offPCP1)
		a.Cbnz(r8, holder, false)
		a.MovRR(rD, objPtr)
		a.B(loadSlot)

		a.Bind(holder)
		g.refToPtr(rD, r8, r9)
		a.Load(r8, rC, offPCS1)
		a.Cbz(r8, onMiss, true)
		a.LoadU32(r8, r8, offShapeRecordID)
		a.LoadU32(r9, rD, offHdrAux32)
		a.Cmp(r8, r9, false)
		a.BCond(NE, onMiss)
		a.LoadU32(r8, rC, offPCP2)
		a.Cbz(r8, loadSlot, false)
		a.Bind(p2check)
		g.refToPtr(rD, r8, r9)
		a.Load(r8, rC, offPCS2)
		a.Cbz(r8, onMiss, true)
		a.LoadU32(r8, r8, offShapeRecordID)
		a.LoadU32(r9, rD, offHdrAux32)
		a.Cmp(r8, r9, false)
		a.BCond(NE, onMiss)
		a.B(loadSlot)

		a.Bind(checkCell)
		a.LoadU8(r8, r8, offCellValid)
		a.Cbz(r8, onMiss, false)
		a.LoadU32(r8, rC, offPCP2)
		a.Cbz(r8, onMiss, false)
		a.MovImm(rT, 0xffffffff)
		a.Cmp(r8, rT, false)
		notAbsent := a.NewLabel()
		a.BCond(NE, notAbsent)
		a.AddImm(rC, rCtx, int64(ncUndef), true)
		a.B(hit)
		a.Bind(notAbsent)
		g.refToPtr(rD, r8, r9)

		a.Bind(loadSlot)
		a.LoadS32(r9, rC, offPCIdx)
		a.CmpImm(r9, 0, true)
		a.BCond(LT, onMiss)
		a.LoadU32(r8, rD, offObjVals)
		a.Load(rT, rCtx, ncCageBase)
		a.AddLsl(rC, rT, r8, 3)
		a.AddLsl(rC, rC, r9, 3)
		a.B(hit)
	})
	a.Bind(hit)
}

func (g *armGen) arith(op FOp, kind int) {
	a := g.a
	switch kind {
	case 0:
		// Two registers' BigInts are added, subtracted and multiplied
		// here too (bigArith).
		big := g.exit
		if op == FAdd || op == FSub || op == FMul {
			big = a.NewLabel()
			g.outOfLine(func() {
				a.Bind(big)
				g.bigArith(op)
			})
		}
		g.regB(rD)
		g.numOr(0, rD, big)
		g.regC(rS)
		g.numOr(1, rS, big)
		a.FArith(op, 0, 0, 1)
	case 1:
		g.regB(rD)
		g.num(0, rD)
		g.immSC(rC)
		a.Scvtf(1, rC, true)
		a.FArith(op, 0, 0, 1)
	case 2:
		g.regA(rD)
		g.num(0, rD)
		a.LoadF(1, rCtx, ncOne)
		a.FArith(op, 0, 0, 1)
	}
	g.canon(0)
	g.storeA(0)
}

func (g *armGen) postStep(op FOp) {
	a := g.a
	g.regB(rS)
	g.num(0, rS)
	a.LoadF(1, rCtx, ncOne)
	a.FArith(op, 1, 0, 1)
	g.canon(1)
	a.StoreF(rS, 0, 1)
	g.storeA(0)
}

func (g *armGen) bitImm(body func(), unsigned ...bool) {
	a := g.a
	g.regB(rS)
	g.num(0, rS)
	g.toInt32(r9, 0)
	g.immSC(rC)
	body()
	if len(unsigned) > 0 && unsigned[0] {
		a.MovRR32(r9, r9)
		a.Ucvtf(0, r9, true)
	} else {
		a.Scvtf(0, r9, false)
	}
	g.storeA(0)
}

// bitReg is amd64's: of two numbers' int32s by body, of two BigInts by bigBits.
func (g *armGen) bitReg(op bytecode.Op, body func(), unsigned ...bool) {
	a := g.a
	big := g.exit
	if op != bytecode.OpUShr {
		big = a.NewLabel()
		g.outOfLine(func() {
			a.Bind(big)
			g.bigBits(op)
		})
	}
	g.regB(rS)
	g.numOr(0, rS, big)
	g.regC(rD)
	g.numOr(1, rD, big)
	g.toInt32(r9, 0)
	g.toInt32(rC, 1)
	body()
	if len(unsigned) > 0 && unsigned[0] {
		a.MovRR32(r9, r9)
		a.Ucvtf(0, r9, true)
	} else {
		a.Scvtf(0, r9, false)
	}
	g.storeA(0)
}

func (g *armGen) mulImm() {
	a := g.a
	g.regB(rD)
	g.num(0, rD)
	g.immSC(rC)
	a.Scvtf(1, rC, true)
	a.FArith(FMul, 0, 0, 1)
	g.canon(0)
	g.storeA(0)
}

func (g *armGen) arithI32(op FOp, imm bool) {
	a := g.a
	g.regB(rD)
	g.num(0, rD)
	if imm {
		g.immSC(rC)
		a.Scvtf(1, rC, true)
	} else {
		g.regC(rS)
		g.num(1, rS)
	}
	a.FArith(op, 0, 0, 1)
	g.toInt32(r9, 0)
	a.Scvtf(0, r9, false)
	g.storeA(0)
}

func (g *armGen) binOp() {
	a := g.a
	div, big := a.NewLabel(), a.NewLabel()
	g.outOfLine(func() {
		a.Bind(big)
		g.bigBin()
	})
	g.regB(rD)
	g.numOr(0, rD, big)
	g.regC(rS)
	g.numOr(1, rS, big)
	a.Ubfx(r8, rW, 8, 8)
	a.CmpImm(r8, int64(bytecode.OpDiv), false)
	a.BCond(EQ, div)
	a.CmpImm(r8, int64(bytecode.OpMod), false)
	a.BCond(NE, g.exit)
	// Fast int32 remainder where both operands are exact non-zero int32s and result != -0.
	a.Fcvtzs(r8, 0)
	a.Sxtw(rC, r8)
	a.Cmp(r8, rC, true)
	a.BCond(NE, g.exit)
	a.Scvtf(2, r8, false)
	a.FCmp(0, 2)
	a.BCond(NE, g.exit)
	a.FMovFromF(rC, 0)
	a.MovImm(rD, 1<<63)
	a.Cmp(rC, rD, true)
	a.BCond(EQ, g.exit)

	a.Fcvtzs(r9, 1)
	a.Sxtw(rC, r9)
	a.Cmp(r9, rC, true)
	a.BCond(NE, g.exit)
	a.Cbz(r9, g.exit, false)
	a.Scvtf(2, r9, false)
	a.FCmp(1, 2)
	a.BCond(NE, g.exit)

	// Guard INT32_MIN % -1.
	a.MovImm(rT, uint64(0x80000000))
	a.Cmp(r8, rT, false)
	safe := a.NewLabel()
	a.BCond(NE, safe)
	a.CmpImm(r9, -1, true)
	a.BCond(EQ, g.exit)
	a.Bind(safe)
	a.Sdiv(rC, r8, r9)
	a.Msub(rD, rC, r9, r8)
	nonzero := a.NewLabel()
	a.Cbnz(rD, nonzero, true)
	a.CmpImm(r8, 0, true)
	a.BCond(LT, g.exit)
	a.Bind(nonzero)
	a.Scvtf(0, rD, true)
	g.storeA(0)

	a.Bind(div)
	a.FArith(FDiv, 0, 0, 1)
	g.canon(0)
	g.storeA(0)
}

func (g *armGen) cmp(imm, swap bool, cond cc, unorderedTaken bool) {
	a := g.a
	tk := a.NewLabel()
	// Two registers' BigInts are compared as integers (bigCmp).
	big := g.exit
	if !imm {
		big = a.NewLabel()
		g.outOfLine(func() {
			a.Bind(big)
			g.bigCmp(swap)
			a.BCond(cond.u(), tk)
			g.next()
		})
	}
	g.regA(rD)
	g.numOr(0, rD, big)
	if imm {
		g.immSB(rC)
		a.Scvtf(1, rC, true)
	} else {
		g.regB(rS)
		g.numOr(1, rS, big)
	}
	if swap {
		a.FCmp(1, 0)
	} else {
		a.FCmp(0, 1)
	}
	if unorderedTaken {
		a.BCond(VS, tk)
	}
	a.BCond(cond.f(), tk)
	g.next()
	a.Bind(tk)
	g.immSC(rC)
	g.taken(rC)
}

func (g *armGen) cmpU(cond cc) {
	a := g.a
	tk, big := a.NewLabel(), a.NewLabel()
	g.outOfLine(func() {
		a.Bind(big)
		g.bigCmpU()
		a.BCond(cond.u(), tk)
		g.next()
	})
	g.regA(rD)
	g.numOr(0, rD, big)
	a.Ubfx(rC, rW, 32, 16)
	g.upvalSlot(rS, r8, r9, rC)
	a.Load(r9, rS, 0)
	a.Cmp(r9, rTag, true)
	a.BCond(HS, big)
	a.LoadF(1, rS, 0)
	a.FCmp(1, 0)
	a.BCond(cond.f(), tk)
	g.next()
	a.Bind(tk)
	g.immSC(rC)
	g.taken(rC)
}

func (g *armGen) stepCmp(kind int, cond cc, dec bool) {
	a := g.a
	tk, partner := a.NewLabel(), a.NewLabel()
	g.regA(rD)
	g.num(0, rD)
	// StepK(x) = int8(x<<1) >> 1 (signed 7-bit step in bits 8..14 of rW).
	a.Sbfx(rC, rW, 8, 7)
	a.Scvtf(2, rC, true)
	a.FArith(FAdd, 0, 0, 2)
	g.canon(0)
	a.StoreF(rD, 0, 0)
	switch kind {
	case 0:
		g.regB(rS)
		g.numOr(1, rS, partner)
	case 1:
		g.immSB(rC)
		a.Scvtf(1, rC, true)
	case 2:
		a.Ubfx(rC, rW, 32, 16)
		a.LoadU32(rT, rRegs, 0)
		a.Load(rJ, rCtx, ncCageBase)
		a.AddLsl(rT, rJ, rT, 3)
		a.AddLsl(rT, rT, rC, 2)
		a.LoadU32(r8, rT, heap.FunctionHdrSize)
		a.Cbz(r8, partner, false)
		a.AddLsl(rS, rJ, r8, 3)
		a.LoadU32(rT, rS, offHdrAux32)
		a.AddLsl(rS, rJ, rT, 3)
		a.Load(r9, rS, 0)
		a.Cmp(r9, rTag, true)
		a.BCond(HS, partner)
		a.LoadF(1, rS, 0)
	}
	if dec {
		a.FCmp(0, 1)
	} else {
		a.FCmp(1, 0)
	}
	a.BCond(cond.f(), tk)
	// Comparison false: skip partner at pc+1 -> advance by 16 bytes (pc+2).
	a.AddImm(rIP, rIP, 16, true)
	g.dispatch()

	a.Bind(tk)
	g.immSC(rC)
	fwd := a.NewLabel()
	a.CmpImm(rC, 0, true)
	a.BCond(GE, fwd)
	a.CmpImm(rBud, 1, true)
	a.BCond(LE, partner)
	a.AddImm(rBud, rBud, -1, true)
	a.Bind(fwd)
	a.AddImm(rIP, rIP, 8, true)
	a.AddLsl(rIP, rIP, rC, 3)
	g.dispatch()

	a.Bind(partner)
	g.next()
}

func (g *armGen) strictEq(jumpIfEq bool) {
	a := g.a
	eq, ne, nonNum := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.regA(rD)
	g.regB(rS)
	a.Load(r9, rD, 0)
	a.Load(r8, rS, 0)
	a.Cmp(r9, rTag, true)
	a.BCond(HS, nonNum)
	a.Cmp(r8, rTag, true)
	a.BCond(HS, nonNum)
	a.LoadF(0, rD, 0)
	a.LoadF(1, rS, 0)
	a.FCmp(0, 1)
	a.BCond(NE, ne)
	a.B(eq)

	a.Bind(nonNum)
	a.Cmp(r9, r8, true)
	a.BCond(EQ, eq)
	a.ShiftImm(Lsr, rC, r9, 32, true)
	a.ShiftImm(Lsr, rS, r8, 32, true)
	a.Cmp(rC, rS, true)
	a.BCond(NE, ne)
	a.MovImm(rT, stringBits>>32)
	a.Cmp(rC, rT, true)
	strCmp := a.NewLabel()
	a.BCond(EQ, strCmp)
	a.MovImm(rT, heapBigBits>>32)
	a.Cmp(rC, rT, true)
	bigs := a.NewLabel()
	a.BCond(EQ, bigs)
	a.B(ne)
	a.Bind(strCmp)
	a.AddUxtw(rD, rCage, r9, 3)
	a.AddUxtw(rS, rCage, r8, 3)
	a.LoadU32(rC, rD, offStrLength)
	a.LoadU32(rT, rS, offStrLength)
	a.Cmp(rC, rT, false)
	a.BCond(NE, ne)
	g.flatEq(eq, ne)
	// Two BigInts of the heap: their integers.
	a.Bind(bigs)
	a.MovRR(rS, r8)
	g.bigWords(r9, rD, true)
	g.bigWords(rS, rC, true)
	a.Cmp(r9, rS, true)
	a.BCond(NE, ne)
	a.Cmp(rD, rC, true)
	a.BCond(NE, ne)
	a.B(eq)

	if jumpIfEq {
		a.Bind(eq)
		g.immSC(rC)
		g.taken(rC)
		a.Bind(ne)
		g.next()
	} else {
		a.Bind(ne)
		g.immSC(rC)
		g.taken(rC)
		a.Bind(eq)
		g.next()
	}
}

func (g *armGen) looseEq(jumpIfEq bool) {
	a := g.a
	eq, ne, nonNum := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.regA(rD)
	g.regB(rS)
	a.Load(r9, rD, 0)
	a.Load(r8, rS, 0)
	a.Cmp(r9, rTag, true)
	a.BCond(HS, nonNum)
	a.Cmp(r8, rTag, true)
	a.BCond(HS, nonNum)
	a.LoadF(0, rD, 0)
	a.LoadF(1, rS, 0)
	a.FCmp(0, 1)
	a.BCond(NE, ne)
	a.B(eq)

	a.Bind(nonNum)
	checkNull := func(v, other Reg, next Label) {
		isNU := a.NewLabel()
		a.Load(rT, rCtx, ncUndef)
		a.Cmp(v, rT, true)
		a.BCond(EQ, isNU)
		a.Load(rT, rCtx, ncNull)
		a.Cmp(v, rT, true)
		a.BCond(NE, next)
		a.Bind(isNU)
		a.Load(rT, rCtx, ncUndef)
		a.Cmp(other, rT, true)
		a.BCond(EQ, eq)
		a.Load(rT, rCtx, ncNull)
		a.Cmp(other, rT, true)
		a.BCond(EQ, eq)
		a.Load(rT, rCtx, ncObjBits)
		a.Op(Eor, rT, other, rT, true)
		a.ShiftImm(Lsr, rC, rT, 32, true)
		a.Cbnz(rC, ne, true)
		a.MovRR32(rC, rT)
		g.refToPtr(rC, rC, rT)
		a.LoadU16(rC, rC, offHdrAux16)
		a.TstImm(rC, uint64(objHTMLDDA), false)
		a.BCond(NE, g.exit)
		a.B(ne)
	}
	notANull, notBNull := a.NewLabel(), a.NewLabel()
	checkNull(r9, r8, notANull)
	a.Bind(notANull)
	checkNull(r8, r9, notBNull)
	a.Bind(notBNull)

	a.ShiftImm(Lsr, rC, r9, 32, true)
	a.ShiftImm(Lsr, rD, r8, 32, true)
	a.Cmp(rC, rD, true)
	a.BCond(NE, g.exit)
	sameKind := a.NewLabel()
	a.MovImm(rT, objectBits>>32)
	a.Cmp(rC, rT, true)
	a.BCond(EQ, sameKind)
	a.MovImm(rT, symbolBits>>32)
	a.Cmp(rC, rT, true)
	a.BCond(EQ, sameKind)
	a.MovImm(rT, tagBool>>32)
	a.Cmp(rC, rT, true)
	a.BCond(NE, g.exit)
	a.Bind(sameKind)
	a.Cmp(r9, r8, true)
	a.BCond(EQ, eq)
	a.B(ne)

	if jumpIfEq {
		a.Bind(eq)
		g.immSC(rC)
		g.taken(rC)
		a.Bind(ne)
		g.next()
	} else {
		a.Bind(ne)
		g.immSC(rC)
		g.taken(rC)
		a.Bind(eq)
		g.next()
	}
}

func (g *armGen) light(fnOff int32, after Label) {
	a := g.a
	a.Store(rCtx, ncIP, rIP)
	a.Store(rCtx, ncBudget, rBud)
	a.Load(rD, rCtx, ncRT)
	a.Store(rD, offRtBackEdges, rBud)
	a.Adr(r8, after)
	a.Store(rCtx, ncAfter, r8)
	a.Load(rT, rCtx, ncCodeBase)
	a.Op(Sub, rD, rIP, rT, true)
	a.ShiftImm(Lsr, rD, rD, 3, true)
	a.MovRR(rC, rW)
	a.MovRR(rW, rRegs)
	a.MovRR(rS, rCtx)
	a.Load(rFn, rCtx, fnOff)
	a.Load(rJ, rCtx, ncCallH)
	a.Br(rJ)
}

func (g *armGen) reload(entry bool) {
	a := g.a
	if entry {
		a.Load(rWB, rCtx, ncWB)
		a.LoadU8(rWB, rWB, 0)
		a.Load(rBud, rCtx, ncBudget)
	} else {
		a.Load(rD, rCtx, ncRT)
		a.Load(rBud, rD, offRtBackEdges)
	}
	a.Load(rIP, rCtx, ncIP)
	a.Load(rRegs, rCtx, ncRegs)
	a.Load(rTab, rCtx, ncTable)
	a.Load(rIC, rCtx, ncIC)
	a.Load(rTag, rCtx, ncTagBase)
	a.Load(rCage, rCtx, ncCageBase)
	a.Load(rObjBits, rCtx, ncObjBits)
}

func (g *armGen) exitState() {
	a := g.a
	a.Store(rCtx, ncIP, rIP)
	a.Store(rCtx, ncBudget, rBud)
	a.Load(rW, rIP, 0)
	a.Store(rCtx, ncW, rW)
	a.Load(rT, rCtx, ncCodeBase)
	a.Op(Sub, rC, rIP, rT, true)
	a.ShiftImm(Lsr, rC, rC, 3, true)
	a.Store(rCtx, ncPC, rC)
}

// makeTop makes the top frame's state for Go, as amd64's, or goes to
// slow where Go must.
func (g *armGen) makeTop(slow Label) {
	a := g.a
	deep, set, made := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(r8, rCtx, ncDepth)
	a.Cbnz(r8, deep, true)
	a.Load(rC, rCtx, ncSt)
	a.B(set)
	a.Bind(deep)
	// The frames Go has made: the top frame's made here where it is the
	// only one Go has not, as amd64's.
	a.Load(rT, rCtx, ncFramed)
	a.Cmp(r8, rT, true)
	a.BCond(LE, made)
	a.AddImm(r9, r8, -1, true)
	a.Cmp(r9, rT, true)
	a.BCond(NE, slow)
	a.Load(rS, rCtx, ncNF)
	a.LoadU8(rT, rS, offFRegKind)
	a.CmpImm(rT, int64(regFrameCall), false)
	a.BCond(NE, slow)
	a.LoadU32(r9, rS, offFEvalVars)
	for _, off := range []int32{offFThisRef, offFWith, offFNative + 8, offFArgs} {
		a.Load(rT, rS, off)
		a.Op(Orr, r9, r9, rT, true)
	}
	a.Cbnz(r9, slow, true)
	a.Load(r9, rCtx, ncRT)
	a.Load(rT, r9, offRtStack)
	a.Op(Sub, rC, rRegs, rT, true)
	a.ShiftImm(Lsr, rC, rC, 3, true)
	a.Store(rS, offFBase, rC)
	a.Load(rC, rRegs, 0)
	a.Store32(rS, offFCallee, rC)
	a.AddImm(rW, rS, int64(offFCl), true)
	a.Load(rC, rCtx, ncCl)
	g.ptrTo()
	a.Load(r8, rCtx, ncDepth)
	a.Store(rCtx, ncFramed, r8)
	a.Bind(made)
	// The state Go made for the depth, holding no error.
	a.Load(rT, rCtx, ncStatesLen)
	a.Cmp(r8, rT, true)
	a.BCond(HI, slow)
	a.Load(rS, rCtx, ncStates)
	a.AddLsl(rS, rS, r8, 3)
	a.Load(rS, rS, -8)
	a.Cbz(rS, slow, true)
	a.Load(rT, rS, offStErr)
	a.Cbnz(rT, slow, true)
	// The depth among those the run has used, which its end clears.
	used := a.NewLabel()
	a.Load(rC, rCtx, ncUsed)
	a.Cmp(r8, rC, true)
	a.BCond(LE, used)
	a.Store(rCtx, ncUsed, r8)
	a.Bind(used)
	// Its window, frame, code and closure.
	a.Store(rCtx, scr(sV0), rS)
	a.Load(rC, rCtx, ncNF)
	a.Load(rD, rC, offFBase)
	a.Load(rW, rCtx, ncRC)
	a.LoadS32(rW, rW, offRCLocals)
	a.Op(Sub, rD, rD, rW, true)
	a.Store(rS, offStWb, rD)
	a.Load(rC, rCtx, ncRT)
	a.Load(rC, rC, offRtStack)
	a.AddLsl(rC, rC, rD, 3)
	a.Store(rS, offStRegs, rC)
	for _, f := range [][2]int32{{ncNF, offStF}, {ncRC, offStC}, {ncCl, offStCl}} {
		a.Load(rS, rCtx, scr(sV0))
		a.Load(rC, rCtx, f[0])
		a.AddImm(rW, rS, int64(f[1]), true)
		g.ptrTo()
	}
	a.Load(rC, rCtx, scr(sV0))
	a.Bind(set)
	a.AddImm(rW, rCtx, int64(ncTop), true)
	g.ptrTo()
	g.storeImm(rCtx, ncTopOK, 1)
}

func (g *armGen) exitStub() {
	a := g.a
	slow, afterSlow, back, end, noCount, count :=
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(g.exit)
	g.exitState()
	ready, top := a.NewLabel(), a.NewLabel()
	a.Load(rT, rCtx, ncTopOK)
	a.Cbz(rT, top, true)
	a.Bind(ready)
	g.late = append(g.late, func() {
		a.Bind(top)
		g.makeTop(slow)
		a.Load(rW, rCtx, ncW)
		a.Load(rC, rCtx, ncPC)
		a.B(ready)
	})

	a.Load(rD, rCtx, ncCntExits)
	a.Cbz(rD, noCount, true)
	a.Ubfx(r8, rW, 0, 8)
	a.AddLsl(rD, rD, r8, 3)
	a.Bind(count)
	a.Ldxr(rJ, rD)
	a.AddImm(rJ, rJ, 1, true)
	a.Stxr(rK, rJ, rD)
	a.Cbnz(rK, count, false)
	a.Bind(noCount)

	a.Load(rD, rCtx, ncRT)
	a.Store(rD, offRtBackEdges, rBud)
	a.Adr(r8, g.exitAfter)
	a.Store(rCtx, ncAfter, r8)
	a.MovRR(rD, rC)
	a.MovRR(rC, rW)
	a.Ubfx(r8, rW, 0, 8)
	a.Load(r9, rCtx, ncGoTable)
	a.LoadIdx(rFn, r9, r8, true)
	have := a.NewLabel()
	a.Load(rT, rCtx, ncMiss)
	a.Cbz(rT, have, true)
	a.Store(rCtx, ncMiss, ZR)
	a.Load(rFn, rCtx, ncCallMissFn)
	a.Bind(have)
	a.Load(rS, rCtx, ncTop)
	a.Load(rW, rS, offStRegs)
	a.Load(rJ, rCtx, ncCallH)
	a.Br(rJ)

	a.Bind(g.exitAfter)
	a.CmpImm(rW, 0, true)
	a.BCond(GE, back)
	a.MovImm(rC, uint64(1)<<63)
	a.Cmp(rW, rC, true)
	a.BCond(EQ, end)
	// ^pc: slow handler.
	a.Adr(r8, afterSlow)
	a.Store(rCtx, ncAfter, r8)
	a.Mvn(rD, rW, true)
	a.Load(r8, rCtx, ncCodeBase)
	a.LoadIdx(rC, r8, rD, true)
	a.Ubfx(r8, rC, 0, 8)
	a.Load(r9, rCtx, ncSlowTable)
	a.LoadIdx(rFn, r9, r8, true)
	a.Load(rS, rCtx, ncTop)
	a.Load(rW, rS, offStRegs)
	a.Load(rJ, rCtx, ncCallH)
	a.Br(rJ)

	a.Bind(afterSlow)
	a.CmpImm(rW, 0, true)
	a.BCond(LT, end)

	a.Bind(back)
	a.Load(rD, rCtx, ncRT)
	a.Load(rBud, rD, offRtBackEdges)
	a.Load(rIP, rCtx, ncCodeBase)
	a.AddLsl(rIP, rIP, rW, 3)
	a.Load(rRegs, rCtx, ncRegs)
	a.Load(rTab, rCtx, ncTable)
	a.Load(rIC, rCtx, ncIC)
	a.Load(rTag, rCtx, ncTagBase)
	a.Load(rCage, rCtx, ncCageBase)
	a.Load(rObjBits, rCtx, ncObjBits)
	g.dispatch()

	a.Bind(end)
	g.storeImm(rCtx, ncEnded, 1)
	a.Load(rD, rCtx, ncRT)
	a.Load(rBud, rD, offRtBackEdges)
	a.Store(rCtx, ncBudget, rBud)
	a.Bind(slow)
	a.Ret()

	a.Bind(g.exitRet)
	g.exitState()
	a.Ret()
}

// afterTail binds exitAfter for the owned variant's lightCall paths.
func (g *armGen) afterTail() {
	a := g.a
	back, end, afterSlow := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(g.exitAfter)
	a.CmpImm(rW, 0, true)
	a.BCond(GE, back)
	a.MovImm(rC, uint64(1)<<63)
	a.Cmp(rW, rC, true)
	a.BCond(EQ, end)
	a.Adr(r8, afterSlow)
	a.Store(rCtx, ncAfter, r8)
	a.Mvn(rD, rW, true)
	a.Load(r8, rCtx, ncCodeBase)
	a.LoadIdx(rC, r8, rD, true)
	a.Ubfx(r8, rC, 0, 8)
	a.Load(r9, rCtx, ncSlowTable)
	a.LoadIdx(rFn, r9, r8, true)
	a.Load(rS, rCtx, ncTop)
	a.Load(rW, rS, offStRegs)
	a.Load(rJ, rCtx, ncCallH)
	a.Br(rJ)

	a.Bind(afterSlow)
	a.CmpImm(rW, 0, true)
	a.BCond(LT, end)

	a.Bind(back)
	a.Load(rD, rCtx, ncRT)
	a.Load(rBud, rD, offRtBackEdges)
	a.Load(rIP, rCtx, ncCodeBase)
	a.AddLsl(rIP, rIP, rW, 3)
	a.Load(rRegs, rCtx, ncRegs)
	a.Load(rTab, rCtx, ncTable)
	a.Load(rIC, rCtx, ncIC)
	a.Load(rTag, rCtx, ncTagBase)
	a.Load(rCage, rCtx, ncCageBase)
	a.Load(rObjBits, rCtx, ncObjBits)
	g.dispatch()

	a.Bind(end)
	g.storeImm(rCtx, ncEnded, 1)
	a.Load(rD, rCtx, ncRT)
	a.Load(rBud, rD, offRtBackEdges)
	a.Store(rCtx, ncBudget, rBud)
	a.Ret()
}

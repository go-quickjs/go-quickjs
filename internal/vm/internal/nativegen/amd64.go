package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// nativeGen emits amd64 native handlers for the 8-byte engine heap.
type nativeGen struct {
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

	owned, jitting, bridging, inPlace, linking bool
	callCount                                  int32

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
	// deep is megaWrite's addition by the realm's cache of additions, for
	// set_prop, which fieldDefine goes on at too; hasDeep, that the
	// variant has it.
	deep    Label
	hasDeep bool
}

const throwAt = 16

func (g *nativeGen) throwPrefix(cont Label) {
	a := g.a
	start := a.Len()
	a.LeaLabel(RCX, g.exit)
	a.JmpReg(RCX)
	a.Nop(throwAt - (a.Len() - start))
	a.Bind(cont)
}

func (g *nativeGen) dispatch() {
	a := g.a
	g.leaveOwned()
	a.Load(RAX, RBX, 0)
	a.MovZX8(RCX, RAX)
	a.JmpIdx(R13, RCX, 8, 0)
}

func (g *nativeGen) next() {
	if g.owned {
		// On after the call in the caller's baseline code.
		g.a.JmpMem(RDI, off("nativeCtx.blNext"))
		return
	}
	g.a.OpImm(Add, RBX, 8, true)
	g.dispatch()
}

func (g *nativeGen) outOfLine(fn func()) {
	g.late = append(g.late, fn)
}

func (g *nativeGen) ptrTo() {
	g.ptrStore()
}

// goFrame turns a 0-based frame index in idx (with runtime in rt) into the
// address of &r.frames[idx>>frameBlockShift][idx&(frameBlockSize-1)] in idx.
// Clobbers tmp1, tmp2 (both distinct from idx and rt).
func (g *nativeGen) goFrame(idx, rt, tmp1, tmp2 Reg) {
	a := g.a
	a.MovRR(tmp1, idx)
	a.ShiftImm(Shr, tmp1, uint8(frameBlockShift), true)
	a.LeaIdx(tmp1, tmp1, tmp1, 2, 0) // *3; LoadIdx scales by 8 -> *24
	a.Load(tmp2, rt, offRtFrames)
	a.LoadIdx(tmp2, tmp2, tmp1, 8, 0)
	a.OpImm(And, idx, frameBlockSize-1, true)
	a.MovImm(tmp1, uint64(sizeFrame))
	a.Imul(idx, tmp1)
	a.Op(Add, idx, tmp2, true)
}

// valToFuncData validates that the 8-byte engine-heap Value in val is a
// ClassFunction Object with a valid *funcData extern slot, leaving *funcData
// in dst. Jumps to fail otherwise. Clobbers only dst and tmp (which must differ
// from each other and from RDI).
func (g *nativeGen) valToFuncData(dst, val, tmp Reg, fail Label) {
	g.valToFuncDataCtx(RDI, dst, val, tmp, fail)
}

// valToFuncDataCtx is valToFuncData with nativeCtx in ctx (e.g. R10 during
// jitCall/linkCall before jitSetUp switches RDI to nativeCtx).
func (g *nativeGen) valToFuncDataCtx(ctx, dst, val, tmp Reg, fail Label) {
	if dst == tmp || dst == ctx || tmp == ctx {
		panic("nativegen: amd64 valToFuncDataCtx: ctx, dst, tmp must be distinct")
	}
	a := g.a
	g.checkTagRef(dst, val, tmp, objTagHigh, fail)
	g.refToPtrCtx(ctx, dst, dst, tmp)
	a.LoadU8(tmp, dst, offHdrKind)
	a.OpImm(Cmp, tmp, int32(ClassFunction), false)
	a.Jcc(CondNE, fail)
	g.funcDataOf(ctx, dst, dst, tmp, fail)
}

// funcDataOf puts in dst the *funcData of the ClassFunction object at o, the
// native context in ctx, to fail where it has none. dst may be o.
func (g *nativeGen) funcDataOf(ctx, dst, o, tmp Reg, fail Label) {
	a := g.a
	a.Load(dst, o, offFuncExtern)
	a.Op(Test, dst, dst, true)
	a.Jcc(CondE, fail)
	a.Load(tmp, dst, offESData)
	a.CmpMem(tmp, ctx, ncFuncType, true)
	a.Jcc(CondNE, fail)
	a.Load(dst, dst, offESData+8)
}

// valToClosure loads *closure from a known closure-function Value in val into
// dst, clobbering tmp (must differ from dst).
func (g *nativeGen) valToClosure(dst, val, tmp Reg) {
	g.valToClosureCtx(RDI, dst, val, tmp)
}

// valToClosureCtx is valToClosure with nativeCtx in ctx.
func (g *nativeGen) valToClosureCtx(ctx, dst, val, tmp Reg) {
	if dst == tmp || dst == ctx || tmp == ctx {
		panic("nativegen: amd64 valToClosureCtx: ctx, dst, tmp must be distinct")
	}
	a := g.a
	a.MovRR32(dst, val)
	g.refToPtrCtx(ctx, dst, dst, tmp)
	a.Load(dst, dst, offFuncExtern)
	a.Load(dst, dst, offESData+8)
	a.Load(dst, dst, offFDClosure)
}

// decA, decB, decC, decX decode operand register index * 8 (8-byte Value).
func (g *nativeGen) decA(r Reg) {
	a := g.a
	a.MovRR32(r, RAX)
	a.ShiftImm(Shr, r, 13, false)
	a.OpImm(And, r, 0x7FFF8, false)
}

func (g *nativeGen) decB(r Reg) {
	a := g.a
	a.MovRR(r, RAX)
	a.ShiftImm(Shr, r, 29, true)
	a.OpImm(And, r, 0x7FFF8, false)
}

func (g *nativeGen) decC(r Reg) {
	a := g.a
	a.MovRR(r, RAX)
	a.ShiftImm(Shr, r, 45, true)
	a.OpImm(And, r, 0x7FFF8, false)
}

func (g *nativeGen) decX(r Reg) {
	a := g.a
	a.MovRR32(r, RAX)
	a.ShiftImm(Shr, r, 5, false)
	a.OpImm(And, r, 0x7F8, false)
}

func (g *nativeGen) immSB(r Reg) {
	a := g.a
	a.MovRR(r, RAX)
	a.ShiftImm(Shl, r, 16, true)
	a.ShiftImm(Sar, r, 48, true)
}

func (g *nativeGen) immSC(r Reg) {
	a := g.a
	a.MovRR(r, RAX)
	a.ShiftImm(Sar, r, 48, true)
}

func (g *nativeGen) immBC(r Reg) {
	a := g.a
	a.MovRR(r, RAX)
	a.ShiftImm(Sar, r, 32, true)
}

// taken jumps by the instruction count in off, counting a backward one
// against the budget, whose end Go's handler meets.
func (g *nativeGen) taken(off Reg) {
	a := g.a
	fwd := a.NewLabel()
	a.Op(Test, off, off, true)
	a.Jcc(CondNS, fwd)
	a.OpImm(Cmp, R11, 1, true)
	a.Jcc(CondLE, g.exit)
	a.OpImm(Sub, R11, 1, true)
	a.Bind(fwd)
	a.LeaIdx(RBX, RBX, off, 8, 8)
	g.dispatch()
}

// num loads the float64 at register offset off into x, or exits if tagged.
// It compares the word where it is and reads x from there, not through a
// general register: a number the last instruction stored comes from the store
// straight to x, where through one a loop's counter waits some three or four
// cycles longer a turn.
func (g *nativeGen) num(x XReg, off Reg) {
	g.numOr(x, off, g.exit)
}

func (g *nativeGen) numOr(x XReg, off Reg, miss Label) {
	g.numIdx(x, R12, off, 1, 0, miss)
}

// numIdx is numOr for the Value at base + index*scale + disp.
func (g *nativeGen) numIdx(x XReg, base, index Reg, scale uint8, disp int32, miss Label) {
	a := g.a
	a.CmpIdx(R10, base, index, scale, disp)
	a.Jcc(CondBE, miss)
	shift := map[uint8]uint8{1: 0, 2: 1, 4: 2, 8: 3}[scale]
	a.LoadSDIdxScaled(x, base, index, shift, disp)
}

// numAt is numOr for the Value at base + disp.
func (g *nativeGen) numAt(x XReg, base Reg, disp int32, miss Label) {
	a := g.a
	a.CmpMem(R10, base, disp, true)
	a.Jcc(CondBE, miss)
	a.LoadSD(x, base, disp)
}

// numMem loads the float64 at register offset off into x, or jumps to miss if
// tagged, leaving &R[off] in R9 so a read-modify-write handler can store back
// without a second SIB address calculation.
func (g *nativeGen) numMem(x XReg, off Reg, miss Label) {
	a := g.a
	a.LeaIdx(R9, R12, off, 1, 0)
	a.CmpMem(R10, R9, 0, true)
	a.Jcc(CondBE, miss)
	a.LoadSD(x, R9, 0)
}

// canon canonicalizes NaN in x to CanonicalNaN so negative quiet NaNs cannot
// alias tag bits.
func (g *nativeGen) canon(x XReg) {
	a := g.a
	ok := a.NewLabel()
	a.SSEOp(UcomiSD, x, x)
	a.Jcc(CondNP, ok)
	a.LoadSD(x, RDI, ncNaN)
	a.Bind(ok)
}

// storeA stores float64 x into R[A] and dispatches next (no write barrier on ValueStack).
func (g *nativeGen) storeA(x XReg) {
	g.decA(RDX)
	g.a.StoreSDIdx(R12, RDX, 1, 0, x)
	g.next()
}

// storeRegA stores 8-byte Value in src into R[A] and dispatches next.
func (g *nativeGen) storeRegA(src Reg) {
	g.decA(RDX)
	g.a.StoreIdx(R12, RDX, 1, 0, src)
	g.next()
}

// toInt32 truncates float64 in x to int32 in dst; exits on NaN, Inf, or >= 2^63.
func (g *nativeGen) toInt32(dst Reg, x XReg) {
	a := g.a
	a.Cvttsd2si(dst, x)
	a.MovImm(RDX, 1<<63)
	a.Op(Cmp, dst, RDX, true)
	a.Jcc(CondE, g.exit)
}

// cageReg holds the cage's base in every handler but the owned variant's, which
// have baseline code's way back there (blCont). What enters the handlers from
// elsewhere sets it: the entry, each return of Go, and baseline code that goes
// on in a handler. Go has its goroutine's pointer in the register, which every
// call of Go sets again, as it does after nativeEnter.
const cageReg = R14

// cage is a register with the cage's base: cageReg, or tmp, which it is loaded
// into where the code has something else there.
func (g *nativeGen) cage(tmp Reg) Reg {
	if !g.owned {
		return cageReg
	}
	g.a.Load(tmp, RDI, ncCageBase)
	return tmp
}

// lessCage takes the cage's base off the address in r.
func (g *nativeGen) lessCage(r Reg) {
	if g.owned {
		g.a.OpMem(Sub, r, RDI, ncCageBase, true)
		return
	}
	g.a.Op(Sub, r, cageReg, true)
}

// leaveOwned loads cageReg, RDI the native context, where the owned variant's
// code goes on in a handler, which has the base there.
func (g *nativeGen) leaveOwned() {
	if g.owned {
		g.a.Load(cageReg, RDI, ncCageBase)
	}
}

// refToPtr converts a zero-extended uint32 heap.Ref in ref into a pointer in dst.
// tmp must differ from ref.
func (g *nativeGen) refToPtr(dst, ref, tmp Reg) {
	g.a.LeaIdx(dst, g.cage(tmp), ref, 8, 0)
}

// refToPtrCtx is refToPtr with nativeCtx in ctx.
func (g *nativeGen) refToPtrCtx(ctx, dst, ref, tmp Reg) {
	a := g.a
	a.Load(tmp, ctx, ncCageBase)
	a.LeaIdx(dst, tmp, ref, 8, 0)
}

// tagged compares the tag of the Value in val, its high half, with tag
// (objTagHigh and the like). tmp, which is not val, is left with the tag.
func (g *nativeGen) tagged(tmp, val Reg, tag tagHalf) { taggedAMD64(g.a, tmp, val, tag) }

func taggedAMD64(a *Asm, tmp, val Reg, tag tagHalf) {
	if tmp == val {
		panic("nativegen: amd64 tagged: the tag's register is the value's too")
	}
	a.MovRR(tmp, val)
	a.ShiftImm(Shr, tmp, 32, true)
	a.OpImm(Cmp, tmp, int32(tag), false)
}

// checkTagRef puts the reference of the Value in val in refDst, which may be
// val, where its tag is tag, and jumps to miss otherwise with val as it
// was. tmp is as tagged leaves it.
func (g *nativeGen) checkTagRef(refDst, val, tmp Reg, tag tagHalf, miss Label) {
	checkTagRefAMD64(g.a, refDst, val, tmp, tag, miss)
}

func checkTagRefAMD64(a *Asm, refDst, val, tmp Reg, tag tagHalf, miss Label) {
	taggedAMD64(a, tmp, val, tag)
	a.Jcc(CondNE, miss)
	a.MovRR32(refDst, val)
}

// object loads R[off] as an Object: puts objPtr in ptrDst and objRef (uint32) in refDst.
// Exits if not TagObject. Uses tmp as scratch.
func (g *nativeGen) object(ptrDst, refDst, off, tmp Reg) {
	g.objectOr(ptrDst, refDst, off, tmp, g.exit)
}

func (g *nativeGen) objectOr(ptrDst, refDst, off, tmp Reg, miss Label) {
	a := g.a
	g.objectRef(refDst, off, tmp, miss)
	base := g.cage(ptrDst)
	a.LeaIdx(ptrDst, base, refDst, 8, 0)
}

// objectRef loads the reference of R[off], an object, into refDst, or jumps to
// miss. tmp is scratch.
func (g *nativeGen) objectRef(refDst, off, tmp Reg, miss Label) {
	// The two halves by themselves: the tag, then the reference.
	a := g.a
	a.LoadU32Idx(tmp, R12, off, 4)
	a.OpImm(Cmp, tmp, int32(objTagHigh), false)
	a.Jcc(CondNE, miss)
	a.LoadU32Idx(refDst, R12, off, 0)
}

// A tagHalf is the high half of a Value that has a reference, its tag; the low
// half is the reference, never 0.
type tagHalf int32

const (
	objTagHigh = tagHalf(int64(heap.TagObject>>32) - 1<<32)
	strTagHigh = tagHalf(int64(heap.TagString>>32) - 1<<32)
	symTagHigh = tagHalf(int64(heap.TagSymbol>>32) - 1<<32)
	bigTagHigh = tagHalf(int64(heap.TagHeapBigInt>>32) - 1<<32)
	// The hole's, which has no reference: no other Value has this half.
	holeTagHigh = tagHalf(int64(heap.TagHole>>32) - 1<<32)
)

// objectFromVal is objectOr for the Value in val, which is kept unless refDst
// is val; ptrDst is neither.
func (g *nativeGen) objectFromVal(ptrDst, refDst, val Reg, miss Label) {
	a := g.a
	if ptrDst == val || ptrDst == refDst {
		panic("nativegen: amd64 objectFromVal: the pointer's register is another's too")
	}
	a.MovRR(ptrDst, val)
	a.ShiftImm(Shr, ptrDst, 32, true)
	a.OpImm(Cmp, ptrDst, int32(objTagHigh), false)
	a.Jcc(CondNE, miss)
	a.MovRR32(refDst, val)
	base := g.cage(ptrDst)
	a.LeaIdx(ptrDst, base, refDst, 8, 0)
}

// ptrStore stores Go pointer in RCX into Go-heap slot at RAX with Go's write barrier.
// Saves/restores R11 (budget) across nativeStoreRef if barrier is active.
func (g *nativeGen) ptrStore() {
	a := g.a
	slow, done := a.NewLabel(), a.NewLabel()
	a.MovRR32(R8, R10)
	a.OpImm(And, R8, 1, false)
	a.Jcc(CondNE, slow)
	a.Store(RAX, 0, RCX)
	a.Bind(done)
	g.late = append(g.late, func() {
		a.Bind(slow)
		a.Store(RDI, ncBudget, R11)
		after := a.NewLabel()
		a.LeaLabel(R11, after)
		a.JmpMem(RDI, ncStore)
		a.Bind(after)
		a.Load(R11, RDI, ncBudget)
		a.Jmp(done)
	})
}

// storeStackTop writes top to rt.stackTop and raises rt.stackHigh if top
// exceeds it, keeping stackHigh >= stackTop so GC always clears stale upper
// slots when a smaller callee lowers stackTop again.
func (g *nativeGen) storeStackTop(rt, top Reg) {
	a := g.a
	a.Store(rt, offRtStackTop, top)
	a.CmpMem(top, rt, offRtStackHigh, true)
	ok := a.NewLabel()
	a.Jcc(CondLE, ok)
	a.Store(rt, offRtStackHigh, top)
	a.Bind(ok)
}

// callRememberObj calls nativeRememberObj(owner in CX). Clobbers all scratch
// registers except RDI; preserves R11 via ncBudget.
func (g *nativeGen) callRememberObj(owner Reg, done Label) {
	a := g.a
	after := a.NewLabel()
	if owner != RCX {
		a.MovRR32(RCX, owner)
	}
	a.Store(RDI, ncBudget, R11)
	a.LeaLabel(R11, after)
	a.JmpMem(RDI, ncRememberObj)
	a.Bind(after)
	a.Load(R11, RDI, ncBudget)
	a.Jmp(done)
}

// callElemBarrier calls nativeElemBarrier(store in AX, idx in CX).
func (g *nativeGen) callElemBarrier(store, idx Reg, done Label) {
	a := g.a
	after := a.NewLabel()
	if store != RAX {
		a.MovRR32(RAX, store)
	}
	if idx != RCX {
		a.MovRR32(RCX, idx)
	}
	a.Store(RDI, ncBudget, R11)
	a.LeaLabel(R11, after)
	a.JmpMem(RDI, ncElemBarrier)
	a.Bind(after)
	a.Load(R11, RDI, ncBudget)
	a.Jmp(done)
}

// objBarrier runs the StickyImmix object write barrier on (objPtr, objRef)
// after storing val. Clobbers tmp; if slow path runs, clobbers all scratch regs.
func (g *nativeGen) objBarrier(objPtr, objRef, val, tmp Reg, done Label) {
	a := g.a
	slow := a.NewLabel()
	a.TestMem8(objPtr, offHdrFlags, heapFlagLogged)
	a.Jcc(CondE, slow)
	g.late = append(g.late, func() {
		a.Bind(slow)
		a.Op(Cmp, val, R10, true)
		a.Jcc(CondB, done)
		a.MovRR(tmp, val)
		a.ShiftImm(Shr, tmp, 48, true)
		a.OpImm(Cmp, tmp, int32(heapRefPrefix), false)
		a.Jcc(CondNE, done)
		g.callRememberObj(objRef, done)
	})
}

// layoutBarrier is the barrier of a layout just stored in the header of the
// object at objPtr, whose reference is in objRef: the mark finds a layout by
// the objects of it alone, so that an object it has been at is put back on its
// list whatever value the layout came with. If the slow path runs, it clobbers
// all scratch registers and goes on at done.
func (g *nativeGen) layoutBarrier(objPtr, objRef Reg, done Label) {
	a := g.a
	slow := a.NewLabel()
	a.TestMem8(objPtr, offHdrFlags, heapFlagLogged)
	a.Jcc(CondE, slow)
	g.late = append(g.late, func() {
		a.Bind(slow)
		if objRef == objPtr {
			g.lessCage(objRef)
			a.ShiftImm(Shr, objRef, 3, true)
		}
		g.callRememberObj(objRef, done)
	})
}

// propBarrier is the barrier of a store to a property: val stored at idx of
// objPtr's values. Clobbers tmp, and every scratch register where Go is told.
// It goes on after it, done bound there. The common store is of a number, or
// of a pointer to an object already told of: that one is out of line, so that
// a number's falls through.
func (g *nativeGen) propBarrier(objPtr, idx, val, tmp Reg, done Label) {
	g.propBarrierTo(objPtr, idx, val, tmp, done, func() { g.a.Jmp(done) })
}

// propStored is propBarrier and the next instruction after it, which a
// pointer's store goes to with no jump back.
func (g *nativeGen) propStored(objPtr, idx, val, tmp Reg) {
	done := g.a.NewLabel()
	g.propBarrierTo(objPtr, idx, val, tmp, done, g.next)
	g.a.Bind(done)
	g.next()
}

// propStoredPtr is propStored of a val known to be no number.
func (g *nativeGen) propStoredPtr(objPtr, idx, val, tmp Reg) {
	done := g.a.NewLabel()
	g.propBarrierPtr(objPtr, idx, val, tmp, done, g.next)
	g.outOfLine(func() {
		g.a.Bind(done)
		g.next()
	})
}

// propBarrierTo is propBarrier with what follows a pointer's store that tells
// Go nothing.
func (g *nativeGen) propBarrierTo(objPtr, idx, val, tmp Reg, done Label, on func()) {
	a := g.a
	ptr := a.NewLabel()
	a.Op(Cmp, val, R10, true)
	a.Jcc(CondAE, ptr)
	g.late = append(g.late, func() {
		a.Bind(ptr)
		g.propBarrierPtr(objPtr, idx, val, tmp, done, on)
	})
}

// propBarrierPtr is propBarrierTo's part for a val that is no number.
func (g *nativeGen) propBarrierPtr(objPtr, idx, val, tmp Reg, done Label, on func()) {
	a := g.a
	slow, ool := a.NewLabel(), a.NewLabel()
	a.LoadU8(tmp, objPtr, offObjValn)
	a.OpImm(Cmp, tmp, 255, false)
	a.Jcc(CondE, ool)
	a.TestMem8(objPtr, offHdrFlags, heapFlagLogged)
	a.Jcc(CondE, slow)
	on()
	g.late = append(g.late, func() {
		a.Bind(slow)
		a.MovRR(tmp, val)
		a.ShiftImm(Shr, tmp, 48, true)
		a.OpImm(Cmp, tmp, int32(heapRefPrefix), false)
		a.Jcc(CondNE, done)
		a.MovRR(tmp, objPtr)
		g.lessCage(tmp)
		a.ShiftImm(Shr, tmp, 3, true)
		g.callRememberObj(tmp, done)
		a.Bind(ool)
		a.MovRR(tmp, val)
		a.ShiftImm(Shr, tmp, 48, true)
		a.OpImm(Cmp, tmp, int32(heapRefPrefix), false)
		a.Jcc(CondNE, done)
		carded := a.NewLabel()
		// Valn == 255: check if PropStore at Vals - 16 is carded.
		// storeRef = oh.Vals - 2 (ValueArrayHdrSize == 16 == 2 << 3).
		a.LoadU32(tmp, objPtr, offObjVals)
		a.OpImm(Sub, tmp, heapValueArrayHdrSize>>3, false)
		a.Store(RDI, scr(sV0), tmp)
		g.refToPtr(tmp, tmp, RAX)
		a.TestMem8(tmp, offHdrFlags, heapFlagCarded)
		a.Jcc(CondNE, carded)
		a.TestMem8(objPtr, offHdrFlags, heapFlagLogged)
		a.Jcc(CondNE, done)
		a.MovRR(tmp, objPtr)
		g.lessCage(tmp)
		a.ShiftImm(Shr, tmp, 3, true)
		g.callRememberObj(tmp, done)
		a.Bind(carded)
		a.Load(RAX, RDI, scr(sV0))
		g.callElemBarrier(RAX, idx, done)
	})
}

// hdrWordBit is the first bit of the header's field at off in the word that
// starts at the header's kind, for the code that asks of several fields at
// once.
func hdrWordBit(off int32) int32 {
	if off < offHdrKind || off >= offHdrKind+4 {
		panic("nativegen: a field is not in its header's first word")
	}
	return 8 * (off - offHdrKind)
}

// elemStoredPtr is elemBarrier for val, no number, stored at idx of the
// elements whose reference is elems, and the next instruction after it. The
// handler is no owned variant's.
func (g *nativeGen) elemStoredPtr(elems, idx, val, tmp Reg) {
	a := g.a
	told, carded, done := a.NewLabel(), a.NewLabel(), a.NewLabel()
	// Both flags at once, and before the value's kind: nothing is told of a
	// store in an array without cards that is told of already or young.
	flags := int32(heapFlagCarded|heapFlagLogged) << hdrWordBit(offHdrFlags)
	a.LoadU32IdxScaled(tmp, cageReg, elems, 3, -heapValueArrayHdrSize+offHdrKind)
	a.OpImm(And, tmp, flags, false)
	a.OpImm(Cmp, tmp, int32(heapFlagLogged)<<hdrWordBit(offHdrFlags), false)
	a.Jcc(CondNE, told)
	a.Bind(done)
	g.next()
	g.late = append(g.late, func() {
		a.Bind(told)
		a.MovRR(tmp, val)
		a.ShiftImm(Shr, tmp, 48, true)
		a.OpImm(Cmp, tmp, int32(heapRefPrefix), false)
		a.Jcc(CondNE, done)
		a.LeaIdx(tmp, cageReg, elems, 8, -heapValueArrayHdrSize)
		a.TestMem8(tmp, offHdrFlags, heapFlagCarded)
		a.Jcc(CondNE, carded)
		a.OpImm(Sub, elems, heapValueArrayHdrSize>>3, false)
		g.callRememberObj(elems, done)
		a.Bind(carded)
		// Young carded store: first scan covers every slot.
		a.TestMem8(tmp, offHdrFlags, heapColorMask)
		a.Jcc(CondE, done)
		a.OpImm(Sub, elems, heapValueArrayHdrSize>>3, false)
		g.callElemBarrier(elems, idx, done)
	})
}

// elemBarrier runs the StickyImmix element write barrier on ValueArray
// (storePtr, storeRef) for slot idx after storing val.
func (g *nativeGen) elemBarrier(storePtr, storeRef, idx, val, tmp Reg, done Label) {
	a := g.a
	carded, slow := a.NewLabel(), a.NewLabel()
	a.Op(Cmp, val, R10, true)
	a.Jcc(CondB, done)
	a.MovRR(tmp, val)
	a.ShiftImm(Shr, tmp, 48, true)
	a.OpImm(Cmp, tmp, int32(heapRefPrefix), false)
	a.Jcc(CondNE, done)
	a.TestMem8(storePtr, offHdrFlags, heapFlagCarded)
	a.Jcc(CondNE, carded)
	a.TestMem8(storePtr, offHdrFlags, heapFlagLogged)
	a.Jcc(CondE, slow)
	g.late = append(g.late, func() {
		a.Bind(slow)
		g.callRememberObj(storeRef, done)
		a.Bind(carded)
		// Young carded store: first scan covers every slot.
		a.TestMem8(storePtr, offHdrFlags, heapColorMask)
		a.Jcc(CondE, done)
		g.callElemBarrier(storeRef, idx, done)
	})
}

// upvalSlot puts the value slot address of upvalue idx in slotDst, cellPtr in
// cellPtrDst, and cellRef (uint32) in cellRefDst. The cell is one of the
// captures of the function the window's register 0 is, behind its header. Exits
// where it has none there.
func (g *nativeGen) upvalSlot(slotDst, cellPtrDst, cellRefDst, idx Reg) {
	a := g.a
	a.LoadU32(cellPtrDst, R12, 0)
	base := g.cage(slotDst)
	a.LeaIdx(cellPtrDst, base, cellPtrDst, 8, 0)
	a.LeaIdx(cellPtrDst, cellPtrDst, idx, 4, heap.FunctionHdrSize)
	a.LoadU32(cellRefDst, cellPtrDst, 0)
	a.Op(Test, cellRefDst, cellRefDst, false)
	a.Jcc(CondE, g.exit)
	a.LeaIdx(cellPtrDst, base, cellRefDst, 8, 0)
	a.LoadU32(slotDst, cellPtrDst, offHdrAux32)
	base = g.cage(cellPtrDst)
	a.LeaIdx(slotDst, base, slotDst, 8, 0)
	a.LeaIdx(cellPtrDst, base, cellRefDst, 8, 0)
}

// site puts &ic[C] in dst. Code that has a site runs with its function's
// caches made (makeTables), so R15 is not 0.
func (g *nativeGen) site(dst Reg) {
	a := g.a
	a.MovRR(dst, RAX)
	a.ShiftImm(Shr, dst, 48, true)
	a.ImulImm(dst, dst, sizePropCache, true)
	a.Op(Add, dst, R15, true)
}

// ownSlot makes of ref, an object's reference, that of the own property's value
// the site RCX names, to scale from the base it returns (cage, by tmp), where
// the object has the site's layout, and goes to miss where not. A site that
// remembers none has the number 0, which is no object's: one without a layout
// has heap.NoLayout's. R9 is scratch.
func (g *nativeGen) ownSlot(tmp, ref Reg, miss Label) (base Reg) {
	a := g.a
	base = g.cage(tmp)
	a.LoadU32IdxScaled(R9, base, ref, 3, offHdrAux32)
	a.CmpMem(R9, RCX, offPCOwnShapeID, false)
	a.Jcc(CondNE, miss)
	a.LoadU32IdxScaled(ref, base, ref, 3, offObjVals)
	a.LoadS32(R9, RCX, offPCIdx)
	a.Op(Add, ref, R9, true)
	return base
}

// readSlot resolves a property read at site RCX on objPtr (RSI), putting the
// slot address in RCX (or exiting). Handles ownShape, prototype holders (p1/p2/cell),
// polymorphic entries (propPoly), megamorphic Realm.shared, and small-table own scan.
func (g *nativeGen) readSlot(objPtr Reg) {
	g.readSlotOr(objPtr, g.exit, false)
}

// readSlotOr is readSlot, or, with value set, the read itself: of the object
// whose reference is in R8, the property's value in R9. An object the site has
// met is read then with no address made of a reference on the way: a walk of a
// list, which waits for each load, does so for no more than the loads. Its
// address is in objPtr from a miss on, and RDX is scratch.
func (g *nativeGen) readSlotOr(objPtr Reg, onMiss Label, value bool) {
	a := g.a
	miss, poly, checkEntry, hit, checkCell, p2check, loadSlot := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(),
		a.NewLabel(), a.NewLabel(), a.NewLabel()
	met, have := miss, a.NewLabel()
	mega := onMiss
	if g.megaMiss != 0 {
		mega = g.megaMiss
		g.megaRet = hit
	}

	// Fast path: ownShape hit, as ownSlot's.
	if value {
		met = a.NewLabel()
		base := g.cage(objPtr)
		a.LoadU32IdxScaled(R9, base, R8, 3, offHdrAux32)
		a.CmpMem(R9, RCX, offPCOwnShapeID, false)
		a.Jcc(CondNE, met)
		a.LoadU32IdxScaled(R8, base, R8, 3, offObjVals)
		a.LoadS32(RDX, RCX, offPCIdx)
		a.Op(Add, R8, RDX, true)
		a.LoadIdx(R9, base, R8, 8, 0)
	} else {
		a.LoadU32(R9, objPtr, offHdrAux32)
		a.CmpMem(R9, RCX, offPCOwnShapeID, false)
		a.Jcc(CondNE, met)
		a.LoadU32(R8, objPtr, offObjVals)
		a.LoadS32(R9, RCX, offPCIdx)
		base := g.cage(RCX)
		a.Op(Add, R8, R9, true)
		a.LeaIdx(RCX, base, R8, 8, 0)
	}

	g.late = append(g.late, func() {
		// In the order in which a read of a prototype's property goes, a method's
		// most often: it jumps here and back, and nowhere else.
		if value {
			a.Bind(met)
			g.refToPtr(objPtr, R8, RDX)
		}
		// Check primary entry (may be prototype read) or poly entries.
		a.Bind(miss)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, mega)
		a.CmpMem(R9, RCX, offPCShapeID, false)
		a.Jcc(CondNE, poly)

		// Entry in RCX matches shape; reject getters and additions (next != nil).
		a.Bind(checkEntry)
		a.LoadU8(R8, RCX, offPCGetter)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondNE, onMiss)
		a.Load(R8, RCX, offPCNext)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondNE, onMiss)
		// Check cell before p1 (null-proto absent entries have p1 == 0, cell != nil).
		a.Load(R8, RCX, offPCCell)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondNE, checkCell)
		// Check p1: 0 => own property on objPtr.
		a.LoadU32(R8, RCX, offPCP1)
		a.MovRR(RDX, objPtr)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, loadSlot)
		// Convert p1 Ref to ptr in RDX; check s1.
		g.refToPtr(RDX, R8, R9)
		a.Load(R8, RCX, offPCS1)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, onMiss)
		a.LoadU32(R8, R8, offShapeRecordID)
		a.CmpMem(R8, RDX, offHdrAux32, false)
		a.Jcc(CondNE, onMiss)
		// Check p2 if present.
		a.LoadU32(R8, RCX, offPCP2)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondNE, p2check)

		a.Bind(loadSlot)
		a.LoadS32(R9, RCX, offPCIdx)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondS, onMiss)
		a.LoadU32(R8, RDX, offObjVals)
		base := g.cage(RCX)
		a.Op(Add, R8, R9, true)
		if value {
			a.LoadIdx(R9, base, R8, 8, 0)
			a.Jmp(have)
			a.Bind(hit)
			a.Load(R9, RCX, 0)
			a.Jmp(have)
		} else {
			a.LeaIdx(RCX, base, R8, 8, 0)
			a.Jmp(hit)
		}

		a.Bind(p2check)
		g.refToPtr(RDX, R8, R9)
		a.Load(R8, RCX, offPCS2)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, onMiss)
		a.LoadU32(R8, R8, offShapeRecordID)
		a.CmpMem(R8, RDX, offHdrAux32, false)
		a.Jcc(CondNE, onMiss)
		a.Jmp(loadSlot)

		a.Bind(checkCell)
		a.LoadU8(R8, R8, offCellValid)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, onMiss)
		// Holder is p2 when cell is set (absentHolder = ^uint32(0) -> Undefined).
		a.LoadU32(R8, RCX, offPCP2)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, onMiss)
		absent := a.NewLabel()
		a.OpImm(Cmp, R8, -1, false)
		a.Jcc(CondE, absent)
		g.refToPtr(RDX, R8, R9)
		a.Jmp(loadSlot)
		a.Bind(absent)
		a.Lea(RCX, RDI, ncUndef)
		a.Jmp(hit)

		// The entry of the object's shape among the site's others, in RCX.
		a.Bind(poly)
		a.Load(RCX, RCX, offPCPoly)
		a.Op(Test, RCX, RCX, true)
		a.Jcc(CondE, mega)
		a.LoadU8(RDX, RCX, offPolyN)
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondE, mega)
		a.AddMem(RCX, RDI, ncPolyEnt)
		loop := a.NewLabel()
		a.Bind(loop)
		a.CmpMem(R9, RCX, offPCShapeID, false)
		a.Jcc(CondE, checkEntry)
		a.OpImm(Add, RCX, sizePropCache, true)
		a.OpImm(Sub, RDX, 1, false)
		a.Jcc(CondNE, loop)
		a.Jmp(mega)
	})
	if value {
		a.Bind(have)
	} else {
		a.Bind(hit)
	}
}

// arith emits float64 arithmetic: kind 0 = R[A]=R[B] op R[C], kind 1 = R[A]=R[B] op SC,
// kind 2 = R[A] = R[A] op 1.
func (g *nativeGen) arith(op SSE, kind int) {
	a := g.a
	switch kind {
	case 0:
		// Two registers' BigInts are added, subtracted and multiplied
		// here too (bigArith).
		big := g.exit
		if op == AddSD || op == SubSD || op == MulSD {
			big = a.NewLabel()
			g.outOfLine(func() {
				a.Bind(big)
				g.bigArith(op)
			})
		}
		g.decB(RDX)
		g.numOr(0, RDX, big)
		g.decC(RSI)
		g.numOr(1, RSI, big)
		a.SSEOp(op, 0, 1)
	case 1:
		g.decB(RDX)
		g.num(0, RDX)
		g.immSC(RCX)
		a.Cvtsi2sd(1, RCX, true)
		a.SSEOp(op, 0, 1)
	case 2:
		g.decA(RDX)
		g.numMem(0, RDX, g.exit)
		a.LoadSD(1, RDI, ncOne)
		a.SSEOp(op, 0, 1)
		g.canon(0)
		a.StoreSD(R9, 0, 0)
		g.next()
		return
	}
	g.canon(0)
	g.storeA(0)
}

func (g *nativeGen) postStep(op SSE) {
	a := g.a
	g.decB(RSI)
	g.numMem(0, RSI, g.exit)
	a.MovQX(1, 0)
	a.LoadSD(2, RDI, ncOne)
	a.SSEOp(op, 1, 2)
	g.canon(1)
	a.StoreSD(R9, 0, 1)
	g.storeA(0)
}

func (g *nativeGen) bitImm(body func(), unsigned ...bool) {
	a := g.a
	g.decB(RSI)
	g.num(0, RSI)
	g.toInt32(R9, 0)
	g.immSC(RCX)
	body()
	if len(unsigned) > 0 && unsigned[0] {
		a.MovRR32(R9, R9)
		a.Cvtsi2sd(0, R9, true)
	} else {
		a.Cvtsi2sd(0, R9, false)
	}
	g.storeA(0)
}

// bitReg is R[A] = R[B] op R[C] of two numbers' int32s, by body, and of two
// BigInts by bigBits; op is OpUShr for none, which they do not have.
func (g *nativeGen) bitReg(op bytecode.Op, body func(), unsigned ...bool) {
	a := g.a
	big := g.exit
	if op != bytecode.OpUShr {
		big = a.NewLabel()
		g.outOfLine(func() {
			a.Bind(big)
			g.bigBits(op)
		})
	}
	g.decB(RSI)
	g.numOr(0, RSI, big)
	g.decC(RDX)
	g.numOr(1, RDX, big)
	g.toInt32(R9, 0)
	g.toInt32(RCX, 1)
	body()
	if len(unsigned) > 0 && unsigned[0] {
		a.MovRR32(R9, R9)
		a.Cvtsi2sd(0, R9, true)
	} else {
		a.Cvtsi2sd(0, R9, false)
	}
	g.storeA(0)
}

func (g *nativeGen) mulImm() {
	a := g.a
	g.decB(RDX)
	g.num(0, RDX)
	g.immSC(RCX)
	a.Cvtsi2sd(1, RCX, true)
	a.SSEOp(MulSD, 0, 1)
	g.canon(0)
	g.storeA(0)
}

func (g *nativeGen) arithI32(op SSE, imm bool) {
	a := g.a
	g.decB(RDX)
	g.num(0, RDX)
	if imm {
		g.immSC(RCX)
		a.Cvtsi2sd(1, RCX, true)
	} else {
		g.decC(RSI)
		g.num(1, RSI)
	}
	a.SSEOp(op, 0, 1)
	g.toInt32(R9, 0)
	a.Cvtsi2sd(0, R9, false)
	g.storeA(0)
}

func (g *nativeGen) binOp() {
	a := g.a
	div, rem, big := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.outOfLine(func() {
		a.Bind(big)
		g.bigBin()
	})
	g.decB(RDX)
	g.numOr(0, RDX, big)
	g.decC(RSI)
	g.numOr(1, RSI, big)
	a.MovRR32(R8, RAX)
	a.ShiftImm(Shr, R8, 8, false)
	a.OpImm(And, R8, 0xFF, false)
	a.OpImm(Cmp, R8, int32(bytecode.OpDiv), false)
	a.Jcc(CondE, div)
	a.OpImm(Cmp, R8, int32(bytecode.OpMod), false)
	a.Jcc(CondNE, g.exit)
	// Fast int32 remainder where both operands are exact non-zero int32s and result != -0.
	a.Bind(rem)
	a.Cvttsd2si(R8, 0)
	a.MovRR32(RCX, R8)
	a.Movsxd(RCX, RCX)
	a.Op(Cmp, R8, RCX, true)
	a.Jcc(CondNE, g.exit)
	a.Cvtsi2sd(2, R8, false)
	a.SSEOp(UcomiSD, 0, 2)
	a.Jcc(CondP, g.exit)
	a.Jcc(CondNE, g.exit)
	// Avoid -0 dividend.
	a.MovQFromX(RCX, 0)
	a.MovImm(RDX, 1<<63)
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondE, g.exit)

	a.Cvttsd2si(R9, 1)
	a.MovRR32(RCX, R9)
	a.Movsxd(RCX, RCX)
	a.Op(Cmp, R9, RCX, true)
	a.Jcc(CondNE, g.exit)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, g.exit)
	a.Cvtsi2sd(2, R9, false)
	a.SSEOp(UcomiSD, 1, 2)
	a.Jcc(CondP, g.exit)
	a.Jcc(CondNE, g.exit)
	// Guard INT32_MIN % -1.
	a.OpImm(Cmp, R8, -1<<31, false)
	safe := a.NewLabel()
	a.Jcc(CondNE, safe)
	a.OpImm(Cmp, R9, -1, false)
	a.Jcc(CondE, g.exit)
	a.Bind(safe)
	a.MovRR(RAX, R8)
	a.Cqo()
	a.Idiv(R9)
	// If remainder == 0 and dividend < 0, result must be -0.0 -> exit.
	a.Op(Test, RDX, RDX, true)
	nonzero := a.NewLabel()
	a.Jcc(CondNE, nonzero)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondS, g.exit)
	a.Bind(nonzero)
	a.Cvtsi2sd(0, RDX, true)
	a.Load(RAX, RBX, 0)
	g.storeA(0)

	a.Bind(div)
	a.SSEOp(DivSD, 0, 1)
	g.canon(0)
	g.storeA(0)
}

// cmp compares R[A] with R[B] (or signed imm SB) as float64 and branches by SC.
func (g *nativeGen) cmp(imm, swap bool, cond Cond, unorderedTaken bool) {
	a := g.a
	tk := a.NewLabel()
	// Two registers' BigInts are compared as integers (bigCmp).
	big := g.exit
	if !imm {
		big = a.NewLabel()
		g.outOfLine(func() {
			a.Bind(big)
			g.bigCmp(swap)
			a.Jcc(cond, tk)
			g.next()
		})
	}
	g.decA(RDX)
	g.numOr(0, RDX, big)
	if imm {
		g.immSB(RCX)
		a.Cvtsi2sd(1, RCX, true)
	} else {
		g.decB(RSI)
		g.numOr(1, RSI, big)
	}
	if swap {
		a.SSEOp(UcomiSD, 1, 0)
	} else {
		a.SSEOp(UcomiSD, 0, 1)
	}
	if unorderedTaken {
		a.Jcc(CondP, tk)
	}
	a.Jcc(cond, tk)
	g.next()
	a.Bind(tk)
	g.immSC(RCX)
	g.taken(RCX)
}

func (g *nativeGen) cmpU(cond Cond) {
	a := g.a
	tk, big := a.NewLabel(), a.NewLabel()
	g.outOfLine(func() {
		a.Bind(big)
		g.bigCmpU()
		a.Jcc(cond, tk)
		g.next()
	})
	g.decA(RDX)
	g.numOr(0, RDX, big)
	g.decB(RCX)
	a.ShiftImm(Shr, RCX, 3, true)
	g.upvalSlot(RSI, R8, R9, RCX)
	g.numAt(1, RSI, 0, big)
	a.SSEOp(UcomiSD, 1, 0)
	a.Jcc(cond, tk)
	g.next()
	a.Bind(tk)
	g.immSC(RCX)
	g.taken(RCX)
}

// stepCmp emits step-and-branch (reg_table_step.go):
// R[A] += StepK(X); if R[A] is not a number -> exit (unmodified).
// After storing R[A]: if bound is not a number -> pc+1 (partner);
// if cmp holds -> if off<0 && bud<=1 -> pc+1 else taken; else -> pc+2.
func (g *nativeGen) stepCmp(kind int, cond Cond, dec bool) {
	a := g.a
	tk, partner := a.NewLabel(), a.NewLabel()
	g.decA(RDX)
	g.numMem(0, RDX, g.exit)
	// StepK(x) = int8(x<<1) >> 1 (signed 7-bit step in bits 8..14 of RAX).
	a.MovRR(RCX, RAX)
	a.ShiftImm(Shl, RCX, 49, true)
	a.ShiftImm(Sar, RCX, 57, true)
	a.Cvtsi2sd(2, RCX, true)
	a.SSEOp(AddSD, 0, 2)
	g.canon(0)
	a.StoreSD(R9, 0, 0)
	switch kind {
	case 0: // reg B
		g.decB(RSI)
		g.numMem(1, RSI, partner)
	case 1: // imm SB
		g.immSB(RCX)
		a.Cvtsi2sd(1, RCX, true)
	case 2: // upval B
		g.decB(RCX)
		a.ShiftImm(Shr, RCX, 3, true)
		a.LoadU32(R8, R12, 0)
		base := g.cage(RSI)
		a.LeaIdx(R8, base, R8, 8, 0)
		a.LeaIdx(R8, R8, RCX, 4, heap.FunctionHdrSize)
		a.LoadU32(R9, R8, 0)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, partner)
		a.LeaIdx(R8, base, R9, 8, 0)
		a.LoadU32(R9, R8, offHdrAux32)
		a.LeaIdx(RSI, base, R9, 8, 0)
		g.numAt(1, RSI, 0, partner)
	}
	if dec {
		// jgt_imm / jge_imm: compare A vs B
		a.SSEOp(UcomiSD, 0, 1)
	} else {
		// jlt / jle: compare B vs A
		a.SSEOp(UcomiSD, 1, 0)
	}
	a.Jcc(cond, tk)
	// Comparison false: skip partner at pc+1 -> advance by 16 bytes (pc+2).
	a.OpImm(Add, RBX, 16, true)
	g.dispatch()

	a.Bind(tk)
	g.immSC(RCX)
	fwd := a.NewLabel()
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondGE, fwd)
	a.OpImm(Cmp, R11, 1, true)
	a.Jcc(CondLE, partner)
	a.OpImm(Sub, R11, 1, true)
	a.Bind(fwd)
	a.LeaIdx(RBX, RBX, RCX, 8, 8)
	g.dispatch()

	a.Bind(partner)
	g.next()
}

// strictEq emits === and !== on 8-byte NaN-boxed Values.
func (g *nativeGen) strictEq(jumpIfEq bool) {
	a := g.a
	eq, ne, nonNum := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.decA(RDX)
	g.decB(RSI)
	a.LoadIdx(R9, R12, RDX, 1, 0)
	a.LoadIdx(R8, R12, RSI, 1, 0)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondAE, nonNum)
	a.Op(Cmp, R8, R10, true)
	a.Jcc(CondAE, nonNum)
	a.LoadSDIdx(0, R12, RDX, 0)
	a.LoadSDIdx(1, R12, RSI, 0)
	a.SSEOp(UcomiSD, 0, 1)
	a.Jcc(CondP, ne)
	a.Jcc(CondNE, ne)
	a.Jmp(eq)

	a.Bind(nonNum)
	// Fast check: if either is float, or one is undef/null/bool/obj/sym/shortBig:
	// identical bits => equal (except NaN which already went above; HeapBigInt/String equal bits => equal!).
	// Different bits: only String/String or HeapBigInt/HeapBigInt need Go.
	a.Op(Cmp, R9, R8, true)
	a.Jcc(CondE, eq)
	// Different bits: check if both are String or both are HeapBigInt.
	a.MovRR(RCX, R9)
	a.ShiftImm(Shr, RCX, 32, true)
	a.MovRR(RSI, R8)
	a.ShiftImm(Shr, RSI, 32, true)
	a.Op(Cmp, RCX, RSI, true)
	a.Jcc(CondNE, ne)
	// Same high 32-bit tag, different low 32 bits: Strings or HeapBigInts need deep compare.
	a.MovImm(RDX, stringBits>>32)
	a.Op(Cmp, RCX, RDX, true)
	strCmp := a.NewLabel()
	a.Jcc(CondE, strCmp)
	a.MovImm(RDX, heapBigBits>>32)
	a.Op(Cmp, RCX, RDX, true)
	bigs := a.NewLabel()
	a.Jcc(CondE, bigs)
	// Otherwise (bool, object, symbol, shortBig): different bits means !==.
	a.Jmp(ne)
	a.Bind(strCmp)
	a.MovRR32(R9, R9)
	a.MovRR32(R8, R8)
	base := g.cage(RCX)
	a.LeaIdx(R9, base, R9, 8, 0)
	a.LeaIdx(R8, base, R8, 8, 0)
	a.LoadU32(RCX, R9, offStrLength)
	a.CmpMem(RCX, R8, offStrLength, false)
	a.Jcc(CondNE, ne)
	g.flatEq(eq, ne)
	// Two BigInts of the heap: their integers.
	a.Bind(bigs)
	g.bigWords(R9, RSI, true)
	g.bigWords(R8, RAX, true)
	a.Op(Xor, R9, R8, true)
	a.Op(Xor, RSI, RAX, true)
	a.Load(RAX, RBX, 0)
	a.Op(Or, R9, RSI, true)
	a.Jcc(CondE, eq)
	a.Jmp(ne)

	if jumpIfEq {
		a.Bind(eq)
		g.immSC(RCX)
		g.taken(RCX)
		a.Bind(ne)
		g.next()
	} else {
		a.Bind(ne)
		g.immSC(RCX)
		g.taken(RCX)
		a.Bind(eq)
		g.next()
	}
}

// looseEq emits == and != for numbers, same-tag non-string/non-bigint values,
// and undefined/null pairs (HTMLDDA exits to Go).
func (g *nativeGen) looseEq(jumpIfEq bool) {
	a := g.a
	eq, ne, nonNum := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.decA(RDX)
	g.decB(RSI)
	a.LoadIdx(R9, R12, RDX, 1, 0)
	a.LoadIdx(R8, R12, RSI, 1, 0)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondAE, nonNum)
	a.Op(Cmp, R8, R10, true)
	a.Jcc(CondAE, nonNum)
	a.LoadSDIdx(0, R12, RDX, 0)
	a.LoadSDIdx(1, R12, RSI, 0)
	a.SSEOp(UcomiSD, 0, 1)
	a.Jcc(CondP, ne)
	a.Jcc(CondNE, ne)
	a.Jmp(eq)

	a.Bind(nonNum)
	// Check undefined/null pairs first.
	checkNull := func(v, other Reg, next Label) {
		a.CmpMem(v, RDI, ncUndef, true)
		isNU := a.NewLabel()
		a.Jcc(CondE, isNU)
		a.CmpMem(v, RDI, ncNull, true)
		a.Jcc(CondNE, next)
		a.Bind(isNU)
		a.CmpMem(other, RDI, ncUndef, true)
		a.Jcc(CondE, eq)
		a.CmpMem(other, RDI, ncNull, true)
		a.Jcc(CondE, eq)
		// If other is an object, check HTMLDDA; otherwise not equal.
		g.checkTagRef(RDX, other, RCX, objTagHigh, ne)
		g.refToPtr(RCX, RDX, RSI)
		a.LoadU16(RCX, RCX, offHdrAux16)
		a.OpImm(And, RCX, int32(objHTMLDDA), false)
		a.Jcc(CondNE, g.exit)
		a.Jmp(ne)
	}
	notANull, notBNull := a.NewLabel(), a.NewLabel()
	checkNull(R9, R8, notANull)
	a.Bind(notANull)
	checkNull(R8, R9, notBNull)
	a.Bind(notBNull)

	// Same high 32-bit tag for bool, symbol, object: equal iff bits equal.
	a.MovRR(RCX, R9)
	a.ShiftImm(Shr, RCX, 32, true)
	a.MovRR(RDX, R8)
	a.ShiftImm(Shr, RDX, 32, true)
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondNE, g.exit)
	a.MovImm(RSI, objectBits>>32)
	a.Op(Cmp, RCX, RSI, true)
	sameKind := a.NewLabel()
	a.Jcc(CondE, sameKind)
	a.MovImm(RSI, symbolBits>>32)
	a.Op(Cmp, RCX, RSI, true)
	a.Jcc(CondE, sameKind)
	a.MovImm(RSI, tagBool>>32)
	a.Op(Cmp, RCX, RSI, true)
	a.Jcc(CondNE, g.exit)
	a.Bind(sameKind)
	a.Op(Cmp, R9, R8, true)
	a.Jcc(CondE, eq)
	a.Jmp(ne)

	if jumpIfEq {
		a.Bind(eq)
		g.immSC(RCX)
		g.taken(RCX)
		a.Bind(ne)
		g.next()
	} else {
		a.Bind(ne)
		g.immSC(RCX)
		g.taken(RCX)
		a.Bind(eq)
		g.next()
	}
}

// light calls a Go helper func value at fnOff (e.g. ncClosureFn, ncLitFn) with
// (regs, w, pc, ctx) via nativeCallH, returning to after.
func (g *nativeGen) light(fnOff int32, after Label) {
	a := g.a
	a.Store(RDI, ncIP, RBX)
	a.Store(RDI, ncBudget, R11)
	a.Load(RDX, RDI, ncRT)
	a.Store(RDX, offRtBackEdges, R11)
	a.LeaLabel(R8, after)
	a.Store(RDI, ncAfter, R8)
	a.MovRR(RCX, RBX)
	a.Load(RDX, RDI, ncCodeBase)
	a.Op(Sub, RCX, RDX, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.MovRR(RBX, RAX)
	a.MovRR(RAX, R12)
	a.MovRR(RSI, RDI)
	a.Load(RDX, RDI, fnOff)
	a.JmpMem(RDI, ncCallH)
}

func (g *nativeGen) reload(entry bool) {
	a := g.a
	if !entry {
		a.Load(RDX, RDI, ncRT)
		a.Load(R11, RDX, offRtBackEdges)
	} else {
		a.Load(R11, RDI, ncBudget)
	}
	a.Load(RBX, RDI, ncIP)
	a.Load(R12, RDI, ncRegs)
	a.Load(R13, RDI, ncTable)
	a.Load(R15, RDI, ncIC)
	a.Load(R10, RDI, ncTagBase)
}

// exitState saves IP, budget, instruction word, and PC into nativeCtx,
// leaving instruction word in RAX and PC in RCX.
func (g *nativeGen) exitState() {
	a := g.a
	a.Store(RDI, ncIP, RBX)
	a.Store(RDI, ncBudget, R11)
	a.Load(RAX, RBX, 0)
	a.Store(RDI, ncW, RAX)
	a.MovRR(RCX, RBX)
	a.Load(RDX, RDI, ncCodeBase)
	a.Op(Sub, RCX, RDX, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.Store(RDI, ncPC, RCX)
}

// makeTop makes the top frame's state for Go, as nativeTop makes it --
// the base frame's its own; a frame the code entered itself the state Go
// made for its depth before, its frame, code, closure and window written
// -- or goes to slow where Go must: a depth Go has made no state for yet,
// one that holds an error, or a frame below the top one Go has not made.
// The state's pointers are Go's, stored through its barrier; its window is
// the runtime's stack, outside Go's heap.
func (g *nativeGen) makeTop(slow Label) {
	a := g.a
	deep, set, made := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(R8, RDI, ncDepth)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondNE, deep)
	a.Load(RCX, RDI, ncSt)
	a.Jmp(set)
	a.Bind(deep)
	// The frames Go has made: the top frame's made here where it is the
	// only one Go has not, a call's with nothing of its last user's left
	// (nativeMakeCall).
	a.CmpMem(R8, RDI, ncFramed, true)
	a.Jcc(CondLE, made)
	a.Lea(R9, R8, -1)
	a.CmpMem(R9, RDI, ncFramed, true)
	a.Jcc(CondNE, slow)
	a.Load(RSI, RDI, ncNF)
	a.LoadU8(R9, RSI, offFRegKind)
	a.OpImm(Cmp, R9, regFrameCall, false)
	a.Jcc(CondNE, slow)
	a.LoadU32(R9, RSI, offFEvalVars)
	for _, off := range []int32{offFThisRef, offFWith, offFNative + 8, offFArgs} {
		a.OpMem(Or, R9, RSI, off, true)
	}
	a.Op(Test, R9, R9, true)
	a.Jcc(CondNE, slow)
	a.MovRR(RCX, R12)
	a.Load(R9, RDI, ncRT)
	a.OpMem(Sub, RCX, R9, offRtStack, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.Store(RSI, offFBase, RCX)
	a.Load(RCX, R12, 0)
	a.Store32(RSI, offFCallee, RCX)
	a.Lea(RAX, RSI, offFCl)
	a.Load(RCX, RDI, ncCl)
	g.ptrTo()
	a.Load(R8, RDI, ncDepth)
	a.Store(RDI, ncFramed, R8)
	a.Bind(made)
	// The state Go made for the depth, holding no error.
	a.CmpMem(R8, RDI, ncStatesLen, true)
	a.Jcc(CondA, slow)
	a.Load(RSI, RDI, ncStates)
	a.LoadIdx(RSI, RSI, R8, 8, -8)
	a.Op(Test, RSI, RSI, true)
	a.Jcc(CondE, slow)
	a.CmpMemImm8(RSI, offStErr, 0)
	a.Jcc(CondNE, slow)
	// The depth among those the run has used, which its end clears.
	used := a.NewLabel()
	a.CmpMem(R8, RDI, ncUsed, true)
	a.Jcc(CondLE, used)
	a.Store(RDI, ncUsed, R8)
	a.Bind(used)
	// Its window, frame, code and closure.
	a.Store(RDI, scr(sV0), RSI)
	a.Load(RCX, RDI, ncNF)
	a.Load(RDX, RCX, offFBase)
	a.Load(RAX, RDI, ncRC)
	a.LoadS32(RAX, RAX, offRCLocals)
	a.Op(Sub, RDX, RAX, true)
	a.Store(RSI, offStWb, RDX)
	a.ShiftImm(Shl, RDX, 3, true)
	a.Load(RAX, RDI, ncRT)
	a.OpMem(Add, RDX, RAX, offRtStack, true)
	a.Store(RSI, offStRegs, RDX)
	for _, f := range [][2]int32{{ncNF, offStF}, {ncRC, offStC}, {ncCl, offStCl}} {
		a.Load(RSI, RDI, scr(sV0))
		a.Load(RCX, RDI, f[0])
		a.Lea(RAX, RSI, f[1])
		g.ptrTo()
	}
	a.Load(RCX, RDI, scr(sV0))
	a.Bind(set)
	a.Lea(RAX, RDI, ncTop)
	g.ptrTo()
	a.StoreImm(RDI, ncTopOK, 1)
}

func (g *nativeGen) exitStub() {
	a := g.a
	slow, afterSlow, back, end, noCount := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Align(16)
	a.Bind(g.exit)
	g.exitState()
	ready, top := a.NewLabel(), a.NewLabel()
	a.CmpMemImm8(RDI, ncTopOK, 0)
	a.Jcc(CondE, top)
	a.Bind(ready)
	g.calls = append(g.calls, func() {
		a.Bind(top)
		g.makeTop(slow)
		a.Load(RAX, RDI, ncW)
		a.Load(RCX, RDI, ncPC)
		a.Jmp(ready)
	})

	count := a.NewLabel()
	a.CmpMemImm8(RDI, ncCntExits, 0)
	a.Jcc(CondNE, count)
	a.Bind(noCount)
	g.calls = append(g.calls, func() {
		a.Bind(count)
		a.Load(RDX, RDI, ncCntExits)
		a.MovZX8(R8, RAX)
		a.LeaIdx(RDX, RDX, R8, 8, 0)
		a.LockIncMem(RDX, 0)
		a.Jmp(noCount)
	})
	a.Load(RDX, RDI, ncRT)
	a.Store(RDX, offRtBackEdges, R11)
	a.LeaLabel(R8, g.exitAfter)
	a.Store(RDI, ncAfter, R8)
	a.MovRR(RBX, RAX)
	a.MovZX8(RDX, RAX)
	a.Load(R8, RDI, ncGoTable)
	a.LoadIdx(RDX, R8, RDX, 8, 0)
	have := a.NewLabel()
	a.CmpMemImm8(RDI, ncMiss, 0)
	a.Jcc(CondE, have)
	a.StoreImm(RDI, ncMiss, 0)
	a.Load(RDX, RDI, ncCallMissFn)
	a.Bind(have)
	a.Load(RSI, RDI, ncTop)
	a.Load(RAX, RSI, offStRegs)
	a.JmpMem(RDI, ncCallH)

	a.Bind(g.exitAfter)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondNS, back)
	a.MovImm(RCX, uint64(1)<<63)
	a.Op(Cmp, RAX, RCX, true)
	a.Jcc(CondE, end)
	// ^pc: run slow handler.
	a.LeaLabel(R8, afterSlow)
	a.Store(RDI, ncAfter, R8)
	a.Op(Xor, RCX, RCX, true)
	a.Op(Sub, RCX, RAX, true)
	a.OpImm(Sub, RCX, 1, true)
	a.Load(R8, RDI, ncCodeBase)
	a.LoadIdx(RBX, R8, RCX, 8, 0)
	a.MovZX8(RDX, RBX)
	a.Load(R8, RDI, ncSlowTable)
	a.LoadIdx(RDX, R8, RDX, 8, 0)
	a.Load(RSI, RDI, ncTop)
	a.Load(RAX, RSI, offStRegs)
	a.JmpMem(RDI, ncCallH)

	a.Bind(afterSlow)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondS, end)

	a.Bind(back)
	a.Load(RDX, RDI, ncRT)
	a.Load(R11, RDX, offRtBackEdges)
	a.Load(RBX, RDI, ncCodeBase)
	a.LeaIdx(RBX, RBX, RAX, 8, 0)
	a.Load(R12, RDI, ncRegs)
	a.Load(R13, RDI, ncTable)
	a.Load(R15, RDI, ncIC)
	a.Load(R10, RDI, ncTagBase)
	g.dispatch()

	a.Bind(end)
	a.StoreImm(RDI, ncEnded, 1)
	a.Load(RDX, RDI, ncRT)
	a.Load(R11, RDX, offRtBackEdges)
	a.Store(RDI, ncBudget, R11)
	a.Bind(slow)
	a.Ret()

	a.Bind(g.exitRet)
	g.exitState()
	a.Ret()
}

// afterTail binds exitAfter for the owned variant's lightCall paths.
func (g *nativeGen) afterTail() {
	a := g.a
	back, end, afterSlow := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(g.exitAfter)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondNS, back)
	a.MovImm(RCX, uint64(1)<<63)
	a.Op(Cmp, RAX, RCX, true)
	a.Jcc(CondE, end)
	a.LeaLabel(R8, afterSlow)
	a.Store(RDI, ncAfter, R8)
	a.Op(Xor, RCX, RCX, true)
	a.Op(Sub, RCX, RAX, true)
	a.OpImm(Sub, RCX, 1, true)
	a.Load(R8, RDI, ncCodeBase)
	a.LoadIdx(RBX, R8, RCX, 8, 0)
	a.MovZX8(RDX, RBX)
	a.Load(R8, RDI, ncSlowTable)
	a.LoadIdx(RDX, R8, RDX, 8, 0)
	a.Load(RSI, RDI, ncTop)
	a.Load(RAX, RSI, offStRegs)
	a.JmpMem(RDI, ncCallH)

	a.Bind(afterSlow)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondS, end)

	a.Bind(back)
	a.Load(RDX, RDI, ncRT)
	a.Load(R11, RDX, offRtBackEdges)
	a.Load(RBX, RDI, ncCodeBase)
	a.LeaIdx(RBX, RBX, RAX, 8, 0)
	a.Load(R12, RDI, ncRegs)
	a.Load(R13, RDI, ncTable)
	a.Load(R15, RDI, ncIC)
	a.Load(R10, RDI, ncTagBase)
	g.dispatch()

	a.Bind(end)
	a.StoreImm(RDI, ncEnded, 1)
	a.Load(RDX, RDI, ncRT)
	a.Load(R11, RDX, offRtBackEdges)
	a.Store(RDI, ncBudget, R11)
	a.Ret()
}

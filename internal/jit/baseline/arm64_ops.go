//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	a64 "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// The arm64 compiler's templates: each operation the compiler owns in
// arm64's instructions -- loads and stores, three operands, compares and
// branches on zero, arm64's immediates and its W registers' zero
// extension -- with the semantics of amd64's (amd64_ops.go), template for
// template.

// always is jump's condition of an unconditional jump.
const always Cond = 0xFF

// const64 is dst = v: MOVZ/MOVN and MOVKs where two instructions make it,
// else a literal's load.
func (c *Compiler) const64(dst Reg, v uint64) {
	zeros, ones := 0, 0
	for i := 0; i < 4; i++ {
		switch uint16(v >> (16 * i)) {
		case 0:
			zeros++
		case 0xFFFF:
			ones++
		}
	}
	if max(zeros, ones) >= 2 {
		c.a.MovImm(dst, v)
		return
	}
	c.lit(dst, v)
}

// orrImm and eorImm are dst = n | imm and n ^ imm: a logical immediate
// where imm has one, else made in x17.
func (c *Compiler) logic(op a64.ALU, dst, n Reg, imm uint64, wide bool) {
	if c.a.LogicImm(op, dst, n, imm, wide) {
		return
	}
	c.a.MovImm(x17, imm)
	c.a.Op(op, dst, n, x17, wide)
}

// markUsed sets the word at UsedAddr, where the template has one: its
// code used. It uses x1 and x6.
func (c *Compiler) markUsed() {
	if c.t.UsedAddr == 0 {
		return
	}
	c.lit(x1, uint64(c.t.UsedAddr))
	c.a.MovImm(x6, 1)
	c.a.Store(x1, 0, x6)
}

// ccElem puts in r the address of byte at of the running template's
// slice whose data's word is at off past the context's closure code
// (Layout's CC offsets): shared code's.
func (c *Compiler) ccElem(r Reg, off int32, at uint64) {
	c.a.EmitCCElem(r, ctx, c.l.CtxCC, off, at)
}

// latticeAt puts in r the address of the lattice byte of the instruction
// at pc: the running template's, in shared code.
func (c *Compiler) latticeAt(r Reg, pc int) {
	if c.t.Shared {
		c.ccElem(r, c.l.CCOps, uint64(pc))
		return
	}
	c.litUnique(r, uint64(c.t.LatticeAddr)+uint64(pc))
}

// epochsHold finds the running template's global sites' epochs' base and
// the global epoch past one, and keeps them in the context's CtxFV and
// CtxEpochNext words for the block's sites (cache's ep). It uses x1 and
// x3.
func (c *Compiler) epochsHold() {
	c.epochsFind()
	c.cache.ep = true
}

// epochsFind is epochsHold's loads and stores, x1 the base after them.
func (c *Compiler) epochsFind() {
	a := &c.a
	l := c.l
	a.Load(x3, ctx, l.CtxEpoch)
	a.Load(x3, x3, 0)
	a.AddImm(x3, x3, 1, true)
	a.Store(ctx, l.CtxEpochNext, x3)
	a.Load(x1, ctx, l.CtxCC)
	a.Load(x1, x1, l.CCEpochs)
	a.Store(ctx, l.CtxFV, x1)
}

// countAt puts in r the address of the count at byte off of the template's
// counts (countOff): the running template's, in shared code.
func (c *Compiler) countAt(r Reg, off uint64) {
	if c.t.Shared {
		c.ccElem(r, c.l.CCCounts, off)
		return
	}
	c.lit(r, uint64(c.t.CountsAddr)+off)
}

// stress is the stress mode's check before the instruction at pc: the
// count at StressAddr taken down, and where it reaches 0, set again and
// the instruction run by its handler as its miss.
func (c *Compiler) stress(pc int, w bytecode.RInstr) {
	a := &c.a
	miss := c.miss(pc, w)
	skip := a.NewLabel()
	c.lit(x5, uint64(c.t.StressAddr))
	a.Load(x6, x5, 0)
	a.SubsImm(x6, x6, 1, true)
	a.Store(x5, 0, x6)
	a.BCond(GT, skip)
	a.MovImm(x6, uint64(int64(c.t.Stress)))
	a.Store(x5, 0, x6)
	a.B(miss)
	a.Bind(skip)
}

// loadInt is x = the int32 v, a number.
func (c *Compiler) loadInt(x XReg, v int32) { c.fconst(x, int64(v)) }

// loadEmpty is R[A] = the empty string, the context's.
func (c *Compiler) loadEmpty(A uint16) {
	c.a.Load(x5, ctx, c.l.CtxEmptyStr)
	c.a.Store(rgs, slotOff(A), x5)
}

// jmp is an unconditional jump of the instruction w at pc to target.
func (c *Compiler) jmp(pc int, w bytecode.RInstr, target int) { c.jump(pc, w, target, always) }

// mod is a remainder of two int32s, the dividend +0 or above and the
// divisor not zero, by an integer division: its result an int32 of the
// dividend's sign. Any other remainder, or operand, its handler's.
func (c *Compiler) mod(pc int, w bytecode.RInstr) bool {
	if c.notNumbers(pc) {
		return false
	}
	a := &c.a
	c.room(3)
	miss := c.miss(pc, w)
	xb := c.num(w.B(), miss)
	xc := c.num(w.C(), miss)
	c.latticeGuard2(pc, c.l.LatticeInt32|c.l.LatticeNumber, xb, xc)
	// The dividend: an int32, its sign bit clear (no -0).
	a.FMovFromF(x5, xb)
	a.CmpImm(x5, 0, true)
	a.BCond(MI, miss)
	c.int32Of(x4, xb, miss)
	// The divisor: an int32 not zero.
	c.int32Of(x1, xc, miss)
	a.Cbz(x1, miss, true)
	a.Sdiv(x6, x4, x1)
	a.Msub(x2, x6, x1, x4)
	xa := c.defCanon(w.A(), true)
	a.Scvtf(xa, x2, true)
	c.stats.Owned++
	return true
}

// toInt32 puts in r's low half ToInt32 of the number in x, the upper half
// the truncation's: its truncation to 64 bits where it is within 2^63 (a
// NaN 0), and past it, which FCVTZS saturates to one of the two limits,
// the compile's routine (wide32Routine) out of line, which uses x2, x4,
// x5 and D0.
func (c *Compiler) toInt32(r Reg, x XReg) {
	a := &c.a
	a.Fcvtzs(r, x)
	// r ^ r>>63 is 1<<63 - 1 of the two limits alone.
	c.eorAsr63(x6, r)
	a.AddsImm(xzr, x6, 1, true)
	wide, back := a.NewLabel(), a.NewLabel()
	a.BCond(VS, wide)
	a.Bind(back)
	c.laterK(coldItem{f: ckWide32, l: labs(wide, back, c.wide32Routine()), x: x, r: [2]uint16{uint16(r)}})
}

// layWide32 is toInt32's way past 2^63 (amd64_ops.go's): its answer, in
// x5, into register k.r[0].
func (c *Compiler) layWide32(k *coldItem) {
	a := &c.a
	ret := a.NewLabel()
	a.Bind(k.lab(0))
	if k.x != 0 {
		a.FMov(0, k.x)
	}
	c.link(ret)
	c.jmpTo(k.lab(2))
	a.Bind(ret)
	a.MovRR(Reg(k.r[0]), x5)
	a.B(k.lab(1))
}

// layNaNWord is k.l[0]: x5 the canonical NaN's word, on at k.l[1].
func (c *Compiler) layNaNWord(k *coldItem) {
	c.a.Bind(k.lab(0))
	c.a.Load(x5, ctx, c.l.CtxNaN)
	c.a.B(k.lab(1))
}

// wide32Routine is the compile's ToInt32 of the number in D0 whose
// truncation to 64 bits saturated: past 2^63, the low 32 bits of its bits
// shifted left by its exponent less the 52 of its fraction, none at 32
// places or more, negated where it is negative; NaN and the infinities 0.
// The answer in x5, its upper half clear; on at lnk. It uses x2 and x4,
// and keeps x0 and x1.
func (c *Compiler) wide32Routine() Label {
	if c.wide32 >= 0 {
		return c.wide32
	}
	if c.sharedRoutine(&c.wide32, rWide32) {
		return c.wide32
	}
	a := &c.a
	c.wide32 = a.NewLabel()
	c.laterK(coldItem{f: ckWide32Routine, l: labs(c.wide32)})
	return c.wide32
}

// int32Of puts in r the number in x where it is an int32, sign-extended;
// anything else goes to miss. It uses x5 and D3.
func (c *Compiler) int32Of(r Reg, x XReg, miss Label) {
	a := &c.a
	a.Fcvtzs(r, x)
	a.Sxtw(x5, r)
	a.Cmp(x5, r, true)
	a.BCond(NE, miss)
	a.Scvtf(3, r, true)
	a.FCmp(3, x)
	a.BCond(NE, miss)
}

// index puts in r the number in x where it is an integer of 32 bits
// unsigned, the index of an element; anything else goes to miss. It uses
// x2 and D3.
func (c *Compiler) index(r Reg, x XReg, miss Label) {
	a := &c.a
	a.Fcvtzs(r, x)
	a.MovRR32(x2, r)
	a.Cmp(x2, r, true)
	a.BCond(NE, miss)
	a.Scvtf(3, r, true)
	a.FCmp(x, 3)
	a.BCond(NE, miss)
}

// refToPtr converts a zero-extended uint32 heap.Ref in ref into a pointer
// in dst (cageBase + ref<<3). tmp must differ from ref.
func (c *Compiler) refToPtr(dst, ref, tmp Reg) {
	a := &c.a
	a.Load(tmp, ctx, c.l.CtxCageBase)
	a.AddLsl(dst, tmp, ref, 3)
}

// objectFromVal validates that val is TagObject with non-zero Ref and puts
// its engine-heap pointer in ptrDst, else jumps to miss. tmp is scratch
// (must differ from val and ptrDst).
func (c *Compiler) objectFromVal(ptrDst, val, tmp Reg, miss Label) {
	a := &c.a
	a.Load(tmp, ctx, c.l.CtxObjBits)
	a.Op(a64.Eor, tmp, tmp, val, true)
	a.MovRR32(ptrDst, tmp)
	a.Cmp(tmp, ptrDst, true)
	a.BCond(NE, miss)
	a.Cbz(ptrDst, miss, false)
	if ptrDst == tmp {
		panic("baseline: objectFromVal ptrDst == tmp")
	}
	a.Load(tmp, ctx, c.l.CtxCageBase)
	a.AddLsl(ptrDst, tmp, ptrDst, 3)
}

// stringFromVal validates that val is TagString with non-zero Ref and puts
// its engine-heap pointer in ptrDst, else jumps to miss. tmp is scratch
// (must differ from val and ptrDst).
func (c *Compiler) stringFromVal(ptrDst, val, tmp Reg, miss Label) {
	a := &c.a
	a.Load(tmp, ctx, c.l.CtxStrBits)
	a.Op(a64.Eor, tmp, tmp, val, true)
	a.MovRR32(ptrDst, tmp)
	a.Cmp(tmp, ptrDst, true)
	a.BCond(NE, miss)
	a.Cbz(ptrDst, miss, false)
	a.Load(tmp, ctx, c.l.CtxCageBase)
	a.AddLsl(ptrDst, tmp, ptrDst, 3)
}

// shapeMatch checks that shReg (*shape pointer) is non-nil, has a non-zero
// recordID, and matches objPtr.Aux32 (uint32), else jumps to miss.
// Clobbers tmp (may equal shReg) and x6.
func (c *Compiler) shapeMatch(objPtr, shReg, tmp Reg, miss Label) {
	a, l := &c.a, c.l
	a.Cbz(shReg, miss, true)
	a.LoadU32(tmp, shReg, l.ShapeRecordID)
	a.LoadU32(x6, objPtr, l.ObjShape)
	a.Cmp(tmp, x6, false)
	a.BCond(NE, miss)
}

// loadObjShape loads the *shape of objPtr via objPtr.Aux32 -> rt.shapeTable[id]
// into dst, going to miss if id == 0, out of bounds, or nil. tmp must differ
// from dst, objPtr, and x6.
func (c *Compiler) loadObjShape(dst, objPtr, tmp Reg, miss Label) {
	a, l := &c.a, c.l
	a.LoadU32(tmp, objPtr, l.ObjShape)
	a.Load(dst, ctx, l.CtxRT)
	a.Load(x6, dst, l.RtShapeTable+8)
	a.Cmp(tmp, x6, true)
	a.BCond(HS, miss)
	a.Load(dst, dst, l.RtShapeTable)
	a.LoadIdx(dst, dst, tmp, true)
	a.Cbz(dst, miss, true)
}

// loadValn puts objPtr's property count in dst (uint8 Valn, or uint32
// ValueArrayHeader.InitLen when Valn == 255). tmp must differ from dst and objPtr.
func (c *Compiler) loadValn(dst, objPtr, tmp Reg) {
	a, l := &c.a, c.l
	done := a.NewLabel()
	a.LoadU8(dst, objPtr, l.ObjValn)
	a.CmpImm(dst, 255, false)
	a.BCond(NE, done)
	a.LoadU32(tmp, objPtr, l.ObjValp)
	a.Load(dst, ctx, l.CtxCageBase)
	a.AddLsl(tmp, dst, tmp, 3)
	a.AddImm(tmp, tmp, -int64(l.VAHdrSize), true)
	a.LoadU32(dst, tmp, l.VAInitLen)
	a.Bind(done)
}

// propSlotAddr puts the address of property slot idxReg of objPtr in dst
// (cageBase + (objPtr.Vals + idxReg)<<3). tmp must differ from objPtr and
// idxReg (dst may equal idxReg or tmp).
func (c *Compiler) propSlotAddr(dst, objPtr, idxReg, tmp Reg) {
	a, l := &c.a, c.l
	a.LoadU32(tmp, objPtr, l.ObjValp)
	a.Op(a64.Add, tmp, tmp, idxReg, true)
	a.Load(dst, ctx, l.CtxCageBase)
	a.AddLsl(dst, dst, tmp, 3)
}

// externData puts in dataDst the Go payload of the object at objPtr, whose
// ExternSlot's address is at externOff, or goes to miss where it has none or
// one of another type than the word at [ctx+typeOff]. tmp must differ from
// dataDst, objPtr, and x6; dataDst may be objPtr.
func (c *Compiler) externData(dataDst, objPtr Reg, externOff, typeOff int32, tmp Reg, miss Label) {
	a, l := &c.a, c.l
	a.Load(tmp, objPtr, externOff)
	a.Cbz(tmp, miss, true)
	a.Load(dataDst, tmp, l.ESData)
	c.cmpMem(dataDst, ctx, typeOff)
	a.BCond(NE, miss)
	a.Load(dataDst, tmp, l.ESData+8)
}

// typedPayload is amd64's.
func (c *Compiler) typedPayload(dataDst, objPtr Reg) {
	c.a.Load(dataDst, objPtr, c.l.ObjExtData)
	c.a.Load(dataDst, dataDst, c.l.ESData+8)
}

// externDataWord is externData comparing the payload's type word against
// the immediate typeWord.
func (c *Compiler) externDataWord(dataDst, objPtr Reg, externOff int32, typeWord uint64, tmp Reg, miss Label) {
	a, l := &c.a, c.l
	a.Load(tmp, objPtr, externOff)
	a.Cbz(tmp, miss, true)
	a.Load(dataDst, tmp, l.ESData)
	c.lit(x6, typeWord)
	a.Cmp(dataDst, x6, true)
	a.BCond(NE, miss)
	a.Load(dataDst, tmp, l.ESData+8)
}

// object puts in x3 the engine-heap object pointer register r holds,
// leaving the full NaN-boxed Value in x5, going to miss where it holds none.
// It uses x4.
func (c *Compiler) object(r uint16, miss Label) {
	c.ldSlot(x5, r)
	c.objectFromVal(x3, x5, x4, miss)
}

// icEntry puts in x1 the address of the site's cache entry C: x22 is the
// frame's first entry's.
func (c *Compiler) icEntry(C int) {
	a := &c.a
	off := int64(C) * int64(c.l.CacheSize)
	if DebugX&8 != 0 && c.t.ICAddr != 0 {
		// A debugging run's check that x22 is the template's.
		ok := a.NewLabel()
		c.lit(x1, uint64(c.t.ICAddr))
		a.Cmp(x1, icr, true)
		a.BCond(EQ, ok)
		c.trap()
		a.Bind(ok)
	}
	a.AddImm(x1, icr, off, true)
}

// addProp is add_prop's R[A].name += R[B], and add_prop_imm's += SB, by
// site C, of an own number of the shape the site remembers: its word
// alone written. Anything else its handler's.
func (c *Compiler) addProp(pc int, w bytecode.RInstr, imm bool) bool {
	a := &c.a
	l := c.l
	C := int(w.C())
	if C >= c.t.ICSites || c.cache.find(w.A()) >= 0 {
		return false
	}
	c.room(1)
	miss := c.miss(pc, w)
	var xb XReg = 1
	if !imm {
		xb = c.num(w.B(), miss)
	}
	c.object(w.A(), miss)
	c.icEntry(C)
	a.Load(x4, x1, l.CacheOwnShape)
	c.shapeMatch(x3, x4, x4, miss)
	a.LoadS32(x2, x1, l.CacheIdx)
	c.propSlotAddr(x2, x3, x2, x4)
	if imm {
		c.fconst(1, int64(w.SB()))
	}
	c.numberAdd(x2, xb, miss)
	c.stats.Owned++
	return true
}

// numberAdd adds the number in x to the number at [r], canonical where a
// NaN, going to miss where [r] holds no number. It uses x5 and D0.
func (c *Compiler) numberAdd(r Reg, x XReg, miss Label) {
	a := &c.a
	a.Load(x5, r, 0)
	a.Cmp(x5, tag, true)
	a.BCond(HS, miss)
	a.FMovToF(0, x5)
	a.FArith(a64.FAdd, 0, 0, x)
	done := a.NewLabel()
	a.FCmp(0, 0)
	a.BCond(VC, done)
	a.LoadF(0, ctx, c.l.CtxNaN)
	a.Bind(done)
	a.StoreF(r, 0, 0)
}

// elemsDense goes to miss where the object at x3's flags, masked by mask,
// are not its own elements' (FlagExt alone). It uses x2.
func (c *Compiler) elemsDense(mask uint16, miss Label) {
	a := &c.a
	a.LoadU16(x2, x3, c.l.ObjFlags)
	a.AndImm(x2, x2, uint64(mask), false)
	a.CmpImm(x2, int64(c.l.FlagExt), false)
	a.BCond(NE, miss)
}

// addIndex is a statement's update of a dense array's element holding a
// number, by a number: add_index's R[A][R[B]] += R[C], add_index_k's
// R[A][C] += R[B] and add_index_imm's R[A][R[B]] += SC, the element's
// word alone written. Anything else its handler's.
func (c *Compiler) addIndex(pc int, w bytecode.RInstr, op bytecode.ROp) bool {
	a := &c.a
	l := c.l
	A := w.A()
	if c.cache.find(A) >= 0 {
		return false
	}
	c.room(2)
	miss := c.miss(pc, w)
	var xv, xk XReg = 1, 0
	switch op {
	case bytecode.RAddIndex:
		xk = c.num(w.B(), miss)
		xv = c.num(w.C(), miss)
	case bytecode.RAddIndexK:
		xv = c.num(w.B(), miss)
	case bytecode.RAddIndexI:
		xk = c.num(w.B(), miss)
		c.fconst(1, int64(w.SC()))
	}
	c.object(A, miss)
	if op == bytecode.RAddIndexK {
		a.MovImm(x1, uint64(w.C()))
	} else {
		c.index(x1, xk, miss)
	}
	c.elemsDense(l.FlagMapped|l.FlagShared|l.FlagExt, miss)
	a.LoadU32(x2, x3, l.ArrElems)
	a.Cbz(x2, miss, false)
	a.LoadU32(x4, x3, l.ArrLen)
	a.Cmp(x1, x4, true)
	a.BCond(HS, miss)
	a.Op(a64.Add, x2, x2, x1, true)
	a.Load(x4, ctx, l.CtxCageBase)
	a.AddLsl(x1, x4, x2, 3)
	c.numberAdd(x1, xv, miss)
	c.stats.Owned++
	return true
}

// charCodeAt is char_code_at's s.charCodeAt(i) of a flat string, the
// method String.prototype's entry of the realm's cache of primitives'
// properties holds for the site's key the built-in itself, not bound, and
// i, register X, a number: the code unit at i, NaN as 0, truncated, or
// NaN past the string. A rope, the code units of a string not ASCII not
// made yet, anything else its handler's.
func (c *Compiler) charCodeAt(pc int, w bytecode.RInstr) bool {
	a := &c.a
	l := c.l
	C := int(w.C())
	A, B, X := w.A(), w.B(), uint16(w.X())
	var key uint32
	if C < c.t.ICSites {
		key, _ = c.siteKey(C)
	}
	if key == 0 || l.PrimSize == 0 || c.cache.find(B) >= 0 {
		return false
	}
	c.room(1)
	miss := c.miss(pc, w)
	xi := c.num(X, miss)
	// The string.
	c.ldSlot(x5, B)
	c.stringFromVal(x3, x5, x1, miss)
	// The method: String.prototype's entry for the key, of this
	// prototype and its shape, the built-in.
	a.Load(x2, ctx, l.CtxRT)
	a.Load(x2, x2, l.RtRealm)
	a.Load(x4, ctx, l.CtxProtoStr)
	a.Op(a64.Add, x4, x2, x4, true)
	a.LoadU32(x4, x4, 0)
	a.Cbz(x4, miss, false)
	a.Load(x6, ctx, l.CtxPrimProps)
	a.AddImm(x1, x6, int64(key&63)*int64(l.PrimSize), true)
	a.Op(a64.Add, x1, x1, x2, true)
	a.LoadU32(x5, x1, l.PrimKey)
	a.CmpImm(x5, int64(key), false)
	a.BCond(NE, miss)
	a.LoadU32(x6, x1, l.PrimProto)
	a.Cmp(x4, x6, false)
	a.BCond(NE, miss)
	c.refToPtr(x4, x4, x6)
	a.Load(x5, x1, l.PrimShape)
	c.shapeMatch(x4, x5, x5, miss)
	a.LoadS32(x5, x1, l.PrimIdx)
	c.propSlotAddr(x5, x4, x5, x6)
	a.Load(x1, x5, 0)
	c.objectFromVal(x4, x1, x6, miss)
	a.LoadU8(x2, x4, l.ObjClass)
	a.CmpImm(x2, int64(l.ClassFunction), false)
	a.BCond(NE, miss)
	c.externData(x5, x4, l.FuncExtern, l.CtxFuncType, x2, miss)
	a.LoadU8(x2, x5, l.FDElemOp)
	a.CmpImm(x2, int64(l.ElemStrCharCodeAt), false)
	a.BCond(NE, miss)
	a.LoadU8(x2, x5, l.FDBound)
	a.Cbnz(x2, miss, false)
	// The position, truncated, NaN as 0 (FCVTZS's): below the length, or
	// NaN.
	wide, have, nan, done := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Fcvtzs(x1, xi)
	a.LoadU32(x6, x3, l.StrLen)
	a.Cmp(x1, x6, true)
	a.BCond(HS, nan)
	a.LoadU8(x2, x3, l.ObjClass)
	a.CmpImm(x2, int64(l.KindFlatASCII), false)
	a.BCond(NE, wide)
	a.AddImm(x2, x3, int64(l.StrS), true)
	a.LoadU8Idx(x1, x2, x1)
	a.Bind(have)
	a.Scvtf(0, x1, true)
	a.Bind(done)
	xa := c.defCanon(A, true)
	a.FMov(xa, 0)
	c.laterK(coldItem{f: ckCharCodeWide, l: labs(wide, miss, have, nan, done)})
	c.stats.Owned++
	return true
}

// iterNext is iter_next of a for-of's cursor over a dense array by the
// intrinsic iterator: its next element but a hole to R[A], the cursor's
// index stepped; past the end of an array of no sparse elements, the
// cursor done and the jump by SC taken, as the handler leaves it. A
// generator's cursor, anything else, its handler's.
func (c *Compiler) iterNext(pc int, w bytecode.RInstr) bool {
	a := &c.a
	l := c.l
	A, B := w.A(), w.B()
	t := pc + 1 + int(w.SC())
	if l.IterType == 0 || c.cache.find(B) >= 0 || t <= pc || t >= len(c.t.Code) {
		return false
	}
	miss := c.miss(pc, w)
	c.flush()
	c.object(B, miss)
	a.LoadU8(x1, x3, l.ObjClass)
	a.CmpImm(x1, int64(l.ClassCursor), false)
	a.BCond(NE, miss)
	c.externDataWord(x4, x3, l.ObjExtData, l.IterType, x1, miss)
	a.MovRR(x3, x4)
	a.LoadU8(x1, x3, l.ItDone)
	a.Cbnz(x1, miss, false)
	a.LoadU32(x4, x3, l.ItArr)
	a.Cbz(x4, miss, false)
	c.refToPtr(x4, x4, x2)
	a.Load(x1, x3, l.ItIdx)
	a.LoadU16(x2, x4, l.ObjFlags)
	a.AndImm(x2, x2, uint64(l.FlagExt|l.FlagSparse), false)
	a.CmpImm(x2, int64(l.FlagExt), false)
	a.BCond(NE, miss)
	end := a.NewLabel()
	a.LoadU32(x6, x4, l.ArrLen)
	a.Cmp(x1, x6, true)
	a.BCond(HS, end)
	a.LoadU32(x6, x4, l.ArrElems)
	a.Cbz(x6, miss, false)
	c.refToPtr(x4, x6, x2)
	a.LoadIdx(x5, x4, x1, true)
	c.const64(x2, l.HoleWord)
	a.Cmp(x5, x2, true)
	a.BCond(EQ, miss)
	a.Load(x6, x3, l.ItIdx)
	a.AddImm(x6, x6, 1, true)
	a.Store(x3, l.ItIdx, x6)
	c.cache.drop(A)
	a.Store(rgs, slotOff(A), x5)
	c.laterK(coldItem{f: ckStepEnd, l: labs(end), pc: int32(t)})
	c.stats.Owned++
	return true
}

// cmpUpval is a compare-and-branch of R[A] with upvalue B, two numbers;
// anything else its handler's. Its operands have no lattice.
func (c *Compiler) cmpUpval(pc int, w bytecode.RInstr, cond bcond) bool {
	a := &c.a
	c.room(1)
	// The block's slots written back before the upvalue is read, so that a
	// miss has nothing to write back.
	c.flush()
	miss := c.miss(pc, w)
	if c.goCompareOK(w) {
		// What is no number Go's comparison's (compare.go).
		miss = c.goCompareMiss(pc, w)
	}
	xa := c.num(w.A(), miss)
	c.upvalAddr(uint32(w.B()), miss)
	a.Load(x5, x3, 0)
	a.Cmp(x5, tag, true)
	a.BCond(HS, miss)
	a.FMovToF(1, x5)
	a.FCmp(1, xa)
	c.jump(pc, w, pc+1+int(w.SC()), cond.f())
	c.cache.reset()
	c.stats.Owned++
	return true
}

// postStep is post_inc or post_dec of a number: R[A] = R[B], then R[B] =
// R[A] + 1 or - 1. Anything else its handler's.
func (c *Compiler) postStep(pc int, w bytecode.RInstr, inc bool) bool {
	if c.notNumbers(pc) {
		return false
	}
	a := &c.a
	A, B := w.A(), w.B()
	c.room(3)
	miss := c.miss(pc, w)
	xb := c.num(B, miss)
	c.latticeGuard1(pc, c.l.LatticeInt32|c.l.LatticeNumber, xb, false)
	canon := c.canon(B)
	c.fconst(1, 1)
	op := a64.FAdd
	if !inc {
		op = a64.FSub
	}
	a.FArith(op, 0, xb, 1)
	a.FMov(2, xb)
	// A sum with one keeps a canonical NaN.
	xa := c.defCanon(A, canon)
	a.FMov(xa, 2)
	xb = c.defCanon(B, canon)
	a.FMov(xb, 0)
	c.stats.Owned++
	return true
}

// arithInt32 is add_i32's, sub_i32's and add_imm_i32's ToInt32 of the
// sum or difference of two numbers, or of one and SC where imm; anything
// else its handler's.
func (c *Compiler) arithInt32(pc int, w bytecode.RInstr, op fop, imm bool) bool {
	if c.notNumbers(pc) {
		return false
	}
	a := &c.a
	c.room(3)
	miss := c.miss(pc, w)
	xb := c.num(w.B(), miss)
	var xc XReg = 1
	if imm {
		c.latticeGuard1(pc, c.l.LatticeInt32, xb, true)
		c.fconst(1, int64(w.SC()))
	} else {
		xc = c.num(w.C(), miss)
		c.latticeGuard2(pc, c.l.LatticeInt32|c.l.LatticeNumber, xb, xc)
	}
	a.FArith(op.farith(), 0, xb, xc)
	c.toInt32(x0, 0)
	xa := c.defCanon(w.A(), true)
	a.Scvtf(xa, x0, false)
	c.stats.Owned++
	return true
}

// latticeGuard1 records x0's kind (and an int32 immediate where imm) when
// pc's lattice byte has none of bits yet; the common already-recorded check
// stays inline without constructing a slice.
func (c *Compiler) latticeGuard1(pc int, bits uint8, rx0 XReg, imm bool) {
	if c.latticeSet(pc, bits) {
		return
	}
	c.emitLatticeGuard(pc, bits, rx0, 0, 1, imm)
}

// latticeGuard2 records rx0 and rx1's kinds when pc's lattice byte has none of
// bits yet.
func (c *Compiler) latticeGuard2(pc int, bits uint8, rx0, rx1 XReg) {
	if c.latticeSet(pc, bits) {
		return
	}
	c.emitLatticeGuard(pc, bits, rx0, rx1, 2, false)
}

// emitLatticeGuard emits the lattice test and queues ckLearn out of line.
//
//go:noinline
func (c *Compiler) emitLatticeGuard(pc int, bits uint8, rx0, rx1 XReg, n uint64, imm bool) {
	a := &c.a
	l0 := a.NewLabels(2)
	learn, back := l0, l0+1
	c.latticeAt(x1, pc)
	a.LoadU8(x6, x1, 0)
	a.TstImm(x6, uint64(bits), false)
	a.BCond(EQ, learn)
	a.Bind(back)
	k := coldItem{
		f: ckLearn,
		l: [5]int32{int32(learn), int32(back), int32(c.learnRoutine(rx0)), -1},
		n: n,
	}
	if n == 2 {
		k.l[3] = int32(c.learnRoutine(rx1))
	}
	if imm {
		k.r[0] = 1
	}
	c.laterK(k)
}

// layLearn is latticeGuard's learning (amd64_ops.go's), the byte at x1.
func (c *Compiler) layLearn(k *coldItem) {
	a := &c.a
	a.Bind(k.lab(0))
	n := int(k.n)
	if k.r[0] == 0 && n > 0 {
		for i := range n - 1 {
			next := a.NewLabel()
			a.EmitStubLink(lnk, next, k.lab(2+i))
			a.Bind(next)
		}
		a.EmitStubLink(lnk, k.lab(1), k.lab(2+n-1))
		return
	}
	for i := range n {
		next := a.NewLabel()
		a.EmitStubLink(lnk, next, k.lab(2+i))
		a.Bind(next)
	}
	if k.r[0] != 0 {
		// The immediate's kind, an int32's, where the byte lacks it.
		a.LoadU8(x4, x1, 0)
		c.logic(a64.Orr, x4, x4, uint64(c.l.LatticeInt32), false)
		a.Store8(x1, 0, x4)
	}
	a.B(k.lab(1))
}

// learnRoutine is the compile's shared learning of the number in x, for
// the lattice byte at x1, as the feedback dispatcher learns it: where the
// byte has no number's bit yet, x's kind, an int32's or a double's, added
// to it; on at lnk. It uses x3, x4, x5 and D3.
func (c *Compiler) learnRoutine(x XReg) Label {
	i := int(x - cacheRegs[0])
	if c.learns[i] >= 0 {
		return c.learns[i]
	}
	if c.sharedRoutine(&c.learns[i], rLearn+i) {
		return c.learns[i]
	}
	a := &c.a
	r := a.NewLabel()
	c.learns[i] = r
	c.laterK(coldItem{f: ckLearnRoutine, l: labs(r), x: x})
	return r
}

// arith is R[A] = R[B] op R[C], op SC, or op 1, of numbers: held in
// registers, a slot that is no number its handler's.
func (c *Compiler) arith(pc int, w bytecode.RInstr, op fop, operand int) bool {
	if c.notNumbers(pc) {
		return false
	}
	bits := c.l.LatticeInt32 | c.l.LatticeNumber
	if operand == 1 {
		bits = c.l.LatticeInt32
	}
	a := &c.a
	c.room(3)
	miss := c.miss(pc, w)
	xb := c.num(w.B(), miss)
	var xc XReg = 1
	if operand == 0 {
		xc = c.num(w.C(), miss)
		c.latticeGuard2(pc, bits, xb, xc)
	} else {
		c.latticeGuard1(pc, bits, xb, operand == 1)
	}
	switch operand {
	case 1:
		c.fconst(1, int64(w.SC()))
	case 2:
		c.fconst(1, 1)
	}
	// A sum with an immediate keeps a canonical NaN; a product with one,
	// or an operation of two registers, may make the processor's.
	xa := c.defCanon(w.A(), operand != 0 && op != fMul && c.canon(w.B()))
	a.FArith(op.farith(), xa, xb, xc)
	c.stats.Owned++
	return true
}

// negate is R[A] = -R[B] of a number held in a register: its sign bit
// flipped. What is no number its handler's.
func (c *Compiler) negate(pc int, w bytecode.RInstr) bool {
	if c.notNumbers(pc) {
		return false
	}
	c.room(2)
	miss := c.miss(pc, w)
	xb := c.num(w.B(), miss)
	// Its operand's kind, as amd64's.
	c.latticeGuard1(pc, c.l.LatticeInt32|c.l.LatticeNumber, xb, false)
	xa := c.defCanon(w.A(), false)
	c.a.FNeg(xa, xb)
	c.stats.Owned++
	return true
}

// bitwise is R[A] = R[B] op R[C], or op SC, of numbers held in registers,
// each made an int32 (toInt32). The result, an int32 or, of >>>, a
// uint32, held as a number.
func (c *Compiler) bitwise(pc int, w bytecode.RInstr, k bitOp) bool {
	if c.notNumbers(pc) {
		return false
	}
	a := &c.a
	bits := c.l.LatticeInt32 | c.l.LatticeNumber
	c.room(3)
	miss := c.miss(pc, w)
	xb := c.num(w.B(), miss)
	if k.imm {
		c.latticeGuard1(pc, bits, xb, true)
	} else {
		xc := c.num(w.C(), miss)
		c.latticeGuard2(pc, bits, xb, xc)
		c.toInt32(x1, xc)
	}
	c.toInt32(x0, xb)
	var sh a64.Shift
	var alu a64.ALU
	switch k.op {
	case bShl:
		sh = a64.Lsl
	case bSar:
		sh = a64.Asr
	case bShr:
		sh = a64.Lsr
	case bAnd:
		alu = a64.And
	case bOr:
		alu = a64.Orr
	case bXor:
		alu = a64.Eor
	}
	switch {
	case k.isShift && k.imm:
		a.ShiftImm(sh, x0, x0, uint8(w.SC()&31), false)
	case k.isShift:
		a.ShiftReg(sh, x0, x0, x1, false)
	case k.imm:
		c.logic(alu, x0, x0, uint64(int64(w.SC())), false)
	default:
		a.Op(alu, x0, x0, x1, false)
	}
	xa := c.defCanon(w.A(), true)
	// A 32-bit operation clears the upper half: >>>'s is a uint32.
	a.Scvtf(xa, x0, k.unsigned)
	c.stats.Owned++
	return true
}

// nullJump is jnull or jnotnull, the jump taken where R[A] is null -- or
// undefined, but where X's RNullStrict bit says === -- (when) or is not:
// a number held never is; an object that is == null (Annex B's
// [[IsHTMLDDA]]) its handler's.
func (c *Compiler) nullJump(pc int, w bytecode.RInstr, when bool) bool {
	a := &c.a
	l := c.l
	A := w.A()
	strict := w.X()&bytecode.RNullStrict != 0
	held := c.cache.find(A) >= 0
	var miss Label = -1
	if !held && !strict {
		miss = c.miss(pc, w)
	}
	c.flush()
	target := pc + 1 + int(w.SC())
	yes, no := a.NewLabel(), a.NewLabel()
	if !held {
		c.ldSlot(x5, A)
		c.cmpMem(x5, ctx, l.CtxNull)
		a.BCond(EQ, yes)
		if !strict {
			c.cmpMem(x5, ctx, l.CtxUndef)
			a.BCond(EQ, yes)
			c.objectFromVal(x4, x5, x1, no)
			a.LoadU16(x1, x4, l.ObjFlags)
			a.TstImm(x1, uint64(l.FlagHTMLDDA), false)
			a.BCond(NE, miss)
		}
	}
	a.B(no)
	if when {
		a.Bind(yes)
		c.jump(pc, w, target, always)
		a.Bind(no)
	} else {
		a.Bind(no)
		c.jump(pc, w, target, always)
		a.Bind(yes)
	}
	c.cache.reset()
	c.stats.Owned++
	return true
}

// jumpTypeof is jtypeof: the jump taken where typeof R[A] is, or is not
// where X's RCmpTrue bit is clear, the type X names -- undefined, object,
// boolean, number, string or function; a symbol's and a BigInt's are the
// handler's -- as the handlers' typeIndex finds it: a number held is a
// number; an object that is == null or a proxy the handler's.
func (c *Compiler) jumpTypeof(pc int, w bytecode.RInstr) bool {
	a := &c.a
	l := c.l
	t := w.X() &^ l.CmpTrue
	want := w.X()&l.CmpTrue != 0
	if t > 7 || t == 5 || t == 6 {
		return false
	}
	A := w.A()
	held := c.cache.find(A) >= 0
	var miss Label = -1
	if !held {
		miss = c.miss(pc, w)
	}
	c.flush()
	target := pc + 1 + int(w.SC())
	match, other, odd := a.NewLabel(), a.NewLabel(), a.NewLabel()
	if held {
		if t == 3 {
			a.B(match)
		} else {
			a.B(other)
		}
	} else {
		c.ldSlot(x5, A)
		switch t {
		case 0:
			// undefined, or document.all's kind of object, whose typeof
			// is "undefined": the handler's.
			c.cmpMem(x5, ctx, l.CtxUndef)
			a.BCond(EQ, match)
			c.objectFromVal(x4, x5, x2, odd)
			a.LoadU16(x2, x4, l.ObjFlags)
			a.TstImm(x2, uint64(l.FlagHTMLDDA), false)
			a.BCond(NE, miss)
			a.B(other)
		case 2:
			c.cmpMem(x5, ctx, l.CtxTrue)
			a.BCond(EQ, match)
			c.cmpMem(x5, ctx, l.CtxFalse)
			a.BCond(EQ, match)
			a.B(odd)
		case 3:
			a.Cmp(x5, tag, true)
			a.BCond(LO, match)
			a.B(odd)
		case 4:
			a.ShiftImm(a64.Lsr, x1, x5, 32, true)
			a.CmpImm(x1, int64(l.TagStrHi), false)
			a.BCond(EQ, match)
			a.B(odd)
		case 1, 7:
			// An object: a function's where its class is ClassFunction,
			// a proxy's and one == null the handler's; else an object's.
			// null is an object's too.
			fn := a.NewLabel()
			if t == 1 {
				c.cmpMem(x5, ctx, l.CtxNull)
				a.BCond(EQ, match)
			}
			c.objectFromVal(x4, x5, x2, odd)
			a.LoadU16(x2, x4, l.ObjFlags)
			a.TstImm(x2, uint64(l.FlagHTMLDDA), false)
			a.BCond(NE, miss)
			a.LoadU8(x1, x4, l.ObjClass)
			a.CmpImm(x1, int64(l.ClassFunction), false)
			a.BCond(EQ, fn)
			a.CmpImm(x1, int64(l.ClassProxy), false)
			a.BCond(EQ, miss)
			if t == 1 {
				a.B(match)
				a.Bind(fn)
				a.B(other)
			} else {
				a.B(other)
				a.Bind(fn)
				a.B(match)
			}
		}
	}
	if !held {
		// A value of no type typeof names -- an uninitialized binding's
		// -- the handler's.
		c.laterK(coldItem{f: ckTypeofOdd, l: labs(odd, other, miss)})
	} else {
		a.Bind(odd)
	}
	yes, no := match, other
	if !want {
		yes, no = other, match
	}
	a.Bind(yes)
	c.jump(pc, w, target, always)
	a.Bind(no)
	c.cache.reset()
	c.stats.Owned++
	return true
}

// loadConst is R[A] = Constants[BC]: a number held, any other Value's word
// copied from the template's constants.
func (c *Compiler) loadConst(pc int, w bytecode.RInstr) bool {
	a := &c.a
	i := int(w.BC())
	if i >= c.t.Consts {
		return false
	}
	A := w.A()
	c.room(1)
	if n := c.t.ConstNumber; n != nil {
		if bits, ok := n(i); ok {
			x := c.defCanon(A, true)
			if imm, ok := a64.FloatImm(bits); ok {
				a.FMovImm(x, imm)
			} else if bits == 0 {
				a.FMovToF(x, xzr)
			} else {
				c.const64(x6, bits)
				a.FMovToF(x, x6)
			}
			c.stats.Owned++
			return true
		}
	}
	c.cache.drop(A)
	if c.t.Shared {
		if c.loadConstSharedStamped(A, i) {
			c.stats.Owned++
			return true
		}
		c.ccElem(x1, c.l.CCConsts, 8*uint64(i))
	} else {
		c.lit(x1, uint64(c.t.ConstsAddr)+8*uint64(i))
	}
	a.Load(x5, x1, 0)
	a.Store(rgs, slotOff(A), x5)
	c.stats.Owned++
	return true
}

// cmp is a compare-and-branch of numbers: A with B, or with the immediate
// SB, the jump taken on cond.
func (c *Compiler) cmp(pc int, w bytecode.RInstr, imm, swap bool, cond bcond) bool {
	if c.notNumbers(pc) {
		// A site that has met what is no number: Go's comparison, called
		// (compare.go).
		if !c.goCompareOK(w) {
			return false
		}
		c.endBlock()
		c.goCompare(pc, w, false)
		c.stats.Owned++
		return true
	}
	bits := c.l.LatticeInt32 | c.l.LatticeNumber
	if imm {
		bits = c.l.LatticeInt32
	}
	a := &c.a
	c.room(2)
	miss := c.miss(pc, w)
	xa := c.num(w.A(), miss)
	var xb XReg = 1
	if !imm {
		xb = c.num(w.B(), miss)
		c.latticeGuard2(pc, bits, xa, xb)
	} else {
		c.latticeGuard1(pc, bits, xa, true)
	}
	// The block ends at the branch: its slots written back, which the
	// compare's flags must follow, the registers kept for a loop's back
	// edge.
	c.flush()
	if imm {
		c.fconst(1, int64(int16(w.B())))
	}
	if swap {
		a.FCmp(xb, xa)
	} else {
		a.FCmp(xa, xb)
	}
	c.jump(pc, w, pc+1+int(w.SC()), cond.f())
	c.cache.reset()
	c.stats.Owned++
	return true
}

// jump is the branch of the instruction w at pc to target, on cond (or
// always), the frame written. A backward one spends a turn of the
// interrupt budget, x23, as the handlers' jumps do -- its end the
// handler's, which leaves the check to Go -- and its distance of the
// template's work for back edges, whose end ends the budget, as the
// feedback dispatcher's jumps do.
func (c *Compiler) jump(pc int, w bytecode.RInstr, target int, cond Cond) {
	c.jumpSpent(pc, w, target, cond, pc)
}

// jumpSpent is jump, the instruction at spent run by its handler where
// the budget is spent.
func (c *Compiler) jumpSpent(pc int, w bytecode.RInstr, target int, cond Cond, spentPC int) {
	a := &c.a
	if target < 0 || target >= len(c.t.Code) {
		// Never the case of verified code: the handler's.
		c.toHandler(pc, w)
		return
	}
	if !c.leader[target] {
		// A jump lands at the start of a block only, whose code holds no
		// register the jumping path may not: target lists every jump the
		// compiler owns.
		panic(fmt.Sprintf("baseline: %v at %d jumps to %d, no block's start", w.Op(), pc, target))
	}
	if target > pc {
		if cond == always {
			a.B(c.pcLabel(target))
		} else {
			a.BCond(cond, c.pcLabel(target))
		}
		return
	}
	// Backward: the budget's spending inline, past a jump over it where
	// the branch is not taken.
	skip := a.NewLabel()
	if cond != always {
		a.BCond(cond.Invert(), skip)
	}
	spent, edgesEnd := a.NewLabel(), a.NewLabel()
	if c.countsEdges() {
		// The running template's work.
		a.Load(x5, ctx, c.l.CtxCC)
		a.Load(x6, x5, c.l.CCEdges)
		a.AddsImm(x6, x6, int64(target-pc-1), true)
		a.Store(x5, c.l.CCEdges, x6)
		a.BCond(LE, edgesEnd)
	}
	a.SubsImm(bud, bud, 1, true)
	a.BCond(LE, spent)
	a.B(c.backTo(target))
	a.Bind(skip)
	c.laterK(coldItem{f: ckSpent, l: labs(edgesEnd, spent), pc: int32(spentPC)})
}

// laySpent is a backward jump's ways where its budget is spent
// (amd64_ops.go's).
func (c *Compiler) laySpent(k *coldItem) {
	a := &c.a
	spentPC := int(k.pc)
	if c.countsEdges() {
		a.Bind(k.lab(0))
		c.markUsed()
		a.Load(x5, ctx, c.l.CtxRT)
		a.Load(x6, x5, c.l.RtEdgeCredit)
		a.Op(a64.Sub, x6, x6, bud, true)
		a.AddImm(x6, x6, 1, true)
		a.Store(x5, c.l.RtEdgeCredit, x6)
		a.MovImm(bud, 1)
		c.toHandler(spentPC, c.t.Code[spentPC])
	}
	a.Bind(k.lab(1))
	c.markUsed()
	a.AddImm(bud, bud, 1, true)
	c.toHandler(spentPC, c.t.Code[spentPC])
}

// layToHandler is k.l[0]: the instruction k.w at k.pc run by its handler.
func (c *Compiler) layToHandler(k *coldItem) {
	c.a.Bind(k.lab(0))
	c.toHandler(int(k.pc), k.w)
}

// truth is jmp_true or jmp_false of a number, or of a boolean, the jump
// taken where R[A] is truthy (when) or falsy; any other value its
// handler's.
func (c *Compiler) truth(pc int, w bytecode.RInstr, when bool) bool {
	a := &c.a
	c.endBlock()
	l0 := a.NewLabels(2)
	slow, no := l0, l0+1
	if !c.truthStamped(w.A(), slow, no) {
		l1 := a.NewLabels(2)
		isNum, yes := l1, l1+1
		c.ldSlot(x5, w.A())
		a.Cmp(x5, tag, true)
		a.BCond(LO, isNum)
		a.MovImm(x4, c.l.TrueWord)
		a.Cmp(x5, x4, true)
		a.BCond(EQ, yes)
		for _, falsy := range []uint64{c.l.FalseWord, c.l.UndefWord, c.l.NullWord} {
			a.MovImm(x4, falsy)
			a.Cmp(x5, x4, true)
			a.BCond(EQ, no)
		}
		a.B(slow)
		a.Bind(isNum)
		// A number: truthy where neither zero nor NaN.
		a.FMovToF(0, x5)
		c.raw(0x1E602008) // FCMP D0, #0.0
		a.BCond(EQ, no)
		a.BCond(VS, no)
		a.Bind(yes)
	}
	target := pc + 1 + int(int32(w.BC()))
	next := a.NewLabel()
	if when {
		c.jump(pc, w, target, always)
		a.Bind(no)
	} else {
		a.B(next)
		a.Bind(no)
		c.jump(pc, w, target, always)
	}
	a.Bind(next)
	c.laterK(coldItem{f: ckToHandler, l: [5]int32{int32(slow)}, pc: int32(pc), w: w})
	c.stats.Owned++
	return true
}

// move is R[A] = R[B]: a number held in a register stays held, for A too;
// any other register's word is copied in the frame, and A's held number,
// if any, forgotten.
func (c *Compiler) move(pc int, w bytecode.RInstr) {
	a := &c.a
	A, B := w.A(), w.B()
	if A == B {
		return
	}
	c.room(1)
	if i := c.cache.find(B); i >= 0 {
		xb := c.cache.e[i].x
		xa := c.defCanon(A, c.cache.e[i].canon)
		a.FMov(xa, xb)
		return
	}
	c.cache.drop(A)
	if !c.moveSlotStamped(A, B) {
		c.ldSlot(x5, B)
		a.Store(rgs, slotOff(A), x5)
	}
	_ = pc
}

// literal is R[A] = undefined, null, true or false: its word, in the
// frame.
func (c *Compiler) literal(w bytecode.RInstr, word uint64) {
	a := &c.a
	A := w.A()
	c.cache.drop(A)
	c.const64(x5, word)
	a.Store(rgs, slotOff(A), x5)
}

// layWide32Routine lays wide32Routine's routine at k's label 0.
func (c *Compiler) layWide32Routine(k *coldItem) {
	a := &c.a
	zero, pos := a.NewLabel(), a.NewLabel()
	a.Bind(c.wide32)
	a.FMovFromF(x5, 0)
	a.Ubfx(x2, x5, 52, 11)
	a.SubsImm(x2, x2, 1075, false)
	a.CmpImm(x2, 32, false)
	a.BCond(HS, zero)
	a.ShiftReg(a64.Lsl, x4, x5, x2, true)
	a.CmpImm(x5, 0, true)
	a.BCond(GE, pos)
	a.Neg(x5, x4, false)
	a.Br(lnk)
	a.Bind(pos)
	a.MovRR32(x5, x4)
	a.Br(lnk)
	a.Bind(zero)
	a.MovImm(x5, 0)
	a.Br(lnk)
}

// layLearnRoutine lays learnRoutine's routine of register k.x at k's label 0.
func (c *Compiler) layLearnRoutine(k *coldItem) {
	a := &c.a
	l := c.l
	r, x := k.lab(0), k.x
	a.Bind(r)
	double, have, next := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.LoadU8(x4, x1, 0)
	a.TstImm(x4, uint64(l.LatticeInt32|l.LatticeNumber), false)
	a.BCond(NE, next)
	a.Fcvtz(x5, x, true, false, false)
	a.Scvtf(3, x5, false)
	a.FCmp(x, 3)
	a.BCond(NE, double)
	a.MovImm(x3, uint64(l.LatticeInt32))
	a.Cbnz(x5, have, false)
	a.FMovFromF(x4, x)
	a.CmpImm(x4, 0, true)
	a.BCond(GE, have)
	a.Bind(double)
	a.MovImm(x3, uint64(l.LatticeNumber))
	a.Bind(have)
	a.LoadU8(x4, x1, 0)
	a.Op(a64.Orr, x4, x4, x3, false)
	a.Store8(x1, 0, x4)
	a.Bind(next)
	a.Br(lnk)
}

// layCharCodeWide is charCodeAt's cold paths: a unit of a string that is not flat
// ASCII -- a flattened rope's, of the string it leads to, or a FlatUTF8String's
// (cached Units16 RawArray or fixed-width 3-byte WTF-8) -- at label 0 and out-of-range NaN
// at label 3, with miss, have, and done at labels 1, 2, and 4.
func (c *Compiler) layCharCodeWide(k *coldItem) {
	a := &c.a
	l := c.l
	wide, miss, have, nan, done := k.lab(0), k.lab(1), k.lab(2), k.lab(3), k.lab(4)
	a.Bind(wide)
	if l.KindFlatUTF8 != 0 {
		flat := a.NewLabel()
		a.CmpImm(x2, int64(abi.StrKindThin), false)
		a.BCond(NE, flat)
		a.LoadU32(x2, x3, abi.StrThinTo)
		c.refToPtr(x3, x2, x5)
		a.LoadU8(x2, x3, l.ObjClass)
		a.CmpImm(x2, int64(l.KindFlatASCII), false)
		a.BCond(NE, flat)
		a.AddImm(x2, x3, int64(l.StrS), true)
		a.Op(a64.Add, x2, x2, x1, true)
		a.LoadU8(x1, x2, 0)
		a.B(have)
		a.Bind(flat)
		a.CmpImm(x2, int64(l.KindFlatUTF8), false)
		a.BCond(NE, miss)
		direct := a.NewLabel()
		a.LoadU32(x2, x3, l.StrS) // Units16 Ref
		a.Cbz(x2, direct, false)
		c.refToPtr(x2, x2, x5)
		a.AddImm(x2, x2, int64(l.VAHdrSize), true) // RawArrayHdrSize == 16
		a.AddLsl(x2, x2, x1, 1)
		a.LoadU16(x1, x2, 0)
		a.B(have)
		a.Bind(direct)
		// Fixed-width 3-byte WTF-8: ByteLen == 3 * Length (Length is in x6).
		a.AddLsl(x2, x6, x6, 1) // 3 * Length
		a.LoadU32(x5, x3, l.StrByteLen)
		a.Cmp(x2, x5, true)
		a.BCond(NE, miss)
		a.AddImm(x2, x3, int64(l.StrUTF8Data), true)
		a.AddLsl(x1, x1, x1, 1) // 3 * idx
		a.Op(a64.Add, x2, x2, x1, true)
		a.LoadU8(x1, x2, 0)
		a.AndImm(x1, x1, 15, false)
		a.LoadU8(x5, x2, 1)
		a.AndImm(x5, x5, 63, false)
		a.AddLsl(x1, x5, x1, 6)
		a.LoadU8(x5, x2, 2)
		a.AndImm(x5, x5, 63, false)
		a.AddLsl(x1, x5, x1, 6)
		a.B(have)
	} else {
		a.B(miss)
	}
	a.Bind(nan)
	a.LoadF(0, ctx, l.CtxNaN)
	a.B(done)
}

// layStepEnd is a for-in step's path past the end at k's label 0: the cursor done,
// and on to the loop's exit at k.pc.
func (c *Compiler) layStepEnd(k *coldItem) {
	a := &c.a
	l := c.l
	end, t := k.lab(0), int(k.pc)
	// Past the end: the cursor done, the loop left.
	a.Bind(end)
	a.MovImm(x1, 1)
	a.Store8(x3, l.ItDone, x1)
	a.B(c.pcLabel(t))
}

// layTypeofOdd is jumpTypeof's value of no type typeof names, at k's label 0: an
// uninitialized binding's the handler's (its label 2), any other its label 1.
func (c *Compiler) layTypeofOdd(k *coldItem) {
	a := &c.a
	l := c.l
	odd, other, miss := k.lab(0), k.lab(1), k.lab(2)
	a.Bind(odd)
	c.cmpMem(x5, ctx, l.CtxUninit)
	a.BCond(EQ, miss)
	a.B(other)
}

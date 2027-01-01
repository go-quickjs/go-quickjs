package mir

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// Engine-heap (8-byte NaN-boxed Value, 32-bit compressed Ref, StickyImmix
// barriers) code generation helpers for arm64.

const (
	goArgSize = int32(unsafe.Sizeof(abi.GoArg{}))
	goArgNum  = int32(unsafe.Offsetof(abi.GoArg{}.Num))
	goArgRef  = int32(unsafe.Offsetof(abi.GoArg{}.Ref))
)

// refToPtr turns a 32-bit compressed engine-heap Ref in ref (ignoring any
// upper tag bits) into its 64-bit cage address in dst using the pinned
// a64Cage register in a single ADD (extended register, UXTW #3) instruction.
func (c *a64Compiler) refToPtr(dst, ref arm64.Reg) {
	c.a.AddUxtw(dst, a64Cage, ref, 3)
}

// checkPlain is amd64's: a trap where the word w of x, just stored with no
// barrier, is a reference. It uses a64B, or a64C where w is in that, and the
// flags.
func (c *a64Compiler) checkPlain(x *ssa.Value, w arm64.Reg) {
	if !c.enc.CheckRefs || !c.heapNoRef(x) {
		return
	}
	ok, tmp := c.a.NewLabel(), a64B
	if w == tmp {
		tmp = a64C
	}
	c.a.ShiftImm(arm64.Lsr, tmp, w, 48, true)
	c.a.CmpImm(tmp, int64(c.enc.HeapRefPrefix), true)
	c.a.BCond(arm64.NE, ok)
	c.a.Word(0xD4200000) // BRK
	c.a.Bind(ok)
}

// ptrToRef turns a 64-bit cage address in ptr into its zero-extended 32-bit
// compressed Ref in dst using the pinned a64Cage register.
func (c *a64Compiler) ptrToRef(dst, ptr arm64.Reg) {
	c.a.Op(arm64.Sub, dst, ptr, a64Cage, true)
	c.a.ShiftImm(arm64.Lsr, dst, dst, 3, true)
}

// storeGoArgPtr stores a Go pointer r into ctx.GoArgs[idx].Ref.
func (c *a64Compiler) storeGoArgPtr(idx int32, r arm64.Reg) {
	c.a.Store(a64Ctx, abi.OffGoArgs+idx*goArgSize+goArgRef, r)
}

// storeGoArgHeld stores the object whose Ref is in ref in GoArgs[idx].Num as
// it is, no tag on it, as amd64's storeGoArgAddr stores an address, for the
// same calls of Go.
func (c *a64Compiler) storeGoArgHeld(idx int32, ref arm64.Reg) {
	c.a.Store(a64Ctx, abi.OffGoArgs+idx*goArgSize+goArgNum, ref)
}

// storeGoArgObj stores an engine-heap Object Ref boxed as a TagObject Value
// in GoArgs[idx].Num so it is traced as a GC root.
func (c *a64Compiler) storeGoArgObj(idx int32, objRef, tmp arm64.Reg) {
	c.a.AndImm(tmp, objRef, 0xFFFFFFFF, true)
	c.movImm(arm64.X27, c.enc.TagObject)
	c.a.Op(arm64.Orr, tmp, tmp, arm64.X27, true)
	c.a.Store(a64Ctx, abi.OffGoArgs+idx*goArgSize+goArgNum, tmp)
}

// storeGoArgStr stores an engine-heap String Ref boxed as a TagString Value
// in GoArgs[idx].Num so it is traced as a GC root.
func (c *a64Compiler) storeGoArgStr(idx int32, strRef, tmp arm64.Reg) {
	c.a.AndImm(tmp, strRef, 0xFFFFFFFF, true)
	c.movImm(arm64.X27, c.enc.TagString)
	c.a.Op(arm64.Orr, tmp, tmp, arm64.X27, true)
	c.a.Store(a64Ctx, abi.OffGoArgs+idx*goArgSize+goArgNum, tmp)
}

// loadGoArgObj loads the engine-heap Object Ref from ctx.GoArgs[idx].Num into
// dst.
func (c *a64Compiler) loadGoArgObj(dst arm64.Reg, idx int32) {
	c.a.Load(dst, a64Ctx, abi.OffGoArgs+idx*goArgSize+goArgNum)
	c.a.AndImm(dst, dst, 0xFFFFFFFF, true)
}

// heapTagAsr40 reports whether tag can be checked in two instructions via
// ASR #40 + CMN #neg (valid for 0xFFF9_xx00_0000_0000 heap reference tags
// whose bits 32..39 are always zero and whose negated ASR #40 fits 12 bits).
func heapTagAsr40(tag uint64) (int64, bool) {
	if tag >= 0xFFF9_0000_0000_0000 && uint32(tag>>32)&0xFF == 0 {
		if neg := -(int64(tag) >> 40); neg >= 0 && neg < 1<<12 {
			return neg, true
		}
	}
	return 0, false
}

// heapCmpTag compares val's tag against tag, setting NZCV for EQ/NE.
// For 0xFFF9_xx00_0000_0000 heap reference tags it emits ASR #40 + CMN #neg
// (2 instructions, leaving int64(val)>>40 in tmp); for other tags it compares
// val>>32 against tag>>32 (leaving val>>32 in tmp).
func (c *a64Compiler) heapCmpTag(val, tmp arm64.Reg, tag uint64) {
	if neg, ok := heapTagAsr40(tag); ok {
		c.a.ShiftImm(arm64.Asr, tmp, val, 40, true)
		c.a.AddsImm(arm64.ZR, tmp, neg, true)
		return
	}
	c.a.ShiftImm(arm64.Lsr, tmp, val, 32, true)
	c.a.MovImm(arm64.X27, tag>>32)
	c.a.Cmp(tmp, arm64.X27, true)
}

// heapCmpShiftedTag compares a shifted tag left in tmp by a previous
// heapCmpTag(..., prevTag) against nextTag, falling back to val if the two
// tags do not share the same shift mode.
func (c *a64Compiler) heapCmpShiftedTag(val, shifted arm64.Reg, prevTag, nextTag uint64) {
	_, prevAsr := heapTagAsr40(prevTag)
	neg, nextAsr := heapTagAsr40(nextTag)
	if prevAsr && nextAsr {
		c.a.AddsImm(arm64.ZR, shifted, neg, true)
		return
	}
	if !prevAsr && !nextAsr {
		c.a.MovImm(arm64.X27, nextTag>>32)
		c.a.Cmp(shifted, arm64.X27, true)
		return
	}
	c.heapCmpTag(val, shifted, nextTag)
}

// heapExtractRef verifies val carries the 32-bit tag, leaving the
// zero-extended 32-bit Ref in dst, or jumps to fail: where a record's number
// is 0, too, which no other word's reference is (amd64's objectOf).
func (c *a64Compiler) heapExtractRef(dst, val, tmp arm64.Reg, tag uint64, fail arm64.Label) {
	c.heapCmpTag(val, tmp, tag)
	c.a.BCond(arm64.NE, fail)
	c.a.AndImm(dst, val, 0xFFFFFFFF, true)
	if tag == c.enc.RecordTag {
		c.a.Cbz(dst, fail, true)
	}
}

// heapShapeCmp compares objPtr's shape recordID against shapePtr.recordID,
// jumping to miss if they differ or if the shape has been swept (recordID==0).
func (c *a64Compiler) heapShapeCmp(objPtr arm64.Reg, shapePtr uintptr, tmp1, tmp2 arm64.Reg, miss arm64.Label) {
	c.a.LoadU32(tmp1, objPtr, c.enc.HeaderAux32)
	if id := c.constShapeID(shapePtr); id != 0 {
		c.a.CmpImm(tmp1, int64(id), false)
		c.a.BCond(arm64.NE, miss)
		return
	}
	c.movImm(tmp2, uint64(shapePtr))
	c.a.LoadU32(tmp2, tmp2, c.enc.ShapeRecordID)
	c.a.Cbz(tmp2, miss, false)
	c.a.Cmp(tmp1, tmp2, false)
	c.a.BCond(arm64.NE, miss)
}

// heapShapePtr resolves a uint32 shape recordID in idReg into its *shape Go
// pointer in dst via ctx.ShapeTable, jumping to nilLbl if entry==nil, as the
// table's entries of none, heap.NoLayout's among them, are. idReg is a load's of 32 bits.
func (c *a64Compiler) heapShapePtr(dst, idReg, tmp arm64.Reg, nilLbl arm64.Label) {
	c.a.Load(tmp, a64Ctx, abi.OffShapeTable)
	c.a.AddLsl(tmp, tmp, idReg, 3)
	c.a.Load(dst, tmp, 0)
	c.a.Cbz(dst, nilLbl, true)
}

// heapObjPropsPtr loads the address of slot 0 of objPtr's properties into dst.
// Caller must ensure oh.Vals != 0.
func (c *a64Compiler) heapObjPropsPtr(dst, objPtr arm64.Reg) {
	c.a.LoadU32(dst, objPtr, c.enc.ObjVals)
	c.refToPtr(dst, dst)
}

// heapObjPropsLen loads objPtr's property count into dst (handling both inline
// Valn != 255 and out-of-line PropStore Valn == 255, which has Vals).
func (c *a64Compiler) heapObjPropsLen(dst, objPtr, tmp arm64.Reg) {
	inline := c.a.NewLabel()
	c.a.LoadU8(dst, objPtr, c.enc.ObjValn)
	c.a.CmpImm(dst, 255, false)
	c.a.BCond(arm64.NE, inline)
	c.a.LoadU32(tmp, objPtr, c.enc.ObjVals)
	c.refToPtr(tmp, tmp)
	c.a.LoadU32(dst, tmp, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen)
	c.a.Bind(inline)
}

// heapObjPropsCap loads objPtr's property capacity into dst.
func (c *a64Compiler) heapObjPropsCap(dst, objPtr, tmp arm64.Reg) {
	zero, inline, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.LoadU32(tmp, objPtr, c.enc.ObjVals)
	c.a.Cbz(tmp, zero, false)
	c.a.LoadU8(dst, objPtr, c.enc.ObjValn)
	c.a.CmpImm(dst, 255, false)
	c.a.BCond(arm64.NE, inline)
	c.refToPtr(tmp, tmp)
	c.a.LoadU32(dst, tmp, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap)
	c.a.B(done)
	c.a.Bind(inline)
	c.a.LoadU8(dst, objPtr, c.enc.ObjInlineCap)
	c.a.B(done)
	c.a.Bind(zero)
	c.a.MovRR(dst, arm64.ZR)
	c.a.Bind(done)
}

// holeWord returns the array-hole sentinel word (TagHole).
func (c *a64Compiler) holeWord() uint64 { return c.enc.Hole }

// heapFuncData loads the *funcData pointer of a KindFunction object Ref in
// objRef into dst, or jumps to fail if objRef is not a Function with FuncData.
// Clobbers t and a64A (dst must be neither t nor a64A).
func (c *a64Compiler) heapFuncData(dst, objRef, t arm64.Reg, fail a64Guard) {
	c.refToPtr(dst, objRef)
	c.a.LoadU8(t, dst, c.enc.ObjectClass)
	c.a.CmpImm(t, int64(c.enc.ClassFunction), false)
	fail.jump(arm64.NE)
	c.heapExternOf(dst, dst, t, c.enc.FuncExtern, c.enc.FuncData, fail)
}

// heapExternOf is amd64's: in dst the Go payload of the object at address
// obj, whose ExternSlot's address is at field, of type typ, or fail. dst may
// be obj; it uses t and a64A.
func (c *a64Compiler) heapExternOf(dst, obj, t arm64.Reg, field int32, typ uint64, fail a64Guard) {
	c.a.Load(t, obj, field)
	c.a.CmpImm(t, 0, true)
	fail.jump(arm64.EQ)
	c.a.Load(dst, t, c.enc.ExternSlotData)
	c.movImm(a64A, typ)
	c.a.Cmp(dst, a64A, true)
	fail.jump(arm64.NE)
	c.a.Load(dst, t, c.enc.ExternSlotData+8)
}

// heapExoticData loads the Go payload pointer of an ExoticHeader object Ref in
// objRef into dst (no type check — caller already checked ObjectClass).
func (c *a64Compiler) heapExoticData(dst, objRef arm64.Reg) {
	c.refToPtr(dst, objRef)
	c.a.Load(dst, dst, c.enc.ObjectData)
	c.a.Load(dst, dst, c.enc.ExternSlotData+8)
}

// heapFuncDataUnchecked loads *funcData from a known Function Ref in objRef
// into dst.
func (c *a64Compiler) heapFuncDataUnchecked(dst, objRef arm64.Reg) {
	c.refToPtr(dst, objRef)
	c.a.Load(dst, dst, c.enc.FuncExtern)
	c.a.Load(dst, dst, c.enc.ExternSlotData+8)
}

// heapRememberObj invokes the shared rememberObjRoutine with owner Ref in a64C.
func (c *a64Compiler) heapRememberObj() {
	back := c.a.NewLabel()
	c.heapRememberObjTo(back)
	c.a.Bind(back)
}

// heapRememberObjTo returns from the shared routine straight to back.
func (c *a64Compiler) heapRememberObjTo(back arm64.Label) {
	if !c.rememberObjUsed {
		c.rememberObj, c.rememberObjUsed = c.a.NewLabel(), true
	}
	c.a.Adr(a64B, back)
	c.a.Store(a64Ctx, abi.OffGoSite, a64B)
	c.a.B(c.rememberObj)
}

// heapElemBarrierCall invokes the shared elemBarrierRoutine with store Ref in
// a64A and element index in a64C.
func (c *a64Compiler) heapElemBarrierCall() {
	if !c.elemBarrierUsed {
		c.elemBarrier, c.elemBarrierUsed = c.a.NewLabel(), true
	}
	back := c.a.NewLabel()
	c.a.Adr(a64B, back)
	c.a.Store(a64Ctx, abi.OffGoSite, a64B)
	c.a.B(c.elemBarrier)
	c.a.Bind(back)
}

// rememberObjRoutine saves live allocatable registers, calls ctx.RememberObj
// (non-collecting StickyImmix object barrier), restores registers, and returns
// to ctx.GoSite. Does identical work whether Go's GC marks or not.
func (c *a64Compiler) rememberObjRoutine() {
	c.a.Store(a64Ctx, abi.OffRegs+int32(a64Locals)*8, a64Locals)
	c.a.Store(a64Ctx, abi.OffRegs+int32(a64Stack)*8, a64Stack)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Store(c.lvr(), c.lvo(abi.OffRegs+int32(r)*8), arm64.Reg(r))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.StoreF(c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8), arm64.FReg(r))
	}
	// Preserve scratch FP registers (callers may stash Refs in a64F0..a64F2 across barriers).
	for _, r := range []arm64.FReg{a64F0, a64F1, a64F2} {
		c.a.StoreF(a64Ctx, abi.OffXRegs+int32(r)*8, r)
	}
	back := c.a.NewLabel()
	c.a.Adr(a64B, back)
	c.a.Load(a64Locals, a64Ctx, abi.OffRememberObj)
	c.a.Br(a64Locals)
	c.a.Bind(back)
	c.a.Load(a64Locals, a64Ctx, abi.OffRegs+int32(a64Locals)*8)
	c.a.Load(a64Stack, a64Ctx, abi.OffRegs+int32(a64Stack)*8)
	c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Load(arm64.Reg(r), c.lvr(), c.lvo(abi.OffRegs+int32(r)*8))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.LoadF(arm64.FReg(r), c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8))
	}
	for _, r := range []arm64.FReg{a64F0, a64F1, a64F2} {
		c.a.LoadF(r, a64Ctx, abi.OffXRegs+int32(r)*8)
	}
	c.a.Load(a64A, a64Ctx, abi.OffGoSite)
	c.a.Br(a64A)
}

// elemBarrierRoutine is amd64's: it marks the card of a store the collector
// looks at already, and for another saves live allocatable registers, calls ctx.ElemBarrier
// (non-collecting StickyImmix element/card barrier, store Ref in a64A, idx in
// a64C), restores registers, and returns to ctx.GoSite.
func (c *a64Compiler) elemBarrierRoutine() {
	first := c.a.NewLabel()
	c.refToPtr(a64B, a64A)
	c.a.LoadU8(a64B, a64B, c.enc.HeaderFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.EQ, first)
	c.refToPtr(a64B, a64A)
	c.a.LoadU32(a64A, a64B, c.enc.VAAllocCap)
	c.a.AddUxtw(a64B, a64B, a64A, 3)
	c.a.ShiftImm(arm64.Lsr, a64A, a64C, c.enc.CardShift+3, false)
	c.a.Op(arm64.Add, a64B, a64B, a64A, true)
	c.a.ShiftImm(arm64.Lsr, a64C, a64C, c.enc.CardShift, false)
	c.a.AndImm(a64C, a64C, 7, false)
	c.movImm(a64A, 1)
	c.a.ShiftReg(arm64.Lsl, a64A, a64A, a64C, false)
	c.a.LoadU8(a64C, a64B, c.enc.ValueArrayHdrSize)
	c.a.Op(arm64.Orr, a64C, a64C, a64A, false)
	c.a.Store8(a64B, c.enc.ValueArrayHdrSize, a64C)
	c.a.Load(a64A, a64Ctx, abi.OffGoSite)
	c.a.Br(a64A)
	c.a.Bind(first)
	c.a.Store(a64Ctx, abi.OffRegs+int32(a64Locals)*8, a64Locals)
	c.a.Store(a64Ctx, abi.OffRegs+int32(a64Stack)*8, a64Stack)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Store(c.lvr(), c.lvo(abi.OffRegs+int32(r)*8), arm64.Reg(r))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.StoreF(c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8), arm64.FReg(r))
	}
	// Preserve scratch FP registers (callers may stash Refs in a64F0..a64F2 across barriers).
	for _, r := range []arm64.FReg{a64F0, a64F1, a64F2} {
		c.a.StoreF(a64Ctx, abi.OffXRegs+int32(r)*8, r)
	}
	back := c.a.NewLabel()
	c.a.Adr(a64B, back)
	c.a.Load(a64Locals, a64Ctx, abi.OffElemBarrier)
	c.a.Br(a64Locals)
	c.a.Bind(back)
	c.a.Load(a64Locals, a64Ctx, abi.OffRegs+int32(a64Locals)*8)
	c.a.Load(a64Stack, a64Ctx, abi.OffRegs+int32(a64Stack)*8)
	c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Load(arm64.Reg(r), c.lvr(), c.lvo(abi.OffRegs+int32(r)*8))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.LoadF(arm64.FReg(r), c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8))
	}
	for _, r := range []arm64.FReg{a64F0, a64F1, a64F2} {
		c.a.LoadF(r, a64Ctx, abi.OffXRegs+int32(r)*8)
	}
	c.a.Load(a64A, a64Ctx, abi.OffGoSite)
	c.a.Br(a64A)
}

// heapObjBarrier runs the StickyImmix object barrier after storing valReg into
// ownerRef (an engine-heap object Ref). Clobbers a64A, a64B, a64C.
func (c *a64Compiler) heapObjBarrier(ownerRef, valReg arm64.Reg) {
	done := c.a.NewLabel()
	c.a.ShiftImm(arm64.Lsr, a64B, valReg, 48, true)
	c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
	c.a.BCond(arm64.NE, done)
	if ownerRef != a64C {
		c.a.MovRR(a64C, ownerRef)
	}
	c.refToPtr(a64A, a64C)
	c.a.LoadU8(a64B, a64A, c.enc.HeaderFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, done)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapLayoutBarrier is amd64's, of the object whose address is in a64A, which
// it keeps where keep, in a64F2. It uses X27, and the scratch
// registers where the barrier runs.
func (c *a64Compiler) heapLayoutBarrier(keep bool) {
	done := c.a.NewLabel()
	c.a.LoadU8(arm64.X27, a64A, c.enc.HeaderFlags)
	c.a.TstImm(arm64.X27, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, done)
	if keep {
		c.a.FMovToF(a64F2, a64A)
	}
	c.ptrToRef(a64C, a64A)
	c.heapRememberObj()
	if keep {
		c.a.FMovFromF(a64A, a64F2)
	}
	c.a.Bind(done)
}

// checkTold is amd64's, of the object whose address is in a64A. It uses X27.
func (c *a64Compiler) checkTold() {
	if !c.enc.CheckRefs {
		return
	}
	ok := c.a.NewLabel()
	c.a.LoadU8(arm64.X27, a64A, c.enc.HeaderFlags)
	c.a.TstImm(arm64.X27, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, ok)
	c.a.Word(0xD4200000) // BRK
	c.a.Bind(ok)
}

// heapPropBarrierNoTag runs the StickyImmix property barrier after storing a
// value already known to carry HeapRefPrefix into property slot slotIdx (or
// idxReg if slotIdx < 0, one of a64C and the registers this leaves) of
// ownerRef. Clobbers a64A, a64B, a64C, a64D.
func (c *a64Compiler) heapPropBarrierNoTag(ownerRef arm64.Reg, slotIdx int32, idxReg arm64.Reg) {
	done, objCheck := c.a.NewLabel(), c.a.NewLabel()
	if ownerRef != a64D {
		c.a.MovRR(a64D, ownerRef)
	}
	c.refToPtr(a64A, a64D)
	c.a.LoadU8(a64B, a64A, c.enc.ObjValn)
	c.a.CmpImm(a64B, 255, false)
	c.a.BCond(arm64.NE, objCheck)
	c.a.LoadU32(a64B, a64A, c.enc.ObjVals)
	c.a.Cbz(a64B, objCheck, false)
	// Out-of-line PropStore: storeRef = oh.Vals - ValueArrayHdrSize/8.
	c.a.AddImm(a64B, a64B, -int64(c.enc.ValueArrayHdrSize/8), true)
	// Its flags go through X27: every caller has idxReg in a64C.
	c.refToPtr(arm64.X27, a64B)
	c.a.LoadU8(arm64.X27, arm64.X27, c.enc.HeaderFlags)
	c.a.TstImm(arm64.X27, uint64(c.enc.FlagCarded), false)
	c.a.BCond(arm64.EQ, objCheck)
	// Carded PropStore: skip only if ColorYoung (ColorMask == 0).
	c.a.TstImm(arm64.X27, 3, false)
	c.a.BCond(arm64.EQ, done)
	c.a.MovRR(a64A, a64B)
	if slotIdx >= 0 {
		c.movImm(a64C, uint64(slotIdx))
	} else if idxReg != a64C {
		c.a.MovRR(a64C, idxReg)
	}
	c.heapElemBarrierCall()
	c.a.B(done)
	c.a.Bind(objCheck)
	c.a.LoadU8(a64B, a64A, c.enc.HeaderFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, done)
	c.a.MovRR(a64C, a64D)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapPropBarrier runs the StickyImmix property barrier after storing valReg
// into property slot slotIdx (or idxReg if slotIdx < 0) of ownerRef. Matches
// heap.Heap.ObjPropBarrier (carded PropStore -> ElementBarrier; inline or
// uncarded PropStore -> RememberOwner). Clobbers a64A, a64B, a64C, a64D.
func (c *a64Compiler) heapPropBarrier(ownerRef, valReg arm64.Reg, slotIdx int32, idxReg arm64.Reg) {
	done := c.a.NewLabel()
	c.a.ShiftImm(arm64.Lsr, a64B, valReg, 48, true)
	c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
	c.a.BCond(arm64.NE, done)
	c.heapPropBarrierNoTag(ownerRef, slotIdx, idxReg)
	c.a.Bind(done)
}

// heapElemBarrierNoTag runs the StickyImmix element barrier after storing a
// value already known to carry HeapRefPrefix into slot idxReg of storeRef.
// Clobbers a64A, a64B, a64C.
func (c *a64Compiler) heapElemBarrierNoTag(storeRef, idxReg arm64.Reg) {
	done, uncarded := c.a.NewLabel(), c.a.NewLabel()
	if storeRef != a64A {
		c.a.MovRR(a64A, storeRef)
	}
	if idxReg != a64C {
		c.a.MovRR(a64C, idxReg)
	}
	c.refToPtr(a64B, a64A)
	c.a.LoadU8(a64B, a64B, c.enc.HeaderFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagCarded), false)
	c.a.BCond(arm64.EQ, uncarded)
	// Carded: skip only if young (ColorMask == 0).
	c.a.TstImm(a64B, 3, false)
	c.a.BCond(arm64.EQ, done)
	c.heapElemBarrierCall()
	c.a.B(done)
	c.a.Bind(uncarded)
	c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, done)
	c.a.MovRR(a64C, a64A)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapElemBarrier runs the StickyImmix element barrier after storing valReg
// into slot idxReg of ValueArray storeRef. Matches heap.Heap.ElementBarrier:
// checks FlagCarded BEFORE FlagLogged so a second write to another card of an
// old carded store always marks its card. Clobbers a64A, a64B, a64C.
func (c *a64Compiler) heapElemBarrier(storeRef, idxReg, valReg arm64.Reg) {
	done := c.a.NewLabel()
	c.a.ShiftImm(arm64.Lsr, a64B, valReg, 48, true)
	c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
	c.a.BCond(arm64.NE, done)
	c.heapElemBarrierNoTag(storeRef, idxReg)
	c.a.Bind(done)
}

// heapElemRangeBarrierConst runs the StickyImmix range element barrier for a
// bulk write to slots [0, n) of ValueArray storeRef. Matches
// heap.Heap.StoreElemRange. Clobbers a64A, a64B, a64C, and (when carded and
// n > CardSlots) a64F0.
func (c *a64Compiler) heapElemRangeBarrierConst(storeRef arm64.Reg, n int) {
	if n <= 0 {
		return
	}
	if storeRef != a64A {
		c.a.MovRR(a64A, storeRef)
	}
	done, uncarded := c.a.NewLabel(), c.a.NewLabel()
	c.refToPtr(a64B, a64A)
	c.a.LoadU8(a64B, a64B, c.enc.HeaderFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagCarded), false)
	c.a.BCond(arm64.EQ, uncarded)
	// Carded: skip only if young (ColorMask == 0).
	c.a.TstImm(a64B, 3, false)
	c.a.BCond(arm64.EQ, done)
	cardSlots := 1 << c.enc.CardShift
	if n <= cardSlots {
		c.a.MovRR(a64C, arm64.ZR)
		c.heapElemBarrierCall()
	} else {
		c.a.FMovToF(a64F0, a64A)
		for i := 0; i < n; i += cardSlots {
			if i > 0 {
				c.a.FMovFromF(a64A, a64F0)
			}
			c.movImm(a64C, uint64(i))
			c.heapElemBarrierCall()
		}
	}
	c.a.B(done)
	c.a.Bind(uncarded)
	c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, done)
	c.a.MovRR(a64C, a64A)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapElemRangeBarrier runs the StickyImmix range element barrier for a bulk
// write to slots [start, end) (end > start) of ValueArray storeRef, reading
// start from a64Ctx+startOff (or 0 if startOff < 0) and end from a64Ctx+endOff
// only on the rare old-carded path. Clobbers a64A, a64B, a64C, and (on the
// old-carded path) a64F0..a64F2.
func (c *a64Compiler) heapElemRangeBarrier(storeRef arm64.Reg, startOff, endOff int32) {
	if storeRef != a64A {
		c.a.MovRR(a64A, storeRef)
	}
	done, carded, remember := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.refToPtr(a64B, a64A)
	c.a.LoadU8(a64B, a64B, c.enc.HeaderFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagCarded), false)
	c.a.BCond(arm64.NE, carded)
	c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.EQ, remember)
	c.a.Bind(done)
	c.addColdFunc(func() {
		c.a.Bind(carded)
		// Carded: skip only if young (ColorMask == 0).
		c.a.TstImm(a64B, 3, false)
		c.a.BCond(arm64.EQ, done)
		cardSlots := int64(1) << c.enc.CardShift
		c.a.FMovToF(a64F0, a64A)
		if startOff < 0 {
			c.a.MovRR(a64C, arm64.ZR)
		} else {
			c.a.Load(a64C, a64Ctx, startOff)
			c.a.AndImm(a64C, a64C, ^uint64(cardSlots-1), true)
		}
		c.a.Load(a64B, a64Ctx, endOff)
		c.a.FMovToF(a64F2, a64B)
		cardLoop := c.a.NewLabel()
		c.a.Bind(cardLoop)
		c.a.FMovToF(a64F1, a64C)
		c.heapElemBarrierCall()
		c.a.FMovFromF(a64C, a64F1)
		c.a.AddImm(a64C, a64C, cardSlots, true)
		c.a.FMovFromF(a64B, a64F2)
		c.a.Cmp(a64C, a64B, true)
		c.a.BCond(arm64.HS, done)
		c.a.FMovFromF(a64A, a64F0)
		c.a.B(cardLoop)
		c.a.Bind(remember)
		c.a.MovRR(a64C, a64A)
		c.heapRememberObj()
		c.a.B(done)
	})
}

// heapBigUnbox unboxes a tagged EngineHeap BigInt in int64 range into v:
// fast path for 50-bit signed ShortBigInt, cold path for 1-limb HeapBigInt
// in [-2^63, 2^63-1].
func (c *a64Compiler) heapBigUnbox(v *ssa.Value, guard a64Guard) {
	x := v.Args[0]
	heapLbl, done := c.a.NewLabel(), c.a.NewLabel()
	w := c.gpr(x, a64A)
	c.movImm(a64B, c.enc.ShortBigBase)
	c.a.Cmp(w, a64B, true)
	c.a.BCond(arm64.LO, heapLbl)
	// 50-bit signed two's complement: sign-extend bit 49.
	c.a.ShiftImm(arm64.Lsl, a64A, w, 14, true)
	c.a.ShiftImm(arm64.Asr, a64A, a64A, 14, true)
	c.a.Bind(done)
	c.setG(v, a64A)
	c.addColdFunc(func() {
		c.a.Bind(heapLbl)
		w := c.gpr(x, a64A)
		c.heapCmpTag(w, a64B, c.enc.TagHeapBigInt)
		guard.jump(arm64.NE)
		c.refToPtr(a64B, w)
		// Must have exactly 1 limb to fit in int64.
		c.a.LoadU32(a64C, a64B, c.enc.HeaderAux32)
		c.a.CmpImm(a64C, 1, false)
		guard.jump(arm64.NE)
		c.a.Load(a64A, a64B, c.enc.BigDigits)
		c.a.LoadU16(a64C, a64B, c.enc.HeaderAux16)
		neg := c.a.NewLabel()
		c.a.TstImm(a64C, 1, false)
		c.a.BCond(arm64.NE, neg)
		// Positive: magnitude must be <= MaxInt64 (top bit clear).
		c.a.CmpImm(a64A, 0, true)
		guard.jump(arm64.MI)
		c.a.B(done)
		c.a.Bind(neg)
		// Negative: magnitude must be <= 2^63 (so -mag fits in int64).
		c.movImm(a64C, 1<<63)
		c.a.Cmp(a64A, a64C, true)
		guard.jump(arm64.HI)
		c.a.Neg(a64A, a64A, true)
		c.a.B(done)
	})
}

// heapBigUnboxU64 unboxes a tagged EngineHeap BigInt in [0, 2^64-1] into v.
func (c *a64Compiler) heapBigUnboxU64(v *ssa.Value, guard a64Guard) {
	x := v.Args[0]
	heapLbl, done := c.a.NewLabel(), c.a.NewLabel()
	w := c.gpr(x, a64A)
	c.movImm(a64B, c.enc.ShortBigBase)
	c.a.Cmp(w, a64B, true)
	c.a.BCond(arm64.LO, heapLbl)
	c.a.ShiftImm(arm64.Lsl, a64A, w, 14, true)
	c.a.ShiftImm(arm64.Asr, a64A, a64A, 14, true)
	c.a.CmpImm(a64A, 0, true)
	guard.jump(arm64.MI)
	c.a.Bind(done)
	c.setG(v, a64A)
	c.addColdFunc(func() {
		c.a.Bind(heapLbl)
		w := c.gpr(x, a64A)
		c.heapCmpTag(w, a64B, c.enc.TagHeapBigInt)
		guard.jump(arm64.NE)
		c.refToPtr(a64B, w)
		c.a.LoadU16(a64C, a64B, c.enc.HeaderAux16)
		c.a.TstImm(a64C, 1, false)
		guard.jump(arm64.NE)
		c.a.LoadU32(a64C, a64B, c.enc.HeaderAux32)
		c.a.CmpImm(a64C, 1, false)
		guard.jump(arm64.NE)
		c.a.Load(a64A, a64B, c.enc.BigDigits)
		c.a.B(done)
	})
}

// heapBigLow extracts the low 64 bits of any EngineHeap BigInt's two's
// complement into v, guarding that x is a BigInt.
func (c *a64Compiler) heapBigLow(v *ssa.Value, guard a64Guard) {
	x := v.Args[0]
	heapLbl, done := c.a.NewLabel(), c.a.NewLabel()
	w := c.gpr(x, a64A)
	c.movImm(a64B, c.enc.ShortBigBase)
	c.a.Cmp(w, a64B, true)
	c.a.BCond(arm64.LO, heapLbl)
	c.a.ShiftImm(arm64.Lsl, a64A, w, 14, true)
	c.a.ShiftImm(arm64.Asr, a64A, a64A, 14, true)
	c.a.Bind(done)
	c.setG(v, a64A)
	c.addColdFunc(func() {
		c.a.Bind(heapLbl)
		w := c.gpr(x, a64A)
		c.heapCmpTag(w, a64B, c.enc.TagHeapBigInt)
		guard.jump(arm64.NE)
		c.refToPtr(a64B, w)
		c.a.Load(a64A, a64B, c.enc.BigDigits)
		c.a.LoadU16(a64C, a64B, c.enc.HeaderAux16)
		c.a.TstImm(a64C, 1, false)
		c.a.BCond(arm64.EQ, done)
		c.a.Neg(a64A, a64A, true)
		c.a.B(done)
	})
}

// heapBigBox boxes an unboxed Int64 or Uint64 BigInt into its EngineHeap Value,
// writing it to keep cell v.Index and setting v's register. Fits 50-bit signed
// values inline with zero allocation; overflows into a 1-limb HeapBigInt,
// made out of line at the heap's bump cursor (heapBigMake), or by Go
// (GoBigBox) where the block has no room.
func (c *a64Compiler) heapBigBox(v *ssa.Value) {
	c.heapBigBoxAt(v, false, true)
}

// heapBigBoxAt is heapBigBox; when inline is true, emits the overflow slow path
// inline (used by bigRebox during exits laid out after cold code). When setLoc
// is true, stores the boxed value into v's allocated location.
func (c *a64Compiler) heapBigBoxAt(v *ssa.Value, inline, setLoc bool) {
	x := v.Args[0]
	at := c.keepDisp(v.Index)
	slow, done := c.a.NewLabel(), c.a.NewLabel()
	r := c.gpr(x, a64A)
	if x.Type == ssa.Uint64 {
		c.a.ShiftImm(arm64.Lsr, a64B, r, 49, true)
		c.a.Cbnz(a64B, slow, true)
		c.movImm(a64B, c.enc.ShortBigBase)
		c.a.Op(arm64.Orr, a64A, r, a64B, true)
	} else {
		c.a.ShiftImm(arm64.Lsl, a64B, r, 14, true)
		c.a.ShiftImm(arm64.Asr, a64B, a64B, 14, true)
		c.a.Cmp(a64B, r, true)
		c.a.BCond(arm64.NE, slow)
		c.a.ShiftImm(arm64.Lsl, a64A, r, 14, true)
		c.a.ShiftImm(arm64.Lsr, a64A, a64A, 14, true)
		c.movImm(a64B, c.enc.ShortBigBase)
		c.a.Op(arm64.Orr, a64A, a64A, a64B, true)
	}
	c.a.Store(c.kvr(), at, a64A)
	emitSlow := func() {
		c.a.Bind(slow)
		if c.enc.HeapBigHead != 0 {
			full := c.a.NewLabel()
			c.heapBigMake(x, full)
			c.a.Store(c.kvr(), at, a64A)
			c.a.B(done)
			c.a.Bind(full)
		}
		c.a.Store(a64Ctx, abi.OffGoArgs+goArgNum, c.gpr(x, a64A))
		op := uint64(ssa.GoBigBox)
		if x.Type == ssa.Uint64 {
			op |= 1 << abi.GoOpIndexShift
		}
		c.goSavingKeep(op, v.Index, nil)
		c.a.Load(a64A, c.kvr(), at)
		if !inline {
			c.a.B(done)
		}
	}
	if inline {
		c.a.B(done)
		emitSlow()
		c.a.Bind(done)
	} else {
		c.a.Bind(done)
		c.addColdFunc(emitSlow)
	}
	if setLoc {
		c.setG(v, a64A)
	}
}

// heapBigMake makes a BigInt of one digit on the engine heap, as amd64's,
// its Value in a64A, or goes to full, nothing written.
func (c *a64Compiler) heapBigMake(x *ssa.Value, full arm64.Label) {
	c.a.Load(a64A, a64Ctx, abi.OffAllocCursor)
	c.a.Load(a64C, a64A, 0)
	c.a.AddImm(a64B, a64C, int64(c.enc.HeapBigSize), true)
	c.a.Load(a64A, a64Ctx, abi.OffAllocLimit)
	c.a.Load(a64A, a64A, 0)
	c.a.Cmp(a64B, a64A, true)
	c.a.BCond(arm64.HI, full)
	c.a.Load(a64A, a64Ctx, abi.OffAllocCursor)
	c.a.Store(a64A, 0, a64B)
	if w := c.gpr(x, a64A); w != a64A {
		c.a.MovRR(a64A, w)
	}
	if x.Type != ssa.Uint64 {
		c.a.ShiftImm(arm64.Asr, a64B, a64A, 63, true)
		c.a.Op(arm64.Eor, a64A, a64A, a64B, true)
		c.a.Op(arm64.Sub, a64A, a64A, a64B, true)
	}
	c.a.Store(a64C, c.enc.BigDigits, a64A)
	c.a.Store(a64C, 8, arm64.ZR)
	c.movImm(a64A, numberConst(c.enc.HeapBigHead))
	if x.Type != ssa.Uint64 {
		c.a.AndImm(a64B, a64B, 1<<16, true)
		c.a.Op(arm64.Orr, a64A, a64A, a64B, true)
	}
	c.a.Store(a64C, 0, a64A)
	c.ptrToRef(a64C, a64C)
	c.movImm(a64A, c.enc.TagHeapBigInt)
	c.a.Op(arm64.Orr, a64A, a64A, a64C, true)
}

// heapAddAlong adds the property a write's cache adds (ssa.PropertyAdd)
// along its shapes' transition, as the VM's appendTransition does, when the
// object may take it: of the shape it is added to, extensible, its
// prototypes those the cache found nothing on that intercepts the write,
// room in its table. It goes to other where the object is of another shape
// and to miss where another check fails, having written nothing. An object
// that may take it but for the room Go gives room and adds it to where the
// write may call Go so (ssa.Value's RoomCall, addRoom), which leaves at the
// write's exit where Go does not. The object's address and its layout's
// number are in A and B where it goes to other, if the compile knows the
// number of the layout it compares with (constShapeID), and loaded says they
// are there already: a site's additions, tried in turn, load them once.
func (c *a64Compiler) heapAddAlong(v *ssa.Value, add *ssa.PropertyAdd, loaded bool, other, miss arm64.Label) {
	x := v.Args[1]
	if !loaded {
		c.refToPtr(a64A, c.gpr(v.Args[0], a64D))
	}
	after := c.useFlags[v.ID]&afterAddition != 0
	if !after {
		if id := c.constShapeID(add.From); id != 0 {
			if !loaded {
				c.a.LoadU32(a64B, a64A, c.enc.HeaderAux32)
			}
			c.a.CmpImm(a64B, int64(id), false)
			c.a.BCond(arm64.NE, other)
		} else {
			c.heapShapeCmp(a64A, add.From, a64B, a64C, other)
		}
		c.a.LoadU8(a64B, a64A, c.enc.ObjectFlags)
		c.a.TstImm(a64B, uint64(c.enc.FlagExtensible), false)
		c.a.BCond(arm64.EQ, miss)
	}
	if !add.Define {
		var chainBuf [8]ssa.Holder
		if chain := add.ChainInto(chainBuf[:0]); len(chain) == 0 || !c.chainDep(chain[0]) {
			for _, h := range chain {
				c.movImm(a64B, uint64(h.Object))
				c.refToPtr(a64B, a64B)
				c.heapShapeCmp(a64B, h.Shape, a64C, a64A, miss)
			}
			// Reload object pointer into a64A (clobbered by chain check).
			c.refToPtr(a64A, c.gpr(v.Args[0], a64D))
		}
	}
	// Verify target shape has a live recordID before mutating the object.
	nextID := c.constShapeID(add.Next)
	if nextID == 0 {
		c.movImm(a64C, uint64(add.Next))
		c.a.LoadU32(a64C, a64C, c.enc.ShapeRecordID)
		c.a.Cbz(a64C, miss, false)
	}
	roomCall := v.RoomCall() && v.RoomAdd(add) && c.enc.CallGo != 0
	var full, done arm64.Label
	if roomCall {
		full, done = c.a.NewLabel(), c.a.NewLabel()
		c.addCold(a64Cold{kind: a64ColdAddRoom, l0: full, l1: done, l2: c.stubLabel(v.State, exitKind(v.Aux)), v: v, add: add})
	} else {
		full = miss
	}
	noRef, told := c.plainStore(x), after || c.isTold(v.Args[0])
	inside := c.insideAdd(add) && add.Slot < 255
	if inside {
		// Every object of add.From holds its properties inline (never out-of-line
		// PropStore): check InlineCap >= add.Slot (which also guarantees Vals != 0).
		c.a.LoadU8(a64B, a64A, c.enc.ObjInlineCap)
		c.a.CmpImm(a64B, int64(add.Slot), false)
		c.a.BCond(arm64.LO, full)
		c.movImm(arm64.X27, uint64(add.Slot))
		c.a.Store8(a64A, c.enc.ObjValn, arm64.X27)
		if nextID != 0 {
			c.movImm(a64C, uint64(nextID))
		}
		c.a.Store32(a64A, c.enc.HeaderAux32, a64C)
		var w arm64.Reg
		if remat(x) && !c.held(x, v) {
			c.materialize(x, a64C)
			w = a64C
		} else {
			w = c.gpr(x, a64C)
		}
		disp := c.enc.ObjectRoom + (add.Slot-1)*c.enc.ValueSize
		if disp >= 0 && disp <= 32760 && disp%8 == 0 {
			c.a.Store(a64A, disp, w)
		} else {
			c.a.AddImm(a64B, a64A, int64(disp), true)
			c.a.Store(a64B, 0, w)
		}
		if noRef {
			c.checkPlain(x, w)
		}
		if told {
			c.checkTold()
		} else {
			c.heapLayoutBarrier(false) // the value's too
		}
	} else {
		// Must have an existing backing buffer (Vals != 0); otherwise no room.
		c.a.LoadU32(a64B, a64A, c.enc.ObjVals)
		c.a.Cbz(a64B, full, false)
		// Check inline (Valn != 255) vs out-of-line PropStore (Valn == 255).
		ool, haveSlot := c.a.NewLabel(), c.a.NewLabel()
		c.a.LoadU8(a64B, a64A, c.enc.ObjValn)
		c.a.CmpImm(a64B, 255, false)
		c.a.BCond(arm64.EQ, ool)
		// Inline: Valn < InlineCap (and Valn < 254 so Valn+1 != 255).
		c.a.LoadU8(arm64.X27, a64A, c.enc.ObjInlineCap)
		c.a.Cmp(a64B, arm64.X27, false)
		c.a.BCond(arm64.HS, full)
		c.a.AddImm(arm64.X27, a64B, 1, false)
		c.a.Store8(a64A, c.enc.ObjValn, arm64.X27)
		c.a.B(haveSlot)
		c.a.Bind(ool)
		c.heapObjPropsPtr(a64D, a64A)
		c.a.LoadU32(arm64.X27, a64D, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap)
		c.a.LoadU32(a64B, a64D, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen)
		c.a.Cmp(a64B, arm64.X27, false)
		c.a.BCond(arm64.HS, full)
		c.a.AddImm(arm64.X27, a64B, 1, false)
		c.a.Store32(a64D, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, arm64.X27)
		c.a.Bind(haveSlot)
		// Commit new shape recordID and store the new property value.
		if nextID != 0 {
			c.movImm(a64C, uint64(nextID))
		}
		c.a.Store32(a64A, c.enc.HeaderAux32, a64C)
		if !noRef || !told {
			c.a.FMovToF(a64F1, a64B) // keep oldLen (slot index) in F1 for barrier
		}
		if told {
			c.checkTold()
		} else {
			logged := c.a.NewLabel()
			c.a.LoadU8(arm64.X27, a64A, c.enc.HeaderFlags)
			c.a.TstImm(arm64.X27, uint64(c.enc.FlagLogged), false)
			c.a.BCond(arm64.NE, logged)
			c.heapLayoutBarrier(true)
			c.a.FMovFromF(a64B, a64F1)
			c.a.Bind(logged)
		}
		c.heapObjPropsPtr(a64C, a64A)
		c.a.AddLsl(a64A, a64C, a64B, 3)
		var w arm64.Reg
		if remat(x) && !c.held(x, v) {
			c.materialize(x, a64C)
			w = a64C
		} else {
			w = c.gpr(x, a64C)
		}
		c.a.Store(a64A, 0, w)
		if noRef {
			c.checkPlain(x, w)
		} else {
			barDone := c.a.NewLabel()
			c.a.ShiftImm(arm64.Lsr, a64B, w, 48, true)
			c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
			c.a.BCond(arm64.NE, barDone)
			c.a.FMovFromF(a64C, a64F1)
			c.heapPropBarrierNoTag(c.gpr(v.Args[0], a64D), -1, a64C)
			c.a.Bind(barDone)
		}
	}
	if roomCall {
		c.a.Bind(done)
	}
}

// addRoom is amd64's: the cold path of heapAddAlong where the object has no
// room left for the addition, calling Go (ssa.GoAddProp) or leaving at stub.
func (c *a64Compiler) addRoom(v *ssa.Value, add *ssa.PropertyAdd, stub arm64.Label) {
	recv := v.Args[0]
	if recv.Op == ssa.OpObjectOf {
		recv = recv.Args[0]
	}
	st, written := c.goState(uint64(ssa.GoAddProp)|uint64(v.NameKey())<<abi.GoOpIndexShift, 0, v, []*ssa.Value{recv, v.Args[1], v.Args[1]})
	st.Args[2], written[2] = abi.GoCallArg{Kind: abi.GoArgConst, Word: uint64(add.Next)}, false
	if recv.Type == ssa.Ptr {
		st.Args[0], written[0] = abi.GoCallArg{}, true
	}
	if written[1] {
		x := v.Args[1]
		var w arm64.Reg
		if remat(x) && !c.held(x, v) {
			c.materialize(x, a64A)
			w = a64A
		} else {
			w = c.gpr(x, a64A)
		}
		c.a.Store(a64Ctx, abi.OffGoArgs+goArgSize+goArgNum, w)
	}
	if written[0] {
		c.storeGoArgHeld(0, c.gpr(v.Args[0], a64C))
	}
	c.goCalling(st, &stub)
}

// heapPropStore stores a single 8-byte Value into a property, global binding,
// or upvalue cell under EngineHeap and runs the StickyImmix write barrier.
func (c *a64Compiler) heapPropStore(v *ssa.Value, guard a64Guard) {
	var miss arm64.Label
	if v.Type == ssa.Bool {
		miss = c.a.NewLabel()
		if o := v.Args[0]; o.Op == ssa.OpObjectOf && o.Index == ssa.ObjectOfTry {
			c.a.Cbz(c.gpr(o, a64B), miss, true)
		}
	}
	x := v.Args[1]
	if add := v.Add(); add != nil && onlyAddition(v) {
		// A miss has no existing slot to try. Fall through on success.
		fail := miss
		if v.Type != ssa.Bool {
			fail = c.stubLabel(v.State, exitKind(v.Aux))
		}
		c.heapAddAlong(v, add, false, fail, fail)
		if v.Type == ssa.Bool {
			c.propStored(v, miss)
		}
		return
	}
	hasAdd := v.Add() != nil || len(v.Adds()) != 0
	added := c.a.NewLabel()
	if hasAdd {
		// A property the cache adds, along the transition of the object's
		// shape among those the site met, or else one the object has.
		end, loaded := c.a.NewLabel(), false
		for i := range 1 + len(v.Adds()) {
			add := additionAt(v, i)
			if add == nil {
				continue
			}
			next := c.a.NewLabel()
			again := additionAgain(v, i)
			miss := end
			if again {
				miss = next
			}
			c.heapAddAlong(v, add, loaded, next, miss)
			c.a.B(added)
			c.a.Bind(next)
			loaded = !again && c.constShapeID(add.From) != 0
		}
		c.a.Bind(end)
		if definesOnly(v) {
			// A literal's field: added so, or by Go -- on the branch its
			// result controls, where it has one.
			if v.Type == ssa.Bool {
				c.a.B(miss)
				c.a.Bind(added)
				c.propStored(v, miss)
				return
			}
			c.a.B(c.stubLabel(v.State, exitKind(v.Aux)))
			c.a.Bind(added)
			return
		}
	}
	loadVal := func() arm64.Reg {
		if remat(x) && !c.held(x, v) {
			c.materialize(x, a64C)
			return a64C
		}
		return c.gpr(x, a64C)
	}
	noRef := c.plainStore(x)
	switch {
	case v.Upvalue:
		r := c.gpr(v.Args[0], a64A)
		w := loadVal()
		c.a.Store(r, 0, w)
		if noRef {
			c.checkPlain(x, w)
		} else {
			if r != a64A {
				c.a.MovRR(a64A, r)
			}
			// If writing a heap Ref to a closed upvalue cell (slot outside heapStack),
			// run the StickyImmix object barrier on the enclosing CellHeader.
			done, barrier := c.a.NewLabel(), c.a.NewLabel()
			c.a.ShiftImm(arm64.Lsr, a64B, w, 48, true)
			c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
			c.a.BCond(arm64.NE, done)
			c.a.Load(a64B, a64Ctx, abi.OffStackBase)
			c.a.Cmp(a64A, a64B, true)
			c.a.BCond(arm64.LO, barrier)
			c.a.Load(a64D, a64Ctx, abi.OffStackEnd)
			c.a.AddLsl(a64B, a64B, a64D, 3)
			c.a.Cmp(a64A, a64B, true)
			c.a.BCond(arm64.LO, done)
			c.a.Bind(barrier)
			c.a.AddImm(a64A, a64A, -int64(c.enc.CellValue), true)
			c.a.LoadU8(a64B, a64A, c.enc.HeaderFlags)
			c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
			c.a.BCond(arm64.NE, done)
			c.ptrToRef(a64C, a64A)
			c.heapRememberObj()
			c.a.Bind(done)
		}
	case v.Global:
		// Through the register the cell's address is in, which its loads go
		// through too: a processor that hands a load the word of a store just
		// before it knows the two by their register and displacement.
		r := c.gpr(v.Args[0], a64A)
		cell := v.Args[0]
		if cell.Op == ssa.OpGlobalCell && cell.Epoch != 0 {
			// Writable, as amd64's says.
			w := loadVal()
			c.a.Store(r, 0, w)
			if noRef {
				c.checkPlain(x, w)
			} else {
				c.movImm(a64D, cell.Const.Bits)
				c.heapPropBarrier(a64D, w, int32(cell.Index), arm64.ZR)
			}
			break
		}
		switch cell.Op {
		case ssa.OpGlobalCell:
			c.a.Load(a64D, a64Ctx, abi.OffGlobal)
		case ssa.OpLexCell:
			c.a.Load(a64D, a64Ctx, abi.OffGlobalLex)
		case ssa.OpBindingCell:
			c.movImm(a64D, cell.Const.Bits)
		default:
			panic("mir: a global binding's write of no binding's cell")
		}
		c.refToPtr(a64B, a64D)
		c.a.LoadU32(a64B, a64B, c.enc.HeaderAux32)
		noSh := c.a.NewLabel()
		c.heapShapePtr(a64B, a64B, a64C, noSh)
		c.a.Load(a64B, a64B, c.enc.ShapeKeys)
		c.a.LoadU8(a64B, a64B, int32(cell.Index)*c.enc.KeySize+c.enc.PropertyFlags)
		c.movImm(a64C, uint64(c.enc.PropNotWritable))
		c.a.Op(arm64.And, a64B, a64B, a64C, false)
		c.a.CmpImm(a64B, int64(c.enc.PropWritable), false)
		guard.jump(arm64.NE)
		w := loadVal()
		c.a.Store(r, 0, w)
		if noRef {
			c.checkPlain(x, w)
		} else {
			c.heapPropBarrier(a64D, w, int32(cell.Index), arm64.ZR)
		}
		done := c.a.NewLabel()
		c.a.B(done)
		c.a.Bind(noSh)
		c.a.Cmp(a64B, a64B, true)
		guard.jump(arm64.EQ)
		c.a.Bind(done)
	default:
		mono := fixedPropertyWrite(v)
		inside := mono && c.insideDep(uintptr(v.Const.Bits))
		var base arm64.Reg
		var disp int32
		if v.Type == ssa.Bool {
			base, disp = c.property(v, a64GuardLabel(c, miss))
		} else {
			base, disp = c.property(v, guard)
		}
		storeAt := func(w arm64.Reg) {
			if disp == 0 || (disp > 0 && disp <= 32760 && disp%8 == 0) {
				c.a.Store(base, disp, w)
				return
			}
			c.a.AddImm(a64B, base, int64(disp), true)
			c.a.Store(a64B, 0, w)
		}
		// Store the integer's double straight from the FP register.
		if noRef && !c.enc.CheckRefs && c.isLazy(x) && disp >= 0 && disp <= 32760 && disp%8 == 0 {
			if n := i32Boxed(x); n != nil {
				c.a.Scvtf(a64F1, c.gpr(n, a64C), false)
				c.a.StoreF(base, disp, a64F1)
				break
			}
		}
		w := loadVal()
		if noRef {
			storeAt(w)
			c.checkPlain(x, w)
			break
		}
		if inside {
			// The base is the owner and disp = ObjectRoom + slot*8.
			storeAt(w)
			tell, done := c.a.NewLabel(), c.a.NewLabel()
			// A young or already remembered owner needs no barrier,
			// whatever word the store put in it.
			c.a.LoadU8(a64B, base, c.enc.HeaderFlags)
			c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
			c.a.BCond(arm64.EQ, tell)
			c.addCold(a64Cold{kind: a64ColdInlineBarrier, r: w, i0: int32(base), l0: tell, l1: done})
			c.a.Bind(done)
			break
		}
		if mono {
			// Known fixed slot index v.Index: no need to compute slotAddr - valsPtr.
			storeAt(w)
			done := c.a.NewLabel()
			c.a.ShiftImm(arm64.Lsr, a64B, w, 48, true)
			c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
			c.a.BCond(arm64.NE, done)
			owner := c.gpr(v.Args[0], a64D)
			if v.Args[0].Op == ssa.OpObjectOf && c.useFlags[v.Args[0].ID]&receiverAddr != 0 {
				c.ptrToRef(a64D, owner)
				owner = a64D
			}
			c.heapPropBarrierNoTag(owner, int32(v.Index), arm64.ZR)
			c.a.Bind(done)
			break
		}
		if disp != 0 {
			c.a.AddImm(a64A, a64A, int64(disp), true)
		}
		c.a.Store(a64A, 0, w)
		// Fast check before computing slot index: skip barrier unless HeapRef.
		done := c.a.NewLabel()
		c.a.ShiftImm(arm64.Lsr, a64B, w, 48, true)
		c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
		c.a.BCond(arm64.NE, done)
		// Compute slot index = (slotAddr - valsPtr) >> 3 for carded PropStore.
		c.a.FMovToF(a64F0, a64A) // save slotAddr
		oRef := c.gpr(v.Args[0], a64D)
		if oRef != a64D {
			c.a.MovRR(a64D, oRef)
		}
		c.refToPtr(a64B, a64D)
		c.heapObjPropsPtr(a64B, a64B)
		c.a.FMovFromF(a64C, a64F0)
		c.a.Op(arm64.Sub, a64C, a64C, a64B, true)
		c.a.ShiftImm(arm64.Lsr, a64C, a64C, 3, true)
		c.heapPropBarrierNoTag(a64D, -1, a64C)
		c.a.Bind(done)
	}
	c.a.Bind(added)
	if v.Type == ssa.Bool {
		c.propStored(v, miss)
	}
}

// propStored is the result of v, a write that says whether it left its
// store to Go (heapPropStore): false where it is reached, stored; true from
// miss.
func (c *a64Compiler) propStored(v *ssa.Value, miss arm64.Label) {
	stored := c.a.NewLabel()
	c.movImm(a64A, 0)
	c.setG(v, a64A)
	c.a.Bind(stored)
	c.addCold(a64Cold{kind: a64ColdPropMissBool, l0: miss, l1: stored, v: v})
}

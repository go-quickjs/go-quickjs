package mir

import (
	"fmt"
	"runtime"
	"sync"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// Engine-heap (8-byte NaN-boxed Value, 32-bit compressed Ref, StickyImmix
// barriers) code generation helpers for amd64.

// refReg is a register that holds a Ref, its upper half zero: what is left of
// an object's, a string's or a cell's word once its tag is off, or loaded
// from a field of 32 bits. A register the allocator gave a value (gpr) holds
// a Value's word, its tag in the upper half, and is no refReg: its address is
// valueToPtr's. The scratch registers hold either, so that refA, refB and
// refC say at each use that the Ref in one is meant.
type refReg amd64.Reg

const (
	refA = refReg(scratchA)
	refB = refReg(scratchB)
	refC = refReg(scratchC)
)

// refToPtr turns the Ref in ref into the address it refers to in dst. Touches
// dst only, and the flags.
func (c *compiler) refToPtr(dst amd64.Reg, ref refReg) {
	r := amd64.Reg(ref)
	c.checkRef(r)
	if dst == r {
		c.a.ShiftImm(amd64.Shl, dst, 3, true)
		c.a.AddMem(dst, regCtx, abi.OffCageBase)
		return
	}
	c.a.Load(dst, regCtx, abi.OffCageBase)
	c.a.LeaIdx(dst, dst, r, 8, 0)
}

// valueToPtr is refToPtr of the Ref in the lower half of val, a Value's word,
// whatever its tag.
func (c *compiler) valueToPtr(dst, val amd64.Reg) {
	c.a.MovRR32(dst, val)
	c.a.ShiftImm(amd64.Shl, dst, 3, true)
	c.a.AddMem(dst, regCtx, abi.OffCageBase)
}

// objectAddr puts in dst the address of the object word is, a Value's whole
// word whose tag the code has checked: the tag, shifted out of the sum as the
// reference is shifted to its address, comes off with the cage's base in one
// constant (Context.ObjCageBase). dst may be word's register; it touches the
// flags.
func (c *compiler) objectAddr(dst, word amd64.Reg) {
	if c.enc.CheckRefs {
		// As checkRef: no other tag, and no reference 0.
		bad, ok := c.a.NewLabel(), c.a.NewLabel()
		c.a.Op(amd64.Test, word, word, false)
		c.a.Jcc(amd64.CondE, bad)
		c.a.ShiftImm(amd64.Rol, word, 32, true)
		c.a.OpImm(amd64.Cmp, word, int32(uint32(c.enc.TagObject>>32)), false)
		c.a.ShiftImm(amd64.Rol, word, 32, true) // ZF stays the comparison's
		c.a.Jcc(amd64.CondE, ok)
		c.a.Bind(bad)
		line := callerLine(2)
		c.a.Ud2()
		c.movImm(scratchA, uint64(line))
		c.a.Bind(ok)
	}
	if c.enc.CageBase == 0 {
		// Compiled for no heap in particular.
		c.valueToPtr(dst, word)
		return
	}
	if dst == word {
		c.a.ShiftImm(amd64.Shl, dst, 3, true)
		c.a.AddMem(dst, regCtx, abi.OffObjCageBase)
		return
	}
	c.a.Load(dst, regCtx, abi.OffObjCageBase)
	c.a.LeaIdx(dst, dst, word, 8, 0)
}

// heapObject reports whether v is a guarded object (or 0, for
// ssa.ObjectOfTry's that is none), which a register, a spill slot and an
// exit's description hold as the object's address: found once, where the guard
// is, every access through it is one instruction. The collector moves no
// object; its maps take an address for a Ref (abi.UntagRef).
func heapObject(v *ssa.Value) bool { return v.Type == ssa.Ptr && isRawHeapRef(v) }

// addr is a register holding the address of the object v (heapObject): v's
// own, or scratch.
func (c *compiler) addr(v *ssa.Value, scratch amd64.Reg) amd64.Reg {
	if !heapObject(v) {
		panic(fmt.Sprintf("mir: %v read as an object's address", v))
	}
	return c.gprOf(v, scratch)
}

// addrInto puts the address of the object v in dst.
func (c *compiler) addrInto(v *ssa.Value, dst amd64.Reg) {
	if r := c.addr(v, dst); r != dst {
		c.a.MovRR(dst, r)
	}
}

// objectConst puts in dst the address of the object a compile knows by its
// Ref.
func (c *compiler) objectConst(dst amd64.Reg, ref uint64) {
	if c.enc.CageBase == 0 {
		// Compiled for no heap in particular.
		c.movImm(dst, ref)
		c.refToPtr(dst, refReg(dst))
		return
	}
	c.movImm(dst, c.enc.CageBase+ref<<3)
}

// cmpObject compares the object v with the one a compile knows by its Ref.
// It uses scratchA.
func (c *compiler) cmpObject(v *ssa.Value, ref uint64) {
	if v.Type == ssa.Tagged {
		// The dispatch's object guard has checked the tag.
		c.a.OpImm(amd64.Cmp, c.gpr(v, scratchA), int32(ref), false)
		return
	}
	p := c.addr(v, scratchA)
	if c.enc.CageBase == 0 {
		c.ptrToRef(scratchA, p)
		c.cmpWord(scratchA, ref)
		return
	}
	c.cmpWord(p, c.enc.CageBase+ref<<3)
}

// storeGoArgAddr stores the object v in GoArgs[idx].Num as the code holds
// it, by its address, for a call of Go that takes it so (the VM's
// jitGoHeldObj): one of the operations that are done with their operands
// before anything collects, so that no collector reads the word.
func (c *compiler) storeGoArgAddr(idx int32, v *ssa.Value, tmp amd64.Reg) {
	c.a.Store(regCtx, abi.OffGoArgs+idx*goArgSize+goArgNum, c.addr(v, tmp))
}

// checkRef traps where ref's upper half is not zero, in the code of a heap
// that checks what is done to it (abi.Encoding's CheckRefs). The immediate
// after the trap, which nothing runs, is the line that asked for the
// address, for the crash's "instruction bytes".
func (c *compiler) checkRef(ref amd64.Reg) {
	if !c.enc.CheckRefs {
		return
	}
	ok := c.a.NewLabel()
	c.a.ShiftImm(amd64.Rol, ref, 32, true)
	c.a.Op(amd64.Test, ref, ref, false)
	c.a.ShiftImm(amd64.Rol, ref, 32, true) // ZF stays the test's
	c.a.Jcc(amd64.CondE, ok)
	line := callerLine(2)
	c.a.Ud2()
	c.movImm(scratchA, uint64(line))
	c.a.Bind(ok)
}

// callerLines has the lines callerLine has answered, by the return address:
// the emitter asks at some hundred places, tens of thousands of times.
var callerLines sync.Map

// callerLine is the line runtime.Caller(skip) gives where callerLine is called.
func callerLine(skip int) int {
	var pc [1]uintptr
	runtime.Callers(skip+2, pc[:])
	if line, ok := callerLines.Load(pc[0]); ok {
		return line.(int)
	}
	f, _ := runtime.CallersFrames(pc[:]).Next()
	callerLines.Store(pc[0], f.Line)
	return f.Line
}

// ptrToRef turns a 64-bit cage address in ptr into its zero-extended 32-bit
// compressed Ref in dst. Touches dst only.
func (c *compiler) ptrToRef(dst, ptr amd64.Reg) {
	if dst != ptr {
		c.a.MovRR(dst, ptr)
	}
	c.a.OpMem(amd64.Sub, dst, regCtx, abi.OffCageBase, true)
	c.a.ShiftImm(amd64.Shr, dst, 3, true)
}

// storeGoArgPtr stores a Go pointer r into ctx.GoArgs[idx].Ref.
func (c *compiler) storeGoArgPtr(idx int32, r amd64.Reg) {
	c.a.Store(regCtx, abi.OffGoArgs+idx*goArgSize+goArgRef, r)
}

// storeGoArgObj stores an engine-heap Object Ref boxed as a TagObject Value
// in GoArgs[idx].Num so it is traced as a GC root.
func (c *compiler) storeGoArgObj(idx int32, objRef, tmp amd64.Reg) {
	c.a.MovRR32(tmp, objRef)
	c.a.OpMem(amd64.Or, tmp, regCtx, abi.OffConsts, true) // Consts[0] == TagObject
	c.a.Store(regCtx, abi.OffGoArgs+idx*goArgSize+goArgNum, tmp)
}

// storeGoArgStr stores an engine-heap String Ref boxed as a TagString Value
// in GoArgs[idx].Num so it is traced as a GC root.
func (c *compiler) storeGoArgStr(idx int32, strRef, tmp amd64.Reg) {
	c.a.MovRR32(tmp, strRef)
	c.a.OpMem(amd64.Or, tmp, regCtx, abi.OffConsts+8, true) // Consts[1] == TagString
	c.a.Store(regCtx, abi.OffGoArgs+idx*goArgSize+goArgNum, tmp)
}

// heapCmpTag compares the upper 32 bits of val against tag>>32, setting flags,
// and leaves them in tmp's lower half.
func (c *compiler) heapCmpTag(val, tmp amd64.Reg, tag uint64) {
	if tmp != val && c.enc.CPU.BMI2 {
		c.a.Rorx(tmp, val, 32)
	} else {
		if tmp != val {
			c.a.MovRR(tmp, val)
		}
		c.a.ShiftImm(amd64.Shr, tmp, 32, true)
	}
	c.a.OpImm(amd64.Cmp, tmp, int32(uint32(tag>>32)), false)
}

// checkRefSet is checkRef of a reference just taken from a word with a
// reference's tag, which is never 0 (objectOf).
func (c *compiler) checkRefSet(ref amd64.Reg) {
	if !c.enc.CheckRefs {
		return
	}
	ok := c.a.NewLabel()
	c.a.Op(amd64.Test, ref, ref, true)
	c.a.Jcc(amd64.CondNE, ok)
	line := callerLine(2)
	c.a.Ud2()
	c.movImm(scratchA, uint64(line))
	c.a.Bind(ok)
}

// checkPlain traps, in the code of a heap that checks what is done to it, where
// w, the word of x just stored with no barrier (plainStore), is a reference
// after all. It touches the flags.
func (c *compiler) checkPlain(x *ssa.Value, w amd64.Reg) {
	if !c.enc.CheckRefs || !c.heapNoRef(x) {
		return
	}
	ok := c.a.NewLabel()
	c.a.ShiftImm(amd64.Rol, w, 16, true)
	c.a.CmpImm16(w, uint16(c.enc.HeapRefPrefix))
	c.a.ShiftImm(amd64.Rol, w, 48, true) // ZF stays the comparison's
	c.a.Jcc(amd64.CondNE, ok)
	line := callerLine(1)
	c.a.Ud2()
	c.movImm(scratchA, uint64(line))
	c.a.Bind(ok)
}

// heapExtractRef verifies val carries the 32-bit tag, leaving the
// zero-extended 32-bit Ref in dst, or jumps to fail. The Ref of a record's
// number may be 0, which fails too; no other's is (objectOf).
// tmp must differ from val (unless dst == val and val is not needed after,
// in which case dst != tmp).
func (c *compiler) heapExtractRef(dst, val, tmp amd64.Reg, tag uint64, fail amd64.Label) {
	c.heapCmpTag(val, tmp, tag)
	c.a.Jcc(amd64.CondNE, fail)
	c.a.MovRR32(dst, val)
	if tag == c.enc.RecordTag {
		c.a.Op(amd64.Test, dst, dst, false)
		c.a.Jcc(amd64.CondE, fail)
		return
	}
	c.checkRefSet(dst)
}

// heapShapeCmp compares objPtr's shape recordID against shapePtr.recordID,
// jumping to miss if they differ or if the shape has been swept (recordID==0).
// Clobbers tmp only (must differ from objPtr).
func (c *compiler) heapShapeCmp(objPtr amd64.Reg, shapePtr uintptr, tmp amd64.Reg, miss amd64.Label) {
	if id := c.constShapeID(shapePtr); id != 0 {
		c.a.LoadU32(tmp, objPtr, c.enc.HeaderAux32)
		c.a.OpImm(amd64.Cmp, tmp, int32(id), false)
		c.a.Jcc(amd64.CondNE, miss)
		return
	}
	c.movImm(tmp, uint64(shapePtr))
	c.a.LoadU32(tmp, tmp, c.enc.ShapeRecordID)
	c.a.Op(amd64.Test, tmp, tmp, false)
	c.a.Jcc(amd64.CondE, miss)
	c.a.CmpMem(tmp, objPtr, c.enc.HeaderAux32, false)
	c.a.Jcc(amd64.CondNE, miss)
}

// heapShapePtr resolves a uint32 shape recordID in idReg into its *shape Go
// pointer in dst via ctx.ShapeTable, jumping to nilLbl if entry==nil, as the
// table's entries of none, heap.NoLayout's among them, are. idReg is a load's of 32 bits; tmp must differ
// from dst and idReg.
func (c *compiler) heapShapePtr(dst, idReg, tmp amd64.Reg, nilLbl amd64.Label) {
	c.a.Load(tmp, regCtx, abi.OffShapeTable)
	c.a.LoadIdx(dst, tmp, idReg, 8, 0)
	c.a.Op(amd64.Test, dst, dst, true)
	c.a.Jcc(amd64.CondE, nilLbl)
}

// heapShapeOf resolves the shape number in id, a load's of 32 bits, into its
// *shape in place, and leaves ZF set where there is none. It uses tmp, an
// instruction fewer, unless that is id, and nothing else.
func (c *compiler) heapShapeOf(id, tmp amd64.Reg) {
	if tmp != id {
		c.a.Load(tmp, regCtx, abi.OffShapeTable)
		c.a.LoadIdx(id, tmp, id, 8, 0)
	} else {
		c.a.ShiftImm(amd64.Shl, id, 3, true)
		c.a.AddMem(id, regCtx, abi.OffShapeTable)
		c.a.Load(id, id, 0)
	}
	c.a.Op(amd64.Test, id, id, true)
}

// heapObjPropsPtr loads the address of slot 0 of objPtr's properties into dst.
// Caller must ensure oh.Vals != 0.
func (c *compiler) heapObjPropsPtr(dst, objPtr amd64.Reg) {
	c.a.LoadU32(dst, objPtr, c.enc.ObjVals)
	c.refToPtr(dst, refReg(dst))
}

// heapObjPropsLen loads objPtr's property count into dst (handling both inline
// Valn != 255 and out-of-line PropStore Valn == 255, which has Vals). tmp must
// differ from dst and objPtr.
func (c *compiler) heapObjPropsLen(dst, objPtr, tmp amd64.Reg) {
	if tmp == dst || tmp == objPtr {
		panic("mir: heapObjPropsLen register alias")
	}
	inline := c.a.NewLabel()
	c.a.LoadU8(dst, objPtr, c.enc.ObjValn)
	c.a.OpImm(amd64.Cmp, dst, 255, false)
	c.a.Jcc(amd64.CondNE, inline)
	c.a.LoadU32(tmp, objPtr, c.enc.ObjVals)
	c.refToPtr(tmp, refReg(tmp))
	c.a.LoadU32(dst, tmp, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen)
	c.a.Bind(inline)
}

// holeWord returns the array-hole sentinel word (TagHole).
func (c *compiler) holeWord() uint64 { return c.enc.Hole }

// heapFuncData loads the *funcData pointer of a KindFunction object Ref in
// objRef into dst, or jumps to fail if objRef is not a Function with FuncData.
// Clobbers t (must differ from dst; may equal objRef).
func (c *compiler) heapFuncData(dst amd64.Reg, objRef refReg, t amd64.Reg, fail guardTo) {
	c.refToPtr(dst, objRef)
	c.heapFuncDataAt(dst, dst, t, fail)
}

// heapFuncDataAt is heapFuncData of the object at address obj, which may be
// dst or t.
func (c *compiler) heapFuncDataAt(dst, obj, t amd64.Reg, fail guardTo) {
	if obj == t {
		c.a.MovRR(dst, obj)
		obj = dst
	}
	c.a.CmpMem8(obj, c.enc.ObjectClass, c.enc.ClassFunction)
	fail.jump(amd64.CondNE)
	c.heapExternOf(dst, obj, t, c.enc.FuncExtern, c.enc.FuncData, fail)
}

// heapExternOf loads into dst the Go payload of the object at address obj,
// whose ExternSlot's address is at field, or goes to fail where it has none
// or one of another type than typ. dst may be obj; t is neither.
func (c *compiler) heapExternOf(dst, obj, t amd64.Reg, field int32, typ uint64, fail guardTo) {
	c.a.Load(t, obj, field)
	c.a.Op(amd64.Test, t, t, true)
	fail.jump(amd64.CondE)
	c.a.Load(dst, t, c.enc.ExternSlotData)
	c.cmpWord(dst, typ)
	fail.jump(amd64.CondNE)
	c.a.Load(dst, t, c.enc.ExternSlotData+8)
}

// heapExoticData loads the Go payload pointer of an ExoticHeader object Ref in
// objRef into dst (no type check — caller already checked ObjectClass).
func (c *compiler) heapExoticData(dst amd64.Reg, objRef refReg) {
	c.refToPtr(dst, objRef)
	c.heapExoticDataAt(dst, dst)
}

// heapCursorData is heapExoticData of a cursor, which registers hold as the
// Value its cell has.
func (c *compiler) heapCursorData(dst, val amd64.Reg) {
	c.valueToPtr(dst, val)
	c.heapExoticDataAt(dst, dst)
}

// heapExoticDataAt is heapExoticData of the object at the address in ptr,
// which may be dst.
func (c *compiler) heapExoticDataAt(dst, ptr amd64.Reg) {
	c.heapExternDataAt(dst, ptr, c.enc.ObjectData)
}

// heapExternDataAt loads the Go payload of the object at the address in ptr,
// which has one: that of the ExternSlot whose address is at field.
func (c *compiler) heapExternDataAt(dst, ptr amd64.Reg, field int32) {
	c.a.Load(dst, ptr, field)
	c.a.Load(dst, dst, c.enc.ExternSlotData+8)
}

// heapFuncDataUnchecked loads *funcData from a known Function Ref in objRef
// into dst.
func (c *compiler) heapFuncDataUnchecked(dst amd64.Reg, objRef refReg) {
	c.refToPtr(dst, objRef)
	c.heapExternDataAt(dst, dst, c.enc.FuncExtern)
}

// heapRememberObj invokes the shared rememberObjRoutine with owner Ref in
// scratchC (RCX). Clobbers scratchA and scratchB.
func (c *compiler) heapRememberObj() {
	back := c.a.NewLabel()
	c.heapRememberObjTo(back)
	c.a.Bind(back)
}

// heapRememberObjTo returns from the shared routine straight to back.
func (c *compiler) heapRememberObjTo(back amd64.Label) {
	if !c.rememberObjUsed {
		c.rememberObj, c.rememberObjUsed = c.a.NewLabel(), true
	}
	c.a.LeaLabel(scratchB, back)
	c.a.Store(regCtx, abi.OffGoSite, scratchB)
	c.a.Jmp(c.rememberObj)
}

// heapElemBarrierCall invokes the shared elemBarrierRoutine with store Ref in
// scratchA (RAX) and element index in scratchC (RCX). Clobbers scratchB.
func (c *compiler) heapElemBarrierCall() {
	if !c.elemBarrierUsed {
		c.elemBarrier, c.elemBarrierUsed = c.a.NewLabel(), true
	}
	back := c.a.NewLabel()
	c.a.LeaLabel(scratchB, back)
	c.a.Store(regCtx, abi.OffGoSite, scratchB)
	c.a.Jmp(c.elemBarrier)
	c.a.Bind(back)
}

// rememberObjRoutine saves live allocatable registers, calls ctx.RememberObj
// (non-collecting StickyImmix object barrier: ctx in DI, owner Ref in CX,
// return address in R11), restores registers, and returns to ctx.GoSite. Does
// identical work whether Go's GC marks or not.
func (c *compiler) rememberObjRoutine() {
	c.a.Store(regCtx, abi.OffRegs+int32(regLocals)*8, regLocals)
	c.a.Store(regCtx, abi.OffRegs+int32(regStack)*8, regStack)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Store(c.lvr(), c.lvo(abi.OffRegs+int32(r)*8), amd64.Reg(r))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.StoreSD(c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8), amd64.XReg(r))
	}
	// Preserve scratch XMM registers (callers may stash Refs in xScratch0..xScratch2 across barriers).
	for _, r := range []amd64.XReg{xScratch0, xScratch1, xScratch2} {
		c.a.StoreSD(regCtx, abi.OffXRegs+int32(r)*8, r)
	}
	back := c.a.NewLabel()
	c.a.LeaLabel(scratchB, back)
	c.a.Load(regLocals, regCtx, abi.OffRememberObj)
	c.a.JmpReg(regLocals)
	c.a.Bind(back)
	c.a.Load(regLocals, regCtx, abi.OffRegs+int32(regLocals)*8)
	c.a.Load(regStack, regCtx, abi.OffRegs+int32(regStack)*8)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Load(amd64.Reg(r), c.lvr(), c.lvo(abi.OffRegs+int32(r)*8))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.LoadSD(amd64.XReg(r), c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8))
	}
	for _, r := range []amd64.XReg{xScratch0, xScratch1, xScratch2} {
		c.a.LoadSD(r, regCtx, abi.OffXRegs+int32(r)*8)
	}
	c.a.JmpMem(regCtx, abi.OffGoSite)
}

// elemBarrierRoutine marks the card of a store the collector looks at already
// (FlagLogged), store Ref in AX, element index in CX. For another it saves live
// allocatable registers, calls ctx.ElemBarrier
// (non-collecting StickyImmix element/card barrier: ctx in DI, store Ref in
// AX, element index in CX, return address in R11), restores registers, and
// returns to ctx.GoSite.
func (c *compiler) elemBarrierRoutine() {
	first := c.a.NewLabel()
	c.refToPtr(scratchB, refA)
	c.a.TestMem8(scratchB, c.enc.HeaderFlags, c.enc.FlagLogged)
	c.a.Jcc(amd64.CondE, first)
	// heap.Heap.markCard: the cards lie past the store's last slot.
	c.a.LoadU32(scratchA, scratchB, c.enc.VAAllocCap)
	c.a.LeaIdx(scratchB, scratchB, scratchA, 8, c.enc.ValueArrayHdrSize)
	c.a.ShiftImm(amd64.Shr, scratchC, c.enc.CardShift, false)
	c.a.MovRR32(scratchA, scratchC)
	c.a.ShiftImm(amd64.Shr, scratchA, 3, false)
	c.a.Op(amd64.Add, scratchB, scratchA, true)
	c.a.OpImm(amd64.And, scratchC, 7, false)
	c.movImm(scratchA, 1)
	c.a.ShiftCL(amd64.Shl, scratchA, false)
	c.a.LoadU8(scratchC, scratchB, 0)
	c.a.Op(amd64.Or, scratchC, scratchA, false)
	c.a.Store8(scratchB, 0, scratchC)
	c.a.JmpMem(regCtx, abi.OffGoSite)
	c.a.Bind(first)
	c.a.Store(regCtx, abi.OffRegs+int32(regLocals)*8, regLocals)
	c.a.Store(regCtx, abi.OffRegs+int32(regStack)*8, regStack)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Store(c.lvr(), c.lvo(abi.OffRegs+int32(r)*8), amd64.Reg(r))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.StoreSD(c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8), amd64.XReg(r))
	}
	// Preserve scratch XMM registers (callers may stash Refs in xScratch0..xScratch2 across barriers).
	for _, r := range []amd64.XReg{xScratch0, xScratch1, xScratch2} {
		c.a.StoreSD(regCtx, abi.OffXRegs+int32(r)*8, r)
	}
	back := c.a.NewLabel()
	c.a.LeaLabel(scratchB, back)
	c.a.Load(regLocals, regCtx, abi.OffElemBarrier)
	c.a.JmpReg(regLocals)
	c.a.Bind(back)
	c.a.Load(regLocals, regCtx, abi.OffRegs+int32(regLocals)*8)
	c.a.Load(regStack, regCtx, abi.OffRegs+int32(regStack)*8)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Load(amd64.Reg(r), c.lvr(), c.lvo(abi.OffRegs+int32(r)*8))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.LoadSD(amd64.XReg(r), c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8))
	}
	for _, r := range []amd64.XReg{xScratch0, xScratch1, xScratch2} {
		c.a.LoadSD(r, regCtx, abi.OffXRegs+int32(r)*8)
	}
	c.a.JmpMem(regCtx, abi.OffGoSite)
}

// heapObjBarrier runs the StickyImmix object barrier after storing valReg into
// ownerRef (an engine-heap object Ref). Clobbers scratchA, scratchB, scratchC.
func (c *compiler) heapObjBarrier(ownerRef refReg, valReg amd64.Reg) {
	done := c.a.NewLabel()
	tmp := scratchB
	if ownerRef == refB {
		tmp = scratchA
	}
	if tmp != valReg {
		c.a.MovRR(tmp, valReg)
	}
	c.a.ShiftImm(amd64.Shr, tmp, 48, true)
	c.a.OpImm(amd64.Cmp, tmp, int32(c.enc.HeapRefPrefix), false)
	c.a.Jcc(amd64.CondNE, done)
	if ownerRef != refC {
		c.a.MovRR(scratchC, amd64.Reg(ownerRef))
	}
	c.refToPtr(scratchA, refC)
	c.a.TestMem8(scratchA, c.enc.HeaderFlags, c.enc.FlagLogged)
	c.a.Jcc(amd64.CondNE, done)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapLayoutBarrier runs the object barrier after a layout is stored in the
// header of the object whose address is in scratchA, whatever value came with
// it: the collector's mark finds a layout by the objects of it alone. An
// object just made has the bit. It clobbers the scratch registers where the
// barrier runs, scratchA kept as the address where keep.
func (c *compiler) heapLayoutBarrier(keep bool) {
	done := c.a.NewLabel()
	c.a.TestMem8(scratchA, c.enc.HeaderFlags, c.enc.FlagLogged)
	c.a.Jcc(amd64.CondNE, done)
	if keep {
		c.a.MovQToX(xScratch0, scratchA)
	}
	c.ptrToRef(scratchC, scratchA)
	c.heapRememberObj()
	if keep {
		c.a.MovQFromX(scratchA, xScratch0)
	}
	c.a.Bind(done)
}

// checkTold traps where the object whose address is in scratchA is not told of
// (isTold), in the code of a heap that checks what is done to it.
func (c *compiler) checkTold() {
	if !c.enc.CheckRefs {
		return
	}
	ok := c.a.NewLabel()
	c.a.TestMem8(scratchA, c.enc.HeaderFlags, c.enc.FlagLogged)
	c.a.Jcc(amd64.CondNE, ok)
	c.a.Ud2()
	c.a.Bind(ok)
}

// heapPropBarrierNoTag runs the StickyImmix property barrier after storing a
// value already known to carry HeapRefPrefix into property slot slotIdx (or
// idxReg if slotIdx < 0) of ownerRef. Clobbers scratchA, scratchB, scratchC
// and (when slotIdx < 0) xScratch1.
func (c *compiler) heapPropBarrierNoTag(ownerRef refReg, slotIdx int32, idxReg amd64.Reg) {
	if slotIdx < 0 {
		c.a.MovQToX(xScratch1, idxReg)
	}
	c.refToPtr(scratchA, ownerRef)
	c.heapPropBarrierAt(slotIdx)
}

// heapPropBarrierAt is heapPropBarrierNoTag of the owner whose address is in
// scratchA, the slot's index in xScratch1 where slotIdx < 0.
func (c *compiler) heapPropBarrierAt(slotIdx int32) {
	done, objCheck := c.a.NewLabel(), c.a.NewLabel()
	c.a.CmpMem8(scratchA, c.enc.ObjValn, 255)
	c.a.Jcc(amd64.CondNE, objCheck)
	c.a.LoadU32(scratchB, scratchA, c.enc.ObjVals)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondE, objCheck)
	// Out-of-line PropStore: storeRef = oh.Vals - ValueArrayHdrSize/8.
	c.a.OpImm(amd64.Sub, scratchB, c.enc.ValueArrayHdrSize/8, true)
	c.refToPtr(scratchC, refB)
	c.a.LoadU8(scratchC, scratchC, c.enc.HeaderFlags)
	c.a.TestImm(scratchC, int32(c.enc.FlagCarded), false)
	c.a.Jcc(amd64.CondE, objCheck)
	// Carded PropStore: skip only if ColorYoung (ColorMask == 0).
	c.a.TestImm(scratchC, 3, false)
	c.a.Jcc(amd64.CondE, done)
	c.a.MovRR(scratchA, scratchB)
	if slotIdx >= 0 {
		c.movImm(scratchC, uint64(slotIdx))
	} else {
		c.a.MovQFromX(scratchC, xScratch1)
	}
	c.heapElemBarrierCall()
	c.a.Jmp(done)
	c.a.Bind(objCheck)
	c.a.TestMem8(scratchA, c.enc.HeaderFlags, c.enc.FlagLogged)
	c.a.Jcc(amd64.CondNE, done)
	c.ptrToRef(scratchC, scratchA)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapPropBarrier runs the StickyImmix property barrier after storing valReg
// into property slot slotIdx (or idxReg if slotIdx < 0) of ownerRef. Matches
// heap.Heap.ObjPropBarrier (carded PropStore -> ElementBarrier; inline or
// uncarded PropStore -> RememberOwner). Clobbers scratchA, scratchB, scratchC,
// xScratch0, xScratch1.
func (c *compiler) heapPropBarrier(ownerRef refReg, valReg amd64.Reg, slotIdx int32, idxReg amd64.Reg) {
	done := c.a.NewLabel()
	inUse := func(r amd64.Reg) bool {
		return r == amd64.Reg(ownerRef) || (slotIdx < 0 && r == idxReg)
	}
	var tmp amd64.Reg
	switch {
	case !inUse(scratchB):
		tmp = scratchB
	case !inUse(scratchC):
		tmp = scratchC
	case !inUse(scratchA):
		tmp = scratchA
	default:
		panic("mir: heapPropBarrier scratch conflict")
	}
	if tmp != valReg {
		c.a.MovRR(tmp, valReg)
	}
	c.a.ShiftImm(amd64.Shr, tmp, 48, true)
	c.a.OpImm(amd64.Cmp, tmp, int32(c.enc.HeapRefPrefix), false)
	c.a.Jcc(amd64.CondNE, done)
	c.heapPropBarrierNoTag(ownerRef, slotIdx, idxReg)
	c.a.Bind(done)
}

// elemsLogged sets the flags to equal where the store whose first slot is at
// elems has no cards and is one the collector looks at whatever is stored
// there (FlagLogged): the barrier has nothing to do. It uses tmp.
func (c *compiler) elemsLogged(tmp amd64.Reg, elems refReg) {
	c.checkRef(amd64.Reg(elems))
	c.a.Load(tmp, regCtx, abi.OffCageBase)
	c.a.LoadIdx(tmp, tmp, amd64.Reg(elems), 8, -c.enc.ValueArrayHdrSize) // the header's first word
	at := 8 * c.enc.HeaderFlags
	c.a.OpImm(amd64.And, tmp, int32(c.enc.FlagCarded|c.enc.FlagLogged)<<at, false)
	c.a.OpImm(amd64.Cmp, tmp, int32(c.enc.FlagLogged)<<at, false)
}

// heapElemBarrierNoTag runs the StickyImmix element barrier after storing a
// value already known to carry HeapRefPrefix into slot idxReg of storeRef.
// Clobbers scratchA, scratchB, scratchC.
func (c *compiler) heapElemBarrierNoTag(storeRef refReg, idxReg amd64.Reg) {
	done, uncarded := c.a.NewLabel(), c.a.NewLabel()
	if storeRef == refC && idxReg == scratchA {
		c.a.MovRR(scratchB, scratchA)
		c.a.MovRR(scratchA, scratchC)
		c.a.MovRR(scratchC, scratchB)
	} else if storeRef == refC {
		c.a.MovRR(scratchA, scratchC)
		if idxReg != scratchC {
			c.a.MovRR(scratchC, idxReg)
		}
	} else {
		if idxReg != scratchC {
			c.a.MovRR(scratchC, idxReg)
		}
		if storeRef != refA {
			c.a.MovRR(scratchA, amd64.Reg(storeRef))
		}
	}
	c.refToPtr(scratchB, refA)
	c.a.LoadU8(scratchB, scratchB, c.enc.HeaderFlags)
	c.a.TestImm(scratchB, int32(c.enc.FlagCarded), false)
	c.a.Jcc(amd64.CondE, uncarded)
	// Carded: skip only if young (ColorMask == 0).
	c.a.TestImm(scratchB, 3, false)
	c.a.Jcc(amd64.CondE, done)
	c.heapElemBarrierCall()
	c.a.Jmp(done)
	c.a.Bind(uncarded)
	c.a.TestImm(scratchB, int32(c.enc.FlagLogged), false)
	c.a.Jcc(amd64.CondNE, done)
	c.a.MovRR(scratchC, scratchA)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapElemBarrier runs the StickyImmix element barrier after storing valReg
// into slot idxReg of ValueArray storeRef. Matches heap.Heap.ElementBarrier:
// checks FlagCarded BEFORE FlagLogged so a second write to another card of an
// old carded store always marks its card. Clobbers scratchA, scratchB, scratchC.
func (c *compiler) heapElemBarrier(storeRef refReg, idxReg, valReg amd64.Reg) {
	done := c.a.NewLabel()
	var tmp amd64.Reg
	switch {
	case storeRef != refB && idxReg != scratchB:
		tmp = scratchB
	case storeRef != refA && idxReg != scratchA:
		tmp = scratchA
	default:
		tmp = scratchC
	}
	if tmp != valReg {
		c.a.MovRR(tmp, valReg)
	}
	c.a.ShiftImm(amd64.Shr, tmp, 48, true)
	c.a.OpImm(amd64.Cmp, tmp, int32(c.enc.HeapRefPrefix), false)
	c.a.Jcc(amd64.CondNE, done)
	c.heapElemBarrierNoTag(storeRef, idxReg)
	c.a.Bind(done)
}

// heapElemRangeBarrierConst runs the StickyImmix range element barrier for a
// bulk write to slots [0, n) of ValueArray storeRef. Matches
// heap.Heap.StoreElemRange. Clobbers scratchA, scratchB, scratchC, and
// (when carded and n > CardSlots) xScratch0.
func (c *compiler) heapElemRangeBarrierConst(storeRef refReg, n int) {
	if n <= 0 {
		return
	}
	if storeRef != refA {
		c.a.MovRR(scratchA, amd64.Reg(storeRef))
	}
	done, uncarded := c.a.NewLabel(), c.a.NewLabel()
	c.refToPtr(scratchB, refA)
	c.a.LoadU8(scratchB, scratchB, c.enc.HeaderFlags)
	c.a.TestImm(scratchB, int32(c.enc.FlagCarded), false)
	c.a.Jcc(amd64.CondE, uncarded)
	// Carded: skip only if young (ColorMask == 0).
	c.a.TestImm(scratchB, 3, false)
	c.a.Jcc(amd64.CondE, done)
	cardSlots := 1 << c.enc.CardShift
	if n <= cardSlots {
		c.a.Op(amd64.Xor, scratchC, scratchC, false)
		c.heapElemBarrierCall()
	} else {
		c.a.MovQToX(xScratch0, scratchA)
		for i := 0; i < n; i += cardSlots {
			if i > 0 {
				c.a.MovQFromX(scratchA, xScratch0)
			}
			c.movImm(scratchC, uint64(i))
			c.heapElemBarrierCall()
		}
	}
	c.a.Jmp(done)
	c.a.Bind(uncarded)
	c.a.TestImm(scratchB, int32(c.enc.FlagLogged), false)
	c.a.Jcc(amd64.CondNE, done)
	c.a.MovRR(scratchC, scratchA)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapElemRangeBarrier runs the StickyImmix range element barrier for a bulk
// write to slots [start, end) (end > start) of ValueArray storeRef, reading
// start from regCtx+startOff (or 0 if startOff < 0) and end from regCtx+endOff
// only on the rare old-carded path. Clobbers scratchA, scratchB, scratchC, and
// (on the old-carded path) xScratch0..xScratch2.
func (c *compiler) heapElemRangeBarrier(storeRef refReg, startOff, endOff int32) {
	if storeRef != refA {
		c.a.MovRR(scratchA, amd64.Reg(storeRef))
	}
	done, carded, remember := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.refToPtr(scratchB, refA)
	c.a.LoadU8(scratchB, scratchB, c.enc.HeaderFlags)
	c.a.TestImm(scratchB, int32(c.enc.FlagCarded), false)
	c.a.Jcc(amd64.CondNE, carded)
	c.a.TestImm(scratchB, int32(c.enc.FlagLogged), false)
	c.a.Jcc(amd64.CondE, remember)
	c.a.Bind(done)
	c.addColdFunc(func() {
		c.a.Bind(carded)
		// Carded: skip only if young (ColorMask == 0).
		c.a.TestImm(scratchB, 3, false)
		c.a.Jcc(amd64.CondE, done)
		cardSlots := int32(1) << c.enc.CardShift
		c.a.MovQToX(xScratch0, scratchA)
		if startOff < 0 {
			c.a.Op(amd64.Xor, scratchC, scratchC, false)
		} else {
			c.a.Load(scratchC, regCtx, startOff)
			c.a.OpImm(amd64.And, scratchC, ^(cardSlots - 1), true)
		}
		c.a.Load(scratchB, regCtx, endOff)
		c.a.MovQToX(xScratch2, scratchB)
		cardLoop := c.a.NewLabel()
		c.a.Bind(cardLoop)
		c.a.MovQToX(xScratch1, scratchC)
		c.heapElemBarrierCall()
		c.a.MovQFromX(scratchC, xScratch1)
		c.a.OpImm(amd64.Add, scratchC, cardSlots, true)
		c.a.MovQFromX(scratchB, xScratch2)
		c.a.Op(amd64.Cmp, scratchC, scratchB, true)
		c.a.Jcc(amd64.CondAE, done)
		c.a.MovQFromX(scratchA, xScratch0)
		c.a.Jmp(cardLoop)
		c.a.Bind(remember)
		c.a.MovRR(scratchC, scratchA)
		c.heapRememberObj()
		c.a.Jmp(done)
	})
}

// heapBigUnbox unboxes a tagged EngineHeap BigInt in int64 range into v:
// fast path for 50-bit signed ShortBigInt, cold path for 1-limb HeapBigInt
// in [-2^63, 2^63-1].
func (c *compiler) heapBigUnbox(v *ssa.Value, guard guardTo) {
	x := v.Args[0]
	heapLbl, done := c.a.NewLabel(), c.a.NewLabel()
	w := c.gpr(x, scratchA)
	c.cmpWord(w, c.enc.ShortBigBase)
	c.a.Jcc(amd64.CondB, heapLbl)
	// 50-bit signed two's complement: sign-extend bit 49.
	if w != scratchA {
		c.a.MovRR(scratchA, w)
	}
	c.a.ShiftImm(amd64.Shl, scratchA, 14, true)
	c.a.ShiftImm(amd64.Sar, scratchA, 14, true)
	c.a.Bind(done)
	c.setG(v, scratchA)
	c.addColdFunc(func() {
		c.a.Bind(heapLbl)
		w := c.gpr(x, scratchA)
		c.heapCmpTag(w, scratchB, c.enc.TagHeapBigInt)
		guard.jump(amd64.CondNE)
		c.valueToPtr(scratchB, w)
		// Must have exactly 1 limb to fit in int64.
		c.a.LoadU32(scratchC, scratchB, c.enc.HeaderAux32)
		c.a.OpImm(amd64.Cmp, scratchC, 1, false)
		guard.jump(amd64.CondNE)
		c.a.Load(scratchA, scratchB, c.enc.BigDigits)
		neg := c.a.NewLabel()
		c.a.TestMem8(scratchB, c.enc.HeaderAux16, 1)
		c.a.Jcc(amd64.CondNE, neg)
		// Positive: magnitude must be <= MaxInt64 (top bit clear).
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		guard.jump(amd64.CondS)
		c.a.Jmp(done)
		c.a.Bind(neg)
		// Negative: magnitude must be <= 2^63 (so -mag fits in int64).
		c.cmpWord(scratchA, 1<<63)
		guard.jump(amd64.CondA)
		c.a.Op(amd64.Xor, scratchC, scratchC, false)
		c.a.Op(amd64.Sub, scratchC, scratchA, true)
		c.a.MovRR(scratchA, scratchC)
		c.a.Jmp(done)
	})
}

// heapBigUnboxU64 unboxes a tagged EngineHeap BigInt in [0, 2^64-1] into v.
func (c *compiler) heapBigUnboxU64(v *ssa.Value, guard guardTo) {
	x := v.Args[0]
	heapLbl, done := c.a.NewLabel(), c.a.NewLabel()
	w := c.gpr(x, scratchA)
	c.cmpWord(w, c.enc.ShortBigBase)
	c.a.Jcc(amd64.CondB, heapLbl)
	if w != scratchA {
		c.a.MovRR(scratchA, w)
	}
	c.a.ShiftImm(amd64.Shl, scratchA, 14, true)
	c.a.ShiftImm(amd64.Sar, scratchA, 14, true)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	guard.jump(amd64.CondS)
	c.a.Bind(done)
	c.setG(v, scratchA)
	c.addColdFunc(func() {
		c.a.Bind(heapLbl)
		w := c.gpr(x, scratchA)
		c.heapCmpTag(w, scratchB, c.enc.TagHeapBigInt)
		guard.jump(amd64.CondNE)
		c.valueToPtr(scratchB, w)
		c.a.TestMem8(scratchB, c.enc.HeaderAux16, 1)
		guard.jump(amd64.CondNE)
		c.a.LoadU32(scratchC, scratchB, c.enc.HeaderAux32)
		c.a.OpImm(amd64.Cmp, scratchC, 1, false)
		guard.jump(amd64.CondNE)
		c.a.Load(scratchA, scratchB, c.enc.BigDigits)
		c.a.Jmp(done)
	})
}

// heapBigLow extracts the low 64 bits of any EngineHeap BigInt's two's
// complement into v, guarding that x is a BigInt.
func (c *compiler) heapBigLow(v *ssa.Value, guard guardTo) {
	x := v.Args[0]
	heapLbl, done := c.a.NewLabel(), c.a.NewLabel()
	w := c.gpr(x, scratchA)
	c.cmpWord(w, c.enc.ShortBigBase)
	c.a.Jcc(amd64.CondB, heapLbl)
	if w != scratchA {
		c.a.MovRR(scratchA, w)
	}
	c.a.ShiftImm(amd64.Shl, scratchA, 14, true)
	c.a.ShiftImm(amd64.Sar, scratchA, 14, true)
	c.a.Bind(done)
	c.setG(v, scratchA)
	c.addColdFunc(func() {
		c.a.Bind(heapLbl)
		w := c.gpr(x, scratchA)
		c.heapCmpTag(w, scratchB, c.enc.TagHeapBigInt)
		guard.jump(amd64.CondNE)
		c.valueToPtr(scratchB, w)
		c.a.Load(scratchA, scratchB, c.enc.BigDigits)
		c.a.TestMem8(scratchB, c.enc.HeaderAux16, 1)
		c.a.Jcc(amd64.CondE, done)
		c.a.Op(amd64.Xor, scratchC, scratchC, false)
		c.a.Op(amd64.Sub, scratchC, scratchA, true)
		c.a.MovRR(scratchA, scratchC)
		c.a.Jmp(done)
	})
}

// heapBigBox boxes an unboxed Int64 or Uint64 BigInt into its EngineHeap Value,
// writing it to keep cell v.Index and setting v's register. Fits 50-bit signed
// values inline with zero allocation; overflows into a 1-limb HeapBigInt,
// made out of line at the heap's bump cursor (heapBigMake), or by Go
// (GoBigBox) where the block has no room.
func (c *compiler) heapBigBox(v *ssa.Value) {
	c.heapBigBoxAt(v, false, true)
}

// heapBigBoxAt is heapBigBox; when inline is true, emits the overflow slow path
// inline (used by bigRebox during exits laid out after cold code). When setLoc
// is true, stores the boxed value into v's allocated location.
func (c *compiler) heapBigBoxAt(v *ssa.Value, inline, setLoc bool) {
	x := v.Args[0]
	at := c.keepDisp(v.Index)
	slow, done := c.a.NewLabel(), c.a.NewLabel()
	r := c.gpr(x, scratchA)
	if x.Type == ssa.Uint64 {
		c.a.MovRR(scratchB, r)
		c.a.ShiftImm(amd64.Shr, scratchB, 49, true)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		c.a.Jcc(amd64.CondNE, slow)
		if r != scratchA {
			c.a.MovRR(scratchA, r)
		}
		c.movImm(scratchB, c.enc.ShortBigBase)
		c.a.Op(amd64.Or, scratchA, scratchB, true)
	} else {
		c.a.MovRR(scratchB, r)
		c.a.ShiftImm(amd64.Shl, scratchB, 14, true)
		c.a.ShiftImm(amd64.Sar, scratchB, 14, true)
		c.a.Op(amd64.Cmp, scratchB, r, true)
		c.a.Jcc(amd64.CondNE, slow)
		if r != scratchA {
			c.a.MovRR(scratchA, r)
		}
		c.a.ShiftImm(amd64.Shl, scratchA, 14, true)
		c.a.ShiftImm(amd64.Shr, scratchA, 14, true)
		c.movImm(scratchB, c.enc.ShortBigBase)
		c.a.Op(amd64.Or, scratchA, scratchB, true)
	}
	c.a.Store(c.kvr(), at, scratchA)
	emitSlow := func() {
		c.a.Bind(slow)
		if c.enc.HeapBigHead != 0 {
			full := c.a.NewLabel()
			c.heapBigMake(x, full)
			c.a.Store(c.kvr(), at, scratchA)
			c.a.Jmp(done)
			c.a.Bind(full)
		}
		c.a.Store(regCtx, abi.OffGoArgs+goArgNum, c.gpr(x, scratchA))
		op := uint64(ssa.GoBigBox)
		if x.Type == ssa.Uint64 {
			op |= 1 << abi.GoOpIndexShift
		}
		c.goSavingKeep(op, v.Index, nil)
		c.a.Load(scratchA, c.kvr(), at)
	}
	if inline {
		c.a.Jmp(done)
		emitSlow()
		c.a.Bind(done)
	} else {
		c.a.Bind(done)
		c.addColdFunc(func() {
			emitSlow()
			c.a.Jmp(done)
		})
	}
	if setLoc {
		c.setG(v, scratchA)
	}
}

// heapBigMake makes a BigInt of one digit on the engine heap, of the unboxed
// Int64 or Uint64 x, its Value in scratchA, at the bump cursor as the heap's
// own allocation does, or goes to full, nothing written, where the block has
// no room. Nothing collects here: the cursor's owner does at a safepoint.
func (c *compiler) heapBigMake(x *ssa.Value, full amd64.Label) {
	c.a.Load(scratchC, regCtx, abi.OffAllocCursor)
	c.a.Load(scratchC, scratchC, 0)
	c.a.Lea(scratchB, scratchC, c.enc.HeapBigSize)
	c.a.Load(scratchA, regCtx, abi.OffAllocLimit)
	c.a.CmpMem(scratchB, scratchA, 0, true)
	c.a.Jcc(amd64.CondA, full)
	c.a.Load(scratchA, regCtx, abi.OffAllocCursor)
	c.a.Store(scratchA, 0, scratchB)
	if w := c.gpr(x, scratchA); w != scratchA {
		c.a.MovRR(scratchA, w)
	}
	if x.Type != ssa.Uint64 {
		// The digit is the magnitude, the sign the head's Aux16.
		c.a.MovRR(scratchB, scratchA)
		c.a.ShiftImm(amd64.Sar, scratchB, 63, true)
		c.a.Op(amd64.Xor, scratchA, scratchB, true)
		c.a.Op(amd64.Sub, scratchA, scratchB, true)
	}
	c.a.Store(scratchC, c.enc.BigDigits, scratchA)
	c.a.StoreImm(scratchC, 8, 0)
	c.movImm(scratchA, numberConst(c.enc.HeapBigHead))
	if x.Type != ssa.Uint64 {
		c.a.OpImm(amd64.And, scratchB, 1<<16, false)
		c.a.Op(amd64.Or, scratchA, scratchB, true)
	}
	c.a.Store(scratchC, 0, scratchA)
	c.ptrToRef(scratchC, scratchC)
	c.movImm(scratchA, c.enc.TagHeapBigInt)
	c.a.Op(amd64.Or, scratchA, scratchC, true)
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
// number are in scratchA and scratchB where it goes to other, if the compile knows the
// number of the layout it compares with (constShapeID), and loaded says they
// are there already: a site's additions, tried in turn, load them once.
func (c *compiler) heapAddAlong(v *ssa.Value, add *ssa.PropertyAdd, loaded bool, other, miss amd64.Label) {
	x := v.Args[1]
	if !loaded {
		c.addrInto(v.Args[0], scratchA)
	}
	after := c.useFlags[v.ID]&afterAddition != 0
	if !after {
		if id := c.constShapeID(add.From); id != 0 {
			if !loaded {
				c.a.LoadU32(scratchB, scratchA, c.enc.HeaderAux32)
			}
			c.a.OpImm(amd64.Cmp, scratchB, int32(id), false)
			c.a.Jcc(amd64.CondNE, other)
		} else {
			c.heapShapeCmp(scratchA, add.From, scratchB, other)
		}
		c.a.TestMem8(scratchA, c.enc.ObjectFlags, c.enc.FlagExtensible)
		c.a.Jcc(amd64.CondE, miss)
	}
	if !add.Define {
		var chainBuf [8]ssa.Holder
		if chain := add.ChainInto(chainBuf[:0]); len(chain) == 0 || !c.chainDep(chain[0]) {
			for _, h := range chain {
				c.objectConst(scratchB, uint64(h.Object))
				c.heapShapeCmp(scratchB, h.Shape, scratchC, miss)
			}
		}
	}
	// Verify target shape has a live recordID before mutating the object.
	nextID := c.constShapeID(add.Next)
	if nextID == 0 {
		c.movImm(scratchC, uint64(add.Next))
		c.a.LoadU32(scratchC, scratchC, c.enc.ShapeRecordID)
		c.a.Op(amd64.Test, scratchC, scratchC, false)
		c.a.Jcc(amd64.CondE, miss)
		c.a.MovQToX(xScratch0, scratchC) // keep nextRecordID in xScratch0
	}
	roomCall := v.RoomCall() && v.RoomAdd(add) && c.enc.CallGo != 0
	var full, done amd64.Label
	if roomCall {
		full, done = c.a.NewLabel(), c.a.NewLabel()
		c.addCold(amd64Cold{kind: amd64ColdAddRoom, l0: full, l1: done, l2: c.stubLabel(v.State, exitKind(v.Aux)), v: v, add: add})
	} else {
		full = miss
	}
	noRef, told := c.plainStore(x), after || c.isTold(v.Args[0])
	inside := c.insideAdd(add) && add.Slot < 255
	if inside {
		// Every object of add.From holds its properties inline (never out-of-line
		// PropStore): check InlineCap >= add.Slot (which also guarantees Vals != 0).
		c.a.LoadU8(scratchB, scratchA, c.enc.ObjInlineCap)
		c.a.OpImm(amd64.Cmp, scratchB, int32(add.Slot), false)
		c.a.Jcc(amd64.CondB, full)
		c.movImm(scratchC, uint64(add.Slot))
		c.a.Store8(scratchA, c.enc.ObjValn, scratchC)
		if nextID != 0 {
			c.movImm(scratchC, uint64(nextID))
		} else {
			c.a.MovQFromX(scratchC, xScratch0)
		}
		c.a.Store32(scratchA, c.enc.HeaderAux32, scratchC)
		var w amd64.Reg
		if remat(x) && !c.held(x, v) {
			c.materialize(x, scratchC)
			w = scratchC
		} else {
			w = c.gpr(x, scratchC)
		}
		c.a.Store(scratchA, c.enc.ObjectRoom+(add.Slot-1)*c.enc.ValueSize, w)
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
		c.a.LoadU32(scratchB, scratchA, c.enc.ObjVals)
		c.a.Op(amd64.Test, scratchB, scratchB, false)
		c.a.Jcc(amd64.CondE, full)
		// Check inline (Valn != 255) vs out-of-line PropStore (Valn == 255).
		ool, haveSlot := c.a.NewLabel(), c.a.NewLabel()
		c.a.LoadU8(scratchB, scratchA, c.enc.ObjValn)
		c.a.OpImm(amd64.Cmp, scratchB, 255, false)
		c.a.Jcc(amd64.CondE, ool)
		// Inline: Valn < InlineCap (and Valn < 254 so Valn+1 != 255).
		c.a.LoadU8(scratchC, scratchA, c.enc.ObjInlineCap)
		c.a.Op(amd64.Cmp, scratchB, scratchC, false)
		c.a.Jcc(amd64.CondAE, full)
		c.a.Lea32(scratchC, scratchB, 1)
		c.a.Store8(scratchA, c.enc.ObjValn, scratchC)
		c.a.Jmp(haveSlot)
		c.a.Bind(ool)
		c.heapObjPropsPtr(scratchB, scratchA)
		c.a.LoadU32(scratchC, scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen)
		c.a.CmpMem(scratchC, scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap, false)
		c.a.Jcc(amd64.CondAE, full)
		c.a.Lea32(scratchC, scratchC, 1)
		c.a.Store32(scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchC)
		c.a.Lea32(scratchB, scratchC, -1) // scratchB = oldLen (slot index)
		c.a.Bind(haveSlot)
		// Commit new shape recordID and store the new property value.
		if nextID != 0 {
			c.movImm(scratchC, uint64(nextID))
		} else {
			c.a.MovQFromX(scratchC, xScratch0)
		}
		c.a.Store32(scratchA, c.enc.HeaderAux32, scratchC)
		if !noRef || !told {
			c.a.MovQToX(xScratch1, scratchB) // keep oldLen (slot index) in xScratch1
		}
		if told {
			c.checkTold()
		} else {
			logged := c.a.NewLabel()
			c.a.TestMem8(scratchA, c.enc.HeaderFlags, c.enc.FlagLogged)
			c.a.Jcc(amd64.CondNE, logged)
			c.heapLayoutBarrier(true)
			c.a.MovQFromX(scratchB, xScratch1)
			c.a.Bind(logged)
		}
		c.heapObjPropsPtr(scratchC, scratchA)
		c.a.LeaIdx(scratchA, scratchC, scratchB, 8, 0)
		var w amd64.Reg
		if remat(x) && !c.held(x, v) {
			c.materialize(x, scratchC)
			w = scratchC
		} else {
			w = c.gpr(x, scratchC)
		}
		c.a.Store(scratchA, 0, w)
		if noRef {
			c.checkPlain(x, w)
		} else {
			// The slot's index is in xScratch1 still.
			barDone := c.a.NewLabel()
			c.a.MovRR(scratchB, w)
			c.a.ShiftImm(amd64.Shr, scratchB, 48, true)
			c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.HeapRefPrefix), false)
			c.a.Jcc(amd64.CondNE, barDone)
			c.addrInto(v.Args[0], scratchA)
			c.heapPropBarrierAt(-1)
			c.a.Bind(barDone)
		}
	}
	if roomCall {
		c.a.Bind(done)
	}
}

// addRoom is the cold path of heapAddAlong where the object has no room left
// for the addition: it calls Go (ssa.GoAddProp) to grow the property storage
// and add along add.Next, or leaves at stub if Go refuses.
func (c *compiler) addRoom(v *ssa.Value, add *ssa.PropertyAdd, stub amd64.Label) {
	recv := v.Args[0]
	if recv.Op == ssa.OpObjectOf {
		recv = recv.Args[0]
	}
	st, written := c.goState(uint64(ssa.GoAddProp)|uint64(v.NameKey())<<abi.GoOpIndexShift, 0, v, []*ssa.Value{recv, v.Args[1], v.Args[1]})
	st.Args[2], written[2] = abi.GoCallArg{Kind: abi.GoArgConst, Word: uint64(add.Next)}, false
	if recv.Type == ssa.Ptr {
		// An address, which is written as the object's value below.
		st.Args[0], written[0] = abi.GoCallArg{}, true
	}
	if written[1] {
		x := v.Args[1]
		var w amd64.Reg
		if remat(x) && !c.held(x, v) {
			c.materialize(x, scratchA)
			w = scratchA
		} else {
			w = c.gpr(x, scratchA)
		}
		c.a.Store(regCtx, abi.OffGoArgs+goArgSize+goArgNum, w)
	}
	if written[0] {
		c.storeGoArgAddr(0, v.Args[0], scratchC)
	}
	c.goCalling(st, &stub)
}

// heapPropStore stores a single 8-byte Value into a property, global binding,
// or upvalue cell under EngineHeap and runs the StickyImmix write barrier.
func (c *compiler) heapPropStore(v *ssa.Value, guard guardTo) {
	var miss amd64.Label
	if v.Type == ssa.Bool {
		miss = c.a.NewLabel()
		if o := v.Args[0]; o.Op == ssa.OpObjectOf && o.Index == ssa.ObjectOfTry {
			r := c.addr(o, scratchB)
			c.a.Op(amd64.Test, r, r, true)
			c.a.Jcc(amd64.CondE, miss)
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
			c.a.Jmp(added)
			c.a.Bind(next)
			loaded = !again && c.constShapeID(add.From) != 0
		}
		c.a.Bind(end)
		if definesOnly(v) {
			// A literal's field: added so, or by Go -- on the branch its
			// result controls, where it has one.
			if v.Type == ssa.Bool {
				c.a.Jmp(miss)
				c.a.Bind(added)
				c.propStored(v, miss)
				return
			}
			c.a.Jmp(c.stubLabel(v.State, exitKind(v.Aux)))
			c.a.Bind(added)
			return
		}
	}
	loadVal := func() amd64.Reg {
		if remat(x) && !c.held(x, v) {
			c.materialize(x, scratchC)
			return scratchC
		}
		return c.gpr(x, scratchC)
	}
	noRef := c.plainStore(x)
	switch {
	case v.Upvalue:
		r := c.gpr(v.Args[0], scratchA)
		w := loadVal()
		c.a.Store(r, 0, w)
		if noRef {
			c.checkPlain(x, w)
		} else {
			if r != scratchA {
				c.a.MovRR(scratchA, r)
			}
			// If writing a heap Ref to a closed upvalue cell (slot outside heapStack),
			// run the StickyImmix object barrier on the enclosing CellHeader.
			done, barrier := c.a.NewLabel(), c.a.NewLabel()
			c.a.MovRR(scratchB, w)
			c.a.ShiftImm(amd64.Shr, scratchB, 48, true)
			c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.HeapRefPrefix), false)
			c.a.Jcc(amd64.CondNE, done)
			c.a.Load(scratchB, regCtx, abi.OffStackBase)
			c.a.Op(amd64.Cmp, scratchA, scratchB, true)
			c.a.Jcc(amd64.CondB, barrier)
			c.a.Load(scratchC, regCtx, abi.OffStackEnd)
			c.a.LeaIdx(scratchB, scratchB, scratchC, 8, 0)
			c.a.Op(amd64.Cmp, scratchA, scratchB, true)
			c.a.Jcc(amd64.CondB, done)
			c.a.Bind(barrier)
			c.a.OpImm(amd64.Sub, scratchA, c.enc.CellValue, true)
			c.a.TestMem8(scratchA, c.enc.HeaderFlags, c.enc.FlagLogged)
			c.a.Jcc(amd64.CondNE, done)
			c.ptrToRef(scratchC, scratchA)
			c.heapRememberObj()
			c.a.Bind(done)
		}
	case v.Global:
		// Through the register the cell's address is in, which its loads go
		// through too: a processor that hands a load the word of a store just
		// before it knows the two by their register and displacement.
		r := c.gpr(v.Args[0], scratchA)
		cell := v.Args[0]
		if cell.Op == ssa.OpGlobalCell && cell.Epoch != 0 {
			// Writable while the count the cell's guard checked is the
			// same: what changes it may run between the two only by a
			// call, past which the cell is found anew.
			if !noRef {
				c.movImm(scratchB, cell.Const.Bits)
				c.a.MovQToX(xScratch2, scratchB)
			}
			w := loadVal()
			c.a.Store(r, 0, w)
			if noRef {
				c.checkPlain(x, w)
			} else {
				c.a.MovQFromX(scratchA, xScratch2)
				c.heapPropBarrier(refA, w, int32(cell.Index), 0)
			}
			break
		}
		switch cell.Op {
		case ssa.OpGlobalCell:
			c.a.Load(scratchB, regCtx, abi.OffGlobal)
		case ssa.OpLexCell:
			c.a.Load(scratchB, regCtx, abi.OffGlobalLex)
		case ssa.OpBindingCell:
			c.movImm(scratchB, cell.Const.Bits)
		default:
			panic("mir: a global binding's write of no binding's cell")
		}
		if !noRef {
			c.a.MovQToX(xScratch2, scratchB) // save ownerRef across shape/flag check
		}
		c.refToPtr(scratchB, refB)
		c.a.LoadU32(scratchB, scratchB, c.enc.HeaderAux32)
		noSh := c.a.NewLabel()
		c.heapShapePtr(scratchB, scratchB, scratchC, noSh)
		c.a.Load(scratchB, scratchB, c.enc.ShapeKeys)
		c.a.LoadU8(scratchB, scratchB, int32(cell.Index)*c.enc.KeySize+c.enc.PropertyFlags)
		c.a.OpImm(amd64.And, scratchB, int32(c.enc.PropNotWritable), false)
		c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.PropWritable), false)
		guard.jump(amd64.CondNE)
		w := loadVal()
		c.a.Store(r, 0, w)
		if noRef {
			c.checkPlain(x, w)
		} else {
			c.a.MovQFromX(scratchA, xScratch2)
			c.heapPropBarrier(refA, w, int32(cell.Index), 0)
		}
		done := c.a.NewLabel()
		c.a.Jmp(done)
		c.a.Bind(noSh)
		c.a.Op(amd64.Xor, scratchB, scratchB, false)
		guard.jump(amd64.CondE)
		c.a.Bind(done)
	default:
		mono := fixedPropertyWrite(v)
		inside := mono && c.insideDep(uintptr(v.Const.Bits))
		var base amd64.Reg
		var disp int32
		if v.Type == ssa.Bool {
			base, disp = c.property(v, guardLabel(c, miss))
		} else {
			base, disp = c.property(v, guard)
		}
		// Store the integer's double straight from the FP register.
		if noRef && !c.enc.CheckRefs && c.isLazy(x) {
			if n := i32Boxed(x); n != nil {
				c.intToF64(xScratch0, c.gpr(n, scratchC), false)
				c.a.StoreSD(base, disp, xScratch0)
				break
			}
		}
		w := loadVal()
		if noRef {
			c.a.Store(base, disp, w)
			c.checkPlain(x, w)
			break
		}
		if inside {
			// The base is the owner and disp = ObjectRoom + slot*8.
			c.a.Store(base, disp, w)
			tell, done := c.a.NewLabel(), c.a.NewLabel()
			// A young or already remembered owner needs no barrier,
			// whatever word the store put in it.
			c.a.TestMem8(base, c.enc.HeaderFlags, c.enc.FlagLogged)
			c.a.Jcc(amd64.CondE, tell)
			c.addCold(amd64Cold{kind: amd64ColdInlineBarrier, r: w, i0: int32(base), l0: tell, l1: done})
			c.a.Bind(done)
			break
		}
		if mono {
			// Known fixed slot index v.Index: no need to compute slotAddr - valsPtr.
			c.a.Store(scratchA, disp, w)
			done := c.a.NewLabel()
			c.a.MovRR(scratchB, w)
			c.a.ShiftImm(amd64.Shr, scratchB, 48, true)
			c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.HeapRefPrefix), false)
			c.a.Jcc(amd64.CondNE, done)
			c.addrInto(v.Args[0], scratchA)
			c.heapPropBarrierAt(int32(v.Index))
			c.a.Bind(done)
			break
		}
		if disp != 0 {
			c.a.Lea(scratchA, scratchA, disp)
		}
		c.a.Store(scratchA, 0, w)
		// Fast check before computing slot index: skip barrier unless HeapRef.
		done := c.a.NewLabel()
		c.a.MovRR(scratchB, w)
		c.a.ShiftImm(amd64.Shr, scratchB, 48, true)
		c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.HeapRefPrefix), false)
		c.a.Jcc(amd64.CondNE, done)
		// Compute slot index = (slotAddr - valsPtr) >> 3 for carded PropStore.
		c.a.MovQToX(xScratch0, scratchA) // save slotAddr
		c.addrInto(v.Args[0], scratchA)
		c.heapObjPropsPtr(scratchB, scratchA)
		c.a.MovQFromX(scratchC, xScratch0)
		c.a.Op(amd64.Sub, scratchC, scratchB, true)
		c.a.ShiftImm(amd64.Shr, scratchC, 3, true)
		c.a.MovQToX(xScratch1, scratchC)
		c.heapPropBarrierAt(-1)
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
func (c *compiler) propStored(v *ssa.Value, miss amd64.Label) {
	stored := c.a.NewLabel()
	c.a.Op(amd64.Xor, scratchA, scratchA, false)
	c.setG(v, scratchA)
	c.a.Bind(stored)
	c.addCold(amd64Cold{kind: amd64ColdPropMissBool, l0: miss, l1: stored, v: v})
}

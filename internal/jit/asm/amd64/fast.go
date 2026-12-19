package amd64

import "encoding/binary"

// The common forms' encoders: an instruction's bytes written into the
// buffer's room at once (room), where emit and its kin appended them one
// at a time, each append its own check of the room and store of the
// length. The baseline tier (internal/jit/baseline) emits most of its
// code by these forms, and an append a byte had been half of its
// compile's time in this package.

// room is the buffer's room past its length, at least 16 bytes: an
// instruction's longest, its prefixes, opcode, ModRM, SIB, displacement
// and immediate. The caller writes the instruction there and lengthens
// the buffer by what it wrote (grown).
func (a *Asm) room() []byte {
	n := len(a.buf)
	if cap(a.buf)-n < 16 {
		b := make([]byte, n, 2*cap(a.buf)+64)
		copy(b, a.buf)
		a.buf = b
	}
	return a.buf[n : n+16]
}

// grown lengthens the buffer by the n bytes written into its room.
func (a *Asm) grown(n int) { a.buf = a.buf[:len(a.buf)+n] }

// rexOf is the REX prefix of w, reg and base, 0 where none is needed
// (and force does not ask for one).
func rexOf(w bool, reg, base byte, force bool) byte {
	v := byte(0x40) | (reg&8)>>1 | (base&8)>>3
	if w {
		v |= 8
	}
	if v == 0x40 && !force {
		return 0
	}
	return v
}

// memAt writes ModRM (and SIB) and the displacement of [base + disp] with
// reg into b at i, and reports where it ends. b has six bytes from i, the
// most it writes, whatever it writes.
func memAt(b []byte, i int, reg byte, base Reg, disp int32) int {
	p := b[i : i+6]
	m := (reg&7)<<3 | byte(base)&7
	if disp == int32(int8(disp)) {
		if base&7 != 4 {
			p[0] = 0x40 | m
			p[1] = byte(disp)
			return i + 2
		}
		p[0] = 0x40 | m
		p[1] = 0x24
		p[2] = byte(disp)
		return i + 3
	}
	if base&7 != 4 {
		p[0] = 0x80 | m
		binary.LittleEndian.PutUint32(p[1:], uint32(disp))
		return i + 5
	}
	p[0] = 0x80 | m
	p[1] = 0x24
	binary.LittleEndian.PutUint32(p[2:], uint32(disp))
	return i + 6
}

// mem1 is an instruction of one opcode byte on [base + disp] with reg,
// after a prefix where pfx is not 0.
func (a *Asm) mem1(pfx byte, w bool, op, reg byte, base Reg, disp int32, force bool) {
	b := a.room()
	i := 0
	if pfx != 0 {
		b[0] = pfx
		i = 1
	}
	if r := rexOf(w, reg, byte(base), force); r != 0 {
		b[i] = r
		i++
	}
	b[i] = op
	a.grown(memAt(b, i+1, reg, base, disp))
}

// memW is mem1 of a 64-bit operation with no prefix: REX.W always, so
// the branches mem1 takes on its prefix and REX made none, the common form
// -- a frame slot's load or store, an object's field -- written in one
// pass.
func (a *Asm) memW(op, reg byte, base Reg, disp int32) {
	n := len(a.buf)
	if cap(a.buf)-n < 16 {
		a.room()
	}
	b := a.buf[n : n+16]
	b[0] = 0x48 | (reg&8)>>1 | (byte(base)&8)>>3
	b[1] = op
	m := (reg&7)<<3 | byte(base)&7
	if disp == int32(int8(disp)) {
		if base&7 != 4 {
			b[2] = 0x40 | m
			b[3] = byte(disp)
			a.buf = a.buf[:n+4]
			return
		}
		b[2] = 0x40 | m
		b[3] = 0x24
		b[4] = byte(disp)
		a.buf = a.buf[:n+5]
		return
	}
	if base&7 != 4 {
		b[2] = 0x80 | m
		binary.LittleEndian.PutUint32(b[3:], uint32(disp))
		a.buf = a.buf[:n+7]
		return
	}
	b[2] = 0x80 | m
	b[3] = 0x24
	binary.LittleEndian.PutUint32(b[4:], uint32(disp))
	a.buf = a.buf[:n+8]
}

// mem2 is mem1 of a two-byte opcode, 0x0F op.
func (a *Asm) mem2(pfx byte, w bool, op, reg byte, base Reg, disp int32) {
	b := a.room()
	i := 0
	if pfx != 0 {
		b[0] = pfx
		i = 1
	}
	if r := rexOf(w, reg, byte(base), false); r != 0 {
		b[i] = r
		i++
	}
	b[i], b[i+1] = 0x0F, op
	a.grown(memAt(b, i+2, reg, base, disp))
}

// rr1 is an instruction of one opcode byte on two registers, reg and rm,
// after a prefix where pfx is not 0.
func (a *Asm) rr1(pfx byte, w bool, op, reg, rm byte) {
	b := a.room()
	i := 0
	if pfx != 0 {
		b[0] = pfx
		i = 1
	}
	if r := rexOf(w, reg, rm, false); r != 0 {
		b[i] = r
		i++
	}
	b[i], b[i+1] = op, 0xC0|(reg&7)<<3|rm&7
	a.grown(i + 2)
}

// rr2 is rr1 of a two-byte opcode, 0x0F op.
func (a *Asm) rr2(pfx byte, w bool, op, reg, rm byte) {
	b := a.room()
	i := 0
	if pfx != 0 {
		b[0] = pfx
		i = 1
	}
	if r := rexOf(w, reg, rm, false); r != 0 {
		b[i] = r
		i++
	}
	b[i], b[i+1], b[i+2] = 0x0F, op, 0xC0|(reg&7)<<3|rm&7
	a.grown(i + 3)
}

// idxAt writes ModRM, SIB and the displacement of [base + index*scale +
// disp] with reg into b at i, as modrmIdx emits them, and reports where
// they end.
func idxAt(b []byte, i int, reg byte, base, index Reg, scale uint8, disp int32) int {
	var ss byte
	switch scale {
	case 2:
		ss = 1
	case 4:
		ss = 2
	case 8:
		ss = 3
	}
	b[i+1] = ss<<6 | byte(index&7)<<3 | byte(base&7)
	m := (reg&7)<<3 | 4
	switch {
	case disp == 0 && base&7 != 5:
		b[i] = m
		return i + 2
	case disp == int32(int8(disp)):
		b[i], b[i+2] = 0x40|m, byte(disp)
		return i + 3
	}
	b[i] = 0x80 | m
	binary.LittleEndian.PutUint32(b[i+2:], uint32(disp))
	return i + 6
}

// idx1 is an instruction of one opcode byte on [base + index*scale +
// disp] with reg: rexX, the opcode and modrmIdx written at once.
func (a *Asm) idx1(w bool, op, reg byte, base, index Reg, scale uint8, disp int32) {
	b := a.room()
	i := 0
	v := byte(0x40) | (reg&8)>>1 | byte(index&8)>>2 | byte(base&8)>>3
	if w {
		v |= 8
	}
	if v != 0x40 {
		b[0] = v
		i = 1
	}
	b[i] = op
	a.grown(idxAt(b, i+1, reg, base, index, scale, disp))
}

// memImm8 is mem1 of a 64-bit operation (REX.W) with a byte's
// immediate after the operand, sign-extended: a compare or an
// arithmetic's group 1 (0x83) on memory.
func (a *Asm) memImm8(op, reg byte, base Reg, disp int32, imm byte) {
	b := a.room()
	b[0] = 0x48 | (reg&8)>>1 | (byte(base)&8)>>3
	b[1] = op
	i := memAt(b, 2, reg, base, disp)
	b[i] = imm
	a.grown(i + 1)
}

// memImm32 is mem1 of a 64-bit operation (REX.W) with a 32-bit immediate
// after the operand: StoreImm and AddMemImm.
func (a *Asm) memImm32(op, reg byte, base Reg, disp, imm int32) {
	b := a.room()
	b[0] = 0x48 | (reg&8)>>1 | (byte(base)&8)>>3
	b[1] = op
	i := memAt(b, 2, reg, base, disp)
	binary.LittleEndian.PutUint32(b[i:], uint32(imm))
	a.grown(i + 4)
}

// ensureBytes is room for need bytes, a fused sequence's longer than
// room's sixteen: the buffer made again in the Go heap where it has less,
// as room makes it (OutgrewRoom). It returns the buffer's length, where
// the caller writes and lengthens it from.
func (a *Asm) ensureBytes(need int) int {
	n := len(a.buf)
	if cap(a.buf)-n < need {
		b := make([]byte, n, max(2*cap(a.buf)+64, n+need))
		copy(b, a.buf)
		a.buf = b
	}
	return n
}

// putJmpMemRDI writes JmpMem(RDI, off)'s bytes into b at i -- FF /4 on
// [RDI + off], which needs no REX, with a byte's displacement where off
// fits one -- and reports where they end. b has six bytes from i.
func putJmpMemRDI(b []byte, i int, off int32) int {
	if off == int32(int8(off)) {
		b[i], b[i+1], b[i+2] = 0xFF, 0x67, byte(off)
		return i + 3
	}
	b[i], b[i+1] = 0xFF, 0xA7
	binary.LittleEndian.PutUint32(b[i+2:], uint32(off))
	return i + 6
}

// EmitStubMiss emits what MovImm(RCX, uint64(imm)) and then JmpMem(RDI,
// ctxOff) do, byte for byte, written at once: a MOV of imm's 32 bits,
// which zero-extend, and the jump through the word at ctxOff.
func (a *Asm) EmitStubMiss(imm uint32, ctxOff int32) {
	n := a.ensureBytes(16)
	b := a.buf[n : n+16]
	b[0] = 0xB9
	binary.LittleEndian.PutUint32(b[1:], imm)
	a.buf = a.buf[:n+putJmpMemRDI(b, 5, ctxOff)]
}

// EmitStubLink emits what LeaLabel(R14, back) and then JmpMem(RDI, ctxOff)
// do, byte for byte and with LeaLabel's fixup, written at once.
func (a *Asm) EmitStubLink(back Label, ctxOff int32) {
	n := a.ensureBytes(16)
	b := a.buf[n : n+16]
	b[0], b[1], b[2] = 0x4C, 0x8D, 0x35
	end := putJmpMemRDI(b, 7, ctxOff)
	a.buf = a.buf[:n+end]
	if a.Sized {
		if p := a.labels[back].pos; p >= 0 {
			binary.LittleEndian.PutUint32(b[3:], uint32(p-int32(n+7)))
			return
		}
	}
	b[3], b[4], b[5], b[6] = 0, 0, 0, 0
	a.fixAt(back, fixLea, 0, n+3)
}

// EmitStubImm emits what MovImm(RAX, uint64(imm)), LeaLabel(R14, back)
// and JmpMem(RDI, ctxOff) do, in that order, byte for byte and with
// LeaLabel's fixup, written at once.
func (a *Asm) EmitStubImm(imm uint32, back Label, ctxOff int32) {
	n := a.ensureBytes(24)
	b := a.buf[n : n+24]
	b[0] = 0xB8
	binary.LittleEndian.PutUint32(b[1:], imm)
	b[5], b[6], b[7] = 0x4C, 0x8D, 0x35
	end := putJmpMemRDI(b, 12, ctxOff)
	a.buf = a.buf[:n+end]
	if a.Sized {
		if p := a.labels[back].pos; p >= 0 {
			binary.LittleEndian.PutUint32(b[8:], uint32(p-int32(n+12)))
			return
		}
	}
	b[8], b[9], b[10], b[11] = 0, 0, 0, 0
	a.fixAt(back, fixLea, 0, n+8)
}

// EmitRoutine2 emits what LeaLabel(R14, l1), LeaLabel(RAX, l2) and
// JmpMem(RDI, ctxOff) do, in that order, byte for byte and with their
// fixups, l1's then l2's, written at once.
func (a *Asm) EmitRoutine2(l1, l2 Label, ctxOff int32) {
	n := a.ensureBytes(24)
	b := a.buf[n : n+24]
	b[0], b[1], b[2] = 0x4C, 0x8D, 0x35
	b[7], b[8], b[9] = 0x48, 0x8D, 0x05
	end := putJmpMemRDI(b, 14, ctxOff)
	a.buf = a.buf[:n+end]
	if a.Sized {
		if p := a.labels[l1].pos; p >= 0 {
			binary.LittleEndian.PutUint32(b[3:], uint32(p-int32(n+7)))
		} else {
			b[3], b[4], b[5], b[6] = 0, 0, 0, 0
			a.fixAt(l1, fixLea, 0, n+3)
		}
		if p := a.labels[l2].pos; p >= 0 {
			binary.LittleEndian.PutUint32(b[10:], uint32(p-int32(n+14)))
		} else {
			b[10], b[11], b[12], b[13] = 0, 0, 0, 0
			a.fixAt(l2, fixLea, 0, n+10)
		}
		return
	}
	b[3], b[4], b[5], b[6] = 0, 0, 0, 0
	b[10], b[11], b[12], b[13] = 0, 0, 0, 0
	a.fixAt(l1, fixLea, 0, n+3)
	a.fixAt(l2, fixLea, 0, n+10)
}

// EmitStubStoreAt emits what Lea(RAX, RAX, 8), CmpMem(R8, RAX, 0, true),
// Jcc(CondE, back), MovRR(RCX, R8), LeaLabel(R14, back) and JmpMem(RDI,
// ctxOff) do, in that order, byte for byte, resolving back immediately in
// Sized mode when already bound.
func (a *Asm) EmitStubStoreAt(back Label, ctxOff int32) {
	n := a.ensureBytes(32)
	b := a.buf[n : n+32]
	// lea rax, [rax+8]
	b[0], b[1], b[2], b[3] = 0x48, 0x8D, 0x40, 0x08
	// cmp r8, [rax+0]
	b[4], b[5], b[6], b[7] = 0x4C, 0x3B, 0x40, 0x00
	i := 8
	p := int32(-1)
	if a.Sized {
		p = a.labels[back].pos
	}
	if p >= 0 {
		if d := int(p) - (n + 10); d >= -128 {
			b[8], b[9] = 0x74, byte(int8(d))
			i = 10
		} else {
			b[8], b[9] = 0x0F, 0x84
			binary.LittleEndian.PutUint32(b[10:], uint32(int32(int(p)-(n+14))))
			i = 14
		}
	} else {
		b[8], b[9], b[10], b[11], b[12], b[13] = 0x0F, 0x84, 0, 0, 0, 0
		if a.JumpLog != nil {
			a.branch(n+8, back)
		}
		if a.Sized {
			a.fixAt(back, fixJcc32, 0, n+10)
		} else {
			a.fixAt(back, fixJcc, 0, n+10)
		}
		i = 14
	}
	// mov rcx, r8
	b[i], b[i+1], b[i+2] = 0x4C, 0x89, 0xC1
	// lea r14, [rip+back]
	b[i+3], b[i+4], b[i+5] = 0x4C, 0x8D, 0x35
	if p >= 0 {
		binary.LittleEndian.PutUint32(b[i+6:], uint32(p-int32(n+i+10)))
	} else {
		b[i+6], b[i+7], b[i+8], b[i+9] = 0, 0, 0, 0
		a.fixAt(back, fixLea, 0, n+i+6)
	}
	end := putJmpMemRDI(b, i+10, ctxOff)
	a.buf = a.buf[:n+end]
}

// EmitStoreNumPtr emits what Store(R12, off, R9), Op(Test, R10, R10,
// false), Jcc(CondNE, marking), Store(R12, off+8, R8) and Bind(done) do,
// in that order, byte for byte and with the Jcc's fixup, written at once.
// It is for Sized code, with marking not yet bound: the Jcc is the 32-bit
// one Sized code makes to an unbound label (fixJcc32), where a label
// bound within a byte's reach behind would have made it two bytes, and
// code not Sized one Finish may shorten.
func (a *Asm) EmitStoreNumPtr(off int32, marking, done Label) {
	n := a.ensureBytes(32)
	b := a.buf[n : n+32]
	i := 0
	if off == int32(int8(off)) {
		b[0], b[1], b[2], b[3], b[4] = 0x4D, 0x89, 0x4C, 0x24, byte(off)
		i = 5
	} else {
		b[0], b[1], b[2], b[3] = 0x4D, 0x89, 0x8C, 0x24
		binary.LittleEndian.PutUint32(b[4:], uint32(off))
		i = 8
	}
	b[i], b[i+1], b[i+2] = 0x45, 0x85, 0xD2
	b[i+3], b[i+4] = 0x0F, 0x85
	b[i+5], b[i+6], b[i+7], b[i+8] = 0, 0, 0, 0
	jAt := n + i + 5
	i += 9
	off8 := off + 8
	if off8 == int32(int8(off8)) {
		b[i], b[i+1], b[i+2], b[i+3], b[i+4] = 0x4D, 0x89, 0x44, 0x24, byte(off8)
		i += 5
	} else {
		b[i], b[i+1], b[i+2], b[i+3] = 0x4D, 0x89, 0x84, 0x24
		binary.LittleEndian.PutUint32(b[i+4:], uint32(off8))
		i += 8
	}
	a.buf = a.buf[:n+i]
	if a.JumpLog != nil {
		a.branch(jAt-2, marking)
	}
	a.fixAt(marking, fixJcc32, 0, jAt)
	a.Bind(done)
}

// EmitArith emits SSEOp(MovAPD, 0, xb), SSEOp(op, 0, xc), and SSEOp(MovAPD,
// xa, 0) in a single buffer room check (max 15 bytes) for AddSD, SubSD, MulSD,
// or DivSD.
func (a *Asm) EmitArith(op SSE, xa, xb, xc XReg) {
	b := a.room()
	b[0] = 0x66
	i := 1
	if xb >= 8 {
		b[1] = 0x41
		i = 2
	}
	b[i], b[i+1], b[i+2] = 0x0F, byte(MovAPD), 0xC0|byte(xb)&7
	i += 3
	b[i] = 0xF2
	i++
	if xc >= 8 {
		b[i] = 0x41
		i++
	}
	b[i], b[i+1], b[i+2] = 0x0F, byte(op), 0xC0|byte(xc)&7
	i += 3
	b[i] = 0x66
	i++
	if xa >= 8 {
		b[i] = 0x44
		i++
	}
	b[i], b[i+1], b[i+2] = 0x0F, byte(MovAPD), 0xC0|(byte(xa)&7)<<3
	a.grown(i + 3)
}

// EmitEntry emits what MovImm(RBX, uint64(imm)), LeaLabel(RCX, pcLab), and
// Jmp(load) do, in that order, byte for byte, resolving already-bound labels
// eagerly in Sized mode in a single buffer room check.
func (a *Asm) EmitEntry(imm uint32, pcLab, load Label) {
	n := a.ensureBytes(20)
	b := a.buf[n : n+20]
	// mov ebx, imm
	b[0] = 0xBB
	binary.LittleEndian.PutUint32(b[1:], imm)
	// lea rcx, [rip + pcLab]
	b[5], b[6], b[7] = 0x48, 0x8D, 0x0D
	if a.Sized {
		if p := a.labels[pcLab].pos; p >= 0 {
			binary.LittleEndian.PutUint32(b[8:], uint32(p-int32(n+12)))
		} else {
			b[8], b[9], b[10], b[11] = 0, 0, 0, 0
			a.fixAt(pcLab, fixLea, 0, n+8)
		}
		if p := int(a.labels[load].pos); p >= 0 {
			if d := p - (n + 14); d >= -128 {
				b[12], b[13] = 0xEB, byte(int8(d))
				a.buf = a.buf[:n+14]
				return
			}
			b[12] = 0xE9
			binary.LittleEndian.PutUint32(b[13:], uint32(int32(p-(n+17))))
			a.buf = a.buf[:n+17]
			return
		}
		b[12], b[13], b[14], b[15], b[16] = 0xE9, 0, 0, 0, 0
		a.buf = a.buf[:n+17]
		a.fixAt(load, fixJmp32, 0, n+13)
		return
	}
	b[8], b[9], b[10], b[11] = 0, 0, 0, 0
	b[12], b[13], b[14], b[15], b[16] = 0xE9, 0, 0, 0, 0
	a.buf = a.buf[:n+17]
	a.fixAt(pcLab, fixLea, 0, n+8)
	a.fixAt(load, fixJmp, 0, n+13)
}

// EmitLoader emits what CmpMem(R10, R12, off, true), Jcc(CondBE, fail),
// LoadSD(x, R12, off), and either JmpMem(RDI, ctxOff) (when ctxOff >= 0) or
// Jmp(next) (when ctxOff < 0) do, byte for byte, in a single buffer room check.
func (a *Asm) EmitLoader(x XReg, off int32, fail, next Label, ctxOff int32) {
	n := a.ensureBytes(32)
	b := a.buf[n : n+32]
	// cmp r10, [r12 + off]
	i := 0
	if off == int32(int8(off)) {
		b[0], b[1], b[2], b[3], b[4] = 0x4D, 0x3B, 0x54, 0x24, byte(off)
		i = 5
	} else {
		b[0], b[1], b[2], b[3] = 0x4D, 0x3B, 0x94, 0x24
		binary.LittleEndian.PutUint32(b[4:], uint32(off))
		i = 8
	}
	// jbe fail
	if a.Sized {
		if p := int(a.labels[fail].pos); p >= 0 {
			if d := p - (n + i + 2); d >= -128 {
				b[i], b[i+1] = 0x76, byte(int8(d))
				i += 2
			} else {
				b[i], b[i+1] = 0x0F, 0x86
				binary.LittleEndian.PutUint32(b[i+2:], uint32(int32(p-(n+i+6))))
				i += 6
			}
		} else {
			b[i], b[i+1], b[i+2], b[i+3], b[i+4], b[i+5] = 0x0F, 0x86, 0, 0, 0, 0
			a.fixAt(fail, fixJcc32, 0, n+i+2)
			i += 6
		}
	} else {
		b[i], b[i+1], b[i+2], b[i+3], b[i+4], b[i+5] = 0x0F, 0x86, 0, 0, 0, 0
		a.fixAt(fail, fixJcc, 0, n+i+2)
		i += 6
	}
	// movsd x, [r12 + off]
	b[i] = 0xF2
	b[i+1] = 0x41 | (byte(x)&8)>>1
	b[i+2], b[i+3] = 0x0F, 0x10
	m := (byte(x)&7)<<3 | 4
	if off == int32(int8(off)) {
		b[i+4], b[i+5], b[i+6] = 0x40|m, 0x24, byte(off)
		i += 7
	} else {
		b[i+4], b[i+5] = 0x80|m, 0x24
		binary.LittleEndian.PutUint32(b[i+6:], uint32(off))
		i += 10
	}
	// jmp [rdi + ctxOff] or jmp next
	if ctxOff >= 0 {
		end := putJmpMemRDI(b, i, ctxOff)
		a.buf = a.buf[:n+end]
		return
	}
	if a.Sized {
		if p := int(a.labels[next].pos); p >= 0 {
			if d := p - (n + i + 2); d >= -128 {
				b[i], b[i+1] = 0xEB, byte(int8(d))
				a.buf = a.buf[:n+i+2]
				return
			}
			b[i] = 0xE9
			binary.LittleEndian.PutUint32(b[i+1:], uint32(int32(p-(n+i+5))))
			a.buf = a.buf[:n+i+5]
			return
		}
		b[i], b[i+1], b[i+2], b[i+3], b[i+4] = 0xE9, 0, 0, 0, 0
		a.buf = a.buf[:n+i+5]
		a.fixAt(next, fixJmp32, 0, n+i+1)
		return
	}
	b[i], b[i+1], b[i+2], b[i+3], b[i+4] = 0xE9, 0, 0, 0, 0
	a.buf = a.buf[:n+i+5]
	a.fixAt(next, fixJmp, 0, n+i+1)
}

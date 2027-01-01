package amd64

// Indexed addressing, [base + index*scale + disp], which the register
// interpreter's native handlers use (internal/vm/native_handlers_amd64.s):
// a register's Value at the window and a byte offset, and the dispatch's
// jump through its table by the opcode.

// rexX is rex with the SIB index's bit.
func (a *Asm) rexX(w bool, r, index, b byte) {
	v := byte(0x40)
	if w {
		v |= 8
	}
	if r&8 != 0 {
		v |= 4
	}
	if index&8 != 0 {
		v |= 2
	}
	if b&8 != 0 {
		v |= 1
	}
	if v != 0x40 {
		a.emit(v)
	}
}

// scaleBits is an index's scale as the SIB byte has it, its shift. Any scale
// but 1, 2, 4 and 8 is refused.
func scaleBits(scale uint8) byte {
	switch scale {
	case 1:
		return 0
	case 2:
		return 1
	case 4:
		return 2
	case 8:
		return 3
	}
	panic("amd64: an index's scale is 1, 2, 4 or 8")
}

// modrmIdx is ModRM and SIB for [base + index*scale + disp], scale 1, 2,
// 4 or 8; index is not RSP.
func (a *Asm) modrmIdx(reg byte, base, index Reg, scale uint8, disp int32) {
	ss := scaleBits(scale)
	mod := byte(0x00)
	switch {
	case disp == 0 && base&7 != 5:
	case disp == int32(int8(disp)):
		mod = 0x40
	default:
		mod = 0x80
	}
	a.emit(mod | (reg&7)<<3 | 4)
	a.emit(ss<<6 | byte(index&7)<<3 | byte(base&7))
	switch mod {
	case 0x40:
		a.emit(byte(disp))
	case 0x80:
		a.imm32(disp)
	}
}

// LoadIdx is dst = [base + index*scale + disp], 64 bits.
func (a *Asm) LoadIdx(dst, base, index Reg, scale uint8, disp int32) {
	a.idx1(true, 0x8B, byte(dst), base, index, scale, disp)
}

// StoreIdx is [base + index*scale + disp] = src, 64 bits.
func (a *Asm) StoreIdx(base, index Reg, scale uint8, disp int32, src Reg) {
	a.idx1(true, 0x89, byte(src), base, index, scale, disp)
}

// StoreSDIdx is [base + index*scale + disp] = the double in src.
func (a *Asm) StoreSDIdx(base, index Reg, scale uint8, disp int32, src XReg) {
	a.emit(0xF2)
	a.rexX(false, byte(src), byte(index), byte(base))
	a.emit2(0x0F, 0x11)
	a.modrmIdx(byte(src), base, index, scale, disp)
}

// CmpIdx sets the flags for r - [base + index*scale + disp], 64 bits.
func (a *Asm) CmpIdx(r, base, index Reg, scale uint8, disp int32) {
	n := len(a.buf)
	a.idx1(true, 0x3B, byte(r), base, index, scale, disp)
	a.noteFuse(n)
}

// CmpIdx32 is CmpIdx of 32 bits.
func (a *Asm) CmpIdx32(r, base, index Reg, scale uint8, disp int32) {
	n := len(a.buf)
	a.idx1(false, 0x3B, byte(r), base, index, scale, disp)
	a.noteFuse(n)
}

// CmpIdx32Imm8 compares the 32 bits at [base + index*scale + disp] with
// imm, sign-extended.
func (a *Asm) CmpIdx32Imm8(base, index Reg, scale uint8, disp int32, imm int8) {
	a.rexX(false, 0, byte(index), byte(base))
	a.emit(0x83)
	a.modrmIdx(7, base, index, scale, disp)
	a.emit(byte(imm))
}

// CmpIdx32Imm is CmpIdx32Imm8 with an immediate of 32 bits.
func (a *Asm) CmpIdx32Imm(base, index Reg, scale uint8, disp int32, imm int32) {
	n := len(a.buf)
	a.rexX(false, 0, byte(index), byte(base))
	a.emit(0x81)
	a.modrmIdx(7, base, index, scale, disp)
	a.imm32(imm)
	a.noteFuse(n)
}

// CmpIdx8Imm compares the byte at [base + index*scale + disp] with imm.
func (a *Asm) CmpIdx8Imm(base, index Reg, scale uint8, disp int32, imm uint8) {
	n := len(a.buf)
	a.rexX(false, 0, byte(index), byte(base))
	a.emit(0x80)
	a.modrmIdx(7, base, index, scale, disp)
	a.emit(imm)
	a.noteFuse(n)
}

// TestIdx8Imm sets the flags for the byte at [base + index*scale + disp] & imm.
func (a *Asm) TestIdx8Imm(base, index Reg, scale uint8, disp int32, imm uint8) {
	n := len(a.buf)
	a.rexX(false, 0, byte(index), byte(base))
	a.emit(0xF6)
	a.modrmIdx(0, base, index, scale, disp)
	a.emit(imm)
	a.noteFuse(n)
}

// LeaIdx is dst = base + index*scale + disp.
func (a *Asm) LeaIdx(dst, base, index Reg, scale uint8, disp int32) {
	a.idx1(true, 0x8D, byte(dst), base, index, scale, disp)
}

// LeaIdx32 is dst = base + index*scale + disp, 32 bits, zero-extended.
func (a *Asm) LeaIdx32(dst, base, index Reg, scale uint8, disp int32) {
	a.idx1(false, 0x8D, byte(dst), base, index, scale, disp)
}

// JmpIdx jumps to the address at [base + index*scale + disp].
func (a *Asm) JmpIdx(base, index Reg, scale uint8, disp int32) {
	a.leave()
	a.idx1(false, 0xFF, 4, base, index, scale, disp)
}

// CmpMemImm8 compares the 64 bits at [base + disp] with imm,
// sign-extended.
func (a *Asm) CmpMemImm8(base Reg, disp int32, imm int8) {
	a.memImm8(0x83, 7, base, disp, byte(imm))
}

// CmpMemImm compares the 64 bits at [base + disp] with imm, sign-extended.
func (a *Asm) CmpMemImm(base Reg, disp int32, imm int32) {
	n := len(a.buf)
	if imm == int32(int8(imm)) {
		a.memImm8(0x83, 7, base, disp, byte(imm))
	} else {
		a.memImm32(0x81, 7, base, disp, imm)
	}
	a.noteFuse(n)
}

// CmpMem16Imm8 compares the 16 bits at [base + disp] with imm,
// sign-extended.
func (a *Asm) CmpMem16Imm8(base Reg, disp int32, imm int8) {
	n := len(a.buf)
	a.mem1(0x66, false, 0x83, 7, base, disp, false)
	a.emit(byte(imm))
	a.noteFuse(n)
}

// CmpMem32Imm compares the 32 bits at [base + disp] with imm, in a byte where
// it fits one.
func (a *Asm) CmpMem32Imm(base Reg, disp int32, imm int32) {
	n := len(a.buf)
	if imm == int32(int8(imm)) {
		a.mem1(0, false, 0x83, 7, base, disp, false)
		a.emit(byte(imm))
	} else {
		a.mem1(0, false, 0x81, 7, base, disp, false)
		a.imm32(imm)
	}
	a.noteFuse(n)
}

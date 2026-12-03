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
// reg into b at i, and reports where it ends.
func memAt(b []byte, i int, reg byte, base Reg, disp int32) int {
	if disp == int32(int8(disp)) {
		b[i] = 0x40 | (reg&7)<<3 | byte(base)&7
		i++
		if base&7 == 4 {
			b[i] = 0x24
			i++
		}
		b[i] = byte(disp)
		return i + 1
	}
	b[i] = 0x80 | (reg&7)<<3 | byte(base)&7
	i++
	if base&7 == 4 {
		b[i] = 0x24
		i++
	}
	binary.LittleEndian.PutUint32(b[i:], uint32(disp))
	return i + 4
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
	i := 2
	if disp == int32(int8(disp)) {
		b[i] = 0x40 | m
		i++
		if base&7 == 4 {
			b[i] = 0x24
			i++
		}
		b[i] = byte(disp)
		a.buf = a.buf[:n+i+1]
		return
	}
	b[i] = 0x80 | m
	i++
	if base&7 == 4 {
		b[i] = 0x24
		i++
	}
	binary.LittleEndian.PutUint32(b[i:], uint32(disp))
	a.buf = a.buf[:n+i+4]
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

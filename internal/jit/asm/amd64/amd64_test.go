package amd64

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// An address takes ten bytes whatever its value, so that code's length
// does not depend on where memory is: never MovImm's shorter forms for a
// value of 32 bits.
func TestMovAddrFixedLength(t *testing.T) {
	for _, v := range []uint64{0, 1, 0x7FFF_FFFF, 0xC000_0000_0000, 0xFFFF_FFFF_FFFF_FFFF} {
		for _, r := range []Reg{RAX, R11} {
			var a Asm
			a.MovAddr(r, v)
			if len(a.buf) != 10 || binary.LittleEndian.Uint64(a.buf[2:]) != v || a.buf[1] != 0xB8+byte(r)&7 {
				t.Fatalf("%#x into %d: % x", v, r, a.buf)
			}
		}
	}
}

// The second source chooses the VEX prefix's length. The destination
// and the first source have independent inverted register fields.
func TestArithSD3(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		op        SSE
		dst, x, y XReg
		want      []byte
	}{
		{AddSD, 1, 2, 3, []byte{0xc5, 0xeb, 0x58, 0xcb}},
		{SubSD, 9, 10, 3, []byte{0xc5, 0x2b, 0x5c, 0xcb}},
		{MulSD, 1, 10, 11, []byte{0xc4, 0xc1, 0x2b, 0x59, 0xcb}},
		{DivSD, 9, 2, 11, []byte{0xc4, 0x41, 0x6b, 0x5e, 0xcb}},
	} {
		var a Asm
		a.ArithSD3(tc.op, tc.dst, tc.x, tc.y)
		if !bytes.Equal(a.buf, tc.want) {
			t.Errorf("%d, X%d, X%d, X%d: % x, want % x", tc.op, tc.dst, tc.x, tc.y, a.buf, tc.want)
		}
	}
}

// A memory operand's displacement takes a byte where it fits, four where
// it does not; RSP and R12 as a base take a SIB byte, and RBP and R13 a
// displacement even of 0.
func TestMemoryDisplacements(t *testing.T) {
	for _, tc := range []struct {
		base Reg
		disp int32
		want []byte
	}{
		{RBX, 8, []byte{0x48, 0x8B, 0x43, 0x08}},
		{RBX, -128, []byte{0x48, 0x8B, 0x43, 0x80}},
		{RBX, 127, []byte{0x48, 0x8B, 0x43, 0x7F}},
		{RBX, 128, []byte{0x48, 0x8B, 0x83, 0x80, 0x00, 0x00, 0x00}},
		{RBX, -129, []byte{0x48, 0x8B, 0x83, 0x7F, 0xFF, 0xFF, 0xFF}},
		{RBP, 0, []byte{0x48, 0x8B, 0x45, 0x00}},
		{R13, 0, []byte{0x49, 0x8B, 0x45, 0x00}},
		{RSP, 16, []byte{0x48, 0x8B, 0x44, 0x24, 0x10}},
		{R12, 0x200, []byte{0x49, 0x8B, 0x84, 0x24, 0x00, 0x02, 0x00, 0x00}},
	} {
		var a Asm
		a.Load(RAX, tc.base, tc.disp)
		if !bytes.Equal(a.buf, tc.want) {
			t.Errorf("Load(RAX, %d, %d) = % x, want % x", tc.base, tc.disp, a.buf, tc.want)
		}
	}
}

// decodeJumps walks code made of single-byte NOPs, jumps and leas (as
// TestRelaxedJumps makes), and returns each jump's or lea's target.
func decodeJumps(t *testing.T, code []byte) (targets []int, shortCount int) {
	t.Helper()
	for i := 0; i < len(code); {
		switch b := code[i]; {
		case b == 0x90:
			i++
		case b == 0x66 && code[i+1] == 0x90:
			i += 2
		case b == 0x0F && code[i+1] == 0x1F || b == 0x66 && code[i+1] == 0x0F && code[i+2] == 0x1F:
			// Align's NOPs, by their ModRM: 00, 40 and 44, 80 and 84.
			j := i + 2
			if b == 0x66 {
				j++
			}
			i = j + map[byte]int{0x00: 1, 0x40: 2, 0x44: 3, 0x80: 5, 0x84: 6}[code[j]]
		case b == 0xEB || b&0xF0 == 0x70:
			targets = append(targets, i+2+int(int8(code[i+1])))
			shortCount++
			i += 2
		case b == 0xE9:
			targets = append(targets, i+5+int(int32(binary.LittleEndian.Uint32(code[i+1:]))))
			i += 5
		case b == 0x0F && code[i+1]&0xF0 == 0x80:
			targets = append(targets, i+6+int(int32(binary.LittleEndian.Uint32(code[i+2:]))))
			i += 6
		case b == 0x48 && code[i+1] == 0x8D:
			targets = append(targets, i+7+int(int32(binary.LittleEndian.Uint32(code[i+3:]))))
			i += 7
		default:
			t.Fatalf("unexpected byte %#x at %d", b, i)
		}
	}
	return targets, shortCount
}

// Finish shortens the jumps whose labels are within a byte's displacement
// -- one shortened can bring another's label in reach -- and leaves the
// rest, and every lea, at 32 bits; every branch reaches the position its
// label moved to, which Moved gives for a position taken before.
func TestRelaxedJumps(t *testing.T) {
	var a Asm
	nops := func(n int) {
		for range n {
			a.buf = append(a.buf, 0x90)
		}
	}
	near, far, chained, back, entry := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), 0
	a.Bind(back)
	nops(3)
	a.Jcc(CondE, near) // 0: near, short
	nops(10)
	a.Bind(near)
	a.Jmp(far) // 1: far, stays long
	// 2: 126 bytes of code to chained once the jumps between shrink, but
	// 138 before.
	a.Jcc(CondNE, chained)
	for range 4 {
		a.Jmp(near) // backward, near: short
	}
	nops(118)
	a.Bind(chained)
	entry = a.Len()
	nops(300)
	a.LeaLabel(RAX, back)
	a.Bind(far)
	a.Jmp(back) // far back: long
	code, err := a.Finish()
	if err != nil {
		t.Fatal(err)
	}
	targets, short := decodeJumps(t, code)
	want := []int{a.Offset(near), a.Offset(far), a.Offset(chained), a.Offset(near), a.Offset(near), a.Offset(near), a.Offset(near), a.Offset(back), a.Offset(back)}
	if len(targets) != len(want) {
		t.Fatalf("%d branches, want %d: % x", len(targets), len(want), code)
	}
	for i := range want {
		if targets[i] != want[i] {
			t.Fatalf("branch %d reaches %d, its label is at %d", i, targets[i], want[i])
		}
	}
	if short != 6 {
		t.Fatalf("%d jumps shortened, want 6 (the near ones and the chained one)", short)
	}
	if a.Moved(entry) != a.Offset(chained) {
		t.Fatalf("a position taken before moved to %d, its label to %d", a.Moved(entry), a.Offset(chained))
	}
}

// Imul32 is the 32-bit IMUL, without REX.W: a register past R7 sets REX.R
// for the destination, REX.B for the source.
func TestImul32(t *testing.T) {
	for _, tc := range []struct {
		dst, src Reg
		want     []byte
	}{
		{RAX, RCX, []byte{0x0F, 0xAF, 0xC1}},
		{R9, RAX, []byte{0x44, 0x0F, 0xAF, 0xC8}},
		{RDX, R11, []byte{0x41, 0x0F, 0xAF, 0xD3}},
	} {
		var a Asm
		a.Imul32(tc.dst, tc.src)
		if !bytes.Equal(a.buf, tc.want) {
			t.Errorf("Imul32(%d, %d) = % x, want % x", tc.dst, tc.src, a.buf, tc.want)
		}
	}
}

// Bsr is BSR, 0F BD, the destination in ModRM's reg field: REX.W for 64
// bits, REX.R for a destination past R7, REX.B for a source past it.
func TestBsr(t *testing.T) {
	for _, tc := range []struct {
		dst, src Reg
		wide     bool
		want     []byte
	}{
		{RAX, RCX, false, []byte{0x0F, 0xBD, 0xC1}},
		{RAX, RAX, true, []byte{0x48, 0x0F, 0xBD, 0xC0}},
		{R11, RAX, true, []byte{0x4C, 0x0F, 0xBD, 0xD8}},
		{RDX, R11, false, []byte{0x41, 0x0F, 0xBD, 0xD3}},
		{R9, R11, true, []byte{0x4D, 0x0F, 0xBD, 0xCB}},
	} {
		var a Asm
		a.Bsr(tc.dst, tc.src, tc.wide)
		if !bytes.Equal(a.buf, tc.want) {
			t.Errorf("Bsr(%d, %d, %v) = % x, want % x", tc.dst, tc.src, tc.wide, a.buf, tc.want)
		}
	}
}

// Align pads to a multiple of its alignment, with one NOP or a jump over
// the padding, after the jumps are shortened: every aligned label is on
// its multiple, every jump, a padding's included, reaches a label, and the
// jumps across paddings were shortened as if the paddings were whole.
func TestAlign(t *testing.T) {
	var a Asm
	nops := func(n int) {
		for range n {
			a.buf = append(a.buf, 0x90)
		}
	}
	loop, exit, second := a.NewLabel(), a.NewLabel(), a.NewLabel()
	nops(5)
	a.Jcc(CondE, exit) // over the loop, its padding whole: 5+63+20 bytes
	nops(3)
	a.Align(64)
	a.Bind(loop)
	nops(20)
	a.Jcc(CondNE, loop) // back: short
	a.Align(16)
	a.Bind(exit)
	nops(7)
	a.Align(64)
	a.Bind(second)
	nops(130)
	a.Jmp(loop) // far back: long
	code, err := a.Finish()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		l Label
		n int
	}{{loop, 64}, {exit, 16}, {second, 64}} {
		if a.Offset(c.l)%c.n != 0 {
			t.Errorf("label at %d, not a multiple of %d: % x", a.Offset(c.l), c.n, code)
		}
	}
	targets, short := decodeJumps(t, code)
	at := map[int]bool{a.Offset(loop): true, a.Offset(exit): true, a.Offset(second): true}
	for i, to := range targets {
		if !at[to] {
			t.Errorf("jump %d reaches %d, no label's offset: % x", i, to, code)
		}
	}
	if short < 2 {
		t.Errorf("%d jumps short, want the forward and the back one", short)
	}
}

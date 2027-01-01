package amd64

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
)

// CmpMem8 compares a byte in memory with an immediate, and Rorx rotates
// without touching the flags: their encodings.
func TestCmpMem8Rorx(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		emit func(a *Asm)
		want []byte
	}{
		{func(a *Asm) { a.CmpMem8(RCX, 0, 0x1A) }, []byte{0x80, 0x39, 0x1A}},
		{func(a *Asm) { a.CmpMem8(R11, 5, 0xFF) }, []byte{0x41, 0x80, 0x7B, 0x05, 0xFF}},
		{func(a *Asm) { a.CmpMem8(R12, 0x100, 1) }, []byte{0x41, 0x80, 0xBC, 0x24, 0, 1, 0, 0, 1}},
		{func(a *Asm) { a.Rorx(RAX, RCX, 32) }, []byte{0xC4, 0xE3, 0xFB, 0xF0, 0xC1, 0x20}},
		{func(a *Asm) { a.Rorx(R11, RCX, 32) }, []byte{0xC4, 0x63, 0xFB, 0xF0, 0xD9, 0x20}},
		{func(a *Asm) { a.Rorx(RCX, R12, 32) }, []byte{0xC4, 0xC3, 0xFB, 0xF0, 0xCC, 0x20}},
		{func(a *Asm) { a.Rorx(R11, R9, 7) }, []byte{0xC4, 0x43, 0xFB, 0xF0, 0xD9, 0x07}},
	} {
		var a Asm
		if c.emit(&a); !bytes.Equal(a.buf, c.want) {
			t.Errorf("% x, want % x", a.buf, c.want)
		}
	}
}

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

// A memory operand's displacement takes nothing where it is 0, a byte where it
// fits, four where it does not; RSP and R12 as a base take a SIB byte, and RBP
// and R13 a displacement even of 0.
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
		{RBX, 0, []byte{0x48, 0x8B, 0x03}},
		{RSP, 0, []byte{0x48, 0x8B, 0x04, 0x24}},
		{R12, 0, []byte{0x49, 0x8B, 0x04, 0x24}},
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
	// AlignNops' alignments are listed apart, the fixup's n left as
	// Align's: every n reads back whole, and only AlignNops' are listed.
	for n := 2; n <= 128; n *= 2 {
		for _, nopsOnly := range []bool{false, true} {
			var b Asm
			b.Align(n)
			if nopsOnly {
				b.AlignNops(n)
			} else {
				b.Align(n)
			}
			for i, f := range b.fixups {
				if int(f.align()) != n {
					t.Errorf("Align(%d): fixup %d reads n %d", n, i, f.align())
				}
			}
			if listed := slices.Equal(b.nopAligns, []int32{1}); listed != nopsOnly {
				t.Errorf("Align(%d), NOPs alone %v: listed %v", n, nopsOnly, b.nopAligns)
			}
		}
	}
}

// TestAlignNops checks that AlignNops pads with NOPs alone, never a jump
// over them, at every offset it is laid at, Finish's jumps shortened or
// not, and that Align's padding past nine bytes is such a jump.
func TestAlignNops(t *testing.T) {
	t.Parallel()
	for _, sized := range []bool{false, true} {
		for lead := range 64 {
			for _, nopsOnly := range []bool{true, false} {
				var a Asm
				a.Sized = sized
				loop, exit := a.NewLabel(), a.NewLabel()
				a.Jcc(CondE, exit)
				for range lead {
					a.buf = append(a.buf, 0x90)
				}
				if nopsOnly {
					a.AlignNops(64)
				} else {
					a.Align(64)
				}
				a.Bind(loop)
				for range 20 {
					a.buf = append(a.buf, 0x90)
				}
				a.Jcc(CondNE, loop)
				a.Bind(exit)
				code, err := a.Finish()
				if err != nil {
					t.Fatal(err)
				}
				head := a.Offset(loop)
				if head%64 != 0 {
					t.Fatalf("sized %v, lead %d: loop at %d, not a multiple of 64", sized, lead, head)
				}
				jcc := 6 // the forward jump's length: long, or short
				if code[0]&0xF0 == 0x70 {
					jcc = 2
				}
				padded := head - jcc - lead
				jumps := bytes.IndexByte(code[jcc:head], 0xEB) >= 0
				if nopsOnly && jumps {
					t.Errorf("sized %v, lead %d: AlignNops' padding has a jump: % x", sized, lead, code[:head])
				}
				if !nopsOnly && padded > 9 && !jumps {
					t.Errorf("sized %v, lead %d: Align's padding of %d bytes has no jump: % x", sized, lead, padded, code[:head])
				}
				targets, _ := decodeJumps(t, code)
				for i, to := range targets {
					if to != head && to != a.Offset(exit) {
						t.Errorf("sized %v, lead %d: jump %d reaches %d, no label's offset", sized, lead, i, to)
					}
				}
			}
		}
	}
}

func TestFinishPadJCC(t *testing.T) {
	t.Parallel()
	// Exercise every starting offset mod 32 for both short and long jumps,
	// plus an enclosing short jump pushed past 127 bytes by interior padding.
	for lead := range 32 {
		var a Asm
		a.PadJCC = true
		for range lead {
			a.buf = append(a.buf, 0x90)
		}
		near, far := a.NewLabel(), a.NewLabel()
		a.Jcc(CondE, near)
		for range 120 {
			a.buf = append(a.buf, 0x90)
		}
		a.Jcc(CondNE, far)
		a.Bind(near)
		for range 140 {
			a.buf = append(a.buf, 0x90)
		}
		a.Jmp(near)
		a.Bind(far)
		code, err := a.Finish()
		if err != nil {
			t.Fatalf("lead=%d: Finish: %v", lead, err)
		}
		targets, _ := decodeJumps(t, code)
		want := []int{a.Offset(near), a.Offset(far), a.Offset(near)}
		if len(targets) != len(want) {
			t.Fatalf("lead=%d: got %d jumps, want %d", lead, len(targets), len(want))
		}
		for i, to := range targets {
			if to != want[i] {
				t.Fatalf("lead=%d jump %d: got target %d, want %d", lead, i, to, want[i])
			}
		}
		// Verify no jump crosses or ends on a 32-byte boundary.
		for i := 0; i < len(code); {
			b := code[i]
			var blen int
			switch {
			case b == 0xEB || (b >= 0x70 && b <= 0x7F):
				blen = 2
			case b == 0xE9:
				blen = 5
			case b == 0x0F && i+1 < len(code) && code[i+1] >= 0x80 && code[i+1] <= 0x8F:
				blen = 6
			default:
				i++
				continue
			}
			end := i + blen
			if i/32 != (end-1)/32 || end%32 == 0 {
				t.Fatalf("lead=%d: jump at %d..%d crosses or ends on 32B boundary", lead, i, end)
			}
			i = end
		}
	}

	// Verify a macro-fusable CMP+Jcc pair crossing or ending on a 32-byte
	// boundary is padded before CMP so the fused pair starts at 0 mod 32.
	for lead := 26; lead <= 31; lead++ {
		var a Asm
		a.PadJCC = true
		for range lead {
			a.buf = append(a.buf, 0x90)
		}
		target := a.NewLabel()
		a.OpImm(Cmp, RAX, 1, true) // 4 bytes: 48 83 f8 01
		a.Jcc(CondE, target)       // 2 bytes: 74 00
		a.Bind(target)
		code, err := a.Finish()
		if err != nil {
			t.Fatalf("fused lead=%d: Finish: %v", lead, err)
		}
		// Total fused pair is 6 bytes, so lead in 26..31 always crosses or
		// ends on 32 and must be padded to offset 32 (48 83 f8 01 74 00).
		if len(code) < 38 || code[32] != 0x48 || code[33] != 0x83 || code[36] != 0x74 {
			t.Fatalf("fused lead=%d: expected CMP+Jcc fused at offset 32, got %x", lead, code[26:])
		}
	}

	// The same with a CMP of an odd length, three bytes: the fused length
	// shares the fixup's byte with an alignment's n, and is read whole.
	for lead := 28; lead <= 31; lead++ {
		var a Asm
		a.PadJCC = true
		for range lead {
			a.buf = append(a.buf, 0x90)
		}
		target := a.NewLabel()
		a.Op(Cmp, RAX, RCX, true) // 3 bytes: 48 39 c8
		a.Jcc(CondE, target)      // 2 bytes: 74 00
		a.Bind(target)
		code, err := a.Finish()
		if err != nil {
			t.Fatalf("fused odd lead=%d: Finish: %v", lead, err)
		}
		if len(code) < 37 || code[32] != 0x48 || code[33] != 0x39 || code[35] != 0x74 {
			t.Fatalf("fused odd lead=%d: expected CMP+Jcc fused at offset 32, got %x", lead, code[26:])
		}
	}
}

func TestFinishPadJCCColdShortBackJump(t *testing.T) {
	t.Parallel()
	// Regression test: a cold backward jump after MarkPadJCCEnd that is within
	// rel8 range before hot JCC padding can be pushed past -128 bytes once hot
	// JCC padding inserts NOPs between the hot target and MarkPadJCCEnd.
	for lead := range 32 {
		var a Asm
		a.PadJCC = true
		for range lead {
			a.buf = append(a.buf, 0x90)
		}
		hot := a.NewLabel()
		far := a.NewLabel()
		a.Bind(hot)
		// Emit 17 dense long hot jumps into far cold code (~119 bytes total) so
		// none shortens, leaving cold backward jumps at -121..-123 (within rel8
		// range) until hot jccPad NOPs at 32-byte boundaries push them past -128.
		for range 17 {
			a.buf = append(a.buf, 0x90)
			a.Jcc(CondE, far)
		}
		a.MarkPadJCCEnd(true)
		a.Jcc(CondNE, hot)
		a.Jmp(hot)
		for range 200 {
			a.buf = append(a.buf, 0x90)
		}
		a.Bind(far)
		code, err := a.Finish()
		if err != nil {
			t.Fatalf("lead=%d: Finish: %v", lead, err)
		}
		targets, _ := decodeJumps(t, code)
		want := make([]int, 19)
		for i := range 17 {
			want[i] = a.Offset(far)
		}
		want[17] = a.Offset(hot)
		want[18] = a.Offset(hot)
		if len(targets) != len(want) {
			t.Fatalf("lead=%d: got %d jumps, want %d", lead, len(targets), len(want))
		}
		for i, to := range targets {
			if to != want[i] {
				t.Fatalf("lead=%d jump %d: got target %d, want %d", lead, i, to, want[i])
			}
		}
	}
}

func TestLea32(t *testing.T) {
	t.Parallel()
	var a Asm
	// lea eax, [rcx + 5] -> 8d 41 05
	a.Lea32(RAX, RCX, 5)
	// lea r8d, [r9 + 1] -> 45 8d 41 01
	a.Lea32(R8, R9, 1)
	// lea edx, [rax + rcx*1] -> 8d 14 08
	a.LeaIdx32(RDX, RAX, RCX, 1, 0)
	// lea r10d, [r8 + r9*1] -> 47 8d 14 08
	a.LeaIdx32(R10, R8, R9, 1, 0)
	// cmp dword [rax + rcx*8 + 8], 5 -> 83 7c c8 08 05
	a.CmpIdx32Imm8(RAX, RCX, 8, 8, 5)
	// cmp dword [r8 + r9*8 + 8], 64 -> 43 83 7c c8 08 40
	a.CmpIdx32Imm8(R8, R9, 8, 8, 64)
	// cmp rcx, [rax + rdx*1] -> 48 3b 0c 10
	a.CmpIdx(RCX, RAX, RDX, 1, 0)
	// cmp r10, [r12 + r9*8 + 8] -> 4f 3b 54 cc 08
	a.CmpIdx(R10, R12, R9, 8, 8)
	// cmp r8d, [r14 + rsi*8 + 20] -> 45 3b 44 f6 14
	a.CmpIdx32(R8, R14, RSI, 8, 20)
	// cmp dword [r14 + r9*8 + 4], 0xfff80008 -> 43 81 7c ce 04 08 00 f8 ff
	a.CmpIdx32Imm(R14, R9, 8, 4, -0x7fff8)
	code, err := a.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	want := []byte{
		0x8d, 0x41, 0x05,
		0x45, 0x8d, 0x41, 0x01,
		0x8d, 0x14, 0x08,
		0x47, 0x8d, 0x14, 0x08,
		0x83, 0x7c, 0xc8, 0x08, 0x05,
		0x43, 0x83, 0x7c, 0xc8, 0x08, 0x40,
		0x48, 0x3b, 0x0c, 0x10,
		0x4f, 0x3b, 0x54, 0xcc, 0x08,
		0x45, 0x3b, 0x44, 0xf6, 0x14,
		0x43, 0x81, 0x7c, 0xce, 0x04, 0x08, 0x00, 0xf8, 0xff,
	}
	if !bytes.Equal(code, want) {
		t.Fatalf("got %x, want %x", code, want)
	}
}

// TestByteAtAnIndex has the two operations of an immediate on a byte at an index encoded
// with every base and index, each of which may need a prefix, and with each size of
// displacement, which a base of RBP or R13 cannot do without.
func TestByteAtAnIndex(t *testing.T) {
	t.Parallel()
	for _, op := range []struct {
		name        string
		opcode, reg byte
		emit        func(a *Asm, base, index Reg, scale uint8, disp int32, imm uint8)
	}{
		{"cmp", 0x80, 7, (*Asm).CmpIdx8Imm},
		{"test", 0xF6, 0, (*Asm).TestIdx8Imm},
	} {
		for base := RAX; base <= R15; base++ {
			for index := RAX; index <= R15; index++ {
				if index == RSP {
					continue // no index: its number says that there is none
				}
				for s, scale := range []uint8{1, 2, 4, 8} {
					for _, disp := range []int32{0, 1, -15, 1000} {
						var want []byte
						if base >= R8 || index >= R8 {
							want = append(want, 0x40|byte(index>>3)<<1|byte(base>>3))
						}
						mod, at := byte(0x80), []byte{byte(disp), byte(disp >> 8), byte(disp >> 16), byte(disp >> 24)}
						if disp == 0 && base != RBP && base != R13 {
							mod, at = 0, nil
						} else if disp == int32(int8(disp)) {
							mod, at = 0x40, at[:1]
						}
						want = append(want, op.opcode, mod|op.reg<<3|4, byte(s)<<6|byte(index&7)<<3|byte(base&7))
						want = append(append(want, at...), 0xFF)
						var a Asm
						op.emit(&a, base, index, scale, disp, 0xFF)
						if code, err := a.Finish(); err != nil || !bytes.Equal(code, want) {
							t.Fatalf("%s of %d + %d*%d + %d: %x, %v, want %x", op.name, base, index, scale, disp, code, err, want)
						}
					}
				}
			}
		}
	}
	// test byte [r14 + r8*8 + 1], 4 -> 43 f6 44 c6 01 04; cmp byte [r14 + r8*8 + 13], 255 -> 43 80 7c c6 0d ff
	var a Asm
	a.TestIdx8Imm(R14, R8, 8, 1, 4)
	a.CmpIdx8Imm(R14, R8, 8, 13, 255)
	if code, err := a.Finish(); err != nil || !bytes.Equal(code, []byte{0x43, 0xF6, 0x44, 0xC6, 1, 4, 0x43, 0x80, 0x7C, 0xC6, 13, 0xFF}) {
		t.Fatalf("%x, %v", code, err)
	}
}

// TestFinishPadJCCRandom has Finish lay out random code with PadJCC on:
// stretches of NOPs, labels bound, jumps and conditional jumps back and
// forward, conditional jumps fused with the compare before them, small
// alignments, and the end of the hot code marked anywhere or nowhere,
// with a loop or without. Every jump reaches its label's offset, and
// where the hot code is padded (a loop, at most sixteen hot jumps, or no
// mark), no hot jump crosses or ends on a 32-byte boundary.
func TestFinishPadJCCRandom(t *testing.T) {
	t.Parallel()
	for seed := range uint64(4000) {
		rng := rand.New(rand.NewPCG(seed, 0x7a6))
		var a Asm
		a.PadJCC = true
		var labels []Label
		bound := map[Label]bool{}
		var want []Label // each jump's label, in the order of the code
		hot, hotFixups, fixups, mark, loop := -1, 0, 0, rng.IntN(3) != 0, rng.IntN(2) == 0
		steps := 20 + rng.IntN(120)
		markAt := rng.IntN(steps)
		pick := func() Label {
			if len(labels) == 0 || rng.IntN(3) == 0 {
				l := a.NewLabel()
				labels = append(labels, l)
				return l
			}
			return labels[rng.IntN(len(labels))]
		}
		for step := range steps {
			if mark && step == markAt {
				a.MarkPadJCCEnd(loop)
				hot, hotFixups = len(want), fixups
			}
			switch k := rng.IntN(10); {
			case k < 3:
				for range rng.IntN(48) {
					a.buf = append(a.buf, 0x90)
				}
			case k < 5:
				l := pick()
				if !bound[l] {
					bound[l] = true
					a.Bind(l)
				}
			case k == 5:
				l := pick()
				a.Jmp(l)
				want, fixups = append(want, l), fixups+1
			case k < 8:
				l := pick()
				a.Jcc(CondNE, l)
				want, fixups = append(want, l), fixups+1
			case k == 8:
				l := pick()
				a.OpImm(Cmp, RAX, 1, true)
				a.Jcc(CondE, l)
				want, fixups = append(want, l), fixups+1
			default:
				a.Align(8)
				fixups++
			}
		}
		for _, l := range labels {
			if !bound[l] {
				for range rng.IntN(200) {
					a.buf = append(a.buf, 0x90)
				}
				a.Bind(l)
			}
		}
		if hot < 0 {
			hot = len(want)
		}
		code, err := a.Finish()
		if err != nil {
			t.Fatalf("seed %d: Finish: %v", seed, err)
		}
		var at, ends []int
		for i := 0; i < len(code); {
			switch b := code[i]; {
			case b == 0x90:
				i++
			case b == 0x66 && code[i+1] == 0x90:
				i += 2
			case b == 0x0F && code[i+1] == 0x1F || b == 0x66 && code[i+1] == 0x0F && code[i+2] == 0x1F:
				j := i + 2
				if b == 0x66 {
					j++
				}
				i = j + map[byte]int{0x00: 1, 0x40: 2, 0x44: 3, 0x80: 5, 0x84: 6}[code[j]]
			case b == 0x48 && code[i+1] == 0x83 && code[i+2] == 0xF8:
				i += 4
			case b == 0xEB || b&0xF0 == 0x70:
				at, ends = append(at, i+2+int(int8(code[i+1]))), append(ends, i<<8|2)
				i += 2
			case b == 0xE9:
				at, ends = append(at, i+5+int(int32(binary.LittleEndian.Uint32(code[i+1:])))), append(ends, i<<8|5)
				i += 5
			case b == 0x0F && code[i+1]&0xF0 == 0x80:
				at, ends = append(at, i+6+int(int32(binary.LittleEndian.Uint32(code[i+2:])))), append(ends, i<<8|6)
				i += 6
			default:
				t.Fatalf("seed %d: unexpected byte %#x at %d", seed, b, i)
			}
		}
		if len(at) != len(want) {
			t.Fatalf("seed %d: %d jumps in the code, %d made", seed, len(at), len(want))
		}
		padded := !mark || loop || hotFixups <= 16
		for i, l := range want {
			if at[i] != a.Offset(l) {
				t.Fatalf("seed %d: jump %d reaches %d, its label is at %d", seed, i, at[i], a.Offset(l))
			}
			if start, end := ends[i]>>8, ends[i]>>8+ends[i]&0xFF; padded && i < hot && (start>>5 != (end-1)>>5 || end&31 == 0) {
				t.Fatalf("seed %d: hot jump %d at %d..%d crosses or ends on a 32-byte boundary", seed, i, start, end)
			}
		}
	}
}

// AddToMem and SubToMem add a register to, and subtract it from, the 64
// bits at an address, its base's REX bit set for R8 to R15.
func TestToMem(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		add  bool
		base Reg
		r    Reg
		want []byte
	}{
		{true, R11, RAX, []byte{0x49, 0x01, 0x43, 0x08}},
		{false, R11, RAX, []byte{0x49, 0x29, 0x43, 0x08}},
		{true, RBX, RCX, []byte{0x48, 0x01, 0x4B, 0x08}},
		{false, RDI, R9, []byte{0x4C, 0x29, 0x4F, 0x08}},
	} {
		var a Asm
		if tc.add {
			a.AddToMem(tc.base, 8, tc.r)
		} else {
			a.SubToMem(tc.base, 8, tc.r)
		}
		if !bytes.Equal(a.buf, tc.want) {
			t.Errorf("add %v [%d+8] %d: % x, want % x", tc.add, tc.base, tc.r, a.buf, tc.want)
		}
	}
}

// Binds lists each label as it is bound, Leaves where each jump through a
// register or memory and each return starts, and Jumps each jump to a
// label, where it starts, and its label; a lea of a label and an
// alignment are none of them, and Reset clears the lists' places.
func TestControlRecord(t *testing.T) {
	t.Parallel()
	var binds []Label
	var leaves []int32
	var a Asm
	a.Binds, a.Leaves = &binds, &leaves
	l, m := a.NewLabel(), a.NewLabel()
	type jump struct{ at, l int }
	var want []jump
	wantLeaves := []int32{}
	a.Jmp(l)
	want = append(want, jump{0, int(l)})
	at := a.Len()
	a.Jcc(CondE, m)
	want = append(want, jump{at, int(m)})
	a.Bind(l)
	a.LeaLabel(RAX, m)
	a.Align(16)
	for _, f := range []func(){func() { a.JmpReg(RAX) }, func() { a.JmpMem(RDI, 8) }, func() { a.JmpIdx(RAX, RCX, 8, 0) }} {
		wantLeaves = append(wantLeaves, int32(a.Len()))
		f()
	}
	at = a.Len()
	a.JmpNear(l)
	want = append(want, jump{at, int(l)})
	at = a.Len()
	a.JccNear(CondNE, l)
	want = append(want, jump{at, int(l)})
	a.Bind(m)
	wantLeaves = append(wantLeaves, int32(a.Len()))
	a.JmpLabelMem(m)
	wantLeaves = append(wantLeaves, int32(a.Len()))
	a.Ret()
	var got []jump
	a.Jumps(func(at int, l Label) { got = append(got, jump{at, int(l)}) })
	// An alignment binds a label of its own.
	if wantBinds := []Label{l, m + 1, m}; !slices.Equal(binds, wantBinds) {
		t.Errorf("binds %v, want %v", binds, wantBinds)
	}
	if !slices.Equal(leaves, wantLeaves) {
		t.Errorf("leaves %v, want %v", leaves, wantLeaves)
	}
	if !slices.Equal(got, want) {
		t.Errorf("jumps %v, want %v", got, want)
	}
	a.Reset()
	a.Ret()
	if a.Binds != nil || a.Leaves != nil || len(leaves) != len(wantLeaves) {
		t.Errorf("after Reset: binds %v, leaves %v (%d)", a.Binds != nil, a.Leaves != nil, len(leaves))
	}
}

// A label bound twice is its caller's bug: the panic says which label and
// where both are, which a crash's report gives.
func TestBindTwice(t *testing.T) {
	t.Parallel()
	a := new(Asm)
	a.NewLabel()
	l := a.NewLabel()
	a.Bind(l)
	a.Ret()
	defer func() {
		if got, want := fmt.Sprint(recover()), "amd64: label 1 of 2 bound twice, at byte 0 and at 1"; got != want {
			t.Errorf("panicked %v, want %v", got, want)
		}
	}()
	a.Bind(l)
}

// TestRefusesScale: a scale the form does not take is a panic, where it was
// another address.
func TestRefusesScale(t *testing.T) {
	t.Parallel()
	for name, f := range map[string]func(a *Asm){
		"a shift of 4":  func(a *Asm) { a.LoadU32IdxScaled(RAX, RBX, RCX, 4, 0) },
		"a shift of 8":  func(a *Asm) { a.LoadSDIdxScaled(0, RBX, RCX, 8, 0) },
		"a scale of 0":  func(a *Asm) { a.LoadIdx(RAX, RBX, RCX, 0, 0) },
		"a scale of 3":  func(a *Asm) { a.LeaIdx(RAX, RBX, RCX, 3, 0) },
		"a scale of 16": func(a *Asm) { a.StoreIdx(RBX, RCX, 16, 0, RAX) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: assembled", name)
				}
			}()
			f(new(Asm))
		}()
	}
}

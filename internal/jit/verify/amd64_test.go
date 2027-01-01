//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package verify

import (
	"fmt"
	"testing"

	"golang.org/x/arch/x86/x86asm"

	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// Golden tests for internal/jit/asm/amd64: every form, with every register
// it takes and a range of displacements and immediates, must decode as one
// instruction of the intended operation and operands, using every byte.

func r64(r amd64.Reg) x86asm.Reg { return x86asm.RAX + x86asm.Reg(r) }
func r32(r amd64.Reg) x86asm.Reg { return x86asm.EAX + x86asm.Reg(r) }
func xr(r amd64.XReg) x86asm.Reg { return x86asm.X0 + x86asm.Reg(r) }
func r8(r amd64.Reg) x86asm.Reg {
	if r < 4 {
		return x86asm.AL + x86asm.Reg(r)
	}
	return x86asm.SPB + x86asm.Reg(r-4)
}

var (
	regs = func() (rs []amd64.Reg) {
		for r := amd64.RAX; r <= amd64.R15; r++ {
			rs = append(rs, r)
		}
		return
	}()
	xregs = func() (rs []amd64.XReg) {
		for r := amd64.XReg(0); r < 16; r++ {
			rs = append(rs, r)
		}
		return
	}()
	disps = []int32{0, 8, -8, 0x7fffffff, -0x80000000, 4096}
)

// setcc and jcc are each condition's operation, in the hardware's order.
var (
	setcc = []x86asm.Op{x86asm.SETO, x86asm.SETNO, x86asm.SETB, x86asm.SETAE, x86asm.SETE, x86asm.SETNE, x86asm.SETBE, x86asm.SETA,
		x86asm.SETS, x86asm.SETNS, x86asm.SETP, x86asm.SETNP, x86asm.SETL, x86asm.SETGE, x86asm.SETLE, x86asm.SETG}
	jcc = []x86asm.Op{x86asm.JO, x86asm.JNO, x86asm.JB, x86asm.JAE, x86asm.JE, x86asm.JNE, x86asm.JBE, x86asm.JA,
		x86asm.JS, x86asm.JNS, x86asm.JP, x86asm.JNP, x86asm.JL, x86asm.JGE, x86asm.JLE, x86asm.JG}
)

// mem is an expected memory operand: only its base and displacement.
type mem struct {
	base x86asm.Reg
	disp int64
}

// decodeOne decodes code as exactly one instruction.
func decodeOne(t *testing.T, name string, code []byte) x86asm.Inst {
	t.Helper()
	inst, err := x86asm.Decode(code, 64)
	if err != nil {
		t.Fatalf("%s: % x does not decode: %v", name, code, err)
	}
	if inst.Len != len(code) {
		t.Fatalf("%s: % x decodes as %v, %d of %d bytes", name, code, inst, inst.Len, len(code))
	}
	return inst
}

// expect checks an instruction's operation and operands. An operand is an
// x86asm.Reg, a mem, or an int64 immediate.
// expectBytes is expect for an instruction that reads or writes memory,
// checking the access's width as well.
func expectBytes(t *testing.T, name string, code []byte, op x86asm.Op, width int, args ...any) {
	t.Helper()
	expect(t, name, code, op, args...)
	if inst := decodeOne(t, name, code); inst.MemBytes != width {
		t.Fatalf("%s: % x is %v, a %d-byte access, want %d", name, code, inst, inst.MemBytes, width)
	}
}

func expect(t *testing.T, name string, code []byte, op x86asm.Op, args ...any) {
	t.Helper()
	inst := decodeOne(t, name, code)
	if inst.Op != op {
		t.Fatalf("%s: % x is %v, want %v", name, code, inst, op)
	}
	for i, want := range args {
		got := inst.Args[i]
		ok := false
		switch w := want.(type) {
		case x86asm.Reg:
			ok = got == w
		case mem:
			m, isMem := got.(x86asm.Mem)
			ok = isMem && m.Base == w.base && m.Index == 0 && int64(int32(m.Disp)) == w.disp
		case int64:
			im, isImm := got.(x86asm.Imm)
			ok = isImm && int64(im) == w
		}
		if !ok {
			t.Fatalf("%s: % x is %v; operand %d is %v, want %v", name, code, inst, i, got, want)
		}
	}
}

func encode(f func(a *amd64.Asm)) []byte {
	var a amd64.Asm
	f(&a)
	code, err := a.Finish()
	if err != nil {
		panic(err)
	}
	return code
}

func TestAMD64Divide(t *testing.T) {
	expect(t, "Cqo", encode(func(a *amd64.Asm) { a.Cqo() }), x86asm.CQO)
	for _, r := range regs {
		expect(t, fmt.Sprintf("Idiv r%d", r), encode(func(a *amd64.Asm) { a.Idiv(r) }), x86asm.IDIV, r64(r))
		expect(t, fmt.Sprintf("Div r%d", r), encode(func(a *amd64.Asm) { a.Div(r) }), x86asm.DIV, r64(r))
		expect(t, fmt.Sprintf("Mul r%d", r), encode(func(a *amd64.Asm) { a.Mul(r) }), x86asm.MUL, r64(r))
		expect(t, fmt.Sprintf("ImulWide r%d", r), encode(func(a *amd64.Asm) { a.ImulWide(r) }), x86asm.IMUL, r64(r))
	}
	for _, d := range regs {
		for _, s := range regs {
			expect(t, fmt.Sprintf("Imul r%d,r%d", d, s), encode(func(a *amd64.Asm) { a.Imul(d, s) }), x86asm.IMUL, r64(d), r64(s))
		}
	}
}

func TestAMD64Moves(t *testing.T) {
	for _, d := range regs {
		for _, s := range regs {
			name := fmt.Sprintf("r%d,r%d", d, s)
			expect(t, "MovRR "+name, encode(func(a *amd64.Asm) { a.MovRR(d, s) }), x86asm.MOV, r64(d), r64(s))
			expect(t, "MovRR32 "+name, encode(func(a *amd64.Asm) { a.MovRR32(d, s) }), x86asm.MOV, r32(d), r32(s))
			for _, disp := range disps {
				expect(t, "Load "+name, encode(func(a *amd64.Asm) { a.Load(d, s, disp) }), x86asm.MOV, r64(d), mem{r64(s), int64(disp)})
				expect(t, "Lea "+name, encode(func(a *amd64.Asm) { a.Lea(d, s, disp) }), x86asm.LEA, r64(d), mem{r64(s), int64(disp)})
				expect(t, "Store "+name, encode(func(a *amd64.Asm) { a.Store(s, disp, d) }), x86asm.MOV, mem{r64(s), int64(disp)}, r64(d))
				expectBytes(t, "LoadU32 "+name, encode(func(a *amd64.Asm) { a.LoadU32(d, s, disp) }), x86asm.MOV, 4, r32(d), mem{r64(s), int64(disp)})
				expectBytes(t, "LoadU16 "+name, encode(func(a *amd64.Asm) { a.LoadU16(d, s, disp) }), x86asm.MOVZX, 2, r32(d), mem{r64(s), int64(disp)})
				expectBytes(t, "LoadU8 "+name, encode(func(a *amd64.Asm) { a.LoadU8(d, s, disp) }), x86asm.MOVZX, 1, r32(d), mem{r64(s), int64(disp)})
				expectBytes(t, "LoadS8 "+name, encode(func(a *amd64.Asm) { a.LoadS8(d, s, disp) }), x86asm.MOVSX, 1, r64(d), mem{r64(s), int64(disp)})
				expectBytes(t, "LoadS16 "+name, encode(func(a *amd64.Asm) { a.LoadS16(d, s, disp) }), x86asm.MOVSX, 2, r64(d), mem{r64(s), int64(disp)})
				expectBytes(t, "LoadS32 "+name, encode(func(a *amd64.Asm) { a.LoadS32(d, s, disp) }), x86asm.MOVSXD, 4, r64(d), mem{r64(s), int64(disp)})
				expectBytes(t, "Store8 "+name, encode(func(a *amd64.Asm) { a.Store8(s, disp, d) }), x86asm.MOV, 1, mem{r64(s), int64(disp)}, r8(d))
				expectBytes(t, "Store16 "+name, encode(func(a *amd64.Asm) { a.Store16(s, disp, d) }), x86asm.MOV, 2, mem{r64(s), int64(disp)}, x86asm.AX+x86asm.Reg(d))
				expectBytes(t, "Store32 "+name, encode(func(a *amd64.Asm) { a.Store32(s, disp, d) }), x86asm.MOV, 4, mem{r64(s), int64(disp)}, r32(d))
				expectBytes(t, "CmpMem "+name, encode(func(a *amd64.Asm) { a.CmpMem(d, s, disp, true) }), x86asm.CMP, 8, r64(d), mem{r64(s), int64(disp)})
				expectBytes(t, "CmpMem32 "+name, encode(func(a *amd64.Asm) { a.CmpMem(d, s, disp, false) }), x86asm.CMP, 4, r32(d), mem{r64(s), int64(disp)})
				expectBytes(t, "AddMem "+name, encode(func(a *amd64.Asm) { a.AddMem(d, s, disp) }), x86asm.ADD, 8, r64(d), mem{r64(s), int64(disp)})
			}
			expect(t, "MovZX8 "+name, encode(func(a *amd64.Asm) { a.MovZX8(d, s) }), x86asm.MOVZX, r32(d), r8(s))
			expect(t, "Movsxd "+name, encode(func(a *amd64.Asm) { a.Movsxd(d, s) }), x86asm.MOVSXD, r64(d), r32(s))
		}
		for _, v := range []uint64{0, 1, 0x7fffffff, 0xffffffff, ^uint64(0), 1 << 63, 0x7ff8000000000000, 0xfff8000000000008} {
			code := encode(func(a *amd64.Asm) { a.MovImm(d, v) })
			inst := decodeOne(t, "MovImm", code)
			im, ok := inst.Args[1].(x86asm.Imm)
			var got uint64
			switch inst.Args[0] {
			case r32(d):
				got = uint64(uint32(im))
			case r64(d):
				got = uint64(im)
			default:
				t.Fatalf("MovImm r%d, %#x: %v", d, v, inst)
			}
			if inst.Op != x86asm.MOV || !ok || got != v {
				t.Fatalf("MovImm r%d, %#x: %v", d, v, inst)
			}
		}
		for _, disp := range disps {
			expect(t, "DecMem", encode(func(a *amd64.Asm) { a.DecMem(d, disp) }), x86asm.DEC, mem{r64(d), int64(disp)})
			expect(t, "IncMem", encode(func(a *amd64.Asm) { a.IncMem(d, disp) }), x86asm.INC, mem{r64(d), int64(disp)})
			for _, imm := range []uint8{1, 8, 0x80, 0xff} {
				code := encode(func(a *amd64.Asm) { a.TestMem8(d, disp, imm) })
				expect(t, "TestMem8", code, x86asm.TEST, mem{r64(d), int64(disp)}, int64(imm))
				if inst := decodeOne(t, "TestMem8", code); inst.MemBytes != 1 {
					t.Fatalf("TestMem8 r%d, %d, %#x: % x tests %d bytes", d, disp, imm, code, inst.MemBytes)
				}
			}
			for _, imm := range []int32{0, 9, 127, 128, 0x7ffffff} {
				expect(t, "CmpMemImm", encode(func(a *amd64.Asm) { a.CmpMemImm(d, disp, imm) }), x86asm.CMP, mem{r64(d), int64(disp)}, int64(imm))
				code := encode(func(a *amd64.Asm) { a.CmpMem32Imm(d, disp, imm) })
				expect(t, "CmpMem32Imm", code, x86asm.CMP, mem{r64(d), int64(disp)}, int64(imm))
				if inst := decodeOne(t, "CmpMem32Imm", code); inst.MemBytes != 4 {
					t.Fatalf("CmpMem32Imm r%d, %d, %#x: % x compares %d bytes", d, disp, imm, code, inst.MemBytes)
				}
			}
			for _, imm := range []uint8{0, 9, 127} {
				for _, f := range []struct {
					name  string
					bytes int
					code  []byte
				}{
					{"CmpMem8", 1, encode(func(a *amd64.Asm) { a.CmpMem8(d, disp, imm) })},
					{"CmpMem16Imm8", 2, encode(func(a *amd64.Asm) { a.CmpMem16Imm8(d, disp, int8(imm)) })},
				} {
					expect(t, f.name, f.code, x86asm.CMP, mem{r64(d), int64(disp)}, int64(imm))
					if inst := decodeOne(t, f.name, f.code); inst.MemBytes != f.bytes {
						t.Fatalf("%s r%d, %d, %#x: % x compares %d bytes", f.name, d, disp, imm, f.code, inst.MemBytes)
					}
				}
			}
			for _, imm := range []int32{0, 1, -1, 0x7fffffff, -0x80000000} {
				expect(t, "StoreImm", encode(func(a *amd64.Asm) { a.StoreImm(d, disp, imm) }), x86asm.MOV, mem{r64(d), int64(disp)}, int64(imm))
			}
		}
	}
}

func TestAMD64Integer(t *testing.T) {
	ops := map[amd64.ALU]x86asm.Op{amd64.Add: x86asm.ADD, amd64.Or: x86asm.OR, amd64.And: x86asm.AND,
		amd64.Sub: x86asm.SUB, amd64.Xor: x86asm.XOR, amd64.Cmp: x86asm.CMP, amd64.Test: x86asm.TEST}
	for op, xop := range ops {
		for _, d := range regs {
			for _, s := range regs {
				expect(t, fmt.Sprintf("%v r%d,r%d", xop, d, s), encode(func(a *amd64.Asm) { a.Op(op, d, s, true) }), xop, r64(d), r64(s))
				expect(t, fmt.Sprintf("%v32 r%d,r%d", xop, d, s), encode(func(a *amd64.Asm) { a.Op(op, d, s, false) }), xop, r32(d), r32(s))
			}
			if op == amd64.Test {
				continue
			}
			// A byte's immediate where it fits one, signed; four bytes past.
			for _, imm := range []int32{0, 1, -1, 127, -128, 128, -129, 0x7fffffff, -0x80000000} {
				if op == amd64.Cmp && imm == 0 {
					// A test of the register with itself, which leaves the same conditions.
					expect(t, "CMP 0", encode(func(a *amd64.Asm) { a.OpImm(op, d, 0, true) }), x86asm.TEST, r64(d), r64(d))
					expect(t, "CMP32 0", encode(func(a *amd64.Asm) { a.OpImm(op, d, 0, false) }), x86asm.TEST, r32(d), r32(d))
					continue
				}
				expect(t, fmt.Sprintf("%v r%d,%d", xop, d, imm), encode(func(a *amd64.Asm) { a.OpImm(op, d, imm, true) }), xop, r64(d), int64(imm))
				expect(t, fmt.Sprintf("%v32 r%d,%d", xop, d, imm), encode(func(a *amd64.Asm) { a.OpImm(op, d, imm, false) }), xop, r32(d), int64(imm))
			}
		}
	}
	shifts := map[amd64.Shift]x86asm.Op{amd64.Shl: x86asm.SHL, amd64.Shr: x86asm.SHR, amd64.Sar: x86asm.SAR}
	for op, xop := range shifts {
		for _, d := range regs {
			expect(t, "shift cl", encode(func(a *amd64.Asm) { a.ShiftCL(op, d, false) }), xop, r32(d), x86asm.CL)
			expect(t, "shift cl wide", encode(func(a *amd64.Asm) { a.ShiftCL(op, d, true) }), xop, r64(d), x86asm.CL)
			for _, n := range []uint8{1, 31, 51, 63} {
				expect(t, "shift imm", encode(func(a *amd64.Asm) { a.ShiftImm(op, d, n, true) }), xop, r64(d), int64(n))
			}
		}
	}
	for _, d := range regs {
		for _, s := range regs {
			expect(t, fmt.Sprintf("Bt r%d,r%d", d, s), encode(func(a *amd64.Asm) { a.Bt(d, s) }), x86asm.BT, r64(d), r64(s))
		}
		expect(t, "Not32", encode(func(a *amd64.Asm) { a.Not32(d) }), x86asm.NOT, r32(d))
		for c := amd64.Cond(0); c < 16; c++ {
			expect(t, "Setcc", encode(func(a *amd64.Asm) { a.Setcc(c, d) }), setcc[c], r8(d))
		}
	}
}

func TestAMD64SSE(t *testing.T) {
	ops := map[amd64.SSE]x86asm.Op{amd64.AddSD: x86asm.ADDSD, amd64.MulSD: x86asm.MULSD, amd64.SubSD: x86asm.SUBSD,
		amd64.DivSD: x86asm.DIVSD, amd64.UcomiSD: x86asm.UCOMISD, amd64.XorPD: x86asm.XORPS, amd64.MovAPD: x86asm.MOVAPS,
		amd64.SqrtSD: x86asm.SQRTSD, amd64.AndPD: x86asm.ANDPS, amd64.OrPD: x86asm.ORPS}
	for op, xop := range ops {
		for _, d := range xregs {
			for _, s := range xregs {
				expect(t, fmt.Sprintf("%v x%d,x%d", xop, d, s), encode(func(a *amd64.Asm) { a.SSEOp(op, d, s) }), xop, xr(d), xr(s))
			}
		}
	}
	for _, d := range xregs {
		for _, s := range xregs {
			for mode := uint8(0); mode <= 3; mode++ {
				expect(t, "RoundSD", encode(func(a *amd64.Asm) { a.RoundSD(d, s, mode) }), x86asm.ROUNDSD, xr(d), xr(s), int64(mode|8))
			}
			expect(t, "Cvtsd2ss", encode(func(a *amd64.Asm) { a.Cvtsd2ss(d, s) }), x86asm.CVTSD2SS, xr(d), xr(s))
			expect(t, "Cvtss2sd", encode(func(a *amd64.Asm) { a.Cvtss2sd(d, s) }), x86asm.CVTSS2SD, xr(d), xr(s))
		}
	}
	for _, d := range xregs {
		for _, x := range xregs {
			expect(t, "MovQX", encode(func(a *amd64.Asm) { a.MovQX(d, x) }), x86asm.MOVQ, xr(d), xr(x))
		}
	}
	for _, x := range xregs {
		for _, r := range regs {
			expect(t, "MovQToX", encode(func(a *amd64.Asm) { a.MovQToX(x, r) }), x86asm.MOVQ, xr(x), r64(r))
			expect(t, "MovQFromX", encode(func(a *amd64.Asm) { a.MovQFromX(r, x) }), x86asm.MOVQ, r64(r), xr(x))
			expect(t, "Cvttsd2si", encode(func(a *amd64.Asm) { a.Cvttsd2si(r, x) }), x86asm.CVTTSD2SI, r64(r), xr(x))
			expect(t, "Cvtsi2sd", encode(func(a *amd64.Asm) { a.Cvtsi2sd(x, r, false) }), x86asm.CVTSI2SD, xr(x), r32(r))
			expect(t, "Cvtsi2sd wide", encode(func(a *amd64.Asm) { a.Cvtsi2sd(x, r, true) }), x86asm.CVTSI2SD, xr(x), r64(r))
			for _, disp := range disps {
				expect(t, "LoadSD", encode(func(a *amd64.Asm) { a.LoadSD(x, r, disp) }), x86asm.MOVSD_XMM, xr(x), mem{r64(r), int64(disp)})
				expect(t, "StoreSD", encode(func(a *amd64.Asm) { a.StoreSD(r, disp, x) }), x86asm.MOVSD_XMM, mem{r64(r), int64(disp)}, xr(x))
			}
		}
	}
}

func TestAMD64Branches(t *testing.T) {
	// A forward branch over n bytes, and a backward one to the start: in
	// two bytes where the label is within a byte's displacement (Finish's
	// shortening), in six and five where it is not.
	for c := amd64.Cond(0); c < 16; c++ {
		for _, n := range []int{1, 40} {
			code := encode(func(a *amd64.Asm) {
				l := a.NewLabel()
				a.Jcc(c, l)
				for range n {
					a.MovImm(amd64.RAX, 1)
				}
				a.Bind(l)
				a.Ret()
			})
			size, rel := 2, 5*n
			if rel > 127 {
				size = 6
			}
			inst := decodeOne(t, "Jcc", code[:size])
			if inst.Op != jcc[c] || inst.Args[0] != x86asm.Rel(rel) {
				t.Fatalf("Jcc %d over %d bytes: %v", c, rel, inst)
			}
		}
	}
	for _, n := range []int{0, 40} {
		code := encode(func(a *amd64.Asm) {
			l := a.NewLabel()
			a.Bind(l)
			a.Ret()
			for range n {
				a.MovImm(amd64.RAX, 1)
			}
			a.Jmp(l)
		})
		at, rel := 1+5*n, -(1 + 5*n + 2)
		if n != 0 {
			rel = -(1 + 5*n + 5)
		}
		if inst := decodeOne(t, "Jmp", code[at:]); inst.Op != x86asm.JMP || inst.Args[0] != x86asm.Rel(rel) {
			t.Fatalf("Jmp back over %d bytes: %v", 5*n, inst)
		}
	}
}

// JccNear is a conditional jump of a byte's displacement in every
// condition, and Sized code's conditional jump forward is one of 32 bits.
func TestAMD64NearBranches(t *testing.T) {
	t.Parallel()
	for c := amd64.Cond(0); c < 16; c++ {
		code := encode(func(a *amd64.Asm) {
			l := a.NewLabel()
			a.JccNear(c, l)
			a.MovImm(amd64.RAX, 1)
			a.Bind(l)
			a.Ret()
		})
		if inst := decodeOne(t, "JccNear", code[:2]); inst.Op != jcc[c] || inst.Args[0] != x86asm.Rel(5) {
			t.Fatalf("JccNear %d: %v", c, inst)
		}
		code = encode(func(a *amd64.Asm) {
			a.Sized = true
			l := a.NewLabel()
			a.Jcc(c, l)
			a.MovImm(amd64.RAX, 1)
			a.Bind(l)
			a.Ret()
		})
		if inst := decodeOne(t, "Sized Jcc", code[:6]); inst.Op != jcc[c] || inst.Args[0] != x86asm.Rel(5) {
			t.Fatalf("Sized Jcc %d: %v", c, inst)
		}
	}
}

// JmpReg jumps through every register, and LeaLabel takes a label's
// address, RIP-relative, into every register.
func TestAMD64IndirectJumps(t *testing.T) {
	t.Parallel()
	for _, r := range regs {
		expect(t, "JmpReg", encode(func(a *amd64.Asm) { a.JmpReg(r) }), x86asm.JMP, r64(r))
		for _, disp := range []int32{0, 8, -8, 127, 128, -129, 4096} {
			expect(t, "JmpMem", encode(func(a *amd64.Asm) { a.JmpMem(r, disp) }), x86asm.JMP, mem{r64(r), int64(disp)})
		}
		code := encode(func(a *amd64.Asm) {
			l := a.NewLabel()
			a.LeaLabel(r, l)
			a.Ret()
			a.Bind(l)
		})
		inst := decodeOne(t, "LeaLabel", code[:7])
		m, ok := inst.Args[1].(x86asm.Mem)
		if inst.Op != x86asm.LEA || inst.Args[0] != r64(r) || !ok || m.Base != x86asm.RIP || m.Disp != 1 {
			t.Fatalf("LeaLabel %v: % x is %v", r, code, inst)
		}
		for _, op := range []struct {
			name string
			emit func(*amd64.Asm, amd64.Reg, amd64.Label)
			want x86asm.Op
		}{{"LoadLabel", (*amd64.Asm).LoadLabel, x86asm.MOV}, {"CmpLabel", (*amd64.Asm).CmpLabel, x86asm.CMP}} {
			code := encode(func(a *amd64.Asm) {
				l := a.NewLabel()
				op.emit(a, r, l)
				a.Ret()
				a.Bind(l)
			})
			inst := decodeOne(t, op.name, code[:7])
			m, ok := inst.Args[1].(x86asm.Mem)
			if inst.Op != op.want || inst.Args[0] != r64(r) || !ok || m.Base != x86asm.RIP || m.Disp != 1 {
				t.Fatalf("%s %v: % x is %v", op.name, r, code, inst)
			}
		}
	}
	// JmpLabelMem jumps through the word at a label, RIP-relative: six
	// bytes.
	{
		code := encode(func(a *amd64.Asm) {
			l := a.NewLabel()
			a.JmpLabelMem(l)
			a.Ret()
			a.Bind(l)
		})
		inst := decodeOne(t, "JmpLabelMem", code[:6])
		m, ok := inst.Args[0].(x86asm.Mem)
		if inst.Op != x86asm.JMP || !ok || m.Base != x86asm.RIP || m.Disp != 1 {
			t.Fatalf("JmpLabelMem: % x is %v", code, inst)
		}
	}
	// LoadSDLabel loads the double at a label, RIP-relative, into every
	// SSE register: nine bytes with a REX prefix, eight without.
	for _, x := range xregs {
		n := 9
		if x < 8 {
			n = 8
		}
		code := encode(func(a *amd64.Asm) {
			l := a.NewLabel()
			a.LoadSDLabel(x, l)
			a.Ret()
			a.Bind(l)
		})
		inst := decodeOne(t, "LoadSDLabel", code[:n])
		m, ok := inst.Args[1].(x86asm.Mem)
		if inst.Op != x86asm.MOVSD_XMM || inst.Args[0] != xr(x) || !ok || m.Base != x86asm.RIP || m.Disp != 1 {
			t.Fatalf("LoadSDLabel %v: % x is %v", x, code, inst)
		}
	}
}

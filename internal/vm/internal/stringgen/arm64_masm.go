package stringgen

import "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"

var arm64Regs = [numVregs]arm64.Reg{
	rS:  arm64.X0,
	r0:  arm64.Reg(15),
	r1:  arm64.Reg(17),
	r2:  arm64.Reg(1),
	r3:  arm64.Reg(2),
	r4:  arm64.Reg(3),
	r5:  arm64.Reg(4),
	r6:  arm64.Reg(5),
	r7:  arm64.Reg(6),
	r8:  arm64.Reg(16),
	r9:  arm64.Reg(7),
	r10: arm64.Reg(8),
	r11: arm64.Reg(9),
}

// Internal scratch registers for arm64Masm only (never aliased to vregs).
const (
	a64Tmp0 = arm64.Reg(10)
	a64Tmp1 = arm64.Reg(11)
)

var arm64FRegs = [2]arm64.FReg{
	f0: 0,
	f1: 1,
}

var arm64Conds = [...]arm64.Cond{
	condE:  arm64.EQ,
	condNE: arm64.NE,
	condA:  arm64.HI,
	condAE: arm64.HS,
	condB:  arm64.LO,
	condBE: arm64.LS,
	condS:  arm64.MI,
	condNS: arm64.PL,
	condL:  arm64.LT,
	condGE: arm64.GE,
	condLE: arm64.LE,
	condG:  arm64.GT,
}

type arm64Masm struct {
	a arm64.Asm
}

func newARM64Masm() *arm64Masm { return &arm64Masm{} }

func (m *arm64Masm) NewLabel() label         { return label(m.a.NewLabel()) }
func (m *arm64Masm) Bind(l label)            { m.a.Bind(arm64.Label(l)) }
func (m *arm64Masm) Align(n int)             {}
func (m *arm64Masm) Offset(l label) int      { return m.a.Offset(arm64.Label(l)) }
func (m *arm64Masm) Finish() ([]byte, error) { return m.a.Finish() }

func (m *arm64Masm) Load(dst, base vreg, disp int32) { m.a.Load(arm64Regs[dst], arm64Regs[base], disp) }
func (m *arm64Masm) LoadU32(dst, base vreg, disp int32) {
	m.a.LoadU32(arm64Regs[dst], arm64Regs[base], disp)
}
func (m *arm64Masm) LoadS32(dst, base vreg, disp int32) {
	m.a.LoadS32(arm64Regs[dst], arm64Regs[base], disp)
}
func (m *arm64Masm) LoadU16(dst, base vreg, disp int32) {
	m.a.LoadU16(arm64Regs[dst], arm64Regs[base], disp)
}
func (m *arm64Masm) LoadU8(dst, base vreg, disp int32) {
	m.a.LoadU8(arm64Regs[dst], arm64Regs[base], disp)
}

func (m *arm64Masm) LoadIdx8(dst, base, idx vreg) {
	m.a.LoadU8Idx(arm64Regs[dst], arm64Regs[base], arm64Regs[idx])
}

func (m *arm64Masm) LoadIdx64(dst, base, idx vreg) {
	m.a.LoadIdx(arm64Regs[dst], arm64Regs[base], arm64Regs[idx], true)
}

func (m *arm64Masm) Store(base vreg, disp int32, src vreg) {
	m.a.Store(arm64Regs[base], disp, arm64Regs[src])
}
func (m *arm64Masm) Store32(base vreg, disp int32, src vreg) {
	m.a.Store32(arm64Regs[base], disp, arm64Regs[src])
}
func (m *arm64Masm) Store16(base vreg, disp int32, src vreg) {
	m.a.Store16(arm64Regs[base], disp, arm64Regs[src])
}
func (m *arm64Masm) Store8(base vreg, disp int32, src vreg) {
	m.a.Store8(arm64Regs[base], disp, arm64Regs[src])
}

func (m *arm64Masm) StoreImm(base vreg, disp int32, imm int32) {
	if imm == 0 {
		m.a.Store(arm64Regs[base], disp, arm64.ZR)
		return
	}
	m.a.MovImm(a64Tmp0, uint64(int64(imm)))
	m.a.Store(arm64Regs[base], disp, a64Tmp0)
}

func (m *arm64Masm) MovRR(dst, src vreg) {
	if dst != src {
		m.a.MovRR(arm64Regs[dst], arm64Regs[src])
	}
}

func (m *arm64Masm) MovImm(dst vreg, v uint64) { m.a.MovImm(arm64Regs[dst], v) }

func (m *arm64Masm) Lea(dst, base vreg, disp int32) {
	m.a.AddImm(arm64Regs[dst], arm64Regs[base], int64(disp), true)
}

func (m *arm64Masm) LeaLabel(dst vreg, l label) { m.a.AdrJump(arm64Regs[dst], arm64.Label(l)) }

func (m *arm64Masm) Op(op alu, dst, src vreg, wide bool) {
	d, s := arm64Regs[dst], arm64Regs[src]
	switch op {
	case aluAdd:
		m.a.Op(arm64.Add, d, d, s, wide)
	case aluSub:
		m.a.Op(arm64.Subs, d, d, s, wide)
	case aluAnd:
		m.a.Op(arm64.Ands, d, d, s, wide)
	case aluOr:
		m.a.Op(arm64.Orr, d, d, s, wide)
	case aluXor:
		m.a.Op(arm64.Eor, d, d, s, wide)
	case aluCmp:
		m.a.Cmp(d, s, wide)
	case aluTest:
		m.a.Tst(d, s, wide)
	}
}

func (m *arm64Masm) OpImm(op alu, dst vreg, imm int32, wide bool) {
	d := arm64Regs[dst]
	switch op {
	case aluAdd:
		m.a.AddImm(d, d, int64(imm), wide)
	case aluSub:
		m.a.SubsImm(d, d, int64(imm), wide)
	case aluCmp:
		m.a.CmpImm(d, int64(imm), wide)
	default:
		m.a.MovImm(a64Tmp0, uint64(int64(imm)))
		switch op {
		case aluAnd:
			m.a.Op(arm64.Ands, d, d, a64Tmp0, wide)
		case aluOr:
			m.a.Op(arm64.Orr, d, d, a64Tmp0, wide)
		case aluXor:
			m.a.Op(arm64.Eor, d, d, a64Tmp0, wide)
		case aluTest:
			m.a.Tst(d, a64Tmp0, wide)
		}
	}
}

func (m *arm64Masm) ShiftImm(dir shift, dst vreg, n uint8, wide bool) {
	sh := arm64.Lsl
	if dir == shiftRight {
		sh = arm64.Lsr
	}
	m.a.ShiftImm(sh, arm64Regs[dst], arm64Regs[dst], n, wide)
}

func (m *arm64Masm) ShiftReg(dir shift, dst, amt vreg, wide bool) {
	sh := arm64.Lsl
	if dir == shiftRight {
		sh = arm64.Lsr
	}
	m.a.ShiftReg(sh, arm64Regs[dst], arm64Regs[dst], arm64Regs[amt], wide)
}

func (m *arm64Masm) Mul(dst, src vreg) {
	d := arm64Regs[dst]
	m.a.Mul(d, d, arm64Regs[src])
}

func (m *arm64Masm) ImulImm(dst, src vreg, imm int32) {
	m.a.MovImm(a64Tmp0, uint64(int64(imm)))
	m.a.Mul(arm64Regs[dst], arm64Regs[src], a64Tmp0)
}

func (m *arm64Masm) Jmp(l label)         { m.a.B(arm64.Label(l)) }
func (m *arm64Masm) Jcc(c cond, l label) { m.a.BCond(arm64Conds[c], arm64.Label(l)) }
func (m *arm64Masm) JmpReg(r vreg)       { m.a.Br(arm64Regs[r]) }

func (m *arm64Masm) MovGPRToF(dst freg, src vreg) { m.a.FMovToF(arm64FRegs[dst], arm64Regs[src]) }
func (m *arm64Masm) MovFToGPR(dst vreg, src freg) { m.a.FMovFromF(arm64Regs[dst], arm64FRegs[src]) }
func (m *arm64Masm) CvtI64ToF(dst freg, src vreg) { m.a.Scvtf(arm64FRegs[dst], arm64Regs[src], true) }
func (m *arm64Masm) CvtFToI64Trunc(dst vreg, src freg) {
	m.a.Fcvtzs(arm64Regs[dst], arm64FRegs[src])
}

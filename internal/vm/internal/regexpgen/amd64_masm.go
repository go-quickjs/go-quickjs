package regexpgen

import "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"

var amd64Regs = [numVregs]amd64.Reg{
	rRX: amd64.RDI,
	r0:  amd64.RAX,
	r1:  amd64.RCX,
	r2:  amd64.RDX,
	r3:  amd64.RBX,
	r4:  amd64.RSI,
	r5:  amd64.R8,
	r6:  amd64.R9,
	r7:  amd64.R10,
	r8:  amd64.R11,
	r9:  amd64.R12,
	r10: amd64.R13,
	r11: amd64.R15,
}

var amd64FRegs = [2]amd64.XReg{
	f0: 0,
	f1: 1,
}

var amd64Conds = [...]amd64.Cond{
	condE:  amd64.CondE,
	condNE: amd64.CondNE,
	condA:  amd64.CondA,
	condAE: amd64.CondAE,
	condB:  amd64.CondB,
	condBE: amd64.CondBE,
	condS:  amd64.CondS,
	condNS: amd64.CondNS,
	condL:  amd64.CondL,
	condGE: amd64.CondGE,
	condLE: amd64.CondLE,
	condG:  amd64.CondG,
}

var amd64ALU = [...]amd64.ALU{
	aluAdd:  amd64.Add,
	aluSub:  amd64.Sub,
	aluAnd:  amd64.And,
	aluOr:   amd64.Or,
	aluXor:  amd64.Xor,
	aluCmp:  amd64.Cmp,
	aluTest: amd64.Test,
}

type amd64Masm struct {
	a amd64.Asm
}

func newAMD64Masm() *amd64Masm { return &amd64Masm{} }

func (m *amd64Masm) NewLabel() label         { return label(m.a.NewLabel()) }
func (m *amd64Masm) Bind(l label)            { m.a.Bind(amd64.Label(l)) }
func (m *amd64Masm) Align(n int)             { m.a.Align(n) }
func (m *amd64Masm) AlignNops(n int)         { m.a.AlignNops(n) }
func (m *amd64Masm) Offset(l label) int      { return m.a.Offset(amd64.Label(l)) }
func (m *amd64Masm) Len() int                { return m.a.Len() }
func (m *amd64Masm) Finish() ([]byte, error) { return m.a.Finish() }

func (m *amd64Masm) Load(dst, base vreg, disp int32) { m.a.Load(amd64Regs[dst], amd64Regs[base], disp) }
func (m *amd64Masm) LoadU32(dst, base vreg, disp int32) {
	m.a.LoadU32(amd64Regs[dst], amd64Regs[base], disp)
}
func (m *amd64Masm) LoadS32(dst, base vreg, disp int32) {
	m.a.LoadS32(amd64Regs[dst], amd64Regs[base], disp)
}
func (m *amd64Masm) LoadU16(dst, base vreg, disp int32) {
	m.a.LoadU16(amd64Regs[dst], amd64Regs[base], disp)
}
func (m *amd64Masm) LoadU8(dst, base vreg, disp int32) {
	m.a.LoadU8(amd64Regs[dst], amd64Regs[base], disp)
}

func (m *amd64Masm) LoadIdx8(dst, base, idx vreg) {
	// dst = *(uint8*)(base + idx)
	d, b, i := amd64Regs[dst], amd64Regs[base], amd64Regs[idx]
	m.a.LeaIdx(d, b, i, 1, 0)
	m.a.LoadU8(d, d, 0)
}

func (m *amd64Masm) LoadIdx16(dst, base, idx vreg) {
	// dst = *(uint16*)(base + idx*2)
	d, b, i := amd64Regs[dst], amd64Regs[base], amd64Regs[idx]
	m.a.LeaIdx(d, b, i, 2, 0)
	m.a.LoadU16(d, d, 0)
}

func (m *amd64Masm) LoadIdx64(dst, base, idx vreg) {
	m.a.LoadIdx(amd64Regs[dst], amd64Regs[base], amd64Regs[idx], 8, 0)
}

func (m *amd64Masm) Store(base vreg, disp int32, src vreg) {
	m.a.Store(amd64Regs[base], disp, amd64Regs[src])
}
func (m *amd64Masm) Store32(base vreg, disp int32, src vreg) {
	m.a.Store32(amd64Regs[base], disp, amd64Regs[src])
}
func (m *amd64Masm) Store16(base vreg, disp int32, src vreg) {
	m.a.Store16(amd64Regs[base], disp, amd64Regs[src])
}
func (m *amd64Masm) Store8(base vreg, disp int32, src vreg) {
	m.a.Store8(amd64Regs[base], disp, amd64Regs[src])
}
func (m *amd64Masm) StoreImm(base vreg, disp int32, imm int32) {
	m.a.StoreImm(amd64Regs[base], disp, imm)
}

func (m *amd64Masm) MovRR(dst, src vreg) {
	if dst != src {
		m.a.MovRR(amd64Regs[dst], amd64Regs[src])
	}
}

func (m *amd64Masm) MovImm(dst vreg, v uint64) {
	if v == 0 {
		m.a.Op(amd64.Xor, amd64Regs[dst], amd64Regs[dst], false)
		return
	}
	m.a.MovImm(amd64Regs[dst], v)
}

func (m *amd64Masm) Lea(dst, base vreg, disp int32) { m.a.Lea(amd64Regs[dst], amd64Regs[base], disp) }
func (m *amd64Masm) LeaLabel(dst vreg, l label)     { m.a.LeaLabel(amd64Regs[dst], amd64.Label(l)) }

func (m *amd64Masm) Op(op alu, dst, src vreg, wide bool) {
	m.a.Op(amd64ALU[op], amd64Regs[dst], amd64Regs[src], wide)
}

func (m *amd64Masm) OpImm(op alu, dst vreg, imm int32, wide bool) {
	if op == aluTest {
		m.a.TestImm(amd64Regs[dst], imm, wide)
		return
	}
	m.a.OpImm(amd64ALU[op], amd64Regs[dst], imm, wide)
}

func (m *amd64Masm) ShiftImm(dir shift, dst vreg, n uint8, wide bool) {
	sh := amd64.Shl
	if dir == shiftRight {
		sh = amd64.Shr
	}
	m.a.ShiftImm(sh, amd64Regs[dst], n, wide)
}

func (m *amd64Masm) ShiftReg(dir shift, dst, amt vreg, wide bool) {
	// amd64 variable shift requires shift amount in CL (r1).
	if amt != r1 {
		panic("regexpgen amd64: ShiftReg requires amt == r1 (RCX)")
	}
	sh := amd64.Shl
	if dir == shiftRight {
		sh = amd64.Shr
	}
	m.a.ShiftCL(sh, amd64Regs[dst], wide)
}

func (m *amd64Masm) ImulImm(dst, src vreg, imm int32) {
	m.a.ImulImm(amd64Regs[dst], amd64Regs[src], imm, true)
}

func (m *amd64Masm) Jmp(l label)         { m.a.Jmp(amd64.Label(l)) }
func (m *amd64Masm) Jcc(c cond, l label) { m.a.Jcc(amd64Conds[c], amd64.Label(l)) }
func (m *amd64Masm) JmpReg(r vreg)       { m.a.JmpReg(amd64Regs[r]) }

func (m *amd64Masm) MovGPRToF(dst freg, src vreg) { m.a.MovQToX(amd64FRegs[dst], amd64Regs[src]) }
func (m *amd64Masm) MovFToGPR(dst vreg, src freg) { m.a.MovQFromX(amd64Regs[dst], amd64FRegs[src]) }
func (m *amd64Masm) CvtI64ToF(dst freg, src vreg) {
	m.a.Cvtsi2sd(amd64FRegs[dst], amd64Regs[src], true)
}
func (m *amd64Masm) CvtFToI64Trunc(dst vreg, src freg) {
	m.a.Cvttsd2si(amd64Regs[dst], amd64FRegs[src])
}

func (m *amd64Masm) FCmpLEZeroOrNaN(a freg, nanOrLE label) {
	// UCOMISD a, 0.0 (X2 zeroed) sets ZF for ==, CF for <, and ZF, PF and
	// CF for NaN: BE (CF or ZF) holds for NaN, < and ==.
	m.a.SSEOp(amd64.XorPD, 2, 2)
	m.a.SSEOp(amd64.UcomiSD, amd64FRegs[a], 2)
	m.a.Jcc(amd64.CondBE, amd64.Label(nanOrLE))
}

func (m *amd64Masm) FCmpGT(a, b freg, gt label) {
	// UCOMISD a, b -> CondA (CF=0 && ZF=0) is true iff a > b (false for NaN, <=).
	m.a.SSEOp(amd64.UcomiSD, amd64FRegs[a], amd64FRegs[b])
	m.a.Jcc(amd64.CondA, amd64.Label(gt))
}

func (m *amd64Masm) VSplat8(dst freg, src vreg) {
	d := amd64FRegs[dst]
	m.a.MovQToX(d, amd64Regs[src])
	m.a.Vec(amd64.Punpcklbw, d, d)
	m.a.VecImm(amd64.Pshuflw, d, d, 0)
	m.a.VecImm(amd64.Pshufd, d, d, 0)
}

func (m *amd64Masm) VSplat16(dst freg, src vreg) {
	d := amd64FRegs[dst]
	m.a.MovQToX(d, amd64Regs[src])
	m.a.VecImm(amd64.Pshuflw, d, d, 0)
	m.a.VecImm(amd64.Pshufd, d, d, 0)
}

func (m *amd64Masm) VScan32Eq8(ptr vreg, needle freg, hit label) {
	p, n := amd64Regs[ptr], amd64FRegs[needle]
	m.a.LoadVec(2, p, 0)
	m.a.LoadVec(3, p, 16)
	m.a.Vec(amd64.Pcmpeqb, 2, n)
	m.a.Vec(amd64.Pcmpeqb, 3, n)
	// The first half stays by itself for VFirst32Eq8.
	m.a.Vec(amd64.Por, 3, 2)
	m.a.VecMask(amd64.Pmovmskb, amd64.RAX, 3)
	m.a.Op(amd64.Test, amd64.RAX, amd64.RAX, false)
	m.a.Jcc(amd64.CondNE, amd64.Label(hit))
}

func (m *amd64Masm) VFirst32Eq8(tmp vreg) {
	// RAX has the matches of both halves as one mask. Above the first
	// half's, its lowest bit counts only where that half has none.
	t := amd64Regs[tmp]
	m.a.ShiftImm(amd64.Shl, amd64.RAX, 16, false)
	m.a.VecMask(amd64.Pmovmskb, t, 2)
	m.a.Op(amd64.Or, amd64.RAX, t, false)
	m.a.Bsf(amd64.RAX, amd64.RAX, false)
}

func (m *amd64Masm) VScan32Eq16(ptr vreg, needle freg, hit label) {
	p, n := amd64Regs[ptr], amd64FRegs[needle]
	m.a.LoadVec(2, p, 0)
	m.a.LoadVec(3, p, 16)
	m.a.Vec(amd64.Pcmpeqw, 2, n)
	m.a.Vec(amd64.Pcmpeqw, 3, n)
	m.a.Vec(amd64.Por, 2, 3)
	m.a.VecMask(amd64.Pmovmskb, amd64.RAX, 2)
	m.a.Op(amd64.Test, amd64.RAX, amd64.RAX, false)
	m.a.Jcc(amd64.CondNE, amd64.Label(hit))
}

func (m *amd64Masm) VScan32Eq8Pair(ptr vreg, lo, up freg, hit label) {
	p, l, u := amd64Regs[ptr], amd64FRegs[lo], amd64FRegs[up]
	m.a.LoadVec(2, p, 0)
	m.a.LoadVec(4, p, 0)
	m.a.Vec(amd64.Pcmpeqb, 2, l)
	m.a.Vec(amd64.Pcmpeqb, 4, u)
	m.a.Vec(amd64.Por, 2, 4)
	m.a.LoadVec(3, p, 16)
	m.a.LoadVec(5, p, 16)
	m.a.Vec(amd64.Pcmpeqb, 3, l)
	m.a.Vec(amd64.Pcmpeqb, 5, u)
	m.a.Vec(amd64.Por, 3, 5)
	m.a.Vec(amd64.Por, 2, 3)
	m.a.VecMask(amd64.Pmovmskb, amd64.RAX, 2)
	m.a.Op(amd64.Test, amd64.RAX, amd64.RAX, false)
	m.a.Jcc(amd64.CondNE, amd64.Label(hit))
}

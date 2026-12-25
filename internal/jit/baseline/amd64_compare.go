//go:build (amd64 && !quickjs_blgen_arm64) || quickjs_blgen_amd64

package baseline

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// bigToHandler runs the comparison w at pc by its handler where R[A] is a
// BigInt, its number word from ShortIntBase up: the native handlers
// compare BigInts held in their Values themselves. A comparison with an
// upvalue whose branch goes forward compares two BigInts held in their
// Values here (bigUpval), the handler's what it does not.
func (c *Compiler) bigToHandler(pc int, w bytecode.RInstr) {
	a := &c.a
	not := a.NewLabel()
	a.Load(R9, R12, slotOff(w.A()))
	a.MovImm(RCX, c.l.ShortIntBase)
	a.Op(Cmp, R9, RCX, true)
	a.Jcc(CondB, not)
	if cond, ok := c.bigUpvalOK(pc, w); ok {
		handler := a.NewLabel()
		// R[A] in R9:R8, the upvalue in RAX:RBX, compared as bigCmp
		// compares, the upvalue first, as cmpUpval's ucomisd.
		c.bigOperand(w.A(), R9, R8, true, handler)
		c.upvalAddr(uint32(w.B()), handler)
		a.Load(RAX, RSI, 0)
		a.Load(RDX, RSI, 8)
		c.bigWords(RAX, RBX, true, handler)
		hiSame, done := a.NewLabel(), a.NewLabel()
		a.Op(Cmp, RBX, R8, true)
		a.Jcc(CondE, hiSame)
		a.MovImm(RCX, 1<<63)
		a.Op(Xor, RBX, RCX, true)
		a.Op(Xor, R8, RCX, true)
		a.Op(Cmp, RBX, R8, true)
		a.Jmp(done)
		a.Bind(hiSame)
		a.Op(Cmp, RAX, R9, true)
		a.Bind(done)
		c.jump(pc, w, pc+1+int(w.SC()), cond)
		a.Jmp(c.pcLabel(pc + 1))
		a.Bind(handler)
	}
	c.toHandler(pc, w)
	a.Bind(not)
}

// goCompare is the comparison w at pc made by Go (compare.go), the block
// written back and holding nothing: the call through callH, the pinned
// registers put back after, the branch taken to its target's start on 1,
// on at pc+1 on 2 -- past a jump to its code where cold, the code not
// falling into it -- and the instruction Go's to finish at its exit on 3.
// A backward branch's budget is the call's (nativeBLCompare).
func (c *Compiler) goCompare(pc int, w bytecode.RInstr, cold bool) {
	a := &c.a
	l := c.l
	after, exit := a.NewLabel(), a.NewLabel()
	a.MovAddr(RBX, uint64(c.t.CodeAddr)+uint64(pc)*8)
	a.Store(RDI, l.CtxIP, RBX)
	a.Store(RDI, l.CtxBudget, R11)
	a.LeaLabel(R8, after)
	a.Store(RDI, l.CtxAfter, R8)
	a.MovRR(RAX, R12)
	a.MovAddr(RBX, uint64(w))
	a.MovImm(RCX, uint64(pc))
	a.MovRR(RSI, RDI)
	a.MovAddr(RDX, l.BLCompareFn)
	a.JmpMem(RDI, l.CtxCallH)
	a.Bind(after)
	a.StoreImm(RDI, l.CtxAfter, 0)
	a.Load(R12, RDI, l.CtxRegs)
	a.Load(R13, RDI, l.CtxTable)
	a.Load(R15, RDI, l.CtxIC)
	a.Load(R11, RDI, l.CtxBudget)
	a.Load(R10, RDI, l.CtxTagBase)
	a.OpImm(Cmp, RAX, 3, false)
	a.Jcc(CondE, exit)
	c.laterK(coldItem{f: ckToExit, l: labs(exit), pc: int32(pc), w: w})
	target := pc + 1 + int(w.SC())
	if target < 0 || target >= len(c.t.Code) || !c.leader[target] {
		// Never the case of verified code: Go's.
		a.Jmp(exit)
		return
	}
	a.OpImm(Cmp, RAX, 1, false)
	a.Jcc(CondE, c.pcLabel(target))
	if cold {
		a.Jmp(c.pcLabel(pc + 1))
	}
}

// goProp is the megamorphic read or write w at pc made by Go (prop.go),
// the block written back and holding nothing: the call through callH,
// the pinned registers put back after, on at pc+1's entry on 1, the
// instruction Go's to finish at its exit on 3.
func (c *Compiler) goProp(pc int, w bytecode.RInstr) {
	a := &c.a
	l := c.l
	after, exit := a.NewLabel(), a.NewLabel()
	a.MovAddr(RBX, uint64(c.t.CodeAddr)+uint64(pc)*8)
	a.Store(RDI, l.CtxIP, RBX)
	a.Store(RDI, l.CtxBudget, R11)
	a.LeaLabel(R8, after)
	a.Store(RDI, l.CtxAfter, R8)
	a.MovRR(RAX, R12)
	a.MovAddr(RBX, uint64(w))
	a.MovImm(RCX, uint64(pc))
	a.MovRR(RSI, RDI)
	a.MovAddr(RDX, l.BLPropFn)
	a.JmpMem(RDI, l.CtxCallH)
	a.Bind(after)
	a.StoreImm(RDI, l.CtxAfter, 0)
	a.Load(R12, RDI, l.CtxRegs)
	a.Load(R13, RDI, l.CtxTable)
	a.Load(R15, RDI, l.CtxIC)
	a.Load(R11, RDI, l.CtxBudget)
	a.Load(R10, RDI, l.CtxTagBase)
	a.OpImm(Cmp, RAX, 1, false)
	a.Jcc(CondNE, exit)
	a.Jmp(c.pcEntry(pc + 1))
	a.Bind(exit)
	c.toExit(pc, w)
}

//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	a64 "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// bigToHandler is amd64's (amd64_compare.go).
func (c *Compiler) bigToHandler(pc int, w bytecode.RInstr) {
	a := &c.a
	not := a.NewLabel()
	a.Load(x5, rgs, slotOff(w.A()))
	c.lit(x6, c.l.ShortIntBase)
	a.Cmp(x5, x6, true)
	a.BCond(LO, not)
	if cond, ok := c.bigUpvalOK(pc, w); ok {
		handler := a.NewLabel()
		// R[A] in x5:x4, the upvalue in x1:x3, as amd64's.
		c.bigOperand(w.A(), x5, x4, true, handler)
		c.upvalAddr(uint32(w.B()), handler)
		a.Load(x1, x3, 0)
		a.Load(x2, x3, 8)
		c.bigWords(x1, x3, true, handler)
		hiSame, done := a.NewLabel(), a.NewLabel()
		a.Cmp(x3, x4, true)
		a.BCond(EQ, hiSame)
		c.logic(a64.Eor, x6, x3, 1<<63, true)
		c.logic(a64.Eor, x2, x4, 1<<63, true)
		a.Cmp(x6, x2, true)
		a.B(done)
		a.Bind(hiSame)
		a.Cmp(x1, x5, true)
		a.Bind(done)
		c.jump(pc, w, pc+1+int(w.SC()), cond.i())
		a.B(c.pcLabel(pc + 1))
		a.Bind(handler)
	}
	c.toHandler(pc, w)
	a.Bind(not)
}

// goCompare is amd64's (amd64_compare.go).
func (c *Compiler) goCompare(pc int, w bytecode.RInstr, cold bool) {
	a := &c.a
	l := c.l
	after, exit := a.NewLabel(), a.NewLabel()
	c.litOff(ip, uint64(c.t.CodeAddr), uint64(pc)*8)
	a.Store(ctx, l.CtxIP, ip)
	a.Store(ctx, l.CtxBudget, bud)
	a.Adr(x4, after)
	a.Store(ctx, l.CtxAfter, x4)
	a.Load(x1, ip, 0)
	a.MovRR(x0, rgs)
	a.MovImm(x2, uint64(pc))
	a.MovRR(x3, ctx)
	c.lit(26, l.BLCompareFn)
	a.Load(x16, ctx, l.CtxCallH)
	a.Br(x16)
	a.Bind(after)
	a.Store(ctx, l.CtxAfter, xzr)
	a.Load(rgs, ctx, l.CtxRegs)
	a.Load(tab, ctx, l.CtxTable)
	a.Load(icr, ctx, l.CtxIC)
	a.Load(bud, ctx, l.CtxBudget)
	a.Load(tag, ctx, l.CtxTagBase)
	a.CmpImm(x0, 3, true)
	a.BCond(EQ, exit)
	c.laterK(coldItem{f: ckToExit, l: labs(exit), pc: int32(pc), w: w})
	target := pc + 1 + int(w.SC())
	if target < 0 || target >= len(c.t.Code) || !c.leader[target] {
		a.B(exit)
		return
	}
	a.CmpImm(x0, 1, true)
	a.BCond(EQ, c.pcLabel(target))
	if cold {
		a.B(c.pcLabel(pc + 1))
	}
}

// goProp is amd64's (compare_amd64.go).
func (c *Compiler) goProp(pc int, w bytecode.RInstr) {
	a := &c.a
	l := c.l
	after, exit := a.NewLabel(), a.NewLabel()
	c.lit(ip, uint64(c.t.CodeAddr)+uint64(pc)*8)
	a.Store(ctx, l.CtxIP, ip)
	a.Store(ctx, l.CtxBudget, bud)
	a.Adr(x4, after)
	a.Store(ctx, l.CtxAfter, x4)
	a.Load(x1, ip, 0)
	a.MovRR(x0, rgs)
	a.MovImm(x2, uint64(pc))
	a.MovRR(x3, ctx)
	c.lit(26, l.BLPropFn)
	a.Load(x16, ctx, l.CtxCallH)
	a.Br(x16)
	a.Bind(after)
	a.Store(ctx, l.CtxAfter, xzr)
	a.Load(rgs, ctx, l.CtxRegs)
	a.Load(tab, ctx, l.CtxTable)
	a.Load(icr, ctx, l.CtxIC)
	a.Load(bud, ctx, l.CtxBudget)
	a.Load(tag, ctx, l.CtxTagBase)
	a.CmpImm(x0, 1, true)
	a.BCond(NE, exit)
	a.B(c.pcEntry(pc + 1))
	a.Bind(exit)
	c.toExit(pc, w)
}

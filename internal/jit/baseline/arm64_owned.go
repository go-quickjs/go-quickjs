//go:build arm64

package baseline

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// ownedCall is amd64's (amd64_owned.go).
func (c *Compiler) ownedCall(pc int, w bytecode.RInstr, i int) {
	a := &c.a
	l := c.l
	c.endBlock()
	c.leader[pc+1] = true
	if at := c.countAddr(w); at != 0 {
		c.lit(x4, at)
		a.Load(x5, x4, 0)
		a.AddImm(x5, x5, 1, true)
		a.Store(x4, 0, x5)
	}
	cont := a.NewLabel()
	a.Adr(x4, cont)
	a.Store(ctx, l.CtxBLRet, x4)
	a.Adr(x4, c.labels[pc+1])
	a.Store(ctx, l.CtxBLNext, x4)
	c.lit(ip, uint64(c.t.CodeAddr)+uint64(pc)*8)
	a.Load(x0, ip, 0)
	c.lit(x16, l.Owned[i])
	a.Br(x16)
	c.later(func() {
		back := a.NewLabel()
		c.throwPrefix(cont)
		c.link(back)
		c.lit(x16, l.OwnedCont)
		a.Br(x16)
		a.Bind(back)
		a.Load(x5, ctx, l.CtxV0)
		c.storeValue(w.B(), l.CtxV1, ctx)
		c.lit(tab, l.BLTable)
		a.Store(ctx, l.CtxTable, tab)
		a.B(c.labels[pc+1])
	})
	c.stats.Owned++
}

// throwPrefix is amd64's: the second address of the continuation cont,
// bound right after it, throwAt bytes, a jump to the exit stub through
// the table.
func (c *Compiler) throwPrefix(cont Label) {
	a := &c.a
	a.Fixed(throwAt, cont, func() {
		a.Load(x16, tab, c.l.ExitSlot)
		a.Br(x16)
	})
}

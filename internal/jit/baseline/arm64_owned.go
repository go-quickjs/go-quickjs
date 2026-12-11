//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// ownedCall is amd64's (amd64_owned.go).
func (c *Compiler) ownedCall(pc int, w bytecode.RInstr, i int) {
	a := &c.a
	l := c.l
	c.endBlock()
	c.leader[pc+1] = true
	cont := a.NewLabel()
	next := c.pcLabel(pc + 1)
	off := c.countOff(w)
	// The call's count taken up and the continuation's and next's
	// addresses in the context: by a stamp without a count, or with one
	// in Shared code, read from the context at an offset an AddImm takes
	// (below 4096); a template's own count's address is a literal
	// (countAt), which a stamp cannot hold, and is emitted directly.
	if off != 0 && c.t.Shared && off < 4096 {
		ops := [1]int64{int64(off)}
		labels := [2]Label{cont, next}
		if s := c.stampOfAt(&ownedCallCntStamp, (*Compiler).segOwnedCallCount, ownedCallCntOps0[:], labels[:]); s != nil {
			a.Stamp(s, ops[:], labels[:])
		} else {
			c.segOwnedCallCount(ops[:], labels[:])
		}
	} else if off == 0 {
		labels := [2]Label{cont, next}
		if s := c.stampOf(&ownedCallPlainSt, (*Compiler).segOwnedCallPlain, 0, labels[:]); s != nil {
			a.Stamp(s, nil, labels[:])
		} else {
			c.segOwnedCallPlain(nil, labels[:])
		}
	} else {
		c.countAt(x4, off)
		a.Load(x5, x4, 0)
		a.AddImm(x5, x5, 1, true)
		a.Store(x4, 0, x5)
		a.Adr(x4, cont)
		a.Store(ctx, l.CtxBLRet, x4)
		a.Adr(x4, next)
		a.Store(ctx, l.CtxBLNext, x4)
	}
	c.litOff(ip, uint64(c.t.CodeAddr), uint64(pc)*8)
	a.Load(x0, ip, 0)
	c.lit(x16, l.Owned[i])
	a.Br(x16)
	c.laterK(coldItem{f: ckOwnedCont, l: labs(cont), pc: int32(pc), w: w})
	c.stats.Owned++
}

// layOwnedCont is the owned call's return (amd64_owned.go's).
func (c *Compiler) layOwnedCont(k *coldItem) {
	a := &c.a
	l := c.l
	back := a.NewLabel()
	c.throwPrefix(k.lab(0))
	// The way back in x8, not lnk: x15 and x17 hold the returned value
	// until the routine keeps it.
	a.AdrJump(x8, back)
	c.lit(x16, l.OwnedCont)
	a.Br(x16)
	B := k.w.B()
	if slotForm(B) {
		marking, done := a.NewLabel(), a.NewLabel()
		ops := [1]int64{int64(B)}
		labels := [3]Label{back, marking, done}
		if s := c.stampOf(&ownedContBodyStamp, (*Compiler).segOwnedContBody, len(ops), labels[:]); s != nil {
			a.Stamp(s, ops[:], labels[:])
		} else {
			c.segOwnedContBody(ops[:], labels[:])
		}
		c.stub(stub{kind: stubImm, at: int32(marking), back: int32(done), to: int32(c.slotStoreRoutine()), imm: uint64(slotOff(B) + 8)})
	} else {
		a.Bind(back)
		a.Load(x5, ctx, l.CtxV0)
		c.storeValue(B, l.CtxV1, ctx)
	}
	c.lit(tab, l.BLTable)
	a.Store(ctx, l.CtxTable, tab)
	a.B(c.pcLabel(int(k.pc) + 1))
}

// throwPrefix is amd64's: the second address of the continuation cont,
// bound right after it, throwAt bytes, a jump to the exit stub through
// the table.
func (c *Compiler) throwPrefix(cont Label) {
	a := &c.a
	// In code without pools, a slot whose load is one instruction (a
	// multiple of 8 below 32K) has the run laid directly: the load, the
	// branch and two NOPs, throwAt's 16 bytes, the words Fixed lays.
	if a.Unpooled && c.l.ExitSlot >= 0 && uint32(c.l.ExitSlot)&^uint32(0x7FF8) == 0 {
		a.Load(x16, tab, c.l.ExitSlot)
		a.Br(x16)
		a.Word(0xD503201F)
		a.Word(0xD503201F)
		a.Bind(cont)
		return
	}
	a.Fixed(throwAt, cont, func() {
		a.Load(x16, tab, c.l.ExitSlot)
		a.Br(x16)
	})
}

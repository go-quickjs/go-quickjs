//go:build (amd64 && !quickjs_blgen_arm64) || quickjs_blgen_amd64

package baseline

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// ownedCall is the call w at pc made by the owned variant's handler i
// (owned.go): the block written back, the context's continuation and code
// past the call, RBX and RAX the instruction, and a jump to the handler;
// the continuation, cold, finishes the return there, its second address
// before it (throwPrefix).
func (c *Compiler) ownedCall(pc int, w bytecode.RInstr, i int) {
	a := &c.a
	l := c.l
	c.endBlock()
	c.leader[pc+1] = true
	cont := a.NewLabel()
	off := c.countOff(w)
	if !c.t.Shared {
		var countAddr uint64
		if off != 0 {
			countAddr = uint64(c.t.CountsAddr) + off
		}
		if c.ownedCallStamped(uint64(c.t.CodeAddr)+uint64(pc)*8, uint64(w), l.Owned[i], countAddr, cont, c.labels[pc+1]) {
			c.laterK(coldItem{f: ckOwnedCont, l: labs(cont), pc: int32(pc), w: w})
			c.stats.Owned++
			return
		}
	}
	if off != 0 {
		c.countAt(RCX, off)
		a.IncMem(RCX, 0)
	}
	a.LeaLabel(RCX, cont)
	a.Store(RDI, l.CtxBLRet, RCX)
	a.LeaLabel(RCX, c.labels[pc+1])
	a.Store(RDI, l.CtxBLNext, RCX)
	a.MovAddr(RBX, uint64(c.t.CodeAddr)+uint64(pc)*8)
	a.MovAddr(RAX, uint64(w))
	a.MovAddr(RDX, l.Owned[i])
	a.JmpReg(RDX)
	c.laterK(coldItem{f: ckOwnedCont, l: labs(cont), pc: int32(pc), w: w})
	c.stats.Owned++
}

// layOwnedCont is the owned call k.w's return at k.pc: the caller's state
// by blCont, back at R14; the value from the scratch into R[B]; the
// baseline table R13 again.
func (c *Compiler) layOwnedCont(k *coldItem) {
	if c.layOwnedContStamped(k) {
		return
	}
	a := &c.a
	l := c.l
	back := a.NewLabel()
	c.throwPrefix(k.lab(0))
	a.LeaLabel(R14, back)
	a.JmpLabelMem(c.word(l.OwnedCont))
	a.Bind(back)
	a.Load(R9, RDI, l.CtxV0)
	c.storeValue(k.w.B(), l.CtxV1, RDI)
	a.LoadLabel(R13, c.word(l.BLTable))
	a.Store(RDI, l.CtxTable, R13)
	a.Jmp(c.labels[k.pc+1])
}

// throwPrefix lays the second address of the continuation cont, bound
// right after it: throwAt bytes, a jump to the exit stub through the
// table. Go enters it with the caller the top frame, RBX its call and
// the context's miss set (vm's nativeThrow), and the exit stub's call of
// the call's miss function throws what the caller's state has pending:
// the continuation's handler search. R13 is the context's table, which
// has the exit stub's slot, as the baseline table has, in every tier a
// frame of baseline code's callee runs in.
func (c *Compiler) throwPrefix(cont Label) {
	a := &c.a
	start := a.Len()
	a.JmpMem(R13, c.l.ExitSlot)
	a.Nop(throwAt - (a.Len() - start))
	a.Bind(cont)
}

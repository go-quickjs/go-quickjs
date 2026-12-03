//go:build amd64

package baseline

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The amd64 compiler's shared routines and its ways into the handlers.

// toHandler is the jump into the handler of the instruction at pc, the
// frame written: RBX and RAX set, and the table's jump.
func (c *Compiler) toHandler(pc int, w bytecode.RInstr) {
	a := &c.a
	a.MovAddr(RBX, uint64(c.t.CodeAddr)+uint64(pc)*8)
	a.MovAddr(RAX, uint64(w))
	if op := w.Op(); c.t.Plain && c.l.Plain[op] != 0 {
		a.LoadLabel(RDX, c.plainAddr(op))
		a.JmpReg(RDX)
		return
	}
	a.JmpMem(R13, c.handlerOff(w.Op()))
}

// plainAddr is the label of the compile's word of op's plain handler's
// address, laid with its cold code.
func (c *Compiler) plainAddr(op bytecode.ROp) Label {
	if l, ok := c.plains[op]; ok {
		return l
	}
	a := &c.a
	l := a.NewLabel()
	c.plains[op] = l
	addr := c.l.Plain[op]
	c.later(func() {
		a.Align(8)
		a.Bind(l)
		a.Quad(addr)
	})
	return l
}

// toExit is the jump of the instruction at pc to Go, through the exit
// stub (goSite): RBX and RAX set, as toHandler sets them.
func (c *Compiler) toExit(pc int, w bytecode.RInstr) {
	a := &c.a
	a.MovAddr(RBX, uint64(c.t.CodeAddr)+uint64(pc)*8)
	a.MovAddr(RAX, uint64(w))
	a.JmpMem(R13, c.l.ExitSlot)
}

// layStub lays s's code.
func (c *Compiler) layStub(s stub) {
	a := &c.a
	a.Bind(s.at)
	switch s.kind {
	case stubNaN:
		a.LoadSD(s.x, RDI, c.l.CtxNaN)
		a.Jmp(s.back)
	case stubLea:
		a.Lea(RAX, R12, s.off)
		a.LeaLabel(R14, s.back)
		a.Jmp(s.to)
	case stubLink:
		a.LeaLabel(R14, s.back)
		a.Jmp(s.to)
	case stubImm:
		a.MovImm(RAX, s.imm)
		a.LeaLabel(R14, s.back)
		a.Jmp(s.to)
	case stubStoreAt:
		a.Lea(RAX, RAX, 8)
		a.CmpMem(R8, RAX, 0, true)
		a.Jcc(CondE, s.back)
		a.MovRR(RCX, R8)
		a.LeaLabel(R14, s.back)
		a.Jmp(s.to)
	case stubMiss:
		c.count(c.t.Misses, s.op)
		a.MovImm(RCX, s.imm)
		a.Jmp(s.to)
	}
}

// spillOf is the misses' way into their handlers that writes the
// descriptor desc's slots first (spillRoutine), shared by every miss
// whose block has the same, or the way of no write-back where desc is -1.
func (c *Compiler) spillOf(desc Label) Label {
	if desc < 0 {
		return c.spillRoutine(false)
	}
	if l, ok := c.spills[desc]; ok {
		return l
	}
	a := &c.a
	l := a.NewLabel()
	c.spills[desc] = l
	spill := c.spillRoutine(true)
	c.later(func() {
		a.Bind(l)
		LeaData(a, RDX, desc)
		a.Jmp(spill)
	})
	return l
}

// spillRoutine is the misses' shared way into a handler: the instruction
// ECX says -- its pc above its handler's slot in the table
// (missHandlerBits) -- run by its handler, the slots of the write-back
// descriptor at RDX written first where wb.
func (c *Compiler) spillRoutine(wb bool) Label {
	a := &c.a
	if c.spill[0] < 0 {
		c.spill[0], c.spill[1] = a.NewLabel(), a.NewLabel()
		routine := c.wbRoutine()
		c.later(func() {
			a.Bind(c.spill[1])
			cont := a.NewLabel()
			a.Store(RDI, c.l.CtxScratch+16, RCX)
			a.LeaLabel(R14, cont)
			a.Jmp(routine)
			a.Bind(cont)
			a.Load(RCX, RDI, c.l.CtxScratch+16)
			a.Bind(c.spill[0])
			a.MovRR32(RDX, RCX)
			a.OpImm(And, RDX, 1<<missHandlerBits-1, false)
			a.ShiftImm(Shr, RCX, missHandlerBits-3, false)
			a.OpImm(And, RCX, -8, false)
			a.MovAddr(RBX, uint64(c.t.CodeAddr))
			a.Op(Add, RBX, RCX, true)
			a.Load(RAX, RBX, 0)
			if c.t.Plain && c.l.PlainTable != 0 {
				// The instruction's plain handler, by its operation, as
				// the plain dispatcher dispatches it.
				a.MovZX8(RDX, RAX)
				a.MovAddr(RCX, uint64(c.l.PlainTable))
				a.JmpIdx(RCX, RDX, 8, 0)
			} else {
				a.JmpIdx(R13, RDX, 8, 0)
			}
		})
	}
	if wb {
		return c.spill[1]
	}
	return c.spill[0]
}

// layWB lays the write-back routine (wbRoutine), of the registers the
// compile's descriptors name: each register's number to its slot, a NaN
// made the canonical one, then each slot's pointer word cleared, its
// offset in the descriptor counted in RCX. A store while the collector
// marks is the barrier routine's, the count, the descriptor's place and
// the link kept in the context's scratch meanwhile.
func (c *Compiler) layWB() {
	c.wbLaid = true
	a := &c.a
	l := c.l
	a.Bind(c.wb)
	for i, x := range cacheRegs[:c.wbRegs] {
		next, nan, store := a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.LoadU16(RAX, RDX, int32(2*i))
		a.Op(Test, RAX, RAX, false)
		a.Jcc(CondE, next)
		a.ShiftImm(Shl, RAX, 4, false)
		a.SSEOp(UcomiSD, x, x)
		a.Jcc(CondP, nan)
		a.Bind(store)
		a.StoreSDIdx(R12, RAX, 1, -16, x)
		a.Jmp(next)
		a.Bind(nan)
		a.LoadSD(x, RDI, l.CtxNaN)
		a.Jmp(store)
		a.Bind(next)
	}
	loop, next, bar, back := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Op(Xor, RCX, RCX, false)
	a.Bind(loop)
	a.LoadU16Idx(RAX, RDX, RCX, 0)
	a.Op(Test, RAX, RAX, false)
	a.Jcc(CondE, next)
	a.ShiftImm(Shl, RAX, 4, false)
	a.CmpIdxImm8(R12, RAX, 1, -8, 0)
	a.Jcc(CondE, next)
	a.LeaIdx(RAX, R12, RAX, 1, -8)
	TestMarking(a)
	a.Jcc(CondNE, bar)
	a.StoreImm(RAX, 0, 0)
	a.Bind(next)
	a.OpImm(Add, RCX, 2, false)
	a.OpImm(Cmp, RCX, int32(2*c.wbRegs), false)
	a.Jcc(CondB, loop)
	a.JmpReg(R14)
	a.Bind(bar)
	a.Store(RDI, l.CtxScratch+48, R14)
	a.Store(RDI, l.CtxScratch+56, RDX)
	a.Store(RDI, l.CtxScratch+64, RCX)
	a.Op(Xor, RCX, RCX, false)
	a.LeaLabel(R14, back)
	a.Jmp(c.barrier)
	a.Bind(back)
	a.Load(R14, RDI, l.CtxScratch+48)
	a.Load(RDX, RDI, l.CtxScratch+56)
	a.Load(RCX, RDI, l.CtxScratch+64)
	a.Jmp(next)
}

// loaderOf is the routine that loads snap's slots, each loaded and
// checked to be a number, then on at RCX; where one is not, the
// instruction RBX's miss word names (missWord) is run by its handler
// (loadFailRoutine). A block's entries hold its slots in the order it
// loaded them, so that the routine is its last slot's load and a jump to
// the routine of the slots before it, which the entries before share.
func (c *Compiler) loaderOf(snap []centry) Label {
	if len(snap) == 0 {
		if c.loadDone < 0 {
			a := &c.a
			c.loadDone = a.NewLabel()
			c.later(func() {
				a.Bind(c.loadDone)
				a.JmpReg(RCX)
			})
		}
		return c.loadDone
	}
	key := loadKeyOf(snap)
	if l, ok := c.loaders[key]; ok {
		return l
	}
	a := &c.a
	l := a.NewLabel()
	c.loaders[key] = l
	e := snap[len(snap)-1]
	next := c.loaderOf(snap[:len(snap)-1])
	fail := c.loadFailRoutine()
	c.later(func() {
		a.Bind(l)
		a.CmpMem(R10, R12, slotOff(e.slot), true)
		a.Jcc(CondBE, fail)
		a.LoadSD(e.x, R12, slotOff(e.slot))
		a.Jmp(next)
	})
	return l
}

// loadFailRoutine is the loaders' shared way out where a slot is not a
// number: the instruction RBX's miss word names run by its handler, as a
// miss with nothing to write back, the frame staying in the baseline
// table. The handler goes on at its successor's entry, whose loads fail
// as well while the slot is no number, so that the rest of the block runs
// by the handlers; the next block's start, which holds nothing, is this
// code's again.
func (c *Compiler) loadFailRoutine() Label {
	if c.loadFail >= 0 {
		return c.loadFail
	}
	a := &c.a
	c.loadFail = a.NewLabel()
	spill := c.spillRoutine(false)
	c.later(func() {
		a.Bind(c.loadFail)
		if c.t.EntryFails != 0 {
			a.MovAddr(RAX, uint64(c.t.EntryFails))
			a.IncMem(RAX, 0)
		}
		a.MovRR32(RCX, RBX)
		a.Jmp(spill)
	})
	return c.loadFail
}

// entryStub is the entry of the instruction at pc in a block whose slots
// are held: those slots loaded from the frame and checked to be numbers,
// and where one is not, the instruction run by its handler. The fall
// through from the instruction before goes on past it.
func (c *Compiler) entryStub(pc int) {
	a := &c.a
	snap := c.snapshot()
	load := c.loaderOf(snap)
	word, ok := c.missWord(pc, c.t.Code[pc])
	if !ok {
		panic("baseline: an entry past the miss word's pc")
	}
	c.later(func() {
		a.Bind(c.entry[pc])
		a.MovImm(RBX, word)
		a.LeaLabel(RCX, c.labels[pc])
		a.Jmp(load)
	})
}

// count adds one to a tool's count of op at counts, where it counts.
func (c *Compiler) count(counts uintptr, op bytecode.ROp) {
	if counts == 0 {
		return
	}
	a := &c.a
	a.MovAddr(RAX, uint64(counts)+8*uint64(op))
	a.IncMem(RAX, 0)
}

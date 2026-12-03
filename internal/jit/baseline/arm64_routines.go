//go:build arm64

package baseline

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	a64 "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// The arm64 compiler's shared routines and its ways into the handlers
// (amd64_routines.go's in amd64's).

// toHandler is the jump into the handler of the instruction at pc, the
// frame written: x19 its address, x0 its word, read from it, and the
// table's jump through x16.
func (c *Compiler) toHandler(pc int, w bytecode.RInstr) {
	a := &c.a
	c.lit(ip, uint64(c.t.CodeAddr)+uint64(pc)*8)
	a.Load(x0, ip, 0)
	if op := w.Op(); c.t.Plain && c.l.Plain[op] != 0 {
		c.lit(x16, c.l.Plain[op])
		a.Br(x16)
		return
	}
	a.Load(x16, tab, c.handlerOff(w.Op()))
	a.Br(x16)
}

// toExit is the jump of the instruction at pc to Go, through the exit
// stub (goSite): x19 and x0 set, as toHandler sets them.
func (c *Compiler) toExit(pc int, w bytecode.RInstr) {
	a := &c.a
	c.lit(ip, uint64(c.t.CodeAddr)+uint64(pc)*8)
	a.Load(x0, ip, 0)
	a.Load(x16, tab, c.l.ExitSlot)
	a.Br(x16)
}

// layStub lays s's code.
func (c *Compiler) layStub(s stub) {
	a := &c.a
	a.Bind(s.at)
	switch s.kind {
	case stubNaN:
		a.LoadF(s.x, ctx, c.l.CtxNaN)
		a.B(s.back)
	case stubLea:
		a.AddImm(x0, rgs, int64(s.off), true)
		c.link(s.back)
		a.B(s.to)
	case stubLink:
		c.link(s.back)
		a.B(s.to)
	case stubImm:
		a.MovImm(x0, s.imm)
		c.link(s.back)
		a.B(s.to)
	case stubStoreAt:
		a.AddImm(x0, x0, 8, true)
		a.Load(x6, x0, 0)
		a.Cmp(x4, x6, true)
		a.BCond(EQ, s.back)
		a.MovRR(x1, x4)
		c.link(s.back)
		a.B(s.to)
	case stubMiss:
		c.count(c.t.Misses, s.op)
		a.MovImm(x1, s.imm)
		a.B(s.to)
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
		a.Adr(x2, desc)
		a.B(spill)
	})
	return l
}

// spillRoutine is the misses' shared way into a handler: the instruction
// x1 says -- its pc above its handler's slot in the table
// (missHandlerBits) -- run by its handler, the slots of the write-back
// descriptor at x2 written first where wb.
func (c *Compiler) spillRoutine(wb bool) Label {
	a := &c.a
	if c.spill[0] < 0 {
		c.spill[0], c.spill[1] = a.NewLabel(), a.NewLabel()
		routine := c.wbRoutine()
		c.later(func() {
			a.Bind(c.spill[1])
			cont := a.NewLabel()
			a.Store(ctx, c.l.CtxScratch+16, x1)
			c.link(cont)
			a.B(routine)
			a.Bind(cont)
			a.Load(x1, ctx, c.l.CtxScratch+16)
			a.Bind(c.spill[0])
			a.AndImm(x2, x1, 1<<missHandlerBits-1, true)
			a.ShiftImm(a64.Lsr, x1, x1, missHandlerBits, true)
			c.lit(ip, uint64(c.t.CodeAddr))
			a.AddLsl(ip, ip, x1, 3)
			a.Load(x0, ip, 0)
			if c.t.Plain && c.l.PlainTable != 0 {
				// The instruction's plain handler, by its operation, as
				// the plain dispatcher dispatches it.
				a.Ubfx(x2, x0, 0, 8)
				c.lit(x1, uint64(c.l.PlainTable))
				a.LoadIdx(x16, x1, x2, true)
			} else {
				a.LoadIdx(x16, tab, x2, true)
			}
			a.Br(x16)
		})
	}
	if wb {
		return c.spill[1]
	}
	return c.spill[0]
}

// layWB lays the write-back routine (wbRoutine) of the descriptor at x2,
// on at lnk: of the registers the compile's descriptors name, each
// register's number to its slot, a NaN made the canonical one, then each
// slot's pointer word cleared, its offset in the descriptor counted in
// x1. A store while the collector marks is the barrier routine's, the
// count, the descriptor's place and the link kept in the context's
// scratch meanwhile.
func (c *Compiler) layWB() {
	c.wbLaid = true
	a := &c.a
	l := c.l
	a.Bind(c.wb)
	for i, x := range cacheRegs[:c.wbRegs] {
		next, nan, store := a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.LoadU16(x0, x2, int32(2*i))
		a.Cbz(x0, next, false)
		a.AddLsl(x0, rgs, x0, 4)
		a.FCmp(x, x)
		a.BCond(VS, nan)
		a.Bind(store)
		a.StoreF(x0, -16, x)
		a.B(next)
		a.Bind(nan)
		a.LoadF(x, ctx, l.CtxNaN)
		a.B(store)
		a.Bind(next)
	}
	loop, next, bar, back := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.MovImm(x1, 0)
	a.Bind(loop)
	a.LoadU16Idx(x0, x2, x1)
	a.Cbz(x0, next, false)
	a.AddLsl(x0, rgs, x0, 4)
	a.AddImm(x0, x0, -8, true)
	a.Load(x6, x0, 0)
	a.Cbz(x6, next, true)
	c.testMarking(bar)
	a.Store(x0, 0, xzr)
	a.Bind(next)
	a.AddImm(x1, x1, 2, true)
	a.CmpImm(x1, int64(2*c.wbRegs), true)
	a.BCond(LO, loop)
	a.Br(lnk)
	a.Bind(bar)
	a.Store(ctx, l.CtxScratch+48, lnk)
	a.Store(ctx, l.CtxScratch+56, x2)
	a.Store(ctx, l.CtxScratch+64, x1)
	a.MovImm(x1, 0)
	c.link(back)
	a.B(c.barrier)
	a.Bind(back)
	a.Load(lnk, ctx, l.CtxScratch+48)
	a.Load(x2, ctx, l.CtxScratch+56)
	a.Load(x1, ctx, l.CtxScratch+64)
	a.B(next)
}

// count adds one to a tool's count of op at counts, where it counts.
func (c *Compiler) count(counts uintptr, op bytecode.ROp) {
	if counts == 0 {
		return
	}
	a := &c.a
	c.lit(x0, uint64(counts)+8*uint64(op))
	a.Load(x6, x0, 0)
	a.AddImm(x6, x6, 1, true)
	a.Store(x0, 0, x6)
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
		a.MovImm(ip, word)
		a.AdrJump(x1, c.labels[pc])
		a.B(load)
	})
}

// loaderOf is the routine that loads snap's slots, each loaded and
// checked to be a number, then on at x1; where one is not, the
// instruction x19's miss word names (missWord) is run by its handler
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
				a.Br(x1)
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
		c.ldSlot(x6, e.slot)
		a.Cmp(x6, tag, true)
		a.BCond(HS, fail)
		a.LoadF(e.x, rgs, slotOff(e.slot))
		a.B(next)
	})
	return l
}

// loadFailRoutine is the loaders' shared way out where a slot is not a
// number: the instruction x19's miss word names run by its handler, as a
// miss with nothing to write back, the frame staying in the baseline
// table (amd64_routines.go's).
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
			c.lit(x0, uint64(c.t.EntryFails))
			a.Load(x6, x0, 0)
			a.AddImm(x6, x6, 1, true)
			a.Store(x0, 0, x6)
		}
		a.MovRR(x1, ip)
		a.B(spill)
	})
	return c.loadFail
}

// plainAddr is never asked for on arm64, whose templates load a plain
// handler's address as a literal (lit).

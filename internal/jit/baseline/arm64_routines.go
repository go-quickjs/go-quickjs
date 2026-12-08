//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import (
	"errors"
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
	c.litOff(ip, uint64(c.t.CodeAddr), uint64(pc)*8)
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
	c.litOff(ip, uint64(c.t.CodeAddr), uint64(pc)*8)
	a.Load(x0, ip, 0)
	a.Load(x16, tab, c.l.ExitSlot)
	a.Br(x16)
}

// layStub lays s's code, s the compile's own entry of its stubs, read in
// place: its way to its routine by a stamp where stampOf gives one, and
// an immediate below 65536 by MovImm's one word (MOVZ), written at once.
// A miss counts where the template counts misses.
func (c *Compiler) layStub(s *stub) {
	a := &c.a
	a.Bind(s.stubAt())
	switch s.kind {
	case stubNaN:
		a.LoadF(s.x, ctx, c.l.CtxNaN)
		a.B(s.stubBack())
	case stubLea:
		a.AddImm(x0, rgs, int64(s.off), true)
		c.link(s.stubBack())
		c.jmpTo(s.stubTo())
	case stubLink:
		labels := [2]Label{s.stubBack(), s.stubTo()}
		if st := c.stampOf(&stubLinkStamp, (*Compiler).segStubLink, 0, len(labels)); st != nil {
			a.Stamp(st, nil, labels[:])
		} else {
			c.segStubLink(nil, labels[:])
		}
	case stubImm:
		if s.imm < 65536 {
			a.Word(0xD2800000 | uint32(s.imm)<<5 | uint32(x0))
		} else {
			a.MovImm(x0, s.imm)
		}
		labels := [2]Label{s.stubBack(), s.stubTo()}
		if st := c.stampOf(&stubLinkStamp, (*Compiler).segStubLink, 0, len(labels)); st != nil {
			a.Stamp(st, nil, labels[:])
		} else {
			c.segStubLink(nil, labels[:])
		}
	case stubStoreAt:
		labels := [2]Label{s.stubBack(), s.stubTo()}
		if st := c.stampOf(&stubStoreAtStamp, (*Compiler).segStubStoreAt, 0, len(labels)); st != nil {
			a.Stamp(st, nil, labels[:])
		} else {
			c.segStubStoreAt(nil, labels[:])
		}
	case stubMiss:
		if c.t.Misses != 0 || c.t.MegaMisses != 0 {
			c.count(c.t.Misses, s.op)
			if h := int(s.imm & (1<<missHandlerBits - 1)); h >= missMegaSlot {
				c.count(c.t.MegaMisses, bytecode.ROp(h-missMegaSlot))
			}
		}
		if s.imm < 65536 {
			a.Word(0xD2800000 | uint32(s.imm)<<5 | uint32(x1))
		} else {
			a.MovImm(x1, s.imm)
		}
		c.jmpTo(s.stubTo())
	}
}

// spillOf is the misses' way into their handlers that writes the
// descriptor desc's slots first (spillRoutine), shared by every miss
// whose block has the same, or the way of no write-back where desc is -1.
func (c *Compiler) spillOf(desc Label) Label {
	if desc < 0 {
		return c.spillRoutine(false)
	}
	if desc == c.lastSpill.desc {
		return c.lastSpill.l
	}
	hs := hash64(uint64(desc))
	if l, ok := c.spills.get(desc, hs); ok {
		c.lastSpill.desc, c.lastSpill.l = desc, l
		return l
	}
	a := &c.a
	l := a.NewLabel()
	c.spills.put(desc, hs, l)
	c.lastSpill.desc, c.lastSpill.l = desc, l
	spill := c.spillRoutine(true)
	c.laterK(coldItem{f: ckSpillOf, l: labs(l, desc, spill)})
	return l
}

// laySpillOf is spillOf's way at k's label 0: the descriptor at its label
// 1, and the spill routine at its label 2.
func (c *Compiler) laySpillOf(k *coldItem) {
	c.a.Bind(k.lab(0))
	c.a.Adr(x2, k.lab(1))
	c.jmpTo(k.lab(2))
}

// spillRoutine is the misses' shared way into a handler: the instruction
// x1 says -- its pc above its handler's slot in the table
// (missHandlerBits) -- run by its handler, or entered at its megamorphic
// step where the slot is missMegaSlot or past (megaTails); the slots of
// the write-back descriptor at x2 written first where wb.
func (c *Compiler) spillRoutine(wb bool) Label {
	a := &c.a
	if c.shared() {
		id := rSpill
		if c.t.Plain {
			id = rSpillPlain
		}
		if wb {
			id++
		}
		return c.routine(id)
	}
	if c.spill[0] < 0 {
		c.spill[0], c.spill[1] = a.NewLabel(), a.NewLabel()
		routine := c.wbRoutine()
		plain := c.t.Plain && c.l.CtxPlainTable != 0
		k := coldItem{f: ckSpillRoutine, l: labs(c.spill[0], c.spill[1], routine)}
		if plain {
			k.b = 1
		}
		c.laterK(k)
	}
	if wb {
		return c.spill[1]
	}
	return c.spill[0]
}

// megaTails is amd64's: from a miss's way, where the word's slot, in
// slot, is missMegaSlot or past, to the megamorphic step it says
// (megaStep); on where not.
func (c *Compiler) megaTails(slot Reg) {
	a := &c.a
	handler := a.NewLabel()
	var tails [len(MegaOps)]Label
	a.CmpImm(slot, int64(missMegaSlot), false)
	a.BCond(LO, handler)
	for i := range len(MegaOps) - 1 {
		tails[i] = a.NewLabel()
		a.CmpImm(slot, int64(missMegaSlot+i), false)
		a.BCond(EQ, tails[i])
	}
	c.megaStep(len(MegaOps)-1, handler)
	for i := range len(MegaOps) - 1 {
		a.Bind(tails[i])
		c.megaStep(i, handler)
	}
	a.Bind(handler)
}

// megaStep is amd64's: from a miss's way, the instruction's address in
// x19 and the instruction in x0, to the handler's megamorphic step of
// MegaOps[i] (Layout's MegaEntry, by the plain table), the object in x3
// -- for get_method_w the receiver in the scratch's word too, for set_prop
// the address of the value's register in x2 (nativegen's noteMegaEntry);
// to handler with the handler's slot in x2 where the register holds no
// object.
func (c *Compiler) megaStep(i int, handler Label) {
	a := &c.a
	op := MegaOps[i]
	obj := uint8(32) // B
	if op == bytecode.RSetProp {
		obj = 16 // A
	}
	notObject := a.NewLabel()
	a.Ubfx(x3, x0, obj, 16)
	a.AddLsl(x3, rgs, x3, 4)
	a.Load(x5, x3, slotOff(0))
	c.isObject(x5, notObject)
	a.Load(x3, x3, slotOff(0)+8)
	switch op {
	case bytecode.RGetMethodW:
		a.Store(ctx, c.l.CtxScrV0, x3)
	case bytecode.RSetProp:
		// B, the value's register.
		a.Ubfx(x2, x0, 32, 16)
		a.AddLsl(x2, rgs, x2, 4)
	}
	a.Load(x16, ctx, c.l.CtxPlainTable)
	a.Load(x16, x16, c.l.PlainMegaSlot+8*int32(i))
	a.Br(x16)
	a.Bind(notObject)
	a.MovImm(x2, uint64(c.handlerOff(op)/8))
	a.B(handler)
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
	phase2 := a.NewLabel()
	for i, x := range cacheRegs[:c.wbRegs] {
		next, nan, store := a.NewLabel(), a.NewLabel(), a.NewLabel()
		if i > 0 {
			// Past the descriptor's last register: its pointer words.
			a.LoadU16(x6, x2, descCount)
			a.CmpImm(x6, int64(2*i), true)
			a.BCond(LS, phase2)
		}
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
	a.Bind(phase2)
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
	a.LoadU16(x6, x2, descCount)
	a.Cmp(x1, x6, true)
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
	c.litOff(x0, uint64(counts), 8*uint64(op))
	a.Load(x6, x0, 0)
	a.AddImm(x6, x6, 1, true)
	a.Store(x0, 0, x6)
}

// entryStub is the entry of the instruction at pc in a block whose slots
// are held: those slots loaded from the frame and checked to be numbers,
// and where one is not, the instruction run by its handler. The fall
// through from the instruction before goes on past it.
func (c *Compiler) entryStub(pc int) {
	var ep uint16
	if c.cache.ep {
		ep = 1
	}
	if c.cache.n == 0 {
		// The epochs' base alone held.
		c.laterK(coldItem{f: ckEntry, l: labs(-1), pc: int32(pc), r: [2]uint16{ep}})
		return
	}
	load := c.cacheLoader()
	word, ok := c.missWord(pc, c.t.Code[pc])
	if !ok {
		panic("baseline: an entry past the miss word's pc")
	}
	c.laterK(coldItem{f: ckEntry, l: labs(load), pc: int32(pc), n: word, r: [2]uint16{ep}})
}

// layEntry is the entry of the instruction at k.pc in a block whose slots
// are held (amd64_routines.go's), the epochs' base found again first
// where the block holds it.
func (c *Compiler) layEntry(k *coldItem) {
	a := &c.a
	a.Bind(c.entry[k.pc])
	if k.r[0] != 0 {
		c.epochsFind()
	}
	if k.l[0] < 0 {
		a.B(c.labels[k.pc])
		return
	}
	a.MovImm(ip, k.n)
	a.AdrJump(x1, c.labels[k.pc])
	a.B(k.lab(0))
}

// layLoader is a loader's last load (amd64_routines.go's).
func (c *Compiler) layLoader(k *coldItem) {
	a := &c.a
	a.Bind(k.lab(0))
	c.ldSlot(x6, k.r[0])
	a.Cmp(x6, tag, true)
	a.BCond(HS, k.lab(1))
	a.LoadF(k.x, rgs, slotOff(k.r[0]))
	c.jmpTo(k.lab(2))
}

// loaderOf is the routine that loads snap's slots, each loaded and
// checked to be a number, then on at x1; where one is not, the
// instruction x19's miss word names (missWord) is run by its handler
// (loadFailRoutine). A block's entries hold its slots in the order it
// loaded them, so that the routine is its last slot's load and a jump to
// the routine of the slots before it, which the entries before share.
func (c *Compiler) loaderOf(snap []centry) Label {
	if len(snap) == 0 {
		if c.loadDone < 0 && !c.sharedRoutine(&c.loadDone, rLoadDone) {
			a := &c.a
			c.loadDone = a.NewLabel()
			c.laterK(coldItem{f: ckLoadDone, l: labs(c.loadDone)})
		}
		return c.loadDone
	}
	key := loadKeyOf(snap)
	if c.lastLoad.l >= 0 && key == c.lastLoad.key {
		// A block's entries one after another, holding the same.
		return c.lastLoad.l
	}
	hk := key.hash()
	if l, ok := c.loaders.get(key, hk); ok {
		c.lastLoad.key, c.lastLoad.l = key, l
		return l
	}
	a := &c.a
	l := a.NewLabel()
	c.loaders.put(key, hk, l)
	c.lastLoad.key, c.lastLoad.l = key, l
	e := snap[len(snap)-1]
	next := c.loaderOf(snap[:len(snap)-1])
	fail := c.loadFailRoutine()
	c.laterK(coldItem{f: ckLoader, l: labs(l, fail, next), r: [2]uint16{e.slot}, x: e.x})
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
	if c.t.EntryFails == 0 {
		id := rLoadFail
		if c.t.Plain {
			id = rLoadFailPlain
		}
		if c.sharedRoutine(&c.loadFail, id) {
			return c.loadFail
		}
	}
	a := &c.a
	c.loadFail = a.NewLabel()
	spill := c.spillRoutine(false)
	c.laterK(coldItem{f: ckLoadFail, l: labs(c.loadFail, spill), n: uint64(c.t.EntryFails)})
	return c.loadFail
}

// layLoadFail lays loadFailRoutine's routine at k's label 0: the count of
// entry failures at k.n where it counts, and on to the spill routine at its
// label 1 with the instruction's word.
func (c *Compiler) layLoadFail(k *coldItem) {
	a := &c.a
	a.Bind(k.lab(0))
	if fails := k.n; fails != 0 {
		c.lit(x0, fails)
		a.Load(x6, x0, 0)
		a.AddImm(x6, x6, 1, true)
		a.Store(x0, 0, x6)
	}
	a.MovRR(x1, ip)
	c.jmpTo(k.lab(1))
}

// layLoadDone lays the loaders' last jump, at k's label 0.
func (c *Compiler) layLoadDone(k *coldItem) {
	c.a.Bind(k.lab(0))
	c.a.Br(x1)
}

// plainAddr is never asked for on arm64, whose templates load a plain
// handler's address as a literal (lit).

// nearMissed reports whether err is Finish's of a branch past its reach
// in code emitted without pools (archReset).
func (c *Compiler) nearMissed(err error) bool { return errors.Is(err, a64.ErrOutOfRange) }

// jmpTo jumps to l: a routine's jump (routine) as any label, the compile's
// one load of its address and jump to it (layRoutineJumps) shared by
// every stub and cold piece that goes there, rather than a load of its
// own each -- a cold path's one branch more, a literal's table and fixup
// fewer at each.
func (c *Compiler) jmpTo(l Label) { c.a.B(l) }

// layRoutineJumps lays the compile's jumps to the routines it asked for
// (routine), each a load of the routine's address and a jump to it.
func (c *Compiler) layRoutineJumps() {
	a := &c.a
	for _, id := range c.rused {
		a.Bind(c.rlab[id])
		if off, ok := c.ctxRoutine(int(id)); ok {
			a.Load(x16, ctx, off)
		} else {
			c.lit(x16, c.l.Routines[id])
		}
		a.Br(x16)
	}
}

// laySpillRoutine lays spillRoutine's routine: at k's label 1 the write-back routine at
// its label 2 first, at its label 0 without; to the plain handler where k.b
// is 1.
func (c *Compiler) laySpillRoutine(k *coldItem) {
	a := &c.a
	l0, l1, routine, plain := k.lab(0), k.lab(1), k.lab(2), k.b == 1
	a.Bind(l1)
	cont := a.NewLabel()
	a.Store(ctx, c.l.CtxScratch+16, x1)
	c.link(cont)
	a.B(routine)
	a.Bind(cont)
	a.Load(x1, ctx, c.l.CtxScratch+16)
	a.Bind(l0)
	a.AndImm(x2, x1, 1<<missHandlerBits-1, true)
	a.ShiftImm(a64.Lsr, x1, x1, missHandlerBits, true)
	a.Load(ip, ctx, c.l.CtxCodeBase)
	a.AddLsl(ip, ip, x1, 3)
	a.Load(x0, ip, 0)
	if c.megaSteps() {
		// A miss of a site's entries, at a step of MegaOps'.
		c.megaTails(x2)
	}
	if plain {
		// The instruction's plain handler, by its operation, as
		// the plain dispatcher dispatches it.
		a.Ubfx(x2, x0, 0, 8)
		a.Load(x1, ctx, c.l.CtxPlainTable)
		a.LoadIdx(x16, x1, x2, true)
	} else {
		a.LoadIdx(x16, tab, x2, true)
	}
	a.Br(x16)
}

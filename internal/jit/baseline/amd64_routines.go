//go:build (amd64 && !quickjs_blgen_arm64) || quickjs_blgen_amd64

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
		a.JmpLabelMem(c.plainAddr(op))
		return
	}
	a.JmpMem(R13, c.handlerOff(w.Op()))
}

// plainAddr is the label of the compile's word of op's plain handler's
// address, laid with its cold code.
func (c *Compiler) plainAddr(op bytecode.ROp) Label {
	hp := hash64(uint64(op))
	if l, ok := c.plains.get(op, hp); ok {
		return l
	}
	a := &c.a
	l := a.NewLabel()
	c.plains.put(op, hp, l)
	c.laterK(coldItem{f: ckWord, l: labs(l), n: c.l.Plain[op]})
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

// layStub lays s's code, s the compile's own entry of its stubs, read in
// place. Where a stub's routine is reached through the context's word,
// the assembler encodes a link's, a 32-bit immediate's and an uncounted
// miss's sequence at once (EmitStubLink, EmitStubImm, EmitStubMiss): the
// bytes of the calls that follow each.
func (c *Compiler) layStub(s *stub) {
	a := &c.a
	a.Bind(s.stubAt())
	switch s.kind {
	case stubNaN:
		a.LoadSD(s.x, RDI, c.l.CtxNaN)
		a.Jmp(s.stubBack())
	case stubLea:
		a.Lea(RAX, R12, s.off)
		a.LeaLabel(R14, s.stubBack())
		c.jmpTo(s.stubTo())
	case stubLink:
		if id := c.routineOf(s.stubTo()); id >= 0 {
			if off, ok := c.ctxRoutine(id); ok {
				a.EmitStubLink(s.stubBack(), off)
				return
			}
		}
		a.LeaLabel(R14, s.stubBack())
		c.jmpTo(s.stubTo())
	case stubImm:
		if s.imm>>32 == 0 {
			if id := c.routineOf(s.stubTo()); id >= 0 {
				if off, ok := c.ctxRoutine(id); ok {
					a.EmitStubImm(uint32(s.imm), s.stubBack(), off)
					return
				}
			}
		}
		a.MovImm(RAX, s.imm)
		a.LeaLabel(R14, s.stubBack())
		c.jmpTo(s.stubTo())
	case stubStoreAt:
		a.Lea(RAX, RAX, 8)
		a.CmpMem(R8, RAX, 0, true)
		a.Jcc(CondE, s.stubBack())
		a.MovRR(RCX, R8)
		a.LeaLabel(R14, s.stubBack())
		c.jmpTo(s.stubTo())
	case stubMiss:
		if c.t.Misses == 0 && c.t.MegaMisses == 0 && s.imm>>32 == 0 {
			if id := c.routineOf(s.stubTo()); id >= 0 {
				if off, ok := c.ctxRoutine(id); ok {
					a.EmitStubMiss(uint32(s.imm), off)
					return
				}
			}
		}
		c.count(c.t.Misses, s.op)
		if h := int(s.imm & (1<<missHandlerBits - 1)); h >= missMegaSlot {
			c.count(c.t.MegaMisses, bytecode.ROp(h-missMegaSlot))
		}
		a.MovImm(RCX, s.imm)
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
	LeaData(&c.a, RDX, k.lab(1))
	c.jmpTo(k.lab(2))
}

// spillRoutine is the misses' shared way into a handler: the instruction
// ECX says -- its pc above its handler's slot in the table
// (missHandlerBits) -- run by its handler, or entered at its megamorphic
// step where the slot is missMegaSlot or past (megaTails); the slots of
// the write-back descriptor at RDX written first where wb.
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

// laySpillRoutine lays spillRoutine's routine: at k's label 1 the
// write-back routine at its label 2 first, at its label 0 without; to the
// plain handler where k.b is 1.
func (c *Compiler) laySpillRoutine(k *coldItem) {
	a := &c.a
	l0, l1, routine, plain := k.lab(0), k.lab(1), k.lab(2), k.b == 1
	a.Bind(l1)
	cont := a.NewLabel()
	a.Store(RDI, c.l.CtxScratch+16, RCX)
	a.LeaLabel(R14, cont)
	c.jmpTo(routine)
	a.Bind(cont)
	a.Load(RCX, RDI, c.l.CtxScratch+16)
	a.Bind(l0)
	a.MovRR32(RDX, RCX)
	a.OpImm(And, RDX, 1<<missHandlerBits-1, false)
	a.ShiftImm(Shr, RCX, missHandlerBits-3, false)
	a.OpImm(And, RCX, -8, false)
	a.Load(RBX, RDI, c.l.CtxCodeBase)
	a.Op(Add, RBX, RCX, true)
	a.Load(RAX, RBX, 0)
	if c.megaSteps() {
		// A miss of a site's entries, at a step of MegaOps'.
		c.megaTails(RDX)
	}
	if plain {
		// The instruction's plain handler, by its operation, as
		// the plain dispatcher dispatches it.
		a.MovZX8(RDX, RAX)
		a.Load(RCX, RDI, c.l.CtxPlainTable)
		a.JmpIdx(RCX, RDX, 8, 0)
	} else {
		a.JmpIdx(R13, RDX, 8, 0)
	}
}

// megaTails goes on, from a miss's way, where the miss's word's slot, in
// slot, is missMegaSlot or past -- a miss of a site's entries, or of the
// object check before them -- to the handler's megamorphic step of the
// MegaOps it says (megaStep), and falls through where not.
func (c *Compiler) megaTails(slot Reg) {
	a := &c.a
	handler := a.NewLabel()
	var tails [len(MegaOps)]Label
	a.OpImm(Cmp, slot, int32(missMegaSlot), false)
	a.Jcc(CondB, handler)
	for i := range len(MegaOps) - 1 {
		tails[i] = a.NewLabel()
		a.OpImm(Cmp, slot, int32(missMegaSlot+i), false)
		a.Jcc(CondE, tails[i])
	}
	c.megaStep(len(MegaOps)-1, handler)
	for i := range len(MegaOps) - 1 {
		a.Bind(tails[i])
		c.megaStep(i, handler)
	}
	a.Bind(handler)
}

// megaStep goes from a miss's way, the instruction's address in RBX and
// the instruction in RAX, to the handler's megamorphic step of MegaOps[i]
// (Layout's MegaEntry, by the plain table), entered past its own checks
// with its registers as at its entry and the object in RSI -- for
// get_method_w the receiver in the scratch's word too, for set_prop the
// address of the value's register in RDX (nativegen's noteMegaEntry):
// the object, B's register or set_prop's A's, read from the instruction
// as the handler reads it. Where that register holds no object -- the
// code's object check that missed -- it goes to handler with the
// handler's slot in RDX, as the miss's word would have said it.
func (c *Compiler) megaStep(i int, handler Label) {
	a := &c.a
	op := MegaOps[i]
	obj := uint8(32 - 4) // B, above its register's 16-byte slot
	if op == bytecode.RSetProp {
		obj = 16 - 4 // A
	}
	notObject := a.NewLabel()
	a.MovRR(RCX, RAX)
	a.ShiftImm(Shr, RCX, obj, true)
	a.OpImm(And, RCX, 0xffff<<4, true)
	a.LoadIdx(RSI, R12, RCX, 1, slotOff(0))
	a.CmpMem(RSI, RDI, c.l.CtxObjBits, true)
	a.Jcc(CondNE, notObject)
	a.LoadIdx(RSI, R12, RCX, 1, slotOff(0)+8)
	switch op {
	case bytecode.RGetMethodW:
		a.Store(RDI, c.l.CtxScrV0, RSI)
	case bytecode.RSetProp:
		// B, the value's register.
		a.MovRR(RDX, RAX)
		a.ShiftImm(Shr, RDX, 32-4, true)
		a.OpImm(And, RDX, 0xffff<<4, true)
		a.Op(Add, RDX, R12, true)
	}
	a.Load(RCX, RDI, c.l.CtxPlainTable)
	a.JmpMem(RCX, c.l.PlainMegaSlot+8*int32(i))
	a.Bind(notObject)
	a.MovImm(RDX, uint64(c.handlerOff(op)/8))
	a.Jmp(handler)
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
	phase2 := a.NewLabel()
	for i, x := range cacheRegs[:c.wbRegs] {
		next, nan, store := a.NewLabel(), a.NewLabel(), a.NewLabel()
		if i > 0 {
			// Past the descriptor's last register: its pointer words.
			a.CmpMemImm8(RDX, descCount, int8(2*i))
			a.Jcc(CondBE, phase2)
		}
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
	a.Bind(phase2)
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
	a.CmpMem(RCX, RDX, descCount, true)
	a.Jcc(CondB, loop)
	a.JmpReg(R14)
	a.Bind(bar)
	a.Store(RDI, l.CtxScratch+48, R14)
	a.Store(RDI, l.CtxScratch+56, RDX)
	a.Store(RDI, l.CtxScratch+64, RCX)
	a.Op(Xor, RCX, RCX, false)
	a.LeaLabel(R14, back)
	c.jmpTo(c.barrier)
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
		a.MovAddr(RAX, fails)
		a.IncMem(RAX, 0)
	}
	a.MovRR32(RCX, RBX)
	c.jmpTo(k.lab(1))
}

// layLoadDone lays the loaders' last jump, at k's label 0.
func (c *Compiler) layLoadDone(k *coldItem) {
	c.a.Bind(k.lab(0))
	c.a.JmpReg(RCX)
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
// are held: RBX its miss word k.n, RCX its code, and the loads k.lab(0).
// Where the block holds the epochs' base (k.r[0]), the entry finds it
// again first: another frame may have set the word since; where it holds
// no slot, the entry goes on at the code.
func (c *Compiler) layEntry(k *coldItem) {
	a := &c.a
	a.Bind(c.entry[k.pc])
	if k.r[0] != 0 {
		c.epochsFind()
	}
	if k.l[0] < 0 {
		a.Jmp(c.labels[k.pc])
		return
	}
	a.MovImm(RBX, k.n)
	a.LeaLabel(RCX, c.labels[k.pc])
	a.Jmp(k.lab(0))
}

// layLoader is a loader's last load (loaderOf): register k.r[0]'s number
// into k.x, checked, on at k.lab(2); one that is no number to k.lab(1).
func (c *Compiler) layLoader(k *coldItem) {
	a := &c.a
	a.Bind(k.lab(0))
	a.CmpMem(R10, R12, slotOff(k.r[0]), true)
	a.Jcc(CondBE, k.lab(1))
	a.LoadSD(k.x, R12, slotOff(k.r[0]))
	c.jmpTo(k.lab(2))
}

// layWord is k.lab(0): the word k.n, data the code reads.
func (c *Compiler) layWord(k *coldItem) {
	c.a.Align(8)
	c.a.Bind(k.lab(0))
	c.a.Quad(k.n)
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

// word is the label of the compile's word v, laid with its cold code: an
// address the code reads from it (jmp [rip+w], mov r, [rip+w]) in six or
// seven bytes, where a 64-bit immediate takes ten.
func (c *Compiler) word(v uint64) Label {
	hv := hash64(v)
	if l, ok := c.words8.get(v, hv); ok {
		return l
	}
	l := c.a.NewLabel()
	c.words8.put(v, hv, l)
	c.laterK(coldItem{f: ckWord, l: labs(l), n: v})
	return l
}

// jmpTo jumps to l: where l is a routine's jump (routine), to the routine
// itself, through the word of its address.
func (c *Compiler) jmpTo(l Label) {
	if id := c.routineOf(l); id >= 0 {
		if off, ok := c.ctxRoutine(int(id)); ok {
			c.a.JmpMem(RDI, off)
			return
		}
		c.a.JmpLabelMem(c.rword[id])
		return
	}
	c.a.Jmp(l)
}

// layRoutineJumps lays the compile's jumps to the routines it asked for
// (routine), each through a word of the routine's address, laid past
// them.
func (c *Compiler) layRoutineJumps() {
	a := &c.a
	for _, id := range c.rused {
		a.Bind(c.rlab[id])
		if off, ok := c.ctxRoutine(int(id)); ok {
			a.JmpMem(RDI, off)
			continue
		}
		a.JmpLabelMem(c.rword[id])
	}
	for _, id := range c.rused {
		if _, ok := c.ctxRoutine(int(id)); !ok {
			a.Bind(c.rword[id])
			a.Quad(c.l.Routines[id])
		}
	}
}

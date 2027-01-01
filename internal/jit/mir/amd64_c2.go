package mir

import (
	"math"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// blockCtx is the context block b's code is emitted in (compiler's
// budget): its budget loop's, where the loop counts in a register, or the
// loop's whose way out it is where it stores that loop's budget back
// (flushIn); its C2 loop's at its start (c2EntryCtx); or none, -1.
func (c *compiler) blockCtx(b *ssa.Block) int {
	if len(c.budgets) == 0 && len(c.c2s) == 0 {
		return -1
	}
	if k := c.loopBudget(b); k >= 0 && c.budgetReg(k) >= 0 {
		return k
	}
	if k := c.flushIn(b); k >= 0 {
		return k
	}
	return c.c2EntryCtx(b)
}

// goLeave readies a call of Go from here: in a loop that counts its budget
// in a register, the register stored back (budgetFlush), Go's to read and
// change, using scratchB; in a C2 loop, the turn's i left for Go
// (c2Leave). It reports whether it did either, which goBack, where the
// call comes back, takes: the register read again at the next back edge
// (budgetStart), the C2 loop's count charged in again. Every call of Go
// native code makes goes through them, and c2Check proves it.
func (c *compiler) goLeave() bool {
	if r := c.budgetReg(c.budget); r >= 0 {
		c.budgetFlush(amd64.Reg(r))
		return true
	}
	return c.c2Leave()
}

func (c *compiler) goBack(left bool) {
	if r := c.budgetReg(c.budget); r >= 0 && left {
		c.budgetStart(amd64.Reg(r))
	}
	c.c2Back(left)
}

// leaveLoop stores the budget back where a block of a loop that counts it
// in a register leaves the code -- a return, an exit, a generator's yield
// from a loop of its header alone, whose turn Go's resumption goes on
// with -- as an edge out of the loop does.
func (c *compiler) leaveLoop() {
	if r := c.budgetReg(c.budget); r >= 0 {
		c.budgetFlush(amd64.Reg(r))
		c.setBudget(-1)
		c.setOut(false)
	}
}

// refused has the code that follows, where Go sends a refusal of a call
// made in a loop that counts its budget in a register, have the budget
// stored back (setOut): the call stored it for Go (goLeave), which holds
// it, and the code goes on to the exit's own stub past the budget's store
// (realStub). A C2 loop's refusal comes back in its loop's count, which
// Go gave back (C2Give).
func (c *compiler) refused() {
	if c.budget >= 0 {
		c.setOut(true)
	}
}

// realStub is where Go sends a refusal of a call made at exit stub l: in a
// loop that counts its budget in a register, the exit's own stub past the
// budget's store (budgetReal), the budget Go's since the call (goLeave).
func (c *compiler) realStub(l amd64.Label) amd64.Label {
	if real, ok := c.budgetReal[l]; ok {
		return real
	}
	return l
}

// c2I is the register the turn's i of C2 context ctx is in (c2Loop):
// p's, x's, or scratch, given a - 1, or x read from its slot.
func (c *compiler) c2I(ctx int, scratch amd64.Reg) amd64.Reg {
	l := &c.c2s[c2LoopOf(ctx)]
	switch c2AtOf(ctx) {
	case c2AtP:
		return c.gpr(l.p, scratch)
	case c2AtX:
		return c.gpr(l.x, scratch)
	}
	c.a.Lea32(scratch, c.gpr(l.a, scratch), -1)
	return scratch
}

// c2Charge charges the turns of C2 context ctx since its base, the turn's
// i less the context's C2Base, to the counter, with scratchA and scratchB:
// the flags the count's.
func (c *compiler) c2Charge(ctx int) {
	if r := c.c2I(ctx, scratchA); r != scratchA {
		c.a.MovRR32(scratchA, r)
	}
	c.a.OpMem(amd64.Sub, scratchA, regCtx, abi.OffC2Base, false)
	c.a.Load(scratchB, regCtx, abi.OffBackEdges)
	c.a.SubToMem(scratchB, 0, scratchA)
}

// c2SetDue sets the context's due turn (C2Due) from the counter and its
// C2Base, as abi.C2DueAt does, with scratchA and scratchB.
func (c *compiler) c2SetDue() {
	low, ok, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.Load(scratchB, regCtx, abi.OffBackEdges)
	c.a.Load(scratchA, scratchB, 0)
	c.a.OpImm(amd64.Cmp, scratchA, 1, true)
	c.a.Jcc(amd64.CondL, low)
	c.a.OpImm(amd64.Cmp, scratchA, abi.C2Span, true)
	c.a.Jcc(amd64.CondLE, ok)
	c.a.MovImm(scratchA, abi.C2Span)
	c.a.Jmp(ok)
	c.a.Bind(low)
	c.a.MovImm(scratchA, 1)
	c.a.Bind(ok)
	c.a.OpMem(amd64.Add, scratchA, regCtx, abi.OffC2Base, false)
	c.a.Jcc(amd64.CondNO, done)
	c.a.MovImm(scratchA, math.MaxInt32)
	c.a.Bind(done)
	c.a.Store32(regCtx, abi.OffC2Due, scratchA)
}

// c2DueRt is the routine that sets the context's due turn (c2SetDue) and
// goes on at the address in scratchA (c2Routines), which a C2 loop's
// entries and due turns share; c2DueAt sets the due turn through it and
// goes on at l.
func (c *compiler) c2DueRt() amd64.Label {
	if !c.c2DueMade {
		c.c2Due, c.c2DueSet, c.c2DueMade = c.a.NewLabel(), c.a.NewLabel(), true
	}
	return c.c2Due
}

func (c *compiler) c2DueAt(l amd64.Label) {
	c.a.LeaLabel(scratchA, l)
	c.a.Jmp(c.c2DueRt())
}

// c2Leave leaves the turn's i of the C2 loop the code is in, if it is in
// one, in the context's C2Turn, its byte 4 set, before a call of Go, and
// reports whether it did: Go charges its turns to the counter and makes it
// the base before it reads it, and sets the due turn as it goes back into
// the code, where it goes on (c2Back), at a refusal's way or at a catch's
// (abi.Context's C2Take and C2Give). What the
// code emits from here to where Go comes back is out of the loop's count.
func (c *compiler) c2Leave() bool {
	k := c2LoopOf(c.budget)
	if k < 0 {
		return false
	}
	c.a.Store32(regCtx, abi.OffC2Turn, c.c2I(c.budget, scratchA))
	c.a.StoreImm8(regCtx, abi.OffC2Turn+4, 1)
	c.setOut(true)
	return true
}

// c2Back is where the call of Go c2Leave made comes back, its due turn
// set by Go.
func (c *compiler) c2Back(left bool) {
	if left {
		c.setOut(false)
	}
}

// c2Rt is a routine of a C2 loop's code (c2Routines): for context ctx,
// the loop entered (c2Enter, in) or its count charged out (c2Charge), then
// on at the address in scratchA. Its entries, its edges out and its exits'
// stubs share it, where each would do it in line, in 12 bytes.
type c2Rt struct {
	ctx  int
	in   bool
	form int
	l    amd64.Label
}

// c2Form is what the routine of context ctx (c2Rt) reads the turn's i
// from, for contexts whose routines would be the same code to share one:
// the register, or the spill slot, of the value it reads, and whether it
// is a, less 1.
func (c *compiler) c2Form(ctx int) int {
	if ctx == c.c2FormOf && c.c2FormSet {
		return c.c2FormIs
	}
	c.c2FormOf, c.c2FormSet = ctx, true
	c.c2FormIs = c.c2FormAt(ctx)
	return c.c2FormIs
}

// c2FormAt is c2Form, worked out.
func (c *compiler) c2FormAt(ctx int) int {
	l := &c.c2s[c2LoopOf(ctx)]
	v, sub := l.x, 0
	switch c2AtOf(ctx) {
	case c2AtP:
		v = l.p
	case c2AtX:
	default:
		v, sub = l.a, 1
	}
	at := c.locAt(v)
	if at.reg >= 0 {
		return at.reg<<1 | sub
	}
	return (-1-at.spill)<<1 | sub
}

// c2RtLabel is the routine (c2Rt) that charges the count of context ctx in
// or out.
func (c *compiler) c2RtLabel(ctx int, in bool) amd64.Label {
	form := c.c2Form(ctx)
	for _, r := range c.c2Rts {
		if r.form == form && r.in == in {
			return r.l
		}
	}
	l := c.a.NewLabel()
	c.c2Rts = append(c.c2Rts, c2Rt{ctx, in, form, l})
	return l
}

// c2Shared enters the loop of context ctx (in), or charges its count
// out, through its routine (c2Rt), and goes on after it.
func (c *compiler) c2Shared(ctx int, in bool) {
	back := c.a.NewLabel()
	c.a.LeaLabel(scratchA, back)
	c.a.Jmp(c.c2RtLabel(ctx, in))
	c.a.Bind(back)
}

// c2Routines emits the routines c2RtLabel asked for, where no count is
// charged in: the address to go on at kept in the context's GoSite, free
// wherever a charge is made -- before a call of Go sets it, after one is
// done with it, and at an exit.
func (c *compiler) c2Routines() {
	// The wrappers asked for once their stubs were emitted.
	for i := range c.c2Wraps {
		if w := &c.c2Wraps[i]; !w.done {
			c.c2Wrapper(w)
		}
	}
	for _, r := range c.c2Rts {
		c.a.Bind(r.l)
		c.mark("routine c2 charge")
		c.a.Store(regCtx, abi.OffGoSite, scratchA)
		if !r.in {
			c.c2Charge(r.ctx)
			c.a.JmpMem(regCtx, abi.OffGoSite)
			continue
		}
		// Entered: the turn it enters at its count's base, and the due
		// turn from the counter.
		c.a.Store32(regCtx, abi.OffC2Base, c.c2I(r.ctx, scratchA))
		c.c2DueRt()
		c.a.Jmp(c.c2DueSet)
	}
	if c.c2DueMade {
		c.a.Bind(c.c2Due)
		c.mark("routine c2 due")
		c.a.Store(regCtx, abi.OffGoSite, scratchA)
		c.a.Bind(c.c2DueSet)
		c.c2SetDue()
		c.a.JmpMem(regCtx, abi.OffGoSite)
	}
}

// c2Stub is stubLabel's stub of state s and kind in a C2 loop's context:
// the count charged out, then the exit's own stub.
func (c *compiler) c2Stub(s *ssa.FrameState, kind uint64) amd64.Label {
	// By the stub's place in stubAt, as stubLabel finds it, where the
	// first context to ask for it reads the turn's i as this one does
	// (c2Form); else by the map.
	i := c2StubIndex(s, kind, len(c.stubAt))
	if i >= 0 {
		if len(c.c2StubAt) != len(c.stubAt) {
			c.c2StubAt = slices.Grow(c.c2StubAt[:0], len(c.stubAt))[:len(c.stubAt)]
			clear(c.c2StubAt)
		}
		if e := c.c2StubAt[i]; e.l != 0 && e.form == int32(c.c2Form(c.budget)) {
			return amd64.Label(e.l - 1)
		}
	}
	k := budgetStub{s, kind, c.budget}
	if l, ok := c.budgetStubs[k]; ok {
		return l
	}
	ctx := c.budget
	c.setCtx(-1)
	real := c.stubLabel(s, kind)
	c.setCtx(ctx)
	l := c.a.NewLabel()
	if c.budgetStubs == nil {
		c.budgetStubs, c.budgetReal = map[budgetStub]amd64.Label{}, map[amd64.Label]amd64.Label{}
	}
	if i >= 0 && c.c2StubAt[i].l == 0 {
		c.c2StubAt[i] = c2StubOf{int32(l) + 1, int32(c.c2Form(ctx))}
	} else {
		c.budgetStubs[k] = l
	}
	c.c2Wraps = append(c.c2Wraps, c2Wrap{l: l, real: real, ctx: int32(ctx)})
	return l
}

// c2StubOf is the wrapper, its label plus 1, of an exit's stub where the
// turn's i is read as form says (c2Form): the contexts of one loop that
// read it alike share it (c2Stub).
type c2StubOf struct {
	l, form int32
}

// c2StubIndex is the place in stubAt, n long, of the stub of state s and
// kind, as stubLabel finds it, or -1.
func c2StubIndex(s *ssa.FrameState, kind uint64, n int) int {
	i := -1
	switch kind {
	case abi.ExitHost:
		i = 2 * s.ID()
	case abi.ExitDeopt:
		i = 2*s.ID() + 1
	}
	if i >= n {
		return -1
	}
	return i
}

// c2Wrap is c2Stub's wrapper l of the exit's own stub real, in context
// ctx: the count charged out by the loop's routine, which goes on at real.
// Each is emitted just before real (c2WrapsFor), or, asked for once real
// was, among the routines (c2Routines); done says it was.
type c2Wrap struct {
	l, real amd64.Label
	ctx     int32
	done    bool
}

// c2WrapPos is where wrapper l of context ctx was emitted, at byte pos:
// c2Check's label of ctx's state.
type c2WrapPos struct {
	pos, ctx int32
	l        amd64.Label
}

// c2SortWraps sorts the wrappers asked for from the from'th on by their
// stubs' labels, for c2WrapsFor.
func (c *compiler) c2SortWraps(from int) []c2Wrap {
	ws := c.c2Wraps[from:]
	slices.SortFunc(ws, func(a, b c2Wrap) int { return int(a.real) - int(b.real) })
	return ws
}

// c2WrapsFor emits the wrappers of ws, sorted by their stubs' labels, of
// the stub at l, which is emitted next.
func (c *compiler) c2WrapsFor(ws []c2Wrap, l amd64.Label) {
	if len(ws) == 0 {
		return
	}
	k, _ := slices.BinarySearchFunc(ws, l, func(w c2Wrap, l amd64.Label) int { return int(w.real) - int(l) })
	for ; k < len(ws) && ws[k].real == l; k++ {
		c.c2Wrapper(&ws[k])
	}
}

// c2Wrapper emits wrapper w: the count charged out by its context's
// routine, which goes on at the exit's own stub.
func (c *compiler) c2Wrapper(w *c2Wrap) {
	w.done = true
	c.c2WrapAt = append(c.c2WrapAt, c2WrapPos{int32(c.a.Len()), w.ctx, w.l})
	c.a.Bind(w.l)
	c.a.LeaLabel(scratchA, w.real)
	c.a.Jmp(c.c2RtLabel(int(w.ctx), false))
}

// c2Want notes, for c2Check, the state Go comes back in at the way of the
// refusal (goFails) or the catch (goCatches) the code listed last: a C2
// loop's call's, the turns Go took given back (c2Leave); in a loop that
// counts its budget in a register, the budget stored back, Go's (goLeave,
// realStub, refused) -- or, where kept, the call's: Go comes back to the
// call's own code with every register as at the call, and, having done
// nothing, leaves the counter as the call stored it from the register.
func (c *compiler) c2Want(catch, kept bool) {
	if c.c2Bad == nil {
		return
	}
	st := c.c2State(c.budget, false)
	if c.budget >= 0 && !kept {
		st = -1
	}
	if catch {
		c.c2CatchWants = append(c.c2CatchWants, st)
	} else {
		c.c2Wants = append(c.c2Wants, st)
	}
}

// c2Routine reports whether l is the entry of a routine the code's paths
// share that goes back to where it was entered from and neither calls Go
// nor reads the counter -- the store of a reference, the megamorphic
// probes, a typed array's element of any type, a number's string, a short
// string's addition, the asking for more of the VM's stack (growingCall),
// whose Go reads no count --: a jump into it from a C2 loop's code leaves no
// way out uncharged (c2Check). Their ways back, through a register or memory,
// are bound where no count is charged in.
func (c *compiler) c2Routine(l amd64.Label) bool {
	return c.refStoringUsed && l == c.refStoring ||
		c.rememberObjUsed && l == c.rememberObj ||
		c.elemBarrierUsed && l == c.elemBarrier ||
		c.probeUsed[0] && l == c.probe[0] || c.probeUsed[1] && l == c.probe[1] ||
		c.numberUsed && (l == c.numberStr || l == c.numberInt32) ||
		c.stringAddUsed && l == c.stringAddStr || c.stringFormUsed && l == c.stringForm ||
		c.typedRoutine(l) ||
		c.growingUsed && l == c.growing || c.c2RtOf(l)
}

// typedRoutine reports whether l is the way to a routine of a typed array's
// element.
func (c *compiler) typedRoutine(l amd64.Label) bool {
	for i, way := range c.typedWay {
		if c.typedWayUsed[i] && l == way {
			return true
		}
	}
	return false
}

// c2RtOf reports whether l is a C2 loop's routine (c2Rt), whose way on
// goes through memory to where the routine's caller said.
func (c *compiler) c2RtOf(l amd64.Label) bool {
	for _, r := range c.c2Rts {
		if r.l == l {
			return true
		}
	}
	return c.c2DueMade && (l == c.c2Due || l == c.c2DueSet)
}

// c2BackEdge is the back edge of C2 loop k into header to, past the moves:
// the turn's i, now in p's register, compared with the due turn, and there
// the turns charged and the poll in amd64ColdC2Poll. last is whether the jump
// to the header is all that is left of the edge: the comparison's then.
func (c *compiler) c2BackEdge(k int, to *ssa.Block, last bool) {
	r := amd64.Reg(c.locAt(c.c2s[k].p).reg)
	poll, turned := c.a.NewLabel(), c.labels[to.ID]
	c.a.CmpMem(r, regCtx, abi.OffC2Due, false)
	if last {
		c.a.Jcc(amd64.CondNE, turned)
		c.a.Jmp(poll)
	} else {
		turned = c.a.NewLabel()
		c.a.Jcc(amd64.CondE, poll)
		c.a.Bind(turned)
	}
	c.addCold(amd64Cold{kind: amd64ColdC2Poll, l0: poll, l1: turned, b: to, i0: int32(c2Ctx(k, c2AtP))})
}

// c2Cold emits cold item it of a C2 kind (runCold).
func (c *compiler) c2Cold(it *amd64Cold) {
	saved := c.budget
	c.setCtx(int(it.i0))
	defer func() { c.setCtx(saved) }()
	switch it.kind {
	case amd64ColdC2Poll:
		// The due turn: its turns charged, and the turn the base; polled
		// where the count is spent, as the memory poll is there
		// (EdgePoll), Go then setting the due turn (abi.Context's
		// C2Give); else the next due turn.
		to := it.b
		r := amd64.Reg(c.locAt(c.c2s[c2LoopOf(c.budget)].p).reg)
		spent := c.a.NewLabel()
		c.a.Bind(it.l0)
		c.c2Charge(c.budget)
		c.a.Store32(regCtx, abi.OffC2Base, r)
		c.a.Jcc(amd64.CondLE, spent)
		c.c2DueAt(it.l1)
		c.a.Bind(spent)
		c.edgeSpare(func(poll amd64.Label) {
			// Spent by its turns, to nothing: cut, it is below.
			c.a.CmpMemImm8(scratchB, 0, 0)
			c.a.Jcc(amd64.CondNE, poll)
		}, func() {
			c.a.StoreImm(scratchB, 0, abi.EdgeBudget)
			c.c2DueAt(it.l1)
		})
		stub := c.stubLabel(to.Header, abi.ExitPoll)
		if c.enc.CallGo != 0 {
			c.goCalling(c.pollState(to, uint8(regLocals), uint8(regStack)), &stub)
			// Go sets the due turn from the count the poll left
			// (abi.Context's C2Give).
			c.a.Jmp(it.l1)
			return
		}
		c.a.Jmp(stub)
	}
}

// setCtx has the code emitted from here on be in context b (compiler's
// budget), and setOut have a C2 loop's count charged out there if out
// (c2Out), each noted for c2Check.
func (c *compiler) setCtx(b int) {
	if c.coldFrom >= 0 {
		c.giveCold()
	}
	c.budget = b
	if c.c2Bad != nil {
		c.c2Mark()
	}
}

func (c *compiler) setOut(out bool) {
	c.c2Out = out
	if c.c2Bad != nil {
		c.c2Mark()
	}
}

// c2Mark notes where the code's state for c2Check changes (c2State): at
// which byte, and the labels bound since the last change, in the state
// they were bound in (c2TagBinds).
func (c *compiler) c2Mark() {
	st, was := c.c2State(c.budget, c.c2Out), c.c2St
	if st == was {
		return
	}
	c.c2St = st
	c.takeWays()
	if len(c.c2Binds) != 0 {
		c.c2TagBinds(was)
	}
	c.c2Line = append(c.c2Line, c2Mark{int32(c.a.Len()), st})
	// The labels bound and the ways out taken outside every loop's count
	// need no note: an untagged label is outside, and c2Check looks at
	// neither there.
	if st < 0 {
		c.a.Binds, c.a.Leaves, c.a.JumpLog = nil, nil, nil
		c.ownWays()
	} else {
		c.a.Binds, c.a.Leaves, c.a.JumpLog = &c.c2Binds, &c.c2Leaves, &c.c2Jumps
	}
}

// c2TagBinds gives the labels bound since the last change of the code's
// state (c2Binds) the state st they were bound in: c2Check's tags, by
// label, a state plus 2, 0 for a label not bound.
func (c *compiler) c2TagBinds(st int32) {
	if n, _ := c.a.Counts(); n > len(c.c2Tags) {
		k := len(c.c2Tags)
		c.c2Tags = slices.Grow(c.c2Tags, n-k)[:n]
		clear(c.c2Tags[k:])
	}
	for _, l := range c.c2Binds {
		c.c2Tags[l] = st + 2
	}
	c.c2Binds = c.c2Binds[:0]
}

// c2Mark is a change of the code's state (c2State) to st, at byte pos of
// the code.
type c2Mark struct {
	pos, st int32
}

// c2State is the loop whose count is in the code's hands where code is
// emitted in context ctx -- a C2 loop's count charged in, k, or a budget
// in a register not stored back, len(c2s) plus its budget loop -- not if
// out, or -1.
func (c *compiler) c2State(ctx int, out bool) int32 {
	switch {
	case out:
		return -1
	case ctx >= 0:
		if !c.budgetsChecked {
			return -1
		}
		return int32(len(c.c2s) + ctx)
	}
	return int32(c2LoopOf(ctx))
}

// c2Check is, once the code is emitted, the headers of the C2 loops whose
// count some way out of the code, or into it, does not charge (c2Loop): a
// jump between code whose states differ (c2State) -- a loop's count
// charged in at one and not at the other --, a way out of the code
// through a register or memory, or a return, where a count is charged in,
// or a label Go sends a call to, its count charged out, where a count is
// charged in. Each such loop the compile emits again without C2
// (compileAMD64). Each label's state is the state when it was bound, and
// each jump's where it starts: the state's changes in order (c2Line), by
// the byte each is at, a place past each change at its byte.
func (c *compiler) c2Check() []int {
	line := c.c2Line
	at := func(pos int) int32 {
		// The last change at pos or before it.
		lo, hi := 0, len(line)
		for lo < hi {
			m := (lo + hi) / 2
			if int(line[m].pos) <= pos {
				lo = m + 1
			} else {
				hi = m
			}
		}
		if lo == 0 {
			return -1
		}
		return line[lo-1].st
	}
	// Each label's state, the state it was bound in (c2TagBinds), but an
	// exit's wrapper's its context's, whose count it charges out.
	last := int32(-1)
	if n := len(line); n > 0 {
		last = line[n-1].st
	}
	c.c2TagBinds(last)
	tags := c.c2Tags
	for _, w := range c.c2WrapAt {
		tags[w.l] = c.c2State(int(w.ctx), false) + 2
	}
	tag := func(l amd64.Label) int32 {
		if int(l) < len(tags) && tags[l] != 0 {
			return tags[l] - 2
		}
		return -1
	}
	bad := func(k int32) {
		if k >= 0 {
			c.c2Bad[k] = true
		}
	}
	// The jumps of each stretch of code in a loop's state, against their
	// labels' states. A jump into a loop's code from code in no loop's
	// state is not looked for: only an entry makes one, and every entry
	// is an edge, which puts the code in the loop's state before it jumps
	// (edge's budgetStart and c2Shared); the code outside the loops,
	// most of a compile's, is not looked at.
	// The assembler noted those jumps alone (c2Mark's JumpLog), each read
	// against the change of state before it.
	j, from, c2Jumps := 0, int32(-1), 0
	for _, jp := range c.c2Jumps {
		pos, l := int(jp.At), jp.L
		for j < len(line) && int(line[j].pos) <= pos {
			from = line[j].st
			j++
		}
		if c.c2LoopState(from) {
			c2Jumps++
		}
		if to := tag(l); from != to && !c.c2Routine(l) {
			c.c2Why(from, to, "a jump at", pos)
			bad(from)
			bad(to)
		}
	}
	// Each jump and each change looked at once (the compile's steps): a C2
	// loop's alone (c2CheckSteps).
	c.steps += c2Jumps + c.c2CheckSteps(line)
	for _, pos := range c.c2Leaves {
		c.c2Why(at(int(pos)), -1, "a way out through a register or a return at", int(pos))
		bad(at(int(pos)))
	}
	// Go comes back at a refusal's or a catch's way charged in, in the
	// state of the call (c2Want).
	for i, g := range c.goFails {
		if w := c.c2Wants[i]; tag(g.to) != w {
			c.c2Why(w, tag(g.to), "a refusal's or a catch's way back from the call at", c.a.Offset(g.back))
			bad(w)
			bad(tag(g.to))
		}
	}
	for i, g := range c.goCatches {
		if w := c.c2CatchWants[i]; tag(g.to) != w {
			c.c2Why(w, tag(g.to), "a refusal's or a catch's way back from the call at", c.a.Offset(g.back))
			bad(w)
			bad(tag(g.to))
		}
	}
	for _, k := range c.conts {
		c.c2Why(tag(k.cont), tag(k.lazy), "a native call's continuation", 0)
		bad(tag(k.cont))
		bad(tag(k.lazy))
	}
	var off []int
	for k, b := range c.c2Bad {
		if b {
			off = append(off, c.offHeader(k))
		}
	}
	return off
}

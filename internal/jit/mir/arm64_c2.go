package mir

import (
	"math"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// The C2 loops' code on arm64 (c2Loop), as amd64's (amd64_c2.go), but for
// what the instructions take: the back edge loads the due turn to compare
// with i, and a charge reads the counter into a register, subtracts and
// stores it back, with A, B and C, which no exit's stub nor a routine's
// way back reads.

// blockCtx is amd64's.
func (c *a64Compiler) blockCtx(b *ssa.Block) int {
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

// goLeave, goBack, leaveLoop, refused and realStub are amd64's.
func (c *a64Compiler) refused() {
	if c.budget >= 0 {
		c.setOut(true)
	}
}

func (c *a64Compiler) leaveLoop() {
	if r := c.budgetReg(c.budget); r >= 0 {
		c.budgetFlush(arm64.Reg(r))
		c.setBudget(-1)
		c.setOut(false)
	}
}

func (c *a64Compiler) goLeave() bool {
	if r := c.budgetReg(c.budget); r >= 0 {
		c.budgetFlush(arm64.Reg(r))
		return true
	}
	return c.c2Leave()
}

func (c *a64Compiler) goBack(left bool) {
	if r := c.budgetReg(c.budget); r >= 0 && left {
		c.budgetStart(arm64.Reg(r))
	}
	c.c2Back(left)
}

func (c *a64Compiler) realStub(l arm64.Label) arm64.Label {
	if real, ok := c.budgetReal[l]; ok {
		return real
	}
	return l
}

// c2I is amd64's: the register the turn's i of C2 context ctx is in, p's,
// x's, or scratch, given a - 1, or x read from its slot.
func (c *a64Compiler) c2I(ctx int, scratch arm64.Reg) arm64.Reg {
	l := &c.c2s[c2LoopOf(ctx)]
	switch c2AtOf(ctx) {
	case c2AtP:
		return c.gpr(l.p, scratch)
	case c2AtX:
		return c.gpr(l.x, scratch)
	}
	c.a.AddImm(scratch, c.gpr(l.a, scratch), -1, false)
	return scratch
}

// c2Charge charges the turns of C2 context ctx since its base to the
// counter, as amd64's, with A, B and C: the flags the count's.
func (c *a64Compiler) c2Charge(ctx int) {
	r := c.c2I(ctx, a64A)
	c.a.LoadU32(a64B, a64Ctx, abi.OffC2Base)
	c.a.Op(arm64.Sub, a64A, r, a64B, false)
	c.a.Load(a64B, a64Ctx, abi.OffBackEdges)
	c.a.Load(a64C, a64B, 0)
	c.a.Op(arm64.Subs, a64C, a64C, a64A, true)
	c.a.Store(a64B, 0, a64C)
}

// c2SetDue sets the context's due turn from the counter and its C2Base,
// as abi.C2DueAt does, with A and B.
func (c *a64Compiler) c2SetDue() {
	c.a.Load(a64B, a64Ctx, abi.OffBackEdges)
	c.a.Load(a64A, a64B, 0)
	c.a.MovImm(a64B, 1)
	c.a.Cmp(a64A, a64B, true)
	c.a.Csel(a64A, a64A, a64B, arm64.GE, true)
	c.a.MovImm(a64B, abi.C2Span)
	c.a.Cmp(a64A, a64B, true)
	c.a.Csel(a64A, a64A, a64B, arm64.LE, true)
	c.a.LoadU32(a64B, a64Ctx, abi.OffC2Base)
	c.a.Op(arm64.Adds, a64A, a64A, a64B, false)
	c.a.MovImm(a64B, math.MaxInt32)
	c.a.Csel(a64A, a64A, a64B, arm64.VC, false)
	c.a.Store32(a64Ctx, abi.OffC2Due, a64A)
}

// c2DueRt and c2DueAt are amd64's: the routine that sets the due turn and
// goes on at the address in A, and a way through it to l.
func (c *a64Compiler) c2DueRt() arm64.Label {
	if !c.c2DueMade {
		c.c2Due, c.c2DueSet, c.c2DueMade = c.a.NewLabel(), c.a.NewLabel(), true
	}
	return c.c2Due
}

func (c *a64Compiler) c2DueAt(l arm64.Label) {
	c.a.Adr(a64A, l)
	c.a.B(c.c2DueRt())
}

// c2Leave is amd64's: the turn's i, and above it 1, the context's C2Turn,
// in one store, with A.
func (c *a64Compiler) c2Leave() bool {
	k := c2LoopOf(c.budget)
	if k < 0 {
		return false
	}
	if r := c.c2I(c.budget, a64A); r != a64A {
		c.a.MovRR32(a64A, r)
	}
	if !c.a.LogicImm(arm64.Orr, a64A, a64A, 1<<32, true) {
		panic("mir: no logical immediate of 1<<32")
	}
	c.a.Store(a64Ctx, abi.OffC2Turn, a64A)
	c.setOut(true)
	return true
}

// c2Back is amd64's.
func (c *a64Compiler) c2Back(left bool) {
	if left {
		c.setOut(false)
	}
}

// a64C2Rt is amd64's c2Rt.
type a64C2Rt struct {
	ctx  int
	in   bool
	form int
	l    arm64.Label
}

// c2Form is amd64's.
func (c *a64Compiler) c2Form(ctx int) int {
	if ctx == c.c2FormOf && c.c2FormSet {
		return c.c2FormIs
	}
	c.c2FormOf, c.c2FormSet = ctx, true
	c.c2FormIs = c.c2FormAt(ctx)
	return c.c2FormIs
}

// c2FormAt is c2Form, worked out.
func (c *a64Compiler) c2FormAt(ctx int) int {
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

// c2RtLabel and c2Shared are amd64's.
func (c *a64Compiler) c2RtLabel(ctx int, in bool) arm64.Label {
	form := c.c2Form(ctx)
	for _, r := range c.c2Rts {
		if r.form == form && r.in == in {
			return r.l
		}
	}
	l := c.a.NewLabel()
	c.c2Rts = append(c.c2Rts, a64C2Rt{ctx, in, form, l})
	return l
}

func (c *a64Compiler) c2Shared(ctx int, in bool) {
	back := c.a.NewLabel()
	c.a.Adr(a64A, back)
	c.a.B(c.c2RtLabel(ctx, in))
	c.a.Bind(back)
}

// c2Routines is amd64's: the address to go on at, in A, kept in the
// context's GoSite, and jumped to through A.
func (c *a64Compiler) c2Routines() {
	for i := range c.c2Wraps {
		if w := &c.c2Wraps[i]; !w.done {
			c.c2Wrapper(w)
		}
	}
	for _, r := range c.c2Rts {
		c.a.Bind(r.l)
		c.a.Store(a64Ctx, abi.OffGoSite, a64A)
		if !r.in {
			c.c2Charge(r.ctx)
			c.a.Load(a64A, a64Ctx, abi.OffGoSite)
			c.a.Br(a64A)
			continue
		}
		c.a.Store32(a64Ctx, abi.OffC2Base, c.c2I(r.ctx, a64A))
		c.c2DueRt()
		c.a.B(c.c2DueSet)
	}
	if c.c2DueMade {
		c.a.Bind(c.c2Due)
		c.a.Store(a64Ctx, abi.OffGoSite, a64A)
		c.a.Bind(c.c2DueSet)
		c.c2SetDue()
		c.a.Load(a64A, a64Ctx, abi.OffGoSite)
		c.a.Br(a64A)
	}
}

// c2Stub is amd64's.
func (c *a64Compiler) c2Stub(s *ssa.FrameState, kind uint64) arm64.Label {
	i := c2StubIndex(s, kind, len(c.stubAt))
	if i >= 0 {
		if len(c.c2StubAt) != len(c.stubAt) {
			c.c2StubAt = slices.Grow(c.c2StubAt[:0], len(c.stubAt))[:len(c.stubAt)]
			clear(c.c2StubAt)
		}
		if e := c.c2StubAt[i]; e.l != 0 && e.form == int32(c.c2Form(c.budget)) {
			return arm64.Label(e.l - 1)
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
		c.budgetStubs, c.budgetReal = map[budgetStub]arm64.Label{}, map[arm64.Label]arm64.Label{}
	}
	if i >= 0 && c.c2StubAt[i].l == 0 {
		c.c2StubAt[i] = c2StubOf{int32(l) + 1, int32(c.c2Form(ctx))}
	} else {
		c.budgetStubs[k] = l
	}
	c.c2Wraps = append(c.c2Wraps, a64C2Wrap{l: l, real: real, ctx: int32(ctx)})
	return l
}

// a64C2Wrap and a64C2WrapPos are amd64's c2Wrap and c2WrapPos.
type a64C2Wrap struct {
	l, real arm64.Label
	ctx     int32
	done    bool
}

type a64C2WrapPos struct {
	pos, ctx int32
	l        arm64.Label
}

// c2SortWraps, c2WrapsFor and c2Wrapper are amd64's.
func (c *a64Compiler) c2SortWraps(from int) []a64C2Wrap {
	ws := c.c2Wraps[from:]
	slices.SortFunc(ws, func(a, b a64C2Wrap) int { return int(a.real) - int(b.real) })
	return ws
}

func (c *a64Compiler) c2WrapsFor(ws []a64C2Wrap, l arm64.Label) {
	if len(ws) == 0 {
		return
	}
	k, _ := slices.BinarySearchFunc(ws, l, func(w a64C2Wrap, l arm64.Label) int { return int(w.real) - int(l) })
	for ; k < len(ws) && ws[k].real == l; k++ {
		c.c2Wrapper(&ws[k])
	}
}

func (c *a64Compiler) c2Wrapper(w *a64C2Wrap) {
	w.done = true
	c.c2WrapAt = append(c.c2WrapAt, a64C2WrapPos{int32(c.a.Len()), w.ctx, w.l})
	c.a.Bind(w.l)
	c.a.Adr(a64A, w.real)
	c.a.B(c.c2RtLabel(int(w.ctx), false))
}

// c2Want is amd64's.
func (c *a64Compiler) c2Want(catch, kept bool) {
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

// typedRoutine is amd64's.
func (c *a64Compiler) typedRoutine(l arm64.Label) bool {
	for i, way := range c.typedWay {
		if c.typedWayUsed[i] && l == way {
			return true
		}
	}
	return false
}

// c2Routine is amd64's.
func (c *a64Compiler) c2Routine(l arm64.Label) bool {
	return c.refStoringUsed && l == c.refStoring ||
		c.rememberObjUsed && l == c.rememberObj ||
		c.elemBarrierUsed && l == c.elemBarrier ||
		c.probeUsed[0] && l == c.probe[0] || c.probeUsed[1] && l == c.probe[1] ||
		c.numberUsed && (l == c.numberStr || l == c.numberInt32) ||
		c.stringAddUsed && l == c.stringAddStr || c.stringFormUsed && l == c.stringForm ||
		c.typedRoutine(l) ||
		c.growingUsed && l == c.growing || c.c2RtOf(l)
}

// c2RtOf is amd64's.
func (c *a64Compiler) c2RtOf(l arm64.Label) bool {
	for _, r := range c.c2Rts {
		if r.l == l {
			return true
		}
	}
	return c.c2DueMade && (l == c.c2Due || l == c.c2DueSet)
}

// c2BackEdge is amd64's: the due turn loaded into B and compared with i,
// in p's register.
func (c *a64Compiler) c2BackEdge(k int, to *ssa.Block, last bool) {
	r := arm64.Reg(c.locAt(c.c2s[k].p).reg)
	poll, turned := c.a.NewLabel(), c.labels[to.ID]
	c.a.LoadU32(a64B, a64Ctx, abi.OffC2Due)
	c.a.Cmp(r, a64B, false)
	if last {
		c.a.BCond(arm64.NE, turned)
		c.a.B(poll)
	} else {
		turned = c.a.NewLabel()
		c.a.BCond(arm64.EQ, poll)
		c.a.Bind(turned)
	}
	c.addCold(a64Cold{kind: a64ColdC2Poll, l0: poll, l1: turned, b: to, i0: int32(c2Ctx(k, c2AtP))})
}

// c2Cold is amd64's.
func (c *a64Compiler) c2Cold(it *a64Cold) {
	saved := c.budget
	c.setCtx(int(it.i0))
	defer func() { c.setCtx(saved) }()
	switch it.kind {
	case a64ColdC2Poll:
		to := it.b
		r := arm64.Reg(c.locAt(c.c2s[c2LoopOf(c.budget)].p).reg)
		spent := c.a.NewLabel()
		c.a.Bind(it.l0)
		c.c2Charge(c.budget)
		c.a.Store32(a64Ctx, abi.OffC2Base, r)
		c.a.BCond(arm64.LE, spent)
		c.c2DueAt(it.l1)
		c.a.Bind(spent)
		c.edgeSpare(func(poll arm64.Label) {
			c.a.Load(a64A, a64B, 0)
			c.a.Cbnz(a64A, poll, true)
		}, func() {
			c.movImm(a64A, abi.EdgeBudget)
			c.a.Store(a64B, 0, a64A)
			c.c2DueAt(it.l1)
		})
		stub := c.stubLabel(to.Header, abi.ExitPoll)
		if c.enc.CallGo != 0 {
			c.goCalling(c.pollState(to, uint8(a64Locals), uint8(a64Stack)), &stub)
			c.a.B(it.l1)
			return
		}
		c.a.B(stub)
	}
}

// setCtx, setOut and c2Mark are amd64's.
func (c *a64Compiler) setCtx(b int) {
	if c.coldFrom >= 0 {
		c.giveCold()
	}
	c.budget = b
	if c.c2Bad != nil {
		c.c2Mark()
	}
}

func (c *a64Compiler) setOut(out bool) {
	c.c2Out = out
	if c.c2Bad != nil {
		c.c2Mark()
	}
}

func (c *a64Compiler) c2Mark() {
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
	if st < 0 {
		c.a.Binds, c.a.Leaves, c.a.Branches = nil, nil, nil
		c.ownWays()
	} else {
		c.a.Binds, c.a.Leaves, c.a.Branches = &c.c2Binds, &c.c2Leaves, &c.c2Jumps
	}
}

// c2State is amd64's.
func (c *a64Compiler) c2State(ctx int, out bool) int32 {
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

// c2TagBinds gives the labels bound since the last change of the code's
// state (c2Binds) the state st they were bound in: c2Check's tags, by
// label, a state plus 2, 0 for a label not bound.
func (c *a64Compiler) c2TagBinds(st int32) {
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

// c2Check is amd64's, the jumps those the assembler noted (Branches).
func (c *a64Compiler) c2Check() []int {
	line := c.c2Line
	at := func(pos int) int32 {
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
	last := int32(-1)
	if n := len(line); n > 0 {
		last = line[n-1].st
	}
	c.c2TagBinds(last)
	tags := c.c2Tags
	for _, w := range c.c2WrapAt {
		tags[w.l] = c.c2State(int(w.ctx), false) + 2
	}
	tag := func(l arm64.Label) int32 {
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
	// As amd64's: the jumps of the stretches in a loop's state, which
	// alone the assembler noted (c2Mark).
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
	c.steps += c2Jumps + c.c2CheckSteps(line)
	for _, pos := range c.c2Leaves {
		c.c2Why(at(int(pos)), -1, "a way out through a register or a return at", int(pos))
		bad(at(int(pos)))
	}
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

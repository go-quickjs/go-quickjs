package mir

import (
	"fmt"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// c2Loop is a loop whose back edge polls by its induction variable rather
// than by the counter in memory (docs/jit-design.md, stage 7c): a header
// phi p, an int32, that the back edge gives a = x + 1, x being p or a phi
// of the latch -- the back edge's source -- that every way into the latch
// from inside the loop gives p (an await's resumption gives it what it
// reloads). Its back edge compares a, moved into p, with the context's due
// turn (abi.Context's C2Due) and, there, charges the turns since the
// count's base (C2Base) to the counter (BackEdges), makes a the base, and
// polls as a memory poll does where the count is spent, or sets the next
// due turn (abi.C2DueAt): the turn the count would be spent at, or
// abi.C2Span turns on.
//
// The count stays exact without a store each turn. Wherever the loop is
// entered -- its header, or the latch from outside -- the turn's i is the
// base and the due turn is set from the counter; wherever the count
// leaves the code's hands -- an edge out of the loop, an exit -- i less
// the base is charged first; a call of Go leaves i in the context's
// C2Turn, and Go charges and makes it the base before it reads the
// counter, and sets the due turn as it goes back (C2Take, C2Give). So the
// counter Go reads, and the turn the loop polls at, are a memory poll's.
// The turn's i is p in the loop's blocks but the latch; in the latch x
// until a is made, then a - 1.
//
// A loop takes it where its body makes no call (no OpCall, no OpTailSelf)
// but an await's (c2Await): a native callee's entry poll counts in memory,
// as the loop would, and a call of Go made each turn takes hundreds of
// cycles, which hide the memory poll's chain, where charging the count out
// and in around it would cost code at every site and gain nothing. The
// calls of Go an operation makes on its slow paths, and an await, which
// resumes in place, it charges around. It is entered only at its header or
// at the latch from outside, x then a phi (c2Head, c2Entered). It takes
// C2 where its budget gets no register and p gets one (decideC2), and
// where the emission charges every way out and in, which the emitter
// checks (c2Check), the function emitted again with the loop polling in
// memory where it does not (core's c2Off).
type c2Loop struct {
	header, latch *ssa.Block
	p, x, a       *ssa.Value
	// budget is the budget loop (findBudgets) of the same header, or -1;
	// on says the loop takes C2 (decideC2).
	budget int
	on     bool
}

// The turn's i in a C2 loop's code (c2Loop): p, x, or a - 1.
const (
	c2AtP = iota
	c2AtX
	c2AtA
)

// A C2 loop's code is emitted with the compiler's budget (amd64's
// compiler.budget) a context of its own, c2Ctx(k, at): -4 and below, as
// a budget loop's is its index and none -1.
func c2Ctx(k, at int) int { return -4 - (k<<2 | at) }

// c2LoopOf is the C2 loop of context ctx, or -1.
func c2LoopOf(ctx int) int {
	if ctx > -4 {
		return -1
	}
	return (-4 - ctx) >> 2
}

// c2AtOf is where context ctx's turn's i is (c2AtP, c2AtX, c2AtA).
func c2AtOf(ctx int) int { return (-4 - ctx) & 3 }

// c2Head is the loop of header h, those blocks whose entry in the table
// in is mark, if its header and latch are C2's (c2Loop): what its body's
// blocks must also be is c2Block's to say, in the scan findBudgets makes
// of them.
func c2Head(h *ssa.Block, in []int, mark int) (c2Loop, bool) {
	back := -1
	for i, isBack := range h.Backedge {
		if isBack {
			if back >= 0 {
				return c2Loop{}, false
			}
			back = i
		}
	}
	if back < 0 {
		return c2Loop{}, false
	}
	latch := h.Preds[back]
	if in[latch.ID] != mark {
		// A generator's loop, whose turn goes on from the yield's
		// resumption, outside it.
		return c2Loop{}, false
	}
	var l c2Loop
	for _, p := range h.Values {
		if p.Op != ssa.OpPhi {
			break
		}
		if p.Type != ssa.Int32 || back >= len(p.Args) {
			continue
		}
		a := p.Args[back]
		if a.Block != latch || (a.Op != ssa.OpAddI32Ov && a.Op != ssa.OpAddI32) || len(a.Args) != 2 {
			continue
		}
		x, k := a.Args[0], a.Args[1]
		if k.Op != ssa.OpConstI32 {
			x, k = k, x
		}
		if k.Op != ssa.OpConstI32 || int32(k.Const.Bits) != 1 {
			continue
		}
		if x != p && !c2Merges(x, p, latch, in, mark) {
			continue
		}
		l = c2Loop{header: h, latch: latch, p: p, x: x, a: a}
		break
	}
	return l, l.p != nil
}

// c2Await reports whether v, a call in a loop's body, is an await's
// (ssa.GoAwait), which C2 takes: its suspension and its resumption, in
// place, are charged as a call of Go is, and it suspends on a turn the
// loop's code chose, not each turn as a call made there.
func c2Await(v *ssa.Value) bool {
	sites := v.Calls()
	if v.Op != ssa.OpCall || len(sites) == 0 {
		return false
	}
	for _, s := range sites {
		if s.Go != ssa.GoAwait {
			return false
		}
	}
	return true
}

// c2Entered reports whether block b of loop l, those blocks whose entry in
// the table in is mark, is entered from outside the loop where C2 cannot
// charge the count in: anywhere but at its header, or at its latch where x
// is the latch's phi.
func (l *c2Loop) c2Entered(b *ssa.Block, in []int, mark int) bool {
	if b == l.header || b == l.latch && l.x != l.p {
		return false
	}
	for _, q := range b.Preds {
		if in[q.ID] != mark {
			return true
		}
	}
	return false
}

// c2Merges reports whether x is a phi of the latch that every way into it
// from inside the loop -- the blocks whose entry in in is mark -- gives p.
func c2Merges(x, p *ssa.Value, latch *ssa.Block, in []int, mark int) bool {
	if x.Op != ssa.OpPhi || x.Block != latch || latch == p.Block || len(x.Args) != len(latch.Preds) {
		return false
	}
	for j, q := range latch.Preds {
		if in[q.ID] == mark && x.Args[j] != p {
			return false
		}
	}
	return true
}

// addC2 lists l, its blocks body.
func (c *core) addC2(l c2Loop, body []*ssa.Block) {
	if c.c2Of == nil {
		c.c2Of = c.ints(numBlocks(c.f))
	}
	c.c2s = append(c.c2s, l)
	for _, b := range body {
		c.c2Of[b.ID] = len(c.c2s)
	}
}

// regBudgets is how many budget loops count in a register.
func (c *core) regBudgets() int {
	n := 0
	for i := range c.budgets {
		if c.budgetReg(i) >= 0 {
			n++
		}
	}
	return n
}

// budgetChecks reports whether the emission check takes the loops that
// count their budget in a register (CheckBudgets, or the quickjs_verify
// build) and the compile has one.
func (c *core) budgetChecks() bool {
	return (c.opts.CheckBudgets || verifyBudgets) && c.regBudgets() > 0
}

// offHeader is the header, by block ID, of the C2 loop of c2Check's
// state k (c2State), or panics where k is a budget loop's, which the
// check takes where CheckBudgets says alone.
func (c *core) offHeader(k int) int {
	if k < len(c.c2s) {
		return c.c2s[k].header.ID
	}
	panic(&AllocationError{Msg: fmt.Sprintf("the loop at b%d counts its budget in a register, and a way into or out of its code does not keep the count: %s", c.budgets[k-len(c.c2s)].header.ID, c.c2Bud)})
}

// c2Why notes, the first time a budget loop's state is one of from and to,
// what c2Check found of it (offHeader's panic): a way, of what at pos, from
// the state from to the state to.
func (c *core) c2Why(from, to int32, what string, pos int) {
	if c.c2Bud != "" || from < int32(len(c.c2s)) && to < int32(len(c.c2s)) {
		return
	}
	c.c2Bud = fmt.Sprintf("%s %d, from state %d to %d (C2 loops %d)", what, pos, from, to, len(c.c2s))
}

// decideC2 says, once the function is allocated, which C2 loops take it:
// those whose budget has no register, whose p has one, whose x and a have
// locations of their own, and which the compile has not refused (Options'
// core's c2Off). It reports whether any does.
func (c *core) decideC2() bool {
	any := false
	for k := range c.c2s {
		l := &c.c2s[k]
		l.on = false
		if c.opts.NoC2 || slices.Contains(c.c2Off, l.header.ID) || c.budgetReg(l.budget) >= 0 {
			continue
		}
		p, ok := c.loc(l.p)
		if !ok || p.reg < 0 {
			continue
		}
		if _, ok := c.loc(l.x); !ok || c.isLazy(l.x) || c.isFused(l.x) {
			continue
		}
		if _, ok := c.loc(l.a); !ok || c.isLazy(l.a) || c.isFused(l.a) {
			continue
		}
		l.on, any = true, true
	}
	return any
}

// c2Of is the C2 loop block b is in, if it takes C2, or -1.
func (c *core) c2LoopOfBlock(b *ssa.Block) int {
	if b.ID < len(c.c2Of) {
		if k := c.c2Of[b.ID] - 1; k >= 0 && c.c2s[k].on {
			return k
		}
	}
	return -1
}

// c2EntryCtx is the context code at the start of block b runs in, of the
// C2 loop it is in (c2Ctx), or -1: the turn's i at the start of the latch
// is x, of any other block of the loop p.
func (c *core) c2EntryCtx(b *ssa.Block) int {
	k := c.c2LoopOfBlock(b)
	if k < 0 {
		return -1
	}
	if b == c.c2s[k].latch {
		return c2Ctx(k, c2AtX)
	}
	return c2Ctx(k, c2AtP)
}

// c2LoopState reports whether st, a code's state (c2State), is a C2
// loop's: not -1, outside every loop's count, nor a budget's in a
// register, which the check tells apart only where CheckBudgets or the
// quickjs_verify build says.
func (k *core) c2LoopState(st int32) bool { return st >= 0 && int(st) < len(k.c2s) }

// c2CheckSteps is the compile's steps of c2Check's look at line, the
// code's changes of state (c2Mark): the C2 loops' alone, as a compile
// that checks no budget's register (CheckBudgets, quickjs_verify) has
// them -- a change into a C2 loop's state, and the first out of it, which
// such a compile has into -1 where this one may have into a budget's. The
// budgets' check is the tests' and the verifier's, not the compile's: its
// changes and jumps had counted too, and a build with the verifier's tag,
// whose steps TestJITCompileWork holds, made 10.8 times loops400's
// emission steps.
func (k *core) c2CheckSteps(line []c2Mark) int {
	n, in := 0, false
	for _, m := range line {
		switch {
		case k.c2LoopState(m.st):
			n++
			in = true
		case in:
			n++
			in = false
		}
	}
	return n
}

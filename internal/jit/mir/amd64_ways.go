package mir

import (
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// amd64Ways is what checkWays is to have of the code, as the assembler notes it:
// the labels bound, the ways out, the jumps and the labels whose address is
// taken. Within a C2 loop the assembler's notes go to c2Check's lists, which
// takeWays copies: jumps and leaves are how many of those it has.
type amd64Ways struct {
	binds         []amd64.Label
	ends          []int32
	goes, addrs   []amd64.Jump
	jumps, leaves int
}

// startWays has the assembler note the code's ways, where they are checked.
func (c *compiler) startWays() {
	if !c.checks() && c.opts.Fill == 0 {
		return
	}
	c.ways, c.wayMarks = new(wayLog), new(amd64Ways)
	c.a.AddrLog = &c.wayMarks.addrs
	c.ownWays()
}

// ownWays has the notes go to wayMarks: outside every C2 loop.
func (c *compiler) ownWays() {
	if w := c.wayMarks; w != nil {
		c.a.Binds, c.a.Leaves, c.a.JumpLog = &w.binds, &w.ends, &w.goes
	}
}

// takeWays copies what c2Check's lists have that is new, before c2TagBinds
// empties the labels'.
func (c *compiler) takeWays() {
	w := c.wayMarks
	if w == nil {
		return
	}
	w.binds = append(w.binds, c.c2Binds...)
	w.ends, w.goes = append(w.ends, c.c2Leaves[w.leaves:]...), append(w.goes, c.c2Jumps[w.jumps:]...)
	w.leaves, w.jumps = len(c.c2Leaves), len(c.c2Jumps)
}

// endWays ends the notes, the code emitted, and gives checkWays' log what they
// say.
func (c *compiler) endWays() {
	m, w := c.wayMarks, c.ways
	if m == nil {
		return
	}
	c.takeWays()
	c.a.Binds, c.a.Leaves, c.a.JumpLog, c.a.AddrLog = nil, nil, nil, nil
	for _, l := range m.binds {
		w.binds = append(w.binds, wayBind{int32(c.a.Offset(l)), int32(l)})
	}
	w.ends = m.ends
	for _, j := range m.goes {
		w.jumps = append(w.jumps, wayJump{pos: j.At, label: int32(j.L), on: !c.a.Always(int(j.At))})
	}
	for _, j := range m.addrs {
		w.jumps = append(w.jumps, wayJump{pos: j.At, label: int32(j.L), on: true})
	}
	for _, g := range c.goFails {
		w.also = append(w.also, wayAlso{int32(g.back), int32(g.to)})
	}
	for _, g := range c.goCatches {
		w.also = append(w.also, wayAlso{int32(g.back), int32(g.to)})
	}
	for _, k := range c.conts {
		if k.cont != k.lazy {
			w.also = append(w.also, wayAlso{int32(k.cont), int32(k.lazy)})
		}
		w.calls = append(w.calls, wayCall{back: int32(k.cont), live: &k.st.Safepoint, call: k.st})
	}
}

// comesBack notes that a call of Go whose map is live comes back at back, and
// the state that Go makes the frames it is made from by, if any (goFrames).
func (c *compiler) comesBack(live **abi.SafepointMap, back amd64.Label) {
	if c.ways != nil {
		c.ways.calls = append(c.ways.calls, wayCall{back: int32(back), live: live, call: c.goFrames})
	}
}

// spendSaves notes, where native call v begins, that its save slots hold nothing
// of its own yet, and has the code of a compile that poisons its slots write
// that there, for Go to find where it makes a frame of one (IsSpillPoison).
func (c *compiler) spendSaves(v *ssa.Value) {
	if c.ways == nil {
		return
	}
	c.slotsSpent(v, c.a.Len())
	if !c.opts.PoisonSpills {
		return
	}
	for _, sv := range c.savesOf(v) {
		if sv.frame == 0 && sv.slot < poisonedSlots {
			c.movImm(scratchA, SpillPoison(uint64(c.f.Self), sv.slot))
			c.a.Store(c.spillBase(), c.spillDisp(sv.slot), scratchA)
		}
	}
}

// storedSlots and loadsSlots note a store that has been emitted to n spill
// slots from slot on, and a load that is to be.
func (c *compiler) storedSlots(slot, n int) {
	if c.ways != nil {
		c.slotStored(slot, n, c.a.Len())
	}
}

func (c *compiler) loadsSlots(slot, n int) {
	if c.ways != nil {
		c.slotLoaded(slot, n, c.a.Len())
	}
}

// fillBlock lays the filling after block i of n.
func (c *compiler) fillBlock(i, n int) { c.a.Fill(c.afterBlock(i, n, c.a.Len())) }

// fillCold lays the filling after the exit, cold path or catch just laid.
func (c *compiler) fillCold() {
	n, _ := c.afterCold(len(c.stubFor)+len(c.cold)+len(c.catches), c.a.Len())
	c.a.Fill(n)
}

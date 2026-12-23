package mir

import (
	"fmt"
	"slices"
	"sort"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// CheckAllocations, if set, has every compile check its register
// allocation (checkAllocation) and panic with what it found wrong: for
// tests, and for runs that are to find a miscompile where it is made
// (QJS_JIT_STRESS's check). Set it before any compile.
var CheckAllocations bool

// CheckBudgets, if set, has every compile's emission check (c2Check) take
// the loops that count their budget in a register (budget) besides the C2
// loops, and panic, with an AllocationError, where a way into or out of
// such a loop's code does not keep its count: for tests, the
// quickjs_verify build and QJS_JIT_STRESS's check, as CheckAllocations.
// Without it those loops' ways keep the count by construction, unchecked,
// and a compile with no C2 loop makes no check. Set it before any compile.
var CheckBudgets bool

// AllocationError is what a failed check of an allocation, or of a
// budget's register (CheckBudgets), panics with:
// compiles do not take it for a function they refuse (compileAMD64's
// recover passes it on).
type AllocationError struct{ Msg string }

func (e *AllocationError) Error() string { return "mir: allocation check: " + e.Msg }

// checkAllocation checks allocate's work against what is plainly right,
// found by other means: the intervals against liveness computed by block
// sets over every value, iterated until none grows, the uses listed
// (refIntervals); no two values whose intervals meet given one register of
// a class, or one spill slot -- a split value's register only to its last
// use but a frame state's, found again here, where no call that saves the
// registers comes between, and in its own block -- and the slots a native
// call saves its registers in its own.
func (c *core) checkAllocation(iv []interval, rec []useRec, spillCount int) {
	fail := func(format string, args ...any) {
		panic(&AllocationError{fmt.Sprintf(format, args...)})
	}
	ref, real, liveAt, liveInSpan := c.refIntervals()
	nf := c.f.NumValues()
	for id := range nf {
		a, b := iv[id], ref[id]
		if (a.v == nil) != (b.v == nil) || a.v != nil && (a.start != b.start || a.end != b.end) {
			fail("%v: interval %d..%d (made %t), want %d..%d (made %t)", c.valueOf(iv, ref, id), a.start, a.end, a.v != nil, b.start, b.end, b.v != nil)
		}
	}
	// Each register, by class, and each spill slot: its values' intervals
	// in order of start, each ending before the next begins.
	type span struct{ start, end, id int }
	byLoc := map[[2]int][]span{}
	for id := range iv {
		it := &iv[id]
		if it.v == nil {
			continue
		}
		l, ok := c.loc(it.v)
		if !ok {
			fail("%v has an interval and no location", it.v)
		}
		if reg, slot, split := c.split(it.v); split {
			u := real[id]
			if u.far || u.end != int(rec[id].real) {
				fail("%v split: its last use but a frame state's at %d, far %t, want %d", it.v, int(rec[id].real), u.far, u.end)
			}
			if slot >= spillCount {
				fail("%v: spill slot %d of %d", it.v, slot, spillCount)
			}
			byLoc[[2]int{2, slot}] = append(byLoc[[2]int{2, slot}], span{it.start, it.end, id})
			byLoc[[2]int{b2i(isFloat(it.v)), reg}] = append(byLoc[[2]int{b2i(isFloat(it.v)), reg}], span{it.start, u.end, id})
			continue
		}
		key := [2]int{0, l.reg}
		switch {
		case l.reg >= 0 && isFloat(it.v):
			key[0] = 1
		case l.reg < 0 && id >= nf:
			continue // a budget loop's register given up: counted in memory
		case l.reg < 0:
			if l.spill < 0 || l.spill >= spillCount {
				fail("%v: spill slot %d of %d", it.v, l.spill, spillCount)
			}
			key = [2]int{2, l.spill}
		}
		byLoc[key] = append(byLoc[key], span{it.start, it.end, id})
	}
	for key, spans := range byLoc {
		sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
		if key[0] == 2 {
			// A spill slot: its values never live at once, their
			// intervals meeting or not (spillClasses).
			for i := range spans {
				for j := i + 1; j < len(spans) && spans[j].start <= spans[i].end; j++ {
					a, b := iv[spans[i].id].v, iv[spans[j].id].v
					if liveAt(a, b, false) || liveAt(b, a, false) {
						fail("v%d (%d..%d) and v%d (%d..%d) share location %v, live at once", a.ID, spans[i].start, spans[i].end, b.ID, spans[j].start, spans[j].end, key)
					}
				}
			}
			continue
		}
		for i, a := range spans {
			for _, b := range spans[i+1:] {
				if b.start > a.end {
					break
				}
				if b.start == a.end && slices.Contains(c.reusableOperands(iv[b.id].v), iv[a.id].v) {
					continue
				}
				if (c.scanSt.hasHoles || c.localPhi != nil && (c.localPhi[a.id] || c.localPhi[b.id])) && a.id < nf && b.id < nf {
					va, vb := iv[a.id].v, iv[b.id].v
					if !liveAt(va, vb, !slices.Contains(c.reusableOperands(vb), va)) &&
						!liveAt(vb, va, !slices.Contains(c.reusableOperands(va), vb)) {
						continue
					}
				}
				if c.scanSt.hasHoles && (a.id < nf) != (b.id < nf) {
					vid, lo, hi := a.id, b.start, b.end
					if b.id < nf {
						vid, lo, hi = b.id, a.start, a.end
					}
					if !liveInSpan(vid, lo, hi) {
						continue
					}
				}
				fail("v%d (%d..%d) and v%d (%d..%d) share location %v", a.id, a.start, a.end, b.id, b.start, b.end, key)
			}
		}
	}
	// A call's saves: each register once, each in a slot of its own past
	// the spill slots, or read back from the frame.
	for _, b := range c.order {
		for _, v := range b.Values {
			saves := c.savesOf(v)
			for i, s := range saves {
				if s.frame == 0 && s.slot < spillCount {
					fail("%v saves r%d in spill slot %d", v, s.reg, s.slot)
				}
				for _, t := range saves[:i] {
					if t.reg == s.reg && t.float == s.float || s.frame == 0 && t.frame == 0 && t.slot == s.slot {
						fail("%v saves r%d (slot %d) and r%d (slot %d)", v, t.reg, t.slot, s.reg, s.slot)
					}
				}
			}
		}
	}
}

// checkRecordSlots checks the slots of the native calls' records the
// calls write themselves (decideRecords), each past the spill slots, the
// saves' slots and the keep cells: a ref record's among the ref records'
// own, a number-only record's among theirs, so that no slot a spill, a
// save or a number-only record writes the number word of holds a pointer
// word a record left; a ref record written with its number word; and a
// call's records each in a slot of its own, which its description names.
func (c *core) checkRecordSlots() {
	fail := func(format string, args ...any) {
		panic(&AllocationError{fmt.Sprintf(format, args...)})
	}
	cs := c.cs
	first := c.recordsBase() - c.spillBase()
	for _, rg := range cs.ranges {
		v, written := rg.v, cs.out[rg.wlo:rg.whi]
		for i, r := range written {
			switch at := r.at; {
			case at < c.spills:
				fail("%v records in spill or save slot %d", v, at)
			case at < first:
				fail("%v records in keep cell %d", v, at-c.spills)
			case r.ref && !r.num:
				fail("%v records the pointer word of slot %d without its number word", v, r.slot)
			case r.ref && at >= first+c.recRefs:
				fail("%v has a ref record in slot %d, past the ref records' %d", v, at, c.recRefs)
			case !r.ref && (at < first+c.recRefs || at >= first+c.recRefs+c.recNums):
				fail("%v has a number-only record in slot %d, outside the number-only records' %d past %d", v, at, c.recNums, first+c.recRefs)
			}
			for _, t := range written[:i] {
				if t.at == r.at {
					fail("%v records twice in slot %d", v, r.at)
				}
			}
			if r.desc < int(rg.lo) || r.desc >= int(rg.hi) || cs.records != nil && int(cs.records[r.desc].At) != c.spillBase()+r.at {
				fail("%v's record of slot %d described elsewhere", v, r.slot)
			}
		}
	}
}

// checkDecidedRecords checks that native call v's records, decided once
// (decideRecords) where rg says, are those its state s, described as
// callState describes it, decides now.
func (c *core) checkDecidedRecords(v *ssa.Value, s *ssa.FrameState, skipLo, skipHi, window, operands int, rg recRange) {
	cs := c.cs
	c.stateRecords(v, s, skipLo, skipHi, window, operands)
	fail := func(format string, args ...any) {
		panic(&AllocationError{fmt.Sprintf("%v: ", v) + fmt.Sprintf(format, args...)})
	}
	recs, written := cs.records[rg.lo:rg.hi], cs.out[rg.wlo:rg.whi]
	if cs.shared != rg.shared {
		fail("the records of node %d decided shared, of %d now", rg.shared, cs.shared)
	}
	if len(cs.refRecs)+len(cs.restRecs) != len(recs) {
		fail("%d records decided, %d now", len(recs), len(cs.refRecs)+len(cs.restRecs))
	}
	k := 0
	for i := range recs {
		d, e := recs[i], cs.restRecs
		r, rs, j := callRecord{}, cs.rest, i-len(cs.refRecs)
		if i < len(cs.refRecs) {
			e, rs, j = cs.refRecs, cs.refs, i
		}
		n := e[j]
		if d.Slot != n.Slot || d.Origin != n.Origin || d.Load != n.Load || d.Ref != n.Ref ||
			d.Num.N != n.Num.N || d.Num.Kind != n.Num.Kind || d.Shadow.N != n.Shadow.N || d.Shadow.Kind != n.Shadow.Kind {
			fail("the record of slot %d described otherwise than now", d.Slot)
		}
		r = rs[j]
		if !r.num && !r.ref {
			continue
		}
		if k == len(written) {
			fail("the record of slot %d written now, not as decided", d.Slot)
		}
		w := written[k]
		k++
		if w.slot != r.slot || w.x != r.x || w.num != r.num || w.ref != r.ref || w.big != r.big || w.desc != int(rg.lo)+i {
			fail("the record of slot %d written otherwise than now", d.Slot)
		}
	}
	if k != len(written) {
		fail("%d records written as decided, %d now", len(written), k)
	}
}

// valueOf names value id for a failed check.
func (c *core) valueOf(iv, ref []interval, id int) string {
	if iv[id].v != nil {
		return iv[id].v.String()
	}
	if ref[id].v != nil {
		return ref[id].v.String()
	}
	return fmt.Sprintf("v%d", id)
}

// refIntervals are the intervals, by value ID, as allocate made them
// before its uses were met once and its liveness found value by value:
// every use listed, block-level sets of the values used outside the block
// defining them, iterated backwards over the blocks until none grows, and
// each value's interval stretched over each block it is live in or out of.
// Of each value it also finds its last use but a frame state's, and
// whether one is in another block than its own, or after a call in its
// block that saves the registers (savingCall), or by a call that may read
// it again (callsAgain), or whether its own instruction's state reads it
// (far): what a split value must not be.
func (c *core) refIntervals() ([]interval, []realUse, func(a, b *ssa.Value, inclusive bool) bool, func(id, lo, hi int) bool) {
	nv, nb := c.f.NumValues(), numBlocks(c.f)
	pos := make([]int, nv)
	for i := range pos {
		pos[i] = -1
	}
	start, end := make([]int, nb), make([]int, nb)
	var at []*ssa.Block
	for _, b := range c.order {
		start[b.ID] = len(at)
		at = append(at, b)
		for _, v := range b.Values {
			pos[v.ID] = len(at)
			at = append(at, b)
		}
		end[b.ID] = len(at)
		at = append(at, b)
	}
	type use struct {
		v     *ssa.Value
		pos   int
		state bool
		// again marks an operand of a call that may read it after Go
		// has had the registers (callsAgain).
		again bool
		// own is, for an instruction's state, the position of the first
		// of its values, which share it, or 0.
		own int
	}
	var uses []use
	need := func(v *ssa.Value) bool { return hasResult(v) && !c.isLazy(v) }
	own := 0
	useState := func(s *ssa.FrameState, at int, moved *ssa.Block) {
		if s == nil {
			return
		}
		add := func(x *ssa.Value) {
			if moved == nil || x.Op != ssa.OpPhi || x.Block != moved {
				uses = append(uses, use{v: x, pos: at, state: true, own: own})
			}
		}
		for _, v := range s.All() {
			if x := bigKept(v); x != nil {
				add(x)
				if c.isLazy(v) {
					continue
				}
			}
			if c.isLazy(v) || remat(v) {
				if x := i32Boxed(v); x != nil {
					add(x)
					continue
				}
				for _, a := range stateOperands(v) {
					add(a)
				}
				continue
			}
			add(v)
			if v.Shadow != nil && !isKeepCell(v.Shadow) {
				add(v.Shadow)
			}
		}
	}
	for _, b := range c.order {
		first := 0
		for i, v := range b.Values {
			if v.Op == ssa.OpPhi || v.Op == ssa.OpBoxObject {
				continue
			}
			p, fused := pos[v.ID], c.isFused(v)
			if first == 0 {
				first = p
			}
			if fused {
				p = end[b.ID]
			}
			again := callsAgain(v)
			// A call whose pool Go fills reads its operands again after
			// Go's call, as a routine does after script (allocate's uses).
			pa := p
			if !fused && (ssa.RefillsPools(v) || ssa.ReadsAfterScript(v)) {
				pa = p + 1
			}
			for ai, a := range v.Args {
				if v.Op == ssa.OpKept && ai == 0 && isKeepCell(a) {
					continue
				}
				if v.Op == ssa.OpJoinCheck && ai >= 1 && ai%2 == 1 && isKeepCell(a) {
					continue
				}
				uses = append(uses, use{v: a, pos: pa, again: again})
				if a.Op == ssa.OpBoxF64 || a.Op == ssa.OpBoxBool {
					uses = append(uses, use{v: a.Args[0], pos: pa, again: again})
					if x := i32Boxed(a); x != nil {
						uses = append(uses, use{v: x, pos: pa, again: again})
					}
				}
				if a.Shadow != nil && !isKeepCell(a.Shadow) {
					uses = append(uses, use{v: a.Shadow, pos: pa, again: again})
				}
			}
			at := p
			if again {
				at++
			}
			if lo := v.LeftOut(); lo != nil {
				useState(lo, p, nil)
			}
			if !fused && i+1 < len(b.Values) && b.Values[i+1].State == v.State {
				continue
			}
			own = first
			useState(v.State, at, nil)
			own, first = 0, 0
		}
		if b.Control != nil {
			if c.isLazy(b.Control) {
				for _, a := range b.Control.Args {
					uses = append(uses, use{v: a, pos: end[b.ID]})
				}
				if x := i32Boxed(b.Control); x != nil {
					uses = append(uses, use{v: x, pos: end[b.ID]})
				}
			} else {
				uses = append(uses, use{v: b.Control, pos: end[b.ID]})
				if b.Control.Shadow != nil && !isKeepCell(b.Control.Shadow) {
					uses = append(uses, use{v: b.Control.Shadow, pos: end[b.ID]})
				}
			}
		}
		useState(b.State, end[b.ID], nil)
		if b.LoopHeader {
			useState(b.Header, start[b.ID], nil)
		}
		for _, s := range b.Succs {
			for i, p := range s.Preds {
				if p != b {
					continue
				}
				for _, phi := range s.Values {
					if phi.Op != ssa.OpPhi {
						break
					}
					uses = append(uses, use{v: phi.Args[i], pos: end[b.ID]})
				}
				if s.LoopHeader && s.Backedge[i] {
					useState(s.Header, end[b.ID], s)
				}
			}
		}
	}
	defBlock := make([]*ssa.Block, nv)
	for _, b := range c.order {
		for _, v := range b.Values {
			defBlock[v.ID] = b
		}
	}
	gid := make([]int, nv)
	var byID []*ssa.Value
	for _, u := range uses {
		if need(u.v) && gid[u.v.ID] == 0 && defBlock[u.v.ID] != at[u.pos] {
			byID = append(byID, u.v)
			gid[u.v.ID] = len(byID)
		}
	}
	words := (len(byID) + 63) / 64
	defsIn, usesIn, liveIn := make([]valueSet, nb), make([]valueSet, nb), make([]valueSet, nb)
	for _, b := range c.order {
		defsIn[b.ID], usesIn[b.ID], liveIn[b.ID] = make(valueSet, words), make(valueSet, words), make(valueSet, words)
		for _, v := range b.Values {
			if g := gid[v.ID]; g != 0 {
				defsIn[b.ID].add(g - 1)
			}
		}
	}
	for _, u := range uses {
		if g := gid[u.v.ID]; g != 0 && defBlock[u.v.ID] != at[u.pos] {
			usesIn[at[u.pos].ID].add(g - 1)
		}
	}
	in := make(valueSet, words)
	for changed := true; changed; {
		changed = false
		for i := len(c.order) - 1; i >= 0; i-- {
			b := c.order[i]
			copy(in, usesIn[b.ID])
			defs := defsIn[b.ID]
			for _, s := range b.Succs {
				if live := liveIn[s.ID]; live != nil {
					for w := range in {
						in[w] |= live[w] &^ defs[w]
					}
				}
			}
			if !slices.Equal(in, liveIn[b.ID]) {
				copy(liveIn[b.ID], in)
				changed = true
			}
		}
	}
	iv := make([]interval, nv)
	get := func(v *ssa.Value) *interval {
		it := &iv[v.ID]
		if it.v == nil {
			p := pos[v.ID]
			if v.Op == ssa.OpPhi {
				p = start[v.Block.ID]
			}
			*it = interval{v: v, start: p, end: p}
		}
		return it
	}
	for _, b := range c.order {
		for _, v := range b.Values {
			if need(v) {
				get(v)
			}
		}
	}
	for _, u := range uses {
		if need(u.v) {
			if it := get(u.v); u.pos > it.end {
				it.end = u.pos
			}
		}
	}
	for _, b := range c.order {
		bs := start[b.ID]
		liveIn[b.ID].each(func(id int) {
			it := get(byID[id])
			it.start, it.end = min(it.start, bs), max(it.end, bs)
		})
		for _, s := range b.Succs {
			if liveIn[s.ID] == nil {
				continue
			}
			liveIn[s.ID].each(func(id int) {
				v := byID[id]
				if v.Block == s && v.Op == ssa.OpPhi {
					return
				}
				it := get(v)
				it.end = max(it.end, end[b.ID])
				if bs < it.start && !defsIn[b.ID].has(id) {
					it.start = bs
				}
			})
		}
	}
	for i := range iv {
		if it := &iv[i]; it.v != nil && it.v.Op == ssa.OpKeep && it.end == it.start && gid[i] == 0 {
			it.v = nil
		}
	}
	// The calls that save the registers, by position: at[p] is their
	// block. A value whose operation calls Go out of line (goesLive) is
	// one; made at its block's branch, it is the block's last value but
	// lazy ones, and what is read at the block's end is past it.
	calls := make([]bool, len(at))
	for _, b := range c.order {
		for _, v := range b.Values {
			if savingCall(v) || goesLive(v) {
				calls[pos[v.ID]] = true
			}
		}
	}
	real := make([]realUse, nv)
	for _, b := range c.order {
		for _, v := range b.Values {
			if need(v) {
				real[v.ID].end = pos[v.ID]
			}
		}
	}
	for _, u := range uses {
		if !need(u.v) {
			continue
		}
		r, def := &real[u.v.ID], pos[u.v.ID]
		if u.v.Op == ssa.OpPhi {
			def = start[u.v.Block.ID]
		}
		if u.state {
			r.far = r.far || u.own > 0 && def >= u.own
			continue
		}
		r.end = max(r.end, u.pos)
		if defBlock[u.v.ID] != at[u.pos] || u.again {
			r.far = true
			continue
		}
		for p := def + 1; p < u.pos; p++ {
			r.far = r.far || calls[p]
		}
	}
	// liveAt reports whether a is live where b is made: live into b's
	// block or made in it before b, and live out of it or used in it
	// after b; at a phi, its block's start, where its block's other phis
	// are taken as live -- what a spill class (spillClasses) may not
	// hold at once, found again from these uses and sets.
	usesOf := make([][]int, nv)
	for _, u := range uses {
		if need(u.v) {
			usesOf[u.v.ID] = append(usesOf[u.v.ID], u.pos)
		}
	}
	liveAt := func(a, b *ssa.Value, inclusive bool) bool {
		bb := defBlock[b.ID]
		into := func(blk *ssa.Block) bool {
			g := gid[a.ID]
			return g != 0 && liveIn[blk.ID] != nil && liveIn[blk.ID].has(g-1)
		}
		if b.Op == ssa.OpPhi {
			return defBlock[a.ID] == bb && a.Op == ssa.OpPhi || into(bb)
		}
		p := pos[b.ID]
		da := pos[a.ID]
		if a.Op == ssa.OpPhi {
			da = start[defBlock[a.ID].ID]
		}
		if !into(bb) && !(defBlock[a.ID] == bb && da < p) {
			return false
		}
		for _, s := range bb.Succs {
			if into(s) && !(defBlock[a.ID] == s && a.Op == ssa.OpPhi) {
				return true
			}
		}
		for _, q := range usesOf[a.ID] {
			if at[q] == bb && (q > p || inclusive && q == p) {
				return true
			}
		}
		return false
	}
	liveInSpan := func(id, lo, hi int) bool {
		g := gid[id]
		for _, blk := range c.order {
			if end[blk.ID] < lo || start[blk.ID] > hi {
				continue
			}
			if defBlock[id] == blk {
				return true
			}
			if g != 0 && liveIn[blk.ID] != nil && liveIn[blk.ID].has(g-1) {
				return true
			}
		}
		return false
	}
	return iv, real, liveAt, liveInSpan
}

// realUse is what refIntervals finds of a value's uses but frame states':
// the last's position, and whether the value may not be split (far).
type realUse struct {
	end int
	far bool
}

package mir

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"sort"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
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

// PoisonSpills, if set, has every compile's code write a word to each of its
// frame's first poisonedSlots spill slots as it is entered (SpillPoison), so
// that a call's map (abi.SafepointMap) that names a slot the code has not
// written fails the collection that reads the slot, and check what the maps
// name (checkMaps): for tests. Set it before any compile.
var PoisonSpills bool

// NarrowPools is how many bits less far arm64's assembler takes a branch to
// reach (arm64.Asm's Narrow), 0 for as far as it does: pools of veneers come
// in code of any length, between any two instructions that are not one run.
// For tests, and QJS_JIT_STRESS's pools. Set it before any compile.
var NarrowPools uint8

// poisonedSlots bounds what PoisonSpills adds to each way into a function: a
// long one has thousands of slots and a way in for each of its loops.
const poisonedSlots = 256

// SpillPoison is the word that the code of number self has in spill slot i
// before it writes the slot: a reference to an object, a string, a symbol or a
// BigInt past heap.RefsEnd, where none is in a heap of any size, so that nothing
// is kept for it. (A 32-bit system, where a reference is an address, has no JIT.)
// No two slots of a runtime's code have one, up to 16,384 codes with code at
// once: a frame's register that nothing has written holds what the stack held,
// which is often such a word of another code's, and code entered where a function
// goes on copies it to a slot of its own, which it has then written.
func SpillPoison(self uint64, i int) uint64 {
	return heap.TagObject + self>>12%4<<40 + uint64(heap.RefsEnd) + self%(1<<12)<<8 + uint64(i)
}

// IsSpillPoison reports whether word is SpillPoison's of any code's slot.
func IsSpillPoison(word uint64) bool {
	return word>>40-heap.TagObject>>40 < 4 && word<<24>>24 >= uint64(heap.RefsEnd)
}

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
	ref, real, liveAt, liveInSpan, wanted := c.refIntervals()
	c.wantedRef = wanted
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
// own, which a collection reads while the callee runs, a number-only
// record's among theirs; a ref record written; and a call's records each
// in a slot of its own, which its description names.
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
	if !c.sameShared(cs.shared, rg.shared) {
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
		if d.Slot != n.Slot || d.Num.N != n.Num.N || d.Num.Kind != n.Num.Kind {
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

// checkForeseen checks that native call v, whose code describes a state, is
// one the frame's layout took for such a call (recordShape): of another, the
// layout has no room for a word it writes, and its function's compile is
// refused where it writes one.
func (c *core) checkForeseen(v *ssa.Value) {
	if _, _, _, _, _, ok := c.recordShape(v); !ok {
		panic(&AllocationError{fmt.Sprintf("%v: a call that describes its state, which the frame's layout took to describe none", v)})
	}
}

// sameShared reports whether nodes a and b of the frame's CallTree, or 0 for
// none, have the same records. They are one node, or two of the same nodes: a
// call's is made anew where the call before it took others (callSharedNode).
func (c *core) sameShared(a, b uint32) bool {
	if a == b || a == 0 || b == 0 {
		return a == b
	}
	list := func(off uint32) []uint32 {
		t := c.exitTables().CallTree[off:]
		return t[:1+t[0]>>1]
	}
	return slices.Equal(list(a), list(b))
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
func (c *core) refIntervals() ([]interval, []realUse, func(a, b *ssa.Value, inclusive bool) bool, func(id, lo, hi int) bool, func(x *ssa.Value, p int, past bool) bool) {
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
				continue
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
				if v.Op == ssa.OpPropWrite && ai >= 2 && isKeepCell(a) {
					// The write keeps the slot live but reads only its
					// receiver and the word to store.
					continue
				}
				uses = append(uses, use{v: a, pos: pa, again: again})
				if a.Op == ssa.OpBoxF64 || a.Op == ssa.OpBoxBool {
					uses = append(uses, use{v: a.Args[0], pos: pa, again: again})
					if x := i32Boxed(a); x != nil {
						uses = append(uses, use{v: x, pos: pa, again: again})
					}
				}
				if v.Op == ssa.OpJoinCheck && a.Shadow != nil && !isKeepCell(a.Shadow) {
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
					if c.isLazy(phi) {
						continue // nothing reads it (deadSources)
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
	wanted := func(x *ssa.Value, p int, past bool) bool {
		b, g := at[p], gid[x.ID]
		if defBlock[x.ID] == b {
			if x.Op != ssa.OpPhi && pos[x.ID] >= p {
				return false
			}
		} else if g == 0 || liveIn[b.ID] == nil || !liveIn[b.ID].has(g-1) {
			return false
		}
		for _, s := range b.Succs {
			if g != 0 && liveIn[s.ID] != nil && liveIn[s.ID].has(g-1) && !(defBlock[x.ID] == s && x.Op == ssa.OpPhi) {
				return true
			}
		}
		return slices.ContainsFunc(usesOf[x.ID], func(q int) bool { return at[q] == b && (q > p || !past && q == p) })
	}
	return iv, real, liveAt, liveInSpan, wanted
}

// mapCheck is what checkMap goes by from one place to the next: the references'
// intervals and the keep cells' by where they begin, how many of each have been
// met, and those met that have not ended.
type mapCheck struct {
	refs, keeps       []int32 // indexes in core's ivs and keepIvs
	refsMet, keepsMet int
	refsNow, keepsNow []int32
	at                int
}

// newMapCheck lists c's intervals for a mapCheck.
func (c *core) newMapCheck() *mapCheck {
	k := &mapCheck{}
	for i := range c.ivs {
		if x := c.ivs[i].v; x != nil && (x.Type == ssa.Tagged || x.Type == ssa.Ptr && isRawHeapRef(x)) {
			k.refs = append(k.refs, int32(i))
		}
	}
	for i := range c.keepIvs {
		k.keeps = append(k.keeps, int32(i))
	}
	slices.SortStableFunc(k.refs, func(a, b int32) int { return cmp.Compare(c.ivs[a].start, c.ivs[b].start) })
	slices.SortStableFunc(k.keeps, func(a, b int32) int { return cmp.Compare(c.keepIvs[a].start, c.keepIvs[b].start) })
	return k
}

// to has refsNow and keepsNow be the intervals that begin at p or before and end
// at p or later, p no place before the last.
func (k *mapCheck) to(c *core, p int) {
	if p < k.at {
		panic(fmt.Sprintf("mir: the map of place %d is checked after that of %d", p, k.at))
	}
	k.at = p
	for ; k.refsMet < len(k.refs) && int(c.ivs[k.refs[k.refsMet]].start) <= p; k.refsMet++ {
		k.refsNow = append(k.refsNow, k.refs[k.refsMet])
	}
	for ; k.keepsMet < len(k.keeps) && int(c.keepIvs[k.keeps[k.keepsMet]].start) <= p; k.keepsMet++ {
		k.keepsNow = append(k.keepsNow, k.keeps[k.keepsMet])
	}
	k.refsNow = slices.DeleteFunc(k.refsNow, func(i int32) bool { return int(c.ivs[i].end) < p })
	k.keepsNow = slices.DeleteFunc(k.keepsNow, func(i int32) bool { return int(c.keepIvs[i].end) < p })
}

// mapLooks is about how many looks at a value the checks of one compile's maps
// may take.
const mapLooks = 4 << 20

// checksMap reports whether the map made now is checked: each, but in a
// function whose calls times values are more than mapLooks. There one in so many
// is, for checkMap looks at every value: of the 8,000 guards of
// TestJITCompileLinear, whose maps take the compile itself no time, the checks
// took most of its two minutes. What they alone find, a live value that a map
// leaves out, shows in the smaller functions of the same shapes; a slot named
// that nothing has written checkWays finds in a function of any size.
func (c *core) checksMap() bool {
	n := c.mapsMade
	c.mapsMade++
	return n%(1+len(c.cs.maps.walk.asks)*len(c.ivs)/mapLooks) == 0
}

// checkMap checks m, the map of what is live at place p, against one made by a
// look at every reference and keep cell whose interval p is in, and notes what
// it names, for checkMaps. The places come in their order (mapCheck): a look at
// every interval there is, for each map, took a function of 20,000 statements 50
// seconds to compile.
func (c *core) checkMap(m *abi.SafepointBuilder, p int, atBlock, across bool) {
	cur := c.blockAtPos(p)
	var note *mapNote
	if c.opts.PoisonSpills {
		note = c.noteMap(cur, p)
	}
	maxStart, minEnd := int32(p-1), int32(p)
	if across {
		minEnd = int32(p + 1)
	} else if atBlock {
		maxStart = int32(p)
	}
	var want abi.SafepointBuilder
	w := &c.cs.maps.walk
	if w.check == nil {
		w.check = c.newMapCheck()
	}
	w.check.to(c, p)
	for _, i := range w.check.refsNow {
		iv := &c.ivs[i]
		x := iv.v
		if int32(iv.start) > maxStart || int32(iv.end) < minEnd {
			continue
		}
		at, by, ok := c.refAt(x)
		if !ok || !c.wantedAt(x, cur, p, across) {
			continue
		}
		switch raw := by == refRaw; {
		case at >= slotsAt && raw:
			want.SetRawSpill(int(at - slotsAt))
		case at >= slotsAt:
			want.SetSpillLive(int(at - slotsAt))
		default:
			want.RegMask |= 1 << at
			if raw {
				want.RawRefMask |= 1 << at
			}
		}
		if note != nil {
			note.ids = append(note.ids, int32(x.ID))
			if at < slotsAt {
				note.inReg = append(note.inReg, int32(x.ID))
			}
		}
	}
	if c.wantedRef != nil {
		c.checkSafepoint(&want, p, across)
	}
	for _, i := range w.check.keepsNow {
		if ki := &c.keepIvs[i]; ki.start < int32(p) && ki.end >= int32(p) {
			want.SetSpillLive(c.spills + int(ki.spill))
		}
	}
	m.Trim()
	want.Trim()
	if m.RegMask != want.RegMask || m.RawRefMask != want.RawRefMask || m.SpillMask != want.SpillMask || m.RawSpillMask != want.RawSpillMask ||
		!slices.Equal(m.SpillWords, want.SpillWords) || !slices.Equal(m.RawSpillWords, want.RawSpillWords) {
		panic(&AllocationError{fmt.Sprintf("the map of what is live at %d (at the block %v, past it %v) of %v is %+v, want %+v", p, atBlock, across, cur, *m, want)})
	}
}

// checkSafepoint checks m, the map made of place p, against one made value by
// value from the reference's liveness (refIntervals): each reference in a
// location that is read at p or later (past it where past is set) is named,
// so that it lives, and nothing else is, whose location another value may
// have.
func (c *core) checkSafepoint(m *abi.SafepointBuilder, p int, past bool) {
	var want abi.SafepointMap
	var wantBuilder abi.SafepointBuilder
	for id := range c.ivs {
		x := c.ivs[id].v
		if x == nil || x.ID >= len(c.locs) || !c.hasLoc[x.ID] || c.isLazy(x) || x.Type != ssa.Tagged && (x.Type != ssa.Ptr || !isRawHeapRef(x)) || !c.wantedRef(x, p, past) {
			continue
		}
		l, raw := c.locs[x.ID], x.Type != ssa.Tagged
		switch {
		case l.spill >= 0:
			if raw {
				wantBuilder.SetRawSpill(l.spill)
			} else {
				wantBuilder.SetSpillLive(l.spill)
			}
		case l.reg >= 0 && l.reg < 32:
			wantBuilder.RegMask |= 1 << l.reg
			if raw {
				wantBuilder.RawRefMask |= 1 << l.reg
			}
		}
	}
	wantBuilder.Trim()
	want = abi.SafepointMap{
		RegMask:      wantBuilder.RegMask,
		RawRefMask:   wantBuilder.RawRefMask,
		SpillMask:    wantBuilder.SpillMask,
		RawSpillMask: wantBuilder.RawSpillMask,
	}
	if len(wantBuilder.SpillWords) > 0 || len(wantBuilder.RawSpillWords) > 0 {
		packed := make([]uint64, 1+len(wantBuilder.SpillWords)+len(wantBuilder.RawSpillWords))
		packed[0] = uint64(len(wantBuilder.SpillWords)) | uint64(len(wantBuilder.RawSpillWords))<<32
		copy(packed[1:], wantBuilder.SpillWords)
		copy(packed[1+len(wantBuilder.SpillWords):], wantBuilder.RawSpillWords)
		want.Extra = &packed[0]
	}
	if m.Trim(); !m.SameMap(&want) {
		panic(&AllocationError{fmt.Sprintf("the map of what is live at %d of %v is %+v, want %+v", p, c.blockAtPos(p), *m, want)})
	}
}

// checks reports whether the compile is one of the tests', or of a run that is
// to find a miscompile where it is made.
func (c *core) checks() bool { return c.opts.CheckAllocations || c.opts.PoisonSpills }

// checkPlaced panics, in a compile that checks, if a call of Go is laid at no
// place (safePos): past the blocks only a cold path has one, its own (runCold,
// addColdFunc). Without the checks finishCalls refuses the compile, the call
// having no map.
func (c *core) checkPlaced() {
	if c.safePos < 0 && c.checks() {
		panic(&AllocationError{"a call of Go is laid at no place of the function's"})
	}
}

// checkUnmapped panics, in a compile that checks, if op, an operation that Go is
// called for with no map of what is live (callGo), is another than those that run
// nothing which collects: they fill a pool and make an object of two values, and
// an allocation does not collect.
func (c *core) checkUnmapped(op uint64) {
	if o := ssa.GoOp(op & 0xff); o != ssa.GoRefill && o != ssa.GoIterResult && c.checks() {
		panic(&AllocationError{fmt.Sprintf("a call of Go, operation %d, is laid with no map, and may collect", o)})
	}
}

// checkRecordsLive panics unless the map of native call st names every spill
// slot and keep cell that one of its records is read from: a collection while
// the callee runs clears the others, and Go would make the caller's frame of
// undefined.
func (c *core) checkRecordsLive(st *abi.CallState) {
	check := func(rec *abi.CallRecord) {
		slot := int(rec.Num.N)
		switch rec.Num.Kind {
		case abi.ExitSpill, abi.ExitObjectSpill:
		case abi.ExitKeepWord:
			slot -= c.spillBase()
		default:
			return
		}
		if !st.Safepoint.SpillLive(slot) {
			panic(&AllocationError{fmt.Sprintf("the call at PC %d has register %d in slot %d, which its map does not name: %+v", st.PC, rec.Slot, slot, st.Safepoint)})
		}
	}
	for i := range st.Records {
		check(&st.Records[i])
	}
	if st.Shared != 0 {
		st.Frame.EachCall(st.Shared, check)
	}
}

// realUse is what refIntervals finds of a value's uses but frame states':
// the last's position, and whether the value may not be split (far).
type realUse struct {
	end int
	far bool
}

// mapNote is what one map names (abi.SafepointMap): the values, by ID, at
// place p of block b, and those of them it names in their registers alone.
type mapNote struct {
	b          *ssa.Block
	p          int
	ids, inReg []int32
}

// noteMap starts the note of the map of place p of block b.
func (c *core) noteMap(b *ssa.Block, p int) *mapNote {
	c.mapNotes = append(c.mapNotes, mapNote{b: b, p: p})
	return &c.mapNotes[len(c.mapNotes)-1]
}

// noteSaves turns the last note into that of the map of call v at place p,
// which names no register, but the slots that the call saves them to.
func (c *core) noteSaves(v *ssa.Value, p int) {
	if len(c.mapNotes) == 0 || c.mapNotes[len(c.mapNotes)-1].p != p {
		return
	}
	n := &c.mapNotes[len(c.mapNotes)-1]
	n.ids = slices.DeleteFunc(n.ids, func(id int32) bool { return slices.Contains(n.inReg, id) })
	for _, sv := range c.savesOf(v) {
		// One saved to the frame's own slot (saved.frame) is visited there.
		if sv.frame == 0 && (sv.slot < 0 || sv.float || sv.wide || !sv.rawRef && !sv.tagged) || sv.id < 0 || sv.id >= len(c.ivs) {
			continue
		}
		if x := c.ivs[sv.id].v; x != nil && (x.Type == ssa.Tagged || isRawHeapRef(x)) && x.Block != nil && v.Block != nil && c.wantedAt(x, v.Block, p, false) {
			n.ids = append(n.ids, int32(sv.id))
		}
	}
}

// mapSteps bounds the blocks that checkMaps looks at for one compile, which
// are the values' times the blocks'.
const mapSteps = 1 << 20

// slotWrite is where the code writes spill slots [slot, end) for value id: at
// place p of a block.
type slotWrite struct {
	p, slot, end int
	id           int32
}

// slotWrites are the writes of spill slots in b: a value's to its own, and a
// call's of the registers it saves.
func (c *core) slotWrites(b *ssa.Block) []slotWrite {
	var ws []slotWrite
	for _, v := range b.Values {
		if v.ID >= len(c.locs) || c.vpos[v.ID] < 0 {
			continue
		}
		n := 1
		if isWideInt(v) {
			n = 2
		}
		if l := c.locs[v.ID]; c.hasLoc[v.ID] && l.spill >= 0 && !c.isLazy(v) {
			w := slotWrite{p: c.vpos[v.ID], slot: l.spill, end: l.spill + n, id: int32(v.ID)}
			if v.Op == ssa.OpPhi {
				w.p = c.bstart[b.ID] - 1
			}
			ws = append(ws, w)
		}
		for _, sv := range c.savesOf(v) {
			if sv.frame != 0 || sv.slot < 0 {
				continue
			}
			w := slotWrite{p: c.vpos[v.ID], slot: sv.slot, end: sv.slot + 1, id: int32(sv.id)}
			if sv.wide {
				w.end++
			}
			ws = append(ws, w)
		}
	}
	return ws
}

// checkQuiet panics where a value said to be quiet makes a native call, or a
// call of Go that may do more than compute something: each call's map names the
// place of the value that makes it.
func (c *core) checkQuiet() {
	w := &c.cs.maps.walk
	if len(w.asks) == 0 {
		return
	}
	at := make(map[int32]*ssa.Value)
	for _, b := range c.f.Blocks {
		for _, v := range b.Values {
			if v.ID < len(c.vpos) && c.vpos[v.ID] >= 0 && quiet(v) {
				at[int32(c.vpos[v.ID])] = v
			}
		}
	}
	ops := make(map[**abi.SafepointMap]uint64, len(c.goCalls))
	for _, st := range c.goCalls {
		ops[&st.Safepoint] = st.Op
	}
	for i := range w.asks {
		a := &w.asks[i]
		if a.tick != 3*a.p && a.tick != 3*a.p+2 {
			continue // a block's start
		}
		v := at[a.p]
		if v == nil {
			continue
		}
		if op, ok := ops[a.to]; !ok || !ssa.GoOp(op&0xff).KeepsAll() {
			panic(&AllocationError{Msg: fmt.Sprintf("v%d (%v), which is to leave everything as it was, makes a call, of Go %v, %#x", v.ID, v.Op, ok, op)})
		}
	}
}

// checkMaps checks that each value a map names has been made, and named by
// every map since, and that nothing has been written to its spill slot since,
// whichever way the code came to the map's place: another has in its slot
// what was there before, or another value of the slot's, or an object that a
// collection has let go of in between. It goes back from each map over the
// blocks as far as the maps before it, whose own turns see to the rest, which
// finds the values' places by other means than the maps did (wantedAt), and
// panics with what it finds.
func (c *core) checkMaps() {
	if len(c.mapNotes) == 0 {
		return
	}
	at := make(map[*ssa.Block][]mapNote)
	for _, n := range c.mapNotes {
		slices.Sort(n.ids)
		if n.b != nil {
			at[n.b] = append(at[n.b], n)
		}
	}
	for _, ns := range at {
		slices.SortStableFunc(ns, func(a, b mapNote) int { return a.p - b.p })
	}
	writes := make(map[*ssa.Block][]slotWrite)
	steps := 0
	type way struct {
		id int32
		b  *ssa.Block
	}
	seen := make(map[way]bool)
	for _, from := range c.mapNotes {
		if from.b == nil {
			continue
		}
		for _, id := range from.ids {
			x := c.ivs[id].v
			fail := func(what string, b *ssa.Block, p int) {
				panic(&AllocationError{Msg: fmt.Sprintf("the map at %d of b%d names v%d (%v, made at %d of b%d), %s at %d of b%d",
					from.p, from.b.ID, id, x.Op, c.vpos[id], x.Block.ID, what, p, b.ID)})
			}
			// back looks at b from place p back, or whole, and reports
			// whether its predecessors are to be looked at.
			back := func(b *ssa.Block, p int) bool {
				made := -1
				if b == x.Block {
					if x.Op != ssa.OpPhi {
						made = c.vpos[id]
					}
					if made >= p {
						// Not made yet.
						made = -1
					} else if x.Op == ssa.OpPhi {
						made = 0
					}
				}
				// The map before p, if it is one of the value's life, and
				// the first place whose writes that one's turn does not
				// see: its own, where its call saves registers.
				first := made + 1
				ns := at[b]
				k, _ := slices.BinarySearchFunc(ns, p, func(n mapNote, p int) int { return cmp.Compare(n.p, p) })
				before := k > 0 && (made <= 0 || ns[k-1].p > made)
				if before {
					first = ns[k-1].p
				}
				if l := c.locs[id]; l.spill >= 0 {
					ws, ok := writes[b]
					if !ok {
						ws = c.slotWrites(b)
						slices.SortStableFunc(ws, func(a, b slotWrite) int { return cmp.Compare(a.p, b.p) })
						writes[b] = ws
					}
					i, _ := slices.BinarySearchFunc(ws, first, func(w slotWrite, p int) int { return cmp.Compare(w.p, p) })
					for ; i < len(ws) && ws[i].p < p; i++ {
						steps++
						if w := ws[i]; w.id != id && w.slot <= l.spill && l.spill < w.end {
							fail(fmt.Sprintf("in spill slot %d, which v%d is written to", l.spill, w.id), b, w.p)
						}
					}
				}
				if before {
					if _, ok := slices.BinarySearch(ns[k-1].ids, id); !ok {
						fail("which no map keeps", b, first)
					}
				}
				if made >= 0 || before {
					return false
				}
				if len(b.Preds) == 0 {
					fail("which is not made on the way from", b, c.bstart[b.ID])
				}
				return true
			}
			var todo []*ssa.Block
			if back(from.b, from.p) {
				todo = append(todo, from.b.Preds...)
			}
			for len(todo) > 0 {
				b := todo[len(todo)-1]
				todo = todo[:len(todo)-1]
				if seen[way{id, b}] {
					continue
				}
				seen[way{id, b}] = true
				if steps++; steps > mapSteps {
					return
				}
				if back(b, math.MaxInt) {
					todo = append(todo, b.Preds...)
				}
			}
		}
	}
}

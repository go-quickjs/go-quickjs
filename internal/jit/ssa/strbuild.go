package ssa

import "slices"

// A loop's string builder.
//
// A loop that builds a string, s += x at each iteration, makes a string at
// each: the last iteration's is dead once the next has its own, and for
// PDF.js's fonts, built a character at a time, those were most of what
// the collector saw. Where the string is used in the loop only by its own
// additions, nothing but those additions sees any string but the last, and
// each may grow the last in place: the addition of Go it is (GoAdd) becomes
// an append (GoAppend), which makes the string once per entry into the loop
// and appends to it after, its tail in a buffer of its own. A string so
// built is mutable only while nothing else can see it, and is frozen
// (OpFreeze) wherever the loop's code uses it outside the loop, and by Go
// wherever native code leaves for Go: after that, an append makes another,
// of the frozen one and the rest.
//
// The values the loop builds the string in are a web: the phi at the
// loop's header, the additions' results, and the phis of the loop that
// merge them, as an addition made on one branch makes. In the loop each is
// used only by another of them, as the left operand of an addition, or as
// an operand of a phi of the loop; frame states may name any of them,
// where an exit leaves to Go, which freezes the string. Outside the loop,
// each use is preceded by a freeze of what it uses, a phi's at the end of
// the edge's block or at the start of its own. An addition whose right
// operand is in the web too, s += s, is no append.
//
// The phis of a web carry one string under several names, and one that a
// name keeps past an append -- if (c) t = s; s += x, whose t is the string
// from before -- would grow under it: such a phi is taken out of the web
// (appendsLast says which), and what it takes from the web is frozen where
// it takes it, so that the next append makes a string of its own and the
// loop builds on in that. A web with a value so kept that is no phi, or is
// the header's the web is of, is no builder's.

// sbUse is a value's use in stringBuilders: as operand arg of v, or as
// the control of block where block is set. Their table is the scratch's
// (scratch's sbUses), cleared at the pass's end.
type sbUse struct {
	v     *Value
	block *Block
	arg   int
}

// stringBuilders finds the webs of f's loops' string builders, makes their
// additions appends, and freezes them where they leave their loop.
func stringBuilders(f *Func) {
	// A web is a loop's, and its first append is of a phi: the header's,
	// or one merging it.
	hasLoop := false
	adds := 0
	for _, b := range f.Blocks {
		if b.LoopHeader {
			hasLoop = true
		}
		for _, v := range b.Values {
			if isGoAdd(v) && v.Args[0].Op == OpPhi {
				adds++
			}
		}
	}
	if !hasLoop || adds == 0 {
		return
	}
	// Each value's uses, by values, with the operand's index, and by
	// blocks' controls: uses[first[id]:first[id+1]].
	first := f.int32List(f.nextID + 1)
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			for _, a := range v.Args {
				first[a.ID+1]++
			}
		}
		if b.Control != nil {
			first[b.Control.ID+1]++
		}
	}
	for i := 1; i < len(first); i++ {
		first[i] += first[i-1]
	}
	sc := f.scr()
	nUses := int(first[f.nextID])
	if cap(sc.sbUses) < nUses {
		sc.sbUses = make([]sbUse, nUses)
	}
	uses := sc.sbUses[:nUses]
	defer func() {
		clear(uses)
		sc.sbUses = uses[:0]
	}()
	next := f.int32List(f.nextID)
	copy(next, first)
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			for i, a := range v.Args {
				uses[next[a.ID]] = sbUse{v: v, arg: i}
				next[a.ID]++
			}
		}
		if b.Control != nil {
			uses[next[b.Control.ID]] = sbUse{block: b}
			next[b.Control.ID]++
		}
	}
	usesOf := func(v *Value) []sbUse { return uses[first[v.ID]:first[v.ID+1]] }
	// The result of an addition: the kept value of its keep cell.
	result := func(call *Value) *Value {
		for _, u := range usesOf(call) {
			if u.v != nil && u.v.Op == OpKept && u.v.Args[1] == call {
				return u.v
			}
		}
		return nil
	}
	maxBlock := 0
	for _, b := range f.Blocks {
		maxBlock = max(maxBlock, b.ID)
	}
	index := f.ints(maxBlock + 1)
	for i, b := range f.Blocks {
		index[b.ID] = i
	}
	// covered marks the webs found, which an inner loop's are part of;
	// out the phis taken out of the web being grown, outs, as they keep a
	// string past an append; inWeb that web, members its values.
	covered := f.bools(f.nextID)
	out := f.bools(f.nextID)
	inWeb := f.bools(f.nextID)
	inLoop := f.bools(len(f.Blocks))
	var members, work, appends, starts, outs []*Value
	type outside struct {
		v    *Value
		user sbUse
	}
	var leaves []outside
	var ctx builderCheck
	for _, h := range f.Blocks {
		if !h.LoopHeader {
			continue
		}
		loopDone := false
		for _, phi := range h.Values {
			if phi.Op != OpPhi || phi.Type != Tagged || covered[phi.ID] {
				continue
			}
			if !loopDone {
				clear(inLoop)
				loopBlocks(h, inLoop, index)
				loopDone = true
			}
			// The web, grown again without the phis found to keep a string
			// past an append, until there is none.
			builds := false
			for _, v := range outs {
				out[v.ID] = false
			}
			outs = outs[:0]
			for again := true; again && !builds; {
				again = false
				for _, m := range members {
					inWeb[m.ID] = false
				}
				members, work, appends, leaves = append(members[:0], phi), append(work[:0], phi), appends[:0], leaves[:0]
				inWeb[phi.ID] = true
				join := func(v *Value) {
					if !inWeb[v.ID] {
						inWeb[v.ID] = true
						members = append(members, v)
						work = append(work, v)
					}
				}
				ok := true
				for len(work) > 0 && ok {
					m := work[len(work)-1]
					work = work[:len(work)-1]
					for _, u := range usesOf(m) {
						block := u.block
						if u.v != nil {
							block = u.v.Block
						}
						if !inLoop[index[block.ID]] {
							leaves = append(leaves, outside{m, u})
							continue
						}
						switch {
						case u.v == nil:
							// A branch on it in the loop.
							ok = false
						case u.v.Op == OpPhi && (out[u.v.ID] || covered[u.v.ID]):
							// Kept past an append, or another web's: a string
							// of its own.
							leaves = append(leaves, outside{m, u})
						case u.v.Op == OpPhi:
							join(u.v)
						case isGoAdd(u.v) && u.arg == 0:
							r := result(u.v)
							if r == nil {
								ok = false
								break
							}
							appends = append(appends, u.v)
							join(r)
						case u.v.Op == OpCallCell && isGoAdd(u.v.Args[0]):
							// The keep cell of an addition of it, which its result
							// is kept in.
						default:
							ok = false
						}
					}
				}
				if !ok || len(appends) == 0 {
					break
				}
				for _, a := range appends {
					if inWeb[a.Args[1].ID] {
						ok = false
					}
				}
				// The additions before the loop whose results the header's phi
				// takes as the string the loop starts from -- a peeled first
				// turn's s + x -- each used in the loop by that phi alone: the
				// web's first appends (starts), which make the builder the loop
				// grows, of a left operand no web's, which they leave as it was.
				// Left additions, each made a string the loop's first append
				// copied into a builder of its own: a call of Go and a string
				// more at every entry into the loop.
				starts = starts[:0]
				for k, a := range phi.Args {
					if !ok || k < len(h.Backedge) && h.Backedge[k] || a.Op != OpKept || len(a.Args) != 2 || inWeb[a.ID] {
						continue
					}
					call := a.Args[1]
					if !isGoAdd(call) || inLoop[index[call.Block.ID]] || inWeb[call.Args[0].ID] || inWeb[call.Args[1].ID] || result(call) != a {
						continue
					}
					alone := true
					for _, u := range usesOf(a) {
						block := u.block
						if u.v != nil {
							block = u.v.Block
						}
						if inLoop[index[block.ID]] && u.v != phi {
							alone = false
						}
					}
					if alone {
						starts = append(starts, a)
						inWeb[a.ID] = true
						members = append(members, a)
					}
				}
				if !ok {
					break
				}
				past := ctx.appendsLast(f, inWeb, inLoop, members, index)
				if len(past) == 0 {
					builds = true
					break
				}
				for _, v := range past {
					if v.Op == OpPhi && v != phi {
						out[v.ID] = true
						outs = append(outs, v)
						again = true
					}
				}
			}
			if !builds {
				continue
			}
			for _, a := range starts {
				appends = append(appends, a.Args[1])
			}
			for _, v := range members {
				covered[v.ID] = true
			}
			for _, a := range appends {
				// The call's cache may be another value's too.
				site := *a.Calls()[0]
				// The appended operand's string where it is a number
				// (CallSite's Numbers), as Go appends it: none of a
				// string's constant.
				site.Go, site.Numbers = GoAppend, 0
				if _, ok := stringConst(a.Args[1]); len(a.Args) == 2 && !ok {
					site.Numbers = 1 << 1
				}
				ic := *a.IC
				ic.Calls = []*CallSite{&site}
				a.IC = &ic
			}
			var frozen [][2]int
			for _, l := range leaves {
				switch {
				case l.user.v != nil && l.user.v.Op == OpPhi:
					// A phi outside the loop merging it: it frozen in the
					// edge's block, where that is outside the loop too -- the
					// preheader of a loop after it, which may build on it --
					// or else the phi's result, past the phis of its block.
					// A phi of the loop's, taken out of the web, or another
					// web's, takes it frozen on its edge alone, where the
					// edge's block has no other.
					if p := l.user.v.Block.Preds[l.user.arg]; !inLoop[index[p.ID]] || inLoop[index[l.user.v.Block.ID]] && len(p.Succs) == 1 {
						frozen = freezeIn(f, p, l.v, frozen)
					} else {
						frozen = freezeAfterPhis(f, l.user.v.Block, l.user.v, frozen)
					}
				case l.user.v != nil:
					frozen = freezeIn(f, l.user.v.Block, l.v, frozen)
				default:
					frozen = freezeIn(f, l.user.block, l.v, frozen)
				}
			}
			for _, a := range starts {
				// A start's uses but the header's phi, frozen there: a phi's
				// past the phis of its block, its edge's block going on into
				// the loop too -- the peeled iteration's, which an empty loop
				// leaves for the code after it -- where a freeze would
				// freeze the start before the loop at every entry.
				for _, u := range usesOf(a) {
					switch {
					case u.v == phi || u.v != nil && u.v.Op == OpCallCell:
					case u.v != nil && u.v.Op == OpPhi:
						frozen = freezeAfterPhis(f, u.v.Block, u.v, frozen)
					case u.v != nil:
						frozen = freezeIn(f, u.v.Block, a, frozen)
					default:
						frozen = freezeIn(f, u.block, a, frozen)
					}
				}
			}
		}
	}
}

// builderCheck is appendsLast's, its slices kept from one web to the next.
type builderCheck struct {
	places []place
	// last is, by a web value's ID, the index in places of the one found
	// last, plus one, or 0; def the value's index in its block.
	last, def []int32
	// appends are the indices, in their blocks, of the web's appends, by
	// block: those of the block at i in f.Blocks are
	// appends[from[i]:from[i+1]].
	appends, from []int32
	// seen is, by a block's place in f.Blocks, the ID plus one of the last
	// web value found live at the block's end.
	seen []int32
	work []*Block
	// past are appendsLast's answer.
	past []*Value
}

// place is where a value of a web is used: in block, at a value's index
// there, -1 at its start, or len(Values) at its end -- its control's, and a
// phi's of a successor on the edge from it. next is the same value's place
// before, in builderCheck's places, plus one, or 0.
type place struct {
	block   *Block
	i, next int32
}

// appendsLast is the values of the web used after an append of another,
// or of themselves: an append grows the string in place, the same one its
// result is, so no use of what may be that string may follow it -- by a
// value, a control, a phi on an edge after it, a frame state an exit makes
// the frame of, a shadow -- but of the append's result and what is made
// after it. Its left operand is one, and so may any other value of the web
// be, whose phis carry one string under several names: if (c) t = s; s += x,
// whose t is the string before the append, as t = s + x; if (c) break;
// s = t, whose break uses the s before t. Asked of the left operand alone,
// the first had made t the string with every append after it. The right
// operands are in no web, so where there is none an append in place is the
// same as a new string. The answer is the check's until its next.
func (c *builderCheck) appendsLast(f *Func, inWeb, inLoop []bool, members []*Value, index []int) []*Value {
	c.past = c.past[:0]
	c.places, c.appends, c.from = c.places[:0], c.appends[:0], c.from[:0]
	if n := f.nextID; len(c.last) < n {
		c.last, c.def = make([]int32, n), make([]int32, n)
	}
	for _, v := range members {
		c.last[v.ID] = 0
	}
	add := func(b *Block, v *Value, i int) {
		if !inWeb[v.ID] {
			return
		}
		at := c.last[v.ID]
		if at != 0 && c.places[at-1].block == b {
			// The last use in a block says what those before it would.
			c.places[at-1].i = max(c.places[at-1].i, int32(i))
			return
		}
		c.places = append(c.places, place{b, int32(i), at})
		c.last[v.ID] = int32(len(c.places))
	}
	state := func(b *Block, s *FrameState, i int) {
		if s != nil {
			for _, x := range s.All() {
				add(b, x, i)
			}
		}
	}
	for at, b := range f.Blocks {
		c.from = append(c.from, int32(len(c.appends)))
		state(b, b.State, -1)
		state(b, b.Header, -1)
		for i, v := range b.Values {
			if v.ID < len(inWeb) && inWeb[v.ID] {
				// Not a freeze another web's strings were given since.
				c.def[v.ID] = int32(i)
			}
			if v.Op == OpPhi {
				for k, x := range v.Args {
					add(b.Preds[k], x, len(b.Preds[k].Values))
				}
			} else {
				for _, x := range v.Args {
					add(b, x, i)
				}
				if inLoop[at] && isGoAdd(v) && inWeb[v.Args[0].ID] {
					c.appends = append(c.appends, int32(i))
				}
			}
			if v.Shadow != nil {
				add(b, v.Shadow, i)
			}
			state(b, v.State, i)
		}
		if b.Control != nil {
			add(b, b.Control, len(b.Values))
		}
	}
	c.from = append(c.from, int32(len(c.appends)))
	if len(c.seen) < len(f.Blocks) {
		c.seen = make([]int32, len(f.Blocks))
	}
	clear(c.seen)
	// between reports whether b has an append past v's definition, if that
	// is in b, and before index i.
	between := func(v *Value, b *Block, i int32) bool {
		k := index[b.ID]
		in := c.appends[c.from[k]:c.from[k+1]]
		// The last before i.
		n, _ := slices.BinarySearch(in, i)
		return n != 0 && (v.Block != b || in[n-1] > c.def[v.ID])
	}
	// keeps reports whether an append lies on the way back from one of v's
	// uses to its definition.
	keeps := func(v *Value) bool {
		for at := c.last[v.ID]; at != 0; at = c.places[at-1].next {
			p := c.places[at-1]
			if between(v, p.block, p.i) {
				return true
			}
			if p.block == v.Block {
				continue
			}
			c.work = append(c.work[:0], p.block)
			for len(c.work) > 0 {
				b := c.work[len(c.work)-1]
				c.work = c.work[:len(c.work)-1]
				for _, q := range b.Preds {
					if k := index[q.ID]; c.seen[k] != int32(v.ID+1) {
						c.seen[k] = int32(v.ID + 1)
						if between(v, q, int32(len(q.Values))) {
							return true
						}
						if q != v.Block {
							c.work = append(c.work, q)
						}
					}
				}
			}
		}
		return false
	}
	for _, v := range members {
		if keeps(v) {
			c.past = append(c.past, v)
		}
	}
	return c.past
}

// isGoAdd reports whether v is an addition Go makes (GoAdd), of two
// operands.
func isGoAdd(v *Value) bool {
	if v.Op != OpCall || len(v.Args) != 2 {
		return false
	}
	calls := v.Calls()
	return len(calls) == 1 && calls[0].Go == GoAdd && !calls[0].Prefix
}

// loopBlocks marks in inLoop, by the blocks' places in f.Blocks (index, by
// ID), the blocks of h's loop: h, and every block that reaches one of its
// back edges without passing through h.
func loopBlocks(h *Block, inLoop []bool, index []int) {
	inLoop[index[h.ID]] = true
	var work []*Block
	for i, p := range h.Preds {
		if i < len(h.Backedge) && h.Backedge[i] && !inLoop[index[p.ID]] {
			inLoop[index[p.ID]] = true
			work = append(work, p)
		}
	}
	for len(work) > 0 {
		b := work[len(work)-1]
		work = work[:len(work)-1]
		for _, p := range b.Preds {
			if !inLoop[index[p.ID]] {
				inLoop[index[p.ID]] = true
				work = append(work, p)
			}
		}
	}
}

// freezeIn freezes v in b, once, before the first of b's values that uses
// it -- a phi's use is its predecessor's -- or at its end, before its
// control is used; frozen lists the blocks and values frozen so far.
func freezeIn(f *Func, b *Block, v *Value, frozen [][2]int) [][2]int {
	key := [2]int{b.ID, v.ID}
	for _, k := range frozen {
		if k == key {
			return frozen
		}
	}
	fz := f.newValue(b, OpFreeze, None, v)
	vals := b.Values[:len(b.Values)-1]
	for i, x := range vals {
		if x.Op == OpPhi {
			continue
		}
		for _, a := range x.Args {
			if a == v {
				copy(b.Values[i+1:], vals[i:])
				b.Values[i] = fz
				return append(frozen, key)
			}
		}
	}
	return append(frozen, key)
}

// freezeAfterPhis freezes v, a phi of b, past b's phis.
func freezeAfterPhis(f *Func, b *Block, v *Value, frozen [][2]int) [][2]int {
	key := [2]int{b.ID, v.ID}
	for _, k := range frozen {
		if k == key {
			return frozen
		}
	}
	fz := f.newValue(b, OpFreeze, None, v)
	vals := b.Values[:len(b.Values)-1]
	i := 0
	for i < len(vals) && vals[i].Op == OpPhi {
		i++
	}
	copy(b.Values[i+1:], vals[i:])
	b.Values[i] = fz
	return append(frozen, key)
}

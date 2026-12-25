package ssa

import (
	"cmp"
	"slices"
	"sort"
)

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
	var work []*Value
	for _, b := range f.Blocks {
		if b.LoopHeader {
			hasLoop = true
		}
		for _, v := range b.Values {
			if isGoAdd(v) && v.Args[0].Op == OpPhi {
				work = append(work, v.Args[0])
			}
		}
	}
	if !hasLoop || len(work) == 0 {
		return
	}
	// added marks the phis an addition is made of, itself or through other
	// phis and additions: no other's web has an append.
	added := f.bools(f.nextID)
	for len(work) > 0 {
		v := work[len(work)-1]
		work = work[:len(work)-1]
		if added[v.ID] {
			continue
		}
		f.BuilderSteps++
		added[v.ID] = true
		for _, a := range v.Args {
			switch {
			case a.Op == OpPhi && !added[a.ID]:
				work = append(work, a)
			case a.Op == OpKept && len(a.Args) == 2 && isGoAdd(a.Args[1]):
				if x := a.Args[1].Args[0]; x.Op == OpPhi && !added[x.ID] {
					work = append(work, x)
				}
			}
		}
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
	var members, appends, starts, outs []*Value
	type outside struct {
		v    *Value
		user sbUse
	}
	var leaves []outside
	ctx := builderCheck{f: f, index: index}
	fz := freezes{f: f, index: index, uses: usesOf}
	for _, h := range f.Blocks {
		if !h.LoopHeader {
			continue
		}
		loopDone := false
		for _, phi := range h.Values {
			if phi.Op != OpPhi || phi.Type != Tagged || covered[phi.ID] || !added[phi.ID] {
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
						f.BuilderSteps++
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
				past := ctx.appendsLast(members, appends)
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
			fz.web++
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
						fz.in(p, l.v)
					} else {
						fz.afterPhis(l.user.v.Block, l.user.v)
					}
				case l.user.v != nil:
					fz.in(l.user.v.Block, l.v)
				default:
					fz.in(l.user.block, l.v)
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
						fz.afterPhis(u.v.Block, u.v)
					case u.v != nil:
						fz.in(u.v.Block, a)
					default:
						fz.in(u.block, a)
					}
				}
			}
		}
	}
	if len(fz.list) > 0 {
		fz.insert(ctx.def)
	}
}

// builderCheck is appendsLast's: where every value that may be in a web is
// used, found once for all the webs of the function, at the first that asks.
// Found for each web, by a walk over the function and every slot of its
// states, those of a loop that builds many strings had cost the webs, by the
// states, by the strings each names: 200 strings took 13 million steps,
// twenty times what the rest of Optimize did (Func's BuilderSteps).
type builderCheck struct {
	f *Func
	// index is, by block ID, the block's place in f.Blocks.
	index  []int
	places []place
	// last is, by a value's ID, the index in places of the one found last,
	// plus one, or 0; def the value's index in its block.
	last, def []int32
	// nodes is, by the ID of a node of the states' slots, the place in
	// f.Blocks, plus one, of the block it was last met in, or noPlaces.
	nodes []int32
	// appends are the web's appends, by the place of their block and their
	// index in it (appendAt), in order.
	appends []int
	// seen is, by a block's place in f.Blocks, the walk that last came to
	// it (walk, one for each value asked of).
	seen []int32
	walk int32
	work []*Block
	// past are appendsLast's answer.
	past []*Value
}

// noPlaces is builderCheck's nodes of a node with no value that may be in
// a web.
const noPlaces = -1

// place is where a value of a web is used: in block, at a value's index
// there, -1 at its start, or len(Values) at its end -- its control's, its
// exit's state's, and a phi's of a successor on the edge from it. next is
// the same value's place before, in builderCheck's places, plus one, or 0.
type place struct {
	block   *Block
	i, next int32
}

// appendAt is where the value at index i of the block at place at in
// f.Blocks is, as one number in their order. i may be -1.
func appendAt(at int, i int32) int { return at*(1<<31-1) + int(i) }

// findPlaces finds the places of every phi and kept value: in each block
// the last that uses it, as it says what those before it would. A block is
// read from its end back, so that is the first met, and a node of the
// states' slots met again in the block has nothing more to say.
func (c *builderCheck) findPlaces() {
	f := c.f
	c.last, c.def = f.int32List(f.nextID), f.int32List(f.nextID)
	c.nodes, c.seen = f.int32List(int(f.nextNode)), f.int32List(len(f.Blocks))
	var last *FrameState
	for at, b := range f.Blocks {
		if b.Control != nil {
			c.use(b, b.Control, len(b.Values))
		}
		last = b.State
		if last != nil && last.slots != nil {
			c.slots(b, last.slots, last.height, len(b.Values), int32(at+1))
		}
		for i := len(b.Values) - 1; i >= 0; i-- {
			v := b.Values[i]
			f.BuilderSteps++
			c.def[v.ID] = int32(i)
			if v.Op == OpPhi {
				for k, x := range v.Args {
					c.use(b.Preds[k], x, len(b.Preds[k].Values))
				}
			} else {
				for _, x := range v.Args {
					c.use(b, x, i)
				}
			}
			if v.Shadow != nil {
				c.use(b, v.Shadow, i)
			}
			// The guards of an instruction share its state.
			if s := v.State; s != last && s != nil && s.slots != nil {
				last = s
				c.slots(b, s.slots, s.height, i, int32(at+1))
			}
		}
		if s := b.Header; s != nil && s.slots != nil {
			c.slots(b, s.slots, s.height, -1, int32(at+1))
		}
	}
}

// use has v, if it may be in a web, used in b at index i.
// It reports whether v may be.
func (c *builderCheck) use(b *Block, v *Value, i int) bool {
	c.f.BuilderSteps++
	if v.Op != OpPhi && v.Op != OpKept {
		return false
	}
	at := c.last[v.ID]
	if at != 0 && c.places[at-1].block == b {
		c.places[at-1].i = max(c.places[at-1].i, int32(i))
		return true
	}
	c.places = append(c.places, place{b, int32(i), at})
	c.last[v.ID] = int32(len(c.places))
	return true
}

// slots has the values of nd, a node of height h of the slots of a state at
// index i of b, used there, and reports whether any may be in a web; mark
// is b's, in nodes.
func (c *builderCheck) slots(b *Block, nd *slotNode, h, i int, mark int32) bool {
	c.f.BuilderSteps++
	if n := c.nodes[nd.id]; n == mark || n == noPlaces {
		return n == mark
	}
	any := false
	for _, x := range nd.vals {
		if c.use(b, x, i) {
			any = true
		}
	}
	for _, kid := range nd.kids {
		if c.slots(b, kid, h-1, i, mark) {
			any = true
		}
	}
	if !any {
		mark = noPlaces
	}
	c.nodes[nd.id] = mark
	return any
}

// appendsLast is the values of the web, members, used after an append of
// another, or of themselves (appends, the web's additions in its loop): an
// append grows the string in place, the same one its result is, so no use
// of what may be that string may follow it -- by a value, a control, a phi
// on an edge after it, a frame state an exit makes the frame of, a shadow
// -- but of the append's result and what is made after it. Its left operand
// is one, and so may any other value of the web be, whose phis carry one
// string under several names: if (c) t = s; s += x, whose t is the string
// before the append, as t = s + x; if (c) break; s = t, whose break uses the
// s before t. Asked of the left operand alone, the first had made t the
// string with every append after it. The right operands are in no web, so
// where there is none an append in place is the same as a new string. The
// answer is the check's until its next.
func (c *builderCheck) appendsLast(members, appends []*Value) []*Value {
	if c.last == nil {
		c.findPlaces()
	}
	c.past, c.appends = c.past[:0], c.appends[:0]
	for _, a := range appends {
		c.appends = append(c.appends, appendAt(c.index[a.Block.ID], c.def[a.ID]))
	}
	slices.Sort(c.appends)
	for _, v := range members {
		if c.keeps(v) {
			c.past = append(c.past, v)
		}
	}
	return c.past
}

// between reports whether b has an append past v's definition, if that is
// in b, and before index i.
func (c *builderCheck) between(v *Value, b *Block, i int32) bool {
	c.f.BuilderSteps++
	k := c.index[b.ID]
	// The last before i.
	n, _ := slices.BinarySearch(c.appends, appendAt(k, i))
	if n == 0 {
		return false
	}
	from := int32(-1)
	if v.Block == b {
		from = c.def[v.ID]
	}
	return c.appends[n-1] > appendAt(k, from)
}

// keeps reports whether an append lies on the way back from one of v's
// uses to its definition.
func (c *builderCheck) keeps(v *Value) bool {
	c.walk++
	for at := c.last[v.ID]; at != 0; at = c.places[at-1].next {
		p := c.places[at-1]
		if c.between(v, p.block, p.i) {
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
				if k := c.index[q.ID]; c.seen[k] != c.walk {
					c.seen[k] = c.walk
					if c.between(v, q, int32(len(q.Values))) {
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

// freezes are the freezes of the function's builders, made at the pass's end
// (insert): until then every value is at the index its block's places have
// it at (builderCheck), and each block's values are moved once, not once a
// freeze.
type freezes struct {
	f *Func
	// index is, by block ID, the block's place in f.Blocks; uses a value's
	// uses, in the order of their blocks and there of their values.
	index []int
	uses  func(v *Value) []sbUse
	// web numbers the web whose freezes are asked for: each has one of a
	// value in a block.
	web  int
	has  map[freezeKey]struct{}
	list []freeze
}

type freezeKey struct{ web, block, value int }

// freeze is one of v in the block at place block in f.Blocks: past its phis
// (phis), or before the value user, at index at -- at the block's end, where
// nil. order is its place among those asked for, made the freeze.
type freeze struct {
	_         [0]func() // not comparable: no equality function (docs/optimizing.md)
	block     int
	phis      bool
	v, user   *Value
	at, order int
	made      *Value
}

// in freezes v in b, once, before the first of b's values that uses it -- a
// phi's use is its predecessor's -- or at its end, before its control is
// used.
func (z *freezes) in(b *Block, v *Value) {
	if !z.first(b, v) {
		return
	}
	k, uses := z.index[b.ID], z.uses(v)
	i := sort.Search(len(uses), func(i int) bool {
		z.f.BuilderSteps++
		u := uses[i]
		if u.v == nil {
			return z.index[u.block.ID] >= k
		}
		at := z.index[u.v.Block.ID]
		return at > k || at == k && u.v.Op != OpPhi
	})
	fz := freeze{block: k, v: v, order: len(z.list)}
	if i < len(uses) && uses[i].v != nil && uses[i].v.Block == b {
		fz.user = uses[i].v
	}
	z.list = append(z.list, fz)
}

// afterPhis freezes v, a phi of b, once, past b's phis.
func (z *freezes) afterPhis(b *Block, v *Value) {
	if z.first(b, v) {
		z.list = append(z.list, freeze{block: z.index[b.ID], phis: true, v: v, order: len(z.list)})
	}
}

// first reports whether the web has no freeze of v in b yet.
func (z *freezes) first(b *Block, v *Value) bool {
	z.f.BuilderSteps++
	key := freezeKey{z.web, b.ID, v.ID}
	if _, ok := z.has[key]; ok {
		return false
	}
	if z.has == nil {
		z.has = map[freezeKey]struct{}{}
	}
	z.has[key] = struct{}{}
	return true
}

// insert makes the freezes, in the order they were asked for, and puts each
// at its place; def is each value's index in its block.
func (z *freezes) insert(def []int32) {
	f := z.f
	for i := range z.list {
		fz := &z.list[i]
		b := f.Blocks[fz.block]
		n := len(b.Values)
		fz.made = f.newValue(b, OpFreeze, None, fz.v)
		b.Values = b.Values[:n]
		fz.at = n
		if fz.user != nil {
			fz.at = int(def[fz.user.ID])
		}
	}
	slices.SortFunc(z.list, func(a, b freeze) int {
		switch {
		case a.block != b.block:
			return cmp.Compare(a.block, b.block)
		case a.phis != b.phis:
			if a.phis {
				return -1
			}
			return 1
		case a.phis:
			// Each right past the phis, before those asked for earlier.
			return cmp.Compare(b.order, a.order)
		}
		return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.order, b.order))
	})
	for list := z.list; len(list) > 0; {
		k := 1
		for k < len(list) && list[k].block == list[0].block {
			k++
		}
		b := f.Blocks[list[0].block]
		phis := 0
		for phis < len(b.Values) && b.Values[phis].Op == OpPhi {
			phis++
		}
		// From the block's end back, the values past each freeze moved by
		// the freezes before them.
		end := len(b.Values)
		for range k {
			b.Values = f.appendValue(b.Values, nil)
		}
		for i := k - 1; i >= 0; i-- {
			at := list[i].at
			if list[i].phis {
				at = phis
			}
			copy(b.Values[at+i+1:], b.Values[at:end])
			b.Values[at+i] = list[i].made
			end = at
		}
		list = list[k:]
	}
}

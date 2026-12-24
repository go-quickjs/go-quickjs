package ssa

// Native code holds a reference's number word, and reads its pointer word
// where it came from when it needs it (origin.go): a reference read from a
// cell needs the cell to keep it. A property store over that cell, while
// the reference is still used, would change it, and used to leave the
// store to Go (storeChecks): reading a field into a variable, then writing
// it -- p = this.queue; this.queue = p.link -- left native code each time.
// V8's code keeps such a value in a register, which its collector finds;
// Go's cannot. So the value is kept instead, in a cell of the context's
// that the collector scans and no store writes (abi.Context.Keep, OpKeep),
// where it is made: the value itself becomes a copy whose shadow is that
// cell (OpKept), and every use of it reads the copy, as it did the value.
// While the collector marks, native code writes the keep with Go's write
// barrier (mir's valueStore), as it makes the stores themselves.
//
// Kept where it is made, a value is kept once, wherever the stores that
// write its cell are, and its uses need not be rebuilt: the copy is the
// value, under its own ID. Kept before each store instead, as it had been,
// every use the store reached had to take the copy, through phis where
// copies met -- an SSA construction of each kept value over the whole
// function -- and a keep at a later store, of a copy an earlier one made,
// wrote the cell what it held, and was taken out again: those had been a
// tenth of a compile's time. A keep where a value is made runs on paths
// that reach no store as well, and a value made outside a loop whose
// stores keep it is kept once, not each time round.
//
// But for a deep call's path that joins the frame's code (deepJoin), made
// only where the stack is deep: a value kept where it is made for it would
// be kept on every path, where the stack is shallow too -- a red-black
// tree's lookup, whose comparison's call in tail position is inlined, kept
// six values each time round its loop for it. What such a call would keep
// is copied on its path alone, before it, and checked after it
// (joinChecks, OpJoinCheck): the path goes on at the join where the call
// wrote none of their cells, and leaves the code where it did.

// keepAcrossStores keeps the values read from cells that are used after a
// store that may write their cell (liveAcross, aliases), up to
// maxKeepCopies in a function, and reports whether it kept any. If it
// kept none, it returns what is live across the stores, as storeChecks
// would find it: the function is as it was, but for calls it left to Go,
// which are stores no longer and change nothing live across the others.
// If it kept some and mended the phis' shadows (mendShadows), it returns
// that too, the copies live where their values were; if it kept some and
// could not, nil: the phis' shadows are to be made again (shadowMerges),
// and the stores' checks from what is live then.
//
// A store whose values do not all fit in the cells left is not kept for:
// a call is then made by Go, a property store checks its cell against
// theirs (storeChecks), and a BigInt's box makes the function unsafe. A
// deep call's path whose copies do not fit is cut (joinChecks).
func keepAcrossStores(f *Func) (bool, *liveStores) {
	live := liveAcross(f)
	stores := live.stores
	a := newAliases(f)
	// kept marks, by value ID, the values kept, which order lists in the
	// order they were found; joins, the deep calls checked, with what each
	// would have kept.
	var kept []bool
	var orderBuf [16]*Value
	order := orderBuf[:0]
	var ph keepPhis
	defer ph.release(f)
	var joinsBuf [8]joinSaves
	joins := joinsBuf[:0]
	room := maxKeepCopies - f.KeepCopies
	// own marks, by value ID, the holder values a store may write the cell
	// of, which are kept where they are made: a holder of them is its copy
	// then, as one kept already is, whose keep cell holds it while what
	// was read from it is used (mir's colorKeeps) and which no store
	// writes, and what holds it is no value's holder (newHolderSets' stopKept).
	roots := live.held(f, true, nil)
	var hs HolderSets
	filter := newStoreFilter(live, a)
	left := live.row(f)
	if len(roots) != 0 {
		// Walk from roots stopping only at OpKept to find the candidate
		// holders that newHolderSets can ever ask about, then test storeMay
		// only for those holders (not every live value at every store).
		hasBackEdge, wantOwn, wantCount := holderBFS(f, roots, true, nil, true)
		var own []bool
		if wantCount > 0 {
			if left != nil {
				for k, c := range live.cands {
					if c.ID < len(wantOwn) && wantOwn[c.ID] {
						putBit(left, int32(k))
					}
				}
			}
		ownScan:
			for i, s := range stores {
				if checkedJoin(s) {
					continue
				}
				key := storeKey(s)
				for _, k := range filter.among(i, left) {
					c := live.cands[k]
					if c.ID < len(wantOwn) && wantOwn[c.ID] && (own == nil || !own[c.ID]) && a.storeMay(s, key, c.Shadow) {
						if own == nil {
							own = f.bools(f.nextID)
						}
						own[c.ID] = true
						if left != nil {
							clearBit(left, k)
						}
						wantCount--
						if wantCount == 0 {
							break ownScan
						}
					}
				}
			}
			clear(left)
		}
		if own == nil {
			hs = holderPropagate(f, hasBackEdge, true, nil)
		} else {
			hs = newHolderSets(f, roots, true, own)
		}
		filter.hold(hs)
	}
	if left != nil {
		// The candidates not kept, now or before.
		for k, c := range live.cands {
			if c.Op != OpKept {
				putBit(left, int32(k))
			}
		}
	}
	for i, s := range stores {
		key := storeKey(s)
		from := len(order)
		checked := checkedJoin(s)
		var saves []*Value
		for _, k := range filter.among(i, left) {
			c := live.cands[k]
			if c.Op == OpKept || kept != nil && kept[c.ID] {
				continue
			}
			// The store may write c's cell, or the cell of an object
			// that holds it (Holder): c's object, no longer reachable,
			// could be collected while c is used. A deep call's check
			// compares c's own cell alone, so c held is kept on every path.
			mine := a.storeMay(s, key, c.Shadow)
			held := false
			if len(hs.at) != 0 && (!mine || checked) {
				for _, r := range hs.Of(c.Shadow) {
					if held = a.storeMay(s, key, r.Shadow); held {
						break
					}
				}
			}
			if !mine && !held {
				continue
			}
			if checked && !held {
				saves = f.appendValue(saves, c)
				continue
			}
			if kept == nil {
				kept = f.bools(f.nextID)
			}
			kept[c.ID] = true
			order = append(order, c)
		}
		joined := checked && len(saves) != 0
		if joined {
			joins = append(joins, joinSaves{call: s, saves: saves})
		}
		if len(order) == from {
			continue
		}
		order = ph.add(f, kept, order, from)
		if len(order) <= room {
			if left != nil {
				for _, c := range order[from:] {
					if k := live.index(c); k >= 0 {
						clearBit(left, k)
					}
				}
			}
			continue
		}
		// Past the cells left: none of them kept for this store.
		for _, c := range order[from:] {
			kept[c.ID] = false
		}
		order = order[:from]
		if s.Op == OpBigBox {
			// Its cell written over a value read from it before, which
			// no cell is left to keep.
			f.Unsafe = "keep cells run out at a BigInt's box"
		}
		if s.Op == OpCall && s.IC != nil {
			// Not kept, the references could be lost: Go makes the call,
			// and no deep call's path is checked.
			s.IC.Calls = nil
			if joined {
				joins = joins[:len(joins)-1]
			}
		}
	}
	if len(order) == 0 {
		if len(joins) == 0 {
			return false, live
		}
		if joinChecks(f, kept, joins) {
			return true, nil
		}
		return true, live
	}
	// Where every phi kept was a merge of two sources (OriginAmbiguous) --
	// a loaded value's origin is a cell's, as a copy's is -- no other
	// value's origin changes, the phis that need shadows are those that
	// had them, and only their operands kept take other shadows, their
	// copies' keeps: the shadows are mended in place, and what was live
	// across the stores still is, the copies in their values' places.
	// Otherwise the shadows are made again (shadowMerges) and the stores'
	// checks from what is live then.
	mend := f.origins.of != nil
	for _, c := range order {
		mend = mend && (c.Op != OpPhi || f.origins.At(c) == OriginAmbiguous)
	}
	made := keepWhereMade(f, kept, order)
	if joinChecks(f, kept, joins) {
		mend = false
	}
	if !mend {
		return true, nil
	}
	mendShadows(f, kept, order, made)
	return true, live
}

// storeKey is the key of what store s writes: a property's, or any.
func storeKey(s *Value) uint32 {
	if s.Op == OpPropWrite {
		return s.Key
	}
	return anyKey
}

// storeMay reports whether store s, of key, may write the cell at sh.
func (a *aliases) storeMay(s *Value, key uint32, sh *Value) bool {
	switch {
	case s.Op == OpBigBox || allocOnly(s):
		// A pool's object made, a BigInt boxed: it writes its result's
		// cell alone.
		return a.mayOwnCell(s, sh)
	case movesElements(s):
		// An element popped, or the elements moved by a push: any's cell,
		// and the result's.
		return a.mayElemCell(s, sh)
	case closesCells(s):
		// Captured locals given fresh cells: theirs, and the result's.
		return a.mayClosedCell(s, sh)
	case s.Op == OpCall:
		return a.mayCall(s, sh)
	case s.Op == OpElemStore || s.Op == OpElemWrite:
		return a.mayElem(sh)
	}
	return a.may(key, sh)
}

// mendShadows gives the phis whose operands keepWhereMade kept their
// copies' shadows, the keeps, and the origins the values kept and made
// have: a copy's a cell's (OriginHeap), the value made the one the value
// had.
func mendShadows(f *Func, kept []bool, order, made []*Value) {
	old := f.origins.of
	of := f.ints(f.nextID)
	copy(of, old)
	for i := len(old); i < len(of); i++ {
		of[i] = originAbsent
	}
	for _, c := range order {
		of[made[c.ID].ID], of[c.ID] = of[c.ID], OriginHeap
	}
	f.origins = OriginMap{of}
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op != OpPhi {
				break
			}
			if v.Type != Tagged || v.Shadow == nil {
				continue
			}
			for i, a := range v.Args {
				if a.ID < len(kept) && kept[a.ID] {
					if s := v.Shadow.Args[i]; s != a.Shadow {
						s.Uses--
						v.Shadow.Args[i] = a.Shadow
						a.Shadow.Uses++
					}
				}
			}
		}
	}
}

// keepPhis finds the phis that must be kept with the values kept where
// they are made. A phi of a kept value -- a loop's, carrying it round --
// holds its pointer word in the value's keep cell, which the value's keep
// writes again each time the value is made: where the phi may still be
// used then, the phi is kept too, before, as a value of its own. It may be
// used there only if it dominates where the value is made: a value is used
// only where its definition dominates. A phi kept is a value of its own,
// and the phis of it hold its cell, not the value's.
type keepPhis struct {
	// users are, by value ID, the phis each is an operand of: from
	// users[at[id]] on, through next.
	at, next []int
	users    []*Value
	dom      *domTree
	seen     []int
	stamp    int
}

func (p *keepPhis) release(f *Func) {
	if p.at == nil {
		return
	}
	clear(p.users)
	sc := f.scr()
	sc.keepUsers, sc.keepNext = p.users[:0], p.next[:0]
}

// add keeps the phis order[from:] makes necessary, and those that they do,
// and returns order with them added.
func (p *keepPhis) add(f *Func, kept []bool, order []*Value, from int) []*Value {
	if p.at == nil {
		p.at, p.seen = f.ints(f.nextID), f.ints(f.nextID)
		sc := f.scr()
		p.users, p.next = sc.keepUsers[:0], sc.keepNext[:0]
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				if v.Op != OpPhi {
					break
				}
				if v.Type != Tagged {
					continue
				}
				for _, x := range v.Args {
					if x.ID < len(p.at) {
						p.users = append(p.users, v)
						p.next = append(p.next, p.at[x.ID])
						p.at[x.ID] = len(p.users)
					}
				}
			}
		}
	}
	if len(p.users) == 0 {
		return order
	}
	var stackBuf [16]*Value
	stack := stackBuf[:0]
	for j := from; j < len(order); j++ {
		c := order[j]
		p.stamp++
		stack = append(stack[:0], c)
		for len(stack) > 0 {
			x := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for u := p.at[x.ID]; u != 0; u = p.next[u-1] {
				q := p.users[u-1]
				if kept[q.ID] || p.seen[q.ID] == p.stamp {
					continue
				}
				p.seen[q.ID] = p.stamp
				if p.dom == nil {
					p.dom = dominators(f)
				}
				if p.dom.dominates(q.Block, c.Block) {
					kept[q.ID] = true
					order = append(order, q)
					continue
				}
				stack = append(stack, q)
			}
		}
	}
	return order
}

// keepWhereMade keeps each value of order, each in a cell of its own, where
// it is made, and returns, by each one's ID, the value made: the value made becomes a new one, of its op, and the value
// itself the copy, after its keep (OpKeepRef, OpKeep, OpKept) -- a phi's
// after its block's phis, where every phi kept there reads its pointer word
// before any is kept, since one may be read from a cell another's keep
// writes: a phi of a phi carried round a loop.
func keepWhereMade(f *Func, kept []bool, order []*Value) []*Value {
	// made is, by the kept value's ID, the value made; its block's count
	// of kept values, by block ID.
	made := f.refsOf(f.nextID)
	nb := 0
	for _, b := range f.Blocks {
		nb = max(nb, b.ID+1)
	}
	count := f.ints(nb)
	for _, c := range order {
		count[c.Block.ID]++
		m := f.alloc(*c)
		m.Uses = 3
		made[c.ID] = m
	}
	for _, c := range order {
		index := f.Keeps
		f.Keeps++
		f.KeepCopies++
		m := made[c.ID]
		r := f.alloc(Value{Op: OpKeepRef, Type: Ptr, Args: f.refsOf(1), Block: c.Block})
		r.Args[0] = m
		k := f.alloc(Value{Op: OpKeep, Type: Source, Args: f.refsOf(2), Block: c.Block, Index: index, Uses: 1})
		k.Args[0], k.Args[1] = m, r
		*c = Value{ID: c.ID, Op: OpKept, Type: Tagged, Args: f.refsOf(2), Block: c.Block, Uses: c.Uses, Shadow: k}
		c.Args[0], c.Args[1] = k, m
	}
	var phisBuf [16]*Value
	for _, b := range f.Blocks {
		n := count[b.ID]
		if n == 0 {
			continue
		}
		values := f.refsOf(len(b.Values) + 3*n)[:0]
		phis := phisBuf[:0]
		lead := 0
		for _, v := range b.Values {
			// A kept phi is its copy by now, its phi made anew.
			if v.Op != OpPhi && (v.ID >= len(kept) || !kept[v.ID] || made[v.ID].Op != OpPhi) {
				break
			}
			lead++
		}
		for i, v := range b.Values {
			if i == lead && len(phis) != 0 {
				values = keepGroup(values, phis)
			}
			if v.ID >= len(kept) || !kept[v.ID] {
				values = append(values, v)
				continue
			}
			m := made[v.ID]
			values = append(values, m)
			if m.Op == OpPhi {
				phis = append(phis, v)
				continue
			}
			one := [1]*Value{v}
			values = keepGroup(values, one[:])
		}
		if lead == len(b.Values) && len(phis) != 0 {
			values = keepGroup(values, phis)
		}
		b.Values = values
		if len(phis) != 0 && b.Header != nil && b.PC >= 0 {
			// A loop header's state is after its phis, before their keeps:
			// it names the phis, each slot replaced with another value
			// -- in its own nodes, as other states keep the phis.
			f.openEdit()
			h := b.Header
			for i, x := range h.All() {
				if x.ID < len(kept) && kept[x.ID] && x.Block == b && made[x.ID].Op == OpPhi {
					f.setSlot(h, i, made[x.ID])
				}
			}
		}
	}
	return made
}

// keepGroup appends to values the refs, the keeps and the copies of the
// kept values cs, made at one place.
func keepGroup(values, cs []*Value) []*Value {
	for _, c := range cs {
		values = append(values, c.Shadow.Args[1])
	}
	for _, c := range cs {
		values = append(values, c.Shadow)
	}
	return append(values, cs...)
}

// WritesKeepCell reports whether v writes the context's keep cell v.Index
// (abi.Context.Keep): a keep (OpKeep), a native call's result
// (OpCall), a BigInt's box (OpBigBox). mir gives the cells out by these
// writes (core's colorKeeps).
func (v *Value) WritesKeepCell() bool {
	return v.Op == OpCall && len(v.Calls()) != 0 || v.Op == OpKeep || v.Op == OpBigBox
}

// fuseKeepRefs has each keep read the pointer word it copies itself, where
// that reads what its OpKeepRef would have: the keep takes its value alone
// (OpKeep's one operand), and the ref goes. The keeps of a block's phis
// read every pointer word before writing any keep cell, since one phi's
// pointer word may be read from a cell another's keep writes -- a phi of
// a phi carried round a loop, whose shadow is a merge of keep cells.
// Where no value's source is a keep cell another keep of the group writes
// before its own, reading it at its own keep reads the same word: so it
// is for nearly every keep, and the refs had been a tenth of a compile's
// values, each a register live across the keeps before its own.
func fuseKeepRefs(f *Func) {
	if f.Keeps == 0 {
		return
	}
	// writes is, by keep cell, the stamp of the keep whose ref-to-keep
	// stretch writes it, and seen, by value ID, that of the walk that met
	// a phi: stamp numbers the keeps looked at. dropped marks the refs
	// fused, by value ID.
	var writes, seen []int
	var dropped []bool
	var stack []*Value
	stamp := 0
	for _, b := range f.Blocks {
		fused := false
		for at, k := range b.Values {
			if k.Op != OpKeep || len(k.Args) != 2 || k.Args[1].Op != OpKeepRef || k.Args[1].Block != b {
				continue
			}
			r := k.Args[1]
			if writes == nil {
				writes, seen, dropped = f.ints(f.Keeps), f.ints(f.nextID), f.bools(f.nextID)
			}
			// Where r is: the keeps after it and before k write their cells
			// in between.
			from := -1
			for i := at - 1; i >= 0; i-- {
				if b.Values[i] == r {
					from = i
					break
				}
			}
			if from < 0 || r.ID >= len(dropped) {
				continue
			}
			stamp++
			between := false
			for _, w := range b.Values[from+1 : at] {
				if w.Op == OpKeep && w.Index >= 0 && w.Index < len(writes) {
					writes[w.Index], between = stamp, true
				}
			}
			ok := true
			if between {
				// The keep cells k's value's source may be: its shadow, and
				// through phis, theirs.
				stack = append(stack[:0], k.Args[0].Shadow)
				for len(stack) > 0 && ok {
					s := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					switch {
					case s == nil:
					case s.Op == OpKeep:
						ok = s.Index < 0 || s.Index >= len(writes) || writes[s.Index] != stamp
					case s.Op == OpPhi:
						if s.ID < len(seen) {
							if seen[s.ID] == stamp {
								continue
							}
							seen[s.ID] = stamp
						}
						stack = append(stack, s.Args...)
					}
				}
			}
			if ok {
				// The ref is k's alone (keepAcrossStores makes one for each).
				k.Args = k.Args[:1]
				dropped[r.ID], fused = true, true
			}
		}
		if fused {
			// The refs no keep reads any more go.
			kept := b.Values[:0]
			for _, v := range b.Values {
				if v.Op == OpKeepRef && v.ID < len(dropped) && dropped[v.ID] {
					continue
				}
				kept = append(kept, v)
			}
			b.Values = kept
		}
	}
}

// joinSaves is a deep call whose path joins the frame's code (checkedJoin)
// and the values it would have kept (keepAcrossStores).
type joinSaves struct {
	call  *Value
	saves []*Value
}

// checkedJoin reports whether store s is a deep call whose path goes on at
// a join with the frame's code where the stack is shallow (deepJoin): a
// call of a function's code, made natively with its inlined frame left out
// (Value's LeavesFrame), which returns to the path.
func checkedJoin(s *Value) bool {
	if s.Op != OpCall || !s.LeavesFrame() || lazyReturn(s) || !deepJoin(s.Block) {
		return false
	}
	for _, t := range s.Calls() {
		if t.Go != 0 || t.Push || t.Pop || t.Alloc || t.Receiver || t.Literal {
			return false
		}
	}
	return len(s.Calls()) != 0
}

// joinChecks copies, before each deep call of joins, the values it would
// have kept -- but those kept where they are made since, for another
// store, whose copies' cells no call writes -- each into a keep cell of
// its own (OpKeep), on the call's path alone, and checks them past the
// call (OpJoinCheck), at the path's end. A call whose copies do not fit in
// the cells left has its path cut instead, the call returning to the
// code's lazy exit (dropDeepJoin, leaveDeepPath). It reports whether it cut
// any: the joins' phis then merge less, and the phis' shadows are to be
// made again.
func joinChecks(f *Func, kept []bool, joins []joinSaves) bool {
	cut := false
	for _, j := range joins {
		saves := j.saves[:0]
		for _, c := range j.saves {
			if c.Op != OpKept && (kept == nil || c.ID >= len(kept) || !kept[c.ID]) {
				saves = append(saves, c)
			}
		}
		if len(saves) == 0 {
			continue
		}
		s, b := j.call, j.call.Block
		if f.KeepCopies+len(saves) > maxKeepCopies {
			dropDeepJoin(b)
			leaveDeepPath(f, b)
			cut = true
			continue
		}
		check := f.alloc(Value{Op: OpJoinCheck, Type: None, Args: f.refsOf(1 + 2*len(saves)), Block: b})
		check.Args[0] = s
		s.Uses++
		values := f.refsOf(len(b.Values) + len(saves) + 1)[:0]
		for _, v := range b.Values {
			if v == s {
				for i, c := range saves {
					k := f.alloc(Value{Op: OpKeep, Type: Source, Args: f.refsOf(1), Block: b, Index: f.Keeps, Uses: 1})
					f.Keeps++
					f.KeepCopies++
					k.Args[0] = c
					check.Args[1+2*i], check.Args[2+2*i] = k, c
					c.Uses += 2
					values = append(values, k)
				}
			}
			values = append(values, v)
		}
		b.Values = append(values, check)
	}
	return cut
}

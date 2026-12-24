package ssa

import (
	"fmt"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// liveStores is every property store and call of a function, stores, and
// for each which of its values with a shadow, cands, are used after it
// (liveAcross): a set of cands by their indexes, which are in the order of
// the blocks and of their values. The sets are a list each, one after
// another in list, store i's from[i] to to[i], in a function where those
// are short for its values (liveBits); else persistent sets
// (ir.LiveBuilder), which share what does not change from one store to the
// next (liveSets), as the lists take as many words as the function has
// stores times what is live at each: a thousand closures live across the
// calls of each other, a million.
//
// It is the Func's scratch's, until it is made again.
type liveStores struct {
	stores, cands []*Value
	// w is how many words a row of the candidates' bits is.
	w        int
	list     []int32
	from, to []int32
	lb       *ir.LiveBuilder
	sets     []ir.LiveSet
	// buf is what among returns; at each candidate's index, by value ID,
	// plus one (index), in atRoom.
	buf, at, atRoom []int32
}

// bytes is the memory l's lists take.
func (l *liveStores) bytes() int {
	return capBytes(l.stores) + capBytes(l.cands) + capBytes(l.list) + capBytes(l.from) + capBytes(l.to) + capBytes(l.buf) + capBytes(l.atRoom)
}

// among is the candidates used after store i, their indexes in order, until
// the next ask. Of a persistent set, those in only alone, a row of bits,
// where it is not nil; a list is given as it is, and only is nil there
// (row).
func (l *liveStores) among(i int, only []uint64) []int32 {
	if l.sets != nil {
		l.buf = l.lb.AppendMasked(l.buf[:0], l.sets[i], only, nil)
		return l.buf
	}
	if l.w == 0 {
		return nil
	}
	return l.list[l.from[i]:l.to[i]]
}

// any reports whether a candidate is used after store i.
func (l *liveStores) any(i int) bool {
	switch {
	case l.w == 0:
		return false
	case l.sets != nil:
		return l.sets[i] != 0
	}
	return l.from[i] != l.to[i]
}

// held is the shadows of the candidates used after a store that asks (all
// where asks is nil) whose cell an object held in a cell may have
// (mayBeHeld), of those not kept where unkept: each once, in the order of
// the stores.
func (l *liveStores) held(f *Func, unkept bool, asks func(*Value) bool) []*Value {
	if l.w == 0 {
		return nil
	}
	sc := f.scr()
	sc.liveHeld = idTable(sc.liveHeld, l.w)
	// The candidates' bits: of the lists those met; of the sets those of
	// the answer not met yet, which alone are asked for.
	bit, sets, n := sc.liveHeld, l.sets != nil, 1
	may := func(c *Value) bool { return !(unkept && c.Op == OpKept) && mayBeHeld(c.Shadow) }
	if sets {
		n = 0
		for k, c := range l.cands {
			if may(c) {
				putBit(bit, int32(k))
				n++
			}
		}
	}
	var held []*Value
	for i := 0; n != 0 && i < len(l.stores); i++ {
		if asks != nil && !asks(l.stores[i]) {
			continue
		}
		if sets {
			for _, k := range l.among(i, bit) {
				clearBit(bit, k)
				n--
				held = f.appendValue(held, l.cands[k].Shadow)
			}
			continue
		}
		for _, k := range l.among(i, nil) {
			if hasBit(bit, k) {
				continue
			}
			putBit(bit, k)
			if c := l.cands[k]; may(c) {
				held = f.appendValue(held, c.Shadow)
			}
		}
	}
	return held
}

// row is an empty row of the candidates' bits, the scratch's, for a walk
// of the stores to say which candidates it still asks about (among's
// only); nil where the sets are lists, whose walk asks each itself.
func (l *liveStores) row(f *Func) []uint64 {
	if l.sets == nil {
		return nil
	}
	sc := f.scr()
	sc.liveLeft = idTable(sc.liveLeft, l.w)
	return sc.liveLeft
}

// index is v's among the candidates, -1 where it is none.
func (l *liveStores) index(v *Value) int32 {
	if l.at == nil {
		n := 0
		for _, c := range l.cands {
			n = max(n, c.ID+1)
		}
		l.at = idTable(l.atRoom, n)
		l.atRoom = l.at
		for k, c := range l.cands {
			l.at[c.ID] = int32(k + 1)
		}
	}
	if v.ID >= len(l.at) {
		return -1
	}
	return l.at[v.ID] - 1
}

// putBit sets bit k of row s, clearBit clears it, and hasBit asks for it.
func putBit(s []uint64, k int32)      { s[k>>6] |= 1 << (k & 63) }
func clearBit(s []uint64, k int32)    { s[k>>6] &^= 1 << (k & 63) }
func hasBit(s []uint64, k int32) bool { return s[k>>6]&(1<<(k&63)) != 0 }

// liveSets makes l's sets as persistent ones: the candidates live at each
// block's start and end, found from its successors' by the changes the
// block makes to them, until none changes -- as the backend's liveness is
// (mir's sparseLiveness) -- and then back through each block with a store.
// What a block's states name is read a node of their slots' trees at a time
// (slots.go), each node's candidates found once, a set the states of every
// block that have the node share.
func liveSets(f *Func, sc *scratch, nb int, l *liveStores) {
	cands := l.cands
	cand := idTable(sc.liveCand, f.nextID)
	sc.liveCand = cand
	for k, c := range cands {
		cand[c.ID] = int32(k + 1)
	}
	lb := &sc.liveBuilder
	lb.Reset(len(cands))
	l.lb = lb
	index := func(v *Value) int32 {
		if v == nil || v.ID >= len(cand) {
			return -1
		}
		return cand[v.ID] - 1
	}
	// Each leaf of the states' slots' candidates, by node ID: made says it
	// was found.
	leaf, made := idTable(sc.liveLeafSets, int(f.nextNode)), idTable(sc.liveNodeAt, int(f.nextNode))
	sc.liveLeafSets, sc.liveNodeAt = leaf, made
	ops := sc.liveOps[:0]
	bySlot := func(x, y ir.LiveOp) int { return int(x.Slot) - int(y.Slot) }
	leafSet := func(nd *slotNode) ir.LiveSet {
		if made[nd.id] == 0 {
			made[nd.id] = 1
			at := len(ops)
			for _, v := range nd.vals {
				if k := index(v); k >= 0 {
					ops = append(ops, ir.LiveOp{Slot: k})
				}
			}
			slices.SortFunc(ops[at:], bySlot)
			lb.Edit()
			leaf[nd.id] = lb.ApplySorted(lb.Empty(), ops[at:])
			ops = ops[:at]
		}
		return leaf[nd.id]
	}
	// met marks the nodes of the block's states read before, by the walk's
	// number, turn; read adds the leaves of st's that are not to leaves.
	met := idTable(sc.liveNodeMet, int(f.nextNode))
	sc.liveNodeMet = met
	turn := int32(0)
	leaves := sc.liveLeaves[:0]
	var walk func(nd *slotNode, h int)
	walk = func(nd *slotNode, h int) {
		if met[nd.id] == turn {
			return
		}
		met[nd.id] = turn
		if h == 0 {
			if s := leafSet(nd); s != lb.Empty() {
				leaves = append(leaves, s)
			}
			return
		}
		for _, kid := range nd.kids {
			walk(kid, h-1)
		}
	}
	read := func(st *FrameState) {
		if st != nil && st.slots != nil {
			walk(st.slots, st.height)
		}
	}
	// What each block uses, by its ID; which candidates it makes, those from
	// defAt[id] to defAt[id]+defN[id]; and what its successors' phis take
	// from it, a list by phiAt[id], 1 plus an index, through each one's next.
	use := idTable(sc.liveUseSets, nb)
	in, out := idTable(sc.liveInSets, nb), idTable(sc.liveOutSets, nb)
	defAt, defN, phiAt := idTable(sc.liveDefAt, nb), idTable(sc.liveDefN, nb), idTable(sc.livePhiAt, nb)
	dirty := idTable(sc.liveDirty, nb)
	sc.liveUseSets, sc.liveInSets, sc.liveOutSets = use, in, out
	sc.liveDefAt, sc.liveDefN, sc.livePhiAt, sc.liveDirty = defAt, defN, phiAt, dirty
	taken := sc.livePhis[:0]
	for k, c := range cands {
		id := c.Block.ID
		if defN[id] == 0 {
			defAt[id] = int32(k)
		}
		defN[id]++
	}
	for _, b := range f.Blocks {
		dirty[b.ID] = true
		turn++
		leaves, ops = leaves[:0], ops[:0]
		arg := func(v *Value) {
			if k := index(v); k >= 0 && cands[k].Block != b {
				ops = append(ops, ir.LiveOp{Slot: k})
			}
		}
		read(b.Header)
		var last *FrameState
		for _, v := range b.Values {
			if v.Op == OpPhi {
				// A phi's argument is used at the end of its predecessor.
				for j, a := range v.Args {
					if k := index(a); k >= 0 {
						p := b.Preds[j].ID
						if p < nb {
							taken = append(taken, livePhi{k, phiAt[p]})
							phiAt[p] = int32(len(taken))
						}
					}
				}
				continue
			}
			for _, a := range v.Args {
				arg(a)
			}
			// The guards of an instruction share its state, read once.
			if v.State != last {
				last = v.State
				read(last)
			}
		}
		arg(b.Control)
		read(b.State)
		lb.Edit()
		s := lb.Empty()
		for _, x := range leaves {
			s = lb.Union(s, x)
		}
		slices.SortFunc(ops, bySlot)
		use[b.ID] = lb.ApplySorted(s, ops)
	}
	// The blocks are in reverse post-order: backward, a loop takes a
	// second round or so.
	for changed := true; changed; {
		changed = false
		for i := len(f.Blocks) - 1; i >= 0; i-- {
			b := f.Blocks[i]
			id := b.ID
			if !dirty[id] {
				continue
			}
			dirty[id] = false
			// Each union's nodes, and each change's, are of an edit of
			// their own, which leaves the sets made before as they are.
			lb.Edit()
			o := lb.Empty()
			for _, s := range b.Succs {
				o = lb.Union(o, in[s.ID])
			}
			if phiAt[id] != 0 {
				ops = ops[:0]
				for n := phiAt[id]; n != 0; n = taken[n-1].next {
					ops = append(ops, ir.LiveOp{Slot: taken[n-1].cand})
				}
				slices.SortFunc(ops, bySlot)
				o = lb.ApplySorted(o, ops)
			}
			out[id] = o
			lb.Edit()
			s := lb.Union(o, use[id])
			if defN[id] != 0 {
				ops = ops[:0]
				for k := range defN[id] {
					ops = append(ops, ir.LiveOp{Slot: defAt[id] + k, Clear: true})
				}
				s = lb.ApplySorted(s, ops)
			}
			if lb.Equal(s, in[id]) {
				continue
			}
			in[id], changed = s, true
			for _, p := range b.Preds {
				if p.ID < nb {
					dirty[p.ID] = true
				}
			}
		}
	}
	// Back through each block with a store: what is live after each value.
	var one [1]ir.LiveOp
	k := 0
	for _, b := range f.Blocks {
		first := k
		for k < len(l.stores) && l.stores[k].Block == b {
			k++
		}
		if first == k {
			continue
		}
		cur := out[b.ID]
		lb.Edit()
		add := func(v *Value) {
			if k := index(v); k >= 0 {
				one[0] = ir.LiveOp{Slot: k}
				cur = lb.ApplySorted(cur, one[:])
			}
		}
		// A node read in the block's walk is read no more: a state names no
		// value made after it, so none the walk has passed the making of.
		turn++
		states := func(st *FrameState) {
			leaves = leaves[:0]
			read(st)
			for _, x := range leaves {
				cur = lb.Union(cur, x)
			}
		}
		add(b.Control)
		states(b.State)
		next := k - 1
		for i := len(b.Values) - 1; i >= 0 && next >= first; i-- {
			v := b.Values[i]
			if v == l.stores[next] {
				if exitsAfter(v) {
					// The state is read whole as the value's, below: its
					// nodes read here are met then.
					leaves, ops = leaves[:0], ops[:0]
					readAfter(v, walk, func(x *Value) {
						if k := index(x); k >= 0 {
							ops = append(ops, ir.LiveOp{Slot: k})
						}
					})
					for _, x := range leaves {
						cur = lb.Union(cur, x)
					}
					slices.SortFunc(ops, bySlot)
					cur = lb.ApplySorted(cur, ops)
				}
				if ReadsAfterScript(v) {
					for _, a := range v.Args {
						add(a)
					}
				}
				l.sets[next] = cur
				lb.Edit()
				next--
			}
			if k := index(v); k >= 0 {
				one[0] = ir.LiveOp{Slot: k, Clear: true}
				cur = lb.ApplySorted(cur, one[:])
			}
			if v.Op != OpPhi {
				for _, a := range v.Args {
					add(a)
				}
				states(v.State)
			}
		}
	}
	sc.liveOps, sc.liveLeaves, sc.livePhis = ops[:0], leaves[:0], taken[:0]
}

// livePhi is a candidate a phi takes from a block (liveSets), and the
// block's next's index plus one, or 0.
type livePhi struct{ cand, next int32 }

// storeFilter answers which of the values used after a store it may write
// the cell of, or of an object that holds it (hold) -- those and maybe
// others, which the store's ask of each (aliases' storeMay) tells apart:
// where liveStores' sets are persistent, a store asks of the values its
// kind may write, found once for all stores, and not of each value live
// across it. Where they are lists, it answers all.
type storeFilter struct {
	l  *liveStores
	a  *aliases
	hs HolderSets
	// kinds are the candidates a store of a kind may write (storeKind), but
	// a call's result's cell: rows of bits.
	kinds [storeKinds][]uint64
	// keys are those a property store of a key may, wild one of any key;
	// own those that may be a call's result's cell, by the call's ID.
	keys map[uint32][]int32
	wild []int32
	own  map[int32][]int32
	// tables are the candidates whose cell, or that of an object that holds
	// it, may be in a property table (mayTable), which a call for room
	// moves whatever the store's key (roomChecks): a row of bits, nil where
	// the sets are lists.
	tables []uint64
}

// A store's kinds, by what it writes, as storeMay has them.
const (
	storeOwn    = iota // its result's cell alone
	storeMoves         // any element's
	storeCloses        // the captured locals'
	storeCall          // any script can
	storeElem          // an element's
	storeKinds
	storeProp = storeKinds // a property's, of its key
)

func storeKind(s *Value) int {
	switch {
	case s.Op == OpBigBox || allocOnly(s):
		return storeOwn
	case movesElements(s):
		return storeMoves
	case closesCells(s):
		return storeCloses
	case s.Op == OpCall:
		return storeCall
	case s.Op == OpElemStore || s.Op == OpElemWrite:
		return storeElem
	}
	return storeProp
}

func newStoreFilter(l *liveStores, a *aliases) storeFilter {
	m := storeFilter{l: l, a: a}
	if l.sets == nil {
		return m
	}
	// Made for a function of many stores and values alone.
	rows := make([]uint64, (storeKinds+1)*l.w)
	for k := range m.kinds {
		m.kinds[k] = rows[k*l.w : (k+1)*l.w]
	}
	m.tables = rows[storeKinds*l.w:]
	m.keys, m.own = map[uint32][]int32{}, map[int32][]int32{}
	for k, c := range l.cands {
		m.take(int32(k), c.Shadow)
	}
	return m
}

// hold adds the cells of the objects that hold the candidates' (hs).
func (m *storeFilter) hold(hs HolderSets) {
	m.hs = hs
	if m.l.sets == nil || len(hs.at) == 0 {
		return
	}
	for k, c := range m.l.cands {
		for _, r := range hs.Of(c.Shadow) {
			m.take(int32(k), r.Shadow)
		}
	}
}

// noCall is a call whose result no cell is.
var noCall = Value{Op: OpCall, ID: -1}

// take notes which stores may write the cell at sh for candidate k: what
// storeMay answers of each kind of store.
func (m *storeFilter) take(k int32, sh *Value) {
	a := m.a
	if a.mayOwnCell(&noCall, sh) {
		putBit(m.kinds[storeOwn], k)
	}
	if a.mayElemCell(&noCall, sh) {
		putBit(m.kinds[storeMoves], k)
	}
	if sh.Op == OpUpvalueCell && sh.Aux == 1 || sh.Op != OpUpvalueCell && a.mayClosedCell(&noCall, sh) {
		// Of a captured local's, whichever the scope's end closes.
		putBit(m.kinds[storeCloses], k)
	}
	if a.mayCall(&noCall, sh) {
		putBit(m.kinds[storeCall], k)
	}
	if a.mayElem(sh) {
		putBit(m.kinds[storeElem], k)
	}
	if a.mayTable(sh) {
		putBit(m.tables, k)
	}
	switch sh.Op {
	case OpCallCell, OpBigCell:
		id := int32(sh.Args[0].ID)
		m.own[id] = append(m.own[id], k)
	case OpPropCell, OpHolderCell, OpGlobalCell, OpLexCell, OpBindingCell, OpStringProp:
		m.keys[sh.Key] = append(m.keys[sh.Key], k)
	case OpUpvalueCell:
		m.keys[upvalueKey] = append(m.keys[upvalueKey], k)
	case OpLocalCell:
		key := localKey(sh.Index)
		m.keys[key] = append(m.keys[key], k)
	case OpKeep, OpPhi:
		sum := a.sum(sh)
		for _, id := range sum.calls {
			m.own[id] = append(m.own[id], k)
		}
		if sum.all {
			m.wild = append(m.wild, k)
			return
		}
		for _, key := range sum.keys {
			m.keys[key] = append(m.keys[key], k)
		}
	default:
		if a.may(noKey, sh) {
			m.wild = append(m.wild, k)
		}
	}
}

// noKey is a key no store has: may answers of it as of any property's a
// cell is not of.
const noKey = ^uint32(0) - 1<<30

// among is liveStores' among for store i, without those it writes the cell
// of for sure not.
func (m *storeFilter) among(i int, only []uint64) []int32 {
	if m.l.sets == nil {
		return m.l.among(i, only)
	}
	return m.filtered(i, only)
}

// filtered is among's answer where the sets are persistent.
func (m *storeFilter) filtered(i int, only []uint64) []int32 {
	l := m.l
	s := l.stores[i]
	kind := storeKind(s)
	if kind == storeProp && storeKey(s) == anyKey {
		return l.among(i, only)
	}
	out := l.buf[:0]
	has := func(ks []int32) {
		for _, k := range ks {
			if (only == nil || hasBit(only, k)) && l.lb.Has(l.sets[i], int(k)) {
				out = append(out, k)
			}
		}
	}
	if kind == storeProp {
		has(m.keys[storeKey(s)])
		has(m.wild)
	} else {
		out = l.lb.AppendMasked(out, l.sets[i], m.kinds[kind], only)
		if kind != storeElem {
			has(m.own[int32(s.ID)])
		}
	}
	slices.Sort(out)
	out = slices.Compact(out)
	l.buf = out
	if verifyLiveness {
		out = slices.Clone(out)
		m.check(i, only, out)
	}
	return out
}

// check panics where a candidate among left out for store i is one it may
// write the cell of (quickjs_verify).
func (m *storeFilter) check(i int, only []uint64, out []int32) {
	s := m.l.stores[i]
	key := storeKey(s)
	for _, k := range m.l.among(i, only) {
		if _, ok := slices.BinarySearch(out, k); ok {
			continue
		}
		c := m.l.cands[k]
		may := m.a.storeMay(s, key, c.Shadow)
		for _, r := range m.hs.Of(c.Shadow) {
			may = may || m.a.storeMay(s, key, r.Shadow)
		}
		if may {
			panic(fmt.Sprintf("ssa: %v may write the cell of %v, which its filter left out", s, c))
		}
	}
}

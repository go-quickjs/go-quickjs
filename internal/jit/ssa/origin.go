package ssa

import (
	"fmt"
	"math"
	"math/bits"
	"slices"
)

// Native code holds a slot's number word and never its pointer word, so a
// tagged value it moves to another slot, or returns, is either a primitive
// it can write itself or the reference some slot held when native code was
// entered, which only Go can copy. Native code writes the frame only when
// it exits, so at every exit each slot still holds what it held at entry:
// an exit that finds the reference there has Go copy it. A value's origin
// says which slot to look in.
//
// Most values have one origin a compiler can name. A phi can merge two
// slots' values -- a loop that does x=o, entered at its header with x
// already holding a reference -- and two references can share a number
// word, as two objects do, so no test of the word tells them apart. Such a
// phi has a shadow: a Source phi holding, at run time, where its value came
// from -- the address of the slot's value, which is in the frame, in the
// context for the receiver, or in a captured binding's cell -- or 0 for a
// primitive. An exit passes the shadow to Go, and native code reads the
// pointer word there, the same way wherever it is.
//
// A reference loaded from an object (OpLoadCell) came from a heap cell, not
// a slot: its shadow is the cell's address. The cell holds the reference
// until native code exits, when Go copies it from there: the one store
// native code makes to a heap cell, a property's (OpPropWrite), first
// compares the cell with those of the references live after it
// (storeChecks), and leaves the write to Go on a match. A phi merging such a value has a shadow too, whose
// argument for it is the cell. This holds only while Go's heap does not
// move and nothing changes the object graph while native code runs, which
// is outside what unsafe.Pointer's rules promise: a deliberate choice
// (internal/jit/README.md, "Native code on the register frame", its
// "Reading the heap in place"), checked with each new Go.

// Origins of a tagged value, besides a slot's index.
const (
	// OriginScalar: a primitive made natively.
	OriginScalar = -1
	// OriginAmbiguous: a merge of two slots' values, which its shadow tells
	// apart at run time.
	OriginAmbiguous = -2
	originNone      = -3 // a phi not yet reached
	// OriginHeap: loaded from a heap cell, which its shadow is.
	OriginHeap = -4
)

// OriginMap is each tagged value's origin (Origins), by value ID.
type OriginMap struct{ of []int }

// originAbsent marks a value with no origin: one not tagged, or not in the
// function when its origins were found.
const originAbsent = math.MinInt

// Of is v's origin, and whether it has one.
func (m OriginMap) Of(v *Value) (int, bool) {
	if v.ID >= len(m.of) || m.of[v.ID] == originAbsent {
		return 0, false
	}
	return m.of[v.ID], true
}

// At is v's origin, or 0 if it has none.
func (m OriginMap) At(v *Value) int {
	o, _ := m.Of(v)
	return o
}

// Origins returns each tagged value's origin: OriginScalar, or the slot
// whose value at entry it may be -- when it is not a primitive -- or
// OriginAmbiguous.
func Origins(f *Func) OriginMap {
	if f.originsKept {
		if verifyLiveness {
			// The shadows made since are values with no origin.
			fresh, kept := origins(f).of, f.origins.of
			if len(fresh) < len(kept) || !slices.Equal(fresh[:len(kept)], kept) ||
				slices.ContainsFunc(fresh[len(kept):], func(o int) bool { return o != originAbsent }) {
				panic("ssa: the origins kept are not the function's")
			}
		}
		return f.origins
	}
	return origins(f)
}

// origins is Origins, computed.
func origins(f *Func) OriginMap {
	origin := f.ints(f.nextID)
	for i := range origin {
		origin[i] = originAbsent
	}
	at := func(v *Value) int {
		if v.ID >= len(origin) || origin[v.ID] == originAbsent {
			return 0
		}
		return origin[v.ID]
	}
	phis := f.scr().originPhis[:0]
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Type != Tagged {
				continue
			}
			switch v.Op {
			case OpPhi:
				origin[v.ID] = originNone
				phis = append(phis, v)
			case OpLoadSlot:
				origin[v.ID] = v.Aux
			case OpLoadCell, OpKept, OpBoxObject:
				origin[v.ID] = OriginHeap
			default:
				origin[v.ID] = OriginScalar
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, p := range phis {
			o := originNone
			for _, a := range p.Args {
				o = joinOrigin(o, at(a))
			}
			if o != origin[p.ID] {
				origin[p.ID] = o
				changed = true
			}
		}
	}
	for _, p := range phis {
		if origin[p.ID] == originNone {
			origin[p.ID] = OriginScalar
		}
	}
	f.scr().originPhis = phis[:0]
	return OriginMap{origin}
}

func joinOrigin(a, b int) int {
	switch {
	case a == OriginHeap && b != originNone || b == OriginHeap && a != originNone:
		// Two cells, or a cell and anything else: known only at run time.
		return OriginAmbiguous
	case a == originNone || a == b:
		return b
	case b == originNone:
		return a
	case a == OriginScalar:
		return b
	case b == OriginScalar:
		return a
	}
	return OriginAmbiguous
}

// Finish gives the phis their shadows and the stores their checks
// (shadowMerges, storeChecks), which running or compiling f needs, unless
// Optimize has: Build leaves them to Optimize, which would make them again
// for the phis and stores it keeps.
func (f *Func) Finish() {
	dropSpecInt32(f)
	if !f.shadowed {
		shadowMerges(f)
		storeChecks(f)
		f.shadowed, f.originsKept = true, true
	}
	callStates(f)
}

// callStates makes the state each call made with its inlined frame left
// out describes itself by (InlineCache's CallState) of the call's own
// State, once the passes are done: its frames past the innermost, the
// frame left out -- the caller's waiting at its call of that frame, whose
// answer is the callee's -- its slots below the frame's base. The build's
// state at the frame's call was another state, which no pass but the
// build's knew of: its values the passes had rewritten in the call's
// State and in no other, or removed, or left as another compile's, where
// a call's cache outlived the values it named.
func callStates(f *Func) {
	if !f.leavesFrame {
		return
	}
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if !v.LeavesFrame() {
				continue
			}
			s := v.State
			if s == nil || s.Inline == nil {
				panic("ssa: a call made with its inlined frame left out has no inlined frame in its state")
			}
			in := s.Inline
			c := f.newState(FrameState{PC: s.PC, Depth: s.Depth, Site: s.Site, Inline: in.Parent})
			c.slots, c.height, c.n = f.truncSlots(s.slots, s.height, 0, in.Base), s.height, in.Base
			v.IC.CallState = c
		}
	}
	if verifyLiveness || f.CheckPasses {
		f.checkPassNow("callStates")
	}
}

// shadowMerges gives every ambiguous phi a shadow, and every phi that
// flows into one and may hold a reference, so that each shadow's arguments
// are shadows or constants: a load's slot, or -1 for a primitive, which
// native code makes the slot's address, or 0 (OpConstSource). The
// constants are made in the predecessor the argument comes from.
func shadowMerges(f *Func) {
	origin := origins(f)
	f.origins = origin
	need := f.bools(f.nextID)
	any := false
	var walk func(v *Value)
	walk = func(v *Value) {
		if v.Op != OpPhi || need[v.ID] || origin.At(v) == OriginScalar {
			return
		}
		need[v.ID], any = true, true
		for _, a := range v.Args {
			walk(a)
		}
	}
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op == OpPhi && origin.At(v) == OriginAmbiguous {
				walk(v)
			}
		}
	}
	if !any {
		return
	}
	// In block order, so that values are numbered the same every time.
	var shadowsBuf [16]*Value
	shadows := shadowsBuf[:0]
	fresh := f.bools(f.nextID)
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.ID < len(need) && need[v.ID] && v.Shadow == nil {
				s := f.alloc(Value{Op: OpPhi, Type: Source, Args: f.refsOf(len(v.Args)), Block: b})
				v.Shadow, fresh[v.ID] = s, true
				shadows = append(shadows, v)
			}
		}
	}
	for _, v := range shadows {
		for i, a := range v.Args {
			var s *Value
			switch {
			case a.Shadow != nil:
				s = a.Shadow
			case origin.At(a) >= 0:
				s = f.constSource(v.Block.Preds[i], origin.At(a))
			default:
				s = f.constSource(v.Block.Preds[i], -1)
			}
			v.Shadow.Args[i] = s
			s.Uses++
		}
	}
	// Each shadow right after its phi: a block's, all at once.
	for i := 0; i < len(shadows); {
		b, j := shadows[i].Block, i
		for j < len(shadows) && shadows[j].Block == b {
			j++
		}
		vs := f.refsOf(len(b.Values) + j - i)[:0]
		for _, v := range b.Values {
			vs = append(vs, v)
			if v.ID < len(fresh) && fresh[v.ID] {
				vs = append(vs, v.Shadow)
			}
		}
		b.Values = vs
		i = j
	}
}

// constSource makes a source constant at the end of a block.
func (f *Func) constSource(b *Block, k int) *Value {
	v := f.alloc(Value{Op: OpConstSource, Type: Source, Aux: k, Block: b})
	b.Values = f.appendValue(b.Values, v)
	return v
}

// clearShadows drops every phi's shadow, for passes to remake them after
// values have been replaced; the shadows themselves are then dead. A loaded
// value keeps its cell, which is its argument as well.
func clearShadows(f *Func) {
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op == OpPhi {
				v.Shadow = nil
			}
		}
	}
}

// storeChecks gives every property store the cells it must not write: the
// shadows of the tagged values live after it that have one -- references
// loaded from cells, and phis that may hold one. Native code holds such a
// value's number word and reads its pointer word where its shadow says
// when Go needs it; a store to that cell would change the pointer word
// under it. The store compares each with the property's address, and
// leaves the write to Go on a match while the cell holds a pointer word:
// one it does not hold, a primitive's, is not lost -- and a cell a live
// reference was read from cannot have changed since, every store to it
// having left. They are its operands after the object and the value.
//
// A write that adds its property along a transition (Value's RoomAdd)
// calls Go where the object has no room for it (RoomCall, GoAddProp),
// which gives the object room and adds the property, moving the object's
// values -- out of the room its allocation carries, which it clears, or
// out of a table of its own, which nothing then holds. It does so only
// where no reference live after it may have its pointer word in any
// property table's cell (roomChecks): elsewhere its addition leaves the
// code where the object has no room, as before.
func storeChecks(f *Func) {
	stores, live := liveAcross(f)
	storeChecksAt(f, stores, live)
}

// checkStoreChecks panics unless the stores' checks are those storeChecks
// makes afresh (quickjs_verify), in any order if anyOrder: Optimize makes
// them from what keepAcrossStores found live, when it kept nothing or
// mended the shadows -- where a kept phi's copy, after its block's phis,
// is a check's later than the phi was. The code compiled after it has
// Optimize's checks, as an ordinary build's does.
func checkStoreChecks(f *Func, anyOrder bool) {
	// The checks made afresh are the verifier's: their holder sets' steps
	// are not the compile's (TestJITCompileWork holds them in any build).
	defer func(steps int) { f.HolderSteps = steps }(f.HolderSteps)
	var made [][]*Value
	var epochs []uint32
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if storeChecked(v) != 0 {
				made = append(made, slices.Clone(v.Args))
				epochs = append(epochs, v.Epoch)
			}
		}
	}
	clearStoreChecks(f)
	storeChecks(f)
	byID := func(a, b *Value) int { return a.ID - b.ID }
	i := 0
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if n := storeChecked(v); n != 0 {
				args, want := v.Args, made[i]
				if anyOrder {
					args, want = slices.Clone(args), slices.Clone(want)
					slices.SortFunc(want[n:], byID)
					slices.SortFunc(args[n:], byID)
				}
				if !slices.Equal(args, want) || v.Epoch != epochs[i] {
					panic(fmt.Sprintf("ssa: %v's checks %v (%d), made afresh %v (%d)", v, made[i][n:], epochs[i], v.Args[n:], v.Epoch))
				}
				// The same checks, put back in the order Optimize made
				// them: a verify build compiles what an ordinary one does.
				copy(v.Args[n:], made[i][n:])
				i++
			}
		}
	}
}

// storeChecked is how many operands precede a store's checks: a store to
// a heap cell (OpPropWrite, OpElemStore, OpElemWrite); 0 for any other
// value. An element write of a number (OpElemWrite) natively writes only
// over a number, but what it leaves to Go (GoElemWrite) writes over any
// element and grows the array, moving its elements: with checks, it
// exits instead.
func storeChecked(v *Value) int {
	switch v.Op {
	case OpPropWrite:
		return 2
	case OpElemStore, OpElemWrite:
		return 3
	}
	return 0
}

// storeChecksAt is storeChecks with what is live across the stores.
func storeChecksAt(f *Func, stores []*Value, live [][]*Value) {
	a := newAliases(f)
	// added marks, by value ID, the checks the store being made has, as 1
	// plus its index: each is made once. hs are the holders, a kept one
	// -- its keep cell holds it, which no store writes -- ending a walk.
	var added []int
	var roots []*Value
	for i, s := range stores {
		if storeChecked(s) == 0 || len(live[i]) == 0 {
			continue
		}
		for _, c := range live[i] {
			if mayBeHeld(c.Shadow) {
				roots = f.appendValue(roots, c.Shadow)
			}
		}
	}
	var hs HolderSets
	if len(roots) != 0 {
		hs = newHolderSets(f, roots, true, nil)
	}
	for i, s := range stores {
		n := storeChecked(s)
		room := roomWrite(s)
		if room {
			// No check but the store's own yet.
			s.Epoch = 1
		}
		if n == 0 || len(live[i]) == 0 {
			continue
		}
		if added == nil {
			added = f.ints(f.nextID)
		}
		for _, c := range s.Args[n:] {
			if c.ID < len(added) {
				added[c.ID] = i + 1
			}
		}
		isElem := s.Op == OpElemStore || s.Op == OpElemWrite
		isProp := s.Op == OpPropWrite
		key := s.Key
		for _, c := range live[i] {
			sh := c.Shadow
			if isElem && a.mayElem(sh) || isProp && a.may(key, sh) {
				if !(sh.ID < len(added) && added[sh.ID] == i+1 || sh.ID >= len(added) && slices.Contains(s.Args[n:], sh)) {
					s.Args = f.appendValue(s.Args, sh)
					sh.Uses++
					if sh.ID < len(added) {
						added[sh.ID] = i + 1
					}
				}
			}
			if len(hs.at) == 0 {
				continue
			}
			// And the cells of the objects that hold it (Holder), which
			// the store checks where they are its operands' to check: one
			// found through a phi of cells, which no check can name past
			// the phi, makes the code unsafe -- keepAcrossStores keeps such
			// a value, but for where the keep cells ran out.
			for _, r := range hs.Of(sh) {
				rsh := r.Shadow
				if !(isElem && a.mayElem(rsh) || isProp && a.may(key, rsh)) {
					continue
				}
				if r.ViaPhi {
					f.Unsafe = "a store may write the cell of the object a value was read from, through a phi, with no keep cell left"
					continue
				}
				if !(rsh.ID < len(added) && added[rsh.ID] == i+1 || rsh.ID >= len(added) && slices.Contains(s.Args[n:], rsh)) {
					s.Args = f.appendValue(s.Args, rsh)
					rsh.Uses++
					if rsh.ID < len(added) {
						added[rsh.ID] = i + 1
					}
				}
			}
		}
		if room {
			roomChecks(a, s, n, live[i], hs)
		}
	}
}

// roomWrite reports whether s, a store, is a write one of whose additions
// Go may give the object room for (Value's RoomAdd, GoAddProp).
func roomWrite(s *Value) bool {
	if s.Op != OpPropWrite || s.Upvalue || s.Global || s.IC == nil {
		return false
	}
	if s.RoomAdd(s.IC.Add) {
		return true
	}
	return slices.ContainsFunc(s.IC.Adds, s.RoomAdd)
}

// roomChecks says whether s, the i'th store, a write roomWrite says may be
// given room, makes the call of Go that gives it (Epoch 1) or not (0): only
// where no reference live after it, of live, may have its pointer word in
// a property table's cell (mayTable), nor any cell of an object that holds
// one (Holder), which the call would move. Such references are not made
// the write's operands, which the call alone would compare: as operands
// they are live at the write in registers they need not have been in,
// and the code around every such write was allocated anew.
func roomChecks(a *aliases, s *Value, n int, live []*Value, hs HolderSets) {
	s.Epoch = 0
	for _, x := range s.Args[n:] {
		if a.mayTable(x) {
			return
		}
	}
	for _, c := range live {
		if a.mayTable(c.Shadow) {
			return
		}
		if len(hs.at) == 0 {
			continue
		}
		for _, r := range hs.Of(c.Shadow) {
			if a.mayTable(r.Shadow) {
				return
			}
		}
	}
	s.Epoch = 1
}

// aliases says which sources a property store may write: a property's cell
// read through the store's key, a global binding's of that name; through a
// phi, any of its arguments' -- and a keep's, while the collector marks,
// its value's own (OpKeep). Elements, frame slots and the context's cells
// are no property's, and a cell read through another key is another
// property's.
//
// What a phi or a keep may be is the cells it reaches through phis and
// keeps, which every query asks of the same way: so each has a summary of
// them (aliasSum), made once, and a query of it is a look at that, not a
// search. The summaries are found as Tarjan's algorithm finds a graph's
// strongly connected components: the phis of a loop reach each other, and
// have one summary, of every cell any of them reaches. A search for each
// query, its answers kept by phi and key, had been most of a compile of a
// function of many stores and loops: Typescript's compiler's took a quarter
// of its time with the JIT, most of it in the maps the answers were kept
// in.
type aliases struct {
	// assigned is the function's (Func's assigned).
	assigned []bool
	// sums are the summaries; of, by value ID, 1 plus the index of a phi's
	// or a keep's, once found, or 0.
	sums []aliasSum
	of   []int32
	// The search's state, by value ID: num is 1 plus the order a value was
	// met in, while it is searched; low the least its search reached; and
	// stack the values met whose components are not yet found.
	num, low []int32
	stack    []*Value
	next     int32
}

// aliasSum is what the cells a phi or a keep reaches through phis and keeps
// are: all, a cell any store may write; any, one a store of anyKey -- a
// call's -- may write, other than a call's result cell; anyCall, a call's
// result cell; elem, an element's cell; own, a captured local's of the
// code's own cells; prop, a property table's (mayTable); keys, the keys of the cells only
// stores of those keys write, sorted; calls, the IDs of the calls whose
// result cells they are, sorted, or every call's if allCalls.
type aliasSum struct {
	all, any, anyCall, elem, own, allCalls, prop bool
	keys                                         []uint32
	calls                                        []int32
}

// aliasSetLimit bounds a summary's sets: past it, a summary says any key,
// or any call, which only makes more checks and keeps.
const aliasSetLimit = 64

func newAliases(f *Func) *aliases {
	a := &f.scr().aliases
	for i := range a.sums {
		a.sums[i].keys, a.sums[i].calls = a.sums[i].keys[:0], a.sums[i].calls[:0]
	}
	a.sums = a.sums[:0]
	a.of, a.num, a.low = a.grow(a.of, f.nextID), a.grow(a.num, f.nextID), a.grow(a.low, f.nextID)
	clear(a.stack)
	a.stack, a.next = a.stack[:0], 0
	a.assigned = f.assigned
	return a
}

// grow is s cleared, at least n long.
func (a *aliases) grow(s []int32, n int) []int32 {
	if cap(s) < n {
		return make([]int32, n, n+n/2)
	}
	s = s[:n]
	clear(s)
	return s
}

// at makes the tables long enough for value ID id: values made since the
// summaries began, keeps among them.
func (a *aliases) at(id int) {
	if id < len(a.of) {
		return
	}
	n := max(id+1, 2*len(a.of))
	for _, t := range []*[]int32{&a.of, &a.num, &a.low} {
		*t = append(*t, make([]int32, n-len(*t))...)
	}
}

// sum is the summary of a phi or a keep, s.
func (a *aliases) sum(s *Value) *aliasSum {
	a.at(s.ID)
	if a.of[s.ID] == 0 {
		a.search(s)
	}
	return &a.sums[a.of[s.ID]-1]
}

// edges are the phis and keeps s reaches in one step, and its leaves: a
// phi's arguments, a keep's value's shadow.
func aliasEdges(s *Value) []*Value {
	if s.Op == OpKeep {
		if x := s.Args[0]; x.Shadow != nil {
			return []*Value{x.Shadow}
		}
		return nil
	}
	return s.Args
}

// search finds the summary of s's component, and those of the components
// it reaches (Tarjan).
func (a *aliases) search(s *Value) {
	a.next++
	a.num[s.ID], a.low[s.ID] = a.next, a.next
	a.stack = append(a.stack, s)
	for _, x := range aliasEdges(s) {
		if x.Op != OpPhi && x.Op != OpKeep {
			continue
		}
		a.at(x.ID)
		switch {
		case a.of[x.ID] != 0:
		case a.num[x.ID] == 0:
			a.search(x)
			a.low[s.ID] = min(a.low[s.ID], a.low[x.ID])
		default:
			// On the stack: in s's component.
			a.low[s.ID] = min(a.low[s.ID], a.num[x.ID])
		}
	}
	if a.low[s.ID] != a.num[s.ID] {
		return
	}
	// s is its component's first: the component is s and what is above it
	// on the stack, and its summary is all their leaves' and the summaries
	// of the components they reach.
	at := len(a.stack) - 1
	for a.stack[at] != s {
		at--
	}
	if len(a.sums) < cap(a.sums) {
		// The sets an earlier compile's summary here held, emptied.
		a.sums = a.sums[:len(a.sums)+1]
		old := &a.sums[len(a.sums)-1]
		*old = aliasSum{keys: old.keys[:0], calls: old.calls[:0]}
	} else {
		a.sums = append(a.sums, aliasSum{})
	}
	n := int32(len(a.sums))
	sum := &a.sums[n-1]
	for _, v := range a.stack[at:] {
		a.of[v.ID] = n
	}
	for _, v := range a.stack[at:] {
		for _, x := range aliasEdges(v) {
			if x.Op == OpPhi || x.Op == OpKeep {
				if m := a.of[x.ID]; m != n {
					a.merge(sum, &a.sums[m-1])
				}
				continue
			}
			a.leaf(sum, x)
		}
	}
	slices.Sort(sum.keys)
	sum.keys = slices.Compact(sum.keys)
	slices.Sort(sum.calls)
	sum.calls = slices.Compact(sum.calls)
	a.limit(sum)
	clear(a.stack[at:])
	a.stack = a.stack[:at]
}

// leaf adds to sum a cell, x, that is neither a phi nor a keep: as may,
// mayCall, mayOwnCell and mayElemCell answer of it.
func (a *aliases) leaf(sum *aliasSum, x *Value) {
	switch x.Op {
	case OpPropCell, OpHolderCell, OpGlobalCell, OpLexCell, OpBindingCell, OpStringProp:
		sum.any, sum.prop = true, true
		sum.keys = append(sum.keys, x.Key)
	case OpElemCell:
		sum.any, sum.elem = true, true
	case OpStringMethod, OpStringChar, OpCodeChar, OpCodeCharOr, OpTypeofCell, OpSubstringChar, OpStringAtOr, OpConstSource, OpConstCell, OpCursorCell:
	case OpCallCell, OpBigCell:
		// A call's result's cell, or a BigInt's box's: what writes it.
		sum.anyCall = true
		sum.calls = append(sum.calls, int32(x.Args[0].ID))
	case OpUpvalueCell:
		sum.any, sum.own = true, sum.own || x.Aux == 1
		sum.keys = append(sum.keys, upvalueKey)
	case OpLocalCell:
		sum.any = sum.any || x.Index < len(a.assigned) && a.assigned[x.Index]
		sum.keys = append(sum.keys, localKey(x.Index))
	default:
		sum.all, sum.elem = true, true
	}
	if len(sum.keys) > 2*aliasSetLimit || len(sum.calls) > 2*aliasSetLimit {
		a.limit(sum)
	}
}

// merge adds the summary from to sum.
func (a *aliases) merge(sum, from *aliasSum) {
	sum.all, sum.any, sum.anyCall = sum.all || from.all, sum.any || from.any, sum.anyCall || from.anyCall
	sum.elem, sum.own, sum.allCalls = sum.elem || from.elem, sum.own || from.own, sum.allCalls || from.allCalls
	sum.prop = sum.prop || from.prop
	sum.keys = append(sum.keys, from.keys...)
	sum.calls = append(sum.calls, from.calls...)
	if len(sum.keys) > 2*aliasSetLimit || len(sum.calls) > 2*aliasSetLimit {
		a.limit(sum)
	}
}

// limit keeps sum's sets within aliasSetLimit, or says any key or call.
func (a *aliases) limit(sum *aliasSum) {
	if len(sum.keys) > aliasSetLimit {
		slices.Sort(sum.keys)
		if sum.keys = slices.Compact(sum.keys); len(sum.keys) > aliasSetLimit {
			sum.all, sum.keys = true, sum.keys[:0]
		}
	}
	if len(sum.calls) > aliasSetLimit {
		slices.Sort(sum.calls)
		if sum.calls = slices.Compact(sum.calls); len(sum.calls) > aliasSetLimit {
			sum.allCalls, sum.calls = true, sum.calls[:0]
		}
	}
}

// hasCall reports whether sum's cells may be call's result cell.
func (sum *aliasSum) hasCall(call *Value) bool {
	if sum.allCalls {
		return sum.anyCall
	}
	_, ok := slices.BinarySearch(sum.calls, int32(call.ID))
	return ok
}

// anyKey is a call's key: a callee may write any property.
const anyKey = ^uint32(0)

// upvalueKey is the key of a store to a captured binding (OpPropWrite's
// Upvalue).
const upvalueKey = ^uint32(1)

// localKey is the key of a store to captured local slot, in its cell
// (OpLocalCell): its own, as no other store writes the frame's slot -- not
// a captured binding's, which is another frame's, or a box -- and a call
// may. One key for every local made each store to one check every value
// loaded from any of them: a function of sixty captured locals compiled to
// a hundred and forty kilobytes.
func localKey(slot int) uint32 { return ^uint32(2) - uint32(slot) }

// may reports whether a store through key may write the cell at s.
func (a *aliases) may(key uint32, s *Value) bool {
	switch s.Op {
	case OpPropCell, OpHolderCell, OpGlobalCell, OpLexCell, OpBindingCell, OpStringProp:
		return key == anyKey || s.Key == key
	case OpElemCell:
		// No property store writes an element; a call's callee may, or
		// pop it.
		return key == anyKey
	case OpStringMethod, OpStringChar, OpCodeChar, OpCodeCharOr, OpTypeofCell, OpSubstringChar, OpStringAtOr, OpConstSource, OpConstCell, OpCursorCell:
		return false
	case OpCallCell:
		// A call's result's keep cell, which no store writes: a call may
		// (mayCall).
		return key == anyKey
	case OpBigCell:
		// A BigInt's box's keep cell, which only it writes (mayOwnCell).
		return false
	case OpUpvalueCell:
		// A call may assign it, or an assignment to a captured binding,
		// any: two closures may capture one binding.
		return key == anyKey || key == upvalueKey
	case OpLocalCell:
		// A call writes one a closure assigns.
		return key == anyKey && s.Index < len(a.assigned) && a.assigned[s.Index] || key == localKey(s.Index)
	case OpKeep, OpPhi:
		sum := a.sum(s)
		if sum.all {
			return true
		}
		if key == anyKey {
			return sum.any || sum.anyCall
		}
		_, ok := slices.BinarySearch(sum.keys, key)
		return ok
	}
	return true
}

// mayTable reports whether the cell at s may be in a property table -- an
// object's values, in its allocation or in a table of its own -- which a
// call of Go that gives the object room moves (GoAddProp): a property's
// cell, a holder's, a global binding's, a primitive's prototype's; not an
// element's, a captured binding's or a local's, nor a cell of the code's
// own. Through a phi or a keep, any of the cells it reaches.
func (a *aliases) mayTable(s *Value) bool {
	switch s.Op {
	case OpPropCell, OpHolderCell, OpGlobalCell, OpLexCell, OpBindingCell, OpStringProp:
		return true
	case OpElemCell, OpUpvalueCell, OpLocalCell, OpCallCell, OpBigCell,
		OpStringMethod, OpStringChar, OpCodeChar, OpCodeCharOr, OpTypeofCell, OpSubstringChar, OpStringAtOr, OpConstSource, OpConstCell, OpCursorCell:
		return false
	case OpKeep, OpPhi:
		sum := a.sum(s)
		return sum.all || sum.prop
	}
	return true
}

// mayCall reports whether call, a call of any key, may write the cell at s:
// as may, but a call's result's keep cell is written by that call alone,
// none other -- each call has its own -- so that a value another call
// returned is kept across a call no more than one a property gave.
func (a *aliases) mayCall(call, s *Value) bool {
	switch s.Op {
	case OpCallCell:
		return s.Args[0] == call
	case OpKeep, OpPhi:
		sum := a.sum(s)
		return sum.all || sum.any || sum.hasCall(call)
	}
	return a.may(anyKey, s)
}

// mayOwnCell reports whether the cell at s may be the result cell of call,
// one that makes nothing but a pool's object (allocOnly): the one cell such
// a call writes, each time it is made, over the last result.
func (a *aliases) mayOwnCell(call, s *Value) bool {
	switch s.Op {
	case OpCallCell, OpBigCell:
		return s.Args[0] == call
	case OpKeep, OpPhi:
		return a.sum(s).hasCall(call)
	}
	return false
}

// mayElem reports whether a store to an element (OpElemStore) may write
// the cell at s: an element's, which any element store may be, whatever
// its array -- none but an element's, as a property store writes none.
func (a *aliases) mayElem(s *Value) bool {
	switch s.Op {
	case OpElemCell:
		return true
	case OpPropCell, OpHolderCell, OpGlobalCell, OpLexCell, OpBindingCell, OpStringProp, OpStringMethod, OpStringChar, OpCodeChar, OpCodeCharOr, OpTypeofCell, OpSubstringChar, OpStringAtOr, OpConstSource, OpConstCell, OpCursorCell,
		OpCallCell, OpBigCell, OpUpvalueCell, OpLocalCell:
		return false
	case OpKeep, OpPhi:
		sum := a.sum(s)
		return sum.all || sum.elem
	}
	return true
}

// mayElemCell reports whether the cell at s may be an element's, or the
// result cell of call, which pops an element or moves them (movesElements).
func (a *aliases) mayElemCell(call, s *Value) bool {
	switch s.Op {
	case OpCallCell:
		return s.Args[0] == call
	case OpKeep, OpPhi:
		sum := a.sum(s)
		return sum.elem || sum.hasCall(call)
	}
	return a.mayElem(s)
}

// mayClosedCell reports whether the cell at s may be one call, a scope's
// end, leaves (closesCells): a captured local's of the code's own, which it
// closes, or its result cell. The value stays in the cell, but the code
// holds the cell no longer: a value read from it, used past the scope, had
// its pointer word read from memory the collector had taken where no
// closure was left that captured it.
func (a *aliases) mayClosedCell(call, s *Value) bool {
	switch s.Op {
	case OpPropCell, OpHolderCell, OpElemCell, OpGlobalCell, OpLexCell, OpBindingCell, OpStringProp, OpStringMethod, OpStringChar, OpCodeChar, OpCodeCharOr, OpTypeofCell, OpSubstringChar, OpStringAtOr, OpConstSource, OpConstCell, OpCursorCell,
		OpBigCell, OpLocalCell:
		// A local in the frame's slot stays there: closing copies it.
		return false
	case OpCallCell:
		return s.Args[0] == call
	case OpUpvalueCell:
		// A captured binding's (Aux 0, 2, 3) its closure keeps.
		return s.Aux == 1 && call.Calls()[0].ClosesCell(s.Index)
	case OpKeep, OpPhi:
		sum := a.sum(s)
		return sum.all || sum.own || sum.hasCall(call)
	}
	return true
}

// Holder is the value whose object the cell at cell is in -- an element's
// cell, a property's, a cursor's, a captured binding's of the function
// called -- or nil where no value of the function
// holds it: a frame's slot, the context's cells, a binding's, a constant.
//
// A value read from a heap cell keeps its pointer word there, so its
// object must stay reachable while the value is used: the holder is, while
// its own pointer word stays where the collector sees it -- a frame's slot,
// while nothing is written over it: a native call's frame record, whose
// second word is a pointer word, lies past every value's slot (mir's
// recordBase); a keep cell,
// while it is live (mir's colorKeeps); another object's cell, while no
// store writes it (keep.go).
// A holder lost, its object is collected and the value's word read from
// memory the heap has freed: an exec's array read for its [0] while the
// next call's result took the array's keep cell, an o.p[0] read before
// o.p was written.
func (cell *Value) Holder() *Value {
	switch cell.Op {
	case OpElemCell, OpPropCell:
		if len(cell.Args) == 0 {
			// A property of a binding's or a global's object, which the
			// VM keeps.
			return nil
		}
		switch p := cell.Args[0]; p.Op {
		case OpObjectOf, OpArrayOf, OpIndexedOf:
			return p.Args[0]
		}
	case OpUpvalueCell:
		// A captured binding's of the function a call calls (Aux 3), whose
		// closure alone may hold the binding's cell once the call is over
		// and the function dropped: the function. Aux 2's closure the
		// site's feedback holds, Aux 0's the frame.
		if len(cell.Args) != 0 && cell.Args[0].Op == OpObjectOf {
			return cell.Args[0].Args[0]
		}
	case OpCursorCell:
		return cell.Args[0]
	}
	return nil
}

// A HolderRef is a holder's shadow (Holder): the cell its pointer word
// is in, found through a phi of cells if ViaPhi, a value of a block
// before the phi's, which need not dominate a use past it.
type HolderRef struct {
	Shadow *Value
	ViaPhi bool
}

// HolderSets are, by value ID, the shadows of the objects that hold the
// cell a value is -- its Holder's, and each that holds that one, and so
// on, as far as their pointer words are in cells; a phi of cells', its
// arguments' -- found once for the cells a pass asks about and what they
// reach, as a dataflow until none grows. A holder kept is not looked past
// (newHolderSets' stopKept): one kept, whose keep cell holds it, or one
// its caller keeps where it is made. Walked for
// each value live across each store or call, through every phi of cells
// each time, the holders had been most of a compile of zlib's (Octane)
// functions, whose phis of cells are many. Their tables are the
// function's scratch: a set lasts until the next is made.
type HolderSets struct {
	at   []int32
	sets [][]HolderRef
}

// newHolderSets finds the holder sets of the cells at roots, and of what
// they reach: a cell's holder's shadow, a phi of cells' arguments. Where
// stopKept, a holder kept (OpKept), or one own marks, ends a walk.
func newHolderSets(f *Func, roots []*Value, stopKept bool, own []bool) HolderSets {
	if len(roots) == 0 {
		return HolderSets{}
	}
	hasBackEdge, _, _ := holderBFS(f, roots, stopKept, own, false)
	return holderPropagate(f, hasBackEdge, stopKept, own)
}

// resetHolderAt is sc.holderAt all zero for n values, clearing only the
// entries the last walk wrote (holderIDs), or all of it where that walk
// did not finish (holderWalk) and its list is not whole.
func resetHolderAt(sc *scratch, n int) []int32 {
	if cap(sc.holderAt) < n {
		sc.holderAt = make([]int32, n, n+n/2)
		sc.holderIDs = sc.holderIDs[:0]
		return sc.holderAt
	}
	full := sc.holderAt[:cap(sc.holderAt)]
	if sc.holderWalk {
		clear(full)
	} else {
		for _, id := range sc.holderIDs {
			if int(id) < len(full) {
				full[id] = 0
			}
		}
	}
	sc.holderIDs = sc.holderIDs[:0]
	sc.holderAt = full[:n]
	return sc.holderAt
}

// holderBFS walks from roots, numbering what they reach in sc.holderAt,
// listing it in sc.holderVals and the IDs written in sc.holderIDs. It
// reports whether an edge goes to a value numbered no later than the one
// it leaves, which holderPropagate's dataflow then needs rounds for. Where
// collectWant, it marks in wantOwn each holder met that is not kept and
// whose pointer word is in a cell, and counts them: the holders a store
// may need to keep where they are made (keepAcrossStores).
func holderBFS(f *Func, roots []*Value, stopKept bool, own []bool, collectWant bool) (hasBackEdge bool, wantOwn []bool, wantCount int) {
	sc := f.scr()
	at := resetHolderAt(sc, f.nextID)
	sc.holderWalk = true
	vals := sc.holderVals[:0]
	ids := sc.holderIDs[:0]
	for _, r := range roots {
		if r == nil || r.ID >= len(at) || at[r.ID] != 0 || !(r.Op == OpPhi && r.Type == Source || r.Holder() != nil) {
			continue
		}
		vals = append(vals, r)
		at[r.ID] = int32(len(vals))
		ids = append(ids, int32(r.ID))
	}
	for i := 0; i < len(vals); i++ {
		f.HolderSteps++
		v := vals[i]
		if v.Op == OpPhi {
			for _, x := range v.Args {
				if x == nil || x.ID >= len(at) {
					continue
				}
				if idx := at[x.ID]; idx != 0 {
					if int(idx) <= i+1 {
						hasBackEdge = true
					}
					continue
				}
				if !(x.Op == OpPhi && x.Type == Source || x.Holder() != nil) {
					continue
				}
				vals = append(vals, x)
				at[x.ID] = int32(len(vals))
				ids = append(ids, int32(x.ID))
			}
			continue
		}
		h := v.Holder()
		if h.Shadow == nil {
			continue
		}
		if stopKept && (h.Op == OpKept || own != nil && h.ID < len(own) && own[h.ID]) {
			continue
		}
		if collectWant && h.ID < f.nextID {
			if wantOwn == nil {
				wantOwn = f.bools(f.nextID)
			}
			if !wantOwn[h.ID] {
				wantOwn[h.ID] = true
				wantCount++
			}
		}
		x := h.Shadow
		if x.ID >= len(at) {
			continue
		}
		if idx := at[x.ID]; idx != 0 {
			if int(idx) <= i+1 {
				hasBackEdge = true
			}
			continue
		}
		if !(x.Op == OpPhi && x.Type == Source || x.Holder() != nil) {
			continue
		}
		vals = append(vals, x)
		at[x.ID] = int32(len(vals))
		ids = append(ids, int32(x.ID))
	}
	sc.holderVals = vals
	sc.holderIDs = ids
	sc.holderWalk = false
	sc.holderUsed = max(sc.holderUsed, len(vals))
	return hasBackEdge, wantOwn, wantCount
}

// holderPropagate is the holder sets of what holderBFS walked, last first,
// as a dataflow until none grows: with no edge back (hasBackEdge), every
// value reaches only values after it, and one pass is the fixpoint.
func holderPropagate(f *Func, hasBackEdge bool, stopKept bool, own []bool) HolderSets {
	sc := f.scr()
	at := sc.holderAt
	vals := sc.holderVals
	if len(vals) == 0 {
		return HolderSets{}
	}
	sets := sc.holderSets[:0]
	for range vals {
		if len(sets) < cap(sets) {
			sets = sets[:len(sets)+1]
			sets[len(sets)-1] = sets[len(sets)-1][:0]
		} else {
			sets = append(sets, nil)
		}
	}
	sc.holderSets = sets
	hs := HolderSets{at, sets}
	for {
		grew := false
		for k := len(vals) - 1; k >= 0; k-- {
			f.HolderSteps++
			v := vals[k]
			if v.Op == OpPhi {
				for _, x := range v.Args {
					for _, r := range hs.Of(x) {
						f.HolderSteps++
						if addHolderRef(&sets[k], HolderRef{r.Shadow, true}) {
							grew = true
						}
					}
				}
				continue
			}
			h := v.Holder()
			if h.Shadow == nil || stopKept && (h.Op == OpKept || own != nil && h.ID < len(own) && own[h.ID]) {
				continue
			}
			if addHolderRef(&sets[k], HolderRef{h.Shadow, false}) {
				grew = true
			}
			for _, r := range hs.Of(h.Shadow) {
				f.HolderSteps++
				if addHolderRef(&sets[k], r) {
					grew = true
				}
			}
		}
		if !hasBackEdge || !grew {
			break
		}
	}
	return hs
}

// addHolderRef puts r in *dst, a direct way taking the place of one through
// a phi, and reports whether the set changed.
func addHolderRef(dst *[]HolderRef, r HolderRef) bool {
	s := *dst
	for i, x := range s {
		if x.Shadow == r.Shadow {
			if x.ViaPhi && !r.ViaPhi {
				s[i].ViaPhi = false
				return true
			}
			return false
		}
	}
	*dst = append(s, r)
	return true
}

// mayBeHeld reports whether the cell at shadow is in an object whose
// pointer word is in a cell (Holder), or may be, a phi of cells: whether
// its holder sets may have something.
func mayBeHeld(shadow *Value) bool {
	if shadow == nil {
		return false
	}
	if shadow.Op == OpPhi {
		if shadow.Type != Source {
			return false
		}
		// One of its cells held, or a phi of phis, which may be.
		for _, a := range shadow.Args {
			if a.Op == OpPhi || heldCell(a) {
				return true
			}
		}
		return false
	}
	return heldCell(shadow)
}

// heldCell reports whether x is a cell whose holder's pointer word is in
// a cell.
func heldCell(x *Value) bool {
	h := x.Holder()
	return h != nil && h.Shadow != nil
}

// Of is the holders' shadows of the cell at shadow, a value's shadow or a
// cell's address.
func (s HolderSets) Of(shadow *Value) []HolderRef {
	if shadow == nil || shadow.ID >= len(s.at) || s.at[shadow.ID] == 0 {
		return nil
	}
	return s.sets[s.at[shadow.ID]-1]
}

// exitsAfter reports whether v's own exit may be taken once v has run
// script, its state read then: v is a call Go makes (GoCall), or may make
// in place of a native one -- past the deepest context, of a function with
// no code -- which leaves the code at the call with the answer where it
// threw or where the code is invalid or due to be compiled again. What the
// state names is then live across the call, not only at it: for a value
// whose pointer word is read from a cell the callee wrote, the exit would
// put in the frame the whole value written there, where that is a
// reference, or else the number word alone, with no pointer. Every other
// operation's exit is taken before it has written anything: a guard's, a
// store's, a built-in's push or pop, a pool's object's, a call of Go that
// runs no script, which refuses what it does not do. So is that of a call
// with its frame left out (LeavesFrame), which Go never makes in its place;
// and a native callee that leaves its code has the caller's words found by
// what the call recorded before it ran (mir's callState).
func exitsAfter(v *Value) bool {
	if v.Op != OpCall || v.State == nil || len(v.Calls()) == 0 {
		return false
	}
	c := v.Calls()[0]
	if c.Go != 0 {
		return c.Go == GoCall
	}
	return !c.Literal && !c.Alloc && !c.Receiver && !c.Push && !c.Pop && !v.LeavesFrame()
}

// readAfter calls use with each value of v's state that v's exit after its
// callee ran (exitsAfter) may read: every slot's but those of its window
// the call consumes (Consumes), which nothing reads past the call.
func readAfter(v *Value, use func(*Value)) {
	window := v.Calls()[0].Window
	for i, x := range v.State.All() {
		if window != 0 && v.Consumes(i-(window-1)) {
			continue
		}
		use(x)
	}
}

// liveAcross is every property store, and for each the values with a
// shadow -- read from cells, and phis that may hold such -- used after it,
// or by the store itself once it has run what writes cells: a call's own
// exit after its callee ran (exitsAfter), and a call that reads its
// operands after script it runs (ReadsAfterScript). By bitsets over those
// values (liveBits), or by walks back from each one's uses (liveWalks),
// whichever costs less (liveAcrossSets).
func liveAcross(f *Func) ([]*Value, [][]*Value) {
	if verifyLiveness {
		// Each way, checked against the reference.
		refStores, refLive := liveAcrossRef(f)
		for _, how := range []int{liveByBits, liveByWalks} {
			stores, live := liveAcrossSets(f, how)
			if !slices.Equal(stores, refStores) {
				panic("ssa: liveAcross's stores differ from the reference's")
			}
			for i := range live {
				if !slices.Equal(live[i], refLive[i]) {
					panic(fmt.Sprintf("ssa: live across %v (%d): %v, the reference %v", stores[i], how, live[i], refLive[i]))
				}
			}
		}
	}
	return liveAcrossSets(f, liveByCost)
}

// How liveAcrossSets finds what is live: by what costs less, by bitsets
// (liveBits), by walks (liveWalks).
const (
	liveByCost = iota
	liveByBits
	liveByWalks
)

// liveUse is a use of one of liveAcrossSets' candidates: the block it is
// in, or, for a phi's argument (phi), the predecessor it comes from, at
// whose end it is used; and the candidate's next use's index plus one, or
// 0.
type liveUse struct {
	b    *Block
	next int32
	phi  bool
}

// liveNode is an entry of a block's list of the candidates live out of it
// (liveAcrossSets): the candidate, and the next entry's index plus one, or
// 0.
type liveNode struct {
	cand, next int32
}

// liveAcrossSets' marks of blocks, by block ID.
const (
	liveBlock = 1 << iota // a block of the Func's
	liveStore             // with a store in it
)

// liveAcrossSets is liveAcross, found how says. What it returns is the
// Func's scratch's, until it runs again.
func liveAcrossSets(f *Func, how int) ([]*Value, [][]*Value) {
	sc := f.scr()
	stores, cands := sc.liveStores[:0], sc.liveCands[:0]
	defer func() { sc.liveStores, sc.liveCands = stores[:0], cands[:0] }()
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			switch {
			case v.Op == OpPropWrite, v.Op == OpElemStore, v.Op == OpElemWrite, v.Op == OpCall && v.Calls() != nil, v.Op == OpBigBox:
				stores = append(stores, v)
			case v.Type == Tagged && v.Shadow != nil:
				// A kept value's too: while the collector marks, it is still
				// read from its cell (OpKeep).
				cands = append(cands, v)
			}
		}
	}
	live := sc.live[:0]
	for range stores {
		live = append(live, nil)
	}
	sc.live = live
	if len(stores) == 0 || len(cands) == 0 {
		return stores, live
	}
	nb, values := 0, 0
	for _, b := range f.Blocks {
		nb = max(nb, b.ID+1)
		values += len(b.Values)
	}
	// Bitsets over the candidates for every block cost their words, five
	// tables of them, cleared and walked to a fixed point; the walks from
	// each use cost the uses, each a block's and its predecessors' lists
	// followed, far more than a word's or-ing: the bitsets where their
	// words are no more than sixteen a value -- some 128 bytes, about what
	// each value takes itself -- the walks past that. At a word a value,
	// the walks had been taken for Typescript's larger functions, whose
	// optimize took 3% longer for them. Asked for the bitsets past that, as
	// liveAcross's check asks for both, the walks answer: the bitsets'
	// words are blocks by candidates, which the cost bounds here, and
	// TestJITLongCode's longest function's had been 1.3 GB.
	bits := 5*nb*((len(cands)+63)/64) <= 16*values
	if bits && how != liveByWalks {
		liveBits(f, sc, stores, cands, live, values)
	} else {
		liveWalks(f, sc, nb, stores, cands, live)
	}
	return stores, live
}

// liveBits is liveAcrossSets by bitsets over the candidates: each block's,
// live at its start and at its end, to a fixed point, then a walk back
// through each block with a store, from its end, past each value: its own
// value dies, what it uses lives. A frame state's candidates are its
// slots' nodes' (slots.go), each node's found once, as a bitset of the
// candidates in it and the nodes it has, which every state that has the
// node shares: read slot by slot, each state's slots had been read again
// for each state, each guard's and each value's of the walk back: 5% of
// Optimize's time over Octane's larger compiles. Their words, the nodes' by the
// candidates', are bounded as the blocks' are (liveAcrossSets), by the
// values; past that, the slots are read state by state.
func liveBits(f *Func, sc *scratch, stores, cands []*Value, live [][]*Value, values int) {
	nb := 0
	for _, b := range f.Blocks {
		nb = max(nb, b.ID+1)
	}
	cand := f.int32List(f.nextID)
	for k, c := range cands {
		cand[c.ID] = int32(k + 1)
	}
	w := (len(cands) + 63) / 64
	// By block ID: what it uses (before defining it, as SSA has it), what
	// it defines, what its successors' phis take from it, and what is live
	// at its start and at its end.
	sets := idTable(sc.liveWords, 5*nb*w+w)
	sc.liveWords = sets
	sets, cur := sets[:5*nb*w], sets[5*nb*w:]
	use, def, phiOut, in, out := sets[:nb*w], sets[nb*w:2*nb*w], sets[2*nb*w:3*nb*w], sets[3*nb*w:4*nb*w], sets[4*nb*w:]
	row := func(s []uint64, b *Block) []uint64 { return s[b.ID*w : (b.ID+1)*w] }
	add := func(s []uint64, v *Value) {
		if v != nil && v.ID < len(cand) {
			if k := cand[v.ID]; k != 0 {
				k--
				s[k/64] |= 1 << (k % 64)
			}
		}
	}
	// nodeAt is, by node ID, where a node's bitset is in nodeWords, plus
	// one, 0 for one not found yet.
	var nodeAt []int32
	nodeWords := sc.liveNodeWords[:0]
	memo := int(f.nextNode)*w <= 16*values
	if memo {
		nodeAt = idTable(sc.liveNodeAt, int(f.nextNode))
		sc.liveNodeAt = nodeAt
	}
	var nodeBits func(nd *slotNode, h int) int
	// Of 64 candidates or fewer (w 1) a set is one word, which the walks
	// below hold as a value, not a row of a table: the same walks.
	if w == 1 {
		nodeBits = func(nd *slotNode, h int) int {
			if at := nodeAt[nd.id]; at != 0 {
				return int(at - 1)
			}
			var mask uint64
			if h == 0 {
				for _, v := range nd.vals {
					if v != nil && v.ID < len(cand) {
						if k := cand[v.ID]; k != 0 {
							mask |= 1 << (k - 1)
						}
					}
				}
			} else {
				for _, kid := range nd.kids {
					mask |= nodeWords[nodeBits(kid, h-1)]
				}
			}
			at := len(nodeWords)
			nodeWords = append(nodeWords, mask)
			nodeAt[nd.id] = int32(at + 1)
			return at
		}
	} else {
		nodeBits = func(nd *slotNode, h int) int {
			if at := nodeAt[nd.id]; at != 0 {
				return int(at - 1)
			}
			at := len(nodeWords)
			nodeWords = slices.Grow(nodeWords, w)
			nodeWords = nodeWords[:at+w]
			clear(nodeWords[at:])
			if h == 0 {
				for _, v := range nd.vals {
					add(nodeWords[at:at+w], v)
				}
			} else {
				for _, kid := range nd.kids {
					k := nodeBits(kid, h-1)
					for j := range w {
						nodeWords[at+j] |= nodeWords[k+j]
					}
				}
			}
			nodeAt[nd.id] = int32(at + 1)
			return at
		}
	}
	states := func(s []uint64, st *FrameState) {
		switch {
		case st == nil || st.slots == nil:
		case memo:
			at := nodeBits(st.slots, st.height)
			for j, x := range nodeWords[at : at+w] {
				s[j] |= x
			}
		default:
			for _, x := range st.All() {
				add(s, x)
			}
		}
	}
	// Each block's uses, definitions and phis' arguments.
	if w == 1 {
		for _, b := range f.Blocks {
			var u0, d0 uint64
			if st := b.Header; st != nil && st.slots != nil {
				if memo {
					u0 |= nodeWords[nodeBits(st.slots, st.height)]
				} else {
					for _, x := range st.All() {
						if x != nil && x.ID < len(cand) {
							if k := cand[x.ID]; k != 0 {
								u0 |= 1 << (k - 1)
							}
						}
					}
				}
			}
			var last *FrameState
			for _, v := range b.Values {
				if k := cand[v.ID]; k != 0 {
					d0 |= 1 << (k - 1)
				}
				if v.Op == OpPhi {
					// A phi's argument is used at the end of its predecessor.
					for j, a := range v.Args {
						if k := cand[a.ID]; k != 0 {
							phiOut[b.Preds[j].ID] |= 1 << (k - 1)
						}
					}
					continue
				}
				for _, a := range v.Args {
					if k := cand[a.ID]; k != 0 {
						u0 |= 1 << (k - 1)
					}
				}
				// The guards of an instruction share its state, added once.
				if v.State != last {
					last = v.State
					if last != nil && last.slots != nil {
						if memo {
							u0 |= nodeWords[nodeBits(last.slots, last.height)]
						} else {
							for _, x := range last.All() {
								if x != nil && x.ID < len(cand) {
									if k := cand[x.ID]; k != 0 {
										u0 |= 1 << (k - 1)
									}
								}
							}
						}
					}
				}
			}
			if c := b.Control; c != nil && c.ID < len(cand) {
				if k := cand[c.ID]; k != 0 {
					u0 |= 1 << (k - 1)
				}
			}
			if st := b.State; st != nil && st.slots != nil {
				if memo {
					u0 |= nodeWords[nodeBits(st.slots, st.height)]
				} else {
					for _, x := range st.All() {
						if x != nil && x.ID < len(cand) {
							if k := cand[x.ID]; k != 0 {
								u0 |= 1 << (k - 1)
							}
						}
					}
				}
			}
			use[b.ID], def[b.ID] = u0, d0
		}
	} else {
		for _, b := range f.Blocks {
			u, d := row(use, b), row(def, b)
			if b.Header != nil {
				states(u, b.Header)
			}
			var last *FrameState
			for _, v := range b.Values {
				add(d, v)
				if v.Op == OpPhi {
					// A phi's argument is used at the end of its predecessor.
					for j, a := range v.Args {
						add(row(phiOut, b.Preds[j]), a)
					}
					continue
				}
				for _, a := range v.Args {
					add(u, a)
				}
				// The guards of an instruction share its state, added once.
				if v.State != last {
					states(u, v.State)
					last = v.State
				}
			}
			add(u, b.Control)
			states(u, b.State)
		}
	}
	// The blocks are in reverse post-order: backward, a loop takes a
	// second round or so.
	if w == 1 {
		for changed := true; changed; {
			changed = false
			for i := len(f.Blocks) - 1; i >= 0; i-- {
				b := f.Blocks[i]
				id := b.ID
				x := phiOut[id]
				for _, s := range b.Succs {
					x |= in[s.ID]
				}
				out[id] = x
				if y := (use[id] | x) &^ def[id]; y != in[id] {
					in[id], changed = y, true
				}
			}
		}
	} else {
		for changed := true; changed; {
			changed = false
			for i := len(f.Blocks) - 1; i >= 0; i-- {
				b := f.Blocks[i]
				o, n, u, d, p := row(out, b), row(in, b), row(use, b), row(def, b), row(phiOut, b)
				for j := range o {
					x := p[j]
					for _, s := range b.Succs {
						x |= in[s.ID*w+j]
					}
					o[j] = x
					if y := (u[j] | x) &^ d[j]; y != n[j] {
						n[j], changed = y, true
					}
				}
			}
		}
	}
	// Back through each block with a store: what is live after each value,
	// each store's in one list, from liveFrom[i] on.
	flat, from := sc.liveFlat[:0], sc.liveFrom[:0]
	for range stores {
		from = append(from, 0)
	}
	k := 0
	for _, b := range f.Blocks {
		first := k
		for k < len(stores) && stores[k].Block == b {
			k++
		}
		if first == k {
			continue
		}
		copy(cur, row(out, b))
		add(cur, b.Control)
		states(cur, b.State)
		next := k - 1
		// A state is added once, as the guards of an instruction share
		// it, until a candidate's definition takes a bit out of cur: added
		// again before then, it would add nothing.
		last := b.State
		for i := len(b.Values) - 1; i >= 0 && next >= first; i-- {
			v := b.Values[i]
			if v == stores[next] {
				if exitsAfter(v) {
					readAfter(v, func(x *Value) { add(cur, x) })
				}
				if ReadsAfterScript(v) {
					for _, a := range v.Args {
						add(cur, a)
					}
				}
				from[next] = len(flat)
				for j, x := range cur {
					for x != 0 {
						bit := bits.TrailingZeros64(x)
						x &= x - 1
						flat = append(flat, cands[j*64+bit])
					}
				}
				live[next] = flat[from[next]:len(flat):len(flat)]
				next--
			}
			if v.ID < len(cand) && cand[v.ID] != 0 {
				c := cand[v.ID] - 1
				cur[c/64] &^= 1 << (c % 64)
				last = nil
			}
			if v.Op != OpPhi {
				for _, a := range v.Args {
					add(cur, a)
				}
				if v.State != last {
					states(cur, v.State)
					last = v.State
				}
			}
		}
	}
	sc.liveFlat, sc.liveFrom = flat[:0], from[:0]
	sc.liveNodeWords = nodeWords[:0]
}

// liveWalks is liveAcrossSets by walks back from each candidate's uses:
// what is live out of each block with a store found so, then the walk back
// through each such block that liveBits makes.
func liveWalks(f *Func, sc *scratch, nb int, stores, cands []*Value, live [][]*Value) {
	cand := idTable(sc.liveCand, f.nextID)
	sc.liveCand = cand
	for k, c := range cands {
		cand[c.ID] = int32(k + 1)
	}
	flags := idTable(sc.liveFlags, nb)
	sc.liveFlags = flags
	for _, b := range f.Blocks {
		flags[b.ID] = liveBlock
	}
	for _, v := range stores {
		flags[v.Block.ID] |= liveStore
	}
	// Each candidate's uses, by the block each is in -- a phi's argument by
	// the predecessor it comes from: a list by candidate, from uses[at[k]-1]
	// through each one's next.
	at := idTable(sc.liveAt, len(cands))
	sc.liveAt = at
	uses := sc.liveUses[:0]
	for _, b := range f.Blocks {
		if st := b.Header; st != nil {
			for _, x := range st.All() {
				if x.ID < len(cand) && cand[x.ID] != 0 {
					k := cand[x.ID] - 1
					uses = append(uses, liveUse{b, at[k], false})
					at[k] = int32(len(uses))
				}
			}
		}
		var last *FrameState
		for _, v := range b.Values {
			if v.Op == OpPhi {
				for j, a := range v.Args {
					if a != nil && a.ID < len(cand) && cand[a.ID] != 0 {
						k := cand[a.ID] - 1
						uses = append(uses, liveUse{b.Preds[j], at[k], true})
						at[k] = int32(len(uses))
					}
				}
				continue
			}
			for _, a := range v.Args {
				if a != nil && a.ID < len(cand) && cand[a.ID] != 0 {
					k := cand[a.ID] - 1
					uses = append(uses, liveUse{b, at[k], false})
					at[k] = int32(len(uses))
				}
			}
			// The guards of an instruction share its state, met once.
			if st := v.State; st != last && st != nil {
				last = st
				for _, x := range st.All() {
					if x.ID < len(cand) && cand[x.ID] != 0 {
						k := cand[x.ID] - 1
						uses = append(uses, liveUse{b, at[k], false})
						at[k] = int32(len(uses))
					}
				}
			}
		}
		if x := b.Control; x != nil && x.ID < len(cand) && cand[x.ID] != 0 {
			k := cand[x.ID] - 1
			uses = append(uses, liveUse{b, at[k], false})
			at[k] = int32(len(uses))
		}
		if st := b.State; st != nil {
			for _, x := range st.All() {
				if x.ID < len(cand) && cand[x.ID] != 0 {
					k := cand[x.ID] - 1
					uses = append(uses, liveUse{b, at[k], false})
					at[k] = int32(len(uses))
				}
			}
		}
	}
	// Each candidate is live into a block from which a use of it is reached
	// without passing its definition, and out of each predecessor of such a
	// block, and out of the block a phi's argument of it comes from: found
	// from each use backwards through the predecessors, a block once for
	// each candidate (in and out, 1 plus the candidate it was last found
	// live into or out of), as V8's and the backend's liveness is, rather
	// than by bitsets over every candidate for every block -- which for
	// Mandreel's initPhysics, 4,718 blocks and tens of thousands of
	// candidates, were 24 MB, cleared and walked to a fixed point. A block
	// with a store keeps the list of those live out of it (head, nodes).
	in, out, head := idTable(sc.liveIn, nb), idTable(sc.liveOut, nb), idTable(sc.liveHead, nb)
	sc.liveIn, sc.liveOut, sc.liveHead = in, out, head
	nodes, stack := sc.liveNodes[:0], sc.liveStack[:0]
	for k, c := range cands {
		mark, def := int32(k+1), c.Block
		for i := at[k]; i != 0; {
			u := &uses[i-1]
			i = u.next
			b := u.b
			if b.ID >= nb || flags[b.ID]&liveBlock == 0 {
				continue
			}
			if u.phi && out[b.ID] != mark {
				out[b.ID] = mark
				if flags[b.ID]&liveStore != 0 {
					nodes = append(nodes, liveNode{int32(k), head[b.ID]})
					head[b.ID] = int32(len(nodes))
				}
			}
			if b != def && in[b.ID] != mark {
				in[b.ID] = mark
				stack = append(stack, b)
			}
		}
		for len(stack) > 0 {
			s := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, p := range s.Preds {
				if p.ID >= nb || flags[p.ID]&liveBlock == 0 {
					continue
				}
				if out[p.ID] != mark {
					out[p.ID] = mark
					if flags[p.ID]&liveStore != 0 {
						nodes = append(nodes, liveNode{int32(k), head[p.ID]})
						head[p.ID] = int32(len(nodes))
					}
				}
				if p != def && in[p.ID] != mark {
					in[p.ID] = mark
					stack = append(stack, p)
				}
			}
		}
	}
	sc.liveUses, sc.liveNodes, sc.liveStack = uses[:0], nodes[:0], stack[:0]
	// Back through each block with a store, from what is live out of it:
	// what is live after each value, each store's in one list, from
	// liveFrom[i] on, in the candidates' order. A candidate is in the walk's
	// set while its mark (cur) is the block's walk's (gen), and is in the
	// walk's list (members) once (listed).
	cur, listed := idTable(sc.liveCur, len(cands)), idTable(sc.liveListed, len(cands))
	sc.liveCur, sc.liveListed = cur, listed
	members, emit := sc.liveMembers[:0], sc.liveEmit[:0]
	gen := int32(0)
	add := func(v *Value) {
		if v != nil && v.ID < len(cand) && cand[v.ID] != 0 {
			c := cand[v.ID] - 1
			cur[c] = gen
			if listed[c] != gen {
				listed[c] = gen
				members = append(members, c)
			}
		}
	}
	flat, from := sc.liveFlat[:0], sc.liveFrom[:0]
	for range stores {
		from = append(from, 0)
	}
	k := 0
	for _, b := range f.Blocks {
		first := k
		for k < len(stores) && stores[k].Block == b {
			k++
		}
		if first == k {
			continue
		}
		gen++
		members = members[:0]
		for n := head[b.ID]; n != 0; n = nodes[n-1].next {
			add(cands[nodes[n-1].cand])
		}
		add(b.Control)
		if st := b.State; st != nil {
			for _, x := range st.All() {
				add(x)
			}
		}
		next := k - 1
		for i := len(b.Values) - 1; i >= 0 && next >= first; i-- {
			v := b.Values[i]
			if v == stores[next] {
				if exitsAfter(v) {
					readAfter(v, add)
				}
				if ReadsAfterScript(v) {
					for _, a := range v.Args {
						add(a)
					}
				}
				from[next] = len(flat)
				emit = emit[:0]
				for _, c := range members {
					if cur[c] == gen {
						emit = append(emit, c)
					}
				}
				slices.Sort(emit)
				for _, c := range emit {
					flat = append(flat, cands[c])
				}
				live[next] = flat[from[next]:len(flat):len(flat)]
				next--
			}
			if v.ID < len(cand) && cand[v.ID] != 0 {
				cur[cand[v.ID]-1] = 0
			}
			if v.Op != OpPhi {
				for _, a := range v.Args {
					add(a)
				}
				if st := v.State; st != nil {
					for _, x := range st.All() {
						add(x)
					}
				}
			}
		}
	}
	sc.liveMembers, sc.liveEmit = members[:0], emit[:0]
	sc.liveFlat, sc.liveFrom = flat[:0], from[:0]
}

// clearStoreChecks drops the stores' checks, for storeChecks to remake.
func clearStoreChecks(f *Func) {
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if n := storeChecked(v); n != 0 {
				for _, a := range v.Args[n:] {
					a.Uses--
				}
				v.Args = v.Args[:n]
				if v.Op == OpPropWrite {
					v.Epoch = 0
				}
			}
		}
	}
}

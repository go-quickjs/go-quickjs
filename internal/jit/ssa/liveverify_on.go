//go:build quickjs_verify

package ssa

import "fmt"

// verifyLiveness is set by the quickjs_verify build tag: each liveAcross
// is checked against liveAcrossRef, the per-value liveness it replaced.
const verifyLiveness = true

// liveAcrossRef is liveAcross as it was first written, per candidate:
// the reference the bitset liveness is checked against. It is every property store, and for each the values with a
// shadow -- read from cells, and phis that may hold such -- used after it.
// A use is after a store where it is met past the store, or where the
// store itself makes it once it has run what writes the cells
// (exitReadsRef).
func liveAcrossRef(f *Func) ([]*Value, [][]*Value) {
	var stores, cands []*Value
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
	return stores, liveAfterRef(f, stores, cands, nil)
}

// liveAfterRef is, for each of points, the candidates live after it: used
// after it, where reads, if not nil, says an operand's use reads its value
// (an operand of user, its i'th).
//
// A place in a block is twice a value's index, and one more past what the
// value does: where a call's exit reads its state once the callee has run
// (exitReadsRef).
//
// It takes the candidates one at a time, each from its uses back to where
// it is defined, with marks by block stamped with the candidate's number
// rather than a table of every candidate by every block: TestJITLongCode's
// longest function has 45,880 candidates and 46,000 blocks, whose tables
// had asked for 17 GB, where the function itself takes some hundreds of
// megabytes. Its memory is the blocks', the values' and the points', and
// what it returns; its time is each candidate's uses, the blocks it is
// live through and the points in them.
func liveAfterRef(f *Func, points, cands []*Value, reads func(user *Value, i int) bool) [][]*Value {
	stores := points
	live := make([][]*Value, len(stores))
	if len(stores) == 0 || len(cands) == 0 {
		return live
	}
	nb := 0
	for _, b := range f.Blocks {
		nb = max(nb, b.ID+1)
	}
	pos, cand := make([]int, f.nextID), make([]int, f.nextID)
	for _, b := range f.Blocks {
		for i, v := range b.Values {
			pos[v.ID] = 2 * i
		}
	}
	for k, c := range cands {
		cand[c.ID] = k + 1
	}
	// The points in each block, in their order there: a list by block ID
	// (first), each point's next in its block (next), plus one, or 0.
	first, next := make([]int, nb), make([]int, len(stores))
	for i := len(stores) - 1; i >= 0; i-- {
		b := stores[i].Block.ID
		next[i], first[b] = first[b], i+1
	}
	// Each candidate's uses: the block, and the place in it -- a value's,
	// twice the block's length for its end, -1 for its header -- or, for a
	// phi's argument, the predecessor it is used at the end of (end).
	type use struct {
		b        *Block
		at, next int
		end      bool
	}
	uses := []use{{}}
	head := make([]int, len(cands))
	add := func(a *Value, b *Block, at int, end bool) {
		if a != nil && a.ID < len(cand) && cand[a.ID] != 0 {
			k := cand[a.ID] - 1
			uses = append(uses, use{b: b, at: at, end: end, next: head[k]})
			head[k] = len(uses) - 1
		}
	}
	for _, b := range f.Blocks {
		if b.Header != nil {
			for _, s := range b.Header.All() {
				add(s, b, -1, false)
			}
		}
		for i, v := range b.Values {
			if v.Op == OpPhi {
				// A phi's argument is used at the end of its predecessor.
				for j, a := range v.Args {
					add(a, b.Preds[j], 0, true)
				}
				continue
			}
			at := 2 * i
			if ReadsAfterScript(v) {
				at++
			}
			for j, a := range v.Args {
				if reads == nil || reads(v, j) {
					add(a, b, at, false)
				}
			}
			if v.State != nil {
				ran := exitReadsRef(v)
				for k, s := range v.State.All() {
					at := 2 * i
					if ran && !windowDeadRef(v, k) {
						at++
					}
					add(s, b, at, false)
				}
			}
		}
		if b.Control != nil {
			add(b.Control, b, 2*len(b.Values), false)
		}
		if b.State != nil {
			for _, s := range b.State.All() {
				add(s, b, 2*len(b.Values), false)
			}
		}
	}
	// By block ID, stamped with the candidate's number plus one: the last
	// place in the block that uses it (last, at lastAt), whether it is live
	// at the block's end (out), and whether the block is listed (listed).
	last, lastAt, out, listed := make([]int, nb), make([]int, nb), make([]int, nb), make([]int, nb)
	var touched, work []*Block
	for k, c := range cands {
		e := k + 1
		touched = touched[:0]
		list := func(b *Block) {
			if listed[b.ID] != e {
				listed[b.ID] = e
				touched = append(touched, b)
			}
		}
		for u := head[k]; u != 0; u = uses[u].next {
			x := &uses[u]
			if x.end {
				out[x.b.ID] = e
			} else if last[x.b.ID] != e {
				last[x.b.ID], lastAt[x.b.ID] = e, x.at
			} else {
				lastAt[x.b.ID] = max(lastAt[x.b.ID], x.at)
			}
			list(x.b)
		}
		// A candidate is live at the end of a block if it is live at the
		// start of a successor: anywhere but where it is defined, if that
		// uses it or it is live at that one's end.
		liveIn := func(b *Block) bool { return b != c.Block && (last[b.ID] == e || out[b.ID] == e) }
		work = work[:0]
		for _, b := range touched {
			if liveIn(b) {
				work = append(work, b)
			}
		}
		for len(work) > 0 {
			b := work[len(work)-1]
			work = work[:len(work)-1]
			for _, p := range b.Preds {
				if out[p.ID] != e {
					out[p.ID] = e
					list(p)
					if liveIn(p) {
						work = append(work, p)
					}
				}
			}
		}
		for _, b := range touched {
			for i := first[b.ID]; i != 0; i = next[i-1] {
				s := stores[i-1]
				at := pos[s.ID]
				if c.Block == b && pos[c.ID] > at {
					continue // defined after it
				}
				if out[b.ID] != e && (last[b.ID] != e || lastAt[b.ID] <= at) {
					continue // dead after it
				}
				live[i-1] = append(live[i-1], c)
			}
		}
	}
	return live
}

// exitReadsRef reports whether v may leave the code with its own state once
// it has run script: the rule liveAcross is checked by, each operation Go
// makes decided by name, so that a new one is.
//
// Go leaves the code after a call it made (GoCall) that threw, that the
// runtime stopped in, or after which the code is invalid or to be compiled
// again (the VM's regPending). A call of a function's code Go makes where
// native code does not, as a GoCall; the calls below that make or move
// objects in place leave before they write. Every other call of Go does what
// it is asked, running no script, or refuses it with nothing done, and the
// code leaves only where it is refused:
//
//   - an operator, a string's making or search, a new array, an index or a
//     key read (GoAdd to GoNewArray, GoIndex, GoHas) take primitives and
//     plain objects alone: no key or operand an object converts, no accessor,
//     no proxy;
//   - GoLeaf asks the built-in's check first, which refuses what would
//     convert an operand by a call, reach a proxy or throw; what still fails
//     past it, a match out of its budget, has written nothing;
//   - GoKeyedWrite and GoDelete find the property first, and refuse an
//     accessor, a proxy, a key that is an object, and what is not to be
//     written or deleted;
//   - GoHost makes new.target, a rest parameter's array or the arguments
//     object of the frame's own arguments, and refuses any other instruction;
//     GoArgument reads one of them;
//   - GoClosure, GoClose and GoCells make or close the frame's cells;
//   - GoAwait reads the value a promise of the realm's own is fulfilled with,
//     its constructor a data property, or refuses: the frame suspends at the
//     exit, not in the call;
//   - GoIterResult makes an object.
//
// What calls Go but is no OpCall -- a math function, a refill of
// Math.random's numbers, whose source may not enter the runtime -- runs none
// either.
func exitReadsRef(v *Value) bool {
	if v.Op != OpCall || len(v.Calls()) == 0 {
		return false
	}
	switch c := v.Calls()[0]; c.Go {
	case 0:
		inPlace := c.Literal || c.Alloc || c.Receiver || c.Push || c.Pop
		// Left out, its frame is none Go could make the call from: each
		// way it is not made natively leaves before it.
		return !inPlace && !v.LeavesFrame()
	case GoCall:
		return true
	case GoAdd, GoAppend, GoArith, GoCompare, GoConcat, GoBigString, GoIndexOf, GoNewArray, GoLeaf,
		GoIndex, GoHas, GoKeyedWrite, GoDelete, GoDeleteStrict,
		GoClosure, GoClose, GoCells, GoArgument, GoHost, GoAwait, GoIterResult:
		return false
	default:
		panic(fmt.Sprintf("ssa: whether %v leaves after it has run is not decided for Go's operation %d", v, c.Go))
	}
}

// windowDeadRef reports whether slot k of call v's state is a register of
// its window nothing reads past it (InlineCache's Consumed, whose bits
// count from the window's first).
func windowDeadRef(v *Value, k int) bool {
	first := v.Calls()[0].Window - 1
	return first >= 0 && k >= first && k < first+64 && v.IC.Consumed>>(k-first)&1 != 0
}

// checkCallStates panics where a call that may leave with its own state
// once it has run script (exitReadsRef) has a value there whose pointer
// word its exit would read from a cell the call may write: one neither
// kept nor in a cell nothing writes. It holds of the function whatever
// found its keeps.
//
// Nor may the call write the cell that holds the object such a cell is in
// (Holder), found as the keeps are, which would let the collector take the
// object, and the word with it.
func checkCallStates(f *Func) {
	// The compile's count of its work is not the check's.
	defer func(steps int) { f.HolderSteps = steps }(f.HolderSteps)
	a := newAliases(f)
	var roots []*Value
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Type == Tagged && v.Shadow != nil {
				roots = append(roots, v.Shadow)
			}
		}
	}
	hs := newHolderSets(f, roots, true, nil)
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.State == nil || !exitReadsRef(v) {
				continue
			}
			for k, x := range v.State.All() {
				if x.Type != Tagged || windowDeadRef(v, k) {
					continue
				}
				seen := map[*Value]bool{}
				var check func(s *Value)
				check = func(s *Value) {
					if s == nil || seen[s] || s.Op == OpKeep {
						// A keep's cell no callee writes.
						return
					}
					seen[s] = true
					if s.Op == OpPhi {
						for _, y := range s.Args {
							check(y)
						}
						return
					}
					if a.storeMay(v, storeKey(v), s) {
						panic(fmt.Sprintf("ssa: %v may write %v, which its exit reads slot %d's %v from after it", v, s, k, x))
					}
				}
				check(x.Shadow)
				if x.Op == OpKept {
					continue
				}
				for _, h := range hs.Of(x.Shadow) {
					if a.storeMay(v, storeKey(v), h.Shadow) {
						panic(fmt.Sprintf("ssa: %v may write %v, which holds slot %d's %v its exit reads after it", v, h.Shadow, k, x))
					}
				}
			}
		}
	}
}

// checkKeeps panics where a keep writes a keep cell that a value used
// after it may hold its pointer word in, through its shadow: a phi of a
// kept value, carried round a loop to the value's keep, not kept itself
// (keepPhis). A keep's own value, read by its ref before, and a copy's,
// whose number word alone it takes, are no reads of the pointer word.
func checkKeeps(f *Func) {
	var keeps, cands []*Value
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			switch {
			case v.Op == OpKeep:
				keeps = append(keeps, v)
			case v.Type == Tagged && v.Shadow != nil:
				cands = append(cands, v)
			}
		}
	}
	reads := func(user *Value, i int) bool {
		return !(user.Op == OpKept && i == 1 || user.Op == OpKeep && i == 0 && len(user.Args) == 2)
	}
	live := liveAfterRef(f, keeps, cands, reads)
	for i, k := range keeps {
		for _, c := range live[i] {
			seen := map[*Value]bool{}
			var holds func(s *Value) bool
			holds = func(s *Value) bool {
				if s == nil || seen[s] {
					return false
				}
				seen[s] = true
				switch s.Op {
				case OpKeep:
					return s.Index == k.Index
				case OpPhi:
					for _, a := range s.Args {
						if holds(a) {
							return true
						}
					}
				}
				return false
			}
			if holds(c.Shadow) {
				panic(fmt.Sprintf("ssa: %v keeps into cell %d, where %v, used after it, may hold its pointer word", k, k.Index, c))
			}
		}
	}
}

// checkShadows panics unless every phi that needs a shadow has the one
// shadowMerges would make it: of its operands' shadows, or of their slots
// as constants in the predecessors they come from (mendShadows).
func checkShadows(f *Func) {
	origin := origins(f)
	need := map[*Value]bool{}
	var walk func(v *Value)
	walk = func(v *Value) {
		if v.Op != OpPhi || need[v] || origin.At(v) == OriginScalar {
			return
		}
		need[v] = true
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
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if !need[v] {
				continue
			}
			if v.Shadow == nil || v.Shadow.Op != OpPhi || len(v.Shadow.Args) != len(v.Args) {
				panic(fmt.Sprintf("ssa: %v needs a shadow, has %v", v, v.Shadow))
			}
			for i, a := range v.Args {
				s := v.Shadow.Args[i]
				k := -1
				if o := origin.At(a); o >= 0 {
					k = o
				}
				ok := a.Shadow != nil && s == a.Shadow || a.Shadow == nil && s.Op == OpConstSource && s.Aux == k && s.Block == b.Preds[i]
				if !ok {
					panic(fmt.Sprintf("ssa: %v's shadow takes %v for %v, whose shadow is %v", v, s, a, a.Shadow))
				}
			}
		}
	}
}

// checkUnmade panics where optimized code reads the template of a closure
// it does not make (Func's Unmade and Called), which is no value of the
// program's: only frame states may name it, from which Go makes the
// closure (unmadeUse).
func checkUnmade(f *Func) {
	if v := f.unmadeUse(f.unmade); v != nil {
		panic(fmt.Sprintf("ssa: %v reads a closure the code does not make", v))
	}
}

// checkSlotStores panics where a value's pointer word lies in a slot of the
// frame that the code writes -- a parameter's (storeHome), a captured
// local's without a cell of its own (storeCaptured): a slot's own load, or
// a phi of nothing else, reads it there whenever it is used, after the
// write too. Such a slot is read as a cell (OpLocalCell), whose stores the
// keeps know. A header's state alone may name the load: an entry's, whose
// exits leave the slot as it is.
func checkSlotStores(f *Func) {
	stored := map[int]bool{}
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op == OpPropWrite && v.Args[0].Op == OpLocalCell {
				stored[v.Args[0].Index] = true
			}
		}
	}
	if len(stored) == 0 {
		return
	}
	origin := origins(f)
	check := func(user any, x *Value) {
		if x == nil || x.Type != Tagged {
			return
		}
		if k, ok := origin.Of(x); ok && k >= 0 && x.Shadow == nil && stored[k] {
			panic(fmt.Sprintf("ssa: %v reads %v in slot %d, which the code writes", user, x, k))
		}
	}
	state := func(user any, s *FrameState) {
		if s != nil {
			for _, x := range s.All() {
				check(user, x)
			}
		}
	}
	for _, b := range f.Blocks {
		check(b, b.Control)
		if b.State != b.Header {
			state(b, b.State)
		}
		for _, v := range b.Values {
			for _, a := range v.Args {
				check(v, a)
			}
			if v.State != b.Header {
				state(v, v.State)
			}
		}
	}
}

// checkOperands panics where a call that reads its operands after script it
// runs (ReadsAfterScript) has one whose object that script may drop: read
// from a cell the call may write, or held by an object that is, and not
// kept in a cell of the frame's own. The collector does not scan the words
// the call was given, so the object, collected meanwhile, would be read.
func checkOperands(f *Func) {
	var calls, roots []*Value
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if !ReadsAfterScript(v) {
				continue
			}
			calls = append(calls, v)
			for _, x := range v.Args {
				if x.Type == Tagged && x.Shadow != nil && x.Op != OpKept {
					roots = append(roots, x.Shadow)
				}
			}
		}
	}
	if len(roots) == 0 {
		return
	}
	a, hs := newAliases(f), newHolderSets(f, roots, true, nil)
	for _, v := range calls {
		for i, x := range v.Args {
			if x.Type != Tagged || x.Shadow == nil || x.Op == OpKept {
				continue
			}
			may := a.storeMay(v, anyKey, x.Shadow)
			for _, h := range hs.Of(x.Shadow) {
				may = may || a.storeMay(v, anyKey, h.Shadow)
			}
			if may {
				panic(fmt.Sprintf("ssa: %v reads its operand %d, %v, after script that may drop its object, kept nowhere", v, i, x))
			}
		}
	}
}

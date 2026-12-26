package ssa

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// Closures only called.
//
// A closure the function makes (ir.Closure) that nothing but the
// function's own calls of it uses -- `const sq = (x) => x * x + n` and
// `sq(i)` in a loop; `var f = function () { return k }; f()` in a loop's
// turn -- is a call whose target the function knows, as V8's graph knows a
// call's target once the closure is a constant of it: the calls are
// inlined, and the closure, which nothing is then left to see, is not
// made, as a loop's callback the function makes is not (MadeCallback): its
// slots hold its template, which Go makes the closure from at an exit
// (jitRegMaterialize). The function's first build says which closures they
// are (calledClosures), their uses being in its SSA, and a second build
// inlines their calls (calledSite) and leaves them unmade (unmakeCalled).

// CalledClosureFeedback is Feedback that knows the closures the function
// makes and how its calls are made: CalledClosure is the closure the code
// makes at pc (ir.Closure), as MadeCallback describes one -- its template,
// what it captures -- and its function to inline where a call calls it,
// its program and feedback (InlineSite; the builder sets the rest), or
// false for one that may not be inlined so; CallShape is the call at pc's
// argument count and whether it is a method's.
type CalledClosureFeedback interface {
	CalledClosure(pc int) (MadeCallback, InlineSite, bool)
	CallShape(pc int) (argc int, method, ok bool)
}

// calledClosures finds, in the function's first build, the closures it
// makes that nothing uses but the function's own calls of them, as their
// callee: by the PC of each call, the PC of the closure it calls.
//
// A closure's value -- the call of Go that makes it (GoClosure), which the
// function's own code makes -- may be what a frame state names, whose exit
// Go makes it at; checked initialized, and checked to be a call's callee;
// and merged by phis, where the closure is made once an invocation, out of
// every loop, with nothing but itself and the slot an entry loads of the
// local it is kept in: that local holds nothing else at an entry, the
// closure being all it is ever given but its dead zone's marker. Any other
// use -- an argument, a store, a comparison, a return, a copy kept across a
// loop's header, a frame's slot script may read while a call made from
// the frame runs (shownValues) -- has it made. A call of a value of it a phi merges, made
// past a loop's header, is of the one closure; one of a closure made in a
// loop's turn is of that turn's own. And the captured bindings the inlined
// code reads in the function's slots must be the ones the closure took: no
// scope's end closes them (CloseUpvalues) between its making and a call.
//
// A closure given to a callee inlined in the first build that calls what
// it is given (InlineCallsGiven) is in the callee's slots, no value's
// operand: the call, an exit there (frame's pending), is of it where the
// exit's state has one of its values as the call's callee. Those calls,
// by their paths (frame's path), are given: the second build inlines them,
// and checks what the first could not see past those exits (unmadeAlone).
func (b *builder) calledClosures() (map[int]int, map[string]int) {
	cf, ok := b.fb.(CalledClosureFeedback)
	if !ok {
		return nil, nil
	}
	f, p := b.f, b.root.p
	type cand struct {
		pc   int
		call *Value
	}
	var cands []cand
	for _, blk := range f.Blocks {
		for _, v := range blk.Values {
			if v.Op != OpCall || len(v.Calls()) != 1 || v.Calls()[0].Go != GoClosure || v.State == nil || v.State.Inline != nil {
				continue
			}
			if pc := v.State.Site; pc >= 0 && pc+1 < len(p.Code) && p.Code[pc].Op == ir.Closure && b.made[pc] == 0 {
				cands = append(cands, cand{pc: pc, call: v})
			}
		}
	}
	if len(cands) == 0 {
		return nil, nil
	}
	// Each value's users, by ID, in one slice -- those of the value of ID
	// i are all[start[i]:start[i+1]] -- and the values blocks branch on
	// or return.
	n := f.nextID
	start, controls, shown := f.int32List(n+1), f.bools(n), f.shownValues(n)
	for _, blk := range f.Blocks {
		for _, v := range blk.Values {
			for _, a := range v.Args {
				start[a.ID+1]++
			}
		}
		if blk.Control != nil {
			controls[blk.Control.ID] = true
		}
	}
	for i := range n {
		start[i+1] += start[i]
	}
	all, fill := f.refsOf(int(start[n])), f.int32List(n)
	copy(fill, start[:n])
	for _, blk := range f.Blocks {
		for _, v := range blk.Values {
			for _, a := range v.Args {
				all[fill[a.ID]] = v
				fill[a.ID]++
			}
		}
	}
	users := func(v *Value) []*Value { return all[start[v.ID]:start[v.ID+1]] }
	// The root's own frame states, by the PC of their operation, once a
	// closure's uses ask for them: one of each block that has one, as a
	// loop's peeled iteration builds its instructions again: those of pc
	// are stateList[stateAt[pc]:stateAt[pc+1]], stateList the scratch's
	// states, given back cleared when calledClosures returns.
	var stateAt []int32
	var stateList []*FrameState
	var copies resumeCopies
	defer func() {
		if len(stateList) != 0 {
			clear(stateList)
			f.scr().states = stateList[:0]
		}
		copies.release()
	}()
	ncode := len(p.Code)
	statesAt := func(pc int) []*FrameState {
		if pc < 0 || pc >= ncode {
			return nil
		}
		if stateAt == nil {
			stateAt = f.int32List(ncode + 1)
			for _, blk := range f.Blocks {
				var last *FrameState
				for _, v := range blk.Values {
					if s := v.State; s != nil && s != last && s.Inline == nil && s.Site >= 0 && s.Site < ncode {
						stateAt[s.Site+1]++
						last = s
					}
				}
				if s := blk.State; s != nil && s != last && s.Inline == nil && s.Site >= 0 && s.Site < ncode {
					stateAt[s.Site+1]++
				}
			}
			for i := range ncode {
				stateAt[i+1] += stateAt[i]
			}
			sc := f.scr()
			nstates := int(stateAt[ncode])
			stateList = slices.Grow(sc.states[:0], nstates)[:nstates]
			sfill := f.int32List(ncode)
			copy(sfill, stateAt[:ncode])
			for _, blk := range f.Blocks {
				var last *FrameState
				for _, v := range blk.Values {
					if s := v.State; s != nil && s != last && s.Inline == nil && s.Site >= 0 && s.Site < ncode {
						stateList[sfill[s.Site]] = s
						sfill[s.Site]++
						last = s
					}
				}
				if s := blk.State; s != nil && s != last && s.Inline == nil && s.Site >= 0 && s.Site < ncode {
					stateList[sfill[s.Site]] = s
					sfill[s.Site]++
				}
			}
		}
		return stateList[stateAt[pc]:stateAt[pc+1]]
	}
	copies = newResumeCopies(f, p)
	// callee is the value the call at pc calls in its state st, the slot
	// below its arguments, if it is a call of the root's own code, no
	// method's.
	callee := func(st *FrameState, pc int) (*Value, bool) {
		argc, method, ok := cf.CallShape(pc)
		if !ok || method {
			return nil, false
		}
		if st == nil {
			return nil, false
		}
		if in := p.Code[pc]; in.Window {
			// Register code's: its window's register 0.
			if in.Left.Slot >= st.Own() {
				return nil, false
			}
			return st.Slot(in.Left.Slot), true
		}
		at := p.Locals + st.Depth - argc - 1
		if at < p.Locals || at >= st.Own() {
			return nil, false
		}
		return st.Slot(at), true
	}
	ix := newCalledIndex(f, p)
	// The host operations that may call a value, by its ID: hostAt[id] is 1
	// plus the first's index in hostCalls, whose next is the one after it.
	type hostCall struct{ pc, next int32 }
	// Found at the first ask.
	var hostCalls []hostCall
	var hostAt []int32
	findHosts := func() {
		hostAt = f.int32List(n)
		for pc, in := range p.Code {
			if in.Op != ir.Host || !reachable(p, pc) {
				continue
			}
			for _, st := range statesAt(pc) {
				v, ok := callee(st, pc)
				if !ok || v == nil || v.ID >= n || hostAt[v.ID] != 0 && int(hostCalls[hostAt[v.ID]-1].pc) == pc {
					continue
				}
				hostCalls = append(hostCalls, hostCall{int32(pc), hostAt[v.ID]})
				hostAt[v.ID] = int32(len(hostCalls))
			}
		}
	}
	// The given calls' callees, by exit: the callee's slot in the state, and
	// the root's call the callee's frame is inlined at, that of the frame
	// the root inlined.
	type givenCall struct {
		_      [0]func() // not comparable: no equality function (docs/optimizing.md)
		path   string
		callee *Value
		root   int
		// next is 1 plus the index in givens of another of its callee's.
		next int32
	}
	var givens []givenCall
	// 1 plus the index in givens of a value's last, by its ID.
	givenAt := f.int32List(n)
	for _, gs := range b.givenStates {
		at, ok := gs.fr.fb.(CalledClosureFeedback)
		if !ok {
			continue
		}
		argc, method, ok := at.CallShape(gs.pc)
		slot := gs.fr.base + gs.fr.p.Locals + gs.fr.p.Maps[gs.pc].Depth - argc - 1
		if in := gs.fr.p.Code[gs.pc]; in.Window {
			// A register callee's: its window's register 0.
			slot = gs.fr.base + in.Left.Slot
		}
		if !ok || method || slot < gs.fr.base || gs.state.Slot(slot) == nil {
			continue
		}
		top := gs.fr
		for top.parent != nil && top.parent != b.root {
			top = top.parent
		}
		if top.parent != b.root || b.inlined[top.at] != top {
			// Inside a loop's callback (inlineCallback): its frame is
			// planned after the closures are (unmakeCalled).
			continue
		}
		v := gs.state.Slot(slot)
		if v.ID >= n {
			continue
		}
		givens = append(givens, givenCall{path: givenPath(gs.fr.path, gs.pc), callee: v, root: top.at, next: givenAt[v.ID]})
		givenAt[v.ID] = int32(len(givens))
	}
	var called map[int]int
	var given map[string]int
	setStamp, sameStamp := f.int32List(n), f.int32List(n)
	// The calls of the closure looked at, by PC, marked with its stamp.
	callStamp := f.int32List(ncode)
	var stamp int32
	var setListBuf, workBuf [16]*Value
	setList, work := setListBuf[:0], workBuf[:0]
	for _, c := range cands {
		var obj *Value
		for _, u := range users(c.call) {
			if u.Op == OpKept && u.Args[1] == c.call {
				obj = u
			}
		}
		if obj == nil {
			continue
		}
		// The local the closure is kept in (calledHome).
		home := calledHome(p, c.pc, f.FrameLocals)
		// The entry after it, which the second build drops (unmakeCalled):
		// the closure the slot it loads holds is the one made.
		var after *Block
		if e := ix.entry(c.pc + 1); e != nil && !ix.header(c.pc+1) {
			after = e.Block
		}
		// set is its values: it, and the phis that merge it with nothing
		// but itself, the slot the entry after it loads, the slot an entry
		// loads of its local and the local's dead zone -- found as the
		// largest such set, phis merging each other in a loop's cycle
		// taken until one merges something else; same those of it as made
		// here, merged with no value of it from before.
		stamp++
		setStamp[obj.ID] = stamp
		setList = append(setList[:0], obj)
		for work = append(work[:0], obj); len(work) != 0; {
			x := work[len(work)-1]
			work = work[:len(work)-1]
			for _, u := range users(x) {
				if u.Op == OpPhi && setStamp[u.ID] != stamp {
					setStamp[u.ID] = stamp
					setList = append(setList, u)
					work = append(work, u)
				}
			}
		}
		// arg is what a's being an argument of a phi of it is: one of it
		// (in), one of it as made here (here), or neither.
		arg := func(a *Value, in []int32) (ok, here bool) {
			switch {
			case a != nil && a.ID < len(in) && in[a.ID] == stamp:
				return true, true
			case a != nil && a.ID < len(setStamp) && setStamp[a.ID] == stamp:
				return true, false
			case a.Op == OpLoadSlot && a.Block == after && after != nil && a.Aux == p.Code[c.pc].Dest:
				return true, true
			case a.Op == OpLoadSlot && a.Block.PC < 0 && a.Aux == home && home >= 0,
				a.Op == OpConst && a.Const.Kind == ir.Uninitialized:
				return true, false
			case copies.holds(a, in, stamp):
				return true, false
			}
			return false, false
		}
		for changed := true; changed; {
			changed = false
			for _, x := range setList {
				if setStamp[x.ID] != stamp || x.Op != OpPhi {
					continue
				}
				for _, a := range x.Args {
					if ok, _ := arg(a, setStamp); !ok {
						setStamp[x.ID] = 0
						changed = true
						break
					}
				}
			}
		}
		keep := 0
		for _, x := range setList {
			if setStamp[x.ID] == stamp {
				setList[keep] = x
				keep++
				sameStamp[x.ID] = stamp
			}
		}
		setList = setList[:keep]
		sameCount := len(setList)
		for changed := true; changed; {
			changed = false
			for _, x := range setList {
				if sameStamp[x.ID] != stamp || x.Op != OpPhi {
					continue
				}
				for _, a := range x.Args {
					if _, here := arg(a, sameStamp); !here {
						sameStamp[x.ID] = 0
						sameCount--
						changed = true
						break
					}
				}
			}
		}
		phis, good := sameCount != len(setList), true
		for _, x := range setList {
			if controls[x.ID] || shown[x.ID] {
				good = false
			}
			for _, u := range users(x) {
				switch {
				case setStamp[u.ID] == stamp, u.Op == OpCheckInit, u.Op == OpCall:
					// One of it; its check; a call, which must be one of it
					// (below).
				case u.Op == OpObjectOf:
					// A call's check of its callee, which the calls' inlining
					// makes of the closure (below): by its object, or by its
					// code (InlineSite's ByCode), the inlined callee's
					// captured bindings read from it (upvalueCell) -- the
					// closure's own, the function's slots where the second
					// build inlines the call (calledSite).
					for _, w := range users(u) {
						if w.Op != OpSameObject && w.Op != OpSameCode && (w.Op != OpUpvalueCell || w.Aux != 3) {
							good = false
						}
					}
				default:
					good = false
				}
			}
		}
		if !good || phis && (home < 0 || p.IsCaptured(home) || ix.inLoop(c.pc)) {
			continue
		}
		made, _, ok := cf.CalledClosure(c.pc)
		if !ok {
			continue
		}
		// Its calls: every call one of its values is an operand of calls
		// it, as its callee, and only so; and the calls Go makes at an exit
		// whose state names it as the callee.
		var calls []int
		if hostAt == nil {
			findHosts()
		}
		for _, x := range setList {
			for _, u := range users(x) {
				if u.Op != OpCall || u == c.call {
					continue
				}
				pc, st := -1, (*FrameState)(nil)
				if u.State != nil && u.State.Inline == nil {
					pc, st = u.State.Site, u.State
				}
				if v, ok := callee(st, pc); !ok || v != x || len(u.Args) == 0 || u.Args[0] != x || countOf(u.Args, x) != 1 {
					good = false
					continue
				}
				if callStamp[pc] != stamp {
					callStamp[pc] = stamp
					calls = append(calls, pc)
				}
			}
			for at := hostAt[x.ID]; at != 0; at = hostCalls[at-1].next {
				if pc := int(hostCalls[at-1].pc); callStamp[pc] != stamp {
					callStamp[pc] = stamp
					calls = append(calls, pc)
				}
			}
		}
		var mine []givenCall
		for _, x := range setList {
			for at := givenAt[x.ID]; at != 0; at = givens[at-1].next {
				mine = append(mine, givens[at-1])
			}
		}
		if !good || len(calls) == 0 && len(mine) == 0 {
			continue
		}
		// No scope's end closes what it captured between its making and a
		// call -- a given one's, the root's call the callee is inlined at.
		closes := func(v *Value, pc int) bool {
			lo, hi := c.pc, pc
			if v == nil || sameStamp[v.ID] != stamp || pc < c.pc {
				lo, hi = 0, len(p.Code)
			}
			return ix.closes(made.Captures, lo, hi)
		}
		for _, pc := range calls {
			// Each state at the call whose callee is one of it: a loop's
			// peeled iteration's call and the loop's are of the closure
			// each made.
			checked := false
			for _, st := range statesAt(pc) {
				if v, ok := callee(st, pc); ok && v != nil && v.ID < len(setStamp) && setStamp[v.ID] == stamp {
					good = good && !closes(v, pc)
					checked = true
				}
			}
			if !checked {
				good = good && !closes(nil, pc)
			}
		}
		for _, g := range mine {
			good = good && !closes(g.callee, g.root)
		}
		if good {
			if called == nil {
				called = map[int]int{}
			}
			for _, pc := range calls {
				called[pc] = c.pc
			}
			for _, g := range mine {
				if given == nil {
					given = map[string]int{}
				}
				given[g.path] = c.pc
			}
		}
	}
	return called, given
}

// calledHome is the local the closure p makes at pc is kept in, or -1:
// the instruction after it copies it there -- or, register code's, the
// register it is made in, one of the frame's.
func calledHome(p *ir.Program, pc, frameLocals int) int {
	if p.Origin != nil {
		if d := p.Code[pc].Dest; d >= 0 && d < p.Regs {
			return d
		}
		return -1
	}
	if next := p.Code[pc+1]; (next.Op == ir.Copy || next.Op == ir.StoreLoad) && next.Left.Slot == p.Code[pc].Dest && next.Dest < frameLocals {
		return next.Dest
	}
	return -1
}

// countOf is how many of vs are x.
func countOf(vs []*Value, x *Value) int {
	n := 0
	for _, v := range vs {
		if v == x {
			n++
		}
	}
	return n
}

// calledIndex answers what calledClosures and unmadeAlone ask of the program
// and its entries for each closure, each found in one walk of them, whatever
// the closures.
type calledIndex struct {
	f *Func
	p *ir.Program
	// loops counts, at a PC, the backward branches' loops that hold it;
	// headers marks those a backward branch goes to.
	loops   []int32
	headers []bool
	// entries is 1 plus the index in Entries of the last at a PC.
	entries []int32
	// closers[closerAt[r]:closerAt[r+1]] are the PCs of the scopes' ends
	// closing local r (CloseUpvalues), in order; closing, made at the first
	// ask.
	closerAt []int32
	closers  []int32
}

func newCalledIndex(f *Func, p *ir.Program) *calledIndex {
	ncode := len(p.Code)
	x := &calledIndex{f: f, p: p, loops: f.int32List(ncode + 1), headers: f.bools(ncode + 1), entries: f.int32List(ncode + 2)}
	for q, in := range p.Code {
		if (in.Op == ir.Jump || in.Op == ir.Branch) && in.Target <= q {
			x.loops[in.Target]++
			x.loops[q+1]--
			x.headers[in.Target] = true
		}
	}
	for pc := range ncode {
		x.loops[pc+1] += x.loops[pc]
	}
	for i, e := range f.Entries {
		if e.PC >= 0 && e.PC < len(x.entries) {
			x.entries[e.PC] = int32(i + 1)
		}
	}
	return x
}

// inLoop reports whether a backward branch's loop holds pc.
func (x *calledIndex) inLoop(pc int) bool { return x.loops[pc] != 0 }

// header reports whether a backward branch goes to pc (looped).
func (x *calledIndex) header(pc int) bool { return pc < len(x.headers) && x.headers[pc] }

// entry is the last of the function's entries at pc, nil for none.
func (x *calledIndex) entry(pc int) *Entry {
	if i := x.entries[pc]; i != 0 {
		return &x.f.Entries[i-1]
	}
	return nil
}

// closes reports whether a scope's end from PC lo on, before hi, closes any
// of captures (MadeCallback's Captures): a local's, index<<1|1.
func (x *calledIndex) closes(captures []int32, lo, hi int) bool {
	if x.closerAt == nil {
		x.closing()
	}
	for _, c := range captures {
		if at := int(c >> 1); c&1 != 0 && at+1 < len(x.closerAt) {
			pcs := x.closers[x.closerAt[at]:x.closerAt[at+1]]
			if i, _ := slices.BinarySearch(pcs, int32(lo)); i < len(pcs) && int(pcs[i]) < hi {
				return true
			}
		}
	}
	return false
}

// closing finds the PCs of the scopes' ends closing each local: those from
// Key on, Extra of them, or all where that is 0.
func (x *calledIndex) closing() {
	p := x.p
	locals := max(p.Locals, p.Regs)
	each := func(do func(r, pc int)) {
		for pc, in := range p.Code {
			if in.Op != ir.CloseUpvalues || !reachable(p, pc) {
				continue
			}
			end := locals
			if in.Extra != 0 {
				end = min(int(in.Key)+in.Extra, locals)
			}
			for r := int(in.Key); r < end; r++ {
				do(r, pc)
			}
		}
	}
	x.closerAt = x.f.int32List(locals + 1)
	each(func(r, _ int) { x.closerAt[r+1]++ })
	for r := range locals {
		x.closerAt[r+1] += x.closerAt[r]
	}
	x.closers = x.f.int32List(int(x.closerAt[locals]))
	fill := x.f.int32List(locals)
	copy(fill, x.closerAt[:locals])
	each(func(r, pc int) {
		x.closers[fill[r]] = int32(pc)
		fill[r]++
	})
}

// resumeCopies answers, for register code, which slots its entries load
// hold a closure the code only calls (calledClosures, unmadeAlone).
type resumeCopies struct {
	f *Func
	p *ir.Program
	// at is 1 plus each resume entry's PC, by block ID; siteAt and siteList
	// form a CSR table of unique frame states by Site PC, built lazily on
	// first query and cleared back into f.scr().resumeStates on release.
	at       []int32
	siteAt   []int32
	siteList []*FrameState
}

func newResumeCopies(f *Func, p *ir.Program) resumeCopies {
	c := resumeCopies{f: f, p: p}
	if p.Origin == nil {
		return c
	}
	nb := len(f.Blocks)
	for _, e := range f.Entries {
		if e.Resume && e.Block.ID >= nb {
			nb = e.Block.ID + 1
		}
	}
	for _, e := range f.Entries {
		if e.Resume {
			if c.at == nil {
				c.at = f.int32List(nb)
			}
			c.at[e.Block.ID] = int32(e.PC + 1)
		}
	}
	return c
}

func (c *resumeCopies) release() {
	if len(c.siteList) != 0 {
		clear(c.siteList)
		c.f.scr().resumeStates = c.siteList[:0]
		c.siteList = nil
	}
}

// holds reports whether a is the slot such an entry loads where it holds
// one of the values marked in[x.ID] == stamp: every state of the
// operation before the entry -- the root's own, and those inside a
// callee inlined there, whose slots below the callee's are the root's at
// the call -- names one of them at the slot, which the operation does
// not write. Go goes on there only after it ran that operation on the
// frame it made of such a state, the closure made of its template.
// Register code's call reads its callee in a window register that a
// copy of the closure's register wrote (move r5, r4; call_w r5 = r5(1)),
// live across a call before it whose inlined callee may leave to Go.
func (c *resumeCopies) holds(a *Value, in []int32, stamp int32) bool {
	if a.Op != OpLoadSlot || c.at == nil || a.Block.ID >= len(c.at) {
		return false
	}
	q := int(c.at[a.Block.ID]) - 1
	if q <= 0 || q > len(c.p.Code) {
		return false
	}
	w := &c.p.Code[q-1]
	if d, e := w.Writes(); d == a.Aux || e == a.Aux || w.Op == ir.Host && w.Dest == a.Aux ||
		w.Window && a.Aux >= w.Left.Slot && a.Aux < w.Left.Slot+2+w.Extra {
		return false
	}
	if c.siteAt == nil {
		c.buildSites()
	}
	states := c.siteList[c.siteAt[q-1]:c.siteAt[q]]
	for _, s := range states {
		if x := s.Slot(a.Aux); x == nil || x.ID >= len(in) || in[x.ID] != stamp {
			return false
		}
	}
	return len(states) != 0
}

func (c *resumeCopies) buildSites() {
	ncode := len(c.p.Code)
	c.siteAt = c.f.int32List(ncode + 1)
	seen := c.f.bools(c.f.nextState)
	sfill := c.f.int32List(ncode)
	for pass := range 2 {
		if pass == 1 {
			for i := range ncode {
				c.siteAt[i+1] += c.siteAt[i]
			}
			n := int(c.siteAt[ncode])
			c.siteList = slices.Grow(c.f.scr().resumeStates[:0], n)[:n]
			copy(sfill, c.siteAt[:ncode])
			clear(seen)
		}
		for _, blk := range c.f.Blocks {
			for i := -1; i < len(blk.Values); i++ {
				s := blk.State
				if i >= 0 {
					s = blk.Values[i].State
				}
				if s == nil || s.Site < 0 || s.Site >= ncode || seen[s.id] {
					continue
				}
				seen[s.id] = true
				if pass == 0 {
					c.siteAt[s.Site+1]++
				} else {
					c.siteList[sfill[s.Site]] = s
					sfill[s.Site]++
				}
			}
		}
	}
}

package mir

import (
	"fmt"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// The check of the spill slots against the code itself (checks): that
// each slot which a call's map names, or a call's record is read from, or the
// code loads, has been stored to on every way that the code can come there. It
// knows nothing of the values, nor of what the allocation meant to store: the
// stores, the loads and the jumps are noted where each is emitted, by its place
// in the code, the edges' moves, the cold paths, the calls' saves and their
// records among them, and the calls' maps are looked at last, as Go is to read
// them. checkMaps asks what the allocation says of the values instead; a store
// that it says is made and that the emitter leaves out is found here alone.
//
// The code's own ways in (its entries, wayLog's in) come with nothing stored.
// A way back from a call, a label whose address the code takes, comes with what
// was stored where it took the address, as does a refusal's or a catch's that
// Go goes back to in its stead (also). Code that no way leads to is not looked at:
// the emitter lays a cold path for a test that it has left out.
//
// What a native call saves its registers to counts as not stored to where the
// call begins (slotsSpent), whatever an earlier call has saved there: a state
// that names the slot is given this call's word on every way to where it is
// read, the call of Go in the call's stead included (goFrames).

// wayLog is what the check is told of a compile's code.
type wayLog struct {
	slots []waySlot
	spent []waySlot
	calls []wayCall
	binds []wayBind
	jumps []wayJump
	// ends are the places of the ways out of the code, and in those of the ways
	// into it from outside.
	ends, in []int32
	also     []wayAlso
}

// waySlot is a store to a spill slot, or a load of one, at place pos.
type waySlot struct {
	pos, slot int32
	load      bool
}

// wayCall is a call that comes back at label back, what is live over it at map,
// and for a native call, or a call of Go made from inlined frames, its state.
type wayCall struct {
	back int32
	live **abi.SafepointMap
	call *abi.CallState
}

// wayBind is where a label is.
type wayBind struct{ pos, label int32 }

// wayJump is a jump to a label, or where the code takes its address: on, if
// what follows it is reached too.
type wayJump struct {
	pos, label int32
	on         bool
}

// wayAlso is a label that Go comes back at instead of back.
type wayAlso struct{ back, to int32 }

// waySteps bounds the words of the sets of slots of one compile's check.
const waySteps = 1 << 20

// slotStored notes that the code has just stored to n spill slots from slot on,
// at end its length.
func (c *core) slotStored(slot, n, end int) {
	for i := range n {
		c.ways.slots = append(c.ways.slots, waySlot{pos: int32(end - 1), slot: int32(slot + i)})
	}
}

// slotLoaded notes that the code is to load n spill slots from slot on, at its
// place at.
func (c *core) slotLoaded(slot, n, at int) {
	for i := range n {
		c.ways.slots = append(c.ways.slots, waySlot{pos: int32(at), slot: int32(slot + i), load: true})
	}
}

// slotsSpent notes that what the slots native call v saves its registers to
// have is an earlier call's from the code's place at on, where v begins.
func (c *core) slotsSpent(v *ssa.Value, at int) {
	for _, sv := range c.savesOf(v) {
		if sv.frame != 0 {
			continue
		}
		c.ways.spent = append(c.ways.spent, waySlot{pos: int32(at), slot: int32(sv.slot)})
		if sv.wide {
			c.ways.spent = append(c.ways.spent, waySlot{pos: int32(at), slot: int32(sv.slot + 1)})
		}
	}
}

// waysIn notes the ways into the code from outside: its entries, by PC, and the
// others' places, -1 for one that the code does not have.
func (c *core) waysIn(entries map[int]int, others ...int) {
	for _, at := range entries {
		c.ways.in = append(c.ways.in, int32(at))
	}
	for _, at := range others {
		if at >= 0 {
			c.ways.in = append(c.ways.in, int32(at))
		}
	}
}

// wayEvent is a note, by its place and kind.
type wayEvent struct {
	pos  int32
	kind uint8
	at   int32 // the index in the notes of its kind
}

const (
	wayIn = iota
	wayLabel
	waySpent
	wayLoad
	wayGo
	wayEnd
	wayStore
)

// The parts of an event as a number: its place, its kind, 3 bits, and its index.
const (
	wayPosShift  = 32
	wayKindShift = 29
)

// wayBlock is a stretch of code that is entered at its start alone: its events,
// where it goes, and whether it is a way in from outside.
type wayBlock struct {
	from, to int
	succs    []int32
	in       bool
	falls    bool // it goes on to the next
}

// checkWays checks the slots and panics with the first that is not stored to.
func (c *core) checkWays() {
	w := c.ways
	if c.spills == 0 {
		return
	}
	// In the order of their places, those of one place in that of their kinds,
	// and of one kind as they were noted: each a number, which sorts sooner.
	at64 := make([]uint64, 0, len(w.in)+len(w.binds)+len(w.slots)+len(w.spent)+len(w.jumps)+len(w.ends))
	note := func(pos int32, kind uint8, i int) {
		at64 = append(at64, uint64(uint32(pos))<<wayPosShift|uint64(kind)<<wayKindShift|uint64(i))
	}
	for i, p := range w.in {
		note(p, wayIn, i)
	}
	last := int32(0)
	for i, b := range w.binds {
		note(b.pos, wayLabel, i)
		last = max(last, b.label)
	}
	for i, s := range w.slots {
		if s.load {
			note(s.pos, wayLoad, i)
		} else {
			note(s.pos, wayStore, i)
		}
	}
	for i, s := range w.spent {
		note(s.pos, waySpent, i)
	}
	for i, j := range w.jumps {
		note(j.pos, wayGo, i)
	}
	for i, p := range w.ends {
		note(p, wayEnd, i)
	}
	slices.Sort(at64)
	es := make([]wayEvent, len(at64))
	for i, x := range at64 {
		es[i] = wayEvent{int32(x >> wayPosShift), uint8(x >> wayKindShift & 7), int32(x & (1<<wayKindShift - 1))}
	}
	// The blocks: one begins at a label, at a way in, and past a jump.
	also := make(map[int32][]int32)
	for _, a := range w.also {
		if !slices.Contains(also[a.back], a.to) {
			also[a.back] = append(also[a.back], a.to)
		}
	}
	at := make([]int32, last+1)
	bs := []wayBlock{{in: true}}
	begin := func(i int, falls bool) {
		b := &bs[len(bs)-1]
		b.to, b.falls = i, falls
		bs = append(bs, wayBlock{from: i})
	}
	goes := true  // the block being made goes on to the next
	past := false // a jump ends it
	for i, e := range es {
		if past || e.kind <= wayLabel {
			begin(i, goes)
			goes, past = true, false
		}
		b := &bs[len(bs)-1]
		switch e.kind {
		case wayIn:
			b.in = true
		case wayLabel:
			at[w.binds[e.at].label] = int32(len(bs))
		case wayGo:
			past, goes = true, w.jumps[e.at].on
		case wayEnd:
			past, goes = true, false
		}
	}
	bs[len(bs)-1].to = len(es)
	// Where they go, one block's after another's: most go to one or two.
	succs := make([]int32, 0, 2*len(bs))
	for i := range bs {
		b, from := &bs[i], len(succs)
		if b.falls {
			succs = append(succs, int32(i+1))
		}
		if b.from != b.to && es[b.to-1].kind == wayGo {
			to := func(l int32) {
				if l <= last && at[l] != 0 {
					succs = append(succs, at[l]-1)
				}
			}
			l := w.jumps[es[b.to-1].at].label
			to(l)
			for _, l := range also[l] {
				to(l)
			}
		}
		b.succs = succs[from:len(succs):len(succs)]
	}
	words := (c.spills + 63) / 64
	if len(bs)*words > waySteps {
		return
	}
	// What is stored on every way into each block: all, till a way is found.
	stored := make([]uint64, len(bs)*words)
	came := make([]bool, len(bs))
	now := make([]uint64, words)
	store := func(e wayEvent) {
		if s := w.slots[e.at].slot; int(s) < c.spills {
			now[s/64] |= 1 << uint(s%64)
		}
	}
	spend := func(e wayEvent) {
		if s := w.spent[e.at].slot; int(s) < c.spills {
			now[s/64] &^= 1 << uint(s%64)
		}
	}
	// The blocks whose ways are new since they were last gone through, in the
	// order found: gone through in turn over and over, code of n additions, each
	// with its cold path at the end, which goes back to the next, took n rounds.
	var todo []int32
	queued := make([]bool, len(bs))
	add := func(i int32) {
		if !queued[i] {
			queued[i] = true
			todo = append(todo, i)
		}
	}
	for i := range bs {
		if came[i] = bs[i].in; came[i] {
			add(int32(i))
		}
	}
	for k := 0; k < len(todo); k++ {
		i := int(todo[k])
		queued[i] = false
		copy(now, stored[i*words:])
		for _, e := range es[bs[i].from:bs[i].to] {
			switch e.kind {
			case wayStore:
				store(e)
			case waySpent:
				spend(e)
			}
		}
		for _, s := range bs[i].succs {
			if bs[s].in {
				continue
			}
			to := stored[int(s)*words:][:words]
			if !came[s] {
				came[s] = true
				copy(to, now)
				add(s)
				continue
			}
			for w := range to {
				if x := to[w] & now[w]; x != to[w] {
					to[w] = x
					add(s)
				}
			}
		}
	}
	calls := make(map[int32][]int32)
	for i, x := range w.calls {
		calls[x.back] = append(calls[x.back], int32(i))
	}
	has := func(slot int) bool { return now[slot/64]>>uint(slot%64)&1 != 0 }
	for i := range bs {
		if !came[i] {
			continue
		}
		copy(now, stored[i*words:])
		for k, e := range es[bs[i].from:bs[i].to] {
			switch e.kind {
			case wayStore:
				store(e)
			case waySpent:
				spend(e)
			case wayLoad:
				if s := int(w.slots[e.at].slot); s < c.spills && !has(s) {
					panic(&AllocationError{fmt.Sprintf("the code at %#x loads spill slot %d, which nothing has stored to%s", e.pos, s, w.wayTo(bs, es, i, bs[i].from+k, int32(s)))})
				}
			case wayGo:
				for _, x := range calls[w.jumps[e.at].label] {
					x := &w.calls[x]
					c.eachSlot(x, func(s int, rec *abi.CallRecord) {
						if !has(s) {
							what := "the map"
							if rec != nil {
								what = fmt.Sprintf("the record of register %d", rec.Slot)
							}
							panic(&AllocationError{fmt.Sprintf("%s of the call at %#x names spill slot %d, which nothing has stored to%s", what, e.pos, s, w.wayTo(bs, es, i, bs[i].from+k, int32(s)))})
						}
					})
				}
			}
		}
	}
}

// eachSlot calls fn with each spill slot that x's map names and that a record
// of its state is read from. A nil record names the map itself.
func (c *core) eachSlot(x *wayCall, fn func(s int, rec *abi.CallRecord)) {
	if m := *x.live; m != nil {
		for s := range c.spills {
			if m.SpillLive(s) {
				fn(s, nil)
			}
		}
	}
	if x.call == nil {
		return
	}
	record := func(r *abi.CallRecord) {
		if k := r.Num.Kind; (k == abi.ExitSpill || k == abi.ExitObjectSpill) && int(r.Num.N) < c.spills {
			fn(int(r.Num.N), r)
		}
	}
	for i := range x.call.Records {
		record(&x.call.Records[i])
	}
	if x.call.Shared != 0 {
		x.call.Frame.EachCall(x.call.Shared, record)
	}
}

// wayTo says a way to event k of block b on which slot is not stored to, from a
// way into the code, or from where a call that saves to it begins.
func (w *wayLog) wayTo(bs []wayBlock, es []wayEvent, b, k int, slot int32) string {
	// Whether block i's events up to to leave it stored to, or spent.
	stores := func(i, to int) (stored, spent bool) {
		for _, e := range es[bs[i].from:to] {
			switch {
			case e.kind == wayStore && w.slots[e.at].slot == slot:
				stored, spent = true, false
			case e.kind == waySpent && w.spent[e.at].slot == slot:
				stored, spent = false, true
			}
		}
		return stored, spent
	}
	preds := make([][]int32, len(bs))
	for i := range bs {
		for _, s := range bs[i].succs {
			preds[s] = append(preds[s], int32(i))
		}
	}
	next := make([]int32, len(bs))
	seen := make([]bool, len(bs))
	todo := []int{b}
	seen[b], next[b] = true, -1
	_, from := stores(b, k)
	for len(todo) > 0 {
		i := todo[0]
		todo = todo[1:]
		if i != b {
			_, from = stores(i, bs[i].to)
		}
		if bs[i].in || from {
			s, n := ", coming by", 0
			if from {
				s = " since the call that saves to it began, coming by"
			}
			for x := int32(i); x >= 0; x = next[x] {
				if n++; n > 40 {
					s += " ..."
					break
				}
				if from := bs[x].from; from < len(es) {
					s += fmt.Sprintf(" %#x", es[from].pos)
				}
			}
			return s
		}
		for _, p := range preds[i] {
			if stored, _ := stores(int(p), bs[p].to); !seen[p] && !stored {
				seen[p], next[p] = true, int32(i)
				todo = append(todo, int(p))
			}
		}
	}
	return ""
}

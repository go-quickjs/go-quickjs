package mir

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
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

// wayLog is what the check is told of a compile's code.
type wayLog struct {
	slots []waySlot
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
// and for a native call its state.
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
	wayLoad
	wayGo
	wayEnd
	wayStore
)

// wayBlock is a stretch of code that is entered at its start alone: its events,
// where it goes, and whether it is a way in from outside.
type wayBlock struct {
	from, to int
	succs    []int32
	in       bool
}

// checkWays checks the slots and panics with the first that is not stored to.
func (c *core) checkWays() {
	w := c.ways
	if c.spills == 0 {
		return
	}
	var es []wayEvent
	for i, p := range w.in {
		es = append(es, wayEvent{p, wayIn, int32(i)})
	}
	last := int32(0)
	for i, b := range w.binds {
		es = append(es, wayEvent{b.pos, wayLabel, int32(i)})
		last = max(last, b.label)
	}
	for i, s := range w.slots {
		if s.load {
			es = append(es, wayEvent{s.pos, wayLoad, int32(i)})
		} else {
			es = append(es, wayEvent{s.pos, wayStore, int32(i)})
		}
	}
	for i, j := range w.jumps {
		es = append(es, wayEvent{j.pos, wayGo, int32(i)})
	}
	for i, p := range w.ends {
		es = append(es, wayEvent{p, wayEnd, int32(i)})
	}
	slices.SortStableFunc(es, func(a, b wayEvent) int {
		return cmp.Or(cmp.Compare(a.pos, b.pos), cmp.Compare(a.kind, b.kind))
	})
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
		b.to = i
		if falls {
			b.succs = append(b.succs, int32(len(bs)))
		}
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
	for i := range bs {
		b := &bs[i]
		if b.from == b.to {
			continue
		}
		e := es[b.to-1]
		if e.kind != wayGo {
			continue
		}
		l := w.jumps[e.at].label
		for _, l := range append([]int32{l}, also[l]...) {
			if l <= last && at[l] != 0 {
				b.succs = append(b.succs, at[l]-1)
			}
		}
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
			if e.kind == wayStore {
				store(e)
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
			case wayLoad:
				if s := int(w.slots[e.at].slot); s < c.spills && !has(s) {
					panic(&AllocationError{fmt.Sprintf("the code at %#x loads spill slot %d, which nothing has stored to%s", e.pos, s, w.wayTo(bs, es, i, bs[i].from+k, int32(s)))})
				}
			case wayGo:
				for _, x := range calls[w.jumps[e.at].label] {
					x := &w.calls[x]
					c.eachSlot(x, func(s int, what string) {
						if !has(s) {
							panic(&AllocationError{fmt.Sprintf("%s of the call at %#x names spill slot %d, which nothing has stored to%s", what, e.pos, s, w.wayTo(bs, es, i, bs[i].from+k, int32(s)))})
						}
					})
				}
			}
		}
	}
}

// eachSlot calls fn with each spill slot that x's map names and that a record
// of its state is read from.
func (c *core) eachSlot(x *wayCall, fn func(s int, what string)) {
	if m := *x.live; m != nil {
		for s := range c.spills {
			if m.SpillLive(s) {
				fn(s, "the map")
			}
		}
	}
	if x.call == nil {
		return
	}
	record := func(r *abi.CallRecord) {
		if k := r.Num.Kind; (k == abi.ExitSpill || k == abi.ExitObjectSpill) && int(r.Num.N) < c.spills {
			fn(int(r.Num.N), fmt.Sprintf("the record of register %d", r.Slot))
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
// way into the code.
func (w *wayLog) wayTo(bs []wayBlock, es []wayEvent, b, k int, slot int32) string {
	stores := func(i, to int) bool {
		for _, e := range es[bs[i].from:to] {
			if e.kind == wayStore && w.slots[e.at].slot == slot {
				return true
			}
		}
		return false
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
	for len(todo) > 0 {
		i := todo[0]
		todo = todo[1:]
		if bs[i].in {
			s, n := ", coming by", 0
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
			if !seen[p] && !stores(int(p), bs[p].to) {
				seen[p], next[p] = true, int32(i)
				todo = append(todo, int(p))
			}
		}
	}
	return ""
}

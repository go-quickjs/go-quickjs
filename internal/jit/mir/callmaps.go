package mir

import (
	"math/bits"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// The calls' maps (abi.SafepointMap), which name the registers and slots that
// hold a live reference at each, are made together once the code is laid
// (makeMaps): the places of the calls are known then, and of the references of
// a function, few live over one. A call notes where its map is to go (askMap,
// askSaves) and at which tick, and each reference the first call it lives over
// and the first past it: most live over none, and are done with. Then one walk
// goes from call to call, with what begins and ends to live between two.
//
// A map made as its call was laid had taken a look at every live reference,
// calls times references in all: a function of n string additions whose strings
// all stay alive, n² steps.
//
// Each place p has three ticks, in the order of what is live: 3p is before the
// value at p is made, where a call at p names what it still needs; 3p+1, where p
// is the start of a block, has the block's phis and what is live into it too;
// and 3p+2 is past p, with what is last read there gone. The value made at p
// lives from 3p+3 on.

// mapAsk is a call whose map is to be made.
type mapAsk struct {
	to **abi.SafepointMap // where its description has it
	// call is the native call, whose records the map names besides, or nil.
	call *abi.CallState
	// v is the value whose saves (savesOf) the map names for the registers, if
	// saves is set, or nil.
	v       *ssa.Value
	p, tick int32
	next    int32 // of the asks of its place, 1 plus its index, or 0
	// changes is 1 plus the index of the last change of its tick, in the ask of
	// the tick that at finds.
	changes int32
	saves   bool
}

// mapWalk is what makeMaps works with.
type mapWalk struct {
	asks []mapAsk
	same [][2]**abi.SafepointMap // descriptions that have another's map
	// marks has a bit for each tick with an ask, and asked, by place, 1 plus the
	// index of its last ask, both nil before the first. next has, by word of
	// marks, the first tick with an ask in it or past it, or end, past them all.
	marks valueSet
	asked []int32
	next  []int32
	end   int32
	// changes are what begins and ends to live, a tick's one after another
	// from its ask on (mapAsk's changes).
	changes []mapChange
	// values are the references read in another block than their own.
	values []crossRef
	// refs has, by location, how many live references are there, those without
	// a tag 1<<16 more each; live and raw a bit for each location with one, and
	// with one without a tag. The registers come first, a word of them, and
	// then the slots (slotsAt). A location has one but at an edge, where a phi
	// and what it is given may share it.
	refs      []int32
	live, raw []uint64
	// top is how many words of live and raw there are up to the last with a bit,
	// or more: slots of a function's doubles, by the thousand, have none. moved
	// says that a bit has changed since the last map (mapsAt).
	top   int
	moved bool
	// plain is the last map made of the calls that keep the registers, and saves
	// that of the calls of savesOf that save them, both good until a bit changes.
	plain, saves *abi.SafepointMap
	savesOf      *ssa.Value
	// check is checkMap's, in the tests' builds.
	check *mapCheck
}

// mapChange is that a reference begins to live in a location, or ends to: by is
// what it adds to the location's refs, and next the change before it of its
// tick, 1 plus its index, or 0.
type mapChange struct{ at, by, next int32 }

// slotsAt is the location of slot 0, past those of the registers.
const slotsAt = 64

const (
	refTagged = 1
	refRaw    = 1 + 1<<16
)

// crossRef is a reference, at location at, that lives from place start to end
// and is read in another block than its own.
type crossRef struct{ at, by, start, end int32 }

func (w *mapWalk) bytes() int {
	return capBytes(w.asks) + capBytes(w.same) + capBytes(w.changes) + capBytes(w.values) + capBytes(w.refs) + capBytes(w.live) + capBytes(w.raw)
}

// release lets go of the descriptions and values.
func (w *mapWalk) release() {
	clear(w.asks)
	clear(w.same)
	w.plain, w.saves, w.savesOf, w.check = nil, nil, nil, nil
	w.asks, w.same = w.asks[:0], w.same[:0]
	w.marks, w.asked, w.next = nil, nil, nil
}

// askMap has a map made to to of what is live at place p: at the start of a
// block, where atBlock is set, with the block's phis and what is live into it.
func (c *core) askMap(to **abi.SafepointMap, p int, atBlock bool) {
	kind := 0
	if atBlock {
		kind = 1
	}
	c.ask(mapAsk{to: to}, p, kind)
}

// askSaves is askMap for a call that keeps what lives in registers over it in
// v's save slots (savesOf), not in a snapshot of them, and, for a native call,
// what its records are read from (callState).
func (c *core) askSaves(to **abi.SafepointMap, v *ssa.Value, call *abi.CallState) {
	p, kind := c.safePos, 2
	if v != nil {
		if v.ID < len(c.vpos) && c.vpos[v.ID] >= 0 {
			p = c.vpos[v.ID]
		}
		// What ends at a call of Go that goes live (goesLive) its refusal's
		// exit reads after it.
		if goesLive(v) {
			kind = 0
		}
	}
	c.ask(mapAsk{to: to, v: v, call: call, saves: true}, p, kind)
}

func (c *core) ask(a mapAsk, p, kind int) {
	if p < 0 || c.vpos == nil {
		// No place of the allocation's: finishCalls refuses the call.
		return
	}
	w := &c.cs.maps.walk
	if w.marks == nil {
		w.end = int32(3*c.places + 3)
		w.marks, w.asked = c.words(int(w.end)/64+1), c.int32s(c.places+1)
	}
	a.p = int32(p)
	w.ask(a, min(p, c.places), kind)
}

// ask notes a, of place p's tick kind.
func (w *mapWalk) ask(a mapAsk, p, kind int) {
	a.tick, a.next = int32(3*p+kind), w.asked[p]
	w.asks = append(w.asks, a)
	w.asked[p] = int32(len(w.asks))
	w.marks.add(int(a.tick))
}

// askSame has to be given the map that from is.
func (c *core) askSame(to, from **abi.SafepointMap) {
	w := &c.cs.maps.walk
	w.same = append(w.same, [2]**abi.SafepointMap{to, from})
}

// makeMaps makes the maps asked for.
func (c *core) makeMaps() {
	w := &c.cs.maps.walk
	if len(w.asks) == 0 {
		return
	}
	w.changes, w.values = w.changes[:0], w.values[:0]
	w.start(c.int32s(len(w.marks)))
	c.liveChanges()
	c.keepChanges()
	locs := slotsAt + c.spills + c.keeps
	w.refs, w.live, w.raw = cleared(w.refs, locs), cleared(w.live, (locs+63)/64), cleared(w.raw, (locs+63)/64)
	c.steps += len(w.changes)
	w.top, w.moved, w.check = 0, true, nil
	for i, m := range w.marks {
		for ; m != 0; m &= m - 1 {
			tick := int32(64*i + bits.TrailingZeros64(m))
			a := w.at(tick)
			for x := w.asks[a-1].changes; x != 0; x = w.changes[x-1].next {
				w.change(&w.changes[x-1])
			}
			c.mapsAt(tick, a)
		}
	}
	for _, p := range w.same {
		*p[0] = *p[1]
	}
}

// start has the walk find the ticks with an ask, which marks has, by next, of
// marks' length.
func (w *mapWalk) start(next []int32) {
	w.next = next
	to := w.end
	for i := len(next) - 1; i >= 0; i-- {
		if m := w.marks[i]; m != 0 {
			to = int32(64*i + bits.TrailingZeros64(m))
		}
		next[i] = to
	}
}

// at is 1 plus the index of the last ask of tick, one with an ask.
func (w *mapWalk) at(tick int32) int32 {
	i := w.asked[tick/3]
	for w.asks[i-1].tick != tick {
		i = w.asks[i-1].next
	}
	return i
}

// from is the first tick with an ask that is tick or past it, or end.
func (w *mapWalk) from(tick int32) int32 {
	i := int(tick >> 6)
	if m := w.marks[i] >> uint(tick&63); m != 0 {
		return tick + int32(bits.TrailingZeros64(m))
	}
	if i++; i < len(w.next) {
		return w.next[i]
	}
	return w.end
}

// lives notes that what adds by to location at's refs does from tick on to
// tick off: nothing where no call is between them.
func (w *mapWalk) lives(at, by, on, off int32) {
	if lo := w.from(on); lo < off {
		w.put(lo, at, by)
		w.put(w.from(off), at, -by)
	}
}

// put notes a change at tick, one with an ask or, for a change that no call is
// to see, end.
func (w *mapWalk) put(tick, at, by int32) {
	if tick < w.end {
		a := &w.asks[w.at(tick)-1]
		w.changes = append(w.changes, mapChange{at, by, a.changes})
		a.changes = int32(len(w.changes))
	}
}

// change makes x.
func (w *mapWalk) change(x *mapChange) {
	i := x.at
	was := w.refs[i]
	is := was + x.by
	w.refs[i] = is
	bit := uint64(1) << uint(i%64)
	if (was == 0) != (is == 0) {
		w.live[i/64] ^= bit
		w.top, w.moved = max(w.top, int(i/64)+1), true
	}
	if (was>>16 == 0) != (is>>16 == 0) {
		w.raw[i/64] ^= bit
		w.moved = true
	}
}

// mapsAt makes the maps of the asks of tick, i its last (at), of what is live
// now.
func (c *core) mapsAt(tick, i int32) {
	w := &c.cs.maps.walk
	if w.moved {
		w.plain, w.saves, w.moved = nil, nil, false
		for w.top > 0 && w.live[w.top-1] == 0 {
			w.top--
		}
	}
	for i != 0 {
		a := &w.asks[i-1]
		i = a.next
		if a.tick != tick {
			continue
		}
		if a.call == nil && !c.opts.PoisonSpills {
			if !a.saves && w.plain != nil {
				*a.to = w.plain
				continue
			}
			if a.saves && w.saves != nil && a.v == w.savesOf {
				*a.to = w.saves
				continue
			}
		}
		m := c.newMap()
		m.RegMask, m.RawRefMask = uint32(w.live[0]), uint32(w.raw[0])
		if w.top > 1 {
			m.SpillMask, m.RawSpillMask = w.live[1], w.raw[1]
			m.SpillWords = append(m.SpillWords, w.live[2:w.top]...)
			m.RawSpillWords = append(m.RawSpillWords, w.raw[2:w.top]...)
		}
		c.steps += 1 + w.top
		if (c.opts.PoisonSpills || c.wantedRef != nil) && c.checksMap() {
			c.checkMap(m, int(a.p), a.tick%3 == 1, a.tick%3 == 2)
		}
		if a.saves {
			c.nameSaves(m, a.v, int(a.p))
		}
		if a.call != nil {
			c.nameRecords(m, a.call)
		}
		*a.to = c.keepMap(m)
		switch {
		case a.call != nil:
		case a.saves:
			w.saves, w.savesOf = *a.to, a.v
		default:
			w.plain = *a.to
		}
	}
}

// liveChanges notes the calls that each value lives over which holds a
// reference in a location that is written, as wantedAt says.
func (c *core) liveChanges() {
	w, sc := &c.cs.maps.walk, &c.sc
	// By block ID, 1 plus the tick of the first call in it and the place the
	// next one starts at; none for a block with no call.
	at := c.int32s(2 * len(c.bstart))
	for i, b := range c.order {
		next := c.places
		if i+1 < len(c.order) {
			next = c.bstart[c.order[i+1].ID]
		}
		if tick := w.from(int32(3 * c.bstart[b.ID])); tick < int32(3*next) {
			at[2*b.ID], at[2*b.ID+1] = tick+1, int32(next)
		}
	}
	// By value ID, 1 plus the index in values.
	byID := c.int32s(max(len(sc.rec), len(c.ivs)))
	for _, iv := range c.scanSt.words {
		c.steps++
		// Few intervals have a call in them, which their places alone say.
		if w.from(int32(3*iv.start)) >= int32(3*iv.end+3) {
			continue
		}
		x := iv.v
		if x == nil || x.Type == ssa.Ptr && !isRawHeapRef(x) {
			continue
		}
		loc, by, ok := c.refAt(x)
		if !ok {
			continue
		}
		// It lives from where its interval begins: a phi with its block.
		start, end := int32(iv.start), int32(iv.end)
		on := 3*start + 3
		if x.Op == ssa.OpPhi {
			on = 3*start + 1
		}
		r := &sc.rec[x.ID]
		if r.xhead == 0 {
			w.lives(loc, by, on, 3*min(r.end, end)+2)
			continue
		}
		w.values = append(w.values, crossRef{loc, by, start, end})
		byID[x.ID] = int32(len(w.values))
		b := x.Block.ID
		if at[2*b] == 0 {
			continue
		}
		if x.Op == ssa.OpPhi {
			on = max(on, int32(3*c.bstart[b]))
		} else {
			on = max(on, int32(3*c.vpos[x.ID]+3))
		}
		if sc.live.has(b, x.ID, true) {
			// On into the next block with a call, whose turn below ends it
			// where it is not live into that.
			w.put(w.from(on), loc, by)
		} else {
			w.lives(loc, by, on, min(3*min(r.end, end)+2, 3*at[2*b+1]))
		}
	}
	if len(w.values) == 0 {
		return
	}
	// The blocks with a call, one after another: what is live into one and was
	// not out of the one before, which begins there, and the other way round; and
	// what is live into it and not out of it, which ends at its last use there.
	start, first := int32(0), int32(0)
	begins := func(id int) bool {
		if i := byID[id]; i != 0 {
			x := &w.values[i-1]
			on := 3 * start
			if x.start >= start {
				on++
			}
			w.put(w.from(on), x.at, x.by)
		}
		return true
	}
	ends := func(id int) bool {
		if i := byID[id]; i != 0 {
			x := &w.values[i-1]
			w.put(first, x.at, -x.by)
		}
		return true
	}
	block := 0
	dies := func(id int) bool {
		if i := byID[id]; i != 0 {
			x := &w.values[i-1]
			w.put(w.from(3*min(c.lastUse(id, block), x.end)+2), x.at, -x.by)
		}
		return true
	}
	prev := -1
	for _, b := range c.order {
		if at[2*b.ID] == 0 {
			continue
		}
		block, start, first = b.ID, int32(c.bstart[b.ID]), at[2*b.ID]-1
		c.steps += sc.live.changes(prev, block, begins, ends, dies)
		prev = block
	}
}

// refAt is the location of x, which holds a reference, for a map to name, and
// what it adds to the location's refs; false for none that is written.
func (c *core) refAt(x *ssa.Value) (at, by int32, ok bool) {
	if x.ID >= len(c.locs) || !c.hasLoc[x.ID] || c.isLazy(x) {
		// homeSpills marks some spilled values (e.g. entry pointer guards
		// and parameter loads) lazy after allocation without clearing
		// l.spill; they never store to l.spill so the slot holds stale data.
		return 0, 0, false
	}
	by = refTagged
	if x.Type != ssa.Tagged {
		by = refRaw
	}
	// A split value (loc) is in its slot from where it is made, and in its
	// register only to its last use, past which another value's word may be
	// there: the slot alone is named.
	switch l := c.locs[x.ID]; {
	case l.spill >= 0:
		return slotsAt + int32(l.spill), by, true
	case l.reg >= 0 && l.reg < 32:
		return int32(l.reg), by, true
	}
	return 0, 0, false
}

// keepChanges notes the calls whose maps are to name each keep cell: over each
// stretch of keepIvs, those of one cell that meet as one. The keep cells begin
// where the spill slots end. The one a call writes its result to is not live at
// the call: it holds an earlier value's word.
func (c *core) keepChanges() {
	if len(c.keepIvs) == 0 {
		return
	}
	w := &c.cs.maps.walk
	// By cell, 1 plus the first and the last place of the stretch it is in.
	open := c.int32s(2 * c.keeps)
	put := func(k int32) {
		if first, last := open[2*k]-1, open[2*k+1]-1; last > first {
			// Named for a call at its last place, past it or not.
			w.lives(slotsAt+int32(c.spills)+k, refTagged, 3*first+3, 3*last+3)
		}
		open[2*k], open[2*k+1] = 0, 0
	}
	for i := range c.keepIvs {
		ki := &c.keepIvs[i]
		k := ki.spill
		if open[2*k] != 0 && ki.start >= open[2*k+1] {
			put(k)
		}
		if open[2*k] == 0 {
			open[2*k] = ki.start + 1
		}
		open[2*k+1] = max(open[2*k+1], ki.end+1)
	}
	for k := range int32(c.keeps) {
		if open[2*k] != 0 {
			put(k)
		}
	}
}

// nameSaves has m, the map of a call of v at place p, name the slots that the
// call saves the registers live over it to (savesOf), and no register.
func (c *core) nameSaves(m *abi.SafepointBuilder, v *ssa.Value, p int) {
	m.RegMask, m.RawRefMask = 0, 0
	if c.opts.PoisonSpills {
		c.noteSaves(v, p)
	}
	if v == nil {
		return
	}
	for _, sv := range c.savesOf(v) {
		if sv.frame != 0 || sv.slot < 0 {
			continue
		}
		if sv.float || sv.wide {
			m.ClearRawSpill(sv.slot)
			if sv.wide {
				m.ClearRawSpill(sv.slot + 1)
			}
			continue
		}
		if sv.id >= 0 && sv.id < len(c.ivs) {
			if x := c.ivs[sv.id].v; x != nil && x.Block != nil && v.Block != nil && !c.wantedAt(x, v.Block, p, false) {
				m.ClearRawSpill(sv.slot)
				continue
			}
		}
		if sv.rawRef {
			m.SetRawSpill(sv.slot)
		} else {
			m.ClearRawSpill(sv.slot)
			if sv.tagged {
				m.SetSpillLive(sv.slot)
			}
		}
	}
}

// nameRecords has m name what the records of native call st are read from,
// which Go makes the caller's frame of while the callee runs or as it returns.
func (c *core) nameRecords(m *abi.SafepointBuilder, st *abi.CallState) {
	live := func(rec *abi.CallRecord) {
		switch rec.Num.Kind {
		case abi.ExitSpill:
			m.SetSpillLive(int(rec.Num.N))
		case abi.ExitObjectSpill:
			m.SetRawSpill(int(rec.Num.N))
		case abi.ExitKeepWord:
			m.SetSpillLive(int(rec.Num.N) - c.spillBase())
		}
	}
	for i := range st.Records {
		live(&st.Records[i])
	}
	if st.Shared != 0 {
		st.Frame.EachCall(st.Shared, live)
	}
}

// changes calls begins with each value live into block b and not out of block
// prev, -1 for none, ends with each live out of prev and not into b, and then
// dies with each live into b and not out of it, all of which say to go on, and
// returns the words it looked at.
func (s *blockSets) changes(prev, b int, begins, ends, dies func(id int) bool) int {
	if s.words == 0 {
		if s.builder == nil {
			return 0
		}
		out := s.builder.Empty()
		if prev >= 0 {
			out = s.out[prev]
		}
		s.builder.Added(s.in[b], out, ends)
		s.builder.Added(out, s.in[b], begins)
		s.builder.Added(s.out[b], s.in[b], dies)
		return 0
	}
	in, out := s.rows[2*b*s.words:(2*b+1)*s.words], s.rows[(2*b+1)*s.words:(2*b+2)*s.words]
	for i, w := range in {
		var was uint64
		if prev >= 0 {
			was = s.rows[(2*prev+1)*s.words+i]
		}
		for x := was ^ w; x != 0; x &= x - 1 {
			k := bits.TrailingZeros64(x)
			if id := int(s.ids[64*i+k]); w>>k&1 != 0 {
				begins(id)
			} else {
				ends(id)
			}
		}
		for x := w &^ out[i]; x != 0; x &= x - 1 {
			dies(int(s.ids[64*i+bits.TrailingZeros64(x)]))
		}
	}
	return s.words
}

// cleared is n zeros, in s's memory where they fit.
func cleared[T any](s []T, n int) []T {
	if cap(s) < n {
		return make([]T, n, n+n/4)
	}
	s = s[:n]
	clear(s)
	return s
}

package heap

import (
	"runtime"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// To ask Go's collector whether something is still referred to costs several times what
// giving a value does otherwise (weak.Make), and most values are dropped soon. So the
// cells of those given one after another share the question: they are linked in a ring,
// and one weak pointer names the first. It is found dead once none of them is kept. A
// ring found alive is broken up: its cells have a weak pointer each from then on, and name
// no other, so that a value the host keeps holds those given beside it for one cycle of
// Go's, and none for good.
//
// Only who has the runtime touches what a cell names. The host's goroutines have cells
// alone.

const (
	// groupMost is how many cells a group has at the most. A runtime's first have
	// fewer, for most runtimes of a host with many are given next to nothing.
	groupMost, groupFirst = 32, 4
	// groupSizes is how many sizes there are from groupFirst to groupMost, each twice the last.
	groupSizes = 4
	// groupBytes is how much may be allocated from a group's first cell to its last, on
	// both heaps: about what one kept value may hold for a cycle that the host has dropped.
	// A value of more has a group to itself.
	groupBytes = 256 << 10
)

// groupEntry is a group as its table has it. The slots of its cells are those of slots,
// up to n, that are in use and grouped still, for a value numbered first to last: one let
// go of by hand may have been given again.
type groupEntry struct {
	group       weak.Pointer[RootCell] // its first cell
	first, last uint32                 // hostRootSlot.no
	n           uint32
	judged      bool // the answer of the first look after a mark is counted (groupFit)
	thrown      bool // one of its cells is an error of Go's (NoteThrown)
	slots       []uint32
}

// rootGroups are the groups of a heap's cells, in the order they were begun.
type rootGroups struct {
	list     []groupEntry
	single   int  // how many slots in use are in none
	size     int  // how many cells the next is to have,
	most     int  // and at the most, by what fit has counted
	filling  bool // the last takes more cells,
	from     uint64
	inMark   bool // and was begun while Go marked, or not, with so many cycles counted and
	passed   uint64
	lookedAt uint64 // what had been allocated as Joins was last false
	left     int    // of the groups before this one some are to be broken up yet
	marked   uint64 // Go's collector has marked since so many values had been given (made),
	armed    uint64 // how many had been as a cycle was last seen to have run (CycleSeen),
	sawAt    uint64 // and how many had been as sawN cycles were counted
	sawN     uint64
	before   groupSample // what had been as the host was last given a value before the last cycle ended, or earlier,
	now      groupSample // and as it was last given one since
	fit      groupFit
	weaks    uint64 // how many weak pointers were made for the values,
	share    uint64 // what those took of each value's bytes, of some thousands (noteWeaks),
	shareAt  uint64 // how many values had been made by then,
	weaksAt  uint64 // and weak pointers
	hosts    uint64 // how many cycles the host had had Go run as HostCollects was last called,
	hostMade uint64 // and how many values had been given
}

// groupSample is what had been as now of Go's cycles had ended and none marked: a cycle that
// has ended since had its whole mark after that.
type groupSample struct {
	cycles, given, allocated uint64
}

// join has cell, made now for the slot idx, join a group.
func (h *Heap) join(idx uint32, cell *RootCell) {
	t := &h.hostRoots
	g := &t.groups
	marks := h.GoMarks != nil && h.GoMarks()
	made := h.madeAll()
	var first *RootCell
	if g.filling {
		// Read while Go marks the group would live for that cycle: one that was begun in
		// this mark does so anyway.
		if e := &g.list[len(g.list)-1]; made-g.from < groupBytes && (!marks || g.inMark && g.passed == gopace.Passed()) {
			first = e.group.Value()
		}
	}
	if first == nil {
		if g.size == 0 {
			g.size, g.most = groupFirst, groupMost
		}
		first = cell
		cell.next = cell
		t.at(idx).first = onlyOne
		g.list = append(g.list, groupEntry{group: h.weakCell(cell), first: uint32(t.made - 1), slots: make([]uint32, g.size)})
		g.size = min(2*g.size, g.most)
		g.filling, g.from, g.inMark = true, made, marks
		if marks {
			g.passed = gopace.Passed()
		}
	} else {
		cell.next, first.next = first.next, cell
		if e := &g.list[len(g.list)-1]; e.n == 1 {
			if s := t.slotOf(e, 0); s != nil {
				s.first = firstOfSome
			}
		}
	}
	e := &g.list[len(g.list)-1]
	e.slots[e.n], e.last = idx, uint32(t.made-1)
	e.n++
	if int(e.n) == len(e.slots) {
		g.filling = false
	}
}

// weakCell is a weak pointer to cell.
func (h *Heap) weakCell(cell *RootCell) weak.Pointer[RootCell] {
	h.hostRoots.groups.weaks++
	return weak.Make(cell)
}

// noteWeaks settles the share of the weak pointers' bytes that a value has, now that made
// have been made. It is one of its own and a part of its group's at the most: those of the
// values given before the last look may be made after it, and few be given since.
func (g *rootGroups) noteWeaks(made uint64) {
	if n := made - g.shareAt; n >= 4096 {
		g.share = min(weakBytes*(g.weaks-g.weaksAt)/n, weakBytes+weakBytes/groupFirst)
		g.shareAt, g.weaksAt = made, g.weaks
	}
}

// leave takes cell, which the host lets go of by hand, out of its group: a copy of the value
// would else hold all the others. The group's first stays in it: it is what the weak pointer
// names.
func (c *RootCell) leave() {
	p := c
	for p.next != c {
		p = p.next
	}
	p.next, c.next = c.next, nil
}

// Joins reports whether the next value the host is given joins one given before, with
// little allocated since the last time this was not so: that a cycle of Go's has ended
// need not be asked for each of many small ones.
func (h *Heap) Joins() bool {
	g := &h.hostRoots.groups
	if made := h.madeAll(); !g.filling || made-g.lookedAt >= groupBytes/8 {
		g.lookedAt = made
		return false
	}
	return true
}

// slotOf is the slot of e's cell numbered i, or nil if that is let go of.
func (t *hostRootTable) slotOf(e *groupEntry, i uint32) *hostRootSlot {
	s := t.at(e.slots[i])
	if s == nil || !s.inUse || !s.grouped || s.no-e.first > e.last-e.first {
		return nil
	}
	return s
}

// lookAtGroups lets go of the slots of the groups that Go's collector has found dead, and
// has those broken up, bit by bit (breakSome), that it has found alive. The groups an
// earlier look has left come first, for the older ones would else wait for as long as each
// cycle brings more than are broken up until the next.
func (h *Heap) lookAtGroups() (freed int) {
	t := &h.hostRoots
	g := &t.groups
	marks := h.GoMarks != nil && h.GoMarks()
	if n := gopace.Cycles(); !marks && n > g.now.cycles {
		g.before = g.now
		g.now = groupSample{n, t.made, h.madeAll()}
	}
	told := g.told(marks)
	to, left := 0, 0
	last := len(g.list) - 1
	for i := range g.list {
		if i == g.left {
			left = to
		}
		e := &g.list[i]
		if e.n == 0 {
			continue // broken up
		}
		dead := e.group.Value() == nil
		if !e.judged && i != last && (dead || int32(e.first-uint32(told)) < 0) {
			if e.judged = true; int(e.n) == g.most {
				g.fit.group(e.first, int(e.n), !dead)
			}
		}
		if dead {
			for j := range e.n {
				if s := t.slotOf(e, j); s != nil && h.freeSlot(e.slots[j], s.gen) {
					freed++
				}
			}
			if i == last {
				g.filling = false
			}
			continue
		}
		if to != i {
			g.list[to] = *e
		}
		to++
	}
	if g.left > last {
		left = to
	}
	clear(g.list[to:])
	g.list = g.list[:to]
	if g.left = left; left == 0 {
		// Those there were to break up are done with: the next may be behind them.
		for g.left = to; g.left > 0 && int32(g.list[g.left-1].first-uint32(g.marked)) >= 0; {
			g.left-- // Go has not marked since it was begun
		}
	}
	if g.left != 0 {
		h.wait()
	}
	t.found += uint64(freed)
	return freed
}

// breakSome breaks up the next n groups that are to be. The youngest is first, and of each
// the last cell: Go has what is asked about a span's objects in a list by their addresses,
// which it goes along, and so finds the place at its head. A group read while Go marks
// lives for that cycle; but it is read for this only once.
func (h *Heap) breakSome(n int) {
	g := &h.hostRoots.groups
	for ; n > 0 && g.left > 0; n-- {
		g.left--
		h.breakUp(&g.list[g.left])
	}
}

// HostCollects lets go of what the host has dropped, as it has the heap collected. It looks
// though Go marks, if the host has had Go run a cycle since it last came here: that one is to
// be told of now (SweepDroppedSinceCycle). Then it breaks up all the groups there are that a
// whole mark of Go's has found alive, so that the next cycle tells of each value: that of a
// cycle the host has had Go run is one for all that was there as the host last came here.
//
// That only says which groups are broken up, and no value goes by it. One is let go of where
// Go has cleared the weak pointer to its cell, or to its group, whose cells lead to one
// another: never while the host has the value or a copy of it, wherever, for each has the
// cell, whenever it was made and whoever had the cycle run.
func (h *Heap) HostCollects() {
	if h.hostRoots.liveCount == 0 {
		return
	}
	g := &h.hostRoots.groups
	told := g.marked
	if hosts := gopace.HostCycles(); hosts != g.hosts {
		told = max(told, g.hostMade)
		g.hosts = hosts
		h.SweepDroppedSinceCycle()
	} else {
		h.SweepDroppedHostRoots()
	}
	g.hostMade = h.hostRoots.made
	for i := len(g.list) - 1; i >= 0; i-- {
		if e := &g.list[i]; int32(e.last-uint32(told)) < 0 {
			h.breakUp(e)
		}
	}
}

// breakUp gives each cell of e's group a weak pointer of its own. What the host has dropped
// of them the next cycle tells: they are numbered as if they were given now (isYoung).
func (h *Heap) breakUp(e *groupEntry) {
	t := &h.hostRoots
	if e.n == 0 {
		return
	}
	first := e.group.Value()
	if first == nil {
		return // it has died since: the next look lets go of its slots
	}
	if t.groups.filling && e == &t.groups.list[len(t.groups.list)-1] {
		t.groups.filling = false
	}
	no := uint32(t.made)
	t.made++
	t.asks.made++ // a number of its own, for no value the host was given
	t.broke = true
	for cell := first.next; cell != nil; { // the last one given first, and the first at the end
		if s := t.at(cell.slot); s != nil && s.inUse && s.grouped && s.gen == cell.gen {
			t.singles.add(singleCell{cell: h.weakCell(cell), idx: cell.slot, gen: s.gen})
			s.grouped, s.judged, s.no = false, false, no
			t.groups.single++
		}
		cell.next, cell = nil, cell.next
	}
	*e = groupEntry{}
	runtime.KeepAlive(first)
}

// BreakGroups breaks up all groups at once, for a caller that is to have Go's collector run
// and then to be told of each value by itself, and reports whether there were any.
func (h *Heap) BreakGroups() bool {
	g := &h.hostRoots.groups
	some := false
	for i := len(g.list) - 1; i >= 0; i-- {
		if e := &g.list[i]; e.n != 0 {
			h.breakUp(e)
			some = true
		}
	}
	g.left = 0
	return some
}

// noteMarked notes, with passed cycles counted, what had been given before the last whole
// mark that is known of.
func (g *rootGroups) noteMarked(made, passed uint64) {
	if passed >= g.sawN+2 {
		if g.sawN != 0 {
			g.marked = max(g.marked, g.sawAt)
		}
		g.sawAt, g.sawN = made, passed
	}
}

// sample notes what there is as the host is given a value, for the next cycle of Go's to
// have its whole mark after (groupSample).
func (h *Heap) sample() {
	if g := &h.hostRoots.groups; (h.GoMarks == nil || !h.GoMarks()) && gopace.Cycles() == g.now.cycles {
		g.now.given, g.now.allocated = h.hostRoots.made, h.madeAll()
	}
}

// told is how many values had been given before the last whole mark: of those a weak pointer
// says whether they are kept. While Go marks it may have them for alive that the last mark
// found dead, or that were given since.
func (g *rootGroups) told(marks bool) uint64 {
	if marks {
		return g.marked
	}
	return max(g.marked, g.before.given)
}

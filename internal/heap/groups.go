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
// Go's, and none for good. Where the weak pointers weigh more than what is held so, it is
// made two rings instead, and each of these that is found alive two again, until a cell is
// alone (halve): a value that is kept then holds fewer with each cycle, and none after five
// more. Which of both is done goes by what the host is given and keeps (groupWay).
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
	twin        bool // the younger half of a whole group, which the other comes after: what Go says of them is not counted yet
	slots       []uint32
}

// groupList is groups in the order of their numbers.
type groupList struct {
	list []groupEntry
	left int // of the groups before this one some are to be broken up yet
}

// rootGroups are the groups of a heap's cells, in the order they were begun, and the halves
// of those that were broken up, in that order.
type rootGroups struct {
	groupList
	halves   groupList
	sure     int  // how many of both the last look knew to have a value that is kept
	single   int  // how many slots in use are in none
	size     int  // how many cells the next is to have,
	most     int  // and at the most, by what fit has counted
	filling  bool // the last takes more cells,
	from     uint64
	inMark   bool // and was begun while Go marked, or not, with so many cycles counted and
	passed   uint64
	lookedAt uint64 // what had been allocated as Joins was last false
	marked   uint64 // Go's collector has marked since so many values had been given (made),
	armed    uint64 // how many had been as a cycle was last seen to have run (CycleSeen),
	sawAt    uint64 // and how many had been as sawN cycles were counted
	sawN     uint64
	before   groupSample // what had been as the host was last given a value before the last cycle ended, or earlier,
	now      groupSample // and as it was last given one since
	fit      groupFit
	way      groupWay
	weaks    uint64 // how many weak pointers were made for the values,
	share    uint64 // what those took of each value's bytes, of some thousands (noteWeaks),
	sharedAt uint64 // how many numbers had been taken by then,
	shareAt  uint64 // and values given,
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

// noteWeaks settles the share of the weak pointers' bytes that a value has, now that so many
// have been given, and took more numbers were taken by groups broken up. It is one of its own
// and a part of its group's at the most: those of the values given before the last look may
// be made after it, and few be given since, or none.
func (g *rootGroups) noteWeaks(given, took uint64) {
	if given+took-g.sharedAt >= 4096 {
		g.share = min(weakBytes*(g.weaks-g.weaksAt)/max(given-g.shareAt, 1), weakBytes+weakBytes/groupFirst)
		g.sharedAt, g.shareAt, g.weaksAt = given+took, given, g.weaks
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
	g.sure = 0
	freed = h.lookAt(&g.groupList, told, true) + h.lookAt(&g.halves, told, false)
	if g.toBreak() {
		h.wait()
	}
	t.found += uint64(freed)
	return freed
}

// toBreak reports whether some groups, or halves of them, are to be broken up yet.
func (g *rootGroups) toBreak() bool { return g.left|g.halves.left != 0 }

// lookAt is lookAtGroups for those of l, which are whole ones or halves.
func (h *Heap) lookAt(l *groupList, told uint64, whole bool) (freed int) {
	t := &h.hostRoots
	g := &t.groups
	to, left := 0, 0
	last := len(l.list) - 1
	twin, lives := false, false // the one before is one, and is alive
	for i := range l.list {
		if i == l.left {
			left = to
		}
		e := &l.list[i]
		if e.n == 0 {
			twin = false
			continue // broken up
		}
		dead := e.group.Value() == nil
		if twin {
			g.way.pair(lives, !dead)
		}
		// Of a half that is alive a whole mark has to have told, and of the other, numbered next.
		if twin, lives = e.twin && (dead || int32(e.first+1-uint32(told)) < 0), !dead; twin {
			e.twin = false
		}
		if whole && !e.judged && i != last && (dead || int32(e.first-uint32(told)) < 0) {
			if e.judged = true; int(e.n) == g.most {
				g.fit.group(e.first, int(e.n), !dead)
			}
			if g.way.halves && !dead {
				g.way.came[0]++
			}
		}
		if dead {
			for j := range e.n {
				if s := t.slotOf(e, j); s != nil && h.freeSlot(e.slots[j], s.gen) {
					freed++
				}
			}
			if whole && i == last {
				g.filling = false
			}
			continue
		}
		if int32(e.first-uint32(told)) < 0 {
			g.sure++
		}
		if to != i {
			l.list[to] = *e
		}
		to++
	}
	if l.left > last {
		left = to
	}
	clear(l.list[to:])
	l.list = l.list[:to]
	if c := cap(l.list); !whole && c > 64 && to < c/4 {
		// Each value kept was in a half of its own or nearly, and is in none now.
		l.list = append(make([]groupEntry, 0, 2*to), l.list...)
	}
	if l.left = left; left == 0 {
		// Those there were to break up are done with: the next may be behind them.
		for l.left = to; l.left > 0 && int32(l.list[l.left-1].first-uint32(g.marked)) >= 0; {
			l.left-- // Go has not marked since it was begun
		}
	}
	return freed
}

// breakSome breaks up the next n groups that are to be, and as many halves, for a host that
// is given a group with each value would else come to none of these. The youngest is first,
// and of each the last cell: Go has what is asked about a span's objects in a list by their
// addresses, which it goes along, and so finds the place at its head. A group read while Go
// marks lives for that cycle; but it, and each half, is read for this only once.
func (h *Heap) breakSome(n int) {
	g := &h.hostRoots.groups
	for ; n > 0 && g.toBreak(); n-- {
		for _, l := range [...]*groupList{&g.groupList, &g.halves} {
			if l.left == 0 {
				continue
			}
			l.left--
			if g.way.halves {
				h.halve(&l.list[l.left])
			} else {
				h.breakUp(&l.list[l.left])
			}
		}
	}
}

// halve makes two groups of the cells of e's, those given first and the others, which the
// next cycle tells of: one more weak pointer, where each cell would have had its own. So
// one that is kept among 32 costs five, over as many cycles, each of which tells of half of
// those beside it that are left. A cell that is left alone is in no group.
func (h *Heap) halve(e *groupEntry) {
	t := &h.hostRoots
	g := &t.groups
	if e.n == 0 {
		return
	}
	first := e.group.Value()
	if first == nil {
		return // it has died since: the next look lets go of its slots
	}
	if g.filling && e == &g.list[len(g.list)-1] {
		g.filling = false
	}
	group, whole := e.group, int(e.n) == groupMost
	*e = groupEntry{} // before the list it is in grows
	n := 1
	for c := first.next; c != first; c = c.next {
		n++
	}
	old := groupEntry{group: group, slots: make([]uint32, 0, n-n/2), judged: true}
	if n > 1 {
		// From the last one given on: the first n/2 are the younger half.
		young := groupEntry{slots: make([]uint32, 0, n/2), judged: true, twin: whole}
		c := first.next
		newest := c
		for range n/2 - 1 {
			c = c.next
		}
		rest := c.next
		c.next = newest // c, the oldest of them, is their first
		young.group = h.weakCell(c)
		t.at(c.slot).first = firstOfSome
		h.enlist(&young, c)
		first.next = rest // which is first itself where it is left alone
	}
	h.enlist(&old, first)
	runtime.KeepAlive(first)
}

// enlist numbers the cells of the ring that first begins as if they were given now, and has
// them in the halves, or, for one alone, among those in no group.
func (h *Heap) enlist(e *groupEntry, first *RootCell) {
	t := &h.hostRoots
	no := uint32(t.made)
	t.made++
	t.took++ // a number of its own, for no value the host was given
	t.asks.made++
	t.broke = true
	if first.next == first {
		s := t.at(first.slot)
		first.next = nil
		if s == nil || !s.inUse || !s.grouped || s.gen != first.gen {
			return
		}
		t.singles.add(singleCell{cell: e.group, idx: first.slot, gen: s.gen})
		s.grouped, s.first, s.judged, s.no = false, notFirst, true, no
		t.groups.single++
		return
	}
	for c := first; ; {
		if s := t.at(c.slot); s != nil && s.inUse && s.grouped && s.gen == c.gen {
			s.no = no
			e.slots, e.thrown = append(e.slots, c.slot), e.thrown || c.thrown
		}
		if c = c.next; c == first {
			break
		}
	}
	if e.first, e.last, e.n = no, no, uint32(len(e.slots)); e.n != 0 {
		t.groups.halves.list = append(t.groups.halves.list, *e)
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
	for i := len(g.halves.list) - 1; i >= 0; i-- {
		h.breakUp(&g.halves.list[i]) // each is of a group that was found alive
	}
	g.halves.left = 0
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
	if g := &t.groups; g.filling && e == &g.list[len(g.list)-1] {
		t.groups.filling = false
	}
	no := uint32(t.made)
	t.made++
	t.took++ // a number of its own, for no value the host was given
	t.asks.made++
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
	for _, l := range [...]*groupList{&g.groupList, &g.halves} {
		for i := len(l.list) - 1; i >= 0; i-- {
			if e := &l.list[i]; e.n != 0 {
				h.breakUp(e)
				some = true
			}
		}
		l.left = 0
	}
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

package heap

import (
	"math"
	"unsafe"
)

// A scope has the values that the host was given within it, until it ends. They share its
// cell, which the end marks as released: nothing is made for each, neither a cell nor a slot
// nor a weak pointer, and Go's collector has nothing to find out. What a scope has lies in
// blocks of the heap's own, in memory where Go's collector finds no pointer, and not in the
// handle stack, which is cut back as a call ends: a value read of a scope's within a call
// that was begun within the scope is there after it.
//
// The heap knows nothing of the scopes themselves. One the host loses without having ended
// it leaves its blocks, and what they name, until the heap is closed.

// Scope is what the host holds of one. The zero Scope is one that has nothing.
type Scope struct {
	cell RootCell    // first: a value of the scope names it, and has the whole by that (scopeOf)
	last *scopeBlock // the one that is filled, whose number is the cell's slot; nil where there is none yet
}

const (
	scopeEach  = 7   // the values of a block, which is 64 bytes
	scopeChunk = 128 // the blocks of a chunk, 8 KB
)

// scopeBlock has some of one scope's values, or is free: then it has none.
type scopeBlock struct {
	_    [0]func() // no equality function: nobody compares two
	vals [scopeEach]Value
	next uint32 // the scope's one before it, or the next free one; 0 for none
	n    uint8  // how many it has: what lies behind them is not read
	told bool   // it is among the grown
}

type scopeTable struct {
	chunks []*[scopeChunk]scopeBlock // nil where one was given back
	free   uint32                    // the first of the free ones, by its number, which is its place plus 1
	used   int                       // how many are not
	grown  []uint32                  // those that have got a value since the last collection
}

func (t *scopeTable) block(no uint32) *scopeBlock {
	return &t.chunks[(no-1)/scopeChunk][(no-1)%scopeChunk]
}

// Begin begins s, a zero Scope. The heap need not be told.
func (s *Scope) Begin() { s.cell.scope = true }

// IsScope reports whether c is a scope's cell, which all its values share.
func (c *RootCell) IsScope() bool { return c.scope }

// scopeOf is the scope whose cell c is.
func scopeOf(c *RootCell) *Scope { return (*Scope)(unsafe.Pointer(c)) }

// KeepInScope has the scope whose cell c is keep val until it ends. It has not yet.
func (h *Heap) KeepInScope(c *RootCell, val Value) {
	s := scopeOf(c)
	b := s.last
	if b == nil || b.n == scopeEach {
		b = h.scopes.take(s)
	}
	b.vals[b.n] = val
	b.n++
	if !b.told {
		b.told = true
		h.scopes.grown = append(h.scopes.grown, c.slot)
	}
}

// take gives s another block.
//
//go:noinline
func (t *scopeTable) take(s *Scope) *scopeBlock {
	if t.free == 0 {
		t.more()
	}
	no := t.free
	b := t.block(no)
	t.free, b.next = b.next, s.cell.slot
	t.used++
	s.last, s.cell.slot = b, no
	return b
}

// more makes a chunk, where one was given back or behind them all.
func (t *scopeTable) more() {
	c := 0
	for c < len(t.chunks) && t.chunks[c] != nil {
		c++
	}
	if c == len(t.chunks) {
		t.chunks = append(t.chunks, nil)
	}
	t.chunks[c] = new([scopeChunk]scopeBlock)
	t.freeOf(c)
}

// freeOf adds the free blocks of chunk c, and reports how many those are.
func (t *scopeTable) freeOf(c int) (n int) {
	for i := scopeChunk - 1; i >= 0; i-- {
		if b := &t.chunks[c][i]; b.n == 0 {
			b.next, t.free = t.free, uint32(c*scopeChunk+i+1)
			n++
		}
	}
	return n
}

// Lend has the scope whose cell c is have what from names, a cell of none, and reports false
// where it has another already. The scope keeps from itself, and so nothing need be told the
// heap: it can be asked while another goroutine collects.
func (c *RootCell) Lend(from *RootCell) bool {
	if c.next == from {
		return true
	}
	if c.next != nil || from.IsScope() || from.lent == math.MaxUint8 {
		return false
	}
	c.next = from
	from.lent++
	return true
}

// Ends ends the scope whose cell c is where the heap need not be told, and reports whether
// it was so.
func (c *RootCell) Ends() bool {
	if c.Released() {
		return true
	}
	if c.slot != 0 || c.holds || c.next != nil && c.next.lent == 1 && c.next.Released() {
		return false
	}
	if c.next != nil {
		c.next.lent--
		c.next = nil
	}
	c.setReleased()
	return true
}

// CloseScope ends the scope whose cell c is, if it has not ended: its values name nothing
// any more, and what they alone kept is garbage.
func (h *Heap) CloseScope(c *RootCell) {
	if c.Released() {
		return
	}
	c.setReleased()
	if from := c.next; from != nil {
		c.next = nil
		if from.lent--; from.lent == 0 && from.Released() {
			h.letGo(from)
		}
	}
	s, t := scopeOf(c), &h.scopes
	for no := c.slot; no != 0; {
		b := t.block(no)
		next := b.next
		b.n, b.next, t.free = 0, t.free, no
		t.used--
		no = next
	}
	s.last, c.slot = nil, 0
}

// ScopeBytes is what the blocks take that the open scopes have.
func (h *Heap) ScopeBytes() int64 { return int64(h.scopes.used) * int64(unsafe.Sizeof(scopeBlock{})) }

// trace visits what the open scopes have: a minor collection's only what came since the
// last, and the rest of the blocks where that lies.
func (t *scopeTable) trace(v *Visitor, mutateState bool) {
	if v.PassesSeen() {
		for _, no := range t.grown {
			if t.chunks[(no-1)/scopeChunk] != nil {
				b := t.block(no)
				for _, val := range b.vals[:b.n] {
					v.VisitValue(val)
				}
			}
		}
	} else {
		t.each(v.VisitValue)
	}
	if mutateState && v.Sweeps() {
		for _, no := range t.grown {
			if t.chunks[(no-1)/scopeChunk] != nil {
				t.block(no).told = false
			}
		}
		t.grown = t.grown[:0]
		if v.isMajor {
			t.giveBack()
		}
	}
}

func (t *scopeTable) each(fn func(Value)) {
	if t.used == 0 {
		return
	}
	for _, c := range t.chunks {
		if c == nil {
			continue
		}
		for i := range c {
			b := &c[i]
			for _, val := range b.vals[:b.n] {
				fn(val)
			}
		}
	}
}

// giveBack lets go of the chunks where no block is used, where most are not. None is among
// the grown then.
func (t *scopeTable) giveBack() {
	has := 0
	for _, c := range t.chunks {
		if c != nil {
			has++
		}
	}
	if has < 2 || 2*t.used > has*scopeChunk {
		return
	}
	t.free = 0
	for c := len(t.chunks) - 1; c >= 0; c-- {
		if t.chunks[c] == nil {
			continue
		}
		was := t.free
		if t.freeOf(c) == scopeChunk && c != 0 {
			t.chunks[c], t.free = nil, was
		}
	}
	for n := len(t.chunks); t.chunks[n-1] == nil; n-- {
		t.chunks = t.chunks[:n-1]
	}
}

// Cell is the cell that the values of s share.
func (s *Scope) Cell() *RootCell { return &s.cell }

// End marks a scope's cell as released, of a heap that is closed or of a scope that has
// nothing.
func (c *RootCell) End() { c.setReleased() }

// setReleased is released's Store of a scope's cell, which no other goroutine asks at the
// same time: the host uses a value on one alone, and the heap has no scope's cell.
func (c *RootCell) setReleased() { *(*uint32)(unsafe.Pointer(&c.released)) = 1 }

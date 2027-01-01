package mir

import (
	"fmt"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// mapTable is what the maps of a compile's calls (abi.SafepointMap) are made
// in: m is the one being made, whose lists are the table's buffers, and the rest
// finds one made before that is alike, as those of the calls in a stretch that
// makes and ends no value are. By head, a map's hash leads to the last of its
// chain in made, 1 plus its index, or 0.
type mapTable struct {
	m    abi.SafepointBuilder
	head []int32
	made []madeMap
	live []int32 // eachRefIv's
	uses []int32 // sortUses'
	keys []uint64
}

type madeMap struct {
	hash uint64
	m    *abi.SafepointMap
	next int32
}

// release lets go of the maps, which are their code's.
func (t *mapTable) release() {
	clear(t.head)
	clear(t.made)
	t.made = t.made[:0]
}

func (t *mapTable) bytes() int {
	return capBytes(t.m.SpillWords) + capBytes(t.m.RawSpillWords) + capBytes(t.head) + capBytes(t.made) + capBytes(t.live) + capBytes(t.uses) + capBytes(t.keys)
}

// newMap is an empty map to make, good until the next is made.
func (c *core) newMap() *abi.SafepointBuilder {
	m := &c.cs.maps.m
	m.Reset()
	return m
}

// keepMap returns the map that the code keeps for m, which newMap gave: one
// like it that another call has, or a copy; nil for nil.
func (c *core) keepMap(m *abi.SafepointBuilder) *abi.SafepointMap {
	kept, _ := c.keepMapAt(m)
	return kept
}

// keepMapAt is keepMap, with -1 for the shared EmptySafepoint, 1 plus the
// map's index in the table for a non-empty map, or 0 for nil.
func (c *core) keepMapAt(m *abi.SafepointBuilder) (*abi.SafepointMap, int32) {
	if m == nil {
		return nil, 0
	}
	m.Trim()
	if m.Empty() {
		return &abi.EmptySafepoint, -1
	}
	t := &c.cs.maps
	h := mapHash(m)
	if len(t.head) != 0 {
		for i := t.head[h&uint64(len(t.head)-1)]; i != 0; i = t.made[i-1].next {
			if e := &t.made[i-1]; e.hash == h && m.SameMap(e.m) {
				return e.m, i
			}
		}
	}
	if len(c.mapSlab) == cap(c.mapSlab) {
		c.mapSlab = make([]abi.SafepointMap, 0, max(min(2*cap(c.mapSlab), 64), 2))
	}
	var extra *uint64
	if len(m.SpillWords) > 0 || len(m.RawSpillWords) > 0 {
		extra = c.ownPackedWords(m.SpillWords, m.RawSpillWords)
	}
	c.mapSlab = append(c.mapSlab, abi.SafepointMap{
		RegMask:      m.RegMask,
		RawRefMask:   m.RawRefMask,
		SpillMask:    m.SpillMask,
		RawSpillMask: m.RawSpillMask,
		Extra:        extra,
	})
	kept := &c.mapSlab[len(c.mapSlab)-1]
	t.made = append(t.made, madeMap{hash: h, m: kept})
	if len(t.made) > len(t.head) {
		t.head = make([]int32, max(2*len(t.head), 16))
		for i := range t.made {
			t.chain(i)
		}
	} else {
		t.chain(len(t.made) - 1)
	}
	return kept, int32(len(t.made))
}

// placesKept is how many places at most mapAt hashes when direct indexing is
// skipped for very large functions.
const placesKept = 512

// placesDirect is the place count up to which mapAt direct-indexes placeMaps
// so cold stubs do not collide and re-sweep refIvs.
const placesDirect = 4096

// mapAt is the map of the calls made at place p, make's, kept: the one made for
// the last such call, as an operation's calls come one after another, its cold
// ones after all the code. Of the calls that save the registers which live past
// them (saves) it is another than of those whose routine does.
func (c *core) mapAt(p int, saves bool, make func() *abi.SafepointBuilder) *abi.SafepointMap {
	if p < 0 || p >= c.places {
		return c.keepMap(make())
	}
	if c.places <= placesDirect {
		if c.placeMaps == nil {
			c.placeMaps = c.int32s(2 * c.places)
		}
		slot := 2 * p
		if saves {
			slot++
		}
		if k := c.placeMaps[slot]; k != 0 {
			m := &abi.EmptySafepoint
			if k > 0 {
				m = c.cs.maps.made[k-1].m
			}
			if c.opts.PoisonSpills {
				if again := make(); again == nil {
					panic(&AllocationError{fmt.Sprintf("a call at %d has no map, where one before it has", p)})
				} else if again.Trim(); !again.SameMap(m) {
					panic(&AllocationError{fmt.Sprintf("the maps of two calls at %d are %+v and %+v", p, *m, *again)})
				}
			}
			return m
		}
		m, k := c.keepMapAt(make())
		if m != nil {
			c.placeMaps[slot] = k
		}
		return m
	}
	if c.placeMaps == nil {
		n := 16
		for n < c.places && n < placesKept {
			n *= 2
		}
		c.placeMaps = c.int32s(4 * n)
	}
	key := int32(2*p + 1)
	if saves {
		key++
	}
	i := int(key) & (len(c.placeMaps)/2 - 1)
	at := c.placeMaps[2*i : 2*i+2]
	if at[0] == key {
		m := &abi.EmptySafepoint
		if at[1] > 0 {
			m = c.cs.maps.made[at[1]-1].m
		}
		if c.opts.PoisonSpills {
			if again := make(); again == nil {
				panic(&AllocationError{fmt.Sprintf("a call at %d has no map, where one before it has", p)})
			} else if again.Trim(); !again.SameMap(m) {
				panic(&AllocationError{fmt.Sprintf("the maps of two calls at %d are %+v and %+v", p, *m, *again)})
			}
		}
		return m
	}
	m, k := c.keepMapAt(make())
	if m != nil {
		at[0], at[1] = key, k
	}
	return m
}

// ownPackedWords packs spill and raw overflow words into c.mapWords as
// [uint64(len(spill))|uint64(len(raw))<<32, spill..., raw...] and returns a
// pointer to the header word.
func (c *core) ownPackedWords(spill, raw []uint64) *uint64 {
	total := 1 + len(spill) + len(raw)
	if total == 1 {
		return nil
	}
	if cap(c.mapWords)-len(c.mapWords) < total {
		c.mapWords = make([]uint64, 0, max(min(2*cap(c.mapWords), 256), total, 8))
	}
	at := len(c.mapWords)
	c.mapWords = append(c.mapWords, uint64(len(spill))|uint64(len(raw))<<32)
	c.mapWords = append(c.mapWords, spill...)
	c.mapWords = append(c.mapWords, raw...)
	return &c.mapWords[at]
}

// chain puts made[i] at the head of its chain.
func (t *mapTable) chain(i int) {
	b := t.made[i].hash & uint64(len(t.head)-1)
	t.made[i].next, t.head[b] = t.head[b], int32(i+1)
}

// mapHash is FNV-1a's hash, a word at a time, folded for the table's low bits.
func mapHash(m *abi.SafepointBuilder) uint64 {
	const prime = 1099511628211
	h := (14695981039346656037 ^ uint64(m.RegMask) ^ uint64(m.RawRefMask)<<32) * prime
	h = (h ^ m.SpillMask) * prime
	h = (h ^ m.RawSpillMask) * prime
	for _, w := range m.SpillWords {
		h = (h ^ w) * prime
	}
	for _, w := range m.RawSpillWords {
		h = (h ^ w) * prime
	}
	return h ^ h>>32
}

// wantedWalk is how many of a value's uses in other blocks wantedAt looks at
// before it has them all sorted.
const wantedWalk = 8

// usedPast reports whether value id is used in block b, not its own, at place
// at or later. A few uses are looked through; past them, the value's are sorted
// once by their blocks, so that a value read in each of a thousand blocks costs
// no thousand steps at the calls of each.
func (c *core) usedPast(id, b int, at int32) bool {
	sc := &c.sc
	if c.usesAt != nil && c.usesAt[id] != 0 {
		return c.sortedUsePast(id, b, at)
	}
	n := 0
	for u := sc.rec[id].xhead; u != 0; u = sc.xuses[u-1].next {
		if n++; n > wantedWalk {
			c.sortUses(id)
			return c.sortedUsePast(id, b, at)
		}
		c.steps++
		if use := &sc.xuses[u-1]; use.bid == int32(b) && use.at >= at {
			return true
		}
	}
	return false
}

// sortedUsePast is usedPast by what sortUses listed.
func (c *core) sortedUsePast(id, b int, at int32) bool {
	uses := c.cs.maps.uses[c.usesAt[id]-1:]
	n := int(uses[0])
	i, ok := slices.BinarySearch(uses[1:1+n], int32(b))
	c.steps++
	return ok && uses[1+n+i] >= at
}

// sortUses lists the uses of value id in other blocks than its own: how many
// blocks, those, in order, and then the last place in each that uses it.
func (c *core) sortUses(id int) {
	sc := &c.sc
	n, sorted := 0, true
	for u := sc.rec[id].xhead; u != 0; u = sc.xuses[u-1].next {
		n++
	}
	c.steps += n
	keys := slices.Grow(c.cs.maps.keys[:0], n)[:n]
	c.cs.maps.keys = keys
	for u, i := sc.rec[id].xhead, n; u != 0; u = sc.xuses[u-1].next {
		// The last met is the first of the list, and mostly of the last block.
		i--
		use := &sc.xuses[u-1]
		keys[i] = uint64(use.bid)<<32 | uint64(uint32(use.at))
		sorted = sorted && (i == n-1 || keys[i] <= keys[i+1])
	}
	if !sorted {
		slices.Sort(keys)
	}
	// Of two uses in a block, by an edge's phi, the later counts.
	k := 0
	for i, x := range keys {
		if i+1 == n || keys[i+1]>>32 != x>>32 {
			keys[k] = x
			k++
		}
	}
	if c.usesAt == nil {
		c.usesAt = c.int32s(len(sc.rec))
	}
	uses := c.cs.maps.uses
	c.usesAt[id] = int32(len(uses) + 1)
	uses = append(uses, int32(k))
	for _, x := range keys[:k] {
		uses = append(uses, int32(x>>32))
	}
	for _, x := range keys[:k] {
		uses = append(uses, int32(uint32(x)))
	}
	c.cs.maps.uses = uses
}

package ssa

import "math/bits"

// defEntry is one slot in defTable, packing the key and value together so
// probes and rehashes touch one cache line.
type defEntry struct {
	_ [0]func()
	k uint64
	v *Value
}

// defTable is the builder's definitions (Braun et al.'s currentDef): each
// block's value of each slot it wrote or found, by block ID and slot, in
// a table of what there is. A dense list of every slot for each block that
// had any had made a function of n slots and m blocks take n·m words,
// most of them nil.
type defTable struct {
	entries []defEntry
	count   int
	shift   uint
	// spare is the table the last growth left, which the next one takes
	// where it has the room: kept from build to build, a build's
	// growths allocate nothing once the builds before have grown it
	// as far.
	spare []defEntry
}

// defKey is the key of block id's slot.
func defKey(id, slot int) uint64 { return uint64(uint32(id)+1)<<32 | uint64(uint32(slot)) }

// reset empties t, keeping room for some n definitions, its tables from
// entries and spare, which it may take as they are.
func (t *defTable) reset(entries, spare []defEntry, n int) {
	t.spare = spare
	size := 64
	for size < 2*n {
		size <<= 1
	}
	if cap(entries) >= size {
		entries = entries[:size]
		clear(entries)
	} else {
		entries = make([]defEntry, size)
	}
	t.entries, t.count = entries, 0
	t.shift = uint(64 - bits.TrailingZeros(uint(size)))
}

// at is where key k is, or the empty entry it would be put in.
func (t *defTable) at(k uint64) int {
	entries := t.entries
	mask := len(entries) - 1
	i := int((k * 0x9E3779B97F4A7C15) >> t.shift)
	for ek := entries[i].k; ek != k && ek != 0; ek = entries[i].k {
		i = (i + 1) & mask
	}
	return i
}

// get is block id's value of slot, or nil.
func (t *defTable) get(id, slot int) *Value {
	return t.entries[t.at(defKey(id, slot))].v
}

// put has block id's slot hold v.
func (t *defTable) put(id, slot int, v *Value) {
	k := defKey(id, slot)
	i := t.at(k)
	if t.entries[i].k == 0 {
		if 2*(t.count+1) > len(t.entries) {
			t.grow()
			i = t.at(k)
		}
		t.entries[i].k = k
		t.count++
	}
	t.entries[i].v = v
}

func (t *defTable) grow() {
	old := t.entries
	n := 2 * len(old)
	if cap(t.spare) >= n {
		t.entries = t.spare[:n]
		clear(t.entries)
	} else {
		t.entries = make([]defEntry, n)
	}
	t.shift--
	entries := t.entries
	mask := len(entries) - 1
	shift := t.shift
	for i := range old {
		e := old[i]
		if e.k == 0 {
			continue
		}
		j := int((e.k * 0x9E3779B97F4A7C15) >> shift)
		for entries[j].k != 0 {
			j = (j + 1) & mask
		}
		entries[j] = e
	}
	clear(old)
	t.spare = old
}

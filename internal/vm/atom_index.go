package vm

// nameIndex finds a name's place in a table of atoms by the name. It is an
// open-addressed table whose slots hold a name's hash and its place and not
// the name, which the atom's entry has: 8 bytes a slot, where a Go map took 24,
// and a name is hashed once, whether it is looked up in the shared names, in a
// runtime's own, made, or moved as the index grows or its neighbors die. The
// hash is a Map's (strKeyHash), under a seed the process draws as it starts, so
// that nobody can choose names that all lie in one place.
type nameIndex struct {
	slots []nameSlot // a power of two of them, or none
	n     int        // those in use, half of them at most: most names sought are not there
}

// nameSlot is a name's hash and one more than its place, or zero.
type nameSlot struct{ hash, at uint32 }

// makeNameIndex has room for n names.
func makeNameIndex(n int) nameIndex {
	size := 16
	for size < 2*n {
		size *= 2
	}
	return nameIndex{slots: make([]nameSlot, size)}
}

// find is the place of the name, whose hash is h (strKeyHash), in entries.
func (x *nameIndex) find(entries []atomEntry, h uint32, name string) (int, bool) {
	mask := uint32(len(x.slots) - 1)
	if len(x.slots) == 0 {
		return 0, false
	}
	for i := h & mask; ; i = (i + 1) & mask {
		s := x.slots[i&mask]
		if s.at == 0 {
			return 0, false
		}
		if s.hash == h && entries[s.at-1].name == name {
			return int(s.at - 1), true
		}
	}
}

// add enters the place of a name that has none, by its hash.
func (x *nameIndex) add(h uint32, at int) {
	if 2*(x.n+1) > len(x.slots) {
		x.resize(max(2*len(x.slots), 16))
	}
	x.n++
	x.put(nameSlot{h, uint32(at) + 1})
}

func (x *nameIndex) put(s nameSlot) {
	mask := uint32(len(x.slots) - 1)
	i := s.hash & mask
	for x.slots[i].at != 0 {
		i = (i + 1) & mask
	}
	x.slots[i] = s
}

func (x *nameIndex) resize(size int) {
	old := x.slots
	x.slots = make([]nameSlot, size)
	for _, s := range old {
		if s.at != 0 {
			x.put(s)
		}
	}
}

// drop takes out the names whose place dead says is one that has died.
func (x *nameIndex) drop(dead func(at int) bool) {
	if len(x.slots) == 0 {
		return
	}
	mask := uint32(len(x.slots) - 1)
	// From a slot that nothing lies past which belongs before it.
	first := uint32(0)
	for x.slots[first].at != 0 {
		first++
	}
	for k := range uint32(len(x.slots)) {
		i := (first + k) & mask
		for x.slots[i].at != 0 && dead(int(x.slots[i].at-1)) {
			x.remove(i)
		}
	}
	if len(x.slots) > 256 && x.n*8 < len(x.slots) {
		x.resize(len(x.slots) / 4)
	}
}

// remove empties the slot i, and moves up what lies past it for its sake.
func (x *nameIndex) remove(i uint32) {
	mask := uint32(len(x.slots) - 1)
	for j := (i + 1) & mask; x.slots[j].at != 0; j = (j + 1) & mask {
		if home := x.slots[j].hash & mask; (j-home)&mask >= (j-i)&mask {
			x.slots[i] = x.slots[j]
			i = j
		}
	}
	x.slots[i] = nameSlot{}
	x.n--
}

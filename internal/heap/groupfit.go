package heap

// groupFit counts what each size of a group would have cost in weak pointers, for the host
// to have the size that costs it least: one for a group, and one more for each of its
// values where it is found alive. A host that keeps one value in 10,000 has the largest
// groups, and one that keeps one in 16, of which nearly each group of 32 has a value kept,
// those of 4 or none to speak of.
//
// What smaller groups would have come to is told by the answers of the cells of one that
// was broken up, and what larger ones, by those of groups given one after another.
type groupFit struct {
	_            [0]func()           // no equality function: nobody compares two
	seen, alive  [groupSizes]float64 // windows of so many values, and those of them with one alive
	last         [groupSizes]uint32  // the last window,
	lives        [groupSizes]bool    // and whether it had one
	parts, lived [groupSizes]float64 // of the groups broken up, parts of so many cells, and those with one alive

	// The group whose cells' answers come now: its number, and a bit for each, set for one alive.
	any   bool
	no    uint32
	n     int
	alike uint32
}

// group counts a group of size cells, the first value numbered first, found alive or dead.
func (f *groupFit) group(first uint32, size int, alive bool) {
	for k := range f.seen {
		if groupFirst<<k < size {
			continue
		}
		if w := first / groupFirst >> k; w != f.last[k] || groupFirst<<k == size {
			f.seen[k]++
			f.last[k], f.lives[k] = w, false
		}
		if alive && !f.lives[k] {
			f.lives[k] = true
			f.alive[k]++
		}
	}
}

// cell counts the first answer for a cell of the group that was broken up as number no. The
// cells of one come one after another, and it is counted as the first of the next comes.
func (f *groupFit) cell(no uint32, alive bool) {
	if f.any && f.no != no {
		f.ended()
	}
	if f.any, f.no = true, no; alive {
		f.alike |= 1 << f.n
	}
	f.n++
}

// ended counts the group whose cells have come.
func (f *groupFit) ended() {
	for k := range f.parts {
		if b := groupFirst << k; b < f.n {
			for i := 0; i < f.n; i += b {
				f.parts[k]++
				if f.alike>>i&(1<<b-1) != 0 {
					f.lived[k]++
				}
			}
		}
	}
	f.any, f.n, f.alike = false, 0, 0
}

// best is the size that costs least, where that is a tenth less than what size does. It
// says size until 64 groups of it have been counted, and forgets half of what it has
// counted each time, so that a host which changes its ways has the size change.
func (f *groupFit) best(size int) int {
	at := 0
	for groupFirst<<at < size {
		at++
	}
	if f.seen[at] < 64 {
		return size
	}
	cost := func(k int) float64 {
		own := 1 / float64(int(groupFirst)<<k)
		if k >= at {
			if f.seen[k] == 0 {
				return 2
			}
			return own + f.alive[k]/f.seen[k]
		}
		part := 1.0
		if f.parts[k] != 0 {
			part = f.lived[k] / f.parts[k]
		}
		return own + part*f.alive[at]/f.seen[at]
	}
	to, least := at, cost(at)*0.9
	for k := range f.seen {
		if c := cost(k); c < least {
			to, least = k, c
		}
	}
	if to != at {
		*f = groupFit{}
		return groupFirst << to
	}
	for k := range f.seen {
		f.seen[k] /= 2
		f.alive[k] /= 2
		f.parts[k] /= 2
		f.lived[k] /= 2
	}
	return size
}

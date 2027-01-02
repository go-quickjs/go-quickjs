package heap

// groupWay says what becomes of a group that is found alive: whether it is broken up whole,
// each cell with a weak pointer of its own, or halved. Halves cost a few weak pointers where
// the others cost one for each cell, but hold for some cycles what was dropped beside a value
// that is kept. So they are for a host whose weak pointers weigh much beside what is held so,
// the values with what is allocated for each, and that keeps a value for a few cycles of Go's.
// Both are counted: what was allocated, and the weak pointers, for each value given; and of
// the values found kept, how many still are wayOld looks later. As groups are halved, so is
// how many have all that is kept in one half, for which cells of their own cost little.
type groupWay struct {
	_       [0]func() // no equality function: nobody compares two
	halves  bool
	made    [wayOld + 1]uint32  // how many values had been made as of the last looks, the latest first,
	came    [wayOld + 1]uint32  // and how many were found kept first, in the look under way and those before
	counts  [wayRecent]wayCount // what there was as of them,
	saves   float64             // and what weak pointers a value had before its groups were halved, in bytes
	pairs   float64             // of so many groups halved, with one of the halves alive,
	lone    float64             // so many had the other dead
	old     uint32              // how many the look under way found to have come to that age
	of      float64             // of so many that were found kept
	stayed  float64             // so many have come to that age
	looks   int                 // how many looks there have been this way,
	wait    int                 // how many there are to be before the next change,
	changes int                 // and how many changes there were
}

// wayCount is how many values were given, how many weak pointers made for them, and how many
// bytes allocated, ever.
type wayCount struct{ given, weaks, bytes uint64 }

const (
	// wayOld is how many looks later: a value that is kept for as long has been halved down
	// to a cell of its own wayHalved looks before.
	wayOld, wayHalved = 8, 5
	// wayRecent is of how many looks the cost of a value is taken, for a host that changes
	// what it is given to be followed soon.
	wayRecent = 4
	// wayLeast is how many kept values, or groups, have to be counted to tell anything.
	wayLeast = 64
	// wayWait is how many looks there are before a change to halves, and twice as many after
	// each change back that came within wayShort looks: a host between the two ways is not to
	// go to and fro, and one that changes its own after a while is followed.
	wayWait, wayShort = wayOld + 2, 64
)

// age is how many looks ago a cell in no group was made that has come to the age counted.
func (w *groupWay) age() int {
	if w.halves {
		return wayOld - wayHalved
	}
	return wayOld
}

// known counts a cell in no group, numbered no, that is found kept.
func (w *groupWay) known(no uint32) {
	if k := w.age(); w.looks > wayOld && int32(no-w.made[k-1]) < 0 && int32(no-w.made[k]) >= 0 {
		w.old++
	}
}

// pair counts a group that was halved, by the first look at its halves.
func (w *groupWay) pair(one, other bool) {
	if one || other {
		w.pairs++
		if one != other {
			w.lone++
		}
	}
}

// worth reports whether the weak pointers that halves save weigh as much as what these hold
// longer: a value and what is allocated for it, both by what they count for Go's next cycle
// (Heap.tellValues). A host whose groups are halved keeps them so until that is twice as much.
func (w *groupWay) worth(now wayCount) bool {
	was := w.counts[wayRecent-1]
	given := float64(now.given - was.given)
	if w.looks < wayRecent || given == 0 {
		return w.halves
	}
	holds := float64(cellBytes) + float64(now.bytes-was.bytes)/given
	if w.halves {
		return 2*w.saves >= holds
	}
	w.saves = float64(weakBytes) * float64(now.weaks-was.weaks) / given
	return w.saves >= holds
}

// looked ends a look, with made values numbered and now what there is, and reports whether
// the way is another now.
func (w *groupWay) looked(made uint32, now wayCount) bool {
	worth := w.worth(now)
	copy(w.counts[1:], w.counts[:])
	w.counts[0] = now
	if w.looks > wayOld {
		w.of = float64(w.of*0.9) + float64(w.came[wayOld])
		w.stayed = float64(w.stayed*0.9) + float64(w.old)
	}
	copy(w.made[1:], w.made[:])
	copy(w.came[1:], w.came[:])
	w.made[0], w.came[0], w.old = made, 0, 0
	w.looks++
	if w.wait == 0 {
		w.wait = wayWait
	}
	if w.halves {
		// A group counts once, however many of its values are kept.
		apart := w.pairs >= wayLeast && w.lone > w.pairs/2
		w.pairs, w.lone = w.pairs*0.9, w.lone*0.9
		if worth && (w.of < wayLeast || w.stayed < w.of*3/4) && !apart {
			return false
		}
		if w.wait *= 2; w.looks >= wayShort {
			w.wait = wayWait
		}
	} else if w.of < wayLeast || w.looks < w.wait || !worth || w.stayed > w.of/8 {
		return false
	}
	w.halves = !w.halves
	w.changes++
	w.of, w.stayed, w.pairs, w.lone, w.looks = 0, 0, 0, 0, 0
	clear(w.came[:])
	return true
}

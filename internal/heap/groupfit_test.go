package heap

import (
	"math/bits"
	"math/rand"
	"runtime"
	"testing"
)

// keeping is a way of a host's: whether it keeps the i-th value it is given.
type keeping struct {
	name string
	keep func(i int) bool
}

// costs is how many weak pointers a host's values cost in groups of size, each: one for a
// group, and one more for each value of one in which any is kept.
func (k keeping) costs(size, values int) float64 {
	n := 0
	for i := 0; i < values; i += size {
		n++
		for j := i; j < i+size; j++ {
			if k.keep(j) {
				n += size
				break
			}
		}
	}
	return float64(n) / float64(values)
}

// TestGroupsFitTheHost: a host comes to have groups of the size that costs it the fewest
// weak pointers, or within a tenth and the chance of it, whatever it keeps, from any size
// and after any other way it had.
func TestGroupsFitTheHost(t *testing.T) {
	t.Parallel()
	const values = 1 << 16
	rng := rand.New(rand.NewSource(1))
	drawn := make([]float64, 4*values)
	for i := range drawn {
		drawn[i] = rng.Float64()
	}
	oneIn := func(n int) func(int) bool { return func(i int) bool { return i%n == 0 } }
	some := func(p float64) func(int) bool { return func(i int) bool { return drawn[i%len(drawn)] < p } }
	ways := []keeping{
		{"none", func(int) bool { return false }},
		{"all", func(int) bool { return true }},
		{"one in 4", oneIn(4)},
		{"one in 16", oneIn(16)},
		{"one in 32", oneIn(32)},
		{"one in 256", oneIn(256)},
		{"any, one in 8", some(1. / 8)},
		{"any, one in 32", some(1. / 32)},
		{"any, one in 256", some(1. / 256)},
		{"32 in a row of 256", func(i int) bool { return i%256 < 32 }},
		{"4 in a row of 64", func(i int) bool { return i%64 < 4 }},
	}
	var f groupFit
	size, no := groupMost, 0
	// look has the next values of k given in groups of size, and the answers of each counted
	// as a look does it.
	look := func(k keeping, values int) {
		for range values / size {
			first := no
			no += size
			alive := uint32(0)
			for i := range size {
				if k.keep(first + i) {
					alive |= 1 << i
				}
			}
			f.group(uint32(first), size, alive != 0)
			if alive != 0 {
				for i := range size {
					f.cell(uint32(first), alive>>i&1 != 0)
				}
			}
		}
		if size = f.best(size); bits.OnesCount(uint(size)) != 1 || size < groupFirst || size > groupMost {
			t.Fatalf("groups are to have %d cells", size)
		}
	}
	for _, before := range ways {
		for _, k := range ways {
			for range 12 {
				look(before, values/16)
			}
			was := size
			for range 12 {
				look(k, values/16)
			}
			least := k.costs(groupMost, values)
			for s := groupFirst; s < groupMost; s *= 2 {
				least = min(least, k.costs(s, values))
			}
			if got := k.costs(size, values); got > least*1.2 {
				t.Errorf("%s kept, after %s: groups have %d cells, from %d, which costs %.3f weak pointers a value, and another size %.3f", k.name, before.name, size, was, got, least)
			}
		}
	}
}

// TestFewGroupsTellNothing: the size stays as it is until so many groups of it have been
// told of that it says something, and a group begun since the last mark is not told of.
func TestFewGroupsTellNothing(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	g := newGroupedHost(t)
	groups := &g.h.hostRoots.groups
	var kept []*RootCell
	give := func(groups int) {
		for i, c := range g.give(groups * groupMost) {
			if i%groupMost == 0 {
				kept = append(kept, c)
			}
		}
	}
	g.give(groupFirst + 2*groupFirst + 4*groupFirst)
	give(30)
	for range 2 {
		g.cycle()
	}
	if groups.most != groupMost {
		t.Errorf("groups have up to %d cells after 30 were told of", groups.most)
	}
	was := groups.fit
	give(1000)
	if g.h.lookAtGroups(); groups.fit.seen != was.seen {
		t.Errorf("groups of each size counted: %v, and %v once Go has not marked since", was.seen, groups.fit.seen)
	}
	runtime.KeepAlive(kept)
}

// TestGroupsGoSmallAndLarge: a host that keeps one value in 32, and so one in nearly each
// group of the most, has groups of few, and of many again once it keeps none.
func TestGroupsGoSmallAndLarge(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	g := newGroupedHost(t)
	sizes := &g.h.hostRoots.groups
	var kept []*RootCell
	goes := func(what string, want, keep int) {
		for n := 0; sizes.most != want; n++ {
			if n == 12 {
				t.Fatalf("%s: groups have up to %d cells after %d cycles, want %d", what, sizes.most, n, want)
			}
			cells := g.give(100 * groupMost)
			for i := 0; keep != 0 && i < len(cells); i += keep {
				kept = append(kept, cells[i])
			}
			cells = nil
			g.cycle()
		}
	}
	g.give(1)
	goes("one in 32 kept", groupFirst, groupMost)
	if g.give(4 * groupMost); len(sizes.list[len(sizes.list)-1].slots) != groupFirst {
		t.Errorf("a group of %d was begun", len(sizes.list[len(sizes.list)-1].slots))
	}
	goes("none kept", groupMost, 0)
	runtime.KeepAlive(kept)
}

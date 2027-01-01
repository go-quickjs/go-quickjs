package vm

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// TestNameIndex compares an index with a map while names are made and die, with
// hashes of which many are alike, so that names lie away from their slots and
// around the table's end.
func TestNameIndex(t *testing.T) {
	t.Parallel()
	for _, bits := range []uint32{0, 3, 1<<12 - 1, 1<<32 - 1} {
		rnd := rand.New(rand.NewPCG(1, uint64(bits)))
		hash := func(name string) uint32 { return strKeyHash(name)&bits - bits/2 }
		var x nameIndex
		var entries []atomEntry
		want := map[string]int{}
		check := func() {
			t.Helper()
			if x.n != len(want) || 2*x.n > len(x.slots) {
				t.Fatalf("%d names in %d slots, want %d", x.n, len(x.slots), len(want))
			}
			for i := range entries {
				name := fmt.Sprint("name", i)
				at, ok := x.find(entries, hash(name), name)
				if w, is := want[name]; ok != is || ok && at != w {
					t.Fatalf("hashes of %#x: %s is at %d, %v, want %d, %v", bits, name, at, ok, w, is)
				}
			}
		}
		for range 12 {
			for range rnd.IntN(200) {
				name := fmt.Sprint("name", len(entries))
				x.add(hash(name), len(entries))
				want[name] = len(entries)
				entries = append(entries, atomEntry{name: name})
			}
			check()
			for i, one := 0, 1+rnd.IntN(8); i < len(entries); i++ {
				if rnd.IntN(8) >= one {
					entries[i].dead = true
					delete(want, fmt.Sprint("name", i))
				}
			}
			x.drop(func(at int) bool { return entries[at].dead })
			check()
		}
	}
}

// TestNameIndexSpread: names such as scripts and data have, numbered or alike but
// for a few bytes, lie about where their hashes have them, at half of the
// slots in use. That no names can be chosen that do not is by the hash's seed, which
// is the process's (mapSeed).
func TestNameIndexSpread(t *testing.T) {
	t.Parallel()
	const n = 1 << 16
	for _, form := range []string{"%d.", "x%d", "k%05d", "%05dabc", "aLongerNameOfAField%d", "%[1]d_%[1]d", "%016b"} {
		x := makeNameIndex(n)
		for i := range n {
			x.add(strKeyHash(fmt.Sprintf(form, i)), i)
		}
		if len(x.slots) != 2*n {
			t.Fatalf("%d slots, want %d", len(x.slots), 2*n)
		}
		all, most := 0, 0
		mask := uint32(len(x.slots) - 1)
		for i, s := range x.slots {
			if s.at != 0 {
				d := int((uint32(i) - s.hash) & mask)
				all, most = all+d, max(most, d)
			}
		}
		// Half a slot on average and a few dozen at most, by chance.
		if all > n || most > 200 {
			t.Errorf("%q: a name lies %.2f slots from its own on average, %d at most", form, float64(all)/n, most)
		}
	}
}

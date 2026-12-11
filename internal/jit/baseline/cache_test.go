//go:build amd64 || arm64

package baseline

import (
	"math/rand"
	"testing"
)

// TestCacheMasks drives the register cache through random loads,
// definitions, drops, flushes and block ends -- empty, full and every
// count between -- and checks after each step that what the cache keeps
// beside its entries says what the entries do: used and dirty have a
// bit for each register held and each dirty one, dw a lane of slot+1 for
// each dirty register and zero for the rest, and loadN no more than the
// entries. And that the versions the memos are kept by move with what
// they stand for: dver whenever the dirty registers or their slots
// change (cacheSpill's descriptor), ver whenever the entries do
// (cacheLoader's loader).
func TestCacheMasks(t *testing.T) {
	t.Parallel()
	c := new(Compiler)
	defer c.Release()
	c.a.Reset()
	c.cache.reset()
	miss := c.a.NewLabel()
	type entry struct {
		slot uint16
		x    XReg
	}
	entries := func() []entry {
		var es []entry
		for _, e := range c.cache.e[:c.cache.n] {
			es = append(es, entry{e.slot, e.x})
		}
		return es
	}
	same := func(a, b []entry) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i] != b[i] {
				return false
			}
		}
		return true
	}
	check := func(step int, op string) {
		k := &c.cache
		var used, dirty uint16
		var dw [3]uint64
		seen := map[uint16]bool{}
		for _, e := range k.e[:k.n] {
			if seen[e.slot] {
				t.Fatalf("step %d (%s): slot %d held twice", step, op, e.slot)
			}
			seen[e.slot] = true
			idx := uint(e.x - cacheRegs[0])
			bit := uint16(1) << idx
			if used&bit != 0 {
				t.Fatalf("step %d (%s): register %d held twice", step, op, e.x)
			}
			used |= bit
			if e.dirty {
				dirty |= bit
				dw[idx>>2] |= uint64(e.slot+1) << ((idx & 3) * 16)
			}
		}
		if k.used != used || k.dirty != dirty || k.dw != dw {
			t.Fatalf("step %d (%s): used %#x dirty %#x dw %x, the entries say %#x, %#x, %x", step, op, k.used, k.dirty, k.dw, used, dirty, dw)
		}
		if int(k.loadN) > k.n {
			t.Fatalf("step %d (%s): loadN %d past %d entries", step, op, k.loadN, k.n)
		}
	}
	r := rand.New(rand.NewSource(1))
	fulls, empties := 0, 0
	for step := range 200000 {
		k := &c.cache
		ver, dver, dw, dirty, es := k.ver, k.dver, k.dw, k.dirty, entries()
		slot := uint16(r.Intn(20))
		if r.Intn(8) == 0 {
			slot = uint16(0xFFF0 + r.Intn(15)) // slots whose lane is near a uint16's top
		}
		var op string
		switch n := r.Intn(100); {
		case n < 35:
			op = "num"
			if k.find(slot) < 0 && k.n == len(cacheRegs) {
				c.endBlock()
				ver, dver, dw, dirty, es = k.ver, k.dver, k.dw, k.dirty, entries()
			}
			c.num(slot, miss)
		case n < 70:
			op = "def"
			if k.find(slot) < 0 && k.n == len(cacheRegs) {
				c.endBlock()
				ver, dver, dw, dirty, es = k.ver, k.dver, k.dw, k.dirty, entries()
			}
			c.defCanon(slot, true)
		case n < 90:
			op = "drop"
			k.drop(slot)
		case n < 95:
			op = "flush"
			c.flush()
		default:
			op = "endBlock"
			c.endBlock()
		}
		check(step, op)
		if (k.dw != dw || k.dirty != dirty) && k.dver == dver {
			t.Fatalf("step %d (%s): the dirty registers changed, dver did not", step, op)
		}
		if !same(entries(), es) && k.ver == ver {
			t.Fatalf("step %d (%s): the entries changed, ver did not", step, op)
		}
		switch k.n {
		case len(cacheRegs):
			fulls++
		case 0:
			empties++
		}
		if c.a.Len() > 1<<20 {
			// The code the steps emit is not run: the buffer started anew.
			c.a.Reset()
			c.cache.reset()
			miss = c.a.NewLabel()
		}
	}
	if fulls == 0 || empties == 0 {
		t.Fatalf("the steps never filled (%d) or emptied (%d) the cache", fulls, empties)
	}
}

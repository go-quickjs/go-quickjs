package heap

import (
	"fmt"
	"strings"
	"testing"
)

// slotAlong is the slot of the ith pair of a chain of n in one table: against the order of
// the slots, or in none.
func slotAlong(back bool, i, n int) uint32 {
	if back {
		return uint32(2 * (n - 1 - i))
	}
	return uint32(2 * (i * 7919 % n))
}

// weakChain makes n pairs of weak tables, each value of which leads to the key of the
// next pair, and returns the first key and the tables. The keys are empty arrays and
// objects in turn.
func weakChain(t *testing.T, h *Heap, shape string, back bool, n int) (Ref, []Ref) {
	t.Helper()
	must := func(ref Ref, err error) Ref {
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	keys := make([]Ref, n+1)
	for i := range keys {
		j := i
		if back {
			j = n - i
		}
		if j%2 == 0 {
			keys[j] = must(h.AllocArrayWithFlags(0, 0, 0))
		} else {
			keys[j] = must(h.AllocObject(0, 1))
		}
	}
	first, tables := keys[0], []Ref(nil)
	if shape == "one" {
		tables = append(tables, stepsArray(t, h, KindEphemeronTable, uint32(2*n)))
	}
	for i := range n {
		j := i
		if back {
			j = n - 1 - i
		}
		slot, tbl := slotAlong(back, j, n), Ref(0)
		if shape == "one" {
			tbl = tables[0]
		} else {
			slot, tbl = 0, stepsArray(t, h, KindEphemeronTable, 2)
			tables = append(tables, tbl)
		}
		h.StoreElem(tbl, slot, ObjectValue(keys[j]))
		h.StoreElem(tbl, slot+1, ObjectValue(keys[j+1]))
	}
	if shape != "nested" {
		return first, tables
	}
	// The value of each pair holds the next pair's table and key, and nothing else the
	// table: a WeakMap in a WeakMap.
	if back {
		for i, j := 0, n-1; i < j; i, j = i+1, j-1 {
			tables[i], tables[j] = tables[j], tables[i]
		}
	}
	for i := range n - 1 {
		both := stepsArray(t, h, KindValueArray, 2)
		h.StoreElem(both, 0, ObjectValue(keys[i+1]))
		h.StoreElem(both, 1, ObjectValue(tables[i+1]))
		h.StoreElem(tables[i], 1, ObjectValue(both))
	}
	return first, tables[:1]
}

// walkChain follows the chain from first and returns how many pairs it has.
func walkChain(h *Heap, shape string, back bool, first Ref, tables []Ref, n int) int {
	key, tbl := first, tables[0]
	for i := range n {
		slot := uint32(0)
		switch {
		case shape == "one":
			slot = slotAlong(back, i, n)
		case shape == "each" && back:
			tbl = tables[n-1-i]
		case shape == "each":
			tbl = tables[i]
		}
		if k := *h.ValueArraySlotPtr(tbl, slot); k != ObjectValue(key) || !h.IsLive(key) {
			return i
		}
		val := *h.ValueArraySlotPtr(tbl, slot+1)
		if !val.IsHeapRef() || !h.IsLive(val.Ref()) {
			return i
		}
		key = val.Ref()
		if shape == "nested" && i < n-1 {
			key, tbl = h.ValueArraySlotPtr(val.Ref(), 0).Ref(), h.ValueArraySlotPtr(val.Ref(), 1).Ref()
		}
	}
	return n
}

// weakCollections are the ways that a collection comes to weak tables.
var weakCollections = []struct {
	name string
	// before runs once the roots are held, and before the chain is made where young.
	young  bool
	before func(h *Heap)
	run    func(h *Heap)
}{
	{"minor", true, func(h *Heap) {}, func(h *Heap) { h.CollectMinor() }},
	{"major", false, func(h *Heap) { h.CollectMajor() }, func(h *Heap) { h.CollectMajor() }},
	{"minor under a mark", true, func(h *Heap) { h.markOpened() }, func(h *Heap) { h.minorOnly() }},
	{"the end of a mark", false, func(h *Heap) { h.CollectMajor(); h.openMark() }, func(h *Heap) { h.lastStep() }},
}

// TestWeakPairsLookedAt counts what one collection does for n pairs, each value of which
// leads to the key of the next: each pair is looked at a few times, and waits.
func TestWeakPairsLookedAt(t *testing.T) {
	t.Parallel()
	const n = 3000
	for name, checks := range map[string]Checks{"plain": {}, "checked": {Poison: true, VerifyMinor: true, VerifyHeap: true}} {
		for _, shape := range []string{"one", "each", "nested"} {
			for _, back := range []bool{false, true} {
				for _, c := range weakCollections {
					t.Run(fmt.Sprintf("%s/%s/back %v/%s", name, shape, back, c.name), func(t *testing.T) {
						t.Parallel()
						h, root := stepsHeapWith(t, StepMode{}, checks)
						hold := func() (Ref, []Ref) {
							first, tables := weakChain(t, h, shape, back, n)
							held := stepsArray(t, h, KindValueArray, uint32(len(tables)+1))
							for i, tbl := range tables {
								h.StoreElem(held, uint32(i), ObjectValue(tbl))
							}
							h.StoreElem(held, uint32(len(tables)), ObjectValue(first))
							h.StoreElem(root, 0, ObjectValue(held))
							return first, tables
						}
						var first Ref
						var tables []Ref
						if c.young {
							c.before(h)
							first, tables = hold()
						} else {
							first, tables = hold()
							c.before(h)
						}
						looked, waited := h.WeakPairs()
						c.run(h)
						now, nowWaited := h.WeakPairs()
						looked, waited = now-looked, nowWaited-waited
						if got := walkChain(h, shape, back, first, tables, n); got != n {
							t.Fatalf("%d of %d pairs are left", got, n)
						}
						// The passes before the pairs wait, once more then, and, where
						// the heap is checked, each check, a second mark among them.
						most := uint64(8 * n)
						if checks != (Checks{}) {
							most = 20 * n
						}
						if looked < n || looked > most {
							t.Errorf("%d pairs were looked at, of %d", looked, n)
						}
						if waited > 2*n {
							t.Errorf("%d pairs waited, of %d", waited, n)
						}
						if h.waiting.on || h.waiting.left != 0 || len(h.waiting.pairs) != 0 || cap(h.waiting.pairs) > 1<<10 {
							t.Errorf("the collection leaves %+v", h.waiting)
						}
					})
				}
			}
		}
	}
}

// TestWeakPairsNotWaiting: where no value of a weak table leads to another key, no pair
// waits, whether the keys live or not.
func TestWeakPairsNotWaiting(t *testing.T) {
	t.Parallel()
	const n = 2000
	for _, dead := range []bool{false, true} {
		for _, c := range weakCollections {
			t.Run(fmt.Sprintf("dead %v/%s", dead, c.name), func(t *testing.T) {
				t.Parallel()
				h, root := stepsHeapWith(t, StepMode{}, Checks{})
				fill := func() {
					tbl, keys := stepsArray(t, h, KindEphemeronTable, 2*n), stepsArray(t, h, KindValueArray, n)
					h.StoreElem(root, 0, ObjectValue(tbl))
					h.StoreElem(root, 1, ObjectValue(keys))
					for i := range uint32(n) {
						key := stepsArray(t, h, KindValueArray, 1)
						h.StoreElem(tbl, 2*i, ObjectValue(key))
						h.StoreElem(tbl, 2*i+1, ObjectValue(stepsArray(t, h, KindValueArray, 1)))
						if !dead {
							h.StoreElem(keys, i, ObjectValue(key))
						}
					}
				}
				if c.young {
					c.before(h)
					fill()
				} else {
					fill()
					c.before(h)
				}
				looked, waited := h.WeakPairs()
				c.run(h)
				now, nowWaited := h.WeakPairs()
				if looked = now - looked; looked < n || looked > 4*n {
					t.Errorf("%d pairs were looked at, of %d", looked, n)
				}
				if nowWaited != waited {
					t.Errorf("%d pairs waited", nowWaited-waited)
				}
			})
		}
	}
}

// waitsFrom has h's next collections put the pairs of weak tables aside at once.
func waitsFrom(h *Heap) {
	roots := h.TraceRoots
	h.TraceRoots = func(v *Visitor) {
		if !v.IsVerifying() {
			h.waiting.on = true
		}
		if roots != nil {
			roots(v)
		}
	}
}

// TestWeakPairsThatShare: a key of several tables, a table that only another pair's
// value, or its key, leads to, and pairs of one key that lead to each other.
func TestWeakPairsThatShare(t *testing.T) {
	t.Parallel()
	for _, c := range weakCollections {
		for _, at := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/at once %v", c.name, at), func(t *testing.T) {
				t.Parallel()
				h, root := stepsHeapWith(t, StepMode{}, Checks{Poison: true, VerifyMinor: true, VerifyHeap: true})
				if at {
					waitsFrom(h)
				}
				object := func() Ref { return stepsArray(t, h, KindValueArray, 2) }
				table := func(pairs ...Ref) Ref {
					tbl := stepsArray(t, h, KindEphemeronTable, uint32(len(pairs)))
					for i, ref := range pairs {
						h.StoreElem(tbl, uint32(i), ObjectValue(ref))
					}
					return tbl
				}
				var live, dead []Ref
				make := func() {
					a, b, c, d, e, f, g := object(), object(), object(), object(), object(), object(), object()
					inKey, inValue := table(c, d), table(d, e, b, f)
					h.StoreElem(b, 0, ObjectValue(inKey)) // the key b leads to a table
					h.StoreElem(c, 0, ObjectValue(inValue))
					gone, lost, x, y := object(), object(), object(), object()
					one := table(a, b, gone, lost, x, y)   // a leads to b
					two := table(b, c, a, g, y, x, g, a)   // b to c besides, and a to g
					three := table(b, inValue, gone, lost) // and b to a table
					live = []Ref{a, b, c, d, e, f, g, inKey, inValue, one, two, three}
					dead = []Ref{gone, lost, x, y}
					for i, ref := range []Ref{three, two, one, a} {
						h.StoreElem(root, uint32(i), ObjectValue(ref))
					}
				}
				if c.young {
					c.before(h)
					make()
				} else {
					make()
					c.before(h)
				}
				c.run(h)
				isLive := h.IsLive
				for i, ref := range live {
					if !isLive(ref) {
						t.Errorf("the %dth that lives is gone", i)
					}
				}
				h.CollectMajor()
				for i, ref := range live {
					if !isLive(ref) {
						t.Errorf("the %dth that lives is gone at a major collection", i)
					}
				}
				for _, tbl := range live[len(live)-3:] {
					for i := range h.ValueArrayHeader(tbl).InitLen {
						for j, ref := range dead {
							if *h.ValueArraySlotPtr(tbl, i) == ObjectValue(ref) {
								t.Errorf("a table still has the %dth of the dead", j)
							}
						}
					}
				}
			})
		}
	}
}

// TestWeakPairsOfAnOldTable: a minor collection comes to a table that is old and was
// written since, by its cards or whole.
func TestWeakPairsOfAnOldTable(t *testing.T) {
	t.Parallel()
	for _, n := range []int{20, 2000} {
		for _, back := range []bool{false, true} {
			for _, open := range []bool{false, true} {
				t.Run(fmt.Sprintf("%d/back %v/under a mark %v", n, back, open), func(t *testing.T) {
					t.Parallel()
					h, root := stepsHeapWith(t, StepMode{}, Checks{})
					old := stepsArray(t, h, KindEphemeronTable, uint32(2*n))
					h.StoreElem(root, 0, ObjectValue(old))
					h.CollectMajor()
					if open {
						h.markOpened()
					}
					first, tables := weakChain(t, h, "one", back, n)
					for i := range uint32(2 * n) {
						h.StoreElem(old, i, *h.ValueArraySlotPtr(tables[0], i))
					}
					h.StoreElem(root, 1, ObjectValue(first))
					looked, waited := h.WeakPairs()
					h.minorOnly()
					now, nowWaited := h.WeakPairs()
					if got := walkChain(h, "one", back, first, []Ref{old}, n); got != n {
						t.Fatalf("%d of %d pairs are left", got, n)
					}
					if looked = now - looked; looked < uint64(n) || looked > uint64(8*n) {
						t.Errorf("%d pairs were looked at, of %d", looked, n)
					}
					if nowWaited == waited {
						t.Error("no pair waited: the test shows nothing")
					}
				})
			}
		}
	}
}

// TestWeakKeysOfManyObjects: a key lies among more objects than pairs wait, at either end
// of them, and is an array with nothing in it.
func TestWeakKeysOfManyObjects(t *testing.T) {
	t.Parallel()
	const n, many = 12, 300
	for _, c := range weakCollections {
		for _, at := range []uint32{0, many - 1} {
			t.Run(fmt.Sprintf("%s/%d", c.name, at), func(t *testing.T) {
				t.Parallel()
				h, root := stepsHeapWith(t, StepMode{}, Checks{})
				array := func() Ref {
					a, err := h.AllocArrayWithFlags(0, 0, 0)
					if err != nil {
						t.Fatal(err)
					}
					return a
				}
				var keys, values []Ref
				make := func() {
					tbl := stepsArray(t, h, KindEphemeronTable, 2*n)
					h.StoreElem(root, 0, ObjectValue(tbl))
					keys = append(keys, array())
					h.StoreElem(root, 1, ObjectValue(keys[0]))
					for i := range uint32(n) {
						among := stepsArray(t, h, KindValueArray, many)
						keys, values = append(keys, array()), append(values, among)
						h.StoreElem(tbl, 2*i, ObjectValue(keys[i]))
						h.StoreElem(tbl, 2*i+1, ObjectValue(among))
						for j := range uint32(many) {
							h.StoreElem(among, j, ObjectValue(stepsArray(t, h, KindValueArray, 1)))
						}
						h.StoreElem(among, at, ObjectValue(keys[i+1]))
					}
				}
				if c.young {
					c.before(h)
					make()
				} else {
					make()
					c.before(h)
				}
				c.run(h)
				for i := range n {
					if !h.IsLive(keys[i+1]) || !h.IsLive(values[i]) {
						t.Fatalf("pair %d is gone", i)
					}
				}
			})
		}
	}
}

// TestWeakKeysOfTheHost: a key that a root of the host's holds, made since the last
// major collection, is marked after the pairs of other keys have waited.
func TestWeakKeysOfTheHost(t *testing.T) {
	t.Parallel()
	const n = 12
	for _, c := range weakCollections {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h, root := stepsHeapWith(t, StepMode{}, Checks{Poison: true, VerifyMinor: true})
			h.CollectMajor()
			var first [2]Ref
			var tables [2][]Ref
			make := func() {
				for i := range first {
					first[i], tables[i] = weakChain(t, h, "one", true, n)
					h.StoreElem(root, uint32(i), ObjectValue(tables[i][0]))
				}
				h.StoreElem(root, 2, ObjectValue(first[0]))
			}
			var cell *RootCell
			if c.young {
				c.before(h)
				make()
				cell = h.NewHostRoot(ObjectValue(first[1]))
			} else {
				make()
				cell = h.NewHostRoot(ObjectValue(first[1]))
				c.before(h)
			}
			c.run(h)
			for i := range first {
				if got := walkChain(h, "one", true, first[i], tables[i], n); got != n {
					t.Errorf("chain %d: %d of %d pairs are left", i, got, n)
				}
			}
			h.ReleaseHostRoot(cell)
		})
	}
}

// TestWeakPairsWrittenUnderAMark: while a mark is open that has reached all there is,
// pairs are written and taken away, and a key is stored where it is reached.
func TestWeakPairsWrittenUnderAMark(t *testing.T) {
	t.Parallel()
	const n = 400
	h, root := stepsHeapWith(t, StepMode{}, Checks{Poison: true, VerifyMinor: true})
	first, tables := weakChain(t, h, "one", false, n)
	tbl := tables[0]
	h.StoreElem(root, 0, ObjectValue(tbl))
	h.StoreElem(root, 1, ObjectValue(first))
	h.CollectMajor()
	h.markOpened()
	pair := func(i int) (key, val *Value) {
		at := slotAlong(false, i, n)
		return h.ValueArraySlotPtr(tbl, at), h.ValueArraySlotPtr(tbl, at+1)
	}
	// The chain is cut at a quarter of it, goes on from a half by way of an object made
	// now, and its third quarter is reached besides by a key that is stored.
	key := func(i int) Ref { k, _ := pair(i); return k.Ref() }
	quarter, half, late := key(n/4), key(n/2), key(3*n/4)
	cut := slotAlong(false, n/4, n)
	h.StoreElem(tbl, cut, DeletedKey)
	h.StoreElem(tbl, cut+1, DeletedKey)
	h.StoreElem(root, 2, ObjectValue(late))
	h.minorOnly()
	young := stepsArray(t, h, KindValueArray, 1)
	h.StoreElem(tbl, cut, ObjectValue(quarter))
	h.StoreElem(tbl, cut+1, ObjectValue(young))
	h.StoreElem(young, 0, ObjectValue(half))
	h.lastStep()
	for i := range n {
		k, v := pair(i)
		if i == n/4 && *v != ObjectValue(young) {
			t.Fatalf("the pair written has the value %#x", uint64(*v))
		}
		if i <= n/4 || i >= n/2 {
			if !k.IsHeapRef() || !v.IsHeapRef() || !h.IsLive(k.Ref()) || !h.IsLive(v.Ref()) {
				t.Fatalf("pair %d is gone", i)
			}
		}
	}
	h.CollectMajor()
	for i := n/4 + 2; i < n/2; i++ {
		if k, _ := pair(i); *k != DeletedKey {
			t.Fatalf("pair %d, which nothing leads to, is left", i)
		}
	}
}

// TestKeyMarkedPastTheList: a heap that is checked fails where a key is marked that no
// list had, whose pair waits for good.
func TestKeyMarkedPastTheList(t *testing.T) {
	t.Parallel()
	for _, past := range []bool{false, true} {
		t.Run(fmt.Sprint(past), func(t *testing.T) {
			t.Parallel()
			h, root := stepsHeapWith(t, StepMode{}, Checks{Poison: true})
			tbl, key, val := stepsArray(t, h, KindEphemeronTable, 2), stepsArray(t, h, KindValueArray, 1), stepsArray(t, h, KindValueArray, 1)
			h.StoreElem(tbl, 0, ObjectValue(key))
			h.StoreElem(tbl, 1, ObjectValue(val))
			h.StoreElem(root, 0, ObjectValue(tbl))
			h.StoreElem(root, 1, ObjectValue(key))
			h.CollectMajor()
			h.StoreElem(root, 1, Undefined)
			waitsFrom(h)
			h.TraceLast = func(v *Visitor, mark func()) {
				if len(h.waiting.pairs) != 1 {
					t.Errorf("%d pairs wait", len(h.waiting.pairs))
				}
				v.VisitRef(key)
				if past {
					h.worklist = h.worklist[:len(h.worklist)-1]
				}
				mark()
			}
			failed := ""
			func() {
				defer func() {
					if e := recover(); e != nil {
						failed = fmt.Sprint(e)
					}
				}()
				h.CollectMajor()
			}()
			if past != strings.Contains(failed, "which is marked, and its value") {
				t.Errorf("the collection fails with %q", failed)
			}
			if past {
				h.busy = false // for Close
			} else if !h.IsLive(val) {
				t.Error("the value is gone")
			}
		})
	}
}

// TestAwait: what the runtime gives with a key is visited if the key is marked, before
// or after, once for each time it was given, and at once without a key.
func TestAwait(t *testing.T) {
	t.Parallel()
	h, root := stepsHeapWith(t, StepMode{}, Checks{Poison: true})
	var refs [8]Ref
	for i := range refs {
		refs[i] = stepsArray(t, h, KindValueArray, 1)
		h.StoreElem(root, uint32(i), ObjectValue(refs[i]))
	}
	before, after, never, a, b, c, d, e := refs[0], refs[1], refs[2], refs[3], refs[4], refs[5], refs[6], refs[7]
	h.CollectMajor()
	for i := range refs {
		h.StoreElem(root, uint32(i), Undefined)
	}
	h.StoreElem(root, 0, ObjectValue(before))
	h.TraceLast = func(v *Visitor, mark func()) {
		v.Await(before, ObjectValue(a))
		v.Await(after, ObjectValue(b))
		v.Await(after, ObjectValue(c))
		v.Await(never, ObjectValue(d))
		v.Await(RefNull, ObjectValue(e))
		mark()
		if h.isLiveMajor(b) || h.waiting.left != 3 {
			t.Errorf("%d wait before the key is marked", h.waiting.left)
		}
		v.VisitRef(after)
		mark()
		if h.waiting.left != 1 {
			t.Errorf("%d wait after the key is marked", h.waiting.left)
		}
	}
	h.CollectMajor()
	for i, want := range []bool{true, true, false, true, true, true, false, true} {
		if got := !h.Poisoned(refs[i]); got != want {
			t.Errorf("object %d lives: %v, want %v", i, got, want)
		}
	}
}

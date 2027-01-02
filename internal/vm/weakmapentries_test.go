package vm

import (
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestWeakMapKeyEntriesInOrder verifies that a single key inserted across 64
// WeakMaps in randomized order, with interleaved deletes, GC cycles, and
// re-sets, always agrees with a reference Go map across every WeakMap.
func TestWeakMapKeyEntriesInOrder(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	key := Obj(r.newObj(0, ClassObject))
	r.heap.PinValue(key.HeapValue())

	maps := make([]*weakMap, 64)
	for i := range maps {
		mo, m := newTestWeakMap(r)
		r.heap.PinRef(heap.Ref(mo))
		maps[i] = m
		// Give each map an unrelated transient entry first.
		maps[i].set(r, Obj(r.newObj(0, ClassObject)), Int(-1))
	}
	want := map[int]float64{}
	check := func(when string) {
		t.Helper()
		for i, m := range maps {
			v, ok := m.get(r, key)
			w, has := want[i]
			if ok != has || (ok && v.Number() != w) {
				t.Fatalf("%s: map %d: get = %v %v, want %v %v", when, i, v, ok, w, has)
			}
		}
	}

	rng := rand.New(rand.NewPCG(1, 2))
	for _, i := range rng.Perm(len(maps)) {
		maps[i].set(r, key, Int(i))
		want[i] = float64(i)
	}
	check("set")

	// Collect the unrelated transient keys and verify live entries remain intact.
	r.heap.CollectMajor()
	check("after-gc")

	for i := 0; i < len(maps); i += 3 {
		if !maps[i].delete(r, key) {
			t.Fatalf("delete from map %d found nothing", i)
		}
		delete(want, i)
	}
	if maps[0].delete(r, key) {
		t.Fatal("a second delete from map 0 found an entry")
	}
	check("delete")

	// Delete most remaining entries and re-set a subset.
	for i := 0; i < len(maps); i++ {
		if i%4 != 1 {
			maps[i].delete(r, key)
			delete(want, i)
		}
	}
	if maps[2].delete(r, key) {
		t.Fatal("delete from an already-deleted map found an entry")
	}
	check("bulk-delete")

	for _, i := range []int{2, 40, 1, 63} {
		maps[i].set(r, key, Int(100+i))
		want[i] = float64(100 + i)
	}
	check("set-again")

	// Add two new maps and verify all entries survive another major GC.
	for i := 64; i < 66; i++ {
		mo, m := newTestWeakMap(r)
		r.heap.PinRef(heap.Ref(mo))
		maps = append(maps, m)
		m.set(r, key, Int(100+i))
		want[i] = float64(100 + i)
	}
	r.heap.CollectMajor()
	check("new-maps")

	for i := range maps {
		maps[i].delete(r, key)
		delete(want, i)
	}
	check("cleared")
}

// TestWeakMapSetRehashFailureNoPanic verifies that weakMap.set, whose saturated
// table cannot be made anew for want of memory, neither panics nor returns to
// a script that goes on: it stops the runtime for its memory.
func TestWeakMapSetRehashFailureNoPanic(t *testing.T) {
	t.Parallel()
	var refuse bool
	hooks := &heap.ReserveHooks{
		MaxCageBytes: 32 << 20,
		Commit: func([]byte) error {
			if refuse {
				return heap.ErrMemoryLimit
			}
			return nil
		},
	}
	r := newTestRuntime(t, Config{HeapHooks: hooks})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	mo, m := newTestWeakMap(r)
	r.heap.PinRef(heap.Ref(mo))
	// Allocate a table large enough that growing it requires a new LOS commit
	// (which refuse = true rejects), then fill every slot with tombstones so
	// room() returns -1 if rehash fails.
	m.rehash(r, 2048)
	_, s := m.slots(r)
	if len(s) != 2048 {
		t.Fatalf("weakMap initial cap = %d, want 2048", len(s))
	}
	// Fill every slot with a distinct live key so room() returns -1 and
	// rehash must grow past the current 2048-entry LOS table, hitting refuse.
	for i := range 2048 {
		ko := r.newObj(0, ClassObject)
		r.heap.StoreElem(m.tbl, uint32(2*i), Obj(ko).HeapValue())
		r.heap.StoreElem(m.tbl, uint32(2*i+1), Undefined.HeapValue())
	}
	m.used = 2048
	m.size = 2048

	k := Obj(r.newObj(0, ClassObject))
	r.heap.PinValue(k.HeapValue())

	prev := r.heap.OnExhausted
	r.heap.OnExhausted = nil
	defer func() { r.heap.OnExhausted = prev }()
	refuse = true
	// On 32 bits a large object is a mapping of its own.
	hooks.MapChunk = func(uint64) ([]byte, error) { return nil, heap.ErrMemoryLimit }
	m.set(r, k, Int(1))
	refuse, hooks.MapChunk = false, nil
	if !errors.Is(r.stopped, ErrMemoryLimit) {
		t.Errorf("the runtime goes on (stopped: %v), and the entry was never set", r.stopped)
	}
	if m.size != 2048 {
		t.Errorf("the map says it has %d entries, want the 2048 it had", m.size)
	}
}

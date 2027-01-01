package vm

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A WeakMap answers for its keys through sets and deletes in any order, and a
// mark of a deleted key stays only where a probe must go on past it: none before
// a free slot, and none at all once every key is deleted.
func TestWeakMapProbes(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	owner := r.newObjExt(0, ClassWeakMap, 0)
	r.heap.PinRef(heap.Ref(owner))
	m := newWeakMap(owner)
	r.objSetData(owner, m)
	keys := make([]Value, 200)
	for i := range keys {
		keys[i] = Obj(r.newObj(0, ClassObject))
		r.heap.PinValue(keys[i].HeapValue())
	}
	check := func(want map[int]int) {
		t.Helper()
		for i, k := range keys {
			v, ok := m.get(r, k)
			if n, has := want[i]; ok != has || has && v != Int(n) {
				t.Fatalf("key %d has %v, %v, want %d, %v", i, v, ok, n, has)
			}
		}
		if m.size != len(want) {
			t.Fatalf("the map says it has %d keys, want %d", m.size, len(want))
		}
		_, s := m.slots(r)
		used := 0
		for i := range s {
			if s[i].key == Value(heap.Undefined) {
				continue
			}
			used++
			if s[i].key == Value(heap.DeletedKey) && s[(i+1)&(len(s)-1)].key == Value(heap.Undefined) {
				t.Fatalf("slot %d is marked deleted before a free one", i)
			}
		}
		if used != m.used {
			t.Fatalf("the map counts %d slots in use, %d are", m.used, used)
		}
	}
	rnd := rand.New(rand.NewPCG(1, 2))
	want := map[int]int{}
	for n := range 20000 {
		i := rnd.IntN(len(keys))
		if rnd.IntN(2) == 0 {
			m.set(r, keys[i], Int(n))
			want[i] = n
		} else {
			_, has := want[i]
			if m.delete(r, keys[i]) != has {
				t.Fatalf("step %d: the delete of key %d answered %v", n, i, !has)
			}
			delete(want, i)
		}
		if n%97 == 0 {
			check(want)
		}
	}
	for _, i := range rnd.Perm(len(keys)) {
		m.delete(r, keys[i])
		delete(want, i)
	}
	check(want)
	if m.used != 0 {
		t.Errorf("%d slots are in use of a map with every key deleted", m.used)
	}
}

// TestWeakMapOldEntryDuringOpenMark stores old objects in an old WeakMap whose
// table an open mark has been through and settled: as the value of a key there
// is, and as a new key with its value. The mark has reached none of them, as
// it has not what was taken out of an object that it had yet to come to, and
// the store is all that tells it. A set that told only of what is young had
// left the map with a value that the mark's end freed. One store alone, of a key
// where its probe begins and of one further on, has no other tell for it.
func TestWeakMapOldEntryDuringOpenMark(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"value", "key and value", "one value at home", "one value further on"} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{test: &testConfig{
				heapSteps:  &heap.StepMode{On: true, Small: true, Every: 1, Objects: 100000, Hold: 8},
				heapChecks: &heap.Checks{Poison: true, VerifyMinor: true, VerifyHeap: true},
			}})
			defer r.heap.CloseHandleScope(r.heap.OpenHandleScope())
			owner, m := newTestWeakMap(r)
			r.heap.PinRef(heap.Ref(owner))
			n := 20
			if strings.HasPrefix(what, "one value") {
				n = 60 // of which one lies each way: a key's place is by its address, which differs
			}
			keys, late, vals, ids := make([]Value, n), make([]Value, n), make([]Value, n), make([]Value, n)
			for i := range keys {
				keys[i] = Obj(r.newObj(0, ClassObject))
				r.heap.PinValue(keys[i].HeapValue())
				m.set(r, keys[i], Int(i))
			}
			// Old, and held by nothing: no minor collection frees them.
			dropped := r.heap.OpenHandleScope()
			for i := range vals {
				late[i], vals[i] = Obj(r.newObj(0, ClassObject)), Obj(r.newObj(0, ClassObject))
				r.heap.PinValue(late[i].HeapValue())
				r.heap.PinValue(vals[i].HeapValue())
				ids[i] = Int(i)
				r.objSetOwnRaw(vals[i].Object(), r.atoms.intern("id"), ids[i], propDefault)
			}
			r.heap.CollectMajor()
			r.heap.CloseHandleScope(dropped)
			for range 4 {
				r.heap.CollectMinor() // with a step after it, which reaches all there is
			}
			if !r.heap.MarkOpen() {
				t.Fatal("no mark is open")
			}
			if what == "one value at home" || what == "one value further on" {
				_, s := m.slots(r)
				only := slices.IndexFunc(keys, func(k Value) bool {
					return (s[weakMapSlot(k, len(s)-1)].key == k) == (what == "one value at home")
				})
				if only < 0 {
					t.Fatal("no key lies so")
				}
				keys, vals, ids = keys[only:only+1], vals[only:only+1], ids[only:only+1]
			}
			for i := range vals {
				if what != "key and value" {
					m.set(r, keys[i], vals[i])
				} else if i < n/2 { // for which the table has room
					r.heap.PinValue(late[i].HeapValue())
					m.set(r, late[i], vals[i])
				}
			}
			r.heap.CollectMajor()
			for i := range vals {
				k := keys[i]
				if what == "key and value" {
					if k = late[i]; i >= n/2 {
						break
					}
				}
				v, ok := m.get(r, k)
				if !ok || v != vals[i] {
					t.Fatalf("the value of key %d is %v (%v), want the object given", i, v, ok)
				}
				if id := r.objGetOwn(v.Object(), r.atoms.intern("id")).value(); id != ids[i] {
					t.Fatalf("the object of key %d has the id %v", i, id)
				}
			}
		})
	}
}

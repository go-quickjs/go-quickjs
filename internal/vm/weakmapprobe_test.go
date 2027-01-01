package vm

import (
	"math/rand/v2"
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

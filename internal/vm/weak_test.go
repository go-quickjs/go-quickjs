package vm

import (
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// newTestWeakMap allocates a WeakMap object on r's engine heap, pinned in the
// caller's handle scope or via globals.
func newTestWeakMap(r *Runtime) (Object, *weakMap) {
	o := r.newObj(0, ClassWeakMap)
	m := newWeakMap(o)
	r.objSetData(o, m)
	return o, m
}

// newTestWeakSet allocates a WeakSet object on r's engine heap.
func newTestWeakSet(r *Runtime) (Object, *weakSet) {
	o := r.newObj(0, ClassWeakSet)
	s := newWeakSet(o)
	r.objSetData(o, s)
	return o, s
}

// liveEphemeronEntries counts non-empty, non-tombstone entries in m's table.
func liveEphemeronEntries(r *Runtime, m *weakMap) int {
	if m.tbl == heap.RefNull {
		return 0
	}
	h := r.heap
	n := m.capEntries(h)
	live := 0
	for i := uint32(0); i < n; i++ {
		ek := *h.ValueArraySlotPtr(m.tbl, 2*i)
		if ek != heap.Undefined && ek != heap.DeletedKey {
			live++
		}
	}
	return live
}

// TestWeakMapReleasesCollectedKeys verifies that an unreachable WeakMap key is
// reclaimed by CollectMajor while a reachable key retains its value.
func TestWeakMapReleasesCollectedKeys(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	mo, m := newTestWeakMap(r)
	r.heap.PinRef(heap.Ref(mo))

	goneKey := r.newObj(0, ClassObject)
	gone := watchObject(r, goneKey)
	m.set(r, Obj(goneKey), Int(1))

	kept := Obj(r.newObj(0, ClassObject))
	r.heap.PinValue(kept.HeapValue())
	m.set(r, kept, Int(-1))

	r.heap.CollectMajor()
	if gone.alive() {
		t.Error("unreachable key was kept alive")
	}
	if v, ok := m.get(r, kept); !ok || v.Number() != -1 {
		t.Errorf("the held key was dropped: got %v, %v", v, ok)
	}
}

// TestWeakMapValueRefersToKey verifies true ephemeron semantics: a value that
// refers to its own object or symbol key does not keep the key alive, and dead
// entries are compacted out of the ephemeron table when new entries are added.
func TestWeakMapValueRefersToKey(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	mo, m := newTestWeakMap(r)
	r.heap.PinRef(heap.Ref(mo))

	// Object key referenced by its own value.
	key := r.newObj(0, ClassObject)
	val := r.newObj(0, ClassObject)
	r.objSetOwnRaw(val, r.atoms.intern("k"), Obj(key), propDefault)
	objRef := watchObject(r, key)
	m.set(r, Obj(key), Obj(val))

	// Symbol key referenced by its own value.
	sym := r.newSymbol("key", true)
	sval := r.newObj(0, ClassObject)
	r.objSetOwnRaw(sval, r.atoms.intern("s"), Sym(sym), propDefault)
	svalRef := watchObject(r, sval)
	m.set(r, Sym(sym), Obj(sval))

	r.heap.CollectMajor()
	if objRef.alive() {
		t.Error("a WeakMap value referring to its key kept the key alive")
	}
	if svalRef.alive() {
		t.Error("a WeakMap value referring to its symbol key stayed alive")
	}
	if live := liveEphemeronEntries(r, m); live != 0 {
		t.Errorf("ephemeron table still has %d live entries, want 0", live)
	}

	// Adding new keys compacts away tombstones cleanly.
	var held []Value
	for i := range 16 {
		k := Obj(r.newObj(0, ClassObject))
		r.heap.PinValue(k.HeapValue())
		held = append(held, k)
		m.set(r, k, Int(i))
	}
	if n := liveEphemeronEntries(r, m); n != len(held) {
		t.Errorf("the map tracks %d live keys, want %d", n, len(held))
	}
}

// TestWeakMapReleasesValuesWhenMapDies verifies that when a WeakMap becomes
// unreachable its values are reclaimed even while their keys remain alive,
// while another live WeakMap's entry for the same key is preserved.
func TestWeakMapReleasesValuesWhenMapDies(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	key := Obj(r.newObj(0, ClassObject))
	r.heap.PinValue(key.HeapValue())
	liveObj, live := newTestWeakMap(r)
	r.heap.PinRef(heap.Ref(liveObj))
	live.set(r, key, Int(7))

	refs := make([]*heapWeakObj, 64)
	for i := range refs {
		_, m := newTestWeakMap(r)
		value := r.newObj(0, ClassObject)
		refs[i] = watchObject(r, value)
		m.set(r, key, Obj(value))
	}
	r.heap.CollectMajor()
	for i, ref := range refs {
		if ref.alive() {
			t.Fatalf("value %d survived its WeakMap", i)
		}
	}
	if v, ok := live.get(r, key); !ok || v.Number() != 7 {
		t.Errorf("the live WeakMap's entry = %v, %v; want 7, true", v, ok)
	}
}

// TestWeakMapValueRefersToMapCollected verifies that true engine-heap
// ephemerons collect a dead WeakMap whose value references the map itself even
// while its key remains alive (closing the legacy key-owned-entry gap).
func TestWeakMapValueRefersToMapCollected(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	key := Obj(r.newObj(0, ClassObject))
	r.heap.PinValue(key.HeapValue())

	mo, m := newTestWeakMap(r)
	val := r.newObj(0, ClassObject)
	r.objSetOwnRaw(val, r.atoms.intern("map"), Obj(mo), propDefault)
	mapRef := watchObject(r, mo)
	valRef := watchObject(r, val)
	m.set(r, key, Obj(val))

	r.heap.CollectMajor()
	if mapRef.alive() || valRef.alive() {
		t.Errorf("dead WeakMap cycle survived: mapAlive=%v valAlive=%v", mapRef.alive(), valRef.alive())
	}
}

// TestWeakMapReleasedAtEndOfTurn verifies that values belonging to a dead
// WeakMap are collected by major GC cleanly across turns.
func TestWeakMapReleasedAtEndOfTurn(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	key := Obj(r.newObj(0, ClassObject))
	r.heap.PinValue(key.HeapValue())

	_, m := newTestWeakMap(r)
	val := r.newObj(0, ClassObject)
	valRef := watchObject(r, val)
	m.set(r, key, Obj(val))

	r.endTurn()
	r.heap.CollectMajor()
	if valRef.alive() {
		t.Error("value of a dead WeakMap survived CollectMajor after endTurn")
	}
}

// TestWeakMapKeptWhileClosingScriptRuns verifies that a script which closes
// its own runtime continues reading its WeakMaps until it stops, after which
// ReleaseClosed tears down the runtime's heap cleanly.
func TestWeakMapKeptWhileClosingScriptRuns(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	r.objSetOwnRaw(r.global, r.atoms.intern("closeNow"), Obj(r.newNativeFunc("closeNow", 0,
		func(rt *Runtime, this Value, args []Value) (Value, error) {
			rt.Close()
			rt.ReleaseClosed()
			return Undefined, nil
		})), propDefault)
	v, err := r.Run(compileForTest(t, `
		var wm = new WeakMap(), k = {};
		wm.set(k, 42);
		function f() { closeNow(); return wm.get(k) }
		f()`))
	if err != nil || v.Number() != 42 {
		t.Fatalf("wm.get after closing = %v, %v; want 42", v, err)
	}
	r.ReleaseClosed()
	if !r.heapClosed {
		t.Error("ReleaseClosed did not close the engine heap after the script stopped")
	}
}

// TestWeakMapDeleteReleasesValue verifies that WeakMap.delete immediately
// drops the value so GC reclaims it, returns false on a second delete, and
// reuses deleted slots on subsequent sets without leaking entries.
func TestWeakMapDeleteReleasesValue(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	mo, m := newTestWeakMap(r)
	r.heap.PinRef(heap.Ref(mo))
	key := Obj(r.newObj(0, ClassObject))
	r.heap.PinValue(key.HeapValue())

	val := r.newObj(0, ClassObject)
	valRef := watchObject(r, val)
	m.set(r, key, Obj(val))

	if !m.delete(r, key) {
		t.Fatal("delete reported no entry")
	}
	if m.delete(r, key) {
		t.Fatal("a second delete found an entry")
	}
	if _, ok := m.get(r, key); ok {
		t.Fatal("get found the deleted entry")
	}
	r.heap.CollectMajor()
	if valRef.alive() {
		t.Error("deleted WeakMap value stayed alive")
	}
	for i := range 3 {
		m.set(r, key, Int(i))
		m.delete(r, key)
	}
	m.set(r, key, Int(9))
	if v, ok := m.get(r, key); !ok || v.Number() != 9 {
		t.Errorf("get after set again = %v %v, want 9", v, ok)
	}
	if n := liveEphemeronEntries(r, m); n != 1 {
		t.Errorf("the map lists %d live entries, want 1", n)
	}
}

// TestWeakMapKeyOfSeveralMaps verifies that one key stored across several
// WeakMaps maintains independent entries in each map and rejects non-weak keys.
func TestWeakMapKeyOfSeveralMaps(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	key := Obj(r.newObj(0, ClassObject))
	r.heap.PinValue(key.HeapValue())
	maps := make([]*weakMap, 5)
	for i := range maps {
		mo, m := newTestWeakMap(r)
		r.heap.PinRef(heap.Ref(mo))
		maps[i] = m
		maps[i].set(r, key, Int(i))
	}
	maps[2].set(r, key, Int(20))
	if !maps[0].delete(r, key) {
		t.Fatal("delete from the first map found nothing")
	}
	maps[0].set(r, key, Int(100))
	want := []float64{100, 1, 20, 3, 4}
	for i, m := range maps {
		if v, ok := m.get(r, key); !ok || v.Number() != want[i] {
			t.Errorf("map %d: get = %v %v, want %v", i, v, ok, want[i])
		}
	}
	_, empty := newTestWeakMap(r)
	if _, ok := empty.get(r, key); ok {
		t.Error("a map the key was never set in found an entry")
	}
	for _, v := range []Value{Undefined, Int(1), Str(r.newString("k"))} {
		if _, ok := maps[1].get(r, v); ok {
			t.Errorf("get(%v) found an entry", v)
		}
		if maps[1].delete(r, v) {
			t.Errorf("delete(%v) found an entry", v)
		}
	}
}

// TestWeakMapValuesAreMetered verifies that the memory meter counts values
// held in a WeakMap so a script cannot hide memory from a limit inside one.
func TestWeakMapValuesAreMetered(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	big := Str(r.newString(strings.Repeat("x", 1<<20)))
	obj := r.newObj(0, ClassObject)
	sym := r.newSymbol("k", true)
	mo, m := newTestWeakMap(r)
	r.objSetOwnRaw(r.global, r.atoms.intern("o"), Obj(obj), propWritable)
	r.objSetOwnRaw(r.global, r.atoms.intern("s"), Sym(sym), propWritable)
	r.objSetOwnRaw(r.global, r.atoms.intern("m"), Obj(mo), propWritable)

	meter := &memoryMeter{seen: map[unsafe.Pointer]struct{}{}}
	before := meter.walk(r)
	m.set(r, Obj(obj), big)
	if got := meter.walk(r) - before; got < 1<<20 {
		t.Errorf("an object key's value added %d bytes, want at least %d", got, 1<<20)
	}
	m.delete(r, Obj(obj))
	m.set(r, Sym(sym), big)
	if got := meter.walk(r) - before; got < 1<<20 {
		t.Errorf("a symbol key's value added %d bytes, want at least %d", got, 1<<20)
	}
}

// TestWeakSetReleasesCollectedValues verifies that WeakSet membership does not
// retain unreachable members and that rehash drops dead entries while keeping
// reachable members intact.
func TestWeakSetReleasesCollectedValues(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	so, s := newTestWeakSet(r)
	r.heap.PinRef(heap.Ref(so))

	for range 200 {
		s.add(r, Obj(r.newObj(0, ClassObject)))
	}
	kept := Obj(r.newObj(0, ClassObject))
	r.heap.PinValue(kept.HeapValue())
	s.add(r, kept)

	r.heap.CollectMajor()

	var held []Value
	for range 400 {
		value := Obj(r.newObj(0, ClassObject))
		r.heap.PinValue(value.HeapValue())
		held = append(held, value)
		s.add(r, value)
	}
	if n := liveEphemeronEntries(r, &s.m); n != 401 {
		t.Errorf("live entries after = %d, want 401: collected values were retained", n)
	}
	if !s.has(r, kept) {
		t.Error("reachable WeakSet value was dropped")
	}
}

// TestWeakMapKeyIdentity verifies that setting the same object twice overwrites
// its entry and deleting removes it completely.
func TestWeakMapKeyIdentity(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	mo, m := newTestWeakMap(r)
	r.heap.PinRef(heap.Ref(mo))
	k := Obj(r.newObj(0, ClassObject))
	r.heap.PinValue(k.HeapValue())

	m.set(r, k, Int(1))
	m.set(r, k, Int(2))
	if v, ok := m.get(r, k); !ok || v.Number() != 2 {
		t.Errorf("get = %v %v, want 2", v, ok)
	}
	if !m.delete(r, k) {
		t.Error("delete reported nothing to remove")
	}
	if _, ok := m.get(r, k); ok {
		t.Error("the entry survived delete")
	}
}

// TestWeakMapAddressReuse verifies that when engine-heap slots/refs of
// collected keys are reused for newly allocated objects, the new objects never
// inherit stale WeakMap entries and tombstones are compacted on rehash.
func TestWeakMapAddressReuse(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	mo, m := newTestWeakMap(r)
	r.heap.PinRef(heap.Ref(mo))

	stale := map[Object]bool{}
	for i := range 2000 {
		k := r.newObj(0, ClassObject)
		stale[k] = true
		m.set(r, Obj(k), Int(i))
	}
	r.heap.CollectMajor()

	reused := 0
	var held []Value
	for i := range 4000 {
		o := r.newObj(0, ClassObject)
		k := Obj(o)
		r.heap.PinValue(k.HeapValue())
		held = append(held, k)
		if stale[o] {
			reused++
		}
		if v, ok := m.get(r, k); ok {
			t.Fatalf("a new object found the collected key's value %v", v)
		}
		if m.delete(r, k) {
			t.Fatal("a new object deleted the collected key's entry")
		}
		m.set(r, k, Int(-i))
	}
	for i, k := range held {
		if v, ok := m.get(r, k); !ok || v.Number() != float64(-i) {
			t.Fatalf("key %d: get = %v %v, want %d", i, v, ok, -i)
		}
	}
	for _, k := range held[:100] {
		if !m.delete(r, k) {
			t.Fatal("delete reported nothing to remove")
		}
		if _, ok := m.get(r, k); ok {
			t.Fatal("the entry survived delete")
		}
	}
	if n := liveEphemeronEntries(r, m); n != 3900 {
		t.Errorf("the map tracks %d live keys, want 3900", n)
	}
	if reused == 0 {
		t.Log("no engine-heap Ref was reused in this run")
	}
}

// TestWeakSetAddressReuse verifies that when engine-heap slots/refs of
// collected WeakSet members are reused for new objects, the new objects are
// not falsely treated as members.
func TestWeakSetAddressReuse(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	so, s := newTestWeakSet(r)
	r.heap.PinRef(heap.Ref(so))

	stale := map[Object]bool{}
	for range 2000 {
		o := r.newObj(0, ClassObject)
		stale[o] = true
		s.add(r, Obj(o))
	}
	r.heap.CollectMajor()

	reused := 0
	var held []Value
	for range 4000 {
		o := r.newObj(0, ClassObject)
		v := Obj(o)
		r.heap.PinValue(v.HeapValue())
		held = append(held, v)
		if stale[o] {
			reused++
		}
		if s.has(r, v) {
			t.Fatal("a new object is a member in a collected one's place")
		}
		if s.delete(r, v) {
			t.Fatal("a new object deleted a collected member's entry")
		}
		s.add(r, v)
	}
	for _, v := range held {
		if !s.has(r, v) {
			t.Fatal("a member was lost")
		}
	}
	if reused == 0 {
		t.Log("no engine-heap Ref was reused in this run")
	}
}

// TestWeakMapKeySideFields verifies that inserting arrays, functions, ordinary
// objects, Dates, and frozen objects into a WeakMap leaves their visible
// properties, reflection results, and internal object representations intact.
func TestWeakMapKeySideFields(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		var a = [1, 2, 3], f = function (x) { return x * 2 }, o = {}, d = new Date(5)
		var frozen = Object.freeze({x: 1})
		f[0] = "e"
		var m = new WeakMap([[a, "a"], [f, "f"], [o, "o"], [d, "d"], [frozen, "z"]])
		a.push(4)
		o["[[WeakMapRefs]]"] = 7
		;[m.get(a), m.get(f), m.get(o), m.get(d), m.get(frozen), a.join(), a.length, f(21), f[0], d.getTime(), Array.isArray(a),
			Reflect.ownKeys(o).join(), Reflect.ownKeys(f).join(), Reflect.ownKeys(frozen).join(), JSON.stringify(o),
			JSON.stringify({...o}), Object.isFrozen(frozen), Object.getOwnPropertySymbols(o).length, o["[[WeakMapRefs]]"],
			Object.keys(Object.assign({}, frozen)).join()].join(" ")`))
	if err != nil {
		t.Fatal(err)
	}
	want := `a f o d z 1,2,3,4 4 42 e 5 true [[WeakMapRefs]] 0,length,name,prototype,caller x {"[[WeakMapRefs]]":7} {"[[WeakMapRefs]]":7} true 0 7 x`
	if got := r.strGo(v.String()); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	get := func(name string) Object { return r.objGetOwn(r.global, r.atoms.intern(name)).value().Object() }
	a, f, o := get("a"), get("f"), get("o")
	if r.objData(a) != nil {
		t.Error("the array gained unexpected payload data")
	}
	if r.objData(o) != nil {
		t.Error("an ordinary object gained unexpected payload data")
	}
	if r.objFn(f) == nil {
		t.Error("the function's metadata was lost")
	}
}

// TestWeakMapDelete checks that a deletion leaves the other keys to be found,
// past the table's end too, that a table whose keys are deleted and set again
// does not grow, and that keys are deleted among those a collection found dead
// and while a mark in steps is open.
func TestWeakMapDelete(t *testing.T) {
	t.Parallel()
	t.Run("churn_and_wraparound", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()
		sc := r.heap.OpenHandleScope()
		defer r.heap.CloseHandleScope(sc)

		mo, m := newTestWeakMap(r)
		r.heap.PinRef(heap.Ref(mo))

		// Insert enough live keys to fill a small table to its threshold and
		// force wrap-around collisions, then repeatedly delete and reinsert.
		const n = 20
		keys := make([]Value, n)
		for i := range n {
			k := Obj(r.newObj(0, ClassObject))
			r.heap.PinValue(k.HeapValue())
			keys[i] = k
			m.set(r, k, Int(i))
		}
		capBefore := m.capEntries(r.heap)
		for round := range 10 {
			for i := range n {
				k := keys[(i+round)%n]
				if !m.delete(r, k) {
					t.Fatalf("round %d key %d: delete returned false", round, i)
				}
				if _, ok := m.get(r, k); ok {
					t.Fatalf("round %d key %d: still present after delete", round, i)
				}
				for j := range n {
					if j == (i+round)%n {
						continue
					}
					v, ok := m.get(r, keys[j])
					if !ok || int(v.Number()) != j {
						t.Fatalf("round %d delete %d: key %d got (%v, %v), want (%d, true)", round, i, j, v, ok, j)
					}
				}
				m.set(r, k, Int((i+round)%n))
			}
		}
		if capAfter := m.capEntries(r.heap); capAfter != capBefore {
			t.Errorf("capacity grew from %d to %d during equal-size set/delete churn", capBefore, capAfter)
		}
	})

	t.Run("mixed_gc_tombstones", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()
		sc := r.heap.OpenHandleScope()
		defer r.heap.CloseHandleScope(sc)

		mo, m := newTestWeakMap(r)
		r.heap.PinRef(heap.Ref(mo))

		const n = 64
		live := make([]Value, 0, n/2)
		liveWant := make([]int, 0, n/2)
		for i := range n {
			k := Obj(r.newObj(0, ClassObject))
			m.set(r, k, Int(i))
			if i%2 == 0 {
				r.heap.PinValue(k.HeapValue())
				live = append(live, k)
				liveWant = append(liveWant, i)
			}
		}
		r.heap.CollectMajor()
		// Delete half the surviving keys across GC-swept DeletedKey tombstones.
		for i := 0; i < len(live); i += 2 {
			if !m.delete(r, live[i]) {
				t.Fatalf("live[%d]: delete returned false", i)
			}
		}
		for i, k := range live {
			v, ok := m.get(r, k)
			if i%2 == 0 {
				if ok {
					t.Fatalf("deleted live[%d] still present: %v", i, v)
				}
			} else if !ok || int(v.Number()) != liveWant[i] {
				t.Fatalf("kept live[%d] got (%v, %v), want (%d, true)", i, v, ok, liveWant[i])
			}
		}
		if got := liveEphemeronEntries(r, m); got != len(live)/2 {
			t.Errorf("live entries = %d, want %d", got, len(live)/2)
		}
	})

	t.Run("during_incremental_mark", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()
		sc := r.heap.OpenHandleScope()
		defer r.heap.CloseHandleScope(sc)

		mo, m := newTestWeakMap(r)
		r.heap.PinRef(heap.Ref(mo))

		const n = 64
		keys := make([]Value, n)
		vals := make([]Value, n)
		for i := range n {
			k := Obj(r.newObj(0, ClassObject))
			vo := r.newObj(0, ClassObject)
			r.objSetOwnRaw(vo, r.atoms.intern("id"), Int(i), propDefault)
			v := Obj(vo)
			r.heap.PinValue(k.HeapValue())
			keys[i], vals[i] = k, v
			m.set(r, k, v)
		}
		r.heap.RequestMark()
		r.heap.Safepoint()
		for i := 0; i < n; i += 2 {
			if !m.delete(r, keys[i]) {
				t.Fatalf("key %d: delete returned false during mark", i)
			}
		}
		r.heap.CollectMajor()
		for i := range n {
			v, ok := m.get(r, keys[i])
			if i%2 == 0 {
				if ok {
					t.Fatalf("deleted key %d survived mark", i)
				}
			} else {
				if !ok || !v.IsObject() {
					t.Fatalf("kept key %d lost during mark: (%v, %v)", i, v, ok)
				}
				id := r.objGetOwn(v.Object(), r.atoms.intern("id")).value()
				if int(id.Number()) != i {
					t.Fatalf("kept key %d value id = %v, want %d", i, id, i)
				}
			}
		}
	})
}

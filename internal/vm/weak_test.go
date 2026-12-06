package vm

import (
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"
	"weak"
)

// collected reports whether p's target is collected within a few cycles,
// releasing r's WeakMaps that have gone after each, as the interpreter would.
func collected[T any](r *Runtime, p weak.Pointer[T]) bool {
	for range 20 {
		runtime.GC()
		runtime.GC()
		// The cleanups run on a goroutine of their own; give them the time.
		time.Sleep(time.Millisecond)
		r.releaseDeadWeakMaps()
		if p.Value() == nil {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// tracked is how many keys a map holds a weak reference to, live or
// collected.
func tracked(s *weakMapState) int { return s.tracked() }

// A key nothing else holds goes, and a key that is held keeps its value.
func TestWeakMapReleasesCollectedKeys(t *testing.T) {
	r := newTestRuntime(t, Config{})
	m := newWeakMap()
	var gone weak.Pointer[Object]
	func() {
		key := newObject(nil, ClassObject)
		gone = weak.Make(key)
		m.set(r, Obj(key), Int(1))
	}()
	kept := Obj(newObject(nil, ClassObject))
	m.set(r, kept, Int(-1))
	if !collected(r, gone) {
		t.Error("unreachable key was kept alive")
	}
	if v, ok := m.get(r, kept); !ok || v.Number() != -1 {
		t.Errorf("the held key was dropped")
	}
	runtime.KeepAlive(kept)
	runtime.KeepAlive(m)
}

// The ephemeron: a value that refers to its own key does not keep the key
// alive, for an object key and for a symbol key, and the map lets go of the
// collected key's record when it next prunes.
func TestWeakMapValueRefersToKey(t *testing.T) {
	r := newTestRuntime(t, Config{})
	m := newWeakMap()
	var objRef weak.Pointer[Object]
	var symRef weak.Pointer[Symbol]
	func() {
		key := newObject(nil, ClassObject)
		value := newObjectExt(nil, ClassObject, objExtensible)
		value.setData(key)
		objRef = weak.Make(key)
		m.set(r, Obj(key), Obj(value))

		sym := NewSymbol("key", true)
		value = newObject(nil, ClassObject)
		value.appendProp(Property{value: Sym(sym)})
		symRef = weak.Make(sym)
		m.set(r, Sym(sym), Obj(value))
	}()
	if !collected(r, objRef) {
		t.Error("a WeakMap value referring to its key kept the key alive")
	}
	if !collected(r, symRef) {
		t.Error("a WeakMap value referring to its symbol key kept the key alive")
	}
	// Pruning runs as keys are added; enough of them to reach it.
	var held []Value
	for i := range 16 {
		k := Obj(newObject(nil, ClassObject))
		held = append(held, k)
		m.set(r, k, Int(i))
	}
	if n := tracked(m.state); n != len(held) {
		t.Errorf("the map tracks %d keys, want %d: the collected keys were kept", n, len(held))
	}
	runtime.KeepAlive(held)
	runtime.KeepAlive(m)
}

// A map that has gone takes its value off a key that lives on, and leaves
// another map's value for the same key where it is.
func TestWeakMapReleasesValuesWhenMapDies(t *testing.T) {
	r := newTestRuntime(t, Config{})
	key := Obj(newObject(nil, ClassObject))
	live := newWeakMap()
	live.set(r, key, Int(7))
	refs := make([]weak.Pointer[Object], 64)
	func() {
		for i := range refs {
			m := newWeakMap()
			value := newObject(nil, ClassObject)
			refs[i] = weak.Make(value)
			m.set(r, key, Obj(value))
		}
	}()
	for i, ref := range refs {
		if !collected(r, ref) {
			t.Fatalf("value %d survived its WeakMap", i)
		}
	}
	if v, ok := live.get(r, key); !ok || v.Number() != 7 {
		t.Errorf("the live WeakMap's entry = %v, %v; want 7, true", v, ok)
	}
	if kr := key.object().weakMapRefsOf(); kr.more != nil {
		t.Errorf("the key holds %d entries of maps that have gone", len(kr.more.entries))
	}
	runtime.KeepAlive(key)
	runtime.KeepAlive(live)
}

// The gap docs/status.md documents: a value that refers to its own map keeps
// the map alive while the key lives, since the key holds the value. An
// ephemeron would let both go. If this starts failing, the gap has closed:
// update the page.
func TestWeakMapValueRefersToMapKeepsIt(t *testing.T) {
	r := newTestRuntime(t, Config{})
	key := Obj(newObject(nil, ClassObject))
	var mapRef weak.Pointer[weakMap]
	func() {
		m := newWeakMap()
		value := newObjectExt(nil, ClassObject, objExtensible)
		value.setData(m)
		mapRef = weak.Make(m)
		m.set(r, key, Obj(value))
	}()
	if collected(r, mapRef) {
		t.Error("the map was collected: the gap docs/status.md describes is closed")
	}
	runtime.KeepAlive(key)
}

// The values of a map that has gone are released at the end of a turn too,
// for a runtime that runs no loop long enough to sweep.
func TestWeakMapReleasedAtEndOfTurn(t *testing.T) {
	r := newTestRuntime(t, Config{})
	key := Obj(newObject(nil, ClassObject))
	var valueRef weak.Pointer[Object]
	func() {
		m := newWeakMap()
		value := newObject(nil, ClassObject)
		valueRef = weak.Make(value)
		m.set(r, key, Obj(value))
	}()
	for i := 0; i < 20 && valueRef.Value() != nil; i++ {
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
		r.endTurn()
	}
	if valueRef.Value() != nil {
		t.Error("endTurn did not release the value of a WeakMap that had gone")
	}
	runtime.KeepAlive(key)
}

// Closing a runtime releases its WeakMaps' values, a live map's and a dead
// one's, though the host still holds their key: the runtime runs nothing
// that could miss them, and has no turns left to release them later.
func TestWeakMapReleasedWhenClosed(t *testing.T) {
	r := newTestRuntime(t, Config{})
	key := Obj(newObject(nil, ClassObject))
	live := newWeakMap()
	var liveValue, deadValue weak.Pointer[Object]
	func() {
		v := newObject(nil, ClassObject)
		liveValue = weak.Make(v)
		live.set(r, key, Obj(v))
		dead := newWeakMap()
		v = newObject(nil, ClassObject)
		deadValue = weak.Make(v)
		dead.set(r, key, Obj(v))
	}()
	r.Close()
	r.ReleaseClosed()
	if !collected(r, liveValue) {
		t.Error("a live WeakMap's value outlived the closed runtime")
	}
	if !collected(r, deadValue) {
		t.Error("a dead WeakMap's value outlived the closed runtime")
	}
	if refs := key.object().weakMapRefsOf(); refs.first.m != nil || refs.more != nil {
		t.Error("the key still holds entries")
	}
	runtime.KeepAlive(key)
	runtime.KeepAlive(live)
}

// A script that closes its own runtime runs on to its next interrupt check,
// and finds its WeakMaps as they were until then: ReleaseClosed waits for it
// to stop.
func TestWeakMapKeptWhileClosingScriptRuns(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	r.global.setOwnRaw(r.atoms.intern("closeNow"), Obj(r.newNativeFunc("closeNow", 0,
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
	wm := r.global.getOwn(r.atoms.intern("wm")).value().object().dataOf().(*weakMap)
	k := r.global.getOwn(r.atoms.intern("k")).value()
	if _, ok := wm.get(r, k); ok {
		t.Error("the entry survived ReleaseClosed once the script had stopped")
	}
}

// delete lets go of the value at once. The key stays on the map's list, its
// entry marked deleted, so that setting it again does not list it twice.
func TestWeakMapDeleteReleasesValue(t *testing.T) {
	r := newTestRuntime(t, Config{})
	m := newWeakMap()
	key := Obj(newObject(nil, ClassObject))
	var valueRef weak.Pointer[Object]
	func() {
		value := newObject(nil, ClassObject)
		valueRef = weak.Make(value)
		m.set(r, key, Obj(value))
	}()
	if !m.delete(key) {
		t.Fatal("delete reported no entry")
	}
	if m.delete(key) {
		t.Fatal("a second delete found an entry")
	}
	if _, ok := m.get(r, key); ok {
		t.Fatal("get found the deleted entry")
	}
	if !collected(r, valueRef) {
		t.Error("deleted WeakMap value stayed alive")
	}
	for i := range 3 {
		m.set(r, key, Int(i))
		m.delete(key)
	}
	m.set(r, key, Int(9))
	if v, ok := m.get(r, key); !ok || v.Number() != 9 {
		t.Errorf("get after set again = %v %v, want 9", v, ok)
	}
	if n := tracked(m.state); n != 1 {
		t.Errorf("the map lists the key %d times, want 1", n)
	}
	runtime.KeepAlive(key)
	runtime.KeepAlive(m)
}

// A key of several maps keeps one entry for each, which each map reads,
// replaces and deletes on its own.
func TestWeakMapKeyOfSeveralMaps(t *testing.T) {
	r := newTestRuntime(t, Config{})
	key := Obj(newObject(nil, ClassObject))
	maps := make([]*weakMap, 5)
	for i := range maps {
		maps[i] = newWeakMap()
		maps[i].set(r, key, Int(i))
	}
	maps[2].set(r, key, Int(20))
	if !maps[0].delete(key) {
		t.Fatal("delete from the first map found nothing")
	}
	maps[0].set(r, key, Int(100))
	want := []float64{100, 1, 20, 3, 4}
	for i, m := range maps {
		if v, ok := m.get(r, key); !ok || v.Number() != want[i] {
			t.Errorf("map %d: get = %v %v, want %v", i, v, ok, want[i])
		}
	}
	if _, ok := newWeakMap().get(r, key); ok {
		t.Error("a map the key was never set in found an entry")
	}
	for _, v := range []Value{Undefined, Int(1), Str(NewString("k"))} {
		if _, ok := maps[1].get(r, v); ok {
			t.Errorf("get(%v) found an entry", v)
		}
		if maps[1].delete(v) {
			t.Errorf("delete(%v) found an entry", v)
		}
	}
}

// The memory meter counts a WeakMap's values, which are on its keys: a
// script must not be able to hide memory from a limit in one.
func TestWeakMapValuesAreMetered(t *testing.T) {
	r := newTestRuntime(t, Config{})
	big := Str(NewString(strings.Repeat("x", 1<<20)))
	obj := newObject(nil, ClassObject)
	sym := NewSymbol("k", true)
	m := newWeakMap()
	r.global.setOwnRaw(r.atoms.intern("o"), Obj(obj), propWritable)
	r.global.setOwnRaw(r.atoms.intern("s"), Sym(sym), propWritable)
	meter := &memoryMeter{seen: map[unsafe.Pointer]struct{}{}}
	before := meter.walk(r)
	m.set(r, Obj(obj), big)
	if got := meter.walk(r) - before; got < 1<<20 {
		t.Errorf("an object key's value added %d bytes, want at least %d", got, 1<<20)
	}
	m.delete(Obj(obj))
	m.set(r, Sym(sym), big)
	if got := meter.walk(r) - before; got < 1<<20 {
		t.Errorf("a symbol key's value added %d bytes, want at least %d", got, 1<<20)
	}
	runtime.KeepAlive(m)
}

// WeakSet membership must not retain its member, and the rebuild that adding
// members brings on drops the collected ones while keeping those still held.
func TestWeakSetReleasesCollectedValues(t *testing.T) {
	s := newWeakSet()

	func() {
		for range 200 {
			s.add(Obj(newObject(nil, ClassObject)))
		}
	}()
	kept := Obj(newObject(nil, ClassObject))
	s.add(kept)

	for range 4 {
		runtime.GC()
	}
	// Insertion triggers a sweep. Hold the new members so that only the first
	// 200 are eligible to disappear.
	var held []Value
	for range 400 {
		value := Obj(newObject(nil, ClassObject))
		held = append(held, value)
		s.add(value)
	}
	if s.size > 401 {
		t.Errorf("size after = %d, want at most 401: collected values were retained", s.size)
	}
	if !s.has(kept) {
		t.Error("reachable WeakSet value was dropped")
	}
	runtime.KeepAlive(held)
	runtime.KeepAlive(kept)
}

// Two references to one object are one key: the second set replaces the
// first's value, and delete removes the one entry.
func TestWeakMapKeyIdentity(t *testing.T) {
	r := newTestRuntime(t, Config{})
	m := newWeakMap()
	k := Obj(newObject(nil, ClassObject))

	m.set(r, k, Int(1))
	m.set(r, k, Int(2))
	if v, ok := m.get(r, k); !ok || v.Number() != 2 {
		t.Errorf("get = %v %v, want 2", v, ok)
	}
	if !m.delete(k) {
		t.Error("delete reported nothing to remove")
	}
	if _, ok := m.get(r, k); ok {
		t.Error("the entry survived delete")
	}
}

// An address outlives its object and comes back as another's. A WeakMap finds
// nothing by address, its entries being on their keys, so a new object at a
// collected key's address has none of its entries -- whether asked, set, or
// deleted -- and its own are not lost to them. The map's record of the
// collected keys is pruned meanwhile.
func TestWeakMapAddressReuse(t *testing.T) {
	r := newTestRuntime(t, Config{})
	m := newWeakMap()
	// The first keys' addresses, as numbers, which keep nothing alive.
	stale := map[uintptr]bool{}
	func() {
		for i := range 2000 {
			k := Obj(newObject(nil, ClassObject))
			stale[uintptr(k.ref)] = true
			m.set(r, k, Int(i))
		}
	}()
	for range 4 {
		runtime.GC()
	}

	reused := 0
	var held []Value
	for i := range 4000 {
		k := Obj(newObject(nil, ClassObject))
		held = append(held, k)
		if stale[uintptr(k.ref)] {
			reused++
		}
		if v, ok := m.get(r, k); ok {
			t.Fatalf("a new object found the collected key's value %v", v)
		}
		if m.delete(k) {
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
		if !m.delete(k) {
			t.Fatal("delete reported nothing to remove")
		}
		if _, ok := m.get(r, k); ok {
			t.Fatal("the entry survived delete")
		}
	}
	// 2,000 collected and 3,900 held: pruning has dropped some of the
	// collected, though it need not have dropped them all.
	if n := tracked(m.state); n >= 5900 {
		t.Errorf("the map tracks %d keys: the collected ones were never pruned", n)
	}
	if reused == 0 {
		t.Log("no address was reused, so this run did not test reuse")
	}
	runtime.KeepAlive(held)
}

// A WeakSet does find its members by address. A collected member's entry
// names nothing, so a new object at its address is not a member -- whether
// asked or deleted -- and becomes one when added.
func TestWeakSetAddressReuse(t *testing.T) {
	s := newWeakSet()
	stale := map[uintptr]bool{}
	func() {
		for range 2000 {
			v := Obj(newObject(nil, ClassObject))
			stale[uintptr(v.ref)] = true
			s.add(v)
		}
	}()
	for range 4 {
		runtime.GC()
	}
	reused := 0
	var held []Value
	for range 4000 {
		v := Obj(newObject(nil, ClassObject))
		held = append(held, v)
		if stale[uintptr(v.ref)] {
			reused++
		}
		if s.has(v) {
			t.Fatal("a new object is a member in a collected one's place")
		}
		if s.delete(v) {
			t.Fatal("a new object deleted a collected member's entry")
		}
		s.add(v)
	}
	for _, v := range held {
		if !s.has(v) {
			t.Fatal("a member was lost")
		}
	}
	if reused == 0 {
		t.Log("no address was reused, so this run did not test reuse")
	}
	runtime.KeepAlive(held)
}

// A key keeps its values in the WeakMaps it is a key of in a private
// property under atomWeakMapRefs, which nothing a script does can see or
// name, whatever its kind: an array's side fields have no room for them
// (arrayExt), and an ordinary object may have none. Each goes on as it was.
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
	if got := v.String().Go(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	get := func(name string) *Object { return r.global.getOwn(r.atoms.intern(name)).value().Object() }
	a, f, o, d := get("a"), get("f"), get("o"), get("d")
	if a.ext() == nil || a.dataOf() != nil {
		t.Error("the array's side fields have data")
	}
	for name, x := range map[string]*Object{"array": a, "function": f, "object": o, "Date": d} {
		if p := x.getOwn(atomWeakMapRefs); !p.ok() || p.flags()&propPrivate == 0 || p.value().IsObject() || x.weakMapRefsOf() == nil {
			t.Errorf("the %s's WeakMaps are not in its private property", name)
		}
	}
	if o.ext() != nil {
		t.Error("an ordinary object was given side fields")
	}
	if f.fn() == nil {
		t.Error("the function's data did not move with its side fields")
	}
}

func TestWeakMapPruneBlocks(t *testing.T) {
	t.Parallel()
	const count = 5*weakKeyBlock + 17
	s := &weakMapState{pruneAt: count + 1}
	s.keys = s.first[:0]
	var live []*weakMapRefs
	for i := 0; i < count; i++ {
		// A zero weak pointer reads as a collected record.
		var k weakKey
		if i%3 != 0 {
			refs := &weakMapRefs{}
			refs.first.m = s
			live = append(live, refs)
			k = makeWeakKey(unsafe.Pointer(refs))
		}
		s.track(k)
	}
	s.prune()
	if got := s.tracked(); got != len(live) {
		t.Fatalf("tracked %d keys, want %d", got, len(live))
	}
	s.release(nil)
	for i, refs := range live {
		if refs.first.m != nil {
			t.Fatalf("live key %d lost during pruning", i)
		}
	}
}

// A partial refill must neither reuse a live holder nor keep those
// already given out alive in the unused tail of the batch.
func TestWeakMapHolderRefills(t *testing.T) {
	t.Parallel()
	var q weakMapRegistry
	seen := make(map[*weakMapRefs]bool)
	for range 2048 {
		h := q.takeHolder()
		if h == nil || seen[h] {
			t.Fatal("missing or reused holder")
		}
		seen[h] = true
		if len(q.holders) == 0 {
			for _, spare := range q.holders[:cap(q.holders)] {
				if spare != nil {
					t.Fatal("drained batch retains a holder")
				}
			}
		}
	}
}

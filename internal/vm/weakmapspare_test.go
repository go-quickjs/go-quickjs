package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestWeakMapKeysOfMapsAfterMaps verifies that keys shared across many
// WeakMaps (objects, arrays, and unregistered symbols) produce Node's exact
// answers before and after collecting dead maps, adding new maps, deleting,
// and re-setting entries.
func TestWeakMapKeysOfMapsAfterMaps(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	run := func(src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	got := run(`
		var keys = [], maps = new Array(60);
		for (var i = 0; i < 300; i++) keys.push(i % 3 == 0 ? Symbol("s" + i) : i % 3 == 1 ? { i: i } : [i]);
		function fill(m, j) {
			for (var i = j % 7; i < keys.length; i += 1 + j % 5) m.set(keys[i], j * 1000 + i);
			return m;
		}
		function census() {
			var n = 0, sum = 0;
			for (var j = 0; j < maps.length; j++)
				if (maps[j])
					for (var i = 0; i < keys.length; i++)
						if (maps[j].has(keys[i])) { n++; sum += maps[j].get(keys[i]); }
			return n + " " + sum;
		}
		for (var j = 0; j < 40; j++) maps[j] = fill(new WeakMap(), j);
		var a = census();
		for (var j = 1; j < 40; j++) maps[j] = null;
		a + " | " + census()`)
	if want := "5440 102518142 | 300 44850"; got != want {
		t.Fatalf("before the collection: %q, want %q", got, want)
	}
	r.heap.CollectMajor()
	got = run(`
		for (var j = 40; j < 60; j++) maps[j] = fill(new WeakMap(), j);
		var c = census();
		for (var j = 0; j < maps.length; j += 3)
			if (maps[j]) for (var i = 0; i < keys.length; i += 2) maps[j].delete(keys[i]);
		var d = census();
		for (var j = 0; j < maps.length; j += 6)
			if (maps[j]) for (var i = 0; i < keys.length; i += 4) maps[j].set(keys[i], -i);
		[c, d, census()].join(" | ")`)
	if want := "3014 132628785 | 2364 108204239 | 2664 108159839"; got != want {
		t.Fatalf("after the collection: %q, want %q", got, want)
	}
}

// TestWeakMapTombstoneReuseAndCompaction verifies that repeated churn of
// dead/deleted WeakMap keys compacts the KindEphemeronTable without unbounded
// capacity growth while preserving live entries.
func TestWeakMapTombstoneReuseAndCompaction(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	mo, m := newTestWeakMap(r)
	r.heap.PinRef(heap.Ref(mo))

	liveKey := Obj(r.newObj(0, ClassObject))
	r.heap.PinValue(liveKey.HeapValue())
	m.set(r, liveKey, Int(77))

	for round := range 20 {
		for i := range 32 {
			k := Obj(r.newObj(0, ClassObject))
			m.set(r, k, Int(round*100+i))
		}
		r.heap.CollectMajor()
	}
	// One more set triggers rehash/compaction of dead tombstones.
	extraKey := Obj(r.newObj(0, ClassObject))
	r.heap.PinValue(extraKey.HeapValue())
	m.set(r, extraKey, Int(88))

	if capN := m.capEntries(r.heap); capN > 128 {
		t.Errorf("ephemeron table grew to %d entries after churn, want <= 128", capN)
	}
	if v, ok := m.get(r, liveKey); !ok || v.Number() != 77 {
		t.Errorf("liveKey = %v, %v; want 77, true", v, ok)
	}
	if v, ok := m.get(r, extraKey); !ok || v.Number() != 88 {
		t.Errorf("extraKey = %v, %v; want 88, true", v, ok)
	}
}

// TestWeakCollectionsAgreeWithNode verifies WeakMap and WeakSet behavior over
// objects, arrays, and symbols (including registered symbol rejection) against
// Node's exact answers.
func TestWeakCollectionsAgreeWithNode(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		var out = [];
		var keys = [];
		for (var i = 0; i < 300; i++) keys.push(i % 3 == 0 ? Symbol("s" + i) : i % 3 == 1 ? { i: i } : [i]);
		var maps = [];
		for (var j = 0; j < 40; j++) {
		  var m = new WeakMap();
		  for (var i = j % 7; i < keys.length; i += 1 + j % 5) m.set(keys[i], j * 1000 + i);
		  maps.push(m);
		}
		var sum = 0, n = 0;
		for (var j = 0; j < maps.length; j++)
		  for (var i = 0; i < keys.length; i++)
		    if (maps[j].has(keys[i])) { n++; sum += maps[j].get(keys[i]); }
		out.push(n, sum);
		for (var j = 0; j < maps.length; j += 2)
		  for (var i = 0; i < keys.length; i += 3) maps[j].delete(keys[i]);
		n = 0; sum = 0;
		for (var j = 0; j < maps.length; j++)
		  for (var i = 0; i < keys.length; i++)
		    if (maps[j].has(keys[i])) { n++; sum += maps[j].get(keys[i]); }
		out.push(n, sum);
		for (var j = 0; j < maps.length; j += 4)
		  for (var i = 0; i < keys.length; i += 6) maps[j].set(keys[i], -i);
		n = 0; sum = 0;
		for (var j = 0; j < maps.length; j++)
		  for (var i = 0; i < keys.length; i++)
		    if (maps[j].has(keys[i])) { n++; sum += maps[j].get(keys[i]); }
		out.push(n, sum);
		try { new WeakMap().set(Symbol.for("reg"), 1); out.push("no error"); } catch (e) { out.push(e.constructor.name); }
		try { new WeakSet().add(Symbol.for("reg")); out.push("no error"); } catch (e) { out.push(e.constructor.name); }
		out.push(new WeakMap().has(Symbol.for("reg")), new WeakSet().has(Symbol.for("reg")), new WeakMap().delete(Symbol.for("reg")));
		var ws = new WeakSet();
		for (var i = 0; i < keys.length; i += 2) ws.add(keys[i]);
		for (var i = 0; i < keys.length; i += 4) ws.delete(keys[i]);
		for (var i = 0; i < keys.length; i += 8) ws.add(keys[i]);
		n = 0;
		for (var i = 0; i < keys.length; i++) if (ws.has(keys[i])) n += i;
		out.push(n, ws.has({}), ws.delete({}), ws.has(1));
		out.join(" ");`))
	if err != nil {
		t.Fatal(err)
	}
	want := "5440 102518142 4668 88528588 5168 88455088 TypeError TypeError false false false 16874 false false false"
	if got := r.strGo(v.String()); got != want {
		t.Errorf("got  %q, want %q", got, want)
	}
}

// TestWeakMapReleasesValuesOfSymbolKeys verifies that a dead WeakMap releases
// values keyed by live unregistered symbols just as it does for object keys.
func TestWeakMapReleasesValuesOfSymbolKeys(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	sym := Sym(r.newSymbol("k", true))
	obj := Obj(r.newObj(0, ClassObject))
	r.heap.PinValue(sym.HeapValue())
	r.heap.PinValue(obj.HeapValue())

	liveObj, live := newTestWeakMap(r)
	r.heap.PinRef(heap.Ref(liveObj))
	live.set(r, sym, Int(1))
	live.set(r, obj, Int(2))

	refs := make([]*heapWeakObj, 16)
	for i := range refs {
		_, m := newTestWeakMap(r)
		value := r.newObj(0, ClassObject)
		refs[i] = watchObject(r, value)
		if i%2 == 0 {
			m.set(r, sym, Obj(value))
			m.set(r, obj, Int(i))
		} else {
			m.set(r, obj, Int(i))
			m.set(r, sym, Obj(value))
		}
	}
	r.heap.CollectMajor()
	for i, ref := range refs {
		if ref.alive() {
			t.Fatalf("value %d of a symbol key survived its WeakMap", i)
		}
	}
	if v, ok := live.get(r, sym); !ok || v.Number() != 1 {
		t.Errorf("the live map's symbol entry = %v %v, want 1", v, ok)
	}
	if v, ok := live.get(r, obj); !ok || v.Number() != 2 {
		t.Errorf("the live map's object entry = %v %v, want 2", v, ok)
	}
}

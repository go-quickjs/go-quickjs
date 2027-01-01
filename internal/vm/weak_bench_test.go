package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// The weak collections' costs on the engine heap's ephemeron tables, against a
// Map's and against making the keys themselves.

// Sinks, so that what a benchmark makes is used.
var (
	weakBenchValue  Value
	weakBenchObject Object
	weakBenchSymbol Symbol
)

// BenchmarkWeakMapHot sets and gets keys that already have entries: the
// steady state of a cache keyed by objects.
func BenchmarkWeakMapHot(b *testing.B) {
	r := newTestRuntime(b, Config{})
	defer r.Close()
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	mo, m := newTestWeakMap(r)
	r.heap.PinRef(heap.Ref(mo))
	keys := make([]Value, 256)
	for i := range keys {
		keys[i] = Obj(r.newObj(0, ClassObject))
		r.heap.PinValue(keys[i].HeapValue())
		m.set(r, keys[i], Int(i))
	}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		key := keys[i&255]
		m.set(r, key, Int(i))
		weakBenchValue, _ = m.get(r, key)
		i++
	}
}

// BenchmarkWeakMapInsert gives one map a new key each time, the key made
// too: what tagging fresh objects costs.
func BenchmarkWeakMapInsert(b *testing.B) {
	r := newTestRuntime(b, Config{})
	defer r.Close()
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	mo, m := newTestWeakMap(r)
	r.heap.PinRef(heap.Ref(mo))
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		m.set(r, Obj(r.newObj(0, ClassObject)), Int(i))
		i++
	}
}

// BenchmarkWeakMapFirstSet makes a map and gives it its first key each time.
func BenchmarkWeakMapFirstSet(b *testing.B) {
	r := newTestRuntime(b, Config{})
	defer r.Close()
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		_, m := newTestWeakMap(r)
		m.set(r, Obj(r.newObj(0, ClassObject)), Int(i))
		i++
	}
}

// BenchmarkWeakSetHot adds and asks about members already in the set.
func BenchmarkWeakSetHot(b *testing.B) {
	r := newTestRuntime(b, Config{})
	defer r.Close()
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	so, s := newTestWeakSet(r)
	r.heap.PinRef(heap.Ref(so))
	keys := make([]Value, 256)
	for i := range keys {
		keys[i] = Obj(r.newObj(0, ClassObject))
		r.heap.PinValue(keys[i].HeapValue())
		s.add(r, keys[i])
	}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		key := keys[i&255]
		s.add(r, key)
		if !s.has(r, key) {
			b.Fatal("lost member")
		}
		i++
	}
}

// BenchmarkWeakSetInsert adds a new member each time, the member made too.
func BenchmarkWeakSetInsert(b *testing.B) {
	r := newTestRuntime(b, Config{})
	defer r.Close()
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	so, s := newTestWeakSet(r)
	r.heap.PinRef(heap.Ref(so))
	b.ReportAllocs()
	for b.Loop() {
		s.add(r, Obj(r.newObj(0, ClassObject)))
	}
}

// BenchmarkMapHot is BenchmarkWeakMapHot for a Map, to compare with.
func BenchmarkMapHot(b *testing.B) {
	r := newTestRuntime(b, Config{})
	defer r.Close()
	m := newJSMap(r)
	keys := make([]Value, 256)
	for i := range keys {
		keys[i] = Obj(r.newObj(0, ClassObject))
		m.set(r, keys[i], Int(i))
	}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		key := keys[i&255]
		m.set(r, key, Int(i))
		weakBenchValue, _ = m.get(r, key)
		i++
	}
}

// BenchmarkNewObject is what making a key costs, which the insert benchmarks
// include: subtract it to see their own.
func BenchmarkNewObject(b *testing.B) {
	r := newTestRuntime(b, Config{})
	defer r.Close()
	b.ReportAllocs()
	for b.Loop() {
		weakBenchObject = r.newObj(0, ClassObject)
	}
}

// BenchmarkNewSymbol is what making a symbol costs on the engine heap.
func BenchmarkNewSymbol(b *testing.B) {
	r := newTestRuntime(b, Config{})
	defer r.Close()
	b.ReportAllocs()
	for b.Loop() {
		weakBenchSymbol = r.newSymbol("key", true)
	}
}

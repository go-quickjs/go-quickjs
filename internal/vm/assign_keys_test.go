package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestAssignHasTheKeysItBeganWith: Object.assign holds the layout its source had as it
// began, and the names of its properties by it, until it has gone through them, also where
// a setter on the target has given the source another and no object has that one.
func TestAssignHasTheKeysItBeganWith(t *testing.T) {
	t.Parallel()
	const src = `
function run(rec, n) {
	const p = 'q' + n + 'x', so = {}, t = {}
	// By calls that no site's cache sees.
	if (rec) Reflect.set(so, 5, 1)
	for (const c of ['a', 'b', 'c']) Reflect.set(so, p + c, 1)
	Object.defineProperty(t, rec ? 5 : p + 'a', { set(v) {
		for (const c of ['a', 'b', 'c']) Reflect.deleteProperty(so, p + c)
		gc()
		for (let i = 0; i < 40; i++) Reflect.set(so, 'new' + n + '_' + i, i)
	} })
	return Object.keys(Object.assign(t, so)).join()
}
const wrong = []
for (const rec of [false, true]) for (let n = 0; n < 40; n++) { const g = run(rec, n); if (g !== '') wrong.push([rec, n, g]) }
wrong.length + ' ' + wrong.slice(0, 3).join(' ')`
	for _, native := range nativeModes {
		r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true}}}.withNative(native))
		r.objSetOwnRaw(r.global, r.atoms.intern("gc"), Obj(r.newNativeFunc("gc", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			r.GC()
			return Undefined, nil
		})), propDefault)
		before := r.heap.MemoryStats().MajorGCs
		got, err := hostRun(t, r, src)
		if err != nil || got != "0 " {
			t.Errorf("native handlers %v: got %q, %v, want no name", native, got, err)
		}
		if n := r.heap.MemoryStats().MajorGCs - before; n < 80 && r.heap.ScansStack() {
			t.Errorf("native handlers %v: %d collections, want one a call", native, n)
		}
	}
}

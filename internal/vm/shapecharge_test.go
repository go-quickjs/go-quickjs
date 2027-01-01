package vm

import (
	"fmt"
	"testing"
	"unsafe"
)

// The array of an object's own keys is counted when it is made, once, however
// many layouts the object goes through with it: as it is changed after a cache
// has remembered its layout, each change is another one. An array that is new
// is counted whole: a shared layout's copy, and what an own one grows into.
func TestKeysOfOwnLayoutsCountedOnce(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	stressRun(t, r, `var o = {}; for (let i = 0; i < 1000; i++) o["key " + i] = i; delete o["key 3"];
		var few = {a: 1, b: 2, c: 3}, proto = {}; proto["key 7"] = 1; 1`)
	keySize := uint64(unsafe.Sizeof(propKey{}))
	counted := func(do func()) uint64 {
		n := r.layoutTables.counted
		do()
		return r.layoutTables.counted - n
	}
	layout := func(o Object) *shape {
		s := r.objShape(o)
		if s == nil || !s.unique || s.loose {
			t.Fatal("the object has no layout of its own")
		}
		return s
	}

	// A shared layout's keys are copied at the first change, and that alone.
	few := globalObject(r, "few")
	if r.objShape(few).unique {
		t.Fatal("few's layout is its own from the first")
	}
	got := counted(func() { r.layoutChanged(few) })
	if want := uint64(cap(layout(few).keys)) * keySize; got != want {
		t.Errorf("a shared layout's copy counts %d bytes, want %d", got, want)
	}

	o := globalObject(r, "o")
	for _, c := range []struct {
		name   string
		change func(i int)
	}{
		{"deleted", func(i int) { r.objDeleteOwn(o, r.atoms.intern(fmt.Sprint("key ", 100+i))) }},
		{"an attribute changed", func(int) { r.layoutChanged(o) }},
	} {
		if n := counted(func() {
			for i := range 200 {
				s := layout(o)
				s.marks |= shapeSeen
				if c.change(i); layout(o) == s {
					t.Fatalf("%s: the layout a cache has was changed in place", c.name)
				}
			}
		}); n != 0 {
			t.Errorf("%s: 200 changes that make no array count %d bytes", c.name, n)
		}
	}
	// Additions count what the array grows into, whether a cache has the
	// layout or not.
	for _, seen := range []bool{true, false} {
		want := uint64(0)
		got := counted(func() {
			for i := range 2000 {
				s := layout(o)
				if seen {
					s.marks |= shapeSeen
				}
				room := cap(s.keys)
				r.objAppendProp(o, Property{key: r.atoms.intern(fmt.Sprint("added ", i, seen)), value: Int(1), flags: propDefault})
				if c := cap(layout(o).keys); c != room {
					want += uint64(c) * keySize
				}
			}
		})
		if got != want || want == 0 {
			t.Errorf("seen %v: 2000 additions count %d bytes, want %d", seen, got, want)
		}
	}
	r.checkShape(o)
}

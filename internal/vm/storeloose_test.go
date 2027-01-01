package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// A write to an object of a loose layout -- one of the object's own, which
// changes in place as a property is added or deleted -- is remembered by no
// write's cache, whose entry would answer for the layout after the property
// is deleted too, the value then written where no property is. An array, a
// function, a Date or a Map can have one where the prototype it is given has
// a loose layout itself: one made with no prototype, or on such a one, that
// is empty or was given its properties by its literal (rootIn). Each round
// adds y, reads it back and deletes it; the site then writes a y that stays,
// beside a property z put there before or not, once more over itself, and
// one on another object of the same prototype, which leaves the first
// object's as it was.
func TestStoreCacheKeepsNoLooseLayout(t *testing.T) {
	t.Parallel()
	// Compiled for each object, so that its sites are its own.
	const src = `(function () {
	const o = Object.setPrototypeOf(%[1]s, %[2]s), beside = %[3]v
	if (beside) o.z = 'z'
	function names() { return Reflect.ownKeys(o).filter(k => k === 'y' || k === 'z').join('') }
	function write(o, v) { o.y = v }
	function called(o, n) {
		let bad = 0
		for (let i = 0; i < n; i++) { write(o, i); if (o.y !== i) bad++; delete o.y; if (o.y !== undefined) bad++ }
		return bad
	}
	function loop(o, n) {
		let bad = 0
		for (let i = 0; i < n; i++) { o.y = i; if (o.y !== i) bad++; delete o.y }
		return bad
	}
	let bad = 0
	for (let i = 0; i < 20; i++) bad += called(o, 300) + loop(o, 300)
	const got = [bad, names()]
	write(o, 7); got.push(o.y, names())
	write(o, 8); got.push(o.y, o.z, names())
	const other = Object.setPrototypeOf(%[1]s, Object.getPrototypeOf(o))
	write(other, 9); got.push(other.y, Object.keys(other).filter(k => k === 'y').length, o.y)
	return got.join()
})()`
	objects := []string{"[2]", "function () {}", "new Date(0)", "new Map()"}
	protos := []string{"Object.create(null)", "Object.create(Object.create(null))", "{__proto__: null, q: 1}"}
	modes := []struct {
		name string
		cfg  Config
	}{
		{"interpreter", Config{}.withNative(true)},
		{"Go handlers", Config{}.withNative(false)},
	}
	if jitBuilt {
		modes = append(modes, struct {
			name string
			cfg  Config
		}{"JIT", Config{JIT: true}.withNative(true)})
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, m.cfg)
			defer r.Close()
			for _, object := range objects {
				for _, proto := range protos {
					for beside, want := range map[bool]string{false: "0,,7,y,8,,y,9,1,8", true: "0,z,7,zy,8,z,zy,9,1,8"} {
						v, err := r.Run(compileForTest(t, fmt.Sprintf(src, object, proto, beside)))
						if err != nil {
							t.Fatal(err)
						}
						if got := r.strGo(v.String()); got != want {
							t.Errorf("%s of prototype %s, another property beside %v: got %s, want %s", object, proto, beside, got, want)
						}
					}
				}
			}
			if m.cfg.JIT && r.JITStats().Entries == 0 {
				countErrorf(t, "no native code ran")
			}
		})
	}
}

// A write of a property an object of a loose layout has already gives the
// object a layout of its own that a cache may remember, once: the site's
// entry is that layout's, and the writes after it are the entry's. An
// addition gives it none. A site that writes to a new such object each time
// gives up, and the objects it meets from then on keep the layouts they
// have.
func TestStoreCacheGivesALooseObjectALayoutOnce(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		r := newTestRuntime(t, Config{}.withNative(native))
		defer r.Close()
		get := func(src string) Object {
			t.Helper()
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			return v.Object()
		}
		site := func(name string) *propCache {
			t.Helper()
			cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure
			for _, w := range cl.fn.RegCompiled().Code {
				if w.Op() == bytecode.RSetProp {
					return &cl.ic[w.C()]
				}
			}
			t.Fatalf("%s has no write", name)
			return nil
		}
		o := get(`
			var bare = Object.create(null)
			function make() { return Object.setPrototypeOf([1], bare) }
			function add(o, v) { o.y = v }
			function write(o, v) { o.y = v }
			function fresh(o, v) { o.y = v }
			var o = make(); add(o, 1); o`)
		if s := r.objShape(o); !s.loose {
			t.Fatalf("native %v: an addition gave the object a layout a cache may remember", native)
		}
		get(`write(o, 2); o`)
		s := r.objShape(o)
		if s.loose || !s.unique {
			t.Errorf("native %v: a write left the object a layout loose %v, unique %v", native, s.loose, s.unique)
		}
		get(`for (var i = 0; i < 50; i++) write(o, i); o`)
		if c := site("write"); r.objShape(o) != s || c.shape != s || c.fills != 1 {
			t.Errorf("native %v: after 50 writes the object's layout is the first's %v, the site's entry's %v, its fills %d", native, r.objShape(o) == s, c.shape == s, c.fills)
		}
		all := get(`
			var all = []
			for (var i = 0; i < 50; i++) { var a = make(); a.y = 0; fresh(a, i); all.push(a) }
			all`)
		given := 0
		for i, v := range r.objElems(all) {
			o := v.Object()
			if got := r.objVals(o)[r.objFindOwn(o, r.atoms.intern("y"))]; !got.sameBits(Int(i)) {
				t.Errorf("native %v: object %d was given %v", native, i, got)
			}
			if !r.objShape(o).loose {
				given++
			}
		}
		if c := site("fresh"); given != maxCacheFills || c.fills != maxCacheFills {
			t.Errorf("native %v: %d of 50 new objects given a layout, the site's fills %d; want %d of each", native, given, c.fills, maxCacheFills)
		}
	}
}

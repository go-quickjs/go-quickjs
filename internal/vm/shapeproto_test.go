package vm

import "testing"

// shapeProtoRun runs src in r and returns the object it ends with.
func shapeProtoRun(t *testing.T, r *Runtime, src string) Object {
	t.Helper()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	if !v.IsObject() {
		t.Fatalf("%s: not an object", src)
	}
	return v.Object()
}

// An object of a shared layout given a new prototype takes the shared
// layout an object made on that prototype has with the same keys, each
// with the same attributes -- a read-only one, an accessor -- at the same
// position, where it had been given a layout of its own, which every cache
// met anew. Its values and what it inherits are as before; a key with other
// attributes, or the keys in another order, is another layout.
func TestShapeProtoTransition(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	shapeProtoRun(t, r, `
		var p = {m() { return 7 }}
		// The first object made on p keeps it in its table: p has been met.
		var first = Object.create(p)
		function give(o, writable) {
			o.x = 1
			Object.defineProperty(o, "y", {value: 2, writable: writable, enumerable: true, configurable: true})
			Object.defineProperty(o, "z", {get() { return 3 }, enumerable: true, configurable: true})
			return o
		}
		var built = give(Object.create(p), false)
		var moved = Object.setPrototypeOf(give({}, false), p)
		var viaProto = give({}, false); viaProto.__proto__ = p
		var writable = Object.setPrototypeOf(give({}, true), p)
		var other = {}; other.y = 2; other.x = 1; Object.setPrototypeOf(other, p)
		built`)
	get := func(name string) Object { return shapeProtoRun(t, r, name) }
	built, moved, viaProto := get("built"), get("moved"), get("viaProto")
	writable, other := get("writable"), get("other")
	if r.objShape(built).unique || r.objShape(built).loose {
		t.Fatal("an object made on a prototype objects were made on has a layout of its own")
	}
	for name, o := range map[string]Object{"moved": moved, "viaProto": viaProto} {
		if r.objShape(o) != r.objShape(built) {
			t.Errorf("%s: layout unique=%v, not the layout of an object made on p with the same keys", name, r.objShape(o).unique)
		}
	}
	if r.objShape(writable) == r.objShape(built) || r.objShape(writable).unique {
		t.Errorf("a writable y: same layout %v, unique %v; want another shared layout", r.objShape(writable) == r.objShape(built), r.objShape(writable).unique)
	}
	if k := r.objShape(writable).keys[1]; k.flags&propWritable == 0 {
		t.Errorf("a writable y lost its attribute: flags %#x", k.flags)
	}
	if k := r.objShape(moved).keys[1]; k.flags&propWritable != 0 {
		t.Errorf("a read-only y became writable: flags %#x", k.flags)
	}
	if k := r.objShape(moved).keys[2]; k.flags&propAccessor == 0 {
		t.Errorf("an accessor z became data: flags %#x", k.flags)
	}
	if r.objShape(other) == r.objShape(built) || r.objShape(other).unique || r.objShape(other).keys[0].key != r.atoms.intern("y") {
		t.Errorf("keys in another order: same layout %v, unique %v", r.objShape(other) == r.objShape(built), r.objShape(other).unique)
	}
	got := shapeProtoRunString(t, r, `
		function check(o) {
			"use strict"
			var out = [o.x, o.y, o.z, o.m(), Object.getPrototypeOf(o) === p, Object.keys(o).join()]
			try { o.y = 9 } catch (e) { out.push(e.name) }
			out.push(o.y)
			return out
		}
		String([check(moved), check(viaProto), check(writable), other.x, other.y, other.m(), Object.keys(other).join()])`)
	want := "1,2,3,7,true,x,y,z,TypeError,2,1,2,3,7,true,x,y,z,TypeError,2,1,2,3,7,true,x,y,z,9,1,2,7,y,x"
	if got != want {
		t.Errorf("values after the change:\n got %s\nwant %s", got, want)
	}
}

// shapeProtoRunString runs src in r and returns its value as a string.
func shapeProtoRunString(t *testing.T, r *Runtime, src string) string {
	t.Helper()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	return r.strGo(v.String())
}

// Where the tree does not share the layout, an object given a new
// prototype has a layout of its own, as before: the first object made on
// a prototype, an object of a layout of its own, one that keeps its
// prototype in its table, one given no prototype.
func TestShapeProtoTransitionKeepsOwn(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	shapeProtoRun(t, r, `
		var fresh = Object.setPrototypeOf({a: 1, b: 2}, {f: 1})
		var q = {}; Object.create(q)
		var deleted = {a: 1, b: 2, c: 3}; delete deleted.b; Object.setPrototypeOf(deleted, q)
		var none = Object.setPrototypeOf({a: 1}, null)
		var poly = Object.create({g: 1}); poly.a = 1; Object.setPrototypeOf(poly, q)
		fresh`)
	for _, name := range []string{"fresh", "deleted", "none"} {
		if o := shapeProtoRun(t, r, name); !r.objShape(o).unique {
			t.Errorf("%s: a shared layout", name)
		}
	}
	if s := shapeProtoRunString(t, r, `String([fresh.a, fresh.b, fresh.f, deleted.a, deleted.c, "b" in deleted, Object.getPrototypeOf(none), poly.a, Object.getPrototypeOf(poly) === q])`); s != "1,2,1,1,3,false,,1,true" {
		t.Errorf("values: %s", s)
	}
}

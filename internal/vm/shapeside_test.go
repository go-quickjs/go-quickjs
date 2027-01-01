package vm

import (
	"testing"
	"unsafe"
)

// A shape keeps what few layouts have -- a prototype's roots past the
// first, its chain's cell, a for-in loop's keys -- on a side it has only
// when it needs one, so that the layout of an object made on a prototype
// of its own is in the 128-byte size class (96 on 32 bits), not 144's --
// 112's (80) until it was given the number the caches hash (num), for
// which no hole in it had room; and a prototype's side goes with its
// layout when the layout is given a new identity, its cell still
// invalidated as its chain changes.
func TestShapeSide(t *testing.T) {
	t.Parallel()
	size, want := unsafe.Sizeof(shape{}), uintptr(128)
	if unsafe.Sizeof(uintptr(0)) == 4 {
		want = 96
	}
	if size > want {
		t.Errorf("shape is %d bytes; want at most %d", size, want)
	}
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		var p = {m: 1}
		var a = Object.create(p), b = Object.create(p)
		var q = Object.create(p), c0 = Object.create(q), c = Object.create(q)
		function rd(o) { return o.m }
		function absent(o) { return o.nothing }
		var got = 0
		for (var i = 0; i < 5; i++) got += rd(c) + (absent(c) === undefined ? 1 : 0)
		var w = {u: 1, v: 2}, keys = ""
		for (var k in w) keys += k`)); err != nil {
		t.Fatal(err)
	}
	if a := globalObject(r, "a"); r.objShape(a).side != nil {
		t.Errorf("first object made on p: side %+v; want none", *r.objShape(a).side)
	}
	if p := globalObject(r, "p"); r.objShape(p).protoRoot() == nil {
		t.Errorf("p, the prototype of b: no root kept on its layout")
	}
	if b := globalObject(r, "b"); r.objShape(b).side != nil {
		t.Errorf("second object made on p: side %+v; want none", *r.objShape(b).side)
	}
	if w := globalObject(r, "w"); r.objShape(w).side == nil || r.objShape(w).side.forIn == nil {
		t.Errorf("object walked by for-in: no keys kept on its layout's side")
	}
	q := globalObject(r, "q")
	info := infoOf[struct{}](r.objShape(q))
	if info == nil {
		t.Fatalf("q, a prototype a read found a property past: no cell on its layout")
	}
	// q's layout, which caches remember, is given a new identity as q is
	// given a property: the side goes with it.
	old := r.objShape(q)
	if _, err := r.Run(compileForTest(t, `q.extra = 1`)); err != nil {
		t.Fatal(err)
	}
	if r.objShape(q) == old {
		t.Fatalf("q given a property kept the layout caches remembered")
	}
	if infoOf[struct{}](r.objShape(q)) != info || old.side != nil {
		t.Errorf("q's new layout: info %p, old layout's side %p; want %p and none", infoOf[struct{}](r.objShape(q)), old.side, info)
	}
	v, err := r.Run(compileForTest(t, `
		Object.setPrototypeOf(q, {m: 7})
		var after = 0
		for (var i = 0; i < 5; i++) after += rd(c) + (absent(c) === undefined ? 1 : 0)
		got + "," + after + "," + keys`))
	if err != nil {
		t.Fatal(err)
	}
	if s := r.strGo(v.String()); s != "10,40,uv" {
		t.Errorf("reads through the chain = %s; want 10,40,uv", s)
	}
}

// A shared layout's first child extends its keys' array in place and the
// others copy it, which the shape no longer records but reads off its first
// transition (extendKeys): three objects grown from one layout by different
// keys, and one of them grown further, each have their own keys, and only
// the first child shares its parent's array.
func TestShapeChildKeys(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		function mk() { return {} }
		var o1 = mk(); o1.a = 1; o1.b = 2; o1.c = 3; o1.d = 4
		var o2 = mk(); o2.a = 1; o2.b = 2; o2.c = 3; o2.e = 5
		var o3 = mk(); o3.a = 1; o3.b = 2; o3.c = 3; o3.f = 6
		o1.g = 7;
		[o1, o2, o3].map(o => Object.keys(o).join("")).join(",")`))
	if err != nil {
		t.Fatal(err)
	}
	if s := r.strGo(v.String()); s != "abcdg,abce,abcf" {
		t.Errorf("keys = %s; want abcdg,abce,abcf", s)
	}
	o1, o2, o3 := globalObject(r, "o1"), globalObject(r, "o2"), globalObject(r, "o3")
	x := r.objShape(o1).parent.parent
	if x == nil || r.objShape(o2).parent != x || r.objShape(o3).parent != x || x.n != 3 {
		t.Fatalf("o1, o2 and o3 do not grow from one layout of a, b and c")
	}
	if x.next != r.objShape(o1).parent || x.nextEdge() != shapeEdge(r.objShape(o1).keys[3]) {
		t.Errorf("x's first transition is not o1's by d")
	}
	if len(x.more) != 2 || x.more[shapeEdge(r.objShape(o2).keys[3]).word()] != r.objShape(o2) || x.more[shapeEdge(r.objShape(o3).keys[3]).word()] != r.objShape(o3) {
		t.Errorf("x's other transitions: %d, want o2's and o3's", len(x.more))
	}
	// x's array has room for a fourth key: its first child's is in it.
	if cap(x.keys) < 4 || &r.objShape(o1).parent.keys[0] != &x.keys[0] {
		t.Errorf("x's first child copied its keys; want them in x's array")
	}
	if &r.objShape(o2).keys[0] == &x.keys[0] || &r.objShape(o3).keys[0] == &x.keys[0] {
		t.Errorf("a later child of x extended x's array in place")
	}
}

// A prototype's own layout is unique and grew from no other, and its parent
// field holds the first root its objects start from (protoRoot): deleting
// the prototype's last key leaves a tombstone rather than going back to a
// parent, and its objects made after it still start from that root.
func TestShapeProtoRootInParent(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		var p = {m: 1, n: 2}
		var a = Object.create(p), b = Object.create(p)
		delete p.n
		var c = Object.create(p)
		c.x = 1;
		[Object.keys(p).join(""), String(p.n), c.m, Object.getPrototypeOf(c) === p].join(",")`))
	if err != nil {
		t.Fatal(err)
	}
	if s := r.strGo(v.String()); s != "m,undefined,1,true" {
		t.Errorf("got %s; want m,undefined,1,true", s)
	}
	p, c := globalObject(r, "p"), globalObject(r, "c")
	root := r.objShape(p).protoRoot()
	if !r.objShape(p).unique || root == nil || root.proto != p || root.unique {
		t.Fatalf("p's layout: unique %v, root %p; want unique, with a root of p's", r.objShape(p).unique, root)
	}
	if r.objShape(c).parent != root {
		t.Errorf("c, made on p after the delete, did not grow from p's root")
	}
}

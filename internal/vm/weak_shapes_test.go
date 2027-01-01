package vm

import "testing"

// A major collection at which no object of a constructor's is alive leaves
// its sites what they learned, and its objects' shapes: the shapes a cache
// names live as long as their prototype does. Those of a prototype that is
// gone go with it.
func TestCachedShapesOutliveObjects(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(`function V(a) { this.a = a; if (a < 0) return null; this.b = a * 2 }
		class B { constructor(x) { this.x = x } } class C extends B { constructor(y) { super(1); this.y = y } }
		function put(o, v) { o.p = v; o.q = v }
		var P = [{}, {}, {}];
		for (var i = 0; i < 20; i++) { new V(i); new C(i); put(Object.create(P[i % 3]), i) }
		function gone() { var p = {}; for (var i = 0; i < 9; i++) put(Object.create(p), i) }`)
	sites := func(name string) (n int) {
		cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure
		for i := range cl.ic {
			c := &cl.ic[i]
			if c.next != nil && c.next != setterNext {
				n++
			}
			if c.poly != nil {
				n += int(c.poly.n)
			}
		}
		return n
	}
	v, put := sites("V"), sites("put")
	if v == 0 || put < 6 {
		t.Fatalf("V's sites hold %d entries, put's %d: the test tests nothing", v, put)
	}
	r.heap.CollectMajor()
	r.heap.CollectMajor()
	if n := sites("V"); n != v {
		t.Errorf("two collections left V's sites %d entries of %d", n, v)
	}
	if n := sites("put"); n != put {
		t.Errorf("two collections left put's sites %d entries of %d", n, put)
	}
	made := r.shapes.nums
	run(`for (var i = 0; i < 20; i++) { new V(i); new C(i); put(Object.create(P[i % 3]), i) }`)
	if n := r.shapes.nums - made; n != 0 {
		countErrorf(t, "constructions after the collections made %d shapes, want none", n)
	}
	run(`P.length = 0; gone()`)
	r.heap.CollectMajor()
	if n := sites("put"); n != 0 {
		t.Errorf("the sites hold %d entries of prototypes that are gone", n)
	}
	if n := len(r.cachedShapes); n != 0 {
		t.Errorf("%d shapes are listed between collections", n)
	}
}

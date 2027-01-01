package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// shapeOfNew is the layout of the object src, compiled for this run alone,
// evaluates to.
func shapeOfNew(t *testing.T, r *Runtime, src string) *shape {
	t.Helper()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	return r.objShape(v.Object())
}

// Register code's literals made at once (new_object_lit) take the realm's
// root for their keys: one layout for the same keys in
// any function, a closure made anew or two of one function's sites, and
// one of their own for other keys.
func TestRegLiteralKeysShareALayout(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		r := newTestRuntime(t, nativeConfig(native))
		first, err := r.Run(compileForTest(t, `(function () { return {a: 1, b: 2} })()`))
		if err != nil {
			t.Fatal(err)
		}
		sc := r.heap.OpenHandleScope()
		r.heap.PinValue(first.HeapValue())
		want := r.objShape(first.Object())
		if want == nil || want.unique || want.loose || want.n != 2 {
			r.heap.CloseHandleScope(sc)
			t.Fatalf("native %v: no shared layout: %+v", native, want)
		}
		for _, src := range []string{
			`(function (x) { return {a: x, b: "y"} })(3)`,
			`(function () { var f = function (i) { return {"a": i, 'b': i} }; f(1); return f(2) })()`,
			`(function () { let o; for (let i = 0; i < 50; i++) o = i & 1 ? {a: i, b: i} : {a: 0, b: 0}; return o })()`,
			`(function () { return {a: [1, 2], b: {c: 1}} })()`,
		} {
			if got := shapeOfNew(t, r, src); got != want {
				t.Errorf("native %v: %s: a layout of its own", native, src)
			}
		}
		for _, src := range []string{
			`(function () { return {b: 1, a: 2} })()`,
			`(function () { return {a: 1, b: 2, c: 3} })()`,
		} {
			if got := shapeOfNew(t, r, src); got == want {
				t.Errorf("native %v: %s: the layout of {a, b}", native, src)
			}
		}
		r.heap.CloseHandleScope(sc)
		r.Close()
	}
}

// Each realm has its own, of its own Object.prototype.
func TestLiteralKeysByRealm(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	fn := compileForTest(t, `({a: 1, b: 2})`)
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	run := func(re *Realm) *shape {
		t.Helper()
		v, err := r.RunIn(re, fn)
		if err != nil {
			t.Fatal(err)
		}
		r.heap.PinValue(v.HeapValue())
		return r.objShape(v.Object())
	}
	a, b := keepRealm(t, r), keepRealm(t, r)
	ra, rb := r.NewRealmRoot(a), r.NewRealmRoot(b)
	defer r.ReleaseHostRoot(ra)
	defer r.ReleaseHostRoot(rb)
	x, y := run(a), run(b)
	if x == y || x.proto != a.proto.object || y.proto != b.proto.object {
		t.Fatalf("realms' layouts %p, %p of prototypes %#x, %#x", x, y, x.proto, y.proto)
	}
	if run(a) != x {
		t.Error("a realm's second run had another layout")
	}
}

// New code makes no shape for a literal whose keys the realm has met, and
// nothing a run keeps of it holds the code.
//
// A literal's root is the realm's, held weakly (literalRoots): the old f's
// code holds the roots of {d, e} and {f} until a run assigns f anew, and the
// site takes its root as the literal first runs, at f's call. A collection
// that ends between the two lets the roots go, and that run makes them, and
// the layouts from them, again: five shapes more, counted until a sweep
// counts the tree anew (sweepShapes). Under the suite's load one did land
// there, now and then.
func TestFreshCodeMakesNoLiteralShapes(t *testing.T) {
	// Serial: holds the collector (holdCollectorNow), and forces
	// collections (a script's collect()).
	defer holdCollectorNow(t)()
	src := func(i int, collect bool) string {
		c := ""
		if collect {
			c = "collect(); "
		}
		return fmt.Sprintf(`var o = {a: %d, b: {c: 1}}, f = function () { return {d: 1, e: [{f: 2}]} }; %sf().e[0].f + o.b.c`, i, c)
	}
	newRun := func() (*Runtime, func(int, bool)) {
		r := newTestRuntime(t, Config{})
		r.objSetOwnRaw(r.global, r.atoms.intern("collect"), Obj(r.newNativeFunc("collect", 0,
			func(*Runtime, Value, []Value) (Value, error) {
				runtime.GC()
				return Undefined, nil
			})), propDefault)
		return r, func(i int, collect bool) {
			t.Helper()
			if _, err := r.Run(compileForTest(t, src(i, collect))); err != nil {
				t.Fatal(err)
			}
			settleSites[struct{}](r)
		}
	}

	// No collection: the count is the first run's at every run.
	r, run := newRun()
	defer r.Close()
	run(0, false)
	count := r.shapes.count
	for i := 1; i <= 500; i++ {
		run(i, false)
		if r.shapes.count != count {
			countFatalf(t, "run %d: the tree counts %d shapes, %d after the first", i, r.shapes.count, count)
		}
	}
	sweepShapes[struct{}](r.shapes)
	live := r.shapes.count

	// A collection inside every seventh run, where it lets the roots go:
	// what the runs made again is no longer counted after a sweep, which
	// finds what the first run's runtime does.
	r2, run2 := newRun()
	defer r2.Close()
	run2(0, false)
	for i := 1; i <= 500; i++ {
		run2(i, i%7 == 0)
	}
	if r2.shapes.count == live {
		countFatalf(t, "collections inside the runs made no shape again: %d", r2.shapes.count)
	}
	sweepShapes[struct{}](r2.shapes)
	if r2.shapes.count != live {
		t.Fatalf("after a sweep the tree counts %d live shapes, a run without collections %d", r2.shapes.count, live)
	}
}

// Objects that grow teach the room of the literals of their keys, and of no
// others, however many they have.
func TestLiteralKeysRoom(t *testing.T) {
	// Serial: forces collections (runtime.GC), each a cycle over the
	// whole process's heap, which beside the parallel tests scans
	// theirs too and stalls them.
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		function grown() { var o = {a: 1, b: 2}; o.c = 3; o.d = 4; o.e = 5; o.f = 6; o.g = 7; return o }
		function same() { return {a: 1, b: 2} }
		function other() { return {x: 1, y: 2} }
		for (var i = 0; i < 300; i++) { grown(); same(); other() }
		[same(), other()]`))
	if err != nil {
		t.Fatal(err)
	}
	objs := r.objElems(v.Object())
	if c := r.objValc(objs[0].Object()); c != 7 {
		t.Errorf("a literal of the grown literal's keys has room for %d, want 7", c)
	}
	if c := r.objValc(objs[1].Object()); c != 2 {
		t.Errorf("a literal of other keys has room for %d, want 2", c)
	}
	v, err = r.Run(compileForTest(t, `
		function literalPair(first, second) { return {first: first, second: second} }
		var pair;
		for (var i = 0; i < 50; i++) pair = literalPair({tag: "first"}, {tag: "second"});
		pair`))
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	pair := v.Object()
	if r.objValn(pair) != 2 || r.objValc(pair) != 2 {
		t.Fatalf("pair has %d values in room for %d", r.objValn(pair), r.objValc(pair))
	}
	for i, want := range []string{"first", "second"} {
		if got := r.objValAt(pair, i); !got.IsObject() || r.strGo(r.objValAt(got.Object(), 0).String()) != want {
			t.Fatalf("pair value %d did not retain its object", i)
		}
	}
}

// Code that makes up its literals' keys, new for each run, leaves no root
// behind: the realm holds the root of each literal's keys weakly, for as
// long as code or an object has it, and drops the entries of those
// collected. It never starts again with new roots, so the root that code
// and objects kept is the one a literal of its keys takes after, with no
// second chain beside the first.
func TestLiteralKeysMadeUp(t *testing.T) {
	// Serial: forces collections (runtime.GC, liveShapes), each of every
	// running test's heap.
	//
	// No cycle but those: one that marks as a run begins has the engine's
	// collection put off to a run after (PollGoGC), and the table's next size
	// is by the roots found dead till then.
	holdCollector(t)
	r := newTestRuntime(t, Config{})
	r.armGoGCCanary() // it sees the cycles forced here, held or not
	defer r.Close()
	roots := func() *literalRoots { return r.objShape(r.proto.object).side.programs.roots }
	kept := shapeOfNew(t, r, `var kept = {first: 1}; kept`)
	first, base := roots(), liveShapes(r)
	const runs, each = 24000, 500
	var src strings.Builder
	most := 0
	for i := 0; i < runs; {
		src.Reset()
		src.WriteString("[")
		for range each {
			fmt.Fprintf(&src, "{key%d: 1, other%d: 2},", i, i)
			i++
		}
		src.WriteString("]")
		if _, err := r.Run(compileForTest(t, src.String())); err != nil {
			t.Fatal(err)
		}
		most = max(most, len(roots().byKeys))
		runtime.GC()
	}
	t.Logf("the realm's table had %d entries at most", most)
	if roots() != first {
		t.Fatal("the realm started again with new roots")
	}
	if most > 4*each {
		t.Errorf("the realm's table had %d entries, of literals of %d keys made up at a time", most, each)
	}
	if s := shapeOfNew(t, r, `({first: 2})`); s != kept {
		t.Errorf("a literal of the keys an object kept has a layout of its own: %p, want %p", s, kept)
	}
	n := liveShapes(r)
	t.Logf("%d shapes live, %d before", n, base)
	if n > base+64 {
		t.Errorf("the tree holds %d shapes, %d before", n, base)
	}
	if s := shapeOfNew(t, r, `({after: 1, all: 2})`); s == nil || s.unique || s.n != 2 {
		t.Errorf("a literal after them has no shared layout: %+v", s)
	}
}

// With no room in the tree a literal does as it did: its objects are in no
// layout of a root, and are right.
func TestLiteralKeysTreeFull(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	fillTreeForTest(t, r)
	v, err := r.Run(compileForTest(t, `var o = {new1: 1, new2: 2}; o.new1 + o.new2`))
	if err != nil {
		t.Fatal(err)
	}
	if v.Number() != 3 {
		t.Errorf("got %v, want 3", v)
	}
}

// The register compiler says the keys of a literal that has nothing else
// (RegCode.ObjKeysHash): alike for the same keys, in order, however
// written, and for no others.
func TestLiteralKeysTable(t *testing.T) {
	t.Parallel()
	keys := func(src string) uint64 {
		t.Helper()
		f := compileForTest(t, src)
		rc := f.RegCode()
		// The last literal made, the outermost.
		for pc := len(rc.Code) - 1; pc >= 0; pc-- {
			if w := rc.Code[pc]; w.Op() == bytecode.RNewObject || w.Op() == bytecode.RNewObjectLit {
				return keysOf[struct{}](rc, pc)
			}
		}
		t.Fatalf("%s: no literal", src)
		return 0
	}
	// A literal with a method, an accessor, a key twice or an index is made
	// a property at a time (new_object), the method given its home object:
	// new_object_lit is of values alone. It says its names all the same,
	// each once, in the order its objects are given them, and no index.
	says := []string{`({x: 1, y: {z: 2}})`, `({"n-1": 2, n: 4})`, `({"x": 3, y: 4})`, `({y: 1, x: 2})`,
		`({ab: 1, c: 2})`, `({a: 1, bc: 2})`, `({z: 2})`,
		`({x: 1, y() {}})`, `({get x() { return 1 }, y: 2})`, `({x: 1, y: 2, x: 3})`, `({q: 1, q: 2})`, `({q: 3})`,
		`({1: 2, n: 3})`, `({"7": 2, n: 3, 8: 4})`, `({n: 5})`}
	none := []string{`var a = {}; ({...a})`, `var k = "k"; ({[k]: 1})`, `({__proto__: null})`,
		`var a = {}; ({r: 1, ...a})`, `({1.5: 2, n: 3})`}
	got := map[string]uint64{}
	for _, src := range says {
		if got[src] = keys(src); got[src] == 0 {
			t.Errorf("%s says no keys", src)
		}
	}
	for _, src := range none {
		if keys(src) != 0 {
			t.Errorf("%s says its keys", src)
		}
	}
	// {} says it has none, and takes the realm's root for none.
	if keys(`({})`) != noKeysHash {
		t.Error("({}) says no keys")
	}
	if got[says[0]] != got[says[2]] {
		t.Error("{x, y} and {\"x\", y} are told apart")
	}
	for _, i := range []int{7, 8, 9} {
		if got[says[i]] != got[says[0]] {
			t.Errorf("%s and %s are told apart", says[i], says[0])
		}
	}
	if got[says[10]] != got[says[11]] {
		t.Error("{q, q} and {q} are told apart")
	}
	// An index is no name of a layout (ordelems.go), a number's or a
	// string's.
	if got[says[12]] != got[says[14]] || got[says[13]] != got[says[14]] {
		t.Error("a literal of names and indices told apart from one of its names")
	}
	if got[says[0]] == got[says[3]] || got[says[4]] == got[says[5]] || got[says[0]] == got[says[6]] {
		t.Errorf("different keys told alike: %x", got)
	}
}

// The same keys are told alike from one function to another, and from one
// compile to another, runtimes sharing what is compiled: nothing seeds it.
func TestLiteralKeysAcrossCompiles(t *testing.T) {
	t.Parallel()
	a := compileForTest(t, `({one: 1, two: 2})`).RegCode()
	b := compileForTest(t, `function f() { return [{"one": {}, "two": 1}] }`).Constants[0].Fn.RegCode()
	if a.ObjKeysHash[0] != b.ObjKeysHash[0] {
		t.Errorf("hashes %x and %x", a.ObjKeysHash[0], b.ObjKeysHash[0])
	}
}

func testLiteralKeysCollision(t *testing.T, r *Runtime) {
	const collide = 0x1234
	// Register code's literals' keys' hashes (RegCode's ObjKeysHash),
	// which a runtime running it starts them from (regLiteralKeyedRoot),
	// made to collide.
	regKeys := func(fn *bytecode.Function) {

		if rc := fn.RegCode(); rc != nil {
			for i, h := range rc.ObjKeysHash {
				if h != 0 {
					rc.ObjKeysHash[i] = collide
				}
			}
		}
	}
	force := func(fn *bytecode.Function) *bytecode.Function {
		regKeys(fn)
		for i := range fn.Pool() {
			if c := &fn.Pool()[i]; c.Fn != nil {
				regKeys(c.Fn)
			}
		}
		return fn
	}
	run := func(src string) string {
		t.Helper()
		v, err := r.Run(force(compileForTest(t, src)))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	src := `
		function a(i) { return {p: i, q: 2} }
		function b(i) { return {q: i, p: 2, r: 3} }
		function c(i) { return {s: i} }
		var top1 = {p: 1, q: 2}, top2 = {q: 1, p: 2, r: 3}, top3 = {z: 1, y: 2}, out = []
		for (var i = 0; i < 300; i++) {
			var x = a(i), y = b(i), z = c(i)
			x.later = 1
			if (x.p !== i || x.q !== 2 || y.q !== i || y.p !== 2 || y.r !== 3 || z.s !== i) throw new Error("read " + i)
		}
		JSON.stringify([top1, top2, top3, a(1), b(2), c(3), Object.keys(x), Object.keys(y), Object.keys(z)])`
	want := `[{"p":1,"q":2},{"q":1,"p":2,"r":3},{"z":1,"y":2},{"p":1,"q":2},{"q":2,"p":2,"r":3},{"s":3},["p","q","later"],["q","p","r"],["s"]]`
	for range 3 {
		if got := run(src); got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}
	x, y := globalObject(r, "top1"), globalObject(r, "top2")
	if r.objShape(x).root() != r.objShape(y).root() {
		t.Error("two lists of one hash have two roots")
	}
	if r.objShape(x) == r.objShape(y) {
		t.Error("two lists of keys have one layout")
	}
}

// A literal of literalMapCacheSize keys or more has one layout of its site's
// own, which every object the site makes shares -- or, past what
// new_object_lit takes, each object one of its own: the tree grows by one
// shape for it at most, not one a key, and the objects answer, list, grow,
// lose and freeze their keys as any other's.
func TestLiteralOfManyKeysHasOneLayout(t *testing.T) {
	t.Parallel()
	for _, n := range []int{literalMapCacheSize - 1, literalMapCacheSize, 300} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{})
			defer r.Close()
			var b strings.Builder
			b.WriteString("function make(v) { return {")
			for i := range n {
				fmt.Fprintf(&b, "k%d: v + %d, ", i, i)
			}
			b.WriteString("} }\n\"\"")
			run := func(src string) string {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return r.strGo(v.String())
			}
			run(b.String())
			before := r.shapes.count
			got := run(`var a = make(0), b = make(100), c = make(7)
				var keys = Object.keys(b)
				String([keys.length, keys[0], keys[keys.length - 1], b.k5, a["k" + (keys.length - 1)], JSON.stringify(c).length > 0])`)
			if want := fmt.Sprintf("%d,k0,k%d,105,%d,true", n, n-1, n-1); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
			a, bo := globalObject(r, "a"), globalObject(r, "b")
			switch {
			case n > 255:
				// Past what new_object_lit takes: each object a layout
				// of its own (literalOwnTable).
				if r.objShape(a) == r.objShape(bo) || !r.objShape(a).unique {
					t.Fatalf("two objects of the site: layouts %p and %p, unique %v; want one each of its own", r.objShape(a), r.objShape(bo), r.objShape(a).unique)
				}
			case r.objShape(a) != r.objShape(bo) || r.objShape(a).unique:
				t.Fatalf("two objects of the site: layouts %p and %p, unique %v; want one shared", r.objShape(a), r.objShape(bo), r.objShape(a).unique)
			}
			grew := r.shapes.count - before
			if n >= literalMapCacheSize && grew > 2 || n < literalMapCacheSize && grew < n {
				t.Errorf("the tree grew by %d shapes for %d keys", grew, n)
			}
			// Grown, shrunk, reconfigured and frozen, each object alone.
			got = run(`b.extra = 1; delete c.k3; Object.defineProperty(a, "k2", {enumerable: false}); Object.freeze(c)
				var d = make(1)
				String([b.extra, Object.keys(b).length, "k3" in c, Object.keys(c).length, Object.keys(a).length, a.k2,
					Object.isFrozen(c), Object.isFrozen(d), d.k3, Object.keys(d).length])`)
			want := fmt.Sprintf("1,%d,false,%d,%d,2,true,false,4,%d", n+1, n-1, n-1, n)
			if got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		})
	}
}

// A literal's site that has made its objects is no new site after a sweep
// of the tree, which makes every transition weak and clears its root's
// first (shape.untaken): each object an interpreted site made after a sweep
// had asked the realm again for the root it had. A site that has made none
// is new, and takes the realm's root as it first runs.
func TestLiteralSiteKeyedAfterSweep(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `function mk(x) { return {a: x, b: 2} }
		function later(x) { return {c: x, d: 2} }
		var kept = mk(1)`)); err != nil {
		t.Fatal(err)
	}
	site := func(name string) *propCache {
		t.Helper()
		cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure
		rc := cl.fn.RegCompiled()
		for pc, w := range rc.Code {
			if w.Op() == bytecode.RNewObjectLit {
				if pc < len(rc.Aux) && int(w.C()) < len(cl.ic) {
					return &cl.ic[w.C()]
				}
			}
		}
		t.Fatalf("%s: no literal", name)
		return nil
	}
	ic := site("mk")
	root := ic.shape
	if root == nil || root == noShape || root.untaken() {
		t.Fatalf("mk's site has not made its object along a root: %+v", root)
	}
	sweepShapes[struct{}](r.shapes)
	if root.next != nil {
		t.Fatalf("the sweep left the root's first transition strong")
	}
	if root.untaken() {
		t.Error("after a sweep, the root of a site that made objects is untaken")
	}
	if _, err := r.Run(compileForTest(t, `mk(2).a + later(3).c`)); err != nil {
		t.Fatal(err)
	}
	if ic.shape != root {
		t.Errorf("mk's site has another root after the sweep")
	}
	if s := site("later").shape; s == nil || s == noShape || s.untaken() {
		t.Errorf("a site first run after the sweep has not made its object along a root: %+v", s)
	}
}

// A literal of names alone that new_object makes -- with a method, an
// accessor, a key twice -- starts from the realm's root for its keys, as a
// literal made at once does (keyObjectSite): its objects share their layout
// with those of the same keys in other functions, in closures made anew and
// in code run anew, and with a literal of those keys made at once. Each had
// grown from a root of its site's own, each closure's. One with a spread or
// a computed key says no keys, and has its own.
func TestObjectLiteralOfNamesSharesRoot(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `function f1() { return {a: 1, m() { return 1 }} }
		function f2() { return {a: 2, m() { return 2 }} }
		function mk() { return function () { return {a: 3, m() { return 3 }} } }
		function twice() { return {a: 4, m: 5, a: 6} }
		function plain() { return {a: 7, m: 8} }
		function getter() { return {get a() { return 9 }, m: 10} }
		function spread(o) { return {...o, a: 11, m: 12} }
		var got = [f1(), f2(), mk()(), mk()(), twice(), plain()]`)); err != nil {
		t.Fatal(err)
	}
	got, err := r.Run(compileForTest(t, `got`))
	if err != nil {
		t.Fatal(err)
	}
	objs := r.objElems(got.Object())
	want := r.objShape(objs[0].Object())
	if want == nil || want.unique || want.n != 2 {
		t.Fatalf("{a, m()}: no shared layout of two keys: %+v", want)
	}
	for i, v := range objs {
		if s := r.objShape(v.Object()); s != want {
			t.Errorf("object %d has another layout", i)
		}
	}
	for _, src := range []string{`({a: 13, m() {}})`, `(function () { return {a: 14, m() {}} })()`} {
		if s := shapeOfNew(t, r, src); s != want {
			t.Errorf("%s, code run anew: another layout", src)
		}
	}
	if s := shapeOfNew(t, r, `getter()`); s == nil || s.unique || s.root() != want.root() {
		t.Errorf("an accessor's literal of the same names grew from another root")
	}
	if s := shapeOfNew(t, r, `spread({})`); s == nil || s.root() == want.root() {
		t.Errorf("a literal with a spread took the root of the keys after it")
	}
	v, err := r.Run(compileForTest(t, `[f1().m(), got[2].m(), twice().a, getter().a, plain().m].join()`))
	if err != nil {
		t.Fatal(err)
	}
	if s := r.strGo(v.String()); s != "1,3,6,9,8" {
		t.Errorf("got %s, want 1,3,6,9,8", s)
	}
}

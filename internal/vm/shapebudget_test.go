package vm

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// liveShapes is how many shared layouts of r's something keeps: what the count
// says once two collections have taken what nothing does.
func liveShapes(r *Runtime) int {
	// The runtime's caches of megamorphic sites hold a bounded number of
	// shapes, as many as their entries, which hashes of their addresses
	// pick: made again when next needed.
	r.turnCachesAway()
	for range 2 {
		r.heap.CollectMajor()
		runtime.GC()
	}
	return r.shapes.count
}

// crowdLayouts has each of r's shared layouts lead to as many remembered ones
// as it may (maxShapeFanout), so that an object given a key none of them has
// led to has a layout of its own from then on. They are said to lead to twice as
// many, so that it stays so as those there are die.
func crowdLayouts(r *Runtime) {
	for _, s := range r.shapeTable {
		if s != nil && s.tree == r.shapes && !s.unique {
			s.keptOut = 2 * maxShapeFanout
		}
	}
}

// sweepSlack is how many shapes more than its first a tree may hold after
// a major collection as a program runs on: what the run under way holds.
const sweepSlack = 8

// Objects made on prototypes made and dropped, or alternating between
// prototypes, leave the tree no bigger than they found it: a prototype's
// shapes are out of the count as it is collected, the first
// ordinary object made on a prototype joins no tree, and a constructor
// meeting a prototype it has met before grows its objects from the root it
// did then.
// With the prototype in the layout, every prototype had roots of its own,
// which counted against the tree for good, and a constructor alternating
// between two made a new root each time: each pattern below made two or
// three shapes an iteration.
func TestShapeBudgetChurn(t *testing.T) {
	// Serial: forces collections (liveShapes), each of every running
	// test's heap: beside the parallel tests it took ten to twenty times
	// as long, and slowed the rest.
	setup := `
		function F() { this.a = 1; this.b = 2 }
		function G() {} function H() {}
		G.prototype = Object.create(F.prototype); H.prototype = Object.create(F.prototype)
		function R() { this.r = 1 }
		var P1 = {m: 1}, P2 = {m: 2}
		function A(v) { this.x = v; this.y = v + 1 }
		function B() {}
		B.prototype = Object.create(A.prototype)
		class Base { constructor() { this.b = 1 } }
		class Sub1 extends Base { constructor() { super(); this.s = 1 } }
		class Sub2 extends Base { constructor() { super(); this.s = 2 } }
		function frame(parent, i) { var s = Object.create(parent); s.i = i; s.v = i; return s }
		var scope = {g: 1}
		var last
	`
	// want is the shapes the tree holds after the pattern's 20,000
	// iterations, and after 20,000 more, those that live counted exactly
	// (liveShapes): its own few, the realm's, those of what the setup made
	// and the last iteration's objects, and those of the objects whose
	// prototype is in their table, the first made on each
	// prototype (polyproto.go) -- which, past the first, are all a class
	// made by a factory makes. The roots of literals among them are those an
	// object or code still has -- not those of P1, P2 and scope once each is
	// a prototype, its layout then its own -- with the shapes grown from
	// those; a {} given a prototype grows none from the root for {},
	// taking the tree's layouts of objects whose prototype is in their
	// table (polySetProto). Nor any of an earlier iteration's: a site's
	// cache names the layouts it met and keeps none of them.
	patterns := []struct {
		name, body string
		want       int
	}{
		{"Object.create", `var p = Object.create({x: i}); p.y = 1`, 18},
		{"Object.create twice", `var q = {x: i}, p = Object.create(q), p2 = Object.create(q); p.y = 1; p2.y = 2`, 18},
		{"__proto__ literal", `var o = {__proto__: {z: i}, w: 1}`, 19},
		{"setPrototypeOf", `var o = Object.setPrototypeOf({}, {k: i}); o.v = 1`, 19},
		{"scope chain", `var a = frame(scope, i); var b = frame(a, i)`, 17},
		{"Reflect.construct alternating", `var o = Reflect.construct(F, [], i & 1 ? G : H)`, 22},
		{"prototype reassigned", `R.prototype = i & 1 ? P1 : P2; var o = new R()`, 19},
		{"Babel _createSuper", `var o = i & 1 ? Reflect.construct(A, [i], B) : new A(i)`, 23},
		{"subclasses alternating", `var o = i & 1 ? new Sub1() : new Sub2()`, 21},
		{"class factory", `var K = class { constructor() { this.q = i; this.t = 1 } }; var o = new K()`, 16},
		{"subclass churn", `var D = class extends Base { constructor() { super(); this.d = i } }; var o = new D()`, 16},
	}
	for _, p := range patterns {
		if jitBuilt {
			// The layout of the realm's script-level lexical bindings,
			// its own, which their cells are on (globalCells).
			p.want++
		}
		t.Run(p.name, func(t *testing.T) {
			// Serial: forces collections (runtime.GC), each a cycle over the
			// whole process's heap, which beside the parallel tests scans
			// theirs too and stalls them.
			r := newTestRuntime(t, Config{})
			defer r.Close()
			src := setup + `function loop(n) { for (var i = 0; i < n; i++) { ` + p.body + ` } }`
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			for run := 1; run <= 2; run++ {
				if _, err := r.Run(compileForTest(t, `loop(20000)`)); err != nil {
					t.Fatal(err)
				}
				if got := liveShapes(r); got != p.want {
					t.Errorf("after %d iterations the tree holds %d shapes, want %d", run*20000, got, p.want)
				}
			}
		})
	}
}

// After the budget was spent on the shapes of prototypes since collected,
// a constructor and an object literal met for the first time still share
// layouts in the tree, and a read of their objects stays monomorphic.
func TestShapeBudgetAfterChurn(t *testing.T) {
	// Serial: forces collections (liveShapes), each of every running
	// test's heap: beside the parallel tests it took ten to twenty times
	// as long, and slowed the rest.
	r := newTestRuntime(t, Config{})
	defer r.Close()
	// Three shapes an iteration: more than the tree holds.
	if _, err := r.Run(compileForTest(t, `
		for (var i = 0; i < 65536; i++) { var q = {x: i}, p = Object.create(q), p2 = Object.create(q); p.y = 1; p.z = 2 }`)); err != nil {
		t.Fatal(err)
	}
	// Its own few.
	if got := liveShapes(r); got > sweepSlack {
		t.Fatalf("after the churn the tree holds %d shapes, want %d at most", got, sweepSlack)
	}
	v, err := r.Run(compileForTest(t, `
		function Q(a) { this.a = a; this.b = a + 1 }
		function make(a) { return new Q(a) }
		function lit(a) { return {u: a, v: 2} }
		// The first object made on a prototype keeps it in its table
		// (polyproto.go): the ones compared are made after it.
		make(0)
		var q1 = make(1), q2 = make(2), l1 = lit(1), l2 = lit(2)
		function A(v) { this.x = v; this.y = v + 1 }
		function B() {}
		B.prototype = Object.create(A.prototype)
		for (var i = 0; i < 2000; i++) { var o = i & 1 ? Reflect.construct(A, [i], B) : new A(i); if (i == 3) var b1 = o; if (i == 1999) var b2 = o }
		String(q1.a + q2.b + l1.u + l2.v + b1.x + b2.y)`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "2010" {
		t.Fatalf("got %s, want 2010", got)
	}
	for _, pair := range [][2]string{{"q1", "q2"}, {"l1", "l2"}, {"b1", "b2"}} {
		a, b := globalObject(r, pair[0]), globalObject(r, pair[1])
		if r.objShape(a) != r.objShape(b) || r.objShape(a).unique || r.objShape(a).loose {
			t.Errorf("%s and %s: shapes %p and %p, unique %v; want one shared layout", pair[0], pair[1], r.objShape(a), r.objShape(b), r.objShape(a).unique)
		}
	}
}

// The first ordinary object made on a prototype keeps it in its table, of
// a layout in the tree the runtime keeps for such objects, which a cache
// may remember, whatever their prototypes (polyproto.go); the objects
// after it start from the root the prototype's layout keeps, and so does
// the first once a cache finds a property past it. Objects of other classes
// start from the prototype's root from the first.
func TestShapeFirstObjectOfPrototype(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		var p = {m: 1}, p2 = {m: 2}
		var a = Object.create(p), b = Object.create(p), a2 = Object.create(p2)
		var ap = []
		var arr1 = Object.setPrototypeOf([], ap), arr2 = Object.setPrototypeOf([], ap)`)); err != nil {
		t.Fatal(err)
	}
	a, b, a2 := globalObject(r, "a"), globalObject(r, "b"), globalObject(r, "a2")
	if r.objFlags(a)&objPolyProto == 0 || r.objShape(a).unique || r.objShape(a).loose || r.objShape(a) != r.objShape(a2) || r.objProto(a) != globalObject(r, "p") || r.objProto(a2) != globalObject(r, "p2") {
		t.Errorf("first objects of p and p2: poly %v, unique %v, loose %v, shapes %p and %p; want one layout of their prototypes' tables",
			r.objFlags(a)&objPolyProto != 0, r.objShape(a).unique, r.objShape(a).loose, r.objShape(a), r.objShape(a2))
	}
	if r.objFlags(b)&objPolyProto != 0 || r.objShape(b).unique || r.objShape(b).loose || r.objShape(b).tree != r.shapes || r.objProto(b) != globalObject(r, "p") {
		t.Errorf("second object: unique %v, loose %v, tree %p; want the prototype's root", r.objShape(b).unique, r.objShape(b).loose, r.objShape(b).tree)
	}
	if arr1, arr2 := globalObject(r, "arr1"), globalObject(r, "arr2"); r.objShape(arr1) != r.objShape(arr2) || r.objShape(arr1).loose {
		t.Errorf("arrays on a fresh prototype: shapes %p and %p, loose %v; want one root", r.objShape(arr1), r.objShape(arr2), r.objShape(arr1).loose)
	}
	v, err := r.Run(compileForTest(t, `
		function set(o, v) { o.x = v; o.y = v }
		set(a, 1); set(b, 2); set(a2, 3)
		var keys = Object.keys(a).join() + ";" + Reflect.ownKeys(a2).join() + ";" + JSON.stringify(a)
		Object.setPrototypeOf(a2, p)
		keys + ";" + a.m + a2.m + (Object.getPrototypeOf(a2) === p)`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), `x,y;x,y;{"x":1,"y":1};11true`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if r.objFlags(a)&objPolyProto == 0 || r.objShape(a).unique || r.objShape(a) != r.objShape(a2) || r.objShape(a).n != 3 {
		t.Errorf("first objects given x and y: poly %v, unique %v, %d keys; want one layout, of the slot and two keys", r.objFlags(a)&objPolyProto != 0, r.objShape(a).unique, r.objShape(a).n)
	}
	if r.objShape(b).unique || r.objShape(b).loose || r.objShape(b).parent == nil {
		t.Errorf("second object given x and y: unique %v, loose %v; want a layout in the tree", r.objShape(b).unique, r.objShape(b).loose)
	}
	if _, err := r.Run(compileForTest(t, `var c = Object.create(a2); function rd(o) { return o.m } rd(c) + rd(c)`)); err != nil {
		t.Fatal(err)
	}
	// c is the first made on a2, and a read of it finds nothing past it;
	// a2 becomes a prototype of its own layout once one made after c is
	// read through a cache.
	if _, err := r.Run(compileForTest(t, `var d = Object.create(a2); rd(d) + rd(d)`)); err != nil {
		t.Fatal(err)
	}
	if r.objFlags(a2)&objPolyProto != 0 || !r.objShape(a2).unique || r.objShape(a2).proto != globalObject(r, "p") || !r.objVals(a2)[0].IsUndefined() {
		t.Errorf("a2 as a prototype: poly %v, unique %v; want a layout of its own of prototype p, its slot cleared", r.objFlags(a2)&objPolyProto != 0, r.objShape(a2).unique)
	}
}

// A singleton made on a prototype of its own -- by Object.create, a
// literal's __proto__, setPrototypeOf -- is read through a cache that
// remembers its layout, as any object's: the first object made on a
// prototype had had a loose layout, which no cache remembers, and each read
// of it was a lookup in its table.
func TestShapeSingletonOnOwnPrototype(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		var c = Object.create({k: 1}); c.a = 1; c.b = 2
		var l = {__proto__: {k: 2}, a: 1, b: 2}
		var s = Object.setPrototypeOf({a: 1, b: 2}, {k: 3})
		function readC(o) { return o.a + o.b + o.k }
		function readL(o) { return o.a + o.b + o.k }
		function readS(o) { return o.a + o.b + o.k }
		var sum = 0
		for (var i = 0; i < 100; i++) sum += readC(c) + readL(l) + readS(s)
		String(sum)`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "1500" {
		t.Fatalf("sum %s, want 1500", got)
	}
	for _, n := range []string{"c", "l", "s"} {
		o := globalObject(r, n)
		if r.objShape(o).loose || !r.objShape(o).seen() {
			t.Errorf("%s: loose %v, seen %v; want a layout a cache remembers", n, r.objShape(o).loose, r.objShape(o).seen())
		}
	}
}

// Classes made to extend one base, as a mixin or a factory makes one for
// each call, share a layout of the base's after the first, whose own it is:
// each had had a layout of its own made as it was given its prototype.
// Static inheritance reads through it as through any.
func TestShapeSubclassesShareLayout(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		class Base { static make() { return new this() } static get kind() { return "base" } }
		Base.tag = 7
		var B = Base, made = []
		for (var i = 0; i < 4; i++) made.push(class extends Base { static extra() { return i } })
		var d1 = made[1], d3 = made[3]
		var first = made[0]
		var sum = 0
		for (var i = 0; i < 4; i++) sum += made[i].tag + (made[i].make() instanceof made[i] ? 1 : 0) + made[i].extra()
		Base.tag = 1
		;[sum, d3.tag, d3.kind, Object.getPrototypeOf(d3) === Base, d1.hasOwnProperty("tag")].join()`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "38,1,base,true,false"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	d1, d3, first := globalObject(r, "d1"), globalObject(r, "d3"), globalObject(r, "first")
	if r.objShape(d1) != r.objShape(d3) || r.objShape(d1).unique || r.objShape(d1).loose || r.objProto(d1) != globalObject(r, "B") {
		t.Errorf("second and fourth subclass: shapes %p and %p, unique %v; want one layout of Base's", r.objShape(d1), r.objShape(d3), r.objShape(d1).unique)
	}
	if !r.objShape(first).unique || r.objProto(first) != globalObject(r, "B") {
		t.Errorf("first subclass: unique %v; want a layout of its own", r.objShape(first).unique)
	}
}

// shapeProgramsSrc is the k-th of a sequence of short programs, each giving
// 4,000 objects of a constructor that lives as long as the runtime, Node,
// keys of its own -- a key of the program's, then three of forty each, some
// 5,600 layouts grown from the root its prototype keeps, none with more
// transitions out of it than a layout keeps (maxShapeFanout) -- and dropping
// them, as a sequence of tools does, each with the layouts of its own data:
// and two objects it keeps, built alike, and a read of both.
func shapeProgramsSrc(k int) string {
	return fmt.Sprintf(`(function () {
		var made = 0
		for (var i = 0; i < 4000; i++) {
			var o = new Node(); o.k%d = 1; o["a" + i %% 40] = 1; o["b" + (i / 40 | 0) %% 40] = 1; o["c" + i %% 37] = 1
			made += o.k%d
		}
		return made
	})()
	var last1 = new Node(); last1.p%d = 1; last1.q = 2
	var last2 = new Node(); last2.p%d = 3; last2.q = 4
	function readQ(o) { return o.q }
	readQ(last1) + readQ(last2)`, k, k, k, k)
}

// A runtime running one short program after another, each with layouts of
// its own that it drops, does not keep the layouts of objects long gone,
// grown from the realm's root for {}, which lives as long as the realm: the
// collections the heap asks for by itself take them, and the last program's
// objects share theirs.
func TestShapesReclaimed(t *testing.T) {
	// Serial: forces collections (runtime.GC), each a cycle over the
	// whole process's heap, which beside the parallel tests scans
	// theirs too and stalls them.
	for _, native := range nativeModes {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			// Serial: forces collections (runtime.GC), each a cycle over the
			// whole process's heap, which beside the parallel tests scans
			// theirs too and stalls them.
			r := newTestRuntime(t, nativeConfig(native))
			defer r.Close()
			if _, err := r.Run(compileForTest(t, `function Node() { this.type = 0 }`)); err != nil {
				t.Fatal(err)
			}
			const programs = 40
			for k := range programs {
				v, err := r.Run(compileForTest(t, shapeProgramsSrc(k)))
				if err != nil {
					t.Fatal(err)
				}
				if v.Number() != 6 {
					t.Fatalf("program %d: got %v, want 6", k, v)
				}
				runtime.GC()
			}
			st := r.ShapeStats()
			t.Logf("%v", st)
			if st.Made < programs*5000 || st.High > st.Made/2 {
				t.Fatalf("%d programs made %d layouts, of which there were %d at once", programs, st.Made, st.High)
			}
			a, b := globalObject(r, "last1"), globalObject(r, "last2")
			if r.objShape(a) != r.objShape(b) || r.objShape(a).unique {
				t.Errorf("the last program's objects: layouts %p and %p, unique %v; want one shared", r.objShape(a), r.objShape(b), r.objShape(a).unique)
			}
			if n := liveShapes(r); n > 1024 {
				t.Errorf("the tree holds %d shapes after the programs", n)
			}
		})
	}
}

// A layout that lives keeps its identity through collections: an object kept
// across them keeps its layout, and objects built alike after them take it. A
// layout that has led to one extends a copy of its keys for another
// transition, not the array the first reads.
func TestShapeCollectionKeepsIdentity(t *testing.T) {
	// Serial: forces collections (runtime.GC), each a cycle over the
	// whole process's heap, which beside the parallel tests scans
	// theirs too and stalls them.
	for _, native := range nativeModes {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			// Serial: forces collections (runtime.GC), each a cycle over the
			// whole process's heap, which beside the parallel tests scans
			// theirs too and stalls them.
			r := newTestRuntime(t, nativeConfig(native))
			defer r.Close()
			run := func(src string) string {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return r.strGo(v.String())
			}
			run(`var kept = {}; kept.ka = 1; kept.kb = 2; function read(o) { return o.kb }; read(kept) + ""`)
			s := r.objShape(globalObject(r, "kept"))
			for range 2 {
				runtime.GC()
				r.heap.CollectMajor()
			}
			got := run(`var other = {}; other.ka = 5; other.kc = 6;
				var again = {}; again.ka = 7; again.kb = 8;
				[Object.keys(kept), kept.kb, Object.keys(other), other.kc, read(kept), read(again)].join(";")`)
			if want := "ka,kb;2;ka,kc;6;2;8"; got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
			if k := r.objShape(globalObject(r, "kept")); k != s {
				t.Errorf("kept's layout changed")
			}
			if a := r.objShape(globalObject(r, "again")); a != s {
				t.Errorf("an object built as kept was after the collections has another layout: unique %v", a.unique)
			}
			if o := r.objShape(globalObject(r, "other")); o.unique || o.parent != s.parent || &o.keys[0] == &s.keys[0] {
				t.Errorf("other's layout: unique %v, parent kept's %v, keys kept's array %v", o.unique, o.parent == s.parent, &o.keys[0] == &s.keys[0])
			}
		})
	}
}

// Programs that keep few layouts do not come to hold many, though each makes
// a great many more: prototypes made and dropped and a constructor alternating
// between them, as Babel's _createSuper and a class factory do; a script's
// literals on every run, as a Program and as fresh code an eval compiles; and
// many programs in one process, each with layouts of its own that it drops. No
// collection is asked for but by the heap itself, by what it holds.
func TestShapeTreeHeldToWhatLives(t *testing.T) {
	// Serial: forces collections (runtime.GC) between the programs, each
	// a cycle over the process's heap.
	run := func(t *testing.T, r *Runtime, src string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	// check fails where the runtime held more than most layouts at once, or
	// keeps more than live after them.
	check := func(t *testing.T, r *Runtime, most, live int) {
		t.Helper()
		st := r.ShapeStats()
		n := liveShapes(r)
		t.Logf("%d live; %v", n, st)
		if st.High > most || n > live {
			t.Errorf("%d layouts held at once and %d live at the end, of %d made; want %d and %d at most", st.High, n, st.Made, most, live)
		}
	}
	t.Run("prototypes", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()
		run(t, r, `
			function _createSuper(Derived) {
				return function () { return Reflect.construct(Object.getPrototypeOf(Derived), arguments, this.constructor) }
			}
			function A(v) { this.a = v; this.b = v }
			function B() { return _super.apply(this, arguments) }
			B.prototype = Object.create(A.prototype); B.prototype.constructor = B
			Object.setPrototypeOf(B, A)
			var _super = _createSuper(B)
			class Base { constructor() { this.base = 1 } }
			function factory() { return class extends Base { constructor() { super(); this.own = 2 } } }
			var sum = 0
			for (var i = 0; i < 30000; i++) {
				var p = {m: i}, o = Object.create(p); o.x = i; o.y = i
				var q = {}; Object.setPrototypeOf(q, {n: i}); q.z = 1
				var b = new B(i), c = new (factory())()
				sum += o.x + q.z + b.b + c.own
			}
			sum`)
		check(t, r, 1<<15, 64)
	})
	t.Run("literals", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()
		fn := compileForTest(t, `var o = {a: 1, b: {c: 2}}, e = {}; e.f = o.b.c; o.a + e.f`)
		for range 12000 {
			runProgramForTest(t, r, fn)
			if _, err := r.Run(fn); err != nil {
				t.Fatal(err)
			}
		}
		r.SetEvaluator(func(source string, _ EvalRequest) (*bytecode.Function, error) {
			return compileForTest(t, source), nil
		})
		run(t, r, `for (var i = 0; i < 12000; i++) (0, eval)("var o = {a: " + i + ", b: {c: 1}}, e = {}; e.f = o.a")`)
		check(t, r, 1<<15, 64)
	})
	t.Run("programs", func(t *testing.T) {
		// Serial: forces collections (runtime.GC), each a cycle over the
		// process's heap.
		r := newTestRuntime(t, Config{})
		defer r.Close()
		run(t, r, `function Node() { this.type = 0 }`)
		for k := range 40 {
			run(t, r, shapeProgramsSrc(k))
			runtime.GC()
		}
		check(t, r, 1<<15, 64)
	})
}

// ShapeModel counts a layout once by its prototype and named keys: index
// keys name none, and the same keys from two roots are one. An array's
// indices too sparse for its elements are in its table and its layout; an
// ordinary object's are in neither, its layout gaining one key for the
// record of them (ordelems.go).
func TestShapeModel(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	held0, layouts0 := r.ShapeModel()
	if _, err := r.Run(compileForTest(t, `
		function N() {}
		var a = []; a[5000] = 1; a[10000] = 2; a[15000] = 3
		var b = new N(); b.x = 1; b.y = 2
		var c = new N(); c[1] = 1; c[2] = 2; c[3] = 3`)); err != nil {
		t.Fatal(err)
	}
	held, layouts := r.ShapeModel()
	// The array's three index shapes; N's root, its two named ones and the
	// one of c's record.
	if held-held0 < 7 || layouts-layouts0 != held-held0-3 {
		t.Errorf("held %d (from %d), layouts %d (from %d); want the three index shapes held and named no layout", held, held0, layouts, layouts0)
	}
}

// A program whose live objects have a great many layouts gives each its shared
// one: 100,000 objects, kept, of as many layouts, and two more built alike
// share one.
func TestShapeTreeHoldsWhatLives(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		function N() {}
		var keep = []
		for (var i = 0; i < 100000; i++) {
			var o = new N()
			o["a" + i % 40] = 1; o["b" + (i / 40 | 0) % 50] = 2; o["c" + (i / 2000 | 0)] = 3
			keep.push(o)
		}
		var x = new N(); x.a3 = 1; x.b4 = 2; x.c49 = 3
		var y = new N(); y.a3 = 5; y.b4 = 6; y.c49 = 7
		String(keep.length + x.c49 + y.a3)`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "100008" {
		t.Fatalf("got %s, want 100008", got)
	}
	x, y := globalObject(r, "x"), globalObject(r, "y")
	if r.objShape(x) != r.objShape(y) || r.objShape(x).unique {
		t.Errorf("two objects built alike: layouts %p and %p, unique %v; want one shared", r.objShape(x), r.objShape(y), r.objShape(x).unique)
	}
	// Each kept object has a shared layout, its keys'.
	keep := globalObject(r, "keep")
	for i, v := range r.objElems(keep) {
		if o := v.Object(); r.objShape(o) == nil || r.objShape(o).unique {
			t.Fatalf("kept object %d has a layout of its own", i)
		}
	}
}

// A program that makes up keys, round after round, its objects dropped at
// each round's end, keeps the tree, and the heap, to what lives: the
// shapes of a round's objects are the collector's after it.
func TestShapeTreeMadeUpKeysStayLive(t *testing.T) {
	// Serial: forces collections (runtime.GC, liveShapes), each a cycle
	// over the process's heap, and reads the process's heap.
	collectSeldom(t, 3000)
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		function N() {}
		var last
		function round(k) {
			var keep = []
			for (var i = 0; i < 60000; i++) {
				var o = new N()
				o["x" + i % 1000] = 1; o["y" + k + "_" + (i / 1000 | 0)] = 2
				keep.push(o)
			}
			last = keep
			return keep.length
		}`)); err != nil {
		t.Fatal(err)
	}
	rounds := 12
	if testing.Short() {
		rounds = 6
	}
	var first, firstHeap int
	for k := range rounds {
		if _, err := r.Run(compileForTest(t, fmt.Sprintf("round(%d)", k))); err != nil {
			t.Fatal(err)
		}
		n := liveShapes(r)
		heap := int(liveBytes(r))
		if k == 0 {
			first, firstHeap = n, heap
		}
		t.Logf("round %d: %d shapes live, heap %.1f MB", k, n, float64(heap)/(1<<20))
		if n > first+sweepSlack || heap > firstHeap+firstHeap/2+(8<<20) {
			t.Fatalf("round %d: %d shapes live, heap %d bytes; after the first, %d and %d", k, n, heap, first, firstHeap)
		}
	}
	// The last round's objects, kept, each have a shared layout.
	for i, v := range r.objElems(globalObject(r, "last")) {
		if o := v.Object(); r.objShape(o) == nil || r.objShape(o).unique {
			t.Fatalf("object %d of the last round has a layout of its own", i)
		}
	}
}

// QUICKJS_LAYOUTS=n times the major collections of a heap of n objects of a
// layout each: while they live, and as all of them are found dead at once.
func TestShapeCollectionPause(t *testing.T) {
	// Serial: times the collections.
	n, _ := strconv.Atoi(os.Getenv("QUICKJS_LAYOUTS"))
	if n == 0 {
		t.Skip("set QUICKJS_LAYOUTS to the layouts to time a collection of")
	}
	for _, c := range []struct{ name, build string }{
		{"four levels", `var o = {}; o["a" + i % 32] = 1; o["b" + (i >> 5) % 32] = 2; o["c" + (i >> 10) % 32] = 3; o["d" + (i >> 15)] = 4`},
		{"out of one", `var o = {}; o["k" + i] = 1`},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: times the collections.
			r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}, heapSteps: &heap.StepMode{}}})
			defer r.Close()
			if _, err := r.Run(compileForTest(t, fmt.Sprintf(`var keep = []; for (var i = 0; i < %d; i++) { %s; keep.push(o) } o = 0`, n, c.build))); err != nil {
				t.Fatal(err)
			}
			major := func(what string) {
				start := time.Now()
				r.heap.CollectMajor()
				t.Logf("%s: %v, %d layouts after", what, time.Since(start), r.shapes.count)
			}
			major("all live")
			major("all live")
			if _, err := r.Run(compileForTest(t, `keep = 0`)); err != nil {
				t.Fatal(err)
			}
			r.turnCachesAway()
			major("all dead")
			major("none")
		})
	}
}

// TestOptimizeAsPrototype verifies that an object and its entire prototype
// chain receive unique non-loose layouts as it becomes a prototype (through
// new, Object.create, Object.setPrototypeOf, and depoly), allowing the chain
// to take a validity cell without changing layouts later.
func TestOptimizeAsPrototype(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	src := `
		function Empty() {}
		Empty.prototype.tag = 1;
		var e1 = new Empty();

		var base = { b: 10 };
		var mid = Object.create(base);
		var l1 = Object.create(mid), l2 = Object.create(mid);

		var spBase = { sb: 1 }, spMid = { sm: 2 };
		Object.setPrototypeOf(spMid, spBase);
		var spLeaf = { sl: 3 };
		Object.setPrototypeOf(spLeaf, spMid);

		var polyBase = { pb: 7 };
		var polyLeaf = Object.create(polyBase), polyLeaf2 = Object.create(polyBase);
		function readPB(o) { return o.pb; }
		readPB(polyLeaf);
		readPB(polyLeaf);
		readPB(polyLeaf);

		var nul = Object.create(null);
		var onNul = Object.create(nul);
		var nulBefore = onNul.k;
		nul.k = 5;
		var px = new Proxy({}, { get: function (t, k) { return k === "pv" ? 42 : undefined; } });
		var viaPx = Object.create(px);
		var answers = [nulBefore, onNul.k, viaPx.pv, viaPx.other].join(",");
	`
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	checkChain := func(name string, p Object) {
		t.Helper()
		for q := p; q != 0; q = r.objProto(q) {
			s := r.objShape(q)
			if s == nil || !s.unique || s.loose || r.objFlags(q)&objPolyProto != 0 {
				t.Errorf("%s: ancestor %#x not optimized as prototype (shape=%p unique=%v loose=%v poly=%v)",
					name, q, s, s != nil && s.unique, s != nil && s.loose, r.objFlags(q)&objPolyProto != 0)
			}
		}
		if c := r.chainCell(p); c == nil || !c.valid {
			t.Errorf("%s: chainCell = %v, want valid cell", name, c)
		}
	}
	checkChain("Empty.prototype", r.objProto(globalObject(r, "e1")))
	checkChain("mid->base", globalObject(r, "mid"))
	checkChain("spMid->spBase", globalObject(r, "spMid"))
	checkChain("polyBase", globalObject(r, "polyBase"))
	// A prototype of a loose layout stays loose until a cell is taken for
	// its chain, which makes it of a layout of its own; a proxy's is left
	// as it is. Reads through either answer as before.
	nul := globalObject(r, "nul")
	if c := r.chainCell(nul); c == nil || !c.valid || r.objShape(nul) == nil || r.objShape(nul).loose || !r.objShape(nul).unique {
		t.Errorf("nul's chain: cell %v, layout %+v; want a valid cell, a unique layout not loose", c, r.objShape(nul))
	}
	if v, err := r.Run(compileForTest(t, "answers")); err != nil || r.strGo(v.String()) != ",5,42," {
		t.Errorf("reads through the prototypes: %q, %v; want %q", r.strGo(v.String()), err, ",5,42,")
	}

	// Mutating an ancestor invalidates the chain cell.
	cell := r.chainCell(globalObject(r, "mid"))
	if _, err := r.Run(compileForTest(t, `base.extra = 99`)); err != nil {
		t.Fatal(err)
	}
	if cell.valid {
		t.Error("mutating base did not invalidate mid's validity cell")
	}
}

// A prototype's first constructor can have a different number and order
// of properties from later constructors using the same new.target.
func TestReflectConstructSharedPrototype(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		function A(x) { this.x = x; }
		function B(x) { this.y = x; this.x = x + 1; this.target = new.target; }
		function C() {}
		function D() {}
		const p = C.prototype, q = D.prototype;
		let calls = 0;
		for (let i = 0; i < 2000; i++) {
			if (i === 500) C.prototype = q;
			if (i === 1000) C.prototype = p;
			if (i === 1500) D.prototype = Object.create(p);
			const nt = i & 1 ? C : D;
			const a = Reflect.construct(A, [i], nt);
			const b = Reflect.construct(B, [i], nt);
			if (Object.getPrototypeOf(a) !== nt.prototype || Object.getPrototypeOf(b) !== nt.prototype ||
			    a.x !== i || b.y !== i || b.x !== i + 1 || b.target !== nt) throw i;
			calls++;
		}
		calls
	`))
	if err != nil || !v.IsNumber() || v.Number() != 2000 {
		t.Fatalf("constructions returned %v, %v", v, err)
	}
}

// Reflect.construct of one constructor for new.targets by turns makes no
// layout once each has its objects', by the handler (an array of
// arguments) and by the built-in (an array-like): each object starts at the
// root its prototype keeps (targetRoot). A root made anew at each call would
// be a shape a call, and no cache would hold its objects' property stores.
// The array-like is one object the realm keeps: a literal's own layouts, dead
// with the program that made them, are made anew after a collection, and the
// count is of every layout made. A collection between the two runs is forced.
func TestReflectConstructMakesNoRoots(t *testing.T) {
	// Serial: it forces collections.
	for _, tc := range []struct{ name, args string }{{"handler", "[i]"}, {"built-in", "(L[0] = i, L)"}} {
		t.Run(tc.name, func(t *testing.T) {
			// Serial: it forces collections.
			r := newTestRuntime(t, Config{})
			defer r.Close()
			turns := func(n int) {
				t.Helper()
				v, err := r.Run(compileForTest(t, fmt.Sprintf(`
					globalThis.A ||= function A(x) { this.x = x; this.y = 1; };
					globalThis.L ||= {length: 1, 0: 0};
					globalThis.T ||= [0, 1, 2].map(() => {
						function T() {}
						T.prototype = Object.create(A.prototype);
						return T;
					});
					(function () {
						let s = 0;
						for (let i = 0; i < %d; i++) {
							const o = Reflect.construct(A, %s, T[i %% 3]);
							if (Object.getPrototypeOf(o) !== T[i %% 3].prototype) throw i;
							s += o.x + o.y;
						}
						return s;
					})()`, n, tc.args)))
				if err != nil {
					t.Fatal(err)
				}
				if want := float64(n*(n-1)/2 + n); !v.IsNumber() || v.Number() != want {
					t.Fatalf("%d turns gave %v, want %v", n, v, want)
				}
			}
			turns(30)
			before := r.shapes.nums
			runtime.GC()
			turns(300)
			if n := r.shapes.nums - before; n != 0 {
				t.Errorf("300 constructions made %d layouts, want none", n)
			}
		})
	}
}

// An object Reflect.construct makes for another new.target has room for all
// its constructor gives it, by the handler and by the built-in: what every
// class a derived one extends names, and what a method the body calls adds.
// Its values stay inside it.
func TestReflectConstructRoom(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, class string }{
		{"derived", `
			class P { constructor() { this.a = 1; this.b = 2; this.c = 3; this.d = 4; this.e = 5; this.f = 6; } }
			class C extends P { constructor() { super(); this.g = 7; } }`},
		{"method", `
			function init(o) { o.b = 2; o.c = 3; o.d = 4; o.e = 5; o.f = 6; o.g = 7; }
			class C { constructor() { this.a = 1; init(this); } }`},
	} {
		for _, args := range []string{"[]", "{length: 0}"} {
			t.Run(tc.name+args, func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{})
				defer r.Close()
				v, err := r.Run(compileForTest(t, tc.class+`
					function T() {} function U() {}
					let o;
					for (let i = 0; i < 40; i++) o = Reflect.construct(C, `+args+`, i & 1 ? T : U);
					o`))
				if err != nil {
					t.Fatal(err)
				}
				o := v.Object()
				if r.objValn(o) != 7 || r.objFlags(o)&objInlineProps == 0 {
					t.Errorf("an object of %d properties, its values inside it %v, want 7 and true", r.objValn(o), r.objFlags(o)&objInlineProps != 0)
				}
			})
		}
	}
}

// A constructor's objects are made with the room the objects before them
// came to need along its layouts' first transitions, so that the room, and the
// dictionary a keyed store past it makes (shapeAdded), do not depend on when a
// collection ran.
func TestShapeRoomIgnoresCollections(t *testing.T) {
	t.Parallel()
	var init strings.Builder
	for i := range 60 {
		fmt.Fprintf(&init, "this.k%d = %d; ", i, i)
	}
	defs := "function S() {} S.prototype.init = function () { " + init.String() + "return this }; " +
		"S.prototype.clone = function () { var c = new S(); var ks = Object.keys(this); for (var i = 0; i < ks.length; i++) c[ks[i]] = this[ks[i]]; return c }; var a = new S().init();"
	var slack [2]uint8
	for i, collect := range []bool{false, true} {
		r := newTestRuntime(t, Config{})
		if _, err := r.Run(compileForTest(t, defs)); err != nil {
			t.Fatal(err)
		}
		if collect {
			r.heap.CollectMajor()
		}
		v, err := r.Run(compileForTest(t, "var b = new S().init(); var c = b.clone(); [b, c]"))
		if err != nil {
			t.Fatal(err)
		}
		el := r.objElems(v.Object())
		b, c := el[0].Object(), el[1].Object()
		if r.objShape(b) != r.objShape(c) || r.objShape(c).unique {
			t.Errorf("a collection between the objects %v: the copy's layout %p (of its own %v), the object's %p", collect, r.objShape(c), r.objShape(c).unique, r.objShape(b))
		}
		slack[i] = r.objShape(b).root().slack
		r.Close()
	}
	if slack[0] != slack[1] {
		t.Errorf("the constructor's room: %d with no collection, %d with one", slack[0], slack[1])
	}
}

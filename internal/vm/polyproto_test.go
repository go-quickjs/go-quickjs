package vm

import "testing"

// polyProtoSemantics exercises objects whose prototype is in their table
// (polyproto.go) -- the first ordinary object made on a prototype, by
// Object.create, a literal's __proto__, setPrototypeOf, and a class made
// for each call -- through everything that reads or changes a prototype
// or lists keys: the slot is no property a script sees, a new prototype is
// seen by every read after it, a cycle through it is refused, attributes
// and extensibility are as for any object, and such an object that comes to
// be a shared prototype is read through as one. polyProtoWant is Node's
// answer (vm.runInThisContext), main's too.
const polyProtoSemantics = `var out = [];
function F() {}
var P = { x: 1, get g() { return this.y * 10; }, set s(v) { this.sv = v; } };
var o = Object.create(P);
o.y = 2;
o.s = 5;
out.push(Object.getPrototypeOf(o) === P, o.x, o.g, o.sv, P.sv, Object.keys(o).join(), Reflect.ownKeys(o).join(),
  Object.getOwnPropertyNames(o).join(), JSON.stringify(o), JSON.stringify(Object.assign({}, o)), JSON.stringify({ ...o }),
  Object.entries(o).join(";"), Object.values(o).join(), JSON.stringify(Object.getOwnPropertyDescriptors(o)),
  o.hasOwnProperty("x"), "x" in o, "y" in o, P.isPrototypeOf(o), Object.prototype.isPrototypeOf(o), o.__proto__ === P);
var forin = [];
for (var k in o) forin.push(k);
out.push(forin.join());
// a new prototype, through each way there is to give one
var Q = { x: 3, z: 4 };
Object.setPrototypeOf(o, Q);
out.push(o.x, o.z, o.g, P.isPrototypeOf(o), Q.isPrototypeOf(o));
o.__proto__ = P;
out.push(o.x, o.z, o.g);
Reflect.setPrototypeOf(o, null);
out.push(Object.getPrototypeOf(o), o.x, "toString" in o, typeof o.toString);
Reflect.setPrototypeOf(o, F.prototype);
out.push(o instanceof F, o.x);
// a cycle through the slot is refused
var c1 = Object.create({ t: 1 });
var c2 = Object.create(c1);
try { Object.setPrototypeOf(c1, c2); out.push("no error"); } catch (e) { out.push(e instanceof TypeError); }
out.push(Reflect.setPrototypeOf(c1, c2), Object.getPrototypeOf(Object.getPrototypeOf(c2)) === Object.getPrototypeOf(c1));
// attributes: freeze, seal, delete, define, preventExtensions
var f = Object.create({ q: 1 });
f.a = 1; f.b = 2;
delete f.a;
Object.defineProperty(f, "c", { value: 3, enumerable: false, writable: true, configurable: true });
out.push(Object.keys(f).join(), Object.getOwnPropertyNames(f).join(), f.q);
Object.freeze(f);
out.push(Object.isFrozen(f), Object.isSealed(f), f.q, Reflect.set(f, "b", 9), f.b);
try { Object.setPrototypeOf(f, {}); out.push("set"); } catch (e) { out.push(e.constructor.name); }
var g = Object.create({ q: 2 });
Object.preventExtensions(g);
out.push(Object.isFrozen(g), Object.isExtensible(g), Reflect.setPrototypeOf(g, {}), Reflect.setPrototypeOf(g, Object.getPrototypeOf(g)));
var se = Object.seal(Object.create({ w: 1 }));
out.push(Object.isSealed(se), Object.isFrozen(se));
// a literal's __proto__, with super in its methods
var base = { hi() { return "base"; } };
var lit = { __proto__: base, hi() { return "lit+" + super.hi(); }, n: 1 };
out.push(lit.hi(), Object.keys(lit).join(), lit.n);
Object.setPrototypeOf(base, { other: 5 });
out.push(lit.other);
// chains of objects made each on the one before
var top = { base: 7 }, cur = top, chain = [];
for (var i = 0; i < 6; i++) { cur = Object.create(cur); cur["k" + i] = i; chain.push(cur); }
var last = chain[chain.length - 1];
out.push(last.base, last.k0, last.k5, "k3" in last, top.isPrototypeOf(last), Object.keys(last).join());
Object.setPrototypeOf(chain[2], { base: 8 });
out.push(last.base, last.k0, last.k2, last.k3);
// a read site that meets objects on many prototypes, then one twice
function rd(o) { return o.v + o.w; }
var s = 0;
for (var i = 0; i < 200; i++) s += rd(Object.create({ v: i, w: 1 }));
var shared = { v: 100, w: 1 }, a1 = Object.create(shared), a2 = Object.create(shared);
for (var i = 0; i < 50; i++) s += rd(a1) + rd(a2);
shared.v = 200;
s += rd(a1) + rd(a2);
Object.setPrototypeOf(a1, { v: 1000, w: 0 });
s += rd(a1) + rd(a2);
out.push(s);
// a write site adding past a setter on a fresh prototype
var log = 0;
function wr(o) { o.m = 1; return o.hasOwnProperty("m"); }
var own = 0;
for (var i = 0; i < 100; i++) {
  var pp = i % 10 == 0 ? { set m(v) { log += v; } } : { m0: 1 };
  if (wr(Object.create(pp))) own++;
}
out.push(own, log);
// a frozen prototype's read-only property is not shadowed
var ro = Object.freeze({ m: 5 });
var oo = Object.create(ro);
oo.m = 6;
out.push(oo.m, oo.hasOwnProperty("m"));
// classes made per call, and their subclasses
var total = 0;
for (var i = 0; i < 50; i++) {
  var K = class { constructor(a) { this.a = a; } get() { return this.a; } static s() { return 2; } };
  var k1 = new K(i), k2 = new K(i + 1);
  total += k1.get() + k2.get() + K.s() + (k1 instanceof K ? 1 : 0) + (Object.getPrototypeOf(k1) === K.prototype ? 1 : 0);
  var D = class extends K { constructor(a) { super(a); this.b = 1; } get() { return super.get() + this.b; } };
  var d = new D(i);
  total += d.get() + (d instanceof K ? 1 : 0) + (d instanceof D ? 1 : 0) + D.s();
}
out.push(total);
// a factory's prototype that becomes a shared one later
var made = [];
for (var i = 0; i < 20; i++) made.push(Object.create({ id: i }));
var later = Object.create(made[3]);
var later2 = Object.create(made[3]);
out.push(later.id, later2.id, made[3].isPrototypeOf(later2));
function H() { this.h = 1; }
H.prototype = made[5];
var hs = 0;
for (var i = 0; i < 30; i++) { var hh = new H(); hs += hh.id + hh.h; }
Object.setPrototypeOf(made[5], { id: 50 });
for (var i = 0; i < 30; i++) { var hh = new H(); hs += hh.id + hh.h; }
out.push(hs, made[5].id);
// proxies and functions as prototypes of a first object
var px = new Proxy({ pv: 1 }, { get(t, k, r) { return k === "pv" ? 42 : Reflect.get(t, k, r); } });
var op = Object.create(px);
out.push(op.pv, "pv" in op);
var fp = function () {};
fp.fx = 3;
var of = Object.create(fp);
out.push(of.fx, typeof of.call, of instanceof Function);
// Object.prototype.toString, String, and spread over a first object
var t1 = Object.create({ [Symbol.toStringTag]: "Tag" });
out.push(Object.prototype.toString.call(t1), String(Object.create({ toString() { return "ts"; } })));
// structured data
out.push(JSON.stringify([Object.create({ a: 1 }), Object.create(null)]), JSON.parse(JSON.stringify(Object.create({ a: 1 }))).a);
// getters on the first object itself, and Object.defineProperties
var dp = Object.create({ base: 1 }, { own: { value: 2, enumerable: true }, acc: { get() { return 3; }, enumerable: true } });
out.push(JSON.stringify(dp), dp.base, Object.keys(dp).join());
out.join("|");
`

const polyProtoWant = `true|1|20|5||y,sv|y,sv|y,sv|{"y":2,"sv":5}|{"y":2,"sv":5}|{"y":2,"sv":5}|y,2;sv,5|2,5|{"y":{"value":2,"writable":true,"enumerable":true,"configurable":true},"sv":{"value":5,"writable":true,"enumerable":true,"configurable":true}}|false|true|true|true|true|true|y,sv,x,g,s|3|4||false|true|1||20|||false|undefined|true||true|false|true|b|b,c|1|true|true|1|false|2|TypeError|true|false|false|true|true|true|lit+base|hi,n|1|5|7|0|5|true|true|k5|8||2|3|31803|90|10|5|false|4175|3|3|true|1710|50|42|true|3|function|true|[object Tag]|ts|[{},{}]||{"own":2,"acc":3}|1|own,acc`

func TestPolyProtoSemantics(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, polyProtoSemantics))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != polyProtoWant {
		t.Errorf("\n got %s\nwant %s", got, polyProtoWant)
	}
	r.Close()
}

// The first object made on a prototype keeps it in its table, the slot a
// private property under atomProtoSlot at its first position, and its
// layout one of the runtime's for such objects, which says no prototype;
// a cache remembers it for the object's own properties, and nothing found
// past it by its layout. A second object made on the prototype makes it one
// of its own layout, with the prototype in it, its slot cleared; so does a
// cache finding a property past it for an object of another layout; and so
// does a second read past it at one site, which a singleton made on a
// prototype of its own, read in a loop, makes: the site then remembers its
// layout as any object's.
func TestPolyProtoLayout(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		var p = {k: 1}, q = {k: 2}
		var a = Object.create(p), b = Object.create(q)
		a.x = 1; b.x = 2
		var lit = {__proto__: {k: 3}, w: 1}
		var sp = Object.setPrototypeOf({}, {k: 4})
		var shared = {k: 5}, s1 = Object.create(shared), s2 = Object.create(shared)
		var mid = Object.create({k: 6}), deep = Object.create(mid), deep2 = Object.create(mid)
		function G() {}
		G.prototype = Object.create({k: 7})
		var g = new G()`)); err != nil {
		t.Fatal(err)
	}
	a, b := globalObject(r, "a"), globalObject(r, "b")
	for _, n := range []string{"a", "b", "lit", "sp", "s1", "deep"} {
		o := globalObject(r, n)
		if r.objFlags(o)&objPolyProto == 0 || r.objShape(o).keys[0] != (propKey{atomProtoSlot, propPrivate}) || r.objVals(o)[0].Object() != r.objProto(o) {
			t.Errorf("%s, the first object of its prototype: poly %v; want its prototype in its first slot", n, r.objFlags(o)&objPolyProto != 0)
		}
	}
	if l := globalObject(r, "lit"); r.objShape(l).proto != 0 || r.objShape(l).parent.proto != 0 {
		t.Errorf("lit's layout says a prototype: %#x", r.objShape(l).proto)
	}
	if r.objShape(a) != r.objShape(b) || r.objShape(a).unique || r.objShape(a).loose || r.objShape(a).proto != 0 {
		t.Errorf("a and b: shapes %p and %p; want one shared layout, of no prototype", r.objShape(a), r.objShape(b))
	}
	if s2 := globalObject(r, "s2"); r.objFlags(s2)&objPolyProto != 0 || r.objProto(s2) != globalObject(r, "shared") {
		t.Errorf("s2, the second object of its prototype: poly %v", r.objFlags(s2)&objPolyProto != 0)
	}
	// Reads of objects each the first of their prototype, one after the
	// other at each site: each misses what the site found for the one before.
	v, err := r.Run(compileForTest(t, `
		function own(o) { return o.x }
		function up(o) { return o.k }
		var sum = 0
		for (var i = 0; i < 20; i++) sum += own(a) + own(b) + up(lit) + up(sp) + up(deep) + up(g)
		String(sum)`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "460" {
		t.Fatalf("sum %s, want 460", got)
	}
	if !r.objShape(a).seen() || r.objFlags(a)&objPolyProto == 0 {
		t.Errorf("a: seen %v, poly %v; want its layout remembered for its own property", r.objShape(a).seen(), r.objFlags(a)&objPolyProto != 0)
	}
	for _, fn := range []string{"own", "up"} {
		for i, c := range r.objFn(globalObject(r, fn)).closure.ic {
			if c.shape != nil && c.shape != noShape && c.shape != dictShape && c.shape.proto == 0 && (c.p1 != 0 || c.p2 != 0 || c.cell != nil) {
				t.Errorf("%s's site %d remembers prototypes by a layout that says none: %+v", fn, i, c)
			}
		}
	}
	// mid, the first of {k: 6}'s, is deep2's prototype, the second made on
	// it, and G.prototype, the first of {k: 7}'s, is read past by up's cache
	// for g, whose constructor's root says it: each has a layout of its own
	// now, which holds its prototype.
	for _, o := range []Object{globalObject(r, "mid"), r.objProto(globalObject(r, "g"))} {
		if r.objFlags(o)&objPolyProto != 0 || !r.objShape(o).unique || r.objShape(o).proto == 0 || !r.objVals(o)[0].IsUndefined() {
			t.Errorf("a prototype: poly %v, unique %v; want a layout of its own holding its prototype, its slot cleared", r.objFlags(o)&objPolyProto != 0, r.objShape(o).unique)
		}
	}
	if d := globalObject(r, "deep"); r.objProto(d) != globalObject(r, "mid") {
		t.Errorf("deep's prototype is not mid")
	}
	// A singleton read past at one site again and again: the second read
	// makes its layout its own, which the site then remembers.
	if v, err := r.Run(compileForTest(t, `function upA(o) { return o.k }
		var s = 0; for (var i = 0; i < 10; i++) s += upA(a); String(s)`)); err != nil || r.strGo(v.String()) != "10" {
		t.Fatalf("upA: %v, %v", v, err)
	}
	if r.objFlags(a)&objPolyProto != 0 || !r.objShape(a).unique || r.objShape(a).proto != globalObject(r, "p") {
		t.Errorf("a read again and again: poly %v, unique %v; want a layout of its own of prototype p", r.objFlags(a)&objPolyProto != 0, r.objShape(a).unique)
	}
	found := false
	for _, c := range r.objFn(globalObject(r, "upA")).closure.ic {
		if c.shape == r.objShape(a) && c.p1 == globalObject(r, "p") {
			found = true
		}
	}
	if !found {
		t.Errorf("upA's site does not remember a's layout")
	}
}

// Objects made on prototypes made and dropped -- by Object.create, a
// literal's __proto__, setPrototypeOf, a class made by a factory, a
// subclass of one base made by each call -- make no shape after the first
// of each loop: what they need is the runtime's layouts of such objects.
func TestPolyProtoNoShapes(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`var o = Object.create({x: i}); o.y = 1`,
		`var o = {__proto__: {z: i}, w: 1}`,
		`var o = Object.setPrototypeOf({}, {k: i}); o.v = 1`,
		`var C = class { constructor(a) { this.a = a } get() { return this.a } }; var o = new C(i); o.get()`,
		`var D = class extends Base { constructor(a) { super(a); this.b = 1 } }; var o = new D(i)`,
		`var a = Object.create({base: i}); a.i = i; var b = Object.create(a); b.v = 1; b.base + b.i + b.v`,
	} {
		r := newTestRuntime(t, Config{})
		noGoCycles(t, r) // no major collection drops a shape between the runs
		src := "class Base { constructor(a) { this.a = a } }\nfunction loop(n) { for (var i = 0; i < n; i++) { " + body + " } }"
		if _, err := r.Run(compileForTest(t, src+"\nloop(100)")); err != nil {
			t.Fatal(err)
		}
		before := r.shapes.count
		if _, err := r.Run(compileForTest(t, "loop(10000)")); err != nil {
			t.Fatal(err)
		}
		if after := r.shapes.count; after != before {
			countErrorf(t, "%s: 10,000 iterations made %d shapes", body, after-before)
		}
		r.Close()
	}
}

// A constructor whose code makes the classes of a library once each, as
// Prototype.js's Class.create makes RayTrace's, is told from a factory of a
// class for each call: once a closure of the code makes a second object on
// a prototype, the code's classes are kept (sharedProtos), and the first
// object of each class after that has a root of its own, as main's had,
// not the prototype in its table. A factory's classes each make one
// object, and the code keeps making first objects so.
func TestPolyProtoSharedClasses(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	src := `var Class = { create: function () { return function () { this.initialize.apply(this, arguments) } } }
		var A = Class.create(); A.prototype = { initialize: function (x) { this.x = x } }
		var B = Class.create(); B.prototype = { initialize: function (y) { this.y = y } }
		var C = Class.create(); C.prototype = { initialize: function (z) { this.z = z } }
		var a1 = new A(1), b1 = new B(2), a2 = new A(3), c1 = new C(4)
		function factory(i) { var K = class { constructor(v) { this.v = v } }; return new K(i) }
		var f1 = factory(1), f2 = factory(2), f3 = factory(3)`
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	poly := func(name string) bool {
		return r.objFlags(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object())&objPolyProto != 0
	}
	// b1, made before any class had a second object, keeps its
	// prototype in its table; c1, made after a2, does not.
	for name, want := range map[string]bool{"a1": false, "b1": true, "a2": false, "c1": false, "f1": false, "f2": true, "f3": true} {
		if got := poly(name); got != want {
			t.Errorf("%s keeps its prototype in its table: %v, want %v", name, got, want)
		}
	}
	if v, err := r.Run(compileForTest(t, `[a1.x, b1.y, a2.x, c1.z, f1.v, f2.v, f3.v].join()`)); err != nil || r.strGo(v.String()) != "1,2,3,4,1,2,3" {
		t.Fatalf("got %v, %v", v, err)
	}
}

// {} given a prototype takes the tree's layout of objects whose prototype
// is in their table (polyRoot), as Object.create's objects do, and keeps
// the room it was made with, V8's four in-object slots: no transition
// from the realm's root for {}, which every {} site shares and whose
// first transition is a key's, so that the slot's had been a search of
// its others at each setPrototypeOf (set_proto_fresh 361 to 452 ns).
func TestEmptyLiteralSetProtoTakesPolyRoot(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		var e = {}; e.first = 1
		var a = Object.setPrototypeOf({}, {k: 1}); a.v = 1
		var b = Object.setPrototypeOf({}, {k: 2}); b.v = 2
		var c = Object.create({k: 3}); c.v = 3`)); err != nil {
		t.Fatal(err)
	}
	root := r.objShape(globalObject(r, "e")).root()
	if root.rootClass != emptyRootClass {
		t.Fatalf("e's root is not the realm's root for {}")
	}
	edges := len(root.more)
	if root.next != nil {
		edges++
	}
	slot := shapeEdge{key: atomProtoSlot, flags: propPrivate}
	if root.next != nil && root.nextEdge() == slot || root.more[slot.word()] != nil || edges != 1 {
		t.Errorf("the realm's root for {} has %d transitions, the prototype's slot among them %v; want 1, e's", edges,
			root.next != nil && root.nextEdge() == slot || root.more[slot.word()] != nil)
	}
	a, b, c := globalObject(r, "a"), globalObject(r, "b"), globalObject(r, "c")
	if r.objShape(a) != r.objShape(b) || r.objShape(a) != r.objShape(c) || r.objShape(a).parent != r.shapes.poly {
		t.Errorf("a, b and c: shapes %p, %p and %p, a's from %p; want one layout, from the tree's %p", r.objShape(a), r.objShape(b), r.objShape(c), r.objShape(a).parent, r.shapes.poly)
	}
	for _, o := range []Object{a, b} {
		if r.objFlags(o)&objPolyProto == 0 || r.objFlags(o)&objInlineProps == 0 || r.objValc(o) != emptyLiteralRoom || r.objValn(o) != 2 {
			t.Errorf("a {} given a prototype: poly %v, inline %v, room %d, %d values; want its prototype in its table and its room of %d", r.objFlags(o)&objPolyProto != 0,
				r.objFlags(o)&objInlineProps != 0, r.objValc(o), r.objValn(o), emptyLiteralRoom)
		}
	}
	v, err := r.Run(compileForTest(t, `[a.k, b.k, c.k, a.v, Object.getPrototypeOf(a) === Object.getPrototypeOf(b)].join()`))
	if err != nil || r.strGo(v.String()) != "1,2,3,1,false" {
		t.Fatalf("got %v, %v", v, err)
	}
}

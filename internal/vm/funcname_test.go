package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// funcNameKinds makes a function of every kind a read of its name or length
// may meet, and what they are: those that answer for the property
// themselves (synthesizes), and those that have it, or have let it go.
const funcNameKinds = `
class Cls { constructor(a, b) {} }
class Sub extends Cls {}
class SubDel extends Cls {} delete SubDel.name; delete SubDel.length;
class Stat { static name = "x"; static length = 7 }
var plain = function plain(a, b) { return a }, sym = Symbol("k"), key = "z";
var kinds = {
	plain, arrow: (a, b, c) => a, method: { m(a) {} }.m, cls: Cls, sub: Sub,
	getter: Object.getOwnPropertyDescriptor({ get v() { return 1 } }, "v").get,
	computed: { [sym](a) {} }[sym], computedClass: { [key]: class {} }.z,
	native: Object.keys, used: function used(a) {},
	stat: Stat, bound: plain.bind(null, 1),
	redefined: function re(a) {}, frozen: Object.freeze(function fr(a) {}),
	deleted: function del(a) {}, subDeleted: SubDel,
};
kinds.used.prototype; kinds.used.x = 1;
Object.defineProperty(kinds.redefined, "name", { value: "renamed" });
delete kinds.deleted.name; delete kinds.deleted.length;
function nameOf(f, n) { var x; for (var i = 0; i < n; i++) x = f.name; return x }
function lengthOf(f, n) { var x = 0; for (var i = 0; i < n; i++) x += f.length; return x }
`

// funcNameWant is what the functions of funcNameKinds answer.
var funcNameWant = []struct {
	kind, name string
	length     int
	// inherited says the length is the prototype chain's, which Go reads.
	inherited bool
}{
	{"plain", "plain", 2, false},
	{"arrow", "arrow", 3, false},
	{"method", "m", 1, false},
	{"cls", "Cls", 2, false},
	{"sub", "Sub", 0, false},
	{"getter", "get v", 0, false},
	{"computed", "[k]", 1, false},
	{"computedClass", "z", 0, false},
	{"native", "keys", 1, false},
	{"used", "used", 1, false},
	{"stat", "x", 7, false},
	{"bound", "bound plain", 1, false},
	{"redefined", "renamed", 1, false},
	{"frozen", "fr", 1, false},
	{"deleted", "", 0, true},
	{"subDeleted", "Cls", 2, true},
}

// funcNameRuntime is a runtime of cfg's that has run funcNameKinds and src.
func funcNameRuntime(t *testing.T, cfg Config, src string) *Runtime {
	t.Helper()
	r := newTestRuntime(t, cfg)
	if _, err := r.Run(compileForTest(t, funcNameKinds+src)); err != nil {
		t.Fatal(err)
	}
	return r
}

// funcNameEval is src's value as a string.
func funcNameEval(t *testing.T, r *Runtime, src string) string {
	t.Helper()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	s, err := r.ToString(v)
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	return r.strGo(s)
}

// TestFunctionNameReadsMakeNothing reads each kind of function's name and
// length in a loop, by the native handlers and by the Go table: the right
// answers, and nothing allocated however many the reads -- a name is made a
// string once.
func TestFunctionNameReadsMakeNothing(t *testing.T) {
	// Serial: it counts allocations, with the collector held off: what a
	// runtime makes anew after a cycle of Go's is ten times a run's own.
	holdCollector(t)
	for _, native := range []bool{true, false} {
		r := funcNameRuntime(t, nativeConfig(native), "")
		for _, c := range funcNameWant {
			for _, prop := range []struct{ fn, want string }{
				{"nameOf", c.name}, {"lengthOf", fmt.Sprint(c.length * 500)},
			} {
				run := compileForTest(t, fmt.Sprintf("%s(kinds.%s, 500)", prop.fn, c.kind))
				var v Value
				once := func() {
					var err error
					if v, err = r.Run(run); err != nil {
						t.Fatal(err)
					}
				}
				once()
				if s, err := r.ToString(v); err != nil || r.strGo(s) != prop.want {
					t.Errorf("native=%v: %s of %s: %v, %v, want %q", native, prop.fn, c.kind, s, err, prop.want)
				}
				if !allocsOrdinary() {
					continue
				}
				// Run itself allocates a little: far less than one a read.
				if n := allocsPerRun(t, r, 10, 0, once); n > 20 {
					countErrorf(t, "native=%v: %s of %s: %v allocations in 500 reads", native, prop.fn, c.kind, n)
				}
			}
		}
		r.Close()
	}
}

// TestFunctionNameMadeOnce holds that a function's name is one string,
// whoever asks, that the functions made from one template share it, and
// that a function named after a computed key, whose template has no name of
// its own to give, keeps its own.
func TestFunctionNameMadeOnce(t *testing.T) {
	t.Parallel()
	r := funcNameRuntime(t, Config{}, `
function make() { return function made() {} }
function keyed(k) { return { [k]: () => 1 }[k] }
var before = make(), a = make(), b = keyed("one"), c = keyed("two"), d = keyed("one");
nameOf(a, 1); nameOf(before, 1); nameOf(b, 1); nameOf(c, 1); nameOf(d, 1);
var after = make();`)
	defer r.Close()
	fd := func(name string) *funcData {
		return r.objFn(globalObject(r, name))
	}
	str := func(name string) String {
		f := fd(name)
		if !f.name.made() {
			t.Fatalf("%s's name is not made", name)
		}
		return f.name.v.String()
	}
	if a := str("a"); str("before") != a || str("after") != a {
		t.Error("the functions of one template have a string each for their name")
	}
	for name, want := range map[string]string{"a": "made", "b": "one", "c": "two", "d": "one"} {
		if got := r.strGo(str(name)); got != want {
			t.Errorf("%s's name is %q, want %q", name, got, want)
		}
	}
	if fd("make").name.made() {
		t.Error("a function whose name nothing read has it made")
	}
}

// TestFunctionNameSemantics changes functions' names and lengths under
// sites that have learned them, by every way a script has: each answers as
// the property it now is. The sites are run past what every tier needs.
func TestFunctionNameSemantics(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprint("native=", native), func(t *testing.T) {
			t.Parallel()
			funcNameSemantics(t, nativeConfig(native))
		})
	}
}

func funcNameSemantics(t *testing.T, cfg Config) {
	const warm = `
var gn = o => o.name, gl = o => o.length, gc = o => { let { name } = o; return name };
function both(o) { var r; for (var i = 0; i < 300; i++) r = gn(o) + "/" + gl(o) + "/" + gc(o); return r }
var f = function f(a) {}, before = both(f), others = both(() => 1);
`
	for _, c := range []struct{ name, src, want string }{
		{"delete", `delete f.name; both(f) + " " + both(() => 1)`, "/1/ /0/"},
		{"delete both", `delete f.name; delete f.length; both(f)`, "/0/"},
		{"delete in the other order", `delete f.length; delete f.name; both(f)`, "/0/"},
		// A function that has let its first own keys go must not share the
		// layout of one that has none because it answers for them itself.
		{"bound, deleted", `var b = f.bind(), g = (function q(x) {}); delete b.name; delete b.length;
			both(b) + " " + both(g) + " " + both(b) + " " + both(function h(a, b) {})`, "/0/ q/1/q /0/ h/2/h"},
		{"delete a static name's class's", `class A { static name = "s"; static length = 4 } var x = both(A);
			delete A.name; delete A.length; x + " " + both(A) + " " + both(class B { constructor(z) {} })`, "s/4/s /0/ B/1/B"},
		{"delete, then a property", `delete f.name; delete f.length; f.q = 1; var g = function g(a, b) {}; g.q = 2; both(f) + " " + both(g)`, "/0/ g/2/g"},
		{"delete, then define", `delete f.name; Object.defineProperty(f, "name", { value: "n" }); both(f)`, "n/1/n"},
		{"value", `Object.defineProperty(f, "name", { value: "v" }); Object.defineProperty(f, "length", { value: 9 }); both(f)`, "v/9/v"},
		{"accessor", `Object.defineProperty(f, "name", { get() { return this === f ? "own" : "sub" } }); both(f) + " " + gn(Object.create(f))`, "own/1/own sub"},
		{"writable, assigned", `Object.defineProperty(f, "name", { writable: true }); f.name = "w"; both(f)`, "w/1/w"},
		{"assigned", `f.name = "no"; f.length = 5; both(f)`, "f/1/f"},
		{"frozen", `both(Object.freeze(f)) + " " + Object.getOwnPropertyDescriptor(f, "name").configurable`, "f/1/f false"},
		{"inherited from a function", `both(Object.create(f))`, "f/1/f"},
		{"inherited, then renamed", `var o = Object.create(f), was = both(o); Object.defineProperty(f, "name", { value: "r" }); was + " " + both(o)`, "f/1/f r/1/r"},
		{"inherited, then deleted", `var o = Object.create(f), was = both(o); delete f.name; was + " " + both(o)`, "f/1/f /1/"},
		{"a class's parent's", `class A { constructor(a) {} } class B extends A {} delete B.name; delete B.length;
			var was = both(B); Object.defineProperty(A, "name", { value: "A2" }); was + " " + both(B)`, "A/1/A A2/1/A2"},
		// A length read past the function whose own was deleted (funcLengthOf).
		{"deleted, its parent's accessor", `class A { static get length() { return this === B ? 5 : 6 } } class B extends A {} delete B.length; both(B) + " " + both(A)`, "B/5/B A/6/A"},
		{"deleted, its parent's no number", `class A { static length = "l" } class B extends A {} delete B.length; both(B)`, "B/l/B"},
		{"deleted, its parent's changed", `class A { constructor(a) {} } class B extends A {} class C extends B {} delete B.length; delete C.length;
			var was = both(C); Object.defineProperty(A, "length", { value: 8 }); was += " " + both(C); delete A.length; was + " " + both(C)`, "C/1/C C/8/C C/0/C"},
		{"deleted, its prototype an object", `delete f.length; Object.setPrototypeOf(f, { length: 7 }); both(f)`, "f/7/f"},
		{"deleted, its prototype an array", `delete f.length; Object.setPrototypeOf(f, [1, 2, 3]); both(f)`, "f/3/f"},
		{"deleted, its prototype a proxy", `delete f.length; Object.setPrototypeOf(f, new Proxy(g => g, { get: (t, k, r) => r === f ? k : 0 })); both(f)`, "f/length/f"},
		{"deleted, its prototype a string", `delete f.length; Object.setPrototypeOf(f, Object("four")); both(f)`, "f/4/f"},
		{"deleted, no prototype", `delete f.length; Object.setPrototypeOf(f, null); both(f)`, "f/undefined/f"},
		{"no prototype", `Object.setPrototypeOf(f, null); var was = both(f); delete f.name; was + " " + both(f)`, "f/1/f undefined/1/undefined"},
		{"Function.prototype's changed", `delete f.name; var was = gn(f); Object.defineProperty(Function.prototype, "name", { value: "P" }); was + "," + both(f) + " " + both(gn)`, ",P/1/P gn/1/gn"},
		{"a primitive and an object", `both({ name: 1, length: 2 }) + " " + both([1, 2, 3]) + " " + both("abc")`, "1/2/1 undefined/3/undefined undefined/3/undefined"},
		{"a proxy", `both(new Proxy(f, {}))`, "f/1/f"},
		{"keys' order", `gn(f); f.x = 1; Reflect.ownKeys(f).join()`, "length,name,prototype,caller,x"},
		{"every kind", `Object.keys(kinds).map(k => both(kinds[k])).join(" ")`, funcNameAll()},
	} {
		r := funcNameRuntime(t, cfg, warm)
		if got := funcNameEval(t, r, `before + " " + others`); got != "f/1/f /0/" {
			t.Fatalf("before %s: %q", c.name, got)
		}
		if got := funcNameEval(t, r, c.src); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
		r.Close()
	}
}

// funcNameMega is a site, gn's, that has given up before it meets a function
// (maxCacheFills), and at, which reads each of what it is given there, all in
// turn, 60 times, and answers the last turn's reads -- or says which turn's
// differed.
const funcNameMega = `
var gn = o => o.name, many = [];
for (var i = 0; i < 40; i++) { var o = {}; o["k" + i] = i; o.name = "m" + i; many.push(o) }
for (var j = 0; j < 4; j++) for (var i = 0; i < many.length; i++) gn(many[i]);
function at(...os) {
	var first;
	for (var j = 0; j < 60; j++) {
		var now = os.map(o => String(gn(o))).join();
		if (first === undefined) first = now;
		if (now !== first) return "turn " + j + ": " + now + ", the first " + first;
	}
	return first;
}
var f = function f(a) {}, g = () => 1, own = { name: "own" }, bare = { q: 1 };
`

// TestFunctionNameAtMegamorphicSite reads names at a site that has given up,
// where a function's is looked for after the realm's shared cache and the
// object's own table have been asked: a function that answers its name
// itself among functions that do not, and among objects whose name the cache
// holds under layouts near a function's.
func TestFunctionNameAtMegamorphicSite(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, src, want string }{
		{"functions", `at(f, gn, class C {}, Object.keys, f)`, "f,gn,C,keys,f"},
		{"deleted", `delete f.name; at(f, function h() {}, f)`, ",h,"},
		{"deleted, Function.prototype's changed", `delete f.name; Object.defineProperty(Function.prototype, "name", { value: "P" }); at(f, gn, f)`, "P,gn,P"},
		{"deleted between reads", `var was = at(f, gn); delete f.name; was + " " + at(f, gn)`, "f,gn ,gn"},
		{"value", `Object.defineProperty(f, "name", { value: "v" }); at(f, gn, f)`, "v,gn,v"},
		{"accessor", `Object.defineProperty(f, "name", { get() { return this === f ? "own" : "sub" } }); at(f, gn, Object.create(f))`, "own,gn,sub"},
		{"a static method", `class A { static name() {} } class B {} String(typeof gn(A)) + " " + at(B, gn) + " " + (gn(A) === A.name)`, "function B,gn true"},
		{"a static name", `class A { static name = "s" } class B {} at(A, B, A)`, "s,B,s"},
		{"with objects of a name", `at(own, f, own, many[3], f, bare)`, "own,f,own,m3,f,undefined"},
		{"with a dictionary", `var d = { name: "d" }; for (var i = 0; i < 2000; i++) d["x" + i] = i; for (var i = 0; i < 1500; i++) delete d["x" + i]; at(d, f, d)`, "d,f,d"},
		// An object whose name is Function.prototype's has a function's
		// prototype and, with no key, its layout's keys: neither's answer
		// is the other's, whichever the site meets first.
		{"an object made on Function.prototype", `var o = Object.create(Function.prototype), p = Object.setPrototypeOf({}, Function.prototype); at(o, g, p, f, o)`, ",g,,f,"},
		{"a function, then such an object", `var o = Object.create(Function.prototype); at(g) + " " + at(g, o, g)`, "g g,,g"},
		{"such an object, Function.prototype's changed", `Object.defineProperty(Function.prototype, "name", { value: "P" }); var o = Object.create(Function.prototype); at(o, g, o)`, "P,g,P"},
		{"an object made on a function", `at(Object.create(f), f, Object.create(g), g)`, "f,f,g,g"},
		{"no prototype", `Object.setPrototypeOf(f, null); at(f, gn) + " " + (delete f.name, at(f, gn))`, "f,gn undefined,gn"},
		{"a bound function", `at(f.bind(), f, f.bind())`, "bound f,f,bound f"},
	} {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/native=%v", c.name, native), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, nativeConfig(native))
				if _, err := r.Run(compileForTest(t, funcNameMega)); err != nil {
					t.Fatal(err)
				}
				cl := r.objFn(globalObject(r, "gn")).closure
				if !slices.ContainsFunc(cl.ic, func(ic propCache) bool { return ic.fills >= maxCacheFills }) {
					t.Fatal("the site has not given up")
				}
				if got := funcNameEval(t, r, c.src); got != c.want {
					t.Errorf("%q, want %q", got, c.want)
				}
			})
		}
	}
}

// funcNameAll is what the "every kind" case answers.
func funcNameAll() string {
	var b strings.Builder
	for i, c := range funcNameWant {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%s/%d/%s", c.name, c.length, c.name)
	}
	return b.String()
}

// TestDeletedNameHasItsOwnLayout deletes the first keys a function made
// properties of, which had taken its layout back to the one it began with
// -- that of the functions that answer for those keys themselves, whose
// sites would have read the deleted ones out of it.
func TestDeletedNameHasItsOwnLayout(t *testing.T) {
	t.Parallel()
	r := funcNameRuntime(t, Config{}, `
var fresh = () => 1, b = plain.bind(null), c = plain.bind(null);
delete b.name; delete b.length; delete c.length; delete c.name;`)
	defer r.Close()
	obj := func(name string) Object { return r.objGetOwn(r.global, r.atoms.intern(name)).value().Object() }
	for _, name := range []string{"b", "c"} {
		o := obj(name)
		if !r.objFn(o).propsMaterialized {
			t.Fatalf("%s answers for its name itself", name)
		}
		if r.objShape(o) == r.objShape(obj("fresh")) {
			t.Errorf("%s, its name deleted, has the layout of a function that has none yet", name)
		}
	}
}

// TestFunctionNameMetered holds that the memory limit's measure counts what
// a name takes: its text, where a script made it for the function, and the
// string made of it at its first read, once however many functions of the
// template have it.
func TestFunctionNameMetered(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{MemoryLimit: 1 << 30})
	defer r.Close()
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(`function make() { return function aNameOfThirtyTwoBytesOrMoreForIt() {} }
var fs = [], names = 0, long = "x".repeat(1 << 20), getter, o = {};
for (var i = 0; i < 100; i++) fs.push(make());
o[long] = 1;`)
	measure := func(src string) int64 {
		t.Helper()
		run("var warm" + fmt.Sprint(len(src)))
		before := r.meter.walk(r)
		run(src)
		return r.meter.walk(r) - before
	}
	made := measure(`for (var i = 0; i < 100; i++) names += fs[i].name.length`)
	if min := int64(unsafe.Sizeof(heap.StringHeader{})); made < min || made > 40*min {
		t.Errorf("a name read of 100 functions of one template: %d bytes counted, want one string's (%d at least)", made, min)
	}
	if got := measure(`getter = Object.getOwnPropertyDescriptor({ get [long]() { return 1 } }, long).get`); got < 1<<20 {
		t.Errorf("a getter named after a key of a megabyte: %d bytes counted", got)
	}
	if got := measure(`names += getter.name.length`); got < 0 {
		t.Errorf("the getter's name read: %d bytes counted, fewer than unread", got)
	}
}

// TestEmptyNameReadInStack has a built-in whose name is empty -- a promise's
// resolving function -- call script, before and after its name is read and
// so made a string: the script sees the same stack.
func TestEmptyNameReadInStack(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		r := funcNameRuntime(t, nativeConfig(native), `
function stackIn(read) {
	var stack;
	new Promise(function (resolve) {
		if (read && nameOf(resolve, 3) !== "") throw "named";
		resolve({ get then() { stack = new Error("e").stack } });
	});
	return stack.replace(/:\d+:\d+/g, "");
}`)
		plain, read := funcNameEval(t, r, `stackIn(false)`), funcNameEval(t, r, `stackIn(true)`)
		if plain != read || !strings.Contains(plain, "stackIn") {
			t.Errorf("native=%v: the stack was\n%s\nand once the name is read\n%s", native, plain, read)
		}
		r.Close()
	}
}

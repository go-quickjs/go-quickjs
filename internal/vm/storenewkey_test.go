package vm

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// wantLines compares got, of n lines, with the n of testdata/NAME.want from
// the line from on.
func wantLines(t *testing.T, name, by, got string, from, n int) {
	t.Helper()
	all, err := os.ReadFile("testdata/" + name + ".want")
	if err != nil {
		t.Fatal(err)
	}
	split := func(s string) []string {
		return strings.Split(strings.TrimSuffix(strings.ReplaceAll(s, "\r\n", "\n"), "\n"), "\n")
	}
	want, lines := split(string(all)), split(got)
	if len(lines) != n || len(want) < from+n {
		t.Fatalf("%s: %d lines, want %d from line %d of %d", by, len(lines), n, from, len(want))
	}
	for i, l := range lines {
		if l != want[from+i] {
			t.Errorf("%s:\n got %s\nwant %s", by, l, want[from+i])
		}
	}
}

// A key an object has not is stored as Node stores it, whatever lies on the
// object's prototypes, in small tables and in large ones, deleted, read-only,
// with a setter or behind a proxy: by setProp, as Reflect.set has it, and by
// setPropCached at a strict site of a cache that is new and of one that has
// given up, where an object that keeps its prototype in its table is given
// the key without setProp. testdata/store_new_key.want has Reflect.set's lines
// and then the strict site's.
func TestStoreNewKey(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("testdata/store_new_key.js")
	if err != nil {
		t.Fatal(err)
	}
	const makers, ways = 31, 9
	for _, c := range []struct {
		by    string
		fills int // the cache's, or -1 for none
		from  int
	}{{"setProp", -1, 0}, {"new", 0, makers * ways}, {"given up", maxCacheFills, makers * ways}} {
		t.Run(c.by, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{})
			if _, err := r.Run(compileForTest(t, string(src))); err != nil {
				t.Fatal(err)
			}
			r.objSetOwnRaw(r.global, r.atoms.intern("put"), r.NewFunction("put", 3, func(r *Runtime, _ Value, args []Value) (Value, error) {
				key, err := r.toPropertyKey(args[1])
				if err != nil {
					return Undefined, err
				}
				if c.fills < 0 {
					did, err := r.setProp(args[0].Object(), key, args[2], args[0], false)
					return Bool(did), err
				}
				return Bool(true), r.setPropCached(&propCache{shape: noShape, fills: uint8(c.fills)}, args[0].Object(), key, args[2], true)
			}), propDefault)
			v, err := r.Run(compileForTest(t, `var out = "";
				for (const m in makers) for (const w in ways) {
					out += m + " " + w + ":";
					for (const k of keys) out += " " + store(put, m, w, k).replace(/ /g, "_");
					out += "\n";
				}
				out`))
			if err != nil {
				t.Fatal(err)
			}
			wantLines(t, "store_new_key", c.by, r.strGo(v.String()), c.from, makers*ways)
		})
	}
}

// A class's parent is asked for its prototype once, by the class's own look or,
// where the parent is no function with one in its table, by the general way:
// testdata/class_link.want has what each parent of testdata/class_link.js
// says to three classes made of one expression, and as the new.target of three
// constructions, as Node has it.
func TestClassLink(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("testdata/class_link.js")
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, string(src)+`
		var out = "";
		for (const n in parents) {
			const p = parents[n]();
			for (let i = 0; i < 3; i++) out += n + " " + link(n, p) + "\n";
			for (let i = 0; i < 3; i++) out += n + " target " + target(p) + "\n";
		}
		out`))
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, "class_link", "link", r.strGo(v.String()), 0, 150)
}

// The objects Object.create makes on a prototype start from one layout, which
// newObj's of the same prototype have too: the first where the prototype has a
// layout of its own, and the second where it had none, whose first keeps the
// prototype in its table.
func TestCreatedLayouts(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	sc := r.openHeld()
	defer r.closeHeld(sc)
	hold := func(o Object) Object {
		r.heap.PinValue(Obj(o).HeapValue())
		return o
	}
	for _, own := range []bool{true, false} {
		p := hold(r.newObj(r.proto.object, ClassObject))
		r.objSetOwnRaw(p, atomName, Int(1), propDefault)
		if own {
			r.ownLayout(p)
		}
		if first := hold(r.newCreated(p)); !own {
			if r.objFlags(first)&objPolyProto == 0 || r.objProto(first) != p {
				t.Errorf("the first object of a shared layout's prototype has not its prototype in its table")
			}
			first = hold(r.newCreated(p))
			if r.objFlags(first)&objPolyProto != 0 {
				t.Errorf("the second object has its prototype in its table")
			}
		} else if s := r.objShape(first); s.unique || s != r.objShape(hold(r.newObj(p, ClassObject))) {
			t.Errorf("the first object of a prototype of a layout of its own has one no other shares")
		}
		a, b, c := hold(r.newCreated(p)), hold(r.newCreated(p)), hold(r.newObj(p, ClassObject))
		if s := r.objShape(a); s.unique || s != r.objShape(b) || s != r.objShape(c) || s.proto != p {
			t.Errorf("own layout %v: three objects of one prototype have not one layout", own)
		}
		if n := r.objValc(a); n != 0 {
			t.Errorf("own layout %v: an object no other of whose prototype was given a property has room for %d", own, n)
		}
		// The room one of them came to need is what the next is made with.
		for i := range 5 {
			r.objSetOwnRaw(a, r.atoms.intern("k"+strconv.Itoa(i)), Int(i), propDefault)
		}
		if n := r.objValc(hold(r.newCreated(p))); n < 5 {
			t.Errorf("own layout %v: an object made after one of five properties has room for %d", own, n)
		}
	}
}

// Objects of nine keys given one prototype after they were built share a
// layout from the second on, with the index a table of nine has.
func TestGivenPrototypeLayouts(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, `
		var up = { up: 1 };
		Array.from({ length: 4 }, (_, i) => {
			const o = { a: i, b: 1, c: 2, d: 3, e: 4, f: 5, g: 6, h: 7, i: 8 };
			return Object.setPrototypeOf(o, up);
		})`))
	if err != nil {
		t.Fatal(err)
	}
	o := r.objElems(v.Object())
	s := r.objShape(o[1].Object())
	if s.unique || s.index == nil || int(s.n) != 9 || r.objProto(o[1].Object()) == r.proto.object {
		t.Errorf("the second object: unique %v, index %v, %d keys", s.unique, s.index != nil, s.n)
	}
	for i := 2; i < len(o); i++ {
		if r.objShape(o[i].Object()) != s {
			t.Errorf("object %d has a layout of its own", i)
		}
	}
}

// A typed array whose length was read is asked its new prototype for it once
// it is given one.
func TestTypedLengthOfAGivenPrototype(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		r := newTestRuntime(t, Config{JIT: jit})
		v, err := r.Run(compileForTest(t, `
			function sum(a) { var s = 0; for (var i = 0; i < 300; i++) s += a.length; return s / 300 }
			var a = new Uint8Array(5), b = new Uint8Array(6), out = [];
			for (var i = 0; i < 200; i++) out[0] = sum(a) + sum(b);
			Object.setPrototypeOf(a, { length: 7 });
			out.push(a.length, sum(a), sum(b));
			Object.setPrototypeOf(a, { __proto__: Uint8Array.prototype });
			out.push(a.length, sum(a));
			Object.setPrototypeOf(a, null);
			out.push(a.length, sum(a));
			out.join()`))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := r.strGo(v.String()), "11,7,7,6,5,5,,NaN"; got != want {
			t.Errorf("JIT %v: got %s, want %s", jit, got, want)
		}
	}
}

// Once code relies on Array.prototype's chain having no elements, a store past
// an array's end does not look there: until Array.prototype is given another
// prototype, whose setter of an index the store then runs.
func TestElementsOfAGivenPrototype(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	watched := func() bool { return r.objFlags(r.proto.array)&objElemsWatched != 0 }
	run := func(src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	run(`function work(n) {
			var s = 0;
			for (var i = 0; i < n; i++) {
				var a = [0, 1, 2];
				a.push(i);
				a[4] = i;
				s += a.length;
			}
			return s;
		}
		for (var j = 0; j < 2000; j++) work(20); ""`)
	if jitBuilt && !watched() {
		t.Error("no code relies on the chain having no elements")
	}
	const store = "(() => { var a = [0], o = {}; Reflect.set(a, 9, 'v'); a.length = 1; o[9] = 1; a[9] = 'w'; return [seen, a.length, Reflect.set([], 9, 'x')].join() })()"
	if got, want := run("var seen = ''; "+store), ",10,true"; got != want {
		t.Errorf("before: %s, want %s", got, want)
	}
	run("Object.setPrototypeOf(Array.prototype, { __proto__: Object.prototype, set 9(v) { seen += v } }); ''")
	if watched() {
		t.Error("Array.prototype, of another prototype, still says that its chain has no elements")
	}
	if got, want := run(store), "vw,1,true"; got != want {
		t.Errorf("after: %s, want %s", got, want)
	}
}

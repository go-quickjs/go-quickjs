package vm

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// getProp walks the prototypes itself while their names are in small tables,
// and leaves the rest to getPropFrom at the first object that is anything
// else: each of testdata/getprop_walk.js's keys is read of each of its
// objects, made anew for each read, by both, by the expression, and by a
// getter that is the expression, called from Go (leafCall). All four answer as
// getprop_walk.want has it, which is Node's but for the caller of a sloppy
// function on a prototype of the script's: the function has an accessor of its
// own for it here, which throws of a prototype's reader.
func TestGetPropWalk(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("testdata/getprop_walk.js")
	if err != nil {
		t.Fatal(err)
	}
	all, err := os.ReadFile("testdata/getprop_walk.want")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(all), "\r\n", "\n")), "\n")
	r := newTestRuntime(t, Config{})
	run := func(src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	def := func(name string, read func(o Object, key Atom, receiver Value) (Value, error)) {
		r.objSetOwnRaw(r.global, r.atoms.intern(name), r.NewFunction(name, 2, func(r *Runtime, _ Value, args []Value) (Value, error) {
			key, err := r.toPropertyKey(args[1])
			if err != nil {
				return Undefined, err
			}
			return read(args[0].Object(), key, args[0])
		}), propDefault)
	}
	run(string(src) + "; ''")
	def("walk", r.getProp)
	def("from", r.getPropFrom)
	run("var expression = (o, k) => o[k]; ''")
	run(`var bodies = { __proto__: null,
			get a() { return this.a },
			get b() { return this.b },
			get c() { return this.c },
			get k7() { return this.k7 },
			get length() { return this.length },
			get name() { return this.name },
			get prototype() { return this.prototype },
			get caller() { return this.caller },
			get constructor() { return this.constructor },
			get toString() { return this.toString },
			get size() { return this.size } };
		var leaf = (o, k) => k in bodies ? Reflect.get(bodies, k, o) : o[k]; ""`)
	for _, by := range []string{"walk", "from", "expression", "leaf"} {
		got := strings.Split(strings.TrimSpace(run(`var out = "";
			for (const m in makers) for (const w in ways) {
				out += m + " " + w + ":";
				for (const k of keys) out += " " + read(`+by+`, m, w, k).replace(/ /g, "_");
				out += "\n";
			}
			out`)), "\n")
		if len(got) != len(want) {
			t.Fatalf("%s: %d lines, want %d", by, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s:\n got %s\nwant %s", by, got[i], want[i])
			}
		}
	}

	// A private name is no key a script can ask for, and none getProp finds,
	// whether the table that has it has an index or none.
	for _, of := range []string{"one = new priv; one", "one = makers.largePrivate(); one"} {
		v, err := r.Run(compileForTest(t, "var "+of))
		if err != nil {
			t.Fatal(err)
		}
		o, n := v.Object(), 0
		for _, k := range r.objKeys(o) {
			if k.flags&propPrivate == 0 {
				continue
			}
			n++
			if v, err := r.getProp(o, k.key, Obj(o)); err != nil || v != Undefined {
				t.Errorf("%s: a private name reads as %v (%v), want undefined", of, v, err)
			}
		}
		if n != 1 {
			t.Errorf("%s: %d private names, want 1", of, n)
		}
	}
}

// Each class of objects is said here to have its names in its table and nowhere
// else (table), but for length, name, prototype and caller (four), or to answer
// a name in a way of its own (own), as getExoticNamed, a proxy's trap and a
// module's deferred evaluation do. getProp walks through the first two by
// itself. A class added to vm_object.go fails this until it is said of it too.
func TestGetPropWalkClasses(t *testing.T) {
	t.Parallel()
	const table, four, own = "table", "four", "own"
	said := map[string]string{
		"ClassObject": table, "ClassArray": four, "ClassFunction": four, "ClassError": table,
		// An arguments object's own are its indices, which the walk never asks for.
		"ClassArguments":      table,
		"ClassBooleanWrapper": table, "ClassNumberWrapper": table, "ClassStringWrapper": four,
		"ClassSymbolWrapper": table, "ClassBigIntWrapper": table, "ClassDate": table, "ClassRegExp": table,
		"ClassMap": table, "ClassSet": table, "ClassWeakMap": table, "ClassWeakSet": table,
		"ClassIteratorHelper": table, "ClassIteratorWrap": table, "ClassWeakRef": table,
		"ClassFinalizationRegistry": table, "ClassPromise": table, "ClassGenerator": table,
		"ClassAsyncGenerator": table, "ClassArrayBuffer": table, "ClassDataView": table,
		// Names that are numbers, "1.5" and "-0", and length.
		"ClassTypedArray": own,
		"ClassProxy":      own, "ClassIterator": table, "ClassMathObject": table,
		"ClassModuleNamespace": own, "ClassJSONObject": table, "ClassCursor": table,
	}
	f, err := parser.ParseFile(token.NewFileSet(), "vm_object.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST || g.Specs[0].(*ast.ValueSpec).Names[0].Name != "ClassObject" {
			continue
		}
		for _, s := range g.Specs {
			names = append(names, s.(*ast.ValueSpec).Names[0].Name)
		}
	}
	if len(names) != len(said) {
		t.Errorf("vm_object.go has %d classes, and this test speaks of %d", len(names), len(said))
	}
	for c, name := range names {
		var is string
		switch walks, alone := uint64(classesOfTables)>>c&1 != 0, uint64(classesOfTablesAlone)>>c&1 != 0; {
		case walks && alone:
			is = table
		case walks:
			is = four
		case !alone:
			is = own
		}
		if is != said[name] {
			t.Errorf("getProp has %s down as %q, this test as %q", name, is, said[name])
		}
	}
}

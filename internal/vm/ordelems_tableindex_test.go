package vm

import "testing"

// An index key is in an ordinary object's table, not its record, when it
// is given other attributes or an accessor, when the object keeps no
// record, or when the object is frozen or sealed -- not when it is only
// made not extensible, its plain index staying in its record. A store of
// an index the record lacks asks the layout whether its table may have one
// before it looks there (mayHaveIndex). Each way, with objects alike
// so that their layouts are shared, is asked of the layout, and its stores
// -- plain, strict, keyed -- do what the table's key says: a read-only
// index keeps its value and throws in strict code, a setter runs, a
// writable index is written in place, and a new index is added beside it,
// each answer Node's. TestJITTableIndexKeysAsked runs them natively.
func TestTableIndexKeysAsked(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	tableIndexCases(t, r)
}

const tableIndexSetup = `
		function mk(way, i) {
			var o;
			switch (way) {
			case "readonly": o = {a: i}; Object.defineProperty(o, 1, {value: "ro", writable: false, enumerable: true, configurable: true}); break;
			case "hidden": o = {a: i}; Object.defineProperty(o, 1, {value: "h", writable: true, enumerable: false, configurable: true}); break;
			case "accessor": o = {a: i, log: []}; Object.defineProperty(o, 1, {get() { return "g" }, set(v) { this.log.push(v) }, enumerable: true, configurable: true}); break;
			case "literal": o = {a: i, log: [], get 1() { return "g" }, set 1(v) { this.log.push(v) }}; break;
			case "frozen": o = {a: i}; o[1] = "f"; Object.freeze(o); break;
			case "sealed": o = {a: i}; o[1] = "s"; Object.seal(o); break;
			case "nonext": o = {a: i}; o[1] = "n"; Object.preventExtensions(o); break;
			case "error": o = new Error("e"); o[1] = "e1"; break;
			case "made": o = Object.create(null, {1: {value: "m", writable: true, enumerable: true, configurable: true}}); o.a = i; break;
			}
			return o;
		}
		var ways = ["readonly", "hidden", "accessor", "literal", "frozen", "sealed", "nonext", "error", "made"];
		function store(o, k, v) { o[k] = v }
		function strictStore(o, k, v) { "use strict"; try { o[k] = v; return "ok" } catch (e) { return e.constructor.name } }
		function run(way) {
			var out = [];
			for (var n = 0; n < 60; n++) {
				var o = mk(way, n);
				store(o, 1, "x"); store(o, 2, "y");
				var s = strictStore(o, 1, "z");
				if (n == 59) out.push(String(o[1]), String(o[2]), s, o.log ? o.log.join("/") : "-", Object.keys(o).join());
			}
			return out.join(" ");
		}
		var objs = {}; for (var w of ways) objs[w] = [mk(w, 0), mk(w, 1)];`

var tableIndexWant = map[string]string{
	"readonly": "ro y TypeError - 1,2,a",
	"hidden":   "z y ok - 2,a",
	"accessor": "g y ok x/z 1,2,a,log",
	"literal":  "g y ok x/z 1,2,a,log",
	"frozen":   "f undefined TypeError - 1,a",
	"sealed":   "z undefined ok - 1,a",
	"nonext":   "z undefined ok - 1,a",
	"error":    "z y ok - 1,2",
	"made":     "z y ok - 1,2,a",
}

// tableIndexCases runs TestTableIndexKeysAsked's cases in r.
func tableIndexCases(t *testing.T, r *Runtime) {
	t.Helper()
	if _, err := r.Run(compileForTest(t, tableIndexSetup)); err != nil {
		t.Fatal(err)
	}
	objs := globalObject(r, "objs")
	for way, w := range tableIndexWant {
		for _, v := range r.objElems(r.objGetOwn(objs, r.atoms.intern(way)).value().Object()) {
			if o := v.Object(); way != "nonext" && !r.objShape(o).mayHaveIndex() {
				t.Errorf("%s: the layout says its table has no index", way)
			}
		}
		v, err := r.Run(compileForTest(t, `run("`+way+`")`))
		if err != nil {
			t.Fatalf("%s: %v", way, err)
		}
		if got := r.strGo(v.String()); got != w {
			t.Errorf("%s: got %q, want %q", way, got, w)
		}
	}
	// A read can meet the same index in a record, in a descriptor or
	// through a proxy. Each change must be visible at the same site.
	v, err := r.Run(compileForTest(t, `
		(function () {
			function read(o, i) { return o[i] }
			let p = {3: 7, 100000: 11}, o = Object.create(p), out = [], hits = 0
			o.x = 19
			for (let n = 0; n < 2000; n++) {
				if (read(o, n & 1 ? 3 : 100000) !== (n & 1 ? 7 : 11)) throw Error("inherited")
			}
			Object.defineProperty(o, 3, {value: 13, configurable: true})
			out.push(read(o, 3))
			delete o[3]
			out.push(read(o, 3))
			Object.defineProperty(p, 3, {get() { hits++; return this.x }, configurable: true})
			out.push(read(o, 3), hits)
			delete p[3]
			out.push(read(o, 3) === undefined)
			Object.setPrototypeOf(p, [,,,23])
			out.push(read(o, 3))
			Object.setPrototypeOf(p, new Proxy({}, {get(t, k, recv) { hits++; return recv === o && k === "3" }}))
			out.push(read(o, 3), hits)
			return out.join(",")
		})()
	`))
	if err != nil || !v.IsString() || r.strGo(v.String()) != "13,7,19,1,true,23,true,2" {
		t.Fatalf("indexed prototype read: %v, %v", v, err)
	}
}

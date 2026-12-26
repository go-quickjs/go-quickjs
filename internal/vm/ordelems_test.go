package vm

import (
	"fmt"
	"runtime"
	"slices"
	"testing"
	"unsafe"
)

// An ordinary object keeps its plain index keys in a record of its own
// (ordelems.go), and the rest of them -- given attributes, an accessor, or
// too large for an atom -- in its table: each case reads, writes, deletes,
// lists, copies, freezes and parses such objects, with the native handlers
// and the Go table.
func TestOrdinaryIndexKeys(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`var o = {b: 1}; o[2] = "x"; o[0] = "y"; o.a = 2; JSON.stringify([Object.keys(o), o[0], o[2], o[1], 2 in o, 1 in o, o.hasOwnProperty(0), o.hasOwnProperty("2")])`, `[["0","2","b","a"],"y","x",null,true,false,true,true]`},
		{`var o = {}; o[5] = 1; delete o[5]; o[3] = 2; JSON.stringify([Object.keys(o), 5 in o, o[3]])`, `[["3"],false,2]`},
		{`var o = {}; for (var i = 0; i < 5; i++) o[i * 2000] = i; o[1] = "a"; JSON.stringify([Object.keys(o), o[4000], o[1], o[3]])`, `[["0","1","2000","4000","6000","8000"],2,"a",null]`},
		{`var o = {}; o[0] = 1; o[100000] = 2; delete o[100000]; for (var i = 1; i < 20; i++) o[i] = i; JSON.stringify([Object.keys(o).length, o[19], o[100000]])`, `[20,19,null]`},
		{`var o = {x: 1}; o[3] = 3; o[1] = 1; Object.defineProperty(o, 2, {value: 2, enumerable: false, writable: true, configurable: true}); o[0] = 0; JSON.stringify([Object.keys(o), Object.getOwnPropertyNames(o), Reflect.ownKeys(o)])`, `[["0","1","3","x"],["0","1","2","3","x"],["0","1","2","3","x"]]`},
		{`var o = {}; o[1] = 1; Object.defineProperty(o, 1, {writable: false}); o[1] = 5; JSON.stringify([o[1], Object.getOwnPropertyDescriptor(o, 1)])`, `[1,{"value":1,"writable":false,"enumerable":true,"configurable":true}]`},
		{`"use strict"; var o = {}; o[1] = 1; Object.defineProperty(o, 1, {writable: false}); var e; try { o[1] = 5 } catch (x) { e = x.constructor.name } JSON.stringify([o[1], e])`, `[1,"TypeError"]`},
		{`var o = {}; o[4] = 4; var log = []; Object.defineProperty(o, 4, {get() { log.push("g"); return 44 }, configurable: true}); var v = o[4]; delete o[4]; JSON.stringify([v, log, 4 in o])`, `[44,["g"],false]`},
		{`var o = {a: 1}; o[0] = "z"; o[7] = "q"; Object.freeze(o); o[0] = "w"; o[9] = 9; JSON.stringify([Object.isFrozen(o), o[0], 9 in o, Object.getOwnPropertyDescriptor(o, 7)])`, `[true,"z",false,{"value":"q","writable":false,"enumerable":true,"configurable":false}]`},
		{`var o = {}; o[0] = 1; Object.seal(o); o[0] = 2; delete o[0]; o[1] = 1; JSON.stringify([Object.isSealed(o), o[0], 1 in o])`, `[true,2,false]`},
		{`var o = {}; o[0] = 1; Object.preventExtensions(o); o[0] = 2; o[1] = 1; delete o[0]; o[0] = 3; JSON.stringify([o[0], 1 in o, Object.isExtensible(o)])`, `[null,false,false]`},
		{`var o = {b: 1, 3: 3, a: 2, 1: 1}; var ks = []; for (var k in o) ks.push(k); JSON.stringify(ks)`, `["1","3","b","a"]`},
		{`var p = {}; p[1] = "p1"; p[2] = "p2"; var o = Object.create(p); o[2] = "o2"; o.n = 1; var ks = []; for (var k in o) ks.push(k); JSON.stringify([ks, o[1], o[2]])`, `[["2","n","1"],"p1","o2"]`},
		{`var p = {}; p[1] = 1; var o = Object.create(p); o[0] = 0; p[3] = 3; var ks = []; for (var k in o) ks.push(k); JSON.stringify(ks)`, `["0","1","3"]`},
		{`var o = {a: 1, 2: "two", 0: "zero"}; JSON.stringify([JSON.stringify(o), JSON.parse('{"1":1,"b":2,"0":0,"1":"again"}')])`, `["{\"0\":\"zero\",\"2\":\"two\",\"a\":1}",{"0":0,"1":"again","b":2}]`},
		{`var o = JSON.parse('{"9":9,"x":1,"3":3}'); o[5] = 5; JSON.stringify([Object.keys(o), o[9], o.x])`, `[["3","5","9","x"],9,1]`},
		{`var o = {z: 0}; o[1] = 1; o[0] = 0; var s = {...o}; var t = Object.assign({}, o); var {1: one, ...rest} = o; JSON.stringify([s, t, one, rest, Object.entries(o), Object.values(o)])`, `[{"0":0,"1":1,"z":0},{"0":0,"1":1,"z":0},1,{"0":0,"z":0},[["0",0],["1",1],["z",0]],[0,1,0]]`},
		{`var o = {}; o[2147483648] = "big"; o[2147483647] = "max"; o[1] = 1; JSON.stringify([Object.keys(o), o[2147483648], o["2147483647"]])`, `[["1","2147483647","2147483648"],"big","max"]`},
		{`var o = {}; o["01"] = 1; o["1"] = 2; o[-1] = 3; o[1.5] = 4; JSON.stringify([Object.keys(o), o[1], o["01"]])`, `[["1","01","-1","1.5"],2,1]`},
		{`var g = Object.groupBy([1, 2, 3, 4], x => x % 2); JSON.stringify([Object.keys(g), g[1], g[0]])`, `[["0","1"],[1,3],[2,4]]`},
		{`var o = {}; var set = 0; Object.defineProperty(Object.prototype, 77, {set(v) { set = v }, configurable: true}); o[77] = 5; var r = [set, o.hasOwnProperty(77)]; delete Object.prototype[77]; o[77] = 6; r.push(o[77], o.hasOwnProperty(77)); JSON.stringify(r)`, `[5,false,6,true]`},
		{`Object.prototype[3] = "proto"; var o = {}; var a = []; var r = [o[3], a[3], 3 in o]; delete Object.prototype[3]; r.push(o[3], 3 in o); JSON.stringify(r)`, `["proto","proto",true,null,false]`},
		{`var o = {0: "a", 1: "b", length: 2}; JSON.stringify([Array.prototype.join.call(o, "-"), Array.from(o), Array.prototype.push.call(o, "c"), o[2], o.length])`, `["a-b",["a","b"],3,"c",3]`},
		{`var a = {}, b = {}; a.x = 1; a[0] = 1; b.x = 2; b[9] = 2; b[1000000] = 3; JSON.stringify([Object.keys(a), Object.keys(b)])`, `[["0","x"],["9","1000000","x"]]`},
		{`var o = {}; for (var i = 0; i < 3000; i += 3) o[i] = i; var n = 0, s = 0; for (var k in o) { n++; s += o[k] } JSON.stringify([n, s, Object.keys(o).length])`, `[1000,1498500,1000]`},
		{`var o = {}; o[0] = 1; o[1] = 2; var ks = []; for (var k in o) { ks.push(k); delete o[1] } JSON.stringify(ks)`, `["0"]`},
		{`var o = {}; o[1] = 1; o.a = 1; var r = []; for (var j = 0; j < 2; j++) { for (var k in o) r.push(k); o[0] = 0 } JSON.stringify(r)`, `["1","a","0","1","a"]`},
		{`var o = {0: 0, 1: 1, 2: 2, x: 1}; var r = []; for (var k in o) { r.push(k); if (k === "0") { delete o[2]; o[5] = 5 } } JSON.stringify(r)`, `["0","1","x"]`},
		{`var o = {0: 0, 1: 1, 2: 2}; var r = []; for (var k in o) { r.push(k); if (k === "0") Object.defineProperty(o, 2, {writable: false}) } JSON.stringify(r)`, `["0","1","2"]`},
		{`var o = {}; o[0] = 0; o[5000] = 1; o.b = 2; var r = []; for (var k in o) { r.push(k); delete o[5000] } JSON.stringify(r)`, `["0","b"]`},
		{`var o = {1: 1}; var a = Object.keys(o); o[0] = 0; var b = Object.keys(o); delete o[1]; var c = Object.keys(o); JSON.stringify([a, b, c])`, `[["1"],["0","1"],["0"]]`},
		{`var o = {0: 0, 1: 1, b: 2}; var r = []; for (var k in o) { r.push(k); if (k === "0") delete o.b } JSON.stringify(r)`, `["0","1"]`},
		{`var o = {b: 1, 2: "x", a: 2, 0: "y"}; var c = {...o}; c[5] = 5; JSON.stringify([Object.keys(c), c[0], c[2], Object.keys(o)])`, `[["0","2","5","b","a"],"y","x",["0","2","b","a"]]`},
		{`var o = {a: 1}; o[3] = 3; var t = {9: 9}; var c = {...t, ...o}; JSON.stringify([Object.keys(c), Object.values(c)])`, `[["3","9","a"],[3,9,1]]`},
		{`var o = {a: 1, 1: "one", 0: "zero"}; var log = []; var t = {set 0(v) { log.push("s0:" + v); delete o[1] }}; Object.assign(t, o); JSON.stringify([log, Object.keys(t), t[1], t.a])`, `[["s0:zero"],["0","a"],null,1]`},
		{`var o = {z: 1, 10: "ten", 2: "two"}; JSON.stringify([Object.values(o), Object.entries(o)])`, `[["two","ten",1],[["2","two"],["10","ten"],["z",1]]]`},
		{`var o = {a: 1, 0: "x", 1: "y", b: 2}; var {1: one, a, ...rest} = o; JSON.stringify([one, a, rest, Object.keys(rest)])`, `["y",1,{"0":"x","b":2},["0","b"]]`},
		{`var o = {name: "n", 1: 1, 0: [0], 2: undefined}; o[3] = function () {}; JSON.stringify([JSON.stringify(o), JSON.stringify(o, null, 1)])`, `["{\"0\":[0],\"1\":1,\"name\":\"n\"}","{\n \"0\": [\n  0\n ],\n \"1\": 1,\n \"name\": \"n\"\n}"]`},
		{`var o = {a: 1, 0: {toJSON() { delete o[1]; return "t" }}, 1: "gone"}; Object.prototype[1] = "proto"; var s = JSON.stringify(o); delete Object.prototype[1]; s`, `{"0":"t","1":"proto","a":1}`},
		{`var v = JSON.parse('{"a":1,"2":"two","0":"zero","b":[{"1":1,"x":2}],"1000":3}'); JSON.stringify([Object.keys(v), v[2], v[0], v[1000], Object.keys(v.b[0]), JSON.stringify(v)])`, `[["0","2","1000","a","b"],"two","zero",3,["1","x"],"{\"0\":\"zero\",\"2\":\"two\",\"1000\":3,\"a\":1,\"b\":[{\"1\":1,\"x\":2}]}"]`},
		{`var v = JSON.parse('{"0":1,"0":2,"5000":3,"a":4}'); JSON.stringify([Object.keys(v), v[0], v[5000]])`, `[["0","5000","a"],2,3]`},
		{`var v = JSON.parse('{"01":1,"1":2,"4294967295":3,"2147483648":4}'); JSON.stringify(Object.keys(v))`, `["1","2147483648","01","4294967295"]`},
		{`var o = {1: 1}; o.__proto__ = null; o[2] = 2; JSON.stringify([Object.keys(o), o[1]])`, `[["1","2"],1]`},
		{`var o = {get 0() { return "g" }, 1: "v"}; JSON.stringify([o[0], o[1], Object.keys(o), Object.getOwnPropertyDescriptor(o, 0).get !== undefined])`, `["g","v",["0","1"],true]`},
		{`var o = {0: 1, 0: 2, "0": 3}; JSON.stringify([o[0], Object.keys(o)])`, `[3,["0"]]`},
		{`var o = {}; o[3] = undefined; JSON.stringify([3 in o, o.hasOwnProperty(3), Object.keys(o), o[3] === undefined])`, `[true,true,["3"],true]`},
		{`var o = {}; Object.defineProperty(o, 0, {value: 1, enumerable: true, configurable: true}); o[0] = 2; JSON.stringify([o[0], Object.getOwnPropertyDescriptor(o, 0).writable])`, `[1,false]`},
		{`var o = Object.create(null); o[5] = 1; o.x = 2; JSON.stringify([Object.keys(o), Object.getOwnPropertyNames(o), JSON.stringify(o)])`, `[["5","x"],["5","x"],"{\"5\":1,\"x\":2}"]`},
	}
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			for i, c := range cases {
				r := newTestRuntime(t, nativeConfig(native))
				v, err := r.Run(compileForTest(t, c.src))
				if err != nil {
					t.Errorf("case %d: %v", i, err)
				} else if got := v.String().Go(); got != c.want {
					t.Errorf("case %d: %s\n got %s\nwant %s", i, c.src, got, c.want)
				}
				r.Close()
			}
		})
	}
}

// Objects given the same names and other index keys, in any order, share
// their layout: the names and the key of the record of their indices. The
// record is dense while each index is no more than maxRecordGap past its
// last, a dictionary past that, and dense again once its indices fill it
// well enough; an index of other attributes is in the table.
func TestOrdinaryIndexRecord(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		var a = {x: 1}; a[0] = 1; a[1] = 2
		var b = {x: 2}; b[7] = 1; b[3] = 2; b[5000] = 3
		var c = {x: 3}; c[0] = 0; c[5000] = 1
		for (var i = 1; i < 1000; i++) c[i] = i
		var d = {x: 4}; d[2] = 2; Object.defineProperty(d, 3, {value: 3, enumerable: false})`)); err != nil {
		t.Fatal(err)
	}
	a, b, c, d := globalObject(r, "a"), globalObject(r, "b"), globalObject(r, "c"), globalObject(r, "d")
	if a.shape != b.shape || a.shape != c.shape || d.shape.parent != a.shape || a.shape.unique || a.shape.n != 2 {
		t.Fatalf("objects of one name and other indices have other layouts")
	}
	if i := recordInfoOf(a); !i.word || i.n != 2 {
		t.Errorf("a's record: %+v, want one word of 2", i)
	}
	if i := recordInfoOf(b); i.word || !i.dict || i.n != 3 {
		t.Errorf("b's record: %+v, want a dictionary of 3", i)
	}
	if i := recordInfoOf(c); i.word || i.dict || i.n != 1001 {
		t.Errorf("c's record: %+v, want dense again, of 1001", i)
	}
	if i := recordInfoOf(d); !i.word || i.n != 1 || d.findOwn(Atom(atomIndexTag|3)) < 0 {
		t.Errorf("d's index of other attributes is not in its table")
	}
}

// recordInfo is what a test asks of an object's record of its index keys.
type recordInfo struct {
	has, word, dict bool
	n, room         int
}

// recordInfoOf is o's record's recordInfo.
func recordInfoOf(o *Object) recordInfo {
	if !o.hasRecord() {
		return recordInfo{}
	}
	i := recordInfo{has: true, n: o.recCount()}
	if v := o.recordSlot(); recordWord(v) {
		i.word, i.room = true, int(o.recRoom)
	} else {
		e := (*ordElems)(v.ref)
		i.dict, i.room = e.dict != nil, cap(e.dense)
	}
	return i
}

// A record whose values are known as it is made is made to their size: a
// spread's copy (copyRecord), a record of one word of room for as many as
// it has, as a first store's record has the room of sixteen; one of an
// index past the word's, dense. A parsed object's record of one word is in
// the object's own allocation (objectWithIndices), of the room the size
// class leaves past its names: small's, of a name and the record's slot,
// is a block of five values, three of them the record's, which fill the
// 112-byte class.
func TestOrdinaryIndexRecordSized(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		var small = JSON.parse('{"1":1,"2":2,"3":3,"a":4}')
		var copy = {...small}
		var big = JSON.parse(JSON.stringify(Object.fromEntries(Array.from({length: 100}, (_, i) => [i, i]))))
		var stored = {}; stored[0] = 0`)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name    string
		word    bool
		n, room int
	}{
		{"small", true, 3, 3},
		{"copy", true, 3, 3},
		{"big", false, 100, 100},
		{"stored", true, 1, recordFirstRoom},
	} {
		if i := recordInfoOf(globalObject(r, c.name)); !i.has || i.word != c.word || i.dict || i.n != c.n || i.room != c.room {
			t.Errorf("%s's record: %+v, want of one word %v, %d values, room %d", c.name, i, c.word, c.n, c.room)
		}
	}
}

// JSON.parse's walk of a document's objects against the table it builds
// them in for a reviver: the same keys in the same order, of the same
// values, for objects of index keys before, after and among names, keys
// that only look like an index, a key twice, __proto__ and objects within
// objects, whatever object was in the same place before. And a fault in an
// object after an index is the error it is after a name.
func TestParseIndexKeysAsTable(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		var keys = ["a", "b", "0", "1", "7", "5000", "01", "-0", "1.5", "", " 1", "3d", "2147483647", "2147483648", "4294967294", "4294967295", "__proto__", "c"]
		var seed = 1, bad = [], n = 0, indexed = 0
		function rnd(k) { seed = (seed * 48271) % 2147483647; return seed % k }
		function doc(depth) {
			var k = rnd(6), s = []
			for (var i = 0; i < k; i++) {
				var v = depth > 0 && rnd(3) === 0 ? doc(depth - 1) : rnd(4) === 0 ? "[" + doc(0) + "," + rnd(9) + "]" : String(rnd(100))
				s.push(JSON.stringify(keys[rnd(keys.length)]) + ":" + v)
			}
			return "{" + s.join(",") + "}"
		}
		function show(v) {
			if (Array.isArray(v)) return "[" + v.map(show) + "]"
			if (typeof v !== "object") return String(v)
			return "{" + Reflect.ownKeys(v).map(k => {
				var d = Object.getOwnPropertyDescriptor(v, k)
				if (/^\d+$/.test(k)) indexed++
				return JSON.stringify(k) + (d.writable && d.enumerable && d.configurable) + show(d.value)
			}) + (Object.getPrototypeOf(v) === Object.prototype) + "}"
		}
		for (var i = 0; i < 3000; i++) {
			var text = "[" + [doc(2), doc(2), doc(1)] + "]"
			var a = show(JSON.parse(text)), b = show(JSON.parse(text, (k, v) => v))
			if (a !== b) bad.push(text + ": " + a + ", not " + b)
			n++
		}
		var faults = ['{K:1,}', '{K 1}', '{K:1 "b":2}', '{K:1', '{K:', '{K', '{K:1,2:3}', '{K:1,"b}', '{K:x}', '{K:1]'].map(s => ["a", "1"].map(k => {
			try { JSON.parse(s.replace("K", '"' + k + '"')); return "none" } catch (e) { return e.name + ": " + e.message }
		})).filter(p => p[0] !== p[1] || !p[0].startsWith("SyntaxError: "))
		JSON.stringify([n, indexed > 10000, bad.slice(0, 3), faults])`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := v.String().Go(), `[3000,true,[],[]]`; got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
}

// A parsed object's index keys are in its record even where the tree has a
// layout with the index in it, which a property given back its plain
// attributes leaves there; and objects parsed with the same names share
// their layout, whatever their indices are and wherever they come.
func TestParsedIndexKeysLayout(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		var t = {}
		Object.defineProperty(t, 0, {value: 1, writable: true, enumerable: false, configurable: true})
		Object.defineProperty(t, 0, {enumerable: true})
		var list = JSON.parse('[{"0":1},{"x":1,"0":2,"y":3},{"x":1,"y":3,"9":2},{"5":1,"4":1,"x":1,"y":3}]')
		var only = list[0], a = list[1], b = list[2], c = list[3]`)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"only", "a", "b", "c"} {
		o := globalObject(r, name)
		if i := recordInfoOf(o); !i.has || i.n == 0 || slices.ContainsFunc(o.shape.keys[:o.shape.n], func(k propKey) bool { return k.key.IsIndex() }) {
			t.Errorf("%s: an index is in its layout", name)
		}
	}
	if a, b, c := globalObject(r, "a"), globalObject(r, "b"), globalObject(r, "c"); a.shape != b.shape || a.shape != c.shape {
		t.Errorf("objects parsed with the same names have other layouts")
	}
}

// An object parsed with a key that begins as an index does and is none is
// made as one of other names is, wherever the last object in its place had
// another key: of the same room, and in as many bytes.
func TestParseDigitKeysRoom(t *testing.T) {
	// Serial: counts the bytes allocated.
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		function text(first, n) {
			var o = []
			for (var i = 0; i < n; i++) o.push(JSON.stringify(i === 0 ? first : "k" + i) + ":" + i)
			return "{" + o.join(",") + "}"
		}
		function doc(first, n) {
			var s = []
			for (var i = 0; i < 200; i++) s.push(i & 1 ? text(first, n) : '{"other":1}')
			return "[" + s.join(",") + "]"
		}
		var kept, last
		function parse(s) { kept = JSON.parse(s); last = kept[199] }`)); err != nil {
		t.Fatal(err)
	}
	holdCollector(t)
	// Room for each program run below in the lists of the code whose sites
	// may be let go of (idleNote), which a look swaps: a list's growth fell
	// in a run counted, or in none, by what had run before the last look.
	idle := &r.weakMapRegistry().idle
	idle.ran, idle.taken = slices.Grow(idle.ran, 128), slices.Grow(idle.taken, 128)
	measure := func(first string, n int) (room uint32, bytes uint64) {
		if _, err := r.Run(compileForTest(t, fmt.Sprintf("var s = doc(%q, %d); parse(s); parse(s)", first, n))); err != nil {
			t.Fatal(err)
		}
		again := compileForTest(t, "parse(s)")
		// The fewer of two: the bytes are the process's, and a thread the Go
		// runtime starts meanwhile takes thousands.
		for k := range 2 {
			var a, b runtime.MemStats
			runtime.ReadMemStats(&a)
			if _, err := r.Run(again); err != nil {
				t.Fatal(err)
			}
			runtime.ReadMemStats(&b)
			if n := b.TotalAlloc - a.TotalAlloc; k == 0 || n < bytes {
				bytes = n
			}
		}
		return uint32(globalObject(r, "last").valc), bytes
	}
	for n := 1; n <= 5; n++ {
		room, bytes := measure("plain", n)
		for _, first := range []string{"2024-01-01", "3d", "$id", "01", "-0"} {
			if gotRoom, got := measure(first, n); gotRoom != room || got > bytes+400 {
				t.Errorf("%d keys, the first %q: room for %d in %d bytes a document, want %d in %d", n, first, gotRoom, got, room, bytes)
			}
		}
	}
}

// TestRecordBlockSizes holds that an object made with room for its record
// takes a block of at least the room it needs and, where a Value is 16
// bytes and an object's header 32, as the blocks are made for, the
// smallest whose allocation is a size class's whole: each block is a
// class, and no class of the header and a whole number of Values between
// two blocks is left out. Elsewhere (386) the classes fall otherwise.
func TestRecordBlockSizes(t *testing.T) {
	t.Parallel()
	class := func(n uintptr) uintptr { return uintptr(cap(append([]byte(nil), make([]byte, n)...))) }
	size := func(m int) uintptr { return unsafe.Sizeof(Object{}) + uintptr(m)*unsafe.Sizeof(Value{}) }
	exact := unsafe.Sizeof(Value{}) == 16 && unsafe.Sizeof(Object{}) == 32
	for need := 2; need <= 78; need++ {
		want := need
		for exact && class(size(want)) != size(want) {
			want++
		}
		// One name, the rest the record's: the record's room, the block's
		// past the names', is then below a word's limit.
		o := newShapedRecord(nil, ClassObject, need-1, 1)
		if got := int(o.recAt) + int(o.recBlock); got < need || exact && got != want {
			t.Errorf("need %d: a block of %d values, want %d (%d bytes)", need, got, want, size(want))
		}
	}
}

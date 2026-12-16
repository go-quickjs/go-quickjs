package vm

import (
	"fmt"
	"testing"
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
	if e := a.elemRecord(); e == nil || e.dict != nil || e.n != 2 {
		t.Errorf("a's record: %+v, want dense of 2", e)
	}
	if e := b.elemRecord(); e == nil || e.dict == nil || e.n != 3 {
		t.Errorf("b's record: %+v, want a dictionary of 3", e)
	}
	if e := c.elemRecord(); e == nil || e.dict != nil || e.n != 1001 {
		t.Errorf("c's record: %+v, want dense again, of 1001", e)
	}
	if e := d.elemRecord(); e == nil || e.n != 1 || d.findOwn(Atom(atomIndexTag|3)) < 0 {
		t.Errorf("d's index of other attributes is not in its table")
	}
}

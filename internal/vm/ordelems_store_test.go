package vm

import "testing"

// A store of an index to an ordinary object finds the object's record once
// and writes the index it has, or adds one nothing else has: each case of
// the store, interpreted and through the keyed write, with its exact result
// and, where it fails in strict code, its error.
func TestRecordStoreCases(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, src, want string }{
		{"add and overwrite", `
			var o = {}
			for (var i = 0; i < 20; i++) o[i * 3] = i
			for (var i = 0; i < 20; i++) o[i * 3] += 100
			Object.keys(o).length + ":" + o[0] + "," + o[57] + "," + (1 in o)`, "20:100,119,false"},
		{"a dictionary record", `
			var o = {}
			o[5] = 1; o[5000] = 2; o[5000] = 3; o[7] = 4
			JSON.stringify(o)`, `{"5":1,"7":4,"5000":3}`},
		{"not extensible", `
			var o = {1: "a"}
			Object.preventExtensions(o)
			o[1] = "b"; o[2] = "c"
			JSON.stringify(o) + (2 in o)`, `{"1":"b"}false`},
		{"frozen, strict", `
			"use strict"
			var o = Object.freeze({1: "a"}), out = []
			try { o[1] = "b" } catch (e) { out.push(e.constructor.name) }
			try { o[2] = "c" } catch (e) { out.push(e.constructor.name) }
			out.join() + JSON.stringify(o)`, `TypeError,TypeError{"1":"a"}`},
		{"a setter up the chain", `
			var seen = []
			var p = {}
			Object.defineProperty(p, "3", { set(v) { seen.push(v) } })
			var o = Object.create(p)
			o[3] = 9; o[4] = 10
			seen.join() + "|" + JSON.stringify(o) + "|" + Object.hasOwn(o, 3)`, `9|{"4":10}|false`},
		{"an index given attributes", `
			var o = {}
			Object.defineProperty(o, "2", { value: 1, writable: false, enumerable: true, configurable: true })
			o[2] = 5; o[3] = 6
			JSON.stringify(o)`, `{"2":1,"3":6}`},
		{"keyed in a loop the JIT may compile", `
			function fill(o, n) { for (var i = 0; i < n; i++) o[i * 2] = i; return o }
			var s = 0
			for (var k = 0; k < 300; k++) { var o = fill({}, 16); o[30] = -1; s += o[30] + o[2] }
			String(s)`, "0"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			for _, jit := range []bool{false, true} {
				r := newTestRuntime(t, Config{JIT: jit})
				v, err := r.Run(compileForTest(t, c.src))
				if err != nil {
					t.Fatalf("jit %v: %v", jit, err)
				}
				if got := r.strGo(v.String()); got != c.want {
					t.Errorf("jit %v: got %s, want %s", jit, got, c.want)
				}
				r.Close()
			}
		})
	}
}

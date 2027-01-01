package vm

import (
	"fmt"
	"testing"
)

// A record of one word keeps an object's indices below 63 as a word of
// bits and their values packed, whatever order they come in: each index's
// value, the keys in ascending order, in, hasOwnProperty, for...in (with an
// index deleted or added as it walks), Object.keys, values and entries, a
// spread, Object.assign, JSON and a rest pattern -- against a model of the
// same stores, for indices given ascending, descending, at random, below
// the word's limit and across it, with deletes, interpreted and with the
// JIT. A record past the limit is an ordElems from then on.
func TestRecordOfOneWord(t *testing.T) {
	t.Parallel()
	const check = `
	function build(ops) {
		var o = {name: "n"}, m = new Map()
		for (var [op, i, v] of ops) {
			if (op === "set") { o[i] = v; m.set(i, v) } else { delete o[i]; m.delete(i) }
		}
		return [o, m]
	}
	function want(m) { return [...m.keys()].sort((a, b) => a - b) }
	function verify(ops) {
		var [o, m] = build(ops), ks = want(m), out = []
		var keys = Object.keys(o).join()
		if (keys !== ks.concat(["name"]).join()) out.push("keys " + keys)
		for (var k of ks) if (o[k] !== m.get(k) || !(k in o) || !Object.hasOwn(o, k)) out.push("index " + k)
		for (var k = 0; k < 70; k++) if (!m.has(k) && (k in o || o[k] !== undefined)) out.push("absent " + k)
		var fi = []; for (var k in o) fi.push(k)
		if (fi.join() !== keys) out.push("for-in " + fi.join())
		if (Object.values(o).join() !== ks.map(k => m.get(k)).concat(["n"]).join()) out.push("values")
		if (JSON.stringify(Object.entries(o)) !== JSON.stringify(ks.map(k => [String(k), m.get(k)]).concat([["name", "n"]]))) out.push("entries")
		var s = {...o}
		if (JSON.stringify(s) !== JSON.stringify(o) || Object.keys(s).join() !== keys) out.push("spread")
		var a = Object.assign({}, o)
		if (JSON.stringify(a) !== JSON.stringify(o)) out.push("assign")
		var j = JSON.parse(JSON.stringify(o))
		if (Object.keys(j).join() !== keys || JSON.stringify(j) !== JSON.stringify(o)) out.push("json")
		var {name, ...rest} = o
		if (Object.keys(rest).join() !== ks.join()) out.push("rest")
		// A loop that deletes the next index and adds one as it goes.
		var [o2] = build(ops), seen = []
		for (var k in o2) { seen.push(k); var n = ks[ks.indexOf(+k) + 1]; if (n !== undefined) delete o2[n]; o2[100 + seen.length] = 1 }
		var expect = []; for (var x = 0; x < ks.length; x += 2) expect.push(String(ks[x]))
		if (seen.join() !== expect.concat(["name"]).join()) out.push("for-in deleting " + seen.join())
		return out.join("; ")
	}
	function seq(list) { return list.map(i => ["set", i, "v" + i]) }
	var cases = {
		ascending: seq([0, 1, 2, 3, 5, 8, 13, 21, 34, 55, 62]),
		descending: seq([62, 50, 40, 30, 20, 10, 5, 0]),
		random: seq([17, 3, 44, 0, 61, 9, 28, 3, 50, 1]),
		thirdDense: seq(Array.from({length: 16}, (_, k) => k * 3)),
		full: seq(Array.from({length: 63}, (_, k) => 62 - k)),
		across: seq([1, 5, 62, 63, 2, 100, 0]),
		deletes: seq([4, 2, 9, 7, 1]).concat([["del", 2], ["del", 9], ["set", 3, "x"], ["del", 4], ["set", 4, "y"]]),
		emptied: seq([5, 6]).concat([["del", 5], ["del", 6], ["set", 1, "z"]]),
	}
	`
	for _, jit := range []bool{false, true} {
		for _, name := range []string{"ascending", "descending", "random", "thirdDense", "full", "across", "deletes", "emptied"} {
			t.Run(fmt.Sprintf("%s/jit=%v", name, jit), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{JIT: jit})
				defer r.Close()
				// Run often enough for the JIT to compile what it runs.
				v, err := r.Run(compileForTest(t, check+`
					var res = ""
					for (var n = 0; n < 200 && res === ""; n++) res = verify(cases.`+name+`)
					res`))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != "" {
					t.Errorf("%s", got)
				}
			})
		}
	}
}

// A record of one word is the object's slot itself: a word of a bit
// for each index, its values packed in a room the object says, and an index
// of 63 or more makes it an ordElems for good.
func TestRecordOfOneWordForm(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		var w = {}; for (var k = 0; k < 16; k++) w[k * 3] = k
		var g = {}; for (var k = 0; k < 40; k++) g[k] = k
		var b = {}; b[1] = 1; b[63] = 2`)); err != nil {
		t.Fatal(err)
	}
	if i := recordInfoOf(r, globalObject(r, "w")); !i.word || i.n != 16 || i.room != recordFirstRoom {
		t.Errorf("w: %+v, want one word of 16 values in a room of %d, no growth", i, recordFirstRoom)
	}
	if i := recordInfoOf(r, globalObject(r, "g")); !i.word || i.n != 40 || i.room != 40 {
		t.Errorf("g: %+v, want one word of 40 values in a room of 40", i)
	}
	if i := recordInfoOf(r, globalObject(r, "b")); i.word || i.n != 2 {
		t.Errorf("b: %+v, want an ordElems of 2", i)
	}
	w := globalObject(r, "w")
	if ref, _ := r.recordRefOf(w); r.heap.RecordWordHeader(ref).Mask != 0x249249249249 {
		t.Errorf("w's word %#x, want a bit for each of 0, 3, ... 45", r.heap.RecordWordHeader(ref).Mask)
	}
	// A delete moves the values on the side of fewer: those below up, the
	// values then starting one later in one less room, or those above down.
	v, err := r.Run(compileForTest(t, `
		var q = {}; for (var k = 0; k < 10; k++) q[k] = "v" + k
		delete q[0]; delete q[1]; delete q[8]; delete q[5]; q[0] = "z"
		Object.keys(q).map(k => k + q[k]).join()`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "0z,2v2,3v3,4v4,6v6,7v7,9v9"; got != want {
		t.Errorf("q: %s, want %s", got, want)
	}
	if i := recordInfoOf(r, globalObject(r, "q")); !i.word || i.n != 7 || i.room != recordFirstRoom {
		t.Errorf("q: %+v, want one word of 7 values in a room of %d", i, recordFirstRoom)
	}
}

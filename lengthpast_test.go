package quickjs_test

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs"
)

// TestLengthPastMemory has built-ins told to go through more elements than any
// process has room for call the script's code and end where that throws: a
// length is taken at its word only as the elements come. Array.from of
// 2^32 - 1 had been stopped as out of memory before its first call.
func TestLengthPastMemory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ src, want string }{
		{`Array.from({length: L}, f)`, "3 5"},
		{`Array.from(like(L))`, "0 5"},
		{`Array.from.call(C, {length: L}, f)`, "3 5"},
		{`Array.from.call(Object, {length: L}, f)`, "3 5"},
		{`Array.prototype.map.call({length: L, 0: 1, 1: 1, 2: 1}, f)`, "3 5"},
		{`new Array(L).fill(1, 0, 3).map(f)`, "3 5"},
		{`Array.prototype.filter.call(like(L), f)`, "2 5"},
		{`Array.prototype.slice.call(like(L))`, "0 5"},
		{`Array.prototype.splice.call(like(L), 0)`, "0 5"},
		{`[].concat({length: L, [Symbol.isConcatSpreadable]: true, get 2() { throw 5 }})`, "0 5"},
		{`Array.prototype.flat.call({length: L, get 2() { throw 5 }})`, "0 5"},
		{`Array.prototype.flatMap.call({length: L, 0: 1, 1: 1, 2: 1}, f)`, "3 5"},
		{`Array.prototype.toReversed.call({length: L, get [L - 3]() { throw 5 }})`, "0 5"},
		{`Array.prototype.toSorted.call(like(L))`, "0 5"},
		{`Array.prototype.toSpliced.call(like(L), 5, 1)`, "0 5"},
		{`Array.prototype.with.call(like(L), 5, 1)`, "0 5"},
		{`Array.prototype.sort.call(like(L))`, "0 5"},
		{`Array.prototype.join.call({length: L, get 2() { throw 5 }})`, "0 5"},
		{`Array.prototype.copyWithin.call(like(L), 5, 0, 9)`, "0 5"},
		{`Array.prototype.fill.call({length: L, set 2(v) { throw 5 }}, 1)`, "0 5"},
		{`Array.prototype.reverse.call({length: L, get [L - 3]() { throw 5 }})`, "0 5"},
		{`Array.prototype.unshift.call({length: L, get [L - 1]() { throw 5 }}, 1)`, "0 5"},
		{`Array.prototype.lastIndexOf.call({length: L, get [L - 3]() { throw 5 }}, 7)`, "0 5"},
		{`String.raw({raw: like(L)})`, "0 5"},
		{`Reflect.ownKeys(new Proxy({}, {ownKeys() { return like(L) }}))`, "0 5"},
		{`new Uint8Array(like(2 ** 26))`, "0 5"}, // whose room is taken at once
	} {
		for _, l := range []string{"(2 ** 31)", "(2 ** 32 - 1)"} {
			src := strings.ReplaceAll(tc.src, "L", l)
			rt := quickjs.New()
			v, err := rt.Eval(`
				var n = 0;
				class C extends Array {}
				function f() { if (++n == 3) throw 5; return 1 }
				function like(l) { return { length: l, get 0() { return 1 }, get 1() { return 1 }, get 2() { throw 5 } } }
				try { ` + src + `; n + " and no throw" } catch (e) { n + " " + e }`)
			if err != nil || v.String() != tc.want {
				t.Errorf("%s: %v, %v, want %s", src, v, err, tc.want)
			}
			rt.Close()
		}
	}
}

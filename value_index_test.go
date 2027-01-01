package quickjs

import (
	"fmt"
	"math"
	"testing"
)

// TestIndexIsTheScriptsRead: Index finds what a script reads by the same number, and Get
// by the same name, of what has its own way to answer for an index: a typed array, whose
// buffer alone has its elements, a string, an arguments object, a proxy, which is given
// the name.
func TestIndexIsTheScriptsRead(t *testing.T) {
	t.Parallel()
	rt := New()
	defer rt.Close()
	read, err := rt.Eval(`(o, k) => o[k]`)
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{
		`new Float64Array([1.5, -0, NaN])`,
		`new BigInt64Array([1n, -(2n ** 63n), 2n ** 63n - 1n])`,
		`new Float16Array([1.5, -0, NaN])`,
		`'abc'`, `'я\u{1f600}'`, `new String('abcdefg')`,
		`(function (a, b) { a = 9; return arguments })(1, 2)`,
		`(function (a, b) { 'use strict'; return arguments })(1, 2)`,
		`new Proxy({}, { get: (_, k) => typeof k + k })`,
		`{ '-1': 1, 5: 2, 2147483647: 3, 2147483648: 4, 4294967295: 5, 4294967296: 6, '9223372036854775807': 7 }`,
		// A typed array asks its prototype for no name that is a number's, be it
		// one of an element or not, but for another as for any.
		`(() => { class A extends Uint8Array {}; for (const k of ['-0', '1', '5', '1.5', '01', '-1', '1e21', 'NaN', '2147483648', '4294967295']) A.prototype[k] = k; return new A([7, 8, 9]) })()`,
		`(() => { const b = new ArrayBuffer(8, { maxByteLength: 8 }), a = new Uint8Array(b).fill(3); b.resize(2); return a })()`,
		`(() => { const a = new Uint8Array(4); a.buffer.transfer(); return a })()`,
		`new Int32Array(new SharedArrayBuffer(8)).fill(-5)`,
	} {
		v, err := rt.Eval("(" + src + ")")
		if err != nil {
			t.Fatal(src, err)
		}
		same := func(how string, got Value, err error, name string) {
			want, err2 := read.Call(v, name)
			if err != nil || err2 != nil {
				t.Fatal(src, how, err, err2)
			}
			a, b := got.Float(), want.Float()
			if got.Kind() != want.Kind() || got.String() != want.String() || math.Signbit(a) != math.Signbit(b) {
				t.Errorf("%s: %s is %v, the script's %v", src, how, got, want)
			}
		}
		for _, i := range []int64{0, 1, 2, 5, 1<<31 - 1, 1 << 31, 1<<32 - 1, 1 << 32, math.MaxInt64, -1} {
			if int64(int(i)) == i {
				got, err := v.Index(int(i))
				same(fmt.Sprintf("Index(%d)", i), got, err, fmt.Sprint(i))
			}
		}
		for _, name := range []string{"-0", "0", "1.5", "01", "-1", "5", "1e21", "NaN", "2147483648", "4294967295"} {
			got, err := v.Get(name)
			same(fmt.Sprintf("Get(%q)", name), got, err, name)
		}
	}
}

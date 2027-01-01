package vm

import (
	"fmt"
	"strings"
	"testing"
)

// TestSearchElems: indexOf, lastIndexOf and includes find what a loop of ===,
// or of SameValueZero, over the elements finds, whatever the elements are and
// wherever the target is among them: every kind of value searched for in arrays of
// every kind, at every place of the four that a turn of firstSame compares, and
// in arrays shorter than that.
func TestSearchElems(t *testing.T) {
	t.Parallel()
	const src = `
const obj = {}, sym = Symbol("s"), big = 1n << 70n, kinds = [
	0, -0, NaN, 1, -1, 2.5, 5e-324, -5e-324, 1e308, Infinity, -Infinity, 4294967296, "", "0", "1", "long " + "string".repeat(9), "\u20ac",
	true, false, null, undefined, 0n, 1n, -1n, big, -big, 2n ** 49n, 2n ** 49n - 1n, 2n ** 63n, obj, {}, [], new Number(1), new Number(0), new Number(NaN), Object(1n), Object("1"), sym, Symbol("s"), Object(sym), () => 1
];
const show = k => typeof kinds[k] + k;
const same = (a, b) => a === b || a !== a && b !== b;
// The same values, made again: another word for a string or a large BigInt.
const again = v => typeof v == "string" ? v.split("").join("") : typeof v == "bigint" ? BigInt(String(v)) : v;
const bad = [];
let searches = 0;
function check(a, v, what) {
	const n = a.length;
	let first = -1, last = -1, has = false;
	for (let i = 0; i < n; i++) if (i in a && a[i] === v) { first = i; break }
	for (let i = n - 1; i >= 0; i--) if (i in a && a[i] === v) { last = i; break }
	for (let i = 0; i < n; i++) if (same(a[i], v)) { has = true; break }
	const got = [a.indexOf(v), a.lastIndexOf(v), a.includes(v)];
	searches += 3;
	if (got[0] !== first || got[1] !== last || got[2] !== has) bad.push(what + ": " + got + ", want " + [first, last, has]);
	for (const from of [1, 3, -2]) {
		let first = -1, last = -1, start = from < 0 ? Math.max(n + from, 0) : from, end = from < 0 ? n + from : Math.min(from, n - 1);
		for (let i = start; i < n; i++) if (i in a && a[i] === v) { first = i; break }
		for (let i = end; i >= 0; i--) if (i in a && a[i] === v) { last = i; break }
		searches += 2;
		if (a.indexOf(v, from) !== first || a.lastIndexOf(v, from) !== last) bad.push(what + " from " + from);
	}
}
for (let k = 0; k < kinds.length; k++) {
	for (let j = 0; j < kinds.length; j++) {
		// Two of the kind among others of another, at each place.
		for (const n of [1, 3, 4, 9]) {
			for (let at = 0; at < Math.min(n, 5); at++) {
				const a = Array(n).fill(kinds[j]);
				a[at] = again(kinds[k]);
				if (at + 5 < n) a[at + 5] = kinds[k];
				check(a, kinds[k], show(k) + " at " + at + " of " + n + " " + show(j));
			}
		}
	}
	check([], kinds[k], show(k) + " in none");
	check([, 1, , kinds[k], , ], kinds[k], show(k) + " among holes");
	check([, , , , , ], kinds[k], show(k) + " in holes");
	check(kinds, kinds[k], show(k) + " among all");
}
searches + ": " + bad.length + " wrong " + bad.slice(0, 5).join("; ")`
	for name, cfg := range map[string]Config{"native": Config{}.withNative(true), "table": Config{}.withNative(false), "jit": {JIT: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, cfg)
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			kinds := 41
			want := fmt.Sprintf("%d: 0 wrong ", 9*(kinds*kinds*(1+3+4+5)+4*kinds))
			if got := r.strGo(v.String()); !strings.HasPrefix(got, want) {
				t.Errorf("%s, want %s", got, want)
			}
		})
	}
}

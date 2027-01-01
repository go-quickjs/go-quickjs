//go:build amd64 || arm64

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// storesSrc writes and adds to elements, properties and globals of every kind
// the handlers tell apart -- a number, an object, a string, undefined and a
// BigInt over each of them; a hole, with nothing up the chain, with a setter
// there and in an array that cannot be extended; an element appended; one past
// the length; typed arrays; arguments; a long array and an object of many
// properties, both old by then, whose stores are told of by cards -- and reads
// all of it back.
const storesSrc = `
	var out = [], kept = []
	var vals = [1.5, { n: 1 }, "s", undefined, -0, [2], null, true, 12345678901234567890n, NaN]
	function put(a, i, v) { a[i] = v; return a[i] === v || v !== v }
	function put3(a, v) { a[3] = v; return a[3] === v || v !== v }
	function show(v) { return typeof v === "object" && v !== null ? JSON.stringify(v, (k, x) => typeof x === "bigint" ? x + "n" : x) : String(v) }
	function add(a, i, d) { a[i] += d; return a[i] }
	function add3(a, d) { a[3] += d; return a[3] }
	function inc(a, i) { a[i]++; a[i] += 7; return a[i] }
	function prop(o, v) { o.a = v; return o.a === v || v !== v }
	function propAdd(o, d) { o.a += d; return o.a }
	var g; function glob(v) { g = v; return g === v || v !== v }
	for (var r = 0; r < 30; r++) {
		var a = [1, 2, 3, 4, 5], holes = [1, , 3, , 5], frozen = Object.freeze([1, 2, 3, 4, 5]), long = r % 10 == 0 ? new Array(3000).fill(0) : long
		var o = { a: 0 }, many = {}; for (var k = 0; k < 40; k++) many["k" + k] = k; many.a = 0; kept[r % 7] = [a, many, long]
		for (var v of vals) {
			for (var w of vals) {
				out.push(put(a, 2, v) && put(a, 2, w), put3(a, v) && put3(a, w), prop(o, v) && prop(o, w), glob(v) && glob(w))
				out.push(put(long, r * 90 + 5, v), prop(many, w), put3(long, w))
			}
			out.push(put(holes, 1, v), put3(holes, v), put(a, a.length, v), a.length, put(a, a.length + 3, v), a.length, put(frozen, 1, v), put3(frozen, v))
			var u8 = new Uint8Array(5), f64 = new Float64Array(5)
			if (typeof v !== "bigint") out.push(put(u8, 1, v), u8[1], put(f64, 1, v), f64[1])
			out.push(function (p, q) { arguments[1] = v; return [show(q), show(arguments[1])].join() }(1, 2))
			if (typeof v !== "bigint") { var b = [1, 2, 3, v, 5]; out.push(show(add(b, 3, 2)), show(add3(b, 1.5)), show(inc(b, 1)), show(propAdd({ a: v }, 3))) }
		}
		out.push(show(a), show(holes), show(o))
		try { add(null, 1, 1) } catch (e) { out.push(e.name) }
	}
	Object.defineProperty(Array.prototype, 1, { set(v) { out.push("set " + show(v)) }, get() { return 9 }, configurable: true })
	var h = [1, , 3]; put(h, 1, 5); out.push(1 in h, Object.keys(h).join(), add(h, 1, 1)); delete Array.prototype[1]
	out.push(kept.map(k => show(k[2].filter(x => x)) + show(k[1])).join())
	out.join()`

// TestRegNativeStores checks the handlers' stores and additions against the Go
// table, marking or not, and that those of an array's own elements, an object's
// own properties and a global call Go for none, whatever is stored over what.
func TestRegNativeStores(t *testing.T) {
	// Serial: counts the handlers' exits, which are the process's.
	was := nativeWarmExits
	nativeWarmExits = 16 // a site of a global's is filled again as others are made
	defer func() { nativeWarmExits = was }()
	nativeCheck(t, storesSrc, `
		var a = [1, 2, 3, 4, 5], o = { p: 1, q: 2 }, x = { n: 1 }, y = { n: 2 }, g = 0, n = 0
		function f(i, v, w) {
			a[i] = v; a[i] = w; a[3] = v; a[3] = w; o.p = v; o.p = w; g = v; g = w
			n += a[i] === w && a[3] === w && o.p === w && g === w
		}
		function e(i) { a[i] = 1; a[4] = 2; o.q = 3; a[i] += 2; a[4] += i; a[4] += 1; o.q += i; o.q += 1; n += a[i] + a[4] + o.q }
		for (var i = 0; i < 1000; i++) { f(1, x, y); f(1, i, x); f(1, x, i); f(1, "s", undefined); e(2) }
		String(n)`, bytecode.RSetIndex, bytecode.RSetIndexI, bytecode.RSetProp, bytecode.RSetGlobal,
		bytecode.RAddIndex, bytecode.RAddIndexI, bytecode.RAddIndexK, bytecode.RAddProp, bytecode.RAddPropI)
}

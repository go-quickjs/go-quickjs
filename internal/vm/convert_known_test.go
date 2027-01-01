package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// The runtime remembers how the objects of a layout are converted to a
// primitive (conversion): each case converts one until it is remembered, changes
// something the answer rests on, and converts it again, or has a method change it
// between the two reads of a conversion.
func TestConversionsAreAsTheyAre(t *testing.T) {
	t.Parallel()
	const pre = `
		class P { constructor(v) { this.v = v } valueOf() { return this } toString() { return "p" + this.v } }
		class Q extends P {}
		function say(o) { return "" + o + "|" + (o < "p5") + "|" + String(o) }
		function warm(o) { let s; for (let i = 0; i < 5; i++) s = say(o); return s }
	`
	for _, c := range []struct{ name, src, want string }{
		{"as made", `warm(new Q(1))`, "p1|true|p1"},
		{"another object", `warm(new Q(1)); say(new Q(7))`, "p7|false|p7"},
		{"toString replaced", `const o = new Q(1); warm(o); P.prototype.toString = () => "x"; say(o)`, "x|false|x"},
		{"valueOf replaced", `const o = new Q(1); warm(o); P.prototype.valueOf = () => 3; say(o)`, "3|false|p1"},
		{"toString nearer", `const o = new Q(1); warm(o); Q.prototype.toString = () => "q"; say(o)`, "q|false|q"},
		{"toString on the object", `const o = new Q(1); warm(o); o.toString = () => "own"; say(o)`, "own|true|own"},
		{"its own changed", `const o = { toString() { return "a" } }; warm(o); o.toString = () => "b"; say(o)`, "b|true|b"},
		{"toString gone", `const o = new Q(1); warm(o); delete P.prototype.toString; say(o)`, "[object Object]|true|[object Object]"},
		{"an accessor", `const o = new Q(1); warm(o); let n = 0; Object.defineProperty(P.prototype, "toString", { get() { n++; return () => "g" + n } }); say(o)`, "g1|true|g3"},
		{"not callable", `const o = new Q(1); warm(o); P.prototype.toString = 1; let e; try { say(o) } catch (x) { e = x.name } e`, "TypeError"},
		{"Symbol.toPrimitive on the object", `const o = new Q(1); warm(o); o[Symbol.toPrimitive] = h => h; say(o)`, "default|true|string"},
		{"Symbol.toPrimitive on the root", `const o = new Q(1); warm(o); Object.prototype[Symbol.toPrimitive] = h => "r" + h; const s = say(o); delete Object.prototype[Symbol.toPrimitive]; s + "," + say(o)`, "rdefault|false|rstring,p1|true|p1"},
		{"Symbol.toPrimitive undefined", `const o = new Q(1); warm(o); Q.prototype[Symbol.toPrimitive] = undefined; say(o)`, "p1|true|p1"},
		{"another prototype", `const o = new Q(1); warm(o); Object.setPrototypeOf(o, { toString: () => "n" }); say(o)`, "n|true|n"},
		{"a prototype's prototype", `const o = new Q(1); warm(o); Object.setPrototypeOf(Q.prototype, { toString: () => "n" }); say(o)`, "n|true|n"},
		{"no prototype", `const o = Object.create(null); let e; for (let i = 0; i < 3; i++) try { say(o) } catch (x) { e = x.name } o.toString = () => "z"; e + say(o)`, "TypeErrorz|false|z"},
		{"valueOf gives another toString", `const o = new Q(1); warm(o); P.prototype.valueOf = function () { this.toString = () => "late"; return this }; say(o)`, "late|true|late"},
		{"valueOf replaces the prototype's toString", `const o = new Q(1); warm(o); let n = 0; P.prototype.valueOf = function () { const k = ++n; P.prototype.toString = () => "k" + k; return this }; warm(o)`, "k9|true|k10"},
		{"valueOf gives a nearer prototype toString", `const o = new Q(1); warm(o); P.prototype.valueOf = function () { Q.prototype.toString = () => "near"; return this }; "" + o`, "near"},
		{"valueOf converts others", `const o = new Q(1), l = []; for (let i = 0; i < 40; i++) { const x = new Q(i); x["k" + i] = 1; l.push(x) } warm(o); P.prototype.valueOf = function () { if (this === o) for (const x of l) "" + x; return this }; say(o)`, "p1|true|p1"},
		{"many layouts", `let s = ""; for (let j = 0; j < 3; j++) for (let i = 0; i < 40; i++) { const o = { toString() { return i } }; o["k" + i] = 1; s = "" + o + o } s`, "3939"},
		{"a class made anew", `let s = ""; for (let i = 0; i < 40; i++) { class A { toString() { return "a" + i } } s = "" + new A + new A } s`, "a39a39"},
		{"one that died", `for (let i = 0; i < 40; i++) { let p = { toString() { return "d" + i } }; let o = Object.create(p); if ("" + o !== "d" + i) throw i; o = p = null; let g = []; for (let k = 0; k < 40; k++) g.push({ ["z" + k]: k }) } "fine"`, "fine"},
		{"a proxy as prototype", `let n = 0; const p = new Proxy(new P(1), { get(t, k, o) { if (k === Symbol.toPrimitive) { n++; if (n > 8) return h => h } return Reflect.get(t, k, o) } }); const o = Object.create(p); let s = ""; for (let i = 0; i < 4; i++) s += say(o) + ","; s + n`,
			"p1|true|p1,p1|true|p1,p1|true|string,default|true|string,12"},
		{"a proxy put into the chain", `const o = new Q(1); warm(o); Object.setPrototypeOf(P.prototype, new Proxy({}, { get(t, k) { return k === Symbol.toPrimitive ? h => h : undefined } })); say(o)`, "default|true|string"},
		{"a proxy itself", `const o = new Proxy(new Q(1), {}); warm(o); P.prototype.toString = () => "x"; say(o)`, "x|false|x"},
		{"a layout changed in place", `const o = {}; for (let i = 0; i < 2000; i++) o["k" + i] = i; o.toString = () => "a"; for (let i = 0; i < 1990; i += 2) delete o["k" + i]; const a = warm(o); delete o.toString; const b = say(o); o.toString = () => "c"; delete o.k1991; a + b + say(o)`, "a|true|a[object Object]|true|[object Object]c|true|c"},
		{"a wide prototype", `const p = { toString() { return "a" } }; for (let i = 0; i < 2000; i++) p["k" + i] = i; const o = Object.create(p); warm(o); for (let i = 0; i < 1990; i += 2) delete p["k" + i]; const a = say(o); p.toString = () => "b"; a + say(o)`, "a|true|ab|true|b"},
		{"a step's result", `const o = [1][Symbol.iterator]().next(); o.toString = () => "a"; const a = warm(o); o.x = 1; delete o.value; const b = say(o); o.toString = () => "c"; const c = say(o); delete o.toString; a + b + c + say(o)`, "a|true|aa|true|ac|true|c[object Object]|true|[object Object]"},
		{"no prototype, its own methods", `const o = Object.create(null); o.toString = () => "a"; o.valueOf = () => 1; warm(o); o.valueOf = () => 7; const a = say(o); delete o.valueOf; a + say(o)`, "7|false|aa|true|a"},
		{"a frozen one, and an array", `const o = Object.freeze(new Q(2)); warm(o) + "," + warm([1, 2])`, "p2|true|p2,1,2|true|1,2"},
	} {
		for _, stress := range []heap.Stress{0, heap.StressMinor, heap.StressMajor} {
			t.Run(fmt.Sprintf("%s/stress=%v", c.name, stress), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Stress: stress, Poison: true}}})
				v, err := r.Run(compileForTest(t, pre+"{"+c.src+"}"))
				if err != nil {
					t.Fatal(err)
				}
				if got, err := r.ToString(v); err != nil || r.strGo(got) != c.want {
					t.Errorf("got %v, %v; want %s", r.strGo(got), err, c.want)
				}
			})
		}
	}
}

//go:build amd64 || arm64

package vm

import (
	"strings"
	"testing"
)

// noLayoutOps are operations that ask an object's layout, each a function of
// its own, whose sites have met nothing when it first runs, of an object with
// neither a prototype nor a property, and what each answers. o is made by
// Object.create(null).
var noLayoutOps = []struct{ name, body, want string }{
	{"get", `return o.x`, "undefined"},
	{"get deep", `return o?.x?.y`, "undefined"},
	{"get twice", `return [o.x, o.y].length`, "2"},
	{"set", `o.x = 1; return o.x`, "1"},
	{"set two", `o.x = 1; o.y = 2; return Object.keys(o)`, "x,y"},
	{"add", `o.x += 1; return o.x`, "NaN"},
	{"step", `o.x++; return o.x`, "NaN"},
	{"method", `try { o.m(1) } catch (e) { return e.name }`, "TypeError"},
	{"keyed get", `return o[k]`, "undefined"},
	{"keyed set", `o[k] = 2; return o.x`, "2"},
	{"keyed method", `try { o[k]() } catch (e) { return e.name }`, "TypeError"},
	{"index get", `return o[3]`, "undefined"},
	{"index set", `o[3] = 4; return o[3]`, "4"},
	{"in", `return "x" in o`, "false"},
	{"keyed in", `return k in o`, "false"},
	{"index in", `return 3 in o`, "false"},
	{"has own", `return Object.prototype.hasOwnProperty.call(o, "x")`, "false"},
	{"hasOwn", `return Object.hasOwn(o, k)`, "false"},
	{"private in", `class P { #p; static has(o) { return #p in o } } return P.has(o)`, "false"},
	{"private get", `class P { #p = 1; static get(o) { return o.#p } } try { return P.get(o) } catch (e) { return e.name }`, "TypeError"},
	{"instanceof", `return o instanceof F`, "false"},
	{"instanceof it", `F.prototype = o; try { return new F() instanceof F } finally { F.prototype = {} }`, "true"},
	{"right of instanceof", `try { return F instanceof o } catch (e) { return e.name }`, "TypeError"},
	{"for-in", `var n = 0; for (var i in o) n++; return n`, "0"},
	{"for-of", `try { for (var i of o); } catch (e) { return e.name }`, "TypeError"},
	{"destructuring", `const { x, y = 3, ...r } = o; return [x, y, Object.keys(r).length].join()`, ",3,0"},
	{"spread", `return Object.keys({ ...o, z: 1 })`, "z"},
	{"delete", `return delete o.x`, "true"},
	{"accessor", `Object.defineProperty(o, "x", { get() { return 7 } }); return o.x`, "7"},
	{"get below", `return Object.create(o).x`, "undefined"},
	{"set below", `var c = Object.create(o); c.x = 5; return c.x`, "5"},
	{"index below", `var a = Object.setPrototypeOf([], o); a[0] = 1; a[1] = 2; return a.length`, "2"},
	{"super get", `return { __proto__: o, m() { return super.x } }.m()`, "undefined"},
	{"super set", `var s = { __proto__: o, m() { super.x = 6; return this.x } }; return s.m()`, "6"},
	{"super call", `var s = { __proto__: o, m() { return super.m() } }; try { s.m() } catch (e) { return e.name }`, "TypeError"},
	{"construct", `F.prototype = o; try { return new F(8).a } finally { F.prototype = {} }`, "8"},
	{"call of it", `try { o() } catch (e) { return e.name }`, "TypeError"},
	{"as this", `return function () { "use strict"; return this.x }.call(o)`, "undefined"},
	{"literal", `var l = { __proto__: null }; l.x = 9; return l.x`, "9"},
	{"equal", `return o == o`, "true"},
	{"to primitive", `try { return o + "" } catch (e) { return e.name }`, "TypeError"},
	{"json", `return JSON.stringify(o)`, "{}"},
	{"assign", `return Object.keys(Object.assign(o, { x: 1 }))`, "x"},
}

// noLayoutSrc runs every operation twice with an object: at its sites' first
// run, and, of a copy of the function, after idle runs that do not come to
// them, so that the code compiled for them has met nothing either.
func noLayoutSrc() (src, want string) {
	var b, w strings.Builder
	b.WriteString("function F(a) { this.a = a }\nvar out = [];\n")
	for _, op := range noLayoutOps {
		for _, idle := range []string{"0", "300"} {
			b.WriteString("{ let f = function (o, k, go) { if (go) { " + op.body + " } return 0 };\n" +
				"for (let i = 0; i < " + idle + "; i++) f(null, 'x', false);\n" +
				"let r = []; for (let i = 0; i < 3; i++) r.push(String(f(Object.create(null), 'x', true)));\n" +
				"out.push('" + op.name + "=' + r.join('|')) }\n")
			w.WriteString(op.name + "=" + op.want + "|" + op.want + "|" + op.want + ";")
		}
	}
	b.WriteString("out.join(';') + ';'")
	return b.String(), w.String()
}

// noLayoutDiff is the operations got answers otherwise than want.
func noLayoutDiff(got, want string) (bad []string) {
	g, w := strings.Split(got, ";"), strings.Split(want, ";")
	for i := range w {
		if i >= len(g) || g[i] != w[i] {
			bad = append(bad, "want "+w[i])
			if i < len(g) {
				bad = append(bad, " got "+g[i])
			}
		}
	}
	return bad
}

// TestNoLayoutAtAnEmptySite runs every operation that asks an object's layout
// on one that has none, where the operation's site remembers nothing: neither
// the object's number nor the cache's may pass for the other
// (heap.NoLayout). A handler that compared the two and found them equal read
// the object's first value, which it does not have.
func TestNoLayoutAtAnEmptySite(t *testing.T) {
	t.Parallel()
	src, want := noLayoutSrc()
	for _, native := range []bool{false, true} {
		if bad := noLayoutDiff(nativeRunSrc(t, src, native), want); bad != nil {
			t.Errorf("native %v:\n%s", native, strings.Join(bad, "\n"))
		}
	}
}

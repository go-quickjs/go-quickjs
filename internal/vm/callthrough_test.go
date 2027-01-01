package vm

import (
	"fmt"
	"strings"
	"testing"
)

// A call site that called f through Function.prototype.call, f.call(t, ...),
// calls f itself, o.m(...), as any site does: a built-in, a sloppy function
// given a primitive this, a strict one and one that keeps its arguments,
// each way in turn, called through call again after. The site held what it
// needs of f to call it through call and had taken that for a call of f: a
// built-in had crashed the runtime, and a sloppy function been given a
// primitive as its this.
func TestCallThroughThenDirect(t *testing.T) {
	t.Parallel()
	const src = `
	function call(o, k, a) { return o[k](a) + ";" }
	var sloppy = function (a) { return typeof this + (this instanceof String) + a }
	var strict = function (a) { "use strict"; return typeof this + a }
	var keeps = function () { return typeof this + arguments.length + arguments[0] }
	var out = []
	function run(f) {
		String.prototype.m = f
		var first = call("x", "m", 1), through = call(f, "call", "y"), direct = call("x", "m", 1), again = call(f, "call", "y")
		out.push(first === direct && through === again, direct + through)
	}
	for (var f of [String.prototype.concat, Object.prototype.toString, sloppy, strict, keeps]) {
		run(f)
		String.prototype.m = f
		out.push(call(f, "call", "y") + call("x", "m", 1) + call("x", "m", 1) + call(f, "call", "y"))
	}
	delete String.prototype.m
	out.join("\n")`
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	const want = `true
x1;y;
y;x1;x1;y;
true
[object String];[object String];
[object String];[object String];[object String];[object String];
true
objecttrue1;objecttrueundefined;
objecttrueundefined;objecttrue1;objecttrue1;objecttrueundefined;
true
string1;stringundefined;
stringundefined;string1;string1;stringundefined;
true
object11;object0undefined;
object0undefined;object11;object11;object0undefined;`
	if got := r.strGo(v.String()); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// callThroughForms are the forms callThroughSites' sites are written in as
// functions of the script, site0 on, a function f's one after another.
const callThroughForms = 5

// callThroughSites is a script with a call site of its own for each kind of
// function f, each form of a method call and each order of the two: f
// called through Function.prototype.call and called itself, by turns, with
// this a primitive, undefined, null and an object, at the top of the stack
// and where a call in tail position takes its caller's frame. round(n) runs
// every site n times over and returns what differs from Reflect.apply's
// answer or error, which no site's cache is asked for.
func callThroughSites() string {
	var b strings.Builder
	b.WriteString(`
	var captured = "up"
	var show = function (t) {
		return typeof t + (t === globalThis ? "G" : "") + (t instanceof String ? "S" + t : t instanceof Number ? "N" + t : t && typeof t === "object" ? "O" : String(t))
	}
	var fs = {
		sloppy: function (a, b) { return show(this) + "," + a + "," + b },
		strict: function (a, b) { "use strict"; return show(this) + "," + a + "," + b },
		keeps: function () { return show(this) + arguments.length + arguments[0] + arguments[1] },
		looped: function (a) { var s = 0; for (var i = 0; i < 9; i++) s += i; return s + show(this) + a },
		arrow: (a, b) => show(this) + a + b,
		param: function (a) { return a },
		upvalue: function () { return captured },
		constant: function () { return 7 },
		pure: function (a, b) { return a + b + 1 },
		thisProp: function () { return this.length },
		self: function () { return typeof this },
		gen: function* () { yield 1 },
		async: async function () { return 1 },
		method: { m(a) { return show(this) + a } }.m,
		bound: function (a, b) { return show(this) + a + b }.bind("bd", "first"),
		boundBuiltin: Object.prototype.toString.bind(5),
		klass: class K { constructor() { this.k = 1 } },
		toStr: Object.prototype.toString,
		concat: String.prototype.concat,
		at: String.prototype.charCodeAt,
		max: Math.max,
		push: Array.prototype.push,
		own: Object.prototype.hasOwnProperty,
		callItself: Function.prototype.call,
		applyItself: Function.prototype.apply,
		proxy: new Proxy(function (a) { return show(this) + a }, {}),
	}
	var bad = [], ran = 0
	function answer(f) {
		try { var v = f() } catch (e) { return e.name + ": " + e.message }
		return typeof v + " " + (typeof v === "object" ? Object.prototype.toString.call(v) : String(v))
	}
	function deep(d, f) { return d === 0 ? f() : [deep(d - 1, f)][0] }
	// unpush has a push on t find it as the push before did.
	function unpush(t) { if (t === thises[1] || t && t.call && typeof t === "object") t.length = 3 }
	function check(name, how, got, f, t, args) {
		ran++
		unpush(t)
		var want = answer(() => Reflect.apply(f, t, args))
		unpush(t)
		if (got !== want && bad.length < 20) bad.push(name + " " + how + " this " + show(t) + ": got " + got + ", want " + want)
	}
	var thises = ["x", { length: 3 }, undefined, 5, null]
	// run calls site, a site of one function f, n times over in order: T
	// through call, D itself.
	function run(name, form, site, f, order, n) {
		var holder = { call: f, length: 3 }, text = Object.freeze(["q"])
		String.prototype.call = Number.prototype.call = f
		for (var i = 0; i < n; i++) for (var d of [0, 40]) for (var j = 0; j < order.length; j++) {
			var t = thises[(i + j) % thises.length], how = order[j]
			if (how === "T") {
				if (form === "tagged") t = text
				if (f.call !== Function.prototype.call) continue
				var got = answer(() => deep(d, () => site(f, t, 2)))
				check(name, how, got, f, t, form === "tagged" ? [] : [2])
				continue
			}
			if (form !== "super" && t == null || t === thises[1]) t = holder
			var got = answer(() => deep(d, () => site(t, 1, 2, f)))
			check(name, how, got, f, t, form === "tagged" ? [text] : [1, 2])
		}
		delete String.prototype.call
		delete Number.prototype.call
	}
	var sites = []
`)
	n := 0
	for _, order := range []string{"TDTTDD", "DTDDTT"} {
		for _, f := range []string{"sloppy", "strict", "keeps", "looped", "arrow", "param", "upvalue", "constant", "pure", "thisProp",
			"self", "gen", "async", "method", "bound", "boundBuiltin", "klass", "toStr", "concat", "at", "max", "push", "own",
			"callItself", "applyItself", "proxy"} {
			for _, form := range [callThroughForms][2]string{
				{"call", "var v = o.call(x, a); return v"},
				{"tail", `"use strict"; return o.call(x, a)`},
				{"computed", `var v = o[k](x, a); return v`},
				{"optional", "var v = o?.call(x, a); return v"},
				{"tagged", "var v = o.call`q`; return v"},
			} {
				fmt.Fprintf(&b, "\tfunction site%d(o, x, a) { %s }\n", n, strings.Replace(form[1], "[k]", `[kc]`, 1))
				fmt.Fprintf(&b, "\tsites.push([%q, %q, site%d, fs.%s, %q])\n", f+" "+form[0]+" "+order, form[0], n, f, order)
				n++
			}
			// super[k](x, a) calls what the home object's prototype has
			// with the method's own this, undefined and null as they are.
			fmt.Fprintf(&b, `	var home%d = { go(x, a) { "use strict"; var v = super.call(x, a); return v } }
	sites.push([%q, "super", (o, x, a, f) => {
		Object.setPrototypeOf(home%d, f ? { call: f } : o)
		return Reflect.apply(home%d.go, o, [x, a])
	}, fs.%s, %q])
`, n, f+" super "+order, n, n, f, order)
			n++
		}
	}
	b.WriteString(`
	var kc = "call"
	function round(n) {
		bad = []
		for (var [name, form, site, f, order] of sites) run(name, form, site, f, order, n)
		return bad.length ? bad.join("\n") : "ok"
	}`)
	return b.String()
}

// callThroughRounds runs callThroughSites' rounds in r, each a turn, whose
// end lets go of the sites' caches.
func callThroughRounds(t *testing.T, r *Runtime) {
	t.Helper()
	if _, err := r.Run(compileForTest(t, callThroughSites())); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		v, err := r.Run(compileForTest(t, "round(5)"))
		if err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
		if got := r.strGo(v.String()); got != "ok" {
			t.Fatalf("round %d:\n%s", i, got)
		}
	}
	if v, err := r.Run(compileForTest(t, "ran")); err != nil || v.Number() < 10000 {
		t.Fatalf("%v calls checked (%v)", v, err)
	}
}

// Every kind of function called by one site through Function.prototype.call
// and by itself, in either order, is called as Reflect.apply calls it, by
// the native handlers and by the Go table (callThroughSites).
func TestCallThroughAndDirect(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			callThroughRounds(t, newTestRuntime(t, Config{}.withNative(native)))
		})
	}
}

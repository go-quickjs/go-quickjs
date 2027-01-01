// Two functions of one template, or more, which share what the VM keeps of them
// on Go's heap: each case tells them apart, at one site by turns, where a
// function gets what the others of its template have not while it runs, lies on
// the stack or is inlined in code compiled for another, and made anew where one
// died. sharedFunctions() is a line of answers for each.
var collect = typeof gc === "function" ? gc : typeof collect === "function" ? collect : function () {};

function sharedFunctions() {
	"use strict";
	var out = [], N = 400;
	function line(name, f) {
		var s;
		try { s = f(); } catch (e) { s = e.name + ": " + e.message; }
		out.push(name + " " + s);
	}
	function sum(a) { var n = 0; for (var i = 0; i < a.length; i++) n += a[i]; return n; }

	// Called in turn at one site, with other captures.
	line("closures", function () {
		function make(k) { return function (x) { return k * x + 1; }; }
		var a = make(2), b = make(3), n = 0;
		for (var i = 0; i < N; i++) { var f = i % 2 ? a : b; n += f(i); }
		return n + "," + a(1) + "," + b(1) + "," + (a === b);
	});
	line("stores", function () {
		function make() { var n = 0; return { up: function (d) { n += d; return n; }, get: function () { return n; } }; }
		var a = make(), b = make();
		for (var i = 0; i < N; i++) (i % 3 ? a : b).up(i);
		return a.get() + "," + b.get();
	});
	line("deep", function () {
		function make(k) { return function (x) { return function (y) { return k * 100 + x * 10 + y; }; }; }
		var a = make(1), b = make(2), n = 0;
		for (var i = 0; i < N; i++) n += (i % 2 ? a : b)(i % 7)(i % 5);
		return n;
	});
	line("callbacks", function () {
		function make(k) { return function (x) { return x + k; }; }
		var list = [1, 2, 3], n = 0;
		for (var i = 0; i < N; i++) n += sum(list.map(make(i % 2 ? 10 : 20)));
		return n;
	});
	// A call in tail position from one to its sibling, and a recursion through both.
	line("siblings", function () {
		var fs = [];
		function make(k) { return function (n) { return n === 0 ? k : fs[(k + 1) % 3](n - 1); }; }
		for (var i = 0; i < 3; i++) fs.push(make(i));
		var s = "";
		for (var j = 0; j < N; j++) s += fs[j % 3](j % 6);
		return s.slice(0, 60);
	});
	line("siblings deep in the stack", function () {
		// Where a call in tail position gives its frame to its sibling.
		function each(n, g) { if (n === 0) return g(0); return each(n - 1, (x) => g(x + n)); }
		var fs = [], n = 0;
		function Of(v) { this.v = v; }
		Of.prototype.make = function (i) { return (k) => k === 0 ? this.v : fs[(i + 1) % 4](k - 1); };
		for (var i = 0; i < 4; i++) fs.push(new Of(i * 10).make(i));
		for (var j = 0; j < 30; j++) n += each(200, (x) => x) + fs[j % 4](1000 + j);
		return n;
	});
	line("traces", function () {
		function make(k, next) { return function named() { return next ? k + next() : k + new Error("x").stack.split("\n").filter(function (l) { return l.indexOf("named") >= 0; }).length; }; }
		var a = make("a", null), b = make("b", a), c = make("c", b), s = "";
		for (var i = 0; i < 60; i++) s = (i % 2 ? b : c)();
		return s + (i % 2 ? c : b)();
	});

	// Through call, apply and bind.
	line("apply", function () {
		function make(k) { return function (x, y) { return this.t + k * x + y; }; }
		var a = make(2), b = make(5), o = { t: 100 }, p = { t: 200 }, n = 0;
		var ba = a.bind(o, 1), bb = b.bind(p, 1);
		for (var i = 0; i < N; i++) {
			var f = i % 2 ? a : b, g = i % 3 ? ba : bb;
			n += f.call(o, i, 1) + f.apply(p, [i, 2]) + g(i);
		}
		function pass() { return a.apply(o, arguments); }
		return n + "," + pass(3, 4) + "," + a.length + "," + ba.name + "," + bb.length;
	});

	// As getters and setters, as constructors, with a prototype of their own.
	line("accessors", function () {
		function make(k) { var v = k; return Object.defineProperty({}, "p", { get: function () { return v; }, set: function (x) { v = x + k; } }); }
		var a = make(1), b = make(100), n = 0;
		for (var i = 0; i < N; i++) { var o = i % 2 ? a : b; o.p = i; n += o.p; }
		return n;
	});
	line("constructors", function () {
		function make(k) { function C(x) { this.v = k + x; } return C; }
		var A = make(1), B = make(1000), n = 0;
		A.prototype.who = function () { return "A" + this.v; };
		for (var i = 0; i < N; i++) { var C = i % 2 ? A : B; n += new C(i).v; }
		B.prototype.who = function () { return "B" + this.v; };
		var a = new A(1), b = new B(1);
		return n + "," + a.who() + "," + b.who() + "," + (a instanceof A) + (a instanceof B) + (b instanceof B) + "," +
			(A.prototype === B.prototype) + "," + (a.constructor === A) + (b.constructor === B) + "," + (Reflect.construct(make(5), [2], A) instanceof A);
	});
	line("own while constructing", function () {
		// The first of them constructs while it has nothing of its own yet.
		function make(k) { return function F(n) { this.k = k; if (n) this.next = new F(n - 1); }; }
		var s = "";
		for (var i = 0; i < 40; i++) { var F = make(i), o = new F(2); s = o.k + o.next.k + o.next.next.k + "," + (o.next instanceof F); }
		return s;
	});

	// Generators, async functions, and what they suspend.
	line("generators", function () {
		function make(k) { return function* () { for (var i = 0; i < 3; i++) yield k + i; }; }
		var a = make(10), b = make(20), n = 0;
		for (var i = 0; i < N; i++) for (var x of (i % 2 ? a : b)()) n += x;
		var g = a(), h = b(), s = "";
		for (var j = 0; j < 3; j++) s += g.next().value + "/" + h.next().value + " ";
		return n + "," + s + (a.prototype === b.prototype) + (g instanceof a) + (g instanceof b);
	});

	// Arrows: the this, the arguments, new.target and super of where each was made.
	line("arrows", function () {
		function Of(v) { this.v = v; }
		Of.prototype.get = function () { return (x) => this.v + x; };
		Of.prototype.args = function () { return () => arguments.length + this.v; };
		var a = new Of(1).get(), b = new Of(50).get(), c = new Of(1).args(1, 2), d = new Of(2).args(), n = 0;
		for (var i = 0; i < N; i++) n += (i % 2 ? a : b)(i) + (i % 3 ? c : d)();
		return n;
	});
	line("arrows of classes", function () {
		class P { who() { return "P" + this.n; } static make(k) { return class extends P { constructor(n) { var f = () => new.target.tag + k; super(); this.n = n; this.f = f; this.g = () => super.who() + k; } static tag = "t" + k; }; } }
		var A = P.make(1), B = P.make(2), s = "";
		for (var i = 0; i < 90; i++) { var o = new (i % 2 ? A : B)(i); s = o.f() + o.g() + o.who(); }
		return s + new A(7).g() + new B(8).f();
	});
	line("this bound later", function () {
		class Q { constructor() { this.q = 1; } }
		class R extends Q { constructor(early) { var f = () => this.q; if (early) { try { f(); } catch (e) { early.push(e.name); } } super(); this.r = f(); } }
		var errs = [], n = 0;
		for (var i = 0; i < 80; i++) n += new R(i % 8 ? null : errs).r;
		return n + "," + errs.length + errs[0];
	});

	// What a function gets that its siblings have not.
	line("names", function () {
		function make(k) { return function f(a, b) { return k; }; }
		var a = make(1), b = make(2), c = make(3);
		Object.defineProperty(b, "name", { value: "other" });
		delete c.name; c.x = 5;
		var names = {}; names["k" + 1] = function () {}; names["k" + 2] = function () {};
		var made = ["p", "q"].map(function (k) { return { [k]: function () { return k; } }[k]; });
		return [a.name, b.name, c.name, a.length, "x" in a, c.x, made[0].name, made[1].name, made[0]() + made[1](),
			Object.getOwnPropertyNames(a).join("/"), Object.getOwnPropertyNames(b).join("/"), Object.getOwnPropertyNames(c).join("/")].join(",");
	});
	line("homes", function () {
		var P = { m() { return "P" + this.t; } }, Q = { m() { return "Q" + this.t; } };
		function make(proto, t) { return Object.setPrototypeOf({ t: t, m() { return "<" + super.m() + ">"; } }, proto); }
		var a = make(P, 1), b = make(Q, 2), s = "";
		for (var i = 0; i < N; i++) s = a.m() + b.m();
		return s + b.m.call(a);
	});
	line("classes", function () {
		function make(k) { return class K { f = k; static s = k * 2; #p = k + 1; get p() { return this.#p; } m() { return this.f + k; } }; }
		var A = make(1), B = make(10), n = 0;
		for (var i = 0; i < N; i++) { var o = new (i % 2 ? A : B)(); n += o.f + o.p + o.m(); }
		return n + "," + A.s + "," + B.s + "," + (new A().m === new A().m) + (A.prototype.m === B.prototype.m);
	});
	line("own while on the stack", function () {
		// f, running, and its sibling, waiting below it, each get a name and a
		// prototype of their own, and go on.
		var log = [];
		function make(k) {
			return function f(other) {
				if (other) other(null);
				Object.defineProperty(f, "name", { value: "n" + k });
				f.prototype.k = k;
				log.push(f.name + f.prototype.k + new f0().constructor.name + k);
				return k;
			};
		}
		function f0() {}
		var n = 0;
		for (var i = 0; i < 30; i++) { var a = make(i), b = make(i + 100); n += a(b) + b(a); if (a.name + b.name !== "n" + i + "n" + (i + 100)) return "wrong"; }
		return n + "," + log.length + "," + log[log.length - 1] + "," + log[0] + log[1];
	});
	line("own while inlined", function () {
		// The call is compiled for the siblings; one of them then has a home
		// object, properties and a root of its own.
		function make(k) { return function (x) { return x + k; }; }
		var fs = [make(1), make(2), make(3), make(4)], n = 0;
		function hot(f, x) { return f(x); }
		for (var i = 0; i < 2000; i++) {
			n += hot(fs[i % 4], i);
			if (i === 900) { fs[1].tag = 1; fs[2].prototype; Object.defineProperty(fs[2], "length", { value: 9 }); }
			if (i === 1500) { fs[0] = make(50); fs[3].prototype = { z: 1 }; }
		}
		return n + "," + fs[1].tag + fs[0].tag + "," + fs[2].length + fs[1].length + "," + new fs[3](1).z;
	});

	// Made again and again, a collection between.
	line("again", function () {
		function make(k) { var o = { k: k }; return function () { return o.k; }; }
		var keep = [], n = 0;
		for (var i = 0; i < 40; i++) {
			for (var j = 0; j < 50; j++) { var f = make(i * 50 + j); n += f(); if (j === i) keep.push(f); }
			if (i % 8 === 7) collect();
		}
		return n + "," + keep.map(function (f) { return f(); }).join("");
	});
	line("weak", function () {
		function make(k) { return function () { return k; }; }
		var m = new WeakMap(), s = new Set(), a = make(1), b = make(2);
		m.set(a, "a"); m.set(b, "b"); s.add(a); s.add(b); s.add(a);
		return m.get(a) + m.get(b) + s.size + s.has(make(1));
	});
	return out.join("\n");
}

// With eval and with's scopes, in sloppy code.
function sharedScopes() {
	var out = [];
	function make(k) { return function (src) { return eval(src); }; }
	var a = make(1), b = make(2), s = "";
	for (var i = 0; i < 60; i++) s = (i % 2 ? a : b)("k + 10") + "," + (i % 2 ? b : a)("var z = k; (function () { return z * 2 })()");
	out.push("eval " + s);
	function scoped(o) { with (o) { return function (d) { return w + (typeof d); }; } }
	var c = scoped({ w: 1 }), d = scoped({ w: 2, d: 0 }), n = "";
	for (i = 0; i < 60; i++) n = (i % 2 ? c : d)(1) + (i % 2 ? d : c)();
	out.push("with " + n);
	function vars(src) { eval(src); return () => typeof q + (typeof q === "undefined" ? "" : q); }
	var e = vars("var q = 1"), f = vars(""), g = vars("var q = 3");
	for (i = 0, n = ""; i < 60; i++) n = [e, f, g][i % 3]() + [e, f, g][(i + 1) % 3]();
	out.push("eval's variables " + n);
	function args(x) { return function () { return x + arguments.length; }; }
	var h = args(1), j = args(10), m = 0;
	for (i = 0; i < 200; i++) m += (i % 2 ? h : j)(1, 2);
	out.push("arguments " + m);
	// The home object, which only some of a literal's methods ask for.
	var base = { m() { return "B" + this.t; } };
	function literal(t) { return Object.setPrototypeOf({ t: t, m() { return eval("super.m()"); }, n() { return (() => super.m() + t)(); }, k() { return t; } }, base); }
	var la = literal(1), lb = literal(2), l = "";
	for (i = 0; i < 100; i++) { var lo = i % 2 ? la : lb; l = lo.m() + lo.n() + lo.k(); }
	class Strict extends Object { m() { return eval("super.toString === Object.prototype.toString"); } n() { return (() => eval("(() => super.toString.call(1))()"))(); } x = eval("typeof super.toString"); }
	for (i = 0; i < 50; i++) { var st = new Strict(); l += i > 47 ? st.m() + st.n() + st.x : (st.m(), st.n(), ""); }
	out.push("literals " + l + lb.m() + lb.n() + lb.k());
	function caller() { return typeof this; }
	out.push("sloppy " + [caller, function () { return typeof this; }].map(function (f) { return f.call(1); }).join());
	return out.join("\n");
}

var sharedAsync = "";
(function () {
	function make(k) { return async function (x) { var y = await x; return k + y + (await k); }; }
	var a = make(1), b = make(10), of = function (k) { return async () => (await null, this === undefined, k); };
	Promise.all([a(1), b(2), a(3), b(4), of(5)(), of(6)()]).then(function (v) { sharedAsync = "async " + v.join(); });
})();

function sharedAnswers() { return [sharedFunctions(), sharedScopes(), sharedAsync].join("\n"); }

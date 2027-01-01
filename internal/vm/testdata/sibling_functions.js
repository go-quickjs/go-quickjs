// Where compiled code and the native handlers know a function by one word, two
// functions of one template with other captures meet: the place first sees one
// of them alone, then the other, then both by turns. Functions of a template
// share what the VM keeps of them on Go's heap, so that a place which takes the
// one for the other gives a wrong answer and no error. siblingFunctions(n) is a
// line of answers for each kind of place, n how often each is passed.
function siblingFunctions(N) {
	"use strict";
	var out = [];
	function line(name, f) {
		var s;
		try { s = f(); } catch (e) { s = e.name + ": " + e.message; }
		out.push(name + " " + s);
	}
	// meet passes hot one function, then the other, then both by turns.
	function pick(i, a, b) { return i < N ? a : i < 2 * N ? b : i % 2 ? a : b; }
	function meet(hot, a, b) {
		var h = 0;
		for (var i = 0; i < 3 * N; i++) h = (h * 31 + hot(pick(i, a, b), i % 9)) % 1000003;
		return h;
	}

	// A call in tail position, which takes over its caller's frame: of the
	// sibling, by a name, as a method, through call and apply, of an arrow.
	line("tail call", function () {
		function make(k, o) { return function (n, to) { "use strict"; if (n === 0) return k; return o.next(n - 1, k); }; }
		var oa = {}, ob = {}, a = make(3, oa), b = make(500, ob);
		oa.next = b; ob.next = a;
		return meet(function (f, x) { return f(x); }, a, b) + "," + a(1000) + "," + a(1001);
	});
	line("tail call of an only sibling", function () {
		// Each calls the one name, which is by turns itself and the sibling.
		var to;
		function make(k) { return function (n, s) { if (n === 0) return s + k; return to(n - 1, s + k); }; }
		var a = make(1), b = make(100);
		return meet(function (f, x) { to = x & 1 ? a : b; return f(x, 0); }, a, b);
	});
	line("tail call by call and apply", function () {
		var to = [];
		function make(k) { return function (n, s) { if (n === 0) return s + k + this.t; return n & 1 ? to[n & 3].call(this, n - 1, s + k) : to[n & 3].apply(this, [n - 1, s + k]); }; }
		var a = make(1), b = make(100), o = { t: 7 };
		to = [a, b, b, a];
		return meet(function (f, x) { return f.call(o, x, 0); }, a, b);
	});
	line("tail call of arrows", function () {
		var to = [];
		function Of(v) { this.v = v; }
		Of.prototype.make = function (k) { return (n, s) => n === 0 ? s + this.v + k : to[(n >> 1) & 1](n - 1, s + this.v); };
		var a = new Of(1).make(10), b = new Of(300).make(20);
		to = [a, b];
		return meet(function (f, x) { return f(x, 0); }, a, b);
	});
	line("tail call in a chain of arrows", function () {
		function each(n, g) { if (n === 0) return g(0); return each(n - 1, (x) => g(x + n)); }
		return meet(function (f, x) { return each(x + 3, f); }, ((k) => (x) => x + k)(1), ((k) => (x) => x + k)(50));
	});

	// A function that calls itself, and one its sibling calls back.
	line("self call", function () {
		function make(k) { return function me(n) { return n === 0 ? k : me(n - 1) + k; }; }
		return meet(function (f, x) { return f(x); }, make(1), make(100));
	});
	line("recursion", function () {
		var to;
		function make(k) { return function (n) { var r = n === 0 ? 0 : to[n & 1](n - 1); return r * 2 + k; }; }
		var a = make(1), b = make(5);
		return meet(function (f, x) { to = x % 3 ? [a, b] : [b, a]; return f(x); }, a, b);
	});
	line("recursion past its call", function () {
		// What the caller reads and stores once its sibling has returned.
		var to;
		function make(k) { var c = 0; return function (n) { c += k; if (n > 0) to[n & 1](n - 1); c++; return c; }; }
		var a = make(1), b = make(1000);
		to = [a, b];
		return meet(function (f, x) { return f(x); }, a, b);
	});

	// The callee compiled into its caller, known by its code.
	line("inlined callee", function () {
		function make(k) { var c = 0; return function (x) { c = (c + 1) % 7; return x * k + c; }; }
		function in2(f, x) { return f(x) + 1; }
		return meet(function (f, x) { return in2(f, x) + f(x + 1); }, make(2), make(300));
	});
	line("inlined callee of a constant", function () {
		function make(k) { return function (x) { return x + k; }; }
		var a = make(1), b = make(70), o = { f: a }, n = 0;
		function hot(x) { return o.f(x); }
		for (var i = 0; i < 3 * N; i++) { if (i === N) o.f = b; if (i === 2 * N) o.f = a; if (i === 2 * N + 9) o.f = make(900); n += hot(i % 5); }
		return n;
	});
	line("inlined arrow", function () {
		function Of(v) { this.v = v; }
		Of.prototype.make = function (k) { return (x) => x + this.v * k; };
		function in2(f, x) { return f(x); }
		return meet(function (f, x) { return in2(f, x); }, new Of(2).make(3), new Of(11).make(13));
	});
	line("inlined with its own closures", function () {
		function make(k) { return function (x) { var y = x + k; var g = function () { return y * k; }; y++; return g(); }; }
		return meet(function (f, x) { return f(x); }, make(2), make(31));
	});

	// A site that keeps its last callee.
	line("call site", function () {
		function make(k) { return function (x, y, z) { return y === undefined ? x + k : 0; }; }
		return meet(function (f, x) { return f(x); }, make(1), make(100));
	});
	line("call site of a method", function () {
		function make(k) { return { t: k, m: function (x) { return this.t * 2 + x + k; } }; }
		return meet(function (o, x) { return o.m(x); }, make(1), make(100));
	});
	line("call site of many arguments", function () {
		function make(k) { return function () { return arguments.length * k + arguments[1]; }; }
		function rest(k) { return function (x, ...r) { return r.length * k + r[0]; }; }
		return meet(function (f, x) { return f(x, 2, x); }, make(3), make(200)) + "," + meet(function (f, x) { return f(x, x, 5); }, rest(3), rest(200));
	});
	line("call site with one that has its own", function () {
		function make(k) { return function (x) { return x + k; }; }
		var a = make(1), b = make(100);
		b.own = 1; b.prototype.z = 2;
		return meet(function (f, x) { return f(x); }, a, b);
	});
	line("call site of arrows", function () {
		function Of(v) { this.v = v; }
		Of.prototype.make = function () { return () => this.v; };
		return meet(function (f, x) { return f() + x; }, new Of(1).make(), new Of(77).make());
	});

	// Functions that hand their call on.
	line("forwarder", function () {
		function make(k) { return function (x, y) { return this.t + x * k + y; }; }
		function fw(f) { return function () { return f.apply(this, arguments); }; }
		var a = make(2), b = make(90), o = { t: 5 };
		return [meet(function (f, x) { return f.call(o, x, 1); }, fw(a), fw(b)),
			meet(function (f, x) { return f.call(o, x, 1); }, a, b),
			meet(function (f, x) { return f.apply(o, [x, 1]); }, a, b),
			meet(function (f, x) { return f(x); }, a.bind(o, 3), b.bind(o, 4)),
			meet(function (f, x) { return f.bind(o, x)(2); }, a, b),
			meet(function (f, x) { return Reflect.apply(f, o, [x, 1]); }, a, b)].join();
	});
	line("forwarder of the rest", function () {
		function make(k) { return function (x, y) { return x * k + y; }; }
		function fw(f) { return (...r) => f(...r); }
		return meet(function (f, x) { return f(x, 1); }, fw(make(2)), fw(make(90)));
	});

	// Constructors, their prototype and what they capture.
	line("constructor", function () {
		function make(k) { function C(x) { this.v = x + k; } C.prototype.w = k; return C; }
		return meet(function (C, x) { var o = new C(x); return o.v + o.w; }, make(1), make(100));
	});
	line("constructor compiled in", function () {
		function make(k) { return function C(x) { this.v = x + k; }; }
		function build(C, x) { return new C(x); }
		var a = make(1), b = make(100);
		return meet(function (C, x) { var o = build(C, x); return o.v + (o instanceof a ? 1000 : 0) + (o instanceof b ? 2000 : 0); }, a, b);
	});
	line("constructor of a class", function () {
		class Base { constructor(x) { this.b = x; } }
		function make(k, P) { return class extends P { f = k; constructor(x) { super(x + k); this.v = k; } get g() { return this.b * k; } static s() { return k; } }; }
		var a = make(1, Base), b = make(100, Base), c = make(3, a), d = make(300, b);
		function hot(C, x) { var o = new C(x); return o.b + o.f + o.v + o.g + C.s(); }
		return meet(hot, a, b) + "," + meet(hot, c, d);
	});
	line("constructor through Reflect", function () {
		function make(k) { return function (x) { this.v = x + k; this.t = new.target.tag; }; }
		var a = make(1), b = make(100);
		a.tag = 5; b.tag = 6;
		return meet(function (C, x) { var o = Reflect.construct(C, [x], x & 1 ? a : b); return o.v + o.t * 10 + (o instanceof a ? 1000 : 0); }, a, b);
	});

	// Accessors: on objects of one shape, on their prototype, and conversions.
	line("getter", function () {
		function make(k) { return { get p() { return k; }, get q() { return this.p + k; } }; }
		return meet(function (o, x) { return o.p + o.q + x; }, make(1), make(100));
	});
	line("getter of a prototype", function () {
		function make(k) { return Object.create(Object.defineProperty({}, "p", { get: function () { return this.t + k; } }), { t: { value: k, writable: true } }); }
		return meet(function (o, x) { return o.p + x; }, make(1), make(100));
	});
	line("setter", function () {
		function make(k) { var v = 0; return { set p(x) { v = x * k; }, get p() { return v; } }; }
		return meet(function (o, x) { o.p = x; return o.p; }, make(1), make(100));
	});
	line("conversion", function () {
		function make(k) { return { valueOf: function () { return k; }, toString: function () { return "s" + k; } }; }
		return meet(function (o, x) { return o * 2 + x + ("" + o).length + `${o}`.length; }, make(1), make(100));
	});

	// Loops the built-ins make of a callback's calls.
	line("callback loop", function () {
		var list = [1, 2, 3, 4], res = [];
		function all(name, make, hot) { res.push(name + meet(hot, make(1), make(100))); }
		all("each", function (k) { var c = 0; return function (x) { return x < 0 ? c : (c = (c + x * k) % 9973); }; }, function (f, x) { list.forEach(f); return f(-1) + x; });
		all("map", function (k) { return function (x) { return x * k; }; }, function (f, x) { return list.map(f)[x & 3]; });
		all("filter", function (k) { return function (x) { return x * k > 2; }; }, function (f, x) { return list.filter(f).length + x; });
		all("reduce", function (k) { return function (s, x) { return s + x * k; }; }, function (f, x) { return list.reduce(f, x) + list.reduceRight(f); });
		all("some", function (k) { return function (x) { return x * k === 300; }; }, function (f, x) { return (list.some(f) ? 10 : 20) + (list.every(f) ? 1 : 2) + list.findIndex(f) + x; });
		all("find", function (k) { return function (x) { return x * k > 3; }; }, function (f, x) { return list.find(f) + (list.findLast(f) || 0) + x; });
		all("sort", function (k) { return function (x, y) { return k > 1 ? y - x : x - y; }; }, function (f, x) { return [2, 1, 3].sort(f)[0] + x; });
		all("from", function (k) { return function (x) { return x + k; }; }, function (f, x) { return Array.from(list, f)[1] + x; });
		all("flat", function (k) { return function (x) { return [x, k]; }; }, function (f, x) { return list.flatMap(f)[1] + x; });
		all("typed", function (k) { return function (x) { return x + k; }; }, function (f, x) { return new Uint8Array(list).map(f)[1] + x; });
		all("Map", function (k) { var c = 0; return function (v) { return v < 0 ? c : (c = (c + v * k) % 9973); }; }, function (f, x) { new Map([[1, 2]]).forEach(f); new Set([3]).forEach(f); return f(-1) + x; });
		all("replace", function (k) { return function (m) { return k; }; }, function (f, x) { return "abab".replace(/a/g, f).length + "xay".replace("a", f).length + x; });
		all("JSON", function (k) { return function (n, v) { return n === "" ? v : v + k; }; }, function (f, x) { return JSON.parse("[1]", f)[0] + JSON.stringify({ a: 1 }, f).length + x; });
		return res.join();
	});
	line("callback loop made anew", function () {
		function hot(list, k) { return list.map((x) => x + k).filter((x) => x !== k).reduce((s, x) => s + x * k, 0); }
		var n = 0;
		for (var i = 0; i < 3 * N; i++) n = (n + hot([0, 1, 2], i % 11)) % 1000003;
		return n;
	});
	line("callback loop in a callback's", function () {
		function make(k) { return function (x) { return x > 9 ? x + k : [10, 20].map(k > 1 ? a : b)[1] + k; }; }
		var a = make(1), b = make(100);
		return meet(function (f, x) { return [1, 2].map(f)[1] + x; }, a, b);
	});

	// A loop entered while it runs, by code its sibling's runs have made.
	line("entry in a loop", function () {
		function make(k) { var c = 0; return function (n) { for (var i = 0, s = 0; i < n; i++) { s = (s + k * i) % 65521; c++; } return s + c % 1000; }; }
		var a = make(3), b = make(500), s = "";
		for (var i = 0; i < 6; i++) s += (i % 2 ? b : a)(4 * N) + "/";
		return s;
	});
	line("entry in loops within loops", function () {
		// The sibling runs its own loop while the first waits in its.
		function make(k) { return function (n, to) { for (var i = 0, s = 0; i < n; i++) { s = (s + k + i) % 65521; if (to && i % N === 7) s += to(N, null); } return s * 2 + k; }; }
		var a = make(1), b = make(1000);
		return [a(3 * N, b), b(3 * N, a), a(3 * N, a), b(3 * N, b)].join();
	});
	line("entry in a loop of an arrow", function () {
		function Of(v) { this.v = v; }
		Of.prototype.make = function () { return (n) => { for (var i = 0, s = 0; i < n; i++) s = (s + this.v) % 65521; return s; }; };
		var a = new Of(1).make(), b = new Of(7).make();
		return [a(3 * N), b(3 * N), a(N), b(N)].join();
	});

	// Code left part way, for the sibling's sake or another's, whose frames go
	// on with the captures of the function each runs.
	line("exit", function () {
		function make(k) { var c = k; return function (x, y) { c = (c + 1) % 5; var z = x + y; return typeof z === "string" ? z.length + k + c : z + k + c; }; }
		var a = make(1), b = make(100);
		return meet(function (f, x) { return x === 8 ? f("ab", x) : f(x, 1); }, a, b);
	});
	line("exit of the inlined", function () {
		var bad = { valueOf: function () { return 3; } };
		function make(k) { return function (x, d) { var y = x * 2 + k; return d ? to[1 - d % 2](x, d - 1) * 2 + y + k : y; }; }
		var a = make(1), b = make(100), to = [a, b];
		return meet(function (f, x) { return f(x === 5 ? bad : x === 6 ? 0.5 : x, 3) | 0; }, a, b);
	});
	line("exit in a loop", function () {
		function make(k) { return function (n) { for (var i = 0, s = 0; i < n; i++) s += i === n - 2 ? k + 0.5 : k; return s; }; }
		var a = make(3), b = make(700);
		return [a(2 * N), b(2 * N), a(2 * N), b(9)].join();
	});
	line("exit by a throw", function () {
		function make(k) { return function (x) { if (x > 6) throw new RangeError("r" + k); return x + k; }; }
		return meet(function (f, x) { try { return f(x); } catch (e) { return e.message.length * 1000 + +e.message.slice(1); } }, make(1), make(100));
	});

	// Generators resumed at one place, and what is asked of the home object.
	line("generator", function () {
		function make(k) { return function* (x) { var y = yield x + k; for (var i = 0; i < 3; i++) y += yield y * k; return y + k; }; }
		return meet(function (f, x) { var g = f(x), s = g.next().value; s += g.next(2).value; for (var v of g) s = s * 3 + (v !== v ? 1 : v) & 0xffff; return s; }, make(1), make(100));
	});
	line("generators by turns", function () {
		function make(k) { return function* () { for (var i = 0; ; i++) yield i * k; }; }
		var a = make(1)(), b = make(100)();
		return meet(function (g, x) { return g.next().value % 1000 + x; }, a, b);
	});
	line("super", function () {
		function make(k) { return Object.setPrototypeOf({ m(x) { return super.m(x) + k; }, n(x) { return (() => super.m(x) * k)(); } }, { m(x) { return x + 2 * k; } }); }
		return meet(function (o, x) { return o.m(x) + o.n(x); }, make(1), make(100));
	});
	line("identity", function () {
		function make(k) { return function () { return k; }; }
		var a = make(1), b = make(2);
		return meet(function (f, x) { return (f === a ? 10 : 20) + (f == b ? 1 : 2) + [a, b].indexOf(f) + (function () { switch (f) { case b: return 500; case a: return 600; } })() + x; }, a, b);
	});
	return out.join("\n");
}

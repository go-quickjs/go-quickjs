package vm

import (
	"testing"
)

// TestRegBackendRuns is a program compiled by the register backend from
// the AST (regcomp), its functions run as register code: the stack
// interpreter's answers, and register code built for them.
func TestRegBackendRuns(t *testing.T) {
	const src = `
		var g = 0;
		function fib(k) { return k < 2 ? k : fib(k - 1) + fib(k - 2) }
		function locals(n) { var a = 1, b = 2, c = 3, d = 4; for (var j = 0; j < n; j++) { a = b; b = c; c = d; d = a } return a + b * 10 + c * 100 + d * 1000 }
		function props(n) { var o = { a: 1, b: 2 }; for (var j = 0; j < n; j++) { o.a = j; o.b = o.a + 1; o.a += 2 } return o.a + o.b }
		function elems(n) { var t = []; for (var i = 0; i < 10; i++) t[i] = i; for (var j = 0; j < n; j++) { t[0] = j; t[1] = t[0] * 2 } return t.join() }
		function globals(n) { for (var j = 0; j < n; j++) g = g + j; return g }
		function P(x) { this.x = x }
		P.prototype.sum = function (k) { var s = 0; for (var j = 0; j < k; j++) s += this.same(this.x); return s };
		P.prototype.same = function (k) { return k };
		function method(n) { var o = new P(3), s = 0; for (var j = 0; j < n; j++) s += o.sum(2); return s }
		function reduce(n) { var r = [1, 2, 3], calls = 0, s = 0; for (var j = 0; j < n; j++) s += r.reduce((a, x) => { calls++; return a + x }, 0); return s * 1000 + calls }
		function cmp(a, b) { return [a == b, a != null, a === b, a < b, b >= a, a == null].join() }
		function post(n) { var i = 0, a = []; while (i < n) a[i] = i++; return a.join() + i }
		function dead() { let f = () => v; try { f() } catch (e) { return e instanceof ReferenceError } }
		function extra(a) { var x; return [a, x].join() }
		function ops(o) { var r = [o instanceof P, "x" in o, delete o.x, "x" in o, delete o["y"]]; return r.join() }
		function thrower(k) { if (k > 1) throw new RangeError("k " + k); return k }
		function sw(v) { var out = ""; switch (v) { case 1: out += "a"; case 2: out += "b"; break; case "s": out += "s"; break; default: out += "d" } return out }
		function args(a, b) { arguments[0] = 9; return [a, arguments.length, arguments[2], b].join() }
		function fwd() { return args.apply(null, arguments) }
		function C(a) { var t = a * 2; this.a = a; this.b = t }
		C.prototype.m = function () { return this.a + this.b };
		function L(x, y) { this.x = x; this.y = y }
		function O() { this.x = 1; return { y: 2 } }
		function A() { this.n = arguments.length }
		function upd() { var o = { a: 1, s: "5", t: "5" }, j = 2; o.a += j; o.a++; o.s++; o.t += 1; o.u++; return [o.a, o.s, o.t, o.u].join() }
		function NT() { var a = () => new.target; this.t = a() === NT; this.u = a() }
		function lits() { var x = [1, true, null, undefined, -2, "s"], y = [1, true, null, undefined, -2, "s"]; y[0] = 5; return x.join() + "/" + y.join() }
		function initSome(p) { var a, b; if (p) a = { x: 1 }; b = 2; return a === undefined }
		function initBoth(p) { var a; if (p) a = 1; else a = 2; return a }
		function initLoop(n) { var i, a; for (i = 0; i < n; i++) a = i; return a === undefined }
		function initOwned(n) { var a = n * 3n; a = a * 2n; return a }
		function initializers() {
			var keep = (1n << 256n) + 11n;
			for (var i = 0; i < 100; i++) {
				initSome(true); initLoop(3); initOwned(keep);
				if (!initSome(false) || !initLoop(0) || initBoth(i & 1) !== (i & 1 ? 1 : 2)) return false;
			}
			return keep === (1n << 256n) + 11n;
		}
		function build() { var c = new C(3), l = new L(1, 2), o = new O(), a = new A(1, 2, 3);
			var nt = new NT(), plain = {}; NT.call(plain);
			return [c.m(), c instanceof C, Object.getPrototypeOf(c) === C.prototype, l.x + l.y, o.y, o.x, a.n, nt.t, plain.t, plain.u, lits(), upd()].join() }
		[fib(15), locals(7), props(9), elems(5), globals(10), method(4), reduce(5), cmp(1, "1"), cmp(null, undefined), post(3), dead(),
		 extra(1, 2), ops(new P(1)), (function () { try { thrower(5) } catch (e) { return e.message } })(), thrower(1),
		 sw(1) + sw(2) + sw("s") + sw(7), args(1, 2, 3), fwd(4, 5), build(), initializers()].join(" ")`
	const want = "610 2432 19 4,8,2,3,4,5,6,7,8,9 45 24 30015 true,true,false,false,true,false true,false,false,false,false,true 0,1,23 true " +
		"1, true,true,true,false,true k 5 1 abbsd 9,3,3,2 9,2,,5 9,true,true,3,2,,3,true,false,,1,true,,,-2,s/5,true,,,-2,s,4,6,51,NaN true"
	// Each run its own compile: a function keeps the form its first
	// run gave it.
	fn := compileForTest(t, src)
	before := RegsBuilt()
	r := newTestRuntime(t, Config{})
	v, err := r.Run(fn)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if built := RegsBuilt() - before; built < 15 {
		t.Errorf("only %d functions ran as register code", built)
	}
	r.Close()
}

// TestRegSkipInitStaleFrames runs functions whose bindings are read before
// they are written, or by what is not the code's own, in frames a call just
// before filled with values, so that an entry store left out (SkipInit)
// where it was needed shows that call's value: a let in its dead zone, a
// var a closure reads first, a finally block's, a generator's, one read
// beside arguments; and one written before every read, whose stores are
// left out.
func TestRegSkipInitStaleFrames(t *testing.T) {
	t.Parallel()
	const src = `
		function fill() { var a = "stale", b = "stale", c = "stale", d = "stale", e = "stale", f = "stale"; return a + b + c + d + e + f }
		function tdz(p) { if (p) { try { return x } catch (e) { return e instanceof ReferenceError } } let x = 1; return x }
		function captured() { var get = () => v; var r = get(); var v = 2; return r }
		function fin(p) { var a; try { if (p) throw 1; a = 1 } catch (e) {} finally { return a } }
		function* gen() { var a; yield a; a = 1; yield a }
		function args() { var a; if (arguments.length > 1) a = 1; return a }
		function written(p) { var a, b; a = p; b = a + 1; return b }
		function run(g, p) { fill(); return g(p) }
		var out = [];
		for (var i = 0; i < 3; i++)
			out.push(run(tdz, true), run(captured), run(fin, true), run(gen).next().value, run(args), run(written, i));
		out.join()`
	const want = "true,,,,,1,true,,,,,2,true,,,,,3"
	fn := compileForTest(t, src)
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(fn)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// TestRegFrameErrors pins a register frame's errors: the error a slow
// path throws, its position in a stack trace through register frames, and
// a binding read in its dead zone.
func TestRegFrameErrors(t *testing.T) {
	t.Parallel()
	const src = `
		function inner(o) { return o.x.y }
		function outer(o) { return inner(o) + 1 }
		function dead() { let f = () => v; f(); let v = 1; return v }
		var out = [];
		try { outer({}) } catch (e) { out.push(e instanceof TypeError, /inner/.test(e.stack), /outer/.test(e.stack)) }
		try { dead() } catch (e) { out.push(e instanceof ReferenceError) }
		out.join()`
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "true,true,true,true"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	r.Close()
}

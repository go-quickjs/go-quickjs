package vm

import "testing"

// privateInSrc asks #x in o of each kind of private member -- a field, a
// method, an accessor, the static ones -- of objects that have it and
// objects that do not: a subclass's, of layouts of their own, more of them
// than a site remembers; an object of another evaluation of the class,
// whose names differ though its code and sites are the same; one that only
// inherits from an object with the member; an array; a dictionary; a proxy
// of an object with the member, which has none itself, and a proxy given
// one by a constructor that returns it, no trap called for either; and of
// what is no object, which throws. Each question is a loop of its own,
// asked over the same objects as often as the test wants.
const privateInSrc = `
	function make() {
		return class {
			#f = 1;
			#m() { return 1 }
			get #g() { return 1 }
			set #w(v) {}
			static #s = 1;
			static #t() {}
			static f(o) { return #f in o }
			static m(o) { return #m in o }
			static g(o) { return #g in o }
			static w(o) { return #w in o }
			static s(o) { return #s in o }
			static t(o) { return #t in o }
		}
	}
	var A = make(), A2 = make(), traps = 0;
	class B extends A { x = 1 }
	class Give { constructor(o) { return o } }
	class P extends Give { #p = 1; static p(o) { return #p in o } }
	var trap = { has() { traps++ }, get() { traps++ }, getOwnPropertyDescriptor() { traps++ }, getPrototypeOf() { traps++; return null } };
	var given = new Proxy({}, trap), dict = new A();
	new P(given);
	for (var i = 0; i < 60; i++) dict["k" + i] = i;
	for (var i = 0; i < 60; i += 2) delete dict["k" + i];
	var many = [];
	for (var i = 0; i < 24; i++) { var o = new A(); o["n" + i] = 1; many.push(o); }
	var objects = [new A(), new B(), {}, Object.create(new A()), [], dict, new Proxy(new A(), trap), new A2(), A, A2, B];
	function ask(f, list, n) {
		var s = "";
		for (var k = 0; k < n; k++) {
			s = "";
			for (var i = 0; i < list.length; i++) s += f(list[i]) ? 1 : 0;
		}
		return s;
	}
	function count(f, o, n) {
		var c = 0;
		for (var i = 0; i < n; i++) if (f(o)) c++;
		return c;
	}
	function countOf(f, list, n) {
		var c = 0;
		for (var i = 0; i < n; i++) for (var j = 0; j < list.length; j++) if (f(list[j])) c++;
		return c;
	}
	function refused(f) {
		var s = [];
		[1, "a", null, undefined, true, Symbol("q"), 1n].forEach(function (v) {
			try { s.push(f(v)); } catch (e) { s.push(e.name + ": " + e.message); }
		});
		return s.join("; ");
	}
	function main(n) {
		var s = [];
		[A.f, A.m, A.g, A.w, A.s, A.t, A2.f, A2.s].forEach(function (f) { s.push(ask(f, objects, n)); });
		s.push(ask(A.f, many, n), ask(P.p, [given, new Proxy(given, trap), {}], n), traps);
		return s.join(" ");
	}
`

// privateInWant is privateInSrc's main's answer, whatever n.
const privateInWant = "11000100000 11000100000 11000100000 11000100000 00000000100 00000000100 " +
	"00000001000 00000000010 111111111111111111111111 100 0"

// privateInRefused is what #x in v throws of each value that is no object.
const privateInRefused = `TypeError: the right operand of "in" must be an object, not 1; ` +
	`TypeError: the right operand of "in" must be an object, not "a"; ` +
	`TypeError: the right operand of "in" must be an object, not null; ` +
	`TypeError: the right operand of "in" must be an object, not undefined; ` +
	`TypeError: the right operand of "in" must be an object, not true; ` +
	`TypeError: the right operand of "in" must be an object, not symbol; ` +
	`TypeError: the right operand of "in" must be an object, not bigint`

// privateInCheck runs privateInSrc's main over and over in r and holds each
// answer, and what the operator throws, to what they are.
func privateInCheck(t *testing.T, r *Runtime, rounds int) {
	t.Helper()
	if _, err := r.Run(compileForTest(t, privateInSrc)); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{{"main(3)", privateInWant}, {"refused(A.f)", privateInRefused}, {"refused(A.s)", privateInRefused}} {
		prog := compileForTest(t, c[0])
		for i := range rounds {
			v, err := r.Run(prog)
			if err != nil {
				t.Fatalf("%s, round %d: %v", c[0], i, err)
			}
			if got := r.strGo(v.String()); got != c[1] {
				t.Fatalf("%s, round %d:\n got %s\nwant %s", c[0], i, got, c[1])
			}
		}
	}
}

// #x in o in the interpreter, on its native handlers and on the Go table.
func TestPrivateIn(t *testing.T) {
	t.Parallel()
	for name, native := range map[string]bool{"native handlers": true, "Go handlers": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			privateInCheck(t, newTestRuntime(t, Config{}.withNative(native)), 4)
		})
	}
}

package vm

import (
	"strings"
	"testing"
)

// privateAccessorSrc reads and writes private accessors: of an instance, of
// a subclass's, of layouts more than a site remembers, static ones, of
// another evaluation of the class, whose names differ though its code and
// sites are the same, and of a dictionary; a getter of constants, of a
// field, one too large to inline and one that throws; a setter whose answer
// is dropped; updates and logical assignments; a missing half, and objects
// without the member, which throw. Its functions are asked over and over.
const privateAccessorSrc = `
	var log = 0;
	function make(tag) {
		return class {
			#v = 1; pad = 0;
			get #x() { return this.#v }
			set #x(v) { this.#v = v; return 99 }
			get #tag() { return tag }
			set #only(v) { this.#v = v * 2 }
			get #big() { var s = 0; for (var i = 0; i < 3; i++) s += this.#v * i; try { s += arguments.length } finally { s++ } return s }
			get #bad() { log++; if (this.#v < 0) throw new RangeError("bad " + this.#v); return this.#v }
			set #bad(v) { log++; if (v < 0) throw new RangeError("set " + v); this.#v = v }
			static #s = 5;
			static get #sx() { return this.#s }
			static set #sx(v) { this.#s = v }
			static read(o) { return o.#x }
			static write(o, v) { return o.#x = v }
			static tag(o) { return o.#tag }
			static update(o) { o.#x += 2; o.#x++; --o.#x; return o.#x }
			static logical(o) { o.#x ||= 7; o.#x &&= o.#x + 1; o.#x ??= 0; return o.#x }
			static only(o, v) { o.#only = v; return o.#x }
			static readOnly(o) { return o.#only }
			static writeTag(o) { o.#tag = 1 }
			static big(o) { return o.#big }
			static bad(o) { return o.#bad }
			static setBad(o, v) { o.#bad = v; return o.#x }
			static caught(o, v) { try { o.#bad = v; return o.#bad } catch (e) { return e.message + o.#x } finally { log += 10 } }
			static stat(v) { this.#sx = v; return this.#sx }
			static call(o) { return o.#fn(2) }
			get #fn() { return function (k) { return this.#v + k } }
		}
	}
	var A = make("a"), A2 = make("b");
	class B extends A { x = 1 }
	var dict = new A();
	for (var i = 0; i < 60; i++) dict["k" + i] = i;
	for (var i = 0; i < 60; i += 2) delete dict["k" + i];
	var many = [];
	for (var i = 0; i < 24; i++) { var o = new A(); o["n" + i] = 1; many.push(o); }
	function count(f, list, n) {
		var c = 0;
		for (var i = 0; i < n; i++) c += f(list[i % list.length], i);
		return c;
	}
	function thrown(f, o, v) { try { return String(f(o, v)) } catch (e) { return e.name + ": " + e.message } }
	function main(n) {
		var s = [];
		log = 0;
		[[new A()], [new A(), new B()], many, [dict], [new A(), new A2()]].forEach(function (list) {
			var K = list[1] instanceof A2 ? A2 : A;
			var own = list.filter(function (o) { return o instanceof K });
			s.push(count(K.write, own, n), count(K.read, own, n), count(K.update, own, n), count(K.logical, own, n),
				count(K.only, own, n), count(K.big, own, n), count(K.bad, own, n), count(K.setBad, own, n), K.tag(own[0]), K.call(own[0]));
		});
		s.push(A.stat(3) + A2.stat(4));
		var a = new A();
		for (var i = 0; i < n; i++) s.push(A.caught(a, i % 3 - 1));
		[[A.readOnly, a], [A.writeTag, a], [A.read, {}], [A.write, new A2(), 1], [A2.read, a], [A.read, Object.create(a)], [A.setBad, a, -4],
			[A.read, new Proxy(a, {})], [A.tag, 1]].forEach(function (c) { s.push(thrown(c[0], c[1], c[2])) });
		return s.join(" ") + " " + log;
	}
`

// privateAccessorWant is privateAccessorSrc's main(9)'s answer.
const privateAccessorWant = "36 72 162 279 72 441 144 36 a 10 36 68 118 175 72 417 136 36 a 10 36 36 54 63 72 225 72 36 a 2 36 72 162 279 72 441 144 36 a 10 36 72 162 279 72 441 144 36 b 10 7 set -11 0 1 set -11 0 1 set -11 0 1 " +
	"TypeError: private member #only has no getter " +
	"TypeError: private member #tag has no setter " +
	"TypeError: private member #x is not present on this object " +
	"TypeError: private member #x is not present on this object " +
	"TypeError: private member #x is not present on this object " +
	"TypeError: private member #x is not present on this object " +
	"RangeError: set -4 " +
	"TypeError: private member #x is not present on this object " +
	"TypeError: cannot read a private member of 1 196"

// privateAccessorCheck runs privateAccessorSrc's main over and over in r
// and holds each answer to what it is.
func privateAccessorCheck(t *testing.T, r *Runtime, rounds int) {
	t.Helper()
	if _, err := r.Run(compileForTest(t, privateAccessorSrc)); err != nil {
		t.Fatal(err)
	}
	prog := compileForTest(t, "main(9)")
	for i := range rounds {
		v, err := r.Run(prog)
		if err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
		if got := r.strGo(v.String()); got != privateAccessorWant {
			t.Fatalf("round %d:\n got %s\nwant %s", i, got, privateAccessorWant)
		}
	}
}

// privateAccessorEdgeSrc asks what TestPrivateAccessors' script asks of
// members with both halves of the rest: a getter without a setter and a
// setter without a getter, in every form that reads and writes, the
// compound and logical assignments, destructuring and a loop's target
// included, with what each evaluates before it throws; static ones, which a
// subclass has not; accessors that throw, that enter their own site again,
// for the same object and for another, and that give the object a new
// layout. main asks each form n times of objects that have the member and
// then of what does not have it: an ordinary object, one inheriting from an
// instance, a number, the class.
const privateAccessorEdgeSrc = `
	var log = [];
	function note(v) { log.push(v); return v }
	class S {
		constructor(v, next) { this.v = v; this.next = next }
		#f = 0;
		get #g() { return this.v }
		set #s(v) { log.push("s" + v); this.v = v }
		get #x() { return this.v } set #x(v) { this.v = v }
		get #bad() { if (this.v < 0) throw new RangeError("got " + this.v); return this.v }
		set #bad(v) { this.v = v }
		get #sum() { return this.next ? this.v + this.next.#sum : this.v }
		get #fact() { return this.v <= 1 ? 1 : this.v-- * this.#fact }
		set #down(v) { this.v += v; if (v > 0) this.#down = v - 1 }
		get #grow() { this["k" + this.v] = this.v; return this.v } set #grow(v) { this.v = v }
		get #deep() { return this.#deep + 1 }
		static get #sg() { return this.n } static #sn = 0;
		static set #ss(v) { this.n = v }
		static get #sx() { return this.n } static set #sx(v) { this.n = v }
		static fns = {
			readG: o => o.#g, writeG: o => o.#g = note("r"), addG: o => o.#g += note(1), incG: o => o.#g++, preG: o => --o.#g,
			orG: o => o.#g ||= note(2), andG: o => o.#g &&= note(3), nullG: o => o.#g ??= note(4),
			destG: o => { [o.#g] = [note(5)] }, forG: o => { for (o.#g of [note(6), 7]); },
			readS: o => o.#s, writeS: o => o.#s = 5, addS: o => o.#s += note(1), incS: o => o.#s++, orS: o => o.#s ||= note(2),
			nullS: o => o.#s ??= note(3), destS: o => { ({ a: o.#s } = { a: 8 }); return o.v }, forS: o => { for (o.#s of [1, 9]); return o.v },
			callG: o => o.#g(), optG: o => o?.#g, hasG: o => #g in o, hasS: o => #s in o,
			readX: o => o.#x, writeX: o => o.#x = 4, addX: o => o.#x += 2, incX: o => o.#x++,
			trace: o => { try { return o.#bad } catch (e) { return e.stack.match(/ at .*? \(/g).slice(0, 2).join("") } },
			bad: o => o.#bad, caught: o => { try { return o.#bad } catch (e) { return e.message } finally { log.push("f") } },
			badAdd: o => o.#bad += note(1), sum: o => o.#sum, fact: o => o.#fact, down: o => { o.#down = 3; return o.v },
			grow: o => { o.#grow += 1; o.#grow += 1; return Object.keys(o).join() },
		};
		static stats = {
			sg: C => C.#sg, sgw: C => C.#sg = note(1), sga: C => C.#sg += note(2), ss: C => C.#ss, ssw: C => { C.#ss = 3; return C.n },
			ssi: C => C.#ss++, sx: C => { C.#sx = 6; C.#sx += 2; C.#sx++; return C.#sx }, sub: C => class extends C { static n = 1 },
		};
		static deep(o) { return o.#deep }
	}
	S.n = 2;
	class T extends S { constructor(v, next) { super(v, next); this.w = 1 } }
	class U extends S { static n = 1 }
	function one(f, o) {
		var v; log.length = 0;
		try { v = String(f(o)) } catch (e) { v = e.name + ": " + e.message }
		return v + (log.length ? " [" + log + "]" : "");
	}
	// Each function is asked of objects with the member until its site knows
	// them, then of what does not have it, and of the first ones again.
	function main(n) {
		var out = [];
		for (var name in S.fns) {
			var f = S.fns[name], last = [];
			for (var i = 0; i < n; i++) last = [one(f, new S(3, new T(4, new S(5)))), one(f, new T(-2, new S(1)))];
			last.push(one(f, {}), one(f, Object.create(new S(1))), one(f, 7), one(f, S), one(f, new S(0)));
			out.push(name + ": " + last.join(" | "));
		}
		for (var name in S.stats) {
			if (name === "sub") continue;
			var f = S.stats[name], last = [];
			for (var i = 0; i < n; i++) { S.n = 2; last = [one(f, S)] }
			last.push(one(f, U), one(f, new S(1)), one(f, T), one(f, S));
			out.push(name + ": " + last.join(" | "));
		}
		return out.join("\n");
	}
	function tooDeep() { try { return S.deep(new S(1)) } catch (e) { return e.name + ": " + e.message } }
`

// privateAccessorEdgeWant is privateAccessorEdgeSrc's main's answer, each
// line a form and its member, and in it what privateAccessorErrors spells
// out for the member. The values are Node's; trace's are the functions on
// the error's stack.
const privateAccessorEdgeWant = `
readG #g: 3 | -2 | absent | absent | unreadable | absent | 0
writeG #g: setterless [r] | setterless [r] | absent [r] | absent [r] | unwritable [r] | absent [r] | setterless [r]
addG #g: setterless [1] | setterless [1] | absent | absent | unreadable | absent | setterless [1]
incG #g: setterless | setterless | absent | absent | unreadable | absent | setterless
preG #g: setterless | setterless | absent | absent | unreadable | absent | setterless
orG #g: 3 | -2 | absent | absent | unreadable | absent | setterless [2]
andG #g: setterless [3] | setterless [3] | absent | absent | unreadable | absent | 0
nullG #g: 3 | -2 | absent | absent | unreadable | absent | 0
destG #g: setterless [5] | setterless [5] | absent [5] | absent [5] | unwritable [5] | absent [5] | setterless [5]
forG #g: setterless [6] | setterless [6] | absent [6] | absent [6] | unwritable [6] | absent [6] | setterless [6]
readS #s: getterless | getterless | absent | absent | unreadable | absent | getterless
writeS #s: 5 [s5] | 5 [s5] | absent | absent | unwritable | absent | 5 [s5]
addS #s: getterless | getterless | absent | absent | unreadable | absent | getterless
incS #s: getterless | getterless | absent | absent | unreadable | absent | getterless
orS #s: getterless | getterless | absent | absent | unreadable | absent | getterless
nullS #s: getterless | getterless | absent | absent | unreadable | absent | getterless
destS #s: 8 [s8] | 8 [s8] | absent | absent | unwritable | absent | 8 [s8]
forS #s: 9 [s1,s9] | 9 [s1,s9] | absent | absent | unwritable | absent | 9 [s1,s9]
callG #g: TypeError: 3 is not a function | TypeError: -2 is not a function | absent | absent | unreadable | absent | TypeError: 0 is not a function
optG #g: 3 | -2 | absent | absent | unreadable | absent | 0
hasG #g: true | true | false | false | TypeError: the right operand of "in" must be an object, not 7 | false | true
hasS #s: true | true | false | false | TypeError: the right operand of "in" must be an object, not 7 | false | true
readX #x: 3 | -2 | absent | absent | unreadable | absent | 0
writeX #x: 4 | 4 | absent | absent | unwritable | absent | 4
addX #x: 5 | 0 | absent | absent | unreadable | absent | 2
incX #x: 3 | -2 | absent | absent | unreadable | absent | 0
trace #bad: 3 |  at T.get #bad ( at trace ( |  at trace ( at one ( |  at trace ( at one ( |  at trace ( at one ( |  at trace ( at one ( | 0
bad #bad: 3 | RangeError: got -2 | absent | absent | unreadable | absent | 0
caught #bad: 3 [f] | got -2 [f] | private member #bad is not present on this object [f] | private member #bad is not present on this object [f] | cannot read a private member of 7 [f] | private member #bad is not present on this object [f] | 0 [f]
badAdd #bad: 4 [1] | RangeError: got -2 | absent | absent | unreadable | absent | 1 [1]
sum #sum: 12 | -1 | absent | absent | unreadable | absent | 0
fact #fact: 6 | 1 | absent | absent | unreadable | absent | 1
down #down: 9 | 4 | absent | absent | unwritable | absent | 6
grow #grow: v,next,k3,k4 | v,next,w,k-2,k-1 | absent | absent | unreadable | absent | v,next,k0,k1
sg #sg: 2 | absent | absent | absent | 2
sgw #sg: setterless [1] | absent [1] | absent [1] | absent [1] | setterless [1]
sga #sg: setterless [2] | absent | absent | absent | setterless [2]
ss #ss: getterless | absent | absent | absent | getterless
ssw #ss: 3 | absent | absent | absent | 3
ssi #ss: getterless | absent | absent | absent | getterless
sx #sx: 9 | absent | absent | absent | 9
`

// privateAccessorErrors are the errors of a private member's use.
var privateAccessorErrors = [][2]string{
	{"absent", "TypeError: private member % is not present on this object"},
	{"getterless", "TypeError: private member % has no getter"},
	{"setterless", "TypeError: private member % has no setter"},
	{"unreadable", "TypeError: cannot read a private member of 7"},
	{"unwritable", "TypeError: cannot write a private member of 7"},
}

// privateAccessorEdgeLines are the lines of main's answer.
func privateAccessorEdgeLines() []string {
	lines := strings.Split(strings.TrimSpace(privateAccessorEdgeWant), "\n")
	for i, line := range lines {
		head, answers, _ := strings.Cut(line, ": ")
		form, member, _ := strings.Cut(head, " ")
		for _, e := range privateAccessorErrors {
			answers = strings.ReplaceAll(answers, e[0], strings.ReplaceAll(e[1], "%", member))
		}
		lines[i] = form + ": " + answers
	}
	return lines
}

// privateAccessorEdgeCheck runs privateAccessorEdgeSrc's main over and over
// in r and holds each line to what it is, then a getter that calls itself
// without end to a RangeError.
func privateAccessorEdgeCheck(t *testing.T, r *Runtime, rounds int) {
	t.Helper()
	if _, err := r.Run(compileForTest(t, privateAccessorEdgeSrc)); err != nil {
		t.Fatal(err)
	}
	want := privateAccessorEdgeLines()
	for i := range rounds {
		v, err := r.Run(compileForTest(t, "main(5)"))
		if err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
		got := strings.Split(r.strGo(v.String()), "\n")
		if len(got) != len(want) {
			t.Fatalf("round %d: %d lines, want %d", i, len(got), len(want))
		}
		for j, line := range got {
			if line != want[j] {
				t.Errorf("round %d:\n got %s\nwant %s", i, line, want[j])
			}
		}
		if t.Failed() {
			return
		}
	}
	v, err := r.Run(compileForTest(t, "tooDeep()"))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "RangeError: maximum call stack size exceeded" {
		t.Errorf("a getter without end: %s", got)
	}
}

// A private accessor's read calls its getter and its write its setter,
// with the object as their this, on the native handlers and the Go table;
// a missing half and an object without the member throw.
func TestPrivateAccessors(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		privateAccessorCheck(t, newTestRuntime(t, Config{}.withNative(native)), 3)
	}
}

// What privateAccessorEdgeSrc asks, on the native handlers and the Go table.
func TestPrivateAccessorEdges(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		privateAccessorEdgeCheck(t, newTestRuntime(t, Config{}.withNative(native)), 3)
	}
}

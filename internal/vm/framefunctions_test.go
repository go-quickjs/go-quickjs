package vm

import (
	"fmt"
	"testing"
)

// frameFunctionsSrc's cases each have a function below probe that runs
// another function's code than its frame might say: a class without a
// constructor of its own, whose construction runs its parent's; a bound
// function, a proxy, Reflect.construct with another new.target; a function
// apply hands its arguments on to; closures of one template; a frame given
// up at a call in tail position. probe tells, of each frame below it up to
// the case's, whether it constructs, its function's name, its receiver's
// type, its function object and its receiver if it has a name, and who
// called probe. run gives what was seen over n turns, once each.
const frameFunctionsSrc = `
var frames = null, until = probe;
function idOf(f) {
	if (typeof f !== "function") return "" + f;
	return f.tag || f.name;
}
function probe(n) {
	var old = Error.prepareStackTrace;
	Error.prepareStackTrace = function (e, sites) { collect(); return sites };
	var o = {};
	Error.captureStackTrace(o, until);
	var sites = o.stack;
	collect();
	Error.prepareStackTrace = old;
	var out = [];
	for (var i = 0; i < sites.length; i++) {
		var s = sites[i], th = s.getThis(), name = s.getFunctionName();
		if (name === "run") break;
		out.push((s.isConstructor() ? "new " : "") + name + " " + s.getTypeName() + " " + idOf(s.getFunction()) + (th && th.nm ? " " + th.nm : ""));
	}
	frames = out.join(", ") + "; caller " + idOf(probe.caller);
	return n;
}
function work(x) { var s = 0; for (var i = 0; i < 3; i++) { s += x * i; s ^= i; s += x | i; s ^= x & 7 } return s }
var cases = {};
class A { constructor(n) { this.a = probe(n) + work(n) } m(n) { return probe(n) + work(n) } }
class B extends A {}
class C extends B {}
class D extends B { constructor(n) { super(n); this.d = work(n) } }
class E extends D {}
class T { constructor(n) { this.t = new.target.name; probe(n); work(n) } }
class U extends T {}
class V extends U {}
class F extends A { f = work(1) }
class G extends F {}
class P extends A { #p() { return 1 } q() { return this.#p() } }
class Q extends P {}
function S(n) { this.a = probe(n) + work(n) }
class SB extends S {}
class SC extends SB {}
class R extends A {}
cases.A = function (i) { return new A(i).a };
cases.B = function (i) { return new B(i).a };
cases.C = function (i) { return new C(i).a };
cases.D = function (i) { return new D(i).d };
cases.E = function (i) { return new E(i).d };
cases.U = function (i) { return new U(i).t };
cases.V = function (i) { return new V(i).t };
cases.G = function (i) { return new G(i).a };
cases.Q = function (i) { return new Q(i).a };
cases.SB = function (i) { return new SB(i).a };
cases.SC = function (i) { return new SC(i).a };
function from(f, K, i) { until = f; try { return new K(i).a } finally { until = probe } }
cases.until = function (i) { return from(B, B, i) };
cases.untilSkipped = function (i) { return from(B, D, i) };
cases.untilA = function (i) { return from(A, B, i) };
cases.either = function (i) { return new (i & 1 ? B : R)(i).a };
cases.construct = function (i) { return Reflect.construct(B, [i], C).a };
cases.spread = function (i) { return new B(...[i]).a };
cases.proxy = function (i) { return new PB(i).a };
cases.callback = function (i) { return [i].map(function cb(x) { return new B(x).a })[0] };
cases.method = function (i) { return new B(i).m(i) };
var PB = new Proxy(B, {});
var bo = { nm: "bo" };
function target(a, b) { return probe(a) + work(b) + (this.nm ? 1 : 0) }
function forward() { return target.apply(this, arguments) }
var wo = { nm: "wo", forward: forward }, bound = target.bind(bo, 3), Bound = B.bind(null, 4);
cases.bound = function (i) { return bound(i) };
cases.boundClass = function (i) { return new Bound(i).a };
cases.call = function (i) { return target.call(bo, i, 2) };
cases.apply = function (i) { return target.apply(bo, [i, 2]) };
cases.reflectApply = function (i) { return Reflect.apply(target, bo, [i, 2]) };
cases.forward = function (i) { return wo.forward(i, 2) };
function make(j) { var f = function inner(k) { return j + probe(k) + work(k) }; f.tag = "inner" + j; return f }
var made = [make(0), make(1), make(2)];
cases.template0 = function (i) { return made[1](i) + made[0](i) };
cases.template1 = function (i) { return made[0](i) + made[1](i) };
cases.template2 = function (i) { return made[i % 2](i) + made[2](i) };
cases.fresh = function (i) { return make("f")(i) };
function t1(n) { "use strict"; return n ? t2(n - 1) : probe(n) }
function t2(n) { return t1(n) }
cases.tail = function (i) { return t2(2) };
var acc = { nm: "acc", get v() { return probe(1) + work(2) } };
cases.getter = function (i) { return acc.v };
class Err extends Error {}
class Err2 extends Err {}
cases.error = function (i) {
	var e = new Err2("q");
	collect();
	frames = e.stack.split("\n").slice(0, 2).join(",").replace(/\(.*/, "");
	collect();
	return i;
};
if (!globalThis.collect) globalThis.collect = () => {};
`

// frameFunctionsAsm's are linked asm.js functions, which typed code runs
// under a closure of its own (asmTwin), its loop deep enough to call itself.
const frameFunctionsAsm = `
function Mod(stdlib, foreign, heap) {
	"use asm";
	var p = foreign.p;
	function f(n) {
		n = n | 0;
		var a = 0;
		if ((n | 0) < 2) { a = p(n | 0) | 0; return a | 0 }
		a = f((n - 1) | 0) | 0;
		return (a + (f((n - 2) | 0) | 0)) | 0;
	}
	function top(n) { n = n | 0; return f(n | 0) | 0 }
	return { top: top, f: f };
}
var asm = Mod(globalThis, { p: probeAsm }, new ArrayBuffer(65536));
function probeAsm(n) { probe(n); frames += ", of f " + idOf(asm.f.caller) + ", of probeAsm " + idOf(probeAsm.caller); return n }
cases.asm = function (i) { return asm.top(3) };
cases.asmCallback = function (i) { return [3].map(asm.f)[0] };
`

const frameFunctionsRun = `
for (var k in cases) cases[k].tag = k;
function run(k, n) {
	var f = cases[k], seen = [];
	for (var i = 0; i < n; i++) { f(i); if (seen.indexOf(frames) < 0) seen.push(frames) }
	return seen.join(" // ");
}
`

// frameFunctionsWant is what each case's frames are: Node 24's answers, but
// for asm.js functions', which V8 runs as WebAssembly, with an index for a
// function object. Of a chain of classes without constructors of their own
// V8 shows the one new named alone, as a super() constructs with the first
// past them that has one.
var frameFunctionsWant = [][2]string{
	{"A", "new A null undefined, cases.A null undefined; caller null"},
	{"B", "new A null undefined, new B null undefined, cases.B null undefined; caller null"},
	{"C", "new A null undefined, new C null undefined, cases.C null undefined; caller null"},
	{"D", "new A null undefined, new D null undefined, cases.D null undefined; caller null"},
	{"E", "new A null undefined, new D null undefined, new E null undefined, cases.E null undefined; caller null"},
	{"U", "new T null undefined, new U null undefined, cases.U null undefined; caller null"},
	{"V", "new T null undefined, new V null undefined, cases.V null undefined; caller null"},
	{"G", "new A null undefined, new F null undefined, new G null undefined, cases.G null undefined; caller null"},
	{"Q", "new A null undefined, new P null undefined, new Q null undefined, cases.Q null undefined; caller null"},
	{"SB", "new S null S, new SB null undefined, cases.SB null undefined; caller S"},
	{"SC", "new S null S, new SC null undefined, cases.SC null undefined; caller S"},
	{"until", "from null from, cases.until null until; caller null"},
	{"untilSkipped", "; caller null"},
	{"untilA", "new B null undefined, from null undefined, cases.untilA null undefined; caller null"},
	{"either", "new A null undefined, new R null undefined, cases.either null undefined; caller null // new A null undefined, new B null undefined, cases.either null undefined; caller null"},
	{"construct", "new A null undefined, new B null undefined, cases.construct null undefined; caller null"},
	{"spread", "new A null undefined, new B null undefined, cases.spread null undefined; caller null"},
	{"proxy", "new A null undefined, new B null undefined, cases.proxy null undefined; caller null"},
	{"callback", "new A null undefined, new B null undefined, cb null undefined, map Array undefined, cases.callback null undefined; caller null"},
	{"method", "m B undefined, cases.method null undefined; caller null"},
	{"bound", "target Object target bo, cases.bound null bound; caller target"},
	{"boundClass", "new A null undefined, new B null undefined, cases.boundClass null undefined; caller null"},
	{"call", "target Object target bo, cases.call null call; caller target"},
	{"apply", "target Object target bo, cases.apply null apply; caller target"},
	{"reflectApply", "target Object target bo, cases.reflectApply null reflectApply; caller target"},
	{"forward", "target Object target wo, forward Object forward wo, cases.forward null forward; caller target"},
	{"template0", "inner Array inner0, cases.template0 null template0; caller inner0"},
	{"template1", "inner Array inner1, cases.template1 null template1; caller inner1"},
	{"template2", "inner Array inner2, cases.template2 null template2; caller inner2"},
	{"fresh", "inner null innerf, cases.fresh null fresh; caller innerf"},
	{"tail", "t1 null undefined, t2 null undefined, t1 null undefined, t2 null undefined, t1 null undefined, t2 null undefined, cases.tail null undefined; caller null"},
	{"getter", "get v Object get v acc, cases.getter null getter; caller get v"},
	{"error", "Error: q,    at cases.error "},
	{"asm", "probeAsm null probeAsm, f null f, f null f, top Object top, cases.asm null asm; caller probeAsm, of f f, of probeAsm f"},
	{"asmCallback", "probeAsm null probeAsm, f null f, f null f, map Array undefined, cases.asmCallback null undefined; caller probeAsm, of f f, of probeAsm f"},
}

// TestFrameFunctions pins what a CallSite, a function's caller and an
// error's stack say of frames that run another function's code, with the
// native handlers and with the Go table. A trace is made old before its text, or
// the array of its CallSites, is, and must tell of it: collect() looks.
func TestFrameFunctions(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			checks := heapChecksDefault
			checks.Poison, checks.Remembered = true, 1
			c := Config{}.withNative(native)
			if c.test == nil {
				c.test = &testConfig{}
			}
			c.test.heapChecks = &checks
			r := newTestRuntime(t, c)
			defer r.Close()
			collectToldForTest(t, r)
			frameFunctionsCheck(t, r, 3)
		})
	}
}

// frameFunctionsCheck runs every case n turns in r and compares what its
// frames were, at each of them, with frameFunctionsWant.
func frameFunctionsCheck(t *testing.T, r *Runtime, n int) {
	t.Helper()
	if _, err := r.Run(compileForTest(t, frameFunctionsSrc+frameFunctionsAsm+frameFunctionsRun)); err != nil {
		t.Fatal(err)
	}
	for _, c := range frameFunctionsWant {
		v, err := r.Run(compileForTest(t, fmt.Sprintf("run(%q, %d)", c[0], n)))
		if err != nil {
			t.Errorf("%s: %v", c[0], err)
		} else if got := r.strGo(v.String()); got != c[1] {
			t.Errorf("%s:\n\t%s, want\n\t%s", c[0], got, c[1])
		}
	}
}

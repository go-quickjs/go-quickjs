package vm

import "testing"

// typedLengthSetup reads the length of typed arrays, an accessor of
// %TypedArray%.prototype, which a getter of a subclass, one on a prototype
// and a property of the view's own come before (KI-112): the getter
// replaced, deleted and put back, shadowed, with other receivers and
// prototypes, while buffers change, through each way a typed array or an
// object on its chain is given a prototype or a length, and for views made
// after. typedLengthRuntime gives it another realm's OtherU8, OtherU8P,
// OtherTAP and OtherD, and structuredClone.
const typedLengthSetup = `var P = Object.getPrototypeOf(Uint8Array.prototype), D = Object.getOwnPropertyDescriptor(P, "length");
var view = new Uint8Array(5), other = new Float64Array(6);
function len(o) { return o.length; }
function sumLen(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.length; return s; }
function tried(f) { try { return f(); } catch (e) { return e.name; } }
function seen() { return [len(view), sumLen(view, 100), len(other), len(new Uint8Array(2)), view["length"]].join("/"); }
// %TypedArray%.prototype's length replaced, deleted and put back.
function redefined() {
	var out = [seen()];
	Object.defineProperty(P, "length", { get() { return 42; }, configurable: true }); out.push(seen());
	Object.defineProperty(P, "length", { get() { "use strict"; return this === view ? 1 : 2; }, configurable: true }); out.push(seen());
	Object.defineProperty(P, "length", D); out.push(seen());
	delete P.length; out.push(seen());
	Object.prototype.length = 7; out.push(seen()); delete Object.prototype.length;
	Object.defineProperty(P, "length", D); out.push(seen());
	return out.join();
}
// A length of a prototype nearer, of the view's own, and other prototypes.
function shadowed() {
	var out = [];
	Object.defineProperty(Uint8Array.prototype, "length", { value: 3, configurable: true }); out.push(seen());
	delete Uint8Array.prototype.length; out.push(seen());
	Object.defineProperty(view, "length", { value: 11, configurable: true }); out.push(seen());
	delete view.length; out.push(seen());
	Object.setPrototypeOf(view, null); out.push(seen());
	Object.setPrototypeOf(view, Array.prototype); out.push(seen());
	Object.setPrototypeOf(view, Uint8Array.prototype); out.push(seen());
	Object.setPrototypeOf(Uint8Array.prototype, { length: "L" }); out.push(seen());
	Object.setPrototypeOf(Uint8Array.prototype, P); out.push(seen());
	return out.join();
}
// A receiver that is no typed array, which the getter refuses, and one that
// is another.
function receivers(n) {
	var r, o = Object.create(view);
	for (var i = 0; i < n; i++) r = [tried(() => len(o)), tried(() => Reflect.get(view, "length", {})), Reflect.get(view, "length", other), tried(() => Reflect.get(view, "length", 1))].join();
	return r;
}
class Own extends Uint8Array { length = 5; }
class Twice extends Uint8Array { get length() { return super.length * 2; } }
class Plain extends Uint8Array {}
function classes(n) {
	var r;
	for (var i = 0; i < n; i++) r = [len(new Own(2)), len(new Twice(3)), len(new Plain(4))].join();
	return r;
}
// A view's length as its buffer changes, by the realm's getter and by
// another meanwhile.
function buffers() {
	var ab = new ArrayBuffer(8, { maxByteLength: 16 }), v = new Uint8Array(ab), w = new Uint8Array(ab, 4, 4), out = [];
	var now = () => out.push(sumLen(v, 50) + ":" + sumLen(w, 50));
	now(); ab.resize(16); now(); ab.resize(6); now(); ab.resize(8); now();
	Object.defineProperty(P, "length", { get() { return 1; }, configurable: true }); now(); ab.resize(12); now();
	Object.defineProperty(P, "length", D); now(); ab.transfer(); now();
	return out.join();
}
// What else gives a typed array a prototype or a prototype on its chain a length.
class V extends Uint8Array {}
// new.target read through a proxy, its prototype asked for once.
function newTarget() {
	var asked = 0, other = Object.create(Uint8Array.prototype, { length: { value: "N", configurable: true } });
	var nt = new Proxy(function () {}, { get(t, k) { if (k === "prototype") { asked++; return asked === 1 ? other : V.prototype; } return t[k]; } });
	var v = Reflect.construct(V, [2], nt);
	return [asked, len(v), Object.getPrototypeOf(v) === other].join("/");
}
// A length a receiver is given by Reflect.set, and a class field's of a
// constructor that returns another object.
function received() {
	var out = [];
	Reflect.set({}, "length", 9, V.prototype); out.push(len(new V(2)), len(view)); delete V.prototype.length;
	class Base { constructor(o) { return o; } }
	class F extends Base { length = 5; }
	new F(V.prototype); out.push(len(new V(2)), len(view)); delete V.prototype.length;
	new F(P); out.push(len(new V(2)), len(view), len(other)); Object.defineProperty(P, "length", D);
	out.push(len(new V(2)), len(view));
	return out.join();
}
// Objects on the chain that answer length themselves.
function answering() {
	var out = [], x = new Uint8Array(4), A = [1, 2, 3];
	Object.setPrototypeOf(A, Uint8Array.prototype);
	Object.setPrototypeOf(x, A); out.push(len(x));
	Object.setPrototypeOf(x, function (a, b) {}); out.push(len(x));
	Object.setPrototypeOf(x, new String("abcde")); out.push(len(x));
	Object.setPrototypeOf(x, (function () { return arguments; })(1, 2, 3, 4, 5, 6)); out.push(len(x));
	Object.setPrototypeOf(x, new Proxy(Uint8Array.prototype, { get(t, k, r) { return k === "length" ? "proxied" : Reflect.get(t, k, r); } })); out.push(len(x));
	Object.setPrototypeOf(x, Uint8Array.prototype); out.push(len(x));
	return out.join();
}
// The getter replaced the old way, and a length of the view's own deleted
// again.
function legacy() {
	P.__defineGetter__("length", function () { return "D"; });
	var out = [len(view), len(other)];
	Object.defineProperty(P, "length", D); out.push(len(view), len(other));
	Object.defineProperty(view, "length", { value: 1, configurable: true }); delete view.length;
	out.push(len(view), sumLen(view, 3));
	return out.join();
}
// Another realm's prototypes.
function realms() {
	var out = [], x = new Uint8Array(3);
	Object.setPrototypeOf(x, OtherU8P); out.push(len(x), sumLen(x, 10));
	Object.defineProperty(OtherTAP, "length", { get() { return "other"; }, configurable: true }); out.push(len(x), len(view));
	Object.defineProperty(OtherTAP, "length", OtherD); out.push(len(x));
	var y = Reflect.construct(Uint8Array, [7], OtherU8); out.push(len(y), Object.getPrototypeOf(y) === OtherU8P);
	return out.join();
}
// A loop that has read the length when a call in it puts a getter in the
// realm's place, at its turn at: the reads after it ask the getter, in
// code made hot without one (warmBroken).
function broken(n, at) {
	var s = [];
	for (var i = 0; i < n; i++) {
		s.push(view.length);
		if (i === at) Object.defineProperty(P, "length", { get() { return "G"; }, configurable: true });
	}
	if (at >= 0) Object.defineProperty(P, "length", D);
	return s.slice(-4).join();
}
function warmBroken() { for (var k = 0; k < 5; k++) broken(3000, -1); return broken(3000, 2997); }
// Views made after a getter is put in the realm's place: cloned, frozen,
// and over a buffer that grew.
function madeAfter() {
	var ab = new ArrayBuffer(4, { maxByteLength: 8 }), out = [];
	Object.defineProperty(P, "length", { get() { return "M"; }, configurable: true });
	try {
		out.push(len(structuredClone(view)), len(Object.freeze(new Uint8Array(0))));
		ab.resize(8); out.push(len(new Uint8Array(ab)));
	} finally {
		Object.defineProperty(P, "length", D);
	}
	out.push(len(structuredClone(view)), len(new Uint8Array(ab)));
	return out.join();
}`

// typedLengthCases is what the specification says of them, and Node 26.
var typedLengthCases = []struct{ src, want string }{
	{"redefined()", "5/500/6/2/5,42/4200/42/42/42,1/100/2/2/1,5/500/6/2/5,/NaN///,7/700/7/7/7,5/500/6/2/5"},
	{"shadowed()", "3/300/6/3/3,5/500/6/2/5,11/1100/6/2/11,5/500/6/2/5,/NaN/6/2/,0/0/6/2/0,5/500/6/2/5,L/0LLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLLL/6/L/L,5/500/6/2/5"},
	{"receivers(50)", "TypeError,TypeError,6,TypeError"},
	{"classes(200)", "5,6,4"},
	{"buffers()", "400:200,800:200,300:0,400:200,50:50,50:50,600:200,0:0"},
	{"newTarget()", "1/N/true"},
	{"received()", "9,5,5,5,5,5,5,2,5"},
	{"answering()", "3,2,5,6,proxied,4"},
	{"legacy()", "D,D,5,6,5,15"},
	{"realms()", "3,30,other,5,3,7,true"},
	{"broken(50, 47)", "5,5,G,G"},
	{"warmBroken()", "5,5,G,G"},
	{"madeAfter()", "M,M,M,5,8"},
}

// typedLengthRuntime is a runtime made with cfg that typedLengthSetup can
// run in: another realm's Uint8Array, its prototype, %TypedArray%.prototype
// and its length's descriptor, and structuredClone, a serialization and
// its reading, as globals.
func typedLengthRuntime(t *testing.T, cfg Config) *Runtime {
	t.Helper()
	r := newTestRuntime(t, cfg)
	v, err := r.RunIn(r.NewRealm(), compileForTest(t, `var TAP = Object.getPrototypeOf(Uint8Array.prototype);
		[Uint8Array, Uint8Array.prototype, TAP, Object.getOwnPropertyDescriptor(TAP, "length")]`))
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"OtherU8", "OtherU8P", "OtherTAP", "OtherD"} {
		e, err := r.getProp(v.Object(), r.atoms.indexAtom(uint32(i)), v)
		if err != nil {
			t.Fatal(err)
		}
		r.objSetOwnRaw(r.global, r.atoms.intern(name), e, propDefault)
	}
	r.objSetOwnRaw(r.global, r.atoms.intern("structuredClone"), Obj(r.newNativeFunc("structuredClone", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
		s, err := r.Serialize(args[0], nil, nil)
		if err != nil {
			return Undefined, err
		}
		return r.Deserialize(s, nil)
	})), propDefault)
	return r
}

// TestTypedLength asks each case three times of the native handlers and of
// the Go table.
func TestTypedLength(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		scriptCases(t, typedLengthRuntime(t, Config{}.withNative(native)), typedLengthSetup, typedLengthCases)
	}
}

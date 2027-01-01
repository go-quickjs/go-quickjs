//go:build amd64 || arm64

package vm

import (
	"sync/atomic"
	"testing"
)

// nativeThrowSrc throws across frames the native code entered, every
// kind of them: a call and a method's, a construction's and a derived
// class's super(), the errors a derived constructor's end makes (no
// super(), an object not returned), apply_args', Function.prototype.call's
// and Reflect.construct's callees, a call in tail position, a generator's
// step; caught one frame up and several, in a finally and a nested try,
// and not at all, past a frame with a handler elsewhere, a value thrown
// that is no Error. Each throw a callee ends with goes to the second
// address of the continuation of the caller that catches it.
const nativeThrowSrc = `
var log = [];
function thrower(x) { if (x % 3 === 1) throw new Error("t" + x); if (x % 13 === 12) throw x; return x }
function deep(n, x) { return n === 0 ? thrower(x) : deep(n - 1, x) + 1 }
function mid(n, x) { try { return deep(n, x) } catch (e) { return "m" + e } }
function after(x) { var r = thrower(x); try { r += 1 } catch (e) { r = -1 } return r }
function deepNoTry(n) { if (n === 0) throw new TypeError("deep"); return deepNoTry(n - 1) }
function withFinally(x) { var s = "f"; try { return thrower(x) } finally { s += "!"; log.push(s) } }
function nested(x) {
	try { try { thrower(x) } catch (e) { throw new RangeError("re" + e) } } catch (e) { return e.message }
	return "ok"
}
function P(x) { if (x % 4 === 2) throw new Error("P" + x); this.x = x }
class A { constructor(x) { if (x % 5 === 3) throw new Error("A" + x); this.a = x } }
class B extends A { constructor(x) { super(x); this.b = 1 } }
class NoSuper extends A { constructor(x) { if (x % 2) super(x) } }
class BadRet extends A { constructor(x) { super(x); if (x % 6 === 1) return 5 } }
function applied(a, b) { if (a % 7 === 6) throw new Error("ap" + a); return a + b }
function viaCall(x) { return thrower.call(null, x) }
function viaApply(x) { return applied.apply(null, [x, 1]) }
function strictTail(x) { "use strict"; return thrower(x) }
function viaReflect(x) { return Reflect.construct(P, [x]).x }
function* gen(x) { yield thrower(x) }
var obj = { m(x) { return thrower(x) } };
function step(i) {
	var s = "";
	try { s += deep(i % 6, i) } catch (e) { s += e }
	s += mid(i % 4, i);
	try { s += after(i) } catch (e) { s += "a" + e }
	try { s += deepNoTry(i % 9) } catch (e) { s += e.constructor.name }
	try { s += withFinally(i) } catch (e) { s += "F" + e }
	s += nested(i);
	try { s += new P(i).x } catch (e) { s += e.message }
	try { s += new B(i).b } catch (e) { s += e.message }
	try { s += new NoSuper(i).a } catch (e) { s += e.constructor.name }
	try { s += new BadRet(i).a } catch (e) { s += e.constructor.name }
	try { s += viaCall(i) } catch (e) { s += e }
	try { s += viaApply(i) } catch (e) { s += e.message }
	try { s += strictTail(i) } catch (e) { s += e }
	try { s += viaReflect(i) } catch (e) { s += e.message }
	try { s += gen(i).next().value } catch (e) { s += "g" + e }
	try { s += obj.m(i) } catch (e) { s += e }
	return s;
}
var out = [];
for (var i = 0; i < 300; i++) out.push(step(i));
out.join(",") + "|" + log.length`

// TestNativeThrowSecondAddress throws across the frames the native
// handlers entered (nativeThrowSrc), with the collector idle and as while
// it marks: the Go table's answers, each throw having met its caller at
// the second address of its frame record's continuation (nativeThrow).
func TestNativeThrowSecondAddress(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	nativeCounting(t)
	want := nativeRunSrc(t, nativeThrowSrc, false)
	c := nativeCountsOf(t)
	for _, marking := range []bool{false, true} {
		nativeMarking(t, marking)
		before := atomic.LoadInt64(&c.throws)
		if got := nativeRunSrc(t, nativeThrowSrc, true); got != want {
			t.Errorf("marking %v:\n%s\nwant\n%s", marking, got, want)
		}
		if atomic.LoadInt64(&c.throws) == before {
			t.Errorf("marking %v: no throw met a continuation's second address", marking)
		}
	}
	nativeMarking(t, false)
}

// TestNativeThrowUnwindsOnce throws past six frames with no handler to a
// try in the script: Go ends the frames with no handler itself, and the
// code is entered at the second address of the frame that catches alone,
// once a throw -- not once a frame.
func TestNativeThrowUnwindsOnce(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	nativeCounting(t)
	const src = `function d(n) { if (n === 0) throw n; return d(n - 1) + 1 }
	var c = 0;
	for (var i = 0; i < 50; i++) { try { d(6) } catch (e) { c++ } }
	String(c)`
	c := nativeCountsOf(t)
	before := atomic.LoadInt64(&c.throws)
	if got := nativeRunSrc(t, src, true); got != "50" {
		t.Fatalf("caught %s, want 50", got)
	}
	if n := atomic.LoadInt64(&c.throws) - before; n < 40 || n > 50 {
		countErrorf(t, "%d entries at a second address for 50 throws, want one a throw (the first calls Go's)", n)
	}
}

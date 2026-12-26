//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// assignedParamForms are sloppy functions f that use what a parameter was
// after they assigned it: given an object o ({x, next, s, big}) and a
// number n.
var assignedParamForms = []struct{ name, src string }{
	{"number", "function f(o, n) { var c = o; o = 1; big(); return c.x + o }"},
	{"noCall", "function f(o, n) { var c = o; o = 1; return c.x + o }"},
	{"object", "function f(o, n) { var c = o; o = { x: -1 }; big(); return c.x + ' ' + o.x }"},
	{"string", "function f(o, n) { var c = o; o = 'text' + n; big(); return c.x + o }"},
	{"null", "function f(o, n) { var c = o; o = null; return big() + c.x }"},
	{"own", "function f(o, n) { var c = o; o = o.next; big(); return c.x + ' ' + o.x }"},
	{"field", "function f(o, n) { var c = o.next; o = null; big(); return c.x }"},
	{"stringParameter", "function f(o, n) { o = o.s; var c = o; o = o + 'b'; o += 'c'; return c + c.length + o }"},
	{"bigint", "function f(o, n) { o = o.big; var c = o; o = o * 3n; big(); return String(c) + o }"},
	{"swap", "function f(o, n) { var c = o; o = n; n = c; big(); return n.x + o }"},
	{"twoParameters", "function f(o, n) { var t = o; o = o.next; n = t; big(); return n.x + ' ' + o.x + ' ' + t.x }"},
	{"loop", "function f(o, n) { var c, t = 0; for (var i = 0; i < 4; i++) { c = o; o = { x: i + n }; big(); t = t * 7 + c.x } return t }"},
	{"walk", "function f(o, n) { var t = 0, last; while (o) { last = o; o = o.next; big(); t = t * 7 + last.x } return t }"},
	{"longLoop", "function f(o, n) { var c = o, t = 0; for (var i = 0; i < 300; i++) { o = i; t += c.x } return t + o }"},
	{"branch", "function f(o, n) { var c = o; if (n % 3 === 0) o = 'z'; big(); return c.x + ' ' + (o === c) }"},
	{"merged", "function f(o, n) { var c = n % 2 ? o : o.next; o = null; big(); return c.x }"},
	{"cold", "function f(o, n) { var c = o; if (n % 64 === 63) { o = { x: -5 }; big() } return c.x + (o === c ? 1 : o.x) }"},
	{"left", "function f(o, n) { var c = o; o = 2; if (n % 64 === 63) c.y = n; return c.x + o + (c.y || 0) }"},
	{"thrown", "function f(o, n) { var c = o; try { o = 3; if (n % 5 === 0) throw o; big() } catch (e) { return c.x + e } return c.x }"},
	{"captured", "function f(o, n) { var c = o; o = 4; return [1, 2].map(v => v + c.x + o).join() }"},
	{"capturedParameter", "function f(o, n) { var c = o, g = () => o; o = { x: 9 }; big(); return c.x + g().x }"},
	{"arguments", "function f(o, n) { var c = o; o = 5; big(); return c.x + arguments.length + (arguments[0] === c) }"},
	{"readOutside", "function f(o, n) { var c = o; o = { x: 7 }; look(f); return c.x + o.x }"},
	{"readTwice", "function f(o, n) { var c = o; look(f); o = 'q'; look(f); return c.x + o }"},
	{"inlined", "function g(p) { var c = p; p = { x: -2 }; big(); return c.x + p.x } function f(o, n) { return g(o) + g(o.next) }"},
	{"generator", "function* h(o, n) { var c = o; o = { x: 3 }; yield c.x; yield o.x + c.x } function f(o, n) { return [...h(o, n)].join() }"},
	{"async", "async function h(o, n) { var c = o; o = { x: 3 }; await null; if (c.x !== n) bad++ } function f(o, n) { h(o, n); return bad }"},
	{"defaults", "function f(o, n, q = o) { var c = q; q = null; o = 1; big(); return c.x }"},
	{"typed", "function f(o, n) { var c = o; o = new Uint8Array(4); o[1] = n; big(); return c.x + o[1] }"},
}

// TestJITAssignedParameterCopied holds that what a parameter was, used after
// the code assigned it, is what it was: under WithNodeQuirks native code
// writes the assignment to the parameter's slot of the frame at once, for
// Function.prototype.arguments (ir.Program's HomeParams), where the pointer
// word of the value read from there before had lain. While the collector
// marks and while it does not.
func TestJITAssignedParameterCopied(t *testing.T) {
	modes := jitMarkingModes() // before t.Parallel: it may count allocations
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var bad = 0, seen = ''
		function big() { var t = 0; for (var i = 0; i < 3; i++) t += i; return t }
		function look(f) { var a; try { a = f.arguments[0]; a = typeof a + (a.x === undefined ? a : a.x) } catch (e) { a = e.name } seen = a; return big() }
		function times(n) {
			var t = 0, s = ''
			for (var i = 0; i < n; i++) {
				var k = i & 255, r = f({ x: k, next: { x: k + 1, next: null, s: 'n' }, s: 's' + k, big: BigInt(k) << 70n }, k) + ' ' + seen
				seen = ''
				for (var j = 0; j < r.length; j++) t = (t * 31 + r.charCodeAt(j)) | 0
				if (i % 97 === 0) s = r
			}
			return t + ' ' + s
		}
	`
	for _, marking := range modes {
		for _, form := range assignedParamForms {
			for _, quirks := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/quirks=%v/marking=%v", form.name, quirks, marking), func(t *testing.T) {
					t.Parallel()
					if marking {
						jitMarkingForTest(t)
					}
					for _, s := range []jitStressConfig{{}, {threshold: true}, {threshold: true, budget: 3, deopt: 7}} {
						n := "times(300)"
						if !s.threshold {
							n = "times(3000)"
						}
						jitAgreesForTestIn(t, Config{NodeQuirks: quirks}, s, setup+form.src, n, n, n)
					}
				})
			}
		}
	}
}

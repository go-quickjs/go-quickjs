//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// shownFrameForms are makers m of a function given to g, which the code
// inlines and which only calls it, or does not, while a function g calls
// asks what is in g's frame: its arguments (args) or its receiver (frame).
// k is a number of the call's own, and the last argument of the maker,
// where it has one, is not passed.
var shownFrameForms = []struct{ name, src string }{
	{"before", "function g(f) { args(g); return f(1) } function m(k) { var c = function (x) { return x + k }; return g(c) }"},
	{"after", "function g(f) { var r = f(1); args(g); return r } function m(k) { return g(function (x) { return x + k }) }"},
	{"twice", "function g(f) { args(g); var r = f(1); args(g); return r + f(2) } function m(k) { return g(function (x) { return x + k }) }"},
	{"arrow", "function g(f) { args(g); return f(1) } function m(k) { return g(x => x + k) }"},
	{"notCalled", "function g(f) { args(g); return 1 } function m(k) { var c = x => x + k; return c(1) + g(c) }"},
	{"notRead", "function g() { args(g); return 1 } function m(k) { var c = x => x + k; return c(1) + g(c) }"},
	{"second", "function g(a, f) { args(g); return f(1) } function m(k) { return g(k, x => x + k) }"},
	{"both", "function g(a, f) { args(g); return f(1) } function m(k) { var c = x => x + k; return g(c, c) }"},
	{"twoDeep", "function g(f) { return h(f) } function h(f) { args(g); args(h); return f(1) } function m(k) { return g(x => x + k) }"},
	{"twoDeepAfter", "function g(f) { var r = h(f); args(g); return r } function h(f) { var r = f(1); args(g); args(h); return r } function m(k) { return g(x => x + k) }"},
	{"tail", "function g(f) { f(1); return args(g) } function m(k) { return g(x => x + k) }"},
	{"tailDeep", "function g(f) { return h(f) } function h(f) { f(1); return args(g) } function m(k) { return g(x => x + k) + 1 }"},
	{"throughAnother", "function via(f) { try { return args(f) } finally { big() } } function g(f) { via(g); return f(1) } function m(k) { return g(x => x + k) }"},
	{"copied", "function g(f) { var c = f; args(g); return c(1) } function m(k) { return g(x => x + k) }"},
	{"merged", "function g(f) { var c = f; if (c.length === 1) args(g); return c(1) } function m(k) { return g(k % 2 ? x => x + k : x => x - k) }"},
	{"captured", "function g(f) { args(g); return [1].map(() => f(1))[0] } function m(k) { return g(x => x + k) }"},
	{"loop", "function g(f) { var t = 0; for (var i = 0; i < 3; i++) { t += f(i); if (i === 1) args(g) } return t } function m(k) { return g(x => x + k) }"},
	{"makerLoop", "function g(f) { args(g); return f(1) } function m(k) { var t = 0; for (var i = 0; i < 3; i++) t += g(x => x + k + i); return t }"},
	{"cold", "function g(f) { if (k0++ % 64 === 63) args(g); return f(1) } function m(k) { return g(x => x + k) }"},
	{"operator", "function g(f) { return f(1) + +{ valueOf() { args(g); return 1 } } } function m(k) { return g(x => x + k) }"},
	{"compared", "function g(f) { return f(1) + ({ valueOf() { args(g); return 1 } } < k0 ? 1 : 0) } function m(k) { return g(x => x + k) }"},
	{"thrown", "function th(f) { args(f); if (seen.length % 5 === 0) throw 1; return 0 } function g(f) { try { th(g) } catch (e) { args(g) } return f(1) } function m(k) { return g(x => x + k) }"},
	{"thrownOut", "function th(f) { args(f); throw 1 } function g(f) { f(1); th(g) } function m(k) { try { return g(x => x + k) } catch (e) { args(m); return e } }"},
	{"builtin", "function g(f) { args(g); return [1, 2].some(f) ? 1 : 0 } function m(k) { return g(x => x > k) }"},
	{"constructed", "function g(f) { this.x = f(1); args(g); frame(1) } function m(k) { return new g(x => x + k).x }"},
	{"makerParameter", "function m(k, c) { c = function (x) { return x + k }; var r = c(1); args(m); return r }"},
	{"makerDeclaration", "function m(k, c) { function c(x) { return x + k } var r = c(1); args(m); return r }"},
	{"makerLoopParameter", "function m(k, c) { var r = [1, 2].some(c = function (x) { return x > k }); args(m); return r ? 1 : 0 }"},
	{"receiver", "function g() { frame(1); return 1 } function m(k) { var c = x => x + k; return c(1) + g.call(c) }"},
	{"receiverStrict", "function g() { 'use strict'; frame(1); return 1 } function m(k) { var c = x => x + k; return c(1) + g.call(c) }"},
	{"receiverApply", "function g() { frame(1); return 1 } function m(k) { var c = x => x + k; return c(1) + g.apply(c, []) }"},
	{"receiverTwoDeep", "function g() { return h() } function h() { frame(2); return 1 } function m(k) { var c = x => x + k; return c(1) + g.call(c) }"},
	{"trace", "function g() { lines(); return 1 } function m(k) { var c = x => x + k; return c(1) + g.call(c) }"},
}

// TestJITShownFrameClosures holds that a function the code makes and only
// calls, inlined with the function it gives it to, is what script finds in
// that function's frame while a call made from it runs -- its arguments by
// f.arguments, under WithNodeQuirks, its receiver by a call site, in a
// stack trace too -- as the interpreter has it: the function, one object at
// every look, which the code goes on calling.
func TestJITShownFrameClosures(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var seen = [], k0 = 0
		function big() { var t = 0; for (var i = 0; i < 3; i++) t += i; return t }
		function args(f) {
			var a
			try { a = f.arguments } catch (e) { seen.push(e.name); return 1 }
			if (!a) seen.push(String(a))
			else for (var i = 0; i < a.length; i++) seen.push(a[i])
			return big()
		}
		function frame(n) {
			var p = Error.prepareStackTrace
			Error.prepareStackTrace = (e, s) => s
			var s = new Error('f').stack
			Error.prepareStackTrace = p
			seen.push(s[n].getThis(), s[n].getFunction(), s[n].getTypeName(), s[n].getFunctionName())
			return big()
		}
		function lines() { seen.push(new Error('s').stack.split('\n').slice(1, 4).map(l => l.trim().split(' ')[1]).join()); return big() }
		function show(v, i) {
			if (typeof v !== 'function') return typeof v + (typeof v === 'object' ? '' : ':' + v)
			var r = 0; try { r = typeof v(1) } catch (e) { r = e.name }
			return 'f' + v.length + v.name + ' ' + r + (v instanceof Function) + seen.indexOf(v)
		}
		function times(n) {
			var got = {}, t = 0
			for (var i = 0; i < n; i++) {
				t += m(i & 7)
				if (seen.length) { var s = seen; got[s.map(show).join()] = 1; seen = [] }
			}
			return t + ' ' + Object.keys(got).join(' | ')
		}
	`
	for _, form := range shownFrameForms {
		for _, quirks := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/quirks=%v", form.name, quirks), func(t *testing.T) {
				t.Parallel()
				for _, s := range []jitStressConfig{{}, {threshold: true}, {threshold: true, budget: 3, deopt: 7}} {
					n := "times(200)"
					if !s.threshold {
						n = "times(3000)"
					}
					jitAgreesForTestIn(t, Config{NodeQuirks: quirks}, s, setup+form.src, n, n, n, n)
				}
			})
		}
	}
}

// TestJITShownFrameClosuresMade checks which of them the code makes: a
// function given to one that calls another is made where script may find it
// in the frame, a parameter's only under WithNodeQuirks, and is not made
// otherwise.
func TestJITShownFrameClosuresMade(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	if r := newTestRuntime(t, Config{JIT: true}); r.jitTest.breaks != nil {
		t.Skip("QJS_JIT_STRESS's break throws the code this test looks at away")
	}
	for _, c := range []struct {
		name, g, call string
		quirks        bool
		unmade        int
	}{
		{"argument", "function g(f) { other(1); return f(1) }", "g(c)", false, 1},
		{"argument, quirks", "function g(f) { other(1); return f(1) }", "g(c)", true, 0},
		{"argument, no call", "function g(f) { return f(1) }", "g(c)", true, 1},
	} {
		r := jitAgreesForTestIn(t, Config{NodeQuirks: c.quirks}, jitStressConfig{}, `
			var n = 0
			function other(x) { 'use strict'; try { n += x; if (n < 0) throw n } finally { n &= 1023 } return n }
			`+c.g+`
			function made(k) { const c = x => x + k; return `+c.call+` }
			function run(n) { let t = 0; for (let i = 0; i < n; i++) t += made(i); return t }
		`, "run(4000)", "run(4000)", "run(4000)")
		if e := regEntryNamedForTest(r, "made"); e == nil || e.keep == nil || e.keep.called != c.unmade {
			t.Errorf("%s: %+v; want %d closures only called and not made", c.name, jitCallbackCodeForTest(r, "made"), c.unmade)
		}
	}
}

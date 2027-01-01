//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// inlinedCalleeForms are functions of an array a and a number id that call
// a function native code inlines, most of them one made at each call: by a
// loop it makes of a built-in's call (map and its like), by a call or by
// new. The function answers id for -1, which tells one call's from
// another's, and for a number past 100 takes a branch no call has taken
// before, where native code leaves it in who, whose read of look.at asks
// what the callee's frame says of it.
//
// Two kinds have no inlined level to leave, and hold the answers alone:
// loop, under NodeQuirks, where a loop's three arguments are more than a
// sloppy callback has parameters, which its f.arguments may read
// (jitRegTarget), and whole, whose arguments object needs a frame of its own.
var inlinedCalleeForms = []struct {
	name        string
	loop, whole bool
	src         string
}{
	{"map", true, false, `return a.map(function (x) { if (x === -1) return id; if (x > 100) who(); return x })`},
	{"mapArrow", false, false, `return a.map(x => { if (x === -1) return id; if (x > 100) who(); return x })`},
	{"mapNamed", true, false, `return a.map(function g(x) { if (x === -1) return id; if (x > 100) { who(); own = g; g(1) } return x })`},
	{"mapStrict", false, false, `return a.map(function (x) { "use strict"; if (x === -1) return id; if (x > 100) who(); return x })`},
	{"mapThrow", true, false, `try { return a.map(function (x) { if (x === -1) return id; if (x > 100) { who(); throw new Error("m") } return x }) } catch (e) { own = e }`},
	{"mapDeep", false, false, `return a.map(function (x) { if (x === -1) return 0; var h = y => { if (y === -1) return id; if (y > 100) who(); return y }; return h(x) })`},
	{"forEach", true, false, `var s = 0; a.forEach(function (x) { if (x === -1) return id; if (x > 100) who(); s += x }); return s`},
	{"some", true, false, `return a.some(function (x) { if (x === -1) return id; if (x > 100) who(); return false })`},
	{"call", false, false, `var g = function (x) { if (x === -1) return id; if (x > 100) who(); return x }, s = 0; for (var i = 0; i < a.length; i++) s += g(a[i]); return s`},
	{"callArrow", false, false, `var g = x => { if (x === -1) return id; if (x > 100) who(); return x }, s = 0; for (var i = 0; i < a.length; i++) s += g(a[i]); return s`},
	{"callNamed", false, false, `var h = function g(x) { if (x === -1) return id; if (x > 100) { who(); own = g; g(1) } return x }, s = 0; for (var i = 0; i < a.length; i++) s += h(a[i]); return s`},
	{"callStrict", false, false, `var g = function (x) { "use strict"; if (x === -1) return id; if (x > 100) who(); return x }, s = 0; for (var i = 0; i < a.length; i++) s += g(a[i]); return s`},
	{"callDeep", false, false, `var g = x => { if (x === -1) return 0; var h = y => { if (y === -1) return id; if (y > 100) who(); return y }; return h(x) }, s = 0; for (var i = 0; i < a.length; i++) s += g(a[i]); return s`},
	{"callee", false, true, `var g = function (x) { if (x === -1) return id; if (x > 100) { own = arguments.callee; who() } return x }, s = 0; for (var i = 0; i < a.length; i++) s += g(a[i]); return s`},
	{"new", false, false, `var s = 0; for (var i = 0; i < a.length; i++) s += new K(a[i]).x; return s`},
}

const inlinedCalleeSetup = `
	var seen, own, turn = 0;
	function who() { seen = look.at }
	var look = { get at() {
		var o = {}, p = Error.prepareStackTrace;
		Error.prepareStackTrace = function (e, s) { return s };
		Error.captureStackTrace(o, who);
		var sites = o.stack; Error.prepareStackTrace = p;
		return [who.caller, new Error("e").stack, sites]
	} };
	function whose(f) {
		if (typeof f !== "function") return String(f);
		if (/native code/.test(String(f))) return "the built-in " + f.name;
		var got; try { got = f(-1) } catch (e) { return "another function, " + f.name }
		return got === turn ? "the callee" : typeof got === "number" ? "the function of another call" : "another function, " + f.name
	}
	function said() {
		var s = typeof seen[2] === "string" ? null : seen[2][0];
		return ["caller " + whose(seen[0]), "own " + (own instanceof Error ? own.stack : whose(own)), seen[1],
			s && [whose(s.getFunction()), s.getFunctionName(), typeof s.getThis(), s.getTypeName(), s.getMethodName(), s.isConstructor(), s.isToplevel()]].join("; ")
	}
	function K(x) { if (x === -1) return turn; if (x > 100) who(); this.x = x }
	function times(f, a, n) { for (var i = 0; i < n; i++) f(a, ++turn) }`

// The frame Go makes of an inlined callee's level that left native code has
// the function object its call called, whether the code that inlined it knew
// the object or only its code: what a function's caller, a call site's
// getFunction and arguments.callee answer, the name and the receiver a
// stack trace gives the frame, and what a named function expression calls
// by its own name, each as the interpreter has it. The register 0 of the
// callee's window has it only where the callee reads it: inlined code writes
// it for no other.
func TestJITInlinedCalleesFunction(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, form := range inlinedCalleeForms {
		for _, quirks := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/quirks=%v", form.name, quirks), func(t *testing.T) {
				t.Parallel()
				left := 0
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.inlineLeftNote = func(_ *Runtime, cl *closure, _, _ int) {
						if !cl.fn.TopLevel && cl.fn.Name != "f" {
							left++
						}
					}
				})
				for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
					inlinedCalleeAgrees(t, c, quirks, form.src)
				}
				if inlined := !form.whole && !(form.loop && quirks); inlined != (left != 0) {
					t.Errorf("%d inlined callees' levels left native code", left)
				}
			})
		}
	}
}

// inlinedCalleeAgrees runs function f of body, one of inlinedCalleeForms,
// in the interpreter and with the JIT under stress c, and fails t where the
// callee's frame says otherwise in the two.
func inlinedCalleeAgrees(t *testing.T, c jitStressConfig, quirks bool, body string) {
	t.Helper()
	want := newTestRuntime(t, Config{NodeQuirks: quirks})
	defer func() { want.Close(); want.ReleaseClosed() }()
	r := jitRuntimeForTest(t, Config{JIT: true, NodeQuirks: quirks})
	r.SetJITBackground(false)
	r.jitStress = c
	run := func(rt *Runtime, src string) string {
		v, err := rt.Run(compileForTest(t, src))
		if err != nil {
			t.Fatalf("%+v: %s: %v", c, src, err)
		}
		if !v.IsString() {
			return ""
		}
		return rt.strGo(v.String())
	}
	setup := inlinedCalleeSetup + fmt.Sprintf("\nfunction f(a, id) { %s }", body)
	run(want, setup)
	run(r, setup)
	for pass := range 4 {
		const src = `seen = own = undefined; times(f, [1, 2, 3], 3000); f([1, 2, 1000], ++turn); said()`
		w, g := run(want, src), run(r, src)
		if g != w {
			t.Errorf("%+v, pass %d: with the JIT\n%s\nthe interpreter\n%s", c, pass, g, w)
			return
		}
	}
}

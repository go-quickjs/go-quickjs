//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// scopeMakers are functions of r that each make a function inside a with
// statement, or inside a function with a direct eval, which, called with
// no arguments, answers r: found in the scope by what the function makes
// -- a function, an arrow, a class and its parts, a generator, an async
// function -- or by the function itself, one way each. A frame without
// the scope finds the global v, 'global', or throws.
var scopeMakers = []struct{ name, src string }{
	{"withFunction", `with ({ v: r }) { return function () { return (function () { return v })() } }`},
	{"withFunctionArrow", `with ({ v: r }) { return function () { return (() => v)() } }`},
	{"withArrow", `with ({ v: r }) { return () => (() => v)() }`},
	{"withArrowFunction", `with ({ v: r }) { return () => (function () { return v })() }`},
	{"withDirect", `with ({ v: r }) { return function () { return v } }`},
	{"withDirectArrow", `with ({ v: r }) { return () => v }`},
	{"withTwoLevels", `with ({ v: r }) { return function () { return (function () { return (function () { return v })() })() } }`},
	{"withTwice", `with ({ v: -1 }) with ({ v: r }) { return function () { return (() => v)() } }`},
	{"withLoop", `with ({ v: r }) { return function () { var s; for (var i = 0; i < 4; i++) s = function () { return v }; return s() } }`},
	{"withLoopCalls", `with ({ v: r }) { return function () { var ok = 0; for (var i = 0; i < 12; i++) { var s = function () { return v }; if (s() === r) ok++ } return ok == 12 ? r : 'turns ' + ok } }`},
	{"withParams", `with ({ v: r }) { return function (a, b, c) { return (function () { return v })() } }`},
	{"withDefault", `with ({ v: r }) { return function (a = (() => v)()) { return a } }`},
	{"withRest", `with ({ v: r }) { return function (...a) { return (() => v)() } }`},
	{"withSelf", `with ({ v: r }) { return function R(n) { return n === -1 ? (function () { return v })() : R(-1) } }`},
	{"withRecursion", `with ({ v: r }) { var R = function (n) { return n ? R(n - 1) : (function () { return v })() }; return function () { return R(5) } }`},
	{"withCallee", `with ({ v: r }) { var h = function () { return (function () { return v })() } } return function () { return h() }`},
	{"withTypeof", `with ({ zz: r }) { return function () { return (function () { return typeof zz == 'undefined' ? 'lost' : zz })() } }`},
	{"withWrite", `var o = { v: -1 }; with (o) { var f = function () { (function () { v = r })() } } return function () { f(); return o.v }`},
	{"withParameterWrite", `var o = { v: -1 }; with (o) { var f = () => function (y = v = r) {}() } return function () { f(); return o.v }`},
	{"withDelete", `var o = { v: r }; with (o) { var f = function () { (() => delete v)() } } return function () { f(); return 'v' in o ? 'kept' : r }`},
	{"withMethod", `with ({ v: r }) { return { m() { return (function () { return v })() } }.m }`},
	{"withGetter", `with ({ v: r }) { var o = { get g() { return (function () { return v })() } }; return function () { return o.g } }`},
	{"withSetter", `var got; with ({ v: r }) { var o = { set g(x) { got = (function () { return v })() } } } return function () { o.g = 1; return got }`},
	{"withClass", `with ({ v: r }) { var C = class { m() { return (() => v)() } static s() { return (() => v)() } }; var o = new C; return function () { return C.s() === o.m() ? o.m() : 'differ' } }`},
	{"withField", `with ({ v: r }) { var C = class { f = (() => v)() }; return function () { return new C().f } }`},
	{"withStaticBlock", `with ({ v: r }) { return function () { return (class { static k; static { this.k = (() => v)() } }).k } }`},
	{"withDerived", `with ({ v: r }) { class A { constructor() { this.x = (() => v)() } } class B extends A { constructor() { super(); this.y = (() => v)() } } return function () { var b = new B; return b.x === b.y ? b.x : 'differ' } }`},
	{"withHeritage", `with ({ B: class { m() { return r } } }) { return function () { return new (class extends B { })().m() } }`},
	{"withComputedKey", `with ({ v: 'k' }) { return function () { return 'k' in (class { static [v]() { } }) ? r : 'no key' } }`},
	{"withConstructor", `with ({ v: r }) { var K = function () { this.x = (function () { return v })() }; return function () { return new K().x } }`},
	{"withGenerator", `with ({ v: r }) { var G = function* () { for (var i = 0; i < 3; i++) yield (function () { return v })() }; return function () { var s; for (var x of G()) s = x; return s } }`},
	{"withAsync", `var h = {}; with ({ v: r }) { var A = async function () { h.x = (() => v)(); await 0; h.y = (() => v)() } } return function () { A(); late.push([h, r]); return h.x }`},
	{"withEvalInside", `with ({ v: r }) { return function () { return eval('v') } }`},
	{"withStrictEvalInside", `with ({ v: r }) { return function () { 'use strict'; return eval('(() => v)()') } }`},
	{"withArguments", `with ({ v: r }) { return function (x) { x = (() => v)(); return arguments.length >= 0 ? x : 0 } }`},
	{"withArgumentsHandedOn", `with ({ v: r }) { var g = function () { return v }; return function () { return g.apply(this, arguments) } }`},
	{"withTailCall", `with ({ v: r }) { return function () { 'use strict'; return (function () { return v })() } }`},
	{"withTemplate", `with ({ tag: () => r }) { return function () { return (function () { return tag` + "`" + `a` + "`" + ` })() } }`},
	{"withTemplateDirect", `with ({ tag: () => r }) { return function () { return tag` + "`" + `a` + "`" + ` } }`},
	{"withImport", `var got; with ({ v: r }) { return function () { import((got = (() => v)(), './none.js')).catch(() => { }); return got } }`},
	{"evalFunction", `eval('var v=' + r); return function () { return (function () { return v })() }`},
	{"evalArrow", `eval('var v=' + r); return () => (() => v)()`},
	{"evalDirect", `eval('var v=' + r); return function () { return v }`},
	{"evalTwoLevels", `eval('var v=' + r); return function () { return (() => (function () { return v })())() }`},
	{"evalLoop", `eval('var v=' + r); return function () { var s; for (var i = 0; i < 4; i++) s = () => v; return s() }`},
	{"evalWrite", `eval('var v=-1'); var f = function () { (() => { v = r })() }; return function () { f(); return v }`},
	{"evalGenerator", `eval('var v=' + r); var G = function* () { for (var i = 0; i < 3; i++) yield (() => v)() }; return function () { var s; for (var x of G()) s = x; return s }`},
	{"evalCode", `eval('var v=' + r); return eval('(function () { return (function () { return v })() })')`},
	{"withInEval", `return eval('with ({ v: ' + r + ' }) { (function () { return (function () { return v })() }) }')`},
	{"evalInWith", `with ({ v: r }) { return eval('(function () { return (function () { return v })() })') }`},
}

// scopeWays are functions of f, each made anew for each maker, that call f
// one way and return what it answered.
var scopeWays = []struct{ name, src string }{
	{"call", `function (f) { var s; for (var i = 0; i < 3; i++) s = f(); return s }`},
	{"arguments", `function (f) { var s; for (var i = 0; i < 3; i++) s = f(undefined, 2, 3, 4); return s }`},
	{"method", `function (f) { var o = { f }, s; for (var i = 0; i < 3; i++) s = o.f(); return s }`},
	{"element", `function (f) { var o = [f], s; for (var i = 0; i < 3; i++) s = o[0](); return s }`},
	{"optional", `function (f) { var s; for (var i = 0; i < 3; i++) s = f?.(); return s }`},
	{"recursion", `function (f) { function d(n) { return n ? d(n - 1) : f() } return d(4) }`},
	{"throughCall", `function (f) { var s; for (var i = 0; i < 3; i++) s = f.call(null); return s }`},
	{"throughCallArguments", `function (f) { var s; for (var i = 0; i < 3; i++) s = f.call({}, undefined, 1); return s }`},
	{"throughApply", `function (f) { var s; for (var i = 0; i < 3; i++) s = f.apply(null, []); return s }`},
	{"forwarded", `function (f) { function g() { return f.apply(this, arguments) } var s; for (var i = 0; i < 3; i++) s = g(); return s }`},
	{"forwardedShared", `(function () { var cur; function g() { return cur.apply(this, arguments) } return function (f) { cur = f; var s; for (var i = 0; i < 3; i++) s = g(); return s } })()`},
	{"spread", `function (f) { var a = [], s; for (var i = 0; i < 3; i++) s = f(...a); return s }`},
	{"reflect", `function (f) { var s; for (var i = 0; i < 3; i++) s = Reflect.apply(f, null, []); return s }`},
	{"bound", `function (f) { var b = f.bind(null), s; for (var i = 0; i < 3; i++) s = b(); return s }`},
	{"proxy", `function (f) { var b = new Proxy(f, {}), s; for (var i = 0; i < 3; i++) s = b(); return s }`},
	{"map", `function (f) { return [undefined, undefined, undefined].map(f)[2] }`},
	{"mapOfCalls", `function (f) { return [1, 2, 3].map(() => f())[2] }`},
	{"forEach", `function (f) { var s; [1, 2, 3].forEach(function () { s = f() }); return s }`},
	{"arrayFrom", `function (f) { return Array.from({ length: 3 }, () => f())[2] }`},
	{"sort", `function (f) { var s; [2, 1].sort(function () { s = f(); return 0 }); return s }`},
	{"tail", `(function () { 'use strict'; function t(f) { return f() } return function (f) { var s; for (var i = 0; i < 3; i++) s = t(f); return s } })()`},
	{"tailMethod", `(function () { 'use strict'; function t(o) { return o.f() } return function (f) { var o = { f }, s; for (var i = 0; i < 3; i++) s = t(o); return s } })()`},
	{"tailThroughCall", `(function () { 'use strict'; function t(f) { return f.call(undefined) } return function (f) { var s; for (var i = 0; i < 3; i++) s = t(f); return s } })()`},
	{"tailDeep", `(function () { 'use strict'; function t(n, f) { return n ? t(n - 1, f) : f() } function d(n, f) { if (n == 0) return t(3, f); var x = d(n - 1, f); return x } return function (f) { return d(45, f) } })()`},
	{"getter", `function (f) { var o = {}, s; Object.defineProperty(o, 'g', { get: f }); for (var i = 0; i < 3; i++) s = o.g; return s }`},
	{"valueOf", `function (f) { var o = { valueOf: f }, s; for (var i = 0; i < 3; i++) s = +o; return s }`},
	{"iterator", `function (f) { var o = { [Symbol.iterator]() { var n = 0; return { next() { return { done: n++ > 1, value: f() } } } } }, s; for (var x of o) s = x; return s }`},
}

// scopeRuns has a maker's functions called a way, by sites that meet them
// alone, with plain functions of other code between, and after a time of
// the plain ones alone: what each answered that was not its r is counted.
const scopeRuns = `
	var v = 'global', late = [], wrong = {};
	var plains = [0, 1, 2, 3, 4, 5, 6, 7].map(i => (0, eval)(i & 1 ? '() => ' + i : '(function () { return ' + i + ' })'));
	function runs(name, make, way) {
		var alone = way(), mixed = way(), after = way();
		for (var r = 0; r < 48; r++) {
			ask(name + ' alone', alone, make, r);
			mixed(plains[r & 7]);
			ask(name + ' mixed', mixed, make, r);
			after(plains[r & 7]); after(plains[r + 3 & 7]);
			if (r >= 32) ask(name + ' after others', after, make, r);
		}
	}
	function ask(name, way, make, r) {
		var x;
		try { x = way(make(r)) } catch (e) { x = String(e) }
		if (x !== r) { var w = wrong[name] ??= { n: 0, is: x }; w.n++ }
	}`

// scopeModes are the tiers the scopes' tests run.
var scopeModes = []struct {
	name       string
	cfg        Config
	set        func(*jitTestConfig)
	background bool
}{
	{name: "tiers", cfg: Config{JIT: true}.withNative(true)},
	{name: "background", cfg: Config{JIT: true}.withNative(true), background: true},
	{name: "no baseline", cfg: Config{JIT: true, JITNoBaseline: true}.withNative(true)},
	{name: "baseline alone", cfg: Config{JIT: true}.withNative(true), set: func(jc *jitTestConfig) { jc.baselineFirst, jc.baselineOnly = true, true }},
	{name: "no inlining", cfg: Config{JIT: true}.withNative(true), set: func(jc *jitTestConfig) { jc.noInline = func(*bytecode.Function) bool { return true } }},
	{name: "the Go table", cfg: Config{JIT: true}.withNative(false)},
	{name: "interpreter", cfg: Config{}.withNative(true)},
}

// Functions made inside a with statement, or where a direct eval has
// declared variables, find what the scope holds whoever calls them and
// however long the caller, and they, have run natively: the frame of one
// that hands the scope on to what it makes has it, where a native frame
// would not (bytecode.Function's NeedsScopes). Every way of making one is
// called every way: in one of the modes, and in every mode with
// QUICKJS_JIT_FULL set.
func TestJITFunctionsInScopes(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for i, mode := range scopeModes {
		for j, way := range scopeWays {
			t.Run(mode.name+"/"+way.name, func(t *testing.T) {
				t.Parallel()
				if mode.set != nil {
					jitTestSwitch(t, mode.set)
				}
				r := newTestRuntime(t, mode.cfg)
				defer r.Close()
				r.SetEvaluator(captureEvaluator)
				if mode.cfg.JIT {
					r.jitStress = jitStressConfig{}
					r.SetJITWarmUp(8, 8)
					r.SetJITBackground(mode.background)
				}
				var src strings.Builder
				src.WriteString(scopeRuns)
				for k, m := range scopeMakers {
					if !jitFullTests && (j+k)%len(scopeModes) != i {
						continue
					}
					fmt.Fprintf(&src, "\nruns('%s', function (r) { %s }, function () { return (%s) });", m.name, m.src, way.src)
				}
				if _, err := r.Run(compileForTest(t, src.String())); err != nil {
					t.Fatal(err)
				}
				if err := r.DrainJobs(); err != nil {
					t.Fatal(err)
				}
				got, err := r.Run(compileForTest(t, `
					for (var [h, r] of late) if (h.y !== r) (wrong['withAsync after its await'] ??= { n: 0, is: h.y }).n++;
					if (v !== 'global') wrong.global = { n: 1, is: v };
					Object.entries(wrong).map(([k, w]) => k + ': ' + w.n + ', ' + w.is).join('\n')`))
				if err != nil {
					t.Fatal(err)
				}
				if s := r.strGo(got.String()); s != "" {
					t.Errorf("answers that are not the scope's:\n%s", s)
				}
			})
		}
	}
}

// A function that needs the scopes it was made inside is never native
// code's, whichever way it would come to be: called until it is warm, at a
// loop's header and in a loop's turn (loops), in a recursion whose deepest
// call makes the first function that looks a name up (recurs), and in a
// generator suspended before it makes one (yields); no link lets a generic
// call make it, and it is no call's target by its code, tried by the
// compiler or not (once). Beside each, one that asks nothing of the scopes
// (free, freeGen) is compiled as any function is. So it is of functions
// frozen before their first call.
func TestJITScopedFunctionsAreGos(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, scope := range []struct {
		name, open, close string
		frozen            bool
	}{
		{"with", `with ({ v: r }) {`, `}`, false},
		{"with, frozen", `with ({ v: r }) {`, `}`, true},
		{"eval", `eval('var v = r');`, ``, false},
	} {
		t.Run(scope.name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.SetEvaluator(captureEvaluator)
			prog := compileForTest(t, `
				var v = 'global', wrong = [];
				function make(r) { `+scope.open+`
					return {
						loops: function loops(n) { var s = 0; for (var i = 0; i < n; i++) s = i % 64 === 63 ? (function () { return v })() : s + 1; return s },
						recurs: function recurs(n) { if (n === 0) return (() => v)(); var x = recurs(n - 1); return x },
						yields: function* yields(n) { var s = 0; for (var i = 0; i < n; i++) s += i; yield s; for (var i = 0; i < n; i++) s += i; yield (() => v)() },
						once: function once() { return (() => v)() },
						free: function free(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + i * 3) | 0; return s },
						freeGen: function* freeGen(n) { var s = 0; for (;;) { for (var i = 0; i < n; i++) s = (s + i) | 0; yield s } } };
				`+scope.close+` }
				function expect(name, got, want) { if (got !== want && wrong.length < 9) wrong.push(name + ' ' + String(got) + ', want ' + want) }
				function drive(o, r) {
					for (var i = 0; i < 40; i++) {
						expect('loops', o.loops(64), r);
						expect('recurs', o.recurs(i), r);
						expect('free', o.free(100), 14850);
					}
				}
				var last = make(0), kept = [], gen = last.freeGen(100);
				for (var r = 0; r < 60; r++) {
					last = make(r);
					drive(last, r);
					var g = last.yields(40); g.next(); kept.push([g, r]);
					if (kept.length > 8) { var [g, was] = kept.shift(); expect('yields', g.next().value, was) }
					for (var i = 0; i < 9; i++) gen.next();
				}
				expect('once', last.once(), 59);
				expect('loops, long', last.loops(64 * 5000), 59);
				for (var [g, was] of kept) expect('yields, late', g.next().value, was);
				wrong.join('; ')`)
			if scope.frozen {
				regcomp.FreezeNow(prog)
				if i := slices.IndexFunc(prog.Pool(), func(c bytecode.Constant) bool { return c.Fn != nil && c.Fn.Name == "make" }); i < 0 || !prog.Pool()[i].Fn.Frozen() {
					t.Fatal("make, and what it makes, are not frozen")
				}
			}
			got, err := r.Run(prog)
			if err != nil {
				t.Fatal(err)
			}
			if s := r.strGo(got.String()); s != "" {
				t.Errorf("answers that are not the scope's: %s", s)
			}
			last := globalObject(r, "last")
			for _, c := range []struct {
				name string
				free bool
			}{{"loops", false}, {"recurs", false}, {"yields", false}, {"once", false}, {"free", true}, {"freeGen", true}} {
				if code := jitCallbackCodeForTest(r, c.name).code; code != c.free {
					t.Errorf("%s has code: %v, want %v", c.name, code, c.free)
				}
				fd := r.objFn(r.objGetOwn(last, r.atoms.intern(c.name)).value().Object())
				cl := fd.closure
				if cl.fn.NeedsScopes == c.free {
					t.Errorf("%s needs scopes: %v, want %v", c.name, cl.fn.NeedsScopes, !c.free)
				}
				if cl.fn.Generator {
					continue
				}
				if generic := r.jitRegLinkFlags(cl, cl.reg)&abi.LinkNotGeneric == 0; generic != c.free {
					t.Errorf("%s: a generic call makes it: %v, want %v", c.name, generic, c.free)
				}
				if target := r.jitRegTargetFree(&funcData{closure: cl}, cl, cl.reg); target != c.free {
					t.Errorf("%s: a call's target by its code: %v, want %v", c.name, target, c.free)
				}
			}
		})
	}
}

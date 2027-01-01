//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// A templateCodeForm is a way native code enters a function: hot calls g,
// what a run of the program made, with each element of a. How it knows g:
// by its code (byCode), or by the object, which a function of another run is
// not. body is what the program makes, a plain function where it is empty.
type templateCodeForm struct {
	name   string
	byCode bool
	body   string
	hot    string
}

var templateCodeForms = []templateCodeForm{
	{"call", true, "", `function hot(g, a) { var s = 0; for (var i = 0; i < a.length; i++) s += g(a[i]); return s }`},
	{"arrow", true, `x => { if (x > 100) return id * 1000 + k; return x + id - id }`, `function hot(g, a) { var s = 0; for (var i = 0; i < a.length; i++) s += g(a[i]); return s }`},
	{"method", true, "", `var o = { g: null }; function hot(g, a) { o.g = g; var s = 0; for (var i = 0; i < a.length; i++) s += o.g(a[i]); return s }`},
	{"several", true, "", `var two = [x => x * 2, x => x + 5]; function hot(g, a) { var s = 0; for (var i = 0; i < a.length; i++) { s += two[0](i) + two[1](i); var f = i === 1 ? two[1] : g; s += f(a[i]) } return s }`},
	{"level", true, "", `function inner(g, x) { return g(x) + 1 } function hot(g, a) { var s = 0; for (var i = 0; i < a.length; i++) s += inner(g, a[i]); return s }`},
	{"tail", true, "", `function to(g, x) { "use strict"; return g(x) } function hot(g, a) { var s = 0; for (var i = 0; i < a.length; i++) s += to(g, a[i]); return s }`},
	{"map", true, "", `function hot(g, a) { return a.map(g)[a.length - 1] }`},
	{"forEach", true, `Object.assign(function (x) { if (x > 100) hot.s += id * 1000 + k; else hot.s += x + id - id })`, `function hot(g, a) { hot.s = 0; a.forEach(g); return hot.s }`},
	{"some", true, "", `function hot(g, a) { var s = 0; a.some(function (x) { return x < 0 }); a.filter(g); return a.find(g) + a.findIndex(g) }`},
	{"forwarded", true, "", `function by() { return by.g.apply(this, arguments) } by.g = null; function hot(g, a) { by.g = g; var s = 0; for (var i = 0; i < a.length; i++) s += by(a[i]); return s }`},
	{"loop", true, `function (x) { var s = 0; for (var i = 0; i < 200; i++) s += x > 100 ? i * k : i; return s + id - id }`, `function hot(g, a) { var s = 0; for (var i = 0; i < a.length; i++) s += g(a[i]); return s }`},
	{"new", true, `function (x) { this.v = x > 100 ? id * 1000 + k : x + id - id }`, `function hot(g, a) { var s = 0; for (var i = 0; i < a.length; i++) s += new g(a[i]).v; return s }`},
	{"getter", true, `{ x: 0, get v() { return this.x > 100 ? id * 1000 + k : this.x + id - id } }`, `function hot(g, a) { var s = 0; for (var i = 0; i < a.length; i++) { g.x = a[i]; s += g.v } return s }`},
	{"setter", true, `{ x: 0, set v(x) { this.x = x > 100 ? id * 1000 + k : x + id - id } }`, `function hot(g, a) { var s = 0; for (var i = 0; i < a.length; i++) { g.v = a[i]; s += g.x } return s }`},
	{"bound", false, `(function (x) { if (x > 100) return id * 1000 + k; return x + id - id }).bind(null)`, `function hot(g, a) { var s = 0; for (var i = 0; i < a.length; i++) s += g(a[i]); return s }`},
	{"generator", false, `function* (x) { yield x > 100 ? id * 1000 + k : x + id - id; yield id }`, `function hot(g, a) { var s = 0; for (var i = 0; i < a.length; i++) for (var y of g(a[i])) s += y; return s }`},
}

func templateCodeProgram(body string) string {
	if body == "" {
		body = `function (x) { if (x > 100) return id * 1000 + k; return x + id - id }`
	}
	return `(function () { var id = ++turn, k = id * 2; gs.push(` + body + `) })()`
}

// templateCodeOf is the closure of what a run of a templateCodeForms'
// program made, the i'th: the function's, or its accessor's.
func templateCodeOf(t *testing.T, r *Runtime, i string) *closure {
	t.Helper()
	v, err := r.Run(compileForTest(t, `(function (g) { if (typeof g === "function") return g; var d = Object.getOwnPropertyDescriptor(g, "v"); return d.get || d.set })(gs[`+i+`])`))
	if err != nil {
		t.Fatal(err)
	}
	return r.objFn(v.Object()).closure
}

// A program run again in a runtime has templates of its own, with no
// register code until a closure of theirs is called. A hot function that
// has called those of three runs, and so knows the function by its code,
// calls a kept one of a fourth, which none has called: natively, inlined, as
// a loop's callback, in tail position or forwarded to, its body a loop's
// too, the answer is the interpreter's; and so where native
// code leaves the call to Go or the handlers, a bound function's, a
// generator's and the baseline tier's. A run gives no template register
// code, a call does.
func TestJITCallsTemplateWithoutCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, form := range templateCodeForms {
		for _, mode := range []string{"inlined", "called", "baseline"} {
			t.Run(form.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				switch mode {
				case "called":
					regNoInline(t)
				case "baseline":
					jitTestSwitch(t, func(jc *jitTestConfig) { jc.baselineOnly = true })
				}
				want, r := newTestRuntime(t, Config{}), jitRuntimeForTest(t, Config{JIT: true})
				r.SetJITBackground(false)
				ask := func(src string) {
					t.Helper()
					p := compileForTest(t, src)
					a, aerr := want.Run(p)
					b, berr := r.Run(p)
					if as, bs := regNativeShow(want, a, aerr), regNativeShow(r, b, berr); as != bs {
						t.Fatalf("%s: with the JIT %s, the interpreter %s", src, bs, as)
					}
				}
				ask(`var turn = 0, gs = []; ` + form.hot)
				again := compileForTest(t, templateCodeProgram(form.body))
				for range 7 {
					for _, rt := range []*Runtime{want, r} {
						if _, err := rt.Run(again); err != nil {
							t.Fatal(err)
						}
					}
				}
				for range 3 {
					ask(`for (var i = 0; i < 3000; i++) hot(gs[i % 3], [1, 2, 3])`)
				}
				if mode != "baseline" && form.name != "bound" {
					if got, code := templateCodeKnown(r, templateCodeOf(t, r, "0").fn); !code {
						countErrorf(t, "no native code but the function's own")
					} else if got != form.byCode {
						countErrorf(t, "native code knows the function by its code: %v, want %v", got, form.byCode)
					}
				}
				for _, i := range []string{"3", "4", "5"} {
					if form.name != "bound" && templateCodeOf(t, r, i).reg != nil {
						t.Errorf("function %s has register code before its first call", i)
					}
					ask(`hot(gs[` + i + `], [1, 2, 1000])`)
					ask(`hot(gs[` + i + `], [1, 2, 3])`)
					if form.name != "bound" && templateCodeOf(t, r, i).reg == nil {
						t.Errorf("function %s has no register code after its first call", i)
					}
				}
			})
		}
	}
}

// templateCodeKnown reports whether r's valid code of functions but fn is
// any (code), and whether some of it calls, or has inlined, fn by its code:
// holding fn, and no function object of it.
func templateCodeKnown(r *Runtime, fn *bytecode.Function) (byCode, code bool) {
	for _, e := range r.jit.regCache {
		if e.code == nil || e.invalid || e.keep == nil || e.key.Pointer.Value() == fn {
			continue
		}
		code = true
		if slices.Contains(e.keep.fns, fn) && !slices.ContainsFunc(e.keep.holders, func(o Object) bool {
			fd := r.objFn(o)
			return fd != nil && fd.closure != nil && fd.closure.fn == fn
		}) {
			byCode = true
		}
	}
	return byCode, code
}

// A call left to Go for the callee's template alone, which has no register
// code yet, says nothing of the code that left it: a hot function that calls
// the kept functions of many runs, each for the first time, is compiled,
// asked to be compiled again, invalidated and judged slow no more often than
// where each of them was called before, and the function stays one to
// inline. The function's own code is not asked: Go, which finishes the loop
// a callback's first call left, enters it there as any loop of Go's does.
func TestJITTemplateWithoutCodeCountsForNothing(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, form := range templateCodeForms {
		if !form.byCode || form.name == "getter" || form.name == "setter" {
			// What those two keep is an object, no function to call.
			continue
		}
		for _, mode := range []string{"inlined", "called"} {
			t.Run(form.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				if mode == "called" {
					regNoInline(t)
				}
				type counts struct {
					compiled, reopts, invalidated, slow uint64
					inlined                             bool
				}
				count := func(called bool) (counts, uint64) {
					r := jitRuntimeForTest(t, Config{JIT: true})
					r.SetJITBackground(false)
					run := func(src string, times int) {
						t.Helper()
						p := compileForTest(t, src)
						for range times {
							if _, err := r.Run(p); err != nil {
								t.Fatal(err)
							}
						}
					}
					run(`var turn = 0, gs = [], at = 0; `+form.hot, 1)
					run(templateCodeProgram(form.body), 100)
					fn := templateCodeOf(t, r, "0").fn
					now := func() (c counts) {
						s := r.JITStats()
						c = counts{compiled: s.Compiled, reopts: s.Reoptimized, invalidated: r.jit.invalidated, inlined: !r.jitNoInlined(fn)}
						for k, l := range r.jit.regLearned {
							if k.Pointer.Value() != fn {
								c.slow += l.slowJudged
							}
						}
						return c
					}
					run(`for (var i = 0; i < 3000; i++) hot(gs[i % 3], [1, 2, 3])`, 4)
					// The same calls of the function either way: of each run's,
					// or of the first three's again.
					of := "i % 3"
					if called {
						of = "i"
					}
					run(`hot.s = 0; for (var i = 3; i < 100; i++) (function (g, x) { g(x) })(gs[`+of+`], 1)`, 1)
					// The program that calls them, its code settled.
					const first = `for (at = from; at < to; at++) for (var i = 0; i < 20; i++) hot(gs[many ? at : at % 3], [1, 2, 3])`
					run(`function calls(from, to, many) { `+first+` }`, 1)
					run(`calls(3, 100, false)`, 20)
					// The first of them: hot's code, which may have no entry
					// past a call it makes of functions it knows alone, is
					// compiled again with one, once (jitRegResumeSeen).
					run(`calls(3, 10, true)`, 1)
					before, exits := now(), r.jit.hosts+r.jit.guards+r.jit.goCalls
					run(`calls(10, 100, true)`, 5)
					c := now()
					c.compiled, c.reopts, c.invalidated, c.slow = c.compiled-before.compiled, c.reopts-before.reopts, c.invalidated-before.invalidated, c.slow-before.slow
					return c, r.jit.hosts + r.jit.guards + r.jit.goCalls - exits
				}
				want, base := count(true)
				got, exits := count(false)
				if got != want {
					t.Errorf("the first calls' %+v; of functions called before, %+v", got, want)
				}
				if form.name == "new" {
					// A function called before, or constructed by other
					// code, is Go's too the first time a construction that
					// knows its code meets it: Go says there which pool
					// its objects are from (jitCodeRoom).
					base -= 90
				}
				// One exit, or one call of Go, a template.
				if exits < base+90 || exits > base+2*90 {
					t.Errorf("the first calls of 90 templates left native code or called Go %d times, those of functions called before %d", exits, base)
				}
			})
		}
	}
}

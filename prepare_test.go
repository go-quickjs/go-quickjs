package quickjs_test

import (
	"fmt"
	"sync"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// A function's tables are made as it first runs (vm's regExtend), and so are
// the templates of the functions it makes. Each case is loaded in one
// evaluation, which calls none of its functions, and called from another, so
// that every maker is first run there: whatever a function takes from the
// code around it is as it is where that code runs at once.
func TestFunctionsFirstRunAfterTheirLoad(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, load, call, want string }{
		{"direct eval", `function f(a) { function g(b) { return eval("a + b + (() => a)()") } return g }`,
			`f(1)(2)`, "4"},
		{"eval's var", `function f() { return function g(s) { eval(s); return function () { return typeof x + x } } }`,
			`f()("var x = 3")()`, "number3"},
		{"with", `function f(o) { with (o) { return function () { return function () { return p } } } }`,
			`f({p: 5})()()`, "5"},
		{"generator", `function f(n) { return function* () { for (let i = 0; i < n; i++) yield () => i } }`,
			`[...f(3)()].map(g => g()).join()`, "0,1,2"},
		{"class", `function f(k) { return class A { #p = k; static s = [k, () => this.name]; q = () => this.#p; get [k]() { return this.#p }
				static { this.t = () => new this().q() } has(o) { return #p in o } } }`,
			`var A = f("k"), a = new A(); [a.q(), a.k, A.s[0], A.s[1](), A.t(), a.has(a), a.has({})].join()`, "k,k,k,A,k,true,false"},
		{"super", `function f(B) { return class extends B { constructor() { const g = () => super(); g(); this.y = () => super.m() } } }`,
			`new (f(class { m() { return "m" } }))().y()`, "m"},
		{"new.target", `function f() { return function G() { return {t: () => (() => new.target)()} } }`,
			`var G = f(); [new G().t() === G, G().t()].join()`, "true,"},
		{"arguments", `function f() { return () => () => arguments[1] }`, `f(1, 2)()()`, "2"},
		{"template object", "function f() { return () => (s => s)`a${1}b` }", `var g = f(); [g() === g(), g() === f()()].join()`, "true,true"},
		{"its own name", `function f() { return function self(n) { return n ? self(n - 1) : (() => self.name)() } }`, `f()(2)`, "self"},
		{"literals", `function f() { return () => [{a: 1, b: [2, "x", 3n]}, /r+/gi, -0.5] }`,
			`var [o, re, n] = f()(); [JSON.stringify(o, (k, v) => typeof v === "bigint" ? v + "n" : v), re, re.flags, n].join("|")`,
			`{"a":1,"b":[2,"x","3n"]}|/r+/gi|gi|-0.5`},
		{"shows itself", "function f(a, b, c = 1) { return function named(x) {\n  return null.y } }",
			`var g = f(); var s; try { g() } catch (e) { s = e.stack.split("\n")[1].trim() } [f.length, f.name, g.length, g.name, g.toString(), s].join("|")`,
			"2|f|1|named|function named(x) {\n  return null.y }|at named (load.js:2:15)"},
	} {
		for _, opts := range []struct {
			name string
			opts []quickjs.Option
		}{{"plain", nil}, {"limit", []quickjs.Option{quickjs.WithMemoryLimit(64 << 20)}}, {"debugger", []quickjs.Option{quickjs.WithDebugger()}}} {
			t.Run(tc.name+"/"+opts.name, func(t *testing.T) {
				t.Parallel()
				rt := quickjs.New(opts.opts...)
				defer rt.Close()
				if _, err := rt.EvalFile("load.js", tc.load); err != nil {
					t.Fatal(err)
				}
				v, err := rt.EvalFile("call.js", tc.call)
				if err != nil {
					t.Fatal(err)
				}
				if got := v.String(); got != tc.want {
					t.Errorf("%s = %q, want %q", tc.call, got, tc.want)
				}
			})
		}
	}
}

// Runtimes that share a program each make the tables of the functions they
// run, at once, and each may run functions the others do not, whose object
// literals' roots a realm keeps from run to run: the program's list of them
// grows with what any runtime compiled.
func TestProgramRunsDifferentFunctionsInEachRuntime(t *testing.T) {
	t.Parallel()
	const makers = 6
	src := "var out = [];\n"
	for i := range makers {
		src += fmt.Sprintf(`function make%[1]d(n) { return function () { const o = {}; o.a%[1]d = n; return () => ({n: o.a%[1]d, k: %[1]d, ...o}) } }
if (pick.includes(%[1]d)) { const o = make%[1]d(run)()(); out.push([o.n, o.k, o.a%[1]d].join(":")) }
`, i)
	}
	p, err := quickjs.Compile("shared.js", src+"out.join()")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			rt := quickjs.New()
			defer rt.Close()
			for run := range 6 {
				// A run calls some of what the one before did not.
				a, b := (g+run)%makers, (g+3*run+1)%makers
				lo, hi := min(a, b), max(a, b)
				want := fmt.Sprintf("%d:%d:%d", run, lo, run)
				if hi != lo {
					want += fmt.Sprintf(",%d:%d:%d", run, hi, run)
				}
				if err := rt.Set("run", run); err != nil {
					t.Error(err)
					return
				}
				if _, err := rt.Eval(fmt.Sprintf("var pick = [%d, %d]", lo, hi)); err != nil {
					t.Error(err)
					return
				}
				v, err := rt.RunProgram(p)
				if err != nil {
					t.Error(err)
					return
				}
				if got := v.String(); got != want {
					t.Errorf("runtime %d, run %d: %q, want %q", g, run, got, want)
				}
			}
		})
	}
	wg.Wait()
}

// A program's first run in a realm lists the literals of every function of it
// compiled by the run's end, those another runtime ran meanwhile among them,
// whose makers may not have run in this one: what it keeps of them for the
// next run is nothing.
func TestProgramRunInAnotherRuntimeMeanwhile(t *testing.T) {
	t.Parallel()
	p, err := quickjs.Compile("shared.js", `meanwhile();
function make() { return function () { return function () { const o = {}; o.n = 1; return o } } }
pick === 0 ? 0 : pick === 1 ? make().length + 1 : make()()().n + 1`)
	if err != nil {
		t.Fatal(err)
	}
	newRuntime := func(meanwhile func() error) *quickjs.Runtime {
		rt := quickjs.New()
		t.Cleanup(func() { rt.Close() })
		if err := rt.Set("meanwhile", meanwhile); err != nil {
			t.Fatal(err)
		}
		return rt
	}
	run := func(rt *quickjs.Runtime, pick int) string {
		if err := rt.Set("pick", pick); err != nil {
			t.Fatal(err)
		}
		v, err := rt.RunProgram(p)
		if err != nil {
			t.Fatal(err)
		}
		return v.String()
	}
	other := newRuntime(func() error { return nil })
	ran := false
	rt := newRuntime(func() error {
		if !ran {
			ran = true
			if got := run(other, 2); got != "2" {
				t.Errorf("the other runtime's run = %s, want 2", got)
			}
		}
		return nil
	})
	// The first calls none of the functions, the next the outermost alone.
	for i, pick := range []int{0, 1, 2, 0, 2} {
		if got := run(rt, pick); got != fmt.Sprint(pick) {
			t.Errorf("run %d = %s, want %d", i, got, pick)
		}
	}
}

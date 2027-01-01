package quickjs

import (
	"errors"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// TestSetUncalled checks what a function not called yet keeps, by the ways a
// runtime compiles a script: its AST, in an ordinary runtime; no AST, where
// the runtime was told so by hostaccess.SetUncalled; and frozen, but for
// evaluated code's. Called, it answers alike.
func TestSetUncalled(t *testing.T) {
	t.Parallel()
	const src = "(function f(a) { return () => a + 1 })"
	program, err := Compile("program.js", src)
	if err != nil {
		t.Fatal(err)
	}
	ways := []struct {
		name string
		eval bool
		make func(r *Runtime) (*bytecode.Function, error)
	}{
		{"script", false, func(r *Runtime) (*bytecode.Function, error) { return r.compile(src, "script.js") }},
		{"program", false, func(r *Runtime) (*bytecode.Function, error) { return program.code(r) }},
		{"eval", true, func(r *Runtime) (*bytecode.Function, error) { return r.compileEval(src, vm.EvalRequest{}) }},
	}
	for _, u := range []regcomp.Uncalled{regcomp.UncalledAge, regcomp.UncalledReparse, regcomp.UncalledFreeze} {
		rt := New()
		defer rt.Close()
		hostaccess.SetUncalled(rt, u)
		for _, way := range ways {
			fn, err := way.make(rt)
			if err != nil {
				t.Fatalf("%s: %v", way.name, err)
			}
			var f *bytecode.Function
			for _, c := range fn.Pool() {
				if c.Fn != nil {
					f = c.Fn
				}
			}
			if f == nil || f.Name != "f" {
				t.Fatalf("%s: no function f", way.name)
			}
			// An ordinary one may have aged meanwhile, another test
			// running the collector.
			if u != regcomp.UncalledAge {
				if want := u == regcomp.UncalledFreeze && !way.eval; f.Frozen() != want {
					t.Errorf("%s, Uncalled %d: frozen %v; want %v", way.name, u, !want, want)
				}
				if f.Reg.DropAST() != 0 {
					t.Errorf("%s, Uncalled %d: its AST was kept", way.name, u)
				}
			}
			if f.RegCode() == nil {
				t.Errorf("%s, Uncalled %d: no register code", way.name, u)
			}
		}
		// A module's functions, the module's bindings made before its body.
		if _, err := rt.EvalModule("m.js", "export default (a) => () => a + 1; export function g() { return 2 }; globalThis.h = g"); err != nil {
			t.Fatal(err)
		}
		v, err := rt.Eval(src + "(1)() + h()")
		if err != nil {
			t.Fatal(err)
		}
		if v.String() != "4" {
			t.Errorf("Uncalled %d: got %v; want 4", u, v)
		}
	}
}

// TestUncalledDefaultExports calls what each form of `export default` makes
// after its function has let go of its AST, as test262's modules never do:
// its text is parsed again, and begins where the function does.
func TestUncalledDefaultExports(t *testing.T) {
	t.Parallel()
	for _, u := range []regcomp.Uncalled{regcomp.UncalledReparse, regcomp.UncalledFreeze} {
		for _, text := range []string{
			"function () { return 7 }",
			"function fn() { return 7 }",
			"function* () { yield 7 }",
			"function* fn() { yield 7 }",
			"async function () { return 7 }",
			"async function fn() { return 7 }",
			"async function* () { yield 7 }",
			"async function* fn() { yield 7 }",
			"() => 7",
			"async () => 7",
			"(function () { return 7 })",
			"class { static call() { return 7 } }",
			"class C { static call() { return 7 } }",
			"{ call() { return 7 } }",
		} {
			rt := New()
			hostaccess.SetUncalled(rt, u)
			rt.SetModuleLoader(func(spec, referrer string) (string, string, error) {
				return "export default " + text, spec, nil
			})
			_, err := rt.EvalModule("entry", `
				import d from "d";
				let v = Object.hasOwn(d, "call") ? d.call() : d();
				if (v.next) v = (await v.next()).value;
				globalThis.got = (await v) + " " + (typeof d === "function" ? d.toString() : "");`)
			want := "7 " + text
			switch text[0] {
			case '(':
				if text[1] == 'f' {
					want = "7 " + text[1:len(text)-1]
				}
			case '{':
				want = "7 "
			}
			if got, gotErr := rt.Get("got"); err != nil || gotErr != nil {
				t.Errorf("Uncalled %d: %s: %v", u, text, errors.Join(err, gotErr))
			} else if got.String() != want {
				t.Errorf("Uncalled %d: got %q, want %q", u, got, want)
			}
			rt.Close()
		}
	}
}

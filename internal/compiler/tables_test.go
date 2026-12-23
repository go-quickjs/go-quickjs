package compiler

import (
	"runtime"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// A function compiled at its first call has its locals and constants in its
// body until then, its Function's own nil, and in the Function from then on;
// Tables gives them wherever they are, the same functions among them. Code
// compiled for a debugger, and top-level code, has them in the Function.
func TestTablesApartUntilTheFirstCall(t *testing.T) {
	t.Parallel()
	const src = `function f(a) { let b = a; return [() => b, function g() { return () => b }] }`
	_, main := compileText(t, src, false, false)
	f := findNamed(main, "f")
	if f.Locals != nil || f.Constants != nil {
		t.Fatalf("before its first call f has %d locals and %d constants of its own, want none", len(f.Locals), len(f.Constants))
	}
	locals, consts := f.Tables()
	if len(locals) != f.LocalCount || len(consts) != 2 || consts[0].Fn == nil || consts[1].Fn == nil {
		t.Fatalf("f's tables are %d locals and %d constants, want %d and 2", len(locals), len(consts), f.LocalCount)
	}
	if f.RegCode() == nil {
		t.Fatal("f has no register code")
	}
	if len(f.Locals) != len(locals) || len(f.Constants) != 2 || &f.Constants[0] != &consts[0] {
		t.Errorf("compiled, f has %d locals and %d constants, want its tables", len(f.Locals), len(f.Constants))
	}
	if got := f.Pool(); &got[0] != &consts[0] {
		t.Error("compiled, f's tables are not the ones it had")
	}
	_, debug := compileText(t, src, false, true)
	if f := findNamed(debug, "f"); f.Locals == nil || f.Constants == nil {
		t.Error("compiled for a debugger, f has no tables of its own")
	}
}

// Goroutines that read a function's tables while others compile it, or let
// go of its AST, all find them, as runtimes sharing a program do (CI's race
// job runs this).
func TestTablesReadWhileTheFunctionCompiles(t *testing.T) {
	t.Parallel()
	const src = `function f(a) { let b = a; return [() => b, function g() { return b }] }`
	for range 50 {
		_, main := compileText(t, src, false, false)
		f := findNamed(main, "f")
		var wg sync.WaitGroup
		inner := make([]*bytecode.Function, 8)
		for i := range inner {
			wg.Go(func() {
				switch i % 4 {
				case 0:
					if f.RegCode() == nil {
						t.Error("f has no register code")
					}
				case 1:
					f.Reg.DropAST()
				case 2:
					runtime.Gosched()
				}
				locals, consts := f.Tables()
				if len(locals) != f.LocalCount || len(consts) != 2 {
					t.Errorf("f's tables are %d locals and %d constants, want %d and 2", len(locals), len(consts), f.LocalCount)
					return
				}
				inner[i] = consts[1].Fn
			})
		}
		wg.Wait()
		// Every reader found f's g: the one f keeps once its code is
		// compiled, or, read before a collection had f frozen
		// (regcomp's AgeASTs), one that thawing f made again.
		f.RegCode()
		for i, g := range inner {
			if g == nil || g.Name != "g" || g != inner[0] && g.Text != inner[0].Text {
				t.Fatalf("goroutine %d found %v, not g", i, g)
			}
		}
		if a, b := f.Pool()[1].Fn, f.Pool()[1].Fn; a != b || a != f.Constants[1].Fn {
			t.Fatal("compiled, f has more than one g")
		}
	}
}

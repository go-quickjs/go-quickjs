package mir

import (
	"errors"
	"testing"

	jscompile "github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// noEntryFeedback answers each call's site with one native target, a
// call of register code (Window).
type noEntryFeedback struct {
	arm64BenchFeedback
	p *ir.Program
}

func (f noEntryFeedback) NativeCalls(pc int) []ssa.CallSite {
	in := f.p.Code[pc]
	if in.Op != ir.Host || !in.Window {
		return nil
	}
	return []ssa.CallSite{{Callee: 0x10000, Closure: 0x20000, Entry: 0x30000,
		Argc: in.Extra, Method: in.When, ThisSlot: -1, Window: in.Left.Slot + 1, LocalCount: 8}}
}

// A native call whose callee may have no call entry at run time goes on
// through Go, and one that may not call Go -- no window, which no register
// code's call lacks, so its site is made by hand, and an encoding with no
// call of Go -- is not compiled (ErrNoCallEntry), on both architectures:
// code had no way past such a callee. Register code's calls, which have a
// window, compile with or without the call of Go.
func TestNoCallEntryRefused(t *testing.T) {
	t.Parallel()
	ast, err := parser.Parse(`function f(g, n) { let s = 0; for (let i = 0; i < n; i++) s += g(i); return s }`, parser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn, err := jscompile.Compile(ast, jscompile.Options{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := jitcompile.LowerReg(fn.Constants[0].Fn.RegCode(), fn.Constants[0].Fn)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name           string
		window, callGo bool
		refused        bool
	}{
		{"window, calls of Go", true, true, false},
		{"window, no calls of Go", true, false, false},
		{"no window, no calls of Go", false, false, true},
	} {
		f, err := ssa.BuildWith(p, noEntryFeedback{p: p})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		ssa.Optimize(f)
		if n := nativeCallsWindowed(f, tc.window); n == 0 {
			t.Fatalf("%s: the build made no native call", tc.name)
		}
		enc := abi.Encoding{ValueSize: 16, StoreRef: 1}
		if tc.callGo {
			enc.CallGo = 1
		}
		for _, arch := range []string{"amd64", "arm64"} {
			compile := compileAMD64
			if arch == "arm64" {
				compile = compileARM64
			}
			var w Workspace
			w.init()
			_, err := compile(&w, f, enc, Settings())
			switch {
			case tc.refused && !errors.Is(err, ErrNoCallEntry):
				t.Errorf("%s, %s: %v, want ErrNoCallEntry", tc.name, arch, err)
			case tc.refused && !errors.Is(err, ErrUnsupported):
				t.Errorf("%s, %s: %v, not a refusal (ErrUnsupported)", tc.name, arch, err)
			case !tc.refused && errors.Is(err, ErrNoCallEntry):
				t.Errorf("%s, %s: refused (%v)", tc.name, arch, err)
			}
		}
	}
}

// nativeCallsWindowed is how many of f's values are native calls of a
// known target, their sites' windows taken away where window is false.
func nativeCallsWindowed(f *ssa.Func, window bool) int {
	n := 0
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op != ssa.OpCall || v.IC == nil || len(v.IC.Calls) == 0 {
				continue
			}
			n++
			if !window {
				for _, site := range v.IC.Calls {
					site.Window = 0
				}
			}
		}
	}
	return n
}

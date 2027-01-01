package mir

import (
	"testing"

	jscompile "github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// A call at a site that has learned a function, whose callee is a number the
// code itself made, describes its state as any other call's does, and the
// frame's layout has room for the words it writes (shapeOf): code compiled
// before a call has met what it calls. Its compile was refused where it wrote
// one.
func TestCallOfANumberHasRoom(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		`function f(x, n, a) { let s = 0; for (let i = 0; i < n; i++) s += (x * i)(a + i, i * 3); return s }`,
		`function f(x, n, a) { let s = a + 1; for (let i = 0; i < n; i++) { const q = i / 2, z = i * 7; s = (x - i)(q) + s + z + q; } return s }`,
	} {
		ast, err := parser.Parse(src, parser.Options{})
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
		f, err := ssa.BuildWith(p, noEntryFeedback{p: p})
		if err != nil {
			t.Fatal(err)
		}
		ssa.Optimize(f)
		number := false
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				if v.Op == ssa.OpCall && len(v.Calls()) != 0 && v.Calls()[0].Go == 0 {
					number = v.Args[len(v.Args)-v.Calls()[0].Argc-1].Op == ssa.OpBoxF64
				}
			}
		}
		if !number {
			t.Fatalf("no native call of a number in %s", src)
		}
		enc := abi.Encoding{ValueSize: 8, StoreRef: 1, CallGo: 1}
		opts := Settings()
		opts.CheckAllocations = true
		for _, arch := range []string{"amd64", "arm64"} {
			compile := compileAMD64
			if arch == "arm64" {
				compile = compileARM64
			}
			var w Workspace
			w.init()
			if _, err := compile(&w, f, enc, opts); err != nil {
				t.Errorf("%s: %s: %v", arch, src, err)
			}
		}
	}
}

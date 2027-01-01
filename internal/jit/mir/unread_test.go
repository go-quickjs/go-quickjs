package mir

import (
	"testing"

	jscompile "github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// TestUnread: a guard is unread, and so makes no address, where no value has it
// for an argument or a shadow.
func TestUnread(t *testing.T) {
	t.Parallel()
	read, unread := 0, 0
	for _, all := range []bool{true, false} {
		ast, err := parser.Parse(`function f(a, b, n) { var s = 0; for (var i = 0; i < n; i++) { s += a.x; s += b.x } return s }`, parser.Options{})
		if err != nil {
			t.Fatal(err)
		}
		fn, err := jscompile.Compile(ast, jscompile.Options{})
		if err != nil {
			t.Fatal(err)
		}
		fn = fn.Constants[0].Fn
		p, err := jitcompile.LowerReg(fn.RegCode(), fn)
		if err != nil {
			t.Fatal(err)
		}
		f, err := ssa.BuildWith(p, nativeCallBenchFeedback{p: p})
		if err != nil {
			t.Fatal(err)
		}
		ssa.Optimize(f)
		if !all {
			// What reads a guard in a block reads the first one there, which
			// leaves the others for their checks alone.
			for _, b := range f.Blocks {
				var first *ssa.Value
				for _, v := range b.Values {
					for i, a := range v.Args {
						if pointerGuard(a.Op) && a.Block == b {
							v.Args[i] = first
						}
					}
					if first == nil && pointerGuard(v.Op) {
						first = v
					}
				}
			}
		}
		c, err := prepare(nil, f, abi.Encoding{ValueSize: 8, StoreRef: 1, CallGo: 1}, Settings(), amd64Regs)
		if err != nil {
			t.Fatal(err)
		}
		readers := map[*ssa.Value]*ssa.Value{}
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				for _, a := range v.Args {
					readers[a] = v
				}
				if v.Shadow != nil {
					readers[v.Shadow] = v
				}
			}
		}
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				if !pointerGuard(v.Op) {
					continue
				}
				if r := readers[v]; c.unread(v) != (r == nil) {
					t.Errorf("%v unread is %v, and it is read by %v:\n%s", v, c.unread(v), r, f)
				} else if r == nil {
					unread++
				} else {
					read++
				}
			}
		}
	}
	if read == 0 || unread == 0 {
		t.Errorf("%d guards read and %d not, want some of each", read, unread)
	}
}

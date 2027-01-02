package spanclock

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// goClock are the functions of the heap, of what paces Go's collector and of the
// JIT that read Go's own clock, as time.Now or as Coarse, each with why the 15 ms it may stand on Windows
// are nothing to it. What a collection, a step or a compile takes is a span of
// microseconds, and goes by Now.
var goClock = map[string]string{
	"heap.New":               "from when the heap is left alone, in minutes",
	"heap.Heap.Polled":       "minutes",
	"heap.Heap.turnLarge":    "the time between two turns, of which the sum counts",
	"heap.Heap.collectMajor": "from when the heap is left alone, in minutes",
	"heap.Heap.dueAt":        "as long as a collection took after its end, near the limit",
	"heap.init":              "ten seconds: what was left warm, at a cycle's end",
	"heap.Heap.StartProfile": "a seed",
	"gopace.InBubble":        "it asks whether a reading has a monotonic part, not what the time is",

	// Now, a call of the system on Windows, at each poll of native code is a
	// cost in every small loop.
	"vm.jitState.running":      "every poll asks, in steps of 50 ms",
	"vm.jitState.compileBegin": "taken from running's time, by the same clock",
	"vm.jitState.compileEnd":   "taken from running's time, by the same clock",
}

// TestShortSpansGoByNow fails for a use of Go's clock in those packages that
// goClock does not have, and for one of goClock's that is gone.
func TestShortSpansGoByNow(t *testing.T) {
	t.Parallel()
	found := map[string]bool{}
	for _, glob := range []string{"../heap/*.go", "../gopace/*.go", "../vm/jit*.go"} {
		files, err := filepath.Glob(glob)
		if err != nil || len(files) == 0 {
			t.Fatalf("%s: %v, %d files", glob, err, len(files))
		}
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range f.Decls {
				in := f.Name.Name + "."
				if fn, ok := d.(*ast.FuncDecl); ok {
					if fn.Recv != nil && len(fn.Recv.List) != 0 {
						typ := fn.Recv.List[0].Type
						if p, ok := typ.(*ast.StarExpr); ok {
							typ = p.X
						}
						if id, ok := typ.(*ast.Ident); ok {
							in += id.Name + "."
						}
					}
					in += fn.Name.Name
				}
				ast.Inspect(d, func(n ast.Node) bool {
					s, ok := n.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					id, ok := s.X.(*ast.Ident)
					if !ok {
						return true
					}
					switch id.Name + "." + s.Sel.Name {
					case "time.Now", "time.Since", "spanclock.Coarse":
					default:
						return true
					}
					if found[in] = true; goClock[in] == "" {
						t.Errorf("%s: %s reads Go's clock, which may stand for 15 ms on Windows: use Now, or say in goClock why it does", fset.Position(n.Pos()), in)
					}
					return true
				})
			}
		}
	}
	for in := range goClock {
		if !found[in] {
			t.Errorf("%s of goClock reads Go's clock no more", in)
		}
	}
}

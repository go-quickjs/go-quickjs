package vm

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
	"testing"
)

// TestBuiltinsRunInOnePlace holds the engine to one call of a built-in's
// function, callNative's: a call made elsewhere would be one that does not
// tell the collector, which finds nothing of what the built-in holds in Go's
// variables. A leaf the JIT calls by its form (jitLeafGo, in two places) is a
// built-in that runs no script and so meets no collection.
func TestBuiltinsRunInOnePlace(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	fset, found := token.NewFileSet(), map[string]int{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			in := "a variable's function"
			if fn, ok := d.(*ast.FuncDecl); ok {
				in = fn.Name.Name
			}
			ast.Inspect(d, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) != 3 {
					return true
				}
				if s, ok := call.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "native" {
					if in != "callNative" && in != "jitLeafGo" {
						t.Errorf("%s: %s calls %s itself, not by callNative", fset.Position(call.Pos()), in, types.ExprString(call.Fun))
					}
					found[in]++
				}
				return true
			})
		}
	}
	if found["callNative"] != 1 || found["jitLeafGo"] != 2 {
		t.Errorf("the calls the check knows are not where they were: %v", found)
	}
}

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

// TestBuiltinsAreWatched: every function of Go's that an object is made of is given to
// watchHeld or watchLeaf, or is a host's, whose own scope hostFunc opens: in a heap that is
// checked none comes back with something held and is not named.
func TestBuiltinsAreWatched(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	fset, found := token.NewFileSet(), map[string]int{}
	watched := func(at token.Pos, e ast.Expr) {
		name := ""
		if call, ok := e.(*ast.CallExpr); ok {
			f := call.Fun
			if x, ok := f.(*ast.IndexExpr); ok {
				f = x.X
			}
			switch f := f.(type) {
			case *ast.SelectorExpr:
				name = f.Sel.Name
			case *ast.Ident:
				name = f.Name
			}
		}
		if name != "watchHeld" && name != "watchLeaf" && name != "hostFunc" {
			t.Errorf("%s: a built-in's function is not watched: %.80s", fset.Position(at), types.ExprString(e))
		}
		found[name]++
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CompositeLit:
				if id, ok := n.Type.(*ast.Ident); ok && id.Name == "funcData" {
					for _, e := range n.Elts {
						if kv := e.(*ast.KeyValueExpr); types.ExprString(kv.Key) == "native" {
							watched(kv.Pos(), kv.Value)
						}
					}
				}
			case *ast.AssignStmt:
				for i, l := range n.Lhs {
					if types.ExprString(l) == "fd.native" {
						watched(n.Pos(), n.Rhs[i])
					}
				}
			}
			return true
		})
	}
	if found["watchHeld"] < 10 || found["watchLeaf"] != 3 || found["hostFunc"] != 1 {
		t.Errorf("what the check knows is not where it was: %v", found)
	}
}

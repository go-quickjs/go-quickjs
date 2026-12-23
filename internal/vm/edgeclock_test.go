package vm

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// TestBackEdgesKeepClock checks that the package's code changes the
// back-edge budget (Runtime's backEdges) only as the clock of back edges
// allows (edgeClock): by setBackEdges, which credits the change; by one, a
// back edge's; or to what native code that kept it in a register left of it
// (nativeCtx's budget). An assignment of anything else would be counted as
// so many back edges run.
func TestBackEdgesKeepClock(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == "setBackEdges" {
				seen++
				continue
			}
			ast.Inspect(d, func(n ast.Node) bool {
				as, ok := n.(*ast.AssignStmt)
				if !ok {
					return true
				}
				for i, l := range as.Lhs {
					if x, ok := l.(*ast.SelectorExpr); !ok || x.Sel.Name != "backEdges" {
						continue
					}
					if as.Tok == token.ASSIGN && len(as.Lhs) == len(as.Rhs) && budgetLeft(as.Rhs[i]) {
						seen++
						continue
					}
					t.Errorf("%s: backEdges changed with no credit: use setBackEdges", fset.Position(as.Pos()))
				}
				return true
			})
		}
	}
	if seen < 2 {
		t.Fatalf("found %d of the budget's writes, want setBackEdges and native code's", seen)
	}
}

// budgetLeft reports whether x is int(c.budget).
func budgetLeft(x ast.Expr) bool {
	call, ok := x.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	fn, ok := call.Fun.(*ast.Ident)
	arg, sel := call.Args[0].(*ast.SelectorExpr)
	return ok && sel && fn.Name == "int" && arg.Sel.Name == "budget"
}

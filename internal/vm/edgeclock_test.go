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

// TestCountersFilled checks that nothing raises the calls' counter or the back
// edges' (Runtime's interruptCounter and backEdges) but fillCalls and
// fillEdges, which leave the heap's request standing. Any other write counts
// one down, or makes a check due sooner: by setBackEdges with a constant of 0 or
// 1 or with the min of what there is, by callsWithin. The native code's
// generators only count down, or cut to 1 (setBackEdges).
func TestCountersFilled(t *testing.T) {
	t.Parallel()
	may := map[string]string{
		"fillCalls":            "",
		"fillEdges":            "",
		"setBackEdges":         "TestBackEdgesKeepClock's",
		"callsWithin":          "lowers it",
		"fillsHeld":            "what the two held back, the request having been taken",
		"checkInterruptWithin": "1, what was held back paying for it",
		"regexpLoopStop":       "a test's stop",
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	field := func(x ast.Expr, name string) bool {
		s, ok := x.(*ast.SelectorExpr)
		return ok && s.Sel.Name == name
	}
	small := func(x ast.Expr) bool {
		if l, ok := x.(*ast.BasicLit); ok {
			return l.Value == "0" || l.Value == "1"
		}
		c, ok := x.(*ast.CallExpr)
		if !ok {
			return false
		}
		id, ok := c.Fun.(*ast.Ident)
		return ok && id.Name == "min" && field(c.Args[0], "backEdges")
	}
	seen := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn := ""
			if fd, ok := d.(*ast.FuncDecl); ok {
				fn = fd.Name.Name
			}
			if _, ok := may[fn]; ok {
				seen[fn] = true
				continue
			}
			bad := func(n ast.Node, what string) {
				t.Errorf("%s: %s in %s: use fillCalls or fillEdges, by which the heap's request for a collection stands", fset.Position(n.Pos()), what, fn)
			}
			ast.Inspect(d, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.AssignStmt:
					for i, l := range n.Lhs {
						if !field(l, "interruptCounter") || n.Tok == token.SUB_ASSIGN {
							continue
						}
						if n.Tok != token.ASSIGN || len(n.Lhs) != len(n.Rhs) || !small(n.Rhs[i]) {
							bad(n, "interruptCounter written")
						}
					}
				case *ast.IncDecStmt:
					if n.Tok == token.INC && (field(n.X, "interruptCounter") || field(n.X, "backEdges")) && !(fn == "jitRegLeftOn" && field(n.X, "backEdges")) {
						bad(n, "a counter raised")
					}
				case *ast.CallExpr:
					if field(n.Fun, "setBackEdges") && !small(n.Args[0]) {
						bad(n, "setBackEdges of a budget")
					}
				}
				return true
			})
		}
	}
	for _, fn := range []string{"fillCalls", "fillEdges", "setBackEdges", "callsWithin", "fillsHeld"} {
		if !seen[fn] {
			t.Errorf("%s not found: the test looks for the wrong names", fn)
		}
	}
}

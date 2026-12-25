package mir

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
	"testing"
)

// TestWideConstantsInThePool holds amd64's backend to laying each constant
// that may be an address past the code's instructions (movImm, cmpWord),
// where a check of the addresses a code has reads them (Code's Text): it
// moves only what is known to be small itself, and names in an instruction
// one address alone, an exit's description, which the code's exits hold
// (exitThen).
func TestWideConstantsInThePool(t *testing.T) {
	t.Parallel()
	small := map[string]bool{
		"0": true, "1": true, "32": true, "abi.C2Span": true, "math.MaxInt32": true, "uint64(s.PC) + 1": true,
		"uint64(c.enc.GenCompleted)": true, "uint64(c.enc.GenExecuting)": true, "uint64(c.enc.GenSuspendedYield)": true, "uint64(c.enc.ClassCursor)": true,
	}
	files, err := filepath.Glob("amd64*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	moves := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Name.Name == "movImm" {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) != 2 {
					return true
				}
				switch f := types.ExprString(call.Fun); {
				case strings.HasSuffix(f, ".a.MovImm"):
					if moves++; !small[types.ExprString(call.Args[1])] {
						t.Errorf("%s: a move of %s, not by movImm", fset.Position(call.Pos()), types.ExprString(call.Args[1]))
					}
				case strings.HasSuffix(f, ".a.MovAddr") && fn.Name.Name != "exitThen":
					t.Errorf("%s: an address in an instruction", fset.Position(call.Pos()))
				}
				return true
			})
		}
	}
	if moves == 0 {
		t.Error("no move found")
	}
}

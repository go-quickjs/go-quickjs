package quickjs

import (
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoIntShiftedPastItsWidth fails where the module's code makes a value
// an int, uint or uintptr and then shifts it right by 32 bits or more: on
// 386 and arm such an int has 32 bits, the conversion has kept the low
// half, and the shift leaves 0 or -1 where 64-bit builds read the high
// bits. Shift the 64-bit value first and convert what is left (AGENTS.md:
// an int is 32 bits on 386 and arm). A cut of text that is not ASCII read
// past its bytes on 386 so, its count of a word's units made an int before
// it was shifted down; CI runs no such cut on a 32-bit build, so the rule
// is held here, on every build.
func TestNoIntShiftedPastItsWidth(t *testing.T) {
	t.Parallel()
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != "." && (strings.HasPrefix(name, ".") || name == "testdata" || strings.HasPrefix(name, "zz")) {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); path != "." && err == nil {
				return filepath.SkipDir // a module of its own
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil // a newer Go's file; that Go's run checks it
		}
		ast.Inspect(f, func(n ast.Node) bool {
			x, ok := n.(*ast.BinaryExpr)
			if !ok || x.Op != token.SHR {
				return true
			}
			call, ok := ast.Unparen(x.X).(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}
			if id, ok := call.Fun.(*ast.Ident); !ok || id.Name != "int" && id.Name != "uint" && id.Name != "uintptr" {
				return true
			}
			lit, ok := ast.Unparen(x.Y).(*ast.BasicLit)
			if !ok || lit.Kind != token.INT {
				return true
			}
			if v, ok := constant.Int64Val(constant.MakeFromLiteral(lit.Value, lit.Kind, 0)); ok && v >= 32 {
				t.Errorf("%s: %s(...) >> %d: the conversion keeps 32 bits on 386 and arm; shift first, then convert", fset.Position(x.Pos()), call.Fun.(*ast.Ident).Name, v)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

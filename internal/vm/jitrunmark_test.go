package vm

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestJITRunMarkWrites checks that the run calls of Go are of (jitState's
// regRunAt) and the clock its native code last went on at (Runtime's
// edgeOn) are written together, by jitRunSet, and the clock alone only by
// jitRunOn, for the same run: a write of one anywhere else leaves the other
// of another run, whose work the next call of Go of a native callee is then
// credited. Nor does generated code write either: its generators read
// regRunAt and do not know edgeOn.
func TestJITRunMarkWrites(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	mark := func(x ast.Expr) string {
		if s, ok := x.(*ast.SelectorExpr); ok && (s.Sel.Name == "regRunAt" || s.Sel.Name == "edgeOn") {
			return s.Sel.Name
		}
		return ""
	}
	writes := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			in := ""
			if fd, ok := d.(*ast.FuncDecl); ok {
				in = fd.Name.Name
			}
			ast.Inspect(d, func(n ast.Node) bool {
				var written []ast.Expr
				switch n := n.(type) {
				case *ast.AssignStmt:
					written = n.Lhs
				case *ast.IncDecStmt:
					written = []ast.Expr{n.X}
				case *ast.UnaryExpr:
					if n.Op == token.AND {
						written = []ast.Expr{n.X}
					}
				case *ast.RangeStmt:
					written = []ast.Expr{n.Key, n.Value}
				}
				for _, x := range written {
					word := mark(x)
					if word == "" {
						continue
					}
					at := in + " " + word
					if at != "jitRunSet regRunAt" && at != "jitRunSet edgeOn" && at != "jitRunOn edgeOn" {
						t.Errorf("%s: %s written outside jitRunSet and jitRunOn", fset.Position(x.Pos()), word)
					}
					writes[at] = true
				}
				return true
			})
		}
	}
	if len(writes) != 3 {
		t.Errorf("found the writes %v, want jitRunSet's two and jitRunOn's", slices.Sorted(maps.Keys(writes)))
	}
	// The generators, by their text: an operation that names a word loads
	// it or compares with it.
	seen := 0
	for _, dir := range []string{"internal/nativegen", "internal/baselinegen", "../jit/baseline", "../jit/mir"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no files in %s: %v", dir, err)
		}
		for _, name := range files {
			src, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			for i, line := range strings.Split(string(src), "\n") {
				code, _, _ := strings.Cut(line, "//")
				switch code = strings.TrimSpace(code); {
				case strings.Contains(code, "edgeOn"):
					t.Errorf("%s:%d: generated code uses edgeOn: %s", name, i+1, code)
				case strings.Contains(code, "regRunAt"):
					seen++
					if !strings.HasPrefix(code, "a.Load(") && !strings.HasPrefix(code, "a.CmpMem(") {
						t.Errorf("%s:%d: generated code does other than read regRunAt: %s", name, i+1, code)
					}
				}
			}
		}
	}
	if seen == 0 {
		t.Error("found no read of regRunAt in the generators")
	}
}

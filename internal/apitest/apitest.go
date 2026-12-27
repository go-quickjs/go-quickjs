// Package apitest lists what a package exports, for the tests that hold
// every exported call to a rule.
package apitest

import (
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Calls are the exported functions of the package in dir, and the
// exported methods of its exported types as Type.Method, in every build
// the running Go can make.
func Calls(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	for _, f := range parse(t, dir) {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || !fn.Name.IsExported() {
				continue
			}
			name := fn.Name.Name
			if fn.Recv != nil {
				r := fn.Recv.List[0].Type
				if s, ok := r.(*ast.StarExpr); ok {
					r = s.X
				}
				id, ok := r.(*ast.Ident)
				if !ok || !id.IsExported() {
					continue
				}
				name = id.Name + "." + name
			}
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	if len(out) == 0 {
		t.Fatalf("no exported calls in %s", dir)
	}
	return out
}

// parse is the files of the package in dir but its tests, in every build the
// running Go can make.
func parse(t *testing.T, dir string) []*ast.File {
	t.Helper()
	files, err := parseFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// parseFiles is parse. A file only a newer Go builds may be written in that
// Go's language, which this one's parser refuses: its package clause, which
// any Go parses, comes after the constraint that says so.
func parseFiles(dir string) ([]*ast.File, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []*ast.File
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		path, fset := filepath.Join(dir, e.Name()), token.NewFileSet()
		head, err := parser.ParseFile(fset, path, nil, parser.PackageClauseOnly|parser.ParseComments)
		if err != nil {
			return nil, err
		}
		if ok, err := builds(head); err != nil {
			return nil, err
		} else if !ok {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

// builds reports whether the running Go can build f for some platform and
// some tags: it cannot where f's constraint asks for a newer one's go1.N.
func builds(f *ast.File) (bool, error) {
	for _, g := range f.Comments {
		for _, c := range g.List {
			if c.Pos() < f.Package && constraint.IsGoBuild(c.Text) {
				x, err := constraint.Parse(c.Text)
				return err == nil && canBe(x, true), err
			}
		}
	}
	return true, nil
}

// canBe reports whether x can come to want: go1.N is what the running Go
// makes it, any other tag either.
func canBe(x constraint.Expr, want bool) bool {
	switch x := x.(type) {
	case *constraint.NotExpr:
		return canBe(x.X, !want)
	case *constraint.AndExpr:
		if want {
			return canBe(x.X, true) && canBe(x.Y, true)
		}
		return canBe(x.X, false) || canBe(x.Y, false)
	case *constraint.OrExpr:
		if want {
			return canBe(x.X, true) || canBe(x.Y, true)
		}
		return canBe(x.X, false) && canBe(x.Y, false)
	case *constraint.TagExpr:
		return !strings.HasPrefix(x.Tag, "go1.") || slices.Contains(build.Default.ReleaseTags, x.Tag) == want
	}
	return true
}

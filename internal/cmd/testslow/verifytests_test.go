package main

import (
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The verifier's tests are those of internal/vm and internal/jit that run in a
// build with quickjs_verify alone: in a file of that tag, or begun with an if
// that skips without a constant of its, one that is false in a file built
// without it. Only the cross-checks have the tag, and they pick their tests by
// name, so that one they do not pick runs in no job, and passes by skipping.
//
// What this does not see: a test of another package; one that skips by another
// condition than such a constant alone, through a helper, or in a subtest; one
// that runs in every build and asks for more in the verifier's
// (TestAddSubMulMarks, which has a command of its own); and a test that waits
// for another tag or for a variable.
func TestCrossChecksPickTheVerifiersTests(t *testing.T) {
	t.Parallel()
	ci, err := os.ReadFile("../../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)\n *cross_checks\(\) \{\r?\n *local bad=0 run='([^']*)'.*?"the compiler's cross-checks" [^\n]*-skip '([^']*)'`).FindSubmatch(ci)
	if m == nil {
		t.Fatal("ci.yml has no cross_checks with a run='...' and a -skip for the VM's tests")
	}
	run, skip := regexp.MustCompile(string(m[1])), regexp.MustCompile(string(m[2]))
	found := 0
	for _, root := range []string{"../../vm", "../../jit"} {
		for _, name := range verifiersTests(t, root) {
			found++
			if !run.MatchString(name) || strings.HasSuffix(root, "vm") && skip.MatchString(name) {
				t.Errorf("%s, in %s, runs with quickjs_verify alone, and the cross-checks do not pick it (-run '%s' -skip '%s'): no job runs it", name, strings.TrimPrefix(root, "../../"), m[1], m[2])
			}
		}
	}
	if found < 10 {
		t.Errorf("%d tests of the verifier's found, where there were 13: what tells them has changed", found)
	}
}

// verifiersTests is the tests under root that run with quickjs_verify alone.
func verifiersTests(t *testing.T, root string) []string {
	t.Helper()
	type file struct {
		f        *ast.File
		with, no bool // built with the tag, without it
	}
	var files []file
	off := map[string]bool{} // the constants false without the tag
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		test := strings.HasSuffix(path, "_test.go")
		if !test && !strings.Contains(string(src), "quickjs_verify") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return nil // a newer Go's file
		}
		with, no := builtWith(f, true), builtWith(f, false)
		if no && !with {
			for _, d := range f.Decls {
				g, ok := d.(*ast.GenDecl)
				if !ok || g.Tok != token.CONST {
					continue
				}
				for _, s := range g.Specs {
					v := s.(*ast.ValueSpec)
					for i, x := range v.Values {
						if id, ok := x.(*ast.Ident); ok && id.Name == "false" {
							off[v.Names[i].Name] = true
						}
					}
				}
			}
		}
		if test {
			files = append(files, file{f, with, no})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, x := range files {
		for _, d := range x.f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || fd.Body == nil || !isTest(fd.Name.Name) || fd.Name.Name == "TestMain" {
				continue
			}
			if x.with && !x.no || skipsWithout(fd.Body, off) {
				names = append(names, fd.Name.Name)
			}
		}
	}
	return names
}

// builtWith reports whether f is in the build of some system with the JIT's
// tag, with the verifier's or without.
func builtWith(f *ast.File, verify bool) bool {
	for _, c := range f.Comments {
		if c.Pos() > f.Package {
			break
		}
		for _, l := range c.List {
			if !constraint.IsGoBuild(l.Text) {
				continue
			}
			x, err := constraint.Parse(l.Text)
			if err != nil {
				return true
			}
			for _, on := range []string{"linux amd64", "windows amd64", "darwin arm64", "linux arm64"} {
				if x.Eval(func(tag string) bool {
					switch tag {
					case "quickjs_verify":
						return verify
					case "quickjs_jit", "unix":
						return true
					case "race", "asan", "quickjs_wasm", "quickjs_nativelayout":
						return false
					}
					return strings.HasPrefix(tag, "go1.") || strings.Contains(" "+on+" ", " "+tag+" ")
				}) {
					return true
				}
			}
			return false
		}
	}
	return true
}

// skipsWithout reports whether one of body's own statements is an if that
// skips the test where a constant of off is false.
func skipsWithout(body *ast.BlockStmt, off map[string]bool) bool {
	for _, s := range body.List {
		i, ok := s.(*ast.IfStmt)
		if !ok {
			continue
		}
		not, ok := i.Cond.(*ast.UnaryExpr)
		if !ok || not.Op != token.NOT {
			continue
		}
		if id, ok := not.X.(*ast.Ident); !ok || !off[id.Name] {
			continue
		}
		for _, s := range i.Body.List {
			x, ok := s.(*ast.ExprStmt)
			if !ok {
				continue
			}
			if c, ok := x.X.(*ast.CallExpr); ok {
				if f, ok := c.Fun.(*ast.SelectorExpr); ok && strings.HasPrefix(f.Sel.Name, "Skip") {
					return true
				}
			}
		}
	}
	return false
}

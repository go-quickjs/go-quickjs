// Package apitest lists what a package exports, for the tests that hold
// every exported call to a rule.
package apitest

import (
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"go/types"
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
			if fn, ok := d.(*ast.FuncDecl); ok {
				if name := callName(fn); name != "" && !slices.Contains(out, name) {
					out = append(out, name)
				}
			}
		}
	}
	if len(out) == 0 {
		t.Fatalf("no exported calls in %s", dir)
	}
	return out
}

// HostCode is where the host can hand the package in dir code of its own to
// run, in every build as in Calls, with the type that lets it. A place is a parameter of
// an exported call, as the call's name in Calls and the parameter's in
// parentheses; an exported struct's field, as Type.Field, an embedded one
// under its type's name; or an exported variable declared with a type. Its
// type is a function, an interface -- any and error among them -- or a type
// of another package that is not in plain, which names those that hold no
// code of the host's, or is made of such a type. A place of a type of the
// package's own is not listed where the host can write no code of that type
// -- a struct's fields are places of their own, and a function of an
// unexported type, as an option is, is the package's.
func HostCode(t *testing.T, dir string, plain ...string) map[string]string {
	t.Helper()
	return hostCode(parse(t, dir), plain)
}

func hostCode(files []*ast.File, plain []string) map[string]string {
	named := map[string]ast.Expr{}
	for _, f := range files {
		for _, d := range f.Decls {
			if g, ok := d.(*ast.GenDecl); ok {
				for _, s := range g.Specs {
					if s, ok := s.(*ast.TypeSpec); ok {
						named[s.Name.Name] = s.Type
					}
				}
			}
		}
	}
	// opaque reports a function type only the package can write.
	opaque := func(fn *ast.FuncType) bool {
		for _, p := range fn.Params.List {
			e := p.Type
			if s, ok := e.(*ast.StarExpr); ok {
				e = s.X
			}
			if id, ok := e.(*ast.Ident); ok && named[id.Name] != nil && !id.IsExported() {
				return true
			}
		}
		return false
	}
	var code func(e ast.Expr) bool
	code = func(e ast.Expr) bool {
		switch e := e.(type) {
		case *ast.FuncType:
			return !opaque(e)
		case *ast.InterfaceType:
			return true
		case *ast.StructType:
			return slices.ContainsFunc(e.Fields.List, func(f *ast.Field) bool { return code(f.Type) })
		case *ast.Ident:
			if u := named[e.Name]; u != nil {
				if _, ok := u.(*ast.StructType); ok {
					return false
				}
				return code(u)
			}
			return e.Name == "any" || e.Name == "error"
		case *ast.SelectorExpr:
			return !slices.Contains(plain, types.ExprString(e))
		case *ast.IndexExpr:
			return code(e.X) || code(e.Index)
		case *ast.IndexListExpr:
			return code(e.X) || slices.ContainsFunc(e.Indices, code)
		case *ast.StarExpr:
			return code(e.X)
		case *ast.ParenExpr:
			return code(e.X)
		case *ast.Ellipsis:
			return code(e.Elt)
		case *ast.ArrayType:
			return code(e.Elt)
		case *ast.MapType:
			return code(e.Key) || code(e.Value)
		case *ast.ChanType:
			return code(e.Value)
		}
		return false
	}
	out := map[string]string{}
	place := func(name string, e ast.Expr) {
		if code(e) {
			out[name] = types.ExprString(e)
		}
	}
	// fields lists the fields a host can set of the struct st, as of: an
	// embedded struct of an unexported type gives it its own.
	var fields func(of string, st *ast.StructType)
	fields = func(of string, st *ast.StructType) {
		for _, f := range st.Fields.List {
			for _, n := range f.Names {
				if n.IsExported() {
					place(of+"."+n.Name, f.Type)
				}
			}
			if f.Names != nil {
				continue
			}
			name := typeName(f.Type)
			if in, ok := named[name].(*ast.StructType); ok && !ast.IsExported(name) {
				fields(of, in)
			} else if ast.IsExported(name) {
				place(of+"."+name, f.Type)
			}
		}
	}
	for _, f := range files {
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				name := callName(d)
				if name == "" {
					continue
				}
				for _, p := range d.Type.Params.List {
					if p.Names == nil {
						place(name+"(_)", p.Type)
					}
					for _, n := range p.Names {
						place(name+"("+n.Name+")", p.Type)
					}
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					switch s := s.(type) {
					case *ast.TypeSpec:
						if st, ok := s.Type.(*ast.StructType); ok && s.Name.IsExported() {
							fields(s.Name.Name, st)
						}
					case *ast.ValueSpec:
						for _, n := range s.Names {
							if n.IsExported() && s.Type != nil {
								place(n.Name, s.Type)
							}
						}
					}
				}
			}
		}
	}
	return out
}

// typeName is the name an embedded field of the type e has.
func typeName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.StarExpr:
		return typeName(e.X)
	case *ast.IndexExpr:
		return typeName(e.X)
	case *ast.IndexListExpr:
		return typeName(e.X)
	case *ast.SelectorExpr:
		return e.Sel.Name
	case *ast.Ident:
		return e.Name
	}
	return ""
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

// Builds reports whether the running Go can build the file at path for some
// platform and some tags. One it cannot may be written in a newer Go's
// language, which this one's parser refuses.
func Builds(t *testing.T, path string) bool {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.PackageClauseOnly|parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := builds(f)
	if err != nil {
		t.Fatal(err)
	}
	return ok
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

// callName is the name of an exported function, of an exported type's
// exported method as Type.Method, or "" for any other.
func callName(fn *ast.FuncDecl) string {
	if !fn.Name.IsExported() {
		return ""
	}
	if fn.Recv == nil {
		return fn.Name.Name
	}
	r := fn.Recv.List[0].Type
	if s, ok := r.(*ast.StarExpr); ok {
		r = s.X
	}
	id, ok := r.(*ast.Ident)
	if !ok || !id.IsExported() {
		return ""
	}
	return id.Name + "." + fn.Name.Name
}

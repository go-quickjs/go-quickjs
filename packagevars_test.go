package quickjs

import (
	"errors"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// symbolsAllowed are the package variables from which a symbol is reached,
// each with why no two runtimes share it.
var symbolsAllowed = map[string]string{
	"cmd/qjs.debugServer": "the debugger's targets, each a runtime with the frames it is paused in: the symbols are that runtime's",
}

// TestNoSymbolInAPackageVariable fails where a package variable of the
// module's code holds a symbol, in a struct, a pointer, a slice, an array, a
// map or a channel included. A symbol remembers the atom the first runtime
// to use it as a key gave it, and each runtime has a table of atoms of its
// own: one shared by the process is written by whichever runtimes use it
// first, and, two of them at once, can keep one's atom as the other's, which
// there names another property, a script's perhaps. A key every runtime has
// is a static atom (internal/vm's atom.go), the same number in each and
// never written; what is a runtime's own belongs on its Runtime. With no
// such variable, none is written after an init.
//
// Nor may a package variable be given what NewSymbol makes, whatever the
// variable's type: as a Value or an any it would be the same symbol.
// symbolsAllowed's may.
func TestNoSymbolInAPackageVariable(t *testing.T) {
	t.Parallel()
	const module = "github.com/go-quickjs/go-quickjs"
	found, allowed := map[string]bool{}, map[string]bool{}
	for _, tags := range [][]string{nil, {"quickjs_jit", "quickjs_wasm"}} {
		ctx := build.Default
		ctx.BuildTags = tags
		l := &moduleTypes{module: module, ctx: &ctx, fset: token.NewFileSet(), pkgs: map[string]*types.Package{}, files: map[string][]*ast.File{}}
		err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return err
			}
			name := d.Name()
			if path != "." && (strings.HasPrefix(name, ".") || name == "testdata" || strings.HasPrefix(name, "zz") ||
				filepath.ToSlash(path) == "internal/cmd") {
				return filepath.SkipDir
			}
			p := module
			if path != "." {
				p += "/" + filepath.ToSlash(path)
			}
			pkg, err := l.Import(p)
			if err != nil {
				return nil // no Go file for this build
			}
			for _, name := range pkg.Scope().Names() {
				if v, ok := pkg.Scope().Lookup(name).(*types.Var); ok {
					if what := holdsSymbol(v.Type(), module+"/internal/vm", map[types.Type]bool{}); what != "" {
						if key := filepath.ToSlash(path) + "." + name; symbolsAllowed[key] != "" {
							allowed[key] = true
							continue
						}
						found[l.fset.Position(v.Pos()).String()+": "+name+" holds "+what] = true
					}
				}
			}
			for _, f := range l.files[p] {
				symbolsAssigned(f, pkg, func(n ast.Node, name string) {
					found[l.fset.Position(n.Pos()).String()+": "+name+" is given a symbol"] = true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		vmPkg := l.pkgs[module+"/internal/vm"]
		hasNewSym := vmPkg != nil && vmPkg.Scope().Lookup("NewSymbol") != nil
		if !hasNewSym && vmPkg != nil {
			if rt, ok := vmPkg.Scope().Lookup("Runtime").(*types.TypeName); ok {
				ms := types.NewMethodSet(types.NewPointer(rt.Type()))
				hasNewSym = ms.Lookup(vmPkg, "NewSymbol") != nil || ms.Lookup(vmPkg, "newSymbol") != nil
			}
		}
		if vmPkg == nil || vmPkg.Scope().Lookup("Symbol") == nil || !hasNewSym {
			t.Fatal("internal/vm's Symbol and NewSymbol were not found: the test looks for nothing")
		}
	}
	for key := range symbolsAllowed {
		// The symbols are reached through what compiled code keeps, which a
		// machine without the JIT has none of.
		if !allowed[key] && (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64") {
			t.Errorf("symbolsAllowed lists %s, from which no symbol is reached: take it off", key)
		}
	}
	var all []string
	for s := range found {
		all = append(all, s)
	}
	sort.Strings(all)
	for _, s := range all {
		t.Errorf("%s: use a static atom (internal/vm/atom.go), or keep it on the Runtime", s)
	}
}

// moduleTypes type-checks the module's packages for one set of build tags,
// their functions' bodies left out, and no other package: what one takes
// from outside the module has no type, which is no error here.
type moduleTypes struct {
	module string
	ctx    *build.Context
	fset   *token.FileSet
	pkgs   map[string]*types.Package
	files  map[string][]*ast.File
}

// Import is types.Importer's.
func (l *moduleTypes) Import(path string) (*types.Package, error) {
	if p := l.pkgs[path]; p != nil {
		return p, nil
	}
	if path == "unsafe" {
		return types.Unsafe, nil
	}
	if path != l.module && !strings.HasPrefix(path, l.module+"/") {
		return nil, errors.New("not the module's")
	}
	dir := "." + strings.TrimPrefix(path, l.module)
	bp, err := l.ctx.ImportDir(dir, 0)
	if err != nil {
		return nil, err
	}
	for _, name := range bp.GoFiles {
		f, err := parser.ParseFile(l.fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			return nil, err
		}
		l.files[path] = append(l.files[path], f)
	}
	conf := types.Config{Importer: l, IgnoreFuncBodies: true, Error: func(error) {}}
	pkg, _ := conf.Check(path, l.fset, l.files[path], nil)
	l.pkgs[path] = pkg
	return pkg, nil
}

// holdsSymbol is the fields through which a variable of type t holds a
// Symbol of the package vm, and Symbol, or "" where it holds none. It stops
// at a Runtime, a Realm or the closure a site of the JIT's learning holds a
// callee's code by, whose symbols are the runtime's own.
func holdsSymbol(t types.Type, vm string, seen map[types.Type]bool) string {
	t = types.Unalias(t)
	if seen[t] {
		return ""
	}
	seen[t] = true
	if n, ok := t.(*types.Named); ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == vm {
		switch n.Obj().Name() {
		case "Symbol":
			return "Symbol"
		case "Runtime", "Realm", "jitTemplate":
			return ""
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		return holdsSymbol(u.Elem(), vm, seen)
	case *types.Slice:
		return holdsSymbol(u.Elem(), vm, seen)
	case *types.Array:
		return holdsSymbol(u.Elem(), vm, seen)
	case *types.Chan:
		return holdsSymbol(u.Elem(), vm, seen)
	case *types.Map:
		if s := holdsSymbol(u.Key(), vm, seen); s != "" {
			return s
		}
		return holdsSymbol(u.Elem(), vm, seen)
	case *types.Struct:
		for i := range u.NumFields() {
			if s := holdsSymbol(u.Field(i).Type(), vm, seen); s != "" {
				return u.Field(i).Name() + ", " + s
			}
		}
	}
	return ""
}

// symbolsAssigned reports each package variable of pkg that f declares with,
// or assigns, a value NewSymbol is called in.
func symbolsAssigned(f *ast.File, pkg *types.Package, report func(ast.Node, string)) {
	makes := func(e ast.Expr) bool {
		found := false
		ast.Inspect(e, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.CallExpr:
				switch fn := n.Fun.(type) {
				case *ast.Ident:
					found = found || fn.Name == "NewSymbol" || fn.Name == "newSymbol"
				case *ast.SelectorExpr:
					found = found || fn.Sel.Name == "NewSymbol" || fn.Sel.Name == "newSymbol"
				}
			}
			return !found
		})
		return found
	}
	for _, d := range f.Decls {
		if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.VAR {
			for _, s := range g.Specs {
				for _, e := range s.(*ast.ValueSpec).Values {
					if makes(e) {
						report(s, s.(*ast.ValueSpec).Names[0].Name)
					}
				}
			}
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		s, ok := n.(*ast.AssignStmt)
		if !ok || s.Tok == token.DEFINE {
			return true
		}
		for _, l := range s.Lhs {
			// A name the file declares in a function resolves to that; a
			// package's is unresolved or declared at the file's top.
			id, ok := l.(*ast.Ident)
			if !ok || id.Obj != nil && !(id.Obj.Kind == ast.Var && f.Scope.Lookup(id.Name) == id.Obj) {
				continue
			}
			if v, ok := pkg.Scope().Lookup(id.Name).(*types.Var); ok && v != nil {
				for _, e := range s.Rhs {
					if makes(e) {
						report(s, id.Name)
					}
				}
			}
		}
		return true
	})
}

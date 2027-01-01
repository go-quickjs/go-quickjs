package vm

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// contextWordFields are abi.Context's arrays of words neither collector
// visits as they lie (abi.GoArg's Ref is a uintptr, the registers raw
// words), which may name objects freed since they were written.
var contextWordFields = []string{".GoArgs", ".Args", ".RootArgs", ".Regs", ".XRegs", ".Record"}

// contextWordViews are the functions that may view those words as values,
// to be read only (jitGoArgsView, jitArgsView, jitRootArgsView).
var contextWordViews = map[string]bool{"jitGoArgsView": true, "jitArgsView": true, "jitRootArgsView": true}

// contextWordStores lists, in the Go source src, each conversion of
// abi.Context's unscanned words (contextWordFields) to a type that holds
// pointers -- a Value, a *Object -- that is not a read of one of them: a
// store through such a pointer, a slice over them, or any such conversion
// outside the views that read them as values (contextWordViews). A store
// of a type that holds pointers of Go's there runs Go's write barrier over
// the old words as pointers, and shading one that names freed memory
// corrupts Go's heap. A Value is a word with no pointer of Go's, whose
// store runs no barrier; read through anything but a view, a stale one
// names an object a collection has freed.
func contextWordStores(t *testing.T, fset *token.FileSet, file *ast.File, src []byte) []string {
	t.Helper()
	var bad []string
	text := func(n ast.Node) string {
		return string(src[fset.Position(n.Pos()).Offset:fset.Position(n.End()).Offset])
	}
	names := func(e ast.Expr) bool {
		s := text(e)
		for _, f := range contextWordFields {
			if strings.Contains(s, f) {
				return true
			}
		}
		return false
	}
	// conv is the type call converts to, where it is a conversion to a
	// pointer type of one argument: (*T)(x).
	conv := func(call *ast.CallExpr) ast.Expr {
		p, ok := call.Fun.(*ast.ParenExpr)
		if !ok || len(call.Args) != 1 {
			return nil
		}
		star, ok := p.X.(*ast.StarExpr)
		if !ok {
			return nil
		}
		return star.X
	}
	// wordsOnly reports whether t holds no pointer the collector would
	// scan: abi.GoArg, a fixed-size integer, or an array of them.
	var wordsOnly func(t ast.Expr) bool
	wordsOnly = func(t ast.Expr) bool {
		switch x := t.(type) {
		case *ast.Ident:
			switch x.Name {
			case "uint64", "uintptr", "uint32", "uint16", "uint8", "byte", "int64", "int32", "int16", "int8", "float64", "float32", "GoArg":
				return true
			}
		case *ast.SelectorExpr:
			return x.Sel.Name == "GoArg"
		case *ast.ArrayType:
			return x.Len != nil && wordsOnly(x.Elt)
		}
		return false
	}
	for _, d := range file.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		var stack []ast.Node
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			to := conv(call)
			if to == nil || wordsOnly(to) || !names(call.Args[0]) {
				return true
			}
			pos := fset.Position(call.Pos()).String()
			if contextWordViews[fd.Name.Name] {
				return true
			}
			// A read: *(*T)(...) as a value, never the target of an
			// assignment or an increment.
			if len(stack) >= 2 {
				if st, ok := stack[len(stack)-2].(*ast.StarExpr); ok && st.X == call {
					written := false
					if len(stack) >= 3 {
						switch a := stack[len(stack)-3].(type) {
						case *ast.AssignStmt:
							for _, l := range a.Lhs {
								if l == st {
									written = true
								}
							}
						case *ast.IncDecStmt:
							written = a.X == st
						}
					}
					if !written {
						return true
					}
				}
			}
			bad = append(bad, pos+": "+text(call))
			return true
		})
	}
	return bad
}

// TestNoValueStoresIntoContextWords holds the package to reading abi.Context's
// unscanned words as values only (contextWordStores), every view of them
// going through jitGoArgsView or jitArgsView. A view's arguments copied as
// []Value over a context's Args had run the barrier over stale words naming
// freed objects, a heap corruption under collector pressure.
func TestNoValueStoresIntoContextWords(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range contextWordStores(t, fset, f, src) {
			t.Errorf("a pointer-holding type over a context's unscanned words: %s", b)
		}
	}
	// The check itself finds what it is for.
	const bad = `package vm
func a(v, c *ctx, args []Value) { copy(unsafe.Slice((*Value)(unsafe.Pointer(&v.Args[0])), 3), args) }
func b(c *ctx) { *(*Value)(unsafe.Pointer(&c.GoArgs[0])) = Undefined }
func c(c *ctx, o *Object) { *(**Object)(unsafe.Pointer(&c.GoArgs[1].Ref)) = o }
func ok(c *ctx, args []Value) Value {
	copy(c.Args[:], unsafe.Slice((*abi.GoArg)(unsafe.Pointer(unsafe.SliceData(args))), len(args)))
	*(*uint64)(unsafe.Pointer(&c.GoArgs[1].Ref)) = 0
	_ = *(**Object)(unsafe.Pointer(&c.GoArgs[1].Ref))
	return *(*Value)(unsafe.Pointer(&c.GoArgs[0]))
}`
	f, err := parser.ParseFile(fset, "bad.go", bad, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := contextWordStores(t, fset, f, []byte(bad)); len(got) != 3 {
		t.Fatalf("the check found %d of the three stores: %q", len(got), got)
	}
}

package vm

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// levelWords are the words of a native level's frame its context holds,
// which Go reads and writes through jitLevel alone: the frame's first
// local and first operand, its window, its index, how it is live and the
// code that runs in it.
var levelWords = map[string]bool{"Locals": true, "Stack": true, "Base": true, "Level": true, "Live": true, "Code": true}

// levelViewFile is the one file that reads and writes them.
const levelViewFile = "jit_levelview.go"

// What an expression is, as far as the walk can tell from the source: a
// context (an abi.Context or a pointer to one), a slice, an array or a map
// of them, or neither.
const (
	ctxNone = iota
	ctxOne
	ctxMany
)

// ctxTypeKind is what a value of type t is.
func ctxTypeKind(t ast.Expr) int {
	switch t := t.(type) {
	case *ast.ParenExpr:
		return ctxTypeKind(t.X)
	case *ast.StarExpr:
		return ctxTypeKind(t.X)
	case *ast.SelectorExpr:
		if x, ok := t.X.(*ast.Ident); ok && x.Name == "abi" && t.Sel.Name == "Context" {
			return ctxOne
		}
	case *ast.ArrayType:
		if ctxTypeKind(t.Elt) != ctxNone {
			return ctxMany
		}
	case *ast.MapType:
		if ctxTypeKind(t.Value) != ctxNone {
			return ctxMany
		}
	}
	return ctxNone
}

// levelWordFindings is every read or write of a level word of a context
// in files but levelViewFile: a selector of one of levelWords on an
// expression the walk finds is a context, or a key of one in an
// abi.Context literal. The walk knows a context by its declared type --
// a parameter, a variable, a result, a struct's field, a function's
// result -- and by what it is assigned or ranges over, as far as the
// source says without the types: a field or a function is known by its
// name, whatever has it.
func levelWordFindings(fset *token.FileSet, files []*ast.File) []string {
	fields := map[string]int{}
	results := map[string][]int{}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.StructType:
				for _, fl := range n.Fields.List {
					if k := ctxTypeKind(fl.Type); k != ctxNone {
						for _, id := range fl.Names {
							fields[id.Name] = k
						}
					}
				}
			case *ast.FuncDecl:
				if n.Type.Results == nil {
					break
				}
				var ks []int
				any := false
				for _, fl := range n.Type.Results.List {
					k := ctxTypeKind(fl.Type)
					any = any || k != ctxNone
					for i := 0; i < max(1, len(fl.Names)); i++ {
						ks = append(ks, k)
					}
				}
				if any {
					results[n.Name.Name] = ks
				}
			}
			return true
		})
	}
	var findings []string
	seen := map[string]bool{}
	report := func(p token.Pos, what string) {
		s := fmt.Sprintf("%s: %s", fset.Position(p), what)
		if !seen[s] {
			seen[s] = true
			findings = append(findings, s)
		}
	}
	for _, f := range files {
		if filepath.Base(fset.Position(f.Package).Filename) == levelViewFile {
			continue
		}
		env := map[*ast.Object]int{}
		var kind func(e ast.Expr) int
		kind = func(e ast.Expr) int {
			switch e := e.(type) {
			case *ast.Ident:
				if e.Obj != nil {
					return env[e.Obj]
				}
			case *ast.ParenExpr:
				return kind(e.X)
			case *ast.StarExpr:
				return kind(e.X)
			case *ast.UnaryExpr:
				if e.Op == token.AND {
					return kind(e.X)
				}
			case *ast.SelectorExpr:
				return fields[e.Sel.Name]
			case *ast.IndexExpr:
				if kind(e.X) == ctxMany {
					return ctxOne
				}
			case *ast.SliceExpr:
				return kind(e.X)
			case *ast.CompositeLit:
				return ctxTypeKind(e.Type)
			case *ast.TypeAssertExpr:
				return ctxTypeKind(e.Type)
			case *ast.CallExpr:
				if k := ctxTypeKind(e.Fun); k != ctxNone {
					return k
				}
				if id, ok := e.Fun.(*ast.Ident); ok && id.Obj == nil && len(e.Args) > 0 {
					switch id.Name {
					case "make", "new":
						return ctxTypeKind(e.Args[0])
					case "append":
						return kind(e.Args[0])
					}
				}
				if ks := results[callName(e.Fun)]; len(ks) > 0 {
					return ks[0]
				}
			}
			return ctxNone
		}
		declare := func(fl *ast.FieldList) {
			if fl == nil {
				return
			}
			for _, x := range fl.List {
				if k := ctxTypeKind(x.Type); k != ctxNone {
					for _, id := range x.Names {
						if id.Obj != nil {
							env[id.Obj] = k
						}
					}
				}
			}
		}
		bind := func(lhs ast.Expr, k int) {
			if id, ok := lhs.(*ast.Ident); ok && id.Obj != nil && k != ctxNone {
				env[id.Obj] = k
			}
		}
		// Twice, so that a variable assigned after a use in a loop before
		// it is known at that use.
		for pass := 0; pass < 2; pass++ {
			ast.Inspect(f, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.FuncDecl:
					declare(n.Recv)
					declare(n.Type.Params)
					declare(n.Type.Results)
				case *ast.FuncLit:
					declare(n.Type.Params)
					declare(n.Type.Results)
				case *ast.ValueSpec:
					for i, id := range n.Names {
						k := ctxNone
						if n.Type != nil {
							k = ctxTypeKind(n.Type)
						} else if len(n.Values) == len(n.Names) {
							k = kind(n.Values[i])
						}
						bind(id, k)
					}
				case *ast.AssignStmt:
					if len(n.Lhs) == len(n.Rhs) {
						for i, l := range n.Lhs {
							bind(l, kind(n.Rhs[i]))
						}
					} else if call, ok := n.Rhs[0].(*ast.CallExpr); ok && len(n.Rhs) == 1 {
						ks := results[callName(call.Fun)]
						for i, l := range n.Lhs {
							if i < len(ks) {
								bind(l, ks[i])
							}
						}
					}
				case *ast.RangeStmt:
					if n.Value != nil && kind(n.X) == ctxMany {
						bind(n.Value, ctxOne)
					}
				case *ast.CallExpr:
					// A field's offset is no read of it.
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Offsetof" {
						return false
					}
				case *ast.SelectorExpr:
					if pass == 1 && levelWords[n.Sel.Name] && kind(n.X) == ctxOne {
						report(n.Sel.Pos(), "a context's "+n.Sel.Name)
					}
				case *ast.CompositeLit:
					if pass == 1 && ctxTypeKind(n.Type) == ctxOne {
						for _, el := range n.Elts {
							if kv, ok := el.(*ast.KeyValueExpr); ok {
								if id, ok := kv.Key.(*ast.Ident); ok && levelWords[id.Name] {
									report(id.Pos(), "a context's "+id.Name)
								}
							}
						}
					}
				}
				return true
			})
		}
	}
	sort.Strings(findings)
	return findings
}

// callName is the name of the function or method fun calls, or "".
func callName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	case *ast.IndexExpr:
		return callName(f.X)
	case *ast.ParenExpr:
		return callName(f.X)
	}
	return ""
}

// vmSources is the package's sources in every build, its tests' left out,
// each read with its line ends as they are.
func vmSources(t *testing.T) (*token.FileSet, []*ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		src, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, p, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatal("no source files")
	}
	return fset, files
}

// TestLevelWordsThroughLevelView holds Go's reads and writes of a level's
// frame words to jitLevel (jit_levelview.go): no other file of the package
// reads or writes them in a context, so that what holds them can change
// in that one file.
func TestLevelWordsThroughLevelView(t *testing.T) {
	t.Parallel()
	fset, files := vmSources(t)
	for _, f := range levelWordFindings(fset, files) {
		t.Error(f)
	}
}

// levelViewProbe reads and writes a level's words every way the walk must
// find, and reads like-named fields of what is not a context, which it
// must let be.
const levelViewProbe = `package vm

type probeState struct {
	ctxs []*abi.Context
	one  *abi.Context
}

type notCtx struct{ Live, Code uint64 }

func probeCtx(s *probeState) *abi.Context { return s.one }

func (r *Runtime) probe(s *probeState, ctx *abi.Context, n notCtx, p unsafe.Pointer) uint64 {
	a := ctx.Live
	s.ctxs[1].Base = 3
	for _, c := range s.ctxs {
		c.Code = 0
	}
	cc := probeCtx(s)
	_ = cc.Locals
	_ = (*abi.Context)(p).Stack
	var v abi.Context
	v.Level++
	chunk := make([]abi.Context, 2)
	chunk[0].Base = 1
	_ = abi.Context{Live: 1}
	f := func(c *abi.Context) bool { return c.Live != 0 }
	_ = f
	_ = unsafe.Offsetof(ctx.Code)
	return a + n.Live + n.Code
}
`

// TestLevelWordsThroughLevelViewFinds holds the walk to what it must find
// in levelViewProbe, and to the same with the probe's lines ended by CRLF,
// as a checkout made on Windows has them.
func TestLevelWordsThroughLevelViewFinds(t *testing.T) {
	t.Parallel()
	want := []string{
		// Sorted as text.
		"probe.go:13:11: a context's Live",
		"probe.go:14:12: a context's Base",
		"probe.go:16:5: a context's Code",
		"probe.go:19:9: a context's Locals",
		"probe.go:20:24: a context's Stack",
		"probe.go:22:4: a context's Level",
		"probe.go:24:11: a context's Base",
		"probe.go:25:18: a context's Live",
		"probe.go:26:44: a context's Live",
	}
	for _, crlf := range []bool{false, true} {
		src := levelViewProbe
		if crlf {
			src = strings.ReplaceAll(src, "\n", "\r\n")
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "probe.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		// The view's own file reads them, which the walk lets be.
		view, err := parser.ParseFile(fset, levelViewFile, "package vm\nfunc (l jitLevel) Live() uint64 { return l.c.Live }\ntype jitLevel struct{ c *abi.Context }\n", 0)
		if err != nil {
			t.Fatal(err)
		}
		got := levelWordFindings(fset, []*ast.File{f, view})
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("crlf %v: found\n%s\nwant\n%s", crlf, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

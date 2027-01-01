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

// mayWrap are the functions of this package, of the WebAssembly bridge and of its engine
// that make or are an error with another in it, and why that is never an exception.
var mayWrap = map[string]string{
	"noHeapError.Unwrap": "the error the system refused memory with",
	"AllocError.Unwrap":  "ErrMemoryLimit, or what the system refused memory with",
	"compileFunction":    "the engine's own error of a function too large, and its number",
}

// TestNothingWrapsAnException: a collection finds an exception an error field holds by the
// error's type alone (visitThrown), so none may lie within another error here. What the
// host wraps one in is taken apart where it comes in (throwGoError, loaderError). The bridge
// tells one by its type alone too (thrownValue, visitHost), of what the WebAssembly engine
// hands it. Package wasm, the engine's face for a Go host, wraps the error of a module's
// start function (InstantiateModule); the bridge does not go through that package.
func TestNothingWrapsAnException(t *testing.T) {
	t.Parallel()
	found := map[string]bool{}
	for _, dir := range []string{".", "../../wasm/wasmjs", "../../wasm/internal/engine"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) < 5 {
			t.Fatalf("%s: %d files, %v", dir, len(files), err)
		}
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			text, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			if s := string(text); !strings.Contains(s, "%w") && !strings.Contains(s, "Unwrap()") && !strings.Contains(s, "errors.Join") {
				continue
			}
			file, err := parser.ParseFile(token.NewFileSet(), name, text, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range file.Decls {
				of := name
				fn, _ := d.(*ast.FuncDecl)
				if fn != nil {
					of = fn.Name.Name
					if fn.Recv != nil {
						typ := fn.Recv.List[0].Type
						if p, ok := typ.(*ast.StarExpr); ok {
							typ = p.X
						}
						if id, ok := typ.(*ast.Ident); ok {
							of = id.Name + "." + of
						}
					}
				}
				wraps := fn != nil && fn.Recv != nil && fn.Name.Name == "Unwrap"
				ast.Inspect(d, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.BasicLit:
						wraps = wraps || n.Kind == token.STRING && strings.Contains(n.Value, "%w")
					case *ast.SelectorExpr:
						x, ok := n.X.(*ast.Ident)
						wraps = wraps || ok && x.Name == "errors" && n.Sel.Name == "Join"
					}
					return true
				})
				if wraps {
					found[of] = true
					if mayWrap[of] == "" {
						t.Errorf("%s: %s makes an error with another in it: a collection does not find an exception there", name, of)
					}
				}
			}
		}
	}
	for of := range mayWrap {
		if !found[of] {
			t.Errorf("%s is listed, and wraps nothing", of)
		}
	}
}

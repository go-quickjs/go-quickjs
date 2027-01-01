package quickjs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/apitest"
)

// manyReturns are the functions whose returns look for their defers as they
// run (TestDefersAreLaidOutAtReturns), each with why that costs nothing that
// matters: a call of it does far more than the hundred instructions of it.
var manyReturns = map[string]string{
	"Runtime.evalModule":                    "a module's evaluation",
	"Value.Await":                           "runs the runtime's jobs",
	"Runtime.newDateTimeFormat":             "makes a formatter",
	"Runtime.numberOptionsFrom":             "reads a formatter's options",
	"Runtime.proxyDefineProperty":           "calls a trap",
	"Runtime.proxyGetOwnPropertyDescriptor": "calls a trap",
	"Runtime.proxyOwnKeys":                  "calls a trap",
	"Runtime.regExpReplaceIn":               "a replace that a script can see",
	"serializer.value":                      "copies an object",
	"replaceClass":                          "a replace in a long text",
	"Runtime.jitLoopFinishAt":               "ends a loop's run",
	"Runtime.jitRegCompile":                 "a compile",
	"Runtime.jitRegInstall":                 "a compile",
	"jitRegExpRefill":                       "makes a pool of results",
}

// TestDefersAreLaidOutAtReturns holds the functions of the package and of
// internal/vm to a count of returns at which Go lays a defer's call out at
// each of them: at most fifteen, times its defers, and no defer in a loop.
// Past it each return, whether a defer ran or not, looks for those there are,
// which cost each argument of a host's function 94 instructions.
func TestDefersAreLaidOutAtReturns(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for _, dir := range []string{".", "internal/vm"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatal(dir, err)
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") || !apitest.Builds(t, file) {
				continue
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				name := fn.Name.Name
				if fn.Recv != nil {
					typ := fn.Recv.List[0].Type
					if p, ok := typ.(*ast.StarExpr); ok {
						typ = p.X
					}
					if x, ok := typ.(*ast.IndexExpr); ok {
						typ = x.X
					}
					name = typ.(*ast.Ident).Name + "." + name
				}
				// The function's own body, then each function in it.
				bodies := []ast.Node{fn.Body}
				for len(bodies) > 0 {
					body := bodies[0]
					bodies = bodies[1:]
					returns, defers, looped := 0, 0, false
					var walk func(n ast.Node, loop bool)
					walk = func(n ast.Node, loop bool) {
						ast.Inspect(n, func(m ast.Node) bool {
							if m == n {
								return true
							}
							switch m := m.(type) {
							case *ast.FuncLit:
								bodies = append(bodies, m.Body)
								return false
							case *ast.ReturnStmt:
								returns++
							case *ast.DeferStmt:
								defers++
								looped = looped || loop
							case *ast.ForStmt, *ast.RangeStmt:
								walk(m, true)
								return false
							}
							return true
						})
					}
					walk(body, false)
					if returns*defers <= 15 && defers <= 8 && !looped {
						continue
					}
					seen[name] = true
					if manyReturns[name] == "" {
						t.Errorf("%s: %s has %d returns and %d defers (in a loop: %v), so that each return looks for them: put what defers in a function of its own",
							fset.Position(body.Pos()), name, returns, defers, looped)
					}
				}
			}
		}
	}
	var stale []string
	for name := range manyReturns {
		if !seen[name] {
			stale = append(stale, name)
		}
	}
	slices.Sort(stale)
	if len(stale) > 0 {
		t.Errorf("no longer so: %v", stale)
	}
}

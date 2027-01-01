package vm

import (
	"bufio"
	"bytes"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// vmHeapRefTypeNames lists package vm types that hold or represent GC-managed
// engine-heap references (values, objects, strings, symbols, BigInts, records,
// and payloads). Escaping Go func values must never capture any of these
// directly or transitively (docs/engine-heap-design.md, "Func values").
var vmHeapRefTypeNames = map[string]bool{
	"Value":               true,
	"Object":              true,
	"String":              true,
	"Symbol":              true,
	"BigInt":              true,
	"closure":             true,
	"upvalue":             true,
	"Realm":               true,
	"Module":              true,
	"shape":               true,
	"accessor":            true,
	"thisBinding":         true,
	"generator":           true,
	"funcData":            true,
	"funcExtra":           true,
	"funcRare":            true,
	"promiseData":         true,
	"promiseCapability":   true,
	"resolvingPair":       true,
	"proxyData":           true,
	"disposableStackData": true,
	"disposeCapability":   true,
	"iterState":           true,
	"numberOptions":       true,
	"dateTimeFormat":      true,
	"collatorOptions":     true,
	"arrayBufferData":     true,
	"typedArrayData":      true,
	"dataViewData":        true,
	"weakRefData":         true,
	"finalizationData":    true,
	"jsMap":               true,
	"jsWeakMap":           true,
	"jsWeakSet":           true,
	"combinatorState":     true,
	"combinatorElem":      true,
	"lazyGlobalEntry":     true,
	"shadowRealmData":     true,
}

// knownRemainingClosureFiles is empty: EVERY escaping func literal across all
// 288 files of internal/vm captures zero VM heap-reference types.
var knownRemainingClosureFiles = map[string]int{}

type funcLitPos struct {
	file string
	line int
	col  int
}

// TestNoReferenceInFuncValues verifies the closure rule
// (docs/engine-heap-design.md, "Func values"): it runs the Go compiler's
// escape analysis with inlining disabled (-gcflags='-m -l') on internal/vm,
// type-checks the package with go/types, and fails if any escaping func
// literal in auditedClosureFreeFiles captures a local variable whose type
// directly or transitively contains a VM heap-reference type.
func TestNoReferenceInFuncValues(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go build -gcflags='-m -l' and go/types over internal/vm")
	}
	t.Parallel()

	gotool := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(gotool); err != nil {
		if gotool, err = exec.LookPath("go"); err != nil {
			t.Skip("no go command")
		}
	}

	// 1. Collect escape-analysis decisions with inlining disabled (-l) so
	// every func literal is reported at its own source position.
	escCmd := exec.Command(gotool, "build", "-gcflags=-m -l", ".")
	escOut, err := escCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build -gcflags='-m -l' .: %v\n%s", err, escOut)
	}

	escRe := regexp.MustCompile(`^([^:\s]+):(\d+):(\d+): func literal (escapes to heap|does not escape)$`)
	escaping := make(map[funcLitPos]bool)
	sc := bufio.NewScanner(bytes.NewReader(escOut))
	for sc.Scan() {
		m := escRe.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		line, _ := strconv.Atoi(m[2])
		col, _ := strconv.Atoi(m[3])
		pos := funcLitPos{file: filepath.Base(m[1]), line: line, col: col}
		if m[4] == "escapes to heap" {
			escaping[pos] = true
		}
	}

	// 2. Gather compiled export archives for all dependencies so stdlib
	// go/importer.ForCompiler can type-check internal/vm with zero extra deps.
	listCmd := exec.Command(gotool, "list", "-export", "-deps", "-f", "{{.ImportPath}}={{.Export}}", ".")
	listOut, err := listCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -export -deps .: %v\n%s", err, listOut)
	}
	exportMap := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(string(listOut)), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && v != "" {
			exportMap[k] = v
		}
	}

	// 3. Parse and type-check internal/vm's active build files.
	bpkg, err := build.Default.ImportDir(".", 0)
	if err != nil {
		t.Fatalf("build.ImportDir: %v", err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range bpkg.GoFiles {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", name, err)
		}
		files = append(files, f)
	}

	info := &types.Info{
		Types: make(map[ast.Expr]types.TypeAndValue),
		Defs:  make(map[*ast.Ident]types.Object),
		Uses:  make(map[*ast.Ident]types.Object),
	}
	imp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		if archive, ok := exportMap[path]; ok {
			return os.Open(archive)
		}
		return nil, os.ErrNotExist
	})
	cfg := types.Config{Importer: imp}
	pkg, err := cfg.Check("github.com/go-quickjs/go-quickjs/internal/vm", fset, files, info)
	if err != nil {
		t.Fatalf("types.Config.Check: %v", err)
	}

	typeContainsVMRef := func(root types.Type) (string, bool) {
		seen := make(map[types.Type]bool)
		var walk func(typ types.Type) (string, bool)
		walk = func(typ types.Type) (string, bool) {
			if typ == nil || seen[typ] {
				return "", false
			}
			seen[typ] = true
			if named, ok := typ.(*types.Named); ok {
				obj := named.Obj()
				if obj != nil && obj.Pkg() == pkg {
					if vmHeapRefTypeNames[obj.Name()] {
						return obj.Name(), true
					}
					// Runtime itself is allowed (passed explicitly or on goroutine);
					// do not recurse through *Runtime's own fields.
					if obj.Name() == "Runtime" || obj.Name() == "Atom" || obj.Name() == "SharedMemory" || obj.Name() == "waiter" {
						return "", false
					}
				}
				return walk(named.Underlying())
			}
			switch u := typ.(type) {
			case *types.Pointer:
				return walk(u.Elem())
			case *types.Slice:
				return walk(u.Elem())
			case *types.Array:
				return walk(u.Elem())
			case *types.Map:
				if name, ok := walk(u.Key()); ok {
					return name, true
				}
				return walk(u.Elem())
			case *types.Struct:
				for i := 0; i < u.NumFields(); i++ {
					if name, ok := walk(u.Field(i).Type()); ok {
						return name, true
					}
				}
			}
			return "", false
		}
		return walk(root)
	}

	// 4. Inspect EVERY escaping FuncLit across ALL active files of internal/vm.
	checkedLits := 0
	byFile := make(map[string][]string)
	for _, f := range files {
		base := filepath.Base(fset.Position(f.Pos()).Filename)
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.FuncLit)
			if !ok {
				return true
			}
			p := fset.Position(lit.Pos())
			key := funcLitPos{file: base, line: p.Line, col: p.Column}
			if !escaping[key] {
				return true
			}
			checkedLits++
			reported := make(map[string]bool)
			var badVars []string
			ast.Inspect(lit.Body, func(inner ast.Node) bool {
				id, ok := inner.(*ast.Ident)
				if !ok {
					return true
				}
				obj, ok := info.Uses[id].(*types.Var)
				if !ok || obj.IsField() || obj.Parent() == pkg.Scope() {
					return true
				}
				// Free variable captured from enclosing scope: declared outside lit.
				if obj.Pos() >= lit.Pos() && obj.Pos() <= lit.End() {
					return true
				}
				if refName, bad := typeContainsVMRef(obj.Type()); bad {
					msg := obj.Name() + ":" + refName
					if !reported[msg] {
						reported[msg] = true
						badVars = append(badVars, obj.Name()+"("+refName+")")
					}
				}
				return true
			})
			if len(badVars) > 0 {
				byFile[base] = append(byFile[base],
					base+":"+strconv.Itoa(p.Line)+":"+strconv.Itoa(p.Column)+" captures "+strings.Join(badVars, ", "))
			}
			return true
		})
	}
	if checkedLits == 0 {
		t.Fatal("expected to audit >0 escaping func literals in internal/vm")
	}
	for file, hits := range byFile {
		allowed, ok := knownRemainingClosureFiles[file]
		if !ok || len(hits) > allowed {
			for _, h := range hits {
				t.Errorf("unexpected escaping closure with VM ref (allowed=%d, got=%d): %s", allowed, len(hits), h)
			}
		}
	}
	for file, allowed := range knownRemainingClosureFiles {
		if got := len(byFile[file]); got < allowed {
			t.Errorf("%s improved to %d escaping closures (allowlist says %d): tighten knownRemainingClosureFiles", file, got, allowed)
		}
	}
	t.Logf("audited %d escaping func literals across all %d files of internal/vm (%d remaining files tracked)",
		checkedLits, len(files), len(byFile))
}

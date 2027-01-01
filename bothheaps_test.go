package quickjs_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// What reads Go's figures of memory, what reads the engine's, and what says
// that Go's are the ones meant.
var (
	goFigures     = regexp.MustCompile(`\bruntime\.ReadMemStats\(|\btesting\.AllocsPerRun\(|"/gc/heap/|"/memory/classes/heap`)
	engineFigures = regexp.MustCompile(`\bTotalAllocatedBytes\(|\.MemoryStats\(\)|\bhostaccess\.(Live|Made)\(`)
	goAlone       = regexp.MustCompile(`// (.* )?Go's alone: \w`)
)

// TestTestsAskBothHeaps: a script's objects, strings, arrays and closures lie
// on its runtime's own heap, of which Go's figures say nothing: a test that
// asks them alone what a script takes, keeps or does not make cannot fail. So a
// function of the tests that run scripts which reads Go's reads the engine's
// too (internal/vm's memfigures_test.go, hostaccess.Live and Made), or says
// "Go's alone:" and why.
func TestTestsAskBothHeaps(t *testing.T) {
	t.Parallel()
	read, wrong := 0, 0
	for _, dir := range []string{".", "internal/vm", "stdlib", "inspector", "cmd/qjs", "conformance", "wasm/wasmjs"} {
		files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			src, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if !goFigures.Match(src) {
				continue
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, file, src, parser.SkipObjectResolution)
			if err != nil {
				continue // a newer Go's
			}
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok {
					continue
				}
				text := src[fset.Position(fn.Pos()).Offset:fset.Position(fn.End()).Offset]
				if !goFigures.Match(text) {
					continue
				}
				read++
				if !engineFigures.Match(text) && !goAlone.Match(text) {
					wrong++
					t.Errorf("%s: %s reads Go's figures of memory and not the engine's: ask both, or say \"Go's alone:\" and why",
						strings.TrimPrefix(fset.Position(fn.Pos()).String(), "./"), fn.Name.Name)
				}
			}
		}
	}
	if read < 20 {
		t.Errorf("%d functions read Go's figures: the search finds too little", read)
	}
}

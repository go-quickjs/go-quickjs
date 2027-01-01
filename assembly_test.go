package quickjs

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// assemblyVariables are the package variables the module's assembly names,
// each with what it does with it.
var assemblyVariables = map[string]string{
	"codeSpans":     "reads it, where a memory fault has come on Windows: the ranges that native code lies in, written as one is reserved or given back",
	"jitCallGoAddr": "reads it: a function's address, written once at start",
	"storeRefCalls": "counts in it, in storeRefCounting, the barrier routine tests give a runtime in place of its own: the linker leaves both out of a program",
}

var (
	asmText   = regexp.MustCompile(`\bTEXT\s+(\S+?)(?:<>)?\(SB\)`)
	asmData   = regexp.MustCompile(`\bGLOBL\s+(\S+?)(?:<>)?\(SB\)\s*,\s*([^,]*),`)
	asmSymbol = regexp.MustCompile(`([^\s,$(;]+?)(?:<>)?(?:[+-]\w+)?\(SB\)`)
	asmJump   = regexp.MustCompile(`\b(?:CALL|JMP|BL|B)\s+\S+\(SB\)`)
)

// TestAssemblyNamesNoVariable has the module's assembly -- native handlers,
// the compiled tiers' routines, entries, written by hand or generated --
// name no data but read-only data of its own, besides
// assemblyVariables': a variable of the process's that native code of
// every runtime writes is one cache line all their threads take from each
// other. What native code writes it finds from its context.
func TestAssemblyNamesNoVariable(t *testing.T) {
	t.Parallel()
	type reference struct{ symbol, file, line string }
	var references []reference
	own := map[string]bool{} // functions, and read-only data
	files := 0
	base := func(symbol string) string {
		if !strings.Contains(symbol, "·") {
			return symbol
		}
		return symbol[strings.LastIndex(symbol, "·")+len("·"):]
	}
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != "." && (strings.HasPrefix(name, ".") || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".s") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files++
		for line := range strings.Lines(string(src)) {
			line, _, _ = strings.Cut(line, "//")
			if !strings.Contains(line, "(SB)") {
				continue
			}
			if m := asmText.FindStringSubmatch(line); m != nil {
				own[base(m[1])] = true
				continue
			}
			if m := asmData.FindStringSubmatch(line); m != nil {
				if strings.Contains(m[2], "RODATA") {
					own[base(m[1])] = true
				} else {
					references = append(references, reference{base(m[1]), path, strings.TrimSpace(line)})
				}
				continue
			}
			if strings.Contains(line, "DATA") {
				continue
			}
			for _, m := range asmSymbol.FindAllStringSubmatch(asmJump.ReplaceAllString(line, ""), -1) {
				// A name without the dot is a macro's parameter or data the
				// assembly makes itself, seen where it is made.
				if strings.Contains(m[1], "·") {
					references = append(references, reference{base(m[1]), path, strings.TrimSpace(line)})
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files == 0 || len(own) == 0 {
		t.Fatalf("%d assembly files, %d functions and read-only tables in them, want some", files, len(own))
	}
	seen := map[string]bool{}
	for _, r := range references {
		if own[r.symbol] {
			continue
		}
		seen[r.symbol] = true
		if assemblyVariables[r.symbol] == "" {
			t.Errorf("%s: %q names %s, neither a function nor read-only data of the module's assembly", r.file, r.line, r.symbol)
		}
	}
	for name := range assemblyVariables {
		if !seen[name] {
			t.Errorf("assemblyVariables lists %s, which no assembly names", name)
		}
	}
}

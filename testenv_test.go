package quickjs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// testEnvironmentHeading is the section of docs/tools.md that lists the
// environment variables the module's tests read.
const testEnvironmentHeading = "### The variables tests read"

// testEnvironmentName is a name of the module's own for a variable.
var testEnvironmentName = regexp.MustCompile(`^(?:CPUSET|GO_QUICKJS|KEYED|NODE|QJS|QUICKJS|TEST262|V8BENCH|WASI|WASM)_[A-Z0-9_]+$`)

// testEnvironmentOthers are names the tests have that the section does not
// list, each with why.
var testEnvironmentOthers = map[string]string{
	"GODEBUG":         "Go's",
	"PATH":            "the system's",
	"SYSTEMROOT":      "the system's",
	"QJS_SECRET":      "a script is to see it, or not",
	"QJS_TEST_SECRET": "a script is to see it, or not",
	"QJS_TEST_VALUE":  "a script is to see it, or not",
}

// TestEnvironmentVariablesAreListed fails where a test reads an environment
// variable that docs/tools.md's section does not list, and where the
// section lists one no test names. A test a variable turns on is skipped,
// or runs a part of its cases, wherever nobody knows to set it: those of
// Octane's and Web Tooling's programs once ran in no gate, and a list one
// of them compares with went out of date unseen. A variable is told by a
// string of the tests with a name of the module's kind, however it is read,
// or by any name os.Getenv or os.LookupEnv is given as it stands.
func TestEnvironmentVariablesAreListed(t *testing.T) {
	t.Parallel()
	doc, err := os.ReadFile("docs/tools.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(strings.ReplaceAll(string(doc), "\r\n", "\n"), "\n"+testEnvironmentHeading+"\n")
	if !ok {
		t.Fatalf("docs/tools.md has no section %q", testEnvironmentHeading)
	}
	if end := regexp.MustCompile(`(?m)^##+ `).FindStringIndex(section); end != nil {
		section = section[:end[0]]
	}
	listed := map[string]bool{}
	for _, m := range regexp.MustCompile("`([A-Z][A-Z0-9_]+)(?:=[^`]*)?`").FindAllStringSubmatch(section, -1) {
		listed[m[1]] = true
	}
	named := map[string]string{} // a variable -> a place that names it
	err = filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != "." && (strings.HasPrefix(name, ".") || name == "testdata" || strings.HasPrefix(name, "zz")) {
				return filepath.SkipDir
			}
			return nil
		}
		// internal/lanetest and internal/amxtest are what tests share: they have no other use.
		dir := filepath.ToSlash(filepath.Dir(path))
		test := strings.HasSuffix(path, "_test.go") || dir == "internal/lanetest" || dir == "internal/amxtest"
		if !test || strings.HasPrefix(d.Name(), "zz") || path == "testenv_test.go" {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			// A file of a newer Go's.
			return nil
		}
		note := func(e ast.Expr, any bool) {
			l, ok := e.(*ast.BasicLit)
			if !ok || l.Kind != token.STRING {
				return
			}
			if s, err := strconv.Unquote(l.Value); err == nil && s != "" && (any || testEnvironmentName.MatchString(s)) && named[s] == "" {
				p := fset.Position(l.Pos())
				named[s] = filepath.ToSlash(path) + ":" + strconv.Itoa(p.Line)
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BasicLit:
				note(n, false)
			case *ast.CallExpr:
				if s, ok := n.Fun.(*ast.SelectorExpr); ok && (s.Sel.Name == "Getenv" || s.Sel.Name == "LookupEnv") && len(n.Args) == 1 {
					if x, ok := s.X.(*ast.Ident); ok && x.Name == "os" {
						note(n.Args[0], true)
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(named) < 50 {
		t.Fatalf("%d variables found in the tests: the search finds too little", len(named))
	}
	var wrong []string
	for name, at := range named {
		if testEnvironmentOthers[name] == "" && !listed[name] {
			wrong = append(wrong, at+": "+name+" is not in docs/tools.md's section \""+strings.TrimLeft(testEnvironmentHeading, "# ")+
				"\": say there what it turns on, and where that runs")
		}
	}
	for name := range listed {
		if named[name] == "" {
			wrong = append(wrong, "docs/tools.md lists "+name+", which no test names")
		}
	}
	sort.Strings(wrong)
	for _, w := range wrong {
		t.Error(w)
	}
}

package quickjs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// testSwitchesAllowed are the package variables a test may still set,
// each with why: what every runtime in the process reads, a test sets
// only where no runtime made meanwhile -- another test's, run in
// parallel -- can see it, or not at all. A test picks a mode for its own
// runtimes instead (AGENTS.md, "How a test picks a mode").
var testSwitchesAllowed = map[string]string{
	// The register interpreter's Go handler tables, which runReg's loop
	// indexes directly: a table of the runtime's would be a load more for
	// every instruction. The tests that wrap their entries to count them
	// -- the operation mixes, typed code's -- are not parallel.
	"internal/vm.regTable":          "the Go table's loop reads it directly",
	"internal/vm.regSlowTable":      "the Go table's loop reads it directly",
	"internal/vm.regTypedTable":     "the typed Go table's loop reads it directly",
	"internal/vm.nativeTyped":       "swapped with regTypedTable, in the same non-parallel test",
	"wasm/internal/engine.regTable": "the Go table's loop reads it directly",
	"internal/vm.jitGCEpoch": "the JIT's count of the collector's cycles, which a test not run in " +
		"parallel moves as a finalizer late from a collection does: one more cycle to every runtime",
	"internal/vm.resting": "no switch but a list with its lock: the tests that set it are not parallel, " +
		"have begun the process's look themselves, so that nobody else looks, and give it back though they fail",
	// Algorithms' thresholds, which the package's own tests lower to run
	// the large algorithms on small inputs: no runtime runs in their
	// test binaries, whose tests are not parallel.
	"internal/bignum.barrettThreshold":  "the package's own tests, no runtime",
	"internal/bignum.burnikelThreshold": "the package's own tests, no runtime",
	"internal/bignum.fftThreshold":      "the package's own tests, no runtime",
	"internal/bignum.newtonThreshold":   "the package's own tests, no runtime",
	"internal/bignum.parseSplit":        "the package's own tests, no runtime",
	"internal/bignum.toomThreshold":     "the package's own tests, no runtime",
	"internal/parser.maxFoldedString":   "the package's own tests, no runtime",
	// The WebAssembly engine's process-wide facts and a measuring host's
	// setting: the CPU's features, which the relaxed SIMD test sets to run
	// each one's code, the interpreter's and the JIT's alike; the engine's
	// memory limits, which the spec differential test lowers for both its
	// runs; the optimizing tier's phase timing (opt.Timing), which the
	// corpus test, measuring, sets with no compile in the background; and
	// the codes' ID counter, which a test takes IDs from as the engine
	// does. Their tests are not parallel.
	"wasm/internal/engine.relaxedDotSigned": "the CPU's features",
	"wasm/internal/engine.relaxedDotVNNI":   "the CPU's features",
	"wasm/internal/engine.relaxedFused":     "the CPU's features",
	"wasm/internal/jit.CPU":                 "the CPU's features",
	"wasm/internal/engine.MaxMemory32Pages": "the engine's memory limit",
	"wasm/internal/engine.MaxMemory64Pages": "the engine's memory limit",
	"wasm/internal/jit/opt.Timing":          "a measuring host's setting",
	"wasm/internal/engine.jitCodeIDs":       "an ID counter, not a switch",
}

// TestNoTestSetsAProcessSwitch fails where a test assigns a package
// variable of the module's code -- a switch, a counter, a hook -- or
// stores to one (Store, Add, Swap), which every runtime in the process
// reads: a test of a mode then changed what every other test's runtimes
// did, and such tests could not run in parallel. A test makes its
// runtimes in the mode it needs instead. An init's assignment, a
// setting of the test binary made before any test runs, is allowed; so
// are testSwitchesAllowed's, and the tools' (internal/cmd), which set
// their own flags. And internal/vm's tests make every runtime by
// newTestRuntime, which gives it the switches its test set.
func TestNoTestSetsAProcessSwitch(t *testing.T) {
	t.Parallel()
	vars := map[string]map[string]bool{} // import path within the module -> its package variables
	var tests []string
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != "." && (strings.HasPrefix(name, ".") || name == "testdata" || strings.HasPrefix(name, "zz") ||
				filepath.ToSlash(path) == "internal/cmd") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		if strings.HasSuffix(path, "_test.go") {
			tests = append(tests, path)
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil
		}
		dir := filepath.ToSlash(filepath.Dir(path))
		if vars[dir] == nil {
			vars[dir] = map[string]bool{}
		}
		for _, decl := range f.Decls {
			if g, ok := decl.(*ast.GenDecl); ok && g.Tok == token.VAR {
				for _, s := range g.Specs {
					for _, n := range s.(*ast.ValueSpec).Names {
						if n.Name != "_" {
							vars[dir][n.Name] = true
						}
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	const module = "github.com/go-quickjs/go-quickjs"
	var found []string
	for _, path := range tests {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			continue
		}
		dir := filepath.ToSlash(filepath.Dir(path))
		own := vars[dir]
		if strings.HasSuffix(f.Name.Name, "_test") {
			// An external test package: its own names are not the
			// package's.
			own = nil
		}
		imports := map[string]string{}
		for _, im := range f.Imports {
			p := strings.Trim(im.Path.Value, `"`)
			name := p[strings.LastIndexByte(p, '/')+1:]
			if im.Name != nil {
				name = im.Name.Name
			}
			if p == module {
				imports[name] = "."
			} else if strings.HasPrefix(p, module+"/") {
				imports[name] = strings.TrimPrefix(p, module+"/")
			}
		}
		// root is the package variable e's expression is of, as
		// "dir.name", or "".
		var root func(e ast.Expr) string
		root = func(e ast.Expr) string {
			switch x := e.(type) {
			case *ast.Ident:
				if x.Obj == nil && own[x.Name] {
					return dir + "." + x.Name
				}
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); ok && id.Obj == nil {
					if p, ok := imports[id.Name]; ok {
						if vars[p][x.Sel.Name] {
							return p + "." + x.Sel.Name
						}
						return ""
					}
				}
				return root(x.X)
			case *ast.IndexExpr:
				return root(x.X)
			case *ast.StarExpr:
				return root(x.X)
			case *ast.ParenExpr:
				return root(x.X)
			}
			return ""
		}
		note := func(e ast.Expr) {
			if v := root(e); v != "" {
				if _, ok := testSwitchesAllowed[v]; !ok {
					found = append(found, fset.Position(e.Pos()).String()+": "+v)
				}
			}
		}
		for _, decl := range f.Decls {
			fd, isFunc := decl.(*ast.FuncDecl)
			if isFunc && fd.Recv == nil && fd.Name.Name == "init" {
				continue
			}
			if dir == "internal/vm" && f.Name.Name == "vm" && !(isFunc && (fd.Name.Name == "newTestRuntime" || fd.Name.Name == "jitRequired")) {
				// The package's tests make every runtime by
				// newTestRuntime, which gives it its test's switches;
				// jitRequired is TestMain's, and has no test.
				ast.Inspect(decl, func(n ast.Node) bool {
					if c, ok := n.(*ast.CallExpr); ok {
						if id, ok := c.Fun.(*ast.Ident); ok && id.Name == "New" && id.Obj == nil {
							found = append(found, fset.Position(c.Pos()).String()+": New, not newTestRuntime")
						}
					}
					return true
				})
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch s := n.(type) {
				case *ast.AssignStmt:
					if s.Tok != token.DEFINE {
						for _, l := range s.Lhs {
							note(l)
						}
					}
				case *ast.IncDecStmt:
					note(s.X)
				case *ast.CallExpr:
					if se, ok := s.Fun.(*ast.SelectorExpr); ok {
						switch se.Sel.Name {
						case "Store", "Add", "Swap", "CompareAndSwap", "Delete", "LoadOrStore":
							note(se.X)
						}
					}
				}
				return true
			})
		}
	}
	sort.Strings(found)
	for _, s := range found {
		t.Errorf("a test sets a package variable every runtime reads: %s", s)
	}
}

// collectorHelpers are the test files that may set the process's
// collector's percent: internal/vm's collector gate, whose holds and paces
// every other test goes through.
var collectorHelpers = map[string]bool{
	"internal/vm/collector_test.go": true,
}

// TestNoTestSetsTheCollectorPercent fails where a test calls
// debug.SetGCPercent but through the collector gate (internal/vm's
// collector_test.go: holdCollector, paceCollector): saved and restored by
// each of two overlapping tests on its own, the percent had been left off
// for the rest of the package, and its heavy tests' garbage ran the
// process out of memory. It fails too where a hold's or a pace's release is
// dropped (holdCollectorNow, paceCollectorNow): the collector stayed off for
// the package's other tests, and each heavy one waited half a minute for a
// hold that never ended.
func TestNoTestSetsTheCollectorPercent(t *testing.T) {
	t.Parallel()
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != "." && (strings.HasPrefix(name, ".") || name == "testdata" || strings.HasPrefix(name, "zz")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") || collectorHelpers[filepath.ToSlash(path)] {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			var dropped ast.Expr
			switch n := n.(type) {
			case *ast.CallExpr:
				if s, ok := n.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "SetGCPercent" {
					t.Errorf("%s: SetGCPercent outside the collector gate: hold or pace the collector through it (holdCollector, paceCollector)", fset.Position(n.Pos()))
				}
			case *ast.ExprStmt:
				dropped = n.X
			case *ast.DeferStmt:
				dropped = n.Call
			}
			if c, ok := dropped.(*ast.CallExpr); ok {
				if id, ok := c.Fun.(*ast.Ident); ok && (id.Name == "holdCollectorNow" || id.Name == "paceCollectorNow") {
					t.Errorf("%s: %s's release is dropped: defer %s(t)(), or holdCollector, paceCollector till the test's end", fset.Position(c.Pos()), id.Name, id.Name)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// serialUnreviewed is the file of the tests that neither run in parallel
// nor say why not, each with its subtests, from before the rule that they
// do (AGENTS.md, "How a test picks a mode"): the module's tests that no
// review has yet made parallel or given their "// Serial: " comment. It
// only shrinks: a test made parallel, or given its comment, leaves it.
const serialUnreviewed = "testdata/serial_unreviewed.txt"

// TestTestsRunInParallelOrSaySerial fails for a test of the module's --
// a Test function, or a subtest whose function t.Run is given in place --
// that neither calls t.Parallel, itself or through a helper of its
// package's tests that does (heavyAlone), nor says why not in a comment
// beginning "Serial:" in its body: what of the process's it touches, a
// count of what the whole process does, or a deadline. A subtest of a
// test that says why it is serial is covered by its test's comment. The
// tests of serialUnreviewed are left out, and a test listed there that
// runs in parallel or says why not, or is no more, fails too, so that the
// list goes as the tests are reviewed. A test that calls t.Parallel and
// forces collections fails, listed or not: runtime.GC, debug.FreeOSMemory
// or regcomp.AwaitFreezing called in it, or in a helper of its package's
// tests it calls -- a function the helper makes included, such as a host
// function its script calls as collect() or gc() (collectionForcers).
// Each such collection is a cycle over the whole process's heap, which
// beside the parallel tests holds them all up: hundreds a run, from a
// script, had a test of package vm run past macOS CI's step.
func TestTestsRunInParallelOrSaySerial(t *testing.T) {
	t.Parallel()
	listed := map[string]bool{} // path and test name, space-separated
	b, err := os.ReadFile(serialUnreviewed)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			listed[line] = true
		}
	}
	byDir := map[string][]guardFile{}
	err = filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != "." && (strings.HasPrefix(name, ".") || name == "testdata" || strings.HasPrefix(name, "zz")) {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); path != "." && err == nil {
				return filepath.SkipDir // a module of its own
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution|parser.ParseComments)
		if err != nil {
			return nil // a newer Go's file; that Go's run checks it
		}
		dir := filepath.ToSlash(filepath.Dir(path))
		byDir[dir] = append(byDir[dir], guardFile{filepath.ToSlash(path), fset, f})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, files := range byDir {
		// The helpers of the directory's tests that call Parallel on the
		// test they are given (heavyAlone).
		helpers := map[string]bool{}
		for _, tf := range files {
			for _, d := range tf.f.Decls {
				if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Body != nil && !strings.HasPrefix(fd.Name.Name, "Test") && callsParallel(fd.Body, nil) {
					helpers[fd.Name.Name] = true
				}
			}
		}
		forcers := collectionForcers(files)
		for _, tf := range files {
			for _, d := range tf.f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Recv != nil || !isTestFunc(fd) {
					continue
				}
				key := tf.path + " " + fd.Name.Name
				serial := saysSerial(tf.f, fd.Body)
				ok = callsParallel(fd.Body, helpers) || serial
				var subtests []token.Pos
				if !serial {
					// A subtest of a test that says why it is serial is
					// covered by its test's comment.
					ast.Inspect(fd.Body, func(n ast.Node) bool {
						if lit := subtestFunc(n); lit != nil && !callsParallel(lit.Body, helpers) && !saysSerial(tf.f, lit.Body) {
							subtests = append(subtests, lit.Pos())
						}
						return true
					})
				}
				conforms := ok && len(subtests) == 0
				if !serial && callsParallel(fd.Body, helpers) {
					if how := forcesCollections(fd.Body, forcers); how != "" {
						t.Errorf("%s: %s calls t.Parallel and forces collections (%s), each a cycle over the whole process's heap: run it serially, saying so (\"// Serial: forces collections ...\")", tf.fset.Position(fd.Pos()), fd.Name.Name, how)
					}
				}
				switch {
				case listed[key]:
					seen[key] = true
					if conforms {
						t.Errorf("%s: %s runs in parallel or says why not: take it off %s", tf.fset.Position(fd.Pos()), fd.Name.Name, serialUnreviewed)
					}
				case !ok:
					t.Errorf("%s: %s neither calls t.Parallel nor says why not (a \"// Serial: \" comment where t.Parallel would go)", tf.fset.Position(fd.Pos()), fd.Name.Name)
				default:
					for _, p := range subtests {
						t.Errorf("%s: a subtest of %s neither calls t.Parallel nor says why not (a \"// Serial: \" comment where t.Parallel would go)", tf.fset.Position(p), fd.Name.Name)
					}
				}
			}
		}
	}
	var gone []string
	for key := range listed {
		if !seen[key] {
			gone = append(gone, key)
		}
	}
	sort.Strings(gone)
	for _, key := range gone {
		t.Errorf("%s lists %s, which is no more: take it off", serialUnreviewed, key)
	}
}

// TestParallelSubtestsKeepToTheirOwnT fails for a parallel subtest that
// uses the test it is a subtest of, itself or through a function that test
// made in a variable. Such a runtime is counted and closed as the outer
// test's, which every one of its subtests shares, and a Fatal there ends the
// subtest's goroutine as though it had run off its end. The function takes
// the subtest's t as a parameter instead.
func TestParallelSubtestsKeepToTheirOwnT(t *testing.T) {
	t.Parallel()
	found, err := parser.ParseFile(token.NewFileSet(), "planted.go", `package p
		func TestA(t *testing.T) {
			mk := func() { t.Fatal() }
			own := func(t *testing.T) { in := func() { t.Fatal() }; in() }
			t.Run("a", func(t *testing.T) { t.Parallel(); mk(); own(t) })
			t.Run("b", func(_ *testing.T) { heavy.Parallel(); t.Log() })
			t.Run("c", func(t *testing.T) { mk() })
		}`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(outerTestUses(found)); n != 2 {
		t.Fatalf("%d uses of an outer test found in the planted file, want 2", n)
	}
	err = filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != "." && (strings.HasPrefix(name, ".") || name == "testdata" || strings.HasPrefix(name, "zz")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return nil // a newer Go's file; that Go's run checks it
		}
		for _, u := range outerTestUses(f) {
			t.Errorf("%s: a parallel subtest uses the test it is a subtest of (%s): give it, or the function it calls, the subtest's own t", fset.Position(u.at), fset.Position(u.use))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// outerTestUse is a use of an outer test's t: where the subtest makes it, or
// calls the function that does, and the use itself.
type outerTestUse struct{ at, use token.Pos }

// outerTestUses are the uses the parallel subtests of file f, given in
// place, make of a test's t that is not theirs, directly or through the
// functions the test gave a variable.
func outerTestUses(f *ast.File) []outerTestUse {
	made := map[*ast.Object]*ast.FuncLit{}
	ast.Inspect(f, func(n ast.Node) bool {
		if a, ok := n.(*ast.AssignStmt); ok && len(a.Lhs) == len(a.Rhs) {
			for i, l := range a.Lhs {
				if id, ok := l.(*ast.Ident); ok && id.Obj != nil {
					if lit, ok := a.Rhs[i].(*ast.FuncLit); ok {
						made[id.Obj] = lit
					}
				}
			}
		}
		return true
	})
	within := func(p token.Pos, n ast.Node) bool { return n.Pos() <= p && p < n.End() }
	var uses []outerTestUse
	ast.Inspect(f, func(n ast.Node) bool {
		sub := subtestFunc(n)
		if sub == nil || !callsParallel(sub.Body, nil) {
			return true
		}
		seen := map[*ast.Object]bool{}
		var walk func(lit *ast.FuncLit, at token.Pos)
		walk = func(lit *ast.FuncLit, at token.Pos) {
			ast.Inspect(lit.Body, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok || id.Obj == nil {
					return true
				}
				p := at
				if !p.IsValid() {
					p = id.Pos()
				}
				if fl, ok := id.Obj.Decl.(*ast.Field); ok && isTestingT(fl.Type) && !within(fl.Pos(), lit) {
					uses = append(uses, outerTestUse{p, id.Pos()})
				}
				if l := made[id.Obj]; l != nil && !within(l.Pos(), lit) && !seen[id.Obj] {
					seen[id.Obj] = true
					walk(l, p)
				}
				return true
			})
		}
		walk(sub, token.NoPos)
		return true
	})
	return uses
}

// collectionForcers are the functions of a directory's test files, its
// tests' helpers, that force a collection when called or that make a
// function that does -- a host function a test's script calls, as
// collect() or gc() -- by the name each calls runtime.GC or
// debug.FreeOSMemory through, directly or through another of them.
func collectionForcers(files []guardFile) map[string]string {
	bodies := map[string]*ast.BlockStmt{}
	for _, tf := range files {
		for _, d := range tf.f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Body != nil && !strings.HasPrefix(fd.Name.Name, "Test") {
				bodies[fd.Name.Name] = fd.Body
			}
		}
	}
	forcers := map[string]string{}
	for changed := true; changed; {
		changed = false
		for name, body := range bodies {
			if _, ok := forcers[name]; ok {
				continue
			}
			if how := forcesCollections(body, forcers); how != "" {
				forcers[name] = how
				changed = true
			}
		}
	}
	return forcers
}

// forcesCollections says how body forces collections -- runtime.GC,
// debug.FreeOSMemory or regcomp.AwaitFreezing called anywhere in it, the
// functions it makes included, or one of forcers called -- or "" where it
// does not.
func forcesCollections(body *ast.BlockStmt, forcers map[string]string) string {
	how := ""
	ast.Inspect(body, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok || how != "" {
			return how == ""
		}
		switch f := c.Fun.(type) {
		case *ast.SelectorExpr:
			if isIdent(f.X, "runtime") && f.Sel.Name == "GC" || isIdent(f.X, "debug") && f.Sel.Name == "FreeOSMemory" ||
				isIdent(f.X, "regcomp") && f.Sel.Name == "AwaitFreezing" {
				how = f.X.(*ast.Ident).Name + "." + f.Sel.Name
			}
		case *ast.Ident:
			if via, ok := forcers[f.Name]; ok {
				how = via + " through " + f.Name
			} else if f.Name == "AwaitFreezing" {
				// regcomp's own tests'.
				how = f.Name
			}
		}
		return how == ""
	})
	return how
}

// guardFile is a test file TestTestsRunInParallelOrSaySerial reads.
type guardFile struct {
	path string
	fset *token.FileSet
	f    *ast.File
}

// isTestFunc reports whether fd is a test: TestXxx(t *testing.T), not
// TestMain.
func isTestFunc(fd *ast.FuncDecl) bool {
	if !strings.HasPrefix(fd.Name.Name, "Test") || fd.Name.Name == "TestMain" || fd.Body == nil || len(fd.Type.Params.List) != 1 {
		return false
	}
	return isTestingT(fd.Type.Params.List[0].Type)
}

// isTestingT reports whether e is *testing.T.
func isTestingT(e ast.Expr) bool {
	star, ok := e.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "T" && isIdent(sel.X, "testing")
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

// subtestFunc is the function of a subtest n gives in place -- t.Run(name,
// func(t *testing.T) {...}) -- or nil.
func subtestFunc(n ast.Node) *ast.FuncLit {
	c, ok := n.(*ast.CallExpr)
	if !ok || len(c.Args) != 2 {
		return nil
	}
	if s, ok := c.Fun.(*ast.SelectorExpr); !ok || s.Sel.Name != "Run" {
		return nil
	}
	lit, ok := c.Args[1].(*ast.FuncLit)
	if !ok || len(lit.Type.Params.List) != 1 || !isTestingT(lit.Type.Params.List[0].Type) {
		return nil
	}
	return lit
}

// callsParallel reports whether body calls Parallel, or one of helpers,
// outside the functions it makes.
func callsParallel(body *ast.BlockStmt, helpers map[string]bool) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			switch f := n.Fun.(type) {
			case *ast.SelectorExpr:
				found = found || f.Sel.Name == "Parallel" && len(n.Args) == 0
			case *ast.Ident:
				found = found || helpers[f.Name]
			}
		}
		return !found
	})
	return found
}

// saysSerial reports whether body has a comment beginning "Serial:"
// outside the functions it makes.
func saysSerial(f *ast.File, body *ast.BlockStmt) bool {
	var lits []*ast.FuncLit
	ast.Inspect(body, func(n ast.Node) bool {
		if lit, ok := n.(*ast.FuncLit); ok {
			lits = append(lits, lit)
			return false
		}
		return true
	})
	for _, g := range f.Comments {
		if g.Pos() < body.Lbrace || g.End() > body.Rbrace || !strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(g.List[0].Text, "//")), "Serial:") {
			continue
		}
		inner := false
		for _, lit := range lits {
			inner = inner || g.Pos() >= lit.Pos() && g.End() <= lit.End()
		}
		if !inner {
			return true
		}
	}
	return false
}

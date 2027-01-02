package main

import (
	"context"
	"fmt"
	"go/ast"
	"go/build"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// builds are the module's builds that its checks are held to, by name: a step of CI's reads
// them all, on one machine, since what the check reads of a build does not depend on where
// it runs. TestNoFileIsLeftOut says why these.
var builds = []string{
	"linux/amd64", "linux/amd64 quickjs_jit", "linux/amd64 quickjs_wasm", "linux/amd64 quickjs_jit,quickjs_wasm",
	"linux/arm64", "linux/arm64 quickjs_jit", "linux/arm64 quickjs_wasm", "linux/arm64 quickjs_jit,quickjs_wasm",
	"darwin/arm64", "darwin/arm64 quickjs_jit", "darwin/arm64 quickjs_wasm", "darwin/arm64 quickjs_jit,quickjs_wasm",
	"windows/amd64", "windows/amd64 quickjs_jit", "windows/amd64 quickjs_wasm", "windows/amd64 quickjs_jit,quickjs_wasm",
	"linux/386", "linux/386 quickjs_jit", "linux/386 quickjs_wasm", "linux/386 quickjs_jit,quickjs_wasm",
}

// reads says what of the module the tests read (QUICKJS_ROOTCHECK): "all" the builds above,
// "samples" none of it, the samples alone; a platform its four builds, and nothing those of
// the machine's own.
var reads = os.Getenv("QUICKJS_ROOTCHECK")

// everyBuild is set once TestEveryBuild has seen every test pass on every build.
var everyBuild bool

func TestMain(m *testing.M) {
	if reads != "" && reads != "all" && reads != "samples" && !slices.Contains(builds, reads) {
		fmt.Printf("QUICKJS_ROOTCHECK=%s is none of all, samples and the platforms of builds\n", reads)
		os.Exit(2)
	}
	code := m.Run()
	switch {
	case reads == "samples":
		fmt.Println("rootcheck: QUICKJS_ROOTCHECK=samples: only the samples were read here, and not the module")
	case reads == "all" && everyBuild:
		fmt.Println("rootcheck: every test passed on each of", len(builds), "builds")
	case reads == "all":
		fmt.Println("rootcheck: QUICKJS_ROOTCHECK=all, and not every test passed on every build")
		code = max(code, 1)
	}
	os.Exit(code)
}

// platform is what the module is read for with tags: what QUICKJS_ROOTCHECK says, or the
// machine's own.
func platform(tags string) target {
	t := here(tags)
	if os, arch, ok := strings.Cut(reads, "/"); ok {
		t.os, t.arch = os, arch
	}
	return t
}

// ofModule is called by each test that reads the module's packages, and not a sample alone:
// it skips where another run reads them. TestEveryBuild finds those tests by it.
func ofModule(t *testing.T) {
	t.Helper()
	switch reads {
	case "samples":
		t.Skip("QUICKJS_ROOTCHECK=samples: the run with all reads the module")
	case "all":
		t.Skip("TestEveryBuild runs it for each platform")
	}
}

// allCode reports whether the platform read has all of package vm's code: one that the JIT
// has no code for has neither the JIT, whatever the tags, nor native handlers. What a rule
// says of these cannot be seen to be needed there: the other platforms are asked that.
func allCode(t *testing.T) bool {
	t.Helper()
	p, err := loaded("quickjs_jit", "internal/vm")
	if err != nil {
		t.Fatal(err)
	}
	return constant.BoolVal(p.pkg.Scope().Lookup("jitBuilt").(*types.Const).Val())
}

// TestEveryBuild runs, where QUICKJS_ROOTCHECK is all, each test that reads the module once
// for each platform of builds, in a process of its own, and fails for one that did not run
// or skipped, and for a build of the list that none of them read.
func TestEveryBuild(t *testing.T) {
	// Serial: a platform's builds take what memory and processors there are.
	if reads != "all" {
		t.Skip("QUICKJS_ROOTCHECK=all has it read every build")
	}
	if testing.Short() {
		t.Fatal("QUICKJS_ROOTCHECK=all is not for -short")
	}
	tests := moduleTests(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if end, ok := t.Deadline(); ok {
		var stop context.CancelFunc
		ctx, stop = context.WithDeadline(ctx, end.Add(-10*time.Second)) // and what it printed is shown
		defer stop()
	}
	type run struct {
		out  []byte
		err  error
		took time.Duration
		done chan struct{}
	}
	runs := map[string]*run{}
	// Two at once, each with a soft limit, for a machine with 16 GB: one has 2 to 3 GB live
	// at its highest, and without the limit it grows to 6 before Go collects.
	room := make(chan struct{}, 2)
	for _, b := range builds {
		if strings.Contains(b, " ") {
			continue
		}
		r := &run{done: make(chan struct{})}
		runs[b] = r
		go func() {
			defer close(r.done)
			room <- struct{}{}
			defer func() { <-room }()
			began := time.Now()
			cmd := exec.CommandContext(ctx, exe, "-test.v", "-test.run=^("+strings.Join(tests, "|")+")$")
			cmd.Env = append(os.Environ(), "QUICKJS_ROOTCHECK="+b, "GOMEMLIMIT=4GiB")
			r.out, r.err = cmd.CombinedOutput()
			r.took = time.Since(began)
		}()
	}
	var read []string
	for _, b := range builds {
		r := runs[b]
		if r == nil {
			continue
		}
		t.Run(b, func(t *testing.T) {
			// Serial: as the test that it is of.
			<-r.done
			out := r.out
			if r.err != nil {
				t.Errorf("%v:\n%s", r.err, out)
			}
			passed := 0
			for _, l := range strings.Split(string(out), "\n") {
				l = strings.TrimSpace(l)
				if of, ok := strings.CutPrefix(l, "read "); ok {
					read = append(read, of)
				}
				if strings.HasPrefix(l, "--- SKIP") {
					t.Errorf("on %s: %s", b, l)
				}
			}
			for _, name := range tests {
				if strings.Contains(string(out), "\n--- PASS: "+name+" (") {
					passed++
				} else {
					t.Errorf("%s did not pass on %s", name, b)
				}
			}
			t.Logf("%d of %d tests passed in %v", passed, len(tests), r.took.Round(time.Second))
		})
	}
	want := slices.Clone(builds)
	slices.Sort(want)
	slices.Sort(read)
	if !slices.Equal(read, want) {
		t.Errorf("the builds read are %q, want those of the list, %q", read, want)
	}
	everyBuild = !t.Failed()
}

// moduleTests are the names of the tests that call ofModule: all that ask loaded or built
// for something.
func moduleTests(t *testing.T) (names []string) {
	pkgs, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range pkgs {
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || !strings.HasPrefix(fd.Name.Name, "Test") || fd.Name.Name == "TestMain" {
				continue
			}
			says, asks := false, false
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if id, ok := c.Fun.(*ast.Ident); ok {
						says = says || id.Name == "ofModule"
						asks = asks || id.Name == "loaded" || id.Name == "built"
					}
				}
				return true
			})
			if says {
				names = append(names, fd.Name.Name)
			} else if asks {
				t.Errorf("%s reads the module and does not say so (ofModule)", fd.Name.Name)
			}
		}
	}
	if len(names) < 15 {
		t.Errorf("only %d tests read the module: %q", len(names), names)
	}
	return names
}

// TestModuleTestsSaySo holds every test that reads the module to saying so.
func TestModuleTestsSaySo(t *testing.T) {
	t.Parallel()
	moduleTests(t)
}

// TestNoFileIsLeftOut holds builds to the targets that CI's workflow builds the module for:
// each is in the list, or every file of its packages' that has a function is in a build that
// is. Another platform whose words are of the same size then has the same code to read. And
// it holds the workflow to a step that reads them all, as its other steps leave that to it.
func TestNoFileIsLeftOut(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile(fromRoot(".github/workflows/ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	ci := strings.ReplaceAll(string(src), "\r\n", "\n") // as Git may write it on Windows
	if !strings.Contains(ci, "QUICKJS_ROOTCHECK: samples") || !strings.Contains(ci, "QUICKJS_ROOTCHECK: all") {
		t.Error("no step of ci.yml reads every build, or none leaves it to that one (QUICKJS_ROOTCHECK)")
	}
	m := regexp.MustCompile(`for target in ((?:\w+/\w+ ?)+); do\n *for tags in`).FindStringSubmatch(ci)
	if m == nil {
		t.Fatal("ci.yml builds no list of targets")
	}
	targets := strings.Fields(m[1])
	if len(targets) < 7 {
		t.Errorf("ci.yml builds for %q alone", targets)
	}
	files := func(name string) (l []string) {
		platform, tags, _ := strings.Cut(name, " ")
		ctx := build.Default
		ctx.GOOS, ctx.GOARCH, _ = strings.Cut(platform, "/")
		ctx.CgoEnabled, ctx.BuildTags = false, strings.Split(tags, ",")
		for _, d := range slices.Concat([]string{"internal/vm", "internal/heap"}, around) {
			p, err := ctx.ImportDir(fromRoot(d), 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range p.GoFiles {
				l = append(l, filepath.Join(p.Dir, f))
			}
		}
		return l
	}
	read := map[string]bool{}
	for _, b := range builds {
		for _, f := range files(b) {
			read[f] = true
		}
	}
	for _, target := range targets {
		for _, tags := range []string{"", "quickjs_jit", "quickjs_wasm", "quickjs_jit,quickjs_wasm"} {
			for _, f := range files(strings.TrimSpace(target + " " + tags)) {
				if !read[f] && hasFunc(t, f) {
					read[f] = true
					t.Errorf("%s, of %s, is in none of the builds that are read", f, target)
				}
			}
		}
	}
}

// hasFunc reports whether the file has a function, or a variable, whose value may have one.
func hasFunc(t *testing.T, file string) bool {
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(f.Decls, func(d ast.Decl) bool {
		g, ok := d.(*ast.GenDecl)
		return !ok || g.Tok == token.VAR
	})
}

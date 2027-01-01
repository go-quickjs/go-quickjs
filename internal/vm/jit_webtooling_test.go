//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// webtoolingTools is the Web Tooling Benchmark's tools, the names its
// suite gives them, in its order.
var webtoolingTools = []string{
	"acorn", "babel", "babel-minify", "babylon", "buble", "chai",
	"coffeescript", "espree", "esprima", "jshint", "lebab", "postcss",
	"prepack", "prettier", "source-map", "terser", "typescript", "uglify-js",
}

// webtoolingLoad loads the Web Tooling Benchmark's cli.js into r as
// v8bench's fixed mode does -- a console that prints nothing, then the
// bundle with its suite kept in a global, __webtoolingSuite, rather than
// run by Benchmark.js -- and returns r ready to run its tools.
func webtoolingLoad(t *testing.T, r *Runtime, src string) {
	t.Helper()
	r.SetEvaluator(captureEvaluator)
	for _, s := range [][2]string{
		{"console.js", `var print = function () {}; globalThis.console = { log() {}, info() {}, warn() {}, debug() {}, error() {} };`},
		{"cli.js", src},
	} {
		if _, err := r.Run(compileForTest(t, s[1])); err != nil {
			t.Fatalf("%s: %v", s[0], err)
		}
	}
}

// webtoolingRun runs the tool name of the suite webtoolingLoad loaded into
// r once.
func webtoolingRun(t *testing.T, r *Runtime, name string) {
	t.Helper()
	src := `Array.prototype.find.call(__webtoolingSuite, b => b.name === "` + name + `").fn()`
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// TestJITWebToolingChecks runs the Web Tooling Benchmark's tools with the
// JIT in the package's test runtimes, whose checks hold the levels the
// frame records name to the contexts' (chainCheck) and every scan by the
// walk to the contexts' answers (scanCheck): code that is warm and seldom
// hot, deep in calls of Go and of the handlers, where no other test goes.
// A level the handlers' bridge entered was taken for a run's native
// callee there, and both checks failed in every run at the runtime's
// thresholds, which no test ran. It runs the tools in one runtime at its
// own thresholds, and each tool in a runtime of its own compiling at the
// first call (jitRuntimeForTest), so that the parallel slots share them.
//
// QUICKJS_JIT_CORPUS_WEBTOOLING is the directory of the suite's cli.js
// (v8bench -bench webtooling, built by internal/cmd/v8bench/webtooling).
func TestJITWebToolingChecks(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("QUICKJS_JIT_CORPUS_WEBTOOLING")
	if dir == "" {
		t.Skip("QUICKJS_JIT_CORPUS_WEBTOOLING names no directory of the Web Tooling Benchmark's cli.js")
	}
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	b, err := os.ReadFile(filepath.Join(dir, "cli.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := strings.ReplaceAll(string(b), "\r\n", "\n")
	const run = "\nsuite.run();\n"
	if n := strings.Count(src, run); n != 1 {
		t.Fatalf("cli.js: %d lines that run the suite, want 1", n)
	}
	src = strings.Replace(src, run, "\nglobalThis.__webtoolingSuite = suite;\n", 1)

	t.Run("default", func(t *testing.T) {
		t.Parallel()
		heavy(t)
		r := newTestRuntime(t, microSuiteSeeded(Config{JIT: true}))
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		webtoolingLoad(t, r, src)
		v, err := r.Run(compileForTest(t, `Array.prototype.map.call(__webtoolingSuite, b => b.name).join()`))
		if err != nil {
			t.Fatal(err)
		}
		list, err := r.ToString(v)
		if err != nil {
			t.Fatal(err)
		}
		names := strings.Split(r.strGo(list), ",")
		if !slices.Equal(names, webtoolingTools) {
			t.Fatalf("the suite's tools are %v, want %v", names, webtoolingTools)
		}
		for _, name := range names {
			webtoolingRun(t, r, name)
		}
		if r.jit == nil || r.jit.entries == 0 {
			t.Fatal("no native code ran")
		}
	})
	for _, name := range webtoolingTools {
		t.Run("threshold1/"+name, func(t *testing.T) {
			t.Parallel()
			heavy(t)
			r := jitRuntimeForTest(t, microSuiteSeeded(Config{JIT: true}))
			webtoolingLoad(t, r, src)
			webtoolingRun(t, r, name)
			if r.jit == nil || r.jit.entries == 0 {
				t.Fatal("no native code ran")
			}
		})
	}
}

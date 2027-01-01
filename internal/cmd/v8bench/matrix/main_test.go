package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain is a runner where MATRIX_FAKE_RUNNER says how it is to end.
func TestMain(m *testing.M) {
	switch os.Getenv("MATRIX_FAKE_RUNNER") {
	case "":
		os.Exit(m.Run())
	case "good":
		fmt.Println("Richards  10.0 ms\nTOTAL  10.0 ms")
	case "throws":
		fmt.Println("Richards  10.0 ms")
		fmt.Fprintln(os.Stderr, "v8bench: DeltaBlue: TypeError: x")
		os.Exit(1)
	case "short":
		fmt.Println("Richards  10.0 ms")
	case "silent":
	case "score":
		fmt.Println("Richards: 794\nDeltaBlue: TypeError: x")
	case "micro":
		fmt.Println("a  1  6.0")
	}
	os.Exit(0)
}

// A run that fails, or ends with 0 short of its total, is not a figure of the
// tables, which say so, and an engine without a runner is named with it.
func TestFailedRunsAreLeftOut(t *testing.T) {
	// Serial: the environment is the process's, which the runner inherits.
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range []struct{ runner, suite, want string }{
		{"good", "v8", ""},
		{"throws", "v8", "exit status 1: v8bench: DeltaBlue: TypeError: x"},
		{"short", "v8", "it printed no total"},
		{"silent", "v8", "it printed no figure"},
		{"score", "score", "it printed no total"},
		{"micro", "micro", ""},
	} {
		t.Setenv("MATRIX_FAKE_RUNNER", c.runner)
		err := runOne(self, nil, c.suite, filepath.Join(dir, fmt.Sprintf("gq-%s-%d.txt", c.suite, i)), nil)
		if got := fmt.Sprint(err); err == nil && c.want != "" || err != nil && got != c.want {
			t.Errorf("%s: %v, want %q", c.runner, err, c.want)
		}
	}
	out, err := render(dir, 12)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "| **TOTAL** | **10.0** |") || strings.Contains(out, "scores") {
		t.Errorf("the tables are not of the good run alone:\n%s", out)
	}
	const failed = "these runs failed: gq-score-4.failed.txt, gq-v8-1.failed.txt, gq-v8-2.failed.txt, gq-v8-3.failed.txt"
	if err := leftOut(dir, nil); fmt.Sprint(err) != "the tables are not whole: "+failed {
		t.Errorf("leftOut: %v", err)
	}
	if err := leftOut(dir, []string{"goja"}); fmt.Sprint(err) != "the tables are not whole: the runner did not build of goja; "+failed {
		t.Errorf("leftOut with an engine unbuilt: %v", err)
	}
	if err := leftOut(t.TempDir(), nil); err != nil {
		t.Errorf("leftOut of nothing left out: %v", err)
	}
	// A later matrix into the same directory would count these runs in.
	if runs, err := keptRuns(dir); err != nil || len(runs) != 6 {
		t.Errorf("keptRuns: %v, %v, want the 6", runs, err)
	}
	if runs, err := keptRuns(filepath.Join(dir, "none")); err != nil || len(runs) != 0 {
		t.Errorf("keptRuns of no directory: %v, %v", runs, err)
	}
}

func TestSuiteList(t *testing.T) {
	t.Parallel()
	if got, err := suiteList("-suites", "v8, micro"); err != nil || strings.Join(got, ",") != "v8,micro" {
		t.Errorf("%v, %v", got, err)
	}
	if _, err := suiteList("-suites", "v8,octan"); fmt.Sprint(err) != `-suites: no suite "octan"` {
		t.Errorf("a suite there is none of: %v", err)
	}
}

// Micro-benchmarks that one side alone ran are named, and no table is made
// without both sides.
func TestRenderMicroOfOneSide(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	has := func(want string) {
		t.Helper()
		if out, err := render(dir, 12); err != nil || !strings.Contains(out, want) || strings.Contains(out, "NaN") {
			t.Errorf("%v, no %q in\n%s", err, want, out)
		}
	}
	write("gq-micro-0.txt", "a  1  6.0\nb  1  2.0\n")
	has("No table: it compares go-quickjs without the JIT with QuickJS")
	write("qjs-micro-0.txt", "c  1  2.5\n")
	has("No table: go-quickjs and QuickJS ran no test in common.")
	write("qjs-micro-1.txt", "a  1  3.0\n")
	has("Over 1 tests go-quickjs takes 2.00 times")
	has("Not compared, since only one of the two ran them: `b`, `c`.")
}

// The runners' outputs read as their figures: a fixed run's milliseconds,
// a micro-benchmark's nanoseconds, the suite's scores and composite.
func TestFigures(t *testing.T) {
	names, vals := figures(`go-quickjs, fixed
Richards           14.0 ms        0.2 MB        1835 allocs
DeltaBlue          24.0 ms        1.4 MB       11172 allocs
TOTAL            1587.3 ms      373.3 MB     2929726 allocs
peak heap 167.7 MB, live after GC 9.3 MB`, "v8")
	if strings.Join(names, ",") != "Richards,DeltaBlue,TOTAL" || vals["DeltaBlue"] != 24 || vals["TOTAL"] != 1587.3 {
		t.Errorf("fixed: %v %v", names, vals)
	}
	names, vals = figures(`qjs.exe, micro
TEST                             N   TIME (ns)
empty_loop                33554432       5.349
func_call                  2097152      30.730
TOTAL            2522.1 ms`, "micro")
	if strings.Join(names, ",") != "empty_loop,func_call" || vals["func_call"] != 30.73 {
		t.Errorf("micro: %v %v", names, vals)
	}
	names, vals = figures(`Richards: 794
DeltaBlue: 790
----
Score (version 7): 1543`, "score")
	if strings.Join(names, ",") != "Richards,DeltaBlue,TOTAL" || vals["TOTAL"] != 1543 {
		t.Errorf("score: %v %v", names, vals)
	}
}

// The tables of a directory's runs: each benchmark's median over the runs,
// each go-quickjs column over QuickJS's, the micro-benchmarks' fastest and
// largest gaps.
func TestRender(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for i, v := range []string{"10.0", "30.0", "20.0"} {
		write("gq-v8-"+string(rune('0'+i))+".txt", "Richards  "+v+" ms\nTOTAL  "+v+" ms\n")
		write("qjs-v8-"+string(rune('0'+i))+".txt", "Richards  40.0 ms\nTOTAL  40.0 ms\n")
	}
	write("gq-micro-0.txt", "a  1  6.0\nb  1  2.0\n")
	write("gq-micro-1.txt", "a  1  5.0\nb  1  3.0\n")
	write("qjs-micro-0.txt", "a  1  2.5\nb  1  4.0\n")
	write("gq-score-0.txt", "Richards: 794\nScore (version 7): 1543\n")
	out, err := render(dir, 12)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"| Richards | 20.0 | 40.0 | 0.50x |",
		"| **TOTAL** | **20.0** | **40.0** | **0.50x** |",
		"| `a` | 5.00 ns | 2.50 ns | 2.00x |",
		"| `b` | 2.00 ns | 4.00 ns | 0.50x |",
		"takes 1.00 times QuickJS's time",
		"| **Composite** | 1,543 |",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if _, err := render(t.TempDir(), 12); err == nil {
		t.Error("an empty directory rendered")
	}
}

func TestGrouped(t *testing.T) {
	for v, want := range map[float64]string{7: "7", 999.6: "1,000", 1234567: "1,234,567"} {
		if got := grouped(v); got != want {
			t.Errorf("grouped(%v) = %s, want %s", v, got, want)
		}
	}
}

func TestRenderJITBackground(t *testing.T) {
	dir := t.TempDir()
	for name, output := range map[string]string{
		"gq-score-0.txt":      "Richards: 100\nScore (version 7): 200\n",
		"gqjit-score-0.txt":   "Richards: 300\nScore (version 7): 400\n",
		"gqjitbg-score-0.txt": "Richards: 500\nScore (version 7): 600\n",
		"gqjitbg-v8-0.txt":    "Richards  20.0 ms\nTOTAL  20.0 ms\n",
		"qjs-v8-0.txt":        "Richards  40.0 ms\nTOTAL  40.0 ms\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(output), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, err := render(dir, 12)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"| Benchmark | go-quickjs | go-quickjs JIT | go-quickjs JIT background |",
		"| Richards | 100 | 300 | 500 |",
		"| **Composite** | 200 | 400 | 600 |",
		"| Benchmark | go-quickjs JIT background | QuickJS | go-quickjs JIT background / QuickJS |",
		"| Richards | 20.0 | 40.0 | 0.50x |",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
}

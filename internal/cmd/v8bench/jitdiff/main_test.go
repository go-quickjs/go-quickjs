package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// baseRun and tipRun are a benchmark's output in -jitreport's form with
// V8BENCH_JITREPORTALL set, and tier traces: at the tip a constructor is
// refused and its constructions are calls of Go, a callee is no longer
// compiled, a function is slow, the built-ins' frames put off are made
// at every call, and the code above two functions grew by ten lines.
const baseRun = `go-quickjs, awfy, fixed
Json              312.2 ms     312.4 cpu       65.4 MB      768180 allocs
  jit tier: 31 compiles: callee 21 first 10
  jit tier: 0 deoptimizations, 0 of code younger than 600 invocations:
  jit: 31 compiled, 10 compiled again, 6264 entries, 0 guard failures, 21 exits to Go, 17 finished in the interpreter
  jit: 14 callees inlined, 220 instructions of them
  jit: 0 deoptimizations at sites past their bound
  jit: 0 codes let go of but in use, 0 KiB, 12 KiB at most
  jit: register host exits: new_w 17 get_prop 1
  jit: register calls of Go: new_w->function 6; call_method_w->function 1702;
  jit: register calls of Go from native callees 17999, levels found 18062, put off 0, made for a read 0 times
  jit: built-ins' frames put off 5000, made for a read 12
  jit: register runs ended in the interpreter: inlined callee left at set_prop in append 17;
    native      2582967 native          0 not entered        2 exits          0 go calls  awfy.js:3329 read [reg]
    native        70995 native          0 not entered        0 exits          3 go calls  awfy.js:3266 readNumber [reg]
    native        70995 native          0 not entered        0 exits          0 go calls  awfy.js:3003 JsonNumber [reg]
    native          541 native          0 not entered        0 exits          0 go calls  awfy.js:2912 JsonValue [reg]
TOTAL             317.7 ms     321.3 cpu       72.4 MB      781770 allocs
`

const baseTier = "C\tread awfy.js:3329\tfirst\t22\t1053\t0\t0\t0\t0\n" +
	"C\treadNumber awfy.js:3266\tfirst\t22\t1053\t0\t0\t0\t0\n" +
	"C\tJsonNumber awfy.js:3003\tcallee\t22\t1053\t0\t0\t0\t0\n" +
	"C\tJsonValue awfy.js:2912\tcallee\t22\t1053\t0\t0\t0\t0\n"

const tipRun = `go-quickjs, awfy, fixed
Json              312.2 ms     312.4 cpu       65.4 MB      768180 allocs
  jit tier: 21 compiles: callee 10 first 11
  jit tier: 3 deoptimizations, 1 of code younger than 600 invocations: write/unfed 3
  jit: 21 compiled, 8 compiled again, 9572 entries, 3 guard failures, 37 exits to Go, 37 finished in the interpreter
  jit: 54 callees inlined, 2600 instructions of them
  jit: 1 deoptimizations at sites past their bound
  jit: 3 codes let go of but in use, 30 KiB, 9000 KiB at most
  jit: register host exits: call_method_w 18 new_w 17 get_prop 1
  jit: register calls of Go: new_w->function 276526; call_method_w->function 1702;
  jit: register calls of Go from native callees 279278, levels found 279352, put off 0, made for a read 0 times
  jit: built-ins' frames put off 5000, made for a read 5000
  jit: register runs ended in the interpreter: inlined callee left at set_prop in append 35;
    native      2582967 native          0 not entered        2 exits          0 go calls  awfy.js:3339 read [reg]
    native        70995 native          0 not entered        0 exits      71061 go calls  awfy.js:3276 readNumber [reg]
    slow           1152 native     276335 not entered        0 exits          0 go calls  awfy.js:2912 JsonValue [reg]
    refused  awfy.js:83 Vector [reg]: jit: host operations without native loop or array work
TOTAL             317.7 ms     321.3 cpu       72.4 MB      781770 allocs
`

const tipTier = "C\tread awfy.js:3339\tfirst\t22\t1053\t0\t0\t0\t0\n" +
	"C\treadNumber awfy.js:3276\tfirst\t22\t1053\t0\t0\t0\t0\n" +
	"C\tJsonValue awfy.js:2912\tcallee\t22\t1053\t0\t0\t0\t0\n"

func write(t *testing.T, path, txt, tier string) {
	t.Helper()
	if err := os.WriteFile(path+".txt", []byte(txt), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".tier", []byte(tier), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFlags(t *testing.T) {
	dir := t.TempDir()
	b := bench{"awfy", "Json"}
	write(t, filepath.Join(dir, "base"), baseRun, baseTier)
	write(t, filepath.Join(dir, "tip"), tipRun, tipTier)
	base, tip := parseFile(b, filepath.Join(dir, "base")), parseFile(b, filepath.Join(dir, "tip"))
	for _, r := range []*report{base, tip} {
		if len(r.problems) != 0 || r.truncated || r.missing {
			t.Fatalf("report: problems %q, truncated %v, missing %v", r.problems, r.truncated, r.missing)
		}
	}
	align(base, tip)
	if base.compiled["awfy.js:3339 read"] != 1 || base.compiled["awfy.js:3329 read"] != 0 {
		t.Errorf("read not moved to the tip's line: %v", base.compiled)
	}
	var got []string
	for _, f := range flags(b, base, tip) {
		got = append(got, f.kind+": "+f.what+": "+f.base+" -> "+f.tip)
	}
	want := []string{
		"newly slow: awfy.js:2912 JsonValue: compiled 1x (callee 1), native 541 native -> slow, 1152 native, 276335 not entered",
		"never compiled at tip: awfy.js:3003 JsonNumber: compiled 1x (callee 1), native 70995 native -> not in the tip's report",
		"Go call: new_w->function: 6 -> 276526 (46087.7x)",
		"total: calls of Go from native callees: 17999 -> 279278 (15.5x)",
		"total: levels found: 18062 -> 279352 (15.5x)",
		"total: built-ins' frames made for a read: 12 -> 5000 (416.7x)",
		"total: KiB of code let go of but in use, at most: 12 -> 9000 (750.0x)",
		"deopts: deoptimizations at sites past their bound: 0 -> 1",
		"slow: slow functions, their entries not entered: 0, 0 -> 1, 276335",
		"slow entries: awfy.js:2912 JsonValue: 0 -> 276335 (new)",
		"function's Go calls: awfy.js:3276 readNumber: 3 -> 71061 (23687.0x)",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("flags:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	ch := strings.Join(changes(base, tip), "\n")
	for _, s := range []string{"compiles: callee 21→10, first 10→11", "deopts: write/unfed 0→3"} {
		if !strings.Contains(ch, s) {
			t.Errorf("changes lack %q:\n%s", s, ch)
		}
	}
}

// A run with an error, or without its benchmark's line, is a problem.
func TestProblems(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "run")
	write(t, path, "go-quickjs, awfy, fixed\nv8bench: Json: Error: wrong answer\n", "")
	r := parseFile(bench{"awfy", "Json"}, path)
	if len(r.problems) != 3 {
		t.Errorf("problems %q, want the error, the missing line and the missing TOTAL", r.problems)
	}
}

// A micro-benchmark a build does not have is absent, not a problem.
func TestMicroAbsent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "run")
	write(t, path, "go-quickjs, micro\nTEST                             N   TIME (ns)\nTOTAL  1.0 ms  1.0 cpu  0.1 MB  10 allocs\n", "")
	r := parseFile(bench{"micro", "typed_read_mixed"}, path)
	if !r.missing || len(r.problems) != 0 {
		t.Errorf("missing %v, problems %q", r.missing, r.problems)
	}
}

// Compiles that crashed (-jitreport's CRASHED) are counted, each a
// problem, which the run fails on whatever the base did.
func TestCrashes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "run")
	write(t, path, "go-quickjs, awfy, fixed\nJson              312.2 ms     312.4 cpu       65.4 MB      768180 allocs\n  CRASHED: 2 compiles\n"+
		"    crashed  optimizing awfy.js:83 Vector [reg]: runtime error: invalid memory address or nil pointer dereference\n"+
		"    crashed  baseline (no function): index out of range\nTOTAL  1.0 ms  1.0 cpu  0.1 MB  10 allocs\n", "")
	r := parseFile(bench{"awfy", "Json"}, path)
	if r.crashes != 2 || len(r.problems) != 2 || !strings.HasPrefix(r.problems[0], "crashed: optimizing awfy.js:83") {
		t.Errorf("crashes %d, problems %q", r.crashes, r.problems)
	}
}

// The runs' seed is v8bench's argument and the table's line, 0 is none, and
// runs that resume others keep theirs.
func TestRandomSeed(t *testing.T) {
	t.Parallel()
	if got := strings.Join(seedArgs(5), " "); got != "-randomseed 5" {
		t.Errorf("arguments of seed 5: %q", got)
	}
	if got := seedArgs(0); got != nil {
		t.Errorf("arguments of seed 0: %q", got)
	}
	if *seedFlag != 1 {
		t.Errorf("the default seed is %d, want 1", *seedFlag)
	}
	dir := t.TempDir()
	line := func(want string) {
		t.Helper()
		if got := seedLine(dir); got != want {
			t.Errorf("line %q, want %q", got, want)
		}
	}
	line("Math.random: the runs' seed was not recorded.")
	old := t.TempDir()
	if err := os.Mkdir(filepath.Join(old, "base"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := keepSeed(old, 1, true); err == nil || !strings.HasSuffix(err.Error(), "had an unrecorded one") {
		t.Errorf("resuming runs of no recorded seed: %v", err)
	}
	for _, c := range []struct {
		seed   int64
		resume bool
		err    string
		line   string
	}{
		{1, false, "", "Math.random: seed 1 in every run (-randomseed)."},
		{1, true, "", "Math.random: seed 1 in every run (-randomseed)."},
		{0, true, "-resume with -randomseed 0: the runs in " + dir + " had 1", "Math.random: seed 1 in every run (-randomseed)."},
		{0, false, "", "Math.random: no seed (-randomseed 0); what it steers differs from run to run."},
	} {
		got := ""
		if err := keepSeed(dir, c.seed, c.resume); err != nil {
			got = err.Error()
		}
		if got != c.err {
			t.Errorf("seed %d, resume %v: error %q, want %q", c.seed, c.resume, got, c.err)
		}
		line(c.line)
	}
}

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

// spotRun and backgroundRun are one binary's output in -modes' two modes: in
// the background a reason calls are refused for that the spot has not, in a
// function both compiled; one by design; one in a function that the
// background alone compiled; a function that inlines less; and a compile
// built again.
const spotRun = `go-quickjs, octane, fixed
RayTrace           24.9 ms      25.4 cpu        8.3 MB       31135 allocs
  jit tier: the runtime goroutine's part: 16 compiles on the spot 3.6 ms (511 us each); in the background 0 prepared 0.0 ms (0 us each), 0 installed 0.0 ms (0 us each), 0 taken back 0.0 ms, 0 derived there when thrown away
  jit tier: 0 background compiles built again on the goroutine: asked what their snapshot was not
  jit: 16 compiled, 0 compiled again, 6264 entries, 0 guard failures, 21 exits to Go, 17 finished in the interpreter
  jit: 112 callees inlined, 4314 instructions of them
  jit: inline refusals: size budget 6; frame's slots 9;
  jit: inline refusals by function: size budget in raytrace.js:709 rayTrace 6; frame's slots in raytrace.js:709 rayTrace 9;
TOTAL              30.0 ms      30.3 cpu        9.4 MB       35130 allocs
heap: 0 minor and 0 major collections, gaps filled after 0; 0.0 MB of lines in use, 0.0 MB live at the last major, 9.2 MB committed
`

const backgroundRun = `go-quickjs, octane, fixed
RayTrace           24.9 ms      25.4 cpu        8.3 MB       31135 allocs
  jit tier: the runtime goroutine's part: 0 compiles on the spot 0.0 ms (0 us each); in the background 21 prepared 5.6 ms (804 us each), 21 installed 0.0 ms (0 us each), 0 taken back 0.0 ms, 0 derived there when thrown away
  jit tier: 3 callees not inlined: not gathered
  jit tier: 1 background compiles built again on the goroutine: asked what their snapshot was not: Operands in raytrace.js:709 rayTrace 1
  jit: 21 compiled, 0 compiled again, 6264 entries, 0 guard failures, 21 exits to Go, 17 finished in the interpreter
  jit: 62 callees inlined, 3142 instructions of them
  jit: inline refusals: size budget 12; its calls not made 18; callee's feedback not made 2; loop too large 1; several functions: not made past them 1;
  jit: inline refusals by function: size budget in raytrace.js:709 rayTrace 12; its calls not made in raytrace.js:709 rayTrace 11; its calls not made in raytrace.js:426 intersect 7; callee's feedback not made in raytrace.js:709 rayTrace 2; loop too large in raytrace.js:35 (anonymous) 1; several functions: not made past them in raytrace.js:709 rayTrace 1;
TOTAL              30.0 ms      30.3 cpu        9.4 MB       35130 allocs
heap: 0 minor and 0 major collections, gaps filled after 0; 0.0 MB of lines in use, 0.0 MB live at the last major, 13.2 MB committed
`

// What -modes flags of two such runs, each with its cause where it has one
// by design; and nothing of two runs of one mode.
func TestModeFlags(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	b := bench{"octane", "RayTrace"}
	write(t, filepath.Join(dir, "spot"), spotRun, "C\trayTrace raytrace.js:709\tfirst\t22\t1053\t0\t0\t0\t0\t90\n"+
		"C\trayTrace raytrace.js:709\tagain\t22\t1053\t0\t0\t0\t0\t1241\nC\tintersect raytrace.js:426\tcallee\t22\t1053\t0\t0\t0\t0\t355\n")
	write(t, filepath.Join(dir, "bg"), backgroundRun, "C\trayTrace raytrace.js:709\tfirst\t22\t1053\t0\t0\t0\t0\t946\n"+
		"C\tintersect raytrace.js:426\tcallee\t22\t1053\t0\t0\t0\t0\t350\nC\t(anonymous) raytrace.js:35\tfirst\t22\t1053\t0\t0\t0\t0\t30\n")
	spot, bg := parseFile(b, filepath.Join(dir, "spot")), parseFile(b, filepath.Join(dir, "bg"))
	for _, r := range []*report{spot, bg} {
		if len(r.problems) != 0 || r.missing {
			t.Fatalf("report: problems %q, missing %v", r.problems, r.missing)
		}
	}
	var got []string
	for _, f := range modeFlags(b, spot, bg) {
		got = append(got, f.kind+": "+f.what+": "+f.base+" -> "+f.tip+" ["+f.known+"]")
	}
	want := []string{
		"refused in one mode only: callee's feedback not made: 0 -> 2 (in raytrace.js:709 rayTrace 2) [the walk's budget ran out]",
		"refused in one mode only: frame's slots: 9 (in raytrace.js:709 rayTrace 9) -> 0 []",
		"refused in one mode only: its calls not made: 0 -> 18 (in raytrace.js:709 rayTrace 11, raytrace.js:426 intersect 7) []",
		"refused in one mode only: loop too large: 0 -> 1 (in raytrace.js:35 (anonymous) 1) [in functions that mode alone compiled]",
		"refused in one mode only: several functions: not made past them: 0 -> 1 (in raytrace.js:709 rayTrace 1) [a callee of theirs not gathered, the walk's budget ran out]",
		"refused: size budget: 6 -> 12 (2.0x) []",
		"inlined, bytes of the last code: raytrace.js:709 rayTrace: 1241 -> 946 (-24%) []",
		"allocated: kB the heap took: 9200 -> 13200 (+43%) []",
		"missed: background compiles built again on the goroutine: 0 -> 1 (Operands in raytrace.js:709 rayTrace 1) []",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("flags:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if rows := modeFlags(b, spot, spot); len(rows) != 0 {
		t.Errorf("a run against itself: %v", rows)
	}
	if ps := modeProblems(spot, bg); len(ps) != 0 {
		t.Errorf("problems of the two modes: %q", ps)
	}
	if ps := modeProblems(bg, spot); len(ps) != 2 {
		t.Errorf("problems of the modes the wrong way round: %q, want two", ps)
	}
	totals := modeTotals{}
	totals.add(b, spot, bg)
	var w strings.Builder
	totals.write(&w)
	if want := "| octane | 16 → 21 (+31.2%) | 1596 → 1296 (-18.8%) | 112 → 62 (-44.6%) |"; !strings.Contains(w.String(), want) {
		t.Errorf("sums:\n%s\nwant a line of %s", w.String(), want)
	}
}

// A run of -modes in the background has every compile there, installed at
// the next check, and none of either is made twice; the table says how the
// background was scheduled.
func TestModeArgs(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		background, held bool
		stress, want     string
	}{
		{false, true, "background=1", "-jitonce;"},
		{true, true, "background=1", "-jitonce -jitbackground;QJS_JIT_STRESS=background=1"},
		{true, false, "none", "-jitbackground;"},
	} {
		args, env := modeArgs(c.background, c.held, c.stress)
		if got := strings.Join(args, " ") + ";" + strings.Join(env, " "); got != c.want {
			t.Errorf("background %v, held %v, stress %s: %q, want %q", c.background, c.held, c.stress, got, c.want)
		}
	}
	if *stressFlag != "background=1" {
		t.Errorf("the default stress is %q, want background=1", *stressFlag)
	}
	dir := t.TempDir()
	if got := stressLine(dir); got != "The background's setting was not recorded." {
		t.Errorf("no setting kept: %q", got)
	}
	for stress, want := range map[string]string{"none": "The background: real workers (-stress none).", "background=1": "The background: QJS_JIT_STRESS=background=1 (-stress)."} {
		if err := keepStress(dir, stress); err != nil {
			t.Fatal(err)
		}
		if got := stressLine(dir); !strings.HasPrefix(got, want) {
			t.Errorf("setting %s: %q, want %q first", stress, got, want)
		}
	}
}

// -args "-jitbackground" beside -jitheld is refused, whose runs would all compile on
// the spot, but not with -jitonce, without -jitheld or for the other arguments.
func TestArgsInBackground(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		held    bool
		args    string
		refused bool
	}{
		{true, "", false},
		{true, "-jitnobaseline -jitmem 8", false},
		{true, "-jitbackground", true},
		{true, "-jitmem 8 --jitbackground=true", true},
		{true, "-jitbackground=false", false},
		{true, "-jitonce -jitbackground", false},
		{true, "-jitonce=false -jitbackground", true},
		{false, "-jitbackground", false},
	} {
		if err := argsInBackground(c.held, strings.Fields(c.args)); (err != nil) != c.refused {
			t.Errorf("held %v, -args %q: %v, want it refused: %v", c.held, c.args, err, c.refused)
		}
	}
}

// A build that says it has no test of the name does not have it: absent, as one that runs
// nothing and ends well.
func TestMicroSaidAbsent(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run")
	write(t, path, "v8bench: -suite: no test \"typed_read_mixed\"\n\njitdiff: exit: exit status 1\n\njitdiff: run by the start of its name\n", "")
	r := parseFile(bench{"micro", "typed_read_mixed"}, path)
	if !r.missing || len(r.problems) != 0 {
		t.Errorf("missing %v, problems %q", r.missing, r.problems)
	}
}

// What fails the runs, whatever the flags: a crash, an error that a run printed or came
// to, and a table of nothing.
func TestOutcomeFails(t *testing.T) {
	// Serial: it sets what the command line sets.
	defer func(out, suites, only string) { *outFlag, *suitesFlag, *onlyFlag = out, suites, only }(*outFlag, *suitesFlag, *onlyFlag)
	*suitesFlag, *onlyFlag = "awfy", ""
	for _, c := range []struct{ name, base, tip, want string }{
		{"in order", baseRun, tipRun, ""},
		{"the tip's answer is wrong", baseRun, "go-quickjs, awfy, fixed\nv8bench: Json: Error: wrong answer\n\njitdiff: exit: exit status 1\n", "errors or failures of the runs"},
		{"the base's run died", "go-quickjs, awfy, fixed\n", tipRun, "errors or failures of the runs"},
		{"a compile crashed", baseRun, strings.Replace(tipRun, "TOTAL ", "  CRASHED: 2 compiles\nTOTAL ", 1), "2 compiles crashed"},
		{"no runs", "", "", "no benchmark was compared"},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: as the test it is of.
			*outFlag = t.TempDir()
			for label, run := range map[string]string{"base": c.base, "tip": c.tip} {
				if err := os.MkdirAll(filepath.Join(*outFlag, label, "awfy"), 0o755); err != nil {
					t.Fatal(err)
				}
				if run != "" {
					write(t, filepath.Join(*outFlag, label, "awfy", "Json"), run, baseTier)
				}
			}
			var b strings.Builder
			got := table(&b).fails()
			if (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
				t.Errorf("fails for %q, want %q:\n%s", got, c.want, &b)
			}
		})
	}
}

// Command jitdiff compares what the JIT did at two builds, by counts, not
// time: it runs every benchmark of the suites -- the V8 suite, Octane, Are
// We Fast Yet, the micro-benchmarks, ssr and Web Tooling -- in a process of its own,
// with -jit -jitreport -jittier, on a v8bench binary of each build, and
// prints the differences AGENTS.md says a JIT change accounts for:
//
//   - a function compiled at the base and refused, or never compiled, at
//     the change, and one whose code ran natively at the base and is slow
//     or invalidated at the change;
//   - a kind of host exit or call of Go from native code that grew more
//     than twofold, and the calls of Go from native callees;
//   - any deoptimization at a site past its bound that the base had not,
//     one compiled again for nothing each time;
//   - more than twice the runs finished in the interpreter, or the entries
//     of functions judged slow, or the learned calls' entries pruned, or
//     the levels Go found, or the frames put off that were made for a
//     read, the native levels' and the built-ins';
//   - the compiles and deoptimizations by reason, and the JIT's counters,
//     each changed one listed.
//
// Each benchmark's answer is checked as it runs: a run that exits with an
// error, prints one, or does not print its benchmark's line is reported
// first, as a failure, as is one whose report counts reads of native calls'
// contexts that named no code of theirs (a breach, which holds all code).
//
//	go build -tags quickjs_jit -o base.exe ./internal/cmd/v8bench   # at the base
//	go build -tags quickjs_jit -o tip.exe ./internal/cmd/v8bench    # at the change
//	go run ./internal/cmd/v8bench/jitdiff -base base.exe -tip tip.exe -out /tmp/jd
//
// -base and -tip each take a binary or a revision, which jitdiff checks out
// in a worktree of its own under -out and builds as the placements tool does
// (CGO_ENABLED=0, -buildvcs=false, -tags quickjs_jit). The runs go to
// -out/<label>/<suite>/<benchmark>.txt with the tier trace beside them
// (.tier), the table to -out/flags.md and stdout. `jitdiff -diff` makes the
// table again from runs kept in -out, and -resume runs only what is not
// there yet.
//
// -suites picks the suites (v8,octane,awfy,micro,ssr,webtooling by default), -only
// benchmarks by name. The suites' directories are -v8, -octane, -awfy,
// -ssr and -webtooling; a build whose v8bench has no Web Tooling fails
// its runs, which are listed as failures: leave the suite out for one. The micro-benchmarks' names are read from -micro, the
// internal/v8bench/micro.go of a checkout (the tip's where -tip is a
// revision), and a test the other build does not have is said to be absent.
//
// A run is made with -n 1 and -jitheld, which holds the JIT's clocks and
// turns the collector off, and with v8bench's -randomseed, which has
// Math.random give every run of both builds the same numbers, so that two
// runs of one build compile the same. -randomseed N takes another seed than
// 1, and -randomseed 0 none, for a build whose v8bench does not know the
// flag; the table says which seed its runs had. What the clock steers still
// differs: the benchmarks of -repeat (Crypto, Typescript and the
// micro-benchmarks by default) are run a second time on each build, and a
// flag that the two runs of one build show as well is marked noise.
//
// -modes takes -tip alone and compares its compiles made on the spot, the
// table's base, with those made in the background, its tip: what is inlined,
// what is refused and why, what the heap collects, and the compiles that
// asked what their snapshot was not asked (modes.go). Each is flagged, as a
// function inlined in one mode only is slow in the other whatever both cost
// at the base; a reason that one mode alone can have is known by name:
//
//	go run ./internal/cmd/v8bench/jitdiff -modes -tip tip.exe -out /tmp/jm
//
// The flags are for who reads the table: jitdiff ends with 0 whatever they are.
// It ends with 1 where a compile crashed, a run failed, printed an error or
// answered wrong, on either build, or no benchmark was compared.
//
// The binaries run with V8BENCH_JITREPORTALL=1, which has -jitreport list
// every function and every kind of exit and call. A binary older than it
// lists the busiest; jitdiff then marks what it cannot see as truncated,
// and a micro-benchmark is run by the start of its name, the tests whose
// names begin with it beside it.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/go-quickjs/go-quickjs/internal/cmd/v8bench/internal/lockbuild"
)

var (
	baseFlag   = flag.String("base", "", "the base: a v8bench binary built with -tags quickjs_jit, or a revision to build")
	tipFlag    = flag.String("tip", "", "the change: a v8bench binary or a revision")
	outFlag    = flag.String("out", "", "the directory the runs, the builds and flags.md go to")
	suitesFlag = flag.String("suites", "v8,octane,awfy,micro,ssr,webtooling", "the suites to run")
	onlyFlag   = flag.String("only", "", "comma-separated benchmarks (micro-benchmarks' names) to run alone, all by default")
	repeatFlag = flag.String("repeat", "Crypto,Typescript,micro", "benchmarks (or whole suites) run twice on each build, to tell noise from the change")
	v8Flag     = flag.String("v8", "/tmp/v8-v7", "the V8 suite's directory")
	octFlag    = flag.String("octane", "/tmp/octane", "Octane's directory")
	awfyFlag   = flag.String("awfy", "/tmp/awfy", "Are We Fast Yet's directory")
	ssrFlag    = flag.String("ssr", "/tmp/ssr", "ssr's directory")
	wtFlag     = flag.String("webtooling", "/tmp/webtooling", "Web Tooling's directory, with the cli.js internal/cmd/v8bench/webtooling builds")
	microFlag  = flag.String("micro", "internal/v8bench/micro.go", "the micro.go the micro-benchmarks' names are read from")
	heldFlag   = flag.Bool("held", true, "run with -jitheld")
	forceFlag  = flag.Bool("force", false, "run a -base or -tip binary not built as the layout lock is measured (lockbuild)")
	seedFlag   = flag.Int64("randomseed", 1, "run with v8bench's -randomseed of this seed, the same Math.random in every run; 0 for none")
	diffFlag   = flag.Bool("diff", false, "make the table from the runs in -out, running nothing")
	resumeFlag = flag.Bool("resume", false, "run only the benchmarks -out has no complete run of")
	minFlag    = flag.Uint64("min", 100, "a count is flagged only if it grew by at least this much")
	extraFlag  = flag.String("args", "", "more arguments for v8bench, space-separated")
)

func main() {
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: jitdiff -base BIN|REV -tip BIN|REV -out DIR [flags]\n       jitdiff -modes -tip BIN|REV -out DIR [flags]\n       jitdiff -diff -out DIR\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *outFlag == "" || !*diffFlag && (*tipFlag == "" || (*baseFlag == "") != *modesFlag) {
		flag.Usage()
		os.Exit(2)
	}
	if err := argsInBackground(*heldFlag, strings.Fields(*extraFlag)); err != nil && !*diffFlag {
		fatal(err)
	}
	if err := os.MkdirAll(*outFlag, 0o755); err != nil {
		fatal(err)
	}
	if !*diffFlag {
		if err := keepSeed(*outFlag, *seedFlag, *resumeFlag); err != nil {
			fatal(err)
		}
		if *modesFlag {
			if err := keepStress(*outFlag, *stressFlag); err != nil {
				fatal(err)
			}
		}
		tip := binary("tip", *tipFlag)
		base := tip
		if !*modesFlag {
			base = binary("base", *baseFlag)
		}
		benches := benchmarks()
		for _, b := range benches {
			for _, side := range []struct{ label, bin string }{{"base", base}, {"tip", tip}} {
				runs := 1
				if repeated(b) {
					runs = 2
				}
				for i := 1; i <= runs; i++ {
					run(side.label, side.bin, b, i)
				}
			}
		}
	}
	var buf strings.Builder
	did := table(&buf)
	if err := os.WriteFile(filepath.Join(*outFlag, "flags.md"), []byte(buf.String()), 0o644); err != nil {
		fatal(err)
	}
	fmt.Print(buf.String())
	if why := did.fails(); why != "" {
		fmt.Fprintln(os.Stderr, "jitdiff:", why)
		os.Exit(1)
	}
}

// outcome is what a table's runs came to: how many compiles crashed in them, how many
// failed runs and printed errors it lists, and how many benchmarks it compares.
type outcome struct {
	crashed            uint64
	problems, compared int
}

// fails is why the runs fail whatever the table's flags, which are for who reads them to
// judge, or "": a compile that crashed is a bug whatever the base did, a run that failed
// or answered wrong has compared nothing, and neither has a table of no benchmark.
func (o outcome) fails() string {
	var why []string
	if o.crashed > 0 {
		why = append(why, fmt.Sprintf("%d compiles crashed", o.crashed))
	}
	if o.problems > 0 {
		why = append(why, fmt.Sprintf("%d errors or failures of the runs (the table's \"Runs that failed or printed an error\")", o.problems))
	}
	if o.compared == 0 {
		why = append(why, "no benchmark was compared")
	}
	return strings.Join(why, "; ")
}

// seedArgs are v8bench's arguments for a seed of Math.random, none for 0.
func seedArgs(seed int64) []string {
	if seed == 0 {
		return nil
	}
	return []string{"-randomseed", strconv.FormatInt(seed, 10)}
}

// seedFile is the file of -out that holds the seed its runs had, which a
// table made later (-diff) names and -resume must go on with.
const seedFile = "randomseed.txt"

// keepSeed records the seed of the runs about to be made in dir. Runs that
// resume others must have theirs: numbers drawn at two seeds do not compare.
func keepSeed(dir string, seed int64, resume bool) error {
	path := filepath.Join(dir, seedFile)
	if resume {
		had := "an unrecorded one"
		if b, err := os.ReadFile(path); err == nil {
			had = strings.TrimSpace(string(b))
		} else if _, err := os.Stat(filepath.Join(dir, "base")); err != nil {
			had = "" // no runs yet
		}
		if had != "" && had != strconv.FormatInt(seed, 10) {
			return fmt.Errorf("-resume with -randomseed %d: the runs in %s had %s", seed, dir, had)
		}
	}
	return os.WriteFile(path, []byte(strconv.FormatInt(seed, 10)+"\n"), 0o644)
}

// seedLine is the table's line on the seed of the runs in dir.
func seedLine(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, seedFile))
	switch seed := strings.TrimSpace(string(b)); {
	case err != nil:
		return "Math.random: the runs' seed was not recorded."
	case seed == "0":
		return "Math.random: no seed (-randomseed 0); what it steers differs from run to run."
	default:
		return "Math.random: seed " + seed + " in every run (-randomseed)."
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "jitdiff:", err)
	os.Exit(1)
}

// A bench is one benchmark of a suite.
type bench struct{ suite, name string }

func (b bench) file(label string, run int) string {
	n := b.name
	if run > 1 {
		n += "." + strconv.Itoa(run)
	}
	return filepath.Join(*outFlag, label, b.suite, n)
}

var suiteBenchmarks = map[string][]string{
	"v8":     {"Richards", "DeltaBlue", "Crypto", "RayTrace", "EarleyBoyer", "RegExp", "Splay", "NavierStokes"},
	"octane": {"Richards", "DeltaBlue", "Crypto", "RayTrace", "EarleyBoyer", "RegExp", "Splay", "NavierStokes", "PdfJS", "Mandreel", "Gameboy", "CodeLoad", "Box2D", "zlib", "Typescript"},
	"awfy":   {"DeltaBlue", "Richards", "Json", "CD", "Havlak", "Bounce", "List", "Mandelbrot", "NBody", "Permute", "Queens", "Sieve", "Storage", "Towers"},
	"ssr":    {"FirstRender", "Render"},
	"webtooling": {"acorn", "babel", "babel-minify", "babylon", "buble", "chai", "coffeescript", "espree", "esprima",
		"jshint", "lebab", "postcss", "prepack", "prettier", "source-map", "terser", "typescript", "uglify-js"},
}

func benchmarks() []bench {
	only, left := set(*onlyFlag), set(*onlyFlag)
	var bs []bench
	for _, s := range strings.Split(*suitesFlag, ",") {
		names := suiteBenchmarks[s]
		if s == "micro" {
			names = microNames()
		} else if names == nil {
			fatal(fmt.Errorf("unknown suite %q", s))
		}
		for _, n := range names {
			delete(left, n)
			if len(only) == 0 || only[n] {
				bs = append(bs, bench{s, n})
			}
		}
	}
	if len(left) != 0 {
		fatal(fmt.Errorf("-only: no benchmark of %s is named %s", *suitesFlag, strings.Join(slices.Sorted(maps.Keys(left)), ", ")))
	}
	return bs
}

func set(list string) map[string]bool {
	m := map[string]bool{}
	for _, s := range strings.Split(list, ",") {
		if s != "" {
			m[s] = true
		}
	}
	return m
}

func repeated(b bench) bool {
	r := set(*repeatFlag)
	return r[b.name] || r[b.suite]
}

// microNames are the micro-benchmarks of -micro's microWork, in its order.
func microNames() []string {
	src, err := os.ReadFile(*microFlag)
	if err != nil {
		fatal(fmt.Errorf("the micro-benchmarks' names: %w (set -micro)", err))
	}
	s := string(src)
	start := strings.Index(s, "var microWork = ")
	if start < 0 {
		fatal(fmt.Errorf("%s: no microWork", *microFlag))
	}
	s = s[start:]
	if end := strings.Index(s, "\n}\n"); end >= 0 {
		s = s[:end]
	}
	var names []string
	for _, m := range regexp.MustCompile(`\{"(\w+)", \d+\}`).FindAllStringSubmatch(s, -1) {
		names = append(names, m[1])
	}
	return names
}

// binary is the v8bench binary of a side: arg itself where it is a file, or
// arg built as a revision, in a worktree under -out.
func binary(label, arg string) string {
	if st, err := os.Stat(arg); err == nil && !st.IsDir() {
		abs, _ := filepath.Abs(arg)
		if err := lockbuild.Check(abs, *forceFlag); err != nil {
			fatal(err)
		}
		return abs
	}
	bin, _ := filepath.Abs(filepath.Join(*outFlag, label+".exe"))
	if *resumeFlag {
		if _, err := os.Stat(bin); err == nil {
			return bin
		}
	}
	wt, _ := filepath.Abs(filepath.Join(*outFlag, "wt-"+label))
	git := func(args ...string) {
		c := exec.Command("git", args...)
		c.Stdout, c.Stderr = os.Stderr, os.Stderr
		if err := c.Run(); err != nil {
			fatal(fmt.Errorf("git %s: %w", strings.Join(args, " "), err))
		}
	}
	git("worktree", "add", "--detach", wt, arg)
	defer git("worktree", "remove", "--force", wt)
	fmt.Fprintf(os.Stderr, "jitdiff: building %s at %s\n", label, arg)
	c := exec.Command("go", slices.Concat([]string{"build"}, lockbuild.Args, []string{"-tags", "quickjs_jit", "-o", bin, "./internal/cmd/v8bench"})...)
	c.Dir = wt
	c.Env = append(os.Environ(), lockbuild.Env...)
	c.Stdout, c.Stderr = os.Stderr, os.Stderr
	if err := c.Run(); err != nil {
		fatal(fmt.Errorf("building %s: %w", arg, err))
	}
	if label == "tip" && *microFlag == "internal/v8bench/micro.go" {
		// The tip's micro-benchmarks, read before the worktree goes.
		if src, err := os.ReadFile(filepath.Join(wt, "internal/v8bench/micro.go")); err == nil {
			keep := filepath.Join(*outFlag, "micro.go.txt")
			os.WriteFile(keep, src, 0o644)
			*microFlag = keep
		}
	}
	return bin
}

// argsInBackground is what is wrong with -args for runs with -jitheld, which every
// run has but for -held=false: with -jitbackground alone none of them would compile in
// the background, and v8bench refuses each.
func argsInBackground(held bool, args []string) error {
	given := func(name string) bool {
		on := false
		for _, a := range args {
			switch strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-") {
			case name, name + "=true":
				on = true
			case name + "=false":
				on = false
			}
		}
		return on
	}
	if held && given("jitbackground") && !given("jitonce") {
		return errors.New(`-args "-jitbackground" has no effect beside the runs' -jitheld, which makes each compile a second time and so all of them on the spot: give -args "-jitonce -jitbackground", whose compiles come at other moments in each run and with them most flags, or compare one build's two modes with -modes`)
	}
	return nil
}

// run runs one benchmark on a binary, its output to its .txt and its tier
// trace to its .tier.
func run(label, bin string, b bench, i int) {
	out := b.file(label, i)
	if *resumeFlag {
		if txt, err := os.ReadFile(out + ".txt"); err == nil && strings.Contains(string(txt), "\nTOTAL ") {
			return
		}
	}
	os.MkdirAll(filepath.Dir(out), 0o755)
	try := func(suite string) []byte {
		mode := "fixed"
		if b.suite == "micro" {
			mode = "micro"
		}
		args := []string{"-mode", mode, "-n", "1", "-jit", "-jitreport", "-jittier", out + ".tier"}
		if *heldFlag {
			args = append(args, "-jitheld")
		}
		args = append(args, seedArgs(*seedFlag)...)
		var env []string
		if *modesFlag {
			var mode []string
			mode, env = modeArgs(label == "tip", *heldFlag, *stressFlag)
			args = append(args, mode...)
		}
		switch b.suite {
		case "v8":
			args = append(args, "-dir", *v8Flag)
		case "octane":
			args = append(args, "-bench", "octane", "-dir", *octFlag)
		case "awfy":
			args = append(args, "-bench", "awfy", "-dir", *awfyFlag)
		case "ssr":
			args = append(args, "-bench", "ssr", "-dir", *ssrFlag)
		case "webtooling":
			args = append(args, "-bench", "webtooling", "-dir", *wtFlag)
		}
		args = append(args, "-suite", suite)
		args = append(args, strings.Fields(*extraFlag)...)
		c := exec.Command(bin, args...)
		c.Env = append(append(os.Environ(), "V8BENCH_JITREPORTALL=1"), env...)
		o, err := c.CombinedOutput()
		if err != nil {
			o = append(o, fmt.Sprintf("\njitdiff: exit: %v\n", err)...)
		}
		return o
	}
	fmt.Fprintf(os.Stderr, "jitdiff: %s %s/%s run %d\n", label, b.suite, b.name, i)
	var o []byte
	if b.suite == "micro" {
		o = try(b.name + "$")
		if !microRan(o) {
			// A binary from before exact names: the tests whose names begin
			// with this one's run beside it.
			o = append(try(b.name), "\njitdiff: run by the start of its name\n"...)
		}
	} else {
		o = try(b.name)
	}
	if err := os.WriteFile(out+".txt", o, 0o644); err != nil {
		fatal(err)
	}
}

var microLine = regexp.MustCompile(`^(\w+)\s+\d+\s+[-\d.]+$|^(\w+)\s+\d+\s+(Infinity|NaN)$`)

func microRan(o []byte) bool {
	for _, l := range strings.Split(string(o), "\n") {
		if m := microLine.FindStringSubmatch(strings.TrimRight(l, "\r")); m != nil && m[1] != "TEST" {
			return true
		}
	}
	return false
}

// topDeopts is the count of deoptimizations at sites that had used up
// their bound (vm's JITTopDeopts), none in a build that learns from each.
const topDeopts = "deoptimizations at sites past their bound"

// retiredMost is the most the code the cache had let go of but kept, in use,
// held at once in a benchmark: code compiled again and again under one run
// of native code, the old never closed, shows there first.
const retiredMost = "KiB of code let go of but in use, at most"

// unnamedLevels is the count of reads of native calls' contexts that named
// no code of theirs (vm's JITUnnamedLevels), 0 in a run without a breach.
const unnamedLevels = "native calls' contexts that named no code"

// shapeCounters are the counts of objects given a layout of their own that
// -jitreport's shapes line gives, by why (vm.ShapeStats).
var shapeCounters = []string{"layouts of their own: too deep", "layouts of their own: past a fanout", "layouts of their own: dictionaries"}

// liveShapes and liveShapeKiB are the layouts that live at a benchmark's end, and
// what they take, with those of one object (vm's LiveShapes).
const (
	liveShapes   = "layouts that live"
	liveShapeKiB = "KiB of layouts that live"
)

// insideCounters are the counts of the layouts compiled code relied on for
// their objects' values being inside them, and of its properties' cases
// (vm's JITInsideCounts).
var insideCounters = []string{"layouts relied on", "layouts relied on that broke", "property cases without the values' pointer", "property cases with it"}

// A report is what one run's output and tier trace say.
type report struct {
	missing   bool     // no run was made
	problems  []string // errors, wrong answers, the benchmark not run
	crashes   uint64   // compiles that crashed (CRASHED)
	truncated bool     // the binary listed the busiest functions and kinds alone
	grouped   bool     // a micro-benchmark run with those its name begins
	counters  map[string]uint64
	hostExits map[string]uint64
	goCalls   map[string]uint64
	ended     map[string]uint64
	compiles  map[string]uint64 // by reason
	deopts    map[string]uint64 // by reason
	funcs     map[string]*fn
	compiled  map[string]int            // the tier trace's compiles, by function
	why       map[string]map[string]int // and by their reasons
	deopted   map[string]int            // its deoptimizations, by function
	refused   map[string]uint64         // calls not inlined, by reason
	refusedIn map[string]uint64         // and by "reason in function"
	modes     map[string]uint64         // what -modes alone compares
	asked     []string                  // what the compiles built again asked, "question in function n; ..."
	inlined   map[string]uint64         // the bytes the last code of a function inlined
}

type fn struct {
	status, reason                   string
	native, declined, exits, goCalls uint64
	hasGoCalls                       bool
}

var (
	reStats     = regexp.MustCompile(`^  jit: (\d+) compiled, (\d+) compiled again, (\d+) entries, (\d+) guard failures, (\d+) exits to Go, (\d+) finished in the interpreter`)
	reInlined   = regexp.MustCompile(`^  jit: (\d+) callees inlined, (\d+) instructions`)
	reWentOn    = regexp.MustCompile(`, (\d+) went on natively at their loop`)
	reRetired   = regexp.MustCompile(`^  jit: \d+ codes let go of but in use, \d+ KiB, (\d+) KiB at most`)
	reRoom      = regexp.MustCompile(`^  jit: (\d+) dropped to make room, (\d+) compiles refused it; (\d+) flushed unused`)
	reNested    = regexp.MustCompile(`^  jit: register calls of Go from native callees (\d+), levels found (\d+), put off (\d+), made for a read (\d+) times`)
	reBuiltin   = regexp.MustCompile(`^  jit: built-ins' frames put off (\d+), made for a read (\d+)`)
	reLearned   = regexp.MustCompile(`^  jit: register calls of Go of a callee the code had learned (\d+)`)
	rePrunes    = regexp.MustCompile(`^  jit: prunes of learned calls (\d+), entries walked (\d+)`)
	reBridge    = regexp.MustCompile(`^  jit: (\d+) calls entered code by the bridge, (\d+) left to Go for no context free, (\d+) runs Go did not enter`)
	reIn        = regexp.MustCompile(`^  jit: (\d+) calls of code made by the handlers, (\d+) left to Go, (\d+) runs given a native context, (\d+) times Go ran`)
	reInWhy     = regexp.MustCompile(`^  jit: (\d+) calls the handlers may make left to Go: (.*)$`)
	reEntries   = regexp.MustCompile(`^  jit: \d+ entries of optimized code by Go: (.*)$`)
	reTakes     = regexp.MustCompile(`^  jit: levels the bridge entered taken over by Go: (\d+) at a call of Go, (\d+) at an exit(?:; (\d+) runs Go entered driven by the native loop)?`)
	reLoops     = regexp.MustCompile(`^  jit: runs in a native loop of their own, by kind: (.*)$`)
	reUnloop    = regexp.MustCompile(`^  jit: runs Go entered with no loop: (\d+)`)
	reUnwound   = regexp.MustCompile(`^  jit: levels Go unwound run as frames of the native loop: (\d+) finished, (\d+) resumed`)
	reTopDeopts = regexp.MustCompile(`^  jit: (\d+) deoptimizations at sites past their bound`)
	reShapes    = regexp.MustCompile(`^  shapes: .*: (\d+) too deep, (\d+) past a fanout, (\d+) dictionaries(?:.*; (\d+) live, of (\d+) KiB$)?`)
	reInside    = regexp.MustCompile(`^  jit: (\d+) layouts relied on for values inside their objects, (\d+) of them broken; (\d+) cases of properties compiled without the values' pointer, (\d+) with it`)
	reJudged    = regexp.MustCompile(`^  jit: code judged slow: (\d+) times by its stretches, (\d+) by its native callers`)
	reUnnamed   = regexp.MustCompile(`^  jit: native calls' contexts read that named no code of theirs: (\d+)(?:; compiles refused a call whose callee may have no call entry: (\d+))?`)
	reGather    = regexp.MustCompile(`^  jit tier: (\d+) callees not inlined: not gathered`)
	reUsed      = regexp.MustCompile(`^    (\S+)\s+(\d+) native\s+(\d+) not entered\s+(\d+) exits(?:\s+(\d+) go calls)?  (\S+:\d+) (.*)$`)
	reCrashed   = regexp.MustCompile(`^  CRASHED: (\d+) compiles`)
	reCrash     = regexp.MustCompile(`^    crashed  (.*)$`)
	reOther     = regexp.MustCompile(`^    (refused|skipped|invalid|native|slow)\s+(\S+:\d+) (.*?): (.*)$`)
	reMore      = regexp.MustCompile(`^    \.\.\. \d+ more compiled`)
	reTierC     = regexp.MustCompile(`^  jit tier: (\d+) compiles:(.*)$`)
	reTierD     = regexp.MustCompile(`^  jit tier: (\d+) deoptimizations, (\d+) of code younger than \d+ invocations:(.*)$`)
	reBench     = regexp.MustCompile(`^(\S+)\s+[\d.]+ ms\s`)
	reProblem   = regexp.MustCompile(`(?i)incorrect|wrong|error|fail|panic|exception|jitdiff: exit`)
)

// noSuchName begins what a v8bench says of a name of -suite that it has nothing of.
const noSuchName = "v8bench: -suite: no "

// funcKey names a function by where it starts and its name, as both the
// report and the tier trace give it: "script:line name", without the
// report's tier mark ("[reg]").
func funcKey(at, name string) string {
	name = strings.TrimSpace(name)
	if i := strings.LastIndex(name, " ["); i >= 0 && strings.HasSuffix(name, "]") {
		name = name[:i]
	}
	return at + " " + name
}

// pairs parses "a 1 b 2 ..." into a map, a name of several words joined.
func pairs(s string, into map[string]uint64) {
	var name []string
	for _, t := range strings.Fields(s) {
		if n, err := strconv.ParseUint(t, 10, 64); err == nil && len(name) > 0 {
			into[strings.Join(name, " ")] += n
			name = name[:0]
			continue
		}
		name = append(name, t)
	}
}

// semis parses "a b 1; c 2;" into a map.
func semis(s string, into map[string]uint64) {
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		i := strings.LastIndex(part, " ")
		if i < 0 {
			continue
		}
		if n, err := strconv.ParseUint(part[i+1:], 10, 64); err == nil {
			into[part[:i]] += n
		}
	}
}

func parse(b bench, label string, i int) *report { return parseFile(b, b.file(label, i)) }

// parseFile reads the run of b at path: path.txt, its output, and
// path.tier, its tier trace.
func parseFile(b bench, path string) *report {
	r := &report{
		counters: map[string]uint64{}, hostExits: map[string]uint64{}, goCalls: map[string]uint64{},
		ended: map[string]uint64{}, compiles: map[string]uint64{}, deopts: map[string]uint64{},
		funcs: map[string]*fn{}, compiled: map[string]int{}, deopted: map[string]int{},
		why: map[string]map[string]int{}, refused: map[string]uint64{}, refusedIn: map[string]uint64{}, modes: map[string]uint64{},
		inlined: map[string]uint64{},
	}
	txt, err := os.ReadFile(path + ".txt")
	if err != nil {
		r.missing = true
		return r
	}
	ran, total, absent := false, false, false
	for _, l := range strings.Split(string(txt), "\n") {
		l = strings.TrimRight(l, "\r")
		num := func(s string) uint64 { n, _ := strconv.ParseUint(s, 10, 64); return n }
		if r.modeLine(l) {
			continue
		}
		switch m := reStats.FindStringSubmatch(l); {
		case m != nil:
			for j, k := range []string{"compiled", "compiled again", "entries", "guard failures", "exits to Go", "finished in the interpreter"} {
				r.counters[k] += num(m[j+1])
			}
			if w := reWentOn.FindStringSubmatch(l); w != nil {
				r.counters["went on natively at their loop"] += num(w[1])
			}
			continue
		}
		if m := reTopDeopts.FindStringSubmatch(l); m != nil {
			r.counters[topDeopts] += num(m[1])
			continue
		}
		if m := reShapes.FindStringSubmatch(l); m != nil {
			for j, k := range shapeCounters {
				r.counters[k] += num(m[j+1])
			}
			r.counters[liveShapes] = max(r.counters[liveShapes], num(m[4]))
			r.counters[liveShapeKiB] = max(r.counters[liveShapeKiB], num(m[5]))
			continue
		}
		if m := reInside.FindStringSubmatch(l); m != nil {
			for j, k := range insideCounters {
				r.counters[k] += num(m[j+1])
			}
			continue
		}
		if m := reGather.FindStringSubmatch(l); m != nil {
			r.counters[notGathered] += num(m[1])
			continue
		}
		if m := reInlined.FindStringSubmatch(l); m != nil {
			r.counters["callees inlined"] += num(m[1])
			r.counters["inlined instructions"] += num(m[2])
			continue
		}
		if m := reRoom.FindStringSubmatch(l); m != nil {
			r.counters["dropped to make room"] += num(m[1])
			r.counters["compiles refused room"] += num(m[2])
			r.counters["flushed unused"] += num(m[3])
			continue
		}
		if m := reRetired.FindStringSubmatch(l); m != nil {
			r.counters[retiredMost] = max(r.counters[retiredMost], num(m[1]))
			continue
		}
		if m := reNested.FindStringSubmatch(l); m != nil {
			r.counters["calls of Go from native callees"] += num(m[1])
			r.counters["levels found"] += num(m[2])
			r.counters["levels put off"] += num(m[3])
			r.counters["levels made for a read"] += num(m[4])
			continue
		}
		if m := reBuiltin.FindStringSubmatch(l); m != nil {
			r.counters["built-ins' frames put off"] += num(m[1])
			r.counters["built-ins' frames made for a read"] += num(m[2])
			continue
		}
		if m := reLearned.FindStringSubmatch(l); m != nil {
			r.counters["calls of Go of a learned callee"] += num(m[1])
			continue
		}
		if m := rePrunes.FindStringSubmatch(l); m != nil {
			r.counters["prunes of learned calls"] += num(m[1])
			r.counters["learned entries pruned"] += num(m[2])
			continue
		}
		if m := reBridge.FindStringSubmatch(l); m != nil {
			r.counters["bridge's entries"] += num(m[1])
			r.counters["bridge's calls left to Go"] += num(m[2])
			r.counters["runs not entered for no context"] += num(m[3])
			continue
		}
		if m := reIn.FindStringSubmatch(l); m != nil {
			// Optimized code's calls by the handlers (jitIn).
			r.counters["calls by the handlers"] += num(m[1])
			r.counters["calls by the handlers left to Go"] += num(m[2])
			r.counters["native contexts given"] += num(m[3])
			r.counters["callees' frames Go ran"] += num(m[4])
			continue
		}
		if m := reInWhy.FindStringSubmatch(l); m != nil {
			r.counters["calls by the handlers refused: "+m[2]] += num(m[1])
			continue
		}
		if m := reEntries.FindStringSubmatch(l); m != nil {
			// Go's entries of optimized code, by where they came from.
			entries := map[string]uint64{}
			semis(m[1], entries)
			for k, n := range entries {
				r.counters["Go's entries: "+k] += n
			}
			continue
		}
		if m := reTakes.FindStringSubmatch(l); m != nil {
			r.counters["bridged levels taken over at a call of Go"] += num(m[1])
			r.counters["bridged levels taken over at an exit"] += num(m[2])
			if m[3] != "" {
				r.counters["runs Go entered driven by the native loop"] += num(m[3])
			}
			continue
		}
		if m := reUnloop.FindStringSubmatch(l); m != nil {
			r.counters["runs Go entered with no loop"] += num(m[1])
			continue
		}
		if m := reUnwound.FindStringSubmatch(l); m != nil {
			r.counters["unwound levels as the loop's frames: finished"] += num(m[1])
			r.counters["unwound levels as the loop's frames: resumed"] += num(m[2])
			continue
		}
		if m := reLoops.FindStringSubmatch(l); m != nil {
			// Runs in a native loop of their own, by kind.
			kinds := map[string]uint64{}
			semis(m[1], kinds)
			for k, n := range kinds {
				r.counters["native loops of their own: "+k] += n
			}
			continue
		}
		if m := reJudged.FindStringSubmatch(l); m != nil {
			r.counters["judged slow by stretches"] += num(m[1])
			r.counters["judged slow by native callers"] += num(m[2])
			continue
		}
		if m := reUnnamed.FindStringSubmatch(l); m != nil {
			// A breach whatever the base did, as a crash is: a context
			// standing so holds all code.
			if n := num(m[1]); n != 0 {
				r.counters[unnamedLevels] += n
				r.problems = append(r.problems, fmt.Sprintf("%s: %d", unnamedLevels, n))
			}
			r.counters["compiles refused a call whose callee may have no call entry"] += num(m[2])
			continue
		}
		if s, ok := strings.CutPrefix(l, "  jit: register host exits:"); ok {
			pairs(s, r.hostExits)
			continue
		}
		if s, ok := strings.CutPrefix(l, "  jit: register calls of Go:"); ok {
			semis(s, r.goCalls)
			continue
		}
		if s, ok := strings.CutPrefix(l, "  jit: register runs ended in the interpreter:"); ok {
			semis(s, r.ended)
			continue
		}
		if m := reTierC.FindStringSubmatch(l); m != nil {
			pairs(m[2], r.compiles)
			continue
		}
		if m := reTierD.FindStringSubmatch(l); m != nil {
			pairs(m[3], r.deopts)
			r.counters["deoptimizations of young code"] += num(m[2])
			continue
		}
		if m := reUsed.FindStringSubmatch(l); m != nil {
			k := funcKey(m[6], m[7])
			f := r.funcs[k]
			if f == nil {
				f = &fn{}
				r.funcs[k] = f
			}
			f.status = m[1]
			f.native += num(m[2])
			f.declined += num(m[3])
			f.exits += num(m[4])
			if m[5] != "" {
				f.goCalls += num(m[5])
				f.hasGoCalls = true
			}
			continue
		}
		if m := reCrashed.FindStringSubmatch(l); m != nil {
			r.crashes += num(m[1])
			continue
		}
		if m := reCrash.FindStringSubmatch(l); m != nil {
			r.problems = append(r.problems, "crashed: "+m[1])
			continue
		}
		if m := reOther.FindStringSubmatch(l); m != nil {
			k := funcKey(m[2], m[3])
			if f := r.funcs[k]; f == nil || f.status != "native" {
				r.funcs[k] = &fn{status: m[1], reason: m[4]}
			}
			continue
		}
		if reMore.MatchString(l) {
			r.truncated = true
			continue
		}
		if strings.HasPrefix(l, "jitdiff: run by the start of its name") {
			r.grouped = true
			continue
		}
		if strings.HasPrefix(l, "TOTAL ") {
			total = true
			continue
		}
		if strings.HasPrefix(l, "  ") {
			continue
		}
		if m := microLine.FindStringSubmatch(l); b.suite == "micro" && m != nil {
			ran = ran || m[1] == b.name
			continue
		}
		if m := reBench.FindStringSubmatch(l); b.suite != "micro" && m != nil {
			ran = ran || m[1] == b.name
			continue
		}
		if strings.HasPrefix(l, noSuchName) {
			absent = true
		}
		if reProblem.MatchString(l) {
			r.problems = append(r.problems, l)
		}
	}
	if !ran && (absent || b.suite == "micro" && len(r.problems) == 0 && total) {
		// A test this build does not have: it says so and fails, or, built before it
		// did, runs nothing.
		r.problems = nil
		r.missing = true
		return r
	}
	if !ran {
		r.problems = append(r.problems, "the benchmark's line is missing")
	}
	if !total {
		r.problems = append(r.problems, "the run did not finish (no TOTAL line)")
	}
	if !r.truncated {
		// Eight kinds listed may be eight of more.
		for _, m := range []map[string]uint64{r.hostExits, r.goCalls, r.ended} {
			if len(m) == 8 && !strings.Contains(string(txt), " go calls  ") {
				r.truncated = true
			}
		}
	}
	if f, err := os.Open(path + ".tier"); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			t := strings.Split(sc.Text(), "\t")
			if len(t) < 3 {
				continue
			}
			sp := strings.LastIndex(t[1], " ")
			if sp < 0 {
				continue
			}
			k := funcKey(t[1][sp+1:], t[1][:sp])
			switch t[0] {
			case "C":
				r.compiled[k]++
				if r.why[k] == nil {
					r.why[k] = map[string]int{}
				}
				r.why[k][t[2]]++
				if len(t) > 9 {
					r.inlined[k], _ = strconv.ParseUint(t[9], 10, 64)
				}
			case "D":
				r.deopted[k]++
			}
		}
		f.Close()
	}
	return r
}

// splitKey is a function key's script, line and name.
func splitKey(k string) (script string, line int, name string) {
	at, name, _ := strings.Cut(k, " ")
	i := strings.LastIndex(at, ":")
	if i < 0 {
		return at, 0, name
	}
	line, _ = strconv.Atoi(at[i+1:])
	return at[:i], line, name
}

// keys are every function a report names.
func (r *report) keys() map[string]bool {
	m := map[string]bool{}
	for k := range r.funcs {
		m[k] = true
	}
	for k := range r.compiled {
		m[k] = true
	}
	for k := range r.deopted {
		m[k] = true
	}
	return m
}

// align renames base's functions to the lines tip's sources have them at,
// where code added or removed above them moved them -- a micro-benchmark
// added to microbench_extra.js moves every function after it. The
// functions whose names each build has once in a script are the anchors: a
// function at a line base has and tip does not is moved by the nearest
// anchor's offset above it, if tip has a function of its name there.
func align(base, tip *report) {
	bk, tk := base.keys(), tip.keys()
	type anchor struct{ line, delta int }
	anchors := map[string][]anchor{}
	count := func(m map[string]bool) map[string]int {
		c := map[string]int{}
		for k := range m {
			script, _, name := splitKey(k)
			c[script+"|"+name]++
		}
		return c
	}
	bc, tc := count(bk), count(tk)
	tline := map[string]int{}
	for k := range tk {
		script, line, name := splitKey(k)
		if tc[script+"|"+name] == 1 {
			tline[script+"|"+name] = line
		}
	}
	for k := range bk {
		script, line, name := splitKey(k)
		id := script + "|" + name
		if bc[id] == 1 && name != "(anonymous)" {
			if tl, ok := tline[id]; ok {
				anchors[script] = append(anchors[script], anchor{line, tl - line})
			}
		}
	}
	rename := map[string]string{}
	for k := range bk {
		if tk[k] {
			continue
		}
		script, line, name := splitKey(k)
		as := anchors[script]
		// The anchors nearest first, those above before those below at
		// the same distance: the first whose offset finds a function of
		// this name at the tip, where the base has none, moved it.
		order := slices.Clone(as)
		dist := func(a anchor) int {
			if a.line <= line {
				return 2 * (line - a.line)
			}
			return 2*(a.line-line) + 1
		}
		slices.SortStableFunc(order, func(a, b anchor) int { return dist(a) - dist(b) })
		for _, a := range order {
			if a.delta == 0 {
				continue
			}
			to := fmt.Sprintf("%s:%d %s", script, line+a.delta, name)
			if tk[to] && !bk[to] {
				rename[k] = to
				break
			}
		}
	}
	for from, to := range rename {
		if f, ok := base.funcs[from]; ok {
			delete(base.funcs, from)
			base.funcs[to] = f
		}
		if n, ok := base.compiled[from]; ok {
			delete(base.compiled, from)
			base.compiled[to] = n
			base.why[to] = base.why[from]
			delete(base.why, from)
		}
		if n, ok := base.deopted[from]; ok {
			delete(base.deopted, from)
			base.deopted[to] = n
		}
	}
}

// A flag is one difference to account for.
type flagRow struct {
	bench      bench
	kind, what string
	base, tip  string
	noise      bool
	id         string
	known      string // why -modes has it by design, or empty
}

// grew says whether tip is more than twice base and more than -min above it.
func grew(base, tip uint64) bool {
	return tip > 2*base && tip-base >= *minFlag
}

func ratio(base, tip uint64) string {
	if base == 0 {
		return "new"
	}
	return fmt.Sprintf("%.1fx", float64(tip)/float64(base))
}

func compiledAt(r *report, k string) bool {
	if r.compiled[k] > 0 {
		return true
	}
	f := r.funcs[k]
	return f != nil && (f.status == "native" || f.status == "slow" || f.status == "invalid")
}

// flags are the differences of tip from base.
func flags(b bench, base, tip *report) []flagRow {
	var rows []flagRow
	if *modesFlag {
		rows = modeFlags(b, base, tip)
	}
	add := func(kind, what, bv, tv string) {
		rows = append(rows, flagRow{bench: b, kind: kind, what: what, base: bv, tip: tv, id: kind + "|" + what})
	}
	// Functions compiled at the base, refused or never compiled at the tip.
	keys := slices.Sorted(func(yield func(string) bool) {
		seen := map[string]bool{}
		for k := range base.compiled {
			seen[k] = true
		}
		for k, f := range base.funcs {
			if f.status == "native" || f.status == "slow" || f.status == "invalid" {
				seen[k] = true
			}
		}
		for k := range seen {
			if !yield(k) {
				return
			}
		}
	})
	for _, k := range keys {
		bf := base.funcs[k]
		bdesc := fmt.Sprintf("compiled %dx", base.compiled[k])
		if w := base.why[k]; len(w) > 0 {
			var rs []string
			for _, r := range slices.Sorted(maps.Keys(w)) {
				rs = append(rs, fmt.Sprintf("%s %d", r, w[r]))
			}
			bdesc += " (" + strings.Join(rs, ", ") + ")"
		}
		if bf != nil && bf.status != "" {
			bdesc += ", " + bf.status
			if bf.native > 0 {
				bdesc += fmt.Sprintf(" %d native", bf.native)
			}
		}
		if !compiledAt(tip, k) {
			tf := tip.funcs[k]
			switch {
			case tf != nil && (tf.status == "refused" || tf.status == "skipped"):
				add("refused at tip", k, bdesc, tf.status+": "+tf.reason)
			default:
				add("never compiled at tip", k, bdesc, "not in the tip's report")
			}
			continue
		}
		tf := tip.funcs[k]
		if bf != nil && tf != nil && bf.status == "native" && (tf.status == "slow" || tf.status == "invalid") {
			add("newly "+tf.status, k, bdesc, fmt.Sprintf("%s, %d native, %d not entered", tf.status, tf.native, tf.declined))
		}
	}
	// Kinds of exits and calls of Go.
	kinds := func(kind string, bm, tm map[string]uint64) {
		for _, k := range slices.Sorted(keysOf(bm, tm)) {
			if grew(bm[k], tm[k]) {
				add(kind, k, strconv.FormatUint(bm[k], 10), fmt.Sprintf("%d (%s)", tm[k], ratio(bm[k], tm[k])))
			}
		}
	}
	kinds("Go call", base.goCalls, tip.goCalls)
	// The calls of Go by operation, whatever was called.
	byOp := func(m map[string]uint64) map[string]uint64 {
		o := map[string]uint64{}
		for k, n := range m {
			op, _, _ := strings.Cut(k, "->")
			o[op] += n
		}
		return o
	}
	flagged := map[string]bool{}
	for _, f := range rows {
		if f.kind == "Go call" {
			op, _, _ := strings.Cut(f.what, "->")
			flagged[op] = true
		}
	}
	bo, to := byOp(base.goCalls), byOp(tip.goCalls)
	for _, k := range slices.Sorted(keysOf(bo, to)) {
		if grew(bo[k], to[k]) && !flagged[k] {
			add("Go call, by op", k, strconv.FormatUint(bo[k], 10), fmt.Sprintf("%d (%s)", to[k], ratio(bo[k], to[k])))
		}
	}
	kinds("host exit", base.hostExits, tip.hostExits)
	kinds("finished in interpreter", base.ended, tip.ended)
	// The frames put off made for a read, and the levels Go found, which
	// making them walks: a frame read at every call makes them at every
	// call (Web Tooling's lebab, levels found 301,874 to 630,534 at 9 to
	// 17% more instructions).
	for _, c := range []string{"finished in the interpreter", "calls of Go from native callees", "exits to Go", "guard failures", "learned entries pruned",
		"calls of Go of a learned callee",
		"levels found", "levels made for a read", "built-ins' frames made for a read", retiredMost, liveShapes, liveShapeKiB} {
		if base.counters[c] == 0 && (c == liveShapes || c == liveShapeKiB) {
			continue // of a build that does not say
		}
		if grew(base.counters[c], tip.counters[c]) {
			add("total", c, strconv.FormatUint(base.counters[c], 10), fmt.Sprintf("%d (%s)", tip.counters[c], ratio(base.counters[c], tip.counters[c])))
		}
	}
	// Deoptimizations past a site's bound: any more than the base had, as
	// each is a guard that fails whatever its site learned.
	if tip.counters[topDeopts] > base.counters[topDeopts] {
		add("deopts", topDeopts, strconv.FormatUint(base.counters[topDeopts], 10), strconv.FormatUint(tip.counters[topDeopts], 10))
	}
	// Objects given a layout of their own: any more of them than the base
	// had.
	for _, c := range shapeCounters {
		if tip.counters[c] > base.counters[c] {
			add("shapes", c, strconv.FormatUint(base.counters[c], 10), strconv.FormatUint(tip.counters[c], 10))
		}
	}
	// Slow functions' entries the interpreter made without them.
	slow := func(r *report) (n, declined uint64) {
		for _, f := range r.funcs {
			if f.status == "slow" {
				n++
				declined += f.declined
			}
		}
		return
	}
	bn, bd := slow(base)
	tn, td := slow(tip)
	if grew(bd, td) || (tn > 2*bn && tn-bn >= 3) {
		add("slow", "slow functions, their entries not entered", fmt.Sprintf("%d, %d", bn, bd), fmt.Sprintf("%d, %d", tn, td))
	}
	// Each function's calls of Go and slow entries, where both list them.
	for _, k := range slices.Sorted(keysOf(fnMap(base.funcs), fnMap(tip.funcs))) {
		bf, tf := base.funcs[k], tip.funcs[k]
		if tf == nil {
			continue
		}
		var bg, bdl uint64
		if bf != nil {
			bg, bdl = bf.goCalls, bf.declined
		}
		if tf.hasGoCalls && (bf == nil || bf.hasGoCalls) && grew(bg, tf.goCalls) {
			add("function's Go calls", k, strconv.FormatUint(bg, 10), fmt.Sprintf("%d (%s)", tf.goCalls, ratio(bg, tf.goCalls)))
		}
		if tf.status == "slow" && grew(bdl, tf.declined) {
			add("slow entries", k, strconv.FormatUint(bdl, 10), fmt.Sprintf("%d (%s)", tf.declined, ratio(bdl, tf.declined)))
		}
	}
	return rows
}

func fnMap(m map[string]*fn) map[string]uint64 {
	o := map[string]uint64{}
	for k := range m {
		o[k] = 1
	}
	return o
}

func keysOf(a, b map[string]uint64) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range a {
			if !yield(k) {
				return
			}
		}
		for k := range b {
			if _, ok := a[k]; ok {
				continue
			}
			if !yield(k) {
				return
			}
		}
	}
}

// changes lists each count by reason and each counter that differs.
func changes(base, tip *report) []string {
	var out []string
	list := func(title string, bm, tm map[string]uint64) {
		var parts []string
		for _, k := range slices.Sorted(keysOf(bm, tm)) {
			if bm[k] != tm[k] {
				parts = append(parts, fmt.Sprintf("%s %d→%d", k, bm[k], tm[k]))
			}
		}
		if len(parts) > 0 {
			out = append(out, title+": "+strings.Join(parts, ", "))
		}
	}
	list("compiles", base.compiles, tip.compiles)
	list("deopts", base.deopts, tip.deopts)
	list("counters", base.counters, tip.counters)
	list("calls not inlined", base.refused, tip.refused)
	// Invalidated functions, and those deoptimized much more.
	var inv []string
	for _, k := range slices.Sorted(keysOf(intMap(base.deopted), intMap(tip.deopted))) {
		if b, t := base.deopted[k], tip.deopted[k]; t > 2*b && t-b >= 3 {
			inv = append(inv, fmt.Sprintf("%s %d→%d", k, b, t))
		}
	}
	if len(inv) > 0 {
		out = append(out, "deopts of a function grown: "+strings.Join(inv, ", "))
	}
	return out
}

func intMap(m map[string]int) map[string]uint64 {
	o := map[string]uint64{}
	for k, v := range m {
		o[k] = uint64(v)
	}
	return o
}

// table writes the report of every benchmark's runs to w, and returns how
// what came of them, at the base and at the tip.
func table(w *strings.Builder) (did outcome) {
	benches := listedBenchmarks()
	fmt.Fprintf(w, "# jitdiff: base %s, tip %s\n\n", sideName("base"), sideName("tip"))
	fmt.Fprintf(w, "A count is flagged where it grew more than twofold and by %d or more. Noise: the two runs of one build differ there too.\n", *minFlag)
	fmt.Fprintf(w, "%s\n", seedLine(*outFlag))
	if *modesFlag {
		fmt.Fprintf(w, "%s\n", stressLine(*outFlag))
	}
	var problems []string
	var all []flagRow
	var notes []string
	perSuite := map[string][]string{}
	inside := map[string]*[4]uint64{} // by suite, the tip's insideCounters
	totals := modeTotals{}
	for _, b := range benches {
		base, tip := parse(b, "base", 1), parse(b, "tip", 1)
		for _, side := range []struct {
			l string
			r *report
		}{{"base", base}, {"tip", tip}} {
			for _, p := range side.r.problems {
				problems = append(problems, fmt.Sprintf("%s/%s %s: %s", b.suite, b.name, side.l, p))
			}
			did.crashed += side.r.crashes
		}
		if base.missing || tip.missing {
			if base.missing != tip.missing {
				notes = append(notes, fmt.Sprintf("%s/%s: absent at the %s", b.suite, b.name, map[bool]string{true: "base", false: "tip"}[base.missing]))
			}
			continue
		}
		did.compared++
		if base.truncated || tip.truncated {
			notes = append(notes, fmt.Sprintf("%s/%s: a report lists the busiest alone (truncated)", b.suite, b.name))
		}
		if base.grouped || tip.grouped {
			notes = append(notes, fmt.Sprintf("%s/%s: run with the tests whose names begin with its own", b.suite, b.name))
		}
		align(base, tip)
		if *modesFlag {
			for _, p := range modeProblems(base, tip) {
				problems = append(problems, fmt.Sprintf("%s/%s: %s", b.suite, b.name, p))
			}
			totals.add(b, base, tip)
		}
		if inside[b.suite] == nil {
			inside[b.suite] = new([4]uint64)
		}
		for j, k := range insideCounters {
			inside[b.suite][j] += tip.counters[k]
		}
		rows := flags(b, base, tip)
		noise := map[string]bool{}
		for _, label := range []string{"base", "tip"} {
			if r2 := parse(b, label, 2); !r2.missing {
				r1 := parse(b, label, 1)
				for _, f := range flags(b, r1, r2) {
					noise[f.id] = true
				}
				for _, f := range flags(b, r2, r1) {
					noise[f.id] = true
				}
				for _, c := range changes(r1, r2) {
					perSuite[b.suite] = append(perSuite[b.suite], fmt.Sprintf("- %s (%s run 1 → run 2, noise) %s", b.name, label, c))
				}
			}
		}
		for i := range rows {
			rows[i].noise = noise[rows[i].id]
		}
		all = append(all, rows...)
		for _, c := range changes(base, tip) {
			// After align, the functions' deoptimizations compare by tip's lines.
			perSuite[b.suite] = append(perSuite[b.suite], fmt.Sprintf("- %s: %s", b.name, c))
		}
	}
	if *modesFlag {
		totals.write(w)
	}
	fmt.Fprintf(w, "\n## Layouts code relied on at the tip, for values inside their objects\n\n")
	fmt.Fprintf(w, "| suite | relied on | broke | share | cases without the pointer | with it |\n|---|---:|---:|---:|---:|---:|\n")
	for _, s := range slices.Sorted(maps.Keys(inside)) {
		c := inside[s]
		fmt.Fprintf(w, "| %s | %d | %d | %.1f%% | %d | %d |\n", s, c[0], c[1], 100*float64(c[1])/float64(max(c[0], 1)), c[2], c[3])
	}
	fmt.Fprintf(w, "\n## Runs that failed or printed an error\n\n")
	if len(problems) == 0 {
		fmt.Fprintln(w, "None.")
	}
	for _, p := range problems {
		fmt.Fprintln(w, "- "+p)
	}
	if len(notes) > 0 {
		fmt.Fprintf(w, "\n## Notes\n\n")
		for _, n := range notes {
			fmt.Fprintln(w, "- "+n)
		}
	}
	all = collapse(all, benches)
	fmt.Fprintf(w, "\n## Flags\n\n| suite | benchmark | kind | function or kind | base | tip | noise |\n|---|---|---|---|---|---|---|\n")
	for _, f := range all {
		n := ""
		if f.noise {
			n = "noise"
		}
		if f.known != "" {
			n = strings.TrimPrefix(n+"; known: "+f.known, "; ")
		}
		fmt.Fprintf(w, "| %s | %s | %s | `%s` | %s | %s | %s |\n", f.bench.suite, f.bench.name, f.kind, strings.ReplaceAll(f.what, "|", "\\|"), esc(f.base), esc(f.tip), n)
	}
	fmt.Fprintf(w, "\n## Compiles, deoptimizations and counters that changed\n")
	for _, s := range strings.Split(*suitesFlag, ",") {
		if len(perSuite[s]) == 0 {
			continue
		}
		fmt.Fprintf(w, "\n### %s\n\n", s)
		for _, l := range perSuite[s] {
			fmt.Fprintln(w, l)
		}
	}
	did.problems = len(problems)
	return did
}

func esc(s string) string { return strings.ReplaceAll(s, "|", "\\|") }

func sideName(label string) string {
	if *modesFlag {
		how := spotSide
		if label == "tip" {
			how = backgroundSide
		}
		return strings.TrimPrefix(*tipFlag+", compiled "+how, ", ")
	}
	if label == "base" && *baseFlag != "" {
		return *baseFlag
	}
	if label == "tip" && *tipFlag != "" {
		return *tipFlag
	}
	return label
}

// listedBenchmarks are the benchmarks -out has runs of, in the suites'
// order, for -diff, or those run.
func listedBenchmarks() []bench {
	var bs []bench
	only := set(*onlyFlag)
	for _, s := range strings.Split(*suitesFlag, ",") {
		names := suiteBenchmarks[s]
		if s == "micro" {
			if _, err := os.Stat(*microFlag); err == nil {
				names = microNames()
			} else if keep := filepath.Join(*outFlag, "micro.go.txt"); fileExists(keep) {
				*microFlag = keep
				names = microNames()
			} else {
				names = runNames(s)
			}
		}
		for _, n := range names {
			if (len(only) == 0 || only[n]) && (fileExists(bench{s, n}.file("base", 1)+".txt") || fileExists(bench{s, n}.file("tip", 1)+".txt")) {
				bs = append(bs, bench{s, n})
			}
		}
	}
	return bs
}

func runNames(suite string) []string {
	var names []string
	for _, label := range []string{"base", "tip"} {
		es, _ := os.ReadDir(filepath.Join(*outFlag, label, suite))
		for _, e := range es {
			if n, ok := strings.CutSuffix(e.Name(), ".txt"); ok && !strings.Contains(n, ".") && !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	slices.Sort(names)
	return names
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// collapse folds the flags most micro-benchmarks share into one row each:
// every test is a process that loads microbench.js, whose top level builds
// data with calls of its own before the test runs, and what the JIT does
// with those calls is flagged at every test alike.
func collapse(rows []flagRow, benches []bench) []flagRow {
	tests := 0
	for _, b := range benches {
		if b.suite == "micro" {
			tests++
		}
	}
	if tests < 4 {
		return rows
	}
	count := map[string]int{}
	for _, f := range rows {
		if f.bench.suite == "micro" {
			count[f.id]++
		}
	}
	var out []flagRow
	done := map[string]bool{}
	for _, f := range rows {
		if f.bench.suite != "micro" || 2*count[f.id] <= tests {
			out = append(out, f)
			continue
		}
		if done[f.id] {
			continue
		}
		done[f.id] = true
		f.bench.name = fmt.Sprintf("(%d of %d tests: the file's load)", count[f.id], tests)
		out = append(out, f)
	}
	return out
}

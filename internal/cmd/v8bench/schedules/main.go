// Command schedules compares what builds of v8bench spend compiling a
// program, over many schedules of its compiles.
//
//	go run ./internal/cmd/v8bench/schedules -dir /tmp/octane base=/tmp/base change=/tmp/change
//
// A program's compiles are the same in every process of a build, whatever
// Math.random's seed, and other than another build's: a function compiled a
// little earlier or later has met other layouts, and is compiled once more or
// once less for it. One figure a build so compares two schedules as much as
// two compilers. Here each build runs at -n compile thresholds around V8's
// 400 invocations (v8bench's -jitwarmup), each of which is a schedule of its
// own, and the builds are compared threshold by threshold.
//
// Each argument is a label and a v8bench built with -tags quickjs_jit, the
// first the base. For each program it prints a line a build -- the median of
// the thresholds, and the least and the most -- and a line of each build's
// difference from the base in per cent, with how many of the thresholds it is
// lower at. The columns:
//
//   - compiles: how many the program makes;
//   - values: the SSA values all its compiles build;
//   - compile: what they cost, from a process that makes each eleven times
//     (-jitcompile) and one that makes each once;
//   - a value: compile by values, a compiler's cost for the same work, where
//     compile alone is also how much the program compiles;
//   - first run and later run: the process of one run, compiles included,
//     and the mean of the five after it.
//
// The costs are millions of user instructions where Linux's perf counts them
// (a value's: instructions), and milliseconds of user time otherwise, which
// need an idle machine.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

var (
	benchFlag = flag.String("bench", "octane", "v8bench's -bench")
	dirFlag   = flag.String("dir", "", "v8bench's -dir")
	suiteFlag = flag.String("suite", "Typescript,Mandreel,zlib,PdfJS,Gameboy", "the programs, comma-separated")
	nFlag     = flag.Int("n", 20, "how many thresholds, one invocation apart, about 400")
	pFlag     = flag.Int("p", 1, "the processes at once")
)

// columns are what a process of each kind gives, in the order printed.
var columns = []string{"compiles", "values", "compile", "a value", "first run", "later run"}

// figures are a build's at a threshold, by column.
type figures [6]float64

type build struct{ label, bin string }

func main() {
	flag.Parse()
	var builds []build
	for _, a := range flag.Args() {
		label, bin, ok := strings.Cut(a, "=")
		if !ok {
			usage()
		}
		// A path of its own is not looked for in PATH.
		bin, err := filepath.Abs(bin)
		if err != nil {
			fatal(err)
		}
		builds = append(builds, build{label, bin})
	}
	if len(builds) == 0 || *nFlag < 1 || *pFlag < 1 {
		usage()
	}
	perf := ""
	if runtime.GOOS == "linux" {
		perf, _ = exec.LookPath("perf")
	}
	if perf == "" {
		fmt.Println("no perf: user time in milliseconds, not instructions")
	}
	for _, suite := range strings.Split(*suiteFlag, ",") {
		got := make([][]figures, len(builds))
		errs := make([]error, len(builds)**nFlag)
		slots := make(chan struct{}, *pFlag)
		var wg sync.WaitGroup
		for b := range builds {
			got[b] = make([]figures, *nFlag)
		}
		// The builds side by side at each threshold, so that a machine that
		// changes changes for all.
		for k := range *nFlag {
			for b := range builds {
				slots <- struct{}{}
				wg.Go(func() {
					defer func() { <-slots }()
					got[b][k], errs[k*len(builds)+b] = measure(perf, builds[b].bin, suite, 400-*nFlag/2+k)
				})
			}
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				fatal(err)
			}
		}
		fmt.Print(table(suite, builds, got))
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: schedules -dir DIR [-bench NAME] [-suite PROGRAM,...] [-n THRESHOLDS] [-p N] LABEL=V8BENCH...")
	os.Exit(2)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "schedules:", err)
	os.Exit(1)
}

// measure runs bin's processes of suite with the compile threshold warmUp.
func measure(perf, bin, suite string, warmUp int) (f figures, err error) {
	var out string
	run := func(args ...string) (cost float64) {
		if err != nil {
			return 0
		}
		// The wait after a cache's change stays V8's: -jitwarmup alone
		// scales it too.
		args = append([]string{"-jit", "-bench", *benchFlag, "-dir", *dirFlag, "-suite", suite, "-mode", "fixed",
			"-jitwarmup", strconv.Itoa(warmUp), "-jitafteric", "500"}, args...)
		cost, out, err = process(perf, bin, args)
		return cost
	}
	once := run("-n", "1", "-jitcompile", "1")
	often := run("-n", "1", "-jitcompile", "11")
	if err == nil {
		f[0], f[1], err = compiles(out)
	}
	f[2] = (often - once) / 10
	if f[1] > 0 {
		f[3] = f[2] * 1e6 / f[1]
	}
	f[4] = run("-n", "1")
	f[5] = (run("-n", "6") - f[4]) / 5
	return f, err
}

// process runs bin and returns its cost, in millions of instructions
// counted by perf or in milliseconds, and its output. The compiles are on
// the spot, and no collection adds its own work.
func process(perf, bin string, args []string) (cost float64, out string, err error) {
	c := exec.Command(bin, args...)
	var counts string
	if perf != "" {
		dir, err := os.MkdirTemp("", "schedules")
		if err != nil {
			return 0, "", err
		}
		defer os.RemoveAll(dir)
		counts = filepath.Join(dir, "perf")
		c = exec.Command(perf, append([]string{"stat", "-x,", "-e", "instructions:u", "-o", counts, "--", bin}, args...)...)
	}
	c.Env = append(os.Environ(), "GOMAXPROCS=1", "GOGC=off")
	b, err := c.CombinedOutput()
	if err != nil {
		return 0, "", fmt.Errorf("%s: %w\n%s", c, err, b)
	}
	if perf == "" {
		return float64(c.ProcessState.UserTime().Microseconds()) / 1e3, string(b), nil
	}
	p, err := os.ReadFile(counts)
	if err != nil {
		return 0, "", err
	}
	cost, err = instructions(string(p))
	return cost, string(b), err
}

// instructions reads the count from perf stat -x,'s file, in millions.
func instructions(s string) (float64, error) {
	for line := range strings.Lines(s) {
		if w := strings.Split(line, ","); len(w) > 2 && strings.HasPrefix(w[2], "instructions") {
			n, err := strconv.ParseFloat(w[0], 64)
			return n / 1e6, err
		}
	}
	return 0, fmt.Errorf("perf counted no instructions:\n%s", s)
}

var compilesRE = regexp.MustCompile(`jit compile, ms per run \(\d+ runs, (\d+) compiles each\)`)
var valuesRE = regexp.MustCompile(`jit compile, steps per run: build (\d+)`)

// compiles reads how many compiles a program made, and of how many values,
// from what -jitcompile prints.
func compiles(out string) (n, values float64, err error) {
	c, v := compilesRE.FindStringSubmatch(out), valuesRE.FindStringSubmatch(out)
	if c == nil || v == nil {
		return 0, 0, fmt.Errorf("no compiles in v8bench's output:\n%s", out)
	}
	n, _ = strconv.ParseFloat(c[1], 64)
	values, _ = strconv.ParseFloat(v[1], 64)
	return n, values, nil
}

// table is a program's lines: got is by build and threshold.
func table(suite string, builds []build, got [][]figures) string {
	var b strings.Builder
	row := func(name string, cells []string) {
		fmt.Fprintf(&b, "%-22s", name)
		for _, c := range cells {
			fmt.Fprintf(&b, " %27s", c)
		}
		b.WriteByte('\n')
	}
	row(suite, columns)
	for i := range builds {
		var cells []string
		for c := range columns {
			vs := column(got[i], c)
			cells = append(cells, fmt.Sprintf("%.0f (%.0f to %.0f)", median(vs), slices.Min(vs), slices.Max(vs)))
		}
		row(builds[i].label, cells)
	}
	for i := range builds[1:] {
		var cells []string
		for c := range columns {
			ds, lower := differences(column(got[0], c), column(got[i+1], c))
			cells = append(cells, fmt.Sprintf("%+.1f (%+.1f to %+.1f) %d<", median(ds), slices.Min(ds), slices.Max(ds), lower))
		}
		row(fmt.Sprintf("%s, %% of %d", builds[i+1].label, len(got[0])), cells)
	}
	return b.String()
}

func column(fs []figures, c int) []float64 {
	vs := make([]float64, len(fs))
	for i, f := range fs {
		vs[i] = f[c]
	}
	return vs
}

// differences are each of b's from a's at its threshold, in per cent, and
// how many are lower.
func differences(a, b []float64) (ds []float64, lower int) {
	for i := range a {
		d := 0.0
		if a[i] != 0 {
			d = 100 * (b[i] - a[i]) / a[i]
		}
		if d < 0 {
			lower++
		}
		ds = append(ds, d)
	}
	return ds, lower
}

func median(vs []float64) float64 {
	s := slices.Sorted(slices.Values(vs))
	return (s[(len(s)-1)/2] + s[len(s)/2]) / 2
}

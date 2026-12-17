// Command manyruns runs each of the Web Tooling Benchmark's tools many
// times in a process, in several processes, with the JIT, and holds every
// run's answer to the interpreter's: what goes wrong only once a tool's
// code has been compiled, left and entered again for tens of runs, which a
// process of one run never comes to. It is for the JIT alone, whose state
// goes on changing from run to run.
//
//	go run ./internal/cmd/v8bench/manyruns -dir /tmp/webtooling
//
// -dir is a directory internal/cmd/v8bench/webtooling built cli.js into.
// Each tool runs -n times a process, in -procs processes with both tiers
// and as many with the optimizing tier alone, -p of them at once, each of
// -cpus processors. The reference is one process of the interpreter's, of
// as many runs.
//
// It prints a line for each tool and tier -- the processes that failed,
// and what one took: its time, its CPU time, its peak memory -- and for
// each that failed its error and the engine's first frames, and fails if
// any did. A frame it names may be the caller of compiled code that
// faulted: Go's traces do not show compiled frames. That no process failed
// does not show a rare fault mended, which its own test has to.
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
	"time"
)

var (
	dirFlag   = flag.String("dir", "", "the directory of Web Tooling's cli.js (internal/cmd/v8bench/webtooling builds it)")
	nFlag     = flag.Int("n", 70, "the runs of a tool in a process")
	procsFlag = flag.Int("procs", 8, "the processes of each tool and tier")
	cpusFlag  = flag.Int("cpus", 4, "each process's GOMAXPROCS")
	pFlag     = flag.Int("p", 0, "the processes at once (default: as many as the processors hold at -cpus each)")
	suiteFlag = flag.String("suite", "", "only these tools, comma-separated")
	binFlag   = flag.String("bin", "", "a v8bench built with -tags quickjs_jit, rather than one built of this tree")
	outFlag   = flag.String("out", "", "keep every process's output in this directory")
)

// tools are the suite's, in its order.
var tools = []string{"acorn", "babel", "babel-minify", "babylon", "buble", "chai", "coffeescript", "espree", "esprima",
	"jshint", "lebab", "postcss", "prepack", "prettier", "source-map", "terser", "typescript", "uglify-js"}

// tiers are the ways each tool is run, by name: v8bench's flags.
var tiers = []struct {
	name  string
	flags []string
}{
	{"both tiers", []string{"-jit"}},
	{"optimizing", []string{"-jit", "-jitnobaseline"}},
}

func main() {
	flag.Parse()
	if *dirFlag == "" || flag.NArg() != 0 || *nFlag < 1 || *procsFlag < 1 || *cpusFlag < 1 {
		fmt.Fprintln(os.Stderr, "usage: manyruns -dir DIR [-n RUNS] [-procs N] [-p N] [-cpus N] [-suite TOOL,...] [-bin V8BENCH] [-out DIR]")
		os.Exit(2)
	}
	names, err := chosen(*suiteFlag)
	if err != nil {
		fatal(err)
	}
	out := *outFlag
	if out == "" {
		if out, err = os.MkdirTemp("", "manyruns"); err != nil {
			fatal(err)
		}
	} else if err := os.MkdirAll(out, 0o755); err != nil {
		fatal(err)
	}
	failed := runAll(names, out)
	if *outFlag == "" {
		os.RemoveAll(out)
	}
	if failed != 0 {
		fmt.Printf("%d processes failed\n", failed)
		os.Exit(1)
	}
}

// runAll makes the references and runs the tools, its files in out, and
// returns how many processes failed.
func runAll(names []string, out string) int {
	bin := *binFlag
	if bin == "" {
		bin = filepath.Join(out, "v8bench.exe")
		c := exec.Command("go", "build", "-tags", "quickjs_jit", "-o", bin, "./internal/cmd/v8bench")
		c.Env = append(os.Environ(), "CGO_ENABLED=0")
		c.Stdout, c.Stderr = os.Stderr, os.Stderr
		if err := c.Run(); err != nil {
			fatal(fmt.Errorf("building v8bench: %w", err))
		}
	}
	p := *pFlag
	if p <= 0 {
		p = max(runtime.NumCPU()/(*cpusFlag), 1)
	}
	slots := make(chan struct{}, p)
	one := func(file string, args ...string) result {
		slots <- struct{}{}
		defer func() { <-slots }()
		return process(bin, filepath.Join(out, file), args...)
	}

	start, failed := time.Now(), 0
	refs := make([]string, len(names))
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i, name := range names {
		wg.Go(func() {
			ref := filepath.Join(out, name+".ref")
			if r := one(name+"-ref.txt", "-suite", name, "-hashes", ref); r.failure != "" {
				mu.Lock()
				defer mu.Unlock()
				failed++
				fmt.Printf("%s: no reference, the interpreter failed: %s\n", name, r.failure)
				return
			}
			refs[i] = ref
		})
	}
	wg.Wait()
	fmt.Printf("references: %.0f s\n", time.Since(start).Seconds())

	// Each tool's and tier's processes, started in order, and their line
	// printed in order once they have ended.
	start = time.Now()
	type group struct {
		name, tier string
		results    []result
		wg         sync.WaitGroup
	}
	var groups []*group
	for i, name := range names {
		if refs[i] == "" {
			continue
		}
		for t, tier := range tiers {
			g := &group{name: name, tier: tier.name, results: make([]result, *procsFlag)}
			groups = append(groups, g)
			for k := range g.results {
				g.wg.Go(func() {
					args := append(slices.Clone(tier.flags), "-suite", name, "-want", refs[i])
					g.results[k] = one(fmt.Sprintf("%s-%d-%d.txt", name, t, k), args...)
				})
			}
		}
	}
	for _, g := range groups {
		g.wg.Wait()
		line, n := summary(g.name, g.tier, g.results)
		fmt.Print(line)
		failed += n
	}
	fmt.Printf("%d tools, %d runs a process, %d processes a tier, %d at once: %.0f s\n", len(names), *nFlag, *procsFlag, p, time.Since(start).Seconds())
	return failed
}

// chosen are the tools -suite names, all where it names none.
func chosen(list string) ([]string, error) {
	if list == "" {
		return tools, nil
	}
	names := strings.Split(list, ",")
	for _, n := range names {
		if !slices.Contains(tools, n) {
			return nil, fmt.Errorf("-suite: no tool %q; the tools are %s", n, strings.Join(tools, ", "))
		}
	}
	return names, nil
}

// result is what a process did: failure is its error, "" for none, frames
// the engine's first under it.
type result struct {
	failure    string
	frames     []string
	took, cpu  time.Duration
	peakMemory float64 // MB
}

// process runs bin on the tools' runs with args, its output to file.
func process(bin, file string, args ...string) result {
	c := exec.Command(bin, append([]string{"-bench", "webtooling", "-dir", *dirFlag, "-mode", "fixed", "-n", strconv.Itoa(*nFlag)}, args...)...)
	c.Env = append(os.Environ(), "GOMAXPROCS="+strconv.Itoa(*cpusFlag))
	start := time.Now()
	b, err := c.CombinedOutput()
	r := result{took: time.Since(start)}
	if s := c.ProcessState; s != nil {
		r.cpu = s.UserTime() + s.SystemTime()
	}
	r.failure, r.frames, r.peakMemory = read(string(b), err)
	if err := os.WriteFile(file, b, 0o644); err != nil {
		fatal(err)
	}
	return r
}

var (
	frameLine = regexp.MustCompile(`^github\.com/go-quickjs/go-quickjs/(internal/\S+)\(`)
	peakLine  = regexp.MustCompile(`(?m)^peak RSS ([0-9.]+) MB$`)
)

// read is what a process's output says: its failure, where err says it
// failed -- v8bench's own line or the Go runtime's -- the engine's first
// frames in the trace after it, and its peak memory.
func read(out string, err error) (failure string, frames []string, peak float64) {
	if m := peakLine.FindStringSubmatch(out); m != nil {
		peak, _ = strconv.ParseFloat(m[1], 64)
	}
	if err == nil {
		return "", nil, peak
	}
	failure = err.Error()
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	for i, l := range lines {
		if !strings.HasPrefix(l, "v8bench: ") && !strings.HasPrefix(l, "fatal error: ") && !strings.HasPrefix(l, "panic: ") && !strings.HasPrefix(l, "SIG") && !strings.HasPrefix(l, "unexpected fault") {
			continue
		}
		failure = l
		for _, l := range lines[i:] {
			if m := frameLine.FindStringSubmatch(l); m != nil && len(frames) < 8 {
				frames = append(frames, m[1])
			}
		}
		break
	}
	return failure, frames, peak
}

// summary is the line of a tool's processes in a tier, after the failures'
// own, and how many failed.
func summary(name, tier string, rs []result) (string, int) {
	var b strings.Builder
	failed := 0
	var took, most, cpu time.Duration
	peak := 0.0
	for i, r := range rs {
		if r.failure != "" {
			failed++
			fmt.Fprintf(&b, "FAIL %s, %s, process %d: %s\n", name, tier, i+1, r.failure)
			for _, f := range r.frames {
				fmt.Fprintf(&b, "    %s\n", f)
			}
		}
		took, cpu = took+r.took, cpu+r.cpu
		most, peak = max(most, r.took), max(peak, r.peakMemory)
	}
	n := float64(len(rs))
	fmt.Fprintf(&b, "%-13s %-11s %d of %d failed; a process %.1f s, %.1f at most, %.1f of CPU, peak %.0f MB\n",
		name, tier, failed, len(rs), took.Seconds()/n, most.Seconds(), cpu.Seconds()/n, peak)
	return b.String(), failed
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "manyruns:", err)
	os.Exit(1)
}

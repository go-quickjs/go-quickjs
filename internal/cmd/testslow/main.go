// Command testslow runs a `go test -json` command, writes the tests'
// output to its standard output as `go test` would have printed it --
// without -v, the output of the tests that failed and the packages'; with
// testslow's -v, every test's; with -each, a line as each test ends, and
// all of it as it comes -- and then the slowest tests, as a Markdown table, and the peak memory of the
// command's processes to the file $GITHUB_STEP_SUMMARY names -- a CI
// step's summary -- or, where it names none, to its standard error. It is
// how CI shows where a job's time and memory go without a log read
// through:
//
//	go run ./internal/cmd/testslow -title "vm" -- go test -json -tags quickjs_jit ./internal/vm
//
// A test is a top-level test, its subtests' time its own -- of one whose
// subtests are parallel too, which go test gives no seconds for them -- and
// each is listed with its package and how it ended. Lines that are not JSON -- what the
// go command prints of a build that failed -- are passed through, and the
// command's standard error is its own. The peak memory is the largest
// resident set of the command and every process it waited for, the test
// binaries among them, as wait4 reports it to /usr/bin/time (-v on Linux,
// -l on macOS); on other systems none is given. testslow exits as the
// command did. An interrupt sent to their process group ends the command,
// and testslow prints what it had relayed: the tests that had not ended,
// with their output so far, and the slowest of those that had. Every five
// minutes, and at an interrupt or a termination, it says on its standard error
// which tests run and for how long.
//
// With -shard k/n it runs the k-th of n parts of one package's tests, so that
// jobs of their own share them:
//
//	go run ./internal/cmd/testslow -shard 1/2 -times .github/vm-stress-times.txt -- go test -json -tags quickjs_jit ./internal/vm
//
// The tests are those the same command lists with -list, in the same
// environment: its tests, its examples and its fuzz tests, whose seeds a run
// runs. Those -times names, with the seconds each takes, are dealt out so
// that the shards take about as long; every other is in the shard its name's
// last character says, so that a new test is in one without a word of it
// anywhere. Before the run the command fails unless the flags of the n shards
// pick every listed test exactly once, and after one that passed unless every
// test of the shard ran. A name in -times that is no test of the build is said
// and left out; TestTimesAreTests fails for one that is no test of any. With
// -plan it says what each shard has, and runs nothing.
//
// -times takes a second file after a comma, for a lane whose switches make other
// tests the long ones: its seconds stand in place of the first's, whose kinds
// (below) stay.
//
// With -procs N it builds the package's test binary once and runs its tests,
// or the shard's, in N processes at once, -1 for one a CPU:
//
//	go run ./internal/cmd/testslow -procs -1 -times .github/vm-stress-times.txt -- go test -json -tags quickjs_jit ./internal/vm
//
// What a serial test must have to itself is most often the process's -- the
// collector's percent, a hook, a count -- so that tests serial for that run
// beside each other so, and each process holds a part of what the tests leave
// on the heap, which each of its collections marks. A test of the times' file
// has a process of its own, begun the longest first; the others are shared
// out in small lots as processes end. The file's third word is a test's kind:
// "big", one of gigabytes, no two of which run at once; "alone", one that
// reads time against a deadline or sets GOMAXPROCS, which run one after
// another once every other test has ended (TestClockTestsRunAlone fails for
// one internal/vm has and the file does not); "source", one of the source and
// the toolchain. A line ends in "own", with a kind or without, for a test that
// makes every runtime with settings of its own, which a run's QJS_JIT_STRESS
// does not reach. -without leaves the tests of these two out of a run whose
// switches change nothing in them, where another run has them. -memory gives
// the processes a memory limit each, their shares of so many GB. The run fails
// unless every test the binary lists, and -run, -skip and -without leave, has
// ended; a process that fails is followed by the command that repeats it.
//
// With -together the tests that call t.Parallel, but for the big and the alone
// ones, are one process's, as many at once as go test runs, and every process
// has a GOMAXPROCS of all the machine's CPUs, not its share: a runtime's code
// then runs beside other runtimes, and beside a compile's and the collector's
// workers, as in go test's one process.
//
// Where the environment's TESTSLOW_EVENTS names a directory, the run's events
// are written to a file there, named for the title: a line as each test and
// subtest begins and ends, and what one that is skipped said. CI's last job
// reads those of all its jobs for the tests that skip in every one
// (internal/cmd/skipsall).
//
// With -budget S the run fails, too, where the tests have grown: one past
// three times its seconds in the times' file, one not in the file past half a
// minute, by itself, or all together past S seconds of CPU (budget.go). The message names
// each, with the number to put in its place where the growth is worth it.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// event is a test2json event, the fields testslow reads.
type event struct {
	Action  string
	Package string
	Test    string
	Elapsed float64
	Output  string
}

// unended is the action of a test that began and has no end: its process
// ended in it, or beside it.
const unended = "not ended"

// running is the top-level tests that have begun and not ended, for who asks
// while relay reads of them.
type running struct {
	mu    sync.Mutex
	start time.Time
	began map[[2]string]time.Time
	ended int
}

func newRunning() *running { return &running{start: time.Now(), began: map[[2]string]time.Time{}} }

// begin and end are told of the event of the test k, a top-level one or not.
func (r *running) begin(k [2]string) {
	if r != nil && k[1] != "" && !strings.Contains(k[1], "/") {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.began[k] = time.Now()
	}
}

func (r *running) end(k [2]string) {
	if r != nil && k[1] != "" && !strings.Contains(k[1], "/") {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.began, k)
		r.ended++
	}
}

// String says which tests run, and for how long, the longest first.
func (r *running) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	names := make([][2]string, 0, len(r.began))
	for k := range r.began {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool {
		if a, b := r.began[names[i]], r.began[names[j]]; !a.Equal(b) {
			return a.Before(b)
		}
		return names[i][1] < names[j][1]
	})
	var b strings.Builder
	fmt.Fprintf(&b, "after %.0f s %d tests have ended, and %d run", now.Sub(r.start).Seconds(), r.ended, len(names))
	for i, k := range names {
		sep := ", "
		if i == 0 {
			sep = ": "
		}
		fmt.Fprintf(&b, "%s%s for %.0f s", sep, k[1], now.Sub(r.began[k]).Seconds())
	}
	return b.String()
}

// tell writes to w what runs at each tick and at each signal, until ticks is
// closed. At an interrupt it calls stop, at any other signal end.
func (r *running) tell(w io.Writer, ticks <-chan time.Time, signals <-chan os.Signal, stop, end func()) {
	for {
		select {
		case _, ok := <-ticks:
			if !ok {
				return
			}
			fmt.Fprintf(w, "testslow: %s\n", r)
		case s := <-signals:
			fmt.Fprintf(w, "testslow: %s: %s\n", s, r)
			if s == os.Interrupt {
				stop()
			} else {
				end()
			}
		}
	}
}

// tellEvery is how often a run says what it is at. A job past its time is ended
// without a signal that reaches testslow, and without a word of the tests that
// ran then.
const tellEvery = 5 * time.Minute

// result is a top-level test's end: its package, name, seconds and how it
// ended (pass, fail or skip, or unended).
type result struct {
	pkg, test, action string
	elapsed           float64
	// whole is elapsed or, where they come to more, its subtests' seconds:
	// a test's own seconds count none of its parallel subtests'.
	// With -procs a test that had a process of its own has the seconds of CPU
	// that took (inSpent).
	whole float64
}

func main() {
	n := flag.Int("n", 10, "how many of the slowest tests to list")
	title := flag.String("title", "", "the table's heading: the step's command, say")
	verbose := flag.Bool("v", false, "write every test's output, as go test -v does")
	each := flag.Bool("each", false, "write a line as each top-level test ends, and everything as it comes: what a job cut short was at")
	which := flag.String("shard", "", "run one part of the package's tests alone: 1/2 the first of two")
	times := flag.String("times", "", "a file of the longest tests and their seconds; after a comma, one of the seconds they take in this lane")
	plan := flag.Bool("plan", false, "with -shard, say what each shard has and run nothing")
	procs := flag.Int("procs", 0, "run the package's tests in this many processes at once, their binary built once; -1 for one a CPU")
	without := flag.String("without", "", "with -procs, leave out the times' file's tests of the source, those with settings of their own, or both: source,own")
	memory := flag.Float64("memory", 0, "with -procs, the GB of memory the processes share: a memory limit for each, half of it a big test's")
	beside := flag.Bool("together", false, "with -procs, run the tests that call t.Parallel in one process, beside the others' processes, and give each process every CPU, as go test does")
	budget := flag.Float64("budget", 0, "with -procs and -times, the CPU seconds the tests may take together, of the machine the times are of; a test far over its own time fails then too")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: testslow [-n N] [-title T] [-v] [-each] [-shard K/N [-plan]] [-procs N [-without KINDS] [-memory GB] [-together] [-budget S]] [-times FILE] -- go test -json ...")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}
	given := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if err := apart(given, *procs != 0, *which != ""); err != nil {
		fmt.Fprintln(os.Stderr, "testslow:", err)
		os.Exit(2)
	}
	// Caught, not ignored, which the command would inherit: the interrupt is
	// the command's to end at, and its output's end testslow's. A termination
	// ends testslow, as it would have uncaught.
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	var stopped atomic.Bool
	args := flag.Args()
	r := report{n: *n, title: *title, verbose: *verbose, each: *each, path: os.Getenv("GITHUB_STEP_SUMMARY"), running: newRunning(), events: os.Getenv(eventsEnv)}
	go r.running.tell(os.Stderr, time.Tick(tellEvery), signals, func() { stopped.Store(true) }, func() { os.Exit(128 + int(syscall.SIGTERM)) })
	if *procs != 0 {
		if *procs < 0 {
			*procs = runtime.NumCPU()
		}
		code, err := runTests(args, *procs, procsOptions{which: *which, times: *times, plan: *plan, without: *without, memory: uint64(*memory * (1 << 30)), beside: *beside, budget: *budget}, r, os.Stdout, &stopped)
		if err != nil {
			fmt.Fprintln(os.Stderr, "testslow:", err)
			code = max(code, 1)
		}
		os.Exit(code)
	}
	var want []string
	if *which != "" {
		var err error
		if args, want, err = pickShard(os.Stdout, args, *which, *times); err != nil {
			fmt.Fprintln(os.Stderr, "testslow:", err)
			os.Exit(1)
		}
	}
	if *plan {
		return
	}
	code, err := run(exec.Command(args[0], args[1:]...), want, r, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "testslow:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

// apart is an error where a flag is given that does nothing without another: a -budget
// that no -procs has seen, above all, holds a run to nothing.
func apart(given map[string]bool, procs, shard bool) error {
	for _, name := range []string{"budget", "without", "memory", "together"} {
		if given[name] && !procs {
			return fmt.Errorf("-%s is of -procs, and does nothing without it", name)
		}
	}
	if given["budget"] && !given["times"] {
		return errors.New("-budget needs -times, whose seconds it is in")
	}
	if given["plan"] && !procs && !shard {
		return errors.New("-plan is of -shard or -procs, and runs nothing")
	}
	return nil
}

// report is what testslow says of a run: how the tests' output is relayed
// (relay's verbose and each), and the summary of its n slowest tests under
// title, in the file path, appended to, or on the standard error where it is
// "".
type report struct {
	n             int
	title         string
	verbose, each bool
	path          string
	running       *running // nil where nobody asks
	// events is the directory the run's events are written to, or "".
	events string

	// What the run took: its processes at once, 0 where the go command ran
	// them, its time and the CPU's.
	procs     int
	wall, cpu time.Duration
}

// write writes the summary of results, whose largest process took peak
// bytes, or none is known where it is negative.
func (r report) write(results []result, peak int64) error {
	var w io.Writer = os.Stderr
	if r.path != "" {
		f, err := os.OpenFile(r.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		w = f
	}
	if err := summary(w, r.title, slowest(results, r.n), peak); err != nil {
		return err
	}
	if r.procs == 0 {
		return nil
	}
	model := cpuModel()
	if model != "" {
		model = " (" + model + ")"
	}
	_, err := fmt.Fprintf(w, "%d processes at once took %.0f s, and %.0f s of CPU: %.1f of %d CPUs busy%s\n\n",
		r.procs, r.wall.Seconds(), r.cpu.Seconds(), r.cpu.Seconds()/max(r.wall.Seconds(), 0.001), runtime.NumCPU(), model)
	return err
}

// relay is relay with r's verbose and each, the events written where r says.
func (r report) relay(from io.Reader, to io.Writer) ([]result, error) {
	v, err := newEvents(r.events, r.title)
	if err != nil {
		return nil, err
	}
	results, err := relay(from, to, r.verbose, r.each, r.running, v)
	return results, errors.Join(err, v.close())
}

// run runs cmd, its output relayed to stdout and its summary written as r
// says. It returns the command's exit code, and an error where that is 0 and
// a test of want did not run.
func run(cmd *exec.Cmd, want []string, r report, stdout io.Writer) (int, error) {
	cmd.Stdin, cmd.Stderr = os.Stdin, os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	results, rerr := r.relay(out, stdout)
	if rerr != nil {
		io.Copy(stdout, out)
	}
	werr := cmd.Wait()
	code := 0
	var exit *exec.ExitError
	switch {
	case errors.As(werr, &exit):
		code = exit.ExitCode()
	case werr != nil:
		return 0, werr
	}
	peak, ok := peakRSS(cmd.ProcessState)
	if !ok {
		peak = -1
	}
	if err := r.write(results, peak); err != nil {
		return 0, err
	}
	if rerr == nil && code == 0 {
		rerr = notRun(want, results)
	}
	return code, rerr
}

// relay copies the tests' output in r to w, as go test without -json
// prints it -- verbose, as go test -v does: every test's; else a test's
// only where it fails or never ends, a panic's or a timeout's, each kept
// apart until then -- and returns how each top-level test ended, of one that
// did not, unended. With each,
// a top-level test that passes or is skipped is a line too, as one that fails
// is, and what is written is not kept back for more. on is told of
// each test, and each event goes to v too.
func relay(r io.Reader, w io.Writer, verbose, each bool, on *running, v *events) ([]result, error) {
	var results []result
	held := map[[2]string]*strings.Builder{}
	// below has each test that has begun and not ended, and the seconds of
	// its subtests, all of which end before it.
	below := map[[2]string]float64{}
	var order [][2]string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<26)
	bw := bufio.NewWriter(w)
	for {
		if each {
			bw.Flush()
		}
		if !sc.Scan() {
			break
		}
		line := sc.Bytes()
		var e event
		if len(line) == 0 || line[0] != '{' || json.Unmarshal(line, &e) != nil {
			bw.Write(line)
			bw.WriteByte('\n')
			continue
		}
		v.add(&e, line)
		k := [2]string{e.Package, e.Test}
		switch e.Action {
		case "run":
			below[k] = 0
			on.begin(k)
		case "output", "build-output":
			if verbose || e.Test == "" {
				bw.WriteString(e.Output)
				continue
			}
			b := held[k]
			if b == nil {
				b = new(strings.Builder)
				held[k] = b
				order = append(order, k)
			}
			b.WriteString(e.Output)
		case "pass", "fail", "skip":
			if b := held[k]; b != nil {
				if e.Action == "fail" {
					bw.WriteString(b.String())
				}
				delete(held, k)
			}
			on.end(k)
			whole := max(e.Elapsed, below[k])
			delete(below, k)
			// The test it is of: a subtest's own name may have a slash.
			for of := e.Test; strings.Contains(of, "/"); {
				of = of[:strings.LastIndexByte(of, '/')]
				if s, ok := below[[2]string{e.Package, of}]; ok {
					below[[2]string{e.Package, of}] = s + whole
					break
				}
			}
			if e.Test != "" && !strings.Contains(e.Test, "/") {
				if each && !verbose && e.Action != "fail" {
					fmt.Fprintf(bw, "--- %s: %s (%.2fs)\n", strings.ToUpper(e.Action), e.Test, whole)
				}
				results = append(results, result{pkg: e.Package, test: e.Test, action: e.Action, elapsed: e.Elapsed, whole: whole})
			}
		}
	}
	ended := map[[2]string]bool{}
	for _, r := range results {
		ended[[2]string{r.pkg, r.test}] = true
	}
	for _, k := range order {
		if b := held[k]; b != nil {
			bw.WriteString(b.String())
			k[1], _, _ = strings.Cut(k[1], "/")
			if !ended[k] {
				ended[k] = true
				results = append(results, result{pkg: k[0], test: k[1], action: unended})
			}
		}
	}
	if err := sc.Err(); err != nil {
		bw.Flush()
		return results, err
	}
	return results, bw.Flush()
}

// slowest is the n tests of results that took longest, longest first.
func slowest(results []result, n int) []result {
	s := append([]result(nil), results...)
	sort.SliceStable(s, func(i, j int) bool { return s[i].whole > s[j].whole })
	return s[:min(n, len(s))]
}

// summary writes the tests s as a Markdown table under title, and the
// command's peak memory, peak bytes, where it is not negative.
func summary(w io.Writer, title string, s []result, peak int64) error {
	var b strings.Builder
	if title != "" {
		fmt.Fprintf(&b, "#### Slowest tests: %s\n\n", title)
	} else {
		b.WriteString("#### Slowest tests\n\n")
	}
	if len(s) == 0 {
		b.WriteString("No test ran.\n\n")
	} else {
		b.WriteString("| Test | Package | Seconds | Result |\n|---|---|--:|---|\n")
		for _, r := range s {
			fmt.Fprintf(&b, "| %s | %s | %.2f | %s |\n", r.test, r.pkg, r.whole, r.action)
		}
		b.WriteString("\n")
	}
	if peak >= 0 {
		fmt.Fprintf(&b, "Peak memory of a process of the command: %.0f MB\n\n", float64(peak)/(1<<20))
	}
	_, err := io.WriteString(w, b.String())
	return err
}

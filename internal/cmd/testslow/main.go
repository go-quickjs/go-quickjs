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
// A test is a top-level test, its subtests' time its own; each is listed
// with its package and how it ended. Lines that are not JSON -- what the
// go command prints of a build that failed -- are passed through, and the
// command's standard error is its own. The peak memory is the largest
// resident set of the command and every process it waited for, the test
// binaries among them, as wait4 reports it to /usr/bin/time (-v on Linux,
// -l on macOS); on other systems none is given. testslow exits as the
// command did. An interrupt sent to their process group ends the command,
// and testslow prints what it had relayed: the tests that had not ended,
// with their output so far, and the slowest of those that had.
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
	"sort"
	"strings"
)

// event is a test2json event, the fields testslow reads.
type event struct {
	Action  string
	Package string
	Test    string
	Elapsed float64
	Output  string
}

// result is a top-level test's end: its package, name, seconds and how it
// ended (pass, fail or skip).
type result struct {
	pkg, test, action string
	elapsed           float64
}

func main() {
	n := flag.Int("n", 10, "how many of the slowest tests to list")
	title := flag.String("title", "", "the table's heading: the step's command, say")
	verbose := flag.Bool("v", false, "write every test's output, as go test -v does")
	each := flag.Bool("each", false, "write a line as each top-level test ends, and everything as it comes: what a job cut short was at")
	which := flag.String("shard", "", "run one part of the package's tests alone: 1/2 the first of two")
	times := flag.String("times", "", "with -shard, a file of the longest tests and their seconds")
	plan := flag.Bool("plan", false, "with -shard, say what each shard has and run nothing")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: testslow [-n N] [-title T] [-v] [-each] [-shard K/N [-times FILE] [-plan]] -- go test -json ...")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}
	// Caught, not ignored, which the command would inherit: the interrupt is
	// the command's to end at, and its output's end testslow's.
	signal.Notify(make(chan os.Signal, 1), os.Interrupt)
	args := flag.Args()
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
	code, err := run(exec.Command(args[0], args[1:]...), want, *n, *title, *verbose, *each, os.Stdout, os.Getenv("GITHUB_STEP_SUMMARY"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "testslow:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

// run runs cmd, its output relayed to stdout (relay's verbose and each) and
// its n slowest tests and peak memory summarised under title, in the file
// summaryPath, appended to, or on the standard error where it is "". It
// returns the command's exit code, and an error where that is 0 and a test of
// want did not run.
func run(cmd *exec.Cmd, want []string, n int, title string, verbose, each bool, stdout io.Writer, summaryPath string) (int, error) {
	cmd.Stdin, cmd.Stderr = os.Stdin, os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	results, rerr := relay(out, stdout, verbose, each)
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
	var w io.Writer = os.Stderr
	if summaryPath != "" {
		f, err := os.OpenFile(summaryPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return 0, err
		}
		defer f.Close()
		w = f
	}
	if err := summary(w, title, slowest(results, n), peak); err != nil {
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
// apart until then -- and returns how each top-level test ended. With each,
// a top-level test that passes or is skipped is a line too, as one that fails
// is, and what is written is not kept back for more.
func relay(r io.Reader, w io.Writer, verbose, each bool) ([]result, error) {
	var results []result
	held := map[[2]string]*strings.Builder{}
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
		k := [2]string{e.Package, e.Test}
		switch e.Action {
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
			if e.Test != "" && !strings.Contains(e.Test, "/") {
				if each && !verbose && e.Action != "fail" {
					fmt.Fprintf(bw, "--- %s: %s (%.2fs)\n", strings.ToUpper(e.Action), e.Test, e.Elapsed)
				}
				results = append(results, result{pkg: e.Package, test: e.Test, action: e.Action, elapsed: e.Elapsed})
			}
		}
	}
	for _, k := range order {
		if b := held[k]; b != nil {
			bw.WriteString(b.String())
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
	sort.SliceStable(s, func(i, j int) bool { return s[i].elapsed > s[j].elapsed })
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
			fmt.Fprintf(&b, "| %s | %s | %.2f | %s |\n", r.test, r.pkg, r.elapsed, r.action)
		}
		b.WriteString("\n")
	}
	if peak >= 0 {
		fmt.Fprintf(&b, "Peak memory of a process of the command: %.0f MB\n\n", float64(peak)/(1<<20))
	}
	_, err := io.WriteString(w, b.String())
	return err
}

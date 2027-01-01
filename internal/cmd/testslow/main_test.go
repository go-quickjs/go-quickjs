package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// testslow passes the tests' output through as go test -v prints it,
// lines that are not JSON among it, and lists the top-level tests that
// took longest, longest first, their subtests' time their own.
func TestRelayAndSlowest(t *testing.T) {
	t.Parallel()
	in := strings.Join([]string{
		`{"Action":"start","Package":"p"}`,
		`{"Action":"run","Package":"p","Test":"TestA"}`,
		`{"Action":"output","Package":"p","Test":"TestA","Output":"=== RUN   TestA\n"}`,
		`{"Action":"output","Package":"p","Test":"TestA/sub","Output":"    a_test.go:9: hello\n"}`,
		`{"Action":"pass","Package":"p","Test":"TestA/sub","Elapsed":9.5}`,
		`{"Action":"pass","Package":"p","Test":"TestA","Elapsed":10}`,
		`# p [p.test]`,
		`{"Action":"fail","Package":"q","Test":"TestB","Elapsed":3.25}`,
		`{"Action":"skip","Package":"q","Test":"TestC","Elapsed":0}`,
		`{"Action":"build-output","ImportPath":"r","Output":"r.go:1: oops\n"}`,
		`{"Action":"pass","Package":"r","Test":"TestD","Elapsed":7}`,
		`{"Action":"output","Package":"p","Output":"ok  \tp\t10.0s\n"}`,
		`{"Action":"pass","Package":"p","Elapsed":10}`,
	}, "\n")
	var out strings.Builder
	results, err := relay(strings.NewReader(in), &out, true, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	const wantOut = "=== RUN   TestA\n    a_test.go:9: hello\n# p [p.test]\nr.go:1: oops\nok  \tp\t10.0s\n"
	if out.String() != wantOut {
		t.Errorf("output %q, want %q", out.String(), wantOut)
	}
	var sum strings.Builder
	if err := summary(&sum, "vm", slowest(results, 2), 3<<20); err != nil {
		t.Fatal(err)
	}
	const wantSum = "#### Slowest tests: vm\n\n| Test | Package | Seconds | Result |\n|---|---|--:|---|\n" +
		"| TestA | p | 10.00 | pass |\n| TestD | r | 7.00 | pass |\n\nPeak memory of a process of the command: 3 MB\n\n"
	if sum.String() != wantSum {
		t.Errorf("summary %q, want %q", sum.String(), wantSum)
	}
	if got := slowest(results, 10); len(got) != 4 || got[2].test != "TestB" || got[2].action != "fail" || got[3].test != "TestC" {
		t.Errorf("slowest of all: %+v", got)
	}
	sum.Reset()
	if err := summary(&sum, "", nil, -1); err != nil || sum.String() != "#### Slowest tests\n\nNo test ran.\n\n" {
		t.Errorf("summary of none %q, %v", sum.String(), err)
	}
}

// A test's whole time is its own or its subtests' together, where that is
// more, as it is where they are parallel; a subtest is of the test that ran
// it, whatever slashes its name has.
func TestRelayWhole(t *testing.T) {
	t.Parallel()
	in := strings.Join([]string{
		`{"Action":"run","Package":"p","Test":"TestA"}`,
		`{"Action":"run","Package":"p","Test":"TestA/x"}`,
		`{"Action":"run","Package":"p","Test":"TestA/x/1"}`,
		`{"Action":"run","Package":"p","Test":"TestA/x/2"}`,
		`{"Action":"run","Package":"p","Test":"TestA/y/1"}`,
		`{"Action":"run","Package":"p","Test":"TestB"}`,
		`{"Action":"run","Package":"p","Test":"TestB/x"}`,
		`{"Action":"pass","Package":"p","Test":"TestA/x/1","Elapsed":4}`,
		`{"Action":"pass","Package":"p","Test":"TestA/x/2","Elapsed":5}`,
		`{"Action":"pass","Package":"p","Test":"TestA/x","Elapsed":0}`,
		`{"Action":"pass","Package":"p","Test":"TestA/y/1","Elapsed":2}`,
		`{"Action":"pass","Package":"p","Test":"TestA","Elapsed":1}`,
		`{"Action":"pass","Package":"p","Test":"TestB/x","Elapsed":2}`,
		`{"Action":"pass","Package":"p","Test":"TestB","Elapsed":3}`,
	}, "\n")
	results, err := relay(strings.NewReader(in), new(strings.Builder), false, false, nil, nil)
	if err != nil || len(results) != 2 || results[0].whole != 11 || results[0].elapsed != 1 || results[1].whole != 3 {
		t.Errorf("%+v, %v; want 11 s of TestA and 3 of TestB", results, err)
	}
	// The table is by it: a times' file is made from the table, and one that
	// had none for the parallel tests put twelve minutes of them in one shard.
	var sum strings.Builder
	if err := summary(&sum, "", slowest(results, 1), -1); err != nil || !strings.Contains(sum.String(), "| TestA | p | 11.00 | pass |") {
		t.Errorf("summary %q, %v", sum.String(), err)
	}
}

// Without -v, a test's output is written only where it fails, or where it
// never ends, after the rest, as go test without -v writes it; a package's
// always.
func TestRelayQuiet(t *testing.T) {
	t.Parallel()
	in := strings.Join([]string{
		`{"Action":"output","Package":"p","Test":"TestA","Output":"=== RUN   TestA\n"}`,
		`{"Action":"output","Package":"p","Test":"TestB","Output":"=== RUN   TestB\n"}`,
		`{"Action":"output","Package":"p","Test":"TestB","Output":"    b_test.go:3: bad\n"}`,
		`{"Action":"output","Package":"p","Test":"TestA","Output":"--- PASS: TestA (0.00s)\n"}`,
		`{"Action":"pass","Package":"p","Test":"TestA","Elapsed":0}`,
		`{"Action":"output","Package":"p","Test":"TestC","Output":"panic: boom\n"}`,
		`{"Action":"output","Package":"p","Test":"TestB","Output":"--- FAIL: TestB (0.00s)\n"}`,
		`{"Action":"fail","Package":"p","Test":"TestB","Elapsed":0}`,
		`{"Action":"output","Package":"p","Output":"FAIL\tp\t0.1s\n"}`,
		`{"Action":"fail","Package":"p","Elapsed":0.1}`,
	}, "\n")
	var out strings.Builder
	if _, err := relay(strings.NewReader(in), &out, false, false, nil, nil); err != nil {
		t.Fatal(err)
	}
	const want = "=== RUN   TestB\n    b_test.go:3: bad\n--- FAIL: TestB (0.00s)\nFAIL\tp\t0.1s\npanic: boom\n"
	if out.String() != want {
		t.Errorf("output %q, want %q", out.String(), want)
	}
}

// With -each, a top-level test is a line as it ends, which is written before
// the next event is read: the reader below hands out an event only once what
// the one before it writes is there.
func TestRelayEach(t *testing.T) {
	t.Parallel()
	var out strings.Builder
	steps := []struct{ in, want string }{
		{`{"Action":"output","Package":"p","Test":"TestA","Output":"=== RUN   TestA\n"}`, ""},
		{`{"Action":"pass","Package":"p","Test":"TestA/sub","Elapsed":1}`, ""},
		{`{"Action":"pass","Package":"p","Test":"TestA","Elapsed":1.25}`, "--- PASS: TestA (1.25s)\n"},
		{`{"Action":"skip","Package":"p","Test":"TestB","Elapsed":0}`, "--- SKIP: TestB (0.00s)\n"},
		{`{"Action":"output","Package":"p","Test":"TestC","Output":"--- FAIL: TestC (0.50s)\n"}`, ""},
		{`{"Action":"fail","Package":"p","Test":"TestC","Elapsed":0.5}`, "--- FAIL: TestC (0.50s)\n"},
		{`{"Action":"output","Package":"p","Output":"FAIL\tp\t2s\n"}`, "FAIL\tp\t2s\n"},
		{`# p [p.test]`, "# p [p.test]\n"},
	}
	var want string
	n := 0
	r := readerFunc(func(b []byte) (int, error) {
		if out.String() != want {
			t.Errorf("after %d events the output is %q, want %q", n, out.String(), want)
		}
		if n == len(steps) {
			return 0, io.EOF
		}
		want += steps[n].want
		n++
		return copy(b, steps[n-1].in+"\n"), nil
	})
	if results, err := relay(r, &out, false, true, nil, nil); err != nil || len(results) != 3 {
		t.Errorf("%d results, %v; want 3", len(results), err)
	}
}

// What runs is told at each tick and each signal, by name and for how long: a
// test that has begun and not ended, the longest first, and no subtest.
func TestTellsWhatRuns(t *testing.T) {
	t.Parallel()
	on := newRunning()
	in := strings.Join([]string{
		`{"Action":"run","Package":"p","Test":"TestB"}`,
		`{"Action":"run","Package":"p","Test":"TestB/x"}`,
		`{"Action":"run","Package":"p","Test":"TestC"}`,
		`{"Action":"pass","Package":"p","Test":"TestC","Elapsed":1}`,
		`{"Action":"run","Package":"p","Test":"TestA"}`,
		`{"Action":"pass","Package":"p","Test":"TestB/x","Elapsed":1}`,
		`{"Action":"pass","Package":"p","Elapsed":1}`,
	}, "\n")
	if _, err := relay(strings.NewReader(in), io.Discard, false, false, on, nil); err != nil {
		t.Fatal(err)
	}
	on.mu.Lock()
	on.start = on.start.Add(-time.Hour)
	on.began[[2]string{"p", "TestB"}] = time.Now().Add(-10 * time.Minute)
	on.began[[2]string{"p", "TestA"}] = time.Now().Add(-5 * time.Minute)
	on.mu.Unlock()
	var out strings.Builder
	ticks, signals := make(chan time.Time), make(chan os.Signal)
	stops, ends := 0, 0
	done := make(chan bool)
	go func() {
		on.tell(&out, ticks, signals, func() { stops++ }, func() { ends++ })
		done <- true
	}()
	ticks <- time.Now()
	signals <- os.Interrupt
	signals <- syscall.SIGTERM
	close(ticks)
	<-done
	line := `after 36\d\d s 1 tests have ended, and 2 run: TestB for 6\d\d s, TestA for 3\d\d s\n`
	want := `^testslow: ` + line + `testslow: interrupt: ` + line + `testslow: terminated: ` + line + `$`
	if !regexp.MustCompile(want).MatchString(out.String()) || stops != 1 || ends != 1 {
		t.Errorf("%d stops, %d ends, and it says\n%s", stops, ends, out.String())
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(b []byte) (int, error) { return f(b) }

// testslowChild is the environment variable that has the test binary act
// as the command testslow runs (TestRunsTheCommand).
const testslowChild = "TESTSLOW_TEST_CHILD"

func TestMain(m *testing.M) {
	if os.Getenv(testslowChild) != "" {
		fmt.Println(`{"Action":"output","Package":"p","Test":"TestE","Output":"=== RUN   TestE\n"}`)
		fmt.Println(`{"Action":"fail","Package":"p","Test":"TestE","Elapsed":1.5}`)
		os.Exit(3)
	}
	os.Exit(m.Run())
}

// testslow runs the command, relays its output, appends its summary to
// the file it is given, its peak memory in it where the system reports
// one, and gives back the command's exit code.
func TestRunsTheCommand(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "summary.md")
	if err := os.WriteFile(path, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), testslowChild+"=1")
	code, err := run(cmd, nil, report{n: 10, title: "child", verbose: true, path: path}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if code != 3 || out.String() != "=== RUN   TestE\n" {
		t.Errorf("exit %d, output %q; want 3, the child's", code, out.String())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.HasPrefix(s, "before\n#### Slowest tests: child\n") || !strings.Contains(s, "| TestE | p | 1.50 | fail |") {
		t.Errorf("summary %q", s)
	}
	if peak := strings.Contains(s, "Peak memory of a process of the command: "); peak != (runtime.GOOS == "linux" || runtime.GOOS == "darwin") {
		t.Errorf("summary %q: peak memory given %v on %s", s, peak, runtime.GOOS)
	}
}

// A test that had a process of its own is told by what that took, any other
// by its seconds.
func TestTableInSpent(t *testing.T) {
	t.Parallel()
	results := []result{{test: "TestAlone", whole: 30, elapsed: 1}, {test: "TestBeside", whole: 20, elapsed: 20}}
	inSpent(results, map[string]float64{"TestAlone": 12})
	if got := slowest(results, 2); got[0].test != "TestBeside" || got[0].whole != 20 || got[1].whole != 12 {
		t.Errorf("%+v, want TestBeside of 20 s and TestAlone of 12", got)
	}
}

// A flag that another has to be there for is an error without it, and not left out in
// silence.
func TestFlagsThatNeedAnother(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		given        string
		procs, shard bool
		ok           bool
	}{
		{"", false, false, true},
		{"budget times memory without together", true, false, true},
		{"budget times", false, false, false},
		{"budget", true, false, false},
		{"without times", false, true, false},
		{"memory", false, false, false},
		{"together", false, false, false},
		{"plan", false, true, true},
		{"plan", false, false, false},
	} {
		given := map[string]bool{}
		for _, f := range strings.Fields(c.given) {
			given[f] = true
		}
		if err := apart(given, c.procs, c.shard); (err == nil) != c.ok {
			t.Errorf("-%s, -procs %v, -shard %v: %v", c.given, c.procs, c.shard, err)
		}
	}
}

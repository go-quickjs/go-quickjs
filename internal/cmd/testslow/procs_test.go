package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestParseGoTest(t *testing.T) {
	t.Parallel()
	got, err := parseGoTest([]string{"go", "-C", "d", "test", "-json", "-exec", "env A=1", "-tags", "x,y", "-gcflags=all=-d=checkptr=2", "-short", "-count=1", "-timeout", "45m", "./p", "-run", "A|B", "-skip=C"})
	want := goTest{
		goCmd: []string{"go", "-C", "d"}, build: []string{"-tags=x,y", "-gcflags=all=-d=checkptr=2"},
		test: []string{"-test.short", "-test.count=1", "-test.timeout=45m"}, exec: []string{"env", "A=1"},
		run: "A|B", skip: "C", pkg: "./p",
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, %v; want %+v", got, err, want)
	}
	if names, err := got.picked([]string{"TestA", "TestBC", "TestD", "TestB"}); err != nil || !slices.Equal(names, []string{"TestA", "TestB"}) {
		t.Errorf("picked %v, %v", names, err)
	}
	for _, bad := range []string{"env", "go test -json", "go test ./p ./q", "go test ./...", "go test -fuzz X ./p", "go test ./p -run", "go test ./p -run A/b"} {
		if g, err := parseGoTest(strings.Fields(bad)); err == nil {
			t.Errorf("%s gives %+v", bad, g)
		}
	}
}

// Every test is in one batch, or among those that run at the end; of the big
// ones no two are out at once, however many ask, and one is begun once the
// other has ended.
func TestPlanAndQueue(t *testing.T) {
	t.Parallel()
	times := []timed{{name: "TestSlow", seconds: 3}, {name: "TestBig", seconds: 1, kind: big}, {name: "TestClock", seconds: 2, kind: alone}, {name: "TestSlower", seconds: 9}, {name: "TestHuge", seconds: 2, kind: big}, {name: "TestGone", seconds: 5}}
	names := []string{"TestSlow", "TestBig", "TestClock", "TestSlower", "TestHuge"}
	for i := range 100 {
		names = append(names, fmt.Sprintf("Test%d", i))
	}
	batches, last := plan(names, times, nil, 4)
	if !slices.Equal(last.names, []string{"TestClock"}) {
		t.Errorf("at the end %v", last.names)
	}
	var first []string
	var timedOnes []batch
	seen := slices.Clone(last.names)
	for _, b := range batches {
		if b.seconds != 0 {
			timedOnes = append(timedOnes, b)
			first = append(first, b.names...)
		}
		seen = append(seen, b.names...)
	}
	if want := []string{"TestHuge", "TestBig", "TestSlower", "TestSlow"}; !slices.Equal(first, want) {
		t.Errorf("begun first %v, want %v", first, want)
	}
	slices.Sort(seen)
	slices.Sort(names)
	if !slices.Equal(seen, names) {
		t.Errorf("batches of %d tests for %d", len(seen), len(names))
	}

	q := &queue{batches: timedOnes}
	q.cond = sync.NewCond(&q.mu)
	a, _ := q.next()
	b, _ := q.next()
	c, _ := q.next()
	if a.names[0] != "TestHuge" || b.names[0] != "TestSlower" || c.names[0] != "TestSlow" {
		t.Errorf("begun %v, %v and %v", a.names, b.names, c.names)
	}
	next := make(chan batch)
	go func() {
		b, _ := q.next()
		next <- b
	}()
	q.ended(b)
	select {
	case b := <-next:
		t.Errorf("%v begun beside %v", b.names, a.names)
	default:
	}
	q.ended(a)
	if b := <-next; b.names[0] != "TestBig" {
		t.Errorf("begun %v", b.names)
	}
	if b, ok := q.next(); ok {
		t.Errorf("begun %v past the last", b.names)
	}
}

// procsModule writes a module of one package, p, in a directory of its own:
// 47 tests, of which TestBad does what bad says. It gives the go test command
// that runs it.
func procsModule(t *testing.T, bad string) []string {
	t.Helper()
	dir := t.TempDir()
	src := `package p

import (
	"flag"
	"os"
	"testing"
	"time"
)

var _ = os.Args
var _ = time.Now

func TestLong(t *testing.T)   { t.Run("sub", func(t *testing.T) { t.Parallel() }) }
func TestLonger(t *testing.T) { t.Skip() }
func TestClock(t *testing.T)  {}
func TestShort(t *testing.T) {
	if !testing.Short() || flag.Lookup("test.parallel").Value.String() != "3" {
		t.Error("the flags")
	}
}
func TestBad(t *testing.T) {
	` + bad + `
}
func TestBadToo(t *testing.T) {}
func FuzzSeeds(f *testing.F) { f.Add(1); f.Fuzz(func(t *testing.T, i int) {}) }
`
	for i := range 40 {
		src += fmt.Sprintf("func Test%d(t *testing.T) { t.Parallel() }\n", i)
	}
	for name, s := range map[string]string{"go.mod": "module p\n\ngo 1.25\n", "p_test.go": src} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"go", "-C", dir, "test", "-json", "-short", "-parallel", "3", "-count=1", "-timeout", "10s", "."}
}

// procsRun is runTests of args in three processes, a run a shard of shards:
// how often each test ended, what the runs wrote and how they failed.
func procsRun(t *testing.T, args []string, shards ...string) (ran map[string]int, out string, errs []string) {
	t.Helper()
	dir := t.TempDir()
	times := filepath.Join(dir, "times.txt")
	if err := os.WriteFile(times, []byte("TestLonger 9\nTestLong 5 big\nTestClock 3 alone\nTestGone 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ran = map[string]int{}
	var all strings.Builder
	for i, which := range shards {
		sum := filepath.Join(dir, fmt.Sprint("summary", i))
		code, err := runTests(args, 3, procsOptions{which: which, times: times, memory: 1 << 32}, report{n: 10, title: "p", each: true, path: sum}, &all, new(atomic.Bool))
		if code != 0 || err != nil {
			errs = append(errs, fmt.Sprintf("%d %v", code, err))
		}
		if b, err := os.ReadFile(sum); err != nil || !strings.Contains(string(b), "3 processes at once took ") {
			t.Errorf("summary %q, %v", b, err)
		}
	}
	for _, m := range regexp.MustCompile(`(?m)^--- (?:PASS|SKIP|FAIL): (\S+)`).FindAllStringSubmatch(all.String(), -1) {
		ran[m[1]]++
	}
	return ran, all.String(), errs
}

// The processes run each of a package's tests once between them, whole and
// in shards, and those of -run alone where the command has one. A test that
// -skip leaves out is not said to be none of the build.
func TestProcsRunEveryTestOnce(t *testing.T) {
	t.Parallel()
	args := procsModule(t, "")
	for _, shards := range [][]string{{""}, {"1/2", "2/2"}} {
		ran, out, errs := procsRun(t, args, shards...)
		if len(ran) != 47 || len(errs) != 0 || strings.Contains(out, "PASS\n") || strings.Count(out, "\nok  \tp\t") != len(shards) {
			t.Errorf("%d tests ran, %v:\n%s", len(ran), errs, out)
		}
		for name, n := range ran {
			if n != 1 {
				t.Errorf("%s ran %d times", name, n)
			}
		}
	}
	args = append(args, "-run", "Long|Clock", "-skip", "Longer")
	for _, shards := range [][]string{{""}, {"1/2", "2/2"}} {
		ran, out, errs := procsRun(t, args, shards...)
		if len(ran) != 2 || ran["TestLong"] != 1 || ran["TestClock"] != 1 || len(errs) != 0 {
			t.Errorf("-run, shards %q: %v, %v", shards, ran, errs)
		}
		if gone := strings.Count(out, "TestGone has a time in "); strings.Contains(out, "TestLonger has a time") || (gone == 2) != (len(shards) == 2) {
			t.Errorf("-run, shards %q:\n%s", shards, out)
		}
	}
}

// The native boundary's jobs run each shard of each of its lanes once on every
// runner: a shard that none has would leave its tests out and fail nothing.
func TestNativeLanesRunEveryShard(t *testing.T) {
	t.Parallel()
	ci, err := os.ReadFile("../../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	ran := map[string]map[string]int{}
	for _, m := range regexp.MustCompile(`(?m)^ *- \{ os: (\S+), lanes: ([^}]*) \}\r?$`).FindAllStringSubmatch(string(ci), -1) {
		if ran[m[1]] == nil {
			ran[m[1]] = map[string]int{}
		}
		for lane := range strings.SplitSeq(m[2], "+") {
			ran[m[1]][strings.TrimSpace(lane)]++
		}
	}
	want := map[string]int{"execution": 1, "cross-checks 1/2": 1, "cross-checks 2/2": 1, "checkptr 1/2": 1, "checkptr 2/2": 1}
	if len(ran) != 4 {
		t.Errorf("the native boundary has %d runners, not 4", len(ran))
	}
	for runner, lanes := range ran {
		if !maps.Equal(lanes, want) {
			t.Errorf("%s runs %v, not %v", runner, lanes, want)
		}
	}
}

// With -together the parallel tests are one process's, each once, with all the
// CPUs; a big one that is parallel stays a process of its own, and a test
// parallel in a subtest alone is no parallel one.
func TestProcsTogether(t *testing.T) {
	t.Parallel()
	args := procsModule(t, "")
	times := filepath.Join(t.TempDir(), "times.txt")
	if err := os.WriteFile(times, []byte("Test7 5 big\nTest9 4\nTestLong 9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	r := report{n: 1, each: true, path: filepath.Join(t.TempDir(), "summary")}
	if code, err := runTests(args, 3, procsOptions{times: times, memory: 1 << 32, beside: true}, r, &out, new(atomic.Bool)); code != 0 || err != nil {
		t.Fatalf("%d, %v:\n%s", code, err, out.String())
	}
	if n := strings.Count(out.String(), "\n--- "); n != 47 {
		t.Errorf("%d tests ran, not 47", n)
	}
	for _, want := range []string{"the 39 parallel tests, in ", "\nTest7: ", "\nTestLong: "} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "\nTest9: ") {
		t.Error("Test9 had a process of its own")
	}
}

// A test that fails, panics, hangs past the timeout, ends its process or has
// it killed, as a system out of memory does, fails the run. What it printed
// is there, its name, and the command that repeats its process; every test
// outside its process has run.
func TestProcsFail(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, bad string
		prints    string
		ends      bool
	}{
		{"fails", `t.Error("oops")`, "p_test.go:22: oops\n--- FAIL: TestBad ", true},
		{"panics", `panic("oops")`, "panic: oops", false},
		{"hangs", `time.Sleep(time.Hour)`, "panic: test timed out after 10s", false},
		{"exits", `println("oops"); os.Exit(7)`, "oops\n", false},
		{"killed", `println("oops"); p, _ := os.FindProcess(os.Getpid()); p.Kill(); select {}`, "oops\n", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ran, out, errs := procsRun(t, procsModule(t, c.bad), "")
			if !strings.Contains(out, c.prints) || !strings.Contains(out, "\nFAIL\tp\t") {
				t.Errorf("output:\n%s", out)
			}
			if !regexp.MustCompile(`; to repeat it:\n\t.*GOMEMLIMIT=1073741824 go -C .* test -short -parallel=3 -count=1 -timeout=10s -run='\^\(.*\bTestBad\b.*\)\$' \.\n`).MatchString(out) {
				t.Errorf("no command to repeat it:\n%s", out)
			}
			if len(errs) != 1 || !strings.HasPrefix(errs[0], "1 ") {
				t.Fatalf("the run's failure: %q", errs)
			}
			if named := regexp.MustCompile(`began and did not end: .*\bTestBad\b`).MatchString(errs[0]); named == c.ends && !(c.ends && ran["TestBad"] == 1) {
				t.Errorf("TestBad is not named: %q", errs)
			}
			if len(ran) < 40 || ran["TestLong"] != 1 || ran["TestClock"] != 1 {
				t.Errorf("only %d tests ran: %v", len(ran), ran)
			}
		})
	}
}

// The tests of internal/vm that read clocks or set GOMAXPROCS, by the reason
// they give for being serial, are the times' file's to run alone: a process
// of its own gives such a test a collector and hooks of its own, not a
// machine.
func TestClockTestsRunAlone(t *testing.T) {
	t.Parallel()
	times, err := readTimesFile("../../../.github/vm-stress-times.txt")
	if err != nil {
		t.Fatal(err)
	}
	kind := map[string]string{}
	for _, x := range times {
		kind[x.name] = x.kind
	}
	files, err := filepath.Glob("../../vm/*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("%d test files of internal/vm, %v", len(files), err)
	}
	// A test's own reason, a tab in, to the comment's end.
	serial := regexp.MustCompile(`(?m)^func (Test[\pL\pN_]*)\(|^\t// Serial: ((?:.*\n(?:\t// )?)*?)(?:\t[^/]|\n|$)`)
	clock := regexp.MustCompile(`\bdeadline|\btimed\b|\btimes the\b|\bbounded time\b|\bGOMAXPROCS\b|\bCPU's features\b`)
	found := 0
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		test := ""
		for _, m := range serial.FindAllSubmatch(b, -1) {
			if len(m[1]) != 0 {
				test = string(m[1])
				continue
			}
			if !clock.Match(m[2]) {
				continue
			}
			found++
			if kind[test] != alone {
				t.Errorf("%s: %s is serial for time's or the CPUs' sake (%q): give it a line \"%s SECONDS alone\" in .github/vm-stress-times.txt", filepath.Base(name), test, strings.TrimSpace(string(m[2])), test)
			}
		}
	}
	if found < 10 {
		t.Errorf("only %d tests found that read clocks", found)
	}
}

// -without leaves the kinds it names out, and no kind it does not know.
func TestWithout(t *testing.T) {
	t.Parallel()
	names := []string{"TestA", "TestGenerated", "TestB", "TestOwn", "TestOwnBig"}
	times := []timed{{name: "TestGenerated", seconds: 3, kind: source}, {name: "TestB", seconds: 1, kind: big}, {name: "TestGone", seconds: 1, kind: source},
		{name: "TestOwn", seconds: 1, own: true}, {name: "TestOwnBig", seconds: 1, kind: big, own: true}}
	for kinds, want := range map[string][]string{
		"source":     {"TestA", "TestB", "TestOwn", "TestOwnBig"},
		"own":        {"TestA", "TestGenerated", "TestB"},
		"source,own": {"TestA", "TestB"},
	} {
		if rest, left, err := without(names, times, kinds); !slices.Equal(rest, want) || left != len(names)-len(want) || err != nil {
			t.Errorf("-without %s: %v and %d left out, %v", kinds, rest, left, err)
		}
	}
	if _, _, err := without(names, times, "big"); err == nil {
		t.Error("-without big: no error")
	}
}

// Every test the lanes under the stress may leave out as one with settings of
// its own runs in the execution lane, which has every system: whole, not
// -short.
func TestOwnTestsRunInTheExecutionLane(t *testing.T) {
	t.Parallel()
	ci, err := os.ReadFile("../../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^ *vm \d+ "native execution, the VM's" (.*) -run '([^']*)'(?: &&|; } \|\| bad=1)?\r?$`).FindStringSubmatch(string(ci))
	if m == nil || strings.Contains(m[1], "own") || strings.Contains(m[1], "short") || strings.Contains(m[1], "skip") {
		t.Fatalf("ci.yml has no command of the execution lane that runs all of -run's tests: %q", m)
	}
	run := regexp.MustCompile(m[2])
	times, err := readTimesFile("../../../.github/vm-stress-times.txt")
	if err != nil {
		t.Fatal(err)
	}
	owns := 0
	for _, x := range times {
		if x.own {
			owns++
			if !run.MatchString(x.name) {
				t.Errorf("%s is \"own\" in .github/vm-stress-times.txt, and the execution lane's -run '%s' does not pick it", x.name, m[2])
			}
		}
	}
	if owns == 0 {
		t.Error("no test is \"own\"")
	}
}

// The tests without a time begin all through a run, as many in each quarter of the
// seconds that the others take, and in the same places each time.
func TestPlanSpreadsTheRest(t *testing.T) {
	t.Parallel()
	var times []timed
	var names []string
	all := 0.0
	for i := range 80 {
		s := float64(80 - i)
		all += s
		times = append(times, timed{name: fmt.Sprintf("TestTimed%d", i), seconds: s})
		names = append(names, fmt.Sprintf("TestTimed%d", i))
	}
	for i := range 640 {
		names = append(names, fmt.Sprintf("Test%d", i))
	}
	batches, _ := plan(names, times, nil, 4)
	var in [4]int
	begun := 0.0
	for _, b := range batches {
		if begun += b.seconds; b.seconds == 0 {
			in[min(3, int(4*begun/all))] += len(b.names)
		}
	}
	for q, n := range in {
		if n < 120 || n > 200 {
			t.Errorf("%d of 640 tests without a time begin in quarter %d of the run: %v", n, q+1, in)
		}
	}
	again, _ := plan(names, times, nil, 4)
	if !reflect.DeepEqual(again, batches) {
		t.Error("the same tests in another order")
	}
	if none, _ := plan(names[80:], times, nil, 4); len(none) != 32 {
		t.Errorf("%d batches of 640 tests, none with a time", len(none))
	}
}

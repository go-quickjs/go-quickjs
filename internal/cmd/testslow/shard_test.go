package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Every test is in one shard: those with a time dealt out by it, the longest
// first, and any other, whatever its name ends in, by its name's last
// character; and no change to the times moves one of these.
func TestPlanShards(t *testing.T) {
	t.Parallel()
	names := []string{"TestSlow", "TestSlower", "TestSlowest", "TestSlow2", "ExampleRun", "FuzzRun", "TestÉté", "Test数"}
	for i := range len(lastName) {
		names = append(names, "TestEnds"+lastName[i:i+1])
	}
	times := []timed{{name: "TestSlow", seconds: 3}, {name: "TestSlowest", seconds: 9}, {name: "TestGone", seconds: 100}, {name: "TestSlower", seconds: 5}, {name: "TestSlow2", seconds: 3}}
	for n := 1; n <= 9; n++ {
		shards, gone := planShards(names, times, n)
		in, err := split(names, shards)
		if err != nil {
			t.Errorf("%d shards: %v", n, err)
		}
		if len(shards) != n || !slices.Equal(gone, []string{"TestGone"}) {
			t.Errorf("%d shards for %d, tests that are gone %v", len(shards), n, gone)
		}
		if n != 2 {
			continue
		}
		// 9, then 5, 3 and 3.
		for name, k := range map[string]int{"TestSlowest": 0, "TestSlower": 1, "TestSlow": 1, "TestSlow2": 1} {
			if !slices.Contains(in[k], name) {
				t.Errorf("%s is not in shard %d", name, k+1)
			}
		}
		if shards[0].seconds != 9 || shards[1].seconds != 11 {
			t.Errorf("seconds %v and %v, want 9 and 11", shards[0].seconds, shards[1].seconds)
		}
		bare, _ := planShards(names, nil, n)
		alone, err := split(names, bare)
		if err != nil {
			t.Fatal(err)
		}
		for k := range alone {
			for _, name := range alone[k] {
				if !strings.HasPrefix(name, "TestSlow") && !slices.Contains(in[k], name) {
					t.Errorf("the times move %s out of shard %d", name, k+1)
				}
			}
		}
	}
}

// split names the tests that are in no shard and those in two, whichever way
// the flags come to it.
func TestSplitFindsLostAndDoubled(t *testing.T) {
	t.Parallel()
	names := []string{"TestA", "TestB", "TestC"}
	for _, c := range []struct {
		shards []shard
		want   string
	}{
		{[]shard{{run: "A$"}, {run: "[BC]$"}}, ""},
		{[]shard{{run: "A$"}, {run: "C$"}}, "TestB is in no shard"},
		{[]shard{{run: "[AB]$"}, {run: "[BC]$"}}, "TestB is in shards [1 2]"},
		{[]shard{{run: ".", skip: "^(TestA|TestB)$"}, {run: "A$"}}, "TestB is in no shard"},
		{[]shard{{run: "."}, {run: "."}}, "TestA is in shards [1 2]\nTestB is in shards [1 2]\nTestC is in shards [1 2]"},
	} {
		_, err := split(names, c.shards)
		if got := fmt.Sprint(err); got != c.want && !(err == nil && c.want == "") {
			t.Errorf("%+v: %s, want %s", c.shards, got, c.want)
		}
	}
}

// The times CI's shards are made by name tests that are there, in some build
// or other: a test of one system's alone is no fault.
func TestTimesAreTests(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ dir, times string }{
		{"internal/vm", "vm-stress-times.txt"},
		{"internal/vm", "vm-held-times.txt"},
		{"internal/vm", "vm-left-times.txt"},
		{"internal/vm", "vm-386-times.txt"},
		{".", "root-held-times.txt"},
	} {
		times, err := readTimesFile("../../../.github/" + c.times)
		if err != nil {
			t.Fatal(err)
		}
		have := testsOf(t, c.dir)
		if len(times) == 0 {
			t.Errorf("no times in %s", c.times)
		}
		for _, x := range times {
			if !have[x.name] && x.name != others {
				t.Errorf("%s has a time in .github/%s and is no test of %s: take its line out, or give it the test's new name", x.name, c.times, c.dir)
			}
		}
	}
}

// Each line of the tests that CI runs with a collection at every safepoint names
// a test that is there, once, and says what it was chosen for: a name that is gone
// would leave its place unlooked at with nothing to show it, since -run takes any
// name.
func TestEverySafepointTestsAreThere(t *testing.T) {
	t.Parallel()
	const list = ".github/every-safepoint-tests.txt"
	b, err := os.ReadFile("../../../" + list)
	if err != nil {
		t.Fatal(err)
	}
	have, seen := map[string]map[string]bool{}, map[string]bool{}
	for i, line := range strings.Split(string(b), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.SplitN(line, " ", 3)
		if len(f) != 3 || strings.TrimSpace(f[2]) == "" {
			t.Errorf("%s:%d: %q, want a package's directory, a test and what it is there for", list, i+1, line)
			continue
		}
		dir, name := f[0], f[1]
		if seen[dir+" "+name] {
			t.Errorf("%s:%d: %s is there twice", list, i+1, name)
		}
		seen[dir+" "+name] = true
		if have[dir] == nil {
			have[dir] = testsOf(t, dir)
		}
		if !have[dir][name] {
			t.Errorf("%s:%d: %s is no test of %s: give the line the test's new name, or one that covers the same", list, i+1, name, dir)
		}
	}
	if len(seen) == 0 {
		t.Errorf("no tests in %s", list)
	}
}

// testsOf are the tests, examples and fuzz tests that the files of dir declare,
// in some build or other.
func testsOf(t *testing.T, dir string) map[string]bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("../../..", dir, "*_test.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("%d test files of %s, %v", len(files), dir, err)
	}
	have := map[string]bool{}
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range testDecl.FindAllSubmatch(b, -1) {
			have[string(m[1])] = true
		}
	}
	return have
}

var testDecl = regexp.MustCompile(`(?m)^func ((?:Test|Example|Fuzz)[\pL\pN_]*)\(`)

// A test that takes long under the JIT's stress takes some time in the lane of
// the second file too: a 0 there is the time of a parallel test without its
// subtests, not the test's, and shards made by it leave one of them the time
// of all such.
func TestLaneTimesHoldLongTests(t *testing.T) {
	t.Parallel()
	const long = 20
	first, err := readTimesOf("../../../.github/vm-stress-times.txt")
	if err != nil {
		t.Fatal(err)
	}
	lane, err := readTimesOf("../../../.github/vm-held-times.txt")
	if err != nil {
		t.Fatal(err)
	}
	in := map[string]float64{}
	for _, x := range lane {
		in[x.name] = x.seconds
	}
	n := 0
	for _, x := range first {
		if x.name == others || x.seconds < long {
			continue
		}
		n++
		if s, ok := in[x.name]; ok && s < 1 {
			t.Errorf("%s has %v seconds in .github/vm-held-times.txt and %v in vm-stress-times.txt: give it those of a run of the lane, its subtests' with its own", x.name, s, x.seconds)
		}
	}
	if n == 0 {
		t.Errorf("no test of %d seconds in .github/vm-stress-times.txt", long)
	}
}

// A lane's file gives its seconds and leaves the first file's kinds.
func TestReadTimesOfALane(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	first := file("first", "TestA 5 big own\nTestB 7\n")
	got, err := readTimesFile(first + "," + file("lane", "TestC 9\nTestA 50\n"))
	want := []timed{{name: "TestA", seconds: 50, kind: big, own: true}, {name: "TestB", seconds: 7}, {name: "TestC", seconds: 9}}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("%v, %v, want %v", got, err, want)
	}
	lane := file("kinds", "TestB 9 alone\n")
	if _, err := readTimesFile(first + "," + lane); err == nil || err.Error() != lane+": TestB has a kind, which is "+first+"'s to say" {
		t.Errorf("a kind in a lane's file: %v", err)
	}
}

// A test the times do not name counts for what they say of others.
func TestShardsCountOthers(t *testing.T) {
	t.Parallel()
	// By their names' last characters three are the first shard's.
	names := []string{"TestLong", "TestX", "TestAX", "TestBX", "TestE"}
	for _, c := range []struct {
		others float64
		want   int
	}{{0, 0}, {2, 1}} {
		times := []timed{{name: "TestLong", seconds: 5}, {name: others, seconds: c.others}}
		shards, gone := planShards(names, times, 2)
		in, err := split(names, shards)
		if err != nil || len(gone) != 0 {
			t.Fatalf("%v, %v left out", err, gone)
		}
		if !slices.Contains(in[c.want], "TestLong") {
			t.Errorf("with others at %v the shards are %v, want TestLong in the one of index %d", c.others, in, c.want)
		}
	}
}

func TestReadTimes(t *testing.T) {
	t.Parallel()
	got, err := readTimes(strings.NewReader("# a comment\r\n\r\nTestA 2.5\r\nFuzzB 1\n"))
	if err != nil || !slices.Equal(got, []timed{{name: "TestA", seconds: 2.5}, {name: "FuzzB", seconds: 1}}) {
		t.Errorf("%v, %v", got, err)
	}
	for in, want := range map[string]string{
		"TestA":            `line 1: "TestA" is not a test's name and its seconds`,
		"TestA x":          `line 1: "x" is no number of seconds`,
		"TestA -1":         `line 1: "-1" is no number of seconds`,
		"BenchmarkA 1":     `line 1: "BenchmarkA" is no test's name`,
		"TestA|B 1":        `line 1: "TestA|B" is no test's name`,
		"TestA 1\nTestA 2": `line 2: TestA is there twice`,
		"TestA 1 x":        `line 1: "x" is no kind of test, or a second`,
		"TestA 1 big big":  `line 1: "big" is no kind of test, or a second`,
	} {
		if _, err := readTimes(strings.NewReader(in)); fmt.Sprint(err) != want {
			t.Errorf("%q: %v, want %s", in, err, want)
		}
	}
}

// listCommand changes nothing of the command but -json for -list, and takes
// none that picks its tests itself.
func TestListCommand(t *testing.T) {
	t.Parallel()
	args := strings.Fields("go test -json -tags quickjs_jit -count=1 -timeout 45m ./internal/vm")
	got, err := listCommand(args)
	if want := strings.Fields("go test -list=. -tags quickjs_jit -count=1 -timeout 45m ./internal/vm"); err != nil || !slices.Equal(got, want) {
		t.Errorf("%v, %v; want %v", got, err, want)
	}
	for _, bad := range []string{"go test ./p", "go test -json -run X ./p", "go test -json --skip=X ./p", "go test -json ./p -args -x"} {
		if got, err := listCommand(strings.Fields(bad)); err == nil {
			t.Errorf("%s gives %v", bad, got)
		}
	}
}

// Two shards of a package run each of its tests once between them, a new one
// and an example and a fuzz test's seeds among them, and a run that leaves a
// test of its shard out fails.
func TestShardsRunEveryTestOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, s string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("go.mod", "module p\n\ngo 1.25\n")
	write("p_test.go", `package p

import "testing"

func TestLong(t *testing.T)     { t.Run("sub", func(t *testing.T) {}) }
func TestLonger(t *testing.T)   { t.Skip() }
func TestA(t *testing.T)        {}
func TestE(t *testing.T)        { t.Run("a/b", func(t *testing.T) {}) }
func BenchmarkA(b *testing.B)   {}
func FuzzSeeds(f *testing.F)    { f.Add(1); f.Fuzz(func(t *testing.T, i int) {}) }
`)
	write("example_test.go", "package p\n\nimport \"fmt\"\n\nfunc Example_out() {\n\tfmt.Println(1)\n\t// Output: 1\n}\n")
	times := write("times.txt", "TestLonger 9\nTestLong 5\nTestGone 3\n")
	args := []string{"go", "-C", dir, "test", "-json", "-count=1", "."}
	ran := map[string]int{}
	for k := 1; k <= 2; k++ {
		var said strings.Builder
		cmd, want, err := pickShard(&said, args, fmt.Sprintf("%d/2", k), times)
		if err != nil {
			t.Fatal(err)
		}
		if s := said.String(); !strings.Contains(s, "TestGone has a time in "+times+" and is no test of this build: left out\n") || !strings.Contains(s, fmt.Sprintf("shard %d of 2: %d of 6 tests, ", k, len(want))) {
			t.Errorf("shard %d says %q", k, s)
		}
		sum := filepath.Join(t.TempDir(), "summary.md")
		var out strings.Builder
		if code, err := run(exec.Command(cmd[0], cmd[1:]...), want, report{n: 10, title: "p", each: true, path: sum}, &out); code != 0 || err != nil {
			t.Errorf("shard %d: exit %d, %v\n%s", k, code, err, &out)
		}
		for _, m := range regexp.MustCompile(`(?m)^--- (?:PASS|SKIP): (\S+)`).FindAllStringSubmatch(out.String(), -1) {
			ran[m[1]]++
		}
		_, err = run(exec.Command(cmd[0], cmd[1:]...), append(want, "TestLeftOut"), report{n: 10, title: "p", each: true, path: sum}, io.Discard)
		if want := fmt.Sprintf("1 of the %d tests to run did not: TestLeftOut", len(want)+1); fmt.Sprint(err) != want {
			t.Errorf("shard %d without a test of its: %v, want %s", k, err, want)
		}
	}
	for _, name := range []string{"TestLong", "TestLonger", "TestA", "TestE", "FuzzSeeds", "Example_out"} {
		if ran[name] != 1 {
			t.Errorf("%s ran %d times", name, ran[name])
		}
		delete(ran, name)
	}
	if len(ran) != 0 {
		t.Errorf("ran as well: %v", ran)
	}
}

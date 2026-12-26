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
	f, err := os.Open("../../../.github/vm-stress-times.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	times, err := readTimes(f)
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("../../vm/*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("%d test files of internal/vm, %v", len(files), err)
	}
	decl := regexp.MustCompile(`(?m)^func ((?:Test|Example|Fuzz)[\pL\pN_]*)\(`)
	have := map[string]bool{}
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range decl.FindAllSubmatch(b, -1) {
			have[string(m[1])] = true
		}
	}
	if len(times) == 0 {
		t.Error("no times")
	}
	for _, x := range times {
		if !have[x.name] {
			t.Errorf("%s has a time in .github/vm-stress-times.txt and is no test of internal/vm: take its line out, or give it the test's new name", x.name)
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

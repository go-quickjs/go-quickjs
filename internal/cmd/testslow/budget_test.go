package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// A run is over its budget where a test of the file, one that is not in it or
// all together take far more than they may, in the seconds of the file's
// machine; a slower machine's, where every test takes longer, is not.
func TestOverBudget(t *testing.T) {
	t.Parallel()
	var times []timed
	for i := range 12 {
		times = append(times, timed{name: fmt.Sprintf("Test%d", i), seconds: 10})
	}
	for _, c := range []struct {
		name  string
		each  float64            // what the file's tests take
		more  map[string]float64 // what others do, or a test of the file
		total float64
		want  []string
	}{
		{"as recorded", 10, nil, 120, nil},
		{"within the slack", 10, map[string]float64{"Test3": 44, "TestNew": 29}, 190, nil},
		{"a test grown", 10, map[string]float64{"Test3": 46}, 156, []string{"Test3 took 46 s, and F has it at 10", "give the test's line in F its new seconds"}},
		{"a new test", 10, map[string]float64{"TestNew": 31}, 151, []string{"TestNew took 31 s, and is not in F"}},
		{"a new test that ran beside many", 10, map[string]float64{"TestBeside": 300}, 150, nil},
		{"all together", 10, nil, 201, []string{"-budget gives them 200", "or raise the -budget"}},
		{"all together, by some", 10, map[string]float64{"Test3": 30, "Test4": 18, "TestNew": 20}, 201, []string{"-budget gives them 200", "most over their seconds in F: Test3 by 20, TestNew by 16, Test4 by 8\n"}},
		{"a slow machine", 40, map[string]float64{"Test3": 170, "TestNew": 110}, 790, nil},
		{"a test grown on a slow machine", 40, map[string]float64{"Test3": 200}, 640, []string{"this run takes 4.0", "Test3 took 50 s"}},
		{"a fast machine", 2, map[string]float64{"Test3": 46}, 39, []string{"Test3 took 46 s"}},
		{"all together on a fast machine", 2, nil, 41, []string{"took 205 s of CPU, and -budget gives them 200"}},
	} {
		took := map[string]float64{}
		for _, x := range times {
			took[x.name] = c.each
		}
		for name, s := range c.more {
			took[name] = s
		}
		spent := map[string]float64{}
		var results []result
		for name, s := range took {
			results = append(results, result{test: name, action: "pass", whole: s})
			if strings.TrimLeft(name, "Test0123456789") == "" {
				spent[name] = s
			}
		}
		err := overBudget(times, spent, map[string]bool{"TestBeside": true}, results, c.total, 200, "F")
		if (err != nil) != (c.want != nil) {
			t.Errorf("%s: %v", c.name, err)
		}
		for _, want := range c.want {
			if err != nil && !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, want %q", c.name, err, want)
			}
		}
	}
}

// A run whose tests pass and are over -budget's seconds fails, and says so.
func TestProcsBudget(t *testing.T) {
	t.Parallel()
	times := filepath.Join(t.TempDir(), "times.txt")
	if err := os.WriteFile(times, []byte("TestLong 5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	args := procsModule(t, "")
	for _, c := range []struct {
		budget float64
		want   string
	}{{-1, "of CPU, and -budget gives them -1"}, {1000, ""}} {
		var out strings.Builder
		r := report{n: 1, path: filepath.Join(t.TempDir(), "summary")}
		_, err := runTests(args, 2, procsOptions{times: times, budget: c.budget}, r, &out, new(atomic.Bool))
		verdict := "ok  \tp\t"
		if c.want != "" {
			verdict = "FAIL\tp\t"
		}
		if (err != nil) != (c.want != "") || !strings.Contains(fmt.Sprint(err), c.want) || !strings.Contains(out.String(), verdict) {
			t.Errorf("-budget %g: %v\n%s", c.budget, err, out.String())
		}
	}
}

// A test without a line in the times' file is judged by the CPU it takes by itself,
// where the clock has it for a long one, and named where that comes near the limit.
func TestByItself(t *testing.T) {
	t.Parallel()
	var times []timed
	for i := range 12 {
		times = append(times, timed{name: fmt.Sprintf("Test%d", i), seconds: 10})
	}
	for _, c := range []struct {
		name         string
		each         float64 // what the file's tests take
		clock, takes float64 // TestNew's seconds
		again        bool    // it is run once more
		told, over   bool
	}{
		{"short", 10, 24, 0, false, false, false},
		{"long by its waits", 10, 60, 13, true, false, false},
		{"near the limit", 10, 60, 25, true, true, false},
		{"over it", 10, 60, 31, true, false, true},
		{"short on a slow machine", 20, 48, 0, false, false, false},
		{"near the limit on a slow machine", 20, 90, 50, true, true, false},
		{"over it on a slow machine", 20, 90, 62, true, false, true},
	} {
		spent := map[string]float64{}
		results := []result{{test: "TestNew", action: "pass", whole: c.clock}, {test: "TestBeside", action: "pass", whole: 500}}
		for _, x := range times {
			spent[x.name] = c.each
			results = append(results, result{test: x.name, action: "pass", whole: c.each})
		}
		beside := map[string]bool{"TestBeside": true}
		var out strings.Builder
		var ran []string
		err := byItself(results, times, spent, beside, "F", &out, func(name string) (float64, error) {
			ran = append(ran, name)
			return c.takes, nil
		})
		if again := len(ran) != 0; err != nil || again != c.again || again && (len(ran) != 1 || ran[0] != "TestNew" || results[0].whole != c.takes) {
			t.Errorf("%s: ran %q again, %v; its seconds are %g", c.name, ran, err, results[0].whole)
		}
		if told := strings.Contains(out.String(), "TestNew takes 25 s of the 30 that a test which F does not have may take"); told != c.told {
			t.Errorf("%s: told %v: %s", c.name, told, out.String())
		}
		if err := overBudget(times, spent, beside, results, 0, 1000, "F"); (err != nil) != c.over {
			t.Errorf("%s: over its time %v, want %v", c.name, err, c.over)
		}
	}
	fails := errors.New("failed")
	if err := byItself([]result{{test: "TestNew", whole: 60}}, times, map[string]float64{}, nil, "F", io.Discard, func(string) (float64, error) { return 0, fails }); err != fails {
		t.Errorf("a test that fails as it is run again: %v", err)
	}
}

// A test whose parallel subtests wait more than half a minute between them, and
// take no CPU, is within its time.
func TestWaitsAreNoTime(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	times := filepath.Join(dir, "times.txt")
	others := "" // so many that TestWaits is not in a process of its own
	for i := range 40 {
		others += fmt.Sprintf("func Test%d(t *testing.T) {}\n", i)
	}
	for name, s := range map[string]string{"times.txt": "TestLong 5\n", "go.mod": "module p\n\ngo 1.25\n", "p_test.go": `package p

import (
	"fmt"
	"testing"
	"time"
)

func TestLong(t *testing.T) {}
func TestWaits(t *testing.T) {
	for i := range 160 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			time.Sleep(250 * time.Millisecond)
		})
	}
}
` + others} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	args := []string{"go", "-C", dir, "test", "-json", "-parallel", "160", "-count=1", "-timeout", "60s", "."}
	r := report{n: 1, path: filepath.Join(t.TempDir(), "summary")}
	if _, err := runTests(args, 2, procsOptions{times: times, budget: 1000}, r, &out, new(atomic.Bool)); err != nil || !strings.Contains(out.String(), "TestWaits, 4") {
		t.Errorf("%v\n%s", err, out.String())
	}
}

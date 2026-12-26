package main

import (
	"fmt"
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

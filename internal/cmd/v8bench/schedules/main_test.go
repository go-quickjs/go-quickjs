package main

import (
	"strings"
	"testing"
)

// What v8bench prints for -jitcompile, read.
func TestCompiles(t *testing.T) {
	t.Parallel()
	const out = `Typescript       1193.9 ms    1171.6 cpu      191.1 MB      965791 allocs
  jit compile, ms per run (11 runs, 550 compiles each): build 181.11 optimize 98.99 total 433.00
  jit compile, steps per run: build 1218390 optimize 700122 prepare 29344; 0 builds thrown away, of 0 values
`
	if n, v, err := compiles(out); n != 550 || v != 1218390 || err != nil {
		t.Errorf("%v compiles of %v values, %v", n, v, err)
	}
	if _, _, err := compiles("no JIT"); err == nil {
		t.Error("no compiles read, and no error")
	}
}

func TestInstructions(t *testing.T) {
	t.Parallel()
	if n, err := instructions("# started on\n\n10424500000,,instructions:u,2100000000,100.00,,\n"); n != 10424.5 || err != nil {
		t.Errorf("%v, %v", n, err)
	}
	if _, err := instructions("<not supported>"); err == nil {
		t.Error("no count read, and no error")
	}
}

// The builds compared threshold by threshold: a change 1% dearer at each,
// where the schedules differ by far more, is 1% dearer.
func TestTablePairs(t *testing.T) {
	t.Parallel()
	base := []figures{{10, 0, 100}, {12, 0, 300}, {11, 0, 200}}
	change := []figures{{10, 0, 101}, {11, 0, 303}, {11, 0, 202}}
	got := strings.Split(table("P", []build{{label: "a"}, {label: "b"}}, [][]figures{base, change}), "\n")
	for i, want := range []string{"", "200 (100 to 300)", "202 (101 to 303)", "+1.0 (+1.0 to +1.0) 0<"} {
		if !strings.Contains(got[i], want) {
			t.Errorf("line %d has no %q:\n%s", i, want, got[i])
		}
	}
	if want := "+0.0 (-8.3 to +0.0) 1<"; !strings.Contains(got[3], want) {
		t.Errorf("compiles: no %q:\n%s", want, got[3])
	}
}

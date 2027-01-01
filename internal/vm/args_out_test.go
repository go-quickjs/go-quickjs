package vm

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
)

// argsOutPrograms gives the programs of testdata/args_out.want, each its
// seed and its answer, in parts of 25 lines.
func argsOutPrograms(t *testing.T) [][]string {
	t.Helper()
	want, err := os.ReadFile("testdata/args_out.want")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(string(want))
	var parts [][]string
	for len(lines) > 50 {
		parts, lines = append(parts, lines[:50]), lines[50:]
	}
	return append(parts, lines)
}

// argsOutAnswers runs the programs of part (argsOutPrograms) in r, one
// after the other as a program's own code meets what ran before it, and
// fails t where an answer is not the one wanted.
func argsOutAnswers(t *testing.T, r *Runtime, part []string) {
	t.Helper()
	js, err := os.ReadFile("testdata/args_out.js")
	if err != nil {
		t.Fatal(err)
	}
	run := func(src string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		// The jobs may collect.
		held := r.NewHostRoot(v)
		if err == nil {
			err = r.DrainJobs()
		}
		runtime.KeepAlive(held)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	run(string(js))
	for i := 0; i+1 < len(part); i += 2 {
		run("var argsOutAnswer = " + r.strGo(run("argsOutSource("+part[i]+")").String()))
		if got := r.strGo(run("argsOutAnswer() + ''").String()); got != part[i+1] {
			t.Errorf("seed %s: %s, want %s", part[i], got, part[i+1])
		}
	}
}

// TestArgumentsOutRandom runs generated programs whose functions' arguments
// object gets out and is written through and handed on again while they run
// (testdata/args_out.js), in the interpreter.
func TestArgumentsOutRandom(t *testing.T) {
	t.Parallel()
	for i, part := range argsOutPrograms(t) {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("native=%v/%d", native, i), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{}.withNative(native))
				defer r.Close()
				argsOutAnswers(t, r, part)
			})
		}
	}
}

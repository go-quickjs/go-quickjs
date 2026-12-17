package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// A process's output is read for its failure, the engine's first frames
// and its peak memory: an internal error's trace, a wrong answer, a fault
// Go's runtime ends the process for, and one that went well.
func TestRead(t *testing.T) {
	t.Parallel()
	exit := errors.New("exit status 1")
	for _, c := range []struct {
		name, out string
		err       error
		failure   string
		frames    []string
		peak      float64
	}{
		{"well", "go-quickjs, webtooling, fixed\nacorn 10.0 ms\npeak RSS 1654.9 MB\n", nil, "", nil, 1654.9},
		{"an internal error", `go-quickjs, webtooling, fixed
v8bench: prepack: quickjs: internal error: runtime error: invalid memory address or nil pointer dereference
goroutine 1 [running]:
runtime/debug.Stack()
	/go/src/runtime/debug/stack.go:26 +0x5e
github.com/go-quickjs/go-quickjs.(*Runtime).guard(0x1e414e3e6480, 0x1e417f018520)
	/src/quickjs.go:751 +0x73
github.com/go-quickjs/go-quickjs/internal/vm.(*Runtime).nativeDrive(0x1e414e31e008, 0x1e416249dcb0)
	/src/internal/vm/native_run.go:227 +0xd5
github.com/go-quickjs/go-quickjs/internal/vm.(*Runtime).jitRegRunLoop(...)
	/src/internal/vm/jit_loopdrive.go:29
`, exit, "v8bench: prepack: quickjs: internal error: runtime error: invalid memory address or nil pointer dereference",
			[]string{"internal/vm.(*Runtime).nativeDrive", "internal/vm.(*Runtime).jitRegRunLoop"}, 0},
		{"a wrong answer", "v8bench: babel: run 2's result hash 1/2, the reference's 3/4\r\n", exit, "v8bench: babel: run 2's result hash 1/2, the reference's 3/4", nil, 0},
		{"a fault", "fatal error: unexpected signal during runtime execution\n[signal SIGSEGV]\n", exit, "fatal error: unexpected signal during runtime execution", nil, 0},
		{"no word of why", "go-quickjs, webtooling, fixed\n", errors.New("signal: killed"), "signal: killed", nil, 0},
	} {
		failure, frames, peak := read(c.out, c.err)
		if failure != c.failure || !slices.Equal(frames, c.frames) || peak != c.peak {
			t.Errorf("%s: %q, %q, %v; want %q, %q, %v", c.name, failure, frames, peak, c.failure, c.frames, c.peak)
		}
	}
}

// A tier's line counts its failures, each named above it, and gives the
// mean and the longest of its processes.
func TestSummary(t *testing.T) {
	t.Parallel()
	got, n := summary("acorn", "both tiers", []result{
		{took: 2 * time.Second, cpu: 3 * time.Second, peakMemory: 100},
		{failure: "v8bench: acorn: no", frames: []string{"internal/vm.f"}, took: 4 * time.Second, cpu: 5 * time.Second, peakMemory: 300},
	})
	want := `FAIL acorn, both tiers, process 2: v8bench: acorn: no
    internal/vm.f
acorn         both tiers  1 of 2 failed; a process 3.0 s, 4.0 at most, 4.0 of CPU, peak 300 MB
`
	if got != want || n != 1 {
		t.Errorf("%d failed:\n%s\nwant 1:\n%s", n, got, want)
	}
}

// -suite takes the suite's tools alone.
func TestChosen(t *testing.T) {
	t.Parallel()
	if got, err := chosen(""); err != nil || len(got) != 18 {
		t.Errorf("no -suite: %q, %v; want all 18", got, err)
	}
	if got, err := chosen("terser,acorn"); err != nil || !slices.Equal(got, []string{"terser", "acorn"}) {
		t.Errorf("two tools: %q, %v", got, err)
	}
	if _, err := chosen("acorn,uglify"); err == nil || !strings.Contains(err.Error(), `no tool "uglify"`) {
		t.Errorf("no such tool: %v", err)
	}
}

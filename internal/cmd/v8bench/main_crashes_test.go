//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package main

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/v8bench"
)

// A compile that crashed fails the run, which the results being right
// would pass: a runtime's crashes, noted at its close or asked at the end
// with the compiles in the background it would let go (crashesAtEnd), are
// named, the open runtime's and the closed one's alike.
func TestCrashedCompileFailsTheRun(t *testing.T) {
	// Serial: sets the command's -jit flag and adds to its crash count.
	previous := *jitFlag
	*jitFlag = true
	defer func() { *jitFlag = previous }()
	run := func(name string) runtimeOf {
		t.Helper()
		r, err := (engine{}).NewRuntime(v8bench.Host{Print: func(string) {}, Now: func() float64 { return 0 }, Load: func(string) (string, error) { return "", nil }})
		if err != nil {
			t.Fatal(err)
		}
		rt := r.(runtimeOf)
		hostaccess.VM(rt.rt).SetJITWarmUp(8, 8)
		hostaccess.VM(rt.rt).CrashJITForTest()
		got, err := rt.EvalString(`function ` + name + `(n) { let s = 0; for (let i = 0; i < n; i++) s += i; return s } String(` + name + `(10000) + ` + name + `(10000))`)
		if err != nil || got != "99990000" {
			t.Fatalf("%s: %q, %v", name, got, err)
		}
		return rt
	}
	closed := run("hotClosed")
	closed.Close()
	open := run("hotOpen")
	msg := crashesAtEnd()
	if !strings.Contains(msg, "crashed") || !strings.Contains(msg, "hotClosed") {
		t.Fatalf("crashesAtEnd: %q, want the crashes named, the closed runtime's first", msg)
	}
	if n, _ := hostaccess.VM(open.rt).JITCrashes(); n == 0 {
		t.Fatal("the open runtime's compiles did not crash")
	}
	if crashes.open != nil {
		t.Errorf("%d runtimes still watched after the end", len(crashes.open))
	}
}

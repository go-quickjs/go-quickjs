//go:build amd64 || arm64

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestFunctionNameExits reads each kind of function's name and length by the
// native handlers: no exit to Go, but for a length the prototype chain has.
func TestFunctionNameExits(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector.
	if r := newTestRuntime(t, nativeConfig(true)); !r.runNative {
		t.Skip("no native handlers in this build")
	}
	nativeCounting(t)
	funcNameExits(t, nativeConfig(true), nil)
}

// funcNameExits is the exits to Go of the reads of each kind's name and
// length in cfg's runtimes, whose loops warmed is called after the warming
// of. Each loop's function has met one kind alone.
func funcNameExits(t *testing.T, cfg Config, warmed func(r *Runtime, fn string)) {
	t.Helper()
	const n = 2000
	for _, c := range funcNameWant {
		for _, fn := range []string{"nameOf", "lengthOf"} {
			r := funcNameRuntime(t, cfg, `var it = kinds.`+c.kind)
			run := compileForTest(t, fmt.Sprintf("%s(it, %d)", fn, n))
			for range 3 {
				if _, err := r.Run(run); err != nil {
					t.Fatal(err)
				}
			}
			if warmed != nil {
				warmed(r, fn)
			}
			before := nativeExitOps(t)
			if _, err := r.Run(run); err != nil {
				t.Fatal(err)
			}
			after, want := nativeExitOps(t), int64(0)
			op := bytecode.RGetProp
			if fn == "lengthOf" {
				op = bytecode.RGetLength
				if c.inherited {
					want = n
				}
			}
			if got := after[op] - before[op]; got != want {
				countErrorf(t, "%s of %s: %d exits to Go in %d reads, want %d", fn, c.kind, got, n, want)
			}
			r.Close()
		}
	}
}

// TestMegamorphicNameExits reads names at a site that has given up: neither a
// function's that it answers itself nor an object's own exits to Go.
func TestMegamorphicNameExits(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector.
	if r := newTestRuntime(t, nativeConfig(true)); !r.runNative {
		t.Skip("no native handlers in this build")
	}
	nativeCounting(t)
	const n = 2000
	for _, src := range []string{`f`, `own`, `i & 1 ? f : own`, `i & 1 ? g : many[i % 40]`} {
		r := newTestRuntime(t, nativeConfig(true))
		if _, err := r.Run(compileForTest(t, funcNameMega+`function run(n) { var x; for (var i = 0; i < n; i++) x = gn(`+src+`); return x }`)); err != nil {
			t.Fatal(err)
		}
		run := compileForTest(t, fmt.Sprintf("run(%d)", n))
		for range 3 {
			if _, err := r.Run(run); err != nil {
				t.Fatal(err)
			}
		}
		before := nativeExitOps(t)
		if _, err := r.Run(run); err != nil {
			t.Fatal(err)
		}
		if got := nativeExitOps(t)[bytecode.RGetProp] - before[bytecode.RGetProp]; got != 0 {
			t.Errorf("%s: %d exits to Go in %d reads", src, got, n)
		}
	}
}

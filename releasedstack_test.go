//go:build quickjs_jit

package quickjs_test

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// releasedStackChild marks TestClosedRuntimeLeavesNothing's process.
const releasedStackChild = "QUICKJS_TEST_RELEASED_STACK"

// TestClosedRuntimeLeavesNothing pins that a closed runtime's objects are
// not on the stack the next runtime is given: they are collected while that
// one lives, and are not counted to its memory limit, which had stopped
// scripts far below it. A process of its own runs it, with the collector
// off but where the test collects, so that the next runtime is given the
// closed one's stack each time.
func TestClosedRuntimeLeavesNothing(t *testing.T) {
	// Serial: it forces collections, in the process it starts.
	if os.Getenv(releasedStackChild) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestClosedRuntimeLeavesNothing$", "-test.v")
		cmd.Env = append(os.Environ(), releasedStackChild+"=1", "GOGC=off")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--- PASS: TestClosedRuntimeLeavesNothing") {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	// Large enough for an allocation of its own.
	type payload struct{ N [64]int }
	const setup = `
		"use strict"
		var K = 1
		function h(o, k, a, b, c, d, e, f, g, i, j, l, m, n) { let t = k * 3 + 1; if (t > 5000) { t = t * 3 % 1013 + o.y; o.y = t } return { v: t + o.y + K } }
		function g(o, k) { return h(o, k + 1, o, k, o, k, o, k, o, k, o, k, o, k) }
		function f(o, k) { for (let j = 0; j < 100; j++) k ^= j & 1; const s = g(o, k).v; return s }
		function down(n, o, k) { if (n === 0) { const s = Reflect.apply(f, undefined, [o, k]); return s } const r = down(n - 1, o, k); return r }
		const big = []
		for (let i = 0; i < 100; i++) big.push(new Array(5000).fill(i + 0.5))
		function deep(n) { const o = { y: 2, big, host }; let r = 0; for (let i = 0; i < 6; i++) r += down(n, o, i); return r }`
	warm := `(() => { const o = { y: 3, big, host }; let r = 0; for (let i = 0; i < 4000; i++) r += f(o, i); return r })()`
	// The second runtime's frames cover the slots, and write none.
	wide := strings.Repeat("0, ", 239) + "0"
	second := `
		function wide(...a) { return a.length }
		function work() { let s = 0; for (let i = 0; i < 3000; i++) s += new Array(100).fill(i).length; if (s < 0) return wide(` + wide + `); return s }
		function rec(n) { const r = n === 0 ? work() : rec(n - 1); return r }
		for (const d of [60, 100, 140, 180, 220]) rec(d)`
	for range 5 {
		held := new(payload)
		first := quickjs.New(quickjs.WithJIT(), quickjs.WithJITBackground(false))
		if err := first.Set("host", held); err != nil {
			t.Fatal(err)
		}
		for _, src := range []string{setup, warm, "deep(0)", "deep(4)", "deep(8)", "deep(36)", "deep(40)", "deep(44)", "deep(36)"} {
			if _, err := first.Eval(src); err != nil {
				t.Fatal(err)
			}
		}
		gone := weak.Make(held)
		held = nil
		first.Close()
		first = nil
		next := quickjs.New(quickjs.WithMemoryLimit(4 << 20))
		if _, err := next.Eval(second); err != nil {
			t.Fatalf("the next runtime's script: %v", err)
		}
		// A few cycles: what cleanups and finalizers held goes in the next.
		for i := 0; gone.Value() != nil; i++ {
			if i == 10 {
				t.Fatal("what the closed runtime held is still reachable")
			}
			runtime.GC()
			time.Sleep(time.Millisecond)
		}
		next.Close()
		runtime.GC()
		runtime.GC()
	}
}

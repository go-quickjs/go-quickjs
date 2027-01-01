//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestJITTypedLinkedForAComparison: functions with typed code that native code took from a
// pool, and which nobody has called, are linked where a comparison in native code learns
// that it calls them (jitCmpLearnOperand), and have then the captures native code wrote.
func TestJITTypedLinkedForAComparison(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{
		heapChecks: &heap.Checks{Poison: true, VerifyMinor: true, VerifyHeap: true}}}.withNative(true))
	run := func(src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	run(`
const M = function (std, ffi, buf) { "use asm"; var h = new std.Int32Array(buf), g = 0;
	function get() { g = g + 1 | 0; return h[g << 2 >> 2] | 0 }
	return { get: get } };
function make(n) { const buf = new ArrayBuffer(65536); new Int32Array(buf).fill(n); return { n, valueOf: M(globalThis, null, buf).get } }
function count(a, b, n) { let s = 0; for (let i = 0; i < n; i++) if (a < b) s++; return s }
const kept = [], plain = { valueOf() { return 3 } }, other = { x: 1, valueOf() { return 4 } };
for (let i = 0; i < 3000; i++) kept[i % 8] = make(i % 8);
''`)
	for range 6 {
		run(`''+count(plain, 5, 1000) + count(other, 5, 1000)`)
	}
	if got := run(`[6, 2, 6, 4].map(k => count(kept[k], 5, 1000)).join()`); got != "0,1000,0,1000" {
		t.Errorf("the comparisons give %s, want 0,1000,0,1000", got)
	}
	if linked, others := ownClosures(t, r); linked != 1 || others < 7 {
		t.Errorf("%d are linked and %d are not, want 1, and 7 at the least", linked, others)
	}
}

// TestJITTypedLinkedWhileCompiling: what makes and calls functions with typed code is
// compiled in the background as they are linked: a compile takes a closure for one that
// has its captures or for one that has none (jitCaptures), and gives the answers of a
// runtime that compiles nothing.
func TestJITTypedLinkedWhileCompiling(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	prog := compileForTest(t, `
const out = [];
for (let m = 0; m < 40; m++) {
	// Its templates are its own, so that each round links and compiles.
	const M = (0, eval)('(function (std, ffi, buf) { "use asm"; var h = new std.Int32Array(buf), g = 0;' +
		'function put(i, v) { i = i | 0; v = v | 0; h[i << 2 >> 2] = v; g = g + 1 | 0; }' +
		'function sum(n) { n = n | 0; var i = 0, s = 0; for (; (i | 0) < (n | 0); i = i + 1 | 0) { s = s + (h[i << 2 >> 2] | 0) | 0; } return s + g | 0; }' +
		'return { put: put, sum: sum } })');
	const drive = (0, eval)('(function (f, n) { let s = 0; for (let i = 0; i < n; i++) { f.put(i & 63, i + s); s = f.sum(64) } return s })');
	const all = [];
	for (let i = 0; i < 6; i++) all.push(M(globalThis, null, new ArrayBuffer(65536)));
	let s = 0;
	for (let i = 0; i < 12; i++) s = s + drive(all[i % 6], 40 + m) | 0;
	out.push(s);
}
out.join()`)
	var got [2]string
	for i := range got {
		r := newTestRuntime(t, Config{JIT: i == 0})
		r.SetEvaluator(captureEvaluator)
		if i == 0 {
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(true)
			r.jitStress.background = true
		}
		v, err := r.Run(prog)
		if err != nil {
			t.Fatal(err)
		}
		got[i] = r.strGo(v.String())
		if i == 0 && r.jit.bgSubmitted == 0 {
			t.Error("nothing was compiled in the background")
		}
		if linked, _ := ownClosures(t, r); linked == 0 {
			t.Error("no function is linked")
		}
	}
	if got[0] != got[1] {
		t.Errorf("with the background's code %s, want %s", got[0], got[1])
	}
}

// TestJITTypedLinkedByManyRuntimes: runtimes that share a program link its module's
// functions while others of them run the same functions first, and each has its own twin
// of every one. What they share they read as it is written, which the race detector sees.
func TestJITTypedLinkedByManyRuntimes(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const functions, runtimes = 40, 8
	var src, calls strings.Builder
	for i := range functions {
		fmt.Fprintf(&src, "function f%d(x) { x = x | 0; h[%d] = (h[%[2]d] | 0) + x | 0; return h[%[2]d] | 0 }\n", i, i)
		fmt.Fprintf(&calls, "s = s + m.f%d(%d) | 0;\n", i, i+1)
	}
	names := make([]string, functions)
	for i := range names {
		names[i] = fmt.Sprintf("f%d: f%[1]d", i)
	}
	prog := `const m = (function (std, ffi, buf) { "use asm"; var h = new std.Int32Array(buf);
` + src.String() + `return { ` + strings.Join(names, ", ") + ` } })(globalThis, null, new ArrayBuffer(65536));
let s = 0;
for (let k = 0; k < 3; k++) { ` + calls.String() + ` }
s`
	for range 4 {
		p := compileForTest(t, prog)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range runtimes {
			wg.Go(func() {
				r := newTestRuntime(t, Config{JIT: true})
				defer r.Close()
				<-start
				v, err := r.Run(p)
				if err != nil {
					t.Error(err)
					return
				}
				// f(i) adds i+1 each time: 1, 2 and 3 times the sum of 1 to 40.
				if v.Number() != 4920 {
					t.Errorf("the calls give %v, want 4920", v.Number())
				}
				if linked, others := ownClosures(t, r); linked != functions {
					t.Errorf("%d functions are linked and %d are not, want %d", linked, others, functions)
				}
			})
		}
		close(start)
		wg.Wait()
	}
}

//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// TestJITLevelsInOneContext runs programs whose native calls run in the
// context of the run that entered them, which once took a level's words
// in that context for its own, with the native handlers and with Go's
// table, compiled at their first call and at the JIT's thresholds:
//
//   - spills: a native callee's entry cleared the spill slots' pointer
//     words past the context's operands' first, its caller's -- a
//     script's loop, which keeps the string it appends to in one -- and
//     the caller then read the string's length through a nil pointer.
//   - tail: a call in tail position deep in the stack went on at the
//     code's entry for Go, which read the frame's window from the
//     context, the run's level's, and the callee returned through the
//     run's frame record to address 0.
//   - self: a call of itself in tail position deep in the stack went on
//     at the code's entry for Go too, and the frame it kept became the
//     run's level's, its native calls' records naming the run's window.
//   - mutual: a return to Go left the context naming the last level that
//     had left native code, from which Go built the levels of native
//     calls that had returned, and named a level by code not its own.
//   - bridged: Go's view of the top level carried the mark of a level the
//     handlers' bridge entered, the run's, and a call of Go there took the
//     top level over, which then returned to Go mid-recursion.
func TestJITLevelsInOneContext(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cases := []struct {
		name, src, call string
		stress          bool
		want            string
	}{
		{"spills", `
function lg(x) { return JSON.stringify(x) }`,
			`var out = ""; for (var i = 0; i < 8; i++) out += lg(i) + ","; out`, true, "0,1,2,3,4,5,6,7,"},
		{"tail", `
function ev(n, acc) { "use strict"; return n === 0 ? acc : od(n - 1, acc + 1) }
function od(n, acc) { "use strict"; return n === 0 ? -acc : ev(n - 1, acc + 2) }
function main(n) { var s = 0; for (var i = 0; i < 6; i++) s = (s + ev(n + (i & 1), 0)) | 0; return s }`,
			"main(30) + ':' + main(40)", true, "-3:-3"},
		{"self", `
function self(n, acc) { "use strict"; if (n === 0) return acc; return self(n - 1, acc + 1) }
function deepSelf(n, k) { var s; for (var i = 0; i < k; i++) s = self(n, 0); return s }`,
			"deepSelf(1000, 3) + ':' + deepSelf(100000, 3)", true, "1000:100000"},
		{"mutual", `
function ev(n, acc) { "use strict"; return n === 0 ? acc : od(n - 1, acc + 1) }
function od(n, acc) { "use strict"; return n === 0 ? -acc : ev(n - 1, acc + 2) }
function main(n) { var s = 0; for (var i = 0; i < 6; i++) s = (s + ev(n + (i & 1), 0)) | 0; return s }`,
			"main(1024)", true, "-3"},
		{"bridged", `
function sum(n) { return n === 0 ? 0 : n + sum(n - 1) }
function main(d) { var r; for (var i = 0; i < 5; i++) r = sum(d); return r }`,
			"main(200) + ':' + main(300) + ':' + main(2000)", false, "20100:45150:2001000"},
	}
	for _, c := range cases {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/native=%v", c.name, native), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{JIT: true}.withNative(native))
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				jitDefaultsForTest(r)
				r.jitStress.background = false
				if c.stress {
					regStressForTest(r, jitStressConfig{})
				}
				if _, err := r.Run(compileForTest(t, c.src)); err != nil {
					t.Fatal(err)
				}
				for k := range 3 {
					v, err := r.Run(compileForTest(t, c.call))
					if got := regNativeShow(r, v, err); got != c.want {
						t.Fatalf("run %d: %s = %q, want %q", k, c.call, got, c.want)
					}
				}
			})
		}
	}
}

// TestBridgedLevelEndsItsContext runs a function the handlers' bridge
// enters natively from a caller the handlers run, at every call, and
// checks the answer and that each level the bridge entered left its
// context a native call's no more as it ended: no return of native code
// clears the mark (abi.LiveCall) the bridge set, and a run Go began later
// in that context found a level there that had ended, whose code was no
// entry of its function's.
func TestBridgedLevelEndsItsContext(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	// With the JIT's own budgets: with QJS_JIT_STRESS's of a few
	// back edges and a collection at every safepoint, a check is due at nearly
	// every call, and the handlers leave a call where one is to Go.
	jitDefaultsForTest(r)
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, `
function f(x) { var t = 0; for (var k = 0; k < 20; k++) t += x; return t }
function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += f(i); return s }`)); err != nil {
		t.Fatal(err)
	}
	jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	v, err := r.Run(compileForTest(t, "String(caller(100))"))
	if got := regNativeShow(r, v, err); got != "99000" {
		t.Fatalf("caller(100) = %q, want 99000", got)
	}
	if ins, _, _ := r.JITBridgeCounts(); ins == 0 {
		countFatalf(t, "no call entered f's code by the bridge")
	}
	s := r.jit
	for i, c := range s.ssaCtxs {
		if i >= s.ctxTop && jitLevelOf(c).Live() == abi.LiveCall {
			t.Errorf("context %d past the contexts' top %d still a native call's", i, s.ctxTop)
		}
	}
}

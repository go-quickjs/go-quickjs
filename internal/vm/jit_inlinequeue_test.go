//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// jitQueueBodyForTest is the body of a callee of about 450 bytes as
// inlining counts them (ssa's inlineSize), x the variable it steps by k: a
// function's budget, 920, holds one such callee with a fifth to spare, not
// two.
func jitQueueBodyForTest(x string, k int) string {
	return strings.Repeat(fmt.Sprintf("%s = (%s * %d + 1) | 0; ", x, x, k), jitLongRepeatsForTest(435))
}

// The calls inlining's budget goes to are taken from one queue, the
// root's and its callees' at every depth, the most frequent for their size
// first, as V8's inlining heuristic takes its candidates, a callee's calls
// as often as it is made times as often as they are made in it: spend's
// calls wrapA and wrapC, small, are inlined, and in wrapC, wrapB; of the
// two large callees their calls offer, of which the budget holds one,
// bigY, made at every call of spend three frames deep, is inlined, and
// bigX, made at one call of spend in eight, two deep, is called natively
// from wrapA's frame. Planned callee by callee, each one's calls in full
// before the next root call's, wrapA's had spent the budget on bigX. The
// callees' calls are counted over their own budgets, and spend's in
// drive, which the JIT does not compile (with); spend has a loop, so
// that Go enters its code. Each answer is the interpreter's.
func TestJITInlinesHotDeepBeforeColdShallow(t *testing.T) {
	// Serial: holds the collector off (jitFreqBothForTest).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The optimizing tier alone: with the baseline tier, wrapA and wrapC,
	// host operations whose callees have baseline code, are compiled on
	// their own before spend (jitRegCallsNatively), and spend's budget
	// prices them with their code's inlined bytes: the queue's order is
	// the same, its candidates are not. Their calls are counted as with
	// the optimizing tier alone (1,407 and 1,400 runs).
	setTestSwitch(t, func(c *testConfig) { c.jit.noBaseline = true })
	jitNativeCountsForTest(t)
	inlined := jitInlinedForTest(t)
	both := jitFreqBothForTest(t, `
		function bigX(o) { let x = o.a; `+jitQueueBodyForTest("x", 3)+` return x }
		function bigY(o) { let y = o.b; `+jitQueueBodyForTest("y", 5)+` return y }
		function wrapA(o) { return o.a & 7 ? o.c : bigX(o) }
		function wrapB(o) { return bigY(o) ^ o.c }
		function wrapC(o) { return ((wrapB(o) + 1) * 3 + o.a - o.c) ^ o.b }
		function spend(o) { let s = o.c; for (let j = 0; j < 2; j++) s = (s * 3 + j) | 0; return (s + wrapA(o) + wrapC(o)) | 0 }
		function warm(n) { with ({}) {} let s = 0; for (let i = 0; i < n; i++) s = (s + wrapA({a: i, b: i & 3, c: 7}) + wrapC({a: i, b: i & 3, c: 7})) | 0; return s }
		function drive(n) { with ({}) {} let s = 0; for (let i = 0; i < n; i++) s = (s + spend({a: i, b: i & 3, c: 7})) | 0; return s }`)
	both.agree(t, `warm(1000)`, `drive(3000)`, `drive(500)`)
	r := both.jit
	for _, name := range []string{"bigX", "bigY"} {
		if n := jitInlineSizeForTest(r, jitGlobalClosure(r, name)); n*22 <= 9200 || n > 460 {
			t.Fatalf("%s is %d bytes, not the one in the budget's 920 with a fifth to spare the test is about", name, n)
		}
	}
	for _, name := range []string{"wrapA", "wrapC", "spend"} {
		if _, runs := jitCountedForTest(r, name); runs < uint64(jitCountsEnough) {
			t.Fatalf("%s has %d runs counted, too few for its frequencies", name, runs)
		}
	}
	if ok, _ := jitCountedForTest(r, "spend"); !ok {
		t.Fatal("spend has no code")
	}
	if got := jitInlinesForTest(t, r, inlined, "spend", `wrapA`, `wrapB`, `wrapC`, `bigY`, `bigX`); !slices.Equal(got, []int{1, 1, 1, 1, 0}) {
		t.Errorf("spend inlines wrapA, wrapB, wrapC, bigY and bigX %v times, want [1 1 1 1 0]", got)
	}
}

// polyThroughSetup's call o.f() meets four functions, one of which, C's,
// has an exception handler, which an inlined frame registers none of: run
// calls them at its own call, via at the call of an inlined frame.
const polyThroughSetup = `
	function A(x) { this.x = x } A.prototype.f = function fa() { return this.x + 1 }
	function B(x) { this.x = x } B.prototype.f = function fb() { return this.x * 2 }
	function C(x) { this.x = x } C.prototype.f = function fc() { try { return this.x - 3 } catch (e) { return 0 } }
	function D(x) { this.x = x } D.prototype.f = function fd() { return this.x ^ 5 }
	const objs = [new A(1), new B(2), new C(3), new D(4)]
	function run(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + objs[i & 3].f()) | 0; return s }
	function via(o) { return o.f() + 1 }
	function runVia(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + via(objs[i & 3])) | 0; return s }
`

// A call of several functions inlines each that may be inlined, each
// judged alone, as V8 judges each function of a polymorphic call
// (can_inline_function), and makes the call natively past their checks
// for the others: run's o.f() inlines A's, B's and D's f and calls C's,
// which has an exception handler; so does via's, inlined in runVia, its
// call made from via's frame. Once warm, neither leaves native code nor
// is compiled again. Before, where any of a call's functions could not be
// inlined, none was. Each answer is the interpreter's, with the collector
// idle and marking.
func TestJITPolymorphicInlinesEachTarget(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			inlined := jitInlinedForTest(t)
			events := jitTierTraceForTest(t)
			rounds := []string{}
			for range 30 {
				rounds = append(rounds, `run(100)`, `runVia(100)`)
			}
			r := jitAgreesForTest(t, polyThroughSetup, rounds...)
			for _, root := range []string{"run", "runVia"} {
				want := []int{1, 1, 0, 1}
				srcs := []string{`A.prototype.f`, `B.prototype.f`, `C.prototype.f`, `D.prototype.f`}
				if root == "runVia" {
					want, srcs = append(want, 1), append(srcs, `via`)
				}
				if got := jitInlinesForTest(t, r, inlined, root, srcs...); !slices.Equal(got, want) {
					t.Errorf("%s inlines %v %v times, want %v", root, srcs, got, want)
				}
			}
			before, seen := r.JITStats(), len(*events)
			for _, src := range []string{`run(100)`, `runVia(100)`} {
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
			}
			if after := r.JITStats(); after.Hosts != before.Hosts || after.Guards != before.Guards {
				t.Errorf("once warm, run and runVia leave native code: %d exits, %d guards failed", after.Hosts-before.Hosts, after.Guards-before.Guards)
			}
			if later := (*events)[seen:]; len(later) != 0 {
				t.Errorf("compiled or invalidated once warm:\n%s", jitTierLines(later))
			}
		})
	}
}

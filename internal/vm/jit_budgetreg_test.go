//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
)

// Every compile of the package's tests checks the ways into and out of
// the code of the loops that count their budget in a register
// (mir.CheckBudgets), which panics where one does not keep the count: a
// setting of the test binary's, made before any test runs.
func init() { mir.CheckBudgets = true }

// jitBudgetSource's loops call no function, so that they count their
// back-edge budget in a register (mir's budget): sum's is left at its end,
// find's by a return from its body, total's at an exit once its array
// holds a string; rem's calls Go each turn (a double's remainder), fill's
// once its array runs out of room, and gen's, a loop of its header alone,
// leaves at each yield, its turn's rest entered from Go at the resumption.
const jitBudgetSource = `
	function sum(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + i) | 0; return s }
	function find(a, x) { for (let i = 0; i < a.length; i++) if (a[i] === x) return i; return -1 }
	function rem(n) { let s = 0; for (let i = 0; i < n; i++) s += (i + 0.5) % 3.5; return s }
	function total(a) { let s = 0; for (let i = 0; i < a.length; i++) s += a[i]; return s }
	function fill(n) { const a = []; for (let i = 0; i < n; i++) a[i] = i * 0.5; return a.length }
	function* gen(n) { for (let i = 0; i < n; i++) yield i }
	function drain(n) { let s = 0; for (const x of gen(n)) s = (s + x) | 0; return s }
	const arr = []; for (let i = 0; i < 5000; i++) arr.push(i)
	const odd = arr.slice(); odd.push("x")`

// jitBudgetCase is a function of jitBudgetSource, name, warmed by warm and
// counted for run: a call entered at its loop's start that takes edges
// back edges of it, or more (gen's, run by drain's).
type jitBudgetCase struct {
	name, warm, run string
	edges           uint64
}

var jitBudgetCases = []jitBudgetCase{
	{"sum", "sum(50)", "sum(20000)", 20000},
	{"find", "find(arr, 3)", "find(arr, 4000)", 4000},
	{"rem", "rem(50)", "rem(20000)", 20000},
	// Its last element no number: a guard fails, the loop left at an
	// exit.
	{"total", "total(arr)", "total(odd)", 5000},
	{"fill", "fill(50)", "fill(20000)", 20000},
	{"gen", "drain(50)", "drain(3000)", 0},
}

// jitBudgetCounts runs tc in a runtime of jitBudgetSource's, its loops'
// budgets in registers unless memory, under a budget of budget back edges
// where it is not 0, the collector seen marking where marking says: the
// work Go counted for tc's function's code (jitRegStretchWork), its loop's
// length, what run returned, and how many of the function's compiles
// counted a budget in a register; and, where probe says, what Go read of
// the counter at each call of Go native code made (jitTestConfig's
// goCallWork), each read setting it to the next of jitC2Count's counts --
// which the work, measured by the counter, is not then -- and what it was
// after.
func jitBudgetCounts(t *testing.T, memory bool, budget uint16, marking, probe bool, tc jitBudgetCase) (work, loop uint64, reads []int, end int, out string, regs int) {
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noBudgetRegs, jc.noC2 = switchOff, switchOn
		if memory {
			jc.noBudgetRegs = switchOn
		}
		jc.codeHook = func(f JITFunction, _ []byte, c *mir.Code) {
			if f.Name == tc.name {
				regs += c.RegBudgets
			}
		}
		jc.goCallWork = nil
	})
	if marking {
		jitMarkingForTest(t)
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITBackground(false)
	if budget != 0 {
		r.jitStress = jitStressConfig{threshold: true, budget: budget}
	}
	run := func(s string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, s))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	run(jitBudgetSource)
	for range 3 {
		run(tc.warm)
	}
	e, loop := jitWorkForTest(r, tc.name)
	if e == nil {
		t.Fatalf("%s has no native code", tc.name)
	}
	before := e.ssaStats.work
	on := false
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.goCallWork = func() {
			if on && probe {
				reads = append(reads, r.backEdges)
				r.backEdges = jitC2Count(len(reads))
			}
		}
	})
	if probe {
		r.backEdges = jitC2Count(0)
	}
	on = true
	v := run("String(" + tc.run + ")")
	on = false
	return e.ssaStats.work - before, loop, reads, r.backEdges, v.String().Go(), regs
}

// A loop that calls no function counts its back-edge budget in a register
// (mir's budget), stored back wherever the count leaves the code's hands
// -- before every call of Go, which may read and change it, at every exit
// and return, at every edge out of the loop -- and read again at the next
// back edge; c2Check has a loop that any other way in or out of its code
// would not keep the count of count in memory. Go measures the work native
// code did by the budget it spent (jitRegStretchWork), each back edge its
// loop's length, and gives a new budget at each poll. So the work Go
// counts, what it reads of the counter at every call of Go and the counter
// after are a loop's that counts in memory, exactly, whatever the loop's
// exit (its end, a return from its body, a failed guard, a generator's
// yield from a loop of its header alone), calls of Go inside it or not,
// counts Go leaves of every size, under a budget of a few back edges,
// every poll an exit, and with the collector marking or not.
func TestJITBudgetInRegisterCounted(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, budget := range []uint16{0, 7} {
		for _, marking := range []bool{false, true} {
			for _, tc := range jitBudgetCases {
				t.Run(fmt.Sprintf("%s budget %d marking %v", tc.name, budget, marking), func(t *testing.T) {
					t.Parallel()
					work, loop, _, _, out, regs := jitBudgetCounts(t, false, budget, marking, false, tc)
					wantWork, _, _, _, wantOut, memRegs := jitBudgetCounts(t, true, budget, marking, false, tc)
					// Without the native handlers (QJS_NONATIVE) no lattice is
					// learned and the builder speculates numbers: sum's turn is
					// then as long as the counter's own update, and its loop
					// counts in memory (findBudgets' turnChain). The counts are
					// compared all the same.
					if regs == 0 && regNativeDefault || memRegs != 0 {
						t.Fatalf("%s's loops counting their budget in a register: %d, and %d with every budget in memory; want some, and none", tc.name, regs, memRegs)
					}
					if out != wantOut {
						t.Fatalf("%s returned %q, want %q", tc.run, out, wantOut)
					}
					if wantWork < tc.edges*loop {
						t.Fatalf("%s: Go counted %d of native work with the budget in memory for %d back edges of a loop of %d", tc.name, wantWork, tc.edges, loop)
					}
					if work != wantWork {
						t.Errorf("%s: Go counted %d of native work, %d with the budget in memory", tc.name, work, wantWork)
					}
					_, _, reads, end, out, _ := jitBudgetCounts(t, false, budget, marking, true, tc)
					_, _, wantReads, wantEnd, wantOut2, _ := jitBudgetCounts(t, true, budget, marking, true, tc)
					if out != wantOut2 {
						t.Fatalf("%s returned %q, want %q", tc.run, out, wantOut2)
					}
					if len(wantReads) == 0 && tc.name != "sum" && tc.name != "find" && tc.name != "total" {
						t.Fatalf("%s: Go read no count", tc.name)
					}
					if !slices.Equal(reads, wantReads) || end != wantEnd {
						k := 0
						for k < min(len(reads), len(wantReads)) && reads[k] == wantReads[k] {
							k++
						}
						lo := max(k-2, 0)
						t.Errorf("%s: the counts Go read differ from the memory budget's at read %d of %d (want %d): from read %d, %d, want %d; after %d, want %d",
							tc.name, k, len(reads), len(wantReads), lo, reads[lo:min(k+3, len(reads))], wantReads[lo:min(k+3, len(wantReads))], end, wantEnd)
					}
				})
			}
		}
	}
}

// Many functions compiled in one runtime, as microbench's runner does,
// each tiered up by the budget its loops spend: all of them native in the
// end, and the budget the interpreter counts never past what Go gives. A
// generator's loop counts its budget in a register (its loop is its header
// alone: the rest of its turn is entered from Go at its yield's resumption)
// and its back edge comes from outside the loop -- the counter in memory,
// then loaded into the register; its poll, Go's, had gone back to the
// header, past the load, and the register a float the entry block had held
// was stored as the budget: 4627167142139895302 back edges to go, every
// later loop of the runtime run in the interpreter, never compiled, never
// interrupted.
func TestJITBudgetAcrossManyFunctions(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function* gen(n) { for (let i = 0; i < n; i++) yield i }
		function forOf(n) { let s = 0; for (const x of gen(n)) s += x; return s }
		function sum(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + i) | 0; return s }
		function tryCatch(n) { let s = 0; for (let i = 0; i < n; i++) { try { s = (s + i) | 0 } catch (e) { s = 0 } } return s }
		function props(n) { const o = { a: 1, b: 2 }; for (let i = 0; i < n; i++) { o.a = i; o.b = o.a + 1 } return o.b }
		function elems(n) { const a = [1, 2, 3]; let s = 0; for (let i = 0; i < n; i++) s += a[i % 3]; return s }
		function down(n) { let s = 0; while (n-- > 0) s++; return s }`
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.jitStress = jitStressConfig{}
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"forOf", "sum", "tryCatch", "props", "elems", "down"} {
		for range 3 {
			if _, err := r.Run(compileForTest(t, name+"(300000)")); err != nil {
				t.Fatal(err)
			}
			if r.backEdges > 2*backEdgeCheckInterval {
				t.Fatalf("after %s: %d back edges to go, past any budget Go gives", name, r.backEdges)
			}
		}
		if jitCodeForTest(r, name) == nil {
			t.Errorf("%s was never compiled", name)
		}
	}
}

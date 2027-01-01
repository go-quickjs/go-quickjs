//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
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
// leaves at each yield, its turn's rest entered from Go at the resumption;
// pushes', nows' and throws' call Go through a call's lowering, which a
// loop whose calls are all of Go makes with its budget in a register
// where no call of Go is made on every turn (an append's is made only
// when the array grows; skips' turns go back from a continue before it,
// latchA's and latchB's from either of two blocks, orNow's by a back edge
// of its own from the condition before it), and everyNow's,
// doNow's (in the loop's header) and joinNow's (past a branch's join) on
// every turn, which count in memory. out has two values from the first: a
// global is constant while it is assigned the value it has, as Date.now()'s
// is within a millisecond, and the clock would say when its writes are the
// code's own.
const jitBudgetSource = `
	function sum(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + i) | 0; return s }
	function find(a, x) { for (let i = 0; i < a.length; i++) if (a[i] === x) return i; return -1 }
	function rem(n) { let s = 0; for (let i = 0; i < n; i++) s += (i + 0.5) % 3.5; return s }
	function total(a) { let s = 0; for (let i = 0; i < a.length; i++) s += a[i]; return s }
	function fill(n) { const a = []; for (let i = 0; i < n; i++) a[i] = i * 0.5; return a.length }
	function* gen(n) { for (let i = 0; i < n; i++) yield i }
	function drain(n) { let s = 0; for (const x of gen(n)) s = (s + x) | 0; return s }
	function pushes(n) { const a = []; for (let i = 0; i < n; i++) a.push(i * 0.5); return a.length }
	var out = 1; out = 2
	function nows(n) { for (let i = 0; i < n; i++) if ((i & 3) == 1) out = Date.now(); return n }
	function throws(n) { for (let i = 0; i < n; i++) { try { if ((i & 7) == 3) { out = Date.now(); null.x } } catch (e) { out = 2 } } return n }
	function everyNow(n) { for (let i = 0; i < n; i++) out = Date.now(); return n }
	function skips(n) { let i = 0; while (i < n) { i++; if ((i & 3) != 1) continue; out = Date.now() } return n }
	function doNow(n) { let i = 0; do { out = Date.now() } while (++i < n); return n }
	function joinNow(n) { for (let i = 0; i < n; i++) { let t; if (i & 1) t = 1; else t = 2; out = Date.now() + t } return n }
	function latchA(n) { let i = 0, s = 0; while (true) { i++; if (i >= n) break; if (i & 1) { s = (s + 1) | 0; continue } out = Date.now() } return s }
	function orNow(n) { let i = 0; while (i < n && ((i & 3) != 1 || Date.now() > 0)) i++; return i }
	function latchB(n) { let i = 0, s = 0; while (true) { i++; if (i >= n) break; if (i & 1) { out = Date.now(); continue } s = (s + 1) | 0 } return s }
	function sums(a, n) { let s = 0; for (let i = 0; i < n; i++) if ((i & 7) > 3) s = a[i & 3] + 1; return s }
	const mixed = ["x".repeat(400), 3, "y", 2.5]
	const arr = []; for (let i = 0; i < 5000; i++) arr.push(i)
	const odd = arr.slice(); odd.push("x")`

// jitBudgetCase is a function of jitBudgetSource, name, warmed by warm and
// counted for run: a call entered at its loop's start that takes edges
// back edges of it, or more (gen's, run by drain's).
type jitBudgetCase struct {
	name, warm, run string
	edges           uint64
	// memory says the loop counts its budget in memory: a call of Go on
	// its every turn.
	memory bool
}

var jitBudgetCases = []jitBudgetCase{
	{"sum", "sum(50)", "sum(20000)", 20000, false},
	{"find", "find(arr, 3)", "find(arr, 4000)", 4000, false},
	{"rem", "rem(50)", "rem(20000)", 20000, false},
	// Its last element no number: a guard fails, the loop left at an
	// exit.
	{"total", "total(arr)", "total(odd)", 5000, false},
	{"fill", "fill(50)", "fill(20000)", 20000, false},
	{"gen", "drain(50)", "drain(3000)", 0, false},
	// Calls of Go alone in the loop, made through the call's lowering --
	// an append that grows the array, a built-in's on some turns (its
	// result kept apart from the loop's chain: a turn as long as the
	// counter's update counts in memory; the budget's register a value
	// only those turns read gives up, as its every turn's keep theirs,
	// mir's held), one before a throw to a handler in the loop -- and a
	// built-in's on every turn, which leaves the budget in memory.
	{"pushes", "pushes(50)", "pushes(20000)", 20000, false},
	{"throws", "throws(50)", "throws(4000)", 4000, false},
	{"nows", "nows(50)", "nows(20000)", 20000, false},
	{"skips", "skips(50)", "skips(20000)", 20000, false},
	{"everyNow", "everyNow(50)", "everyNow(20000)", 20000, true},
	{"doNow", "doNow(50)", "doNow(20000)", 19999, true},
	{"joinNow", "joinNow(50)", "joinNow(20000)", 20000, true},
	{"latchA", "latchA(50)", "latchA(20000)", 19998, false},
	{"latchB", "latchB(50)", "latchB(20000)", 19998, false},
	// Additions of strings and of numbers at one site, on some turns: a
	// sum of numbers clears the string its cell held.
	{"sums", "sums(mixed, 50)", "sums(mixed, 20000)", 20000, false},
	{"orNow", "orNow(50)", "orNow(20000)", 19999, false},
}

// A loop with calls of Go takes the budget's register only where no value
// its every turn reads gives one up (mir's held): microbench's
// string_at_negative with a number more, whose turn reads its bound and calls
// Go for a string's at on its slow way, uses as many slots as with every budget in
// memory, and on amd64, whose turn's values fill the registers, keeps
// the bound in its register and counts its budget in memory (arm64 has
// a register to spare for it). Weighed by cost, the bound had been
// loaded from its slot every turn for the budget's register, 12% slower
// on a Ryzen 5 3600.
func TestJITBudgetYieldsToTurnReads(t *testing.T) {
	t.Parallel()
	if !regNativeDefault {
		t.Skip("no native handlers")
	}
	const src = `
		function f(n) {
			var s = "abcdefghijklmnop", h = 0, i, j, a = 1;
			for (j = 0; j < n; j++) {
				i = j & 15;
				a = (a ^ j) + 1 | 0;
				if (s.at(-1 - i) === "e")
					h++;
			}
			return h + a;
		}`
	compiled := func(memory bool) (regs, spills int) {
		seen := false
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.noBudgetRegs, jc.noC2 = switchOff, switchOn
			if memory {
				jc.noBudgetRegs = switchOn
			}
			jc.codeHook = func(fn JITFunction, _ []byte, c *mir.Code) {
				if fn.Name == "f" {
					seen = true
					regs, spills = regs+c.RegBudgets, max(spills, c.Spills)
				}
			}
		})
		r := jitRuntimeForTest(t, Config{JIT: true})
		defer func() { r.Close(); r.ReleaseClosed() }()
		r.SetJITBackground(false)
		for _, s := range []string{src, "f(5000)", "f(5000)", "f(5000)"} {
			if _, err := r.Run(compileForTest(t, s)); err != nil {
				t.Fatal(err)
			}
		}
		if !seen {
			t.Fatal("f was not compiled")
		}
		return regs, spills
	}
	regs, spills := compiled(false)
	memRegs, memSpills := compiled(true)
	if memRegs != 0 || runtime.GOARCH == "amd64" && regs != 0 {
		t.Errorf("f's loop counts its budget in a register (%d, %d with every budget in memory), want in memory", regs, memRegs)
	}
	if spills != memSpills {
		t.Errorf("f's code uses %d spill slots, %d with every budget in memory", spills, memSpills)
	}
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
	return e.ssaStats.work - before, loop, reads, r.backEdges, r.strGo(v.String()), regs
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
	// Serial: compares where two runs call Go, some of them to refill what
	// native code allocates from, which moves with what a cycle of Go's
	// collector lets go of in one of them: held off.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	holdCollector(t)
	for _, budget := range []uint16{0, 7} {
		for _, marking := range []bool{false, true} {
			for _, tc := range jitBudgetCases {
				t.Run(fmt.Sprintf("%s budget %d marking %v", tc.name, budget, marking), func(t *testing.T) {
					// Serial: under its parent's hold.
					work, loop, _, _, out, regs := jitBudgetCounts(t, false, budget, marking, false, tc)
					wantWork, _, _, _, wantOut, memRegs := jitBudgetCounts(t, true, budget, marking, false, tc)
					// Without the native handlers (QJS_NONATIVE) no lattice is
					// learned and the builder speculates numbers: sum's turn is
					// then as long as the counter's own update, and its loop
					// counts in memory (findBudgets' turnChain). The counts are
					// compared all the same.
					if tc.memory && regs != 0 {
						countFatalf(t, "%s's loops counting their budget in a register: %d, want none (a call of Go on every turn)", tc.name, regs)
					}
					if !tc.memory && regs == 0 && regNativeDefault || memRegs != 0 {
						countFatalf(t, "%s's loops counting their budget in a register: %d, and %d with every budget in memory; want some, and none", tc.name, regs, memRegs)
					}
					if out != wantOut {
						t.Fatalf("%s returned %q, want %q", tc.run, out, wantOut)
					}
					if wantWork < tc.edges*loop {
						countFatalf(t, "%s: Go counted %d of native work with the budget in memory for %d back edges of a loop of %d", tc.name, wantWork, tc.edges, loop)
					}
					if work != wantWork {
						countErrorf(t, "%s: Go counted %d of native work, %d with the budget in memory", tc.name, work, wantWork)
					}
					_, _, reads, end, out, _ := jitBudgetCounts(t, false, budget, marking, true, tc)
					_, _, wantReads, wantEnd, wantOut2, _ := jitBudgetCounts(t, true, budget, marking, true, tc)
					if out != wantOut2 {
						t.Fatalf("%s returned %q, want %q", tc.run, out, wantOut2)
					}
					if len(wantReads) == 0 && tc.name != "sum" && tc.name != "find" && tc.name != "total" {
						countFatalf(t, "%s: Go read no count", tc.name)
					}
					if !slices.Equal(reads, wantReads) || end != wantEnd {
						k := 0
						for k < min(len(reads), len(wantReads)) && reads[k] == wantReads[k] {
							k++
						}
						lo := max(k-2, 0)
						countErrorf(t, "%s: the counts Go read differ from the memory budget's at read %d of %d (want %d): from read %d, %d, want %d; after %d, want %d",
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

// jitBudgetNestSource is a nest of d while loops, each calling Go on some
// of its turns (Date.now, a built-in its site learns as the interpreter
// runs the function first) with its result kept off the loop's chain, and
// each steered by one counter, so that what lives through the nest is the
// same few values at every depth (linearDeepSource's).
func jitBudgetNestSource(name string, d int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, rounds) {\nvar s = 0, c = 0, t = 0;\n", name)
	for i := range d {
		fmt.Fprintf(&b, "while (c < %d) {\nc = c + 1;\ns = s + a * %d;\nif ((c & 3) == 1) t = Date.now();\n", i+1, i)
	}
	for i := range d {
		fmt.Fprintf(&b, "s = s * 0.5 + %d;\n}\n", d-i)
	}
	b.WriteString("return s + (t > 0 ? 0 : 1);\n}\n")
	return b.String()
}

// The loops that count their budget in a register are found in a time
// linear in the function's values, however deep their nest and whatever
// calls of Go they make: findBudgets scans the body of each loop with no
// other loop in it, which no two such loops share, orders its blocks once
// (turnOrder) and turnChain walks its values once for each of its
// header's phis -- not the body of each loop once for each loop around
// it. A nest of 64 loops each calling Go, eight times a nest of 8, takes
// the prepare phase, where all three are, about eight times the steps, as
// a value.
func TestJITBudgetsFoundLinear(t *testing.T) {
	// Serial: forces collections (runtime.GC, through linearCompileOf),
	// each a cycle over the whole process's heap.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	plain := func(*Runtime) []Value { return []Value{Float(3), Float(2)} }
	var steps [2]int64
	var values [2]int
	for k, d := range []int{8, 64} {
		name := fmt.Sprintf("nest%d", d)
		c := linearCompileOf(t, jitBudgetNestSource(name, d), name, plain, true)
		steps[k], values[k] = c.steps[0][mir.PhasePrepare], c.values
		t.Logf("a nest of %d loops calling Go: %d values, prepare %d steps (%.2f a value)", d, c.values, steps[k], float64(steps[k])/float64(max(c.values, 1)))
	}
	perValue := func(k int) float64 { return float64(steps[k]) / float64(max(values[k], 1)) }
	if perValue(1) > 2*perValue(0) {
		t.Errorf("the prepare phase took %.2f steps a value for a nest of 64 loops calling Go, %.2f for a nest of 8: more than twice", perValue(1), perValue(0))
	}
}

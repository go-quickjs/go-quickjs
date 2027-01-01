//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"encoding/json"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// TestJITPeelsWhereAGuardLeaves holds the builder's choice of the loops it
// peels (ssa's decidePeel), made once a loop's own blocks are built, to
// what peeling then does. Every function the JIT compiles over a corpus is
// built twice from its feedback once the corpus has run, each loop it may
// peel peeled (ssa.PeelAll) and none peeled (ssa.PeelNone), and
// optimized; a loop's guards of values defined outside it (ssa.Func's
// PeelGuards) that the build peeled does not have are the ones its peeled
// iteration took out of it. A loop the builder peels takes at least one
// out, and a loop it does not takes none, but for the loops of
// jitPeelResidue's list, where only Optimize knows what the choice needs,
// each listed by its corpus, the way it differs and why (the list's
// header). The test fails on a loop that differs and is not listed, either
// way, on one listed that no longer differs, so that the list only shrinks,
// and on one listed under another class than it finds; QUICKJS_JIT_PEEL_RESIDUE=update writes a corpus's entries
// anew, each classed by why Optimize needs no copy for it or what the
// builder does not see, for a review of each class. A run of a corpus
// judges the same functions as every other (jitPeelRun). The corpus is the
// micro-benchmarks; TestJITPeelsWhereAGuardLeavesInCorpora's are Octane
// and Web Tooling's tools. The list is of the default runtime's feedback:
// under QJS_JIT_STRESS, which compiles and deoptimizes elsewhere, the test
// does not run.
func TestJITPeelsWhereAGuardLeaves(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	if jitStressDefault != (jitStressConfig{}) {
		t.Skip("the list is of the default runtime's feedback, not QJS_JIT_STRESS's")
	}
	collectWhenDue(t) // a collection takes of what the sites have learned
	src, _ := microSuiteSrc(t)
	jitPeelContract(t, "micro", jitPeelFirst, nil, [][2]string{{"micro.js", src}})
}

// TestJITPeelsWhereAGuardLeavesFirstTurn is TestJITPeelsWhereAGuardLeaves's
// rule for two loops not peeled of which peeling takes guards out, told
// apart by why: each way of a branch guards o, and the first turn's way is
// known, so that the copy's guard is on every way to the loop
// (jitPeelFirstTurns); and x === y, asked at every turn, whatever the first
// turn knows.
func TestJITPeelsWhereAGuardLeavesFirstTurn(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	if jitStressDefault != (jitStressConfig{}) {
		t.Skip("the list is of the default runtime's feedback, not QJS_JIT_STRESS's")
	}
	jitPeelContract(t, "turns", jitPeelFirst, nil, [][2]string{{"turns.js", `
		function known(o, n) { let at = 0, s = 0; for (let i = 0; i < n; i++) { if (at === 0) s += o.v; else s -= o.v; at = at + 1 & 3 } return s }
		function same(x, y, n) { let s = 0; for (let i = 0; i < n; i++) { if (x === y) s++; else s += 2 } return s }
		const o = { v: 2 };
		for (let i = 0; i < 50; i++) { known(o, 20); same(o, o, 20) }`}})
}

// TestJITPeelsWhereAGuardLeavesInCorpora is TestJITPeelsWhereAGuardLeaves's
// rule for larger programs: with QUICKJS_JIT_CORPUS, the directory of
// Octane's files, its benchmarks in one runtime and each alone; with
// QUICKJS_JIT_CORPUS_WEBTOOLING, the directory of the Web Tooling
// Benchmark's cli.js (v8bench -bench webtooling), its tools. Each function
// with a loop that ran is judged, by what the interpreter learned of it
// (jitPeelNoted). What native code's exits teach it does not see:
// QUICKJS_JIT_PEEL_HOT=1, for a run by hand, judges instead what each
// corpus compiles as it runs hot (jitPeelHot), and says which loops differ
// and are not listed, failing on none, as those functions are not the same
// from run to run.
func TestJITPeelsWhereAGuardLeavesInCorpora(t *testing.T) {
	// Serial: holds the collector off and collects between scripts.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	if jitStressDefault != (jitStressConfig{}) {
		t.Skip("the list is of the default runtime's feedback, not QJS_JIT_STRESS's")
	}
	run, between := jitPeelNoted, func() { runtime.GC() }
	if os.Getenv("QUICKJS_JIT_PEEL_HOT") != "" {
		run, between = jitPeelHot, nil
	}
	t.Run("octane", func(t *testing.T) {
		// Serial: holds the collector off and collects between scripts.
		dir := os.Getenv("QUICKJS_JIT_CORPUS")
		if dir == "" {
			t.Skip("QUICKJS_JIT_CORPUS names no directory of Octane's files")
		}
		var scripts [][2]string
		for _, f := range []string{"base.js", "richards.js", "deltablue.js", "crypto.js", "raytrace.js",
			"earley-boyer.js", "regexp.js", "splay.js", "navier-stokes.js", "pdfjs.js", "mandreel.js",
			"gbemu-part1.js", "gbemu-part2.js", "code-load.js", "box2d.js", "zlib.js", "zlib-data.js",
			"typescript.js", "typescript-input.js", "typescript-compiler.js"} {
			src, err := os.ReadFile(filepath.Join(dir, f))
			if err != nil {
				t.Fatal(err)
			}
			scripts = append(scripts, [2]string{f, string(src)})
		}
		scripts = append(scripts, [2]string{"run.js", `(() => {
			for (const s of BenchmarkSuite.suites) {
				if (BenchmarkSuite.ResetRNG) BenchmarkSuite.ResetRNG();
				for (const b of s.benchmarks) {
					b.Setup();
					b.run();
					b.TearDown();
				}
			}
		})()`})
		// zlib reads its data as d8's read gives a file.
		data, err := os.ReadFile(filepath.Join(dir, "zlib-data.js"))
		if err != nil {
			t.Fatal(err)
		}
		quoted, _ := json.Marshal(string(data))
		host := `var print = function () {}, alert = function () {}, __zlibData = ` + string(quoted) + `;
			var read = function (name) { return __zlibData; };`
		heavy(t)
		holdCollector(t)
		jitPeelContract(t, "octane", run, between, append([][2]string{{"host.js", host}}, scripts...))
		// Each benchmark alone, as a runner runs it: in one global object
		// of every file, whose bindings a file's removal has changed but by
		// appends, no global binding's load has a place (Value's Epoch),
		// and Mandreel's loops of its heap's arrays, read from globals,
		// were peeled where the whole had them not.
		runOne := `(() => {
			for (const s of BenchmarkSuite.suites) {
				if (BenchmarkSuite.ResetRNG) BenchmarkSuite.ResetRNG();
				for (const b of s.benchmarks) {
					b.Setup();
					b.run();
					b.TearDown();
				}
			}
		})()`
		for _, bench := range [][]string{{"richards.js"}, {"deltablue.js"}, {"crypto.js"}, {"raytrace.js"},
			{"earley-boyer.js"}, {"regexp.js"}, {"splay.js"}, {"navier-stokes.js"}, {"pdfjs.js"}, {"mandreel.js"},
			{"gbemu-part1.js", "gbemu-part2.js"}, {"code-load.js"}, {"box2d.js"}, {"zlib.js", "zlib-data.js"},
			{"typescript.js", "typescript-input.js", "typescript-compiler.js"}} {
			name := strings.TrimSuffix(strings.TrimSuffix(bench[0], ".js"), "-part1")
			t.Run(name, func(t *testing.T) {
				// Serial: holds the collector off and collects between scripts.
				alone := [][2]string{{"host.js", host}, scripts[0]}
				for _, f := range bench {
					for _, sc := range scripts {
						if sc[0] == f {
							alone = append(alone, sc)
						}
					}
				}
				alone = append(alone, [2]string{"run.js", runOne})
				jitPeelContract(t, "octane/"+name, run, between, alone)
			})
		}
	})
	t.Run("webtooling", func(t *testing.T) {
		// Serial: holds the collector off and collects between scripts.
		dir := os.Getenv("QUICKJS_JIT_CORPUS_WEBTOOLING")
		if dir == "" {
			t.Skip("QUICKJS_JIT_CORPUS_WEBTOOLING names no directory of the Web Tooling Benchmark's cli.js")
		}
		b, err := os.ReadFile(filepath.Join(dir, "cli.js"))
		if err != nil {
			t.Fatal(err)
		}
		src := strings.ReplaceAll(string(b), "\r\n", "\n")
		if n := strings.Count(src, "\nsuite.run();\n"); n != 1 {
			t.Fatalf("cli.js: %d lines that run the suite, want 1", n)
		}
		src = strings.Replace(src, "\nsuite.run();\n", "\nglobalThis.__webtoolingSuite = suite;\n", 1)
		heavy(t)
		holdCollector(t)
		scripts := [][2]string{
			{"console.js", `var print = function () {}; globalThis.console = { log() {}, info() {}, warn() {}, debug() {}, error() {} };`},
			{"cli.js", src},
		}
		const tools = 18
		for i := range tools {
			scripts = append(scripts, [2]string{"run.js", fmt.Sprintf(`__webtoolingSuite[%d].fn()`, i)})
		}
		scripts = append(scripts, [2]string{"done.js", fmt.Sprintf(`if (__webtoolingSuite.length !== %d) throw new Error(__webtoolingSuite.length + " tools")`, tools)})
		jitPeelContract(t, "webtooling", run, between, scripts)
	})
}

// jitPeelRun is how jitPeelContract runs a corpus, and so which functions
// it judges: the same from run to run but for jitPeelHot's.
type jitPeelRun int

const (
	// jitPeelHot compiles at the runtime's thresholds and judges what it
	// compiled, which is not the same from run to run: the VM's caches of
	// many shapes and functions find an entry by its address, so that what
	// they let go of, what a site learns by it and when its function's
	// budget is spent follow from where objects lie, and the collector's
	// cycles clear them and have the shape tree swept. Web Tooling's tools
	// so compiled 1,650 to 2,030 functions a run. For a run by hand.
	jitPeelHot jitPeelRun = iota
	// jitPeelFirst compiles each function at its first run.
	jitPeelFirst
	// jitPeelNoted compiles none, and judges each function with a loop that
	// ran for one call's budget. Its caller holds the collector off but
	// between two scripts, where it collects.
	jitPeelNoted
)

// jitPeelContract runs scripts, each a name and its source, as run says,
// and holds the loops of each function it judges to
// TestJITPeelsWhereAGuardLeaves's rule, with corpus's entries of
// jitPeelResidue, exactly. The scripts' clock goes on a millisecond at each
// look, so that what they do by the time is the same in each run: a lodash
// among Web Tooling's counts the calls of a function within 16 ms. between,
// where there is one, is called after each script: a serial test's, which
// collects there.
func jitPeelContract(t *testing.T, corpus string, run jitPeelRun, between func(), scripts [][2]string) {
	var mu sync.Mutex
	seen := map[*bytecode.Function]bool{}
	var cls []*closure
	var roots []*heap.RootCell // cls' templates, while roots is held
	defer func() { runtime.KeepAlive(roots) }()
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.compileNote = func(r *Runtime, cl *closure, _ int) {
			mu.Lock()
			defer mu.Unlock()
			if !seen[cl.fn] {
				seen[cl.fn] = true
				// Judged once the scripts have run, when nothing of the
				// heap's may have what the function learned any more.
				if cl.recordID != 0 {
					roots = append(roots, r.heap.NewHostRoot(heap.RecordValue(heap.RecordTemplate, cl.recordID)))
				}
				cls = append(cls, cl)
			}
		}
	})
	if run == jitPeelNoted {
		jitTestSwitch(t, func(jc *jitTestConfig) { jc.noteOnly = true })
	}
	var r *Runtime
	if run == jitPeelHot {
		r = newTestRuntime(t, microSuiteSeeded(Config{JIT: true}))
	} else {
		r = jitRuntimeForTest(t, microSuiteSeeded(Config{JIT: true}))
	}
	r.SetEvaluator(captureEvaluator)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r.SetClock(func() time.Time { now = now.Add(time.Millisecond); return now })
	// No sweep of the shape tree in the run: an object literal compiled after
	// one may be left unplanned, at which a build ends, and the loops past it
	// would not be judged.
	r.shapes.sweepAt = maxShapes
	for _, s := range scripts {
		if _, err := r.Run(jitPeelScriptForTest(t, s[0], s[1])); err != nil {
			t.Fatalf("%s: %v", s[0], err)
		}
		if between != nil {
			between()
		}
	}
	mu.Lock()
	defer mu.Unlock()
	var differ []jitPeelEntry
	loops, guarded, removing := 0, 0, 0
	var unbuilt []string
	names, judged := crc32.NewIEEE(), 0
	for i, cl := range cls {
		if cl.recordDead {
			t.Fatalf("%s:%d: its template died before it was judged", corpus, i)
		}
		c := r.regOf(cl)
		if c == nil {
			continue
		}
		p, err := r.jitRegLower(cl, c.rc, jitLowerSSA)
		if err != nil || !jitHasLoop(p) {
			continue
		}
		build := func(mode ssa.PeelMode, ask *ssa.PeelLoop) *ssa.Func {
			f, err := ssa.BuildIn(&ssa.Workspace{Peel: mode, AskFirst: ask}, p, r.jitRegFeedbackFor(cl, p))
			if err != nil {
				return nil
			}
			jitRegShape(f, p, cl, c)
			ssa.Optimize(f)
			return f
		}
		fu := build(ssa.PeelNone, nil)
		fp := build(ssa.PeelAll, nil)
		if fu == nil || fp == nil {
			continue
		}
		gu, known := jitPeelGuardMap(fu)
		gp, _ := jitPeelGuardMap(fp)
		j := jitFunctionOf(cl.fn)
		judged++
		fmt.Fprintf(names, "%s:%d:%s\n", j.Script, j.Line, j.Name)
		for _, pc := range jitLoopsNotBuilt(p, fu) {
			unbuilt = append(unbuilt, fmt.Sprintf("%s:%d:%s at %d", j.Script, j.Line, j.Name, pc))
		}
		named := map[ssa.PeelLoop]bool{}
		for _, v := range fp.PeelVerdicts {
			loops++
			key := v.Loop()
			if named[key] {
				// Each would be judged by the other's guards too.
				t.Errorf("%s:%d:%s: two loops at %d%s", j.Script, j.Line, j.Name, key.PC, inlinedAt(key.Inline))
			}
			named[key] = true
			var gone []string
			inlined, compares, values, addresses := false, 0, 0, 0
			for g, n := range gu[key] {
				if d := n - gp[key][g]; d > 0 {
					gone = append(gone, fmt.Sprintf("%v at %d%s x%d", g.Op, g.Site, inlinedAt(g.Inline), d))
					inlined = inlined || g.Inline != key.Inline
					switch g.Op {
					case ssa.OpPropCell:
						if known[key][g] == n {
							addresses++
						}
					case ssa.OpEqTagged:
						compares++
					case ssa.OpTruth, ssa.OpObjectOf, ssa.OpArrayOf, ssa.OpIndexedOf, ssa.OpUnboxF64, ssa.OpCheckInit, ssa.OpSameObject:
						values++
					}
				}
			}
			sort.Strings(gone)
			if v.Guard {
				guarded++
			}
			if len(gone) != 0 {
				removing++
			}
			at := fmt.Sprintf("%s:%d:%s", j.Script, j.Line, j.Name)
			if corpus == "micro" && !strings.HasPrefix(j.Name, "(") {
				// By its name alone: a row added to the suite moves the
				// lines of all below it, and the list is not to follow.
				at = j.Script + ":" + j.Name
			}
			e := jitPeelEntry{where: fmt.Sprintf("%s, the loop at %d%s", at, key.PC, inlinedAt(key.Inline))}
			switch {
			case v.Guard && len(gone) == 0:
				e.way = "peeled"
				e.why = fmt.Sprintf("peeled for the %v at %d, and takes no guard out", v.Op, v.Site)
				// By why Optimize needs no copy for it: a guard it
				// repeats is made before, past where the builder looks, or
				// one of another op that proves its operand's kind; else by
				// what its operand is before the loops.
				switch {
				case v.Repeats:
					e.class = "repeated"
				case v.Proved:
					e.class = "kind-known"
				case v.Before == ssa.OpKept:
					e.class = "made-before"
				case v.Before == ssa.OpLoadCell && v.Op == ssa.OpObjectOf:
					e.class = "constant"
				case v.Before == ssa.OpPhi:
					e.class = "phi"
				default:
					// None of the classes: the list's reader refuses it.
					e.class = "unclassed"
				}
				e.why += fmt.Sprintf(" (a %v before the loops)", v.Before)
			case !v.Guard && len(gone) != 0:
				e.way = "missed"
				e.why = "not peeled, and peeling takes out " + strings.Join(gone, ", ")
				e.class = "memory"
				switch {
				case jitPeelFirstTurns(gu[key], gp[key], build(ssa.PeelAll, &key), key):
					e.class = "first-turn"
				case inlined:
					e.class = "inlined-argument"
				case addresses == len(gone):
					e.class = "address"
				case compares == len(gone):
					e.class = "comparison"
				case values == len(gone):
					e.class = "excused"
				}
			default:
				continue
			}
			differ = append(differ, e)
		}
	}
	t.Logf("%s: the %d functions with loops, by name in their order: %08x", corpus, judged, names.Sum32())
	t.Logf("%d functions, %d loops peelable, %d with a guard of an invariant, %d whose peeling takes a guard out, %d differ", judged, loops, guarded, removing, len(differ))
	// A loop the build does not come to is compared with nothing: said, as
	// nine loops went unseen so, after object literals a sweep of the shape
	// tree in the run had left unplanned, at which a build ends.
	t.Logf("%d loops not built, so not judged: %s", len(unbuilt), strings.Join(unbuilt, ", "))
	if loops == 0 {
		if strings.Contains(corpus, "/") {
			// A benchmark alone whose compiles have no loop to peel:
			// Octane's code-load, of eval's code.
			return
		}
		t.Fatal("no loop to peel")
	}
	sort.Slice(differ, func(i, k int) bool {
		if differ[i].way != differ[k].way {
			return differ[i].way > differ[k].way
		}
		return differ[i].where < differ[k].where
	})
	if os.Getenv("QUICKJS_JIT_PEEL_RESIDUE") == "update" {
		jitPeelResidueWrite(t, corpus, differ)
		return
	}
	listed, classes := map[[2]string]int{}, map[[2]string]string{}
	for _, e := range jitPeelResidueRead(t) {
		if e.corpus == corpus {
			listed[[2]string{e.way, e.where}]++
			classes[[2]string{e.way, e.where}] = e.class
		}
	}
	for _, e := range differ {
		k := [2]string{e.way, e.where}
		if listed[k] > 0 {
			listed[k]--
			if class := classes[k]; class != e.class && run != jitPeelHot {
				t.Errorf("%s: %s: listed as %s in %s, and is %s", e.where, e.why, class, jitPeelResidue, e.class)
			}
			continue
		}
		if run == jitPeelHot {
			t.Logf("%s: %s (not in %s)", e.where, e.why, jitPeelResidue)
			continue
		}
		t.Errorf("%s: %s (not in %s)", e.where, e.why, jitPeelResidue)
	}
	if run == jitPeelHot {
		return
	}
	var stale []string
	for k, n := range listed {
		for ; n > 0; n-- {
			stale = append(stale, k[0]+" "+k[1])
		}
	}
	sort.Strings(stale)
	for _, s := range stale {
		t.Errorf("%s: listed in %s and no longer differs: take it off the list", s, jitPeelResidue)
	}
}

// jitPeelFirstTurns reports whether every guard a loop, key, has built with
// no loop peeled, whole, and not with every loop peeled, peeled, is back in
// it where the peeled iteration asks each condition known there (ssa's
// Workspace's AskFirst), of which asked is the build: whether they go because
// a branch of the first turn is known on the way into the loop, and for
// nothing else.
func jitPeelFirstTurns(whole, peeled map[ssa.PeelGuard]int, asked *ssa.Func, key ssa.PeelLoop) bool {
	if asked == nil {
		return false
	}
	guards, _ := jitPeelGuardMap(asked)
	for g, n := range whole {
		if n > peeled[g] && guards[key][g] < n {
			return false
		}
	}
	return true
}

// jitHasLoop reports whether p has a loop.
func jitHasLoop(p *ir.Program) bool {
	for pc, in := range p.Code {
		if (in.Op == ir.Jump || in.Op == ir.Branch) && in.Target <= pc {
			return true
		}
	}
	return false
}

// jitLoopsNotBuilt is the PCs of the headers of p's loops that f, built of
// it, has no block at: f's code ends before them, at an exit no path goes
// past.
func jitLoopsNotBuilt(p *ir.Program, f *ssa.Func) (pcs []int) {
	built := map[int]bool{}
	for _, b := range f.Blocks {
		built[b.PC] = true
	}
	for pc, in := range p.Code {
		if (in.Op == ir.Jump || in.Op == ir.Branch) && in.Target <= pc && !built[in.Target] && !slices.Contains(pcs, in.Target) {
			pcs = append(pcs, in.Target)
		}
	}
	return pcs
}

// jitPeelGuardMap is f's PeelGuards by loop and guard, and how many of
// each are known to hold.
func jitPeelGuardMap(f *ssa.Func) (out, known map[ssa.PeelLoop]map[ssa.PeelGuard]int) {
	out, known = map[ssa.PeelLoop]map[ssa.PeelGuard]int{}, map[ssa.PeelLoop]map[ssa.PeelGuard]int{}
	for _, c := range f.PeelGuards() {
		if out[c.Loop] == nil {
			out[c.Loop], known[c.Loop] = map[ssa.PeelGuard]int{}, map[ssa.PeelGuard]int{}
		}
		out[c.Loop][c.Guard] += c.N
		known[c.Loop][c.Guard] += c.Known
	}
	return out, known
}

// jitPeelResidue is TestJITPeelsWhereAGuardLeaves's list of the loops
// whose peeling the builder decides otherwise than a build of each way
// shows.
const jitPeelResidue = "testdata/jit_peel_residue.txt"

// jitPeelEntry is a line of jitPeelResidue: the corpus, the class of why
// the builder decides otherwise (the list's header), the way it differs --
// peeled for a guard that does not leave, or missed one that would -- and
// the loop, by function and header PC; why is the guards, for a failure's
// message.
type jitPeelEntry struct {
	corpus, class, way, where string
	why                       string
}

// jitPeelClasses are jitPeelResidue's classes, by the way each differs
// (the list's header).
var jitPeelClasses = map[string]string{
	"repeated":         "peeled",
	"made-before":      "peeled",
	"constant":         "peeled",
	"phi":              "peeled",
	"kind-known":       "peeled",
	"memory":           "missed",
	"address":          "missed",
	"inlined-argument": "missed",
	"comparison":       "missed",
	"excused":          "missed",
	"first-turn":       "missed",
}

var jitPeelResidueMu sync.Mutex

// jitPeelResidueRead is jitPeelResidue's entries.
func jitPeelResidueRead(t *testing.T) []jitPeelEntry {
	t.Helper()
	jitPeelResidueMu.Lock()
	defer jitPeelResidueMu.Unlock()
	b, err := os.ReadFile(jitPeelResidue)
	if err != nil {
		t.Fatal(err)
	}
	var out []jitPeelEntry
	for i, line := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.SplitN(line, " ", 4)
		if len(f) != 4 {
			t.Fatalf("%s:%d: %q is not corpus, class, way and loop", jitPeelResidue, i+1, line)
		}
		if jitPeelClasses[f[1]] != f[2] {
			t.Fatalf("%s:%d: %q: no class %s of the loops %s", jitPeelResidue, i+1, line, f[1], f[2])
		}
		out = append(out, jitPeelEntry{corpus: f[0], class: f[1], way: f[2], where: f[3]})
	}
	return out
}

// jitPeelResidueWrite writes corpus's entries of jitPeelResidue anew, as
// differ, keeping the other corpora's and the header.
func jitPeelResidueWrite(t *testing.T, corpus string, differ []jitPeelEntry) {
	t.Helper()
	jitPeelResidueMu.Lock()
	defer jitPeelResidueMu.Unlock()
	b, err := os.ReadFile(jitPeelResidue)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimRight(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n"), "\n") {
		if !strings.HasPrefix(line, corpus+" ") {
			out = append(out, line)
		}
	}
	for _, e := range differ {
		out = append(out, corpus+" "+e.class+" "+e.way+" "+e.where)
	}
	// The header first, then the entries by corpus, way and loop.
	head := 0
	for head < len(out) && strings.HasPrefix(out[head], "#") {
		head++
	}
	entries := out[head:]
	sort.SliceStable(entries, func(i, k int) bool {
		a, b := strings.SplitN(entries[i], " ", 4), strings.SplitN(entries[k], " ", 4)
		if a[0] != b[0] || a[2] != b[2] {
			return a[0]+" "+a[2] > b[0]+" "+b[2]
		}
		return a[3] < b[3]
	})
	if err := os.WriteFile(jitPeelResidue, []byte(strings.Join(out, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: %d entries of %s written", jitPeelResidue, len(differ), corpus)
}

// inlinedAt says where a loop or a guard of a callee inlined is inlined
// (ssa.PeelLoop's Inline).
func inlinedAt(s string) string {
	if s == "" {
		return ""
	}
	return " inlined at " + s
}

// jitPeelScriptForTest is src compiled as the script name.
func jitPeelScriptForTest(t *testing.T, name, src string) *bytecode.Function {
	t.Helper()
	prog, err := parser.Parse(src, parser.Options{})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	fn, err := compiler.Compile(prog, compiler.Options{Source: name, Text: src})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return fn
}

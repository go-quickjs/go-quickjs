//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitTestLevel is a level of a native call under way as the oracle of the
// scans' checks finds it (jitLevelsForTest): its function, the code it
// runs, where its frame record is (its window's index), and the context
// its index in its run says (abi.LevelDepth), -1 where it says none.
type jitTestLevel struct {
	fn  *bytecode.Function
	e   *jitRegEntry
	at  int
	ctx int
}

// jitLevelsForTest is every level of a native call under way, the oracle
// the scans by the walk (jit_walkscan.go) are checked against: a level
// the handlers' bridge entered, by its context; and the native callees'
// levels of each run, from its top -- its top view's (jitLevelViews), or,
// where Go has made none, the level its context's words are the window
// and code of, which left native code last -- down its levels' frame
// records to the run's own, each one's context its run's past its index
// (its depth word's, read at its frame's core). Go's views are the top
// level's and its caller's alone (jitTopViews), and a run whose levels
// call by the handlers (jitIn) has none, so the contexts hold no others.
func (r *Runtime) jitLevelsForTest() []jitTestLevel {
	s := r.jit
	var out []jitTestLevel
	end := min(len(s.ssaCtxs), max(s.ctxTop, s.viewTop)+1)
	for i := 0; i < end; i++ {
		run := s.ssaCtxs[i]
		if run.ViewOf != nil {
			continue
		}
		bridged := run.Native != 0
		if bridged {
			if cl := r.jitCtxClosure(run); cl != nil {
				out = append(out, jitTestLevel{fn: cl.fn, e: r.jitRegCodeNamed(run), at: int(jitLevelOf(run).Base()), ctx: i})
			}
		} else if jitLevelOf(run).Live() != 0 || i >= len(s.regRuns) || s.regRuns[i].f == nil {
			continue
		}
		root, ok := r.jitRunWindow(i)
		if !ok {
			continue
		}
		var l jitScanLevel
		if k := r.jitViewsTop(i); k > i {
			v := s.ssaCtxs[k]
			l = jitScanLevel{region: uintptr(jitLevelOf(v).Stack()), window: uintptr(jitLevelOf(v).Locals()), e: r.jitRegCodeNamed(v)}
		} else {
			l = jitScanLevel{region: uintptr(jitLevelOf(run).Stack()), window: uintptr(jitLevelOf(run).Locals())}
			if id := run.CodeID(); id != 0 && id < uint64(len(s.regSelves)) {
				l.e = s.regSelves[id]
			}
		}
		for range len(r.stack) {
			if l.window == root || l.e == nil {
				break
			}
			at, in := r.jitScanRecordAt(l)
			if !in {
				break
			}
			x := jitTestLevel{fn: l.e.key.Value(), e: l.e, at: at, ctx: -1}
			if ri, ok := r.jitStackIndex(l.region); ok && x.fn != nil && !x.fn.Generator && l.e.code != nil {
				if core := ri + l.e.frameEnd() - 3; core >= 0 && core < len(r.stack) {
					x.ctx = i + int(abi.LevelIndexOf(math.Float64bits(r.stack[core].num)))
				}
			}
			out = append(out, x)
			w, ok := r.jitRegWalk(at)
			if !ok || w.window == root {
				break
			}
			l = jitScanLevel{region: w.stack, window: w.window, e: w.e}
		}
	}
	return out
}

// regCalledBelowCtx is regCalledBelow by the oracle (jitLevelsForTest): a
// native call's level of fn whose context is below limit.
func (s *jitState) regCalledBelowCtx(fn *bytecode.Function, limit int) bool {
	for _, l := range s.rt.jitLevelsForTest() {
		if l.fn == fn && l.ctx >= 0 && l.ctx < limit {
			return true
		}
	}
	return false
}

// regCalledFnsCtx is regCalledFns by the oracle (jitLevelsForTest).
func (s *jitState) regCalledFnsCtx() map[*bytecode.Function]bool {
	var fns map[*bytecode.Function]bool
	for _, l := range s.rt.jitLevelsForTest() {
		if l.fn == nil {
			continue
		}
		if fns == nil {
			fns = map[*bytecode.Function]bool{}
		}
		fns[l.fn] = true
	}
	return fns
}

// jitLazyPatchesCtx is jitLazyPatches by the oracle (jitLevelsForTest):
// each native call's whose return goes into e's code.
func (r *Runtime) jitLazyPatchesCtx(e *jitRegEntry) []jitLazyPatch {
	lazy := e.code.LazyExit()
	var ps []jitLazyPatch
	for _, l := range r.jitLevelsForTest() {
		back := r.jitRecordBack(uint64(l.at))
		if *back == 0 || !e.code.Contains(*back) {
			continue
		}
		to := lazy
		if st := e.code.CallAt(*back); st != nil {
			to = e.code.Start() + uintptr(st.Lazy)
		}
		if *back != to {
			ps = append(ps, jitLazyPatch{back, to})
		}
	}
	return ps
}

// jitScanCheck checks a scan's answer by the walk against the contexts',
// and returns the first difference.
func jitScanCheck(r *Runtime, sc jitScan) error {
	s := r.jit
	switch sc.kind {
	case jitScanCalledBelow:
		if want := s.regCalledBelowCtx(sc.e.key.Value(), sc.limit); sc.called != want {
			return fmt.Errorf("regCalledBelow(%s, %d): the walk says %v, the contexts %v", sc.e.key.Value().Name, sc.limit, sc.called, want)
		}
	case jitScanCalledFns:
		want := s.regCalledFnsCtx()
		if !maps.Equal(sc.fns, want) {
			return fmt.Errorf("regCalledFns: the walk finds %s, the contexts %s", jitFnNamesForTest(sc.fns), jitFnNamesForTest(want))
		}
	case jitScanLazyFrames:
		want := r.jitLazyPatchesCtx(sc.e)
		key := func(p jitLazyPatch) string { return fmt.Sprintf("%p>%#x", p.at, p.to) }
		got, wantKeys := make([]string, len(sc.patches)), make([]string, len(want))
		for i, p := range sc.patches {
			got[i] = key(p)
		}
		for i, p := range want {
			wantKeys[i] = key(p)
		}
		slices.Sort(got)
		slices.Sort(wantKeys)
		if !slices.Equal(got, wantKeys) {
			return fmt.Errorf("jitLazyFrames(%s): the walk patches %v, the contexts %v", sc.e.key.Value().Name, got, wantKeys)
		}
	}
	return nil
}

// jitFnNamesForTest is fns' names, sorted.
func jitFnNamesForTest(fns map[*bytecode.Function]bool) []string {
	var names []string
	for fn := range fns {
		names = append(names, fmt.Sprintf("%s@%p", fn.Name, unsafe.Pointer(fn)))
	}
	slices.Sort(names)
	return names
}

// The package's tests' runtimes check every scan's answer by the walk
// against the contexts' (jitTestConfig's scanCheck).
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) {
		c.jit.scanCheck = func(r *Runtime, sc jitScan) {
			if err := jitScanCheck(r, sc); err != nil {
				panic("vm: the walk's scan and the contexts' differ: " + err.Error())
			}
		}
	})
}

// TestJITWalkScans holds the scans by the walk (jit_walkscan.go) to the
// contexts' answers in programs whose native calls are deep while each
// scan is made: a look at all the cache holds (regCalledFns) while a
// recursion calls Go natively, the compile a call of Go asks of code
// native calls run (regCalledBelow), and a dependency broken under the
// levels of a recursion, which sends their returns to their calls' lazy
// prefixes (jitLazyFrames). Each scan must have been made with levels to
// walk; idle and while the collector marks.
func TestJITWalkScans(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarking(t, func(t *testing.T) {
		var made, patched [3]int
		dep := &jitDeps{}
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.deps = func(cl *closure) *jitDeps {
				if cl.fn.Name == "f" {
					return dep
				}
				return nil
			}
			jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "g" || fn.Name == "k" }
			jc.scanCheck = func(r *Runtime, sc jitScan) {
				if err := jitScanCheck(r, sc); err != nil {
					panic("vm: the walk's scan and the contexts' differ: " + err.Error())
				}
				levels := 0
				r.jitScanLevels(func(l jitScanLevel) bool {
					if !l.root {
						levels++
					}
					return true
				})
				if levels != 0 {
					made[sc.kind]++
				}
				patched[sc.kind] += len(sc.patches)
			}
		})
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		jitDefaultsForTest(r)
		k := r.NewFunction("k", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
			x := args[0]
			at, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("at"))
			if x.Number() == at.Number() {
				rt.jitDepsBreak(dep, "test")
			}
			if x.Number() == 1 {
				// A look at all the cache holds, with the recursion's
				// levels under way.
				rt.jit.regCalledFns()
				for _, e := range rt.jit.regCache {
					rt.jit.regCalled(e)
				}
			}
			return x, nil
		})
		if err := r.SetProp(Obj(r.Global()), r.Intern("k"), k); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(compileForTest(t, depsSrc)); err != nil {
			t.Fatal(err)
		}
		warm := "var t = 0; for (var j = 0; j < 500; j++) t += f(20); t"
		for range 2 {
			if v, err := r.Run(compileForTest(t, warm)); err != nil || v.Number() != 500*depsWant(20) {
				t.Fatalf("warm-up: %v, %v", v, err)
			}
		}
		if v, err := r.Run(compileForTest(t, "at = 150; f(200)")); err != nil || v.Number() != depsWant(200) {
			t.Fatalf("broken mid-run: %v, %v, want %v", v, err, depsWant(200))
		}
		for kind, what := range []string{"regCalledBelow", "regCalledFns", "jitLazyFrames"} {
			if made[kind] == 0 {
				t.Errorf("%s: never made with levels to walk; made %v", what, made)
			}
		}
		if patched[jitScanLazyFrames] == 0 {
			t.Errorf("jitLazyFrames sent no return to a lazy prefix")
		}
		t.Logf("scans made with levels %v, patches %v", made, patched)
	})
}

// TestJITWalkScansThroughGenerators holds the walk to a generator's level
// that a loop's step resumed natively: its registers are the generator's
// own values, its frame record below the room past the step's frame (mir's
// genFrame), which the walk finds from its operands' first, and goes on
// through to the step's level -- the generator's level and the step's in
// one stretch, as the contexts order them -- every scan's answer the
// contexts' (scanCheck). Idle and while the collector marks.
func TestJITWalkScansThroughGenerators(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarking(t, func(t *testing.T) {
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		jitDefaultsForTest(r)
		through := 0
		k := r.NewFunction("k", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
			var names []string
			rt.jit.regCalledFns()
			rt.jitScanLevels(func(l jitScanLevel) bool {
				if l.e != nil {
					names = append(names, l.e.key.Value().Name)
				}
				return true
			})
			for i := 0; i+1 < len(names); i++ {
				if names[i] == "g" && names[i+1] == "run" {
					through++
				}
			}
			return args[0], nil
		})
		if err := r.SetProp(Obj(r.Global()), r.Intern("k"), k); err != nil {
			t.Fatal(err)
		}
		src := `
function* g(n) { for (var i = 0; i < n; i++) yield k(i) }
function run() { var s = 0; for (var j = 0; j < 300; j++) for (var v of g(10)) s += v; return s }`
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			if v, err := r.Run(compileForTest(t, "run()")); err != nil || v.Number() != 300*45 {
				t.Fatalf("run(): %v, %v, want %d", v, err, 300*45)
			}
		}
		if through == 0 {
			t.Error("the walk never went from a generator's level to its step's")
		}
		t.Logf("walks through a generator's record: %d", through)
	})
}

// TestJITScanLevelsRecordsInStack holds the scan's frame record addresses
// (jitScanLevel's back) to the VM's stack, at every compile asked for while
// native code runs: a native call's level's two values below its window,
// and none for a run's own -- one at the stack's first value, the script
// run natively from its loop's check, had its address made below the
// stack's array, outside it, which checkptr rejected.
func TestJITScanLevelsRecordsInStack(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		function plain(a, b) { return a * 3 + b }
		function loop(n, late) {
			let s = 0
			for (let i = 0; i < n; i++) {
				s = (s + plain(i, 1)) | 0
				if (i >= late) s = (s + plain(i, 2)) | 0
			}
			return s
		}
		const log = []
		for (let r = 0; r < 12; r++) log.push(loop(400, r < 6 ? 1000 : 200))
		log.length + '|' + log.join()`
	var scans, bottom int
	var bad []string
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.compileNote = func(r *Runtime, _ *closure, _ int) {
			base := uintptr(unsafe.Pointer(unsafe.SliceData(r.stack)))
			end := base + uintptr(len(r.stack))*uintptr(jitEncoding.ValueSize)
			scans++
			r.jitScanLevels(func(l jitScanLevel) bool {
				at, in := r.jitStackIndex(l.window)
				if l.root && in && at == 0 {
					bottom++
				}
				switch a := uintptr(unsafe.Pointer(l.back)); {
				case l.root && l.back != nil:
					bad = append(bad, fmt.Sprintf("run's own level at %d: a record address", at))
				case l.back != nil && (a < base || a >= end):
					bad = append(bad, fmt.Sprintf("level at %d: record address %#x outside the stack", at, a))
				}
				return true
			})
		}
	})
	want := newTestRuntime(t, Config{})
	defer func() { want.Close(); want.ReleaseClosed() }()
	expect, _ := jitRunWithin(t, want, src, 10*time.Second)
	for k := uint16(0); k <= 12; k++ {
		r := jitBackgroundRuntime(t)
		r.jitStress = jitStressConfig{threshold: true, background: true, checks: k}
		if got, _ := jitRunWithin(t, r, src, 10*time.Second); got != expect {
			t.Errorf("installed at check %d: %q, want %q", k, got, expect)
		}
	}
	if bottom == 0 {
		t.Fatalf("no run's own level at the stack's first value in %d scans", scans)
	}
	if len(bad) != 0 {
		t.Fatalf("%d of the scans' levels: %v", len(bad), bad[:min(len(bad), 5)])
	}
}

// TestJITRunContextNamesTheTop holds what a call of Go native code makes
// with no view of the level that called (jitStubCall, jitHostNeedsView)
// reads of the run's context: the top level's code (jitRegCtxEntry), its
// closure (jitCtxClosure) and that it is not the run's own (jitRunOwnTop),
// each as the top's view names it. Read as the run's own level's, a
// native callee's call had its feedback learned into its caller's code,
// which was compiled again without end, and its property sites read in
// its caller's closure.
func TestJITRunContextNamesTheTop(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		function plain(a, b) { return a * 3 + b }
		function loop(n, late) {
			let s = 0
			for (let i = 0; i < n; i++) {
				s = (s + plain(i, 1)) | 0
				if (i >= late) s = (s + plain(i, 2)) | 0
			}
			return s
		}
		const log = []
		for (let r = 0; r < 12; r++) log.push(loop(400, r < 6 ? 1000 : 200))
		log.length + '|' + log.join()`
	var checked int
	var bad []string
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.compileNote = func(r *Runtime, _ *closure, _ int) {
			s := r.jit
			for idx, run := range s.ssaCtxs {
				if idx >= len(s.regRuns) || s.regRuns[idx].f == nil || run.ViewOf != nil || r.jitViewsTop(idx) > idx {
					continue
				}
				if root, ok := r.jitRunWindow(idx); !ok || uintptr(jitLevelOf(run).Locals()) == root || jitLevelOf(run).Locals() == nil {
					continue
				}
				entry, cl, own := r.jitRegCtxEntry(run), r.jitCtxClosure(run), r.jitRunOwnTop(run, idx)
				v := r.jitTopView(run)
				if v == run {
					continue
				}
				want, wantCl := r.jitRegCtxEntry(v), r.jitCtxClosure(v)
				r.jitViewBackRun(run)
				checked++
				if entry != want || cl != wantCl || own {
					bad = append(bad, fmt.Sprintf("run %d: entry %p want %p, closure %p want %p, own %v", idx, entry, want, cl, wantCl, own))
				}
			}
		}
	})
	want := newTestRuntime(t, Config{})
	defer func() { want.Close(); want.ReleaseClosed() }()
	expect, _ := jitRunWithin(t, want, src, 10*time.Second)
	for k := uint16(0); k <= 12; k++ {
		r := jitBackgroundRuntime(t)
		r.jitStress = jitStressConfig{threshold: true, background: true, checks: k}
		if got, _ := jitRunWithin(t, r, src, 10*time.Second); got != expect {
			t.Errorf("installed at check %d: %q, want %q", k, got, expect)
		}
	}
	if checked == 0 {
		t.Fatal("no call of Go from a native callee made with no view")
	}
	if len(bad) != 0 {
		t.Fatalf("%d of %d: %v", len(bad), checked, bad[:min(len(bad), 5)])
	}
}

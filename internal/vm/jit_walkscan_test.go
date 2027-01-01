//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"maps"
	"slices"
	"sync"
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
// unnamed is a native call's context that names no code of its
// (jitRegCodeNamed's breach): any function's, in context ctx, at -1.
type jitTestLevel struct {
	fn      *bytecode.Function
	e       *jitRegEntry
	at      int
	ctx     int
	unnamed bool
}

// jitLevelsForTest is every level of a native call under way, the oracle
// the scans by the walk (jit_walkscan.go) are checked against: a level
// the handlers' bridge entered, by its context; and the native callees'
// levels of each run, from its top -- its top view's (jitLevelViews), or,
// where Go has made none, the level its context's words are the window
// and code of, which left native code last -- down its levels' frame
// records to the run's own, each one's context its run's past its index
// (its depth word's, in its header). Go's views are the top
// level's and its caller's alone (jitTopViews), and a run whose levels
// call by the handlers (jitIn) has none, so the contexts hold no others.
// A native call's context anywhere that names no code of its is an
// unnamed level of its own.
func (r *Runtime) jitLevelsForTest() []jitTestLevel {
	s := r.jit
	var out []jitTestLevel
	if s.ctxTop != 0 {
		for i, c := range s.ssaCtxs {
			if jitLevelOf(c).Live() == abi.LiveCall && r.jitRegCodeNamed(c) == nil {
				out = append(out, jitTestLevel{at: -1, ctx: i, unnamed: true})
			}
		}
	}
	end := min(len(s.ssaCtxs), max(s.ctxTop, s.viewTop)+1)
	for i := 0; i < end; i++ {
		run := s.ssaCtxs[i]
		if run.ViewOf != 0 {
			continue
		}
		if run.Native != 0 {
			// The level the bridge entered: its window its Base, whose
			// register 0 holds the function it runs. Its context's words
			// are a native callee's of it where one left native code
			// last, a level of its own, found below.
			if wb := int(jitLevelOf(run).Base()); wb >= 0 && wb < len(r.stack) && r.stack[wb].IsObject() {
				if fd := r.objFn(r.stack[wb].object()); fd != nil && fd.closure != nil {
					out = append(out, jitTestLevel{fn: fd.closure.fn, e: fd.closure.closureCode.jitReg, at: wb, ctx: i})
				}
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
			if ri, ok := r.jitStackIndex(l.region); ok && x.fn != nil && l.e.code != nil {
				if p := jitStackHeaderAt(r, ri, l.e.code.Frame(), abi.LevelDepth); p != nil {
					x.ctx = i + int(abi.LevelIndexOf(*p))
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
// native call's level of fn whose context is below limit, or any where
// limit is past every context: the contexts are made as Go needs one, and a
// level its native caller made may lie deeper in its run than there are.
func (s *jitState) regCalledBelowCtx(fn *bytecode.Function, limit int) bool {
	all := limit >= len(s.ssaCtxs)
	for _, l := range s.rt.jitLevelsForTest() {
		if (l.unnamed || l.fn == fn) && l.ctx >= 0 && (all || l.ctx < limit) {
			return true
		}
	}
	return false
}

// regCalledFnsCtx is regCalledFns by the oracle (jitLevelsForTest).
func (s *jitState) regCalledFnsCtx() jitCalled {
	var c jitCalled
	for _, l := range s.rt.jitLevelsForTest() {
		if l.unnamed {
			return jitCalled{all: true}
		}
		if l.fn == nil {
			continue
		}
		if c.fns == nil {
			c.fns = map[*bytecode.Function]bool{}
		}
		c.fns[l.fn] = true
	}
	return c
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
		if sc.fns.all != want.all || !want.all && !maps.Equal(sc.fns.fns, want.fns) {
			return fmt.Errorf("regCalledFns: the walk finds %s (every function %v), the contexts %s (%v)", jitFnNamesForTest(sc.fns.fns), sc.fns.all, jitFnNamesForTest(want.fns), want.all)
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

// TestJITWalkScansPastTheContexts asks whether a function's native call is
// under way (regCalled) whose one level lies deeper in its run than there
// are contexts: the native calls of a recursion take none, and the handlers
// run its last callee (cold, which is never compiled), whose loop's check
// asks before Go has made any for them. The walk finds the level, as the
// contexts' answer it is checked against says (scanCheck).
func TestJITWalkScansPastTheContexts(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var r *Runtime
	var last *closure
	asked := 0
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool { return fn.Name != "" }
		// Asked at each back edge's check, before anything else of Go's.
		jc.flushNow = func() uint64 {
			if last == nil || last.closureCode.jitReg == nil {
				return 1000
			}
			for _, l := range r.jitLevelsForTest() {
				if l.fn == last.fn && l.ctx >= len(r.jit.ssaCtxs) {
					asked++
					if !r.jit.regCalled(last.closureCode.jitReg) {
						t.Error("regCalled does not find the level past the contexts")
					}
				}
			}
			return 1000
		}
	})
	r = newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	if _, err := r.Run(compileForTest(t, `
		function cold(x) { let s = x; for (let i = 0; i < 300; i++) s = (s * 7 + i) % 1009; return s }
		function last(x) { let s = 0; for (let i = 0; i < 40; i++) s += i * x; for (let j = 0; j < 30; j++) s += cold(x + j); return s }
		function down(n, x) { if (n === 0) { const a = last(x); return a } const b = down(n - 1, x); return b + 1 }`)); err != nil {
		t.Fatal(err)
	}
	jitClassForTest(t, r, "cold").closureCode.jitRegRefused = true
	want := 0.0
	for i := range 400 {
		v, err := r.Run(compileForTest(t, "down(3, 1) - 3"))
		if err != nil || i != 0 && v.Number() != want {
			t.Fatalf("down(3, 1) - 3: %v, %v, want %v", v, err, want)
		}
		want = v.Number()
	}
	last = jitClassForTest(t, r, "last")
	for range 3 {
		if v, err := r.Run(compileForTest(t, "down(20, 1) - 20")); err != nil || v.Number() != want {
			t.Fatalf("down(20, 1) - 20: %v, %v, want %v", v, err, want)
		}
	}
	if asked == 0 {
		countErrorf(t, "never asked with a level past the contexts")
	}
}

// TestJITWalkScansPastABridgedLevel has a run's native callee (mid) call
// a function the JIT does not take (interp) by the handlers (jitIn),
// which calls optimized code (leaf) that the handlers' bridge enters, in
// the next free context: the one past the context of mid's level, by
// mid's index in its run. A level the bridge entered is marked a native
// call's too (bridgeIn), and the walk took it for the callee of the level
// before it, so that the run's levels had no top to be walked from: a
// scan made under leaf -- here regCalledFns, by which the code cache's
// room keeps what runs (regVictims) -- missed mid. Every scan must
// be the contexts' (scanCheck), find mid and leaf, and the answers be the
// interpreter's; idle and while the collector marks.
func TestJITWalkScansPastABridgedLevel(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
function work(x) { var s = x; for (var k = 0; k < 64; k++) s = (s * 7 + k) % 1009; return s }
function inner(x) { with ({}) { return scan() + x } }
function leaf(x) { var t = work(x); for (var k = 0; k < 1; k++) t += inner(x); return t }
function interp(x) { with ({}) { return leaf(x) + 1 } }
function mid(x) { var s = work(x); for (var i = 0; i < 2; i++) s += interp(x + i); return s }
function outer(n) { var s = 0; for (var i = 0; i < n; i++) s += mid(i) + work(i); return s }`
	run := func(t *testing.T, jitOn bool) (v float64, bridged, found int) {
		r := newTestRuntime(t, Config{JIT: jitOn}.withNative(jitOn))
		defer r.Close()
		if jitOn {
			r.SetJITWarmUp(1, 1)
			// The JIT's own budget, not QJS_JIT_STRESS's, whose polls
			// every few back edges end each run in the interpreter
			// before mid's level calls interp by the handlers: no scan
			// would be made under a level the bridge entered.
			r.jitStress = jitStressConfig{}
		}
		scan := r.NewFunction("scan", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
			if !jitOn || !slices.ContainsFunc(rt.jit.ssaCtxs, func(c *abi.Context) bool { return c.Native != 0 }) {
				return Int(0), nil
			}
			bridged++
			names := map[string]bool{}
			for fn := range rt.jit.regCalledFns().fns {
				names[fn.Name] = true
			}
			if names["mid"] && names["leaf"] {
				found++
			}
			return Int(0), nil
		})
		if err := r.SetProp(Obj(r.Global()), r.Intern("scan"), scan); err != nil {
			t.Fatal(err)
		}
		// leaf compiled, and its call of inner learned (jitInLearn), by
		// runs of its own first: the bridge's level calls by the handlers
		// only where its site has learned its callee.
		for _, src := range []string{setup, "for (var j = 0; j < 20; j++) leaf(j)"} {
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
		}
		for range 4 {
			x, err := r.Run(compileForTest(t, "outer(30)"))
			if err != nil {
				t.Fatal(err)
			}
			v = x.Number()
		}
		return v, bridged, found
	}
	want, _, _ := run(t, false)
	regBothMarking(t, func(t *testing.T) {
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "mid" || fn.Name == "leaf" }
		})
		got, bridged, found := run(t, true)
		if got != want {
			t.Errorf("got %v, want %v", got, want)
		}
		if bridged == 0 || found == 0 {
			countErrorf(t, "scans under a level the bridge entered: %d, %d of them finding mid and leaf", bridged, found)
		}
		t.Logf("scans under a level the bridge entered: %d, %d finding mid and leaf", bridged, found)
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
// with no view of the level that made it (jitStubCall, jitHostNeedsView)
// reads of the run's context, which names the top level: its code
// (jitRegCtxEntry, and the plain property path's owner, jitRegPlainSet),
// the code whose description of the call it is (a routine's GoLast, Go's
// GoState); its closure (jitCtxClosure), one of that code's function; and
// that it is the run's own level only where its window is the run's
// (jitRunOwnTop). Read as the run's own level's, a native callee's call
// had its feedback learned into its caller's code, which was compiled
// again without end, and its property sites read in its caller's closure.
// The callee, never inlined, writes properties, elements of typed arrays
// and asks hasOwnProperty, called plainly, through a super() and from a
// loop, and meets new element types and dictionary objects only once it
// runs natively under its caller's code, with the walk's and the top's
// checks off, which make a view at every call of Go. At least one such
// read must be a native callee's: the test had seen none for a while, its
// probe at the compiles, which only calls that make views reach. Idle and
// while the collector marks, native handlers on and off; the answers the
// interpreter's.
func TestJITRunContextNamesTheTop(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		const keys = ['a', 'b', 'c', 'd', 'e', 'f', 'g', 'h']
		function mk(i) { const o = {}; o[keys[i % 8]] = i; o['x' + (i % 5)] = 1; return o }
		const objs = []
		for (let i = 0; i < 64; i++) objs.push(mk(i))
		const arrays = [new Int8Array(4), new Float64Array(4), new Uint16Array(4), new Int32Array(4), new Float32Array(4), new Uint8ClampedArray(4)]
		const has = Object.prototype.hasOwnProperty
		function leafy(o, k, s, i) {
			o.w = i
			o[k] = (o[k] | 0) + 1
			arrays[i % arrays.length][i % 4] = i
			return s + ':' + has.call(o, k) + (s < 'm' ? 'L' : 'G')
		}
		class P { constructor(k) { this.p = leafy(objs[k % 64], keys[k % 8], 'p' + k, k) } }
		class Q extends P { constructor(k) { super(k); this.q = leafy(objs[(k + 3) % 64], keys[(k + 1) % 8], 'q' + k, k + 1) } }
		function drive(n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				s += leafy(objs[i % 64], keys[i % 8], 's' + i, i).length
				s += new Q(i).q.length
			}
			return s + arrays.map(a => a.join()).join('|').length
		}`
	// And the answers with the code compiled in the background and
	// installed at each check of a run in turn, its native callee's calls
	// of Go reading the run's context whatever was installed under them.
	t.Run("installs", func(t *testing.T) {
		t.Parallel()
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
	})
	for _, native := range []bool{true, false} {
		t.Run(map[bool]string{true: "native", false: "nonative"}[native], func(t *testing.T) {
			t.Parallel()
			regBothMarkingParallel(t, func(t *testing.T) {
				var mu sync.Mutex
				var checked, callee int
				var bad []string
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.walkCheck, jc.topCheck = nil, nil
					jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "leafy" }
					jc.noViewRead = func(r *Runtime, ctx *abi.Context, entry *jitRegEntry) {
						s := r.jit
						// The description of the call being made: a routine's
						// (jitStubCall's GoLast) or Go's own (GoState).
						at := ctx.GoState
						if at == 0 {
							at = ctx.GoLast
						}
						if at == 0 {
							return
						}
						st := (*abi.GoCallState)(*(*unsafe.Pointer)(unsafe.Pointer(&at)))
						var want *jitRegEntry
						for _, e := range s.regCodes {
							if slices.Contains(e.code.GoCallStates(), st) {
								want = e
								break
							}
						}
						if want == nil {
							return
						}
						idx := int(jitLevelOf(ctx).Index())
						root, ok := r.jitRunWindow(idx)
						onTop := ok && uintptr(jitLevelOf(ctx).Locals()) != root
						cl, own := r.jitCtxClosure(ctx), r.jitRunOwnTop(ctx, idx)
						mu.Lock()
						defer mu.Unlock()
						checked++
						if onTop {
							callee++
						}
						if entry != want || cl == nil || cl.fn != want.key.Value() || own == onTop {
							if len(bad) < 5 {
								bad = append(bad, fmt.Sprintf("context %d: entry %p want %p, closure %v, own %v with a callee on top %v", idx, entry, want, cl != nil, own, onTop))
							}
						}
					}
				})
				want := newTestRuntime(t, Config{})
				defer func() { want.Close(); want.ReleaseClosed() }()
				r := newTestRuntime(t, Config{JIT: true}.withNative(native))
				jitDecidedForTest(r)
				r.jitCallThreshold, r.jitICThreshold = 30, 30
				for _, rt := range []*Runtime{want, r} {
					if _, err := rt.Run(compileForTest(t, src)); err != nil {
						t.Fatal(err)
					}
				}
				// Element types and shapes the callee meets only once it
				// runs natively, under drive's code: each learnt by a
				// call of Go with no view of the callee's level.
				for _, round := range []string{`drive(100)`, `drive(500)`, `drive(2000)`,
					`arrays.push(new Int16Array(4), new Uint32Array(4)); drive(500)`,
					`for (let i = 0; i < 64; i++) objs.push({ ['y' + i]: i }); arrays.push(new Uint8Array(4)); drive(2000)`,
					`for (const o of objs) { o.t = 1; delete o.t; for (let j = 0; j < 40; j++) o['z' + j] = j }; drive(2000)`} {
					w, err := want.Run(compileForTest(t, round))
					if err != nil {
						t.Fatal(err)
					}
					g, err := r.Run(compileForTest(t, round))
					if err != nil || g.Number() != w.Number() {
						t.Fatalf("%s = %v, %v; the interpreter's %v", round, g, err, w)
					}
				}
				mu.Lock()
				defer mu.Unlock()
				if checked == 0 || callee == 0 {
					t.Fatalf("%d calls of Go made with no view, %d of them a native callee's: want some of each", checked, callee)
				}
				if len(bad) != 0 {
					t.Fatalf("%d calls checked: %v", checked, bad)
				}
				t.Logf("%d calls of Go with no view checked, %d a native callee's", checked, callee)
			})
		})
	}
}

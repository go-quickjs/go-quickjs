//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// regCalledBelowCtx is regCalledBelow by the contexts: a native call's
// context below limit whose closure runs fn.
func (s *jitState) regCalledBelowCtx(fn *bytecode.Function, limit int) bool {
	for i := 0; i < min(limit, len(s.ssaCtxs)); i++ {
		c := s.ssaCtxs[i]
		if cl := s.rt.jitCtxClosure(c); c.Live == abi.LiveCall && cl != nil && cl.fn == fn {
			return true
		}
	}
	return false
}

// regCalledFnsCtx is regCalledFns by the contexts.
func (s *jitState) regCalledFnsCtx() map[*bytecode.Function]bool {
	var fns map[*bytecode.Function]bool
	for _, c := range s.ssaCtxs {
		if c.Live != abi.LiveCall {
			continue
		}
		if cl := s.rt.jitCtxClosure(c); cl != nil {
			if fns == nil {
				fns = map[*bytecode.Function]bool{}
			}
			fns[cl.fn] = true
		}
	}
	return fns
}

// jitLazyPatchesCtx is jitLazyPatches by the contexts: each native call's
// whose return (jitCallBack) goes into e's code.
func (r *Runtime) jitLazyPatchesCtx(e *jitRegEntry) []jitLazyPatch {
	lazy := e.code.LazyExit()
	var ps []jitLazyPatch
	for _, c := range r.jit.ssaCtxs {
		if c.Live != abi.LiveCall {
			continue
		}
		back := r.jitCallBack(c)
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

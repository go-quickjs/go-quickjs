//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// TestJITEndedLevelIsNoView has Go finish the levels of a deep recursion's
// native calls, each going on natively in its own context, where each
// calls, through the interpreter, code that runs in the next context, the
// one of the level that ended before it: entered by the handlers' bridge,
// or, with the Go handler table, in a stretch Go begins. Left a view of
// the outer run's level it was (abi.Context's ViewOf), the context gave
// the words of that code's call of Go to the run, which went on with
// another level's operands' first. Each answer the interpreter's, with
// the package's checks and, as production runs, with none; idle and while
// the collector marks; and the levels must have gone on natively and the
// bridge entered the code, so that the test tests something.
func TestJITEndedLevelIsNoView(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var obj = {a: 1, b: 'x'}
		function work(o) {
			var s = 0
			for (var i = 0; i < 200; i++) s = (s * 31 + i) | 0
			return s + JSON.stringify(o).length + o.a
		}
		function byHandlers(o) { return work(o) + work(o) }
		function level(n, bad) {
			var r = 0
			if (n === 0) { if (bad) throw new Error('x'); return 1 }
			if (n === 1) { try { r = level(0, bad) } catch (e) { r = 5 } }
			else r = level(n - 1, bad)
			if (bad) r += byHandlers(obj)
			return r + n + arguments.length
		}
		function outer(n, bad) { var a = n * 3, b = a + 1, c = level(n, bad); return a + b * 2 + c }
		function run(n, every) { var s = 0; for (var i = 0; i < n; i++) s += outer(12, i % every === every - 1); return s }`
	for _, checked := range []bool{true, false} {
		t.Run(fmt.Sprintf("checked=%v", checked), func(t *testing.T) {
			// Serial: the runs with no checks after those with them, whose
			// panic ends the process: a run that goes on with another
			// level's words may take memory until none is left.
			regFourParallel(t, func(t *testing.T) {
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.noInline = func(*bytecode.Function) bool { return true }
					if !checked {
						jc.walkCheck, jc.topCheck, jc.resumeCheck = nil, nil, nil
					}
				})
				want := newTestRuntime(t, Config{})
				defer func() { want.Close(); want.ReleaseClosed() }()
				r := jitRuntimeForTest(t, Config{JIT: true})
				for _, rt := range []*Runtime{want, r} {
					if _, err := rt.Run(compileForTest(t, setup)); err != nil {
						t.Fatal(err)
					}
				}
				// Left to the handlers, which the bridge enters work's code
				// from.
				jitClosureOfForTest(t, r, "byHandlers").closureCode.jitRegRefused = true
				var resumed, ins uint64
				for i, src := range []string{"run(2000, 1000000)", "run(500, 7)", "run(500, 3)", "run(500, 2)"} {
					if i == 1 {
						resumed, ins = r.jit.resumedLevels, r.jit.bridgeIns
					}
					wv, werr := want.Run(compileForTest(t, src))
					gv, gerr := r.Run(compileForTest(t, src))
					if werr != nil || gerr != nil || gv.Number() != wv.Number() {
						t.Fatalf("%s: %v, %v; the interpreter's %v, %v", src, gv, gerr, wv, werr)
					}
				}
				if n := r.jit.resumedLevels - resumed; n == 0 {
					t.Error("no unwound level went on natively: the test tests nothing")
				}
				if n := r.jit.bridgeIns - ins; n == 0 && r.jitInOn() {
					t.Error("no code entered by the bridge: the test tests nothing")
				}
			})
		})
	}
}

// TestJITEndedViewHoldsNoWords holds both ways a view goes -- its level
// ended (jitViewEnded), and its run's views dropped (jitViewsGone) -- to
// leaving the context no view, none of the argument words there, which the
// collector does not scan, the level's still.
func TestJITEndedViewHoldsNoWords(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	s := r.jitState()
	for len(s.ssaCtxs) < 2 {
		if !r.jitGrowContexts() {
			t.Fatal("no contexts")
		}
	}
	run, v := s.ssaCtxs[0], s.ssaCtxs[1]
	for name, end := range map[string]func(){
		"ended": func() { jitViewEnded(v) },
		"gone": func() {
			s.setViewTop(s.jitViewRunOf(0), 0, 1, 1, jitViewSiteTop)
			r.jitViewsGone(run)
		},
	} {
		jitLevelOf(v).SetLive(abi.LiveCall)
		v.ViewOf, v.Argc = jitLevelOf(run).Index()+1, 1
		v.Args[0], v.GoArgs[len(v.GoArgs)-1] = abi.GoArg{Num: 1}, abi.GoArg{Num: 1}
		// A generator's window, its values in the heap.
		vals := make([]Value, 4)
		jitLevelOf(v).SetLocals(unsafe.Pointer(&vals[0]))
		jitLevelOf(v).SetStack(unsafe.Pointer(&vals[2]))
		if jitLeftNoView(v) == nil {
			t.Fatal("a view passes for none")
		}
		end()
		if err := jitLeftNoView(v); err != nil || jitLevelOf(v).Live() != 0 {
			t.Errorf("%s: %v, live %d", name, err, jitLevelOf(v).Live())
		}
		if at, ok := r.jitStackIndex(uintptr(jitLevelOf(v).Stack())); !ok || at != 0 || jitLevelOf(v).Locals() == nil {
			t.Errorf("%s: the context's operands at %d, %v; the context no longer one a level ran in: %v", name, at, ok, jitLevelOf(v).Locals() == nil)
		}
	}
}

// TestJITResumesInFrame holds the check of the words a level goes on
// natively with after its native callee ended (jitResumesInFrame) to
// failing where its operands' first is not in its own frame: past its
// callee's, as a view of no level of the run's gave it.
func TestJITResumesInFrame(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitState()
	const window, first, callee, other = 10, 20, 30, 40
	run := &abi.Context{Host: unsafe.Pointer(r)}
	jitLevelOf(run).SetLocals(unsafe.Pointer(&r.stack[window]))
	for at, ok := range map[int]bool{first: true, window - 1: false, callee: false, other: false} {
		jitLevelOf(run).SetStack(unsafe.Pointer(&r.stack[at]))
		if err := jitResumesInFrame(r, run, callee); (err == nil) != ok {
			t.Errorf("operands' first at %d, of a window at %d and a callee's frame at %d: %v", at, window, callee, err)
		}
	}
}

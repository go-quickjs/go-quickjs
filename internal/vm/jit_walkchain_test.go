//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitRegChainCtx is jitRegChain by the contexts: the native calls'
// levels past context root's, each its callee's next context (calleeCtxOf)
// while that is a native call's -- not a level the handlers' bridge
// entered, marked a native call's too, which is a run of its own
// (nativeCalleeIn).
func (r *Runtime) jitRegChainCtx(root int) []jitChainLevel {
	s := r.jit
	var chain []jitChainLevel
	for i := s.calleeCtxOf(root); i < len(s.ssaCtxs) && s.ssaCtxs[i].Live == abi.LiveCall && s.ssaCtxs[i].Native == 0; i = s.calleeCtxOf(i) {
		c := s.ssaCtxs[i]
		x := jitChainLevel{ctx: i, window: uintptr(c.Locals), stack: uintptr(c.Stack)}
		if x.e = r.jitRegCodeNamed(c); x.e == nil {
			if cl := r.jitCtxClosure(c); cl != nil {
				x.e = r.jitRegCodeNow(cl)
			}
		}
		chain = append(chain, x)
	}
	return chain
}

// jitChainCheck checks the levels the records name past context root,
// chain, against the contexts' (jitRegChainCtx): the same levels, in the
// same order, each with the same context, window, operands' first and
// code.
func jitChainCheck(r *Runtime, root int, chain []jitChainLevel) error {
	if jitViewlessForTest(r, root) {
		// A call of Go a native callee made from the run's context, with
		// no view of any level (jitRegGoCallFromRun): the contexts name
		// none of them, the records alone do, which the walk's check
		// holds (jitWalkCheckRun) and TestJITViewlessCalls the answers of.
		return nil
	}
	want := r.jitRegChainCtx(root)
	if len(chain) != len(want) {
		return fmt.Errorf("past context %d: the records name %d levels, the contexts %d", root, len(chain), len(want))
	}
	for k := range chain {
		x, w := chain[k], want[k]
		if x.ctx != w.ctx || x.window != w.window || x.stack != w.stack || x.e != w.e {
			return fmt.Errorf("past context %d, level %d: the records name %+v, the contexts %+v", root, k, x, w)
		}
		// The call that made it, by its record: the state its caller's
		// context names, where that context holds it.
		caller := root
		if k > 0 {
			caller = want[k-1].ctx
		}
		if c := r.jit.ssaCtxs[caller]; c.CallState != 0 && x.callerSt != nil {
			if st := (*abi.CallState)(*(*unsafe.Pointer)(unsafe.Pointer(&c.CallState))); st != x.callerSt {
				return fmt.Errorf("past context %d, level %d: the record names call %p, its caller's context %p", root, k, x.callerSt, st)
			}
		}
	}
	return nil
}

// The package's tests' runtimes check the levels an unwinding and a call
// of Go's put-off frames find by their frame records against the
// contexts' (jitTestConfig's chainCheck).
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) {
		c.jit.chainCheck = func(r *Runtime, root int, chain []jitChainLevel) {
			if err := jitChainCheck(r, root, chain); err != nil {
				panic("vm: the frame records and the contexts name other levels: " + err.Error())
			}
		}
	})
}

// TestJITRegChainMatchesContexts holds the levels an unwinding of native
// calls and a stack trace's put-off frames find by their frame records
// (jitRegChain) to the contexts': recursions that leave native code deep
// -- an exit at a type change, a throw caught below, a stack trace read
// at the bottom, generators resumed natively -- each with chains of levels
// met, idle and while the collector marks.
func TestJITRegChainMatchesContexts(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cases := []struct{ name, setup, run string }{
		{"exits", `
function d(n, x) { if (n === 0) return x * 2; return d(n - 1, x) + 1 }
function run(x) { var s = 0; for (var i = 0; i < 300; i++) s += d(15, i < 299 ? i : x); return s }`, `run(1) + run(1.5) + run("s")`},
		{"unwinds", `
function th(n) { if (n === 0) throw new Error("x" + n); return th(n - 1) + 1 }
function c(n) { try { return th(n) } catch (e) { return e.message.length } }
function run() { var s = 0; for (var i = 0; i < 300; i++) s += c(10); return s }`, "run()"},
		{"traces", `
function st(n) { if (n === 0) return new Error().stack.split("\n").length; return st(n - 1) }
function run() { var s = 0; for (var i = 0; i < 300; i++) s += st(10); return s }`, "run()"},
		{"generators", `
function* g(n, x) { for (var i = 0; i < n; i++) yield d(4, i < n - 1 ? i : x) }
function d(n, x) { if (n === 0) return x * 2; return d(n - 1, x) + 1 }
function run(x) { var s = 0; for (var k = 0; k < 200; k++) for (var v of g(10, k < 199 ? 1 : x)) s += v; return s }`, `run(1) + run(1.5) + run("s")`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			regBothMarking(t, func(t *testing.T) {
				chains, levels, gens := 0, 0, 0
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.chainCheck = func(r *Runtime, root int, chain []jitChainLevel) {
						if err := jitChainCheck(r, root, chain); err != nil {
							panic("vm: the frame records and the contexts name other levels: " + err.Error())
						}
						if len(chain) != 0 {
							chains++
							levels += len(chain)
						}
						for _, x := range chain {
							if fn := x.e.key.Value(); fn != nil && fn.Generator {
								gens++
							}
						}
					}
				})
				jitAgreesForTest(t, tc.setup, tc.run, tc.run, tc.run)
				if chains == 0 {
					t.Errorf("no chain of levels met")
				}
				if tc.name == "generators" && gens == 0 {
					t.Errorf("no generator's level in a chain")
				}
				t.Logf("%d chains, %d levels, %d generators'", chains, levels, gens)
			})
		})
	}
}

// jitRegGensInCtx is jitRegGensIn by the contexts: each from root+1 to
// idx.
func (r *Runtime) jitRegGensInCtx(root, idx int) bool {
	s := r.jit
	for i := root + 1; i <= idx; i++ {
		c := s.ssaCtxs[i]
		if g := jitGenLevel(c, r.jitCtxClosure(c), abi.ExitHost); g != nil && g.reg {
			return true
		}
	}
	return false
}

// regLevelsInCtx is regLevelsIn by the contexts: each from root+1 to
// idx-1.
func (s *jitState) regLevelsInCtx(e *jitRegEntry, root, idx int) int {
	n := 0
	for i := root + 1; i < idx; i++ {
		if c := s.ssaCtxs[i]; c.Live == abi.LiveCall && e.self != 0 && c.CodeID() == uint64(e.self) {
			n++
		}
	}
	return n
}

// jitLevelsCheck checks a count of the levels between a run's and a
// level's made by their frame records, got, against the contexts'.
func jitLevelsCheck(r *Runtime, what, root, idx int, e *jitRegEntry, got int) error {
	if jitViewlessForTest(r, root) {
		// The contexts name none of the levels (jitChainCheck).
		return nil
	}
	var want int
	switch what {
	case jitLevelsGens:
		want = jitBoolCount(r.jitRegGensInCtx(root, idx))
	case jitLevelsOfCode:
		want = r.jit.regLevelsInCtx(e, root, idx)
	}
	if got != want {
		return fmt.Errorf("count %d between contexts %d and %d: the records answer %d, the contexts %d", what, root, idx, got, want)
	}
	return nil
}

func init() {
	testDefaults = append(testDefaults, func(c *testConfig) {
		c.jit.levelsCheck = func(r *Runtime, what, root, idx int, e *jitRegEntry, got int) {
			if err := jitLevelsCheck(r, what, root, idx, e, got); err != nil {
				panic("vm: the frame records and the contexts count other levels: " + err.Error())
			}
		}
	})
}

// TestJITRegLevelCountsMatchContexts holds the counts of levels between a
// run's and a level's made by their frame records -- whether a generator's
// resumption is among them (jitRegGensIn), how many run a code
// (regLevelsIn) -- to the contexts' answers: calls of Go made deep under
// generators resumed natively, and deep under a call of Go whose levels'
// frames are put off while the cache looks at what it holds. Each count
// must have been made past a run's own level; idle and while the
// collector marks.
func TestJITRegLevelCountsMatchContexts(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarking(t, func(t *testing.T) {
		var made [2]int
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.levelsCheck = func(r *Runtime, what, root, idx int, e *jitRegEntry, got int) {
				if err := jitLevelsCheck(r, what, root, idx, e, got); err != nil {
					panic("vm: the frame records and the contexts count other levels: " + err.Error())
				}
				if idx > root+1 {
					made[what]++
				}
			}
		})
		r := jitAgreesForTest(t, `
function* g(n) { for (var i = 0; i < n; i++) yield h(i) }
function h(i) { return d(3, i) }
function d(n, i) { if (n === 0) return JSON.stringify([i]).length; return d(n - 1, i) + 1 }
function run() { var s = 0; for (var k = 0; k < 200; k++) for (var v of g(10)) s += v; return s }`, "run()", "run()", "run()")
		k := r.NewFunction("k", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
			// A look at all the cache holds, under a call of Go whose
			// levels' frames are put off.
			for _, e := range rt.jit.regCache {
				rt.jit.regLevelsOf(e)
			}
			return Undefined, nil
		})
		if err := r.SetProp(Obj(r.Global()), r.Intern("k"), k); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(compileForTest(t, `
function q(n) { if (n === 0) { k(); return 1 } return q(n - 1) + 1 }
var t = 0; for (var j = 0; j < 300; j++) t += q(12); t`)); err != nil {
			t.Fatal(err)
		}
		if made[jitLevelsGens] == 0 {
			t.Errorf("no count of generators' resumptions made past a run's level: %v", made)
		}
		t.Logf("counts made past a run's level: %v", made)
	})
}

// jitViewlessForTest reports whether run root is in a call of Go a native
// callee made from the run's context, with no view of any level
// (jitRegGoCallFromRun): its context holds the callee's words, and no
// view stands.
func jitViewlessForTest(r *Runtime, root int) bool {
	w, ok := r.jitRunWindow(root)
	return ok && r.jitViewsTop(root) == root && uintptr(jitLevelOf(r.jit.ssaCtxs[root]).Locals()) != w
}

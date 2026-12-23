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

// jitGensWalkTop is the level jitRegGensIn is asked of: the one in context
// idx of the run in context root, or, where the run's context holds a
// native callee's words and Go has no view of it (jitViewlessForTest),
// that callee.
func jitGensWalkTop(r *Runtime, root, idx int) jitScanLevel {
	s := r.jit
	c := s.ssaCtxs[root]
	if !jitViewlessForTest(r, root) {
		c = s.ssaCtxs[idx]
	}
	l := jitScanLevel{region: uintptr(jitLevelOf(c).Stack()), window: uintptr(jitLevelOf(c).Locals())}
	if id := c.CodeID(); id != 0 && id < uint64(len(s.regSelves)) {
		l.e = s.regSelves[id]
	}
	return l
}

// jitGensWalked is what jitRegGensIn answers, found by the frame records:
// whether a level from the one in context idx down to the last before the
// run's own, of root, runs a generator's code, and the levels walked. ok is
// false where the records do not lead to the run's level.
func jitGensWalked(r *Runtime, root, idx int) (gens bool, levels int, ok bool) {
	rootWin, ok := r.jitRunWindow(root)
	if !ok {
		return false, 0, false
	}
	l := jitGensWalkTop(r, root, idx)
	for range len(r.stack) {
		if l.window == rootWin {
			return gens, levels, true
		}
		if l.e == nil {
			break
		}
		fn := l.e.key.Value()
		if fn == nil {
			break
		}
		gens = gens || fn.Generator
		levels++
		at, in := r.jitScanRecordAt(l)
		if !in {
			break
		}
		w, ok := r.jitRegWalk(at)
		if !ok {
			break
		}
		l = jitScanLevel{region: w.stack, window: w.window, e: w.e}
	}
	return false, levels, false
}

// jitGensCheck checks what jitRegGensIn answered, got, against the level
// asked of and its caller alone, whatever the depth: a generator's code's
// level, or one whose caller's word says a generator is among its levels.
// The words of the levels below are checked where the whole walk is
// (jitWalkCheckRunN).
func jitGensCheck(r *Runtime, root, idx int, got bool) error {
	rootWin, ok := r.jitRunWindow(root)
	if !ok {
		return nil
	}
	l := jitGensWalkTop(r, root, idx)
	if l.window == rootWin || l.e == nil {
		return nil
	}
	fn := l.e.key.Value()
	if fn == nil {
		return nil
	}
	want := fn.Generator
	if !want {
		at, in := r.jitScanRecordAt(l)
		if !in {
			return nil
		}
		w, ok := r.jitRegWalk(at)
		if !ok {
			return nil
		}
		if w.window != rootWin {
			si, ok := r.jitStackIndex(w.stack)
			if !ok {
				return nil
			}
			p := jitStackHeaderAt(r, si, w.e.code.Frame(), abi.LevelDepth)
			want = p != nil && *p&abi.DepthGens != 0
		}
	}
	if got != want {
		return fmt.Errorf("a generator's resumption among the levels between contexts %d and %d (%s): the depth word says %v, its code and its caller's word %v", root, idx, fn.Name, got, want)
	}
	return nil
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

// jitLevelsCheck checks an answer about the levels between a run's and a
// level's, got: a generator among them (jitGensCheck), or a count made by
// their frame records, against the contexts'.
func jitLevelsCheck(r *Runtime, what, root, idx int, e *jitRegEntry, got int) error {
	if what == jitLevelsGens {
		return jitGensCheck(r, root, idx, got != 0)
	}
	if jitViewlessForTest(r, root) {
		// The contexts name none of the levels (jitChainCheck).
		return nil
	}
	if want := r.jit.regLevelsInCtx(e, root, idx); got != want {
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

// TestJITRegLevelCountsMatchContexts holds the answers about the levels
// between a run's and a level's -- whether a generator's resumption is
// among them (jitRegGensIn, by the level's depth word), how many run a code
// (regLevelsIn, by their frame records) -- to the levels' own: calls of Go made deep under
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

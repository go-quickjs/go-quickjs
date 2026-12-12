//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitWalkStats counts what checks of the walk (jitWalkCheck) met: the
// levels of native calls, those whose records named their callers in
// optimized code (walked), by their lazy prefixes among them (lazy), the
// generators' levels, which have no record, and the levels whose callers
// are no levels of native calls of optimized code (apart).
type jitWalkStats struct {
	levels, walked, lazy, gens, apart, inlined, depths int
}

func (a *jitWalkStats) add(b jitWalkStats) {
	a.levels += b.levels
	a.walked += b.walked
	a.lazy += b.lazy
	a.gens += b.gens
	a.apart += b.apart
	a.inlined += b.inlined
	a.depths += b.depths
}

// jitWalkCheck checks that each level of a native call the contexts hold
// is named by its frame record as the contexts name it (jitRegWalk): the
// caller's code, window, operands' first and call's state, and the
// contexts of the inlined frames the call is made from between them, and
// the level's depth its caller passed it (abi.LevelDepth). A
// level whose record's continuation is in no optimized code was entered
// by the handlers, baseline code or Go, and its caller is no level of a
// native call of optimized code there. It returns the first difference.
func jitWalkCheck(r *Runtime) (n jitWalkStats, err error) {
	s := r.jit
	if s == nil {
		return n, nil
	}
	// A frame given to another function's code by a call in tail position
	// has that function in its window's register 0, which the call's
	// native code writes there (jitRegTailTo, mir's windowTailJump).
	for i := range s.regRuns {
		run := &s.regRuns[i]
		if f := run.f; f != nil && f.callee != nil && run.given && run.wb < len(r.stack) {
			if v := r.stack[run.wb]; !v.IsObject() || v.Object() != f.callee {
				return n, fmt.Errorf("run %d (%s, given): register 0 of its window is not its frame's function", i, f.cl.fn.Name)
			}
		}
	}
	for i, c := range s.ssaCtxs {
		if c.Live != abi.LiveCall {
			continue
		}
		cl := r.jitCtxClosure(c)
		if cl == nil {
			continue
		}
		n.levels++
		j := s.callerCtxOf(i)
		if cl.fn.Generator {
			// No record below a generator's registers, its own values:
			// its return goes to its context's ReturnTo.
			n.gens++
			if ret := c.ReturnTo; ret != 0 {
				if e := s.regCodeAt(ret); e != nil {
					if st := e.code.CallAt(ret); st == nil {
						return n, fmt.Errorf("context %d: a generator's return %#x in code of %s names no call", i, ret, e.key.Value().Name)
					}
				}
			}
			continue
		}
		w, ok := r.jitRegWalk(int(c.Base))
		if !ok {
			n.apart++
			continue
		}
		n.walked++
		if j < 0 {
			return n, fmt.Errorf("context %d (%s): record names a caller in optimized code; no context before it", i, cl.fn.Name)
		}
		caller := s.ssaCtxs[j]
		if w.lazy {
			n.lazy++
		}
		if w.window != uintptr(caller.Locals) || w.stack != uintptr(caller.Stack) {
			return n, fmt.Errorf("context %d (%s): record names window %#x, operands %#x; caller context %d has %#x, %#x", i, cl.fn.Name, w.window, w.stack, j, uintptr(caller.Locals), uintptr(caller.Stack))
		}
		st := uintptr(unsafe.Pointer(w.st))
		if st != caller.CallState && st != caller.CallLast {
			return n, fmt.Errorf("context %d (%s): record names call state %#x; caller context %d has %#x (last %#x)", i, cl.fn.Name, st, j, caller.CallState, caller.CallLast)
		}
		if w.st.InlineN != 0 {
			n.inlined++
		}
		if d := i - j - 1; d != int(w.st.InlineN) {
			return n, fmt.Errorf("context %d (%s): %d contexts of inlined frames below it, its call's state %d", i, cl.fn.Name, d, w.st.InlineN)
		}
		var want *jitRegEntry
		if caller.Live == abi.LiveCall {
			want = r.jitRegCodeNamed(caller)
		} else if j < len(s.regRuns) {
			want = s.regRuns[j].e
		}
		if want != w.e {
			return n, fmt.Errorf("context %d (%s): record's continuation in code of entry %p; caller context %d runs %p", i, cl.fn.Name, w.e, j, want)
		}
		// Its window at its caller's frame's end, where the handlers find
		// the caller's core (abi.CoreAt).
		if end := jitFrameEndForTest(r, caller, want); int(c.Base) != end {
			return n, fmt.Errorf("context %d (%s): window at %d; caller context %d's frame ends at %d", i, cl.fn.Name, c.Base, j, end)
		}
		// Its depth (abi.LevelDepth), as its caller passed it: the
		// caller's, one past each context between them -- the calls'
		// inlined frames -- and a built-in loop's frame below it, as the
		// interpreter counts them (jitInLevelDepth's).
		if p, q := r.jitHeader(c, abi.LevelDepth), r.jitHeader(caller, abi.LevelDepth); p != nil && q != nil {
			n.depths++
			if got, want := *p>>1, *q>>1+uint64(i-j)+uint64(s.jitInLoopBelow(i)); got != want {
				return n, fmt.Errorf("context %d (%s): depth %d; its caller context %d's %d and %d contexts and loops past it make %d", i, cl.fn.Name, got, j, *q>>1, i-j, want)
			}
			if *p&1 != 0 {
				return n, fmt.Errorf("context %d (%s): a native call's level marked Go's", i, cl.fn.Name)
			}
		}
	}
	return n, nil
}

// jitTopEndCheck checks, as native code calls Go, that the level that
// calls, in context c, has its frame end at the stack's top, where the
// handlers find its core (abi.CoreAt) and its next native callee's window
// starts: a native call's level, or a run's own.
func jitTopEndCheck(r *Runtime, c *abi.Context) error {
	s := r.jit
	var e *jitRegEntry
	switch idx := int(c.Level); {
	case c.Live == abi.LiveCall:
		if cl := r.jitCtxClosure(c); cl == nil || cl.fn.Generator {
			// A generator's registers are its own values.
			return nil
		}
		e = r.jitRegCodeNamed(c)
	case c.Live == 0 && idx < len(s.regRuns) && s.regRuns[idx].f != nil && s.ssaCtxs[idx] == c:
		e = s.regRuns[idx].e
	}
	if e == nil || e.code == nil || jitGoInline(c) {
		return nil
	}
	end := jitFrameEndForTest(r, c, e)
	if n := e.snapshot; n != 0 && end >= 0 && r.stackTop == end+n && end+n <= len(r.stack) {
		// A call through the routine that saves every register past the
		// frame's end (mir's savingCall): its snapshot there, its link
		// word, the frame's end, last, the top past it.
		if link := math.Float64bits(r.stack[end+n-1].num); link != uint64(end) {
			return fmt.Errorf("context %d: the snapshot's link names %d, its frame's end is %d", c.Level, link, end)
		}
		end += n
	}
	if r.stackTop != end {
		return fmt.Errorf("context %d: the stack's top at %d, its frame's end at %d", c.Level, r.stackTop, end)
	}
	return nil
}

// jitFrameEndForTest is jitLevelTop where c names its operands' first,
// -1 where it names none.
func jitFrameEndForTest(r *Runtime, c *abi.Context, e *jitRegEntry) int {
	if e == nil || c.Stack == nil {
		return -1
	}
	return r.jitLevelTop(c, e)
}

// The package's tests' runtimes check the walk wherever Go reads the
// levels of native calls (jitTestConfig's walkCheck), and the calling
// level's frame's end at each call of Go (topCheck).
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) {
		c.jit.walkCheck = func(r *Runtime, _ int) {
			if _, err := jitWalkCheck(r); err != nil {
				panic("vm: the frame records and the contexts differ: " + err.Error())
			}
		}
		c.jit.topCheck = func(r *Runtime, ctx *abi.Context) {
			if err := jitTopEndCheck(r, ctx); err != nil {
				panic("vm: a level calls Go off the stack's top: " + err.Error())
			}
		}
	})
}

// TestJITWalkMatchesContexts holds the walk of the frame records
// (jitRegWalk) to the contexts at every point Go reads the levels of
// native calls (jitTestConfig's walkCheck): programs whose native calls
// are deep where Go is called from native code, where a level exits, where
// a throw is taken below the level that threw, where a stack trace reads
// the levels, where generators are resumed natively, where calls are made
// from inlined frames, and where a dependency broken under a level sends
// its callees' returns to their calls' lazy prefixes. Each point must have
// been met with levels walked, so that the check is not vacuous; idle and
// while the collector marks.
func TestJITWalkMatchesContexts(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cases := []struct {
		name, setup, run string
		// at are the points that must have been met with levels walked,
		// gens that generators' levels were met, lazy that records named
		// their calls by their lazy prefixes.
		at            []int
		gens, inlined bool
	}{
		{"goCalls", `
function a(n) { if (n === 0) return JSON.stringify({n: n}).length; return b(n - 1) + 1 }
function b(n) { return inl(n) + 1 }
function inl(n) { return a(n) }
function run() { var s = 0; for (var i = 0; i < 300; i++) s += a(20); return s }`, "run()",
			[]int{jitWalkGoCall}, false, true},
		{"exits", `
function d(n, x) { if (n === 0) return x * 2; return d(n - 1, x) + 1 }
function run(x) { var s = 0; for (var i = 0; i < 300; i++) s += d(15, i < 299 ? i : x); return s }`, `run(1) + run(1.5) + run("s")`,
			[]int{jitWalkExit, jitWalkEnter}, false, false},
		{"unwinds", `
function th(n) { if (n === 0) throw new Error("x" + n); return th(n - 1) + 1 }
function c(n) { try { return th(n) } catch (e) { return e.message.length } }
function run() { var s = 0; for (var i = 0; i < 300; i++) s += c(10); return s }`, "run()",
			[]int{jitWalkLevel}, false, false},
		{"throws", `
function p(s) { try { return JSON.parse(s) } catch (e) { return -1 } }
function q(n, s) { return n === 0 ? p(s) : q(n - 1, s) + 1 }
function run() { var t = 0; for (var i = 0; i < 300; i++) t += q(8, i % 2 ? "1" : "{"); return t }`, "run()",
			[]int{jitWalkThrow}, false, false},
		{"traces", `
function st(n) { if (n === 0) return new Error().stack.split("\n").length; return st(n - 1) }
function run() { var s = 0; for (var i = 0; i < 300; i++) s += st(10); return s }`, "run()",
			[]int{jitWalkTrace}, false, false},
		{"generators", `
function* g(n) { for (var i = 0; i < n; i++) yield h(i) }
function h(i) { return JSON.stringify([i]).length }
function run() { var s = 0; for (var k = 0; k < 200; k++) for (var v of g(10)) s += v; return s }`, "run()",
			[]int{jitWalkGoCall}, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			regBothMarking(t, func(t *testing.T) {
				var at [jitWalkPoints]jitWalkStats
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.walkCheck = func(r *Runtime, p int) {
						n, err := jitWalkCheck(r)
						if err != nil {
							panic("vm: the frame records and the contexts differ: " + err.Error())
						}
						at[p].add(n)
					}
				})
				jitAgreesForTest(t, tc.setup, tc.run, tc.run, tc.run)
				var all jitWalkStats
				for _, n := range at {
					all.add(n)
				}
				for _, p := range tc.at {
					if at[p].walked == 0 {
						t.Errorf("point %d: no level walked; met %+v", p, at)
					}
				}
				if tc.gens && all.gens == 0 {
					t.Errorf("no generator's level met: %+v", at)
				}
				if tc.inlined && all.inlined == 0 {
					t.Errorf("no call made from an inlined frame met: %+v", at)
				}
				if all.walked != 0 && all.depths == 0 {
					t.Errorf("no level's depth checked: %+v", at)
				}
				t.Logf("%+v", at)
			})
		})
	}
}

// TestJITWalkNamesLazyPrefixes breaks a dependency of f's code while its
// native callee g runs (depsSrc), which sends g's return to its call's
// lazy prefix (jitLazyFrames): the walk then names f's level and the call
// by the prefix, and the answer is the interpreter's. Idle and while the
// collector marks.
func TestJITWalkNamesLazyPrefixes(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarking(t, func(t *testing.T) {
		dep := &jitDeps{}
		var lazy, walked int
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.deps = func(cl *closure) *jitDeps {
				if cl.fn.Name == "f" {
					return dep
				}
				return nil
			}
			jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "g" || fn.Name == "k" }
			jc.walkCheck = func(r *Runtime, _ int) {
				n, err := jitWalkCheck(r)
				if err != nil {
					panic("vm: the frame records and the contexts differ: " + err.Error())
				}
				lazy += n.lazy
				walked += n.walked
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
		lazy, walked = 0, 0
		if v, err := r.Run(compileForTest(t, "at = 150; f(200)")); err != nil || v.Number() != depsWant(200) {
			t.Fatalf("broken mid-run: %v, %v, want %v", v, err, depsWant(200))
		}
		if walked == 0 || lazy == 0 {
			t.Fatalf("walked %d levels, %d by lazy prefixes: want both", walked, lazy)
		}
	})
}

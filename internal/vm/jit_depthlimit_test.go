//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitRoundsSrc is a recursion whose first frame catches what its end throws
// and recurses again, each round's frames past the last's: a frame that
// caught goes on in its context as a level, Go having taken it over, its own
// run's levels past it, once for each round. The last round recurses
// natively for then frames, whose end does what how says. rounds runs it.
const jitRoundsSrc = `
	var how = 0
	function ends(n) {
		if (how === 0) return n
		if (how === 1) return Math.sqrt(4)
		if (how === 2) return [n, 2].length
		if (how === 3) return look(n)
		throw new TypeError('end')
	}
	function deep(n) { if (n === 0) return ends(n); return deep(n - 1) + 1 }
	function down(n, stop, rounds, then) {
		if (n === stop) throw new Error('at ' + stop)
		try { return down(n + 1, stop, rounds, then) + 1 }
		catch (e) {
			if (n !== 0) throw e
			return rounds === 0 ? deep(then) : down(0, stop, rounds - 1, then) + 1
		}
	}
	function rounds(times, stop, n, then, h) {
		how = h
		var s = ''
		for (var i = 0; i < times; i++) {
			var r
			try { r = down(0, stop, n, then) } catch (e) { r = e.name + ': ' + e.message }
			s += r + ';'
		}
		return s
	}`

// jitLimitRuntimes is an interpreter and a JIT's runtime of depth limit
// limit, 0 for the default, look a function of theirs that calls the given
// one in the JIT's.
func jitLimitRuntimes(t *testing.T, limit int, bg bool, look func(r *Runtime)) (want, r *Runtime) {
	t.Helper()
	regNoInline(t)
	return jitLimitRuntimesOf(t, Config{MaxCallDepth: limit}, bg, look)
}

// jitLimitRuntimesInlining is jitLimitRuntimes, the code inlining what it
// would, on a stack of slots for the frames of such code up to a limit of
// 1,000: what it inlines makes its frame longer than the interpreter's, and
// the frames' limit is to be what ends a recursion here, not the slots
// (TestJITSlotBoundRecursionDepth).
func jitLimitRuntimesInlining(t *testing.T, limit int, bg bool, look func(r *Runtime)) (want, r *Runtime) {
	t.Helper()
	return jitLimitRuntimesOf(t, Config{MaxCallDepth: limit, StackSize: 8 * defaultStackSize}, bg, look)
}

// jitLimitRuntimesOf is jitLimitRuntimes' runtimes, of cfg.
func jitLimitRuntimesOf(t *testing.T, cfg Config, bg bool, look func(r *Runtime)) (want, r *Runtime) {
	t.Helper()
	want = newTestRuntime(t, cfg)
	t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
	cfg.JIT = true
	r = jitRuntimeForTest(t, cfg)
	r.SetJITBackground(bg)
	for _, rt := range []*Runtime{want, r} {
		rt.objSetOwnRaw(rt.global, rt.atoms.intern("look"), Obj(rt.newNativeFunc("look", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
			if rt == r && look != nil {
				look(rt)
			}
			return args[0], nil
		})), propDefault)
	}
	return want, r
}

// jitLimitRun runs src in both and fails unless they answer alike, a throw's
// text with it.
func jitLimitRun(t *testing.T, want, r *Runtime, src string) string {
	t.Helper()
	wv, werr := want.Run(compileForTest(t, src))
	gv, gerr := r.Run(compileForTest(t, src))
	w, g := regNativeShow(want, wv, werr), regNativeShow(r, gv, gerr)
	if g != w {
		t.Fatalf("%.200s\nwith the JIT %.400q\nwithout      %.400q", src, g, w)
	}
	return g
}

// jitRoundsWarm runs jitRoundsSrc's functions until they are compiled.
func jitRoundsWarm(t *testing.T, run func(src string)) {
	t.Helper()
	run(jitRoundsSrc)
	run("rounds(300, 5, 1, 5, 0)")
	for how := range 5 {
		run(fmt.Sprintf("rounds(20, 5, 8, 8, %d)", how))
	}
}

// jitContextsWhole fails where r's contexts are not whole chunks, linked in
// order, with an In block each, and runCtxs is not how many there are.
func jitContextsWhole(t *testing.T, r *Runtime) {
	t.Helper()
	s := r.jit
	n := 0
	for _, b := range s.inBlocks {
		n += len(b)
	}
	if n != len(s.ssaCtxs) || s.runCtxs != n || n > r.jitContextsMost() {
		t.Fatalf("%d contexts, %d in the chunks, runCtxs %d, frames' limit %d", len(s.ssaCtxs), n, s.runCtxs, r.maxFrames)
	}
	for i, c := range s.ssaCtxs {
		if jitLevelOf(c).Index() != uint64(i) || (c.Next == nil) != (i == n-1) {
			t.Fatalf("context %d of %d: index %d, a next %v", i, n, jitLevelOf(c).Index(), c.Next != nil)
		}
	}
}

// TestJITDepthLimitViews recurses to the depth limit, and near it, from
// frames Go took over and has go on natively (jitRoundsSrc), at limits of
// 100, of 1,000 and the default, compiling on the spot and in the
// background: each answer is the interpreter's, a RangeError its text, and
// again after it. The contexts are never more than one for each frame the
// limit allows and the one past the last (jitContextsMost), and at limits of
// 100 and 1,000 the recursions have them all made.
func TestJITDepthLimitViews(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regFourModesParallel(t, func(t *testing.T) {
		for _, limit := range []int{100, 1000, 0} {
			for _, bg := range []bool{false, true} {
				t.Run(fmt.Sprintf("limit=%d/bg=%v", limit, bg), func(t *testing.T) {
					t.Parallel()
					want, r := jitLimitRuntimes(t, limit, bg, nil)
					n := r.maxFrames
					defer func() {
						if most := r.jit.ctxMost; most > r.jitContextsMost() {
							t.Errorf("%d contexts at most, %d for the frames", most, r.jitContextsMost())
						}
					}()
					jitRoundsWarm(t, func(src string) { jitLimitRun(t, want, r, src) })
					if limit == 0 {
						// The tests' checks read every run at each start: a few
						// hundred rounds, then to the limit.
						for _, how := range []int{0, 3, 4} {
							jitLimitRun(t, want, r, fmt.Sprintf("rounds(1, 5, 200, %d, %d)", 4*n, how))
							jitLimitRun(t, want, r, fmt.Sprintf("rounds(2, 5, 200, %d, %d)", n/2, how))
						}
						jitContextsWhole(t, r)
						return
					}
					for range 2 {
						for how := range 5 {
							jitLimitRun(t, want, r, fmt.Sprintf("rounds(2, 5, %d, %d, %d)", n*4/10, n*4/10, how))
							jitLimitRun(t, want, r, fmt.Sprintf("rounds(2, 5, %d, %d, %d)", n*4/10, 4*n, how))
						}
						got := jitLimitRun(t, want, r, fmt.Sprintf("rounds(3, 5, %d, 5, 0)", 3*n))
						if w := strings.Repeat("RangeError: maximum call stack size exceeded;", 3); got != w {
							t.Errorf("past the limit: %q, want %q", got, w)
						}
						jitLimitRun(t, want, r, fmt.Sprintf("rounds(2, %d, 3, 5, 4)", n*9/10))
					}
					jitContextsWhole(t, r)
					if most := r.jit.ctxMost; !bg && r.jitTest.breaks == nil && most < r.jitContextsMost() {
						t.Errorf("%d contexts at most of %d: the test tests nothing", most, r.jitContextsMost())
					}
				})
			}
		}
	})
}

// jitInlinedSrc is recursions of code that inlines its callees, three deep,
// whose innermost leaves native code as how says: into the host, at a shape
// not seen before, at a throw, in a built-in's callback, in a generator's
// step; via's calls of itself are made from inlined frames, and rec leaves
// again in an inlined callee after each of its calls. leaves, which no code
// inlines, leaves at its loop's polls, one frame past edge, whose inlined
// callees go deeper; safe catches what its callee throws, after which each
// level of tries goes on, its inlined callees' frames past safe's. less
// calls, so that its every call has a frame: a body the interpreter answers
// without one is held to the frames' limit only where an interrupt is due.
const jitInlinedSrc = `
	var objs = [{v: 1}, {a: 0, v: 2}, {a: 0, b: 0, v: 3}, {c: 1, v: 4}, {d: 1, v: 5}, {e: 1, v: 6}, {f: 1, v: 7.5}]
	function less(a, b) { return look(a) - b }
	function leaf(how, n) {
		if (how === 1) return look(n)
		if (how === 2) return objs[n % 7].v
		if (how === 3 && n % 3 === 0) throw new Error('leaf ' + n)
		if (how === 4) return [n, 1, 2].sort(less)[0]
		return n + 1
	}
	function in2(how, n) { return leaf(how, n) + 1 }
	function in1(how, n) { return in2(how, n) + 1 }
	function work(how, n) { return in1(how, n) + 1 }
	function rec(how, d, n) { return d === 0 ? work(how, n) : rec(how, d - 1, n) + in1(how, d) }
	function via(how, d, n) { return d === 0 ? work(how, n) : hop1(how, d, n) + 1 }
	function hop1(how, d, n) { return hop2(how, d, n) + in1(how, d) }
	function hop2(how, d, n) { return via(how, d - 1, n) + 1 }
	function loops(how, d, n) { var s = 0; for (var i = 0; i < 12; i++) s += in1(how, i) + (i === 9 ? rec(how, d, n) : 0); return s }
	function* steps(g, how, d, n) { yield in1(how, d); yield g(how, d, n); yield 1 }
	function gens(how, d, n) { var s = 0; for (var v of steps(rec, how, d, n)) s += v; return s }
	function gens2(how, d, n) { var s = 0; for (var v of steps(edge, how, d, n)) s += v; return s }
	function gens3(how, d, n) { var s = 0; for (var v of steps(tries, how, d, n)) s += v; return s }
	function each(how, d, n) { return [1, 2].map(function (x) { return x === 2 ? rec(how, d, n) : in1(how, x) })[1] }
	function caught(how, d, n) { try { return rec(how, d, n) } catch (e) { return e.message.length + in1(0, n) } }
	function leaves(how, n) { var s = 0; for (var i = 0; i < 9; i++) s += i & n; return s + (how === 1 ? look(n) : objs[how === 2 ? n % 7 : 0].v) }
	function edge(how, d, n) { return (d === 0 ? leaves(how, n) : edge(how, d - 1, n)) + in1(how, d) }
	function throws(n) { if (n >= 0) throw n; return n }
	function safe(n) { try { return throws(n) } catch (e) { return e & 7 } }
	function tries(how, d, n) { return (d === 0 ? safe(n) : tries(how, d - 1, n)) + in1(how === 3 ? 0 : how, d) }
	var fs = [rec, via, loops, gens, each, caught, edge, tries, gens2, gens3]
	function under(k, f, how, d, n) { return k > 0 ? under(k - 1, f, how, d, n) + 1 : f(how, d, n) + 1 }
	function natively(k, f, how, d, n) { return k > 0 ? natively(k - 1, f, how, d, n) + 1 : fs[f](how, d, n) + 1 }
	function one(k, f, how, d, n) {
		try { return natively(k, f, how, d, n) } catch (e) { return e.name + ': ' + e.message }
	}
	function other(k, f, how, d, n) {
		try { return under(k, fs[f], how, d, n) } catch (e) { return e.name + ': ' + e.message }
	}
	function all(from, to, step, how) {
		var s = ''
		for (var k = from; k <= to; k += step) for (var f = 0; f < fs.length; f++)
			s += one(k, f, how, k % 5, k) + ',' + other(k, f, how, 2 + k % 3, k) + ';'
		return s
	}`

// TestJITDepthLimitInlined has code that inlines its callees begin at every
// depth up to the limit -- entered by native callers, by the interpreter's
// through the handlers' bridge or Go, at a loop's header, from inlined
// frames, beneath a generator's step and a built-in's callback -- and leave
// native code in the innermost inlined callee, so that each level below goes
// on where its call returns: the answers are the interpreter's, at limits of
// 100 and 1,000. A level goes on at the depth it began at (jitResumeDepth),
// and some go on at the last depth such code may begin at.
func TestJITDepthLimitInlined(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regFourModesParallel(t, func(t *testing.T) {
		for _, limit := range []int{100, 1000} {
			for _, bg := range []bool{false, true} {
				t.Run(fmt.Sprintf("limit=%d/bg=%v", limit, bg), func(t *testing.T) {
					t.Parallel()
					// The levels that went on by the frames left past those
					// their code's inlined callees take, and by the callees.
					left, inlined := map[int]int{}, map[int]int{}
					high := 0
					jitTestSwitch(t, func(jc *jitTestConfig) {
						walk := jc.walkCheck
						jc.walkCheck = func(r *Runtime, at int) {
							high = max(high, r.stackHigh)
							walk(r, at)
						}
						jc.noInline = func(fn *bytecode.Function) bool {
							return fn.Name == "leaves" || fn.Name == "safe" || fn.Name == "throws"
						}
					})
					want, r := jitLimitRuntimesInlining(t, limit, bg, nil)
					if r.jitStress.budget == 0 {
						// A poll each third back edge.
						r.jitStress.budget = 3
					}
					r.jitState().resumedAt = func(r *Runtime, e *jitRegEntry) {
						if e.inlineLevels != 0 {
							left[r.maxFrames-r.frameDepth-e.inlineLevels]++
							inlined[e.inlineLevels]++
						}
					}
					jitLimitRun(t, want, r, jitInlinedSrc)
					jitClosureOfForTest(t, r, "under").closureCode.jitRegRefused = true
					jitClosureOfForTest(t, r, "other").closureCode.jitRegRefused = true
					n := r.maxFrames
					for range 3 {
						jitLimitRun(t, want, r, "all(1, 30, 1, 0)")
					}
					// From where a call with its inlined callees and the few
					// levels below it still fits; a second time, over what
					// the first taught, at the lower limit alone.
					const from = 24
					// At the higher limit, there for the contexts past the first
					// chunk, a run is two ways of leaving in place of the five: 1,
					// which has a level go on with one frame left, and one of the
					// others, all four of which the runs with and those without the
					// background take between them. Under checkptr, where no run is
					// idle, those two have two of the four each.
					before, rounds, hows := r.jit.resumedLevels, 2, []int{0, 1, 2, 3, 4}
					if limit > 100 {
						other := 0
						second := strings.Contains(t.Name(), "/marking")
						if builtWithCheckptr() {
							second = bg
						}
						if second {
							other++
						}
						if strings.Contains(t.Name(), "/nonative") {
							other += 2
						}
						rounds, hows = 1, []int{1, []int{0, 2, 3, 4}[other]}
					}
					for round := range rounds {
						for _, how := range hows {
							jitLimitRun(t, want, r, fmt.Sprintf("all(%d, %d, 1, %d)", n-from, n+1, how))
							if round == 0 {
								jitLimitRun(t, want, r, fmt.Sprintf("all(1, 30, 3, %d)", how))
							}
						}
					}
					// In the background a busy worker may have had none of the
					// code ready yet that such levels run: more rounds, each
					// after the compiles asked for so far are in.
					for more := 0; bg && more < 20 && r.jitTest.breaks == nil && (high == 0 || r.jit.resumedLevels == before); more++ {
						jitWaitDrainForTest(r)
						for _, how := range []int{0, 1, 2, 3, 4} {
							jitLimitRun(t, want, r, fmt.Sprintf("all(1, 30, 3, %d)", how))
						}
					}
					jitContextsWhole(t, r)
					// The frames' limit is what ends each recursion here, not
					// the stack's slots.
					if high > r.stackMax/2 {
						t.Errorf("%d of the stack's %d slots used", high, r.stackMax)
					}
					if r.jitTest.breaks != nil {
						return
					}
					if high == 0 || r.jit.resumedLevels == before {
						t.Error("no level went on natively: the test tests nothing")
					}
					if verifyWindows && !bg {
						most := slices.Max(append(slices.Collect(maps.Keys(inlined)), 0))
						if left[1] == 0 || most < 3 {
							t.Errorf("levels that went on, by the frames left past their inlined callees': %v, by those callees: %v; want some with 1 left, and 3 callees", left, inlined)
						}
						if m := slices.Min(slices.Collect(maps.Keys(left))); m < 1 {
							t.Errorf("a level went on with %d frames left past its inlined callees'", m)
						}
					}
				})
			}
		}
	})
}

// TestJITDepthLimitNeedsViews is TestJITDepthLimitViews' recursion, to the
// limit and past it, with no context to be had for a view past one for each
// frame (jitContextsMost), nor any asked for: every answer is the
// interpreter's.
func TestJITDepthLimitNeedsViews(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	want, r := jitLimitRuntimes(t, 100, false, nil)
	asked, last := 0, 0
	r.jitState().noContextFor = func(r *Runtime, k int) bool {
		asked, last = asked+1, max(last, k)
		return k >= r.jitContextsMost()
	}
	jitRoundsWarm(t, func(src string) { jitLimitRun(t, want, r, src) })
	for how := range 5 {
		for _, src := range []string{"rounds(3, 5, 40, 40, %d)", "rounds(3, 5, 40, 400, %d)", "rounds(3, 90, 3, 5, %d)", "rounds(3, 5, 300, 5, %d)"} {
			jitLimitRun(t, want, r, fmt.Sprintf(src, how))
		}
	}
	if r.jitTest.breaks == nil && r.jit.ctxMost < r.jitContextsMost() {
		t.Errorf("%d contexts at most of %d: the test tests nothing", r.jit.ctxMost, r.jitContextsMost())
	}
	t.Logf("asked for %d times, the last %d of %d", asked, last, r.jitContextsMost())
}

// TestJITDepthLimitContextsGivenBack grows the contexts to one for each
// frame at a limit of 1,000, whose last chunks end at 512 and 1,002, the
// last cut short by the limit: two looks (jitShrinkContexts) after it, what
// is left is the first chunk, and the recursion takes them again. Looks from the
// recursion's end, at depths that have the kept contexts end inside each
// chunk, cut none, and the recursion goes on.
func TestJITDepthLimitContextsGivenBack(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarkingParallel(t, func(t *testing.T) {
		cuts := map[int]int{}
		want, r := jitLimitRuntimes(t, 1000, false, func(r *Runtime) {
			was := len(r.jit.ssaCtxs)
			r.jit.jitShrinkContexts()
			r.jit.jitShrinkContexts()
			jitContextsWhole(t, r)
			if n := len(r.jit.ssaCtxs); n < was {
				cuts[n]++
			}
		})
		jitRoundsWarm(t, func(src string) { jitLimitRun(t, want, r, src) })
		const past = "rounds(2, 5, 400, 500, 4)"
		for range 3 {
			jitLimitRun(t, want, r, past)
			jitContextsWhole(t, r)
			if n := len(r.jit.ssaCtxs); n != r.jitContextsMost() && r.jitTest.breaks == nil {
				t.Fatalf("%d contexts, want %d", n, r.jitContextsMost())
			}
			r.jit.jitShrinkContexts()
			r.jit.jitShrinkContexts()
			jitContextsWhole(t, r)
			if n := len(r.jit.ssaCtxs); n != jitContexts {
				t.Fatalf("%d contexts after two looks found them unused, want %d", n, jitContexts)
			}
			for _, n := range []int{2, 100, 200, 300, 400, 450} {
				jitLimitRun(t, want, r, past)
				jitLimitRun(t, want, r, fmt.Sprintf("rounds(2, 5, %d, 20, 3)", n))
			}
		}
		if len(cuts) < 3 && r.jitTest.breaks == nil {
			t.Errorf("contexts left by the looks inside: %v, want several chunks' ends", cuts)
		}
		t.Logf("left by the looks inside: %v", cuts)
	})
}

// TestJITRunBeginsAtTheLastContext begins runs where every context there may
// be is made: Go's begin up to the frames' limit and no further, as the
// handlers' bridge's do.
func TestJITRunBeginsAtTheLastContext(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const limit = 100
	for _, c := range []struct {
		name          string
		native, begun bool
		top           int
	}{
		{"Go at the limit", false, true, limit},
		{"Go past it", false, false, limit + 1},
		{"bridge at the limit", true, true, limit},
		{"bridge past it", true, false, limit + 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true, MaxCallDepth: limit}.withNative(true))
			defer func() { r.Close(); r.ReleaseClosed() }()
			r.jitStress = jitStressConfig{}
			if r.jitTest.breaks != nil {
				t.Skip("QJS_JIT_STRESS's break throws the code this test enters away")
			}
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			if _, err := r.Run(compileForTest(t, `
				function f(i) { var t = 0; for (var k = 0; k < 20; k++) t += k & 1; return t + i - 9 }
				function caller(n) { var s = 0; for (var i = 0; i < n; i++) s = f(s); return s }`)); err != nil {
				t.Fatal(err)
			}
			jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
			if _, err := r.Run(compileForTest(t, "caller(100)")); err != nil {
				t.Fatal(err)
			}
			if c.native {
				if ins, _, _ := r.JITBridgeCounts(); ins == 0 {
					t.Fatal("f's code not entered by the bridge to begin with")
				}
			}
			s := r.jit
			r.jitContextsFor(limit + 1)
			jitContextsWhole(t, r)
			if n := r.jitContextsMost(); len(s.ssaCtxs) != n || n != limit+2 {
				t.Fatalf("%d contexts, %d at most, want %d", len(s.ssaCtxs), n, limit+2)
			}
			r.jitTest.topMoved = true
			s.ctxTop = c.top
			src, begun := "caller(5)", func() uint64 { ins, _, _ := r.JITBridgeCounts(); return ins }
			if !c.native {
				src, begun = "f(4)", func() uint64 { return s.entries }
			}
			// In native code the loop's calls go to the bridge; the first
			// may be Go's.
			before := begun()
			v, err := r.Run(compileForTest(t, src))
			s.ctxTop = 0
			if err != nil || v.Number() != 5 {
				t.Fatalf("%s = %v, %v; want 5", src, v, err)
			}
			if got := begun() != before; !got && c.begun {
				countErrorf(t, "no run begun at context %d", c.top)
			} else if got != c.begun {
				t.Errorf("a run begun at context %d: %v, want %v", c.top, got, c.begun)
			}
		})
	}
}

// jitRunDepth is the frame depth of the own level of the run in context idx,
// and whether it is its frame's place among the runtime's; else the run is a
// level the handlers' bridge entered whose frame Go has not made, and the
// depth its depth word's: one more than the runtime's as the bridge took
// the call, before it counted the level in the runtime's.
func jitRunDepth(r *Runtime, idx int) (depth int, framed bool) {
	s := r.jit
	if idx < len(s.regRuns) && s.regRuns[idx].f != nil {
		f := s.regRuns[idx].f
		for d := 1; d <= r.frameDepth; d++ {
			if f == &r.frames[(d-1)/frameBlockSize][(d-1)%frameBlockSize] {
				return d, true
			}
		}
		return -1, true
	}
	c := s.ssaCtxs[idx]
	if own, ok := r.jitBridgeOwn(c); ok && s.jitBridgedCtx(c) != nil {
		if p := jitStackHeaderAt(r, own.si, own.e.code.Frame(), abi.LevelDepth); p != nil {
			return int(abi.DepthOf(*p)), false
		}
	}
	return -1, false
}

// TestJITHandlersSpans has runs of native code call into the handlers from
// native callees, beneath an interpreted recursion whose frames Go has not
// made, and the code the handlers call begin runs again beneath them; what
// the innermost throws is caught near the start, and all of it begins again.
// The contexts such a call passes over are the frames of its run's levels
// alone: the runtime's depth it counts from is the run's own level's
// (InDepth0, jitRunDepth), the interpreted frames below it counted there. So
// no more than one context is in use for each frame (jitRegStretchBegin,
// which asks every test's runtime). Where the run's level has no frame of Go's yet, its depth
// word is what the depth is held against: the same counter's, read before
// the bridge counted the level and not after, so that a level counted twice
// or not at all shows there, and a count wrong before the bridge only at the
// calls below whose runs have frames. Each answer is the interpreter's.
func TestJITHandlersSpans(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		var hops = (function () {
			'use strict'
			function hop(k, n) { return begins(k, n) }
			return hop })()
		function inter(d, k, n) { return d > 0 ? inter(d - 1, k, n) + 1 : begins(k, n) }
		function begins(k, n) { var s = 0; for (var i = 0; i < 20; i++) s += i & 1; return s + callee(3, k, n) }
		function callee(m, k, n) { return m > 0 ? callee(m - 1, k, n) + 1 : leaves(k, n) }
		function leaves(k, n) {
			if (k === 0) { if (n > 0) throw new Error('end ' + n); return 1 }
			return (k & 1 ? hops(k - 1, n) : inter(k % 7, k - 1, n)) + 1
		}
		function again(rounds, d, k) {
			try { return inter(d, k, rounds) + 1 } catch (e) { return again(rounds - 1, d, k) + e.message.length }
		}`
	regFourParallel(t, func(t *testing.T) {
		regNoInline(t)
		// The calls into the handlers under way at a run's start, those of
		// runs whose level has no frame of Go's among them, and those that
		// count from another depth than their run's own level's.
		calls, unframed, off := 0, 0, 0
		jitTestSwitch(t, func(jc *jitTestConfig) {
			walk := jc.walkCheck
			jc.walkCheck = func(r *Runtime, at int) {
				if at == jitWalkEnter {
					for in := r.jit.jitInL; in != 0; {
						w := r.jit.jitInCtx(in).Ins()
						in = w.InPrevL
						d, framed := jitRunDepth(r, int(w.InRunAt)-1)
						if calls++; !framed {
							unframed++
						}
						if int(w.InDepth0) != d {
							off++
						}
					}
				}
				walk(r, at)
			}
		})
		want, r := jitLimitRuntimes(t, 0, false, nil)
		jitLimitRun(t, want, r, src)
		for _, name := range []string{"inter", "hops", "again"} {
			jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
		}
		for _, src := range []string{"var s = 0; for (var i = 0; i < 200; i++) s += again(1, 3, 4)", "again(5, 300, 60)", "again(30, 20, 40)", "again(3, 2000, 10)"} {
			jitLimitRun(t, want, r, src)
		}
		if off != 0 {
			t.Errorf("%d of %d calls into the handlers count their run's levels from another depth than its own level's", off, calls)
		}
		if r.runNative && calls == 0 && r.jitTest.breaks == nil {
			countErrorf(t, "no call into the handlers was under way where a run began: the test tests nothing")
		}
		t.Logf("%d calls into the handlers under way at the runs' starts, %d of them of levels with no frame of Go's", calls, unframed)
	})
}

// jitNoViewSrc leaves native code in callees by each way that has Go make
// views of them: a call of Go, an exit, a throw, a stack trace, a call the
// handlers make, a loop's poll.
const jitNoViewSrc = jitRoundsSrc + `
	var objs = [{v: 1}, {a: 0, v: 2}, {a: 0, b: 0, v: 3}, {c: 1, v: 4.5}, {d: 1, v: 'x'}]
	function rare(n) { var o = objs[n % objs.length]; return String(o.v).length + ('' + [n]).length }
	function called(n) { return n + 1 }
	function mid(n, k) { return n > 0 ? mid(n - 1, k) + 1 : rare(k) + called(k) + look(k) + [3, 1, 2].sort((a, b) => a - b).length }
	function loops(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + i) | 0; return s }
	function over(n, k) { return n > 0 ? over(n - 1, k) + 1 : loops(k) }
	function trace(n) { return n > 0 ? trace(n - 1) : new Error('t').stack }
	function glue(f, n) { return f(n) }
	function stack(n) { return new Error('g' + n).stack }
	function bad(n) { throw new Error('b' + n) }
	function glued(n, f, k) { return n > 0 ? glued(n - 1, f, k) + 1 : glue(f, k) }
	function tried(n, k) { try { return glued(n, bad, k) } catch (e) { return e.message } }
	function drive() {
		var s = ''
		for (var i = 0; i < 60; i++) s += mid(4, i) + trace(3).length + JSON.stringify([over(3, 300)]) + glued(3, stack, i).length + tried(2, i) + glue(tried, 2) + glue(trace, 4).length
		s += rounds(30, 6, 2, 6, 1) + rounds(3, 6, 2, 6, 4)
		return s
	}`

// jitNoViewKey names who asked for a native level's context where the hook
// stands: the functions of the package between the question and the call of
// Go, or the exit, that it was asked for.
func jitNoViewKey() string {
	pcs := make([]uintptr, 24)
	fs := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)])
	var names []string
	for {
		f, more := fs.Next()
		name := f.Function[strings.LastIndexByte(f.Function, '.')+1:]
		switch name {
		case "jitContextsFor", "jitMakeContexts", "jitTopViews", "jitLevelViewsWalk", "jitLevelViews", "jitLevelViewsWhole", "jitTopView":
		default:
			names = append(names, name)
		}
		if !more || len(names) == 1 {
			return strings.Join(names, " ")
		}
	}
}

// TestJITNoViewEndsTheCall has Go find no context for a native level at each
// place that asks for one in turn, each in a runtime of its own: the host's
// call ends there with a panic -- which the embedding interface returns as
// its internal error -- with nothing of the script run after, no catch or
// finally of its among it, and the runtime then lets go of its frames and
// its levels as it closes, asking for no view of one. So it does where the
// call is one a Go function under the script made, which recovers the panic
// and returns to the script: the script does not go on. It runs in the build
// with the checks, which alone asks where no context is missing.
func TestJITNoViewEndsTheCall(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	if !verifyWindows {
		t.Skip("a build without the checks asks for a context only where one is missing (jitContextsFor), which no level's is")
	}
	regNoInline(t)
	const script = "try { %s } catch (e) { look('caught') } finally { look('finally') }; look('after')"
	run := func(t *testing.T, native, views, recovered bool, fail func(r *Runtime, key string) bool) (r *Runtime, looked []string, p any) {
		jitTestSwitch(t, func(jc *jitTestConfig) {
			// Views at every call of Go, or where one is needed alone.
			jc.noForcedViews = !views
			if !views {
				// The checks read the views (QJS_TEST_VIEWCHECKS's).
				jc.walkCheck, jc.topCheck = nil, nil
			}
		})
		nativeForTest(t, native)
		r = jitRuntimeForTest(t, Config{JIT: true})
		r.jitState().noContextFor = func(r *Runtime, k int) bool { return fail(r, jitNoViewKey()) }
		down := false
		r.objSetOwnRaw(r.global, r.atoms.intern("look"), Obj(r.newNativeFunc("look", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
			if args[0].IsString() || down {
				looked = append(looked, r.StrCopyGo(args[0].String()))
			}
			return args[0], nil
		})), propDefault)
		if _, err := r.Run(compileForTest(t, jitNoViewSrc)); err != nil {
			t.Fatal(err)
		}
		jitClosureOfForTest(t, r, "glue").closureCode.jitRegRefused = true
		call := "drive()"
		if recovered {
			call = "recovers(drive); look('went on')"
			r.objSetOwnRaw(r.global, r.atoms.intern("recovers"), Obj(r.newNativeFunc("recovers", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
				// As the embedding interface has a host's function end.
				depth := r.FrameDepth()
				func() {
					defer func() { recover() }()
					r.Call(args[0], Undefined, nil)
				}()
				r.unwoundCheck(depth)
				return Undefined, nil
			})), propDefault)
		}
		func() {
			defer func() { p = recover() }()
			if _, err := r.Run(compileForTest(t, fmt.Sprintf(script, call))); err != nil {
				t.Errorf("a script's error: %v", err)
			}
		}()
		return r, looked, p
	}
	for _, c := range []struct{ native, views bool }{{true, false}, {true, true}, {false, false}, {false, true}} {
		t.Run(fmt.Sprintf("native=%v/views=%v", c.native, c.views), func(t *testing.T) {
			t.Parallel()
			seen := map[string]int{}
			r, looked, p := run(t, c.native, c.views, false, func(_ *Runtime, key string) bool { seen[key]++; return false })
			breaks := r.jitTest.breaks != nil
			if p != nil || !slices.Equal(looked, []string{"finally", "after"}) {
				t.Fatalf("with contexts for all: panicked with %v, looked %v", p, looked)
			}
			t.Logf("asked by %v", seen)
			ask := []string{"jitRegBuiltinPutOffMade", "jitRegLevelsFit", "jitRegNestedBeginRunAt", "jitRegStretchEnd"}
			if c.native {
				ask = append(ask, "jitInEnd", "jitInMakeFrames")
			}
			if c.views {
				ask = append(ask, "jitHostCall")
			}
			for _, key := range ask {
				if seen[key] == 0 && !breaks {
					t.Errorf("no context asked for by %s: that way is not tested", key)
				}
			}
			for i, key := range slices.Repeat(slices.Sorted(maps.Keys(seen)), 2) {
				recovered := i >= len(seen)
				name := key
				if recovered {
					name += "/recovered"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					failed := 0
					r, looked, p := run(t, c.native, c.views, recovered, func(_ *Runtime, k string) bool {
						if k == key {
							failed++
						}
						return k == key
					})
					if failed == 0 {
						// A way every run asks by (ask, which the run above
						// holds to) is asked by in this one too; another the
						// run above met need not be.
						if slices.Contains(ask, key) && !breaks {
							t.Fatalf("no context asked for by %s this time", key)
						}
						t.Skip("not asked this time")
					}
					if p == nil || !strings.Contains(fmt.Sprint(p), "no context for a native level") {
						t.Errorf("panicked with %v, want no context for a native level", p)
					}
					if failed != 1 || len(looked) != 0 {
						t.Errorf("after it: asked %d times more, the script ran %v", failed-1, looked)
					}
					// The frames the panic left count as running until the
					// runtime closes, which lets go of all they hold and reads
					// no level for it.
					depth := r.frameDepth
					r.Close()
					r.ReleaseClosed()
					if depth == 0 || r.frameDepth != 0 || r.stack != nil || r.jit != nil || failed != 1 {
						t.Errorf("closed after it: %d frames, then %d, stack let go %v, the JIT's state %v, asked %d times more", depth, r.frameDepth, r.stack == nil, r.jit == nil, failed-1)
					}
				})
			}
		})
	}
}

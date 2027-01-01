//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitExitWork is what Go did for the native calls that left native code
// in a run: the exits of a top level Go finished alone, its caller gone on
// natively (jitState's resumedTops), the levels Go unwound, made frames of
// (regLevelsFound) and made views of (viewsMade).
type jitExitWork struct {
	tops, unwound, found, views uint64
}

func jitExitWorkOf(r *Runtime) jitExitWork {
	s := r.jitState()
	return jitExitWork{tops: s.resumedTops, unwound: s.unwound, found: s.regLevelsFound, views: s.viewsMade}
}

func (w jitExitWork) since(b jitExitWork) jitExitWork {
	return jitExitWork{tops: w.tops - b.tops, unwound: w.unwound - b.unwound, found: w.found - b.found, views: w.views - b.views}
}

// TestJITExitWorkConstantInDepth holds an exit of a native call's level
// deep in a recursion of native calls to the work of its own level, at
// depths n and 2n: Go makes the frame of the level that left alone and
// finishes it, and its caller goes on natively, the levels below never
// leaving native code (jitRegTopExit, and as frames of the native loop,
// jitUnwindTopBegin); and Go's views are of that level and its caller,
// found by the level's index in its run (abi.LevelDepth, jitTopViews).
// Each exit made a frame of every level below it, and
// went on with each in a stretch of its own on Go's stack: an asm.js
// recursion that polled every three calls under QJS_JIT_STRESS's budget
// took 21 s at 4,000 levels, cubic in the depth, and its test ran for
// more than half an hour to the frame limit. The cases: polls every few
// calls, in a function of typed code, which Go's entry runs, and of
// untyped code, which the native loop runs; a deoptimization of the
// deepest level, which makes the levels below leave each in turn at its
// call's return (a lazy exit, as the code is let go); and a throw caught
// one level up, which unwinds every level, as before, which this test
// records. Made from the walk of every level below, the views had made a
// deoptimization at depth n cost about n*n/2 of them.
func TestJITExitWorkConstantInDepth(t *testing.T) {
	t.Parallel()
	asm, err := os.ReadFile("testdata/asm_inline_exits.js")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, setup, warm, last string
		budget                  bool
		// unwinds says every level below the top is unwound, its frame
		// made, as a throw unwinds them.
		unwinds bool
	}{
		{name: "typed", setup: string(asm), warm: `inlineExitsModule.deepw(10)`, last: `inlineExitsModule.deepw(N)`, budget: true},
		{name: "polls", setup: `function deep(n) { if (n === 0) return 0; return deep(n - 1) + 1 }`, warm: `deep(10)`, last: `deep(N)`, budget: true},
		{name: "deopt", setup: `function d(n, x) { if (n === 0) return x * 2; return d(n - 1, x) + 1 }
function w() { var s = 0; for (var i = 0; i < 300; i++) s += d(20, i); return s }`, warm: `w()`, last: `d(N, "s")`},
		{name: "throw", setup: `function t(n) { if (n === 0) throw new Error("x"); return t(n - 1) + 1 }
function c(n) { if (n === 1) { try { return t(0) } catch (e) { return 1 } } return c(n - 1) + 1 }
function w() { var s = 0; for (var i = 0; i < 300; i++) s += c(20); return s }`, warm: `w()`, last: `c(N)`, unwinds: true},
	}
	const n = 1000
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			regBothMarkingParallel(t, func(t *testing.T) {
				var work [2]jitExitWork
				for i, depth := range []int{n, 2 * n} {
					r := jitRuntimeForTest(t, Config{JIT: true})
					if tc.budget {
						r.jitStress = jitStressConfig{budget: 3}
					}
					if _, err := r.Run(compileForTest(t, tc.setup+"\n"+tc.warm)); err != nil {
						t.Fatal(err)
					}
					before := jitExitWorkOf(r)
					v, err := r.Run(compileForTest(t, strings.ReplaceAll(tc.last, "N", strconv.Itoa(depth))))
					work[i] = jitExitWorkOf(r).since(before)
					got, want := regNativeShow(r, v, err), strconv.Itoa(depth)
					if tc.name == "deopt" {
						want = "NaN"
					}
					if got != want {
						t.Fatalf("depth %d: %s, want %s", depth, got, want)
					}
					t.Logf("depth %d: %+v", depth, work[i])
				}
				for i, w := range work {
					depth := uint64(n << i)
					if tc.unwinds {
						// Every level's frame made: the follow-up unwinds to
						// the catching level, the levels above it made
						// frames of, and leaves the rest native.
						if w.found < depth-1 {
							countErrorf(t, "depth %d: %d levels made frames of, want every one", depth, w.found)
						}
						continue
					}
					// Each exit the level's frame alone: as many frames made
					// as exits, all but the run's own callee's a top's whose
					// caller went on natively.
					if w.tops == 0 || w.found != w.unwound || w.unwound > w.tops+2 {
						countErrorf(t, "depth %d: %d exits of tops, %d levels unwound, %d made frames of; want one frame an exit", depth, w.tops, w.unwound, w.found)
					}
					// And the views the level's and its caller's, at its
					// exit and its calls of Go.
					if w.views > 4*w.unwound+4 {
						countErrorf(t, "depth %d: %d views made for %d exits; want at most four an exit", depth, w.views, w.unwound)
					}
				}
			})
		})
	}
}

// TestJITDepthBoundsAreDepthWords holds the bounds a native call checks
// its callee's depth word against (abi.Bounds' DepthLimit, DepthTail) to
// depth words' scale (abi.DepthShift) from the JIT's state's making on,
// before any entry writes them again: made at twice the depth, the scale
// before the level's index took the bits below it, they would have held
// a call the bridge made first below two frames.
func TestJITDepthBoundsAreDepthWords(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true})
	s := r.jitState()
	if got, want := abi.DepthOf(s.bounds.DepthLimit), uint64(r.maxFrames); got != want || s.bounds.DepthLimit&(1<<abi.DepthShift-1) != 0 {
		t.Errorf("DepthLimit %#x: depth %d, want %d and no level", s.bounds.DepthLimit, got, want)
	}
	if got := abi.DepthOf(s.bounds.DepthTail); got != tailCallDepth || s.bounds.DepthTail&(1<<abi.DepthShift-1) != 0 {
		t.Errorf("DepthTail %#x: depth %d, want %d and no level", s.bounds.DepthTail, got, tailCallDepth)
	}
}

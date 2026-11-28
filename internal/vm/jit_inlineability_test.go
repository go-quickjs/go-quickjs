//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"os"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitInlineabilitySrc has a callee with a loop, larger than a callee with
// a loop may be (ssa.MaxInlineLoop), that calls another (looping, inner),
// called by a function that makes no closure (root); and one of the same
// form that calls what it is given (each), given a closure by a function
// that makes it (gives).
const jitInlineabilitySrc = `
function inner(x) { return x * 2 + 1 }
function looping(xs) {
	let s = 0;
	for (let i = 0; i < xs.length; i++) s = (s + inner(xs[i]) * 3 + (xs[i] >> 1) - (s & 7) + i) | 0;
	return s + xs.length;
}
function root(xs) { let t = 0; for (let k = 0; k < 4; k++) t = (t + looping(xs)) | 0; return t }
function each(xs, f) {
	let s = 0;
	for (let i = 0; i < xs.length; i++) s = (s + f(xs[i]) * 3 + (xs[i] >> 1) - (s & 7) + i) | 0;
	return s + xs.length;
}
function gives(xs) {
	const g = (x) => inner(x) + 1;
	let t = 0;
	for (let k = 0; k < 4; k++) t = (t + each(xs, g)) | 0;
	return t;
}
for (let k = 0; k < 300; k++) { root([1, 2, 3, 4]); gives([1, 2, 3, 4]) }
`

// jitInlineabilityRuntimeForTest is a runtime that has run
// jitInlineabilitySrc in the interpreter alone, the JIT made available
// after, and the closures of names.
func jitInlineabilityRuntimeForTest(t *testing.T, names ...string) (*Runtime, []*closure) {
	t.Helper()
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitState().unavailable = true
	if _, err := r.Run(compileForTest(t, jitInlineabilitySrc)); err != nil {
		t.Fatal(err)
	}
	r.jitState().unavailable = false
	var cls []*closure
	for _, name := range names {
		cl := jitGlobalClosureForTest(r, name)
		if cl.reg == nil {
			t.Fatalf("%s has no register code", name)
		}
		cls = append(cls, cl)
	}
	return r, cls
}

// A callee whose register code refuses it -- a loop, larger than a callee
// with a loop may be -- is not gathered by a snapshot's walk, nor are its
// calls discovered: the build refuses it by its code before it makes its
// feedback (ssa.InlineSite's Inlineability), and the build from the
// snapshot is the build from the live feedback. Where the function makes
// a closure, whose build inlines the calls of what callees are given,
// such a callee is gathered: its loop does not refuse it there
// (ssa.InlineCallsGiven).
func TestJITSnapshotWalkSkipsRefusedCallees(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, cls := jitInlineabilityRuntimeForTest(t, "root", "looping", "inner", "gives", "each")
	rootCl, loopingCl, innerCl, givesCl, eachCl := cls[0], cls[1], cls[2], cls[3], cls[4]
	for _, cl := range []*closure{loopingCl, eachCl} {
		if n := jitcompile.InlineSize(cl.reg.rc); n <= ssa.MaxInlineLoop {
			t.Fatalf("%s is %d bytes, within a callee with a loop's bound", cl.fn.Name, n)
		}
	}
	build := func(t *testing.T, cl *closure) *jitWalkData {
		t.Helper()
		j := jitRegJobForTest(t, r, cl)
		t.Cleanup(func() { jit.PutWorkspace(j.w) })
		w := j.snap.s.d.walk
		if w == nil || w.eager != jitWalkDerived {
			t.Fatalf("%s: its inline sites asked on the goroutine", cl.fn.Name)
		}
		snap := jitSnapBuildForTest(t, j, j.snap)
		if strings.HasPrefix(snap, "a miss") || w.missed {
			t.Fatalf("%s: the build from the snapshot missed a callee: %s", cl.fn.Name, snap)
		}
		if live := jitSnapBuildForTest(t, j, r.jitRegFeedbackFor(cl, j.p)); live != snap {
			t.Fatalf("%s: built from the snapshot otherwise than from the feedback", cl.fn.Name)
		}
		return w
	}

	t.Run("refused", func(t *testing.T) {
		w := build(t, rootCl)
		if w.closures {
			t.Fatal("root makes no closure")
		}
		n := w.lookup(loopingCl)
		if n == nil || !n.taken {
			t.Fatal("looping, root's callee, is not a node")
		}
		if n.inl != ir.LoopTooLarge || n.level != 0 {
			t.Fatalf("looping: inlineability %d, level %d; want %d, 0", n.inl, n.level, ir.LoopTooLarge)
		}
		if n.decided {
			t.Fatal("looping's feedback made, its code refusing it")
		}
		if m := w.lookup(innerCl); m != nil {
			t.Fatalf("looping's callee inner gathered (taken %v, level %d)", m.taken, m.level)
		}
	})
	t.Run("given", func(t *testing.T) {
		w := build(t, givesCl)
		if !w.closures {
			t.Fatal("gives makes a closure")
		}
		n := w.lookup(eachCl)
		if n == nil || !n.taken {
			t.Fatal("each, gives's callee, is not a node")
		}
		if n.inl != ir.LoopTooLarge || n.level == 0 {
			t.Fatalf("each: inlineability %d, level %d; want %d, gathered", n.inl, n.level, ir.LoopTooLarge)
		}
	})
}

// What a function's register code decides of its inlining is kept on its
// state for that code, and decided anew of other code: the register code
// a closure of the function runs changed -- a debugger's, a realm's own
// -- the answer is the new code's, not the old one's kept.
func TestJITInlineabilityFollowsTheCode(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, cls := jitInlineabilityRuntimeForTest(t, "looping", "inner")
	loopingCl, innerCl := cls[0], cls[1]
	e := r.jitState().regLearnedOf(r.jitRegKeyOf(loopingCl))
	if got := r.jitRegInlineabilityNow(loopingCl); got != ir.LoopTooLarge {
		t.Fatalf("looping: %d, want %d", got, ir.LoopTooLarge)
	}
	if e.inlineRC != loopingCl.reg.rc || e.inlineability != ir.LoopTooLarge {
		t.Fatal("looping's answer not kept on its state")
	}
	reg := loopingCl.reg
	loopingCl.reg = innerCl.reg
	got := r.jitRegInlineabilityNow(loopingCl)
	loopingCl.reg = reg
	if got != ir.Inlineable {
		t.Fatalf("looping, running inner's code: %d, want %d (Inlineable)", got, ir.Inlineable)
	}
	if e.inlineRC != innerCl.reg.rc {
		t.Fatal("the answer kept is not the new code's")
	}
	if got := r.jitRegInlineabilityNow(loopingCl); got != ir.LoopTooLarge {
		t.Fatalf("looping, its own code again: %d, want %d", got, ir.LoopTooLarge)
	}
}

// The snapshot's walk takes every callee a build from it inlines: no
// build from a snapshot misses a callee, and each builds what the live
// feedback builds -- over the snapshot tests' function, this file's, and
// Octane's functions with QUICKJS_JIT_CORPUS set to its directory.
func TestJITSnapshotWalkMissesNothing(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var r *Runtime
	var cls []*closure
	if dir := os.Getenv("QUICKJS_JIT_CORPUS"); dir != "" {
		r, cls = jitOctaneCorpusForTest(t, dir)
	} else {
		r = jitRuntimeForTest(t, Config{JIT: true})
		r.jitState().unavailable = true
		for _, src := range []string{jitSnapAskedSrc, jitInlineabilitySrc} {
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range []string{"work", "make", "add", "Point", "root", "looping", "gives", "each"} {
			cls = append(cls, jitGlobalClosureForTest(r, name))
		}
	}
	r.jitState().unavailable = false
	functions, walked, full, taken, misses, differ := 0, 0, 0, 0, 0, 0
	for _, cl := range cls {
		c := r.regOf(cl)
		if c == nil {
			continue
		}
		if _, err := r.jitRegLower(cl, c.rc, jitLowerSSA); err != nil {
			continue
		}
		j := jitRegJobForTest(t, r, cl)
		w := j.snap.s.d.walk
		if w == nil || w.eager != jitWalkDerived {
			jit.PutWorkspace(j.w)
			continue
		}
		functions++
		snap := jitSnapBuildForTest(t, j, j.snap)
		walked += len(w.order)
		for _, n := range w.order {
			if n.level > 0 {
				full++
			}
			if n.decided {
				taken++
			}
		}
		if strings.HasPrefix(snap, "a miss") || w.missed {
			misses++
			if misses <= 20 {
				t.Errorf("%s: the build from the snapshot missed a callee: %s", cl.fn.Name, snap)
			}
		} else if live := jitSnapBuildForTest(t, j, r.jitRegFeedbackFor(cl, j.p)); live != snap {
			differ++
			if differ <= 5 {
				t.Errorf("%s: built from the snapshot otherwise than from the feedback", cl.fn.Name)
			}
		}
		jit.PutWorkspace(j.w)
	}
	if functions == 0 {
		t.Fatal("nothing compiled")
	}
	t.Logf("%d functions: %d callees gathered, %d of them in full, %d taken by their builds, %d compiles missed one, %d built otherwise",
		functions, walked, full, taken, misses, differ)
}

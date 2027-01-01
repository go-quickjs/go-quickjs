//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestJITViewBackTakesTheDescription holds jitViewBack to giving the run's
// context back the call of Go's description as Go left it in the level's
// view: taken (jit.ExpandGoCall, GoState cleared, GoLast the call's). A
// call the handlers made for a native callee's level (jitIn) is ended by Go
// in the level's view (jitInEnd's ExpandGoCall of the view), and the run's
// context -- every level of the run's, which the view's words go back to --
// had kept the call's description in GoState: the next call of Go there
// that writes none of its own (mir's callGo, a pool's refill or an
// iteration's result) took it for its own, and Go made an optimized
// code's call of a function from its inlined frames on another level, its
// call records read against that level's frame -- Web Tooling's terser
// with -jitbackground faulted reading a value's tag as a pointer
// (0xfff8000000000007), or ran on with a pool left empty.
func TestJITViewBackTakesTheDescription(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	s := r.jitState()
	for len(s.ssaCtxs) == 0 {
		if !r.jitGrowContexts() {
			t.Fatal("no contexts")
		}
	}
	st := onHeap(abi.GoCallState{Op: uint64(ssa.GoCall)})
	// The run's context, a slot's, which the view names by its index.
	run := s.ssaCtxs[0]
	view := &abi.Context{Host: unsafe.Pointer(r), ViewOf: jitLevelOf(run).Index() + 1}
	// The call's description, in the run's context and in the level's view
	// made of it, as jitIn leaves it while the handlers run the callee.
	run.GoState = uintptr(unsafe.Pointer(st))
	view.GoState = run.GoState
	// Go ends the call in the view, then gives its words back.
	jit.ExpandGoCall(view)
	jitViewBack(view)
	if run.GoState != 0 {
		t.Errorf("the run's context keeps the ended call's description in GoState (%#x)", run.GoState)
	}
	if run.GoLast != uintptr(unsafe.Pointer(st)) {
		t.Errorf("the run's context names %#x as the last call's description, want the call's %p", run.GoLast, st)
	}
	// The next call of Go in the run's context that writes no description
	// (mir's callGo): its own operation, not the ended call's.
	run.GoOp, run.GoKeep = uint64(ssa.GoRefill), 0
	jit.ExpandGoCall(run)
	if run.GoOp != uint64(ssa.GoRefill) || run.GoLast != 0 {
		t.Errorf("a call of Go with no description made as %#x (description %#x), want GoRefill (%#x) with none", run.GoOp, run.GoLast, uint64(ssa.GoRefill))
	}
	runtime.KeepAlive(st)
}

// TestJITGoLastCleared checks that GoLast is cleared when a Go call succeeds,
// when a throw is caught, and when a view ends, while remaining set on refusal
// so the exit path can read the call description.
func TestJITGoLastCleared(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	s := r.jitState()
	for len(s.ssaCtxs) == 0 {
		if !r.jitGrowContexts() {
			t.Fatal("no contexts")
		}
	}
	st := onHeap(abi.GoCallState{Op: uint64(ssa.GoCall), Fail: 12, Catch: 24})
	p := uintptr(unsafe.Pointer(st))

	ctx := s.ssaCtxs[0]
	ctx.GoLast = p
	jitStubDone(ctx, st, 100, true, false)
	if ctx.GoLast != 0 || ctx.GoStatus != 0 {
		t.Errorf("jitStubDone(ok): GoLast=%#x GoStatus=%d, want 0, 0", ctx.GoLast, ctx.GoStatus)
	}

	ctx.GoLast, ctx.GoStatus = p, abi.GoCaught
	if got := jitStubEnd(ctx, st, 100, false); got != 124 || ctx.GoLast != 0 || ctx.GoStatus != 0 {
		t.Errorf("jitStubEnd(caught): to=%d GoLast=%#x GoStatus=%d, want 124, 0, 0", got, ctx.GoLast, ctx.GoStatus)
	}

	ctx.GoLast, ctx.GoStatus = p, 1
	if got := jitStubEnd(ctx, st, 100, false); got != 112 || ctx.GoLast != p {
		t.Errorf("jitStubEnd(refused): to=%d GoLast=%#x, want 112, %#x", got, ctx.GoLast, p)
	}

	jitViewEnded(ctx)
	if ctx.GoLast != 0 {
		t.Errorf("jitViewEnded: GoLast=%#x, want 0", ctx.GoLast)
	}
	runtime.KeepAlive(st)
}

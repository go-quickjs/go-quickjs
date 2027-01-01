//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The same caller has room for the inlined frame at every call. Put
// an old reference there and walk the waiting caller at a call from
// the frame and one outside it, both with and without permission to
// clear dead slots.
func TestJITInlineFrameRoots(t *testing.T) {
	t.Parallel()
	r, run := jitTierRuntimeForTest(t, 8, frameCallSetup)
	r.SetJITBackground(false)
	for range 30 {
		run("outer(0)")
	}
	e := jitRegOfForTest(r, jitGlobalClosure(r, "outer"))
	if e == nil || e.code == nil || !e.code.Frame().InlineOnly || e.code.Frame().ValuesEnd == 0 {
		t.Fatal("outer needs slots for the inlined call")
	}
	s := r.jit
	if len(s.ssaCtxs) == 0 {
		s.ssaCtxs = append(s.ssaCtxs, new(abi.Context))
	}
	ctx := jitLevelOf(s.ssaCtxs[0])
	base := unsafe.Pointer(&r.stack[0])
	old := ctx.Stack()
	defer ctx.SetStack(old)
	ctx.SetStack(base)
	st := &abi.CallState{Safepoint: &abi.SafepointMap{}}
	defer s.jitWaitsTo(len(s.waits))
	s.waits = append(s.waits, jitWait{ctx: 0, e: e, st: st})
	prev := r.stack[0]
	defer func() { r.stack[0] = prev }()
	for _, clear := range []bool{false, true} {
		for _, n := range []uint16{0, 1} {
			st.InlineN = n
			r.stack[0] = Obj(r.Global())
			seen := 0
			r.walkActiveStack(1, base, clear, false, func(v heap.Value) {
				if v == Obj(r.Global()).HeapValue() {
					seen++
				}
			}, nil)
			want := Obj(r.Global())
			if clear && n == 0 {
				want = Undefined
			}
			if seen != int(n) || r.stack[0] != want {
				t.Fatalf("clear %v, inline depth %d: visited %d, slot %v; want %d, %v", clear, n, seen, r.stack[0], n, want)
			}
		}
	}
}

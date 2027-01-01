//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The same caller has room for the inlined frame at every call. Put
// an old reference there and walk the waiting caller at a call from
// the frame and one outside it, both with and without permission to
// clear dead slots. The slots hold something at a call from the frame
// alone, and only while Go makes that frame or once it has.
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
	walk := func(name string, clear bool, n uint16, live bool) {
		t.Helper()
		st.InlineN = n
		r.stack[0] = Obj(r.Global())
		seen := 0
		r.walkActiveStack(1, base, clear, false, func(v heap.Value) {
			if v == Obj(r.Global()).HeapValue() {
				seen++
			}
		}, nil)
		want, times := Obj(r.Global()), 0
		if live {
			times = 1
		} else if clear {
			want = Undefined
		}
		if seen != times || r.stack[0] != want {
			t.Fatalf("%s, clear %v, inline depth %d: visited %d, slot %v; want %d, %v", name, clear, n, seen, r.stack[0], times, want)
		}
	}
	mid := jitGlobalClosure(r, "mid")
	for _, clear := range []bool{false, true} {
		walk("no frame made", clear, 0, false)
		walk("no frame made", clear, 1, false)
		s.showing++
		walk("frames being made", clear, 0, false)
		walk("frames being made", clear, 1, true)
		s.showing--
		f := r.jitRegPushLevel(&jitRegLevel{cl: mid, c: mid.reg, wb: 0, inline: true}, 0)
		walk("the frame made", clear, 1, true)
		r.jitRegPopShown([]*frame{f}, 1)
		walk("the frame ended", clear, 1, false)
	}
}

// What says that Go writes the slots of inlined frames ends with it, also where
// a panic does: else the slots would hold what lies in them from then on.
func TestJITShowingEndsWithAPanic(t *testing.T) {
	t.Parallel()
	var showing int
	r, run := jitTierRuntimeWithForTest(t, 8, `
		let look = false
		function big(o, n) { let s = 0; for (let i = 0; i < n; i++) s = (s + i * o.v) | 0; if (look) probe(); return s }
		function mid(o, n) { return big(o, n) + o.v }
		function outer(n) { let t = 0; for (let i = 0; i < 4; i++) t = t + mid({ v: n + i }, 30 + i); return t }`, func(rt *Runtime) {
		rt.objSetOwnRaw(rt.global, rt.atoms.intern("probe"), Obj(rt.newNativeFunc("probe", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			if r.jitOn() {
				r.jitTest.levelFrame = func(*frame, bool) {
					if showing = r.jit.showing; showing != 0 {
						panic("as a frame is made")
					}
				}
				r.frameAt(0)
			}
			return Undefined, nil
		})), propDefault)
	})
	r.SetJITBackground(false)
	for range 30 {
		run("outer(0)")
	}
	func() {
		defer func() { recover() }()
		r.Run(compileForTest(t, `look = true; outer(1)`))
	}()
	if showing == 0 || r.jit.showing != 0 {
		t.Fatalf("showing is %d as an inlined frame is made, and %d after the panic there; want more than 0, and 0", showing, r.jit.showing)
	}
}

// Go makes the frame of an inlined callee while the native call made from it
// runs, for a read of the frames, and writes its registers into the caller's
// slots first. A collection comes as it makes each frame, and more follow once
// it has: the registers are what they were, and what the callee was given is
// alive in them. In the case "handlers" the handlers run a callee of native
// code's twice, one call below the other. Go makes the frames below the outer
// call after those below the inner, all before a collection can come: one in
// between would read the frames that are not made.
func TestJITShownFrameKeepsItsRegisters(t *testing.T) {
	t.Parallel()
	const setup = `
		let look = false
		function cold(o, d) { if (d) outer(o.v, d - 1); else probe(o) }
		function big(o, n, d) {
			let s = 0
			for (let i = 0; i < n; i++) { s = (s + i * o.v) | 0; if (s > 1000000) s -= 7 }
			if (look) { if (d < 0) probe(o); else cold(o, d) }
			return s
		}
		function mid(o, n, d) { return big(o, n, d) + o.v }
		function outer(n, d) { let t = 0; for (let i = 0; i < 4; i++) t = t + mid({ v: n + i }, 30 + i, d); return t }
		function looked(n, d) { look = true; try { return outer(n, d) } finally { look = false } }`
	for _, c := range []struct {
		name string
		// depth is looked's d; mids how many frames of mid each look finds.
		depth, looks, mids int
	}{{"native", -1, 10 * 4, 1}, {"handlers", 1, 10 * 4 * 4, 2}} {
		for _, major := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/major %v", c.name, major), func(t *testing.T) {
				t.Parallel()
				var made, looks, below int
				install := func(rt *Runtime) {
					rt.objSetOwnRaw(rt.global, rt.atoms.intern("probe"), Obj(rt.newNativeFunc("probe", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
						if !r.jitOn() {
							return Undefined, nil
						}
						collect := func() {
							if major {
								collectBelow(r, r.heap.CollectMajor)
							} else {
								collectBelow(r, r.heap.CollectMinor)
							}
						}
						highest := 0
						r.jitTest.levelFrame = func(*frame, bool) {
							made++
							if r.frameDepth < highest {
								below++
							}
							highest = max(highest, r.frameDepth)
							if c.depth < 0 {
								collect()
							}
						}
						defer func() { r.jitTest.levelFrame = nil }()
						mids := 0
						for i := r.frameDepth - 1; i >= 0; i-- {
							f := r.frameAt(i)
							if f.cl == nil || f.cl.fn.Name != "mid" {
								continue
							}
							wb := f.base - int(f.cl.reg.locals)
							regs := r.stack[wb : wb+int(f.cl.reg.numRegs)]
							if o := regs[2]; !o.IsObject() || mids == 0 && o != args[0] {
								t.Errorf("mid's register 2 is %v as its frame is made, want its argument, %v in the innermost", o, args[0])
							}
							was := slices.Clone(regs)
							for range 3 {
								collect()
							}
							if !slices.Equal(was, regs) {
								t.Errorf("mid's registers are %v after three collections, were %v", regs, was)
							}
							mids++
						}
						if mids != c.mids {
							t.Errorf("%d frames of mid, want %d", mids, c.mids)
						}
						looks++
						return Undefined, nil
					})), propDefault)
				}
				r, run := jitTierRuntimeWithForTest(t, 8, setup, install)
				r.SetJITBackground(false)
				jitGlobalClosure(r, "cold").closureCode.jitRegRefused = true
				for range 30 {
					run("outer(0, -1)")
				}
				for i := range 10 {
					run(fmt.Sprintf("looked(%d, %d)", i, c.depth))
				}
				e := jitRegOfForTest(r, jitGlobalClosure(r, "outer"))
				if e == nil || e.code == nil || e.code.Frame().ValuesEnd == 0 {
					t.Fatal("outer's code has no slots for mid")
				}
				if looks != c.looks || made == 0 {
					t.Errorf("looked %d times, %d frames made at a read; want %d, and some", looks, made, c.looks)
				}
				if c.depth > 0 && r.runNative && below == 0 {
					t.Error("no frame was made below one that Go had made")
				}
			})
		}
	}
}

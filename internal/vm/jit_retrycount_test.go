//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// retryCountSrc has g called natively by drive's loop, and by interp's,
// which the test keeps in the interpreter.
const retryCountSrc = `
function g(x) { var s = 0; for (var k = 0; k < 40; k++) s = (s + k * x) | 0; return s }
function drive(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + g(i)) | 0; return s }
function interp(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + g(i)) | 0; return s }
`

// TestJITNotNativeRetryCountsOnce checks that code native callers no
// longer call (notNative) is called natively again after exactly
// jitNativeRetry calls of it, each counted once: a native caller's call
// through Go that Go enters is counted at the entry and not again at the
// call's learning (jitRegKnownCallee), and the interpreter's call at its
// entry. Counted twice, a native caller's calls had retried it after half
// as many.
func TestJITNotNativeRetryCountsOnce(t *testing.T) {
	t.Parallel()
	for _, from := range []string{"native caller", "interpreter"} {
		t.Run(from, func(t *testing.T) {
			// g called, not inlined, by drive's code.
			regNoInline(t)
			rts := regNativeRuntimes(t, retryCountSrc)
			r := rts[0]
			drive, _ := r.GetProp(Obj(r.Global()), r.Intern("drive"))
			gFn, _ := r.GetProp(Obj(r.Global()), r.Intern("g"))
			for range 20 {
				r.Call(drive, Undefined, []Value{Float(500)})
			}
			cl := gFn.Object().fn().closure
			e := cl.closureCode.jitReg
			if e == nil || e.code == nil || fwdClosure(r, "drive").closureCode.jitReg == nil {
				t.Fatalf("g compiled %v, drive compiled %v", e != nil && e.code != nil, fwdClosure(r, "drive").closureCode.jitReg != nil)
			}
			// As jitRegCalleeProfit leaves it: not called natively, its
			// link cleared, the retry's count begun.
			e.life.notNative, e.life.nativeRetry, e.life.nativeBackoff = true, 0, 1
			r.jitBridgeWordsForTest()
			if l := r.jit.regLinkFor(e); l != nil {
				l.clearCode()
			}
			// interp never compiled: its calls of g are the interpreter's,
			// each an entry of g's code by Go (jitRegEnter).
			fwdClosure(r, "interp").closureCode.jitRegRefused = true
			interp, _ := r.GetProp(Obj(r.Global()), r.Intern("interp"))
			calls := func(n int) {
				fn := drive
				if from == "interpreter" {
					fn = interp
				}
				r.Call(fn, Undefined, []Value{Float(float64(n))})
			}
			calls(jitNativeRetry - 1)
			if !e.life.notNative || e.life.nativeRetry != jitNativeRetry-1 {
				t.Fatalf("after %d calls: notNative %v, counted %d", jitNativeRetry-1, e.life.notNative, e.life.nativeRetry)
			}
			calls(1)
			if e.life.notNative {
				t.Errorf("still not called natively after %d calls (counted %d)", jitNativeRetry, e.life.nativeRetry)
			}
		})
	}
}

// TestJITNotNativeRetryCountsDeclined checks that the calls the interpreter
// makes of code judged slow (slowCalls), which the handlers make in place,
// count toward native callers calling the code again (notNative) where the
// retry of the slow verdict looks: after jitNativeRetry of them since
// native callers were kept from it (nativeFrom), and not before.
func TestJITNotNativeRetryCountsDeclined(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// late is how many of the slow verdict's calls came before native
		// callers were kept from the code.
		late int
	}{{"together", 0}, {"kept later", 10}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			regNoInline(t)
			r := regNativeRuntimes(t, retryCountSrc)[0]
			// Its exits and polls at paces of its own would make calls Go's.
			r.jitStress = jitStressConfig{}
			interp, _ := r.GetProp(Obj(r.Global()), r.Intern("interp"))
			calls := func(n int) { r.Call(interp, Undefined, []Value{Float(float64(n))}) }
			for range 20 {
				calls(500)
			}
			fwdClosure(r, "interp").closureCode.jitReg = nil
			fwdClosure(r, "interp").closureCode.jitRegRefused = true
			e := fwdClosure(r, "g").closureCode.jitReg
			if e == nil || e.code == nil || e.life == nil {
				t.Fatal("g not compiled")
			}
			l := e.life
			link := r.jit.regLinkOf(fwdClosure(r, "g"), fwdClosure(r, "g").reg)
			l.entrySlow, l.reopt = true, false
			l.slowSince, l.slowBackoff = l.slowCalls, 0
			r.jitBridgeWordsForTest()
			calls(c.late)
			l.notNative, l.nativeRetry, l.nativeBackoff, l.nativeFrom = true, 0, 1, l.slowCalls
			link.clearCode()
			r.jitBridgeWordsForTest()
			calls(jitNativeRetry - c.late - 1)
			if !l.entrySlow || !l.notNative {
				t.Fatalf("after %d calls: slow %v, notNative %v, want both still", jitNativeRetry-1, l.entrySlow, l.notNative)
			}
			calls(1)
			if l.entrySlow {
				t.Fatalf("slow still after %d calls", jitNativeRetry)
			}
			if want := c.late != 0; l.notNative != want || (link.entry == 0) != want {
				t.Errorf("%d calls declined since native callers were kept from it: notNative %v, link %#x", jitNativeRetry-c.late, l.notNative, link.entry)
			}
		})
	}
}

// TestJITTailCallerRetriedWithCallee has fwd's code, which only calls leaf
// in tail position, leave there for want of leaf's link at each entry, and
// both judged slow. The calls the interpreter makes of the two from then on
// bring the link back, and fwd's code calls leaf's natively. Counted by the
// calls Go enters alone, 64 or so a retry of leaf's, the link was still
// cleared after them, and each retry of fwd's code left at each entry until
// it was judged slow again.
func TestJITTailCallerRetriedWithCallee(t *testing.T) {
	t.Parallel()
	regNoInline(t)
	r := regNativeRuntimes(t, `
function leaf(x) { for (var i = 0, s = 0; i < 2; i++) s += x; return s }
function fwd(x) { "use strict"; return leaf(x) }
function interp(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + fwd(i)) | 0; return s }
`)[0]
	r.jitStress = jitStressConfig{}
	interp, _ := r.GetProp(Obj(r.Global()), r.Intern("interp"))
	fwdClosure(r, "interp").closureCode.jitRegRefused = true
	calls := func(n int) { r.Call(interp, Undefined, []Value{Float(float64(n))}) }
	for range 20 {
		calls(500)
	}
	fwd, leaf := fwdClosure(r, "fwd").closureCode.jitReg, fwdClosure(r, "leaf").closureCode.jitReg
	if fwd == nil || fwd.code == nil || leaf == nil || leaf.code == nil {
		t.Fatal("not compiled")
	}
	for _, l := range []*jitEntry{fwd.life, leaf.life} {
		l.entrySlow, l.reopt = true, false
		l.slowSince, l.slowBackoff = l.slowCalls, 0
	}
	l := leaf.life
	l.notNative, l.nativeRetry, l.nativeBackoff, l.nativeFrom = true, 0, 1, l.slowCalls
	link := r.jit.regLinkOf(fwdClosure(r, "leaf"), fwdClosure(r, "leaf").reg)
	link.clearCode()
	r.jitBridgeWordsForTest()
	calls(4 * jitNativeRetry)
	if l.notNative || link.entry == 0 {
		t.Errorf("leaf not called natively after %d calls declined: notNative %v, %d counted of Go's", 4*jitNativeRetry, l.notNative, l.nativeRetry)
	}
}

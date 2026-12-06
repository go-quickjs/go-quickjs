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

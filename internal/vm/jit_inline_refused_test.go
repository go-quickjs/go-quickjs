//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITInlinedLeavingRefusedInvalidates has a function of host
// operations alone, compiled because a call it makes is native, asked to be
// compiled again at once for a callee inlined in it that leaves native code
// at every call (jitRegInlineDue), when that call is no longer native: the
// compile is refused, and the code is invalidated, once, its tier event an
// "inlined-refused" deoptimization, rather than kept leaving at every call
// for the rest of its life -- Typescript's walkBoundDeclChildren, AstWalker's
// walk inlined, left native code 4,095 times so. The function warms again
// -- at a warm-up of 1, two calls -- and is compiled anew, and that code is
// not invalidated again over 200 calls more.
func TestJITInlinedLeavingRefusedInvalidates(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var compiles, invalidations int
	var why []string
	jitTestSwitch(t, func(c *jitTestConfig) {
		c.tierHook = func(e JITTierEvent) {
			if e.Func.Name != "host" {
				return
			}
			if e.Deopt {
				invalidations++
				why = append(why, e.Reason)
			} else {
				compiles++
			}
		}
	})
	rts := regNativeRuntimes(t, `
		function k(x) { var s = 0; for (var i = 0; i < x; i++) s += i; return s }
		var o = { k: k };
		function host(o) { return o.k(3) }`)
	r := rts[0]
	r.SetJITWarmUp(1, 1)
	call := func(name string, n int) {
		t.Helper()
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
		arg := Value(Float(5))
		if name == "host" {
			arg, _ = r.GetProp(Obj(r.Global()), r.Intern("o"))
		}
		for range n {
			if _, err := r.Call(fn, Undefined, []Value{arg}); err != nil {
				t.Fatal(err)
			}
		}
	}
	call("k", 4)
	call("host", 8)
	e := jitRegEntryNamedForTest(r, "host")
	if e == nil || e.code == nil || e.callee || e.invalid {
		t.Fatalf("host not compiled for Go's calls: %+v", e)
	}
	if compiles != 1 || invalidations != 0 {
		t.Fatalf("before: %d compiles, %d invalidations of host, want 1 and 0", compiles, invalidations)
	}
	// k's code no longer called natively: host, host operations alone,
	// refused when compiled again.
	kl := r.jit.regLearned[r.jitRegKeyOf(jitGlobalClosure(r, "k"))]
	kl.notNative = true
	r.jitBridgeWordsForTest()
	cl := jitGlobalClosure(r, "host")
	r.jitRegReopt(cl, e)
	r.jitRegInlineDue(e)
	if !r.jitRegLearnedDue(cl, e) {
		t.Fatal("not due at once")
	}
	if ne := r.jitRegReoptimize(cl, cl.reg, e, -1); ne != nil {
		t.Fatalf("compiled again: %+v", ne)
	}
	if !e.invalid || e.life.deopts != 1 || invalidations != 1 || len(why) != 1 || why[0] != "inlined-refused" {
		t.Fatalf("refused: invalid %v, %d deoptimizations, %d invalidations %q, want true, 1, 1 [inlined-refused]", e.invalid, e.life.deopts, invalidations, why)
	}
	kl.notNative = false
	r.jitBridgeWordsForTest()
	n := 0
	for ; n < 100 && compiles == 1; n++ {
		call("host", 1)
	}
	ne := jitRegEntryNamedForTest(r, "host")
	if n != 2 || ne == nil || ne == e || ne.code == nil || ne.invalid || compiles != 2 {
		t.Fatalf("after %d calls (want 2): %d compiles of host (want 2), its code %+v", n, compiles, ne)
	}
	call("host", 200)
	if invalidations != 1 || compiles != 2 {
		t.Errorf("after 200 calls more: %d compiles, %d invalidations of host, want 2 and 1", compiles, invalidations)
	}
}

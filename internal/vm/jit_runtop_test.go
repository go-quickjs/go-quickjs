//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestJITRunTopRefusesOtherRegCode: a call of Go a native callee makes
// is made on the callee's frame from its records only where the closure
// its header names runs the register code the level's code was compiled
// from (jitRegRunTopAt: the closure's regCode's rc, the entry's rc, each
// held strongly). With the closure's register code made anew -- another
// RegCode of the same function -- the level is refused, and its calls of
// Go go the view's way: none made from the records past the change, every
// answer the interpreter's.
func TestJITRunTopRefusesOtherRegCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `const o = { _v: 2, get v() { return this._v } }
function k(o) { return o.v + 1 }
function f(n) { let s = 0; for (let i = 0; i < n; i++) s += k(o); return s }`
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			nativeForTest(t, native)
			// k a native call of f's code, not inlined into it.
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.noInline = func(*bytecode.Function) bool { return true } })
			r := jitRuntimeForTest(t, Config{JIT: true})
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
			call := func(n int) {
				t.Helper()
				v, err := r.Call(fn, Undefined, []Value{Float(float64(n))})
				if got := regNativeShow(r, v, err); got != fmt.Sprint(3*n) {
					t.Fatalf("f(%d) = %s, want %d", n, got, 3*n)
				}
			}
			for range 20 {
				call(100)
			}
			before := r.jit.viewlessCalls
			call(100)
			if r.jit.viewlessCalls == before {
				t.Fatalf("no call of Go made from k's records before the change")
			}
			kv, _ := r.GetProp(Obj(r.Global()), r.Intern("k"))
			cl := kv.Object().fn().closure
			if cl == nil || cl.reg == nil || cl.reg.rc == nil {
				t.Fatalf("k has no register code")
			}
			// k's register code made anew: the same instructions, another
			// RegCode.
			rc := *cl.reg.rc
			cl.reg.rc = &rc
			before = r.jit.viewlessCalls
			for range 5 {
				call(100)
			}
			if n := r.jit.viewlessCalls - before; n != 0 {
				t.Errorf("%d calls of Go made from k's records with its register code made anew", n)
			}
		})
	}
}

// TestJITGoCallFromRunTakesItsKindsAlone: the calls of Go made on a
// native callee's frame from its records (jitRegGoCallFromRun) are those
// of a function, a method, a property's read or write and an instanceof;
// an instruction run whole (abi.GoCallWhole), which may run nothing and
// is made frameless where it does (jitRegPlainWhole, by jitGoCall), is
// never its, so that it asks nothing of the level for one.
func TestJITGoCallFromRunTakesItsKindsAlone(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true})
	for kind := range uint64(16) {
		switch kind {
		case 0, abi.GoCallMethod, abi.GoCallGet, abi.GoCallSet, abi.GoCallInstanceOf:
			// Taken where its level is a native callee's.
			continue
		}
		// Refused by its kind alone: the context names no level at all.
		ctx := &abi.Context{GoOp: kind<<abi.GoOpKindShift | uint64(ssa.GoCall)}
		if ok, handled := r.jitRegGoCallFromRun(ctx); ok || handled {
			t.Errorf("kind %d: made from the records (%v, %v)", kind, ok, handled)
		}
	}
}

// TestJITHostCallDirect: a call of Go of a function, a method or a
// property's read or write that native code makes through jitHostCall is
// made at once (jitHostCallDirect) where no level of the handlers' bridge
// is under way and no view is to be made, and the long way where the
// test's work at each call of Go (goCallWork) asks for it; every answer
// the interpreter's either way.
func TestJITHostCallDirect(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `const o = { _v: 2, get v() { return this._v } }
function k(o) { return o.v + 1 }
function f(n) { let s = 0; for (let i = 0; i < n; i++) s += k(o); return s }`
	for _, work := range []bool{false, true} {
		t.Run(fmt.Sprintf("work=%v", work), func(t *testing.T) {
			t.Parallel()
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.noInline = func(*bytecode.Function) bool { return true }
				// Calls of Go as production makes them, in the view checks'
				// lane too, which makes a view at every call.
				jc.noForcedViews, jc.topCheck = true, nil
				if work {
					jc.goCallWork = func() {}
				}
			})
			r := jitRuntimeForTest(t, Config{JIT: true})
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
			for range 30 {
				v, err := r.Call(fn, Undefined, []Value{Float(100)})
				if got := regNativeShow(r, v, err); got != "300" {
					t.Fatalf("f(100) = %s, want 300", got)
				}
			}
			if n := r.jit.hostDirect; work != (n == 0) {
				t.Errorf("goCallWork %v: %d calls of Go made at once", work, n)
			}
		})
	}
}

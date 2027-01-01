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
	// A bound getter, which native code has no call of (accessorOf finds
	// no closure to call): every read of o.v is a call of Go from k's
	// level. An own getter of o's is called natively from k's first
	// compile. A change that calls bound accessors natively revisits this.
	const src = `const o = { _v: 2 }
Object.defineProperty(o, "v", { get: function () { return this._v }.bind(o) })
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
				countFatalf(t, "no call of Go made from k's records before the change")
			}
			kv, _ := r.GetProp(Obj(r.Global()), r.Intern("k"))
			cl := r.objFn(kv.Object()).closure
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

// TestJITGoCallFromRunTakesItsKindsAlone: jitRegGoCallFromRun refuses
// GoCallForward (whose fallback reads ctx.Argc) and unknown kinds by kind
// alone, without inspecting the context's level.
func TestJITGoCallFromRunTakesItsKindsAlone(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true})
	for _, kind := range []uint64{abi.GoCallForward, abi.GoCallIter + 1, 255} {
		// Refused by its kind alone: the context names no level at all.
		ctx := &abi.Context{GoOp: kind<<abi.GoOpKindShift | uint64(ssa.GoCall)}
		if ok, handled := r.jitRegGoCallFromRun(ctx); ok || handled {
			t.Errorf("kind %d: made from the records (%v, %v)", kind, ok, handled)
		}
	}
}

// TestJITGoCallWholeFromRunNoViews: whole add on an object with valueOf()
// and object rest from a native callee are handled by jitRegGoCallFromRun
// without making views of any level.
func TestJITGoCallWholeFromRunNoViews(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `function add(a, b) { return a + b }
function rest(ref) { const { a, ...r } = ref; return r.b + r.c }
function driveAdd(n) {
	const o = { valueOf() { return 3 } }
	let s = 0
	for (let i = 0; i < 64; i++) s = add(s, i)
	for (let i = 0; i < n; i++) s = add(o, i & 7)
	return s
}
function driveRest(n) {
	const ref = { a: 1, b: 2, c: 3 }
	let s = 0
	for (let i = 0; i < n; i++) s += rest(ref)
	return s
}`
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			nativeForTest(t, native)
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.noInline = func(*bytecode.Function) bool { return true }
				jc.noForcedViews, jc.topCheck, jc.walkCheck = true, nil, nil
			})
			rts := regNativeRuntimes(t, src)
			rts[0].SetJITWarmUp(1, 1)
			var views int
			rts[0].jitTest.viewTopSet = func(_ jitViewSite, idx, top int) {
				if top > idx {
					views++
				}
			}
			for _, fn := range []string{"driveAdd", "driveRest"} {
				for round := range 20 {
					if round == 15 {
						views = 0
					}
					var got [2]string
					for i, r := range rts {
						f, _ := r.GetProp(Obj(r.Global()), r.Intern(fn))
						v, err := r.Call(f, Undefined, []Value{Float(80)})
						got[i] = regNativeShow(r, v, err)
					}
					if got[0] != got[1] {
						t.Fatalf("%s round %d: %q with JIT, %q without", fn, round, got[0], got[1])
					}
				}
				if views != 0 {
					t.Errorf("%s made %d views in steady state; want 0", fn, views)
				}
			}
		})
	}
}

// TestJITGoCallKindsFromRunNoViews: the kinds of call of Go a native
// callee makes on its level from its frame records (jitRegGoCallFromRun)
// -- a construction Go makes, a super() whose parent is a built-in, an
// iteration's start and steps, a for-in's, a typeof of an object, a
// comparison that calls valueOf, a rest of an iterator, and a throw a
// call of Go makes that the callee's handler catches -- give the
// interpreter's answers, and, once warm, make no view of any level.
func TestJITGoCallKindsFromRunNoViews(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `function mk(i) { const m = new Map(); m.set(i, i + 1); return m.size + m.get(i) }
class Sub extends Array { constructor(n) { super(n); this.k = n } }
function sup(i) { return new Sub(i & 3).length + 1 }
function iter(m) { let s = 0; for (const [k, v] of m) s += k * v; return s }
function forin(o) { let s = ""; for (const k in o) s += k; return s.length }
function tof(f) { return typeof f === "function" ? 1 : 2 }
function cmp(o, i) { return o < i ? 1 : 0 }
function rest(m) { const [a, ...r] = m.keys(); return a + r.length }
function thr(o) { try { return o.bad } catch (e) { return e.message.length } }
const m = new Map([[1, 2], [3, 4], [5, 6]])
const fo = { a: 1, b: 2, c: 3 }
const vo = { valueOf() { return 4 } }
const bo = { get bad() { throw new Error("no") } }
function drive(n) {
	let s = 0
	for (let i = 0; i < n; i++) {
		s += mk(i) + sup(i) + iter(m) + forin(fo) + tof(drive) + tof(fo) + cmp(vo, i & 7) + rest(m) + thr(bo)
	}
	return s
}`
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			nativeForTest(t, native)
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.noInline = func(*bytecode.Function) bool { return true }
				jc.noForcedViews, jc.topCheck, jc.walkCheck = true, nil, nil
			})
			rts := regNativeRuntimes(t, src)
			rts[0].SetJITWarmUp(1, 1)
			var views int
			rts[0].jitTest.viewTopSet = func(_ jitViewSite, idx, top int) {
				if top > idx {
					views++
				}
			}
			for round := range 20 {
				if round == 15 {
					views = 0
				}
				var got [2]string
				for i, r := range rts {
					f, _ := r.GetProp(Obj(r.Global()), r.Intern("drive"))
					v, err := r.Call(f, Undefined, []Value{Float(40)})
					got[i] = regNativeShow(r, v, err)
				}
				if got[0] != got[1] {
					t.Fatalf("round %d: %q with JIT, %q without", round, got[0], got[1])
				}
			}
			if views != 0 {
				t.Errorf("made %d views in steady state; want 0", views)
			}
			st := rts[0].RegNativeStats()
			if st.NestedGoCalls == 0 {
				t.Errorf("no call of Go from a native callee (entries %d, calls of Go %d)", st.Entries, st.GoCalls)
			}
		})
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

// TestJITForwardPlainNoViews: Array.apply(null, arguments) from a native
// callee (abi.GoCallForward, jitForwardPlain) reads the callee's arguments
// from its frame's argument area without making views of any level, and
// falls back cleanly for a single numeric argument or more arguments than
// the area holds.
func TestJITForwardPlainNoViews(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `function fwd() { return Array.apply(null, arguments) }
function drive3(n) {
	let s = 0
	for (let i = 0; i < n; i++) {
		const a = fwd(i, 1, 2)
		s += a[0] + a[1] + a[2] + a.length
	}
	return s
}
function drive0(n) {
	let s = 0
	for (let i = 0; i < n; i++) s += fwd().length
	return s
}
function drive1n(n) {
	let s = 0
	for (let i = 0; i < n; i++) s += fwd(3).length
	return s
}
function drive1s(n) {
	let s = 0
	for (let i = 0; i < n; i++) {
		const a = fwd("x")
		s += a.length + a[0].length
	}
	return s
}
function driveMany(n) {
	let s = 0
	for (let i = 0; i < n; i++) {
		const a = fwd(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18)
		s += a.length + a[17]
	}
	return s
}`
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			nativeForTest(t, native)
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.noForcedViews, jc.topCheck, jc.walkCheck = true, nil, nil
			})
			rts := regNativeRuntimes(t, src)
			rts[0].SetJITWarmUp(1, 1)
			var views int
			rts[0].jitTest.viewTopSet = func(_ jitViewSite, idx, top int) {
				if top > idx {
					views++
				}
			}
			for _, tc := range []struct {
				fn    string
				check bool
			}{
				{"drive3", true},
				{"drive0", true},
				{"drive1s", true},
				{"drive1n", false},
				{"driveMany", false},
			} {
				for round := range 20 {
					if round == 15 {
						views = 0
					}
					var got [2]string
					for i, r := range rts {
						f, _ := r.GetProp(Obj(r.Global()), r.Intern(tc.fn))
						v, err := r.Call(f, Undefined, []Value{Float(40)})
						got[i] = regNativeShow(r, v, err)
					}
					if got[0] != got[1] {
						t.Fatalf("%s round %d: %q with JIT, %q without", tc.fn, round, got[0], got[1])
					}
				}
				if tc.check && views != 0 {
					t.Errorf("%s made %d views in steady state; want 0", tc.fn, views)
				}
			}
		})
	}
}

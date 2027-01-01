//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestJITCallsOfGoFromCalleesAllocateNothing makes calls of Go from a
// native callee, with no view of its level (jitRegGoCallFromRun) -- a
// getter's call through its site's cache, run by the interpreter -- and
// requires that they allocate nothing: a run of 300 of them allocates
// what a run of 100 does. The call's state (jitNestedCall) had gone to the
// heap at each one, for the tests' check of the level it holds took the
// level's pointer through a function value (levelReadCheck): a quarter of
// a million objects in a render of the server-side React benchmark, its
// collections with them. The collector idle and native code seeing it
// mark.
func TestJITCallsOfGoFromCalleesAllocateNothing(t *testing.T) {
	// Serial: counts allocations, the process's (holdCollector).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	holdCollector(t)
	// A bound getter, which native code has no call of (accessorOf finds
	// no closure to call): every read of o.v is a call of Go from k's
	// level. An own getter of o's is called natively from k's first
	// compile. A change that calls bound accessors natively revisits this.
	const src = `const o = { _v: 2 }
Object.defineProperty(o, "v", { get: function () { return this._v }.bind(o) })
function k(o) { return o.v + 1 }
function f(n) { let s = 0; for (let i = 0; i < n; i++) s += k(o); return s }`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			// Serial: counts allocations, the process's.
			if marking {
				jitMarkingForTest(t)
			}
			// k a native call of f's code, not inlined into it.
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.noInline = func(*bytecode.Function) bool { return true } })
			r := jitRuntimeForTest(t, Config{JIT: true})
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
			call := func(n int, want string) {
				v, err := r.Call(fn, Undefined, []Value{Float(float64(n))})
				if got := regNativeShow(r, v, err); got != want {
					t.Fatalf("f(%d) = %s, want %s", n, got, want)
				}
			}
			// Written before the counts: fmt takes its printers from a
			// sync.Pool, which drops one in four under the race detector,
			// and the next is two allocations.
			want100, want300 := fmt.Sprint(3*100), fmt.Sprint(3*300)
			for range 20 {
				call(100, want100)
			}
			// Under checkptr the getter's run allocates in every Value method its
			// instrumentation moves to the heap: no count of the call's own.
			skipUnlessAllocsOrdinary(t)
			before := r.jit.viewlessCalls
			small := allocsPerRun(t, r, 20, 64, func() { call(100, want100) })
			large := allocsPerRun(t, r, 20, 64, func() { call(300, want300) })
			if n := r.jit.viewlessCalls - before; n < 21*(100+300) {
				countFatalf(t, "%d calls of Go from the callee's level with no view, want %d", n, 21*(100+300))
			}
			if large != small {
				countErrorf(t, "a run of 100 calls of Go from a native callee allocates %.1f, of 300 %.1f: want the same", small, large)
			}
		})
	}
}

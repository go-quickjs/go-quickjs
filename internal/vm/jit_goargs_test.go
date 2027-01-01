//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestJITGoArgsPastTheirCall holds the operands of a call of Go that is over
// to stay in the context's GoArgs, where no collection takes them for values
// (jitGoArgsHeld) and each clears them before it frees what they name
// (scrubJITContext), and a checked heap to have none of them already as the
// call ends (jitClearGoArgs). A built-in called in place, on the callee's
// window, looks: at the operand of the read before it, a call of Go that has
// ended, and, at a site that Go has just called another function of -- whose
// operands it read back to GoArgs, in the word the site's call has but for its
// window (jitGoWindowArgs) -- at that call's.
func TestJITGoArgsPastTheirCall(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name  string
		check *heap.Checks
	}{{"plain", &heap.Checks{}}, {"checked", &heap.Checks{Poison: true}}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{heapChecks: c.check}})
			jitDefaultsForTest(r)
			// visited is whether a visit of c comes to what no heap has.
			visited := func(c *abi.Context) (bad bool) {
				traceJITContext(r, r.heap.Probe(func(ref heap.Ref) { bad = bad || r.heap.CheckRef(ref) != nil }), c)
				return bad
			}
			armed, major, looks, stand := false, false, 0, 0
			look := r.NewFunction("look", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
				if !armed {
					return args[0], nil
				}
				c := r.jit.ssaCtxs[0]
				st := jitGoCallState(c)
				if st == nil || ssa.GoOp(st.Op&0xff) != ssa.GoCall || c.GoOp&abi.GoOpWindow == 0 {
					return args[0], nil // not in place
				}
				looks++
				if n := jitGoArgsHeld(r, c); n != 0 {
					t.Errorf("a collection takes %d of GoArgs for the operands of a call that has them in its window", n)
				}
				if spent := c.GoArgs[0].Num == r.jit.spentArg; !spent {
					stand++
				}
				if visited(c) {
					t.Error("a visit takes a word of GoArgs for a value")
				}
				if major {
					collectBelow(r, r.heap.CollectMajor)
				} else {
					collectBelow(r, r.heap.CollectMinor)
				}
				for i := range c.GoArgs {
					if got := c.GoArgs[i].Num; got != r.jit.spentArg {
						t.Errorf("GoArgs[%d] has %#x after a collection, want %#x", i, got, r.jit.spentArg)
					}
				}
				return args[0], nil
			})
			if err := r.SetProp(Obj(r.Global()), r.Intern("look"), look); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Run(compileForTest(t, `
				class Named { constructor(a, b) {} }
				class none extends Named {}
				delete none.length;
				function other(o) { return {v: o.v + 1} }
				var bound = other.bind(null);
				function top(n, some) {
					let s = 0;
					for (let i = 0; i < n; i++) {
						let f = look;
						if (some && (i & 3) === 1) f = bound;
						if (!some || (i & 3) === 0) s += none.length;
						s += f({v: i & 1}).v;
					}
					return s
				}`)); err != nil {
				t.Fatal(err)
			}
			run := func(src string, want float64) {
				t.Helper()
				if v, err := r.Run(compileForTest(t, src)); err != nil || v.Number() != want {
					t.Fatalf("%s is %v (%v), want %v", src, v.Number(), err, want)
				}
			}
			for range 100 {
				run("top(40, false)", 100)
			}
			jitNativeForTest(t, r, "top")
			for _, major = range []bool{false, true} {
				for _, some := range []struct {
					src  string
					want float64
				}{{"top(40, false)", 100}, {"top(40, true)", 50}} {
					looks, stand, armed = 0, 0, true
					run(some.src, some.want)
					armed = false
					if looks < 20 {
						t.Errorf("%s: %d looks in place, want 20 at least", some.src, looks)
					}
					if t.Logf("%s: %d looks, operands of the call before at %d", some.src, looks, stand); (stand != 0) == r.heap.Poisons() {
						t.Errorf("%s: a call that is over left its operands at %d of %d looks", some.src, stand, looks)
					}
				}
			}
		})
	}
}

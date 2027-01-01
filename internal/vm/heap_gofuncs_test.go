package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestGoFunctionsKeepTheirCaptures: what functions of Go's were made with, 0 to 5 values
// each, lies in them and is alive as long as they are, whatever collects: the values are
// young ones that nothing else refers to, in functions called from one place among
// closures of a script's, which has captures of its own at the same place, and dropped
// for new ones as the script goes.
func TestGoFunctionsKeepTheirCaptures(t *testing.T) {
	t.Parallel()
	modes := map[string]Config{"table": Config{}.withNative(false), "native": Config{}.withNative(true)}
	if jitBuilt {
		modes["jit"] = Config{JIT: true}.withNative(true)
	}
	for name, cfg := range modes {
		for _, steps := range []*heap.StepMode{{}, {On: true, Small: true, Every: 1, Objects: 1000, Hold: 2}} {
			t.Run(fmt.Sprintf("%s, in steps %v", name, steps.On), func(t *testing.T) {
				t.Parallel()
				test := testConfig{heapChecks: &heap.Checks{Stress: heap.StressMinor, Every: 200, Poison: true, VerifyMinor: true, VerifyHeap: true, Remembered: 1}, heapSteps: steps}
				cfg := cfg
				cfg.test = &test
				r := newTestRuntime(t, cfg)
				r.defMethod(r.global, "make", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
					n := int(arg(args, 0).Number())
					captures := make([]Value, n)
					sc := rt.heap.OpenHandleScope()
					defer rt.heap.CloseHandleScope(sc)
					for i := range captures {
						o := rt.newObj(rt.proto.object, ClassObject)
						rt.heap.PinRef(heap.Ref(o))
						rt.objSetOwnRaw(o, atomValue, Int(i+n), propDefault)
						captures[i] = Obj(o)
					}
					return Obj(rt.newNativeFuncWith("made", n, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
						sum := 0
						for i := range rt.objFn(rt.currentCallee()).length {
							v, err := rt.getProp(rt.capture(int(i)).Object(), atomValue, Undefined)
							if err != nil {
								return Undefined, err
							}
							sum += int(v.Number())
						}
						return Int(sum), nil
					}, captures...)), nil
				})
				v, err := r.Run(compileForTest(t, `
					var fs = [], junk;
					const closure = (n) => { const a = { value: n }, b = { value: 2 * n }; return () => a.value + b.value };
					const fresh = i => i % 7 == 6 ? closure(i % 5) : make(i % 7);
					for (let i = 0; i < 70; i++) fs.push(fresh(i));
					function call(f) { return f() }
					let wrong = 0;
					for (let i = 0; i < 6000; i++) {
						const at = i * 31 % 70, k = at % 7, n = at % 5;
						const got = call(fs[at]), want = k == 6 ? 3 * n : k * k + k * (k - 1) / 2;
						if (got !== want) wrong++;
						junk = { i, other: [i] };
						if (i % 3 == 0) fs[at] = fresh(at);
					}
					wrong`))
				if err != nil || v != Int(0) {
					t.Errorf("%v wrong answers, %v", v.Number(), err)
				}
				if st, marks := r.HeapStats(), r.heap.Steps().Finished; st.MinorGCs < 10 || steps.On && marks < 3 {
					t.Errorf("%d minor collections and %d marks in steps, want some", st.MinorGCs, marks)
				}
			})
		}
	}
}

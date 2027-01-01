//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// TestJITArgPlacesPastTheirCount holds the places for a level's arguments past
// their count (jitCtxArgsHeld) to be taken for none by a collection, and a
// checked heap to say so where they are: after a collection each has
// jitSpentArg, no visit of a context comes to one, and with the count one too
// many -- written without its argument -- the visit does, which a collection
// panics at (heap.CheckRef). Of the places of a native call's callee, whose
// caller writes them, and of a run's own level, whose Go does.
func TestJITArgPlacesPastTheirCount(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{Poison: true}}})
	jitDefaultsForTest(r)
	// visited is whether a visit of c comes to what no heap has.
	visited := func(c *abi.Context) (bad bool) {
		traceJITContext(r, r.heap.Probe(func(ref heap.Ref) { bad = bad || r.heap.CheckRef(ref) != nil }), c)
		return bad
	}
	native, root, armed := 0, 0, false
	look := r.NewFunction("look", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		if !armed {
			return Undefined, nil
		}
		collectBelow(r, r.heap.CollectMinor)
		for i, c := range r.jit.ssaCtxs {
			if r.jitContextIdle(c) {
				continue
			}
			check := func(what string, argc *uint64, places *[abi.MaxGoArgs]abi.GoArg) (held uint64) {
				held = jitCtxArgsHeld(*argc)
				for k := held; k < abi.MaxGoArgs; k++ {
					if places[k].Num != jitSpentArg {
						t.Errorf("context %d: place %d of %s, %d of them, has %#x after a collection", i, k, what, *argc, places[k].Num)
					}
				}
				if visited(c) {
					t.Errorf("context %d: a visit takes a place past the %d of %s for one", i, *argc, what)
				}
				if held < abi.MaxGoArgs {
					was := *argc
					if *argc = held + 1; !visited(c) {
						t.Errorf("context %d: a count of %d of %s with %d written is not found", i, *argc, what, held)
					}
					*argc = was
				}
				return held
			}
			if check("the arguments", &c.Argc, &c.Args) == 3 {
				native++
			}
			if c.In != 0 && check("the run's own arguments", &c.Ins().RootArgc, &c.Ins().RootArgs) == 2 {
				root++
			}
		}
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("look"), look); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(compileForTest(t, `
		function inner(a, b, c) { look(); let s = 0; for (let i = 0; i < arguments.length; i++) s += arguments[i].v; return s }
		function hands(x, y) { look(); return inner.apply(null, arguments) }
		function top(n) {
			const o = {v: 1}, p = {v: 7};
			let s = 0;
			for (let i = 0; i < n; i++) s += inner(o, p, {v: 2}) + hands(o, p);
			return s
		}
		var pair = [{v: 1}, {v: 2}]`)); err != nil {
		t.Fatal(err)
	}
	runs := func() {
		t.Helper()
		v, err := r.Run(compileForTest(t, "top(40)"))
		if err != nil || v.Number() != 720 {
			t.Fatalf("top(40) is %v (%v), want 720", v.Number(), err)
		}
		// Go's own call enters the code of the function called.
		pair, err := r.GetProp(Obj(r.Global()), r.Intern("pair"))
		if err != nil {
			t.Fatal(err)
		}
		if v, err = r.Call(Obj(jitGlobalClosureObject(r, "hands")), Undefined, r.objElems(pair.Object())); err != nil || v.Number() != 3 {
			t.Fatalf("hands gives %v (%v), want 3", v.Number(), err)
		}
	}
	for range 300 {
		runs()
	}
	armed = true
	runs()
	if native == 0 || root == 0 {
		t.Errorf("looked at %d native callees with their three arguments and at %d runs with their two: want some of each", native, root)
	}
}

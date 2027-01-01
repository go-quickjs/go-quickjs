//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A function a native call found by its code, which gave its frame away and died, is
// not taken for another function of its template that runs while the call still waits:
// the two have one closure (sharedFunc), and the caller's word is the dead one's.
func TestJITCalledFunctionGoneShared(t *testing.T) {
	// Serial: collections.
	for _, steps := range []heap.StepMode{{}, {On: true, Small: true, Every: 1, Objects: 1, Hold: 4}} {
		testCalledFunctionGoneShared(t, steps)
	}
}

func testCalledFunctionGoneShared(t *testing.T, steps heap.StepMode) {
	const src = `
var box = { f: null };
function loop(m) { var o = null; for (var q = 0; q < m; q++) o = { q: q }; return o.q }
function given(m) { "use strict"; var o = 0; for (var q = 0; q < m; q++) o = q; return 0 + make(1)(1, m) + o }
function make(k) { "use strict"; return function called(i, m) { if (i === 1) { var o = 0; for (var q = 0; q < m; q++) o = q; return o + k } box.f = null; return given(m) } }
function run(n, m) { var s = 0; for (var i = 0; i < n; i++) { if (m < 1000) box.f = make(i); s += box.f(0, m) } return s }
function deep(d, n, m) { return d > 0 ? 1 + deep(d - 1, n, m) : 0 + run(n, m) }`
	r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{}, heapSteps: &steps}}.withNative(true))
	r.jitTest.noInline = func(*bytecode.Function) bool { return true }
	var watched heap.Ref
	armed, opened, dead, polls, back := false, false, 0, 0, 0
	r.jitTest.pollMade = func(bool) {
		if !armed {
			return
		}
		polls++
		if steps.On && polls > 1 {
			// Marks are open over polls, and their steps read the roots, while
			// levels leave.
			r.heap.CollectMinor()
			opened = opened || r.heap.MarkOpen()
		} else {
			r.heap.CollectMajor()
		}
		if n := len(r.jit.calleeWords); n != 0 {
			t.Errorf("%d callers' words are noted past the collection", n)
		}
		if gone := r.heap.Fenced(watched); gone || !r.heap.IsLive(watched) {
			if dead == 0 && !gone {
				// A dead object on a line that something keeps stays as it was, and its
				// colour is that of the live ones again a major collection later. From
				// here on only a mark gives it one.
				r.heap.Header(watched).Flags &^= heap.ColorMask
			}
			dead++
		} else if dead != 0 {
			back++
		}
	}
	r.objSetOwnRaw(r.global, r.atoms.intern("watch"), r.NewFunction("watch", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
		watched, armed = heap.Ref(args[0].Object()), true
		return Undefined, nil
	}), propDefault)
	run := func(s string) Value {
		v, err := r.Run(compileForTest(t, s))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	run(src)
	for range 10 {
		run("deep(40, 100, 3)")
	}
	run("box.f = make(1); watch(box.f)")
	if got := run("deep(40, 1, 60000)").Number(); got != 40+59999+59999+1 {
		t.Errorf("deep gives %v", got)
	}
	t.Logf("steps %v: %d collections, the function dead in %d of them, alive again in %d", steps.On, polls, dead, back)
	if steps.On && !opened {
		t.Error("no mark was open at a poll")
	}
	if dead == 0 {
		t.Error("the called function was not collected while what it gave its frame to ran")
	}
	if back != 0 {
		t.Errorf("the called function, dead before, was marked in %d collections", back)
	}
}

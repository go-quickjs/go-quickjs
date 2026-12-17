//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// cursorGuardSetup's loops are entered every way a loop's cursor reaches
// its step: from the loop's start, over objects, arrays, a Map and a
// generator; again after a throw left the loop, and after a break; in a
// generator suspended inside the loop and resumed there; and by an entry
// from the interpreter into a loop running (long, called once with a loop
// long enough to be compiled while it runs).
const cursorGuardSetup = `
	var shapes = [{a: 1, b: 2, c: 3}, {a: 4, b: 5, c: 6}, {3: 1, 1: 2, x: 3}]
	function forin(o) { var s = ""; for (var k in o) s += k; return s }
	function forof(a) { var s = 0; for (var v of a) s += v; return s }
	var m = new Map([["a", 1], ["b", 2]])
	function entries() { var s = ""; for (var [k, v] of m) s += k + v; return s }
	function* keys(o) { for (var k in o) yield k }
	function generated(o) { var s = ""; for (var k of keys(o)) s += k; return s }
	function thrown(o) {
		var s = ""
		for (var r = 0; r < 4; r++) {
			try { for (var k in o) { s += k; if (k === "b" && r & 1) throw r } } catch (e) { s += "!" + e }
		}
		return s
	}
	function broken(o) { var s = ""; for (var r = 0; r < 3; r++) for (var k in o) { if (k === "b") break; s += k } return s }
	function long(o, n) { var c = 0; for (var i = 0; i < n; i++) for (var k in o) c += k.length; return c }
	function all() {
		var s = []
		for (var i = 0; i < 3; i++) {
			s.push(forin(shapes[i]), forof([i, 2, 3]), entries(), generated(shapes[i]), thrown(shapes[i]), broken(shapes[i]))
		}
		return s.join("|")
	}`

// A loop's step is of a cursor a guard of its own checks (ssa's
// OpCursorOf), which the step's native code then asks nothing of. Only
// the loop's start writes the cursor's register, and a cursor's class
// never changes, so the loop is peeled for the guard and checks the
// cursor once, before its turns: a function of one loop keeps one guard
// after the optimizer, the peeled turn's. Each answer is the
// interpreter's, for loops entered every way (cursorGuardSetup).
func TestJITCursorGuard(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitCursorGuardChecked(t)
}

// TestJITCursorGuardMarking is TestJITCursorGuard while the collector
// marks: the guard and the step it checks for store no pointer.
func TestJITCursorGuardMarking(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitMarkingForTest(t)
	jitClobberStoresForTest(t)
	jitCursorGuardChecked(t)
}

func jitCursorGuardChecked(t *testing.T) {
	t.Helper()
	// Each function's last compile: its guards of cursors and the loops
	// it peeled.
	var mu sync.Mutex
	guards, peeled := map[string]int{}, map[string]int{}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			n := 0
			for _, b := range f.Blocks {
				for _, v := range b.Values {
					if v.Op == ssa.OpCursorOf {
						n++
					}
				}
			}
			mu.Lock()
			guards[fn.Name], peeled[fn.Name] = n, f.Peel.Loops
			mu.Unlock()
		}
	})
	var rounds []string
	for range 40 {
		rounds = append(rounds, `all()`)
	}
	rounds = append(rounds, `long(shapes[0], 30000)`, `long(shapes[2], 10)`, `all()`)
	jitAgreesForTest(t, cursorGuardSetup, rounds...)
	mu.Lock()
	defer mu.Unlock()
	for _, name := range []string{"forin", "forof", "entries"} {
		if _, ok := guards[name]; !ok {
			t.Errorf("%s was never compiled", name)
		} else if guards[name] != 1 || peeled[name] != 1 {
			t.Errorf("%s: %d guards of its cursor, %d loops peeled; want 1 and 1, the peeled turn's", name, guards[name], peeled[name])
		}
	}
}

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
// long enough to be compiled while it runs). slow holds objects whose
// cursors the native step does not walk itself -- a proxy's, one of
// inherited keys, a dictionary's, a Set's and a string's -- which each
// entry meets in code compiled for the fast ones, and the other way about
// (slowLong, compiled while it walks a proxy's keys). nested's loops, one in
// the other, are left and entered again in their bodies, so that their
// guards stay in the loops; its arrays grow under the cursor.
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
	function slowLong(o, n) { var c = 0; for (var i = 0; i < n; i++) for (var k in o) c += k.length; return c }
	function nested(a) {
		var s = ""
		for (var o of a) {
			for (var v of o) { if (v === 3) break; s += v; if (v === 2) o.push(9) }
			s += ";"
		}
		return s
	}
	var dict = {a: 1, b: 2, c: 3}
	delete dict.a
	dict.z = 4
	var slow = [new Proxy({a: 1, b: 2}, {}), Object.create({p: 1, q: 2}), dict]
	function slowAll() {
		var s = []
		for (var i = 0; i < 3; i++) {
			s.push(forin(slow[i]), generated(slow[i]), thrown(slow[i]), broken(slow[i]), long(slow[i], 3))
		}
		s.push(forof(new Set([1, 2, 3])), forof("123"), forof(new Proxy([4, 5], {})))
		return s.join("|")
	}
	function all() {
		var s = []
		for (var i = 0; i < 3; i++) {
			s.push(forin(shapes[i]), forof([i, 2, 3]), entries(), nested([[1, i], [2, 3], [], [4, 5, 3, 6], [2]]), generated(shapes[i]), thrown(shapes[i]), broken(shapes[i]))
		}
		return s.join("|")
	}`

// A loop's step is of a cursor a guard of its own checks (ssa's
// OpCursorOf), which the step's native code then asks nothing of. Only
// the loop's start writes the cursor's register, and a cursor's class
// never changes, so the guard checks the cursor once, on the way into the
// loop (ssa's entryGuards), with no copy of the loop peeled for it: a
// function of one loop keeps its guards on the edges into the loop's
// header alone, and peels nothing, and its step takes the cursor's state
// found there (ssa's CursorState). Each answer is the interpreter's, for
// loops entered every way (cursorGuardSetup), with cursors the native
// step walks and others.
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
	// inside counts the guards in a loop's header, not on an edge into it.
	guards, inside, peeled := map[string]int{}, map[string]int{}, map[string]int{}
	// steps counts the guarded steps, stated those given their cursor's state.
	steps, stated := map[string]int{}, map[string]int{}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			n, in, step, state := 0, 0, 0, 0
			for _, b := range f.Blocks {
				for _, v := range b.Values {
					if v.Op == ssa.OpCall && v.Calls()[0].Step && v.Calls()[0].Cursor {
						step++
						if len(v.Args) == 2 && v.Args[1].Type == ssa.Source {
							state++
						}
					}
					if v.Op == ssa.OpCursorOf {
						n++
						if b.Kind != ssa.BlockPlain || len(b.Succs) != 1 || !b.Succs[0].LoopHeader {
							in++
						}
					}
				}
			}
			mu.Lock()
			guards[fn.Name], inside[fn.Name], peeled[fn.Name] = n, in, f.Peel.Loops
			steps[fn.Name], stated[fn.Name] = step, state
			mu.Unlock()
		}
	})
	var rounds []string
	for range 40 {
		rounds = append(rounds, `all()`)
	}
	rounds = append(rounds, `long(shapes[0], 30000)`, `long(shapes[2], 10)`, `all()`, `slowAll()`,
		`slowLong(slow[0], 30000)`, `slowLong(shapes[1], 10)`, `slowLong(slow[2], 10)`, `slowAll()`, `all()`)
	jitAgreesForTest(t, cursorGuardSetup, rounds...)
	mu.Lock()
	defer mu.Unlock()
	for _, name := range []string{"forin", "forof", "entries", "long", "slowLong"} {
		if _, ok := guards[name]; !ok {
			t.Errorf("%s was never compiled", name)
		} else if guards[name] == 0 || inside[name] != 0 || peeled[name] != 0 {
			t.Errorf("%s: %d guards of its cursor, %d of them in its loop, %d loops peeled; want them all on the edges into the loop, none peeled", name, guards[name], inside[name], peeled[name])
		} else if steps[name] == 0 || stated[name] != steps[name] {
			t.Errorf("%s: %d of its %d steps given their cursor's state from before the loop; want them all", name, stated[name], steps[name])
		}
	}
}

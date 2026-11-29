//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"
)

const nestSetup = `
	// lin_solve's shape: a loop in a loop in a loop, the innermost hot.
	function nest(x, x0, n, w, a, inv) {
		for (var t = 0; t < n; t++) {
			for (var j = 1; j < w - 1; j++) {
				var row = j * w
				for (var i = 1; i < w - 1; i++) {
					x[row + i] = (x0[row + i] + a * (x[row + i - 1] + x[row + i + 1] + x[row + i - w] + x[row + i + w])) * inv
				}
			}
		}
	}
	function run(n, w, a, c) {
		var x = new Float64Array(w * w), x0 = new Float64Array(w * w)
		for (var k = 0; k < w * w; k++) x0[k] = k % 7
		nest(x, x0, n, w, a, 1 / c)
		var s = 0
		for (var k = 0; k < w * w; k++) s += x[k]
		return s
	}
`

// A frame code for an inner loop runs comes to the header of a loop around
// it at the end of its outer loop's turn: it leaves there, as after a poll,
// and goes on in code compiled for that loop, so that each code's own loop
// is its outermost, entered at its header alone. Each level of the nest the
// frame comes to gets code of its own, and every answer is the
// interpreter's.
func TestJITOSRNestLeavesAtTheOuterHeader(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitOSRAtCompileForTest(t)
	r := jitAgreesForTestWith(t, jitStressConfig{}, nestSetup, `run(3, 400, 0.25, 2)`)
	e := regEntryNamedForTest(r, "nest")
	if e == nil {
		t.Fatal("nest has no code")
	}
	var at []int
	for _, o := range e.osr {
		if o.code != nil {
			at = append(at, o.osrAt)
		}
	}
	slices.Sort(at)
	// The inner loop's, the middle's and the outer's.
	if len(at) < 3 {
		t.Fatalf("codes for %d loops (at %v), want the nest's three", len(at), at)
	}
}

// The same nest under QJS_JIT_STRESS's mixes: each level left and gone on
// in at any turn, every answer the interpreter's.
func TestJITOSRNestUnderStress(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []jitStressConfig{{threshold: true, budget: 3, deopt: 7}, {budget: 1}, {threshold: true, budget: 2, deopt: 2}} {
		t.Run(fmt.Sprintf("%+v", c), func(t *testing.T) {
			jitAgreesForTestWith(t, c, nestSetup, `run(2, 30, 0.25, 2)`, `run(3, 20, 0.5, 3)`, `run(1, 3, 1, 1)`)
		})
	}
}

//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestJITGeneratorStepWritesLiveValues checks that a value read from a
// property, an element, a captured binding or a global, and used after a
// generator's step whose body has written it over -- a loop's, a call of
// next with and without an argument, and a destructuring's -- is the value
// read: native code holds such a value's number and reads its pointer where
// it came from, but for what is live across an operation that may write that
// place, which it keeps, and a generator's body may write any.
// It is written over with an object and with a number, which has no pointer.
func TestJITGeneratorStepWritesLiveValues(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The loop and the destructuring read the values after the last call
	// before the step, which would have had them kept for itself; fill is
	// not inlined, or the objects it makes would be the values, unread.
	const setup = `
const box = { x: null }, arr = [0, null, 2], other = { v: -1 };
let cap = null;
var glob = null;
function fill(i) { box.x = { v: i }; arr[1] = { v: i + 1 }; cap = { v: i + 2 }; glob = { v: i + 3 } }
function* over(n, w) { for (let i = 0; i < n; i++) { box.x = w; arr[1] = w; cap = w; glob = w; yield i } }
function* echo(w) { let got = yield 0; for (;;) { box.x = got; arr[1] = got; cap = got; glob = got; got = yield got } }
function loop(w) {
	let s = 0, a, b, c, d
	for (const x of over(4, w)) { if (x) s += a.v + b.v * 3 + c.v * 5 + d.v * 7; fill(x + 10); a = box.x; b = arr[1]; c = cap; d = glob }
	return s
}
function next(g) { const a = box.x, b = arr[1], c = cap, d = glob; const r = g.next(); return a.v + b.v * 3 + c.v * 5 + d.v * 7 + r.value }
function send(g, w) { const a = box.x, b = arr[1], c = cap, d = glob; g.next(w); return a.v + b.v * 3 + c.v * 5 + d.v * 7 }
function take(w) {
	let a, b, c, d, p = [0], q;
	[p[(a = box.x, b = arr[1], c = cap, d = glob, 0)], q] = over(4, w)
	return a.v + b.v * 3 + c.v * 5 + d.v * 7 + p[0] + q
}
function loops(n, w) { let s = ""; for (let i = 0; i < n; i++) { fill(i); s += loop(w) + "," } return s }
function nexts(n, w) { let s = "", g = over(n, w); for (let i = 0; i < n; i++) { fill(i); s += next(g) + "," } return s }
function sends(n, w) { let s = "", g = echo(w); g.next(); for (let i = 0; i < n; i++) { fill(i); s += send(g, w) + "," } return s }
function takes(n, w) { let s = ""; for (let i = 0; i < n; i++) { fill(i); s += take(w) + "," } return s }
`
	for _, f := range []string{"loops", "nexts", "sends", "takes"} {
		t.Run(f, func(t *testing.T) {
			t.Parallel()
			regFourParallel(t, func(t *testing.T) {
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.noBaseline = true
					jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "fill" }
				})
				r, run := jitTierRuntimeForTest(t, jitInvocationsForFeedback, setup)
				for range 30 {
					run(f + "(24, other)")
					run(f + "(24, 7)")
				}
				if !jitGensLinkedForTest(r) {
					t.Fatal("no generator's steps linked to native callers: the test tests nothing")
				}
			})
		})
	}
}

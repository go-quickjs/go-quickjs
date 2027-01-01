//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestJITPushKeepsElementsRead checks that a value read from an array's
// element is still that value once the array's elements have moved to other
// memory, or it is the array's no more, and the engine's heap has been
// collected: a push with no room moves them (mir's pushGrow), and what the
// code holds of the value -- its word in a register, saved over a call,
// spilled or in a keep cell -- is all that keeps it. Each shape ends with a
// call of Go, and from its second run on every safepoint is a major
// collection, which overwrites what it finds dead: a push of another array,
// itself a store to any element, or Array.isArray, which writes nothing, so
// that what comes before it alone has the value kept. Native code makes a push
// itself, of any number of values, but where Array.prototype has once had an
// element ("elements"): a push of none or of two and more is then a leaf's
// call of Go. The value is an object, a string, a BigInt, one read from an
// object in the array, one pushed to the array it is from, and one an exit's
// frame alone has. The other ways to move or drop elements are here too, each
// a call of Go that counts as a store of anything or a store native code
// makes: a store at the length, the length set, apply, a spread, shift,
// unshift, splice, reverse, sort, fill, copyWithin, and a store far past the
// end.
func TestJITPushKeepsElementsRead(t *testing.T) {
	// Serial: forced collections.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
const last = 103, from = n => Array.from({ length: n }, (_, j) => j);
const of = { 4: from(4), 32: from(32) };
const arr = (n, x) => { const a = of[n].slice(); a[1] = x; return a };
const O = i => ({ v: i }), I = i => i, two = [1, 2], push = Array.prototype.push;
const shapes = [
	["one", (a, b, i) => { const t = a[1]; a.push(i); b.push(i); return t.v }, O, I],
	["two", (a, b, i) => { const t = a[1]; a.push(i, i); b.push(i); return t.v }, O, I],
	["three", (a, b, i) => { const t = a[1]; a.push(i, i, i); b.push(i); return t.v }, O, I],
	["one, isArray", (a, b, i) => { const t = a[1]; a.push(i); return Array.isArray(b) ? t.v : t.v }, O, I],
	["none, isArray", (a, b, i) => { const t = a[1]; a.push(); return Array.isArray(b) ? t.v : t.v }, O, I],
	["two, isArray", (a, b, i) => { const t = a[1]; a.push(i, i); return Array.isArray(b) ? t.v : t.v }, O, I],
	["three, isArray", (a, b, i) => { const t = a[1]; a.push(i, i, i); return Array.isArray(b) ? t.v : t.v }, O, I],
	["string, two, isArray", (a, b, i) => { const t = a[1]; a.push(i, i); return Array.isArray(b) ? t + "" : t + "" }, i => "s" + i, i => "s" + i],
	["BigInt, two, isArray", (a, b, i) => { const t = a[1]; a.push(i, i); return Array.isArray(b) ? t + "" : t + "" }, i => 10n ** 30n + BigInt(i), i => String(10n ** 30n + BigInt(i))],
	["loop, two, isArray", (a, b, i) => { const t = a[1]; let k = 0; for (let j = 0; j < 9; j++) { a.push(j, j); if (Array.isArray(b)) k++ } return t.v + k - k }, O, I],
	["loop's own, two, isArray", (a, b, i) => { let k = 0; for (let j = 0; j < 9; j++) { const t = a[1]; a.push(j, j); if (Array.isArray(b)) k++; k += t.v } return k }, O, i => 9 * i + 9],
	["result, two, isArray", (a, b, i) => { const t = a[1], n = a.push(i, i); return Array.isArray(b) ? t.v + n - n : t.v + n - n }, O, I],
	["call, two, isArray", (a, b, i) => { const t = a[1]; push.call(a, i, i); return Array.isArray(b) ? t.v : t.v }, O, I],
	["apply, isArray", (a, b, i) => { const t = a[1]; a.push.apply(a, two); return Array.isArray(b) ? t.v : t.v }, O, I],
	["spread, isArray", (a, b, i) => { const t = a[1]; a.push(...two); return Array.isArray(b) ? t.v : t.v }, O, I],
	["unshift, isArray", (a, b, i) => { const t = a[1]; a.unshift(i, i, i); return Array.isArray(b) ? t.v : t.v }, O, I],
	["splice, isArray", (a, b, i) => { const t = a[1]; a.splice(0, 2, i, i, i); return Array.isArray(b) ? t.v : t.v }, O, I],
	["shift, isArray", (a, b, i) => { const t = a[1]; a.shift(); a.shift(); return Array.isArray(b) ? t.v : t.v }, O, I],
	["reverse, isArray", (a, b, i) => { const t = a[1]; a.reverse(); a.length = 1; return Array.isArray(b) ? t.v : t.v }, O, I],
	["fill, isArray", (a, b, i) => { const t = a[1]; a.fill(0); return Array.isArray(b) ? t.v : t.v }, O, I],
	["copyWithin, isArray", (a, b, i) => { const t = a[1]; a.copyWithin(1, 2, 3); return Array.isArray(b) ? t.v : t.v }, O, I],
	["sort, isArray", (a, b, i) => { const t = a[1]; a.sort(); a.length = 0; return Array.isArray(b) ? t.v : t.v }, O, I],
	["string", (a, b, i) => { const t = a[1]; a.push(i); b.push(i); return t + "" }, i => "s" + i, i => "s" + i],
	["inner", (a, b, i) => { const t = a[1].w; a.push(i); b.push(i); return t.v }, i => ({ w: O(i) }), I],
	["itself", (a, b, i) => { const t = a[1]; a.push(t); b.push(t); return t.v + b[b.length - 1].v - i }, O, I],
	["exit", (a, b, i) => { const t = a[1]; a.push(i); b.push(i); if (i === last) return t.v + "!"; return i }, O, i => i === last ? i + "!" : i],
	["atlength", (a, b, i) => { const t = a[1]; a[a.length] = i; b.push(i); return t.v }, O, I],
	["objectatlength", (a, b, i) => { const t = a[1]; a[a.length] = of; b.push(i); return t.v }, O, I],
	["fill", (a, b, i) => { const t = a[1]; for (let j = a.length, n = 2 * j; j < n; j++) a[j] = j; b.push(i); return t.v }, O, I],
	["shorter", (a, b, i) => { const t = a[1]; a.length = 0; a.push(1, 2, 3); b.push(i); return t.v }, O, I],
	["longer", (a, b, i) => { const t = a[1]; a.length = 100; b.push(i); return t.v }, O, I],
	["shift", (a, b, i) => { const t = a[1]; a.shift(); a.shift(); b.push(i); return t.v }, O, I],
	["unshift", (a, b, i) => { const t = a[1]; a.unshift(1, 2, 3); a[4] = 0; b.push(i); return t.v }, O, I],
	["splice", (a, b, i) => { const t = a[1]; a.splice(0, 2, 7, 8, 9); b.push(i); return t.v }, O, I],
	["sort", (a, b, i) => { const t = a[1]; a.sort((x, y) => (x | 0) - (y | 0)); a[0] = a[1] = 0; b.push(i); return t.v }, O, I],
	["far", (a, b, i) => { const t = a[1]; a[1e7] = 1; b.push(i); return t.v }, O, I],
];
const run = (from, to) => {
	const out = [];
	for (const [name, f, of1, want] of shapes) if (!elements || name.endsWith("isArray")) for (const n of [4, 32]) {
		for (let i = from; i <= to; i++) {
			const a = arr(n, of1(i)), b = of[n].slice();
			// Full, and with room.
			if (i & 1) { a.push(0); a.pop() }
			const got = f(a, b, i);
			if (got !== want(i, n)) { out.push(name + " of " + n + ", " + i + ": " + got); break }
		}
	}
	return out.join("\n");
};
`
	for _, c := range []struct{ name, setup string }{
		{"plain", "const elements = false;\n"},
		{"elements", "const elements = true; Array.prototype[0] = 0; delete Array.prototype[0]; Array.prototype.length = 0;\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			setup := c.setup
			// On native handlers in the verifier's build too, where the
			// table of Go's is what runs otherwise: there the interpreter's
			// checks are rearmed in between, and what the heap asked for at
			// the next waits for a later one: 35 collections, not 592.
			// The collections are the test's own: none but those due while the shapes
			// are compiled, then major ones, at a stroke.
			collectWhenDue(t)
			setTestSwitch(t, func(c *testConfig) { c.heapSteps = &heap.StepMode{} })
			r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
			r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.noBaseline = true })
			if _, err := r.Run(compileForTest(t, setup+src)); err != nil {
				t.Fatal(err)
			}
			// The first calls, which compile the shapes, need no collections. Of
			// the two after them the first has arrays with no room; the last,
			// at which the shape "exit" leaves the code, arrays with room.
			for _, runs := range []string{"run(0, 101)", "run(102, last)"} {
				v, err := r.Run(compileForTest(t, runs))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != "" {
					t.Error(got)
				}
				r.heap.SetChecks(heap.Checks{Stress: heap.StressMajor, Every: 1})
			}
			if n := r.heap.MemoryStats().MajorGCs; n < 200 {
				t.Errorf("%d major collections, want 200 and more", n)
			}
		})
	}
}

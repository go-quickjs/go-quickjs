//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"strings"
	"testing"
)

// jitCellShapes runs shapes, each a name, a function of an index and an
// array, what makes its argument of the index, or null, and what it
// answers for the index: first uncollected, compiling them, then with a
// collection at each call of Go native code makes, after which the memory
// it freed is filled with captured bindings' cells of another value. A
// shape reads a value from such a cell, loses the cell, and makes calls
// that write nothing (LEAVES) before it uses the value: of several strings,
// all used after the last call, whose keep cells are then not a dead
// closure's, which holds the cell.
//
// Each of more is then run as a script of its own, in turn, three times
// over, its calls the interpreter's, collected, and answers "".
func jitCellShapes(t *testing.T, shapes string, more ...string) {
	t.Helper()
	const leaves = `const s1 = S.padStart(9), s2 = S.padEnd(9), s3 = S.repeat(3), s4 = S.toUpperCase();
		if (!Array.isArray(b) || s1.length + s2.length + s3.length + s4.length !== 26) return "wrong"`
	const run = `
const last = 103;
const b = [1];
const run = (from, to) => {
	const out = [];
	for (const [name, f, of, want] of shapes) for (let i = from; i <= to; i++) {
		const got = f(of ? of(i) : i, b, i);
		if (got !== want(i)) { out.push(name + ", " + i + ": " + got); break }
	}
	return out.join("\n");
};
`
	for _, marking := range []bool{false, true} {
		name := "still"
		if marking {
			name = "marking"
		}
		t.Run(name, func(t *testing.T) {
			// Serial: forced collections, the write-barrier flag.
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
			// A loop polls every 64 turns, and brings the frame's slots up
			// to date there.
			r.jitState().stressBudget, r.jitTest.rehomeEvery = 64, 1
			junk, err := r.Run(compileForTest(t, `({ v: "another", w: { v: "another" } })`))
			if err != nil {
				t.Fatal(err)
			}
			var held []any
			calls, collecting := 0, false
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.noBaseline = true
				jc.goCallWork = func() {
					if !collecting {
						return
					}
					calls++
					held = held[:0]
					runtime.GC()
					for n := 1; n <= 4; n++ {
						for range 256 {
							cells, room := jitNewCells(n)
							for i := range room {
								room[i].closed = junk
								room[i].slot, cells[i] = &room[i].closed, &room[i]
							}
							held = append(held, cells)
							// And as a closure made in the interpreter has
							// them: by themselves, or, of one that takes
							// what it captures by value, in its object.
							alone, own := make([]upvalue, n), &arrowFuncObject1v{}
							for i := range alone {
								alone[i].closed = junk
								alone[i].slot = &alone[i].closed
							}
							own.own[0] = alone[0]
							held = append(held, alone, own)
						}
					}
				}
			})
			if _, err := r.Run(compileForTest(t, "const S = \"ab\";\n"+strings.ReplaceAll(shapes, "LEAVES", leaves)+run)); err != nil {
				t.Fatal(err)
			}
			if marking {
				jitMarkingForTest(t)
			}
			for _, runs := range []string{"run(0, 99)", "run(100, last)"} {
				v, err := r.Run(compileForTest(t, runs))
				if err != nil {
					t.Fatal(err)
				}
				if got := v.String().Go(); got != "" {
					t.Error(got)
				}
				collecting = true
			}
			for turn := range 3 {
				for _, src := range more {
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatal(err)
					}
					if got := v.String().Go(); got != "" {
						t.Errorf("%s, turn %d: %s", src, turn, got)
					}
				}
			}
			if calls == 0 {
				t.Error("no call of Go from native code")
			}
			runtime.KeepAlive(held)
		})
	}
}

// TestJITScopeEndKeepsCaptured checks that a value read from a captured
// local is still that value past the end of the local's scope: the scope's
// end gives the local a fresh cell for the next turn's closures
// (ssa.GoClose), and the cell the value was read from, which only the
// closures that captured it hold, is the collector's once they are gone.
// Each shape's local is assigned by the closure, so that native code reads
// it from its cell. The value is an object, a string, a BigInt, one read
// from an object in the local, one carried round the loop, one of two
// scopes' ends, one an exit's frame alone has, and, beside them, one of a
// local of an outer scope, which no end closes.
func TestJITScopeEndKeepsCaptured(t *testing.T) {
	// Serial: forced collections.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitCellShapes(t, `
const last1 = 103, H = { g: null }, set = v => { H.g(v) };
const O = i => ({ v: i }), I = i => i, big = i => 10n ** 30n + BigInt(i);
const shapes = [
	["head", (i, b) => { let x; for (let q = null, k = 0; k < 3; k++) { H.g = v => { q = v }; set(O(i + k)); x = q; H.g = null } LEAVES; return x.v - 2 }, null, I],
	["head, called in each turn", (i, b) => { let x, s = 0; for (let q = null, k = 0; k < 3; k++) { if (x) { LEAVES; s += x.v } H.g = v => { q = v }; set(O(i)); x = q; H.g = null } return s / 2 }, null, I],
	["body", (i, b) => { let x; for (let k = 0; k < 3; k++) { let q = null; H.g = v => { q = v }; set(O(i + k)); x = q; H.g = null } LEAVES; return x.v - 2 }, null, I],
	["body, called in each turn", (i, b) => { let x, s = 0; for (let k = 0; k < 3; k++) { if (x) { LEAVES; s += x.v } let q = null; H.g = v => { q = v }; set(O(i)); x = q; H.g = null } return s / 2 }, null, I],
	["block", (i, b) => { let x; { let q = null; H.g = v => { q = v }; set(O(i)); x = q; H.g = null } LEAVES; return x.v }, null, I],
	["string", (i, b) => { let x; for (let q = null, k = 0; k < 3; k++) { H.g = v => { q = v }; set("s" + (i + k)); x = q; H.g = null } LEAVES; return x + "" }, null, i => "s" + (i + 2)],
	["BigInt", (i, b) => { let x; for (let q = null, k = 0; k < 3; k++) { H.g = v => { q = v }; set(big(i + k)); x = q; H.g = null } LEAVES; return x + "" }, null, i => String(big(i + 2))],
	["inner", (i, b) => { let x; for (let q = null, k = 0; k < 3; k++) { H.g = v => { q = v }; set({ w: O(i + k) }); x = q.w; H.g = null } LEAVES; return x.v - 2 }, null, I],
	["two", (i, b) => { let x, y; for (let p = null, k = 0; k < 2; k++) { H.g = v => { p = v }; set(O(i + k)); x = p; for (let q = null, j = 0; j < 2; j++) { H.g = v => { q = v }; set(O(j)); y = q; H.g = null } } LEAVES; return x.v + y.v - 2 }, null, I],
	["outer", (i, b) => { let o = null, x, y; H.g = v => { o = v }; set(O(i)); for (let q = null, k = 0; k < 3; k++) { H.g = v => { q = v }; set(O(k)); x = o; y = q; H.g = null } LEAVES; return x.v + y.v - 2 }, null, I],
	["exit", (i, b) => { let x; for (let q = null, k = 0; k < 3; k++) { H.g = v => { q = v }; set(O(i + k)); x = q; H.g = null } LEAVES; if (i === last1) return x.v + "!"; return i }, null, i => i === last1 ? (i + 2) + "!" : i],
	["kept by its closure", (i, b) => { let x, f; for (let q = null, k = 0; k < 3; k++) { H.g = v => { q = v }; f = () => q; set(O(i + k)); x = q; H.g = null } LEAVES; return x.v + f().v - i - 4 }, null, I],
];
`)
}

// TestJITCapturedOfDroppedCallee checks that a value read from a captured
// binding of an inlined callee checked by its code is still that value
// once the callee, which alone holds the binding's cell, is dropped: the
// callee is the cell's holder (ssa's Holder). It is read from a property,
// an element, a Map's get, an argument and a class's instance, popped, and
// swapped with another; its binding is an object, a string, a BigInt, one
// its closure assigns, and an object the value is read from; and the value
// is carried round a loop whose polls write the frame's slots.
func TestJITCapturedOfDroppedCallee(t *testing.T) {
	// Serial: forced collections.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitCellShapes(t, `
const last1 = 103, O = i => ({ v: i }), I = i => i, big = i => 10n ** 30n + BigInt(i);
const b1 = [1], mk = v => () => v, inner = v => () => v.w, mk2 = v => { let q = v; return { f: () => q, set: x => { q = x } } };
class K { constructor(v) { this.f = () => v } }
const shapes = [
	["property", (H, b) => { const x = H.f(); H.f = null; LEAVES; return x.v }, i => ({ f: mk(O(i)) }), I],
	["assigned", (H, b) => { const x = H.f(); H.f = null; LEAVES; return x.v }, i => ({ f: mk2(O(i)).f }), I],
	["string", (H, b) => { const x = H.f(); H.f = null; LEAVES; return x + "" }, i => ({ f: mk("s" + i) }), i => "s" + i],
	["BigInt", (H, b) => { const x = H.f(); H.f = null; LEAVES; return x + "" }, i => ({ f: mk(big(i)) }), i => String(big(i))],
	["inner", (H, b) => { const x = H.f(); H.f = null; LEAVES; return x.v }, i => ({ f: inner({ w: O(i) }) }), I],
	["element", (H, b) => { const x = H[0](); H[0] = null; LEAVES; return x.v }, i => [mk(O(i))], I],
	["popped", (H, b) => { const x = H.pop()(); LEAVES; return x.v }, i => [mk(O(i))], I],
	["argument", (f, b) => { let x = f(); f = null; LEAVES; return x.v }, i => mk(O(i)), I],
	["argument, looped", (f, b) => { let x = f(), k = 0; f = null; for (let j = 0; j < 3; j++) { LEAVES; k++ } return x.v + k - 3 }, i => mk(O(i)), I],
	["instance", (H, b) => { const x = H.f(); H.f = null; LEAVES; return x.v }, i => new K(O(i)), I],
	["swapped", (H, b) => { const x = H.f(); H.f = H.g; LEAVES; return x.v + H.f().v - 1 }, i => ({ f: mk(O(i)), g: mk(O(1)) }), I],
	["two", (H, b) => { const x = H.f(); H.f = H.g; const y = H.f(); H.f = null; H.g = null; LEAVES; return x.v + y.v - 1 }, i => ({ f: mk(O(i)), g: mk(O(1)) }), I],
	["made here", (i, b) => { let f = mk(O(i)); const x = f(); f = null; LEAVES; return x.v }, null, I],
	["exit", (H, b, i) => { const x = H.f(); H.f = null; LEAVES; if (i === last1) return x.v + "!"; return i }, i => ({ f: mk(O(i)) }), i => i === last1 ? i + "!" : i],
];
// Entered at its first loop, f in its frame's slot, which a poll of the
// second writes null over: x is still read from f's binding then.
var polled = (f, b, n) => {
	let s = 0;
	for (let j = 0; j < n; j++) s += j;
	const x = f();
	f = null;
	for (let j = 0; j < n; j++) s += j;
	LEAVES;
	return f === null && x.v + s === 7 + n * (n - 1) ? "" : "polled: " + x.v;
};
for (let k = 0; k < 4; k++) polled(mk(O(7)), b1, 1);
// The function a call's result, in its keep cell, which the calls after it
// would take: the Map is made by a script before, whose frame is gone.
var mapped = (m, b) => {
	const x = m.get(1)();
	m.set(1, 0);
	LEAVES;
	return x.v === 7 ? "" : "mapped: " + x.v;
};
for (let k = 0; k < 200; k++) mapped(new Map([[1, mk(O(7))]]), b1);
`, `var m = new Map([[1, mk(O(7))]]); ""`, "mapped(m, b)", "polled(mk(O(7)), b, 6000)")
}

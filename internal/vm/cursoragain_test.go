package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// cursorsAgain is a program of loops and patterns over arrays that end, are left
// or go on past an array's end in every way there is, with others begun between
// their steps: a cursor given to the next while its own loop or pattern still
// reads it would have one of them step through another's array.
const cursorsAgain = `(() => {
	const loops = (n) => { let s = 0; for (const x of [n, n + 1]) for (const y of [x]) s += y; return s };
	const cases = {
		// The inner loop over the outer's array, and one started in the outer's last turn.
		same() { const a = [1, 2, 3]; let s = ''; for (const x of a) { for (const y of a) s += x * y; if (x === 3) for (const y of a) s += '/' + y } return s },
		// A getter for a hole, a loop of its own in it, in the last step.
		hole() {
			const a = [1, , 3, ,]; let s = '';
			class H extends Array { get 1() { return loops(1) } get 3() { return loops(3) } }
			Object.setPrototypeOf(a, H.prototype); a[Symbol.iterator] = Array.prototype[Symbol.iterator];
			for (const x of a) { s += x + ','; for (const y of [x]) s += y + ';' }
			return s;
		},
		proto() {
			const a = [1, 2, 3, ,]; let s = '';
			Object.defineProperty(Array.prototype, 3, { configurable: true, get() { return loops(5) } });
			try { for (const x of a) { s += x + ','; for (const y of [x]) s += y + ';' } } finally { delete Array.prototype[3] }
			return s;
		},
		proxy() { let s = ''; for (const x of new Proxy([1, 2], { get(t, k, r) { loops(1); return Reflect.get(t, k, r) } })) { s += x; for (const y of [x, x]) s += y } return s },
		// The array grown in what would be the last turn, by a loop, and cut in a turn.
		grown() { const a = [1, 2]; let s = ''; for (const x of a) { s += x; if (a.length < 5) for (const y of [x, x]) a.push(y + 2); s += '|' } return s },
		cut() { const a = [1, 2, 3, 4]; let s = ''; for (const x of a) { s += x; for (const y of [8, 9]) if (x === 2) a.length = 1; s += '|' } return s },
		// Patterns that ask for more than there is, and loops between the steps.
		short() { const [a = loops(1), b = loops(2), c, d = loops(4), ...e] = [7]; return [a, b, c, d, e.length].join() },
		shorts() { let s = ''; for (const [a, b = loops(a), c = loops(b)] of [[1], [2, 3], [4, 5, 6], []]) { s += [a, b, c].join() + ';'; for (const y of [a]) s += y } return s },
		nested() { const [[a, b = loops(1)], [c = loops(2), d = loops(3)] = [], e = loops(4)] = [[1]]; return [a, b, c, d, e].join() },
		assign() { const o = {}; [o.a, o.b = loops(1), ...o.c] = [1]; [o.d, [o.e = loops(3)], o.f = loops(2)] = [4, []]; return JSON.stringify(o) },
		params() { const f = ([a, b = loops(1)], ...[c, d = loops(2), e = loops(3)]) => [a, b, c, d, e].join(); return f([1], 2) },
		// The loop left in its last turn: a throw, a break, a continue of the outer loop, a return through a finally.
		thrown() { let s = ''; for (let i = 0; i < 3; i++) try { for (const x of [1, 2]) for (const y of [x, x]) { s += y; if (x === 2) throw i } } catch (e) { s += '!' + e; for (const z of [e]) s += z } return s },
		left() {
			let s = '';
			const f = (n) => { for (const x of [1, 2]) try { for (const y of [x]) if (y === n) return y } finally { for (const z of [x, 9]) s += z } return 0 };
			outer: for (const x of [1, 2]) { for (const y of [x, 5]) { s += y; if (y === 5) continue outer } }
			for (const x of [1, 2]) { s += x; for (const y of [x]) if (y === 2) break }
			return s + '/' + f(1) + f(2) + f(3) + s;
		},
		again() { let s = ''; for (let i = 0; i < 2; i++) for (const x of [1, 2]) try { for (const y of [x]) s += y; continue } finally { for (const z of [7]) s += z } return s },
		// Generators whose loops ended before they do, closed, resumed or thrown into while others run.
		closed() {
			let s = '';
			function* g(n) { try { for (const x of [n]) s += x; for (const x of [n, n]) yield x; for (const x of [n]) s += x; yield 'e' } finally { for (const x of [n]) s += '.' + x } }
			const a = g(1), b = g(2), c = g(3);
			for (const it of [a, b, c]) { s += it.next().value; for (const y of [0]) s += y }
			a.return(); for (const y of [4, 5]) { s += y; b.next() } try { c.throw(8) } catch (e) { s += e }
			for (const y of b) s += y;
			return s;
		},
		delegate() {
			let s = '';
			function* g() { for (const x of [1]) s += x; yield* [2, 3]; for (const x of [4]) yield x; const r = yield* h(); for (const x of [r]) yield x }
			function* h() { for (const x of [5, 6]) yield x; return 7 }
			for (const x of g()) { s += x; for (const y of [0]) s += y }
			const it = g(); it.next(); for (const y of [8, 9]) s += y + it.next().value; it.return(); for (const y of [1]) s += y;
			return s;
		},
		// The array iterator's return, a script's, with a loop in it, for a loop and a pattern left early.
		returning() {
			const P = Object.getPrototypeOf([][Symbol.iterator]()); let s = '';
			P.return = function () { s += 'r' + loops(1); return {} };
			try { for (const x of [1, 2]) { for (const y of [x, 3]) { s += y; break } } const [a] = [6, 7]; s += a; const [b, c] = [8]; s += b + '' + c } finally { delete P.return }
			for (const x of [1, 2]) { for (const y of [x, 3]) { s += y; break } }
			return s;
		},
		recursion() { const f = (t) => { let s = '('; for (const x of t) s += Array.isArray(x) ? f(x) : x; for (const x of t) s += Array.isArray(x) ? '*' : x; return s + ')' }; return f([1, [2, [3], []], 4]) },
		builtins() { let s = ''; for (const x of [[3, 1], [2]]) { s += Math.max(...x) + Array.from(x, loops).join('') + new Set(x).size; for (const [k, v] of new Map([[x[0], x]])) for (const y of v) s += k + y } return s },
		// Loops held in the middle by generators, begun between a pattern's or a loop's steps, and gone on with afterwards.
		held() {
			const its = [], hold = (...a) => { const it = (function* () { for (const x of a) yield x })(); its.push(it); return it.next().value };
			const [a, b = hold(10, 11, 12), c, d = hold(20, 21), ...e] = [1]; let s = [a, b, c, d, e.length].join();
			for (const x of [1, 2]) { s += '|' + x + hold(x * 10 + 20, 5); for (const y of [x]) s += y + hold(6, 7) }
			for (const x of []) s += x;
			s += hold(8, 9) + ':';
			for (const it of its) for (const x of it) s += x + ',';
			return s;
		},
		closures() { const fs = []; for (const x of [1, 2]) for (const y of [x, x + 1]) fs.push(() => x * 10 + y); let s = ''; for (const f of fs) s += f(); return s },
	};
	let s = '';
	for (const k of Object.keys(cases)) s += k + ' ' + cases[k]() + '\n';
	return s;
})()`

// cursorsAgainWant is what each case of cursorsAgain gives, as V8 gives it.
const cursorsAgainWant = `same 123246369/1/2/3
hole 1,1;3,3;3,3;7,7;
proto 1,1;2,2;3,3;11,11;
proxy 111222
grown 1|2|3|3|4|4|
cut 1|2|
short 7,5,,9,0
shorts 1,3,7;12,3,7;24,5,6;4,NaN,NaN;undefined
nested 1,3,5,7,9
assign {"a":1,"b":3,"c":[],"d":4,"e":7,"f":5}
params 1,3,2,5,7
thrown 112!00112!11112!22
left 152512/1201525121919291929
again 17271727
closed 102030.1452.38.2
delegate 1203040506070111131
returning 1r32r3r368undefined12
recursion (1(2(33)()2**)41*4)
builtins 3732642514
held 1,10,,20,0|1307|24088:11,12,21,5,7,5,7,9,
closures 11122223
`

// runCursorsAgain runs cursorsAgain so many times over in r.
func runCursorsAgain(t *testing.T, r *Runtime, rounds int) {
	t.Helper()
	prog := compileForTest(t, cursorsAgain)
	for round := range rounds {
		v, err := r.Run(prog)
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != cursorsAgainWant {
			t.Fatalf("round %d gives\n%swant\n%s", round, got, cursorsAgainWant)
		}
	}
}

// cursorHeaps are the heaps that TestCursorTakenAgain's kind run in: a plain one,
// where each released cursor is taken again, and those that write over every
// other (cursorGone), at the next loop's start or a collection.
var cursorHeaps = map[string]testConfig{
	"plain":  {heapChecks: &heap.Checks{}},
	"poison": {heapChecks: &heap.Checks{Poison: true}},
	"minors": {heapChecks: &heap.Checks{Stress: heap.StressMinor, Poison: true}},
	"majors": {heapChecks: &heap.Checks{Stress: heap.StressMajor, Every: 5, Poison: true}},
	"steps":  {heapSteps: &heap.StepMode{On: true, Small: true, Every: 1, Objects: 50, Hold: 3}, heapChecks: &heap.Checks{Poison: true}},
}

// A cursor over an array is given to the next loop or pattern once its own reads
// it no more, and not before: every program gives what it gives with a cursor of
// its own for each.
func TestCursorTakenAgain(t *testing.T) {
	t.Parallel()
	for name, c := range cursorHeaps {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/native=%v", name, native), func(t *testing.T) {
				t.Parallel()
				c := c
				runCursorsAgain(t, newTestRuntime(t, Config{test: &c}.withNative(native)), 10)
			})
		}
	}
}

// A loop that ran to its end gives its cursor to the next, by the native handlers
// and by Go's: a loop in a loop then makes one for all its turns, not one a turn.
func TestLoopEndReleasesItsCursor(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}}}.withNative(native))
		var last *iterObject
		made := 0
		if err := r.SetProp(Obj(r.Global()), r.Intern("look"), r.NewFunction("look", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			if r.ofLast != last {
				last = r.ofLast
				made++
			}
			return Undefined, nil
		})); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(compileForTest(t, `const a = [1, 2, 3], b = []; b.length = 100; b.fill(1);
			for (const x of b) for (const y of a) look()`)); err != nil {
			t.Fatal(err)
		}
		// A few, as a collection, Go's too, lets the last go.
		if made == 0 || made > 20 {
			countErrorf(t, "native=%v: 100 loops one after another had %d cursors, want one or a few", native, made)
		}
	}
}

// In a heap that poisons, a cursor read after its release stops the run: every
// other one is written over as the next loop starts, and what steps, closes or
// drains it finds that.
func TestCursorReadAfterReleasePanics(t *testing.T) {
	t.Parallel()
	for name, read := range map[string]func(r *Runtime, cursor Value) error{
		"step":  func(r *Runtime, c Value) error { _, _, err := r.iterNext(c); return err },
		"rest":  func(r *Runtime, c Value) error { _, err := r.iterRest(c); return err },
		"close": func(r *Runtime, c Value) error { return r.iterCloseNormal(c) },
	} {
		r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true}}})
		a := r.newArrayFrom([]Value{Int(1)})
		sc := r.heap.OpenHandleScope()
		r.heap.PinValue(Obj(a).HeapValue())
		stopped := 0
		for range 4 {
			c, err := r.startForOf(Obj(a))
			if err != nil {
				t.Fatal(err)
			}
			r.heap.PinValue(c.HeapValue())
			r.loopEnded(c)
			next, err := r.startForOf(Obj(a))
			if err != nil {
				t.Fatal(err)
			}
			r.heap.PinValue(next.HeapValue())
			func() {
				defer func() {
					if recover() != nil {
						stopped++
					}
				}()
				if err := read(r, c); err != nil {
					t.Error(err)
				}
			}()
		}
		r.heap.CloseHandleScope(sc)
		if stopped == 0 {
			t.Errorf("%s: no read of a cursor given back was found", name)
		}
	}
}

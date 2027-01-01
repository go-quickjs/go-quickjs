package vm

import (
	"fmt"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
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

// genCursorsAgain is cursorsAgain with generators in the arrays' place: the last
// cursor over one is given to the next loop as well.
const genCursorsAgain = `(() => {
	function* of(...a) { for (const x of a) yield x }
	function* two(a, b) { yield a; yield b }
	function* none() { }
	const loops = (n) => { let s = 0; for (const x of two(n, n + 1)) for (const y of of(x)) s += y; return s };
	const cases = {
		nested() { let s = ''; for (const x of two(1, 2)) { for (const y of two(x, 3)) for (const z of of(y)) s += z; s += '|' } return s },
		empty() { let s = ''; for (const x of two(1, 2)) { for (const y of none()) s += 'no'; for (const y of of()) s += 'no'; s += x } return s },
		// One generator stepped by two loops, and a done one looped over again.
		shared() { const g = of(1, 2, 3, 4, 5); let s = ''; for (const x of g) { s += x; if (x === 2) for (const y of g) { s += '/' + y; for (const z of g) s += '*' + z } } for (const y of g) s += 'no'; for (const y of two(6, 7)) s += y; return s },
		mixed() { let s = ''; for (const x of [1, 2]) for (const y of two(x, 3)) for (const z of [y, 4]) for (const w of of(z)) s += w; for (const m of new Set([1, 2])) for (const y of two(m, m)) s += y; return s },
		// Patterns, short, past the end, with a rest, and loops between their steps.
		patterns() { const [a, b = loops(1), ...c] = two(1, undefined), [d, e = loops(2), f = loops(3), ...g] = of(7), [] = of(1), [h] = two(8, 9); return [a, b, c.length, d, e, f, g.length, h].join() },
		inner() { let s = ''; for (const [a, [b, c = loops(b)], ...d] of of(two(1, of(2)), of(3, two(4, 5), 6, 7))) { s += [a, b, c, d.join('+')].join() + ';'; for (const y of of(a)) s += y } return s },
		spread() { let s = ''; for (const x of two(1, 2)) { s += [...two(x, 9), ...of(x)].join('') + Math.max(...of(x, 5)); for (const y of of(x)) s += y } return s },
		// Loops left by a break, a continue, a return and a throw, the generator with something to do as it is closed.
		left() {
			let s = '';
			function* g(n) { try { yield n; yield n + 1 } finally { for (const x of two(n, 0)) s += '.' + x } }
			for (const x of g(1)) { for (const y of g(5)) { s += y; break } s += x }
			outer: for (const x of g(2)) for (const y of g(7)) { s += y; continue outer }
			const f = () => { for (const x of g(3)) for (const y of g(x)) return y };
			s += f();
			try { for (const x of g(4)) for (const y of g(8)) throw y } catch (e) { s += '!' + e; for (const z of two(e, e)) s += z }
			for (const x of g(6)) for (const y of of(x)) s += y;
			return s;
		},
		// A body that throws, one that loops as it is stepped, and one that a loop inside it resumes.
		bodies() {
			let s = '';
			function* bad(n) { for (const x of two(n, n)) yield x; throw 'b' + n }
			function* deep(n) { if (n) for (const x of deep(n - 1)) { yield x; for (const y of two(n, x)) s += y } else yield* two(0, 1) }
			for (const x of of(1, 2)) try { for (const y of bad(x)) s += y } catch (e) { s += e; for (const y of of(x)) s += y }
			for (const x of deep(3)) { s += '<' + x; for (const y of of(x)) s += y + '>' }
			let it; function* self() { yield 1; try { for (const x of it) s += x } catch (e) { s += e.name } yield 2 }
			it = self(); for (const x of it) { s += x; for (const y of of(x)) s += y }
			return s;
		},
		delegate() {
			let s = '';
			function* g(n) { const r = yield* h(n); for (const x of two(r, n)) yield x; yield* of(n, n) }
			function* h(n) { for (const x of of(n, 5)) yield x; return 7 }
			for (const x of g(1)) { s += x; for (const y of g(2)) { s += y; if (y === 7) break } }
			const it = g(3); it.next(); for (const y of of(8, 9)) s += y + it.next().value; it.return(); for (const y of of(1)) s += y;
			try { const j = g(4); j.next(); j.throw('t') } catch (e) { s += e } for (const y of two(1, 2)) s += y;
			return s;
		},
		// A yield*'s cursor, which no throw closes, and after it a loop's, which one does.
		after() {
			let s = '';
			function* h(n) { try { yield n; yield n + 1 } finally { s += '.' + n } }
			function* bad() { yield 1; throw 'b' }
			function* d(g) { try { yield* g } catch (e) { s += 'c' + e } yield 'd' }
			const go = (how) => { try { for (const x of h(5)) { s += x; if (how) throw how; break } } catch (e) { s += e } const [p] = h(7); s += p };
			for (const step of [j => j.throw('t'), j => j.return(), j => j.next(), j => { j.next(); j.next() }]) for (const g of [() => h(1), bad]) {
				const j = d(g()); j.next(); try { step(j) } catch (e) { s += '!' + e } go('x'); go();
			}
			return s;
		},
		// A break and a throw that leave the generator in a loop of its own, which goes on when others have run.
		resumed() {
			let s = '';
			function* g(n) { try { yield n; yield n + 1 } finally { for (const x of two(n * 10, n * 10 + 1)) { s += '<'; yield x; for (const y of of(x)) s += y } s += '>' } }
			for (const how of [0, 1]) {
				const a = g(1), b = g(2);
				try { for (const x of a) for (const y of b) { s += x + '' + y; if (how) throw 't'; break } } catch (e) { s += e }
				for (const x of two(3, 4)) for (const y of of(x)) s += y + ':' + a.next().value + b.next().value;
				for (const x of a) s += 'no'; for (const x of two(5, 6)) s += x;
			}
			return s;
		},
		// Generators held in the middle of a loop of theirs and gone on with after others ran.
		held() {
			const its = [], hold = (...a) => { const it = (function* () { for (const x of of(...a)) yield x })(); its.push(it); return it.next().value };
			let s = ''; for (const x of two(1, 2)) { s += hold(x, 5, 6); for (const y of of(x)) s += y + hold(7, 8) }
			s += ':'; for (const it of its) for (const x of it) s += x + ','; return s;
		},
		// next, return and the iterator method replaced, on the object, on the prototype and in the middle.
		replaced() {
			const G = Object.getPrototypeOf(two.prototype), next = G.next; let s = '';
			const own = two(1, 2); own.next = function () { s += 'n'; return next.call(this) };
			for (const x of two(3, 4)) for (const y of of(x)) s += y; for (const x of own) s += x;
			two.prototype[Symbol.iterator] = function () { return [8, 9][Symbol.iterator]() }; for (const x of two(1, 2)) s += x; delete two.prototype[Symbol.iterator];
			let n = 0; for (const x of two(1, 2)) { s += x; if (!n++) G.next = function () { s += 'N'; return next.call(this) }; for (const y of two(5, 6)) s += y } G.next = next;
			for (const x of two(1, 2)) for (const y of of(x)) s += y; return s;
		},
		closures() { const fs = []; for (const x of two(1, 2)) for (const y of two(x, x + 1)) fs.push(() => x * 10 + y); let s = ''; for (const f of of(...fs)) s += f(); return s },
	};
	let s = '';
	for (const k of Object.keys(cases)) s += k + ' ' + cases[k]() + '\n';
	return s;
})()`

// genCursorsAgainWant is what each case of genCursorsAgain gives, as V8 gives it.
const genCursorsAgainWant = `nested 13|23|
empty 12
shared 12/3*4*567
mixed 143424341122
patterns 1,3,0,7,5,7,0,8
inner 1,2,5,;13,4,5,6+7;3
spread 1915129252
left 5.5.015.5.02.1.07.7.07.7.0.2.03.8.0.4.0!88867.6.0
bodies 11b1122b22<00>302010<11>31211111TypeError22
delegate 12575257725712571257125713161t12
after .1ct5.5x.775.5.77ct5.5x.775.5.77.15.5x.775.5.775.5x.775.5.775.5x.775.5.77cb5.5x.775.5.77.15.5x.775.5.77cb5.5x.775.5.77
resumed 12<20<221<10<11>3:undefinedundefined4:undefinedundefined5612<<t3:11214:undefinedundefined56
held 1829:5,6,8,5,6,8,
replaced 34n1n2n891N5N6N2N5N6N12
closures 11122223
`

// endedPatterns is patterns that go on past the end of what they take from, an
// array, a Map, a Set, a generator or an iterator of a script's, all at one
// site, with loops over each of these begun in their defaults, held in the
// middle by generators, and gone on with once the pattern is done: the pattern
// reads its own cursor, ended, to its last element or its rest, and none of the
// loops'.
const endedPatterns = `(() => {
	const map = new Map([[0, 10], [1, 20], [2, 30]]);
	function* overMap() { for (const x of map) yield x[1] }
	function* overArray() { for (const x of [11, 21, 31]) yield x }
	function* overSet() { for (const x of new Set([12, 22, 32])) yield x }
	function* overGen() { for (const x of overArray()) yield x + 2 }
	const walks = [overMap, overArray, overSet, overGen];
	let turn = 0, held = [];
	const hold = () => { const it = walks[turn++ % 4](); held.push(it); return it.next().value };
	const script = (n) => ({ [Symbol.iterator]() { let i = 0; return { next: () => ({ value: i, done: i++ >= n }) } } });
	const sources = {
		array: (n) => [0, 1, 2].slice(0, n),
		map: (n) => new Map([[0, 0], [1, 1], [2, 2]].slice(0, n)),
		set: (n) => new Set([0, 1, 2].slice(0, n)),
		keys: (n) => new Map([[0, 0], [1, 1], [2, 2]].slice(0, n)).keys(),
		gen: function* (n) { for (let i = 0; i < n; i++) yield i },
		script,
	};
	const patterns = {
		plain(src) { const [a = 5, b = hold(), c = 'c', d = hold(), e = 'e'] = src; return [a, b, c, d, e] },
		rest(src) { const [a = 5, b = hold(), c = 'c', ...z] = src; return [a, b, c, z.length] },
		early(src) { const [a = hold(), ...z] = src; return [a, z.length, z.join('+')] },
		assigned(src) { const o = {}; [o.a = hold(), o.b, o.c = hold(), ...o.d] = src; return [o.a, o.b, o.c, o.d.length] },
		param: (src) => (([a, b = hold(), c = hold(), d = 'd']) => [a, b, c, d])(src),
	};
	let s = '';
	for (const name in patterns) for (const n of [0, 1, 2]) {
		s += name + ' ' + n + ':';
		for (const kind in sources) {
			turn = n;
			s += ' ' + patterns[name](sources[kind](n)).join() + '|' + held.map(it => [...it].join()).join('/');
			held = [];
		}
		s += '\n';
	}
	return s;
})()`

// endedPatternsWant is what endedPatterns gives, as V8 gives it.
const endedPatternsWant = `plain 0: 5,10,c,11,e|20,30/21,31 5,10,c,11,e|20,30/21,31 5,10,c,11,e|20,30/21,31 5,10,c,11,e|20,30/21,31 5,10,c,11,e|20,30/21,31 5,10,c,11,e|20,30/21,31
plain 1: 0,11,c,12,e|21,31/22,32 0,0,11,c,12,e|21,31/22,32 0,11,c,12,e|21,31/22,32 0,11,c,12,e|21,31/22,32 0,11,c,12,e|21,31/22,32 0,11,c,12,e|21,31/22,32
plain 2: 0,1,c,12,e|22,32 0,0,1,1,c,12,e|22,32 0,1,c,12,e|22,32 0,1,c,12,e|22,32 0,1,c,12,e|22,32 0,1,c,12,e|22,32
rest 0: 5,10,c,0|20,30 5,10,c,0|20,30 5,10,c,0|20,30 5,10,c,0|20,30 5,10,c,0|20,30 5,10,c,0|20,30
rest 1: 0,11,c,0|21,31 0,0,11,c,0|21,31 0,11,c,0|21,31 0,11,c,0|21,31 0,11,c,0|21,31 0,11,c,0|21,31
rest 2: 0,1,c,0| 0,0,1,1,c,0| 0,1,c,0| 0,1,c,0| 0,1,c,0| 0,1,c,0|
early 0: 10,0,|20,30 10,0,|20,30 10,0,|20,30 10,0,|20,30 10,0,|20,30 10,0,|20,30
early 1: 0,0,| 0,0,0,| 0,0,| 0,0,| 0,0,| 0,0,|
early 2: 0,1,1| 0,0,1,1,1| 0,1,1| 0,1,1| 0,1,1| 0,1,1|
assigned 0: 10,,11,0|20,30/21,31 10,,11,0|20,30/21,31 10,,11,0|20,30/21,31 10,,11,0|20,30/21,31 10,,11,0|20,30/21,31 10,,11,0|20,30/21,31
assigned 1: 0,,11,0|21,31 0,0,,11,0|21,31 0,,11,0|21,31 0,,11,0|21,31 0,,11,0|21,31 0,,11,0|21,31
assigned 2: 0,1,12,0|22,32 0,0,1,1,12,0|22,32 0,1,12,0|22,32 0,1,12,0|22,32 0,1,12,0|22,32 0,1,12,0|22,32
param 0: ,10,11,d|20,30/21,31 ,10,11,d|20,30/21,31 ,10,11,d|20,30/21,31 ,10,11,d|20,30/21,31 ,10,11,d|20,30/21,31 ,10,11,d|20,30/21,31
param 1: 0,11,12,d|21,31/22,32 0,0,11,12,d|21,31/22,32 0,11,12,d|21,31/22,32 0,11,12,d|21,31/22,32 0,11,12,d|21,31/22,32 0,11,12,d|21,31/22,32
param 2: 0,1,12,d|22,32 0,0,1,1,12,d|22,32 0,1,12,d|22,32 0,1,12,d|22,32 0,1,12,d|22,32 0,1,12,d|22,32
`

// runCursorsAgain runs cursorsAgain and genCursorsAgain so many times over in r.
func runCursorsAgain(t *testing.T, r *Runtime, rounds int) {
	t.Helper()
	runCursorPrograms(t, r, rounds, [2]string{cursorsAgain, cursorsAgainWant}, [2]string{genCursorsAgain, genCursorsAgainWant})
}

// runEndedPatterns runs endedPatterns so many times over in r.
func runEndedPatterns(t *testing.T, r *Runtime, rounds int) {
	t.Helper()
	runCursorPrograms(t, r, rounds, [2]string{endedPatterns, endedPatternsWant})
}

// runCursorPrograms runs each of programs, a source and what it gives, so many
// times over in r.
func runCursorPrograms(t *testing.T, r *Runtime, rounds int, programs ...[2]string) {
	t.Helper()
	for _, c := range programs {
		prog := compileForTest(t, c[0])
		for round := range rounds {
			v, err := r.Run(prog)
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != c[1] {
				t.Fatalf("round %d gives\n%swant\n%s", round, got, c[1])
			}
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

// A cursor over an array or a generator is given to the next loop or pattern once
// its own reads it no more, and not before: every program gives what it gives with
// a cursor of its own for each.
func TestCursorTakenAgain(t *testing.T) {
	t.Parallel()
	for name, c := range cursorHeaps {
		for _, native := range nativeModes {
			t.Run(fmt.Sprintf("%s/native=%v", name, native), func(t *testing.T) {
				t.Parallel()
				c := c
				r := newTestRuntime(t, Config{test: &c}.withNative(native))
				runCursorsAgain(t, r, 10)
				runEndedPatterns(t, r, 10)
			})
		}
	}
}

// A loop that ran to its end gives its cursor to the next, by the native handlers
// and by Go's: a loop in a loop then makes one for all its turns, not one a turn.
func TestLoopEndReleasesItsCursor(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, src string
		last      func(r *Runtime) *iterObject
	}{
		{"arrays", `for (const x of b) for (const y of a) look()`, func(r *Runtime) *iterObject { return r.ofLast }},
		{"generators", `for (const x of b) for (const y of g(x)) look()`, func(r *Runtime) *iterObject { return r.genLast }},
		{"generators' patterns", `for (const x of b) { const [y] = g(x); look() }`, func(r *Runtime) *iterObject { return r.genLast }},
	} {
		for _, native := range nativeModes {
			r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}}}.withNative(native))
			var last *iterObject
			made := 0
			if err := r.SetProp(Obj(r.Global()), r.Intern("look"), r.NewFunction("look", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
				if io := c.last(r); io != last {
					last = io
					made++
				}
				return Undefined, nil
			})); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Run(compileForTest(t, `const a = [1, 2, 3], b = []; b.length = 100; b.fill(1);
				function* g(x) { yield x; yield x }
				`+c.src)); err != nil {
				t.Fatal(err)
			}
			// A few, as a collection, Go's too, lets the last go.
			if made == 0 || made > 20 {
				countErrorf(t, "%s, native=%v: 100 loops one after another had %d cursors, want one or a few", c.name, native, made)
			}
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
		"close": func(r *Runtime, c Value) error { return r.iterCloseNormal(c, r.cursorOf(c)) },
	} {
		for _, src := range []string{`[1]`, `(function* () { yield 1 })()`} {
			r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true}}})
			sc := r.heap.OpenHandleScope()
			over, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			r.heap.PinValue(over.HeapValue())
			stopped := 0
			for range 4 {
				c, err := r.startForOf(over)
				if err != nil {
					t.Fatal(err)
				}
				r.heap.PinValue(c.HeapValue())
				r.loopEnded(c)
				next, err := r.startForOf(over)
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
				t.Errorf("%s of %s: no read of a cursor given back was found", name, src)
			}
		}
	}
}

// TestGoneCursorStepped has the instructions that step a cursor -- iter_next, and
// iter_resume of a yield* -- given one that was handed back and written over
// (cursorGone): each looks the cursor up in place (iterCursor), and still finds
// the read, as cursorOf does. A cursor whose loop goes on is stepped.
func TestGoneCursorStepped(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	if _, err := r.Run(compileForTest(t, `
		function loop(x) { for (const v of x) v }
		function* delegate(x) { yield* x }
		function* numbers() { yield 1; yield 2 }
		loop([1]); [...delegate([1])]`)); err != nil {
		t.Fatal(err)
	}
	step := func(name string, op bytecode.ROp, gone bool) (stepped Value, panicked any) {
		cl := r.objFn(globalObject(r, name)).closure
		pc := slices.IndexFunc(cl.reg.rc.Code, func(w bytecode.RInstr) bool { return w.Op() == op })
		if pc < 0 {
			t.Fatalf("%s has no %v", name, op)
		}
		x, err := r.Run(compileForTest(t, "numbers()"))
		if err != nil {
			t.Fatal(err)
		}
		cur, err := r.startForOf(x)
		if err != nil {
			t.Fatal(err)
		}
		if gone {
			r.cursorOf(cur).idx = goneCursor
		}
		w := regAt(cl.reg.code, pc)
		regs := new([1 << 16]Value)
		regs[w.B()] = cur
		f := r.pushFrame()
		defer func() { r.frameDepth--; panicked = recover() }()
		f.cl, f.this, f.base = cl, Undefined, r.stackTop
		k := &regKept{pc: pc + 1}
		if op == bytecode.RIterNext {
			err = r.regIterNext(f, cl.reg, k, regs)
		} else {
			regs[w.C()], regs[w.C()+1] = Undefined, Int(int(resumeNext))
			err = r.regIterResume(f, cl.reg, k, w, regs)
			if sig, ok := err.(*suspendSignal); ok {
				return sig.value, nil
			}
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return regs[w.A()], nil
	}
	for _, c := range []struct {
		name string
		op   bytecode.ROp
	}{{"loop", bytecode.RIterNext}, {"delegate", bytecode.RIterResume}} {
		if v, p := step(c.name, c.op, false); p != nil || !v.IsNumber() || v.Number() != 1 {
			t.Errorf("%s: a cursor stepped gives %v, panic %v; want 1", c.name, v, p)
		}
		if _, p := step(c.name, c.op, true); p == nil {
			t.Errorf("%s: a step of a cursor given back is not found", c.name)
		}
	}
}

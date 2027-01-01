package vm

import "testing"

// TestSpreadHoles spreads arrays with holes, which read as undefined, as
// the iteration reads them: through the prototypes, where one has an
// element, and by whatever iterates the array.
func TestSpreadHoles(t *testing.T) {
	t.Parallel()
	const src = `
		const values = Array.prototype[Symbol.iterator], it = Object.getPrototypeOf([][Symbol.iterator]()), next = it.next
		const show = a => a.length + ':' + a.map((x, i) => i in a ? String(x) : '-') + ':' + Object.keys(a)
		const count = (...xs) => xs.length + ':' + xs.map(String) + ':' + Object.keys(xs)
		const holes = [1, , 3, , ], none = new Array(3), named = [, 2], sparse = [1]
		named.k = 5
		sparse[90000] = 2; sparse.length = 3
		class Own extends Array {}
		const own = Own.from([1, 2]); delete own[0]
		const other = Object.setPrototypeOf([1, , 3], ['p', 'q', 'r'])
		const all = [holes, none, named, sparse, own, other]
		function run() {
			const out = []
			for (const a of all) {
				try { out.push(show([...a]), show([0, ...a, 9]), count(...a), count(0, ...a), show([...a, ...a])) } catch (e) { out.push(e.name) }
			}
			return out.join(' ')
		}
		const rounds = []
		function round(before, after) { before(); rounds.push(run()); after() }
		const nothing = () => {}
		round(nothing, nothing)
		round(() => { Array.prototype[1] = 'P' }, () => { delete Array.prototype[1] })
		round(() => { Object.defineProperty(Object.prototype, 0, { configurable: true, get() { return 'l' + this.length },
			set(v) { Object.defineProperty(this, 0, { configurable: true, enumerable: true, writable: true, value: v }) } }) }, () => { delete Object.prototype[0] })
		round(() => { it.next = function () { const s = next.call(this); return s.done ? s : { done: false, value: s.value + '!' } } }, () => { it.next = next })
		round(() => { Array.prototype[Symbol.iterator] = function* () { yield this.length } }, () => { Array.prototype[Symbol.iterator] = values })
		round(nothing, nothing)
		rounds[0] === rounds[5] ? rounds.slice(0, 5).join('\n') : 'the last round differs: ' + rounds[5]
	`
	const want = `4:1,undefined,3,undefined:0,1,2,3 6:0,1,undefined,3,undefined,9:0,1,2,3,4,5 4:1,undefined,3,undefined:0,1,2,3 5:0,1,undefined,3,undefined:0,1,2,3,4 8:1,undefined,3,undefined,1,undefined,3,undefined:0,1,2,3,4,5,6,7 3:undefined,undefined,undefined:0,1,2 5:0,undefined,undefined,undefined,9:0,1,2,3,4 3:undefined,undefined,undefined:0,1,2 4:0,undefined,undefined,undefined:0,1,2,3 6:undefined,undefined,undefined,undefined,undefined,undefined:0,1,2,3,4,5 2:undefined,2:0,1 4:0,undefined,2,9:0,1,2,3 2:undefined,2:0,1 3:0,undefined,2:0,1,2 4:undefined,2,undefined,2:0,1,2,3 3:1,undefined,undefined:0,1,2 5:0,1,undefined,undefined,9:0,1,2,3,4 3:1,undefined,undefined:0,1,2 4:0,1,undefined,undefined:0,1,2,3 6:1,undefined,undefined,1,undefined,undefined:0,1,2,3,4,5 2:undefined,2:0,1 4:0,undefined,2,9:0,1,2,3 2:undefined,2:0,1 3:0,undefined,2:0,1,2 4:undefined,2,undefined,2:0,1,2,3 3:1,q,3:0,1,2 5:0,1,q,3,9:0,1,2,3,4 3:1,q,3:0,1,2 4:0,1,q,3:0,1,2,3 6:1,q,3,1,q,3:0,1,2,3,4,5
4:1,P,3,undefined:0,1,2,3 6:0,1,P,3,undefined,9:0,1,2,3,4,5 4:1,P,3,undefined:0,1,2,3 5:0,1,P,3,undefined:0,1,2,3,4 8:1,P,3,undefined,1,P,3,undefined:0,1,2,3,4,5,6,7 3:undefined,P,undefined:0,1,2 5:0,undefined,P,undefined,9:0,1,2,3,4 3:undefined,P,undefined:0,1,2 4:0,undefined,P,undefined:0,1,2,3 6:undefined,P,undefined,undefined,P,undefined:0,1,2,3,4,5 2:undefined,2:0,1 4:0,undefined,2,9:0,1,2,3 2:undefined,2:0,1 3:0,undefined,2:0,1,2 4:undefined,2,undefined,2:0,1,2,3 3:1,P,undefined:0,1,2 5:0,1,P,undefined,9:0,1,2,3,4 3:1,P,undefined:0,1,2 4:0,1,P,undefined:0,1,2,3 6:1,P,undefined,1,P,undefined:0,1,2,3,4,5 2:undefined,2:0,1 4:0,undefined,2,9:0,1,2,3 2:undefined,2:0,1 3:0,undefined,2:0,1,2 4:undefined,2,undefined,2:0,1,2,3 3:1,q,3:0,1,2 5:0,1,q,3,9:0,1,2,3,4 3:1,q,3:0,1,2 4:0,1,q,3:0,1,2,3 6:1,q,3,1,q,3:0,1,2,3,4,5
4:1,undefined,3,undefined:0,1,2,3 6:0,1,undefined,3,undefined,9:0,1,2,3,4,5 4:1,undefined,3,undefined:0,1,2,3 5:0,1,undefined,3,undefined:0,1,2,3,4 8:1,undefined,3,undefined,1,undefined,3,undefined:0,1,2,3,4,5,6,7 3:l3,undefined,undefined:0,1,2 5:0,l3,undefined,undefined,9:0,1,2,3,4 3:l3,undefined,undefined:0,1,2 4:0,l3,undefined,undefined:0,1,2,3 6:l3,undefined,undefined,l3,undefined,undefined:0,1,2,3,4,5 2:l2,2:0,1 4:0,l2,2,9:0,1,2,3 2:l2,2:0,1 3:0,l2,2:0,1,2 4:l2,2,l2,2:0,1,2,3 3:1,undefined,undefined:0,1,2 5:0,1,undefined,undefined,9:0,1,2,3,4 3:1,undefined,undefined:0,1,2 4:0,1,undefined,undefined:0,1,2,3 6:1,undefined,undefined,1,undefined,undefined:0,1,2,3,4,5 2:l2,2:0,1 4:0,l2,2,9:0,1,2,3 2:l2,2:0,1 3:0,l2,2:0,1,2 4:l2,2,l2,2:0,1,2,3 3:1,q,3:0,1,2 5:0,1,q,3,9:0,1,2,3,4 3:1,q,3:0,1,2 4:0,1,q,3:0,1,2,3 6:1,q,3,1,q,3:0,1,2,3,4,5
6:1,,,,,3,,,!:0,1,2,3,4,5 8:0,1,,,,,3,,,!,9:0,1,2,3,4,5,6,7 6:1,,,,,3,,,!:0,1,2,3,4,5 7:0,1,,,,,3,,,!:0,1,2,3,4,5,6 12:1,,,,,3,,,!,1,,,,,3,,,!:0,1,2,3,4,5,6,7,8,9,10,11 3:,,,,!:0,1,2 5:0,,,,,!,9:0,1,2,3,4 3:,,,,!:0,1,2 4:0,,,,,!:0,1,2,3 6:,,,,!,,,,,!:0,1,2,3,4,5 3:,,2,!:0,1,2 5:0,,,2,!,9:0,1,2,3,4 3:,,2,!:0,1,2 4:0,,,2,!:0,1,2,3 6:,,2,!,,,2,!:0,1,2,3,4,5 4:1,,,,,!:0,1,2,3 6:0,1,,,,,!,9:0,1,2,3,4,5 4:1,,,,,!:0,1,2,3 5:0,1,,,,,!:0,1,2,3,4 8:1,,,,,!,1,,,,,!:0,1,2,3,4,5,6,7 3:,,2,!:0,1,2 5:0,,,2,!,9:0,1,2,3,4 3:,,2,!:0,1,2 4:0,,,2,!:0,1,2,3 6:,,2,!,,,2,!:0,1,2,3,4,5 6:1,,,q,,,3,!:0,1,2,3,4,5 8:0,1,,,q,,,3,!,9:0,1,2,3,4,5,6,7 6:1,,,q,,,3,!:0,1,2,3,4,5 7:0,1,,,q,,,3,!:0,1,2,3,4,5,6 12:1,,,q,,,3,!,1,,,q,,,3,!:0,1,2,3,4,5,6,7,8,9,10,11
TypeError`
	for _, cfg := range []Config{{}, {MemoryLimit: 64 << 20}} {
		r := newTestRuntime(t, cfg)
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != want {
			t.Errorf("%+v: got\n%s\nwant\n%s", cfg, got, want)
		}
	}
}

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestEveryBuiltinAsCallbackCollects: whichever built-in, getter or setter of
// the globals' is a built-in's callback, whatever it is called on, a collection
// that the heap asks for is made at the next call (TestCallbacksCollect). Some are
// applied without a call counted or a frame pushed (mathCall, pureElemOp, the
// native leaves), and nothing of them came to a safepoint: a map by String let go
// of nothing until its end.
func TestEveryBuiltinAsCallbackCollects(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("some 10 s of a CPU")
	}
	const setup = `
		// Those wait, format a text of a locale's, slowly, or move all of a list
		// that grows.
		const skip = /^(Atomics\.(wait|waitAsync|pause)$|Intl|Temporal|Array\.prototype\.unshift)|Locale/
		const list = [], seen = new Set([globalThis])
		;(function walk(o, path) {
			for (const k of Reflect.ownKeys(o)) {
				const d = Reflect.getOwnPropertyDescriptor(o, k), at = path + "." + String(k)
				for (const [what, v] of [["", d.value], ["get ", d.get], ["set ", d.set]]) {
					if (v === null || typeof v !== "object" && typeof v !== "function" || seen.has(v)) continue
					seen.add(v)
					if (typeof v === "function" && !skip.test(at.slice(1))) list.push([what + at.slice(1), v])
					walk(v, at)
				}
			}
			const p = Object.getPrototypeOf(o)
			if (p && !seen.has(p)) { seen.add(p); walk(p, path + ".__proto__") }
		})(globalThis, "")
		const n = 20000
		const values = {
			numbers: Array.from({length: n}, (_, i) => i % 50 + (i + 1) / 2 ** 20), // of a small size, each of a text of its own
			texts: Array.from({length: n}, (_, i) => "text " + i),
			bigints: Array.from({length: n}, (_, i) => 2n ** 70n + BigInt(i)),
			objects: Array.from({length: n}, (_, i) => ({i})),
		}
		const selves = {
			undefined: () => undefined, text: () => "a text, of some length, with commas", number: () => 12345.678,
			array: () => [3, 1, 2, "x", 5], object: () => ({a: 1, b: 2, c: {}}), regexp: () => /t(e)x/g,
			map: () => new Map([[1, 2], [3, 4]]), set: () => new Set([1, 2, 3]), date: () => new Date(1e12),
			bytes: () => new Uint8Array(64), bigint: () => 2n ** 80n, func: () => function f(a, b) { return a },
			buffer: () => new ArrayBuffer(64), error: () => new Error("x"), symbol: () => Symbol("s"),
		}
		// Array.from gives its callback a value and its index, not the list.
		const from = Array.from, slice = Array.prototype.slice, call = Function.prototype.call.bind(Function.prototype.call)
		const kinds = Object.values(values)
		function probe(i, self, vals, m) {
			try { from(call(slice, kinds[vals], 0, m), list[i][1], self()); return true } catch (e) { return false }
		}
		list.length`
	const (
		first = 64
		whole = 8 << 20
	)
	const shards = 8
	for shard := range shards {
		t.Run(fmt.Sprint(shard), func(t *testing.T) {
			t.Parallel()
			// Due a collection each 256 KB.
			r := newTestRuntime(t, Config{test: &testConfig{
				heapChecks: &heap.Checks{Poison: true}, heapSteps: &heap.StepMode{Nursery: callbackNursery >> 10},
			}}.withNative(true))
			if !r.heap.ScansStack() {
				t.Skip("callbacks let go of nothing where the goroutine's stack is not read (KI-118)")
			}
			run := func(src string) (Value, error) {
				v, err := r.Run(compileForTest(t, src))
				if err == nil {
					err = r.runMicrotasks()
				}
				return v, err
			}
			n, err := run(setup)
			if err != nil {
				t.Fatal(err)
			}
			fn, err := run("probe")
			if err != nil {
				t.Fatal(err)
			}
			names, selves := []string{"undefined", "text", "number", "array", "object", "regexp", "map", "set", "date", "bytes", "bigint", "func", "buffer", "error", "symbol"}, map[string]Value{} // the script's selves has them
			for _, self := range names {
				if selves[self], err = run("selves." + self); err != nil {
					t.Fatal(err)
				}
			}
			probe := func(i int, self string, vals int, n uint64) (Value, error) {
				v, err := r.call(fn, Undefined, []Value{Int(i), selves[self], Int(vals), Int(int(n))})
				if err == nil {
					err = r.runMicrotasks()
				}
				return v, err
			}
			asked := 0
			for i := shard; i < int(n.Number()); i += shards {
				numbers, others := 0, 0
				for _, self := range names {
					for vals, kind := range []string{"numbers", "texts", "bigints", "objects"} {
						before := r.heap.TotalAllocatedBytes()
						if numbers == 1 && vals == 0 || others == 1 && vals != 0 {
							continue // enough
						}
						if ok, err := probe(i, self, vals, first); err != nil || ok != True {
							continue // it throws
						}
						each := (r.heap.TotalAllocatedBytes() - before) / first
						// The most at once: two calls' worth, the list of the
						// results as it grows by half, and the list, the Map or the
						// Set it is called on, whose table doubles.
						n := min(20000, whole/max(each, 1))
						most := callWorth + 2*each + 12*n
						switch self {
						case "array":
							most += 12 * n
						case "map", "set":
							most += 32 * n
						}
						if n*each < callbackNursery+3*most/2 {
							continue // it allocates too little to tell
						}
						if vals == 0 {
							numbers++
						} else {
							others++
						}
						r.heap.CollectAll()
						w := watchWaits(r.heap)
						ok, err := probe(i, self, vals, n)
						w.end()
						if err != nil {
							t.Errorf("list[%d] on %s, of %s: %v", i, self, kind, err)
						}
						if err != nil || ok != True {
							continue // it throws, further on
						}
						asked++
						if w.asked == 0 || w.most > most {
							name, _ := run(fmt.Sprintf("list[%d][0]", i))
							t.Errorf("%s on %s, of %s: %d collections asked for, %d KB allocated until one was made, of %d, want at most %d", r.describe(name), self, kind, w.asked, w.most>>10, n*each>>10, most>>10)
						}
					}
				}
			}
			t.Logf("%d functions, %d of their callbacks let go of much", int(n.Number())/shards, asked)
			if asked < 20 {
				t.Errorf("%d callbacks let go of anything much: the test tests little", asked)
			}
		})
	}
}

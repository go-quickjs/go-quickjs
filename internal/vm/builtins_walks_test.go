package vm

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"testing"
)

// testWalksMeetAStop runs each line of walks, a built-in's work over LEN elements, keys
// or words that runs no script. The host stops the script just before it, the calls'
// counter full: over many the work itself finds the stop (tick, countWalk, bigWalked)
// and what follows does not run; over a few it ends, and what follows does, which
// shows that nothing else here looks. What follows " of " in a line is made before, as
// text.
func testWalksMeetAStop(t *testing.T, walks string) { testWalksMeetAStopIn(t, walks, Config{}) }

func testWalksMeetAStopIn(t *testing.T, walks string, cfg Config) {
	t.Helper()
	const setup = `
		var u8 = new Uint8Array(LEN * 9), f32 = new Float32Array(LEN), f64 = new Float64Array(LEN), b64 = new BigUint64Array(LEN),
			sab = new Uint8Array(new SharedArrayBuffer(LEN * 9)), plain = Array(LEN).fill(1),
			hex = "00".repeat(LEN), base64 = "AAAA".repeat(LEN), big = -((1n << BigInt(LEN * 64)) + 5n);
		var sorts = f64.map((x, i) => i * 7919 % 10007), big64 = b64.map((x, i) => BigInt(i * 7919 % 10007));
		var numbers = Array.from({ length: LEN }, (_, i) => i), set = new Set(numbers), map = new Map(numbers.map(i => [i, i]));
		var record = Object.fromEntries(map), hidden = Object.defineProperties({}, Object.fromEntries(numbers.map(i => ["k" + i, { value: i }])));
		var late = Object.defineProperties({ get a() { stop() } }, Object.getOwnPropertyDescriptors(hidden)), promises = numbers.map(i => Promise.resolve(i));
		var done = false;
		function json(n, v) { return "[" + (v + ",").repeat(n) + "0]" }`
	for _, walk := range strings.Split(walks, "\n") {
		t.Run(walk, func(t *testing.T) {
			t.Parallel()
			walk, text, _ := strings.Cut(walk, " of ")
			for _, n := range []string{"8", "8192"} {
				r := newTestRuntime(t, cfg)
				run := func(src string) (Value, error) {
					return r.Run(compileForTest(t, strings.ReplaceAll(src, "LEN", n)))
				}
				if _, err := run(setup + "\nvar text = " + cmp.Or(text, "0")); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				r.SetContext(ctx)
				r.defMethod(r.global, "stop", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
					cancel()
					// A heap that wants a collection has the next call look (fillCalls).
					rt.GC()
					rt.fillCalls(interruptCheckInterval)
					return Undefined, nil
				})
				before := "stop();"
				if strings.Contains(walk, "late") {
					before = "" // it stops the script itself, at its first element
				}
				_, err := run(before + walk + "\ndone = true")
				if n == "8" && err != nil {
					t.Errorf("a short walk: %v", err)
				}
				if n != "8" && !errors.Is(err, context.Canceled) {
					t.Errorf("a long walk is not stopped: %v", err)
				}
				r.ClearStop()
				r.SetContext(context.Background())
				if v, err := run("done"); err != nil || v != Bool(n == "8") {
					t.Errorf("%s elements: what follows the walk has run: %v, %v", n, v == True, err)
				}
			}
		})
	}
}

// A method of a typed array that goes over its elements by itself meets a host's stop.
func TestTypedArrayWalksMeetAStop(t *testing.T) {
	t.Parallel()
	testWalksMeetAStop(t, `u8.indexOf(1)
b64.indexOf(1n)
u8.includes(1)
b64.includes(1n)
f64.includes(NaN)
u8.lastIndexOf(1)
b64.lastIndexOf(1n)
u8.fill(1)
sab.fill(1)
u8.reverse()
u8.slice()
sab.slice()
new Uint8Array(u8)
new Float64Array(u8)
u8.set(u8)
f32.set(f64)
f64.set(new Float32Array(f64.buffer, 0, LEN))
u8.with(0, 1)
b64.with(0, 1n)
u8.copyWithin(0, 1)
u8.toReversed()
sorts.toSorted()
sorts.sort()
big64.sort()`)
}

// A combinator over what its resolve and then need not be called for (plainThen) meets a
// host's stop: of an array, or a collection, of plain values or of promises.
func TestPromiseWalksMeetAStop(t *testing.T) {
	t.Parallel()
	for name, native := range map[string]bool{"native": true, "table": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testWalksMeetAStopIn(t, `Promise.all(numbers)
Promise.all(promises)
Promise.all(set)
Promise.all(set.values())
Promise.all(map)
Promise.all(map.keys())
Promise.all(f64)
Promise.allSettled(numbers)
Promise.allSettled(set)
Promise.race(numbers)
Promise.race(promises)
Promise.race(set)
Promise.any(numbers)
Promise.any(map.values())
Promise.allKeyed(record)
Promise.allSettledKeyed(record)
Promise.allKeyed(late)`, Config{}.withNative(native))
		})
	}
}

// A conversion between bytes and text meets a host's stop.
func TestBase64WalksMeetAStop(t *testing.T) {
	t.Parallel()
	testWalksMeetAStop(t, `u8.toBase64()
u8.toHex()
Uint8Array.fromBase64(base64)
Uint8Array.fromHex(hex)
u8.setFromHex(hex)
new Uint8Array(LEN * 3).setFromBase64(base64)`)
}

// JSON of a long text meets a host's stop, whatever the text is made of, and so does
// the text of a few long strings.
func TestJSONWalksMeetAStop(t *testing.T) {
	t.Parallel()
	testWalksMeetAStop(t, `JSON.parse(text) of json(LEN, '"abcdefgh"')
JSON.parse(text) of json(LEN, '1234567890')
JSON.parse(text) of json(LEN, '{"a":1,"b":[]}')
JSON.parse(text) of json(LEN, '{"a":1,"1":[]}')
JSON.parse(text) of '{' + Array.from({ length: LEN }, (_, i) => '"key' + i + '":12345678').join() + '}'
JSON.parse(text) of '{' + Array.from({ length: LEN }, (_, i) => '"' + i + '":1234567890').join() + '}'
JSON.parse(text) of json(8, '"' + "abcdefgh".repeat(LEN) + '"')
JSON.parse(text) of '"' + "\\u00e9".repeat(LEN * 2) + '"'
JSON.stringify(text) of Array(LEN).fill(1.5)
JSON.stringify(text) of Array(LEN).fill({a: 1})
JSON.stringify(text) of Array(16).fill("abcdefgh".repeat(LEN))`)
}

// What goes over an object's keys meets a host's stop.
func TestKeysWalksMeetAStop(t *testing.T) {
	t.Parallel()
	testWalksMeetAStop(t, `Object.keys(u8)
Object.values(u8)
Object.entries(u8)
Object.assign({}, u8)
Object.getOwnPropertyNames(u8)
Object.getOwnPropertyDescriptors(u8)
Reflect.ownKeys(u8)
Object.freeze(plain)
Object.isFrozen(Object.preventExtensions(u8))
;({...u8})
var {a, ...rest} = u8
JSON.stringify(u8)`)
}

// An operation that goes over a long BigInt and makes a short one meets a host's stop.
func TestBigIntWalksMeetAStop(t *testing.T) {
	t.Parallel()
	testWalksMeetAStop(t, `big % 7n
BigInt.asUintN(LEN * 32, big)
BigInt.asIntN(LEN * 32, big)`)
}

// The searches of a view of BigInts compare elements as they lie: what they find is
// what comparing each element with the target would.
func TestTypedArraySearchesOfBigInts(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, `
		const values = [0n, 1n, -1n, 5n, 2n ** 49n, 2n ** 62n, -(2n ** 63n), 2n ** 63n, 2n ** 64n - 1n, 2n ** 64n, 2n ** 64n + 1n, -(2n ** 64n), 2n ** 200n + 5n, 1, "1", undefined, null, NaN];
		const wrong = [];
		for (const View of [BigInt64Array, BigUint64Array]) {
			const list = [1n, 2n ** 63n, 0n, 1n, -1n, 2n ** 49n, 2n ** 62n, 5n, 0n].map(x => View === BigInt64Array ? BigInt.asIntN(64, x) : BigInt.asUintN(64, x));
			const view = new View(new ArrayBuffer(8 * list.length + 8), 8, list.length);
			view.set(list);
			for (const x of values) for (const from of [undefined, 0, 1, 3, 8, 9, -1, -6, -20, Infinity]) {
				const args = from === undefined ? [x] : [x, from];
				for (const m of ["indexOf", "includes", "lastIndexOf"])
					if (view[m](...args) !== list[m](...args)) wrong.push([View.name, m, String(x), from]);
			}
		}
		const buf = new ArrayBuffer(64, { maxByteLength: 64 }), over = new BigInt64Array(buf);
		const shrinking = (at) => (buf.resize(64), { valueOf() { buf.resize(16); return at } });
		wrong.join(";") + "|" + [over.includes(undefined, shrinking(0)), over.includes(undefined), over.includes(3n, shrinking(0)),
			over.indexOf(undefined, shrinking(0)), over.indexOf(0n, shrinking(0)), over.indexOf(0n, shrinking(3)),
			over.lastIndexOf(0n, shrinking(7))].join()`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "|true,false,false,-1,0,-1,1"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

// The searches of a view of numbers compare elements as they lie too, over steps of
// walkStep: what they find is what an array of the same values answers.
func TestTypedArraySearchesOfNumbers(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, `
		const wrong = [], targets = [0, -0, 1, -1, 0.5, 1.5, 127, 128, -128, -129, 255, 256, 32767, 32768, -32768, 65504, 65535, 65536,
			2147483647, 2147483648, -2147483648, 4294967295, 4294967296, 0.1, Math.fround(0.1), 2 ** -24, 2 ** -149, 5e-324, 1e300,
			Infinity, -Infinity, NaN, 1n, "1", true, null, undefined, {}];
		let found = 0;
		const check = (view, x, from) => {
			const list = Array.from(view), args = from === undefined ? [x] : [x, from];
			for (const m of ["indexOf", "includes", "lastIndexOf"]) {
				const got = view[m](...args), want = list[m](...args);
				if (got !== want) wrong.push([view.constructor.name, m, String(x), from, got, want]);
				if (want !== -1 && want !== false) found++;
			}
		};
		for (const View of [Int8Array, Uint8Array, Uint8ClampedArray, Int16Array, Uint16Array, Int32Array, Uint32Array, Float16Array, Float32Array, Float64Array]) {
			const numbers = targets.filter(x => typeof x === "number");
			const list = [7, ...numbers, 7, ...numbers.reverse()], size = View.BYTES_PER_ELEMENT;
			const view = new View(new ArrayBuffer(size * (list.length + 2)), size, list.length);
			view.set(list);
			for (const x of targets) for (const from of [undefined, 1, list.length - 1, list.length, -3, -1000]) check(view, x, from);
			const long = new View(5000).fill(1);
			for (const at of [0, 1023, 1024, 1025, 2048, 4999]) {
				long[at] = 3;
				for (const from of [undefined, at, at + 1, at - 1]) check(long, 3, from);
				long[at] = 1;
			}
			check(long, 3);
		}
		wrong.slice(0, 5).join(";") + "|" + (found > 1000)`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "|true"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

// A stop as an array's elements are moved to be frozen or sealed leaves
// the object as it was, to be used and frozen later.
func TestStoppedFreezeLeavesTheObject(t *testing.T) {
	t.Parallel()
	const look = `[Object.isExtensible(o), Object.isFrozen(o), o.length, o[0], o[1], o[2], 2 in o, o[LEN - 1], o.name, Object.keys(o).length,
		Object.getOwnPropertyNames(o).slice(-2), Object.getOwnPropertyDescriptor(o, 1).writable, JSON.stringify(o).length].join()`
	for _, made := range []string{
		`Array(LEN).fill(1)`,
		`(() => { const a = Array(LEN).fill(1).map((x, i) => "s" + i); delete a[2]; a.name = "n"; return a })()`,
		`(() => { const a = Array(LEN).fill({v: 1}); a[1e6] = 7; return a })()`,
		`(function () { return arguments })(...Array(LEN).fill(2))`,
		`(() => { class A extends Array {}; const a = new A(); for (let i = 0; i < LEN; i++) a.push(i); return a })()`,
	} {
		for _, how := range []string{"freeze", "seal"} {
			t.Run(how+" "+made, func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{})
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				r.defMethod(r.global, "stop", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
					cancel()
					// A heap that wants a collection has the next call look (fillCalls).
					rt.GC()
					rt.fillCalls(interruptCheckInterval)
					return Undefined, nil
				})
				run := func(src string) (string, error) {
					v, err := r.Run(compileForTest(t, strings.ReplaceAll(src, "LEN", "20000")))
					if err != nil {
						return "", err
					}
					return r.strGo(v.String()), nil
				}
				must := func(src string) string {
					s, err := run(src)
					if err != nil {
						t.Fatal(err)
					}
					return s
				}
				must("var o = " + made + "; ''")
				want := must(look)
				r.SetContext(ctx)
				if _, err := run("stop(); Object." + how + "(o); ''"); !errors.Is(err, context.Canceled) {
					t.Fatalf("not stopped: %v", err)
				}
				r.ClearStop()
				r.SetContext(context.Background())
				if got := must(look); got != want {
					t.Errorf("after the stop: %s, was %s", got, want)
				}
				must("Object.preventExtensions({}); o[LEN] = 'more'; o[0] = 'first'; delete o[LEN - 1]; ''")
				r.heap.CollectMajor()
				if got, want := must("Object."+how+"(o); [o[0], o[1], o[LEN], LEN - 1 in o, Object.isExtensible(o), Object.isFrozen(o)].join()"),
					must("[o[0], o[1], 'more', false, false, "+map[string]string{"freeze": "true"}[how]+"].join()"); !strings.HasPrefix(got, strings.TrimSuffix(want, ",")) {
					t.Errorf("done later: %s, want %s", got, want)
				}
			})
		}
	}
}

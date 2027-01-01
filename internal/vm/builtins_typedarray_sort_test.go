package vm

import "testing"

// Views sort by number with nothing made of each element: what comes out is what a
// comparator that does the same gives, over runs that are merged too, NaN last and -0
// before 0.
func TestTypedArraySortsByNumber(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, `
		const wrong = [];
		let seed = 1;
		const random = () => (seed = seed * 16807 % 2147483647) / 2147483647;
		const special = [0, -0, NaN, Infinity, -Infinity, 1, -1, 0.5, -0.5, 5e-324, -5e-324, 1e300, -1e300, 255, 256, 65535, -32768, 2147483648, 4294967295];
		const big = [0n, 1n, -1n, 2n ** 63n - 1n, -(2n ** 63n), 2n ** 63n, 2n ** 64n - 1n, 2n ** 53n + 1n];
		const order = (x, y) => typeof x === "bigint" ? (x < y ? -1 : x > y ? 1 : 0) :
			x !== x ? (y !== y ? 0 : 1) : y !== y ? -1 : x < y ? -1 : x > y ? 1 : x !== 0 ? 0 : (1 / x) - (1 / y) < 0 ? -1 : (1 / x) - (1 / y) > 0 ? 1 : 0;
		for (const View of [Int8Array, Uint8Array, Uint8ClampedArray, Int16Array, Uint16Array, Int32Array, Uint32Array, Float16Array, Float32Array, Float64Array, BigInt64Array, BigUint64Array]) {
			const isBig = View === BigInt64Array || View === BigUint64Array, size = View.BYTES_PER_ELEMENT;
			for (const n of [0, 1, 2, 3, 40, 128, 129, 4096, 4097, 8192, 13000]) for (const how of ["random", "ordered", "turned"]) {
				const view = new View(new ArrayBuffer(size * (n + 2)), size, n);
				for (let i = 0; i < n; i++) {
					const at = how === "random" ? random() : how === "ordered" ? i / n : 1 - i / n;
					view[i] = isBig ? (how === "random" && i % 7 === 0 ? big[i / 7 % big.length] : BigInt(Math.floor((at - 0.5) * 1e15)) * 9000n)
						: how === "random" && i % 7 === 0 ? special[i / 7 % special.length] : (at - 0.5) * 100000;
				}
				const before = Array.from(view), want = Array.from(view).sort(order), sorted = view.toSorted();
				if (!before.every((x, i) => Object.is(x, view[i]))) wrong.push(View.name + " toSorted wrote its receiver");
				if (view.sort() !== view) wrong.push(View.name + " sort gives another");
				for (const [what, got] of [["sort", view], ["toSorted", sorted]])
					if (got.length !== n || !want.every((x, i) => Object.is(x, got[i]))) wrong.push([View.name, what, n, how].join(" "));
				const all = new View(view.buffer);
				if (n !== 0 && (all[0] != 0 || all[n + 1] != 0)) wrong.push(View.name + " past its ends");
			}
		}
		wrong.slice(0, 8).join("; ")`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "" {
		t.Error(got)
	}
}

// A view made or set from another of any kind has what a store of each element has.
func TestTypedArrayConversions(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, `
		const wrong = [], views = [Int8Array, Uint8Array, Uint8ClampedArray, Int16Array, Uint16Array, Int32Array, Uint32Array, Float16Array, Float32Array, Float64Array];
		const numbers = [0, -0, NaN, Infinity, -Infinity, 0.5, 1.5, 2.5, -0.5, 127, 128, -129, 254.5, 255, 255.5, 256, 300, 32768, 65504, 65520, 65536, -65537,
			2147483647, 2147483648, -2147483649, 4294967295, 4294967296, 1e10, 2 ** 53, 1e300, 0.1, 5e-324];
		const same = (a, b) => { const x = new Uint8Array(a.buffer), y = new Uint8Array(b.buffer); return x.length === y.length && x.every((v, i) => v === y[i]) };
		for (const From of views) for (const n of [numbers.length, 1500]) {
			const from = new From(new ArrayBuffer(From.BYTES_PER_ELEMENT * (n + 1)), From.BYTES_PER_ELEMENT, n);
			for (let i = 0; i < n; i++) from[i] = numbers[i % numbers.length];
			for (const To of views) {
				const made = new To(from), set = new To(n + 3), want = new To(n), wantSet = new To(n + 3);
				set.set(from, 2);
				for (let i = 0; i < n; i++) wantSet[i + 2] = want[i] = from[i];
				if (!same(made, want)) wrong.push("new " + To.name + " of " + From.name + " " + n);
				if (!same(set, wantSet)) wrong.push(To.name + " set of " + From.name + " " + n);
				// Over the same buffer, at every overlap of the two.
				for (const [a, b] of [[0, 0], [0, 8], [8, 0], [8, 16], [16, 8], [0, 1024]]) {
					const bytes = new Uint8Array(4096).map((x, i) => i * 31);
					const s = new From(bytes.buffer, a, 64), d = new To(bytes.buffer, b, 64), out = new To(Array.from(s));
					d.set(s);
					if (!Array.from(d).every((x, i) => Object.is(x, out[i]))) wrong.push(To.name + " over " + From.name + " at " + b + " from " + a);
				}
			}
		}
		wrong.slice(0, 8).join("; ")`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "" {
		t.Error(got)
	}
}

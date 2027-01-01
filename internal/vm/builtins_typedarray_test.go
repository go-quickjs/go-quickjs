package vm

import (
	"context"
	"testing"
)

// TestElemTablesAgree pins what the element fast paths derive from elemInfos
// to elemInfos itself: elemShifts gives each type's size as a power of two,
// and setElem tells a BigInt type by its kind's place after elemBigInt64.
// An element type added to one table and not the others fails here.
func TestElemTablesAgree(t *testing.T) {
	t.Parallel()
	for k, info := range elemInfos {
		if info.name == "" {
			continue
		}
		if got := 1 << (elemShifts[k&15] & 7); got != info.size {
			t.Errorf("%s: elemShifts gives %d bytes, elemInfos %d", info.name, got, info.size)
		}
		if big := elemType(k) >= elemBigInt64; big != info.big {
			t.Errorf("%s: kind >= elemBigInt64 is %v, elemInfos.big %v", info.name, big, info.big)
		}
	}
	if len(elemInfos) > len(elemShifts) {
		t.Errorf("%d element types, elemShifts has room for %d", len(elemInfos), len(elemShifts))
	}
}

func TestTypedArrayNumericSourceSnapshot(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const a = [{ valueOf() { a[1] = 99; return 1; } }, 2];
		const log = [new Int16Array(a).join(), new Uint8ClampedArray([2.5, 3.5]).join(),
			new BigInt64Array([-1n, 2n ** 64n]).join(),
			Object.is(new Float64Array([-0])[0], -0)];
		const proto = Object.getPrototypeOf([].values());
		const next = proto.next;
		let reads = 0;
		Object.defineProperty(proto, "next", {get() { reads++; return next; }});
		log.push(new Float32Array([3, 4]).join(), reads);
		log.join("|")
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "1,2|2,4|-1,0|true|3,4|1" {
		t.Fatalf("typed array source: %s", got)
	}
}

func TestTypedArrayFromSnapshotsBeforeConstruction(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		function snapshot(direct) {
			const item = {n: 3}, source = [1, 2, item];
			class View extends Uint16Array {
				constructor(n) {
					super(n);
					source[0] = 100;
				}
			}
			const it = source.values();
			const result = View.from(direct ? source : it, (v, i) => {
				if (i === 0) {
					source[1] = 200;
					source[2] = null;
					item.n = 4;
				}
				return i === 2 ? v.n : v;
			});
			source.push(5);
			return [result instanceof View, result.join(), it.next().done].join("|");
		}
		const rest = [6, 7, 8].values();
		rest.next();
		[snapshot(true), snapshot(false), Uint8Array.from(rest).join()].join("|")
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "true|1,2,4|false|true|1,2,4|true|7,8" {
		t.Fatalf("typed array from snapshot: %s", got)
	}
}

func TestTypedArrayFromChunkOrder(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		function* values() {
			for (let i = 0; i < 131073; i++) yield i;
		}
		const a = Uint32Array.from(values(), (v, i) => v === i ? v + 1 : 0);
		[a.length, a[0], a[65535], a[65536], a[131071], a[131072]].join()
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "131073,1,65536,65537,131072,131073" {
		t.Fatalf("typed array chunk order: %s", got)
	}
}

func TestTypedArrayFromUnmappedSnapshot(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const a = [1, 2];
		class View extends Float64Array {
			constructor(n) { super(n); a[1] = 20; }
		}
		const b = [{valueOf() { b[1] = 40; return 3; }}, 4];
		const c = [{valueOf() { c[1] = 60n; return 5n; }}, 6n];
		const d = [7n, 8n];
		const out = BigUint64Array.from(d);
		d[1] = 80n;
		[View.from(a), Uint8Array.from(b), BigInt64Array.from(c), out].join('|')
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "1,2|3,4|5,6|7,8" {
		t.Fatalf("unmapped typed array snapshots: %s", got)
	}
}

// The iterator consumes six ticks for two elements. With one tick
// left, the constructor can poll the host and needs a private list.
func TestTypedArrayFromUnmappedInterrupt(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	src, err := r.Run(compileForTest(t, `Int32Array.from([0]); [1, 2]`))
	if err != nil {
		t.Fatal(err)
	}
	// A host context can run code when polled.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.SetContext(ctx)
	for _, budget := range []int{6, 7, 8} {
		r.interruptCounter = budget
		list, checked, ok := typedFromList[struct{}](r, src, Obj(r.arrayValuesFn), r.typedArrayCtors[elemInt32], false)
		if budget == 6 {
			if ok || r.interruptCounter != budget {
				t.Fatal("iterator crossed a due interrupt")
			}
			continue
		}
		if !ok || len(list) != 2 || r.interruptCounter != budget-6 {
			t.Fatalf("budget %d: wrong list or charge", budget)
		}
		if (checked == elemInt32) != (budget == 8) {
			t.Fatalf("budget %d: checked kind %d", budget, checked)
		}
		if borrowed := &list[0] == &r.objElems(src.Object())[0]; borrowed != (budget == 8) {
			t.Fatalf("budget %d: borrowed %v", budget, borrowed)
		}
	}
}

// set from a typed array of the same type copies the elements' bytes, as
// if from a copy of the source taken first: views of one buffer that
// overlap either way take what the source held before the copy, and a
// float's NaN keeps its payload, a signalling one too, which reading it as
// a number would have made quiet. Of another type each element is
// converted, and a source too long throws before anything is written.
func TestTypedArraySetSameType(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const log = []
		const f = new Float64Array([1, 2, 3, 4, 5])
		f.set(f.subarray(0, 3), 1)
		log.push(f.join())
		const g = new Int16Array([1, 2, 3, 4, 5])
		g.set(g.subarray(2), 0)
		log.push(g.join())
		const buf = new ArrayBuffer(16), u = new Uint32Array(buf, 4, 2), w = new Uint32Array(buf)
		w.set([10, 20, 30, 40])
		w.set(u, 2)
		log.push(w.join())
		const bits = new Uint8Array([1, 0, 0x80, 0x7f, 1, 0, 0xc0, 0x7f])
		const nan = new Float32Array(bits.buffer), out = new Float32Array(2)
		out.set(nan)
		log.push(new Uint8Array(out.buffer).join())
		const d = new Float64Array(3)
		d.set(new Int8Array([-1, 2]), 1)
		log.push(d.join())
		try { new Uint8Array(2).set(new Uint8Array(3)) } catch (e) { log.push(e.constructor.name) }
		const big = new BigInt64Array(2)
		big.set(new BigInt64Array([-1n, 5n]))
		log.push(big.join())
		log.join('|')`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "1,1,2,3,5|3,4,5,4,5|10,20,20,30|1,0,128,127,1,0,192,127|0,-1,2|RangeError|-1,5"; got != want {
		t.Fatalf("set: %s, want %s", got, want)
	}
}

// A typed source must fit before set checks its content type. Even an
// empty source has a content type. A conversion that changes the width
// must see the original elements wherever the views overlap.
func TestTypedArraySetConversions(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const out = []
		for (const [Dst, Src] of [[Int8Array, BigUint64Array], [BigInt64Array, Uint8Array]]) {
			for (const n of [0, 1, 3]) {
				try { new Dst(2).set(new Src(n)); out.push("accepted") }
				catch (e) { out.push(e.constructor.name) }
			}
		}
		const buf = new ArrayBuffer(32)
		const bytes = new Int8Array(buf, 2, 4), wide = new Int16Array(buf, 2, 4)
		bytes.set([-1, 2, -3, 4])
		wide.set(bytes)
		out.push(wide.join())
		const narrow = new Uint8ClampedArray(buf, 5, 4)
		narrow.set(wide)
		out.push(narrow.join())
		// Narrow toward the start, then expand across both ends.
		wide.set([-1, 2, -3, 4])
		const left = new Int8Array(buf, 0, 4)
		left.set(wide)
		out.push(left.join())
		bytes.set([-4, 3, -2, 1])
		const outer = new Int16Array(buf, 0, 4)
		outer.set(bytes)
		out.push(outer.join())
		const a = new Uint8Array(buf, 0, 5)
		a.set([1, 255, 128, 3, 4])
		new Int8Array(buf, 1, 4).set(a.subarray(0, 4))
		out.push(a.join())
		const big = new BigUint64Array(2)
		big.set(new BigInt64Array([-1n, -2n]))
		out.push(big.join())
		out.join("|")`))
	if err != nil {
		t.Fatal(err)
	}
	const errors = "TypeError|TypeError|RangeError|"
	if got, want := r.strGo(v.String()), errors+errors+"-1,2,-3,4|0,2,0,4|-1,2,-3,4|-4,3,-2,1|1,1,255,128,3|18446744073709551615,18446744073709551614"; got != want {
		t.Fatalf("set: %s, want %s", got, want)
	}
}

// Distinct ArrayBuffers made over host memory can overlap too.
func TestTypedArraySetExternalOverlap(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	b := []byte{1, 2, 3, 4, 0, 0, 0, 0}
	from := &typedArrayData{rt: r, buffer: r.NewArrayBufferOf(b[:4], true, false).Object(), kind: elemUint8, fixedLength: 4}
	to := &typedArrayData{rt: r, buffer: r.NewArrayBufferOf(b, true, false).Object(), kind: elemUint16, fixedLength: 4}
	if err := r.setFromTypedArray(to, 4, 0, from); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		if to.getElem(i).Number() != float64(i+1) {
			t.Fatalf("set changed its own source: %v", b)
		}
	}
}

// A typed array constructed from a view of its own type clones the view's
// bytes, including the payload of a signalling NaN. Neither the prefix nor
// the suffix of the source buffer belongs to the result.
func TestTypedArrayConstructorCopiesView(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const out = []
		for (const [F, U, bits] of [
			[Float16Array, Uint16Array, 0x7c35],
			[Float32Array, Uint32Array, 0x7f800035],
			[Float64Array, BigUint64Array, 0x7ff0000000000035n],
		]) {
			const words = new U(3)
			words[1] = bits
			const src = new F(words.buffer, F.BYTES_PER_ELEMENT, 1)
			const dst = new F(src)
			src[0] = 0
			const copy = new U(dst.buffer)
			out.push(copy.length, copy[0].toString(16))
		}
		for (const [T, S] of [[Uint32Array, BigInt64Array], [BigUint64Array, Float32Array]]) {
			try { new T(new S(0)); out.push("accepted") }
			catch (e) { out.push(e.constructor.name) }
		}
		out.join("|")`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "1|7c35|1|7f800035|1|7ff0000000000035|TypeError|TypeError"; got != want {
		t.Fatalf("typed array copy: %s, want %s", got, want)
	}
}

// A view of a buffer with no length of its own reaches to the buffer's end,
// and one with a length has that. On ppc64 and ppc64le the first was of -1
// elements (golang/go#81842).
func TestTypedArrayOverBufferLength(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const out = new Set()
		for (const A of [Int8Array, Uint8Array, Uint8ClampedArray, Int16Array, Uint16Array, Float16Array,
			Int32Array, Uint32Array, Float32Array, Float64Array, BigInt64Array, BigUint64Array]) {
			const buffer = new ArrayBuffer(48), n = A.BYTES_PER_ELEMENT
			for (const args of [[], [16], [48], [0, 0], [16, 2], [0, 48 / n + 1], [56]]) {
				let got
				try { got = new A(buffer, ...args).length } catch (e) { got = e.constructor.name }
				out.add(args.length < 2 && got >= 0 ? args + ": " + got * n : args.length < 2 || got >= 0 ? args + ": " + got : "past the end: " + got)
			}
		}
		[...out].join("|")`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), ": 48|16: 32|48: 0|0,0: 0|16,2: 2|past the end: RangeError|56: RangeError"; got != want {
		t.Fatalf("lengths of the views: %s, want %s", got, want)
	}
}

// TestTypedArrayPrimitiveStores compares a list stored in one pass with
// individual indexed assignments, including the bytes outside a result
// view supplied by a constructor.
func TestTypedArrayPrimitiveStores(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const numbers = [-Infinity, -1e30, -257.75, -0, 0.5, 1.5, 2.5,
			254.5, 255.5, 65537, 2**32 + 1, 1e40, Infinity, NaN]
		const bigs = [-(2n**80n)-1n, -1n, 0n, 2n**63n, 2n**100n+3n]
		for (const T of [Int8Array, Uint8Array, Uint8ClampedArray, Int16Array,
			Uint16Array, Int32Array, Uint32Array, Float16Array, Float32Array,
			Float64Array, BigInt64Array, BigUint64Array]) {
			const a = T === BigInt64Array || T === BigUint64Array ? bigs : numbers
			const expected = new T(a.length)
			for (let i = 0; i < a.length; i++) expected[i] = a[i]
			const bytes = x => new Uint8Array(x.buffer, x.byteOffset, x.byteLength).join()
			const storage = new T(a.length + 2)
			const guard = typeof a[0] === "bigint" ? 17n : 17
			storage.fill(guard)
			function View(n) { return storage.subarray(1, n + 1) }
			for (const result of [new T(a), T.from(a), T.of(...a),
				T.from.call(View, a), expected.filter(() => true)]) {
				if (bytes(result) !== bytes(expected)) throw Error(T.name)
			}
			if (storage[0] !== guard || storage[a.length + 1] !== guard) throw Error(T.name)
		}
		const dst = new Uint8Array(3)
		const item = {valueOf() { return dst[0] + 1 }}
		Uint8Array.of.call(function () { return dst }, 41, item, 43)
		dst.join()
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "41,42,43" {
		t.Fatalf("conversion observed the wrong prefix: %s", got)
	}
}

func TestTypedArrayDenseSourcePolls(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	src, err := r.Run(compileForTest(t, `Int32Array.from([0]); new Array(8200).fill(42)`))
	if err != nil {
		t.Fatal(err)
	}
	r.SetContext(context.Background())
	method := Obj(r.arrayValuesFn)
	elems := r.objElems(src.Object())
	for _, budget := range []int{3, 4, 17, 18, 19, interruptCheckInterval - 1, interruptCheckInterval} {
		r.interruptCounter = budget
		list, ok := r.denseTypedSource(elemInt32, src, method)
		if !ok || len(list) != len(elems) || &list[0] != &elems[0] {
			t.Fatalf("budget %d: dense source was not borrowed", budget)
		}
		want := interruptCheckInterval - (2*len(elems)+2-budget)%interruptCheckInterval
		if r.interruptCounter != want {
			t.Fatalf("budget %d: have %d ticks, want %d", budget, r.interruptCounter, want)
		}
	}
	// A late conversion leaves the whole walk to the ordinary iterator.
	elems[len(elems)-1] = True
	r.interruptCounter = 17
	if _, ok := r.denseTypedSource(elemInt32, src, method); ok || r.interruptCounter != 17 {
		t.Fatal("charged a list requiring conversion")
	}
	converted, err := r.constructTypedArray(elemInt32, r.typedArrayProtoFor(elemInt32), []Value{src})
	if err != nil {
		t.Fatal(err)
	}
	dst := r.objData(converted.Object()).(*typedArrayData)
	if got := dst.getElem(len(elems) - 1); !got.StrictEquals(Int(1)) {
		t.Fatalf("last element: %v", got)
	}

	elems[len(elems)-1] = Int(42)
	done := make(chan struct{})
	close(done)
	r.SetAbort(done)
	r.interruptCounter = 17
	if _, err := r.constructTypedArray(elemInt32, r.typedArrayProtoFor(elemInt32), []Value{src}); err != context.Canceled {
		t.Fatalf("poll in dense source: got %v, want cancellation", err)
	}
}

func TestTypedArrayFromIterableStore(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		function* numbers(n) {
			for (let i = 0; i < n; i++) yield i + 0.5;
		}
		const a = Float64Array.from(numbers(3));
		const b = new Uint32Array(65539).fill(99);
		function View(n) { return b.subarray(1, n + 1); }
		const c = Uint32Array.from.call(View, numbers(65537));
		function* big() { yield -1n; yield (1n << 70n) + 7n; }
		const d = BigInt64Array.from(big());
		let seen;
		function* mixed() {
			yield { valueOf() { seen = b[1]; return 42; } };
			yield 11;
		}
		const edges = [a.join(), b[0], c[65535], c[65536], b[65538], d.join()];
		const e = Uint32Array.from.call(View, mixed());
		edges.concat(seen, e[0], e[1]).join('|')
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "0.5,1.5,2.5|99|65535|65536|99|-1,7|0|42|11" {
		t.Fatalf("typed array from iterable: %s", got)
	}
}

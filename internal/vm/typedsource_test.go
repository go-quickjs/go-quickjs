package vm

import (
	"strconv"
	"testing"
)

// TestTypedArrayFromEndlessIterable pins that an iterable a typed array is
// made from, which is not asked how long it is, is refused by the count of
// what it has given -- at 2 GiB of values, as large as a buffer may be, on
// a 64-bit platform and 256 MiB on a 32-bit one -- in a runtime without a memory limit too, rather than taking the process
// down (KI-98). Under a limit the limit refuses it sooner
// (TestTypedArrayIterableSources, in the root package).
func TestTypedArrayFromEndlessIterable(t *testing.T) {
	if testing.Short() {
		t.Skip("the refusal only arrives after 2 GiB of values")
	}
	// 2 GiB of values on a 64-bit platform, 256 MiB of them on a 32-bit
	// one, in chunks (typedSourceChunk).
	heavyAlone(t)
	const tooLarge = "RangeError: the typed array length is too large"
	for _, src := range []string{
		`new Uint8Array(endless)`,
		`Uint8Array.from(endless)`,
	} {
		r := newTestRuntime(t, Config{})
		v, err := r.Run(compileForTest(t, `
			var step = {value: 0, done: false}, closed = 0
			var endless = {[Symbol.iterator]: () => ({next: () => step, return() { closed++; return {} }})}
			try { `+src+`; "made" } catch (e) { e.name + ": " + e.message + ", closed " + closed }`))
		r.Close()
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		if got, want := r.strGo(v.String()), tooLarge+", closed 1"; got != want {
			t.Errorf("%s = %s, want %s", src, got, want)
		}
	}
}

// TestTypedArraySourceAcrossChunks pins that the values an iterable gives a
// typed array, kept in chunks of typedSourceChunk, come out in order and
// all of them, at the chunks' edges too: the constructor's and from's.
func TestTypedArraySourceAcrossChunks(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	n := 3*typedSourceChunk + 5
	v, err := r.Run(compileForTest(t, `
		var n = `+strconv.Itoa(n)+`, c = `+strconv.Itoa(typedSourceChunk)+`
		function src() { var i = 0; return {[Symbol.iterator]: () => ({next: () => i < n ? {value: 1.5 * i++, done: false} : {done: true}})} }
		var a = new Float64Array(src()), b = Float64Array.from(src(), x => x + 1)
		var at = [0, c - 1, c, 2 * c, 3 * c + 4];
		[a.length, b.length].concat(at.map(k => a[k]), at.map(k => b[k])).join()`))
	if err != nil {
		t.Fatal(err)
	}
	want := "196613,196613,0,98302.5,98304,196608,294918,1,98303.5,98305,196609,294919"
	if got := r.strGo(v.String()); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// An iterable must finish before its values are converted, including
// when the first chunk outgrows the space on the stack.
func TestTypedArraySourceFirstChunk(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		function* source(n) {
			let done = false;
			for (let i = 0; i < n; i++)
				yield {valueOf() { return done ? i + 1 : -1; }};
			done = true;
		}
		const size = `+strconv.Itoa(len(typedSource{}.first))+`;
		[0, 1, size - 1, size, size + 1, 2 * size + 1, 3 * size - 1, 3 * size, 3 * size + 1, 5 * size + 1].every(n => {
			const a = new Int32Array(source(n));
			const b = Int32Array.from(source(n));
			const c = Int32Array.from(source(n), (x, i) => +x + i);
			return a.length === n && b.length === n && c.length === n &&
				a.every((x, i) => x === i + 1 && b[i] === x && c[i] === x + i);
		})
	`))
	if err != nil {
		t.Fatal(err)
	}
	if !v.IsBool() || !v.BoolValue() {
		t.Fatalf("typed array source order: %v", v)
	}
}

// A conversion can invalidate the view for all later chunks, including
// chunks containing only numbers.
func TestTypedArraySourceShrunkView(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const buffer = new ArrayBuffer(256, {maxByteLength: 256});
		function View(n) { return new Uint16Array(buffer, 2, n); }
		function* source() {
			for (let i = 0; i < 100; i++) {
				if (i === 35) yield {valueOf() { buffer.resize(10); return 42; }};
				else yield i + 1;
			}
		}
		const a = Uint16Array.from.call(View, source());
		const size = a.length;
		buffer.resize(256);
		[size, a.length, ...a.slice(0, 4), a.slice(4).every(x => x === 0)].join()
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "0,100,1,2,3,4,true" {
		t.Fatalf("typed array after resize: %s", got)
	}
}

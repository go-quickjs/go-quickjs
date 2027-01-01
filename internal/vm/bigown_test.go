package vm

import (
	"math/bits"
	"runtime"
	"testing"
)

// Register code gives back BigInts its operators no longer need
// (regBigRelease): a fresh operand's block and the value a local that
// holds its values alone held, so that `sum += a * a; a += incr` makes
// each result in a block given back before, natively and by the table,
// with the answers of code that gives nothing back.
func TestRegBigIntGivenBack(t *testing.T) {
	if bits.UintSize != 64 {
		t.Skip("no BigInt is given back on a 32-bit machine")
	}
	const src = `
		function arith(n, bits) {
			var sum = 0n, a = 1n << BigInt(bits), incr = 1n;
			for (var i = 0; i < n; i++) { sum += a * a; a += incr; }
			// An operand, as the micro-benchmark's global_res += sum: a
			// return would keep sum's value, which it then does not hold
			// alone.
			return sum + 0n;
		}
		function mixed(n) {
			var keep = [], s = (1n << 300n) + 5n, t = 7n ** 90n, u;
			for (var i = 0; i < n; i++) {
				u = s * t;
				keep.push((s * t) - u, u + (s * t) * 3n);
				s = s + (i & 1 ? t * t : s * 3n) - u;
				t = t * 3n - (t - 1n);
			}
			return keep.join(",") + "/" + s + "/" + t;
		}`
	ref := newTestRuntime(t, Config{})
	if _, err := ref.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	v, err := ref.Run(compileForTest(t, `String(arith(50, 256)) + "|" + mixed(20)`))
	ref.Close()
	if err != nil {
		t.Fatal(err)
	}
	want := ref.strGo(v.String())
	for _, native := range []bool{false, true} {
		r := newTestRuntime(t, nativeConfig(native))
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		v, err := r.Run(compileForTest(t, `String(arith(50, 256)) + "|" + mixed(20)`))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != want {
			t.Errorf("native %v: %s, want %s", native, got, want)
		}
		runtime.GC()
		a := figuresOf(r)
		if _, err := r.Run(compileForTest(t, `arith(10000, 256)`)); err != nil {
			t.Fatal(err)
		}
		b := a.since(t, r, few)
		if n := b.mallocs; n > 2000 && allocsOrdinary() {
			countErrorf(t, "native %v: 10,000 turns of sum += a * a; a += incr made %d allocations", native, n)
		}
		r.Close()
	}
}

// A frame the interpreter makes itself gives every local an operator gives
// back the BigInt of (bytecode.RArithOwnA) a value before the operator
// reads it: the local is a binding, which the frame's entry makes
// undefined (Inits), and the entry's stores are left out only for the
// bindings every path writes before it reads them, the operator's read of
// its destination among the reads (regcomp's trimInits). The stack past
// its top is filled, at each call, with a heap BigInt's tag beside no
// pointer -- what a spill slot of a frame native code ran may leave there
// -- and the functions called past it; their first assignments to their owned locals are
// operators: a var's, read nowhere before, a let's in a loop's body, one
// past a branch that skips it, and g's, read before it is written by the
// operator alone, which trimInits keeps among the entry's stores for that
// read. Natively and by the Go table, the answers are those of the stack
// left as it was.
func TestRegOwnedLocalsInitialized(t *testing.T) {
	t.Parallel()
	if bits.UintSize != 64 {
		t.Skip("no BigInt is given back on a 32-bit machine")
	}
	const src = `
		var big = (1n << 200n) + 12345n;
		function a(n) { var t; for (var i = 0; i < n; i++) t = big * BigInt(i + 3); return t % 1000n }
		function b(n) { var s = 0n; for (var i = 0; i < n; i++) { let u; u = big * BigInt(i + 5); s = s + u % 97n } return s }
		function c(n, k) { var t; if (k) t = 1n; t = big * BigInt(n); var v = t * 3n; return v % 1009n }
		function d(n) { var r = 0n; for (var i = 0; i < n; i++) { var w; w = (big << 3n) + BigInt(i); r = r + w % 13n } return r }
		function g(n) { var s = 0n, t; for (var i = 0; i < n; i++) { t = big * BigInt(i + 3); s = s + t % 97n } return s }
		function run(call) {
			var out = [];
			for (var j = 0; j < 4; j++) {
				out.push(call(a, 20 + j), call(b, 15 + j), call(c, 9 + j), call(d, 11 + j), call(g, 7 + j));
			}
			return out.join(',');
		}
		function plain(f, n) { return f(n, n & 1) }`
	for _, native := range []bool{false, true} {
		t.Run(map[bool]string{false: "table", true: "native"}[native], func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{}.withNative(native))
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			big, err := r.Run(compileForTest(t, "big"))
			if err != nil || !big.IsBigInt() {
				t.Fatalf("big: %v, %v", big, err)
			}
			// A raw NaN-boxed HeapBigInt tag with RefNull payload: tests that stale
			// stack slots past stackTop are never dereferenced.
			raw := Value(heapBigBits)
			// filled calls fn with n, n&1, its frame past the stack's top,
			// over the filled stack.
			filled := r.NewFunction("filled", 2, func(r *Runtime, this Value, args []Value) (Value, error) {
				for i := r.stackTop; i < min(len(r.stack), r.stackTop+1<<12); i++ {
					r.stack[i] = raw
				}
				r.stackHigh = max(r.stackHigh, min(len(r.stack), r.stackTop+1<<12))
				n := int(args[1].Number())
				return r.Call(args[0], Undefined, []Value{args[1], Int(n & 1)})
			})
			if err := r.SetProp(Obj(r.Global()), r.Intern("filled"), filled); err != nil {
				t.Fatal(err)
			}
			want, err := r.Run(compileForTest(t, "run(plain)"))
			if err != nil {
				t.Fatal(err)
			}
			keepValue(t, r, want)
			got, err := r.Run(compileForTest(t, "run(filled)"))
			if err != nil {
				t.Fatal(err)
			}
			if r.strGo(got.String()) != r.strGo(want.String()) {
				t.Errorf("over a filled stack %q, else %q", r.strGo(got.String()), r.strGo(want.String()))
			}
		})
	}
}

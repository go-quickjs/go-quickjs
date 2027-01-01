package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// sharedGrownOps are what a script may do with a length-tracking typed array A over
// the growable shared buffer B, or with B, and what each gives once another agent has
// grown B from 8 elements to 32: f(A, i, B) with an index past what there was, 20.
// None has asked for a length before. What it gives with 5, an index there was, the
// runs before it have given.
var sharedGrownOps = []struct{ name, src, want string }{
	{"read", "return A[i]", "0"},
	{"readLoop", "let s = ''; for (let k = i; k < i + 3; k++) s += A[k]; return s", "000"},
	{"write", "A[i] = one; return A[i]", "1"},
	{"writeLoop", "for (let k = i; k < i + 3; k++) A[k] = one; return '' + A[i] + A[i + 1] + A[i + 2]", "111"},
	{"writeAlone", "A[i] = one; return new (Object.getPrototypeOf(A).constructor)(B)[i]", "1"},
	{"update", "A[i]++; A[i] += one; return A[i]", "2"},
	{"in", "return i in A", "true"},
	{"keyed", "return A['' + i]", "0"},
	{"get", "return Reflect.get(A, i)", "0"},
	{"set", "return Reflect.set(A, i, one) + ' ' + A[i]", "true 1"},
	{"has", "return Reflect.has(A, i)", "true"},
	{"own", "return A.hasOwnProperty(i)", "true"},
	{"descriptor", "return Object.getOwnPropertyDescriptor(A, i)?.value", "0"},
	{"define", "return Reflect.defineProperty(A, i, { value: one }) + ' ' + A[i]", "true 1"},
	{"delete", "return Reflect.deleteProperty(A, i)", "false"},
	{"inherited", "return Object.create(A)[i]", "0"},
	{"at", "return A.at(i)", "0"},
	{"atEnd", "A[31] = one; return A.at(-1)", "1"},
	{"keys", "return Object.keys(A).length", "32"},
	{"forIn", "let n = 0; for (const k in A) n++; return n", "32"},
	{"forOf", "let n = 0; for (const x of A) n++; return n", "32"},
	{"spread", "return [...A].length", "32"},
	{"entries", "let n = 0; for (const [k] of A.entries()) n = k; return n", "31"},
	{"forEach", "let n = 0; A.forEach(() => n++); return n", "32"},
	{"map", "return A.map(x => x).length", "32"},
	{"reduce", "return A.reduce((s, x) => s + 1, 0)", "32"},
	{"fill", "A.fill(one); return A[i]", "1"},
	{"indexOf", "A[i] = one; return A.indexOf(one)", "20"},
	{"includes", "A[i] = one; return A.includes(one)", "true"},
	{"join", "return A.join('').length", "32"},
	{"slice", "return A.slice().length", "32"},
	{"subarray", "return A.subarray(i).length", "12"},
	{"setFrom", "A.set([one], i); return A[i]", "1"},
	{"copyWithin", "A[0] = one; A.copyWithin(i, 0, 1); return A[i]", "1"},
	{"sort", "A[i] = one; A.sort(); return A[31]", "1"},
	{"reverse", "A[0] = one; A.reverse(); return A[31]", "1"},
	{"array", "return Array.from(A).length", "32"},
	{"arraySlice", "return Array.prototype.slice.call(A).length", "32"},
	{"copy", "return new (Object.getPrototypeOf(A).constructor)(A).length", "32"},
	{"json", "return Object.keys(JSON.parse(JSON.stringify(A, (k, v) => typeof v === 'bigint' ? 0 : v))).length", "32"},
	{"length", "return A.length", "32"},
	{"byteLength", "return A.byteLength / A.BYTES_PER_ELEMENT", "32"},
	{"load", "return Atomics.load(A, i)", "0"},
	{"store", "Atomics.store(A, i, one); return A[i]", "1"},
	{"add", "Atomics.add(A, i, one); return Atomics.load(A, i)", "1"},
	{"notify", "return Atomics.notify(new Int32Array(B), 5)", "0"},
	{"bufferLength", "return B.byteLength / A.BYTES_PER_ELEMENT", "32"},
	{"bufferSlice", "return B.slice(0).byteLength / A.BYTES_PER_ELEMENT", "32"},
	{"bufferGrow", "try { B.grow(16 * A.BYTES_PER_ELEMENT) } catch (e) { return e.name }", "RangeError"},
	{"viewOf", "return new Uint8Array(B, i * A.BYTES_PER_ELEMENT, A.BYTES_PER_ELEMENT).length / A.BYTES_PER_ELEMENT", "1"},
	{"tracking", "return new Uint8Array(B, 16 * A.BYTES_PER_ELEMENT).length / A.BYTES_PER_ELEMENT", "16"},
	{"dataView", "return D.getUint8(i * A.BYTES_PER_ELEMENT)", "0"},
	{"dataViewLength", "return D.byteLength / A.BYTES_PER_ELEMENT", "32"},
	{"newDataView", "return new DataView(B, i * A.BYTES_PER_ELEMENT).byteLength / A.BYTES_PER_ELEMENT", "12"},
}

// Where another agent has grown a growable SharedArrayBuffer, what a length-tracking
// typed array over it has is there at once, whichever way a script comes to it first,
// in every tier. An element past the old end had read undefined, and a write to it
// had been let go, until something asked for a length.
func TestSharedBufferGrownElsewhere(t *testing.T) {
	t.Parallel()
	kinds := []string{"Uint8Array", "Int32Array", "Float64Array", "BigInt64Array"}
	if testing.Short() {
		kinds = kinds[1:2]
	}
	for _, m := range []struct {
		name   string
		cfg    Config
		rounds int
	}{
		{"interpreter", Config{}, 5},
		{"table", Config{test: &testConfig{native: switchOff}}, 5},
		{"baseline", Config{JIT: true}, 40},
		{"JIT", Config{JIT: true}, 400},
	} {
		for _, kind := range kinds {
			t.Run(m.name+"/"+kind, func(t *testing.T) {
				t.Parallel()
				for _, op := range sharedGrownOps {
					if kind == "Float64Array" && strings.Contains(op.src, "Atomics.") {
						continue // which are of integers
					}
					r := newTestRuntime(t, m.cfg)
					run := func(src string) string {
						t.Helper()
						got, err := entryString(t, r, "''+("+src+")")
						if err != nil {
							t.Fatalf("%s: %s: %v", op.name, src, err)
						}
						return got
					}
					run(fmt.Sprintf(`(globalThis.one = %s === BigInt64Array ? 1n : 1,
						globalThis.make = () => { const B = new SharedArrayBuffer(8 * %[1]s.BYTES_PER_ELEMENT, { maxByteLength: 64 * %[1]s.BYTES_PER_ELEMENT }); return [new %[1]s(B), B, new DataView(B)] },
						globalThis.f = function (A, i, B, D) { %[2]s },
						globalThis.warm = n => { let [A, B, D] = make(); for (let i = 0; i < n; i++) { if (i %% 50 === 0) [A, B, D] = make(); try { f(A, i %% 6, B, D) } catch {} } },
						[globalThis.A, globalThis.B, globalThis.D] = make(), 0)`, kind, op.src))
					run(fmt.Sprintf("(warm(%d), A[5], 0)", m.rounds))
					mem, _, err := r.SharedMemoryOf(r.objGetOwn(r.global, r.atoms.intern("B")).value())
					if err != nil {
						t.Fatal(err)
					}
					run("(A[3], 0)")
					if !mem.grow(cap(mem.mem) / 2) {
						t.Fatal("the memory did not grow")
					}
					if got := run("f(A, 20, B, D)"); got != op.want {
						t.Errorf("%s: %s, want %s", op.name, got, op.want)
					}
					if op.name == "read" {
						// Native code reads the next by itself.
						run("(f(A, 20), f(A, 21), 0)")
						o := r.objGetOwn(r.global, r.atoms.intern("A")).value().Object()
						d, v := r.objData(o).(*typedArrayData), r.heap.TypedView(heap.Ref(o))
						if d.epoch != r.typedEpoch || d.length != 32 {
							t.Errorf("the view's copy is stale: %v, of length %d; want one that holds, of 32", d.epoch != r.typedEpoch, d.length)
						}
						if m.name != "table" && !heap.BigEndian && (v.Epoch != r.typedEpoch || v.Length != 32) {
							t.Errorf("the object's view is stale: %v, of length %d; want one that holds, of 32", v.Epoch != r.typedEpoch, v.Length)
						}
					}
					if got := run("A.length"); got != "32" {
						t.Errorf("%s: length %s, want 32", op.name, got)
					}
				}
			})
		}
	}
}

// entryString is entryRun's for a string, which it takes from the heap before the
// call ends: the end may collect, and nothing keeps the answer.
func entryString(t *testing.T, r *Runtime, src string) (got string, err error) {
	t.Helper()
	fn := compileForTest(t, src)
	g := r.EnterEntry(true, nil)
	defer g.ExitTo(&err)
	v, err := r.Run(fn)
	if err == nil {
		got = r.strGo(v.String())
	}
	g.Complete()
	return got, err
}

package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A typed array's view keeps a copy of where its elements are and how many
// there are (typedArrayData's data and length), and its object another, which
// native code reads (heap.View), holding while its epoch is the runtime's
// typedEpoch: everything that moves a buffer's bytes or changes their length
// or detaches them advances that, so that no copy of an epoch still current is
// stale. Each step below changes a buffer -- shrinks and grows a resizable one
// within its capacity and past it, transfers one as it is, shorter and longer,
// to a fixed length, detaches one by the host's call and by a transfer in a
// clone, grows a shared one, and shares one, which moves its memory -- and
// every view whose copy is of the epoch after the step must have the copy its
// buffer gives; every view's copy is then made anew for the next step to test.
func TestTypedViewCache(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	run := func(src string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		return v
	}
	run(`
	var views = []
	function track(...vs) { for (const v of vs) views.push(v); return vs[0] }
	var rab = new ArrayBuffer(16, { maxByteLength: 64 })
	track(new Int32Array(rab), new Uint8Array(rab, 4), new Int16Array(rab, 2, 4), new Float64Array(rab, 8, 1), new Uint8Array(rab, 16))
	var plain = new Uint8Array(32); track(plain, plain.subarray(4, 9), new Float32Array(plain.buffer, 8, 3))
	var fixed = new ArrayBuffer(24); track(new Uint16Array(fixed), new BigInt64Array(fixed, 8))
	var other = new ArrayBuffer(12); track(new Int8Array(other))
	var imm = new Uint8Array([1, 2, 3]).buffer.transferToImmutable(); track(new Uint8Array(imm), new Int8Array(imm, 1))
	var sab = new SharedArrayBuffer(8, { maxByteLength: 64 }); track(new Int32Array(sab), new Uint8Array(sab, 0, 4), new Uint8Array(sab, 6))
	var sab2 = new SharedArrayBuffer(16); track(new Int16Array(sab2))
	var sab3 = new SharedArrayBuffer(8, { maxByteLength: 64 }); track(new Int32Array(sab3), new Uint8Array(sab3, 2, 4))
	`)
	views := run("views").Object()
	check := func(step string) {
		t.Helper()
		// The elements read before the loop, which the loop needs
		// (go run ./internal/cmd/hoistcheck).
		els := r.objElems(views)
		for i := range els {
			o := els[i].Object()
			v := r.objData(o).(*typedArrayData)
			if at := *r.heap.TypedView(heap.Ref(o)); at.Epoch == r.typedEpoch && at != (heap.View{Data: uintptr(v.data), Length: v.length,
				Epoch: v.epoch, Kind: uint8(v.kind), ReadOnly: v.readonly, NoLength: v.noLength}) {
				t.Errorf("%s: view %d's object has %+v, its data %+v", step, i, at, *v)
			}
			if at := r.heap.TypedView(heap.Ref(o)); step == "made" && at.Epoch != v.epoch {
				t.Errorf("made: view %d's object has one of epoch %d, its data of %d", i, at.Epoch, v.epoch)
			}
			if v.epoch == r.typedEpoch {
				b := v.storage()
				count := v.countIn(b)
				if v.length != count && !(v.noLength && v.length < count) {
					t.Errorf("%s: view %d has a copy of %d elements, its buffer %d", step, i, v.length, count)
				}
				var want unsafe.Pointer
				if v.length > 0 {
					want = unsafe.Pointer(&b.bytes[v.byteOffset])
				}
				if v.data != want {
					t.Errorf("%s: view %d's copy has its elements at %p, its buffer at %p", step, i, v.data, want)
				}
				if v.readonly != b.immutable {
					t.Errorf("%s: view %d's copy is readonly %v, its buffer immutable %v", step, i, v.readonly, b.immutable)
				}
			}
			r.viewAnew(o, v)
			if r.typedLength(o, v); r.heap.TypedView(heap.Ref(o)).NoLength != v.noLength {
				t.Errorf("%s: view %d's object says %v of whether it has no length to give, its data %v", step, i, !v.noLength, v.noLength)
			}
		}
	}
	check("made")
	steps := []string{
		"rab.resize(6)",
		"rab.resize(12)",
		"rab.resize(48)",
		"rab.resize(16)",
		"rab.resize(64)",
		"plain[0] = 1; new Uint8Array(rab)[1] = 2",
		"rab = rab.transfer(64); track(new Uint8Array(rab))",
		"rab = rab.transfer(); track(new Uint8Array(rab), new Int32Array(rab, 4))",
		"fixed = fixed.transfer(40); track(new Uint16Array(fixed), new Uint32Array(fixed, 4, 2))",
		"fixed = fixed.transfer(8); track(new Uint8Array(fixed))",
		"fixed = fixed.transferToFixedLength(16); track(new Uint8Array(fixed))",
		"sab.grow(40)",
		"sab.grow(64)",
		"track(new Uint8Array(sab), new Int8Array(sab, 60))",
	}
	for _, s := range steps {
		run(s)
		check(s)
	}
	// The host's detach, a clone's transfer, a share.
	r.DetachArrayBuffer(run("other"))
	check("DetachArrayBuffer")
	if _, err := r.Serialize(run("plain"), []Value{run("plain.buffer")}, nil); err != nil {
		t.Fatal(err)
	}
	check("Serialize with a transfer")
	if _, _, err := r.SharedMemoryOf(run("sab")); err != nil {
		t.Fatal(err)
	}
	check("SharedMemoryOf")
	// Sharing a growable buffer reserves its maximum, which moves it.
	if _, _, err := r.SharedMemoryOf(run("sab3")); err != nil {
		t.Fatal(err)
	}
	check("SharedMemoryOf of a buffer below its maximum")
	run("sab.grow(64)")
	check("sab.grow")
	if got := r.strGo(run("views.map(v => v.length).join()").String()); got == "" {
		t.Fatal("no views")
	}
}

// compiledForTest reports whether the function a runtime's global names has the
// optimizing tier's code: nil in a build without the JIT.
var compiledForTest func(r *Runtime, name string) bool

// TestTypedViewEnds: whatever ends the copy of a typed array's view that its
// object has -- a transfer, a detach, a resizable buffer shrunk, grown and
// grown to its most, a shared one grown here and by another agent, a length of
// its own, another prototype, another getter of the length -- a function that
// has read and written it natively reads what it is from there on: by the
// native handlers, by compiled code, and by code compiled in the background
// from before to after.
func TestTypedViewEnds(t *testing.T) {
	t.Parallel()
	const setup = `
	function rd(a) { let s = ''; for (let i = 0; i < 6; i++) s += a[i] + ','; return s + a.length }
	function wr(a, v) { for (let i = 0; i < 6; i++) a[i] = v + i }
	function warm(a) { for (let i = 0; i < 400; i++) { wr(a, 1); rd(a) } return rd(a) }
	var B, A
	function make(buf, at, n) { B = buf; A = new Uint8Array(buf, at, n); return warm(A) }`
	for _, c := range []struct{ name, buf, end, want string }{
		{"transfer", "new ArrayBuffer(8)", "var C = B.transfer(); rd(A) + ' ' + rd(new Uint8Array(C))",
			"undefined,undefined,undefined,undefined,undefined,undefined,0 1,2,3,4,5,6,8"},
		{"detach", "new ArrayBuffer(8)", "DETACH; rd(A)", "undefined,undefined,undefined,undefined,undefined,undefined,0"},
		{"shrink", "new ArrayBuffer(8, { maxByteLength: 64 })", "B.resize(3); rd(A)", "1,2,3,undefined,undefined,undefined,3"},
		{"shrink and grow", "new ArrayBuffer(8, { maxByteLength: 64 })", "B.resize(3); B.resize(8); rd(A)", "1,2,3,0,0,0,8"},
		{"shrink below a fixed length", "new ArrayBuffer(8, { maxByteLength: 64 }), 1, 6", "B.resize(5); rd(A)",
			"undefined,undefined,undefined,undefined,undefined,undefined,0"},
		{"shrink below a fixed length and grow", "new ArrayBuffer(8, { maxByteLength: 64 }), 1, 6", "B.resize(5); wr(A, 7); B.resize(8); rd(A)", "1,2,3,4,0,0,6"},
		{"shrink below the first element", "new ArrayBuffer(8, { maxByteLength: 64 }), 4", "B.resize(2); wr(A, 7); rd(A)",
			"undefined,undefined,undefined,undefined,undefined,undefined,0"},
		{"grow", "new ArrayBuffer(4, { maxByteLength: 64 })", "B.resize(64); wr(A, 7); rd(A)", "7,8,9,10,11,12,64"},
		{"grow shared", "new SharedArrayBuffer(4, { maxByteLength: 64 })", "B.grow(64); wr(A, 7); rd(A)", "7,8,9,10,11,12,64"},
		{"grown elsewhere", "new SharedArrayBuffer(4, { maxByteLength: 64 })", "GROW; wr(A, 7); rd(A)", "7,8,9,10,11,12,32"},
		{"a length of its own", "new ArrayBuffer(8)", "Object.defineProperty(A, 'length', { value: 'own' }); rd(A)", "1,2,3,4,5,6,own"},
		{"a prototype", "new ArrayBuffer(8)", "Object.setPrototypeOf(A, { length: 'its' }); rd(A)", "1,2,3,4,5,6,its"},
		{"a getter", "new ArrayBuffer(8)", "Object.defineProperty(Uint8Array.prototype, 'length', { get() { return -1 } }); rd(A)", "1,2,3,4,5,6,-1"},
	} {
		for _, m := range []struct {
			name            string
			jit, background bool
		}{{"native", false, false}, {"JIT", true, false}, {"background", true, true}} {
			t.Run(c.name+"/"+m.name, func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{JIT: m.jit})
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				if m.jit {
					r.SetJITBackground(m.background)
				}
				run := func(src string) string {
					t.Helper()
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatalf("%s: %v", src, err)
					}
					return r.strGo(v.String())
				}
				run(setup)
				run("make(" + c.buf + ")")
				end := c.end
				if rest, ok := strings.CutPrefix(end, "DETACH;"); ok {
					v, err := r.Run(compileForTest(t, "B"))
					if err != nil {
						t.Fatal(err)
					}
					r.DetachArrayBuffer(v)
					end = rest
				}
				if rest, ok := strings.CutPrefix(end, "GROW;"); ok {
					v, err := r.Run(compileForTest(t, "B"))
					if err != nil {
						t.Fatal(err)
					}
					mem, _, err := r.SharedMemoryOf(v)
					if err != nil {
						t.Fatal(err)
					}
					run("warm(A)")
					if !mem.grow(32) {
						t.Fatal("the memory did not grow")
					}
					end = rest
				}
				if got := run(end); got != c.want {
					t.Errorf("%s: got %s, want %s", end, got, c.want)
				}
				if made := compiledForTest; made != nil && m.jit && !m.background && !(made(r, "rd") && made(r, "wr")) {
					t.Error("the reads and writes have no native code")
				}
			})
		}
	}
}

// TestTypedViewKeepsBytes: the bytes a typed array's view has the address of
// are there as long as the typed array is, though nothing else holds its
// buffer, and through collections of both heaps while others take what is
// free: read natively, in compiled code and in code made in the background,
// they are what was written.
func TestTypedViewKeepsBytes(t *testing.T) {
	// Serial: collects.
	for _, m := range []struct {
		name            string
		jit, background bool
	}{{"native", false, false}, {"JIT", true, false}, {"background", true, true}} {
		t.Run(m.name, func(t *testing.T) {
			// Serial: collects.
			r := newTestRuntime(t, Config{JIT: m.jit})
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			if m.jit {
				r.SetJITBackground(m.background)
			}
			run := func(src string) string {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatalf("%s: %v", src, err)
				}
				return r.strGo(v.String())
			}
			run(`
			function fill(a, k) { for (let i = 0; i < a.length; i++) a[i] = k + i }
			function bad(a, k) { let n = 0; for (let i = 0; i < a.length; i++) if (a[i] !== (k + i & 255)) n++; return n }
			var kept = []
			function round(k) {
				for (let j = 0; j < 40; j++) {
					const a = new Uint8Array(new ArrayBuffer(300, { maxByteLength: 600 + j }))
					fill(a, k + j)
					if (j % 4 === 0) kept.push([a, k + j])
				}
				let n = 0
				for (const [a, k] of kept) n += bad(a, k) + (a.length !== 300)
				return n + ''
			}`)
			for k := range 12 {
				if got := run(fmt.Sprintf("round(%d)", k)); got != "0" {
					t.Fatalf("round %d: %s elements are not what was written", k, got)
				}
				if k%3 == 0 {
					r.heap.CollectMinor()
				} else {
					r.heap.CollectMajor()
				}
				runtime.GC()
			}
		})
	}
}

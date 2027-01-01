//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math/bits"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// typedRoutineSetup has, for the sites of all kinds and again for those of a few,
// one function that writes numbers, one that writes values some of which are none,
// one that reads each element as it is and one that adds them: each site meets
// every type its round passes, more than any has cases of in line, or as many as
// it has.
var typedRoutineSetup = typedKindSetup + strings.ReplaceAll(typedRoutineSites, "$", "All") + strings.ReplaceAll(typedRoutineSites, "$", "Few") + `
	var mixed = values.concat([undefined, null, true, '7', '0x10', {}, 3, 4.5])
	var small = [0, 1.5, -2, 77.25, -129, 300, 1e5, -0, 0.5, 2.5, 255, 254.5]
	// Past the int64s, where the low 32 bits are none of CVTTSD2SI's.
	var huge = [2 ** 63 + 2048, -(2 ** 70) - 2 ** 20, 2 ** 53 + 2, 2 ** 84 + 2 ** 33, 5]
	var few = [Int8Array, Float32Array, Uint8ClampedArray]
	function round(suffix, Ks) {
		const [put, putAny, get, sum, at] = ['put', 'putAny', 'get', 'sum', 'at'].map(n => globalThis[n + suffix]), out = []
		for (const K of Ks) {
			const a = new K(values.length + 3)
			put(a, values); out.push(K.name, get(a), sum(a))
			put(a, huge); out.push(get(a))
			putAny(a, mixed); out.push(get(a))
			out.push(at(a, [0, 1, -1, 1.5, a.length, a.length - 1, NaN, -0, 2 ** 32, 2 ** 31]), get(a))
		}
		return out.join('|')
	}
	// Views the routines have no answer for any more: moved by a resize, detached
	// between two reads, of a buffer that may not be written.
	function moved(suffix, Ks) {
		const put = globalThis['put' + suffix], get = globalThis['get' + suffix], out = []
		for (const K of Ks) {
			const b = new ArrayBuffer(64, { maxByteLength: 1 << 16 }), a = new K(b)
			put(a, small); b.resize(4096); put(a, small); out.push(get(a)); b.resize(8); out.push(get(a))
			const c = put(new K(16), small), d = new K(c.buffer.transferToImmutable())
			out.push(get(c), get(put(d, [9])))
		}
		return out.join('|')
	}
	// An array of each kind, whose view native code has read before.
	var held = {}
	for (const K of [...kinds, Float16Array]) held[K.name] = new K(300)
	function heldRound(name) { const a = held[name]; putAll(a, small); return sumAll(a) + sumAll(a) }`

const typedRoutineSites = `
	function put$(a, v) { for (let i = 0; i < a.length; i++) a[i] = v[i % v.length]; return a }
	function putAny$(a, v) { for (let i = 0; i < a.length; i++) a[i] = v[i % v.length]; return a }
	function get$(a) { const out = []; for (let i = 0; i < a.length; i++) out.push(a[i]); return out.join() }
	function sum$(a) { let s = 0; for (let i = 0; i < a.length; i++) s = (s + a[i] * 3) | 0; return s }
	function at$(a, ks) { let s = ''; for (let i = 0; i < ks.length; i++) { a[ks[i]] = i + 0.75; s += a[ks[i]] + ' ' } return s }`

// The reads and writes of typed arrays whose site has met no type, or more than it
// has cases of in line, are made by the process's two routines
// (internal/jit/baseline's layElemRoutines), of a few types by cases in line, with
// the interpreter's answers: every type and value, a value that is no number, an
// index the view does not have, a view moved, detached or not to be written,
// whether the collector marks or not. Once a site has met the types, Go is called for
// none of the nine native code makes, and for each element of Float16Array's, as
// it always was.
func TestJITTypedRoutines(t *testing.T) {
	// Serial: the collector's percent (holdCollector), and a collection forced first.
	jitOSRAtCompileForTest(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	if jitEncoding.TypedRead[0] == 0 || jitEncoding.TypedWrite[0] == 0 {
		t.Fatal("the binary holds no routine for a typed array's element")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			runtime.GC()
			holdCollector(t)
			if marking {
				jitMarkingForTest(t)
			}
			var rounds []string
			for range 5 {
				rounds = append(rounds, "round('All', [...kinds, Float16Array])", "round('Few', few)", "moved('All', kinds)", "moved('Few', few)")
			}
			// Few's sites meet others in the end, which they have no case of.
			rounds = append(rounds, "round('Few', kinds)", "round('Few', kinds)")
			for range 3 {
				for _, n := range append([]string{"Float16Array"}, typedKindNames...) {
					rounds = append(rounds, "heldRound('"+n+"')")
				}
			}
			r := jitAgreesForTest(t, typedRoutineSetup, rounds...)
			for _, f := range []string{"put", "get", "sum"} {
				kinds, _ := typedKindCells(t, r, f+"All")
				// More than its code has cases of. From then on the routines ask
				// for no other (ssa.TypedMany).
				if bits.OnesCount64(kinds) < 5 {
					t.Errorf("%sAll learned element types %#x, want five or more", f, kinds)
				}
			}
			for _, n := range append([]string{"Float16Array"}, typedKindNames...) {
				v, calls := jitCountGoCalls(t, r, "heldRound('"+n+"')")
				// Float16Array's 300 elements are written and read at least.
				want, most := 0, 3
				if n == "Float16Array" {
					want, most = 600, 903
				}
				if calls < want || calls > most {
					t.Errorf("%s: %d calls of Go for 900 elements, want %d to %d (%v)", n, calls, want, most, v)
				}
			}
		})
	}
}

// A site compiled for the type its function met first learns another as Go makes
// the first element of it for the routine, and its code is compiled again with a
// case for both: a read's, a number's write and any value's, each the one site of
// a function that Go calls.
func TestJITTypedSiteLearnsAnother(t *testing.T) {
	// Serial: the collector's percent (holdCollector), and a collection forced first.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitOSRAtCompileForTest(t)
	runtime.GC()
	holdCollector(t)
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress.background = false
	run := func(src string, n int) {
		t.Helper()
		prog := compileForTest(t, src)
		for range n {
			if _, err := r.Run(prog); err != nil {
				t.Fatal(err)
			}
		}
	}
	run(`const ints = new Int32Array(64), halves = new Float64Array(64)
		function reads(a) { let s = 0; for (let i = 0; i < 64; i++) s += a[i]; return s }
		function numbers(a, x) { for (let i = 0; i < 64; i++) a[i] = x * 1.5 }
		function values(a, x) { for (let i = 0; i < 64; i++) a[i] = x }`, 1)
	const both = 1<<abi.ElemInt32 | 1<<abi.ElemFloat64
	for _, f := range []string{"reads", "numbers", "values"} {
		run(f+`(ints, 3)`, 3000)
		before := jitNativeForTest(t, r, f).reopts
		if kinds, _ := typedKindCells(t, r, f); kinds != 1<<abi.ElemInt32 {
			t.Errorf("%s learned element types %#x, want Int32's", f, kinds)
		}
		run(f+`(halves, 3)`, 300)
		kinds, _ := typedKindCells(t, r, f)
		after := jitNativeForTest(t, r, f).reopts
		if kinds != both || after == before {
			t.Errorf("%s learned element types %#x, compiled again %d times: want Int32's and Float64's, and once", f, kinds, after-before)
		}
	}
}

//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// typedKindNames are the typed arrays' constructors of the element types
// native code reads and writes, in abi's Elem order but Float16's.
var typedKindNames = []string{"Int8Array", "Uint8Array", "Uint8ClampedArray", "Int16Array", "Uint16Array", "Int32Array", "Uint32Array", "Float32Array", "Float64Array"}

// typedKindSetup makes, for each element type native code reads and
// writes, functions of their own -- each its own bytecode and so its own
// sites -- that read and write typed arrays of that type: each site meets
// one element type, which it learns as native code runs
// (jit_typedkind.go) and is compiled again for, its element read or
// written inline with no other type's case.
var typedKindSetup = func() string {
	var b strings.Builder
	b.WriteString(`
	var values = [0, -0, 1, -1, 1.5, -1.5, 2.5, 3.5, 254.5, 255.5, 256, 300, -129, 127, 128, 32767, 32768, -32769,
		65535, 65536, 2147483647, 2147483648, -2147483649, 4294967295, 4294967296, 1e10, -1e10, 2**53, 2**63, -(2**63),
		2**64, 1e300, Infinity, -Infinity, NaN, 0.1, 1/3, 3.4028235677973366e38, 1e-46, -1e-46, 0.5, -0.5, 1.5e-45]
	var kinds = [Int8Array, Uint8Array, Uint8ClampedArray, Int16Array, Uint16Array, Int32Array, Uint32Array, Float32Array, Float64Array]
`)
	for _, n := range typedKindNames {
		fmt.Fprintf(&b, `
	function fill%[1]s(a, n, v) { for (let i = 0; i < n; i++) a[i] = v[i %% v.length]; return a }
	function sum%[1]s(a, n) { let s = 0; for (let i = 0; i < n; i++) s += a[i]; return s }
	function each%[1]s(a, n) { const out = []; for (let i = 0; i < n; i++) out.push(a[i]); return out.join() }
	function update%[1]s(a, n) { for (let i = 0; i < n; i++) { a[i] += 3; a[i] -= i %% 4 * 2; a[i] = a[i] * 2 - 1 } }
	function reads%[1]s(a, ks) { const out = []; for (let i = 0; i < ks.length; i++) out.push(String(a[ks[i]])); return out.join() }
	function writes%[1]s(a, ks) { for (let i = 0; i < ks.length; i++) a[ks[i]] = i + 0.25 }
`, n)
	}
	b.WriteString(typedKindRest)
	return b.String()
}()

const typedKindRest = `
	// A site that met one type, then another, then Arrays; and one of a
	// view whose buffer is detached as it runs.
	function poly(a, n) { let s = 0; for (let i = 0; i < n; i++) s += a[i]; return s }
	function polyw(a, n) { for (let i = 0; i < n; i++) a[i] = i * 1.75 - 3; return a }
	function drain(a, n, at) { let s = 0; for (let i = 0; i < n; i++) { if (i === at) a.buffer.transfer(); s += a[i] | 0; a[i] = i } return s }
	// A global's typed array, compiled for its type before its sites learn
	// any, then replaced by one of another type.
	var heap = 0
	heap = new Int32Array(64) // Its second value: no constant global.
	function gfill(n) { for (let i = 0; i < n; i++) heap[i & 63] = i * 3.5 - 50 }
	function gsum(n) { let s = 0; for (let i = 0; i < n; i++) s += heap[i & 63]; return s }
	function kindsRound() {
		const out = []
		for (const K of kinds) {
			const n = K.name, a = new K(values.length * 2)
			globalThis['fill' + n](a, a.length, values)
			out.push(n + ' ' + globalThis['each' + n](a, a.length) + ' ' + globalThis['sum' + n](a, a.length))
			globalThis['update' + n](a, a.length)
			out.push(globalThis['each' + n](a, a.length))
			// Keys the view does not have: undefined read, nothing stored.
			out.push(globalThis['reads' + n](a, [0, -1, 1.5, NaN, a.length, a.length - 1, 2**32, -0, 1e21, Infinity, -Infinity, 2**31]))
			globalThis['writes' + n](a, [-1, 0.5, a.length, 2**32, 3, NaN, -0, Infinity])
			out.push(globalThis['each' + n](a, 6))
		}
		return out.join('|')
	}
	function polyRound(phase) {
		const out = []
		const i8 = new Int8Array(40), f64 = new Float64Array(40), arr = new Array(40).fill(0.5)
		if (phase >= 0) { polyw(i8, 40); out.push(poly(i8, 40)) }
		if (phase >= 1) { polyw(f64, 40); out.push(poly(f64, 40)) }
		if (phase >= 2) { polyw(arr, 40); out.push(poly(arr, 40), arr.length) }
		for (let r = 0; r < 2; r++) { const d = polyw(new Int32Array(32), 32); out.push(drain(d, 32, 10 + r), d.length) }
		gfill(200); out.push(gsum(200))
		return out.join()
	}`

// typedKindCells is the union of the element types the sites of the
// global function name have learned, and how many sites learned any.
func typedKindCells(t *testing.T, r *Runtime, name string) (kinds uint64, sites int) {
	t.Helper()
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure
	l := r.jit.lowered[weak.Make(cl.fn)]
	if l == nil {
		t.Fatalf("%s has no lowering", name)
	}
	for _, c := range l.typedCells {
		if b := uint64(*c); b != 0 {
			kinds |= b
			sites++
		}
	}
	return kinds, sites
}

// An element read or write of a number whose site has met typed arrays of
// one element type is compiled for it: inline, the type checked, an
// Array's element out of line (ssa.TypedKindOf). Each type is read and
// written so -- values converted to it, keys it has no element at -- and a
// site meets another type, then Arrays, then a view detached as it runs:
// every answer the interpreter's, with the collector idle and while it
// marks. The sites, which their element lattice says read typed arrays
// (abi.ElemSeen), are read so from the first compile, with no exit; they
// learn their types as native code runs, each its own, and then run
// natively with no call of Go. They had been compiled first for Arrays,
// left native code at their first typed array and been compiled again for
// it.
func TestJITTypedKinds(t *testing.T) {
	jitOSRAtCompileForTest(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			runtime.GC()
			holdCollector(t)
			if marking {
				jitMarkingForTest(t)
			}
			rounds := []string{}
			for range 6 {
				rounds = append(rounds, "kindsRound()", "polyRound(0)")
			}
			r := jitAgreesForTest(t, typedKindSetup, rounds...)
			for i, k := range []int{abi.ElemInt8, abi.ElemUint8, abi.ElemUint8Clamped, abi.ElemInt16, abi.ElemUint16, abi.ElemInt32, abi.ElemUint32, abi.ElemFloat32, abi.ElemFloat64} {
				name := []string{"Int8Array", "Uint8Array", "Uint8ClampedArray", "Int16Array", "Uint16Array", "Int32Array", "Uint32Array", "Float32Array", "Float64Array"}[i]
				for _, f := range []string{"sum", "fill", "each", "update"} {
					e := jitNativeForTest(t, r, f+name)
					if e.reopts == 0 && e.ssaStats.hosts != 0 {
						t.Errorf("%s%s left native code %d times at its reads and writes, never compiled again for what it learned", f, name, e.ssaStats.hosts)
					}
					if kinds, _ := typedKindCells(t, r, f+name); kinds != 1<<k {
						t.Errorf("%s%s learned element types %#x, want %#x", f, name, kinds, 1<<k)
					}
				}
				// Learned, the reads and writes are native code's alone: no
				// call of Go learns a type, nor reads or writes an element
				// but the first of a new view, which Go looks at; no poll
				// falls in the run (jitCountGoCalls). On a CPU that does
				// not round in one instruction (abi.CPU's Round: amd64
				// without SSE4.1), a Uint8ClampedArray's store of a double
				// is Go's, by design: fill's 300, and no more.
				src := fmt.Sprintf("(() => { const a = fill%[1]s(new %[1]s(300), 300, [0, 1.5, -2, 77.25, -129, 300, 1e5]); return sum%[1]s(a, 300) })()", name)
				want, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				_, calls := jitCountGoCalls(t, r, src)
				if k == abi.ElemUint8Clamped && !r.jit.enc.Round {
					if calls != 300 {
						t.Errorf("%s: %d calls of Go, after the sites learned their type (%v), want fill's 300 stores without the CPU's rounding", name, calls, want)
					}
				} else if calls > 1 {
					t.Errorf("%s: %d calls of Go, after the sites learned their type (%v)", name, calls, want)
				}
			}
			// The site that met two types tells them apart again; the global's
			// sites were compiled for its type from the first.
			r2 := jitAgreesForTest(t, typedKindSetup,
				"polyRound(0)", "polyRound(0)", "polyRound(0)", "polyRound(0)",
				"polyRound(1)", "polyRound(1)", "polyRound(1)", "polyRound(1)",
				"polyRound(2)", "polyRound(2)", "polyRound(2)",
				"(heap = new Float32Array(64), polyRound(2))", "polyRound(2)", "polyRound(2)",
				"(heap = new Uint8Array(64), polyRound(2))", "polyRound(2)", "polyRound(2)")
			if kinds, _ := typedKindCells(t, r2, "poly"); kinds != 1<<abi.ElemInt8|1<<abi.ElemFloat64 {
				t.Errorf("poly learned element types %#x, want Int8's and Float64's", kinds)
			}
			// polyRound's code takes gsum in, and its copy's site has gsum's
			// own cell: a type the copy learns is gsum's. The global's
			// replacement by a Uint8Array, met by the copy alone, is learned
			// so. (A copy compiled after the global was replaced is compiled
			// for the array it holds then, learning nothing of it.)
			inlinesGsum := func(rt *Runtime) bool {
				pcl := rt.objFn(rt.objGetOwn(rt.global, rt.atoms.intern("polyRound")).value().Object()).closure
				e := rt.jit.regCache[rt.jitRegKeyOf(pcl)]
				if e == nil || e.p == nil {
					t.Fatal("polyRound not compiled")
				}
				f, err := ssa.BuildWith(e.p, rt.jitRegFeedbackFor(pcl, e.p))
				if err != nil {
					t.Fatal(err)
				}
				return slices.Contains(f.Inlined, jitClosureForTest(t, rt, "gsum"))
			}
			if !inlinesGsum(r2) {
				t.Fatal("polyRound's code does not take gsum in")
			}
			if kinds, _ := typedKindCells(t, r2, "gsum"); kinds&(1<<abi.ElemUint8) == 0 {
				t.Errorf("gsum learned element types %#x, want Uint8's, which polyRound's copy of it met", kinds)
			}
			// gsum's own code, called by the script, learns each array the
			// global is replaced by. Int32's the global's site was compiled
			// for, which its cell may hold too, from the interpreter's read
			// of it (abi.ElemSeenKinded).
			r3 := jitAgreesForTest(t, typedKindSetup,
				"(gfill(200), gsum(200))", "(gfill(200), gsum(200))", "(gfill(200), gsum(200))", "(gfill(200), gsum(200))",
				"(heap = new Float32Array(64), gfill(200), gsum(200))", "(gfill(200), gsum(200))", "(gfill(200), gsum(200))",
				"(heap = new Uint8Array(64), gfill(200), gsum(200))", "(gfill(200), gsum(200))", "(gfill(200), gsum(200))")
			if kinds, _ := typedKindCells(t, r3, "gsum"); kinds&^(1<<abi.ElemInt32) != 1<<abi.ElemFloat32|1<<abi.ElemUint8 {
				t.Errorf("gsum learned element types %#x, want Float32's and Uint8's: Int32's it was compiled for", kinds)
			}
		})
	}
}

// The values TestJITTypedKinds' rounds convert, each type's, are Node's
// (v26.12.1): a check of the interpreter that the comparison stands on.
func TestJITTypedKindsWant(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	if _, err := r.Run(compileForTest(t, typedKindSetup)); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, "kindsRound().split('|').filter((_, i) => i % 4 === 0).map(s => s.split(' ')[0] + ' ' + s.split(' ')[2]).join()"))
	if err != nil {
		t.Fatal(err)
	}
	const want = "Int8Array 332,Uint8Array 5964,Uint8ClampedArray 10216,Int16Array 67916,Uint16Array 1247564,Int32Array 4295297356,Uint32Array 64424839500,Float32Array NaN,Float64Array NaN"
	if got := r.strGo(v.String()); got != want {
		t.Errorf("sums %s, want %s", got, want)
	}
	if strings.Count(want, ",") != 8 {
		t.Fatal("want has a sum for each type")
	}
}

// An element read or write of what a captured binding holding a typed
// array was found to hold is compiled for that array's type from the first
// (ssa.UpvalueTypedFeedback), as one of a global's typed array is: an
// asm.js module's functions read its heap's views, bindings of the module
// they capture, at every branch, and had been compiled again for each
// branch's sites as native code came to them and learned their types.
// Replaced by a view of another type, the binding's sites tell it apart,
// every answer the interpreter's.
func TestJITTypedUpvalues(t *testing.T) {
	t.Parallel()
	jitOSRAtCompileForTest(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function Module(buffer) {
			var H32 = new Int32Array(buffer), HU8 = new Uint8Array(buffer), HF64 = new Float64Array(buffer)
			function branches(k, n) {
				var s = 0
				for (var i = 0; i < n; i++) {
					switch (k) {
					case 0: if (H32[i & 255] !== 0) s++; break
					case 1: H32[(i * 3) & 255] = i & 3; s += H32[(i * 7) & 255]; break
					case 2: if (HU8[i & 1023] === 1) s++; break
					case 3: HF64[i & 127] = i * 0.5; s += HF64[(i + 1) & 127]; break
					case 4: HU8[(i * 5) & 1023] = i; s += HU8[i & 1023]; break
					case 5: if (H32[(i >> 1) & 255] === 1) s++; break
					}
				}
				return s
			}
			function swap() { H32 = new Float32Array(buffer); HU8 = new Int16Array(buffer) }
			for (var i = 0; i < 256; i++) H32[i] = i & 3
			return { branches: branches, swap: swap }
		}
		var m = Module(new ArrayBuffer(1024)), branches = m.branches`
	rounds := []string{}
	for k := range 6 {
		rounds = append(rounds, fmt.Sprintf("branches(%d, 1000)", k))
	}
	r := jitAgreesForTest(t, setup, append(append(rounds, "m.swap()"), rounds...)...)
	if kinds, _ := typedKindCells(t, r, "branches"); kinds == 0 {
		t.Error("branches' sites learned no type once its bindings held views of others")
	}

	r = newTestRuntime(t, Config{JIT: true})
	// Compiled on the spot, as the counts below are written for, not in
	// the background (QJS_JIT_STRESS's background).
	r.jitStress.background = false
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(compileForTest(t, `branches(0, 1000)`)); err != nil {
		t.Fatal(err)
	}
	e := jitNativeForTest(t, r, "branches")
	reopts, hosts := e.reopts, e.ssaStats.hosts
	for k := 1; k < 6; k++ {
		if _, err := r.Run(compileForTest(t, fmt.Sprintf(`branches(%d, 1000)`, k))); err != nil {
			t.Fatal(err)
		}
	}
	if e != jitNativeForTest(t, r, "branches") {
		t.Fatal("branches' entry was made again")
	}
	if n := e.reopts - reopts; n != 0 {
		t.Errorf("branches was compiled again %d times for its branches' reads and writes", n)
	}
	if n := e.ssaStats.hosts - hosts; n > 2 {
		t.Errorf("branches left native code %d times in 5,000 iterations", n)
	}
	// Of the types, Int32's alone, which the interpreter's run of branch 0
	// recorded in its read's byte (abi.ElemSeenKinded): none learned natively.
	if kinds, sites := typedKindCells(t, r, "branches"); kinds&^(1<<abi.ElemInt32) != 0 {
		t.Errorf("branches' %d sites learned element types %#x, compiled for their bindings' types", sites, kinds)
	}
}

// The functions of one template share a closure, so that what one's captured
// bindings hold is asked of the one that asks to be compiled
// (Runtime.runsSome): made by native code, from a pool filled with functions
// that capture nothing yet, or not the last made, it is known like any other.
func TestJITTypedUpvalueOfTheFunctionThatRuns(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	r.jitStress.background = false
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	if _, err := r.Run(compileForTest(t, `
		function make(H) { return function sum(n) { var s = 0; for (var i = 0; i < n; i++) s += H[i & 63]; return s } }
		var kept = []
		for (var i = 0; i < 3000; i++) kept[i & 7] = make([1])
		var sum = make(new Int32Array(64).fill(2))
		kept[0] = make([1])`)); err != nil {
		t.Fatal(err)
	}
	jitNativeForTest(t, r, "make")
	for range 40 {
		if _, err := r.Run(compileForTest(t, `sum(1000)`)); err != nil {
			t.Fatal(err)
		}
	}
	e := jitNativeForTest(t, r, "sum")
	cl := r.objFn(globalObject(r, "sum")).closure
	if kind, ok := r.jitUpvalueKind(cl, 0, 0); !ok || kind != uint8(abi.ElemInt32)+1 {
		t.Errorf("the binding sum captured holds a typed array of kind %d, %v: want Int32's", kind, ok)
	}
	if kinds, _ := typedKindCells(t, r, "sum"); kinds&^(1<<abi.ElemInt32) != 0 || e.reopts != 0 {
		t.Errorf("sum learned element types %#x and was compiled again %d times", kinds, e.reopts)
	}
}

// A site compiled for one element type that meets another, in a function
// native callers alone call, goes on natively: its out-of-line cases read
// and write every type. Nothing compiles such a function again for what
// its sites learn -- it is never entered by Go, which would -- so a site
// that left every other type to Go, its cases dropped to save compile
// time, had called Go at each of its 40,000 stores a round, for good.
func TestJITTypedSiteMeetsAnotherNatively(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// Compiled again for what its code learned at its exits: its
	// function's code compiled at the first check (osrAtCompile), which
	// learns. Compiled at a later call, after code for a frame's loop
	// alone learned it, its first compile already knows it.
	jitOSRAtCompileForTest(t)
	runtime.GC()
	holdCollector(t)
	jitNoInlineForTest(t, "put")
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress.background = false
	if _, err := r.Run(compileForTest(t, `
		const h = new Int32Array(64), u = new Uint8Array(64), d = new Float64Array(64)
		function put(a, i, x) { for (let j = 0; j < 20; j++) a[(i + j) & 63] = x }
		function fill(n) { for (let i = 0; i < n; i++) { put(h, i & 63, i * 3); put(u, i & 63, i); put(d, i & 63, i / 4) } return h[5] + u[7] + d[9] }`)); err != nil {
		t.Fatal(err)
	}
	// Called by Go, put's site learns Int32Arrays' type and is compiled
	// for it -- from the first, where the interpreter's run of it had it.
	prog := compileForTest(t, `put(h, 3, 7)`)
	for range 3000 {
		if _, err := r.Run(prog); err != nil {
			t.Fatal(err)
		}
	}
	e := jitNativeForTest(t, r, "put")
	// Compiled for it again, or from the first where the write's lattice
	// byte had its type from the interpreter.
	known := jitElemWroteKnown(r.objFn(globalObject(r, "put")).closure, abi.ElemInt32)
	if kinds, _ := typedKindCells(t, r, "put"); kinds != 1<<abi.ElemInt32 || e.reopts == 0 && !known {
		t.Fatalf("put learned element types %#x, compiled again %d times: want Int32's, and compiled for it", kinds, e.reopts)
	}
	calls := 0
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
	for k := range 3 {
		calls = 0
		v, err := r.Run(compileForTest(t, `fill(1000)`))
		if err != nil {
			t.Fatal(err)
		}
		if got := v.Number(); got != 2895+199+242.25 {
			t.Fatalf("fill gave %v, want 3336.25", got)
		}
		if k > 0 && calls > 1000 {
			countErrorf(t, "round %d: Go was called %d times for 60,000 stores", k, calls)
		}
	}
}

// A captured binding's typed array has its reads compiled as a typed
// array's (ssa.UpvalueTypedFeedback), as a global's has: once the binding
// holds an Array instead, a read of any value from it -- returned, made a
// typed array's read, Go's for anything else -- settles in native code
// again, compiled for what it met. Each answer is the interpreter's.
func TestJITTypedUpvalueBecomesArray(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function make() {
			var buf = new Int32Array(64)
			for (var i = 0; i < 64; i++) buf[i] = i * 3
			function get(i) { return buf[i & 63] }
			function swap() { buf = Array.from({ length: 64 }, (_, i) => 'e' + i) }
			return { get: get, swap: swap }
		}
		var m = make(), get = m.get
		function run(n) { const out = []; for (let i = 0; i < n; i++) out.push(get(i)); return out.slice(-3).join() }`
	jitNoInlineForTest(t, "get")
	jitAgreesForTest(t, setup, "run(500)", "run(500)", "run(500)", "(m.swap(), run(500))", "run(500)", "run(500)")

	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress.background = false
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	prog := compileForTest(t, "get(7)")
	calls := func() {
		t.Helper()
		for range 2000 {
			if _, err := r.Run(prog); err != nil {
				t.Fatal(err)
			}
		}
	}
	calls()
	jitNativeForTest(t, r, "get")
	if _, err := r.Run(compileForTest(t, "m.swap()")); err != nil {
		t.Fatal(err)
	}
	calls()
	e := jitNativeForTest(t, r, "get")
	hosts := e.ssaStats.hosts
	calls()
	if e != jitNativeForTest(t, r, "get") {
		t.Fatal("get compiled again after it had settled")
	}
	if n := e.ssaStats.hosts - hosts; n > 2 {
		t.Errorf("get left native code %d times in 2,000 reads of an Array", n)
	}
}

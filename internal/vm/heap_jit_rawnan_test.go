//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// rawNaNSetup has typed arrays and views of NaNs whose bits are references'
// tags, of every kind, beside a place in the heap where nothing begins.
const rawNaNSetup = `
var buf = new ArrayBuffer(64), be = new ArrayBuffer(64), bf32 = new ArrayBuffer(32), bf16 = new ArrayBuffer(16);
var B = new BigUint64Array(buf), F = new Float64Array(buf), U32 = new Uint32Array(bf32), F32 = new Float32Array(bf32);
var U16 = new Uint16Array(bf16), F16 = new Float16Array(bf16), DV = new DataView(buf), DB = new DataView(be), D32 = new DataView(bf32), D16 = new DataView(bf16);
var S = [0xfff90100fffffff1n, 0xfff90200fffffff1n, 0x4000000000000000n, 0xfff90300fffffff1n, 0xfff90400fffffff1n, 0xfff90500fffffff1n, 0xfff90600fffffff1n, 0xfff90800fffffff1n];
for (var q = 0; q < 8; q++) { B[q] = S[q]; DB.setBigUint64(q * 8, S[q]); U32[q] = q == 2 ? 0x40000000 : 0xffc80803; U16[q] = q == 2 ? 0x4000 : 0xfe41 }
var SF = new Float64Array(new SharedArrayBuffer(64)); new BigUint64Array(SF.buffer).set(B);
var RF = new Float64Array(new ArrayBuffer(64, { maxByteLength: 128 })); new BigUint64Array(RF.buffer).set(B);
var G, gt, oo = { x: 1 }, aa = [1, 2, 3, 4, 5, 6, 7, 8], fa = [1.5, 2.5, 3.5, 4.5, 5.5, 6.5, 7.5, 8.5];
var shapes = []; for (var q = 0; q < 64; q++) shapes.push(q == 41 ? undefined : q > 30 ? { q: 1, p: q + .5 } : { p: q });
function id(x) { return x } function th(x) { try { return id(x) } finally { } }
class C { constructor(x) { this.x = x } get y() { return this.x } }
`

// rawNaNReads are ways a number of such bits comes to be a value, k from 0
// to 7, and some for a BigInt's.
var rawNaNReads = []string{
	"F[k]", "F32[k]", "F16[k]", "SF[k]", "RF[k]", "F[0]", "F.at(k)", "F['' + k]", "DV.getFloat64(k * 8, true)", "DB.getFloat64(k * 8)",
	"D32.getFloat32(k * 4, true)", "D16.getFloat16(k * 2, true)", "-F[k]", "-(-F[k])", "-Math.abs(F[k])", "F[k] + 1", "F[k] * 1", "F[k] % 3",
	"F[k] * F32[k]", "F[k] ** 2", "Math.sqrt(F[k])", "Math.min(1, F[k])", "Math.max(1, F[k], 2)", "Math.fround(F[k])", "Math.hypot(F[k], 1)",
	"Math.floor(F[k])", "Math.round(F[k])", "Math.sin(F[k])", "Number(F[k])", "(k > 3 ? F[k] : F32[k])", "[...F][k]", "Array.from(F32)[k]",
	"F.slice()[k]", "new Float64Array(F32)[k]", "new Float32Array(F)[k]", "new Float64Array([F[k]])[0]", "F.map(x => x)[k]",
	"(F.forEach(x => gt = x), gt)", "F.reduce((a, x) => x)", "F.find(x => x !== x)", "F.toSorted()[k]", "F.values().next().value",
	"(() => { for (var v of F) if (v != v) return v })()", "(() => { var [a, b] = F; return b })()", "Math.max(...F)", "id(...F32)", "({ ...F })[k]",
	"new Proxy(F, {})[k]", "F.values().map(x => x).toArray()[k]", "Math.sumPrecise(F)", "[...new Set(F)][0]",
	"new Map([[F[k], 1]]).keys().next().value", "(oo.x = F[k], oo.x)", "(aa[k] = F[k], aa[k])", "(fa[k] = F32[k], fa.slice()[k])", "(G = F[k], G)",
	"(aa.push(F[k]), aa.pop())", "new C(F[k]).y", "({ a: F[k] }).a", "th(F[k])", "(F[k] += 0, F[k] *= 1, gt = F[k], B[k] = S[k], gt)",
	"BigInt.asIntN(64, B[k])", "BigInt.asUintN(64, B[k])", "BigInt.asIntN(64, B[k] + 1n) - 1n",
}

// rawNaNUses hold the value over a collection (look) in a function @, READ
// the way it is read.
var rawNaNUses = []struct {
	name, src string
	times     int
	stress    jitStressConfig
}{
	{"held", "function @(i) { var k = i & 7; var x = READ; look(); return x }", 40, jitStressConfig{threshold: true}},
	{"loop", "function @(i) { var x = 0, s = 0; for (var j = 0; j < 24; j++) { var k = j & 7; x = READ; if (j % 11 == 9) look(); if (x == s) s++ } return x }", 70, jitStressConfig{}},
	{"exits", "function @(i) { var k = i & 7; var x = READ; var y = shapes[i & 63]; look(); var z = i & 32 ? y && y.p : y.p; look(); return z === 1 ? 1 : x }", 70, jitStressConfig{threshold: true, budget: 3, deopt: 7}},
	{"loop exits", "function @(i) { var x = 0, s = 0; for (var j = 0; j < 24; j++) { var k = j & 7; x = READ; if (j % 11 == 9) look(); if (x == s) s++ } return x }", 20, jitStressConfig{threshold: true, budget: 3, deopt: 7}},
}

// TestJITRawWordsInASuspendedFrame: a function whose frame lies where native
// code had spilled numbers suspends before it has written all its registers,
// which the generator then keeps, the ones not written too. Neither a
// collection nor the memory meter takes one for a reference.
func TestJITRawWordsInASuspendedFrame(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true, MemoryLimit: 1 << 30, test: &testConfig{heapChecks: &heap.Checks{Poison: true}}})
	r.jitStress = jitStressConfig{threshold: true}
	calls := 0
	look := r.NewFunction("look", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		calls++
		rt.heap.CollectMajor()
		return Undefined, rt.measureMemory(0)
	})
	nop := r.NewFunction("nop", 0, func(*Runtime, Value, []Value) (Value, error) { return Undefined, nil })
	for name, f := range map[string]Value{"look": look, "nop": nop} {
		if err := r.SetProp(Obj(r.Global()), r.Intern(name), f); err != nil {
			t.Fatal(err)
		}
	}
	stressRun(t, r, rawNaNSetup+`
function many(a, b, c, d, e, f, g, h, i, j, k, l) { return a + l }
function spill(k) {
	var a = F[k], b = F[k + 1 & 7], c = F[k + 2 & 7], d = F[k + 3 & 7], e = F[k + 4 & 7], f = F[k + 5 & 7], g = F[k + 6 & 7];
	for (var i = 0; i < 3; i++) nop();
	return (a === a) + (b === b) + (c === c) + (d === d) + (e === e) + (f === f) + (g === g);
}
async function waits(x) {
	if (x) await x;
	return many(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, many(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, many(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12)));
}
function deeper(n, k) { return n ? deeper(n - 1, k) : spill(k) }
var sum = 0;
for (let i = 0; i < 400; i++) {
	for (let n = 0; n < 3; n++) deeper(n, i & 7);
	waits({}).then(v => sum += v);
	if (i % 20 == 19) look();
}
''`)
	if err := r.DrainJobs(); err != nil {
		t.Fatal(err)
	}
	if got := stressRun(t, r, "'' + sum"); got != "6000" || calls == 0 {
		t.Errorf("the sum is %s, want 6000 (%d collections)", got, calls)
	}
}

// TestJITRawNaNsOverACollection: a script chooses a NaN's bits, by the bytes
// of a typed array, and native code holds a number as its bits, in its
// spills and in the registers it saves for a call of Go. Neither a
// collection nor the memory meter takes one for a reference, there or in a
// slot of the stack that a later frame has not written, and no value handed
// on is a NaN of other bits than the one. Where the build checks
// (builtToCheck) a read has two of the four uses, one in a loop and one not,
// one that breaks off and one not.
func TestJITRawNaNsOverACollection(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for u, use := range rawNaNUses {
		t.Run(use.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true, MemoryLimit: 1 << 30})
			r.jitStress = use.stress
			host := func(name string, f NativeFunc) {
				if err := r.SetProp(Obj(r.Global()), r.Intern(name), r.NewFunction(name, 0, f)); err != nil {
					t.Fatal(err)
				}
			}
			host("look", func(rt *Runtime, _ Value, _ []Value) (Value, error) {
				return Undefined, rt.measureMemory(0)
			})
			host("check", func(rt *Runtime, _ Value, args []Value) (Value, error) {
				if v := args[0]; !v.IsUndefined() && !v.IsBigInt() && uint64(v) != canonicalNaN && !(v.Number() == v.Number()) {
					return Undefined, fmt.Errorf("answered %#x", uint64(v))
				}
				return Undefined, nil
			})
			stressRun(t, r, rawNaNSetup+"''")
			r.heap.SetChecks(heap.Checks{Stress: heap.StressMajor, Every: 5})
			for n, read := range rawNaNReads {
				if builtToCheck() && n%2 != (u+u/2)%2 {
					continue
				}
				name := fmt.Sprintf("f%d", n)
				src := strings.ReplaceAll(strings.ReplaceAll(use.src, "@", name), "READ", "("+read+")")
				src += fmt.Sprintf("\n;for (let i = 0; i < %d; i++) check(%s(i)); for (let q = 0; q < 8; q++) B[q] = S[q]; ''", use.times, name)
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Errorf("%s: %v", read, err)
				}
			}
		})
	}
}

// TestNoJITWithoutTheScan: where a collection cannot read the goroutine's
// stack, as with a version of Go that keeps it otherwise, it knows no word of
// the value stack for a number, and a runtime runs without the JIT: with it, a
// NaN's bits ended the process.
func TestNoJITWithoutTheScan(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true, test: &testConfig{
		noStackScan: true, heapChecks: &heap.Checks{Stress: heap.StressMajor, Every: 5},
	}})
	if r.jitEnabled || r.jitFeed || r.jitBaseline {
		t.Error("a runtime whose collections read no goroutine's stack has the JIT")
	}
	if got := stressRun(t, r, rawNaNSetup+"let n = 0; for (let i = 0; i < 4000; i++) { const a = F[i & 7], b = F[i + 1 & 7]; n += (a === b) + 1 } '' + n"); got != "4000" {
		t.Errorf("counted %s, want 4000", got)
	}
}

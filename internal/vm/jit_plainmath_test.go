//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// mathFnsForTest is the realm's Math functions mathCall applies, by name.
func mathFnsForTest(r *Runtime) map[string]Object {
	fns := map[string]Object{}
	m := r.objGetOwn(r.global, r.atoms.intern("Math")).value().Object()
	for _, k := range append(append([]string{}, unaryMathNames...), "clz32", "max", "min", "pow", "atan2", "hypot", "imul") {
		if p := r.objGetOwn(m, r.atoms.intern(k)); p.ok() && p.value().IsObject() {
			fns[k] = p.value().Object()
		}
	}
	return fns
}

// Each of Math's functions gives, applied without a frame (mathOfNumbers),
// what its own body gives of the same numbers, to the bit -- of NaN, -0,
// the infinities and the ends of the ranges, of none, of fewer than its
// parameters and of more -- and is not applied where an argument is no
// number, a conversion of which could run code; BigInt's functions, whose
// marks are among Math's, never are. Each passes jitPlainSet's filter, and
// every function of Math that has a mark is among them.
func TestMathOfNumbers(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true})
	fns := mathFnsForTest(r)
	marked := 0
	for _, v := range r.objVals(r.objGetOwn(r.global, r.atoms.intern("Math")).value().Object()) {
		if v.IsObject() && r.objFn(v.Object()) != nil && r.objFn(v.Object()).mathOp != 0 {
			marked++
		}
	}
	if marked != len(fns) || marked < 30 {
		t.Fatalf("Math has %d functions with a mark, the test %d", marked, len(fns))
	}
	nums := []float64{0, math.Copysign(0, -1), 1, -1, 0.5, -2.5, 3, 1 << 31, -(1 << 31), 1<<32 + 5, 1 << 53, 1e300, 5e-324, math.Inf(1), math.Inf(-1), math.NaN()}
	lists := [][]Value{nil}
	for _, x := range nums {
		lists = append(lists, []Value{Float(x)})
		for _, y := range nums {
			lists = append(lists, []Value{Float(x), Float(y)}, []Value{Float(x), Float(y), Float(-0.5)}, []Value{Float(3), Float(x), Float(4), Float(y)})
		}
	}
	long := make([]Value, abi.MaxGoArgs+1)
	for i := range long {
		long[i] = Float(float64(i) - 4)
	}
	lists = append(lists, long[:abi.MaxGoArgs], long)
	odd := []Value{Undefined, Null, True, Str(r.newString("3")), Obj(r.newObj(r.proto.object, ClassObject))}
	for name, o := range fns {
		fd := r.objFn(o)
		if !r.jitPlainFn(uintptr(o)) {
			t.Errorf("Math.%s is not in jitPlainSet", name)
		}
		for _, args := range lists {
			got, ok := r.mathOfNumbers(fd.mathOp, args)
			if !ok {
				if name != "hypot" || len(args) <= abi.MaxGoArgs {
					t.Errorf("Math.%s%v is not applied", name, args)
				}
				continue
			}
			want, err := fd.native(r, Undefined, args)
			if err != nil {
				t.Fatal(err)
			}
			if g, w := got.Number(), want.Number(); !got.IsNumber() || math.Float64bits(g) != math.Float64bits(w) && (g == g || w == w) {
				t.Errorf("Math.%s%v = %v, its body gives %v", name, args, g, w)
			}
		}
		for _, x := range odd {
			for _, args := range [][]Value{{x}, {x, Float(1)}, {Float(1), x}, {Float(1), Float(2), x}} {
				if _, ok := r.mathOfNumbers(fd.mathOp, args); ok {
					t.Errorf("Math.%s of %v is applied without its body", name, r.describe(x))
				}
			}
		}
	}
	for _, op := range []uint8{0, mathBigInt, mathAsIntN, mathAsUintN} {
		if _, ok := r.mathOfNumbers(op, []Value{Float(8), Float(1)}); ok {
			t.Errorf("the function of mark %d is applied as one of Math's", op)
		}
	}
}

// plainMathSetup's loops call one of Math's functions and a function of the
// script's in turn, at one call, plain, a method's, through call and with
// an array's elements, so that the code has learned one of the two alone
// and Go makes the calls of the other.
const plainMathSetup = `
	const log = [], O = Object
	const show = v => O.is(v, -0) ? '-0' : String(v)
	const k = function (a, b, c) { return arguments.length + show(a) + show(b) + show(c) }
	const nums = [0, -0, 1, -1.5, NaN, Infinity, -Infinity, 2 ** 31, 4294967301, 7, 5e-324]
	const obj = v => ({ valueOf() { log.push(v); return v } })
	const names = Object.getOwnPropertyNames(Math).filter(n => typeof Math[n] === 'function' && n !== 'random' && n !== 'sumPrecise')
	const own = {}
	for (const n of names) own[n] = Math[n]
	function plain(f, g, n) { let s = ''; for (let i = 0; i < n; i++) { const h = i & 1 ? f : g; s += show(h(nums[i % 11], nums[i * 3 % 11], nums[i * 7 % 11])) + ';' } return s }
	function one(f, g, n) { let s = ''; for (let i = 0; i < n; i++) { const h = i & 1 ? f : g; s += show(h(nums[i % 11])) + ';' } return s }
	function none(f, g, n) { let s = ''; for (let i = 0; i < n; i++) { const h = i & 1 ? f : g; s += show(h()) + ';' } return s }
	function method(f, g, n) { let s = ''; const o = [{ m: f }, { m: g }]; for (let i = 0; i < n; i++) s += show(o[i & 1].m(nums[i % 11], nums[i * 3 % 11])) + ';'; return s }
	function through(f, g, n) { let s = ''; for (let i = 0; i < n; i++) s += show((i & 1 ? f : g).call(null, nums[i % 11], nums[i * 3 % 11])) + ';'; return s }
	function odd(f, g, n) { let s = ''; for (let i = 0; i < n; i++) { const h = i & 1 ? f : g; try { s += show(h(nums[i % 11], i % 5 ? '3' : obj(i), i % 7 ? null : 9n)) + ';' } catch (e) { s += e.name + ';' } } return s }
	const lists = [[1, 2, 3], [], [-0, 0], [0, -0], [NaN, 1], [2.5], Array.from({ length: 40 }, (_, i) => i - 9), [1, , 3], ['4', 5], [obj(6), 2]]
	function spread(f, g, n) { let s = ''; for (let i = 0; i < n; i++) { const h = i & 1 ? f : g; s += show(h(...lists[(i >> 1) % 10])) + ';' } return s }
	function inner(h, a, b) { return h(a, b) }
	function nested(f, g, n) { let s = ''; for (let i = 0; i < n; i++) s += show(inner(i & 1 ? f : g, nums[i % 11], nums[i * 3 % 11])) + ';'; return s }
	const loops = [plain, one, none, method, through, odd, spread, nested]
	const kinds = ['plain', 'one', 'none', 'method', 'through', 'odd', 'spread', 'nested']
	function all(j, n) { let s = ''; for (const m of names) { log.length = 0; s += m + ':' + loops[j](own[m], k, n) + log + '\n' } return s }
`

// A call one of Math's functions and a function of the script's take in
// turn has the interpreter's answers for each of Math's functions, called
// plainly, as a method, through call and with an array's elements; for no
// argument, NaN and -0 among numbers, and for arguments whose conversion
// runs code or throws, the conversions in their order; in each tier, over
// the native handlers and the Go table, idle and while the collector marks.
func TestJITPlainMath(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	kinds := []string{"plain", "one", "none", "method", "through", "odd", "spread", "nested"}
	for _, m := range plainMathModes {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/native=%v", m.name, native), func(t *testing.T) {
				t.Parallel()
				nativeForTest(t, native)
				if m.set != nil {
					jitTestSwitch(t, m.set)
				}
				r, run := jitTierRuntimeForTest(t, 20, plainMathSetup)
				r.jitStress = m.stress
				for j := range kinds {
					run(fmt.Sprintf("all(%d, 90)", j))
					run(fmt.Sprintf("all(%d, 40)", j))
				}
			})
		}
	}
}

// plainMathModes are the ways native code runs in the tests of Math's
// functions called without a frame.
var plainMathModes = []struct {
	name   string
	set    func(*jitTestConfig)
	stress jitStressConfig
}{
	{name: "optimizing"},
	{name: "marking", set: func(c *jitTestConfig) { c.marking = new(uint8); *c.marking = 1 }},
	{name: "baseline", set: func(c *jitTestConfig) { c.baselineTier, c.baselineOnly, c.baselineFirst = true, true, true }},
	{name: "stress", stress: jitStressConfig{threshold: true, budget: 3, deopt: 7}},
}

// The function called says whether it is one of Math's, not the name it is
// called by: a script's own Math.max, an own function under a Math
// function's place, another realm's Math.max, which that realm's call
// makes, and the realm's put back, each called where the code met another.
func TestJITPlainMathIdentity(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var others = {}, back = Math.max, ran = 0
		const k = (a, b, c) => a + b - c
		function pick(i) { return i & 1 ? Math.max : k }
		function loop(n) { let s = 0; for (let i = 0; i < n; i++) s += pick(i)(i, 7, 3); return s + ':' + ran }
		function name(n) { let s = 0; for (let i = 0; i < n; i++) s += (i & 1 ? Math : { max: k }).max(i, 7, 3); return s + ':' + ran }
		function over(n) { let s = 0; const a = [1, 9, 4]; for (let i = 0; i < n; i++) s += pick(i)(...a); return s + ':' + ran }
		const mine = function (a, b, c) { ran++; return a * 2 }
	`
	for _, m := range plainMathModes {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			if m.set != nil {
				jitTestSwitch(t, m.set)
			}
			var rts []*Runtime
			r, run := jitTierRuntimeWithForTest(t, 20, setup, func(rt *Runtime) { rts = append(rts, rt) })
			r.jitStress = m.stress
			for _, rt := range rts {
				v, err := rt.RunIn(rt.NewRealm(), compileForTest(t, "Math.max"))
				if err != nil {
					t.Fatal(err)
				}
				others, err := rt.GetProp(Obj(rt.Global()), rt.Intern("others"))
				if err != nil {
					t.Fatal(err)
				}
				if err := rt.SetProp(others, rt.Intern("realm"), v); err != nil {
					t.Fatal(err)
				}
			}
			for _, f := range []string{"back", "mine", "back", "others.realm", "Math.min", "String", "back"} {
				run("(Math.max = " + f + ", 0)")
				for range 3 {
					run("loop(120) + name(120) + over(120)")
				}
			}
		})
	}
}

// Go makes the calls of Math's functions of numbers without a frame, but
// for the first at each call of the code's, by which the code compiled
// again learns the function: a warm loop whose other turns call a function
// natively makes no call of Go with a frame; one whose arguments are
// strings makes one a call, as before.
func TestJITPlainMathCalls(t *testing.T) {
	// Serial: counts calls a collection ends.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	defer holdCollectorNow(t)()
	const setup = `
		const k = (a, b, c) => a + b + c, M = Math.max
		function numbers(n) { let s = 0; for (let i = 0; i < n; i++) s += (i & 3 ? k : M)(i, 2, 3); return s }
		function strings(n) { let s = 0; for (let i = 0; i < n; i++) s += +(i & 3 ? k : M)(i, '2', 3); return s }
		numbers(20000), numbers(20000), strings(2000), strings(2000)
	`
	r, interpreted := jitRuntimeForTest(t, Config{JIT: true}), newTestRuntime(t, Config{})
	for _, rt := range []*Runtime{r, interpreted} {
		if _, err := rt.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		fn   string
		want uint64
	}{{"numbers", 0}, {"strings", 100}} {
		w, err := interpreted.Run(compileForTest(t, c.fn+"(400)"))
		if err != nil {
			t.Fatal(err)
		}
		run := func() {
			t.Helper()
			if v, err := r.Run(compileForTest(t, c.fn+"(400)")); err != nil || v.Number() != w.Number() {
				t.Fatalf("%s(400) = %v, %v; the interpreter: %v", c.fn, v.Number(), err, w.Number())
			}
		}
		if r.jitTest.breaks != nil || !regNativeDefault {
			// QJS_JIT_STRESS's break=N changes how often native code calls
			// Go, and without the native handlers (QJS_NONATIVE) the loops'
			// calls learn nothing and are left to the interpreter: the
			// answers alone.
			run()
			continue
		}
		e := jitNativeForTest(t, r, c.fn)
		calls := e.ssaStats.goCalls
		run()
		if calls = e.ssaStats.goCalls - calls; calls != c.want {
			t.Errorf("%s(400) made %d calls of Go with frames, want %d", c.fn, calls, c.want)
		}
	}
}

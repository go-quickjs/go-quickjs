//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// jitAgreeStackSrc is recursions of code that inlines its callees, three deep,
// whose innermost leaves native code as how says.
const jitAgreeStackSrc = `
	var objs = [{v: 1}, {a: 0, v: 2}, {a: 0, b: 0, v: 3}, {c: 1, v: 4}, {d: 1, v: 5}, {e: 1, v: 6}, {f: 1, v: 7.5}]
	function less(a, b) { return a - b }
	function leaf(how, n) {
		if (how === 1) return look(n)
		if (how === 2) return objs[n % 7].v
		if (how === 3 && n % 3 === 0) throw new Error('leaf ' + n)
		if (how === 4) return [n, 1, 2].sort(less)[0]
		return n + 1
	}
	function in2(how, n) { return leaf(how, n) + 1 }
	function in1(how, n) { return in2(how, n) + 1 }
	function work(how, n) { return in1(how, n) + 1 }
	function rec(how, d, n) { return d === 0 ? work(how, n) : rec(how, d - 1, n) + in1(how, d) }
	function via(how, d, n) { return d === 0 ? work(how, n) : hop1(how, d, n) + 1 }
	function hop1(how, d, n) { return hop2(how, d, n) + in1(how, d) }
	function hop2(how, d, n) { return via(how, d - 1, n) + 1 }
	function loops(how, d, n) { var s = 0; for (var i = 0; i < 12; i++) s += in1(how, i) + (i === 9 ? rec(how, d, n) : 0); return s }
	function* steps(how, d, n) { yield in1(how, d); yield rec(how, d, n); yield 1 }
	function gens(how, d, n) { var s = 0; for (var v of steps(how, d, n)) s += v; return s }
	function each(how, d, n) { return [1, 2].map(function (x) { return x === 2 ? rec(how, d, n) : in1(how, x) })[1] }
	function caught(how, d, n) { try { return rec(how, d, n) } catch (e) { return e.message.length + in1(0, n) } }
	var fs = [rec, via, loops, gens, each, caught]
	function under(k, f, how, d, n) { return k > 0 ? under(k - 1, f, how, d, n) + 1 : f(how, d, n) + 1 }
	function natively(k, f, how, d, n) { return k > 0 ? natively(k - 1, f, how, d, n) + 1 : fs[f](how, d, n) + 1 }
	function one(k, f, how, d, n) {
		try { return natively(k, f, how, d, n) } catch (e) { return e.name + ': ' + e.message }
	}
	function other(k, f, how, d, n) {
		try { return under(k, fs[f], how, d, n) } catch (e) { return e.name + ': ' + e.message }
	}
	function all(from, to, step, how) {
		var s = ''
		for (var k = from; k <= to; k += step) for (var f = 0; f < fs.length; f++)
			s += one(k, f, how, k % 5, k) + ',' + other(k, f, how, 2 + k % 3, k) + ';'
		return s
	}`

// jitAgreeSortSrc is jitAgreeStackSrc with a function no code inlines (leaves);
// its comparison function, less, needs no frame.
const jitAgreeSortSrc = `
	var objs = [{v: 1}, {a: 0, v: 2}, {a: 0, b: 0, v: 3}, {c: 1, v: 4}, {d: 1, v: 5}, {e: 1, v: 6}, {f: 1, v: 7.5}]
	function less(a, b) { return a - b }
	function leaf(how, n) {
		if (how === 1) return look(n)
		if (how === 2) return objs[n % 7].v
		if (how === 3 && n % 3 === 0) throw new Error('leaf ' + n)
		if (how === 4) return [n, 1, 2].sort(less)[0]
		return n + 1
	}
	function in2(how, n) { return leaf(how, n) + 1 }
	function in1(how, n) { return in2(how, n) + 1 }
	function work(how, n) { return in1(how, n) + 1 }
	function rec(how, d, n) { return d === 0 ? work(how, n) : rec(how, d - 1, n) + in1(how, d) }
	function via(how, d, n) { return d === 0 ? work(how, n) : hop1(how, d, n) + 1 }
	function hop1(how, d, n) { return hop2(how, d, n) + in1(how, d) }
	function hop2(how, d, n) { return via(how, d - 1, n) + 1 }
	function loops(how, d, n) { var s = 0; for (var i = 0; i < 12; i++) s += in1(how, i) + (i === 9 ? rec(how, d, n) : 0); return s }
	function* steps(how, d, n) { yield in1(how, d); yield rec(how, d, n); yield 1 }
	function gens(how, d, n) { var s = 0; for (var v of steps(how, d, n)) s += v; return s }
	function each(how, d, n) { return [1, 2].map(function (x) { return x === 2 ? rec(how, d, n) : in1(how, x) })[1] }
	function caught(how, d, n) { try { return rec(how, d, n) } catch (e) { return e.message.length + in1(0, n) } }
	function leaves(how, n) { var s = 0; for (var i = 0; i < 9; i++) s += i & n; return s + (how === 1 ? look(n) : objs[how === 2 ? n % 7 : 0].v) }
	function edge(how, d, n) { return (d === 0 ? leaves(how, n) : edge(how, d - 1, n)) + in1(how, d) }
	var fs = [rec, via, loops, gens, each, caught, edge]
	function under(k, f, how, d, n) { return k > 0 ? under(k - 1, f, how, d, n) + 1 : f(how, d, n) + 1 }
	function natively(k, f, how, d, n) { return k > 0 ? natively(k - 1, f, how, d, n) + 1 : fs[f](how, d, n) + 1 }
	function one(k, f, how, d, n) {
		try { return natively(k, f, how, d, n) } catch (e) { return e.name + ': ' + e.message }
	}
	function other(k, f, how, d, n) {
		try { return under(k, fs[f], how, d, n) } catch (e) { return e.name + ': ' + e.message }
	}
	function all(from, to, step, how) {
		var s = ''
		for (var k = from; k <= to; k += step) for (var f = 0; f < fs.length; f++)
			s += one(k, f, how, k % 5, k) + ',' + other(k, f, how, 2 + k % 3, k) + ';'
		return s
	}`

// jitAgreeWarm has src's functions compiled in r, under and other but
// interpreted.
func jitAgreeWarm(t *testing.T, want, r *Runtime, src string) {
	t.Helper()
	jitLimitRun(t, want, r, src)
	jitClosureOfForTest(t, r, "under").closureCode.jitRegRefused = true
	jitClosureOfForTest(t, r, "other").closureCode.jitRegRefused = true
	for range 3 {
		jitLimitRun(t, want, r, "all(1, 30, 1, 0)")
	}
}

// jitAgreeDiffer runs their functions at each depth from back below
// limit n to one past it, all in one script, twice for each way to leave,
// and says which answers are not the interpreter's.
func jitAgreeDiffer(t *testing.T, want, r *Runtime, back int) {
	t.Helper()
	show := func(r *Runtime, src string) string {
		v, err := r.Run(compileForTest(t, src))
		return regNativeShow(r, v, err)
	}
	n, bad := r.maxFrames, 0
	var wants [5]string // the interpreter's, the same in both rounds
	for round := range 2 {
		for how := range 5 {
			src := fmt.Sprintf("all(%d, %d, 1, %d)", n-back, n+1, how)
			if round == 0 {
				wants[how] = show(want, src)
			}
			w, g := strings.Split(wants[how], ";"), strings.Split(show(r, src), ";")
			for i := range min(len(w), len(g)) {
				if w[i] == g[i] {
					continue
				}
				if bad++; bad < 6 {
					t.Errorf("round %d, how %d, answer %d of %d: %s with the JIT, %s without", round, how, i, len(w), g[i], w[i])
				}
			}
			if len(w) != len(g) {
				t.Errorf("round %d, how %d: %d answers with the JIT, %d without", round, how, len(g), len(w))
			}
			if round == 0 {
				jitLimitRun(t, want, r, fmt.Sprintf("all(1, 30, 3, %d)", how))
			}
		}
	}
	if bad != 0 {
		t.Errorf("%d answers differ", bad)
	}
}

// TestJITDepthLimitOrdinaryStack has recursions through code that inlines
// its callees end, on the ordinary value stack, at the depth the
// interpreter's end at: the frames' limit. Where the build checks
// (builtToCheck) all code is compiled in the background, where the same code
// is made.
func TestJITDepthLimitOrdinaryStack(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, bg := range []bool{false, true} {
		if builtToCheck() && !bg {
			continue
		}
		t.Run(fmt.Sprintf("bg=%v", bg), func(t *testing.T) {
			t.Parallel()
			want, r := jitLimitRuntimesOf(t, Config{MaxCallDepth: 1000}, bg, nil)
			jitAgreeWarm(t, want, r, jitAgreeStackSrc)
			// The calls below one and other go 20 deep at the most: further from
			// the limit none meets it.
			jitAgreeDiffer(t, want, r, 24)
		})
	}
}

// TestJITDepthLimitFramelessComparison has a comparison function that needs
// no frame of its own refused one at the limit, as it is refused where it
// has one.
func TestJITDepthLimitFramelessComparison(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "leaves" }
			})
			nativeForTest(t, native)
			want, r := jitLimitRuntimesInlining(t, 100, false, nil)
			jitAgreeWarm(t, want, r, jitAgreeSortSrc)
			jitAgreeDiffer(t, want, r, 16)
		})
	}
}

// TestDepthLimitOneAnswer has a recursion to each depth about the limit end
// in a call that needs no frame, or one, made each way a script or a built-in
// makes one: at which depth it is refused is the same on the native handlers
// and on the Go table, with the JIT and without. A plain call of a function
// that needs no frame is not among them: the native handlers answer it one
// level past the limit always, and the Go table until it has given up on the
// function's body (pureMiss) and enters it with a frame.
func TestDepthLimitOneAnswer(t *testing.T) {
	t.Parallel()
	const src = `
		function less(a, b) { return a - b }
		function framed(a, b) { var s = 0; for (var i = 0; i < 2; i++) s += a - b; return s }
		function C(x) { this.x = x }
		var id = function (x) { return x }, five = () => 5, o = {get g() { return 1 }, set s(v) {}}
		var kinds = {
			framed: () => framed(2, 1),
			call: () => less.call(null, 2, 1), apply: () => less.apply(null, [2, 1]), bound: () => less.bind(null, 2)(1),
			sort: () => [2, 1].sort(less), sortFramed: () => [2, 1].sort(framed), typedSort: () => new Int8Array([2, 1]).sort(less),
			map: () => [2, 1].map(id), mapConst: () => [1].map(five), forEach: () => [1].forEach(less), reduce: () => [2, 1].reduce(less),
			from: () => Array.from([1], id), setEach: () => new Set([1]).forEach(id), ctor: () => new C(1), getter: () => o.g,
			setter: () => { o.s = 1 }, toPrim: () => +{valueOf: five}, replace: () => 'a'.replace('a', five), json: () => JSON.stringify({a: 1}, less),
		}
		function at(k, f) { if (k === 0) { try { f(); return 1 } catch (e) { return 0 } } var v = at(k - 1, f); return v }
		function deepest(f) {
			var last = 0
			for (var k = 150; k < 205; k++) { try { if (at(k, f)) last = k } catch (e) { break } }
			return last
		}
		function all() { var s = ''; for (var n in kinds) s += n + ' ' + deepest(kinds[n]) + ', '; return s }`
	var want string
	for _, c := range []struct {
		name        string
		jit, native bool
	}{{"native", false, true}, {"Go table", false, false}, {"JIT", true, true}, {"JIT, Go table", true, false}} {
		r := newTestRuntime(t, Config{MaxCallDepth: 200, JIT: c.jit}.withNative(c.native))
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		for round := range 3 {
			v, err := r.Run(compileForTest(t, "all()"))
			if err != nil {
				t.Fatal(err)
			}
			got := r.strGo(v.String())
			if want == "" {
				want = got
			}
			if got != want {
				t.Errorf("%s, round %d:\n got %s\nwant %s", c.name, round, got, want)
			}
		}
	}
	t.Log(want)
}

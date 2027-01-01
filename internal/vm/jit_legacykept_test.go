//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// legacyKeptCalls are the ways a function f, given a and b, calls g: with the
// arguments their names say, one less, as many as or more than g has
// parameters. o is an object, S1 and S2 values no call of g's here passes
// but the longer call the test may make first.
var legacyKeptCalls = []struct{ name, src string }{
	{"call", "function f(a, b) { return g.call(o, a, b) }"},
	{"callNone", "function f(a, b) { return g.call(o) }"},
	{"callNoThis", "function f(a, b) { return g.call() }"},
	{"callOne", "function f(a, b) { return g.call(o, a) }"},
	{"callMany", "function f(a, b) { return g.call(o, a, b, a, b, a, b) }"},
	{"callUsed", "function f(a, b) { var r = g.call(o, a, b); r += g.call(o, b); return r }"},
	{"callLoop", "function f(a, b) { var r = ''; for (var i = 0; i < 3; i++) r += g.call(o, i, b); return r }"},
	{"callPrimitive", "function f(a, b) { return g.call(a, b) }"},
	{"callEach", "function f(a, b) { return [g, h, g, k][a & 3].call(o, a) }"},
	{"callMade", "function f(a, b) { var g2 = function (p) { return args(g2) }; return g2.call(o, a) }"},
	{"callMany2", "function mk() { return function g2(p) { return args(g2) } } var gs = [mk(), mk(), mk(), mk(), mk(), mk(), mk()]; function f(a, b) { return gs[a % 7].call(o, a) }"},
	{"callFromGetter", "var box = { get g() { return g } }; function f(a, b) { return box.g.call(o, a) }"},
	{"callIsGetter", "Object.defineProperty(g, 'call', { get() { return Function.prototype.call } }); function f(a, b) { return g.call(o, a) }"},
	{"callInConstructor", "function K(a, b) { this.r = g.call(this, a) } function f(a, b) { return new K(a, b).r }"},
	// Function.prototype.apply, of the caller's arguments and an array's.
	{"apply", "function f(a, b) { return g.apply(this, arguments) }"},
	{"applyUsed", "function f(a, b) { var r = g.apply(this, arguments); return r + 1 }"},
	{"applyAssigned", "function f(a, b) { a = 'n'; return g.apply(this, arguments) }"},
	{"applyMore", "function f1(a) { return g.apply(this, arguments) } function f(a, b) { return f1(a, b, a, b) }"},
	{"applyNone", "function f1() { return g.apply(this, arguments) } function f(a, b) { return f1() }"},
	{"applyTwice", "function f1() { return g.apply(this, arguments) } function f2() { return f1.apply(this, arguments) } function f(a, b) { return f2(a) + f2(a, b, a) }"},
	{"applyInConstructor", "function K() { this.r = g.apply(this, arguments) } function f(a, b) { return new K(a, b).r }"},
	{"applyMethod", "function K() { this.init.apply(this, arguments) } K.prototype.init = function () { this.r = g.apply(this, arguments) }; function f(a, b) { return new K(a, b).r }"},
	{"applyEach", "function f(a, b) { return [g, h, g, k][a & 3].apply(this, arguments) }"},
	{"applyArray", "function f(a, b) { return g.apply(o, [a]) }"},
	{"applyNothing", "function f(a, b) { return g.apply(o) }"},
	// Call, called by call and apply.
	{"callCall", "function f(a, b) { return f.call.call(g, o, a) }"},
	{"callApply", "function f(a, b) { return f.call.apply(g, [o, a]) }"},
	{"callCallArguments", "function f1() { return f.call.apply(g, arguments) } function f(a, b) { return f1(o, a) }"},
	// Callbacks, of the built-ins native code makes loops of and others.
	{"callCallback", "function f(a, b) { return [a].map(f.call, g)[0] }"},
	{"callback", "function f(a, b) { return [a].map(g)[0] }"},
	{"callbackMore", "function f(a, b) { return [a].map(g, o, b, b, b)[0] }"},
	{"callbackReduce", "function f(a, b) { return [a, b, a].reduce(g) }"},
	{"callbackFilter", "function f(a, b) { var r = ''; [a, b].filter(function own(p, q, s, u) { r += args(own); return true }); return r }"},
	{"callbackForEach", "function f(a, b) { var r = ''; [a, b].forEach(function own(p, q, s) { r += args(own) + g.call(o, p) }); return r }"},
	{"callbackTyped", "var ta = new Int32Array(3); function f(a, b) { var r = ''; ta.forEach(function own(p, q, s) { r += args(own) }); return r }"},
	{"callbackSort", "function f(a, b) { var r = ''; [3, 1, 2].sort(function own(p, q) { r += args(own); return p - q }); return r }"},
	{"callbackMap", "var m = new Map([[1, 2], [3, 4]]); function f(a, b) { var r = ''; m.forEach(function own(p, q, s) { r += args(own) }); return r }"},
	{"callbackReplace", "function f(a, b) { return 'xyx'.replace(/x/g, g) }"},
	// Reflect.apply and a bound function's call, and call bound.
	{"reflect", "function f(a, b) { return Reflect.apply(g, o, [a]) }"},
	{"reflectArguments", "function f(a, b) { return Reflect.apply(g, o, arguments) }"},
	{"bound", "var bg = g.bind(o, 's'); function f(a, b) { return bg(a) }"},
	{"boundCall", "var bg = f.call.bind(g); function f(a, b) { return bg(o, a) }"},
	// Ordinary calls, a super's call of a function, and an accessor's.
	{"plain", "function f(a, b) { return g(a) }"},
	{"plainMany", "function f(a, b) { return g(a, b, a, b, a, b) }"},
	{"method", "o.g = g; function f(a, b) { return o.g(a, b) }"},
	{"spread", "function f(a, b) { return g(...[a, b]) }"},
	{"spreadArguments", "function f(a, b) { return g(...arguments) }"},
	{"construct", "function G(p) { this.r = args(G) } function f(a, b) { return new G(a, b).r }"},
	{"super", "function G(p) { this.r = args(G) } class D extends G { constructor(a, b) { super(a, b, a) } } function f(a, b) { return new D(a, b).r }"},
	{"superForward", "function G(p) { this.r = args(G) } class D extends G {} function f(a, b) { return new D(a, b).r }"},
	{"accessor", "var box = { get g() { return args(Object.getOwnPropertyDescriptor(box, 'g').get) }, set s(v) { seen = args(Object.getOwnPropertyDescriptor(box, 's').set) } }; function f(a, b) { box.s = a; return seen + box.g }"},
}

// legacyKeptCallees are g: of no, fewer, as many and more parameters than its
// calls pass, giving what f.arguments, or its own arguments object, is.
var legacyKeptCallees = []struct{ name, src string }{
	{"none", "function g() { return args(g) }"},
	{"one", "function g(p) { return args(g) }"},
	{"four", "function g(p, q, r, s) { return args(g) }"},
	{"itself", "function g(p, q) { return show(g.arguments) }"},
	{"twice", "function g(p) { var r = args(g); big(); return r + args(g) }"},
	{"deeper", "function via(x) { return args(g) } function g(p, q, r) { return via(p) + via(q) }"},
	{"assigned", "function g(p, q, r) { r = S1; q = S2; return args(g) }"},
	{"local", "function g(p, q) { var l = S1, m = S2; var r = args(g); if (l !== S1 || m !== S2) r += 'local'; return r }"},
	{"captured", "function g(p, q) { var c = () => q; return args(g) + show([c()]) }"},
	{"again", "function g(p, q) { if (p === 'in') return args(g); return args(g) + g.call(o, 'in') + g('in', q, S1) + args(g) }"},
	{"arguments", "function g(p, q) { return args(g) + show(arguments) }"},
	{"argumentsLength", "function g(p) { return args(g) + arguments.length }"},
	{"strict", "function g(p, q) { 'use strict'; return args(g) }"},
	{"leaf", "function g(p) { return p }"},
}

// TestJITLegacyKeptArguments holds that f.arguments, under WithNodeQuirks, is the
// arguments of f's call and no other's -- as many, each the one passed, or
// what a parameter is now -- however the call was made, as the interpreter
// has it: with fewer, as many and more than f's parameters, after a longer
// call of f by the same caller, whose arguments past the parameters the
// runtime may still hold, f calling itself, and read by a function f calls.
func TestJITLegacyKeptArguments(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const show = `
		function show(a) {
			if (!a) return String(a)
			var s = a.length + '('
			for (var i = 0; i < a.length; i++) s += (a[i] === S1 ? 'S1' : a[i] === S2 ? 'S2' : a[i] === o ? 'o' : typeof a[i] === 'object' ? typeof a[i] : a[i]) + ','
			return s + ')'
		}
	`
	const setup = `
		var S1 = { S: 1 }, S2 = { S: 2 }, o = {}, seen = ''
		function big() { var t = 0; for (var i = 0; i < 3; i++) t += i; return t }
		function args(f) { var a; try { a = f.arguments } catch (e) { return e.name } big(); return show(a) }
		function h(p, q, r) { return 'h' + args(h) }
		function k() { return 'k' + args(k) }
		function times(n) {
			var t = 0, s = ''
			for (var i = 0; i < n; i++) {
				var r = String(run(i & 255, 'b'))
				for (var j = 0; j < r.length; j++) t = (t * 31 + r.charCodeAt(j)) | 0
				if (i % 97 === 0) s = r
			}
			return t + ' ' + s
		}
	`
	// The whole of it is some 80 s of CPU. A short run has each pair of a call and a
	// callee in one of the three modes, all three for each call and each callee, and
	// so has one under the collector's stress, which takes ten times as long, and one
	// under checkptr, where a pair in its other two modes makes its pointers as other
	// pairs do in these. Under checkptr, and where each compile and each call of Go is
	// checked at length (quickjs_verify), a pair is also in one of the two orders of
	// calls alone, so that each call and each callee has the six of a mode and an order.
	//
	// What is not tested is not paid for in each of the 4,000 runs: the interpreter
	// answers once for all the rounds of as many turns, and show, which took as long to
	// compile and run as all the rest, is Go's. But where every seventh exit breaks the
	// code off, show is the script's, since its exits have a part in which seventh:
	// with Go's two of the 1,364 cases that an engine before the arguments of native
	// calls were kept fails were not met.
	some := testing.Short() || !countsJudged() || verifyShapes || builtWithCheckptr()
	for i, call := range legacyKeptCalls {
		for l, first := range []struct{ name, src string }{
			{"", "function run(a, b) { return f(a, b) }"},
			{"/longerFirst", "function run(a, b) { g(a, S1, S2, S1, S2); return f(a, b) + (g.call(o, a, S1, S2, S1, S2) ? f(a, b) : '') }"},
		} {
			t.Run(call.name+first.name, func(t *testing.T) {
				t.Parallel()
				for j, g := range legacyKeptCallees {
					if (verifyShapes || builtWithCheckptr()) && l != (i+j/3)%2 {
						continue
					}
					t.Run(g.name, func(t *testing.T) {
						t.Parallel()
						src, answers := setup+g.src+"\n"+call.src+"\n"+first.src, map[string]string{}
						for k, s := range []jitStressConfig{{}, {threshold: true}, {threshold: true, budget: 3, deopt: 7}} {
							if some && k != (i+j)%3 {
								continue
							}
							n := "times(40)"
							if !s.threshold && countsJudged() {
								n = "times(200)"
							}
							want, ok := answers[n]
							if !ok {
								r := newTestRuntime(t, Config{NodeQuirks: true})
								legacyShowForTest(r)
								legacyRunForTest(t, r, src)
								want = legacyRunForTest(t, r, n)
								answers[n] = want
							}
							r := jitRuntimeForTest(t, Config{JIT: true, NodeQuirks: true})
							r.jitStress = s
							if !s.threshold {
								// Without the threshold's stress the calls' feedback
								// is of some runs, as by default, but of fewer.
								r.jitCallThreshold, r.jitICThreshold = 30, 30
							}
							if s.deopt != 0 {
								legacyRunForTest(t, r, show)
							} else {
								legacyShowForTest(r)
							}
							legacyRunForTest(t, r, src)
							for round := range 3 {
								if got := legacyRunForTest(t, r, n); got != want {
									t.Fatalf("%+v round %d (%s): got %s, interpreter %s", s, round, n, got, want)
								}
							}
						}
					})
				}
			})
		}
	}
}

// legacyRunForTest is what src gives in r, as a string.
func legacyRunForTest(t *testing.T, r *Runtime, src string) string {
	t.Helper()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	s, err := r.ToString(v)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Clone(r.strGo(s))
}

// legacyShowForTest gives r TestJITLegacyKeptArguments' show as a function of Go's.
func legacyShowForTest(r *Runtime) {
	get := func(r *Runtime, o Object, key string) (Value, error) {
		return r.getProp(o, r.atoms.intern(key), Obj(o))
	}
	show := func(r *Runtime, _ Value, args []Value) (Value, error) {
		if !args[0].IsObject() {
			s, err := r.ToString(args[0])
			return Str(s), err
		}
		length, err := get(r, args[0].Object(), "length")
		if err != nil {
			return Undefined, err
		}
		named := map[Value]string{}
		for _, name := range []string{"S1", "S2", "o"} {
			v, err := get(r, r.global, name)
			if err != nil {
				return Undefined, err
			}
			named[v] = name
		}
		b := []byte(fmt.Sprintf("%v(", length.Number()))
		for i := range int(length.Number()) {
			v, err := get(r, args[0].Object(), strconv.Itoa(i))
			if err != nil {
				return Undefined, err
			}
			if name := named[v]; name != "" {
				b = append(b, name...)
			} else if v == Null || v.IsObject() && r.objFn(v.Object()) == nil {
				b = append(b, "object"...)
			} else {
				s, err := r.ToString(v)
				if err != nil {
					return Undefined, err
				}
				b = append(b, r.strGo(s)...)
			}
			b = append(b, ',')
		}
		return Str(r.newString(string(append(b, ')')))), nil
	}
	r.objSetOwnRaw(r.global, r.atoms.intern("show"), Obj(r.newNativeFunc("show", 1, show)), propDefault)
}

// TestJITLegacyCallsNative holds that native code calls a function itself,
// with no call of Go, WithNodeQuirks as without it, whether f.arguments of it
// counts the call's arguments (legacyKept) or not.
func TestJITLegacyCallsNative(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, g := range []struct {
		name, src string
		quirks    bool
	}{
		{"sloppy", "function g(p, q) { return big(p) }", false},
		{"sloppy, quirks", "function g(p, q) { return big(p) }", true},
		{"strict, quirks", "function g(p, q) { 'use strict'; return big(p) }", true},
		{"arguments, quirks", "function g(p, q) { return big(arguments[0]) }", true},
	} {
		for _, f := range []string{"return g.call(o, a, b) + 1", "return g.apply(this, arguments) + 1", "nums.forEach(cb); return a + 2"} {
			t.Run(fmt.Sprintf("%s/%s", g.name, f), func(t *testing.T) {
				t.Parallel()
				src := g.src + `
					var nums = [1, 2, 3]
					function cb(p, q, s) { o.t = big(p) }`
				if n := jitGoCallsForTest(t, g.quirks, src, f); n != 0 {
					t.Errorf("%d calls of Go for loop(1000), want 0", n)
				}
			})
		}
	}
}

// TestJITSurplusArgumentsNative holds that native code calls a function
// itself with more arguments than it has parameters, WithNodeQuirks as
// without it, where no f.arguments reads them: a strict function, an arrow, a
// method, one whose frame keeps its arguments -- as the callbacks of an array
// loop are, given three.
func TestJITSurplusArgumentsNative(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		var nums = [1, 2, 3], box = { m(p) { return big(p) } }
		var arrow = p => big(p)
		function strict(p) { 'use strict'; return big(p) }
		function captures(p, q) { 'use strict'; var c = () => q; return big(p) + c() - q }
		function uses(p) { return big(arguments[0]) }`
	for _, f := range []string{
		"return arrow(a, b) + 1",
		"return arrow.call(o, a, b) + 1",
		"return arrow.apply(this, arguments) + 1",
		"return strict(a, b) + 1",
		"return captures(a, b, a) + 1",
		"return box.m(a, b) + 1",
		"return uses(a, b) + 1",
		"nums.map(p => p * 2); return a + 2",
		"nums.forEach(p => { o.t = big(p) }); return a + 2",
		"nums.forEach(strict); return a + 2",
		"nums.forEach(uses); return a + 2",
		"nums.reduce((p, q) => p + q, 0); return a + 2",
	} {
		for _, quirks := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/quirks=%v", f, quirks), func(t *testing.T) {
				t.Parallel()
				if n := jitGoCallsForTest(t, quirks, src, f); n != 0 {
					t.Errorf("%d calls of Go for loop(1000), want 0", n)
				}
			})
		}
	}
}

// TestJITManyArgumentsPastKeep is TestManyArgumentsPastKeep for native code.
func TestJITManyArgumentsPastKeep(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, quirks := range []bool{false, true} {
		r := jitRuntimeForTest(t, Config{JIT: true, NodeQuirks: quirks})
		r.jitStress = jitStressConfig{threshold: true}
		legacyManyArgsForTest(t, r)
	}
}

// jitGoCallsForTest is how many calls of Go native code makes in 1,000 calls
// of a function f(a, b), its body f, that gives a + 2, once the code has
// settled: src's functions beside it, big, a callee of x that is no leaf and
// gives x + 1, and o, an object. Under QJS_JIT_STRESS's break, which adds
// calls of Go of its own, it is 0.
func jitGoCallsForTest(t *testing.T, quirks bool, src, f string) int {
	t.Helper()
	r := jitRuntimeForTest(t, Config{JIT: true, NodeQuirks: quirks})
	jitDefaultsForTest(r)
	if _, err := r.Run(compileForTest(t, `
		var o = {}
		function big(x) { 'use strict'; try { if (x < 0) throw x } finally { x++ } return x }
		`+src+`
		function f(a, b) { try { `+f+` } finally { o.n = a } }
		function loop(n) { let s = 0; for (let i = 0; i < n; i++) s += f(i, 2); return s }
	`)); err != nil {
		t.Fatal(err)
	}
	for range 40 {
		if _, err := r.Run(compileForTest(t, "loop(200)")); err != nil {
			t.Fatal(err)
		}
	}
	calls := func() (n int) {
		for _, e := range r.jit.regCache {
			if e != nil && e.life != nil {
				n += int(e.life.ssaStats.goCalls)
			}
		}
		return n
	}
	before, ran := calls(), jitRanForTest(t, r)
	v, err := r.Run(compileForTest(t, "''+loop(1000)"))
	if err != nil {
		t.Fatal(err)
	}
	ran()
	if got, want := r.strGo(v.String()), fmt.Sprint(1000*999/2+2000); got != want {
		t.Fatalf("loop(1000) = %s, want %s", got, want)
	}
	if r.jitTest.breaks != nil {
		return 0
	}
	return calls() - before
}

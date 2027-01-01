//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// operatorForms are the operators whose operands a conversion may run
// script for: a name, the expression of x and y, and the register
// instruction it is.
var operatorForms = []struct{ name, expr, reg string }{
	{"add", "x + y", "add"}, {"sub", "x - y", "sub"}, {"mul", "x * y", "mul"},
	{"div", "x / y", "bin"}, {"mod", "x % y", "bin"}, {"pow", "x ** y", "bin"},
	{"and", "x & y", "bit_and"}, {"or", "x | y", "bit_or"}, {"xor", "x ^ y", "bit_xor"},
	{"shl", "x << y", "shl"}, {"shr", "x >> y", "shr"}, {"ushr", "x >>> y", "ushr"},
	{"addi", "x + 3", "add_imm"}, {"subi", "x - 3", "sub_imm"}, {"muli", "x * 3", "mul_imm"},
	{"andi", "x & 6", "and_imm"}, {"ori", "x | 6", "or_imm"}, {"xori", "x ^ 6", "xor_imm"},
	{"shli", "x << 2", "shl_imm"}, {"shri", "x >> 1", "shr_imm"}, {"ushri", "x >>> 1", "ushr_imm"},
	{"neg", "-x", "unary"}, {"pos", "+x", "unary"}, {"not", "~x", "unary"},
	{"inc", "(++x, x)", "inc"}, {"dec", "(--x, x)", "dec"},
	{"postinc", "(z = x++, show(z) + show(x))", "post_inc"}, {"postdec", "(z = x--, show(z) + show(x))", "post_dec"},
	{"add32", "(x + y) | 0", "add_i32"}, {"sub32", "(x - y) | 0", "sub_i32"}, {"int32", "x | 0", "or_imm"},
	{"addi32", "(x + 3) | 0", "add_imm_i32"}, {"subi32", "(x - 3) | 0", "add_imm_i32"},
	{"append", "(z = 'q', z += y, z += x, z)", "append"}, {"prepend", "(z = 'q', z = y, z = 'p' + x + z, z)", "append"}, {"upvalue", "(up = x, up += y, up)", "add"},
	{"lt", "(x < y ? 1 : 2)", ""}, {"le", "(x <= y ? 1 : 2)", ""}, {"gt", "(x > y ? 1 : 2)", ""}, {"ge", "(x >= y ? 1 : 2)", ""}, {"eq", "(x == y ? 1 : 2)", ""},
	{"ltvalue", "x < y", ""}, {"gevalue", "x >= y", ""}, {"lti", "(x < 6 ? 1 : 2)", ""}, {"gei", "x >= 6", ""},
}

// operatorSetup has each operator in a function of its own (own_NAME, in a
// loop of the run's own level; f_NAME, a callee; try_NAME, one whose level
// catches), and operands of every kind of conversion, each noting in log
// what it was asked, and in what order.
func operatorSetup() string {
	var b strings.Builder
	b.WriteString(`
var log = "";
function V(v) { this.v = v }
V.prototype.valueOf = function () { log += "v" + typeof this.v + ";"; return this.v };
V.prototype.toString = function () { log += "s;"; return "str" };
var swap = { v: 6, valueOf() { return this.v } };
var kinds = {
	number: 5, minus: -7.5, nan: NaN, zero: -0, inf: -Infinity, huge: 2 ** 70, string: "12", word: "x", nil: null, undef: undefined, yes: true, big: 10n, symbol: Symbol("q"),
	counts: new V(3), counts2: new V(-2.5), givesString: new V("21"), givesBig: new V(4n), givesNil: new V(null), givesSymbol: new V(Symbol("z")),
	pure: { valueOf() { return 9 } },
	object: { valueOf() { log += "o;"; return {} }, toString() { log += "t;"; return "8" } },
	neither: { valueOf() { log += "o;"; return {} }, toString() { log += "t;"; return [] } },
	hinted: { [Symbol.toPrimitive](h) { log += h + arguments.length + (this === kinds.hinted) + ";"; return h == "number" ? 6 : "7" } },
	hintedObject: { [Symbol.toPrimitive](h) { log += h + ";"; return {} } },
	hintNil: { [Symbol.toPrimitive]: null, valueOf() { log += "n;"; return 2 } },
	hintBad: { [Symbol.toPrimitive]: 1 },
	date: new Date(86400000), named: { toString() { log += "w;"; return "name" } }, bare: Object.create(null), list: [3], func: function () { },
	throws: { valueOf() { log += "!;"; throw new RangeError("bad") } }, getter: { get valueOf() { log += "g;"; return () => 11 } },
	changes: { valueOf() { log += "c;"; swap.v = 100; return 1 } }, swap: swap,
};
var names = Object.keys(kinds);
function show(v) { return typeof v + ":" + (typeof v == "symbol" ? "" : Object.is(v, -0) ? "-0" : String(v)) }
function one(f, a, b) {
	log = ""; swap.v = 6;
	try { return show(f(kinds[a], kinds[b])) + "|" + log } catch (e) { return e.name + ":" + e.message + "|" + log }
}
function all(f, a) { var out = a; for (var i = 0; i < names.length; i++) out += " " + names[i] + "=" + one(f, a, names[i]); return out }
`)
	for _, o := range operatorForms {
		if o.name == "upvalue" {
			// up is a binding the functions capture.
			b.WriteString("var f_upvalue, own_upvalue, try_upvalue; (function () { var up;\n")
		}
		name := o.name
		if name == "upvalue" {
			name = "upvalue_"
		}
		fmt.Fprintf(&b, "function f_%s(x, y) { var z; return %s }\n", name, o.expr)
		fmt.Fprintf(&b, "function own_%s(x0, y) { var s, z; for (var i = 0; i < 2; i++) { var x = x0; s = %s } return s }\n", name, o.expr)
		fmt.Fprintf(&b, "function try_%s(x, y) { var k = 1, z; try { k = 2; return %s } catch (e) { return k + e.name + ':' + e.message } }\n", name, o.expr)
		if o.name == "upvalue" {
			b.WriteString("f_upvalue = f_upvalue_; own_upvalue = own_upvalue_; try_upvalue = try_upvalue_ })();\n")
		}
		fmt.Fprintf(&b, "function in_%s(x, y) { return f_%s(x, y) }\n", o.name, o.name)
		fmt.Fprintf(&b, "function warm_%s(n) { var s; for (var i = 0; i < n; i++) { s = in_%s(kinds.counts, kinds.counts2); s = own_%s(kinds.counts, kinds.pure); s = try_%s(kinds.counts, kinds.counts2) } log = ''; return show(s) }\n",
			o.name, o.name, o.name, o.name)
	}
	return b.String()
}

// Every operator of every pair of operands answers, throws and converts in
// order as the interpreter does -- in a callee's level, in the run's own,
// and in one that catches -- with the code compiled for objects that
// convert by a method that stores, the collector idle and marking, and with
// every third exit made a deoptimization.
func TestJITOperators(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := operatorSetup()
	for _, mode := range []struct {
		name    string
		marking bool
		stress  jitStressConfig
	}{{name: "marking=false"}, {name: "marking=true", marking: true}, {name: "deopt=3", stress: jitStressConfig{deopt: 3}}} {
		if mode.marking && !slices.Contains(jitMarkingModes(), true) {
			continue
		}
		for _, o := range operatorForms {
			t.Run(o.name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()
				if mode.marking {
					jitMarkingForTest(t)
				}
				var rounds []string
				for range 4 {
					for range 3 {
						rounds = append(rounds, "warm_"+o.name+"(400)")
					}
					for _, form := range []string{"in", "own", "try"} {
						rounds = append(rounds, "names.map(a => all("+form+"_"+o.name+", a)).join('\\n')")
					}
				}
				r := jitAgreesForTestWith(t, mode.stress, setup, rounds...)
				if n := r.RegNativeStats().Entries; n == 0 {
					t.Error("no native code ran")
				}
				if o.reg != "" && !slices.ContainsFunc(jitGlobalClosure(r, "f_"+o.name).reg.rc.Code, func(w bytecode.RInstr) bool { return w.Op().String() == o.reg }) {
					t.Errorf("%s is not made by %s", o.expr, o.reg)
				}
			})
		}
	}
}

// operatorEffectSetup's conversions do what reaches past the operator:
// read the stack trace, write a binding the operator's level reads, call
// the level's function again, change what its code was compiled for, call
// in tail position, and throw past the level.
const operatorEffectSetup = `
var traces = {}, limit = 0, kept = { m: 1 };
var tracer = { valueOf() { traces[new Error("e").stack] = 1; return 2 } };
function traced(a, b) { return a -
	b }
function trace(n) { var s = 0; for (var i = 0; i < n; i++) s += traced(tracer, 1) + traced(5, tracer); return s + Object.keys(traces).join("#") }
function captured(n) {
	var x = 0, s = 0, o = { valueOf() { x += 3; return x } };
	for (var i = 0; i < n; i++) { s = (s + x - o * x) % 1009; x = x % 50 }
	return s + ":" + x;
}
var again = { valueOf() { if (limit++ < 3) { var v = depth(again, limit); return v } limit = 0; return 1 } };
function depth(a, b) { return a * 2 + b }
function reenter(n) { var s = 0; for (var i = 0; i < n; i++) { limit = 0; s = (s + depth(again, i)) % 10007 } return s }
var turns = 0;
var breaks = { valueOf() { if (++turns % 97 == 0) kept = { ["k" + turns]: turns, m: turns }; return turns } };
function relies(a) { var x = kept.m; return a - x + kept.m }
function broken(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + relies(breaks)) % 10007; return s }
function last(o) { "use strict"; return o.n + 1 }
var tails = { n: 4, valueOf() { "use strict"; return last(this) } };
function tail(n) { var s = 0; for (var i = 0; i < n; i++) s += tails - i; return s }
var thrown = 0;
var throwing = { valueOf() { if (++thrown % 5 == 0) throw new TypeError("t" + thrown); return 1 } };
function past(a) { return a + 1 }
function outside(n) { var s = ""; for (var i = 0; i < n; i++) try { past(throwing) } catch (e) { s = e.message + e.stack.split("\n").length } return s }
function tracedStep(a) { var b =
	a++; ++a; return b + a - -b }
function traceStep(n) { var s = 0; for (var i = 0; i < n; i++) s += tracedStep(tracer) + tracedStep(5); return s + Object.keys(traces).join("#") }
function capturedStep(n) {
	var x = 0, s = 0, y = 0, z = 0, o = { valueOf() { x = 40 + y % 7; return y } };
	for (var i = 0; i < n; i++) { x = o; z = x++; s = (s * 3 + z * x) % 1009; x = o; s += ++x; x = o; s += -x + x; y++ }
	return s + ":" + x + ":" + z;
}
var againStep = { valueOf() { if (limit++ < 3) { var v = steps(againStep, limit); return v } limit = 0; return 1 } };
function steps(a, b) { var c = a++; b += -a; var d = ++a; return c * 5 + b + d }
function reenterStep(n) { var s = 0; for (var i = 0; i < n; i++) { limit = 0; s = (s + steps(againStep, i) + steps(i, i)) % 10007 } return s }
function reliesStep(a, b, c) { var x = kept.m, y = a++, z = kept.m; var u = ++b, v = kept.m, w = ~c; return y - x + z + a * u + v - w + kept.m }
function brokenStep(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + reliesStep(breaks, breaks, breaks)) % 10007; return s }
function caughtStep(o) {
	var a = o, b = "kept", s = "";
	try { b = a++; s += b + ":" + a } catch (e) { s += e.message + b + (a === o) }
	a = o;
	try { b = ++a; s += b + ":" + a } catch (e) { s += e.message + b + (a === o) }
	a = o;
	try { b = -a; s += b } catch (e) { s += e.message + b + (a === o) }
	return s;
}
function caughtSteps(n) { var s = ""; for (var i = 0; i < n; i++) s = caughtStep(throwing) + caughtStep(i) + s.length; return s }
function pastStep(a) { var b = a++; return b + a }
function outsideStep(n) { var s = ""; for (var i = 0; i < n; i++) try { s = "" + pastStep(throwing) } catch (e) { s = e.message + e.stack.split("\n").length } return s }
var kindsStep = [tracer, "7", 3.5, { valueOf() { return "0x10" } }, null, 9n, { valueOf() { return 4n } }, { valueOf() { return -0 } }, "z", true, new Date(5)];
function mixedStep(n) {
	var s = "";
	for (var i = 0; i < n; i++) { var x = kindsStep[i % kindsStep.length], y = x++, z = x--; var w = typeof y + String(y) + String(z) + Object.is(y, -0) + String(--x); if (i >= n - kindsStep.length) s += w + " " }
	return s;
}
function args() { return arguments[0] - arguments.length }
function counted(n) { var s = 0; for (var i = 0; i < n; i++) s += args(tracer, i); return s }
`

// What a conversion sees and does past its operator is the interpreter's:
// the frames and positions of a stack trace it takes, the bindings it
// writes, a call again of the level's function, code of the level's it
// makes invalid, a call in tail position, a throw past the level.
func TestJITOperatorEffects(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		for _, call := range []string{"trace(300)", "captured(500)", "reenter(300)", "broken(500)", "tail(400)", "outside(200)", "counted(300)",
			"traceStep(300)", "capturedStep(500)", "reenterStep(300)", "brokenStep(500)", "caughtSteps(200)", "outsideStep(200)", "mixedStep(600)"} {
			t.Run(fmt.Sprintf("%s/marking=%v", call, marking), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				var rounds []string
				for range 12 {
					rounds = append(rounds, call)
				}
				jitAgreesForTest(t, operatorEffectSetup, rounds...)
			})
		}
	}
}

// An operator whose operand's valueOf reads a property or is a constant is
// made by the native routine from the method's code, in the run's own level
// and in a callee's alike, with the interpreter's answer; the others convert
// each operand once and in order.
func TestJITOperatorOfLeaves(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The native routine's calls, which the native handlers alone make.
	nativeForTest(t, true)
	const setup = `
		class Money { constructor(v) { this.v = v } valueOf() { return this.v } }
		const pure = new Money(7), half = { valueOf() { return 0.5 } }
		let log = ""
		const a = { valueOf() { log += "a"; return 1 } }, b = { valueOf() { log += "b"; return 2 } }
		const bad = { valueOf() { log += "!"; throw new RangeError("bad") } }
		function own(x, y, n) { let s = 0; for (let i = 0; i < n; i++) s = x - y + (s & 1); return s }
		function sub(x, y) { return x - y }
		function callee(x, y, n) { let s = 0; for (let i = 0; i < n; i++) s = sub(x, y) + (s & 1); return s }
		function caught(f, x, y) { log = ""; try { return f(x, y, 3) + log } catch (e) { return e.name + e.message + log } }`
	for _, marking := range jitMarkingModes() {
		for _, fn := range []string{"own", "callee"} {
			t.Run(fmt.Sprintf("%s/marking=%v", fn, marking), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				r, run := jitTierRuntimeForTest(t, 1, setup)
				for range 5 {
					run(fn + "(pure, half, 2000)")
				}
				made, calls, _ := r.JITCompareCounts()
				run(fn + "(pure, half, 2000)")
				if now, called, _ := r.JITCompareCounts(); now-made < 1900 || called != calls {
					t.Errorf("%d of 2000 subtractions made natively, %d calls", now-made, called-calls)
				}
				run(fmt.Sprintf("caught(%s, a, b)", fn))
				run(fmt.Sprintf("caught(%s, a, bad)", fn))
				run(fmt.Sprintf("caught(%s, bad, b)", fn))
				run(fmt.Sprintf("caught(%s, pure, b)", fn))
				run(fmt.Sprintf("caught(%s, a, 1n)", fn))
			})
		}
	}
}

// A pure valueOf counts as the frame it would have: at the frame limit the
// operator throws where the interpreter's does.
func TestJITOperatorAtFrameLimit(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The native routine's calls, which the native handlers alone make.
	nativeForTest(t, true)
	const src = `
		const o = { valueOf() { return 3 } }
		function sub(x, y) { return x - y }
		function down(k, x) { return k > 0 ? down(k - 1, x) : sub(x, 1) }
		function at(k, x) { try { return "" + down(k, x) } catch (e) { return e.name } }`
	const limit = 40
	answers := func(jit bool) string {
		r := newTestRuntime(t, Config{JIT: jit, MaxCallDepth: limit})
		if jit {
			jitDefaultsForTest(r)
		}
		run := func(src string) string {
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			return r.strGo(v.String())
		}
		run(src + "\n''")
		for range 20 {
			run("for (let i = 0; i < 300; i++) at(5, o); ''")
		}
		if jit && r.RegNativeStats().Entries == 0 {
			t.Error("no native code ran")
		}
		return run(fmt.Sprintf("{ let s = []; for (let k = %d; k < %d; k++) s.push(k + ':' + at(k, o)); s.join(' ') }", limit-8, limit+2))
	}
	want, got := answers(false), answers(true)
	if want != got {
		t.Errorf("with the JIT %s\nthe interpreter's %s", got, want)
	}
	if !strings.Contains(want, ":2 ") || !strings.Contains(want, "RangeError") && !strings.Contains(want, "InternalError") {
		t.Errorf("the depths do not span the limit: %s", want)
	}
}

// An operator or a comparison in a callee its caller inlines is made by the
// native routine from the inlined code, its operands' valueOf called past
// the inlined frames: in the run's own level and in a native callee's, one
// frame inlined deep and two, with the interpreter's answer, its stack
// trace, its throws and its frame limit.
func TestJITOperatorInlined(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The native routine's calls, which the native handlers alone make.
	nativeForTest(t, true)
	const setup = `
		let count = 0, trace = ""
		class Money { constructor(v) { this.v = v } valueOf() { count++; return this.v } }
		const x = new Money(7), y = new Money(0.5), leaf = { valueOf() { return 3 } }
		const tracer = { valueOf() { trace = new Error("e").stack; return 2 } }
		const text = { valueOf() { count++; return "12" } }, big = { valueOf() { count++; return 5n } }
		const other = { valueOf() { count++; return {} }, toString() { return "4" } }
		const bad = { valueOf() { count++; throw new RangeError("bad" + count) } }
		function sub(a, b) { return a - b }
		function less(a, b) { return a < b ? 1 : 2 }
		function add(a, b) { const k = a.v; return a + b + k }
		function outer(a, b) { return sub(a, b) + 1 }
		function own_sub(a, b, n) { let s = 0; for (let i = 0; i < n; i++) s = sub(a, b) + (s & 1); return s }
		function own_less(a, b, n) { let s = 0; for (let i = 0; i < n; i++) s = less(a, b) + (s & 1); return s }
		function own_add(a, b, n) { let s = 0; for (let i = 0; i < n; i++) s = add(a, b) + (s & 1); return s }
		function own_outer(a, b, n) { let s = 0; for (let i = 0; i < n; i++) s = outer(a, b) + (s & 1); return s }
		function in_sub(a, b, n) { return own_sub(a, b, n) }
		function in_less(a, b, n) { return own_less(a, b, n) }
		function in_add(a, b, n) { return own_add(a, b, n) }
		function in_outer(a, b, n) { return own_outer(a, b, n) }
		function caught(f, a, b) { count = 0; trace = ""; let r; try { r = f(a, b, 3) } catch (e) { r = e.name + e.message + e.stack } return typeof r + String(r) + "|" + count + "|" + trace }`
	for _, marking := range jitMarkingModes() {
		for _, level := range []string{"own", "in"} {
			for _, fn := range []string{"sub", "less", "add", "outer"} {
				t.Run(fmt.Sprintf("%s/%s/marking=%v", level, fn, marking), func(t *testing.T) {
					t.Parallel()
					if marking {
						jitMarkingForTest(t)
					}
					r, run := jitTierRuntimeForTest(t, 100, setup)
					name := level + "_" + fn
					for range 8 {
						run(name + "(x, y, 2000)")
					}
					own := jitGlobalClosureForTest(r, "own_"+fn)
					if own.jitReg == nil || own.jitReg.keep == nil || !slices.Contains(own.jitReg.keep.inlined, jitGlobalClosureForTest(r, fn)) {
						t.Fatalf("%s is not inlined in own_%s", fn, fn)
					}
					made, calls, _ := r.JITCompareCounts()
					run(name + "(x, y, 2000)")
					if now, called, _ := r.JITCompareCounts(); now-made < 1850 || called-calls < 3700 {
						countErrorf(t, "%d of 2000 operators made natively, %d calls of 4000", now-made, called-calls)
					}
					for range 3 {
						run(name + "(leaf, leaf, 2000)")
					}
					made, calls, _ = r.JITCompareCounts()
					run(name + "(leaf, leaf, 2000)")
					if now, called, _ := r.JITCompareCounts(); now-made < 1850 || called != calls {
						t.Errorf("%d of 2000 operators of leaves made natively, %d calls", now-made, called-calls)
					}
					for range 2 {
						for _, a := range []string{"x", "leaf", "tracer", "text", "big", "other", "bad", "5", "'q'", "2n"} {
							for _, b := range []string{"y", "leaf", "tracer", "text", "big", "other", "bad", "1", "null"} {
								run(fmt.Sprintf("caught(%s, %s, %s)", name, a, b))
							}
						}
					}
				})
			}
		}
	}
}

// A valueOf whose optimized code the handlers' bridge has no link to -- it
// makes a closure of a binding of its own, which the frame's end closes --
// runs by the handlers in the native routine's call, not by Go's entry of
// its code, and every closure it makes keeps its own binding.
func TestJITOperatorOfUnlinkedCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The native routine's calls, which the native handlers alone make.
	nativeForTest(t, true)
	const setup = `
		const made = []
		class Counter {
			constructor(v) { this.v = v }
			valueOf() { let t = this.v; const up = () => ++t; up(); if (made.length < 8) made.push(up); return up() }
		}
		const a = new Counter(3), b = new Counter(0.5)
		function sub(x, y) { return x - y }
		function drive(n) { let s = 0; for (let i = 0; i < n; i++) s = sub(a, b) + (s & 1); return s }`
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			r, run := jitTierRuntimeForTest(t, 100, setup)
			for range 8 {
				run("drive(2000)")
			}
			v, err := r.Run(compileForTest(t, "a.valueOf"))
			if err != nil {
				t.Fatal(err)
			}
			if e := r.objFn(v.Object()).closure.jitReg; e == nil || e.code == nil || e.in != nil {
				t.Fatalf("valueOf has no code of its own that no link names")
			}
			made, calls, _ := r.JITCompareCounts()
			run("drive(2000)")
			if now, called, _ := r.JITCompareCounts(); now-made < 1900 || called-calls < 3800 {
				countErrorf(t, "%d of 2000 operators made natively, %d calls of 4000", now-made, called-calls)
			}
			run("made.map(f => f() + ':' + f()).join(' ')")
		})
	}
}

// operatorAppendSetup's methods append to the very string the operator
// that converts their object reads beside it, and grows in place: a
// captured binding's by its closure (up), by a callee its loop inlines
// (put), a string before it (pre), and in the loop's own function (own).
const operatorAppendSetup = `
const long = "0123456789".repeat(30);
function up(n) {
	var s = long;
	const o = { toString() { s += "X"; s += "Z"; return "Y"; } }, v = { valueOf() { s += "V"; return 7; } };
	const add = x => { s += x; };
	const res = [];
	for (let i = 0; i < n; i++) { add("a"); add("b"); add("c"); add("d"); add(i % 3 ? o : v); if (i % 150 == 0) res.push(s.length, s.slice(-7)); }
	return res.join();
}
function put(b, x) {
	b.s += "c"; b.s += "d"; b.s += "e"; b.t = b.t + x;
	let u = b.s; u += "f"; u += "g"; u += "h"; u += x;
	return u;
}
function callee(n) {
	const b = { s: long, t: long, toString() { this.t += "T"; this.s += "S"; return "W"; } };
	const res = [];
	for (let i = 0; i < n; i++) { const u = put(b, b); if (i % 150 == 0) res.push(u.length, u.slice(-5), b.t.slice(-5), b.s.slice(-5)); }
	return res.join();
}
function pre(n) {
	var s = long;
	const o = { toString() { s += "X"; s = "Q" + s; return "Y"; } };
	const add = x => { s += x; }, before = x => { s = x + s; };
	const res = [];
	for (let i = 0; i < n; i++) { before("b"); before(o); add("a"); add("c"); add("d"); add(o); if (i % 150 == 0) res.push(s.length, s.slice(0, 5), s.slice(-7)); }
	return res.join();
}
function own(n) {
	var s = long;
	const o = { valueOf() { s += "O"; return "K"; } };
	const res = [];
	for (let i = 0; i < n; i++) { s += "a"; s += "b"; s += "c"; s += "d"; s += o; if (i % 150 == 0) res.push(s.length, s.slice(-7)); }
	return res.join();
}
`

// The string left of an addition is read before the object right of it is
// converted, and shows nothing its method appends to the same binding: the
// native routine takes the string from the append that grows it in place
// (String's building) before it calls the method, as Runtime.add does. The
// interpreter's answers, and these, the collector idle and marking.
func TestJITOperatorAppendsWhileConverting(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			for _, fn := range []struct{ name, want string }{
				{"up(301)", "305,89abcd7,1055,dYabcd7,1805,dYabcd7"},
				{"callee(301)", "308,SfghW,789WT,cdeSS,1058,SfghW,TWTWT,cdeSS,1808,SfghW,TWTWT,cdeSS"},
				{"pre(301)", "306,Yb012,789acdY,1206,YbYbY,cdYacdY,2106,YbYbY,cdYacdY"},
				{"own(301)", "305,89abcdK,1055,dKabcdK,1805,dKabcdK"},
			} {
				r, run := jitTierRuntimeForTest(t, jitInvocationsForFeedback, operatorAppendSetup)
				for range 30 {
					run(fn.name)
				}
				run(`(function () { if (` + fn.name + ` !== "` + fn.want + `") throw new Error(` + fn.name + `); return "as wanted"; })()`)
				if _, calls, _ := r.JITCompareCounts(); r.jitInOn() && calls == 0 {
					countErrorf(t, "%s: no method called by the native routine", fn.name)
				}
			}
		})
	}
}

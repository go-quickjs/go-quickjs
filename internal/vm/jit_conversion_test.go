//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// conversionCase is a loop of live's that reads by what its code depends on
// (READ) and, in one turn, makes USE, whose operands' conversions break it.
type conversionCase struct {
	name, src string
	// breaks says that a level leaves its code: a conversion breaks it, and
	// none throws.
	breaks bool
}

// conversionLevels are where the loop runs: in the run's own level, in a
// native callee's, in one below others, with USE in a callee inlined, in one a
// generator calls, and in one a function the handlers run calls.
var conversionLevels = []struct{ name, src string }{
	{"own", `function live(o, x) { let r = 0; for (let j = 0; j < 2; j++) { const y = j ? x : plain; MAKE; let s = 0, m = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) { USE } } r = r * 3 + s * 10 + m } return r }`},
	{"callee", `function low(o, y) { MAKE; let s = 0, m = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) { USE } } return s * 10 + m }
		function live(o, x) { let s = 0; for (let i = 0; i < 2; i++) s = s * 3 + low(o, i ? x : plain); return s }`},
	{"deep", `function low(o, y, n) { if (n > 0) return low(o, y, n - 1) + 1; MAKE; let s = 0, m = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) { USE } } return s * 10 + m }
		function live(o, x) { let s = 0; for (let i = 0; i < 2; i++) s = s * 3 + low(o, i ? x : plain, 3); return s }`},
	{"inlined", `function use(v, w, m) { USE; return m }
		function low(o, y) { MAKE; let s = 0, m = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) m = use(v, w, m) } return s * 10 + m }
		function live(o, x) { let s = 0; for (let i = 0; i < 2; i++) s = s * 3 + low(o, i ? x : plain); return s }`},
	{"a generator's", `function low(o, y) { MAKE; let s = 0, m = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) { USE } } return s * 10 + m }
		function* steps(o, x) { yield low(o, plain); yield low(o, x) }
		function live(o, x) { let s = 0; for (const z of steps(o, x)) s = s * 3 + z; return s }`},
	{"below the handlers'", `function low(o, y) { MAKE; let s = 0, m = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) { USE } } return s * 10 + m }
		function mid(o, y) { return low(o, y) + 1 } conversions.push(mid);
		function live(o, x) { let s = 0; for (let i = 0; i < 2; i++) s = s * 3 + mid(o, i ? x : plain); return s }`},
}

// conversionBreaks are what the loop's code depends on, and how a
// conversion breaks it: change(x), x plain, breaks nothing.
var conversionBreaks = []struct {
	name, setup, read string
	// alone is a break of the whole realm's, one a runtime; depends says
	// that the code reads by it with no check of its own.
	alone, depends bool
}{
	{"a prototype's constant", `
		function A() { this.a = 1 } A.prototype.k = 1; A.prototype.j = 1;
		function B() { this.a = 1 } B.prototype = Object.create(A.prototype); B.prototype.z = 3;
		new A; new A; new B; new B;
		var mk = () => new B, plain = {}, target = B.prototype;
		function change(x) { calls++; x.k = 100 }`, "s += o.k", false, true},
	{"no elements", `
		var mk = () => [1, 2, 3], plain = {}, target = Array.prototype;
		function change(x) { calls++; x[5] = 100 }`, "s += 5 in o ? 100 : 1", true, true},
	{"a function's binding", `
		var mk = () => 1, plain = {}, target = null, f = function () { return 1 };
		function change(x) { calls++; if (!x) f = function () { return 100 } }`, "s += f()", false, false},
	{"a variable's one value", `
		var mk = () => 1, plain = {}, target = null; let c = 1;
		function change(x) { calls++; if (!x) c = 100 }`, "s += c", false, false},
	{"a global", `
		var mk = () => 1, plain = {}, target = null;
		function change(x) { calls++; if (!x) globalThis.GLOBAL = 100 }`, "s += GLOBAL", false, true},
}

// conversionCases are the uses of one object, v, that converts by conv, and
// a primitive; and of two.
func conversionCases(level string, two bool) []conversionCase {
	var all []conversionCase
	add := func(breaks bool, name, class, mk, use string) {
		all = append(all, conversionCase{breaks: breaks, name: name, src: class + "\n" + strings.NewReplacer("MAKE", mk, "USE", use).Replace(level)})
	}
	if !two {
		for _, conv := range []struct{ name, src string }{
			{"a number", `valueOf() { change(this.x); return 1 }`},
			{"a string", `valueOf() { change(this.x); return "1" }`},
			{"a boolean", `valueOf() { change(this.x); return true }`},
			{"null", `valueOf() { change(this.x); return null }`},
			{"a toString's", `toString() { change(this.x); return "1" }`},
			{"a toPrimitive's", `[Symbol.toPrimitive]() { change(this.x); return "1" }`},
			{"an object", `valueOf() { change(this.x); return {} } toString() { return "1" }`},
			{"another each time", `valueOf() { change(this.x); return this.n++ ? "9" : "1" }`},
			{"a throw the second time", `valueOf() { change(this.x); if (this.n++) throw new Error("twice"); return "1" }`},
		} {
			for _, use := range []struct{ name, src string }{
				{"<", "if (v < 2) m++"}, {">", "if (2 > v) m++; else m += 3"}, {"< string", "if (v < '2') m++"}, {"==", "if (v == 1) m++"}, {"a value's <", "m += (v < 2) ? 3 : 5"},
				{"+ string", "m += (v + 'ab').length"}, {"+", "m += (v + 1).length || v.n + 4"}, {"-", "m += v - 1 + 2"}, {"*", "m += v * 3"}, {"%", "m += v % 3"}, {"**", "m += v ** 2"}, {"|", "m += v | 4"},
				{"< an object", "if (v < {}) m++"}, {"+ an object", "m += (v + {}).length"}, {"< a boolean", "if (v < true) m++; else m += 4"}, {"+ null", "m += ('' + (v + null)).length"}, {"- undefined", "m += (v - undefined) | 0"},
				{"a string +", "m += ('ab' + v).length"}, {"% as an integer", "m += (v % 3) | 0"}, {"** as an integer", "m += (v ** 2) | 0"},
			} {
				add(true, conv.name+" "+use.name, `class V { constructor(x) { this.x = x; this.n = 0 } `+conv.src+` } handled(V);`, "const v = new V(y), w = 0", use.src)
			}
		}
		return all
	}
	for _, breaks := range []struct{ name, v, w string }{{"the first", "y", "plain"}, {"the second", "plain", "y"}, {"both", "y", "y"}, {"neither", "plain", "plain"}} {
		for _, first := range []struct{ name, src string }{
			{"a number", `return 1`}, {"a string", `return "1"`}, {"an object", `return {}`},
		} {
			for _, second := range []struct {
				name, class string
				// odd has it of a shape its operator has not met, in the turn that
				// breaks the code.
				odd bool
			}{
				{"known", `class W { constructor(x) { this.x = x; this.n = 0 } valueOf() { change(this.x); return 2 } } handled(W);`, false},
				{"known, a string", `class W { constructor(x) { this.x = x; this.n = 0 } valueOf() { change(this.x); return "2" } } handled(W);`, false},
				{"of another shape", `class W { constructor(x) { this.x = x; this.n = 0 } valueOf() { change(this.x); return 2 } } handled(W);`, true},
				{"of another shape, a string", `class W { constructor(x) { this.x = x; this.n = 0 } valueOf() { change(this.x); return "2" } } handled(W);`, true},
				{"a getter's", `class W { constructor(x) { this.x = x; this.n = 0 } get valueOf() { change(this.x); return () => 2 } }`, false},
				{"a throw", `class W { constructor(x) { this.x = x; this.n = 0 } valueOf() { change(this.x); if (this.x !== plain || this.odd) throw new Error("second"); return 2 } }`, true},
				{"no script's", `function W() { }`, false},
			} {
				if second.name == "no script's" && (breaks.name == "the second" || breaks.name == "both") {
					continue
				}
				class, mk := second.class, "new W("+breaks.w+")"
				if second.odd {
					class += " const ws = new Map([[plain, new W(plain)], [target, new W(" + strings.Replace(breaks.w, "y", "target", 1) + ")]]); ws.get(target).odd = 1;"
					mk = "ws.get(y)"
				}
				for _, use := range []struct{ name, src string }{
					{"v < w", "if (v < w) m++"}, {"w < v", "if (w < v) m++; else m += 3"}, {"a value's v < w", "m += (v < w) ? 3 : 5"},
					{"v + w", "m += ('' + (v + w)).length"}, {"w + v", "m += ('' + (w + v)).length"}, {"v - w", "m += (v - w) | 0"}, {"v % w", "m += (v % w) | 0"},
				} {
					add(breaks.name != "neither" && second.name != "a throw", fmt.Sprintf("%s, %s and %s, %s breaks", use.name, first.name, second.name, breaks.name),
						`class V { constructor(x) { this.x = x; this.n = 0 } valueOf() { change(this.x); `+first.src+` } toString() { return "1" } } handled(V); `+class,
						"const v = new V("+breaks.v+"), w = "+mk, use.src)
				}
			}
		}
	}
	return all
}

// conversionAnswers runs cases in r, each past its loop's warming up, and is
// each one's answer -- what its loop made as a conversion broke its code, how
// many conversions ran, and what it makes after -- and whether a level left
// its code as it was made: at its call's refusal, or with an answer pending.
// With handled, each conversion's function is the handlers' to run, as one is
// till its own code is made: the operator's routine calls it. turned, if
// set, is called between the warming up and the turns that break the code.
func conversionAnswers(t *testing.T, r *Runtime, setup, read string, cases []conversionCase, handled bool, turned func()) (answers []string, left []bool) {
	t.Helper()
	var src strings.Builder
	src.WriteString("var conversions = [], firsts = [], seconds = [], answers = [];")
	for i, c := range cases {
		body := strings.NewReplacer("GLOBAL", fmt.Sprint("global", i)).Replace(setup + "\n" + strings.ReplaceAll(c.src, "READ", read))
		fmt.Fprintf(&src, `var global%d = 1;
			(function () { var calls = 0;
			function handled(C) { const p = C.prototype; conversions.push(Object.hasOwn(p, "valueOf") ? p.valueOf : p[Symbol.toPrimitive] || p.toString) }
			%s
			firsts.push(function () { for (let r = 0; r < 24; r++) live(mk(), plain) });
			seconds.push(function () { const c = calls; let a; try { a = live(mk(), target) } catch (e) { a = e.message } const n = calls - c; answers.push(a + ", " + n + " calls; then " + live(mk(), plain)) })
			})();`, i, body)
	}
	run := func(src string) Value {
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	run(src.String())
	if handled {
		n, err := strconv.Atoi(r.strGo(run("'' + conversions.length").String()))
		if err != nil {
			t.Fatal(err)
		}
		for i := range n {
			r.objFn(run(fmt.Sprintf("conversions[%d]", i)).Object()).closure.closureCode.jitRegRefused = true
		}
	}
	run("for (const f of firsts) f()")
	count := func() uint64 {
		if s := r.jit; s != nil {
			return s.lazyPatched + s.wholeLeft
		}
		return 0
	}
	if turned != nil {
		turned()
	}
	for i := range cases {
		was := count()
		run(fmt.Sprintf("seconds[%d]()", i))
		left = append(left, count() != was)
	}
	return strings.Split(r.strGo(run("answers.join('|')").String()), "|"), left
}

// jitNoFrame says, asked at each comparison or operator left to Go, whether
// Go is to find no frame of the calling level's for it, and has what it
// answered last.
type jitNoFrame struct {
	ask     func() bool
	refused bool
}

// jitNoFrames has the jitNoFrame of each runtime a test gave one.
var jitNoFrames sync.Map

// Go finds the frame of every comparison and operator left to it but where a
// test refuses it, and what makes one takes what the routine left of it: the
// package's tests panic where either is not so.
func init() {
	jitCmpUntakenTest = func(r *Runtime) {
		panic("vm: a comparison or an operator answered for with what its routine left of it not taken")
	}
	jitNoFrameTest = func(r *Runtime) bool {
		x, ok := jitNoFrames.Load(r)
		if !ok {
			return false
		}
		f := x.(*jitNoFrame)
		f.refused = f.ask()
		return f.refused
	}
	jitUnframedTest = func(r *Runtime, staged bool) {
		if x, ok := jitNoFrames.Load(r); ok && x.(*jitNoFrame).refused {
			return
		}
		panic(fmt.Sprintf("vm: no frame found for a comparison or an operator native code left to Go, past an operand's method: %v", staged))
	}
}

// An operand's conversion that breaks what the calling code depends on has
// the level leave its code once its comparison or operator is answered,
// however that answer is made: by the operator's routine, by Go with no
// frame of the level's, or by Go on it, the routine having called one
// conversion, two or none. Each conversion is called once, its answer the one
// used, and nothing is read by the broken code after: every answer, and the
// count of the conversions, is the interpreter's -- for an operand that
// converts to any primitive, to an object and by any method, one beside a
// primitive or an object that converts by the routine or by Go, either of
// them breaking the code; in the run's own level, a native callee's, one
// below others, and from an inlined callee; in both tiers and the optimizing
// one alone; the collector idle and marking; compiled on the spot and in the
// background; the conversions the handlers' to run and with code of their
// own; and where Go finds no frame of the level's to make the rest on.
//
// Where the conversions are the handlers' and the code depends on what they
// break, a level is seen to leave its code in every program that throws
// nothing, but under stress, whose code may be gone already.
//
// It runs a part of the programs, every operator and conversion among them,
// and all of them with QUICKJS_JIT_FULL set.
func TestJITConversionsBreakCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var frameless atomic.Uint64
	t.Cleanup(func() {
		if frameless.Load() == 0 {
			countErrorf(t, "nothing made with no frame")
		}
	})
	for mi, mode := range []string{"", "marking", "background", "own code", "no frame"} {
		for bi, br := range conversionBreaks {
			for li, level := range conversionLevels {
				t.Run(strings.TrimPrefix(fmt.Sprintf("%s/%s/%s", mode, br.name, level.name), "/"), func(t *testing.T) {
					t.Parallel()
					if mode == "marking" {
						jitMarkingForTest(t)
					}
					cases := append(conversionCases(level.src, false), conversionCases(level.src, true)...)
					// One program in so many, a step prime to the operators'
					// counts, begun elsewhere in each subtest: by 7 from one
					// break or mode to the next, the begins go through every
					// remainder of 29, so that each program runs in one or
					// another.
					step := 29
					switch {
					case br.alone:
						step = 53
					case jitFullTests:
						step = 1
					case br.name == conversionBreaks[0].name && mode == "":
						step = 13
					}
					if jitFullTests && br.alone {
						step = 5
					}
					var part []conversionCase
					for i := (li + 7*(bi+len(conversionBreaks)*mi)) % step; i < len(cases); i += step {
						part = append(part, cases[i])
					}
					size := 24
					if br.alone {
						size = 1
					}
					for group := range slices.Chunk(part, size) {
						var want []string
						for i, cfg := range []Config{{}, {JIT: true}, {JIT: true, JITNoBaseline: true}} {
							r := newTestRuntime(t, cfg.withNative(true))
							if cfg.JIT {
								r.SetJITWarmUp(8, 8)
								r.SetJITBackground(mode == "background")
							}
							var turned func()
							if mode == "no frame" {
								turned = func() { jitNoFrames.Store(r, &jitNoFrame{ask: func() bool { frameless.Add(1); return true }}) }
							}
							got, left := conversionAnswers(t, r, br.setup, br.read, group, mode != "background" && mode != "own code", turned)
							jitNoFrames.Delete(r)
							if i == 0 {
								want = got
							}
							for j, c := range group {
								if got[j] != want[j] {
									t.Errorf("%s, baseline tier %v:\n%s\nthe interpreter:\n%s", c.name, i == 1, got[j], want[j])
								}
								if i > 0 && br.depends && c.breaks && mode == "" && r.jitStress == (jitStressConfig{}) && !left[j] {
									countErrorf(t, "%s, baseline tier %v: no level left the code a conversion broke", c.name, i == 1)
								}
							}
							if s := r.jit; s != nil && len(s.inLeft) != 0 {
								t.Errorf("%d calls left to their refusal never answered", len(s.inLeft))
							}
							r.Close()
						}
					}
				})
			}
		}
	}
}

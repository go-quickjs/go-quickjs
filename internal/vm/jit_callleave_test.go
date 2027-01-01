//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitFullTests, set by QUICKJS_JIT_FULL in the environment, has the tests
// of many cases in many modes run every case in every mode, where they run
// each case and each mode at least once otherwise.
var jitFullTests = os.Getenv("QUICKJS_JIT_FULL") != ""

// callStateWays are the ways callStateSrc's functions run what writes the
// cell: what each declares, and its use in the loop. ACT is the
// callee's body.
var callStateWays = []struct{ name, decl, use string }{
	{"a call", "function act() { ACT }", "act()"},
	{"a call through apply", "function act() { ACT }", "act.apply(null, one)"},
	{"a call of an argument more", "function act() { ACT }", "act(...one)"},
	{"a recursion", "function act(n) { if (n) return act(n - 1); ACT }", "act(2)"},
	{"from a function between", "function act() { ACT } function mid() { act() }", "mid()"},
	{"from a function between that goes on", "function act() { ACT } function mid(i) { const m = i + 1; act(); return m }", "mid(i)"},
	{"a method", "const h = { act() { ACT } };", "h.act()"},
	{"a getter", "const h = { get act() { ACT } };", "h.act"},
	{"a setter", "const h = { set act(to) { ACT } };", "h.act = i"},
	{"a callback", "", "one.forEach(() => { ACT })"},
	{"a mapping's callback", "", "one.map(() => { ACT })"},
	{"a sort's comparison", "const two = [2, 1];", "two.sort(() => { if (turn & 1) turn++; ACT; return 0 })"},
	{"an addition", "const v = { valueOf() { ACT; return 1 } };", "v + 1"},
	{"an instanceof", "const K = { [Symbol.hasInstance]() { ACT; return true } };", "one instanceof K"},
	{"a proxy's trap", "const h = new Proxy({}, { get() { ACT; return 1 } });", "h.act"},
	{"a proxy's store", "const h = new Proxy({}, { set() { ACT; return true } });", "h.act = 1"},
	{"a push", "const h = { push(to) { ACT } };", "h.push(i)"},
	{"a pop", "const h = { pop() { ACT } };", "h.pop()"},
	// The answers of these do not turn on the call's own state being read after
	// the callee: they are right, too, where exitsAfter (ssa) reports false.
	{"a call through call", "function act() { ACT }", "act.call(null)"},
	{"a construction", "function K() { ACT }", "new K"},
	{"a derived construction", "class P { constructor() { ACT } } class K extends P { constructor() { super() } }", "new K"},
	{"a getter by a key", "const h = { get act() { ACT } }, key = 'act';", "h[key]"},
	{"an iterator", "let n = 0; const it = { [Symbol.iterator]() { n = 0; return this }, next() { if (n++) return { done: true }; ACT; return { done: false, value: 1 } } };", "for (const v of it) ;"},
	{"an iterator's last step", "const it = { [Symbol.iterator]() { return this }, next() { ACT; return { done: true } } };", "for (const v of it) ;"},
	{"an iterator's making", "const it = { [Symbol.iterator]() { ACT; return none[Symbol.iterator]() } }, none = [];", "for (const v of it) ;"},
	{"a generator", "function* gen() { yield 1; ACT }", "for (const v of gen()) ;"},
	{"a comparison", "const v = { valueOf() { ACT; return 1 } };", "if (v < 2) ;"},
	{"a comparison of equality", "const v = { valueOf() { ACT; return 1 } };", "if (v == 2) ;"},
	{"a negation", "const v = { valueOf() { ACT; return 1 } };", "-v"},
	{"an in", "const h = new Proxy({}, { has() { ACT; return true } });", "'act' in h"},
	{"a template", "const v = { toString() { ACT; return 'a' } };", "`${v}b`"},
	{"a keyed store", "const v = { toString() { ACT; return 'a' } }, h = {};", "h[v] = i"},
	{"a deletion", "const h = new Proxy({}, { deleteProperty() { ACT; return true } });", "delete h.act"},
}

// callStateValues are what y holds, what the callee writes over it -- a
// reference too, which an exit that reads the cell late puts in the frame,
// a wrong answer -- and what is asked of y before the
// call and again after it, true of the one and not the other. A string's
// length and a comparison with a symbol are asked again, y read for them:
// checks of the answer alone.
var callStateValues = []struct{ name, value, other, is string }{
	{"a string's length", "'ab'.repeat(3)", "'c'.repeat(2)", "y.length === 6"},
	{"a string's truth", "'ab'.repeat(3)", "'ab'.slice(2)", "!!y"},
	{"an object", "{ v: 1 }", "() => i", "typeof y === 'object'"},
	{"a function", "() => i", "{ v: 1 }", "typeof y === 'function'"},
	{"a bigint", "12345678901234567890n + BigInt(i)", "BigInt(i) * 0n", "!!y"},
	{"a symbol", "sym", "other", "y === sym"},
}

// callStateCells are the cells y is read from.
var callStateCells = []struct{ decl, cell string }{
	{"let g;", "g"},
	{"const o = { a: 1, p: 0 };", "o.p"},
	{"const a = [1, 2, 3];", "a[1]"},
}

// callStateHows are how the callee has the loop's code left at a turn: not
// for the callee's sake, thrown, its dependency broken, due to be compiled
// again, judged slow. What a handler reads is live past the call whatever its
// own state holds: a throw checks the answer alone.
var callStateHows = []string{"none", "throws", "broken", "due", "slow"}

// callStateSrc is a script whose functions each read y from a cell, know
// something of it, and call what writes the cell and has their code left, y
// asked the same after the call, which the code knows: after it, only the
// call's own state holds y. It leaves the calls' answers joined.
func callStateSrc(way int) string {
	return callStatePadded(way, callStateHows, callStatePad{})
}

// callStatePad is what a function of callStateSrc's has besides: made
// before the function, and done before it reads y.
type callStatePad struct{ decl, before string }

// callStatePadded is callStateSrc of hows alone, each function with pad.
func callStatePadded(way int, hows []string, pad callStatePad) string {
	w := callStateWays[way]
	var b strings.Builder
	b.WriteString("var out = [];\n")
	for vi, v := range callStateValues {
		for hi, how := range hows {
			c := callStateCells[(vi+hi)%len(callStateCells)]
			act := "const i = turn++; " + c.cell + " = " + v.other + "; if (i === when) { if (how === 'broken') B.prototype.k = 2; else if (how === 'throws') throw 1; else leave(how, f) }"
			use := w.use
			if how == "throws" {
				use = "try { " + use + " } catch (e) { s += 10 }"
			}
			fmt.Fprintf(&b, `(() => {
	const how = %q; let when = -1, turn = 0; const one = [1];
	function A() { } A.prototype.k = 1; A.prototype.j = 1;
	function B() { this.a = 1 } B.prototype = Object.create(A.prototype); B.prototype.z = 3;
	new A; new B; const dep = new B, sym = Symbol("a"), other = Symbol("b");
	%s
	%s
	const set = i => { %s = %s };
	%s
	function f(n) {
		let s = 0; turn = 0;
		for (let i = 0; i < n; i++) {
			Reflect.apply(set, null, [i]);
			%s
			const y = %s;
			if (!(%s)) return "not one";
			s += dep.k;
			%s;
			s += %s ? 100 : 10000;
		}
		return s;
	}
	out.push(f(100)); when = 50; out.push(f(100)); when = 99; out.push(f(100)); when = 3; out.push(f(100));
})();
`, how, c.decl, strings.ReplaceAll(w.decl, "ACT", act), c.cell, v.value, pad.decl, pad.before, c.cell, v.is, strings.ReplaceAll(use, "ACT", act), v.is)
		}
	}
	b.WriteString("out.join()")
	return b.String()
}

// callStateRuntime is a runtime of cfg with leave(how, f), which has f's
// code due to be compiled again, or judged slow, as f's own calls and
// loops come to have it.
func callStateRuntime(t *testing.T, cfg Config) *Runtime {
	t.Helper()
	r := newTestRuntime(t, cfg.withNative(true))
	if cfg.JIT {
		r.jitStress = jitStressConfig{}
		r.SetJITWarmUp(8, 8)
		r.SetJITBackground(false)
	}
	r.objSetOwnRaw(r.global, r.atoms.intern("sets"), r.NewFunction("sets", 1, callStateSets), propDefault)
	r.objSetOwnRaw(r.global, r.atoms.intern("leave"), r.NewFunction("leave", 2, func(r *Runtime, _ Value, args []Value) (Value, error) {
		e := r.objFn(args[1].Object()).closure.closureCode.jitReg
		if r.jit == nil || e == nil || e.life == nil {
			return Undefined, nil
		}
		switch r.strGo(args[0].String()) {
		case "due":
			e.life.reopt = true
		case "slow":
			e.life.entrySlow, e.life.loopSlow = true, true
		}
		r.jit.jitBridgeWordOf(e.life)
		return Undefined, nil
	}), propDefault)
	return r
}

// A value read from a cell, which an exit's record reads there again, is
// the value read whatever a callee writes to the cell: too
// where only the frame's registers still have it after the call -- its last
// use folded away -- and the code leaves at the call once the callee has
// run, Go having made it: it threw, it broke what the code depends on, or
// the code is due to be compiled again or judged slow. The frame the code
// leaves has the value read, not what the callee wrote. Each answer is the
// interpreter's. Of the four modes -- the two tiers, with inlining and
// without -- each way runs one with the collector marking and the opposite
// one without, the next way the next, and all four both ways with
// QUICKJS_JIT_FULL set.
func TestJITCallStateLive(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for i, w := range callStateWays {
		for _, marking := range jitMarkingModes() {
			t.Run(w.name+"/marking="+strconv.FormatBool(marking), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				src := callStateSrc(i)
				run := func(r *Runtime) []string {
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatal(err)
					}
					return strings.Split(r.strGo(v.String()), ",")
				}
				want := run(callStateRuntime(t, Config{}))
				mode, runs := 0, i%4
				if marking {
					runs = 3 - runs
				}
				for _, inline := range []bool{true, false} {
					if !inline {
						regNoInline(t)
					}
					for _, cfg := range []Config{{JIT: true}, {JIT: true, JITNoBaseline: true}} {
						if mode++; !jitFullTests && mode-1 != runs {
							continue
						}
						r := callStateRuntime(t, cfg)
						got := run(r)
						for k := range want {
							if got[k] != want[k] {
								t.Errorf("inlining %v, baseline tier %v: %s, %s, call %d: %s, the interpreter %s", inline, !cfg.JITNoBaseline,
									callStateValues[k/4/len(callStateHows)].name, callStateHows[k/4%len(callStateHows)], k%4, got[k], want[k])
							}
						}
						if n := r.JITStats().SSAEntries; n == 0 {
							t.Error("nothing ran natively")
						}
					}
				}
			})
		}
	}
}

// callStateSets is how often the values live across its argument's stores
// and calls are kept as persistent sets in its code, by their cost (ssa's
// LiveSets), or undefined without the JIT.
func callStateSets(r *Runtime, _ Value, args []Value) (Value, error) {
	if r.jit == nil {
		return Undefined, nil
	}
	cl := r.objFn(args[0].Object()).closure
	e := r.jit.regCache[r.jitRegKeyOf(cl)]
	if e == nil || e.p == nil {
		return Undefined, fmt.Errorf("%s was not compiled", cl.fn.Name)
	}
	f, err := ssa.BuildWith(e.p, r.jitRegFeedbackFor(cl, e.p))
	if err != nil {
		return Undefined, err
	}
	jitRegShape(f, e.p, cl, cl.reg)
	ssa.Optimize(f)
	return Float(float64(f.LiveSets)), nil
}

// TestJITCallStateLiveInSets is TestJITCallStateLive's rule in functions of
// so many values live across so many calls that the compiler keeps them as
// persistent sets by its own choice (ssa's liveSets), as no function under
// a thousand statements has it do: what a call's exit reads after the
// callee ran is live across the call there too (exitsAfter).
func TestJITCallStateLiveInSets(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const cells, calls = 400, 400
	var decl, write, read, use strings.Builder
	for i := range cells {
		fmt.Fprintf(&decl, "let p%d = { v: %d };\n", i, i)
		fmt.Fprintf(&write, "p%d = { v: %d };\n", i, i)
		fmt.Fprintf(&read, "const q%d = p%d;\n", i, i)
		fmt.Fprintf(&use, "s += q%d.v;\n", i)
	}
	// rewrite, never called, keeps the cells from being constants.
	decl.WriteString("let ticks = 0; function tick() { ticks++ } function rewrite() {" + write.String() + "}")
	src := callStatePadded(0, []string{"due"}, callStatePad{decl.String(), read.String() + strings.Repeat("tick();\n", calls) + use.String()})
	src = strings.ReplaceAll(src, "out.push(f(300)); when = 150;", "out.push(f(300)); few = Math.min(few, sets(f)); when = 150;")
	src = "var few = Infinity;\n" + src
	run := func(t *testing.T, cfg Config, noInline bool) ([]string, float64) {
		if noInline {
			regNoInline(t)
		}
		r := callStateRuntime(t, cfg)
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		few, _ := r.GetProp(Obj(r.Global()), r.Intern("few"))
		return strings.Split(r.strGo(v.String()), ","), few.Number()
	}
	want, _ := run(t, Config{}, false)
	// Each of the two switches both ways, once: the rule is one compile's, and
	// each takes a second or two, ten under the verifier's checks.
	for _, noInline := range []bool{false, true} {
		cfg := Config{JIT: true, JITNoBaseline: noInline}
		t.Run(fmt.Sprintf("noinline=%v,baseline=%v", noInline, !cfg.JITNoBaseline), func(t *testing.T) {
			t.Parallel()
			got, few := run(t, cfg, noInline)
			for k := range want {
				if got[k] != want[k] {
					t.Errorf("%s, call %d: %s, the interpreter %s", callStateValues[k/4].name, k%4, got[k], want[k])
				}
			}
			if !(few >= 1) {
				t.Errorf("a function's values live across its calls were kept as sets %v times: it is too small to show their rule", few)
			}
		})
	}
}

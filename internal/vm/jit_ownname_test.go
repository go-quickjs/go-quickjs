//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// ownNameLoops are the built-ins that call a function they are given for
// each of what they go over, as calls of them with a callback CB over the
// numbers of the array a: which parameter has the number (x, the other p),
// and what the callback returns where it does nothing else.
var ownNameLoops = []struct{ name, call, params, ret string }{
	{"some", "a.some(CB)", "x, p", "false"},
	{"every", "a.every(CB)", "x, p", "true"},
	{"map", "a.map(CB)", "x, p", "x"},
	{"filter", "a.filter(CB)", "x, p", "x > 1"},
	{"forEach", "a.forEach(CB)", "x, p", "undefined"},
	{"find", "a.find(CB)", "x, p", "false"},
	{"findIndex", "a.findIndex(CB)", "x, p", "false"},
	{"findLast", "a.findLast(CB)", "x, p", "false"},
	{"findLastIndex", "a.findLastIndex(CB)", "x, p", "false"},
	{"reduce", "a.reduce(CB)", "p, x", "x"},
	{"reduceFrom", "a.reduce(CB, 0)", "p, x", "x"},
	{"reduceRight", "a.reduceRight(CB, 0)", "p, x", "x"},
	{"sort", "a.slice().sort(CB)", "p, x", "p - x"},
	{"toSorted", "a.toSorted(CB)", "p, x", "p - x"},
	{"flatMap", "a.flatMap(CB)", "x, p", "[x]"},
	{"from", "Array.from(a, CB)", "x, p", "x"},
	{"thisArg", "a.map(CB, a)", "x, p", "x"},
	{"typedSome", "Int32Array.from(a).some(CB)", "x, p", "false"},
	{"typedMap", "Float64Array.from(a).map(CB)", "x, p", "x"},
	{"typedReduce", "Float64Array.from(a).reduce(CB, 0)", "p, x", "x"},
	{"typedSort", "Float64Array.from(a).sort(CB)", "p, x", "p - x"},
	{"mapForEach", "new Map(a.map((v, i) => [i, v])).forEach(CB)", "x, p", "undefined"},
	{"setForEach", "new Set(a).forEach(CB)", "x, p", "undefined"},
	{"replace", "a.join(' ').replace(/\\d+/g, CB)", "x, p", "'y'"},
	{"parse", "JSON.parse('[' + a + ']', CB)", "p, x", "x"},
	// Loops the script writes: the function called where it is made, given
	// to a callee inlined, to one that reads it off its arguments object,
	// and made at each turn.
	{"written", "undefined, g = CB; for (var i = 0; i < a.length; i++) r = g(a[i], i)", "x, p", "x"},
	{"writtenTurn", "undefined; for (var i = 0; i < a.length; i++) { let g = CB; r = g(a[i], i) }", "x, p", "x"},
	{"writtenGiven", "each(a, CB)", "x, p", "x"},
	{"writtenArguments", "eachOf(a, CB)", "x, p", "x"},
}

// ownNameUses are what a named function expression does with its own name,
// own: G is what it was given back, say notes a value, keep returns its
// first argument, cap is a binding of the loop's maker.
var ownNameUses = []struct{ name, use string }{
	{"global", "G = own"},
	{"local", "var z = own; G = z"},
	{"afterCall", "keep(x); G = own"},
	{"captured", "cap = own"},
	{"capturedLet", "let c = own; G = (() => c)()"},
	{"closure", "G = (() => own)()"},
	{"keptClosure", "G = () => own; G = G()"},
	{"property", "box.f = own; G = box.f"},
	{"newProperty", "var o = {}; o.f = own; box = o; G = box.f"},
	{"keyed", "box[key] = own; G = box[key]"},
	{"element", "list[0] = own; G = list[0]"},
	{"pushed", "list.length = 0; list.push(own); G = list[0]"},
	{"object", "box = { n: x, f: own }; G = box.f"},
	{"objectRead", "G = { own }.own"},
	{"array", "list = [x, own]; G = list[1]; list = [1]"},
	{"arrayRead", "G = [x, own][1]"},
	{"returned", "return own"},
	{"argument", "G = keep(own)"},
	{"receiver", "G = self.call(own)"},
	{"method", "G = own.valueOf()"},
	{"ownProperty", "own.tag = x; say(own.tag); G = own"},
	{"same", "say(own === own); say(own == own); var a1 = own; keep(x); var a2 = own; say(a1 === a2); say(a1 !== own)"},
	{"sameAll", "if (cap === undefined) cap = own; say(cap === own)"},
	{"sameArguments", "say(own === arguments.callee); G = own"},
	{"compared", "say(own === G); say(own == null); say(own === x); say(own < own); G = own; say(own === G)"},
	{"in", "say('name' in own); say('nothing' in own); say(own in box)"},
	{"instanceof", "say(own instanceof Function); say(own instanceof Array); try { say(box instanceof own) } catch (e) { say(e.message) }"},
	{"typeof", "say(typeof own); say(!own); say(own ? 1 : 2); say(own.name); say(own.length)"},
	{"operator", "say((own + '').length); say(isNaN(+own)); say(own == String(own))"},
	{"merged", "G = p === 'none' ? null : own; G = G || 1; var q; q ??= own; say(q === G)"},
	{"mergedLoop", "var m = null; for (var i = 0; i < 3; i++) { if (i === 1) m = own } G = m"},
	{"switch", "switch (own) { case G: say('G'); break; case own: say('own') } G = own"},
	{"thrown", "try { throw own } catch (e) { G = e }"},
	{"thrownOut", "throw own"},
	{"evalled", "G = eval('own')"},
	{"arguments", "arguments[0] = own; G = arguments[0]"},
	{"argumentsOf", "G = (function () { return arguments })(own)[0]"},
	{"rest", "G = ((...r) => r)(own)[0]"},
	{"yielded", "G = (function* () { yield own })().next().value"},
	{"awaited", "(async () => { late.push(own === await own) })(); G = own"},
	{"spread", "G = keep(...[own]); say([...[own]][0] === own); try { keep(...own) } catch (e) { say(e.message) }"},
	{"pattern", "var { name, length } = own; say(name + length); var [q] = [own]; G = q; var { w = own } = {}; say(w === q)"},
	{"copied", "own.k = x; say({ ...own }.k); G = own"},
	{"builtin", "G = Object(own); say([own].indexOf(own)); say(new Set([own]).has(own)); marks.set(own, id); say(marks.get(own) === id)"},
	{"called", "say(own(-1, -1) === id); say(own.call(null, -1, -1) === id); say(Reflect.apply(own, null, [-1, -1]) === id); say(own.bind(null, -1, -1)() === id)"},
	{"constructed", "say(new own(-1, -1) instanceof own); G = own"},
	{"extended", "G = Object.getPrototypeOf(class extends own {})"},
	{"tagged", "if (x != 't' && p != 't') say(typeof own`t`)"},
	{"given", "say([-1, -1].map(own).length); G = own"},
	{"assigned", "own = 5; G = own"},
	{"caller", "G = own; who(); say(seen === G)"},
	{"trace", "G = own; say(String(new Error('t').stack).split('\\n')[1].trim().split(' ')[1])"},
}

// ownNameSetup's times runs f(a, id) n times and says what it returned and
// put in G, and which values it noted: whose says of a function whether it is
// that call's own. Such a function returns, of the arguments (-1, -1), the
// call's id, a multiple of 100, and which of the call's functions it is.
const ownNameSetup = `
	var G, seen, box = {}, list = [1], key = 'k', late = [], marks = new WeakMap(), out = {}
	function say(v) { out[typeof v + ' ' + String(v)] = 1 }
	function keep(v) { return v }
	function self() { return this }
	function who() { seen = who.caller }
	function each(a, f) { var r; for (var i = 0; i < a.length; i++) r = f(a[i], i); return r }
	function eachOf(a) { var r; for (var i = 0; i < a.length; i++) r = arguments[1](a[i], i); return r }
	function whose(v, id) {
		if (typeof v !== 'function') return Array.isArray(v) || ArrayBuffer.isView(v) ? '[' + Array.from(v, e => whose(e, id)) + ']' : typeof v + ' ' + String(v)
		var n; try { n = v(-1, -1) } catch (e) { n = e.name }
		return typeof n !== 'number' ? 'other ' + v.name : n - n % 100 === id ? 'own' + (n % 100 || '') : "another call's"
	}
	var turn = 0, warm = [1, 2, 3], cold = [1, 2, 1000]
	function times(f, n) {
		var got = {}
		for (var i = 0; i <= n; i++) {
			var id = turn += 100, r
			G = undefined
			try { r = f(i === n ? cold : warm, id) } catch (e) { r = typeof e === 'function' ? e : e.name + e.message }
			if (i % 16 === 0 || i === n) got[whose(r, id) + ' ' + whose(G, id)] = 1
		}
		var said = Object.keys(out).join()
		out = {}
		return Object.keys(got).join(' | ') + ' ; ' + said + ' ; ' + late.every(x => x)
	}
`

// TestJITLoopCallbackOwnName holds what a named function expression given
// to a built-in's loop, made at each call, has by its own name, wherever it
// puts it: the function the loop was given, one object at every read, and
// the one a frame of it has. In a branch taken at each call and in one no
// call has taken, by every built-in that takes a callback, as the
// interpreter has it.
func TestJITLoopCallbackOwnName(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, loop := range ownNameLoops {
		t.Run(loop.name, func(t *testing.T) {
			t.Parallel()
			var defs strings.Builder
			defs.WriteString(ownNameSetup)
			var rounds []string
			for _, when := range []struct{ name, cond string }{{"cold", "x > 100 || p > 100"}, {"hot", "x > 1"}} {
				for _, u := range ownNameUses {
					name := u.name + "_" + when.name
					cb := fmt.Sprintf("function own(%s) { if (x === -1) return id; if (%s) { %s } return %s }", loop.params, when.cond, u.use, loop.ret)
					fmt.Fprintf(&defs, "function %s(a, id) { var cap; var r = %s; if (cap !== undefined) G = cap; return r }\n", name, strings.Replace(loop.call, "CB", cb, 1))
					rounds = append(rounds, "'"+name+": ' + times("+name+", 60)", "'"+name+": ' + times("+name+", 20)")
				}
			}
			for _, s := range underCheckptr([]jitStressConfig{{threshold: true}, {threshold: true, budget: 3, deopt: 7}}, 1) {
				jitAgreesForTestWith(t, s, defs.String(), rounds...)
			}
		})
	}
}

// blindFeedback is a function's feedback that does not say a loop's
// callback reads its own function (ssa.MadeCallback's Seen).
type blindFeedback struct {
	*jitRegFeedback
	asked int
}

func (f *blindFeedback) ForEach(pc int) (ssa.ForEachSite, bool) {
	site, ok := f.jitRegFeedback.ForEach(pc)
	if ok && site.Made != nil && site.Made.Seen {
		made := *site.Made
		made.Seen, site.Made = false, &made
		f.asked++
	}
	return site, ok
}

// TestJITLoopCallbackOwnNameMade checks that a loop's callback that reads
// its own name is made, and inlined all the same, and one that does not is
// not made; and that where the feedback does not say so of the first, the
// build finds the read itself and makes the function.
func TestJITLoopCallbackOwnNameMade(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	if r := newTestRuntime(t, Config{JIT: true}); r.jitTest.breaks != nil {
		t.Skip("QJS_JIT_STRESS's break throws the code this test looks at away")
	}
	r := jitAgreesForTestWith(t, jitStressConfig{}, `
		var G
		function reads(a, k) { return a.some(function own(x) { if (x > 2) G = own; return x === k }) }
		function names(a, k) { return a.some(function own(x) { return x === k }) }
		function both(a, k) { a.forEach(function (x) { k += x }); return a.map(function own(x) { return x > 2 ? own : k }).length }
		function run(f, n) { let c = 0; for (let i = 0; i < n; i++) if (f([1, 2, 3], i & 3)) c++; return c }
	`, "run(reads, 4000)", "run(names, 4000)", "run(both, 4000)", "run(reads, 4000)", "run(names, 4000)", "run(both, 4000)")
	for _, c := range []struct {
		name              string
		callbacks, unmade int
	}{{"reads", 1, 0}, {"names", 1, 1}, {"both", 2, 1}} {
		e := regEntryNamedForTest(r, c.name)
		if e == nil || e.keep == nil || e.keep.callbacks != c.callbacks || e.keep.unmade != c.unmade {
			t.Errorf("%s: %+v; want %d callbacks inlined, %d not made", c.name, jitCallbackCodeForTest(r, c.name), c.callbacks, c.unmade)
			continue
		}
		cl := r.objFn(globalObject(r, c.name)).closure
		fb := &blindFeedback{jitRegFeedback: r.jitRegFeedbackFor(cl, e.p)}
		f, err := func() (f *ssa.Func, err error) {
			defer func() {
				if x := recover(); x != nil {
					err = fmt.Errorf("%v", x)
				}
			}()
			return ssa.BuildWith(e.p, fb)
		}()
		switch {
		case fb.asked == 0 && c.unmade == c.callbacks:
			if err != nil || f.Unmade != c.unmade {
				t.Errorf("%s built again: %v", c.name, err)
			}
		case fb.asked == 0:
			t.Errorf("%s: no callback said to read its own function", c.name)
		case verifyShapes:
			if err == nil || !strings.Contains(err.Error(), "a loop's callback not made is seen") {
				t.Errorf("%s: a read the feedback leaves out: %v", c.name, err)
			}
		case err != nil || f.Callbacks != c.callbacks || f.Unmade != 0 || !f.CallbackSeen:
			t.Errorf("%s: a read the feedback leaves out: %v, %+v", c.name, err, f)
		}
	}
	// A compile that found one has the function's next ones told: built
	// once, the callback made from the first.
	cl := r.objFn(globalObject(r, "names")).closure
	e := regEntryNamedForTest(r, "names")
	e.life.callbackSeen = true
	f, err := ssa.BuildWith(e.p, r.jitRegFeedbackFor(cl, e.p))
	if err != nil || f.Callbacks != 1 || f.Unmade != 0 || f.Discarded != 0 || f.CallbackSeen {
		t.Errorf("names, told: %v, %+v", err, f)
	}
}

// Callbacks that do not read their own names, and are not made, looked at
// from outside while they run: by the function they call, as its caller,
// and by a stack trace of it, as a call site's function and receiver.
var shownCallbackUses = []struct{ name, use string }{
	{"caller", "who()"},
	{"callerTwice", "who(); keep(x); who()"},
	{"callerArguments", "whoWith()"},
	{"function", "frame()"},
	{"trace", "keep(new Error('t')); stackOf()"},
	{"operator", "keep(+{ valueOf() { who(); return 1 } })"},
	{"getter", "keep({ get g() { who(); return 1 } }.g)"},
	{"thrown", "try { whoThrows() } catch (e) { who() }"},
	{"nested", "[1].forEach(function () { who(); up() })"},
}

// TestJITLoopCallbackShown holds that a loop's callback the code leaves
// unmade is, wherever a function it calls can ask for it, the function the
// interpreter has there: one object throughout the loop's call, another at
// the next, and the one that goes on being called.
func TestJITLoopCallbackShown(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitFramesNamedForTest(t, func(*ssa.Func, int) {})
	const setup = `
		var seen = [], last
		function keep(v) { return v }
		function note(v) { seen.push(v) }
		function who() { note(who.caller) }
		function up() { note(up.caller && up.caller.caller) }
		function whoThrows() { note(whoThrows.caller); throw 1 }
		function whoWith() { var c = whoWith.caller, a; note(c); try { a = c.arguments; note(a && a.length + ' ' + a[0]) } catch (e) { note(e.name) } }
		function frame() {
			var p = Error.prepareStackTrace
			Error.prepareStackTrace = (e, s) => s
			var s = new Error('f').stack
			Error.prepareStackTrace = p
			note(s[1].getFunction()); note(s[1].getThis() === globalThis); note(s[1].getFunctionName()); note(String(s[1].isToplevel()))
		}
		function stackOf() { note(new Error('s').stack.split('\n').slice(1, 4).map(l => l.trim().split(' ')[1]).join()) }
		function said() {
			var fs = seen.filter(v => typeof v === 'function'), of = fs[0]
			var s = seen.map(v => typeof v === 'function' ? 'f' + (v === of) + (v === last) + v(-1, -1) : typeof v + v).join()
			last = of
			seen = []
			return s
		}
		function each(a, f) { var r; for (var i = 0; i < a.length; i++) r = f(a[i], i); return r }
		function eachOf(a) { var r; for (var i = 0; i < a.length; i++) r = arguments[1](a[i], i); return r }
		var warm = [1, 2, 3], cold = [1, 2, 1000, 3000]
		function times(f, n) {
			var got = {}
			for (var i = 0; i <= n; i++) {
				var r = f(i === n ? cold : warm)
				if (i % 8 === 0 || i === n) got[said()] = 1
				else seen = []
			}
			return Object.keys(got).join(' | ')
		}
	`
	for _, quirks := range []bool{false, true} {
		for _, loop := range ownNameLoops {
			t.Run(fmt.Sprintf("%s/quirks=%v", loop.name, quirks), func(t *testing.T) {
				t.Parallel()
				var defs strings.Builder
				defs.WriteString(setup)
				var rounds []string
				for _, when := range []struct{ name, cond string }{{"cold", "x > 100 || p > 100"}, {"hot", "x > 1"}} {
					for _, u := range shownCallbackUses {
						name := u.name + "_" + when.name
						cb := fmt.Sprintf("function (%s) { if (x === -1) return 'it'; if (%s) { %s } return %s }", loop.params, when.cond, u.use, loop.ret)
						fmt.Fprintf(&defs, "function %s(a) { var r = %s; return r }\n", name, strings.Replace(loop.call, "CB", cb, 1))
						rounds = append(rounds, "'"+name+": ' + times("+name+", 60)", "'"+name+": ' + times("+name+", 20)")
					}
				}
				for _, s := range []jitStressConfig{{threshold: true}, {threshold: true, budget: 3, deopt: 7}} {
					jitAgreesForTestIn(t, Config{NodeQuirks: quirks}, s, defs.String(), rounds...)
				}
			})
		}
	}
}

// jitFramesNamedForTest fails t where code its runtimes compile makes a call
// from inlined frames, which Go makes the frames of while the call runs
// (jitRegInlinedFrames), without saying each one's function: the one the
// inlined call checked, or, where it checked the code alone, slot 0's. It
// tells seen of each function built and how many frames named the latter way
// its calls are made from.
func jitFramesNamedForTest(t *testing.T, seen func(f *ssa.Func, byCode int)) {
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			n := 0
			for _, b := range f.Blocks {
				for _, v := range b.Values {
					if v.Op != ssa.OpCall || v.State == nil || !v.Calls()[0].FrameDescribed() {
						continue
					}
					for in := v.State.Inline; in != nil; in = in.Parent {
						switch {
						case in.Callee != 0:
						case v.State.Slot(in.Base) == nil:
							t.Errorf("%s: a call made from an inlined frame does not say the frame's function", fn.Name)
						default:
							n++
						}
					}
				}
			}
			seen(f, n)
		}
	})
}

// TestJITCallFramesNameTheirFunction holds a call made natively from a
// callee inlined for its code to say which function the callee's frame is
// of: who reads it as its caller, one of two that share their code. (A
// loop's callback the code makes itself has nowhere to say so, and no call
// is made natively from one: TestJITLoopCallbackShown checks the same of
// its programs.)
func TestJITCallFramesNameTheirFunction(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	byCode := 0
	jitFramesNamedForTest(t, func(_ *ssa.Func, n int) { byCode += n })
	jitAgreesForTestWith(t, jitStressConfig{}, `
		var last, same
		function who(x) { if (x > 0) { same += who.caller === last ? 1 : 1000; return x } return who(x + 9) }
		function add(k) { return function (x) { return who(x) + k } }
		function calls(n) {
			var s = 0, fs = [add(1), add(20)]
			same = 0
			for (var i = 0; i < n; i++) { last = fs[i & 1]; s += last((i & 7) + 1) }
			return s + ' ' + same
		}
	`, slices.Repeat([]string{"calls(300)"}, 20)...)
	if byCode == 0 {
		t.Error("no call is made from a frame inlined for its code")
	}
}

// ownNameWord is own, the name ownNameUses give the callback, and ownNameId
// what they compare with, its answer to (-1, -1).
var ownNameWord, ownNameId = regexp.MustCompile(`\bown\b`), regexp.MustCompile(`\bid\b`)

// ownNameProgram is a program of seed: functions whose loops' callbacks do
// one to three of ownNameUses with their own names, each on some of their
// calls, some with a loop in them whose callback does so too, and the rounds
// that run them.
func ownNameProgram(seed uint64) (setup string, rounds []string) {
	r := rand.New(rand.NewPCG(seed, 59))
	conds := []string{"x > 100 || p > 100", "x > 1", "x === 2", "true", "id % 1700 === 0", "x > 2 && id % 300 === 0"}
	made := 0
	var loop func(depth int) string
	loop = func(depth int) string {
		made++
		l, name, id := ownNameLoops[r.IntN(len(ownNameLoops))], fmt.Sprintf("own%d", made), fmt.Sprintf("(id + %d)", made)
		var b strings.Builder
		fmt.Fprintf(&b, "function %s(%s) { if (x === -1) return %s; ", name, l.params, id)
		for range 1 + r.IntN(3) {
			use := ownNameUses[r.IntN(len(ownNameUses))].use
			use = ownNameWord.ReplaceAllString(ownNameId.ReplaceAllString(use, id), name)
			fmt.Fprintf(&b, "if (%s) { %s } ", conds[r.IntN(len(conds))], use)
		}
		if depth > 0 && r.IntN(2) == 0 {
			fmt.Fprintf(&b, "if (%s) { %s } ", conds[r.IntN(len(conds))], loop(depth-1))
		}
		fmt.Fprintf(&b, "return %s }", l.ret)
		return "{ let r, g; r = " + strings.Replace(l.call, "CB", b.String(), 1) + "; res.push(r) }"
	}
	var b strings.Builder
	b.WriteString(ownNameSetup)
	for i := range 4 {
		fmt.Fprintf(&b, "function f%d(a, id) { var cap, res = []; ", i)
		for range 1 + r.IntN(2) {
			b.WriteString(loop(1) + " ")
		}
		b.WriteString("if (cap !== undefined) G = cap; return res }\n")
		rounds = append(rounds, fmt.Sprintf("'f%d: ' + times(f%d, 60)", i, i), fmt.Sprintf("'f%d: ' + times(f%d, 20)", i, i))
	}
	return b.String(), rounds
}

// TestJITLoopCallbackOwnNameRandom runs generated programs of callbacks that
// use their own names: every answer is the interpreter's. A failure names
// its seed; QJS_ESCAPE_FIRST and QJS_ESCAPE_PROGRAMS choose others.
func TestJITLoopCallbackOwnNameRandom(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	first, programs := escapeSeedsForTest(60)
	for seed := first; seed < first+programs; seed++ {
		setup, rounds := ownNameProgram(seed)
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()
			defer func() {
				if t.Failed() {
					t.Errorf("seed %d:\n%s", seed, setup[len(ownNameSetup):])
				}
			}()
			for _, s := range []jitStressConfig{{threshold: true}, {threshold: true, budget: 3, deopt: 7}} {
				jitAgreesForTestWith(t, s, setup, rounds...)
			}
		})
	}
}

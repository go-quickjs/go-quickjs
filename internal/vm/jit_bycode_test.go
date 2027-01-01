//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// byCodeSetup's calls meet closures of one function made anew, each with
// bindings of its own: a method of objects make makes, and the functions
// maker makes, called alternately at one call each (alternate), and each
// made again at each round (remade), and ones that leave native code in
// their bodies -- a guard's failure, a throw, calls of Go (exits) --
// and two functions' closures, made anew, at one call (poly); a
// generator's, an async function's
// and an arrow's that reads its maker's this, which are not inlined by
// their code (others).
const byCodeSetup = `
function make(k) {
	var n = 0;
	return {
		step: function (x) { n = n + x + k; return n; },
		get: function () { return n; },
	};
}
function maker(k) { var n = 0; return function (x) { n = n + x * k; return n; }; }
function mul(k) { return function (x) { return x * k; }; }
function use(f, n) { var s = 0; for (var i = 0; i < n; i++) s += f(i); return s; }
function alternate(rounds) {
	var a = make(1), b = make(100);
	var f = maker(2), g = maker(3);
	var os = [a, b], fs = [f, g];
	var s = 0;
	for (var i = 0; i < rounds; i++) {
		s += os[i & 1].step(i & 3);
		s += fs[i & 1](i & 1);
	}
	return s + ":" + a.get() + ":" + b.get() + ":" + f(0) + ":" + g(0);
}
function remade(rounds) {
	var s = 0;
	for (var r = 0; r < 4; r++) {
		var o = make(r), f = maker(r + 1);
		for (var i = 0; i < rounds; i++) s += o.step(1) + f(1);
		s += o.get() + use(mul(r + 2), 50);
	}
	return s;
}
function mixed(k) { var n = 0; return function (x) { n = n + k; if (typeof x === "string") return n + x.length; return n + x; }; }
function thrower(k) { var n = 0; return function (x) { n++; if (x % 89 === 13) throw new Error("t" + k + ":" + n); return n; }; }
function caller(k) { var n = 0; return function (x) { n++; return String(x + k).length + n + [x].concat([k]).length; }; }
function exits(rounds) {
	var ms = [mixed(1), mixed(2)], ts = [thrower(1), thrower(2)], cs = [caller(1), caller(2)];
	var s = 0, caught = "";
	for (var i = 0; i < rounds; i++) {
		s += ms[i & 1](i % 97 === 0 ? "ab" : i);
		try { s += ts[i & 1](i); } catch (e) { caught += e.message + ","; }
		s += cs[i & 1](i);
	}
	return s + ":" + ms[0](0) + ":" + ms[1](0) + ":" + ts[0](1) + ":" + ts[1](1) + ":" + caught;
}
function poly(rounds) {
	var fs = [maker(1), mul(3), maker(2), mul(4)];
	var s = 0;
	for (var i = 0; i < rounds; i++) s += fs[i & 3](i & 7);
	return s + ":" + fs[0](0) + ":" + fs[2](0);
}
function* gen(k) { yield k; yield k + 1; }
function genMaker(k) { return function* (x) { yield x + k; }; }
function asyncMaker(k) { return async function (x) { return x + k; }; }
function Arrows(k) { this.k = k; this.f = (x) => x + this.k; }
function others(rounds) {
	var s = 0;
	var gs = [genMaker(1), genMaker(2)], as = [asyncMaker(1), asyncMaker(2)], ws = [new Arrows(1), new Arrows(2)];
	for (var i = 0; i < rounds; i++) {
		for (var v of gs[i & 1](i)) s += v;
		as[i & 1](i);
		s += ws[i & 1].f(i);
	}
	return s;
}
`

// TestJITByCodeInlined runs byCodeSetup's calls of functions made anew,
// which learn their targets by their code and inline them so
// (ssa.InlineSite's ByCode): each closure's captured bindings are read
// and written in its own cells, whichever of them the call meets, every
// answer the interpreter's, marking or not; generators, async functions
// and arrows that read their maker's this are called, not inlined, with
// the same answers.
func TestJITByCodeInlined(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			// The functions whose last compile checks a call by its code
			// and inlines the callee (OpSameCode).
			byCode := map[string]bool{}
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
					byCode[fn.Name] = false
					for _, b := range f.Blocks {
						for _, v := range b.Values {
							byCode[fn.Name] = byCode[fn.Name] || v.Op == ssa.OpSameCode || v.Op == ssa.OpCodeIs
						}
					}
				}
			})
			var rounds []string
			for range 6 {
				rounds = append(rounds, `alternate(300)`, `remade(200)`, `others(50)`, `exits(300)`, `poly(300)`)
			}
			rounds = append(rounds, `alternate(3000)`, `remade(2000)`, `exits(3000)`, `poly(3000)`)
			jitAgreesForTest(t, byCodeSetup, rounds...)
			for _, name := range []string{"alternate", "remade", "exits", "poly"} {
				if !byCode[name] {
					t.Errorf("%s's code does not inline a callee by its code: %v", name, byCode)
				}
			}
		})
	}
}

// TestJITByCodeRealm calls use, its call of f compiled to inline mul's
// closures by their code, with a closure of mul made in another realm: the
// same function and environment, whose realm the check finds is not the
// one the code was compiled for, and calls it as any other function.
func TestJITByCodeRealm(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	byCode := false
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			if fn.Name != "use" {
				return
			}
			byCode = false
			for _, b := range f.Blocks {
				for _, v := range b.Values {
					byCode = byCode || v.Op == ssa.OpSameCode
				}
			}
		}
	})
	r := jitRuntimeForTest(t, Config{JIT: true})
	setup := compileForTest(t, byCodeSetup)
	other := keepRealm(t, r)
	for _, re := range []*Realm{r.Realm, other} {
		if _, err := r.RunIn(re, setup); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 40 {
		src := fmt.Sprintf("use(mul(%d), 200) + use(mul(%d), 200)", i%3+1, i%3+5)
		want := float64(200*199/2) * float64(i%3+1+i%3+5)
		if v, err := r.Run(compileForTest(t, src)); err != nil || v.Number() != want {
			t.Fatalf("%s = %v, %v; want %v", src, v, err, want)
		}
	}
	if !byCode {
		t.Fatal("use's code does not inline mul's closures by their code")
	}
	use, err := r.GetProp(Obj(r.Global()), r.Intern("use"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := r.RunIn(other, compileForTest(t, "mul(7)"))
	if err != nil {
		t.Fatal(err)
	}
	if fd := r.objFn(f.Object()); fd == nil || fd.closure == nil || fd.closure.realm == r.Realm {
		t.Fatal("mul(7) is not a closure of the other realm")
	}
	for range 20 {
		v, err := r.Call(use, Undefined, []Value{f, Float(200)})
		if want := float64(200 * 199 / 2 * 7); err != nil || v.Number() != want {
			t.Fatalf("use(another realm's mul(7), 200) = %v, %v; want %v", v, err, want)
		}
	}
}

// collectedSetup's calls meet closures made anew at each call of their
// maker, which die as soon as the call is done: each's call of fn, a
// script's loop over a callback, and the built-in forEach's of the same.
const collectedSetup = `
function adder(k) { var t = 0; return function (x) { t += x + k; return t; }; }
function each(items, fn) { for (var i = 0; i < items.length; i++) fn(items[i]); }
function over(n, a, b, c, d) { return n ? over(n - 1, 0, 0, 0, 0) : 0; }
function round(n) {
	var items = [], s = 0;
	for (var i = 0; i < 32; i++) items.push(i);
	for (var j = 0; j < n; j++) {
		var f = adder(j & 7);
		each(items, f);
		items.forEach(adder(j & 3));
		s += f(0);
		f = null;
		used(over(16, 0, 0, 0, 0));
	}
	return s;
}
`

// TestJITLearningIgnoresCollections runs collectedSetup's round in three
// runtimes: one collects nothing of its own accord, in one Go's collector is
// made to run before each round, which finds the closures the rounds before
// made dead, and in one the engine's heap collects in the round, at each
// closure's last use, which empties the caches of the sites that called it. What
// the JIT learns must not depend on when either collector runs. All learn each
// call the same way -- by its code, the closures it met dead or not
// (jitInline's retirable) -- and answer the same.
func TestJITLearningIgnoresCollections(t *testing.T) {
	// Serial: forces collections (runtime.GC), each of every running
	// test's heap: beside the parallel tests it took ten to twenty times
	// as long, and slowed the rest.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	learned := func(r *Runtime, name string) string {
		cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure
		l := r.jit.regLearned[r.jitRegKeyOf(cl)]
		if l == nil || l.jitLearned == nil {
			return "none"
		}
		var out []string
		for _, list := range [...][]jitInline{l.nativeCalls, l.inlines} {
			var s []string
			for i := range list {
				x := &list[i]
				s = append(s, fmt.Sprintf("%d:byCode=%v:forEach=%v", x.pc, x.byCode, x.forEach))
			}
			slices.Sort(s)
			out = append(out, strings.Join(s, ","))
		}
		return strings.Join(out, " | ")
	}
	kinds := []string{"none", "Go's", "the heap's"}
	got, answers := make([][]string, len(kinds)), make([]string, len(kinds))
	for i, kind := range kinds {
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		jitDefaultsForTest(r)
		if _, err := r.Run(compileForTest(t, collectedSetup)); err != nil {
			t.Fatal(err)
		}
		emptied := 0
		r.objSetOwnRaw(r.global, r.atoms.intern("used"), Obj(r.newNativeFunc("used", 0, func(*Runtime, Value, []Value) (Value, error) {
			if kind == "the heap's" {
				collectBelow(r, r.heap.CollectMinor)
				if calls := jitClassForTest(t, r, "each").regCalls; len(calls) != 0 && calls[0].callee == 0 {
					emptied++
				}
			}
			return Undefined, nil
		})), propDefault)
		round := compileForTest(t, "round(40)")
		for range 30 {
			if kind == "Go's" {
				runtime.GC()
				runtime.GC()
			}
			v, err := r.Run(round)
			if err != nil {
				t.Fatal(err)
			}
			answers[i] += fmt.Sprint(v.Number()) + ";"
		}
		if kind == "the heap's" && emptied == 0 {
			countErrorf(t, "no collection of the heap's emptied each's call of its function")
		}
		for _, name := range []string{"each", "round"} {
			got[i] = append(got[i], name+": "+learned(r, name))
		}
	}
	for i, kind := range kinds[1:] {
		if answers[0] != answers[1+i] {
			t.Errorf("the answers differ with %s collections: %s, without %s", kind, answers[1+i], answers[0])
		}
		if !slices.Equal(got[0], got[1+i]) {
			t.Errorf("learned with %s collections\n%s\nwithout\n%s", kind, strings.Join(got[1+i], "\n"), strings.Join(got[0], "\n"))
		}
	}
	for _, s := range got[0] {
		if !strings.Contains(s, "byCode=true") {
			t.Errorf("%s: no call learned by its code", s)
		}
	}
}

// byCodeWriteSrc is plainWriteSrc's with the writer made anew: work calls
// setm's closures, two of them made by mkset, at a call that learns them by
// their code, every turn, and at turn at gives Leaf.prototype an m of its
// own through it, a write Go makes for native code without a frame
// (jitGoCallPlain, jitStoreProp) that breaks work's code.
const byCodeWriteSrc = `
class Base { constructor() { this.x = 1 } m() { return 1 } }
class Leaf extends Base { constructor() { super(); this.y = 1 } }
var o = new Leaf();
var f2 = function () { return 2 };
var objs = [];
(function () { for (var k = 0; k < 24; k++) { var t = {}; t["q" + k] = 1; t.m = 0; objs.push(t) } })();
function mkset(k) { var c = 0; return function setm(x, v) { c += k; x.m = v; return c } }
var sets = [mkset(1), mkset(2)];
function work(n, at) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		s += sets[i & 1](i === at ? Leaf.prototype : objs[i % 24], i === at ? f2 : i) & 1;
		s += o.m();
	}
	return s;
}
`

// TestJITByCodeWriteBreaksAsker is TestJITPlainWriteBreaksAsker with the
// writer inlined by its code (byCodeWriteSrc), idle and while the collector
// marks: an inlined callee checked by its code makes the same calls of Go as
// one checked by its object, so the write that breaks work's code is left
// to Go's call with a frame (jitWriteBreaks), after which the code leaves,
// and the turns after it call Leaf's m.
func TestJITByCodeWriteBreaksAsker(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarkingNative(t, func(t *testing.T) {
		show := func(r *Runtime, code string) string {
			t.Helper()
			v, err := r.Run(compileForTest(t, code))
			if err != nil {
				t.Fatalf("%s: %v", code, err)
			}
			return r.strGo(v.String())
		}
		ref := newTestRuntime(t, Config{}.withNative(false))
		defer ref.Close()
		show(ref, byCodeWriteSrc+"''")
		want := show(ref, "'' + work(200, 150)")
		byCode := false
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
				if fn.Name != "work" {
					return
				}
				byCode = false
				for _, b := range f.Blocks {
					for _, v := range b.Values {
						byCode = byCode || v.Op == ssa.OpSameCode || v.Op == ssa.OpCodeIs
					}
				}
			}
		})
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		jitDefaultsForTest(r)
		show(r, byCodeWriteSrc+"''")
		for range 3 {
			show(r, "var t = 0; for (var j = 0; j < 300; j++) t += work(20, -1); '' + t")
		}
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern("work"))
		e := r.objFn(fn.Object()).closure.closureCode.jitReg
		if e == nil || e.code == nil || e.invalid || len(e.code.Cells()) == 0 {
			t.Fatalf("work has no valid code taking a chain by its cell: %+v", e)
		}
		if !byCode || !slices.Contains(jitInlinedNamesForTest(r, "work"), "setm") {
			t.Fatalf("work's code does not inline setm by its code (OpSameCode %v, inlined %v)", byCode, jitInlinedNamesForTest(r, "work"))
		}
		if got := show(r, "'' + work(200, 150)"); got != want {
			t.Fatalf("work(200, 150): %s, want the Go table's %s", got, want)
		}
		if !e.invalid && e.code != nil {
			t.Errorf("the addition left work's code valid")
		}
	})
}

// byCodeCases are functions, outer, that make a closure, h, at each of
// their invocations and call it from their own code, h captured by
// another closure of theirs so that the code cannot call it as the
// closure it made (ssa's calledClosures): outer only ever a native callee
// of drive's code, and only ever a level the handlers' bridge entered
// (drive's with statement keeps drive from the JIT); and a site that
// calls h or g, a function of the script's, two codes, one of them made
// anew.
var byCodeCases = []struct{ name, src string }{
	{"native callee", `
function outer(n, k) {
	function h(x) { return x * 2 + k }
	function other() { return h(1) }
	var s = other() & 1;
	for (var i = 0; i < n; i++) s = (s + h(i)) | 0;
	return s
}
function drive(m) { var t = 0; for (var j = 0; j < m; j++) t = (t + outer(40, j)) | 0; return t }`},
	{"bridged level", `
function outer(n, k) {
	function h(x) { return x * 2 + k }
	function other() { return h(1) }
	var s = other() & 1;
	for (var i = 0; i < n; i++) s = (s + h(i)) | 0;
	return s
}
function drive(m) { with ({}) {} var t = 0; for (var j = 0; j < m; j++) t = (t + outer(40, j)) | 0; return t }`},
	{"two codes", `
function g(x) { return x + 3 }
function outer(n, k) {
	function h(x) { return x * 2 + k }
	function other() { return h(1) }
	var s = other() & 1;
	for (var i = 0; i < n; i++) s = (s + (i & 1 ? h : g)(i)) | 0;
	return s
}
function drive(m) { var t = 0; for (var j = 0; j < m; j++) t = (t + outer(40, j)) | 0; return t }`},
}

// TestJITByCodeFromTheSecondClosure has each byCodeCases outer, run for
// a thousand invocations, learn h, a closure it makes anew at each, by its
// code once its call has met a second closure of it (jitLearnsByCode),
// wherever it learns it: one entry of h's code at the call, by its code,
// among its native calls and among its inlined ones as the next compile
// reads them (jitLearnedLive) -- g's beside it in the two codes' -- and no
// compile of outer in its last 500 invocations.
// Learned by their objects, each closure met had been an entry more, a
// compile again and a copy more inlined. The answers are the
// interpreter's. Idle and while the collector marks.
func TestJITByCodeFromTheSecondClosure(t *testing.T) {
	// Serial: the write-barrier flag (jitMarkingForTest) in its marking
	// runs.
	for _, marking := range []bool{false, true} {
		for _, c := range byCodeCases {
			t.Run(fmt.Sprintf("%s/marking=%v", c.name, marking), func(t *testing.T) {
				// Serial: the write-barrier flag, as above.
				if marking {
					jitMarkingForTest(t)
				}
				want := byCodeRun(t, Config{}, c.src, nil)
				byCodeRun(t, Config{JIT: true}.withNative(true), c.src, func(r *Runtime, got string, compiles uint32) {
					if got != want {
						t.Fatalf("got %.200s, want the interpreter's %.200s", got, want)
					}
					e := jitRegEntryNamedForTest(r, "outer")
					if e == nil || e.life == nil || e.life.jitLearned == nil {
						t.Fatal("outer has no code")
					}
					if e.life.ssaSerial != compiles {
						t.Errorf("outer compiled %d times in its last 500 invocations", e.life.ssaSerial-compiles)
					}
					for _, list := range []struct {
						name string
						l    []jitInline
					}{{"native calls", jitLearnedLive(e.life.nativeCalls)}, {"inlined calls", jitInlinedLive(e.life.inlines, e.life.nativeCalls)}} {
						// As the next compile reads them, an entry by its
						// object that one by its code superseded gone.
						hs, gs := 0, 0
						for _, x := range list.l {
							cl := x.closure()
							if cl == nil || cl.fn == nil {
								continue
							}
							switch cl.fn.Name {
							case "h":
								hs++
								if !x.byCode {
									t.Errorf("outer's %s: h learned by its object", list.name)
								}
							case "g":
								gs++
							}
						}
						if hs > 1 || list.name == "native calls" && hs != 1 {
							t.Errorf("outer's %s: %d entries of h's code, want one", list.name, hs)
						}
						if c.name == "two codes" && list.name == "native calls" && gs != 1 {
							t.Errorf("outer's %s: %d entries of g, want one", list.name, gs)
						}
					}
				})
			})
		}
	}
}

// byCodeRun runs src's drive(50) 20 times in a runtime made by cfg, the
// answers its answer, and then, if not nil, calls then with the runtime,
// the answer and outer's compiles after the first ten runs.
func byCodeRun(t *testing.T, cfg Config, src string, then func(r *Runtime, got string, compiles uint32)) string {
	t.Helper()
	r := newTestRuntime(t, cfg)
	defer r.Close()
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	var ans string
	var compiles uint32
	for i := 0; i < 20; i++ {
		if i == 10 && cfg.JIT {
			if e := jitRegEntryNamedForTest(r, "outer"); e != nil && e.life != nil {
				compiles = e.life.ssaSerial
			}
		}
		v, err := r.Run(compileForTest(t, "drive(50)"))
		if err != nil {
			t.Fatal(err)
		}
		ans += fmt.Sprintf(",%v", v.Number())
	}
	if then != nil {
		then(r, ans, compiles)
	}
	return ans
}

// A call of several functions, each checked by its code, loads the closure
// it is given once and compares its function with each (mir's byCode):
// whichever of them it is, at whatever place of the list, the call gives it
// its own closure and this, and what is none of them -- another function,
// another realm's closure of one of them, an arrow a construction made that
// reads new.target, a bound function, a built-in, a proxy, no function at
// all -- is called as the interpreter calls it, in tail position too.
func TestJITCallsCompareOneClosure(t *testing.T) {
	t.Parallel()
	// With a check due at every call a leaf is given a frame, whose runs count: it
	// has code of its own before the site has met a second closure of it.
	collectWhenDue(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function add(k) { return function (x) { return x + k } }
		function mul(k) { return function (x) { return x * k + this.z } }
		function xor(k) { return x => x ^ k }
		class Box {
			constructor(k) { this.k = k; this.nt = () => new.target === undefined ? 'call' : new.target.name }
			sub() { return x => x - this.k }
		}
		function late(k) { return x => x + '/' + k }
		function made() { return x => new.target === undefined ? x : new.target.name + x }
		var z = 100
		function drive(f, x) { const y = f(x); return y + 1 }
		function tail(f, x) { return f(x) }
		const makers = [add, mul, xor, k => new Box(k).sub(), () => made()]
		function rounds(n, from) {
			let s = 0
			for (let i = 0; i < n; i++) for (let j = 0; j < 4; j++) {
				const f = makers[(from + j) % makers.length](i & 7)
				s = (s + drive(f, i) + tail(f, i + 1)) | 0
			}
			return s
		}
		const others = [() => late(3), () => add(1).bind(null, 5), () => Math.abs, () => new Proxy(add(9), {}),
			() => new made(), () => new Box(2).nt, () => ({}), () => undefined, () => 7, () => Foreign.add4, () => Foreign.mul4]
		function odd(i) {
			const out = []
			for (const go of [drive, tail]) for (const m of [...makers, others[i], ...makers]) {
				try { out.push(go(m(3), 11)) } catch (e) { out.push(e.name + e.message) }
			}
			return out.join()
		}`
	for from := range 5 {
		t.Run(fmt.Sprint("from=", from), func(t *testing.T) {
			t.Parallel()
			most := map[string]int{}
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.noInline = func(*bytecode.Function) bool { return true }
				jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
					for _, b := range f.Blocks {
						for _, v := range b.Values {
							n := 0
							for _, s := range v.Calls() {
								if s.ByCode != 0 {
									n++
								}
							}
							most[fn.Name] = max(most[fn.Name], n)
						}
					}
				}
			})
			both := jitBothForTest(t, setup)
			for _, r := range []*Runtime{both.want, both.jit} {
				other := keepRealm(t, r)
				if _, err := r.RunIn(other, compileForTest(t, "var z = 1000; function add(k) { return function (x) { return x + k } }\nfunction mul(k) { return function (x) { return x * k + this.z } }\nvar add4 = add(4), mul4 = mul(4)")); err != nil {
					t.Fatal(err)
				}
				if err := r.SetProp(Obj(r.Global()), r.Intern("Foreign"), Obj(other.Global())); err != nil {
					t.Fatal(err)
				}
			}
			for range 30 {
				both.agree(t, fmt.Sprintf("rounds(200, %d)", from))
			}
			if most["drive"] < 3 || most["tail"] < 2 {
				t.Fatalf("calls check %v functions by their code, want 3 or more in drive, 2 in tail", most)
			}
			for range 3 {
				for i := range 11 {
					both.agree(t, fmt.Sprintf("odd(%d)", i), fmt.Sprintf("rounds(20, %d)", from))
				}
			}
		})
	}
}

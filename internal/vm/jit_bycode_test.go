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
	other := r.NewRealm()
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
	if fd := f.Object().fn(); fd == nil || fd.closure == nil || fd.closure.realm == r.Realm {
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
function round(n) {
	var items = [], s = 0;
	for (var i = 0; i < 32; i++) items.push(i);
	for (var j = 0; j < n; j++) {
		var f = adder(j & 7);
		each(items, f);
		items.forEach(adder(j & 3));
		s += f(0);
	}
	return s;
}
`

// TestJITLearningIgnoresCollections runs collectedSetup's round in two
// runtimes, the collector made to run before each round in one of them,
// which finds the closures the rounds before made dead: what the JIT
// learns must not depend on when the collector runs. The two learn each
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
		cl := r.global.getOwn(r.atoms.intern(name)).value().Object().fn().closure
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
	var got [2][]string
	var answers [2]string
	for i, collect := range []bool{false, true} {
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		jitDefaultsForTest(r)
		if _, err := r.Run(compileForTest(t, collectedSetup)); err != nil {
			t.Fatal(err)
		}
		round := compileForTest(t, "round(40)")
		for range 30 {
			if collect {
				runtime.GC()
				runtime.GC()
			}
			v, err := r.Run(round)
			if err != nil {
				t.Fatal(err)
			}
			answers[i] += fmt.Sprint(v.Number()) + ";"
		}
		for _, name := range []string{"each", "round"} {
			got[i] = append(got[i], name+": "+learned(r, name))
		}
	}
	if answers[0] != answers[1] {
		t.Errorf("the answers differ with collections: %s, without %s", answers[1], answers[0])
	}
	if !slices.Equal(got[0], got[1]) {
		t.Errorf("learned with collections\n%s\nwithout\n%s", strings.Join(got[1], "\n"), strings.Join(got[0], "\n"))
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
			return v.String().Go()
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
		e := fn.Object().fn().closure.closureCode.jitReg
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

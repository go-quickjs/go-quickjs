//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"sync"
	"testing"
)

// Every level of a run's native calls runs in the run's context, which
// each native call writes its callee's words to. What a level reads as
// its own -- new.target, its receiver, its arguments, its function, its
// home object, a generator's state -- is its header's, taken at its
// entry, or its frame's registers', never the context's after a nested
// call: these hold each against the interpreter, under the stress
// settings, idle and while the collector marks, after the nested calls
// that write the context over.

// jitLevelWordsStress are the stress settings of jitLevelWordsAgree.
var jitLevelWordsStress = []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}, {threshold: true, budget: 1, deopt: 2}}

// jitLevelWordsAgree runs setup and rounds with the JIT under the stress
// settings, idle and marking, each answer the interpreter's. The runtimes
// have eval, which some callees hold so that no native code runs them.
func jitLevelWordsAgree(t *testing.T, setup string, rounds ...string) {
	t.Helper()
	regBothMarkingParallel(t, func(t *testing.T) {
		for _, c := range jitLevelWordsStress {
			r := jitAgreesForTestKept(t, Config{}, c, "an evaluator", func(r *Runtime) { r.SetEvaluator(captureEvaluator) }, setup, rounds...)
			// An answer, not a throw both runtimes agree on.
			if _, err := r.Run(compileForTest(t, rounds[0])); err != nil {
				t.Fatalf("%s: %v; want an answer", rounds[0], err)
			}
		}
	})
}

// TestJITNewTargetAfterNestedConstruction has class constructors read
// new.target after constructions they make natively, which write the
// run's context's NewTarget over: B reads its own, not A2's -- as itself,
// as B2's super(), and with another new.target -- and an arrow made after
// them the one it encloses. Read from the context, B's new.target was A2.
func TestJITNewTargetAfterNestedConstruction(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitLevelWordsAgree(t, `
		class A { constructor(k) { this.a = k } }
		class A2 extends A { constructor(k) { super(k + 1); this.b = new.target === A2 } }
		class B { constructor(k) { const x = new A(k), y = new A2(k); this.t = new.target.name + x.a + y.a + y.b; const g = () => new.target; this.g = g().name } }
		class B2 extends B { constructor(k) { super(k); const z = new A2(k); this.u = new.target.name + z.a } }
		function NT() {}
		function m(n) {
			let s = ''
			for (let i = 0; i < n; i++) {
				const b = new B(i), r = Reflect.construct(B, [i], NT), b2 = new B2(i), r2 = Reflect.construct(B2, [i], NT)
				s += b.t + b.g + '|' + r.t + r.g + '|' + b2.t + b2.g + b2.u + '|' + r2.t + r2.g + r2.u + ';'
			}
			return s.length + ':' + s.slice(-160)
		}`, `m(50)`, `m(300)`, `m(1000)`, `m(3000)`)
}

// TestJITNewTargetOfPlainCalls has a function that reads new.target
// called plainly and constructed, after constructions of its own: a plain
// call's new.target is undefined, whatever its header or the context last
// held, and a construction's its own.
func TestJITNewTargetOfPlainCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitLevelWordsAgree(t, `
		class A { constructor(k) { this.a = k } }
		function F(k) { const x = new A(k); const g = () => new.target; return (new.target === undefined ? 'u' : new.target.name) + (g() === new.target) + x.a }
		function G(k) { const f = new F(k); return F(k) + '/' + (f instanceof F) }
		function m(n) { let s = ''; for (let i = 0; i < n; i++) s += F(i) + G(i) + Reflect.construct(F, [i], A).constructor.name + ';'; return s.length + ':' + s.slice(-120) }`,
		`m(50)`, `m(300)`, `m(1000)`, `m(3000)`)
}

// TestJITNewTargetOfArrowsByCode has calls that check their function by its
// code (ssa.CallSite's ByCode) meet arrows of one code made in calls,
// whose new.target is undefined, and in constructions, whose is the one
// they captured: called where they were made, by another function, in
// tail position and by a loop native code makes, and again after the other
// kind. The check compared the code alone, and an arrow made in a
// construction read undefined.
func TestJITNewTargetOfArrowsByCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitLevelWordsAgree(t, `
		function call(g, a) { return g(a) + '' }
		function tail(g, a) { 'use strict'; return g(a) }
		function F(o, k) {
			const g = a => { let s = ''; for (let j = 0; j < 2; j++) s += j + a; return new.target === undefined ? s + 'u' : s + new.target.name }
			o.own = g(k)
			o.call = call(g, k)
			o.tail = tail(g, k)
			o.loop = [k, k + 1].map(x => new.target === undefined ? x : -x).join()
		}
		function NT() {}
		const forms = [(o, i) => { F(o, i) }, (o, i) => { new F(o, i) }, (o, i) => { Reflect.construct(F, [o, i], NT) }]
		function m(k, n) {
			const o = {}, f = forms[k]
			let s = ''
			for (let i = 0; i < n; i++) { f(o, i); s += o.own + o.call + o.tail + o.loop }
			return s.length + ':' + s.slice(-90)
		}`, `m(0, 1000)`, `m(1, 1000)`, `m(0, 1000)`, `m(2, 1000)`, `m(1, 300)`, `m(0, 300)`)
}

// TestJITNewTargetBelowTop has constructed levels below the top when a
// call of Go their callee made unwinds into them: C, constructed directly
// and through D's and E's super(), calls helper natively, which calls
// Inner through Go (a direct eval); Inner throws every third call, which
// C catches before it reads new.target.
func TestJITNewTargetBelowTop(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitLevelWordsAgree(t, jitNewTargetBelowTopSrc,
		`make(50)`, `make(300)`, `make(1000)`, `make(3000)`, `make2(50)`, `make2(300)`, `make2(1000)`, `make2(3000)`)
}

// jitNewTargetBelowTopSrc is TestJITNewTargetBelowTop's script.
const jitNewTargetBelowTopSrc = `
	function Inner(k) { eval(''); if (k % 3 === 0) throw new Error('x' + k); return k }
	function helper(k) { return Inner(k) + 1 }
	function C(k) {
		let r
		try { r = helper(k) } catch (e) { r = -1 }
		this.v = (new.target ? new.target.name : 'none') + ':' + r + ':' + (this instanceof D)
	}
	class D extends C { constructor(k) { super(k); this.w = new.target === D } }
	class E extends D { constructor(k) { super(k); this.x = new.target.name } }
	function NT() {}
	class E2 extends D {
		constructor(k) {
			super(k)
			let r
			try { r = helper(k) } catch (e) { r = -2 }
			this.x = new.target.name + r
		}
	}
	function NT2() {}
	function make2(n) {
		let s = ''
		for (let i = 0; i < n; i++) { const a = new E2(i), b = Reflect.construct(E2, [i], NT2); s += a.x + a.v + '|' + b.x + b.v + ';' }
		return s.length + ':' + s.slice(-90)
	}
	function make(n) {
		let s = ''
		for (let i = 0; i < n; i++) {
			const c = new C(i), d = new D(i), e = new E(i)
			const rc = Reflect.construct(C, [i], NT), rd = Reflect.construct(D, [i], E)
			s += c.v + '|' + d.v + d.w + '|' + e.v + e.w + e.x + '|' + rc.v + '|' + rd.v + rd.w + ';'
		}
		return s.length + ':' + s.slice(-90)
	}`

// TestJITNewTargetOfLevelFrames reads the new.target of every frame Go
// makes of a constructed level (jitRegPushLevel): each construction of a
// round makes E's levels, D's and C's below it, all with new.target E, or
// with NT where Reflect.construct gives it -- the construction's, never a
// level's above or beside it. Before the frames read it from their level's
// header, those of levels below the top had another's.
func TestJITNewTargetOfLevelFrames(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var mu sync.Mutex
	var r *Runtime
	want, checked, wrong := "", 0, []string{}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.levelFrame = func(f *frame, construct bool) {
			if !construct || f.cl == nil {
				return
			}
			switch f.cl.fn.Name {
			case "C", "D", "E":
			default:
				return
			}
			got := "none"
			if o := f.newTarget; o.IsObject() {
				got = r.objFn(o.Object()).closure.fn.Name
			}
			mu.Lock()
			checked++
			if got != want && len(wrong) < 5 {
				wrong = append(wrong, f.cl.fn.Name+" with "+got)
			}
			mu.Unlock()
		}
	})
	r = jitRuntimeForTest(t, Config{JIT: true})
	r.jitCallThreshold, r.jitICThreshold = 30, 30
	r.SetEvaluator(captureEvaluator)
	if _, err := r.Run(compileForTest(t, jitNewTargetBelowTopSrc)); err != nil {
		t.Fatal(err)
	}
	for _, round := range []struct{ target, src string }{
		{"E", `(() => { let s = 0; for (let i = 0; i < 3000; i++) s += new E(i).x.length; return s })()`},
		{"NT", `(() => { let s = 0; for (let i = 0; i < 3000; i++) s += Reflect.construct(D, [i], NT).v.length; return s })()`},
	} {
		mu.Lock()
		want = round.target
		mu.Unlock()
		if _, err := r.Run(compileForTest(t, round.src)); err != nil {
			t.Fatal(err)
		}
	}
	if checked == 0 {
		t.Fatal("no frame made of a constructed level")
	}
	if len(wrong) != 0 {
		t.Fatalf("of %d frames of constructed levels, frames with another's new.target: %v", checked, wrong)
	}
	t.Logf("%d frames of constructed levels", checked)
}

// TestJITLevelWordsAfterNestedCalls holds each other word a level reads
// as its own against nested native calls that write the run's context
// over: its receiver captured by arrows, after a call of a method of
// another; its arguments, read natively and by Go, after nested calls with
// arguments and a forwarding apply, in a run's own level and a native
// callee's; arguments.callee; super's home object; new.target in a
// function's arrow; a generator's state across another's.
func TestJITLevelWordsAfterNestedCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cases := map[string]string{
		"arrowThis": `
			const o2 = { v: 2, g(k) { return this.v + k } }
			const o1 = { v: 1, m(k) { const a = o2.g(k); const f = () => this; const b = f(); return a + ':' + (b === this) + ':' + b.v } }
			function run(n) { let s = ''; for (let i = 0; i < n; i++) s += o1.m(i) + ';'; return s.length + ':' + s.slice(-60) }`,
		"arrowThisMany": `
			class P { constructor(v) { this.v = v } g(k) { return this.v + k } h(q, k) { const x = q.g(k); const fs = [() => this.v, () => this, () => this.v * 2]; return x + ':' + fs[0]() + ':' + (fs[1]() === this) + ':' + fs[2]() } }
			function run(n) { const a = new P(3), b = new P(5); let s = ''; for (let i = 0; i < n; i++) s += a.h(b, i) + b.h(a, i) + ';'; return s.length + ':' + s.slice(-80) }`,
		"argumentsGo": `
			function tgt(a, b, c) { return (a | 0) + (b | 0) * 10 + (c | 0) * 100 }
			function fw() { return tgt.apply(this, arguments) }
			function lvl() { const x = fw(7, 8, 9); let s = 0; for (let i = 0; i < arguments.length; i++) s += arguments[i] * (i + 1); return x + ':' + s + ':' + arguments.length + ':' + Array.prototype.join.call(arguments) }
			function mid(k) { return lvl(k, k + 1) + '/' + lvl(k) }
			function run(n) { let s = ''; for (let i = 0; i < n; i++) s += mid(i) + ';'; return s.length + ':' + s.slice(-80) }`,
		"argumentsCallee": `
			function inner2(a) { return arguments.callee === inner2 ? a : -a }
			function outer2(a) { const y = inner2(a + 1); return y + ':' + (arguments.callee === outer2) + ':' + arguments.length }
			function mid(k) { return outer2(k, 1) }
			function run(n) { let s = ''; for (let i = 0; i < n; i++) s += mid(i) + ';'; return s.length + ':' + s.slice(-80) }`,
		"homeObject": `
			const base = { who() { return 'base' }, id(k) { return k } }
			const o = { __proto__: base, who() { return 'o:' + super.who() }, m(k) { const z = other.n(k); return z + super.id(k) + this.who() } }
			const ob = { who() { return 'ob' }, n(k) { return k * 2 } }
			const other = { __proto__: ob, n(k) { return super.n(k) + 1 } }
			function run(n) { let s = ''; for (let i = 0; i < n; i++) s += o.m(i) + ';'; return s.length + ':' + s.slice(-80) }`,
		"newTargetFn": `
			function A(k) { this.a = k }
			function F(k) { const x = new A(k); this.t = (new.target === F) + ':' + x.a; const g = () => new.target; this.u = g() === F }
			function run(n) { let s = ''; for (let i = 0; i < n; i++) { const f = new F(i); s += f.t + f.u + ';' } return s.length + ':' + s.slice(-80) }`,
		"arrowNewTarget": `
			class A { constructor(k) { this.a = k } }
			class B { constructor(k) { const x = new A(k); const g = () => new.target; this.t = g().name + x.a } }
			function NT() {}
			function run(n) { let s = ''; for (let i = 0; i < n; i++) s += new B(i).t + Reflect.construct(B, [i], NT).t + ';'; return s.length + ':' + s.slice(-80) }`,
		"generator": `
			function* g(n) { let s = 0; for (let i = 0; i < n; i++) { const v = yield i; s += (v | 0) + h(i) } return s }
			function h(k) { const it = g2(k); let t = 0; for (const x of it) t += x; return t }
			function* g2(k) { yield k; yield k + 1 }
			function run(n) { let s = ''; for (let i = 0; i < n; i++) { const it = g(5); let r = it.next(); let c = 0; while (!r.done) r = it.next(++c); s += r.value + ';' } return s.length + ':' + s.slice(-80) }`,
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jitLevelWordsAgree(t, setup, `run(50)`, `run(300)`, `run(1000)`, `run(3000)`)
		})
	}
}

// TestJITConstructionAfterNestedDerivedConstruction has a class's
// constructor construct a derived class natively, then make an arrow that
// reads new.target, which leaves the constructor's code for Go: the
// frame Go makes of its level has its own receiver, the construction's
// result, and its own new.target, which the arrow takes. Read from the
// run's context, both were the nested construction's: the result an
// object with none of B's properties, the arrow's new.target A2.
func TestJITConstructionAfterNestedDerivedConstruction(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitLevelWordsAgree(t, `
		class A { constructor(k) { this.a = k } }
		class A2 extends A { constructor(k) { super(k + 1); this.b = new.target === A2 } }
		class B { constructor(k) { const y = new A2(k); this.t = y.a; const g = () => new.target; this.g = g().name } }
		class B3 { constructor(k) { const y = new A2(k); this.t = y.a + ':' + y.b; const h = () => this; this.h = h() === this } }
		function NT() {}
		function m(n) {
			let s = ''
			for (let i = 0; i < n; i++) {
				const b = new B(i), r = Reflect.construct(B, [i], NT), c = new B3(i)
				s += b.t + b.g + (b instanceof B) + '|' + r.t + r.g + '|' + c.t + c.h + (c instanceof B3) + ';'
			}
			return s.length + ':' + s.slice(-120)
		}`, `m(50)`, `m(300)`, `m(1000)`, `m(3000)`)
}

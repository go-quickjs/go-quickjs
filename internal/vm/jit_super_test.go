//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
)

// superSetup's methods read and write their home objects' prototypes'
// properties through super, in loops: a method's call, a getter's and a
// setter's (the receiver the instance), a computed key's, an object
// literal's method's, a static method's and an async method's; nul's class
// extends null, whose super read throws.
const superSetup = `
	class A {
		constructor() { this.n = 1 }
		m(x) { return x + this.n }
		get g() { return this.n * 10 }
		set s(v) { this.seen = v }
		static st(x) { return x * 2 }
	}
	class B extends A {
		m(x) { let s = 0; for (let i = 0; i < 4; i++) s += super.m(i + x); return s + super.g }
		k(x) { let s = 0; const name = 'm'; for (let i = 0; i < 3; i++) s += super[name](x); super.s = s; return s + this.seen }
		w(x) { for (let i = 0; i < 2; i++) super[x] = i; return this[x] }
		static st(x) { let s = 0; for (let i = 0; i < 3; i++) s += super.st(x + i); return s }
		async am(x) { let s = 0; for (let i = 0; i < 2; i++) s += super.m(await x + i); return s }
	}
	const lit = { __proto__: { f(x) { return x * 3 } }, f(x) { let s = 0; for (let i = 0; i < 3; i++) s += super.f(x + i); return s } }
	class N extends null { r() { for (let i = 0; i < 2; i++) super.x; return 1 } }
	var out = []
	function run(n) {
		const b = new B()
		let s = 0
		for (let i = 0; i < n; i++) {
			s += b.m(i) + b.k(i) + b.w('p' + (i & 3)) + B.st(i) + lit.f(i)
			b.am(i).then(v => out.push(v))
		}
		return s
	}
	function nul() { try { return N.prototype.r() } catch (e) { return e.constructor.name + ': ' + e.message } }`

// A super reference's read or write -- super.k, super[k], and its base --
// is Go's from native code (ssa.GoHost) on the frame Go entered the code
// with, which has the function object whose home object it reads through,
// and the this it reads with: a method's loop of super calls stays native.
// Such methods -- 117 of npm's own functions -- had been refused whole.
// A native call of one writes its function object to its callee's context
// (ssa.CallSite's Function, ir.Program's FrameCallee), where Go finds it
// for the frame of its level it makes the reference on: they have call
// entries (TestJITSuperReferencesCalledNatively). Each answer is the
// interpreter's, the throws included.
func TestJITSuperReferences(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	defer holdCollectorNow(t)()
	both := jitBothForTest(t, superSetup)
	for range 3 {
		both.agree(t, `run(200)`, `nul()`, `out.length + ':' + out.slice(-3).join()`)
	}
	r := both.jit
	for _, src := range []string{`B.prototype.m`, `B.prototype.k`, `B.prototype.w`, `B.st`, `lit.f`} {
		cl := (*closure)(nil)
		if v, err := r.Run(compileForTest(t, src)); err == nil && v.IsObject() && r.objFn(v.Object()) != nil {
			cl = r.objFn(v.Object()).closure
		}
		cv, ok := jitViewByFnForTest(r, cl)
		e := cv.e
		if !ok || e.ssaStats.entries == 0 && jitLinkInForTest(r, cl) == 0 {
			t.Fatalf("%s never ran natively: %+v", src, e)
		}
		if cv.code.CallEntry() == 0 {
			t.Errorf("%s has no call entry", src)
		}
		if e.ssaStats.hosts > 8 {
			t.Errorf("%s left native code %d times", src, e.ssaStats.hosts)
		}
	}
	jitAgreesForTest(t, superSetup, `run(20)`, `nul()`, `run(30)`, `out.join()`)
}

// definitionSetup's callees, called natively by loops, make classes and
// object literals with methods, accessors and private members: point's
// literal has a method and an accessor, which its home object is given;
// cls makes a class extending Root, with a method, a getter and a static
// method; mixin's has a private field and a private method too, whose
// methods' object it keeps in a local, which a native callee's frame Go
// makes does not have, so it stays Go's to call; counter's literal method
// reads super.
const definitionSetup = `
	function point(x, y) { return { x, y, len() { return this.x + this.y }, get twice() { return this.len() * 2 } } }
	function mixin(Base, k) {
		return class extends Base {
			#v = k
			#bump() { return this.#v + 1 }
			get v() { return this.#bump() }
			static make() { return new this() }
		}
	}
	class Root { constructor() { this.r = 1 } }
	function cls(k) { return class extends Root { m() { return k + this.r } get g() { return k * 2 } static s() { return k } } }
	function counter(n) { return { __proto__: { base() { return n } }, get() { return super.base() + 1 } } }
	function run(n) {
		let s = 0
		for (let i = 0; i < n; i++) {
			const p = point(i, 2)
			s += p.len() + p.twice
			const C = mixin(Root, i)
			s += new C().v + C.make().r
			s += counter(i).get()
			const D = cls(i)
			s += new D().m() + new D().g + D.s()
		}
		return s
	}
	function ext(p) { return class extends p { q() { return 1 } } }
	function runExt(n) { let s = 0, errs = ''; for (let i = 0; i < n; i++) { try { const C = ext(i % 50 === 49 ? 5 : Root); s += typeof C === 'function' ? 1 : 0 } catch (e) { errs = e.constructor.name + ': ' + e.message } } return s + ':' + errs }
	function runLit(n) { let s = 0; for (let i = 0; i < n; i++) { const p = point(i, 2); s += p.x + p.y } return s }
	function runCls(n) { let s = 0; for (let i = 0; i < n; i++) { const D = cls(i); s += typeof D === 'function' ? 1 : 0 } return s }`

// A native callee's definitions of class members and object literals'
// methods -- new_class, set_home_object, define_method, a getter's, a
// private name's and member's, install_private_methods -- are Go's from
// native code, on the frame Go makes of its level (jitRegGoCallNested),
// which has its closure and this, or with no frame where they run no
// script and throw nothing (jitRegFrameless): they read no local, which
// native code holds, nor the function object, which it has not (compile's
// regDefinition).
// Such callees -- 161 functions of npm's own code making classes, 124
// literals' methods, 190 private members' -- had been called by Go.
func TestJITDefinitionCallees(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	defer holdCollectorNow(t)()
	jitNoInlineForTest(t, "point")
	inlined := jitRegInlinedForTest(t)
	both := jitBothForTest(t, definitionSetup)
	for range 6 {
		both.agree(t, `run(100)`, `runLit(200)`, `runCls(200)`, `runExt(100)`)
	}
	r := both.jit
	for _, name := range []string{"point", "cls", "ext"} {
		caller := map[string]string{"point": "runLit", "cls": "runCls", "ext": "runExt"}[name]
		if jitRegInlinesForTest(t, r, inlined, caller, name) {
			// The register form inlines a callee whose definitions are Go's
			// from native code, which the stack form calls natively: each
			// of its calls runs inlined, none a native call.
			_, link := jitLinkedForTest(t, r, name)
			in := link.in
			both.agree(t, `runLit(200)`, `runCls(200)`, `runExt(200)`)
			if link.in != in {
				t.Errorf("%s, inlined in %s, was called natively %d times", name, caller, link.in-in)
			}
			continue
		}
		_, link := jitLinkedForTest(t, r, name)
		in := link.in
		both.agree(t, `runLit(200)`, `runCls(200)`, `runExt(200)`)
		if link.in-in < 150 {
			cv, _ := jitViewNamedForTest(r, caller)
			t.Errorf("%s was called natively %d times of 200 (%s: %+v)", name, link.in-in, caller, cv.e.ssaStats)
		}
	}
	jitAgreesForTest(t, definitionSetup, `run(10)`, `run(30)`, `run(10)`, `runExt(30)`, `runLit(30)`, `runCls(30)`)
}

// Methods whose super references read their function object's home object
// -- a method's, a static method's, an object literal's method's -- are
// called natively: the call writes the function object to the callee's
// context (ssa.CallSite's Function), which Go gives the frame of the
// callee's level it makes the reference on. A function that pushes its own
// function object (push_callee: a named function expression's name read
// inside it) is too. Each answer is the interpreter's, at every stress
// setting, and the loop calls each method natively, making no call of Go.
func TestJITSuperReferencesCalledNatively(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		class A { m(x) { return x + 1 } static st(x) { return x * 2 } get g() { return 5 } }
		function mix(s) { for (let i = 0; i < 8; i++) s = (s * 31 + i) % 1000003; return s }
		class B extends A {
			m(x) { return mix(super.m(x)) + (x & 1 ? super.g : 0) }
			static st(x) { return mix(super.st(x) - 1) }
			n(x) { super.seen = x; return mix(this.seen) }
		}
		const lit = { __proto__: { f(x) { return x * 7 } }, f(x) { return mix(super.f(x) + 1) } }
		const named = function self(n) { return n > 0 ? typeof self + n : 0 }
		var b = new B()
		function loop(n) { let s = 0; for (let i = 0; i < n; i++) s += b.m(i) + B.st(i) + lit.f(i) + b.n(i); return s }
		function selfs(n) { let s = 0; for (let i = 0; i < n; i++) s += named(i + 1).length; return s }`
	r := jitAgreesForTest(t, setup, `loop(200)`, `selfs(200)`, `loop(200)`, `selfs(200)`, `loop(200)`, `loop(200)`, `loop(200)`)
	m := jitNativeForTest(t, r, "loop")
	runtime.GC()
	defer holdCollectorNow(t)()
	// Each callee's link, the register form's where it runs register
	// code (regLinks).
	var callees []*jitLink
	for _, src := range []string{`B.prototype.m`, `B.st`, `lit.f`, `B.prototype.n`} {
		v, err := r.Run(compileForTest(t, src))
		if err != nil || !v.IsObject() || r.objFn(v.Object()) == nil {
			t.Fatalf("%s: %v, %v", src, v, err)
		}
		cl := r.objFn(v.Object()).closure
		cv, ok := jitViewByFnForTest(r, cl)
		if !ok || cv.code.CallEntry() == 0 || cv.link(r, cl) == nil {
			t.Fatalf("%s has no code native callers call: %+v", src, cv.e)
		}
		callees = append(callees, cv.link(r, cl))
	}
	ins := make([]uint64, len(callees))
	for i, e := range callees {
		ins[i] = e.in
	}
	goCalls := m.ssaStats.goCalls
	if v, err := r.Run(compileForTest(t, `''+loop(100)`)); err != nil || r.strGo(v.String()) != "195753851" {
		t.Fatalf("loop(100) = %s, %v; want 195753851", r.strGo(v.String()), err)
	}
	for i, e := range callees {
		if d := e.in - ins[i]; d != 100 {
			t.Errorf("callee %d was called natively %d times, want 100", i, d)
		}
	}
	if d := m.ssaStats.goCalls - goCalls; d != 0 {
		t.Errorf("loop made %d calls of Go, want none", d)
	}
	if e := jitNativeForTest(t, r, "selfs"); e == nil {
		t.Fatal("selfs never ran natively")
	}
	jitDifferential(t, setup+`; [loop(100), selfs(100), loop(50)].join()`)
}

// A computed super assignment, super[k] = v, reads four registers -- the
// reference's base, its key, the value and this, the receiver -- which Go
// runs whole from native code (ir.Instruction's Fourth), the loop going on
// natively after it: a setter on the prototype is called with this, a
// write the base's property refuses throws in strict code, as a method's
// is, and a base of null throws. Read three at most, it had left native
// code at each assignment. Each answer is the interpreter's, and the
// loops leave native code at none of their assignments.
func TestJITSuperSetIndexWhole(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// Its assignments' keys learned at its exits and compiled for: its
	// function's code compiled at the first check (osrAtCompile), which
	// learns. Compiled at a later call, after code for a frame's loop
	// alone learned it, its first compile already knows it.
	jitOSRAtCompileForTest(t)
	setup := `
		class A { set s(v) { this.seen = v * 2 } }
		Object.defineProperty(A.prototype, 'ro', { value: 1, writable: false })
		class B extends A {
			w(n) { let t = 0; for (let i = 0; i < n; i++) { super['p' + (i & 3)] = i; t += this['p' + (i & 3)] } return t }
			s(n) { let t = 0; const k = 's'; for (let i = 0; i < n; i++) { super[k] = i; t += this.seen } return t }
			ro(n) { try { for (let i = 0; i < n; i++) super[i < n - 1 ? 'x' : 'ro'] = i } catch (e) { return e.constructor.name + this.x } }
		}
		const lit = { __proto__: null, w(n) { try { for (let i = 0; i < n; i++) super[i] = i } catch (e) { return e.constructor.name + ': ' + e.message } } }
		var b = new B()
		function run(n) { return b.w(n) + ':' + b.s(n) + ':' + b.ro(n) + ':' + lit.w(n) }`
	defer holdCollectorNow(t)()
	both := jitBothForTest(t, setup)
	for range 4 {
		both.agree(t, `run(100)`)
	}
	r := both.jit
	for _, src := range []string{`B.prototype.w`, `B.prototype.s`} {
		v, err := r.Run(compileForTest(t, src))
		if err != nil || !v.IsObject() || r.objFn(v.Object()) == nil {
			t.Fatalf("%s: %v, %v", src, v, err)
		}
		cl := r.objFn(v.Object()).closure
		cv, ok := jitViewByFnForTest(r, cl)
		if !ok || cv.e.ssaStats.entries == 0 && jitLinkInForTest(r, cl) == 0 {
			t.Fatalf("%s never ran natively: %+v", src, cv.e)
		}
		hosts := cv.e.ssaStats.hosts
		both.agree(t, `run(200)`)
		if n := cv.e.ssaStats.hosts - hosts; n != 0 {
			t.Errorf("%s left native code %d times", src, n)
		}
	}
	jitAgreesForTest(t, setup, `run(20)`, `run(30)`, `run(50)`)
}

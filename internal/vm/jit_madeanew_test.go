//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// envsSetup's functions each call, at one site, two closures of one
// function by turns, each over an environment of its own: a leaf that reads
// what it captured (reads); one that writes a binding the caller captures
// too, which the caller reads around the call (shared); one that writes a
// cell of its own, read by another closure over the same cell (cells); a
// callee of a loop and a call of its own, which is not inlined (calls); and
// one met by a second closure only after its first has run for long (late).
const envsSetup = `
function reads(n) {
	const mk = function (k) { return function () { return k } };
	const fs = [mk(3), mk(50)];
	let s = 0;
	for (let i = 0; i < n; i++) s += fs[i & 1]();
	return s;
}
function shared(n) {
	let g = 0;
	const mk = function (k) { return function () { g += k; return g } };
	const fs = [mk(1), mk(10)];
	let before = 0, after = 0, got = 0;
	for (let i = 0; i < n; i++) { before += g; got += fs[i & 1](); after += g }
	return before + ":" + got + ":" + after + ":" + g;
}
function counter(k) { let c = 0; return { add: function (x) { c += x * k }, get: function () { return c } } }
function cells(n) {
	const a = counter(1), b = counter(100), cs = [a, b];
	let s = 0;
	for (let i = 0; i < n; i++) { const c = cs[i & 1]; c.add(i & 3); s += c.get() - cs[i + 1 & 1].get() }
	return s + ":" + a.get() + ":" + b.get();
}
function tally(o, x) { o.n += x; return o.n }
function calls(n) {
	const mk = function (k) { const o = { n: 0 }; return function (x) { let s = 0; for (let j = 0; j < 3; j++) s += tally(o, x * k + j); return s } };
	const fs = [mk(1), mk(7)];
	let s = 0;
	for (let i = 0; i < n; i++) s += fs[i & 1](i & 7);
	return s;
}
function late(n, at) {
	const mk = function (k) { let c = 0; return function () { c += k; return c } };
	let f = mk(1), s = 0;
	for (let i = 0; i < n; i++) { if (i === at) f = mk(1000); s += f() }
	return s;
}`

// TestJITOneSiteTwoEnvironments calls envsSetup's closures of one function
// over two environments by turns at one site, in a leaf inlined by its code
// and in a callee that is not: each reads and writes its own environment,
// whichever the call met before it, and a binding the caller captures is
// read anew past the call -- the interpreter's answers, idle and while the
// collector marks, with the calls checked by the closures' code.
func TestJITOneSiteTwoEnvironments(t *testing.T) {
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
			byCode := map[string]bool{}
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
					byCode[fn.Name] = false
					for _, b := range f.Blocks {
						for _, v := range b.Values {
							ok := v.Op == ssa.OpSameCode || v.Op == ssa.OpCodeIs ||
								v.Op == ssa.OpCall && slices.ContainsFunc(v.Calls(), func(c *ssa.CallSite) bool { return c.ByCode != 0 })
							byCode[fn.Name] = byCode[fn.Name] || ok
						}
					}
				}
			})
			var rounds []string
			for i := range 8 {
				n := 200 << (i / 2)
				rounds = append(rounds, fmt.Sprintf("reads(%d)", n), fmt.Sprintf("shared(%d)", n), fmt.Sprintf("cells(%d)", n),
					fmt.Sprintf("calls(%d)", n), fmt.Sprintf("late(%d, %d)", n, n*3/4))
			}
			jitAgreesForTest(t, envsSetup, rounds...)
			for _, name := range []string{"reads", "shared", "cells", "calls", "late"} {
				if !byCode[name] {
					t.Errorf("%s's code checks no call by its code: %v", name, byCode)
				}
			}
		})
	}
}

// madeAnewKinds are the sites of TestJITSitesMadeAnewCompileOnce: the
// statement of site i, which makes a function or a class anew and calls or
// constructs with it.
var madeAnewKinds = []struct {
	name string
	site string
}{
	{"called", `{ const q = function (k) { let s = 0; for (let j = 0; j < 3; j++) s += k * j + n; return s + %d }; t += q(n); if (n < 0) keep = q }`},
	{"class", `{ class C { m() { return %d } } t += new C().m() }`},
	{"class of fields", `{ class C { x = %d; y = 2; m() { return this.x + this.y } } t += new C().m() }`},
	{"derived class", `{ class C extends Base { m() { return super.m() + %d } } t += new C().m() }`},
	{"class of a constructor", `{ class C { constructor(x) { this.x = x + %d } m() { return this.x } } t += new C(n).m() }`},
	{"constructor", `{ const F = function (x) { this.x = x; this.y = %d }; const o = new F(n); t += o.x + o.y }`},
	{"private method", `{ class C { #p() { return %d } m() { return this.#p() } } t += new C().m() }`},
	{"static private", `{ class C { static #p = %d; static m() { return C.#p } } t += C.m() }`},
}

// A function with many sites that each make a function or a class anew at
// every run, and call it or construct with it, is compiled once, or once
// more for all it learned together: a call goes by its callee's code from
// the second closure of it (jitLearnsByCode), a construction is Go's from
// the second constructor of one code (regNewMet), and the interpreter's
// feedback says so before the first compile. Each site had learned four
// constructors by their objects and left native code at each, and a derived
// class's, learned one at the function's first native run, had missed at
// the next: compiled again for an entry past each such exit, once a site.
// The interpreter runs outer 32 times before its first compile, as many as
// a site needs to meet its second function many times over.
func TestJITSitesMadeAnewCompileOnce(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const sites = 12
	for _, k := range madeAnewKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			var b strings.Builder
			b.WriteString("var keep; class Base { m() { return 1 } }\nfunction outer(n) { let t = 0;\n")
			for i := range sites {
				fmt.Fprintf(&b, k.site+"\n", i)
			}
			b.WriteString("return t }\nfunction drive(m) { let s = 0; for (let i = 0; i < m; i++) s += outer(i & 15); return s }")
			events := jitTierTraceForTest(t)
			_, run := jitTierRuntimeForTest(t, 32, b.String())
			for range 6 {
				run(`drive(400)`)
			}
			compiles := 0
			for _, e := range *events {
				if e.Func.Name == "outer" && !e.Deopt {
					compiles++
				}
			}
			if compiles == 0 || compiles > 2 {
				countErrorf(t, "outer compiled %d times, want 1 or 2:\n%s", compiles, jitTierLines(*events))
			}
		})
	}
}

// A construction that holds its constructor, or meets several of codes
// apart, is made natively as before, each constructor's objects from its
// pool; a site that meets a second constructor of one code knows them by
// their code (jitRegNewOfCode), whether the interpreter meets it or native
// code does.
func TestJITConstructorsOfCodesApartStayNative(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
	function A(x) { this.x = x } function B(x) { this.x = x; this.y = 1 }
	function mk() { return function (x) { this.x = x; this.z = 2 } }
	function make(F, n) { let s = 0; for (let i = 0; i < n; i++) s += new F(i).x; return s }
	function apart(n) { let s = 0; for (let i = 0; i < n; i++) s += new (i & 1 ? A : B)(i).x; return s }
	const M = mk(), N = mk();
	function anew(n) { let s = 0; for (let i = 0; i < n; i++) s += new (i < n - 9 ? M : N)(i).x; return s }`
	both := jitBothForTest(t, src)
	for range 12 {
		both.agree(t, `make(A, 500) + ":" + apart(500) + ":" + anew(500)`)
	}
	for _, c := range []struct {
		name            string
		objects, byCode int
	}{{"make", 1, 0}, {"apart", 2, 0}, {"anew", 0, 1}} {
		l := jitNativeForTest(t, both.jit, c.name)
		objects, byCode := 0, 0
		for i := range l.nativeCalls {
			if x := &l.nativeCalls[i]; x.pool != nil && x.byCode {
				byCode++
			} else if x.pool != nil {
				objects++
			}
		}
		if len(l.genericCalls) != 0 || objects != c.objects || byCode != c.byCode {
			t.Errorf("%s's construction knows %d constructors by their objects and %d by their code, and is Go's: %v; want %d, %d, false",
				c.name, objects, byCode, len(l.genericCalls) != 0, c.objects, c.byCode)
		}
	}
}

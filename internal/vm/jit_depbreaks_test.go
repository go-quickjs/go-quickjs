//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"strings"
	"testing"
)

// chainBreakSetup is a prototype chain compiled code depends on, which
// brk, given B's prototype, breaks, and code that reads by it.
const chainBreakSetup = `
	function A() { this.a = 1 } A.prototype.k = 1; A.prototype.j = 1;
	function B() { this.a = 1 } B.prototype = Object.create(A.prototype); B.prototype.z = 3;
	new A; new A; new B; new B;
	function brk(x) { Object.defineProperty(x, "own", { value: 1, configurable: true }); x.k = 100; return x }
	function live(o, x) { BODY }`

// chainBreakRun is what live answers once warm, then once its x is the
// prototype it depends on, then after, in the interpreter and with the JIT,
// whose code has depended on the chain.
func chainBreakRun(t *testing.T, body string, warm int, between func(r *Runtime)) (interpreted, compiled [3]string) {
	t.Helper()
	src := strings.Replace(chainBreakSetup, "BODY", body, 1)
	for i, cfg := range []Config{{}, {JIT: true}} {
		r := newTestRuntime(t, cfg.withNative(true))
		if cfg.JIT {
			r.SetJITWarmUp(warm, warm)
			r.SetJITBackground(false)
		}
		eval := func(src string) string {
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			return v.String().Go()
		}
		eval(src + "; ''")
		var out [3]string
		out[0] = eval("var v; for (let i = 0; i < 60; i++) v = live(new B, {}); '' + v")
		if between != nil {
			between(r)
		}
		out[1] = eval("'' + live(new B, B.prototype)")
		out[2] = eval("for (let i = 0; i < 20; i++) v = live(new B, {}); '' + v")
		if i == 0 {
			interpreted = out
			continue
		}
		compiled = out
		if r.jit.depBreaks == 0 {
			t.Error("no code depended on the chain")
		}
	}
	return interpreted, compiled
}

// Code is listed on what it depends on by its template, not by the closure
// whose call had it compiled: here a callback made at each call of the
// function around it, collected before the chain it read by breaks, whose
// code every later callback runs. The break had passed it over, and each of
// them read the old holder for good.
func TestJITDependencyOutlivesClosure(t *testing.T) {
	// Serial: it forces collections.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	want := [3]string{"8", "800", "800"}
	for _, warm := range []int{1, 2, 4, 8, 16} {
		interpreted, compiled := chainBreakRun(t,
			`let s = 0; if (x === B.prototype) brk(x); [0, 1, 2, 3].forEach(i => { for (let j = 0; j < 2; j++) s += o.k }); return s`, warm,
			func(*Runtime) {
				for range 3 {
					runtime.GC()
				}
			})
		if interpreted != want || compiled != want {
			t.Errorf("warm-up %d: compiled %v, interpreted %v, want %v", warm, compiled, interpreted, want)
		}
	}
}

// A property deleted from a prototype code depends on the layout of, by the
// code itself: left to the interpreter, at the code's exit, where the call of
// Go had deleted it and gone back to the code, which read the deleted
// property's holder still.
func TestJITDeleteBreaksAsker(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	r.SetJITWarmUp(8, 8)
	r.SetJITBackground(false)
	v, err := r.Run(compileForTest(t, `
		function A() { this.a = 1 } A.prototype.k = 1; A.prototype.j = 1;
		function B() { this.a = 1 } B.prototype = Object.create(A.prototype); B.prototype.k = 100;
		new A; new A; new B; new B;
		function live(o, x) { let s = 0; for (let i = 0; i < 6; i++) { s += o.k; if (i == 2) delete x.k } return s }
		var out = [];
		for (let i = 0; i < 60; i++) out.push(live(new B, { k: 1, j: 2 }));
		[out[59], live(new B, B.prototype), live(new B, {})].join()`))
	if err != nil {
		t.Fatal(err)
	}
	if got := v.String().Go(); got != "600,303,6" {
		t.Errorf("got %s, want 600,303,6", got)
	}
	if r.jit.depBreaks == 0 {
		t.Error("no code depended on the chain")
	}
}

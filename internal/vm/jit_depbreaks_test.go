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
			return r.strGo(v.String())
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
	if got := r.strGo(v.String()); got != "600,303,6" {
		t.Errorf("got %s, want 600,303,6", got)
	}
	if r.jit.depBreaks == 0 {
		t.Error("no code depended on the chain")
	}
}

// A function's name, which its delete makes first (materializeFunctionProp)
// and which changes the layout code depends on for a static member read
// through the function: left to the interpreter as one the function has.
func TestJITDeleteMadeBreaksAsker(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	r.SetJITWarmUp(8, 8)
	r.SetJITBackground(false)
	v, err := r.Run(compileForTest(t, `
		class A { static k = 1 } class B extends A {}
		function live(c, x) { let s = 0; for (let i = 0; i < 6; i++) { s += c.k; if (i == 2) delete x.name } return s }
		var out = [];
		for (let i = 0; i < 60; i++) out.push(live(B, { name: 1, j: 2 }));
		[out[59], live(B, A), A.name, Object.keys(A)].join()`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "6,6,,k" {
		t.Errorf("got %s, want 6,6,,k", got)
	}
	if r.jit.depBreaks == 0 {
		t.Error("no code depended on the chain")
	}
	if n := r.RegNativeStats().HostOps["delete"]; n != 1 && r.jitStress == (jitStressConfig{}) {
		t.Errorf("%d exits at the deletes, want the one that broke the code", n)
	}
}

// What breaks no code, deleted again and again from the prototypes code
// depends on, by code of its own: a name or an index the prototype has not,
// and a property added just before, whose addition broke what code there was
// (the no-elements protector minds neither). Each succeeds, in strict code
// too, without leaving the code that asks, or having it compiled again.
func TestJITDeleteWatchedRepeated(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, on := range []string{"Array.prototype", "Object.prototype", "A.prototype"} {
		for _, body := range []string{
			`if (delete p.nowhere) s++`,   // a name nothing has
			`if (delete p.elsewhere) s++`, // another object's
			`if (delete p[7]) s++`,
			`p.added = i; if (delete p.added) s++`,
		} {
			for _, strict := range []string{"", `"use strict"; `} {
				t.Run(on+" "+strict+body, func(t *testing.T) {
					t.Parallel()
					r := newTestRuntime(t, Config{JIT: true}.withNative(true))
					r.SetJITWarmUp(8, 8)
					r.SetJITBackground(false)
					run := func(src, want string) {
						t.Helper()
						v, err := r.Run(compileForTest(t, src))
						if err != nil {
							t.Fatal(err)
						}
						if got := r.strGo(v.String()); got != want {
							t.Fatalf("got %s, want %s", got, want)
						}
					}
					run(`
						function A() { this.a = 1 } A.prototype.k = 1; new A; new A;
						var other = { elsewhere: 1 }, holed = [1, , 3];
						function reads(o, a) { let s = 0; for (let i = 0; i < 6; i++) { s += o.k; if (a[1] === undefined) s++ } return s }
						function deletes(p, n) { `+strict+`let s = 0; for (let i = 0; i < n; i++) { `+body+` } return s }
						for (let i = 0; i < 60; i++) reads(new A, holed);
						let n = 0; for (let i = 0; i < 60; i++) n += deletes(`+on+`, 100);
						[n, reads(new A, holed)].join()`, "6000,12")
					if !r.jitBreaksCode(r.proto.array) {
						t.Error("no code depends on Array.prototype")
					}
					before, hosts, breaks := r.JITStats(), r.RegNativeStats().HostOps["delete"], r.jit.depBreaks
					run(`let m = 0; for (let i = 0; i < 100; i++) m += deletes(`+on+`, 100); [m, reads(new A, holed)].join()`, "10000,12")
					// An addition breaks what code there is, once.
					if n := r.jit.depBreaks - breaks; n != 0 && !strings.Contains(body, "added") {
						t.Errorf("%d codes broken by deletes that change nothing", n)
					}
					if r.jitStress != (jitStressConfig{}) {
						// The compiles and exits are the setting's.
						return
					}
					// The scripts' compiles, and those of the code an addition
					// broke, of the readers and the script: 3 at most.
					after := r.JITStats()
					if n := after.Compiled + after.Reoptimized - before.Compiled - before.Reoptimized; n > 5 {
						t.Errorf("%d compiles in 100 calls", n)
					}
					if n := r.jit.depBreaks - breaks; n > 5 {
						t.Errorf("%d codes broken in 100 calls", n)
					}
					if n := r.RegNativeStats().HostOps["delete"] - hosts; n != 0 {
						t.Errorf("%d exits at 10,000 deletes, want none", n)
					}
				})
			}
		}
	}
}

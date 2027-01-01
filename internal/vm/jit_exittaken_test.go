//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitTopCalls has what a test does as Go makes the view of the top level of
// a run of one runtime of its own, by the runtime (jitTopCallTest).
var jitTopCalls sync.Map

// A call of Go from no inlined frame writes no state (mir's frameCallOut
// writes one's), and the run's context has that of the last call any of its
// levels made: nothing reads it, so that its view has an address of no state
// here. The call into the handlers that ended (jitInEnd) is described by
// GoState.
func init() {
	jitTopCallTest = func(r *Runtime, run *abi.Context, st uintptr) uintptr {
		if f, ok := jitTopCalls.Load(r); ok {
			f.(func(*abi.Context))(run)
		}
		if call := jitGoCallStateOf(run); run.ExitKind == abi.ExitReturn && (call == nil || call.Inline == 0) {
			return 1
		}
		return st
	}
}

// exitTakenJoin's M calls itself, then g1 at two places: seldom at the
// first, where g1's call of g2 is a native call, and always at the second,
// where g2 is inlined and its call in tail position is made deep in the
// stack with g2's frame left out. The innermost M's h writes the cell M
// read p from, and its code leaves past that call (abi.ExitJoinLeft); its
// caller goes on natively, and calls g1 at the first place, whose call of
// g2, which has no code, Go makes from the inlined frame. The object it is
// given reads v by a getter that calls other.
const exitTakenJoin = `
	"use strict"
	class Box { constructor(v) { this.v = v } }
	class Read { get v() { other(); return { x: 5 } } }
	var calls = 0, trace = "", how = 0
	function other() { calls++; if (how) trace += new Error().stack + "|"; if (how == 2) throw new Error("thrown"); return 5 }
	function h(b, w) { if (w === 1) b.v = { x: 70 }; let s = b.v.x; for (let i = 0; i < 2; i++) s += i; return s + 1 }
	function g2(b, w) { return h(b, w) }
	function g1(b, w, c) {
		if (c) return 2
		const r = g2(b, w); return r + 1 }
	function M(n, b, w, c, z) {
		let s = 0
		if (n > 0) {
			s = M(n - 1, b, w, c, z)
			s += g1(z, 0, false) }
		const p = b.v
		const r = g1(b, n == 0 ? w : 0, c)
		return s + r * 10 + p.x }
	function down(n, m, b, w, c, z) { if (n === 0) { const s = M(m, b, w, c, z); return s } const r = down(n - 1, m, b, w, c, z); return r }
	function run(n, m, w) {
		let s = 0
		for (let i = 0; i < 6; i++) {
			const b = new Box({ x: i }), c = w ? false : (i & 1) === 1, z = w ? new Read : b
			try { s += down(n, m, b, w, c, z) } catch (e) { s += 1000 } }
		return s }
	function warm(n, m) { let s = 0; for (let i = 0; i < n; i++) { const b = new Box({ x: i }); s += M(i % 11 == 10 ? m : 0, b, 0, (i & 1) === 1, b) } return s }
	function warmH() { let s = 0; for (let i = 0; i < 20000; i++) s += h(new Box({ x: i }), i & 1); return s }
	function deep(n) { let s = 0; for (let i = 0; i < n; i++) s += run(40, 0, 0); return s }
	function go(n, m, x) { how = x; calls = 0; trace = ""; const s = run(n, m, 1); how = 0; return s + " calls " + calls + " " + trace }
`

// exitTakenLazy's low breaks the code it runs in, which it returns into
// (abi.ExitLazy); mid, which called it, goes on natively and makes, in the
// inlined op, an operator of operands whose conversions the native routine
// leaves to Go.
const exitTakenLazy = `
	const L = { valueOf() { return 7 } }, R = new Proxy({}, { get(t, k) { return k === "valueOf" ? () => 3 : undefined } })
	function A() { this.a = 1 } A.prototype.k = 1; A.prototype.j = 1
	function B() { this.a = 1 } B.prototype = Object.create(A.prototype); B.prototype.z = 3
	new A; new A; new B; new B
	var mk = () => new B, plain = {}, target = B.prototype
	function defines(x) { Object.defineProperty(x, "own", { value: 1, configurable: true }); x.k = 100; return { r: 7 } }
	function op(a, b) { return OP }
	function low(o, x) { let s = 0; for (let i = 0; i < 3; i++) { s += o.k; if (i == 1) s += defines(x).r } return s }
	function mid(o, x) { let n = 0; for (let i = 0; i < 4; i++) { n += i; if (i == 1) n += low(o, x); n += String(op(L, R)).length } return n }
	function live(o, x) { let s = 0; for (let i = 0; i < 6; i++) { s += i; if (i == 2) s += mid(o, x) } return s }
	function warm() { let s = 0; for (let r = 0; r < 80; r++) s += live(mk(), plain); return s }
	function go() { return [live(mk(), target), live(mk(), plain), live(mk(), target)].join() }
`

// An exit's kind says where a level left until Go has taken the exit
// (jitLazyLeft), and no longer: a call of Go the levels below make as they
// go on natively is made from its own inlined frames, once, with their
// lines in a stack trace -- not from those of the call the exit left at,
// nor refused where that call is another code's. Every answer is the
// interpreter's.
func TestJITExitTakenThenCall(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// What this tests is reached with the native handlers alone.
	nativeForTest(t, true)
	// answer is what the last of srcs gives on a runtime of its own, and
	// how many calls of Go from an inlined frame had a view of their level
	// made once a level had left at a native call.
	answer := func(t *testing.T, native bool, inlined, deep string, srcs []string) (string, int) {
		t.Helper()
		after := 0
		if native {
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.noInline = func(fn *bytecode.Function) bool { return !strings.Contains(inlined, fn.Name+" ") }
			})
		}
		r := jitRuntimeForTest(t, Config{JIT: native})
		if native {
			jitTopCalls.Store(r, func(run *abi.Context) {
				if run.ExitKind == abi.ExitReturn && jitGoInline(run) && r.jit.lazyExits != 0 {
					after++
				}
			})
			defer jitTopCalls.Delete(r)
			jitDefaultsForTest(r)
			r.jitBackground = jitOnSpot
		}
		var v Value
		for i, src := range srcs {
			var err error
			if v, err = r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			if i == 0 && native && deep != "" {
				tailDeepMarkForTest(t, r, deep)
			}
		}
		if native && r.jit.lazyExits == 0 {
			countErrorf(t, "no level left at a native call")
		}
		return r.strGo(v.String()), after
	}
	check := func(t *testing.T, inlined, deep string, srcs ...string) {
		t.Helper()
		want, _ := answer(t, false, inlined, deep, srcs)
		got, after := answer(t, true, inlined, deep, srcs)
		if got != want {
			t.Errorf("native code:\n%.900s\nthe interpreter:\n%.900s", got, want)
		}
		if after == 0 {
			t.Errorf("no call of Go from an inlined frame after an exit at a native call")
		}
	}
	for _, m := range []int{1, 2} {
		for _, how := range []int{1, 2} {
			t.Run(fmt.Sprintf("the same code/%s/%d", []string{1: "traces", 2: "throws"}[how], m), func(t *testing.T) {
				t.Parallel()
				check(t, "h g1 g2 ", "g2", exitTakenJoin, `warm(300, 1); warm(3000, 0)`, `warmH()`,
					`run(4, 0, 0); deep(40)`, fmt.Sprintf(`go(35, %d, %d)`, m, how))
			})
		}
	}
	for _, op := range []string{"a * b", "a < b ? 1 : 2", "a + b"} {
		t.Run("another code/"+op, func(t *testing.T) {
			t.Parallel()
			check(t, "op ", "", strings.Replace(exitTakenLazy, "OP", op, 1), `for (let i = 0; i < 20; i++) warm()`, `go()`)
		})
	}
}

// The same of a plain script as an embedder runs it, the JIT's settings its
// own, compiles made on the spot and in the background: a getter below a
// call of Go from an inlined frame, which throws, is called once a round.
// Between the script's parts the test waits for the compiles under way, as
// a program's rests give them time.
func TestJITExitTakenByDefault(t *testing.T) {
	t.Parallel()
	// What this tests is reached with the native handlers alone.
	nativeForTest(t, true)
	for _, background := range []bool{false, true} {
		for _, n := range []int{220, 240, 260, 280, 300, 320, 350, 400, 500} {
			t.Run(fmt.Sprintf("background %v/%d", background, n), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{JIT: true})
				jitDefaultsForTest(r)
				r.SetJITBackground(background)
				parts := []string{exitTakenJoin, `deep(3)`, fmt.Sprintf(`warm(%d, 1)`, n)}
				for range 12 {
					parts = append(parts, `warm(20, 0)`)
				}
				parts = append(parts, `warm(1000, 0)`, `warmH()`, `deep(10)`, `deep(10)`, `deep(10)`, `deep(10)`, `go(35, 1, 2)`)
				var v Value
				for _, src := range parts {
					var err error
					if v, err = r.Run(compileForTest(t, src)); err != nil {
						t.Fatal(err)
					}
					if r.jit != nil {
						for _, j := range r.jit.regJobs {
							<-j.done
						}
						r.jitDrain()
					}
				}
				if got := r.strGo(v.String()); !strings.HasPrefix(got, "6000 calls 6 ") {
					t.Errorf("%.14s, want 6000 calls 6", got)
				}
			})
		}
	}
}

// A run that ends while a callee of a level runs that then leaves at the
// call -- by a host's interrupt or its throw, or halted, as closing the
// runtime from inside its script halts it -- leaves no exit's kind in the
// context it ran in: the next run there, whose inlined callee calls Go,
// answers as the interpreter does. Go takes every exit native code made
// (the errors a stretch ends with are those of code not entered), which
// jitNextNoView checks as the next run begins.
func TestJITExitTakenRunEnds(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// What this tests is reached with the native handlers alone.
	nativeForTest(t, true)
	stop := errors.New("ended")
	type program struct {
		name, inlined, deep, src string
		warm                     []string
		end, next                string
	}
	for _, p := range []program{
		{"code made invalid", "op ", "", strings.Replace(strings.Replace(exitTakenLazy, "OP", "a * b", 1), "return { r: 7 }", "end(); return { r: 7 }", 1),
			[]string{`for (let i = 0; i < 20; i++) warm()`}, `live(mk(), target)`, `[live(mk(), plain), live(mk(), target)].join()`},
		{"a cell the callee wrote", "h g1 g2 ", "g2", strings.NewReplacer("if (w === 1) b.v = { x: 70 }", "if (w) b.v = w", "i & 1)", "i & 1 ? { x: 70 } : 0)", "run(n, m, 1)", "run(n, m, { x: 70 })").Replace(exitTakenJoin),
			[]string{`warm(300, 1); warm(3000, 0)`, `warmH()`, `run(4, 0, 0); deep(40)`}, `down(35, 1, new Box({ x: 1 }), { get x() { end(); return 70 } }, false, new Read)`, `go(35, 1, 1)`},
	} {
		for _, how := range []string{"interrupt", "halt", "throw", "throw caught"} {
			t.Run(p.name+"/"+how, func(t *testing.T) {
				t.Parallel()
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.noInline = func(fn *bytecode.Function) bool { return !strings.Contains(p.inlined, fn.Name+" ") }
				})
				answer := func(native bool) string {
					r := jitRuntimeForTest(t, Config{JIT: native})
					if native {
						jitDefaultsForTest(r)
						r.jitBackground = jitOnSpot
					}
					armed := false
					end := r.NewFunction("end", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
						if !armed {
							return Undefined, nil
						}
						switch how {
						case "interrupt":
							return Undefined, r.Stop(stop)
						case "halt":
							r.Halt(stop)
							return Undefined, nil
						}
						return Undefined, r.throwTypeError("ended")
					})
					if err := r.SetProp(Obj(r.Global()), r.Intern("end"), end); err != nil {
						t.Fatal(err)
					}
					if _, err := r.Run(compileForTest(t, p.src)); err != nil {
						t.Fatal(err)
					}
					if native && p.deep != "" {
						tailDeepMarkForTest(t, r, p.deep)
					}
					for _, src := range p.warm {
						if _, err := r.Run(compileForTest(t, src)); err != nil {
							t.Fatal(err)
						}
					}
					src := p.end
					if how == "throw caught" {
						src = "try { " + src + " } catch (e) { e.message }"
					}
					var out []string
					next := func() {
						v, err := r.Run(compileForTest(t, p.next))
						if err != nil {
							t.Fatal(err)
						}
						out = append(out, r.strGo(v.String()))
					}
					if p.deep != "" {
						// The level leaves in a run before: in one that ends,
						// its callee's frame is Go's, and its caller's then.
						next()
					}
					for range 3 {
						armed = true
						v, err := r.Run(compileForTest(t, src))
						armed = false
						r.ClearStop()
						if err != nil {
							out = append(out, err.Error())
						} else if out = append(out, r.strGo(v.String())); how != "throw caught" {
							t.Errorf("the run was not ended")
						}
						next()
					}
					if native && r.jit.lazyExits == 0 {
						countErrorf(t, "no level left at a native call")
					}
					return strings.Join(out, "\n")
				}
				if got, want := answer(true), answer(false); got != want {
					t.Errorf("native code:\n%.900s\nthe interpreter:\n%.900s", got, want)
				}
			})
		}
	}
}

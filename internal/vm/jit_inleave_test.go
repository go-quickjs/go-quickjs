//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// A call of Go whose callee the handlers run (jitIn), and which breaks what
// the calling code depends on, leaves the code as it returns, with the
// callee's answer, as every other way of calling does: the level waiting for
// it had gone on in the code, since jitBack, the callee's native return,
// asks nothing of it. Each way of making such a call -- of a function, of a
// method, from a callee the code inlined, of an operand's valueOf by a
// comparison, from a native callee's level, one below another, one that
// throws -- breaks a prototype chain's cell, or the no-elements protector,
// in the middle of a loop that reads by it, and answers with an object. Each
// answer is the interpreter's. The conversions the comparison's and the
// operators' own routine calls (jitCompare) are
// TestJITConversionsBreakCode's.
func TestJITInLeavesBrokenCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const chain = `
		function A() { this.a = 1 } A.prototype.k = 1; A.prototype.j = 1;
		function B() { this.a = 1 } B.prototype = Object.create(A.prototype); B.prototype.z = 3;
		new A; new A; new B; new B;
		var mk = () => new B, plain = {}, target = B.prototype;
		function change(x) { calls++; x.k = 100; return { r: 7 } }`
	const elems = `
		var mk = () => [1, 2, 3], plain = {}, target = Array.prototype;
		function change(x) { calls++; x[5] = 100; return { r: 7 } }`
	for _, dep := range []struct{ name, setup, read string }{
		{"chain", chain, "s += o.k"},
		{"no elements", elems, "s += 5 in o ? 100 : 1"},
	} {
		for _, way := range []struct{ name, src string }{
			{"a function", `function live(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = change(x) } return s * 10 + q.r }`},
			{"a method", `const h = { change }; function live(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = h.change(x) } return s * 10 + q.r }`},
			{"from an inlined callee", `function mid(x) { const q = change(x); return { r: q.r + 1 } }
				function live(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = mid(x) } return s * 10 + q.r }`},
			{"the left operand's valueOf", `class V { constructor(x) { this.x = x } valueOf() { change(this.x); return 1 } }
				function live(o, x) { const v = new V(x); let s = 0, n = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) { if (v < 2) n++ } } return s * 10 + n }`},
			{"both operands' valueOf", `class V { constructor(x, n) { this.x = x; this.n = n } valueOf() { change(this.x); return this.n } }
				function live(o, x) { const v = new V(x, 1), w = new V(plain, 2); let s = 0, n = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) { if (v < w) n++ } } return s * 10 + n }`},
			{"a valueOf that answers a string", `class V { constructor(x) { this.x = x } valueOf() { change(this.x); return "1" } }
				function live(o, x) { const v = new V(x); let s = 0, n = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) { if (v < 2) n++ } } return s * 10 + n }`},
			{"from a native callee's level", `function deep(o, x, n) { if (n > 0) return deep(o, x, n - 1) + 1; let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = change(x) } return s * 10 + q.r }
				function live(o, x) { let s = 0; for (let i = 0; i < 2; i++) { READ; s += deep(o, i ? plain : x, 3); READ } return s }`},
			{"below another such call", `function outer(o, x, f) { let s = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) s += f(o, x) } return s }
				function between(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = change(x) } return s * 10 + q.r }
				function live(o, x) { return outer(o, x, (o, x) => { with ({}) { return between(o, x) } }) }`},
			{"a function that calls a built-in", `
				function live(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = defines(x) } return s * 10 + q.r }`},
			{"a construction", `function K(x) { this.r = change(x).r }
				function live(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = new K(x) } return s * 10 + q.r }`},
			{"a construction that answers another object", `function K(x) { this.r = 1; return defines(x) }
				function live(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = new K(x) } return s * 10 + q.r }`},
			{"a derived construction", `class P { constructor(x) { defines(x) } } class K extends P { constructor(x) { super(x); this.r = 7 } }
				function live(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = new K(x) } return s * 10 + q.r }`},
			{"a construction that answers a number", `function K(x) { this.r = 3; defines(x); return 9 }
				function live(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = new K(x) } return s * 10 + q.r }`},
			{"a getter", `class G { constructor(x) { this.x = x } get g() { return defines(this.x) } }
				function live(o, x) { const v = new G(x); let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = v.g } return s * 10 + q.r }`},
			{"a setter", `class G { set g(x) { this.y = defines(x) } }
				function live(o, x) { const v = new G; let s = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) v.g = x } return s * 10 + v.y.r }`},
			{"a toString", `class V { constructor(x) { this.x = x } toString() { defines(this.x); return "ab" } }
				function live(o, x) { const v = new V(x); let s = 0, t = ""; for (let i = 0; i < 6; i++) { READ; if (i == 2) t = "" + v } return s * 10 + t.length }`},
			{"an addition's valueOf", `class V { constructor(x) { this.x = x } valueOf() { defines(this.x); return 5 } }
				function live(o, x) { const v = new V(x); let s = 0, t = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) t = v + 1 } return s * 10 + t }`},
			{"a loop's built-in's callback", `const two = [0, 1];
				function live(o, x) { let s = 0, q = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) two.forEach(j => { READ; if (j == 0) q = defines(x).r }) } return s * 10 + q }`},
			{"a built-in's callback", `const two = [0, 1];
				function live(o, x) { let s = 0, q = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = two.map(j => j ? 1 : defines(x).r)[0] } return s * 10 + q }`},
			{"an iterator's step", `class It { constructor(x) { this.x = x; this.n = 0 } [Symbol.iterator]() { return this } next() { if (this.n++ == 1) defines(this.x); return { done: this.n > 3, value: this.n } } }
				function live(o, x) { let s = 0; for (const v of new It(x)) { READ; s += v } READ; return s }`},
			{"an iterator's step, its next the breaker", `class It { constructor(x) { this.x = x; this.n = 0 } [Symbol.iterator]() { return this } next() { if (this.n++ == 1) change(this.x); return { done: this.n > 3, value: this.n } } }
				function live(o, x) { let s = 0; for (const v of new It(x)) { READ; s += v } READ; return s }`},
			{"an iterator's last step", `class It { constructor(x) { this.x = x; this.n = 0 } [Symbol.iterator]() { return this } next() { if (this.n++ == 3) defines(this.x); return { done: this.n > 3, value: this.n } } }
				function live(o, x) { let s = 0; for (const v of new It(x)) { READ; s += v } READ; return s }`},
			{"a generator's last step", `function* gen(x) { yield 1; yield 2; defines(x) }
				function live(o, x) { let s = 0; for (const v of gen(x)) { READ; s += v } READ; return s }`},
			{"a generator's next called", `function* gen(x) { yield 1; defines(x); yield 2; return 3 }
				function live(o, x) { let s = 0; const g = gen(x); for (let i = 0; i < 4; i++) { READ; const v = g.next(); s += v.done ? 1 : v.value } READ; return s }`},
			{"a generator's next called by an inlined callee", `function* gen(x) { yield 1; defines(x); yield 2; return 3 } function step(g) { const v = g.next(); return v.done ? 1 : v.value }
				function live(o, x) { let s = 0; const g = gen(x); for (let i = 0; i < 4; i++) { READ; s += step(g) } READ; return s }`},
			{"a loop's step in an inlined callee", `function* gen(x) { yield 1; defines(x); yield 2; yield 3 } function sum(o, g) { let s = 0; for (const v of g) { READ; s += v } return s }
				function live(o, x) { let s = 0; READ; s += sum(o, gen(x)); READ; return s }`},
			{"an iterator's step in an inlined callee", `class It { constructor(x) { this.x = x; this.n = 0 } [Symbol.iterator]() { return this } next() { if (this.n++ == 1) defines(this.x); return { done: this.n > 3, value: this.n } } }
				function sum(o, g) { let s = 0; for (const v of g) { READ; s += v } return s }
				function live(o, x) { let s = 0; READ; s += sum(o, new It(x)); READ; return s }`},
			{"a generator's next that throws", `function* gen(x) { yield 1; defines(x); throw new Error("end") }
				function live(o, x) { let s = 0; const g = gen(x); for (let i = 0; i < 3; i++) { READ; try { const v = g.next(); s += v.done ? 1 : v.value } catch (e) { s += e.message.length } } READ; return s }`},
			{"a generator's step", `function* gen(x) { yield 1; defines(x); yield 2; yield 3 }
				function live(o, x) { let s = 0; for (const v of gen(x)) { READ; s += v } READ; return s }`},
			{"in a generator", `function* gen(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = defines(x); if (i == 4) yield s } return s * 10 + q.r }
				function live(o, x) { const g = gen(o, x); return g.next().value * 1000 + g.next().value }`},
			{"in a frame given away by a call in tail position", `function tail(o, x, s, i) { "use strict"; READ; if (i == 2) s += defines(x).r; if (i == 6) return s; return tail(o, x, s, i + 1) }
				function live(o, x) { "use strict"; return tail(o, x, 0, 0) }`},
			{"two levels up", `function low(x) { return defines(x) } function mid(x, n) { return n ? { r: mid(x, n - 1).r + 1 } : low(x) }
				function live(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = mid(x, 3) } return s * 10 + q.r }`},
			{"with levels between that go on", `function low(o, x) { let s = 0; for (let i = 0; i < 3; i++) { READ; if (i == 1) s += defines(x).r } return s }
				function mid(o, x) { let n = 0; for (let i = 0; i < 4; i++) { n += i; if (i == 1) n += low(o, x) } return n }
				function live(o, x) { let s = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) s += mid(o, x) } return s }`},
			{"one that throws past two levels", `function low(x) { defines(x); throw new RangeError("low") } function mid(x) { low(x); return 1 }
				function live(o, x) { let s = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) { try { mid(x) } catch (e) { s += e.message.length } } } return s }`},
			{"one that breaks it twice", `function twice(x) { defines(x); const r = defines(x).r; live2(mk(), {}); return { r } }
				function live2(o, x) { let s = 0; for (let i = 0; i < 6; i++) { READ } return s }
				function live(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = twice(x) } return s * 10 + q.r }`},
			{"an async function's await", `async function live(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = await defines(x) } return s * 10 + q.r }`},
			{"an async callee", `async function mid(x) { const q = defines(x); await 0; return q }
				async function live(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = mid(x) } return s * 10 + (await q).r }`},
			{"across an await", `async function mid(x) { await 0; return defines(x) }
				async function live(o, x) { let s = 0, q; for (let i = 0; i < 6; i++) { READ; if (i == 2) q = await mid(x) } return s * 10 + q.r }`},
			{"an async generator", `async function* gen(x) { yield 1; defines(x); yield 2; await 0; yield 3 }
				async function live(o, x) { let s = 0; const g = gen(x); for (let i = 0; i < 6; i++) { READ; if (i < 4) s += (await g.next()).done ? 1 : 2 } return s }`},
			{"one that throws", `function throws(x) { change(x); throw new Error("no") }
				function live(o, x) { let s = 0; for (let i = 0; i < 6; i++) { READ; if (i == 2) { try { throws(x) } catch (e) { s += e.message.length } } } return s }`},
		} {
			for _, marking := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/marking=%v", dep.name, way.name, marking), func(t *testing.T) {
					if marking {
						jitMarkingForTest(t)
					} else {
						t.Parallel()
					}
					src := "var calls = 0;" + dep.setup + `
						function defines(x) { Object.defineProperty(x, "own", { value: 1, configurable: true }); return change(x) }
						` + strings.ReplaceAll(way.src, "READ", dep.read) + `
						var out = [];
						for (let r = 0; r < 60; r++) out.push(live(mk(), plain));
						out.push("break", live(mk(), target), live(mk(), plain), live(mk(), target));
						for (let r = 0; r < 20; r++) out.push(live(mk(), plain));
						out.push(calls); var answer; Promise.all(out).then(v => { answer = v.join() })`
					want := ""
					jitTestSwitch(t, func(jc *jitTestConfig) { jc.checkBroken = true })
					// The interpreter, both tiers, and the optimizing tier alone.
					for i, cfg := range []Config{{}, {JIT: true}, {JIT: true, JITNoBaseline: true}} {
						r := newTestRuntime(t, cfg.withNative(true))
						if cfg.JIT {
							r.SetJITWarmUp(8, 8)
							r.SetJITBackground(false)
						}
						got := inLeaveAnswer(t, r, src)
						if i == 0 {
							want = got
							continue
						}
						if got != want {
							t.Errorf("compiled, baseline tier %v:\n%s\nthe interpreter:\n%s", i == 1, got, want)
						}
						s := r.jit
						if s.depBreaks == 0 {
							countErrorf(t, "no code depended on what was broken")
						}
						if len(s.inLeft) != 0 {
							t.Errorf("%d calls left to their refusal never answered", len(s.inLeft))
						}
						t.Logf("%d breaks, %d sent to a lazy exit, %d there, %d callees Go ended, %d comparisons' calls", s.depBreaks, s.lazyPatched, s.lazyExits, s.jitInEnds, s.jitCmpCalls)
					}
				})
			}
		}
	}
}

// inLeaveAnswer is what src leaves in answer once r's jobs have run.
func inLeaveAnswer(t *testing.T, r *Runtime, src string) string {
	t.Helper()
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	if err := r.DrainJobs(); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, "'' + answer"))
	if err != nil {
		t.Fatal(err)
	}
	return r.strGo(v.String())
}

// A global binding's read depends on nothing: each compares the bindings'
// count, or the binding itself. So a binding changed from under a loop, by
// each way of coming back, is seen by the next turn: written, defined as an
// accessor, deleted and made again, shadowed by a lexical declaration.
func TestJITInGlobalsChanged(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, how := range []struct{ name, change string }{
		{"written", "g = 100"},
		{"an accessor", "Object.defineProperty(globalThis, 'g', { get() { return 100 }, configurable: true })"},
		{"deleted and made again", "delete globalThis.g; globalThis.other = 1; globalThis.g = 100"},
		{"shadowed", "script('let g = 100')"},
	} {
		for _, way := range []struct{ name, turn string }{
			{"a function", "change(x)"},
			{"a construction", "new Change(x)"},
			{"a comparison", "n = v < 2 ? 1 : 2"},
			{"a callback", "[0].forEach(() => change(x))"},
			{"a generator", "for (const _ of gen(x)) n++"},
			{"an await", "await change(x)"},
		} {
			t.Run(how.name+"/"+way.name, func(t *testing.T) {
				t.Parallel()
				async := ""
				if strings.HasPrefix(way.turn, "await") {
					async = "async "
				}
				src := `globalThis.g = 1; let n = 0;
					function change(x) { if (x) { ` + how.change + ` } else Object.defineProperty({}, 'g', { value: 1 }) }
					function Change(x) { change(x); this.a = 1 }
					function* gen(x) { yield 1; change(x); yield 2 }
					class V { constructor(x) { this.x = x } valueOf() { change(this.x); return 1 } }
					` + async + `function live(x) { const v = new V(x); let s = 0; for (let i = 0; i < 6; i++) { s += g; if (i == 2) { ` + way.turn + ` } } return s }
					var out = []; for (let r = 0; r < 60; r++) out.push(live(false));
					out.push("change", live(true), live(false)); var answer; Promise.all(out).then(v => { answer = v.slice(-4).join() })`
				want := "6,change,303,600"
				if async != "" {
					// The calls under way at their awaits, the one that
					// changes it the last but one, go on after it: only the
					// last begins with the binding as it was.
					want = ""
				}
				for i, cfg := range []Config{{}, {JIT: true}, {JIT: true, JITNoBaseline: true}} {
					r := newTestRuntime(t, cfg.withNative(true))
					if cfg.JIT {
						r.SetJITWarmUp(8, 8)
						r.SetJITBackground(false)
					}
					// Another script's top level, whose lexical declarations
					// are the realm's.
					r.objSetOwnRaw(r.global, r.atoms.intern("script"), r.NewFunction("script", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
						return r.Run(compileForTest(t, r.strGo(args[0].String())))
					}), propDefault)
					got := inLeaveAnswer(t, r, src)
					if want == "" {
						want = got
					}
					if got != want {
						t.Errorf("JIT %v, baseline tier %v: %s, want %s", cfg.JIT, i == 1, got, want)
					}
				}
			})
		}
	}
}

// Code let go of for another reason while a level of it waits for a callee
// the handlers run -- the budget cut to nothing, a guard of another
// activation's failed, both and what it depends on broken -- is gone on in,
// or left, with the callee's one answer.
func TestJITInLeavesRetiredCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, how := range []string{"none", "budget", "guard", "break", "budget and break", "guard and break", "break and budget"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			src := fmt.Sprintf(`
				var calls = 0, how = %q, on = false;
				function A() { this.a = 1 } A.prototype.k = 1; A.prototype.j = 1;
				function B() { this.a = 1 } B.prototype = Object.create(A.prototype); B.prototype.z = 3;
				new A; new A; new B; new B;
				var steps = { budget() { shed() }, guard() { on = false; live({ k: "s" }, 0) }, break() { B.prototype.k = 100 } };
				function change(x) { calls++; if (on) { on = false; for (const s of how.split(" and ")) if (steps[s]) steps[s]() } return { r: 7 } }
				function live(o, x) { let s = 0, q = { r: 0 }; for (let i = 0; i < 6; i++) { s += o.k; if (i == 2 && x) q = change(x) } return s + ":" + q.r }
				var out = [];
				for (let r = 0; r < 60; r++) out.push(live(new B, 1));
				on = true; out.push("on", live(new B, 1));
				for (let r = 0; r < 30; r++) out.push(live(new B, 1));
				out.push(calls); out.join()`, how)
			var want string
			for i, cfg := range []Config{{}, {JIT: true}} {
				r := newTestRuntime(t, cfg.withNative(true))
				if cfg.JIT {
					r.SetJITWarmUp(8, 8)
					r.SetJITBackground(false)
				}
				shed := 0
				r.objSetOwnRaw(r.global, r.atoms.intern("shed"), r.NewFunction("shed", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
					if s := r.jit; s != nil {
						was := r.jitMemoryLimit
						r.jitMemoryLimit = 1
						s.keepWithin()
						r.jitMemoryLimit = was
						shed++
					}
					return Undefined, nil
				}), propDefault)
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); i == 0 {
					want = got
				} else if got != want {
					t.Errorf("compiled:\n%s\nthe interpreter:\n%s", got, want)
				}
				if cfg.JIT && strings.Contains(how, "budget") && shed == 0 {
					t.Error("the budget was not cut")
				}
				if r.jit != nil && len(r.jit.inLeft) != 0 {
					t.Errorf("%d calls left to their refusal never answered", len(r.jit.inLeft))
				}
			}
		})
	}
}

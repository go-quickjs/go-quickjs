//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// frameCallSetup has mid, a callee its callers inline, call big, which
// they do not -- a loop of more than a few instructions -- from the inlined
// frame (ssa's frameCall). mode steers what big does at n == 5: throw (1),
// answer a string mid's addition never met (2), take a stack trace (4);
// cfg and hook what it reads and calls, which a round changes under its
// code. guarded catches by its caller, inner in the root's own handler.
// P's m and mk's construction are a method's and a construction's frames;
// T1 and T2's run the targets of a call of several functions.
const frameCallSetup = `
	let mode = 0, seen = '', cfg = { k: 3 }, hook = function (x) { return x }
	function big(n) {
		let s = 0
		for (let i = 0; i < n; i++) { s = (s + i * cfg.k) | 0; if (s > 1000000) s -= 7 }
		if (n === 5) {
			if (mode === 1) throw new TypeError('big ' + n)
			if (mode === 2) return 'str' + s
			if (mode === 4) seen = new Error('at').stack
		}
		return hook(s)
	}
	function mid(x) { return big(x) + 1 }
	function outer(n) { let t = 0; for (let i = 0; i < 8; i++) t = t + mid(n + i); return t }
	function guarded(n) { try { return outer(n) } catch (e) { return e.constructor.name + ': ' + e.message } }
	function inner(n) {
		let t = 0
		for (let i = 0; i < 8; i++) { try { t = t + mid(n + i) } catch (e) { t = t + 1000 } }
		return t
	}
	class P { constructor(w) { this.w = w } m(n) { return big(n) + this.w } }
	function viaP(p, n) { let t = 0; for (let i = 0; i < 8; i++) t = t + p.m(n + i); return t }
	function Big(n) { let s = 0; for (let i = 0; i < n; i++) { s = (s + i) | 0; if (s > 99999) s = 0 } this.v = s }
	function mk(x) { return new Big(x).v + 1 }
	function viaNew(n) { let t = 0; for (let i = 0; i < 8; i++) t = t + mk(n + i); return t }
	function T1() {}
	T1.prototype.run = function (x) { return big(x) + 1 }
	function T2() {}
	T2.prototype.run = function (x) { return big(x + 1) + 2 }
	const ts = [new T1(), new T2(), new T1(), new T2()]
	function sched(n) { let s = 0; for (let k = 0; k < 4; k++) for (let i = 0; i < ts.length; i++) s += ts[i].run(n + k); return s }
`

// A callee inlined makes a call of a function its caller does not inline
// natively, from the inlined frame (ssa's frameCall): the callee runs in
// the context as far past its caller's as the frame is inlined deep, those
// between the inlined frames' levels (abi.LiveSkip), which the call's state
// describes for Go to make the frames of (abi.CallState's Inlines). Every
// answer is the interpreter's: a throw in the callee caught past the root,
// in the root's handler and by no one; a result the inlined frame's code
// after the call never met; a stack trace from the callee, naming every
// level; the callee's guard failing, a call it makes of a function it never
// called; a method's frame and a construction's; the targets of a call of
// several functions -- marking or not.
func TestJITInlinedFrameCallsFunction(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	warm := []string{}
	for range 30 {
		warm = append(warm, `outer(0)`, `inner(0)`, `viaP(new P(2), 0)`, `viaNew(0)`, `sched(0)`)
	}
	odd := []string{
		`(mode = 1, guarded(0))`, `(mode = 1, inner(0))`, `(mode = 1, outer(0))`, `(mode = 1, viaP(new P(1), 0))`,
		`(mode = 1, sched(0))`, `(mode = 0, outer(0))`,
		`(mode = 2, outer(0))`, `(mode = 2, viaP(new P(1), 0))`, `(mode = 0, outer(1))`,
		`(mode = 4, outer(0), seen)`, `(mode = 4, viaP(new P(1), 0), seen)`, `(mode = 4, sched(0), seen)`,
		`(mode = 4, viaNew(0), mode = 0, outer(0))`,
		`(mode = 0, cfg = { j: 1, k: 5 }, outer(0))`, `outer(2)`, `viaP(new P(3), 1)`,
		`(hook = function (x) { return x * 2 }, outer(0))`, `sched(1)`, `viaNew(3)`, `inner(1)`,
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			built := jitBuiltIfRegForTest(t)
			r := jitAgreesForTest(t, frameCallSetup, warm...)
			for _, name := range []string{"outer", "inner", "viaP", "viaNew", "sched"} {
				re := jitRegEntryNamedForTest(r, name)
				if re == nil {
					t.Fatalf("%s is not compiled", name)
				}
				facts, ok := built.of(re.fnForTest())
				if !ok {
					t.Fatalf("%s's build is not recorded", name)
				}
				if facts.inlined == 0 {
					t.Errorf("%s's code inlines no callee; want the one that calls big", name)
				}
			}
			e := jitNativeForTest(t, r, "outer")
			func() {
				defer holdCollectorNow(t)()
				before := e.ssaStats
				if v, err := r.Run(compileForTest(t, `''+outer(0)`)); err != nil || v.String().Go() != "176" {
					t.Fatalf("outer(0) = %s, %v; want 176", v.String().Go(), err)
				}
				if st := e.ssaStats; st.goCalls != before.goCalls || st.hosts != before.hosts || st.guards != before.guards {
					t.Errorf("outer(0): %+v, before %+v; want no call of Go, no exit", st, before)
				}
			}()
			jitAgreesForTest(t, frameCallSetup, append(warm, odd...)...)
			for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
				jitAgreesForTestWith(t, c, frameCallSetup, append(warm[:10:10], odd...)...)
			}
		})
	}
}

// The stack trace a callee called from an inlined frame takes names the
// inlined frames as the interpreter's frames, with their positions.
func TestJITInlinedFrameCallStack(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	warm := []string{}
	for range 30 {
		warm = append(warm, `outer(0)`, `viaP(new P(2), 0)`)
	}
	r := jitAgreesForTest(t, frameCallSetup, append(warm, `(mode = 4, viaP(new P(1), 0), seen)`)...)
	v, err := r.Run(compileForTest(t, `seen`))
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []string{"at big", "at P.m", "at viaP"} {
		if !strings.Contains(v.String().Go(), at) {
			t.Errorf("the stack %q does not name %q", v.String().Go(), at)
		}
	}
}

// recursionSetup is a recursion through a callee its caller inlines: rec
// calls step, inlined, which calls rec natively from the inlined frame.
// probe runs it until the VM's frames run out. rec2, 30 deep, has its own
// code fail a guard, invalid then for the levels below it, whose calls Go
// finishes from their states, the inlined frames' with them.
const recursionSetup = `
	let deepest = 0, cfg2 = { k: 0 }
	function rec(n, lim) { deepest = n; return n >= lim ? 0 : step(n, lim) }
	function step(n, lim) { return rec(n + 1, lim) + 1 }
	function rec2(n, lim) {
		if (n === 30 && lim === 99) cfg2 = { k: 'x' }
		deepest = n + cfg2.k
		return n >= lim ? 0 : step2(n, lim)
	}
	function step2(n, lim) { return rec2(n + 1, lim) + 1 }
	function probe() {
		deepest = 0
		try { rec(0, 1e9) } catch (e) { return e.constructor.name + ' ' + deepest }
		return 'none'
	}
`

// A recursion whose calls are made from inlined frames meets the frame
// limit at the interpreter's depth: each call's callee runs as many
// contexts past its caller's as the frame it is made from is inlined deep,
// as the interpreter's callee runs that many frames deeper.
func TestJITInlinedFrameCallDepth(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{}
	for range 40 {
		rounds = append(rounds, `rec(0, 60)`, `rec2(0, 60)`)
	}
	rounds = append(rounds, `probe()`, `rec(0, 200)`, `probe()`, `rec2(0, 99)`, `rec2(0, 60)`, `deepest`)
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			jitAgreesForTest(t, recursionSetup, rounds...)
			for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
				jitAgreesForTestWith(t, c, recursionSetup, rounds...)
			}
		})
	}
}

// suspendSetup has a generator and an async function, which suspend, call
// outer, whose inlined mid calls big natively, and mid2 call an async
// function from its inlined frame, whose await leaves native code.
const suspendSetup = frameCallSetup + `
	function* gen(n) { for (let i = 0; i < n; i++) yield outer(i) }
	function genSum(n) { let s = 0; for (const v of gen(n)) s += v; return s }
	let done = []
	async function af(n) { let t = 0; for (let i = 0; i < n; i++) { t += outer(i); await null } done.push(t); return t }
	async function late(x) { await null; done.push(x); return x }
	function mid2(x) { return late(big(x)) }
	function viaAsync(n) { let t = 0; for (let i = 0; i < 4; i++) { mid2(n + i); t++ } return t }
`

// Generators' and async functions' frames, which suspend, make calls from
// the callees they inline as any other, and a callee inlined calls an
// async function natively, which suspends: every answer the interpreter's.
func TestJITInlinedFrameCallsSuspend(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{}
	for range 30 {
		rounds = append(rounds, `genSum(6)`, `(af(5), 1)`, `viaAsync(0)`)
	}
	rounds = append(rounds, `done.join()`, `(mode = 1, (() => { try { return genSum(7) } catch (e) { return e.message } })())`,
		`(mode = 0, done = [], af(7), viaAsync(2), 1)`, `done.join()`)
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			jitAgreesForTest(t, suspendSetup, rounds...)
			for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
				jitAgreesForTestWith(t, c, suspendSetup, rounds...)
			}
		})
	}
}

// Recursion is refused for inlining only where it is direct, f() -> f():
// an indirect one, f() -> g() -> f(), inlines the compile's own function
// in its callee, as deep as the build inlines, and calls it natively past
// that; a direct one calls itself natively. Every answer is the
// interpreter's.
func TestJITInlinesIndirectRecursion(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	runtime.GC()
	defer holdCollectorNow(t)()
	inlined := jitInlinedForTest(t)
	both := jitBothForTest(t, `
		function f(n) { return n <= 0 ? 0 : g(n - 1) + 1 }
		function g(n) { return n <= 0 ? 0 : f(n - 1) + 2 }
		function d(n) { return n <= 0 ? 0 : d(n - 1) + 3 }
		function drive(k) { let s = 0; for (let i = 0; i < k; i++) s += f(i % 9) + d(i % 7); return s }`)
	for range 8 {
		both.agree(t, `drive(300)`)
	}
	r := both.jit
	fc, gc, dc := jitClosureForTest(t, r, `f`), jitClosureForTest(t, r, `g`), jitClosureForTest(t, r, `d`)
	if got := inlined["f"]; jitCountForTest(got, gc) == 0 || jitCountForTest(got, fc) == 0 {
		t.Errorf("f inlines %x; want g, and f in g (f %x, g %x)", got, fc, gc)
	}
	if got := inlined["d"]; jitCountForTest(got, dc) != 0 {
		t.Errorf("d inlines itself: %x", got)
	}
	both.agree(t, `drive(2000)`)
	both.agree(t, `f(40) + g(41) + d(50)`)
}

// A callee called natively from an inlined frame polls, its loop's
// budget spent (ssa.GoPoll), where the flush gives contexts back
// (jitShrinkContexts) while the call is under way, then leaves native
// code: the contexts the call skipped, the inlined frames' levels
// (abi.LiveSkip), are those of a call that runs, kept with their marks, so
// that Go finds the callee's level past them and finishes it. A poll does
// not move the first context free (jitState's ctxTop), which counts the
// contexts Go entered, not those native calls took past it: the shrink had
// cleared the marks from there, and Go, finding no level past the skipped
// one, finished the caller as if no call were under way -- Octane's
// Typescript, a callee of its parser's polling so, read properties of
// undefined. Every answer is the interpreter's.
func TestJITInlinedFrameCallKeepsSkipsAtShrink(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
let cfg = { k: 3 }, hook = function (x) { return x }
function big(n, o) { let s = 0; for (let i = 0; i < n; i++) { s = (s + i * cfg.k) | 0; if (s > 1000000) s -= 7 } return hook(s) + o.v }
function mid(n, o) { return big(n, o) + 1 }
function outer(n, o) { let t = 0; for (let i = 0; i < 4; i++) t = t + mid(n + i, o); return t }
function down(k, n, o) { return k == 0 ? outer(n, o) : down(k - 1, n, o) + 1 }
`
	regDeepMarking(t, func(t *testing.T) {
		// Each look of the flush's a tick past the last: every poll flushes,
		// and gives the contexts back.
		tick := uint64(0)
		jitTestSwitch(t, func(jc *jitTestConfig) { jc.flushNow = func() uint64 { tick += 1 << 20; return tick } })
		rts := regNativeRuntimes(t, src)
		r := rts[0]
		r.SetJITWarmUp(1, 1)
		run := func(expr string) string {
			t.Helper()
			var got [2]string
			for i, rt := range rts {
				v, err := rt.Run(compileForTest(t, expr))
				got[i] = regNativeShow(rt, v, err)
			}
			if got[0] != got[1] {
				t.Fatalf("%s: with the JIT %q, without %q", expr, got[0], got[1])
			}
			return got[0]
		}
		// down's recursion called natively, its levels the contexts past
		// the few a shrink keeps, outer's call of big at its bottom.
		for range 40 {
			run(`down(8, 3, {v: 1})`)
		}
		for _, name := range []string{"down", "outer"} {
			if re := jitRegEntryNamedForTest(r, name); re == nil || re.code == nil {
				t.Fatalf("%s is not compiled", name)
			}
		}
		budgets := r.jit.budgets
		run(`down(8, 30000, {v: 1})`)
		// big's read of v fails its check at the new shape, after its loop
		// has polled.
		run(`down(8, 30000, {w: 0, v: 2})`)
		if r.jit.budgets == budgets {
			t.Fatal("big's loop never polled")
		}
	})
}

// A callee called natively from a frame inlined three deep runs script
// that assigns a binding the caller captured, and a global, which the
// inlined frames and the caller read after the call: each read sees the
// assignment, the caller's cells reloaded after the call
// (reloadAfterCall) and an inlined callee's captured bindings read from
// their cells. Every answer is the interpreter's, marking and not, under
// the stress budgets and with compiles in the background.
func TestJITInlinedFrameCallSeesAssignments(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
	function make() {
		let c = 0
		function bump(n) { let s = 0; for (let i = 0; i < n; i++) { s = (s + i) | 0; if (s > 99999) s = 0 } c = c + 1; return s & 1 }
		function l3(n) { const a = c; const r = bump(n); return a * 100 + c + r }
		function l2(n) { return l3(n) + 1 }
		function l1(n) { return l2(n) + 2 }
		function root(n) { let t = 0; for (let i = 0; i < 8; i++) { const b = c; t = (t + l1(n + i) + c - b) | 0 } return t + c }
		return root
	}
	const R = make()
	let g = 0
	function gbump(n) { let s = 0; for (let i = 0; i < n; i++) { s = (s + i) | 0; if (s > 99999) s = 0 } g = g + 1; return s & 1 }
	function m3(n) { const a = g; const r = gbump(n); return a * 100 + g + r }
	function m2(n) { return m3(n) + 1 }
	function m1(n) { return m2(n) + 2 }
	function groot(n) { let t = 0; for (let i = 0; i < 8; i++) { const b = g; t = (t + m1(n + i) + g - b) | 0 } return t + g }
`
	warm := []string{}
	for range 40 {
		warm = append(warm, `R(3)`, `groot(3)`)
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			built := jitBuiltIfRegForTest(t)
			r := jitAgreesForTest(t, setup, warm...)
			for _, name := range []string{"root", "groot"} {
				re := jitRegEntryNamedForTest(r, name)
				if re == nil {
					t.Fatalf("%s is not compiled", name)
				}
				if facts, ok := built.of(re.fnForTest()); !ok || facts.inlined != 3 {
					t.Errorf("%s's build inlines %+v; want its three levels", name, facts)
				}
			}
			for _, c := range []jitStressConfig{{threshold: true}, {threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7},
				{threshold: true, background: true}, {threshold: true, background: true, checks: 3}} {
				jitAgreesForTestWith(t, c, setup, warm...)
			}
		})
	}
}

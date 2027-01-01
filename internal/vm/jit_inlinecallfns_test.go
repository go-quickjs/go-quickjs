//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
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
					countSkipf(t, "%s is not compiled", name)
				}
				facts, ok := built.of(re.fnForTest())
				if !ok {
					countSkipf(t, "%s's build is not recorded", name)
				}
				if facts.inlined == 0 {
					countErrorf(t, "%s's code inlines no callee; want the one that calls big", name)
				}
			}
			e := jitNativeForTest(t, r, "outer")
			func() {
				defer holdCollectorNow(t)()
				before := e.ssaStats
				if v, err := r.Run(compileForTest(t, `''+outer(0)`)); err != nil || r.strGo(v.String()) != "176" {
					t.Fatalf("outer(0) = %s, %v; want 176", r.strGo(v.String()), err)
				}
				if st := e.ssaStats; st.goCalls != before.goCalls || st.hosts != before.hosts || st.guards != before.guards {
					countErrorf(t, "outer(0): %+v, before %+v; want no call of Go, no exit", st, before)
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
		if !strings.Contains(r.strGo(v.String()), at) {
			t.Errorf("the stack %q does not name %q", r.strGo(v.String()), at)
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
		function f(n) { return n <= 0 ? 0 : ((g(n - 1) + n * 3) ^ (n >> 1)) + ((n & 5) | 2) - (n % 3) }
		function g(n) { return n <= 0 ? 0 : ((f(n - 1) + n * 5) ^ (n >> 2)) + ((n & 3) | 1) - (n % 5) }
		function d(n) { return n <= 0 ? 0 : d(n - 1) + 3 }`)
	for range 300 {
		both.agree(t, `f(8) + d(6)`)
	}
	r := both.jit
	fc, gc, dc := jitClosureForTest(t, r, `f`), jitClosureForTest(t, r, `g`), jitClosureForTest(t, r, `d`)
	if got := inlined["f"]; jitCountForTest(got, gc) == 0 || jitCountForTest(got, fc) == 0 {
		t.Errorf("f inlines %x; want g, and f in g (f %x, g %x)", got, fc, gc)
	}
	if got := inlined["d"]; jitCountForTest(got, dc) != 0 {
		t.Errorf("d inlines itself: %x", got)
	}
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
		// Code that has learned something is let go of and made again at a
		// later call: about the 40th run outer's, just when by how often Go's
		// collector ran meanwhile.
		for _, name := range []string{"down", "outer"} {
			compiled := func() bool { return jitRegEntryNamedForTest(r, name) != nil }
			for i := 0; i < 10 && !compiled(); i++ {
				run(`down(8, 3, {v: 1})`)
			}
			if !compiled() {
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

// megaFrameCallSetup's walk and back, helpers drive inlines, call their
// walker's pre, as a tree walker's helpers do -- one shape, its property
// holding eight functions, more than a call calls natively
// (jitCallTargets) and too many to inline at once, each a loop of more
// than a few instructions, which its caller calls; and, once drive's code
// is warm, six functions more that no call has called yet, which the
// generic check does not take, having no link, Go calling them from native
// code. The two calls alternate, so that each's call of Go is made just
// after the other call.
const megaFrameCallSetup = `
	function p1(x) { let s = 1; for (let i = 0; i < x; i++) { s = (s + i * 1) | 0; if (s > 100000) s -= 3 } return s }
	function p2(x) { let s = 2; for (let i = 0; i < x; i++) { s = (s + i * 2) | 0; if (s > 100000) s -= 4 } return s }
	function p3(x) { let s = 3; for (let i = 0; i < x; i++) { s = (s + i * 3) | 0; if (s > 100000) s -= 5 } return s }
	function p4(x) { let s = 4; for (let i = 0; i < x; i++) { s = (s + i * 4) | 0; if (s > 100000) s -= 6 } return s }
	function p5(x) { let s = 5; for (let i = 0; i < x; i++) { s = (s + i * 5) | 0; if (s > 100000) s -= 7 } return s }
	function p6(x) { let s = 6; for (let i = 0; i < x; i++) { s = (s + i * 6) | 0; if (s > 100000) s -= 8 } return s }
	const far = (function () {
		function q1(x) { let s = 7; for (let i = 0; i < x; i++) { s = (s + i * 7) | 0; if (s > 100000) s -= 3 } return s }
		function q2(x) { let s = 8; for (let i = 0; i < x; i++) { s = (s + i * 8) | 0; if (s > 100000) s -= 5 } return s }
		return [q1, q2]
	})()
	function W(pre) { this.pre = pre }
	W.prototype.walk = function walk(x) { return this.pre(x) + 1 }
	W.prototype.back = function back(x) { return this.pre(x) + 2 }
	const walkers = [new W(p1), new W(p2), new W(p3), new W(p4), new W(p5), new W(p6), new W(far[0]), new W(far[1])]
	function g1(x) { let s = 11; for (let i = 0; i < x; i++) s = (s + i * 1) | 0; return s }
	function g2(x) { let s = 22; for (let i = 0; i < x; i++) s = (s + i * 2) | 0; return s }
	function g3(x) { let s = 33; for (let i = 0; i < x; i++) s = (s + i * 3) | 0; return s }
	function g4(x) { let s = 44; for (let i = 0; i < x; i++) s = (s + i * 4) | 0; return s }
	function g5(x) { let s = 55; for (let i = 0; i < x; i++) s = (s + i * 5) | 0; return s }
	function g6(x) { let s = 66; for (let i = 0; i < x; i++) s = (s + i * 6) | 0; return s }
	const all = walkers.concat([new W(g1), new W(g2), new W(g3), new W(g4), new W(g5), new W(g6)])
	function drive(n, ws) {
		let t = 0
		for (let i = 0; i < n; i++) t = (t + ws[i % ws.length].walk(3 + (i & 3)) + ws[(i + 3) % ws.length].back(2 + (i & 3))) | 0
		return t
	}
`

// A call made natively from an inlined frame that meets more functions
// than it calls natively calls any other through its link, as a call of
// the root's does (mir's genericCheck): walk's this.pre(x), inlined in
// drive,
// meets eight. A site learns one function at each miss, as a call of the
// root's does, up to jitCallTargets, and then calls any other through the
// link: each site costs drive at most jitCallTargets compiles, and once
// drive is warm none, nor any exit, not even at functions met afterwards
// -- each function past its sites had left at the call, invalidating
// drive, the learning never settling. A function the
// generic check does not take Go calls from native code on the frames the
// call's state describes, which the call writes past its checks: the
// check's miss had called Go before them, Go finding another call's
// state, or none, and leaving at the call. Octane's Typescript was
// compiled a hundred times more so, at the megamorphic calls of its tree
// walkers' helpers. Every answer is the interpreter's, with the collector
// idle and marking.
func TestJITInlinedFrameCallPastItsTargets(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			events := jitTierTraceForTest(t)
			built := jitBuiltIfRegForTest(t)
			warm := []string{}
			for range 60 {
				warm = append(warm, `drive(60, walkers)`)
			}
			r := jitAgreesForTest(t, megaFrameCallSetup, warm...)
			re := jitRegEntryNamedForTest(r, "drive")
			if re == nil || re.code == nil {
				t.Fatal("drive is not compiled")
			}
			if facts, ok := built.of(re.fnForTest()); !ok || facts.inlined == 0 {
				t.Errorf("drive's build inlines %+v; want walk", facts)
			}
			// Each function past a call's sites left at it, invalidating
			// drive, until the site had learned as many as a call calls
			// natively (jitCallTargets), as a call of the root's learns them,
			// one a miss: from then on, every other through the link. So
			// each of the two sites -- walk's this.pre(x), back's -- costs
			// drive at most jitCallTargets compiles, its first and one for
			// each target it learns after it, and every invalidation is at
			// one of them. Every other compile of drive is the first of a
			// code of its -- the code for its calls, and the code for its
			// loop, compiled apart (+osr) -- or one that learns an entry
			// where Go went on after what it ran, which the code was
			// compiled without (again): one at most after each of its two
			// calls.
			misses, compiles, again, learned, codes := map[string]int{}, 0, 0, 0, map[bool]bool{}
			for _, e := range *events {
				switch {
				case e.Func.Name != "drive":
				case !e.Deopt:
					compiles++
					codes[strings.HasSuffix(e.Reason, "+osr")] = true
					switch strings.TrimSuffix(e.Reason, "+osr") {
					case "again":
						again++
					case "learned":
						learned++
					}
				case e.Reason == "inlined" && (e.At.Name == "walk" || e.At.Name == "back"):
					misses[fmt.Sprintf("%s@%d", e.At.Name, e.PC)]++
				default:
					t.Errorf("drive invalidated at %s's pc %d for %s, not at a call past its targets", e.At.Name, e.PC, e.Reason)
				}
			}
			total := 0
			for site, n := range misses {
				if n > jitCallTargets-1 {
					t.Errorf("drive invalidated %d times at %s; want at most %d, one a target learned:\n%s", n, site, jitCallTargets-1, jitTierLines(*events))
				}
				total += n
			}
			if len(misses) > 2 {
				t.Errorf("drive invalidated at %d sites %v; want walk's call, back's or none:\n%s", len(misses), misses, jitTierLines(*events))
			}
			if again > 2 {
				t.Errorf("drive compiled %d times for entries it learned; want one at most after each of its two calls:\n%s", again, jitTierLines(*events))
			}
			if compiles != len(codes)+total+again+learned {
				t.Errorf("drive compiled %d times: %d codes, %d invalidations, %d entries learned, %d reopts; want one for each:\n%s", compiles, len(codes), total, again, learned, jitTierLines(*events))
			}
			e := jitNativeForTest(t, r, "drive")
			// drive(60, walkers)'s answer is the same at every round, the
			// interpreter's at those jitAgreesForTest ran.
			answer := func(src string) string {
				v, err := r.Run(compileForTest(t, `''+`+src))
				if err != nil {
					t.Fatal(err)
				}
				return r.strGo(v.String())
			}
			want := answer(`drive(60, walkers)`)
			before, seen := e.ssaStats, len(*events)
			for range 20 {
				if got := answer(`drive(60, walkers)`); got != want {
					t.Fatalf("drive(60, walkers) = %s once warm, want %s", got, want)
				}
			}
			if st := e.ssaStats; st.hosts != before.hosts || st.guards != before.guards || st.goCalls != before.goCalls {
				t.Errorf("drive once warm: %+v, before %+v; want no exit, no call of Go", st, before)
			}
			if later := (*events)[seen:]; len(later) != 0 {
				t.Errorf("compiled or invalidated once warm:\n%s", jitTierLines(later))
			}
			// The functions no call has met: each called by Go from native
			// code at its first calls, none leaving it, drive not
			// invalidated; each answer the interpreter's.
			interp := newTestRuntime(t, Config{})
			t.Cleanup(func() { interp.Close(); interp.ReleaseClosed() })
			if _, err := interp.Run(compileForTest(t, megaFrameCallSetup)); err != nil {
				t.Fatal(err)
			}
			v, err := interp.Run(compileForTest(t, `''+drive(84, all)`))
			if err != nil {
				t.Fatal(err)
			}
			mid, warmStats := len(*events), e.ssaStats
			for range 10 {
				if got := answer(`drive(84, all)`); got != interp.strGo(v.String()) {
					t.Fatalf("drive(84, all) = %s, interpreter %s", got, interp.strGo(v.String()))
				}
			}
			for _, e := range (*events)[mid:] {
				if e.Func.Name == "drive" {
					t.Errorf("drive compiled or invalidated at the functions no call had met:\n%s", jitTierLines((*events)[mid:]))
					break
				}
			}
			if st := e.ssaStats; st.hosts != warmStats.hosts || st.guards != warmStats.guards {
				t.Errorf("drive at the functions no call had met: %+v, before %+v; want no exit", st, warmStats)
			}
		})
	}
}

// viewCallSetup has owner, a native callee of root's loop, kept from
// being inlined there, inline mid, whose call of one of two functions,
// once bound() has made one of them a bound function, misses the call's
// sites, and is made by Go from the inlined frame (jitRegGoCallInlined).
// Each of the two calls g natively, a call whose state (abi.Context's
// CallState) it writes in the run's context, which every level runs in.
const viewCallSetup = `
	function g(o) { let s = 0; for (let i = 0; i < 2; i++) s = s + o.v; return s }
	const ks = [function (o) { return g(o) }, function (o) { return g(o) + 1 }]
	function bound() { ks[1] = function (o) { return g(o) + this.j }.bind({ j: 1 }) }
	function mid(o, i) { return ks[i & 1](o) + 1 }
	function owner(o) { let t = 0; for (let i = 0; i < 8; i++) t = t + mid(o, i); return t }
	function root(n) { let s = 0; for (let i = 0; i < n; i++) s = s + owner({ v: i }); return s }
`

// A call of Go made from a frame a native callee's code inlined, whose
// call missed its sites, is made by Go on the frames the call's state
// describes: the call of Go writes the state (mir's frameCallOut), and
// Go's view of the level takes it from the run's context (jitTopCall).
// Without them the view's state was 0, or another level's call's, Go
// made no such call (jitGoFrameCall, inlineGoLeft), and the code left the
// inlined frame at each: 800 times a run of Octane's Typescript, whose
// walkers were compiled again with their visitors not inlined.
func TestJITInlinedFrameCallFromNativeCallee(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "owner" || fn.Name == "g" }
	})
	var warm []string
	for range 30 {
		warm = append(warm, `root(20)`)
	}
	r := jitAgreesForTest(t, viewCallSetup, warm...)
	s := r.jit
	// The bound function met once, the call's miss learned.
	if _, err := r.Run(compileForTest(t, `bound(), root(2)`)); err != nil {
		t.Fatal(err)
	}
	hosts, interpreted, left, calls := s.hosts, s.interpreted, s.inlineGoLeft, s.goCalls
	v, err := r.Run(compileForTest(t, `root(50)`))
	if err != nil {
		t.Fatal(err)
	}
	// The sum of 16i + 12 for i below 50.
	if v.Number() != 20200 {
		t.Fatalf("root(50) = %v, want 20200", v.Number())
	}
	// Each of root's 50 calls of owner calls the bound function 4 times.
	if s.inlineGoLeft != left || s.hosts != hosts || s.interpreted != interpreted || s.goCalls-calls != 200 {
		t.Errorf("root(50): %d calls of Go from inlined frames left, %d host exits, %d runs finished in the interpreter, %d calls of Go; want none, none, none and 200",
			s.inlineGoLeft-left, s.hosts-hosts, s.interpreted-interpreted, s.goCalls-calls)
	}
	if left != 0 {
		t.Errorf("before root(50): %d calls of Go from inlined frames left; want none", left)
	}
}

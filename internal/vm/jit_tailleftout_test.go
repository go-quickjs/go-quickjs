//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strconv"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// tailLeftOutSetup's functions end in calls in tail position, as the
// strict code's forwarders a compiler's walkers are full of do: down
// inlines top, top mid and mid leaf, mid and leaf -- with work of their own,
// leaf a loop -- also compiled on their own. Deep in the stack, where
// the interpreter gives top's frame up to mid and mid's to leaf, native
// code calls mid natively with top's inlined frame left out (ssa's
// tailDeep) -- mid's level where top's frame would have been -- and mid's
// code jumps to leaf's, its frame given to it: the stack traces of the
// throws there, the frames Go makes of the levels, are the interpreter's.
const tailLeftOutSetup = `
	"use strict"
	function leaf(o, k) { let s = k; for (let i = 0; i < 2; i++) s = s * 3 + i; return s % 1009 + o.y }
	function mid(o, k) { const t = k * 2 + 1; return leaf(o, t * t % 1013 + k) }
	function top(o, k) { return mid(o, k + 1) }
	function down(n, o, k) { if (n === 0) { const s = top(o, k); return s } const r = down(n - 1, o, k); return r }
	function probe(n) { try { return down(n, null, 1) } catch (e) { return e.stack } }
	function deep(n) { const o = { y: 2 }; let r = 0; for (let i = 0; i < 6; i++) r += down(n, o, i); return r }
`

// A call in tail position in an inlined frame, deep in the stack, is made
// natively with the frame left out, and one in a function's own frame of a
// callee it inlines is a jump to that callee's code, neither left to Go:
// down keeps top inlined, and none of the deep rounds leaves native code at
// a call in tail position, where each had been an exit, then the inlining
// given up (jitInlineLeft). Every answer, the stack traces of throws at
// every depth from 24 to 44, is the interpreter's, idle and under the
// stress budgets.
func TestJITTailCallLeavesInlinedFrameOut(t *testing.T) {
	t.Parallel()
	built := jitBuiltIfRegForTest(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	warm := []string{`(() => { const o = { y: 3 }; let r = 0; for (let i = 0; i < 400; i++) r += top(o, i) + mid(o, i) + leaf(o, i); return r })()`}
	for n := 0; n <= 8; n += 4 {
		warm = append(warm, `deep(`+strconv.Itoa(n)+`)`)
	}
	var rounds []string
	for range 20 {
		for n := 36; n <= 44; n += 4 {
			rounds = append(rounds, `deep(`+strconv.Itoa(n)+`)`)
		}
	}
	r := jitAgreesForTest(t, tailLeftOutSetup, warm...)
	before := r.jit.regHostOps[bytecode.RCallWT]
	jitRunRoundsLikeInterpForTest(t, r, tailLeftOutSetup, rounds...)
	if n := r.jit.regHostOps[bytecode.RCallWT] - before; n != 0 {
		t.Errorf("the deep rounds left native code %d times at a call in tail position", n)
	}
	if inlinedAt, _, ok := jitInlinedAtForTest(r, built, "down"); !ok || inlinedAt == 0 {
		t.Errorf("down no longer inlines top: %+v", jitCodeEntryNamedForTest(r, "down"))
	}
	var probes []string
	for n := 24; n <= 44; n++ {
		probes = append(probes, `probe(`+strconv.Itoa(n)+`)`, `deep(`+strconv.Itoa(n)+`)`)
	}
	all := append(append(append([]string{}, warm...), rounds...), probes...)
	jitAgreesForTest(t, tailLeftOutSetup, all...)
	for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		jitAgreesForTestWith(t, c, tailLeftOutSetup, all...)
	}
}

// jitRunRoundsLikeInterpForTest runs rounds on r, which ran setup, and on a
// runtime of the interpreter's that runs setup first: each answer the
// interpreter's.
func jitRunRoundsLikeInterpForTest(t *testing.T, r *Runtime, setup string, rounds ...string) {
	t.Helper()
	want := newTestRuntime(t, Config{})
	t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
	if _, err := want.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	for i, src := range rounds {
		src = "''+(" + src + ")"
		wv, werr := want.Run(compileForTest(t, src))
		gv, gerr := r.Run(compileForTest(t, src))
		if werr != nil || gerr != nil {
			t.Fatalf("round %d (%s): error %v, interpreter's %v", i, src, gerr, werr)
		}
		if got, want := gv.String().Go(), wv.String().Go(); got != want {
			t.Fatalf("round %d (%s): got %s, interpreter %s", i, src, got, want)
		}
	}
}

// tailLeftOutCallsSetup is the shape of a compiler's position lookup, as
// typescript's positionsAreOnSameLine has it: sameXX calls lineXX twice,
// which inlines xxTail, whose call in tail position is of compute, which
// calls binarySearch natively, which calls the closures it is given. M and
// P name a method call and a plain call at lineXX's call of xxTail and at
// xxTail's of compute: PP's are of one form, its frame left out deep in
// the stack (leavesOut).
const tailLeftOutCallsSetup = `
	"use strict"
	const ns = {}
	function identity(x) { return x }
	function compareValues(a, b) { return a === b ? 0 : a < b ? -1 : 1 }
	function binarySearch(array, value, key, cmp) {
		let lo = 0, hi = array.length - 1
		while (lo <= hi) { const mid = lo + ((hi - lo) >> 1); const c = cmp(key(array[mid]), value); if (c === 0) return mid; if (c < 0) lo = mid + 1; else hi = mid - 1 }
		return ~lo
	}
	ns.binarySearch = binarySearch
	function computeLineStarts(text) { const r = [0]; for (let i = 0; i < text.length; i++) if (text.charCodeAt(i) === 10) r.push(i + 1); return r }
	function getLineStarts(sf) { return sf.lineMap || (sf.lineMap = computeLineStarts(sf.text)) }
	function compute(lineStarts, position) {
		let n = ns.binarySearch(lineStarts, position, identity, compareValues)
		if (n < 0) n = ~n - 1
		return { line: n, character: position - lineStarts[n] }
	}
	ns.compute = compute
	function plainTail(sf, position) { return compute(getLineStarts(sf), position) }
	function methodTail(sf, position) { return ns.compute(getLineStarts(sf), position) }
	ns.plainTail = plainTail
	function lineMP(sf, pos) { return ns.plainTail(sf, pos).line }
	function linePM(sf, pos) { return methodTail(sf, pos).line }
	function linePP(sf, pos) { return plainTail(sf, pos).line }
	function sameMP(p1, p2, sf) { return p1 + ":" + lineMP(sf, p1) + "," + p2 + ":" + lineMP(sf, p2) }
	function samePM(p1, p2, sf) { return p1 + ":" + linePM(sf, p1) + "," + p2 + ":" + linePM(sf, p2) }
	function samePP(p1, p2, sf) { return p1 + ":" + linePP(sf, p1) + "," + p2 + ":" + linePP(sf, p2) }
	function downMP(n, k, sf) { if (n === 0) { const s = sameMP(k % 50, (k * 7) % 50, sf); return s } const r = downMP(n - 1, k, sf); return r }
	function downPM(n, k, sf) { if (n === 0) { const s = samePM(k % 50, (k * 7) % 50, sf); return s } const r = downPM(n - 1, k, sf); return r }
	function downPP(n, k, sf) { if (n === 0) { const s = samePP(k % 50, (k * 7) % 50, sf); return s } const r = downPP(n - 1, k, sf); return r }
	const files = []
	for (let f = 0; f < 4; f++) { let t = ""; for (let i = 0; i < 60; i++) t += (i % (5 + f) === 0) ? "\n" : "x"; files.push({ text: t }) }
	function deep(n, down) { let r = ""; for (let i = 0; i < 6; i++) r += down(n, i, files[i & 3]) + " "; return r }
`

// A call in tail position made with its inlined frame left out returns to
// its code's lazy exit (ssa's LazyReturn), where Go finds the call's state
// by where the return went: not by the run's context's CallState, which
// the callee's own native calls wrote over -- compute's of binarySearch.
// Read so, linePP's frame, its code entered by Go from samePP's second
// call, was written from compute's state and went on past its code's end
// at compute's pc, and downPP's lost its .line: invalid instructions,
// "value is not a function", lines that were objects. Each shape's answers
// deep in the stack are the interpreter's, idle and under the stress
// budgets.
func TestJITTailCallLeftOutCalleeCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	shapes := []string{"downMP", "downPM", "downPP"}
	var rounds []string
	for _, f := range shapes {
		for n := 0; n <= 8; n += 4 {
			rounds = append(rounds, `deep(`+strconv.Itoa(n)+`, `+f+`)`)
		}
	}
	for range 30 {
		for _, f := range shapes {
			for n := 34; n <= 44; n += 5 {
				rounds = append(rounds, `deep(`+strconv.Itoa(n)+`, `+f+`)`)
			}
		}
	}
	r := jitAgreesForTest(t, tailLeftOutCallsSetup, rounds...)
	if r.jit.lazyExits == 0 {
		t.Error("no native call returned to a lazy exit")
	}
	for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		jitAgreesForTestWith(t, c, tailLeftOutCallsSetup, rounds...)
	}
}

// tailLeftOutRunSetup's f is entered by Go deep in the stack, through
// Reflect.apply, its level the run's own: it inlines g, whose call in
// tail position of h is made natively with g's frame left out, and h
// calls q natively, which is not inlined. f reads the answer's v past the
// call, which returns to the code's lazy exit (ssa's LazyReturn).
const tailLeftOutRunSetup = `
	"use strict"
	function q(x) { let s = x; for (let i = 0; i < 2; i++) s = s * 3 + i; return s % 1009 }
	function h(o, k) { const t = q(k) + q(k + 1); return { v: t + o.y } }
	function g(o, k) { return h(o, k + 1) }
	function f(o, k) { return g(o, k).v }
	function down(n, o, k) { if (n === 0) { const s = Reflect.apply(f, undefined, [o, k]); return s } const r = down(n - 1, o, k); return r }
	function deep(n) { const o = { y: 2 }; let r = 0; for (let i = 0; i < 6; i++) r += down(n, o, i); return r }
`

// Where a native call returns to its code's lazy exit at the run's own
// level, Go finds the call by where the return went (jitTopCall): the
// run's context's CallState is h's call of q, which h made in it, as every
// level does. Read so, f's frame was written from h's state, and f went
// on at h's pc: NaN for 456. Each answer is the interpreter's, idle and
// under the stress budgets.
func TestJITTailCallLeftOutAtRunLevel(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "q" }
	})
	rounds := []string{`(() => { const o = { y: 3 }; let r = 0; for (let i = 0; i < 400; i++) r += f(o, i) + g(o, i).v + h(o, i).v; return r })()`}
	for n := 0; n <= 8; n += 4 {
		rounds = append(rounds, `deep(`+strconv.Itoa(n)+`)`)
	}
	for range 20 {
		for n := 36; n <= 44; n += 4 {
			rounds = append(rounds, `deep(`+strconv.Itoa(n)+`)`)
		}
	}
	r := jitAgreesForTest(t, tailLeftOutRunSetup, rounds...)
	if r.jit.lazyExits == 0 {
		t.Error("no native call returned to a lazy exit")
	}
	for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		jitAgreesForTestWith(t, c, tailLeftOutRunSetup, rounds...)
	}
}

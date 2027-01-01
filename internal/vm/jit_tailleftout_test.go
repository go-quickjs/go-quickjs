//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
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
	r := tailDeepAgreesForTest(t, tailLeftOutSetup, []string{"top", "mid"}, warm...)
	before := r.jit.regHostOps[bytecode.RCallWT]
	jitRunRoundsLikeInterpForTest(t, r, tailLeftOutSetup, rounds...)
	if n := r.jit.regHostOps[bytecode.RCallWT] - before; n != 0 {
		countErrorf(t, "the deep rounds left native code %d times at a call in tail position", n)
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
		if got, want := r.strGo(gv.String()), want.strGo(wv.String()); got != want {
			t.Fatalf("round %d (%s): got %s, interpreter %s", i, src, got, want)
		}
	}
}

// tailDeepAgreesForTest is jitAgreesForTest's runtime, which ran setup,
// with the calls in tail position of the functions names evaluate to noted
// as made deep in the stack (regTailRan), as runs that went deep before
// the code was compiled note them, then rounds run on it as on the
// interpreter: a test of what code that leaves an inlined frame out makes
// of it, which code compiled before any run went deep plans none of
// (TestJITTailLeftOutOnlyWhereRunDeep).
func tailDeepAgreesForTest(t *testing.T, setup string, names []string, rounds ...string) *Runtime {
	t.Helper()
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	tailDeepMarkForTest(t, r, names...)
	jitRunRoundsLikeInterpForTest(t, r, setup, rounds...)
	return r
}

// tailDeepMarkForTest notes the calls in tail position of the functions
// names evaluate to on r, if any, as made deep in the stack (regTailRan).
func tailDeepMarkForTest(t *testing.T, r *Runtime, names ...string) {
	t.Helper()
	for _, name := range names {
		cl := jitClassForTest(t, r, name)
		c := cl.reg
		if c == nil {
			c = r.regOf(cl)
		}
		for pc := range c.rc.Code {
			if jitRegTailCallAt(c, pc) {
				r.regTailRan(cl, c, regAt(c.code, pc))
			}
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
	r := tailDeepAgreesForTest(t, tailLeftOutCallsSetup, []string{"plainTail", "methodTail"}, rounds...)
	if r.jit.lazyExits == 0 {
		t.Error("no native call returned to a lazy exit")
	}
	for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		jitAgreesForTestWith(t, c, tailLeftOutCallsSetup, rounds...)
	}
}

// TestJITTailCallLeftOutSweptBelow is TestJITTailCallLeftOutCalleeCalls
// with the stack's stale slots swept at the back edges of binarySearch's
// loop (sweepCue): where its level's exit is unwound, the inlined levels
// run in the interpreter inside the level's own frame, the stack's top
// below the frame's end, where a sweep lowers the high water; the top put
// back at the frame's end raises it again (stackTopBack), or the level's
// header, which its next entry writes there, and the rest of its frame lay
// past it, past what the turn's end clears, and went back to the pool with
// a closed runtime's stack. Each round's answer is the interpreter's, and
// nothing is left past the high water after it.
func TestJITTailCallLeftOutSweptBelow(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := strings.Replace(tailLeftOutCallsSetup, "while (lo <= hi) {", "while (lo <= hi) { cue();", 1)
	for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		want := newTestRuntime(t, Config{})
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.jitStress = c
		for _, rt := range []*Runtime{want, r} {
			sweepCue(rt)
			if _, err := rt.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
		}
		for range 10 {
			for _, f := range []string{"downMP", "downPM", "downPP"} {
				src := "''+deep(40, " + f + ")"
				wv, werr := want.Run(compileForTest(t, src))
				gv, gerr := r.Run(compileForTest(t, src))
				if werr != nil || gerr != nil || r.strGo(gv.String()) != want.strGo(wv.String()) {
					t.Fatalf("%+v %s: %v, %v; the interpreter's %v, %v", c, src, gv, gerr, wv, werr)
				}
				if i := stackPast(r.stack, max(r.stackHigh, r.stackTop)); i >= 0 {
					t.Fatalf("%+v %s: slot %d past the high water %d holds %v", c, src, i, r.stackHigh, r.stack[i])
				}
			}
		}
		want.Close()
		want.ReleaseClosed()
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
	r := tailDeepAgreesForTest(t, tailLeftOutRunSetup, []string{"g"}, rounds...)
	if r.jit.lazyExits == 0 {
		t.Error("no native call returned to a lazy exit")
	}
	for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		jitAgreesForTestWith(t, c, tailLeftOutRunSetup, rounds...)
	}
}

// TestJITWindowLeftIsCleared pins that a native call that writes its
// callee's window and leaves without the callee's call entry -- the callee
// has no code of its own -- leaves nothing past the stack's high water: a
// call in tail position with its inlined frame left out, which exits, and a
// plain call, each of a callee that keeps its arguments too. The whole stack
// is looked at after each turn, deep in the stack, where the window lies
// past all that any other frame of the turn reaches, and as a closed runtime
// gives it back.
func TestJITWindowLeftIsCleared(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	params, args := "", ""
	for i := range 12 {
		params += ", a" + strconv.Itoa(i)
		args += ", " + []string{"o", "k"}[i&1]
	}
	for _, tc := range []struct {
		name, call, more string
		exits            bool // the deep rounds leave native code at the call
	}{
		{"left out", "return h(o, k + 1" + args + ")", "", true},
		{"left out, keeps arguments", "return h(o, k + 1" + args + ")", " + arguments.length", true},
		{"plain", "const r = h(o, k + 1" + args + "); return r", "", false},
		{"plain, keeps arguments", "const r = h(o, k + 1" + args + "); return r", " + arguments.length", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var seen bool
			setup := `
				"use strict"
				function h(o, k` + params + `) { let t = k * 3 + 1; if (t > 5000) { t = t * 3 % 1013 + o.y; o.y = t } return { v: t + o.y` + tc.more + ` } }
				function g(o, k) { ` + tc.call + ` }
				function f(o, k) { return g(o, k).v }
				function down(n, o, k) { if (n === 0) { const s = Reflect.apply(f, undefined, [o, k]); return s } const r = down(n - 1, o, k); return r }
				function deep(n) { const o = { y: 2 }; let r = 0; for (let i = 0; i < 6; i++) r += down(n, o, i); return r }
			`
			want := newTestRuntime(t, Config{})
			r := jitRuntimeForTest(t, Config{JIT: true}.withReleaseCheck(t, &seen))
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
			}
			tailDeepMarkForTest(t, r, "g")
			before := 0
			for i, src := range []string{`(() => { const o = { y: 3 }; let r = 0; for (let i = 0; i < 4000; i++) r += f(o, i); return r })()`,
				"deep(0)", "deep(4)", "deep(8)", "deep(36)", "deep(40)", "deep(44)", "deep(36)"} {
				if i == 4 {
					before = int(r.jit.regHostOps[bytecode.RCallWT])
				}
				wv, werr := want.Run(compileForTest(t, src))
				gv, gerr := r.Run(compileForTest(t, src))
				if werr != nil || gerr != nil || gv.Number() != wv.Number() {
					t.Fatalf("%s: %v, %v; the interpreter's %v, %v", src, gv, gerr, wv, werr)
				}
				if i := stackPast(r.stack, r.stackTop); i >= 0 {
					t.Fatalf("%s left slot %d of the stack, past its top %d, holding %v", src, i, r.stackTop, r.stack[i])
				}
			}
			if n := int(r.jit.regHostOps[bytecode.RCallWT]) - before; tc.exits && n == 0 {
				t.Error("the deep rounds did not leave native code at the call in tail position")
			}
			releaseChecked(t, r, &seen)
		})
	}
}

// tailLeftOutRoundsForTest runs use, as setup and down make it, inlined
// deep in the stack, as TestJITTailCallLeavesInlinedFrameOut runs top:
// warmed shallow, then deep, where no call in tail position may leave
// native code, down still inlining it, then every answer -- the stack
// traces of probe's throws at every depth from 24 to 44 among them -- the
// interpreter's, idle and under the stress budgets. down is
// tailLeftOutDown's, its call of use call; warm the shallow calls.
func tailLeftOutRoundsForTest(t *testing.T, setup, call, warm string) {
	t.Helper()
	built := jitBuiltIfRegForTest(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup += strings.ReplaceAll(tailLeftOutDown, "CALL", call)
	warms := []string{warm}
	for n := 0; n <= 8; n += 4 {
		warms = append(warms, `deep(`+strconv.Itoa(n)+`)`)
	}
	var rounds []string
	for range 20 {
		for n := 36; n <= 44; n += 4 {
			rounds = append(rounds, `deep(`+strconv.Itoa(n)+`)`)
		}
	}
	r := tailDeepAgreesForTest(t, setup, []string{strings.TrimSuffix(call, "(k)")}, warms...)
	before := r.jit.regHostOps[bytecode.RCallWT] + r.jit.regHostOps[bytecode.RCallMWT]
	jitRunRoundsLikeInterpForTest(t, r, setup, rounds...)
	if n := r.jit.regHostOps[bytecode.RCallWT] + r.jit.regHostOps[bytecode.RCallMWT] - before; n != 0 {
		countErrorf(t, "the deep rounds left native code %d times at a call in tail position", n)
	}
	if inlinedAt, _, ok := jitInlinedAtForTest(r, built, "down"); !ok || inlinedAt == 0 {
		countErrorf(t, "down inlines nothing: %+v", jitCodeEntryNamedForTest(r, "down"))
	}
	var probes []string
	for n := 24; n <= 44; n++ {
		probes = append(probes, `probe(`+strconv.Itoa(n)+`)`, `deep(`+strconv.Itoa(n)+`)`)
	}
	all := append(append(append([]string{}, warms...), rounds...), probes...)
	jitAgreesForTest(t, setup, all...)
	for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		jitAgreesForTestWith(t, c, setup, all...)
	}
}

// tailLeftOutDown is the recursion the setups below run use in, by CALL,
// deep in the stack, and the probe of its throws' stack traces.
const tailLeftOutDown = `
	function down(n, k) { "use strict"; if (n === 0) { const s = CALL; return s } const r = down(n - 1, k); return r }
	function probe(n) { "use strict"; try { return down(n, -1 - n) } catch (e) { return e.stack } }
	function deep(n) { "use strict"; let r = 0; for (let i = 0; i < 6; i++) r += down(n, i); return r }
`

// A call of several functions in tail position in an inlined frame, each
// inlined behind a check of the function (ssa's frame poly): deep in the
// stack, where the interpreter gives use's frame up to the norm it calls,
// the call is made natively with the frame left out, before the checks,
// as for a call of one function -- autoprefixer's Prefixes' normalize,
// this.decl(prop).normalize(prop), inlined in its checker, had left
// native code there at every call.
func TestJITTailCallOfSeveralLeavesInlinedFrameOut(t *testing.T) {
	t.Parallel()
	tailLeftOutRoundsForTest(t, `
	"use strict"
	const w = [3, 5, 7, 9]
	class D { norm(k) { if (k < 0) throw new Error("d" + k); return (k * w[k & 3] + 4) % 1009 } }
	class E extends D { norm(k) { if (k < 0) throw new Error("e" + k); return k * w[k & 1] % 1013 + 2 } }
	const kinds = [new D(), new E()]
	function use(k) { return kinds[k & 1].norm(k) }
	class F { norm(k) { return k + 1 } }
	class G { norm(k) { return k + 2 } }
	class H { norm(k) { return k + 3 } }
	const many = [kinds[0], kinds[1], new F(), new G(), new H()]
	`, `use(k)`, `(() => { let r = 0; for (let i = 0; i < 400; i++) r += use(i) + many[i % 5].norm(i); return r })()`)
}

// A call of more functions in tail position in an inlined frame than the
// call holds (ssa.CallSite's Generic): deep in the stack, with the frame
// left out, a function past those it holds is called through its link
// (mir's genericCheck), as the call's sites' are -- Prefixes' normalize,
// this.decl(prop).normalize(prop) of autoprefixer's many Declaration
// classes, had left native code at each such function deep in the
// stack, 11,700 times a run over eight of Web Tooling's tools. Each
// function here has code by the deep rounds -- one the warm-up's deep
// run met with none left there, and was compiled for its native callers
// -- one with none still leaving: a call no handler makes for a level
// left out.
func TestJITTailCallOfManyLeavesInlinedFrameOut(t *testing.T) {
	t.Parallel()
	tailLeftOutRoundsForTest(t, `
	"use strict"
	const w = [3, 5, 7, 9]
	class D { norm(k) { if (k < 0) throw new Error("d" + k); return (k * w[k & 3] + 4) % 1009 } }
	class E extends D { norm(k) { if (k < 0) throw new Error("e" + k); return k * w[k & 1] % 1013 + 2 } }
	class F extends D { norm(k) { if (k < 0) throw new Error("f" + k); return k + w[k & 3] } }
	class G extends D { norm(k) { if (k < 0) throw new Error("g" + k); return k * 2 + w[k & 3] } }
	class H extends D { norm(k) { if (k < 0) throw new Error("h" + k); return k % 17 + w[k & 3] } }
	class I extends D { norm(k) { if (k < 0) throw new Error("i" + k); return k * w[k & 3] % 23 } }
	const kinds = [new D(), new E(), new F(), new G(), new H(), new I()]
	function use(k) { return kinds[(k & 7) % 6].norm(k) }
	`, `use(k)`, `(() => { let r = 0; for (let i = 0; i < 600; i++) r += use(i); return r })() + deep(40)`)
}

// leftOutGivenSetup is autoprefixer's up and checker as reduceSpaces
// gives up its callback: reduce makes a closure and gives it to up,
// inlined, whose call of checker in tail position calls it. In a build
// that inlines the closure the root gives, which it then does not make,
// deep in the stack the call of checker is made natively with up's frame
// left out, the closure made there first (ssa's leftOutMakes). The
// callback's guard on its operand leaves native code where a round gives
// a string, below the call left out, after the closure was made; probe
// throws from inside it.
const leftOutGivenSetup = `
	"use strict"
	const arr = [1, 2, 3, 4, 5, 6, 7, 8]
	const strs = ["1", "2", "3", "4", "5", "6", "7", "8"]
	function group(a, at) {
		let index = at
		const checker = function checker(step, callback) {
			index += step
			while (index >= 0 && index < a.length) {
				if (callback(a[index]) === true) return true
				index += step
			}
			return false
		}
		return { up: function up(callback) { return checker(-1, callback) } }
	}
	function reduce(i, k, a) {
		let stop = 0
		group(a, i).up(function (x) { if (k < 0) throw new Error("r" + k); stop += x; return stop > k })
		return stop
	}
	function work(k, a) { let n = 0; for (let i = 0; i < 40; i++) n += reduce(i % 8, k, a); return n }
	function down(n, k, a) { if (n === 0) { const s = work(k, a); return s } const r = down(n - 1, k, a); return r }
	function probe(n) { try { return down(n, -1 - n, arr) } catch (e) { return e.stack } }
	function deep(n, a) { let r = ""; for (let i = 0; i < 4; i++) r += down(n, 5 + i, a) + ","; return r }
`

// A call in tail position in an inlined frame that takes a closure the root
// gives a callee and does not make: deep in the stack, the closure is made
// where the call takes it, once, and named made by the call's state, so
// that the callee, the frames Go makes if it leaves native code and an
// exit all have the one object -- autoprefixer's up, inlined in
// reduceSpaces with the callback reduceSpaces gives it, had left native
// code there at every call, 25,900 times a run over eight of Web
// Tooling's tools, and the code compiled for its first runs had been
// judged slow by them. No call in tail position leaves native code in the
// deep rounds; every answer -- a round's string callbacks leaving native
// code below the call, probe's stack traces -- is the interpreter's,
// idle, under the stress budgets and with baseline code alone.
func TestJITLeftOutCallMakesGivenClosure(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// What reduce's compiles made: the closures made where a call left
	// out takes them, and those calls whose state names the template in
	// the made one's place.
	var mu sync.Mutex
	makes, stale := 0, 0
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			if fn.Name != "reduce" {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, b := range f.Blocks {
				var made []*ssa.Value
				for _, v := range b.Values {
					if v.Op == ssa.OpCall && len(v.Calls()) == 1 && v.Calls()[0].Go == ssa.GoClosure && v.Calls()[0].Deep {
						makes++
						made = append(made, v)
					}
					if v.Op != ssa.OpCall || !v.LeavesFrame() || len(made) == 0 {
						continue
					}
					for _, m := range made {
						named := false
						for i := range v.State.Len() {
							if x := v.State.Slot(i); x != nil && x.Op == ssa.OpKept && len(x.Args) == 2 && x.Args[1] == m {
								named = true
							}
						}
						if !named {
							stale++
						}
					}
				}
			}
		}
	})
	var warms, rounds, probes []string
	for _, a := range []string{"arr", "arr", "arr", "strs", "arr"} {
		for n := 0; n <= 40; n += 8 {
			warms = append(warms, `deep(`+strconv.Itoa(n)+`, `+a+`)`)
		}
	}
	for range 10 {
		for n := 36; n <= 44; n += 4 {
			rounds = append(rounds, `deep(`+strconv.Itoa(n)+`, arr)`)
		}
	}
	for n := 24; n <= 44; n += 4 {
		probes = append(probes, `probe(`+strconv.Itoa(n)+`)`, `deep(`+strconv.Itoa(n)+`, strs)`, `deep(`+strconv.Itoa(n)+`, arr)`)
	}
	r := jitAgreesForTest(t, leftOutGivenSetup, warms...)
	before := r.jit.regHostOps[bytecode.RCallWT] + r.jit.regHostOps[bytecode.RCallMWT]
	jitRunRoundsLikeInterpForTest(t, r, leftOutGivenSetup, rounds...)
	if n := r.jit.regHostOps[bytecode.RCallWT] + r.jit.regHostOps[bytecode.RCallMWT] - before; n != 0 {
		countErrorf(t, "the deep rounds left native code %d times at a call in tail position", n)
	}
	jitRunRoundsLikeInterpForTest(t, r, leftOutGivenSetup, probes...)
	mu.Lock()
	if makes == 0 {
		t.Error("no compile of reduce made its closure where a call left out takes it")
	}
	if stale != 0 {
		t.Errorf("%d calls left out name the template where the closure they take was made", stale)
	}
	mu.Unlock()
	all := append(append(append([]string{}, warms...), rounds...), probes...)
	for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		jitAgreesForTestWith(t, c, leftOutGivenSetup, all...)
	}
	t.Run("baseline", func(t *testing.T) {
		t.Parallel()
		setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier, c.jit.baselineOnly = true, true })
		jitAgreesForTest(t, leftOutGivenSetup, all...)
	})
}

// A call in tail position in an inlined frame of another form than the
// frame's own call -- a method's body calling a function plainly, a plain
// call's calling a method -- deep in the stack, is made natively with the
// frame left out too: the callee's level has the receiver the native call
// wrote, a sloppy callee's the global object, a method's its object, as
// the interpreter's call has them.
func TestJITTailCallOfAnotherFormLeavesInlinedFrameOut(t *testing.T) {
	t.Parallel()
	const setup = `
	const w = [3, 5, 7, 9]
	function leaf(k) { "use strict"; if (k < 0) throw new Error("l" + k); return (k * w[k & 3] + 4) % 1009 }
	function sloppy(k) { if (k < 0) throw new Error("s" + k); return (this === globalThis ? 10 : 20) + k * w[k & 3] % 7 }
	const o = { m(k) { "use strict"; if (k < 0) throw new Error("m" + k); return k * w[k & 3] % 11 + (this === o ? 1 : 2) } }
	const box = { use(k) { "use strict"; return k & 1 ? leaf(k + 1) : sloppy(k) } }
	function use(k) { "use strict"; return k & 1 ? o.m(k) : leaf(k) }
	const fs = [leaf, sloppy, k => k + 1, k => k + 2, k => k + 3]
	const ms = [o, { m(k) { return k + 1 } }, { m(k) { return k + 2 } }, { m(k) { return k + 3 } }, { m(k) { return k + 4 } }]
	`
	const warm = `(() => { let r = 0; for (let i = 0; i < 400; i++) r += box.use(i) + use(i) + fs[i % 5](i) + ms[i % 5].m(i); return r })()`
	t.Run("method calls plainly", func(t *testing.T) {
		t.Parallel()
		tailLeftOutRoundsForTest(t, setup, `box.use(k)`, warm)
	})
	t.Run("plain call calls a method", func(t *testing.T) {
		t.Parallel()
		tailLeftOutRoundsForTest(t, setup, `use(k)`, warm)
	})
}

// A push or a pop native code makes itself, in tail position in an
// inlined frame deep in the stack, as uglify-js's pop_node's, is made as
// any call: it makes no frame and runs no script, so that the frame the
// interpreter gives up is none Go reads.
func TestJITTailCallOfPushOrPopMadeDeep(t *testing.T) {
	t.Parallel()
	tailLeftOutRoundsForTest(t, `
	"use strict"
	const st = { stack: [], pop() { return this.stack.pop() }, push(v) { return this.stack.push(v) } }
	function use(k) {
		if (k < 0) throw new Error("u" + k)
		const n = st.push(k) + st.push(k + 1)
		const a = st.pop(), b = st.pop()
		return n + a * 3 + b
	}
	`, `use(k)`, `(() => { let r = 0; for (let i = 0; i < 400; i++) r += use(i); return r })()`)
}

// A call in tail position of a built-in, deep in the stack, from a native
// callee's level -- the prelude's Container index's this.nodes.indexOf(c),
// Babel's newFn's fn.apply(this, arguments), a concat -- is made by Go
// with the level's frame given up, as the interpreter's tail_call gives
// it up: the built-in's frame where the level's was, the level in no
// stack trace, no exit. Every answer, the stack traces of throws in the
// function apply calls and of an indexOf's getter at depths 24 to 44
// among them, is the interpreter's, idle and under the stress budgets.
func TestJITTailCallOfBuiltinGivesFrameUp(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitBuiltIfRegForTest(t)
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool {
			return fn.Name == "index" || fn.Name == "fwd" || fn.Name == "cat" || fn.Name == "idx"
		}
	})
	const setup = `
	"use strict"
	const box = { nodes: [1, 2, 3, 4, 5, 6, 7, 8], index(c) { if (typeof c === "number" && c > 100) return c; return this.nodes.indexOf(c) } }
	function target(a, b) { if (a < 0) throw new Error("t" + a); return a * 3 + (b | 0) }
	function fwd() { return target.apply(this, arguments) }
	function cat(a, k) { return a.concat([k]) }
	function down(n, k) { if (n === 0) { const s = box.index(k % 8 + 1) + fwd(k, 2) + cat([k], k).length; return s } const r = down(n - 1, k); return r }
	function probe(n) { try { return down(n, -1 - n) } catch (e) { return e.stack } }
	function deep(n) { let r = 0; for (let i = 0; i < 6; i++) r += down(n, i); return r }
	let seen = ""
	const trap = [1, 2, 3]
	Object.defineProperty(trap, 1, { get() { seen = new Error("g").stack; return 2 } })
	function idx(a, k) { return a.indexOf(k) }
	function under(n, a) { if (n === 0) { const s = idx(a, 99); return s } const r = under(n - 1, a); return r }
	function traced(n) { seen = ""; return under(n, trap) + seen }
	`
	warms := []string{`(() => { let r = 0; for (let i = 0; i < 400; i++) r += box.index(i % 9) + fwd(i, 1) + cat([i], i).length + idx([i, 1], 1); return r })()`}
	for n := 0; n <= 8; n += 4 {
		warms = append(warms, `deep(`+strconv.Itoa(n)+`)`)
	}
	// traced's indexOf meets a getter, which Go's call of it may leave to
	// the exit: its rounds agree with the interpreter's, their exits not
	// counted.
	var rounds, traced []string
	for range 20 {
		for n := 36; n <= 44; n += 4 {
			rounds = append(rounds, `deep(`+strconv.Itoa(n)+`)`)
			traced = append(traced, `traced(`+strconv.Itoa(n)+`)`)
		}
	}
	r := jitAgreesForTest(t, setup, warms...)
	before, given := r.jit.regHostOps[bytecode.RCallWT]+r.jit.regHostOps[bytecode.RCallMWT], r.JITTailGiven()
	jitRunRoundsLikeInterpForTest(t, r, setup, rounds...)
	if n := r.jit.regHostOps[bytecode.RCallWT] + r.jit.regHostOps[bytecode.RCallMWT] - before; n != 0 {
		countErrorf(t, "the deep rounds left native code %d times at a call in tail position", n)
	}
	if n := r.JITTailGiven() - given; n == 0 {
		t.Errorf("no call of a built-in in tail position made by Go with the frame given up")
	}
	jitRunRoundsLikeInterpForTest(t, r, setup, traced...)
	var probes []string
	for n := 24; n <= 44; n++ {
		probes = append(probes, `probe(`+strconv.Itoa(n)+`)`, `deep(`+strconv.Itoa(n)+`)`, `traced(`+strconv.Itoa(n)+`)`)
	}
	all := append(append(append(append([]string{}, warms...), rounds...), traced...), probes...)
	jitAgreesForTest(t, setup, all...)
	for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		jitAgreesForTestWith(t, c, setup, all...)
	}
}

// tailRanDeepForTest reports whether the call in tail position of name's
// register code has been noted as made where the stack was deep
// (jitFeedDeep).
func tailRanDeepForTest(t *testing.T, r *Runtime, name string) bool {
	t.Helper()
	cl := jitClassForTest(t, r, name)
	c := cl.reg
	for pc := range c.rc.Code {
		if jitRegTailCallAt(c, pc) {
			site := int(regAt(c.code, pc).C())
			return site < len(cl.jitCallFB) && cl.jitCallFB[site].flags&jitFeedDeep != 0
		}
	}
	t.Fatalf("%s has no call in tail position", name)
	return false
}

// A call in tail position in an inlined frame gets the path that leaves
// the frame out deep in the stack only once a run has made it deep there
// (ssa.InlineSite's TailDeep): down, compiled while every call of top's
// was shallow, has no such path, which code that never goes deep pays for
// at its join (Octane's Gameboy); its first arrival deep deoptimizes,
// notes top's call, and down compiled again has the path, inlining top
// still, the deep rounds then leaving native code at no call in tail
// position. Every answer is the interpreter's.
func TestJITTailLeftOutOnlyWhereRunDeep(t *testing.T) {
	t.Parallel()
	built := jitBuiltIfRegForTest(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var mu sync.Mutex
	var paths []int
	jitTestSwitch(t, func(jc *jitTestConfig) {
		// After the hook that records what built knows.
		prev := jc.ssaOptimized
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			if prev != nil {
				prev(fn, f)
			}
			if fn.Name != "down" {
				return
			}
			n := 0
			for _, b := range f.Blocks {
				for _, v := range b.Values {
					if v.Op == ssa.OpTailShallow {
						n++
					}
				}
			}
			mu.Lock()
			paths = append(paths, n)
			mu.Unlock()
		}
	})
	last := func() (int, int) {
		mu.Lock()
		defer mu.Unlock()
		if len(paths) == 0 {
			return 0, -1
		}
		return len(paths), paths[len(paths)-1]
	}
	warm := []string{`(() => { const o = { y: 3 }; let r = 0; for (let i = 0; i < 400; i++) r += top(o, i) + mid(o, i) + leaf(o, i); return r })()`}
	for n := 0; n <= 8; n += 4 {
		warm = append(warm, `deep(`+strconv.Itoa(n)+`)`)
	}
	r := jitAgreesForTest(t, tailLeftOutSetup, warm...)
	if tailRanDeepForTest(t, r, "top") {
		t.Fatal("top's call noted deep after shallow runs alone")
	}
	compiles, shallow := last()
	if compiles == 0 {
		t.Fatal("down never compiled while shallow")
	}
	if shallow != 0 {
		t.Errorf("down compiled before any deep run with %d paths left out", shallow)
	}
	var rounds []string
	for range 20 {
		for n := 36; n <= 44; n += 4 {
			rounds = append(rounds, `deep(`+strconv.Itoa(n)+`)`)
		}
	}
	before := r.jit.regHostOps[bytecode.RCallWT]
	jitRunRoundsLikeInterpForTest(t, r, tailLeftOutSetup, rounds...)
	if !tailRanDeepForTest(t, r, "top") {
		t.Error("top's call not noted deep after the deep rounds")
	}
	if n, deep := last(); n <= compiles || deep == 0 {
		t.Errorf("down not compiled again with the path left out: %d compiles, the last with %d", n, deep)
	}
	if n := r.jit.regHostOps[bytecode.RCallWT] - before; n != 0 {
		countErrorf(t, "the deep rounds left native code %d times at a call in tail position", n)
	}
	if inlinedAt, _, ok := jitInlinedAtForTest(r, built, "down"); !ok || inlinedAt == 0 {
		t.Errorf("down no longer inlines top: %+v", jitCodeEntryNamedForTest(r, "down"))
	}
}

// tailRanDeepViewForTest reports whether name's call in tail position
// reads as made deep in the stack to the JIT (jitCallFeedOf's
// jitFeedDeep), whichever tier noted it.
func tailRanDeepViewForTest(t *testing.T, r *Runtime, name string) bool {
	t.Helper()
	cl := jitClassForTest(t, r, name)
	c := cl.reg
	if c == nil {
		t.Fatalf("%s never ran", name)
	}
	for pc := range c.rc.Code {
		if jitRegTailCallAt(c, pc) {
			return jitCallFeedOf(cl, int(regAt(c.code, pc).C())).flags&jitFeedDeep != 0
		}
	}
	t.Fatalf("%s has no call in tail position", name)
	return false
}

// Every tier that gives a frame up at a call in tail position deep in the
// stack notes the site for the JIT alike: the Go table's handler
// (regTailRan), the native handlers' -- the feedback dispatcher's own part
// of the call (nativegen's feedbackDeep) -- and baseline code's, the owned
// variant's (tailTo); and none notes a call made only shallow.
func TestJITTailRanDeepNotedByEveryTier(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name             string
		native, baseline bool
	}{{"go-table", false, false}, {"native", true, false}, {"baseline", true, true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if c.baseline {
				setTestSwitch(t, func(tc *testConfig) {
					tc.jit.baselineTier, tc.jit.baselineOnly, tc.jit.baselineFirst = true, true, true
				})
			}
			r := jitRuntimeForTest(t, Config{JIT: true}.withNative(c.native))
			if _, err := r.Run(compileForTest(t, tailLeftOutSetup)); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Run(compileForTest(t, "deep(4)")); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"top", "mid"} {
				if tailRanDeepViewForTest(t, r, name) {
					t.Errorf("%s's call noted deep after shallow runs alone", name)
				}
			}
			if _, err := r.Run(compileForTest(t, "deep(40)")); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"top", "mid"} {
				if !tailRanDeepViewForTest(t, r, name) {
					t.Errorf("%s's call not noted deep after a deep run", name)
				}
			}
			if c.baseline && jitClassForTest(t, r, "top").jitBLEntry == 0 {
				t.Error("top has no baseline code")
			}
			if c.native && !c.baseline {
				// Noted by the feedback dispatcher, on the count, whoever
				// then gave the frame up.
				cl := jitClassForTest(t, r, "top")
				for pc := range cl.reg.rc.Code {
					if jitRegTailCallAt(cl.reg, pc) {
						site := 1 + int(regAt(cl.reg.code, pc).C())
						if site >= len(cl.jitRegCounts) || cl.jitRegCounts[site]&jitCountDeep == 0 {
							t.Errorf("top's count of its call in tail position not noted deep: %v", cl.jitRegCounts)
						}
					}
				}
			}
		})
	}
}

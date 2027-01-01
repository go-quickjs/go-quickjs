//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// ownBudgetSetup has a megamorphic method call, emit's o.run(), of more
// receivers' kinds than a call learns (jitCallTargets): A to E, and T, the
// callee the test watches, which is called only once emit's code runs, so
// that the call's site's cache never holds it nor the call learns it. A
// native caller calls emit, which reaches T's run with no code: from a
// level the handlers' bridge entered, a native context's (byBridge, called
// from with's frame, which native code never runs), or from one native
// code entered by a native call (byNative, compiled).
const ownBudgetSetup = `
	class A { run() { return 1 } } class B { run() { return 2 } } class C { run() { return 3 } }
	class D { run() { return 4 } } class E { run() { return 5 } }
	class T { constructor() { this.v = 7 } run() { let s = 0; for (const k of [1, 2]) s += k * this.v; return s } }
	const kinds = [new A, new B, new C, new D, new E, new T]
	function emit(o) { return o.run() }
	function byBridge(n, m) { with ({}) {} let s = 0; for (let i = 0; i < n; i++) s += emit(kinds[i % m]); return s }
	function byNative(n, m) { let s = 0; for (let i = 0; i < n; i++) s += emit(kinds[i % m]); return s }`

// A callee's compile for its native callers (jitRegNativeCalleeN) is asked
// at every call native code makes of it with no code, through the handlers
// of a native context or as a call of Go, once the callee's runs are past
// the feedback's budget (jitRegFedOwn): T's run is compiled for them before
// its own budget is spent, whichever level its caller's call came from,
// and not before it has run that much. The call of Go had asked of the
// function the site's cache held or the call learned, never T's run here --
// Typescript's ForStatement.prototype.emit, of the emitter's megamorphic
// ast.emit, was compiled or never by which calls of Go met the cache.
func TestJITCalleeCompiledWhateverTheLevel(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarking(t, func(t *testing.T) {
		for _, drive := range []string{"byBridge", "byNative"} {
			events := jitTierTraceForTest(t)
			r := jitRuntimeForTest(t, Config{JIT: true})
			// T's own budget unspent in the test: compiled by its native
			// callers' calls alone.
			r.jitCallThreshold, r.jitICThreshold = 400, 30
			r.SetJITBackground(false)
			r.SetJITReport(true)
			if _, err := r.Run(compileForTest(t, ownBudgetSetup)); err != nil {
				t.Fatal(err)
			}
			run := func(n, m int) {
				t.Helper()
				want := 0
				for i := range n {
					want += []int{1, 2, 3, 4, 5, 21}[i%m]
				}
				v, err := r.Run(compileForTest(t, fmt.Sprintf("%s(%d, %d)", drive, n, m)))
				if err != nil || v.Number() != float64(want) {
					t.Fatalf("%s(%d, %d) = %v, %v; want %d", drive, n, m, v, err, want)
				}
			}
			// emit's code, and byNative's loop's, made of A to E alone.
			for range 4 {
				run(600, 5)
			}
			// Then T among them, called a sixth as often as emit runs:
			// 300 times in all, under its own budget of 400.
			for range 3 {
				run(600, 6)
			}
			var at int64
			for _, e := range *events {
				if !e.Deopt && e.Func.Name == "run" && e.Func.Line == 4 {
					at = max(e.Invocations, 1)
					break
				}
			}
			fv, err := r.Run(compileForTest(t, "kinds[5].run"))
			if err != nil || !fv.IsObject() {
				t.Fatalf("T's run: %v, %v", fv, err)
			}
			cl := r.objFn(fv.Object()).closure
			fed := (int64(jitBudgetForFeedback) + regWork(cl.reg) - 1) / regWork(cl.reg) // runs that return at their end
			if at == 0 {
				countFatalf(t, "%s: T's run never compiled for its native callers:\n%s", drive, jitTierLines(*events))
			}
			if at < fed {
				countErrorf(t, "%s: T's run compiled at invocation %d, before its feedback's budget, %d runs", drive, at, fed)
			}
			t.Logf("%s: T's run compiled at invocation %d (feedback's budget %d runs)", drive, at, fed)
		}
	})
}

// A callee native code calls before its runs are past the feedback's budget
// (jitRegFedOwn) is known to its native callers meanwhile (jitInKnown): its
// calls by a native caller with a native context are jitIn's, natively, not
// calls of Go, its returns counting the runs left of that budget
// (jitRegArmFed), whose end sends one call to Go, which asks again and
// compiles it at the run the budget is spent. Turned away unknown, each of
// its calls had been a call of Go -- 4,600 of Gameboy's opcodes' functions'
// a run.
func TestJITUnfedCalleeRunsByJitIn(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarking(t, func(t *testing.T) {
		events := jitTierTraceForTest(t)
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.jitCallThreshold, r.jitICThreshold = 400, 30
		r.SetJITBackground(false)
		r.SetJITReport(true)
		if !r.jitInOn() {
			t.Skip("no calls by the handlers for native code (jitInOn)")
		}
		if _, err := r.Run(compileForTest(t, ownBudgetSetup)); err != nil {
			t.Fatal(err)
		}
		run := func(n, m int) {
			t.Helper()
			want := 0
			for i := range n {
				want += []int{1, 2, 3, 4, 5, 21}[i%m]
			}
			v, err := r.Run(compileForTest(t, fmt.Sprintf("byNative(%d, %d)", n, m)))
			if err != nil || v.Number() != float64(want) {
				t.Fatalf("byNative(%d, %d) = %v, %v; want %d", n, m, v, err, want)
			}
		}
		for range 4 {
			run(600, 5)
		}
		// T's run the one function with no code emit's call meets from
		// here: the calls of Go of a function with none are its.
		goCalls := func() uint64 {
			ops := r.RegNativeStats().GoCallOps
			return ops["call_method_w->function"] + ops["call_w->function"]
		}
		ins0, _, _, _ := r.JITInCounts()
		before := goCalls()
		for range 3 {
			run(600, 6)
		}
		ins1, _, _, _ := r.JITInCounts()
		var at int64
		for _, e := range *events {
			if !e.Deopt && e.Func.Name == "run" && e.Func.Line == 4 {
				at = max(e.Invocations, 1)
				break
			}
		}
		fv, err := r.Run(compileForTest(t, "kinds[5].run"))
		if err != nil || !fv.IsObject() {
			t.Fatalf("T's run: %v, %v", fv, err)
		}
		cl := r.objFn(fv.Object()).closure
		fed := (int64(jitBudgetForFeedback) + regWork(cl.reg) - 1) / regWork(cl.reg) // runs that return at their end
		if at == 0 {
			countFatalf(t, "T's run never compiled for its native callers:\n%s", jitTierLines(*events))
		}
		// Asked at its first call of Go, which makes it known, and at the
		// one its fed count's end sends: no more before its compile.
		if n := goCalls() - before; n > 4 {
			countErrorf(t, "T's run called through Go %d times; want at most 4, the rest by jitIn", n)
		}
		if ins1-ins0 < uint64(fed)/2 {
			countErrorf(t, "jitIn made %d calls while T's run warmed; want about %d", ins1-ins0, fed)
		}
		if at < fed || at > fed+2 {
			countErrorf(t, "T's run compiled at invocation %d; want at its feedback's budget, %d runs", at, fed)
		}
		t.Logf("T's run compiled at invocation %d (feedback's budget %d runs), %d calls of Go, %d by jitIn", at, fed, goCalls()-before, ins1-ins0)
	})
}

// A function with code whose frame runs a loop in the interpreter has its
// loop's urgency raised (jitRegEntry's osrUrgency) by its own frames' work:
// at the check its OSR budget's end makes (jitRegArmEdges arms its back
// edges with it), or at a check of the runtime's interrupt budget once a
// budget of that work is done since the last raise -- not at every such
// check that lands in the frame, whose landing hangs on other code's work.
func TestJITLoopUrgencyOwnBudget(t *testing.T) {
	t.Parallel()
	const src = `
function grid(n) { var s = 0; for (var i = 0; i < n; i++) { for (var j = 0; j < n; j++) s = (s + i * j) | 0 } return s }
`
	regBothMarking(t, func(t *testing.T) {
		rts := regNativeRuntimes(t, src)
		r := rts[0]
		r.jitStress = jitStressConfig{}
		r.SetJITWarmUp(1000, 1000)
		fv, _ := r.GetProp(Obj(r.Global()), r.Intern("grid"))
		for range 4 {
			if v, err := r.Call(fv, Undefined, []Value{Float(3)}); regNativeShow(r, v, err) != "9" {
				t.Fatalf("grid(3) = %q", regNativeShow(r, v, err))
			}
		}
		cl := r.objFn(fv.Object()).closure
		c := cl.reg
		bl := c.rc.BackLive
		var outer int
		for i := 0; i < len(bl); i += 2 {
			q := int(bl[i])
			if h := q + 1 + int(regJumpOff(regAt(c.code, q))); outer == 0 || h < outer {
				outer = h
			}
		}
		key := r.jitRegKeyOf(cl)
		e := r.jitRegCompile(cl, c, key, false, 0, nil)
		if e == nil || e.code == nil {
			t.Fatalf("grid not compiled: %+v", e)
		}
		r.jitRegCached(cl, key, e)
		cl.closureCode.setJITReg(e)
		// Its frames' back edges count its OSR budget, not with no end.
		r.jitRegArmEdges(cl, c)
		budget := r.jitRegOSRBudget(c)
		if set := cl.closureCode.jitRegEdgesSet; set != budget {
			t.Fatalf("grid's back edges armed with %d, want its OSR budget %d", set, budget)
		}
		f := &frame{cl: cl}
		check := func(shared bool) {
			r.jitLoopShared = shared
			defer func() { r.jitLoopShared = false }()
			r.jitRegLoopCode(f, c, e, outer, nil)
		}
		// The interrupt budget's checks, with less than a budget of the
		// frames' own work: no raise, however many land.
		e.life.osrWork = budget - 1
		for range 5 {
			check(true)
		}
		if e.osrUrgency != 0 {
			t.Fatalf("urgency %d after the interrupt budget's checks with %d of %d work", e.osrUrgency, e.life.osrWork, budget)
		}
		// A budget of its own work done: the next of them raises it.
		e.life.osrWork = budget
		check(true)
		if e.osrUrgency != 1 {
			t.Fatalf("urgency %d after a budget of the frames' own work, want 1", e.osrUrgency)
		}
		check(true)
		if e.osrUrgency != 1 {
			t.Fatalf("urgency %d raised twice for one budget of work", e.osrUrgency)
		}
		// The check of its own budget's end raises it, and compiles the
		// loop at the urgency past its depth.
		check(false)
		if o := e.osrFor(outer); o == nil || o.osrAt != outer {
			t.Fatalf("the outer loop not compiled at its own budget's check: %+v (urgency %d)", o, e.osrUrgency)
		}
		for i, rt := range rts {
			fn, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("grid"))
			if v, err := rt.Call(fn, Undefined, []Value{Float(50)}); regNativeShow(rt, v, err) != fmt.Sprint(jitGridSum(50)) {
				t.Fatalf("runtime %d: grid(50) = %q", i, regNativeShow(rt, v, err))
			}
		}
	})
}

// jitGridSum is grid(n) of TestJITLoopUrgencyOwnBudget.
func jitGridSum(n int) int32 {
	var s int32
	for i := range n {
		for j := range n {
			s += int32(i * j)
		}
	}
	return s
}

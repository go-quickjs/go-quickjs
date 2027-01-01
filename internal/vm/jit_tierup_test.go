//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitTierSetup has f read x off its receivers' prototypes, which a site that
// knew nothing searches no receiver's own table for: A's, B's, C's and D's
// objects are of four shapes.
const jitTierSetup = `function A(){} A.prototype.x=1; function B(){this.y=0} B.prototype.x=2;
	function C(){this.z=0;this.w=0} C.prototype.x=3; function D(){this.q=0} D.prototype.x=4;
	var a=new A(), b=new B(), c=new C(), d=new D();
	function f(o,n){let s=0;for(let i=0;i<n;i++)s=(s+o.x)|0;return s}`

// jitFewCallsForTest has r compile a function after a few calls, the
// warm-up of tests of what native code does once compiled, rather than
// V8's budgets (jitInvocationsForCompile), unless it compiles at once.
func jitFewCallsForTest(r *Runtime) {
	if r.jitCallThreshold > jitInvocationsForFeedback {
		r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
	}
}

// jitTierRuntimeForTest runs setup in a runtime that compiles a function at
// its threshold's call, and in an interpreter, and returns a run that has
// both run src, failing on an answer that differs.
func jitTierRuntimeForTest(t *testing.T, threshold uint16, setup string) (*Runtime, func(src string)) {
	t.Helper()
	return jitTierRuntimeWithForTest(t, threshold, setup, nil)
}

// jitTierRuntimeWithForTest is jitTierRuntimeForTest, each runtime given
// install's globals, where it is not nil, before setup runs.
func jitTierRuntimeWithForTest(t *testing.T, threshold uint16, setup string, install func(*Runtime)) (*Runtime, func(src string)) {
	t.Helper()
	want := newTestRuntime(t, Config{})
	t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitCallThreshold, r.jitICThreshold = threshold, threshold
	for _, rt := range []*Runtime{want, r} {
		if install != nil {
			install(rt)
		}
		if _, err := rt.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
	}
	return r, func(src string) {
		t.Helper()
		wv, err := want.Run(compileForTest(t, "String("+src+")"))
		if err != nil {
			t.Fatal(err)
		}
		gv, err := r.Run(compileForTest(t, "String("+src+")"))
		if err != nil {
			t.Fatal(err)
		}
		if got, w := r.strGo(gv.String()), want.strGo(wv.String()); got != w {
			t.Fatalf("%s: got %s, interpreter %s", src, got, w)
		}
	}
}

// An eager deoptimization of a function's current code invalidates it, as
// V8's deoptimizer does: Go enters it no more, nor do native callers call
// it, its link cleared; the interpreter runs the function, and it is
// compiled again once it has spent a fresh budget -- as many invocations
// as it took to compile it first (jitCallThreshold), each its length
// (jitRegBudget) -- for what its caches learned meanwhile: f, compiled
// for A, meets B, runs in the interpreter for three calls, and is
// compiled again at the fourth, for both, never deoptimizing again. Each
// answer is the interpreter's.
func TestJITDeoptInvalidates(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, run := jitTierRuntimeForTest(t, 4, jitTierSetup)
	for range 4 {
		run(`f(a,10)`)
	}
	e := jitNativeForTest(t, r, "f")
	fcl := jitGlobalClosure(r, "f")
	if e.invalid || e.ssaSerial != 1 || jitLinkOfForTest(r, fcl).entry == 0 {
		t.Fatalf("f is not compiled at its fourth call: %+v", e)
	}
	// Invocations of B's, whose back edges each spend their loop's length
	// of the budget (jitRegEdges), so that what the invocations spend is
	// their own length -- but the one that deoptimizes, which meets B at
	// its first turn.
	deopt, fb := `f(b,1)`, `f(b,0)`
	run(deopt)
	if link := jitLinkOfForTest(r, fcl); !e.invalid || e.deopts != 1 || link.entry != 0 || e.ssaSerial != 1 {
		t.Fatalf("f's deoptimization did not invalidate its code: invalid %v, deopts %d, link %#x, compiles %d", e.invalid, e.deopts, link.entry, e.ssaSerial)
	}
	entries := e.ssaStats.entries
	for k := 1; k <= 3; k++ {
		run(fb)
		if e.ssaSerial != 1 || !e.invalid || e.ssaStats.entries != entries {
			t.Fatalf("call %d after the deoptimization: compiled %d times, invalid %v, entered %d times", k, e.ssaSerial, e.invalid, e.ssaStats.entries-entries)
		}
	}
	guards := r.jit.guards
	run(fb)
	if e.ssaSerial != 2 || e.invalid || jitLinkOfForTest(r, fcl).entry == 0 || e.ssaStats.entries == 0 {
		t.Fatalf("f was not compiled again at the budget's end: compiled %d times, invalid %v", e.ssaSerial, e.invalid)
	}
	run(`[f(a,10),f(b,10)].join()`)
	if r.jit.guards != guards || e.invalid {
		t.Fatalf("f compiled again for both deoptimized %d times", r.jit.guards-guards)
	}
}

// A change of a function's caches' state while its invalidated code waits
// for the existing tiers' budget raises what is left to a fresh budget
// counted from the change (jitICChanged): f, invalidated by B, meets C in
// the interpreter at its second call, and is compiled at the sixth -- the
// second to the fifth spend the budget of four the change asked for --
// not the fourth, for all three shapes. The caches filled again with what they held -- the
// same entries, in another order -- delay nothing (jitFeedbackMark).
func TestJITFeedbackChangeDelaysTierUp(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, run := jitTierRuntimeForTest(t, 4, jitTierSetup)
	for range 4 {
		run(`f(a,10)`)
	}
	e := jitNativeForTest(t, r, "f")
	// Invocations of no turns but where they meet a shape, as
	// TestJITDeoptInvalidates has them: a turn, whose back edges' work no
	// check spends before the compile (jitRegEdges).
	deopt, fb, fc := `f(b,1)`, `f(b,0)`, `f(c,1)`
	run(deopt)
	if !e.invalid {
		t.Fatal("f's deoptimization did not invalidate its code")
	}
	for k, src := range []string{fb, fc, fb, fb, fb} {
		run(src)
		if e.ssaSerial != 1 || !e.invalid {
			t.Fatalf("call %d after the deoptimization: compiled again, its feedback changed at the second", k+1)
		}
	}
	guards := r.jit.guards
	run(fb)
	if e.ssaSerial != 2 || e.invalid {
		t.Fatalf("f was not compiled again a budget after its feedback changed: compiled %d times, invalid %v", e.ssaSerial, e.invalid)
	}
	run(`[f(a,10),f(b,10),f(c,10)].join()`)
	if r.jit.guards != guards {
		t.Fatalf("f compiled again for its three shapes deoptimized %d times", r.jit.guards-guards)
	}

	// The mark is what the caches hold: filled again with the same, the
	// same mark; a shape they did not hold, another.
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("f")).value().Object()).closure
	m := jitFeedbackMark(cl)
	run(`[f(a,10),f(b,10),f(c,10),f(a,10)].join()`)
	if got := jitFeedbackMark(cl); got != m {
		t.Fatalf("mark %d, after meeting what the caches held, %d", got, m)
	}
	run(`f(d,10)`)
	if got := jitFeedbackMark(cl); got == m {
		t.Fatal("mark unchanged by a shape the caches did not hold")
	}
}

// A site that keeps deoptimizing is built at the top of its ladder once it
// has deoptimized jitSiteDeopts times (jitRegSiteTop), and the function is
// never refused for it, as V8 refuses none for deoptimizations: f's read of
// o.x, its count put one short of the bound, deoptimizes at b's shape and is
// made megamorphic, so that c's and d's shapes, which a polymorphic read
// would deoptimize at, are read natively and from Go, its code valid and
// native throughout.
func TestJITSiteDeoptsForceTheTop(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, run := jitTierRuntimeForTest(t, 4, jitTierSetup)
	for range 4 {
		run(`f(a,10)`)
	}
	e := jitNativeForTest(t, r, "f")
	fcl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("f")).value().Object()).closure
	read := -1
	for pc, w := range fcl.reg.rc.Code {
		if w.Op() == bytecode.RGetProp {
			read = pc
		}
	}
	if read < 0 {
		t.Fatal("f has no read")
	}
	e.siteDeopts = append(e.siteDeopts, jitSiteDeopt{at: int32(read), n: jitSiteDeopts - 1})
	run(`f(b,10)`)
	if !e.invalid || e.deopts != 1 || !jitRegSiteAtTop(e, read) || !slices.Contains(e.failed, int32(read)) || !jitPolySiteAt(e, read).mega {
		t.Fatalf("f's read at the bound: invalid %v, deopts %d, at its top %v, failed %v", e.invalid, e.deopts, jitRegSiteAtTop(e, read), e.failed)
	}
	for k := 0; k < 40; k++ {
		run(fmt.Sprintf(`f(%c,10)`, "abcd"[k&3]))
	}
	if e.invalid || e.deopts != 1 || e.ssaSerial != 2 || r.jit.topDeopts != 0 || fcl.closureCode.jitRegRefused {
		t.Fatalf("f after its read went megamorphic: invalid %v, deopts %d, compiled %d times, deopts at a top %d", e.invalid, e.deopts, e.ssaSerial, r.jit.topDeopts)
	}
}

// A function's deoptimizations are bounded by its sites, not by a count of
// its own: sum's 24 reads each meet five shapes after the one it was
// compiled for, one phase at a time, and each new shape deoptimizes at most
// once, the read's cases widened by it -- a shape met while the code waits
// to be compiled again is learned without one -- past the 64
// deoptimizations after which the function had been refused for good, and
// no site more than for its shapes. The function is compiled again after
// each, and runs natively, valid, once its phases end. Its answers are the
// interpreter's.
func TestJITDeoptsBoundedBySites(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	runtime.GC()
	defer holdCollectorNow(t)()
	const sites, kinds = 24, 6
	var b strings.Builder
	for k := 0; k < sites*kinds; k++ {
		fmt.Fprintf(&b, "function C%d(){}; C%d.prototype.v = %d;\n", k, k, k)
	}
	b.WriteString("var objs = [")
	for j := 0; j < sites; j++ {
		fmt.Fprintf(&b, "new C%d(),", j*kinds)
	}
	b.WriteString("];\nfunction sum(n) { let t = 0; for (let i = 0; i < n; i++) t = (t * 3")
	for j := 0; j < sites; j++ {
		fmt.Fprintf(&b, " + objs[%d].v", j)
	}
	b.WriteString(") | 0; return t }\n")
	// A phase gives one read a shape it has not met, then runs.
	b.WriteString(`function phase(j, k) { objs[j] = new globalThis["C" + k](); let t = 0; for (let i = 0; i < 30; i++) t = (t + sum(40)) | 0; return t }`)
	want := newTestRuntime(t, Config{})
	t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	jitFewCallsForTest(r)
	if r.jitCallThreshold <= 1 {
		t.Skip("the runtime compiles eagerly (QJS_JIT_STRESS)")
	}
	for _, rt := range []*Runtime{want, r} {
		if _, err := rt.Run(compileForTest(t, b.String())); err != nil {
			t.Fatal(err)
		}
	}
	runPhase := func(src string) {
		t.Helper()
		wv, err := want.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		gv, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := r.strGo(gv.String()), want.strGo(wv.String()); got != want {
			t.Fatalf("%s: got %s, interpreter %s", src, got, want)
		}
	}
	for phase := 0; phase < sites*(kinds-1); phase++ {
		runPhase(fmt.Sprintf("''+phase(%d, %d)", phase%sites, phase%sites*kinds+1+phase/sites))
	}
	e := jitNativeForTest(t, r, "sum")
	guards := r.jit.guards
	for range 4 {
		runPhase("''+phase(0, 5)")
	}
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("sum")).value().Object()).closure
	if e.invalid || cl.closureCode.jitRegRefused || r.jit.guards != guards {
		t.Fatalf("sum after its phases: invalid %v, refused %v, guards failed since %d", e.invalid, cl.closureCode.jitRegRefused, r.jit.guards-guards)
	}
	t.Logf("%d deoptimizations at %d sites", e.deopts, len(e.siteDeopts))
	if e.deopts <= 64 || int(e.deopts) > sites*(kinds-1) {
		t.Errorf("deoptimized %d times for %d new shapes", e.deopts, sites*(kinds-1))
	}
	if len(e.siteDeopts) > sites || r.jit.topDeopts != 0 {
		t.Errorf("deoptimized at %d sites, %d at a site at its top", len(e.siteDeopts), r.jit.topDeopts)
	}
	for _, d := range e.siteDeopts {
		if d.n > kinds-1 {
			t.Errorf("site %d deoptimized %d times for %d shapes", d.at, d.n, kinds-1)
		}
	}
}

// A long invocation whose loop deoptimizes goes on in the interpreter, its
// code invalidated, and is compiled again once its back edges have spent
// the budget with its caches' feedback settled, entered at the loop's back
// edge by on-stack replacement, as V8's code optimized again is: g's
// receivers change at its thousandth iteration, and the rest of its
// twenty thousand run natively again, in the same invocation.
func TestJITDeoptTiersUpByOSR(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, run := jitTierRuntimeForTest(t, 1, jitTierSetup+`
		function g(n){let s=0;for(let i=0;i<n;i++){const o=i<1000?a:b;s=(s+o.x)|0}return s}`)
	// Its code compiled at the first call's check, entered at the second's
	// start: on-stack replacement is left to the long call (no
	// osrAtCompile).
	run(`g(10)`)
	run(`g(10)`)
	e := jitNativeForTest(t, r, "g")
	osrs, serial, learned := r.jit.osrs, e.ssaSerial, r.jit.osrLearned
	run(`g(20000)`)
	// Register code's compiles after an invalidation are counted in its
	// function's state (ssaSerial), as any compile again of it is; the
	// frame still in its loop has its function's code asked for and code
	// for that loop alone compiled (frameOnly), counted with the code for
	// loops (osrLearned).
	tieredUp := uint64(e.ssaSerial-serial) + r.jit.osrLearned - learned
	if e.deopts == 0 || e.invalid || tieredUp == 0 || r.jit.osrs == osrs || e.ssaStats.entries == 0 {
		t.Fatalf("g did not go on natively by on-stack replacement: deopts %d, invalid %v, tiered up %d, entered at loops %d", e.deopts, e.invalid, tieredUp, r.jit.osrs-osrs)
	}
	guards := r.jit.guards
	run(`g(20000)`)
	if r.jit.guards != guards || e.invalid {
		t.Fatalf("g compiled again by on-stack replacement deoptimized %d times", r.jit.guards-guards)
	}
}

// Every invocation the existing tiers run of a function whose code is
// invalid spends its budget, a frameless one too: plus, a pure body the
// call path answers without a frame (pureCall), called natively, not
// inlined (jitNoInlineForTest), compiled for its
// native caller, loop, and invalidated, is called by Go or by the
// handlers (jitIn) at each of loop's calls, and compiled again once four of
// those have spent its budget, as a frame of it would have been -- at the
// fourth's call of Go, or at the next call after the handlers' fourth;
// loop then calls it natively. Uncounted,
// it was never compiled again, each call made by Go -- as AWFY's CD's
// Vector2D.plus was, invalidated to inline its construction.
func TestJITFramelessCallsSpendTheBudget(t *testing.T) {
	// Serial: holds the collector off (holdCollectorNow).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// No collection meanwhile, which the budget is not about.
	runtime.GC()
	defer holdCollectorNow(t)()
	jitNoInlineForTest(t, "plus")
	r, run := jitTierRuntimeForTest(t, 4, `var m=(function(){
			function V(x){this.x=x}
			function plus(o){return new V(this.x+o.x)}
			V.prototype.plus=plus;
			return {V,plus};
		})(), V=m.V, plus=m.plus, one=new V(1);
		function loop(n){let v=new V(0);for(let i=0;i<n;i++)v=v.plus(one);return v.x}`)
	pcl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("plus")).value().Object()).closure
	if k := pcl.fn.RegCode().Leaf; k != bytecode.LeafPure {
		t.Fatalf("plus is no pure body: %v", k)
	}
	var pe *jitEntry
	for range 16 {
		run(`loop(100)`)
		if pe = jitEntryOfForTest(r, pcl); pe != nil && jitHasCodeOfForTest(r, pcl) && !pe.invalid {
			break
		}
	}
	jitNativeForTest(t, r, "loop")
	if pe == nil || !jitHasCodeOfForTest(r, pcl) || pe.invalid {
		t.Fatalf("plus has no valid code for its native caller: compiled %v", pe != nil && jitHasCodeOfForTest(r, pcl))
	}
	serial := pe.ssaSerial
	r.jitRegInvalidate(pcl, jitRegOfForTest(r, pcl), "test", jitTierSite{nil, -1, -1})
	run(`loop(3)`)
	if !pe.invalid || pe.ssaSerial != serial {
		t.Fatalf("plus compiled again after three calls: invalid %v, compiles %d", pe.invalid, pe.ssaSerial-serial)
	}
	// The fourth spends it: by Go's call, or by the handlers' (jitIn), whose
	// return leaves plus's next call to Go, which compiles it (jitEnters)
	// -- as for a caller the handlers run. Before jitIn kept a run's native
	// context, loop(1)'s call was Go's at each run (its first), which
	// compiled it at once.
	run(`loop(1)`)
	if pe.ssaSerial == serial {
		run(`loop(1)`)
	}
	if pe.invalid || pe.ssaSerial != serial+1 || jitLinkOfForTest(r, pcl).entry == 0 {
		t.Fatalf("plus not compiled again at its budget's end: invalid %v, compiles %d", pe.invalid, pe.ssaSerial-serial)
	}
	link := jitLinkOfForTest(r, pcl)
	in := link.in
	run(`loop(100)`)
	if link.in-in < 100 {
		t.Fatalf("loop called plus natively %d times of 100", link.in-in)
	}
}

// Code that learns at its exits what to be compiled again for is not
// invalidated, as V8 never invalidates code for feedback: it is the tier
// that learns it -- the interpreter's caches note no call's target -- and
// runs on, compiled again once it has spent a budget since it began to
// learn (jitRegLearnedDue): apply, compiled at its fourth call, learns at
// its calls of Go that its callback is inc, keeps its code, Go entering
// it, and is compiled again, inc inlined, at the first entry by which its
// work since it began to learn (jitRegSpent less tierBase) has reached the
// budget, and at none before, Go making no call of inc after. Its call is fed
// before the compile, by ev, whose with statement the JIT refuses and
// which native code so calls through Go: a call no run has made
// deoptimizes the code at its first arrival instead, the interpreter
// learning its function (TestJITUnfedCallDeoptimizes).
func TestJITLearnedCodeRunsOn(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, run := jitTierRuntimeForTest(t, 4, `function inc(x){return x+1}
		function ev(x){with({}){return x}}
		function apply(fn,n){let s=0;for(let i=0;i<n;i++)s=fn(s);return s}
		for(let i=0;i<8;i++)ev(0)`)
	// Compiled with no call of inc seen: register code's call caches note
	// their targets, which its first compile would inline (regCallSites),
	// so it is compiled at calls of ev, and learns inc at its calls of Go.
	// Counted at their returns (regTickRet): compiled at the call after
	// the fourth.
	warm, warmCalls := `apply(ev,1)`, 5
	for range warmCalls {
		run(warm)
	}
	e := jitNativeForTest(t, r, "apply")
	k := 0
	for ; k < 16 && !e.reoptPending(); k++ {
		run(`apply(inc,3)`)
	}
	if !e.reoptPending() || e.ssaSerial != 1 {
		countFatalf(t, "apply learned nothing to compile again for in %d calls: compiled %d times", k, e.ssaSerial)
	}
	// Calls of no turns: register code's native stretches spend its budget
	// by their turns too (jitRegStretchWork), as its back edges do in the
	// interpreter: what they spend is their length. Each call enters the
	// code from Go, which asks whether the work since apply began to learn
	// with that entry's has reached the budget.
	after := `apply(inc,0)`
	acl := jitGlobalClosure(r, "apply")
	for k = 0; k < 64 && e.ssaSerial == 1; k++ {
		if e.invalid || jitLinkOfForTest(r, acl).entry == 0 {
			countFatalf(t, "call %d after apply learned: its code invalidated", k)
		}
		ent := acl.closureCode.jitReg
		if ent == nil || !e.learning {
			countSkipf(t, "call %d after apply learned: no code learning (%v)", k, ent != nil)
		}
		spent := r.jitRegSpent(acl.reg, ent) + regWork(acl.reg) - e.tierBase
		run(after)
		if due := spent >= e.tierBudget; due != (e.ssaSerial == 2) {
			countFatalf(t, "call %d after apply learned: %d of its budget %d spent at its entry, compiled again %v", k, spent, e.tierBudget, e.ssaSerial == 2)
		}
	}
	if e.ssaSerial != 2 || e.invalid {
		countFatalf(t, "apply not compiled again for what it learned: compiled %d times, invalid %v", e.ssaSerial, e.invalid)
	}
	calls := r.jit.goCalls
	run(`apply(inc,100)`)
	if r.jit.goCalls != calls {
		countFatalf(t, "apply compiled again made %d calls of Go", r.jit.goCalls-calls)
	}

	// What it learns counts in the mark that delays the compile: a call
	// decided, as a cache's new shape does.
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("apply")).value().Object()).closure
	m := jitLearnedMark(cl, e)
	e.nativeCalls = append(e.nativeCalls, jitInline{pc: 0})
	if jitLearnedMark(cl, e) == m {
		countFatalf(t, "mark unchanged by a call learned")
	}
	e.nativeCalls = e.nativeCalls[:len(e.nativeCalls)-1]
}

// v8TierRuntimeForTest is a runtime with V8's budgets (jitInvocationsForCompile,
// jitInvocationsAfterICUpdate), and an interpreter beside it, as
// jitTierRuntimeForTest's.
func v8TierRuntimeForTest(t *testing.T, setup string) (*Runtime, func(src string)) {
	t.Helper()
	r, run := jitTierRuntimeForTest(t, jitInvocationsForCompile, setup)
	r.jitICThreshold = jitInvocationsAfterICUpdate
	if r.jitStress.threshold {
		t.Skip("the runtime compiles eagerly (QJS_JIT_STRESS)")
	}
	return r, run
}

// A function is compiled once the existing tiers have spent
// invocation_count_for_maglev invocations' worth of its budget, each its
// bytecode's length, as V8 tiers a function up to its first optimizing
// tier: k, whose caches meet one
// shape from its first call on, is compiled at its 400th call, not at its
// 399th. A change of its caches' state raises what is left to
// jitInvocationsAfterICUpdate invocations' worth, counted from the change
// (jitICChanged): g, the same, meeting a second shape at its 100th call,
// is compiled at its 600th, the 500 calls' worth counted from that call's
// run on. Neither has a loop, whose back edges would spend their budget too
// (jitRegEdgeWork).
func TestJITV8Budgets(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, run := v8TierRuntimeForTest(t, jitTierSetup+`
		function k(o){const p=[o];return p[0].x}
		function g(o){const p=[o];return p[0].x}`)
	fe := func(name string) *jitEntry {
		return jitEntryOfForTest(r, jitGlobalClosure(r, name))
	}
	code := func(name string) bool { return jitHasCodeOfForTest(r, jitGlobalClosure(r, name)) }
	for n := 1; n < jitInvocationsForCompile; n++ {
		run(`k(a)`)
		if code("k") {
			t.Fatalf("k compiled at call %d", n)
		}
	}
	// Register code counts an invocation at its return (regTickRet): a
	// budget spent by the last invocation's run compiles the function at
	// the call after it.
	late := 1
	run(`k(a)`)
	if code("k") {
		t.Fatalf("k compiled at call %d", jitInvocationsForCompile)
	}
	run(`k(a)`)
	if e := fe("k"); e == nil || !code("k") || e.ssaStats.entries == 0 {
		t.Fatalf("k not compiled at call %d", jitInvocationsForCompile+late)
	}

	// A change at call 100 raises the budget to 500 calls' worth counted
	// from that call's run: runs 100 to 599 spend it, compiled at 600.
	want := 100 + jitInvocationsAfterICUpdate
	for k := 1; k < want; k++ {
		o := "a"
		if k >= 100 && k&1 == 0 {
			o = "b"
		}
		run(`g(` + o + `)`)
		if code("g") {
			t.Fatalf("g compiled at call %d, its feedback changed at the 100th", k)
		}
	}
	run(`g(a)`)
	if !code("g") {
		t.Fatalf("g not compiled at call %d", want)
	}
	guards := r.jit.guards
	run(`[g(a),g(b)].join()`)
	if r.jit.guards != guards {
		t.Fatal("g, compiled for both shapes, deoptimized")
	}
}

// A long-running loop is entered by on-stack replacement once its
// function's budget is spent while the loop still runs, as V8's
// MaybeOptimizeFrame has it, not after a fixed number of back-edge
// budgets: each full budget of back edges spends its count of them, each
// the loop's length (jitRegEdgeWork). h, long, with a short loop, has spent
// part of its budget after a run of a quarter of it, and is compiled and
// entered at its loop in its second run, a long one, its first call
// spending next to none of it.
func TestJITV8LoopTierUp(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var b strings.Builder
	b.WriteString(`function h(n){let s=0;for(let i=0;i<n;i++)s=(s+i)|0;`)
	for k := 0; k < 40; k++ {
		fmt.Fprintf(&b, "if(n===%d)s=(s+%d)|0;", -k-1, k)
	}
	b.WriteString(`return s}`)
	r, run := v8TierRuntimeForTest(t, b.String())
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("h")).value().Object()).closure
	var budget int64
	var turns int
	// Register code's back edges spend its budget each at its loop's
	// length, counted, not sampled (jitRegEdges): a quarter of it is
	// as many turns as take a quarter of it.
	c := r.regOf(cl)
	budget = jitRegBudget(r.jitCallThreshold, c)
	turns = int(budget / 4 / int64(jitRegLoopsForTest(c)[0]))
	run(fmt.Sprintf(`h(%d)`, turns))
	e := jitEntryOfForTest(r, cl)
	if jitHasCodeOfForTest(r, cl) {
		t.Fatalf("h compiled within a quarter of its budget")
	}
	if e == nil || !e.warming || e.tierBudget >= budget {
		t.Fatalf("h's loop spent none of its budget: %+v", e)
	}
	osrs := r.jit.osrs
	run(fmt.Sprintf(`h(%d)`, 8*turns))
	e = jitEntryOfForTest(r, cl)
	if e == nil || !jitHasCodeOfForTest(r, cl) || r.jit.osrs == osrs || e.starts != 0 {
		t.Fatalf("h's long loop was not entered by on-stack replacement: osrs %d, entry %+v", r.jit.osrs-osrs, jitHasCodeOfForTest(r, cl))
	}
}

// A loop's back edges spend its function's budget at the loop's own
// length (jitRegEdgeWork), not at the mean of its function's loops': k's short
// loop, run for half its budget at its length, is not compiled, where at
// the mean, which k's long loop makes many times as long, the budget would
// have been spent several times over; run for twice it, it is.
func TestJITLoopSpendsItsOwnLength(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, run := v8TierRuntimeForTest(t, `function k(n,m){let t=0;for(let j=0;j<m;j++){`+strings.Repeat(`t=(t*3+j)|0;`, 30)+`}for(let i=0;i<n;i++)t=(t+i)|0;return t}`)
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("k")).value().Object()).closure
	var short, mean int
	var budget int64
	// Register code's back edges count each at its own loop's length
	// (jitRegEdges): the long loop's against the short one's, where a
	// mean would have spent the budget at the long one's.
	c := r.regOf(cl)
	loops := jitRegLoopsForTest(c)
	short, mean = slices.Min(loops), slices.Max(loops)
	budget = jitRegBudget(r.jitCallThreshold, c)
	if mean < 8*short {
		t.Fatalf("k's loops: mean %d, short %d", mean, short)
	}
	edges := int(budget) / short / 2
	run(fmt.Sprintf(`k(%d,0)`, edges))
	if e := jitEntryOfForTest(r, cl); e == nil || jitHasCodeOfForTest(r, cl) || !e.warming {
		t.Fatalf("k compiled within half its budget at its short loop's length: %+v", jitHasCodeOfForTest(r, cl))
	}
	run(fmt.Sprintf(`k(%d,0)`, 4*edges))
	if !jitHasCodeOfForTest(r, cl) {
		t.Fatal("k not compiled at its short loop once its budget is spent")
	}
}

// A function past the 4,096 instructions the JIT had compiled is compiled
// as any other, where what its compile holds fits the JIT's budget
// (jitCompiles): zlib's bk, 5,039 instructions and called hundreds of
// times a run, had run in the interpreter. At the runtime's default budget
// too, which the estimate of a word a slot an instruction had kept long
// from.
func TestJITCompilesLongFunctions(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	src := `function long(n){let t=0;for(let i=0;i<n;i++){` + strings.Repeat(`t=(t*3+i)|0;`, 2100) + `}return t}`
	for _, budget := range []int64{32 << 20, 0} {
		r, run := jitTierRuntimeForTest(t, 2, src)
		r.jitMemoryLimit = budget
		cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("long")).value().Object()).closure
		if n := len(firstReg(cl.fn).rc.Code); n <= 4096 {
			t.Fatalf("long is %d instructions", n)
		}
		for range 4 {
			run(`long(3)`)
		}
		e := jitEntryOfForTest(r, cl)
		if compiles := jitCompiles(cl.fn, r.jitBudget()); !compiles || e == nil || !jitHasCodeOfForTest(r, cl) || e.ssaStats.entries == 0 {
			t.Fatalf("long (%d instructions) not run natively within %d bytes: %+v", len(firstReg(cl.fn).rc.Code), r.jitBudget(), jitHasCodeOfForTest(r, cl))
		}
	}
}

// A function warming up (jitRegWarmUp) that a native caller's call asks for
// goes on warming up, compiled once its own budget is spent, as V8 compiles
// a function -- it is one no caller inlines (jitRegLongWarming) -- and is
// not refused: g, a loop that defines an accessor of a computed key
// (define_getter_index), which its lowering for native callers refuses,
// has been called a few times, its budget far from spent, when its caller
// learns the call; it is compiled for Go to enter and its callers to call
// once its budget is spent -- not refused for native callers for good, its
// warming entry taken for a compile that had been tried. So AWFY's
// Richards' runTask, compiled first, had made every call of its tasks'
// functions by Go, at three and a half times the time.
func TestJITWarmingCalleeCompiledOnDemand(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, run := v8TierRuntimeForTest(t, `function id(v){return v} function g(x){'use strict';let s=0;for(let i=0;i<2;i++)s+=x;const o={get ['k'+x](){return 1}};return id(s)}`)
	for range 2 * jitInvocationsForFeedback {
		run(`g(1)`)
	}
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("g")).value().Object()).closure
	// Register code: its lowering for native callers (LowerRegInline)
	// refused, and its native caller's call of Go asks for its code
	// (jitRegNativeCallee).
	c := r.regOf(cl)
	if _, err := r.jitRegLower(cl, c.rc, jitLowerInline); err == nil {
		t.Fatal("g is lowered for native callers: no test of a refusal")
	}
	e := jitEntryOfForTest(r, cl)
	if e == nil || !e.warming || jitHasCodeOfForTest(r, cl) {
		t.Fatalf("g is not warming up: %+v", e)
	}
	r.jitRegNativeCallee(cl, c, nil, -1)
	if e = jitEntryOfForTest(r, cl); e == nil || jitHasCodeOfForTest(r, cl) || !e.warming || cl.closureCode.jitRegRefused {
		t.Fatalf("g, which no caller inlines, not warming up after its native caller's call: %+v, refused %v", e, cl.closureCode.jitRegRefused)
	}
	for i := 0; i < 4*jitInvocationsForCompile && !jitHasCodeOfForTest(r, cl); i++ {
		run(`g(1)`)
		r.jitRegNativeCallee(cl, c, nil, -1)
	}
	if e = jitEntryOfForTest(r, cl); e == nil || !jitHasCodeOfForTest(r, cl) || cl.closureCode.jitRegRefused || cl.closureCode.jitReg == nil {
		t.Fatalf("g not compiled once its budget was spent: %+v", jitHasCodeOfForTest(r, cl))
	}
}

// jitRareCallForTest has h make call, of i, once in twenty-five of its
// calls: less often than jitInliningFrequency.
func jitRareCallForTest(call string) string {
	return `var q=0;function h(n,k){let t=0;for(let i=0;i<n;i++){t=(t+i)|0;if(k&&(++q%25===0))t=(t+` + call + `)|0}return t}`
}

// A callee too long to inline (ssa.MaxInline) that its native caller calls
// seldom warms up as any function does, and is compiled once it has spent
// its own budget -- not at its native caller's first call of it, nor when
// that caller is compiled: it would not be inlined in V8 either
// (jitRegCalledOften), and Mandreel's per-frame functions, __udivmoddi4's
// 1,233 instructions among them, had been compiled so. g, called by h's code
// once in twenty-five of h's calls, is compiled at about its own 400th call,
// and is called natively by h from then on. Meanwhile h's call waits for it,
// decided no more at each of g's calls (jitCallWaiting).
func TestJITLongCalleeWarmsUp(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, run := v8TierRuntimeForTest(t, `function g(x){`+strings.Repeat(`x=(x*3+1)|0;`, jitLongRepeatsForTest(600))+`return x}`+jitRareCallForTest(`g(i)`))
	g := r.objFn(r.objGetOwn(r.global, r.atoms.intern("g")).value().Object()).closure
	h := r.objFn(r.objGetOwn(r.global, r.atoms.intern("h")).value().Object()).closure
	if n := jitInlineSizeForTest(r, g); n <= ssa.MaxInline {
		t.Fatalf("g is %d bytes, small enough to inline", n)
	}
	for range jitInvocationsForCompile {
		run(`h(4,0)`)
	}
	if !jitHasCodeOfForTest(r, h) {
		t.Fatal("h has no code")
	}
	for i := range 25 * (jitInvocationsForCompile - 8) {
		run(`h(1,1)`)
		if jitHasCodeOfForTest(r, g) {
			t.Fatalf("g compiled at its %d. call", (i+1)/25)
		}
	}
	for range 25 * jitInvocationsForCompile {
		run(`h(1,1)`)
	}
	e := jitEntryOfForTest(r, g)
	if e == nil || !jitHasCodeOfForTest(r, g) {
		t.Fatalf("g not compiled once warm: %+v", e)
	}
	link := jitLinkOfForTest(r, g)
	in := link.in
	run(`h(250,1)`)
	if link.in-in < 10 {
		t.Fatalf("h's code called g natively %d times of 10", link.in-in)
	}
}

// A callee too long to inline that its native caller calls often is
// compiled for it once it has been invoked jitInliningFrequency hundredths
// as often as the caller, as V8 would inline it, well before its own
// budget is spent: g, called at each of h's calls once h is compiled, is
// compiled by its 100th, and h calls it natively. One past what a
// function inlines in all (ssa.MaxInlineTotal), which V8 would not inline,
// waits for its budget however often it is called: big. The calls are
// counted as invocations of their caller, not by the work of its loop's
// back edges, which a long loop's would make look seldom: w's loop, run
// once, calls g at every tenth of its iterations, which is compiled when w
// is, before its own budget is spent. Octane's Richards had run
// HandlerTask.run, called 0.37 times a call of its caller, in the
// interpreter for 750 calls.
func TestJITFrequentLongCalleeCompiledForCaller(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	body := func(n int) string { return strings.Repeat(`x=(x*3+1)|0;`, n) }
	r, run := v8TierRuntimeForTest(t, `function g(x){`+body(jitLongRepeatsForTest(600))+`return x}
		function big(x){`+body(jitLongRepeatsForTest(1350))+`return x}
		function h(n,k){let t=0;for(let i=0;i<n;i++){t=(t+i)|0;if(k===1)t=(t+g(i))|0;if(k===2)t=(t+big(i))|0}return t}`)
	closure := func(name string) *closure {
		return r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure
	}
	g, big, h := closure("g"), closure("big"), closure("h")
	if n := jitInlineSizeForTest(r, g); n <= ssa.MaxInline || n > ssa.MaxInlineTotal || jitInlineSizeForTest(r, big) <= ssa.MaxInlineTotal {
		t.Fatalf("g is %d bytes, big %d", n, jitInlineSizeForTest(r, big))
	}
	for range jitInvocationsForCompile {
		run(`h(4,0)`)
	}
	if !jitHasCodeOfForTest(r, h) {
		countFatalf(t, "h has no code")
	}
	calls := 0
	for ; calls < jitInvocationsForCompile/4; calls++ {
		if jitHasCodeOfForTest(r, g) {
			break
		}
		run(`h(1,1)`)
	}
	if calls < jitInvocationsForFeedback || calls >= jitInvocationsForCompile/4 {
		countFatalf(t, "g compiled at its %d. call", calls)
	}
	// h's code is compiled again for the call once it has spent a budget
	// (jitRegLearnedDue).
	for range 2 * jitInvocationsForCompile {
		run(`h(1,1)`)
	}
	gl := jitLinkOfForTest(r, g)
	in := gl.in
	run(`h(100,1)`)
	if he := jitEntryOfForTest(r, h); !slices.ContainsFunc(he.nativeCalls, func(x jitInline) bool { return x.cl.is(g) }) || gl.in-in < 100 {
		countSkipf(t, "h's code called g natively %d times of 100", gl.in-in)
	}
	rb, runb := v8TierRuntimeForTest(t, `function big(x){`+body(jitLongRepeatsForTest(1350))+`return x}
		function h(n,k){let t=0;for(let i=0;i<n;i++){t=(t+i)|0;if(k)t=(t+big(i))|0}return t}`)
	big = rb.objFn(rb.objGetOwn(rb.global, rb.atoms.intern("big")).value().Object()).closure
	for range jitInvocationsForCompile {
		runb(`h(4,0)`)
	}
	for i := range jitInvocationsForCompile / 2 {
		runb(`h(1,1)`)
		if jitHasCodeOfForTest(rb, big) {
			countFatalf(t, "big compiled at its %d. call", i+1)
		}
	}
	r2, run2 := v8TierRuntimeForTest(t, `function g(x){`+body(jitLongRepeatsForTest(600))+`return x}
		function w(n){let t=0;for(let i=0;i<n;i++){t=(t*3+i)|0;if(i%10===0)t=(t+g(i))|0}return t}`)
	g2 := r2.objFn(r2.objGetOwn(r2.global, r2.atoms.intern("g")).value().Object()).closure
	run2(fmt.Sprintf(`w(%d)`, 64*backEdgeCheckInterval))
	e := jitEntryOfForTest(r2, g2)
	invoked := int64(0)
	if e != nil {
		// Register code's runs while it had no code (jitRegInvoked).
		invoked = jitRegInvoked(g2, e)
	}
	if e == nil || !jitHasCodeOfForTest(r2, g2) || invoked >= jitInvocationsForCompile || jitLinkOfForTest(r2, g2).in == 0 {
		countFatalf(t, "g, called at every tenth iteration of w's loop, not compiled for w: %+v", e)
	}
}

// A long callee native callers may not call through its link -- an arrow
// that reads this, its link's frame none of its own -- whose calls Go makes
// for its native caller meanwhile, warms up so too, called seldom: its
// calls Go makes spend its budget, those the interpreter answers without
// a frame as well, and the call is decided once it
// is compiled, not settled as Go's while it warms up.
func TestJITLongArrowCalleeWarmsUp(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, run := v8TierRuntimeForTest(t, `function C(){this.v=1;this.f=(x)=>{`+strings.Repeat(`x=(x*3+1)|0;`, jitLongRepeatsForTest(600))+`return (x+this.v)|0}}
		var c=new C();`+jitRareCallForTest(`c.f(i)`))
	f := r.objFn(r.objGetOwn(r.objGetOwn(r.global, r.atoms.intern("c")).value().Object(), r.atoms.intern("f")).value().Object()).closure
	h := r.objFn(r.objGetOwn(r.global, r.atoms.intern("h")).value().Object()).closure
	// Register code: an arrow that reads this is no function native
	// callers call through its link with no code (jitRegTarget).
	if n := jitInlineSizeForTest(r, f); n <= ssa.MaxInline {
		t.Fatalf("f is %d bytes, small enough to inline", n)
	}
	for range jitInvocationsForCompile {
		run(`h(4,0)`)
	}
	if !jitHasCodeOfForTest(r, h) {
		t.Fatal("h has no code")
	}
	for i := range 25 * (jitInvocationsForCompile - 8) {
		run(`h(1,1)`)
		if jitHasCodeOfForTest(r, f) {
			t.Fatalf("f compiled at its %d. call", (i+1)/25)
		}
	}
	// Its caches' feedback changes in its first calls, which raises what
	// is left of its budget (jitRegWarmUp).
	for range 50 * jitInvocationsForCompile {
		run(`h(1,1)`)
	}
	e := jitEntryOfForTest(r, f)
	if e == nil || !jitHasCodeOfForTest(r, f) {
		t.Fatalf("f not compiled once warm: %+v", e)
	}
	if he := jitEntryOfForTest(r, h); !slices.ContainsFunc(he.nativeCalls, func(x jitInline) bool { return x.cl.is(f) }) {
		t.Fatalf("h does not call f natively: %+v", he.nativeCalls)
	}
}

// Code Go does not enter at its start for its short stretches (entrySlow)
// is still entered by on-stack replacement at a loop that has run a full
// budget of back edges in the existing tiers, as V8's code is: the
// judgement is of the calls Go enters it at, short ones, and a long
// invocation, whose loop proves it long, goes on natively. sum, judged
// slow, runs a call of a million iterations natively from its loop.
// DeltaBlue's forEach, judged slow on its many short calls, had run its
// plan's, thousands of constraints long, in the interpreter.
func TestJITSlowCodeEnteredByOSR(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, run := jitTierRuntimeForTest(t, 1, `function sum(n){let s=0;for(let i=0;i<n;i++)s=(s+i)|0;return s}`)
	// Its code compiled at the first call's check, entered at the second's
	// start: on-stack replacement is left to the long call (no
	// osrAtCompile).
	run(`sum(10)`)
	run(`sum(10)`)
	e := jitNativeForTest(t, r, "sum")
	e.entrySlow = true
	r.jitBridgeWordsForTest()
	starts, osrs, entries := e.starts, r.jit.osrs, e.ssaStats.entries
	run(`sum(3)`)
	if e.starts != starts || r.jit.osrs != osrs {
		countFatalf(t, "Go entered sum, judged slow, at a short call")
	}
	run(`sum(1000000)`)
	if r.jit.osrs == osrs || e.ssaStats.entries == entries {
		countFatalf(t, "sum's long loop was not entered by on-stack replacement: %d tries at loops, %d native entries", r.jit.osrs-osrs, e.ssaStats.entries-entries)
	}
}

// test262's buildString, under V8's budgets: codePoints.length = 0, at a
// megamorphic site, between the chunks it appends to result. A write
// there that Go made on the store's miss path, which native code's
// analyses took for no call, gave a wrong string, and crashed. Each answer
// is the interpreter's.
func TestJITMegamorphicWriteKeeps(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		function buildString(args) {
			const loneCodePoints = args.loneCodePoints
			const ranges = args.ranges
			const CHUNK_SIZE = 10000
			let result = String.fromCodePoint.apply(null, loneCodePoints)
			for (let i = 0; i < ranges.length; i++) {
				let range = ranges[i]
				let start = range[0]
				let end = range[1]
				let codePoints = []
				for (let length = 0, codePoint = start; codePoint <= end; codePoint++) {
					codePoints[length++] = codePoint
					if (length === CHUNK_SIZE) {
						result += String.fromCodePoint.apply(null, codePoints)
						codePoints.length = length = 0
					}
				}
				result += String.fromCodePoint.apply(null, codePoints)
			}
			return result
		}
		const s = buildString({ loneCodePoints: [], ranges: [[0xDC00, 0xDFFF], [0x80, 0xDBFF], [0xE000, 0x10FFFF]] })
		s.length + ':' + s.charCodeAt(s.length >> 1) + ':' + s.charCodeAt(s.length - 1)`
	want := newTestRuntime(t, Config{})
	t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
	wv, err := want.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	gv, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	if got, w := r.strGo(gv.String()), want.strGo(wv.String()); got != w {
		t.Fatalf("got %s, interpreter %s", got, w)
	}
}

// A megamorphic site's write that neither the receiver's own table nor the
// megamorphic cache has -- a property it adds, a shape it never met -- Go
// makes, called from native code (ssa.GoCall) on a branch of its own, which
// goes on after it, as V8's megamorphic stores call the runtime: mark, of objects of eight
// shapes, adding hit to some and writing it in others, never leaves its
// code, entered from Go and called natively alike; each answer, and each
// object, is the interpreter's. Each such write had left native code, the
// rest of the invocation in the interpreter: RayTrace's testIntersection,
// of best.hitCount, at a call in eleven.
func TestJITMegamorphicWritesByGo(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, run := jitTierRuntimeForTest(t, 1, `var shapes=[];
		for(let k=0;k<8;k++){const o={};for(let j=0;j<=k;j++)o['p'+j]=j;if(k&1)o.hit=0;shapes.push(o)}
		function mark(o,v){let s=0;for(let i=0;i<2;i++)s+=i;o.hit=v+s;return o}
		function each(n){let t=0;for(let i=0;i<n;i++){const o=Object.assign({},shapes[i&7]);t+=mark(o,i).hit}return t}`)
	for range 4 {
		run(`each(64)`)
	}
	e := jitNativeForTest(t, r, "mark")
	// mark's write met the eight shapes in the interpreter before its
	// first compile, more than its cases hold: megamorphic from that
	// compile (jitCacheMegamorphic). The register form inlines mark in
	// each, its write's misses calls of Go there too (jitRegPlainSet's
	// inlined callee).
	p := r.objFn(r.objGetOwn(r.global, r.atoms.intern("mark")).value().Object()).closure
	if !jitSiteMegamorphicForTest(t, r, p, e, bytecode.OpSetProp, bytecode.RSetProp, bytecode.RAddProp, bytecode.RAddPropI) {
		t.Fatal("mark's write is not megamorphic: no test of its misses")
	}
	ee := jitNativeForTest(t, r, "each")
	goCalls := func() uint64 {
		return e.ssaStats.goCalls + e.ssaStats.nestedGoCalls + ee.ssaStats.goCalls + ee.ssaStats.nestedGoCalls
	}
	hosts, ehosts, interpreted, calls := e.ssaStats.hosts, ee.ssaStats.hosts, r.jit.interpreted, goCalls()
	run(`each(400)`)
	run(`JSON.stringify(shapes.map(o=>mark(Object.assign({},o),1)))`)
	if n := e.ssaStats.hosts - hosts + ee.ssaStats.hosts - ehosts; n != 0 {
		t.Errorf("mark, or each calling it, left native code %d times", n)
	}
	if goCalls() == calls {
		t.Error("mark's write made no call of Go: no test of its misses")
	}
	if n := r.jit.interpreted - interpreted; n != 0 {
		t.Errorf("the interpreter finished %d invocations", n)
	}
}

// A megamorphic site's read that neither the receiver's own table nor the
// megamorphic cache has -- a shape it never met, a property up a chain, a
// getter -- Go makes, called from native code (ssa.GoCall) on a branch of
// its own, and the code goes on with its value, as V8's megamorphic loads
// call the runtime: look, of objects of a dozen shapes, some too large to
// search, some with the property their own, some their prototype's, data
// or a getter, and some with none, never leaves its code, entered from Go
// and called natively alike, and each answer is the interpreter's. Each
// such read had left native code, the rest of the invocation in the
// interpreter: Typescript's at typescript-compiler.js:1607, nearly four
// thousand times in five runs.
func TestJITMegamorphicReadsByGo(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// each copies six of the shapes -- four whose hit is data, their own or
	// their prototype's (k 0, 1, 4, 7), two whose hit is the getter (k 2,
	// 5), none without a hit -- more than the interpreter's cache holds,
	// so that look's read is megamorphic, and no more of either kind than
	// a site's cases hold (jitPropertyCases), with no receiver that has no
	// hit: whenever look's code is compiled, before or after its cache gave
	// up, nothing each gives it can teach its site megamorphic.
	r, run := jitTierRuntimeForTest(t, 1, `var data={hit:7}, getter={get hit(){return this.p0+100}}, shapes=[], pick=[0,1,4,7,2,5];
		for(let k=0;k<12;k++){const o=Object.create(k%3==1?data:k%3==2?getter:Object.prototype);
			for(let j=0;j<=k;j++)o['p'+j]=j;if(k%4==0)o.hit=k;shapes.push(o)}
		function look(o){let s=0;for(let i=0;i<2;i++)s+=i;const h=o.hit;return (h===undefined?-1:h)+s}
		function each(n){let t=0;for(let i=0;i<n;i++){const s=shapes[pick[i%6]],o=Object.create(Object.getPrototypeOf(s));Object.assign(o,s);t+=look(o)}return t}`)
	for range 4 {
		run(`each(96)`)
	}
	e := jitNativeForTest(t, r, "look")
	p := r.objFn(r.objGetOwn(r.global, r.atoms.intern("look")).value().Object()).closure
	if !jitSiteMegamorphicForTest(t, r, p, e, bytecode.OpGetProp, bytecode.RGetProp) {
		t.Fatal("look's read is not megamorphic: no test of its misses")
	}
	ee := jitNativeForTest(t, r, "each")
	hosts, ehosts := e.ssaStats.hosts, ee.ssaStats.hosts
	guards, eguards, deopts, edeopts := e.ssaStats.guards, ee.ssaStats.guards, e.deopts, ee.deopts
	run(`each(600)`)
	// The test's premise: before the last run, look's site has not learned
	// it is megamorphic.
	pc := jitReadPCForTest(t, p)
	if ps := jitPolyAt(e.poly, pc); ps != nil && ps.mega {
		t.Fatal("look's site learned megamorphic before the last run: no test of what the last run teaches")
	}
	code, asks := p.closureCode.jitReg, e.reoptAsks
	var learned uint64
	r.jitTest.tierHook = func(ev JITTierEvent) {
		if ev.Func.Name == "look" && !ev.Deopt && ev.Reason == "learned" {
			learned++
		}
	}
	run(`JSON.stringify(shapes.map(o=>look(o)))`)
	r.jitTest.tierHook = nil
	// The last run's receivers, the shapes themselves rather than copies,
	// take look's getter cases past what its site holds: the read Go makes
	// of shapes[2] and shapes[5] adds a case each, two asks for look to be
	// compiled again, which fill the site's cases with the copies' two, and
	// that of shapes[11] one past them, which makes the site megamorphic
	// (jitAddAccessorCase), a third. A call of Go leaves for the compile
	// they ask for once it is due (jitRegCompileDueNow), as every call of
	// Go does: each leave is followed by look's compile for what it
	// learned, at most one for each ask. Those asks, those leaves, and the
	// code compiled again are the test's; any other leave is not. The asks
	// had never been acted on: look, which only native code called there,
	// kept the cases it had outgrown.
	if n := e.reoptAsks - asks; n != 3 {
		t.Errorf("look was asked to be compiled again %d times in the last run, want 3", n)
	}
	if n := e.ssaStats.hosts - hosts + ee.ssaStats.hosts - ehosts; n > learned || learned > 3 {
		t.Errorf("look, or each calling it, left native code %d times, compiled for what it learned %d times: want a leave for each compile, at most one for each of 3 asks", n, learned)
	}
	if c := p.closureCode.jitReg; c == nil || c == code {
		t.Errorf("look was not compiled again for what its read learned: code %p, before %p", c, code)
	}
	if ps := jitPolyAt(e.poly, pc); ps == nil || !ps.mega {
		t.Errorf("look's read did not learn its site megamorphic: %+v", ps)
	}
	// Look's and each's own guards and deoptimizations, not the runtime's
	// count of invocations the interpreter finished: that counts the
	// getter's too, whose own read of this.p0 meets, in the last run,
	// shapes[2]'s shape, which no copy each made has, and deoptimizes
	// there wherever its code is entered then. It had not been entered:
	// look's misses of the megamorphic cache, made by Go through look's
	// site cache, had filled that cache to its last fill, after which Go
	// read every getter's receiver by the runtime's cache and called the
	// getter generically, its code entered and judged slow -- and so left
	// to the interpreter in the last run. A miss fills no site cache now
	// (jitMegaMissMade), the getter is called by the site cache's entry,
	// and its code meets the new shape.
	if n := e.ssaStats.guards - guards + ee.ssaStats.guards - eguards; n != 0 {
		t.Errorf("look, or each calling it, failed a guard %d times", n)
	}
	if n := e.deopts - deopts + ee.deopts - edeopts; n != 0 {
		t.Errorf("look, or each calling it, was deoptimized %d times", n)
	}
}

// jitLastInlinesForTest has the last compile of a function named name
// record the closures it inlines (ssa.Func's Inlined) in *into: a
// process-wide hook, which also keeps compiles out of the background, so
// that a test using it is never parallel.
func jitLastInlinesForTest(t *testing.T, name string, into *[]uintptr) {
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			if fn.Name == name {
				*into = slices.Clone(f.Inlined)
			}
		}
	})
}

// megaGetterSrc has drive call look at each of twelve receivers, three of
// whose prototypes hold a getter of hit, look's read megamorphic; fail
// reads hit of a receiver whose getter throws.
const megaGetterSrc = `var data={hit:7}, getter={get hit(){if(this.p0===-1)throw new Error('hit of '+this.p1);return this.p0+this.p1+100}}, shapes=[];
					for(let k=0;k<12;k++){const o=Object.create(k%3==1?data:k%3==2?getter:Object.prototype);
						for(let j=0;j<=k;j++)o['p'+j]=j*k;if(k%4==0)o.hit=k;shapes.push(o)}
					var bad=Object.create(getter);bad.p0=-1;bad.p1=9;for(let j=2;j<12;j++)bad['p'+j]=j
					function look(o){const h=o.hit;return h===undefined?-1:h}
					function drive(n){let t=0;for(let i=0;i<n;i++)t+=look(shapes[i%12]);return t}
					function fail(){try{return look(bad)}catch(e){return e.message+'|'+e.stack.split(String.fromCharCode(10)).slice(0,3).join('|')}}`

// A callee whose read at a megamorphic site has met a getter on its
// receivers' prototypes is not inlined (jitMegaGetter): inlined, the read
// would have no frame for Go to call the getter on, and would leave native
// code at every receiver of the getter. drive does not inline look, by
// the Go table and the native handlers, marking and not, and the answers
// -- the getter's this, and the exception one receiver's getter throws,
// with its stack -- are the interpreter's.
func TestJITMegamorphicGetterNotInlined(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, native := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("native=%v/marking=%v", native, marking), func(t *testing.T) {
				nativeForTest(t, native)
				if marking {
					jitMarkingForTest(t)
				}
				var inlined []uintptr
				jitLastInlinesForTest(t, "drive", &inlined)
				r, run := jitTierRuntimeForTest(t, 1, megaGetterSrc)
				for range 4 {
					run(`drive(96)`)
				}
				look := jitGlobalClosureForTest(r, "look")
				if !jitSiteMegamorphicForTest(t, r, look, r.jit.regLearnedOf(r.jitRegKeyOf(look)), bytecode.OpGetProp, bytecode.RGetProp) {
					t.Fatal("look's read is not megamorphic: no test of its rule")
				}
				jitNativeForTest(t, r, "drive")
				if slices.Contains(inlined, uintptr(unsafe.Pointer(look))) {
					t.Fatal("drive inlines look, whose megamorphic read meets a getter")
				}
				run(`drive(120)`)
				run(`fail()`)
			})
		}
	}
}

// A megamorphic site's read whose receivers' prototypes hold a getter is
// compiled as the site's other reads are -- the receiver's own table, the
// megamorphic cache, and Go's read from native code on a branch of its own
// (ssa's megamorphicByGo) -- and Go calls the getter there, with the
// receiver its this; the function is not inlined (jitMegaGetter), so that
// its code, called natively, has the frame Go calls the getter on.
// Compiled for the getter and the shapes it was found for, every other
// receiver had left look's own code, two entries in three; inlined, every
// receiver of the getter left. drive calls look at each of twelve
// receivers, three of whose prototypes hold the getter: by the Go table
// and the native handlers, marking and not, neither function leaves native
// code, look's code runs as drive's native callee and calls Go for the
// getter, and the answers -- the getter's this, and the exception one
// receiver's getter throws, with its stack -- are the interpreter's.
func TestJITMegamorphicAccessorReadsByGo(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, native := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("native=%v/marking=%v", native, marking), func(t *testing.T) {
				nativeForTest(t, native)
				if marking {
					jitMarkingForTest(t)
				}
				var inlined []uintptr
				jitLastInlinesForTest(t, "drive", &inlined)
				r, run := jitTierRuntimeForTest(t, 1, megaGetterSrc)
				for range 4 {
					run(`drive(96)`)
				}
				look := jitGlobalClosureForTest(r, "look")
				if !jitSiteMegamorphicForTest(t, r, look, r.jit.regLearnedOf(r.jitRegKeyOf(look)), bytecode.OpGetProp, bytecode.RGetProp) {
					t.Fatal("look's read is not megamorphic: no test of its misses")
				}
				if slices.Contains(inlined, uintptr(unsafe.Pointer(look))) {
					t.Fatal("drive inlines look, whose megamorphic read meets a getter")
				}
				// look runs only as drive's native callee: its code is entered
				// by no call from Go (jitNativeForTest's entries).
				el, ed := jitRegLifeForTest(r, "look"), jitNativeForTest(t, r, "drive")
				if el == nil {
					t.Fatal("look was never compiled")
				}
				lh, lg, lc, lw := el.ssaStats.hosts, el.ssaStats.guards, el.ssaStats.calleeGoCalls, el.ssaStats.calleeWork
				dh, dg, interpreted := ed.ssaStats.hosts, ed.ssaStats.guards, r.jit.interpreted
				run(`drive(120)`)
				if n := el.ssaStats.hosts - lh + el.ssaStats.guards - lg + ed.ssaStats.hosts - dh + ed.ssaStats.guards - dg; n != 0 {
					t.Errorf("look or drive left native code %d times", n)
				}
				if n := r.jit.interpreted - interpreted; n != 0 {
					t.Errorf("the interpreter finished %d invocations", n)
				}
				// A getter that throws: the exception leaves at the call, Go
				// finishing it (goPending), its message and stack the
				// interpreter's.
				run(`fail()`)
				if el.ssaStats.calleeWork == lw {
					t.Error("look's code never ran as drive's native callee")
				}
				if el.ssaStats.calleeGoCalls == lc {
					t.Error("look's code called Go for no getter")
				}
			})
		}
	}
}

// A megamorphic site's read in an inlined callee is Go's at its miss too
// (ssa's megamorphic read), where it needs no frame (jitPlainRead): a data
// property its receiver or a prototype has, or none -- which had left
// native code at every such miss, the interpreter finishing the caller's
// invocation. look, inlined in drive, reads hit of 3,000 objects of as
// many shapes, over three prototypes, some with hit of their own, more
// than the megamorphic cache holds, so that its misses go on: by the Go
// table and the native handlers, marking and not, drive never leaves,
// each answer the interpreter's.
func TestJITMegamorphicInlinedReadsByGo(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, native := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("native=%v/marking=%v", native, marking), func(t *testing.T) {
				nativeForTest(t, native)
				if marking {
					jitMarkingForTest(t)
				}
				var inlined []uintptr
				jitLastInlinesForTest(t, "drive", &inlined)
				// The interpreter runs look first, its cache giving up.
				r, run := jitTierRuntimeForTest(t, 200, `var a={hit:7}, b={hit:'b'}, objs=[];
					for(let k=0;k<3000;k++){const o=Object.create(k%3==1?a:k%3==2?b:Object.prototype);
						o['q'+k]=k;for(let j=0;j<10;j++)o['p'+j]=j;if(k%4==0)o.hit=k;objs.push(o)}
					function look(o){return o.hit}
					function drive(n){let t=0,s='';for(let i=0;i<n;i++){const h=look(objs[i%3000]);if(typeof h=='number')t+=h;else s+=h}return t+s.length}`)
				for range 4 {
					run(`drive(3000)`)
				}
				look := jitGlobalClosureForTest(r, "look")
				if !jitSiteMegamorphicForTest(t, r, look, r.jit.regLearnedOf(r.jitRegKeyOf(look)), bytecode.OpGetProp, bytecode.RGetProp) {
					t.Fatal("look's read is not megamorphic: no test of its misses")
				}
				if !slices.Contains(inlined, uintptr(unsafe.Pointer(look))) {
					t.Fatal("drive does not inline look")
				}
				ed := jitNativeForTest(t, r, "drive")
				dh, dg, interpreted := ed.ssaStats.hosts, ed.ssaStats.guards, r.jit.interpreted
				run(`drive(6000)`)
				if n := ed.ssaStats.hosts - dh + ed.ssaStats.guards - dg; n != 0 {
					t.Errorf("drive left native code %d times", n)
				}
				if n := r.jit.interpreted - interpreted; n != 0 {
					t.Errorf("the interpreter finished %d invocations", n)
				}
			})
		}
	}
}

// A megamorphic site's method read whose miss Go makes (ssa.GoCall) leaves
// the site's cache as the interpreter reads a method (get_prop_this, by
// cachedProp, whose entries are data): a getter's read of the method there
// had filled the cache as a property read's (cachedGet), its entry the
// getter's, which the interpreter then took for the method itself -- the
// getter's pair, an object no call could make: Intl's format, a getter of
// the bound function, read and called by test262's NumberFormat tests.
func TestJITMegamorphicMethodReadsByGo(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, run := jitTierRuntimeForTest(t, 1, `var own={}, getter={get m(){return function(k){return this.p0+k+100}}}, shapes=[];
		own.m=function(k){return this.p0+k};
		for(let k=0;k<12;k++){const o=Object.create(k%2?getter:own);for(let j=0;j<=k;j++)o['p'+j]=j;shapes.push(o)}
		function call(o){let s=0;for(let i=0;i<2;i++)s+=i;return o.m(s)}
		function each(n){let t=0;for(let i=0;i<n;i++)t+=call(shapes[i%12]);return t}`)
	for range 4 {
		run(`each(96)`)
	}
	e := jitNativeForTest(t, r, "call")
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("call")).value().Object()).closure
	if !jitSiteMegamorphicForTest(t, r, cl, e, bytecode.OpGetPropThis, bytecode.RGetMethod, bytecode.RGetMethodW) && !jitReadCompiledMegamorphicForTest(t, r, cl) {
		t.Fatal("call's method read is not megamorphic: no test of its misses")
	}
	run(`each(600)`)
	// What the site's cache answers for each receiver is what a read finds.
	site, name := jitMethodSiteForTest(t, r, cl)
	shapes := r.objGetOwn(r.global, r.atoms.intern("shapes")).value().Object()
	for i, s := range r.objElems(shapes) {
		got, ok := r.cachedProp(&cl.ic[site], s.Object(), name)
		want, err := r.getValueProp(s, name)
		if err != nil {
			t.Fatal(err)
		}
		if ok && !got.sameBits(want) {
			t.Errorf("shape %d: the cache of call's method read answers other than a read", i)
		}
	}
	run(`JSON.stringify(shapes.map(o=>call(o)))`)
}

// An inlined callee's array and object literals are made natively, from
// pools the code inlining it keeps (jitFeedback's Literal), as its own
// are: reset, inlined into each, makes an empty array and an empty object
// at every call, and each, native, leaves only for the pools to be filled
// again. Inlined, they had been Go's, at every one:
// Typescript's errorSink = [] and commentStack = [], fourteen thousand
// times in five runs. Each answer is the interpreter's.
func TestJITInlinedLiterals(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	runtime.GC()
	defer holdCollectorNow(t)()
	r, run := jitTierRuntimeForTest(t, 1, `function Sink(){this.errors=[];this.box={}}
		Sink.prototype.reset=function(){this.errors=[];this.box={};return this.errors};
		var s=new Sink;
		function warm(n){let t=0;for(let i=0;i<n;i++)t+=s.reset().length;return t}
		function each(n){let t=0;for(let i=0;i<n;i++){const a=s.reset();a.push(i);s.box.v=i;t=(t+a.length+s.errors.length+s.box.v)|0}return t}`)
	for range 4 {
		run(`warm(64)`)
		run(`each(64)`)
	}
	e := jitNativeForTest(t, r, "each")
	reset := r.objFn(r.objGetOwn(r.objProto(r.objGetOwn(r.global, r.atoms.intern("s")).value().Object()), r.atoms.intern("reset")).value().Object()).closure
	// The closures register code inlines are its keep's (jitRegEntry's
	// keep, jitRegFeedback's Inline).
	inlined := jitRegOfForTest(r, jitGlobalClosure(r, "each")).keep.inlined
	if !slices.Contains(inlined, reset) {
		t.Fatal("each does not inline reset: no test of an inlined callee's literals")
	}
	hosts := e.ssaStats.hosts
	run(`each(600)`)
	if n := e.ssaStats.hosts - hosts; n > 2*600/abi.PoolCapacity+4 {
		t.Errorf("each left native code %d times", n)
	}
}

// An element's store takes a property's value as it is: the read stays
// tagged and native whatever it finds -- a string, null, undefined, a
// boolean, a number or an object -- where read for a number it had
// speculated on one and left native code at every other value. With the
// collector idle and marking; each answer the interpreter's.
func TestJITPropertyStoredAsElement(t *testing.T) {
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			r, run := jitTierRuntimeForTest(t, 8, `
				var o = { x: "5" }, a = [0, 0, 0, 0];
				function store(o, a) {
					for (let i = 0; i < 4; i++) a[i] = o.x;
					return a[0] === o.x && a[3] === o.x;
				}`)
			for range 32 {
				run(`store(o, a)`)
			}
			e := jitNativeForTest(t, r, "store")
			if e.deopts != 0 {
				t.Fatalf("the store deoptimized %d times", e.deopts)
			}
			for _, value := range []string{`"7"`, `null`, `undefined`, `true`, `42`, `{valueOf(){throw new RangeError("coerce")}}`} {
				run(`(o.x = ` + value + `, store(o, a))`)
				if e.deopts != 0 {
					t.Fatalf("storing %s deoptimized %d times", value, e.deopts)
				}
			}
		})
	}
}

// A request made in an inner loop and a first raise in its outer loop need
// not mean either loop will run again. A call still gets the function's
// code at once, and a second raise still gets the frame's code.
func TestJITOSRRequestChangesLoop(t *testing.T) {
	t.Parallel()
	for _, call := range []bool{true, false} {
		r, run := v8TierRuntimeForTest(t, `function grid(n) {
			let s = 0
			for (let i = 0; i < n; i++)
				for (let j = 0; j < n; j++) s += i+j
			return s
		}`)
		r.SetJITBackground(false)
		run("grid(3)")
		cl := jitGlobalClosure(r, "grid")
		c := cl.reg
		var headers []int
		for i := 0; i < len(c.rc.BackLive); i += 2 {
			q := int(c.rc.BackLive[i])
			headers = append(headers, q+1+int(regJumpOff(regAt(c.code, q))))
		}
		slices.Sort(headers)
		if len(headers) != 2 || regLoopDepth(c, headers[1]) != 1 {
			t.Fatalf("want nested loops, got %v", headers)
		}
		life := r.jitRegLifeOf(cl)
		r.jitFrameFn, r.jitFramePC = cl.fn, headers[1]
		if e := r.jitRegHot(cl, c, jitRegBudget(r.jitCallThreshold, c)); e != nil || !life.requested {
			t.Fatal("inner loop did not request code")
		}
		r.jitFramePC = headers[0]
		if e := r.jitRegHot(cl, c, r.jitRegOSRBudget(c)); e != nil || !life.requested || life.osrUrgency != 1 {
			t.Fatal("outer loop did not keep the request and its first raise")
		}
		if call {
			r.jitFrameFn = nil
		}
		e := r.jitRegHot(cl, c, r.jitRegOSRBudget(c))
		r.jitFrameFn = nil
		if e == nil || e.code == nil || e.frameOnly == call {
			t.Fatalf("wrong code after the loop changed (call %v)", call)
		}
		run("grid(4)")
	}
}

// Advancing to the next loop still gets code at the first raise.
func TestJITOSRRequestNextLoop(t *testing.T) {
	t.Parallel()
	r, run := v8TierRuntimeForTest(t, `function pair(n) {
		let s = 0
		for (let i = 0; i < n; i++) s += i
		for (let i = 0; i < n; i++) s -= i
		return s
	}`)
	r.SetJITBackground(false)
	run("pair(3)")
	cl := jitGlobalClosure(r, "pair")
	c := cl.reg
	if len(c.rc.BackLive) != 4 {
		t.Fatalf("want two back edges, got %v", c.rc.BackLive)
	}
	header := func(q int) int { return q + 1 + int(regJumpOff(regAt(c.code, q))) }
	r.jitFrameFn, r.jitFramePC = cl.fn, header(int(c.rc.BackLive[0]))
	if e := r.jitRegHot(cl, c, jitRegBudget(r.jitCallThreshold, c)); e != nil || !r.jitRegLifeOf(cl).requested {
		t.Fatal("first loop did not request code")
	}
	r.jitFramePC = header(int(c.rc.BackLive[2]))
	e := r.jitRegHot(cl, c, r.jitRegOSRBudget(c))
	r.jitFrameFn = nil
	if e == nil || e.code == nil || !e.frameOnly {
		t.Fatal("second loop did not get code at its first raise")
	}
	run("pair(4)")
}

// The test at each end of a traversal can check the receiver's
// tag for the first property in the loop. A primitive that passes
// the null test must still reach its property, on either edge.
func TestJITLoopReceiver(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitMarkingForTest(t)
	r, run := jitTierRuntimeWithForTest(t, 8, `
		const last = {next: null}, first = {next: last}
		function walk(o) {
			let x = o.first
			while (x != null) {
				const next = x.next
				if (next === null) x = null
				else x = next
			}
			return typeof x
		}
		function check(first) { return walk({first}) }
	`, func(rt *Runtime) {
		dda := rt.NewObject()
		rt.MarkHTMLDDA(dda)
		rt.objSetOwnRaw(rt.global, rt.atoms.intern("dda"), Obj(dda), propDefault)
	})
	r.SetJITBackground(false)
	for range 32 {
		run("check(first)")
	}
	if e := jitRegOfForTest(r, jitGlobalClosure(r, "walk")); e == nil || e.code == nil || e.frameOnly {
		t.Fatal("walk has no native entry")
	}
	run(`[check(dda), check({next: dda}), check(null), check(undefined),
		check({next: 0}), check(false), check("str"), check(first)].join()`)
}

// A store inside an old object must remember a young reference even
// after the same code has stored non-references with nearby tag bits.
func TestJITInlinePropertyPrefix(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitMarkingForTest(t)
	r, run := jitTierRuntimeForTest(t, 8, `
		const holder = { value: null }
		function put(o, x) { for (let i = 0; i < 8; i++) o.value = x }
	`)
	r.SetJITBackground(false)
	for range 24 {
		run("(put(holder, null), put(holder, { n: 1 }))")
	}
	if e := jitRegOfForTest(r, jitGlobalClosure(r, "put")); e == nil || e.code == nil || e.frameOnly {
		t.Fatal("put has no native code for entry")
	}
	r.heap.CollectMajor()
	run("(put(holder, false), put(holder, { n: 42 }))")
	r.heap.CollectMinor()
	run("holder.value.n")
	// The first reference after another major collection takes the
	// cold path again. The next overwrites it with the owner logged.
	r.heap.CollectMajor()
	run("(put(holder, { n: 1 }), put(holder, { n: 43 }))")
	r.heap.CollectMinor()
	run("holder.value.n")
}

// A loose null test at the back edge sees an object, an object that
// compares equal to null and primitives on either side of the test.
func TestJITLoopNullish(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, run := jitTierRuntimeWithForTest(t, 8, `
		const node = {}, more = [node, node, null]
		function walk(a) {
			let i = 0
			do { i++ } while (a[i] != null)
			return i
		}`, func(rt *Runtime) {
		dda := rt.NewObject()
		rt.MarkHTMLDDA(dda)
		rt.objSetOwnRaw(rt.global, rt.atoms.intern("dda"), Obj(dda), propDefault)
	})
	r.SetJITBackground(false)
	for range 24 {
		run("walk(more)")
	}
	if e := jitRegOfForTest(r, jitGlobalClosure(r, "walk")); e == nil || e.code == nil || e.frameOnly {
		t.Fatal("walk has no native code for entry")
	}
	run(`[walk([0, node, dda, null]), walk([0, undefined, null]),
		walk([0, false, 0, "", null]), walk(more)].join()`)
}

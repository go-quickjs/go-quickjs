//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// inlineTailSetup's functions call one that is inlined and ends in a call in
// tail position, deep in the stack the frame's end. method's, several's and
// reads' give their frame to the callee in place (errRegRestart); counted's,
// which reads its arguments, gives it up (errTailCall).
const inlineTailSetup = `"use strict";
	class C { constructor(x) { this.x = x; } m(y) { return this.x + y; } }
	class D extends C { m(y) { return this.x - y; } }
	const cs = [new C(1), new D(2), new C(3)], o = { k: 7 };
	function add(x, y) { return x + y; }
	function k(o) { return o.k; }
	function viaMethod(x) { return cs[0].m(x); }
	function viaSeveral(x) { return cs[x % 3].m(x); }
	function viaRead(x) { return k(o); }
	function viaCounted(x) { const n = arguments.length; return add(x, n); }
	function method(x) { const v = viaMethod(x); return v + 1; }
	function several(x) { const v = viaSeveral(x); return v + 1; }
	function reads(x) { const v = viaRead(x); return v + x; }
	function counted(x) { const v = viaCounted(x); return v + 1; }
	function run(f, n) { let s = 0; for (let i = 0; i < n; i++) s += f(i) + 0; return s; }
	function deep(d, f, n) { return d === 0 ? run(f, n) : deep(d - 1, f, n) + 0; }
	function drive(f, d, m) { let s = 0; for (let i = 0; i < m; i++) s += deep(d, f, 50) + 0; return s; }`

// TestJITInlinedTailCallExitCounts checks that an exit at a call in tail
// position, deep in the stack, of a function inlined counts against its
// inlining (jitInlineLeft): past jitInlineExits the call is made natively.
// It is no throw, which counts for nothing (jitRegInlined): taken for one,
// the callee stayed inlined in every code compiled after, which left at each
// call. counted's, which reads its arguments, counts for nothing: its own
// code leaves at its call too (jitRegTailTaken), so it stays inlined.
func TestJITInlinedTailCallExitCounts(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name string
		// stays says the callee's own code leaves at its call too.
		stays bool
	}{{"method", false}, {"several", false}, {"reads", false}, {"counted", true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var warms, rounds []string
			for range 12 {
				warms = append(warms, fmt.Sprintf("drive(%s, 40, 20)", c.name))
			}
			for range 4 {
				rounds = append(rounds, fmt.Sprintf("drive(%s, 40, 20)", c.name))
			}
			r := jitAgreesForTest(t, inlineTailSetup, warms...)
			exits := func() uint64 {
				h := r.RegNativeStats().HostOps
				return h["tail_call_w"] + h["tail_call_method_w"]
			}
			before := exits()
			jitRunRoundsLikeInterpForTest(t, r, inlineTailSetup, rounds...)
			n := exits() - before
			cl := jitGlobalClosureForTest(r, c.name)
			l := r.jit.regLearnedOf(r.jitRegKeyOf(cl))
			t.Logf("%d exits at the call in tail position, not inlined at %v", n, l.notInline)
			if stays := len(l.notInline) == 0; stays != c.stays {
				t.Errorf("the callee is still inlined: %v after %d exits over 4,000 calls, want %v", stays, n, c.stays)
			}
			// Few, not none: the break stress leaves native code at any call.
			if !c.stays && n > 400 {
				t.Errorf("%d exits at the call in tail position over 4,000 calls, want few", n)
			}
		})
	}
}

// TestJITInlinedTailCallTaken checks that an exit at a call in tail
// position, deep in the stack, of a function inlined counts against its
// inlining only where the function's own code, called natively, makes the
// call (jitRegTailTaken). A generic call of that code's does not jump to an
// arrow (abi.LinkNoTail): counted, the exits a call of twelve functions left
// at before they had code ended the inlining, whose code calls each of them
// natively once it has code, and an arrow's call left at each from then on.
// Nor does an exit count of a function that reads its arguments, whose own
// code does not give up its frame (jitcompile.GivesFrame): it stays inlined,
// for its calls where the stack is shallow.
func TestJITInlinedTailCallTaken(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const body = "{ let s = 1; for (let i = 0; i < 3; i++) s += x; return s }, "
	arrow, function := "x => "+body, "function(x) "+body
	const element = "function site(x) { return fs[x % 12](x); }"
	for _, c := range []struct {
		name, fs, site string
		// keeps says site's own code gives up its frame to no callee, and
		// leaves at its call as the code inlining it does.
		keeps bool
	}{
		{"arrows", strings.Repeat(arrow, 12), element, false},
		{"functions", strings.Repeat(function, 12), element, false},
		{"by turns", strings.Repeat(arrow+function, 6), element, false},
		{"arrow methods", strings.Repeat("{ m: "+strings.TrimSuffix(arrow, ", ")+" }, ", 12), "function site(x) { return fs[x % 12].m(x); }", false},
		{"reads arguments", function, "function site(x) { if (arguments.length > 1) return 0; return fs[0](x); }", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			setup := `"use strict"; const fs = [` + c.fs + `]; ` + c.site + `
				function loop(n) { let s = 0; for (let i = 0; i < n; i++) { const v = site(i); s += v; } return s; }
				function deep(d, n) { const v = d === 0 ? loop(n) : deep(d - 1, n); return v; }`
			// The JIT's own thresholds: compiled at its first call, a callee
			// has code before the exits are enough to end the inlining.
			r := newTestRuntime(t, Config{JIT: true})
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			jitDefaultsForTest(r)
			r.SetJITBackground(false)
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			rounds := slices.Repeat([]string{"deep(60, 1000)"}, 4)
			for range 10 {
				jitRunRoundsLikeInterpForTest(t, r, setup, rounds...)
			}
			before := r.JITStats().Hosts
			jitRunRoundsLikeInterpForTest(t, r, setup, rounds...)
			n := r.JITStats().Hosts - before
			l := r.jit.regLearnedOf(r.jitRegKeyOf(jitGlobalClosureForTest(r, "loop")))
			t.Logf("%d exits, not inlined at %v", n, l.notInline)
			if v, ok := jitViewForTest(r, jitGlobalClosureForTest(r, "loop")); !ok || v.code == nil {
				t.Error("loop has no code")
			}
			if c.keeps && len(l.notInline) != 0 {
				t.Errorf("site is not inlined at %v after its exits, which its own code makes too", l.notInline)
			}
			if !c.keeps && n > 40 {
				t.Errorf("%d exits over 4,000 calls, want none", n)
			}
		})
	}
}

// TestJITInlinedTailCallCodeToCome checks that an exit at a call in tail
// position, deep in the stack, of a function inlined counts nothing against
// its inlining while the callee has no code yet (jitRegCodeToCome): the
// exits end once the callee has code, which the inlined code calls, with
// the inlining code neither compiled again nor losing the inlining.
func TestJITInlinedTailCallCodeToCome(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const body = "{ let s = 1; for (let i = 0; i < 3; i++) s += x; return s }, "
	for _, c := range []struct{ name, fs, site string }{
		{"functions", strings.Repeat("function(x) "+body, 60), "function site(x) { return fs[x % 60](x); }"},
		{"methods", strings.Repeat("{ m(x) "+strings.TrimSuffix(body, ", ")+" }, ", 60), "function site(x) { return fs[x % 60].m(x); }"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			setup := `"use strict"; const fs = [` + c.fs + `]; ` + c.site + `
				function loop(n) { let s = 0; for (let i = 0; i < n; i++) { const v = site(i); s += v; } return s; }
				function deep(d, n) { const v = d === 0 ? loop(n) : deep(d - 1, n); return v; }`
			r := newTestRuntime(t, Config{JIT: true})
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			jitDefaultsForTest(r)
			r.SetJITBackground(false)
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			loop := jitGlobalClosureForTest(r, "loop")
			round := func() uint64 {
				before := r.JITStats().Hosts
				jitRunRoundsLikeInterpForTest(t, r, setup, "deep(60, 200)")
				return r.JITStats().Hosts - before
			}
			// loop's code once a round ran in it to its end: the first may be
			// compiled before a run has made site's call deep, and
			// deoptimizes at it, once, for that.
			v, ok := jitViewForTest(r, loop)
			for i, stands := 0, false; !stands; i++ {
				if i == 20 {
					t.Fatal("loop has no code that stands")
				}
				round()
				w, wok := jitViewForTest(r, loop)
				stands = ok && wok && w.code == v.code && !w.reg.invalid
				v, ok = w, wok
			}
			var n, last uint64
			for range 30 {
				last = round()
				n += last
			}
			t.Logf("%d exits of loop's code, %d of them in the last round", n, last)
			if n <= jitInlineExits {
				t.Errorf("%d exits before the callees had code, want more than %d", n, jitInlineExits)
			}
			if last != 0 {
				t.Errorf("%d exits in 200 calls once the callees have code, want none", last)
			}
			if l := r.jit.regLearnedOf(r.jitRegKeyOf(loop)); len(l.notInline) != 0 {
				t.Errorf("site is not inlined at %v", l.notInline)
			}
			if w, ok := jitViewForTest(r, loop); !ok || w.code != v.code {
				t.Error("loop was compiled again")
			}

			// Nor do the exits at callees whose code is parked, which each
			// puts back.
			n = 0
			for range 2 * jitInlineExits {
				r.jit.jitRegPark()
				n += round()
			}
			t.Logf("%d exits over %d parkings", n, 2*jitInlineExits)
			if n <= jitInlineExits {
				t.Errorf("%d exits after parkings, want more than %d", n, jitInlineExits)
			}
			if l := r.jit.regLearnedOf(r.jitRegKeyOf(loop)); len(l.notInline) != 0 {
				t.Errorf("site is not inlined at %v after its callees were parked", l.notInline)
			}
		})
	}
}

// TestJITCodeToCome checks which functions jitRegCodeToCome says will have
// code, in each state a function without code its callers could call is in:
// those whose runs bring it, and those nothing brings it to.
func TestJITCodeToCome(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	jitDefaultsForTest(r)
	r.SetJITBackground(false)
	if _, err := r.Run(compileForTest(t, "function one(x) { let s = 1; for (let i = 0; i < 3; i++) s += x; return s }; one(1)")); err != nil {
		t.Fatal(err)
	}
	cl := jitGlobalClosureForTest(r, "one")
	r.jitState()
	check := func(state string, want bool) {
		t.Helper()
		if _, got := r.jitRegCodeToCome(cl); got != want {
			t.Errorf("%s: %v, want %v", state, got, want)
		}
	}
	check("never compiled", true)
	if _, err := r.Run(compileForTest(t, "for (let i = 0; i < 5000; i++) one(i)")); err != nil {
		t.Fatal(err)
	}
	v, ok := jitViewForTest(r, cl)
	if !ok {
		t.Fatal("one has no code")
	}
	check("with code", false)
	v.e.notNative, v.e.entrySlow = true, true
	check("with code judged slow, its native callers calling it no more", false)
	v.e.notNative, v.e.entrySlow = false, false
	key, cc := r.jitRegKeyOf(cl), cl.closureCode
	cc.jitReg = nil
	check("with code another of its templates has", false)
	r.jit.regCache[key] = &jitRegEntry{key: key, life: v.e, hostOnly: true}
	check("refused for its host operations", false)
	r.jit.regCache[key], cc.jitReg = v.reg, v.reg

	v.reg.frameOnly = true
	check("with code for a frame's loop alone", true)
	cc.jitReg = nil
	check("with code for a frame's loop alone another of its templates has", true)
	v.reg.frameOnly, cc.jitReg = false, v.reg

	v.reg.invalid = true
	check("invalidated, its template naming the code", false)
	v.reg.invalid = false
	r.jitRegInvalidate(cl, v.reg, "test", jitTierSite{nil, -1, -1})
	if cc.jitReg != nil || !v.reg.invalid {
		t.Fatal("its code was not invalidated")
	}
	check("invalidated", true)

	// A compile that found no room is asked for again once the cache has let
	// some code go; one no room is enough for never is.
	v.e.deferred, v.e.generation = true, r.jit.generation
	check("without room", false)
	r.jit.generation++
	check("without room, before the cache let code go", true)
	v.e.deferred = false
	r.jitMemoryLimit = 1
	check("too large for the JIT's memory", false)
	r.jitMemoryLimit = 0

	if _, err := r.Run(compileForTest(t, "for (let i = 0; i < 5000; i++) one(i)")); err != nil {
		t.Fatal(err)
	}
	if v, ok = jitViewForTest(r, cl); !ok || v.reg.invalid || cc.jitReg != v.reg {
		t.Fatal("one has no code again")
	}
	check("compiled again", false)
	r.jit.jitRegPark()
	if v.reg.parked == nil || cc.jitReg != v.reg {
		t.Fatal("its code was not parked")
	}
	v.e.entrySlow, v.e.reopt = false, false
	check("parked", true)
	v.e.entrySlow = true
	check("parked, judged slow", false)
	v.e.reopt = true
	check("parked, judged slow, to be compiled again", true)
	v.e.entrySlow, v.e.reopt = false, false
	if _, err := r.Run(compileForTest(t, "one(1)")); err != nil {
		t.Fatal(err)
	}
	if v.reg.parked != nil || !v.reg.cached {
		t.Fatal("a call did not put its code back")
	}
	check("put back by a call", false)
	r.jit.regLetGo(key, v.reg)
	check("let go of by the cache, its template naming the code", true)
	v.e.entrySlow = true
	check("let go of by the cache, judged slow, its template naming the code", false)
	if !r.jitRegLetGoOf(cl, v.reg) {
		t.Fatal("its code was not let go of")
	}
	check("let go of by the cache, seen by a call", true)
	if _, err := r.Run(compileForTest(t, "for (let i = 0; i < 5000; i++) one(i)")); err != nil {
		t.Fatal(err)
	}
	check("let go of, judged slow, and run", false)
}

// TestJITTailExitCredited checks that the exits at calls in tail position of
// functions without code spend the functions' budgets (jitRegExitCredited):
// each of twelve called in turn has code after about its budget's share of
// jitTailExitWork and its run's own work, and one called once a round, which
// returns early in a long body, after as many rounds as its budget holds
// jitTailExitWork.
func TestJITTailExitCredited(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const body = "{ let s = 1; for (let i = 0; i < 3; i++) s += x; return s }, "
	long := "function(x) { if (x > 0) return x; " + strings.Repeat("s = s * 3 + x | 0; ", 20) + "return s }, "
	for _, c := range []struct {
		name, fs, site, cold string
		n                    int
	}{
		{"twelve in turn", strings.Repeat("function(x) "+body, 12), "function site(x) { return fs[x % 12](x); }", "fs[0]", 12},
		{"once a round", strings.Repeat("function(x) "+body, 12) + long, "function site(x) { return fs[x === 7 ? 12 : x % 12](x); }", "fs[12]", 13},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			setup := `"use strict"; let s = 0; const fs = [` + c.fs + `]; ` + c.site + `
				function loop(n) { let s = 0; for (let i = 0; i < n; i++) { const v = site(i); s += v; } return s; }
				function deep(d, n) { const v = d === 0 ? loop(n) : deep(d - 1, n); return v; }
				function cold() { return ` + c.cold + ` }`
			r := newTestRuntime(t, Config{JIT: true})
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			jitDefaultsForTest(r)
			r.SetJITBackground(false)
			if c.name == "once a round" && !r.runNative {
				t.Skip("site is not inlined at so many functions by the Go handlers' feedback: its own code leaves, which credits nothing")
			}
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			v, err := r.Run(compileForTest(t, "cold()"))
			if err != nil {
				t.Fatal(err)
			}
			cl := r.objFn(v.Object()).closure
			loop := jitGlobalClosureForTest(r, "loop")
			exits, rounds := uint64(0), 0
			for ; cl.closureCode.jitReg == nil; rounds++ {
				if rounds == 1000 {
					t.Fatal("no code after 1,000 rounds")
				}
				before := r.JITStats().Hosts
				jitRunRoundsLikeInterpForTest(t, r, setup, "deep(60, 200)")
				if _, ok := jitViewForTest(r, loop); ok {
					exits += r.JITStats().Hosts - before
				}
			}
			// The twelve have their code one after the other within a round.
			jitRunRoundsLikeInterpForTest(t, r, setup, "deep(60, 200)")
			budget := jitRegBudget(r.jitCallThreshold, cl.reg)
			if c.n > 12 && rounds > int(budget/jitTailExitWork)+40 {
				t.Errorf("code after %d rounds of an exit each, want at most %d", rounds, budget/jitTailExitWork+40)
			}
			most := uint64(c.n) * uint64(budget/jitTailExitWork+4)
			t.Logf("length %d, budget %d: code after %d rounds, %d exits, at most %d wanted", regWork(cl.reg), budget, rounds, exits, most)
			if exits > most {
				t.Errorf("%d exits before the callees had code, want at most %d", exits, most)
			}
		})
	}
}

// TestJITExitCreditSpends checks what an exit's credit (jitRegExitCredited)
// moves of a function's state: its budget and the count of its returns, not
// its runs, the work that feeds its caches again nor the feedback's budget;
// nothing of a function whose budget is not begun, that has code, that is
// refused or whose compile is queued; and that the budget's end sends its next call to Go, which
// compiles it.
func TestJITExitCreditSpends(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	jitDefaultsForTest(r)
	r.SetJITBackground(false)
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run("function one(x) { let s = 1; for (let i = 0; i < 3; i++) s += x; return s }")
	cl := jitGlobalClosureForTest(r, "one")
	cc := cl.closureCode
	r.jitState()
	type state struct {
		budget, ticked, tick, invoked, refeed int64
		enters                                bool
	}
	life := r.jitRegLifeOf(cl)
	now := func() state {
		return state{life.tierBudget, jitRegTicked(cc), cc.jitRegTick, jitRegInvoked(cl, life), life.refeed, cc.jitEnters}
	}
	same := func(name string) {
		t.Helper()
		was := now()
		r.jitRegExitCredited(cl, life)
		if got := now(); got != was {
			t.Errorf("%s: %+v, was %+v, want no credit", name, got, was)
		}
	}
	same("budget not begun")
	r.jitRegExitCredited(cl, nil)
	run("for (let i = 0; i < 20; i++) one(i)")
	if !life.warming || jitRegTicked(cc) == 0 {
		t.Fatalf("one is not warming up: %+v", now())
	}
	was := now()
	r.jitRegExitCredited(cl, life)
	got := now()
	// The returns count no more than the budget has left, which is less than
	// they had where a poll spent the loop's turns of it meanwhile, as one does
	// after each collection.
	if got.budget != was.budget-was.ticked-jitTailExitWork || got.ticked != 0 || got.tick != min(was.tick-jitTailExitWork, got.budget) || got.invoked != was.invoked || got.refeed != 0 || got.enters {
		t.Errorf("credited: %+v, was %+v", got, was)
	}
	life.refeed, was = life.tierBudget+100, now()
	r.jitRegExitCredited(cl, life)
	if done := life.refeed - life.tierBudget; done != 100 {
		t.Errorf("%d of the caches' feeding again after a credit, want the 100 before it", done)
	}
	life.refeed, life.fedArmed, was = 0, true, now()
	r.jitRegExitCredited(cl, life)
	if got = now(); got.tick != min(was.tick, got.budget) || got.budget != was.budget-jitTailExitWork {
		t.Errorf("credited while the feedback's budget is counted: %+v, was %+v", got, was)
	}
	life.fedArmed = false
	cc.jitRegRefused = true
	same("refused")
	cc.jitRegRefused = false
	j := &jitRegJob{cl: cl, key: r.jitRegKeyOf(cl)}
	r.jit.regJobs, r.jit.regPendingJobs = []*jitRegJob{j}, map[jitKey]*jitRegJob{j.key: j}
	same("compile queued")
	r.jit.regJobs, r.jit.regPendingJobs = nil, nil
	for n := 0; !cc.jitEnters; n++ {
		if n > int(jitRegBudget(r.jitCallThreshold, cl.reg)/jitTailExitWork) {
			t.Fatalf("the budget is not spent by %d credits: %+v", n, now())
		}
		r.jitRegExitCredited(cl, life)
	}
	if cc.jitReg != nil {
		t.Fatal("one has code before its next call")
	}
	run("one(1)")
	if cc.jitReg == nil || cc.jitReg.code == nil {
		t.Fatalf("one has no code at its call after its budget: %+v", now())
	}
	same("with code")
}

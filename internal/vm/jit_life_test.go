//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// regReportOf is r's report line for the register code of the function
// named name, and whether it has one.
func regReportOf(r *Runtime, name string) (JITFunction, bool) {
	for _, f := range r.JITReport() {
		if f.Name == name+" [reg]" {
			return f, true
		}
	}
	return JITFunction{}, false
}

// TestJITRegGoesOnAtBackEdge has register code leave a loop's turn where it
// has no entry -- after a loop of a built-in's call it makes natively, the
// call given a Set's forEach every other turn, which Go makes -- and checks
// that the frame goes on natively at the loop's next back edge
// (jitRegLeaveTo, jitRegLoop's forced check), the interpreter running that
// turn's rest only: before, it ran the rest of the invocation, and native
// code was entered again only at a sample a back-edge budget later.
func TestJITRegGoesOnAtBackEdge(t *testing.T) {
	const src = `
function loop(n) {
	var a = [1, 2, 3], st = new Set([1, 2, 3]), acc = { v: 0 }, cb = function (x) { acc.v += x };
	for (var i = 0; i < n; i++) (i % 2 ? a : st).forEach(cb);
	return acc.v;
}
`
	rts := regNativeRuntimes(t, src)
	rts[0].SetJITWarmUp(1, 1)
	rts[0].jitStress = jitStressConfig{}
	var got [2]string
	for i, r := range rts {
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern("loop"))
		for range 4 {
			v, err := r.Call(fn, Undefined, []Value{Float(2000)})
			got[i] = regNativeShow(r, v, err)
		}
	}
	if got[0] != got[1] || got[0] != "12000" {
		t.Fatalf("with the JIT %q, without %q, want 12000", got[0], got[1])
	}
	s := rts[0].jit
	f, ok := regReportOf(rts[0], "loop")
	t.Logf("went on %d; loop %+v", s.wentOn, f)
	if !ok || f.Status != "native" && f.Status != "slow" {
		// Slow: its stretches, half of them a turn and a call of Go, may
		// not pay (jitRegStretchWork); it went on natively until then.
		t.Fatalf("loop not compiled: %+v", f)
	}
	if s.wentOn == 0 {
		t.Errorf("no frame went on natively at its next back edge")
	}
	// Each turn that left goes on natively at the next: as many entries
	// as turns left, not one for each invocation.
	if f.Ended != 0 && f.Native < f.Ended {
		t.Errorf("%d entries for %d turns left to the interpreter", f.Native, f.Ended)
	}
}

// TestJITRegLearnedStaysValid has register code learn a call at a call of
// Go -- a callee compiled after it -- and checks that it stays its
// function's code, called by native callers and entered by Go, until it has
// spent a budget since, then is compiled again for it (jitRegReopt,
// jitRegLearnedDue). Before, learning dropped it from its closure and its
// link at once, until two more samples.
func TestJITRegLearnedStaysValid(t *testing.T) {
	const src = `
function add(a, b) { return a + b }
var target = null;
function caller(n) { var s = 0; for (var i = 0; i < n; i++) s = target(s, i) | 0; return s }
`
	rts := regNativeRuntimes(t, src)
	r := rts[0]
	r.jitStress = jitStressConfig{}
	r.SetJITWarmUp(1, 1)
	for _, rt := range rts {
		add, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("add"))
		if err := rt.SetProp(Obj(rt.Global()), rt.Intern("target"), add); err != nil {
			t.Fatal(err)
		}
	}
	call := func(rt *Runtime, n int) string {
		fn, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("caller"))
		v, err := rt.Call(fn, Undefined, []Value{Float(float64(n))})
		return regNativeShow(rt, v, err)
	}
	if a, b := call(r, 50), call(rts[1], 50); a != b {
		t.Fatalf("with the JIT %q, without %q", a, b)
	}
	fv, _ := r.GetProp(Obj(r.Global()), r.Intern("caller"))
	cl := r.objFn(fv.Object()).closure
	e := cl.closureCode.jitReg
	if e == nil {
		t.Fatalf("caller not compiled")
	}
	if e.invalid {
		t.Fatalf("caller's code invalid after learning a call")
	}
	for range 50 {
		if a, b := call(r, 300), call(rts[1], 300); a != b {
			t.Fatalf("with the JIT %q, without %q", a, b)
		}
	}
	f, _ := regReportOf(r, "caller")
	t.Logf("caller %+v", f)
	if f.Reopts == 0 && e.life.reopt {
		t.Errorf("caller never compiled again for what it learned")
	}
	if ne := cl.closureCode.jitReg; ne == nil || ne.invalid || ne.code == nil {
		t.Errorf("caller has no valid code: %v", ne)
	}
}

// TestJITRegCallSamplesSurvivePolls runs interpreted callers -- a
// recursion, which has no loop to sample -- of a callee whose native code
// loops, and checks the callers are compiled: native code's polls, and
// the interpreter's back-edge checks, leave the calls' counter as it is
// (checkInterruptPoll). Rearmed at each, it had run out only where calls
// outnumbered back edges four to one, and the recursion was sampled about
// once a run, AWFY's Towers' moveDisks never compiled.
func TestJITRegCallSamplesSurvivePolls(t *testing.T) {
	t.Parallel()
	const src = `
var o = { v: 0 };
function leaf(x) { for (var k = 0; k < 4; k++) x.v = (x.v + k) | 0 }
function rec(d) { if (d == 0) { leaf(o); return } rec(d - 1); rec(d - 1) }
function run() { rec(13); return o.v }
`
	// Called, not inlined: rec's code, compiled first, its runs counted
	// as leaf's are, would have inlined leaf, compiled never on its own.
	regNoInline(t)
	rts := regNativeRuntimes(t, src)
	r := rts[0]
	r.jitStress = jitStressConfig{}
	var got [2]string
	for i, rt := range rts {
		fn, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("run"))
		for range 12 {
			v, err := rt.Call(fn, Undefined, nil)
			got[i] = regNativeShow(rt, v, err)
		}
	}
	if got[0] != got[1] {
		t.Fatalf("with the JIT %q, without %q", got[0], got[1])
	}
	for _, name := range []string{"leaf", "rec"} {
		if f, ok := regReportOf(r, name); !ok || f.Status != "native" {
			t.Errorf("%s not compiled: %+v", name, f)
		}
	}
}

// TestJITRegStartPollOnce runs functions entered at their start under a
// back-edge budget of one: the poll at the code's start (ssa.OpPoll)
// leaves at every entry, and the run going on at the start passes it
// again, which is counted once. Counted again, it left there again, for
// ever.
func TestJITRegStartPollOnce(t *testing.T) {
	t.Parallel()
	const src = `
function get(o) { return o.a + 1 }
function drive(n) { var o = { a: 1 }, s = 0; for (var i = 0; i < n; i++) s += get(o); return s }
`
	regNoInline(t)
	rts := regNativeRuntimes(t, src)
	r := rts[0]
	r.SetJITWarmUp(1, 1)
	r.jitStress = jitStressConfig{budget: 1}
	r.jitState().stressBudget = 1
	var got [2]string
	for i, rt := range rts {
		fn, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("drive"))
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		rt.SetContext(ctx)
		stop := watchStopForTest(rt, ctx)
		v, err := rt.Call(fn, Undefined, []Value{Float(300)})
		stop()
		cancel()
		got[i] = regNativeShow(rt, v, err)
	}
	if got[0] != got[1] || got[0] != "600" {
		t.Fatalf("with the JIT %q, without %q, want 600", got[0], got[1])
	}
	if f, ok := regReportOf(r, "get"); !ok || f.Native == 0 {
		t.Errorf("get never entered natively: %+v", f)
	}
}

// TestJITRegStartPollPace checks that polls that leave register code at its
// first instruction keep the pace of a heap that collects at each so many
// safepoints (heap.Checks' Every), of code that is due to be compiled again,
// which leaves at each poll (ssa.GoPoll). A function entered at its start
// passes the poll there again as it goes on, which is not counted: with a
// collection at each safepoint it had polled there thousands of times a call,
// the budget one again after each. A loop that begins at the first instruction
// passes no poll again, and has each of its back edges counted: with one more
// allowed it at each poll, it had half the collections.
func TestJITRegStartPollPace(t *testing.T) {
	t.Parallel()
	const calls, turns = 200, 1000
	for _, c := range []struct {
		name, src string
		// calls is how many calls Go makes, work how many checks and polls
		// they come to, and ends how many ends of calls, each a safepoint
		// that counts only where every one collects.
		calls, work, ends int
	}{
		// The check of the call and the poll at the start.
		{"start", `
function other(x) { return x - 1 }
function fn(o) { let x = o.a; if (x > 3) x = other(x); return { v: x + 1, u: [x, x] } }
var o = { a: 1 };
for (let i = 0; i < 60; i++) fn(o);`, calls, 2 * calls, calls},
		{"loop", `
function fn(o) { do { o.n-- } while (o.n > 0); return { o } }
var o = { n: 0 };
for (let i = 0; i < 60; i++) { o.n = 30; fn(o) }
o.n = ` + fmt.Sprint(turns), 1, turns, 1},
	} {
		for _, every := range []int{1, 2, 3, 7} {
			t.Run(fmt.Sprintf("%s/%d", c.name, every), func(t *testing.T) {
				t.Parallel()
				// Marked at a stroke, whatever QJS_GC_STEPS says: of a mark in steps
				// the end is a major collection, right after a minor one that has
				// been counted. With one opened at each minor collection and held
				// over four there were six collections for five safepoints.
				r := newTestRuntime(t, Config{JIT: true, test: &testConfig{heapSteps: &heap.StepMode{}}})
				r.jitStress = jitStressConfig{}
				r.SetJITBackground(false)
				r.SetJITWarmUp(1, 1)
				if _, err := r.Run(compileForTest(t, c.src)); err != nil {
					t.Fatal(err)
				}
				o, _ := r.GetProp(Obj(r.Global()), r.Intern("o"))
				fv, _ := r.GetProp(Obj(r.Global()), r.Intern("fn"))
				cl := r.objFn(fv.Object()).closure
				e := r.jitRegFor(cl, cl.reg)
				if e == nil || e.code == nil {
					t.Fatal("not compiled")
				}
				if e.startLoop != (c.name == "loop") {
					t.Fatalf("a loop at the first instruction %v", e.startLoop)
				}
				cl.closureCode.setJITReg(e)
				r.SetJITWarmUp(0xffff, 0xffff)
				e.life.entrySlow, e.life.reopt, e.life.learning, e.life.reoptNow = false, true, false, false
				r.jitBridgeWordsForTest()
				r.heap.SetChecks(heap.Checks{Stress: heap.StressMinor, Every: every})
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				r.SetContext(ctx)
				defer watchStopForTest(r, ctx)()
				polls, before := e.life.ssaStats.polls, r.heap.GCCycles()
				for range c.calls {
					if _, err := r.Call(fv, Undefined, []Value{o}); err != nil {
						t.Fatalf("%v after %d polls and %d collections", err, e.life.ssaStats.polls-polls, r.heap.GCCycles()-before)
					}
				}
				if e.life.ssaStats.polls == polls {
					t.Fatal("the code left at no poll")
				}
				want := c.work / every
				if every == 1 {
					want += c.ends
				}
				if got := int(r.heap.GCCycles() - before); got < want-2 || got > want+2 {
					t.Errorf("%d collections, want %d", got, want)
				}
			})
		}
	}
}

// TestJITRegInstallsAtCall compiles a function's register code in the
// background and checks that a call of it from the interpreter -- at a
// site the interpreter's caches answer, no sample -- installs the code
// once done and enters it (jitEnters, jitRegEnter): before, only a sample
// installed it.
func TestJITRegInstallsAtCall(t *testing.T) {
	const src = `
function f(x) { var s = 0; for (var i = 0; i < x; i++) s += i; return s }
function g(n) { return f(n) }
`
	rts := regNativeRuntimes(t, src)
	r := rts[0]
	r.jitStress = jitStressConfig{}
	r.jitBackground = jitInWorkers
	fv, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
	cl := r.objFn(fv.Object()).closure
	c := cl.reg
	if c == nil {
		c = r.regOf(cl)
	}
	if e := r.jitRegFor(cl, c); e != nil {
		t.Fatalf("compiled on the spot: %+v", e)
	}
	if !cl.jitEnters || cl.closureCode.jitReg != nil {
		t.Fatalf("a compile in the background not marked for its calls")
	}
	for _, j := range r.jit.regJobs {
		<-j.done
	}
	r.interruptCounter = 1 << 30
	gv, _ := r.GetProp(Obj(r.Global()), r.Intern("g"))
	v, err := r.Call(gv, Undefined, []Value{Float(10)})
	if got := regNativeShow(r, v, err); got != "45" {
		t.Fatalf("g(10) = %q, want 45", got)
	}
	e := cl.closureCode.jitReg
	if e == nil || e.code == nil || e.life.starts == 0 {
		t.Fatalf("the call did not install and enter the code: %+v", e)
	}
}

// TestJITRegOSRAtDroppedEntry compiles a function whose loop carries an
// object escape analysis leaves unmade, which drops the loop's entry
// (ssa.Func's Unentered, register pcs both), and checks that a compile a
// frame waiting at the loop asks for has none either; and that a frame
// found at the loop's header, an outermost loop's, at a check has code
// compiled apart for it (jitRegLoopCode), the code it goes on in giving
// what the interpreter gives. Before, the dropped headers were kept
// as instructions of the program mapped through it as though they were
// (never matching), the compile for the frame asked an instruction as
// FrameAt (dropping the entry again), and no other compile asked one at
// all.
func TestJITRegOSRAtDroppedEntry(t *testing.T) {
	t.Parallel()
	const src = `
function sum(n) { var s = { v: n - n }, i = 0; do { s.v = s.v + i; i++ } while (i < n); return s.v }
`
	regBothMarking(t, func(t *testing.T) {
		rts := regNativeRuntimes(t, src)
		r := rts[0]
		r.jitStress = jitStressConfig{}
		r.SetJITWarmUp(1000, 1000)
		fv, _ := r.GetProp(Obj(r.Global()), r.Intern("sum"))
		for range 4 {
			// The site's caches filled, nothing compiled.
			if v, err := r.Call(fv, Undefined, []Value{Float(10)}); regNativeShow(r, v, err) != "45" {
				t.Fatalf("sum(10) = %q", regNativeShow(r, v, err))
			}
		}
		cl := r.objFn(fv.Object()).closure
		c := cl.reg
		bl := c.rc.BackLive
		if len(bl) != 2 {
			t.Fatalf("sum has %d loops, want 1", len(bl)/2)
		}
		q := int(bl[0])
		header := q + 1 + int(regJumpOff(regAt(c.code, q)))
		key := r.jitRegKeyOf(cl)
		e := r.jitRegCompile(cl, c, key, false, 0, nil)
		if e == nil || e.code == nil {
			t.Fatalf("sum not compiled: %+v", e)
		}
		if len(e.unentered) != 1 || e.unentered[0] != header || e.isLoop(header) {
			t.Fatalf("entries dropped at %v, loops %v; want the header, register pc %d, dropped", e.unentered, e.loops, header)
		}
		// A compile a frame waiting at the loop asks for has none either:
		// the frame goes on in code for the loop (jitRegLoopCode).
		r.jitFrameFn, r.jitFramePC = cl.fn, header
		kept := r.jitRegCompile(cl, c, key, false, 0, nil)
		r.jitFrameFn = nil
		if kept == nil || kept.code == nil || kept.isLoop(header) || len(kept.unentered) != 1 {
			t.Fatalf("a compile for a frame at the header has an entry there: %+v", kept)
		}
		// The test's own, never the function's: closed here.
		r.jit.dropReg(key, kept)
		r.jitRegCached(cl, key, e)
		cl.closureCode.setJITReg(e)
		// A frame found at the header with no entry: compiled apart.
		f := &frame{cl: cl}
		o := r.jitRegLoopCode(f, c, e, header, nil)
		if o == nil || osrOne(e) != o || r.jit.osrLearned != 1 {
			t.Fatalf("a frame at a loop whose entry was dropped had no code with it: %v", o)
		}
		if _, ok := o.loopEntry(header); !ok {
			t.Fatalf("the code compiled apart has no entry at the header")
		}
		for i, rt := range rts {
			fn, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("sum"))
			if v, err := rt.Call(fn, Undefined, []Value{Float(100000)}); regNativeShow(rt, v, err) != "4999950000" {
				t.Fatalf("runtime %d: sum(100000) = %q, want 4999950000", i, regNativeShow(rt, v, err))
			}
		}
	})
}

// A frame found at a loop inside another, at a check, has code compiled
// for the inner loop only at the check after (jitRegEntry's osrUrgency,
// one more at each check, past the loop's depth): a frame that leaves the
// inner loop meanwhile has the outer loop's compiled at the next check,
// which runs more of the function natively. Code compiled anew starts
// with none.
func TestJITRegOSRUrgency(t *testing.T) {
	t.Parallel()
	const src = `
function grid(n) { var s = 0; for (var i = 0; i < n; i++) { for (var j = 0; j < n; j++) s = (s + i * j) | 0 } return s }
`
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
	if len(bl) != 4 {
		t.Fatalf("grid has %d back edges, want 2", len(bl)/2)
	}
	var headers []int
	for i := 0; i < len(bl); i += 2 {
		q := int(bl[i])
		headers = append(headers, q+1+int(regJumpOff(regAt(c.code, q))))
	}
	slices.Sort(headers)
	outer, inner := headers[0], headers[1]
	if regLoopDepth(c, outer) != 0 || regLoopDepth(c, inner) != 1 {
		t.Fatalf("depths %d and %d, want 0 and 1", regLoopDepth(c, outer), regLoopDepth(c, inner))
	}
	key := r.jitRegKeyOf(cl)
	e := r.jitRegCompile(cl, c, key, false, 0, nil)
	if e == nil || e.code == nil || e.osrUrgency != 0 {
		t.Fatalf("grid not compiled, or compiled urgent: %+v", e)
	}
	r.jitRegCached(cl, key, e)
	cl.closureCode.setJITReg(e)
	f := &frame{cl: cl}
	if o := r.jitRegLoopCode(f, c, e, inner, nil); o != nil {
		t.Fatalf("the inner loop compiled at the first check")
	}
	o := r.jitRegLoopCode(f, c, e, outer, nil)
	if o == nil || o.osrAt != outer || e.osrFor(inner) != nil {
		t.Fatalf("the outer loop not compiled at the second check: %+v", o)
	}
	if o := r.jitRegLoopCode(f, c, e, inner, nil); o == nil || o.osrAt != inner {
		t.Fatalf("the inner loop not compiled at the third check: %+v", o)
	}
	var got []string
	for _, rt := range rts {
		fn, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("grid"))
		v, err := rt.Call(fn, Undefined, []Value{Float(3000)})
		got = append(got, regNativeShow(rt, v, err))
	}
	if got[0] != got[len(got)-1] || got[0] != "-1383648752" {
		t.Fatalf("grid(3000) = %q", got)
	}
}

// TestJITRegOSRNotAtTheCompile: a function compiled at a loop's check --
// the check of a frame that spent its budget in the loop -- is its code,
// which its next calls enter at its start; the frame goes on in the
// interpreter, and code for the loop is compiled for it only where a
// later check finds it still there. short's loops are shorter than the
// checks' interval: no code for its loop, every later call native from
// its start. long's one call stays in its loop past the next check: code
// for the loop, which it goes on in.
func TestJITRegOSRNotAtTheCompile(t *testing.T) {
	t.Parallel()
	const src = `
function short(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + i * 3) | 0; return s }
function long(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + i * 5) | 0; return s }
`
	rts := regNativeRuntimes(t, src)
	r := rts[0]
	r.SetJITWarmUp(10, 10)
	var got [2][2]string
	for k, rt := range rts {
		sf, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("short"))
		lf, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("long"))
		for range 400 {
			v, err := rt.Call(sf, Undefined, []Value{Float(200)})
			got[k][0] = regNativeShow(rt, v, err)
		}
		v, err := rt.Call(lf, Undefined, []Value{Float(200000)})
		got[k][1] = regNativeShow(rt, v, err)
	}
	if got[0] != got[1] {
		t.Fatalf("got %q, interpreter %q", got[0], got[1])
	}
	e := jitRegEntryNamedForTest(r, "short")
	if e == nil || e.code == nil {
		t.Fatal("short has no code")
	}
	if len(e.loopCodes()) != 0 {
		t.Errorf("short has code for %d loops, want none: its frames' loops end before a second check", len(e.loopCodes()))
	}
	if e.life.ssaStats.entries == 0 {
		t.Errorf("short's code never entered")
	}
	// Its one call's loop: its code asked for, and code for its loop's
	// frame alone compiled at a later check (jitRegEntry's frameOnly).
	if l := jitRegEntryNamedForTest(r, "long"); l == nil || !l.frameOnly || len(l.loops) != 1 {
		t.Errorf("long has no code for its loop: %+v", l)
	}
}

// TestJITRegOSRWithoutTheFunctionsCode checks that a function whose one
// invocation's loop spends its budget has its code asked for, not
// compiled: a later check finds the frame still in the loop and compiles
// the function's code for that loop's frame alone, which the frame goes on
// in, and the function's code is compiled at its next call, which enters
// it at its start. Compiled at the check that spent the budget, the code
// of a function called once was never entered: 39 of Octane's Gameboy's
// compiles, 3.6 of its 9.6 MB of code.
func TestJITRegOSRWithoutTheFunctionsCode(t *testing.T) {
	t.Parallel()
	const src = `
function once(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + i * 5) | 0; return s }
function nested(n) {
	var s = 0
	for (var i = 0; i < 4; i++) for (var j = 0; j < n; j++) s = (s + i * j) | 0
	return s
}
function ranges(n) {
	var p = { x: 1 }, q = { y: 0, x: 2 }, r = { z: 0, y: 0, x: 3 }, s = 0
	for (var i = 0; i < n; i++) {
		var t = i < n / 3 ? p : i < n * 2 / 3 ? q : r
		s += t.x
	}
	return s
}
`
	rts := regNativeRuntimes(t, src)
	r := rts[0]
	r.SetJITWarmUp(10, 10)
	var got [2][5]string
	for k, rt := range rts {
		of, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("once"))
		nf, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("nested"))
		v, err := rt.Call(of, Undefined, []Value{Float(400000)})
		got[k][0] = regNativeShow(rt, v, err)
		v, err = rt.Call(nf, Undefined, []Value{Float(100000)})
		got[k][1] = regNativeShow(rt, v, err)
		rf, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("ranges"))
		v, err = rt.Call(rf, Undefined, []Value{Float(400000)})
		got[k][4] = regNativeShow(rt, v, err)
		if k == 0 {
			// A loop whose code deoptimizes at each shape it comes to, which
			// the code was not compiled for: code for the loop again after
			// each, a fresh budget and a request later, never the
			// function's.
			if e := jitCodeEntryNamedForTest(r, "ranges"); e == nil || e.deopts == 0 || e.ssaSerial != 0 {
				t.Errorf("ranges, called once, its loop deoptimized: %+v, want code for its loop alone again, the function's never compiled", e)
			}
			for _, name := range []string{"once", "nested"} {
				e := jitRegEntryNamedForTest(r, name)
				if e == nil || e.code == nil || !e.frameOnly {
					t.Fatalf("%s's code after its one call: %+v, want code for its loop's frame alone", name, e)
				}
				if !e.life.requested {
					t.Errorf("%s's code no more asked for, never compiled", name)
				}
				if e.life.ssaSerial != 0 {
					t.Errorf("%s's code compiled %d times, want none: code for its loop alone", name, e.life.ssaSerial)
				}
				if e.life.ssaStats.entries == 0 {
					t.Errorf("%s's code for its loop never entered", name)
				}
			}
		}
		v, err = rt.Call(of, Undefined, []Value{Float(10)})
		got[k][2] = regNativeShow(rt, v, err)
		v, err = rt.Call(nf, Undefined, []Value{Float(10)})
		got[k][3] = regNativeShow(rt, v, err)
	}
	if got[0] != got[1] {
		t.Fatalf("got %q, interpreter %q", got[0], got[1])
	}
	for _, name := range []string{"once", "nested"} {
		e := jitRegEntryNamedForTest(r, name)
		if e == nil || e.code == nil || e.frameOnly {
			t.Fatalf("%s's code after its second call: %+v, want the function's", name, e)
		}
		if e.life.requested {
			t.Errorf("%s's code compiled, still asked for", name)
		}
		if e.life.ssaSerial != 1 {
			t.Errorf("%s's code compiled %d times, want once, at its second call", name, e.life.ssaSerial)
		}
		if e.life.starts == 0 {
			t.Errorf("%s's code never entered at its start", name)
		}
	}
}

// jitOSRAtCompileForTest has t's runtimes make code for a loop at the check
// that compiles its function's code, for the frame there, which goes on in
// it at once (jitTestConfig's osrAtCompile): for a test whose one
// invocation's loop -- f(1000) -- is to run natively, which production
// leaves to the interpreter unless a later check finds it still looping.
func jitOSRAtCompileForTest(t *testing.T) {
	t.Helper()
	jitTestSwitch(t, func(c *jitTestConfig) { c.osrAtCompile = true })
}

// A function's code asked for at a loop's check is compiled at its next
// call; the request's arming of its frames' back edges -- the work between
// its urgency's raises -- goes with it, and they count as those of a
// function with code do (jitRegCounted). Left armed, H's calls the code
// was judged not to pay for (entrySlow: a proxy's trap, called by Go at each
// turn), which Go leaves to the interpreter, raised the urgency of a
// request no longer there, and code for H's loop was compiled ("again+osr")
// that nothing asked for. An operand converted by the object's valueOf
// leaves the code worth its calls, which enter it. With the collector idle
// and marking, on the native handlers and the Go table; every answer the
// interpreter's.
func TestJITRegRequestAnsweredCountsAsCode(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		let late = false
		const o = { n: 0 }
		const p3 = %s, p4 = %s, val = %s
		function H(n, a, b) { let t = 0; for (let i = 0; i < n; i++) { o.n = i; if (late) t = (t + (i & 1 ? a : b)%s * 2) | 0; else t = (t + i) | 0 } return t }
	`
	for _, c := range []struct {
		name, setup, last string
		// slow is whether the code is judged not to pay; calls, where it
		// pays, the calls of Go of ten turns, five of them an object's, on
		// the native handlers and on the Go table, which runs the method.
		slow  bool
		calls [2]int
	}{
		{"trap", fmt.Sprintf(setup, "{ v: 3 }", "{ v: '4' }", "new Proxy({}, { get() { o.v = 7; return 7 } })", ".v"), "H(10, val, val)", true, [2]int{}},
		{"number", fmt.Sprintf(setup, "3", "'4'", "{ valueOf() { o.v = 7; return 7 } }", ""), "H(10, 3, val)", false, [2]int{0, 5}},
		{"string", fmt.Sprintf(setup, "3", "'4'", "{ valueOf() { o.v = 7; return '7' } }", ""), "H(10, 3, val)", false, [2]int{5, 5}},
	} {
		for _, mode := range [][2]bool{{true, false}, {true, true}, {false, false}, {false, true}} {
			native, marking := mode[0], mode[1]
			if !slices.Contains(jitMarkingModes(), marking) {
				continue
			}
			t.Run(fmt.Sprintf("%s/native=%v/marking=%v", c.name, native, marking), func(t *testing.T) {
				nativeForTest(t, native)
				if marking {
					jitMarkingForTest(t)
				}
				events := jitTierTraceForTest(t)
				want := newTestRuntime(t, Config{})
				t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
				r := jitRuntimeForTest(t, Config{JIT: true})
				r.jitCallThreshold, r.jitICThreshold = 30, 30
				r.SetJITBackground(false)
				run := func(src string) {
					t.Helper()
					wv, werr := want.Run(compileForTest(t, src))
					gv, gerr := r.Run(compileForTest(t, src))
					if werr != nil || gerr != nil || !gv.StrictEquals(wv) {
						t.Fatalf("%s: got %v, %v; interpreter %v, %v", src, gv, gerr, wv, werr)
					}
				}
				run(c.setup)
				// Asked for at its loop's check, compiled at its next call:
				// its back edges then count as a function's with code. On
				// the Go table the code is invalidated at once, at an
				// entry, and the function warms up again.
				cl := jitGlobalClosure(r, "H")
				asked, answered := false, false
				for range 40 {
					run(`H(2, p3, p4)`)
					life, re := jitNamedForTest(r, "H")
					if life != nil && life.requested {
						asked = true
					}
					if asked && !answered && re != nil && re.code != nil && !re.frameOnly && !re.invalid {
						answered = true
						if set := cl.closureCode.jitRegEdgesSet; set != jitRegCounted {
							countErrorf(t, "H's back edges armed with %d once its code answered the request, want %d (counted)", set, int64(jitRegCounted))
						}
					}
				}
				if native && !answered {
					countFatalf(t, "H's code not compiled at its call after a request (asked %v):\n%s", asked, jitTierLines(*events))
				}
				run(`late = true`)
				for range 120 {
					run(`H(10, p3, p4)`)
				}
				// Its code judged not to pay, its calls run in the
				// interpreter: no code for its loop is compiled for them.
				life, slow, seen := jitRegLifeForTest(r, "H"), 0, len(*events)
				for range 80 {
					left, n := life.entrySlow, len(*events)
					run(c.last)
					if !left {
						continue
					}
					slow++
					for _, e := range (*events)[n:] {
						if !e.Deopt && e.Func.Name == "H" && strings.HasSuffix(e.Reason, "+osr") {
							countErrorf(t, "code for H's loop compiled for a call the interpreter ran:\n%s", jitTierLines((*events)[seen:]))
						}
					}
				}
				if !c.slow {
					// Its conversions made by the native routine, but a
					// string answer's own, Go's: the code pays, its calls
					// enter it, and its frames' back edges count as before.
					wantCalls := c.calls[0]
					if !native {
						wantCalls = c.calls[1]
					}
					if _, calls := jitCountGoCalls(t, r, c.last); calls != wantCalls {
						countErrorf(t, "%s made %d calls of Go, want %d", c.last, calls, wantCalls)
					}
					if slow != 0 || life.slowCalls != 0 {
						countErrorf(t, "%d of H's calls left to the interpreter (%d slow calls), want none", slow, life.slowCalls)
					}
					if set := cl.closureCode.jitRegEdgesSet; set != jitRegCounted {
						countErrorf(t, "H's back edges armed with %d, want %d (counted)", set, int64(jitRegCounted))
					}
					return
				}
				if slow == 0 || life.slowCalls == 0 {
					countFatalf(t, "H's calls never left to the interpreter (%d slow calls): the test tests nothing", life.slowCalls)
				}
			})
		}
	}
}

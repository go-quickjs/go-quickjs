//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"testing"
)

// jitAnswersForTest is a JIT runtime of V8's budgets for setup, and a
// check of src's answer, as a string, against want and the interpreter's.
func jitAnswersForTest(t *testing.T, setup string) (*Runtime, func(src, want string)) {
	t.Helper()
	return jitAnswersWithForTest(t, setup, nil)
}

// jitAnswersWithForTest is jitAnswersForTest, each runtime given install's
// globals first (jitTierRuntimeWithForTest).
func jitAnswersWithForTest(t *testing.T, setup string, install func(*Runtime)) (*Runtime, func(src, want string)) {
	t.Helper()
	r, run := jitTierRuntimeWithForTest(t, jitInvocationsForCompile, setup, install)
	r.jitState()
	return r, func(src, want string) {
		t.Helper()
		v, err := r.Run(compileForTest(t, "String("+src+")"))
		if err != nil || r.strGo(v.String()) != want {
			t.Fatalf("%s = %v, %v; want %s", src, v, err, want)
		}
		run(src)
	}
}

// A loop whose native turns are little more than a call of Go with a frame
// -- here a host function's (framedCall), at microbench.js's date_parse
// Date's methods; Number.isInteger and Date.now, which this had called, are
// leaves now, called without one -- costs more natively than in the
// interpreter, whose own calls of built-ins are cheaper than calls of Go
// from native code. Its calls of Go are judged as they are made
// (jitRegRunGoProfit), not only at the end of the stretch, which for a loop
// entered at its header, by on-stack replacement, was the end of the loop:
// the code leaves after the call that finds them not to pay, the frame goes
// back to the interpreter at that loop, and Go does not enter the code
// again at its start nor at the loop (loopSlow). Before, every invocation's
// loop ran natively, a third slower than without the JIT. Each answer is
// Node's.
func TestJITCallsOfGoAtLoops(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The judgement of a loop's code as it runs, which this is about: its
	// function's code compiled at the first check, the frame going on in
	// code for its loop beside it (osrAtCompile). Compiled at the second
	// call in place of code for the first call's loop alone, the
	// function's code is judged afresh (jitRegCached).
	jitOSRAtCompileForTest(t)
	runtime.GC()
	defer holdCollectorNow(t)()
	r, want := jitAnswersWithForTest(t, `function integers(n) { let s = 0; for (let i = 0; i < n; i++) s += framedCall('xy', i & 1) === 120 ? 1 : 2; return s }`, jitFramedCallForTest)
	want(`integers(200000)`, "300000")
	e := jitNativeForTest(t, r, "integers")
	// Register code's frame goes back to the register interpreter, which
	// runs every frame code leaves.
	if !e.loopSlow {
		t.Fatalf("integers' calls of Go judged to pay (loopSlow %v)", e.loopSlow)
	}
	if e.ssaStats.runGoCalls > 2*jitSSAProbe {
		t.Fatalf("integers made %d calls of Go natively before it left", e.ssaStats.runGoCalls)
	}
	calls, entries, retried := e.ssaStats.goCalls, e.ssaStats.entries, e.slowBackoff
	want(`integers(300000)`, "450000")
	// Its code is declined some 590 times in this call, short of its retry at
	// jitNativeRetry with those before. A heap under stress stops the loop more often,
	// which each time asks for the code: a retry may come, one entry of a probe's calls.
	tries := uint64(e.slowBackoff - retried)
	if tries != 0 {
		countErrorf(t, "integers retried %d times", tries)
	}
	if calls, entries := e.ssaStats.goCalls-calls, e.ssaStats.entries-entries; entries != tries || calls > tries*jitSSAProbe {
		countFatalf(t, "integers, judged not to pay, was entered again: %d calls of Go, %d entries, %d retries", calls, entries, tries)
	}
}

// A loop whose stretches end in an exit at every turn -- a using
// declaration's resources, which Go adds and disposes of -- was entered at
// its header by on-stack replacement at every budget, its code judged slow
// only at its entries at the start, ran a turn, and left the frame to the
// interpreter until the next budget. Such stretches are judged too
// (jitRegStretchWork's osr): Go no longer enters the code at the loop
// (loopSlow), and each frame left goes back to the interpreter at the loop;
// so too a loop over a generator's values, where its steps are calls of Go
// -- a generator whose locals a closure captures, which no step resumes
// natively (jitRegGenCallable). Each answer is Node's.
func TestJITLoopExitsAtEachTurn(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The judgement of a loop's code as it runs, which this is about: its
	// function's code compiled at the first check, the frame going on in
	// code for its loop beside it (osrAtCompile). Compiled at the second
	// call in place of code for the first call's loop alone, the
	// function's code is judged afresh (jitRegCached).
	jitOSRAtCompileForTest(t)
	runtime.GC()
	defer holdCollectorNow(t)()
	r, want := jitAnswersForTest(t, `
		function viaUsing(n) {
			const res = { n: 0, [Symbol.dispose]() { this.n++ } }
			let s = 0
			for (let i = 0; i < n; i++) { using u = res; s = (s + i) | 0 }
			return s + res.n * 3
		}
		function* count(n) { for (let i = 0; i < n; i++) yield i; return () => n }
		function viaGen(n) { let s = 0; for (let j = 0; j < n; j++) for (const v of count(10)) s = (s + v * j) | 0; return s }`)
	interpreted := r.jit.interpreted
	want(`viaUsing(200000)`, "-1474336480")
	e := jitNativeForTest(t, r, "viaUsing")
	if !e.loopSlow {
		countErrorf(t, "viaUsing's loop, leaving at each turn, judged to pay: %d stretches entered at the loop, %d work", e.ssaStats.osrStretches, e.ssaStats.osrWork)
	}
	if n := r.jit.interpreted - interpreted; n > 2*jitSSAProbe {
		countErrorf(t, "viaUsing's frame given to the interpreter %d times", n)
	}
	entries := e.ssaStats.entries
	want(`viaUsing(300000)`, "2051077040")
	if e.ssaStats.entries != entries {
		countErrorf(t, "viaUsing, judged not to pay at its loop, entered %d times", e.ssaStats.entries-entries)
	}
	want(`viaGen(30000)`, "-1225511480")
	// Declined 649 times in this call, short of its retry at jitNativeRetry.
	// Under stress, polled more often, it is retried in the call, whose rest
	// may be a run judged as begun at the function's start.
	if e := jitNativeForTest(t, r, "viaGen"); !e.loopSlow {
		countErrorf(t, "viaGen's steps judged to pay (loopSlow %v)", e.loopSlow)
	}
	want(`viaGen(20000)`, "409615408")
}

// A generator whose code is judged slow -- each resumption a stretch of a
// few instructions to the next yield -- is resumed in the interpreter, and
// the resumptions look at the code once for each jitSSAProbe more
// (jitResumeSkip), counting them all toward Go's retrying it
// (jitRegRetrySlow): looked at at each, a loop over the generator's values
// had spent a twentieth of its time there. The generator's locals a
// closure captures, so that no step resumes it natively
// (jitRegGenCallable):
// Go resumes it at each. Each answer is Node's.
func TestJITSlowResumptionsLookSeldom(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	runtime.GC()
	defer holdCollectorNow(t)()
	r, want := jitAnswersForTest(t, `
		function* count(n) { for (let i = 0; i < n; i++) yield i; return () => n }
		function total(n) { let s = 0; for (const v of count(n)) s = (s + v * 3) | 0; return s }`)
	for range 50 {
		want(`total(1000)`, "1498500")
	}
	e := jitNativeForTest(t, r, "count")
	if !e.entrySlow {
		t.Fatalf("count's code, a few instructions a resumption, judged to pay: %+v", e.ssaStats)
	}
	looks, calls, backoff := r.jit.slowResumes, e.slowCalls, e.slowBackoff
	// Each answer is found twice: the call runs once to check it, and once
	// more as the interpreter's is compared (jitTierRuntimeForTest).
	const n = 2 * 100001
	want(`total(100000)`, "2114948112")
	if l := r.jit.slowResumes - looks; l == 0 || l > n/jitSSAProbe+4 {
		t.Fatalf("%d resumptions looked at count's code %d times", n, l)
	}
	if e.slowBackoff != backoff {
		return // retried meanwhile: the count began again
	}
	if c := e.slowCalls - calls; c < n-2*jitSSAProbe || c > n+2*jitSSAProbe {
		countFatalf(t, "%d resumptions counted %d toward a retry", n, c)
	}
}

// The resumptions of a function refused for host operations alone are
// counted toward the next ask ahead of time (jitResumeSkip), so that most
// look at nothing: asked again at the resumption that has done jitHotWork
// of its work, no sooner nor later than counted one by one.
func TestJITRefusedResumptionsCountedAhead(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	cl := jitClosureOfForTest(t, r, `var leaf = async function (x) { return x * 2 }; leaf(1); leaf`)
	c, cc := cl.reg, cl.closureCode
	key := r.jitRegKeyOf(cl)
	r.jitState().regCache = map[jitKey]*jitRegEntry{key: {hostOnly: true, key: key, life: &jitEntry{}}}
	work := int(regWork(c))
	looks, n := 0, 0
	for asked := false; !asked; n++ {
		if jitResumeSkipped(cl) {
			continue
		}
		looks++
		was := cc.jitRegColdWork
		r.jitRegResumed(cl, c)
		asked = cc.jitRegColdWork < was
	}
	if want := (jitHotWork + work - 1) / work; n != want {
		t.Errorf("asked again after %d resumptions of work %d, want %d", n, work, want)
	}
	if most := n/256 + 2; looks > most {
		t.Errorf("%d of %d resumptions looked at the function, want %d at most", looks, n, most)
	}
}

// An await gone on past in place is a resumption of code judged slow too
// (jitAwaitResume): counted toward Go's retrying it, a look at the code for
// each jitSSAProbe more, though Go never resumes the function itself.
func TestJITSlowAwaitsInPlaceCounted(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	run := func(src string, want float64) {
		t.Helper()
		_, err := r.Run(compileForTest(t, src))
		if err == nil {
			err = r.runMicrotasks()
		}
		if v, _ := r.Run(compileForTest(t, "got")); err != nil || v.Number() != want {
			t.Fatalf("%s: got %v, %v; want %v", src, v, err, want)
		}
	}
	run(`var got, leaf = async (x) => x + 1
		async function drive(n) { var s = 0; for (var i = 0; i < n; i++) s += await leaf(i); return s }
		drive(20000).then(v => got = v)`, 200010000)
	e := jitRegLifeForTest(r, "drive")
	if e == nil || !e.entrySlow {
		t.Fatalf("drive's code is not judged slow: %+v", e)
	}
	looks, calls, backoff := r.jit.slowResumes, e.slowCalls, e.slowBackoff
	const n = 20000
	run("got = 0; drive(20000).then(v => got = v)", 200010000)
	if l := r.jit.slowResumes - looks; l == 0 || l > n/jitSSAProbe+4 {
		t.Errorf("%d awaits looked at drive's code %d times", n, l)
	}
	if c := e.slowCalls - calls; e.slowBackoff == backoff && (c < n-2*jitSSAProbe || c > n+2*jitSSAProbe) {
		t.Errorf("%d awaits counted %d toward a retry", n, c)
	}
}

// Code compiled again is judged afresh at its loops too (jitRegCached): a
// loop whose code was found slow there (loopSlow) -- its stretches each a
// turn, left at an inlined callee's exit, the inlining given up after 16 of
// them while the 64 stretches found the loop slow -- had Go enter the code
// compiled without the inlining at no loop until it was retried, after
// 1,024 looks: microbench's args_read ran 996,348 of its 1,048,576 turns
// in the interpreter, its callee's native code called through Go at each.
// Code compiled again only to give up the entries kept for a frame does
// as it did, and keeps its judgement.
func TestJITLoopJudgedAfreshCompiledAgain(t *testing.T) {
	// Serial: holds the collector off (holdCollectorNow).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	runtime.GC()
	defer holdCollectorNow(t)()
	// compileAgain compiles sum anew, as a compile for what its code
	// learned would, while its frame runs in the interpreter.
	compileAgain := func(rt *Runtime) {
		rt.objSetOwnRaw(rt.global, rt.atoms.intern("compileAgain"), rt.NewFunction("compileAgain", 0,
			func(rt *Runtime, _ Value, _ []Value) (Value, error) {
				if rt.jit != nil {
					cl := rt.objFn(rt.objGetOwn(rt.global, rt.atoms.intern("sum")).value().Object()).closure
					if e := rt.jitRegCompileFor(cl, cl.reg, rt.jitRegKeyOf(cl), false); e == nil || e.code == nil {
						return Undefined, rt.throwTypeError("sum not compiled again")
					}
				}
				return Undefined, nil
			}), propDefault)
	}
	r, want := jitAnswersWithForTest(t, `
		function sum(n, again) {
			var s = 0;
			for (var j = 0; j < n; j++) {
				if (j === again)
					compileAgain();
				s = (s + j * 3) | 0;
			}
			return s;
		}`, compileAgain)
	want(`sum(100000, -1)`, "2114948112")
	life := jitNativeForTest(t, r, "sum")
	// Judged slow at its start and at its loop, as its stretches judge
	// code that does not pay for them (jitRegStretchWork).
	life.entrySlow, life.loopSlow = true, true
	r.jitBridgeWordsForTest()
	entries := life.ssaStats.entries
	want(`sum(100000, -1)`, "2114948112")
	if life.ssaStats.entries != entries {
		t.Fatalf("sum, judged slow, entered %d times", life.ssaStats.entries-entries)
	}
	// Compiled again half way through its loop: entered at the loop for
	// the rest of it, in each of the two calls.
	life.entrySlow, life.loopSlow = true, true
	r.jitBridgeWordsForTest()
	want(`sum(100000, 50000)`, "2114948112")
	if life.ssaStats.entries == entries {
		t.Fatal("sum, compiled again, not entered at its loop")
	}
	if life.loopSlow {
		t.Fatal("sum compiled again: still judged slow at its loop")
	}
}

func TestJITSpreadLoopAfterSetupCall(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitOSRAtCompileForTest(t)
	// Go makes the call of a built-in, at each turn; the function's native
	// code makes itself, and stays.
	r, want := jitAnswersForTest(t, `
		function args() { return [1, 2, 3, 4] }
		function sum(a, b, c) { return a + b + c }
		function spread(n) {
			const xs = args()
			let total = 0
			for (let i = 0; i < n; ++i) total += Number(...xs)
			return total
		}
		function native(n) {
			const xs = args()
			let total = 0
			for (let i = 0; i < n; ++i) total += sum(...xs)
			return total
		}`)
	for range 4 {
		want("spread(200000)", "200000")
		want("native(200000)", "1200000")
	}
	if e := jitNativeForTest(t, r, "spread"); !e.loopSlow {
		t.Fatal("the setup call kept the spread loop in compiled code")
	}
	if e := jitNativeForTest(t, r, "native"); e.loopSlow {
		t.Fatal("a loop whose spread native code calls judged slow")
	}
}

// Code found slow for its loops and tried again (jitRegRetrySlow) is judged
// by its next jitSSAProbe calls of Go wherever the runs that make them begin
// (jitEntry's loopRetried): retried at the function's start, or at a loop
// that ends before so many, the run begun at the start next leaves after the
// call that finds the loop slow still, as one begun at the loop does.
// Judged in runs begun at a loop's header alone, that run had made all of
// its loop's calls from native code, 200,000 here, 1.5 times as dear as the
// interpreter's. A loop whose work now makes up for its calls stays native.
// Each answer is the interpreter's.
func TestJITRetriedLoopJudgedInRunsFromTheStart(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		function arrays(n) { let s = 0; const set = new Set([1, 2, 3]); for (let i = 0; i < n; i++) s += [i, ...set].length + (i & 1); return s }
		function hosts(n) { let s = 0; for (let i = 0; i < n; i++) s += host(i) + (i & 1); return s }
		function works(n) {
			let s = 0
			for (let i = 0; i < n; i++) { let x = i; for (let k = 0; k < 50; k++) x = (x * 5 + k) | 0; s = (s + host(x & 7)) | 0 }
			return s
		}`
	host := func(r *Runtime) {
		r.objSetOwnRaw(r.global, r.atoms.intern("host"), r.NewFunction("host", 1, func(_ *Runtime, _ Value, args []Value) (Value, error) {
			return args[0], nil
		}), propDefault)
	}
	for _, c := range []struct {
		name string
		// first is the turns of the loop of the call the retry comes at.
		first        int
		call, answer string
		before       string
		slow         bool
	}{
		{name: "arrays", call: "arrays(200000)", answer: "900000", slow: true},
		{name: "arrays", first: 10, before: "45", call: "arrays(200000)", answer: "900000", slow: true},
		{name: "hosts", call: "hosts(200000)", answer: "20000000000", slow: true},
		{name: "hosts", first: 10, before: "50", call: "hosts(200000)", answer: "20000000000", slow: true},
		{name: "works", call: "works(2000)", answer: "7000"},
	} {
		t.Run(fmt.Sprintf("%s after %d", c.name, c.first), func(t *testing.T) {
			t.Parallel()
			jitOSRAtCompileForTest(t)
			r, want := jitAnswersWithForTest(t, src, host)
			want(c.call, c.answer)
			want(c.call, c.answer)
			life := jitNativeForTest(t, r, c.name)
			// Found slow for its loops, its next call declined the one that
			// comes to the retry.
			life.entrySlow, life.loopSlow = true, true
			life.slowCalls = life.slowFrom + jitNativeRetry - 1
			r.jitBridgeWordsForTest()
			calls, retries := life.ssaStats.goCalls, life.slowBackoff
			if c.first != 0 {
				want(fmt.Sprintf("%s(%d)", c.name, c.first), c.before)
				if life.loopSlow || !life.loopRetried {
					countErrorf(t, "after %d turns: slow %v, being tried %v; want no verdict yet", c.first, life.loopSlow, life.loopRetried)
				}
			}
			want(c.call, c.answer)
			made := life.ssaStats.goCalls - calls
			if life.slowBackoff != retries+1 {
				countErrorf(t, "retried %d times, want once", life.slowBackoff-retries)
			}
			if life.loopSlow != c.slow || life.loopRetried {
				countErrorf(t, "judged slow %v, want %v; being tried still %v", life.loopSlow, c.slow, life.loopRetried)
			}
			if c.slow && made != jitSSAProbe {
				countErrorf(t, "%d calls of Go from native code until judged, want %d", made, jitSSAProbe)
			}
			if !c.slow && made < 2000 {
				countErrorf(t, "%d calls of Go from native code: the loop that pays not native", made)
			}
		})
	}
}

//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// bridgeRunForTest runs setup, then src in a runtime that runs the JIT
// with the callee compiled once warmed up for a call (SetJITWarmUp) and the
// function caller, which src's calls run in, kept from the optimizing
// tier, so that its calls are the interpreter's handlers': src's answer,
// and the bridge's entries.
func bridgeRunForTest(t *testing.T, setup, caller, src string) (string, uint64) {
	t.Helper()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	if caller != "" {
		jitClosureOfForTest(t, r, caller).closureCode.jitRegRefused = true
	}
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		return "throws " + err.Error(), r.jit.bridgeIns
	}
	return r.strGo(v.String()), r.jit.bridgeIns
}

// TestBridgeEnters calls compiled functions from the interpreter's call
// handlers -- a plain call, a method call, arguments too few and too
// many, a callee that calls another natively, one that calls Go, one
// whose code leaves for Go, recursion through the bridge -- and gets the
// interpreter's answers, the bridge having entered the code.
func TestBridgeEnters(t *testing.T) {
	t.Parallel()
	// Each callee has a loop of its own, which keeps it from being a leaf
	// the handlers answer without a frame.
	const setup = `
	function add(a, b) { var t = a; for (var k = 0; k < 2; k++) t += b; return t - b }
	function three(a, b, c) { var t = 0; for (var k = 0; k < 1; k++) t += (a | 0) + (b | 0) + (c | 0); return t }
	function inner(x) { var t = 0; for (var k = 0; k < 3; k++) t += x; return t }
	function outer(x) { var t = 0; for (var k = 0; k < 1; k++) t += inner(x) + 1; return t }
	function host(x) { var t = 0; for (var k = 0; k < 1; k++) t += String(x).length; return t }
	function leaves(x) { var t = x; for (var k = 0; k < 1; k++) if (x % 97 === 5) return "s" + x; return t + 1 }
	var o = { k: 2, m(x) { var t = 0; for (var k = 0; k < 1; k++) t += this.k * x; return t } };
	function fib(n) { for (var k = 0; k < 1; k++) if (n < 2) return n; return fib(n - 1) + fib(n - 2) }
	function caller(n) {
		var s = 0, t = "";
		for (var i = 0; i < n; i++) {
			s += add(i, 1) + three(i) + three(i, 1, 2, 3) + outer(i) + host(i) + o.m(i);
			var l = leaves(i);
			if (typeof l === "string") t += l; else s += l;
		}
		return s + ":" + t + ":" + fib(15);
	}`
	want, _ := bridgeRunForTest(t, setup, "", "caller(300)")
	r := newTestRuntime(t, Config{}.withNative(false))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, "caller(300)"))
	if err != nil {
		t.Fatal(err)
	}
	if want != r.strGo(v.String()) {
		t.Fatalf("with the JIT %s, the interpreter %s", want, r.strGo(v.String()))
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, ins := bridgeRunForTest(t, setup, "caller", "caller(300)")
			if got != want {
				t.Errorf("bridged %s, want %s", got, want)
			}
			if ins == 0 {
				t.Error("no call entered its code by the bridge")
			}
		})
	}
}

// TestBridgeThrowsAndDepth throws from code the bridge entered to the
// interpreter's try -- thrown by the code, by Go it called, past frames
// with no handler -- and recurses through the bridge and the
// interpreter in turn as deep as the contexts must grow: the
// interpreter's answers, idle and marking.
func TestBridgeThrowsAndDepth(t *testing.T) {
	t.Parallel()
	const setup = `
	function thrower(x) { var t = x; for (var k = 0; k < 1; k++) { if (x % 50 === 7) throw new Error("t" + x); if (x % 61 === 3) null.p; } return t }
	function mid(x) { var t = 0; for (var k = 0; k < 1; k++) t += thrower(x); return t }
	function g(n) { return n === 0 ? 0 : f(n - 1) + 1 }
	function f(n) { var t = 0; for (var k = 0; k < 1; k++) t = g(n); return t + 1 }
	function caller(n) {
		var s = "";
		for (var i = 0; i < n; i++) {
			try { s += mid(i) } catch (e) { s += e.message }
			try { s += thrower(i) } catch (e) { s += e.constructor.name }
		}
		return s + ":" + g(300);
	}`
	r := newTestRuntime(t, Config{}.withNative(false))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, "caller(300)"))
	if err != nil {
		t.Fatal(err)
	}
	want := r.strGo(v.String())
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"caller", "g"} {
				jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
			}
			v, err := r.Run(compileForTest(t, "caller(300)"))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != want {
				t.Errorf("bridged %s, want %s", got, want)
			}
			if ins, _, _ := r.JITBridgeCounts(); ins == 0 {
				t.Error("no call entered its code by the bridge")
			}
		})
	}
}

// TestBridgeFallsBack has each state of a function's code that Go's
// per-call policy answers (jitRegEnter) send the handlers' call to Go,
// not the bridge: code judged slow, due to compile again, called by Go
// alone, invalid, a loop's alone, parked, none yet; the JIT off; no
// context free -- and the healthy code's call the bridge's. Each call
// gets its answer.
func TestBridgeFallsBack(t *testing.T) {
	t.Parallel()
	const setup = `
	function f(x) { var t = 0; for (var k = 0; k < 20; k++) t += x; return t }
	function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += f(i); return s }`
	for _, c := range []struct {
		name   string
		set    func(r *Runtime, e *jitRegEntry)
		bridge bool
	}{
		{"healthy", func(*Runtime, *jitRegEntry) {}, true},
		{"slow", func(_ *Runtime, e *jitRegEntry) { e.life.entrySlow = true }, false},
		{"reopt", func(_ *Runtime, e *jitRegEntry) { e.life.reopt = true }, false},
		{"notNative", func(_ *Runtime, e *jitRegEntry) { e.life.notNative = true }, false},
		{"invalid", func(_ *Runtime, e *jitRegEntry) { e.invalid = true }, false},
		{"frameOnly", func(_ *Runtime, e *jitRegEntry) { e.frameOnly = true }, false},
		{"jitOff", func(r *Runtime, _ *jitRegEntry) { r.jitEnabled = false }, false},
		{"parked", func(r *Runtime, _ *jitRegEntry) { r.jit.jitRegPark() }, false},
		{"noContext", func(r *Runtime, _ *jitRegEntry) {
			r.jit.ctxTop, r.jitTest.topMoved = len(r.jit.ssaCtxs)-1, true
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
			if _, err := r.Run(compileForTest(t, "caller(100)")); err != nil {
				t.Fatal(err)
			}
			e := jitClosureOfForTest(t, r, "f").closureCode.jitReg
			if ins, _, _ := r.JITBridgeCounts(); ins == 0 || e == nil || e.in == nil {
				countSkipf(t, "f's code not entered by the bridge to begin with")
			}
			c.set(r, e)
			// As the event that writes the state sets the code's entry
			// word (setBridgeWord).
			r.jitBridgeWordsForTest()
			ins, noCtx, _ := r.JITBridgeCounts()
			// One call: the first, which Go's policy answers, may undo the
			// state (an unparking, a retry, contexts grown, a compile).
			v, err := r.Run(compileForTest(t, "String(caller(1))"))
			if c.name == "noContext" {
				r.jit.ctxTop = 0
			}
			if err != nil || r.strGo(v.String()) != "0" {
				t.Fatalf("caller(1) = %v, %v", v, err)
			}
			ins2, noCtx2, _ := r.JITBridgeCounts()
			if got := ins2 > ins; got != c.bridge {
				countErrorf(t, "bridged %v, want %v", got, c.bridge)
			}
			if c.name == "noContext" && noCtx2 == noCtx {
				countErrorf(t, "no context counted")
			}
		})
	}
	t.Run("noCode", func(t *testing.T) {
		t.Parallel()
		// The function's first calls, its budget being spent, Go's
		// (jitRegCallTier), never the bridge's.
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		if _, err := r.Run(compileForTest(t, setup+"; f(1)")); err != nil {
			t.Fatal(err)
		}
		if ins, _, _ := r.JITBridgeCounts(); ins != 0 {
			t.Errorf("a function with no code bridged %d times", ins)
		}
	})
}

// TestBridgeEntersEveryCall has the bridge enter healthy code at every
// call of the handlers': none left to Go to judge the code at its entry,
// which costs no round trip, so that Go starts the code at none of them --
// a level it takes over (jitBridgeTake: a stress's poll, say) counts no
// start, the bridge's entry having counted the call in the link -- and the
// bridge's runs' back edges count toward the function's next compile, each
// call once.
func TestBridgeEntersEveryCall(t *testing.T) {
	t.Parallel()
	const setup = `
	function f(x) { var t = 0; for (var k = 0; k < 20; k++) t += x; return t }
	function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += f(i); return s }`
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	if _, err := r.Run(compileForTest(t, "caller(100)")); err != nil {
		t.Fatal(err)
	}
	e := jitClosureOfForTest(t, r, "f").closureCode.jitReg
	if e == nil || e.in == nil || e.life == nil {
		countSkipf(t, "f's code not entered by the bridge to begin with")
	}
	const n = 1290
	ins, _, _ := r.JITBridgeCounts()
	// The runs' work, the bridge's (bridgeWork) or, where a run polled and
	// Go took it over (a stress's budget of three back edges), its
	// stretches' (ssaStats' work).
	runWork := func() uint64 { return e.life.bridgeWork + e.life.ssaStats.work }
	starts, takes, work := e.life.starts, e.life.takes, runWork()
	fcl := jitClosureOfForTest(t, r, "f")
	spent := r.jitRegSpent(fcl.reg, e)
	if v, err := r.Run(compileForTest(t, fmt.Sprintf("String(caller(%d))", n))); err != nil || r.strGo(v.String()) != fmt.Sprint(10*n*(n-1)) {
		t.Fatalf("caller(%d) = %v, %v", n, v, err)
	}
	ins2, _, _ := r.JITBridgeCounts()
	// Every call the bridge's; Go's starts none, the levels it took over
	// among them.
	if bridged, byGo, taken := ins2-ins, e.life.starts-starts, e.life.takes-takes; bridged != n || byGo != 0 {
		countErrorf(t, "of %d calls, %d entered by the bridge; Go started the code %d times, %d levels taken over: want %d and none", n, bridged, byGo, taken, n)
	}
	// The bridge's runs' back edges, 19 a call at the loop's mean length,
	// counted toward the function's next compile (jitEntry's bridgeWork).
	if got, want := runWork()-work, uint64(n)*19*uint64(e.loopMean); got < want {
		countErrorf(t, "the bridge's runs counted %d of work, want at least %d", got, want)
	}
	// And spent toward it (jitRegSpent, which a learned or due compile is
	// asked by): the calls, each a whole run's work (regWork), and that
	// work. Counted by their calls alone, the bridge's runs had a
	// function's code compiled again later than Go's runs of it,
	// Typescript's walker family's compiles and inlining moved.
	if got, want := r.jitRegSpent(fcl.reg, e)-spent, int64(n)*regWork(fcl.reg)+int64(runWork()-work); got < want {
		countErrorf(t, "the function's spent work grew %d over the bridge's runs, want at least %d", got, want)
	}
}

// jitEnteredForTest is how often the code of the function whose state is
// l was entered: by Go (its code's entries) and natively through its link
// -- the bridge's entries and native callers' calls -- since the link's
// count began (the link's in) and before (calledIn). A level the bridge
// entered that Go took over counts no entry of Go's (jitBridgeTake).
func jitEnteredForTest(l *jitEntry) uint64 {
	n := l.ssaStats.entries + l.calledIn
	if k := l.regLink; k != nil {
		n += k.in
	}
	return n
}

// TestBridgeTakeCountsNoStart has Go take over, at a call of Go, every
// level of a function the bridge enters (jitBridgeTake): each call counted
// once toward the function's next compile (jitRegSpent) -- by the bridge's
// entry, in the link -- and none a start of Go's. Counted a start at the
// take besides, a call that made a call of Go had been two invocations of
// the function and the next compile due that much sooner.
func TestBridgeTakeCountsNoStart(t *testing.T) {
	t.Parallel()
	const setup = `
	var o = { a: 1, b: 2 };
	function f(x) { "use strict"; var t = 0; for (var k = 0; k < 8; k++) t += x; return t + Object.keys(o).length }
	function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += f(i); return s }`
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	if r.jitStress.budget != 0 || r.jitStress.deopt != 0 {
		// Each call's level taken at a poll, or its code thrown away and
		// its calls Go's: not one take at each call of Go.
		t.Skip("the runtime polls or deoptimizes at a stress's pace (QJS_JIT_STRESS)")
	}
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	if _, err := r.Run(compileForTest(t, "caller(100)")); err != nil {
		t.Fatal(err)
	}
	e := jitClosureOfForTest(t, r, "f").closureCode.jitReg
	if e == nil || e.in == nil || e.life == nil {
		t.Fatal("f's code not entered by the bridge to begin with")
	}
	const n = 700
	fcl := jitClosureOfForTest(t, r, "f")
	work := func() uint64 {
		st := &e.life.ssaStats
		return e.life.bridgeWork + st.work + st.calleeWork + uint64(e.life.osrWork)
	}
	ins, _, _ := r.JITBridgeCounts()
	starts, takes, goOns, w, spent := e.life.starts, e.life.takes, e.life.goOns, work(), r.jitRegSpent(fcl.reg, e)
	if v, err := r.Run(compileForTest(t, fmt.Sprintf("String(caller(%d))", n))); err != nil || r.strGo(v.String()) != fmt.Sprint(8*n*(n-1)/2+2*n) {
		t.Fatalf("caller(%d) = %v, %v", n, v, err)
	}
	ins2, _, _ := r.JITBridgeCounts()
	if bridged, taken, byGo := ins2-ins, e.life.takes-takes, e.life.starts-starts; bridged != n || taken != n || byGo != 0 {
		// A call with a collection due is Go's, which makes it.
		countErrorf(t, "of %d calls, %d entered by the bridge, %d taken over at their call of Go, %d started by Go: want %d, %d and none", n, bridged, taken, byGo, n, n)
	}
	if g := e.life.goOns - goOns; g != 0 {
		t.Fatalf("%d runs gone on with after the code left: the test wants none", g)
	}
	if got, want := r.jitRegSpent(fcl.reg, e)-spent, int64(n)*regWork(fcl.reg)+int64(work()-w); got != want {
		t.Errorf("the function's spent work grew %d over %d calls, want %d: each call once, and the work", got, n, want)
	}
}

// TestBridgeRetryEntersAtOnce has code judged slow retried
// (jitRegRetrySlow): the bridge enters it again from the retry's next call,
// its link kept, no window of Go's entries judging it first -- its entries
// cost no round trip, and what it makes Go do judges it.
func TestBridgeRetryEntersAtOnce(t *testing.T) {
	t.Parallel()
	const setup = `
	function f(x) { var t = 0; for (var k = 0; k < 20; k++) t += x; return t }
	function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += f(i); return s }`
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	if _, err := r.Run(compileForTest(t, "caller(100)")); err != nil {
		t.Fatal(err)
	}
	e := jitClosureOfForTest(t, r, "f").closureCode.jitReg
	if e == nil || e.in == nil || e.life == nil {
		countSkipf(t, "f's code not entered by the bridge to begin with")
	}
	run := func(n int) uint64 {
		t.Helper()
		ins, _, _ := r.JITBridgeCounts()
		if v, err := r.Run(compileForTest(t, fmt.Sprintf("String(caller(%d))", n))); err != nil || r.strGo(v.String()) != fmt.Sprint(10*n*(n-1)) {
			t.Fatalf("caller(%d) = %v, %v", n, v, err)
		}
		after, _, _ := r.JITBridgeCounts()
		return after - ins
	}
	// Judged slow: the handlers run it in place, the bridge entering it
	// not at all, each call counted toward the retry.
	life := e.life
	life.entrySlow = true
	r.jitBridgeWordsForTest()
	life.retryAfterForTest(life.slowBackoff)
	slow := life.slowCalls
	if n := run(10); n != 0 {
		countErrorf(t, "%d calls by the bridge of code judged slow", n)
	}
	if life.slowCalls-slow != 10 {
		countErrorf(t, "%d calls counted toward the retry, want 10", life.slowCalls-slow)
	}
	// Its next call the retry's, the rest the bridge's.
	life.slowCalls = life.slowFrom + jitNativeRetry - 1
	if n := run(100); life.entrySlow || e.in == nil || n < 99 {
		countFatalf(t, "retried: slow %v, link %v, %d of 100 calls by the bridge, want 99 at least", life.entrySlow, e.in != nil, n)
	}
}

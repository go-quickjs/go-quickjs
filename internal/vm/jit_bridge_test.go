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
	return v.String().Go(), r.jit.bridgeIns
}

// TestBridgeEnters calls compiled functions from the interpreter's call
// handlers -- a plain call, a method call, arguments too few and too
// many, a callee that calls another natively, one that calls Go, one
// whose code leaves for Go, recursion through the bridge -- and gets the
// interpreter's answers, the bridge having entered the code.
func TestBridgeEnters(t *testing.T) {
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
	if want != v.String().Go() {
		t.Fatalf("with the JIT %s, the interpreter %s", want, v.String().Go())
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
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
	want := v.String().Go()
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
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
			if got := v.String().Go(); got != want {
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
		{"noContext", func(r *Runtime, _ *jitRegEntry) { r.jit.ctxTop = len(r.jit.ssaCtxs) - 1 }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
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
				t.Fatal("f's code not entered by the bridge to begin with")
			}
			c.set(r, e)
			ins, noCtx, _ := r.JITBridgeCounts()
			// One call: the first, which Go's policy answers, may undo the
			// state (an unparking, a retry, contexts grown, a compile).
			v, err := r.Run(compileForTest(t, "String(caller(1))"))
			if c.name == "noContext" {
				r.jit.ctxTop = 0
			}
			if err != nil || v.String().Go() != "0" {
				t.Fatalf("caller(1) = %v, %v", v, err)
			}
			ins2, noCtx2, _ := r.JITBridgeCounts()
			if got := ins2 > ins; got != c.bridge {
				t.Errorf("bridged %v, want %v", got, c.bridge)
			}
			if c.name == "noContext" && noCtx2 == noCtx {
				t.Error("no context counted")
			}
		})
	}
	t.Run("noCode", func(t *testing.T) {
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

// TestBridgeSamples has the bridge leave one call in jitBridgeSample+1 to
// Go, which enters the code itself and judges it there, as at any of its
// entries (jitRegStretchWork): of the handlers' calls of healthy code,
// the rest are the bridge's, whose back edges count toward the function's
// next compile.
func TestBridgeSamples(t *testing.T) {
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
		t.Fatal("f's code not entered by the bridge to begin with")
	}
	// Counted from here, as after a sample.
	e.bridgeLeft = jitBridgeSample
	const n = 10 * (jitBridgeSample + 1)
	ins, _, _ := r.JITBridgeCounts()
	// The runs' work, the bridge's (bridgeWork) or, where a run polled and
	// Go took it over (a stress's budget of three back edges), its
	// stretches' (ssaStats' work).
	runWork := func() uint64 { return e.life.bridgeWork + e.life.ssaStats.work }
	starts, work := e.life.starts, runWork()
	fcl := jitClosureOfForTest(t, r, "f")
	spent := r.jitRegSpent(fcl.reg, e)
	if v, err := r.Run(compileForTest(t, fmt.Sprintf("String(caller(%d))", n))); err != nil || v.String().Go() != fmt.Sprint(10*n*(n-1)) {
		t.Fatalf("caller(%d) = %v, %v", n, v, err)
	}
	ins2, _, _ := r.JITBridgeCounts()
	// Go's entries are the samples, and the levels it took over from the
	// bridge (jitBridgeTake), its stretches too.
	if bridged, byGo := ins2-ins, e.life.starts-starts; bridged != n-10 || byGo < 10 {
		t.Errorf("of %d calls, %d entered by the bridge and %d by Go; want %d and at least 10", n, bridged, byGo, n-10)
	}
	// The bridge's runs' back edges, 19 a call at the loop's mean length,
	// counted toward the function's next compile (jitEntry's bridgeWork).
	if got, want := runWork()-work, uint64(n-10)*19*uint64(e.loopMean); got < want {
		t.Errorf("the bridge's runs counted %d of work, want at least %d", got, want)
	}
	// And spent toward it (jitRegSpent, which a learned or due compile is
	// asked by): the calls at the function's length and that work. Counted
	// by their calls alone, the bridge's runs had a function's code compiled
	// again later than Go's runs of it, Typescript's walker family's
	// compiles and inlining moved.
	if got, want := r.jitRegSpent(fcl.reg, e)-spent, int64(n-10)*int64(len(fcl.reg.rc.Code))+int64(runWork()-work); got < want {
		t.Errorf("the function's spent work grew %d over the bridge's runs, want at least %d", got, want)
	}
}

// TestBridgeRetryJudgedByGo has code judged slow retried (jitRegRetrySlow)
// with its link for the bridge let go of: the retry's window of judgment
// Go's entries judge, as the first window's (jitEntry's bridgeAt), and the
// bridge enters the code again only once Go has judged it.
func TestBridgeRetryJudgedByGo(t *testing.T) {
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
		t.Fatal("f's code not entered by the bridge to begin with")
	}
	// Judged slow, its next call Go's retry.
	life := e.life
	life.entrySlow = true
	life.slowCalls = life.slowSince + jitNativeRetry<<life.slowBackoff - 1
	if _, err := r.Run(compileForTest(t, "caller(1)")); err != nil {
		t.Fatal(err)
	}
	if life.entrySlow || e.in != nil || life.bridgeAt != life.ssaStats.judged {
		t.Fatalf("retried: slow %v, link %v, bridgeAt %d of judged %d", life.entrySlow, e.in != nil, life.bridgeAt, life.ssaStats.judged)
	}
	run := func(n int) uint64 {
		t.Helper()
		ins, _, _ := r.JITBridgeCounts()
		if _, err := r.Run(compileForTest(t, fmt.Sprintf("caller(%d)", n))); err != nil {
			t.Fatal(err)
		}
		after, _, _ := r.JITBridgeCounts()
		return after - ins
	}
	if n := run(jitSSAProbe / 2); n != 0 {
		t.Errorf("%d calls by the bridge before Go judged the retried code", n)
	}
	run(jitSSAProbe)
	if n := run(100); n == 0 {
		t.Error("the bridge did not enter the code again once Go had judged it")
	}
}

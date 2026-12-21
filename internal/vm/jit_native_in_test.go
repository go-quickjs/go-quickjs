//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"runtime"
	"slices"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitInRunForTest runs setup, then src, in a runtime that runs the JIT,
// every function warmed up at its first call (SetJITWarmUp), the functions
// refused kept from the optimizing tier, so that the optimized code's calls
// of them are made by the handlers (jitIn) or by Go: src's answer, and the
// runtime's counts (JITInCounts).
func jitInRunForTest(t *testing.T, setup, src string, refused ...string) (string, [4]uint64) {
	t.Helper()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	for _, name := range refused {
		jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
	}
	v, err := r.Run(compileForTest(t, src))
	var n [4]uint64
	n[0], n[1], n[2], n[3] = r.JITInCounts()
	if err != nil {
		return "throws " + err.Error(), n
	}
	return v.String().Go(), n
}

// jitInWantForTest is src's answer by the interpreter, the Go table's.
func jitInWantForTest(t *testing.T, setup, src string) string {
	t.Helper()
	r := newTestRuntime(t, Config{}.withNative(false))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		return "throws " + err.Error()
	}
	return v.String().Go()
}

// TestJITInCalls has optimized code call functions the JIT does not take
// -- a plain call, a method call, arguments too few and too many, a callee
// that calls another, one that calls Go and one whose frame Go ends, one
// that throws to the caller's try and one that catches its own, one that
// recurses -- and gets the interpreter's answers, the handlers having run
// the callees for the code (jitIn), the collector idle and marking.
func TestJITInCalls(t *testing.T) {
	t.Parallel()
	const setup = `
	function add(a, b) { var t = a; for (var k = 0; k < 2; k++) t += b; return t - b }
	function three(a, b, c) { return (a | 0) + (b | 0) + (c | 0) }
	function inner(x) { return x * 2 }
	function outer(x) { return inner(x) + 1 }
	function host(x) { return String(x).length + Math.max(x, 3) }
	function thrower(x) { if (x % 50 === 7) throw new Error("t" + x); if (x % 61 === 3) null.p; return x }
	function catcher(x) { try { return thrower(x) } catch (e) { return -1 } }
	function fib(n) { return n < 2 ? n : fib(n - 1) + fib(n - 2) }
	var o = { k: 2, m(x) { return this.k * x } };
	function caller(n) {
		var s = 0, t = "";
		for (var i = 0; i < n; i++) {
			s += add(i, 1) + three(i) + three(i, 1, 2, 3) + outer(i) + host(i) + o.m(i) + catcher(i);
			try { s += thrower(i) } catch (e) { t += e.constructor.name + e.message }
		}
		return s + ":" + t + ":" + fib(12);
	}`
	refused := []string{"add", "three", "inner", "outer", "host", "thrower", "catcher", "fib"}
	want := jitInWantForTest(t, setup, "caller(400)")
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, n := jitInRunForTest(t, setup, "caller(400)", refused...)
			if got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			if runtime.GOARCH == "amd64" && n[0] == 0 {
				t.Errorf("no call made by the handlers: counts %v", n)
			}
			t.Logf("calls %d, left to Go %d, contexts %d, regions %d", n[0], n[1], n[2], n[3])
		})
	}
}

// TestJITInChain alternates the tiers three levels deep -- optimized code
// calling a function the handlers run, which calls optimized code, which
// calls one the handlers run, and a third of the time the same from a
// native callee's level (mid) -- and throws from the innermost, caught at
// the outermost and at the middle level, through returns the handlers
// make and frames Go ends: the interpreter's answers, idle and marking.
func TestJITInChain(t *testing.T) {
	t.Parallel()
	const setup = `
	function d(x) { if (x % 13 === 4) throw new RangeError("d" + x); if (x % 17 === 2) return String(x); return x + 1 }
	function c(x) { var t = 0; for (var k = 0; k < 1; k++) { try { t += d(x) } catch (e) { if (x % 2) throw e; t -= 1 } } return t }
	function b(x) { return c(x) + d(x + 1) }
	function mid(x) { var t = 0; for (var k = 0; k < 1; k++) t = b(x); return t }
	function a(n) {
		var s = "";
		for (var i = 0; i < n; i++) { try { s += i % 3 ? b(i) : mid(i) } catch (e) { s += e.message } }
		return s;
	}`
	want := jitInWantForTest(t, setup, "a(500)")
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, n := jitInRunForTest(t, setup, "a(500)", "b", "d")
			if got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			if runtime.GOARCH == "amd64" && n[0] == 0 {
				t.Errorf("no call made by the handlers: counts %v", n)
			}
			t.Logf("calls %d, left to Go %d, contexts %d, regions %d", n[0], n[1], n[2], n[3])
		})
	}
}

// TestJITInThrowThroughBridge has optimized code call, by the handlers, a
// function with a with block (no native code's), which constructs a
// derived class whose constructor calls optimized code (the bridge) that
// throws before super(): the with block's handler, which pops its scope,
// meets the throw at the frame the handlers run, and the caller's try
// catches it -- the interpreter's answers, idle and marking.
func TestJITInThrowThroughBridge(t *testing.T) {
	t.Parallel()
	const setup = `
	class A { constructor(x) { this.x = x } }
	function callIt(f, n) { let s = 0; for (let i = 0; i < n; i++) s += f(); return s }
	class V extends A { constructor(x, early) { const f = () => this.x + 1; if (early) callIt(f, 1); super(x); this.f = f } }
	function mkV(i, early) { with ({}) { return new V(i, early) } }
	function early(n) { let s = 0; for (let i = 0; i < n; i++) { try { s += mkV(i, i % 3 === 0).x } catch (e) { s += e instanceof ReferenceError ? 1000 : -1000 } } return s }
	for (let i = 0; i < 20; i++) callIt(() => i, 3)`
	want := jitInWantForTest(t, setup, "early(50) + ':' + early(50)")
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, n := jitInRunForTest(t, setup, "early(50) + ':' + early(50)")
			if got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			t.Logf("calls %d, left to Go %d, contexts %d, regions %d", n[0], n[1], n[2], n[3])
		})
	}
}

// TestJITInNested has a native callee's level -- optimized code called
// natively by optimized code -- call functions the JIT does not take: by
// the handlers (jitIn), its frames' depths past the levels below it kept,
// a throw from the callee caught at the level and at the run's level, and
// a recursion of the callee past the frame limit inside the region, its
// RangeError the interpreter's: the interpreter's answers, idle and
// marking, and no call left to Go for the level's nesting.
func TestJITInNested(t *testing.T) {
	t.Parallel()
	const setup = `
	function c(x) { if (x % 13 === 4) throw new RangeError("c" + x); return x + 1 }
	function deep(n) { return n === 0 ? 0 : deep(n - 1) + 1 }
	function b(x) {
		var t = 0;
		for (var k = 0; k < 1; k++) { try { t += c(x) } catch (e) { if (x % 2) throw e; t -= 1 } }
		if (x === 333) { try { deep(1e7) } catch (e) { t += e instanceof RangeError ? 1000 : -1000 } }
		return t;
	}
	function a(n) {
		var s = "";
		for (var i = 0; i < n; i++) { try { s += b(i) + "," } catch (e) { s += e.message + "," } }
		return s;
	}`
	want := jitInWantForTest(t, setup, "a(600)")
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
			for _, name := range []string{"c", "deep"} {
				jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
			}
			v, err := r.Run(compileForTest(t, "a(600)"))
			if err != nil {
				t.Fatal(err)
			}
			if got := v.String().Go(); got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			ins, fall, att, reg := r.JITInCounts()
			why := r.JITInRefusals()
			if runtime.GOARCH == "amd64" && ins == 0 {
				t.Errorf("no call made by the handlers: %d %d %d %d %v", ins, fall, att, reg, why)
			}
			t.Logf("calls %d, left to Go %d, contexts %d, regions %d, refused %v", ins, fall, att, reg, why)
		})
	}
}

// TestJITInUnderBridge has the interpreter call optimized code by the
// bridge, which calls optimized code natively, which calls functions the
// JIT does not take: by the handlers from a native callee's level of a
// level the bridge entered, through exits, throws and recursion: the
// interpreter's answers, idle and marking.
func TestJITInUnderBridge(t *testing.T) {
	t.Parallel()
	const setup = `
	function d(x) { if (x % 13 === 4) throw new RangeError("d" + x); var o = {p: x}; o.q = x + 1; return o.q + o.p }
	function c(x) { var t = 0; for (var k = 0; k < 1; k++) { try { t += d(x) } catch (e) { if (x % 2) throw e; t -= 1 } } return t }
	function b(x) { var t = 0; for (var k = 0; k < 1; k++) t += c(x) + c(x + 1); return t }
	function top(n) {
		var s = "";
		for (var i = 0; i < n; i++) { try { s += b(i) + "," } catch (e) { s += e.message + "," } }
		return s;
	}`
	want := jitInWantForTest(t, setup, "top(800)")
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, n := jitInRunForTest(t, setup, "top(800)", "top", "d")
			if got != want {
				t.Errorf("got %.200s, want %.200s", got, want)
			}
			t.Logf("calls %d, left to Go %d, contexts %d, regions %d", n[0], n[1], n[2], n[3])
		})
	}
}

// TestJITInNestedReads has callees the handlers run (jitIn) for native
// callees' levels -- one of a function with a try, one called from a
// callee its caller inlined -- read the frames below them by calls of Go
// of the handlers' own, with no region of Go's around them: a stack trace
// a slow path's TypeError takes, Function.caller, a getter that throws, and
// a host function a getter calls, which flushes the JIT's cache under them
// and has their callers' code compiled again. Go makes the frames below the
// callees as it reads them (jitInMakeFrames), the levels' own and those of
// the levels and inlined frames between them and their run's, where it had
// read what earlier frames left in their room -- runs Go entered and runs
// the bridge entered from the handlers alike: the interpreter's answers,
// the frames' names among them, idle and marking, the levels' code open
// while they run, and no frame made at another depth than jitIn's.
func TestJITInNestedReads(t *testing.T) {
	t.Parallel()
	const setup = `
	var o = { _v: 3, get v() { probe(); if (this._v % 11 === 7) throw new TypeError("v" + this._v); return this._v } }
	function names() {
		try { null.p } catch (e) { return e.stack.split(String.fromCharCode(10)).slice(1, 6).map(l => l.trim().split(" ")[1]).join("/") }
	}
	function h(x) {
		if (x % 97 === 5) return names();
		if (x % 89 === 7) return h.caller ? h.caller.name : "none";
		if (x % 13 === 4) throw new RangeError("h" + x);
		if (x % 7 === 3) { o._v = x; return o.v }
		return x + String(x).length;
	}
	function f1(x) { try { return h(x) } catch (e) { if (x % 2) throw e; return -1 } }
	function f2(x) { return f3(x) + "" }
	function f3(x) { return h(x + 1) }
	function g(n) {
		var s = "";
		for (var i = 0; i < n; i++) {
			try { s += f1(i) + "," + f2(i) + ";" } catch (e) { s += e.message + ";" }
		}
		return s;
	}
	function drive(n) { var s = ""; for (var j = 0; j < n; j++) s += g(30 + j) + "|"; return s }`
	const src = "g(500) + '#' + drive(12)"
	want := func() string {
		r := newTestRuntime(t, Config{}.withNative(false))
		defer r.Close()
		r.global.setOwnRaw(r.atoms.intern("probe"), Obj(r.newNativeFunc("probe", 0, func(*Runtime, Value, []Value) (Value, error) {
			return Undefined, nil
		})), propDefault)
		if _, err := r.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			return "throws " + err.Error()
		}
		return v.String().Go()
	}()
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			setEpoch, epoch := jitFlushForTest(t), uint64(1000)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			probes, closed := 0, 0
			r.global.setOwnRaw(r.atoms.intern("probe"), Obj(r.newNativeFunc("probe", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
				probes++
				if probes%5 == 0 {
					// Under the levels: the cache flushed, and their callers'
					// code compiled again.
					for _, name := range []string{"f1", "f3", "g"} {
						if e := jitRegEntryNamedForTest(rt, name); e != nil && e.code != nil {
							cl := jitGlobalClosure(rt, name)
							rt.jitRegReopt(cl, rt.jit.regFunction(e))
						}
					}
					epoch += 4 * jitFlushAge
					setEpoch(epoch)
					rt.jit.flush()
				}
				for _, cx := range rt.jit.ssaCtxs[:rt.jit.ctxTop] {
					if cx.Code != 0 && cx.Live == abi.LiveCall {
						if e := rt.jitRegCodeNamed(cx); e != nil && e.code == nil {
							closed++
						}
					}
				}
				return Undefined, nil
			})), propDefault)
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			// drive's calls of g the bridge's, from the handlers.
			for _, name := range []string{"h", "names", "drive"} {
				jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
			}
			v, err := r.Run(compileForTest(t, src))
			got := ""
			if err != nil {
				got = "throws " + err.Error()
			} else {
				got = v.String().Go()
			}
			if got != want {
				i := 0
				for i < len(got) && i < len(want) && got[i] == want[i] {
					i++
				}
				t.Errorf("differs at %d: got %.200s, want %.200s", i, got[max(i-60, 0):], want[max(i-60, 0):])
			}
			if closed != 0 {
				t.Errorf("%d levels' code closed under them", closed)
			}
			if r.jit.jitInDepthOff != 0 {
				t.Errorf("%d levels' frames made at another depth than jitIn's", r.jit.jitInDepthOff)
			}
			ins, fall, att, reg := r.JITInCounts()
			if runtime.GOARCH == "amd64" && ins == 0 {
				t.Errorf("no call made by the handlers: %d %d %d %d", ins, fall, att, reg)
			}
			t.Logf("calls %d, left to Go %d, contexts %d, regions %d, probes %d, refused %v", ins, fall, att, reg, probes, r.JITInRefusals())
		})
	}
}

// TestJITInRebinds has runs Go enters again and again -- a driver's
// calls of optimized code through Function.prototype.call, which Go makes
// -- call functions the handlers run (jitIn), from the run's own level and
// from a native callee's level below it, a throw and a stack trace among
// them: every run's calls are jitIn's from its first, on the native loop
// that runs it, with no call of Go to give a level a native context. Then
// the same levels run under the handlers' frames -- the bridge's entries
// from a driver the handlers run, of the same code in the same contexts,
// and from a callee the handlers run for an optimized run. The frame
// depths jitIn makes the callees' frames at are the ones Go makes the
// levels' at (their depth words'): the interpreter's answers, idle and
// marking, and no depth off.
func TestJITInRebinds(t *testing.T) {
	t.Parallel()
	// The drivers' calls through call are Go's while the drivers run in the
	// interpreter; given baseline code -- QJS_JIT_STRESS's threshold gives it
	// at a first call -- their calls are the owned handlers', which enter the
	// code by the bridge, no run of Go's.
	setTestSwitch(t, func(c *testConfig) { c.jit.noBaseline = true })
	const setup = `
	function c(x) { if (x % 13 === 4) throw new RangeError("c" + x); return x + 1 }
	function stk(x) { try { null.p } catch (e) { return e.stack.split(String.fromCharCode(10)).slice(1, 5).map(l => l.trim().split(" ")[1]).join("/") } }
	function b(x) {
		var t = 0;
		for (var k = 0; k < 1; k++) { try { t += c(x) } catch (e) { if (x % 2) throw e; t -= 1 } }
		if (x % 101 === 7) t += stk(x);
		return t;
	}
	function a(n) {
		var s = "";
		for (var i = 0; i < n; i++) { try { s += b(i * 7 + n) + "," } catch (e) { s += e.message + "," } }
		return s;
	}
	function driveA(n) { var s = ""; for (var j = 0; j < n; j++) s += a.call(null, j % 5 + 1) + ";"; return s }
	function driveB(n) { var s = ""; for (var j = 0; j < n; j++) { try { s += b.call(null, j) + ";" } catch (e) { s += e.message + ";" } } return s }
	function bridged(n) { var s = ""; for (var j = 0; j < n; j++) s += a(j % 3 + 1) + ";"; return s }
	function h(j) { return a(j % 4 + 1) }
	function outer(n) { var s = ""; for (var j = 0; j < n; j++) s += h(j) + b(2 * j) + ";"; return s }`
	const gone = "driveA(300) + '|' + driveB(300)"
	const src = gone + " + '|' + bridged(100) + '|' + outer(100) + '|' + " + gone
	want := jitInWantForTest(t, setup, src)
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			// Its counts are of optimized code's calls, which a forced
			// deoptimization (the stress line's deopt) leaves to the
			// interpreter, its level's frame the handlers', and a compile
			// queued in the background (its background) leaves there for
			// its wait: neither. The stress line's polls stay, which unwind
			// levels the loop goes on with as its frames (jitUnwindBegin).
			r.jitStress.deopt, r.jitStress.background = 0, false
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"c", "stk", "driveA", "driveB", "bridged", "h"} {
				jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
			}
			v, err := r.Run(compileForTest(t, gone))
			if err != nil {
				t.Fatal(err)
			}
			ins0, _, att, _ := r.JITInCounts()
			if (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64") && (att != 0 || ins0 < 1000) {
				t.Errorf("runs Go entered: native contexts given %d, calls by the handlers %d: want none given, the calls the handlers'; %v", att, ins0, r.JITInRefusals())
			}
			v, err = r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got := v.String().Go(); got != want {
				t.Errorf("got %.300s, want %.300s", got, want)
			}
			ins, fall, _, ends := r.JITInCounts()
			_, off := r.JITInRebinds()
			if off != 0 {
				t.Errorf("%d levels' frame depths off Go's", off)
			}
			t.Logf("calls %d, left to Go %d, ended by Go %d, refused %v", ins, fall, ends, r.JITInRefusals())
		})
	}
}

// TestJITInLearnsTargets has a polymorphic site of optimized code -- a
// call of one of three functions the JIT does not take, chosen at each
// turn, with blocks the JIT neither compiles nor inlines -- run in runs
// Go enters again and again, whose native contexts
// jitIn rebinds natively (jitInStaleFrom): each function's first call at
// the site is Go's, which learns it (jitInLearn, jitRegCallSeen), and its
// calls after are the handlers' (jitIn) -- three calls left to Go for
// learning, the site's code learning each target, not its first alone.
func TestJITInLearnsTargets(t *testing.T) {
	t.Parallel()
	const setup = `
	function a(x) { with ({}) { return x + 1 } }
	function b(x) { with ({}) { return x * 2 } }
	function c(x) { with ({}) { return x - 3 } }
	var fs = [a, b, c]
	function site(n) { var s = 0; for (var i = 0; i < n; i++) s += fs[(i * 7 + n) % 3](i); return s }
	function drive(n) { var s = 0; for (var j = 0; j < n; j++) s += site.call(null, 9 + j % 4); return s }`
	const src = "'' + drive(300)"
	want := jitInWantForTest(t, setup, src)
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			// The site's compiles, its function's code and its codes for
			// its loop alike, each of whose call states learns anew.
			compiles := 0
			jitTestSwitch(t, func(c *jitTestConfig) {
				c.tierHook = func(e JITTierEvent) {
					if e.Func.Name == "site" && !e.Deopt {
						compiles++
					}
				}
			})
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"a", "b", "c", "drive"} {
				jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
			}
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got := v.String().Go(); got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			ins, fall, att, reg := r.JITInCounts()
			why := r.JITInRefusals()
			if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
				// Each target's first call at the call site, shared across
				// peeled loop copies, inlined copies, OSR, and recompiles
				// (closureCode.jitCallFB): at most 3 total even under
				// QJS_JIT_STRESS (0 when the initial jitInKnown calls
				// already filled the shared slot).
				const most = 3
				if n := why["left: learning"]; n > most {
					t.Errorf("calls left to Go for learning %d, want at most %d; %v", n, most, why)
				}
				if ins < 2000 {
					t.Errorf("calls made by the handlers %d, want the site's calls after its targets' first", ins)
				}
			}
			// All copies of the site share one JITInSeen slot on the template.
			sites, learned := 0, 0
			if e := jitRegEntryNamedForTest(r, "site"); e != nil && e.code != nil {
				var shared *abi.JITInSeen
				for _, st := range e.code.GoCallStates() {
					if st.JITInSeen == nil || st.JITInSeen[0] == 0 {
						continue
					}
					if shared == nil {
						shared = st.JITInSeen
						for _, x := range shared {
							if x != 0 {
								learned++
							}
						}
					} else if st.JITInSeen != shared {
						t.Errorf("call states at the same site do not share JITInSeen: %p != %p", st.JITInSeen, shared)
					}
					sites++
				}
				if learned != 3 {
					t.Errorf("shared JITInSeen learned %d functions, want 3", learned)
				}
			}
			t.Logf("calls %d, left to Go %d, contexts %d, regions %d, refused %v, site's compiles %d (%d events), call states sharing %d, functions learned %d",
				ins, fall, att, reg, why, jitEntryOfForTest(r, jitClosureOfForTest(t, r, "site")).ssaSerial, compiles, sites, learned)
		})
	}
}

// TestJITInFromInlined has optimized code call functions the handlers run
// (jitIn) from callees it inlined, one and two deep: a result, throws the
// inlined frames catch and the caller's code catches, a stack trace taken
// in the callee, which names the inlined frames between the caller's and
// the callee's, a callee that leaves for Go mid-run, and a recursion
// through the inlined frames past the frame limit, whose RangeError comes
// at the interpreter's depth: the interpreter's answers, idle and marking,
// the calls made by the handlers, none left to Go for being made from an
// inlined frame (jitIn's jitInline), and no frame depth off Go's.
func TestJITInFromInlined(t *testing.T) {
	t.Parallel()
	const setup = `
	var depth = 0
	function h(x) {
		if (x % 13 === 4) throw new RangeError("h" + x);
		if (x % 97 === 5) { try { null.p } catch (e) { return e.stack.split(String.fromCharCode(10)).slice(1, 5).map(l => l.trim().split(" ")[1]).join("/") } }
		return x + String(x).length;
	}
	function f1(x) { try { return h(x) } catch (e) { if (x % 2) throw e; return -1 } }
	function f2(x) { return f3(x) * 2 }
	function f3(x) { return h(x + 1) }
	function rec(n) { depth = n; return n > 1e7 ? 0 : step(n) }
	function step(n) { return recH(n + 1) + 1 }
	function recH(n) { return rec(n) }
	function g(n) {
		var s = "";
		for (var i = 0; i < n; i++) {
			try { s += f1(i) + "," + f2(i) + ";" } catch (e) { s += e.message + ";" }
		}
		return s;
	}
	function deep() { try { rec(0) } catch (e) { return e.constructor.name + (depth > 100 ? " deep" : " shallow") } }`
	const src = "g(400) + '|' + deep()"
	want := jitInWantForTest(t, setup, src)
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
			for _, name := range []string{"h", "recH"} {
				jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
			}
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got := v.String().Go(); got != want {
				i := 0
				for i < len(got) && i < len(want) && got[i] == want[i] {
					i++
				}
				t.Errorf("differs at %d: got %.200s, want %.200s", i, got[max(i-60, 0):], want[max(i-60, 0):])
			}
			ins, fall, att, reg := r.JITInCounts()
			_, off := r.JITInRebinds()
			why := r.JITInRefusals()
			if off != 0 {
				t.Errorf("%d levels' frame depths off Go's", off)
			}
			if (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64") && (ins == 0 || why["missed: inlined frame"] > 10) {
				t.Errorf("calls by the handlers %d, from inlined frames left to Go %d; refused %v", ins, why["missed: inlined frame"], why)
			}
			t.Logf("calls %d, left to Go %d, contexts %d, regions %d, refused %v", ins, fall, att, reg, why)
		})
	}
}

// TestJITFrameStrideAndDepthWord holds what a native recursion's levels
// are now that they run in their run's context: frames one after another
// on the VM's stack. It replaces TestJITContextStride, which held the
// contexts native calls ran in, one a level, a chunk of them made as a
// recursion reached past the last, at abi.Context's size apart -- each
// level's words read and written at the same offsets a stride apart, which
// the stride put on the caches' lines and sets. Those words are each
// level's frame's now (its header, its record), so the stride is the
// frame's: each level's window at its caller's frame's end (mir's
// callFrameSize; the code's frame end past its operands' first,
// jitRegEntry's frameEnd); and each level's depth word (abi.LevelDepth)
// is its caller's one frame and one level on, its low bit clear -- the
// index Go finds the level's view by (jitTopViews). The contexts' own
// words stay apart from them (abi.Context's In), each context's its own.
func TestJITFrameStrideAndDepthWord(t *testing.T) {
	t.Parallel()
	type level struct {
		base, end int
		word      uint64
	}
	var walks [][]level
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "deep" }
		// At each level Go finds (the walk's check at jitWalkLevel), with a
		// view of the level or none (jitRegGoCallFromRun).
		jc.walkCheck = func(r *Runtime, p int) {
			if _, err := jitWalkCheck(r); err != nil {
				panic("vm: the frame records and the contexts differ: " + err.Error())
			}
			if p != jitWalkLevel {
				return
			}
			// The levels from the top of the stretch Go found the level in
			// down, by their frame records, to the run's own -- with a
			// view of the level or none (jitRegGoCallFromRun): each one's
			// depth word at its frame's core, three slots below its
			// frame's end.
			roots := r.jit.regRunWindows()
			r.jitRegLevelTops(func(top jitRegTop) bool {
				if e := top.e; e == nil || e.key.Value() == nil || e.key.Value().Name != "deep" {
					return true
				}
				var walk []level
				base, ok := r.jitStackIndex(top.window)
				stack, cur := top.region, top.e
				for ok && cur != nil && cur.code != nil {
					si, ok2 := r.jitStackIndex(stack)
					if !ok2 {
						break
					}
					end := si + cur.frameEnd()
					walk = append(walk, level{base, end, math.Float64bits(r.stack[end-3].num)})
					w, ok2 := r.jitRegWalk(base)
					if !ok2 {
						break
					}
					if base, ok = r.jitStackIndex(w.window); slices.Contains(roots, base) {
						break
					}
					stack, cur = w.stack, w.e
				}
				walks = append(walks, walk)
				return false
			})
		}
	})
	var rounds []string
	for range 10 {
		rounds = append(rounds, "deep(30)")
	}
	r := jitAgreesForTest(t, "function deep(n) { if (n === 0) return JSON.stringify([n]).length; return 1 + deep(n - 1) }", rounds...)
	deepest := 0
	for _, walk := range walks {
		deepest = max(deepest, len(walk))
		for k := 0; k+1 < len(walk); k++ {
			callee, caller := walk[k], walk[k+1]
			if callee.base != caller.end {
				t.Fatalf("level %d's window at %d, its caller's frame's end at %d", k, callee.base, caller.end)
			}
			if callee.word&1 != 0 || abi.DepthOf(callee.word) != abi.DepthOf(caller.word)+1 || abi.LevelIndexOf(callee.word) != abi.LevelIndexOf(caller.word)+1 {
				t.Fatalf("level %d's depth word %#x, its caller's %#x: want one frame and one level on, the low bit clear", k, callee.word, caller.word)
			}
		}
		if n := len(walk); n != 0 && abi.LevelIndexOf(walk[n-1].word) != 1 {
			t.Fatalf("the run's callee is level %d of its run, want 1", abi.LevelIndexOf(walk[n-1].word))
		}
	}
	if deepest < 20 {
		t.Fatalf("no recursion of native calls walked deeper than %d levels", deepest)
	}
	seen := map[uintptr]bool{}
	for i, c := range r.jit.ssaCtxs {
		if c.In == 0 || seen[c.In] || !jitInsHeld(r, c.In) {
			t.Fatalf("context %d: In words %#x, nil, another context's or not held", i, c.In)
		}
		seen[c.In] = true
		if at := c.In; at >= uintptr(unsafe.Pointer(c)) && at < uintptr(unsafe.Pointer(c))+unsafe.Sizeof(abi.Context{}) {
			t.Fatalf("context %d: its In words inside it", i)
		}
	}
}

// TestJITInMakeFramesDoesNotPinOuterRun has an outer run's native callee
// call a function by the handlers (jitIn), which calls an inner run whose
// own native callee pins code on goPinned via a call of Go and then reads
// a TypeError's stack (jitMakeLazyFrames -> jitInMakeFrames) while the
// inner run is still active; once the inner run leaves and unpins its own
// slice of goPinned, the outer jitIn callee reads a stack again and leaves
// through jitInEnd. Pinning the outer run's levels inside jitInMakeFrames
// put its pins above the inner run's and left its pinnedAt past goPinned's
// end, panicking in jitRegPinLevel and jitGoUnpin.
func TestJITInMakeFramesDoesNotPinOuterRun(t *testing.T) {
	t.Parallel()
	const setup = `
	function trace() {
		try { null.p } catch (e) {
			return e.stack.split(String.fromCharCode(10)).slice(1, 7).map(l => l.trim().split(" ")[1]).join("/")
		}
	}
	function innerCallee(x) {
		var a = pinHost(x);
		var b = trace();
		return a + ":" + b;
	}
	function innerRoot(x) {
		var s = "";
		for (var i = 0; i < 2; i++) s = innerCallee(x + i);
		return s;
	}
	function bridgeCallee(x) {
		var a = [x].map(innerRoot)[0];
		var b = trace();
		if (x % 3 === 0) throw new RangeError("bc" + x);
		return a + "|" + b;
	}
	function outerMid2(x) {
		var s = "";
		for (var i = 0; i < 1; i++) {
			try { s = bridgeCallee(x) } catch (e) { s = e.message }
		}
		return s;
	}
	function outerMid1(x) {
		var s = "";
		for (var i = 0; i < 1; i++) s = outerMid2(x);
		return s;
	}
	function outerRoot(n) {
		var out = "";
		for (var i = 0; i < n; i++) out += outerMid1(i) + ";";
		return out;
	}`
	run := func(t *testing.T, jitOn, tier bool) (string, [4]uint64, *Runtime) {
		t.Helper()
		var setEpoch func(uint64)
		var epoch uint64
		if jitOn {
			setEpoch, epoch = jitFlushForTest(t), 1000
		}
		if jitOn {
			setTestSwitch(t, func(c *testConfig) { c.jit.noBaseline = !tier })
		}
		cfg := Config{JIT: jitOn}.withNative(jitOn)
		r := newTestRuntime(t, cfg)
		if jitOn {
			r.SetJITWarmUp(1, 1)
		}
		r.global.setOwnRaw(r.atoms.intern("pinHost"), Obj(r.newNativeFunc("pinHost", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
			if jitOn && len(args) > 0 && args[0].IsNumber() && int(args[0].num)%17 == 5 {
				epoch += 4 * jitFlushAge
				setEpoch(epoch)
				rt.jit.flush()
			}
			return args[0], nil
		})), propDefault)
		if _, err := r.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
		if jitOn {
			for _, name := range []string{"bridgeCallee", "trace"} {
				jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
			}
		}
		v, err := r.Run(compileForTest(t, "outerRoot(80)"))
		if err != nil {
			t.Fatal(err)
		}
		var n [4]uint64
		n[0], n[1], n[2], n[3] = r.JITInCounts()
		return v.String().Go(), n, r
	}
	want, _, wantRT := run(t, false, false)
	wantRT.Close()
	for _, tc := range []struct{ tier, marking bool }{{true, false}, {true, true}, {false, false}, {false, true}} {
		t.Run(fmt.Sprintf("baselineTier=%v/marking=%v", tc.tier, tc.marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, tc.marking)
			if tc.marking {
				jitMarkingForTest(t)
			}
			got, n, r := run(t, true, tc.tier)
			defer r.Close()
			if got != want {
				t.Errorf("got %.200s, want %.200s", got, want)
			}
			if (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64") && (n[0] == 0 || r.jit.jitInMadeLevels == 0) {
				t.Errorf("no call made by the handlers, or no frames of one made by Go: counts %v, levels made %d", n, r.jit.jitInMadeLevels)
			}
			if len(r.jit.goPinned) != 0 || len(r.jit.regRetired) != 0 {
				t.Errorf("left %d pinned, %d retired", len(r.jit.goPinned), len(r.jit.regRetired))
			}
			t.Logf("calls %d, left to Go %d, contexts %d, ends %d", n[0], n[1], n[2], n[3])
		})
	}
}

// TestJITInEndTailCallKeepsCallerWindow has a native callee's level (past
// tailCallDepth) keep its receiver and locals live across a jitIn call to
// a strict function that ends in a tail call -- both one that cannot reuse
// the frame in place (errTailCall -> regTailRest, calling a function that
// keeps arguments) and one whose tail callee has optimized code
// (errRegRestart -> regRerun, which in turn ends in errTailCall). Before
// jitInEnd restored r.stackTop to the calling level's InBaseTop, nativePop
// left r.stackTop at the loop's base frame's stack top, below the native
// callee's register window, so the tail callee's frame overwrote the
// calling level's live receiver and locals (Web Tooling Benchmark's acorn,
// babel and buble).
func TestJITInEndTailCallKeepsCallerWindow(t *testing.T) {
	t.Parallel()
	const setup = `
	function clobberArgs(a, b, c) {
		var r0 = { bad: 1 }, r1 = { bad: 2 }, r2 = { bad: 3 }, r3 = { bad: 4 };
		var r4 = 111, r5 = 222, r6 = 333, r7 = 444;
		return arguments.length + a + b + c + r0.bad + r1.bad + r2.bad + r3.bad + r4 + r5 + r6 + r7;
	}
	function optTail(x) {
		"use strict";
		var s = x + 1;
		for (var i = 0; i < 2; i++) s += i;
		return clobberArgs(s, x, 3);
	}
	function jitInTailArgs(x) {
		"use strict";
		return clobberArgs(x, x + 1, x + 2);
	}
	function jitInTailOpt(x) {
		"use strict";
		return optTail(x);
	}
	function Parser(id) {
		this.id = id;
		this.tag = "P" + id;
		this.options = { ecmaVersion: 9 };
	}
	Parser.prototype.mid = function(x, d, afterLeft) {
		var a = x + 10, b = x + 20, c = this.tag, k1 = x + 1, k2 = x + 2, k3 = x + 3, k4 = x + 4;
		var r1, r2;
		if (d > 0) {
			r1 = this.mid(x, d - 1, afterLeft);
			r2 = "";
		} else {
			r1 = jitInTailArgs(x);
			r2 = jitInTailOpt(x);
			if (x % 7 === 3) {
				// Force an exit to the interpreter, which reads this and afterLeft
				// from mid's register window on r.stack.
				this["dyn_" + (x % 3)] = x;
			}
		}
		if (afterLeft) return afterLeft.call(this, r1 + r2);
		return this.tag + ":" + this.options.ecmaVersion + ":" + a + ":" + b + ":" + c + ":" + k1 + ":" + k2 + ":" + k3 + ":" + k4 + ":" + r1 + ":" + r2;
	};
	Parser.prototype.root = function(n) {
		var s = "";
		for (var i = 0; i < n; i++) s += this.mid(i, 2) + ";";
		return s;
	};
	function deep(d, p, n) {
		if (d > 0) return deep(d - 1, p, n);
		return p.root(n);
	}`
	const src = "deep(36, new Parser(7), 60)"
	want := jitInWantForTest(t, setup, src)
	for _, tier := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("baselineTier=%v/marking=%v", tier, marking), func(t *testing.T) {
				t.Parallel()
				setTestSwitch(t, func(c *testConfig) { c.jit.noBaseline = !tier })
				nativeMarking(t, marking)
				if marking {
					jitMarkingForTest(t)
				}
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				r.SetJITWarmUp(1, 1)
				if _, err := r.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"jitInTailArgs", "jitInTailOpt", "clobberArgs", "deep"} {
					jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
				}
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				if got := v.String().Go(); got != want {
					t.Errorf("got %.200s, want %.200s", got, want)
				}
				ins, fall, att, ends := r.JITInCounts()
				if (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64") && (ins == 0 || ends == 0 || r.jit.jitInEndRuns == 0) {
					t.Errorf("expected jitIn calls and jitInEnd completions, some a tail call or a frame run again: calls %d, left %d, contexts %d, ends %d, run again or tail calls %d", ins, fall, att, ends, r.jit.jitInEndRuns)
				}
				t.Logf("calls %d, left to Go %d, contexts %d, ends %d", ins, fall, att, ends)
			})
		}
	}
}

// A level whose callee jitIn runs, its call made from frames its code
// inlined, that is a native callee's -- Go reads it through its view --
// has the inlined frames made, where Go reads the frames below (a stack
// trace in the callee), from the depth jitIn made the callee's frame at:
// the run's context's In words (jitInInlineFrames). The view's In words
// are its own context's, left by whatever jitIn last ran there: laid at
// that depth, the frames went over the live frames of the calls above,
// and the handlers returned into another's (Web Tooling's acorn faulted
// in the baseline tier's dispatch; here, the stack's top was left below
// a frame's registers). B.prototype.m, which the code never compiles, is
// jitIn's callee, called from f2 inlined in g, a native callee of
// drive's run. Every answer is the interpreter's, the stack traces'
// among them, with the native handlers and the Go table, under the
// baseline tier's stress, marking or not.
func TestJITInFromInlinedOfNativeCallee(t *testing.T) {
	t.Parallel()
	const setup = `
	class A { m(x) { return x + String(x).length } }
	class B { m(x) { return new Error("t").stack.split(String.fromCharCode(10)).slice(1, 6).map(l => l.trim().split(" ")[1]).join("/") } }
	var a = new A(), b = new B(), bm = B.prototype.m
	function f2(o, x) { return o.m(x) }
	function g(i) { var s = ""; for (var k = 0; k < 2; k++) s += f2((i + k) % 7 === 3 ? b : a, i + k) + ","; return s }
	function drive(n) { var s = ""; for (var i = 0; i < n; i++) s += g(i) + ";"; return s }
	function outer(n) { var s = ""; for (var i = 0; i < n; i++) s += "x".replace(/x/, () => Reflect.apply(drive, null, [4])); return s }
	function nest(k, n) { return k === 0 ? Reflect.apply(drive, null, [n]) : "<" + nest(k - 1, n) }`
	// outer's loop runs drive from a call of Go, a run in the context past
	// outer's, its jitIn's words that context's, shallow; nest later runs
	// drive deep in the stack, g its native callee, whose view is in that
	// same context.
	const src = "outer(20) + '|' + nest(30, 60) + '|' + nest(50, 40)"
	want := jitInWantForTest(t, setup, src)
	for _, c := range []struct {
		native, marking bool
		blStress        int32
	}{{true, false, 0}, {true, true, 0}, {false, false, 0}, {true, false, 3}} {
		t.Run(fmt.Sprintf("native=%v,marking=%v,blstress=%d", c.native, c.marking, c.blStress), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, c.marking)
			if c.marking {
				jitMarkingForTest(t)
			}
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "g" }
				if c.blStress != 0 {
					jc.blStress = c.blStress
				}
			})
			r := newTestRuntime(t, Config{JIT: true}.withNative(c.native))
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			jitClosureOfForTest(t, r, "bm").closureCode.jitRegRefused = true
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got := v.String().Go(); got != want {
				i := 0
				for i < len(got) && i < len(want) && got[i] == want[i] {
					i++
				}
				t.Errorf("differs at %d: got %.200s, want %.200s", i, got[max(i-60, 0):], want[max(i-60, 0):])
			}
		})
	}
}

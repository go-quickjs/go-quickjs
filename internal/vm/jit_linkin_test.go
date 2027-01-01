//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"errors"
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// jitHandlerCallsForTest is how many calls of callees with no optimized
// code the optimizing tier's code made by the handlers: a call of Go's,
// jitIn's, and a native call's, linkIn's, or a call in tail position's,
// linkTail's.
func (r *Runtime) jitHandlerCallsForTest() uint64 {
	ins, _, _, _ := r.JITInCounts()
	links, tails, _ := r.JITLinkCounts()
	return ins + links + tails
}

// linkInRunForTest runs setup, then src twice, in a runtime that runs the
// JIT, every function warmed up at its first call (SetJITWarmUp), so that
// src's functions are compiled and their calls of callees native calls;
// then has the cache let go of the code of the functions named in letGo,
// whose links native callers call them through then have no entry. It does
// both twice: a caller may inline a callee and have a guard of the inlined
// body fail only once the callee's own code is let go of, and its code is
// then let go of too, to be made again while the warm-up is still short,
// in the second round. Then it keeps them all from being compiled again (a
// warm-up past the runs), and runs src runs times more: the last answer,
// and how many native calls of them the handlers made (linkIn), how many
// calls in tail position of them they made in their callers' place
// (linkTail), and how many of their frames Go ended (JITLinkCounts) --
// and, where marking, with native code and the handlers seeing the
// collector marking (jitMarkingForTest, nativeMarking).
func linkInRunForTest(t *testing.T, marking bool, setup, src string, runs int, letGo ...string) (got string, ins, tails, ends uint64) {
	t.Helper()
	if marking {
		jitMarkingForTest(t)
	}
	nativeMarking(t, marking)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	// The callees must stay without code once let go of, which the stress
	// modes' compiles at a first call (QJS_JIT_STRESS) would undo.
	r.jitStress = jitStressConfig{}
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	for round := range 2 {
		for range 2 {
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range letGo {
			e := regEntryNamedForTest(r, name)
			if e == nil && round > 0 {
				continue // Run only inlined since.
			}
			if e == nil {
				// The precondition of the runs after: each callee let go of
				// had code of its own to let go of.
				countFatalf(t, "%s has no code to let go of: the setup did not compile it on its own", name)
				continue
			}
			r.jit.regLetGo(r.jitRegKeyOf(jitGlobalClosureForTest(r, name)), e)
		}
	}
	r.SetJITWarmUp(0xffff, 0xffff)
	ins0, tails0, ends0 := r.JITLinkCounts()
	for range runs {
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			got = "throws " + err.Error()
		} else {
			got = r.strGo(v.String())
		}
	}
	ins, tails, ends = r.JITLinkCounts()
	return got, ins - ins0, tails - tails0, ends - ends0
}

// linkInSetupForTest is the functions of the linkIn tests: seven callees,
// called by a site of a function and by one of a method
// that meet more of them than a call learns (jitCallTargets) -- generic
// calls, whose callees' code the tests let go of: a plain one, one that loops,
// one that calls Go, one that throws, one that catches what another
// throws, and one that answers its stack trace -- and a caller of each
// kind.
const linkInSetupForTest = `
	function f0(x) { return x + 1 }
	function f1(x, y) { return (x | 0) * 2 + (y === undefined ? 0 : 1000) }
	function f2(x) { var t = 0; for (var k = 0; k < 3; k++) t += x; return t }
	function f3(x) { return String(x).length + Math.max(x, 3) }
	function f4(x) { if (x % 50 === 7) throw new RangeError("t" + x); if (x % 61 === 3) null.p; return x - 1 }
	function f5(x) { try { return f4(x) } catch (e) { return this.k === undefined ? -1 : -this.k } }
	function f6(x) { return x === 399 ? new Error("s").stack : x }
	var fs = [f0, f1, f2, f3, f4, f5, f6]
	var os = fs.map(function (f, i) { return { k: i, m: f } })
	function plain(n) {
		var s = 0, t = "";
		for (var i = 0; i < n; i++) {
			try { s += fs[i % 7](i) } catch (e) { t += e.constructor.name + e.message + "," }
		}
		return s + ":" + t;
	}
	function method(n) {
		var s = 0, t = "";
		for (var i = 0; i < n; i++) {
			try { s += os[i % 7].m(i, i & 1 ? undefined : 1) } catch (e) { t += e.constructor.name + e.message + "," }
		}
		return s + ":" + t;
	}
	function outer(n) { try { return plain(n) + method(n) } catch (e) { return "outer " + e.message } }`

// TestJITLinkInCalls has optimized code make native calls of functions
// with no optimized code -- generic calls, plain and a method's, the
// callee's link with no entry -- which the handlers make (linkIn), the
// callees' returns going on at the calls' continuations (linkBack): plain
// returns, a callee that calls Go, throws caught at the caller's try and
// in the callee, a stack trace taken in the callee, and the callees'
// frames Go ends for a throw (jitLinkInEnd): the interpreter's answers,
// idle and marking, with calls made by linkIn.
func TestJITLinkInCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	letGo := []string{"f0", "f1", "f2", "f3", "f4", "f5", "f6"}
	// Each callee warmed on its own, called twice from the script's top
	// level, so that it has code to let go of whatever its callers'
	// compiles inline: plain's and method's inline f0 to f2, and a callee
	// run only inlined gets no code of its own.
	setup := linkInSetupForTest + `
	f0(1); f0(1); f1(1); f1(1); f2(1); f2(1); f3(1); f3(1);
	f4(1); f4(1); f5(1); f5(1); f6(1); f6(1);`
	for _, src := range []string{"plain(400)", "method(400)", "outer(400)"} {
		want := jitInWantForTest(t, setup, src)
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", src, marking), func(t *testing.T) {
				t.Parallel()
				got, ins, _, ends := linkInRunForTest(t, marking, setup, src, 4, letGo...)
				if got != want {
					t.Errorf("got %s, want %s", got, want)
				}
				if ins == 0 || ends == 0 {
					countErrorf(t, "%d calls made by linkIn, %d of the callees' frames ended by Go; want some of each", ins, ends)
				}
				t.Logf("linkIn calls %d, frames Go ended %d", ins, ends)
			})
		}
	}
}

// TestJITLinkInNested has a native callee's level -- plain and method,
// called natively by nest's code, nothing inlined -- make the native calls
// of functions with no optimized code linkIn makes: the callees' frames
// past the levels below theirs, a stack trace through both levels, throws
// to the native callee's try and through it to nest's: the interpreter's
// answers, idle and marking, with calls made by linkIn.
func TestJITLinkInNested(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = linkInSetupForTest + `
	function nest(n) {
		var t = "";
		for (var j = 0; j < 2; j++) { try { t += plain(n) + "|" + method(n) + "|" } catch (e) { t += "nest " + e.message } }
		return t;
	}`
	letGo := []string{"f0", "f1", "f2", "f3", "f4", "f5", "f6"}
	want := jitInWantForTest(t, setup, "nest(400)")
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			regNoInline(t)
			got, ins, _, ends := linkInRunForTest(t, marking, setup, "nest(400)", 3, letGo...)
			if got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			if ins == 0 || ends == 0 {
				countErrorf(t, "%d calls made by linkIn, %d of the callees' frames ended by Go; want some of each", ins, ends)
			}
			t.Logf("linkIn calls %d, frames Go ended %d", ins, ends)
		})
	}
}

// TestJITLinkInHalted stops the script (Halt) in a callee of a generic
// call whose callees' code the cache let go of, which linkIn runs until Go
// compiles them for their native caller again, at a back edge of its loop:
// the stop's error from the run, and then the same calls run again with
// the interpreter's answer -- the tiers agreeing after an interrupt, idle
// and marking.
func TestJITLinkInHalted(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = linkInSetupForTest + `
	var stopAt = -1;
	function fh(x) { if (x === stopAt) halt(); var t = 0; for (var k = 0; k < 3; k++) t += x; return t }
	var gs = [f0, f1, f2, f3, f5, f6, fh];
	function stops(n) { var s = 0; for (var i = 0; i < n; i++) s += gs[i % 7](i) | 0; return "" + s }`
	halt := func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		rt.Halt(errors.New("halted"))
		return Undefined, nil
	}
	wr := newTestRuntime(t, Config{}.withNative(false))
	defer wr.Close()
	if err := wr.SetProp(Obj(wr.Global()), wr.Intern("halt"), wr.NewFunction("halt", 0, halt)); err != nil {
		t.Fatal(err)
	}
	if _, err := wr.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	wv, err := wr.Run(compileForTest(t, "stops(400)"))
	if err != nil {
		t.Fatal(err)
	}
	want := wr.strGo(wv.String())
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			nativeMarking(t, marking)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			if err := r.SetProp(Obj(r.Global()), r.Intern("halt"), r.NewFunction("halt", 0, halt)); err != nil {
				t.Fatal(err)
			}
			// As linkInRunForTest's: no stress mode's compiles.
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(1, 1)
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if _, err := r.Run(compileForTest(t, "stops(400)")); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"f0", "f1", "f2", "f3", "f4", "f5", "f6", "fh"} {
				// Each callee's code, where it has some, let go of.
				if e := regEntryNamedForTest(r, name); e != nil {
					r.jit.regLetGo(r.jitRegKeyOf(jitGlobalClosureForTest(r, name)), e)
				}
			}
			r.SetJITWarmUp(0xffff, 0xffff)
			ins0, _, _ := r.JITLinkCounts()
			if _, err := r.Run(compileForTest(t, "stopAt = 202; stops(400)")); err == nil || err.Error() != "halted" {
				t.Errorf("halted run: %v, want halted", err)
			}
			ins1, _, _ := r.JITLinkCounts()
			r.ClearStop()
			for k := range 2 {
				v, err := r.Run(compileForTest(t, "stopAt = -1; stops(400)"))
				if err != nil {
					t.Fatalf("run %d after the stop: %v", k, err)
				}
				if got := r.strGo(v.String()); got != want {
					t.Errorf("run %d after the stop: got %s, want %s", k, got, want)
				}
			}
			if ins1 == ins0 {
				countErrorf(t, "no call made by linkIn before the stop")
			}
			t.Logf("linkIn calls %d before the stop", ins1-ins0)
		})
	}
}

// linkTailSetupForTest is the functions of the linkTail tests, strict: a
// generic call in tail position of seven callees and a method's of them
// -- a plain one, one that loops, one that calls Go, one that throws, one
// that catches what another throws, one that answers its stack trace's
// length, one that answers its this' -- made deep in the stack, in a
// native callee's level (step) called by one with no call in tail
// position (deep), so that the interpreter gives step's frame up for each.
const linkTailSetupForTest = `"use strict";
	function g0(x) { return x + 1 }
	function g1(x, y) { return (x | 0) * 2 + (y === undefined ? 0 : 1000) }
	function g2(x) { var t = 0; for (var k = 0; k < 3; k++) t += x; return t }
	function g3(x) { return String(x).length + Math.max(x, 3) }
	function g4(x) { if (x % 50 === 7) throw new RangeError("t" + x); if (x % 61 === 3) null.p; return x - 1 }
	function g5(x) { try { return g4(x) } catch (e) { return this === undefined ? -1 : -this.k } }
	function g6(x) { return x % 97 === 5 ? new Error("s").stack.split("\n").length * 100000 : (this === undefined ? x : x + this.k) }
	var gs = [g0, g1, g2, g3, g4, g5, g6]
	var os = gs.map(function (g, i) { return { k: i, m: g } })
	function step(i) { return gs[i % 7](i) }
	function stepm(i) { return os[i % 7].m(i, i & 1 ? undefined : 1) }
	function deep(d, i, m) {
		if (d > 0) { var v = deep(d - 1, i, m); return v + 0 }
		var w = m ? stepm(i) : step(i);
		return w;
	}
	function run(n, m) {
		var s = 0, t = "";
		for (var i = 0; i < n; i++) {
			try { s += deep(40, i, m) } catch (e) { t += e.constructor.name + e.message + "," }
		}
		return s + ":" + t;
	}`

// TestJITLinkTailCalls has a native callee's optimized code deep in the
// stack make calls in tail position of functions with no optimized code --
// generic, plain and a method's, the callee's link with no entry -- which
// give its frame up and which the handlers make in its caller's call's
// place (linkTail), the callees' returns going on at that call's
// continuation (linkBack): plain returns, a callee that calls Go, throws
// caught at the caller's caller's try and in the callee, a stack trace
// taken in the callee, a method's this, and the callees' frames Go ends
// for a throw (jitLinkInEnd): the interpreter's answers, idle and marking,
// with calls made by linkTail.
func TestJITLinkTailCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	letGo := []string{"g0", "g1", "g2", "g3", "g4", "g5", "g6"}
	for _, src := range []string{"run(400, false)", "run(400, true)"} {
		want := jitInWantForTest(t, linkTailSetupForTest, src)
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", src, marking), func(t *testing.T) {
				t.Parallel()
				regNoInline(t)
				got, _, tails, ends := linkInRunForTest(t, marking, linkTailSetupForTest, src, 3, letGo...)
				if got != want {
					t.Errorf("got %s, want %s", got, want)
				}
				if tails == 0 || ends == 0 {
					countErrorf(t, "%d calls in tail position made by linkTail, %d of the callees' frames ended by Go; want some of each", tails, ends)
				}
				t.Logf("linkTail calls %d, frames Go ended %d", tails, ends)
			})
		}
	}
}

// TestJITLinkTailRefusedFloats has calls in tail position deep in the
// stack whose twelve operands are numbers the code keeps in float
// registers, of callees with no optimized code -- strict ones, which
// linkTail makes, and sloppy ones, which it refuses (the interpreter's
// regTailGives), going on at the call's exit with every register as it
// was, the float registers among them, which the exit reads the operands
// from: the interpreter's answers, idle and marking.
func TestJITLinkTailRefusedFloats(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
	function s0(a, b, c, d, e, f, g, h, i, j, k, l) { return a + b * 2 + c * 3 + d * 4 + e * 5 + f * 6 + g * 7 + h * 8 + i * 9 + j * 10 + k * 11 + l * 12 }
	function s1(a, b, c, d, e, f, g, h, i, j, k, l) { return a * 12 + b * 11 + c * 10 + d * 9 + e * 8 + f * 7 + g * 6 + h * 5 + i * 4 + j * 3 + k * 2 + l }
	function s2(a, b, c, d, e, f, g, h, i, j, k, l) { return a - b + c - d + e - f + g - h + i - j + k - l }
	function s3(a, b, c, d, e, f, g, h, i, j, k, l) { "use strict"; return a + b - c + d - e + f - g + h - i + j - k + l }
	function s4(a, b, c, d, e, f, g, h, i, j, k, l) { "use strict"; return (a + b + c + d) * (e + f + g + h) - (i + j + k + l) }
	function s5(a, b, c, d, e, f, g, h, i, j, k, l) { "use strict"; return a * b - c * d + e * f - g * h + i * j - k * l }
	function s6(a, b, c, d, e, f, g, h, i, j, k, l) { return Math.max(a, b, c, d, e, f) - Math.min(g, h, i, j, k, l) }
	var ss = [s0, s1, s2, s3, s4, s5, s6]
	function stepf(i) {
		"use strict";
		var x = i * 0.5;
		return ss[i % 7](x, x * 1.5, x * 2.5, x + 0.25, x - 0.75, x * x, x / 3, x + 1.125, x * 0.3, x - 2.5, x * 7.25, x + 9.5);
	}
	function deepf(d, i) {
		if (d > 0) { var v = deepf(d - 1, i); return v + 0 }
		var w = stepf(i);
		return w;
	}
	function runf(n) { var s = 0; for (var i = 0; i < n; i++) s += deepf(40, i); return "" + s }`
	letGo := []string{"s0", "s1", "s2", "s3", "s4", "s5", "s6"}
	want := jitInWantForTest(t, setup, "runf(400)")
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			regNoInline(t)
			got, _, tails, _ := linkInRunForTest(t, marking, setup, "runf(400)", 3, letGo...)
			if got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			if tails == 0 {
				countErrorf(t, "no call in tail position made by linkTail")
			}
			t.Logf("linkTail calls %d", tails)
		})
	}
}

// TestJITLinkInOperandsNotContexts collects in a callee linkIn runs, with a
// word in the operands of its caller's context that is no value: where a
// string's routine, whose scratch they are, leaves one before the call. The
// call has its operands in the callee's window, and the collection reads
// none of the context's, though the call's description counts some.
func TestJITLinkInOperandsNotContexts(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// More callees than a call learns, each of which collects.
	const setup = `
	function g0(x) { probe(); return x }
	function g1(x) { probe(); return x + 1 }
	function g2(x) { probe(); return x + 2 }
	function g3(x) { probe(); return x + 3 }
	function g4(x) { probe(); return x + 4 }
	function g5(x) { probe(); return x + 5 }
	function g6(x) { probe(); return x + 6 }
	var gs = [g0, g1, g2, g3, g4, g5, g6];
	function probes(n) { var s = 0; for (var i = 0; i < n; i++) s += gs[i % 7](i); return "" + s }
	for (const g of gs) { g(1); g(1) }`
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.jitStress = jitStressConfig{} // the callees stay without code (linkInRunForTest)
	r.SetJITWarmUp(1, 1)
	put, linked := false, 0
	r.objSetOwnRaw(r.global, r.atoms.intern("probe"), Obj(r.newNativeFunc("probe", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		for _, c := range rt.jit.ssaCtxs {
			if !put || c.In == 0 || c.Ins().InLinkRet == 0 {
				continue
			}
			linked++
			// Inside an object: no object begins there.
			for i := range c.GoArgs {
				c.GoArgs[i].Num = uint64(heap.TagObject) | uint64(rt.global) + 1
			}
		}
		if put {
			collectApart(rt)
		}
		return Undefined, nil
	})), propDefault)
	run := func(src string) string {
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	run(setup)
	for range 2 {
		run("probes(400)")
		run("probes(400)")
		for _, name := range []string{"g0", "g1", "g2", "g3", "g4", "g5", "g6"} {
			if e := regEntryNamedForTest(r, name); e != nil {
				r.jit.regLetGo(r.jitRegKeyOf(jitGlobalClosureForTest(r, name)), e)
			}
		}
	}
	r.SetJITWarmUp(0xffff, 0xffff)
	want := jitInWantForTest(t, "function probe() {}"+setup, "probes(400)")
	put = true
	if got := run("probes(400)"); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if linked == 0 {
		countErrorf(t, "no collection came in a call linkIn made")
	}
}

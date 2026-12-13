//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"errors"
	"fmt"
	"testing"
)

// jitHandlerCallsForTest is how many calls of callees with no optimized
// code the optimizing tier's code made by the handlers: a call of Go's,
// jitIn's, and a native call's, linkIn's.
func (r *Runtime) jitHandlerCallsForTest() uint64 {
	ins, _, _, _ := r.JITInCounts()
	links, _ := r.JITLinkCounts()
	return ins + links
}

// linkInRunForTest runs setup, then src twice, in a runtime that runs the
// JIT, every function warmed up at its first call (SetJITWarmUp), so that
// src's functions are compiled and their calls of callees native calls;
// then has the cache let go of the code of the functions named in letGo,
// whose links native callers call them through then have no entry, and
// keeps them from being compiled again (a warm-up past the runs); and runs
// src runs times more: the last answer, and how many native calls of them
// the handlers made (linkIn) and how many of their frames Go ended
// (JITLinkCounts) -- and, where marking, with native code and the handlers
// seeing the collector marking (jitMarkingForTest, nativeMarking).
func linkInRunForTest(t *testing.T, marking bool, setup, src string, runs int, letGo ...string) (string, uint64, uint64) {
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
	for range 2 {
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range letGo {
		e := regEntryNamedForTest(r, name)
		if e == nil {
			t.Fatalf("%s has no code", name)
		}
		r.jit.regLetGo(r.jitRegKeyOf(jitGlobalClosureForTest(r, name)), e)
	}
	r.SetJITWarmUp(0xffff, 0xffff)
	ins0, ends0 := r.JITLinkCounts()
	var got string
	for range runs {
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			got = "throws " + err.Error()
		} else {
			got = v.String().Go()
		}
	}
	ins, ends := r.JITLinkCounts()
	return got, ins - ins0, ends - ends0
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
	for _, src := range []string{"plain(400)", "method(400)", "outer(400)"} {
		want := jitInWantForTest(t, linkInSetupForTest, src)
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", src, marking), func(t *testing.T) {
				t.Parallel()
				got, ins, ends := linkInRunForTest(t, marking, linkInSetupForTest, src, 4, letGo...)
				if got != want {
					t.Errorf("got %s, want %s", got, want)
				}
				if ins == 0 || ends == 0 {
					t.Errorf("%d calls made by linkIn, %d of the callees' frames ended by Go; want some of each", ins, ends)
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
			got, ins, ends := linkInRunForTest(t, marking, setup, "nest(400)", 3, letGo...)
			if got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			if ins == 0 || ends == 0 {
				t.Errorf("%d calls made by linkIn, %d of the callees' frames ended by Go; want some of each", ins, ends)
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
	want := wv.String().Go()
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
			ins0, _ := r.JITLinkCounts()
			if _, err := r.Run(compileForTest(t, "stopAt = 202; stops(400)")); err == nil || err.Error() != "halted" {
				t.Errorf("halted run: %v, want halted", err)
			}
			ins1, _ := r.JITLinkCounts()
			r.ClearStop()
			for k := range 2 {
				v, err := r.Run(compileForTest(t, "stopAt = -1; stops(400)"))
				if err != nil {
					t.Fatalf("run %d after the stop: %v", k, err)
				}
				if got := v.String().Go(); got != want {
					t.Errorf("run %d after the stop: got %s, want %s", k, got, want)
				}
			}
			if ins1 == ins0 {
				t.Error("no call made by linkIn before the stop")
			}
			t.Logf("linkIn calls %d before the stop", ins1-ins0)
		})
	}
}

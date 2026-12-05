//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// loopFramesSetup are the functions of the native loop's frames tests:
// compiled callees the interpreter's handlers call by the bridge (caller is
// kept from the optimizing tier), each leaving its code for Go on some of
// its calls -- a call of Go, a host exit, a guard that fails late -- and
// what Go's readers of the frames see from under them: a stack trace,
// Function.caller, a throw, a generator's resumptions, calls in tail
// position, the frame limit.
const loopFramesSetup = `
"use strict";
var log = [];
function names(e) {
	var s = String(e.stack).split("\n"), out = [];
	for (var i = 1; i < s.length && out.length < 6; i++) {
		var m = /at ([^ (]+)/.exec(s[i]);
		out.push(m ? m[1] : "?");
	}
	return out.join(">");
}
function probe(k) { return names(new Error("p" + k)) }
function host(x) { var t = 0; for (var k = 0; k < 20; k++) t += k; return t + String(x).length }
function leaves(x, o) { var t = 0; for (var k = 0; k < 3; k++) t += o.v; if (x % 50 === 7) log.push(probe(x)); return t }
function deopt(x) { var t = 0; for (var k = 0; k < 3; k++) t += x * 2; return t }
function thrower(x) { var t = 0; for (var k = 0; k < 3; k++) t += k; if (x % 40 === 3) throw new TypeError("t" + x); return t }
function catcher(x) { var t = 0; for (var k = 0; k < 2; k++) { try { t += thrower(x + k) } catch (e) { t += e.message.length } } return t }
function* gen(n) { for (var k = 0; k < n; k++) yield k }
function genSum(n) { var t = 0; for (var v of gen(n)) t += v; return t }
function tailA(n, t) { if (n === 0) return t; return tailB(n - 1, t + 1) }
function tailB(n, t) { for (var k = 0; k < 1; k++) t += 0; return tailA(n, t) }
function depth(n) { try { return depth(n + 1) } catch (e) { return e instanceof RangeError ? n : -1 } }
function caller(n) {
	var s = 0, notes = [];
	var o = { v: 1 };
	for (var i = 0; i < n; i++) {
		if (i === n - 20) o = { w: 0, v: 2 };
		s += host(i) + leaves(i, o) + deopt(i === n - 10 ? 0.5 : i) + catcher(i) + genSum(i % 5) + tailA(i % 7, 0);
		if (i % 97 === 5) notes.push(probe(i));
		if (i % 50 === 9) try { thrower(3) } catch (e) { notes.push(e.constructor.name + ":" + names(e)) }
	}
	notes.push(sloppyCaller());
	var d1 = depth(0), d2 = depth(0);
	notes.push("depth " + d1 + " " + d2);
	return s + "|" + notes.join(";") + "|" + log.join(";");
}`

// loopSloppySetup is what reads Function.caller, which a strict function
// may not: sloppy code of its own.
const loopSloppySetup = `
function sloppyCaller() { return sloppyProbe() }
function sloppyProbe() { return sloppyProbe.caller === sloppyCaller ? "caller" : "other" }`

// loopFramesRun runs src in a runtime made by cfg, with the callees
// compiled after one warm-up call and caller kept from the optimizing tier
// where refuse says, and returns src's answer or what it threw.
func loopFramesRun(t *testing.T, cfg Config, refuse bool, src string) string {
	t.Helper()
	r := newTestRuntime(t, cfg)
	defer r.Close()
	if cfg.JIT {
		r.SetJITWarmUp(1, 1)
	}
	for _, setup := range []string{loopSloppySetup, loopFramesSetup} {
		if _, err := r.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
	}
	if refuse {
		jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	}
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		return "throws " + err.Error()
	}
	if cfg.JIT {
		if n := jitDrivesKeptForTest(r); n != 0 {
			t.Errorf("%d levels' drives still held after the run", n)
		}
	}
	return v.String().Go()
}

// TestJITNativeLoopFrames runs the bridge's levels as frames of the
// native loop (nativeJITExit, nativeLevelGoOn) -- their stretches entered
// by the loop, the frames their code leaves for good gone on with in place
// -- and holds what Go's readers of the frames see to the interpreter's,
// to the Go table's with the JIT and to the native handlers' without the
// bridge: stack traces and Function.caller from under the levels, throws
// between the levels and the handlers' frames either way, a generator's
// resumptions, calls in tail position, the frame limit's depth; idle and
// while the collector marks.
func TestJITNativeLoopFrames(t *testing.T) {
	const src = "caller(300)"
	want := loopFramesRun(t, Config{}.withNative(false), false, src)
	if got := loopFramesRun(t, Config{JIT: true}.withNative(false), true, src); got != want {
		t.Fatalf("the Go table with the JIT:\n%s\nthe interpreter:\n%s", got, want)
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			nativeMarking(t, marking)
			if got := loopFramesRun(t, Config{JIT: true}.withNative(true), true, src); got != want {
				t.Errorf("the native loop:\n%s\nthe interpreter:\n%s", got, want)
			}
			// The memory meter walks the frames at its checks.
			if got := loopFramesRun(t, Config{JIT: true, MemoryLimit: 1 << 30}.withNative(true), true, src); got != want {
				t.Errorf("the native loop, metered:\n%s\nthe interpreter:\n%s", got, want)
			}
		})
	}
}

// TestJITNativeLoopDrivesLetGo has the native loop drive levels whose code
// leaves for Go at every call, and checks that once each run is over its
// drive holds nothing: none kept by frame, every free one cleared.
func TestJITNativeLoopDrivesLetGo(t *testing.T) {
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.SetJITWarmUp(1, 1)
	for _, setup := range []string{loopSloppySetup, loopFramesSetup} {
		if _, err := r.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
	}
	jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	if _, err := r.Run(compileForTest(t, "caller(200)")); err != nil {
		t.Fatal(err)
	}
	s := r.jit
	if s.bridgeTakes[0]+s.bridgeTakes[1] == 0 {
		t.Fatal("no level's run was driven by the native loop")
	}
	if n := jitDrivesKeptForTest(r); n != 0 {
		t.Errorf("%d drives kept past their runs", n)
	}
	for i, d := range s.drivesFree {
		if *d != (jitDrive{}) {
			t.Errorf("free drive %d holds %+v", i, *d)
		}
	}
}

// TestJITNativeLoopDrivesPerLevel has the handlers' bridge enter two
// functions one after the other from the same interpreted frame, so that
// their levels run at the same depth of the same native context, each
// taken over at a call of Go and driven by the native loop to its end,
// with budgets of their own (loops of 3 and of 40 turns): each level's run
// starts from a drive of its own and leaves none behind it -- between the
// two none is kept -- and the answers are the interpreter's.
func TestJITNativeLoopDrivesPerLevel(t *testing.T) {
	const setup = `
	function a(x) { var t = 0; for (var k = 0; k < 3; k++) t += x; return t + JSON.stringify(x).length }
	function b(x) { var t = 1; for (var k = 0; k < 40; k++) t += k; return t * 2 + JSON.stringify([x]).length }
	function caller(n) {
		var s = 0;
		for (var i = 0; i < n; i++) { s += a(i); s += probe(); s += b(i); s += probe(); }
		return s;
	}`
	run := func(cfg Config) (string, int) {
		r := newTestRuntime(t, cfg)
		defer r.Close()
		held := 0
		r.global.setOwnRaw(r.atoms.intern("probe"), r.NewFunction("probe", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			if jitDrivesKeptForTest(r) != 0 {
				held++
			}
			return Int(0), nil
		}), propDefault)
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
			r.jitStress = jitStressConfig{}
		}
		if _, err := r.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
		if cfg.JIT {
			jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
		}
		v, err := r.Run(compileForTest(t, "caller(500)"))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.JIT && r.jit.bridgeTakes[0]+r.jit.bridgeTakes[1] == 0 {
			t.Error("no level's run was driven by the native loop")
		}
		return fmt.Sprint(v.Number()), held
	}
	want, _ := run(Config{}.withNative(false))
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			nativeMarking(t, marking)
			got, held := run(Config{JIT: true}.withNative(true))
			if got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			if held != 0 {
				t.Errorf("a level's drive kept past its run at %d calls between levels", held)
			}
		})
	}
}

// jitDrivesKeptForTest is how many of the levels' stretches r keeps carry
// a drive (jitStretch's drive): levels whose runs the native loop drives
// and have not ended.
func jitDrivesKeptForTest(r *Runtime) int {
	n := 0
	if s := r.jit; s != nil {
		for _, st := range s.regBridge {
			if st.drive != nil {
				n++
			}
		}
	}
	return n
}

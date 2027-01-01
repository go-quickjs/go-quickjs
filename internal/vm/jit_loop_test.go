//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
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
	return r.strGo(v.String())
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
	t.Parallel()
	const src = "caller(300)"
	want := loopFramesRun(t, Config{}.withNative(false), false, src)
	if got := loopFramesRun(t, Config{JIT: true}.withNative(false), true, src); got != want {
		t.Fatalf("the Go table with the JIT:\n%s\nthe interpreter:\n%s", got, want)
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	const setup = `
	function a(x) { var t = 0; for (var k = 0; k < 3; k++) t += x; return t + JSON.stringify(x).length }
	function b(x) { var t = 1; for (var k = 0; k < 40; k++) t += k; return t * 2 + JSON.stringify([x]).length }
	function caller(n) {
		var s = 0;
		for (var i = 0; i < n; i++) { s += a(i); s += probe(); s += b(i); s += probe(); }
		return s;
	}`
	run := func(t *testing.T, cfg Config) (string, int) {
		r := newTestRuntime(t, cfg)
		defer r.Close()
		held := 0
		r.objSetOwnRaw(r.global, r.atoms.intern("probe"), r.NewFunction("probe", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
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
	want, _ := run(t, Config{}.withNative(false))
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, held := run(t, Config{JIT: true}.withNative(true))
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

// TestJITGoEnteredRunsAreLoopFrames has Go enter the optimized code of
// caller itself -- a built-in's callback (map's), a call through
// Function.prototype.call, a host function's call -- caller's code making
// native calls and calls of Go a native loop serves, so that each run is
// the base frame of a native loop of its own (jitRegRunLoop), its
// stretches entered by the loop and its exits the loop's, and holds what
// Go's readers of the frames see, its throws and its answers to the
// interpreter's and the Go table's, idle and while the collector marks,
// with no drive kept past a run.
func TestJITGoEnteredRunsAreLoopFrames(t *testing.T) {
	t.Parallel()
	const src = `[12, 31, 45, 60, 73].map(caller).join("#") + "/" + caller.call(null, 40) + "/" + hostCall(caller, 50)`
	run := func(t *testing.T, cfg Config) (string, uint64) {
		r := newTestRuntime(t, cfg)
		defer r.Close()
		r.objSetOwnRaw(r.global, r.atoms.intern("hostCall"), r.NewFunction("hostCall", 2, func(r *Runtime, _ Value, args []Value) (Value, error) {
			return r.Call(args[0], Undefined, args[1:])
		}), propDefault)
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
		}
		for _, setup := range []string{loopSloppySetup, loopFramesSetup} {
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
		}
		// Compiled before the runs, so that Go's calls enter its code.
		if _, err := r.Run(compileForTest(t, "caller(30); caller(30)")); err != nil {
			t.Fatal(err)
		}
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			return "throws " + err.Error(), 0
		}
		if cfg.JIT {
			if n := jitDrivesKeptForTest(r); n != 0 {
				t.Errorf("%d levels' drives still held after the run", n)
			}
		}
		return r.strGo(v.String()), r.JITLoopRuns()
	}
	want, _ := run(t, Config{}.withNative(false))
	if got, loops := run(t, Config{JIT: true}.withNative(false)); got != want || loops != 0 {
		t.Fatalf("the Go table with the JIT, %d runs the native loop drove:\n%s\nthe interpreter:\n%s", loops, got, want)
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, loops := run(t, Config{JIT: true}.withNative(true))
			if got != want {
				t.Errorf("the native loop:\n%s\nthe interpreter:\n%s", got, want)
			}
			if loops == 0 {
				t.Error("no run Go entered was driven by the native loop")
			}
		})
	}
}

// loopNeedSetup's plain is a function whose code makes no call of Go, and
// calling's one whose code calls side, which the JIT does not take, a
// call the handlers make where a native loop runs the level (jitIn); a
// host function calls each, by Go's call path.
const loopNeedSetup = `
function side(i) { with ({}) {} return i + 1 }
function plain(x) { return x * 2 + 1 }
function calling(x) { return side(x) * 2 }
function maps(n) { var s = 0; for (var i = 0; i < n; i++) s += hostCall(plain, i); return s }
function calls(n) { var s = 0; for (var i = 0; i < n; i++) s += hostCall(calling, i); return s }`

// A run Go starts from Go -- here a host function's call -- is entered
// with no native loop of its own where its code makes no call one serves
// (jitRegEnter, jitRegEntry's loopCalls): plain's runs are all entered so.
// One whose code makes a call of Go the handlers make on a loop's native
// context (jitIn) is a loop's base frame from its first run: calling's
// runs are, and their calls of side are the handlers'. The interpreter's
// answers, idle and marking.
func TestJITGoStartedRunsLoopWhereTheirCodeCalls(t *testing.T) {
	t.Parallel()
	type phase struct {
		unlooped, entered, ins uint64
	}
	// run runs maps 40 times, then calls 40 times, and returns the
	// answers and, with the JIT, the census after each phase.
	run := func(t *testing.T, cfg Config) (string, *Runtime, [2]phase) {
		r := newTestRuntime(t, cfg)
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		r.objSetOwnRaw(r.global, r.atoms.intern("hostCall"), r.NewFunction("hostCall", 2, func(r *Runtime, _ Value, args []Value) (Value, error) {
			return r.Call(args[0], Undefined, args[1:])
		}), propDefault)
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
		}
		if _, err := r.Run(compileForTest(t, loopNeedSetup)); err != nil {
			t.Fatal(err)
		}
		var out []string
		var at [2]phase
		for k, src := range []string{"''+maps(50)", "''+calls(50)"} {
			for range 40 {
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, r.strGo(v.String()))
			}
			if cfg.JIT {
				p := &at[k]
				p.unlooped = r.JITLoopUnneeded()
				p.entered = r.JITLoopRunsBy()[jitLoopRunNames[jitLoopRunEntered]]
				p.ins = r.jitHandlerCallsForTest()
			}
		}
		return strings.Join(out, ","), r, at
	}
	want, _, _ := run(t, Config{}.withNative(false))
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, r, at := run(t, Config{JIT: true}.withNative(true))
			if got != want {
				t.Fatalf("the native loop:\n%s\nthe interpreter:\n%s", got, want)
			}
			if !r.jitInOn() {
				return
			}
			t.Logf("after plain's runs %+v, after calling's %+v", at[0], at[1])
			// plain's runs entered with no loop -- the loops of the first
			// phase are maps's own, at most one a run -- calling's each in
			// a loop of its own, their calls of side the handlers'.
			if at[0].unlooped < 100 || at[0].entered > 40 {
				countErrorf(t, "plain's runs: %d with no loop, %d in a loop of their own", at[0].unlooped, at[0].entered)
			}
			if at[1].unlooped != at[0].unlooped || at[1].entered-at[0].entered < 100 || at[1].ins-at[0].ins < 100 {
				countErrorf(t, "calling's runs: %d with no loop, %d in a loop of their own, %d calls by the handlers",
					at[1].unlooped-at[0].unlooped, at[1].entered-at[0].entered, at[1].ins-at[0].ins)
			}
		})
	}
}

// unwoundSetup has caller, kept from the optimizing tier, call a by the
// bridge; a's code calls b natively, b's calls c, c's constructs D, each
// longer than a function inlines. c's code leaves native code, so that Go
// unwinds the native calls' levels below the level a's stretch runs at
// (jitUnwindBegin): a guard of its receiver's shape that fails (mode 1),
// a throw b catches or throws on (mode 2), a stack trace and
// Function.caller read after its guard failed (mode 3), a construction
// whose constructor's code leaves (mode 4), its calls made from a
// built-in's loop, forEach's callback (mode 5), and a generator's
// resumptions from b's loop over it, whose code leaves at a guard (mode 6).
func unwoundSetup() string {
	long := strings.Repeat(`t=(t*3+1)|0;`, jitLongRepeatsForTest(1350))
	return `
var mode = 0, notes = [];
function names(e) {
	var s = String(e.stack).split(String.fromCharCode(10)), out = [];
	for (var i = 1; i < s.length && out.length < 5; i++) { var m = /at ([^ (]+)/.exec(s[i]); out.push(m ? m[1] : "?") }
	return out.join(">");
}
function D(x) { var t = x;` + long + ` this.v = t & 7; if (mode === 4 && x % 9 === 2) this.w = { n: notes.length } }
function c(o, i) {
	var t = i;` + long + `
	var r = o.v + (t & 1);
	if (mode === 2 && i % 13 === 4) throw new RangeError("c" + i);
	if (mode === 3 && i % 17 === 6) notes.push(names(new Error("x")) + (c.caller === b ? "+" : "-"));
	if (mode === 4) r += new D(i).v;
	return r;
}
function* g(o, i) { var t = i;` + long + ` yield o.v + (t & 1); yield c(o, i) }
function b(o, i) {
	var s = 0, t = i;` + long + `
	for (var k = 0; k < 2; k++) { try { s += c(o, i + k) } catch (e) { if (i % 2) throw e; s -= 1 } }
	if (mode === 5) [0, 1].forEach(function (x) { s += c(o, i + x) });
	if (mode === 6) for (var x of g(o, i)) s += x;
	return s + (t & 1);
}
function a(i) {
	var o = (mode === 1 || mode === 3 || mode === 6) && i % 5 === 3 ? { w: 1, v: i } : { v: i }, s = 0, t = i;` + long + `
	for (var k = 0; k < 2; k++) s += b(o, i + k);
	return s + (t & 1);
}
function caller(n) { var s = ""; for (var j = 0; j < n; j++) { try { s += a(j) + "," } catch (e) { s += e.message + "," } } return s }`
}

// TestJITUnwoundLevelsAreLoopFrames has Go unwind native calls' levels in
// stretches the native loop runs, each kind of way c's code leaves
// (unwoundSetup), and holds the answers -- stack traces and
// Function.caller read in an unwound level among them -- to the
// interpreter's and the Go table's, idle and marking, metered too: the
// levels run as frames of the loop (JITUnwoundLevels), finished and
// resumed, and once each run is over no unwinding and no drive is kept.
func TestJITUnwoundLevelsAreLoopFrames(t *testing.T) {
	t.Parallel()
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	steps := []string{"caller(200)", "caller(200)", "mode = 1; caller(300)", "mode = 2; caller(300)",
		"mode = 3; caller(300) + notes.join(';')", "mode = 4; caller(300)", "mode = 5; caller(300)", "mode = 6; caller(300)", "mode = 0; caller(300)"}
	run := func(t *testing.T, cfg Config) ([]string, *Runtime) {
		r := newTestRuntime(t, cfg)
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			r.jitState().blFirst = true
		}
		if _, err := r.Run(compileForTest(t, unwoundSetup())); err != nil {
			t.Fatal(err)
		}
		if cfg.JIT {
			jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
		}
		var out []string
		for _, s := range steps {
			v, err := r.Run(compileForTest(t, s))
			if err != nil {
				t.Fatalf("%s: %v", s, err)
			}
			out = append(out, r.strGo(v.String()))
		}
		if cfg.JIT {
			if n := jitDrivesKeptForTest(r); n != 0 {
				t.Errorf("%d levels' drives still held after the runs", n)
			}
			if n := len(r.jit.unwinds); n != 0 {
				t.Errorf("%d unwindings still held after the runs", n)
			}
		}
		return out, r
	}
	want, _ := run(t, Config{})
	if got, _ := run(t, Config{JIT: true}.withNative(false)); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("the Go table: %.300v, want %.300v", got, want)
	}
	regBothMarking(t, func(t *testing.T) {
		for _, limit := range []int64{0, 1 << 30} {
			got, r := run(t, Config{JIT: true, MemoryLimit: limit}.withNative(true))
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("limit %d, step %d (%s): %.300s, want %.300s", limit, i, steps[i], got[i], want[i])
				}
			}
			if !r.jitInOn() {
				continue
			}
			finished, resumed := r.JITUnwoundLevels()
			t.Logf("limit %d: unwound levels as the loop's frames: %d finished, %d resumed; loops of their own %v", limit, finished, resumed, r.JITLoopRunsBy())
			if finished == 0 || resumed == 0 {
				t.Errorf("unwound levels as the loop's frames: %d finished, %d resumed: want some of each", finished, resumed)
			}
		}
	})
}

// TestJITBridgeTakesJudgedByTheirCallsOfGo has the handlers' bridge enter
// code that makes a call of Go at every call, which Go takes over at the
// call (jitBridgeTake): the bridge's entry costs no round trip through Go,
// and only what the level makes Go do -- the call of Go -- is a stretch the
// code is judged by (judgedStretches). g's work, a few dozen instructions
// and a loop of forty turns for its first 300 calls, pays for its call of
// Go; counted as a Go entry besides, each call had been two stretches, and
// g judged slow six times over sixty thousand calls, the interpreter
// running it after each. h, g's body called with no turn of its loop,
// a few instructions about its call of Go, does not, and is judged slow
// by its calls of Go alone, no call of it left to Go to judge.
func TestJITBridgeTakesJudgedByTheirCallsOfGo(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	// Judged as the runtime's budgets have it: no stress, whose budget of
	// three back edges ends a stretch at every third turn.
	r.jitStress = jitStressConfig{}
	r.SetJITWarmUp(1, 1)
	const setup = `
	function g(x, m) { var t = 0; for (var k = 0; k < m; k++) t += k; return t + JSON.stringify(x).length }
	function h(x, m) { var t = 0; for (var k = 0; k < m; k++) t += k; return t + JSON.stringify(x).length }
	function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += g(i, i < 300 ? 40 : 4); return s }
	function callerH(n) { var s = 0; for (var i = 0; i < n; i++) s += h(i, 0); return s }`
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	jitClosureOfForTest(t, r, "callerH").closureCode.jitRegRefused = true
	for _, c := range []struct {
		call string
		want float64
	}{{"caller(60000)", 881090}, {"callerH(60000)", 288890}} {
		v, err := r.Run(compileForTest(t, c.call))
		if err != nil {
			t.Fatal(err)
		}
		if !v.IsNumber() || v.Number() != c.want {
			t.Fatalf("%s = %v, want %v", c.call, v, c.want)
		}
	}
	g := jitClosureOfForTest(t, r, "g").closureCode.jitReg
	if g.life.takes == 0 {
		t.Fatal("no level of g's the bridge entered was taken over at its call of Go")
	}
	if g.life.entrySlow || g.life.slowJudged != 0 {
		countErrorf(t, "g judged slow %d times (slow now %v), %d takes", g.life.slowJudged, g.life.entrySlow, g.life.takes)
	}
	h := jitClosureOfForTest(t, r, "h").closureCode.jitReg
	if h == nil || h.life == nil || h.life.takes == 0 {
		t.Fatal("no level of h's the bridge entered was taken over at its call of Go")
	}
	if h.life.slowJudged == 0 {
		t.Errorf("h, a few instructions about its call of Go, never judged slow: %d takes, %+v", h.life.takes, h.life.ssaStats)
	}
}

// TestJITLearnedByCodeAtEverySite has a function's calls of closures one
// maker makes anew learned by their objects at three sites, and one site
// meet another closure of the same code: every site learns the function
// by its code at once (jitLearnedByCodeAll), and a site that meets one of
// its closures later learns it by its code (jitLearnedTemplateByCode). A
// site at a time, each a call of Go and a compile again of the caller,
// a loop calling at sixteen sites the word picker it makes for each record
// had been compiled again sixteen times, the rest of each invocation run
// in baseline code. What must stay apart does: another function's
// closures, closures of the same code made in another realm, a
// construction's and a call through Function.prototype.call's learnings.
func TestJITLearnedByCodeAtEverySite(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	setup := compileForTest(t, `
	function mk(i) { return function (k) { return k + i } }
	function other() { return 1 }
	var a = mk(1), b = mk(2)`)
	if _, err := r.Run(setup); err != nil {
		t.Fatal(err)
	}
	// The same program run in another realm: closures of the same code,
	// of that realm.
	re := keepRealm(t, r)
	if _, err := r.RunIn(re, setup); err != nil {
		t.Fatal(err)
	}
	cv, err := r.RunIn(re, compileForTest(t, "a"))
	if err != nil || !cv.IsObject() || r.objFn(cv.Object()) == nil {
		t.Fatalf("the other realm's a: %v, %v", cv, err)
	}
	co := cv.Object()
	c := r.objFn(co).closure
	a, b, o := jitClosureOfForTest(t, r, "a"), jitClosureOfForTest(t, r, "b"), jitClosureOfForTest(t, r, "other")
	if c.fn != a.fn || c.realm == a.realm {
		t.Fatal("the other realm's closure is not of a's code in another realm")
	}
	obj := func(name string) Object {
		v, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
		return v.Object()
	}
	ao, bo, oo := obj("a"), obj("b"), obj("other")
	via := jitLearn(4, a, ao)
	via.via = true
	list := []jitInline{jitLearn(1, a, ao), jitLearn(2, a, ao), jitLearn(3, a, ao), jitLearn(5, o, oo), via, jitLearn(6, c, co)}
	if jitLearnedTemplateByCode(list, b) {
		t.Fatal("learned by its code before any site met two closures")
	}
	// Site 2 meets b, a closure of a's code: learned by its code there,
	// and at every other site that learned a.
	got := jitLearnedByCodeAll(jitLearnedByCode(list, 1, b, b.reg, bo), b, bo)
	for i, x := range got {
		want := i < 3
		if x.byCode != want {
			t.Errorf("site %d (pc %d) learned by its code %v, want %v", i, x.pc, x.byCode, want)
		}
	}
	if list[0].byCode || list[2].byCode {
		t.Error("the list was written in place")
	}
	if !jitLearnedTemplateByCode(got, a) || !jitLearnedTemplateByCode(got, b) {
		t.Error("a site meeting a closure of the function's code does not learn it by its code")
	}
	if jitLearnedTemplateByCode(got, o) || jitLearnedTemplateByCode(got, c) {
		t.Error("another function's closures, or the same code's of another realm, learned by a's code")
	}
}

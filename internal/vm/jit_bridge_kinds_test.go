//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// bridgeKindsSloppy and bridgeKindsStrict are the callees of the bridge's
// kinds of call, each with a loop of its own (no leaf), reading their this,
// in sloppy and in strict code; bridgeKindsCaller calls them through
// Function.prototype.call with every kind of this.
const bridgeKindsSloppy = `
function sloppyThis(x) { var t = 0; for (var k = 0; k < 2; k++) t += x; return (this === globalThis ? "g" : typeof this + ":" + String(this)) + t }`

const bridgeKindsStrict = `"use strict";
function strictThis(x) { var t = 0; for (var k = 0; k < 2; k++) t += x; return (this === undefined ? "u" : this === null ? "n" : typeof this + ":" + String(this)) + t }
var thisValues = [undefined, null, 5, "s", true, { toString() { return "o" } }];
function caller(n) {
	var out = [];
	for (var i = 0; i < n; i++) {
		var t = thisValues[i % thisValues.length];
		out.push(sloppyThis.call(t, i), strictThis.call(t, i));
		if (i % 7 === 3) out.push(sloppyThis.call(t), strictThis.call(t, i, 1, 2));
	}
	return out.join(",");
}`

// bridgeKindsRun runs src in a runtime made by cfg, with the callees
// compiled by the optimizing tier after one warm-up call and the caller
// given baseline code at its first run but kept from the optimizing tier,
// so that its calls are the owned handlers': src's answer, and the bridge's
// entries.
func bridgeKindsRun(t *testing.T, cfg Config, src string) (string, uint64) {
	t.Helper()
	r := newTestRuntime(t, cfg)
	defer r.Close()
	if cfg.JIT {
		r.SetJITWarmUp(1, 1)
		r.SetJITBackground(false)
		r.jitState().blFirst = true
		r.jitStress = jitStressConfig{}
	}
	for _, s := range []string{bridgeKindsSloppy, bridgeKindsStrict} {
		if _, err := r.Run(compileForTest(t, s)); err != nil {
			t.Fatal(err)
		}
	}
	if cfg.JIT {
		jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	}
	v, err := r.Run(compileForTest(t, src))
	var ins uint64
	if cfg.JIT {
		ins = r.jit.bridgeIns
	}
	if err != nil {
		return "throws " + err.Error(), ins
	}
	return r.strGo(v.String()), ins
}

// TestBridgeThroughCall has baseline code call compiled functions through
// Function.prototype.call -- sloppy and strict, with undefined, null, a
// number, a string, a boolean and an object for this, and too few and too
// many arguments -- which the owned handlers enter by the bridge (through):
// the interpreter's answers, the sloppy callee's this the global object
// for undefined and null and a wrapper for a primitive, the strict one's
// as given, with the collector idle and marking.
func TestBridgeThroughCall(t *testing.T) {
	t.Parallel()
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	const src = "caller(400)"
	want, _ := bridgeKindsRun(t, Config{}.withNative(false), src)
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, ins := bridgeKindsRun(t, Config{JIT: true}.withNative(true), src)
			if got != want {
				t.Fatalf("got %.300s\nwant %.300s", got, want)
			}
			if ins == 0 {
				t.Error("no call through call entered its callee's code by the bridge")
			}
		})
	}
}

// bridgeKindsCtors are the constructors of the bridge's constructions --
// base constructors with a loop of their own, one returning an object, one
// a primitive, one reading new.target, a derived class (which the bridge
// does not take) -- and ctorCaller makes them from code given baseline
// code: what the interpreter answers, each construction's result its rule's.
const bridgeKindsCtors = `
function P(x) { var t = 0; for (var k = 0; k < 40; k++) t += x; this.v = t; this.w = x + 1 }
P.prototype.sum = function () { return this.v + this.w };
function Obj(x) { var t = 0; for (var k = 0; k < 40; k++) t += x; this.v = t; return { o: t } }
function Prim(x) { var t = 0; for (var k = 0; k < 40; k++) t += x; this.v = t; return t + 1 }
function NT(x) { var t = 0; for (var k = 0; k < 40; k++) t += x; this.v = t; this.nt = new.target === NT }
class Base { constructor(x) { var t = 0; for (var k = 0; k < 2; k++) t += x; this.b = t } }
class Derived extends Base { constructor(x) { super(x); this.d = x * 2 } }
function ctorCaller(n) {
	var s = 0, out = [];
	for (var i = 0; i < n; i++) {
		var p = new P(i), o = new Obj(i), q = new Prim(i), t = new NT(i), d = new Derived(i);
		s += p.sum() + o.o + (o instanceof Obj ? 1000 : 0) + q.v + (q instanceof Prim ? 1 : 0) + t.v + (t.nt ? 1 : 0) + d.b + d.d;
		if (i % 97 === 5) out.push(Object.keys(p).join("") + Object.keys(o).join("") + Object.keys(q).join("") + Object.keys(t).join("") + Object.keys(d).join(""));
	}
	return s + "|" + out.join(",");
}`

// TestBridgeConstruct has baseline code construct compiled base
// constructors, which the owned handlers enter by the bridge (new_w):
// a returned object is the result, a primitive returned gives the
// receiver, the receiver the one the site makes as the interpreter's
// construction does, with its prototype's methods; a constructor reading
// new.target and a derived class's are Go's as before, and every answer
// the interpreter's, with the collector idle and marking.
func TestBridgeConstruct(t *testing.T) {
	t.Parallel()
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	run := func(t *testing.T, cfg Config) (string, uint64) {
		r := newTestRuntime(t, cfg)
		defer r.Close()
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			r.jitState().blFirst = true
			r.jitStress = jitStressConfig{}
		}
		if _, err := r.Run(compileForTest(t, bridgeKindsCtors)); err != nil {
			t.Fatal(err)
		}
		if cfg.JIT {
			jitClosureOfForTest(t, r, "ctorCaller").closureCode.jitRegRefused = true
		}
		v, err := r.Run(compileForTest(t, "ctorCaller(400)"))
		var ins uint64
		if cfg.JIT {
			ins = r.jit.bridgeIns
		}
		if err != nil {
			return "throws " + err.Error(), ins
		}
		return r.strGo(v.String()), ins
	}
	want, _ := run(t, Config{}.withNative(false))
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, ins := run(t, Config{JIT: true}.withNative(true))
			if got != want {
				t.Fatalf("got %.300s\nwant %.300s", got, want)
			}
			if ins == 0 {
				countErrorf(t, "no construction entered its constructor's code by the bridge")
			}
		})
	}
}

// bridgeKindsArgs are callees that keep their arguments -- one reading
// arguments, one with a rest parameter, a sloppy one whose parameter its
// arguments object aliases -- each with a loop of its own, and argsCaller
// calls them from code given baseline code with fewer arguments than
// they name, as many, and more than a native call's context holds.
const bridgeKindsArgs = `
function useArgs(a, b) { var t = 0; for (var k = 0; k < arguments.length; k++) t += arguments[k]; for (var j = 0; j < 30; j++) t += j; return t + (b === undefined ? 1000 : 0) }
function useRest(a, ...r) { var t = a; for (var k = 0; k < r.length; k++) t += r[k]; for (var j = 0; j < 30; j++) t += j; return t + r.length * 7 }
function alias(a) { arguments[0] = a + 5; var t = 0; for (var j = 0; j < 30; j++) t += j; return a + t }
function argsCaller(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		s += useArgs(i) + useArgs(i, 1) + useArgs(i, 1, 2, 3) + useRest(i) + useRest(i, 1, 2) + alias(i);
		if (i % 50 === 3) s += useArgs(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20) + useRest(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19);
	}
	return s;
}`

// TestBridgeKeptArguments has baseline code call compiled functions that
// keep their arguments -- arguments read, a rest parameter, a sloppy
// parameter its arguments object aliases, with fewer arguments than
// parameters, as many and more, past what a native call's context holds
// -- which the owned and the plain handlers enter by the bridge, their
// arguments given to the code as a native call gives them: the
// interpreter's answers, idle and while the collector marks.
func TestBridgeKeptArguments(t *testing.T) {
	t.Parallel()
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	run := func(t *testing.T, cfg Config) (string, uint64) {
		r := newTestRuntime(t, cfg)
		defer r.Close()
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			r.jitState().blFirst = true
			r.jitStress = jitStressConfig{}
		}
		if _, err := r.Run(compileForTest(t, bridgeKindsArgs)); err != nil {
			t.Fatal(err)
		}
		if cfg.JIT {
			jitClosureOfForTest(t, r, "argsCaller").closureCode.jitRegRefused = true
		}
		v, err := r.Run(compileForTest(t, "argsCaller(400)"))
		var ins uint64
		if cfg.JIT {
			ins = r.jit.bridgeIns
		}
		if err != nil {
			return "throws " + err.Error(), ins
		}
		return fmt.Sprint(v.Number()), ins
	}
	want, _ := run(t, Config{}.withNative(false))
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, ins := run(t, Config{JIT: true}.withNative(true))
			if got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
			if ins == 0 {
				countErrorf(t, "no call of a callee that keeps its arguments entered its code by the bridge")
			}
		})
	}
}

// A construction by baseline code of a constructor whose calls go to the
// JIT but which has no code to enter yet -- its compile queued in the
// background -- is Go's before the handlers make its object (new_w's
// check of the code): the bridge's check would refuse it, and Go make the
// object again. Octane's RayTrace's first run with its compiles in the
// background made 7,500 constructions so, their objects made twice.
func TestBridgeConstructQueuedMakesOneObject(t *testing.T) {
	t.Parallel()
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	run := func(t *testing.T, cfg Config) (string, *Runtime) {
		r := newTestRuntime(t, cfg)
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(true)
			r.jitState().blFirst = true
			// Compiles handed over wait, queued.
			r.jitStress = jitStressConfig{background: true, checks: 1 << 15}
		}
		if _, err := r.Run(compileForTest(t, bridgeKindsCtors)); err != nil {
			t.Fatal(err)
		}
		if cfg.JIT {
			jitClosureOfForTest(t, r, "ctorCaller").closureCode.jitRegRefused = true
		}
		v, err := r.Run(compileForTest(t, "ctorCaller(400)"))
		if err != nil {
			return "throws " + err.Error(), r
		}
		return r.strGo(v.String()), r
	}
	want, _ := run(t, Config{}.withNative(false))
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, r := run(t, Config{JIT: true}.withNative(true))
			if got != want {
				t.Fatalf("got %.300s\nwant %.300s", got, want)
			}
			cc := jitClosureOfForTest(t, r, "P").closureCode
			queued := cc.jitEnters && (cc.jitReg == nil || cc.jitReg.code == nil)
			t.Logf("P's calls go to the JIT, no code: %v; constructions left to Go after their object was made %d", queued, r.JITBridgeNewToGo())
			if !queued {
				t.Fatal("P's compile not queued: the test tests nothing")
			}
			if n := r.JITBridgeNewToGo(); n != 0 {
				t.Errorf("%d constructions made their object and were left to Go", n)
			}
		})
	}
}

// bridgedInSetup has baseline code (drive) call lvl, which the optimizing
// tier compiles, by the bridge; lvl's code calls side, which the JIT does
// not take (the test refuses it) nor inlines (its run is longer than a
// function inlines), by the handlers (jitIn) on the native loop of the
// handlers that entered lvl, whose frame is then the loop's top frame
// with no Go frame made yet. side throws (mode 1), which lvl catches or
// throws on to drive; reads a stack trace and lvl.caller (mode 2), for
// which Go makes lvl's frame; and has Go invalidate lvl's code (mode 3)
// or let go of it (mode 4) while lvl runs it, suspended in the call
// (zap), its next call then one of a bound function, Go's, which takes lvl
// over -- the code lvl runs other than its function's, or none. Its
// answers are numbers, so that lvl's code makes no call of Go of its own.
func bridgedInSetup() string {
	return `
var mode = 0, traces = [], callee;
function side(i, k) {
	var x = i;` + strings.Repeat(`x=(x*3+1)|0;`, jitLongRepeatsForTest(1350)) + `
	if (mode === 1 && i % 11 === 3) throw new RangeError("s" + i);
	if (mode === 2 && i % 13 === 5) traces.push(new Error().stack.split(String.fromCharCode(10)).slice(1, 4).map(l => l.trim().split(" ")[1]).join("/") + (lvl.caller === drive ? "+" : "-"));
	if (mode >= 3 && i === 400 && k === 0) { zap(mode); callee = side.bind(null) }
	return (i & 3) + (x & 1);
}
function lvl(n) {
	var t = 0;
	for (var k = 0; k < 3; k++) {
		try { t += callee(n + k, k) } catch (e) { if (n % 2) throw e; t -= 1 }
	}
	return t;
}
callee = side;
function drive(n) { var s = ""; for (var j = 0; j < n; j++) { try { s += lvl(j) + "," } catch (e) { s += e.message + "," } } return s }`
}

// TestBridgedLevelCallsByTheHandlers has a level the bridge entered call
// a function the JIT does not take: the handlers make the call on the
// loop's native context (jitIn), the level's Go frame made only where Go
// reads one -- a stack trace, lvl.caller -- with no level taken over by Go
// at a call whose callee's frame the handlers end (JITBridgeTakes) and no
// call left to Go for being a bridged level's ("bridged"); a throw Go ends
// takes the level over, Go's run from there, and so does a later call of
// Go after Go let go of the code the level runs: the take's run is of the
// code the level's context names (jitBridgeTake), not its function's,
// which had been none, a nil dereference in Octane's Typescript with its
// compiles in the background. The answers are the interpreter's and the
// Go table's, idle and marking. Before, every such call of Go took the
// level over.
func TestBridgedLevelCallsByTheHandlers(t *testing.T) {
	t.Parallel()
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	// The step whose counts are read, counted, is the last before the
	// steps that let go of lvl's code.
	steps := []string{"drive(300)", "drive(300)", "mode = 1; drive(600)", "mode = 2; drive(600) + traces.join()", "mode = 0; drive(600)", "drive(600)",
		"mode = 3; drive(600)", "mode = 4; callee = side; drive(600)", "mode = 0; callee = side; drive(600)"}
	const counted = 5
	type counts struct {
		atCall, ins, bridged, bridgeIns uint64
		why                             map[string]uint64
	}
	run := func(t *testing.T, cfg Config) ([]string, counts) {
		r := newTestRuntime(t, cfg)
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			r.jitState().blFirst = true
			// Its counts are of the bridge's levels' calls, which a
			// stress's poll or deopt would leave to Go's runs, and which
			// no poll takes over: a back-edge budget past the test's.
			r.jitStress = jitStressConfig{}
			r.jitState().stressBudget = 1 << 30
			r.fillEdges(1 << 30)
		}
		r.objSetOwnRaw(r.global, r.atoms.intern("zap"), Obj(r.newNativeFunc("zap", 1,
			func(r *Runtime, this Value, args []Value) (Value, error) {
				if r.jit == nil {
					return Undefined, nil
				}
				cl := jitGlobalClosure(r, "lvl")
				if e := r.jit.regCache[r.jitRegKeyOf(cl)]; e != nil && e.code != nil {
					if args[0].Number() == 3 {
						r.jitRegInvalidate(cl, e, "test", jitTierSite{cl: cl})
					} else {
						jitPortDrop(r, cl)
					}
				}
				return Undefined, nil
			})), propDefault)
		if _, err := r.Run(compileForTest(t, bridgedInSetup())); err != nil {
			t.Fatal(err)
		}
		if cfg.JIT {
			jitClosureOfForTest(t, r, "drive").closureCode.jitRegRefused = true
			jitClosureOfForTest(t, r, "side").closureCode.jitRegRefused = true
		}
		var out []string
		var n counts
		for i, s := range steps {
			if cfg.JIT && i == counted {
				// The step's counts alone: no throw for Go to end, and
				// every target learned at the site.
				clear(r.jit.bridgeTakes[:])
				clear(r.jit.jitInRefused[:])
				r.jit.jitIns = 0
			}
			v, err := r.Run(compileForTest(t, s))
			if err != nil {
				t.Fatalf("%s: %v", s, err)
			}
			out = append(out, r.strGo(v.String()))
			if cfg.JIT && i == counted && r.jitInOn() {
				n.atCall, _ = r.JITBridgeTakes()
				n.ins, _, _, _ = r.JITInCounts()
				n.why, n.bridgeIns = r.JITInRefusals(), r.jit.bridgeIns
			}
		}
		return out, n
	}
	want, _ := run(t, Config{})
	if got, _ := run(t, Config{JIT: true}.withNative(false)); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("the Go table: %.300v, want %.300v", got, want)
	}
	regBothMarking(t, func(t *testing.T) {
		got, n := run(t, Config{JIT: true}.withNative(true))
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("step %d (%s): %.300s, want %.300s", i, steps[i], got[i], want[i])
			}
		}
		if n.why == nil {
			t.Skip("no calls by the handlers for native code (jitInOn)")
		}
		t.Logf("step %d: bridge's entries %d, levels taken over at a call %d, calls by the handlers %d, refused %v", counted, n.bridgeIns, n.atCall, n.ins, n.why)
		if n.bridgeIns == 0 {
			countFatalf(t, "no level entered by the bridge: the test tests nothing")
		}
		if n.atCall != 0 || n.why["bridged"] != 0 || n.ins == 0 {
			countErrorf(t, "levels taken over at a call %d, calls refused as a bridged level's %d, calls by the handlers %d: want none, none, some", n.atCall, n.why["bridged"], n.ins)
		}
	})
}

// bridgeKindsCtorArgs are base constructors that keep their arguments --
// one reading arguments, one with a rest parameter -- each with a loop of
// its own, returning a primitive, an object and nothing, which
// ctorArgsCaller constructs from code given baseline code.
const bridgeKindsCtorArgs = `
function PA(x) { var t = 0; for (var k = 0; k < 40; k++) t += arguments.length + x; this.v = t; return 7 }
function OA(x) { var t = 0; for (var k = 0; k < 40; k++) t += arguments.length; this.v = t; return { o: t + x } }
function RA(x, ...r) { var t = x; for (var k = 0; k < 40; k++) t += r.length; this.v = t }
function ctorArgsCaller(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var p = new PA(i, 1), o = new OA(i), q = new RA(i, 1, 2);
		s += p.v + (p instanceof PA ? 1000 : 0) + o.o + (o instanceof OA ? 1 : 0) + q.v + (q instanceof RA ? 3 : 0);
	}
	return s;
}`

// TestBridgeConstructKeptArguments has baseline code construct compiled
// base constructors that keep their arguments -- their frames entered
// ones, which keep them, as well as constructions -- entered by the
// bridge: a primitive returned gives the receiver, an object returned is
// the result, and the arguments the frame kept are given back as it ends,
// as the interpreter's construction makes them, idle and while the
// collector marks.
func TestBridgeConstructKeptArguments(t *testing.T) {
	t.Parallel()
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	run := func(t *testing.T, cfg Config) (string, uint64) {
		r := newTestRuntime(t, cfg)
		defer r.Close()
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			r.jitState().blFirst = true
			r.jitStress = jitStressConfig{}
		}
		if _, err := r.Run(compileForTest(t, bridgeKindsCtorArgs)); err != nil {
			t.Fatal(err)
		}
		if cfg.JIT {
			jitClosureOfForTest(t, r, "ctorArgsCaller").closureCode.jitRegRefused = true
		}
		v, err := r.Run(compileForTest(t, "ctorArgsCaller(400)"))
		var ins uint64
		if cfg.JIT {
			ins = r.jit.bridgeIns
		}
		if err != nil {
			return "throws " + err.Error(), ins
		}
		// Every frame's kept arguments given back as it ended.
		return fmt.Sprintf("%v, %d kept arguments left", v.Number(), len(r.argStack)), ins
	}
	want, _ := run(t, Config{}.withNative(false))
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, ins := run(t, Config{JIT: true}.withNative(true))
			if got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
			if ins == 0 {
				countErrorf(t, "no construction entered its constructor's code by the bridge")
			}
		})
	}
}

// TestBridgeConstructPlainHandlers verifies that the plain/feedback new_w
// handler bridges into optimized base constructors without baseline code
// (idle and marking), while leaving derived/new.target constructors to Go.
func TestBridgeConstructPlainHandlers(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	run := func(t *testing.T, cfg Config) (string, uint64) {
		r := newTestRuntime(t, cfg)
		defer r.Close()
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			r.jitState().blFirst = false
			r.jitStress = jitStressConfig{}
		}
		if _, err := r.Run(compileForTest(t, bridgeKindsCtors)); err != nil {
			t.Fatal(err)
		}
		if cfg.JIT {
			jitClosureOfForTest(t, r, "ctorCaller").closureCode.jitRegRefused = true
		}
		v, err := r.Run(compileForTest(t, "ctorCaller(400)"))
		var ins uint64
		if cfg.JIT {
			ins = r.jit.bridgeIns
		}
		if err != nil {
			return "throws " + err.Error(), ins
		}
		return r.strGo(v.String()), ins
	}
	want, _ := run(t, Config{}.withNative(false))
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, ins := run(t, Config{JIT: true}.withNative(true))
			if got != want {
				t.Fatalf("got %.300s\nwant %.300s", got, want)
			}
			if ins == 0 {
				countErrorf(t, "no plain-handler construction entered its constructor by the bridge")
			}
		})
	}
}

// TestBridgeCtorAndKeptArgsJITIn verifies that bridged construction levels
// (LevelCtor) and bridged kept-argument levels (LevelKept) make jitIn calls
// natively via levelFrame without Go taking over the level, applying
// constructor return rules and releasing argStack in levelEnd (idle and
// marking).
func TestBridgeCtorAndKeptArgsJITIn(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	src := `
function slowHelper(x) {
	var env = { k: 3 };
	with (env) {
		if (x === -1) throw new RangeError("boom");
		return x + k;
	}
}
function CtorPrim(x) {
	var t = 0;
	for (var k = 0; k < 20; k++) t += x;
	this.v = slowHelper(t);
	return 42;
}
var sharedObj = { v: 0 };
function CtorObj(x) {
	var t = 0;
	for (var k = 0; k < 20; k++) t += x;
	sharedObj.v = slowHelper(t);
	return sharedObj;
}
function CtorArgs(x) {
	var t = 0;
	for (var k = 0; k < 20; k++) t += x;
	this.v = slowHelper(t) + arguments.length;
}
function KeptCall(x) {
	var t = 0;
	for (var k = 0; k < 20; k++) t += x;
	return slowHelper(t) + arguments.length;
}
function drive(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var a = new CtorPrim(i);
		var b = new CtorObj(i);
		var c = new CtorArgs(i, 1, 2);
		var d = KeptCall(i, 1, 2, 3);
		s += a.v + (a instanceof CtorPrim ? 1 : 0) + b.v + (b instanceof CtorObj ? 10 : 0) + c.v + (c instanceof CtorArgs ? 2 : 0) + d;
	}
	var caught = "";
	try { new CtorArgs(-1, 1); } catch (e) { caught = e.name + ":" + e.message; }
	return s + "|" + caught;
}`
	run := func(t *testing.T, cfg Config) (string, uint64, uint64, int) {
		r := newTestRuntime(t, cfg)
		defer r.Close()
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			r.jitStress = jitStressConfig{}
			r.jitState().stressBudget = 1 << 30
			r.fillEdges(1 << 30)
		}
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		if cfg.JIT {
			jitClosureOfForTest(t, r, "drive").closureCode.jitRegRefused = true
		}
		if _, err := r.Run(compileForTest(t, "drive(60)")); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(compileForTest(t, "drive(60)")); err != nil {
			t.Fatal(err)
		}
		var in0, takes0 uint64
		if cfg.JIT {
			in0 = r.jit.jitIns
			takes0 = r.jit.bridgeTakes[0] + r.jit.bridgeTakes[1]
		}
		v, err := r.Run(compileForTest(t, "drive(200)"))
		if err != nil {
			t.Fatal(err)
		}
		var ins, takes uint64
		if cfg.JIT {
			ins = r.jit.jitIns - in0
			takes = (r.jit.bridgeTakes[0] + r.jit.bridgeTakes[1]) - takes0
		}
		return r.strGo(v.String()), ins, takes, len(r.argStack)
	}
	want, _, _, _ := run(t, Config{}.withNative(false))
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			got, ins, takes, left := run(t, Config{JIT: true}.withNative(true))
			if got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
			if left != 0 {
				t.Errorf("%d kept arguments left on argStack", left)
			}
			if ins < 790 {
				countErrorf(t, "jitIn calls = %d, want >= 790", ins)
			}
			// Only the intentional throw case (1 call) should trigger take-over.
			if takes > 2 {
				countErrorf(t, "bridge takes = %d, want <= 2 (only the throw)", takes)
			}
		})
	}
}

// TestJITInExtraArgsAndNodeQuirks verifies that jitIn keeps extra-argument
// calls (argc > rc.keep) native in standard JS without exiting as "left: other",
// while NodeQuirks refuses them with the named "left: kept arguments" reason
// so Function.prototype.arguments observes all passed arguments.
func TestJITInExtraArgsAndNodeQuirks(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	src := `
function extraCallee(x) {
	var env = { k: 1 };
	with (env) { return x + k; }
}
function extraCaller(n) {
	var s = 0;
	for (var i = 0; i < n; i++) s += extraCallee(i, i + 1, i + 2);
	return s;
}`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("standard/marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			r.jitStress = jitStressConfig{}
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Run(compileForTest(t, "extraCaller(60)")); err != nil {
				t.Fatal(err)
			}
			in0 := r.jit.jitIns
			other0 := r.jit.jitInRefused[jitInOther]
			kept0 := r.jit.jitInRefused[jitInKeptArgs]
			v, err := r.Run(compileForTest(t, "extraCaller(200)"))
			if err != nil {
				t.Fatal(err)
			}
			if got := v.Number(); got != 20100 {
				t.Fatalf("got %v, want 20100", got)
			}
			if ins := r.jit.jitIns - in0; ins < 190 {
				countErrorf(t, "jitIn calls = %d, want >= 190", ins)
			}
			if other := r.jit.jitInRefused[jitInOther] - other0; other != 0 {
				countErrorf(t, "jitIn left: other = %d, want 0", other)
			}
			if kept := r.jit.jitInRefused[jitInKeptArgs] - kept0; kept != 0 {
				countErrorf(t, "jitIn left: kept arguments = %d, want 0", kept)
			}
		})
	}
	t.Run("nodeQuirks", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{JIT: true, NodeQuirks: true}.withNative(true))
		defer r.Close()
		r.SetJITWarmUp(1, 1)
		r.SetJITBackground(false)
		r.jitStress = jitStressConfig{}
		qsrc := `
function qCallee(x) {
	var env = { k: 1 };
	with (env) { return x + k + qCallee.arguments.length; }
}
function qCaller(n) {
	var s = 0;
	for (var i = 0; i < n; i++) s += qCallee(i, i + 1, i + 2);
	return s;
}`
		if _, err := r.Run(compileForTest(t, qsrc)); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(compileForTest(t, "qCaller(60)")); err != nil {
			t.Fatal(err)
		}
		other0 := r.jit.jitInRefused[jitInOther]
		kept0 := r.jit.jitInRefused[jitInKeptArgs]
		v, err := r.Run(compileForTest(t, "qCaller(200)"))
		if err != nil {
			t.Fatal(err)
		}
		if got := v.Number(); got != 20700 {
			t.Fatalf("got %v, want 20700", got)
		}
		if other := r.jit.jitInRefused[jitInOther] - other0; other != 0 {
			countErrorf(t, "jitIn left: other = %d, want 0", other)
		}
		if kept := r.jit.jitInRefused[jitInKeptArgs] - kept0; kept < 190 {
			countErrorf(t, "jitIn left: kept arguments = %d, want >= 190", kept)
		}
	})
}

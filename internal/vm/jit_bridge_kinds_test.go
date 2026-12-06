//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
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
	return v.String().Go(), ins
}

// TestBridgeThroughCall has baseline code call compiled functions through
// Function.prototype.call -- sloppy and strict, with undefined, null, a
// number, a string, a boolean and an object for this, and too few and too
// many arguments -- which the owned handlers enter by the bridge (through):
// the interpreter's answers, the sloppy callee's this the global object
// for undefined and null and a wrapper for a primitive, the strict one's
// as given, with the collector idle and marking.
func TestBridgeThroughCall(t *testing.T) {
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	const src = "caller(400)"
	want, _ := bridgeKindsRun(t, Config{}.withNative(false), src)
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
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
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	run := func(cfg Config) (string, uint64) {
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
		return v.String().Go(), ins
	}
	want, _ := run(Config{}.withNative(false))
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			nativeMarking(t, marking)
			got, ins := run(Config{JIT: true}.withNative(true))
			if got != want {
				t.Fatalf("got %.300s\nwant %.300s", got, want)
			}
			if ins == 0 {
				t.Error("no construction entered its constructor's code by the bridge")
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
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	run := func(cfg Config) (string, *Runtime) {
		r := newTestRuntime(t, cfg)
		t.Cleanup(r.Close)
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
		return v.String().Go(), r
	}
	want, _ := run(Config{}.withNative(false))
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			nativeMarking(t, marking)
			got, r := run(Config{JIT: true}.withNative(true))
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

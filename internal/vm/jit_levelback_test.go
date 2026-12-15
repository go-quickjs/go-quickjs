//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// levelBackSetup has caller, kept from the optimizing tier, call b1, b2
// and b3 by the bridge, whose code calls c natively, each longer than a
// function inlines. b keeps in a local what register code computed
// in its frame's highest registers -- o.p || o.q, in the temporary past its
// call's window, moved to x before the call -- and reads it after c
// returns. o's shapes vary, so that b's read of o.p leaves native code and
// Go goes on in b's code past it, its entry reading the temporary from the
// frame; c's guard of its receiver's shape fails now and then, so that Go
// unwinds c's level and b's as frames of the native loop (jitUnwindBegin),
// each given a frame record below its window -- in its caller's frame.
func levelBackSetup() string {
	long := strings.Repeat(`t=(t*3+1)|0;`, jitLongRepeatsForTest(1350))
	return `
function c(u, w, o) {
	var t = w;` + long + `
	return o.v + (t & 1);
}
function b1(o, i) { var x, t = i;` + long + ` var r = c(1, 2, (x = o.p || o.q)); return r + x.v + (t & 1) }
function b2(o, i) { var x, t = i;` + long + ` var r = c((x = o.p || o.q), i, x); return r + x.v + (t & 1) }
function b3(o, i) { var x, y, t = i;` + long + ` var r = c(i, (y = o.q), (x = o.p || o.q)); return r + x.v + y.v + (t & 1) }
function obj(i) {
	var v = i % 7 === 3 ? { w: 1, v: i } : { v: i }, k = i % 50;
	return k === 7 ? { z: 1, p: v, q: v } : k === 31 ? { p: null, q: v } : i & 1 ? { p: v, q: v } : { q: v, p: 0 };
}
function caller(n) { var s = 0; for (var j = 0; j < n; j++) { var o = obj(j); s += b1(o, j) + b2(o, j) + b3(o, j) } return s }`
}

// levelBackRun runs levelBackSetup's steps in a runtime made by cfg, with
// the JIT's stress c where the JIT is on, and returns the answers and how
// many levels Go unwound as the native loop's frames.
func levelBackRun(t *testing.T, cfg Config, c jitStressConfig) ([]string, int) {
	r := newTestRuntime(t, cfg)
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	if cfg.JIT {
		r.SetJITWarmUp(1, 1)
		r.SetJITBackground(false)
		r.jitStress = c
	}
	if _, err := r.Run(compileForTest(t, levelBackSetup())); err != nil {
		t.Fatal(err)
	}
	if cfg.JIT {
		jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	}
	var out []string
	for _, s := range levelBackSteps {
		v, err := r.Run(compileForTest(t, s))
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		out = append(out, v.String().Go())
	}
	unwound := 0
	if cfg.JIT && r.jitInOn() {
		finished, resumed := r.JITUnwoundLevels()
		unwound = int(finished + resumed)
	}
	return out, unwound
}

var levelBackSteps = []string{"''+caller(300)", "''+caller(300)", "''+caller(2000)", "''+caller(2000)"}

// levelBackStresses are the JIT's stresses the levelBack tests run under:
// none, and two that compile at the first call and make guards fail, so
// that levels are unwound thousands of times a run.
var levelBackStresses = []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}, {threshold: true, budget: 1, deopt: 5}}

// TestJITUnwoundLevelRecordKeepsCallersFrame has Go unwind native callees'
// levels (levelBackSetup), each given a frame record in the two slots below
// its window: those its caller's native call wrote its own record in, its
// frame's last two, dead across the call, or two its code keeps apart
// (mir's recordRoomOf), and what reads a call's state checks it reads
// neither (jit's ExpandCall). The answers are the interpreter's, idle and
// marking, under each stress.
func TestJITUnwoundLevelRecordKeepsCallersFrame(t *testing.T) {
	t.Parallel()
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	want, _ := levelBackRun(t, Config{}, jitStressConfig{})
	for i, c := range levelBackStresses {
		t.Run(fmt.Sprintf("stress%d", i), func(t *testing.T) {
			t.Parallel()
			regBothMarking(t, func(t *testing.T) {
				got, unwound := levelBackRun(t, Config{JIT: true}.withNative(true), c)
				for k := range want {
					if got[k] != want[k] {
						t.Errorf("stress %d, step %d (%s): %.300s, want %.300s", i, k, levelBackSteps[k], got[k], want[k])
					}
				}
				t.Logf("stress %d: %d levels unwound", i, unwound)
				if i > 0 && unwound == 0 {
					t.Errorf("stress %d: no level unwound", i)
				}
			})
		})
	}
}

// TestJITUnwoundLevelRecordCollected collects at every sixteenth call of
// Go native code makes while levels are unwound and their records lie in
// their callers' frames, and the answers are the interpreter's.
func TestJITUnwoundLevelRecordCollected(t *testing.T) {
	// Serial: it collects (runtime.GC) hundreds of times, each a cycle
	// over the whole process's heap. Beside the parallel tests -- 3 to 4
	// GB of heap on an Apple M5 Max, the native and checkptr legs at once
	// -- its collections were all but 0.04 s of its 47.7 s, and on a CI
	// runner they ran past the package's 40-minute timeout; alone, they
	// take a third of a second.
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	want, _ := levelBackRun(t, Config{}, jitStressConfig{})
	calls := 0
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.goCallWork = func() {
			if calls++; calls%16 == 1 {
				runtime.GC()
			}
		}
	})
	got, unwound := levelBackRun(t, Config{JIT: true, StackSize: collectingStack}.withNative(true), levelBackStresses[1])
	for k := range want {
		if got[k] != want[k] {
			t.Errorf("step %d (%s): %.300s, want %.300s", k, levelBackSteps[k], got[k], want[k])
		}
	}
	if unwound == 0 || calls == 0 {
		t.Errorf("%d levels unwound, %d calls of Go: want some of each", unwound, calls)
	}
}

//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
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
// the JIT's stress c and hook as its unwoundRecord where the JIT is on, and
// returns the answers.
func levelBackRun(t *testing.T, cfg Config, c jitStressConfig, hook func(end bool, under, now [2]Value)) []string {
	r := newTestRuntime(t, cfg)
	t.Cleanup(r.Close)
	if cfg.JIT {
		r.SetJITWarmUp(1, 1)
		r.SetJITBackground(false)
		r.jitStress = c
		r.jitState().unwoundRecord = hook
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
	return out
}

var levelBackSteps = []string{"''+caller(300)", "''+caller(300)", "''+caller(2000)", "''+caller(2000)"}

// levelBackStresses are the JIT's stresses the levelBack tests run under:
// none, and two that compile at the first call and make guards fail, so
// that levels are unwound thousands of times a run.
var levelBackStresses = []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}, {threshold: true, budget: 1, deopt: 5}}

// sameValue reports whether two values have the same words.
func sameValue(a, b Value) bool {
	return math.Float64bits(a.num) == math.Float64bits(b.num) && a.ref == b.ref
}

// TestJITUnwoundLevelRecordKeepsCallersFrame has Go unwind native callees'
// levels (levelBackSetup), each given a frame record over the two slots
// below its window, its caller's last: once the level ends, they hold what
// they held before the record, whatever they are to the caller -- for a call
// with no window of its own, a register live across it -- and the answers
// are the interpreter's, idle and marking, under each stress.
func TestJITUnwoundLevelRecordKeepsCallersFrame(t *testing.T) {
	t.Parallel()
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	want := levelBackRun(t, Config{}, jitStressConfig{}, nil)
	for i, c := range levelBackStresses {
		t.Run(fmt.Sprintf("stress%d", i), func(t *testing.T) {
			t.Parallel()
			regBothMarking(t, func(t *testing.T) {
				begun, ended, changed := 0, 0, 0
				got := levelBackRun(t, Config{JIT: true}.withNative(true), c, func(end bool, under, now [2]Value) {
					if !end {
						begun++
						return
					}
					ended++
					if !sameValue(under[0], now[0]) || !sameValue(under[1], now[1]) {
						changed++
					}
				})
				for k := range want {
					if got[k] != want[k] {
						t.Errorf("stress %d, step %d (%s): %.300s, want %.300s", i, k, levelBackSteps[k], got[k], want[k])
					}
				}
				t.Logf("stress %d: %d records written, %d levels ended", i, begun, ended)
				if changed != 0 {
					t.Errorf("stress %d: %d of %d unwound levels left their callers' slots changed", i, changed, ended)
				}
				if i > 0 && ended == 0 {
					t.Errorf("stress %d: no level unwound", i)
				}
			})
		})
	}
}

// TestJITUnwoundLevelRecordCollected collects at every sixteenth record an
// unwinding writes, while the level runs and its caller's slots are kept
// only with the unwinding (jitUnwind's under): what they held, references
// among them, is there to put back, and the answers are the
// interpreter's.
func TestJITUnwoundLevelRecordCollected(t *testing.T) {
	// Serial: it collects (runtime.GC) 216 times, each a cycle over the
	// whole process's heap. Beside the parallel tests -- 3 to 4 GB of heap
	// on an Apple M5 Max, the native and checkptr legs at once -- the
	// collections were all but 0.04 s of its 47.7 s, and on a CI runner
	// they ran past the package's 40-minute timeout; alone, all 216 take
	// a third of a second.
	if !jitSSABackend || !blArch() {
		t.Skip("no SSA backend or no baseline code on this architecture")
	}
	want := levelBackRun(t, Config{}, jitStressConfig{}, nil)
	collected, changed := 0, 0
	got := levelBackRun(t, Config{JIT: true, StackSize: collectingStack}.withNative(true), levelBackStresses[1], func(end bool, under, now [2]Value) {
		if !end {
			if collected++; collected%16 == 1 {
				runtime.GC()
			}
			return
		}
		if !sameValue(under[0], now[0]) || !sameValue(under[1], now[1]) {
			changed++
		}
	})
	for k := range want {
		if got[k] != want[k] {
			t.Errorf("step %d (%s): %.300s, want %.300s", k, levelBackSteps[k], got[k], want[k])
		}
	}
	if collected == 0 {
		t.Error("no level unwound")
	}
	if changed != 0 {
		t.Errorf("%d unwound levels left their callers' slots changed", changed)
	}
}

//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// TestBridgeOperationsMeterWalk has a function the bridge enters, keeping
// its arguments on the argument stack, search a long array at each call
// (ssa.GoIndexOf, which takes no level) while the memory meter is on. The
// search's interrupt checks (searchElems) measure the heap there
// (checkMemory), and so do Go's reads of every frame below the level
// (memoryMeter.walk, frameAt), the level untaken and its frame not made.
// The level's frame is made only where Go takes it (jitBridgeFrame, at an
// exit or a call that may run script), and nothing in an operation that
// reads its operands alone makes one from its bridge stack entry.
// Arguments a frame made later would read from the top of the argument
// stack are therefore never read here.
// Each answer, its arguments' included, is the interpreter's. The meter
// walked the heap during the calls. A throw at the last call names the
// function and its caller in its stack. Under a stress's pace
// (QJS_JIT_STRESS's budget) the first poll takes the level, and the
// searches after it are a run's.
func TestBridgeOperationsMeterWalk(t *testing.T) {
	t.Parallel()
	const n = 300
	src := `var big = []; for (var j = 0; j < 50000; j++) big.push(j);
var ks = ["a", "b", "c"];
function f(x) { "use strict"; var t = 0; for (var k = 0; k < 4; k++) t += k;
	t += big.indexOf(-1) + big.indexOf(x % 7) + ks.indexOf(ks[x % 3]);
	if (x === ` + fmt.Sprint(n-1) + `) throw new Error("at " + t);
	return t + ":" + arguments.length + ":" + arguments[1] + ":" + arguments[2] }
var junk;
function caller(from, n) {
	var s = "";
	for (var i = from; i < from + n; i++) {
		junk = new Array(40000).fill(i);
		try { s += "," + f(i, "k" + i, i * 2) } catch (e) { s += "," + e.message + "|" + e.stack.split("\n").slice(0, 3).map(l => l.trim().split(" ")[1]).join("<") }
	}
	return s
}`
	run := func(cfg Config) (ans string, walks, untaken uint64, took []uint64, paced bool) {
		cfg.MemoryLimit = 32 << 20
		r := newTestRuntime(t, cfg)
		defer r.Close()
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
		}
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		if cfg.JIT {
			jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
		}
		if _, err := r.Run(compileForTest(t, "caller(0, 50)")); err != nil {
			t.Fatal(err)
		}
		var u0 uint64
		if cfg.JIT {
			u0 = r.jit.bridgeUntaken
			r.jitTest.takeOp = func(op uint64) { took = append(took, op) }
		}
		e0 := r.meter.epoch
		v, err := r.Run(compileForTest(t, fmt.Sprintf("caller(50, %d)", n-50)))
		if err != nil {
			t.Fatal(err)
		}
		walks = uint64(r.meter.epoch - e0)
		if cfg.JIT {
			untaken, paced = r.jit.bridgeUntaken-u0, r.jitStress.budget != 0
		}
		return r.strGo(v.String()), walks, untaken, took, paced
	}
	want, _, _, _, _ := run(Config{})
	got, walks, untaken, took, paced := run(Config{JIT: true}.withNative(true))
	if got != want || !strings.Contains(got, "f<caller") || !strings.Contains(got, ":3:k60:120") {
		t.Fatalf("got %.300q, want the interpreter's %.300q, its arguments read and naming f and its caller", got, want)
	}
	bridgeOpsTookNone(t, took)
	if untaken == 0 && !paced {
		// A collection that is due brings a poll about, which takes the level
		// as a budget does.
		countSkipf(t, "no search passed the level the bridge entered over: the test tests nothing")
	}
	if walks == 0 {
		t.Fatalf("the meter measured the heap during none of the %d calls: the test tests nothing", untaken)
	}
	t.Logf("%d calls of Go passed the level over, %d walks of the heap", untaken, walks)
}

// The meter reads nothing of the contexts no run uses, where native code left
// words that are no value, or name what has died: a reference to nothing in
// each is a fault where the walk takes it for the script's.
func TestJITMeterIdleContexts(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{MemoryLimit: 1 << 30, JIT: true})
	stale, words := uint64(Obj(Object(0xfffffff0))), 0
	r.objSetOwnRaw(r.global, r.atoms.intern("measure"), Obj(r.newNativeFunc("measure", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		for _, c := range rt.jit.ssaCtxs {
			if !rt.jitContextIdle(c) {
				continue
			}
			for _, at := range []*uint64{&c.This.Num, &c.Instance.Num, &c.RetValue.Num} {
				was := *at
				*at = stale
				defer func() { *at = was }()
				words++
			}
		}
		rt.meter.walk(rt)
		return Undefined, nil
	})), propDefault)
	stressRun(t, r, `
		function f(a) { return a + 1 }
		function g(n) { let s = 0; for (let i = 0; i < n; i++) s = f(s); return s }
		function h() { measure(); return 1 }
		g(5000); g(5000); h()`)
	if words == 0 {
		t.Error("no context is idle")
	}
}

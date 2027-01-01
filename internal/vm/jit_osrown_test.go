//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"slices"
	"testing"
)

// osrOwnModes runs body native and on the Go table, the collector idle and
// marking, each with a runtime of the JIT's made in its mode.
func osrOwnModes(t *testing.T, body func(t *testing.T, native bool)) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, native := range []bool{true, false} {
		for _, marking := range jitMarkingModes() {
			name := map[bool]string{true: "native", false: "gotable"}[native] + "/" + map[bool]string{false: "idle", true: "marking"}[marking]
			t.Run(name, func(t *testing.T) {
				if marking {
					jitMarkingForTest(t)
				}
				body(t, native)
			})
		}
	}
}

// osrOwnRuntime is a runtime with the JIT, its frames native or not, that
// has run setup, and the runtime without the JIT that has too, whose
// answers the first's are held to (run).
func osrOwnRuntime(t *testing.T, native bool, setup string) (*Runtime, func(src string) Value) {
	t.Helper()
	want := newTestRuntime(t, Config{}.withNative(native))
	t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
	r := newTestRuntime(t, Config{JIT: true}.withNative(native))
	// The tiers' own budgets, not QJS_JIT_STRESS's, whose thresholds of
	// one compile the function's code before its loop's.
	r.jitStress = jitStressConfig{}
	r.jitCallThreshold, r.jitICThreshold = jitInvocationsForCompile, jitInvocationsAfterICUpdate
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	for _, rt := range []*Runtime{want, r} {
		if _, err := rt.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
	}
	return r, func(src string) Value {
		t.Helper()
		w, werr := want.Run(compileForTest(t, src))
		v, err := r.Run(compileForTest(t, src))
		if got, exp := regNativeShow(r, v, err), regNativeShow(want, w, werr); got != exp {
			t.Fatalf("%s: %s, interpreter %s", src, got, exp)
		}
		return v
	}
}

// osrOwnReset is NavierStokes' reset: one loop over arrays made just before
// it, holey, whose element stores the function's first code learns at its
// exits, from inside the loop.
const osrOwnReset = `function FluidField() {
	var dens, dens_prev, u, u_prev, v, v_prev, width, height, rowSize, size;
	function reset() {
		rowSize = width + 2;
		size = (width+2)*(height+2);
		dens = new Array(size); dens_prev = new Array(size);
		u = new Array(size); u_prev = new Array(size);
		v = new Array(size); v_prev = new Array(size);
		for (var i = 0; i < size; i++)
			dens_prev[i] = u_prev[i] = v_prev[i] = dens[i] = u[i] = v[i] = 0;
	}
	this.reset = reset;
	this.setResolution = function (h, w) { width = w; height = h; reset(); return true; };
	this.sum = function () { var s = 0; for (var i = 0; i < size; i++) s += dens[i] + u[i] + v_prev[i]; return s + size };
	this.setResolution(64, 64);
}
var fields = [];`

// The function's code compiled again for what its exits learned keeps its
// code for its loops that was built from all of that, as V8 keeps a
// function's code for on-stack replacement in its feedback vector whatever
// code of its own it is given: NavierStokes' reset compiled the code for
// its loop, then its function's code for what both had learned, which let
// the loop's code go, and the same code for the loop again for the frame
// still in it -- one compile in three thrown away, 15 in a run of the V8
// suite and Octane.
func TestJITOSRCodeOutlivesLearnedReopt(t *testing.T) {
	osrOwnModes(t, func(t *testing.T, native bool) {
		var events []JITTierEvent
		jitTestSwitch(t, func(c *jitTestConfig) {
			c.tierHook = func(e JITTierEvent) {
				if !e.Deopt && e.Func.Name == "reset" {
					events = append(events, e)
				}
			}
		})
		r, run := osrOwnRuntime(t, native, osrOwnReset)
		for range 5 {
			run(`(function () { var f = new FluidField(); f.setResolution(128, 128); f.reset(); fields.push(f); return f.sum() })()`)
		}
		var reasons []string
		for _, e := range events {
			reasons = append(reasons, e.Reason)
		}
		if slices.Contains(reasons, "again+osr") || !slices.Contains(reasons, "learned+osr") || !slices.Contains(reasons, "learned") {
			t.Fatalf("reset's compiles: %v, want its code for the loop compiled once for what it learned, kept through its function's code compiled for it", reasons)
		}
		life, e := jitNamedForTest(r, "reset")
		if e == nil || e.code == nil || len(life.osr) != 1 || !life.osr[0].keptLoopCode() || life.osr[0].learned != e.learned {
			t.Fatalf("reset's code %+v, its code for its loop %+v: want the loop's built from what the function's code was", e, life)
		}
	})
}

// osrOwnTwo is a function of two loops, the first reading a property of
// its argument, the second not.
const osrOwnTwo = `function P(x) { this.x = x }
function Q(x) { this.q = 0; this.x = x }
var p = new P(1), q = new Q(2);
function two(o, n) {
	var s = 0;
	for (var i = 0; i < n; i++) s += o.x;
	for (var j = 0; j < n; j++) s += j & 7;
	return s;
}`

// osrOwnCodes is name's function's code for its loops, by header, and its
// function's code.
func osrOwnCodes(r *Runtime, name string) ([]*jitRegEntry, *jitRegEntry) {
	life, e := jitNamedForTest(r, name)
	if life == nil {
		return nil, e
	}
	codes := slices.Clone(life.osr)
	slices.SortFunc(codes, func(a, b *jitRegEntry) int { return a.osrAt - b.osrAt })
	return codes, e
}

// osrOwnLoops compiles two's code for each of its loops, kept as the
// function's, as a frame waiting at each would have it compiled
// (jitRegLoopCode), once its function's code is compiled.
func osrOwnLoops(t *testing.T, r *Runtime, run func(string) Value) (codes []*jitRegEntry, e *jitRegEntry) {
	t.Helper()
	for range 200 {
		run(`two(p, 10)`)
	}
	_, e = jitNamedForTest(r, "two")
	if e == nil || e.code == nil || len(e.unentered) != 2 {
		t.Fatalf("two's code: %+v, want it compiled with no entry at its two loops", e)
	}
	cl := jitGlobalClosure(r, "two")
	for _, h := range e.unentered {
		o := r.jitRegCompile(cl, cl.reg, e.key, false, h, e)
		if o == nil || o.code == nil {
			t.Fatalf("two's code for its loop at %d not compiled: %+v", h, o)
		}
		r.jit.regKeepOSR(cl, o)
	}
	codes, _ = osrOwnCodes(r, "two")
	if len(codes) != 2 || !codes[0].keptLoopCode() || !codes[1].keptLoopCode() {
		t.Fatalf("two's code for its loops: %+v, want both kept", codes)
	}
	return codes, e
}

// A deoptimization of the function's code inside one of its loops
// invalidates the function's code for that loop, which was compiled for
// the same site from no more than it, as V8's deoptimizer marks the code
// for on-stack replacement of each loop that holds the exit
// (DeoptAllOsrLoopsContainingDeoptExit); its code for its other loop
// stays the function's, valid.
func TestJITOSRDeoptInLoopDropsItsCode(t *testing.T) {
	osrOwnModes(t, func(t *testing.T, native bool) {
		r, run := osrOwnRuntime(t, native, osrOwnTwo)
		codes, e := osrOwnLoops(t, r, run)
		// q's shape is none two's read of o.x in its first loop was
		// compiled for.
		run(`two(q, 10)`)
		if !e.invalid {
			t.Fatalf("two's code did not deoptimize at q: %+v", e)
		}
		if !codes[0].invalid {
			t.Errorf("the code for the loop that holds the failed read is valid: %+v", codes[0])
		}
		if codes[1].invalid || !codes[1].keptLoopCode() {
			t.Errorf("the code for the other loop: invalid %v, kept %v, want it valid and the function's", codes[1].invalid, codes[1].keptLoopCode())
		}
	})
}

// The function's code let go of by the flush, its code for its loops goes
// with it, its room given back: V8's is held weakly by the function's
// feedback vector, which the flush of its bytecode clears.
func TestJITOSRFlushDropsItsCode(t *testing.T) {
	osrOwnModes(t, func(t *testing.T, native bool) {
		setEpoch := jitFlushForTest(t)
		r, run := osrOwnRuntime(t, native, osrOwnTwo)
		codes, _ := osrOwnLoops(t, r, run)
		s := r.jit
		// Two looks, jitFlushAge epochs apart, two unused between them.
		setEpoch(1000 + jitFlushAge)
		s.flush()
		setEpoch(1000 + 2*jitFlushAge)
		s.flush()
		if e, _ := jitCachedForTest(r, "two"); e != nil {
			t.Fatalf("two's unused code was not flushed: %+v", e)
		}
		life, _ := jitNamedForTest(r, "two")
		for _, o := range codes {
			if !o.dropped || o.keptLoopCode() {
				t.Errorf("two's code for its loop at %d stays: dropped %v", o.osrAt, o.dropped)
			}
		}
		if life != nil && len(life.osr) != 0 {
			t.Errorf("two's state keeps %d codes for its loops", len(life.osr))
		}
		run(`two(p, 10)`)
	})
}

// Code for a loop, whose function no closure of the program holds any more
// but the host does, is let go of where a collection takes what the code
// names -- here the closure it was compiled for and the layout of the
// object its loop reads -- and is closed then: its memory leaves the sum
// the budget counts. It had been taken out of its function's list alone,
// in no table and its memory counted for the runtime's life.
func TestJITOSRCodeClosesWithItsTargets(t *testing.T) {
	// Serial: sets the write-barrier flag (jitMarkingForTest).
	osrOwnModes(t, func(t *testing.T, native bool) {
		r, run := osrOwnRuntime(t, native, osrOwnTwo)
		codes, e := osrOwnLoops(t, r, run)
		// The function without code of its own, its loops' code kept, as
		// where a frame waits in a loop first.
		fn := e.key.Value()
		r.jit.dropRegFor(e.key, e, e)
		if left, _ := osrOwnCodes(r, "two"); len(left) != 2 {
			t.Fatalf("%d codes for two's loops kept, want 2", len(left))
		}
		held := r.jit.regHeld
		var bytes uintptr
		for _, o := range codes {
			bytes += uintptr(o.bytes)
		}
		run(`two = p = q = P = Q = null`)
		r.heap.CollectMajor()
		r.heap.CollectMajor()
		for i, o := range codes {
			if o.code != nil {
				t.Errorf("the code for loop %d is open, retired %v, after what it names was collected", i, o.retiredAt != 0)
			}
		}
		if got := uintptr(held - r.jit.regHeld); got != bytes {
			t.Errorf("%d bytes of code let go of, want the two loops' %d", got, bytes)
		}
		if left := jitHoldsLeft(r); len(left) != 0 {
			t.Errorf("held: %v", left)
		}
		runtime.KeepAlive(fn)
	})
}

//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"testing"
)

// jitTwoContextsAFrame is where a run is begun with more contexts in use
// below it than two for each frame: one as a level of the run that called it
// natively, one as the frame of a run of its own begun after Go took it over
// (jitUnwindContexts). The package's tests' runtimes ask it at each run's
// start (walkCheck), but those whose test moves ctxTop itself (topMoved).
func jitTwoContextsAFrame(r *Runtime) error {
	if n, d := r.jit.ctxTop, r.frameDepth; n > 2*d && !r.jitTest.topMoved {
		return fmt.Errorf("a run begins with %d contexts in use, %d frames deep", n, d)
	}
	return nil
}

// jitContextsUsed notes, of the runtimes t makes from now on, the most
// contexts in use where a run began and the most frames one began at.
func jitContextsUsed(t *testing.T) (most, frames *int) {
	t.Helper()
	most, frames = new(int), new(int)
	jitTestSwitch(t, func(jc *jitTestConfig) {
		walk := jc.walkCheck
		jc.walkCheck = func(r *Runtime, at int) {
			if at == jitWalkEnter {
				*most, *frames = max(*most, r.jit.ctxTop), max(*frames, r.frameDepth)
			}
			walk(r, at)
		}
	})
	return most, frames
}

// TestJITUnwindGivesContextsBack catches what a recursion's end throws in a
// frame near its start, which recurses again, the next such frame in turn:
// the contexts of the levels each throw unwinds are free for what runs after
// it, so that at each run's start no more than two are in use for each
// frame (jitTwoContextsAFrame), however often it goes round. Each answer is
// the interpreter's.
func TestJITUnwindGivesContextsBack(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function down(n, stop, low, rounds) {
			if (n === stop) throw new Error('at ' + stop)
			try { return down(n + 1, stop, low, rounds) + 1 }
			catch (e) {
				if (n !== low) throw e
				return rounds === 0 ? n * 1000 : down(0, stop, low, rounds - 1) + 1
			}
		}
		function run(times, stop, low, rounds) { var s = 0; for (var i = 0; i < times; i++) s += down(0, stop, low, rounds); return s }`
	regFourParallel(t, func(t *testing.T) {
		most, frames := jitContextsUsed(t)
		regNoInline(t)
		want := newTestRuntime(t, Config{})
		defer func() { want.Close(); want.ReleaseClosed() }()
		r := jitRuntimeForTest(t, Config{JIT: true})
		for _, src := range []string{setup, "run(300, 5, 2, 1)", "run(3, 60, 2, 20)", "run(3, 60, 3, 40)", "run(2, 200, 2, 30)"} {
			wv, werr := want.Run(compileForTest(t, src))
			gv, gerr := r.Run(compileForTest(t, src))
			if werr != nil || gerr != nil || regNativeShow(r, gv, nil) != regNativeShow(want, wv, nil) {
				t.Fatalf("%s: %v, %v; the interpreter's %v, %v", src, gv, gerr, wv, werr)
			}
		}
		// Under QJS_JIT_STRESS's break the code may leave before any
		// native call: the answers alone are the test's there.
		if r.jit.unwound == 0 && r.jitTest.breaks == nil {
			t.Error("no level was unwound: the test tests nothing")
		}
		t.Logf("%d levels unwound, %d went on natively; %d contexts in use at most, %d frames", r.jit.unwound, r.jit.resumedLevels, *most, *frames)
	})
}

// TestJITUnwindRunsInFreedContexts has each level of a recursion that Go
// finishes, catching what its callee threw, call code that runs natively in
// the contexts of the levels that have ended: code that calls Go, leaves at
// an object of a layout it has not met, throws and catches across native
// calls of its own, takes a stack trace, which reads every run's levels, and
// is compiled again, the collector run at each such call. Then the level
// throws again or answers, its caller going on natively or by Go. Every
// answer, the stack traces' text with it, is the interpreter's.
func TestJITUnwindRunsInFreedContexts(t *testing.T) {
	// Serial: forces collections.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var objs = [{v: 1}, {a: 0, v: 2}, {a: 0, b: 0, v: 3}, {c: 1, v: 4.5}, {d: 1, e: 2, v: 5}, {f: 1, v: 'x'}, {g: 0, h: 0, v: 7}]
		function thrower(i, n) { if (n === 0) throw new Error('t' + i); return thrower(i, n - 1) + 1 }
		function trace(n) { return n === 0 ? new Error('trace').stack : trace(n - 1) }
		function sum(o, m) { var s = 0; for (var j = 0; j < m; j++) s += o.v; return s }
		function busy(i, o) {
			collect()
			var s = String(sum(o, 40)).length
			if (i % 3 === 0) { try { thrower(i, 5) } catch (e) { s += e.message + e.stack } }
			if (i % 4 === 1) s += trace(3)
			return s + JSON.stringify(o).length
		}
		function level(n, bad, i) {
			if (n === 0) { if (bad) throw new Error('end'); return 1 }
			var a = n * 3, r
			try { r = level(n - 1, bad, i) }
			catch (e) { r = busy(i + n, objs[(i + n) % objs.length]); if (n % 4 !== 0) { e.seen = (e.seen || '') + r; throw e } r += e.seen }
			return a + ':' + r
		}
		function run(n, every, from) { var s = ''; for (var i = 0; i < n; i++) s += level(18, i % every === every - 1, from) + ';'; return s }`
	regBothMarking(t, func(t *testing.T) {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
				// Serial: forces collections.
				nativeForTest(t, native)
				regNoInline(t)
				want := newTestRuntime(t, Config{})
				defer func() { want.Close(); want.ReleaseClosed() }()
				r := jitRuntimeForTest(t, Config{JIT: true})
				for _, rt := range []*Runtime{want, r} {
					rt.global.setOwnRaw(rt.atoms.intern("collect"), Obj(rt.newNativeFunc("collect", 0,
						func(*Runtime, Value, []Value) (Value, error) { runtime.GC(); return Undefined, nil })), propDefault)
				}
				compiles := func() uint64 { return uint64(r.JITStats().Compiled) }
				var warm uint64
				for i, src := range []string{setup, "run(400, 1e9, 0)", "run(3, 1, 0)", "run(3, 1, 1)", "run(2, 1, 2)", "run(2, 2, 5)"} {
					if i == 2 {
						warm = compiles()
					}
					wv, werr := want.Run(compileForTest(t, src))
					gv, gerr := r.Run(compileForTest(t, src))
					if werr != nil || gerr != nil {
						t.Fatalf("%s: %v; the interpreter's %v", src, gerr, werr)
					}
					if g, w := regNativeShow(r, gv, nil), regNativeShow(want, wv, nil); g != w {
						t.Fatalf("%s: %.2000q\nthe interpreter's %.2000q", src, g, w)
					}
				}
				if r.jit.unwound == 0 || r.jit.resumedLevels == 0 || compiles() == warm {
					t.Errorf("%d levels unwound, %d gone on natively, %d compiles meanwhile: the test tests nothing", r.jit.unwound, r.jit.resumedLevels, compiles()-warm)
				}
			})
		}
	})
}

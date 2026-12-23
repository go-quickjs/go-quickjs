//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"testing"
	"weak"
)

// idleClocks has r's JIT see the collections and its flush find, each time
// each is called, an age gone by since its last look.
func idleClocks(t *testing.T, r *Runtime) (each func()) {
	tick := uint64(1)
	jitRunClocksForTest(t, r)
	r.jitTest.flushNow = func() uint64 { return tick }
	r.jitTest.epochNow = func() uint64 { return tick }
	return func() { tick += jitFlushAge }
}

// TestJITIdleFunctionsLetGo is TestIdleFunctionsLetGo with the JIT, whose
// flush lets go of the functions' code first.
func TestJITIdleFunctionsLetGo(t *testing.T) {
	// Serial: collections, forced, between its counts.
	var each func()
	got := idleHeld(t, Config{JIT: true}, 6, func(r *Runtime) {
		if each == nil {
			each = idleClocks(t, r)
		}
		each()
	})
	if got != 0 {
		t.Errorf("%d requests alive after the functions went idle, want none", got)
	}
}

// TestJITIdleBusyFunctionsKeep is TestIdleBusyFunctionsKeep with the JIT,
// the functions interpreted, and compiled, some inlined in others' code: a
// flush at each turn's end lets go of the code of none that runs.
func TestJITIdleBusyFunctionsKeep(t *testing.T) {
	// Serial: collections, forced, between its turns.
	for _, c := range []struct {
		name      string
		threshold bool
	}{{"warm", false}, {"compiled", true}} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: collections, forced, between its turns.
			r := jitRuntimeForTest(t, Config{JIT: true})
			if !c.threshold {
				jitDefaultsForTest(r)
			}
			idleBusyKeep(t, r, 8, idleClocks(t, r))
			if c.threshold && r.jit != nil && r.jit.flushed == 0 {
				t.Error("no code was compiled and flushed")
			}
		})
	}
}

// A function that ran inlined in its caller's code, and no longer runs, lets
// go of what that code learned of its sites: the layouts met past what the
// sites' caches hold. It has no code of its own for the flush to find
// (idleForget).
func TestJITIdleLearnedLetGo(t *testing.T) {
	// Serial: collections, forced, before its count.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	jitDefaultsForTest(r)
	r.SetJITBackground(false)
	each := idleClocks(t, r)
	var refs []weak.Pointer[Object]
	r.global.setOwnRaw(r.atoms.intern("track"), Obj(r.newNativeFunc("track", 0, func(_ *Runtime, _ Value, args []Value) (Value, error) {
		refs = append(refs, weak.Make(args[0].Object()))
		return Undefined, nil
	})), propDefault)
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(idleSetup)
	for range 200 {
		run(idleLib)
	}
	// One function after another, so that each goes idle as the next runs.
	for i := range 200 {
		for range 2 {
			run(fmt.Sprintf("for (let k = 0; k < 10; k++) request(%d)", i))
		}
	}
	learned := 0
	for key, l := range r.jit.regLearned {
		if e := r.jit.regCache[key]; (e == nil || e.code == nil) && len(l.poly) != 0 {
			learned++
		}
	}
	if learned == 0 {
		t.Error("no function without code has learned of its sites: the test does not reach it")
	}
	for range 6 {
		each()
		runtime.GC()
		run("0")
	}
	runtime.GC()
	alive := 0
	for _, w := range refs {
		if w.Value() != nil {
			alive++
		}
	}
	if alive != 0 {
		t.Errorf("%d of %d requests alive after the functions went idle, want none", alive, len(refs))
	}
}

// A program a host runs again and again makes its functions anew each run,
// of one bytecode: what the JIT learned of one is every run's. Of one inlined
// in another's code it was forgotten at a collection, the templates of the
// runs before no longer running, and the code deoptimized again for a layout
// it had learned.
func TestJITIdleLearnedKeptAcrossRuns(t *testing.T) {
	// Serial: collections, forced, between its runs.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	// It counts what native code did, the times it left for a layout it had
	// not learned, and the stress has it leave and be compiled anew at
	// other turns than what it learned has it: without the stress in every
	// build, so that the count is the same count.
	r.jitStress = jitStressConfig{}
	r.SetJITWarmUp(8, 8)
	r.SetJITBackground(false)
	each := idleClocks(t, r)
	fn := compileForTest(t, `
		function hot(n, last) {
			function st(o) { o.y = 1; return o.x; }
			let s = 0;
			for (let j = 0; j < n; j++) s += st(last && j == n - 1 ? { x: 1, z: 2 } : { x: 1 });
			return s;
		}
		var keep = { x: 1, z: 2 }, t = 0;
		keep.y = 1;
		for (let i = 0; i < 20; i++) t += hot(400, i == 19);
		t;`)
	// The first runs meet the layout; the code compiled for what they
	// learned takes it.
	const learn, runs = 3, 12
	at := uint64(0)
	for k := range runs {
		if k == learn {
			at = r.jit.shapeDeopts
		}
		v, err := r.Run(fn)
		if err != nil {
			t.Fatal(err)
		}
		if v.Number() != 8000 {
			t.Fatalf("run %d: %v", k, v)
		}
		each()
		runtime.GC()
	}
	if n := r.jit.shapeDeopts - at; n != 0 {
		t.Errorf("the code left for the layout %d times after the first %d runs, want none", n, learn)
	}
}

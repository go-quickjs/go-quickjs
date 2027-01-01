//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
)

// codeStaysSrc's functions call zap, the test's, at a turn of their loops:
// work's frame runs in the function's code, sumz's -- under the stress that
// leaves native code at a write of a number's property, at turn k -- in
// the code kept for its loop beside it. zap has the function compiled
// again there, the code the frame runs in replaced while it runs. The
// warm-up's rounds call zap with b -1, which does nothing, so that work's
// call of it is fed when work is compiled: a call neither the interpreter
// nor native code has made deoptimizes the code at its first arrival
// (TestJITUnfedCallDeoptimizes), and the frame would leave its code there
// rather than call zap from it.
const codeStaysSrc = `
var obj = { a: 1 }
function work(n, at, b) {
	var s = 0
	for (var i = 0; i < n; i++) {
		s = (s + i * 3) | 0
		s = (s ^ (s >>> 7)) | 0
		if (i === at) zap(b)
	}
	return s
}
function sumz(n, k, b) {
	var s = 0
	for (var i = 0; i < n; i++) {
		const o = i === k ? 1 : obj
		o.a = 1
		s = (s + i) | 0
		if (i === n - 3) zap(b)
	}
	return s
}
`

// codeStays is a JIT's runtime and an interpreter's that ran codeStaysSrc
// and rounds, the JIT's zap calling hook, every answer the interpreter's;
// it returns the JIT's runtime. Compiles are on the spot.
func codeStays(t *testing.T, stress jitStressConfig, hook func(r *Runtime, b int), rounds ...string) *Runtime {
	t.Helper()
	var rts [2]*Runtime
	for k, jit := range []bool{false, true} {
		r := newTestRuntime(t, Config{JIT: jit})
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		if jit {
			jitDefaultsForTest(r)
			r.jitStress = stress
			r.SetJITWarmUp(10, 10)
		}
		r.objSetOwnRaw(r.global, r.atoms.intern("zap"), Obj(r.newNativeFunc("zap", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
			if hook != nil && jit && len(args) == 1 && args[0].Number() >= 0 {
				hook(rt, int(args[0].Number()))
			}
			return Undefined, nil
		})), propDefault)
		if _, err := r.Run(compileForTest(t, codeStaysSrc)); err != nil {
			t.Fatal(err)
		}
		rts[k] = r
	}
	for i, src := range rounds {
		var got [2]string
		for k, r := range rts {
			v, err := r.Run(compileForTest(t, "''+("+src+")"))
			got[k] = regNativeShow(r, v, err)
		}
		if got[0] != got[1] {
			t.Fatalf("round %d (%s): %s, interpreter %s", i, src, got[1], got[0])
		}
	}
	return rts[1]
}

// codeStaysRun is the code the run of name's frame runs in, the outermost
// first, or nil; osr says whether it is to be code kept for a loop.
func codeStaysRun(r *Runtime, name string, osr bool) *jitRegEntry {
	for i := range r.jit.regRuns {
		if e := r.jit.regRuns[i].e; e != nil && e.key.Value().Name == name && (e.osrAt != 0) == osr {
			return e
		}
	}
	return nil
}

// codeStaysReplace has name's code compiled again under its frame's run,
// in code of the kind osr says, which it returns with the counts of runs
// finished in the interpreter and of exits to Go at that time: the code
// replaced while the frame runs in it, as a compile in the background
// installed during a call is. Through a collection after, and a flush of
// the cache where setEpoch is given, the code the frame runs in stays
// open.
func codeStaysReplace(t *testing.T, r *Runtime, name string, osr bool, setEpoch func(uint64), epoch *uint64) (old *jitRegEntry, interpreted, hosts uint64) {
	t.Helper()
	old = codeStaysRun(r, name, osr)
	if old == nil {
		t.Errorf("%s's frame runs in no code of the kind (osr %v)", name, osr)
		return nil, 0, 0
	}
	cl := jitGlobalClosure(r, name)
	fe := r.jit.regFunction(old)
	if osr {
		// Learned since the code for the loop was compiled, which the
		// install of the function's code compiled again lets go of
		// (regOSRAtInstall): a call not to inline, at no call there is.
		jitHintInsert(&fe.life.notInline, -1, &fe.life.hintSteps)
	}
	r.jitRegReopt(cl, fe)
	ne := r.jitRegReoptimize(cl, cl.reg, fe, -1)
	if ne == nil || ne == fe || ne.code == nil || jitRegEntryNamedForTest(r, name) != ne {
		t.Errorf("%s not compiled again: %+v", name, ne)
		return nil, 0, 0
	}
	if !old.dropped {
		t.Errorf("the code the frame runs in is still the cache's")
	}
	if setEpoch != nil {
		*epoch += 4 * jitFlushAge
		setEpoch(*epoch)
		r.jit.flush()
	}
	runtime.GC()
	if old.code == nil {
		t.Error("the code the frame runs in was closed under it")
	}
	return old, uint64(r.jit.interpreted), uint64(r.jit.hosts)
}

// A frame whose function's code is compiled again while it runs, at a call
// of Go its loop makes, goes on in its code after the call: valid, it is
// no reason to leave, and is kept open -- not flushed, nor closed, its room
// not given to other code -- until the frame returns. The new code runs
// from the next call. The frame had left at the call's return for the new
// code (jitRegCompileDueNow's replaced-meanwhile leave).
func TestJITReplacedCodeStaysAtItsCalls(t *testing.T) {
	frameStaysModes(t, func(t *testing.T) {
		setEpoch, epoch := jitFlushForTest(t), uint64(1000)
		var old *jitRegEntry
		var interpreted, hosts uint64
		r := codeStays(t, jitStressConfig{}, func(r *Runtime, b int) {
			if b == 1 {
				old, interpreted, hosts = codeStaysReplace(t, r, "work", false, setEpoch, &epoch)
			}
		}, `work(100, 50, -1)`, `work(100, 50, -1)`, `work(100, 50, -1)`, `work(200000, 199998, 1)`)
		if old == nil {
			t.Fatal("zap never replaced work's code")
		}
		s := r.jit
		if n, h := uint64(s.interpreted)-interpreted, uint64(s.hosts)-hosts; n != 0 || h != 0 {
			t.Errorf("after the replacement: %d runs finished in the interpreter, %d exits to Go: want none", n, h)
		}
		if old.code != nil || len(s.regRetired) != 0 {
			t.Errorf("the replaced code open %v, %d codes retired, after the frame left it", old.code != nil, len(s.regRetired))
		}
		if _, err := r.Run(compileForTest(t, `work(100, -1, -1)`)); err != nil {
			t.Fatal(err)
		}
		if ne := jitRegEntryNamedForTest(r, "work"); ne == nil || ne == old || ne.code == nil {
			t.Errorf("work's code at the next call: %+v, want new code", ne)
		}
	})
}

// A frame whose function's code is compiled again while it runs, with
// turns of its loop left after, enters the new code's code for that loop
// at a poll of its header -- on-stack replacement into newer code at a
// loop -- rather than leaving at the call's return for code with no entry
// there.
func TestJITReplacedCodeEnteredAtALoop(t *testing.T) {
	frameStaysModes(t, func(t *testing.T) {
		var old *jitRegEntry
		var interpreted uint64
		r := codeStays(t, jitStressConfig{}, func(r *Runtime, b int) {
			if b == 1 {
				old, interpreted, _ = codeStaysReplace(t, r, "work", false, nil, nil)
			}
		}, `work(100, 50, -1)`, `work(100, 50, -1)`, `work(100, 50, -1)`, `work(200000, 1000, 1)`)
		if old == nil {
			t.Fatal("zap never replaced work's code")
		}
		s := r.jit
		if n := uint64(s.interpreted) - interpreted; n != 0 {
			t.Errorf("%d runs finished in the interpreter after the replacement: want none", n)
		}
		ne := jitRegEntryNamedForTest(r, "work")
		if len(ne.loopCodes()) != 1 || ne.loopCodes()[0].code == nil {
			t.Errorf("the new code's code for the loop: %+v, want it compiled", ne.loopCodes())
		}
		if old.code != nil || len(s.regRetired) != 0 {
			t.Errorf("the replaced code open %v, %d codes retired, after the frame left it", old.code != nil, len(s.regRetired))
		}
	})
}

// A frame running in its function's code for its loop goes on in it when
// the function's code is compiled again, for what it learned since that
// code was, during a call the loop makes -- the code for the loop goes at
// the install, and is kept open for the frame until it leaves. The frame
// had left at the call's return: NavierStokes' reset, its function's code
// compiled again for what it learned.
func TestJITReplacedLoopCodeStays(t *testing.T) {
	frameStaysModes(t, func(t *testing.T) {
		setEpoch, epoch := jitFlushForTest(t), uint64(1000)
		var old *jitRegEntry
		var interpreted, hosts uint64
		rounds := []string{"sumz(200000, -1, -1)"}
		for i := range 10 {
			rounds = append(rounds, "sumz(20, "+map[bool]string{true: "3", false: "-1"}[i%2 == 0]+", -1)")
		}
		rounds = append(rounds, "sumz(200000, 5, 1)")
		r := codeStays(t, jitStressConfig{primLeave: true}, func(r *Runtime, b int) {
			if b == 1 {
				old, interpreted, hosts = codeStaysReplace(t, r, "sumz", true, setEpoch, &epoch)
			}
		}, rounds...)
		if old == nil {
			t.Fatal("zap never replaced sumz's code")
		}
		s := r.jit
		if n, h := uint64(s.interpreted)-interpreted, uint64(s.hosts)-hosts; n != 0 || h != 0 {
			t.Errorf("after the replacement: %d runs finished in the interpreter, %d exits to Go: want none", n, h)
		}
		if old.code != nil || len(s.regRetired) != 0 {
			t.Errorf("the replaced code open %v, %d codes retired, after the frame left it", old.code != nil, len(s.regRetired))
		}
	})
}

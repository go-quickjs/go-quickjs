//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// supersedeSetup makes objects with a getter of their own and g, which reads
// it in a loop, so that g's code is compiled, not refused for host
// operations alone, and which calls zap at its turn z.
const supersedeSetup = `
function getV() { return 1 }
function mk(i) { var o = {}; o["k" + i] = i; Object.defineProperty(o, "v", {get: getV, configurable: true}); return o }
function g(o, z) { var s = 0; for (var i = 0; i < 3; i++) { s += o.v; if (i === z) zap() } return s }
var a0 = mk(-1); g(a0); g(a0); g(a0)
`

// TestJITSupersededInvalidationKeepsLearning runs g natively and, from a
// call of Go its loop makes, compiles g again on the spot -- the new code
// the cache's, the old one's frame running on in it -- has the new code
// asked to be compiled again for what it learned, as the install of code
// compiled in the background does when its function learned while it was
// compiled, and then invalidates the old code, as a deoptimization of the
// frame still running in it does. The new code stays the cache's, valid,
// and keeps its ask: the function is not put back to warming. Reset by
// the old code's invalidation, the ask was lost and the function marked
// invalid and warming, with nothing to warm it while its native code ran:
// the new code never compiled again for what it had learned. Invalidating
// the cache's own code still resets the function, as before.
func TestJITSupersededInvalidationKeepsLearning(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	defer r.Close()
	r.SetJITBackground(false)
	var errs []string
	var ne *jitRegEntry
	hooked, armed := false, false
	r.objSetOwnRaw(r.global, r.atoms.intern("zap"), Obj(r.newNativeFunc("zap", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		if hooked || !armed {
			return Undefined, nil
		}
		hooked = true
		old := codeStaysRun(rt, "g", false)
		if old == nil {
			// Entered by the bridge, a level rather than a run.
			old = jitRegEntryForTest(rt, "g")
		}
		if old == nil || old.invalid {
			errs = append(errs, fmt.Sprintf("g's frame runs in no valid code: %+v", old))
			return Undefined, nil
		}
		cl := jitGlobalClosureForTest(rt, "g")
		rt.jitRegReopt(cl, old)
		ne = rt.jitRegReoptimize(cl, cl.reg, old, -1)
		if ne == nil || ne == old || ne.code == nil || jitRegEntryForTest(rt, "g") != ne || ne.life != old.life {
			errs = append(errs, fmt.Sprintf("g not compiled again under its frame: %+v", ne))
			return Undefined, nil
		}
		if old.code == nil {
			errs = append(errs, "the code g's frame runs in was closed under it")
			return Undefined, nil
		}
		life := ne.life
		rt.jitRegReopt(cl, ne)
		asks := life.reoptAsks
		rt.jitRegInvalidate(cl, old, "test", jitTierSite{cl, -1, -1})
		if !old.invalid {
			errs = append(errs, "the old code is not invalid")
		}
		if jitRegEntryForTest(rt, "g") != ne || ne.invalid {
			errs = append(errs, "the new code is no longer the cache's valid code")
		}
		if !life.reopt || life.reoptAsks != asks || life.invalid || life.warming {
			errs = append(errs, fmt.Sprintf("after the old code's invalidation: reopt %v asks %d (want true, %d), invalid %v, warming %v (want false)", life.reopt, life.reoptAsks, asks, life.invalid, life.warming))
		}
		return Undefined, nil
	})), propDefault)
	if _, err := r.Run(compileForTest(t, supersedeSetup)); err != nil {
		t.Fatal(err)
	}
	// Its call of zap made, unarmed, before its code is compiled for it.
	if _, err := r.Run(compileForTest(t, "for (var k = 0; k < 4; k++) g(a0, 1)")); err != nil {
		t.Fatal(err)
	}
	if e := jitRegEntryForTest(r, "g"); e == nil || e.invalid {
		t.Fatalf("g has no valid code: %+v", e)
	}
	armed = true
	if _, err := r.Run(compileForTest(t, "g(a0, 1)")); err != nil {
		t.Fatal(err)
	}
	if !hooked {
		t.Fatal("g's loop made no call of zap")
	}
	for _, e := range errs {
		t.Error(e)
	}
	if ne == nil || t.Failed() {
		return
	}
	cl := jitGlobalClosureForTest(r, "g")
	life := ne.life
	r.jitRegInvalidate(cl, ne, "test", jitTierSite{cl, -1, -1})
	if life.reopt || !life.invalid || !life.warming {
		t.Errorf("after the cache's code's invalidation: reopt %v, invalid %v, warming %v; want false, true, true", life.reopt, life.invalid, life.warming)
	}
}

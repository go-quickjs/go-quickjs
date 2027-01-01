//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITRegCallCachesReleasedAtCollection is
// TestRegCallCachesReleasedAtCollection with the JIT, the loop compiled:
// its back-edge budget runs out in native code, whose poll lets the
// caches go (jitState's backEdgeBudget), or in the interpreter where it
// goes on there (sweepStaleSlots); either lets them go.
func TestJITRegCallCachesReleasedAtCollection(t *testing.T) {
	// Serial: runs the collector (collect).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	defer r.Close()
	callReleaseHooks(r)
	// spin compiled first, in a turn of its own, so that the loop of the
	// next runs natively.
	if _, err := r.Run(compileForTest(t, `
		function spin(n) { var s = 0; for (var i = 0; i < n; i++) s += i; return s; }
		for (var k = 0; k < 200; k++) spin(5000);`)); err != nil {
		t.Fatal(err)
	}
	sv, err := r.getProp(r.global, r.atoms.intern("spin"), Obj(r.global))
	if err != nil || !sv.IsObject() {
		t.Fatalf("spin = %v, %v", sv, err)
	}
	if !jitHasCodeOfForTest(r, r.objFn(sv.Object()).closure) {
		t.Fatal("spin has no native code")
	}
	polls := r.jit.budgets
	v, err := r.Run(compileForTest(t, callReleaseScript))
	if err != nil {
		t.Fatal(err)
	}
	if r.jit.budgets == polls {
		t.Fatal("no back-edge budget ran out in native code")
	}
	if !v.IsBool() || v.BoolValue() {
		t.Errorf("alive() = %v: the object only a call site's cache held survived two collections and a native loop's poll in its turn", v)
	}
}

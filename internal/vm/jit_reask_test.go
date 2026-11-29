//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// reaskRuntimeForTest is a runtime whose functions are compiled after
// four runs, and its JIT's state.
func reaskRuntimeForTest(t *testing.T, src string) (*Runtime, *jitState) {
	t.Helper()
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.SetJITWarmUp(4, 4)
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	return r, r.jitState()
}

// reaskCallForTest calls the global function name with args n times and
// returns the last result.
func reaskCallForTest(t *testing.T, r *Runtime, name string, n int, args ...Value) Value {
	t.Helper()
	fn := r.global.getOwn(r.atoms.intern(name)).value()
	var v Value
	for range n {
		var err error
		if v, err = r.Call(fn, Undefined, args); err != nil {
			t.Fatal(err)
		}
	}
	return v
}

// reaskEntryForTest is the cache's entry for the global function name.
func reaskEntryForTest(r *Runtime, name string) *jitRegEntry {
	cl := r.global.getOwn(r.atoms.intern(name)).value().Object().fn().closure
	return r.jit.regCache[r.jitRegKeyOf(cl)]
}

// A function refused for host operations alone is not asked again while
// nothing it was judged on changes (jitRegHostOnlySame): a disposer Go
// calls at every turn of a using declaration's loop, its budget spent
// every few calls, was refused at each budget's end -- microbench's
// using_scope's, 20,971 times in a run.
func TestJITHostOnlyRefusedOnce(t *testing.T) {
	r, s := reaskRuntimeForTest(t, `
		var res = { count: 0 };
		res[Symbol.dispose] = function dispose() { this.count++; };
		function loop(n) {
			var s = 0;
			for (var i = 0; i < n; i++) { using u = res; s = (s + i) | 0; }
			return s;
		}
	`)
	for range 8 {
		if v := reaskCallForTest(t, r, "loop", 1, Int32(500)); v.Number() != 124750 {
			t.Fatalf("loop(500) = %v, want 124750", v)
		}
	}
	res := r.global.getOwn(r.atoms.intern("res")).value().Object()
	if n := res.getOwn(r.atoms.intern("count")).value().Number(); n != 4000 {
		t.Fatalf("disposed %v times, want 4000", n)
	}
	if s.hostRefusals == 0 {
		t.Fatal("dispose was never refused for host operations alone: the test's shape changed")
	}
	if s.hostRefusals > 2 {
		t.Errorf("%d refusals for host operations alone over 4,000 calls; want at most 2", s.hostRefusals)
	}
}

// A function refused for host operations alone whose call is native once
// its callee has code is asked again, and compiled (LowerRegHot): pick
// calls work every other call, so that work warms on its own budget
// after pick's is spent.
func TestJITHostOnlyAskedOnNativeCall(t *testing.T) {
	r, s := reaskRuntimeForTest(t, `
		function step(i) { return (i * 3 + 1) | 0 }
		function work(x) {
			var s = 0;
			for (var i = 0; i < 4; i++) s = (s + step(i)) | 0;
			return (s + x) | 0;
		}
		function pick(x) { return x & 1 ? work(x) : x }
	`)
	for i := range 64 {
		reaskCallForTest(t, r, "pick", 1, Int32(int32(i)))
	}
	if s.hostRefusals == 0 {
		t.Fatal("pick was never refused for host operations alone: the test's shape changed")
	}
	if e := reaskEntryForTest(r, "work"); e == nil || e.code == nil {
		t.Fatal("work has no code")
	}
	if e := reaskEntryForTest(r, "pick"); e == nil || e.code == nil {
		t.Fatalf("pick, whose call of work is native now, has no code: %+v", e)
	}
}

// A function refused for host operations alone whose lowering's hints
// change -- an addition that meets strings, which its interpreter's runs
// mark (stringAdds) -- is asked again at its next budget's end, and not
// before: the store of a property is its host operation, the addition the
// hints' change.
func TestJITHostOnlyAskedOnNewHints(t *testing.T) {
	r, s := reaskRuntimeForTest(t, `
		var o = { n: 0 };
		function put(a, b) { o.n = a + b }
	`)
	for range 32 {
		reaskCallForTest(t, r, "put", 1, Int32(1), Int32(2))
	}
	if s.hostRefusals == 0 {
		t.Fatal("put was never refused for host operations alone: the test's shape changed")
	}
	before := s.hostRefusals
	for range 32 {
		reaskCallForTest(t, r, "put", 1, Int32(1), Int32(2))
	}
	if s.hostRefusals != before {
		t.Fatalf("asked again %d times with nothing changed", s.hostRefusals-before)
	}
	for range 32 {
		reaskCallForTest(t, r, "put", 1, Str(NewString("a")), Str(NewString("b")))
	}
	if e := reaskEntryForTest(r, "put"); s.hostRefusals == before && (e == nil || e.code == nil) {
		t.Fatal("put was not asked again once its addition met strings")
	}
}

//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
)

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
// using_scope's, 20,971 times in a run. Keep a running total as well
// so the direct call cannot answer the disposer as a short leaf.
func TestJITHostOnlyRefusedOnce(t *testing.T) {
	r, s := reaskRuntimeForTest(t, `
		var res = { count: 0, total: 0 };
		res[Symbol.dispose] = function dispose() { this.count++; this.total += this.count; };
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
	if n := res.getOwn(r.atoms.intern("total")).value().Number(); n != 8002000 {
		t.Fatalf("running total %v, want 8002000", n)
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

// A function whose work is a forEach's callbacks, host operations
// otherwise, is compiled rather than refused for host operations alone:
// its call of forEach, whose cache has held the built-in, counts as a loop
// (compile.Hints' LoopCalls), and its calls of Go learn the loop for its
// next compile, which makes it one (ForEach). A call of another built-in,
// indexOf, is no loop: that function is still refused.
func TestJITHostOnlyLoopCall(t *testing.T) {
	t.Parallel()
	r, s := reaskRuntimeForTest(t, `
		var out = { n: 0 };
		var arr = [1, 2, 3, 4];
		function add(x) { out.n += x }
		function each(a) { a.forEach(add) }
		function other(a) { return a.indexOf(add) }
	`)
	arr := r.global.getOwn(r.atoms.intern("arr")).value()
	reaskCallForTest(t, r, "each", 64, arr)
	reaskCallForTest(t, r, "other", 64, arr)
	out := r.global.getOwn(r.atoms.intern("out")).value().Object()
	if n := out.getOwn(r.atoms.intern("n")).value().Number(); n != 640 {
		t.Fatalf("out.n = %v, want 640", n)
	}
	if e := reaskEntryForTest(r, "each"); e == nil || e.code == nil || e.hostOnly {
		t.Fatalf("each, whose work is forEach's loop, has no code: %+v", e)
	}
	if e := reaskEntryForTest(r, "other"); e == nil || e.code != nil || !e.hostOnly {
		t.Fatalf("other, whose call is indexOf's, was not refused for host operations alone: %+v", e)
	}
	if s.hostRefusals == 0 {
		t.Fatal("no refusal for host operations alone: the test's shape changed")
	}
}

// A function of host operations alone that a native caller's call met
// while it warmed up -- known to its native callers then, its compile put
// off to its budget's end (jitRegNativeCalleeN) -- is compiled for them
// there, as a native caller's ask compiles it, not refused for host
// operations alone as its own ask would be: big, its work Go's
// Object.keys and too large to inline, called by caller's code by the
// handlers once known, had no code at all.
func TestJITHostOnlyKnownCallee(t *testing.T) {
	t.Parallel()
	r, _ := reaskRuntimeForTest(t, `
		var objs = [{ a: 1 }, { b: 2 }, { c: 3 }, { d: 4 }];
		function big(o) { `+strings.Repeat("Object.keys(o); ", 300)+` }
		function caller(n) {
			var s = 0;
			for (var i = 0; i < n; i++) {
				s += i;
				if ((i & 15) === 15) big(objs[i & 3]);
			}
			return s;
		}
	`)
	// caller's code calls big through Go while big warms up, once, and
	// makes big known to it; big's budget is then spent by calls from Go
	// alone, none of which asks for it as a native callee.
	reaskCallForTest(t, r, "caller", 1, Int(40))
	if e := reaskEntryForTest(r, "caller"); e == nil || e.code == nil {
		t.Fatalf("caller has no code: the test's shape changed: %+v", e)
	}
	if cc := r.global.getOwn(r.atoms.intern("big")).value().Object().fn().closure.closureCode; !cc.jitInKnown {
		t.Fatal("big is not known to its native caller: the test's shape changed")
	}
	reaskCallForTest(t, r, "big", 8, r.global.getOwn(r.atoms.intern("objs")).value())
	if e := reaskEntryForTest(r, "big"); e == nil || e.code == nil || !e.callee {
		t.Fatalf("big, known to its native caller, has no code for it: %+v", e)
	}
}

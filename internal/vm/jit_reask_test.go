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
	fn := r.objGetOwn(r.global, r.atoms.intern(name)).value()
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
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure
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
	res := r.objGetOwn(r.global, r.atoms.intern("res")).value().Object()
	if n := r.objGetOwn(res, r.atoms.intern("count")).value().Number(); n != 4000 {
		t.Fatalf("disposed %v times, want 4000", n)
	}
	if n := r.objGetOwn(res, r.atoms.intern("total")).value().Number(); n != 8002000 {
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
	// step is a leaf, run with no frame: with a check due at
	// each call its runs count, and work has code before pick is judged.
	collectWhenDue(t)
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
		reaskCallForTest(t, r, "put", 1, Str(r.newString("a")), Str(r.newString("b")))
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
	arr := r.objGetOwn(r.global, r.atoms.intern("arr")).value()
	reaskCallForTest(t, r, "each", 64, arr)
	reaskCallForTest(t, r, "other", 64, arr)
	out := r.objGetOwn(r.global, r.atoms.intern("out")).value().Object()
	if n := r.objGetOwn(out, r.atoms.intern("n")).value().Number(); n != 640 {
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
	if cc := r.objFn(r.objGetOwn(r.global, r.atoms.intern("big")).value().Object()).closure.closureCode; !cc.jitInKnown {
		t.Fatal("big is not known to its native caller: the test's shape changed")
	}
	reaskCallForTest(t, r, "big", 8, r.objGetOwn(r.global, r.atoms.intern("objs")).value())
	if e := reaskEntryForTest(r, "big"); e == nil || e.code == nil || !e.callee {
		t.Fatalf("big, known to its native caller, has no code for it: %+v", e)
	}
}

// reaskHostOnlyInvalidatedForTest has the global function name refused for
// host operations alone by calls from the host, call; then, if invalidated,
// compiled for the native caller its global caller is, invalidated, and
// refused again by calls from the host. It returns the function's state,
// whose code is refused for host operations alone.
func reaskHostOnlyInvalidatedForTest(t *testing.T, r *Runtime, name string, invalidated bool, call func(n int)) *jitEntry {
	t.Helper()
	refused := func(when string) {
		t.Helper()
		if e := reaskEntryForTest(r, name); e == nil || e.code != nil || !e.hostOnly {
			t.Fatalf("%s, %s, was not refused for host operations alone: the test's shape changed: %+v", name, when, e)
		}
	}
	cl := jitGlobalClosureForTest(r, name)
	call(64)
	refused("called by the host")
	if invalidated {
		reaskCallForTest(t, r, "caller", 1, Int(40))
		e := reaskEntryForTest(r, name)
		if e == nil || e.code == nil || !e.callee || e.invalid {
			t.Fatalf("%s has no code for its native caller: the test's shape changed: %+v", name, e)
		}
		r.jitRegInvalidate(cl, e, "test", jitTierSite{cl, -1, -1})
		if !r.jitRegLifeOf(cl).invalid {
			t.Fatalf("%s is not invalidated: the test's shape changed", name)
		}
		call(64)
		refused("called by the host once invalidated")
	}
	return r.jitRegLifeOf(cl)
}

// A function whose code was invalidated, refused for host operations alone
// since, is checked again at each budget's end, not at every call: its
// budget begins again at the refusal as any refused function's does.
func TestJITHostOnlyInvalidatedCheckedOnceABudget(t *testing.T) {
	t.Parallel()
	for _, invalidated := range []bool{false, true} {
		r, s := reaskRuntimeForTest(t, `
			var o = { n: 0 };
			function put(x) { `+strings.Repeat("o.n = o.n + x; ", 150)+` }
			function caller(n) {
				var s = 0;
				for (var i = 0; i < n; i++) { s += i; if ((i & 15) === 15) put(i); }
				return s;
			}
		`)
		call := func(n int) { reaskCallForTest(t, r, "put", n, Int32(1)) }
		life := reaskHostOnlyInvalidatedForTest(t, r, "put", invalidated, call)
		checks, cl := 0, jitGlobalClosureForTest(r, "put")
		r.jitTest.markCheck = func(c *closure) {
			if c.closureCode == cl.closureCode {
				checks++
			}
		}
		refusals := s.hostRefusals
		call(400)
		// A budget is four runs, and a check spends the run it is made at.
		if checks < 40 || checks > 100 {
			t.Errorf("invalidated %v: %d checks in 400 calls, a budget being four; want one a budget, 100 at most", invalidated, checks)
		}
		if s.hostRefusals != refusals {
			t.Errorf("invalidated %v: asked again %d times with nothing changed", invalidated, s.hostRefusals-refusals)
		}
		if life.invalid {
			t.Errorf("invalidated %v: still waiting for the budget its invalidation began", invalidated)
		}
		// Its native caller's first call has it compiled for it, refused no
		// more: its calls after run that code, and check nothing.
		checks = 0
		compiled := s.compiled + s.reoptimized
		reaskCallForTest(t, r, "caller", 1, Int(6400))
		if e := reaskEntryForTest(r, "put"); e == nil || e.code == nil || !e.callee || e.invalid {
			t.Errorf("invalidated %v: put has no code for its native caller: %+v", invalidated, e)
		}
		if n := s.compiled + s.reoptimized - compiled; checks > 1 || n > 3 || s.hostRefusals != refusals {
			t.Errorf("invalidated %v: %d checks, %d compiles and %d refusals in 400 calls by a native caller; want put's compile alone and caller's own", invalidated, checks, n, s.hostRefusals-refusals)
		}
	}
}

// A function refused for host operations alone is asked again once what it
// was judged on has changed, and compiled, whether its code was invalidated
// before or not: pick, once work, which it calls, has code.
func TestJITHostOnlyInvalidatedAskedOnNativeCall(t *testing.T) {
	t.Parallel()
	// step is a leaf, run with no frame: with a check due at
	// each call its runs count, and work has code before pick is judged.
	collectWhenDue(t)
	for _, invalidated := range []bool{false, true} {
		r, s := reaskRuntimeForTest(t, `
			var o = { n: 0 };
			function step(i) { return (i * 3 + 1) | 0 }
			function work(x) {
				var s = 0;
				for (var i = 0; i < 4; i++) s = (s + step(i)) | 0;
				return (s + x) | 0;
			}
			function pick(x) { `+strings.Repeat("o.n = x; ", 150)+` return x & 1 ? work(x) : x }
			function caller(n) {
				var s = 0;
				for (var i = 0; i < n; i++) { s += i; if ((i & 15) === 15) s += pick(i - 15); }
				return s;
			}
		`)
		// work warms, so that pick's call of it is not native yet.
		reaskCallForTest(t, r, "work", 2, Int32(1))
		reaskHostOnlyInvalidatedForTest(t, r, "pick", invalidated, func(n int) {
			reaskCallForTest(t, r, "pick", n, Int32(2))
		})
		refusals := s.hostRefusals
		reaskCallForTest(t, r, "work", 64, Int32(1))
		if e := reaskEntryForTest(r, "work"); e == nil || e.code == nil {
			t.Fatal("work has no code")
		}
		for i := range 64 {
			want := float64(i)
			if i&1 == 1 {
				want += 22
			}
			if v := reaskCallForTest(t, r, "pick", 1, Int32(int32(i))); v.Number() != want {
				t.Fatalf("invalidated %v: pick(%d) = %v, want %v", invalidated, i, v, want)
			}
		}
		if e := reaskEntryForTest(r, "pick"); e == nil || e.code == nil || e.invalid {
			t.Errorf("invalidated %v: pick, whose call of work is native now, has no code (%d refusals since): %+v", invalidated, s.hostRefusals-refusals, e)
		}
	}
}

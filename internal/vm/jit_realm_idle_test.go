//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"runtime"
	"runtime/debug"
	"slices"
	"testing"
	"time"
)

// idleClocks has r's JIT see the collections and its flush find, each time
// each is called, an age gone by since its last look, and so the looks at
// the idle functions (idleAge).
func idleClocks(t *testing.T, r *Runtime) (each func()) {
	pass := testClocks(t, r)
	return func() { pass(idleAge) }
}

// testClocks has r's clocks go by only as pass says. A look that r took by the
// time before them, as one without its JIT's state yet does, puts none off.
func testClocks(t *testing.T, r *Runtime) (pass func(time.Duration)) {
	t.Helper()
	tick := uint64(1)
	jitRunClocksForTest(t, r)
	r.jitTest.flushNow = func() uint64 { return tick }
	r.jitTest.epochNow = func() uint64 { return tick }
	if m := r.weakMaps; m != nil {
		m.idle.next = 0
	}
	return func(d time.Duration) { tick += uint64(d / jitEpochTime) }
}

// idleClocksForTest is testClocks for tests that are built without the JIT, too.
func idleClocksForTest(t *testing.T, r *Runtime) { testClocks(t, r) }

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

// A function that ran since the last look keeps its caches for idleAge,
// however many of the collector's cycles and turns end meanwhile, and loses
// them at the second look after its run.
func TestJITIdleLookWaits(t *testing.T) {
	// Serial: collections, forced, between its turns.
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	jitDefaultsForTest(r)
	pass := testClocks(t, r)
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	// n turns, a cycle before each, in d.
	turns := func(n int, d time.Duration) {
		t.Helper()
		for range n {
			pass(d / time.Duration(n))
			collectCycle(r)
			run("0")
		}
	}
	run(`var o = {a: 1, b: 2};
		function f(o) { return o.a + o.b }`)
	turns(1, idleAge)
	run("f(o); f(o)")
	want := siteEntries(r, "f")
	if want == 0 {
		t.Fatal("f's sites hold nothing")
	}
	var gone time.Duration
	for _, c := range []struct {
		after time.Duration
		want  int
	}{
		{0, want},
		{idleAge - time.Second, want},
		// The first look after its run finds that it ran.
		{idleAge, want},
		{2*idleAge - time.Second, want},
		{2 * idleAge, 0},
	} {
		turns(5, c.after-gone)
		gone = c.after
		if got := siteEntries(r, "f"); got != c.want {
			t.Errorf("%v after a look and f's run its sites hold %d entries, want %d", c.after, got, c.want)
		}
	}
}

// A compile done in the background, whose function no longer runs, is
// installed at a look, as a turn that enters no function installs none: what it
// was made from held the function's feedback for as long as the program did
// little else.
func TestJITIdleLookInstallsCompiles(t *testing.T) {
	// Serial: collections, forced, between its turns.
	// Installed at no check before the look.
	r := jitBackgroundForTest(t, math.MaxUint16)
	s := r.jitState()
	pass := testClocks(t, r)
	for call := 0; len(s.regJobs) == 0; call++ {
		if call > 100 {
			t.Fatalf("no compile handed over (%s)", jitBackgroundStateForTest(r, jitGlobalClosureForTest(r, "sum")))
		}
		jitCallForTest(t, r, `sum(10)`, 45)
	}
	j := s.regJobs[0]
	for end := time.Now().Add(time.Minute); j.state.Load() != jitJobDone; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the compile is not done after a minute")
		}
	}
	turn := func() {
		t.Helper()
		collectCycle(r)
		jitCallForTest(t, r, `0`, 0)
	}
	// The runtime's first look comes at the first turn that follows a cycle,
	// which may be one of those above or not: here at the latest, while no
	// check installs. The next is idleAge after it.
	turn()
	if m := r.weakMaps; m == nil || m.idle.next == 0 {
		t.Fatal("no look at the first turn after a cycle")
	}
	r.jitStress.checks = 0
	turn()
	if len(s.regJobs) == 0 {
		t.Fatal("installed before a look: the test shows nothing")
	}
	pass(idleAge)
	turn()
	if n := len(s.regJobs); n != 0 {
		t.Errorf("%d compiles wait still after a look", n)
	}
}

// A program that does one kind of work after another comes back to a function
// after many of the collector's cycles, its code flushed: compiled again, the
// function's code takes the layouts its sites met before, those they meet
// late in each round too, and is not left for them.
func TestJITIdleRoundsKeepLearned(t *testing.T) {
	// Serial: collections, forced, between its rounds.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	// It counts the times the code was left for a layout, which the stress
	// adds to.
	r.jitStress = jitStressConfig{}
	jitDefaultsForTest(r)
	r.SetJITBackground(false)
	pass := testClocks(t, r)
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(`var often = {a: 1, b: 2}, late = {b: 1, c: 1, a: 2};
		function f(o) { let s = o.a; s += o.b; return s }
		function round() { let s = 0; for (let i = 0; i < 6000; i++) s += f(i < 5000 ? often : late); return s }`)
	var left []uint64
	for range 4 {
		run("round()")
		left = append(left, r.jit.shapeDeopts)
		for range 10 {
			pass(time.Second)
			collectCycle(r)
			run("0")
		}
	}
	if r.jit.flushed == 0 {
		t.Fatal("no code was compiled and flushed: the test does not reach it")
	}
	if left[0] == 0 {
		t.Fatal("the first round's code was not left for the late layout: the test does not reach it")
	}
	if left[3] != left[0] {
		t.Errorf("the code was left for a layout %d times in the first round and %d in the three after, want none", left[0], left[3]-left[0])
	}
}

// idleKeeping has r's f, called for one object each of n classes whose
// methods hold size bytes, keep what its sites do of the last.
func idleKeeping(t *testing.T, r *Runtime, size int) (run func(string) error) {
	t.Helper()
	run = func(src string) error {
		t.Helper()
		_, err := r.Run(compileForTest(t, src))
		return err
	}
	if err := run(fmt.Sprintf(`
		function f(o) { return o.m() + o.a }
		function serve() {
			const data = new Uint8Array(%d);
			class C { constructor() { this.a = 1 } m() { return data.length } }
			return f(new C)
		}
		for (let i = 0; i < 4; i++) serve(); 0`, size)); err != nil {
		t.Fatal(err)
	}
	return run
}

// A script that fits its runtime's memory limit without what the sites of
// functions keep that no longer run is not stopped for that, though no look
// is due: the measure does not count what they keep, and the next collection
// takes it. What the script itself holds past the limit stops it as ever.
func TestJITIdleLimitLetsGo(t *testing.T) {
	// Serial: collections, forced, between its turns.
	const limit, size = 32 << 20, 6 << 20
	r := newTestRuntime(t, Config{JIT: true, MemoryLimit: limit})
	defer r.Close()
	jitDefaultsForTest(r)
	testClocks(t, r)
	run := idleKeeping(t, r, size)
	if siteEntries(r, "f") == 0 {
		t.Fatal("f's sites hold nothing: the test does not reach it")
	}
	for i := range 3 {
		// Within one turn, a buffer that fits only without what f keeps, and
		// f's sites filled again.
		if err := run(fmt.Sprintf("{ const b = new Uint8Array(%d); b[0] = 1 }", limit-size)); err != nil {
			t.Fatalf("time %d: %v", i, err)
		}
		r.endTurn()
		r.heap.CollectMajor()
		// A layout alone holds nothing but names.
		for site, c := range r.objFn(globalObject(r, "f")).closure.ic {
			if c.shape != noShape && (c.shape.proto != 0 || c.p1 != 0 || c.p2 != 0 || c.poly != nil) {
				t.Fatalf("time %d: site %d of f names an object after a collection", i, site)
			}
		}
		if err := run("for (let i = 0; i < 4; i++) serve(); 0"); err != nil {
			t.Fatalf("time %d: %v", i, err)
		}
	}
	// In one turn, where no look comes between.
	if err := run(fmt.Sprintf(`
		function big() { const b = new Uint8Array(%d); b[0] = 1 }
		for (let i = 0; i < 3; i++) { big(); for (let j = 0; j < 4; j++) serve() }
		big()`, limit-2*size)); err != nil {
		t.Fatalf("filled and emptied within a turn: %v", err)
	}
	if err := run(fmt.Sprintf("var held = new Uint8Array(%d); new Uint8Array(%d)", limit/2, limit/2)); !errors.Is(err, ErrMemoryLimit) {
		t.Errorf("two buffers of half the limit gave %v, want ErrMemoryLimit", err)
	}
}

// What a running function's sites hold stays where the limit has the others'
// let go of, and the function goes on with it.
func TestJITIdleLimitKeepsRunning(t *testing.T) {
	// Serial: collections, forced, between its turns.
	const limit = 16 << 20
	r := newTestRuntime(t, Config{JIT: true, MemoryLimit: limit})
	defer r.Close()
	jitDefaultsForTest(r)
	testClocks(t, r)
	var inside []int
	r.objSetOwnRaw(r.global, r.atoms.intern("look"), Obj(r.newNativeFunc("look", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		r.jitLimitLook()
		inside = append(inside, siteEntries(r, "f"), siteEntries(r, "g"))
		return Undefined, nil
	})), propDefault)
	v, err := r.Run(compileForTest(t, `
		var o = {a: 1, b: 2};
		function g(o) { return o.a + o.b }
		function f(o) { let s = o.a + o.b + g(o); look(); return s + o.a + o.b }
		f(o)`))
	if err != nil || v.Number() != 9 {
		t.Fatalf("f(o) = %v, %v, want 9", v, err)
	}
	if want := []int{2, 0}; !slices.Equal(inside, want) {
		t.Errorf("f, running, and g hold %v entries after the look, want %v", inside, want)
	}
}

// Where more than half of the process's memory limit is alive, or of the
// runtime's own used, a look comes at each of the collector's cycles, however
// short the last is ago.
func TestJITIdleShortMemoryLooks(t *testing.T) {
	// Serial: the process's memory limit.
	was := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(was)
	for _, c := range []struct {
		name string
		own  int64
		// process is the process's limit in halves of what is alive, 0 for
		// one far off.
		process int64
		short   bool
	}{
		{"no limit near", 0, 0, false},
		{"the process's", 0, 3, true},
		{"its own, far", 128 << 20, 0, false},
		{"its own", 7 << 20, 0, true},
	} {
		r := newTestRuntime(t, Config{JIT: true, MemoryLimit: c.own})
		defer r.Close()
		jitDefaultsForTest(r)
		pass := testClocks(t, r)
		run := idleKeeping(t, r, 1<<20)
		collectCycle(r)
		var m runtime.MemStats
		// Go's alone: the process's limit is GOMEMLIMIT, which is on it.
		runtime.ReadMemStats(&m)
		limit := int64(8*m.Sys + 1<<30)
		if c.process != 0 {
			limit = int64(m.HeapAlloc) * c.process / 2
		}
		debug.SetMemoryLimit(limit)
		for range 6 {
			pass(time.Second)
			collectCycle(r)
			if err := run("0"); err != nil {
				t.Fatal(err)
			}
		}
		debug.SetMemoryLimit(was)
		if got := siteEntries(r, "f"); (got == 0) != c.short {
			countErrorf(t, "%s: f's sites hold %d entries six seconds after its last run", c.name, got)
		}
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
	var refs []*heapWeakObj
	r.objSetOwnRaw(r.global, r.atoms.intern("track"), Obj(r.newNativeFunc("track", 0, func(_ *Runtime, _ Value, args []Value) (Value, error) {
		refs = append(refs, watchObject(r, args[0].Object()))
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
		collectCycle(r)
		run("0")
	}
	r.heap.CollectMajor()
	alive := 0
	for _, w := range refs {
		if w.alive() {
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

// idleBurstsRuntime is a runtime that compiles on the spot and evaluates src,
// with f and o of it, f's closure, and idle, which idles it: collections with
// a turn's end after each, the flush's age gone by at each.
func idleBurstsRuntime(t *testing.T, cfg Config, src string) (r *Runtime, call func() bool, cl *closure, idle func(looks int)) {
	t.Helper()
	r = newTestRuntime(t, cfg)
	t.Cleanup(r.Close)
	jitDefaultsForTest(r)
	r.SetJITBackground(false)
	each := idleClocks(t, r)
	run := func(src string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	run(src)
	fn, o := run("f"), run("o")
	cl = r.objFn(fn.Object()).closure
	call = func() bool {
		t.Helper()
		if _, err := r.Call(fn, Undefined, []Value{o}); err != nil {
			t.Fatal(err)
		}
		return cl.jitReg != nil && cl.jitReg.code != nil
	}
	return r, call, cl, func(looks int) {
		for range looks {
			each()
			collectCycle(r)
			run("0")
		}
	}
}

const (
	idleStraight = `var o = {a: 1, b: 2, m(x) { return x + this.a }};
		function f(o) { let s = o.a + o.b; s += o.m(3); if (s > 100) s -= o.b * 2; return s + o.a }`
	idleLoop = `var o = {a: 1, b: 2, m(x) { return x + this.a }};
		function f(o) { let s = 0; for (let i = 0; i < 60; i++) s += o.a + o.b; return s + o.m(3) }`
)

// A function called in bursts, its sites' caches emptied while it idles
// between them, is compiled as soon as one that never idles, however short
// its bursts, and with its sites fed: its code leaves at none of them. Only
// where its compile was due as it first idled is it compiled a call later.
func TestJITIdleBurstsCompile(t *testing.T) {
	// Serial: collections, forced, between its bursts.
	// And no others: the compile is due, and the sites are emptied, after so
	// many runs.
	collectWhenDue(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for name, src := range map[string]string{"straight": idleStraight, "loop": idleLoop} {
		_, call, _, _ := idleBurstsRuntime(t, Config{JIT: true}.withNative(true), src)
		want := 1
		for !call() {
			want++
		}
		for _, burst := range []int{1, 2, 5, 19, 20, 50, 100, 399} {
			t.Run(fmt.Sprintf("%s/%d", name, burst), func(t *testing.T) {
				// Serial: collections, forced, between its bursts.
				r, call, cl, idle := idleBurstsRuntime(t, Config{JIT: true}.withNative(true), src)
				emptied, want := false, want
				for i := 1; !call(); i++ {
					if i == want {
						t.Fatalf("not compiled in %d runs, the function that never idles in as many", i)
					}
					if i%burst != 0 {
						continue
					}
					due := r.jit != nil && r.jit.idleDue(cl.closureCode)
					idle(4)
					switch n := cl.sitesHeld(); {
					case n == 0:
						if due && !emptied {
							want++
						}
						emptied = true
						if l := r.jit.regLearned[cl.jitRegKey]; l != nil && jitRegFedOwn(cl, cl.reg, l) {
							t.Fatal("a native caller would have it compiled with its sites empty")
						}
					case !due:
						t.Fatalf("its sites hold %d layouts after it idled, its compile not due", n)
					}
				}
				if burst < want && !emptied {
					t.Error("its sites were never emptied: the test does not reach it")
				}
				if n := cl.sitesHeld(); n < 3 {
					t.Errorf("compiled with %d layouts at its sites", n)
				}
				for range 1000 {
					call()
				}
				if n := r.jit.regLearned[cl.jitRegKey].deopts; n != 0 {
					t.Errorf("its code left %d times for what it had not learned", n)
				}
			})
		}
	}
}

// A function whose compile is due keeps its sites' caches for the call that
// makes it only where it is known to come back, and no longer than twice as
// long as it has ever idled before it ran again.
func TestJITIdleDueLetsGo(t *testing.T) {
	// Serial: collections, forced, between its runs.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const rhythm = 3
	for _, back := range []bool{false, true} {
		r, call, cl, idle := idleBurstsRuntime(t, Config{JIT: true}.withNative(true), idleStraight)
		runs := 0
		for r.jit == nil || !r.jit.idleDue(cl.closureCode) {
			if call() {
				t.Fatalf("compiled in %d runs, never due", runs)
			}
			if runs++; back && runs == 100 {
				idle(rhythm)
			}
		}
		looks := 0
		for ; cl.sitesHeld() != 0; looks++ {
			if looks > 100 {
				t.Fatal("its sites are never emptied")
			}
			idle(1)
		}
		// The first look after a run finds that it ran: it had not at the
		// others of the rhythm's.
		if want := map[bool]int{false: 1 + 1, true: 1 + 2*(rhythm-1)}[back]; looks != want {
			t.Errorf("known to come back %v: emptied after %d looks, want %d", back, looks, want)
		}
	}
}

// A run that is long gets its code within the run, however few and far
// between the function's runs are, and the baseline tier takes the function
// after as many runs as one that never idles.
func TestJITIdleLongRunCompiles(t *testing.T) {
	// Serial: collections, forced, between its runs.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `var o = {a: 1, b: 2, n: 1};
		function f(o) { let s = 0; for (let i = 0; i < o.n; i++) s += o.a + o.b; return s }`
	r, call, cl, idle := idleBurstsRuntime(t, Config{JIT: true}.withNative(true), src)
	for range 3 {
		if call() {
			t.Fatal("compiled for a run of one turn")
		}
		idle(4)
	}
	if cl.sitesHeld() != 0 {
		t.Fatal("its sites were not emptied: the test does not reach it")
	}
	if _, err := r.Run(compileForTest(t, "o.n = 3e6")); err != nil {
		t.Fatal(err)
	}
	if !call() || cl.jitReg.life.ssaStats.entries == 0 {
		t.Error("a run of three million turns ends in the interpreter")
	}

	jitTestSwitch(t, func(jc *jitTestConfig) { jc.baselineTier, jc.baselineOnly = true, true })
	var runs [2]int
	for k, idles := range []bool{false, true} {
		r, _, cl, idle := idleBurstsRuntime(t, Config{JIT: true}.withNative(true), idleStraight)
		for cl.jitBL == nil {
			if runs[k]++; runs[k] > 1000 {
				t.Fatalf("no baseline code, idling %v", idles)
			}
			// A turn a run, whose end takes up what is due.
			if _, err := r.Run(compileForTest(t, "f(o)")); err != nil {
				t.Fatal(err)
			}
			if idles && cl.jitBL == nil {
				idle(4)
			}
		}
	}
	if runs[1] > runs[0] {
		t.Errorf("baseline code after %d runs with idling between, %d without", runs[1], runs[0])
	}
	t.Logf("baseline code after %d runs, %d with idling between", runs[0], runs[1])
}

// A host of a hundred functions, each called for a request now and then, a
// few of them for most requests: 4,000 requests, each with a class of its
// own, passed to one function 1 to 40 times. The requests its functions keep
// alive are those of the functions that still run, not of every function
// that ever ran, and once no request comes, none is. The functions' sites
// deoptimize, and what they learned is let go of, again and again: none
// deoptimizes past its bound (boundStrict).
func TestJITIdleManyFunctions(t *testing.T) {
	// Serial: collections, forced, between its requests.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	r.SetJITBackground(false)
	tick := uint64(1)
	jitRunClocksForTest(t, r)
	r.jitTest.flushNow = func() uint64 { return tick }
	r.jitTest.epochNow = func() uint64 { return tick }
	var refs []*heapWeakObj
	r.objSetOwnRaw(r.global, r.atoms.intern("track"), Obj(r.newNativeFunc("track", 0, func(_ *Runtime, _ Value, args []Value) (Value, error) {
		refs = append(refs, watchObject(r, args[0].Object()))
		return Undefined, nil
	})), propDefault)
	run := func(src string) {
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(`var fs = [];
		function request(i, n) {
			const data = {};
			class C { constructor() { this.a = 1; this.b = 2 } m(x) { return x + this.a + (data ? 0 : 1) } }
			const o = new C;
			track(data);
			for (let k = 0; k < n; k++) fs[i](o);
		}`)
	const functions, requests = 100, 4000
	for i := range functions {
		run(fmt.Sprintf("fs.push(function f%d(o) { let s = o.a + o.b; s += o.m(3); if (s > 100) s -= o.b * 2; return s + o.a })", i))
	}
	look := func() (alive int) {
		tick += jitFlushAge / 4
		// An idleAge gone by too.
		r.weakMapRegistry().idle.next = 0
		collectCycle(r)
		run("0")
		r.heap.CollectMajor()
		refs = slices.DeleteFunc(refs, func(w *heapWeakObj) bool { return !w.alive() })
		return len(refs)
	}
	rnd := rand.New(rand.NewSource(1))
	pick := rand.NewZipf(rnd, 1.05, 3, functions-1)
	most, after := 0, 0
	for q := range requests {
		run(fmt.Sprintf("request(%d,%d)", pick.Uint64(), 1+rnd.Intn(40)))
		if q%50 == 49 {
			most = max(most, look())
		}
	}
	// The functions' caches never emptied, some 500 were, and those left at
	// the end for good.
	if most > 380 {
		t.Errorf("%d requests alive at a look: want 380 at most", most)
	}
	for look() != 0 {
		if after++; after == 50 {
			t.Fatalf("%d requests alive %d looks after the last", len(refs), after)
		}
	}
}

// A look in the middle of a turn (jitLimitLook) spares the functions that wait in the calls it was
// made from, whichever tier runs them, and lets go of the others: chains of
// waiting levels -- plain calls, one inlined in its caller's code, a
// generator's step, a host function that runs a script -- each of which goes
// on at sites it had passed before the look. Emptied all the same, as a call
// a level waits for may change its sites, the sites are only fed again.
func TestJITIdleLimitWaitingLevels(t *testing.T) {
	t.Parallel()
	const src = `
		var p = {a: 1, b: 2, c: 3}, q = {b: 2, c: 3, a: 1}, looking = false, sum = 0;
		function idle(o) { return o.a + o.c }
		function end(o) { let s = o.a; if (looking) script("mid(q)"); s += o.b * 10 + o.a; return s }
		function mid(o) { let s = o.b; if (looking) look(); s += o.c * 10 + o.b; return s }
		function* steps(o) { let s = o.c; s += end(o); yield s + o.a * 100 + o.c; yield o.b }
		function low(o) { let s = o.a; for (const v of steps(o)) s += v + o.b; return s + o.c * 1000 + o.a }
		function top(o) { let s = o.b + low(o); return s + o.a * 10000 + o.b }
		function looked() { looking = true; const v = top(p) * 7 + top(q); looking = false; return v }
		function warm(n) { for (let i = 0; i < n; i++) sum += idle(p) + top(p) + top(q) + mid(q) }`
	names := []string{"top", "low", "steps", "end", "mid"}
	for _, m := range []struct {
		name  string
		cfg   Config
		runs  int
		tiers func(*jitTestConfig)
		// has reports whether a function's code is of the mode's tier.
		has func(r *Runtime, cc *closureCode) bool
	}{
		{"handlers", Config{JIT: true}.withNative(true), 2, nil, func(_ *Runtime, cc *closureCode) bool { return !cc.jitHasCode() }},
		{"table", Config{JIT: true}.withNative(false), 2, nil, func(_ *Runtime, cc *closureCode) bool { return !cc.jitHasCode() }},
		{"baseline", Config{JIT: true}.withNative(true), 1500, func(jc *jitTestConfig) { jc.baselineTier, jc.baselineOnly = true, true },
			func(_ *Runtime, cc *closureCode) bool { return cc.jitBL != nil || cc.jitBLTyped != nil }},
		{"optimized", Config{JIT: true}.withNative(true), 3000, nil,
			func(r *Runtime, cc *closureCode) bool {
				return cc.jitReg != nil && cc.jitReg.code != nil || r.jit.inlinedTemplates()[cc]
			}},
	} {
		for _, empty := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/emptied=%v", m.name, empty), func(t *testing.T) {
				t.Parallel()
				if m.name == "optimized" && !jitSSABackend {
					t.Skip("no SSA backend on this architecture")
				}
				if m.tiers != nil {
					jitTestSwitch(t, m.tiers)
				}
				r := newTestRuntime(t, m.cfg)
				defer r.Close()
				jitDefaultsForTest(r)
				r.SetJITBackground(false)
				testClocks(t, r)
				looks, coded, inlined := 0, 0, 0
				host := func(name string, f func(r *Runtime, args []Value) (Value, error)) {
					r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 0, func(r *Runtime, _ Value, args []Value) (Value, error) {
						return f(r, args)
					})), propDefault)
				}
				held := func() (n []int) {
					for _, name := range names {
						n = append(n, siteEntries(r, name))
					}
					return n
				}
				host("script", func(r *Runtime, args []Value) (Value, error) {
					return r.Run(compileForTest(t, r.StrCopyGo(args[0].String())))
				})
				host("look", func(r *Runtime, _ []Value) (Value, error) {
					looks++
					for _, name := range names {
						cc := r.objFn(globalObject(r, name)).closure.closureCode
						if m.has(r, cc) {
							coded++
						}
						if r.jit.inlinedTemplates()[cc] {
							inlined++
						}
					}
					was := held()
					// Code compiled feeds no emptied site again.
					if slices.Contains(was, 0) && (!empty || looks == 1) {
						t.Errorf("the levels' sites hold %v entries before the look: the test does not reach it", was)
					}
					r.jitLimitLook()
					if got := held(); !slices.Equal(got, was) {
						t.Errorf("the waiting levels' sites hold %v entries after the look, %v before", got, was)
					}
					idle := r.objFn(globalObject(r, "idle")).closure.closureCode
					if n := siteEntries(r, "idle"); n != 0 && !idle.jitHasCode() && !r.jit.inlinedTemplates()[idle] {
						t.Errorf("the sites of a function that does not run hold %d entries after the look", n)
					}
					if empty {
						for _, name := range names {
							r.objFn(globalObject(r, name)).closure.closureCode.sitesForget()
						}
					}
					return Undefined, nil
				})
				run := func(src string) float64 {
					t.Helper()
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatal(err)
					}
					return v.Number()
				}
				run(src)
				want := run("top(p) * 7 + top(q)")
				run(fmt.Sprintf("warm(%d)", m.runs))
				for range 3 {
					if got := run("looked()"); got != want {
						t.Errorf("with looks under it the chain gave %v, want %v", got, want)
					}
				}
				if got := run("top(p) * 7 + top(q)"); got != want {
					t.Errorf("after the looks the chain gave %v, want %v", got, want)
				}
				if m.name == "optimized" && inlined == 0 {
					t.Error("no level is inlined in its caller's code: the test does not reach it")
				}
				if looks != 6 || coded < looks*3 {
					t.Errorf("%d looks, %d levels of the mode's tier: want 6 looks, with three levels at least each", looks, coded)
				}
			})
		}
	}
}

// QJS_JIT_STRESS's looks=N lets go of the functions without code that do not
// run at a poll every N counts, in the middle of a turn, the clocks held too.
func TestJITIdleStressLooks(t *testing.T) {
	t.Parallel()
	for _, looks := range []uint16{0, 8} {
		r := newTestRuntime(t, Config{JIT: true})
		defer r.Close()
		jitDefaultsForTest(r)
		r.jitStress = parseJITStress(fmt.Sprintf("looks=%d", looks))
		held := -1
		r.objSetOwnRaw(r.global, r.atoms.intern("held"), Obj(r.newNativeFunc("held", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			held = siteEntries(r, "f")
			return Undefined, nil
		})), propDefault)
		if _, err := r.Run(compileForTest(t, fmt.Sprintf(`
			function f(o) { return o.a }
			f({a: 1}); f({a: 2});
			let n = 0;
			for (let i = 0; i < %d; i++) n += i;
			held(); n`, 2*interruptCheckInterval))); err != nil {
			t.Fatal(err)
		}
		if (held == 0) != (looks != 0) {
			t.Errorf("looks=%d: f's site holds %d entries once a loop has polled", looks, held)
		}
	}
}

func init() { idleSeenForTest = func(k *idleKeep) (n, room int) { return len(k.seen), cap(k.seen) } }

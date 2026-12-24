//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math/rand"
	"runtime"
	"slices"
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
	cl = fn.Object().fn().closure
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
			collectCycle()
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
	var refs []weak.Pointer[Object]
	r.global.setOwnRaw(r.atoms.intern("track"), Obj(r.newNativeFunc("track", 0, func(_ *Runtime, _ Value, args []Value) (Value, error) {
		refs = append(refs, weak.Make(args[0].Object()))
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
		for e := gcEpoch.Load(); gcEpoch.Load() == e; {
			runtime.GC()
			runtime.Gosched()
		}
		run("0")
		runtime.GC()
		refs = slices.DeleteFunc(refs, func(w weak.Pointer[Object]) bool { return w.Value() == nil })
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

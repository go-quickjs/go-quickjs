package vm

import (
	"fmt"
	"runtime"
	"testing"
	"time"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestRegCallCachesReleasedAtTurnEnd: a call site's cache in a template
// the program shares -- a library's each -- holds the closure it called
// last, and that closure what it captured. Once the turn that made them
// has ended, and the program let go of what it captured, it is
// collected: the turn's end empties the caches (releaseRegCalls). Held,
// a finished benchmark's whole graph had stayed live through the next.
func TestRegCallCachesReleasedAtTurnEnd(t *testing.T) {
	steps := []string{
		`function each(f) { return f(); }
		 var keep = { graph: [1, 2, 3] };
		 function use() { var o = keep; return each(() => o); }
		 use(); use(); use();
		 keep`,
		`keep = undefined; 0`,
	}
	fns := make([]*bytecode.Function, len(steps))
	for i, s := range steps {
		fns[i] = compileForTest(t, s)
	}
	before := RegsBuilt()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(fns[0])
	if err != nil {
		t.Fatal(err)
	}
	if !v.IsObject() {
		t.Fatalf("got %v, want the object", v)
	}
	ref := weak.Make(v.Object())
	v = Undefined
	if built := RegsBuilt() - before; built < 2 {
		t.Fatalf("only %d functions ran as register code", built)
	}
	if n := len(r.weakMaps.calls.held); n != 0 {
		t.Errorf("%d templates' call caches held after their turn ended", n)
	}
	for _, name := range []string{"each", "use"} {
		fv, err := r.getProp(r.global, r.atoms.intern(name), Obj(r.global))
		if err != nil || !fv.IsObject() {
			t.Fatalf("%s = %v, %v", name, fv, err)
		}
		cc := fv.Object().fn().closure.closureCode
		if len(cc.regCalls) == 0 {
			t.Fatalf("%s has no call caches", name)
		}
		for i, e := range cc.regCalls {
			if e.callee != nil {
				t.Errorf("%s's call site %d holds its callee after its turn ended", name, i)
			}
		}
		if cc.regCallsHeld {
			t.Errorf("%s is still on the turn's list after its end", name)
		}
	}
	if _, err := r.Run(fns[1]); err != nil {
		t.Fatal(err)
	}
	if !collected(r, ref) {
		t.Errorf("the object the last turn's closure captured survived it")
	}
}

// TestRegCallFeedbackOutlivesTurn: what a call site called is kept, held
// weakly, past the turn whose end let its cache go (regCallSeen): a
// function warmed in one turn and compiled in the next finds its calls'
// targets where they were (regCallsRestored), as V8's call feedback holds
// a target while it lives -- and a site whose callee is gone finds none.
func TestRegCallFeedbackOutlivesTurn(t *testing.T) {
	steps := []string{
		`function g() { return 1; }
		 var h = function () { return 2; };
		 function f() { return g() + h(); }
		 for (var i = 0; i < 10; i++) f();
		 f`,
		`h = undefined; 0`,
	}
	fns := make([]*bytecode.Function, len(steps))
	for i, s := range steps {
		fns[i] = compileForTest(t, s)
	}
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(fns[0])
	if err != nil {
		t.Fatal(err)
	}
	cl := v.Object().fn().closure
	if len(cl.regCalls) < 2 {
		t.Fatalf("f has %d call caches, want 2", len(cl.regCalls))
	}
	for i, e := range cl.regCalls {
		if e.callee != nil {
			t.Fatalf("site %d's cache holds its callee after its turn ended", i)
		}
	}
	gv, err := r.getProp(r.global, r.atoms.intern("g"), Obj(r.global))
	if err != nil || !gv.IsObject() {
		t.Fatalf("g = %v, %v", gv, err)
	}
	hv, err := r.getProp(r.global, r.atoms.intern("h"), Obj(r.global))
	if err != nil || !hv.IsObject() {
		t.Fatalf("h = %v, %v", hv, err)
	}
	h := weak.Make(hv.Object())
	hv = Undefined
	if _, err := r.Run(fns[1]); err != nil {
		t.Fatal(err)
	}
	if !collected(r, h) {
		t.Fatal("h, which nothing but f's call site held, survived")
	}
	calls := r.regCallsRestored(cl, -1)
	var got []*Object
	for _, e := range calls {
		if e.callee != nil {
			got = append(got, e.callee)
		}
	}
	if len(got) != 1 || got[0] != gv.Object() {
		t.Errorf("f's call sites restored to %v, want g's alone", got)
	}
	if e := calls[0]; e.callee == gv.Object() && (e.cl == nil || e.rc == nil || e.kind&^regCallMarks != regCallThis) {
		t.Errorf("g's site restored as %+v, want its closure, code and a plain call's kind", e)
	}
}

// TestRegCallsReleaseTheTurnsOwn: a turn's end lets go of the call caches
// of the templates the turn filled, and visits no other. After a thousand
// scripts, each a template of its own with a call site, run one a turn,
// the next turn's list holds the one template whose caches it fills, its
// own. Its end had gone through every template whose caches any turn had
// made, alive or collected but not yet found gone: a test running twenty
// thousand scripts one a turn spent three quarters of its time there,
// each turn's end longer than the last until the collector came.
func TestRegCallsReleaseTheTurnsOwn(t *testing.T) {
	t.Parallel()
	setup := compileForTest(t, `function f() { return 1; }`)
	scripts := make([]*bytecode.Function, 1000)
	for i := range scripts {
		scripts[i] = compileForTest(t, `f() + f()`)
	}
	last := compileForTest(t, `f() + held()`)
	r := newTestRuntime(t, Config{})
	defer r.Close()
	r.global.setOwnRaw(r.atoms.intern("held"), r.NewFunction("held", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		return Float(float64(len(r.weakMapRegistry().calls.held))), nil
	}), propDefault)
	if _, err := r.Run(setup); err != nil {
		t.Fatal(err)
	}
	for _, s := range scripts {
		if v, err := r.Run(s); err != nil || v != Float(2) {
			t.Fatalf("got %v, %v, want 2", v, err)
		}
		if n := len(r.weakMaps.calls.held); n != 0 {
			t.Fatalf("%d templates held after their turn ended", n)
		}
	}
	if v, err := r.Run(last); err != nil || v != Float(2) {
		t.Fatalf("got %v, %v, want 2: the turn held one template, its own", v, err)
	}
}

// callReleaseHooks gives r's script collect(), which runs the collector,
// and track(o) and alive(), which hold o weakly from Go and say whether
// it lives: what a script cannot ask within one turn, where a WeakRef's
// target lives to the turn's end.
func callReleaseHooks(r *Runtime) {
	var ref weak.Pointer[Object]
	set := func(name string, n int, fn func(rt *Runtime, this Value, args []Value) (Value, error)) {
		r.global.setOwnRaw(r.atoms.intern(name), Obj(r.newNativeFunc(name, n, fn)), propDefault)
	}
	set("collect", 0, func(*Runtime, Value, []Value) (Value, error) {
		// A cycle, and its count (gcEpoch), which a finalizer the cycle
		// queues makes, on a goroutine of its own.
		e := gcEpoch.Load()
		runtime.GC()
		for i := 0; i < 1000 && gcEpoch.Load() == e; i++ {
			time.Sleep(time.Millisecond)
		}
		runtime.GC()
		return Undefined, nil
	})
	set("track", 1, func(_ *Runtime, _ Value, args []Value) (Value, error) {
		ref = weak.Make(args[0].Object())
		return Undefined, nil
	})
	set("alive", 0, func(*Runtime, Value, []Value) (Value, error) {
		return Bool(ref.Value() != nil), nil
	})
}

// callReleaseScript makes, in one turn, an object that only the closure
// each's call site called last captures, runs the collector, runs a loop
// past a back-edge budget, and asks whether the object survived another
// collection. use runs a frame deeper than spin, so that the frame that
// made the closure is one the sweep finds returned, not one spin's reuses.
const callReleaseScript = `
	function each(f) { return f(); }
	function use() { var o = { graph: [1, 2, 3] }; track(o); return each(() => o).graph.length; }
	function deeper() { return use(); }
	function spin(n) { var s = 0; for (var i = 0; i < n; i++) s += i; return s; }
	deeper();
	collect();
	spin(5000);
	collect();
	alive()`

// TestRegCallCachesReleasedAtCollection: a call site's cache lets go of
// the closure it called last once the collector has run, within the turn
// that filled it, at the next back-edge budget's check
// (releaseRegCallsAtCycle): a turn may last as long as the program, and
// coffeescript run 70 times in one turn kept 675 MB of earlier runs'
// graphs through these entries. What the closure captured is then
// collected at the next cycle, before the turn ends.
func TestRegCallCachesReleasedAtCollection(t *testing.T) {
	// Serial: runs the collector (collect).
	r := newTestRuntime(t, Config{})
	defer r.Close()
	callReleaseHooks(r)
	v, err := r.Run(compileForTest(t, callReleaseScript))
	if err != nil {
		t.Fatal(err)
	}
	if !v.IsBool() || v.BoolValue() {
		t.Errorf("alive() = %v: the object only a call site's cache held survived two collections and a back-edge check in its turn", v)
	}
}

// TestRegCallsRestoredAsTheSiteFillsThem: an entry made again from what a
// release kept (regCallsRestored) is the one the site's own code makes
// (regCallSlow): of typed code's site calling typed code, its callee's
// closure, code and kind, crossing marks included. Made as no code's, it
// had been an ordinary call's entry at the typed site, whose next call ran
// the callee's code in the typed table and stopped at its first ordinary
// instruction; releases at the collector's cycles, mid-turn, had the JIT's
// reading make it while typed code ran.
func TestRegCallsRestoredAsTheSiteFillsThem(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	var cl *closure
	var filled []regCallCache
	r.global.setOwnRaw(r.atoms.intern("snap"), Obj(r.newNativeFunc("snap", 1, func(_ *Runtime, _ Value, args []Value) (Value, error) {
		cl = args[0].Object().fn().closure
		filled = append([]regCallCache(nil), cl.regCalls...)
		return Undefined, nil
	})), propDefault)
	if _, err := r.Run(compileForTest(t, `
		function M(stdlib, foreign, heap) {
			"use asm";
			function f(a) { a = a | 0; return (a + 1) | 0; }
			function g(a) { a = a | 0; return f(a) | 0; }
			return { g: g };
		}
		var m = M(globalThis, {}, new ArrayBuffer(65536));
		for (var i = 0; i < 10; i++) m.g(i);
		snap(m.g);`)); err != nil {
		t.Fatal(err)
	}
	if cl == nil || cl.regTyped == nil && (cl.reg == nil || !cl.reg.typed) {
		t.Fatal("g has no typed code")
	}
	site := -1
	for i, e := range filled {
		if e.callee != nil {
			site = i
		}
	}
	if site < 0 {
		t.Fatal("g's call site was never filled")
	}
	want := filled[site]
	got := r.regCallsRestored(cl, site)[site]
	if got.callee != want.callee || got.cl != want.cl || got.rc != want.rc || got.kind != want.kind {
		t.Errorf("g's site restored as callee %p closure %p code %p kind %#x; filled as %p %p %p %#x",
			got.callee, got.cl, got.rc, got.kind, want.callee, want.cl, want.rc, want.kind)
	}
}

// TestRegCallsRestoredByEachCodesSites: the call caches of a function with
// typed code are both its codes', the ordinary code's sites first
// (TypedTwin): each site's entry made again from what a release kept is
// what the site's own code made, asked by the closure or by its typed
// code's (asmTwin). Made as the typed code's all of them, an ordinary site
// had held typed code with no mark of its crossing, and its next call ran
// typed instructions by the ordinary handlers.
func TestRegCallsRestoredByEachCodesSites(t *testing.T) {
	// Serial: holds the collector, at whose cycles a turn lets the caches
	// go (releaseRegCallsAtCycle), so that they are read as filled.
	holdCollector(t)
	nativeSettled()
	for _, jit := range []bool{false, true} {
		for _, twin := range []bool{false, true} {
			t.Run(fmt.Sprintf("jit=%v/twin=%v", jit, twin), func(t *testing.T) {
				// Serial: runs with the collector held.
				r := newTestRuntime(t, Config{JIT: jit})
				defer r.Close()
				var cl *closure
				var filled []regCallCache
				r.global.setOwnRaw(r.atoms.intern("snap"), Obj(r.newNativeFunc("snap", 1, func(_ *Runtime, _ Value, args []Value) (Value, error) {
					cl = args[0].Object().fn().closure
					filled = append([]regCallCache(nil), cl.regCalls...)
					return Undefined, nil
				})), propDefault)
				if _, err := r.Run(compileForTest(t, asmBothWays+`
					for (var i = 0; i < 4; i++) { m.f(5); [5].map(m.f); m.g(5); [5].map(m.g) }
					snap(m.f);`)); err != nil {
					t.Fatal(err)
				}
				if cl == nil || cl.regTyped == nil || cl.reg == nil || cl.reg.typed {
					t.Fatal("f has not both codes")
				}
				ask, other := cl, cl.regTyped.typedExt().twin
				if twin {
					if other == nil {
						t.Skip("no closure of the typed code's own without the JIT")
					}
					ask, other = other, ask
				}
				// The caches are both closures', and what the turn's end
				// kept of them is on the one it came to first: the one
				// asked has it here.
				if ask.regSeen == nil && other != nil {
					ask.regSeen, other.regSeen = other.regSeen, nil
				}
				own, ordinary, typed := cl.reg.rc.CallSites, 0, 0
				got := r.regCallsRestored(ask, -1)
				for i, want := range filled {
					if want.callee == nil {
						continue
					}
					if i < own {
						ordinary++
					} else {
						typed++
					}
					g := got[i]
					if g.callee != want.callee || g.cl != want.cl || g.rc != want.rc || g.kind != want.kind {
						t.Errorf("site %d of %d, %d the ordinary code's, restored as callee %p closure %p code %p kind %#x; filled as %p %p %p %#x",
							i, len(filled), own, g.callee, g.cl, g.rc, g.kind, want.callee, want.cl, want.rc, want.kind)
					}
				}
				if ordinary != 2 || !jit && typed != 2 {
					t.Errorf("%d ordinary sites and %d typed ones filled, want 2 and 2", ordinary, typed)
				}
			})
		}
	}
}

// asmBothWays is an asm.js module whose functions a call from JavaScript
// runs as typed code and a built-in's callback as ordinary code.
const asmBothWays = `
	function M(stdlib, foreign, heap) {
		"use asm";
		function f(n) {
			n = n | 0;
			if ((n | 0) < 2) { return n | 0 }
			return ((f((n - 1) | 0) | 0) + (f((n - 2) | 0) | 0)) | 0;
		}
		function g(n) { n = n | 0; return f(n | 0) | 0; }
		return { f: f, g: g };
	}
	var m = M(globalThis, {}, new ArrayBuffer(65536));`

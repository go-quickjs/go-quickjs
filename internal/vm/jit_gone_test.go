//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"
)

// TestJITGoneFunctionsCodeLetGoAtACycle: the code of a function the
// collector has collected is let go of at the first return to the host
// after the cycle (flush's regDropGone), not at the cache's next look
// (age), which only a compile wanting room makes: what the code kept --
// the prototype its guard compares receivers' with -- is collected at the
// next cycle. Code a compile replacing it holds (busy) stays until the
// next cycle after the compile lets go of it. Both with native code seeing
// the collector idle and marking.
func TestJITGoneFunctionsCodeLetGoAtACycle(t *testing.T) {
	// Serial: forces collections (collect).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		for _, busy := range []bool{false, true} {
			if marking {
				jitMarkingForTest(t)
			}
			goneCodeLetGo(t, marking, busy)
		}
	}
}

func goneCodeLetGo(t *testing.T, marking, busy bool) {
	t.Helper()
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress = jitStressConfig{threshold: true}
	jitGoneClocks(r)
	callReleaseHooks(r)
	// f, made by a script of its own, which the test does not keep, is
	// collected once the program lets go of it: no other function holds
	// its bytecode.
	if _, err := r.Run(compileForTest(t, `
		var P = { k: 1 }; track(P);
		var o = Object.create(P)`)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(compileForTest(t, `var f = function f(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.k; return s }`)); err != nil {
		t.Fatal(err)
	}
	fv, err := r.GetProp(Obj(r.Global()), r.Intern("f"))
	if err != nil {
		t.Fatal(err)
	}
	ov, err := r.GetProp(Obj(r.Global()), r.Intern("o"))
	if err != nil {
		t.Fatal(err)
	}
	pv, err := r.GetProp(Obj(r.Global()), r.Intern("P"))
	if err != nil {
		t.Fatal(err)
	}
	for range 40 {
		if res := r.RegNativeCall(fv, []Value{ov, Float(100)}, false); res.Err != nil {
			t.Fatal(res.Err)
		}
	}
	key := r.jitRegKeyOf(r.objFn(fv.Object()).closure)
	e := r.jit.regCache[key]
	if e == nil || e.code == nil || e.keep == nil {
		t.Fatalf("marking %v: f has no code", marking)
	}
	held := false
	for _, h := range e.keep.holders {
		held = held || h == pv.Object()
	}
	if !held {
		t.Fatalf("marking %v: f's code holds no P among its holders", marking)
	}
	if busy {
		e.busy++
	}
	fv, ov, pv = Undefined, Undefined, Undefined
	if _, err := r.Run(compileForTest(t, `f = undefined; o = undefined; P = undefined`)); err != nil {
		t.Fatal(err)
	}
	// The cycles that collect f, and the return after them.
	if _, err := r.Run(compileForTest(t, `collect()`)); err != nil {
		t.Fatal(err)
	}
	if !key.gone() {
		t.Fatalf("marking %v: f's function survived two collections", marking)
	}
	if busy {
		if r.jit.regCache[key] != e {
			t.Fatalf("marking %v: code a compile replacing it holds was let go of", marking)
		}
		e.busy--
		if _, err := r.Run(compileForTest(t, `collect()`)); err != nil {
			t.Fatal(err)
		}
	}
	if r.jit.regCache[key] != nil {
		t.Errorf("marking %v, busy %v: f's code stayed cached after the return that followed f's collection", marking, busy)
	}
	e = nil
	v, err := r.Run(compileForTest(t, `collect(); alive()`))
	if err != nil {
		t.Fatal(err)
	}
	if v.BoolValue() {
		t.Errorf("marking %v, busy %v: P survived: the code of collected f kept it", marking, busy)
	}
}

// TestJITGoneFunctionsCodeLetGoAtABackEdge: the code of a function
// collected while another function's loop runs is let go of at the loop's
// next back-edge check (backEdgeBudget's flush), within the turn, and the
// running loop's code -- native, its callee inlined or called -- goes on
// with the same answers. A gone function's code is on no frame: a frame or
// a native level running it holds its function object (register 0 of its
// window), and code that inlined it holds its closure in its keep. Both
// with native code seeing the collector idle and marking.
func TestJITGoneFunctionsCodeLetGoAtABackEdge(t *testing.T) {
	// Serial: forces collections (collect).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		if marking {
			jitMarkingForTest(t)
		}
		goneCodeLetGoAtABackEdge(t, marking)
	}
}

func goneCodeLetGoAtABackEdge(t *testing.T, marking bool) {
	t.Helper()
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress = jitStressConfig{threshold: true}
	jitGoneClocks(r)
	callReleaseHooks(r)
	if _, err := r.Run(compileForTest(t, `
		var P = { k: 1 }; track(P);
		var o = Object.create(P);
		function h(x, i) { return x.v * 2 + (i & 3) }
		function spin(n, q) {
			var s = 0;
			for (var i = 0; i < n; i++) {
				s = (s + h(q, i)) | 0;
				if (i === 100) { g = undefined; o = undefined; P = undefined; collect(); goneAt = gone() }
			}
			cachedAt = cached();
			return s;
		}
		var goneAt, cachedAt`)); err != nil {
		t.Fatal(err)
	}
	// g, made by a script the test does not keep, and compiled.
	if _, err := r.Run(compileForTest(t, `var g = function g(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.k; return s }`)); err != nil {
		t.Fatal(err)
	}
	gv, err := r.GetProp(Obj(r.Global()), r.Intern("g"))
	if err != nil {
		t.Fatal(err)
	}
	ov, err := r.GetProp(Obj(r.Global()), r.Intern("o"))
	if err != nil {
		t.Fatal(err)
	}
	for range 40 {
		if res := r.RegNativeCall(gv, []Value{ov, Float(100)}, false); res.Err != nil {
			t.Fatal(res.Err)
		}
	}
	key := r.jitRegKeyOf(r.objFn(gv.Object()).closure)
	if e := r.jit.regCache[key]; e == nil || e.code == nil {
		t.Fatalf("marking %v: g has no code", marking)
	}
	gv, ov = Undefined, Undefined
	set := func(name string, fn func(rt *Runtime, this Value, args []Value) (Value, error)) {
		r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 0, fn)), propDefault)
	}
	set("gone", func(*Runtime, Value, []Value) (Value, error) { return Bool(key.gone()), nil })
	set("cached", func(*Runtime, Value, []Value) (Value, error) { return Bool(r.jit.regCache[key] != nil), nil })
	// spin warmed up and compiled on a run that lets go of nothing.
	if _, err := r.Run(compileForTest(t, `var q = { v: 3 }; spin(50, q)`)); err != nil {
		t.Fatal(err)
	}
	const n = 5000
	v, err := r.Run(compileForTest(t, `spin(5000, q)`))
	if err != nil {
		t.Fatal(err)
	}
	want := 0
	for i := range n {
		want = int(int32(want + 3*2 + i&3))
	}
	if !v.IsNumber() || int(v.Number()) != want {
		t.Errorf("marking %v: spin(%d) = %v, want %d", marking, n, v, want)
	}
	gone, err := r.Run(compileForTest(t, `goneAt`))
	if err != nil || !gone.BoolValue() {
		t.Fatalf("marking %v: g's function was not collected in the loop (%v, %v)", marking, gone, err)
	}
	cached, err := r.Run(compileForTest(t, `cachedAt`))
	if err != nil {
		t.Fatal(err)
	}
	if cached.BoolValue() {
		t.Errorf("marking %v: g's code stayed cached through the loop's back-edge checks after its collection", marking)
	}
	if e := r.jit.regCache[r.jitRegKeyOf(spinClosure(t, r))]; e == nil || e.code == nil {
		t.Errorf("marking %v: spin has no code: the loop did not run natively", marking)
	}
}

// spinClosure is the closure of the global spin.
func spinClosure(t *testing.T, r *Runtime) *closure {
	t.Helper()
	v, err := r.GetProp(Obj(r.Global()), r.Intern("spin"))
	if err != nil || !v.IsObject() {
		t.Fatalf("spin: %v, %v", v, err)
	}
	return r.objFn(v.Object()).closure
}

// jitGoneClocks sets r's JIT's clocks, for a test of what the cache does at
// the collector's cycles: stopped at 0, so that no code ages or is
// flushed, but set, not held, so that the cache sees the cycles
// (seesCollections), as a program's does.
func jitGoneClocks(r *Runtime) {
	r.jitTest.epochNow = func() uint64 { return 0 }
	r.jitTest.flushNow = func() uint64 { return 0 }
}

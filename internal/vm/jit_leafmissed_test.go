//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// jitLeafMissedScript is TestJITLeafMissedGoesToGo's: the methods of a
// collection made of one template, each calling the Map's method of its
// own name at one site, as core-js's collections do -- this._c[KEY](a, b)
// -- a call whose leaf, the built-in its site's cache held at the compile,
// is the right one for one closure alone.
const jitLeafMissedScript = `
	function C() { this._c = new Map(); }
	['get', 'has', 'set', 'delete'].forEach(function (KEY) {
		var IS_ADDER = KEY == 'set';
		C.prototype[KEY] = function (a, b) {
			var result = this._c[KEY](a === 0 ? 0 : a, b);
			return IS_ADDER ? this : result;
		};
	});
	function drive(n) {
		var m = new C(), s = 0;
		for (var i = 0; i < n; i++) {
			m.set(i & 63, i);
			if (m.has(i & 31)) s += m.get(i & 31);
			if ((i & 7) == 0) m.delete(i & 63);
		}
		return s;
	}`

// TestJITLeafMissedGoesToGo checks that a call compiled as the call of a
// leaf that meets another built-in is Go's from native code once compiled
// again (jitRegLeafMissed), with the interpreter's answers, not an exit at
// every such call: core-js's collections' methods had left native code at
// nearly every call, Web Tooling's prepack 25,000 times a run, until their
// function was judged slow and run by the interpreter.
func TestJITLeafMissedGoesToGo(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTest(t, jitLeafMissedScript, "drive(2000)", "drive(2000)", "drive(2000)", "drive(2000)")
	r.SetJITReport(true)
	want, err := r.Run(compileForTest(t, "drive(5000)"))
	if err != nil {
		t.Fatal(err)
	}
	before := r.RegNativeStats().HostOps["call_method_w"]
	const calls = 4 * 5000 * 25 / 8
	for range 4 {
		v, err := r.Run(compileForTest(t, "drive(5000)"))
		if err != nil {
			t.Fatal(err)
		}
		if v.Number() != want.Number() {
			t.Fatalf("drive(5000) = %v, before %v", v.Number(), want.Number())
		}
	}
	st := r.RegNativeStats()
	d := st.HostOps["call_method_w"] - before
	t.Logf("call_method_w: %d host exits over some %d calls; calls of Go %v", d, calls, st.GoCallOps)
	if d > 20 {
		t.Errorf("call_method_w: %d host exits over some %d calls at a leaf's site that met four built-ins, want few", d, calls)
	}
}

// TestJITMeteredLeafGoesToGo checks that a call compiled as the call of a
// leaf whose built-in a memory meter has it refuse at every call -- the
// native leaves past elemNativeFirst, toUpperCase here (jitLeafOf) -- is
// learned as missed (jitRegLeafMissed) and Go's from native code once
// compiled again, with the interpreter's answers. The refusal is the
// runtime's, at every call, and the leaf's own built-in had been taken for
// a refusal of that call alone, which teaches nothing: the code left at
// each call, 64 times, until its loop was judged slow and the interpreter
// ran it. The loop's turns do work enough to pay for a call of Go.
func TestJITMeteredLeafGoesToGo(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `function f(x,n){let s=0;for(let i=0;i<n;i++){s=(s+i*3)|0;s^=s>>>5;s=(s*7+1)|0;s^=s<<3;s=(s+i)|0;s^=s>>>7;s=(s*5+3)|0;s^=s>>>11;s=(s+(i^s))|0;s^=s<<2;s=(s+1)|0;s=(s+x.toUpperCase().length)|0}return s}`
	const n = 5000
	want := newTestRuntime(t, Config{})
	r := jitRuntimeForTest(t, Config{JIT: true, MemoryLimit: 256 << 20})
	if r.meter == nil {
		t.Fatal("no memory meter")
	}
	r.SetJITReport(true)
	for _, rt := range []*Runtime{want, r} {
		if _, err := rt.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
	}
	wv, err := want.Run(compileForTest(t, "f('ab', 5000)"))
	if err != nil {
		t.Fatal(err)
	}
	var hosts, goCalls uint64
	for round := range 4 {
		st0 := r.RegNativeStats()
		v, err := r.Run(compileForTest(t, "f('ab', 5000)"))
		if err != nil {
			t.Fatal(err)
		}
		if v.Number() != wv.Number() {
			t.Fatalf("round %d: f('ab', %d) = %v, interpreter's %v", round, n, v.Number(), wv.Number())
		}
		st := r.RegNativeStats()
		hosts += st.HostOps["call_method_w"] - st0.HostOps["call_method_w"]
		goCalls += st.GoCallOps["call_method_w->toUpperCase"] - st0.GoCallOps["call_method_w->toUpperCase"]
	}
	t.Logf("call_method_w: %d host exits, %d calls of Go of %d calls; ended %v", hosts, goCalls, 4*n, r.RegNativeStats().Ended)
	if hosts > 2 || goCalls < 3*n {
		t.Errorf("call_method_w: %d host exits, %d calls of Go of %d calls of a leaf a meter refuses, want few exits, the calls Go's", hosts, goCalls, 4*n)
	}
}

// A leaf's call from native code lets go of what the built-in held as it
// returns, as any other call of one does: concat holds the string it makes
// of a number, and a loop's calls held one a turn, read at every collection.
func TestJITLeafLetsGoOfWhatItHeld(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	held := r.NewFunction("held", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		n, _ := rt.heap.HandleMarks()
		return Int(n), nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("held"), held); err != nil {
		t.Fatal(err)
	}
	got := stressRun(t, r, `
		function f(n) { for (var i = 0, s = 0; i < n; i++) s += "a".concat(i, "b").length; return held() }
		for (var k = 0; k < 20; k++) f(200);
		f(5) === f(5000)`+" ? 'same' : f(5) + ' and ' + f(5000)")
	if got != "same" {
		t.Errorf("handles held after 5 calls and after 5,000: %s", got)
	}
	if r.jit.leafFast < 5000 {
		countErrorf(t, "native code made %d of the calls, want 5,000 at least", r.jit.leafFast)
	}
}

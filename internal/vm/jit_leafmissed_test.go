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

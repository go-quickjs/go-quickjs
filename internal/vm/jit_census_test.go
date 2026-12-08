//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITGoEntriesCensus has the interpreter's handlers construct a
// compiled function, call one through Function.prototype.call and call one
// that keeps its arguments, and the host call that one, and checks that
// the census of Go's entries of optimized code (JITGoEntries) names each
// where it came from, that its kinds sum to what Go entered, and that a
// level the bridge entered whose call of Go Go took over is counted by
// the census and by its function (JITBridgeTakes, JITFunction's Takes).
func TestJITGoEntriesCensus(t *testing.T) {
	t.Parallel()
	const setup = `
	function P(x) { var t = 0; for (var k = 0; k < 2; k++) t += x; this.v = t }
	function add(a, b) { var t = a; for (var k = 0; k < 2; k++) t += b; return t - b }
	function kept(a) { var t = 0; for (var k = 0; k < arguments.length; k++) t += arguments[k]; return t }
	function host(x) { var t = 0; for (var k = 0; k < 40; k++) t += k; return t + String(x).length }
	function caller(n) {
		var s = 0;
		for (var i = 0; i < n; i++) s += new P(i).v + add.call(null, i, 1) + kept(i, 2, 3) + host(i);
		return s;
	}`
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	v, err := r.Run(compileForTest(t, "caller(400)"))
	if err != nil {
		t.Fatal(err)
	}
	if !v.IsNumber() || v.num != 634690 {
		t.Fatalf("caller(400) = %v, want 634690", v)
	}
	// A host's call of a compiled function, Go's call path's: the
	// handlers' calls of kept are the bridge's from its first, its link
	// given with its code.
	kv, _ := r.GetProp(Obj(r.Global()), r.Intern("kept"))
	if v, err := r.Call(kv, Undefined, []Value{Float(1), Float(2)}); err != nil || !v.IsNumber() || v.num != 3 {
		t.Fatalf("kept(1, 2) = %v, %v; want 3", v, err)
	}
	m := r.JITGoEntries()
	for _, k := range []string{"a construction", "a call through call", "Go's call path"} {
		if m[k] == 0 {
			t.Errorf("no entry counted as %q: %v", k, m)
		}
	}
	var sum uint64
	for _, n := range r.jit.goEntries {
		sum += n
	}
	if sum == 0 || sum > r.jit.entries {
		t.Errorf("the census's entries %d, Go's stretches %d", sum, r.jit.entries)
	}
	atCall, _ := r.JITBridgeTakes()
	if r.jit.bridgeIns == 0 || atCall == 0 {
		t.Fatalf("bridge entries %d, levels taken over at a call of Go %d: host's call of String is no longer Go's", r.jit.bridgeIns, atCall)
	}
	var takes uint64
	for _, f := range r.JITReport() {
		takes += f.Takes
	}
	if takes != atCall+r.jit.bridgeTakes[1] {
		t.Errorf("functions' takes %d, the census's %d", takes, atCall+r.jit.bridgeTakes[1])
	}
}

// TestJITCensusOnlyAtEntries calls code judged slow, which Go declines at
// jitRegEnter, from Go many times, and checks that the census is asked
// only where Go enters code: its counts and the origin a caller named are
// as they were, a declined call paying nothing of the census.
func TestJITCensusOnlyAtEntries(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.SetJITWarmUp(1, 1)
	r.jitStress = jitStressConfig{}
	const setup = `
	function slow(x) { var t = 0; for (var k = 0; k < 3; k++) t += x; return t }
	function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += slow(i); return s }
	caller(200)`
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	cl := jitClosureOfForTest(t, r, "slow")
	e := cl.closureCode.jitReg
	if e == nil || e.code == nil {
		t.Skip("slow was not compiled")
	}
	e.life.entrySlow, e.life.loopSlow = true, true
	r.jitBridgeWordsForTest()
	e.life.slowSince, e.life.slowBackoff = e.life.slowCalls, jitNativeBackoffs
	before := r.jit.goEntries
	s := r.jit
	s.entryFrom, s.entryFromCl = jitFromCall, cl
	fn, err := r.Run(compileForTest(t, "slow"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		if _, err := r.Call(fn, Undefined, []Value{Int(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if !e.life.entrySlow {
		t.Skip("retried meanwhile")
	}
	if r.jit.goEntries != before {
		t.Errorf("declined calls counted: %v, before %v", r.jit.goEntries, before)
	}
	if s.entryFromCl != cl || s.entryFrom != jitFromCall {
		t.Errorf("a declined call took the origin a caller named")
	}
}

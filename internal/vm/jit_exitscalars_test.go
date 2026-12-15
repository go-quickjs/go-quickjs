//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// exitScalarsSrc yields from a generator a loop's step resumes natively,
// at each yield its slots' values primitives -- numbers, booleans -- some
// in slots that held an object, a string or a closure before, and a
// catch continuation whose slots are the same; each loop sums what it
// was given.
const exitScalarsSrc = `
function* gen(n) {
	var a = { v: 1 }, b = "s" + n, c = function () { return 2 }, k = 0;
	for (var i = 0; i < n; i++) {
		var x = a.v + b.length + c();
		a = i; b = i * 2 + 0.5; c = i & 1 ? true : false;
		k += x;
		yield a + b + (c ? 1 : 0) + k;
		a = { v: i }; b = "t" + i; c = function () { return 3 };
	}
}
function caught(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var o = { v: i }, t = "u" + i, p = i;
		try { if (i % 3 == 0) throw i; o = i + 1; t = i * 0.5; } catch (e) { o = e; t = true; p = e * 2; }
		s += (typeof o == "number" ? o : o.v) + (t === true ? 1 : t) + p;
	}
	return s;
}
function run(k) {
	var s = 0;
	for (var j = 0; j < k; j++) { for (var v of gen(20)) s += v; s += caught(20); }
	return s;
}`

// TestJITExitScalars runs exits that go on natively -- a generator's yield
// a loop resumes natively, a catch continuation -- whose slots get
// primitives once the exit's records are applied (mir's exitScalars),
// some over slots that held references, whose pointer words are cleared,
// through the barrier while the collector marks: the results the
// interpreter's, idle and marking, plain and under the stress line.
func TestJITExitScalars(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	run := func(t *testing.T, cfg Config, c jitStressConfig) string {
		r := newTestRuntime(t, cfg)
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			r.jitStress = c
		}
		if _, err := r.Run(compileForTest(t, exitScalarsSrc)); err != nil {
			t.Fatal(err)
		}
		v, err := r.Run(compileForTest(t, "run(300)"))
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(v.Number())
	}
	want := run(t, Config{}, jitStressConfig{})
	for i, c := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
		t.Run(fmt.Sprintf("stress%d", i), func(t *testing.T) {
			t.Parallel()
			regBothMarking(t, func(t *testing.T) {
				if got := run(t, Config{JIT: true}.withNative(true), c); got != want {
					t.Errorf("run(300) = %s, want the interpreter's %s", got, want)
				}
			})
		})
	}
}

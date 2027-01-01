//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITKnownReadOfNoShape: a read the compiler answers from what its
// captured binding holds now, where that has no layout -- an empty object of
// no prototype -- finds nothing. Its probe's cache was the zero one, whose
// layout is as the object's, none, and read a property the object has not.
func TestJITKnownReadOfNoShape(t *testing.T) {
	t.Parallel()
	src := `
		(function () {
		const bare = Object.create(null);
		function f(n, read) {
			let s = 0;
			for (let i = 0; i < n; i++) {
				if (read) s += bare.x === undefined ? 1 : 100;
				s++;
			}
			return s;
		}
		const out = [f(20000, false), f(20000, false), f(3, true)];
		bare.x = 5;
		out.push(f(3, true), f(20000, true));
		return out.join();
		})()`
	want := "20000,20000,6,303,2020000"
	for _, cfg := range []Config{{}, {JIT: true}, {JIT: true, JITNoBaseline: true}} {
		r := newTestRuntime(t, cfg)
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != want {
			t.Errorf("JIT %v, baseline %v: %s, want %s", cfg.JIT, !cfg.JITNoBaseline, got, want)
		}
		if cfg.JIT && jitSSABackend && r.JITStats().SSAEntries == 0 {
			t.Error("nothing ran natively")
		}
	}
}

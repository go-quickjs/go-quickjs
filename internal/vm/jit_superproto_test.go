//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"maps"
	"slices"
	"testing"
)

// TestSuperPrototypeOrder's under the JIT: compiled at the first call, and
// so with every budget small, native and on the Go table, the collector
// idle and marking.
func TestJITSuperPrototypeOrder(t *testing.T) {
	t.Parallel()
	for name, stress := range map[string]jitStressConfig{
		"plain":     {},
		"threshold": {threshold: true},
		"budget":    {threshold: true, budget: 3, deopt: 7},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			osrOwnModes(t, func(t *testing.T, native bool) {
				r := newTestRuntime(t, Config{JIT: true}.withNative(native))
				defer func() { r.Close(); r.ReleaseClosed() }()
				if r.jitStress = stress; stress.threshold {
					r.jitCallThreshold, r.jitICThreshold = 1, 1
				}
				if _, err := r.Run(compileForTest(t, superProtoSetup)); err != nil {
					t.Fatal(err)
				}
				for range 3 {
					superProtoCheck(t, r)
					superAgainCheck(t, r)
				}
			})
		})
	}
}

// A derived constructor's frame with no object yet, its loop before its
// super() hot, goes on in native code there, as one with an object does and
// as either does after super(): the super() the loop's code comes to, of a
// base parent, whose receiver there is none for, is Go's, which makes it.
func TestJITSuperPrototypeLoop(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, target, loops, want string
	}{
		{"before, unmade", "function () {}", "50000, 0", "1249975000,1249975000,true"},
		{"before, made", "class {}", "50000, 0", "1249975000,1249975000,true"},
		{"after, unmade", "function () {}", "0, 50000", "0,1249975000,true"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r, run := osrOwnRuntime(t, true, `
				class B { constructor(x) { this.x = x; } }
				class D extends B { constructor(n, m) {
					let s = 0;
					for (let i = 0; i < n; i++) s += i;
					super(s);
					for (let i = 0; i < m; i++) s += i;
					this.s = s;
				} }
				var T = `+c.target+`;
				function make(n, m) {
					const o = Reflect.construct(D, [n, m], T);
					return [o.x, o.s, Object.getPrototypeOf(o) === T.prototype].join();
				}`)
			for range 4 {
				if got := r.strGo(run("make(" + c.loops + ")").String()); got != c.want {
					t.Errorf("make(%s) = %s, want %s", c.loops, got, c.want)
				}
			}
			if r.jit.osrs == 0 {
				t.Error("no loop entered by on-stack replacement")
			}
		})
	}
}

// TestSuperRetry's under the JIT: a constructor that may call super() after
// one threw has Go make them (jitRegSuperIsGo), its construction a native
// call all the same.
func TestJITSuperRetry(t *testing.T) {
	t.Parallel()
	for name, stress := range map[string]jitStressConfig{
		"plain":     {},
		"threshold": {threshold: true},
		"budget":    {threshold: true, budget: 3, deopt: 7},
	} {
		if name == "threshold" && builtWithCheckptr() {
			continue // As underCheckptr says.
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			osrOwnModes(t, func(t *testing.T, native bool) {
				superRetryRun(t, func() *Runtime {
					r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
					r.jitStress = stress
					return r
				}, 60, func(t *testing.T, r *Runtime, form string) {
					native := 0
					for k, x := range r.jit.regLearned {
						if fn := k.Value(); fn != nil && fn.Name == "D" && jitDerivedCalls(x) != 0 {
							native++
						}
					}
					if name == "plain" && native != len(superRetryParents) {
						t.Errorf("%s: a native construction of %d parents' classes, want %d", form, native, len(superRetryParents))
					}
					// Each run let go of its code where it left it, a super()
					// that threw included: code held by a run that is over is
					// never closed.
					for _, e := range slices.Concat(slices.Collect(maps.Values(r.jit.regCache)), r.jit.regRetired) {
						if e.runs != 0 {
							t.Errorf("%s: code held by %d runs that are over", form, e.runs)
						}
					}
				})
			})
		})
	}
}

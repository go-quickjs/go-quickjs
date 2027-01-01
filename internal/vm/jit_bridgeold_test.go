//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"
)

// A level the bridge entered that cannot give its frame up -- of code that
// keeps its arguments, or a construction's -- waits for a callee the
// handlers run while its function's code, compiled again in the
// background, is installed: the level runs the code it was entered in,
// kept until it ends (regRetired), and the function has other code now. The
// stack is walked then, and Go takes the level at the call of a host
// function it goes on to, the bridge stack checked (jitBridgeStackCheck), which asks that the
// entry's code be the level's function's, not its newest. The answers are
// the interpreter's.
func TestBridgeLevelOfOldCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name, f, call string
		ctor          bool
	}{
		{"arguments kept", `function f(x, z) { "use strict"; var t = 0; for (var j = 0; j < arguments.length; j++) t += arguments[j] | 0; return w(x + t, z) + host(t) }`, "f(i, z)", false},
		{"a construction", `function f(x, z) { var t = 0; for (var j = 0; j < 5; j++) t += j; this.v = w(x + t, z) + host(t) }`, "new f(i, z).v", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			src := `
				function walks() { return new Error("e").stack.split("\n").length }
				function w(x, z) { var env = { x: x }; with (env) { if (z) again(); return x + (z ? walks() : 1) } }
				` + c.f + `
				function down(n, d, z) { if (d > 0) return 1 + down(n, d - 1, z); var s = 0; for (var i = 0; i < n; i++) s += ` + c.call + `; return s }`
			run := func(jit bool) string {
				r := newTestRuntime(t, Config{JIT: jit}.withNative(true))
				defer r.Close()
				old := 0
				r.objSetOwnRaw(r.global, r.atoms.intern("again"), Obj(r.newNativeFunc("again", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
					s := r.jit
					if s == nil || old != 0 || len(s.bridges) == 0 {
						return Undefined, nil
					}
					b := &s.bridges[len(s.bridges)-1]
					cl := jitClosureOfForTest(t, r, "f")
					e := cl.closureCode.jitReg
					if e == nil || (*jitRegEntry)(nativePtr(&b.e)) != e || (b.ctor != 0) != c.ctor || (b.kept != 0) == c.ctor {
						return Undefined, nil
					}
					jobs := len(s.regJobs)
					r.jitRegReoptimize(cl, cl.reg, e, -1)
					if len(s.regJobs) != jobs+1 {
						countErrorf(t, "no compile in the background asked for")
						return Undefined, nil
					}
					<-s.regJobs[jobs].done
					r.jitDrain()
					if ne := cl.closureCode.jitReg; ne == nil || ne == e || e.code == nil {
						t.Error("the level's code is not beside its function's newer code")
					}
					old++
					return Undefined, nil
				})), propDefault)
				r.objSetOwnRaw(r.global, r.atoms.intern("host"), Obj(r.newNativeFunc("host", 1, func(_ *Runtime, _ Value, args []Value) (Value, error) {
					return args[0], nil
				})), propDefault)
				if jit {
					r.jitStress = jitStressConfig{}
					r.SetJITWarmUp(1, 1)
					r.SetJITBackground(true)
				}
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
				if jit {
					for _, name := range []string{"down", "w"} {
						jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
					}
				}
				for range 5 {
					if _, err := r.Run(compileForTest(t, `down(200, 3, false)`)); err != nil {
						t.Fatal(err)
					}
					if jit {
						jitWaitDrainForTest(r)
					}
				}
				v, err := r.Run(compileForTest(t, `"" + down(200, 3, true) + ":" + down(200, 3, false)`))
				if err != nil {
					t.Fatal(err)
				}
				if jit && old == 0 {
					countErrorf(t, "no level the bridge entered waited while its function's code was replaced")
				}
				return r.strGo(v.String())
			}
			if got, want := run(true), run(false); got != want {
				t.Errorf("got %s, want %s", got, want)
			}
		})
	}
}

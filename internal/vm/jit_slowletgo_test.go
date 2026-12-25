//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"
)

// TestJITSlowLetGoCompiledAgain has the cache let go of the code of a
// function judged slow at its entries (entrySlow) while its template still
// names it, in the middle of a run that goes on calling it, or resuming it,
// a generator's, from frames Go runs: once Go has declined as many of its
// calls as a judgement waits (jitRegRetrySlow's jitNativeRetry), the
// judgement ends with the code, the template gives the entry up
// (jitRegLetGoOf), and the function warms up and is compiled again. Kept,
// the codeless entry had Go run every call in the interpreter for good,
// refused as slow and never retried, there being no code to retry: its
// native callers found no code through its link -- Babylon's finishNode's
// calls of finishNodeAt in tail position deep in the stack left native
// code some 60,000 times a run, in most processes that ran Babel first,
// the callee judged slow for Go's entries of it at those exits and its
// code let go of unused.
func TestJITSlowLetGoCompiledAgain(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, tc := range []struct {
		name, src string
		// want is drive(act, k)'s answer.
		want func(k int) int
	}{
		{
			// A call in tail position, 40 frames deep, past tailCallDepth,
			// of fin's code: where at's link has no code it leaves, and Go
			// gives fin's frame to at in place and enters at's code from its
			// start (regRestartRun), asking no compile of at for its native
			// caller where at's template names an entry (jitRegTailAsks).
			name: "call",
			src: `"use strict"
				function at(node, type, end) { node.end = end; node.type = type; return node }
				function fin(node, type, end) { return at(node, type, end) }
				function deep(n, k, act) {
					if (n > 0) return 1 + deep(n - 1, k, act)
					act()
					let s = 0
					for (let i = 0; i < k; i++) s += fin({ type: "", end: -1 }, "T", i).end
					return s
				}
				function drive(act, k) { return deep(40, k, act) }`,
			// Node: 40 + 0 + 1 + ... + (k - 1).
			want: func(k int) int { return 40 + k*(k-1)/2 },
		},
		{
			// A generator's steps, which Go resumes (jitRegEnter's
			// resumption): a guard, which passes without the mend too,
			// the template giving the entry up on the generator's path
			// before a resumption is refused.
			name: "resume",
			src: `"use strict"
				function* at() { yield 1; yield 2 }
				function drive(act, k) {
					let s = 0
					for (let i = 0; i < 20; i++) { const g = at(); s += g.next().value + g.next().value }
					act()
					for (let i = 0; i < k; i++) { const g = at(); s += g.next().value + g.next().value }
					return s
				}`,
			// Node: 20 + k runs of 1 + 2.
			want: func(k int) int { return 3 * (20 + k) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The Go table's interpreter, whose calls, calls in tail position
			// and resumptions Go makes (jitRegEnter).
			r := newTestRuntime(t, Config{JIT: true}.withNative(false))
			defer r.Close()
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(1, 1)
			if _, err := r.Run(compileForTest(t, tc.src)); err != nil {
				t.Fatal(err)
			}
			// Its callers the interpreter's, but fin, whose code Go enters
			// deep in the stack: its call of at in tail position leaves
			// native code where at's link has no code.
			for _, name := range []string{"drive", "deep"} {
				if v, _ := r.GetProp(Obj(r.Global()), r.Intern(name)); v.IsObject() {
					jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
				}
			}
			at := jitClosureOfForTest(t, r, "at")
			compiled := func() bool { e := at.closureCode.jitReg; return e != nil && e.code != nil }
			var e *jitRegEntry
			letGo := false
			act := r.NewFunction("act", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
				if !letGo || !compiled() {
					return Undefined, nil
				}
				// Judged slow at its entries, then let go of by the cache:
				// the template still names the entry, which has no code now.
				e = at.closureCode.jitReg
				e.life.entrySlow = true
				r.jit.regLetGo(r.jitRegKeyOf(at), e)
				letGo = false
				return Undefined, nil
			})
			drive := func(k int) {
				t.Helper()
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern("drive"))
				v, err := r.Call(fn, Undefined, []Value{act, Int(k)})
				if got, want := regNativeShow(r, v, err), itoaForTest(tc.want(k)); got != want {
					t.Fatalf("drive(act, %d) = %s, want %s", k, got, want)
				}
			}
			for n := 0; n < 10 && !compiled(); n++ {
				drive(100)
			}
			if !compiled() {
				t.Fatalf("at not compiled: %+v", at.closureCode.jitReg)
			}
			// Past the first wait of a judgement's retry (jitNativeRetry),
			// which Go's declined calls of the entry count down.
			letGo = true
			drive(2 * jitNativeRetry)
			if e == nil || e.code != nil {
				t.Fatalf("at's code not let go of: %+v", e)
			}
			if ne := at.closureCode.jitReg; ne == nil || ne == e || ne.code == nil {
				t.Fatalf("at not compiled again over the run after its code was let go of: its template names %p, the entry let go of %p", ne, e)
			}
		})
	}
}

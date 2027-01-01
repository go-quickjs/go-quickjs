//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// TestJITCallWindowRaisesHighWater pins that a call's window -- the
// function, the receiver and every argument, which the caller writes past
// the VM's stack's top -- lies below the stack's high water once the call
// is made, whatever the callee's frame takes: of forty arguments, to a
// callee that keeps its arguments (`arguments`) and holds no more than
// abi.MaxGoArgs of them in its frame, to one of two parameters, to one
// the JIT does not compile, which Go calls from the window, and from a
// caller of 200 locals the stress's deoptimizations send to the
// interpreter. Each callee cues a sweep every fiftieth call (sweepCue);
// a slot left past the high water is not cleared when the runtime gives
// its stack back (newTestRuntime's release check), nor when a turn ends,
// and keeps what it held alive. TestJITManySlots' 40-argument call had
// left six arguments so, on any architecture.
func TestJITCallWindowRaisesHighWater(t *testing.T) {
	t.Parallel()
	var args []string
	for k := range 40 {
		args = append(args, fmt.Sprintf("o%d", k%3))
	}
	list := strings.Join(args, ", ")
	// A caller of 200 locals, which the stress's deoptimizations send to
	// the interpreter, whose registers then end past its callee's frame.
	var b strings.Builder
	b.WriteString("function many(i) { const o0 = {k: 1}, o1 = {k: 2}, o2 = {k: 3};\n")
	for k := range 200 {
		fmt.Fprintf(&b, "let l%d = o%d;\n", k, k%3)
	}
	b.WriteString("return wide(")
	for k := range 40 {
		if k > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "l%d", k*5)
	}
	b.WriteString(") }")
	manyLocals := b.String()
	src := `
		let calls = 0;
		function wide() { if (++calls % 50 === 0) cue(); let t = 0; for (let k = 0; k < arguments.length; k++) t += arguments[k].k; return t }
		function interpreted() { with ({}) {} if (++calls % 50 === 0) cue(); let t = 0; for (let k = 0; k < arguments.length; k++) t += arguments[k].k; return t }
` + manyLocals + `
		function few(a, b) { if (++calls % 50 === 0) cue(); let t = 0; for (let k = 0; k < 2; k++) t += (k ? b : a).k; return t }
		function run(n, which) {
			const o0 = {k: 1}, o1 = {k: 2}, o2 = {k: 3};
			let s = 0;
			for (let i = 0; i < n; i++) {
				if (which === 3)
					s += many(i);
				else if (which === 2)
					s += interpreted(` + list + `);
				else
					s += which ? wide(` + list + `) : few(` + list + `);
			}
			return s;
		}`
	for _, c := range []struct {
		name  string
		which int
		want  int
	}{{"arguments", 1, 79}, {"params", 0, 3}, {"go", 2, 79}, {"locals", 3, 79}} {
		for _, stress := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
			t.Run(fmt.Sprintf("%s/stress=%v", c.name, stress != jitStressConfig{}), func(t *testing.T) {
				t.Parallel()
				r := jitRuntimeForTest(t, Config{JIT: true})
				r.jitStress = stress
				sweepCue(r)
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
				for range 3 {
					v, err := r.Run(compileForTest(t, fmt.Sprintf("''+run(200, %d)", c.which)))
					if err != nil {
						t.Fatal(err)
					}
					if got, want := r.strGo(v.String()), fmt.Sprint(200*c.want); got != want {
						t.Fatalf("run: got %s, want %s", got, want)
					}
				}
				if stress == (jitStressConfig{}) {
					jitNativeForTest(t, r, "run")
				}
			})
		}
	}
}

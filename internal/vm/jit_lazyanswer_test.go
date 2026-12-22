//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// A native call that returned to its lazy prefix, its code invalid since it
// was made, gives Go the callee's return, of which the code past the call
// would have made the call's answer: of a generator a loop's step resumes,
// the step's, not an iterator's result -- Go had thrown that it was no
// object; of one a call of next resumes, a result object; of a constructor
// that returns no object, the one it made.
func TestJITLazyAnswers(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const gen = `function* gen(x) { yield 1; brk(x); yield 2; return 3 } let s = 0; `
	for _, tt := range []struct {
		name, body string
		want       [3]string
	}{
		{"a loop's step", gen + `for (const v of gen(x)) { s += o.k; s += v } return s + o.k`, [3]string{"6", "204", "303"}},
		{"a loop's last step", `function* gen(x) { yield 1; brk(x) } let s = 0; for (const v of gen(x)) { s += o.k; s += v } return s + o.k`, [3]string{"3", "102", "201"}},
		{"a call of next", gen + `const g = gen(x); for (let i = 0; i < 4; i++) { s += o.k; const v = g.next(); s += v.done ? 10 : v.value } return s + o.k`, [3]string{"28", "325", "523"}},
		{"a construction that returns a number", `function K(x) { this.r = 3; brk(x); return 9 } let s = 0; for (let i = 0; i < 4; i++) { s += o.k; if (i == 1) s += new K(x).r } return s`, [3]string{"7", "205", "403"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, warm := range []int{1, 2, 4, 8, 16} {
				interpreted, compiled := chainBreakRun(t, tt.body, warm, nil)
				if interpreted != tt.want || compiled != tt.want {
					t.Errorf("warm-up %d: compiled %v, interpreted %v, want %v", warm, compiled, interpreted, tt.want)
				}
			}
		})
	}
}

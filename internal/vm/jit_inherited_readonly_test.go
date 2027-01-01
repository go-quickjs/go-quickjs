//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITInheritedReadOnly makes inheritedReadOnlySetup's writes with the
// JIT.
func TestJITInheritedReadOnly(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitScriptCases(t, inheritedReadOnlySetup, inheritedReadOnlyCases)
}

// jitScriptCases is scriptCases with the JIT, against the interpreter
// first, the functions named run natively.
func jitScriptCases(t *testing.T, setup string, cases []struct{ src, want string }, native ...string) {
	t.Helper()
	var rounds []string
	for range 4 {
		for _, c := range cases {
			rounds = append(rounds, c.src)
		}
	}
	r := jitAgreesForTest(t, setup, rounds...)
	for _, name := range native {
		jitNativeForTest(t, r, name)
	}
	for _, c := range cases {
		v, err := r.Run(compileForTest(t, "''+("+c.src+")"))
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if got := r.strGo(v.String()); got != c.want {
			t.Fatalf("%s:\n got %q\nwant %q", c.src, got, c.want)
		}
	}
}

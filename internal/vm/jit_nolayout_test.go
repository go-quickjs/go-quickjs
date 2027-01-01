//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
)

// TestJITNoLayoutAtAnEmptySite is TestNoLayoutAtAnEmptySite in baseline code
// and in the optimizing tier's.
func TestJITNoLayoutAtAnEmptySite(t *testing.T) {
	t.Parallel()
	src, want := noLayoutSrc()
	t.Run("optimized", func(t *testing.T) {
		t.Parallel()
		r := jitRuntimeForTest(t, Config{JIT: true})
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if bad := noLayoutDiff(r.strGo(v.String()), want); bad != nil {
			t.Error(strings.Join(bad, "\n"))
		}
		if jitSSABackend && r.JITStats().Compiled == 0 {
			countErrorf(t, "nothing was compiled")
		}
	})
	t.Run("baseline", func(t *testing.T) {
		t.Parallel()
		if !blArch() {
			t.Skip("no baseline code on this architecture")
		}
		baselineForTest(t, false)
		got, r := baselineRunSrc(t, src)
		defer r.Close()
		if bad := noLayoutDiff(got, want); bad != nil {
			t.Error(strings.Join(bad, "\n"))
		}
		if n, _, _, _, _ := r.jitBLStats(); n == 0 {
			t.Error("no baseline code made")
		}
	})
}

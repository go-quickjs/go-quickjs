//go:build !(quickjs_jit && !android && !ios && (((linux || windows) && amd64) || ((darwin || linux) && arm64)))

package regexp

import "testing"

func (r *nativeRun) bytes() int64 { return 0 }

// roomPattern is the pattern pat.
func roomPattern(t *testing.T, pat, _ string) *Regexp {
	t.Helper()
	re, err := Compile(pat, "")
	if err != nil {
		t.Fatal(err)
	}
	return re
}

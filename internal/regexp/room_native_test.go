//go:build quickjs_jit && !android && !ios && (((linux || windows) && amd64) || ((darwin || linux) && arm64))

package regexp

import (
	"strings"
	"testing"
)

func init() {
	for _, name := range []string{"bytes", "units"} {
		roomWays["native code over "+name] = roomWays[name]
	}
}

func (r *nativeRun) bytes() int64 {
	if r == nil {
		return 0
	}
	return 8 * int64(cap(r.stack))
}

// roomPattern is the pattern pat, with native code where name says so.
func roomPattern(t *testing.T, pat, name string) *Regexp {
	t.Helper()
	re, err := Compile(pat, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(name, "native") {
		re.UseNative(testHost())
	}
	return re
}

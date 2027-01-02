//go:build quickjs_jit && !android && !ios && (((linux || windows) && amd64) || ((darwin || linux) && arm64))

package regexp

import (
	"slices"
	"testing"
)

// TestNativeBackrefNeedsItsGroupInOrder is TestBackrefNeedsItsGroupInOrder of
// native code, in bytes and in code units.
func TestNativeBackrefNeedsItsGroupInOrder(t *testing.T) {
	t.Parallel()
	for _, src := range []string{`(ab)\1c`, `(?<n>ab)\k<n>c`} {
		for _, flags := range []string{"", "i", "u"} {
			plain, native, ok := compileBoth(t, src, flags)
			if !ok {
				t.Fatalf("/%s/%s does not compile", src, flags)
			}
			swapGroupOne(plain)
			swapGroupOne(native)
			sameOutcome(t, src, flags, "abc", 0, plain, native)
			want := []int{0, 3, 2, 0}
			if got := searchASCII(native, "abc", 0, nil); got.err != nil || !slices.Equal(got.caps, want) {
				t.Errorf("/%s/%s: %v, %v, want %v", src, flags, got.caps, got.err, want)
			}
			if !native.HasNative() {
				t.Errorf("/%s/%s ran without native code", src, flags)
			}
		}
	}
}

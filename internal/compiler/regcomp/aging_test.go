package regcomp

import (
	"math"
	"testing"
)

// TestASTsAgeTwoCycles pins the window the counts chose: a compile's
// functions not called keep their ASTs through the first of the
// collector's cycles after its compile and let go of them at the second,
// the cycle count wrapping as it may.
func TestASTsAgeTwoCycles(t *testing.T) {
	t.Parallel()
	for _, born := range []uint32{0, 7, math.MaxUint32 - 1, math.MaxUint32} {
		for after, want := range []bool{false, false, true, true} {
			if got := dueAt(born+uint32(after), born); got != want {
				t.Errorf("born at %d, %d cycles on: due %v, want %v", born, after, got, want)
			}
		}
	}
}

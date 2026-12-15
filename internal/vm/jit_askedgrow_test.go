//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// A function's answers grown in place, at the tail of the slab's chunk
// with others' before them, keep every answer: the slice grown had begun
// at the chunk's start, which panicked for answers past their own length
// ("slice bounds out of range [26:8:]", Web Tooling's unshiftContainer
// compiled at its first call) and, for answers placed before their
// length, dropped as many answers from the end.
func TestJITAskedGrowsInPlace(t *testing.T) {
	t.Parallel()
	for _, before := range []int{2, 12} {
		t.Run(fmt.Sprint(before), func(t *testing.T) {
			t.Parallel()
			var sc jitCompileScratch
			sc.allocAsked(before)
			cur := sc.allocAsked(8)
			for i := range 8 {
				cur = append(cur, jitRegAsked{did: uint8(i + 1)})
			}
			got := sc.growAsked(cur)
			if len(got) != 8 || cap(got) != 16 {
				t.Fatalf("grown to len %d, cap %d; want 8, 16", len(got), cap(got))
			}
			for i := range got {
				if got[i].did != uint8(i+1) {
					t.Fatalf("answer %d is %d, want %d", i, got[i].did, i+1)
				}
			}
			if &got[0] != &cur[0] {
				t.Fatal("not grown in place")
			}
		})
	}
}

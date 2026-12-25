//go:build quickjs_verify && quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
)

// The verifier's build checks each list of what makeRoom may reclaim
// (listVictims): taken from the top, the heap gives its victims in their
// sorted order, no two of them equal (jitVictimCompare).
func init() {
	jitVictimsCheck = jitVerifyVictims
}

// jitVerifyVictims panics unless v, a heap of victims, gives them in the
// order of jitVictimCompare, a total order over them.
func jitVerifyVictims(v []jitVictim) {
	sorted := slices.Clone(v)
	slices.SortFunc(sorted, func(a, b jitVictim) int { return jitVictimCompare(&a, &b) })
	for i := 1; i < len(sorted); i++ {
		if jitVictimCompare(&sorted[i-1], &sorted[i]) == 0 {
			a, b := &sorted[i-1], &sorted[i]
			panic(fmt.Sprintf("vm: two victims of makeRoom compare equal: class %d, used %d, serial %d, compiled %v; %p/%p/%p and %p/%p/%p",
				a.class, a.used, a.serial, a.compiled, a.re, a.e, a.l, b.re, b.e, b.l))
		}
	}
	h := slices.Clone(v)
	for i := range sorted {
		n := len(h) - 1
		x := h[0]
		h[0] = h[n]
		h = h[:n]
		jitVictimsDown(h, 0)
		if jitVictimCompare(&x, &sorted[i]) != 0 {
			panic(fmt.Sprintf("vm: makeRoom's heap gives victim %d of %d out of order: class %d, used %d, serial %d where the sorted list has class %d, used %d, serial %d",
				i, len(sorted), x.class, x.used, x.serial, sorted[i].class, sorted[i].used, sorted[i].serial))
		}
	}
}

package vm

import (
	"math/rand"
	"testing"
)

// TestSubstringOfNonASCIIMatchesUnits verifies that slicing a non-ASCII
// engine-heap string at every [a, b) UTF-16 boundary yields the exact same
// text, length, ASCII flag, and unpaired-surrogate boundary flags as building
// a fresh string from u[a:b].
func TestSubstringOfNonASCIIMatchesUnits(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	rng := rand.New(rand.NewSource(2))
	pool := []uint16{'a', 'z', 0x7F, 0x80, 0x7FF, 0x800, 0x1D60, 0xFFFF, 0xD800, 0xDBFF, 0xDC00, 0xDFFF, 0xD83D, 0xDE00}
	for it := 0; it < 20000; it++ {
		n := 1 + rng.Intn(20)
		u := make([]uint16, n)
		for i := range u {
			u[i] = pool[rng.Intn(len(pool))]
		}
		sc := r.heap.OpenHandleScope()
		s := r.fromUnits(u)
		r.heap.PinValue(Str(s).HeapValue())
		if r.strASCII(s) {
			r.heap.CloseHandleScope(sc)
			continue
		}
		for a := 0; a <= n; a++ {
			for b := a; b <= n; b++ {
				isc := r.heap.OpenHandleScope()
				want := r.fromUnits(u[a:b])
				if a == b {
					want = r.emptyStr()
				}
				r.heap.PinValue(Str(want).HeapValue())
				got := r.strSubstring(s, a, b)
				r.heap.PinValue(Str(got).HeapValue())
				if r.strGo(got) != r.strGo(want) || r.strLen(got) != r.strLen(want) ||
					r.strASCII(got) != r.strASCII(want) || r.strEndsHigh(got) != r.strEndsHigh(want) ||
					r.strStartsLow(got) != r.strStartsLow(want) {
					t.Fatalf("%x [%d,%d): got %q %d %v %v %v want %q %d %v %v %v", u, a, b,
						r.strGo(got), r.strLen(got), r.strASCII(got), r.strEndsHigh(got), r.strStartsLow(got),
						r.strGo(want), r.strLen(want), r.strASCII(want), r.strEndsHigh(want), r.strStartsLow(want))
				}
				r.heap.CloseHandleScope(isc)
			}
		}
		r.heap.CloseHandleScope(sc)
	}
}

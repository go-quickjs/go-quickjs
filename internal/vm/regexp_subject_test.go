package vm

import (
	"math/rand"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// A subject's slices are the code units' text whatever order they are cut
// in, cut from the subject's own text (slice's walk) or, where an end
// falls between the halves of a pair, encoded: over text of every width,
// pairs, and lone surrogates of either half.
func TestSubjectSlice(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	pool := []uint16{'a', 'z', 0xE9, 0x7FF, 0x800, 0x4E00, 0xFFFF, 0xD83D, 0xDE00, 0xD800, 0xDC00}
	rng := rand.New(rand.NewSource(1))
	for round := 0; round < 200; round++ {
		units := make([]uint16, rng.Intn(24))
		for i := range units {
			units[i] = pool[rng.Intn(len(pool))]
		}
		s := r.fromUnits(units)
		if r.strASCII(s) {
			continue
		}
		var j subject
		j.read(r, s)
		for step := 0; step < 60; step++ {
			i, k := rng.Intn(len(units)+1), rng.Intn(len(units)+1)
			if i > k {
				i, k = k, i
			}
			if got, want := j.slice(i, k), wtf8.FromUTF16(units[i:k]); got != want {
				t.Fatalf("units %x: slice(%d, %d) = %q, want %q", units, i, k, got, want)
			}
		}
	}
}

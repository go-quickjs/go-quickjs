package mir

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// Two loops and a diamond, with the alternate entry left out of the
// layout. Values used across blocks span several densely numbered words;
// the intervening SSA IDs have no cross-block uses.
func TestDenseBlockLiveness(t *testing.T) {
	t.Parallel()
	const n = 10
	var blocks [n]ssa.Block
	var c core
	for i := range blocks {
		blocks[i].ID = i
		if i != 1 {
			c.order = append(c.order, &blocks[i])
		}
	}
	for _, edge := range [][2]int{{0, 2}, {1, 2}, {2, 3}, {2, 4}, {3, 5}, {4, 5}, {5, 6}, {6, 7}, {7, 6}, {7, 8}, {8, 2}, {8, 9}} {
		a, b := &blocks[edge[0]], &blocks[edge[1]]
		a.Succs = append(a.Succs, b)
		b.Preds = append(b.Preds, a)
	}
	var order [n]bool
	var start, end [n]int
	for i, b := range c.order {
		order[b.ID] = true
		start[b.ID] = i * 8
		end[b.ID] = i*8 + 7
	}
	rec := make([]useRec, 410)
	var uses []xuse
	live := 0
	for id := 0; id < len(rec); id += 3 {
		d := []int{0, 2, 5, 6}[live%4]
		rec[id].def = int32(d + 1)
		for _, b := range []int{7, 8, 9} {
			if (id+b)%4 == 0 {
				continue
			}
			uses = append(uses, xuse{bid: int32(b), next: rec[id].xhead})
			rec[id].xhead = int32(len(uses))
		}
		live++
	}
	extent := func() []int {
		a := make([]int, len(rec))
		for i := range a {
			a[i] = -1
		}
		return a
	}
	lo, hi, wantLo, wantHi := extent(), extent(), extent(), extent()
	dense := c.denseLiveness(rec, uses, order[:], start[:], end[:], lo, hi, live, (live+63)/64)
	sparse := c.sparseLiveness(rec, uses, order[:], start[:], end[:], wantLo, wantHi, 0, len(rec)-1)
	if !slices.Equal(lo, wantLo) || !slices.Equal(hi, wantHi) {
		t.Fatal("interval extents differ")
	}
	for b := range blocks {
		var got, want []int
		dense.eachIn(b, func(id int) bool { got = append(got, id); return true })
		sparse.eachIn(b, func(id int) bool { want = append(want, id); return true })
		if !slices.Equal(got, want) {
			t.Fatalf("block %d live-in IDs differ", b)
		}
		for id := range rec {
			for _, out := range []bool{false, true} {
				if dense.has(b, id, out) != sparse.has(b, id, out) {
					t.Fatalf("block %d, value %d, live-out %v: membership differs", b, id, out)
				}
			}
		}
	}
}

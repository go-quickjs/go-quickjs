//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math/rand"
	"testing"
)

// TestJITSnapTableSealed checks a snapshot table's answers, put in any
// order and asked again, against a map by question: sealed, they are in
// the order of their arguments, one to a question, each the last answer
// and the last effect put for it, and find answers each question asked
// and no other. Sealing finds the order over the arguments alone
// (jitSnapOrder) and moves the answers to it by the order's cycles, on
// tables shorter and longer than the room seal keeps on its stack.
func TestJITSnapTableSealed(t *testing.T) {
	type answer struct {
		eff      int32
		answered bool
		v        [3]int64
	}
	rng := rand.New(rand.NewSource(1))
	for _, n := range []int{0, 1, 2, 5, 31, 32, 33, 64, 200, 1000} {
		for round := 0; round < 20; round++ {
			var tab jitSnapTable[[3]int64]
			want := map[int64]answer{}
			span := int64(n/2 + 1)
			if round%2 == 1 {
				span = int64(4*n + 1)
			}
			for i := 0; i < n; i++ {
				arg := rng.Int63n(span) - span/4
				if round%5 == 0 {
					// Mostly in order, as a build asks by its PCs.
					arg = int64(i) - int64(rng.Intn(3))
				}
				eff := int32(0)
				if rng.Intn(3) == 0 {
					eff = int32(rng.Intn(100) + 1)
				}
				answered := rng.Intn(4) != 0
				v := [3]int64{arg, int64(i), rng.Int63()}
				tab.put(arg, eff, answered, v)
				a := want[arg]
				if answered {
					a.answered, a.v = true, v
				}
				if eff != 0 {
					a.eff = eff
				}
				want[arg] = a
			}
			tab.seal()
			es := tab.entries()
			if len(es) != len(want) {
				t.Fatalf("n %d round %d: %d answers sealed, %d questions", n, round, len(es), len(want))
			}
			for i, e := range es {
				if i > 0 && es[i-1].arg >= e.arg {
					t.Fatalf("n %d round %d: answer %d's argument %d after %d", n, round, i, e.arg, es[i-1].arg)
				}
				// The results of a question never answered are no answer's.
				if a := want[e.arg]; a.eff != e.eff || a.answered != e.answered || a.answered && a.v != e.v {
					t.Fatalf("n %d round %d: answer to %d is %d %v %v, want %d %v %v",
						n, round, e.arg, e.eff, e.answered, e.v, a.eff, a.answered, a.v)
				}
				if f := tab.find(e.arg); f != &es[i] {
					t.Fatalf("n %d round %d: find(%d) is not its answer", n, round, e.arg)
				}
			}
			for arg := -span; arg <= 2*span; arg++ {
				if _, ok := want[arg]; !ok && tab.find(arg) != nil {
					t.Fatalf("n %d round %d: find(%d) answers a question never asked", n, round, arg)
				}
			}
		}
	}
}

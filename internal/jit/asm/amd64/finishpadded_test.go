package amd64

import (
	"bytes"
	"math/rand/v2"
	"testing"
)

// TestFinishPaddedShortensAsFinish lays 4,000 random functions twice: by
// Finish's own path, and by finishPadded's with every jump past
// MarkPadJCCEnd's mark, where no bound is tightened and nothing is padded.
// The two copies of the shortening rounds give the same code: each jump
// shortened alike, each displacement the same.
func TestFinishPaddedShortensAsFinish(t *testing.T) {
	t.Parallel()
	rounds := 0
	for seed := range uint64(4000) {
		var code [2][]byte
		for side := range 2 {
			rng := rand.New(rand.NewPCG(seed, 0x51a))
			var a Asm
			if side == 1 {
				a.PadJCC = true
				a.MarkPadJCCEnd(true)
			}
			var labels []Label
			bound := map[Label]bool{}
			pick := func() Label {
				if len(labels) == 0 || rng.IntN(3) == 0 {
					l := a.NewLabel()
					labels = append(labels, l)
					return l
				}
				return labels[rng.IntN(len(labels))]
			}
			for range 40 + rng.IntN(200) {
				switch k := rng.IntN(10); {
				case k < 3:
					for range rng.IntN(64) {
						a.buf = append(a.buf, 0x90)
					}
				case k < 5:
					if l := pick(); !bound[l] {
						bound[l] = true
						a.Bind(l)
					}
				case k == 5:
					a.Jmp(pick())
				case k < 8:
					a.Jcc(CondNE, pick())
				case k == 8:
					a.OpImm(Cmp, RAX, 1, true)
					a.Jcc(CondE, pick())
				default:
					a.Align(8)
				}
			}
			for _, l := range labels {
				if !bound[l] {
					for range rng.IntN(200) {
						a.buf = append(a.buf, 0x90)
					}
					a.Bind(l)
				}
			}
			c, err := a.Finish()
			if err != nil {
				t.Fatalf("seed %d, side %d: Finish: %v", seed, side, err)
			}
			if side == 0 && len(a.sums) != 0 {
				rounds++
			}
			code[side] = bytes.Clone(c)
		}
		if !bytes.Equal(code[0], code[1]) {
			t.Fatalf("seed %d: finishPadded's code (%d bytes) is not Finish's (%d bytes)", seed, len(code[1]), len(code[0]))
		}
	}
	if rounds == 0 {
		t.Fatal("no function took the shortening's rounds")
	}
}

// TestFinishPaddedShortensAsFinishAtTheBounds holds the two copies to the
// same code where a jump's displacement is at a short jump's bounds, -128
// and 127, or one past them: three jumps to one label, each in reach only
// once the nearer ones are shortened, so that the nearest is decided in
// the first pass, the next in the first round and the farthest in a
// round after it, the two farther laid at every distance from about 20
// bytes inside the bounds to 20 past them, forward and back; and a lone
// jump at each of those distances, which no round looks at again.
func TestFinishPaddedShortensAsFinishAtTheBounds(t *testing.T) {
	t.Parallel()
	lens := map[[2]bool]map[int]bool{}
	for _, back := range []bool{false, true} {
		for _, cond := range []bool{false, true} {
			for mid := 100; mid < 150; mid++ {
				for extra := -1; extra < 40; extra++ {
					var code [2][]byte
					for side := range 2 {
						var a Asm
						if side == 1 {
							a.PadJCC = true
							a.MarkPadJCCEnd(true)
						}
						jump := func(l Label) {
							if cond {
								a.Jcc(CondNE, l)
							} else {
								a.Jmp(l)
							}
						}
						fill := func(n int) {
							for range n {
								a.buf = append(a.buf, 0x90)
							}
						}
						l := a.NewLabel()
						// The gaps from the label outward: the nearest
						// jump's, then the next's, then the farthest's.
						gaps := []int{20, mid - 20, extra}
						if extra < 0 {
							// A lone jump: decided in the first pass
							// alone, with no round after it.
							gaps = []int{mid}
						}
						if back {
							a.Bind(l)
							for _, g := range gaps {
								fill(g)
								jump(l)
							}
						} else {
							for i := range gaps {
								jump(l)
								fill(gaps[len(gaps)-1-i])
							}
							a.Bind(l)
						}
						c, err := a.Finish()
						if err != nil {
							t.Fatalf("back %v, cond %v, %d, %d, side %d: Finish: %v", back, cond, mid, extra, side, err)
						}
						code[side] = bytes.Clone(c)
					}
					if !bytes.Equal(code[0], code[1]) {
						t.Fatalf("back %v, cond %v, %d, %d: finishPadded's code (%d bytes) is not Finish's (%d bytes)", back, cond, mid, extra, len(code[1]), len(code[0]))
					}
					k := [2]bool{back, cond}
					if lens[k] == nil {
						lens[k] = map[int]bool{}
					}
					lens[k][len(code[0])] = true
				}
			}
		}
	}
	// Each way laid its jumps short and long in every mix: none short,
	// the nearest alone, the two nearer, all three.
	for k, seen := range lens {
		if len(seen) < 4 {
			t.Errorf("back %v, cond %v: %d lengths of code, want every mix of short jumps", k[0], k[1], len(seen))
		}
	}
}

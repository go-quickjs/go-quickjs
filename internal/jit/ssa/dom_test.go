package ssa

import "testing"

// A guard repeats one that dominates it, in any block, and goes; one in a
// sibling branch does not repeat the other's. a's tag is checked once
// where it is used before the branch, and twice where it is not, once in
// each arm: after them, where both arms found it a number, it is read as
// one, unchecked (knownFacts' kinds).
func TestOptimizeMergesDominatedGuards(t *testing.T) {
	for _, tc := range []struct {
		src        string
		want, read int
	}{
		{`function f(a,n){let t=a*1,s=0;if(n>0){s=a*2}else{s=a*3}return s+t+a*4}`, 1, 0},
		{`function f(a,n){let s=0;if(n>0){s=a*2}else{s=a*3}return s+a*4}`, 2, 1},
	} {
		f := lowerJS(t, tc.src)
		Optimize(f)
		if err := Check(f); err != nil {
			t.Fatal(err)
		}
		n, read := 0, 0
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				if len(v.Args) == 0 || v.Args[0].Op != OpLoadSlot || v.Args[0].Aux != paramSlot {
					continue
				}
				switch v.Op {
				case OpUnboxF64:
					n++
				case OpNumberF64:
					read++
				}
			}
		}
		if n != tc.want || read != tc.read {
			t.Errorf("%s: a's tag checked %d times and read unchecked %d, want %d and %d:\n%v", tc.src, n, read, tc.want, tc.read, f)
		}
	}
}

// A value a dominating guard found a number is initialized: the check a
// return makes of it goes. One found a number in one branch only is
// checked still.
func TestOptimizeDropsDominatedInitChecks(t *testing.T) {
	for _, tc := range []struct {
		src  string
		want int
	}{
		{`function f(a,n){n=a*2;return a}`, 0},
		{`function f(a,n){if(n>0){n=a*2}return a}`, 1},
		{`function f(a,n){if(n>0){return a}return a}`, 2},
	} {
		f := lowerJS(t, tc.src)
		Optimize(f)
		if err := Check(f); err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				if v.Op == OpCheckInit && v.Args[0].Op == OpLoadSlot && v.Args[0].Aux == paramSlot {
					n++
				}
			}
		}
		if n != tc.want {
			t.Errorf("%s: a checked initialized %d times, want %d:\n%v", tc.src, n, tc.want, f)
		}
	}
}

// numbered tells two blocks of one number, and a block's past the
// builder's tables, from blocks numbered apart.
func TestBlocksNumberedApart(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		ids  []int
		want string
	}{
		{[]int{0, 2, 1}, ""},
		{[]int{0, 1, 1}, "the blocks at 11 and at 12 are both b1"},
		{[]int{0, 1, 3}, "the block at 12 is b3, past the tables' 3"},
	} {
		b := &builder{f: &Func{}, filled: make([]bool, 3), sealed: make([]bool, 3), last: make([]lastState, 3), incomplete: make([][]slotPhi, 3)}
		for i, id := range c.ids {
			b.f.Blocks = append(b.f.Blocks, &Block{ID: id, PC: 10 + i})
		}
		got := ""
		if err := b.numbered(); err != nil {
			got = err.Error()
		}
		if got != c.want {
			t.Errorf("blocks %v: %q, want %q", c.ids, got, c.want)
		}
	}
}

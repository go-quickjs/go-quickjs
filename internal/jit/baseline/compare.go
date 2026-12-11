//go:build amd64 || arm64

package baseline

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// A comparison of what is no number -- an object, most often, which its
// valueOf or toString converts, and so may run script -- is Go's, called
// directly (vm's nativeBLCompare, through callH with no exit) rather than
// left to the instruction's handler: a relational compare-and-branch whose
// operand lattice has met what is no number, compiled to the call alone,
// and the miss of one of a register and an upvalue, which has no lattice,
// and of a loose equality. The block's slots are written back before the
// call, which script may read, and none is held after it, which script may
// write through a binding it captured; the code goes on at the branch's
// target, its start, or after it. What the comparison throws, Go throws at
// the instruction's exit (toExit), which does not compare again.

// goCompareOK reports whether the comparison w at pc may be Go's called
// directly: the runtime gives the call and the exit it throws at.
func (c *Compiler) goCompareOK(w bytecode.RInstr) bool {
	return c.l.BLCompareFn != 0 && c.l.ExitSlot != 0 && !c.t.Typed && w.Op() != bytecode.RJNull && w.Op() != bytecode.RJNotNull
}

// goCompareMiss is the cold path of a comparison's fast path that meets
// what is no number: the block's slots written back as they are at the
// miss, and the comparison Go's (goCompare) -- but where R[A] is a BigInt,
// which the instruction's handler compares natively, the handler's
// (bigToHandler).
func (c *Compiler) goCompareMiss(pc int, w bytecode.RInstr) Label {
	a := &c.a
	l := a.NewLabel()
	c.laterK(coldItem{f: ckGoCompareMiss, l: [5]int32{int32(l)}, pc: int32(pc), w: w, n: c.snapRef()})
	return l
}

// bigUpvalOK reports whether the comparison w at pc of R[A] with an
// upvalue, of a BigInt in R[A], is made in the code (bigToHandler), and
// its condition: a forward branch to a block's start, the code after it
// one too. A backward one is the handler's.
func (c *Compiler) bigUpvalOK(pc int, w bytecode.RInstr) (bcond, bool) {
	cond, ok := cmpUpvalOps.get(w.Op())
	target := pc + 1 + int(w.SC())
	if !ok || target <= pc || target >= len(c.t.Code) || !c.leader[target] || pc+1 >= len(c.t.Code) || !c.leader[pc+1] {
		return 0, false
	}
	return cond, true
}

// layGoCompareMiss is goCompareMiss's way, for the comparison k.w at k.pc,
// k.s the block's slots at the miss.
func (c *Compiler) layGoCompareMiss(k *coldItem) {
	c.a.Bind(k.lab(0))
	c.count(c.t.Misses, k.w.Op())
	c.writeBack(c.snapOf(k.n))
	c.bigToHandler(int(k.pc), k.w)
	c.goCompare(int(k.pc), k.w, true)
}

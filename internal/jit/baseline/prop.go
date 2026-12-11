//go:build amd64 || arm64

package baseline

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// A read or a write of a property at a site that has given up its own
// entries (megamorphic) probes what the instruction's handler probes --
// the site's entries, the realm's shared cache, the object's own table,
// for a write the realm's cache of additions -- and where all of them
// find nothing, calls Go's slow path directly (vm's nativeBLProp, through
// callH with no exit), as a megamorphic load's builtin that misses its
// stub cache calls the runtime: no handler run to probe again, and the
// code goes on after the instruction with no pc map looked up. The slow
// path may run script, a getter or a setter, so the block's slots are
// written back before it and read again after it, at the next
// instruction's entry, as an exit's return reads them. What
// Go throws there it throws at the instruction's exit (toExit), where the
// instruction's slow function throws it rather than run it again.

// megaProp reports whether the read or write w at pc, of site C, is a
// megamorphic site's whose misses are Go's called directly.
func (c *Compiler) megaProp(pc int, w bytecode.RInstr, C int) bool {
	if c.l.BLPropFn == 0 || c.l.ExitSlot == 0 || c.t.Typed || !c.hasSiteKeys() || c.l.SharedSize == 0 || pc+1 >= len(c.t.Code) {
		return false
	}
	_, mega := c.siteKey(C)
	return mega
}

// goPropMiss is the label the probes' miss of the megamorphic site w at
// pc goes to: the block's slots written back as they are at the
// instruction, and Go's slow path (goProp), on at pc+1's entry, which
// loads from the frame what its block holds -- what script the slow path
// ran may have written there through a binding it captured.
func (c *Compiler) goPropMiss(pc int, w bytecode.RInstr) Label {
	l := c.a.NewLabel()
	c.laterK(coldItem{f: ckGoPropMiss, l: [5]int32{int32(l)}, pc: int32(pc), w: w, n: c.snapRef()})
	return l
}

// layGoPropMiss is goPropMiss's way: k.s's slots written back, and Go's
// slow path of k.w at k.pc.
func (c *Compiler) layGoPropMiss(k *coldItem) {
	c.a.Bind(k.lab(0))
	c.count(c.t.Misses, k.w.Op())
	c.writeBack(c.snapOf(k.n))
	c.goProp(int(k.pc), k.w)
}

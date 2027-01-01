//go:build (amd64 && !quickjs_blgen_arm64) || quickjs_blgen_amd64

package baseline

import "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"

// layElemRoutines lays the two routines a site of the optimizing tier's reads
// or writes a typed array's element by where it has no case of the element's
// type in line (mir's typedReadOther): one read and one write in the process,
// for what each site had laid itself, nine types' cases.
//
// The site has found the view current, may its bytes be read, and the index
// within its length. Its registers are its tier's: the context in RDI, the index
// in RAX, the typed array's address in RCX, and the way back in the context's
// GoSite. That is one word, and holds: nothing between the site's
// store of it and the jump back writes it, since a routine calls nothing, jumps
// to no other routine and stores no reference, which would ask a barrier's. The
// read answers in X0, a double; the write takes one there, and leaves it. The
// flags say equal where the routine made the read or the write, and do not where
// the element is Go's, which has then all to do: of a type the site has not met yet,
// which Go sets in its word (vm's jitTypedLearn), of a type native code does not
// make, of a view that may not be written, or a number whose integer CVTTSD2SI
// does not find. RAX, RCX, R11 and X1 are written, no other register.
//
// Each has two entries: one for a site that learns, which has in R11 the address
// of its word of the types it has met (ssa.TypedCellOf), and past the look there
// one for a site that has nothing to learn.
func (c *Compiler) layElemRoutines() (read, write [2]Label) {
	a := &c.a
	l := c.l
	const (
		index, array, t = RAX, RCX, R11
		value, tx       = amd64.XReg(0), amd64.XReg(1)
	)
	goes := a.NewLabel()
	// On to goes where the site's word has no bit of the type; from the second
	// entry on the type, for a write with the byte past it, in array, the first
	// element's address in t, the index where it was.
	begin := func(write bool) (at [2]Label) {
		at = [2]Label{a.NewLabel(), a.NewLabel()}
		a.Bind(at[0])
		a.MovQToX(tx, index)
		a.LoadU8(index, array, l.TKind)
		a.Load(t, t, 0)
		a.Bt(t, index)
		a.MovQFromX(index, tx)
		a.Jcc(CondAE, goes)
		a.Bind(at[1])
		a.Load(t, array, l.TData)
		if write {
			a.LoadU16(array, array, l.TKind)
		} else {
			a.LoadU8(array, array, l.TKind)
		}
		return at
	}
	// A type's case, and back, by the comparison's flags where emit leaves them.
	of := func(kind, scale uint8, flags bool, emit func()) {
		next := a.NewLabel()
		a.OpImm(Cmp, array, int32(kind), false)
		a.Jcc(CondNE, next)
		a.LeaIdx(t, t, index, scale, 0)
		emit()
		if !flags {
			a.Op(Xor, index, index, false)
		}
		a.JmpMem(RDI, l.OptGoSite)
		a.Bind(next)
	}

	read = begin(false)
	integer := func(load func(dst, base Reg, disp int32)) func() {
		return func() {
			load(index, t, 0)
			a.SSEOp(amd64.XorPD, value, value)
			a.Cvtsi2sd(value, index, true)
		}
	}
	of(l.ElemI32, 4, true, integer(a.LoadS32))
	of(l.ElemU8, 1, true, integer(a.LoadU8))
	of(l.ElemF64, 8, true, func() { a.LoadSD(value, t, 0) })
	of(l.ElemI8, 1, true, integer(a.LoadS8))
	of(l.ElemU16, 2, true, integer(a.LoadU16))
	of(l.ElemI16, 2, true, integer(a.LoadS16))
	of(l.ElemU32, 4, true, integer(a.LoadU32))
	of(l.ElemF32, 4, true, func() {
		a.LoadSS(value, t, 0)
		a.Cvtss2sd(value, value)
	})
	of(l.ElemU8C, 1, true, integer(a.LoadU8))
	a.Jmp(goes)

	c.ensure()
	write = begin(true)
	// ToInt32's bits, whose low ones each integer type keeps, where the number
	// is one CVTTSD2SI truncates.
	truncated := func(store func(base Reg, disp int32, src Reg)) func() {
		return func() {
			a.Cvttsd2si(index, value)
			a.OpImm(Cmp, index, 1, true)
			a.Jcc(CondO, goes)
			store(t, 0, index)
		}
	}
	of(l.ElemI32, 4, false, truncated(a.Store32))
	of(l.ElemU8, 1, false, truncated(a.Store8))
	of(l.ElemF64, 8, true, func() { a.StoreSD(t, 0, value) })
	of(l.ElemI8, 1, false, truncated(a.Store8))
	of(l.ElemU16, 2, false, truncated(a.Store16))
	of(l.ElemI16, 2, false, truncated(a.Store16))
	of(l.ElemU32, 4, false, truncated(a.Store32))
	of(l.ElemF32, 4, true, func() {
		a.SSEOp(amd64.XorPD, tx, tx)
		a.Cvtsd2ss(tx, value)
		a.MovQFromX(index, tx)
		a.Store32(t, 0, index)
	})
	of(l.ElemU8C, 1, false, func() {
		// Saturated, and rounded half to even: 0 for NaN and what is not
		// above 0, 255 for what is not below it.
		put := a.NewLabel()
		a.Op(Xor, index, index, false)
		a.SSEOp(amd64.XorPD, tx, tx)
		a.SSEOp(amd64.UcomiSD, value, tx)
		c.jccNear(CondBE, put)
		a.MovImm(index, 255)
		a.Cvtsi2sd(tx, index, false)
		a.SSEOp(amd64.UcomiSD, value, tx)
		c.jccNear(CondAE, put)
		a.Cvtsd2si(index, value)
		a.Bind(put)
		a.Store8(t, 0, index)
	})
	a.Bind(goes)
	a.OpImm(Or, index, 1, false)
	a.JmpMem(RDI, l.OptGoSite)
	return read, write
}

//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import a64 "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"

// layElemRoutines lays amd64's two: the read and the write of a typed array's
// element of any type a site of the optimizing tier has no case of in line. The
// tier's context is in x0, the index in x15, the typed array's address in x17, in
// x16 that of the site's word of types for the entry that looks there, the double
// in d0; the way back is in the context's GoSite, which nothing writes meanwhile,
// and the flags say equal where the routine made the read or the write. x15, x16,
// x17, x26 and d1 are written, no other register: x26 held the routine's own
// address (mir's typedOther).
func (c *Compiler) layElemRoutines() (read, write [2]Label) {
	a := &c.a
	l := c.l
	const (
		opt                         = x0
		index                       = lnk
		elems, array, kind          = x16, x17, Reg(26)
		value, tv          a64.FReg = 0, 1
	)
	goes := a.NewLabel()
	// On to goes where the site's word has no bit of the type; from the second
	// entry on the type, for a write with the byte past it, in kind, the first
	// element's address in elems.
	begin := func(write bool) (at [2]Label) {
		at = [2]Label{a.NewLabel(), a.NewLabel()}
		a.Bind(at[0])
		a.LoadU8(kind, array, l.TKind)
		a.Load(elems, elems, 0)
		a.ShiftReg(a64.Lsr, elems, elems, kind, true)
		a.TstImm(elems, 1, true)
		a.BCond(EQ, goes)
		a.Bind(at[1])
		if write {
			a.LoadU16(kind, array, l.TKind)
		} else {
			a.LoadU8(kind, array, l.TKind)
		}
		a.Load(elems, array, l.TData)
		return at
	}
	back := func() {
		a.Load(elems, opt, l.OptGoSite)
		a.Br(elems)
	}
	// A type's case, and back, by the comparison's flags where emit leaves them.
	of := func(k, shift uint8, flags bool, emit func()) {
		next := a.NewLabel()
		a.CmpImm(kind, int64(k), false)
		a.BCond(NE, next)
		a.AddLsl(elems, elems, index, shift)
		emit()
		if !flags {
			a.Cmp(xzr, xzr, false)
		}
		back()
		a.Bind(next)
	}

	read = begin(false)
	integer := func(load func(dst, base Reg, disp int32)) func() {
		return func() {
			load(index, elems, 0)
			a.Scvtf(value, index, true)
		}
	}
	of(l.ElemI32, 2, true, integer(a.LoadS32))
	of(l.ElemU8, 0, true, integer(a.LoadU8))
	of(l.ElemF64, 3, true, func() { a.LoadF(value, elems, 0) })
	of(l.ElemI8, 0, true, integer(a.LoadS8))
	of(l.ElemU16, 1, true, integer(a.LoadU16))
	of(l.ElemI16, 1, true, integer(a.LoadS16))
	of(l.ElemU32, 2, true, integer(a.LoadU32))
	of(l.ElemF32, 2, true, func() {
		a.LoadS(value, elems, 0)
		a.FCvtFromSingle(value, value)
	})
	of(l.ElemU8C, 0, true, integer(a.LoadU8))
	a.B(goes)

	c.ensure()
	write = begin(true)
	// ToInt32's bits, where FCVTZS did not saturate.
	truncated := func(store func(base Reg, disp int32, src Reg)) func() {
		return func() {
			a.Fcvtzs(index, value)
			c.eorAsr63(array, index)
			a.AddsImm(xzr, array, 1, true)
			a.BCond(VS, goes)
			store(elems, 0, index)
		}
	}
	of(l.ElemI32, 2, false, truncated(a.Store32))
	of(l.ElemU8, 0, false, truncated(a.Store8))
	of(l.ElemF64, 3, true, func() { a.StoreF(elems, 0, value) })
	of(l.ElemI8, 0, false, truncated(a.Store8))
	of(l.ElemU16, 1, false, truncated(a.Store16))
	of(l.ElemI16, 1, false, truncated(a.Store16))
	of(l.ElemU32, 2, false, truncated(a.Store32))
	of(l.ElemF32, 2, true, func() {
		a.FCvtToSingle(tv, value)
		a.StoreS(elems, 0, tv)
	})
	of(l.ElemU8C, 0, false, func() {
		// As amd64's: LE after FCMP holds for an unordered pair, NaN's.
		put := a.NewLabel()
		a.MovImm(index, 0)
		a.FMovToF(tv, xzr)
		a.FCmp(value, tv)
		a.BCond(LE, put)
		a.MovImm(index, 255)
		a.Scvtf(tv, index, false)
		a.FCmp(value, tv)
		a.BCond(GE, put)
		a.FRint(a64.FRintN, tv, value)
		a.Fcvtzs(index, tv)
		a.Bind(put)
		a.Store8(elems, 0, index)
	})
	a.Bind(goes)
	a.MovImm(index, 1)
	a.CmpImm(index, 0, false)
	back()
	return read, write
}

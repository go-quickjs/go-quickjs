// Package stringunit emits fixed-width WTF-8 reads shared by the
// interpreter and both JIT tiers.
package stringunit

import . "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"

// AMD64 reads a flat string's in-bounds unit at i into i, clobbering
// s and t. It branches to miss with s and i intact unless every UTF-16
// unit occupies three bytes. No unit can take more, and a pair takes
// only four bytes together, so this also rules out surrogate pairs.
func AMD64(a *Asm, s, i, t Reg, data, length int32, miss Label) {
	a.Load(t, s, length)
	a.LeaIdx(t, t, t, 2, 0)
	a.CmpMem(t, s, data+8, true)
	a.Jcc(CondNE, miss)
	a.LeaIdx(t, i, i, 2, 0)
	a.AddMem(t, s, data)
	a.LoadU8(i, t, 0)
	a.OpImm(And, i, 15, false)
	for off := int32(1); off <= 2; off++ {
		a.LoadU8(s, t, off)
		a.OpImm(And, s, 63, false)
		a.ShiftImm(Shl, i, 6, false)
		a.Op(Or, i, s, false)
	}
}

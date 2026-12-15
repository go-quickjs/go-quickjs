package stringunit

import . "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"

// ARM64 is AMD64's read on arm64, using the assembler temporary too.
func ARM64(a *Asm, s, i, t Reg, data, length int32, miss Label) {
	a.Load(t, s, length)
	a.Load(X27, s, data+8)
	a.AddLsl(t, t, t, 1)
	a.Cmp(t, X27, true)
	a.BCond(NE, miss)
	a.Load(t, s, data)
	a.AddLsl(i, i, i, 1)
	a.Op(Add, t, t, i, true)
	a.LoadU8(i, t, 0)
	a.AndImm(i, i, 15, false)
	for off := int32(1); off <= 2; off++ {
		a.LoadU8(s, t, off)
		a.AndImm(s, s, 63, false)
		a.AddLsl(i, s, i, 6)
	}
}

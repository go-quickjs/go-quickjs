package mir

import (
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jsToInt32 writes JavaScript's ToInt32 directly into dst on a host
// with the instruction. A cross-compile targets ordinary arm64.
func (c *a64Compiler) jsToInt32(v *ssa.Value, dst arm64.Reg, loopHeader bool) {
	xv := v.Args[0]
	x := c.fpr(xv, a64F0)
	if loopHeader && v.Aux != ssa.ToInt32Exact {
		switch xv.Op {
		case ssa.OpAddF64, ssa.OpSubF64, ssa.OpMulF64, ssa.OpDivF64:
			// Every double from 2**84 up is a multiple of 2**32.
			// Predicting zero breaks the dependency through a conversion.
			done := c.a.NewLabel()
			c.a.FMovFromF(a64A, x)
			c.a.Ubfx(a64A, a64A, 52, 11)
			c.a.CmpImm(a64A, 1023+84, false)
			c.movImm(dst, 0)
			c.a.BCond(arm64.HS, done)
			c.a.Fjcvtzs(dst, x)
			c.a.Bind(done)
			return
		}
	}
	c.a.Fjcvtzs(dst, x)
}

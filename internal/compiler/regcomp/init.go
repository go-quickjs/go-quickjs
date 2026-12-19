package regcomp

import (
	"math/bits"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// trimFlow is one instruction's liveness state in trimInits. next and to fit in
// int32 because trimInits stops past 4096 instructions.
type trimFlow struct {
	use, def, in uint64
	next, to     int32
}

// trimInits leaves the entry's undefined stores only through the last
// binding that can be read before it is written. Bindings beyond it keep
// their registers, but every path to a read has already supplied a value.
func trimInits(fn *bytecode.Function, rc *bytecode.RegCode, sc *scratch) {
	if rc.Inits == 0 || rc.Inits > 64 || len(rc.Code) > 4096 || len(rc.Handlers) != 0 ||
		fn.Generator || fn.Async || fn.HasDirectEval || fn.Debug != nil || rc.LocalReg != nil ||
		fn.UsesArguments || fn.MakesArguments {
		return
	}
	for _, l := range fn.Locals {
		if l.Captured {
			return
		}
	}
	first := regParams + rc.Params
	mask := func(regs []int) uint64 {
		var m uint64
		for _, r := range regs {
			if r >= first && r-first < rc.Inits {
				m |= 1 << uint(r-first)
			}
		}
		return m
	}
	code := rc.Code
	var stackFlow [128]trimFlow
	var f []trimFlow
	need := len(code) + 1
	if need <= len(stackFlow) {
		f = stackFlow[:need]
	} else if sc != nil {
		if cap(sc.trimFlow) < need {
			sc.trimFlow = make([]trimFlow, need)
		}
		f = sc.trimFlow[:need]
	} else {
		f = make([]trimFlow, need)
	}
	f[len(code)] = trimFlow{}
	var rbuf [8]int
	var wbuf [4]int
	for pc, w := range code {
		reads, writes, ok := regRolesInto(w, rbuf[:0], wbuf[:0])
		if !ok {
			return
		}
		x := &f[pc]
		x.use, x.def, x.in = mask(reads), mask(writes), 0
		switch w.Op() {
		case bytecode.RAdd, bytecode.RSub, bytecode.RMul, bytecode.RBin, bytecode.RAddI, bytecode.RSubI,
			bytecode.RMulI, bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr,
			bytecode.RUShr, bytecode.RAndI, bytecode.ROrI, bytecode.RXorI, bytecode.RShlI, bytecode.RShrI,
			bytecode.RUShrI, bytecode.RInc, bytecode.RDec, bytecode.RUnary, bytecode.RAddI32,
			bytecode.RSubI32, bytecode.RAddII32:
			// Reusing a binding's old BigInt reads its destination too.
			if w.X()&bytecode.RArithOwnA != 0 {
				if r := int(w.A()); r >= first && r-first < rc.Inits {
					x.use |= 1 << uint(r-first)
				}
			}
		}
		next, to := pc+1, len(code)
		switch op := w.Op(); {
		case op == bytecode.RSwitch || op == bytecode.RSwitchTypeof:
			return
		case op == bytecode.RRet || op == bytecode.RRetUndef || op == bytecode.RThrow:
			next = len(code)
		case op == bytecode.RJmp:
			next = pc + 1 + int(int32(w.BC()))
		case op == bytecode.RJmpF || op == bytecode.RJmpT:
			to = pc + 1 + int(int32(w.BC()))
		case regJumps(op):
			to = pc + 1 + int(w.SC())
		}
		if next < 0 || next > len(code) || to < 0 || to > len(code) {
			return
		}
		x.next, x.to = int32(next), int32(to)
	}
	// A bounded fixed point keeps deeply nested loops from adding unbounded
	// compile work. Giving up retains the original initialization prefix.
	for range 64 {
		changed := false
		for pc := len(code) - 1; pc >= 0; pc-- {
			x := &f[pc]
			live := x.use | (f[x.next].in|f[x.to].in)&^x.def
			if live != x.in {
				x.in, changed = live, true
			}
		}
		if !changed {
			rc.SkipInit = uint8(rc.Inits - bits.Len64(f[0].in))
			return
		}
	}
}

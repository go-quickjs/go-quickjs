//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitGoConvert answers an arithmetic operator run whole
// (abi.GoCallWhole, GoOpArith) that met an object, for native code in context ctx,
// with no frame made and no level found, where converting its operands can
// neither call out nor store: a pure valueOf, whose number the operator
// takes. V8's code calls its Add builtin, which finds the method and calls
// it as any call; here what the conversion needs of the level that called
// is in reach of its code's number and its operands' first: the
// instruction, its frame's depth, and the end of its frame, past which the
// valueOf's registers go -- not at stackTop, which may still be the
// caller's. Anything else leaves the conversions, in order, to the
// ordinary path, which asks for the frames.
func (r *Runtime) jitGoConvert(ctx *abi.Context) bool {
	s := r.jit
	a := jitGoArg(ctx, 0)
	n := int(ctx.GoOp >> abi.GoOpArgcShift & 0xff)
	if !a.IsObject() && (n != 2 || !a.IsNumber() || !jitGoArg(ctx, 1).IsObject()) {
		return false
	}
	id, pc := ctx.CodeID(), int(ctx.ExitPC)
	if id >= uint64(len(s.regSelves)) || r.meter != nil || r.interruptCounter <= 2 || jitGoInline(ctx) || s.bridged != 0 || s.viewRunsUp != 0 || ctx.ViewOf != 0 {
		return false
	}
	e := s.regSelves[id]
	if e == nil || e.code == nil || e.p == nil || uint(pc) >= uint(len(e.rc.Code)) {
		return false
	}
	w := e.rc.Code[pc]
	op := regStackOp[w.Op()]
	var b Value
	switch w.Op() {
	case bytecode.RAdd, bytecode.RSub, bytecode.RMul, bytecode.RBin,
		bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr, bytecode.RUShr:
		if n != 2 {
			return false
		}
		if w.Op() == bytecode.RBin {
			op = bytecode.Op(w.X())
		}
		b = jitGoArg(ctx, 1)
	case bytecode.RAddI, bytecode.RSubI, bytecode.RMulI,
		bytecode.RAndI, bytecode.ROrI, bytecode.RXorI, bytecode.RShlI, bytecode.RShrI, bytecode.RUShrI:
		if n != 1 {
			return false
		}
		switch w.Op() {
		case bytecode.RAddI:
			op = bytecode.OpAdd
		case bytecode.RSubI:
			op = bytecode.OpSub
		}
		b = Int32(w.SC())
	default:
		return false
	}
	calls, at := 0, 0
	for _, v := range []*Value{&a, &b} {
		if v.IsNumber() {
			continue
		}
		if !v.IsObject() {
			return false
		}
		o := v.Object()
		symKey := r.atoms.internSymbol(r.wellKnown.toPrimitive)
		m, ok := plainConversion[struct{}](o, symKey, hintNumber)
		if !ok {
			// A nullish symbol or a built-in prototype can still leave
			// valueOf a plain data property.
			sym, safe := r.jitTableRead(o, symKey)
			if !safe || !sym.IsNullish() {
				return false
			}
			m, ok = r.jitTableRead(o, atomValueOf)
		}
		if !ok || !m.IsObject() {
			return false
		}
		fd := m.Object().fn()
		if fd == nil || fd.closure == nil || fd.closure.reg == nil || fd.closure.reg.rc.PureCalls ||
			fd.closure.reg.rc.Leaf == bytecode.LeafNone {
			return false
		}
		if at == 0 {
			// The end of the level's frame, and its depth.
			f := e.code.Frame()
			if f == nil {
				return false
			}
			at = r.jitLevelTop(ctx, e)
			if d := jitHeaderIn(ctx, f, abi.LevelDepth); d == nil || at > len(r.stack) || int(abi.DepthOf(*d)) >= r.maxFrames {
				return false
			}
		}
		top, refused := r.stackTop, r.pureRefused
		r.stackTop = max(top, at)
		x, ok := r.pureInvoke(m, *v, nil, 0, false)
		r.stackTop, r.pureRefused = top, refused
		if !ok || !x.IsNumber() {
			return false
		}
		*v = x
		calls++
	}
	var res Value
	if w.Op() == bytecode.RBin {
		res, _ = r.regBinary(op, a, b) // Two numbers.
	} else {
		res, _ = pureArith(op, a, b)
	}
	// Charge the calls only on success. On a miss the ordinary path
	// repeats the conversions, including their interrupt checks.
	r.interruptCounter -= calls
	*jitGoKept(ctx) = res
	return true
}

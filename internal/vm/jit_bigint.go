//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math/bits"
	"sync/atomic"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// Register code's BigInts (jitRegBigIntSeen, ssa.BigIntFeedback): an
// operator whose guard failed, or which is generic, on BigInts is learned
// at its register pc, and the code compiled again makes it natively -- of
// BigInts in the int64 range, or from 0 to 2^64-1 -- or calls Go for it
// (ssa.GoArith), its blocks given back where an operand or a register holds
// its value alone (BigIntSole). Without it every BigInt operator of
// register code left native code for the interpreter.
//
// The first compile knows them too: the register interpreter's slow paths,
// which make every operator on BigInts, mark its register pc (regBigOf,
// regCode's bigSeen) -- BigInts in the int64 range, from 0 to 2^64-1, or
// others, on the heap -- and the feedback answers from the marks as from
// what exits learned.

// regBigOf marks the operator at register pc of c whose operands a and b
// met BigInts, and whose result was v (regCode's bigSeen), for the register
// form's feedback (jitRegFeedback's BigInt): one in the int64 range, one
// from 0 to 2^64-1, or another -- a v that is no BigInt, one on the heap.
// The slow paths call it where r runs the JIT (jitOn), which they test
// before the call, so that a runtime without the JIT makes none.
func (r *Runtime) regBigOf(c *regCode, pc int, a, b, v Value) {
	if !a.IsBigInt() || !b.IsBigInt() {
		return
	}
	if s := c.bigSeen.Load(); s != nil && pc>>5 < len(s.heap) && s.heap[pc>>5].Load()&(1<<(pc&31)) != 0 {
		// Marked as one of the heap's: no other mark changes the site.
		return
	}
	// From 0 to 2^64-1: non-negative and fits in a uint64 (inline or 1-limb
	// HeapBigInt).
	unsigned := func(v Value) bool {
		_, ok := r.bigUint64Val(v)
		return ok
	}
	signed := func(v Value) bool {
		_, ok := r.bigInt64Val(v)
		return ok
	}
	kind := func(s *bigSeenMarks) []atomic.Uint32 { return s.heap }
	switch {
	case signed(a) && signed(b) && signed(v):
		kind = func(s *bigSeenMarks) []atomic.Uint32 { return s.bigs }
	case unsigned(a) && unsigned(b) && unsigned(v):
		kind = func(s *bigSeenMarks) []atomic.Uint32 { return s.wide }
	}
	regBigMark(c, pc, kind)
}

// regBigMark marks register pc of c in the marks kind picks of its bigSeen,
// made if it has none: register code may be shared by runtimes, which mark
// it alike.
func regBigMark(c *regCode, pc int, kind func(*bigSeenMarks) []atomic.Uint32) {
	if pc < 0 || pc >= len(c.rc.Code) {
		return
	}
	s := c.bigSeen.Load()
	if s == nil {
		n := (len(c.rc.Code) + 31) / 32
		s = &bigSeenMarks{bigs: make([]atomic.Uint32, n), wide: make([]atomic.Uint32, n), heap: make([]atomic.Uint32, n), recvs: make([]atomic.Uint32, n)}
		if !c.bigSeen.CompareAndSwap(nil, s) {
			s = c.bigSeen.Load()
		}
	}
	if w, bit := &kind(s)[pc>>5], uint32(1)<<(pc&31); w.Load()&bit == 0 {
		w.Or(bit)
	}
}

// regBigSeenAt reports what the register interpreter marked of the
// operator at register pc rpc of f's code (regBigOf), as regBigSeen.
func (f *jitRegFeedback) regBigSeenAt(rpc int) (big, wide, heap bool) {
	return regBigSeen(f.fb.cl, f.rc, rpc)
}

// regBigSeen reports what the register interpreter marked of the operator
// at register pc rpc of cl's register code, rc (regBigOf): whether it met
// BigInts, whether some from 0 to 2^64-1 past the int64 range, and whether
// one on the heap.
func regBigSeen(cl *closure, rc *bytecode.RegCode, rpc int) (big, wide, heap bool) {
	if cl == nil || cl.reg == nil || cl.reg.rc != rc || rpc < 0 {
		return false, false, false
	}
	s := cl.reg.bigSeen.Load()
	if s == nil || rpc>>5 >= len(s.bigs) {
		return false, false, false
	}
	bit := uint32(1) << (rpc & 31)
	heap = s.heap[rpc>>5].Load()&bit != 0
	wide = s.wide[rpc>>5].Load()&bit != 0
	return heap || wide || s.bigs[rpc>>5].Load()&bit != 0, wide, heap
}

// BigInt is ssa.BigIntFeedback's: the operator of the program's
// instruction pc met BigInts at an exit of code compiled before
// (jitRegBigIntSeen).
func (f *jitRegFeedback) BigInt(pc int) bool {
	return f.native().bigInt(pc)
}

// BigIntWide is ssa.BigIntFeedback's: the operator of the program's
// instruction pc met BigInts from 0 to 2^64-1, some past the int64 range.
func (f *jitRegFeedback) BigIntWide(pc int) bool {
	return f.native().bigIntWide(pc)
}

// BigIntFailed is ssa.BigIntFeedback's: a guard of the operator of the
// program's instruction pc failed in code compiled before.
func (f *jitRegFeedback) BigIntFailed(pc int) bool {
	return f.native().bigIntFailed(pc)
}

// jitRegBigIntSeen learns, of e's code, f's register code run in the window
// at wb, at the instruction site of its program, whose guard failed or
// which is generic: what its operands met, learned at its register pc in
// what f's function's register code learned.
func (r *Runtime) jitRegBigIntSeen(f *frame, e *jitRegEntry, wb, site int) bool {
	p := e.p
	if site < 0 || p == nil || site >= len(p.Code) || site >= len(p.Origin) {
		return false
	}
	l := r.jitRegLearnedFor(f, e)
	ok := r.jitBigIntNote(l, int32(p.Origin[site]), p.Code[site], func(o ir.Operand) (Value, bool) { return r.jitRegOperand(e.rc, p, wb, site, o) })
	// A compile due again (its reopt), the code's entry word with it.
	r.jit.jitBridgeWordOf(l)
	return ok
}

// jitRegBigIntExit learns, of e's code, at a host exit at site, an operator
// with no native form for BigInts, generic, that met two. It reports
// whether the site learned them, the code to be compiled again.
func (r *Runtime) jitRegBigIntExit(f *frame, e *jitRegEntry, wb, site int) bool {
	p := e.p
	if site < 0 || p == nil || site >= len(p.Code) || site >= len(p.Origin) {
		return false
	}
	in := p.Code[site]
	right := in.Right
	switch {
	case in.Op == ir.Binary:
		switch in.Operator {
		case ir.Sub, ir.Mul, ir.Div, ir.Mod, ir.Pow, ir.BitAnd, ir.BitOr, ir.BitXor, ir.Shl, ir.Shr:
		default:
			return false
		}
	case in.Op == ir.Unary && (in.Operator == ir.Neg || in.Operator == ir.BitNot):
		right = in.Left
	default:
		return false
	}
	l := r.jitRegLearnedFor(f, e)
	key := int32(p.Origin[site])
	if in.Left.Slot < 0 || right.Slot < 0 {
		return false
	}
	a, aok := r.jitRegOperand(e.rc, p, wb, site, in.Left)
	b, bok := r.jitRegOperand(e.rc, p, wb, site, right)
	if !jitBothBig(a, aok, b, bok) ||
		!jitHintHas(l.failed, key, &l.hintSteps) || jitHintHas(l.bigints, key, &l.hintSteps) {
		return false
	}
	r.jitBigIntNote(l, key, in, func(o ir.Operand) (Value, bool) { return r.jitRegOperand(e.rc, p, wb, site, o) })
	r.jit.jitBridgeWordOf(l)
	return jitHintHas(l.bigints, key, &l.hintSteps)
}

// jitRegOperand is operand o of p's instruction site, the register code rc
// run in the window at wb, as an exit left it, and whether that is known: a
// register's value, in the window; a constant's; the captured variable that a
// comparison reads (jle_upval), from its cell. The program has the last in a
// scratch slot, which no exit writes back: what else such a slot held -- the
// property or the element that o.k += v adds to -- is not known.
func (r *Runtime) jitRegOperand(rc *bytecode.RegCode, p *ir.Program, wb, site int, o ir.Operand) (Value, bool) {
	switch {
	case o.Slot < 0:
		if o.Literal.Kind == ir.String {
			return Str(emptyString), true
		}
		return Undefined, true
	case o.Slot < p.Regs && wb+o.Slot < len(r.stack):
		return r.stack[wb+o.Slot], true
	}
	w := rc.Code[p.Origin[site]]
	if regJumpCmp[w.Op()].upval {
		return r.regCompareRight(w, r.stack[wb:], r.stack[wb].Object())
	}
	if verifyWindows {
		switch w.Op() {
		case bytecode.RAddProp, bytecode.RAddPropI, bytecode.RAddIndex, bytecode.RAddIndexK, bytecode.RAddIndexI:
		default:
			panic(fmt.Sprintf("vm: %v left at an operand in a scratch slot, which no exit writes back: nothing is learned of it (jitRegOperand)", w.Op()))
		}
	}
	return Undefined, false
}

// jitBothBig reports whether an operator's operands a and b, each known or
// not, are to be taken for two BigInts: where one is known to be one the other
// is, since nothing else but a string can be added to it, and a comparison's
// are both known.
func jitBothBig(a Value, aok bool, b Value, bok bool) bool {
	return (a.IsBigInt() || !aok) && (b.IsBigInt() || !bok) && (aok || bok)
}

// bigRelease gives back a's and b's blocks, those of a and b that flags
// marks as fresh (treeFreshA, treeFreshB) -- each a result of arithmetic
// that an operator of two BigInts has just taken, and
// nothing else has seen -- and old's, the value of the local v is about
// to be stored to, where flags says the local holds its values alone
// (treeOwnRes) and old is one such a store kept (heap.BigSole), for
// bigInPlace to make another result in, but for one that is v, the
// operator's result; and marks v as its local's alone. All of it rests on
// an operator of BigInts never returning an operand itself, even one its
// result equals -- x + 0n, x << 0n and x % a larger one are BigInts of
// their own -- since whatever else holds the operand would see its digits
// change (TestBigOperatorsMakeTheirOwn). A call may return its argument, as
// BigInt.asIntN does: no mark says a call's result is held by nothing
// else. A 32-bit machine's
// BigInts have no room in their header for their room, and are not given
// back.
func (r *Runtime) bigRelease(v, a, b, old Value, flags int) {
	if bits.UintSize != 64 {
		return
	}
	if flags&treeFreshA != 0 && a.isHeapBig() && a != v {
		r.bigGive(heap.Ref(a.heapBigInt()))
	}
	if flags&treeFreshB != 0 && b.isHeapBig() && b != v && b != a {
		r.bigGive(heap.Ref(b.heapBigInt()))
	}
	if flags&treeOwnRes != 0 {
		if old.isHeapBig() && old != v && r.heap.HeapBigIntSole(heap.Ref(old.heapBigInt())) &&
			(flags&treeFreshA == 0 || old != a) && (flags&treeFreshB == 0 || old != b) {
			r.bigGive(heap.Ref(old.heapBigInt()))
		}
		if v.isHeapBig() {
			r.heap.SetHeapBigIntSole(heap.Ref(v.heapBigInt()), true)
		}
	}
}

// regColdWrapJIT is what regColdWrap's wrapped operator does for the JIT,
// out of line, so that a build with the JIT has the operator as a build
// without it does but for a test and this call, which a runtime without the
// JIT never makes: the call it
// passed over, cw of the function fd, its site's cache filled as the call
// would fill it -- made here where no call has made it (regCallSlow) -- for
// the JIT, which makes the call natively (jitRegFeedback's Intrinsic), and
// the operator's mark (regBigOf).
//
//go:noinline
func (r *Runtime) regColdWrapJIT(cl *closure, c *regCode, k *regKept, cw bytecode.RInstr, fo Object, fd *funcData, op bytecode.Op, a, b Value) {
	if cl.regCalls == nil && c.rc.CallSites > 0 {
		cl.regCalls = r.newRegCallsCounted(cl.closureCode, c.rc.CallSites)
	}
	if !cl.regCallsYoung {
		r.regCallsHold(cl.closureCode)
	}
	regCallSiteNative(cl, cw, fo, fd, r.Realm)
	if !isBitwise(op) {
		// The operator's mark: in the int64 range, or another.
		v := Undefined
		if x, ok := r.bigInt64Val(a); ok {
			if y, ok := r.bigInt64Val(b); ok {
				if _, ok := int64Arith(op, x, y); ok {
					v = shortBigConst(0)
				}
			}
		}
		r.regBigOf(c, k.pc-2, a, b, v)
	}
}

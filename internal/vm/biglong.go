package vm

import (
	"context"

	"github.com/go-quickjs/go-quickjs/internal/bignum"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// Long BigInt operations: a product, a quotient, a conversion to or from a
// string of operands of bignum.Long words or more, which can take seconds
// in one call, are made by bignum's checked entry points, which ask
// bigInterrupt at intervals of their work whether the host has stopped the
// script -- its context ended, its abort, the memory limit -- and stop if
// it has, as V8 stops its BigInt library's long operations. A shorter one
// is made as it was, nothing asked.

// bigCheck is what a long operation asks: bigInterrupt where the host can
// stop the script, nil where nothing can.
func (r *Runtime) bigCheck() func() error {
	if !r.bigStoppable() {
		return nil
	}
	return r.bigInterrupt
}

// bigStoppable reports whether the host can stop a long operation: a
// context that can end, an abort, a memory limit.
//
// It asks for the kept Done() by a call (givenContext) rather than read it
// (ctxDone), as bigInterrupt does, on purpose: with ctxDone here
// jitBigLeafMake, which has this inlined twice, comes out as other code,
// and 256-bit BigInt arithmetic then runs 12 to 16% slower on a Zen 2 once
// other code has run before it in the process, in as many instructions.
// Time it there, after another test, before changing this.
func (r *Runtime) bigStoppable() bool {
	return r.abort != nil || r.ctx != nil && r.ctx.Done() != nil || r.meter != nil // noscript: a givenContext's
}

// bigInterrupt is checkInterruptNow without the debugger's turn, which may
// run script, and so other BigInt operations over the runtime's scratch,
// in the middle of one: why the host has stopped the script, or nil.
func (r *Runtime) bigInterrupt() error {
	if r.stopped != nil {
		return r.stopped
	}
	if r.abort != nil {
		select {
		case <-r.abort:
			return r.stop(context.Canceled)
		default:
		}
	}
	if r.ctxDone != nil {
		if err := r.ctxEnded(); err != nil {
			return r.stop(err)
		}
	}
	if r.meter != nil {
		return r.checkMemory()
	}
	return nil
}

// bigWalkWords is how many words of a BigInt an operation goes over, in some
// microseconds, for it to ask by itself whether the host has stopped the script
// (bigWalked).
const bigWalkWords = 1 << 12

// bigWalked is bigInterrupt after an operation that went over n words once and may
// have made nothing: a loop of such asks only every backEdgeCheckInterval turns,
// which for a number of 16 million words is seconds, and allocates too little to
// bring a collection's check.
func (r *Runtime) bigWalked(n int) error {
	if n < bigWalkWords || !r.bigStoppable() {
		return nil
	}
	return r.bigInterrupt()
}

// bigMulLong is bigOp's product of x and y, together bignum.Long words or
// more, into blk's z, a square for sq.
func (r *Runtime) bigMulLong(blk BigInt, z []uint, neg bool, x, y []uint, sq bool) (Value, error) {
	var err error
	if sq {
		z, err = bignum.SqrChecked(z, x, r.bigCheck())
	} else {
		z, err = bignum.MulChecked(z, x, y, r.bigCheck())
	}
	if err != nil {
		return Undefined, err
	}
	return r.bigDone(blk, neg, z), nil
}

// bigDivLong is bigOp's quotient or remainder, op's, of x, of bignum.Long
// words or more, by y, not zero.
func (r *Runtime) bigDivLong(op bytecode.Op, an bool, x []uint, bn bool, y []uint) (Value, error) {
	if op == bytecode.OpDiv {
		q, _, err := bignum.DivModChecked(r.bigRoom(bignum.QuoRoom(len(x), len(y))), nil, x, y, r.bigCheck())
		if err != nil {
			return Undefined, err
		}
		return r.bigOfKept(an != bn, q), nil
	}
	_, rem, err := bignum.DivModChecked(nil, r.bigRoom(len(y)), x, y, r.bigCheck())
	if err != nil {
		return Undefined, err
	}
	return r.bigOfKept(an, rem), r.bigWalked(len(x))
}

// bigPowLong is bigPow's squarings and products of a power of
// bignum.Long words or more, acc and sq its factors so far, t its scratch
// and e what is left of its exponent.
func (r *Runtime) bigPowLong(neg bool, acc, sq, t []uint, e uint64) (Value, error) {
	check := r.bigCheck()
	for {
		if e&1 != 0 {
			p, err := bignum.MulChecked(t[:len(acc)+len(sq)], acc, sq, check)
			if err != nil {
				return Undefined, err
			}
			acc = append(acc[:0], p...)
		}
		if e >>= 1; e == 0 {
			break
		}
		p, err := bignum.SqrChecked(t[:2*len(sq)], sq, check)
		if err != nil {
			return Undefined, err
		}
		sq = append(sq[:0], p...)
	}
	return r.bigOf(neg, acc), nil
}

// bigLong reports whether v is a BigInt of bignum.Long words or more.
func (r *Runtime) bigLong(v Value) bool {
	if !v.isHeapBig() {
		return false
	}
	_, x := r.heapParts(v)
	return len(x) >= bignum.Long
}

// bigStringOf is bigString, a long BigInt's digits written by bignum's
// checked conversion.
func (r *Runtime) bigStringOf(v Value, base int) (String, error) {
	if !r.bigLong(v) {
		return r.bigString(v, base), nil
	}
	neg, x := r.heapParts(v)
	b, err := bignum.AppendChecked(nil, neg, x, base, r.bigCheck())
	if err != nil {
		return 0, err
	}
	return r.asciiString(b), nil
}

// stringToBigInt is StringToBigInt, a long string's digits read by
// bignum's checked conversion.
func (r *Runtime) stringToBigInt(s string) (Value, bool, error) {
	if len(s) < bignum.Long {
		return r.stringToBigIntValChecked(s, nil)
	}
	return r.stringToBigIntValChecked(s, r.bigCheck())
}

// strToBigInt is stringToBigInt of a string, whose text is read where it lies
// but for a long one's, during whose conversion the host may be asked.
func (r *Runtime) strToBigInt(s String) (Value, bool, error) {
	if r.strByteLen(s) < bignum.Long {
		return r.stringToBigInt(r.strFlatView(s))
	}
	return r.stringToBigInt(r.strGo(s))
}

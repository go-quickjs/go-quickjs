//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math/bits"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bignum"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

const bigWordSize = unsafe.Sizeof(uint(0))

// A BigInt's sum, difference, product, quotient or remainder that native
// code has Go make (ssa.CallSite's Big) is made first by jitBigLeaf, in
// fewer steps than Go's call of it: the leaf decodes the call itself, makes
// a sum, a difference or a product of a word or two each in registers
// (jitLeafPair), one of a few words itself, its result in a block given back
// (bigFreeList), the value before's (jitLeafOwn), or a new one, and the rest
// as bigOp does, then gives back what of its operands the
// call says, as bigRelease does -- what the interpreter's operator does,
// without the calls a call of Go from native code makes before it gets
// there (callGo, goCall, ExpandGoCall, jit.HostCall, jitHostCall,
// jitGoBig), which had cost more than the operator: as V8's code
// allocates a BigInt inline and adds its digits in a builtin of its own.
// What would throw or run anything it leaves to that call. Native code
// jumps to jitBigFast (jit_bigleaf_*.s), as it would to jit's callGo,
// which jitBigFast goes on to when the leaf does not make the operator.
//
// jitBigFast is, as callGo is, to the Go runtime a function the Go
// function that entered the code called -- native code touches neither
// the stack nor the link register -- so that the leaf is ordinary Go, as
// goCall is, which may grow the stack, be preempted and allocate; native
// code has saved what it keeps, as for any call of Go.

// jitBigFast is where native code jumps for such a call (abi.Encoding's
// BigFast), its context in the register jit's callGo takes it in: the
// leaf called, it goes on where Go's call would have, or to callGo.
func jitBigFast()

// jitBigFastAddr is jitBigFast's address.
func jitBigFastAddr() uintptr

// jitCallGoAddr is jit's callGo's address, where jitBigFast goes on.
var jitCallGoAddr = uintptr(jit.CallGo())

// jitBigLeafMul bounds the products the leaf makes schoolbook itself, of
// operands of at most this many words, or by one of two words at most:
// what bignum's rows, in assembly, cost more for, called as Go calls them
// -- a product of two of two words took 30 ns so. Past them it multiplies
// as bigOp does, by bignum's Mul or Sqr.
const jitBigLeafMul = 4

// jitLeafKaratsuba is the words of a product's shorter operand from which
// the leaf multiplies by bignum's Mul, Karatsuba's method: bignum's own
// threshold.
const jitLeafKaratsuba = 40

// jitBigLeaf makes the call of Go ctx's code is making (abi.Context's
// GoState) where it is a BigInt's operator it makes, returning where the
// code goes on (GoResume); 0 where it leaves it to Go's call, ctx as it
// found it. It keeps the call's account (abi.GoCallState's BigScore): a
// call it leaves costs some 20 ns more than Go's alone, one it makes some
// 30 ns less, and a call it leaves two of three times of it gives up
// (BigOff) -- one at a site that meets strings, or a quotient's by zero.
func jitBigLeaf(ctx *abi.Context) uintptr {
	if ctx.GoState == 0 {
		return 0
	}
	st := (*abi.GoCallState)(*(*unsafe.Pointer)(unsafe.Pointer(&ctx.GoState)))
	if resume := jitBigLeafMake(ctx, st); resume != 0 {
		st.BigScore = max(st.BigScore-jitLeafMade, 0)
		return resume
	}
	if st.BigScore++; st.BigScore >= jitLeafGiveUp {
		st.BigOff = true
	}
	return 0
}

// jitLeafMade is what a call the leaf makes takes off its account, each
// it leaves adding one, and jitLeafGiveUp the account at which it gives
// the call up.
const (
	jitLeafMade   = 2
	jitLeafGiveUp = 64
)

// jitLeafOwn returns the recycled engine-heap Ref of the value the call's
// result is stored over (abi.Context's GoArgs[2]), where the call gives it
// back (ssa.ReleaseOld), nothing else has seen it (HeapBigIntSole) and it is
// no operand of the call.
func jitLeafOwn(r *Runtime, ctx *abi.Context, op uint64, a, b Value) heap.Ref {
	if bits.UintSize != 64 || uint8(op>>abi.GoOpKindShift)&ssa.ReleaseOld == 0 {
		return heap.RefNull
	}
	old := jitGoArg(ctx, 2)
	if !old.isHeapBig() || old == a || old == b {
		return heap.RefNull
	}
	ref := heap.Ref(old.heapBigInt())
	if r.bigObj(ref).Aux16&heap.BigSole == 0 {
		return heap.RefNull
	}
	return ref
}

// jitLeafAlloc returns a block of capacity n, for the result of the call ctx's
// code is making: one given back (bigFreeList), as nearly all are, or what
// jitLeafRoom finds. An operator takes some hundred instructions with it, so it
// reads the lists itself, and is inlined.
func jitLeafAlloc(r *Runtime, n uintptr) heap.Ref {
	if f := r.bigFree; f != nil && n-1 < bigFreeClasses {
		if c := f.count[n-1] - 1; c < bigFreeDepth {
			f.count[n-1] = c
			return f.refs[n-1][c]
		}
	}
	return heap.RefNull
}

// jitLeafRoom is jitLeafAlloc's block where none was given back: that of the
// value before's (jitLeafOwn), if its capacity is n, or a new one (jitLeafNew).
//
//go:noinline
func jitLeafRoom(r *Runtime, ctx *abi.Context, op uint64, a, b Value, n uintptr) heap.Ref {
	if own := jitLeafOwn(r, ctx, op, a, b); own != heap.RefNull && r.bigObj(own).Pad == uint64(n) {
		return own
	}
	return jitLeafNew(r, n)
}

// jitLeafRelease is jitBigRelease of a call the leaf made, whose operation
// op asks some release: v of a and b is made, blk its block, or none.
func jitLeafRelease(r *Runtime, ctx *abi.Context, op uint64, blk heap.Ref, a, b Value) {
	f := r.bigFree
	if f == nil {
		f = new(bigFreeList)
		r.bigFree = f
	}
	rel := uint8(op >> abi.GoOpKindShift)
	freshA, freshB := rel&ssa.ReleaseLeft != 0, rel&ssa.ReleaseRight != 0
	if ref := heap.Ref(a.heapBigInt()); freshA && a.isHeapBig() && ref != blk {
		jitLeafGive(r, f, ref)
	}
	if ref := heap.Ref(b.heapBigInt()); freshB && b.isHeapBig() && ref != blk && b != a {
		jitLeafGive(r, f, ref)
	}
	if rel&ssa.ReleaseOld != 0 {
		old := jitGoArg(ctx, 2)
		if ref := heap.Ref(old.heapBigInt()); old.isHeapBig() && ref != blk && (!freshA || old != a) && (!freshB || old != b) &&
			r.bigObj(ref).Aux16&heap.BigSole != 0 {
			jitLeafGive(r, f, ref)
		}
		if blk != heap.RefNull {
			r.bigObj(blk).Aux16 |= heap.BigSole
		}
	}
}

// jitLeafGive is bigGive to f, r's list, small enough to be inlined.
func jitLeafGive(r *Runtime, f *bigFreeList, ref heap.Ref) {
	b := r.bigObj(ref)
	if k := b.Pad - 1; bits.UintSize == 64 && k < bigFreeClasses {
		if c := f.count[k]; c < bigFreeDepth {
			b.Aux16 &^= heap.BigSole
			f.refs[k][c], f.count[k] = ref, c+1
		}
	}
}

// jitBigLeafMake is jitBigLeaf's operator, of the call st describes. Division
// and long products are functions of their own (jitLeafDivide,
// jitLeafMulLong): with them in it, the function is near two pages of 4 KB
// long, and the lines a loop runs lie at the same offsets of both, where they
// compete for the processor's decoded instructions. Time bigint256_arith
// before changing what is in it (bigStoppable).
func jitBigLeafMake(ctx *abi.Context, st *abi.GoCallState) uintptr {
	r := (*Runtime)(ctx.Host)
	if r == nil || r.meter != nil || r.jit == nil || st.Keep == abi.NoKeep || len(st.Args) != 0 {
		return 0
	}
	op := st.Op
	sub, mul, div, mod := false, false, false, false
	switch ssa.GoOp(op & 0xff) {
	case ssa.GoAdd, ssa.GoAppend:
	case ssa.GoArith:
		switch ir.Operator(op >> abi.GoOpIndexShift) {
		case ir.Add:
		case ir.Sub:
			sub = true
		case ir.Mul:
			mul = true
		case ir.Div:
			div = true
		case ir.Mod:
			mod = true
		default:
			return 0
		}
	default:
		return 0
	}
	a := jitGoArg(ctx, 0)
	b := jitGoArg(ctx, 1)
	// At least one operand must have a block. Decode its header here,
	// leaving only a short operand to unpack into a scratch word.
	var an, bn bool
	var x, y unsafe.Pointer
	var lx, ly uintptr
	var scratch uint
	if a.isHeapBig() {
		an, x, lx = jitLeafHeapParts(r, a)
	} else if !a.isShortBig() {
		return 0
	} else if b.isHeapBig() {
		an, x, lx = jitLeafShortParts(a, &scratch)
	} else if b.isShortBig() && !div && !mod {
		return jitLeafPair(ctx, st, sub, mul)
	} else {
		return 0
	}
	if b.isHeapBig() {
		bn, y, ly = jitLeafHeapParts(r, b)
	} else if b.isShortBig() {
		bn, y, ly = jitLeafShortParts(b, &scratch)
	} else {
		return 0
	}
	if limit := uintptr(maxBigIntBits / bits.UintSize); mul && lx+ly > limit || !mul && max(lx, ly) >= limit {
		// A result that may pass maxBigIntBits: Go's call, which throws.
		return 0
	}
	var blk heap.Ref
	var z unsafe.Pointer
	var v Value
	var n, length uintptr
	var neg bool
	if div || mod {
		if ly == 0 || lx >= bignum.Long && r.bigStoppable() {
			// By zero, which throws, or a long quotient the host can
			// stop, which throws too: Go's call, bigOp's.
			return 0
		}
		v = jitLeafDivide(ctx, op, r, x, lx, y, ly, an, an != bn, div)
		goto made
	}
	if mul {
		if lx < ly {
			x, lx, y, ly = y, ly, x, lx
		}
		if ly == 0 {
			// A product by zero.
			v = shortBigConst(0)
			goto made
		}
		n = lx + ly
		if n == 2 && ly == 1 && uint8(op>>abi.GoOpKindShift) == 0 {
			// Of a word each, nothing given back.
			return jitLeafPair(ctx, st, false, true)
		}
		if n >= bignum.Long && r.bigStoppable() {
			// A long product the host can stop, which throws: Go's
			// call, bigOp's.
			return 0
		}
		if blk = jitLeafAlloc(r, n); blk == heap.RefNull {
			blk = jitLeafRoom(r, ctx, op, a, b, n)
		}
		z = r.bigObj(blk).Words()
		length, neg = n, an != bn
		if ly > 2 && lx > jitBigLeafMul {
			length = jitLeafMulLong(z, x, lx, y, ly, a == b)
		} else {
			if lx == 2 && ly == 2 {
				bigMulPair((*[4]uint)(z), (*[2]uint)(x), (*[2]uint)(y))
			} else {
				jitLeafMul(z, x, lx, y, ly)
			}
			if jitLeafWord(z, n-1) == 0 {
				length--
			}
		}
	} else {
		if lx <= 2 && ly <= 2 && uint8(op>>abi.GoOpKindShift) == 0 {
			// Of two words each at most, nothing given back.
			if resume := jitLeafPair(ctx, st, sub, false); resume != 0 {
				return resume
			}
		}
		if sub {
			bn = !bn
		}
		if lx < ly {
			x, lx, an, y, ly, bn = y, ly, bn, x, lx, an
		}
		n = lx + 1
		if an == bn {
			if blk = jitLeafAlloc(r, n); blk == heap.RefNull {
				blk = jitLeafRoom(r, ctx, op, a, b, n)
			}
			z = r.bigObj(blk).Words()
			c := jitLeafAdd(z, x, lx, y, ly)
			*(*uint)(unsafe.Add(z, lx*bigWordSize)) = c
			length, neg = lx+uintptr(c), an
		} else {
			// Of opposite signs: the larger magnitude's sign, the
			// difference.
			if lx == ly {
				switch jitLeafCmp(x, y, lx) {
				case 0:
					// Zero, held in its value.
					return 0
				case -1:
					x, an, y = y, bn, x
				}
			}
			if blk = jitLeafAlloc(r, n); blk == heap.RefNull {
				// Not the value before's: a difference may shrink, and give
				// its block back.
				blk = jitLeafNew(r, n)
			}
			z = r.bigObj(blk).Words()
			jitLeafSub(z, x, lx, y, ly)
			length, neg = lx, an
			for length > 0 && jitLeafWord(z, length-1) == 0 {
				length--
			}
			if length <= 64/bits.UintSize {
				// Held in its value when it fits in a 50-bit ShortBigInt.
				w := uint64(0)
				if length == 1 {
					w = uint64(jitLeafWord(z, 0))
				}
				if sv, ok := tryShortBigMag(neg, w); ok {
					r.heap.FinishHeapBigIntUint(blk, false, 0)
					r.bigGive(blk)
					blk, v = heap.RefNull, sv
					goto made
				}
			}
		}
	}
	{
		o := r.bigObj(blk)
		o.Aux16, o.Aux32 = 0, uint32(length)
		if neg && length != 0 {
			o.Aux16 = heap.BigNeg
		}
	}
	v = heapBig(BigInt(blk))
made:
	ctx.GoOp, ctx.GoKeep, ctx.GoState, ctx.GoStatus = op, st.Keep, 0, 0
	if uint8(op>>abi.GoOpKindShift) != 0 {
		blk = heap.RefNull
		if v.isHeapBig() {
			blk = heap.Ref(v.heapBigInt())
		}
		jitLeafRelease(r, ctx, op, blk, a, b)
	}
	*jitKeepWord(ctx, st.Keep) = v
	r.jit.bigLeafs++
	return ctx.GoResume
}

// jitLeafPair makes, for jitBigLeafMake, the call st describes of two
// BigInts of at most two words each, in registers: their sum, their
// difference (sub), or the product (mul) of two of one word. A result below
// 2^49 is held in its value, another in a new BigInt of just its words. A
// loop's sum past the int64 range, the common such operator, is of a value
// and a BigInt of two words or of two values: made here it takes no block
// of three words, for a carry it does not have. 0 where the result has
// more than two words, or a product's operand two. Of the call's release it
// does only what two values may ask: the mark of a block the code holds
// alone (ssa.ReleaseOld). It is a function of its own for its many live
// words, which would spill what larger operators keep in registers.
//
//go:noinline
func jitLeafPair(ctx *abi.Context, st *abi.GoCallState, sub, mul bool) uintptr {
	r := (*Runtime)(ctx.Host)
	an, a0, a1 := jitLeafPairOf(r, jitGoArg(ctx, 0))
	bn, b0, b1 := jitLeafPairOf(r, jitGoArg(ctx, 1))
	bn = bn != sub
	var lo, hi, c uint64
	switch {
	case mul:
		if a1|b1 != 0 {
			return 0
		}
		an = an != bn
		hi, lo = bits.Mul64(a0, b0)
	case an == bn:
		lo, c = bits.Add64(a0, b0, 0)
		if hi, c = bits.Add64(a1, b1, c); c != 0 {
			return 0
		}
	default:
		// The larger magnitude's sign, the difference.
		lo, c = bits.Sub64(a0, b0, 0)
		if hi, c = bits.Sub64(a1, b1, c); c != 0 {
			an = !an
			lo, c = bits.Sub64(0, lo, 0)
			hi, _ = bits.Sub64(0, hi, c)
		}
	}
	an = an && lo|hi != 0
	var v Value
	short := false
	if hi == 0 {
		v, short = tryShortBigMag(an, lo)
	}
	if !short {
		n := uintptr(1)
		if hi != 0 {
			n = 2
		}
		blk := jitLeafNew(r, n)
		z := r.bigObj(blk).Words()
		*(*uint64)(z) = lo
		if n == 2 {
			*(*uint64)(unsafe.Add(z, bigWordSize)) = hi
		}
		r.heap.FinishHeapBigIntUint(blk, an, int(n))
		if uint8(st.Op>>abi.GoOpKindShift)&ssa.ReleaseOld != 0 {
			r.heap.SetHeapBigIntSole(blk, true)
		}
		v = heapBig(BigInt(blk))
	}
	*jitKeepWord(ctx, st.Keep) = v
	ctx.GoOp, ctx.GoKeep, ctx.GoState, ctx.GoStatus = st.Op, st.Keep, 0, 0
	r.jit.bigLeafs++
	return ctx.GoResume
}

// jitLeafDivide is, for jitBigLeafMake, the quotient (div) or the remainder of
// two BigInts of x's lx words and y's ly, at least one. It divides by
// bignum.DivMod, as bigOp does: the
// quotient, truncated, has the sign neg, the remainder the dividend's, xneg, in
// a block of its own length (bigOfKept) given back, the value before's, or a
// new one. A function of its own, as jitLeafMulLong is, for the size of
// jitBigLeafMake (there).
//
//go:noinline
func jitLeafDivide(ctx *abi.Context, op uint64, r *Runtime, x unsafe.Pointer, lx uintptr, y unsafe.Pointer, ly uintptr, xneg, neg, div bool) Value {
	xs, ys := unsafe.Slice((*uint)(x), lx), unsafe.Slice((*uint)(y), ly)
	var mag []uint
	if div {
		mag, _ = bignum.DivMod(r.bigRoom(bignum.QuoRoom(len(xs), len(ys))), nil, xs, ys)
	} else {
		_, mag = bignum.DivMod(nil, r.bigRoom(len(ys)), xs, ys)
		neg = xneg
	}
	return jitLeafPlace(ctx, op, jitGoArg(ctx, 0), jitGoArg(ctx, 1), r, neg, mag)
}

// jitLeafMulLong writes, for jitBigLeafMake, x*y to z's lx+ly words, of
// operands past those jitLeafMul multiplies, lx at least ly, and returns the
// product's length. same says that they are one BigInt.
//
//go:noinline
func jitLeafMulLong(z, x unsafe.Pointer, lx uintptr, y unsafe.Pointer, ly uintptr, same bool) uintptr {
	n := lx + ly
	zs, xs, ys := unsafe.Slice((*uint)(z), n), unsafe.Slice((*uint)(x), lx), unsafe.Slice((*uint)(y), ly)
	if ly >= jitLeafKaratsuba {
		// By bignum's Mul or Sqr, as bigOp multiplies: Karatsuba's.
		if same {
			zs = bignum.Sqr(zs, xs)
		} else {
			zs = bignum.Mul(zs, xs, ys)
		}
		return uintptr(len(zs))
	}
	// A row a word of y, by bignum's kernels, as its schoolbook multiplies.
	zs[lx] = bignum.MulRow(zs[:lx], xs, ys[0])
	clear(zs[lx+1:])
	for j := 1; j < len(ys); j++ {
		if d := ys[j]; d != 0 {
			zs[int(lx)+j] = bignum.MulAddRow(zs[j:j+int(lx)], xs, d)
		}
	}
	if zs[n-1] == 0 {
		n--
	}
	return n
}

// jitLeafPairOf is the sign and the words of v, a BigInt of two at most.
func jitLeafPairOf(r *Runtime, v Value) (neg bool, lo, hi uint64) {
	if v.isHeapBig() {
		neg, words := r.heap.HeapBigIntUintParts(heap.Ref(v.heapBigInt()))
		if len(words) > 1 {
			hi = uint64(words[1])
		}
		return neg, uint64(words[0]), hi
	}
	neg, lo = v.shortBigParts()
	return neg, lo, 0
}

func jitLeafHeapParts(r *Runtime, v Value) (bool, unsafe.Pointer, uintptr) {
	b := r.bigObj(heap.Ref(v.heapBigInt()))
	return b.Aux16&heap.BigNeg != 0, b.Words(), uintptr(b.Aux32)
}

func jitLeafShortParts(v Value, w *uint) (bool, unsafe.Pointer, uintptr) {
	neg, mag := v.shortBigParts()
	*w = uint(mag)
	return neg, unsafe.Pointer(w), uintptr(min(mag, 1))
}

// jitLeafWord is the i'th word at p.
func jitLeafWord(p unsafe.Pointer, i uintptr) uint {
	return *(*uint)(unsafe.Add(p, i*bigWordSize))
}

// jitLeafPlace is a quotient's or a remainder's value, of sign neg and
// magnitude mag, in scratch: held in its value where it fits; otherwise
// placed in a recycled or newly allocated engine-heap HeapBigInt.
func jitLeafPlace(ctx *abi.Context, op uint64, a, b Value, r *Runtime, neg bool, mag []uint) Value {
	if len(mag) <= 64/bits.UintSize {
		var u uint64
		for i, w := range mag {
			u |= uint64(w) << (i * bits.UintSize)
		}
		if v, ok := tryShortBigMag(neg, u); ok {
			return v
		}
	}
	n := uintptr(len(mag))
	blk := jitLeafAlloc(r, n)
	if blk == heap.RefNull {
		blk = jitLeafRoom(r, ctx, op, a, b, n)
	}
	copy(unsafe.Slice((*uint)(r.bigObj(blk).Words()), n), mag)
	r.heap.FinishHeapBigIntUint(blk, neg, int(n))
	return heapBig(BigInt(blk))
}

// jitLeafNew is a new block of room for n words, where none was given
// back: what bigInPlace would allocate, counted (jitState's bigLeafNew).
func jitLeafNew(r *Runtime, n uintptr) heap.Ref {
	r.jit.bigLeafNew++
	ref, _, err := r.heap.AllocHeapBigIntCap(int(n))
	if err != nil {
		panic(err)
	}
	return ref
}

// jitLeafAdd writes the low lx words of x+y and returns the carry.
// lx is at least ly, and z has room for lx+1 words, including the
// carry that AddTwoWord may already have written.
func jitLeafAdd(z, x unsafe.Pointer, lx uintptr, y unsafe.Pointer, ly uintptr) uint {
	var c uint
	if lx == 2 && ly == 1 {
		words := bignum.AddTwoWord((*[3]uint)(z)[:], (*[2]uint)(x)[:], jitLeafWord(y, 0))
		return uint(len(words) - 2)
	}
	i := uintptr(0)
	for ; i+4 <= ly; i += 4 {
		off := i * bigWordSize
		c = bignum.AddFour((*[4]uint)(unsafe.Add(z, off)), (*[4]uint)(unsafe.Add(x, off)), (*[4]uint)(unsafe.Add(y, off)), c)
	}
	for ; i < ly; i++ {
		*(*uint)(unsafe.Add(z, i*bigWordSize)), c = bits.Add(jitLeafWord(x, i), jitLeafWord(y, i), c)
	}
	for ; i < lx; i++ {
		*(*uint)(unsafe.Add(z, i*bigWordSize)), c = bits.Add(jitLeafWord(x, i), 0, c)
	}
	return c
}

// jitLeafSub writes x-y, of lx and ly words, x at least y, to z's lx words.
func jitLeafSub(z, x unsafe.Pointer, lx uintptr, y unsafe.Pointer, ly uintptr) {
	var b uint
	i := uintptr(0)
	for ; i < ly; i++ {
		*(*uint)(unsafe.Add(z, i*bigWordSize)), b = bits.Sub(jitLeafWord(x, i), jitLeafWord(y, i), b)
	}
	for ; i < lx; i++ {
		*(*uint)(unsafe.Add(z, i*bigWordSize)), b = bits.Sub(jitLeafWord(x, i), 0, b)
	}
}

// jitLeafCmp compares x and y, of n words each: -1, 0 or 1.
func jitLeafCmp(x, y unsafe.Pointer, n uintptr) int {
	for i := n; i > 0; i-- {
		if a, b := jitLeafWord(x, i-1), jitLeafWord(y, i-1); a != b {
			if a < b {
				return -1
			}
			return 1
		}
	}
	return 0
}

// jitLeafMul writes x*y, of lx and ly words, lx at least ly, to z's lx+ly
// words, schoolbook, a row a word of y.
func jitLeafMul(z, x unsafe.Pointer, lx uintptr, y unsafe.Pointer, ly uintptr) {
	for j := uintptr(0); j < ly; j++ {
		d := jitLeafWord(y, j)
		var c uint
		for i := uintptr(0); i < lx; i++ {
			hi, lo := bits.Mul(jitLeafWord(x, i), d)
			at := unsafe.Add(z, (i+j)*bigWordSize)
			var k uint
			if j > 0 {
				lo, k = bits.Add(lo, *(*uint)(at), 0)
				hi += k
			}
			lo, k = bits.Add(lo, c, 0)
			*(*uint)(at), c = lo, hi+k
		}
		*(*uint)(unsafe.Add(z, (j+lx)*bigWordSize)) = c
	}
}

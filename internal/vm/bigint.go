package vm

import (
	"math"
	"math/bits"
	"strconv"

	"github.com/go-quickjs/go-quickjs/internal/bignum"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// BigInt arithmetic on the VM's values backed by Runtime.heap.
// Values in [-2^49, 2^49-1] are held inline as 50-bit ShortBigInts in Value.bits
// with zero allocation; larger values are KindHeapBigInt objects in r.heap.

type bigScratch [64 / bits.UintSize]uint

func (r *Runtime) shortBig(i int64) Value {
	if v, ok := tryShortBig(i); ok {
		return v
	}
	return heapBig(r.newBigInt(i))
}

func (r *Runtime) shortBigMag(neg bool, mag uint64) Value {
	if v, ok := tryShortBigMag(neg, mag); ok {
		return v
	}
	return r.bigWordMade(neg, mag)
}

// bigWordMade is a BigInt a value does not hold, of a magnitude of 64 bits.
func (r *Runtime) bigWordMade(neg bool, mag uint64) Value {
	if bits.UintSize != 64 {
		return r.bigWordsMade(neg, mag)
	}
	return heapBig(BigInt(r.heap.AllocHeapBigIntWord(neg, mag)))
}

func (r *Runtime) bigWordsMade(neg bool, mag uint64) Value {
	var buf bigScratch
	ref, err := r.heap.AllocHeapBigIntUint(neg, wordsOfUint64(mag, &buf))
	if err != nil {
		panic(err)
	}
	return heapBig(BigInt(ref))
}

// bigWord is the sign and the magnitude of v, a BigInt, on a 64-bit machine
// where it is of a word at most: one a value holds, or one of the heap's of
// one word. Programs that compute with 64-bit integers -- hashes, random
// numbers -- have as many of the second kind as of the first.
func (r *Runtime) bigWord(v Value) (neg bool, mag uint64, ok bool) {
	if v.isShortBig() {
		neg, mag = v.shortBigParts()
		return neg, mag, true
	}
	if v.heapBigInt() == 0 {
		return false, 0, true
	}
	b := r.heap.HeapBigInt(heap.Ref(v.heapBigInt()))
	return b.Aux16&heap.BigNeg != 0, b.Word(), b.Aux32 == 1
}

func (r *Runtime) bigParts(v Value, buf *bigScratch) (bool, []uint) {
	if !v.isShortBig() {
		return r.heapParts(v)
	}
	return shortParts(v, buf)
}

// heapParts is the sign and the magnitude of v, a BigInt of the heap's.
func (r *Runtime) heapParts(v Value) (bool, []uint) {
	if ref := heap.Ref(v.heapBigInt()); bits.UintSize == 64 && ref != heap.RefNull {
		b := r.bigObj(ref)
		return b.Aux16&heap.BigNeg != 0, bigWordsOf(b, int(b.Aux32))
	}
	return r.bigIntParts(v.heapBigInt())
}

// bigIsLong reports whether v, a BigInt, is of more than one word.
func (r *Runtime) bigIsLong(v Value) bool {
	return !v.isShortBig() && r.bigObj(heap.Ref(v.heapBigInt())).Aux32 > 1
}

// bigInt64Val reports whether v is a BigInt in the signed int64 range
// (either an inline 50-bit ShortBigInt or a single-limb HeapBigInt) and
// returns its signed 64-bit value.
func (r *Runtime) bigInt64Val(v Value) (int64, bool) {
	if v.isShortBig() {
		return v.int64Big(), true
	}
	if !v.isHeapBig() {
		return 0, false
	}
	if ref := heap.Ref(v.heapBigInt()); bits.UintSize == 64 && ref != heap.RefNull {
		// Of one word, as nearly all are that a script has beside those a
		// Value holds.
		if b := r.bigObj(ref); b.Aux32 == 1 {
			u, neg := *(*uint64)(b.Words()), b.Aux16&heap.BigNeg != 0
			if neg {
				return int64(-u), u <= 1<<63
			}
			return int64(u), u <= math.MaxInt64
		}
	}
	neg, mag := r.heapParts(v)
	if len(mag) == 0 {
		return 0, true
	}
	if len(mag) > 64/bits.UintSize {
		return 0, false
	}
	var u uint64
	for i, w := range mag {
		u |= uint64(w) << (i * bits.UintSize)
	}
	if !neg {
		if u <= math.MaxInt64 {
			return int64(u), true
		}
		return 0, false
	}
	if u <= 1<<63 {
		return int64(-u), true
	}
	return 0, false
}

// bigUint64Val reports whether v is a BigInt in [0, 2^64-1] (either a
// non-negative inline 50-bit ShortBigInt or a non-negative single-limb
// HeapBigInt) and returns its unsigned 64-bit magnitude.
func (r *Runtime) bigUint64Val(v Value) (uint64, bool) {
	if v.isShortBig() {
		neg, mag := v.shortBigParts()
		if neg && mag != 0 {
			return 0, false
		}
		return mag, true
	}
	if !v.isHeapBig() {
		return 0, false
	}
	neg, mag := r.heapParts(v)
	if len(mag) == 0 {
		return 0, true
	}
	if neg || len(mag) > 64/bits.UintSize {
		return 0, false
	}
	var u uint64
	for i, w := range mag {
		u |= uint64(w) << (i * bits.UintSize)
	}
	return u, true
}

func shortParts(v Value, buf *bigScratch) (bool, []uint) {
	neg, u := v.shortBigParts()
	return neg, wordsOfUint64(u, buf)
}

func wordsOfUint64(u uint64, buf *bigScratch) []uint {
	if bits.UintSize == 64 {
		buf[0] = uint(u)
	} else {
		buf[0], buf[len(buf)-1] = uint(u), uint(u>>32)
	}
	return bignum.Norm(buf[:])
}

func (r *Runtime) bigOf(neg bool, mag []uint) Value {
	if len(mag) <= 64/bits.UintSize {
		var u uint64
		for i, w := range mag {
			u |= uint64(w) << (i * bits.UintSize)
		}
		return r.shortBigMag(neg, u)
	}
	ref, err := r.heap.AllocHeapBigIntUint(neg, mag)
	if err != nil {
		panic(err)
	}
	return heapBig(BigInt(ref))
}

const (
	bigBlockFrom   = 64/bits.UintSize + 2
	bigFreeClasses = 64
	bigFreeDepth   = 4
)

// bigFreeList holds recycled engine-heap HeapBigInt Refs by uint-word capacity
// for in-place reuse by bigInPlace and jitBigLeaf. Cleared at every GC root
// trace so dead blocks are never retained or left dangling across collections.
type bigFreeList struct {
	count [bigFreeClasses]uint8
	refs  [bigFreeClasses][bigFreeDepth]heap.Ref
}

func (f *bigFreeList) clear() {
	clear(f.count[:])
	clear(f.refs[:])
}

// bigGiveable reports whether ref's room is one of the list's that bigInPlace
// asks for.
func (r *Runtime) bigGiveable(ref heap.Ref) bool {
	return bits.UintSize == 64 && r.bigObj(ref).Pad-bigBlockFrom <= bigFreeClasses-bigBlockFrom
}

// bigObj is where ref, a BigInt of the heap's, lies.
func (r *Runtime) bigObj(ref heap.Ref) *heap.HeapBigIntObj {
	return (*heap.HeapBigIntObj)(r.refs.Ptr(ref))
}

// bigWordsOf is the first n words of b, on a 64-bit machine.
func bigWordsOf(b *heap.HeapBigIntObj, n int) []uint {
	return (*[maxBigIntBits / 32]uint)(b.Words())[:n:n]
}

func (r *Runtime) bigGive(ref heap.Ref) {
	if bits.UintSize != 64 || ref == heap.RefNull {
		return
	}
	b := r.bigObj(ref)
	k := b.Pad - 1 // its room in words, less one
	if k >= bigFreeClasses {
		return
	}
	f := r.bigFree
	if f == nil {
		f = new(bigFreeList)
		r.bigFree = f
	}
	if c := f.count[k]; c < bigFreeDepth {
		b.Aux16 &^= heap.BigSole
		f.refs[k][c] = ref
		f.count[k] = c + 1
	}
}

// bigInPlace is room for a result of n words: a block of the heap's, which
// bigFinish makes the BigInt, or, for a result a value may hold, 0 and the
// runtime's own words.
func (r *Runtime) bigInPlace(n int) (BigInt, []uint) {
	if n < bigBlockFrom {
		return 0, r.bigRoom(n)
	}
	if f, k := r.bigFree, uint(n-1); bits.UintSize == 64 && f != nil && k < bigFreeClasses {
		if c := f.count[k] - 1; c < bigFreeDepth {
			f.count[k] = c
			ref := f.refs[k][c]
			return BigInt(ref), bigWordsOf(r.bigObj(ref), n)
		}
	}
	ref, dst, err := r.heap.AllocHeapBigIntCap(n)
	if err != nil {
		panic(err)
	}
	return BigInt(ref), dst
}

func (r *Runtime) bigOfKept(neg bool, mag []uint) Value {
	return r.bigOf(neg, mag)
}

// treeFreshA..treeOwnRes are kept for JIT/bytecode flag compatibility.
const (
	treePCMask   = 1<<20 - 1
	treeOwnShift = 20
	treeFreshA   = 1 << 26
	treeFreshB   = 1 << 27
	treeOwnRes   = 1 << 28
)

func (r *Runtime) bigDone(b BigInt, neg bool, mag []uint) Value {
	if b == 0 || len(mag) <= 64/bits.UintSize {
		return r.bigOf(neg, mag)
	}
	return r.bigFinish(b, neg, mag)
}

func (r *Runtime) bigFinish(b BigInt, neg bool, mag []uint) Value {
	r.heap.FinishHeapBigIntUint(heap.Ref(b), neg, len(mag))
	return heapBig(b)
}

func (r *Runtime) bigRoom(n int) []uint {
	if cap(r.bigTmp) < n {
		if n > bigRoomKept {
			return make([]uint, n)
		}
		r.bigTmp = make([]uint, max(n, 2*cap(r.bigTmp), 16))
	}
	return r.bigTmp[:n]
}

const bigRoomKept = 1 << 12
const bigWordsNear = maxBigIntBits/bits.UintSize - 1

func (r *Runtime) bigOp(op bytecode.Op, a, b Value) (Value, error) {
	if !r.bigIsLong(a) {
		if v, ok := r.wordOp(op, a, b); ok {
			return v, nil
		}
	}
	return r.bigRest(op, a, b)
}

// bigRest is bigOp for what wordOp leaves: on a 32-bit machine everything.
func (r *Runtime) bigRest(op bytecode.Op, a, b Value) (Value, error) {
	if (bits.UintSize != 64 || op == bytecode.OpPow) && a.isShortBig() && b.isShortBig() {
		if v, ok := r.shortArith(op, a, b); ok {
			return v, nil
		}
	}
	var ba, bb bigScratch
	var an, bn bool
	var x, y []uint
	if a.isShortBig() {
		an, x = shortParts(a, &ba)
	} else {
		an, x = r.heapParts(a)
	}
	if b.isShortBig() {
		bn, y = shortParts(b, &bb)
	} else {
		bn, y = r.heapParts(b)
	}
	switch op {
	case bytecode.OpAdd, bytecode.OpSub:
		if op == bytecode.OpSub {
			bn = !bn
		}
		if bits.UintSize == 64 && len(x) == 2 && len(y) == 1 && an == bn {
			blk, z := r.bigInPlace(3)
			return r.bigFinish(blk, an, bignum.AddTwoWord(z, x, y[0])), nil
		}
		if max(len(x), len(y)) >= bigWordsNear && max(bignum.BitLen(x), bignum.BitLen(y))+1 > maxBigIntBits {
			neg, z := bigSum(r.bigRoom(max(len(x), len(y))+1), an, x, bn, y)
			if bignum.BitLen(z) > maxBigIntBits {
				return Undefined, r.throwBigIntSize()
			}
			return r.bigOf(neg, z), nil
		}
		blk, z := r.bigInPlace(max(len(x), len(y)) + 1)
		if an == bn && blk != 0 {
			return r.bigFinish(blk, an, bignum.Add(z, x, y)), nil
		}
		neg, s := bigSum(z, an, x, bn, y)
		return r.bigDone(blk, neg, s), nil
	case bytecode.OpMul:
		if len(x) == 0 || len(y) == 0 {
			return shortBigConst(0), nil
		}
		if len(x)+len(y) >= bigWordsNear && bignum.BitLen(x)+bignum.BitLen(y)-1 > maxBigIntBits {
			return Undefined, r.throwBigIntSize()
		}
		if err := r.reserveBigInt(int64(len(x)+len(y)) * bits.UintSize); err != nil {
			return Undefined, err
		}
		square := len(x) == len(y) && &x[0] == &y[0]
		blk, z := r.bigInPlace(bignum.MulRoom(len(x), len(y)))
		if len(x)+len(y) >= bignum.Long {
			return r.bigMulLong(blk, z, an != bn, x, y, square)
		}
		switch {
		case len(x) == 2 && len(y) == 2:
			z = bigProduct[struct{}](z, x, y)
		case square:
			z = bignum.Sqr(z, x)
		default:
			z = bignum.Mul(z, x, y)
		}
		if blk != 0 {
			return r.bigFinish(blk, an != bn, z), nil
		}
		return r.bigOf(an != bn, z), nil
	case bytecode.OpDiv, bytecode.OpMod:
		if len(y) == 0 {
			return Undefined, r.throwRangeError("division by zero")
		}
		if len(x) >= bignum.Long {
			return r.bigDivLong(op, an, x, bn, y)
		}
		if op == bytecode.OpDiv {
			q, _ := bignum.DivMod(r.bigRoom(bignum.QuoRoom(len(x), len(y))), nil, x, y)
			return r.bigOfKept(an != bn, q), nil
		}
		_, rem := bignum.DivMod(nil, r.bigRoom(len(y)), x, y)
		return r.bigOfKept(an, rem), nil
	case bytecode.OpPow:
		return r.bigPow(an, x, b, bn, y)
	}
	return Undefined, r.throwTypeError("unsupported BigInt operation")
}

func bigSum(z []uint, an bool, x []uint, bn bool, y []uint) (bool, []uint) {
	if an == bn {
		return an, bignum.Add(z, x, y)
	}
	if bignum.Cmp(x, y) < 0 {
		x, y, an = y, x, bn
	}
	d := bignum.Sub(z, x, y)
	return an && len(d) != 0, d
}

func (r *Runtime) bigPow(xn bool, x []uint, b Value, yn bool, y []uint) (Value, error) {
	if yn {
		return Undefined, r.throwRangeError("a BigInt cannot be raised to a negative power")
	}
	if len(y) == 0 {
		return shortBigConst(1), nil
	}
	if len(x) == 0 {
		return shortBigConst(0), nil
	}
	if len(x) == 1 && x[0] == 1 {
		return r.bigOf(xn && y[0]&1 != 0, x), nil
	}
	if !b.isInt64Big() || b.int64Big() > maxBigIntBits || int64(bignum.BitLen(x)-1)*b.int64Big() > maxBigIntBits {
		return Undefined, r.throwBigIntSize()
	}
	e := uint64(b.int64Big())
	if err := r.reserveBigInt(int64(bignum.BitLen(x)) * int64(e)); err != nil {
		return Undefined, err
	}
	words := (bignum.BitLen(x)*int(e))/bits.UintSize + 2
	acc, sq := make([]uint, 1, words), make([]uint, len(x), words)
	acc[0] = 1
	copy(sq, x)
	t := make([]uint, 2*words)
	neg := xn && b.int64Big()&1 != 0
	if words >= bignum.Long {
		return r.bigPowLong(neg, acc, sq, t, e)
	}
	for {
		if e&1 != 0 {
			p := bignum.Mul(t[:len(acc)+len(sq)], acc, sq)
			acc = append(acc[:0], p...)
		}
		if e >>= 1; e == 0 {
			break
		}
		p := bignum.Sqr(t[:2*len(sq)], sq)
		sq = append(sq[:0], p...)
	}
	return r.bigOf(neg, acc), nil
}

func (r *Runtime) bigBits(op bytecode.Op, a, b Value) (Value, error) {
	if bits.UintSize == 64 && !r.bigIsLong(a) {
		if an, x, ok := r.bigWord(a); ok {
			if bn, y, ok := r.bigWord(b); ok {
				if v, ok := r.wordBits(op, an, x, bn, y); ok {
					return v, nil
				}
			}
		}
	}
	var ba, bb bigScratch
	var an, bn bool
	var x, y []uint
	if a.isShortBig() {
		an, x = shortParts(a, &ba)
	} else {
		an, x = r.heapParts(a)
	}
	if b.isShortBig() {
		bn, y = shortParts(b, &bb)
	} else {
		bn, y = r.heapParts(b)
	}
	switch op {
	case bytecode.OpBitAnd:
		return r.bigOfKept(bignum.And(r.bigRoom(max(len(x), len(y))+1), an, x, bn, y)), nil
	case bytecode.OpBitOr:
		return r.bigOfKept(bignum.Or(r.bigRoom(max(len(x), len(y))+1), an, x, bn, y)), nil
	case bytecode.OpBitXor:
		return r.bigOfKept(bignum.Xor(r.bigRoom(max(len(x), len(y))+1), an, x, bn, y)), nil
	case bytecode.OpShl, bytecode.OpShr:
		left := op == bytecode.OpShl
		if bn {
			left = !left
		}
		if !b.isInt64Big() || b.int64Big() > maxBigIntBits || b.int64Big() < -maxBigIntBits {
			if left {
				if len(x) == 0 {
					return shortBigConst(0), nil
				}
				return Undefined, r.throwBigIntSize()
			}
			if an {
				return shortBigConst(-1), nil
			}
			return shortBigConst(0), nil
		}
		s := uint(b.int64Big())
		if bn {
			s = uint(-b.int64Big())
		}
		if left {
			if len(x) == 0 {
				return shortBigConst(0), nil
			}
			if int64(bignum.BitLen(x))+int64(s) > maxBigIntBits {
				return Undefined, r.throwBigIntSize()
			}
			if err := r.reserveBigInt(int64(bignum.BitLen(x)) + int64(s)); err != nil {
				return Undefined, err
			}
			return r.bigOfKept(an, bignum.Shl(r.bigRoom(bignum.ShlRoom(len(x), s)), x, s)), nil
		}
		return r.bigOfKept(bignum.Sar(r.bigRoom(bignum.SarRoom(len(x))), an, x, s)), nil
	}
	return Undefined, r.throwTypeError("unsupported BigInt operation")
}

// shortPow is a to the power of b, both held in their values.
func (r *Runtime) shortPow(a, b Value) (Value, error) {
	p, ok := int64Arith(bytecode.OpPow, a.int64Big(), b.int64Big())
	if !ok {
		return r.bigRest(bytecode.OpPow, a, b)
	}
	if v, ok := tryShortBig(p); ok {
		return v, nil
	}
	return heapBig(r.newBigInt(p)), nil
}

// wordOp is the arithmetic of two BigInts of a word at most, by their signs
// and magnitudes, on a 64-bit machine; it reports false for what it leaves to
// bigRest: a longer one, a power, and a division by zero.
//
// Programs that compute with 64-bit integers -- hashes, random numbers -- have
// as many of the heap's as a value holds. So what each is read by and the
// result is made by stands here, and no call is made but the allocation's.
func (r *Runtime) wordOp(op bytecode.Op, a, b Value) (Value, bool) {
	if bits.UintSize != 64 {
		return Undefined, false
	}
	var an, bn, neg bool
	var x, y, z uint64
	if a.isShortBig() {
		i := a.int64Big()
		if x = uint64(i); i < 0 {
			an, x = true, -x
		}
	} else if ref := heap.Ref(a.heapBigInt()); ref != heap.RefNull {
		o := r.bigObj(ref)
		if o.Aux32 != 1 {
			return Undefined, false
		}
		an, x = o.Aux16&heap.BigNeg != 0, o.Word()
	}
	if b.isShortBig() {
		i := b.int64Big()
		if y = uint64(i); i < 0 {
			bn, y = true, -y
		}
	} else if ref := heap.Ref(b.heapBigInt()); ref != heap.RefNull {
		o := r.bigObj(ref)
		if o.Aux32 != 1 {
			return Undefined, false
		}
		bn, y = o.Aux16&heap.BigNeg != 0, o.Word()
	}
	switch op {
	case bytecode.OpSub:
		bn = !bn
		fallthrough
	case bytecode.OpAdd:
		if an != bn {
			if neg, z = an, x-y; x < y {
				neg, z = bn, y-x
			}
			break
		}
		s, c := bits.Add64(x, y, 0)
		if c != 0 {
			return r.bigTwoWords(an, s, 1), true
		}
		neg, z = an, s
	case bytecode.OpMul:
		hi, lo := bits.Mul64(x, y)
		if hi != 0 {
			return r.bigTwoWords(an != bn, lo, hi), true
		}
		neg, z = an != bn, lo
	case bytecode.OpDiv:
		if y == 0 {
			return Undefined, false
		}
		neg, z = an != bn, x/y
	case bytecode.OpMod:
		if y == 0 {
			return Undefined, false
		}
		neg, z = an, x%y
	default:
		return Undefined, false
	}
	if z >= uint64(-shortBigMin) {
		if neg && z == uint64(-shortBigMin) {
			return shortBigConst(shortBigMin), true
		}
		return r.bigWordMade(neg, z), true
	}
	i := int64(z)
	if neg {
		i = -i
	}
	return shortBigConst(i), true
}

// wordBits is the bitwise operator of two BigInts of a word at most, by
// their signs and magnitudes; it reports false for what it leaves to
// bigBits.
func (r *Runtime) wordBits(op bytecode.Op, neg bool, x uint64, bn bool, s uint64) (Value, bool) {
	switch op {
	case bytecode.OpBitAnd, bytecode.OpBitOr, bytecode.OpBitXor:
		xh, xl := wordTwos(neg, x)
		yh, yl := wordTwos(bn, s)
		var h, l uint64
		switch op {
		case bytecode.OpBitAnd:
			h, l = xh&yh, xl&yl
		case bytecode.OpBitOr:
			h, l = xh|yh, xl|yl
		default:
			h, l = xh^yh, xl^yl
		}
		return r.shortOfTwos(h, l), true
	case bytecode.OpShl, bytecode.OpShr:
		left := (op == bytecode.OpShl) != bn
		if left {
			if s >= 64 {
				return Undefined, false
			}
			hi, lo := x>>(64-s), x<<s
			if s == 0 {
				hi = 0
			}
			if hi != 0 {
				return r.bigTwoWords(neg, lo, hi), true
			}
			return r.shortBigMag(neg, lo), true
		}
		if !neg {
			if s >= 64 {
				return shortBigConst(0), true
			}
			return r.shortBigMag(false, x>>s), true
		}
		if s >= 64 {
			return shortBigConst(-1), true
		}
		return r.shortBigMag(true, (x-1)>>s+1), true
	}
	return Undefined, false
}

// wordTwos is the two's complement of a sign and a magnitude of 64 bits, in
// 128.
func wordTwos(neg bool, x uint64) (h, l uint64) {
	if neg && x != 0 {
		return ^uint64(0), -x
	}
	return 0, x
}

// bigTwos is the low word of v, a BigInt, in two's complement, and its sign in
// every bit of h: false where it has more than one word.
func (r *Runtime) bigTwos(v Value) (h, l uint64, ok bool) {
	if v.isShortBig() {
		i := v.int64Big()
		return uint64(i >> 63), uint64(i), true
	}
	if v.heapBigInt() == 0 {
		return 0, 0, true
	}
	if bits.UintSize != 64 {
		return 0, 0, false
	}
	o := r.bigObj(heap.Ref(v.heapBigInt()))
	h, l = twosOf(o)
	return h, l, o.Aux32 == 1
}

// twosBits is bitwise's for two BigInts of a word each, as most 64-bit
// arithmetic has: past 50 bits each is an object of the heap's, and what
// becomes of it here is made in one step, with no call but the allocation's
// (wordOp). It leaves a shift by less than none or by more than the word, and one
// whose result is longer, to bigBits.
func (r *Runtime) twosBits(op bytecode.Op, a, b Value) (Value, bool) {
	var ah, al, bh, bl uint64
	if a.isShortBig() {
		i := a.int64Big()
		ah, al = uint64(i>>63), uint64(i)
	} else if ref := heap.Ref(a.heapBigInt()); ref != heap.RefNull {
		o := r.bigObj(ref)
		if bits.UintSize != 64 || o.Aux32 != 1 {
			return Undefined, false
		}
		ah, al = twosOf(o)
	}
	if b.isShortBig() {
		i := b.int64Big()
		bh, bl = uint64(i>>63), uint64(i)
	} else if ref := heap.Ref(b.heapBigInt()); ref != heap.RefNull {
		o := r.bigObj(ref)
		if bits.UintSize != 64 || o.Aux32 != 1 {
			return Undefined, false
		}
		bh, bl = twosOf(o)
	}
	switch op {
	case bytecode.OpBitAnd:
		ah, al = ah&bh, al&bl
	case bytecode.OpBitOr:
		ah, al = ah|bh, al|bl
	case bytecode.OpBitXor:
		ah, al = ah^bh, al^bl
	case bytecode.OpShr:
		if bh != 0 || bl >= 64 {
			return Undefined, false
		}
		al = al>>bl | ah<<(64-bl)
	case bytecode.OpShl:
		if bh != 0 || bl >= 64 {
			return Undefined, false
		}
		if ah, al = ah<<bl|al>>(64-bl), al<<bl; ah+1 > 1 {
			return Undefined, false
		}
	default:
		return Undefined, false
	}
	if i := int64(al); uint64(i>>63) == ah && i >= shortBigMin && i <= shortBigMax {
		return shortBigConst(i), true
	}
	if ah != 0 {
		if al == 0 {
			if bits.UintSize != 64 {
				return Undefined, false // bigTwoWords' are of 64 bits
			}
			return r.bigTwoWords(true, 0, 1), true
		}
		al = -al
	}
	return r.bigWordMade(ah != 0, al), true
}

// twosOf is the word of o, a BigInt of one, in two's complement, and its sign
// in every bit of h.
func twosOf(o *heap.HeapBigIntObj) (h, l uint64) {
	h = -uint64(o.Aux16 & heap.BigNeg)
	return h, (o.Word() ^ h) - h
}

// shortOfTwos is the BigInt of two words in two's complement.
func (r *Runtime) shortOfTwos(h, l uint64) Value {
	if i := int64(l); uint64(i>>63) == h && i >= shortBigMin && i <= shortBigMax {
		return shortBigConst(i)
	}
	if h != 0 {
		if l == 0 {
			return r.bigTwoWords(true, 0, 1)
		}
		l = -l
	}
	return r.bigWordMade(h != 0, l)
}

func (r *Runtime) bigTwoWords(neg bool, lo, hi uint64) Value {
	b, w := r.newBigWords(2, neg)
	w[0], w[1] = uint(lo), uint(hi)
	return heapBig(b)
}

func (r *Runtime) bigNeg(v Value) Value {
	var buf bigScratch
	n, x := r.bigParts(v, &buf)
	return r.bigOf(!n && len(x) != 0, x)
}

func (r *Runtime) bigString(v Value, base int) String {
	var b [128]byte
	if v.isInt64Big() {
		return r.asciiString(strconv.AppendInt(b[:0], v.int64Big(), base))
	}
	var buf bigScratch
	n, x := r.bigParts(v, &buf)
	if len(x) == 0 {
		return r.asciiString(b[:0])
	}
	return r.asciiString(bignum.Append(b[:0], n, x, base))
}

// wrapShort is X.asUintN(w, a op b) or asIntN's (signed) of BigInts of a
// word at most, or false for what is made as two operations.
func (r *Runtime) wrapShort(signed bool, w Value, op bytecode.Op, a, b Value) (Value, bool) {
	if !w.IsNumber() {
		return Undefined, false
	}
	n := w.Number()
	if !(n >= 0 && n <= 64) || n != float64(uint(n)) {
		return Undefined, false
	}
	// As in twosBits, with no call but the allocation's.
	var ah, x, bh, y, u uint64
	if a.isShortBig() {
		i := a.int64Big()
		ah, x = uint64(i>>63), uint64(i)
	} else if ref := heap.Ref(a.heapBigInt()); ref != heap.RefNull {
		o := r.bigObj(ref)
		if bits.UintSize != 64 || o.Aux32 != 1 {
			return Undefined, false
		}
		ah, x = twosOf(o)
	}
	if b.isShortBig() {
		i := b.int64Big()
		bh, y = uint64(i>>63), uint64(i)
	} else if ref := heap.Ref(b.heapBigInt()); ref != heap.RefNull {
		o := r.bigObj(ref)
		if bits.UintSize != 64 || o.Aux32 != 1 {
			return Undefined, false
		}
		bh, y = twosOf(o)
	}
	switch op {
	case bytecode.OpMul:
		u = x * y
	case bytecode.OpAdd:
		u = x + y
	case bytecode.OpSub:
		u = x - y
	case bytecode.OpBitAnd:
		u = x & y
	case bytecode.OpBitOr:
		u = x | y
	case bytecode.OpBitXor:
		u = x ^ y
	case bytecode.OpShl, bytecode.OpShr:
		y = (y ^ bh) - bh
		if y >= 64 {
			return Undefined, false
		}
		if (op == bytecode.OpShl) != (bh != 0) {
			u = x << y
		} else {
			u = x>>y | ah<<(64-y)
		}
	default:
		return Undefined, false
	}
	if n == 0 {
		return shortBigConst(0), true
	}
	up := 64 - uint(n)
	if signed {
		return r.shortBig(int64(u<<up) >> up), true
	}
	if u = u << up >> up; u <= uint64(shortBigMax) {
		return shortBigConst(int64(u)), true
	}
	return r.bigWordMade(false, u), true
}

func (r *Runtime) asN64(u uint64, bits uint, signed bool) Value {
	if bits < 64 {
		u &= 1<<bits - 1
	}
	if signed {
		return r.shortBig(int64(u<<(64-bits)) >> (64 - bits))
	}
	return r.shortBigMag(false, u)
}

func bigMulPair(z *[4]uint, x, y *[2]uint) {
	b, a := bits.Mul(x[0], y[0])
	d, c := bits.Mul(x[1], y[1])
	hi, lo := bits.Mul(x[0], y[1])
	b, carry := bits.Add(b, lo, 0)
	c, carry = bits.Add(c, hi, carry)
	d += carry
	hi, lo = bits.Mul(x[1], y[0])
	b, carry = bits.Add(b, lo, 0)
	c, carry = bits.Add(c, hi, carry)
	z[0], z[1], z[2], z[3] = a, b, c, d+carry
}

//go:noinline
func bigProduct[_ any](z, x, y []uint) []uint {
	if bits.UintSize == 64 {
		bigMulPair((*[4]uint)(z), (*[2]uint)(x), (*[2]uint)(y))
		return bignum.Norm(z[:4])
	}
	return bignum.Mul(z, x, y)
}

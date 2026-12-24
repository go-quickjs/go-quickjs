//go:build amd64 || arm64

package baseline

import (
	"os"
	"strconv"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The operations' tables and the choice of what the compiler owns, which
// the architectures share; each architecture's templates make the code
// (amd64_ops.go, arm64_ops.go).

// bcond is a branch's condition, after a compare of numbers (or, in typed
// code, of int32s), named and numbered as amd64's: each architecture's
// templates make it of their own flags. After a compare of two numbers an
// unordered pair is below (B, BE) and not equal, as after UCOMISD.
type bcond uint8

const (
	bcO bcond = iota
	bcNO
	bcB
	bcAE
	bcE
	bcNE
	bcBE
	bcA
	bcS
	bcNS
	bcP
	bcNP
	bcL
	bcGE
	bcLE
	bcG
)

// bcAlways is jump's condition of an unconditional jump.
const bcAlways bcond = 0xFF

// invert is the opposite condition.
func (b bcond) invert() bcond { return b ^ 1 }

// fop is a float operation of two numbers.
type fop uint8

const (
	fAdd fop = iota + 1
	fSub
	fMul
	fDiv
)

// bitKind is a bitwise operation or a shift of int32s.
type bitKind uint8

const (
	bAnd bitKind = iota + 1
	bOr
	bXor
	bShl
	bSar
	bShr
)

// cmpOps are the compare-and-branches the compiler owns: whether the
// second operand is the immediate SB, whether the compare is of B with A
// (swap), and the condition the jump is taken on, the native handlers'
// (an unordered pair takes none of these but the negations', whose
// conditions include it).
var cmpOps = table(map[bytecode.ROp]cmpOp{
	bytecode.RJLt:   {false, true, bcA},
	bytecode.RJNLt:  {false, true, bcBE},
	bytecode.RJLe:   {false, true, bcAE},
	bytecode.RJNLe:  {false, true, bcB},
	bytecode.RJGt:   {false, false, bcA},
	bytecode.RJNGt:  {false, false, bcBE},
	bytecode.RJGe:   {false, false, bcAE},
	bytecode.RJNGe:  {false, false, bcB},
	bytecode.RJLtI:  {true, true, bcA},
	bytecode.RJNLtI: {true, true, bcBE},
	bytecode.RJLeI:  {true, true, bcAE},
	bytecode.RJNLeI: {true, true, bcB},
	bytecode.RJGtI:  {true, false, bcA},
	bytecode.RJNGtI: {true, false, bcBE},
	bytecode.RJGeI:  {true, false, bcAE},
	bytecode.RJNGeI: {true, false, bcB},
})

type cmpOp struct {
	imm, swap bool
	cond      bcond
}

// arithOps are the arithmetic the compiler owns: the operation, and its
// second operand -- register C (0), the immediate SC (1), or one (2).
var arithOps = table(map[bytecode.ROp]arithOp{
	bytecode.RAdd:  {fAdd, 0},
	bytecode.RSub:  {fSub, 0},
	bytecode.RMul:  {fMul, 0},
	bytecode.RAddI: {fAdd, 1},
	bytecode.RSubI: {fSub, 1},
	bytecode.RMulI: {fMul, 1},
	bytecode.RInc:  {fAdd, 2},
	bytecode.RDec:  {fSub, 2},
})

type arithOp struct {
	op      fop
	operand int
}

// bitOps are the bitwise operators and shifts the compiler owns: R[A] =
// R[B] op R[C], or op SC where imm, of int32s made of numbers.
var bitOps = table(map[bytecode.ROp]bitOp{
	bytecode.RBitAnd: {op: bAnd},
	bytecode.RBitOr:  {op: bOr},
	bytecode.RBitXor: {op: bXor},
	bytecode.RShl:    {op: bShl, isShift: true},
	bytecode.RShr:    {op: bSar, isShift: true},
	bytecode.RUShr:   {op: bShr, isShift: true, unsigned: true},
	bytecode.RAndI:   {op: bAnd, imm: true},
	bytecode.ROrI:    {op: bOr, imm: true},
	bytecode.RXorI:   {op: bXor, imm: true},
	bytecode.RShlI:   {op: bShl, isShift: true, imm: true},
	bytecode.RShrI:   {op: bSar, isShift: true, imm: true},
	bytecode.RUShrI:  {op: bShr, isShift: true, unsigned: true, imm: true},
})

type bitOp struct {
	op                     bitKind
	isShift, imm, unsigned bool
}

// templatedOps is templated's answer by operation, made once: op's own
// cases and the operation tables' keys, each a check of one load where
// the loops and the stress mode ask.
var templatedOps = func() (t [256]bool) {
	for _, op := range []bytecode.ROp{
		bytecode.RNop, bytecode.RLoadInt, bytecode.RMove, bytecode.RJmp, bytecode.RJmpT, bytecode.RJmpF,
		bytecode.RGetProp, bytecode.RGetPropNext, bytecode.RSetProp, bytecode.RGetMethodW, bytecode.RGetLength,
		bytecode.RGetIndex, bytecode.RGetIndexI, bytecode.RSetIndex, bytecode.RSetIndexI,
		bytecode.RLoadUndef, bytecode.RLoadNull, bytecode.RLoadTrue, bytecode.RLoadFalse, bytecode.RLoadEmpty,
		bytecode.RGetUpval, bytecode.RGetGlobal, bytecode.RSetGlobal, bytecode.RPostInc, bytecode.RPostDec,
		bytecode.RAddI32, bytecode.RSubI32, bytecode.RAddII32, bytecode.RCharCodeAt, bytecode.RIterNext,
		bytecode.RAddProp, bytecode.RAddPropI, bytecode.RAddIndex, bytecode.RAddIndexK, bytecode.RAddIndexI,
		bytecode.RJTypeof, bytecode.RJNull, bytecode.RJNotNull, bytecode.RLoadConst, bytecode.RSetUpval,
		bytecode.RUnary, bytecode.RBin,
	} {
		t[op] = true
	}
	for op := range 256 {
		o := bytecode.ROp(op)
		if _, ok := stepOps.get(o); ok {
			t[op] = true
		} else if _, ok := eqOps.get(o); ok {
			t[op] = true
		} else if _, ok := arithOps.get(o); ok {
			t[op] = true
		} else if _, ok := bitOps.get(o); ok {
			t[op] = true
		} else if _, ok := cmpOps.get(o); ok {
			t[op] = true
		} else if _, ok := cmpUpvalOps.get(o); ok {
			t[op] = true
		}
	}
	return
}()

// templated reports whether op is one op has a template for, which it may
// own: every other runs by its handler, and ends its block. op's cases
// and tables, listed here as well, for loops to know before the compile.
func templated(op bytecode.ROp) bool { return templatedOps[op] }

// op compiles the instruction w at pc where the compiler owns it, and
// reports whether it did; where not, its handler runs it. An operation
// it may own is templated's. Its switch names the tables' operations one
// by one, each a case that reads its entry by index (the table's k):
// every key of stepOps, eqOps, arithOps, bitOps, cmpOps and cmpUpvalOps
// must have a case here, which templated and jumpKinds take for granted,
// or it runs by its handler. A BigInt's operator (bigSite) is looked for
// only at the operations whose operands may be BigInts.
func (c *Compiler) op(pc int, w bytecode.RInstr) bool {
	switch op := w.Op(); op {
	case bytecode.RNop:
		c.stats.Owned++
		return true
	case bytecode.RLoadInt:
		c.room(1)
		c.loadInt(c.defCanon(w.A(), true), int32(w.BC()))
		c.stats.Owned++
		return true
	case bytecode.RMove:
		c.move(pc, w)
		c.stats.Owned++
		return true
	case bytecode.RJmp:
		c.endBlock()
		c.jmp(pc, w, pc+1+int(int32(w.BC())))
		c.stats.Owned++
		return true
	case bytecode.RJmpT, bytecode.RJmpF:
		return c.truth(pc, w, op == bytecode.RJmpT)
	case bytecode.RGetProp, bytecode.RGetPropNext:
		// get_prop_next is its get_prop, then its partner's, the next
		// instruction's, as the interpreter runs them unfused.
		return c.getProp(pc, w)
	case bytecode.RSetProp:
		return c.setProp(pc, w)
	case bytecode.RGetMethodW:
		return c.getMethod(pc, w)
	case bytecode.RGetLength:
		return c.getLength(pc, w)
	case bytecode.RGetIndex, bytecode.RGetIndexI:
		return c.getIndex(pc, w, op == bytecode.RGetIndexI)
	case bytecode.RSetIndex, bytecode.RSetIndexI:
		return c.setIndex(pc, w, op == bytecode.RSetIndexI)
	case bytecode.RLoadUndef:
		c.literal(w, c.l.UndefWord)
		c.stats.Owned++
		return true
	case bytecode.RLoadNull:
		c.literal(w, c.l.NullWord)
		c.stats.Owned++
		return true
	case bytecode.RLoadTrue:
		c.literal(w, c.l.TrueWord)
		c.stats.Owned++
		return true
	case bytecode.RLoadFalse:
		c.literal(w, c.l.FalseWord)
		c.stats.Owned++
		return true
	case bytecode.RLoadEmpty:
		// The empty string, the context's.
		c.cache.drop(w.A())
		c.loadEmpty(w.A())
		c.stats.Owned++
		return true
	case bytecode.RGetUpval:
		return c.getUpval(pc, w)
	case bytecode.RGetGlobal:
		return c.getGlobal(pc, w)
	case bytecode.RSetGlobal:
		return c.setGlobal(pc, w)
	case bytecode.RPostInc, bytecode.RPostDec:
		return c.postStep(pc, w, op == bytecode.RPostInc)
	case bytecode.RAddI32:
		return c.arithInt32(pc, w, fAdd, false)
	case bytecode.RSubI32:
		return c.arithInt32(pc, w, fSub, false)
	case bytecode.RAddII32:
		return c.arithInt32(pc, w, fAdd, true)
	case bytecode.RCharCodeAt:
		return c.charCodeAt(pc, w)
	case bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT, bytecode.RCallMWT, bytecode.RNewW:
		if i := c.owned(pc, w); i >= 0 {
			c.ownedCall(pc, w, i)
			return true
		}
		return false
	case bytecode.RIterNext:
		if pc > 0 && c.t.Code[pc-1].Op() == bytecode.RForInStart && c.t.Code[pc-1].A() == w.B() {
			// A for-in's step, its cursor the for_in_start's before it:
			// no array's, which the template takes, so its handler's at
			// once, not a miss at every turn.
			return false
		}
		return c.iterNext(pc, w)
	case bytecode.RAddProp, bytecode.RAddPropI:
		return c.addProp(pc, w, op == bytecode.RAddPropI)
	case bytecode.RAddIndex, bytecode.RAddIndexK, bytecode.RAddIndexI:
		return c.addIndex(pc, w, op)
	case bytecode.RJTypeof:
		return c.jumpTypeof(pc, w)
	case bytecode.RJNull, bytecode.RJNotNull:
		return c.nullJump(pc, w, op == bytecode.RJNull)
	case bytecode.RLoadConst:
		return c.loadConst(pc, w)
	case bytecode.RSetUpval:
		return c.setUpval(pc, w)
	case bytecode.RAdd, bytecode.RSub, bytecode.RMul:
		if c.bigSite(pc) {
			if owned, site := c.bigOp(pc, w); site {
				return owned
			}
		}
		k := arithOps.k[op]
		return c.arith(pc, w, k.op, k.operand)
	case bytecode.RAddI, bytecode.RSubI, bytecode.RMulI, bytecode.RInc, bytecode.RDec:
		k := arithOps.k[op]
		return c.arith(pc, w, k.op, k.operand)
	case bytecode.RStepJLt, bytecode.RStepJLe, bytecode.RStepJLtI, bytecode.RStepJGtI, bytecode.RStepJGeI:
		k := stepOps.k[op]
		return c.step(pc, w, k.bound, k.swap, k.cond)
	case bytecode.RJEq, bytecode.RJNe, bytecode.RJEqI, bytecode.RJNeI,
		bytecode.RJSEq, bytecode.RJSNe, bytecode.RJSEqI, bytecode.RJSNeI:
		k := eqOps.k[op]
		return c.equality(pc, w, k.loose, k.eq, k.imm)
	case bytecode.RUnary:
		if bytecode.Op(w.X()) == bytecode.OpNeg {
			return c.negate(pc, w)
		}
		return false
	case bytecode.RBin:
		if c.bigSite(pc) {
			if owned, site := c.bigOp(pc, w); site {
				return owned
			}
		}
		switch bytecode.Op(w.X()) {
		case bytecode.OpDiv:
			return c.arith(pc, w, fDiv, 0)
		case bytecode.OpMod:
			return c.mod(pc, w)
		}
		return false
	case bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr:
		if c.bigSite(pc) {
			if owned, site := c.bigOp(pc, w); site {
				return owned
			}
		}
		return c.bitwise(pc, w, bitOps.k[op])
	case bytecode.RUShr, bytecode.RAndI, bytecode.ROrI, bytecode.RXorI,
		bytecode.RShlI, bytecode.RShrI, bytecode.RUShrI:
		return c.bitwise(pc, w, bitOps.k[op])
	case bytecode.RJLt, bytecode.RJNLt, bytecode.RJLe, bytecode.RJNLe,
		bytecode.RJGt, bytecode.RJNGt, bytecode.RJGe, bytecode.RJNGe,
		bytecode.RJLtI, bytecode.RJNLtI, bytecode.RJLeI, bytecode.RJNLeI,
		bytecode.RJGtI, bytecode.RJNGtI, bytecode.RJGeI, bytecode.RJNGeI:
		if c.bigSite(pc) {
			if owned, site := c.bigOp(pc, w); site {
				return owned
			}
		}
		k := cmpOps.k[op]
		return c.cmp(pc, w, k.imm, k.swap, k.cond)
	case bytecode.RJLtU, bytecode.RJNLtU, bytecode.RJLeU, bytecode.RJNLeU:
		return c.cmpUpval(pc, w, cmpUpvalOps.k[op])
	}
	return false
}

// cmpUpvalOps are the compare-and-branches of R[A] with upvalue B, by
// SC: the condition of a compare of the upvalue with R[A].
var cmpUpvalOps = table(map[bytecode.ROp]bcond{
	bytecode.RJLtU:  bcA,
	bytecode.RJNLtU: bcBE,
	bytecode.RJLeU:  bcAE,
	bytecode.RJNLeU: bcB,
})

// notNumbers reports whether the instruction at pc's operand lattice has
// met what is no number: its operations are its handler's then, which a
// miss of the code's own would only reach the long way round.
func (c *Compiler) notNumbers(pc int) bool {
	return pc < len(c.t.Lattice) && c.t.Lattice[pc]&c.l.LatticeOther != 0
}

// latticeSet reports whether the instruction at pc's lattice byte has
// any of bits: its handler would record nothing more for numbers, which
// the compiled fast path then records nothing of. Where the byte has none,
// the instruction is its handler's until a compile finds it set.
func (c *Compiler) latticeSet(pc int, bits uint8) bool {
	return pc < len(c.t.Lattice) && c.t.Lattice[pc]&bits != 0
}

// backTo is where a back edge to target goes: past the loop head's
// prologue where target heads a loop of one block whose registers the
// cache holds as the prologue holds them, its head where not.
func (c *Compiler) backTo(target int) Label {
	h := c.headOf(target)
	if h == nil || !h.bound || h.ep && !c.cache.ep {
		return c.pcLabel(target)
	}
	for _, e := range c.snapOf(h.regs) {
		i := c.cache.find(e.slot)
		if i < 0 || c.cache.e[i].x != e.x {
			return c.pcLabel(target)
		}
	}
	return h.body
}

// setAddLabel is where the set routine's addition goes on once the
// transition is known, the next shape and the object in its registers:
// the object's room, its count of values and its shape, as there
// (setRoutine).
func (c *Compiler) setAddLabel() Label {
	c.setRoutine()
	return c.setAdd
}

// stepOps are the step-and-branches: R[A] += k, X's low seven bits, then
// R[A] compared with the bound -- register B, the immediate SB, or the
// closure's upvalue B -- as their partner at pc+1 compares it, the jump
// taken to pc+1+SC, else on past the partner to pc+2. A bound that is no
// number goes on at the partner, which compares it as it does unfused.
var stepOps = table(map[bytecode.ROp]stepOp{
	bytecode.RStepJLt:  {0, true, bcA},
	bytecode.RStepJLe:  {0, true, bcAE},
	bytecode.RStepJLtI: {1, true, bcA},
	bytecode.RStepJGtI: {1, false, bcA},
	bytecode.RStepJGeI: {1, false, bcAE},
})

type stepOp struct {
	bound int
	swap  bool
	cond  bcond
}

// DebugX disables parts of the compiled code for experiments (QJS_BLX).
var DebugX = func() int { n, _ := strconv.Atoi(os.Getenv("QJS_BLX")); return n }()

// countsEdges says whether the code's back edges count their work in the
// running template's closure code, for the tier's asks. Typed code's do
// not: its tier-up is its module's link, and no tier reads their work.
func (c *Compiler) countsEdges() bool { return DebugX&1 == 0 && c.t.Shared }

// eqOps are the equality branches the compiler owns: loose (==) or
// strict, the jump taken where equal (eq) or not, and whether the second
// operand is the immediate SB.
var eqOps = table(map[bytecode.ROp]eqOp{
	bytecode.RJEq:   {true, true, false},
	bytecode.RJNe:   {true, false, false},
	bytecode.RJEqI:  {true, true, true},
	bytecode.RJNeI:  {true, false, true},
	bytecode.RJSEq:  {false, true, false},
	bytecode.RJSNe:  {false, false, false},
	bytecode.RJSEqI: {false, true, true},
	bytecode.RJSNeI: {false, false, true},
})

type eqOp struct{ loose, eq, imm bool }

// bigElems reports whether the element read's or, where write, the
// element write's lattice byte at pc records one element type whose
// elements the compiled code leaves to the handler -- a BigInt's or
// float16's: the site's elements are its handler's, which a miss of the
// code's own would only reach the long way round. (BigInts' are the
// code's where the site meets one type, bigElemKind, as Uint8Clamped
// stores are, typedKind.)
func (c *Compiler) bigElems(pc int, write bool) bool {
	l := c.l
	if pc >= len(c.t.Lattice) {
		return false
	}
	b := c.t.Lattice[pc]
	var kind uint8
	switch {
	case write && b&l.ElemWroteTyped != 0 && b&l.ElemWroteSeveral == 0 && b&l.ElemWroteKind != 0:
		kind = b&l.ElemWroteKind - 1
	case !write && b&l.ElemKinded != 0 && b&l.ElemSeveral == 0 && b&l.ElemKindMask != 0:
		kind = (b&l.ElemKindMask)>>l.ElemKindShift - 1
	default:
		return false
	}
	return kind == l.ElemBigI64 || kind == l.ElemBigU64 || kind == l.ElemF16
}

// fillRoutine is appendRoutine's entry for a hole's fill: the array
// extensible, dense, of its own elements, with no index key on it or up
// its chain of ordinary objects and arrays of no elements, as fillHole
// fills one (each architecture's appendRoutine says in which registers).
func (c *Compiler) fillRoutine() Label {
	c.appendRoutine()
	return c.fillR
}

// opTable is a table of the operations of one kind the compiler owns, by
// operation: a lookup is an index, which the compile makes several times
// an instruction.
type opTable[T any] struct {
	has [256]bool
	k   [256]T
}

func table[T any](m map[bytecode.ROp]T) *opTable[T] {
	t := new(opTable[T])
	for op, k := range m {
		t.has[op], t.k[op] = true, k
	}
	return t
}

// get is op's entry, and whether it has one.
func (t *opTable[T]) get(op bytecode.ROp) (T, bool) { return t.k[op], t.has[op] }

// Templated reports whether op has a template the compiler may own it by,
// in typed code where typed: a test's, which compiles each.
func Templated(op bytecode.ROp, typed bool) bool {
	if typed {
		return typedTemplated(op)
	}
	return templated(op)
}

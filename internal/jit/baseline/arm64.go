//go:build arm64

package baseline

import (
	"math"

	a64 "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// The arm64 compiler's assembler and its names: the templates of
// arm64_ops.go, arm64_typed.go, arm64_cache.go and arm64_routines.go write
// arm64's instructions with internal/jit/asm/arm64, on the native handlers'
// registers (nativegen's arm64.go), as amd64's write amd64's. The shared
// files see Asm, Label and XReg alone.
//
// The registers, by their roles, which are amd64's registers' roles where
// the templates have the same routines:
//
//	x0       the instruction word a handler is entered with; the slot a
//	         stored pointer goes to (amd64's RAX)
//	x1       a stored pointer (RCX); a miss's word to its routine
//	x2..x5   amd64's RDX, RSI, R8 and R9
//	x6       a template's temporary, never kept across one of its helpers
//	x7       the barrier flag, read again at every return from Go
//	x8..x14  more of a template's scratch, which the handlers leave alone
//	         nowhere: kept across nothing
//	x15      the routines' way back (amd64's R14)
//	x16      a handler's address, which the dispatch leaves it in; the
//	         barrier's way back
//	x17      the barrier routine's address
//	x19      the instruction's address (RBX)
//	x20..x25 the frame's registers, the table, the closure's caches, the
//	         back-edge budget, the least tag and the context (R12, R13,
//	         R15, R11, R10, RDI)
//
// The code never touches x18, x26, x27 (the encoder's temporary for large
// offsets and immediates), x28, x29 or x30. D0 to D3 are the templates'
// scratch, D4 to D15 the register cache's.

type (
	// Asm is the assembler.
	Asm = a64.Asm
	// Reg is a general register.
	Reg = a64.Reg
	// XReg is a floating-point register.
	XReg = a64.FReg
	// Cond is a condition, after a compare or a test.
	Cond = a64.Cond
	// Label names a position in the code.
	Label = a64.Label
)

const (
	x0  Reg = 0
	x1  Reg = 1
	x2  Reg = 2
	x3  Reg = 3
	x4  Reg = 4
	x5  Reg = 5
	x6  Reg = 6
	wbf Reg = 7
	x8  Reg = 8
	x9  Reg = 9
	x10 Reg = 10
	x11 Reg = 11
	x12 Reg = 12
	x13 Reg = 13
	x14 Reg = 14
	lnk Reg = 15
	x16 Reg = 16
	x17 Reg = 17
	ip  Reg = 19
	rgs Reg = 20
	tab Reg = 21
	icr Reg = 22
	bud Reg = 23
	tag Reg = 24
	ctx Reg = 25
	xzr     = a64.ZR
)

const (
	EQ = a64.EQ
	NE = a64.NE
	HS = a64.HS
	LO = a64.LO
	MI = a64.MI
	PL = a64.PL
	VS = a64.VS
	VC = a64.VC
	HI = a64.HI
	LS = a64.LS
	GE = a64.GE
	LT = a64.LT
	GT = a64.GT
	LE = a64.LE
)

// f is the condition of b after a float compare (FCMP), an unordered pair
// below and not equal, as after amd64's UCOMISD: the shared tables' and
// the typed float compares'.
func (b bcond) f() Cond {
	switch b {
	case bcA:
		return GT
	case bcAE:
		return GE
	case bcB:
		return LT
	case bcBE:
		return LE
	case bcNE:
		return NE
	case bcE:
		return EQ
	}
	panic("baseline: no float condition")
}

// i is the condition of b after an integer compare (CMP).
func (b bcond) i() Cond {
	switch b {
	case bcA:
		return HI
	case bcAE:
		return HS
	case bcB:
		return LO
	case bcBE:
		return LS
	case bcE:
		return EQ
	case bcNE:
		return NE
	case bcL:
		return LT
	case bcLE:
		return LE
	case bcG:
		return GT
	case bcGE:
		return GE
	case bcS:
		return MI
	case bcNS:
		return PL
	case bcO:
		return VS
	case bcNO:
		return VC
	}
	panic("baseline: no integer condition")
}

// farith is a shared float operation as arm64's names it.
func (f fop) farith() a64.FOp {
	switch f {
	case fAdd:
		return a64.FAdd
	case fSub:
		return a64.FSub
	case fMul:
		return a64.FMul
	}
	return a64.FDiv
}

// archState is what arm64's templates keep of a compile: the words of
// the addresses its code loads, by address, each a table the assembler
// places within a literal load's reach (LoadTable).
type archState struct {
	lits map[uint64]Label
}

func (c *Compiler) archReset() {
	if c.arch.lits == nil {
		c.arch.lits = map[uint64]Label{}
	}
	clear(c.arch.lits)
}

// archFinish places the tables no pool has placed, after the cold code.
func (c *Compiler) archFinish() { c.a.Tables() }

// lit is dst = v, a 64-bit word, an address most often: one load of a
// word the compile lays once for every load of it.
func (c *Compiler) lit(dst Reg, v uint64) {
	a := &c.a
	if v < 1<<16 {
		a.MovImm(dst, v)
		return
	}
	l, ok := c.arch.lits[v]
	if !ok {
		var b [8]byte
		for i := range b {
			b[i] = byte(v >> (8 * i))
		}
		l = a.Table(b[:])
		c.arch.lits[v] = l
	}
	a.LoadTable(dst, l)
}

// trap is an instruction that faults (UDF), past the last instruction.
func (c *Compiler) trap() { c.a.Data([]byte{0, 0, 0, 0}) }

// words lays v, data the code reads, at l, aligned to 8 bytes.
func (c *Compiler) words(l Label, v ...uint64) {
	a := &c.a
	for a.Len()%8 != 0 {
		a.Data([]byte{0x1f, 0x20, 0x03, 0xd5})
	}
	b := make([]byte, 8*len(v))
	for i, q := range v {
		for j := range 8 {
			b[8*i+j] = byte(q >> (8 * j))
		}
	}
	a.Bind(l)
	a.Data(b)
}

// ldSlot and ldPtr are dst = register r's number word and its pointer
// word, in the frame.
func (c *Compiler) ldSlot(dst Reg, r uint16) { c.a.Load(dst, rgs, slotOff(r)) }

func (c *Compiler) ldPtr(dst Reg, r uint16) { c.a.Load(dst, rgs, slotOff(r)+8) }

// cmpMem sets the flags for r - the 64 bits at [base + disp], by x6.
func (c *Compiler) cmpMem(r, base Reg, disp int32) {
	c.a.Load(x6, base, disp)
	c.a.Cmp(r, x6, true)
}

// isObject goes to miss where w is not an object's number word.
func (c *Compiler) isObject(w Reg, miss Label) {
	c.cmpMem(w, ctx, c.l.CtxObjBits)
	c.a.BCond(NE, miss)
}

// fconst is x = the int v, a number: FMOV's immediate where it has one,
// else made of the integer.
func (c *Compiler) fconst(x XReg, v int64) {
	a := &c.a
	if v == 0 {
		a.FMovToF(x, xzr)
		return
	}
	if imm, ok := a64.FloatImm(math.Float64bits(float64(v))); ok {
		a.FMovImm(x, imm)
		return
	}
	a.MovImm(x6, uint64(v))
	a.Scvtf(x, x6, true)
}

// testMarking goes to marking while the collector marks: the barrier flag
// the last return from Go read.
func (c *Compiler) testMarking(marking Label) { c.a.Cbnz(wbf, marking, false) }

// storeCall jumps to the context's routine at ctx+store, which stores x1
// at [x0] through the collector's barrier, its way back, cont, in x16;
// every register but the pinned ones, which the caller puts back from the
// context, is gone after it, and the barrier flag is read again.
func (c *Compiler) storeCall(cont Label) {
	a := &c.a
	a.AdrJump(x16, cont)
	a.Load(x17, ctx, c.l.CtxStore)
	a.Br(x17)
}

// link is lnk = back, the way back of a routine jumped to next.
func (c *Compiler) link(back Label) { c.a.AdrJump(lnk, back) }

// raw emits one instruction's word.
func (c *Compiler) raw(w uint32) {
	c.a.Data([]byte{byte(w), byte(w >> 8), byte(w >> 16), byte(w >> 24)})
}

// eorAsr63 is dst = n ^ (n >> 63), arithmetic: n's bits, negated where n
// is negative (EOR, shifted register).
func (c *Compiler) eorAsr63(dst, n Reg) {
	c.raw(0xCA800000 | uint32(n)<<16 | 63<<10 | uint32(n)<<5 | uint32(dst))
}

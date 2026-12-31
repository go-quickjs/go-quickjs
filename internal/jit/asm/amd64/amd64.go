// Package amd64 encodes the x86-64 instructions the JIT emits, one function
// per instruction form. It knows nothing of JavaScript or of Go's register
// conventions; callers keep to those (internal/jit/mir). Every form is tested
// against an independent disassembler in internal/jit/verify.
package amd64

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/zone"
)

// Reg is a general-purpose register, in the hardware's numbering.
type Reg uint8

const (
	RAX Reg = iota
	RCX
	RDX
	RBX
	RSP
	RBP
	RSI
	RDI
	R8
	R9
	R10
	R11
	R12
	R13
	R14
	R15
)

// XReg is an SSE register, X0 to X15.
type XReg uint8

// Cond is a condition code, in the hardware's numbering.
type Cond uint8

const (
	CondO  Cond = 0x0
	CondNO Cond = 0x1
	CondB  Cond = 0x2 // below, unsigned <; also carry
	CondAE Cond = 0x3
	CondE  Cond = 0x4
	CondNE Cond = 0x5
	CondBE Cond = 0x6
	CondA  Cond = 0x7
	CondS  Cond = 0x8
	CondNS Cond = 0x9
	CondP  Cond = 0xA // parity: an unordered (NaN) comparison
	CondNP Cond = 0xB
	CondL  Cond = 0xC
	CondGE Cond = 0xD
	CondLE Cond = 0xE
	CondG  Cond = 0xF
)

// Invert returns the opposite condition.
func (c Cond) Invert() Cond { return c ^ 1 }

// Label is a position in the code, bound once.
type Label int

// Asm accumulates code. Branches to labels are patched by Finish, which
// shortens those that reach their labels with a byte's displacement.
type Asm struct {
	buf    []byte
	labels []label
	fixups []fixup
	// nopAligns are the indices in fixups of AlignNops' alignments, in
	// order: their padding is NOPs alone.
	nopAligns []int32
	// short says which fixups' jumps Finish shortened. before is, for
	// each fixup and one past the last, how many bytes the fixups before
	// it remove -- a jump shortened, an alignment's padding cut -- where a
	// label whose first fixup it is, and any position up to its jump,
	// moves back by (removedThrough, Moved): read once for each fixup and
	// each label, a search of the removers had been a third of a compile's
	// encoding. Made only where Finish moves code, empty where it moves
	// none; its rounds count in it first (Finish).
	short  []bool
	before []int32
	// open, openQ, sums and dists are Finish's tables, their memory kept
	// for the next function's. open is the jumps that do not fit a byte's
	// displacement as they are but may once others are shortened, by
	// fixup and then, for its rounds, by place in openQ's list; openQ that
	// list, the jumps shortened and those open, by fixup, in order; sums,
	// by place, what those before each remove; and dists the open jumps'
	// displacements and the lists of the jumps each round shortens.
	open, openQ, sums, dists []int32
	// Steps counts Finish's steps in the loops whose length is not the
	// fixups': its rounds' walks -- the first's of the jumps shortened and
	// open, each after it of the jumps open and those the round before
	// shortened, and of each of those between an open jump and its label
	// -- and PadJCC's rounds (finishPadJCC), each the fixups it walks
	// again and the jumps shortened it checks. A caller that times its
	// compiles adds them to the encoding's (mir's Times).
	Steps int
	// aligned says the code has alignments (Align).
	aligned bool
	// finished says Finish has made the code: a label's place is then
	// where movedPast says.
	finished bool
	// Sized has each jump's length chosen as it is emitted, Finish then
	// only patching displacements: a jump to a bound label is as short as
	// its displacement allows, a jump to one not yet bound a 32-bit one,
	// and JmpNear's and JccNear's a byte's, the emitter knowing its label
	// near. Alignments are padded as emitted. A compiler that makes code
	// often and fast -- the baseline tier's -- is made so: Finish's rounds
	// of shortening had been a fifth of its compile.
	Sized bool
	// KeepDisp has a bit for each register whose operands have a displacement
	// even of 0, of a byte: for code that one Stamp makes for every slot off
	// the register.
	KeepDisp uint16
	// PadJCC pads jumps and conditional jumps in Finish so none crosses or
	// ends on a 32-byte boundary, mitigating the Intel Skylake/Coffee Lake
	// JCC erratum. MarkPadJCCEnd limits padding to fixups emitted before it
	// (the hot blocks, excluding cold stubs and routines).
	PadJCC       bool
	padJCCLoop   bool
	padJCCFixups int
	jccPad       []uint8
	// out is the code a padded Finish lays the padded code in; where the
	// buffers are the Go heap's it and buf trade places, each kept for
	// the next function, and padded is whether the last Finish wrote it.
	out                []byte
	padded             bool
	fuseStart, fuseEnd int32
	// z is the zone ReserveIn or ReserveInto took the buffers from, which
	// Ensure grows them within, nil where they are the Go heap's; given is
	// their capacities as last given, and outgrew latches any growth past
	// them before Ensure grows a buffer within z (OutgrewRoom).
	z       *zone.Zone
	given   struct{ buf, labels, fixups int }
	outgrew bool
	// Binds, where set, has each label appended as it is bound, Leaves
	// where each jump through a register or memory and each return starts
	// (Len), and JumpLog each jump to a label, where it starts and its
	// label, as it is emitted: for a check of where the code's control
	// goes, which may set them for some stretches of the code alone.
	Binds   *[]Label
	Leaves  *[]int32
	JumpLog *[]Jump
	// AddrLog, where set, has each label whose address the code takes
	// (LeaLabel) appended, with where that starts.
	AddrLog *[]Jump
}

// Jump is a jump to a label that JumpLog noted: where its instruction
// starts, and the label.
type Jump struct {
	At int32
	L  Label
}

// branch notes a jump to l, its instruction at at (JumpLog): out of
// line, so that the jumps' emission stays as small as it was where no log
// is kept.
//
//go:noinline
func (a *Asm) branch(at int, l Label) {
	*a.JumpLog = append(*a.JumpLog, Jump{int32(at), l})
}

// Always reports whether the jump that starts at at, as JumpLog has it, is one
// without a condition.
func (a *Asm) Always(at int) bool { return a.buf[at] == 0xE9 || a.buf[at] == 0xEB }

// leave notes a jump through a register or memory, or a return (Leaves).
func (a *Asm) leave() {
	if a.Leaves != nil {
		*a.Leaves = append(*a.Leaves, int32(len(a.buf)))
	}
}

// Jumps calls fn with each jump to a label emitted so far, in order: where
// its instruction starts, as Len said before it was emitted, and its label.
func (a *Asm) Jumps(fn func(at int, l Label)) {
	for _, f := range a.fixups {
		if k := uint8(f.kn); k != fixLea && k != fixAlign {
			fn(int(f.start), Label(f.label))
		}
	}
}

// label is a label's place: its offset, or -1 while unbound, and the
// index of the first fixup at or past it, noted as it is bound (Bind) --
// what the jumps before that remove moves it by. Kept together, as Finish
// reads them, in what the offset alone had taken.
type label struct{ pos, first int32 }

type fixup struct {
	// at is where the rel32 is, or an alignment's padding starts, and
	// start where its instruction starts (at less opLens'), kept so that
	// Finish's walks over the fixups compute it at none of them: positions
	// in a function's code, which a rel32 reaches across (Finish), as 32
	// bits each, the fixup sixteen bytes, where 24 had been.
	start, at int32
	label     int32
	// kn is the fixup's kind and, past its low byte, an alignment's n
	// (kind, align): four fields, which the compiler keeps in registers
	// as it makes a fixup -- of five, it made it on the stack, a store
	// for each field, and copied it out by one load of all sixteen
	// bytes, which the processor could not take from the stores it
	// waited on: each jump's emission stalled on it, and fix was the
	// costliest line of the code's emission.
	kn uint16
}

// kind is the fixup's kind.
func (f fixup) kind() uint8 { return uint8(f.kn) }

// align is an alignment's n.
func (f fixup) align() uint8 { return uint8(f.kn >> 8) }

// fix notes a fixup of kind to l, its rel32 or padding at the end of the
// code so far.
func (a *Asm) fix(l Label, kind, n uint8) { a.fixAt(l, kind, n, len(a.buf)) }

// fixAt is fix of a displacement or padding at at.
func (a *Asm) fixAt(l Label, kind, n uint8, at int) {
	f := fixup{start: int32(at - int(opLens[kind&7])), at: int32(at), label: int32(l), kn: uint16(kind) | uint16(n)<<8}
	if fi := len(a.fixups); fi < cap(a.fixups) {
		a.fixups = a.fixups[:fi+1]
		a.fixups[fi] = f
		return
	}
	a.fixups = append(a.fixups, f)
}

// The fixups' kinds: a lea's displacement, which stays 32 bits, a jump's
// or a conditional jump's, which Finish shortens where it can -- to two
// bytes from five and from six -- an alignment's padding, a jump's and a
// conditional jump's of a byte's displacement from the first (JmpNear,
// JccNear), and a jump's and a conditional jump's of 32 bits that Finish
// never shortens (Sized). Their values are relied on: fixJmp and fixJcc
// are 1 and 2, so that a jump Finish may shorten is one whose kind less
// fixJmp is at most 1 and loses its kind plus 2 bytes shortened (3 of
// a jump's five, 4 of a conditional jump's six); fixJmp8 and fixJcc8 are
// 4 and 5, so that a kind is either where kind&^1 is fixJmp8.
const (
	fixLea uint8 = iota
	fixJmp
	fixJcc
	fixAlign
	fixJmp8
	fixJcc8
	fixJmp32
	fixJcc32
)

// opLens is how many bytes precede a fixup's displacement, by its kind, for
// fix: a table, which costs the inliner less than a switch would, as a
// jump's emission, which calls fix, is inlined where it is emitted.
var opLens = [8]uint8{fixLea: 3, fixJmp: 1, fixJcc: 2, fixAlign: 0, fixJmp8: 1, fixJcc8: 1, fixJmp32: 1, fixJcc32: 2}

// Len is the number of bytes emitted so far.
func (a *Asm) Len() int { return len(a.buf) }

// Counts is how many labels and fixups the code has so far.
func (a *Asm) Counts() (labels, fixups int) { return len(a.labels), len(a.fixups) }

// Reset empties the assembler for the next function, keeping its memory.
func (a *Asm) Reset() {
	a.buf, a.labels, a.fixups = a.buf[:0], a.labels[:0], a.fixups[:0]
	a.nopAligns = a.nopAligns[:0]
	a.short, a.before = a.short[:0], a.before[:0]
	a.open, a.openQ, a.sums, a.dists = a.open[:0], a.openQ[:0], a.sums[:0], a.dists[:0]
	a.Steps = 0
	a.aligned, a.finished = false, false
	a.padJCCLoop, a.padded = false, false
	a.padJCCFixups = 0
	a.fuseStart, a.fuseEnd = 0, -1
	a.Binds, a.Leaves, a.JumpLog, a.AddrLog = nil, nil, nil, nil
}

// Reserve makes room, where there is less, for code of n bytes, labels
// labels and fixups fixups, which a function about to be emitted is
// known to need about: each buffer made at once, of that or of twice what
// it was, not grown a doubling at a time by its appends.
func (a *Asm) Reserve(n, labels, fixups int) {
	if a.z != nil {
		// Off a zone's buffers, which its next Reset takes back.
		a.Drop()
	}
	if cap(a.buf) < n {
		a.buf = append(make([]byte, 0, max(n, 2*cap(a.buf))), a.buf...)
	}
	if cap(a.labels) < labels {
		a.labels = append(make([]label, 0, max(labels, 2*cap(a.labels))), a.labels...)
	}
	if cap(a.fixups) < fixups {
		a.fixups = append(make([]fixup, 0, max(fixups, 2*cap(a.fixups))), a.fixups...)
	}
}

// ReserveIn is Reserve with the buffers taken from z, made anew from it
// for each function, which must not outlive z's next Reset: memory the
// collector neither counts nor scans (zone). The caller keeps them
// within their room as it goes (Ensure), each grown within z where it has
// less than the caller asks for: an append past a buffer's room would make
// it again in the Go heap (OutgrewRoom).
func (a *Asm) ReserveIn(z *zone.Zone, n, labels, fixups int) {
	a.z = z
	a.outgrew = false
	a.buf = zone.Alloc[byte](z, n)
	a.labels = zone.Alloc[label](z, labels)
	a.fixups = zone.Alloc[fixup](z, fixups)
	a.noteRoom()
}

// ReserveInto is ReserveIn with the code made in buf's room, a buffer of
// the caller's, which must not be written while the assembler holds it.
// The code stays in buf's memory, and Finish returns it there, unless
// Ensure grows it, which copies it into z.
func (a *Asm) ReserveInto(z *zone.Zone, buf []byte, labels, fixups int) {
	a.z = z
	a.outgrew = false
	a.buf = buf[:0]
	a.labels = zone.Alloc[label](z, labels)
	a.fixups = zone.Alloc[fixup](z, fixups)
	a.noteRoom()
}

// HasRoom reports whether the buffers ReserveIn or ReserveInto gave have
// room for n more bytes of code, labels more labels and fixups more
// fixups: Ensure's own test, true where Ensure would grow none. Buffers
// of the Go heap, which their appends grow, always have.
func (a *Asm) HasRoom(n, labels, fixups int) bool {
	return a.z == nil || ((cap(a.buf)-len(a.buf)-n)|(cap(a.labels)-len(a.labels)-labels)|(cap(a.fixups)-len(a.fixups)-fixups)) >= 0
}

// Ensure has the buffers ReserveIn or ReserveInto gave room for n more
// bytes of code, labels more labels and fixups more fixups, each grown
// within its zone where it has less (zone.Grow): the caller asks for what
// the code it emits next may need at most -- an instruction's, a piece's
// -- so that no append makes a buffer again in the Go heap. Its buffers are
// grown in place of a check at every byte, which the encoders' appends,
// inlined, could not afford. A buffer given by its caller (ReserveInto) is
// copied into the zone. It grows where HasRoom reports false, the same
// test.
func (a *Asm) Ensure(n, labels, fixups int) {
	if a.z != nil && ((cap(a.buf)-len(a.buf)-n)|(cap(a.labels)-len(a.labels)-labels)|(cap(a.fixups)-len(a.fixups)-fixups)) < 0 {
		a.ensureSlow(n, labels, fixups)
	}
}

// ensureSlow is Ensure where a buffer has less room than asked, out of
// line so that Ensure is its test alone. A buffer an append made again in
// the Go heap since noteRoom no longer has the capacity given: that is
// latched in outgrew first, since the growth within z and noteRoom after
// it would hide it from OutgrewRoom.
//
//go:noinline
func (a *Asm) ensureSlow(n, labels, fixups int) {
	if cap(a.buf) != a.given.buf || cap(a.labels) != a.given.labels || cap(a.fixups) != a.given.fixups {
		a.outgrew = true
	}
	if cap(a.buf)-len(a.buf) < n {
		a.buf = zone.Grow(a.z, a.buf, n)
	}
	if cap(a.labels)-len(a.labels) < labels {
		a.labels = zone.Grow(a.z, a.labels, labels)
	}
	if cap(a.fixups)-len(a.fixups) < fixups {
		a.fixups = zone.Grow(a.z, a.fixups, fixups)
	}
	a.noteRoom()
}

// noteRoom notes the buffers' capacities, which OutgrewRoom compares.
func (a *Asm) noteRoom() {
	a.given.buf, a.given.labels, a.given.fixups = cap(a.buf), cap(a.labels), cap(a.fixups)
}

// OutgrewRoom reports whether a buffer of the zone's outgrew its room
// since ReserveIn, ReserveInto or the last Ensure gave it, and was made
// again in the Go heap: an append past what its caller made room for.
func (a *Asm) OutgrewRoom() bool {
	return a.z != nil && (a.outgrew || cap(a.buf) != a.given.buf || cap(a.labels) != a.given.labels || cap(a.fixups) != a.given.fixups)
}

// LetGo lets go of the last function's code, which whoever has it keeps: its
// buffer may be the caller's (ReserveInto), and goes back when that likes.
func (a *Asm) LetGo() { a.buf = nil }

// HoldsCode reports whether the assembler has a buffer for code.
func (a *Asm) HoldsCode() bool { return a.buf != nil }

// Drop lets go of the assembler's buffers, a zone's memory given back.
func (a *Asm) Drop() { a.buf, a.labels, a.fixups, a.z, a.outgrew = nil, nil, nil, nil, false }

// Bytes is the memory the assembler keeps for the next function: the
// padded code's buffer and table too (out, jccPad), which a padded
// Finish keeps as it keeps buf.
func (a *Asm) Bytes() int {
	return cap(a.buf)*int(unsafe.Sizeof(a.buf[:1][0])) + cap(a.labels)*int(unsafe.Sizeof(label{})) + cap(a.fixups)*int(unsafe.Sizeof(fixup{})) +
		cap(a.short) + cap(a.before)*4 +
		(cap(a.open)+cap(a.openQ)+cap(a.sums)+cap(a.dists))*4 +
		cap(a.out) + cap(a.jccPad)
}

// Used is what of Bytes the last function used: its tables' lengths, and
// where Finish padded it, its code's length again, which the other of buf
// and out held, and the padding's table.
func (a *Asm) Used() int {
	n := len(a.buf)*int(unsafe.Sizeof(a.buf[:1][0])) + len(a.labels)*int(unsafe.Sizeof(label{})) + len(a.fixups)*int(unsafe.Sizeof(fixup{})) +
		len(a.short) + len(a.before)*4 +
		(len(a.open)+len(a.openQ)+len(a.sums)+len(a.dists))*4
	if a.padded {
		n += len(a.buf) + len(a.jccPad)
	}
	return n
}

// NewLabel makes an unbound label.
func (a *Asm) NewLabel() Label {
	a.labels = append(a.labels, label{pos: -1})
	return Label(len(a.labels) - 1)
}

// NewLabels makes n unbound labels, numbered from the one it returns.
func (a *Asm) NewLabels(n int) Label {
	first := len(a.labels)
	a.labels = slices.Grow(a.labels, n)[:first+n]
	for i := first; i < first+n; i++ {
		a.labels[i] = label{pos: -1}
	}
	return Label(first)
}

// boundTwice is the panic of a label bound already: which it is, and where
// it was bound first and now. Its text is made as it is read, so that Bind
// stays inlined.
type boundTwice struct {
	a *Asm
	l Label
}

func (b boundTwice) Error() string {
	return fmt.Sprintf("amd64: label %d of %d bound twice, at byte %d and at %d", b.l, len(b.a.labels), b.a.labels[b.l].pos, len(b.a.buf))
}

// Bind places l at the current position.
func (a *Asm) Bind(l Label) {
	p := &a.labels[l]
	if p.pos >= 0 {
		panic(boundTwice{a, l})
	}
	// The first fixup at or past it is the next one made: fixups are made
	// in their positions' order, each past the labels bound before it.
	p.pos, p.first = int32(len(a.buf)), int32(len(a.fixups))
	a.fuseEnd = -1
	if a.Binds != nil {
		*a.Binds = append(*a.Binds, l)
	}
}

// MarkPadJCCEnd marks the end of hot code for PadJCC: fixups emitted after
// this point (cold stubs and routines) are not padded off 32-byte boundaries.
// hasLoop reports whether the function has a loop or self-tail-call; large
// straight-line functions without one skip PadJCC to keep encode time low.
func (a *Asm) MarkPadJCCEnd(hasLoop bool) {
	if a.PadJCC {
		a.padJCCLoop = hasLoop
		a.padJCCFixups = len(a.fixups) + 1
		a.fuseEnd = -1
	}
}

func (a *Asm) noteFuse(start int) {
	if a.PadJCC && a.padJCCFixups == 0 {
		a.fuseStart, a.fuseEnd = int32(start), int32(len(a.buf))
	}
}

// Align pads the code to the next multiple of n bytes, n a power of two
// at most 128: it emits n-1 bytes now, of which Finish keeps as many as
// the code after them, its jumps shortened, needs -- one NOP, or, past
// nine bytes, a jump over the rest.
func (a *Asm) Align(n int) { a.align(n, false) }

// AlignNops is Align with padding of NOPs alone, never a jump over them:
// padding that code runs into, run on each entry, where a jump over NOPs
// would be a taken branch.
func (a *Asm) AlignNops(n int) { a.align(n, true) }

func (a *Asm) align(n int, nopsOnly bool) {
	if n <= 1 {
		return
	}
	if a.Sized {
		// Nothing before moves: padded now.
		if k := (n - len(a.buf)%n) % n; k < len(nops) {
			a.buf = append(a.buf, nops[k]...)
		} else {
			a.buf = append(a.buf, make([]byte, k)...)
			if nopsOnly {
				padNops(a.buf[len(a.buf)-k:])
			} else {
				pad(a.buf[len(a.buf)-k:])
			}
		}
		return
	}
	if nopsOnly {
		a.nopAligns = append(a.nopAligns, int32(len(a.fixups)))
	}
	end := a.NewLabel()
	a.fix(end, fixAlign, uint8(n))
	for range n - 1 {
		a.emit(0x90)
	}
	a.Bind(end)
	a.aligned = true
}

// padAlign fills b, the padding of the alignment that is fixup i: with
// NOPs alone where AlignNops laid it, else as pad does.
func (a *Asm) padAlign(i int, b []byte) {
	if len(a.nopAligns) != 0 && slices.Contains(a.nopAligns, int32(i)) {
		padNops(b)
		return
	}
	pad(b)
}

// nops are NOPs of 0 to 9 bytes.
var nops = [...][]byte{nil, {0x90}, {0x66, 0x90}, {0x0f, 0x1f, 0x00}, {0x0f, 0x1f, 0x40, 0x00},
	{0x0f, 0x1f, 0x44, 0x00, 0x00}, {0x66, 0x0f, 0x1f, 0x44, 0x00, 0x00},
	{0x0f, 0x1f, 0x80, 0x00, 0x00, 0x00, 0x00}, {0x0f, 0x1f, 0x84, 0x00, 0x00, 0x00, 0x00, 0x00},
	{0x66, 0x0f, 0x1f, 0x84, 0x00, 0x00, 0x00, 0x00, 0x00}}

// pad fills b with code that does nothing: one NOP of its length, or a
// jump over it.
func pad(b []byte) {
	if len(b) < len(nops) {
		copy(b, nops[len(b)])
		return
	}
	b[0], b[1] = 0xEB, byte(len(b)-2)
	for i := 2; i < len(b); i++ {
		b[i] = 0x90
	}
}

// padNops fills b with multi-byte NOPs (no jumps), used by PadJCC so padding
// never introduces a new branch.
func padNops(b []byte) {
	for len(b) > 0 {
		k := min(len(b), len(nops)-1)
		copy(b[:k], nops[k])
		b = b[k:]
	}
}

// Offset is a bound label's position: after Finish, in the code it made.
func (a *Asm) Offset(l Label) int {
	lb := a.labels[l]
	if a.finished && len(a.before) != 0 {
		return int(lb.pos) - int(a.before[lb.first])
	}
	return int(lb.pos)
}

// Finish patches every branch and returns the code. A jump whose label is
// within a byte's displacement of it is shortened, as an assembler relaxes
// branches: most of a function's jumps are to code near them -- a guard's
// to its exit's stub, a branch's over a block -- and a jump of four or five
// bytes' displacement had been an eighth of all the code. Shortening one
// only brings others' labels nearer, so jumps are shortened until no more
// can be. Positions taken before (Len) are where Moved says after. A
// jump to a label never bound is its caller's bug, not a code it cannot
// make: Finish panics, as Bind does on a label bound twice, so that a
// compile's recovery reports it as a crash rather than a refusal.
func (a *Asm) Finish() ([]byte, error) {
	if len(a.buf) > math.MaxInt32 {
		// Past a rel32's reach, which every position the fixups keep is
		// within otherwise.
		return nil, fmt.Errorf("amd64: %d bytes of code, past a rel32's reach", len(a.buf))
	}
	if a.Sized && !a.aligned {
		return a.finishSized()
	}
	if a.PadJCC {
		// A core with the JCC erratum (abi.CPU's PadJCC): its hot jumps
		// are shortened with room to spare and padded (finishPadded).
		// Decided here once, the rest of Finish holds no padding's work.
		if code, done, err := a.finishPadded(); done {
			return code, err
		}
	}
	fixups := a.fixups
	labels := a.labels
	n := len(fixups)
	short := grow(a.short, n)
	a.short = short
	// Each label's index of the first fixup at or past it -- what the
	// jumps before that remove moves it by -- is noted as it is bound
	// (Bind), where a walk of the labels and the fixups had found it.
	// The first walk shortens each jump that fits a byte's displacement
	// with no other jump shortened, as most that may be shortened do. Of
	// the rest it keeps open those that may fit once others are: not a
	// jump too far for a byte's displacement even were every jump between
	// it and its label shortened, by four bytes at most each, which never
	// is, and is passed over from the first round on, as most -- a
	// guard's to its stub, past the function's blocks -- are. The rounds
	// after run only where a jump was shortened and another is open. A
	// jump that may be shortened is a fixJmp or a fixJcc, k-fixJmp at most
	// 1, and loses k+2 bytes shortened: their values, 1 and 2, give both.
	open := a.open[:0]
	anyShort := false
	for i, f := range fixups {
		lb := labels[f.label]
		at := int(lb.pos)
		if at < 0 {
			panic(fmt.Sprintf("amd64: label %d never bound", f.label))
		}
		k := f.kind()
		if uint(k-fixJmp) > 1 {
			continue
		}
		start := int(f.start)
		d := at - (start + 2)
		sh := int(k) + 2
		if at > start {
			d -= sh
		}
		if uint(d+128) <= 255 {
			short[i] = true
			anyShort = true
			continue
		}
		past := int(lb.first)
		dist, between := at-(start+2), past-i-1
		if dist < 0 {
			dist, between = -dist, i-past
		}
		if dist-4*max(between, 0)-4 <= 127 {
			open = append(open, int32(i))
		}
	}
	if anyShort && len(open) > 0 {
		// The rounds look at the jumps that remove bytes or may (cand, by
		// fixup, in openQ's memory): those shortened and those open, which
		// open holds from here by place in cand, each until it is
		// shortened. Only they remove bytes: what is removed before a
		// fixup is what those before it remove, a sum over them alone
		// (sums, by place in cand), and before is, for each fixup, how
		// many of them are before it, a label's by its first fixup. A
		// round shortens what fits as the round before left them; the
		// last shortens none.
		//
		// The first round takes each open jump's displacement from the
		// sums, made once; each round after takes off it only what the
		// jumps the round before shortened between the jump and its label
		// remove (dists), and so walks the jumps open and those just
		// shortened, not every jump shortened again: the sums made anew
		// at each round had made a round as long as cand, and code whose
		// jumps shorten in chains -- an addition's tests of its operands,
		// each a conditional jump to the one call, the farther fitting
		// only once the nearer are shortened -- took three of them, three
		// times the encoding's work of code that takes one. Each round
		// decides what the rounds as they had been decided, in the same
		// order: the code is the same.
		cand := a.openQ[:0]
		before := growUnclear(a.before, n+1)
		a.before = before
		oi := 0
		for i := range n {
			before[i] = int32(len(cand))
			if short[i] {
				cand = append(cand, int32(i))
			} else if oi < len(open) && int(open[oi]) == i {
				open[oi] = int32(len(cand))
				cand = append(cand, int32(i))
				oi++
			}
		}
		m := len(cand)
		before[n] = int32(m)
		sums := growUnclear(a.sums, m+1)
		a.sums = sums
		a.Steps += m + len(open)
		sum := int32(0)
		for q, j := range cand {
			sums[q] = sum
			if short[j] {
				sum += int32(fixups[j].kind()) + 2
			}
		}
		sums[m] = sum
		// dists holds each open jump's displacement, by its place in open,
		// and past them the jumps the last round shortened, by place in
		// cand, in order, and after those the ones this round shortens:
		// no jump is shortened twice, so both lists fit in open's length.
		dists := growUnclear(a.dists, 2*len(open))
		a.dists = dists
		news := dists[len(open):]
		last := 0
		kept := open[:0]
		for _, q := range open {
			i := int(cand[q])
			f := fixups[i]
			start := int(f.start)
			from := start + 2 - int(sums[q])
			to := int(labels[f.label].pos)
			d := to - int(sums[before[labels[f.label].first]]) - from
			if to > start {
				// A label past it comes nearer by what it loses itself.
				d -= int(f.kind()) + 2
			}
			if uint(d+128) <= 255 {
				short[i] = true
				news[last] = q
				last++
			} else {
				dists[len(kept)] = int32(d)
				kept = append(kept, q)
			}
		}
		open = kept
		for last > 0 && len(open) > 0 {
			// The jumps the last round shortened, by place in cand: k is
			// the first past the open jump's place q. A jump's label past
			// it (a place in cand past q) comes nearer by what those
			// between q and it remove, one before it by what those
			// between it and q remove.
			was := news[:last]
			made := last
			a.Steps += len(open) + last
			kept := open[:0]
			k := 0
			for x, q := range open {
				for k < len(was) && was[k] < q {
					k++
				}
				i := int(cand[q])
				f := fixups[i]
				d := int(dists[x])
				if to := before[labels[f.label].first]; to > q {
					for j := k; j < len(was) && was[j] < to; j++ {
						d -= int(fixups[cand[was[j]]].kind()) + 2
						a.Steps++
					}
				} else {
					for j := k - 1; j >= 0 && was[j] >= to; j-- {
						d += int(fixups[cand[was[j]]].kind()) + 2
						a.Steps++
					}
				}
				if uint(d+128) <= 255 {
					short[i] = true
					news[made] = q
					made++
				} else {
					dists[len(kept)] = int32(d)
					kept = append(kept, q)
				}
			}
			open = kept
			last = copy(news, news[last:made])
		}
		a.openQ = cand[:0]
	}
	a.open = open[:0]
	return a.lay(short, anyShort)
}

// lay is Finish's last step: the code laid with the jumps short marks
// shortened (anyShort: any is), every displacement written.
func (a *Asm) lay(short []bool, anyShort bool) ([]byte, error) {
	fixups := a.fixups
	labels := a.labels
	n := len(fixups)
	// Of the fixups' length: one check of it here, none in the walks.
	short = short[:n]
	if !anyShort && !a.aligned {
		// No jump shortened and no padding: no code moves, nothing is
		// removed (Moved), and each displacement is written where it is.
		a.before = a.before[:0]
		buf := a.buf
		for _, f := range fixups {
			at := int(f.at)
			to := int(labels[f.label].pos)
			if f.kind()&^1 == fixJmp8 {
				d := to - (at + 1)
				if uint(d+128) > 255 {
					return nil, fmt.Errorf("amd64: a near jump's label %d bytes away", d)
				}
				buf[at] = byte(int8(d))
				continue
			}
			binary.LittleEndian.PutUint32(buf[at:], uint32(int32(to-(at+4))))
		}
		a.finished = true
		return buf, nil
	}
	// How many bytes the fixups before each remove (before).
	before := growUnclear(a.before, n+1)
	a.before = before
	sum := 0
	if !a.aligned {
		// The shortened jumps.
		for i, f := range fixups {
			before[i] = int32(sum)
			if short[i] {
				sum += int(f.kind()) + 2
			}
		}
	} else {
		// The jumps shortened with every alignment's padding whole, each
		// keeps what the code after it, moved, needs: no shortened jump's
		// displacement grows. This walk is the one above, with the
		// paddings.
		for i, f := range fixups {
			before[i] = int32(sum)
			switch {
			case f.kind() == fixAlign:
				n := int(f.align())
				sum += n - 1 - (n-(int(f.at)-sum)%n)%n
			case short[i]:
				sum += int(f.kind()) + 2
			}
		}
	}
	before[n] = int32(sum)
	// The code is the buffer, moved down over what the shortened jumps
	// remove: what is written never passes what is still to be read, and
	// a jump's own bytes are read before they are written over.
	// Until the first jump shortened or padding cut, the code is where it
	// was, and is not copied onto itself. Only the jumps shortened and the
	// paddings remove bytes: the code is moved in stretches between them
	// -- moved past each fixup, seven in ten of which keep their length, a
	// copy's call had moved some seventeen bytes each. Every other fixup's
	// displacement, of 32 bits, is written where it is before its stretch
	// moves, which takes it along: nothing has been written there yet.
	// A label moves back by what the fixups before its first remove.
	buf, w, last := a.buf, 0, 0
	for i, f := range fixups {
		k := f.kind()
		if k != fixAlign && !short[i] {
			at := int(f.at)
			lb := labels[f.label]
			to := int(lb.pos) - int(before[lb.first])
			from := at - int(before[i])
			if k&^1 == fixJmp8 {
				d := to - (from + 1)
				if uint(d+128) > 255 {
					return nil, fmt.Errorf("amd64: a near jump's label %d bytes away", d)
				}
				buf[at] = byte(int8(d))
				continue
			}
			binary.LittleEndian.PutUint32(buf[at:], uint32(int32(to-(from+4))))
			continue
		}
		start := int(f.start)
		if w != last {
			w += copy(buf[w:], buf[last:start])
		} else {
			w = start
		}
		if k == fixAlign {
			n := int(f.align())
			k := (n - w%n) % n
			a.padAlign(i, buf[w:w+k])
			w, last = w+k, int(f.at)+n-1
			continue
		}
		lb := labels[f.label]
		to := int(lb.pos) - int(before[lb.first])
		if k == fixJmp {
			buf[w], buf[w+1] = 0xEB, byte(int8(to-(w+2)))
		} else {
			cc := buf[start+1] & 0x0F
			buf[w], buf[w+1] = 0x70|cc, byte(int8(to-(w+2)))
		}
		w += 2
		last = int(f.at) + 4
	}
	if w != last {
		w += copy(buf[w:], buf[last:])
	} else {
		w = len(buf)
	}
	a.buf, a.finished = buf[:w], true
	return a.buf, nil
}

// finishPadded is Finish where PadJCC is set: done false where the
// function pads nothing (no loop and more than 16 hot jumps), Finish's
// own path then making it. Its hot jumps, those before MarkPadJCCEnd's
// mark (padN), are shortened only with 16 bytes to spare, which the
// padding may take; the rest as Finish's are, by the same rounds, which
// TestFinishPaddedShortensAsFinish holds to Finish's answer where no jump
// is hot.
func (a *Asm) finishPadded() (code []byte, done bool, err error) {
	fixups := a.fixups
	labels := a.labels
	n := len(fixups)
	padN := n
	if a.padJCCFixups > 0 && a.padJCCFixups-1 < n {
		padN = a.padJCCFixups - 1
	}
	// Only run PadJCC on functions with a loop/self-tail-call, small hot
	// bodies (<= 16 fixups), or when MarkPadJCCEnd was not called (tests).
	padActive := a.PadJCC && (a.padJCCFixups == 0 || a.padJCCLoop || padN <= 16)
	if !padActive {
		return nil, false, nil
	}
	short := grow(a.short, n)
	a.short = short
	open := a.open[:0]
	anyShort := false
	for i, f := range fixups {
		lb := labels[f.label]
		at := int(lb.pos)
		if at < 0 {
			panic(fmt.Sprintf("amd64: label %d never bound", f.label))
		}
		k := f.kind()
		if uint(k-fixJmp) > 1 {
			continue
		}
		shortLo, shortSpan := 128, uint(255)
		if i < padN {
			shortLo, shortSpan = 112, uint(223)
		}
		start := int(f.start)
		d := at - (start + 2)
		sh := int(k) + 2
		if at > start {
			d -= sh
		}
		if uint(d+shortLo) <= shortSpan {
			short[i] = true
			anyShort = true
			continue
		}
		past := int(lb.first)
		dist, between := at-(start+2), past-i-1
		if dist < 0 {
			dist, between = -dist, i-past
		}
		if dist-4*max(between, 0)-4 <= shortLo-1 {
			open = append(open, int32(i))
		}
	}
	if anyShort && len(open) > 0 {
		// The rounds look at the jumps that remove bytes or may (cand, by
		// fixup, in openQ's memory): those shortened and those open, which
		// open holds from here by place in cand, each until it is
		// shortened. Only they remove bytes: what is removed before a
		// fixup is what those before it remove, a sum over them alone
		// (sums, by place in cand), and before is, for each fixup, how
		// many of them are before it, a label's by its first fixup. A
		// round shortens what fits as the round before left them; the
		// last shortens none.
		//
		// The first round takes each open jump's displacement from the
		// sums, made once; each round after takes off it only what the
		// jumps the round before shortened between the jump and its label
		// remove (dists), and so walks the jumps open and those just
		// shortened, not every jump shortened again: the sums made anew
		// at each round had made a round as long as cand, and code whose
		// jumps shorten in chains -- an addition's tests of its operands,
		// each a conditional jump to the one call, the farther fitting
		// only once the nearer are shortened -- took three of them, three
		// times the encoding's work of code that takes one. Each round
		// decides what the rounds as they had been decided, in the same
		// order: the code is the same.
		cand := a.openQ[:0]
		before := growUnclear(a.before, n+1)
		a.before = before
		oi := 0
		for i := range n {
			before[i] = int32(len(cand))
			if short[i] {
				cand = append(cand, int32(i))
			} else if oi < len(open) && int(open[oi]) == i {
				open[oi] = int32(len(cand))
				cand = append(cand, int32(i))
				oi++
			}
		}
		m := len(cand)
		before[n] = int32(m)
		sums := growUnclear(a.sums, m+1)
		a.sums = sums
		a.Steps += m + len(open)
		sum := int32(0)
		for q, j := range cand {
			sums[q] = sum
			if short[j] {
				sum += int32(fixups[j].kind()) + 2
			}
		}
		sums[m] = sum
		// dists holds each open jump's displacement, by its place in open,
		// and past them the jumps the last round shortened, by place in
		// cand, in order, and after those the ones this round shortens:
		// no jump is shortened twice, so both lists fit in open's length.
		dists := growUnclear(a.dists, 2*len(open))
		a.dists = dists
		news := dists[len(open):]
		last := 0
		kept := open[:0]
		for _, q := range open {
			i := int(cand[q])
			f := fixups[i]
			start := int(f.start)
			from := start + 2 - int(sums[q])
			to := int(labels[f.label].pos)
			d := to - int(sums[before[labels[f.label].first]]) - from
			if to > start {
				// A label past it comes nearer by what it loses itself.
				d -= int(f.kind()) + 2
			}
			shortLo, shortSpan := 128, uint(255)
			if i < padN {
				shortLo, shortSpan = 112, uint(223)
			}
			if uint(d+shortLo) <= shortSpan {
				short[i] = true
				news[last] = q
				last++
			} else {
				dists[len(kept)] = int32(d)
				kept = append(kept, q)
			}
		}
		open = kept
		for last > 0 && len(open) > 0 {
			// The jumps the last round shortened, by place in cand: k is
			// the first past the open jump's place q. A jump's label past
			// it (a place in cand past q) comes nearer by what those
			// between q and it remove, one before it by what those
			// between it and q remove.
			was := news[:last]
			made := last
			a.Steps += len(open) + last
			kept := open[:0]
			k := 0
			for x, q := range open {
				for k < len(was) && was[k] < q {
					k++
				}
				i := int(cand[q])
				f := fixups[i]
				d := int(dists[x])
				if to := before[labels[f.label].first]; to > q {
					for j := k; j < len(was) && was[j] < to; j++ {
						d -= int(fixups[cand[was[j]]].kind()) + 2
						a.Steps++
					}
				} else {
					for j := k - 1; j >= 0 && was[j] >= to; j-- {
						d += int(fixups[cand[was[j]]].kind()) + 2
						a.Steps++
					}
				}
				shortLo, shortSpan := 128, uint(255)
				if i < padN {
					shortLo, shortSpan = 112, uint(223)
				}
				if uint(d+shortLo) <= shortSpan {
					short[i] = true
					news[made] = q
					made++
				} else {
					dists[len(kept)] = int32(d)
					kept = append(kept, q)
				}
			}
			open = kept
			last = copy(news, news[last:made])
		}
		a.openQ = cand[:0]
	}
	a.open = open[:0]
	if code, ok, err := a.finishPadJCC(short, false); ok || err != nil {
		return code, true, err
	}
	code, err = a.lay(short, anyShort)
	return code, true, err
}

// finishPadJCC is Finish with PadJCC enabled: every hot jump and conditional
// jump that would cross or end on a 32-byte boundary is preceded by a
// multi-byte NOP so it starts at offset 0 mod 32. It returns ok false,
// short unchanged, when no hot fixup needs padding, so that Finish takes
// its own path; force makes the code whatever it finds, for a second
// pass whose short no longer holds what Finish decided.
func (a *Asm) finishPadJCC(short []bool, force bool) ([]byte, bool, error) {
	fixups := a.fixups
	labels := a.labels
	n := len(fixups)
	padN := n
	if a.padJCCFixups > 0 && a.padJCCFixups-1 < n {
		padN = a.padJCCFixups - 1
	}
	before := growUnclear(a.before, n+1)
	a.before = before
	jccPad := growUnclear(a.jccPad, padN)
	a.jccPad = jccPad

	shortIdx := a.open[:0]
	first := 0
	anyPad := false
	for round := 0; ; round++ {
		sum := 0
		if first > 0 {
			sum = int(before[first])
		} else {
			anyPad = false
		}
		for i := first; i < padN; i++ {
			f := fixups[i]
			before[i] = int32(sum)
			k := f.kind()
			if k == fixAlign {
				jccPad[i] = 0
				al := int(f.align())
				cur := int(f.at) - sum
				sum += al - 1 - (al-cur%al)%al
				continue
			}
			if k == fixLea {
				jccPad[i] = 0
				continue
			}
			sh := short[i]
			if round == 0 && sh {
				shortIdx = append(shortIdx, int32(i))
			}
			var blen int
			if sh || k&^1 == fixJmp8 {
				blen = 2
			} else if k == fixJmp || k == fixJmp32 {
				blen = 5
			} else {
				blen = 6
			}
			fl := 0
			if k == fixJcc || k == fixJcc8 || k == fixJcc32 {
				fl = int(f.align())
			}
			pos := int(f.start) - fl - sum
			end := pos + fl + blen
			if pos>>5 != (end-1)>>5 || end&31 == 0 {
				p := 32 - pos&31
				jccPad[i] = uint8(p)
				sum -= p
				anyPad = true
			} else {
				jccPad[i] = 0
			}
			if sh {
				sum += int(k) + 2
			}
		}
		before[padN] = int32(sum)
		a.Steps += padN - first + len(shortIdx)
		if !anyPad && !force {
			a.open = shortIdx[:0]
			return nil, false, nil
		}
		firstChanged := padN
		kept := shortIdx[:0]
		for _, idx := range shortIdx {
			i := int(idx)
			f := fixups[i]
			lb := labels[f.label]
			if int(lb.first) > padN {
				// Forward jump into cold code: never padded past padN;
				// handled once after the hot loop settles.
				kept = append(kept, idx)
				continue
			}
			from := int(f.start) - int(before[i]) + int(jccPad[i]) + 2
			to := int(lb.pos) - int(before[lb.first])
			if uint(to-from+128) > 255 {
				short[i] = false
				if i < firstChanged {
					firstChanged = i
				}
			} else {
				kept = append(kept, idx)
			}
		}
		shortIdx = kept
		if firstChanged == padN {
			break
		}
		first = firstChanged
	}
	// Cold fixups (padN..n-1): no JCC padding, only alignments and shortened jumps.
	// Interior hot padding or an earlier cold jump losing rel8 shortening can
	// push a cold jump past rel8 range, so converge short[padN..n-1] here.
	for {
		a.Steps += 2 * (n - padN)
		sum := int(before[padN])
		if !a.aligned {
			for i := padN; i < n; i++ {
				before[i] = int32(sum)
				if short[i] {
					sum += int(fixups[i].kind()) + 2
				}
			}
		} else {
			for i := padN; i < n; i++ {
				before[i] = int32(sum)
				f := fixups[i]
				if f.kind() == fixAlign {
					al := int(f.align())
					cur := int(f.at) - sum
					sum += al - 1 - (al-cur%al)%al
				} else if short[i] {
					sum += int(f.kind()) + 2
				}
			}
		}
		before[n] = int32(sum)
		coldOverflow := false
		for i := padN; i < n; i++ {
			if !short[i] {
				continue
			}
			f := fixups[i]
			lb := labels[f.label]
			from := int(f.start) - int(before[i]) + 2
			to := int(lb.pos) - int(before[lb.first])
			if uint(to-from+128) > 255 {
				short[i] = false
				coldOverflow = true
			}
		}
		if !coldOverflow {
			break
		}
	}
	// Verify any hot short jump whose target is past padN (rare: right at the
	// hot/cold boundary). If one overflows, un-shorten it and recompute once.
	overflow := false
	for _, idx := range shortIdx {
		i := int(idx)
		f := fixups[i]
		lb := labels[f.label]
		if int(lb.first) <= padN {
			continue
		}
		from := int(f.start) - int(before[i]) + int(jccPad[i]) + 2
		to := int(lb.pos) - int(before[lb.first])
		if uint(to-from+128) > 255 {
			short[i] = false
			overflow = true
		}
	}
	a.open = shortIdx[:0]
	if overflow {
		// Rare boundary case: re-run with padN == n so everything settles.
		// Jumps were lengthened since Finish shortened them, which its own
		// path, checking no short jump's reach, cannot take: the second
		// pass makes the code even where nothing is padded.
		saved := a.padJCCFixups
		a.padJCCFixups = 0
		res, ok, err := a.finishPadJCC(short, true)
		a.padJCCFixups = saved
		return res, ok, err
	}

	outLen := len(a.buf) - int(before[n])
	out := growUnclear(a.out, outLen)
	buf, w, last := a.buf, 0, 0
	for i := 0; i < padN; i++ {
		f := fixups[i]
		k := f.kind()
		p := int(jccPad[i])
		sh := short[i]
		if k != fixAlign && p == 0 && !sh {
			at := int(f.at)
			lb := labels[f.label]
			to := int(lb.pos) - int(before[lb.first])
			from := at - int(before[i])
			if k&^1 == fixJmp8 {
				d := to - (from + 1)
				if uint(d+128) > 255 {
					return nil, false, fmt.Errorf("amd64: a near jump's label %d bytes away", d)
				}
				buf[at] = byte(int8(d))
			} else {
				binary.LittleEndian.PutUint32(buf[at:at+4], uint32(int32(to-(from+4))))
			}
			continue
		}
		start := int(f.start)
		if k == fixAlign {
			if last < start {
				w += copy(out[w:], buf[last:start])
			}
			al := int(f.align())
			ap := (al - w%al) % al
			if ap > 9 && w&31 >= 30 {
				// Keep the alignment's short jump off a 32-byte boundary.
				np := 32 - w&31
				padNops(out[w : w+np])
				a.padAlign(i, out[w+np:w+ap])
			} else {
				a.padAlign(i, out[w:w+ap])
			}
			w, last = w+ap, int(f.at)+al-1
			continue
		}
		fl := 0
		if k == fixJcc || k == fixJcc8 || k == fixJcc32 {
			fl = int(f.align())
		}
		fstart := start - fl
		if last < fstart {
			w += copy(out[w:], buf[last:fstart])
		}
		if p != 0 {
			padNops(out[w : w+p])
			w += p
		}
		if fl != 0 {
			w += copy(out[w:], buf[fstart:start])
		}
		lb := labels[f.label]
		to := int(lb.pos) - int(before[lb.first])
		if sh {
			if k == fixJmp {
				out[w], out[w+1] = 0xEB, byte(int8(to-(w+2)))
			} else {
				cc := buf[start+1] & 0x0F
				out[w], out[w+1] = 0x70|cc, byte(int8(to-(w+2)))
			}
			w, last = w+2, int(f.at)+4
			continue
		}
		at := int(f.at)
		w += copy(out[w:], buf[start:at])
		if k&^1 == fixJmp8 {
			d := to - (w + 1)
			if uint(d+128) > 255 {
				return nil, false, fmt.Errorf("amd64: a near jump's label %d bytes away", d)
			}
			out[w] = byte(int8(d))
			w, last = w+1, at+1
			continue
		}
		binary.LittleEndian.PutUint32(out[w:w+4], uint32(int32(to-(w+4))))
		w, last = w+4, at+4
	}
	for i := padN; i < n; i++ {
		f := fixups[i]
		k := f.kind()
		if k != fixAlign && !short[i] {
			at := int(f.at)
			lb := labels[f.label]
			to := int(lb.pos) - int(before[lb.first])
			from := at - int(before[i])
			if k&^1 == fixJmp8 {
				d := to - (from + 1)
				if uint(d+128) > 255 {
					return nil, false, fmt.Errorf("amd64: a near jump's label %d bytes away", d)
				}
				buf[at] = byte(int8(d))
			} else {
				binary.LittleEndian.PutUint32(buf[at:at+4], uint32(int32(to-(from+4))))
			}
			continue
		}
		start := int(f.start)
		if last < start {
			w += copy(out[w:], buf[last:start])
		}
		if k == fixAlign {
			al := int(f.align())
			ap := (al - w%al) % al
			a.padAlign(i, out[w:w+ap])
			w, last = w+ap, int(f.at)+al-1
			continue
		}
		lb := labels[f.label]
		to := int(lb.pos) - int(before[lb.first])
		if k == fixJmp {
			out[w], out[w+1] = 0xEB, byte(int8(to-(w+2)))
		} else {
			cc := buf[start+1] & 0x0F
			out[w], out[w+1] = 0x70|cc, byte(int8(to-(w+2)))
		}
		w, last = w+2, int(f.at)+4
	}
	if last < len(buf) {
		w += copy(out[w:], buf[last:])
	}
	if a.z == nil {
		a.buf, a.out = out[:w], buf[:0]
	} else {
		a.out = out
		if w > len(a.buf) {
			a.Ensure(w-len(a.buf), 0, 0)
		}
		if cap(a.buf) < w {
			a.buf = make([]byte, w)
		} else {
			a.buf = a.buf[:w]
		}
		copy(a.buf, out[:w])
	}
	a.finished, a.padded = true, true
	return a.buf, true, nil
}

// finishSized is Finish of Sized code, whose jumps' lengths were chosen as
// they were emitted: no code moves, and each displacement is patched where
// it is.
func (a *Asm) finishSized() ([]byte, error) {
	buf := a.buf
	labels := a.labels
	fixups := a.fixups
	for i := range fixups {
		f := &fixups[i]
		pos := labels[f.label].pos
		if pos < 0 {
			panic(fmt.Sprintf("amd64: label %d never bound", f.label))
		}
		at := int(f.at)
		if uint8(f.kn)&^1 != fixJmp8 {
			binary.LittleEndian.PutUint32(buf[at:at+4], uint32(int32(int(pos)-(at+4))))
			continue
		}
		d := int(pos) - (at + 1)
		if uint(d+128) > 255 {
			return nil, fmt.Errorf("%w: %d bytes away", ErrNearJump, d)
		}
		buf[at] = byte(int8(d))
	}
	a.finished = true
	return buf, nil
}

// ErrNearJump is Finish's error where a jump of a byte's displacement
// (JmpNear, JccNear) is further from its label.
var ErrNearJump = errors.New("amd64: a near jump's label is too far")

// grow is s with n elements, cleared, from its memory where it has room.
func grow[T any](s []T, n int) []T {
	if cap(s) < n {
		return make([]T, n, n+n/4)
	}
	s = s[:n]
	clear(s)
	return s
}

// growUnclear is grow without the clearing: s with n elements, holding
// what they held, for a table whose every element Finish writes before
// it reads it.
func growUnclear[T any](s []T, n int) []T {
	if cap(s) < n {
		return make([]T, n, n+n/4)
	}
	return s[:n]
}

// after is the index of the first fixup whose jump starts at or past at.
func (a *Asm) after(at int) int {
	lo, hi := 0, len(a.fixups)
	for lo < hi {
		m := int(uint(lo+hi) >> 1)
		if f := a.fixups[m]; int(f.start) < at {
			lo = m + 1
		} else {
			hi = m
		}
	}
	return lo
}

// movedPast is where position at, before Finish, is in the code it returns,
// i the index of the first fixup at or past it: a position is never inside
// a jump, so it moves back by what the jumps before it remove.
func (a *Asm) movedPast(at, i int) int {
	if i == 0 {
		// Before the first jump: where it was.
		return at
	}
	return at - a.removedThrough(i-1)
}

// removedThrough is how many bytes the fixups up to i, it included, remove
// (before): 0 in Sized code, whose jumps Finish never shortens, or where
// nothing is removed.
func (a *Asm) removedThrough(i int) int {
	if len(a.before) == 0 {
		return 0
	}
	return int(a.before[i+1])
}

// moved is movedPast, the fixup found.
func (a *Asm) moved(at int) int { return a.movedPast(at, a.after(at)) }

// Moved is where position at, a Len taken before Finish, is in the code
// Finish returned.
func (a *Asm) Moved(at int) int { return a.moved(at) }

// emit, emit2 and emit3 append one, two and three bytes: appends of a
// fixed number, which the compiler makes a capacity check and stores, not
// a variadic append's copy of a slice made for it.
func (a *Asm) emit(b byte) { a.buf = append(a.buf, b) }

func (a *Asm) emit2(b0, b1 byte) { a.buf = append(a.buf, b0, b1) }

// Ud2 is a trap: code that must never run.
func (a *Asm) Ud2() { a.emit2(0x0F, 0x0B) }

// Fill emits n bytes that trap (INT3), which no code runs into.
func (a *Asm) Fill(n int) {
	a.Ensure(n, 0, 0)
	for range n {
		a.emit(0xCC)
	}
	a.fuseEnd = -1
}

func (a *Asm) emit3(b0, b1, b2 byte) { a.buf = append(a.buf, b0, b1, b2) }

func (a *Asm) imm32(v int32) { a.buf = binary.LittleEndian.AppendUint32(a.buf, uint32(v)) }

// rex emits a REX prefix when one is needed: w for 64-bit operands, r for
// the ModRM reg field, b for the r/m (or base) field. force emits one even
// without bits, so that SPL, BPL, SIL and DIL are byte registers rather
// than AH, CH, DH and BH.
func (a *Asm) rex(w bool, r, b byte, force bool) {
	v := byte(0x40)
	if w {
		v |= 8
	}
	if r&8 != 0 {
		v |= 4
	}
	if b&8 != 0 {
		v |= 1
	}
	if v != 0x40 || force {
		a.emit(v)
	}
}

// modrmRR is ModRM for two registers.
func (a *Asm) modrmRR(reg, rm byte) { a.emit(0xC0 | (reg&7)<<3 | rm&7) }

// modrmMem is ModRM (and SIB) for [base + disp]: no displacement where it is
// 0, but of RBP and R13, which have no such form; a byte where it fits, as most
// of a frame's slots' do; else four. RSP and R12 as a base need a SIB byte.
//
// KeepDisp has some registers' operands take a byte all the same.
//
// A byte of 0 is not only a byte: the op cache takes an instruction with a
// displacement as a longer one, and a loop of a typed array's checks took 3
// cycles for each on Zen 5 where it takes 2.2 without.
func (a *Asm) modrmMem(reg byte, base Reg, disp int32) {
	none := a.noDisp(base, disp)
	short := disp == int32(int8(disp))
	mod := byte(0x80)
	switch {
	case none:
		mod = 0
	case short:
		mod = 0x40
	}
	a.emit(mod | (reg&7)<<3 | byte(base)&7)
	if base&7 == 4 {
		a.emit(0x24)
	}
	switch {
	case none:
	case short:
		a.emit(byte(disp))
	default:
		a.imm32(disp)
	}
}

// Ret returns.
func (a *Asm) Ret() {
	a.leave()
	a.emit(0xC3)
}

// Jmp jumps to l.
func (a *Asm) Jmp(l Label) {
	n := len(a.buf)
	if a.JumpLog != nil {
		a.branch(n, l)
	}
	if cap(a.buf)-n < 16 {
		a.room()
	}
	if a.Sized {
		if p := int(a.labels[l].pos); p >= 0 {
			if p-(n+2) >= -128 {
				b := a.buf[n : n+2]
				b[0], b[1] = 0xEB, byte(int8(p-(n+2)))
				a.buf = a.buf[:n+2]
				return
			}
			b := a.buf[n : n+5]
			b[0] = 0xE9
			binary.LittleEndian.PutUint32(b[1:], uint32(int32(p-(n+5))))
			a.buf = a.buf[:n+5]
			return
		}
		b := a.buf[n : n+5]
		b[0], b[1], b[2], b[3], b[4] = 0xE9, 0, 0, 0, 0
		a.buf = a.buf[:n+5]
		a.fixAt(l, fixJmp32, 0, n+1)
		return
	}
	b := a.buf[n : n+5]
	b[0], b[1], b[2], b[3], b[4] = 0xE9, 0, 0, 0, 0
	a.buf = a.buf[:n+5]
	a.fixAt(l, fixJmp, 0, n+1)
}

// JmpReg jumps to the address in r.
func (a *Asm) JmpReg(r Reg) {
	a.leave()
	if r >= 8 {
		a.emit(0x41)
	}
	a.emit2(0xFF, 0xE0|byte(r&7))
}

// JmpMem jumps to the address at [base + disp].
func (a *Asm) JmpMem(base Reg, disp int32) {
	a.leave()
	n := len(a.buf)
	if cap(a.buf)-n < 16 {
		a.room()
	}
	b := a.buf[n : n+16]
	i := 0
	if base >= 8 {
		b[0] = 0x41
		i = 1
	}
	b[i] = 0xFF
	a.buf = a.buf[:n+a.memAt(b, i+1, 4, base, disp)]
}

// LeaLabel is dst = the address l is bound at, RIP-relative.
func (a *Asm) LeaLabel(dst Reg, l Label) {
	b := a.room()
	b[0], b[1], b[2] = 0x48|byte(dst&8)>>1, 0x8D, byte(dst&7)<<3|5
	n := len(a.buf)
	if a.AddrLog != nil {
		*a.AddrLog = append(*a.AddrLog, Jump{int32(n), l})
	}
	if a.Sized {
		if p := int(a.labels[l].pos); p >= 0 {
			binary.LittleEndian.PutUint32(b[3:], uint32(int32(p-(n+7))))
			a.buf = a.buf[:n+7]
			return
		}
	}
	b[3], b[4], b[5], b[6] = 0, 0, 0, 0
	a.buf = a.buf[:n+7]
	a.fixAt(l, fixLea, 0, n+3)
}

// LoadLabel is dst = the word at the address l is bound at, RIP-relative:
// a constant of the code's own, seven bytes where a 64-bit immediate takes
// ten.
func (a *Asm) LoadLabel(dst Reg, l Label) {
	b := a.room()
	b[0], b[1], b[2] = 0x48|byte(dst&8)>>1, 0x8B, byte(dst&7)<<3|5
	n := len(a.buf)
	if a.Sized {
		if p := int(a.labels[l].pos); p >= 0 {
			binary.LittleEndian.PutUint32(b[3:], uint32(int32(p-(n+7))))
			a.buf = a.buf[:n+7]
			return
		}
	}
	b[3], b[4], b[5], b[6] = 0, 0, 0, 0
	a.buf = a.buf[:n+7]
	a.fixAt(l, fixLea, 0, n+3)
}

// LoadSDLabel is dst = the double at the address l is bound at,
// RIP-relative (movsd dst, [l]): a constant of the code's own, loaded
// into the SSE register that wants it, where a load into a general
// register and a move from it had taken two.
func (a *Asm) LoadSDLabel(dst XReg, l Label) {
	a.emit(0xF2)
	if dst >= 8 {
		a.emit(0x44)
	}
	a.emit3(0x0F, 0x10, byte(dst&7)<<3|5)
	a.fix(l, fixLea, 0)
	a.imm32(0)
}

// CmpLabel compares r with the word at the address l is bound at,
// RIP-relative (cmp r, [l]): the flags are r's less the word's.
func (a *Asm) CmpLabel(r Reg, l Label) {
	b := a.room()
	b[0], b[1], b[2] = 0x48|byte(r&8)>>1, 0x3B, byte(r&7)<<3|5
	n := len(a.buf)
	if a.Sized {
		if p := int(a.labels[l].pos); p >= 0 {
			binary.LittleEndian.PutUint32(b[3:], uint32(int32(p-(n+7))))
			a.buf = a.buf[:n+7]
			return
		}
	}
	b[3], b[4], b[5], b[6] = 0, 0, 0, 0
	a.buf = a.buf[:n+7]
	a.fixAt(l, fixLea, 0, n+3)
}

// Quad emits the word v as data.
func (a *Asm) Quad(v uint64) { a.buf = binary.LittleEndian.AppendUint64(a.buf, v) }

// Jcc jumps to l if c holds.
func (a *Asm) Jcc(c Cond, l Label) {
	n := len(a.buf)
	if a.JumpLog != nil {
		a.branch(n, l)
	}
	if cap(a.buf)-n < 16 {
		a.room()
	}
	if a.Sized {
		if p := int(a.labels[l].pos); p >= 0 {
			if p-(n+2) >= -128 {
				b := a.buf[n : n+2]
				b[0], b[1] = 0x70|byte(c), byte(int8(p-(n+2)))
				a.buf = a.buf[:n+2]
				return
			}
			b := a.buf[n : n+6]
			b[0], b[1] = 0x0F, 0x80|byte(c)
			binary.LittleEndian.PutUint32(b[2:], uint32(int32(p-(n+6))))
			a.buf = a.buf[:n+6]
			return
		}
		b := a.buf[n : n+6]
		b[0], b[1], b[2], b[3], b[4], b[5] = 0x0F, 0x80|byte(c), 0, 0, 0, 0
		a.buf = a.buf[:n+6]
		a.fixAt(l, fixJcc32, 0, n+2)
		return
	}
	b := a.buf[n : n+6]
	b[0], b[1], b[2], b[3], b[4], b[5] = 0x0F, 0x80|byte(c), 0, 0, 0, 0
	a.buf = a.buf[:n+6]
	var fl uint8
	if a.PadJCC && int32(n) == a.fuseEnd && a.fuseEnd > a.fuseStart {
		fl = uint8(a.fuseEnd - a.fuseStart)
	}
	a.fixAt(l, fixJcc, fl, n+2)
}

// MovRR is dst = src, 64 bits.
func (a *Asm) MovRR(dst, src Reg) {
	a.rr1(0, true, 0x89, byte(src), byte(dst))
}

// MovRR32 is dst = src, 32 bits, clearing dst's upper half.
func (a *Asm) MovRR32(dst, src Reg) {
	a.rr1(0, false, 0x89, byte(src), byte(dst))
}

// MovImm sets dst to a 64-bit constant, in the shortest form: a 32-bit move
// for values that zero-extend, a sign-extended 32-bit move, or movabs.
func (a *Asm) MovImm(dst Reg, v uint64) {
	b := a.room()
	switch {
	case v>>32 == 0:
		i := 0
		if dst >= 8 {
			b[0] = 0x41
			i = 1
		}
		b[i] = 0xB8 + byte(dst)&7
		binary.LittleEndian.PutUint32(b[i+1:], uint32(v))
		a.grown(i + 5)
	case int64(v) == int64(int32(v)):
		b[0], b[1], b[2] = 0x48|byte(dst)>>3, 0xC7, 0xC0|byte(dst)&7
		binary.LittleEndian.PutUint32(b[3:], uint32(v))
		a.grown(7)
	default:
		b[0], b[1] = 0x48|byte(dst)>>3, 0xB8+byte(dst)&7
		binary.LittleEndian.PutUint64(b[2:], v)
		a.grown(10)
	}
}

// MovAddr sets dst to a 64-bit constant in ten bytes, whatever its value:
// an address, so that the code's length does not depend on where memory
// is.
func (a *Asm) MovAddr(dst Reg, v uint64) {
	b := a.room()
	b[0], b[1] = 0x48|byte(dst)>>3, 0xB8+byte(dst)&7
	binary.LittleEndian.PutUint64(b[2:], v)
	a.grown(10)
}

// Load is dst = [base + disp], 64 bits.
func (a *Asm) Load(dst, base Reg, disp int32) {
	a.memW(0x8B, byte(dst), base, disp)
}

// Lea is dst = base + disp.
func (a *Asm) Lea(dst, base Reg, disp int32) {
	a.memW(0x8D, byte(dst), base, disp)
}

// Lea32 is dst = base + disp, 32 bits, zero-extended.
func (a *Asm) Lea32(dst, base Reg, disp int32) {
	a.mem1(0, false, 0x8D, byte(dst), base, disp, false)
}

// LoadU32 is dst = [base + disp], 32 bits, zero-extended.
func (a *Asm) LoadU32(dst, base Reg, disp int32) {
	a.mem1(0, false, 0x8B, byte(dst), base, disp, false)
}

// Cqo sign-extends RAX into RDX.
func (a *Asm) Cqo() { a.emit2(0x48, 0x99) }

// Idiv divides RDX:RAX by src, signed, 64 bits: RAX is the quotient and RDX
// the remainder. It faults on a zero divisor, or a quotient past 64 bits.
func (a *Asm) Idiv(src Reg) {
	a.rex(true, 0, byte(src), false)
	a.emit(0xF7)
	a.modrmRR(7, byte(src))
}

// Div divides RDX:RAX by src, unsigned, 64 bits: RAX is the quotient and
// RDX the remainder. It faults on a zero divisor, or a quotient past 64
// bits.
func (a *Asm) Div(src Reg) {
	a.rex(true, 0, byte(src), false)
	a.emit(0xF7)
	a.modrmRR(6, byte(src))
}

// Mul is RDX:RAX = RAX * src, unsigned, 64 bits each: RDX the product's
// high word, RAX its low.
func (a *Asm) Mul(src Reg) {
	a.rex(true, 0, byte(src), false)
	a.emit(0xF7)
	a.modrmRR(4, byte(src))
}

// ImulWide is RDX:RAX = RAX * src, signed, 64 bits each: RDX the product's
// high word, RAX its low.
func (a *Asm) ImulWide(src Reg) {
	a.rex(true, 0, byte(src), false)
	a.emit(0xF7)
	a.modrmRR(5, byte(src))
}

// LoadU16 is dst = [base + disp], 16 bits, zero-extended.
func (a *Asm) LoadU16(dst, base Reg, disp int32) {
	a.mem2(0, false, 0xB7, byte(dst), base, disp)
}

// LoadU8 is dst = [base + disp], a byte, zero-extended.
func (a *Asm) LoadU8(dst, base Reg, disp int32) {
	a.mem2(0, false, 0xB6, byte(dst), base, disp)
}

// LoadS8, LoadS16 and LoadS32 are dst = [base + disp], a byte, 16 bits or
// 32, sign-extended to 64 bits: a typed array's signed elements.
func (a *Asm) LoadS8(dst, base Reg, disp int32) {
	a.mem2(0, true, 0xBE, byte(dst), base, disp)
}

func (a *Asm) LoadS16(dst, base Reg, disp int32) {
	a.mem2(0, true, 0xBF, byte(dst), base, disp)
}

// Movsxd is dst = src's low 32 bits, sign-extended to 64.
func (a *Asm) Movsxd(dst, src Reg) {
	a.rex(true, byte(dst), byte(src), false)
	a.emit2(0x63, 0xC0|byte(dst&7)<<3|byte(src&7))
}

func (a *Asm) LoadS32(dst, base Reg, disp int32) {
	a.memW(0x63, byte(dst), base, disp)
}

// Store8, Store16 and Store32 are [base + disp] = src's low byte, 16 bits
// or 32: a typed array's elements.
func (a *Asm) Store8(base Reg, disp int32, src Reg) {
	// SPL to DIL, not AH to BH, take a REX prefix.
	a.mem1(0, false, 0x88, byte(src), base, disp, src >= 4)
}

func (a *Asm) Store16(base Reg, disp int32, src Reg) {
	a.mem1(0x66, false, 0x89, byte(src), base, disp, false)
}

func (a *Asm) Store32(base Reg, disp int32, src Reg) {
	a.mem1(0, false, 0x89, byte(src), base, disp, false)
}

// CmpMem sets the flags for r - [base + disp], 64 bits if wide: a bound
// compared where it is, which spares a register.
func (a *Asm) CmpMem(r, base Reg, disp int32, wide bool) {
	n := len(a.buf)
	a.mem1(0, wide, 0x3B, byte(r), base, disp, false)
	a.noteFuse(n)
}

// AddMem is r += [base + disp], 64 bits: an address's part added where it
// is, without a register to load it into.
func (a *Asm) AddMem(r, base Reg, disp int32) {
	n := len(a.buf)
	a.memW(0x03, byte(r), base, disp)
	a.noteFuse(n)
}

// SubToMem is [base + disp] -= r, 64 bits, the flags the difference's.
func (a *Asm) SubToMem(base Reg, disp int32, r Reg) {
	n := len(a.buf)
	a.memW(0x29, byte(r), base, disp)
	a.noteFuse(n)
}

// AddToMem is [base + disp] += r, 64 bits, the flags the sum's.
func (a *Asm) AddToMem(base Reg, disp int32, r Reg) {
	n := len(a.buf)
	a.memW(0x01, byte(r), base, disp)
	a.noteFuse(n)
}

// Store is [base + disp] = src, 64 bits.
func (a *Asm) Store(base Reg, disp int32, src Reg) {
	a.memW(0x89, byte(src), base, disp)
}

// StoreImm stores imm, sign-extended to 64 bits, at [base + disp].
func (a *Asm) StoreImm(base Reg, disp int32, imm int32) {
	a.memImm32(0xC7, 0, base, disp, imm)
}

// AddMemImm adds imm to the 64 bits at [base + disp], setting the flags
// by the sum.
func (a *Asm) AddMemImm(base Reg, disp int32, imm int32) {
	n := len(a.buf)
	a.memImm32(0x81, 0, base, disp, imm)
	a.noteFuse(n)
}

// TestMem8 sets the flags by the byte at [base + disp] and imm, as TEST
// does: Z where they have no bit in common.
func (a *Asm) TestMem8(base Reg, disp int32, imm uint8) {
	n := len(a.buf)
	b := a.room()
	i := 0
	if base >= 8 {
		b[0] = 0x41
		i = 1
	}
	b[i] = 0xF6
	i = a.memAt(b, i+1, 0, base, disp)
	b[i] = imm
	a.grown(i + 1)
	a.noteFuse(n)
}

// CmpMem8 compares the byte at [base + disp] with imm.
func (a *Asm) CmpMem8(base Reg, disp int32, imm uint8) {
	n := len(a.buf)
	b := a.room()
	i := 0
	if base >= 8 {
		b[0] = 0x41
		i = 1
	}
	b[i] = 0x80
	i = a.memAt(b, i+1, 7, base, disp)
	b[i] = imm
	a.grown(i + 1)
	a.noteFuse(n)
}

// Rorx is dst = src rotated right by n bits, 64 of them, the flags as they
// were (BMI2: abi.CPU's).
func (a *Asm) Rorx(dst, src Reg, n uint8) {
	b := a.room()
	b[0] = 0xC4
	b[1] = 0xE3 &^ (byte(dst)&8<<4 | byte(src)&8<<2)
	b[2] = 0xFB // W, no second source, 128 bits, F2
	b[3] = 0xF0
	b[4] = 0xC0 | byte(dst)&7<<3 | byte(src)&7
	b[5] = n
	a.grown(6)
}

// IncMem increments the 64-bit integer at [base + disp].
func (a *Asm) IncMem(base Reg, disp int32) {
	n := len(a.buf)
	a.mem1(0, true, 0xFF, 0, base, disp, false)
	a.noteFuse(n)
}

// LockIncMem increments the 64-bit integer at [base + disp] atomically
// (LOCK INC): a counter other threads count too.
func (a *Asm) LockIncMem(base Reg, disp int32) {
	a.emit(0xF0)
	a.IncMem(base, disp)
}

// TestImm32 sets the flags for the low 32 bits of r AND mask. For a
// byte mask TEST of the low byte gives the same zero flag, the only
// flag a comparison for equality needs.
func (a *Asm) TestImm32(r Reg, mask uint32) {
	n := len(a.buf)
	if mask <= 0xff {
		a.rex(false, 0, byte(r), r >= 4)
		a.emit(0xf6)
		a.modrmRR(0, byte(r))
		a.emit(byte(mask))
	} else {
		a.rex(false, 0, byte(r), false)
		a.emit(0xf7)
		a.modrmRR(0, byte(r))
		a.imm32(int32(mask))
	}
	a.noteFuse(n)
}

// DecMem decrements the 64-bit integer at [base + disp], setting the flags.
func (a *Asm) DecMem(base Reg, disp int32) {
	n := len(a.buf)
	a.mem1(0, true, 0xFF, 1, base, disp, false)
	a.noteFuse(n)
}

// Rdtsc reads the time-stamp counter, its low half into EAX and its high into
// EDX. It waits for nothing before it.
func (a *Asm) Rdtsc() { a.buf = append(a.buf, 0x0F, 0x31) }

// ALU is a two-register integer operation.
type ALU uint8

const (
	Add ALU = 0x01
	Or  ALU = 0x09
	// Adc and Sbb add and subtract with the carry: a wider integer's
	// upper words.
	Adc ALU = 0x11
	Sbb ALU = 0x19
	And ALU = 0x21
	Sub ALU = 0x29
	Xor ALU = 0x31
	Cmp ALU = 0x39
	// Test sets the flags for dst & src.
	Test ALU = 0x85
)

// subcode is an ALU's ModRM extension in its immediate form.
func (op ALU) subcode() byte {
	switch op {
	case Add:
		return 0
	case Or:
		return 1
	case Adc:
		return 2
	case Sbb:
		return 3
	case And:
		return 4
	case Sub:
		return 5
	case Xor:
		return 6
	case Cmp:
		return 7
	}
	panic("amd64: no immediate form")
}

// Op is dst op= src, 64 bits if wide, else 32 (clearing dst's upper half,
// except for Cmp and Test, which only set flags).
// Imul is dst *= src, a signed 64-bit multiply, which sets OF where the
// product does not fit.
func (a *Asm) Imul(dst, src Reg) {
	a.rex(true, byte(dst), byte(src), false)
	a.emit2(0x0F, 0xAF)
	a.modrmRR(byte(dst), byte(src))
}

// Imul32 is dst = dst*src, 32 bits: the product's low half, as Math.imul
// has it, dst's upper half cleared.
func (a *Asm) Imul32(dst, src Reg) {
	a.rex(false, byte(dst), byte(src), false)
	a.emit2(0x0F, 0xAF)
	a.modrmRR(byte(dst), byte(src))
}

// Bsr is dst = the index of src's highest set bit, 64 bits if wide, else
// 32: BSR, which every x86-64 has. Of a src of 0 it sets ZF and leaves dst
// undefined, so a caller gives it a src that cannot be 0. It is not LZCNT,
// which counts the leading zeros instead: LZCNT's bytes are BSR's with an
// F3 prefix, which a CPU without LZCNT ignores, running them as BSR.
func (a *Asm) Bsr(dst, src Reg, wide bool) {
	a.rex(wide, byte(dst), byte(src), false)
	a.emit2(0x0F, 0xBD)
	a.modrmRR(byte(dst), byte(src))
}

func (a *Asm) Op(op ALU, dst, src Reg, wide bool) {
	n := len(a.buf)
	a.rr1(0, wide, byte(op), byte(src), byte(dst))
	if a.PadJCC && (op == Add || op == Sub || op == And || op == Cmp || op == Test) {
		a.fuseStart, a.fuseEnd = int32(n), int32(len(a.buf))
	}
}

// CmpImm16 compares r's low 16 bits with imm. The operand's size is a prefix
// that changes the instruction's length, slow to decode: for code that checks
// itself.
func (a *Asm) CmpImm16(r Reg, imm uint16) {
	b := a.room()
	b[0] = 0x66
	i := 1
	if x := rexOf(false, 0, byte(r), false); x != 0 {
		b[1] = x
		i = 2
	}
	b[i], b[i+1], b[i+2], b[i+3] = 0x81, 0xF8|byte(r)&7, byte(imm), byte(imm>>8)
	a.grown(i + 4)
}

// OpImm is dst op= imm, sign-extended to 64 bits if wide: in a byte where
// it fits one, signed, as most do -- an increment, a slot's offset. A
// comparison with 0 is a test of dst with itself, a byte shorter: both leave
// the same conditions.
func (a *Asm) OpImm(op ALU, dst Reg, imm int32, wide bool) {
	if op == Cmp && imm == 0 {
		a.Op(Test, dst, dst, wide)
		return
	}
	n := len(a.buf)
	b := a.room()
	i := 0
	if r := rexOf(wide, 0, byte(dst), false); r != 0 {
		b[0] = r
		i = 1
	}
	if imm >= -128 && imm <= 127 {
		b[i], b[i+1], b[i+2] = 0x83, 0xC0|op.subcode()<<3|byte(dst)&7, byte(int8(imm))
		a.grown(i + 3)
	} else {
		b[i], b[i+1] = 0x81, 0xC0|op.subcode()<<3|byte(dst)&7
		binary.LittleEndian.PutUint32(b[i+2:], uint32(imm))
		a.grown(i + 6)
	}
	if a.PadJCC && (op == Add || op == Sub || op == And || op == Cmp) {
		a.fuseStart, a.fuseEnd = int32(n), int32(len(a.buf))
	}
}

// Shift is a shift's ModRM extension.
type Shift uint8

const (
	Shl Shift = 4
	Shr Shift = 5 // logical
	Sar Shift = 7 // arithmetic
)

// ShiftCL shifts dst by CL (masked by the hardware to five bits for 32-bit
// operands, six for 64), 64 bits if wide.
func (a *Asm) ShiftCL(op Shift, dst Reg, wide bool) {
	a.rex(wide, 0, byte(dst), false)
	a.emit(0xD3)
	a.modrmRR(byte(op), byte(dst))
}

// ShiftImm shifts dst by a constant, 64 bits if wide.
func (a *Asm) ShiftImm(op Shift, dst Reg, n uint8, wide bool) {
	b := a.room()
	i := 0
	if r := rexOf(wide, 0, byte(dst), false); r != 0 {
		b[0] = r
		i = 1
	}
	b[i], b[i+1], b[i+2] = 0xC1, 0xC0|byte(op)<<3|byte(dst)&7, n
	a.grown(i + 3)
}

// Bt sets CF to bit bit&63 of src: a set of 64 members tested at once, as a
// regular expression's class is (internal/regexp).
func (a *Asm) Bt(src, bit Reg) {
	a.rex(true, byte(bit), byte(src), false)
	a.emit2(0x0F, 0xA3)
	a.modrmRR(byte(bit), byte(src))
}

// Not32 is dst = ^dst, 32 bits.
func (a *Asm) Not32(dst Reg) {
	a.rex(false, 0, byte(dst), false)
	a.emit(0xF7)
	a.modrmRR(2, byte(dst))
}

// Setcc sets dst's low byte to 1 if c holds, else 0; MovZX8 widens it.
func (a *Asm) Setcc(c Cond, dst Reg) {
	a.rex(false, 0, byte(dst), dst >= 4)
	a.emit2(0x0F, 0x90|byte(c))
	a.modrmRR(0, byte(dst))
}

// MovZX8 is dst = src's low byte, zero-extended.
func (a *Asm) MovZX8(dst, src Reg) {
	b := a.room()
	i := 0
	if r := rexOf(false, byte(dst), byte(src), src >= 4); r != 0 {
		b[0] = r
		i = 1
	}
	b[i], b[i+1], b[i+2] = 0x0F, 0xB6, 0xC0|byte(dst&7)<<3|byte(src&7)
	a.grown(i + 3)
}

// MovQToX moves 64 bits from a general register to an SSE register.
func (a *Asm) MovQToX(dst XReg, src Reg) {
	a.rr2(0x66, true, 0x6E, byte(dst), byte(src))
}

// MovQFromX moves 64 bits from an SSE register to a general register.
func (a *Asm) MovQFromX(dst Reg, src XReg) {
	a.rr2(0x66, true, 0x7E, byte(src), byte(dst))
}

// LoadSD is dst = the double at [base + disp].
func (a *Asm) LoadSD(dst XReg, base Reg, disp int32) {
	a.mem2(0xF2, false, 0x10, byte(dst), base, disp)
}

// AddSDMem is dst += the double at [base + disp].
func (a *Asm) AddSDMem(dst XReg, base Reg, disp int32) {
	a.mem2(0xF2, false, byte(AddSD), byte(dst), base, disp)
}

// StoreSD is [base + disp] = the double in src.
func (a *Asm) StoreSD(base Reg, disp int32, src XReg) {
	a.mem2(0xF2, false, 0x11, byte(src), base, disp)
}

// SSE is a two-register double operation.
type SSE uint8

const (
	AddSD   SSE = 0x58
	MulSD   SSE = 0x59
	SubSD   SSE = 0x5C
	DivSD   SSE = 0x5E
	UcomiSD SSE = 0x2E // sets ZF, PF and CF; PF on an unordered (NaN) pair
	XorPD   SSE = 0x57
	MovAPD  SSE = 0x28 // a register copy
	SqrtSD  SSE = 0x51
	AndPD   SSE = 0x54
	OrPD    SSE = 0x56
)

// SSEOp is dst op= src (for UcomiSD, compares dst with src).
func (a *Asm) SSEOp(op SSE, dst, src XReg) {
	var pfx byte
	switch op {
	case AddSD, MulSD, SubSD, DivSD, SqrtSD:
		pfx = 0xF2
	case UcomiSD:
		pfx = 0x66
	}
	// The rest are of all 128 bits, whose form for single precision does the
	// same without a prefix.
	a.rr2(pfx, false, byte(op), byte(dst), byte(src))
}

// ArithSD3 computes x op y in dst with scalar AVX. The two-byte VEX
// prefix encodes the low eight registers as the final operand.
func (a *Asm) ArithSD3(op SSE, dst, x, y XReg) {
	r := byte(^dst&8) << 4
	args := byte(^x&15)<<3 | 3 // scalar double (F2), 128-bit vector
	if y < 8 {
		a.emit(0xc5)
		a.emit(r | args)
	} else {
		a.emit3(0xc4, r|0x41, args) // X inverted, B clear, 0F opcode map
	}
	a.emit(byte(op))
	a.modrmRR(byte(dst), byte(y))
}

// Rounding modes of RoundSD: to the nearest, ties to even, and down, up
// and toward zero.
const (
	RoundNearest = 0
	RoundFloor   = 1
	RoundCeil    = 2
	RoundTrunc   = 3
)

// RoundSD rounds src to an integer in dst, as mode says (RoundFloor...),
// an inexact result unreported: SSE4.1's ROUNDSD.
func (a *Asm) RoundSD(dst, src XReg, mode uint8) {
	a.emit(0x66)
	a.rex(false, byte(dst), byte(src), false)
	a.emit3(0x0F, 0x3A, 0x0B)
	a.modrmRR(byte(dst), byte(src))
	a.emit(mode | 8)
}

// Cvtsd2ss converts a double to the nearest float, in dst's low 32 bits.
func (a *Asm) Cvtsd2ss(dst, src XReg) {
	a.emit(0xF2)
	a.rex(false, byte(dst), byte(src), false)
	a.emit2(0x0F, 0x5A)
	a.modrmRR(byte(dst), byte(src))
}

// Cvtss2sd converts a float, src's low 32 bits, to a double.
func (a *Asm) Cvtss2sd(dst, src XReg) {
	a.emit(0xF3)
	a.rex(false, byte(dst), byte(src), false)
	a.emit2(0x0F, 0x5A)
	a.modrmRR(byte(dst), byte(src))
}

// Cvttsd2si truncates a double to a signed 64-bit integer. Out of range,
// NaN and infinities give 0x8000000000000000.
func (a *Asm) Cvttsd2si(dst Reg, src XReg) {
	a.rr2(0xF2, true, 0x2C, byte(dst), byte(src))
}

// Cvtsd2si rounds a double to a signed 64-bit integer as MXCSR says, to the
// nearest, ties to even, where nothing has written it. Out of range, NaN and
// infinities give 0x8000000000000000.
func (a *Asm) Cvtsd2si(dst Reg, src XReg) {
	a.rr2(0xF2, true, 0x2D, byte(dst), byte(src))
}

// Cvtsi2sd converts a signed integer, 64 bits if wide, else 32, to a double.
func (a *Asm) Cvtsi2sd(dst XReg, src Reg, wide bool) {
	a.rr2(0xF2, wide, 0x2A, byte(dst), byte(src))
}

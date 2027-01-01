// Package arm64 encodes the A64 instructions the new pipeline's arm64 code
// generator (internal/jit/mir) and the WebAssembly baseline compiler
// (wasm/internal/jit) emit: each a 32-bit word, little-endian.
// Golden tests in internal/jit/verify check every encoding against the
// arm64asm disassembler.
package arm64

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/zone"
)

// Reg is a general register, X0 to X30. Register 31 is ZR in the
// instructions that take it as an operand.
type Reg uint8

// The registers the encoder names.
const (
	X0  Reg = 0
	X27 Reg = 27 // the encoder's temporary for offsets an instruction cannot hold
	ZR  Reg = 31
)

// tmp is the register the encoder builds large offsets in: Go's assembler
// temporary, which no caller keeps a value in.
const tmp = X27

// FReg is a floating-point register, D0 to D31.
type FReg uint8

// Cond is a condition code.
type Cond uint8

const (
	EQ Cond = iota
	NE
	HS // unsigned >=, carry set
	LO // unsigned <
	MI // negative; after FCMP, less than (false when unordered)
	PL
	VS // overflow; after FCMP, unordered
	VC
	HI // unsigned >
	LS // unsigned <=; after FCMP, less or equal (false when unordered)
	GE
	LT
	GT
	LE
)

// Invert is the opposite condition.
func (c Cond) Invert() Cond { return c ^ 1 }

// Label names a position in the code.
type Label int

// Asm accumulates instructions and resolves labels.
//
// A branch reaches as far as its offset field: B, 26 bits of
// instructions (128 MB either way); B.cond, CBZ and CBNZ, 19 (1 MB); ADR,
// 21 bits of bytes (1 MB). A function's code may be longer than any of
// them, so the assembler keeps every branch in reach itself, as V8's
// arm64 assembler does with its veneer pools. A branch back to a bound
// label past its reach is made of ones that reach: a conditional one, the
// opposite condition over a B; a B past 128 MB, the target's address
// built in the encoder's temporary (farJump). A branch forward to a label
// not yet bound goes in a queue, oldest first; once the oldest of either
// kind has come within a margin of its reach, the instruction being
// emitted is followed by a pool: a B over it, then a veneer for each
// branch of the queue that has come a quarter of its reach -- a B to its
// label, which the branch is pointed at instead, one for all of the
// pool's branches to a label. A veneer is a B, in the queue of Bs, which
// a later pool takes in turn once it has come 32 MB. A branch whose label
// is bound before a pool takes it stays as it is: code shorter than a
// quarter of a conditional branch's reach, 256 KB -- every function's but
// the largest -- is the same as without pools.
//
// An ADR reaches as far as a conditional branch, and is kept in reach as
// far as what it is the address of allows. Back past its reach, the
// address is built of an ADR and subtractions (farAdr). Forward, an Adr's
// address is itself the result, which no veneer can stand for: the
// backend's are of labels a few instructions on, and past its reach Finish
// refuses one. But an AdrJump's address is only jumped to, so a veneer may
// stand for its label as for a branch's; and an Adr of a Table, data the
// assembler places itself, has the table placed in the pool that would
// have taken it, as V8's constant pools are -- or, in code no pool needs
// to come in, after the code, where the caller places the rest (Tables).
//
// A pool comes after any instruction but within a run that must stay
// together, which the assembler blocks pools in (Data's words, its own
// sequences): between two of the caller's instructions it is a jump over
// it, which changes no register or flag, and every jump to a label still
// goes where the label is. So the caller never jumps by a count of
// instructions, nor keeps a value in the temporary at a branch's target.
type Asm struct {
	// Unpooled says the caller's code is short enough that no branch
	// needs a pool, which the assembler then neither looks for nor keeps
	// its branches' queues for: every table at Tables, every branch to a
	// label not yet bound a fixup alone. Where a reach is passed after
	// all, Finish reports ErrOutOfRange, and the caller emits the code
	// again with pools.
	Unpooled bool
	// z is the zone ReserveIn took the buffers from, which Ensure grows
	// them within, nil where they are the Go heap's; given is their
	// capacities as last given, and outgrew latches any growth past them
	// before Ensure or Table grows a buffer within z (OutgrewRoom).
	z       *zone.Zone
	given   [9]int
	outgrew bool
	buf     []uint32
	labels  []int32
	fixups  []fixup
	// near and far are the fixups, by their index, of conditional
	// branches and of Bs to labels unbound when they were made, oldest
	// first from nearAt and farAt: what a pool may have to take.
	near, far     []int32
	nearAt, farAt int
	// due is the instruction from which the next pool is looked for, or 0
	// for none; blocked counts the runs pools wait for.
	due, blocked int
	// limit is the length at which emit makes the pool: due while no run
	// blocks pools, past any length otherwise (relimit), so that emit
	// tests one length.
	limit int
	// veneerGen and veneerLab record a pool's veneer for each label it took
	// a branch to, indexed by Label and stamped with veneerEpoch so each
	// pool clears in O(1) without hashing or Go heap map allocations.
	veneerGen   []uint32
	veneerLab   []int32
	veneerEpoch uint32
	// tableOf is, by label, its Table's place in tableRefs plus one, or
	// 0 for a label no Table made, and tableRefs each table's data in
	// tableBytes, which a pool or Tables places; tableOrder is their labels
	// in the order made. Slices, not a map: a compile that makes a table
	// for each of its literals had spent a fifth of its time hashing.
	tableOf    []int32
	tableRefs  []tableRef
	tableBytes []byte
	tableOrder []Label
	// narrow narrows the branches' reaches by so many bits (Narrow).
	narrow uint
	// Binds, Leaves and Branches, where set, have appended, as the code is
	// emitted, each label as it is bound, where each jump through a
	// register and each return starts (Len), and each branch to a label
	// (Jump): for a check of where the code's control goes (Jumps). A
	// fused emitter (fast.go) makes its branches through the calls while
	// Branches is set.
	Binds    *[]Label
	Leaves   *[]int32
	Branches *[]Jump
	// Addrs, where set, has each label whose address the code takes (Adr,
	// AdrJump) appended, with where that starts.
	Addrs *[]Jump
}

// Jump is a branch to label L, which starts at byte At.
type Jump struct {
	At int32
	L  Label
}

// Jumps calls fn with where each branch to a label (Branches) starts and
// its label; an ADR of a label is none of them.
func (a *Asm) Jumps(fn func(at int, l Label)) {
	if a.Branches == nil {
		return
	}
	for _, j := range *a.Branches {
		fn(int(j.At), j.L)
	}
}

// Always reports whether the branch that starts at at, as Branches has it, is
// one without a condition.
func (a *Asm) Always(at int) bool { return a.buf[at/4]>>26 == 0x05 }

// leave notes a jump through a register, or a return (Leaves).
func (a *Asm) leave() {
	if a.Leaves != nil {
		*a.Leaves = append(*a.Leaves, int32(a.Len()))
	}
}

// ErrOutOfRange is Finish's error where a branch, an address or a literal
// load is past its reach: in code made Unpooled, the caller's to emit
// again with pools.
var ErrOutOfRange = errors.New("out of range")

// A pool is looked for once the oldest branch of a queue has come nearDue
// (farDue) instructions, and takes the branches that have come nearVeneer
// (farVeneer). A branch it leaves has come less than nearVeneer; the next
// pool comes once that branch, or an older one, has come nearDue, a few
// instructions more past a run that blocks it, and its veneers are of the
// branches between nearVeneer and nearDue from it, which it puts first:
// the branch's veneer is at most 3/4 of the reach from it, a quarter left
// for runs that block a pool, which are a few hundred instructions at
// most. An assembler a test made narrows them by its narrow bits, to have
// pools in small code (narrowReach).
const (
	nearReach = 1 << 18
	farReach  = 1 << 25
)

// The assembler's reaches, dues and veneers, near and far: the
// instructions', narrowed by a test's narrow.
func (a *Asm) nearReach() int  { return nearReach >> a.narrow }
func (a *Asm) nearDue() int    { return a.nearReach() / 2 }
func (a *Asm) nearVeneer() int { return a.nearReach() / 4 }
func (a *Asm) farReach() int   { return farReach >> a.narrow }
func (a *Asm) farDue() int     { return a.farReach() / 2 }
func (a *Asm) farVeneer() int  { return a.farReach() / 4 }

// A fixup is 12 bytes, an instruction's index, its label's and its kind's
// 32 bits each: a compile makes several for each instruction it compiles.
type fixup struct {
	at    int32 // instruction index
	label int32
	kind  int32
}

// fix is the fixup of kind at the instruction at, to l.
func fix(at int, l Label, kind int) fixup { return fixup{int32(at), int32(l), int32(kind)} }

const (
	fixB       = iota // imm26
	fixCond           // imm19 at bit 5
	fixAdr            // ADR's imm21, of bytes: immhi at bit 5, immlo (0) at 29
	fixAdrJump        // fixAdr's, of an address only jumped to (AdrJump)
	fixLit            // a literal load's imm19 at bit 5, of a Table (LoadQTable, LoadTable)
)

// Len is the bytes emitted so far.
func (a *Asm) Len() int { return 4 * len(a.buf) }

// Counts is how many labels and fixups the code has so far.
func (a *Asm) Counts() (labels, fixups int) { return len(a.labels), len(a.fixups) }

// Reset empties the assembler for the next function, keeping its memory.
func (a *Asm) Reset() {
	a.buf, a.labels, a.fixups = a.buf[:0], a.labels[:0], a.fixups[:0]
	a.near, a.far, a.nearAt, a.farAt, a.due, a.blocked = a.near[:0], a.far[:0], 0, 0, 0, 0
	a.relimit()
	a.tableOf, a.tableRefs, a.tableBytes = a.tableOf[:0], a.tableRefs[:0], a.tableBytes[:0]
	a.tableOrder = a.tableOrder[:0]
	a.veneerGen, a.veneerLab, a.veneerEpoch = a.veneerGen[:0], a.veneerLab[:0], 0
	a.Binds, a.Leaves, a.Branches, a.Addrs = nil, nil, nil, nil
}

// Narrow has the assembler take each branch to reach as many bits less far
// than it does, until it is told again: a test's, to have pools in code of
// any length.
func (a *Asm) Narrow(bits uint) { a.narrow = bits }

// Reserve makes room, where there is less, for code of n bytes, labels
// labels and fixups fixups, which a function about to be emitted is
// known to need about: each buffer made at once, of that or of twice what
// it was, not grown a doubling at a time by its appends.
func (a *Asm) Reserve(n, labels, fixups int) {
	if a.z != nil {
		// Off a zone's buffers, which its next Reset takes back.
		a.Drop()
	}
	if cap(a.buf) < n/4 {
		a.buf = append(make([]uint32, 0, max(n/4, 2*cap(a.buf))), a.buf...)
	}
	if cap(a.labels) < labels {
		a.labels = append(make([]int32, 0, max(labels, 2*cap(a.labels))), a.labels...)
	}
	if cap(a.fixups) < fixups {
		a.fixups = append(make([]fixup, 0, max(fixups, 2*cap(a.fixups))), a.fixups...)
	}
}

// ReserveIn is Reserve with the buffers taken from z, made anew from it
// for each function, which must not outlive z's next Reset: memory the
// collector neither counts nor scans (zone), the branches' queues and the
// tables' records among them. The caller keeps them within their room as
// it goes (Ensure), each grown within z where it has less than the caller
// asks for: an append past a buffer's room would make it again in the Go
// heap (OutgrewRoom).
func (a *Asm) ReserveIn(z *zone.Zone, n, labels, fixups int) {
	a.z = z
	a.outgrew = false
	a.buf = zone.Alloc[uint32](z, n/4)
	a.labels = zone.Alloc[int32](z, labels)
	a.fixups = zone.Alloc[fixup](z, fixups)
	a.tableOf = zone.Alloc[int32](z, labels)
	if a.Unpooled {
		a.near, a.far = nil, nil
		a.veneerGen, a.veneerLab, a.veneerEpoch = nil, nil, 0
	} else {
		a.near, a.far = zone.Alloc[int32](z, fixups), zone.Alloc[int32](z, fixups)
		a.veneerGen, a.veneerLab, a.veneerEpoch = zone.Alloc[uint32](z, labels), zone.Alloc[int32](z, labels), 0
	}
	tcap := max(labels/16, 64)
	a.tableRefs, a.tableOrder = zone.Alloc[tableRef](z, tcap), zone.Alloc[Label](z, tcap)
	a.tableBytes = zone.Alloc[byte](z, max(labels/2, 1024))
	a.noteRoom()
}

// ReserveInto is ReserveIn with the code made in buf's room, a buffer of
// the caller's, which must not be written while the assembler holds it:
// its words laid in buf's memory where that is 4-byte aligned on a
// little-endian host, else in z's (ReserveIn of cap(buf) bytes). The code
// stays in buf's memory until Ensure grows it, which copies it into z;
// until then FinishView's view is of buf's memory.
func (a *Asm) ReserveInto(z *zone.Zone, buf []byte, labels, fixups int) {
	if !littleEndian || cap(buf) < 4 || uintptr(unsafe.Pointer(&buf[:cap(buf)][0]))&3 != 0 {
		a.ReserveIn(z, cap(buf), labels, fixups)
		return
	}
	a.z = z
	a.outgrew = false
	a.buf = unsafe.Slice((*uint32)(unsafe.Pointer(&buf[:cap(buf)][0])), cap(buf)/4)[:0]
	a.labels = zone.Alloc[int32](z, labels)
	a.fixups = zone.Alloc[fixup](z, fixups)
	a.tableOf = zone.Alloc[int32](z, labels)
	if a.Unpooled {
		a.near, a.far = nil, nil
		a.veneerGen, a.veneerLab, a.veneerEpoch = nil, nil, 0
	} else {
		a.near, a.far = zone.Alloc[int32](z, fixups), zone.Alloc[int32](z, fixups)
		a.veneerGen, a.veneerLab, a.veneerEpoch = zone.Alloc[uint32](z, labels), zone.Alloc[int32](z, labels), 0
	}
	tcap := max(labels/16, 64)
	a.tableRefs, a.tableOrder = zone.Alloc[tableRef](z, tcap), zone.Alloc[Label](z, tcap)
	a.tableBytes = zone.Alloc[byte](z, max(labels/2, 1024))
	a.noteRoom()
}

// HasRoom reports whether the buffers ReserveIn or ReserveInto gave have
// room for n more bytes of code, labels more labels and fixups more
// fixups: Ensure's own test, true where Ensure would grow none. Buffers
// of the Go heap, which their appends grow, always have.
func (a *Asm) HasRoom(n, labels, fixups int) bool {
	return a.z == nil || ((cap(a.buf)-len(a.buf)-n>>2)|(cap(a.labels)-len(a.labels)-labels)|(cap(a.fixups)-len(a.fixups)-fixups)) >= 0
}

// Ensure has the buffers ReserveIn gave room for n more bytes of code,
// labels more labels and fixups more fixups, and for the branches' queues
// they may make, each grown within its zone where it has less (zone.Grow):
// the caller asks for what the code it emits next may need at most -- an
// instruction's, a piece's -- so that no append makes a buffer again in
// the Go heap. Its buffers are grown in place of a check at every word,
// which the encoders' appends, inlined, could not afford. It grows where
// HasRoom reports false, the same test.
func (a *Asm) Ensure(n, labels, fixups int) {
	if a.z != nil && ((cap(a.buf)-len(a.buf)-n>>2)|(cap(a.labels)-len(a.labels)-labels)|(cap(a.fixups)-len(a.fixups)-fixups)) < 0 {
		a.ensureSlow(n, labels, fixups)
	}
}

// ensureSlow is Ensure where a buffer has less room than asked, out of
// line so that Ensure is its test alone. A buffer an append made again in
// the Go heap since noteRoom no longer has the capacity given: that is
// latched in outgrew first, since the growth within z and noteRoom after
// it would hide it from OutgrewRoom. tableOf is kept as long as the
// labels' room, and the branches' queues, in code with pools, as the
// fixups': each holds at most one entry for each, so that Ensure need
// not test them.
//
//go:noinline
func (a *Asm) ensureSlow(n, labels, fixups int) {
	z := a.z
	if a.caps() != a.given {
		a.outgrew = true
	}
	if cap(a.buf)-len(a.buf) < n/4 {
		a.buf = zone.Grow(z, a.buf, n/4)
	}
	if cap(a.labels)-len(a.labels) < labels {
		a.labels = zone.Grow(z, a.labels, labels)
	}
	if cap(a.tableOf) < cap(a.labels) {
		a.tableOf = zone.Grow(z, a.tableOf, cap(a.labels)-len(a.tableOf))
	}
	if cap(a.fixups)-len(a.fixups) < fixups {
		a.fixups = zone.Grow(z, a.fixups, fixups)
	}
	if !a.Unpooled {
		if cap(a.near) < cap(a.fixups) {
			a.near = zone.Grow(z, a.near, cap(a.fixups)-len(a.near))
		}
		if cap(a.far) < cap(a.fixups) {
			a.far = zone.Grow(z, a.far, cap(a.fixups)-len(a.far))
		}
	}
	a.noteRoom()
}

// ensureTable grows the table buffers within the zone when Table needs more
// room than ReserveIn gave them, latching first, as ensureSlow does, a
// buffer already made again in the Go heap.
//
//go:noinline
func (a *Asm) ensureTable(n int) {
	z := a.z
	if a.caps() != a.given {
		a.outgrew = true
	}
	if cap(a.tableOf) < len(a.labels) {
		a.tableOf = zone.Grow(z, a.tableOf, len(a.labels)-len(a.tableOf))
	}
	if cap(a.tableRefs)-len(a.tableRefs) < 1 {
		a.tableRefs = zone.Grow(z, a.tableRefs, 1)
	}
	if cap(a.tableOrder)-len(a.tableOrder) < 1 {
		a.tableOrder = zone.Grow(z, a.tableOrder, 1)
	}
	if cap(a.tableBytes)-len(a.tableBytes) < n {
		a.tableBytes = zone.Grow(z, a.tableBytes, n)
	}
	a.noteRoom()
}

// caps is the capacities of the buffers Ensure keeps room in.
func (a *Asm) caps() [9]int {
	return [9]int{cap(a.buf), cap(a.labels), cap(a.tableOf), cap(a.fixups), cap(a.near), cap(a.far), cap(a.tableRefs), cap(a.tableOrder), cap(a.tableBytes)}
}

// noteRoom notes the buffers' capacities, which OutgrewRoom compares.
func (a *Asm) noteRoom() { a.given = a.caps() }

// OutgrewRoom reports whether a buffer of the zone's outgrew its room
// since ReserveIn or the last Ensure gave it, and was made again in the Go
// heap: an append past what its caller made room for.
func (a *Asm) OutgrewRoom() bool { return a.z != nil && (a.outgrew || a.caps() != a.given) }

// LetGo lets go of the last function's code, which whoever has it keeps: its
// buffer may be the caller's (ReserveInto), and goes back when that likes.
func (a *Asm) LetGo() { a.buf = nil }

// HoldsCode reports whether the assembler has a buffer for code.
func (a *Asm) HoldsCode() bool { return a.buf != nil }

// Drop lets go of the assembler's buffers, a zone's memory given back.
func (a *Asm) Drop() {
	a.buf, a.labels, a.fixups, a.tableOf, a.z, a.outgrew = nil, nil, nil, nil, nil, false
	a.near, a.far, a.tableRefs, a.tableBytes, a.tableOrder = nil, nil, nil, nil, nil
	a.veneerGen, a.veneerLab, a.veneerEpoch = nil, nil, 0
}

// Bytes is the memory the assembler keeps for the next function.
func (a *Asm) Bytes() int {
	return cap(a.buf)*int(unsafe.Sizeof(a.buf[:1][0])) + cap(a.labels)*4 + cap(a.fixups)*int(unsafe.Sizeof(fixup{})) +
		(cap(a.near)+cap(a.far))*4
}

// Used is what of Bytes the last function used: its tables' lengths.
func (a *Asm) Used() int {
	return len(a.buf)*int(unsafe.Sizeof(a.buf[:1][0])) + len(a.labels)*4 + len(a.fixups)*int(unsafe.Sizeof(fixup{})) +
		(len(a.near)+len(a.far))*4
}

// NewLabel makes an unbound label.
func (a *Asm) NewLabel() Label {
	a.labels = append(a.labels, -1)
	return Label(len(a.labels) - 1)
}

// NewLabels makes n unbound labels, numbered from the one it returns.
func (a *Asm) NewLabels(n int) Label {
	first := len(a.labels)
	a.labels = slices.Grow(a.labels, n)[:first+n]
	for i := first; i < first+n; i++ {
		a.labels[i] = -1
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
	return fmt.Sprintf("arm64: label %d of %d bound twice, at byte %d and at %d", b.l, len(b.a.labels), 4*b.a.labels[b.l], b.a.Len())
}

// Bind places a label at the next instruction.
func (a *Asm) Bind(l Label) {
	p := &a.labels[l]
	if *p >= 0 {
		panic(boundTwice{a, l})
	}
	*p = int32(len(a.buf))
	if a.Binds != nil {
		*a.Binds = append(*a.Binds, l)
	}
}

// Offset is where label l is bound, in bytes from the start.
func (a *Asm) Offset(l Label) int { return 4 * int(a.labels[l]) }

// Finish resolves the labels and returns the code.
func (a *Asm) Finish() ([]byte, error) {
	return a.FinishInto(nil)
}

// resolve patches every fixup's displacement into its instruction, or
// reports the first fixup whose label is past its reach (ErrOutOfRange).
// A fixup whose label is unbound is its caller's bug: it panics, as amd64's
// Finish does, so that a compile's recovery reports a crash, not a refusal.
func (a *Asm) resolve() error {
	buf := a.buf
	labels := a.labels
	near, far := a.nearReach(), a.farReach()
	fixups := a.fixups
	if len(buf) < near {
		for i := range fixups {
			f := &fixups[i]
			to := int(labels[f.label])
			if to < 0 {
				panic(fmt.Sprintf("arm64: label %d not bound", f.label))
			}
			d := uint32(to - int(f.at))
			v := (d & (1<<19 - 1)) << 5
			if f.kind == fixB {
				v = d & (1<<26 - 1)
			}
			buf[f.at] |= v
		}
		return nil
	}
	near2, far2 := uint(2*near), uint(2*far)
	for i := range fixups {
		f := &fixups[i]
		to := int(labels[f.label])
		if to < 0 {
			panic(fmt.Sprintf("arm64: label %d not bound", f.label))
		}
		d := to - int(f.at)
		if f.kind == fixB {
			if uint(d+far) >= far2 {
				return fmt.Errorf("arm64: branch out of range: %w", ErrOutOfRange)
			}
			buf[f.at] |= uint32(d) & (1<<26 - 1)
		} else {
			if uint(d+near) >= near2 {
				return a.rangeErr(f.kind)
			}
			buf[f.at] |= (uint32(d) & (1<<19 - 1)) << 5
		}
	}
	return nil
}

// rangeErr is resolve's error for a fixup of kind, other than a B's, past
// its reach, naming what the instruction is: out of resolve's loop, which
// tests every kind but a B's by the one reach they share.
func (a *Asm) rangeErr(kind int32) error {
	switch kind {
	case fixCond:
		return fmt.Errorf("arm64: conditional branch out of range: %w", ErrOutOfRange)
	case fixAdr, fixAdrJump:
		return fmt.Errorf("arm64: address out of range: %w", ErrOutOfRange)
	default:
		return fmt.Errorf("arm64: literal out of range: %w", ErrOutOfRange)
	}
}

// FinishView is Finish, the code a view of the assembler's own buffer,
// not a copy: the assembler's until its next Reset, for a caller that
// copies it on anyway (the baseline tier's batches). The words are laid
// out as the code's bytes on a little-endian host, as every arm64 host
// and amd64 is; elsewhere it copies, as Finish does.
func (a *Asm) FinishView() ([]byte, error) {
	if !littleEndian {
		return a.Finish()
	}
	if err := a.resolve(); err != nil {
		return nil, err
	}
	if len(a.buf) == 0 {
		return nil, nil
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(&a.buf[0])), 4*len(a.buf)), nil
}

// littleEndian says the host lays a word's bytes least significant first.
var littleEndian = func() bool { w := uint32(1); return *(*byte)(unsafe.Pointer(&w)) == 1 }()

// FinishInto is Finish using dst's backing array when it has room. The
// returned code belongs to the caller and is overwritten if dst is reused.
// On a little-endian host the words are copied as they lie, their memory
// the code's bytes.
func (a *Asm) FinishInto(dst []byte) ([]byte, error) {
	if err := a.resolve(); err != nil {
		return nil, err
	}
	n := 4 * len(a.buf)
	out := slices.Grow(dst[:0], n)[:n]
	if littleEndian {
		if n > 0 {
			copy(out, unsafe.Slice((*byte)(unsafe.Pointer(&a.buf[0])), n))
		}
		return out, nil
	}
	for i, w := range a.buf {
		binary.LittleEndian.PutUint32(out[4*i:], w)
	}
	return out, nil
}

func (a *Asm) emit(w uint32) {
	a.buf = append(a.buf, w)
	if len(a.buf) >= a.limit {
		a.pool()
	}
}

// Fill emits n bytes of instructions that trap (BRK), which no code runs
// into, and ends them early, short instructions before a pool falls due, for
// it to come into the code after them; with short 0 it emits them all, pools
// among them.
func (a *Asm) Fill(n, short int) {
	a.Ensure(n, 0, 0)
	for range n / 4 {
		if short > 0 && len(a.buf) >= a.limit-short {
			return
		}
		a.emit(0xD4200000)
	}
}

// relimit sets limit from due and blocked.
func (a *Asm) relimit() {
	a.limit = a.due
	if a.due == 0 || a.blocked != 0 {
		a.limit = math.MaxInt
	}
}

// Word emits w, one instruction its caller encoded itself.
func (a *Asm) Word(w uint32) { a.emit(w) }

// block holds pools off until unblock, for a run of words that must stay
// together.
func (a *Asm) block() { a.blocked++; a.limit = math.MaxInt }

// unblock ends block's run, and makes the pool it held off.
func (a *Asm) unblock() {
	a.blocked--
	a.relimit()
	if a.blocked == 0 && a.due != 0 && len(a.buf) >= a.due {
		a.pool()
	}
}

// Fixed emits body's instructions, no pool among them, NOPs after them to
// n bytes, and binds l after those: a run of a fixed length right before
// l, as a continuation's second address and its call's marker are, which are
// found by their distance from it. A pool held off comes after
// l, a branch over it first.
func (a *Asm) Fixed(n int, l Label, body func()) {
	a.block()
	start := len(a.buf)
	body()
	for 4*(len(a.buf)-start) < n {
		a.emit(nop)
	}
	if 4*(len(a.buf)-start) != n {
		panic("arm64: a fixed run past its length")
	}
	a.Bind(l)
	a.unblock()
}

// Data64 emits v, 64-bit words, as data among the instructions, as Data
// emits their bytes.
func (a *Asm) Data64(v ...uint64) {
	a.block()
	for _, q := range v {
		a.emit(uint32(q))
		a.emit(uint32(q >> 32))
	}
	a.unblock()
}

// Data emits b, a whole number of words, as data among the instructions: a
// table the code reads (Adr finds it), which no pool comes into.
func (a *Asm) Data(b []byte) {
	if len(b)%4 != 0 {
		panic("arm64: data not a whole number of words")
	}
	a.block()
	for i := 0; i < len(b); i += 4 {
		a.emit(binary.LittleEndian.Uint32(b[i:]))
	}
	a.unblock()
}

// Table makes a label for b, data of a whole number of words, which the
// assembler places itself: in the first pool an Adr or a LoadQTable of the
// label needs it in, or at Tables. Only Adr, LoadQTable and LoadTable
// refer to the label.
func (a *Asm) Table(b []byte) Label {
	if len(b)%4 != 0 {
		panic("arm64: table not a whole number of words")
	}
	l := a.NewLabel()
	if a.z != nil && (cap(a.tableOf) < len(a.labels) ||
		cap(a.tableRefs)-len(a.tableRefs) < 1 ||
		cap(a.tableOrder)-len(a.tableOrder) < 1 ||
		cap(a.tableBytes)-len(a.tableBytes) < len(b)) {
		a.ensureTable(len(b))
	}
	if n := len(a.labels); len(a.tableOf) < n {
		// Grown at once, the new part cleared: the labels since the last
		// table no table's.
		m := len(a.tableOf)
		a.tableOf = slices.Grow(a.tableOf, n-m)[:n]
		clear(a.tableOf[m:])
	}
	a.tableRefs = append(a.tableRefs, tableRef{int32(len(a.tableBytes)), int32(len(b))})
	a.tableBytes = append(a.tableBytes, b...)
	a.tableOf[l] = int32(len(a.tableRefs))
	a.tableOrder = append(a.tableOrder, l)
	return l
}

// tableRef is a table's data's place in tableBytes.
type tableRef struct{ off, n int32 }

// table is l's Table's data, and whether Table made l.
func (a *Asm) table(l Label) ([]byte, bool) {
	if int(l) >= len(a.tableOf) || a.tableOf[l] == 0 {
		return nil, false
	}
	r := a.tableRefs[a.tableOf[l]-1]
	return a.tableBytes[r.off : r.off+r.n], true
}

// isTable reports whether l is a Table's.
func (a *Asm) isTable(l Label) bool { return int(l) < len(a.tableOf) && a.tableOf[l] != 0 }

// Tables places, here and in the order Table made them, the tables no pool
// has placed.
func (a *Asm) Tables() {
	// Room for every table, each padded to its alignment.
	a.Ensure(len(a.tableBytes)+16*len(a.tableOrder)+16, len(a.tableOrder), 4*len(a.tableOrder))
	if a.Unpooled {
		// No pool to keep out: each table's words appended where it goes.
		for _, l := range a.tableOrder {
			if a.labels[l] >= 0 {
				continue
			}
			r := a.tableRefs[a.tableOf[l]-1]
			b := a.tableBytes[r.off : r.off+r.n]
			a.alignTable(len(b))
			a.labels[l] = int32(len(a.buf))
			for j := 0; j+4 <= len(b); j += 4 {
				a.buf = append(a.buf, binary.LittleEndian.Uint32(b[j:]))
			}
		}
		return
	}
	for _, l := range a.tableOrder {
		if a.labels[l] < 0 {
			b, _ := a.table(l)
			a.block()
			a.alignTable(len(b))
			a.Bind(l)
			a.Data(b)
			a.unblock()
		}
	}
}

// nop is the instruction that does nothing.
const nop = 0xD503201F

// alignTable pads the code with NOPs to where a table of n bytes goes: a
// multiple of 16 bytes from the code's start, which is placed at one, for
// one of a whole number of 16-byte constants, of 8 for one of 8-byte
// ones, so that a load of one of its constants never spans two of the
// cache's lines.
func (a *Asm) alignTable(n int) {
	words := 1
	switch {
	case n%16 == 0:
		words = 4
	case n%8 == 0:
		words = 2
	}
	for len(a.buf)%words != 0 {
		a.buf = append(a.buf, nop)
	}
}

// branch emits w, a branch of kind to l: to l unbound, noted for Finish,
// and in its queue where a pool can keep it in reach; to l bound behind
// within every kind's reach, with no pool due on this word, its offset
// written now, no fixup, since no pool moves code already emitted; else
// as branchBoundSlow says.
func (a *Asm) branch(w uint32, l Label, kind int) {
	if a.Branches != nil && kind <= fixCond {
		*a.Branches = append(*a.Branches, Jump{int32(4 * len(a.buf)), l})
	}
	if to := int(a.labels[l]); to < 0 {
		if a.Unpooled {
			// No queue in code no pool moves: the fixup alone, it and
			// the word written into their room where both have it. emit's
			// test of limit is passed over, as no pool is ever due here.
			fi := len(a.fixups)
			bi := len(a.buf)
			if fi < cap(a.fixups) && bi < cap(a.buf) {
				a.fixups = a.fixups[:fi+1]
				a.fixups[fi] = fixup{int32(bi), int32(l), int32(kind)}
				a.buf = a.buf[:bi+1]
				a.buf[bi] = w
				return
			}
			a.fixups = append(a.fixups, fixup{int32(bi), int32(l), int32(kind)})
			a.buf = append(a.buf, w)
			return
		}
		a.branchUnboundPooled(w, l, kind)
		return
	} else {
		bi := len(a.buf)
		d := to - bi
		if bi+1 < a.limit && ((a.narrow == 0 && d >= -nearReach) || d >= -(nearReach>>a.narrow)) {
			// Behind and within every kind's reach, with no pool due on this
			// word: its offset is final now, no fixup.
			v := (uint32(d) & (1<<19 - 1)) << 5
			if kind == fixB {
				v = uint32(d) & (1<<26 - 1)
			}
			w |= v
			if bi < cap(a.buf) {
				a.buf = a.buf[:bi+1]
				a.buf[bi] = w
				return
			}
			a.buf = append(a.buf, w)
			return
		}
		a.branchBoundSlow(w, l, kind, d)
	}
}

// branchUnboundPooled is branch to l unbound, in code with pools: the
// fixup noted, and in its queue -- far for a B, near for the rest --
// where a pool can keep it in reach, which is every kind's but an Adr's
// or a literal load's of a label no Table made, whose address no veneer
// can stand for. The next pool is looked for at its due where that is
// sooner than the one looked for.
func (a *Asm) branchUnboundPooled(w uint32, l Label, kind int) {
	if kind != fixAdr && kind != fixLit || a.isTable(l) {
		due := len(a.buf) + a.farDue()
		if kind != fixB {
			a.near = append(a.near, int32(len(a.fixups)))
			due = len(a.buf) + a.nearDue()
		} else {
			a.far = append(a.far, int32(len(a.fixups)))
		}
		if a.due == 0 || due < a.due {
			a.due = due
			a.relimit()
		}
	}
	a.fixups = append(a.fixups, fix(len(a.buf), l, kind))
	a.emit(w)
}

// branchBoundSlow is branch to l bound d instructions behind, where a
// pool may fall due on its word or l is past a conditional branch's
// reach: a B or a conditional branch past its reach made of ones that
// reach (farBack), an ADR past its own made of an ADR and subtractions
// (farAdr), a literal load past its reach a fixup, which Finish reports
// out of range, and anything else its offset written now.
func (a *Asm) branchBoundSlow(w uint32, l Label, kind, d int) {
	if kind == fixB && d < -a.farReach() || kind == fixCond && d < -a.nearReach() {
		a.farBack(w, l, kind)
		return
	}
	if (kind == fixAdr || kind == fixAdrJump) && d < -a.nearReach() {
		a.block()
		a.farAdr(Reg(w&31), l)
		a.unblock()
		return
	}
	if kind == fixB {
		a.emit(w | uint32(d)&(1<<26-1))
		return
	}
	if kind != fixLit || d >= -a.nearReach() {
		a.emit(w | (uint32(d)&(1<<19-1))<<5)
		return
	}
	a.fixups = append(a.fixups, fix(len(a.buf), l, kind))
	a.emit(w)
}

// farBack emits w, a branch to l, which is bound behind past w's reach: a
// conditional branch as its opposite over a B, a B past 128 MB as a jump
// through the temporary (farJump).
func (a *Asm) farBack(w uint32, l Label, kind int) {
	a.block()
	if kind == fixCond {
		// B.cond's condition is its low four bits; CBZ and CBNZ differ in
		// bit 24.
		inv := w ^ 1
		if w&0x7E000000 == 0x34000000 {
			inv = w ^ 1<<24
		}
		at := len(a.buf)
		a.emit(inv)
		if int(a.labels[l])-len(a.buf) < -a.farReach() {
			a.farJump(l)
		} else {
			a.fixups = append(a.fixups, fix(len(a.buf), l, fixB))
			a.emit(0x14000000)
		}
		a.buf[at] |= uint32(len(a.buf)-at) << 5
	} else {
		a.farJump(l)
	}
	a.unblock()
}

// farJump jumps to l, which is bound behind past a B's reach: its address
// built in the temporary (farAdr), and a BR.
func (a *Asm) farJump(l Label) {
	a.farAdr(tmp, l)
	a.Br(tmp)
}

// farAdr is dst = the address of l, which is bound behind: an ADR of the
// part under 4 KiB, then subtractions of multiples of 4 KiB, under 16 MB
// each. No flag is changed. The caller blocks pools around it.
func (a *Asm) farAdr(dst Reg, l Label) {
	m := 4 * (len(a.buf) - int(a.labels[l]))
	a.emit(0x10000000 | (uint32(-(m%4096)/4)&(1<<19-1))<<5 | uint32(dst))
	for k := m / 4096; k > 0; {
		step := min(k, 0xFFF)
		a.emit(0xD1400000 | uint32(step)<<10 | uint32(dst)<<5 | uint32(dst))
		k -= step
	}
}

// pool makes a pool after the last instruction, if a branch of the queues
// has come far enough to need one, and drops from them the branches whose
// labels are bound. A table an Adr of the pool's takes is placed in it.
func (a *Asm) pool() {
	// Room for what this pool can actually emit: a branch over it, one veneer
	// per unbound queued branch due for this pool, and any tables they reach.
	pos := len(a.buf)
	take := 0
	for i := a.nearAt; i < len(a.near); i++ {
		f := a.fixups[a.near[i]]
		if pos-int(f.at) < a.nearVeneer() {
			break
		}
		if a.labels[f.label] < 0 {
			take++
		}
	}
	for i := a.farAt; i < len(a.far); i++ {
		f := a.fixups[a.far[i]]
		if pos-int(f.at) < a.farVeneer() {
			break
		}
		if a.labels[f.label] < 0 {
			take++
		}
	}
	if take > 0 {
		a.Ensure(4*take+len(a.tableBytes)+16*len(a.tableOrder)+16, take+1, take+1)
	}
	a.blocked++
	a.limit = math.MaxInt
	over := Label(-1)
	a.veneerEpoch++
	if a.veneerEpoch == 0 {
		clear(a.veneerGen)
		a.veneerEpoch = 1
	}
	if n := len(a.labels); n > len(a.veneerGen) {
		old := len(a.veneerGen)
		if n > cap(a.veneerGen) || n > cap(a.veneerLab) {
			want := max(n, cap(a.labels))
			a.veneerGen = zone.Grow(a.z, a.veneerGen, want-old)
			a.veneerLab = zone.Grow(a.z, a.veneerLab, want-len(a.veneerLab))
		}
		a.veneerGen = a.veneerGen[:n]
		clear(a.veneerGen[old:])
		a.veneerLab = a.veneerLab[:n]
	}
	for a.nearAt < len(a.near) && pos-int(a.fixups[a.near[a.nearAt]].at) >= a.nearVeneer() {
		a.poolTake(int(a.near[a.nearAt]), &over)
		a.nearAt++
	}
	for a.farAt < len(a.far) && pos-int(a.fixups[a.far[a.farAt]].at) >= a.farVeneer() {
		a.poolTake(int(a.far[a.farAt]), &over)
		a.farAt++
	}
	if over >= 0 {
		a.labels[over] = int32(len(a.buf))
	}
	for a.nearAt < len(a.near) && a.labels[a.fixups[a.near[a.nearAt]].label] >= 0 {
		a.nearAt++
	}
	for a.farAt < len(a.far) && a.labels[a.fixups[a.far[a.farAt]].label] >= 0 {
		a.farAt++
	}
	a.due = 0
	if a.nearAt < len(a.near) {
		a.due = int(a.fixups[a.near[a.nearAt]].at) + a.nearDue()
	}
	if a.farAt < len(a.far) {
		if due := int(a.fixups[a.far[a.farAt]].at) + a.farDue(); a.due == 0 || due < a.due {
			a.due = due
		}
	}
	a.blocked--
	a.relimit()
}

// poolTake handles one queued branch fixup i during pool().
func (a *Asm) poolTake(i int, over *Label) {
	l := Label(a.fixups[i].label)
	if a.labels[l] >= 0 {
		return
	}
	if *over < 0 {
		*over = a.NewLabel()
		a.fixups = append(a.fixups, fix(len(a.buf), *over, fixB))
		a.buf = append(a.buf, 0x14000000)
	}
	if b, ok := a.table(l); ok {
		a.alignTable(len(b))
		a.labels[l] = int32(len(a.buf))
		for j := 0; j < len(b); j += 4 {
			a.buf = append(a.buf, binary.LittleEndian.Uint32(b[j:]))
		}
		return
	}
	// The veneers' tables cover every label made before the pool
	// (pool), which every branch it takes is to.
	li := int(l)
	var v int32
	if a.veneerGen[li] == a.veneerEpoch {
		v = a.veneerLab[li]
	} else {
		lv := a.NewLabel()
		a.labels[lv] = int32(len(a.buf))
		a.far = append(a.far, int32(len(a.fixups)))
		a.fixups = append(a.fixups, fix(len(a.buf), l, fixB))
		a.buf = append(a.buf, 0x14000000)
		v = int32(lv)
		a.veneerGen[li] = a.veneerEpoch
		a.veneerLab[li] = v
	}
	a.fixups[i].label = v
}

func sf(wide bool) uint32 {
	if wide {
		return 1 << 31
	}
	return 0
}

// ---------------------------------------------------------------- moves

// MovRR is dst = src, 64 bits.
func (a *Asm) MovRR(dst, src Reg) { a.emit(0xAA0003E0 | uint32(src)<<16 | uint32(dst)) }

// MovRR32 is dst = src, 32 bits, clearing dst's upper half.
func (a *Asm) MovRR32(dst, src Reg) { a.emit(0x2A0003E0 | uint32(src)<<16 | uint32(dst)) }

// MovImm sets dst to a 64-bit constant: MOVZ or MOVN, then MOVK for each
// other half-word that is not already right.
func (a *Asm) MovImm(dst Reg, v uint64) {
	if v < 1<<16 {
		// The most common: a MOVZ of the low half.
		a.emit(0xD2800000 | uint32(v)<<5 | uint32(dst))
		return
	}
	if v < 1<<32 {
		// Two halves: a MOVZ of the low where it is not 0, and the high,
		// as the general case makes them.
		lo, hi := uint32(v)&0xFFFF, uint32(v>>16)
		if lo == 0 {
			a.emit(0xD2800000 | 1<<21 | hi<<5 | uint32(dst))
			return
		}
		a.emit(0xD2800000 | lo<<5 | uint32(dst))
		a.emit(0xF2800000 | 1<<21 | hi<<5 | uint32(dst))
		return
	}
	if v < 1<<48 {
		// Three halves (every 48-bit address): where none is 0 or 0xFFFF,
		// a MOVZ and two MOVKs, the words movImmSlow makes, written at
		// once where the buffer has room for them and no pool comes due
		// among them (limit).
		h0, h1, h2 := uint32(v)&0xFFFF, uint32(v>>16)&0xFFFF, uint32(v>>32)
		if h0 != 0 && h1 != 0 && h0 != 0xFFFF && h1 != 0xFFFF && h2 != 0xFFFF {
			w0 := 0xD2800000 | h0<<5 | uint32(dst)
			w1 := 0xF2800000 | 1<<21 | h1<<5 | uint32(dst)
			w2 := 0xF2800000 | 2<<21 | h2<<5 | uint32(dst)
			if n := len(a.buf); cap(a.buf)-n >= 3 && n+3 < a.limit {
				b := a.buf[:n+3]
				b[n], b[n+1], b[n+2] = w0, w1, w2
				a.buf = b
				return
			}
			a.emit(w0)
			a.emit(w1)
			a.emit(w2)
			return
		}
	}
	a.movImmSlow(dst, v)
}

// movImmSlow is MovImm's general case: MOVZ, or MOVN where more of v's
// half-words are all ones than are 0, of the first half-word not the
// fill, then a MOVK of each later one not the fill; a MOVZ or MOVN of 0
// where every half-word is.
func (a *Asm) movImmSlow(dst Reg, v uint64) {
	zeros, ones := 0, 0
	for i := 0; i < 4; i++ {
		switch uint16(v >> (16 * i)) {
		case 0:
			zeros++
		case 0xFFFF:
			ones++
		}
	}
	fill, first := uint16(0), uint32(0xD2800000) // MOVZ
	if ones > zeros {
		fill, first = 0xFFFF, 0x92800000 // MOVN
	}
	emitted := false
	for i := 0; i < 4; i++ {
		h := uint16(v >> (16 * i))
		if h == fill {
			continue
		}
		if !emitted {
			imm := uint32(h)
			if fill == 0xFFFF {
				imm = uint32(^h)
			}
			a.emit(first | uint32(i)<<21 | imm<<5 | uint32(dst))
			emitted = true
			continue
		}
		a.emit(0xF2800000 | uint32(i)<<21 | uint32(h)<<5 | uint32(dst)) // MOVK
	}
	if !emitted {
		if fill == 0 {
			a.emit(0xD2800000 | uint32(dst)) // MOVZ #0
		} else {
			a.emit(0x92800000 | uint32(dst)) // MOVN #0: all ones
		}
	}
}

// MovAddr sets dst to a 64-bit constant in four instructions, whatever its
// value: an address, so that the code's length does not depend on where
// memory is.
func (a *Asm) MovAddr(dst Reg, v uint64) {
	a.emit(0xD2800000 | uint32(uint16(v))<<5 | uint32(dst)) // MOVZ
	for i := 1; i < 4; i++ {
		a.emit(0xF2800000 | uint32(i)<<21 | uint32(uint16(v>>(16*i)))<<5 | uint32(dst)) // MOVK
	}
}

// ---------------------------------------------------------------- memory

// size is a load's or store's access width.
type size uint32

const (
	b8  size = 0
	b16 size = 1
	b32 size = 2
	b64 size = 3
)

// mem emits a load or store of r at [base + disp]: LDR/STR with a scaled
// unsigned offset when it fits, LDUR/STUR for a small unscaled one, and
// otherwise through tmp. Load, Store, LoadU32, LoadS32, Store32, LoadF
// and StoreF make its first form themselves before calling it.
func (a *Asm) mem(scaled, unscaled uint32, sz size, r, base Reg, disp int32) {
	if base == ZR {
		panic("arm64: SP as a base")
	}
	if uint32(disp)&(1<<sz-1) == 0 && uint32(disp)>>sz < 4096 {
		a.emit(scaled | uint32(disp)>>sz<<10 | uint32(base)<<5 | uint32(r))
		return
	}
	if disp >= -256 && disp < 256 {
		a.emit(unscaled | (uint32(disp)&0x1FF)<<12 | uint32(base)<<5 | uint32(r))
		return
	}
	if base == tmp {
		panic("arm64: a large offset from the temporary")
	}
	if r == tmp && scaled&0x04C00000 == 0 {
		// An integer store (neither SIMD's bit nor a load's).
		panic("arm64: the temporary stored at a large offset")
	}
	a.MovImm(tmp, uint64(int64(disp)))
	a.emit(0x8B000000 | uint32(tmp)<<16 | uint32(base)<<5 | uint32(tmp)) // ADD tmp, base, tmp
	a.emit(scaled | uint32(tmp)<<5 | uint32(r))
}

// Load is dst = [base + disp], 64 bits.
func (a *Asm) Load(dst, base Reg, disp int32) {
	if base != ZR && uint32(disp)&^uint32(0x7FF8) == 0 {
		a.emit(0xF9400000 | uint32(disp)<<7 | uint32(base)<<5 | uint32(dst))
		return
	}
	a.mem(0xF9400000, 0xF8400000, b64, dst, base, disp)
}

// Store is [base + disp] = src, 64 bits.
func (a *Asm) Store(base Reg, disp int32, src Reg) {
	if base != ZR && uint32(disp)&^uint32(0x7FF8) == 0 {
		a.emit(0xF9000000 | uint32(disp)<<7 | uint32(base)<<5 | uint32(src))
		return
	}
	a.mem(0xF9000000, 0xF8000000, b64, src, base, disp)
}

// LoadU32 is dst = [base + disp], 32 bits, zero-extended.
func (a *Asm) LoadU32(dst, base Reg, disp int32) {
	if base != ZR && uint32(disp)&^uint32(0x3FFC) == 0 {
		a.emit(0xB9400000 | uint32(disp)<<8 | uint32(base)<<5 | uint32(dst))
		return
	}
	a.mem(0xB9400000, 0xB8400000, b32, dst, base, disp)
}

// LoadU16 is dst = [base + disp], 16 bits, zero-extended.
func (a *Asm) LoadU16(dst, base Reg, disp int32) { a.mem(0x79400000, 0x78400000, b16, dst, base, disp) }

// LoadU8 is dst = [base + disp], a byte, zero-extended.
func (a *Asm) LoadU8(dst, base Reg, disp int32) { a.mem(0x39400000, 0x38400000, b8, dst, base, disp) }

// LoadS8, LoadS16 and LoadS32 are dst = [base + disp], a byte, 16 bits or
// 32, sign-extended to 64 bits (LDRSB, LDRSH, LDRSW): a typed array's
// signed elements.
func (a *Asm) LoadS8(dst, base Reg, disp int32) { a.mem(0x39800000, 0x38800000, b8, dst, base, disp) }

func (a *Asm) LoadS16(dst, base Reg, disp int32) { a.mem(0x79800000, 0x78800000, b16, dst, base, disp) }

func (a *Asm) LoadS32(dst, base Reg, disp int32) {
	if base != ZR && uint32(disp)&^uint32(0x3FFC) == 0 {
		a.emit(0xB9800000 | uint32(disp)<<8 | uint32(base)<<5 | uint32(dst))
		return
	}
	a.mem(0xB9800000, 0xB8800000, b32, dst, base, disp)
}

// Store8, Store16 and Store32 are [base + disp] = src's low byte, 16 bits
// or 32 (STRB, STRH, STR of the W view): a typed array's elements.
func (a *Asm) Store8(base Reg, disp int32, src Reg) {
	a.mem(0x39000000, 0x38000000, b8, src, base, disp)
}

func (a *Asm) Store16(base Reg, disp int32, src Reg) {
	a.mem(0x79000000, 0x78000000, b16, src, base, disp)
}

func (a *Asm) Store32(base Reg, disp int32, src Reg) {
	if base != ZR && uint32(disp)&^uint32(0x3FFC) == 0 {
		a.emit(0xB9000000 | uint32(disp)<<8 | uint32(base)<<5 | uint32(src))
		return
	}
	a.mem(0xB9000000, 0xB8000000, b32, src, base, disp)
}

// LoadIdx is dst = [base + idx<<3] where scaled, else [base + idx], 64
// bits (LDR, register offset): an entry of a table of words.
func (a *Asm) LoadIdx(dst, base, idx Reg, scaled bool) {
	s := uint32(0)
	if scaled {
		s = 1 << 12
	}
	a.emit(0xF8606800 | uint32(idx)<<16 | s | uint32(base)<<5 | uint32(dst))
}

// Ldxr is dst = [base], 64 bits, its address marked for an exclusive
// store (LDXR); Stxr is [base] = src where the mark holds, status 0, else
// status 1 and nothing stored (STXR): an atomic update is a loop of the
// two.
func (a *Asm) Ldxr(dst, base Reg) { a.emit(0xC85F7C00 | uint32(base)<<5 | uint32(dst)) }

func (a *Asm) Stxr(status, src, base Reg) {
	a.emit(0xC8007C00 | uint32(status)<<16 | uint32(base)<<5 | uint32(src))
}

// LoadS and StoreS are dst = the float at [base + disp], and [base + disp]
// = the float in src (the S views).
func (a *Asm) LoadS(dst FReg, base Reg, disp int32) {
	a.mem(0xBD400000, 0xBC400000, b32, Reg(dst), base, disp)
}

func (a *Asm) StoreS(base Reg, disp int32, src FReg) {
	a.mem(0xBD000000, 0xBC000000, b32, Reg(src), base, disp)
}

// LoadF is dst = the double at [base + disp].
func (a *Asm) LoadF(dst FReg, base Reg, disp int32) {
	if base != ZR && uint32(disp)&^uint32(0x7FF8) == 0 {
		a.emit(0xFD400000 | uint32(disp)<<7 | uint32(base)<<5 | uint32(dst))
		return
	}
	a.mem(0xFD400000, 0xFC400000, b64, Reg(dst), base, disp)
}

// StoreF is [base + disp] = src, a double.
func (a *Asm) StoreF(base Reg, disp int32, src FReg) {
	if base != ZR && uint32(disp)&^uint32(0x7FF8) == 0 {
		a.emit(0xFD000000 | uint32(disp)<<7 | uint32(base)<<5 | uint32(src))
		return
	}
	a.mem(0xFD000000, 0xFC000000, b64, Reg(src), base, disp)
}

// ---------------------------------------------------------------- integer

// ALU is a three-register integer operation.
type ALU uint32

const (
	Add  ALU = 0x0B000000
	Sub  ALU = 0x4B000000
	Adds ALU = 0x2B000000
	Subs ALU = 0x6B000000
	And  ALU = 0x0A000000
	Orr  ALU = 0x2A000000
	Eor  ALU = 0x4A000000
	Ands ALU = 0x6A000000
)

// Op is dst = n op m.
func (a *Asm) Op(op ALU, dst, n, m Reg, wide bool) {
	a.emit(uint32(op) | sf(wide) | uint32(m)<<16 | uint32(n)<<5 | uint32(dst))
}

// checkShift refuses a shift past the largest a form takes, whose upper bits
// would be another field's, or lost.
func checkShift(s, most uint8) {
	if s > most {
		panic("arm64: a shift past the form's largest")
	}
}

// AddLsl is dst = n + m<<s, 64 bits (ADD, shifted register): an index
// scaled and added in one.
func (a *Asm) AddLsl(dst, n, m Reg, s uint8) {
	checkShift(s, 63)
	a.emit(uint32(Add) | sf(true) | uint32(m)<<16 | uint32(s)<<10 | uint32(n)<<5 | uint32(dst))
}

// AddUxtw is dst = n + uint64(uint32(m))<<s, 64 bits (ADD, extended register,
// UXTW, 0 <= s <= 4): zero-extends a 32-bit compressed heap Ref and scales it
// onto the cage base in one instruction.
func (a *Asm) AddUxtw(dst, n, m Reg, s uint8) {
	checkShift(s, 4)
	a.emit(0x8B204000 | uint32(m)<<16 | uint32(s)<<10 | uint32(n)<<5 | uint32(dst))
}

// EorLsl is dst = n ^ m<<s, 64 bits (EOR, shifted register).
func (a *Asm) EorLsl(dst, n, m Reg, s uint8) {
	checkShift(s, 63)
	a.emit(uint32(Eor) | sf(true) | uint32(m)<<16 | uint32(s)<<10 | uint32(n)<<5 | uint32(dst))
}

// Sxtw is dst = n's low 32 bits, sign-extended to 64 (SBFM #0, #31).
func (a *Asm) Sxtw(dst, n Reg) {
	a.emit(0x93407C00 | uint32(n)<<5 | uint32(dst))
}

// Cmp sets the flags for n - m.
func (a *Asm) Cmp(n, m Reg, wide bool) { a.Op(Subs, ZR, n, m, wide) }

// Tst sets the flags for n & m.
func (a *Asm) Tst(n, m Reg, wide bool) { a.Op(Ands, ZR, n, m, wide) }

// AddImm is dst = n + imm, for any imm: an immediate form when it fits
// twelve bits, possibly shifted by twelve, and tmp otherwise. n may be ZR
// only for a sum through tmp.
func (a *Asm) AddImm(dst, n Reg, imm int64, wide bool) {
	a.addImm(0x11000000, 0x51000000, dst, n, imm, wide)
}

// SubsImm is dst = n - imm, for any imm, setting the flags: a count
// taken down and tested in one, as a regular expression's steps are
// (internal/regexp).
func (a *Asm) SubsImm(dst, n Reg, imm int64, wide bool) {
	a.addImm(0x71000000, 0x31000000, dst, n, imm, wide)
}

// AddsImm is dst = n + imm, for any imm, setting the flags: C is the
// carry out of the unsigned sum, for a non-negative imm.
func (a *Asm) AddsImm(dst, n Reg, imm int64, wide bool) {
	a.addImm(0x31000000, 0x71000000, dst, n, imm, wide)
}

// CmpImm sets the flags for n - imm.
func (a *Asm) CmpImm(n Reg, imm int64, wide bool) { a.addImm(0x71000000, 0x31000000, ZR, n, imm, wide) }

// addImm emits op with imm, or its negation with -imm. A 32-bit
// operation's imm is taken modulo 2**32, as its operands are. The
// negation's flags are op's -- the sum and the difference are the same
// integer, and the carry out of n + -imm is the borrow's absence of
// n - imm -- but for the width's least integer, whose negation is itself:
// CMN W, #0x80000000 sets V for no operand, where CMP W, #0x80000000 sets
// it for every one that is not negative, and a signed comparison with
// -2**31 had gone the wrong way. That one is made in tmp.
func (a *Asm) addImm(op, neg uint32, dst, n Reg, imm int64, wide bool) {
	if !wide {
		imm = int64(int32(uint32(imm)))
	}
	if imm < 0 && imm != math.MinInt64 && (wide || imm != math.MinInt32) {
		op, neg, imm = neg, op, -imm
	}
	switch {
	case imm >= 0 && imm < 4096:
		a.emit(op | sf(wide) | uint32(imm)<<10 | uint32(n)<<5 | uint32(dst))
	case imm >= 0 && imm&0xFFF == 0 && imm < 1<<24:
		a.emit(op | sf(wide) | 1<<22 | uint32(imm>>12)<<10 | uint32(n)<<5 | uint32(dst))
	default:
		a.MovImm(tmp, uint64(imm))
		// The register form of the same operation (ADD/SUB/ADDS/SUBS).
		reg := uint32(Add)
		switch op {
		case 0x51000000:
			reg = uint32(Sub)
		case 0x71000000:
			reg = uint32(Subs)
		case 0x31000000:
			reg = uint32(Adds)
		}
		a.emit(reg | sf(wide) | uint32(tmp)<<16 | uint32(n)<<5 | uint32(dst))
	}
}

// Shift is a shift by a register's count, modulo the width.
type Shift uint32

const (
	Lsl Shift = 0x1AC02000
	Lsr Shift = 0x1AC02400
	Asr Shift = 0x1AC02800
)

// ShiftReg is dst = n shifted by m.
func (a *Asm) ShiftReg(op Shift, dst, n, m Reg, wide bool) {
	a.emit(uint32(op) | sf(wide) | uint32(m)<<16 | uint32(n)<<5 | uint32(dst))
}

// ShiftImm is dst = n shifted, or rotated (Ror), by a constant count, below
// the width.
func (a *Asm) ShiftImm(op Shift, dst, n Reg, count uint8, wide bool) {
	if op == Ror {
		a.rorImm(dst, n, count, wide)
		return
	}
	bits := uint32(32)
	base := uint32(0x53000000) // UBFM W
	if op == Asr {
		base = 0x13000000 // SBFM W
	}
	if wide {
		bits = 64
		base |= 1<<31 | 1<<22
	}
	s := uint32(count) % bits
	var immr, imms uint32
	if op == Lsl {
		immr, imms = (bits-s)%bits, bits-1-s
	} else {
		immr, imms = s, bits-1
	}
	a.emit(base | immr<<16 | imms<<10 | uint32(n)<<5 | uint32(dst))
}

// Ubfx is dst = n's width bits from bit lsb, zero-extended, 64 bits
// (UBFM); Sbfx is the same sign-extended (SBFM). lsb+width is at most 64.
func (a *Asm) Ubfx(dst, n Reg, lsb, width uint8) { a.bfx(0xD3400000, dst, n, lsb, width) }

func (a *Asm) Sbfx(dst, n Reg, lsb, width uint8) { a.bfx(0x93400000, dst, n, lsb, width) }

func (a *Asm) bfx(op uint32, dst, n Reg, lsb, width uint8) {
	if width == 0 || int(lsb)+int(width) > 64 {
		panic("arm64: a bit field past the register")
	}
	a.emit(op | uint32(lsb)<<16 | uint32(lsb+width-1)<<10 | uint32(n)<<5 | uint32(dst))
}

// LogicalImm is the N:immr:imms field that encodes v as a logical
// operation's immediate of the width, if it has one: a run of ones,
// rotated, repeated in elements of 2 to 64 bits. Zero and all ones have
// none.
func LogicalImm(v uint64, wide bool) (uint32, bool) {
	if !wide {
		v32 := uint32(v)
		if v32 == 0 || v32 == ^uint32(0) {
			return 0, false
		}
		if v32&(v32+1) == 0 {
			return uint32(bits.TrailingZeros32(^v32) - 1), true
		}
		v = uint64(v32) | uint64(v32)<<32
	} else {
		if v == 0 || v == ^uint64(0) {
			return 0, false
		}
		if v&(v+1) == 0 {
			return 1<<12 | uint32(bits.TrailingZeros64(^v)-1), true
		}
	}
	size := uint(64)
	if uint32(v) == uint32(v>>32) {
		size = 32
		if uint16(v) == uint16(v>>16) {
			size = 16
			if uint8(v) == uint8(v>>8) {
				size = 8
				if v&0xF == (v>>4)&0xF {
					size = 4
					if v&3 == (v>>2)&3 {
						size = 2
					}
				}
			}
		}
	}
	mask := ^uint64(0) >> (64 - size)
	e := v & mask
	ones := uint(bits.OnesCount64(e))
	var r uint
	if e&(e+1) == 0 {
		r = 0
	} else if e&1 == 0 {
		r = uint(bits.TrailingZeros64(e))
		if e>>r != uint64(1)<<ones-1 {
			return 0, false
		}
	} else {
		inv := ^e & mask
		z0 := uint(bits.TrailingZeros64(inv))
		zeros := size - ones
		if inv>>z0 != uint64(1)<<zeros-1 {
			return 0, false
		}
		r = z0 + zeros
	}
	n := uint32(0)
	if size == 64 {
		n = 1
	}
	immr := uint32((size - r) & (size - 1))
	imms := uint32((^(size-1)<<1 | (ones - 1)) & 0x3F)
	return n<<12 | immr<<6 | imms, true
}

// AndImm is dst = n & imm, and TstImm sets the flags for n & imm (ANDS),
// for any imm: the immediate form where imm has one (LogicalImm), tmp
// otherwise.
func (a *Asm) AndImm(dst, n Reg, imm uint64, wide bool) {
	a.logicalImm(0x12000000, And, dst, n, imm, wide)
}

// OrImm is dst = n | imm.
func (a *Asm) OrImm(dst, n Reg, imm uint64, wide bool) {
	a.logicalImm(0x32000000, Orr, dst, n, imm, wide)
}

func (a *Asm) TstImm(n Reg, imm uint64, wide bool) { a.logicalImm(0x72000000, Ands, ZR, n, imm, wide) }

func (a *Asm) logicalImm(op uint32, reg ALU, dst, n Reg, imm uint64, wide bool) {
	if !wide {
		imm = uint64(uint32(imm))
	}
	if f, ok := LogicalImm(imm, wide); ok {
		a.emit(op | sf(wide) | f<<10 | uint32(n)<<5 | uint32(dst))
		return
	}
	if n == tmp {
		panic("arm64: an immediate operation of the temporary")
	}
	a.MovImm(tmp, imm)
	a.Op(reg, dst, n, tmp, wide)
}

// Mvn is dst = ^n.
func (a *Asm) Mvn(dst, n Reg, wide bool) { a.emit(0x2A2003E0 | sf(wide) | uint32(n)<<16 | uint32(dst)) }

// Neg is dst = -n.
func (a *Asm) Neg(dst, n Reg, wide bool) { a.Op(Sub, dst, ZR, n, wide) }

// Cset is dst = 1 if c holds, else 0.
func (a *Asm) Cset(dst Reg, c Cond) {
	a.emit(0x1A9F07E0 | uint32(c.Invert())<<12 | uint32(dst))
}

// Sdiv is dst = n / m, signed, 64 bits: 0 when m is 0, and n when n is
// -2**63 and m is -1; it never faults.
func (a *Asm) Sdiv(dst, n, m Reg) { a.emit(0x9AC00C00 | uint32(m)<<16 | uint32(n)<<5 | uint32(dst)) }

// Udiv is dst = n / m, unsigned, 64 bits: 0 when m is 0; it never faults.
func (a *Asm) Udiv(dst, n, m Reg) { a.emit(0x9AC00800 | uint32(m)<<16 | uint32(n)<<5 | uint32(dst)) }

// Umulh is dst = the high 64 bits of n*m, unsigned.
func (a *Asm) Umulh(dst, n, m Reg) {
	a.emit(0x9BC07C00 | uint32(m)<<16 | uint32(n)<<5 | uint32(dst))
}

// Mul is dst = n*m, the product's low 64 bits.
func (a *Asm) Mul(dst, n, m Reg) {
	a.emit(0x9B007C00 | uint32(m)<<16 | uint32(n)<<5 | uint32(dst))
}

// MulW is dst = n*m, 32 bits: the product's low half, as Math.imul has it,
// dst's upper half cleared.
func (a *Asm) MulW(dst, n, m Reg) {
	a.emit(0x1B007C00 | uint32(m)<<16 | uint32(n)<<5 | uint32(dst))
}

// ClzW is dst = the count of n's leading zero bits, 32 bits: from 0 to 32,
// Math.clz32's of n's ToUint32, dst's upper half cleared.
func (a *Asm) ClzW(dst, n Reg) {
	a.emit(0x5AC01000 | uint32(n)<<5 | uint32(dst))
}

// Smulh is dst = the high 64 bits of n*m, signed: the product fits 64 bits
// where it is the low half's sign, repeated.
func (a *Asm) Smulh(dst, n, m Reg) {
	a.emit(0x9B407C00 | uint32(m)<<16 | uint32(n)<<5 | uint32(dst))
}

// Msub is dst = acc - n*m, 64 bits.
func (a *Asm) Msub(dst, n, m, acc Reg) {
	a.emit(0x9B008000 | uint32(m)<<16 | uint32(acc)<<10 | uint32(n)<<5 | uint32(dst))
}

// ---------------------------------------------------------------- floating point

// FMovToF is dst = src's bits.
func (a *Asm) FMovToF(dst FReg, src Reg) { a.emit(0x9E670000 | uint32(src)<<5 | uint32(dst)) }

// FMovFromF is dst = src's bits.
func (a *Asm) FMovFromF(dst Reg, src FReg) { a.emit(0x9E660000 | uint32(src)<<5 | uint32(dst)) }

// FMov is dst = src.
func (a *Asm) FMov(dst, src FReg) { a.emit(0x1E604000 | uint32(src)<<5 | uint32(dst)) }

// FloatImm is the 8-bit immediate FMovImm encodes a double with, if it has
// one: +-(16 to 31)/16 times a power of two from 2**-3 to 2**4, such as 1,
// 0.5, 2, 3 or 10. Zero has none.
func FloatImm(bits uint64) (uint8, bool) {
	if bits&(1<<48-1) != 0 {
		return 0, false
	}
	b := bits >> 54 & 1
	if repl := bits >> 54 & 0xFF; repl != 0 && repl != 0xFF || bits>>62&1 == b {
		return 0, false
	}
	return uint8(bits>>63<<7 | b<<6 | bits>>48&0x3F), true
}

// FMovImm is dst = the double imm encodes (FloatImm).
func (a *Asm) FMovImm(dst FReg, imm uint8) { a.emit(0x1E601000 | uint32(imm)<<13 | uint32(dst)) }

// FOp is a two-operand double operation.
type FOp uint32

const (
	FAdd FOp = 0x1E602800
	FSub FOp = 0x1E603800
	FMul FOp = 0x1E600800
	FDiv FOp = 0x1E601800
	// FMax and FMin are NaN if either operand is, and order -0 below +0.
	FMax FOp = 0x1E604800
	FMin FOp = 0x1E605800
)

// FArith is dst = n op m.
func (a *Asm) FArith(op FOp, dst, n, m FReg) {
	a.emit(uint32(op) | uint32(m)<<16 | uint32(n)<<5 | uint32(dst))
}

// FCmp sets the flags for n compared with m.
func (a *Asm) FCmp(n, m FReg) { a.emit(0x1E602000 | uint32(m)<<16 | uint32(n)<<5) }

// FNeg is dst = -n, the sign flipped, NaN included.
func (a *Asm) FNeg(dst, n FReg) { a.emit(0x1E614000 | uint32(n)<<5 | uint32(dst)) }

// FSqrt is dst = the square root of n.
func (a *Asm) FSqrt(dst, n FReg) { a.emit(0x1E61C000 | uint32(n)<<5 | uint32(dst)) }

// FAbs is dst = n, its sign cleared, NaN included.
func (a *Asm) FAbs(dst, n FReg) { a.emit(0x1E60C000 | uint32(n)<<5 | uint32(dst)) }

// FRound is a rounding of a double to an integer (FRint).
type FRound uint32

const (
	FRintN FRound = 0x1E644000 // to the nearest, ties to even
	FRintM FRound = 0x1E654000 // toward -Inf
	FRintP FRound = 0x1E64C000 // toward +Inf
	FRintZ FRound = 0x1E65C000 // toward zero
)

// FRint is dst = n rounded to an integer, as op says.
func (a *Asm) FRint(op FRound, dst, n FReg) { a.emit(uint32(op) | uint32(n)<<5 | uint32(dst)) }

// FCvtToSingle is dst = n, a double, rounded to a float (dst's S view).
func (a *Asm) FCvtToSingle(dst, n FReg) { a.emit(0x1E624000 | uint32(n)<<5 | uint32(dst)) }

// FCvtFromSingle is dst = n, a float (n's S view), as a double.
func (a *Asm) FCvtFromSingle(dst, n FReg) { a.emit(0x1E22C000 | uint32(n)<<5 | uint32(dst)) }

// Fcvtzs is dst = n truncated to a signed 64-bit integer, saturating; NaN
// gives 0.
func (a *Asm) Fcvtzs(dst Reg, n FReg) { a.emit(0x9E780000 | uint32(n)<<5 | uint32(dst)) }

// Scvtf is dst = n, a signed integer, 64 bits or 32.
func (a *Asm) Scvtf(dst FReg, n Reg, wide bool) {
	a.emit(0x1E620000 | sf(wide) | uint32(n)<<5 | uint32(dst))
}

// Ucvtf is dst = n, an unsigned integer, 64 bits or 32.
func (a *Asm) Ucvtf(dst FReg, n Reg, wide bool) {
	a.emit(0x1E630000 | sf(wide) | uint32(n)<<5 | uint32(dst))
}

// ---------------------------------------------------------------- control

// B jumps to l.
func (a *Asm) B(l Label) { a.branch(0x14000000, l, fixB) }

// BCond jumps to l if c holds.
func (a *Asm) BCond(c Cond, l Label) { a.branch(0x54000000|uint32(c), l, fixCond) }

// Cbz jumps to l if r is zero.
func (a *Asm) Cbz(r Reg, l Label, wide bool) {
	a.branch(0x34000000|sf(wide)|uint32(r), l, fixCond)
}

// Cbnz jumps to l if r is not zero.
func (a *Asm) Cbnz(r Reg, l Label, wide bool) {
	a.branch(0x35000000|sf(wide)|uint32(r), l, fixCond)
}

// CounterTicks is dst = the virtual counter (CNTVCT_EL0), which user code may
// read, and CounterFreq its ticks a second (CNTFRQ_EL0).
func (a *Asm) CounterTicks(dst Reg) { a.emit(0xD53BE040 | uint32(dst)) }
func (a *Asm) CounterFreq(dst Reg)  { a.emit(0xD53BE000 | uint32(dst)) }

// Ret returns through X30.
func (a *Asm) Ret() {
	a.leave()
	a.emit(0xD65F03C0)
}

// Br jumps to the address in r.
func (a *Asm) Br(r Reg) {
	a.leave()
	a.emit(0xD61F0000 | uint32(r)<<5)
}

// Adr is dst = l's address. A label bound ahead must be in reach, unless
// it is a Table's.
func (a *Asm) Adr(dst Reg, l Label) {
	a.addr(l)
	a.branch(0x10000000|uint32(dst), l, fixAdr)
}

// addr notes that the code takes l's address (Addrs).
func (a *Asm) addr(l Label) {
	if a.Addrs != nil {
		*a.Addrs = append(*a.Addrs, Jump{int32(a.Len()), l})
	}
}

// AdrJump is dst = an address that goes on at l when jumped to (Br): l's
// own, or in code longer than an ADR reaches, a veneer's, a B to l.
func (a *Asm) AdrJump(dst Reg, l Label) {
	a.addr(l)
	a.branch(0x10000000|uint32(dst), l, fixAdrJump)
}

// Fjcvtzs converts a double to the low 32 bits of its truncated integer
// as JavaScript's ToInt32, including zero for nonfinite inputs (FEAT_JSCVT).
func (a *Asm) Fjcvtzs(dst Reg, n FReg) { a.emit(0x1E7E0000 | uint32(n)<<5 | uint32(dst)) }

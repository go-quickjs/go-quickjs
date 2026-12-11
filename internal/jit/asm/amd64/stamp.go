package amd64

import (
	"encoding/binary"
	"fmt"
	"slices"
)

// A Stamp is a run of Sized instructions recorded from the assembler's own
// calls (NewStamp) and emitted again by copying it (Stamp), its operands
// added into the fields they change and its branches and RIP-relative
// references to its labels noted: for a template a compiler emits thousands
// of times, the same bytes its calls would have encoded, without encoding
// them anew. Nothing changes a Stamp once NewStamp has made it: compiles
// on any goroutine may stamp one at once.
type Stamp struct {
	bytes []byte
	// ops0 are the operands it was recorded with, each its range's low
	// end; holes1, holes4 and holes8 the fields of 1, 4 and 8 bytes an
	// operand changes, each by k for each unit of the operand past ops0's
	// -- the 1- and 4-byte ones never carrying out of the field over the
	// operand's range. They are kept by width so that Stamp patches each
	// width in a loop of its own, with no switch on a hole's width.
	ops0   []int64
	holes1 []stampHole1
	holes4 []stampHole4
	holes8 []stampHole8
	// fixes are its fixups to external labels (fixup's label is the index in
	// labels), and binds the external labels it binds.
	fixes []fixup
	binds []stampBind
	// hasJump says fixes has a fixJmp32 or a fixJcc32: a jump to an
	// external label, which Sized code makes 32 bits long where the label
	// is unbound or bound behind past a byte's reach, but two bytes long
	// where it is bound behind within one (CanStamp).
	hasJump bool
}

// stampHole1, stampHole4 and stampHole8 are a Stamp's holes of each
// width: the field's offset in the stamp, the operand that changes it,
// and k, what one unit of the operand adds to the field. The blank
// fields lay each out whole, in 4, 8 and 16 bytes. Nothing compares
// holes: the [0]func() keeps the compiler from making an equality
// function for them.
type stampHole1 struct {
	_  [0]func()
	at uint16
	op uint8
	k  uint8
}

type stampHole4 struct {
	_  [0]func()
	at uint16
	op uint8
	_  uint8
	k  uint32
}

type stampHole8 struct {
	_  [0]func()
	at uint16
	op uint8
	_  [5]byte
	k  uint64
}

// stampBind is an external label a Stamp binds: its index among the
// stamp's labels, its offset in the stamp, and how many of the stamp's
// fixes are before it -- its first fixup, which Stamp moves by the
// fixups before the stamp, as Bind notes a label's.
type stampBind struct {
	label int32
	at    int32
	first int32
}

// NewStamp records emit's Sized instructions as a Stamp. emit emits them on
// a, an assembler of the caller's that NewStamp resets, Sized, before each
// call, its buffers reused, and leaves reset and Sized, with operands in [opsLo[i], opsHi[i]] and nlabels
// external labels, which it may branch to, take RIP-relative addresses of,
// or bind; any label it makes itself it binds. It must not call Align:
// Sized code pads an alignment as it is emitted, by the position it is
// recorded at, and notes none (aligned), so NewStamp cannot tell that it
// did.
//
// Each operand must keep the stamp's length, fixups and binds over its
// range and change its fields linearly. NewStamp records emit at opsLo,
// then with each operand in turn at lo+1, its range's middle and hi, the
// others at opsLo, and refuses a stamp whose form changes at one of them
// or whose bytes do not follow. It looks no further: a value strictly
// inside a range that a form encodes otherwise -- a register or a
// displacement with an encoding of its own -- is not seen, and the caller
// keeps each range within one form. Each operand's fields are found apart
// from the others', and no check is made that two operands' holes
// overlap: operands change separate fields.
func NewStamp(a *Asm, opsLo, opsHi []int64, nlabels int, emit func(ops []int64, labels []Label)) (*Stamp, error) {
	if len(opsLo) != len(opsHi) {
		return nil, fmt.Errorf("amd64: stamp opsLo/opsHi length mismatch")
	}
	if len(opsLo) > 255 {
		return nil, fmt.Errorf("amd64: too many stamp operands (%d)", len(opsLo))
	}
	var (
		labBuf  [16]Label
		extBuf  [64]int32
		fixBuf  [32]fixup
		bindBuf [8]stampBind
		opsBuf  [8]int64
		p1Buf   [256]byte
		pMidBuf [256]byte
		pHiBuf  [256]byte
	)
	labels := labBuf[:0]
	if nlabels <= len(labBuf) {
		labels = labBuf[:nlabels]
	} else {
		labels = make([]Label, nlabels)
	}
	extBefore := extBuf[:0]
	probeFixes := fixBuf[:0]
	probeBinds := bindBuf[:0]
	p1 := p1Buf[:0]
	pMid := pMidBuf[:0]
	pHi := pHiBuf[:0]

	recordInto := func(ops []int64, dst []byte, fixes []fixup, binds []stampBind) ([]byte, []fixup, []stampBind, error) {
		a.Sized = true
		a.Reset()
		for i := range labels {
			labels[i] = a.NewLabel()
		}
		emit(ops, labels)
		if a.aligned {
			return nil, nil, nil, fmt.Errorf("amd64: a stamp with an alignment")
		}
		dst = append(dst[:0], a.buf...)
		fixes = fixes[:0]
		binds = binds[:0]
		needExt := len(a.fixups) + 1
		if cap(extBefore) < needExt {
			extBefore = make([]int32, needExt)
		} else {
			extBefore = extBefore[:needExt]
		}
		for i, f := range a.fixups {
			extBefore[i] = int32(len(fixes))
			if int(f.label) < nlabels {
				fixes = append(fixes, f)
				continue
			}
			// Internal label, bound inside emit: patch directly into dst.
			to := int(a.labels[f.label].pos)
			if to < 0 {
				return nil, nil, nil, fmt.Errorf("amd64: a stamp's own label not bound")
			}
			at := int(f.at)
			if uint8(f.kn)&^1 == fixJmp8 {
				d := to - (at + 1)
				if uint(d+128) > 255 {
					return nil, nil, nil, fmt.Errorf("amd64: a stamp's near jump %d bytes away", d)
				}
				dst[at] = byte(int8(d))
			} else {
				binary.LittleEndian.PutUint32(dst[at:], uint32(int32(to-(at+4))))
			}
		}
		extBefore[len(a.fixups)] = int32(len(fixes))
		for i := range nlabels {
			if lb := a.labels[i]; lb.pos >= 0 {
				binds = append(binds, stampBind{label: int32(i), at: lb.pos, first: extBefore[lb.first]})
			}
		}
		return dst, fixes, binds, nil
	}

	s := &Stamp{ops0: slices.Clone(opsLo)}
	var err error
	var b0 []byte
	if b0, probeFixes, probeBinds, err = recordInto(opsLo, nil, probeFixes, probeBinds); err != nil {
		a.Reset()
		return nil, err
	}
	s.bytes = b0
	if len(probeFixes) > 0 {
		s.fixes = slices.Clone(probeFixes)
	}
	if len(probeBinds) > 0 {
		s.binds = slices.Clone(probeBinds)
	}
	if len(s.bytes) > 0xffff {
		a.Reset()
		return nil, fmt.Errorf("amd64: stamp too large (%d bytes)", len(s.bytes))
	}
	for _, f := range s.fixes {
		if k := f.kind(); k == fixJmp32 || k == fixJcc32 {
			s.hasJump = true
			break
		}
	}

	var ops []int64
	if len(opsLo) <= len(opsBuf) {
		ops = opsBuf[:len(opsLo)]
	} else {
		ops = make([]int64, len(opsLo))
	}
	probe := func(op int, v int64, dst []byte) ([]byte, error) {
		copy(ops, opsLo)
		ops[op] = v
		var b []byte
		b, probeFixes, probeBinds, err = recordInto(ops, dst, probeFixes, probeBinds)
		if err != nil {
			return nil, err
		}
		if len(b) != len(s.bytes) || !slices.Equal(probeFixes, s.fixes) || !slices.Equal(probeBinds, s.binds) {
			return nil, fmt.Errorf("amd64: operand %d changes the stamp's form at %d", op, v)
		}
		return b, nil
	}
	for op := range opsLo {
		lo, hi := opsLo[op], opsHi[op]
		if hi < lo {
			a.Reset()
			return nil, fmt.Errorf("amd64: stamp operand %d has hi < lo", op)
		}
		if hi == lo {
			continue
		}
		b0 := s.bytes
		var b1 []byte
		if b1, err = probe(op, lo+1, p1); err != nil {
			a.Reset()
			return nil, err
		}
		p1 = b1
		mid := lo + (hi-lo)/2
		bMid := b1
		if mid != lo+1 {
			if bMid, err = probe(op, mid, pMid); err != nil {
				a.Reset()
				return nil, err
			}
			pMid = bMid
		}
		bHi := b1
		if hi != lo+1 {
			if bHi, err = probe(op, hi, pHi); err != nil {
				a.Reset()
				return nil, err
			}
			pHi = bHi
		}
		dMid := uint64(mid - lo)
		dHi := uint64(hi - lo)
		for i := 0; i < len(b0); {
			if b0[i] == b1[i] && b0[i] == bMid[i] && b0[i] == bHi[i] {
				i++
				continue
			}
			k1 := uint64(b1[i] - b0[i])
			if k1 != 0 && uint64(b0[i])+k1*dHi < 256 &&
				bMid[i]-b0[i] == byte(k1*dMid) && bHi[i]-b0[i] == byte(k1*dHi) {
				s.holes1 = append(s.holes1, stampHole1{at: uint16(i), op: uint8(op), k: uint8(k1)})
				i++
				continue
			}
			if i+4 <= len(b0) {
				v0 := binary.LittleEndian.Uint32(b0[i:])
				k4 := uint64(binary.LittleEndian.Uint32(b1[i:]) - v0)
				if k4 != 0 && uint64(v0)+k4*dHi < 1<<32 &&
					binary.LittleEndian.Uint32(bMid[i:])-v0 == uint32(k4*dMid) &&
					binary.LittleEndian.Uint32(bHi[i:])-v0 == uint32(k4*dHi) {
					s.holes4 = append(s.holes4, stampHole4{at: uint16(i), op: uint8(op), k: uint32(k4)})
					i += 4
					continue
				}
			}
			if i+8 <= len(b0) {
				v0 := binary.LittleEndian.Uint64(b0[i:])
				k8 := binary.LittleEndian.Uint64(b1[i:]) - v0
				if k8 != 0 &&
					binary.LittleEndian.Uint64(bMid[i:])-v0 == k8*dMid &&
					binary.LittleEndian.Uint64(bHi[i:])-v0 == k8*dHi {
					s.holes8 = append(s.holes8, stampHole8{at: uint16(i), op: uint8(op), k: k8})
					i += 8
					continue
				}
			}
			a.Reset()
			return nil, fmt.Errorf("amd64: operand %d changes byte %d unevenly", op, i)
		}
	}
	a.Reset()
	return s, nil
}

// CanStamp reports whether s, emitted here with labels, makes the bytes
// the calls it was recorded from would: false where one of its 32-bit
// jumps (fixJmp32, fixJcc32) is to a label already bound behind within a
// byte's reach, which Sized code makes two bytes long. Stamp does not
// check it: a caller checks it first where one of its jumps' labels may
// be bound that near behind the stamp, and emits the calls themselves
// where it reports false.
func (a *Asm) CanStamp(s *Stamp, labels []Label) bool {
	if !s.hasJump {
		return true
	}
	base := len(a.buf)
	alabs := a.labels
	for _, f := range s.fixes {
		if k := f.kind(); k == fixJmp32 || k == fixJcc32 {
			if p := int(alabs[labels[f.label]].pos); p >= 0 && p-(base+int(f.start)+2) >= -128 {
				return false
			}
		}
	}
	return true
}

// Stamp emits s with operands ops (within NewStamp's bounds) and external
// labels labels, in code made Sized: its bytes copied into the buffer's
// room where it has them, appended otherwise (which, in a zone's buffer,
// OutgrewRoom reports), each hole's field added k for each unit of its
// operand past ops0's, and its fixups made likewise, moved to where it
// is. A label it binds that is bound already panics, as Bind does.
func (a *Asm) Stamp(s *Stamp, ops []int64, labels []Label) {
	if !a.Sized {
		panic("amd64: a stamp in unsized code")
	}
	base := len(a.buf)
	nb := len(s.bytes)
	if cap(a.buf)-base >= nb {
		a.buf = a.buf[:base+nb]
		copy(a.buf[base:], s.bytes)
	} else {
		a.buf = append(a.buf, s.bytes...)
	}
	if len(s.holes1)|len(s.holes4)|len(s.holes8) != 0 {
		b := a.buf[base : base+nb]
		ops0 := s.ops0
		if len(ops0) > 0 {
			_ = ops[len(ops0)-1]
		}
		if len(s.holes1) != 0 {
			for _, h := range s.holes1 {
				b[h.at] += h.k * byte(ops[h.op]-ops0[h.op])
			}
		}
		if len(s.holes4) != 0 {
			for _, h := range s.holes4 {
				at := int(h.at)
				s4 := b[at : at+4]
				binary.LittleEndian.PutUint32(s4, binary.LittleEndian.Uint32(s4)+h.k*uint32(ops[h.op]-ops0[h.op]))
			}
		}
		if len(s.holes8) != 0 {
			for _, h := range s.holes8 {
				at := int(h.at)
				s8 := b[at : at+8]
				binary.LittleEndian.PutUint64(s8, binary.LittleEndian.Uint64(s8)+h.k*uint64(ops[h.op]-ops0[h.op]))
			}
		}
	}
	fi := len(a.fixups)
	if nf := len(s.fixes); nf != 0 {
		b32 := int32(base)
		if cap(a.fixups)-fi >= nf {
			dst := a.fixups[fi : fi+nf]
			_ = dst[nf-1]
			for i, f := range s.fixes {
				dst[i] = fixup{start: f.start + b32, at: f.at + b32, label: int32(labels[f.label]), kn: f.kn}
			}
			a.fixups = a.fixups[:fi+nf]
		} else {
			for _, f := range s.fixes {
				a.fixups = append(a.fixups, fixup{start: f.start + b32, at: f.at + b32, label: int32(labels[f.label]), kn: f.kn})
			}
		}
	}
	if len(s.binds) != 0 {
		alabs := a.labels
		b32 := int32(base)
		f32 := int32(fi)
		for _, bd := range s.binds {
			l := labels[bd.label]
			if alabs[l].pos >= 0 {
				panic("amd64: label bound twice")
			}
			alabs[l] = label{pos: bd.at + b32, first: bd.first + f32}
		}
	}
}

// Bytes is how many bytes s emits.
func (s *Stamp) Bytes() int { return len(s.bytes) }

package arm64

import (
	"fmt"
	"slices"
)

// A Stamp is a run of instructions recorded from the assembler's own
// calls (NewStamp) and emitted again by copying it (Stamp), its operands
// added into the fields they change and its branches to its labels
// noted: for a template a compiler emits thousands of times, the same
// words its calls would have encoded, without encoding them anew.
// Nothing changes a Stamp once NewStamp has made it: compiles on any
// goroutine may stamp one at once.
type Stamp struct {
	words []uint32
	// ops0 are the operands it was recorded with; holes the words an
	// operand changes, by k for each unit of it past ops0's.
	ops0  []int64
	holes []stampHole
	// fixes are its branches to its labels (fixup's label the label's
	// index), and binds the labels it binds.
	fixes []fixup
	binds []stampBind
}

type stampHole struct {
	at int32
	op int32
	k  uint32
}

type stampBind struct{ label, at int32 }

// NewStamp records emit's instructions as a Stamp. emit emits them on a,
// an assembler of the caller's that NewStamp resets before each call, with
// the operands ops and the labels labels, which it may branch to or bind
// but never take the address of; any label it makes itself it binds, and
// it makes no Table. Each operand changes the words linearly, as an
// offset or an immediate within its form does: NewStamp records emit at
// ops0, then each operand stepped by 1 and by 2, and refuses a stamp whose
// words do not follow. The caller emits the stamp only for operands whose
// forms are ops0's.
func NewStamp(a *Asm, ops0 []int64, nlabels int, emit func(ops []int64, labels []Label)) (*Stamp, error) {
	record := func(ops []int64) (words []uint32, fixes []fixup, binds []stampBind, err error) {
		*a = Asm{Unpooled: true}
		labels := make([]Label, nlabels)
		for i := range labels {
			labels[i] = a.NewLabel()
		}
		emit(ops, labels)
		if len(a.tableRefs) != 0 || len(a.near)+len(a.far) != 0 {
			return nil, nil, nil, fmt.Errorf("arm64: a stamp with a table or a pool")
		}
		words = slices.Clone(a.buf)
		for _, f := range a.fixups {
			if int(f.label) < nlabels {
				fixes = append(fixes, f)
				continue
			}
			// A label of emit's own, bound in it: the branch's offset now.
			to := int(a.labels[f.label])
			if to < 0 {
				return nil, nil, nil, fmt.Errorf("arm64: a stamp's own label not bound")
			}
			d := to - int(f.at)
			if f.kind == fixB {
				words[f.at] |= uint32(d) & (1<<26 - 1)
			} else {
				words[f.at] |= (uint32(d) & (1<<19 - 1)) << 5
			}
		}
		for i := range nlabels {
			if at := a.labels[i]; at >= 0 {
				binds = append(binds, stampBind{int32(i), at})
			}
		}
		return words, fixes, binds, nil
	}
	s := &Stamp{ops0: slices.Clone(ops0)}
	var err error
	if s.words, s.fixes, s.binds, err = record(ops0); err != nil {
		return nil, err
	}
	ops := slices.Clone(ops0)
	for op := range ops0 {
		var w [2][]uint32
		for step := range 2 {
			copy(ops, ops0)
			ops[op] += int64(step + 1)
			words, fixes, binds, err := record(ops)
			if err != nil {
				return nil, err
			}
			if len(words) != len(s.words) || !slices.Equal(fixes, s.fixes) || !slices.Equal(binds, s.binds) {
				return nil, fmt.Errorf("arm64: operand %d changes the stamp's form", op)
			}
			w[step] = words
		}
		for i, w0 := range s.words {
			k := w[0][i] - w0
			if w[1][i]-w0 != 2*k {
				return nil, fmt.Errorf("arm64: operand %d changes word %d unevenly", op, i)
			}
			if k != 0 {
				s.holes = append(s.holes, stampHole{int32(i), int32(op), k})
			}
		}
	}
	*a = Asm{}
	return s, nil
}

// Stamp emits s with the operands ops, of ops0's forms, and its labels
// labels, in code made Unpooled: its words copied into the buffer's room
// where it has them, appended otherwise (which, in a zone's buffer,
// OutgrewRoom reports), each hole's word added k for each unit of its
// operand past ops0's, and its fixups made likewise, moved to where it
// is. A branch to a label already bound is a fixup here where the call
// would have written its offset at once: the same word once Finish
// resolves it, or, past its reach, Finish's ErrOutOfRange, as for a
// branch forward past its reach in code made Unpooled. A label it binds that is bound already
// panics, as Bind does.
func (a *Asm) Stamp(s *Stamp, ops []int64, labels []Label) {
	if !a.Unpooled {
		panic("arm64: a stamp in code with pools")
	}
	base := len(a.buf)
	nw := len(s.words)
	if cap(a.buf)-base >= nw {
		a.buf = a.buf[:base+nw]
		copy(a.buf[base:], s.words)
	} else {
		a.buf = append(a.buf, s.words...)
	}
	w := a.buf[base:]
	if len(s.holes) != 0 {
		ops0 := s.ops0
		for _, h := range s.holes {
			w[h.at] += h.k * uint32(ops[h.op]-ops0[h.op])
		}
	}
	if nf := len(s.fixes); nf != 0 {
		fi := len(a.fixups)
		if cap(a.fixups)-fi >= nf {
			dst := a.fixups[fi : fi+nf]
			_ = dst[nf-1]
			for i, f := range s.fixes {
				dst[i] = fixup{f.at + int32(base), int32(labels[f.label]), f.kind}
			}
			a.fixups = a.fixups[:fi+nf]
		} else {
			for _, f := range s.fixes {
				a.fixups = append(a.fixups, fixup{f.at + int32(base), int32(labels[f.label]), f.kind})
			}
		}
	}
	if len(s.binds) != 0 {
		alabs := a.labels
		for _, b := range s.binds {
			l := labels[b.label]
			if alabs[l] >= 0 {
				panic("arm64: label bound twice")
			}
			alabs[l] = b.at + int32(base)
		}
	}
}

// Words is how many instructions s is.
func (s *Stamp) Words() int { return len(s.words) }

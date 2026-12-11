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
// an assembler of the caller's that NewStamp resets before each call (its
// buffers reused, and left reset and Unpooled), with the operands ops and
// the labels labels, which it may branch to, take the address of (ADR) or
// bind; any label it makes itself it binds, and it makes no Table. Each operand changes the words linearly, as an
// offset or an immediate within its form does: NewStamp records emit at
// ops0, then each operand stepped by 1 and by 2, and refuses a stamp whose
// words do not follow. The caller emits the stamp only for operands whose
// forms are ops0's.
func NewStamp(a *Asm, ops0 []int64, nlabels int, emit func(ops []int64, labels []Label)) (*Stamp, error) {
	var (
		labBuf  [16]Label
		fixBuf  [32]fixup
		bindBuf [8]stampBind
		opsBuf  [8]int64
		w0Buf   [128]uint32
		w1Buf   [128]uint32
	)
	labels := labBuf[:0]
	if nlabels <= len(labBuf) {
		labels = labBuf[:nlabels]
	} else {
		labels = make([]Label, nlabels)
	}
	probeFixes := fixBuf[:0]
	probeBinds := bindBuf[:0]
	w := [2][]uint32{w0Buf[:0], w1Buf[:0]}

	recordInto := func(ops []int64, dst []uint32, fixes []fixup, binds []stampBind) ([]uint32, []fixup, []stampBind, error) {
		a.Unpooled = true
		a.Reset()
		for i := range labels {
			labels[i] = a.NewLabel()
		}
		emit(ops, labels)
		if len(a.tableRefs) != 0 || len(a.near)+len(a.far) != 0 {
			return nil, nil, nil, fmt.Errorf("arm64: a stamp with a table or a pool")
		}
		dst = append(dst[:0], a.buf...)
		fixes = fixes[:0]
		binds = binds[:0]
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
				dst[f.at] |= uint32(d) & (1<<26 - 1)
			} else {
				dst[f.at] |= (uint32(d) & (1<<19 - 1)) << 5
			}
		}
		for i := range nlabels {
			if at := a.labels[i]; at >= 0 {
				binds = append(binds, stampBind{int32(i), at})
			}
		}
		return dst, fixes, binds, nil
	}
	s := &Stamp{ops0: slices.Clone(ops0)}
	var err error
	if s.words, probeFixes, probeBinds, err = recordInto(ops0, nil, probeFixes, probeBinds); err != nil {
		a.Reset()
		return nil, err
	}
	if len(probeFixes) > 0 {
		s.fixes = slices.Clone(probeFixes)
	}
	if len(probeBinds) > 0 {
		s.binds = slices.Clone(probeBinds)
	}
	var ops []int64
	if len(ops0) <= len(opsBuf) {
		ops = opsBuf[:len(ops0)]
	} else {
		ops = make([]int64, len(ops0))
	}
	for op := range ops0 {
		for step := range 2 {
			copy(ops, ops0)
			ops[op] += int64(step + 1)
			var words []uint32
			words, probeFixes, probeBinds, err = recordInto(ops, w[step], probeFixes, probeBinds)
			if err != nil {
				a.Reset()
				return nil, err
			}
			if len(words) != len(s.words) || !slices.Equal(probeFixes, s.fixes) || !slices.Equal(probeBinds, s.binds) {
				a.Reset()
				return nil, fmt.Errorf("arm64: operand %d changes the stamp's form", op)
			}
			w[step] = words
		}
		for i, w0 := range s.words {
			k := w[0][i] - w0
			if w[1][i]-w0 != 2*k {
				a.Reset()
				return nil, fmt.Errorf("arm64: operand %d changes word %d unevenly", op, i)
			}
			if k != 0 {
				s.holes = append(s.holes, stampHole{int32(i), int32(op), k})
			}
		}
	}
	a.Reset()
	return s, nil
}

// CanStamp reports whether s emitted here with labels makes the words of
// the sequence emitted directly: always in Unpooled code, and in pooled
// code where no pool falls due within s and no fixup of it is to a bound
// label past its reach. The pools after it in pooled code may fall at
// other places than the direct sequence's would: a branch the stamp
// resolved within itself is queued for none, where the direct sequence's
// could have brought a pool forward. Either place keeps every branch in
// reach, and the code means the same.
func (a *Asm) CanStamp(s *Stamp, labels []Label) bool {
	if a.Unpooled {
		return true
	}
	return a.canStampPooled(s, labels)
}

//go:noinline
func (a *Asm) canStampPooled(s *Stamp, labels []Label) bool {
	base := len(a.buf)
	if a.due != 0 && a.blocked == 0 && base+len(s.words) >= a.limit {
		return false
	}
	alabs := a.labels
	near, far := a.nearReach(), a.farReach()
	for _, f := range s.fixes {
		if to := int(alabs[labels[f.label]]); to >= 0 {
			d := to - (base + int(f.at))
			if f.kind == fixB {
				if d < -far {
					return false
				}
			} else if d < -near {
				return false
			}
		}
	}
	return true
}

// Stamp emits s with the operands ops, of ops0's forms, and its labels
// labels: in Unpooled code directly, and in pooled code when CanStamp
// reported true. Its words are copied into the buffer's room where it has
// them, each hole's word added k for each unit of its operand past ops0's,
// and its fixups made likewise, moved to where it is (and queued for pools
// when !Unpooled). A label it binds that is bound already panics, as Bind
// does.
func (a *Asm) Stamp(s *Stamp, ops []int64, labels []Label) {
	base := len(a.buf)
	nw := len(s.words)
	if cap(a.buf)-base >= nw {
		a.buf = a.buf[:base+nw]
		copy(a.buf[base:], s.words)
	} else {
		a.buf = append(a.buf, s.words...)
	}
	if len(s.holes) != 0 {
		w := a.buf[base : base+nw]
		ops0 := s.ops0
		if len(ops0) > 0 {
			_ = ops[len(ops0)-1]
		}
		for _, h := range s.holes {
			w[h.at] += h.k * uint32(ops[h.op]-ops0[h.op])
		}
	}
	if nf := len(s.fixes); nf != 0 {
		if a.Unpooled {
			fi := len(a.fixups)
			b32 := int32(base)
			if cap(a.fixups)-fi >= nf {
				dst := a.fixups[fi : fi+nf]
				_ = dst[nf-1]
				for i, f := range s.fixes {
					dst[i] = fixup{f.at + b32, int32(labels[f.label]), f.kind}
				}
				a.fixups = a.fixups[:fi+nf]
			} else {
				for _, f := range s.fixes {
					a.fixups = append(a.fixups, fixup{f.at + b32, int32(labels[f.label]), f.kind})
				}
			}
		} else {
			a.stampFixupsPooled(s, base, labels)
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

//go:noinline
func (a *Asm) stampFixupsPooled(s *Stamp, base int, labels []Label) {
	alabs := a.labels
	nearDue, farDue := a.nearDue(), a.farDue()
	b32 := int32(base)
	for _, f := range s.fixes {
		l := labels[f.label]
		at := base + int(f.at)
		if alabs[l] < 0 {
			if f.kind != fixAdr && f.kind != fixLit || a.isTable(l) {
				var due int
				if f.kind != fixB {
					a.near = append(a.near, int32(len(a.fixups)))
					due = at + nearDue
				} else {
					a.far = append(a.far, int32(len(a.fixups)))
					due = at + farDue
				}
				if a.due == 0 || due < a.due {
					a.due = due
					a.relimit()
				}
			}
		}
		a.fixups = append(a.fixups, fixup{f.at + b32, int32(l), f.kind})
	}
}

// Words is how many instructions s is.
func (s *Stamp) Words() int { return len(s.words) }

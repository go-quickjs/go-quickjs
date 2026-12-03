package nativegen

import (
	"fmt"
	"slices"
	"sort"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// stencilGen is nativeGen's stencil mode on amd64 (stencil.go): the
// handlers emitted again, each as a stencil, with every jump of 32 bits
// (Asm's Long) so that the compiler can lay a stencil's parts apart.
type stencilGen struct {
	// poison is where the labels of the handlers' block that no stencil
	// has -- the exit stub's, the exit to nativeRun's, a light call's
	// return -- are bound, outside every stencil: a stencil that jumps to
	// one jumps out of itself, which finish refuses.
	poison Label
	exit   Label
	ret    Label
	// cur is the stencil being emitted, recs every one.
	cur  *stencilRec
	recs []*stencilRec
	// fieldReg holds, where fieldKind is set, the branch offset of the
	// instruction's field fieldKind says (immSC, immBC), for taken.
	fieldReg  Reg
	fieldKind uint8
	// cold is the out-of-line code of the stencil's feedback part.
	cold []func()
	// lists' lengths at the stencil's start: what its handler adds to the
	// emitter's out-of-line lists is its own cold code.
	late, after, last, endN, tail, mega, megaIdx, final int
	// stencils are the stencils made, by operation, and refused why each
	// operation of stencilOps was not.
	stencils []Stencil
	refused  map[bytecode.ROp]string
}

// stencilRec is a stencil as emitted: its labels and its holes, by their
// positions before Finish, and the positions of its own writes of RBX.
type stencilRec struct {
	op                 bytecode.ROp
	start, hotEnd, end Label
	holes              []stencilHolePos
	ownRBX             []int
	why                string
}

type stencilHolePos struct {
	pos  int
	kind uint8
	arg  int32
}

func (s *stencilGen) start(g *nativeGen) {
	a := g.a
	a.Long = true
	s.poison = a.NewLabel()
	a.Bind(s.poison)
	// What a jump out of a stencil to the handlers' block's own code
	// lands on: an int3, never run.
	a.Nop(0)
	a.Bind(g.exit)
	a.Bind(g.exitRet)
	a.Bind(g.exitAfter)
	a.Bind(g.contB)
	a.Bind(g.contA)
	a.Bind(g.contSuper)
	a.Quad(0xCCCCCCCCCCCCCCCC)
	s.exit, s.ret = g.exit, g.exitRet
}

// begin starts op's stencil: the instruction's word in RAX, its exits
// the stencil's own, then the feedback variant's part, which goes on in
// plain's body by falling into it.
func (s *stencilGen) begin(g *nativeGen, op bytecode.ROp) {
	a := g.a
	r := &stencilRec{op: op, start: a.NewLabel(), hotEnd: a.NewLabel(), end: a.NewLabel()}
	s.cur = r
	s.recs = append(s.recs, r)
	s.fieldKind = 0
	s.late, s.after, s.last, s.endN = len(g.late), len(g.after), len(g.last), len(g.end)
	s.tail, s.mega, s.megaIdx, s.final = len(g.tail), len(g.mega), len(g.megaIdx), len(g.final)
	a.Bind(r.start)
	a.MovAddr(RAX, 0x7FFFFFFFFFFFFFF0)
	r.holes = append(r.holes, stencilHolePos{pos: a.Len() - 8, kind: holeWord})
	g.exit, g.exitRet = a.NewLabel(), a.NewLabel()
	if fb := feedbackVariant(); fb.has(op) {
		plainL := a.NewLabel()
		latticeStencil = s
		defer func() { latticeStencil = nil }()
		if !feedbackPartAMD64(a, fb, op, feedbackHooks{
			plain: func(main bool) {
				if !main {
					a.Jmp(plainL)
				}
			},
			later:   func(f func()) { s.cold = append(s.cold, f) },
			stencil: true,
		}) {
			r.why = "unfused in the feedback dispatcher"
		}
		a.Bind(plainL)
	}
}

// end ends the stencil: its hot part, then its cold part -- the feedback
// part's out-of-line code, what its handler left in the emitter's lists,
// and its exits.
func (s *stencilGen) end(g *nativeGen) {
	a := g.a
	r := s.cur
	a.Bind(r.hotEnd)
	flush := func(list *[]func(), n int) bool {
		ran := len(*list) > n
		for i := n; i < len(*list); i++ {
			(*list)[i]()
		}
		*list = (*list)[:n]
		return ran
	}
	for more := true; more; {
		// What out-of-line code adds to the lists, or to the cold code, is
		// laid too.
		more = false
		for len(s.cold) > 0 {
			f := s.cold[0]
			s.cold = s.cold[1:]
			f()
			more = true
		}
		for _, l := range []struct {
			list *[]func()
			n    int
		}{{&g.late, s.late}, {&g.after, s.after}, {&g.last, s.last}, {&g.end, s.endN}, {&g.tail, s.tail}, {&g.mega, s.mega}, {&g.megaIdx, s.megaIdx}, {&g.final, s.final}} {
			if flush(l.list, l.n) {
				more = true
			}
		}
	}
	// A miss: plain's handler of the operation, the instruction in RAX
	// again, which does what the interpreter does and dispatches, through
	// the baseline table, back into baseline code.
	a.Bind(g.exit)
	r.holes = append(r.holes, stencilHolePos{pos: a.Len(), kind: holeMiss})
	a.Load(RAX, RBX, 0)
	a.JmpMem(R13, 8*int32(stencilMissSlot(r.op)))
	a.Bind(g.exitRet)
	a.JmpMem(R13, 8*slotExitRet)
	a.Bind(r.end)
	g.exit, g.exitRet = s.exit, s.ret
	s.cur = nil
}

// next is a stencil's next: RBX past the instruction, as the handler
// moves it, and a jump to the next instruction's code.
func (s *stencilGen) next(g *nativeGen) {
	a := g.a
	r := s.cur
	r.ownRBX = append(r.ownRBX, a.Len())
	a.OpImm(Add, RBX, 8, true)
	a.JmpLong(r.end)
	r.holes = append(r.holes, stencilHolePos{pos: a.Len() - 4, kind: holeNext})
}

// imm is a stencil's operand, decoded at compile time: r the 32-bit
// immediate of the hole of kind, zero- or sign-extended as the handler's
// decoding extends it.
func (s *stencilGen) imm(g *nativeGen, r Reg, kind uint8) {
	a := g.a
	switch kind {
	case holeA16, holeB16, holeC16:
		a.MovImm(r, 0x7FFF0000)
	default:
		a.MovImm(r, 0xFFFFFFFF80000000)
	}
	s.cur.holes = append(s.cur.holes, stencilHolePos{pos: a.Len() - 4, kind: kind})
}

// skip is a stencil's jump past its partner, a fused operation's: RBX
// moved by two instructions, as the handler moves it, and a jump to the
// code of the instruction after the partner.
func (s *stencilGen) skip(g *nativeGen) {
	a := g.a
	r := s.cur
	r.ownRBX = append(r.ownRBX, a.Len())
	a.OpImm(Add, RBX, 16, true)
	a.JmpLong(r.end)
	r.holes = append(r.holes, stencilHolePos{pos: a.Len() - 4, kind: holeNext2})
}

// field notes that r holds the branch offset of the field kind says.
func (s *stencilGen) field(r Reg, kind uint8) {
	s.fieldReg, s.fieldKind = r, kind
}

// taken is a stencil's branch taken, the budget spent as the handler
// spends it: RBX the target, as the handler moves it, and a jump to the
// target's code where the offset's field is known; a dispatch, through the
// baseline table, where not.
func (s *stencilGen) taken(g *nativeGen, off Reg) {
	a := g.a
	r := s.cur
	r.ownRBX = append(r.ownRBX, a.Len())
	a.LeaIdx(RBX, RBX, off, 8, 8)
	if s.fieldKind != 0 && s.fieldReg == off {
		a.JmpLong(r.end)
		r.holes = append(r.holes, stencilHolePos{pos: a.Len() - 4, kind: s.fieldKind})
		s.fieldKind = 0
		return
	}
	g.dispatch()
}

// finish makes the stencils of the code Finish made: each operation of
// stencilOps whose stencil keeps to itself -- every jump in it to a label
// in it -- and moves RBX only by its own next and taken.
func (s *stencilGen) finish(a *Asm, code []byte) {
	type branch struct{ at, size, to int }
	var branches []branch
	a.Branches(func(at, size, to int) { branches = append(branches, branch{at, size, to}) })
	sort.Slice(branches, func(i, j int) bool { return branches[i].at < branches[j].at })
	s.refused = map[bytecode.ROp]string{}
	for _, r := range s.recs {
		if !slices.Contains(stencilOps, r.op) {
			continue
		}
		if r.why != "" {
			s.refused[r.op] = r.why
			continue
		}
		start, hot, end := a.Offset(r.start), a.Offset(r.hotEnd), a.Offset(r.end)
		// The hot part ends with the stencil's own path: after its first
		// jump to the next instruction, or after its first branch taken
		// where that follows, which a loop's back edge takes. What the
		// handler lays after them is reached by its jumps alone -- a
		// BigInt's or a pointer's slower path -- and goes with the cold
		// part.
		split := -1
		for _, k := range []uint8{holeNext, holeBranchSC, holeBranchBC} {
			for _, h := range r.holes {
				if h.kind == k {
					if at := a.Moved(h.pos) + 4; at > split {
						split = at
					}
					break
				}
			}
		}
		if split > start && split < hot {
			hot = split
		}
		st := Stencil{Op: r.op, Code: append([]byte(nil), code[start:end]...), Hot: hot - start}
		holeAt := map[int]bool{}
		for _, h := range r.holes {
			at := a.Moved(h.pos)
			holeAt[at] = true
			hole := Hole{At: int32(at - start), Kind: h.kind, Arg: h.arg}
			if h.kind == holeMiss {
				hole.Arg = int32(stencilMissSlot(r.op))
				if !slices.Equal(code[at:at+11], []byte{0x48, 0x8B, 0x43, 0x00, 0x41, 0xFF, 0xA5, byte(8 * hole.Arg), byte(8 * hole.Arg >> 8), 0, 0}) {
					r.why = "a miss not of the form the compiler counts"
				}
			}
			st.Holes = append(st.Holes, hole)
		}
		own := map[int]bool{}
		for _, p := range r.ownRBX {
			own[a.Moved(p)] = true
		}
		i := sort.Search(len(branches), func(i int) bool { return branches[i].at >= start })
		for ; i < len(branches) && branches[i].at < end; i++ {
			b := branches[i]
			if holeAt[b.at] {
				continue
			}
			if b.to < start || b.to >= end {
				r.why = fmt.Sprintf("a jump at %d to %d, outside the stencil", b.at-start, b.to-start)
				break
			}
			if (b.at < hot) != (b.to < hot) {
				if b.size != 4 {
					r.why = "a short jump between its parts"
					break
				}
				st.Holes = append(st.Holes, Hole{At: int32(b.at - start), Kind: holeRel, Arg: int32(b.to - start)})
			}
		}
		if r.why == "" {
			if at, ok := movesRBX(code, start, end, own); ok {
				r.why = fmt.Sprintf("a move of RBX or a load of RAX past the instruction at %d: % x", at-start, code[at:min(at+7, end)])
			}
		}
		if r.why != "" {
			s.refused[r.op] = r.why
			continue
		}
		slices.SortFunc(st.Holes, func(x, y Hole) int { return int(x.At - y.At) })
		s.stencils = append(s.stencils, st)
	}
}

// movesRBX reports where code[start:end] may write RBX, other than at the
// stencil's own writes, or load RAX from past RBX's instruction: a scan
// of every byte for the encodings the assembler gives those, which may see
// one where none is (an immediate's bytes) but misses none of its forms.
func movesRBX(code []byte, start, end int, own map[int]bool) (int, bool) {
	for i := start; i+2 < end; i++ {
		if own[i] {
			continue
		}
		rex, op, m := code[i], code[i+1], code[i+2]
		if rex&0xF0 != 0x40 {
			continue
		}
		if rex == 0x48 && op == 0x8B && m == 0x5F && i+3 < end && int32(code[i+3]) == ncIP && ncIP < 128 {
			// reload's RBX from the context's ip, where the barrier's
			// store (ptrStore) kept it: the instruction's address again.
			continue
		}
		w, r, b := rex&8 != 0, rex&4 != 0, rex&1 != 0
		reg, rm, mod := (m>>3)&7, m&7, m>>6
		switch op {
		case 0x8B, 0x8D:
			// A load or a lea into RBX; a load of RAX from RBX past its
			// instruction.
			if !r && reg == 3 {
				return i, true
			}
			if op == 0x8B && w && !r && reg == 0 && !b && rm == 3 && mod != 0 && mod != 3 && !(mod == 1 && i+3 < end && code[i+3] == 0) {
				return i, true
			}
		case 0x89:
			if mod == 3 && !b && rm == 3 {
				return i, true
			}
		case 0x83, 0x81:
			if mod == 3 && !b && rm == 3 && (reg == 0 || reg == 5) {
				return i, true
			}
		}
	}
	return 0, false
}

// stencilsAMD64 makes amd64's stencils from the layout loaded: plain's
// handlers emitted in stencil mode, each with the feedback variant's part.
// An operation of stencilOps it cannot make a stencil of is an error.
func stencilsAMD64() ([]Stencil, error) {
	s := &stencilGen{}
	g := &nativeGen{a: &Asm{}, v: plain, s: s}
	if _, err := nativeEmitWith(g); err != nil {
		return nil, err
	}
	if len(s.refused) > 0 {
		var ops []bytecode.ROp
		for op := range s.refused {
			ops = append(ops, op)
		}
		slices.Sort(ops)
		msg := ""
		for _, op := range ops {
			msg += fmt.Sprintf("\n\t%s: %s", op, s.refused[op])
		}
		return nil, fmt.Errorf("nativegen: amd64: no stencil of%s", msg)
	}
	return stencilSet(s.stencils), nil
}

//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"cmp"
	"math/bits"
	"slices"
	"sync/atomic"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// regStringAddOf records a string addition at register pc of c for the
// first compile (regCode's stringAdds). Only the slow paths' marking forms
// call it (addMark, stringMark, addImmMark, addPropMark), which they call
// where the JIT runs.
func regStringAddOf(c *regCode, pc int) {
	marks := c.stringAdds.Load()
	if marks == nil {
		bits := make([]atomic.Uint32, (len(c.rc.Code)+31)/32)
		marks = &bits
		if !c.stringAdds.CompareAndSwap(nil, marks) {
			marks = c.stringAdds.Load()
		}
	}
	word, bit := &(*marks)[pc>>5], uint32(1)<<(pc&31)
	if word.Load()&bit == 0 {
		word.Or(bit)
	}
}

// Elements' kinds learned at register code's exits (jitRegElemSeen,
// jitRegStringAddSeen): an element read that met a typed array, a BigInt
// typed array, a string or an object read by a name, an element write to an
// object native code does not store to, an addition that met a string --
// kept by register pc in what the function's register code learned
// (jitState's regLearned), its lists (typedReads, stringReads, keyedReads,
// keyedWrites), and the lowering's hints (jitLearned's regHints), with
// which every lowering of its register code is made (jitRegLower).

// jitRegLower is cl's register code rc lowered as kind says -- for an entry
// (jitLowerSSA), hot (jitLowerHot), or for native callers and inlining
// (jitLowerInline) -- with the hints its code learned at its exits, from
// the runtime's programs (regLowered): each kind is lowered once for the
// hints as they are, and again once its code has learned more
// (regLowering). A compile asks for its function's program and for each
// callee's it inlines, and a function is compiled again as it learns and
// inlined into each of its callers: lowered anew at every ask, Octane's
// Typescript lowered some 0.6 GB of programs a run, half its compiles'
// time. A program is checked (ir.Program's Validate) once, as it is
// lowered, its error the lowering's: checked at every ask, the checks of
// the callees inlined were a sixth of the build's time.
func (r *Runtime) jitRegLower(cl *closure, rc *bytecode.RegCode, kind jitLowerKind) (*ir.Program, error) {
	_, l, h := r.jitRegLowering(cl, rc)
	if l == nil {
		return jitRegLowerWith(rc, cl.fn, kind, h)
	}
	if !l.done[kind] {
		s := r.jit
		got := jitRegLowerKinds(rc, cl.fn, kind, h)
		s.regKeepLowered(l, &got)
	}
	return l.progs[kind], l.errs[kind]
}

// regKeepLowered keeps in l, a function's lowering (regLowering), what got
// lowered of the kinds l has none of, made of the function's register code
// with l's hints, and counts it in what the JIT holds once for each program
// (jitLowering's footprint): a lowering made on the runtime's goroutine
// (jitRegLower), or made on a worker for a compile in the background and
// kept at its install (regKeepLoweredAt). It reports whether it kept any.
func (s *jitState) regKeepLowered(l *jitLowering, got *jitLowered) bool {
	n := l.footprint()
	kept := false
	for k := range got.done {
		if got.done[k] && !l.done[k] {
			l.progs[k], l.errs[k], l.done[k] = got.progs[k], got.errs[k], true
			kept = true
		}
	}
	n = l.footprint() - n
	l.bytes += n
	s.lowerBytes += n
	return kept
}

// regKeepLoweredAt is regKeepLowered for cl's function, its register code
// rc, of got lowered on a worker with hints h (jitRegHintsNow's, copied as
// they were) at the install of the compile that lowered it there: kept
// where the hints taken now (jitRegLowering) are h still, the kinds the
// function's lowering has none of -- one lowered meanwhile on the
// runtime's goroutine stays -- and nothing kept where they have grown
// since, which the next ask lowers anew.
func (r *Runtime) regKeepLoweredAt(cl *closure, rc *bytecode.RegCode, h *jitcompile.Hints, got *jitLowered) bool {
	_, l, now := r.jitRegLowering(cl, rc)
	if l == nil || !jitHintsSame(&now, h) {
		return false
	}
	return r.jit.regKeepLowered(l, got)
}

// jitRegHintsCopy is the hints cl's function's register code rc would be
// lowered with now -- what jitRegLowering would take, KeepParams among
// them, taken by the same code (jitHintsTake, jitLoopCallsTake) -- in a
// copy of their own, its lists the learned ones' headers where nothing is
// taken past them, which no write changes (an entry is appended past a
// list's length, and a list sorted or inserted into anew is a copy:
// jitHintInsert, jitHintSortIfGrown), the function's key, and its
// lowering's programs (cached) where they were lowered with those hints,
// nil where not: nothing of the runtime's written -- no state made for the
// function, nothing lowered again or anew -- for a snapshot's gather to
// hand a worker.
func (r *Runtime) jitRegHintsCopy(cl *closure, rc *bytecode.RegCode) (key jitKey, h jitcompile.Hints, cached *jitLowered) {
	h.KeepParams = r.nodeQuirks && !cl.fn.Strict
	s := r.jit
	if s == nil || rc == nil || rc != cl.fn.RegCompiled() {
		return jitKey{}, h, nil
	}
	key = r.jitRegKeyOf(cl)
	if e := s.regLearned[key]; e != nil {
		// The learned lists' headers, cut to their lengths: existing elements are
		// never overwritten in place (appends write past the clipped length, and
		// out-of-order inserts/sorts allocate a fresh slice), so the copy shares
		// what they hold safely.
		x := &e.regHints
		h.StringAdds, h.ElementReads = slices.Clip(x.StringAdds), slices.Clip(x.ElementReads)
		h.StringReads, h.WholeOps = slices.Clip(x.StringReads), slices.Clip(x.WholeOps)
		h.BigInts, h.LoopCalls = slices.Clip(x.BigInts), slices.Clip(x.LoopCalls)
	}
	// What the copy's taking looks at is counted nowhere: the learned
	// hints' taking (jitRegLowering) is the same work, and counted.
	var steps int
	jitHintsTake(&h, cl, rc, &steps)
	if calls := r.jitLoopCallsHeld(cl); calls != nil {
		r.jitLoopCallsTake(&h, rc, calls, &steps)
	}
	if l := s.regLowered[key]; l != nil {
		lh := l.hints
		lh.KeepParams = h.KeepParams
		if jitHintsSame(&lh, &h) {
			cached = &jitLowered{done: l.done, progs: l.progs, errs: l.errs}
		}
	}
	return key, h, cached
}

// jitHintAppend appends pc to *dst unless it is there, of a register code
// of n instructions: past 32 entries it keeps which are in a bitset,
// *seen, made then, so that a large function's hints take no time
// quadratic in them. It appends, past the list's length, and writes no
// element in place; jitHintsTake sorts what it appended. It adds to
// *steps the entries it looked at (jitEntry's hintSteps).
func jitHintAppend(dst *[]int32, seen *[]uint64, n int, pc int32, steps *int) {
	if *seen == nil {
		*steps += len(*dst)
		if len(*dst) < 32 {
			if !slices.Contains(*dst, pc) {
				*dst = append(*dst, pc)
			}
			return
		}
		bits := make([]uint64, (n+63)/64)
		for _, x := range *dst {
			if x >= 0 && int(x) < n {
				bits[x>>6] |= 1 << (uint(x) & 63)
			}
		}
		*seen = bits
	}
	*steps++
	if pc >= 0 && int(pc) < n {
		w := &(*seen)[pc>>6]
		mask := uint64(1) << (uint(pc) & 63)
		if *w&mask != 0 {
			return
		}
		*w |= mask
		*dst = append(*dst, pc)
		return
	}
	*steps += len(*dst)
	if !slices.Contains(*dst, pc) {
		*dst = append(*dst, pc)
	}
}

// jitHintHas reports whether pc is in s, a hint list, sorted
// (jitcompile.Hints), adding to *steps the entries a search looks at.
func jitHintHas(s []int32, pc int32, steps *int) bool {
	*steps += bits.Len(uint(len(s)))
	_, ok := slices.BinarySearch(s, pc)
	return ok
}

// jitListHas reports whether pc is in s, a list kept sorted
// (jitHintInsert), searched by halves where no count of the steps is kept.
func jitListHas(s []int32, pc int32) bool {
	_, ok := slices.BinarySearch(s, pc)
	return ok
}

// jitHintInsert inserts pc into the sorted slice *dst without modifying any
// existing element in place, so clipped copies (jitRegHintsCopy) that share
// the backing array remain immutable. It adds to *steps the entries it
// looked at and those it copied.
func jitHintInsert(dst *[]int32, pc int32, steps *int) {
	s := *dst
	*steps++
	if len(s) == 0 || pc > s[len(s)-1] {
		*dst = append(s, pc)
		return
	}
	*steps += bits.Len(uint(len(s)))
	i, ok := slices.BinarySearch(s, pc)
	if ok {
		return
	}
	*steps += len(s)
	next := make([]int32, len(s)+1)
	copy(next, s[:i])
	next[i] = pc
	copy(next[i+1:], s[i:])
	*dst = next
}

// jitHintSortIfGrown sorts *dst, its first prev entries sorted, where what
// was appended past them leaves it unsorted: into a copy, so that a list
// a copy shares (jitRegHintsCopy) is never written in place. It adds to
// *steps the entries it looked at: those it checked, and a sort's n log n.
func jitHintSortIfGrown(dst *[]int32, prev int, steps *int) {
	s := *dst
	if len(s) > prev && len(s) >= 2 && !slices.IsSorted(s) {
		*steps += len(s) * (1 + bits.Len(uint(len(s))))
		sorted := slices.Clone(s)
		slices.Sort(sorted)
		*dst = sorted
	}
}

// jitHintsTake takes into h what the interpreter has met since of cl's
// function's register code rc: the additions that met a string, its marks
// (regStringAddOf), the operators that met BigInts, theirs (regBigOf), and
// what its operand lattice met (jitLatticeHints),
// each pc once, each list left sorted (jitcompile.Hints): into what the
// function learned (jitRegLowering), or into a copy (jitRegHintsCopy). It
// adds to *steps the lists' entries it looked at (jitEntry's hintSteps).
func jitHintsTake(h *jitcompile.Hints, cl *closure, rc *bytecode.RegCode, steps *int) {
	if cl.reg == nil || cl.reg.rc != rc {
		return
	}
	nAdds, nElem, nStr, nWhole, nBig := len(h.StringAdds), len(h.ElementReads), len(h.StringReads), len(h.WholeOps), len(h.BigInts)
	if marks := cl.reg.bigSeen.Load(); marks != nil {
		var seenBigs []uint64
		n := len(rc.Code)
		for i := range marks.bigs {
			for word := marks.bigs[i].Load() | marks.wide[i].Load() | marks.heap[i].Load(); word != 0; word &= word - 1 {
				jitHintAppend(&h.BigInts, &seenBigs, n, int32(i*32+bits.TrailingZeros32(word)), steps)
			}
		}
	}
	if marks := cl.reg.stringAdds.Load(); marks != nil {
		var seenAdds []uint64
		n := len(rc.Code)
		for i := range *marks {
			for word := (*marks)[i].Load(); word != 0; word &= word - 1 {
				jitHintAppend(&h.StringAdds, &seenAdds, n, int32(i*32+bits.TrailingZeros32(word)), steps)
			}
		}
	}
	if cl.jitRegOps != nil {
		// What the operand lattice met, taken as the marks are: an
		// addition that met a string Go's, an operator that met an object
		// run whole, from the first lowering on.
		jitLatticeHints(h, rc, cl.jitRegOps, steps)
	}
	jitHintSortIfGrown(&h.StringAdds, nAdds, steps)
	jitHintSortIfGrown(&h.ElementReads, nElem, steps)
	jitHintSortIfGrown(&h.StringReads, nStr, steps)
	jitHintSortIfGrown(&h.WholeOps, nWhole, steps)
	jitHintSortIfGrown(&h.BigInts, nBig, steps)
}

// jitHintsTaken reports whether jitHintsTake has anything of cl's to take
// for its register code rc: marks or a lattice.
func jitHintsTaken(cl *closure, rc *bytecode.RegCode) bool {
	return cl.reg != nil && cl.reg.rc == rc && (cl.reg.stringAdds.Load() != nil || cl.reg.bigSeen.Load() != nil || cl.jitRegOps != nil)
}

// jitRegLowering is the register lowering of cl's function, its key key,
// for its register code rc (regLowering), with the hints its code has
// learned taken into it, and those hints, which its programs are lowered
// with; or, before the runtime has any state, which no compile is, or for
// code not the function's own register code, which no key names, no
// lowering, and the hints such code is lowered with.
func (r *Runtime) jitRegLowering(cl *closure, rc *bytecode.RegCode) (jitKey, *jitLowering, jitcompile.Hints) {
	s := r.jit
	if s == nil || rc == nil || rc != cl.fn.RegCompiled() {
		return jitKey{}, nil, jitcompile.Hints{KeepParams: r.nodeQuirks && !cl.fn.Strict}
	}
	key := r.jitRegKeyOf(cl)
	if s.hintsDepth != 0 {
		// Taken once a compile (jitState's hintsTaken): nothing runs
		// between its asks that marks the code.
		// sharecheck: hints are the template's code's: whichever of its
		// functions asked first took them for all. Asked again they would be
		// taken again, each pc once: work, and nothing else.
		if slices.Contains(s.hintsTaken, cl) {
			return r.jitRegLowered(key, cl)
		}
		s.hintsTaken = append(s.hintsTaken, cl)
	}
	if jitHintsTaken(cl, rc) {
		// Take interpreter feedback before asking for a cached lowering:
		// new hints invalidate it, including an inlined callee's.
		l := s.regLearnedOf(key)
		jitHintsTake(&l.regHints, cl, rc, &l.hintSteps)
	}
	if calls := r.jitLoopCallsHeld(cl); calls != nil {
		l := s.regLearnedOf(key)
		r.jitLoopCallsTake(&l.regHints, rc, calls, &l.hintSteps)
	}
	if w := r.jitTest.wholeBranches; w != nil && w(cl.fn) {
		l := s.regLearnedOf(key)
		for rpc, in := range rc.Code {
			switch in.Op() {
			case bytecode.RJLt, bytecode.RJNLt, bytecode.RJLe, bytecode.RJNLe, bytecode.RJGt, bytecode.RJNGt, bytecode.RJGe, bytecode.RJNGe:
				jitHintInsert(&l.regHints.WholeOps, int32(rpc), &l.hintSteps)
			}
		}
	}
	return r.jitRegLowered(key, cl)
}

// jitRegLowered is jitRegLowering of the function whose key is key, cl's,
// its hints taken already.
func (r *Runtime) jitRegLowered(key jitKey, cl *closure) (jitKey, *jitLowering, jitcompile.Hints) {
	l := r.jit.regLowering(key)
	h := l.hints
	h.KeepParams = r.nodeQuirks && !cl.fn.Strict
	return key, l, h
}

// jitHintsOnce has the hints of each function a compile asks the lowering
// of taken at its first ask alone (jitRegLowering), until the function it
// returns is called, as the compile ends. Nothing runs between a compile's
// asks that marks the code -- the interpreter's marks and its operand
// lattice, which the hints are taken from, are written as the code runs --
// so the asks after the first, each a scan of both, the register code's
// length, would take nothing: the root's twice a compile in the
// background at its lowering and its snapshot's asks, and a callee's at
// each of its calls the snapshot asks to inline.
func (s *jitState) jitHintsOnce() func() {
	s.hintsDepth++
	return func() {
		if s.hintsDepth--; s.hintsDepth == 0 {
			clear(s.hintsTaken)
			s.hintsTaken = s.hintsTaken[:0]
		}
	}
}

// regLowering is the register lowering of the function whose key is key,
// made if the runtime has none, and found used now: its programs lowered
// with the hints its code has learned (jitLearned's regHints), dropped
// (relower) once those are others (jitHintsSame): they only grow, but for a
// function whose learning was let go of (regDropLife) and began again.
func (s *jitState) regLowering(key jitKey) *jitLowering {
	var h jitcompile.Hints
	if l := s.regLearned[key]; l != nil {
		h = l.regHints
	}
	l := s.regLowered[key]
	if l == nil {
		if s.regLowered == nil {
			s.regLowered = map[jitKey]*jitLowering{}
		}
		s.serial++
		l = &jitLowering{bytes: jitLoweringFixed, made: s.serial}
		s.regLowered[key] = l
		s.lowerBytes += l.bytes
	} else if !jitHintsSame(&l.hints, &h) {
		s.relower(l)
	}
	// The learned lists themselves, which their entry owns and counts:
	// the lowering only reads them.
	l.hints = h
	l.used = s.agedAt
	return l
}

// dropRegLowering forgets the register lowering l of the function whose key
// is key.
func (s *jitState) dropRegLowering(key jitKey, l *jitLowering) {
	delete(s.regLowered, key)
	s.lowerBytes -= l.bytes
	s.floorAt = 0
}

// jitRegLowerWith is fn's register code rc lowered as kind says, with
// hints, and checked: a program Validate finds wrong is its error.
func jitRegLowerWith(rc *bytecode.RegCode, fn *bytecode.Function, kind jitLowerKind, h jitcompile.Hints) (*ir.Program, error) {
	var p *ir.Program
	var err error
	if rc.Typed {
		// Typed code's, a twin's (asmTwin): one lowering for every kind.
		return jitTypedLower(rc, fn)
	}
	switch kind {
	case jitLowerInline:
		p, err = jitcompile.LowerRegInlineWith(rc, fn, h)
	case jitLowerHot:
		p, err = jitcompile.LowerRegHotWith(rc, fn, h)
	case jitLowerForward:
		p, err = jitcompile.LowerRegForwardWith(rc, fn, h)
	default:
		p, err = jitcompile.LowerRegWith(rc, fn, h)
	}
	if err == nil {
		// Checked once, here: the lowering is kept, and built again at
		// each compile and each ask to inline it (ir.Program's Checked).
		err = p.Validate()
		p.Checked = err == nil
	}
	return p, err
}

// jitLowered is a lowering's programs and their errors by kind, done the
// kinds it made.
type jitLowered struct {
	// Nothing compares it: comparable, the type had an equality function
	// the compiler lays out among package vm's code.
	_     [0]func()
	done  [jitLowerKinds]bool
	progs [jitLowerKinds]*ir.Program
	errs  [jitLowerKinds]error
}

// jitLowerShares reports whether a program of kind is lowered with those
// of the other kinds that share it (jitRegLowerKinds): an entry's, a hot
// function's and a callee's, which differ only in what they refuse
// (jitcompile.LowerRegKindsWith), but not a forwarding callee's.
func jitLowerShares(kind jitLowerKind) bool { return kind != jitLowerForward }

// jitRegLowerKinds is fn's register code rc lowered as kind says, with
// hints, and checked, as jitRegLowerWith lowers it, and, where kind shares
// its program (jitLowerShares), lowered so for the other kinds that do,
// at once: one program for those that take it, each the one it would have
// been lowered to alone, checked once. A function compiled and inlined had
// been lowered twice, about half of the lowerings Octane's Typescript made
// in the background.
func jitRegLowerKinds(rc *bytecode.RegCode, fn *bytecode.Function, kind jitLowerKind, h jitcompile.Hints) (out jitLowered) {
	if !jitLowerShares(kind) {
		p, err := jitRegLowerWith(rc, fn, kind, h)
		out.done[kind], out.progs[kind], out.errs[kind] = true, p, err
		return out
	}
	var p *ir.Program
	var errs [3]error
	if rc.Typed {
		// Typed code's, a twin's (asmTwin): one lowering for every kind.
		p, errs[0] = jitTypedLower(rc, fn)
		errs[1], errs[2] = errs[0], errs[0]
	} else {
		p, errs[0], errs[1], errs[2] = jitcompile.LowerRegKindsWith(rc, fn, h)
		if p != nil {
			// Checked once, here, as jitRegLowerWith checks it.
			err := p.Validate()
			p.Checked = err == nil
			for i := range errs {
				if errs[i] == nil {
					errs[i] = err
				}
			}
		}
	}
	for i, k := range [3]jitLowerKind{jitLowerSSA, jitLowerHot, jitLowerInline} {
		out.done[k], out.errs[k] = true, errs[i]
		if errs[i] == nil {
			out.progs[k] = p
		}
	}
	return out
}

// jitRegElemRead is the receiver and the key of the element read of the
// register instruction at rpc of c, on the frame whose window is at wb,
// as the instruction's start has them -- get_index's, get_index_imm's,
// get_index_pre's (its key stepped), get_index_post's, an add_index's --
// or false for any other instruction.
func (r *Runtime) jitRegElemRead(c *regCode, wb, rpc int) (o, k Value, ok bool) {
	if rpc < 0 || rpc >= len(c.rc.Code) {
		return Undefined, Undefined, false
	}
	w := c.rc.Code[rpc]
	at := func(n uint16) Value {
		if wb+int(n) < len(r.stack) {
			return r.stack[wb+int(n)]
		}
		return Undefined
	}
	switch w.Op() {
	case bytecode.RGetIndex, bytecode.RGetIndexPost:
		return at(w.B()), at(w.C()), true
	case bytecode.RGetIndexI:
		return at(w.B()), Float(float64(w.C())), true
	case bytecode.RGetIndexPre:
		k := at(w.C())
		if !k.IsNumber() {
			return Undefined, Undefined, false
		}
		return at(w.B()), Float(k.Number() + float64(int8(w.X()))), true
	case bytecode.RAddIndex, bytecode.RAddIndexI:
		return at(w.A()), at(w.B()), true
	case bytecode.RAddIndexK:
		return at(w.A()), Float(float64(w.C())), true
	}
	return Undefined, Undefined, false
}

// jitRegElemWrite is the receiver, the key and the value of the element
// write of the register instruction at rpc of c -- set_index's,
// set_index_imm's, an add_index's, whose value is its operand -- or false.
func (r *Runtime) jitRegElemWrite(c *regCode, wb, rpc int) (o, k, v Value, ok bool) {
	if rpc < 0 || rpc >= len(c.rc.Code) {
		return Undefined, Undefined, Undefined, false
	}
	w := c.rc.Code[rpc]
	at := func(n uint16) Value {
		if wb+int(n) < len(r.stack) {
			return r.stack[wb+int(n)]
		}
		return Undefined
	}
	switch w.Op() {
	case bytecode.RSetIndex:
		return at(w.A()), at(w.B()), at(w.C()), true
	case bytecode.RSetIndexI:
		return at(w.A()), Float(float64(w.B())), at(w.C()), true
	case bytecode.RAddIndex:
		return at(w.A()), at(w.B()), at(w.C()), true
	case bytecode.RAddIndexI:
		return at(w.A()), at(w.B()), Float(float64(w.SC())), true
	case bytecode.RAddIndexK:
		return at(w.A()), Float(float64(w.C())), at(w.B()), true
	}
	return Undefined, Undefined, Undefined, false
}

// jitRegElemSeen learns, in l, what the register code's element access at
// register pc rpc of c met, on the frame whose window is at wb, before Go
// runs it: at a host exit (reference), what a read made by its cell met --
// a string's, a typed array's or a BigInt typed array's element, or an
// object's property by its name, which the next compile reads as such, or
// Go from native code (ssa's StringRead, TypedRead, TypedBigRead,
// KeyedRead) -- and a write to an object native code does not store to,
// which Go stores from native code (KeyedWrite), or an unmapped arguments
// object's element there to be written over, which native code stores
// from then on (ArgumentsRead's answer at the write); at a deoptimization,
// a read made as a number that met what is none, read as it is from the next
// lowering on (Hints' ElementReads, StringReads), and a write by a name that
// Go is to store: the cache of a keyed store that deoptimized can have given
// its site up by the next compile (jitKeyedStoreAt), which then knows by this
// alone that the store is no Array's, and made as one it left native code each
// time. A write by a number that met such an object is generic alone there:
// its site's other receivers may be Arrays, whose appends and typed arrays'
// elements native code stores and Go's call would not. It reports whether it
// learned anything.
func (r *Runtime) jitRegElemSeen(l *jitEntry, c *regCode, wb, rpc int, reference bool) bool {
	learned := false
	if o, k, ok := r.jitRegElemRead(c, wb, rpc); ok {
		learned = r.jitRegIndexSeen(l, rpc, o, k, reference)
	}
	o, k, v, ok := r.jitRegElemWrite(c, wb, rpc)
	if !ok {
		return learned
	}
	if reference {
		if r.jitTypedWriteSeen(c, rpc, o) || r.jitOverExitSeen(c, rpc, o, k, v) {
			learned = true
		}
		if r.jitRegArgsElemSeen(l, rpc, o, k) {
			// Stored natively from here, by its cell (jitArgsRead).
			learned = true
		}
	}
	if (reference || !k.IsNumber()) && !jitHintHas(l.keyedWrites, int32(rpc), &l.hintSteps) && r.jitKeyedStore(o, k, v) {
		jitHintInsert(&l.keyedWrites, int32(rpc), &l.hintSteps)
		learned = true
	}
	return learned
}

// jitKeyedStore reports whether o[k] = v is a store native code has Go make
// (ssa.GoKeyedWrite), of all receivers and keys the ones whose store by
// native code's own ways leaves: an object's property, or an array's
// element far past its end.
func (r *Runtime) jitKeyedStore(o, k, v Value) bool {
	return o.IsObject() && (r.objClass(o.Object()) != ClassArray && r.objClass(o.Object()) != ClassTypedArray || r.jitSparseStoreAt(o.Object(), k)) && r.jitKeyedWrite(o, k, v, false, false)
}

// jitElemWroteSeen records, in the lattice byte of the element write at
// register pc rpc of cl's code, that its store of v in o at k, which the
// interpreter is to make, is one native code has Go make (jitKeyedStore;
// abi.ElemWroteKeyed), as V8's keyed store records in its feedback slot that
// it met one: the function's first compile then knows each such site
// (jitNativeData's keyedWriteSite). Learned at the code's exits alone, a
// function was compiled again for each, forty times for forty stores in a
// new object.
func (r *Runtime) jitElemWroteSeen(cl *closure, rpc int, o, k, v Value) {
	if uint(rpc) >= uint(len(cl.jitRegOps)) {
		return
	}
	b := &cl.jitRegOps[rpc]
	switch {
	case *b&(abi.ElemWroteKeyed|abi.ElemWroteTyped) != 0:
	case k.IsString():
		// Compiled by the site's cache (KeyedStore): its key alone.
		*b |= abi.ElemWroteName
	case r.jitKeyedStore(o, k, v):
		*b |= abi.ElemWroteKeyed
	}
}

// jitElemUpdates reports whether op updates an element, o[k] += v or o[k]++,
// in one register instruction, whose read no feedback handler records: the
// lattice byte of one has the BigInt types its read met (jitElemUpdateSeen).
func jitElemUpdates(op bytecode.ROp) bool {
	return op == bytecode.RAddIndex || op == bytecode.RAddIndexI || op == bytecode.RAddIndexK
}

// jitElemUpdateSeen records, in the lattice byte of the update of an element
// at register pc rpc of cl's code, the element type of o where it is a BigInt
// type's typed array, as a read's feedback handler records its receiver's
// (abi.ElemSeenKinded): one type, or that it met both. Every update of a
// BigInt the interpreter makes in Go, which tells it here. The function's
// first compile then reads and stores the element as its type's word: learned
// at the code's exits alone, one site at each turn, a loop's code was judged
// slow before it was compiled again, and in the background never was.
func (r *Runtime) jitElemUpdateSeen(cl *closure, rpc int, o Value) {
	if uint(rpc) >= uint(len(cl.jitRegOps)) || abi.ElemSeen(cl.jitRegOps[rpc])&abi.ElemSeenSeveral != 0 {
		return
	}
	k := abi.ElemSeenKinded | abi.ElemSeenTyped
	switch r.jitBigTyped(o) {
	case 0:
		return
	case jitBigRead:
		k |= (abi.ElemBigInt64 + 1) << abi.ElemSeenKindShift
	default:
		k |= (abi.ElemBigUint64 + 1) << abi.ElemSeenKindShift
	}
	switch b := &cl.jitRegOps[rpc]; abi.ElemSeen(*b) {
	case 0:
		*b = uint8(k)
	case k:
	default:
		*b = uint8(abi.ElemSeenKinded | abi.ElemSeenTyped | abi.ElemSeenSeveral)
	}
}

// jitRegTypedReadSeen learns, at a deoptimization at register pc rpc of c,
// an element read whose guard took Arrays alone (jitNativeData's
// arrayElements) and met a typed array of numbers: read as either from the
// next compile on, its element type set in the site's cell, as a native
// read that met one sets it (jitTypedLearn). It reports whether it
// learned it, which it does once.
func (r *Runtime) jitRegTypedReadSeen(l *jitEntry, c *regCode, wb, rpc int) bool {
	o, k, ok := r.jitRegElemRead(c, wb, rpc)
	if !ok || !k.IsNumber() || !o.IsObject() || r.objClass(o.Object()) != ClassTypedArray || r.jitBigTyped(o) != 0 ||
		jitHintHas(l.typedReads, int32(rpc), &l.hintSteps) {
		return false
	}
	jitHintInsert(&l.typedReads, int32(rpc), &l.hintSteps)
	if x := r.jit.lowered[weak.Make(c.fn)]; x != nil && x.typedCells[-1-int32(rpc)] != nil {
		r.jitTypedCellSet(x.typedCells[-1-int32(rpc)], o.Object())
	}
	return true
}

// jitRegIndexSeen learns the element read at register pc rpc, of receiver o
// at key k, in l.
func (r *Runtime) jitRegIndexSeen(l *jitEntry, rpc int, o, k Value, reference bool) bool {
	pc := int32(rpc)
	steps := &l.hintSteps
	if jitHintHas(l.typedReads, pc, steps) || jitBigReadAt(l.typedReads, rpc, steps) != 0 || jitHintHas(l.stringReads, pc, steps) || jitHintHas(l.keyedReads, pc, steps) {
		return false
	}
	if r.jitRegArgsElemSeen(l, rpc, o, k) {
		// An unmapped arguments object's element, read natively from here
		// (jitArgsRead); one that leaves where it is so marked is learned
		// below, as any other receiver's.
		return true
	}
	if !reference {
		name := k.IsString() || k.IsSymbol()
		keyed := o.IsObject() && (name || k.IsNumber() && r.jitKeyedClass(o.Object())) || !o.IsObject() && name
		chars := o.IsString() && k.IsNumber()
		big := int32(0)
		if !keyed && !chars && k.IsNumber() {
			big = r.jitBigTyped(o)
		}
		h := &l.regHints
		switch {
		case big != 0:
		case keyed:
			if _, ok := r.jitKeyedRead(o, k); !ok {
				return false
			}
		case o.IsObject() && k.IsNumber():
			// An array's element that is a string: read as it is, its
			// additions Go's (stringConcats).
			if v, ok := r.jitKeyedRead(o, k); !ok || !v.IsString() || jitHintHas(h.StringReads, pc, &l.hintSteps) {
				return false
			}
		case !chars:
			return false
		}
		hint := &h.ElementReads
		if !keyed && big == 0 {
			hint = &h.StringReads
		}
		jitHintInsert(hint, pc, &l.hintSteps)
		switch {
		case big != 0:
			jitHintInsert(&l.typedReads, pc|big, steps)
		case keyed:
			jitHintInsert(&l.keyedReads, pc, steps)
		case chars:
			jitHintInsert(&l.stringReads, pc, steps)
		}
		return true
	}
	switch {
	case o.IsString() && k.IsNumber():
		jitHintInsert(&l.stringReads, pc, steps)
	case k.IsNumber() && r.jitBigTyped(o) != 0:
		jitHintInsert(&l.typedReads, pc|r.jitBigTyped(o), steps)
	case o.IsObject() && r.objClass(o.Object()) == ClassTypedArray:
		jitHintInsert(&l.typedReads, pc, steps)
	case o.IsObject() && (k.IsString() || k.IsSymbol() || k.IsNumber() && r.jitKeyedClass(o.Object())):
		if _, ok := r.jitKeyedRead(o, k); !ok {
			// A getter's, by its key's atom: the site is compiled to call it
			// (jitKeyedAccessorSeen).
			learned := r.jitKeyedAccessorSeen(l, rpc, o.Object(), k)
			if !jitHintHas(l.keyedGetters, pc, steps) && r.jitKeyedGetter(o.Object(), k) {
				// A getter's: the function is inlined no more where it is
				// (jitMegaGetter).
				jitHintInsert(&l.keyedGetters, pc, steps)
				learned = true
			}
			return learned
		}
		jitHintInsert(&l.keyedReads, pc, steps)
	case !o.IsObject() && (k.IsString() || k.IsSymbol()):
		// A primitive's property by a name (jitPrimitiveKeyedRead).
		if _, ok := r.jitKeyedRead(o, k); !ok {
			return false
		}
		jitHintInsert(&l.keyedReads, pc, steps)
	default:
		return false
	}
	return true
}

// jitRegBigReadLatticed marks in l the element read at register pc rpc of
// cl's code, which left native code, as learned of the BigInt type its
// lattice byte says, from which the code read it as such (typedBigRead):
// what it left for is then met at a site learned of another kind, as where
// an exit taught that kind. Unmarked, one object read there would have had Go
// make every element's read.
func jitRegBigReadLatticed(l *jitEntry, cl *closure, rpc int) {
	pc, steps := int32(rpc), &l.hintSteps
	if uint(rpc) >= uint(len(cl.jitRegOps)) || cl.reg == nil || rpc >= len(cl.reg.rc.Code) {
		return
	}
	k := jitElemReadOf(cl.reg.rc.Code[rpc].Op(), abi.ElemSeen(cl.jitRegOps[rpc]))
	if k != jitElemBig && k != jitElemBigUnsigned || jitBigReadAt(l.typedReads, rpc, steps) != 0 ||
		jitHintHas(l.typedReads, pc, steps) || jitHintHas(l.keyedReads, pc, steps) {
		return
	}
	if pc |= jitBigRead; k == jitElemBigUnsigned {
		pc |= jitBigReadUnsigned
	}
	jitHintInsert(&l.typedReads, pc, steps)
}

// jitKeyedGetter reports whether o's property named by k, a string, is a
// getter's, on o or up its chain: the first object that has the name
// has it as an accessor.
func (r *Runtime) jitKeyedGetter(o Object, k Value) bool {
	a, ok := r.jitKeyAtom(k)
	if !ok {
		return false
	}
	for h, depth := o, 0; h != 0 && depth <= maxChainDepth; h, depth = r.objProto(h), depth+1 {
		if !shapeClass(r.objClass(h)) || r.ensureShape(h) == nil {
			return false
		}
		if j := r.objFindOwn(h, a); j >= 0 {
			return r.objShape(h).keys[j].flags&(propAccessor|propPrivate|propDeleted|propUninit) == propAccessor
		}
	}
	return false
}

// jitRegStringAddSeen learns, at a deoptimization of register code at
// register pc rpc of c, whose frame's window at wb holds the state at the
// instruction's start, an addition -- add's, add_imm's -- that met a
// string, which every lowering from here makes Go's (Hints' StringAdds),
// its operands read as they are. It reports whether it learned one.
func (r *Runtime) jitRegStringAddSeen(l *jitEntry, c *regCode, wb, rpc int) bool {
	if rpc < 0 || rpc >= len(c.rc.Code) || jitHintHas(l.regHints.StringAdds, int32(rpc), &l.hintSteps) {
		return false
	}
	w := c.rc.Code[rpc]
	str := func(n uint16) bool { return wb+int(n) < len(r.stack) && r.stack[wb+int(n)].IsString() }
	switch w.Op() {
	case bytecode.RAdd, bytecode.RAddI32:
		// add_i32's too, which the lowering makes an add and a ToInt32.
		if !str(w.B()) && !str(w.C()) {
			return false
		}
	case bytecode.RAddI, bytecode.RAddII32:
		// add_imm_i32's of x - K is a subtraction, which no string adds.
		if w.Op() == bytecode.RAddII32 && w.X() == bytecode.RAddII32Sub || !str(w.B()) {
			return false
		}
	case bytecode.RStepJLt, bytecode.RStepJLe, bytecode.RStepJLtI, bytecode.RStepJGtI, bytecode.RStepJGeI, bytecode.RStepJLeU:
		// A step-and-branch's step, add_imm's where it adds.
		if w.X()&bytecode.RStepAdd == 0 || bytecode.StepK(w.X()) < 0 || !str(w.A()) {
			return false
		}
	case bytecode.RAddProp:
		// o.name += x's addition, of a string x.
		if !str(w.B()) {
			return false
		}
	default:
		return false
	}
	jitHintInsert(&l.regHints.StringAdds, int32(rpc), &l.hintSteps)
	return true
}

// jitRegObjectArithSeen learns, at a deoptimization or a host exit of
// register code at register pc rpc of c, whose frame's window at wb holds
// the state at the instruction's start, an arithmetic operator that met an
// object -- add's, sub's, mul's, their immediates', the other binary
// operators', ++, -- and the unary ones that convert, a local's append --
// whose conversion may run script: every lowering from here has the
// comparison's routine make it (Hints' WholeOps, ir's Operate), native code
// going on after it. It reports whether it learned one.
func (r *Runtime) jitRegObjectArithSeen(l *jitEntry, c *regCode, wb, rpc int) bool {
	if rpc < 0 || rpc >= len(c.rc.Code) || jitHintHas(l.regHints.WholeOps, int32(rpc), &l.hintSteps) {
		return false
	}
	w := c.rc.Code[rpc]
	object := func(n uint16) bool { return wb+int(n) < len(r.stack) && r.stack[wb+int(n)].IsObject() }
	switch w.Op() {
	case bytecode.RAdd, bytecode.RSub, bytecode.RMul, bytecode.RBin, bytecode.RAddI32, bytecode.RSubI32,
		bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr, bytecode.RUShr:
		if !object(w.B()) && !object(w.C()) {
			return false
		}
	case bytecode.RAddI, bytecode.RSubI, bytecode.RMulI,
		bytecode.RAndI, bytecode.ROrI, bytecode.RXorI, bytecode.RShlI, bytecode.RShrI, bytecode.RUShrI,
		bytecode.RInc, bytecode.RDec, bytecode.RPostInc, bytecode.RPostDec, bytecode.RAddII32:
		if !object(w.B()) {
			return false
		}
	case bytecode.RUnary:
		if !regUnaryConverts(w) || !object(w.B()) {
			return false
		}
	case bytecode.RAppend:
		// A local's s += x, a string's addition from the start.
		if !object(w.A()) && !object(w.B()) {
			return false
		}
	default:
		return false
	}
	jitHintInsert(&l.regHints.WholeOps, int32(rpc), &l.hintSteps)
	return true
}

// regUnaryConverts reports whether w, a unary operator's, converts its
// operand to a number: -, +, ~ and a postfix step's ToNumeric.
func regUnaryConverts(w bytecode.RInstr) bool {
	switch bytecode.Op(w.X()) {
	case bytecode.OpNeg, bytecode.OpPos, bytecode.OpBitNot, bytecode.OpToNumeric:
		return true
	}
	return false
}

// jitRegCompareSeen learns, at a deoptimization or a host exit of register
// code at register pc rpc of c, whose frame's window at wb holds the
// state at the instruction's start, a comparison's branch whose operands'
// conversion to a primitive may run script, which native code's comparison
// leaves to Go: a loose equality's, == or !=, that compares an object with
// a primitive neither null nor undefined (ssa's GoEqual); a relational
// comparison's, <, <=, > or >= or their negations, of two registers or of a
// register and a captured binding, one of which is an object, or of an
// object's register and an immediate -- the right operand read as baseline
// code's comparison reads it (regCompareRight). Every lowering from here has Go compare it whole on the
// register frame (Hints' WholeOps), native code going on at the branch's
// target or after it, as V8's generic comparison calls the runtime, which
// converts the operands, and goes on. Left to an exit, a relational
// comparison of objects -- Octane's Box2D's pair callback compares its
// tree's nodes so -- had left native code at each run; and one of a number
// and a captured object, k < p, left native code at each call, its code
// judged slow, and its native callers called it through Go. It reports
// whether it learned one.
func (r *Runtime) jitRegCompareSeen(l *jitEntry, c *regCode, wb, rpc int) bool {
	if rpc < 0 || rpc >= len(c.rc.Code) || jitHintHas(l.regHints.WholeOps, int32(rpc), &l.hintSteps) {
		return false
	}
	w := c.rc.Code[rpc]
	at := func(n uint16) (Value, bool) {
		if wb+int(n) >= len(r.stack) {
			return Undefined, false
		}
		return r.stack[wb+int(n)], true
	}
	x, ok := at(w.A())
	if !ok {
		return false
	}
	var y Value
	switch w.Op() {
	case bytecode.RJLt, bytecode.RJNLt, bytecode.RJLe, bytecode.RJNLe, bytecode.RJGt, bytecode.RJNGt, bytecode.RJGe, bytecode.RJNGe,
		bytecode.RJLtU, bytecode.RJNLtU, bytecode.RJLeU, bytecode.RJNLeU:
		if y, ok = r.regCompareRight(w, r.stack[wb:], r.stack[wb].Object()); !ok || !x.IsObject() && !y.IsObject() {
			return false
		}
		jitHintInsert(&l.regHints.WholeOps, int32(rpc), &l.hintSteps)
		return true
	case bytecode.RJLtI, bytecode.RJNLtI, bytecode.RJLeI, bytecode.RJNLeI, bytecode.RJGtI, bytecode.RJNGtI, bytecode.RJGeI, bytecode.RJNGeI:
		if !x.IsObject() {
			return false
		}
		jitHintInsert(&l.regHints.WholeOps, int32(rpc), &l.hintSteps)
		return true
	case bytecode.RJEq, bytecode.RJNe:
		if y, ok = at(w.B()); !ok {
			return false
		}
	case bytecode.RJEqI, bytecode.RJNeI:
		y = Int(int(w.SB()))
	default:
		return false
	}
	if x.IsObject() == y.IsObject() || x.IsNullish() || y.IsNullish() {
		return false
	}
	jitHintInsert(&l.regHints.WholeOps, int32(rpc), &l.hintSteps)
	return true
}

// regElemPC is the register pc of the program's instruction pc, if it is
// of op.
func (f *jitRegFeedback) regElemPC(pc int, op ir.Op) (int32, bool) {
	if f.fb.e == nil || pc < 0 || pc >= len(f.p.Code) || f.p.Code[pc].Op != op {
		return 0, false
	}
	return int32(f.p.Origin[pc]), true
}

// StringRead is ssa.StringElementFeedback's (jitRegIndexSeen, the element
// lattice).
func (f *jitRegFeedback) StringRead(pc int) bool {
	return f.native().stringRead(pc)
}

// TypedRead is ssa.ElementFeedback's (jitRegIndexSeen, the element
// lattice).
func (f *jitRegFeedback) TypedRead(pc int) (typed, known bool) {
	return f.native().typedReadSite(pc)
}

// TypedBigRead is ssa.BigElementFeedback's (jitRegIndexSeen).
func (f *jitRegFeedback) TypedBigRead(pc int) (unsigned, ok bool) {
	return f.native().typedBigRead(pc)
}

// KeyedRead is ssa.KeyedFeedback's (jitRegIndexSeen, the element
// lattice).
func (f *jitRegFeedback) KeyedRead(pc int) bool {
	return f.native().keyedRead(pc)
}

// jitElemRead is how the JIT reads what an element read's lattice byte
// (abi.ElemSeen) says its site met: none of what follows, read as the
// site's exits teach (jitRegIndexSeen); a typed array's number, Arrays'
// besides (TypedRead); a BigInt of BigInt64Arrays alone, or of
// BigUint64Arrays alone, with no Array besides (TypedBigRead); a string's
// character (StringRead); or a property by its key, an ordinary object's or
// an Array's by a string, Go's from native code (KeyedRead) -- as
// jitRegIndexSeen learns each at an exit. A receiver of any other kind, or
// met beside a string or a typed array, is left to the exits.
type jitElemRead uint8

const (
	jitElemNone jitElemRead = iota
	jitElemTyped
	jitElemBig
	jitElemBigUnsigned
	jitElemString
	jitElemKeyed
)

// jitElemReadOf is what k, the lattice byte of op, an element read
// (bytecode's ElemLattice), says (jitElemRead).
func jitElemReadOf(op bytecode.ROp, k abi.ElemSeen) jitElemRead {
	if op.ElemLattice() == bytecode.ElemNone && !jitElemUpdates(op) {
		return jitElemNone
	}
	all := k
	k = k.Kinds()
	recv, keyString := k&^abi.ElemSeenKeyString, k&abi.ElemSeenKeyString != 0
	switch {
	case recv == 0, recv&abi.ElemSeenOther != 0:
		return jitElemNone
	case recv == abi.ElemSeenString && !keyString:
		return jitElemString
	case recv&abi.ElemSeenString != 0:
		return jitElemNone
	case recv&abi.ElemSeenTyped != 0:
		if recv&^(abi.ElemSeenTyped|abi.ElemSeenArray) != 0 || keyString {
			return jitElemNone
		}
		if kind, ok := all.TypedKind(); ok && recv == abi.ElemSeenTyped {
			switch kind {
			case abi.ElemBigInt64:
				return jitElemBig
			case abi.ElemBigUint64:
				return jitElemBigUnsigned
			}
		}
		if jitElemUpdates(op) {
			// One that met both BigInt types learns at its exits.
			return jitElemNone
		}
		return jitElemTyped
	case recv&abi.ElemSeenObject != 0 || keyString:
		return jitElemKeyed
	}
	return jitElemNone
}

// KeyedWrite is ssa.KeyedWriteFeedback's (jitRegElemSeen).
func (f *jitRegFeedback) KeyedWrite(pc int) (keyed, known bool) {
	return f.native().keyedWriteSite(pc)
}

// UpvalueTyped is ssa.UpvalueTypedFeedback's: whether the captured binding
// the read at the program's instruction pc reads (ir.UpvalueRead's Key)
// holds a typed array in the closure the code is compiled for.
func (f *jitRegFeedback) UpvalueTyped(pc int) (uint8, bool) {
	k, ok := jitUpvalueReadAt(f.p, pc)
	if !ok {
		return 0, false
	}
	return f.fb.r.jitUpvalueKind(f.fb.cl, f.fb.callee, k)
}

// jitRegCtxEntry is the register code a call of Go was made from, with ctx:
// the run's at its own level, or else, at a native callee's level, its
// closure's code; nil where ctx runs no register code.
func (r *Runtime) jitRegCtxEntry(ctx *abi.Context) *jitRegEntry {
	s := r.jit
	idx := int(jitLevelOf(ctx).Index())
	if idx >= len(s.ssaCtxs) || s.ssaCtxs[idx] != ctx {
		return nil
	}
	if jitLevelOf(ctx).Live() == 0 {
		// A run's context, which, at a call of Go a native callee made with
		// no view of its level (jitStubCall, jitHostCall), names the
		// top level's code by its id, as it names the run's own.
		var e *jitRegEntry
		if id := ctx.CodeID(); id != 0 && id < uint64(len(s.regSelves)) {
			if x := s.regSelves[id]; x != nil && x.code != nil {
				e = x
			}
		}
		if e == nil && idx < len(s.regRuns) && s.regRuns[idx].f != nil {
			e = s.regRuns[idx].e
		}
		if h := r.jitTest.noViewRead; h != nil {
			h(r, ctx, e)
		}
		return e
	}
	cl := r.jitCtxClosure(ctx)
	if cl == nil || cl.reg == nil {
		return nil
	}
	if cc := cl.closureCode; cc != nil {
		if e := cc.jitReg; e != nil && e.cached && e.key.realm == r.jitRealmKey() {
			return e
		}
	}
	return s.regCache[r.jitRegKeyOf(cl)]
}

var (
	_ ssa.ElementFeedback       = (*jitRegFeedback)(nil)
	_ ssa.BigElementFeedback    = (*jitRegFeedback)(nil)
	_ ssa.KeyedFeedback         = (*jitRegFeedback)(nil)
	_ ssa.KeyedWriteFeedback    = (*jitRegFeedback)(nil)
	_ ssa.StringElementFeedback = (*jitRegFeedback)(nil)
	_ ssa.UpvalueTypedFeedback  = (*jitRegFeedback)(nil)
)

// KeyedStore is ssa.KeyedStoreFeedback's: the site of set_index's write
// (ir.ArrayWrite) or define_index's define (its whole host) at the
// program's instruction pc, as its keyed store cache (reg_table_keyed.go)
// holds it -- its entry and its poly's -- grouped by key: for each, the
// slots objects of its shapes have (an assignment's only: a define's
// entry for one is left to Go) and the additions it made, as a named
// write's site has them (siteOf, add), a define's marked so. A site that
// gave up, or holds nothing native code is compiled for, has none.
func (f *jitRegFeedback) KeyedStore(pc int) (ssa.KeyedStoreSite, bool) {
	code := f.propCode()
	return jitKeyedStoreOf(&code, pc, f.propLive(), f.fb)
}

// jitKeyedStoreOf is KeyedStore's answer at the program's instruction pc
// of code, of the caches and the heap as src has them -- the live state, or
// a snapshot's copy of it (jit_snapkeyedstore.go) -- what the code keeps
// appended to fb's keep: one implementation of either.
func jitKeyedStoreOf(code *jitPropCode, pc int, src jitPropSrc, fb *jitFeedback) (ssa.KeyedStoreSite, bool) {
	w, op, ok := code.at(pc)
	if !ok {
		return ssa.KeyedStoreSite{}, false
	}
	define := w.Op() == bytecode.RDefineIndex
	if !(w.Op() == bytecode.RSetIndex && op == ir.ArrayWrite || define && op == ir.Host) {
		return ssa.KeyedStoreSite{}, false
	}
	return jitKeyedStoreAt(code, int(code.p.Origin[pc]), define, src, fb)
}

// jitKeyedStoreAt is jitKeyedStoreOf's answer for the store at register pc
// rpc, a define's where define says, of the register code alone.
func jitKeyedStoreAt(code *jitPropCode, rpc int, define bool, src jitPropSrc, fb *jitFeedback) (ssa.KeyedStoreSite, bool) {
	if !code.cl || rpc >= len(code.rc.Aux) {
		return ssa.KeyedStoreSite{}, false
	}
	s := int(code.rc.Aux[rpc])
	if s == 0 {
		return ssa.KeyedStoreSite{}, false
	}
	c := src.cache(s)
	if c == nil || c.fills >= maxCacheFills {
		return ssa.KeyedStoreSite{}, false
	}
	site := ssa.KeyedStoreSite{Define: define}
	keyOf := func(k Atom) *ssa.PropertySite {
		for i := range site.Keys {
			if site.Keys[i].Key == uint32(k) {
				return &site.Keys[i]
			}
		}
		site.Keys = append(site.Keys, ssa.PropertySite{Key: uint32(k)})
		return &site.Keys[len(site.Keys)-1]
	}
	note := func(e *propCache) {
		sh := e.shape
		if sh == nil || sh == noShape || sh == dictShape || e.getter || e.next == setterNext {
			return
		}
		if e.next != nil {
			add := fb.add(e, src)
			if add == nil {
				return
			}
			k := e.next.key
			if define {
				add.Define, add.Key = true, uint32(k)
			}
			ks := keyOf(k)
			if ks.Add == nil {
				ks.Add = add
			} else {
				ks.Adds = append(ks.Adds, add)
			}
			return
		}
		if define || e.cell != nil || e.p1 != 0 || e.idx < 0 || e.idx >= sh.n || sh.loose {
			return
		}
		k := src.slotKey(sh, e.idx)
		fb.keep().shapes = append(fb.keep().shapes, src.keep(sh))
		ks := keyOf(k)
		if ks.Shape == 0 {
			ks.Shape, ks.Index = uintptr(unsafe.Pointer(sh)), e.idx
		} else {
			ks.Cases = append(ks.Cases, ssa.PropertyCase{Shape: uintptr(unsafe.Pointer(sh)), Index: e.idx})
		}
	}
	note(c)
	if p := c.poly; p != nil {
		for i := range p.n {
			note(&p.entries[i])
		}
	}
	if len(site.Keys) != 0 {
		site.Names = make([]string, len(site.Keys))
		for i := range site.Keys {
			site.Names[i] = src.keyName(Atom(site.Keys[i].Key))
		}
	}
	return site, len(site.Keys) != 0
}

// addMark, stringMark, addImmMark and addPropMark are the slow paths'
// additions' marking forms (reg_runs.go's stringSeen), which they call
// where the JIT runs: here, with the JIT's files, so that none lies among
// the interpreter's code in a build with the JIT. addMark is a + b,
// marked: of a string, and, if big, a BigInt's result (regBigOf), add's;
// add_i32's marks no BigInt, which its | 0 throws for. Each marks by its
// operands, as an exit learns the site (jitRegStringAddSeen), not by the
// result: an object's may be a string -- a Date's always is -- and says
// nothing of the values the site meets after it, which, marked, would be
// Go's to add, two numbers too.
//
//go:noinline
func (st *regState) addMark(pc int, a, b Value, big bool) (Value, error) {
	st.stringMark(pc, a, b)
	v, err := st.r.add(a, b)
	if err == nil && big && v.IsBigInt() {
		st.r.regBigOf(st.c, pc, a, b, v)
	}
	return v, err
}

//go:noinline
func (st *regState) stringMark(pc int, a, b Value) {
	if a.IsString() || b.IsString() {
		regStringAddOf(st.c, pc)
	}
}

//go:noinline
func (st *regState) addImmMark(pc int, op bytecode.Op, a Value, imm int32) (Value, error) {
	if a.IsString() {
		regStringAddOf(st.c, pc)
	}
	return st.r.regBinImm(op, a, imm)
}

//go:noinline
func (st *regState) addPropMark(pc int, w bytecode.RInstr, obj, b Value) error {
	if w.Op() == bytecode.RAddProp && b.IsString() {
		// o.name += x of a string x: a string's addition.
		regStringAddOf(st.c, pc)
	}
	return st.r.regAddProp(st.cl, st.c, pc, w, obj, b)
}

// jitHintsSame reports whether a and b are the same hints, every field of
// them: what is lowered with the one is what the other would have lowered. A
// field left out here has a compile in the background take a program lowered
// before the function learned what the field says (TestJITHintsEachField).
func jitHintsSame(a, b *jitcompile.Hints) bool {
	return a.KeepParams == b.KeepParams && slices.Equal(a.StringAdds, b.StringAdds) && slices.Equal(a.ElementReads, b.ElementReads) &&
		slices.Equal(a.StringReads, b.StringReads) && slices.Equal(a.WholeOps, b.WholeOps) &&
		slices.Equal(a.BigInts, b.BigInts) && slices.Equal(a.LoopCalls, b.LoopCalls)
}

// jitOddExits is how often an element access leaves one code before what
// it met is learned where that costs the accesses that do not leave more
// (jitRegOddKeySeen), and jitOddRuns the most times the access may have
// been made for each exit. An Array's own element read where Go makes the
// others costs up to 52 instructions more, of 85 a turn in the dearest loop
// measured (internal/jit/README.md says for what); an exit there costs
// 10,900, and the read Go makes in its place 460. So learning pays there
// from one exit in 200, and jitOddRuns is the power of two below: no loop
// measured loses at it.
const (
	jitOddExits = 16
	jitOddRuns  = 128
)

// jitOddSite is an element access of a code that has left it with nothing
// learned (jitRegOddKeySeen): its register pc, its exits since the count
// began, and what the runs of the function and the runtime's back edges
// were then (jitRegOddRuns, edgeClock).
type jitOddSite struct {
	pc    int32
	exits uint32
	runs  uint64
	edges int
}

// jitRegOddKeySeen learns the element access at register pc rpc of c, which
// left e's code on the frame whose window is at wb, where it met what
// native code's own way does not take and Go makes from native code
// (jitRegOddLearned), and has often: at the jitOddExits-th exit from this
// code, if the access was made at most jitOddRuns times for each; and,
// where that one met nothing to learn, at each jitOddExits+1-th from there,
// a number few cycles of keys divide. Learned at its first, as what
// jitRegElemSeen learns is, one odd key would have had Go make every other
// access there, an array's elements among them. The runs are counted no
// fewer than they were -- a loop's turns by every back edge the runtime ran
// meanwhile -- so that a site that seldom leaves is never taken for one
// that often does; a count that comes to more than that begins again. The
// count is the code's, and a new code's begins at none. It reports whether
// it learned anything.
//
// An exit so asked with nothing learned, from a code compiled after the
// function's first and none due for what it learned, is counted
// (RegNativeStats' ElementsUnlearned).
func (r *Runtime) jitRegOddKeySeen(f *frame, c *regCode, e *jitRegEntry, wb, rpc int) bool {
	if _, _, read := r.jitRegElemRead(c, wb, rpc); !read {
		if _, _, _, write := r.jitRegElemWrite(c, wb, rpc); !write {
			return false
		}
	}
	i, ok := slices.BinarySearchFunc(e.odd, int32(rpc), func(s jitOddSite, pc int32) int { return cmp.Compare(s.pc, pc) })
	if !ok {
		e.odd = slices.Insert(e.odd, i, jitOddSite{pc: int32(rpc)})
	}
	s := &e.odd[i]
	if s.exits++; s.exits > 1 && s.exits%(jitOddExits+1) != jitOddExits {
		return false
	}
	runs, edges := r.jitRegOddRuns(e), r.edgeClock()
	n := runs - s.runs
	if regLoopAround(c, rpc) != 0 {
		n += uint64(s.edges - edges)
	}
	if s.exits == 1 || n > uint64(s.exits)*jitOddRuns {
		s.exits, s.runs, s.edges = 1, runs, edges
		return false
	}
	l := r.jitRegLearnedFor(f, e)
	if r.jitRegOddLearned(l, c, wb, rpc) {
		return true
	}
	if l.ssaSerial > 1 && !l.reopt {
		r.jit.elemsUnlearned++
	}
	return false
}

// jitRegOddRuns is how often e's function has run: Go's entries at its
// start, native callers' calls through its link, the runs the interpreter
// went on with after its code left, and those that did not enter it.
func (r *Runtime) jitRegOddRuns(e *jitRegEntry) uint64 {
	n := e.life.starts + e.life.goOns + e.life.slowCalls
	if k := r.jit.regLinkFor(e); k != nil {
		n += k.in
	}
	return n
}

// jitRegOddLearned learns, in l, the element access at register pc rpc of c
// as one Go makes from native code, where it would make the one there on the
// frame whose window is at wb: an Array's read by a number that is none of
// its dense elements -- a sparse array's, a hole's that its prototypes have
// an index for -- as a read of a property by its name is (KeyedRead); and
// an Array's write by a name, as an object's is (KeyedWrite). It reports
// whether it did.
func (r *Runtime) jitRegOddLearned(l *jitEntry, c *regCode, wb, rpc int) bool {
	pc, steps := int32(rpc), &l.hintSteps
	if o, k, ok := r.jitRegElemRead(c, wb, rpc); ok && o.IsObject() && r.objClass(o.Object()) == ClassArray && k.IsNumber() &&
		!jitHintHas(l.keyedReads, pc, steps) && !jitHintHas(l.typedReads, pc, steps) && !jitHintHas(l.stringReads, pc, steps) {
		if _, ok := r.jitKeyedRead(o, k); ok {
			jitHintInsert(&l.keyedReads, pc, steps)
			return true
		}
	}
	if o, k, v, ok := r.jitRegElemWrite(c, wb, rpc); ok && o.IsObject() && r.objClass(o.Object()) == ClassArray && !k.IsNumber() &&
		!jitHintHas(l.keyedWrites, pc, steps) && r.jitKeyedWrite(o, k, v, false, false) {
		jitHintInsert(&l.keyedWrites, pc, steps)
		return true
	}
	return false
}

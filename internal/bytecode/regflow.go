package bytecode

import "slices"

// Which registers of a frame can still be read.
//
// A register keeps what was last written to it until something else is: a
// variable not read again, an argument already passed, a temporary of an
// expression long evaluated. LiveRegs says which registers a frame that is at
// an instruction can read yet, for what looks at a frame from outside -- the
// VM's memory limit, which lets go of what the functions under way are done
// with before it stops a script. It is worked out when it is asked for, from
// the code alone, and errs to the side of a register being read.

// regRole is what an instruction does with the registers it names: those it
// may read, one by one and a run of them, and those it writes whenever it
// goes on to its next instruction. What it only sometimes writes is in
// neither.
type regRole struct {
	reads  [4]int
	nr     int
	lo, n  int
	writes [3]int
	nw     int
}

func (x *regRole) read(rs ...int) {
	x.nr += copy(x.reads[x.nr:], rs)
}

func (x *regRole) write(rs ...int) {
	x.nw += copy(x.writes[x.nw:], rs)
}

// role is the instruction at pc's, and whether its operation is known.
func (rc *RegCode) role(pc int) (x regRole, ok bool) {
	w := rc.Code[pc]
	a, b, c := int(w.A()), int(w.B()), int(w.C())
	switch w.Op() {
	case RNop, RJmp, RRetUndef, RAssignConst, RCheckGlobalLex, RCheckGlobalVar, RDefineGlobalVar,
		RDeclareGlobalLex, RDeclareModuleLex, RCheckThis, RDeleteSuper, RCloseRegs, RGenEntry, REndParams,
		RWithPop, RThrowRef, RDebug, RSuperForward:
	case RMove, RUnary, RTypeof, RGetLength, RGetProp, RGetPropNext, RGetMethod, RGetIndexI,
		RAddI, RSubI, RAndI, ROrI, RXorI, RShlI, RShrI, RUShrI, RMulI, RAddII32,
		RForOfStart, RForInStart, RForAwaitOfStart, RIterStep, RIterRest, RAsyncIterNext, RAwait, RYield:
		x.read(b)
		x.write(a)
	case RInc, RDec:
		// The native handlers step the register they write, which holds
		// what the one read was converted from.
		x.read(b, a)
		x.write(a)
	case RPostInc, RPostDec:
		x.read(b)
		x.write(a, b)
	case RGetMethodW, RYieldStar:
		x.read(b)
		x.write(a, a+1)
	case RLoadInt, RLoadConst, RLoadUndef, RLoadNull, RLoadTrue, RLoadFalse, RLoadEmpty, RLoadUninit,
		RGetUpval, RGetUpvalCheck, RGetGlobal, RGetGlobalInstanceOf, RGetGlobalOpt, RNewObject, RNewArrayK,
		RNewArrayE, RClosureW, RNewRegExp, RTemplateObject, RRestParam, RCheckGlobalRef, RPrivateName,
		RNewPrivateMethods, RNewTarget, RDeleteVar, RImportMeta, RNewDispose, RArguments:
		x.write(a)
	case RLoadThis, RSuperGet, RSuperBase, RThis:
		// this is register 1, or its binding's.
		x.read(1)
		x.write(a)
	case RGetIndex, RAdd, RSub, RMul, RBin, RBitAnd, RBitOr, RBitXor, RShl, RShr, RUShr, RAddI32, RSubI32,
		RIn, RInstanceOf, RInstanceOfNext, RDelete, RGetPrivate, RPrivateIn, RKeyOfBase, RGetIndexPre,
		RGetIndexPost, RArgsIndex:
		x.read(b, c)
		if w.ArithMarks()&RArithOwnA != 0 {
			// The BigInt the destination holds is written over in place.
			x.read(a)
		}
		x.write(a)
	case RArgsLen:
		x.read(b)
		x.write(a)
	case RSuperGetIndex:
		x.read(b, c, 1)
		x.write(a)
	case RStrPart, RToPropertyKey, RToString, RDerivedRet:
		x.read(a)
		x.write(a)
	case RAppend:
		x.read(a, b)
		x.write(a)
	case RCharCodeAt:
		x.read(b, int(w.X()))
		x.write(a)
	case RCheckRef, RSetUpval, RSetUpvalCheck, RSetGlobal, RJmpF, RJmpT, RThrow, RRet, RStrFreeze, RSwitch,
		RSwitchTypeof, RAddPropI, RJLtI, RJNLtI, RJLeI, RJNLeI, RJGtI, RJNGtI, RJGeI, RJNGeI, RJSEqI, RJSNeI,
		RJEqI, RJNeI, RJNull, RJNotNull, RJTypeof, RJBool, RJLtU, RJNLtU, RJLeU, RJNLeU, RDefineGlobalFunc,
		RInitGlobalLex, RInitModuleLex, RCheckCoercible, RAssertResolved, RAsyncIterCheck, RWithSet,
		RWithWrite, RWithPush, RStepJLtI, RStepJGtI, RStepJGeI, RStepJLeU:
		x.read(a)
	case RInstallPrivateMethods:
		x.read(a, b)
	case RSuperSet:
		x.read(a, 1)
	case RSetProp, RAddProp, RAddIndexK, RAddIndexI, RDefineField, RCopyDataProps, RDefineGetter,
		RDefineSetter, RSetFuncName, RSetHomeObject, RSetProtoOf, RArrayPush, RArraySpread, RDefineMethod,
		RClassGetter, RClassSetter, RNewClass, RAddDisposable, RDispose, RDisposeStep,
		RStepJLt, RStepJLe, RJLt, RJNLt, RJLe, RJNLe, RJGt, RJNGt, RJGe, RJNGe, RJSEq, RJSNe, RJEq, RJNe:
		x.read(a, b)
	case RSetIndexI:
		x.read(a, c)
	case RSetIndex, RAddIndex, RSetPrivate, RDefineIndex, RDefineGetterIndex, RDefineSetterIndex,
		RClassGetterIndex, RClassSetterIndex, RClassIndex, RAddPrivateMethod, RAddPrivateGetter,
		RAddPrivateSetter, RDefinePrivate, RDefinePrivateMethod, RDefinePrivateGetter, RDefinePrivateSetter:
		x.read(a, b, c)
	case RSuperSetIndex:
		x.read(a, b, c, 1)
	case RIterClose, RIterCloseThrow, RIterNext, RIterResult, RAsyncIterClose, RWithRead:
		// The value of a step, a result or a method's call is written
		// only where there is one.
		x.read(b)
	case RWithGet, RWithGetThis, RWithDelete, RWithResolve:
		// The value is written only where an object has the name.
	case RWrap, RIterUnpackDelegate:
		x.read(b, c)
	case RIterResume:
		x.read(b)
		x.lo, x.n = c, 2
	case RCallW, RCallWT, RNewW:
		// The call writes the receiver's register itself.
		x.read(a)
		x.lo, x.n = a+2, int(w.X())
		x.write(a+1, b)
	case RCallMW, RCallMWT:
		x.lo, x.n = a, 2+int(w.X())
		x.write(b)
	case RCallSpread:
		x.lo, x.n = a, 3
		x.write(b)
	case RDirectEval:
		n := 2 + c
		if pc < len(rc.Aux) && rc.Aux[pc]&RDirectEvalSpread != 0 {
			n = 3
		}
		x.lo, x.n = a, n
		x.write(b)
	case RApplyArgs:
		x.read(c)
		x.lo, x.n = b, 3
		x.write(a)
	case RNewArray, RConcat:
		x.lo, x.n = b, c
		x.write(a)
	case RNewObjectLit:
		x.lo, x.n = b, int(w.X())
		x.write(a)
	case RObjectRest:
		x.read(b)
		x.lo, x.n = c, int(rc.Aux[pc])
		x.write(a)
	case RSuperCall:
		x.read(1)
		x.lo, x.n = c, b
		x.write(a)
	case RSuperSpread:
		x.read(1, b)
		x.write(a)
	case RImport:
		// The specifier, and the attributes where C says there are any.
		x.lo, x.n = b, c&3
		x.write(a)
	case RLit:
		if w.X()&RLitCall != 0 {
			x.read(a + 2)
			x.write(a, a+1, b)
		} else {
			x.write(a, a+1)
		}
	case RMovFar:
		x.read(int(w.BC()))
		x.write(a)
	case RMovToFar:
		x.read(a)
		x.write(int(w.BC()))
	case RFarInit:
	default:
		return x, false
	}
	return x, true
}

// Regs gives read the registers that the instruction at pc may read, by its
// handlers of either kind, and write those it writes whenever it goes on to
// the next, for the checks that native code leaves the interpreter all that
// it reads. It reports whether the operation is known.
func (rc *RegCode) Regs(pc int, read, write func(reg int)) bool {
	x, ok := rc.role(pc)
	for _, r := range x.reads[:x.nr] {
		read(r)
	}
	unread := -1
	switch w := rc.Code[pc]; {
	case w.Op().MethodCall() && pc < len(rc.Marks) && rc.Marks[pc]&RMarkLitArg != 0:
		// The argument that the call makes itself.
		unread = int(w.A()) + 2
	case w.Op() == RCallSpread && w.C() != 0:
		// A plain call's receiver, which nothing writes.
		unread = int(w.A()) + 1
	}
	for i := range x.n {
		if x.lo+i != unread {
			read(x.lo + i)
		}
	}
	for _, r := range x.writes[:x.nw] {
		write(r)
	}
	return ok
}

// next gives visit the instructions that may run after the one at pc, but for
// the handler of what it throws. One that always throws has the one after it
// too, as it does in the JIT's liveness, which a test holds this one to.
func (rc *RegCode) next(pc int, visit func(to int)) {
	w := rc.Code[pc]
	switch w.Op() {
	case RRet, RRetUndef:
		return
	case RJmp:
		visit(pc + 1 + int(int32(w.BC())))
		return
	case RJmpF, RJmpT:
		visit(pc + 1 + int(int32(w.BC())))
	case RSwitch, RSwitchTypeof:
		for i := range rc.Switches[w.BC()] {
			visit(int(rc.Switches[w.BC()][i].To))
		}
	case RIterNext, RJLt, RJNLt, RJLe, RJNLe, RJGt, RJNGt, RJGe, RJNGe, RJLtI, RJNLtI, RJLeI, RJNLeI, RJGtI,
		RJNGtI, RJGeI, RJNGeI, RJSEq, RJSNe, RJSEqI, RJSNeI, RJEq, RJNe, RJEqI, RJNeI, RJNull, RJNotNull,
		RJLtU, RJNLtU, RJLeU, RJNLeU, RJTypeof, RJBool, RStepJLt, RStepJLe, RStepJLtI, RStepJGtI, RStepJGeI,
		RStepJLeU:
		visit(pc + 1 + int(w.SC()))
	case RYield, RYieldStar, RIterResume, RIterUnpackDelegate, RIterResult, RAsyncIterClose, RWrap:
		// The next instruction is one passed over in some of their ways:
		// a jump past what follows it, or the call RWrap makes.
		visit(pc + 2)
	}
	visit(pc + 1)
}

// LiveRegs is, for a frame at each of the instructions pcs, the registers the
// frame may read yet: by the instruction itself, which may be under way, or by
// any after it, a handler's of what it throws among them. A set has bit r%64
// of word r/64 for register r. The function's own registers, 0 and 1, the
// register its this is in and those its closures capture are in every set, and
// so are the parameters' of code that reads its arguments as passed. It
// is nil where the code has an instruction whose registers are not known, or
// one of pcs is none of the code's.
func (rc *RegCode) LiveRegs(pcs []int) [][]uint64 {
	n := len(rc.Code)
	for _, pc := range pcs {
		if pc < 0 || pc >= n {
			return nil
		}
	}
	// The blocks: starts holds each one's first instruction, and blockOf
	// the block of each instruction.
	lead := make([]bool, n+1)
	lead[0], lead[n] = true, true
	mark := func(to int) {
		if to >= 0 && to < n {
			lead[to] = true
		}
	}
	for pc := range rc.Code {
		straight := true
		rc.next(pc, func(to int) {
			if to != pc+1 {
				mark(to)
				straight = false
			}
		})
		switch rc.Code[pc].Op() {
		case RRet, RRetUndef:
			straight = false
		}
		if !straight {
			mark(pc + 1)
		}
	}
	for i := range rc.Handlers {
		h := &rc.Handlers[i]
		mark(int(h.To))
		for _, pc := range h.Ranges {
			mark(int(pc))
		}
	}
	blockOf := make([]int32, n)
	var starts []int32
	for pc := range n {
		if lead[pc] {
			starts = append(starts, int32(pc))
		}
		blockOf[pc] = int32(len(starts) - 1)
	}
	nb := len(starts)
	end := func(b int32) int {
		if int(b)+1 < nb {
			return int(starts[b+1])
		}
		return n
	}
	// The handler of each block, the innermost that covers it, which is the
	// first in Handlers, and the blocks of each.
	handler := make([]int32, nb)
	for b := range handler {
		handler[b] = -1
	}
	covered := make([][]int32, len(rc.Handlers))
	catches := map[int32][]int32{}
	for i := range rc.Handlers {
		h := &rc.Handlers[i]
		if int(h.To) >= n {
			return nil
		}
		to := blockOf[h.To]
		catches[to] = append(catches[to], int32(i))
		for rs := h.Ranges; len(rs) >= 2; rs = rs[2:] {
			if int(rs[0]) >= n || rs[0] >= rs[1] {
				continue
			}
			for b := blockOf[rs[0]]; int(b) < nb && uint32(starts[b]) < rs[1]; b++ {
				if handler[b] < 0 {
					handler[b] = int32(i)
					covered[i] = append(covered[i], b)
				}
			}
		}
	}
	preds := make([][]int32, nb)
	for b := range int32(nb) {
		rc.next(end(b)-1, func(to int) {
			if to >= 0 && to < n {
				s := blockOf[to]
				preds[s] = append(preds[s], b)
			}
		})
	}
	// Of each register, the blocks that read it before they write it, and
	// those that write it before they read it.
	type event struct {
		reg, block int32
		read       bool
	}
	var events []event
	seen := make([]int32, rc.NumRegs)
	known := true
	scan := func(from, to int, visit func(r int, read bool)) {
		for pc := from; pc < to; pc++ {
			x, ok := rc.role(pc)
			if !ok {
				known = false
				return
			}
			for _, r := range x.reads[:x.nr] {
				if r < rc.NumRegs {
					visit(r, true)
				}
			}
			for r := x.lo; r < min(x.lo+x.n, rc.NumRegs); r++ {
				visit(r, true)
			}
			for _, r := range x.writes[:x.nw] {
				if r < rc.NumRegs {
					visit(r, false)
				}
			}
		}
	}
	for b := range int32(nb) {
		scan(int(starts[b]), end(b), func(r int, read bool) {
			if seen[r] != b+1 {
				seen[r] = b + 1
				events = append(events, event{int32(r), b, read})
			}
		})
	}
	if !known {
		return nil
	}
	slices.SortStableFunc(events, func(a, b event) int { return int(a.reg) - int(b.reg) })

	// What each frame's block does from its instruction on, and from the one
	// after it: the registers it reads first, and those it writes first.
	words := (rc.NumRegs + 63) / 64
	type at struct {
		block        int32
		reads, wrote [2][]uint64
	}
	sets := make([][]uint64, len(pcs))
	froms := make([]at, len(pcs))
	for i, pc := range pcs {
		sets[i] = make([]uint64, words)
		f := &froms[i]
		f.block = blockOf[pc]
		for k := range 2 {
			f.reads[k], f.wrote[k] = make([]uint64, words), make([]uint64, words)
			scan(pc+k, end(f.block), func(r int, read bool) {
				bit := uint64(1) << (r % 64)
				if (f.reads[k][r/64]|f.wrote[k][r/64])&bit != 0 {
					return
				}
				if read {
					f.reads[k][r/64] |= bit
				} else {
					f.wrote[k][r/64] |= bit
				}
			})
		}
	}
	keep := func(r int) {
		if r >= 0 && r < rc.NumRegs {
			for i := range sets {
				sets[i][r/64] |= 1 << (r % 64)
			}
		}
	}
	keep(0)
	keep(1)
	keep(rc.This)
	if rc.UsesArguments || rc.ForwardsArguments || rc.KeepsArgs {
		// The arguments are read where they lie.
		for r := range rc.Params {
			keep(2 + r)
		}
	}
	for _, caps := range rc.Caps {
		for _, r := range caps {
			keep(int(r))
		}
	}

	// Each register's reads carried back over the blocks that run before
	// them, up to those that write it. in, out and caught hold the register,
	// from 1, the block was last found to have live at its start, at its end
	// and all through, for its handler; kills the one it writes first.
	in, out, caught, kills := make([]int32, nb), make([]int32, nb), make([]int32, nb), make([]int32, nb)
	var work []int32
	for len(events) > 0 {
		r := events[0].reg
		m := 0
		work = work[:0]
		for m < len(events) && events[m].reg == r {
			if e := events[m]; e.read {
				in[e.block] = r + 1
				work = append(work, e.block)
			} else {
				kills[e.block] = r + 1
			}
			m++
		}
		events = events[m:]
		for len(work) > 0 {
			b := work[len(work)-1]
			work = work[:len(work)-1]
			for _, p := range preds[b] {
				out[p] = r + 1
				if in[p] != r+1 && kills[p] != r+1 {
					in[p] = r + 1
					work = append(work, p)
				}
			}
			for _, h := range catches[b] {
				if int32(rc.Handlers[h].Reg) == r {
					continue
				}
				for _, p := range covered[h] {
					caught[p] = r + 1
					if in[p] != r+1 {
						in[p] = r + 1
						work = append(work, p)
					}
				}
			}
		}
		word, bit := r/64, uint64(1)<<(r%64)
		for i := range froms {
			f := &froms[i]
			live := caught[f.block] == r+1
			for k := range 2 {
				live = live || f.reads[k][word]&bit != 0 || f.wrote[k][word]&bit == 0 && out[f.block] == r+1
			}
			if live {
				sets[i][word] |= bit
			}
		}
	}
	return sets
}

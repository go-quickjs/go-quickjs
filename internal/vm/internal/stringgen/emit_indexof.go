package stringgen

// emitRoutineIndexOf emits RoutineIndexOf for abi.GoStubIndexOf:
// String.prototype.indexOf and includes of one argument (the call's form,
// its op's high half: kind<<1 with no position), a flat ASCII string
// searched for in a flat ASCII string of at most indexOfMaxSubject bytes,
// as the interpreter's native handlers search it in line, its answer -- a
// number, or a boolean for includes -- written to the call's keep cell
// where the cell holds no pointer, so that the routine stores none and
// does the same work while the collector marks. Anything else -- a
// position, lastIndexOf, an array, a rope, a string of UTF-16, a longer
// subject, which Go's search scans faster, a runtime's hooks or meter --
// goes on to Go's routine (jitIndexOfStub), the call as it found it.
// Entry: rS=ctx, r1=st (*abi.GoCallState), r0=back.
func (e *emitter) emitRoutineIndexOf() {
	m := e.m
	bail := e.bailIndexOfEarly

	m.LoadU8(r2, r1, e.offStSetsPC)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, bail)
	m.Load(r2, rS, e.offCtxHost) // r2 = *Runtime
	m.Load(r3, r2, e.offRtHook)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, bail)
	m.Load(r3, r2, e.offRtMeter)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, bail)

	// The form: indexOf's or includes', of one argument.
	formOK := m.NewLabel()
	m.Load(r3, r1, e.offStOp)
	m.ShiftImm(shiftRight, r3, e.goOpIndexShift, true)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, formOK)
	m.OpImm(aluCmp, r3, int32(e.searchIncludes<<1), true)
	m.Jcc(condNE, bail)
	m.Bind(formOK)

	// The keep cell holds no pointer: the answer's number word alone is
	// written.
	m.Load(r3, r1, e.offStKeep)
	m.ShiftImm(shiftLeft, r3, 4, true)
	m.Load(r4, rS, e.offCtxStack)
	m.Op(aluAdd, r3, r4, true)
	m.Load(r4, r3, e.offValRef)
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condNE, bail)

	// Both operands flat ASCII strings: r6, r7 the subject's bytes and
	// length, r8, r9 the searched-for string's.
	m.MovImm(r5, e.stringBits)
	m.Load(r4, rS, e.offCtxGoArgs+e.offValNum)
	m.Op(aluCmp, r4, r5, true)
	m.Jcc(condNE, bail)
	m.Load(r4, rS, e.offCtxGoArgs+16+e.offValNum)
	m.Op(aluCmp, r4, r5, true)
	m.Jcc(condNE, bail)
	m.Load(r4, rS, e.offCtxGoArgs+e.offValRef)    // subject
	m.Load(r5, rS, e.offCtxGoArgs+16+e.offValRef) // searched for
	m.Load(r6, r4, e.offStrLeft)
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condNE, bail)
	m.Load(r6, r5, e.offStrLeft)
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condNE, bail)
	m.LoadU8(r6, r4, e.offStrASCII)
	m.Op(aluTest, r6, r6, false)
	m.Jcc(condE, bail)
	m.LoadU8(r6, r5, e.offStrASCII)
	m.Op(aluTest, r6, r6, false)
	m.Jcc(condE, bail)
	m.Load(r6, r4, e.offStrS)
	m.Load(r7, r4, e.offStrS+8)
	m.Load(r8, r5, e.offStrS)
	m.Load(r9, r5, e.offStrS+8)

	found, notFound := m.NewLabel(), m.NewLabel()
	m.MovImm(r11, 0) // the position
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, found) // "" is found at 0
	m.Op(aluCmp, r9, r7, true)
	m.Jcc(condA, notFound)
	m.OpImm(aluCmp, r7, e.indexOfMaxSubject, true)
	m.Jcc(condA, bail)

	// A search of each position up to the last that leaves room, its
	// first byte compared first.
	m.MovRR(r10, r7)
	m.Op(aluSub, r10, r9, true) // the last position
	m.LoadU8(r2, r8, 0)         // the first byte searched for
	outer, inner, next := m.NewLabel(), m.NewLabel(), m.NewLabel()
	m.Bind(outer)
	m.Op(aluCmp, r11, r10, true)
	m.Jcc(condA, notFound)
	m.LoadIdx8(r3, r6, r11)
	m.Op(aluCmp, r3, r2, false)
	m.Jcc(condNE, next)
	m.MovImm(r4, 1)
	m.Bind(inner)
	m.Op(aluCmp, r4, r9, true)
	m.Jcc(condAE, found)
	m.MovRR(r5, r11)
	m.Op(aluAdd, r5, r4, true)
	m.LoadIdx8(r3, r6, r5)
	m.LoadIdx8(r5, r8, r4)
	m.Op(aluCmp, r3, r5, false)
	m.Jcc(condNE, next)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(inner)
	m.Bind(next)
	m.OpImm(aluAdd, r11, 1, true)
	m.Jmp(outer)

	// The answer, by the form: r3 its number word.
	answer := m.NewLabel()
	isNumber := m.NewLabel()
	m.Bind(found)
	m.Load(r3, r1, e.offStOp)
	m.ShiftImm(shiftRight, r3, e.goOpIndexShift, true)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, isNumber)
	m.MovImm(r3, e.trueBits)
	m.Jmp(answer)
	m.Bind(isNumber)
	m.CvtI64ToF(f0, r11)
	m.MovFToGPR(r3, f0)
	m.Jmp(answer)
	m.Bind(notFound)
	notNumber := m.NewLabel()
	m.Load(r3, r1, e.offStOp)
	m.ShiftImm(shiftRight, r3, e.goOpIndexShift, true)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, notNumber)
	m.MovImm(r3, 0xBFF0000000000000) // -1
	m.Jmp(answer)
	m.Bind(notNumber)
	m.MovImm(r3, e.falseBits)

	m.Bind(answer)
	m.Load(r4, r1, e.offStKeep)
	m.ShiftImm(shiftLeft, r4, 4, true)
	m.Load(r5, rS, e.offCtxStack)
	m.Op(aluAdd, r4, r5, true)
	m.Store(r4, e.offValNum, r3)
	// Counted with the string routines' calls made natively.
	m.Load(r2, rS, e.offCtxHost)
	m.Load(r2, r2, e.offRtJIT)
	m.Load(r5, r2, e.offJitStrNative)
	m.OpImm(aluAdd, r5, 1, true)
	m.Store(r2, e.offJitStrNative, r5)
	m.StoreImm(rS, e.offCtxGoStatus, 0)
	m.JmpReg(r0)
}

package stringgen

import "github.com/go-quickjs/go-quickjs/internal/heap"

// emitRoutineIndexOf emits RoutineIndexOf for abi.GoStubIndexOf:
// String.prototype.indexOf and includes of one argument (the call's form,
// its op's high half: kind<<1 with no position), a flat ASCII string
// searched for in a flat ASCII string of at most indexOfMaxSubject bytes,
// as the interpreter's native handlers search it in line, its answer -- a
// number, or a boolean for includes -- written directly to the call's 8-byte
// NaN-boxed keep cell (no Go pointer write, so the routine does the same work
// while the collector marks). Anything else -- a position, lastIndexOf, an
// array, a rope, a string of UTF-16, a longer subject, which Go's search
// scans faster, a runtime's hooks or meter -- goes on to Go's routine
// (jitIndexOfStub), the call as it found it.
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

	// Both operands flat/sliced/external ASCII strings: r6, r7 the subject's
	// bytes and length, r8, r9 the searched-for string's.
	m.Load(r4, rS, e.offCtxGoArgs+e.offGoArgNum)
	e.emitUnboxString(r4, r4, r3, bail) // r4 = subject Ref
	m.Load(r5, rS, e.offCtxGoArgs+16+e.offGoArgNum)
	e.emitUnboxString(r5, r5, r3, bail) // r5 = searched-for Ref
	m.Load(r2, rS, e.offCtxCageBase)
	e.emitDerefRef(r4, r4, r2) // r4 = subject ptr
	e.emitDerefRef(r5, r5, r2) // r5 = searched-for ptr
	e.emitLoadASCIIData(r4, r6, r2, r3, r10, bail)
	m.LoadU32(r7, r4, e.offStrByteLen)
	e.emitLoadASCIIData(r5, r8, r2, r3, r10, bail)
	m.LoadU32(r9, r5, e.offStrByteLen)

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

	// The answer, by the form: r3 its 8-byte NaN-boxed Value.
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
	m.ShiftImm(shiftLeft, r4, 3, true)
	m.Load(r5, rS, e.offCtxStack)
	m.Op(aluAdd, r4, r5, true)
	m.Store(r4, 0, r3)
	// Counted with the string routines' calls made natively.
	m.Load(r2, rS, e.offCtxHost)
	m.Load(r2, r2, e.offRtJIT)
	m.Load(r5, r2, e.offJitStrNative)
	m.OpImm(aluAdd, r5, 1, true)
	m.Store(r2, e.offJitStrNative, r5)
	m.StoreImm(rS, e.offCtxGoStatus, 0)
	m.JmpReg(r0)
}

// emitLoadASCIIData resolves the backing byte pointer of an ASCII flat, sliced,
// or external engine-heap string at ptrReg, or of the string a flattened rope
// leads to, into dataDst (using cageReg as the cage base), jumping to fail on
// non-ASCII strings and ropes. Preserves ptrReg and cageReg; clobbers tmp1,
// tmp2.
func (e *emitter) emitLoadASCIIData(ptrReg, dataDst, cageReg, tmp1, tmp2 vreg, fail label) {
	m := e.m
	slow, trySlice, sNotASCII, sNotUTF8, done := m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel()
	again, slice := m.NewLabel(), m.NewLabel()
	m.LoadU8(tmp1, ptrReg, e.offStrKind)
	m.OpImm(aluCmp, tmp1, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condNE, slow)
	m.Lea(dataDst, ptrReg, heap.StringHdrSize)
	m.Jmp(done)

	m.Bind(slow)
	m.LoadU16(tmp2, ptrReg, e.offStrAux16)
	m.OpImm(aluTest, tmp2, int32(heap.StrFlagASCII), false)
	m.Jcc(condE, fail)
	m.MovRR(dataDst, ptrReg)
	m.Bind(again)
	m.OpImm(aluCmp, tmp1, int32(heap.KindExternString), false)
	m.Jcc(condNE, trySlice)
	m.Load(dataDst, dataDst, e.offExternData)
	m.Jmp(done)

	m.Bind(trySlice)
	m.OpImm(aluCmp, tmp1, int32(heap.KindSliceString), false)
	m.Jcc(condE, slice)
	m.OpImm(aluCmp, tmp1, int32(heap.KindThinString), false)
	m.Jcc(condNE, fail)
	m.LoadU32(tmp1, dataDst, e.offConsLeft)
	e.emitDerefRef(dataDst, tmp1, cageReg)
	m.LoadU8(tmp1, dataDst, e.offStrKind)
	m.OpImm(aluCmp, tmp1, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condNE, again)
	m.OpImm(aluAdd, dataDst, heap.StringHdrSize, true)
	m.Jmp(done)

	m.Bind(slice)
	// SliceString: Parent is always flat or external.
	m.LoadU32(tmp1, dataDst, e.offSliceParent)
	m.LoadU32(dataDst, dataDst, e.offSliceByteOff)
	m.ShiftImm(shiftLeft, tmp1, 3, true)
	m.Op(aluAdd, tmp1, cageReg, true)
	m.LoadU8(tmp2, tmp1, e.offStrKind)
	m.OpImm(aluCmp, tmp2, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condNE, sNotASCII)
	m.Op(aluAdd, dataDst, tmp1, true)
	m.OpImm(aluAdd, dataDst, heap.StringHdrSize, true)
	m.Jmp(done)

	m.Bind(sNotASCII)
	m.OpImm(aluCmp, tmp2, int32(heap.KindFlatUTF8String), false)
	m.Jcc(condNE, sNotUTF8)
	m.Op(aluAdd, dataDst, tmp1, true)
	m.OpImm(aluAdd, dataDst, heap.FlatUTF8DataOffset, true)
	m.Jmp(done)

	m.Bind(sNotUTF8)
	m.OpImm(aluCmp, tmp2, int32(heap.KindExternString), false)
	m.Jcc(condNE, fail)
	m.Load(tmp1, tmp1, e.offExternData)
	m.Op(aluAdd, dataDst, tmp1, true)

	m.Bind(done)
}

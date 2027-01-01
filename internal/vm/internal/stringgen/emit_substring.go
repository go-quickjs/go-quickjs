package stringgen

import "github.com/go-quickjs/go-quickjs/internal/heap"

// emitRoutineSubstring emits RoutineSubstring for abi.GoStubSubstring: a
// leaf's call of String.prototype.slice, substring or substr (the method in
// the call's op's high half), of an ASCII string whose bytes are its own, flat
// or KindExternString (but one a loop still builds), of a KindSliceString of
// such a one, or of the rope flattened to either, and arguments that are
// integers or undefined,
// made as the built-in makes it and with the string it would return -- the
// empty string, the runtime's string of one character (abi.Context.CharStrings),
// the string itself where the cut is all of it, a zero-copy 32-byte
// KindSliceString from jitStringScratch.slicePool whenever heap.AllocSliceString
// slices (cutLen >= 64 && rootParentLen <= 4*cutLen, including cutLen > 128),
// and otherwise a fresh flat ASCII string copied from the routines' flat string
// pools (jitStringScratch.strPools) whenever cutLen <= 128. Copies exceeding
// 128 bytes (rootParentLen > 4*cutLen), an empty pool Go does not fill, any
// other string or argument, a runtime's hook or meter, go on to the leaf's call
// in Go (jitLeafFast), which makes the call as it found it. Engine-heap Values
// and strings carry no Go pointers, so the routine runs identically whether
// Go's collector is marking or not.
// Entry: rS=ctx, r1=st (*abi.GoCallState), r0=back.
func (e *emitter) emitRoutineSubstring() {
	m := e.m
	bail := e.bailJoinEarly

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

	// The receiver, GoArgs[1], r4 (ptr), of length r5: a rope's flattened
	// string takes its place among the arguments, as a slice's parent is no
	// rope.
	m.Load(r3, rS, e.offCtxGoArgs+16+e.offGoArgNum)
	e.emitUnboxString(r3, r4, r5, bail) // r4 = sRef
	m.Load(r3, rS, e.offCtxCageBase)
	e.emitDerefRef(r4, r4, r3) // r4 = sPtr
	recvOK, recvAgain, recvNotThin, recvExtern := m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel()
	m.Bind(recvAgain)
	m.LoadU8(r2, r4, e.offStrKind)
	m.OpImm(aluCmp, r2, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condE, recvOK)
	m.OpImm(aluCmp, r2, int32(heap.KindThinString), false)
	m.Jcc(condNE, recvNotThin)
	m.LoadU32(r5, r4, e.offConsLeft)
	e.emitDerefRef(r4, r5, r3)
	m.MovImm(r2, e.stringBits)
	m.Op(aluOr, r5, r2, true)
	m.Store(rS, e.offCtxGoArgs+16+e.offGoArgNum, r5)
	m.Jmp(recvAgain)
	m.Bind(recvNotThin)
	m.MovRR(r5, r4) // whose bytes they are
	m.OpImm(aluCmp, r2, int32(heap.KindExternString), false)
	m.Jcc(condE, recvExtern)
	m.OpImm(aluCmp, r2, int32(heap.KindSliceString), false)
	m.Jcc(condNE, bail)
	m.LoadU16(r2, r4, e.offStrAux16)
	m.OpImm(aluTest, r2, int32(heap.StrFlagASCII), false)
	m.Jcc(condE, bail)
	m.LoadU32(r2, r4, e.offSliceParent)
	e.emitDerefRef(r5, r2, r3)
	m.LoadU8(r2, r5, e.offStrKind)
	m.OpImm(aluCmp, r2, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condE, recvOK)
	m.OpImm(aluCmp, r2, int32(heap.KindExternString), false)
	m.Jcc(condNE, bail)
	m.Bind(recvExtern)
	m.LoadU16(r2, r5, e.offStrAux16)
	m.OpImm(aluAnd, r2, int32(heap.StrFlagASCII|heap.StrFlagBuilding), false)
	m.OpImm(aluCmp, r2, int32(heap.StrFlagASCII), false)
	m.Jcc(condNE, bail)
	m.Bind(recvOK)
	m.LoadU32(r5, r4, e.offStrLength)

	// The arguments' count, r6, and the method, r7.
	m.Load(r7, r1, e.offStOp)
	m.MovRR(r6, r7)
	m.ShiftImm(shiftRight, r6, e.goOpArgcShift, true)
	m.OpImm(aluAnd, r6, 0xff, true)
	m.ShiftImm(shiftRight, r7, e.goOpIndexShift, true)

	// The first argument, r9, 0 where undefined; the second, r10, and r11
	// 1 where it is undefined.
	startUndef, startDone := m.NewLabel(), m.NewLabel()
	e.emitSubstringArg(e.offCtxGoArgs+32+e.offGoArgNum, 0, r9, startUndef)
	m.Jmp(startDone)
	m.Bind(startUndef)
	m.MovImm(r9, 0)
	m.Bind(startDone)
	m.MovImm(r11, 0)
	endUndef, endDone := m.NewLabel(), m.NewLabel()
	e.emitSubstringArg(e.offCtxGoArgs+48+e.offGoArgNum, 1, r10, endUndef)
	m.Jmp(endDone)
	m.Bind(endUndef)
	m.MovImm(r11, 1)
	m.Bind(endDone)

	// The cut, [r9, r10), by the method.
	substr, substring, cut := m.NewLabel(), m.NewLabel(), m.NewLabel()
	m.OpImm(aluCmp, r7, int32(e.substringSubstr), true)
	m.Jcc(condE, substr)
	m.OpImm(aluCmp, r7, int32(e.substringSlice), true)
	m.Jcc(condNE, substring)

	// slice: both relative to the length; an undefined end is the length.
	e.emitRelativeIndex(r9)
	sliceEnd := m.NewLabel()
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, sliceEnd)
	m.MovRR(r10, r5)
	m.Jmp(cut)
	m.Bind(sliceEnd)
	e.emitRelativeIndex(r10)
	m.Jmp(cut)

	// substring: both clamped to [0, length], swapped where out of order.
	m.Bind(substring)
	e.emitClampIndex(r9, r5)
	subEnd, ordered := m.NewLabel(), m.NewLabel()
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, subEnd)
	m.MovRR(r10, r5)
	m.Jmp(ordered)
	m.Bind(subEnd)
	e.emitClampIndex(r10, r5)
	m.Bind(ordered)
	m.Op(aluCmp, r9, r10, true)
	m.Jcc(condLE, cut)
	m.MovRR(r2, r9)
	m.MovRR(r9, r10)
	m.MovRR(r10, r2)
	m.Jmp(cut)

	// substr: the start relative to the length; the second a length,
	// clamped to [0, what is left], all that is left where undefined.
	m.Bind(substr)
	e.emitRelativeIndex(r9)
	m.MovRR(r2, r5)
	m.Op(aluSub, r2, r9, true) // what is left
	lenGiven, lenDone := m.NewLabel(), m.NewLabel()
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, lenGiven)
	m.MovRR(r10, r2)
	m.Jmp(lenDone)
	m.Bind(lenGiven)
	e.emitClampIndex(r10, r2)
	m.Bind(lenDone)
	m.Op(aluAdd, r10, r9, true)

	// What the cut is, by its length, r11: none, one character, all of
	// the string, or a pooled flat copy (matching AllocSliceString's
	// retention ratio rule).
	m.Bind(cut)
	m.MovRR(r11, r10)
	m.Op(aluSub, r11, r9, true)
	empty, one, copyOut, result := m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel()
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condLE, empty)
	m.OpImm(aluCmp, r11, 1, true)
	m.Jcc(condE, one)
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condNE, copyOut)
	m.Op(aluCmp, r10, r5, true)
	m.Jcc(condNE, copyOut)
	// All of it: the string Ref itself (low 32 bits of GoArgs[1].Num).
	m.LoadU32(r10, rS, e.offCtxGoArgs+16+e.offGoArgNum)
	m.Jmp(result)

	// One character, ASCII: the runtime's string of it (8-byte Value array).
	m.Bind(one)
	m.Load(r2, rS, e.offCtxCharStrings)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, bail)
	oneFlat := m.NewLabel()
	m.LoadU8(r3, r4, e.offStrKind)
	m.OpImm(aluCmp, r3, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condE, oneFlat)
	m.OpImm(aluCmp, r3, int32(heap.KindSliceString), false)
	m.Jcc(condNE, oneFlat)
	m.LoadU32(r7, r4, e.offSliceByteOff)
	m.Op(aluAdd, r9, r7, true)
	m.LoadU32(r3, r4, e.offSliceParent)
	m.Load(r7, rS, e.offCtxCageBase)
	e.emitDerefRef(r4, r3, r7)
	m.Bind(oneFlat)
	e.emitOwnASCII(r3, r4)
	m.LoadIdx8(r3, r3, r9)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Op(aluAdd, r2, r3, true)
	m.LoadU32(r10, r2, 0) // String Ref (low 32 bits of 8-byte Value)
	m.Jmp(result)

	m.Bind(empty)
	e.emitScratchOf(r2)
	m.Load(r10, r2, e.offSsEmptyStr)

	// r10 (String Ref), made with nothing allocated, to the keep cell.
	m.Bind(result)
	e.emitSwitchToScratch()
	e.emitStoreKeepResult(r10)
	m.Jmp(e.finishLeafReturn)

	// A substring of 2..len-1 bytes: resolve root parent (unwrapping
	// KindSliceString, so that Parent is flat or external), then follow
	// heap.AllocSliceString's exact retention ratio rule:
	//   cutLen >= 64 && rootParentLen <= 4*cutLen -> zero-copy KindSliceString
	//   otherwise (cutLen <= 128) -> pooled FlatASCIIString copy
	//   otherwise (cutLen > 128 && rootParentLen > 4*cutLen) -> bail to Go.
	m.Bind(copyOut)
	m.LoadU32(r6, rS, e.offCtxGoArgs+16+e.offGoArgNum) // rootParentRef (default: receiver)
	parentReady := m.NewLabel()
	m.LoadU8(r2, r4, e.offStrKind)
	m.OpImm(aluCmp, r2, int32(heap.KindSliceString), false)
	m.Jcc(condNE, parentReady)
	// Unwrap KindSliceString: rootParentRef = s.Parent, start += s.ByteOffset,
	// rootParentLen = parent.ByteLen.
	m.LoadU32(r6, r4, e.offSliceParent)
	m.LoadU32(r2, r4, e.offSliceByteOff)
	m.Op(aluAdd, r9, r2, true)
	m.Load(r5, rS, e.offCtxCageBase)
	e.emitDerefRef(r2, r6, r5)
	m.LoadU32(r5, r2, e.offStrByteLen)
	m.Bind(parentReady)

	doCopy := m.NewLabel()
	makeSlice := m.NewLabel()
	m.OpImm(aluCmp, r11, 64, true)
	m.Jcc(condB, doCopy)
	// cutLen >= 64: zero-copy KindSliceString when rootParentLen (r5) <= 4 * cutLen.
	m.MovRR(r2, r11)
	m.ShiftImm(shiftLeft, r2, 2, true)
	m.Op(aluCmp, r5, r2, true)
	m.Jcc(condBE, makeSlice)

	// Short slice (< 64) or oversized parent (> 4*cutLen): copy if <= jitStrMaxRoom (128).
	m.Bind(doCopy)
	m.OpImm(aluCmp, r11, int32(e.jitStrMaxRoom), true)
	m.Jcc(condA, bail)
	e.emitSwitchToScratch()
	m.Store(rS, e.offSsSaveN, r9)      // totalByteOff
	m.Store(rS, e.offSsSaveTotal, r11) // cutLen
	m.Store(rS, e.offSsSaveSlot, r6)   // rootParentRef

	// Select pool class cls = min((cutLen - 1) >> 4, 5).
	m.MovRR(r2, r11)
	m.OpImm(aluSub, r2, 1, true)
	m.ShiftImm(shiftRight, r2, 4, true)
	m.OpImm(aluCmp, r2, 5, true)
	subClsOK := m.NewLabel()
	m.Jcc(condBE, subClsOK)
	m.MovImm(r2, 5)
	m.Bind(subClsOK)
	m.Store(rS, e.offSsSaveFlags, r2)

	refill, have := m.NewLabel(), m.NewLabel()
	m.Lea(r3, rS, e.offSsStrPools)
	m.LoadIdx64(r7, r3, r2)
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, refill)
	m.Load(r3, r7, e.offPoolCount)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, have)
	m.Bind(refill)
	m.OpImm(aluAdd, r2, int32(e.jitStrRefill0), true)
	e.emitCallRefill(r2)
	m.Load(r2, rS, e.offSsSaveFlags)
	m.Lea(r3, rS, e.offSsStrPools)
	m.LoadIdx64(r7, r3, r2)
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, e.bailJoin)
	m.Load(r3, r7, e.offPoolCount)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, e.bailJoin)
	m.Bind(have)

	// Peek outRef = pool.Refs[count-1] and copy cutLen bytes from rootParent[totalByteOff:].
	e.emitPeekPoolRef(r10, r7) // r10 = outRef
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r7, r10, r2)        // r7 = outPtr
	m.LoadU32(r5, rS, e.offSsSaveSlot) // rootParentRef
	e.emitDerefRef(r6, r5, r2)         // rootParentPtr
	e.emitOwnASCII(r5, r6)
	m.Load(r2, rS, e.offSsSaveN) // totalByteOff
	m.Op(aluAdd, r5, r2, true)   // src = rootParentBytes + totalByteOff
	m.Lea(r4, r7, heap.StringHdrSize)
	m.Load(r6, rS, e.offSsSaveTotal) // cutLen
	subCpBack := m.NewLabel()
	m.LeaLabel(r8, subCpBack)
	m.Jmp(e.copyBytesSub)
	m.Bind(subCpBack)

	// Write FlatASCIIString header metadata on outPtr (r7).
	m.Load(r2, rS, e.offSsSaveTotal)
	m.Store32(r7, e.offStrLength, r2)
	m.Store32(r7, e.offStrByteLen, r2)
	m.MovImm(r2, uint64(heap.StrFlagASCII))
	m.Store16(r7, e.offStrAux16, r2)
	m.MovImm(r2, 0)
	m.Store32(r7, e.offStrAux32, r2)

	// Store outRef in the keep cell, then pop strPools[cls].
	e.emitStoreKeepResult(r10)
	m.Load(r2, rS, e.offSsSaveFlags)
	m.Lea(r3, rS, e.offSsStrPools)
	m.LoadIdx64(r9, r3, r2)
	e.emitPopPoolRef(r9)
	m.Jmp(e.finishLeafReturn)

	// Zero-copy 32-byte KindSliceString from ss.slicePool (cutLen >= 64 &&
	// rootParentLen <= 4*cutLen). emitAcquireSlice ensures the slice node is
	// ColorYoung or FlagLogged (via StickyImmix RememberObj barrier if old).
	m.Bind(makeSlice)
	e.emitSwitchToScratch()
	m.Store(rS, e.offSsSaveN, r9)      // totalByteOff
	m.Store(rS, e.offSsSaveTotal, r11) // cutLen
	m.Store(rS, e.offSsSaveSlot, r6)   // rootParentRef
	e.emitAcquireSlice(e.bailJoin)     // r3 = sliceRef, r1 = slicePtr

	m.MovImm(r2, uint64(heap.StrFlagASCII))
	m.Store16(r1, e.offStrAux16, r2)
	m.MovImm(r2, 0)
	m.Store32(r1, e.offStrAux32, r2)
	m.Load(r2, rS, e.offSsSaveTotal) // cutLen
	m.Store32(r1, e.offStrLength, r2)
	m.Store32(r1, e.offStrByteLen, r2)
	m.LoadU32(r2, rS, e.offSsSaveSlot) // rootParentRef
	m.Store32(r1, e.offSliceParent, r2)
	m.MovImm(r2, 0)
	m.Store32(r1, e.offSliceUnits16, r2) // Units16 = RefNull
	m.Load(r2, rS, e.offSsSaveN)         // totalByteOff (== UnitOffset for ASCII parent)
	m.Store32(r1, e.offSliceByteOff, r2)
	m.Store32(r1, e.offSliceUnitOff, r2)

	// Store sliceRef (r3) in the keep cell, then pop slicePool.
	e.emitStoreKeepResult(r3)
	m.Load(r9, rS, e.offSsSlicePool)
	e.emitPopPoolRef(r9)
	m.Jmp(e.finishLeafReturn)
}

// emitOwnASCII sets dst to the bytes of the string at ptr, which is flat ASCII
// or a KindExternString. ptr is kept.
func (e *emitter) emitOwnASCII(dst, ptr vreg) {
	m := e.m
	flat, done := m.NewLabel(), m.NewLabel()
	m.LoadU8(dst, ptr, e.offStrKind)
	m.OpImm(aluCmp, dst, int32(heap.KindExternString), false)
	m.Jcc(condNE, flat)
	m.Load(dst, ptr, e.offExternData)
	m.Jmp(done)
	m.Bind(flat)
	m.Lea(dst, ptr, heap.StringHdrSize)
	m.Bind(done)
}

// emitSubstringArg reads argument idx of RoutineSubstring's call, whose
// 8-byte Value is at the context's off, into dst as an integer: undefined,
// or an argument past the call's count (r6), jumps to undef; any other
// value than an integer's number, NaN, an infinity and -0 among them, to
// the leaf's call in Go. Clobbers r2 and r3, f0 and f1.
func (e *emitter) emitSubstringArg(off, idx int32, dst vreg, undef label) {
	m := e.m
	m.OpImm(aluCmp, r6, idx, true)
	m.Jcc(condLE, undef)
	m.Load(dst, rS, off)
	m.MovImm(r3, e.undefBits)
	m.Op(aluCmp, dst, r3, true)
	m.Jcc(condE, undef)
	m.MovImm(r3, e.numberLimit)
	m.Op(aluCmp, dst, r3, true)
	m.Jcc(condAE, e.bailJoinEarly)
	// An integer: truncated and back, the same word.
	m.MovGPRToF(f0, dst)
	m.CvtFToI64Trunc(r3, f0)
	m.CvtI64ToF(f1, r3)
	m.MovFToGPR(r2, f1)
	m.Op(aluCmp, r2, dst, true)
	m.Jcc(condNE, e.bailJoinEarly)
	m.MovRR(dst, r3)
}

// emitRelativeIndex makes x, an integer, an index relative to the length
// in r5, as slice's and substr's: from the end where below 0, clamped to
// [0, length].
func (e *emitter) emitRelativeIndex(x vreg) {
	m := e.m
	nonNeg, done := m.NewLabel(), m.NewLabel()
	m.Op(aluTest, x, x, true)
	m.Jcc(condNS, nonNeg)
	m.Op(aluAdd, x, r5, true)
	m.Op(aluTest, x, x, true)
	m.Jcc(condNS, done)
	m.MovImm(x, 0)
	m.Jmp(done)
	m.Bind(nonNeg)
	m.Op(aluCmp, x, r5, true)
	m.Jcc(condLE, done)
	m.MovRR(x, r5)
	m.Bind(done)
}

// emitClampIndex clamps x, an integer, to [0, hi].
func (e *emitter) emitClampIndex(x, hi vreg) {
	m := e.m
	nonNeg, done := m.NewLabel(), m.NewLabel()
	m.Op(aluTest, x, x, true)
	m.Jcc(condNS, nonNeg)
	m.MovImm(x, 0)
	m.Jmp(done)
	m.Bind(nonNeg)
	m.Op(aluCmp, x, hi, true)
	m.Jcc(condLE, done)
	m.MovRR(x, hi)
	m.Bind(done)
}

// emitScratchOf loads the runtime's *jitStringScratch into dst, rS the
// context.
func (e *emitter) emitScratchOf(dst vreg) {
	m := e.m
	m.Load(dst, rS, e.offCtxHost)
	m.Load(dst, dst, e.offRtJIT)
	m.Load(dst, dst, e.offJitStr)
}

// emitSwitchToScratch saves the context, st and the back address (rS, r1,
// r0) in the runtime's *jitStringScratch and makes it rS, as the
// routines' bodies have it (bailJoin, finishLeafReturn). Clobbers r2.
func (e *emitter) emitSwitchToScratch() {
	m := e.m
	e.emitScratchOf(r2)
	m.Store(r2, e.offSsSaveCtx, rS)
	m.Store(r2, e.offSsSaveSt, r1)
	m.Store(r2, e.offSsSaveBack, r0)
	m.MovRR(rS, r2)
}

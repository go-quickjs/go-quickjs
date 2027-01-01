package stringgen

import "github.com/go-quickjs/go-quickjs/internal/heap"

// emitMemoGateMiss emits memoGate.miss() on [baseReg + gateOff].
// baseReg must not be r2 or r3. Preserves rS and baseReg; clobbers r2, r3.
func (e *emitter) emitMemoGateMiss(baseReg vreg, gateOff int32) {
	m := e.m
	m.LoadU32(r2, baseReg, gateOff+e.offGateMisses)
	m.OpImm(aluAdd, r2, 1, false)
	m.OpImm(aluCmp, r2, int32(e.memoWindow), false)
	storeMiss := m.NewLabel()
	done := m.NewLabel()
	m.Jcc(condNE, storeMiss)
	// Window reached: if hits * 7 < misses, set skip = memoSkip.
	m.LoadU32(r3, baseReg, gateOff+e.offGateHits)
	m.ImulImm(r3, r3, 7)
	m.Op(aluCmp, r3, r2, true)
	noSkip := m.NewLabel()
	m.Jcc(condAE, noSkip)
	m.MovImm(r3, e.memoSkip)
	m.Store32(baseReg, gateOff+e.offGateSkip, r3)
	m.Bind(noSkip)
	m.MovImm(r3, 0)
	m.Store32(baseReg, gateOff+e.offGateHits, r3)
	m.Store32(baseReg, gateOff+e.offGateMisses, r3)
	m.Jmp(done)
	m.Bind(storeMiss)
	m.Store32(baseReg, gateOff+e.offGateMisses, r2)
	m.Bind(done)
}

// emitTryInt32 checks whether the 8-byte Value in numReg is an exact int32
// (excluding -0). On success, leaves signed int64 value in r4; on failure,
// jumps to fail.
// Preserves rS, r7, r9, r10, r11; clobbers r2, r4, r5, r6, f0, f1.
func (e *emitter) emitTryInt32(numReg vreg, fail label) {
	m := e.m
	m.MovRR(r6, numReg)
	m.MovImm(r2, e.numberLimit)
	m.Op(aluCmp, r6, r2, true)
	m.Jcc(condAE, fail)
	m.MovGPRToF(f0, r6)
	m.CvtFToI64Trunc(r4, f0)
	m.MovRR(r2, r4)
	m.MovImm(r5, 0x80000000)
	m.Op(aluAdd, r2, r5, true)
	m.MovImm(r5, 0xffffffff)
	m.Op(aluCmp, r2, r5, true)
	m.Jcc(condA, fail)
	m.CvtI64ToF(f1, r4)
	m.MovFToGPR(r2, f1)
	m.Op(aluCmp, r6, r2, true)
	m.Jcc(condNE, fail)
}

// emitAddOperandOK jumps to fail unless the 8-byte Value at off in the context
// is a string or an exact int32 (emitTryInt32's): what RoutineAdd's plain path
// takes. Preserves rS, r0, r1, r2 and r3; writes r8 to r11, f0 and f1.
func (e *emitter) emitAddOperandOK(off int32, fail label) {
	m := e.m
	ok := m.NewLabel()
	m.Load(r8, rS, off)
	m.MovRR(r9, r8)
	m.MovImm(r10, e.stringBits)
	m.Op(aluXor, r9, r10, true)
	m.ShiftImm(shiftRight, r9, 32, true)
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, ok)
	m.MovImm(r9, e.numberLimit)
	m.Op(aluCmp, r8, r9, true)
	m.Jcc(condAE, fail)
	m.MovGPRToF(f0, r8)
	m.CvtFToI64Trunc(r10, f0)
	m.MovRR(r9, r10)
	m.MovImm(r11, 0x80000000)
	m.Op(aluAdd, r9, r11, true)
	m.MovImm(r11, 0xffffffff)
	m.Op(aluCmp, r9, r11, true)
	m.Jcc(condA, fail)
	m.CvtI64ToF(f1, r10)
	m.MovFToGPR(r9, f1)
	m.Op(aluCmp, r8, r9, true)
	m.Jcc(condNE, fail)
	m.Bind(ok)
}

// emitRoutineAdd emits RoutineAdd for abi.GoStubAdd.
// Handles GoOpPrefix (prependString), GoOpOwned (strAppend: pairMemo, pooled
// flat, pooled ConsString rope), and non-owned String+String / String+int32 /
// int32+String (pooled flat and pooled ConsString rope).
// Entry: rS=ctx, r1=st (*abi.GoCallState), r0=back.
func (e *emitter) emitRoutineAdd() {
	m := e.m

	// Pre-guards before switching rS from ctx to *jitStringScratch.
	m.LoadU8(r2, r1, e.offStSetsPC)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.bailAddEarly)
	// A plain + -- of neither a prefix nor an owned builder -- of an
	// operand that is neither a string nor an int32, a float's, a
	// boolean's, an object's, is Go's whatever else holds: it is found
	// first, so that such a call costs little more than Go's routine.
	plainChecked := m.NewLabel()
	m.Load(r8, r1, e.offStOp)
	m.ShiftImm(shiftRight, r8, 32, true)
	m.OpImm(aluTest, r8, int32((e.goOpPrefix|e.goOpOwned)>>32), false)
	m.Jcc(condNE, plainChecked)
	e.emitAddOperandOK(e.offCtxGoArgs+e.offGoArgNum, e.bailAddEarly)
	e.emitAddOperandOK(e.offCtxGoArgs+16+e.offGoArgNum, e.bailAddEarly)
	m.Bind(plainChecked)

	m.Load(r2, rS, e.offCtxHost) // r2 = *Runtime
	unmarked := m.NewLabel()
	m.LoadU8(r3, r2, e.offRtYield)
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condE, unmarked)
	m.Load(r3, rS, e.offCtxMarking)
	m.LoadU8(r3, r3, 0)
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condNE, e.bailAddEarly)
	m.Bind(unmarked)

	m.Load(r3, r2, e.offRtHook)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, e.bailAddEarly)

	m.Load(r3, r2, e.offRtMeter)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, e.bailAddEarly)

	// Switch rS to *jitStringScratch and save ctx/st/back.
	m.Load(r3, r2, e.offRtJIT)
	m.Load(r3, r3, e.offJitStr)
	m.Store(r3, e.offSsSaveCtx, rS)
	m.Store(r3, e.offSsSaveSt, r1)
	m.Store(r3, e.offSsSaveBack, r0)
	m.MovRR(r7, rS) // r7 = ctx
	m.MovRR(rS, r3) // rS = *jitStringScratch

	// Shared labels used by Prefix, Owned, and Plain paths.
	strPairCheck := m.NewLabel()
	flatPairAlloc := m.NewLabel()
	ropePairAlloc := m.NewLabel()
	strIntCommon := m.NewLabel()

	// Dispatch on st.Op flags (in high 32 bits): GoOpPrefix, GoOpOwned, else plain.
	m.Load(r6, r1, e.offStOp)
	m.ShiftImm(shiftRight, r6, 32, true)
	prefixPath := m.NewLabel()
	ownedPath := m.NewLabel()
	plainPath := m.NewLabel()
	m.OpImm(aluTest, r6, int32(e.goOpPrefix>>32), false)
	m.Jcc(condNE, prefixPath)
	m.OpImm(aluTest, r6, int32(e.goOpOwned>>32), false)
	m.Jcc(condNE, ownedPath)
	m.Jmp(plainPath)

	// =========================================================================
	// Path 1: GoOpPrefix — prepend flat string p onto writable prefix head s
	// =========================================================================
	m.Bind(prefixPath)
	const prefixMask = int32(heap.StrFlagBuilding | heap.StrFlagPrefix)
	const prefixKeepFlags = int32(heap.StrFlagEndsHigh | heap.StrFlagBuilding | heap.StrFlagPrefix)
	m.Load(r3, r7, e.offCtxGoArgs+e.offGoArgNum)
	e.emitUnboxString(r3, r9, r2, e.bailAdd) // r9 = pRef
	m.Load(r3, r7, e.offCtxGoArgs+16+e.offGoArgNum)
	e.emitUnboxString(r3, r10, r2, e.bailAdd) // r10 = sRef
	m.Op(aluCmp, r9, r10, false)
	m.Jcc(condE, e.bailAdd)

	e.emitLoadCageBase(r2)
	e.emitDerefRef(r4, r9, r2)  // r4 = pPtr
	e.emitDerefRef(r5, r10, r2) // r5 = sPtr

	// If s is not yet a prefix builder, handle short flat joins natively,
	// bail to Go to ramp up / create a prefix head for <= strTailLongest,
	// or make a rope directly for huge chunks.
	prefixIsBuilder := m.NewLabel()
	m.LoadU16(r3, r5, e.offStrAux16)
	m.OpImm(aluAnd, r3, prefixMask, false)
	m.OpImm(aluCmp, r3, prefixMask, false)
	m.Jcc(condE, prefixIsBuilder)
	m.LoadU32(r0, r4, e.offStrByteLen)
	m.LoadU32(r1, r5, e.offStrByteLen)
	m.MovRR(r3, r0)
	m.Op(aluAdd, r3, r1, true)
	prefixPair := m.NewLabel()
	m.OpImm(aluCmp, r3, int32(e.ropeThreshold), true)
	m.Jcc(condB, prefixPair)
	m.OpImm(aluCmp, r0, int32(e.strTailLongest), true)
	m.Jcc(condBE, e.bailAdd)
	m.Bind(prefixPair)
	m.MovImm(r11, 1) // usePairMemo = 1
	m.Jmp(strPairCheck)

	// s has StrFlagBuilding | StrFlagPrefix.
	m.Bind(prefixIsBuilder)
	prefixPNonEmpty := m.NewLabel()
	m.LoadU32(r0, r4, e.offStrLength)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condNE, prefixPNonEmpty)
	e.emitStoreKeepResult(r10)
	m.Jmp(e.finishReturn)
	m.Bind(prefixPNonEmpty)

	// Length limit check.
	m.LoadU32(r1, r5, e.offStrLength)
	m.Op(aluAdd, r0, r1, true)
	m.MovImm(r3, e.maxStringLength-64)
	m.Op(aluCmp, r0, r3, true)
	m.Jcc(condA, e.bailAdd)

	// Resolve head hPtr into r8: sPtr if KindExternString, else sPtr.Left.
	prefixNotFlat := m.NewLabel()
	prefixHaveHead := m.NewLabel()
	m.LoadU8(r3, r5, e.offStrKind)
	m.OpImm(aluCmp, r3, int32(heap.KindExternString), false)
	m.Jcc(condNE, prefixNotFlat)
	m.MovRR(r8, r5)
	m.Jmp(prefixHaveHead)

	m.Bind(prefixNotFlat)
	m.OpImm(aluCmp, r3, int32(heap.KindConsString), false)
	m.Jcc(condNE, e.bailAdd)
	m.LoadU32(r8, r5, e.offConsLeft)
	e.emitDerefRef(r8, r8, r2)
	m.LoadU8(r3, r8, e.offStrKind)
	m.OpImm(aluCmp, r3, int32(heap.KindExternString), false)
	m.Jcc(condNE, e.bailAdd)

	m.Bind(prefixHaveHead)
	// Headroom check: p.ByteLen <= h.Aux32.
	m.LoadU32(r0, r4, e.offStrByteLen)
	m.LoadU32(r3, r8, e.offStrAux32)
	m.Op(aluCmp, r0, r3, true)
	m.Jcc(condA, e.bailAdd)

	// Fast path: FlatASCIIString prepended onto an ASCII prefix head needs
	// no surrogate check, no Aux16 updates, and no scratch subroutine calls.
	prefixGeneral := m.NewLabel()
	m.LoadU8(r3, r4, e.offStrKind)
	m.OpImm(aluCmp, r3, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condNE, prefixGeneral)
	m.LoadU16(r3, r8, e.offStrAux16)
	m.OpImm(aluTest, r3, int32(heap.StrFlagASCII), false)
	m.Jcc(condE, prefixGeneral)

	// Decrement h.Aux32 and h.DataPtr by p.ByteLen (r0 >= 1).
	m.LoadU32(r3, r8, e.offStrAux32)
	m.Op(aluSub, r3, r0, false)
	m.Store32(r8, e.offStrAux32, r3)
	m.Load(r3, r8, e.offExternData)
	m.Op(aluSub, r3, r0, true)
	m.Store(r8, e.offExternData, r3)

	// Inline copy r0 bytes from r1 (pPtr+StringHdrSize) to r3 (new h.DataPtr).
	m.Lea(r1, r4, heap.StringHdrSize)
	m.MovRR(r7, r0)
	preAsciiMulti := m.NewLabel()
	preAsciiCopied := m.NewLabel()
	m.OpImm(aluCmp, r7, 1, true)
	m.Jcc(condNE, preAsciiMulti)
	m.LoadU8(r2, r1, 0)
	m.Store8(r3, 0, r2)
	m.Jmp(preAsciiCopied)

	m.Bind(preAsciiMulti)
	preLt8 := m.NewLabel()
	preLt4 := m.NewLabel()
	m.OpImm(aluCmp, r7, 8, true)
	m.Jcc(condB, preLt8)
	preLp8 := m.NewLabel()
	preTl8 := m.NewLabel()
	m.Bind(preLp8)
	m.OpImm(aluCmp, r7, 8, true)
	m.Jcc(condBE, preTl8)
	m.Load(r2, r1, 0)
	m.Store(r3, 0, r2)
	m.OpImm(aluAdd, r3, 8, true)
	m.OpImm(aluAdd, r1, 8, true)
	m.OpImm(aluSub, r7, 8, true)
	m.Jmp(preLp8)
	m.Bind(preTl8)
	m.Op(aluAdd, r1, r7, true)
	m.Op(aluAdd, r3, r7, true)
	m.Load(r2, r1, -8)
	m.Store(r3, -8, r2)
	m.Jmp(preAsciiCopied)

	m.Bind(preLt8)
	m.OpImm(aluCmp, r7, 4, true)
	m.Jcc(condB, preLt4)
	m.LoadU32(r2, r1, 0)
	m.Store32(r3, 0, r2)
	m.Op(aluAdd, r1, r7, true)
	m.Op(aluAdd, r3, r7, true)
	m.LoadU32(r2, r1, -4)
	m.Store32(r3, -4, r2)
	m.Jmp(preAsciiCopied)

	m.Bind(preLt4)
	m.LoadU16(r2, r1, 0)
	m.Store16(r3, 0, r2)
	m.Op(aluAdd, r1, r7, true)
	m.Op(aluAdd, r3, r7, true)
	m.LoadU16(r2, r1, -2)
	m.Store16(r3, -2, r2)

	m.Bind(preAsciiCopied)
	// Update h.ByteLen and h.Length (and s if rope prefix builder).
	m.LoadU32(r2, r8, e.offStrByteLen)
	m.Op(aluAdd, r2, r0, false)
	m.Store32(r8, e.offStrByteLen, r2)
	m.LoadU32(r2, r8, e.offStrLength)
	m.Op(aluAdd, r2, r0, false)
	m.Store32(r8, e.offStrLength, r2)
	preAsciiDone := m.NewLabel()
	m.Op(aluCmp, r5, r8, true)
	m.Jcc(condE, preAsciiDone)
	m.LoadU32(r2, r5, e.offStrByteLen)
	m.Op(aluAdd, r2, r0, false)
	m.Store32(r5, e.offStrByteLen, r2)
	m.LoadU32(r2, r5, e.offStrLength)
	m.Op(aluAdd, r2, r0, false)
	m.Store32(r5, e.offStrLength, r2)
	m.Bind(preAsciiDone)
	e.emitStoreKeepResult(r10)
	m.Jmp(e.finishReturn)

	// General prefix path: UTF-8/Slice/Extern p or non-ASCII head.
	// r4=pPtr, r5=sPtr, r8=hPtr, r0=pByteLen, r2=cageBase.
	m.Bind(prefixGeneral)
	m.OpImm(aluCmp, r0, int32(e.strTailLongest), true)
	m.Jcc(condA, e.bailAdd)
	preNoSurr := m.NewLabel()
	m.LoadU16(r3, r4, e.offStrAux16)
	m.OpImm(aluTest, r3, int32(heap.StrFlagEndsHigh), false)
	m.Jcc(condE, preNoSurr)
	m.LoadU16(r3, r8, e.offStrAux16)
	m.OpImm(aluTest, r3, int32(heap.StrFlagStartsLow), false)
	m.Jcc(condNE, e.bailAdd)
	m.Bind(preNoSurr)

	m.MovRR(r7, r5)  // r7 = sPtr
	m.MovRR(r9, r8)  // r9 = hPtr
	m.MovRR(r10, r4) // r10 = pPtr
	m.MovRR(r3, r4)  // r3 = pPtr; r2 = cageBase
	preDataBack := m.NewLabel()
	m.LeaLabel(r8, preDataBack)
	m.Jmp(e.strDataSub)
	m.Bind(preDataBack)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.bailAdd)
	// r5 = pData, r7 = sPtr, r9 = hPtr, r10 = pPtr.
	m.LoadU32(r6, r10, e.offStrByteLen)
	m.LoadU32(r3, r9, e.offStrAux32)
	m.Op(aluSub, r3, r6, false)
	m.Store32(r9, e.offStrAux32, r3)
	m.Load(r4, r9, e.offExternData)
	m.Op(aluSub, r4, r6, true)
	m.Store(r9, e.offExternData, r4)
	preCopyBack := m.NewLabel()
	m.LeaLabel(r8, preCopyBack)
	m.Jmp(e.copyBytesSub)
	m.Bind(preCopyBack)

	m.LoadU32(r0, r10, e.offStrByteLen)
	m.LoadU32(r1, r10, e.offStrLength)
	m.LoadU16(r2, r10, e.offStrAux16)

	m.LoadU32(r3, r9, e.offStrByteLen)
	m.Op(aluAdd, r3, r0, false)
	m.Store32(r9, e.offStrByteLen, r3)
	m.LoadU32(r3, r9, e.offStrLength)
	m.Op(aluAdd, r3, r1, false)
	m.Store32(r9, e.offStrLength, r3)
	m.LoadU16(r3, r9, e.offStrAux16)
	m.MovRR(r4, r3)
	m.OpImm(aluAnd, r4, prefixKeepFlags, false)
	m.Op(aluAnd, r3, r2, false)
	m.OpImm(aluAnd, r3, flagASCII, false)
	m.Op(aluOr, r4, r3, false)
	m.MovRR(r3, r2)
	m.OpImm(aluAnd, r3, flagStartsLow, false)
	m.Op(aluOr, r4, r3, false)
	m.Store16(r9, e.offStrAux16, r4)

	preGenDone := m.NewLabel()
	m.Op(aluCmp, r7, r9, true)
	m.Jcc(condE, preGenDone)
	m.LoadU32(r3, r7, e.offStrByteLen)
	m.Op(aluAdd, r3, r0, false)
	m.Store32(r7, e.offStrByteLen, r3)
	m.LoadU32(r3, r7, e.offStrLength)
	m.Op(aluAdd, r3, r1, false)
	m.Store32(r7, e.offStrLength, r3)
	m.LoadU16(r3, r7, e.offStrAux16)
	m.MovRR(r4, r3)
	m.OpImm(aluAnd, r4, prefixKeepFlags, false)
	m.Op(aluAnd, r3, r2, false)
	m.OpImm(aluAnd, r3, flagASCII, false)
	m.Op(aluOr, r4, r3, false)
	m.MovRR(r3, r2)
	m.OpImm(aluAnd, r3, flagStartsLow, false)
	m.Op(aluOr, r4, r3, false)
	m.Store16(r7, e.offStrAux16, r4)

	m.Bind(preGenDone)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.LoadU32(r10, r2, e.offCtxGoArgs+16+e.offGoArgNum)
	e.emitStoreKeepResult(r10)
	m.Jmp(e.finishReturn)

	// =========================================================================
	// Path 2: GoOpOwned — strAppend(a, b) == r.concat(a, b)
	// =========================================================================
	m.Bind(ownedPath)
	// Require a is String.
	m.Load(r3, r7, e.offCtxGoArgs+e.offGoArgNum)
	e.emitUnboxString(r3, r9, r2, e.bailAdd) // r9 = aRef

	// Check b: String or exact int32.
	m.Load(r3, r7, e.offCtxGoArgs+16+e.offGoArgNum)
	ownedNum := m.NewLabel()
	m.MovRR(r10, r3)
	m.MovImm(r2, e.stringBits)
	m.Op(aluXor, r10, r2, true)
	m.MovRR(r2, r10)
	m.ShiftImm(shiftRight, r2, 32, true)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condNE, ownedNum)
	m.MovImm(r11, 1) // usePairMemo = 1
	m.Jmp(strPairCheck)

	// --- Owned String + exact int32 ---
	m.Bind(ownedNum)
	e.emitTryInt32(r3, e.bailAdd)
	// Max length check: a.length <= maxStringLength - 64.
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r3, r9, r2)
	m.LoadU32(r2, r3, e.offStrLength)
	m.MovImm(r3, e.maxStringLength-64)
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condA, e.bailAdd)
	// Format int32 into ss.numBuf[0][16].
	m.Lea(r5, rS, e.offSsNumBuf+16)
	ownNumFmt := m.NewLabel()
	m.LeaLabel(r8, ownNumFmt)
	m.Jmp(e.formatInt32Sub)
	m.Bind(ownNumFmt)
	// r4 = dptr, r5 = dlen (1..11). Save dlen in saveTotal.
	m.Store(rS, e.offSsSaveTotal, r5)
	m.StoreImm(rS, e.offSsSaveFlags, 0) // numFirst = 0
	m.Jmp(strIntCommon)

	// =========================================================================
	// Path 3: Plain non-owned GoStubAdd
	// =========================================================================
	m.Bind(plainPath)
	m.Load(r3, r7, e.offCtxGoArgs+e.offGoArgNum)
	m.Load(r4, r7, e.offCtxGoArgs+16+e.offGoArgNum)
	plainANotStr := m.NewLabel()
	plainBNotStr := m.NewLabel()
	m.MovRR(r9, r3)
	m.MovImm(r2, e.stringBits)
	m.Op(aluXor, r9, r2, true)
	m.MovRR(r5, r9)
	m.ShiftImm(shiftRight, r5, 32, true)
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condNE, plainANotStr)

	m.MovRR(r10, r4)
	m.Op(aluXor, r10, r2, true)
	m.MovRR(r5, r10)
	m.ShiftImm(shiftRight, r5, 32, true)
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condNE, plainBNotStr)

	m.MovImm(r11, 0) // usePairMemo = 0
	m.Jmp(strPairCheck)

	// --- Plain String + exact int32 ---
	m.Bind(plainBNotStr)
	e.emitTryInt32(r4, e.bailAdd)
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r3, r9, r2)
	m.LoadU32(r2, r3, e.offStrLength)
	m.MovImm(r3, e.maxStringLength-64)
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condA, e.bailAdd)
	m.Lea(r5, rS, e.offSsNumBuf+16)
	plNumFmtR := m.NewLabel()
	m.LeaLabel(r8, plNumFmtR)
	m.Jmp(e.formatInt32Sub)
	m.Bind(plNumFmtR)
	m.Store(rS, e.offSsSaveTotal, r5)
	m.StoreImm(rS, e.offSsSaveFlags, 0) // numFirst = 0
	m.Jmp(strIntCommon)

	// --- Plain exact int32 + String ---
	m.Bind(plainANotStr)
	e.emitUnboxString(r4, r9, r2, e.bailAdd) // r9 = sRef (GoArgs[1])
	e.emitTryInt32(r3, e.bailAdd)
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r3, r9, r2)
	m.LoadU32(r2, r3, e.offStrLength)
	m.MovImm(r3, e.maxStringLength-64)
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condA, e.bailAdd)
	m.Lea(r5, rS, e.offSsNumBuf+16)
	plNumFmtL := m.NewLabel()
	m.LeaLabel(r8, plNumFmtL)
	m.Jmp(e.formatInt32Sub)
	m.Bind(plNumFmtL)
	m.Store(rS, e.offSsSaveTotal, r5)
	m.StoreImm(rS, e.offSsSaveFlags, 1<<4) // numFirst = 1
	m.Jmp(strIntCommon)

	// =========================================================================
	// Shared String + String dispatch (r9 = aRef, r10 = bRef, r11 = usePairMemo)
	// =========================================================================
	m.Bind(strPairCheck)
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r4, r9, r2)  // r4 = aPtr
	e.emitDerefRef(r5, r10, r2) // r5 = bPtr

	// Empty operand checks.
	m.LoadU32(r0, r4, e.offStrLength)
	pairANonEmpty := m.NewLabel()
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condNE, pairANonEmpty)
	e.emitStoreKeepResult(r10)
	m.Jmp(e.finishReturn)
	m.Bind(pairANonEmpty)

	m.LoadU32(r1, r5, e.offStrLength)
	pairBNonEmpty := m.NewLabel()
	m.Op(aluTest, r1, r1, false)
	m.Jcc(condNE, pairBNonEmpty)
	e.emitStoreKeepResult(r9)
	m.Jmp(e.finishReturn)
	m.Bind(pairBNonEmpty)

	// Max length & surrogate join checks.
	m.Op(aluAdd, r0, r1, true)
	m.MovImm(r3, e.maxStringLength-64)
	m.Op(aluCmp, r0, r3, true)
	m.Jcc(condA, e.bailAdd)
	pairNoSurr := m.NewLabel()
	m.LoadU16(r0, r4, e.offStrAux16)
	m.OpImm(aluTest, r0, int32(heap.StrFlagEndsHigh), false)
	m.Jcc(condE, pairNoSurr)
	m.LoadU16(r1, r5, e.offStrAux16)
	m.OpImm(aluTest, r1, int32(heap.StrFlagStartsLow), false)
	m.Jcc(condNE, e.bailAdd)
	m.Bind(pairNoSurr)

	// Total bytes >= ropeThreshold -> ropePairAlloc.
	m.LoadU32(r0, r4, e.offStrByteLen)
	m.LoadU32(r1, r5, e.offStrByteLen)
	m.Op(aluAdd, r0, r1, true) // r0 = totalBytes
	m.OpImm(aluCmp, r0, int32(e.ropeThreshold), true)
	m.Jcc(condAE, ropePairAlloc)
	m.Store(rS, e.offSsSaveTotal, r0)

	// Short flat (< 64 bytes): both operands must be flat (non-ConsString).
	// Resolve a's and b's byte pointers into ss.partPtr[0..1] (inline fast path
	// for KindFlatASCIIString, strDataSub for UTF-8/Slice/Extern/Thin).
	m.MovRR(r7, r5) // save bPtr in r7 across strDataSub
	pAGotData := m.NewLabel()
	pASlowData := m.NewLabel()
	m.LoadU8(r0, r4, e.offStrKind)
	m.OpImm(aluCmp, r0, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condNE, pASlowData)
	m.Lea(r5, r4, heap.StringHdrSize)
	m.Jmp(pAGotData)
	m.Bind(pASlowData)
	m.MovRR(r3, r4) // r3 = aPtr; r2 = cageBase
	pADataBack := m.NewLabel()
	m.LeaLabel(r8, pADataBack)
	m.Jmp(e.strDataSub)
	m.Bind(pADataBack)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.bailAdd)
	e.emitLoadCageBase(r2)
	m.Bind(pAGotData)
	m.Store(rS, e.offSsPartPtr, r5) // partPtr[0] = aData

	pBGotData := m.NewLabel()
	pBSlowData := m.NewLabel()
	m.LoadU8(r0, r7, e.offStrKind)
	m.OpImm(aluCmp, r0, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condNE, pBSlowData)
	m.Lea(r5, r7, heap.StringHdrSize)
	m.Jmp(pBGotData)
	m.Bind(pBSlowData)
	m.MovRR(r3, r7) // r3 = bPtr; r2 = cageBase
	pBDataBack := m.NewLabel()
	m.LeaLabel(r8, pBDataBack)
	m.Jmp(e.strDataSub)
	m.Bind(pBDataBack)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.bailAdd)
	m.Bind(pBGotData)
	m.Store(rS, e.offSsPartPtr+8, r5) // partPtr[1] = bData

	// Check pairMemo eligibility: usePairMemo != 0 && a.ascii && b.ascii &&
	// !a.building && !b.building.
	m.Op(aluTest, r11, r11, false)
	m.Jcc(condE, flatPairAlloc)
	m.LoadU16(r0, r4, e.offStrAux16)
	m.LoadU16(r1, r7, e.offStrAux16)
	m.MovRR(r2, r0)
	m.Op(aluAnd, r2, r1, false)
	m.OpImm(aluTest, r2, int32(heap.StrFlagASCII), false)
	m.Jcc(condE, flatPairAlloc)
	m.Op(aluOr, r0, r1, false)
	m.OpImm(aluTest, r0, int32(heap.StrFlagBuilding), false)
	m.Jcc(condNE, flatPairAlloc)

	// Check r.concats (*pairMemo) / r.concatCount.
	m.Load(r3, rS, e.offSsRt)
	m.Load(r7, r3, e.offRtConcats) // r7 = *pairMemo
	pairMemoPresent := m.NewLabel()
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condNE, pairMemoPresent)
	m.LoadU32(r4, r3, e.offRtConcatCount)
	m.OpImm(aluCmp, r4, int32(e.pairMemoAfter), false)
	pairMemoAlloc := m.NewLabel()
	m.Jcc(condAE, pairMemoAlloc)
	m.OpImm(aluAdd, r4, 1, false)
	m.Store32(r3, e.offRtConcatCount, r4)
	m.Jmp(flatPairAlloc)

	m.Bind(pairMemoAlloc)
	e.emitCallRefillImm(e.jitStrRefillPair)
	// Reload r9=aRef, r10=bRef after refill.
	m.Load(r2, rS, e.offSsSaveCtx)
	m.LoadU32(r9, r2, e.offCtxGoArgs+e.offGoArgNum)
	m.LoadU32(r10, r2, e.offCtxGoArgs+16+e.offGoArgNum)
	m.Load(r3, rS, e.offSsRt)
	m.Load(r7, r3, e.offRtConcats)
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, flatPairAlloc)

	m.Bind(pairMemoPresent)
	// If m.gate.skip != 0: decrement and allocate flat directly.
	m.LoadU32(r2, r7, e.offPairGate+e.offGateSkip)
	pairGateOn := m.NewLabel()
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condE, pairGateOn)
	m.OpImm(aluSub, r2, 1, false)
	m.Store32(r7, e.offPairGate+e.offGateSkip, r2)
	m.Jmp(flatPairAlloc)

	m.Bind(pairGateOn)
	// Check m.recentGate.skip: if 0, check m.recent[0] and m.recent[1].
	m.LoadU32(r2, r7, e.offPairRecentGate+e.offGateSkip)
	pairRecCheck := m.NewLabel()
	pairRecDone := m.NewLabel()
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condE, pairRecCheck)
	m.OpImm(aluSub, r2, 1, false)
	m.Store32(r7, e.offPairRecentGate+e.offGateSkip, r2)
	m.Jmp(pairRecDone)

	m.Bind(pairRecCheck)
	// Loop idx = 0..1 over m.recent[idx] ({a, b, s String}).
	// r7 = *pairMemo, r9 = aRef, r10 = bRef, r11 = &m.recent[idx], r1 = idx.
	m.MovImm(r1, 0)
	m.Lea(r11, r7, e.offPairRecent)
	pairRecLoop := m.NewLabel()
	pairRecHit := m.NewLabel()
	pairRecMiss := m.NewLabel()
	pairRecNext := m.NewLabel()
	m.Bind(pairRecLoop)
	m.LoadU32(r2, r11, e.offPRecentA)
	m.Op(aluCmp, r2, r9, false)
	m.Jcc(condNE, pairRecNext)
	m.LoadU32(r3, r11, e.offPRecentB)
	m.Op(aluCmp, r3, r10, false)
	m.Jcc(condNE, pairRecNext)
	m.LoadU32(r3, r11, e.offPRecentS)
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condNE, pairRecHit)

	m.Bind(pairRecNext)
	m.OpImm(aluAdd, r1, 1, true)
	m.OpImm(aluCmp, r1, 2, true)
	m.Jcc(condAE, pairRecMiss)
	m.OpImm(aluAdd, r11, int32(e.sizePairRecent), true)
	m.Jmp(pairRecLoop)

	m.Bind(pairRecHit)
	m.LoadU32(r2, r7, e.offPairRecentGate+e.offGateHits)
	m.OpImm(aluAdd, r2, 1, false)
	m.Store32(r7, e.offPairRecentGate+e.offGateHits, r2)
	m.LoadU32(r2, r7, e.offPairGate+e.offGateHits)
	m.OpImm(aluAdd, r2, 1, false)
	m.Store32(r7, e.offPairGate+e.offGateHits, r2)
	e.emitStoreKeepResult(r3)
	m.Jmp(e.finishReturn)

	m.Bind(pairRecMiss)
	e.emitMemoGateMiss(r7, e.offPairRecentGate)

	// Assemble a + b into ss.tmp[0..n) and hash with memoHashSub.
	m.Bind(pairRecDone)
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r3, r9, r2)
	m.LoadU32(r6, r3, e.offStrByteLen)
	m.Load(r5, rS, e.offSsPartPtr)
	m.Lea(r4, rS, e.offSsTmp)
	pmCpA := m.NewLabel()
	m.LeaLabel(r8, pmCpA)
	m.Jmp(e.copyBytesSub)
	m.Bind(pmCpA)
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r3, r10, r2)
	m.LoadU32(r6, r3, e.offStrByteLen)
	m.Load(r5, rS, e.offSsPartPtr+8)
	pmCpB := m.NewLabel()
	m.LeaLabel(r8, pmCpB)
	m.Jmp(e.copyBytesSub)
	m.Bind(pmCpB)

	m.Lea(r4, rS, e.offSsTmp)
	m.Load(r5, rS, e.offSsSaveTotal)
	pmHashBack := m.NewLabel()
	m.LeaLabel(r8, pmHashBack)
	m.Jmp(e.memoHashSub)
	m.Bind(pmHashBack)
	// r0 = hash; save hash in ss.saveSlot (set = h >> 57, tag = uint16(h >> 16)).
	m.Store(rS, e.offSsSaveSlot, r0)

	// Probe m.tags[set][0..3] and m.strs[set][0..3] ([128][4]String, 4B each).
	// r7 = *pairMemo, r9 = set, r10 = tag, r11 = way (0..3).
	m.Load(r2, rS, e.offSsRt)
	m.Load(r7, r2, e.offRtConcats)
	m.MovRR(r9, r0)
	m.ShiftImm(shiftRight, r9, uint8(64-e.pairMemoBits), true) // set (0..127)
	m.MovRR(r10, r0)
	m.ShiftImm(shiftRight, r10, 16, true)
	m.OpImm(aluAnd, r10, 0xffff, true) // tag (uint16)

	m.MovImm(r11, 0)
	pmWayLoop := m.NewLabel()
	pmWayMiss := m.NewLabel()
	pmWayNext := m.NewLabel()
	m.Bind(pmWayLoop)
	m.OpImm(aluCmp, r11, int32(e.pairMemoWays), true)
	m.Jcc(condAE, pmWayMiss)
	// tagAddr = m + offPairTags + set*8 + way*2.
	m.MovRR(r2, r9)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.Op(aluAdd, r2, r7, true)
	m.MovRR(r3, r11)
	m.ShiftImm(shiftLeft, r3, 1, true)
	m.Op(aluAdd, r2, r3, true)
	m.LoadU16(r2, r2, e.offPairTags)
	m.Op(aluCmp, r2, r10, false)
	m.Jcc(condNE, pmWayNext)
	// strAddr = m + offPairStrs + set*16 + way*4.
	m.MovRR(r2, r9)
	m.ShiftImm(shiftLeft, r2, 4, true)
	m.Op(aluAdd, r2, r7, true)
	m.MovRR(r3, r11)
	m.ShiftImm(shiftLeft, r3, 2, true)
	m.Op(aluAdd, r2, r3, true)
	m.LoadU32(r1, r2, e.offPairStrs) // r1 = candRef (uint32)
	m.Op(aluTest, r1, r1, false)
	m.Jcc(condE, pmWayNext)
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r3, r1, r2) // r3 = candPtr
	m.LoadU32(r0, r3, e.offStrByteLen)
	m.Load(r6, rS, e.offSsSaveTotal)
	m.Op(aluCmp, r0, r6, true)
	m.Jcc(condNE, pmWayNext)
	// Resolve cand bytes into r5 (fast path for KindFlatASCIIString).
	pmGotData := m.NewLabel()
	pmSlowData := m.NewLabel()
	m.LoadU8(r0, r3, e.offStrKind)
	m.OpImm(aluCmp, r0, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condNE, pmSlowData)
	m.Lea(r5, r3, heap.StringHdrSize)
	m.Jmp(pmGotData)
	m.Bind(pmSlowData)
	pmDataBack := m.NewLabel()
	m.LeaLabel(r8, pmDataBack)
	m.Jmp(e.strDataSub)
	m.Bind(pmDataBack)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, pmWayNext)
	m.Bind(pmGotData)
	m.Lea(r4, rS, e.offSsTmp)
	m.Load(r6, rS, e.offSsSaveTotal)
	pmEqBack := m.NewLabel()
	m.LeaLabel(r8, pmEqBack)
	m.Jmp(e.eqBytesSub)
	m.Bind(pmEqBack)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condNE, pmWayNext)

	// pairMemo HIT! Increment m.gate.hits, store candRef in ctx.Keep, update m.recent, return.
	m.LoadU32(r2, r7, e.offPairGate+e.offGateHits)
	m.OpImm(aluAdd, r2, 1, false)
	m.Store32(r7, e.offPairGate+e.offGateHits, r2)
	e.emitStoreKeepResult(r1)
	pmKeepRecent := m.NewLabel()
	m.Jmp(pmKeepRecent)

	m.Bind(pmWayNext)
	m.OpImm(aluAdd, r11, 1, true)
	m.Jmp(pmWayLoop)

	// pairMemo MISS: allocate flat ASCII String from strPools[cls] (0..3), copy ss.tmp,
	// store into m.tags[set][way] / m.strs[set][way], update m.gate.miss(), update m.recent.
	m.Bind(pmWayMiss)
	m.Load(r2, rS, e.offSsSaveTotal)
	m.OpImm(aluSub, r2, 1, true)
	m.ShiftImm(shiftRight, r2, 4, true) // cls = (n-1) >> 4 (0..3 since n < 64)
	m.Store(rS, e.offSsSaveFlags, r2)
	m.Lea(r3, rS, e.offSsStrPools)
	m.LoadIdx64(r9, r3, r2)
	pmNeedRefill := m.NewLabel()
	pmPoolHave := m.NewLabel()
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, pmNeedRefill)
	m.Load(r10, r9, e.offPoolCount)
	m.Op(aluTest, r10, r10, true)
	m.Jcc(condNE, pmPoolHave)

	m.Bind(pmNeedRefill)
	m.OpImm(aluAdd, r2, int32(e.jitStrRefill0), true)
	e.emitCallRefill(r2)
	m.Load(r2, rS, e.offSsSaveFlags)
	m.Lea(r3, rS, e.offSsStrPools)
	m.LoadIdx64(r9, r3, r2)
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, e.bailAdd)
	m.Load(r10, r9, e.offPoolCount)
	m.Op(aluTest, r10, r10, true)
	m.Jcc(condE, e.bailAdd)

	m.Bind(pmPoolHave)
	e.emitPeekPoolRef(r3, r9) // r3 = outRef
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r10, r3, r2) // r10 = outPtr
	m.Lea(r4, r10, heap.StringHdrSize)
	m.Lea(r5, rS, e.offSsTmp)
	m.Load(r6, rS, e.offSsSaveTotal)
	pmAllocCp := m.NewLabel()
	m.LeaLabel(r8, pmAllocCp)
	m.Jmp(e.copyBytesSub)
	m.Bind(pmAllocCp)
	m.Load(r2, rS, e.offSsSaveTotal)
	m.Store32(r10, e.offStrLength, r2)
	m.Store32(r10, e.offStrByteLen, r2)
	m.MovImm(r2, uint64(heap.StrFlagASCII))
	m.Store16(r10, e.offStrAux16, r2)
	m.MovImm(r2, 0)
	m.Store32(r10, e.offStrAux32, r2)

	// Store outRef in ctx.Keep, then pop pool.
	e.emitStoreKeepResult(r3)
	e.emitPopPoolRef(r9)

	// Store m.tags[set][way] = tag, m.strs[set][way] = outRef (way = m.gate.misses & 3),
	// then call m.gate.miss().
	m.Load(r2, rS, e.offSsRt)
	m.Load(r7, r2, e.offRtConcats)
	m.Load(r0, rS, e.offSsSaveSlot) // hash
	m.MovRR(r9, r0)
	m.ShiftImm(shiftRight, r9, uint8(64-e.pairMemoBits), true) // set
	m.MovRR(r10, r0)
	m.ShiftImm(shiftRight, r10, 16, true)
	m.OpImm(aluAnd, r10, 0xffff, true) // tag
	m.LoadU32(r11, r7, e.offPairGate+e.offGateMisses)
	m.OpImm(aluAnd, r11, int32(e.pairMemoWays-1), true) // way

	// Store tag: m + offPairTags + set*8 + way*2.
	m.MovRR(r2, r9)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.Op(aluAdd, r2, r7, true)
	m.MovRR(r3, r11)
	m.ShiftImm(shiftLeft, r3, 1, true)
	m.Op(aluAdd, r2, r3, true)
	m.Store16(r2, e.offPairTags, r10)

	// Store m.strs[set][way] = outRef (uint32, no Go write barrier).
	e.emitLoadKeepResultRef(r1)
	m.MovRR(r2, r9)
	m.ShiftImm(shiftLeft, r2, 4, true)
	m.Op(aluAdd, r2, r7, true)
	m.MovRR(r3, r11)
	m.ShiftImm(shiftLeft, r3, 2, true)
	m.Op(aluAdd, r2, r3, true)
	m.Store32(r2, e.offPairStrs, r1)

	e.emitMemoGateMiss(r7, e.offPairGate)

	// --- pairMemo.keepRecent(a, b, out) ---
	m.Bind(pmKeepRecent)
	m.Load(r2, rS, e.offSsRt)
	m.Load(r7, r2, e.offRtConcats)
	m.LoadU32(r2, r7, e.offPairRecentGate+e.offGateSkip)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.finishReturn)

	// idx = m.recentNext & 1; m.recentNext++; c = &m.recent[idx].
	m.LoadU32(r3, r7, e.offPairRecentNext)
	m.MovRR(r4, r3)
	m.OpImm(aluAdd, r3, 1, false)
	m.Store32(r7, e.offPairRecentNext, r3)
	m.OpImm(aluAnd, r4, 1, true)
	m.ImulImm(r4, r4, int32(e.sizePairRecent))
	m.Op(aluAdd, r4, r7, true)

	m.Load(r2, rS, e.offSsSaveCtx)
	m.LoadU32(r9, r2, e.offCtxGoArgs+e.offGoArgNum)
	m.LoadU32(r10, r2, e.offCtxGoArgs+16+e.offGoArgNum)
	e.emitLoadKeepResultRef(r1)
	m.Store32(r4, e.offPairRecent+e.offPRecentA, r9)
	m.Store32(r4, e.offPairRecent+e.offPRecentB, r10)
	m.Store32(r4, e.offPairRecent+e.offPRecentS, r1)
	m.Jmp(e.finishReturn)

	// =========================================================================
	// Shared Helper A: flatPairAlloc
	// Allocates flat pooled String (< 64 bytes) for GoArgs[0](str) + GoArgs[1](str).
	// Entry: GoArgs[0..1] are verified flat non-empty strings with
	// a.ByteLen + b.ByteLen < 64 and data ptrs in ss.partPtr[0..1].
	// =========================================================================
	m.Bind(flatPairAlloc)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.LoadU32(r9, r2, e.offCtxGoArgs+e.offGoArgNum)
	m.LoadU32(r10, r2, e.offCtxGoArgs+16+e.offGoArgNum)
	m.Load(r2, r2, e.offCtxCageBase)
	e.emitDerefRef(r4, r9, r2)  // aPtr
	e.emitDerefRef(r5, r10, r2) // bPtr

	// Compute output flags (bits 0..2), totalBytes, totalUnits, and pool class.
	m.LoadU16(r0, r4, e.offStrAux16)
	m.LoadU16(r1, r5, e.offStrAux16)
	m.MovRR(r7, r0)
	m.Op(aluAnd, r7, r1, false)
	m.OpImm(aluAnd, r7, flagASCII, false)
	m.OpImm(aluAnd, r0, flagStartsLow, false)
	m.Op(aluOr, r7, r0, false)
	m.OpImm(aluAnd, r1, flagEndsHigh, false)
	m.Op(aluOr, r7, r1, false)

	m.LoadU32(r2, r4, e.offStrLength)
	m.LoadU32(r3, r5, e.offStrLength)
	m.Op(aluAdd, r2, r3, true)
	m.Store(rS, e.offSsSaveUnits, r2)

	m.LoadU32(r2, r4, e.offStrByteLen)
	m.LoadU32(r3, r5, e.offStrByteLen)
	m.Op(aluAdd, r2, r3, true)
	m.Store(rS, e.offSsSaveTotal, r2)
	// UTF-8 needs +8 bytes for FlatUTF8DataOffset (max 63+8=71 -> cls 0..4).
	fpNeedOK := m.NewLabel()
	m.OpImm(aluTest, r7, flagASCII, false)
	m.Jcc(condNE, fpNeedOK)
	m.OpImm(aluAdd, r2, heap.FlatUTF8DataOffset-heap.StringHdrSize, true)
	m.Bind(fpNeedOK)
	m.OpImm(aluSub, r2, 1, true)
	m.ShiftImm(shiftRight, r2, 4, true) // cls (0..4)
	m.MovRR(r3, r2)
	m.ShiftImm(shiftLeft, r3, flagClassShift, true)
	m.Op(aluOr, r7, r3, true)
	m.Store(rS, e.offSsSaveFlags, r7)

	m.Lea(r3, rS, e.offSsStrPools)
	m.LoadIdx64(r7, r3, r2)
	fpNeedRefill := m.NewLabel()
	fpHavePool := m.NewLabel()
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, fpNeedRefill)
	m.Load(r11, r7, e.offPoolCount)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condNE, fpHavePool)

	m.Bind(fpNeedRefill)
	m.OpImm(aluAdd, r2, int32(e.jitStrRefill0), true)
	e.emitCallRefill(r2)
	m.Load(r2, rS, e.offSsSaveFlags)
	m.ShiftImm(shiftRight, r2, flagClassShift, true)
	m.OpImm(aluAnd, r2, 7, true)
	m.Lea(r3, rS, e.offSsStrPools)
	m.LoadIdx64(r7, r3, r2)
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, e.bailAdd)
	m.Load(r11, r7, e.offPoolCount)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, e.bailAdd)

	m.Bind(fpHavePool)
	e.emitPeekPoolRef(r11, r7) // r11 = outRef
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r7, r11, r2) // r7 = outPtr

	// Reload aPtr (r9), bPtr (r10) for lengths.
	m.Load(r3, rS, e.offSsSaveCtx)
	m.LoadU32(r9, r3, e.offCtxGoArgs+e.offGoArgNum)
	m.LoadU32(r10, r3, e.offCtxGoArgs+16+e.offGoArgNum)
	e.emitDerefRef(r9, r9, r2)
	e.emitDerefRef(r10, r10, r2)

	// Copy a then b into out's inline bytes (+16 for ASCII, +24 for UTF-8).
	m.Load(r3, rS, e.offSsSaveFlags)
	m.Lea(r4, r7, heap.StringHdrSize)
	fpDstOK := m.NewLabel()
	m.OpImm(aluTest, r3, flagASCII, false)
	m.Jcc(condNE, fpDstOK)
	m.Lea(r4, r7, heap.FlatUTF8DataOffset)
	m.Bind(fpDstOK)
	m.Load(r5, rS, e.offSsPartPtr)
	m.LoadU32(r6, r9, e.offStrByteLen)
	fpCpA := m.NewLabel()
	m.LeaLabel(r8, fpCpA)
	m.Jmp(e.copyBytesSub)
	m.Bind(fpCpA)
	m.Load(r5, rS, e.offSsPartPtr+8)
	m.LoadU32(r6, r10, e.offStrByteLen)
	fpCpB := m.NewLabel()
	m.LeaLabel(r8, fpCpB)
	m.Jmp(e.copyBytesSub)
	m.Bind(fpCpB)

	// Write StringHeader metadata on outPtr (r7).
	m.Load(r3, rS, e.offSsSaveFlags)
	m.MovRR(r2, r3)
	m.OpImm(aluAnd, r2, flagASCII|flagEndsHigh|flagStartsLow, false)
	m.Store16(r7, e.offStrAux16, r2)
	m.MovImm(r2, 0)
	m.Store32(r7, e.offStrAux32, r2)
	m.Load(r2, rS, e.offSsSaveUnits)
	m.Store32(r7, e.offStrLength, r2)
	m.Load(r2, rS, e.offSsSaveTotal)
	m.Store32(r7, e.offStrByteLen, r2)
	fpIsASCII := m.NewLabel()
	m.OpImm(aluTest, r3, flagASCII, false)
	m.Jcc(condNE, fpIsASCII)
	m.MovImm(r2, uint64(heap.KindFlatUTF8String))
	m.Store8(r7, e.offStrKind, r2)
	m.StoreImm(r7, heap.StringHdrSize, 0) // Units16 = RefNull
	m.Bind(fpIsASCII)

	// Store outRef in ctx.Keep, then pop strPools[cls].
	e.emitStoreKeepResult(r11)
	m.Load(r7, rS, e.offSsSaveFlags)
	m.ShiftImm(shiftRight, r7, flagClassShift, true)
	m.OpImm(aluAnd, r7, 7, true)
	m.Lea(r2, rS, e.offSsStrPools)
	m.LoadIdx64(r9, r2, r7)
	e.emitPopPoolRef(r9)
	m.Jmp(e.finishReturn)

	// =========================================================================
	// Shared Helper B: ropePairAlloc
	// Allocates 24B ConsStringObj from ss.ropePool for GoArgs[0](str)+GoArgs[1](str).
	// =========================================================================
	m.Bind(ropePairAlloc)
	e.emitAcquireRope(e.bailAdd) // r3 = ropeRef, r1 = ropePtr

	m.Load(r2, rS, e.offSsSaveCtx)
	m.LoadU32(r9, r2, e.offCtxGoArgs+e.offGoArgNum)
	m.LoadU32(r10, r2, e.offCtxGoArgs+16+e.offGoArgNum)
	m.Load(r2, r2, e.offCtxCageBase)
	e.emitDerefRef(r4, r9, r2)  // aPtr
	e.emitDerefRef(r5, r10, r2) // bPtr

	// Populate ConsStringObj header & Left/Right Refs (rope is young or logged).
	m.LoadU32(r0, r4, e.offStrLength)
	m.LoadU32(r6, r5, e.offStrLength)
	m.Op(aluAdd, r0, r6, true)
	m.Store32(r1, e.offStrLength, r0)

	m.LoadU32(r0, r4, e.offStrByteLen)
	m.LoadU32(r6, r5, e.offStrByteLen)
	m.Op(aluAdd, r0, r6, true)
	m.Store32(r1, e.offStrByteLen, r0)

	m.LoadU16(r0, r4, e.offStrAux16)
	m.LoadU16(r6, r5, e.offStrAux16)
	m.MovRR(r2, r0)
	m.Op(aluAnd, r2, r6, false)
	m.OpImm(aluAnd, r2, flagASCII, false)
	m.OpImm(aluAnd, r0, flagStartsLow, false)
	m.Op(aluOr, r2, r0, false)
	m.OpImm(aluAnd, r6, flagEndsHigh, false)
	m.Op(aluOr, r2, r6, false)
	m.Store16(r1, e.offStrAux16, r2)
	m.MovImm(r2, 0)
	m.Store32(r1, e.offStrAux32, r2)
	m.Store32(r1, e.offConsLeft, r9)
	m.Store32(r1, e.offConsRight, r10)

	// Store ropeRef in ctx.Keep, then pop ropePool.
	e.emitStoreKeepResult(r3)
	m.Load(r9, rS, e.offSsRopePool)
	e.emitPopPoolRef(r9)
	m.Jmp(e.finishReturn)

	// =========================================================================
	// Shared Helper C: strIntCommon
	// String + formatted int32 (in numBuf[0][16-dlen..16)).
	// Entry: r9=sRef, ss.saveTotal=dlen (1..11),
	//        ss.saveFlags: bit4 = numFirst.
	// =========================================================================
	m.Bind(strIntCommon)
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r3, r9, r2) // r3 = sPtr
	m.LoadU32(r0, r3, e.offStrByteLen)
	m.Load(r1, rS, e.offSsSaveTotal)
	m.Op(aluAdd, r0, r1, true) // totalBytes = s.ByteLen + dlen
	siRope := m.NewLabel()
	m.OpImm(aluCmp, r0, int32(e.ropeThreshold), true)
	m.Jcc(condAE, siRope)

	// --- Flat String + int32 (< 64 bytes) ---
	// Resolve s's data ptr (inline fast path for KindFlatASCIIString,
	// strDataSub for UTF-8/Slice/Extern/Thin; bails on short ConsString).
	siGotData := m.NewLabel()
	siSlowData := m.NewLabel()
	m.LoadU8(r1, r3, e.offStrKind)
	m.OpImm(aluCmp, r1, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condNE, siSlowData)
	m.Lea(r5, r3, heap.StringHdrSize)
	m.Jmp(siGotData)
	m.Bind(siSlowData)
	siDataBack := m.NewLabel()
	m.LeaLabel(r8, siDataBack)
	m.Jmp(e.strDataSub)
	m.Bind(siDataBack)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.bailAdd)
	m.Bind(siGotData)
	m.Store(rS, e.offSsPartPtr, r5) // partPtr[0] = sData

	m.Store(rS, e.offSsSaveUnits, r0) // save totalBytes in saveUnits
	// Compute output flags in bits 0..2 while keeping numFirst in bit 4:
	// ASCII = s.ASCII; if numFirst: startsLow=0, endsHigh=s.endsHigh;
	// else: startsLow=s.startsLow, endsHigh=0.
	m.Load(r7, rS, e.offSsSaveFlags) // bit4 = numFirst
	m.LoadU16(r1, r3, e.offStrAux16)
	m.MovRR(r2, r1)
	m.OpImm(aluAnd, r2, flagASCII, false)
	m.Op(aluOr, r7, r2, false)
	siFlagsNumFirst := m.NewLabel()
	siFlagsDone := m.NewLabel()
	m.OpImm(aluTest, r7, 1<<4, false)
	m.Jcc(condNE, siFlagsNumFirst)
	m.OpImm(aluAnd, r1, flagStartsLow, false)
	m.Op(aluOr, r7, r1, false)
	m.Jmp(siFlagsDone)
	m.Bind(siFlagsNumFirst)
	m.OpImm(aluAnd, r1, flagEndsHigh, false)
	m.Op(aluOr, r7, r1, false)
	m.Bind(siFlagsDone)

	// Compute pool class (0..4): UTF-8 needs +8 bytes.
	m.MovRR(r2, r0)
	siNeedOK := m.NewLabel()
	m.OpImm(aluTest, r7, flagASCII, false)
	m.Jcc(condNE, siNeedOK)
	m.OpImm(aluAdd, r2, heap.FlatUTF8DataOffset-heap.StringHdrSize, true)
	m.Bind(siNeedOK)
	m.OpImm(aluSub, r2, 1, true)
	m.ShiftImm(shiftRight, r2, 4, true) // cls (0..4)
	m.Store(rS, e.offSsSaveSlot, r2)    // save cls in saveSlot
	m.Store(rS, e.offSsSaveFlags, r7)

	m.Lea(r3, rS, e.offSsStrPools)
	m.LoadIdx64(r7, r3, r2)
	siNeedRefill := m.NewLabel()
	siHavePool := m.NewLabel()
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, siNeedRefill)
	m.Load(r11, r7, e.offPoolCount)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condNE, siHavePool)

	m.Bind(siNeedRefill)
	m.OpImm(aluAdd, r2, int32(e.jitStrRefill0), true)
	e.emitCallRefill(r2)
	m.Load(r2, rS, e.offSsSaveSlot)
	m.Lea(r3, rS, e.offSsStrPools)
	m.LoadIdx64(r7, r3, r2)
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, e.bailAdd)
	m.Load(r11, r7, e.offPoolCount)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, e.bailAdd)

	m.Bind(siHavePool)
	e.emitPeekPoolRef(r11, r7) // r11 = outRef
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r7, r11, r2) // r7 = outPtr

	// Compute dst = outPtr + 16 (ASCII) or +24 (UTF-8).
	m.Load(r10, rS, e.offSsSaveFlags)
	m.Lea(r4, r7, heap.StringHdrSize)
	siDstOK := m.NewLabel()
	m.OpImm(aluTest, r10, flagASCII, false)
	m.Jcc(condNE, siDstOK)
	m.Lea(r4, r7, heap.FlatUTF8DataOffset)
	m.Bind(siDstOK)

	// Reload sPtr depending on numFirst (bit4 of saveFlags).
	m.Load(r3, rS, e.offSsSaveCtx)
	siNumFirst := m.NewLabel()
	siCopyDone := m.NewLabel()
	m.OpImm(aluTest, r10, 1<<4, false)
	m.Jcc(condNE, siNumFirst)

	// Order: s + digits.
	m.LoadU32(r9, r3, e.offCtxGoArgs+e.offGoArgNum)
	e.emitDerefRef(r9, r9, r2) // sPtr
	m.Load(r5, rS, e.offSsPartPtr)
	m.LoadU32(r6, r9, e.offStrByteLen)
	siCpSL := m.NewLabel()
	m.LeaLabel(r8, siCpSL)
	m.Jmp(e.copyBytesSub)
	m.Bind(siCpSL)
	m.Load(r6, rS, e.offSsSaveTotal) // dlen
	m.Lea(r5, rS, e.offSsNumBuf+16)
	m.Op(aluSub, r5, r6, true) // dptr
	siCpDR := m.NewLabel()
	m.LeaLabel(r8, siCpDR)
	m.Jmp(e.copyBytesSub)
	m.Bind(siCpDR)
	m.Jmp(siCopyDone)

	// Order: digits + s.
	m.Bind(siNumFirst)
	m.LoadU32(r9, r3, e.offCtxGoArgs+16+e.offGoArgNum)
	e.emitDerefRef(r9, r9, r2) // sPtr
	m.Load(r6, rS, e.offSsSaveTotal)
	m.Lea(r5, rS, e.offSsNumBuf+16)
	m.Op(aluSub, r5, r6, true) // dptr
	siCpDL := m.NewLabel()
	m.LeaLabel(r8, siCpDL)
	m.Jmp(e.copyBytesSub)
	m.Bind(siCpDL)
	m.Load(r5, rS, e.offSsPartPtr)
	m.LoadU32(r6, r9, e.offStrByteLen)
	siCpSR := m.NewLabel()
	m.LeaLabel(r8, siCpSR)
	m.Jmp(e.copyBytesSub)
	m.Bind(siCpSR)

	m.Bind(siCopyDone)
	m.Load(r2, rS, e.offSsSaveUnits) // totalBytes
	m.Store32(r7, e.offStrByteLen, r2)
	m.LoadU32(r2, r9, e.offStrLength)
	m.Load(r3, rS, e.offSsSaveTotal) // dlen
	m.Op(aluAdd, r2, r3, true)
	m.Store32(r7, e.offStrLength, r2)
	m.Load(r3, rS, e.offSsSaveFlags)
	m.MovRR(r2, r3)
	m.OpImm(aluAnd, r2, flagASCII|flagEndsHigh|flagStartsLow, false)
	m.Store16(r7, e.offStrAux16, r2)
	m.MovImm(r2, 0)
	m.Store32(r7, e.offStrAux32, r2)
	siOutASCII := m.NewLabel()
	m.OpImm(aluTest, r3, flagASCII, false)
	m.Jcc(condNE, siOutASCII)
	m.MovImm(r2, uint64(heap.KindFlatUTF8String))
	m.Store8(r7, e.offStrKind, r2)
	m.StoreImm(r7, heap.StringHdrSize, 0) // Units16 = RefNull
	m.Bind(siOutASCII)

	// Store outRef in ctx.Keep, then pop strPools[cls].
	e.emitStoreKeepResult(r11)
	m.Load(r7, rS, e.offSsSaveSlot)
	m.Lea(r2, rS, e.offSsStrPools)
	m.LoadIdx64(r9, r2, r7)
	e.emitPopPoolRef(r9)
	m.Jmp(e.finishReturn)

	// --- Rope String + int32 (>= 64 bytes) ---
	// Ensure both strPools[0] (for dStr, <= 11B) and ropePool are non-empty first.
	m.Bind(siRope)
	m.Load(r2, rS, e.offSsStrPools)
	siRefill0 := m.NewLabel()
	siHave0 := m.NewLabel()
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, siRefill0)
	m.Load(r3, r2, e.offPoolCount)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, siHave0)
	m.Bind(siRefill0)
	e.emitCallRefillImm(e.jitStrRefill0)
	m.Load(r2, rS, e.offSsStrPools)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, e.bailAdd)
	m.Load(r3, r2, e.offPoolCount)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, e.bailAdd)
	m.Bind(siHave0)

	// Acquire a young (or logged) ConsStringObj from ropePool.
	e.emitAcquireRope(e.bailAdd) // r3 = ropeRef, r1 = ropePtr

	// Populate dStr = strPools[0].Refs[count-1] (ASCII flat string).
	// Re-check strPools[0].Count because a GC during emitAcquireRope's refill
	// drains idle pools other than ropePool.
	m.Load(r7, rS, e.offSsStrPools)
	m.Load(r2, r7, e.offPoolCount)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, e.bailAdd)
	e.emitPeekPoolRef(r10, r7) // r10 = dStrRef
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r7, r10, r2) // r7 = dStrPtr
	m.Lea(r4, r7, heap.StringHdrSize)
	m.Load(r6, rS, e.offSsSaveTotal) // dlen
	m.Lea(r5, rS, e.offSsNumBuf+16)
	m.Op(aluSub, r5, r6, true) // dptr
	siDCp := m.NewLabel()
	m.LeaLabel(r8, siDCp)
	m.Jmp(e.copyBytesSub)
	m.Bind(siDCp)
	m.Load(r2, rS, e.offSsSaveTotal)
	m.Store32(r7, e.offStrLength, r2)
	m.Store32(r7, e.offStrByteLen, r2)
	m.MovImm(r2, uint64(heap.StrFlagASCII))
	m.Store16(r7, e.offStrAux16, r2)
	m.MovImm(r2, 0)
	m.Store32(r7, e.offStrAux32, r2)

	// Wire ropePtr (r1) with sRef and dStrRef (r10) according to numFirst (bit4).
	m.Load(r11, rS, e.offSsSaveFlags)
	m.Load(r2, rS, e.offSsSaveCtx)
	siRopeNumFirst := m.NewLabel()
	siRopeWired := m.NewLabel()
	m.OpImm(aluTest, r11, 1<<4, false)
	m.Jcc(condNE, siRopeNumFirst)

	// Order: rope.Left = s (GoArgs[0]), rope.Right = dStr.
	m.LoadU32(r9, r2, e.offCtxGoArgs+e.offGoArgNum) // sRef
	m.Load(r2, r2, e.offCtxCageBase)
	e.emitDerefRef(r4, r9, r2) // sPtr
	m.Store32(r1, e.offConsLeft, r9)
	m.Store32(r1, e.offConsRight, r10)
	m.LoadU16(r2, r4, e.offStrAux16)
	m.OpImm(aluAnd, r2, flagASCII|flagStartsLow, false)
	m.Jmp(siRopeWired)

	// Order: rope.Left = dStr, rope.Right = s (GoArgs[1]).
	m.Bind(siRopeNumFirst)
	m.LoadU32(r9, r2, e.offCtxGoArgs+16+e.offGoArgNum) // sRef
	m.Load(r2, r2, e.offCtxCageBase)
	e.emitDerefRef(r4, r9, r2) // sPtr
	m.Store32(r1, e.offConsLeft, r10)
	m.Store32(r1, e.offConsRight, r9)
	m.LoadU16(r2, r4, e.offStrAux16)
	m.OpImm(aluAnd, r2, flagASCII|flagEndsHigh, false)

	m.Bind(siRopeWired)
	m.Store16(r1, e.offStrAux16, r2)
	m.MovImm(r2, 0)
	m.Store32(r1, e.offStrAux32, r2)
	m.LoadU32(r2, r4, e.offStrLength)
	m.Load(r5, rS, e.offSsSaveTotal)
	m.Op(aluAdd, r2, r5, true)
	m.Store32(r1, e.offStrLength, r2)
	m.LoadU32(r2, r4, e.offStrByteLen)
	m.Op(aluAdd, r2, r5, true)
	m.Store32(r1, e.offStrByteLen, r2)

	// Store ropeRef (r3) in ctx.Keep, then pop ropePool and strPools[0].
	e.emitStoreKeepResult(r3)
	m.Load(r9, rS, e.offSsRopePool)
	e.emitPopPoolRef(r9)
	m.Load(r9, rS, e.offSsStrPools)
	e.emitPopPoolRef(r9)
	m.Jmp(e.finishReturn)
}

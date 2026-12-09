package stringgen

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

// emitTryInt32 checks whether Val.Num in numReg is an exact int32 (excluding -0).
// On success, leaves signed int64 value in r4; on failure, jumps to fail.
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

// emitAddOperandOK jumps to fail unless the operand whose number word is
// at off in the context is a string or an exact int32 (emitTryInt32's):
// what RoutineAdd's plain path takes. Preserves rS, r0, r1, r2 and r3;
// writes r8 to r11, f0 and f1.
func (e *emitter) emitAddOperandOK(off int32, fail label) {
	m := e.m
	ok := m.NewLabel()
	m.Load(r8, rS, off)
	m.MovImm(r9, e.stringBits)
	m.Op(aluCmp, r8, r9, true)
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
// Handles GoOpPrefix (prependString), GoOpOwned (strAppend: strTail fast append,
// pairMemo, pooled flat, pooled rope), and non-owned String+String / String+int32 /
// int32+String (pooled flat and pooled rope).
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
	e.emitAddOperandOK(e.offCtxGoArgs+e.offValNum, e.bailAddEarly)
	e.emitAddOperandOK(e.offCtxGoArgs+16+e.offValNum, e.bailAddEarly)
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

	// Dispatch on st.Op flags (in high 32 bits): GoOpPrefix, then GoOpOwned, else plain add.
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
	// Path 1: GoOpPrefix — prepend flat string a onto writable strPrefix head b
	// =========================================================================
	m.Bind(prefixPath)
	m.MovImm(r2, e.stringBits)
	m.Load(r3, r7, e.offCtxGoArgs+e.offValNum)
	m.Op(aluCmp, r3, r2, true)
	m.Jcc(condNE, e.bailAdd)
	m.Load(r3, r7, e.offCtxGoArgs+16+e.offValNum)
	m.Op(aluCmp, r3, r2, true)
	m.Jcc(condNE, e.bailAdd)
	m.Load(r9, r7, e.offCtxGoArgs+e.offValRef)     // r9 = p (prefix)
	m.Load(r10, r7, e.offCtxGoArgs+16+e.offValRef) // r10 = s (target rope)

	// Length check: p.length + s.length <= maxStringLength.
	m.Load(r2, r9, e.offStrLength)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, e.bailAdd)
	m.Load(r3, r10, e.offStrLength)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, e.bailAdd)
	m.Op(aluAdd, r2, r3, true)
	m.MovImm(r3, e.maxStringLength)
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condA, e.bailAdd)

	// Verify p is flat and <= strTailLongest, no surrogate join.
	m.Load(r2, r9, e.offStrLeft)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condNE, e.bailAdd)
	m.Load(r6, r9, e.offStrS+8) // r6 = len(p.s)
	m.OpImm(aluCmp, r6, int32(e.strTailLongest), true)
	m.Jcc(condA, e.bailAdd)
	prefNoSurr := m.NewLabel()
	m.LoadU8(r2, r9, e.offStrEndsHigh)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condE, prefNoSurr)
	m.LoadU8(r2, r10, e.offStrStartsLow)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.bailAdd)
	m.Bind(prefNoSurr)

	// Verify s.building && !s.tailed && isPrefixRope(s).
	m.LoadU8(r2, r10, e.offStrBuilding)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condE, e.bailAdd)
	m.LoadU8(r2, r10, e.offStrTailed)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.bailAdd)
	m.Load(r11, r10, e.offStrLeft) // r11 = head (*strPrefix)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, e.bailAdd)
	m.LoadU8(r2, r11, e.offStrRopes)
	m.OpImm(aluCmp, r2, int32(e.strPrefixMark), false)
	m.Jcc(condNE, e.bailAdd)
	m.Lea(r2, r10, int32(e.sizeString))
	m.Op(aluCmp, r11, r2, true)
	m.Jcc(condNE, e.bailAdd)

	// Check room: newLen = len(head.s) + len(p.s) <= len(head.buf).
	m.Load(r2, r11, e.offStrS+8)
	m.Op(aluAdd, r2, r6, true) // r2 = newLen
	m.Load(r3, r11, e.offPrefixBuf+8)
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condA, e.bailAdd)
	m.Store(rS, e.offSsSaveTotal, r2)

	// Compute dst = head.buf.data + (len(head.buf) - newLen).
	m.Op(aluSub, r3, r2, true) // r3 = start
	m.Load(r4, r11, e.offPrefixBuf)
	m.Op(aluAdd, r4, r3, true) // r4 = dst
	m.MovRR(r7, r4)            // save dst in r7 across copy
	m.Load(r5, r9, e.offStrS)  // r5 = p.s.data
	prefMulti := m.NewLabel()
	prefCopied := m.NewLabel()
	m.OpImm(aluCmp, r6, 1, true)
	m.Jcc(condNE, prefMulti)
	m.LoadU8(r2, r5, 0)
	m.Store8(r4, 0, r2)
	m.Jmp(prefCopied)
	m.Bind(prefMulti)
	prefCpBack := m.NewLabel()
	m.LeaLabel(r8, prefCpBack)
	m.Jmp(e.copyBytesSub)
	m.Bind(prefCpBack)
	m.Bind(prefCopied)

	// Update head.s.data = dst via storeRef (pointer field changes!).
	m.Lea(r0, r11, e.offStrS)
	e.emitStorePtr(r0, r7)

	// Reload p, s, head and update lengths & flags.
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r9, r2, e.offCtxGoArgs+e.offValRef)
	m.Load(r10, r2, e.offCtxGoArgs+16+e.offValRef)
	m.Load(r11, r10, e.offStrLeft)
	m.Load(r3, rS, e.offSsSaveTotal)
	m.Store(r11, e.offStrS+8, r3)
	m.Load(r3, r9, e.offStrLength)
	m.Load(r4, r11, e.offStrLength)
	m.Op(aluAdd, r4, r3, true)
	m.Store(r11, e.offStrLength, r4)
	m.Load(r4, r10, e.offStrLength)
	m.Op(aluAdd, r4, r3, true)
	m.Store(r10, e.offStrLength, r4)

	// If !p.ascii || !head.ascii: head.ascii = s.ascii = false; startsLow = p.startsLow.
	m.LoadU8(r2, r9, e.offStrASCII)
	m.LoadU8(r3, r11, e.offStrASCII)
	m.Op(aluAnd, r2, r3, false)
	prefASCII := m.NewLabel()
	m.Jcc(condNE, prefASCII)
	m.MovImm(r3, 0)
	m.Store8(r11, e.offStrASCII, r3)
	m.Store8(r10, e.offStrASCII, r3)
	m.LoadU8(r3, r9, e.offStrStartsLow)
	m.Store8(r11, e.offStrStartsLow, r3)
	m.Store8(r10, e.offStrStartsLow, r3)
	m.Bind(prefASCII)

	e.emitStoreKeepResult(r10)
	m.Jmp(e.finishReturn)

	// =========================================================================
	// Shared labels used by Owned and Plain paths:
	//   flatPairAlloc: allocate flat string for GoArgs[0](str) + GoArgs[1](str)
	//   ropePairAlloc: allocate rope string for GoArgs[0](str) + GoArgs[1](str)
	//                  (saveFlags bit0 = owned, bit1 = incrRopes)
	// =========================================================================
	flatPairAlloc := m.NewLabel()
	ropePairAlloc := m.NewLabel()
	strIntCommon := m.NewLabel()

	// =========================================================================
	// Path 2: GoOpOwned (strAppend)
	// =========================================================================
	m.Bind(ownedPath)
	// Require a is String.
	m.MovImm(r2, e.stringBits)
	m.Load(r3, r7, e.offCtxGoArgs+e.offValNum)
	m.Op(aluCmp, r3, r2, true)
	m.Jcc(condNE, e.bailAdd)
	m.Load(r9, r7, e.offCtxGoArgs+e.offValRef) // r9 = a (*String)

	// Check b: String or exact int32.
	m.Load(r3, r7, e.offCtxGoArgs+16+e.offValNum)
	ownedNum := m.NewLabel()
	m.Op(aluCmp, r3, r2, true)
	m.Jcc(condNE, ownedNum)
	m.Load(r10, r7, e.offCtxGoArgs+16+e.offValRef) // r10 = b (*String)

	// Empty operand checks.
	m.Load(r2, r9, e.offStrLength)
	ownedANonEmpty := m.NewLabel()
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condNE, ownedANonEmpty)
	e.emitStoreKeepResult(r10)
	m.Jmp(e.finishReturn)
	m.Bind(ownedANonEmpty)

	m.Load(r3, r10, e.offStrLength)
	ownedBNonEmpty := m.NewLabel()
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, ownedBNonEmpty)
	// b is empty: strFreeze(a) if a.building != 0, then return a.
	m.LoadU8(r4, r9, e.offStrBuilding)
	ownedNoFreeze := m.NewLabel()
	m.Op(aluTest, r4, r4, false)
	m.Jcc(condE, ownedNoFreeze)
	m.MovImm(r4, 0)
	m.Store8(r9, e.offStrBuilding, r4)
	m.Bind(ownedNoFreeze)
	e.emitStoreKeepResult(r9)
	m.Jmp(e.finishReturn)
	m.Bind(ownedBNonEmpty)

	// Max length & surrogate join checks.
	m.Op(aluAdd, r2, r3, true) // r2 = a.length + b.length
	m.MovImm(r4, e.maxStringLength)
	m.Op(aluCmp, r2, r4, true)
	m.Jcc(condA, e.bailAdd)
	ownedNoSurr := m.NewLabel()
	m.LoadU8(r4, r9, e.offStrEndsHigh)
	m.Op(aluTest, r4, r4, false)
	m.Jcc(condE, ownedNoSurr)
	m.LoadU8(r4, r10, e.offStrStartsLow)
	m.Op(aluTest, r4, r4, false)
	m.Jcc(condNE, e.bailAdd)
	m.Bind(ownedNoSurr)

	// Check long := b.left != nil || len(b.s) > strTailLongest -> r11 (0=short, 1=long).
	m.MovImm(r11, 1)
	ownedLongChecked := m.NewLabel()
	m.Load(r4, r10, e.offStrLeft)
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condNE, ownedLongChecked)
	m.Load(r6, r10, e.offStrS+8) // r6 = len(b.s)
	m.OpImm(aluCmp, r6, int32(e.strTailLongest), true)
	m.Jcc(condA, ownedLongChecked)
	m.MovImm(r11, 0)
	m.Bind(ownedLongChecked)

	// If !long && a.building && a.left != nil:
	ownedNotTail := m.NewLabel()
	m.Op(aluTest, r11, r11, false)
	m.Jcc(condNE, ownedNotTail)
	m.LoadU8(r4, r9, e.offStrBuilding)
	m.Op(aluTest, r4, r4, false)
	m.Jcc(condE, ownedNotTail)
	m.Load(r4, r9, e.offStrLeft)
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condE, ownedNotTail)

	// Check a.tailed:
	m.LoadU8(r4, r9, e.offStrTailed)
	ownedDoTail := m.NewLabel()
	m.Op(aluTest, r4, r4, false)
	m.Jcc(condNE, ownedDoTail)
	// Not yet tailed: if a.ropes >= strAppendRopes-1, bail once so Go calls strTailed(a).
	m.LoadU8(r4, r9, e.offStrRopes)
	m.OpImm(aluCmp, r4, int32(e.strAppendRopes-1), false)
	m.Jcc(condAE, e.bailAdd)
	m.Jmp(ownedNotTail)

	// --- Fast Path 2a: Direct append into existing strTail.buf ---
	m.Bind(ownedDoTail)
	m.Load(r7, r9, e.offStrAux)    // r7 = *strTail
	m.Load(r4, r7, e.offTailBuf+8) // r4 = len(t.buf)
	m.MovRR(r3, r4)
	m.Op(aluAdd, r3, r6, true)      // r3 = end = len(t.buf) + len(b.s)
	m.Load(r5, r7, e.offTailBuf+16) // r5 = cap(t.buf)
	m.Op(aluCmp, r3, r5, true)
	m.Jcc(condA, e.bailAdd) // needs strTailGrow

	// Copy b.s into t.buf[start:end].
	m.Load(r2, r7, e.offTailBuf)
	m.Op(aluAdd, r4, r2, true) // r4 = dst = t.buf.data + start
	m.Load(r5, r10, e.offStrS) // r5 = b.s.data
	tailMulti := m.NewLabel()
	tailCopied := m.NewLabel()
	m.OpImm(aluCmp, r6, 1, true)
	m.Jcc(condNE, tailMulti)
	m.LoadU8(r2, r5, 0)
	m.Store8(r4, 0, r2)
	m.Jmp(tailCopied)
	m.Bind(tailMulti)
	tailCpBack := m.NewLabel()
	m.LeaLabel(r8, tailCpBack)
	m.Jmp(e.copyBytesSub)
	m.Bind(tailCpBack)
	m.Bind(tailCopied)

	// Update t.buf.len, t.s.len, t.length, t.ascii, t.endsHigh, a.length, a.ascii, a.endsHigh.
	// Zero pointer writes on t or a!
	m.Store(r7, e.offTailBuf+8, r3)
	m.Store(r7, e.offStrS+8, r3)
	m.Load(r2, r10, e.offStrLength)
	m.Load(r4, r7, e.offStrLength)
	m.Op(aluAdd, r4, r2, true)
	m.Store(r7, e.offStrLength, r4)
	m.Load(r4, r9, e.offStrLength)
	m.Op(aluAdd, r4, r2, true)
	m.Store(r9, e.offStrLength, r4)
	m.LoadU8(r2, r10, e.offStrASCII)
	m.LoadU8(r4, r7, e.offStrASCII)
	m.Op(aluAnd, r4, r2, false)
	m.Store8(r7, e.offStrASCII, r4)
	m.LoadU8(r4, r9, e.offStrASCII)
	m.Op(aluAnd, r4, r2, false)
	m.Store8(r9, e.offStrASCII, r4)
	m.LoadU8(r2, r10, e.offStrEndsHigh)
	m.Store8(r7, e.offStrEndsHigh, r2)
	m.Store8(r9, e.offStrEndsHigh, r2)

	e.emitStoreKeepResult(r9)
	m.Jmp(e.finishReturn)

	// --- Fast Path 2b/2c: owned short flat (with pairMemo) or owned rope ---
	m.Bind(ownedNotTail)
	ownedCheckRope := m.NewLabel()
	m.Load(r2, r9, e.offStrLeft)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condNE, ownedCheckRope)
	m.Load(r2, r10, e.offStrLeft)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condNE, ownedCheckRope)
	m.Load(r2, r9, e.offStrS+8)
	m.Load(r3, r10, e.offStrS+8)
	m.Op(aluAdd, r2, r3, true) // totalBytes
	m.OpImm(aluCmp, r2, int32(e.ropeThreshold), true)
	m.Jcc(condAE, ownedCheckRope)

	// Short flat (< 64 bytes). Check pairMemo eligibility:
	// a.ascii && b.ascii && !a.building && !b.building.
	m.LoadU8(r3, r9, e.offStrASCII)
	m.LoadU8(r4, r10, e.offStrASCII)
	m.Op(aluAnd, r3, r4, false)
	m.Jcc(condE, flatPairAlloc)
	m.LoadU8(r3, r9, e.offStrBuilding)
	m.LoadU8(r4, r10, e.offStrBuilding)
	m.Op(aluOr, r3, r4, false)
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condNE, flatPairAlloc)

	// Check r.concats (*pairMemo) / r.concatCount.
	m.Store(rS, e.offSsSaveTotal, r2)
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
	// Reload r9=a, r10=b after refill.
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r9, r2, e.offCtxGoArgs+e.offValRef)
	m.Load(r10, r2, e.offCtxGoArgs+16+e.offValRef)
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
	// Loop idx = 0..1 over m.recent[idx].
	// r7 = *pairMemo, r9 = a, r10 = b, r11 = &m.recent[idx], r1 = idx.
	m.MovImm(r1, 0)
	m.Lea(r11, r7, e.offPairRecent)
	pairRecLoop := m.NewLabel()
	pairRecHit := m.NewLabel()
	pairRecMiss := m.NewLabel()
	pairRecNext := m.NewLabel()
	m.Bind(pairRecLoop)
	// Fast check: c.a == a && c.b == b (a is non-nil).
	m.Load(r2, r11, e.offPRecentA)
	pairRecCheckAddr := m.NewLabel()
	m.Op(aluCmp, r2, r9, true)
	m.Jcc(condNE, pairRecCheckAddr)
	m.Load(r3, r11, e.offPRecentB)
	m.Op(aluCmp, r3, r10, true)
	m.Jcc(condE, pairRecHit)
	m.Jmp(pairRecNext)

	// Address + byte check: c.a == nil && c.pa == a.s.data && c.pb == b.s.data &&
	// len(c.s.s) == n && bytes match.
	m.Bind(pairRecCheckAddr)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condNE, pairRecNext)
	m.Load(r2, r11, e.offPRecentPA)
	m.Load(r3, r9, e.offStrS)
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condNE, pairRecNext)
	m.Load(r2, r11, e.offPRecentPB)
	m.Load(r3, r10, e.offStrS)
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condNE, pairRecNext)
	m.Load(r3, r11, e.offPRecentS)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, pairRecNext)
	m.Load(r2, r3, e.offStrS+8)
	m.Load(r4, rS, e.offSsSaveTotal)
	m.Op(aluCmp, r2, r4, true)
	m.Jcc(condNE, pairRecNext)
	// Compare first len(a.s) bytes.
	m.Load(r4, r3, e.offStrS)
	m.Load(r5, r9, e.offStrS)
	m.Load(r6, r9, e.offStrS+8)
	prEqA := m.NewLabel()
	m.LeaLabel(r8, prEqA)
	m.Jmp(e.eqBytesSub)
	m.Bind(prEqA)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condNE, pairRecNext)
	// Compare next len(b.s) bytes.
	m.Load(r4, r11, e.offPRecentS)
	m.Load(r4, r4, e.offStrS)
	m.Load(r2, r9, e.offStrS+8)
	m.Op(aluAdd, r4, r2, true)
	m.Load(r5, r10, e.offStrS)
	m.Load(r6, r10, e.offStrS+8)
	prEqB := m.NewLabel()
	m.LeaLabel(r8, prEqB)
	m.Jmp(e.eqBytesSub)
	m.Bind(prEqB)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condE, pairRecHit)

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
	m.Load(r3, r11, e.offPRecentS)
	e.emitStoreKeepResult(r3)
	m.Jmp(e.finishReturn)

	m.Bind(pairRecMiss)
	e.emitMemoGateMiss(r7, e.offPairRecentGate)

	// Assemble a.s + b.s into ss.tmp[0..n) and hash with memoHashSub.
	m.Bind(pairRecDone)
	m.Lea(r4, rS, e.offSsTmp)
	m.Load(r5, r9, e.offStrS)
	m.Load(r6, r9, e.offStrS+8)
	pmCpA := m.NewLabel()
	m.LeaLabel(r8, pmCpA)
	m.Jmp(e.copyBytesSub)
	m.Bind(pmCpA)
	m.Load(r5, r10, e.offStrS)
	m.Load(r6, r10, e.offStrS+8)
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

	// Probe m.tags[set][0..3] and m.strs[set][0..3].
	// r7 = *pairMemo (reload from rt.concats), r9 = set, r10 = tag, r11 = way (0..3).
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
	// strAddr = m + offPairStrs + set*32 + way*8.
	m.MovRR(r2, r9)
	m.ShiftImm(shiftLeft, r2, 5, true)
	m.Op(aluAdd, r2, r7, true)
	m.MovRR(r3, r11)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Op(aluAdd, r2, r3, true)
	m.Load(r1, r2, e.offPairStrs) // r1 = cand (*String)
	m.Op(aluTest, r1, r1, true)
	m.Jcc(condE, pmWayNext)
	m.Load(r2, r1, e.offStrS+8)
	m.Load(r6, rS, e.offSsSaveTotal)
	m.Op(aluCmp, r2, r6, true)
	m.Jcc(condNE, pmWayNext)
	m.Load(r4, r1, e.offStrS)
	m.Lea(r5, rS, e.offSsTmp)
	pmEqBack := m.NewLabel()
	m.LeaLabel(r8, pmEqBack)
	m.Jmp(e.eqBytesSub)
	m.Bind(pmEqBack)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condNE, pmWayNext)

	// pairMemo HIT! Increment m.gate.hits, root cand in ctx.Keep, update m.recent, return.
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
	m.OpImm(aluSub, r10, 1, true)
	m.Lea(r2, r9, e.offPoolObjects)
	m.LoadIdx64(r10, r2, r10) // r10 = out (*String)
	m.Load(r4, r10, e.offStrS)
	m.Lea(r5, rS, e.offSsTmp)
	m.Load(r6, rS, e.offSsSaveTotal)
	pmAllocCp := m.NewLabel()
	m.LeaLabel(r8, pmAllocCp)
	m.Jmp(e.copyBytesSub)
	m.Bind(pmAllocCp)
	m.Load(r2, rS, e.offSsSaveTotal)
	m.Store(r10, e.offStrS+8, r2)
	m.Store(r10, e.offStrLength, r2)
	m.MovImm(r3, 1)
	m.Store8(r10, e.offStrASCII, r3)
	m.MovImm(r3, 0)
	m.Store8(r10, e.offStrStartsLow, r3)
	m.Store8(r10, e.offStrEndsHigh, r3)

	// Root out in ctx.Keep, then pop pool.
	e.emitStoreKeepResult(r10)
	m.Load(r7, rS, e.offSsSaveFlags)
	m.Lea(r2, rS, e.offSsStrPools)
	m.LoadIdx64(r9, r2, r7)
	m.Load(r2, r9, e.offPoolCount)
	m.OpImm(aluSub, r2, 1, true)
	m.Store(r9, e.offPoolCount, r2)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.Op(aluAdd, r2, r9, true)
	m.Lea(r0, r2, e.offPoolObjects)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)

	// Store m.tags[set][way] = tag, m.strs[set][way] = out (way = m.gate.misses & 3),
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

	// Advance m.gate.miss() before storeRef (which clobbers r7).
	e.emitMemoGateMiss(r7, e.offPairGate)

	// Store m.strs[set][way] = out via storeRef.
	m.MovRR(r2, r9)
	m.ShiftImm(shiftLeft, r2, 5, true)
	m.Op(aluAdd, r2, r7, true)
	m.MovRR(r3, r11)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Op(aluAdd, r2, r3, true)
	m.Lea(r0, r2, e.offPairStrs)
	e.emitLoadKeepResult(r1)
	e.emitStorePtr(r0, r1)

	// --- pairMemo.keepRecent(a, b, out) ---
	m.Bind(pmKeepRecent)
	m.Load(r2, rS, e.offSsRt)
	m.Load(r7, r2, e.offRtConcats)
	m.LoadU32(r2, r7, e.offPairRecentGate+e.offGateSkip)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.finishReturn)

	// idx = m.recentNext & 1; m.recentNext++; save idx*sizePairRecent in saveSlot.
	m.LoadU32(r3, r7, e.offPairRecentNext)
	m.MovRR(r4, r3)
	m.OpImm(aluAdd, r3, 1, false)
	m.Store32(r7, e.offPairRecentNext, r3)
	m.OpImm(aluAnd, r4, 1, true)
	m.ImulImm(r4, r4, int32(e.sizePairRecent))
	m.Store(rS, e.offSsSaveSlot, r4)

	// Check ownBytes(a) && ownBytes(b): bytesAddr(x) == x + sizeString.
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r9, r2, e.offCtxGoArgs+e.offValRef)
	m.Load(r10, r2, e.offCtxGoArgs+16+e.offValRef)
	pmNotOwn := m.NewLabel()
	m.Load(r2, r9, e.offStrS)
	m.Lea(r3, r9, int32(e.sizeString))
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condNE, pmNotOwn)
	m.Load(r2, r10, e.offStrS)
	m.Lea(r3, r10, int32(e.sizeString))
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condNE, pmNotOwn)

	// Both own their bytes: c = {a: a, b: b, s: out, pa: 0, pb: 0}.
	m.Op(aluAdd, r4, r7, true)
	m.StoreImm(r4, e.offPairRecent+e.offPRecentPA, 0)
	m.StoreImm(r4, e.offPairRecent+e.offPRecentPB, 0)
	m.Lea(r0, r4, e.offPairRecent+e.offPRecentA)
	e.emitStorePtr(r0, r9)

	m.Load(r2, rS, e.offSsRt)
	m.Load(r7, r2, e.offRtConcats)
	m.Load(r4, rS, e.offSsSaveSlot)
	m.Op(aluAdd, r4, r7, true)
	m.Lea(r0, r4, e.offPairRecent+e.offPRecentB)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r1, r2, e.offCtxGoArgs+16+e.offValRef)
	e.emitStorePtr(r0, r1)

	m.Load(r2, rS, e.offSsRt)
	m.Load(r7, r2, e.offRtConcats)
	m.Load(r4, rS, e.offSsSaveSlot)
	m.Op(aluAdd, r4, r7, true)
	m.Lea(r0, r4, e.offPairRecent+e.offPRecentS)
	e.emitLoadKeepResult(r1)
	e.emitStorePtr(r0, r1)
	m.Jmp(e.finishReturn)

	// Non-owned bytes: c = {a: nil, b: nil, s: out, pa: a.s.data, pb: b.s.data}.
	m.Bind(pmNotOwn)
	m.Op(aluAdd, r4, r7, true)
	m.Load(r2, r9, e.offStrS)
	m.Store(r4, e.offPairRecent+e.offPRecentPA, r2)
	m.Load(r2, r10, e.offStrS)
	m.Store(r4, e.offPairRecent+e.offPRecentPB, r2)
	m.Lea(r0, r4, e.offPairRecent+e.offPRecentA)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)

	m.Load(r2, rS, e.offSsRt)
	m.Load(r7, r2, e.offRtConcats)
	m.Load(r4, rS, e.offSsSaveSlot)
	m.Op(aluAdd, r4, r7, true)
	m.Lea(r0, r4, e.offPairRecent+e.offPRecentB)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)

	m.Load(r2, rS, e.offSsRt)
	m.Load(r7, r2, e.offRtConcats)
	m.Load(r4, rS, e.offSsSaveSlot)
	m.Op(aluAdd, r4, r7, true)
	m.Lea(r0, r4, e.offPairRecent+e.offPRecentS)
	e.emitLoadKeepResult(r1)
	e.emitStorePtr(r0, r1)
	m.Jmp(e.finishReturn)

	// Owned rope check: if either is a rope and total length < ropeThreshold, bail
	// (rare tiny rope). Otherwise save owned rope flags and jump to ropePairAlloc.
	m.Bind(ownedCheckRope)
	ownedRopeLenOK := m.NewLabel()
	m.Load(r2, r9, e.offStrLeft)
	m.Load(r3, r10, e.offStrLeft)
	m.Op(aluOr, r2, r3, true)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, ownedRopeLenOK)
	m.Load(r2, r9, e.offStrLength)
	m.Load(r3, r10, e.offStrLength)
	m.Op(aluAdd, r2, r3, true)
	m.OpImm(aluCmp, r2, int32(e.ropeThreshold), true)
	m.Jcc(condB, e.bailAdd)
	m.Bind(ownedRopeLenOK)
	// saveFlags: bit0 = owned(1), bit1 = (a.building && !long) ? 1 : 0.
	m.MovImm(r2, 1)
	ownedNoIncr := m.NewLabel()
	m.Op(aluTest, r11, r11, false)
	m.Jcc(condNE, ownedNoIncr)
	m.LoadU8(r3, r9, e.offStrBuilding)
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condE, ownedNoIncr)
	m.OpImm(aluOr, r2, 2, true)
	m.Bind(ownedNoIncr)
	m.Store(rS, e.offSsSaveFlags, r2)
	m.Jmp(ropePairAlloc)

	// --- Owned String + exact int32 ---
	m.Bind(ownedNum)
	e.emitTryInt32(r3, e.bailAdd)
	// Max length check: a.length <= maxStringLength - 64.
	m.Load(r2, r9, e.offStrLength)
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

	// If a.building && a.left != nil:
	ownNumNotTail := m.NewLabel()
	m.LoadU8(r2, r9, e.offStrBuilding)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condE, ownNumNotTail)
	m.Load(r2, r9, e.offStrLeft)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, ownNumNotTail)
	m.LoadU8(r2, r9, e.offStrTailed)
	ownNumDoTail := m.NewLabel()
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, ownNumDoTail)
	m.LoadU8(r2, r9, e.offStrRopes)
	m.OpImm(aluCmp, r2, int32(e.strAppendRopes-1), false)
	m.Jcc(condAE, e.bailAdd)
	m.Jmp(ownNumNotTail)

	// Direct append digits into existing strTail.buf!
	m.Bind(ownNumDoTail)
	m.Load(r7, r9, e.offStrAux)    // *strTail
	m.Load(r2, r7, e.offTailBuf+8) // len(t.buf)
	m.MovRR(r3, r2)
	m.Op(aluAdd, r3, r5, true) // end = len(t.buf) + dlen
	m.Load(r6, r7, e.offTailBuf+16)
	m.Op(aluCmp, r3, r6, true)
	m.Jcc(condA, e.bailAdd)
	// Copy dlen bytes from r4 (dptr) into t.buf.data + start.
	m.MovRR(r6, r5)              // r6 = dlen
	m.MovRR(r5, r4)              // r5 = dptr
	m.Load(r4, r7, e.offTailBuf) // t.buf.data
	m.Op(aluAdd, r4, r2, true)   // dst
	ownNumCp := m.NewLabel()
	m.LeaLabel(r8, ownNumCp)
	m.Jmp(e.copyBytesSub)
	m.Bind(ownNumCp)
	m.Store(r7, e.offTailBuf+8, r3)
	m.Store(r7, e.offStrS+8, r3)
	m.Load(r2, rS, e.offSsSaveTotal) // dlen
	m.Load(r4, r7, e.offStrLength)
	m.Op(aluAdd, r4, r2, true)
	m.Store(r7, e.offStrLength, r4)
	m.Load(r4, r9, e.offStrLength)
	m.Op(aluAdd, r4, r2, true)
	m.Store(r9, e.offStrLength, r4)
	m.MovImm(r2, 0)
	m.Store8(r7, e.offStrEndsHigh, r2)
	m.Store8(r9, e.offStrEndsHigh, r2)
	e.emitStoreKeepResult(r9)
	m.Jmp(e.finishReturn)

	m.Bind(ownNumNotTail)
	// saveFlags: bit0 = owned(1), bit1 = numFirst(0).
	m.MovImm(r2, 1)
	m.Store(rS, e.offSsSaveFlags, r2)
	m.Jmp(strIntCommon)

	// =========================================================================
	// Path 3: Plain non-owned GoStubAdd
	// =========================================================================
	m.Bind(plainPath)
	m.MovImm(r2, e.stringBits)
	m.Load(r3, r7, e.offCtxGoArgs+e.offValNum)
	m.Load(r4, r7, e.offCtxGoArgs+16+e.offValNum)
	plainANotStr := m.NewLabel()
	plainBNotStr := m.NewLabel()
	m.Op(aluCmp, r3, r2, true)
	m.Jcc(condNE, plainANotStr)
	m.Op(aluCmp, r4, r2, true)
	m.Jcc(condNE, plainBNotStr)

	// --- Plain String + String ---
	m.Load(r9, r7, e.offCtxGoArgs+e.offValRef)
	m.Load(r10, r7, e.offCtxGoArgs+16+e.offValRef)
	m.Load(r2, r9, e.offStrLength)
	plainANonEmpty := m.NewLabel()
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condNE, plainANonEmpty)
	e.emitStoreKeepResult(r10)
	m.Jmp(e.finishReturn)
	m.Bind(plainANonEmpty)

	m.Load(r3, r10, e.offStrLength)
	plainBNonEmpty := m.NewLabel()
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, plainBNonEmpty)
	e.emitStoreKeepResult(r9)
	m.Jmp(e.finishReturn)
	m.Bind(plainBNonEmpty)

	// Max length & surrogate join checks.
	m.Op(aluAdd, r2, r3, true)
	m.MovImm(r4, e.maxStringLength-64)
	m.Op(aluCmp, r2, r4, true)
	m.Jcc(condA, e.bailAdd)
	plainNoSurr := m.NewLabel()
	m.LoadU8(r4, r9, e.offStrEndsHigh)
	m.Op(aluTest, r4, r4, false)
	m.Jcc(condE, plainNoSurr)
	m.LoadU8(r4, r10, e.offStrStartsLow)
	m.Op(aluTest, r4, r4, false)
	m.Jcc(condNE, e.bailAdd)
	m.Bind(plainNoSurr)

	// Flat if both flat and total bytes < ropeThreshold; else rope.
	plainMakeRope := m.NewLabel()
	m.Load(r2, r9, e.offStrLeft)
	m.Load(r3, r10, e.offStrLeft)
	m.Op(aluOr, r2, r3, true)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condNE, plainMakeRope)
	m.Load(r2, r9, e.offStrS+8)
	m.Load(r3, r10, e.offStrS+8)
	m.Op(aluAdd, r2, r3, true)
	m.OpImm(aluCmp, r2, int32(e.ropeThreshold), true)
	m.Jcc(condB, flatPairAlloc)

	m.Bind(plainMakeRope)
	// If either is a rope, require total units >= ropeThreshold.
	plainRopeOK := m.NewLabel()
	m.Load(r2, r9, e.offStrLeft)
	m.Load(r3, r10, e.offStrLeft)
	m.Op(aluOr, r2, r3, true)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, plainRopeOK)
	m.Load(r2, r9, e.offStrLength)
	m.Load(r3, r10, e.offStrLength)
	m.Op(aluAdd, r2, r3, true)
	m.OpImm(aluCmp, r2, int32(e.ropeThreshold), true)
	m.Jcc(condB, e.bailAdd)
	m.Bind(plainRopeOK)
	m.StoreImm(rS, e.offSsSaveFlags, 0) // non-owned rope
	m.Jmp(ropePairAlloc)

	// --- Plain String + exact int32 ---
	m.Bind(plainBNotStr)
	e.emitTryInt32(r4, e.bailAdd)
	m.Load(r9, r7, e.offCtxGoArgs+e.offValRef)
	m.Load(r2, r9, e.offStrLength)
	m.MovImm(r3, e.maxStringLength-64)
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condA, e.bailAdd)
	m.Lea(r5, rS, e.offSsNumBuf+16)
	plNumFmtR := m.NewLabel()
	m.LeaLabel(r8, plNumFmtR)
	m.Jmp(e.formatInt32Sub)
	m.Bind(plNumFmtR)
	m.Store(rS, e.offSsSaveTotal, r5)
	m.StoreImm(rS, e.offSsSaveFlags, 0) // owned=0, numFirst=0
	m.Jmp(strIntCommon)

	// --- Plain exact int32 + String ---
	m.Bind(plainANotStr)
	m.Op(aluCmp, r4, r2, true)
	m.Jcc(condNE, e.bailAdd)
	e.emitTryInt32(r3, e.bailAdd)
	m.Load(r9, r7, e.offCtxGoArgs+16+e.offValRef)
	m.Load(r2, r9, e.offStrLength)
	m.MovImm(r3, e.maxStringLength-64)
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condA, e.bailAdd)
	m.Lea(r5, rS, e.offSsNumBuf+16)
	plNumFmtL := m.NewLabel()
	m.LeaLabel(r8, plNumFmtL)
	m.Jmp(e.formatInt32Sub)
	m.Bind(plNumFmtL)
	m.Store(rS, e.offSsSaveTotal, r5)
	m.StoreImm(rS, e.offSsSaveFlags, 2) // owned=0, numFirst=1
	m.Jmp(strIntCommon)

	// =========================================================================
	// Shared Helper A: flatPairAlloc
	// Allocates flat pooled String (< 64 bytes) for GoArgs[0](str) + GoArgs[1](str).
	// Entry: r9=a, r10=b, both flat and non-empty, len(a.s)+len(b.s) < 64.
	// =========================================================================
	m.Bind(flatPairAlloc)
	m.Load(r2, r9, e.offStrS+8)
	m.Load(r3, r10, e.offStrS+8)
	m.Op(aluAdd, r2, r3, true)
	m.Store(rS, e.offSsSaveTotal, r2)
	m.OpImm(aluSub, r2, 1, true)
	m.ShiftImm(shiftRight, r2, 4, true) // cls (0..3)
	m.Store(rS, e.offSsSaveFlags, r2)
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
	m.Lea(r3, rS, e.offSsStrPools)
	m.LoadIdx64(r7, r3, r2)
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, e.bailAdd)
	m.Load(r11, r7, e.offPoolCount)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, e.bailAdd)
	// Reload a, b after refill.
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r9, r2, e.offCtxGoArgs+e.offValRef)
	m.Load(r10, r2, e.offCtxGoArgs+16+e.offValRef)

	m.Bind(fpHavePool)
	m.OpImm(aluSub, r11, 1, true)
	m.Lea(r2, r7, e.offPoolObjects)
	m.LoadIdx64(r7, r2, r11) // r7 = out (*String)

	// Copy a.s then b.s into out's inline buffer.
	m.Load(r4, r7, e.offStrS)
	m.Load(r5, r9, e.offStrS)
	m.Load(r6, r9, e.offStrS+8)
	fpCpA := m.NewLabel()
	m.LeaLabel(r8, fpCpA)
	m.Jmp(e.copyBytesSub)
	m.Bind(fpCpA)
	m.Load(r5, r10, e.offStrS)
	m.Load(r6, r10, e.offStrS+8)
	fpCpB := m.NewLabel()
	m.LeaLabel(r8, fpCpB)
	m.Jmp(e.copyBytesSub)
	m.Bind(fpCpB)

	// Write scalar metadata on out.
	m.Load(r2, rS, e.offSsSaveTotal)
	m.Store(r7, e.offStrS+8, r2)
	m.Load(r2, r9, e.offStrLength)
	m.Load(r3, r10, e.offStrLength)
	m.Op(aluAdd, r2, r3, true)
	m.Store(r7, e.offStrLength, r2)
	m.LoadU8(r2, r9, e.offStrASCII)
	m.LoadU8(r3, r10, e.offStrASCII)
	m.Op(aluAnd, r2, r3, false)
	m.Store8(r7, e.offStrASCII, r2)
	m.LoadU8(r2, r9, e.offStrStartsLow)
	m.Store8(r7, e.offStrStartsLow, r2)
	m.LoadU8(r2, r10, e.offStrEndsHigh)
	m.Store8(r7, e.offStrEndsHigh, r2)

	// Root out in ctx.Keep, then pop pool.
	e.emitStoreKeepResult(r7)
	m.Load(r7, rS, e.offSsSaveFlags)
	m.Lea(r2, rS, e.offSsStrPools)
	m.LoadIdx64(r9, r2, r7)
	m.Load(r2, r9, e.offPoolCount)
	m.OpImm(aluSub, r2, 1, true)
	m.Store(r9, e.offPoolCount, r2)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.Op(aluAdd, r2, r9, true)
	m.Lea(r0, r2, e.offPoolObjects)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)
	m.Jmp(e.finishReturn)

	// =========================================================================
	// Shared Helper B: ropePairAlloc
	// Allocates 48B rope *String from ss.ropePool for GoArgs[0](str)+GoArgs[1](str).
	// ss.saveFlags: bit0 = owned (set building=1), bit1 = incrRopes (ropes = a.ropes+1).
	// =========================================================================
	m.Bind(ropePairAlloc)
	m.Load(r7, rS, e.offSsRopePool)
	rpNeedRefill := m.NewLabel()
	rpHavePool := m.NewLabel()
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, rpNeedRefill)
	m.Load(r11, r7, e.offPoolCount)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condNE, rpHavePool)

	m.Bind(rpNeedRefill)
	e.emitCallRefillImm(e.jitStrRefillRope)
	m.Load(r7, rS, e.offSsRopePool)
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, e.bailAdd)
	m.Load(r11, r7, e.offPoolCount)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, e.bailAdd)

	m.Bind(rpHavePool)
	// Peek rope = ropePool.Objects[count-1] (kept rooted while populating).
	m.OpImm(aluSub, r11, 1, true)
	m.Lea(r2, r7, e.offPoolObjects)
	m.LoadIdx64(r7, r2, r11) // r7 = rope (*String)

	// Store rope.left = a via storeRef.
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r1, r2, e.offCtxGoArgs+e.offValRef)
	m.Lea(r0, r7, e.offStrLeft)
	e.emitStorePtr(r0, r1)

	// Reload rope from ropePool top and store rope.aux = b via storeRef.
	m.Load(r7, rS, e.offSsRopePool)
	m.Load(r11, r7, e.offPoolCount)
	m.OpImm(aluSub, r11, 1, true)
	m.Lea(r2, r7, e.offPoolObjects)
	m.LoadIdx64(r7, r2, r11)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r1, r2, e.offCtxGoArgs+16+e.offValRef)
	m.Lea(r0, r7, e.offStrAux)
	e.emitStorePtr(r0, r1)

	// Reload rope, a, b and write scalar metadata on rope.
	m.Load(r7, rS, e.offSsRopePool)
	m.Load(r11, r7, e.offPoolCount)
	m.OpImm(aluSub, r11, 1, true)
	m.Lea(r2, r7, e.offPoolObjects)
	m.LoadIdx64(r7, r2, r11) // r7 = rope
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r9, r2, e.offCtxGoArgs+e.offValRef)
	m.Load(r10, r2, e.offCtxGoArgs+16+e.offValRef)

	m.Load(r2, r9, e.offStrLength)
	m.Load(r3, r10, e.offStrLength)
	m.Op(aluAdd, r2, r3, true)
	m.Store(r7, e.offStrLength, r2)
	m.LoadU8(r2, r9, e.offStrASCII)
	m.LoadU8(r3, r10, e.offStrASCII)
	m.Op(aluAnd, r2, r3, false)
	m.Store8(r7, e.offStrASCII, r2)
	m.LoadU8(r2, r9, e.offStrStartsLow)
	m.Store8(r7, e.offStrStartsLow, r2)
	m.LoadU8(r2, r10, e.offStrEndsHigh)
	m.Store8(r7, e.offStrEndsHigh, r2)

	m.Load(r4, rS, e.offSsSaveFlags)
	m.MovRR(r2, r4)
	m.OpImm(aluAnd, r2, 1, false)
	m.Store8(r7, e.offStrBuilding, r2)
	m.OpImm(aluTest, r4, 2, false)
	rpNoRopes := m.NewLabel()
	m.Jcc(condE, rpNoRopes)
	m.LoadU8(r2, r9, e.offStrRopes)
	m.OpImm(aluAdd, r2, 1, false)
	m.Store8(r7, e.offStrRopes, r2)
	m.Bind(rpNoRopes)

	// Root rope in ctx.Keep, then decrement ropePool.Count & clear slot.
	e.emitStoreKeepResult(r7)
	m.Load(r9, rS, e.offSsRopePool)
	m.Load(r2, r9, e.offPoolCount)
	m.OpImm(aluSub, r2, 1, true)
	m.Store(r9, e.offPoolCount, r2)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.Op(aluAdd, r2, r9, true)
	m.Lea(r0, r2, e.offPoolObjects)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)
	m.Jmp(e.finishReturn)

	// =========================================================================
	// Shared Helper C: strIntCommon
	// String + formatted int32 (in numBuf[0][16-dlen..16)).
	// Entry: r9=s (*String), ss.saveTotal=dlen (1..11),
	//        ss.saveFlags: bit0=owned, bit1=numFirst.
	// =========================================================================
	m.Bind(strIntCommon)
	siRope := m.NewLabel()
	m.Load(r2, r9, e.offStrLeft)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condNE, siRope)
	m.Load(r2, r9, e.offStrS+8)
	m.Load(r3, rS, e.offSsSaveTotal)
	m.Op(aluAdd, r2, r3, true) // totalBytes = len(s.s) + dlen
	m.OpImm(aluCmp, r2, int32(e.ropeThreshold), true)
	m.Jcc(condAE, siRope)

	// --- Flat String + int32 (< 64 bytes) ---
	m.Store(rS, e.offSsSaveUnits, r2) // save totalBytes in saveUnits
	m.OpImm(aluSub, r2, 1, true)
	m.ShiftImm(shiftRight, r2, 4, true) // cls (0..3)
	m.Store(rS, e.offSsSaveSlot, r2)    // save cls in saveSlot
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
	m.OpImm(aluSub, r11, 1, true)
	m.Lea(r2, r7, e.offPoolObjects)
	m.LoadIdx64(r7, r2, r11) // r7 = out (*String)

	// Reload s from GoArgs[0] or GoArgs[1] depending on numFirst (bit1 of saveFlags).
	m.Load(r10, rS, e.offSsSaveFlags)
	m.Load(r2, rS, e.offSsSaveCtx)
	siNumFirst := m.NewLabel()
	siCopyDone := m.NewLabel()
	m.OpImm(aluTest, r10, 2, false)
	m.Jcc(condNE, siNumFirst)

	// Order: s + digits.
	m.Load(r9, r2, e.offCtxGoArgs+e.offValRef)
	m.Load(r4, r7, e.offStrS)
	m.Load(r5, r9, e.offStrS)
	m.Load(r6, r9, e.offStrS+8)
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
	// Metadata: startsLow = s.startsLow (if len(s)>0 else 0, which is s.startsLow already), endsHigh = 0.
	m.LoadU8(r2, r9, e.offStrStartsLow)
	m.Store8(r7, e.offStrStartsLow, r2)
	m.MovImm(r2, 0)
	m.Store8(r7, e.offStrEndsHigh, r2)
	m.Jmp(siCopyDone)

	// Order: digits + s.
	m.Bind(siNumFirst)
	m.Load(r9, r2, e.offCtxGoArgs+16+e.offValRef)
	m.Load(r4, r7, e.offStrS)
	m.Load(r6, rS, e.offSsSaveTotal) // dlen
	m.Lea(r5, rS, e.offSsNumBuf+16)
	m.Op(aluSub, r5, r6, true) // dptr
	siCpDL := m.NewLabel()
	m.LeaLabel(r8, siCpDL)
	m.Jmp(e.copyBytesSub)
	m.Bind(siCpDL)
	m.Load(r5, r9, e.offStrS)
	m.Load(r6, r9, e.offStrS+8)
	siCpSR := m.NewLabel()
	m.LeaLabel(r8, siCpSR)
	m.Jmp(e.copyBytesSub)
	m.Bind(siCpSR)
	// Metadata: startsLow = 0, endsHigh = s.endsHigh.
	m.MovImm(r2, 0)
	m.Store8(r7, e.offStrStartsLow, r2)
	m.LoadU8(r2, r9, e.offStrEndsHigh)
	m.Store8(r7, e.offStrEndsHigh, r2)

	m.Bind(siCopyDone)
	m.Load(r2, rS, e.offSsSaveUnits) // totalBytes
	m.Store(r7, e.offStrS+8, r2)
	m.Load(r2, r9, e.offStrLength)
	m.Load(r3, rS, e.offSsSaveTotal) // dlen
	m.Op(aluAdd, r2, r3, true)
	m.Store(r7, e.offStrLength, r2)
	m.LoadU8(r2, r9, e.offStrASCII)
	m.Store8(r7, e.offStrASCII, r2)

	// Root out in ctx.Keep, then pop strPools[cls].
	e.emitStoreKeepResult(r7)
	m.Load(r7, rS, e.offSsSaveSlot)
	m.Lea(r2, rS, e.offSsStrPools)
	m.LoadIdx64(r9, r2, r7)
	m.Load(r2, r9, e.offPoolCount)
	m.OpImm(aluSub, r2, 1, true)
	m.Store(r9, e.offPoolCount, r2)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.Op(aluAdd, r2, r9, true)
	m.Lea(r0, r2, e.offPoolObjects)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)
	m.Jmp(e.finishReturn)

	// --- Rope String + int32 (>= 64 bytes) ---
	// Ensure both strPools[0] (for dStr, <= 11B) and ropePool are non-empty first.
	m.Bind(siRope)
	siRopeLenOK := m.NewLabel()
	m.Load(r2, r9, e.offStrLeft)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, siRopeLenOK)
	m.Load(r2, r9, e.offStrLength)
	m.Load(r3, rS, e.offSsSaveTotal)
	m.Op(aluAdd, r2, r3, true)
	m.OpImm(aluCmp, r2, int32(e.ropeThreshold), true)
	m.Jcc(condB, e.bailAdd)
	m.Bind(siRopeLenOK)

	// Ensure strPools[0] has at least 1 entry.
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

	// Ensure ropePool has at least 1 entry.
	m.Load(r2, rS, e.offSsRopePool)
	siRefillR := m.NewLabel()
	siHaveR := m.NewLabel()
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, siRefillR)
	m.Load(r3, r2, e.offPoolCount)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, siHaveR)
	m.Bind(siRefillR)
	e.emitCallRefillImm(e.jitStrRefillRope)
	m.Load(r2, rS, e.offSsRopePool)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, e.bailAdd)
	m.Load(r3, r2, e.offPoolCount)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, e.bailAdd)
	m.Bind(siHaveR)

	// Populate dStr = strPools[0].Objects[count-1] (kept rooted in pool until popped).
	m.Load(r7, rS, e.offSsStrPools)
	m.Load(r3, r7, e.offPoolCount)
	m.OpImm(aluSub, r3, 1, true)
	m.Lea(r2, r7, e.offPoolObjects)
	m.LoadIdx64(r10, r2, r3) // r10 = dStr
	m.Load(r4, r10, e.offStrS)
	m.Load(r6, rS, e.offSsSaveTotal) // dlen
	m.Lea(r5, rS, e.offSsNumBuf+16)
	m.Op(aluSub, r5, r6, true) // dptr
	siDCp := m.NewLabel()
	m.LeaLabel(r8, siDCp)
	m.Jmp(e.copyBytesSub)
	m.Bind(siDCp)
	m.Load(r2, rS, e.offSsSaveTotal)
	m.Store(r10, e.offStrS+8, r2)
	m.Store(r10, e.offStrLength, r2)
	m.MovImm(r3, 1)
	m.Store8(r10, e.offStrASCII, r3)
	m.MovImm(r3, 0)
	m.Store8(r10, e.offStrStartsLow, r3)
	m.Store8(r10, e.offStrEndsHigh, r3)

	// Populate rope = ropePool.Objects[count-1] (kept rooted in pool until popped).
	// Determine left & aux from numFirst (bit1 of saveFlags).
	m.Load(r7, rS, e.offSsRopePool)
	m.Load(r3, r7, e.offPoolCount)
	m.OpImm(aluSub, r3, 1, true)
	m.Lea(r2, r7, e.offPoolObjects)
	m.LoadIdx64(r7, r2, r3) // r7 = rope

	m.Load(r11, rS, e.offSsSaveFlags)
	siRopeNumFirst := m.NewLabel()
	siRopeWired := m.NewLabel()
	m.OpImm(aluTest, r11, 2, false)
	m.Jcc(condNE, siRopeNumFirst)

	// Order: rope.left = s (GoArgs[0]), rope.aux = dStr.
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r1, r2, e.offCtxGoArgs+e.offValRef)
	m.Lea(r0, r7, e.offStrLeft)
	e.emitStorePtr(r0, r1)

	m.Load(r7, rS, e.offSsRopePool)
	m.Load(r3, r7, e.offPoolCount)
	m.OpImm(aluSub, r3, 1, true)
	m.Lea(r2, r7, e.offPoolObjects)
	m.LoadIdx64(r7, r2, r3)
	m.Load(r9, rS, e.offSsStrPools)
	m.Load(r3, r9, e.offPoolCount)
	m.OpImm(aluSub, r3, 1, true)
	m.Lea(r2, r9, e.offPoolObjects)
	m.LoadIdx64(r1, r2, r3) // dStr
	m.Lea(r0, r7, e.offStrAux)
	e.emitStorePtr(r0, r1)

	// Reload rope & s, set metadata.
	m.Load(r7, rS, e.offSsRopePool)
	m.Load(r3, r7, e.offPoolCount)
	m.OpImm(aluSub, r3, 1, true)
	m.Lea(r2, r7, e.offPoolObjects)
	m.LoadIdx64(r7, r2, r3)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r9, r2, e.offCtxGoArgs+e.offValRef)
	m.LoadU8(r2, r9, e.offStrStartsLow)
	m.Store8(r7, e.offStrStartsLow, r2)
	m.MovImm(r2, 0)
	m.Store8(r7, e.offStrEndsHigh, r2)
	m.Jmp(siRopeWired)

	// Order: rope.left = dStr, rope.aux = s (GoArgs[1]).
	m.Bind(siRopeNumFirst)
	m.Lea(r0, r7, e.offStrLeft)
	e.emitStorePtr(r0, r10) // dStr

	m.Load(r7, rS, e.offSsRopePool)
	m.Load(r3, r7, e.offPoolCount)
	m.OpImm(aluSub, r3, 1, true)
	m.Lea(r2, r7, e.offPoolObjects)
	m.LoadIdx64(r7, r2, r3)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r1, r2, e.offCtxGoArgs+16+e.offValRef)
	m.Lea(r0, r7, e.offStrAux)
	e.emitStorePtr(r0, r1)

	// Reload rope & s, set metadata.
	m.Load(r7, rS, e.offSsRopePool)
	m.Load(r3, r7, e.offPoolCount)
	m.OpImm(aluSub, r3, 1, true)
	m.Lea(r2, r7, e.offPoolObjects)
	m.LoadIdx64(r7, r2, r3)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r9, r2, e.offCtxGoArgs+16+e.offValRef)
	m.MovImm(r2, 0)
	m.Store8(r7, e.offStrStartsLow, r2)
	m.LoadU8(r2, r9, e.offStrEndsHigh)
	m.Store8(r7, e.offStrEndsHigh, r2)

	m.Bind(siRopeWired)
	m.Load(r2, r9, e.offStrLength)
	m.Load(r3, rS, e.offSsSaveTotal)
	m.Op(aluAdd, r2, r3, true)
	m.Store(r7, e.offStrLength, r2)
	m.LoadU8(r2, r9, e.offStrASCII)
	m.Store8(r7, e.offStrASCII, r2)

	// Owned flag (only possible when numFirst == 0): building=1, ropes = s.building ? s.ropes+1 : 0.
	m.Load(r4, rS, e.offSsSaveFlags)
	siRopeNotOwned := m.NewLabel()
	m.OpImm(aluTest, r4, 1, false)
	m.Jcc(condE, siRopeNotOwned)
	m.MovImm(r2, 1)
	m.Store8(r7, e.offStrBuilding, r2)
	m.LoadU8(r2, r9, e.offStrBuilding)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condE, siRopeNotOwned)
	m.LoadU8(r2, r9, e.offStrRopes)
	m.OpImm(aluAdd, r2, 1, false)
	m.Store8(r7, e.offStrRopes, r2)
	m.Bind(siRopeNotOwned)

	// Root rope in ctx.Keep, then pop ropePool and strPools[0].
	e.emitStoreKeepResult(r7)
	m.Load(r9, rS, e.offSsRopePool)
	m.Load(r2, r9, e.offPoolCount)
	m.OpImm(aluSub, r2, 1, true)
	m.Store(r9, e.offPoolCount, r2)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.Op(aluAdd, r2, r9, true)
	m.Lea(r0, r2, e.offPoolObjects)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)

	m.Load(r9, rS, e.offSsStrPools)
	m.Load(r2, r9, e.offPoolCount)
	m.OpImm(aluSub, r2, 1, true)
	m.Store(r9, e.offPoolCount, r2)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.Op(aluAdd, r2, r9, true)
	m.Lea(r0, r2, e.offPoolObjects)
	m.MovImm(r1, 0)
	e.emitStorePtr(r0, r1)
	m.Jmp(e.finishReturn)
}

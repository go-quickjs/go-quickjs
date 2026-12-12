package stringgen

// emitRoutineAppend emits RoutineAppend for abi.GoStubAppend.
// Appends any flat string (ASCII or UTF-16, any length fitting t.buf) or exact
// int32 directly into a loop builder's strTail.buf in O(1), supporting multiple
// live builders simultaneously, flat or rope-backed builders, and arbitrary
// Keep cells (with a zero-barrier shortcut when Keep[st.Keep].Ref == s).
// Entry: rS=ctx, r1=st (*abi.GoCallState), r0=back.
func (e *emitter) emitRoutineAppend() {
	m := e.m

	// Pre-guards keeping rS=ctx, r1=st, r0=back intact.
	m.LoadU8(r2, r1, e.offStSetsPC)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.bailAppendEarly)

	m.Load(r2, rS, e.offCtxHost) // r2 = *Runtime
	unmarked := m.NewLabel()
	m.LoadU8(r3, r2, e.offRtYield)
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condE, unmarked)
	m.Load(r3, rS, e.offCtxMarking)
	m.LoadU8(r3, r3, 0)
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condNE, e.bailAppendEarly)
	m.Bind(unmarked)

	m.Load(r3, r2, e.offRtHook)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, e.bailAppendEarly)

	m.Load(r3, r2, e.offRtMeter)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, e.bailAppendEarly)

	// Left operand must be a loop builder string (building && tailed && ropes == strJITBuilderMark).
	m.MovImm(r3, e.stringBits)
	m.Load(r4, rS, e.offCtxGoArgs+e.offValNum)
	m.Op(aluCmp, r4, r3, true)
	m.Jcc(condNE, e.bailAppendEarly)
	m.Load(r4, rS, e.offCtxGoArgs+e.offValRef) // r4 = s (*String)

	m.LoadU8(r5, r4, e.offStrBuilding)
	m.Op(aluTest, r5, r5, false)
	m.Jcc(condE, e.bailAppendEarly)
	m.LoadU8(r5, r4, e.offStrTailed)
	m.Op(aluTest, r5, r5, false)
	m.Jcc(condE, e.bailAppendEarly)
	m.LoadU8(r5, r4, e.offStrRopes)
	m.OpImm(aluCmp, r5, int32(e.strJITBuilderMark), false)
	m.Jcc(condNE, e.bailAppendEarly)

	// Locate t (*strTail): s if s.left == nil (flat builder), else s.aux (rope builder).
	m.Load(r5, r4, e.offStrLeft)
	m.MovRR(r6, r4) // r6 = t
	isFlat := m.NewLabel()
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condE, isFlat)
	m.Load(r6, r4, e.offStrAux)
	m.Bind(isFlat)

	// Right operand: String or exact int32.
	appendInt32 := m.NewLabel()
	m.Load(r7, rS, e.offCtxGoArgs+16+e.offValNum)
	m.Op(aluCmp, r7, r3, true)
	m.Jcc(condNE, appendInt32)

	// --- String operand ---
	m.Load(r7, rS, e.offCtxGoArgs+16+e.offValRef) // r7 = x (*String)
	m.Load(r8, r7, e.offStrLeft)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condNE, e.bailAppendEarly) // rope x flattens in Go

	m.Load(r9, r7, e.offStrS+8) // r9 = len(x.s)
	returnKeep := m.NewLabel()
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, returnKeep) // empty append: no-op

	// Length limit check: s.length + x.length <= maxStringLength - 64.
	m.Load(r8, r4, e.offStrLength)
	m.Load(r10, r7, e.offStrLength)
	m.Op(aluAdd, r8, r10, true)
	m.MovImm(r11, e.maxStringLength-64)
	m.Op(aluCmp, r8, r11, true)
	m.Jcc(condA, e.bailAppendEarly)

	// An ASCII operand onto an ASCII tail meets no surrogate and changes
	// neither one's flags, nor the builder's: the lengths alone are
	// written. Most appends are such.
	appGeneral := m.NewLabel()
	appCounted := m.NewLabel()
	m.LoadU8(r8, r7, e.offStrASCII)
	m.Op(aluTest, r8, r8, false)
	m.Jcc(condE, appGeneral)
	m.LoadU8(r8, r6, e.offStrASCII)
	m.Op(aluTest, r8, r8, false)
	m.Jcc(condE, appGeneral)
	e.emitAppendCopy()
	m.Load(r3, r7, e.offStrLength)
	m.Load(r8, r6, e.offStrLength)
	m.Op(aluAdd, r8, r3, true)
	m.Store(r6, e.offStrLength, r8)
	asciiDone := m.NewLabel()
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condE, asciiDone)
	m.Load(r9, r4, e.offStrLength)
	m.Op(aluAdd, r9, r3, true)
	m.Store(r4, e.offStrLength, r9)
	m.Bind(asciiDone)
	m.Jmp(appCounted)

	m.Bind(appGeneral)
	// Surrogate join check: !(t.endsHigh && x.startsLow).
	appNoSurr := m.NewLabel()
	m.LoadU8(r8, r6, e.offStrEndsHigh)
	m.Op(aluTest, r8, r8, false)
	m.Jcc(condE, appNoSurr)
	m.LoadU8(r8, r7, e.offStrStartsLow)
	m.Op(aluTest, r8, r8, false)
	m.Jcc(condNE, e.bailAppendEarly)
	m.Bind(appNoSurr)
	e.emitAppendCopy()
	// Scalar metadata updates on t (and s if rope builder): zero pointer writes.
	m.Load(r3, r7, e.offStrLength)
	m.Load(r8, r6, e.offStrLength)
	m.Op(aluAdd, r8, r3, true)
	m.Store(r6, e.offStrLength, r8)
	m.LoadU8(r8, r7, e.offStrASCII)
	m.LoadU8(r9, r6, e.offStrASCII)
	m.Op(aluAnd, r9, r8, false)
	m.Store8(r6, e.offStrASCII, r9)
	m.LoadU8(r10, r7, e.offStrEndsHigh)
	m.Store8(r6, e.offStrEndsHigh, r10)

	// If rope builder (r5 = s.left != nil), update s too.
	appMetaDone := m.NewLabel()
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condE, appMetaDone)
	m.Load(r9, r4, e.offStrLength)
	m.Op(aluAdd, r9, r3, true)
	m.Store(r4, e.offStrLength, r9)
	m.LoadU8(r9, r4, e.offStrASCII)
	m.Op(aluAnd, r9, r8, false)
	m.Store8(r4, e.offStrASCII, r9)
	m.Store8(r4, e.offStrEndsHigh, r10)
	m.Bind(appMetaDone)

	m.Bind(appCounted)
	// Increment r.jit.appended (r2 still holds *Runtime).
	m.Load(r8, r2, e.offRtJIT)
	m.Load(r9, r8, e.offJitAppended)
	m.OpImm(aluAdd, r9, 1, true)
	m.Store(r8, e.offJitAppended, r9)

	// Fast keep write: if the call's keep cell (the frame's slot st.Keep
	// past ctx.Stack) holds s already, skip storeRef and return directly!
	m.Bind(returnKeep)
	m.Load(r3, r1, e.offStKeep)
	m.ShiftImm(shiftLeft, r3, 4, true)
	m.Load(r8, rS, e.offCtxStack)
	m.Op(aluAdd, r3, r8, true)
	m.MovImm(r8, e.stringBits)
	m.Store(r3, e.offValNum, r8)
	m.Load(r9, r3, e.offValRef)
	slowKeep := m.NewLabel()
	m.Op(aluCmp, r9, r4, true)
	m.Jcc(condNE, slowKeep)

	// Zero-barrier fast return (counted in appended above).
	m.Store(rS, e.offCtxGoLast, r1)
	m.StoreImm(rS, e.offCtxGoState, 0)
	m.StoreImm(rS, e.offCtxGoStatus, 0)
	m.Load(r8, r1, e.offStOp)
	m.Store(rS, e.offCtxGoOp, r8)
	m.Load(r8, r1, e.offStKeep)
	m.Store(rS, e.offCtxGoKeep, r8)
	m.JmpReg(r0)

	// Keep cell changed: switch rS to *jitStringScratch, store s via storeRef, finishReturn.
	m.Bind(slowKeep)
	m.Load(r3, r2, e.offRtJIT)
	m.Load(r3, r3, e.offJitStr)
	m.Store(r3, e.offSsSaveCtx, rS)
	m.Store(r3, e.offSsSaveSt, r1)
	m.Store(r3, e.offSsSaveBack, r0)
	m.MovRR(rS, r3)
	e.emitStoreKeepResult(r4)
	m.Jmp(e.finishReturn)

	// =========================================================================
	// Int32 operand: format exact int32 into numBuf[0] and append directly to t.buf!
	// Entry: rS=ctx, r1=st, r0=back, r2=*Runtime, r4=s, r5=s.left, r6=t, r7=b.Num.
	// =========================================================================
	m.Bind(appendInt32)
	// Length limit check before switching to scratch.
	m.Load(r8, r4, e.offStrLength)
	m.MovImm(r9, e.maxStringLength-64)
	m.Op(aluCmp, r8, r9, true)
	m.Jcc(condA, e.bailAppendEarly)

	// Switch rS to *jitStringScratch and save ctx/st/back.
	m.Load(r3, r2, e.offRtJIT)
	m.Load(r3, r3, e.offJitStr)
	m.Store(r3, e.offSsSaveCtx, rS)
	m.Store(r3, e.offSsSaveSt, r1)
	m.Store(r3, e.offSsSaveBack, r0)
	m.MovRR(r9, r4)  // r9 = s (preserved by emitTryInt32 & formatInt32Sub)
	m.MovRR(r10, r6) // r10 = t (preserved by emitTryInt32 & formatInt32Sub)
	m.MovRR(r11, r5) // r11 = s.left (preserved by emitTryInt32 & formatInt32Sub)
	m.MovRR(rS, r3)

	e.emitTryInt32(r7, e.bailAppend)
	// Format r4 (signed int64) into ss.numBuf[0][16].
	m.Lea(r5, rS, e.offSsNumBuf+16)
	appFmtBack := m.NewLabel()
	m.LeaLabel(r8, appFmtBack)
	m.Jmp(e.formatInt32Sub)
	m.Bind(appFmtBack)
	// r4 = dptr, r5 = dlen (1..11).
	m.Store(rS, e.offSsSaveTotal, r5)

	// Capacity check: len(t.buf) + dlen <= cap(t.buf).
	m.Load(r2, r10, e.offTailBuf+8) // start
	m.MovRR(r3, r2)
	m.Op(aluAdd, r3, r5, true) // end
	m.Load(r6, r10, e.offTailBuf+16)
	m.Op(aluCmp, r3, r6, true)
	m.Jcc(condA, e.bailAppend)

	// Copy dlen bytes into t.buf[start:end].
	m.MovRR(r6, r5)               // len
	m.MovRR(r5, r4)               // src
	m.Load(r4, r10, e.offTailBuf) // t.buf.data
	m.Op(aluAdd, r4, r2, true)    // dst
	appIntCp := m.NewLabel()
	m.LeaLabel(r8, appIntCp)
	m.Jmp(e.copyBytesSub)
	m.Bind(appIntCp)

	// Update t (and s if rope builder) scalar metadata.
	m.Store(r10, e.offTailBuf+8, r3)
	m.Store(r10, e.offStrS+8, r3)
	m.Load(r2, rS, e.offSsSaveTotal) // dlen
	m.Load(r4, r10, e.offStrLength)
	m.Op(aluAdd, r4, r2, true)
	m.Store(r10, e.offStrLength, r4)
	m.MovImm(r4, 0)
	m.Store8(r10, e.offStrEndsHigh, r4)

	appIntMetaDone := m.NewLabel()
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, appIntMetaDone)
	m.Load(r4, r9, e.offStrLength)
	m.Op(aluAdd, r4, r2, true)
	m.Store(r9, e.offStrLength, r4)
	m.MovImm(r4, 0)
	m.Store8(r9, e.offStrEndsHigh, r4)
	m.Bind(appIntMetaDone)

	// Increment r.jit.appended.
	m.Load(r2, rS, e.offSsRt)
	m.Load(r2, r2, e.offRtJIT)
	m.Load(r3, r2, e.offJitAppended)
	m.OpImm(aluAdd, r3, 1, true)
	m.Store(r2, e.offJitAppended, r3)

	e.emitStoreKeepResult(r9)
	m.Jmp(e.finishReturn)
}

// emitAppendCopy is RoutineAppend's copy of a flat string operand onto its
// builder's tail: where len(t.buf) + len(x.s) fits cap(t.buf), x's bytes
// copied to the end of the buffer and the buffer's and the tail's byte
// lengths grown; otherwise Go's routine, which grows the buffer. Entry:
// r6 = t, r7 = x, r9 = len(x.s); it writes r3, r8, r10 and r11.
func (e *emitter) emitAppendCopy() {
	m := e.m
	// Capacity check: end = len(t.buf) + len(x.s) <= cap(t.buf).
	m.Load(r10, r6, e.offTailBuf+8) // r10 = start
	m.MovRR(r11, r10)
	m.Op(aluAdd, r11, r9, true)     // r11 = end
	m.Load(r8, r6, e.offTailBuf+16) // cap(t.buf)
	m.Op(aluCmp, r11, r8, true)
	m.Jcc(condA, e.bailAppendEarly) // cold growth in Go

	// Copy x.s into t.buf[start:end].
	m.Load(r8, r6, e.offTailBuf)
	m.Op(aluAdd, r8, r10, true) // r8 = dst
	m.Load(r3, r7, e.offStrS)   // r3 = src
	appMulti := m.NewLabel()
	appCopied := m.NewLabel()
	m.OpImm(aluCmp, r9, 1, true)
	m.Jcc(condNE, appMulti)
	m.LoadU8(r10, r3, 0)
	m.Store8(r8, 0, r10)
	m.Jmp(appCopied)

	m.Bind(appMulti)
	appLoop8 := m.NewLabel()
	appTail := m.NewLabel()
	appLoop1 := m.NewLabel()
	m.Bind(appLoop8)
	m.OpImm(aluCmp, r9, 8, true)
	m.Jcc(condB, appTail)
	m.Load(r10, r3, 0)
	m.Store(r8, 0, r10)
	m.OpImm(aluAdd, r8, 8, true)
	m.OpImm(aluAdd, r3, 8, true)
	m.OpImm(aluSub, r9, 8, true)
	m.Jmp(appLoop8)
	m.Bind(appTail)
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, appCopied)
	m.Bind(appLoop1)
	m.LoadU8(r10, r3, 0)
	m.Store8(r8, 0, r10)
	m.OpImm(aluAdd, r8, 1, true)
	m.OpImm(aluAdd, r3, 1, true)
	m.OpImm(aluSub, r9, 1, true)
	m.Jcc(condNE, appLoop1)

	m.Bind(appCopied)
	m.Store(r6, e.offTailBuf+8, r11)
	m.Store(r6, e.offStrS+8, r11)
}

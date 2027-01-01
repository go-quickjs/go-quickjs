package regexpgen

import "math"

// emitCopyBytes emits copyBytesSub: copies r2 bytes from r1 (src) to r0 (dst),
// returning r0 = dst + len. Clobbers r1, r2, r3; preserves rRX and r4..r11.
func (e *emitter) emitCopyBytes() {
	m := e.m
	m.Bind(e.copyBytesSub)
	// Source and destination are disjoint. Write the first and last
	// words of a short piece, allowing the stores to overlap but never
	// reading or writing past an end. A gap or capture may be empty.
	larger, lastByte, done := m.NewLabel(), m.NewLabel(), m.NewLabel()
	m.OpImm(aluCmp, r2, 4, true)
	m.Jcc(condAE, larger)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, done)
	m.OpImm(aluCmp, r2, 1, true)
	m.Jcc(condE, lastByte)
	m.LoadU16(r3, r1, 0)
	m.Store16(r0, 0, r3)
	m.Bind(lastByte)
	m.Op(aluAdd, r0, r2, true)
	m.Op(aluAdd, r1, r2, true)
	m.LoadU8(r3, r1, -1)
	m.Store8(r0, -1, r3)
	m.Bind(done)
	m.JmpReg(r8)

	// A piece of 4 bytes or more: as common as a shorter one in a
	// replacement's text, so laid with it.
	func() {
		loop, tail := m.NewLabel(), m.NewLabel()
		m.Bind(larger)
		m.OpImm(aluCmp, r2, 8, true)
		m.Jcc(condAE, loop)
		m.LoadU32(r3, r1, 0)
		m.Store32(r0, 0, r3)
		m.Op(aluAdd, r0, r2, true)
		m.Op(aluAdd, r1, r2, true)
		m.LoadU32(r3, r1, -4)
		m.Store32(r0, -4, r3)
		m.JmpReg(r8)

		e.loop(loop)
		m.OpImm(aluCmp, r2, 8, true)
		m.Jcc(condBE, tail)
		m.Load(r3, r1, 0)
		m.Store(r0, 0, r3)
		m.OpImm(aluAdd, r0, 8, true)
		m.OpImm(aluAdd, r1, 8, true)
		m.OpImm(aluSub, r2, 8, true)
		m.Jmp(loop)
		m.Bind(tail)
		m.Op(aluAdd, r0, r2, true)
		m.Op(aluAdd, r1, r2, true)
		m.Load(r3, r1, -8)
		m.Store(r0, -8, r3)
		m.JmpReg(r8)
	}()
}

// emitStoreKeepStr stores TagString | strReg into the call's keep cell and
// leaves the boxed Value in r8. Preserves rRX; clobbers r0..r3, r8.
func (e *emitter) emitStoreKeepStr(strReg vreg) {
	m := e.m
	m.MovRR(r8, strReg)
	m.MovImm(r1, e.stringBits)
	m.Op(aluOr, r8, r1, true)
	m.Load(r2, rRX, e.offRxSaveCtx)
	m.Load(r3, rRX, e.offRxSaveSt)
	m.Load(r3, r3, e.offStKeep)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Load(r0, r2, e.offCtxStack)
	m.Op(aluAdd, r0, r3, true)
	m.Store(r0, 0, r8)
}

// emitReplace emits RoutineReplace and RoutineReplaceAll:
// String.prototype.replace(re, repl) and String.prototype.replaceAll(re, repl)
// of an intrinsic RegExp and a string replacement, plain or a $-template,
// once and global, its result used or not, over ASCII and UTF-16 subjects
// and replacements, ropes flattened first. A function replacement goes to
// Go.
func (e *emitter) emitReplace(lReplace, lReplaceAll label) {
	m := e.m
	replaceCommon := m.NewLabel()

	m.Align(16)
	m.Bind(lReplace)
	m.MovImm(r7, 0)
	m.Jmp(replaceCommon)

	m.Align(16)
	m.Bind(lReplaceAll)
	m.MovImm(r7, flagReplaceAll)

	m.Bind(replaceCommon)
	// Entry: rRX = ctx, r0 = back, r1 = st, r7 = initial flags (0 or flagReplaceAll).
	// Fast prologue checks (bailEarly if any fails).
	m.Load(r2, rRX, e.offCtxHost) // r2 = r (*Runtime)
	m.Load(r8, r2, e.offRTMeter)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condNE, e.bailEarly)
	m.Load(r8, r2, e.offRTDebug)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condNE, e.bailEarly)
	m.Load(r8, r2, e.offRTGoWork)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condNE, e.bailEarly)

	m.Load(r3, r2, e.offRTJIT)
	m.Load(r4, r3, e.offJITRx) // r4 = *jitRegExpScratch
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condE, e.bailEarly)
	m.Load(r5, r2, e.offRTRealm) // r5 = r.Realm
	m.Load(r6, r5, e.offRealmRx) // r6 = *jitRegExpRealm
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condE, e.bailEarly)

	// Switch rRX to *jitRegExpScratch and save caller registers.
	m.Store(r4, e.offRxSaveCtx, rRX)
	m.Store(r4, e.offRxSaveSt, r1)
	m.Store(r4, e.offRxSaveBack, r0)
	m.Store(r4, e.offRxSaveFlag, r7)
	m.MovRR(r9, rRX) // r9 = ctx
	m.MovRR(rRX, r4) // rRX = *jitRegExpScratch
	m.StoreImm(rRX, e.offNCLeft, int32(e.nativePoll))
	m.StoreImm(rRX, e.offRxPollLeft, int32(e.nativePoll))

	e.emitPrepSubj(e.refillPrepReplace, true)

	// GoArgs[2] (arg0 = RegExp): intrinsic RegExp with pristine RegExp.prototype.
	m.Load(r8, r9, e.offCtxGoArgs+32)
	e.emitCheckTagRef(r3, r8, r10, e.objectBits, e.bail) // r3 = o (Object Ref)
	e.emitRefToPtr(r0, r3, r10)
	m.LoadU32(r10, r6, e.offRxRealmInitID)
	m.Op(aluTest, r10, r10, false)
	m.Jcc(condE, e.bail)
	m.LoadU32(r8, r0, e.offHdrAux32)
	m.Op(aluCmp, r8, r10, false)
	m.Jcc(condNE, e.bail)
	// Cache o.Vals PropStore ptr in saveVals and *regexpData in saveRd while
	// r0 = oPtr is live.
	m.LoadU32(r8, r0, e.offObjHdrVals)
	e.emitRefToPtr(r8, r8, r10)
	m.Store(rRX, e.offRxSaveVals, r8)
	e.emitLoadRegExpData(r11, r0, r8, e.bail)
	m.Store(rRX, e.offRxSaveRd, r11)
	m.Load(r8, r11, e.offRdRealm)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, e.bail)
	// Load fast = &rd.re.core.fast while r11 = *regexpData is live.
	m.Load(r8, r11, e.offRdRe)
	m.Load(r8, r8, 0)
	m.Lea(r10, r8, e.fastOffset)
	m.Store(rRX, e.offRxSaveFast, r10)
	e.emitCheckRegexpProtoPristine(r8, r10, e.bail)
	m.Store(rRX, e.offRxSaveRec, r3)

	// GoArgs[3] (arg1 = replacement): a String (ASCII or UTF-16, a rope
	// flattened). A function replacement goes to Go, which calls it.
	m.Load(r8, r9, e.offCtxGoArgs+48)
	argOK := m.NewLabel()
	e.emitCheckTagRef(r11, r8, r10, e.stringBits, e.bail) // r11 = tv (String Ref)
	// Replacement string (ASCII or UTF-16):
	e.emitUnwrapThinStr(r11, r8, r10) // r8 = tvPtr, r10 = Kind
	m.Store(rRX, e.offRxSaveTv, r11)
	repTvFlat := m.NewLabel()
	m.OpImm(aluCmp, r10, e.heapKindConsString, false)
	repTvPrep := m.NewLabel()
	m.Jcc(condE, repTvPrep)
	e.rare(func() {
		m.Bind(repTvPrep)
		m.MovImm(r1, uint64(e.refillPrepTv))
		afterPrepRepTv := m.NewLabel()
		m.LeaLabel(r0, afterPrepRepTv)
		m.Load(r8, rRX, e.offRxRefill)
		m.JmpReg(r8)
		m.Bind(afterPrepRepTv)
		m.Load(r11, rRX, e.offRxSaveTv)
		e.emitUnwrapThinStr(r11, r8, r10)
		m.Store(rRX, e.offRxSaveTv, r11)
		m.OpImm(aluCmp, r10, e.heapKindConsString, false)
		m.Jcc(condE, e.bail)
		m.Load(r1, rRX, e.offRxSaveSt)
		m.Load(r2, rRX, e.offRxRT)
		m.Load(r3, rRX, e.offRxSaveRec)
		m.Load(r4, rRX, e.offRxSaveSubj)
		m.Load(r5, r2, e.offRTRealm)
		m.Load(r6, r5, e.offRealmRx)
		m.Load(r7, rRX, e.offRxSaveFlag)
		m.Jmp(repTvFlat)
	})
	m.Bind(repTvFlat)
	// Check st.Unused -> flagUnused (only for replace string replacement, not replaceAll).
	m.OpImm(aluTest, r7, flagReplaceAll, false)
	m.Jcc(condNE, argOK)
	m.LoadU8(r8, r1, e.offStUnused)
	m.Op(aluTest, r8, r8, false)
	m.Jcc(condE, argOK)
	m.OpImm(aluOr, r7, flagUnused, false)

	m.Bind(argOK)
	m.Store(rRX, e.offRxSaveFlag, r7)

	// Reload fast = &rd.re.core.fast saved above.
	m.Load(r10, rRX, e.offRxSaveFast)

	// Bounds checks: n = groupCount + 1 <= capMax/2, counters <= 32, emptyChecks <= 32.
	m.LoadU32(r8, r10, e.offFastGrpCnt)
	m.OpImm(aluAdd, r8, 1, true)
	m.OpImm(aluCmp, r8, e.capMax/2, true)
	m.Jcc(condA, e.bail)
	m.ShiftImm(shiftLeft, r8, 1, true) // width = 2 * n
	m.Store(rRX, e.offRxSaveWid, r8)
	m.Store(rRX, e.offRxSaveN, r8) // output stride, reduced on refill for plain text

	m.LoadU32(r8, r10, e.offFastCounters)
	m.OpImm(aluCmp, r8, 32, false)
	m.Jcc(condA, e.bail)
	m.LoadU32(r8, r10, e.offFastEmptyChk)
	m.OpImm(aluCmp, r8, 32, false)
	m.Jcc(condA, e.bail)

	// Require numeric lastIndex (o.Vals[0] < numberLimit) so resetting
	// lastIndex never overwrites a pointer ref without a barrier.
	m.Load(r8, rRX, e.offRxSaveVals)
	m.Load(r11, r8, 0) // r11 = lastIndex bits
	m.MovImm(r8, e.numberLimit)
	m.Op(aluCmp, r11, r8, true)
	m.Jcc(condAE, e.bail)

	// Load fast.Flags into r9; replaceAll requires FlagGlobal != 0.
	m.LoadU32(r9, r10, e.offFastFlags)
	repAllOK := m.NewLabel()
	m.OpImm(aluTest, r7, flagReplaceAll, false)
	m.Jcc(condE, repAllOK)
	m.OpImm(aluTest, r9, e.flagGlobal, false)
	m.Jcc(condE, e.bail)
	m.Bind(repAllOK)

	// Interrupt / deadline check: when r.abort or r.ctxDone is not nil, tick
	// between global matches.
	e.emitInterruptSetup(true, loopIfGlobal)
	replaceStopped := m.NewLabel()
	e.stopTo = replaceStopped

	// Initial start position:
	// Global -> 0. Non-global sticky -> ToLength(lastIndex). Non-global non-sticky -> 0.
	startZero := m.NewLabel()
	havePos := m.NewLabel()
	m.OpImm(aluTest, r9, e.flagGlobal, false)
	m.Jcc(condNE, startZero)
	m.OpImm(aluTest, r9, e.flagSticky, false)
	m.Jcc(condE, startZero)

	// Sticky non-global: ToLength(r11) clamped to maxStringLength + 1.
	liZero := m.NewLabel()
	liClamp := m.NewLabel()
	m.MovGPRToF(f0, r11)
	m.FCmpLEZeroOrNaN(f0, liZero)
	m.MovImm(r8, math.Float64bits(float64(e.maxStrLen)))
	m.MovGPRToF(f1, r8)
	m.FCmpGT(f0, f1, liClamp)
	m.CvtFToI64Trunc(r11, f0)
	m.Jmp(havePos)
	m.Bind(liZero)
	m.MovImm(r11, 0)
	m.Jmp(havePos)
	m.Bind(liClamp)
	m.MovImm(r11, e.maxStrLen+1)
	m.Jmp(havePos)

	m.Bind(startZero)
	m.MovImm(r11, 0)

	m.Bind(havePos)
	// r4 = subjRef, r11 = start, r9 = fast.Flags, r10 = fast.
	m.Load(r8, rRX, e.offRxSaveStrs)     // cached subjPtr from emitPrepSubj
	m.LoadU32(r8, r8, e.offStrHdrLength) // r8 = subjLen
	posOK := m.NewLabel()
	m.Op(aluCmp, r11, r8, true)
	m.Jcc(condBE, posOK)
	// Sticky start > subjLen: reset lastIndex = 0 and return Str(subj).
	m.Load(r3, rRX, e.offRxSaveVals)
	m.StoreImm(r3, 0, 0)
	e.emitStoreKeepStr(r4)
	m.Jmp(e.giveAndReturn)

	m.Bind(posOK)
	// KI-39: if wide && (flags & FlagUnicode) && pos > 0 && pos < subjLen:
	// back up if pos splits a surrogate pair (sticky non-global start).
	repPairDone := m.NewLabel()
	m.OpImm(aluTest, r7, flagWide, false)
	m.Jcc(condE, repPairDone)
	m.OpImm(aluTest, r9, e.flagUnicode, false)
	m.Jcc(condE, repPairDone)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, repPairDone)
	m.Op(aluCmp, r11, r8, true)
	m.Jcc(condAE, repPairDone)
	m.MovRR(r0, r4)
	retRepPairU16 := m.NewLabel()
	m.LeaLabel(r8, retRepPairU16)
	m.Jmp(e.strUnits16PtrSub)
	m.Bind(retRepPairU16)
	m.LoadIdx16(r1, r0, r11)
	m.OpImm(aluAnd, r1, 0xFC00, false)
	m.OpImm(aluCmp, r1, 0xDC00, false)
	m.Jcc(condNE, repPairDone)
	m.Lea(r2, r11, -1)
	m.LoadIdx16(r1, r0, r2)
	m.OpImm(aluAnd, r1, 0xFC00, false)
	m.OpImm(aluCmp, r1, 0xD800, false)
	m.Jcc(condNE, repPairDone)
	m.OpImm(aluSub, r11, 1, true)
	m.Bind(repPairDone)
	m.Store(rRX, e.offRxSavePos, r11)

	// ------------------------------------------------------------------
	// Parse the replacement template BEFORE
	// matching or mutating anything:
	//   savePieces = 0 if no '$' in tv; otherwise 1..piecesMax pieces.
	// ------------------------------------------------------------------
	m.StoreImm(rRX, e.offRxSavePcs, 0)
	m.StoreImm(rRX, e.offRxSaveGL, 0)
	tmplDone := m.NewLabel()

	m.Load(r0, rRX, e.offRxSaveTv)
	m.Load(r1, rRX, e.offRxEmptyStr)
	m.Op(aluCmp, r0, r1, true)
	m.Jcc(condE, tmplDone)
	e.emitCallStrBytesPtr()
	m.MovRR(r5, r0)                       // r5 = tvPtr
	m.LoadU32(r6, r1, e.offStrHdrByteLen) // r6 = len(tv.s) (bytes)
	m.Op(aluTest, r6, r6, false)
	m.Jcc(condE, tmplDone)

	// Fast scan for '$' in tv[0..tvLen).
	m.MovImm(r0, 0)
	scanDollar := m.NewLabel()
	hasDollar := m.NewLabel()
	e.loop(scanDollar)
	m.Op(aluCmp, r0, r6, true)
	m.Jcc(condAE, tmplDone)
	m.LoadIdx8(r1, r5, r0)
	m.OpImm(aluCmp, r1, '$', false)
	m.Jcc(condE, hasDollar)
	m.OpImm(aluAdd, r0, 1, true)
	m.Jmp(scanDollar)

	// Parse $-template into rx.pieces[0..numPieces-1].
	// Registers: r5 = tvPtr, r6 = tvLen, r2 = i, r3 = numPieces,
	// r4 = &rx.pieces[0], r11 = groupCount (fast.GroupCount).
	m.Bind(hasDollar)
	// During parsing saveRunAt holds the last closing '>', or -1
	// once we know the rest of the template contains none.
	m.StoreImm(rRX, e.offRxSaveRunAt, 0)
	m.MovImm(r2, 0)
	m.MovImm(r3, 0)
	m.Lea(r4, rRX, e.offRxPieces)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.LoadU32(r11, r10, e.offFastGrpCnt)

	// Append the next run of literal text, coalescing with
	// previous rxPieceText if prev.hi == r2.
	pLoop := m.NewLabel()
	pDone := m.NewLabel()
	pTextByte := m.NewLabel()
	pTextNew := m.NewLabel()
	pNext := m.NewLabel()

	// Emit a non-text piece (kind in r0, lo in r1, consume extra bytes in r9):
	pEmitPiece := m.NewLabel()

	e.loop(pLoop)
	m.Op(aluCmp, r2, r6, true)
	m.Jcc(condAE, pDone)
	m.LoadIdx8(r0, r5, r2)
	m.OpImm(aluCmp, r0, '$', false)
	m.Jcc(condNE, pTextByte)
	// Check i + 1 < tvLen.
	m.Lea(r7, r2, 1)
	m.Op(aluCmp, r7, r6, true)
	m.Jcc(condAE, pTextByte)
	m.LoadIdx8(r8, r5, r7) // r8 = c = tv[i+1]

	// $$ -> literal '$' (tv[i:i+1]), i++ extra.
	notDD := m.NewLabel()
	m.OpImm(aluCmp, r8, '$', false)
	m.Jcc(condNE, notDD)
	// Append text [r2, r2+1) then advance r2 by 2.
	// Inline appendText(r2, r2+1) with extra r2++:
	ddNew := m.NewLabel()
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, ddNew)
	m.Lea(r0, r3, -1)
	m.ImulImm(r0, r0, e.sizeRxPiece)
	m.Op(aluAdd, r0, r4, true)
	m.LoadU8(r1, r0, e.offPieceKind)
	m.OpImm(aluCmp, r1, rxPieceText, false)
	m.Jcc(condNE, ddNew)
	m.Load(r1, r0, e.offPieceHi)
	m.Op(aluCmp, r1, r2, true)
	m.Jcc(condNE, ddNew)
	m.OpImm(aluAdd, r1, 1, true)
	m.Store(r0, e.offPieceHi, r1)
	m.OpImm(aluAdd, r2, 2, true)
	m.Jmp(pLoop)
	m.Bind(ddNew)
	m.OpImm(aluCmp, r3, e.piecesMax, true)
	m.Jcc(condAE, e.bail)
	m.ImulImm(r0, r3, e.sizeRxPiece)
	m.Op(aluAdd, r0, r4, true)
	m.MovImm(r1, rxPieceText)
	m.Store8(r0, e.offPieceKind, r1)
	m.Store(r0, e.offPieceLo, r2)
	m.Lea(r1, r2, 1)
	m.Store(r0, e.offPieceHi, r1)
	m.OpImm(aluAdd, r3, 1, true)
	m.OpImm(aluAdd, r2, 2, true)
	m.Jmp(pLoop)

	// $& -> pieceGroup(0), consume 2.
	m.Bind(notDD)
	notAmp := m.NewLabel()
	m.OpImm(aluCmp, r8, '&', false)
	m.Jcc(condNE, notAmp)
	m.MovImm(r0, rxPieceGroup)
	m.MovImm(r1, 0)
	m.MovImm(r9, 2)
	m.Jmp(pEmitPiece)

	// $` -> pieceBefore, consume 2.
	m.Bind(notAmp)
	notBef := m.NewLabel()
	m.OpImm(aluCmp, r8, '`', false)
	m.Jcc(condNE, notBef)
	m.MovImm(r0, rxPieceBefore)
	m.MovImm(r1, 0)
	m.MovImm(r9, 2)
	m.Jmp(pEmitPiece)

	// $' -> pieceAfter, consume 2.
	m.Bind(notBef)
	notAft := m.NewLabel()
	m.OpImm(aluCmp, r8, '\'', false)
	m.Jcc(condNE, notAft)
	m.MovImm(r0, rxPieceAfter)
	m.MovImm(r1, 0)
	m.MovImm(r9, 2)
	m.Jmp(pEmitPiece)

	// $< -> if HasNamed == 0, literal '$'; if HasNamed != 0, parse $<name>.
	m.Bind(notAft)
	notNamed := m.NewLabel()
	m.OpImm(aluCmp, r8, '<', false)
	m.Jcc(condNE, notNamed)
	m.LoadU8(r0, r10, e.offFastHasNamed)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condE, pTextByte)
	// Scan forward from i+2 for '>'. Without '>', '$' is literal text.
	scanGt := m.NewLabel()
	foundGt := m.NewLabel()
	noGt := m.NewLabel()
	m.Load(r7, rRX, e.offRxSaveRunAt)
	m.OpImm(aluCmp, r7, -1, true)
	m.Jcc(condE, pTextByte)
	m.Lea(r7, r2, 2)
	e.loop(scanGt)
	m.Op(aluCmp, r7, r6, true)
	m.Jcc(condAE, noGt)
	m.LoadIdx8(r0, r5, r7)
	m.OpImm(aluCmp, r0, '>', false)
	m.Jcc(condE, foundGt)
	m.OpImm(aluAdd, r7, 1, true)
	m.Jmp(scanGt)
	m.Bind(noGt)
	m.StoreImm(rRX, e.offRxSaveRunAt, -1)
	m.Jmp(pTextByte)

	// Found '>' at r7; name is tv[r2+2 : r7]. Preserve parser regs across refill.
	m.Bind(foundGt)
	m.Store(rRX, e.offRxSaveStt, r2)    // save i
	m.Store(rRX, e.offRxSaveOutLen, r3) // save numPieces
	m.Store(rRX, e.offRxSaveRunAt, r7)  // save end (index of '>')
	haveRepGL := m.NewLabel()
	m.Load(r0, rRX, e.offRxSaveGL)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condNE, haveRepGL)
	e.emitLoadGroupsLayout(false)
	m.Bind(haveRepGL)

	// Search gl.rawNames[0..m-1] for tv[i+2 : end].
	// r0 = gl, r1 = &rawNames[0], r8 = m, r9 = k.
	m.Load(r0, rRX, e.offRxSaveTv)
	retNmTv := m.NewLabel()
	m.LeaLabel(r8, retNmTv)
	m.Jmp(e.strBytesPtrSub)
	m.Bind(retNmTv)
	m.MovRR(r5, r0)
	m.Load(r0, rRX, e.offRxSaveGL)
	m.Load(r1, r0, e.offGLRawNames)
	m.Load(r8, r0, e.offGLRawNames+8)
	m.Load(r2, rRX, e.offRxSaveStt)
	m.Load(r7, rRX, e.offRxSaveRunAt)
	m.Lea(r10, r2, 2)
	m.MovRR(r11, r7)
	m.Op(aluSub, r11, r10, true) // r11 = nameLen
	m.Op(aluAdd, r10, r5, true)  // r10 = namePtr = tvPtr + i + 2
	m.MovImm(r9, 0)              // k = 0

	nmLoop := m.NewLabel()
	nmMiss := m.NewLabel()
	nmHit := m.NewLabel()
	nmNext := m.NewLabel()
	e.loop(nmLoop)
	m.Op(aluCmp, r9, r8, true)
	m.Jcc(condAE, nmMiss)
	m.MovRR(r3, r9)
	m.ShiftImm(shiftLeft, r3, 4, true)
	m.Op(aluAdd, r3, r1, true) // &rawNames[k]
	m.Load(r4, r3, 8)          // len(rawNames[k])
	m.Op(aluCmp, r4, r11, true)
	m.Jcc(condNE, nmNext)
	m.Load(r3, r3, 0) // rawNames[k].ptr
	m.MovImm(r4, 0)
	nmCmp := m.NewLabel()
	e.loop(nmCmp)
	m.Op(aluCmp, r4, r11, true)
	m.Jcc(condAE, nmHit)
	m.LoadIdx8(r0, r3, r4)
	m.LoadIdx8(r6, r10, r4)
	m.Op(aluCmp, r0, r6, false)
	m.Jcc(condNE, nmNext)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(nmCmp)
	m.Bind(nmNext)
	m.OpImm(aluAdd, r9, 1, true)
	m.Jmp(nmLoop)

	// Matched rawNames[r9]: check len(gl.groups[r9]).
	m.Bind(nmHit)
	m.Load(r0, rRX, e.offRxSaveGL)
	m.Load(r3, r0, e.offGLGroups)
	m.ImulImm(r4, r9, 24)
	m.Op(aluAdd, r3, r4, true) // &gl.groups[k]
	m.Load(r4, r3, 8)          // gsLen
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condE, nmMiss)
	m.MovRR(r1, r9) // r1 = k (for rxPieceNamed)
	m.MovImm(r0, rxPieceNamed)
	nmDup := m.NewLabel()
	m.OpImm(aluCmp, r4, 1, true)
	m.Jcc(condNE, nmDup)
	// Single group for this name: emit direct rxPieceGroup(gs[0])!
	m.Load(r3, r3, 0)
	m.Load(r1, r3, 0)
	m.MovImm(r0, rxPieceGroup)
	m.Bind(nmDup)
	// Restore parser registers and emit piece advancing past '>'.
	m.MovRR(r4, r0) // preserve piece kind across strBytesPtrSub
	m.MovRR(r7, r1) // preserve piece lo across strBytesPtrSub
	m.Load(r0, rRX, e.offRxSaveTv)
	retNmDupTv := m.NewLabel()
	m.LeaLabel(r8, retNmDupTv)
	m.Jmp(e.strBytesPtrSub)
	m.Bind(retNmDupTv)
	m.MovRR(r5, r0)
	m.LoadU32(r6, r1, e.offStrHdrByteLen)
	m.MovRR(r0, r4)
	m.MovRR(r1, r7)
	m.Load(r2, rRX, e.offRxSaveStt)
	m.Load(r3, rRX, e.offRxSaveOutLen)
	m.Load(r7, rRX, e.offRxSaveRunAt)
	m.Lea(r9, r7, 1)
	m.Op(aluSub, r9, r2, true) // consumed = (end + 1) - i
	m.Lea(r4, rRX, e.offRxPieces)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.LoadU32(r11, r10, e.offFastGrpCnt)
	m.Jmp(pEmitPiece)

	// Unknown group name: expands to empty string (advance i = end + 1).
	m.Bind(nmMiss)
	m.Load(r0, rRX, e.offRxSaveTv)
	retNmMissTv := m.NewLabel()
	m.LeaLabel(r8, retNmMissTv)
	m.Jmp(e.strBytesPtrSub)
	m.Bind(retNmMissTv)
	m.MovRR(r5, r0)
	m.LoadU32(r6, r1, e.offStrHdrByteLen)
	m.Load(r2, rRX, e.offRxSaveRunAt)
	m.OpImm(aluAdd, r2, 1, true)
	m.Load(r3, rRX, e.offRxSaveOutLen)
	m.Lea(r4, rRX, e.offRxPieces)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.LoadU32(r11, r10, e.offFastGrpCnt)
	m.Jmp(pLoop)

	// $0..$9 -> 1- or 2-digit group reference if in [1..groupCount].
	m.Bind(notNamed)
	m.Lea(r1, r8, -'0') // d1 = c - '0'
	m.OpImm(aluCmp, r1, 9, false)
	m.Jcc(condA, pTextByte) // not a digit -> literal '$'
	m.MovImm(r9, 2)         // consumed = 2 ($ + 1 digit)
	// Try 2nd digit if i + 2 < tvLen:
	chkDigit1 := m.NewLabel()
	m.Lea(r7, r2, 2)
	m.Op(aluCmp, r7, r6, true)
	m.Jcc(condAE, chkDigit1)
	m.LoadIdx8(r0, r5, r7)
	m.OpImm(aluSub, r0, '0', false)
	m.OpImm(aluCmp, r0, 9, false)
	m.Jcc(condA, chkDigit1)
	// two = d1 * 10 + d2
	m.ImulImm(r7, r1, 10)
	m.Op(aluAdd, r7, r0, true)
	m.OpImm(aluCmp, r7, 1, true)
	m.Jcc(condB, chkDigit1)
	m.Op(aluCmp, r7, r11, true)
	m.Jcc(condA, chkDigit1)
	m.MovRR(r1, r7) // idx = two
	m.MovImm(r9, 3) // consumed = 3 ($ + 2 digits)
	m.Bind(chkDigit1)
	m.OpImm(aluCmp, r1, 1, true)
	m.Jcc(condB, pTextByte)
	m.Op(aluCmp, r1, r11, true)
	m.Jcc(condA, pTextByte)
	m.MovImm(r0, rxPieceGroup)
	m.Jmp(pEmitPiece)

	// Emit non-text piece (kind=r0, lo=r1, advance=r9).
	m.Bind(pEmitPiece)
	m.OpImm(aluCmp, r3, e.piecesMax, true)
	m.Jcc(condAE, e.bail)
	m.ImulImm(r7, r3, e.sizeRxPiece)
	m.Op(aluAdd, r7, r4, true)
	m.Store8(r7, e.offPieceKind, r0)
	m.Store(r7, e.offPieceLo, r1)
	m.StoreImm(r7, e.offPieceHi, 0)
	m.OpImm(aluAdd, r3, 1, true)
	m.Op(aluAdd, r2, r9, true)
	m.Jmp(pLoop)

	// Find the end of the literal run before appending it. The
	// initial byte can itself be a '$' that named no substitution.
	m.Bind(pTextByte)
	textScan, textEnd := m.NewLabel(), m.NewLabel()
	m.MovRR(r7, r2)
	e.loop(textScan)
	m.OpImm(aluAdd, r7, 1, true)
	m.Op(aluCmp, r7, r6, true)
	m.Jcc(condAE, textEnd)
	m.LoadIdx8(r0, r5, r7)
	m.OpImm(aluCmp, r0, '$', false)
	m.Jcc(condNE, textScan)
	m.Bind(textEnd)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, pTextNew)
	m.Lea(r0, r3, -1)
	m.ImulImm(r0, r0, e.sizeRxPiece)
	m.Op(aluAdd, r0, r4, true)
	m.LoadU8(r1, r0, e.offPieceKind)
	m.OpImm(aluCmp, r1, rxPieceText, false)
	m.Jcc(condNE, pTextNew)
	m.Load(r1, r0, e.offPieceHi)
	m.Op(aluCmp, r1, r2, true)
	m.Jcc(condNE, pTextNew)
	m.Store(r0, e.offPieceHi, r7)
	m.Jmp(pNext)

	m.Bind(pTextNew)
	m.OpImm(aluCmp, r3, e.piecesMax, true)
	m.Jcc(condAE, e.bail)
	m.ImulImm(r0, r3, e.sizeRxPiece)
	m.Op(aluAdd, r0, r4, true)
	m.MovImm(r1, rxPieceText)
	m.Store8(r0, e.offPieceKind, r1)
	m.Store(r0, e.offPieceLo, r2)
	m.Store(r0, e.offPieceHi, r7)
	m.OpImm(aluAdd, r3, 1, true)

	m.Bind(pNext)
	m.MovRR(r2, r7)
	m.Jmp(pLoop)

	m.Bind(pDone)
	// If a $-template produced 0 pieces (e.g. "$<unknown>"), emit a single
	// zero-length text piece so savePieces == 1 does not take the plain path.
	pNonZero := m.NewLabel()
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, pNonZero)
	m.MovImm(r0, rxPieceText)
	m.Store8(r4, e.offPieceKind, r0)
	m.StoreImm(r4, e.offPieceLo, 0)
	m.StoreImm(r4, e.offPieceHi, 0)
	m.MovImm(r3, 1)
	m.Bind(pNonZero)
	m.Store(rRX, e.offRxSavePcs, r3)

	m.Bind(tmplDone)

	// ------------------------------------------------------------------
	// Match collection loop into rx.spans[0..spansMax).
	// Nothing in lastIndex or legacyRegExp is mutated until all matches
	// succeed and outLen is verified <= maxStringLength.
	// ------------------------------------------------------------------
	m.StoreImm(rRX, e.offRxSaveCnt, 0)
	m.StoreImm(rRX, e.offRxSaveIdx, 0) // spansUsed (in int64 slots)
	m.StoreImm(rRX, e.offRxSaveRunAt, -1)

	// Hoist loop-invariant subject length (offRxSaveOutLen) and, for ASCII
	// subjects, subject bytes pointer (offRxSaveStrs) once before matchLoop.
	m.Load(r0, rRX, e.offRxSaveSubj)
	m.Load(r7, rRX, e.offRxSaveFlag)
	hoistWide := m.NewLabel()
	hoistDone := m.NewLabel()
	m.OpImm(aluTest, r7, flagWide, false)
	m.Jcc(condNE, hoistWide)
	e.emitCallStrBytesPtr()
	m.Store(rRX, e.offRxSaveStrs, r0)
	m.LoadU32(r3, r1, e.offStrHdrLength)
	m.Store(rRX, e.offRxSaveOutLen, r3)
	m.Jmp(hoistDone)
	m.Bind(hoistWide)
	e.emitRefToPtr(r1, r0, r8)
	m.LoadU32(r3, r1, e.offStrHdrLength)
	m.Store(rRX, e.offRxSaveOutLen, r3)
	m.Bind(hoistDone)

	matchLoop := m.NewLabel()
	matchGot := m.NewLabel()
	matchEnd := m.NewLabel()
	afterRepNative := m.NewLabel()

	e.loop(matchLoop)
	m.Load(r3, rRX, e.offRxSaveOutLen) // r3 = subjLen
	m.Load(r11, rRX, e.offRxSavePos)
	m.Op(aluCmp, r11, r3, true)
	m.Jcc(condA, matchEnd) // pos > subjLen -> done
	e.emitLoopTick(true, false)

	// Check spans room: spansUsed + width <= spansCap; grow dynamically if needed.
	m.Load(r0, rRX, e.offRxSaveIdx) // r0 = spansUsed
	m.Load(r1, rRX, e.offRxSaveWid)
	m.MovRR(r5, r0)
	m.Op(aluAdd, r5, r1, true)
	m.Load(r6, rRX, e.offRxSpansCap)
	repSpansOK := m.NewLabel()
	m.Op(aluCmp, r5, r6, true)
	repSpansGrow := m.NewLabel()
	m.Jcc(condA, repSpansGrow)
	e.rare(func() {
		m.Bind(repSpansGrow)
		m.Store(rRX, e.offRxSaveNeed, r5)
		m.MovImm(r1, uint64(e.refillGrowReplace))
		afterRepGrow := m.NewLabel()
		m.LeaLabel(r0, afterRepGrow)
		m.Load(r6, rRX, e.offRxRefill)
		m.JmpReg(r6)
		m.Bind(afterRepGrow)
		m.Load(r0, rRX, e.offRxSaveIdx)
		m.Load(r1, rRX, e.offRxSaveWid)
		m.MovRR(r5, r0)
		m.Op(aluAdd, r5, r1, true)
		m.Load(r6, rRX, e.offRxSpansCap)
		m.Op(aluCmp, r5, r6, true)
		m.Jcc(condA, e.bail)
		m.Load(r11, rRX, e.offRxSavePos)
		m.Jmp(repSpansOK)
	})
	m.Bind(repSpansOK)
	// capsPtr = &spansPtr[spansUsed].
	m.ShiftImm(shiftLeft, r0, 3, true)
	m.Load(r5, rRX, e.offRxSpansPtr)
	m.Op(aluAdd, r0, r5, true) // r0 = capsPtr
	m.Store(rRX, e.offRxSaveCaps, r0)

	// Dispatch UTF-16 subjects to unified emitWideMatchStep.
	repWideMatch := m.NewLabel()
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.OpImm(aluTest, r7, flagWide, false)
	m.Jcc(condNE, repWideMatch)

	m.Load(r2, rRX, e.offRxSaveStrs)   // r2 = subjPtr
	m.Load(r3, rRX, e.offRxSaveOutLen) // r3 = subjLen
	m.Load(r10, rRX, e.offRxSaveFast)
	m.LoadU32(r9, r10, e.offFastFlags)

	// ---- Case 1: TrimTail == 1 && FlagGlobal != 0 ----
	notTrim := m.NewLabel()
	m.OpImm(aluTest, r9, e.flagGlobal, false)
	m.Jcc(condE, notTrim)
	m.LoadU8(r5, r10, e.offFastTrimTail)
	m.Op(aluTest, r5, r5, false)
	m.Jcc(condE, notTrim)

	trimPastStart := m.NewLabel()
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condNE, trimPastStart)
	// pos == 0: try ASCIICode with sticky=1 (anchored alternative at start).
	m.Load(r5, r10, e.offFastASCIIC)
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condE, e.bail)
	m.LoadU32(r6, r10, e.offFastASCIIMP)
	m.OpImm(aluCmp, r6, e.stackLen-16, false)
	m.Jcc(condA, e.bail)
	m.Store(rRX, e.offNCSubj, r2)
	m.MovRR(r7, r2)
	m.Op(aluAdd, r7, r3, true)
	m.Store(rRX, e.offNCEnd, r7)
	m.Store(rRX, e.offNCCaps, r0)
	m.Lea(r7, rRX, e.offRxCounters)
	m.Store(rRX, e.offNCCtrs, r7)
	m.Lea(r7, rRX, e.offRxMarks)
	m.Store(rRX, e.offNCMarks, r7)
	m.Lea(r7, rRX, e.offRxStack)
	m.Store(rRX, e.offNCStkBase, r7)
	m.MovImm(r8, uint64(e.stackLen))
	m.Op(aluSub, r8, r6, true)
	m.ShiftImm(shiftLeft, r8, 3, true)
	m.Op(aluAdd, r7, r8, true)
	m.Store(rRX, e.offNCStkLim, r7)
	m.StoreImm(rRX, e.offNCTop, 0)
	m.StoreImm(rRX, e.offNCCur, 0)
	e.emitPollStep()
	m.StoreImm(rRX, e.offNCResume, 0)
	m.StoreImm(rRX, e.offNCSticky, 1)
	m.StoreImm(rRX, e.offNCLitAt, 0)
	afterTrimHead := m.NewLabel()
	m.LeaLabel(r7, afterTrimHead)
	m.Store(rRX, e.offNCRetAddr, r7)
	m.JmpReg(r5)

	m.Bind(afterTrimHead)
	m.Load(r0, rRX, e.offNCStatus)
	m.OpImm(aluCmp, r0, e.nativeMatched, false)
	m.Jcc(condE, matchGot)
	m.OpImm(aluCmp, r0, e.nativeFailed, false)
	m.Jcc(condNE, e.bail)
	// Nothing matched at pos == 0: try tail from pos = 1.
	m.MovImm(r11, 1)
	m.Store(rRX, e.offRxSavePos, r11)
	m.Load(r2, rRX, e.offRxSaveStrs)
	m.Load(r3, rRX, e.offRxSaveOutLen)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r0, rRX, e.offRxSaveCaps)

	m.Bind(trimPastStart)
	// Compute runAt lazily by scanning backward from subjLen with TrimBits.
	m.Load(r7, rRX, e.offRxSaveRunAt)
	haveRunAt := m.NewLabel()
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condNS, haveRunAt)
	m.MovRR(r7, r3) // i = subjLen
	m.Load(r5, r10, e.offFastTrimBits)
	m.Load(r6, r10, e.offFastTrimBits+8)
	trimBackLoop := m.NewLabel()
	trimBackDone := m.NewLabel()
	trimBackHi := m.NewLabel()
	e.loop(trimBackLoop)
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, trimBackDone)
	m.Lea(r8, r7, -1)
	m.LoadIdx8(r1, r2, r8) // r1 = RCX for ShiftReg
	m.OpImm(aluCmp, r1, 64, false)
	m.Jcc(condAE, trimBackHi)
	m.MovImm(r4, 1)
	m.ShiftReg(shiftLeft, r4, r1, true)
	m.Op(aluTest, r5, r4, true)
	m.Jcc(condE, trimBackDone)
	m.MovRR(r7, r8)
	m.Jmp(trimBackLoop)
	m.Bind(trimBackHi)
	m.OpImm(aluSub, r1, 64, false)
	m.MovImm(r4, 1)
	m.ShiftReg(shiftLeft, r4, r1, true)
	m.Op(aluTest, r6, r4, true)
	m.Jcc(condE, trimBackDone)
	m.MovRR(r7, r8)
	m.Jmp(trimBackLoop)
	m.Bind(trimBackDone)
	m.Store(rRX, e.offRxSaveRunAt, r7)

	m.Bind(haveRunAt)
	// start = max(pos, runAt).
	m.Op(aluCmp, r11, r7, true)
	usePos := m.NewLabel()
	m.Jcc(condAE, usePos)
	m.MovRR(r11, r7)
	m.Bind(usePos)
	// If start > subjLen || subjLen - start < TrimMin -> matchEnd.
	m.Op(aluCmp, r11, r3, true)
	m.Jcc(condA, matchEnd)
	m.MovRR(r8, r3)
	m.Op(aluSub, r8, r11, true)
	m.LoadU8(r5, r10, e.offFastTrimMin)
	m.Op(aluCmp, r8, r5, true)
	m.Jcc(condB, matchEnd)
	// Record match (start, subjLen) and -1 for any groups.
	m.Store(r0, 0, r11)
	m.Store(r0, 8, r3)
	m.Load(r6, rRX, e.offRxSaveWid)
	m.MovImm(r7, 2)
	trimFillLoop := m.NewLabel()
	e.loop(trimFillLoop)
	m.Op(aluCmp, r7, r6, true)
	m.Jcc(condAE, matchGot)
	m.MovRR(r8, r7)
	m.ShiftImm(shiftLeft, r8, 3, true)
	m.Op(aluAdd, r8, r0, true)
	m.StoreImm(r8, 0, -1)
	m.OpImm(aluAdd, r7, 1, true)
	m.Jmp(trimFillLoop)

	// ---- Case 2: NativeKindClassASCII ----
	m.Bind(notTrim)
	m.LoadU8(r1, r10, e.offFastKind)
	notClass := m.NewLabel()
	m.OpImm(aluCmp, r1, e.kindClassA, false)
	m.Jcc(condNE, notClass)
	m.MovRR(r4, r3) // end = subjLen
	clsNotSt := m.NewLabel()
	m.OpImm(aluTest, r9, e.flagSticky, false)
	m.Jcc(condE, clsNotSt)
	m.Lea(r5, r11, 1)
	m.Op(aluCmp, r5, r4, true)
	m.Jcc(condAE, clsNotSt)
	m.MovRR(r4, r5)
	m.Bind(clsNotSt)
	m.Load(r5, r10, e.offFastClsBits)
	m.Load(r6, r10, e.offFastClsBits+8)
	m.MovRR(r7, r11)
	clsLoop := m.NewLabel()
	clsHit := m.NewLabel()
	clsHi := m.NewLabel()
	clsNext := m.NewLabel()
	e.loop(clsLoop)
	m.Op(aluCmp, r7, r4, true)
	m.Jcc(condAE, matchEnd)
	m.LoadIdx8(r1, r2, r7) // RCX
	m.OpImm(aluCmp, r1, 64, false)
	m.Jcc(condAE, clsHi)
	m.MovImm(r8, 1)
	m.ShiftReg(shiftLeft, r8, r1, true)
	m.Op(aluTest, r5, r8, true)
	m.Jcc(condNE, clsHit)
	m.Jmp(clsNext)
	m.Bind(clsHi)
	m.OpImm(aluSub, r1, 64, false)
	m.MovImm(r8, 1)
	m.ShiftReg(shiftLeft, r8, r1, true)
	m.Op(aluTest, r6, r8, true)
	m.Jcc(condNE, clsHit)
	m.Bind(clsNext)
	m.OpImm(aluAdd, r7, 1, true)
	m.Jmp(clsLoop)
	m.Bind(clsHit)
	m.Store(r0, 0, r7)
	m.OpImm(aluAdd, r7, 1, true)
	m.Store(r0, 8, r7)
	m.Jmp(matchGot)

	// ---- Cases 3-5: Non-sticky literal fast kinds ----
	m.Bind(notClass)
	repNative := m.NewLabel()
	m.OpImm(aluTest, r9, e.flagSticky, false)
	m.Jcc(condNE, repNative)

	// Kind == LitNonASCII -> always miss on ASCII
	m.OpImm(aluCmp, r1, e.kindLitNonA, false)
	m.Jcc(condE, matchEnd)

	// Kind == LitASCII
	notLitA := m.NewLabel()
	m.OpImm(aluCmp, r1, e.kindLitASCII, false)
	m.Jcc(condNE, notLitA)
	m.Load(r6, r10, e.offFastLitLen)
	litNonEmpty := m.NewLabel()
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condNE, litNonEmpty)
	m.Store(r0, 0, r11)
	m.Store(r0, 8, r11)
	m.Jmp(matchGot)
	m.Bind(litNonEmpty)
	// Preserve saveIdx (spansUsed) across scanLitSub, which uses saveIdx for r3.
	m.Load(r4, rRX, e.offRxSaveIdx)
	m.Store(rRX, e.offRxSaveStt, r4) // temp save spansUsed in saveStart
	m.MovRR(r4, r11)                 // from = pos
	m.Load(r5, r10, e.offFastLitPtr)
	m.LoadU32(r7, r10, e.offFastLitRare)
	litRet := m.NewLabel()
	m.LeaLabel(r8, litRet)
	m.Jmp(e.scanLitSub)
	m.Bind(litRet)
	m.Load(r4, rRX, e.offRxSaveStt)
	m.Store(rRX, e.offRxSaveIdx, r4)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, matchEnd)
	m.Load(r1, rRX, e.offRxSaveCaps)
	m.Store(r1, 0, r0)
	m.Op(aluAdd, r0, r6, true)
	m.Store(r1, 8, r0)
	m.Jmp(matchGot)

	// Kind == FoldASCII
	m.Bind(notLitA)
	m.OpImm(aluCmp, r1, e.kindFoldA, false)
	m.Jcc(condNE, repNative)
	m.Load(r4, rRX, e.offRxSaveIdx)
	m.Store(rRX, e.offRxSaveStt, r4)
	m.MovRR(r4, r11)
	m.Load(r5, r10, e.offFastLitPtr)
	m.Load(r6, r10, e.offFastLitLen)
	m.LoadU32(r7, r10, e.offFastLitRare)
	foldRet := m.NewLabel()
	m.LeaLabel(r8, foldRet)
	m.Jmp(e.scanFoldSub)
	m.Bind(foldRet)
	m.Load(r4, rRX, e.offRxSaveStt)
	m.Store(rRX, e.offRxSaveIdx, r4)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, matchEnd)
	m.Load(r1, rRX, e.offRxSaveCaps)
	m.Store(r1, 0, r0)
	m.Op(aluAdd, r0, r6, true)
	m.Store(r1, 8, r0)
	m.Jmp(matchGot)

	// ---- Case 6: Compiled pattern native code ----
	m.Bind(repNative)
	m.MovImm(r4, 0) // effSticky
	rNotSt := m.NewLabel()
	m.OpImm(aluTest, r9, e.flagSticky, false)
	m.Jcc(condE, rNotSt)
	m.MovImm(r4, 1)
	m.Bind(rNotSt)

	rNotAnch := m.NewLabel()
	m.LoadU8(r5, r10, e.offFastAnchored)
	m.Op(aluTest, r5, r5, false)
	m.Jcc(condE, rNotAnch)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condNE, matchEnd)
	m.MovImm(r4, 1)
	m.OpImm(aluCmp, r5, 2, false)
	m.Jcc(condNE, rNotAnch)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, matchEnd)
	m.LoadU8(r1, r2, 0)
	rAnchHi := m.NewLabel()
	m.OpImm(aluCmp, r1, 64, false)
	m.Jcc(condAE, rAnchHi)
	m.Load(r6, r10, e.offFastClsBits)
	m.MovImm(r7, 1)
	m.ShiftReg(shiftLeft, r7, r1, true)
	m.Op(aluTest, r6, r7, true)
	m.Jcc(condE, matchEnd)
	m.Jmp(rNotAnch)
	m.Bind(rAnchHi)
	m.OpImm(aluSub, r1, 64, false)
	m.Load(r6, r10, e.offFastClsBits+8)
	m.MovImm(r7, 1)
	m.ShiftReg(shiftLeft, r7, r1, true)
	m.Op(aluTest, r6, r7, true)
	m.Jcc(condE, matchEnd)
	m.Bind(rNotAnch)

	// Required literal check BEFORE ASCIICode == 0.
	m.Store(rRX, e.offNCSticky, r4)
	m.StoreImm(rRX, e.offNCLitAt, 0)
	rReqDone := m.NewLabel()
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condNE, rReqDone)
	m.LoadU8(r7, r10, e.offFastHasReq)
	m.Op(aluTest, r7, r7, false)
	m.Jcc(condE, rReqDone)
	m.OpImm(aluCmp, r7, 2, false)
	m.Jcc(condE, matchEnd)
	m.Load(r5, rRX, e.offRxSaveIdx)
	m.Store(rRX, e.offRxSaveStt, r5)
	m.LoadS32(r4, r10, e.offFastReqMin)
	m.Op(aluAdd, r4, r11, true)
	m.Load(r5, r10, e.offFastReqPtr)
	m.Load(r6, r10, e.offFastReqLen)
	m.LoadU32(r7, r10, e.offFastReqRare)
	rReqRet := m.NewLabel()
	m.LeaLabel(r8, rReqRet)
	m.Jmp(e.scanLitSub)
	m.Bind(rReqRet)
	m.Load(r5, rRX, e.offRxSaveStt)
	m.Store(rRX, e.offRxSaveIdx, r5)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, matchEnd)
	m.Store(rRX, e.offNCLitAt, r0)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r11, rRX, e.offRxSavePos)
	m.Load(r0, rRX, e.offRxSaveCaps)
	m.Bind(rReqDone)

	// Check ASCIICode != 0 and ASCIIMaxPush <= stackLen - 16.
	m.Load(r5, r10, e.offFastASCIIC)
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condE, e.bail)
	m.LoadU32(r6, r10, e.offFastASCIIMP)
	m.OpImm(aluCmp, r6, e.stackLen-16, false)
	m.Jcc(condA, e.bail)

	m.Store(rRX, e.offNCSubj, r2)
	m.MovRR(r7, r2)
	m.Op(aluAdd, r7, r3, true)
	m.Store(rRX, e.offNCEnd, r7)
	m.Store(rRX, e.offNCCaps, r0)
	m.Lea(r7, rRX, e.offRxCounters)
	m.Store(rRX, e.offNCCtrs, r7)
	m.Lea(r7, rRX, e.offRxMarks)
	m.Store(rRX, e.offNCMarks, r7)
	m.Lea(r7, rRX, e.offRxStack)
	m.Store(rRX, e.offNCStkBase, r7)
	m.MovImm(r8, uint64(e.stackLen))
	m.Op(aluSub, r8, r6, true)
	m.ShiftImm(shiftLeft, r8, 3, true)
	m.Op(aluAdd, r7, r8, true)
	m.Store(rRX, e.offNCStkLim, r7)
	m.StoreImm(rRX, e.offNCTop, 0)
	m.Store(rRX, e.offNCCur, r11)
	e.emitPollStep()
	m.StoreImm(rRX, e.offNCResume, 0)
	m.LeaLabel(r7, afterRepNative)
	m.Store(rRX, e.offNCRetAddr, r7)
	m.JmpReg(r5)

	m.Bind(afterRepNative)
	m.Load(r0, rRX, e.offNCStatus)
	m.OpImm(aluCmp, r0, e.nativeMatched, false)
	m.Jcc(condE, matchGot)
	m.OpImm(aluCmp, r0, e.nativeFailed, false)
	m.Jcc(condE, matchEnd)
	m.OpImm(aluCmp, r0, e.nativeLit, false)
	m.Jcc(condNE, e.bail) // nativeLimit / nativeGrow -> fallback to Go
	// nativeLit: find next ReqLit from ctx.cur + ReqLitMinOff and resume.
	m.Load(r5, rRX, e.offRxSaveIdx)
	m.Store(rRX, e.offRxSaveStt, r5)
	m.Load(r0, rRX, e.offRxSaveSubj)
	retRepLitBytes := m.NewLabel()
	m.LeaLabel(r8, retRepLitBytes)
	m.Jmp(e.strBytesPtrSub)
	m.Bind(retRepLitBytes)
	m.MovRR(r2, r0)
	m.LoadU32(r3, r1, e.offStrHdrLength)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r4, rRX, e.offNCCur)
	m.LoadS32(r1, r10, e.offFastReqMin)
	m.Op(aluAdd, r4, r1, true)
	m.Load(r5, r10, e.offFastReqPtr)
	m.Load(r6, r10, e.offFastReqLen)
	m.LoadU32(r7, r10, e.offFastReqRare)
	rReqNext := m.NewLabel()
	m.LeaLabel(r8, rReqNext)
	m.Jmp(e.scanLitSub)
	m.Bind(rReqNext)
	m.Load(r5, rRX, e.offRxSaveStt)
	m.Store(rRX, e.offRxSaveIdx, r5)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, matchEnd)
	m.Store(rRX, e.offNCLitAt, r0)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r5, r10, e.offFastASCIIC)
	m.JmpReg(r5)

	// ---- UTF-16 match step for replace / replaceAll ----
	m.Bind(repWideMatch)
	m.Load(r0, rRX, e.offRxSaveSubj)
	retRepU16 := m.NewLabel()
	m.LeaLabel(r8, retRepU16)
	m.Jmp(e.strUnits16PtrSub)
	m.Bind(retRepU16)
	m.MovRR(r2, r0)                      // r2 = *uint16
	m.LoadU32(r3, r1, e.offStrHdrLength) // r3 = u16Len
	m.Load(r0, rRX, e.offRxSaveCaps)
	m.Load(r10, rRX, e.offRxSaveFast)
	e.emitWideMatchStep(wideMatchCfg{
		allowSticky: true,
		preserveIdx: true,
		posOff:      e.offRxSavePos,
		hit:         matchGot,
		miss:        matchEnd,
	})

	// ---- Recorded a match in rx.spans[spansUsed..spansUsed+width) ----
	m.Bind(matchGot)
	m.Load(r0, rRX, e.offRxSaveIdx)
	m.Load(r1, rRX, e.offRxSaveWid)
	// Only a refill can have reduced the stride. Until then the
	// matcher has already written the hit in its final position.
	m.Load(r2, rRX, e.offRxSaveN)
	compactHit, hitReady := m.NewLabel(), m.NewLabel()
	m.Op(aluCmp, r1, r2, true)
	m.Jcc(condNE, compactHit)
	m.Bind(hitReady)
	m.Op(aluAdd, r0, r1, true)
	m.Store(rRX, e.offRxSaveIdx, r0)
	m.Load(r2, rRX, e.offRxSaveCnt)
	m.OpImm(aluAdd, r2, 1, true)
	m.Store(rRX, e.offRxSaveCnt, r2)

	m.Load(r10, rRX, e.offRxSaveFast)
	m.LoadU32(r9, r10, e.offFastFlags)
	m.OpImm(aluTest, r9, e.flagGlobal, false)
	m.Jcc(condE, matchEnd)

	// Advance pos = caps[1]; if caps[0] == caps[1] { pos = AdvanceStringIndex(subj, pos, unicode) }.
	m.Load(r4, rRX, e.offRxSaveCaps)
	m.Load(r5, r4, 0) // caps[0]
	m.Load(r6, r4, 8) // caps[1]
	notEmptyMatch := m.NewLabel()
	m.Op(aluCmp, r5, r6, true)
	m.Jcc(condNE, notEmptyMatch)
	e.emitUnicodeAdvance(r6)
	m.Jmp(matchLoop)
	m.Bind(notEmptyMatch)
	m.Store(rRX, e.offRxSavePos, r6)
	m.Jmp(matchLoop)

	// ------------------------------------------------------------------
	// All matches collected (saveCount matches, saveIdx = spansUsed).
	// ------------------------------------------------------------------
	m.Bind(matchEnd)
	m.Load(r6, rRX, e.offRxSaveCnt)
	hasMatches := m.NewLabel()
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condNE, hasMatches)

	// Zero matches: reset lastIndex = 0 if global or sticky, return Str(subj).
	m.Load(r10, rRX, e.offRxSaveFast)
	m.LoadU32(r9, r10, e.offFastFlags)
	noResetLI := m.NewLabel()
	m.OpImm(aluTest, r9, e.flagGlobal|e.flagSticky, false)
	m.Jcc(condE, noResetLI)
	m.Load(r3, rRX, e.offRxSaveVals)
	m.StoreImm(r3, 0, 0)
	m.Bind(noResetLI)
	m.Load(r4, rRX, e.offRxSaveSubj)
	e.emitStoreKeepStr(r4)
	m.Jmp(e.giveAndReturn)

	m.Bind(hasMatches)
	lenUTF16 := m.NewLabel()
	haveOutLen := m.NewLabel()
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.OpImm(aluTest, r7, flagWide, false)
	m.Jcc(condNE, lenUTF16)
	m.Load(r0, rRX, e.offRxSaveTv)
	e.emitRefToPtr(r0, r0, r1)
	m.LoadU16(r1, r0, e.offHdrAux16)
	m.OpImm(aluTest, r1, e.strFlagASCII, false)
	m.Jcc(condE, lenUTF16)

	// ---- Pure ASCII fast length pass ----
	m.Load(r4, rRX, e.offRxSaveSubj)
	e.emitRefToPtr(r4, r4, r0)
	m.LoadU32(r3, r4, e.offStrHdrLength) // r3 = subjLen
	m.Load(r6, rRX, e.offRxSaveCnt)      // r6 = count
	m.Load(r7, rRX, e.offRxSaveN)        // r7 = width
	m.ShiftImm(shiftLeft, r7, 3, true)   // r7 = widthBytes = width * 8
	m.Load(r5, rRX, e.offRxSpansPtr)     // r5 = &spans[0]
	m.Load(r9, rRX, e.offRxSavePcs)      // r9 = numPieces (0 if plain)

	lenPieces := m.NewLabel()
	haveOutLenASCII := m.NewLabel()
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condNE, lenPieces)

	// Plain template: outLen = subjLen + count*tvLen - sum(hi - lo).
	m.Load(r0, rRX, e.offRxSaveTv)
	e.emitRefToPtr(r0, r0, r1)
	m.LoadU32(r0, r0, e.offStrHdrLength) // r0 = tvLen
	m.MovRR(r2, r3)                      // r2 = outLen = subjLen
	m.MovRR(r8, r6)                      // r8 = remaining matches
	plainLenLoop := m.NewLabel()
	e.loop(plainLenLoop)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, haveOutLenASCII)
	m.Load(r10, r5, 0) // lo
	m.Load(r11, r5, 8) // hi
	m.Op(aluSub, r11, r10, true)
	m.Op(aluSub, r2, r11, true)
	m.Op(aluAdd, r2, r0, true)
	m.MovImm(r1, e.maxStrLen)
	m.Op(aluCmp, r2, r1, true)
	m.Jcc(condA, e.bail) // > maxStringLength (unsigned catches overflow)
	m.Op(aluAdd, r5, r7, true)
	m.OpImm(aluSub, r8, 1, true)
	m.Jmp(plainLenLoop)

	// $-template: outLen = subjLen + sum_k (-(hi-lo) + sum_p pieceLen(p, caps_k)).
	m.Bind(lenPieces)
	m.MovRR(r2, r3) // r2 = outLen = subjLen
	m.MovRR(r8, r6) // r8 = remaining matches
	tmplLenMatch := m.NewLabel()
	e.loop(tmplLenMatch)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, haveOutLenASCII)
	m.Load(r10, r5, 0) // caps[0]
	m.Load(r11, r5, 8) // caps[1]
	m.Op(aluSub, r11, r10, true)
	m.Op(aluSub, r2, r11, true)
	// Walk rx.pieces[0..r9).
	m.Lea(r0, rRX, e.offRxPieces)
	m.MovRR(r1, r9)
	tmplLenPiece := m.NewLabel()
	tmplLenNext := m.NewLabel()
	e.loop(tmplLenPiece)
	m.Op(aluTest, r1, r1, true)
	m.Jcc(condE, tmplLenNext)
	m.LoadU8(r10, r0, e.offPieceKind)
	lpNotText := m.NewLabel()
	lpNotGrp := m.NewLabel()
	lpNotBef := m.NewLabel()
	lpAdv := m.NewLabel()
	m.OpImm(aluCmp, r10, rxPieceText, false)
	m.Jcc(condNE, lpNotText)
	m.Load(r10, r0, e.offPieceHi)
	m.Load(r11, r0, e.offPieceLo)
	m.Op(aluSub, r10, r11, true)
	m.Op(aluAdd, r2, r10, true)
	m.Jmp(lpAdv)

	m.Bind(lpNotText)
	m.OpImm(aluCmp, r10, rxPieceGroup, false)
	m.Jcc(condNE, lpNotGrp)
	m.Load(r10, r0, e.offPieceLo)
	m.ShiftImm(shiftLeft, r10, 4, true) // 2 * g * 8
	m.Op(aluAdd, r10, r5, true)
	m.Load(r11, r10, 0) // caps[2g]
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condS, lpAdv)
	m.Load(r10, r10, 8) // caps[2g+1]
	m.Op(aluTest, r10, r10, true)
	m.Jcc(condS, lpAdv)
	m.Op(aluSub, r10, r11, true)
	m.Op(aluAdd, r2, r10, true)
	m.Jmp(lpAdv)

	m.Bind(lpNotGrp)
	m.OpImm(aluCmp, r10, rxPieceBefore, false)
	m.Jcc(condNE, lpNotBef)
	m.Load(r10, r5, 0) // caps[0]
	m.Op(aluAdd, r2, r10, true)
	m.Jmp(lpAdv)

	m.Bind(lpNotBef)
	lpNotAft := m.NewLabel()
	m.OpImm(aluCmp, r10, rxPieceAfter, false)
	m.Jcc(condNE, lpNotAft)
	// rxPieceAfter: subjLen - caps[1]
	m.MovRR(r10, r3)
	m.Load(r11, r5, 8)
	m.Op(aluSub, r10, r11, true)
	m.Op(aluAdd, r2, r10, true)
	m.Jmp(lpAdv)

	// rxPieceNamed (duplicate named group): first participating group in gl.groups[lo].
	m.Bind(lpNotAft)
	m.Store(rRX, e.offRxSaveStt, r8) // preserve remaining matches across inner scan
	m.Store(rRX, e.offRxSavePos, r7) // preserve widthBytes
	m.Load(r10, r0, e.offPieceLo)
	m.ImulImm(r10, r10, 24)
	m.Load(r11, rRX, e.offRxSaveGL)
	m.Load(r11, r11, e.offGLGroups)
	m.Op(aluAdd, r10, r11, true)
	m.Load(r7, r10, 0) // gsPtr
	m.Load(r8, r10, 8) // gsLen
	lpNmScan := m.NewLabel()
	lpNmDone := m.NewLabel()
	e.loop(lpNmScan)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, lpNmDone)
	m.Load(r10, r7, 0) // gIdx
	m.ShiftImm(shiftLeft, r10, 4, true)
	m.Op(aluAdd, r10, r5, true)
	m.Load(r11, r10, 0) // lo
	m.Op(aluTest, r11, r11, true)
	lpNmNext := m.NewLabel()
	m.Jcc(condS, lpNmNext)
	m.Load(r10, r10, 8) // hi
	m.Op(aluTest, r10, r10, true)
	m.Jcc(condS, lpNmNext)
	m.Op(aluSub, r10, r11, true)
	m.Op(aluAdd, r2, r10, true)
	m.Jmp(lpNmDone)
	m.Bind(lpNmNext)
	m.OpImm(aluAdd, r7, 8, true)
	m.OpImm(aluSub, r8, 1, true)
	m.Jmp(lpNmScan)
	m.Bind(lpNmDone)
	m.Load(r8, rRX, e.offRxSaveStt)
	m.Load(r7, rRX, e.offRxSavePos)

	m.Bind(lpAdv)
	m.MovImm(r11, e.maxStrLen)
	m.Op(aluCmp, r2, r11, true)
	m.Jcc(condA, e.bail)
	m.OpImm(aluAdd, r0, e.sizeRxPiece, true)
	m.OpImm(aluSub, r1, 1, true)
	m.Jmp(tmplLenPiece)

	m.Bind(tmplLenNext)
	m.Op(aluAdd, r5, r7, true)
	m.OpImm(aluSub, r8, 1, true)
	m.Jmp(tmplLenMatch)

	m.Bind(haveOutLenASCII)
	m.StoreImm(rRX, e.offRxSaveLimit, -1) // Copy from spans.
	m.Store(rRX, e.offRxSaveOutLen, r2)
	m.Store(rRX, e.offRxOutUnits, r2)
	m.StoreImm(rRX, e.offRxOutMeta, outMetaASCII)
	m.Jmp(haveOutLen)

	// ---- UTF-16 length + safety pass (UTF-16 subject and/or UTF-16 tv) ----
	// Walks every output segment in order, verifying no 4-byte pair is split
	// and no boundary merges endsHigh + startsLow, while computing exact
	// outBytes (saveOutLen), outUnits, and outMeta before committing anything.
	m.Bind(lenUTF16)
	m.StoreImm(rRX, e.offRxSaveLimit, 0) // Bytes of segments saved on the matcher stack.
	m.StoreImm(rRX, e.offRxSaveOutLen, 0)
	m.StoreImm(rRX, e.offRxOutUnits, 0)
	m.StoreImm(rRX, e.offRxOutMeta, outMetaASCII)
	m.StoreImm(rRX, e.offRxCurUnit, 0)
	m.StoreImm(rRX, e.offRxCurByte, 0)

	// Helper: validate subject slice [lo, hi) in UTF-16 units (r0=lo, r1=hi).
	// Preserves rRX, r5, r6, r7, r9, r10, r11; clobbers r0..r4, r8.
	emitCheckSubjSlice := func(loReg, hiReg vreg) {
		skip := m.NewLabel()
		if loReg != r0 || hiReg != r1 {
			if hiReg == r0 {
				m.MovRR(r2, hiReg)
				m.MovRR(r0, loReg)
				m.MovRR(r1, r2)
			} else {
				m.MovRR(r0, loReg)
				m.MovRR(r1, hiReg)
			}
		}
		m.Op(aluCmp, r0, r1, true)
		m.Jcc(condAE, skip)
		m.Store(rRX, e.offRxSliceLo, r0)
		m.Store(rRX, e.offRxSliceHi, r1)
		isASCII := m.NewLabel()
		m.Load(r2, rRX, e.offRxSaveFlag)
		m.OpImm(aluTest, r2, flagWide, false)
		m.Jcc(condE, isASCII)

		// UTF-16 subject: convert lo -> bLo and hi -> bHi (bail on split).
		m.Load(r0, rRX, e.offRxSaveSubj)
		retSubjLoB := m.NewLabel()
		m.LeaLabel(r8, retSubjLoB)
		m.Jmp(e.strBytesPtrSub)
		m.Bind(retSubjLoB)
		m.MovRR(r1, r0)
		m.Load(r0, rRX, e.offRxSliceLo)
		retLo := m.NewLabel()
		m.LeaLabel(r8, retLo)
		m.Jmp(e.utf16UnitToByteSub)
		m.Bind(retLo)
		m.Op(aluTest, r1, r1, false)
		m.Jcc(condNE, e.bail)
		m.Store(rRX, e.offRxSaveNeed, r0) // save bLo

		m.Load(r0, rRX, e.offRxSaveSubj)
		retSubjHiB := m.NewLabel()
		m.LeaLabel(r8, retSubjHiB)
		m.Jmp(e.strBytesPtrSub)
		m.Bind(retSubjHiB)
		m.MovRR(r1, r0)
		m.Load(r0, rRX, e.offRxSliceHi)
		retHi := m.NewLabel()
		m.LeaLabel(r8, retHi)
		m.Jmp(e.utf16UnitToByteSub)
		m.Bind(retHi)
		m.Op(aluTest, r1, r1, false)
		m.Jcc(condNE, e.bail)
		// r0 = bHi, saveNeed = bLo.
		m.Load(r3, rRX, e.offRxSaveNeed)
		m.MovRR(r4, r0)
		m.Op(aluSub, r4, r3, true) // r4 = segBytes = bHi - bLo (preserved by strBytesPtrSub)
		m.Load(r0, rRX, e.offRxSaveSubj)
		retSubjSegB := m.NewLabel()
		m.LeaLabel(r8, retSubjSegB)
		m.Jmp(e.strBytesPtrSub)
		m.Bind(retSubjSegB)
		m.Load(r3, rRX, e.offRxSaveNeed)
		m.Op(aluAdd, r0, r3, true) // segPtr = subjPtr + bLo
		m.MovRR(r1, r4)            // segBytes
		m.Load(r2, rRX, e.offRxSliceHi)
		m.Load(r4, rRX, e.offRxSliceLo)
		m.Op(aluSub, r2, r4, true) // segUnits = uHi - uLo
		m.LeaLabel(r8, skip)
		m.Jmp(e.checkSegUTF16Sub)

		// ASCII subject (with UTF-16 tv): bytes == units directly!
		m.Bind(isASCII)
		m.Load(r0, rRX, e.offRxSaveSubj)
		retSubjASeg := m.NewLabel()
		m.LeaLabel(r8, retSubjASeg)
		m.Jmp(e.strBytesPtrSub)
		m.Bind(retSubjASeg)
		m.Load(r3, rRX, e.offRxSliceLo)
		m.Load(r1, rRX, e.offRxSliceHi)
		m.Op(aluSub, r1, r3, true) // segBytes = segUnits = hi - lo
		m.MovRR(r2, r1)
		m.Op(aluAdd, r0, r3, true) // segPtr = subjPtr + lo
		m.LeaLabel(r8, skip)
		m.Jmp(e.checkSegUTF16Sub)

		m.Bind(skip)
	}

	// Register invariants across UTF-16 length pass:
	//   r5 = &spans[k*width], r6 = next (unit), r7 = widthBytes, r9 = remaining matches.
	m.Load(r5, rRX, e.offRxSpansPtr)
	m.MovImm(r6, 0)
	m.Load(r7, rRX, e.offRxSaveN)
	m.ShiftImm(shiftLeft, r7, 3, true)
	m.Load(r9, rRX, e.offRxSaveCnt)

	u16LenLoop := m.NewLabel()
	u16LenTail := m.NewLabel()
	u16LenTmpl := m.NewLabel()
	u16LenNext := m.NewLabel()

	e.loop(u16LenLoop)
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, u16LenTail)

	// 1. Pre-match slice subj[next : caps[0]].
	m.Load(r1, r5, 0)
	emitCheckSubjSlice(r6, r1)

	// 2. Replacement: plain tv OR $-template pieces.
	m.Load(r0, rRX, e.offRxSavePcs)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condNE, u16LenTmpl)

	// Plain tv: segPtr=tvBytesPtr, segBytes=tv.ByteLen, segUnits=tv.Length.
	m.Load(r0, rRX, e.offRxSaveTv)
	retPlainTvB := m.NewLabel()
	m.LeaLabel(r8, retPlainTvB)
	m.Jmp(e.strBytesPtrSub)
	m.Bind(retPlainTvB)
	m.LoadU32(r2, r1, e.offStrHdrLength)
	m.LoadU32(r1, r1, e.offStrHdrByteLen)
	retPlainTv := m.NewLabel()
	m.LeaLabel(r8, retPlainTv)
	m.Jmp(e.checkSegUTF16Sub)
	m.Bind(retPlainTv)
	m.Jmp(u16LenNext)

	// $-template pieces: save r6 (next), r7 (widthBytes), r9 (remaining matches).
	m.Bind(u16LenTmpl)
	m.Store(rRX, e.offRxSaveP, r6)
	m.Store(rRX, e.offRxSavePos, r7)
	m.Store(rRX, e.offRxSaveStt, r9)
	m.Lea(r6, rRX, e.offRxPieces)
	m.Load(r7, rRX, e.offRxSavePcs)
	u16PcsLoop := m.NewLabel()
	u16PcsDone := m.NewLabel()
	u16PcsAdv := m.NewLabel()

	e.loop(u16PcsLoop)
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, u16PcsDone)
	m.LoadU8(r0, r6, e.offPieceKind)
	u16NotText := m.NewLabel()
	u16NotGrp := m.NewLabel()
	u16NotBef := m.NewLabel()
	u16NotAft := m.NewLabel()

	// rxPieceText: tv.s[lo:hi].
	m.OpImm(aluCmp, r0, rxPieceText, false)
	m.Jcc(condNE, u16NotText)
	m.Load(r10, r6, e.offPieceLo)
	m.Load(r11, r6, e.offPieceHi)
	m.Op(aluSub, r11, r10, true) // r11 = segBytes
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, u16PcsAdv)
	m.Load(r0, rRX, e.offRxSaveTv)
	retTvTextB := m.NewLabel()
	m.LeaLabel(r8, retTvTextB)
	m.Jmp(e.strBytesPtrSub)
	m.Bind(retTvTextB)
	m.Op(aluAdd, r10, r0, true) // r10 = segPtr = tvPtr + lo
	m.LoadU16(r3, r1, e.offHdrAux16)
	tvTextUTF16 := m.NewLabel()
	m.OpImm(aluTest, r3, e.strFlagASCII, false)
	m.Jcc(condE, tvTextUTF16)
	// ASCII tv piece: segUnits == segBytes.
	m.MovRR(r0, r10)
	m.MovRR(r1, r11)
	m.MovRR(r2, r11)
	m.LeaLabel(r8, u16PcsAdv)
	m.Jmp(e.checkSegUTF16Sub)
	m.Bind(tvTextUTF16)
	// UTF-16 tv piece: count UTF-16 units in [r10 .. r10+r11), preserving segPtr/segBytes in r10/r11.
	m.MovRR(r1, r10)
	m.MovRR(r2, r11)
	retCnt := m.NewLabel()
	m.LeaLabel(r8, retCnt)
	m.Jmp(e.countUTF16UnitsSub)
	m.Bind(retCnt)
	m.MovRR(r2, r0)  // segUnits
	m.MovRR(r0, r10) // segPtr
	m.MovRR(r1, r11) // segBytes
	m.LeaLabel(r8, u16PcsAdv)
	m.Jmp(e.checkSegUTF16Sub)

	// rxPieceGroup: caps[2g..2g+1].
	m.Bind(u16NotText)
	m.OpImm(aluCmp, r0, rxPieceGroup, false)
	m.Jcc(condNE, u16NotGrp)
	m.Load(r2, r6, e.offPieceLo)
	m.ShiftImm(shiftLeft, r2, 4, true)
	m.Op(aluAdd, r2, r5, true)
	m.Load(r0, r2, 0)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, u16PcsAdv)
	m.Load(r1, r2, 8)
	m.Op(aluTest, r1, r1, true)
	m.Jcc(condS, u16PcsAdv)
	emitCheckSubjSlice(r0, r1)
	m.Jmp(u16PcsAdv)

	// $`, $' and $<name>, which few replacements have.
	e.rare(func() {
		// rxPieceBefore: subj[0 : caps[0]].
		m.Bind(u16NotGrp)
		m.OpImm(aluCmp, r0, rxPieceBefore, false)
		m.Jcc(condNE, u16NotBef)
		m.MovImm(r0, 0)
		m.Load(r1, r5, 0)
		emitCheckSubjSlice(r0, r1)
		m.Jmp(u16PcsAdv)

		// rxPieceAfter: subj[caps[1] : subjLen].
		m.Bind(u16NotBef)
		m.OpImm(aluCmp, r0, rxPieceAfter, false)
		m.Jcc(condNE, u16NotAft)
		m.Load(r0, r5, 8)
		m.Load(r1, rRX, e.offRxSaveSubj)
		e.emitRefToPtr(r1, r1, r2)
		m.LoadU32(r1, r1, e.offStrHdrLength)
		emitCheckSubjSlice(r0, r1)
		m.Jmp(u16PcsAdv)

		// rxPieceNamed: first participating group in gl.groups[lo].
		m.Bind(u16NotAft)
		m.Load(r2, r6, e.offPieceLo)
		m.ImulImm(r2, r2, 24)
		m.Load(r3, rRX, e.offRxSaveGL)
		m.Load(r3, r3, e.offGLGroups)
		m.Op(aluAdd, r2, r3, true)
		m.Load(r10, r2, 0) // gsPtr
		m.Load(r11, r2, 8) // gsLen
		u16NmScan := m.NewLabel()
		u16NmNext := m.NewLabel()
		e.loop(u16NmScan)
		m.Op(aluTest, r11, r11, true)
		m.Jcc(condE, u16PcsAdv)
		m.Load(r2, r10, 0) // gIdx
		m.ShiftImm(shiftLeft, r2, 4, true)
		m.Op(aluAdd, r2, r5, true)
		m.Load(r0, r2, 0)
		m.Op(aluTest, r0, r0, true)
		m.Jcc(condS, u16NmNext)
		m.Load(r1, r2, 8)
		m.Op(aluTest, r1, r1, true)
		m.Jcc(condS, u16NmNext)
		emitCheckSubjSlice(r0, r1)
		m.Jmp(u16PcsAdv)
		m.Bind(u16NmNext)
		m.OpImm(aluAdd, r10, 8, true)
		m.OpImm(aluSub, r11, 1, true)
		m.Jmp(u16NmScan)
	})

	m.Bind(u16PcsAdv)
	m.OpImm(aluAdd, r6, e.sizeRxPiece, true)
	m.OpImm(aluSub, r7, 1, true)
	m.Jmp(u16PcsLoop)

	m.Bind(u16PcsDone)
	m.Load(r6, rRX, e.offRxSaveP)
	m.Load(r7, rRX, e.offRxSavePos)
	m.Load(r9, rRX, e.offRxSaveStt)

	m.Bind(u16LenNext)
	m.Load(r6, r5, 8) // next = caps[1]
	m.Op(aluAdd, r5, r7, true)
	m.OpImm(aluSub, r9, 1, true)
	m.Jmp(u16LenLoop)

	// 3. Tail slice subj[next : subjLen].
	m.Bind(u16LenTail)
	m.Load(r1, rRX, e.offRxSaveSubj)
	e.emitRefToPtr(r1, r1, r2)
	m.LoadU32(r1, r1, e.offStrHdrLength)
	emitCheckSubjSlice(r6, r1)

	m.Bind(haveOutLen)

	// Check legacyRegExp.bufs[which ^ 1] cap >= width BEFORE mutating anything.
	m.Load(r5, rRX, e.offRxRT)
	m.Load(r5, r5, e.offRTRealm)
	m.LoadU8(r0, r5, e.offRealmLegWh)
	m.OpImm(aluXor, r0, 1, false)
	m.Store(rRX, e.offRxSaveWh, r0)
	m.ImulImm(r1, r0, 24)
	m.Lea(r6, r5, e.offRealmLegBuf)
	m.Op(aluAdd, r6, r1, true) // r6 = &bufs[target]
	m.Load(r7, r6, 16)         // cap(bufs[target])
	m.Load(r8, rRX, e.offRxSaveWid)
	m.Op(aluCmp, r7, r8, true)
	m.Jcc(condB, e.bail)

	// ------------------------------------------------------------------
	// Commit (infallible!): update lastIndex and legacyRegExp.
	// ------------------------------------------------------------------
	m.Load(r10, rRX, e.offRxSaveFast)
	m.LoadU32(r9, r10, e.offFastFlags)
	commitLI := m.NewLabel()
	m.OpImm(aluTest, r9, e.flagGlobal, false)
	chkStickyLI := m.NewLabel()
	m.Jcc(condE, chkStickyLI)
	m.Load(r3, rRX, e.offRxSaveVals)
	m.StoreImm(r3, 0, 0)
	m.Jmp(commitLI)
	m.Bind(chkStickyLI)
	m.OpImm(aluTest, r9, e.flagSticky, false)
	m.Jcc(condE, commitLI)
	m.Load(r4, rRX, e.offRxSpansPtr)
	m.Load(r0, r4, 8) // caps[1] of the single match
	m.CvtI64ToF(f0, r0)
	m.MovFToGPR(r0, f0)
	m.Load(r3, rRX, e.offRxSaveVals)
	m.Store(r3, 0, r0)
	m.Bind(commitLI)

	// Update legacyRegExp with the LAST match: spans[spansUsed - width .. spansUsed).
	m.Load(r0, r6, 0)  // dst = unsafe.SliceData(bufs[target])
	m.Store(r6, 8, r8) // len(bufs[target]) = width
	m.Load(r1, rRX, e.offRxSaveIdx)
	m.Op(aluSub, r1, r8, true) // spansUsed - width
	m.ShiftImm(shiftLeft, r1, 3, true)
	m.Load(r2, rRX, e.offRxSpansPtr)
	m.Op(aluAdd, r1, r2, true) // src = &spans[lastMatch]
	legCopy := m.NewLabel()
	legCopyDone := m.NewLabel()
	e.loop(legCopy)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, legCopyDone)
	m.Load(r3, r1, 0)
	m.Store(r0, 0, r3)
	m.OpImm(aluAdd, r0, 8, true)
	m.OpImm(aluAdd, r1, 8, true)
	m.OpImm(aluSub, r8, 1, true)
	m.Jmp(legCopy)
	m.Bind(legCopyDone)

	m.Load(r0, rRX, e.offRxSaveWh)
	m.Store8(r5, e.offRealmLegWh, r0)
	m.Load(r0, rRX, e.offRxSaveWid)
	m.Store(r5, e.offRealmLegN, r0)
	m.MovImm(r0, 0)
	m.Store8(r5, e.offRealmLegInv, r0)
	// legacyRegExp.input = subj, legacyRegExp.subject = subj (4-byte String Refs).
	m.Load(r1, rRX, e.offRxSaveSubj)
	m.Store32(r5, e.offRealmLegIn, r1)
	m.Store32(r5, e.offRealmLegSub, r1)

	// ------------------------------------------------------------------
	// Dead result (flagUnused) or empty output (outLen == 0): zero alloc!
	// ------------------------------------------------------------------
	m.Load(r2, rRX, e.offRxSaveOutLen)
	notEmptyOut := m.NewLabel()
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condNE, notEmptyOut)
	m.Load(r4, rRX, e.offRxEmptyStr)
	e.emitStoreKeepStr(r4)
	m.Jmp(e.giveAndReturn)

	m.Bind(notEmptyOut)
	liveResult := m.NewLabel()
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.OpImm(aluTest, r7, flagUnused, false)
	m.Jcc(condE, liveResult)
	// Non-empty dead result: return Str(subj) if subjLen > 0, else Str(tv).
	m.Load(r4, rRX, e.offRxSaveSubj)
	e.emitRefToPtr(r3, r4, r0)
	m.LoadU32(r3, r3, e.offStrHdrLength)
	useSubjDead := m.NewLabel()
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condNE, useSubjDead)
	m.Load(r4, rRX, e.offRxSaveTv)
	m.Bind(useSubjDead)
	e.emitStoreKeepStr(r4)
	m.Jmp(e.giveAndReturn)

	// ------------------------------------------------------------------
	// Select the smallest block holding the result's bytes, or have
	// the refill stub allocate an exact fit above the largest class.
	m.Bind(liveResult)
	// Non-ASCII output is FlatUTF8String (+8 bytes for Units16 header extension).
	m.MovRR(r0, r2)
	m.Load(r3, rRX, e.offRxOutMeta)
	outNeedASCII := m.NewLabel()
	m.OpImm(aluTest, r3, outMetaASCII, false)
	m.Jcc(condNE, outNeedASCII)
	m.OpImm(aluAdd, r0, 8, true)
	m.Bind(outNeedASCII)
	retAllocOut := m.NewLabel()
	m.LeaLabel(r8, retAllocOut)
	m.Jmp(e.allocStrSub)
	m.Bind(retAllocOut)
	m.Op(aluTest, r0, r0, false)
	m.Jcc(condE, e.bail) // should not happen (meter == nil)
	m.Store(rRX, e.offRxSaveArr, r0)
	// Root out in the call's keep cell.
	e.emitStoreKeepStr(r0)

	// ------------------------------------------------------------------
	// Write outBytes, outUnits, and ASCII/surrogate flags into out (StringHeader),
	// convert UTF-16 spans in place to WTF-8 byte offsets if flagWide, and
	// copy all replacement pieces!
	// ------------------------------------------------------------------
	m.Load(r9, rRX, e.offRxSaveArr) // r9 = out (String Ref)
	e.emitRefToPtr(r9, r9, r0)      // r9 = outPtr
	m.Load(r2, rRX, e.offRxSaveOutLen)
	m.Store32(r9, e.offStrHdrByteLen, r2) // out.ByteLen = outBytes
	m.Load(r2, rRX, e.offRxOutUnits)
	m.Store32(r9, e.offStrHdrLength, r2) // out.Length = outUnits
	m.Load(r3, rRX, e.offRxOutMeta)
	m.MovRR(r2, r3)
	m.OpImm(aluAnd, r2, 7, false) // low 3 bits match StrFlagASCII|EndsHigh|StartsLow
	m.Store16(r9, e.offHdrAux16, r2)
	outHdrASCII := m.NewLabel()
	outHdrDone := m.NewLabel()
	m.OpImm(aluTest, r3, outMetaASCII, false)
	m.Jcc(condNE, outHdrASCII)
	m.MovImm(r2, uint64(e.heapKindFlatUTF8))
	m.Store8(r9, e.offHdrKind, r2)
	m.StoreImm(r9, e.heapStringHdrSize, 0) // Units16 = RefNull, pad = 0
	m.Lea(r0, r9, e.heapFlatUTF8Off)       // r0 = dstPtr (FlatUTF8)
	m.Jmp(outHdrDone)
	m.Bind(outHdrASCII)
	m.Lea(r0, r9, e.heapStringHdrSize) // r0 = dstPtr (FlatASCII)
	m.Bind(outHdrDone)

	// The wide length pass already found the bytes of every piece.
	// Where they fit on the matcher stack, copy them in output order.
	fromSpans, copied := m.NewLabel(), m.NewLabel()
	m.Load(r6, rRX, e.offRxSaveLimit)
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condS, fromSpans)
	m.Lea(r5, rRX, e.offRxStack)
	m.Op(aluAdd, r6, r5, true)
	copySegment, nextSegment := m.NewLabel(), m.NewLabel()
	e.loop(copySegment)
	m.Load(r1, r5, 0)
	m.Load(r2, r5, 8)
	m.LeaLabel(r8, nextSegment)
	m.Jmp(e.copyBytesSub)
	m.Bind(nextSegment)
	m.OpImm(aluAdd, r5, 16, true)
	m.Op(aluCmp, r5, r6, true)
	m.Jcc(condB, copySegment)
	m.Jmp(copied)

	m.Bind(fromSpans)
	// If flagWide != 0, convert spansPtr[0..spansUsed) in place from UTF-16
	// unit offsets to WTF-8 byte offsets (lastIndex & legacyRegExp are already
	// committed, and every referenced offset was verified non-split above).
	spansReady := m.NewLabel()
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.OpImm(aluTest, r7, flagWide, false)
	m.Jcc(condE, spansReady)
	m.StoreImm(rRX, e.offRxCurUnit, 0)
	m.StoreImm(rRX, e.offRxCurByte, 0)
	m.Load(r0, rRX, e.offRxSaveSubj)
	retCvSubj := m.NewLabel()
	m.LeaLabel(r8, retCvSubj)
	m.Jmp(e.strBytesPtrSub)
	m.Bind(retCvSubj)
	m.MovRR(r7, r0) // subjBytesPtr
	m.Load(r5, rRX, e.offRxSpansPtr)
	m.Load(r6, rRX, e.offRxSaveIdx) // spansUsed
	cvLoop := m.NewLabel()
	cvNext := m.NewLabel()
	e.loop(cvLoop)
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condE, spansReady)
	m.Load(r0, r5, 0)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, cvNext)
	m.MovRR(r1, r7)
	cvRet := m.NewLabel()
	m.LeaLabel(r8, cvRet)
	m.Jmp(e.utf16UnitToByteSub)
	m.Bind(cvRet)
	m.Op(aluTest, r1, r1, false)
	m.Jcc(condNE, cvNext)
	m.Store(r5, 0, r0)
	m.Bind(cvNext)
	m.OpImm(aluAdd, r5, 8, true)
	m.OpImm(aluSub, r6, 1, true)
	m.Jmp(cvLoop)

	m.Bind(spansReady)
	m.Load(r0, rRX, e.offRxSaveSubj)
	e.emitCallStrBytesPtr()
	m.MovRR(r4, r0) // r4 = subjPtr

	m.Load(r0, rRX, e.offRxSaveTv)
	e.emitCallStrBytesPtr()
	m.MovRR(r10, r0)                       // r10 = tvPtr
	m.LoadU32(r11, r1, e.offStrHdrByteLen) // r11 = tvLen (bytes)

	m.Load(r0, rRX, e.offRxSaveArr) // r0 = out (String Ref)
	e.emitRefToPtr(r0, r0, r2)
	m.Load(r2, rRX, e.offRxOutMeta)
	outDstUTF8 := m.NewLabel()
	outDstReady := m.NewLabel()
	m.OpImm(aluTest, r2, outMetaASCII, false)
	m.Jcc(condE, outDstUTF8)
	m.OpImm(aluAdd, r0, e.heapStringHdrSize, true) // r0 = dstPtr (FlatASCII)
	m.Jmp(outDstReady)
	m.Bind(outDstUTF8)
	m.OpImm(aluAdd, r0, e.heapFlatUTF8Off, true) // r0 = dstPtr (FlatUTF8)
	m.Bind(outDstReady)

	// Registers preserved across copyBytesSub (r4..r11):
	//   r4 = subjPtr
	//   r5 = &spans[k*width]
	//   r6 = next (subject byte offset)
	//   r7 = widthBytes
	//   r9 = remaining matches
	//   r10 = tvPtr
	//   r11 = tvLen (plain) OR numPieces ($-template)
	m.Load(r5, rRX, e.offRxSpansPtr)
	m.MovImm(r6, 0)
	m.Load(r7, rRX, e.offRxSaveN)
	m.ShiftImm(shiftLeft, r7, 3, true)
	m.Load(r9, rRX, e.offRxSaveCnt)
	m.Load(r2, rRX, e.offRxSavePcs)

	copyTmpl := m.NewLabel()
	copyTail := m.NewLabel()
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condNE, copyTmpl)

	// ---- Plain template copy loop ----
	plainCopyLoop := m.NewLabel()
	e.loop(plainCopyLoop)
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, copyTail)
	// Copy subj[next : caps[0]].
	m.Load(r2, r5, 0) // caps[0]
	m.Op(aluSub, r2, r6, true)
	m.MovRR(r1, r4)
	m.Op(aluAdd, r1, r6, true)
	cpPre := m.NewLabel()
	m.LeaLabel(r8, cpPre)
	m.Jmp(e.copyBytesSub)
	m.Bind(cpPre)
	// Copy tv[0 : tvLen].
	m.MovRR(r1, r10)
	m.MovRR(r2, r11)
	cpRep := m.NewLabel()
	m.LeaLabel(r8, cpRep)
	m.Jmp(e.copyBytesSub)
	m.Bind(cpRep)
	m.Load(r6, r5, 8) // next = caps[1]
	m.Op(aluAdd, r5, r7, true)
	m.OpImm(aluSub, r9, 1, true)
	m.Jmp(plainCopyLoop)

	// ---- $-template copy loop ----
	m.Bind(copyTmpl)
	tmplCopyLoop := m.NewLabel()
	e.loop(tmplCopyLoop)
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, copyTail)
	// Copy subj[next : caps[0]].
	m.Load(r2, r5, 0)
	m.Op(aluSub, r2, r6, true)
	m.MovRR(r1, r4)
	m.Op(aluAdd, r1, r6, true)
	ctPre := m.NewLabel()
	m.LeaLabel(r8, ctPre)
	m.Jmp(e.copyBytesSub)
	m.Bind(ctPre)

	// Save r9 (remaining matches) in saveCnt, r7 (widthBytes) in saveStt;
	// walk rx.pieces[0..numPieces) using r6 = piecePtr, r7 = remainingPieces.
	m.Store(rRX, e.offRxSaveCnt, r9)
	m.Lea(r6, rRX, e.offRxPieces)
	m.Load(r7, rRX, e.offRxSavePcs)
	ctPieceLoop := m.NewLabel()
	ctPieceDone := m.NewLabel()
	ctDoCopy := m.NewLabel()
	ctNextPiece := m.NewLabel()

	e.loop(ctPieceLoop)
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, ctPieceDone)
	m.LoadU8(r1, r6, e.offPieceKind)

	ctNotText := m.NewLabel()
	ctNotGrp := m.NewLabel()
	ctNotBef := m.NewLabel()

	m.OpImm(aluCmp, r1, rxPieceText, false)
	m.Jcc(condNE, ctNotText)
	m.Load(r1, r6, e.offPieceLo)
	m.Load(r2, r6, e.offPieceHi)
	m.Op(aluSub, r2, r1, true)
	m.Op(aluAdd, r1, r10, true) // tvPtr + p.lo
	m.Jmp(ctDoCopy)

	m.Bind(ctNotText)
	m.OpImm(aluCmp, r1, rxPieceGroup, false)
	m.Jcc(condNE, ctNotGrp)
	m.Load(r3, r6, e.offPieceLo)
	m.ShiftImm(shiftLeft, r3, 4, true) // 2*g*8
	m.Op(aluAdd, r3, r5, true)
	m.Load(r1, r3, 0) // lo
	m.Op(aluTest, r1, r1, true)
	m.Jcc(condS, ctNextPiece)
	m.Load(r2, r3, 8) // hi
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condS, ctNextPiece)
	m.Op(aluSub, r2, r1, true)
	m.Op(aluAdd, r1, r4, true) // subjPtr + lo
	m.Jmp(ctDoCopy)

	m.Bind(ctNotGrp)
	m.OpImm(aluCmp, r1, rxPieceBefore, false)
	m.Jcc(condNE, ctNotBef)
	m.MovRR(r1, r4)
	m.Load(r2, r5, 0) // caps[0]
	m.Jmp(ctDoCopy)

	m.Bind(ctNotBef)
	ctNotAft := m.NewLabel()
	m.OpImm(aluCmp, r1, rxPieceAfter, false)
	m.Jcc(condNE, ctNotAft)
	// rxPieceAfter: subj.s[caps[1] : len(subj.s)]
	m.Load(r1, r5, 8) // caps[1]
	m.Load(r2, rRX, e.offRxSaveSubj)
	e.emitRefToPtr(r2, r2, r3)
	m.LoadU32(r2, r2, e.offStrHdrByteLen)
	m.Op(aluSub, r2, r1, true)
	m.Op(aluAdd, r1, r4, true)
	m.Jmp(ctDoCopy)

	// rxPieceNamed (duplicate named group): first participating group in gl.groups[lo].
	m.Bind(ctNotAft)
	m.Load(r3, r6, e.offPieceLo)
	m.ImulImm(r3, r3, 24)
	m.Load(r8, rRX, e.offRxSaveGL)
	m.Load(r8, r8, e.offGLGroups)
	m.Op(aluAdd, r3, r8, true)
	m.Load(r8, r3, 0) // gsPtr
	m.Load(r9, r3, 8) // gsLen
	ctNmScan := m.NewLabel()
	ctNmNext := m.NewLabel()
	e.loop(ctNmScan)
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, ctNextPiece)
	m.Load(r3, r8, 0) // gIdx
	m.ShiftImm(shiftLeft, r3, 4, true)
	m.Op(aluAdd, r3, r5, true)
	m.Load(r1, r3, 0) // lo
	m.Op(aluTest, r1, r1, true)
	m.Jcc(condS, ctNmNext)
	m.Load(r2, r3, 8) // hi
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condS, ctNmNext)
	m.Op(aluSub, r2, r1, true)
	m.Op(aluAdd, r1, r4, true)
	m.Jmp(ctDoCopy)
	m.Bind(ctNmNext)
	m.OpImm(aluAdd, r8, 8, true)
	m.OpImm(aluSub, r9, 1, true)
	m.Jmp(ctNmScan)

	m.Bind(ctDoCopy)
	m.LeaLabel(r8, ctNextPiece)
	m.Jmp(e.copyBytesSub)

	m.Bind(ctNextPiece)
	m.OpImm(aluAdd, r6, e.sizeRxPiece, true)
	m.OpImm(aluSub, r7, 1, true)
	m.Jmp(ctPieceLoop)

	m.Bind(ctPieceDone)
	m.Load(r6, r5, 8) // next = caps[1]
	m.Load(r7, rRX, e.offRxSaveN)
	m.ShiftImm(shiftLeft, r7, 3, true)
	m.Op(aluAdd, r5, r7, true)
	m.Load(r9, rRX, e.offRxSaveCnt)
	m.OpImm(aluSub, r9, 1, true)
	m.Jmp(tmplCopyLoop)

	// ---- Copy trailing subj.s[next : len(subj.s)] and return Str(out) ----
	m.Bind(copyTail)
	m.Load(r2, rRX, e.offRxSaveSubj)
	e.emitRefToPtr(r2, r2, r3)
	m.LoadU32(r2, r2, e.offStrHdrByteLen)
	m.Op(aluSub, r2, r6, true)
	m.MovRR(r1, r4)
	m.Op(aluAdd, r1, r6, true)
	cpTailDone := m.NewLabel()
	m.LeaLabel(r8, cpTailDone)
	m.Jmp(e.copyBytesSub)
	m.Bind(cpTailDone)
	m.Bind(copied)

	m.Load(r8, rRX, e.offRxSaveArr)
	m.MovImm(r0, e.stringBits)
	m.Op(aluOr, r8, r0, true)
	m.Jmp(e.giveAndReturn)

	e.cold = append(e.cold, func() {
		// A failed search may have written captures. Only on success
		// can the new hit slide over the preceding hit's groups. Leave
		// the final full hit at the end for the statics and interrupts.
		m.Bind(compactHit)
		m.Op(aluSub, r0, r1, true)
		m.OpImm(aluAdd, r0, 2, true)
		m.Load(r3, rRX, e.offRxSaveCaps)
		m.Load(r4, rRX, e.offRxSpansPtr)
		m.MovRR(r5, r0)
		m.ShiftImm(shiftLeft, r5, 3, true)
		m.Op(aluAdd, r4, r5, true)
		m.Store(rRX, e.offRxSaveCaps, r4)
		m.MovRR(r5, r1)
		slide := m.NewLabel()
		e.loop(slide)
		m.Load(r6, r3, 0)
		m.Store(r4, 0, r6)
		m.Load(r6, r3, 8)
		m.Store(r4, 8, r6)
		m.OpImm(aluAdd, r3, 16, true)
		m.OpImm(aluAdd, r4, 16, true)
		m.OpImm(aluSub, r5, 2, true)
		m.OpImm(aluCmp, r5, 0, true)
		m.Jcc(condNE, slide)

		m.Jmp(hitReady)
		m.Bind(replaceStopped)
		e.emitStopped(true)
	})
	e.stopTo = e.bail
}

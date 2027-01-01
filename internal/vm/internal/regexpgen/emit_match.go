package regexpgen

import "math"

// emitStoreKeepScalarReg stores the non-pointer 8-byte Value in valReg into
// the call's keep cell (ctx.Stack + st.Keep * 8) and leaves valReg in r8.
func (e *emitter) emitStoreKeepScalarReg(valReg vreg) {
	m := e.m
	if valReg != r8 {
		m.MovRR(r8, valReg)
	}
	m.Load(r2, rRX, e.offRxSaveCtx)
	m.Load(r3, rRX, e.offRxSaveSt)
	m.Load(r3, r3, e.offStKeep)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Load(r0, r2, e.offCtxStack)
	m.Op(aluAdd, r0, r3, true)
	m.Store(r0, 0, r8)
}

// emitFillArrAndReturn builds a K-element plain Array (K = rx.saveCnt,
// 1 <= K <= spansMax/2) from (lo, hi) pairs in rx.spans[0..2*K) over the flat
// subject rx.saveSubj, roots it in the call's keep cell, and returns via
// giveAndReturn.
func (e *emitter) emitFillArrAndReturn() {
	m := e.m
	m.Align(16)
	m.Bind(e.fillArrAndReturn)

	// Load K = rx.saveCnt (1..256).
	m.Load(r6, rRX, e.offRxSaveCnt)
	allocWide := m.NewLabel()
	haveArr := m.NewLabel()
	m.OpImm(aluCmp, r6, e.arrPoolMax, true)
	m.Jcc(condA, allocWide)

	// ---- Pooled path: K in 1..8 -> pop from r.Realm.rx.arrPools[K-1] ----
	m.Load(r2, rRX, e.offRxRT)
	m.Load(r2, r2, e.offRTRealm)
	m.Load(r2, r2, e.offRealmRx)
	m.Lea(r3, r6, -1)
	m.ImulImm(r3, r3, e.sizePool)
	m.Lea(r4, r2, e.offRxRealmArrPool)
	m.Op(aluAdd, r4, r3, true) // r4 = &arrPools[K-1]
	m.Load(r5, r4, e.offPoolCount)
	poolReady := m.NewLabel()
	arrRefill := m.NewLabel()
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condE, arrRefill)
	e.rare(func() {
		// Refill arrPools[K-1] via jitRegExpRefillStub(rRX, refillArr0 + K - 1).
		m.Bind(arrRefill)
		m.Lea(r1, r6, e.refillArr0-1)
		afterArrRefill := m.NewLabel()
		m.LeaLabel(r0, afterArrRefill)
		m.Load(r9, rRX, e.offRxRefill)
		m.JmpReg(r9)

		m.Bind(afterArrRefill)
		m.Load(r6, rRX, e.offRxSaveCnt)
		m.Load(r2, rRX, e.offRxRT)
		m.Load(r2, r2, e.offRTRealm)
		m.Load(r2, r2, e.offRealmRx)
		m.Lea(r3, r6, -1)
		m.ImulImm(r3, r3, e.sizePool)
		m.Lea(r4, r2, e.offRxRealmArrPool)
		m.Op(aluAdd, r4, r3, true)
		m.Load(r5, r4, e.offPoolCount)
		m.Op(aluTest, r5, r5, true)
		m.Jcc(condE, e.bail)
		m.Jmp(poolReady)
	})

	m.Bind(poolReady)
	m.OpImm(aluSub, r5, 1, true)
	m.Store(r4, e.offPoolCount, r5)
	m.ShiftImm(shiftLeft, r5, 2, true)
	m.Lea(r2, r4, e.offPoolRefs)
	m.Op(aluAdd, r2, r5, true)
	m.LoadU32(r3, r2, 0) // r3 = arr (Object Ref)
	m.MovImm(r1, 0)
	m.Store32(r2, 0, r1) // clear pool.Refs[cnt] = 0
	m.Store(rRX, e.offRxSaveArr, r3)
	e.emitStoreKeepObj(r3)

	e.rare(func() {
		// ---- Large path: K in 9..256 -> single alloc via jitRegExpRefillStub(-K) ----
		m.Bind(allocWide)
		m.MovImm(r1, 0)
		m.Op(aluSub, r1, r6, true) // r1 = -K
		afterWideRefill := m.NewLabel()
		m.LeaLabel(r0, afterWideRefill)
		m.Load(r9, rRX, e.offRxRefill)
		m.JmpReg(r9)

		m.Bind(afterWideRefill)
		m.LoadU32(r3, rRX, e.offRxSaveArrObj)
		m.Op(aluTest, r3, r3, false)
		m.Jcc(condE, e.bail)
		m.Store(rRX, e.offRxSaveArr, r3)
		e.emitStoreKeepObj(r3)
		m.MovImm(r1, 0)
		m.Store32(rRX, e.offRxSaveArrObj, r1)
		m.Jmp(haveArr)
	})

	// ---- Fill loop: i = 0 .. K-1 ----
	m.Bind(haveArr)
	m.StoreImm(rRX, e.offRxSaveIdx, 0)
	m.StoreImm(rRX, e.offRxCurUnit, 0)
	m.StoreImm(rRX, e.offRxCurByte, 0)
	e.emitFillLoopSetup()
	fillLoop := m.NewLabel()
	fillDone := m.NewLabel()
	fillNext := m.NewLabel()

	e.loop(fillLoop)
	m.Load(r6, rRX, e.offRxSaveIdx)
	m.Load(r7, rRX, e.offRxSaveCnt)
	m.Op(aluCmp, r6, r7, true)
	m.Jcc(condAE, fillDone)

	// Load lo = spans[2*i], hi = spans[2*i+1].
	m.MovRR(r3, r6)
	m.ShiftImm(shiftLeft, r3, 4, true) // i * 16
	m.Load(r2, rRX, e.offRxSpansPtr)
	m.Op(aluAdd, r2, r3, true)
	m.Load(r4, r2, 0) // lo
	m.Load(r5, r2, 8) // hi

	// r8 = &elems[i] from cached elemsPtr (rx.saveRunAt).
	m.Load(r8, rRX, e.offRxSaveRunAt)
	m.MovRR(r3, r6)
	m.ShiftImm(shiftLeft, r3, 3, true) // i * 8
	m.Op(aluAdd, r8, r3, true)

	// Case 1: lo < 0 -> Undefined (no barrier needed).
	notUndef := m.NewLabel()
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condNS, notUndef)
	m.MovImm(r0, e.undefBits)
	m.Store(r8, 0, r0)
	m.Jmp(fillNext)

	// Case 2: lo == hi -> emptyString (ColorImmortal: no barrier needed).
	m.Bind(notUndef)
	notEmpty := m.NewLabel()
	m.Op(aluCmp, r4, r5, true)
	m.Jcc(condNE, notEmpty)
	m.Load(r0, rRX, e.offRxEmptyStr)
	m.MovImm(r1, e.stringBits)
	m.Op(aluOr, r0, r1, true)
	m.Store(r8, 0, r0)
	m.Jmp(fillNext)

	// Case 3: lo == 0 && hi == subj.Length -> subj itself.
	m.Bind(notEmpty)
	slicePiece := m.NewLabel()
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condNE, slicePiece)
	m.Load(r1, rRX, e.offRxSaveOutLen)
	m.Op(aluCmp, r5, r1, true)
	m.Jcc(condNE, slicePiece)
	m.Load(r0, rRX, e.offRxSaveSubj)
	m.MovImm(r1, e.stringBits)
	m.Op(aluOr, r0, r1, true)
	m.Store(r8, 0, r0)
	m.Load(r9, rRX, e.offRxSaveP)
	m.Load(r10, rRX, e.offRxSaveRunAt)
	m.OpImm(aluSub, r10, e.heapValArrayHdr, true)
	e.emitUncardedElemBarrier(r9, r10)
	m.Jmp(fillNext)

	// Case 4: proper substring [lo, hi) -> 1-char / FlatASCIIString (or UTF-16 slice).
	m.Bind(slicePiece)
	wideSlicePiece := m.NewLabel()
	m.Load(r0, rRX, e.offRxSaveFlag)
	m.OpImm(aluTest, r0, flagWide, false)
	m.Jcc(condNE, wideSlicePiece)
	e.emitFillASCIIPiece(fillNext)

	m.Bind(wideSlicePiece)
	e.emitFillUTF16Slice(fillNext)

	m.Bind(fillNext)
	m.Load(r6, rRX, e.offRxSaveIdx)
	m.OpImm(aluAdd, r6, 1, true)
	m.Store(rRX, e.offRxSaveIdx, r6)
	m.Jmp(fillLoop)

	m.Bind(fillDone)
	m.Load(r8, rRX, e.offRxSaveArr)
	m.MovImm(r0, e.objectBits)
	m.Op(aluOr, r8, r0, true)
	m.Jmp(e.giveAndReturn)

	e.rare(func() {
		// ---- Shared empty Array return (split limit == 0 or empty-string match) ----
		m.Bind(e.returnEmptyArr)
		m.MovImm(r1, uint64(e.refillEmptyArr))
		afterEmptyArr := m.NewLabel()
		m.LeaLabel(r0, afterEmptyArr)
		m.Load(r9, rRX, e.offRxRefill)
		m.JmpReg(r9)
		m.Bind(afterEmptyArr)
		m.LoadU32(r3, rRX, e.offRxSaveArrObj)
		m.Op(aluTest, r3, r3, false)
		m.Jcc(condE, e.bail)
		e.emitStoreKeepObj(r3)
		m.MovImm(r1, 0)
		m.Store32(rRX, e.offRxSaveArrObj, r1)
		m.Jmp(e.giveAndReturn)
	})
}

// asciiMatchCfg configures emitASCIIMatchStep for RoutineMatch, RoutineSplit,
// and RoutineSearch.
type asciiMatchCfg struct {
	allowSticky bool // respect fast.Flags & FlagSticky (true for match/search, false for split)
	useTrimTail bool // use TrimTail fast path (true for global match)
	hit         label
	miss        label
}

// emitASCIIMatchStep emits one ASCII match attempt at position r11 (= savePos)
// over flat ASCII subject (r2=subjPtr, r3=subjLen), storing captures into
// r0 (= saveCaps), using fast descriptor r10 (= saveFast).
// Does NOT touch rx.saveCnt, rx.saveP, rx.saveLimit, or rx.saveHasLast;
// scanLitSub/scanFoldSub may clobber rx.saveIdx.
func (e *emitter) emitASCIIMatchStep(cfg asciiMatchCfg) {
	m := e.m
	m.LoadU32(r9, r10, e.offFastFlags)

	// Optional TrimTail fast path (global match).
	if cfg.useTrimTail {
		notTrim := m.NewLabel()
		m.LoadU8(r5, r10, e.offFastTrimTail)
		m.Op(aluTest, r5, r5, false)
		m.Jcc(condE, notTrim)

		trimPastStart := m.NewLabel()
		m.Op(aluTest, r11, r11, true)
		m.Jcc(condNE, trimPastStart)
		// pos == 0: try ASCIICode with sticky=1.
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
		m.Jcc(condE, cfg.hit)
		m.OpImm(aluCmp, r0, e.nativeFailed, false)
		m.Jcc(condNE, e.bail)
		m.MovImm(r11, 1)
		m.Store(rRX, e.offRxSavePos, r11)
		m.Load(r0, rRX, e.offRxSaveSubj)
		retTrimBytes := m.NewLabel()
		m.LeaLabel(r8, retTrimBytes)
		m.Jmp(e.strBytesPtrSub)
		m.Bind(retTrimBytes)
		m.MovRR(r2, r0)
		m.LoadU32(r3, r1, e.offStrHdrLength)
		m.Load(r10, rRX, e.offRxSaveFast)
		m.Load(r0, rRX, e.offRxSaveCaps)

		m.Bind(trimPastStart)
		m.Load(r7, rRX, e.offRxSaveRunAt)
		haveRunAt := m.NewLabel()
		m.Op(aluTest, r7, r7, true)
		m.Jcc(condNS, haveRunAt)
		m.MovRR(r7, r3)
		m.Load(r5, r10, e.offFastTrimBits)
		m.Load(r6, r10, e.offFastTrimBits+8)
		trimBackLoop := m.NewLabel()
		trimBackDone := m.NewLabel()
		trimBackHi := m.NewLabel()
		e.loop(trimBackLoop)
		m.Op(aluTest, r7, r7, true)
		m.Jcc(condE, trimBackDone)
		m.Lea(r8, r7, -1)
		m.LoadIdx8(r1, r2, r8)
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
		m.Op(aluCmp, r11, r7, true)
		usePos := m.NewLabel()
		m.Jcc(condAE, usePos)
		m.MovRR(r11, r7)
		m.Bind(usePos)
		m.Op(aluCmp, r11, r3, true)
		m.Jcc(condA, cfg.miss)
		m.MovRR(r8, r3)
		m.Op(aluSub, r8, r11, true)
		m.LoadU8(r5, r10, e.offFastTrimMin)
		m.Op(aluCmp, r8, r5, true)
		m.Jcc(condB, cfg.miss)
		m.Store(r0, 0, r11)
		m.Store(r0, 8, r3)
		m.Load(r6, rRX, e.offRxSaveWid)
		m.MovImm(r7, 2)
		trimFill := m.NewLabel()
		e.loop(trimFill)
		m.Op(aluCmp, r7, r6, true)
		m.Jcc(condAE, cfg.hit)
		m.MovRR(r8, r7)
		m.ShiftImm(shiftLeft, r8, 3, true)
		m.Op(aluAdd, r8, r0, true)
		m.StoreImm(r8, 0, -1)
		m.OpImm(aluAdd, r7, 1, true)
		m.Jmp(trimFill)

		m.Bind(notTrim)
	}

	// Case 1: NativeKindClassASCII.
	m.LoadU8(r1, r10, e.offFastKind)
	notClass := m.NewLabel()
	m.OpImm(aluCmp, r1, e.kindClassA, false)
	m.Jcc(condNE, notClass)
	m.MovRR(r4, r3)
	if cfg.allowSticky {
		clsNotSt := m.NewLabel()
		m.OpImm(aluTest, r9, e.flagSticky, false)
		m.Jcc(condE, clsNotSt)
		m.Lea(r5, r11, 1)
		m.Op(aluCmp, r5, r4, true)
		m.Jcc(condAE, clsNotSt)
		m.MovRR(r4, r5)
		m.Bind(clsNotSt)
	}
	m.Load(r5, r10, e.offFastClsBits)
	m.Load(r6, r10, e.offFastClsBits+8)
	m.MovRR(r7, r11)
	clsLoop := m.NewLabel()
	clsHit := m.NewLabel()
	clsHi := m.NewLabel()
	clsNext := m.NewLabel()
	e.loop(clsLoop)
	m.Op(aluCmp, r7, r4, true)
	m.Jcc(condAE, cfg.miss)
	m.LoadIdx8(r1, r2, r7)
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
	m.Jmp(cfg.hit)

	// Cases 2-4: Non-sticky literal fast kinds.
	m.Bind(notClass)
	runCode := m.NewLabel()
	if cfg.allowSticky {
		m.OpImm(aluTest, r9, e.flagSticky, false)
		m.Jcc(condNE, runCode)
	}

	m.OpImm(aluCmp, r1, e.kindLitNonA, false)
	m.Jcc(condE, cfg.miss)

	// Kind == LitASCII.
	notLitA := m.NewLabel()
	m.OpImm(aluCmp, r1, e.kindLitASCII, false)
	m.Jcc(condNE, notLitA)
	m.Load(r6, r10, e.offFastLitLen)
	litNonEmpty := m.NewLabel()
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condNE, litNonEmpty)
	m.Store(r0, 0, r11)
	m.Store(r0, 8, r11)
	m.Jmp(cfg.hit)
	m.Bind(litNonEmpty)
	m.MovRR(r4, r11)
	m.Load(r5, r10, e.offFastLitPtr)
	m.LoadU32(r7, r10, e.offFastLitRare)
	litRet := m.NewLabel()
	m.LeaLabel(r8, litRet)
	m.Jmp(e.scanLitSub)
	m.Bind(litRet)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, cfg.miss)
	m.Load(r1, rRX, e.offRxSaveCaps)
	m.Store(r1, 0, r0)
	m.Op(aluAdd, r0, r6, true)
	m.Store(r1, 8, r0)
	m.Jmp(cfg.hit)

	// Kind == FoldASCII.
	m.Bind(notLitA)
	m.OpImm(aluCmp, r1, e.kindFoldA, false)
	m.Jcc(condNE, runCode)
	m.MovRR(r4, r11)
	m.Load(r5, r10, e.offFastLitPtr)
	m.Load(r6, r10, e.offFastLitLen)
	m.LoadU32(r7, r10, e.offFastLitRare)
	foldRet := m.NewLabel()
	m.LeaLabel(r8, foldRet)
	m.Jmp(e.scanFoldSub)
	m.Bind(foldRet)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, cfg.miss)
	m.Load(r1, rRX, e.offRxSaveCaps)
	m.Store(r1, 0, r0)
	m.Op(aluAdd, r0, r6, true)
	m.Store(r1, 8, r0)
	m.Jmp(cfg.hit)

	// Case 5: Compiled pattern native code.
	m.Bind(runCode)
	m.MovImm(r4, 0) // effSticky
	if cfg.allowSticky {
		notSt := m.NewLabel()
		m.OpImm(aluTest, r9, e.flagSticky, false)
		m.Jcc(condE, notSt)
		m.MovImm(r4, 1)
		m.Bind(notSt)
	}

	notAnch := m.NewLabel()
	m.LoadU8(r5, r10, e.offFastAnchored)
	m.Op(aluTest, r5, r5, false)
	m.Jcc(condE, notAnch)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condNE, cfg.miss)
	m.MovImm(r4, 1)
	m.OpImm(aluCmp, r5, 2, false)
	m.Jcc(condNE, notAnch)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, cfg.miss)
	m.LoadU8(r1, r2, 0)
	anchHi := m.NewLabel()
	m.OpImm(aluCmp, r1, 64, false)
	m.Jcc(condAE, anchHi)
	m.Load(r6, r10, e.offFastClsBits)
	m.MovImm(r7, 1)
	m.ShiftReg(shiftLeft, r7, r1, true)
	m.Op(aluTest, r6, r7, true)
	m.Jcc(condE, cfg.miss)
	m.Jmp(notAnch)
	m.Bind(anchHi)
	m.OpImm(aluSub, r1, 64, false)
	m.Load(r6, r10, e.offFastClsBits+8)
	m.MovImm(r7, 1)
	m.ShiftReg(shiftLeft, r7, r1, true)
	m.Op(aluTest, r6, r7, true)
	m.Jcc(condE, cfg.miss)
	m.Bind(notAnch)

	// Required literal check BEFORE ASCIICode == 0.
	m.Store(rRX, e.offNCSticky, r4)
	m.StoreImm(rRX, e.offNCLitAt, 0)
	reqDone := m.NewLabel()
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condNE, reqDone)
	m.LoadU8(r7, r10, e.offFastHasReq)
	m.Op(aluTest, r7, r7, false)
	m.Jcc(condE, reqDone)
	m.OpImm(aluCmp, r7, 2, false)
	m.Jcc(condE, cfg.miss)
	m.LoadS32(r4, r10, e.offFastReqMin)
	m.Op(aluAdd, r4, r11, true)
	m.Load(r5, r10, e.offFastReqPtr)
	m.Load(r6, r10, e.offFastReqLen)
	m.LoadU32(r7, r10, e.offFastReqRare)
	reqRet := m.NewLabel()
	m.LeaLabel(r8, reqRet)
	m.Jmp(e.scanLitSub)
	m.Bind(reqRet)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, cfg.miss)
	m.Store(rRX, e.offNCLitAt, r0)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r11, rRX, e.offRxSavePos)
	m.Load(r0, rRX, e.offRxSaveCaps)
	m.Bind(reqDone)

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
	afterNative := m.NewLabel()
	m.LeaLabel(r7, afterNative)
	m.Store(rRX, e.offNCRetAddr, r7)
	m.JmpReg(r5)

	m.Bind(afterNative)
	m.Load(r0, rRX, e.offNCStatus)
	m.OpImm(aluCmp, r0, e.nativeMatched, false)
	m.Jcc(condE, cfg.hit)
	m.OpImm(aluCmp, r0, e.nativeFailed, false)
	m.Jcc(condE, cfg.miss)
	m.OpImm(aluCmp, r0, e.nativeLit, false)
	m.Jcc(condNE, e.bail)
	// nativeLit: find next ReqLit from ctx.cur + ReqLitMinOff and resume.
	m.Load(r0, rRX, e.offRxSaveSubj)
	retStepLitBytes := m.NewLabel()
	m.LeaLabel(r8, retStepLitBytes)
	m.Jmp(e.strBytesPtrSub)
	m.Bind(retStepLitBytes)
	m.MovRR(r2, r0)
	m.LoadU32(r3, r1, e.offStrHdrLength)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r4, rRX, e.offNCCur)
	m.LoadS32(r1, r10, e.offFastReqMin)
	m.Op(aluAdd, r4, r1, true)
	m.Load(r5, r10, e.offFastReqPtr)
	m.Load(r6, r10, e.offFastReqLen)
	m.LoadU32(r7, r10, e.offFastReqRare)
	reqNext := m.NewLabel()
	m.LeaLabel(r8, reqNext)
	m.Jmp(e.scanLitSub)
	m.Bind(reqNext)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, cfg.miss)
	m.Store(rRX, e.offNCLitAt, r0)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r5, r10, e.offFastASCIIC)
	m.JmpReg(r5)
}

// emitCommitLegacyFromLastCaps checks cap(bufs[which^1]) >= width (bailing
// before any mutation if too small), then commits rx.lastCaps[0..width) into
// r.Realm.legacyRegExp and stores subj into input/subject via storePtr.
// Caller may pass preCheck=false if it already verified cap and stored saveWh.
func (e *emitter) emitCheckLegacyCap() {
	m := e.m
	m.Load(r5, rRX, e.offRxRT)
	m.Load(r5, r5, e.offRTRealm)
	m.LoadU8(r0, r5, e.offRealmLegWh)
	m.OpImm(aluXor, r0, 1, false)
	m.Store(rRX, e.offRxSaveWh, r0)
	m.ImulImm(r1, r0, 24)
	m.Lea(r6, r5, e.offRealmLegBuf)
	m.Op(aluAdd, r6, r1, true)
	m.Load(r7, r6, 16)
	m.Load(r8, rRX, e.offRxSaveWid)
	m.Op(aluCmp, r7, r8, true)
	m.Jcc(condB, e.bail)
}

func (e *emitter) emitCommitLegacyFromLastCaps() {
	m := e.m
	m.Load(r5, rRX, e.offRxRT)
	m.Load(r5, r5, e.offRTRealm)
	m.Load(r0, rRX, e.offRxSaveWh)
	m.ImulImm(r1, r0, 24)
	m.Lea(r6, r5, e.offRealmLegBuf)
	m.Op(aluAdd, r6, r1, true)
	m.Load(r8, rRX, e.offRxSaveWid)
	m.Load(r0, r6, 0)  // dst = SliceData(bufs[target])
	m.Store(r6, 8, r8) // len(bufs[target]) = width
	m.Lea(r1, rRX, e.offRxLastCaps)
	cpLoop := m.NewLabel()
	cpDone := m.NewLabel()
	e.loop(cpLoop)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, cpDone)
	m.Load(r2, r1, 0)
	m.Store(r0, 0, r2)
	m.OpImm(aluAdd, r0, 8, true)
	m.OpImm(aluAdd, r1, 8, true)
	m.OpImm(aluSub, r8, 1, true)
	m.Jmp(cpLoop)
	m.Bind(cpDone)

	m.Load(r0, rRX, e.offRxSaveWh)
	m.Store8(r5, e.offRealmLegWh, r0)
	m.Load(r0, rRX, e.offRxSaveWid)
	m.Store(r5, e.offRealmLegN, r0)
	m.MovImm(r0, 0)
	m.Store8(r5, e.offRealmLegInv, r0)
	m.Load(r1, rRX, e.offRxSaveSubj)
	m.Store32(r5, e.offRealmLegIn, r1)
	m.Store32(r5, e.offRealmLegSub, r1)
}

// emitPrepSubj validates GoArgs[1] (this = subject) as an engine-heap String,
// unwraps any thin forwarding chain, sets flagWide in r7 / rx.saveFlag if not
// ASCII, and flattens ConsString / caches UTF-16 code units via refillCode if
// needed. Expects r1=st, r2=rt, r5=realm, r6=rxRealm, r9=ctx (and r7=initFlag
// if hasInitFlag). On exit preserves r1, r2, r5, r6, r9 and leaves r4=subjRef
// and r7=saveFlag.
func (e *emitter) emitPrepSubj(refillCode int32, hasInitFlag bool) {
	m := e.m
	// GoArgs[1] (this = subject): String (ASCII or UTF-16; flatten / cache units if needed).
	m.Load(r8, r9, e.offCtxGoArgs+16)
	e.emitCheckTagRef(r4, r8, r10, e.stringBits, e.bail)
	e.emitUnwrapThinStr(r4, r8, r10) // r8 = subjPtr, r10 = Kind
	m.Store(rRX, e.offRxSaveSubj, r4)
	m.Store(rRX, e.offRxSaveStrs, r8)
	if !hasInitFlag {
		m.MovImm(r7, 0)
	}
	needPrep := m.NewLabel()
	subjFlat := m.NewLabel()
	m.OpImm(aluCmp, r10, e.heapKindConsString, false)
	m.Jcc(condE, needPrep)
	subjASCII := m.NewLabel()
	m.LoadU16(r10, r8, e.offHdrAux16)
	m.OpImm(aluTest, r10, e.strFlagASCII, false)
	m.Jcc(condNE, subjASCII)
	m.OpImm(aluOr, r7, flagWide, false)
	m.Bind(subjASCII)
	m.Store(rRX, e.offRxSaveFlag, r7)

	emptyWide := m.NewLabel()
	m.OpImm(aluTest, r7, flagWide, false)
	m.Jcc(condE, subjFlat)
	m.LoadU32(r10, r8, e.offStrHdrLength)
	m.Op(aluTest, r10, r10, false)
	m.Jcc(condE, emptyWide)
	m.MovRR(r0, r4)
	retU16 := m.NewLabel()
	m.LeaLabel(r8, retU16)
	m.Jmp(e.strUnits16PtrSub)
	m.Bind(retU16)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condE, needPrep)
	m.Store(rRX, e.offRxSaveRunAt, r0)
	// Restore r1=st, r2=rt clobbered by strUnits16PtrSub.
	m.Load(r1, rRX, e.offRxSaveSt)
	m.Load(r2, rRX, e.offRxRT)
	e.rare(func() {
		m.Bind(emptyWide)
		m.StoreImm(rRX, e.offRxSaveRunAt, 0)
		m.Jmp(subjFlat)
		m.Bind(needPrep)
		m.Store(rRX, e.offRxSaveFlag, r7)
		m.MovImm(r1, uint64(refillCode))
		afterPrep := m.NewLabel()
		m.LeaLabel(r0, afterPrep)
		m.Load(r8, rRX, e.offRxRefill)
		m.JmpReg(r8)
		m.Bind(afterPrep)
		m.Load(r4, rRX, e.offRxSaveSubj)
		e.emitUnwrapThinStr(r4, r8, r10)
		m.Store(rRX, e.offRxSaveSubj, r4)
		m.Store(rRX, e.offRxSaveStrs, r8)
		m.OpImm(aluCmp, r10, e.heapKindConsString, false)
		m.Jcc(condE, e.bail)
		m.Load(r7, rRX, e.offRxSaveFlag)
		afterASCII := m.NewLabel()
		m.LoadU16(r10, r8, e.offHdrAux16)
		m.OpImm(aluTest, r10, e.strFlagASCII, false)
		m.Jcc(condNE, afterASCII)
		m.OpImm(aluOr, r7, flagWide, false)
		m.Store(rRX, e.offRxSaveFlag, r7)
		m.Bind(afterASCII)
		prepDone := m.NewLabel()
		prepEmptyWide := m.NewLabel()
		m.OpImm(aluTest, r7, flagWide, false)
		m.Jcc(condE, prepDone)
		m.LoadU32(r10, r8, e.offStrHdrLength)
		m.Op(aluTest, r10, r10, false)
		m.Jcc(condE, prepEmptyWide)
		m.MovRR(r0, r4)
		retU16After := m.NewLabel()
		m.LeaLabel(r8, retU16After)
		m.Jmp(e.strUnits16PtrSub)
		m.Bind(retU16After)
		m.Op(aluTest, r0, r0, true)
		m.Jcc(condE, e.bail)
		m.Store(rRX, e.offRxSaveRunAt, r0)
		m.Jmp(prepDone)
		m.Bind(prepEmptyWide)
		m.StoreImm(rRX, e.offRxSaveRunAt, 0)
		m.Bind(prepDone)
		m.Load(r1, rRX, e.offRxSaveSt)
		m.Load(r2, rRX, e.offRxRT)
		m.Load(r5, r2, e.offRTRealm)
		m.Load(r6, r5, e.offRealmRx)
		m.Load(r9, rRX, e.offRxSaveCtx)
		m.Jmp(subjFlat)
	})
	m.Bind(subjFlat)
}

// emitMatch emits RoutineMatch, String.prototype.match(re) of an intrinsic
// RegExp: a global one's every match into an array of strings, another's
// one match as exec's result array, over an ASCII or a UTF-16 subject, a
// rope flattened first.
func (e *emitter) emitMatch(lMatch label) {
	m := e.m
	m.Align(16)
	m.Bind(lMatch)

	// Prologue checks.
	m.Load(r2, rRX, e.offCtxHost)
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
	m.Load(r4, r3, e.offJITRx)
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condE, e.bailEarly)
	m.Load(r5, r2, e.offRTRealm)
	m.Load(r6, r5, e.offRealmRx)
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condE, e.bailEarly)

	m.Store(r4, e.offRxSaveCtx, rRX)
	m.Store(r4, e.offRxSaveSt, r1)
	m.Store(r4, e.offRxSaveBack, r0)
	m.MovRR(r9, rRX)
	m.MovRR(rRX, r4)
	m.StoreImm(rRX, e.offNCLeft, int32(e.nativePoll))
	m.StoreImm(rRX, e.offRxPollLeft, int32(e.nativePoll))

	e.emitPrepSubj(e.refillPrepMatch, false)

	// GoArgs[2] (arg0 = RegExp): intrinsic RegExp with pristine RegExp.prototype.
	m.Load(r8, r9, e.offCtxGoArgs+32)
	e.emitCheckTagRef(r3, r8, r10, e.objectBits, e.bail)
	e.emitRefToPtr(r9, r3, r10) // r9 = oPtr (ExoticHeader)
	m.LoadU32(r10, r6, e.offRxRealmInitID)
	m.Op(aluTest, r10, r10, false)
	m.Jcc(condE, e.bail)
	m.LoadU32(r8, r9, e.offHdrAux32)
	m.Op(aluCmp, r8, r10, false)
	m.Jcc(condNE, e.bail)
	e.emitLoadRegExpData(r11, r9, r8, e.bail)
	m.Store(rRX, e.offRxSaveRd, r11)
	m.Load(r8, r11, e.offRdRealm)
	m.Op(aluCmp, r8, r5, true)
	m.Jcc(condNE, e.bail)
	e.emitCheckRegexpProtoPristine(r8, r10, e.bail)
	m.Store(rRX, e.offRxSaveRec, r3)

	// Require numeric lastIndex for safe scalar reset.
	m.LoadU32(r8, r9, e.offObjHdrVals)
	e.emitRefToPtr(r8, r8, r10)
	m.Store(rRX, e.offRxSaveVals, r8)
	m.Load(r0, r8, 0)
	m.MovImm(r8, e.numberLimit)
	m.Op(aluCmp, r0, r8, true)
	m.Jcc(condAE, e.bail)

	// Load fast, check bounds.
	m.Load(r8, r11, e.offRdRe)
	m.Load(r8, r8, 0)
	m.Lea(r10, r8, e.fastOffset)
	m.Store(rRX, e.offRxSaveFast, r10)

	m.LoadU32(r8, r10, e.offFastGrpCnt)
	m.OpImm(aluAdd, r8, 1, true)
	m.OpImm(aluCmp, r8, e.capMax/2, true)
	m.Jcc(condA, e.bail)
	m.Store(rRX, e.offRxSaveN, r8)
	m.ShiftImm(shiftLeft, r8, 1, true)
	m.Store(rRX, e.offRxSaveWid, r8)

	m.LoadU32(r8, r10, e.offFastCounters)
	m.OpImm(aluCmp, r8, 32, false)
	m.Jcc(condA, e.bail)
	m.LoadU32(r8, r10, e.offFastEmptyChk)
	m.OpImm(aluCmp, r8, 32, false)
	m.Jcc(condA, e.bail)

	// Non-global match: identical to RegExp.prototype.exec(re, subj) (preserves flagWide!).
	matchGlobal := m.NewLabel()
	m.LoadU32(r9, r10, e.offFastFlags)
	m.OpImm(aluTest, r9, e.flagGlobal, false)
	m.Jcc(condNE, matchGlobal)
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.Jmp(e.execFromMatch)

	m.Bind(matchGlobal)

	// Before collecting offsets, leave a long literal search or a single
	// class on ASCII to matchFixed. Its matches share their strings.
	ordinary := m.NewLabel()
	m.Load(r4, rRX, e.offRxSaveSubj)
	e.emitRefToPtr(r1, r4, r8)
	m.LoadU32(r8, r1, e.offStrHdrLength)
	m.OpImm(aluCmp, r8, e.spansShrink/2, true)
	m.Jcc(condBE, ordinary)
	m.OpImm(aluTest, r9, e.flagSticky, false)
	m.Jcc(condNE, ordinary)
	m.LoadU8(r8, r10, e.offFastKind)
	m.OpImm(aluCmp, r8, e.kindLitASCII, false)
	m.Jcc(condE, e.bail)
	m.OpImm(aluCmp, r8, e.kindClassA, false)
	m.Jcc(condNE, ordinary)
	m.LoadU16(r8, r1, e.offHdrAux16)
	m.OpImm(aluTest, r8, e.strFlagASCII, false)
	m.Jcc(condNE, e.bail)
	m.Bind(ordinary)

	// Interrupt check: tick between global matches.
	e.emitInterruptSetup(false, loopAfterFirst)
	matchStopped := m.NewLabel()
	e.stopTo = matchStopped

	// Global match loop into rx.curCaps, appending (caps[0], caps[1]) to rx.spans.
	m.StoreImm(rRX, e.offRxSavePos, 0)
	m.StoreImm(rRX, e.offRxSaveCnt, 0)
	m.StoreImm(rRX, e.offRxSaveRunAt, -1)
	m.Lea(r0, rRX, e.offRxCurCaps)
	m.Store(rRX, e.offRxSaveCaps, r0)

	// Hoist loop-invariant subject length (offRxSaveOutLen) and, for ASCII
	// subjects, subject bytes pointer (offRxSaveStrs) once before loop.
	m.Load(r0, rRX, e.offRxSaveSubj)
	m.Load(r7, rRX, e.offRxSaveFlag)
	mHoistWide := m.NewLabel()
	mHoistDone := m.NewLabel()
	m.OpImm(aluTest, r7, flagWide, false)
	m.Jcc(condNE, mHoistWide)
	e.emitCallStrBytesPtr()
	m.Store(rRX, e.offRxSaveStrs, r0)
	m.LoadU32(r3, r1, e.offStrHdrLength)
	m.Store(rRX, e.offRxSaveOutLen, r3)
	m.Jmp(mHoistDone)
	m.Bind(mHoistWide)
	e.emitRefToPtr(r1, r0, r8)
	m.LoadU32(r3, r1, e.offStrHdrLength)
	m.Store(rRX, e.offRxSaveOutLen, r3)
	m.Bind(mHoistDone)

	loop := m.NewLabel()
	got := m.NewLabel()
	done := m.NewLabel()

	e.loop(loop)
	m.Load(r3, rRX, e.offRxSaveOutLen)
	m.Load(r11, rRX, e.offRxSavePos)
	m.Op(aluCmp, r11, r3, true)
	m.Jcc(condA, done)
	e.emitLoopTick(true, false)
	matchWideStep := m.NewLabel()
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.OpImm(aluTest, r7, flagWide, false)
	m.Jcc(condNE, matchWideStep)
	m.Load(r2, rRX, e.offRxSaveStrs)
	m.Load(r3, rRX, e.offRxSaveOutLen)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r0, rRX, e.offRxSaveCaps)

	e.emitASCIIMatchStep(asciiMatchCfg{
		allowSticky: true,
		useTrimTail: true,
		hit:         got,
		miss:        done,
	})

	m.Bind(matchWideStep)
	m.Load(r0, rRX, e.offRxSaveSubj)
	retMatchU16 := m.NewLabel()
	m.LeaLabel(r8, retMatchU16)
	m.Jmp(e.strUnits16PtrSub)
	m.Bind(retMatchU16)
	m.MovRR(r2, r0)
	m.LoadU32(r3, r1, e.offStrHdrLength)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r0, rRX, e.offRxSaveCaps)
	e.emitWideMatchStep(wideMatchCfg{
		allowSticky: true,
		preserveIdx: false,
		posOff:      e.offRxSavePos,
		hit:         got,
		miss:        done,
	})

	// Hit: ensure room for 2*(count+1) slots in spansPtr, store (curCaps[0], curCaps[1]),
	// copy curCaps[0..width) -> lastCaps, advance pos.
	m.Bind(got)
	m.Load(r6, rRX, e.offRxSaveCnt)
	m.Lea(r7, r6, 1)
	m.ShiftImm(shiftLeft, r7, 1, true) // need = 2*(count+1)
	m.Load(r8, rRX, e.offRxSpansCap)
	matchSpansOK := m.NewLabel()
	m.Op(aluCmp, r7, r8, true)
	matchSpansGrow := m.NewLabel()
	m.Jcc(condA, matchSpansGrow)
	e.rare(func() {
		m.Bind(matchSpansGrow)
		m.Store(rRX, e.offRxSaveNeed, r7)
		m.MovImm(r1, uint64(e.refillGrowSpans))
		afterMatchGrow := m.NewLabel()
		m.LeaLabel(r0, afterMatchGrow)
		m.Load(r8, rRX, e.offRxRefill)
		m.JmpReg(r8)
		m.Bind(afterMatchGrow)
		m.Load(r6, rRX, e.offRxSaveCnt)
		m.Lea(r7, r6, 1)
		m.ShiftImm(shiftLeft, r7, 1, true)
		m.Load(r8, rRX, e.offRxSpansCap)
		m.Op(aluCmp, r7, r8, true)
		m.Jcc(condA, e.bail)
		m.Jmp(matchSpansOK)
	})
	m.Bind(matchSpansOK)

	m.Lea(r4, rRX, e.offRxCurCaps)
	m.Load(r1, r4, 0) // lo = curCaps[0]
	m.Load(r2, r4, 8) // hi = curCaps[1]
	m.MovRR(r7, r6)
	m.ShiftImm(shiftLeft, r7, 4, true) // count * 16
	m.Load(r5, rRX, e.offRxSpansPtr)
	m.Op(aluAdd, r5, r7, true)
	m.Store(r5, 0, r1)
	m.Store(r5, 8, r2)
	m.OpImm(aluAdd, r6, 1, true)
	m.Store(rRX, e.offRxSaveCnt, r6)

	// Copy curCaps[0..width) -> lastCaps.
	m.Lea(r5, rRX, e.offRxLastCaps)
	m.Load(r8, rRX, e.offRxSaveWid)
	copyLast := m.NewLabel()
	copyLastDone := m.NewLabel()
	e.loop(copyLast)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, copyLastDone)
	m.Load(r0, r4, 0)
	m.Store(r5, 0, r0)
	m.OpImm(aluAdd, r4, 8, true)
	m.OpImm(aluAdd, r5, 8, true)
	m.OpImm(aluSub, r8, 1, true)
	m.Jmp(copyLast)
	m.Bind(copyLastDone)

	// pos = hi; if lo == hi { pos = AdvanceStringIndex(subj, hi, unicode) }.
	notEmptyM := m.NewLabel()
	m.Op(aluCmp, r1, r2, true)
	m.Jcc(condNE, notEmptyM)
	e.emitUnicodeAdvance(r2)
	m.Jmp(loop)
	m.Bind(notEmptyM)
	m.Store(rRX, e.offRxSavePos, r2)
	m.Jmp(loop)

	// Loop finished.
	m.Bind(done)
	m.Load(r6, rRX, e.offRxSaveCnt)
	hasHit := m.NewLabel()
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condNE, hasHit)

	// Zero matches: reset lastIndex = 0, return Null.
	m.Load(r3, rRX, e.offRxSaveVals)
	m.StoreImm(r3, 0, 0)
	e.emitStoreKeepScalar(e.nullBits)
	m.MovImm(r8, e.nullBits)
	m.Jmp(e.giveAndReturn)

	// count > 0: check legacy cap before mutating, reset lastIndex = 0, commit
	// legacyRegExp, build and return Array via fillArrAndReturn.
	m.Bind(hasHit)
	e.emitCheckLegacyCap()
	m.Load(r3, rRX, e.offRxSaveVals)
	m.StoreImm(r3, 0, 0)
	e.emitCommitLegacyFromLastCaps()
	m.Jmp(e.fillArrAndReturn)

	e.cold = append(e.cold, func() {
		m.Bind(matchStopped)
		e.emitStopped(false)
	})
	e.stopTo = e.bail
}

// emitSplit emits RoutineSplit, String.prototype.split(re[, limit]) of an
// intrinsic RegExp whose species is RegExp: the pieces between the matches
// and each match's captures, up to the limit, over an ASCII or a UTF-16
// subject, the empty one included, a rope flattened first; lastIndex as it
// was.
func (e *emitter) emitSplit(lSplit label) {
	m := e.m
	m.Align(16)
	m.Bind(lSplit)

	// Prologue checks.
	m.Load(r2, rRX, e.offCtxHost)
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
	m.Load(r4, r3, e.offJITRx)
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condE, e.bailEarly)
	m.Load(r5, r2, e.offRTRealm)
	m.Load(r6, r5, e.offRealmRx)
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condE, e.bailEarly)

	m.Store(r4, e.offRxSaveCtx, rRX)
	m.Store(r4, e.offRxSaveSt, r1)
	m.Store(r4, e.offRxSaveBack, r0)
	m.MovRR(r9, rRX)
	m.MovRR(rRX, r4)
	m.StoreImm(rRX, e.offNCLeft, int32(e.nativePoll))
	m.StoreImm(rRX, e.offRxPollLeft, int32(e.nativePoll))

	e.emitPrepSubj(e.refillPrepSubj, false)

	// GoArgs[2] (arg0 = RegExp): intrinsic RegExp, pristine RegExp.prototype
	// AND pristine RegExp constructor (Symbol.species).
	m.Load(r8, r9, e.offCtxGoArgs+32)
	e.emitCheckTagRef(r3, r8, r10, e.objectBits, e.bail) // string/non-object sep -> jitSplitLeaf
	e.emitRefToPtr(r0, r3, r10)
	m.LoadU32(r10, r6, e.offRxRealmInitID)
	m.Op(aluTest, r10, r10, false)
	m.Jcc(condE, e.bail)
	m.LoadU32(r8, r0, e.offHdrAux32)
	m.Op(aluCmp, r8, r10, false)
	m.Jcc(condNE, e.bail)
	e.emitLoadRegExpData(r11, r0, r8, e.bail)
	m.Store(rRX, e.offRxSaveRd, r11)
	m.LoadU32(r8, r0, e.offObjHdrVals)
	e.emitRefToPtr(r8, r8, r10)
	m.Store(rRX, e.offRxSaveVals, r8)
	m.Load(r8, r11, e.offRdRealm)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, e.bail)
	e.emitCheckRegexpProtoPristine(r8, r10, e.bail)
	m.LoadU32(r8, r5, e.offRealmProtoCtor)
	e.emitCheckProtoPristine(r8, r8, r10, r0, e.bail)
	m.Store(rRX, e.offRxSaveRec, r3)

	// Parse limit from argc = (st.Op >> goOpArgcShift) & 0xff.
	m.Load(r7, r1, e.offStOp)
	m.ShiftImm(shiftRight, r7, uint8(e.goOpArgcShift), true)
	m.OpImm(aluAnd, r7, 0xff, false)
	limitMax := m.NewLabel()
	haveLimit := m.NewLabel()
	m.OpImm(aluCmp, r7, 1, false)
	m.Jcc(condE, limitMax)
	// argc == 2: check GoArgs[3] (undefined -> max; +0/-0/0<f<1 -> empty array; 1..0xFFFFFFFF -> trunc).
	m.Load(r8, r9, e.offCtxGoArgs+48)
	m.MovImm(r10, e.undefBits)
	m.Op(aluCmp, r8, r10, true)
	m.Jcc(condE, limitMax)
	m.MovImm(r10, e.numberLimit)
	m.Op(aluCmp, r8, r10, true)
	m.Jcc(condAE, e.bail)
	// Exact +0.0 or -0.0 ((bits << 1) == 0) -> limit 0 -> empty Array.
	m.MovRR(r10, r8)
	m.ShiftImm(shiftLeft, r10, 1, true)
	m.Op(aluTest, r10, r10, true)
	m.Jcc(condE, e.returnEmptyArr)
	m.MovGPRToF(f0, r8)
	m.FCmpLEZeroOrNaN(f0, e.bail)
	m.MovImm(r10, math.Float64bits(4294967295.0))
	m.MovGPRToF(f1, r10)
	m.FCmpGT(f0, f1, e.bail)
	m.CvtFToI64Trunc(r8, f0)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, e.returnEmptyArr) // 0 < f < 1 -> ToUint32 == 0 -> []
	m.Jmp(haveLimit)

	m.Bind(limitMax)
	m.MovImm(r8, 0xFFFFFFFF)
	m.Bind(haveLimit)
	m.Store(rRX, e.offRxSaveLimit, r8)

	// Load fast, check bounds.
	m.Load(r8, r11, e.offRdRe)
	m.Load(r8, r8, 0)
	m.Lea(r10, r8, e.fastOffset)
	m.Store(rRX, e.offRxSaveFast, r10)

	m.LoadU32(r8, r10, e.offFastGrpCnt)
	m.OpImm(aluAdd, r8, 1, true)
	m.OpImm(aluCmp, r8, e.capMax/2, true)
	m.Jcc(condA, e.bail)
	m.Store(rRX, e.offRxSaveN, r8)
	m.ShiftImm(shiftLeft, r8, 1, true)
	m.Store(rRX, e.offRxSaveWid, r8)

	m.LoadU32(r8, r10, e.offFastCounters)
	m.OpImm(aluCmp, r8, 32, false)
	m.Jcc(condA, e.bail)
	m.LoadU32(r8, r10, e.offFastEmptyChk)
	m.OpImm(aluCmp, r8, 32, false)
	m.Jcc(condA, e.bail)

	// Interrupt check: tick between split iterations.
	e.emitInterruptSetup(false, loopTickFirst)
	splitStopped := m.NewLabel()
	e.stopTo = splitStopped

	// Empty subject special case (limit > 0): single non-sticky match at 0.
	// Hit -> commit legacyRegExp, return []; miss -> return [""].
	splitNonEmpty, splitEmpty := m.NewLabel(), m.NewLabel()
	e.emitRefToPtr(r8, r4, r0)
	m.LoadU32(r8, r8, e.offStrHdrLength)
	m.Op(aluTest, r8, r8, false)
	m.Jcc(condE, splitEmpty)
	m.Bind(splitNonEmpty)
	e.rare(func() {
		m.Bind(splitEmpty)
		m.StoreImm(rRX, e.offRxSavePos, 0)
		m.Lea(r0, rRX, e.offRxCurCaps)
		m.Store(rRX, e.offRxSaveCaps, r0)
		m.Load(r0, rRX, e.offRxSaveSubj)
		retEmptyBytes := m.NewLabel()
		m.LeaLabel(r8, retEmptyBytes)
		m.Jmp(e.strBytesPtrSub)
		m.Bind(retEmptyBytes)
		m.MovRR(r2, r0)
		m.MovImm(r3, 0)
		m.MovImm(r11, 0)
		m.Load(r0, rRX, e.offRxSaveCaps)
		m.Load(r10, rRX, e.offRxSaveFast)
		emptyHit := m.NewLabel()
		emptyMiss := m.NewLabel()
		e.emitASCIIMatchStep(asciiMatchCfg{
			allowSticky: false,
			useTrimTail: false,
			hit:         emptyHit,
			miss:        emptyMiss,
		})
		m.Bind(emptyHit)
		m.Lea(r4, rRX, e.offRxCurCaps)
		m.Lea(r5, rRX, e.offRxLastCaps)
		m.Load(r8, rRX, e.offRxSaveWid)
		cpEmpLast := m.NewLabel()
		cpEmpDone := m.NewLabel()
		e.loop(cpEmpLast)
		m.Op(aluTest, r8, r8, true)
		m.Jcc(condE, cpEmpDone)
		m.Load(r0, r4, 0)
		m.Store(r5, 0, r0)
		m.OpImm(aluAdd, r4, 8, true)
		m.OpImm(aluAdd, r5, 8, true)
		m.OpImm(aluSub, r8, 1, true)
		m.Jmp(cpEmpLast)
		m.Bind(cpEmpDone)
		e.emitCheckLegacyCap()
		e.emitCommitLegacyFromLastCaps()
		m.Jmp(e.returnEmptyArr)
		m.Bind(emptyMiss)
		m.Load(r9, rRX, e.offRxSpansPtr)
		m.StoreImm(r9, 0, 0)
		m.StoreImm(r9, 8, 0)
		m.StoreImm(rRX, e.offRxSaveCnt, 1)
		m.Jmp(e.fillArrAndReturn)
	})

	// Split loop: p=0, q=0, count=0, hasLast=0.
	m.StoreImm(rRX, e.offRxSaveP, 0)
	m.StoreImm(rRX, e.offRxSavePos, 0)
	m.StoreImm(rRX, e.offRxSaveCnt, 0)
	m.StoreImm(rRX, e.offRxSaveHasLast, 0)
	m.Lea(r0, rRX, e.offRxCurCaps)
	m.Store(rRX, e.offRxSaveCaps, r0)

	loop := m.NewLabel()
	got := m.NewLabel()
	loopEnd := m.NewLabel()
	commit := m.NewLabel()

	e.loop(loop)
	m.Load(r4, rRX, e.offRxSaveSubj)
	e.emitRefToPtr(r1, r4, r8)
	m.LoadU32(r3, r1, e.offStrHdrLength)
	m.Load(r11, rRX, e.offRxSavePos) // q
	m.Op(aluCmp, r11, r3, true)
	m.Jcc(condAE, loopEnd) // q >= size -> break
	e.emitLoopTick(false, false)
	splitWideStep := m.NewLabel()
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.OpImm(aluTest, r7, flagWide, false)
	m.Jcc(condNE, splitWideStep)
	m.MovRR(r0, r4)
	retSplitBytes := m.NewLabel()
	m.LeaLabel(r8, retSplitBytes)
	m.Jmp(e.strBytesPtrSub)
	m.Bind(retSplitBytes)
	m.MovRR(r2, r0)
	m.LoadU32(r3, r1, e.offStrHdrLength)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r0, rRX, e.offRxSaveCaps)

	// Non-sticky search from q (split ignores FlagSticky).
	e.emitASCIIMatchStep(asciiMatchCfg{
		allowSticky: false,
		useTrimTail: false,
		hit:         got,
		miss:        loopEnd,
	})

	m.Bind(splitWideStep)
	m.MovRR(r0, r4)
	retSplitU16 := m.NewLabel()
	m.LeaLabel(r8, retSplitU16)
	m.Jmp(e.strUnits16PtrSub)
	m.Bind(retSplitU16)
	m.MovRR(r2, r0)
	m.LoadU32(r3, r1, e.offStrHdrLength)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r0, rRX, e.offRxSaveCaps)
	e.emitWideMatchStep(wideMatchCfg{
		allowSticky: false,
		preserveIdx: false,
		posOff:      e.offRxSavePos,
		hit:         got,
		miss:        loopEnd,
	})

	// Match found in rx.curCaps.
	m.Bind(got)
	m.Load(r4, rRX, e.offRxSaveSubj)
	e.emitRefToPtr(r4, r4, r0)
	m.LoadU32(r3, r4, e.offStrHdrLength) // size
	m.Lea(r4, rRX, e.offRxCurCaps)
	m.Load(r1, r4, 0) // at = curCaps[0]
	m.Op(aluCmp, r1, r3, true)
	m.Jcc(condAE, loopEnd) // at >= size -> break

	// Update lastCaps = curCaps[0..width) and saveHasLast = 1 (even if e == p!).
	m.StoreImm(rRX, e.offRxSaveHasLast, 1)
	m.Lea(r5, rRX, e.offRxLastCaps)
	m.Load(r8, rRX, e.offRxSaveWid)
	cpLast := m.NewLabel()
	cpLastDone := m.NewLabel()
	e.loop(cpLast)
	m.Op(aluTest, r8, r8, true)
	m.Jcc(condE, cpLastDone)
	m.Load(r0, r4, 0)
	m.Store(r5, 0, r0)
	m.OpImm(aluAdd, r4, 8, true)
	m.OpImm(aluAdd, r5, 8, true)
	m.OpImm(aluSub, r8, 1, true)
	m.Jmp(cpLast)
	m.Bind(cpLastDone)

	m.Lea(r4, rRX, e.offRxCurCaps)
	m.Load(r2, r4, 8) // e = min(curCaps[1], size)
	eClamped := m.NewLabel()
	m.Op(aluCmp, r2, r3, true)
	m.Jcc(condBE, eClamped)
	m.MovRR(r2, r3)
	m.Bind(eClamped)

	m.Load(r5, rRX, e.offRxSaveP) // p
	notZeroProg := m.NewLabel()
	m.Op(aluCmp, r2, r5, true)
	m.Jcc(condNE, notZeroProg)
	// e == p: empty match making no progress -> q = AdvanceStringIndex(subj, at, unicode), continue.
	e.emitUnicodeAdvance(r1)
	m.Jmp(loop)

	m.Bind(notZeroProg)
	// Append piece (p, at), growing spans dynamically if needed.
	m.Load(r6, rRX, e.offRxSaveCnt)
	m.Lea(r7, r6, 1)
	m.ShiftImm(shiftLeft, r7, 1, true)
	m.Load(r8, rRX, e.offRxSpansCap)
	spPieceOK := m.NewLabel()
	m.Op(aluCmp, r7, r8, true)
	spPieceGrow := m.NewLabel()
	m.Jcc(condA, spPieceGrow)
	e.rare(func() {
		m.Bind(spPieceGrow)
		m.Store(rRX, e.offRxSaveIdx, r2) // preserve e across refill
		m.Store(rRX, e.offRxSaveNeed, r7)
		m.MovImm(r1, uint64(e.refillGrowSpans))
		afterSpPieceGrow := m.NewLabel()
		m.LeaLabel(r0, afterSpPieceGrow)
		m.Load(r8, rRX, e.offRxRefill)
		m.JmpReg(r8)
		m.Bind(afterSpPieceGrow)
		m.Load(r6, rRX, e.offRxSaveCnt)
		m.Lea(r7, r6, 1)
		m.ShiftImm(shiftLeft, r7, 1, true)
		m.Load(r8, rRX, e.offRxSpansCap)
		m.Op(aluCmp, r7, r8, true)
		m.Jcc(condA, e.bail)
		m.Lea(r4, rRX, e.offRxCurCaps)
		m.Load(r1, r4, 0)
		m.Load(r2, rRX, e.offRxSaveIdx)
		m.Load(r5, rRX, e.offRxSaveP)
		m.Jmp(spPieceOK)
	})
	m.Bind(spPieceOK)
	m.MovRR(r7, r6)
	m.ShiftImm(shiftLeft, r7, 4, true)
	m.Load(r9, rRX, e.offRxSpansPtr)
	m.Op(aluAdd, r9, r7, true)
	m.Store(r9, 0, r5) // p
	m.Store(r9, 8, r1) // at
	m.OpImm(aluAdd, r6, 1, true)
	m.Store(rRX, e.offRxSaveCnt, r6)
	m.Load(r10, rRX, e.offRxSaveLimit)
	m.Op(aluCmp, r6, r10, true)
	m.Jcc(condE, commit)

	// p = e.
	m.Store(rRX, e.offRxSaveP, r2)

	// Append capture groups g = 2; g < width; g += 2.
	m.MovImm(r7, 2)
	m.Load(r8, rRX, e.offRxSaveWid)
	grpLoop := m.NewLabel()
	grpDone := m.NewLabel()
	e.loop(grpLoop)
	m.Op(aluCmp, r7, r8, true)
	m.Jcc(condAE, grpDone)
	m.Lea(r9, r6, 1)
	m.ShiftImm(shiftLeft, r9, 1, true)
	m.Load(r0, rRX, e.offRxSpansCap)
	spGrpOK := m.NewLabel()
	m.Op(aluCmp, r9, r0, true)
	spGrpGrow := m.NewLabel()
	m.Jcc(condA, spGrpGrow)
	e.rare(func() {
		m.Bind(spGrpGrow)
		m.Store(rRX, e.offRxSaveIdx, r7) // preserve g across refill (e is in saveP)
		m.Store(rRX, e.offRxSaveNeed, r9)
		m.MovImm(r1, uint64(e.refillGrowSpans))
		afterSpGrpGrow := m.NewLabel()
		m.LeaLabel(r0, afterSpGrpGrow)
		m.Load(r8, rRX, e.offRxRefill)
		m.JmpReg(r8)
		m.Bind(afterSpGrpGrow)
		m.Load(r6, rRX, e.offRxSaveCnt)
		m.Lea(r9, r6, 1)
		m.ShiftImm(shiftLeft, r9, 1, true)
		m.Load(r0, rRX, e.offRxSpansCap)
		m.Op(aluCmp, r9, r0, true)
		m.Jcc(condA, e.bail)
		m.Load(r2, rRX, e.offRxSaveP)
		m.Lea(r4, rRX, e.offRxCurCaps)
		m.Load(r7, rRX, e.offRxSaveIdx)
		m.Load(r8, rRX, e.offRxSaveWid)
		m.Load(r10, rRX, e.offRxSaveLimit)
		m.Jmp(spGrpOK)
	})
	m.Bind(spGrpOK)
	m.MovRR(r0, r7)
	m.ShiftImm(shiftLeft, r0, 3, true)
	m.Op(aluAdd, r0, r4, true) // &curCaps[g]
	m.Load(r1, r0, 0)          // lo
	m.Load(r5, r0, 8)          // hi
	grpValid := m.NewLabel()
	m.MovRR(r0, r1)
	m.Op(aluOr, r0, r5, true)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condNS, grpValid)
	m.MovImm(r1, ^uint64(0))
	m.MovImm(r5, ^uint64(0))
	m.Bind(grpValid)
	m.MovRR(r9, r6)
	m.ShiftImm(shiftLeft, r9, 4, true)
	m.Load(r0, rRX, e.offRxSpansPtr)
	m.Op(aluAdd, r9, r0, true)
	m.Store(r9, 0, r1)
	m.Store(r9, 8, r5)
	m.OpImm(aluAdd, r6, 1, true)
	m.Store(rRX, e.offRxSaveCnt, r6)
	m.Op(aluCmp, r6, r10, true)
	m.Jcc(condE, commit)
	m.OpImm(aluAdd, r7, 2, true)
	m.Jmp(grpLoop)

	m.Bind(grpDone)
	// q = p (r2).
	m.Store(rRX, e.offRxSavePos, r2)
	m.Jmp(loop)

	// Trailing piece (p, size).
	m.Bind(loopEnd)
	m.Load(r6, rRX, e.offRxSaveCnt)
	m.Lea(r7, r6, 1)
	m.ShiftImm(shiftLeft, r7, 1, true)
	m.Load(r8, rRX, e.offRxSpansCap)
	spTrailOK := m.NewLabel()
	m.Op(aluCmp, r7, r8, true)
	spTrailGrow := m.NewLabel()
	m.Jcc(condA, spTrailGrow)
	e.rare(func() {
		m.Bind(spTrailGrow)
		m.Store(rRX, e.offRxSaveNeed, r7)
		m.MovImm(r1, uint64(e.refillGrowSpans))
		afterSpTrailGrow := m.NewLabel()
		m.LeaLabel(r0, afterSpTrailGrow)
		m.Load(r8, rRX, e.offRxRefill)
		m.JmpReg(r8)
		m.Bind(afterSpTrailGrow)
		m.Load(r6, rRX, e.offRxSaveCnt)
		m.Lea(r7, r6, 1)
		m.ShiftImm(shiftLeft, r7, 1, true)
		m.Load(r8, rRX, e.offRxSpansCap)
		m.Op(aluCmp, r7, r8, true)
		m.Jcc(condA, e.bail)
		m.Jmp(spTrailOK)
	})
	m.Bind(spTrailOK)
	m.Load(r5, rRX, e.offRxSaveP)
	m.Load(r4, rRX, e.offRxSaveSubj)
	e.emitRefToPtr(r4, r4, r0)
	m.LoadU32(r3, r4, e.offStrHdrLength)
	m.MovRR(r7, r6)
	m.ShiftImm(shiftLeft, r7, 4, true)
	m.Load(r9, rRX, e.offRxSpansPtr)
	m.Op(aluAdd, r9, r7, true)
	m.Store(r9, 0, r5)
	m.Store(r9, 8, r3)
	m.OpImm(aluAdd, r6, 1, true)
	m.Store(rRX, e.offRxSaveCnt, r6)

	// Commit legacyRegExp if any match occurred, then build Array and return.
	m.Bind(commit)
	m.Load(r0, rRX, e.offRxSaveHasLast)
	noLeg := m.NewLabel()
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condE, noLeg)
	e.emitCheckLegacyCap()
	e.emitCommitLegacyFromLastCaps()
	m.Bind(noLeg)
	m.Jmp(e.fillArrAndReturn)

	e.cold = append(e.cold, func() {
		m.Bind(splitStopped)
		e.emitStopped(false)
	})
	e.stopTo = e.bail
}

// emitSearch emits RoutineSearch, String.prototype.search(re) of an
// intrinsic RegExp: the first match's index from 0, over an ASCII or a
// UTF-16 subject, a rope flattened first; lastIndex as it was.
func (e *emitter) emitSearch(lSearch label) {
	m := e.m
	m.Align(16)
	m.Bind(lSearch)

	// Prologue checks.
	m.Load(r2, rRX, e.offCtxHost)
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
	m.Load(r4, r3, e.offJITRx)
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condE, e.bailEarly)
	m.Load(r5, r2, e.offRTRealm)
	m.Load(r6, r5, e.offRealmRx)
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condE, e.bailEarly)

	m.Store(r4, e.offRxSaveCtx, rRX)
	m.Store(r4, e.offRxSaveSt, r1)
	m.Store(r4, e.offRxSaveBack, r0)
	m.MovRR(r9, rRX)
	m.MovRR(rRX, r4)
	m.StoreImm(rRX, e.offNCLeft, int32(e.nativePoll))
	m.StoreImm(rRX, e.offRxPollLeft, int32(e.nativePoll))

	e.emitPrepSubj(e.refillPrepSubj, false)

	// GoArgs[2] (arg0 = RegExp): intrinsic RegExp with pristine RegExp.prototype.
	m.Load(r8, r9, e.offCtxGoArgs+32)
	e.emitCheckTagRef(r3, r8, r10, e.objectBits, e.bail)
	e.emitRefToPtr(r9, r3, r10) // r9 = oPtr (ExoticHeader)
	m.LoadU32(r10, r6, e.offRxRealmInitID)
	m.Op(aluTest, r10, r10, false)
	m.Jcc(condE, e.bail)
	m.LoadU32(r8, r9, e.offHdrAux32)
	m.Op(aluCmp, r8, r10, false)
	m.Jcc(condNE, e.bail)
	e.emitLoadRegExpData(r11, r9, r8, e.bail)
	m.Store(rRX, e.offRxSaveRd, r11)
	m.Load(r8, r11, e.offRdRealm)
	m.Op(aluCmp, r8, r5, true)
	m.Jcc(condNE, e.bail)
	e.emitCheckRegexpProtoPristine(r8, r10, e.bail)
	m.Store(rRX, e.offRxSaveRec, r3)

	// Require numeric lastIndex (safe if st.Give resets o.Vals[0]).
	m.LoadU32(r8, r9, e.offObjHdrVals)
	e.emitRefToPtr(r8, r8, r10)
	m.Store(rRX, e.offRxSaveVals, r8)
	m.Load(r0, r8, 0)
	m.MovImm(r8, e.numberLimit)
	m.Op(aluCmp, r0, r8, true)
	m.Jcc(condAE, e.bail)

	// Load fast, check bounds.
	m.Load(r8, r11, e.offRdRe)
	m.Load(r8, r8, 0)
	m.Lea(r10, r8, e.fastOffset)
	m.Store(rRX, e.offRxSaveFast, r10)

	m.LoadU32(r8, r10, e.offFastGrpCnt)
	m.OpImm(aluAdd, r8, 1, true)
	m.OpImm(aluCmp, r8, e.capMax/2, true)
	m.Jcc(condA, e.bail)
	m.Store(rRX, e.offRxSaveN, r8)
	m.ShiftImm(shiftLeft, r8, 1, true)
	m.Store(rRX, e.offRxSaveWid, r8)

	m.LoadU32(r8, r10, e.offFastCounters)
	m.OpImm(aluCmp, r8, 32, false)
	m.Jcc(condA, e.bail)
	m.LoadU32(r8, r10, e.offFastEmptyChk)
	m.OpImm(aluCmp, r8, 32, false)
	m.Jcc(condA, e.bail)

	// Interrupt check: go to Go where the runtime is stopped already.
	e.emitInterruptSetup(false, loopNone)

	// Target legacy capture buffer: bufs[which ^ 1].
	e.emitCheckLegacyCap()
	m.Load(r5, rRX, e.offRxRT)
	m.Load(r5, r5, e.offRTRealm)
	m.Load(r0, rRX, e.offRxSaveWh)
	m.ImulImm(r1, r0, 24)
	m.Lea(r6, r5, e.offRealmLegBuf)
	m.Op(aluAdd, r6, r1, true)
	m.Load(r0, r6, 0) // capsPtr = SliceData(bufs[target])
	m.Store(rRX, e.offRxSaveCaps, r0)

	// Single match from start = 0, respecting FlagSticky.
	m.StoreImm(rRX, e.offRxSavePos, 0)
	m.Load(r4, rRX, e.offRxSaveSubj)
	m.MovImm(r11, 0)

	hit := m.NewLabel()
	miss := m.NewLabel()
	searchWideStep := m.NewLabel()
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.OpImm(aluTest, r7, flagWide, false)
	m.Jcc(condNE, searchWideStep)
	m.Load(r1, rRX, e.offRxSaveStrs)
	m.LoadU8(r2, r1, e.offHdrKind)
	asciiBytesSlow := m.NewLabel()
	asciiBytesDone := m.NewLabel()
	m.OpImm(aluCmp, r2, e.heapKindFlatASCII, false)
	m.Jcc(condNE, asciiBytesSlow)
	m.Lea(r2, r1, e.heapStringHdrSize)
	m.LoadU32(r3, r1, e.offStrHdrLength)
	m.Bind(asciiBytesDone)
	e.rare(func() {
		m.Bind(asciiBytesSlow)
		m.MovRR(r0, r4)
		retSlowBytes := m.NewLabel()
		m.LeaLabel(r8, retSlowBytes)
		m.Jmp(e.strBytesPtrSub)
		m.Bind(retSlowBytes)
		m.MovRR(r2, r0)
		m.LoadU32(r3, r1, e.offStrHdrLength)
		m.Jmp(asciiBytesDone)
	})
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r0, rRX, e.offRxSaveCaps)
	e.emitASCIIMatchStep(asciiMatchCfg{
		allowSticky: true,
		useTrimTail: false,
		hit:         hit,
		miss:        miss,
	})

	m.Bind(searchWideStep)
	m.Load(r1, rRX, e.offRxSaveStrs)
	m.Load(r2, rRX, e.offRxSaveRunAt)
	m.LoadU32(r3, r1, e.offStrHdrLength)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r0, rRX, e.offRxSaveCaps)
	e.emitWideMatchStep(wideMatchCfg{
		allowSticky: true,
		preserveIdx: false,
		posOff:      e.offRxSavePos,
		hit:         hit,
		miss:        miss,
	})

	// Miss: return Int(-1) without modifying lastIndex or legacyRegExp.
	m.Bind(miss)
	negOneBits := math.Float64bits(-1)
	e.emitStoreKeepScalar(negOneBits)
	m.MovImm(r8, negOneBits)
	m.Jmp(e.giveAndReturn)

	// Hit: commit legacyRegExp (caps already written into bufs[target]),
	// return Int(caps[0]) without modifying lastIndex.
	m.Bind(hit)
	m.Load(r5, rRX, e.offRxRT)
	m.Load(r5, r5, e.offRTRealm)
	m.Load(r0, rRX, e.offRxSaveWh)
	m.ImulImm(r1, r0, 24)
	m.Lea(r6, r5, e.offRealmLegBuf)
	m.Op(aluAdd, r6, r1, true)
	m.Load(r8, rRX, e.offRxSaveWid)
	m.Store(r6, 8, r8) // len(bufs[target]) = width
	m.Store8(r5, e.offRealmLegWh, r0)
	m.Store(r5, e.offRealmLegN, r8)
	m.MovImm(r0, 0)
	m.Store8(r5, e.offRealmLegInv, r0)
	m.Load(r1, rRX, e.offRxSaveSubj)
	m.Store32(r5, e.offRealmLegIn, r1)
	m.Store32(r5, e.offRealmLegSub, r1)

	m.Load(r0, rRX, e.offRxSaveCaps)
	m.Load(r0, r0, 0) // caps[0]
	m.CvtI64ToF(f0, r0)
	m.MovFToGPR(r8, f0)
	e.emitStoreKeepScalarReg(r8)
	m.Jmp(e.giveAndReturn)
}

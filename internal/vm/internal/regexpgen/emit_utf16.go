package regexpgen

// outMeta bit flags in jitRegExpScratch.outMeta for UTF-16 replace validation.
// Low 3 bits match heap.StrFlagASCII, heap.StrFlagEndsHigh, heap.StrFlagStartsLow.
const (
	outMetaASCII     = 1 << 0 // every emitted segment had byteLen == unitLen
	outMetaEndsHigh  = 1 << 1 // last non-empty segment ends with lone high surrogate
	outMetaStartsLow = 1 << 2 // first non-empty segment starts with lone low surrogate
	outMetaNonEmpty  = 1 << 3 // at least one non-empty segment has been emitted
)

// wideMatchCfg configures emitWideMatchStep for exec/test, replace/replaceAll,
// match, split, and search over UTF-16 code units (subj.aux).
type wideMatchCfg struct {
	allowSticky bool  // respect fast.Flags & FlagSticky (false for split)
	preserveIdx bool  // preserve rx.saveIdx across scan* calls (true for replace)
	posOff      int32 // scratch offset holding start unit index (offRxSaveStt or offRxSavePos)
	hit         label
	miss        label
}

// emitScanLitUnits emits scanLitUnitsSub: UTF-16 literal search over []uint16.
// Inputs:  r2=u16Ptr, r3=u16Len, r4=from, r5=litPtr (*uint16),
//
//	r6=litLen (> 0), r7=litRare, r8=return addr.
//
// Output:  r0 = match unit index (>= 0) or -1.
// Preserves rRX, r2, r3, r5, r6, r8 (saves/restores r3 in rx.saveIdx).
func (e *emitter) emitScanLitUnits() {
	m := e.m
	m.Align(16)
	m.Bind(e.scanLitUnitsSub)
	miss := m.NewLabel()
	m.Store(rRX, e.offRxSaveIdx, r3)
	// last = u16Len - litLen; if from < 0 || from > last -> miss.
	m.MovRR(r9, r3)
	m.Op(aluSub, r9, r6, true)
	m.Op(aluCmp, r4, r9, true)
	m.Jcc(condG, miss)
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condS, miss)

	// pos = from + k; endPos = last + k (inclusive).
	m.Op(aluAdd, r4, r7, true)
	m.Op(aluAdd, r9, r7, true)

	reBroadcast := m.NewLabel()
	simdLoop := m.NewLabel()
	simdHit := m.NewLabel()
	unitLoop := m.NewLabel()
	checkCand := m.NewLabel()
	candMiss := m.NewLabel()
	hit := m.NewLabel()

	m.Bind(reBroadcast)
	m.LoadIdx16(r10, r5, r7)
	m.VSplat16(f0, r10)

	// 16-unit (32-byte) SIMD scan loop (SSE2 / NEON).
	e.loop(simdLoop)
	m.Lea(r0, r4, 15)
	m.Op(aluCmp, r0, r9, true)
	m.Jcc(condG, unitLoop)
	m.MovRR(r1, r4)
	m.ShiftImm(shiftLeft, r1, 1, true)
	m.Op(aluAdd, r1, r2, true)
	m.VScan32Eq16(r1, f0, simdHit)
	m.OpImm(aluAdd, r4, 16, true)
	m.Jmp(simdLoop)

	e.loop(simdHit)
	m.LoadIdx16(r0, r2, r4)
	m.Op(aluCmp, r0, r10, false)
	m.Jcc(condE, checkCand)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(simdHit)

	e.loop(unitLoop)
	m.Op(aluCmp, r4, r9, true)
	m.Jcc(condG, miss)
	m.LoadIdx16(r0, r2, r4)
	m.Op(aluCmp, r0, r10, false)
	m.Jcc(condE, checkCand)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(unitLoop)

	m.Bind(checkCand)
	m.OpImm(aluCmp, r6, 1, true)
	m.Jcc(condE, hit)
	m.MovRR(r0, r4)
	m.Op(aluSub, r0, r7, true)
	m.ShiftImm(shiftLeft, r0, 1, true)
	m.Op(aluAdd, r0, r2, true) // r0 = &u16[p]
	m.MovRR(r1, r5)            // r1 = litPtr (*uint16)
	m.MovRR(r3, r6)            // r3 = remaining
	cmpLoop := m.NewLabel()
	e.loop(cmpLoop)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, hit)
	m.LoadU16(r10, r0, 0)
	m.LoadU16(r11, r1, 0)
	m.Op(aluCmp, r10, r11, false)
	m.Jcc(condNE, candMiss)
	m.OpImm(aluAdd, r0, 2, true)
	m.OpImm(aluAdd, r1, 2, true)
	m.OpImm(aluSub, r3, 1, true)
	m.Jmp(cmpLoop)

	// Switch filter offset k to rejecting index j = litLen - remaining.
	m.Bind(candMiss)
	m.Op(aluSub, r4, r7, true) // p
	m.Op(aluSub, r9, r7, true) // last
	m.MovRR(r7, r6)
	m.Op(aluSub, r7, r3, true) // j
	m.OpImm(aluAdd, r4, 1, true)
	m.Op(aluAdd, r4, r7, true) // (p + 1) + j
	m.Op(aluAdd, r9, r7, true) // last + j
	m.Jmp(reBroadcast)

	m.Bind(hit)
	m.MovRR(r0, r4)
	m.Op(aluSub, r0, r7, true)
	m.Load(r3, rRX, e.offRxSaveIdx)
	m.JmpReg(r8)

	m.Bind(miss)
	m.MovImm(r0, ^uint64(0))
	m.Load(r3, rRX, e.offRxSaveIdx)
	m.JmpReg(r8)
}

// emitScanFoldWide emits scanFoldWideSub: ASCII case-insensitive literal search
// over UTF-16 code units (exact mirror of indexFoldUnits).
// Inputs:  r2=u16Ptr, r3=u16Len, r4=from, r5=litPtr (lowercase ASCII),
//
//	r6=litLen (> 0), r7=litRare, r8=return addr.
//
// Output:  r0 = match unit index (>= 0) or -1.
// Preserves rRX, r2, r3, r5, r6, r7, r8 (saves/restores r3 in rx.saveIdx).
func (e *emitter) emitScanFoldWide() {
	m := e.m
	m.Align(16)
	m.Bind(e.scanFoldWideSub)
	miss := m.NewLabel()
	m.Store(rRX, e.offRxSaveIdx, r3)
	m.MovRR(r9, r3)
	m.Op(aluSub, r9, r6, true) // last = u16Len - litLen
	m.Op(aluCmp, r4, r9, true)
	m.Jcc(condG, miss)
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condS, miss)

	m.Op(aluAdd, r4, r7, true) // pos = from + k
	m.Op(aluAdd, r9, r7, true) // endPos = last + k

	reLoad := m.NewLabel()
	simdLoop := m.NewLabel()
	simdHit := m.NewLabel()
	tailLoop := m.NewLabel()
	checkCand := m.NewLabel()
	candMiss := m.NewLabel()
	hit := m.NewLabel()

	m.LoadIdx8(r10, r5, r7) // lo
	m.MovRR(r11, r10)       // up
	notAlpha := m.NewLabel()
	m.Lea(r0, r10, -'a')
	m.OpImm(aluCmp, r0, 'z'-'a', false)
	m.Jcc(condA, notAlpha)
	m.OpImm(aluSub, r11, 32, false)
	m.Bind(notAlpha)
	m.VSplat16(f0, r10)
	m.VSplat16(f1, r11)
	m.Jmp(simdLoop)

	m.Bind(reLoad)
	m.LoadIdx8(r10, r5, r7)
	m.MovRR(r11, r10)
	notAlpha2 := m.NewLabel()
	m.Lea(r0, r10, -'a')
	m.OpImm(aluCmp, r0, 'z'-'a', false)
	m.Jcc(condA, notAlpha2)
	m.OpImm(aluSub, r11, 32, false)
	m.Bind(notAlpha2)

	// 16-unit SIMD scan for lo or up.
	e.loop(simdLoop)
	m.Lea(r0, r4, 15)
	m.Op(aluCmp, r0, r9, true)
	m.Jcc(condG, tailLoop)
	m.MovRR(r1, r4)
	m.ShiftImm(shiftLeft, r1, 1, true)
	m.Op(aluAdd, r1, r2, true)
	m.VScan32Eq16(r1, f0, simdHit)
	m.VScan32Eq16(r1, f1, simdHit)
	m.OpImm(aluAdd, r4, 16, true)
	m.Jmp(simdLoop)

	e.loop(simdHit)
	m.LoadIdx16(r0, r2, r4)
	m.Op(aluCmp, r0, r10, false)
	m.Jcc(condE, checkCand)
	m.Op(aluCmp, r0, r11, false)
	m.Jcc(condE, checkCand)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(simdHit)

	e.loop(tailLoop)
	m.Op(aluCmp, r4, r9, true)
	m.Jcc(condG, miss)
	m.LoadIdx16(r0, r2, r4)
	m.Op(aluCmp, r0, r10, false)
	m.Jcc(condE, checkCand)
	m.Op(aluCmp, r0, r11, false)
	m.Jcc(condE, checkCand)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(tailLoop)

	// Verify fold match over litLen units.
	m.Bind(checkCand)
	m.OpImm(aluCmp, r6, 1, true)
	m.Jcc(condE, hit)
	m.MovRR(r0, r4)
	m.Op(aluSub, r0, r7, true)
	m.ShiftImm(shiftLeft, r0, 1, true)
	m.Op(aluAdd, r0, r2, true) // &u16[p]
	m.MovRR(r1, r5)            // litPtr
	m.MovRR(r3, r6)            // remaining
	cmpLoop := m.NewLabel()
	cmpNext := m.NewLabel()
	e.loop(cmpLoop)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condE, hit)
	m.LoadU16(r10, r0, 0) // c = u16[p+k]
	m.LoadU8(r11, r1, 0)  // l = lit[k]
	m.Op(aluCmp, r10, r11, false)
	m.Jcc(condE, cmpNext)
	m.OpImm(aluSub, r11, 'a', false)
	m.OpImm(aluCmp, r11, 'z'-'a', false)
	m.Jcc(condA, candMiss)
	m.OpImm(aluSub, r10, 'A', false)
	m.Op(aluCmp, r10, r11, false)
	m.Jcc(condNE, candMiss)
	m.Bind(cmpNext)
	m.OpImm(aluAdd, r0, 2, true)
	m.OpImm(aluAdd, r1, 1, true)
	m.OpImm(aluSub, r3, 1, true)
	m.Jmp(cmpLoop)

	m.Bind(candMiss)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(reLoad)

	m.Bind(hit)
	m.MovRR(r0, r4)
	m.Op(aluSub, r0, r7, true)
	m.Load(r3, rRX, e.offRxSaveIdx)
	m.JmpReg(r8)

	m.Bind(miss)
	m.MovImm(r0, ^uint64(0))
	m.Load(r3, rRX, e.offRxSaveIdx)
	m.JmpReg(r8)
}

// emitUTF16UnitToByte emits utf16UnitToByteSub: maps a UTF-16 code-unit index
// in canonical WTF-8 subject bytes to its byte offset, using the cursor
// (rx.curUnit, rx.curByte) or the start, whichever is closer.
// Inputs:  r0=targetUnit, r1=subjBytesPtr, r8=return addr.
// Outputs: r0=byteOff (valid when r1==0), r1=0 (clean) or 1 (split 4-byte pair).
// Clobbers: r0, r1, r2, r3, r4. Preserves: rRX, r5..r11.
func (e *emitter) emitUTF16UnitToByte() {
	m := e.m
	m.Align(16)
	m.Bind(e.utf16UnitToByteSub)
	m.Load(r2, rRX, e.offRxCurUnit)
	m.Load(r3, rRX, e.offRxCurByte)
	back := m.NewLabel()
	m.Op(aluCmp, r0, r2, true)
	m.Jcc(condB, back)
	ready := m.NewLabel()
	m.Jcc(condE, ready)

	// The target is ahead. Only a four-byte character can step past it.
	loop := m.NewLabel()
	done := m.NewLabel()
	multi := m.NewLabel()
	b34 := m.NewLabel()
	b4 := m.NewLabel()
	split := m.NewLabel()

	e.loop(loop)
	m.LoadIdx8(r4, r1, r3)
	m.OpImm(aluCmp, r4, 0x80, false)
	m.Jcc(condAE, multi)
	m.OpImm(aluAdd, r3, 1, true)
	m.OpImm(aluAdd, r2, 1, true)
	m.Op(aluCmp, r2, r0, true)
	m.Jcc(condB, loop)
	m.Jmp(done)

	m.Bind(multi)
	m.OpImm(aluCmp, r4, 0xE0, false)
	m.Jcc(condAE, b34)
	m.OpImm(aluAdd, r3, 2, true)
	m.OpImm(aluAdd, r2, 1, true)
	m.Op(aluCmp, r2, r0, true)
	m.Jcc(condB, loop)
	m.Jmp(done)

	m.Bind(b34)
	m.OpImm(aluCmp, r4, 0xF0, false)
	m.Jcc(condAE, b4)
	m.OpImm(aluAdd, r3, 3, true)
	m.OpImm(aluAdd, r2, 1, true)
	m.Op(aluCmp, r2, r0, true)
	m.Jcc(condB, loop)
	m.Jmp(done)

	m.Bind(b4)
	m.OpImm(aluAdd, r3, 4, true)
	m.OpImm(aluAdd, r2, 2, true)
	m.Op(aluCmp, r2, r0, true)
	m.Jcc(condB, loop)
	m.Jcc(condNE, split)

	m.Bind(done)
	m.Store(rRX, e.offRxCurUnit, r2)
	m.Store(rRX, e.offRxCurByte, r3)
	m.Bind(ready)
	m.MovRR(r0, r3)
	m.MovImm(r1, 0)
	m.JmpReg(r8)

	m.Bind(split)
	// Back up past the 4-byte sequence so the cursor remains on a boundary.
	m.OpImm(aluSub, r3, 4, true)
	m.OpImm(aluSub, r2, 2, true)
	m.Store(rRX, e.offRxCurUnit, r2)
	m.Store(rRX, e.offRxCurByte, r3)
	splitBack := m.NewLabel()
	m.Bind(splitBack)
	m.MovImm(r1, 1)
	m.JmpReg(r8)

	// Each match's end precedes its groups in the offsets to convert.
	// Starting over for each group would rescan the entire prefix once
	// per match. Walk back to the preceding leading byte instead: once
	// for each group of each match, so laid with the hot code, after the
	// jump above, where no path falls into it.
	m.Bind(back)
	m.MovRR(r4, r2)
	m.Op(aluSub, r4, r0, true)
	rewind := m.NewLabel()
	m.Op(aluCmp, r4, r0, true)
	m.Jcc(condA, rewind)
	prev := m.NewLabel()
	head := m.NewLabel()
	e.loop(prev)
	m.OpImm(aluSub, r3, 1, true)
	m.LoadIdx8(r4, r1, r3)
	m.OpImm(aluCmp, r4, 0x80, false)
	m.Jcc(condB, head)
	m.OpImm(aluCmp, r4, 0xC0, false)
	m.Jcc(condB, prev)
	m.OpImm(aluCmp, r4, 0xF0, false)
	m.Jcc(condB, head)
	m.OpImm(aluSub, r2, 1, true)
	m.Bind(head)
	m.OpImm(aluSub, r2, 1, true)
	m.Op(aluCmp, r2, r0, true)
	m.Jcc(condA, prev)
	m.Jcc(condE, done)
	// A split leaves the old cursor on a valid boundary.
	m.Jmp(splitBack)

	m.Bind(rewind)
	m.MovImm(r2, 0)
	m.MovImm(r3, 0)
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condE, done)
	m.Jmp(loop)
}

// emitCountUTF16Units emits countUTF16UnitsSub: counts UTF-16 code units in
// canonical WTF-8 bytes [r1 .. r1+r2).
// Inputs:  r1=ptr, r2=byteLen, r8=return addr.
// Output:  r0=unitCount.
// Clobbers: r0, r1, r2, r3. Preserves: rRX, r4..r11.
func (e *emitter) emitCountUTF16Units() {
	m := e.m
	m.Align(16)
	m.Bind(e.countUTF16UnitsSub)
	m.MovImm(r0, 0)
	loop := m.NewLabel()
	done := m.NewLabel()
	multi := m.NewLabel()
	b34 := m.NewLabel()
	b4 := m.NewLabel()

	e.loop(loop)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condLE, done)
	m.LoadU8(r3, r1, 0)
	m.OpImm(aluCmp, r3, 0x80, false)
	m.Jcc(condAE, multi)
	m.OpImm(aluAdd, r1, 1, true)
	m.OpImm(aluSub, r2, 1, true)
	m.OpImm(aluAdd, r0, 1, true)
	m.Jmp(loop)

	m.Bind(multi)
	m.OpImm(aluCmp, r3, 0xE0, false)
	m.Jcc(condAE, b34)
	m.OpImm(aluAdd, r1, 2, true)
	m.OpImm(aluSub, r2, 2, true)
	m.OpImm(aluAdd, r0, 1, true)
	m.Jmp(loop)

	m.Bind(b34)
	m.OpImm(aluCmp, r3, 0xF0, false)
	m.Jcc(condAE, b4)
	m.OpImm(aluAdd, r1, 3, true)
	m.OpImm(aluSub, r2, 3, true)
	m.OpImm(aluAdd, r0, 1, true)
	m.Jmp(loop)

	m.Bind(b4)
	m.OpImm(aluAdd, r1, 4, true)
	m.OpImm(aluSub, r2, 4, true)
	m.OpImm(aluAdd, r0, 2, true)
	m.Jmp(loop)

	m.Bind(done)
	m.JmpReg(r8)
}

// emitCheckSegUTF16 emits checkSegUTF16Sub: validates one candidate output
// segment for UTF-16 replace, accumulating outBytes (rx.saveOutLen), outUnits
// (rx.outUnits), and outMeta (rx.outMeta), and bailing to e.bail if outBytes
// exceeds maxStringLength or if adjacent segments would join an unpaired high
// surrogate with an unpaired low surrogate.
// Inputs:  r0=segPtr, r1=segBytes, r2=segUnits, r8=return addr.
// Clobbers: r0, r1, r2, r3, r4. Preserves: rRX, r5..r11.
func (e *emitter) emitCheckSegUTF16() {
	m := e.m
	m.Align(16)
	m.Bind(e.checkSegUTF16Sub)
	done := m.NewLabel()
	m.Op(aluTest, r1, r1, true)
	m.Jcc(condE, done)

	// Matching is over. Save (address, length) pairs on its stack for
	// the copy pass. The caller's operands keep both strings alive across
	// a refill, as for the copy from spans. The stack holds no roots.
	// Once the stack fills, leave the copy to the original spans.
	full, recorded := m.NewLabel(), m.NewLabel()
	m.Load(r3, rRX, e.offRxSaveLimit)
	m.OpImm(aluCmp, r3, e.stackLen*8, true)
	m.Jcc(condA, recorded) // Already using the spans (-1).
	m.Jcc(condE, full)
	m.Lea(r4, rRX, e.offRxStack)
	m.Op(aluAdd, r4, r3, true)
	m.Store(r4, 0, r0)
	m.Store(r4, 8, r1)
	m.OpImm(aluAdd, r3, 16, true)
	m.Store(rRX, e.offRxSaveLimit, r3)
	m.Bind(recorded)
	e.rare(func() {
		m.Bind(full)
		m.StoreImm(rRX, e.offRxSaveLimit, -1)
		m.Jmp(recorded)
	})

	// Accumulate outBytes and check <= maxStringLength - 8 (leaving room for
	// FlatUTF8String's 8-byte Units16 header extension when non-ASCII).
	m.Load(r3, rRX, e.offRxSaveOutLen)
	m.Op(aluAdd, r3, r1, true)
	m.MovImm(r4, e.maxStrLen-8)
	m.Op(aluCmp, r3, r4, true)
	m.Jcc(condA, e.bail)
	m.Store(rRX, e.offRxSaveOutLen, r3)

	// Accumulate outUnits.
	m.Load(r3, rRX, e.offRxOutUnits)
	m.Op(aluAdd, r3, r2, true)
	m.Store(rRX, e.offRxOutUnits, r3)

	// Update outMeta.
	m.Load(r3, rRX, e.offRxOutMeta)
	// Fast path: if segBytes == segUnits, segment is pure ASCII (cannot start
	// with low surrogate or end with high surrogate).
	nonASCII := m.NewLabel()
	m.Op(aluCmp, r1, r2, true)
	m.Jcc(condNE, nonASCII)
	m.OpImm(aluOr, r3, outMetaNonEmpty, false)
	m.OpImm(aluAnd, r3, ^int32(outMetaEndsHigh), false)
	m.Store(rRX, e.offRxOutMeta, r3)
	m.JmpReg(r8)

	m.Bind(nonASCII)
	m.OpImm(aluAnd, r3, ^int32(outMetaASCII), false)

	// Compute thisStartsLow in r4 (0 or 1): segBytes >= 3 && b[0]==0xED && (b[1]&0xF0)==0xB0.
	m.MovImm(r4, 0)
	chkStartsDone := m.NewLabel()
	m.OpImm(aluCmp, r1, 3, true)
	m.Jcc(condB, chkStartsDone)
	m.LoadU8(r2, r0, 0)
	m.OpImm(aluCmp, r2, 0xED, false)
	m.Jcc(condNE, chkStartsDone)
	m.LoadU8(r2, r0, 1)
	m.OpImm(aluAnd, r2, 0xF0, false)
	m.OpImm(aluCmp, r2, 0xB0, false)
	m.Jcc(condNE, chkStartsDone)
	m.MovImm(r4, 1)
	m.Bind(chkStartsDone)

	// If prevEndsHigh && thisStartsLow -> lone surrogate merge -> bail before commit!
	noMerge := m.NewLabel()
	m.Op(aluTest, r4, r4, false)
	m.Jcc(condE, noMerge)
	m.OpImm(aluTest, r3, outMetaEndsHigh, false)
	m.Jcc(condNE, e.bail)
	m.Bind(noMerge)

	// If first non-empty segment, record startsLow and mark nonEmpty.
	alreadyNonEmpty := m.NewLabel()
	m.OpImm(aluTest, r3, outMetaNonEmpty, false)
	m.Jcc(condNE, alreadyNonEmpty)
	m.OpImm(aluOr, r3, outMetaNonEmpty, false)
	m.Op(aluTest, r4, r4, false)
	m.Jcc(condE, alreadyNonEmpty)
	m.OpImm(aluOr, r3, outMetaStartsLow, false)
	m.Bind(alreadyNonEmpty)

	// Compute thisEndsHigh: segBytes >= 3 && b[segBytes-3]==0xED && (b[segBytes-2]&0xF0)==0xA0.
	m.OpImm(aluAnd, r3, ^int32(outMetaEndsHigh), false)
	chkEndsDone := m.NewLabel()
	m.OpImm(aluCmp, r1, 3, true)
	m.Jcc(condB, chkEndsDone)
	m.Op(aluAdd, r0, r1, true)
	m.OpImm(aluSub, r0, 3, true)
	m.LoadU8(r2, r0, 0)
	m.OpImm(aluCmp, r2, 0xED, false)
	m.Jcc(condNE, chkEndsDone)
	m.LoadU8(r2, r0, 1)
	m.OpImm(aluAnd, r2, 0xF0, false)
	m.OpImm(aluCmp, r2, 0xA0, false)
	m.Jcc(condNE, chkEndsDone)
	m.OpImm(aluOr, r3, outMetaEndsHigh, false)
	m.Bind(chkEndsDone)

	m.Store(rRX, e.offRxOutMeta, r3)
	m.Bind(done)
	m.JmpReg(r8)
}

// emitUnicodeAdvance emits ECMA-262 AdvanceStringIndex(subj, posReg, unicode)
// and stores the next position into rx.savePos. Clobbers r0..r5, r7, r8.
func (e *emitter) emitUnicodeAdvance(posReg vreg) {
	m := e.m
	if posReg != r5 {
		m.MovRR(r5, posReg) // r5 = pos (preserved by strUnits16PtrSub)
	}
	stepOne := m.NewLabel()
	advDone := m.NewLabel()
	m.Load(r7, rRX, e.offRxSaveFlag)
	m.OpImm(aluTest, r7, flagWide, false)
	m.Jcc(condE, stepOne)
	m.Load(r7, rRX, e.offRxSaveFast)
	m.LoadU32(r7, r7, e.offFastFlags)
	m.OpImm(aluTest, r7, e.flagUnicode, false)
	m.Jcc(condE, stepOne)
	m.Load(r0, rRX, e.offRxSaveSubj)
	retAdvU16 := m.NewLabel()
	m.LeaLabel(r8, retAdvU16)
	m.Jmp(e.strUnits16PtrSub)
	m.Bind(retAdvU16)
	m.LoadU32(r4, r1, e.offStrHdrLength)
	m.Lea(r3, r5, 1) // pos + 1
	m.Op(aluCmp, r3, r4, true)
	m.Jcc(condAE, stepOne)  // pos + 1 >= subjLen -> +1
	m.LoadIdx16(r4, r0, r5) // u16[pos]
	m.OpImm(aluAnd, r4, 0xFC00, false)
	m.OpImm(aluCmp, r4, 0xD800, false)
	m.Jcc(condNE, stepOne)
	m.LoadIdx16(r4, r0, r3) // u16[pos+1]
	m.OpImm(aluAnd, r4, 0xFC00, false)
	m.OpImm(aluCmp, r4, 0xDC00, false)
	m.Jcc(condNE, stepOne)
	m.OpImm(aluAdd, r5, 2, true)
	m.Jmp(advDone)
	m.Bind(stepOne)
	m.OpImm(aluAdd, r5, 1, true)
	m.Bind(advDone)
	m.Store(rRX, e.offRxSavePos, r5)
}

// emitWideMatchStep emits one UTF-16 match attempt at position r11 (= [rRX + cfg.posOff])
// over flat UTF-16 subject code units (r2=subj.aux, r3=subj.length), storing
// captures (in UTF-16 code units) into r0 (= rx.saveCaps), using fast descriptor
// r10 (= rx.saveFast).
func (e *emitter) emitWideMatchStep(cfg wideMatchCfg) {
	m := e.m
	m.LoadU32(r9, r10, e.offFastFlags)
	m.LoadU8(r1, r10, e.offFastKind)

	// Case 1: NativeKindClassASCII with ClassASCIIOnly == 1 (non-unicode ASCII class).
	notClass := m.NewLabel()
	m.OpImm(aluCmp, r1, e.kindClassA, false)
	m.Jcc(condNE, notClass)
	m.LoadU8(r4, r10, e.offFastClsASCII)
	m.Op(aluTest, r4, r4, false)
	m.Jcc(condE, notClass)

	m.MovRR(r4, r3) // end = u16Len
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
	m.LoadIdx16(r1, r2, r7) // u = u16[i] (r1 = RCX for ShiftReg)
	m.OpImm(aluCmp, r1, 128, false)
	m.Jcc(condAE, clsNext)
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
	runWideCode := m.NewLabel()
	if cfg.allowSticky {
		m.OpImm(aluTest, r9, e.flagSticky, false)
		m.Jcc(condNE, runWideCode)
	}

	// Helper to preserve rx.saveIdx into rx.saveStart when cfg.preserveIdx is set.
	saveIdx := func() {
		if cfg.preserveIdx {
			m.Load(r4, rRX, e.offRxSaveIdx)
			m.Store(rRX, e.offRxSaveStt, r4)
		}
	}
	restoreIdx := func() {
		if cfg.preserveIdx {
			m.Load(r4, rRX, e.offRxSaveStt)
			m.Store(rRX, e.offRxSaveIdx, r4)
		}
	}

	// Case 2: NativeKindLitASCII over []uint16.
	notLitA := m.NewLabel()
	m.OpImm(aluCmp, r1, e.kindLitASCII, false)
	m.Jcc(condNE, notLitA)
	m.Load(r6, r10, e.offFastLitLen)
	litANonEmpty := m.NewLabel()
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condNE, litANonEmpty)
	m.Store(r0, 0, r11)
	m.Store(r0, 8, r11)
	m.Jmp(cfg.hit)
	m.Bind(litANonEmpty)
	saveIdx()
	m.MovRR(r4, r11)
	m.Load(r5, r10, e.offFastLitPtr)
	m.LoadU32(r7, r10, e.offFastLitRare)
	litARet := m.NewLabel()
	m.LeaLabel(r8, litARet)
	m.Jmp(e.scanLitWideSub)
	m.Bind(litARet)
	restoreIdx()
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, cfg.miss)
	m.Load(r1, rRX, e.offRxSaveCaps)
	m.Store(r1, 0, r0)
	m.Op(aluAdd, r0, r6, true)
	m.Store(r1, 8, r0)
	m.Jmp(cfg.hit)

	// Case 3: NativeKindLitNonASCII over []uint16.
	m.Bind(notLitA)
	notLitW := m.NewLabel()
	m.OpImm(aluCmp, r1, e.kindLitNonA, false)
	m.Jcc(condNE, notLitW)
	m.Load(r6, r10, e.offFastLitLen)
	litWNonEmpty := m.NewLabel()
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condNE, litWNonEmpty)
	m.Store(r0, 0, r11)
	m.Store(r0, 8, r11)
	m.Jmp(cfg.hit)
	m.Bind(litWNonEmpty)
	saveIdx()
	m.MovRR(r4, r11)
	m.Load(r5, r10, e.offFastLitPtr)
	m.LoadU32(r7, r10, e.offFastLitRare)
	litWRet := m.NewLabel()
	m.LeaLabel(r8, litWRet)
	m.Jmp(e.scanLitUnitsSub)
	m.Bind(litWRet)
	restoreIdx()
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, cfg.miss)
	m.Load(r1, rRX, e.offRxSaveCaps)
	m.Store(r1, 0, r0)
	m.Op(aluAdd, r0, r6, true)
	m.Store(r1, 8, r0)
	m.Jmp(cfg.hit)

	// Case 4: NativeKindFoldASCII over []uint16.
	m.Bind(notLitW)
	m.OpImm(aluCmp, r1, e.kindFoldA, false)
	m.Jcc(condNE, runWideCode)
	saveIdx()
	m.MovRR(r4, r11)
	m.Load(r5, r10, e.offFastLitPtr)
	m.Load(r6, r10, e.offFastLitLen)
	m.LoadU32(r7, r10, e.offFastLitRare)
	foldWRet := m.NewLabel()
	m.LeaLabel(r8, foldWRet)
	m.Jmp(e.scanFoldWideSub)
	m.Bind(foldWRet)
	restoreIdx()
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, cfg.miss)
	m.Load(r1, rRX, e.offRxSaveCaps)
	m.Store(r1, 0, r0)
	m.Op(aluAdd, r0, r6, true)
	m.Store(r1, 8, r0)
	m.Jmp(cfg.hit)

	// Case 5: Compiled UTF-16 pattern native code (WideCode).
	m.Bind(runWideCode)
	m.MovImm(r4, 0) // effSticky
	if cfg.allowSticky {
		wNotSt := m.NewLabel()
		m.OpImm(aluTest, r9, e.flagSticky, false)
		m.Jcc(condE, wNotSt)
		m.MovImm(r4, 1)
		m.Bind(wNotSt)
	}
	wNotAnch := m.NewLabel()
	m.LoadU8(r5, r10, e.offFastAnchored)
	m.Op(aluTest, r5, r5, false)
	m.Jcc(condE, wNotAnch)
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condNE, cfg.miss)
	m.MovImm(r4, 1)
	m.Bind(wNotAnch)

	// Required literal BEFORE WideCode == 0 check: absent required literal
	// misses natively even before native code is placed.
	m.Store(rRX, e.offNCSticky, r4)
	m.StoreImm(rRX, e.offNCLitAt, 0)
	wReqDone := m.NewLabel()
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condNE, wReqDone)
	m.LoadU8(r7, r10, e.offFastHasReq)
	m.Op(aluTest, r7, r7, false)
	m.Jcc(condE, wReqDone)

	saveIdx()
	m.LoadS32(r4, r10, e.offFastReqMin)
	m.Op(aluAdd, r4, r11, true) // from = start + minOff
	m.Load(r5, r10, e.offFastReqPtr)
	m.Load(r6, r10, e.offFastReqLen)
	wReqIsUnits := m.NewLabel()
	wReqRet := m.NewLabel()
	m.OpImm(aluCmp, r7, 2, false)
	m.Jcc(condE, wReqIsUnits)
	m.LoadU32(r7, r10, e.offFastReqRare)
	m.LeaLabel(r8, wReqRet)
	m.Jmp(e.scanLitWideSub)
	m.Bind(wReqIsUnits)
	m.LoadU32(r7, r10, e.offFastReqRare)
	m.LeaLabel(r8, wReqRet)
	m.Jmp(e.scanLitUnitsSub)
	m.Bind(wReqRet)
	restoreIdx()
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, cfg.miss)
	m.ShiftImm(shiftLeft, r0, 1, true) // ctx.litAt is in bytes (unit << 1)
	m.Store(rRX, e.offNCLitAt, r0)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r11, rRX, cfg.posOff)
	m.Load(r0, rRX, e.offRxSaveCaps)
	m.Bind(wReqDone)

	m.Load(r5, r10, e.offFastWideC)
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condE, e.bail)
	m.LoadU32(r6, r10, e.offFastWideMP)
	m.OpImm(aluCmp, r6, e.stackLen-16, false)
	m.Jcc(condA, e.bail)

	m.Store(rRX, e.offNCSubj, r2)
	m.MovRR(r7, r3)
	m.ShiftImm(shiftLeft, r7, 1, true) // byte len = 2 * u16Len
	m.Op(aluAdd, r7, r2, true)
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
	m.ShiftImm(shiftLeft, r11, 1, true) // cur = start << 1 (bytes)
	m.Store(rRX, e.offNCCur, r11)
	e.emitPollStep()
	m.StoreImm(rRX, e.offNCResume, 0)
	afterWide := m.NewLabel()
	m.LeaLabel(r7, afterWide)
	m.Store(rRX, e.offNCRetAddr, r7)
	m.JmpReg(r5)

	m.Bind(afterWide)
	m.Load(r0, rRX, e.offNCStatus)
	m.OpImm(aluCmp, r0, e.nativeMatched, false)
	m.Jcc(condE, cfg.hit)
	m.OpImm(aluCmp, r0, e.nativeFailed, false)
	m.Jcc(condE, cfg.miss)
	m.OpImm(aluCmp, r0, e.nativeLit, false)
	m.Jcc(condNE, e.bail)

	// nativeLit: find next ReqLit from (ctx.cur >> 1) + ReqLitMinOff and resume.
	saveIdx()
	m.Load(r0, rRX, e.offRxSaveSubj)
	retWideLitU16 := m.NewLabel()
	m.LeaLabel(r8, retWideLitU16)
	m.Jmp(e.strUnits16PtrSub)
	m.Bind(retWideLitU16)
	m.MovRR(r2, r0)
	m.LoadU32(r3, r1, e.offStrHdrLength)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r4, rRX, e.offNCCur)
	m.ShiftImm(shiftRight, r4, 1, true) // curUnit = ctx.cur >> 1
	m.LoadS32(r1, r10, e.offFastReqMin)
	m.Op(aluAdd, r4, r1, true)
	m.Load(r5, r10, e.offFastReqPtr)
	m.Load(r6, r10, e.offFastReqLen)
	m.LoadU8(r1, r10, e.offFastHasReq)
	wNextUnits := m.NewLabel()
	wNextRet := m.NewLabel()
	m.OpImm(aluCmp, r1, 2, false)
	m.Jcc(condE, wNextUnits)
	m.LoadU32(r7, r10, e.offFastReqRare)
	m.LeaLabel(r8, wNextRet)
	m.Jmp(e.scanLitWideSub)
	m.Bind(wNextUnits)
	m.LoadU32(r7, r10, e.offFastReqRare)
	m.LeaLabel(r8, wNextRet)
	m.Jmp(e.scanLitUnitsSub)
	m.Bind(wNextRet)
	restoreIdx()
	m.Op(aluTest, r0, r0, true)
	m.Jcc(condS, cfg.miss)
	m.ShiftImm(shiftLeft, r0, 1, true)
	m.Store(rRX, e.offNCLitAt, r0)
	m.Load(r10, rRX, e.offRxSaveFast)
	m.Load(r5, r10, e.offFastWideC)
	m.JmpReg(r5)
}

// emitFillUTF16Slice allocates a flat ASCII or WTF-8 engine-heap string (or
// falls back to jitRxRefillUTF16Slice on a split 4-byte pair) and stores
// TagString | sRef into arr.Elems[i] for UTF-16 slice [r4=lo, r5=hi) at index
// r6 (= rx.saveIdx). Always jumps to nextLabel.
func (e *emitter) emitFillUTF16Slice(nextLabel label) {
	m := e.m
	m.Store(rRX, e.offRxSliceLo, r4)
	m.Store(rRX, e.offRxSliceHi, r5)

	m.Load(r0, rRX, e.offRxSaveSubj)
	retBytesLo := m.NewLabel()
	m.LeaLabel(r8, retBytesLo)
	m.Jmp(e.strBytesPtrSub)
	m.Bind(retBytesLo)
	m.MovRR(r1, r0) // subjBytesPtr
	m.MovRR(r7, r0) // keep subjBytesPtr in r7 (preserved by utf16UnitToByteSub)

	splitSlice := m.NewLabel()
	m.Load(r0, rRX, e.offRxSliceLo) // target = lo
	retLo := m.NewLabel()
	m.LeaLabel(r8, retLo)
	m.Jmp(e.utf16UnitToByteSub)
	m.Bind(retLo)
	m.Op(aluTest, r1, r1, false)
	m.Jcc(condNE, splitSlice)
	m.MovRR(r5, r0) // r5 = fromB (preserved by utf16UnitToByteSub)

	m.MovRR(r1, r7)                 // subjBytesPtr
	m.Load(r0, rRX, e.offRxSliceHi) // target = hi
	retHi := m.NewLabel()
	m.LeaLabel(r8, retHi)
	m.Jmp(e.utf16UnitToByteSub)
	m.Bind(retHi)
	m.Op(aluTest, r1, r1, false)
	m.Jcc(condNE, splitSlice)
	// Now r5 = fromB, r0 = toB, r7 = subjBytesPtr.
	m.MovRR(r11, r0)
	m.Op(aluSub, r11, r5, true) // r11 = byteLen = toB - fromB
	m.Load(r4, rRX, e.offRxSliceHi)
	m.Load(r2, rRX, e.offRxSliceLo)
	m.Op(aluSub, r4, r2, true) // r4 = unitLen = hi - lo

	// ASCII vs UTF-8 substring: check maxStringLength - 8 BEFORE overwriting
	// sliceLo/sliceHi so splitSlice (jitRxRefillUTF16Slice) still sees unit bounds.
	sliceNonASCII := m.NewLabel()
	m.Op(aluCmp, r11, r4, true)
	m.Jcc(condNE, sliceNonASCII)

	// Pure ASCII substring of a UTF-16 subject (byteLen == unitLen <= maxStringLength):
	m.Store(rRX, e.offRxSliceLo, r5) // fromB
	m.Store(rRX, e.offRxSliceHi, r11)
	m.MovRR(r0, r11)
	retAllocU16A := m.NewLabel()
	m.LeaLabel(r8, retAllocU16A)
	m.Jmp(e.allocStrSub)
	m.Bind(retAllocU16A)
	m.MovRR(r9, r0)            // r9 = sRef
	e.emitRefToPtr(r5, r9, r1) // r5 = sPtr
	m.Load(r6, rRX, e.offRxSliceHi)
	m.Store32(r5, e.offStrHdrLength, r6)
	m.Store32(r5, e.offStrHdrByteLen, r6)
	m.Load(r0, rRX, e.offRxSaveSubj)
	retSubjBytesA := m.NewLabel()
	m.LeaLabel(r8, retSubjBytesA)
	m.Jmp(e.strBytesPtrSub)
	m.Bind(retSubjBytesA)
	m.Load(r1, rRX, e.offRxSliceLo)
	m.Op(aluAdd, r1, r0, true)
	m.Lea(r0, r5, e.heapStringHdrSize)
	m.MovRR(r2, r6)
	retCopyU16A := m.NewLabel()
	m.LeaLabel(r8, retCopyU16A)
	m.Jmp(e.copyBytesSub)
	m.Bind(retCopyU16A)
	storeElem := m.NewLabel()
	m.Jmp(storeElem)

	// Non-ASCII WTF-8 substring: allocate FlatUTF8String (needRoom = byteLen + 8).
	m.Bind(sliceNonASCII)
	m.MovImm(r2, e.maxStrLen-8)
	m.Op(aluCmp, r11, r2, true)
	m.Jcc(condA, splitSlice)

	// Compute aux16 flags (StrFlagStartsLow | StrFlagEndsHigh) into r6 while
	// r5 = fromB, r0 = toB, r7 = subjBytesPtr, r11 = byteLen.
	m.MovImm(r6, 0)
	flagsDone := m.NewLabel()
	m.OpImm(aluCmp, r11, 3, true)
	m.Jcc(condB, flagsDone)
	noSL := m.NewLabel()
	m.LoadIdx8(r2, r7, r5)
	m.OpImm(aluCmp, r2, 0xED, false)
	m.Jcc(condNE, noSL)
	m.Lea(r3, r5, 1)
	m.LoadIdx8(r2, r7, r3)
	m.OpImm(aluAnd, r2, 0xF0, false)
	m.OpImm(aluCmp, r2, 0xB0, false)
	m.Jcc(condNE, noSL)
	m.OpImm(aluOr, r6, e.strFlagStartsLow, false)
	m.Bind(noSL)
	m.Lea(r3, r0, -3)
	m.LoadIdx8(r2, r7, r3)
	m.OpImm(aluCmp, r2, 0xED, false)
	m.Jcc(condNE, flagsDone)
	m.Lea(r3, r0, -2)
	m.LoadIdx8(r2, r7, r3)
	m.OpImm(aluAnd, r2, 0xF0, false)
	m.OpImm(aluCmp, r2, 0xA0, false)
	m.Jcc(condNE, flagsDone)
	m.OpImm(aluOr, r6, e.strFlagEndsHigh, false)

	m.Bind(flagsDone)
	m.Store(rRX, e.offRxPollRegs+24, r6) // save aux16
	m.Store(rRX, e.offRxPollRegs+32, r4) // save unitLen
	m.Store(rRX, e.offRxSliceLo, r5)     // save fromB
	m.Store(rRX, e.offRxSliceHi, r11)    // save byteLen
	m.Lea(r0, r11, 8)                    // needRoom = byteLen + 8
	retAllocU16W := m.NewLabel()
	m.LeaLabel(r8, retAllocU16W)
	m.Jmp(e.allocStrSub)
	m.Bind(retAllocU16W)
	m.MovRR(r9, r0)            // r9 = sRef
	e.emitRefToPtr(r5, r9, r1) // r5 = sPtr
	m.MovImm(r2, uint64(e.heapKindFlatUTF8))
	m.Store8(r5, e.offHdrKind, r2)
	m.Load(r2, rRX, e.offRxPollRegs+24)
	m.Store16(r5, e.offHdrAux16, r2)
	m.Load(r2, rRX, e.offRxPollRegs+32)
	m.Store32(r5, e.offStrHdrLength, r2)
	m.Load(r6, rRX, e.offRxSliceHi)
	m.Store32(r5, e.offStrHdrByteLen, r6)
	m.StoreImm(r5, e.heapStringHdrSize, 0) // Units16 = RefNull, pad = 0
	m.Load(r0, rRX, e.offRxSaveSubj)
	retSubjBytesW := m.NewLabel()
	m.LeaLabel(r8, retSubjBytesW)
	m.Jmp(e.strBytesPtrSub)
	m.Bind(retSubjBytesW)
	m.Load(r1, rRX, e.offRxSliceLo)
	m.Op(aluAdd, r1, r0, true)
	m.Lea(r0, r5, e.heapFlatUTF8Off)
	m.MovRR(r2, r6)
	retCopyU16W := m.NewLabel()
	m.LeaLabel(r8, retCopyU16W)
	m.Jmp(e.copyBytesSub)
	m.Bind(retCopyU16W)

	// Store TagString | r9 into arr.Elems[i] and run element barrier.
	m.Bind(storeElem)
	m.Load(r6, rRX, e.offRxSaveIdx)
	m.Load(r8, rRX, e.offRxSaveArr)
	e.emitRefToPtr(r8, r8, r0)
	m.LoadU32(r4, r8, e.offArrHdrElems)
	e.emitRefToPtr(r8, r4, r0)
	m.Lea(r10, r8, -e.heapValArrayHdr)
	m.MovRR(r3, r6)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Op(aluAdd, r8, r3, true)
	m.MovImm(r0, e.stringBits)
	m.Op(aluOr, r9, r0, true)
	m.Store(r8, 0, r9)
	m.OpImm(aluSub, r4, e.heapValArrayHdr>>3, false)
	e.emitElemBarrier(r4, r10, r6)
	m.Jmp(nextLabel)

	e.rare(func() {
		// Rare split inside a 4-byte supplementary code point: build lone-surrogate
		// String via jitRxRefillUTF16Slice(rx.sliceLo, rx.sliceHi) -> rx.saveOut.
		m.Bind(splitSlice)
		m.MovImm(r1, uint64(e.refillUTF16Slice))
		afterSplitSlice := m.NewLabel()
		m.LeaLabel(r0, afterSplitSlice)
		m.Load(r9, rRX, e.offRxRefill)
		m.JmpReg(r9)
		m.Bind(afterSplitSlice)
		m.LoadU32(r9, rRX, e.offRxSaveOut)
		m.MovImm(r1, 0)
		m.Store32(rRX, e.offRxSaveOut, r1)
		m.Jmp(storeElem)
	})
}

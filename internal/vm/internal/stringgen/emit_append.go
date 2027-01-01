package stringgen

import "github.com/go-quickjs/go-quickjs/internal/heap"

// emitRoutineAppend emits RoutineAppend for abi.GoStubAppend.
// On the 8-byte NaN-boxed engine heap, loop string builders are KindExternString
// (flat) or KindConsString (rope with KindExternString Right tail) marked with
// StrFlagBuilding|StrFlagTailed in Aux16 and carrying their Go []byte capacity
// in Aux32. RoutineAppend appends String and exact int32 operands directly into
// the tail's backing buffer in place without allocations or Go write barriers,
// bailing to jitAppendGo only to start a new builder or grow a full buffer.
// Entry: rS=ctx, r1=st (*abi.GoCallState), r0=back.
func (e *emitter) emitRoutineAppend() {
	m := e.m
	const builderMask = int32(heap.StrFlagBuilding | heap.StrFlagTailed)
	const keepFlags = int32(heap.StrFlagStartsLow | heap.StrFlagBuilding | heap.StrFlagTailed)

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

	// Left operand must be a String.
	m.Load(r4, rS, e.offCtxGoArgs+e.offGoArgNum)
	e.emitUnboxString(r4, r4, r3, e.bailAppendEarly) // r4 = sRef

	// Right operand: String or exact int32.
	m.Load(r7, rS, e.offCtxGoArgs+16+e.offGoArgNum)
	appendInt32 := m.NewLabel()
	m.MovRR(r5, r7)
	m.MovImm(r3, e.stringBits)
	m.Op(aluXor, r5, r3, true)
	m.MovRR(r3, r5)
	m.ShiftImm(shiftRight, r3, 32, true)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, appendInt32)

	// --- String operand: r4 = sRef, r5 = xRef ---
	m.Load(r6, rS, e.offCtxCageBase)
	e.emitDerefRef(r8, r4, r6) // r8 = sPtr
	e.emitDerefRef(r9, r5, r6) // r9 = xPtr

	// Empty x -> return s directly (zero allocations, no appended++).
	xNonEmpty := m.NewLabel()
	m.LoadU32(r10, r9, e.offStrLength)
	m.Op(aluTest, r10, r10, false)
	m.Jcc(condNE, xNonEmpty)
	m.Load(r3, r1, e.offStKeep)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Load(r6, rS, e.offCtxStack)
	m.Op(aluAdd, r3, r6, true)
	m.Load(r4, rS, e.offCtxGoArgs+e.offGoArgNum) // tagged Value of s
	m.Store(r3, 0, r4)
	m.StoreImm(rS, e.offCtxGoStatus, 0)
	m.JmpReg(r0)
	m.Bind(xNonEmpty)

	// Length limit check: s.length + x.length <= maxStringLength - 64.
	m.LoadU32(r11, r8, e.offStrLength)
	m.MovRR(r3, r11)
	m.Op(aluAdd, r3, r10, true)
	m.MovImm(r4, e.maxStringLength-64)
	m.Op(aluCmp, r3, r4, true)
	m.Jcc(condA, e.bailAppendEarly)

	// Empty s and non-building x -> return x directly (no builder, no appended++).
	sNonEmpty := m.NewLabel()
	m.Op(aluTest, r11, r11, false)
	m.Jcc(condNE, sNonEmpty)
	m.LoadU16(r3, r9, e.offStrAux16)
	m.OpImm(aluTest, r3, int32(heap.StrFlagBuilding), false)
	m.Jcc(condNE, e.bailAppendEarly)
	m.Load(r3, r1, e.offStKeep)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Load(r6, rS, e.offCtxStack)
	m.Op(aluAdd, r3, r6, true)
	m.Store(r3, 0, r7) // tagged Value of x
	m.StoreImm(rS, e.offCtxGoStatus, 0)
	m.JmpReg(r0)
	m.Bind(sNonEmpty)

	// s must be a live loop builder (StrFlagBuilding | StrFlagTailed);
	// otherwise bail to Go to start a builder.
	m.LoadU16(r3, r8, e.offStrAux16)
	m.OpImm(aluAnd, r3, builderMask, false)
	m.OpImm(aluCmp, r3, builderMask, false)
	m.Jcc(condNE, e.bailAppendEarly)

	// Resolve tail tPtr into r10: s itself (flat KindExternString) or
	// s.Right (rope KindConsString whose Right is KindExternString).
	appNotFlat := m.NewLabel()
	appHaveTail := m.NewLabel()
	m.LoadU8(r3, r8, e.offStrKind)
	m.OpImm(aluCmp, r3, int32(heap.KindExternString), false)
	m.Jcc(condNE, appNotFlat)
	m.MovRR(r10, r8)
	m.Jmp(appHaveTail)

	m.Bind(appNotFlat)
	m.OpImm(aluCmp, r3, int32(heap.KindConsString), false)
	m.Jcc(condNE, e.bailAppendEarly)
	m.LoadU32(r10, r8, e.offConsRight)
	e.emitDerefRef(r10, r10, r6)
	m.LoadU8(r3, r10, e.offStrKind)
	m.OpImm(aluCmp, r3, int32(heap.KindExternString), false)
	m.Jcc(condNE, e.bailAppendEarly)

	m.Bind(appHaveTail)
	// Capacity check: t.ByteLen + x.ByteLen <= t.Aux32 (buffer cap).
	m.LoadU32(r3, r10, e.offStrByteLen)
	m.LoadU32(r4, r9, e.offStrByteLen)
	m.Op(aluAdd, r3, r4, true)
	m.LoadU32(r11, r10, e.offStrAux32)
	m.Op(aluCmp, r3, r11, true)
	m.Jcc(condA, e.bailAppendEarly)

	// Fast path: flat ASCII operand onto an ASCII tail meets no surrogate,
	// needs no Aux16 update, and needs no scratch switch or subroutine calls.
	appGeneral := m.NewLabel()
	m.LoadU8(r3, r9, e.offStrKind)
	m.OpImm(aluCmp, r3, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condNE, appGeneral)
	m.LoadU16(r3, r10, e.offStrAux16)
	m.OpImm(aluTest, r3, int32(heap.StrFlagASCII), false)
	m.Jcc(condE, appGeneral)

	// Inline copy xBytes (r11 = r7 = x.ByteLen >= 1) from r5 (xPtr+16) into
	// r4 (t.DataPtr + t.ByteLen). Preserves rS, r0, r1, r2, r8, r9, r10, r11.
	m.LoadU32(r11, r9, e.offStrByteLen)
	m.MovRR(r7, r11)
	m.Lea(r5, r9, heap.StringHdrSize)
	m.Load(r4, r10, e.offExternData)
	m.LoadU32(r3, r10, e.offStrByteLen)
	m.Op(aluAdd, r4, r3, true)
	appAsciiMulti := m.NewLabel()
	appAsciiCopied := m.NewLabel()
	m.OpImm(aluCmp, r7, 1, true)
	m.Jcc(condNE, appAsciiMulti)
	m.LoadU8(r3, r5, 0)
	m.Store8(r4, 0, r3)
	m.Jmp(appAsciiCopied)

	m.Bind(appAsciiMulti)
	appLt8 := m.NewLabel()
	appLt4 := m.NewLabel()
	m.OpImm(aluCmp, r7, 8, true)
	m.Jcc(condB, appLt8)
	appLp8 := m.NewLabel()
	appTl8 := m.NewLabel()
	m.Bind(appLp8)
	m.OpImm(aluCmp, r7, 8, true)
	m.Jcc(condBE, appTl8)
	m.Load(r3, r5, 0)
	m.Store(r4, 0, r3)
	m.OpImm(aluAdd, r4, 8, true)
	m.OpImm(aluAdd, r5, 8, true)
	m.OpImm(aluSub, r7, 8, true)
	m.Jmp(appLp8)
	m.Bind(appTl8)
	m.Op(aluAdd, r5, r7, true)
	m.Op(aluAdd, r4, r7, true)
	m.Load(r3, r5, -8)
	m.Store(r4, -8, r3)
	m.Jmp(appAsciiCopied)

	m.Bind(appLt8)
	m.OpImm(aluCmp, r7, 4, true)
	m.Jcc(condB, appLt4)
	m.LoadU32(r3, r5, 0)
	m.Store32(r4, 0, r3)
	m.Op(aluAdd, r5, r7, true)
	m.Op(aluAdd, r4, r7, true)
	m.LoadU32(r3, r5, -4)
	m.Store32(r4, -4, r3)
	m.Jmp(appAsciiCopied)

	m.Bind(appLt4)
	// r7 is 2 or 3.
	m.LoadU16(r3, r5, 0)
	m.Store16(r4, 0, r3)
	m.Op(aluAdd, r5, r7, true)
	m.Op(aluAdd, r4, r7, true)
	m.LoadU16(r3, r5, -2)
	m.Store16(r4, -2, r3)

	m.Bind(appAsciiCopied)
	// Update t.ByteLen and t.Length (and s if rope builder).
	m.LoadU32(r3, r10, e.offStrByteLen)
	m.Op(aluAdd, r3, r11, false)
	m.Store32(r10, e.offStrByteLen, r3)
	m.LoadU32(r3, r10, e.offStrLength)
	m.Op(aluAdd, r3, r11, false)
	m.Store32(r10, e.offStrLength, r3)
	appAsciiDone := m.NewLabel()
	m.Op(aluCmp, r8, r10, true)
	m.Jcc(condE, appAsciiDone)
	m.LoadU32(r3, r8, e.offStrByteLen)
	m.Op(aluAdd, r3, r11, false)
	m.Store32(r8, e.offStrByteLen, r3)
	m.LoadU32(r3, r8, e.offStrLength)
	m.Op(aluAdd, r3, r11, false)
	m.Store32(r8, e.offStrLength, r3)
	m.Bind(appAsciiDone)

	// Increment r.jit.appended, write tagged s to ctx.KeepWord(st.Keep), return directly.
	m.Load(r3, r2, e.offRtJIT)
	m.Load(r4, r3, e.offJitAppended)
	m.OpImm(aluAdd, r4, 1, true)
	m.Store(r3, e.offJitAppended, r4)
	m.Load(r3, r1, e.offStKeep)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Load(r4, rS, e.offCtxStack)
	m.Op(aluAdd, r3, r4, true)
	m.Load(r4, rS, e.offCtxGoArgs+e.offGoArgNum) // tagged Value of s
	m.Store(r3, 0, r4)
	m.StoreImm(rS, e.offCtxGoStatus, 0)
	m.JmpReg(r0)

	// General String operand path (non-ASCII or non-FlatASCIIString: UTF-8, Slice, Extern).
	m.Bind(appGeneral)
	// Surrogate join check: !(t.endsHigh && x.startsLow).
	appNoSurr := m.NewLabel()
	m.LoadU16(r3, r10, e.offStrAux16)
	m.OpImm(aluTest, r3, int32(heap.StrFlagEndsHigh), false)
	m.Jcc(condE, appNoSurr)
	m.LoadU16(r3, r9, e.offStrAux16)
	m.OpImm(aluTest, r3, int32(heap.StrFlagStartsLow), false)
	m.Jcc(condNE, e.bailAppendEarly)
	m.Bind(appNoSurr)

	// Switch rS to *jitStringScratch and save ctx/st/back.
	// r8=sPtr, r9=xPtr, r10=tPtr, r6=cageBase.
	m.Load(r3, r2, e.offRtJIT)
	m.Load(r3, r3, e.offJitStr)
	m.Store(r3, e.offSsSaveCtx, rS)
	m.Store(r3, e.offSsSaveSt, r1)
	m.Store(r3, e.offSsSaveBack, r0)
	m.MovRR(rS, r3)

	// Resolve x's byte pointer via strDataSub (preserves r7, r9, r10, r11, rS).
	// Save sPtr in r7; r2 = cageBase, r3 = xPtr.
	m.MovRR(r7, r8)
	m.MovRR(r2, r6)
	m.MovRR(r3, r9)
	appXData := m.NewLabel()
	m.LeaLabel(r8, appXData)
	m.Jmp(e.strDataSub)
	m.Bind(appXData)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.bailAppend)
	// r5 = xData, r7 = sPtr, r9 = xPtr, r10 = tPtr.

	// Copy x's bytes into t.DataPtr + t.ByteLen via copyBytesSub (preserves r7, r9, r10, rS).
	m.Load(r4, r10, e.offExternData)
	m.LoadU32(r2, r10, e.offStrByteLen)
	m.Op(aluAdd, r4, r2, true)
	m.LoadU32(r6, r9, e.offStrByteLen)
	appCopyX := m.NewLabel()
	m.LeaLabel(r8, appCopyX)
	m.Jmp(e.copyBytesSub)
	m.Bind(appCopyX)

	// Update t.ByteLen, t.Length, and t.Aux16.
	m.LoadU32(r0, r9, e.offStrByteLen)
	m.LoadU32(r1, r9, e.offStrLength)
	m.LoadU16(r2, r9, e.offStrAux16)

	m.LoadU32(r3, r10, e.offStrByteLen)
	m.Op(aluAdd, r3, r0, false)
	m.Store32(r10, e.offStrByteLen, r3)

	m.LoadU32(r3, r10, e.offStrLength)
	m.Op(aluAdd, r3, r1, false)
	m.Store32(r10, e.offStrLength, r3)

	m.LoadU16(r3, r10, e.offStrAux16)
	m.MovRR(r4, r3)
	m.OpImm(aluAnd, r4, keepFlags, false)
	m.Op(aluAnd, r3, r2, false)
	m.OpImm(aluAnd, r3, flagASCII, false)
	m.Op(aluOr, r4, r3, false)
	m.MovRR(r3, r2)
	m.OpImm(aluAnd, r3, flagEndsHigh, false)
	m.Op(aluOr, r4, r3, false)
	m.Store16(r10, e.offStrAux16, r4)

	// If rope builder (sPtr != tPtr), update s.ByteLen, s.Length, and s.Aux16.
	appFlatDone := m.NewLabel()
	m.Op(aluCmp, r7, r10, true)
	m.Jcc(condE, appFlatDone)

	m.LoadU32(r3, r7, e.offStrByteLen)
	m.Op(aluAdd, r3, r0, false)
	m.Store32(r7, e.offStrByteLen, r3)

	m.LoadU32(r3, r7, e.offStrLength)
	m.Op(aluAdd, r3, r1, false)
	m.Store32(r7, e.offStrLength, r3)

	m.LoadU16(r3, r7, e.offStrAux16)
	m.MovRR(r4, r3)
	m.OpImm(aluAnd, r4, keepFlags, false)
	m.Op(aluAnd, r3, r2, false)
	m.OpImm(aluAnd, r3, flagASCII, false)
	m.Op(aluOr, r4, r3, false)
	m.MovRR(r3, r2)
	m.OpImm(aluAnd, r3, flagEndsHigh, false)
	m.Op(aluOr, r4, r3, false)
	m.Store16(r7, e.offStrAux16, r4)

	m.Bind(appFlatDone)
	// Store original tagged s into ctx.KeepWord(st.Keep), bump appended, return.
	appFinishBuilder := m.NewLabel()
	m.Bind(appFinishBuilder)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r4, r2, e.offCtxGoArgs+e.offGoArgNum) // tagged Value of s
	m.Load(r3, rS, e.offSsSaveSt)
	m.Load(r3, r3, e.offStKeep)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Load(r6, r2, e.offCtxStack)
	m.Op(aluAdd, r3, r6, true)
	m.Store(r3, 0, r4)

	m.Load(r2, rS, e.offSsRt)
	m.Load(r2, r2, e.offRtJIT)
	m.Load(r3, r2, e.offJitAppended)
	m.OpImm(aluAdd, r3, 1, true)
	m.Store(r2, e.offJitAppended, r3)
	m.Jmp(e.finishReturn)

	// =========================================================================
	// Int32 operand: format exact int32 into numBuf[0] and append in place!
	// Entry: rS=ctx, r1=st, r0=back, r2=*Runtime, r4=sRef, r7=b (8-byte Value).
	// =========================================================================
	m.Bind(appendInt32)
	m.Load(r6, rS, e.offCtxCageBase)
	e.emitDerefRef(r8, r4, r6) // r8 = sPtr

	// Length limit check (at most 11 digits for int32).
	m.LoadU32(r9, r8, e.offStrLength)
	m.MovImm(r10, e.maxStringLength-64-11)
	m.Op(aluCmp, r9, r10, true)
	m.Jcc(condA, e.bailAppendEarly)

	// s must be a live loop builder (StrFlagBuilding | StrFlagTailed).
	m.LoadU16(r3, r8, e.offStrAux16)
	m.OpImm(aluAnd, r3, builderMask, false)
	m.OpImm(aluCmp, r3, builderMask, false)
	m.Jcc(condNE, e.bailAppendEarly)

	// Resolve tail tPtr into r10.
	appIntNotFlat := m.NewLabel()
	appIntHaveTail := m.NewLabel()
	m.LoadU8(r3, r8, e.offStrKind)
	m.OpImm(aluCmp, r3, int32(heap.KindExternString), false)
	m.Jcc(condNE, appIntNotFlat)
	m.MovRR(r10, r8)
	m.Jmp(appIntHaveTail)

	m.Bind(appIntNotFlat)
	m.OpImm(aluCmp, r3, int32(heap.KindConsString), false)
	m.Jcc(condNE, e.bailAppendEarly)
	m.LoadU32(r10, r8, e.offConsRight)
	e.emitDerefRef(r10, r10, r6)
	m.LoadU8(r3, r10, e.offStrKind)
	m.OpImm(aluCmp, r3, int32(heap.KindExternString), false)
	m.Jcc(condNE, e.bailAppendEarly)

	m.Bind(appIntHaveTail)
	// Switch rS to *jitStringScratch and save ctx/st/back.
	// Keep r9 = sPtr and r10 = tPtr across emitTryInt32 & formatInt32Sub.
	m.Load(r3, r2, e.offRtJIT)
	m.Load(r3, r3, e.offJitStr)
	m.Store(r3, e.offSsSaveCtx, rS)
	m.Store(r3, e.offSsSaveSt, r1)
	m.Store(r3, e.offSsSaveBack, r0)
	m.MovRR(r9, r8) // r9 = sPtr (preserved by emitTryInt32 & formatInt32Sub)
	m.MovRR(rS, r3)

	e.emitTryInt32(r7, e.bailAppend)
	// Format r4 (signed int64) into ss.numBuf[0][16].
	m.Lea(r5, rS, e.offSsNumBuf+16)
	appFmtBack := m.NewLabel()
	m.LeaLabel(r8, appFmtBack)
	m.Jmp(e.formatInt32Sub)
	m.Bind(appFmtBack)
	// r4 = dptr, r5 = dlen (1..11), r9 = sPtr, r10 = tPtr.

	// Capacity check: t.ByteLen + dlen <= t.Aux32.
	m.LoadU32(r0, r10, e.offStrByteLen)
	m.MovRR(r3, r0)
	m.Op(aluAdd, r3, r5, true)
	m.LoadU32(r11, r10, e.offStrAux32)
	m.Op(aluCmp, r3, r11, true)
	m.Jcc(condA, e.bailAppend)

	// Copy digits (r4=dptr, r5=dlen) into t.DataPtr + t.ByteLen.
	m.MovRR(r7, r5) // r7 = dlen (preserved by copyBytesSub)
	m.MovRR(r6, r5) // r6 = len
	m.MovRR(r5, r4) // r5 = src (dptr)
	m.Load(r4, r10, e.offExternData)
	m.Op(aluAdd, r4, r0, true) // r4 = dst
	appCopyInt := m.NewLabel()
	m.LeaLabel(r8, appCopyInt)
	m.Jmp(e.copyBytesSub)
	m.Bind(appCopyInt)

	// Update t.ByteLen, t.Length, and clear EndsHigh on t.Aux16 (ASCII digits).
	m.LoadU32(r3, r10, e.offStrByteLen)
	m.Op(aluAdd, r3, r7, false)
	m.Store32(r10, e.offStrByteLen, r3)
	m.LoadU32(r3, r10, e.offStrLength)
	m.Op(aluAdd, r3, r7, false)
	m.Store32(r10, e.offStrLength, r3)
	m.LoadU16(r3, r10, e.offStrAux16)
	m.OpImm(aluAnd, r3, ^int32(heap.StrFlagEndsHigh), false)
	m.Store16(r10, e.offStrAux16, r3)

	// If rope builder (sPtr != tPtr), update s as well.
	m.Op(aluCmp, r9, r10, true)
	m.Jcc(condE, appFinishBuilder)
	m.LoadU32(r3, r9, e.offStrByteLen)
	m.Op(aluAdd, r3, r7, false)
	m.Store32(r9, e.offStrByteLen, r3)
	m.LoadU32(r3, r9, e.offStrLength)
	m.Op(aluAdd, r3, r7, false)
	m.Store32(r9, e.offStrLength, r3)
	m.LoadU16(r3, r9, e.offStrAux16)
	m.OpImm(aluAnd, r3, ^int32(heap.StrFlagEndsHigh), false)
	m.Store16(r9, e.offStrAux16, r3)
	m.Jmp(appFinishBuilder)
}

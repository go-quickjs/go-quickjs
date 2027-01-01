package stringgen

import "github.com/go-quickjs/go-quickjs/internal/heap"

// Bits 0..2 match heap.StrFlagASCII, heap.StrFlagEndsHigh, and
// heap.StrFlagStartsLow bit-for-bit.
const (
	joinFlagASCII     = int32(heap.StrFlagASCII)     // 1 << 0
	joinFlagEndsH     = int32(heap.StrFlagEndsHigh)  // 1 << 1
	joinFlagStartsL   = int32(heap.StrFlagStartsLow) // 1 << 2
	joinFlagSeen      = 1 << 3
	joinFlagUseComma  = 1 << 5
	joinFlagPooled    = 1 << 6
	joinFlagFastASCII = 1 << 7
)

// emitRoutineArrayJoin emits RoutineArrayJoin for abi.GoStubArrayJoin.
// Handles Array.prototype.join([sep]) on dense ClassArray receivers of flat,
// sliced, or external strings, exact int32s, null, and undefined with a flat
// string or default (",") separator, up to jitJoinMaxElems elements and
// jitJoinMaxBytes output bytes. Uses pooled flat strings for <= 128 bytes
// (<= 120 bytes UTF-8) and jitStrRefillJoinAlloc for larger ASCII and UTF-8
// results up to 16384 bytes.
// Entry (jitLeafFast ABI): rS=ctx, r1=st (*abi.GoCallState), r0=back.
func (e *emitter) emitRoutineArrayJoin() {
	m := e.m

	// Pre-guards before touching rS/r0/r1 so early bails jump directly to jitLeafFast.
	m.LoadU8(r2, r1, e.offStSetsPC)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condNE, e.bailJoinEarly)

	m.Load(r2, rS, e.offCtxHost) // r2 = *Runtime
	unmarked := m.NewLabel()
	m.LoadU8(r3, r2, e.offRtYield)
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condE, unmarked)
	m.Load(r3, rS, e.offCtxMarking)
	m.LoadU8(r3, r3, 0)
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condNE, e.bailJoinEarly)
	m.Bind(unmarked)

	m.Load(r3, r2, e.offRtHook)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, e.bailJoinEarly)

	m.Load(r3, r2, e.offRtMeter)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, e.bailJoinEarly)

	// Cycle guard: bail if any join is already in progress on this runtime.
	m.Load(r3, r2, e.offRtJoinStack+8)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, e.bailJoinEarly)

	// Receiver GoArgs[1] must be a dense ClassArray.
	m.Load(r3, rS, e.offCtxGoArgs+16+e.offGoArgNum)
	e.emitUnboxObject(r3, r4, r5, e.bailJoinEarly) // r4 = objRef
	m.Load(r5, rS, e.offCtxCageBase)
	e.emitDerefRef(r4, r4, r5) // r4 = o (*ArrayHeader)
	m.LoadU8(r3, r4, e.offArrKind)
	m.OpImm(aluCmp, r3, int32(heap.KindArray), false)
	m.Jcc(condNE, e.bailJoinEarly)
	m.LoadU16(r5, r4, e.offArrFlags)
	m.OpImm(aluTest, r5, int32(e.objHasSparse), false)
	m.Jcc(condNE, e.bailJoinEarly)

	// Validate separator BEFORE empty-array shortcut (ECMAScript ToString(sep)
	// runs even when length == 0).
	// r7 will hold initial flags (joinFlagASCII | optional joinFlagUseComma).
	m.Load(r6, r1, e.offStOp)
	m.ShiftImm(shiftRight, r6, e.goOpArgcShift, true)
	m.OpImm(aluAnd, r6, 0xff, true) // argc (extra args past separator are ignored)
	m.MovImm(r7, uint64(joinFlagASCII|joinFlagUseComma))
	sepChecked := m.NewLabel()
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condE, sepChecked)
	// argc >= 1: check GoArgs[2].
	m.Load(r6, rS, e.offCtxGoArgs+32+e.offGoArgNum)
	m.MovImm(r3, e.undefBits)
	m.Op(aluCmp, r6, r3, true)
	m.Jcc(condE, sepChecked)
	e.emitUnboxString(r6, r6, r3, e.bailJoinEarly) // r6 = sepRef
	m.Load(r3, rS, e.offCtxCageBase)
	e.emitDerefRef(r6, r6, r3) // r6 = sepPtr
	m.LoadU8(r3, r6, e.offStrKind)
	m.OpImm(aluCmp, r3, int32(heap.KindConsString), false)
	m.Jcc(condE, e.bailJoinEarly) // rope sep bails
	m.OpImm(aluCmp, r3, int32(heap.KindThinString), false)
	m.Jcc(condE, e.bailJoinEarly)
	m.MovImm(r7, uint64(joinFlagASCII))
	m.Bind(sepChecked)

	// Switch rS to *jitStringScratch and save ctx/st/back.
	m.Load(r3, r2, e.offRtJIT)
	m.Load(r3, r3, e.offJitStr)
	m.Store(r3, e.offSsSaveCtx, rS)
	m.Store(r3, e.offSsSaveSt, r1)
	m.Store(r3, e.offSsSaveBack, r0)
	m.MovRR(rS, r3)

	// Dense array length is ArrayHeader.Length (ArrayLen is only used when
	// objHasSparseElements is set, already rejected above); empty -> "".
	retEmpty := m.NewLabel()
	m.LoadU32(r3, r4, e.offArrLen) // r3 = n = Length
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condE, retEmpty)

	// Read Elems Ref from ArrayHeader (+16); points directly at elems[0].
	m.LoadU32(r1, r4, e.offArrElems)
	m.Op(aluTest, r1, r1, false)
	m.Jcc(condE, e.bailJoin)
	e.emitLoadCageBase(r5)
	e.emitDerefRef(r1, r1, r5) // r1 = elemsPtr

	// Bounds: n <= jitJoinMaxElems && n < r.interruptCounter.
	m.OpImm(aluCmp, r3, int32(e.jitJoinMaxElems), true)
	m.Jcc(condA, e.bailJoin)
	m.Load(r2, rS, e.offSsRt)
	m.Load(r5, r2, e.offRtInterrupt)
	m.Op(aluCmp, r3, r5, true)
	m.Jcc(condGE, e.bailJoin)
	m.Store(rS, e.offSsSaveN, r3)

	// 1-element shortcut: string -> return directly, null/undefined -> return "".
	notOne := m.NewLabel()
	m.OpImm(aluCmp, r3, 1, true)
	m.Jcc(condNE, notOne)
	m.Load(r5, r1, 0) // 8-byte Value of elems[0]
	m.MovRR(r3, r5)
	m.MovImm(r6, e.stringBits)
	m.Op(aluXor, r3, r6, true)
	m.MovRR(r6, r3)
	m.ShiftImm(shiftRight, r6, 32, true)
	oneNotStr := m.NewLabel()
	m.Op(aluTest, r6, r6, true)
	m.Jcc(condNE, oneNotStr)
	// Return elems[0] String directly (decrement interruptCounter by 1).
	m.Load(r5, r2, e.offRtInterrupt)
	m.OpImm(aluSub, r5, 1, true)
	m.Store(r2, e.offRtInterrupt, r5)
	e.emitStoreKeepResult(r3)
	m.Jmp(e.finishLeafReturn)

	m.Bind(oneNotStr)
	m.MovImm(r6, e.undefBits)
	oneRetEmpty := m.NewLabel()
	m.Op(aluCmp, r5, r6, true)
	m.Jcc(condE, oneRetEmpty)
	m.MovImm(r6, e.nullBits)
	m.Op(aluCmp, r5, r6, true)
	m.Jcc(condNE, notOne) // int32 or fallback handled by Pass 1
	m.Bind(oneRetEmpty)
	m.Load(r5, r2, e.offRtInterrupt)
	m.OpImm(aluSub, r5, 1, true)
	m.Store(r2, e.offRtInterrupt, r5)
	m.Bind(retEmpty)
	m.Load(r3, rS, e.offSsEmptyStr)
	e.emitStoreKeepResult(r3)
	m.Jmp(e.finishLeafReturn)

	// =========================================================================
	// Pass 1: Validate elements, detect surrogate joins, measure totalBytes &
	// totalUnits.
	// Registers across Pass 1:
	//   rS  = *jitStringScratch
	//   r0  = sepPtr
	//   r1  = elemsPtr
	//   r7  = flags (ASCII | EndsH | StartsL | Seen | UseComma)
	//   r9  = totalBytes
	//   r10 = totalUnits
	//   r11 = i (0..n-1)
	// =========================================================================
	m.Bind(notOne)
	// Load sepRef (32-bit) and deref into r0 = sepPtr.
	m.LoadU32(r0, rS, e.offSsCommaStr)
	sepLoaded := m.NewLabel()
	m.OpImm(aluTest, r7, joinFlagUseComma, false)
	m.Jcc(condNE, sepLoaded)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.LoadU32(r0, r2, e.offCtxGoArgs+32+e.offGoArgNum)
	m.Bind(sepLoaded)
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r0, r0, r2) // r0 = sepPtr

	// =========================================================================
	// Fast Pass 1 (ASCII-only): when sep is ASCII (non-rope, verified above),
	// scan elems[0..n-1] in a tight pointer loop expecting ASCII flat, slice,
	// or external strings (8 bytes per Value). Falls back to p1General on the
	// first non-ASCII / int32 / nullish / rope element.
	// =========================================================================
	p1General := m.NewLabel()
	p1Done := m.NewLabel()
	m.LoadU16(r3, r0, e.offStrAux16)
	m.OpImm(aluTest, r3, int32(heap.StrFlagASCII), false)
	m.Jcc(condE, p1General)

	// r4 = cageBase, r5 = stringBits, r6 = endPtr = r1 + n*8,
	// r9 = totalBytes, r11 = curPtr.
	m.MovRR(r4, r2) // r4 = cageBase
	m.MovRR(r11, r1)
	m.Load(r6, rS, e.offSsSaveN)
	m.ShiftImm(shiftLeft, r6, 3, true)
	m.Op(aluAdd, r6, r1, true)
	m.MovImm(r5, e.stringBits)
	m.MovImm(r9, 0)

	p1ASCIILoop := m.NewLabel()
	p1ElemOK := m.NewLabel()
	p1CheckASCII := m.NewLabel()
	m.Bind(p1ASCIILoop)
	m.Load(r2, r11, 0) // 8-byte Value
	m.Op(aluXor, r2, r5, true)
	m.MovRR(r3, r2)
	m.ShiftImm(shiftRight, r3, 32, true)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, p1General)
	m.ShiftImm(shiftLeft, r2, 3, true)
	m.Op(aluAdd, r2, r4, true) // r2 = sPtr
	m.LoadU8(r3, r2, e.offStrKind)
	m.OpImm(aluCmp, r3, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condE, p1ElemOK)
	m.OpImm(aluCmp, r3, int32(heap.KindSliceString), false)
	m.Jcc(condE, p1CheckASCII)
	m.OpImm(aluCmp, r3, int32(heap.KindExternString), false)
	m.Jcc(condNE, p1General)
	m.Bind(p1CheckASCII)
	m.LoadU16(r3, r2, e.offStrAux16)
	m.OpImm(aluTest, r3, int32(heap.StrFlagASCII), false)
	m.Jcc(condE, p1General)
	m.Bind(p1ElemOK)
	m.LoadU32(r3, r2, e.offStrByteLen)
	m.Op(aluAdd, r9, r3, true)
	m.OpImm(aluAdd, r11, 8, true)
	m.Op(aluCmp, r11, r6, true)
	m.Jcc(condB, p1ASCIILoop)

	// All elements are flat ASCII strings! Add (n - 1) * sep.ByteLen.
	m.Load(r2, rS, e.offSsSaveN)
	m.OpImm(aluSub, r2, 1, true)
	m.LoadU32(r3, r0, e.offStrByteLen)
	m.Mul(r3, r2)
	m.Op(aluAdd, r9, r3, true)
	m.OpImm(aluCmp, r9, int32(e.jitJoinMaxBytes), true)
	m.Jcc(condA, e.bailJoin)
	m.MovRR(r10, r9) // totalUnits == totalBytes for pure ASCII
	m.OpImm(aluOr, r7, joinFlagFastASCII, false)
	m.Jmp(p1Done)

	// =========================================================================
	// General Pass 1: handles UTF-16, exact int32, null, undefined, and
	// surrogate boundary checks.
	// =========================================================================
	m.Bind(p1General)
	// Initialize totalBytes = (n - 1) * sep.ByteLen, totalUnits = (n - 1) * sep.Length.
	m.Load(r2, rS, e.offSsSaveN)
	m.OpImm(aluSub, r2, 1, true) // n - 1
	m.LoadU32(r9, r0, e.offStrByteLen)
	m.Mul(r9, r2)
	m.LoadU32(r10, r0, e.offStrLength)
	m.Mul(r10, r2)
	// Reject absurdly large separator totals immediately.
	m.OpImm(aluCmp, r9, int32(e.jitJoinMaxBytes), true)
	m.Jcc(condA, e.bailJoin)

	m.MovImm(r11, 0)
	p1Loop := m.NewLabel()
	p1Next := m.NewLabel()
	m.Bind(p1Loop)
	m.Load(r2, rS, e.offSsSaveN)
	m.Op(aluCmp, r11, r2, true)
	m.Jcc(condAE, p1Done)

	// If i > 0 && sep.ByteLen > 0: account for separator surrogate/ASCII flags.
	p1SepDone := m.NewLabel()
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, p1SepDone)
	m.LoadU32(r2, r0, e.offStrByteLen)
	m.Op(aluTest, r2, r2, false)
	m.Jcc(condE, p1SepDone)
	m.LoadU16(r2, r0, e.offStrAux16)
	// Check surrogate join: prevHigh (joinFlagEndsH) && sep.startsLow.
	p1SepNoSurr := m.NewLabel()
	m.OpImm(aluTest, r2, int32(heap.StrFlagStartsLow), false)
	m.Jcc(condE, p1SepNoSurr)
	m.OpImm(aluTest, r7, joinFlagEndsH, false)
	m.Jcc(condNE, e.bailJoin)
	m.OpImm(aluTest, r7, joinFlagSeen, false)
	m.Jcc(condNE, p1SepNoSurr)
	m.OpImm(aluOr, r7, joinFlagStartsL, false)
	m.Bind(p1SepNoSurr)
	m.OpImm(aluOr, r7, joinFlagSeen, false)
	m.OpImm(aluAnd, r7, ^joinFlagEndsH, true)
	p1SepNoEndH := m.NewLabel()
	m.OpImm(aluTest, r2, int32(heap.StrFlagEndsHigh), false)
	m.Jcc(condE, p1SepNoEndH)
	m.OpImm(aluOr, r7, joinFlagEndsH, false)
	m.Bind(p1SepNoEndH)
	p1SepASCII := m.NewLabel()
	m.OpImm(aluTest, r2, int32(heap.StrFlagASCII), false)
	m.Jcc(condNE, p1SepASCII)
	m.OpImm(aluAnd, r7, ^joinFlagASCII, true)
	m.Bind(p1SepASCII)
	m.Bind(p1SepDone)

	// Load 8-byte Value elems[i] at r1 + i*8.
	m.MovRR(r3, r11)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Op(aluAdd, r3, r1, true)
	m.Load(r2, r3, 0)

	p1NotStr := m.NewLabel()
	m.MovRR(r3, r2)
	m.MovImm(r4, e.stringBits)
	m.Op(aluXor, r3, r4, true)
	m.MovRR(r4, r3)
	m.ShiftImm(shiftRight, r4, 32, true)
	m.Op(aluTest, r4, r4, true)
	m.Jcc(condNE, p1NotStr)

	// --- Element is String (r3 = sRef) ---
	e.emitLoadCageBase(r4)
	e.emitDerefRef(r3, r3, r4) // r3 = sPtr
	// Reject ConsString (unwrapping ThinString if present).
	p1StrKind := m.NewLabel()
	p1StrFlat := m.NewLabel()
	m.MovRR(r5, r3)
	m.Bind(p1StrKind)
	m.LoadU8(r6, r5, e.offStrKind)
	m.OpImm(aluCmp, r6, int32(heap.KindConsString), false)
	m.Jcc(condE, e.bailJoin) // rope element bails
	m.OpImm(aluCmp, r6, int32(heap.KindThinString), false)
	m.Jcc(condNE, p1StrFlat)
	m.LoadU32(r5, r5, e.offConsLeft)
	e.emitDerefRef(r5, r5, r4)
	m.Jmp(p1StrKind)
	m.Bind(p1StrFlat)

	m.LoadU32(r4, r3, e.offStrByteLen)
	m.Op(aluTest, r4, r4, false)
	m.Jcc(condE, p1Next) // empty string element: no flags or bytes changed

	// Check surrogate join: prevHigh && s.startsLow.
	m.LoadU16(r2, r3, e.offStrAux16)
	p1ElNoSurr := m.NewLabel()
	m.OpImm(aluTest, r2, int32(heap.StrFlagStartsLow), false)
	m.Jcc(condE, p1ElNoSurr)
	m.OpImm(aluTest, r7, joinFlagEndsH, false)
	m.Jcc(condNE, e.bailJoin)
	m.OpImm(aluTest, r7, joinFlagSeen, false)
	m.Jcc(condNE, p1ElNoSurr)
	m.OpImm(aluOr, r7, joinFlagStartsL, false)
	m.Bind(p1ElNoSurr)
	m.OpImm(aluOr, r7, joinFlagSeen, false)
	m.OpImm(aluAnd, r7, ^joinFlagEndsH, true)
	p1ElNoEndH := m.NewLabel()
	m.OpImm(aluTest, r2, int32(heap.StrFlagEndsHigh), false)
	m.Jcc(condE, p1ElNoEndH)
	m.OpImm(aluOr, r7, joinFlagEndsH, false)
	m.Bind(p1ElNoEndH)
	p1ElASCII := m.NewLabel()
	m.OpImm(aluTest, r2, int32(heap.StrFlagASCII), false)
	m.Jcc(condNE, p1ElASCII)
	m.OpImm(aluAnd, r7, ^joinFlagASCII, true)
	m.Bind(p1ElASCII)

	m.Op(aluAdd, r9, r4, true)
	m.LoadU32(r2, r3, e.offStrLength)
	m.Op(aluAdd, r10, r2, true)
	m.OpImm(aluCmp, r9, int32(e.jitJoinMaxBytes), true)
	m.Jcc(condA, e.bailJoin)
	m.Jmp(p1Next)

	// --- Element is not String: check undefined, null, or exact int32 ---
	m.Bind(p1NotStr)
	m.MovImm(r4, e.undefBits)
	m.Op(aluCmp, r2, r4, true)
	m.Jcc(condE, p1Next)
	m.MovImm(r4, e.nullBits)
	m.Op(aluCmp, r2, r4, true)
	m.Jcc(condE, p1Next)

	// Must be exact int32 (excludes holes, floats, -0, bools, objects, symbols, BigInts).
	e.emitTryInt32(r2, e.bailJoin)
	// Format into numBuf[0][16] to get exact digit count; preserve r7 across formatInt32Sub.
	m.Store(rS, e.offSsSaveFlags, r7)
	m.Lea(r5, rS, e.offSsNumBuf+16)
	p1FmtBack := m.NewLabel()
	m.LeaLabel(r8, p1FmtBack)
	m.Jmp(e.formatInt32Sub)
	m.Bind(p1FmtBack)
	// r5 = digitLen (1..11).
	m.Load(r7, rS, e.offSsSaveFlags)
	m.OpImm(aluOr, r7, joinFlagSeen, false)
	m.OpImm(aluAnd, r7, ^joinFlagEndsH, true)
	m.Op(aluAdd, r9, r5, true)
	m.Op(aluAdd, r10, r5, true)
	m.OpImm(aluCmp, r9, int32(e.jitJoinMaxBytes), true)
	m.Jcc(condA, e.bailJoin)

	m.Bind(p1Next)
	m.OpImm(aluAdd, r11, 1, true)
	m.Jmp(p1Loop)

	// =========================================================================
	// Post-Pass 1: empty result or allocate flat String (pooled <= 128B ASCII /
	// <= 120B UTF-8, or jitStrRefillJoinAlloc for larger ASCII/UTF-8 <= 16384B).
	// =========================================================================
	m.Bind(p1Done)
	p1NotEmpty := m.NewLabel()
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condNE, p1NotEmpty)
	m.Load(r2, rS, e.offSsRt)
	m.Load(r3, rS, e.offSsSaveN)
	m.Load(r4, r2, e.offRtInterrupt)
	m.Op(aluSub, r4, r3, true)
	m.Store(r2, e.offRtInterrupt, r4)
	m.Jmp(retEmpty)

	m.Bind(p1NotEmpty)
	m.Store(rS, e.offSsSaveTotal, r9)
	m.Store(rS, e.offSsSaveUnits, r10)

	// Compute needed room: totalBytes for ASCII, totalBytes + 8 for UTF-8.
	m.MovRR(r2, r9)
	jNeedReady := m.NewLabel()
	m.OpImm(aluTest, r7, joinFlagASCII, false)
	m.Jcc(condNE, jNeedReady)
	m.OpImm(aluAdd, r2, heap.FlatUTF8DataOffset-heap.StringHdrSize, true)
	m.Bind(jNeedReady)

	allocLarge := m.NewLabel()
	allocReady := m.NewLabel()
	m.OpImm(aluCmp, r2, int32(e.jitStrMaxRoom), true)
	m.Jcc(condA, allocLarge)

	// --- Pooled flat String (1..128 bytes ASCII, 1..120 bytes UTF-8) ---
	m.OpImm(aluSub, r2, 1, true)
	m.ShiftImm(shiftRight, r2, 4, true)
	m.OpImm(aluCmp, r2, 5, true)
	jClsOK := m.NewLabel()
	m.Jcc(condBE, jClsOK)
	m.MovImm(r2, 5)
	m.Bind(jClsOK)
	m.MovRR(r3, r2)
	m.ShiftImm(shiftLeft, r3, flagClassShift, true)
	m.OpImm(aluOr, r7, joinFlagPooled, false)
	m.Op(aluOr, r7, r3, true)
	m.Store(rS, e.offSsSaveFlags, r7)

	m.Lea(r3, rS, e.offSsStrPools)
	m.LoadIdx64(r9, r3, r2)
	jNeedRefill := m.NewLabel()
	jHavePool := m.NewLabel()
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, jNeedRefill)
	m.Load(r10, r9, e.offPoolCount)
	m.Op(aluTest, r10, r10, true)
	m.Jcc(condNE, jHavePool)

	m.Bind(jNeedRefill)
	m.OpImm(aluAdd, r2, int32(e.jitStrRefill0), true)
	e.emitCallRefill(r2)
	m.Load(r2, rS, e.offSsSaveFlags)
	m.ShiftImm(shiftRight, r2, flagClassShift, true)
	m.OpImm(aluAnd, r2, 7, true)
	m.Lea(r3, rS, e.offSsStrPools)
	m.LoadIdx64(r9, r3, r2)
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condE, e.bailJoin)
	m.Load(r10, r9, e.offPoolCount)
	m.Op(aluTest, r10, r10, true)
	m.Jcc(condE, e.bailJoin)

	m.Bind(jHavePool)
	e.emitPeekPoolRef(r3, r9) // r3 = outRef
	m.Jmp(allocReady)

	// --- Large flat String (ASCII > 128B or UTF-8 > 120B, up to 16384B) via jitStrRefillJoinAlloc ---
	m.Bind(allocLarge)
	m.Store(rS, e.offSsSaveFlags, r7)
	e.emitCallRefillImm(e.jitStrRefillJoin)
	m.LoadU32(r3, rS, e.offSsJoinOut) // 32-bit String Ref
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condE, e.bailJoin)

	// =========================================================================
	// Pass 2: Copy elements & separators into dst = out bytes.
	// Registers across Pass 2:
	//   rS  = *jitStringScratch
	//   r4  = dst (advances by copied bytes)
	//   r1  = elemsPtr
	//   r0  = sepPtr (or cageBase in Fast ASCII Pass 2)
	//   r7  = sepBytes (or sepByte in Fast ASCII Pass 2 sepBytes==1)
	//   r9  = sepData
	//   r10 = n (or endPtr in Fast ASCII Pass 2)
	//   r11 = i (or curPtr in Fast ASCII Pass 2)
	// =========================================================================
	m.Bind(allocReady)
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r4, r3, r2) // r4 = outPtr
	m.Load(r3, rS, e.offSsSaveFlags)
	p2DstUTF8 := m.NewLabel()
	p2DstReady := m.NewLabel()
	m.OpImm(aluTest, r3, joinFlagASCII, false)
	m.Jcc(condE, p2DstUTF8)
	m.Lea(r4, r4, heap.StringHdrSize)
	m.Jmp(p2DstReady)
	m.Bind(p2DstUTF8)
	m.Lea(r4, r4, heap.FlatUTF8DataOffset)
	m.Bind(p2DstReady)

	// Reload elemsPtr (r1), sepPtr (r0), sepData (r9), sepBytes (r7), n (r10).
	m.Load(r6, rS, e.offSsSaveCtx)
	m.LoadU32(r1, r6, e.offCtxGoArgs+16+e.offGoArgNum) // objRef
	e.emitDerefRef(r1, r1, r2)                         // o (*ArrayHeader)
	m.LoadU32(r1, r1, e.offArrElems)                   // elemsRef
	e.emitDerefRef(r1, r1, r2)                         // elemsPtr

	m.LoadU32(r0, rS, e.offSsCommaStr)
	p2SepOK := m.NewLabel()
	m.OpImm(aluTest, r3, joinFlagUseComma, false)
	m.Jcc(condNE, p2SepOK)
	m.LoadU32(r0, r6, e.offCtxGoArgs+32+e.offGoArgNum)
	m.Bind(p2SepOK)
	e.emitDerefRef(r0, r0, r2) // r0 = sepPtr

	// Resolve sepData into r9 via strDataSub (r2 = cageBase, r3 saved in saveFlags).
	m.MovRR(r3, r0)
	p2SepDataBack := m.NewLabel()
	m.LeaLabel(r8, p2SepDataBack)
	m.Jmp(e.strDataSub)
	m.Bind(p2SepDataBack)
	m.MovRR(r9, r5)                    // sepData
	m.LoadU32(r7, r0, e.offStrByteLen) // sepBytes
	m.Load(r10, rS, e.offSsSaveN)      // n
	m.Load(r3, rS, e.offSsSaveFlags)

	p2General := m.NewLabel()
	p2Done := m.NewLabel()
	// Fast ASCII Pass 2 when every element is a verified ASCII flat/slice/extern
	// string and sepBytes is 0 or 1 (covers .join(''), .join(), .join(','), .join('\n'), etc.).
	m.OpImm(aluTest, r3, joinFlagFastASCII, false)
	m.Jcc(condE, p2General)
	m.OpImm(aluCmp, r7, 1, true)
	m.Jcc(condA, p2General)

	// Helper to emit inline overlapping copy of an ASCII flat, slice, or extern
	// string whose Ref is in r3 into r4 (dst), using cageBase in r0 and
	// advancing r4. Clobbers r2, r3, r5, r6, r8; preserves r0, r1, r4(adv), r7, r9, r10, r11.
	emitInlineCopyStr := func(next label) {
		m.ShiftImm(shiftLeft, r3, 3, true)
		m.Op(aluAdd, r3, r0, true) // r3 = sPtr
		m.LoadU32(r6, r3, e.offStrByteLen)
		m.Lea(r5, r3, heap.StringHdrSize)
		gotSrc := m.NewLabel()
		m.LoadU8(r2, r3, e.offStrKind)
		m.OpImm(aluCmp, r2, int32(heap.KindFlatASCIIString), false)
		m.Jcc(condE, gotSrc)
		// KindSliceString or KindExternString: resolve byte pointer via strDataSub.
		m.MovRR(r2, r0) // cageBase
		back := m.NewLabel()
		m.LeaLabel(r8, back)
		m.Jmp(e.strDataSub)
		m.Bind(back)
		m.LoadU32(r6, r3, e.offStrByteLen) // strDataSub clobbers r6
		m.Bind(gotSrc)
		lt8 := m.NewLabel()
		lt4 := m.NewLabel()
		lt2 := m.NewLabel()
		m.OpImm(aluCmp, r6, 8, true)
		m.Jcc(condB, lt8)
		lp8 := m.NewLabel()
		tl8 := m.NewLabel()
		m.Bind(lp8)
		m.OpImm(aluCmp, r6, 8, true)
		m.Jcc(condBE, tl8)
		m.Load(r2, r5, 0)
		m.Store(r4, 0, r2)
		m.OpImm(aluAdd, r4, 8, true)
		m.OpImm(aluAdd, r5, 8, true)
		m.OpImm(aluSub, r6, 8, true)
		m.Jmp(lp8)
		m.Bind(tl8)
		m.Op(aluAdd, r5, r6, true)
		m.Op(aluAdd, r4, r6, true)
		m.Load(r2, r5, -8)
		m.Store(r4, -8, r2)
		m.Jmp(next)

		m.Bind(lt8)
		m.OpImm(aluCmp, r6, 4, true)
		m.Jcc(condB, lt4)
		m.LoadU32(r2, r5, 0)
		m.Store32(r4, 0, r2)
		m.Op(aluAdd, r5, r6, true)
		m.Op(aluAdd, r4, r6, true)
		m.LoadU32(r2, r5, -4)
		m.Store32(r4, -4, r2)
		m.Jmp(next)

		m.Bind(lt4)
		m.OpImm(aluCmp, r6, 2, true)
		m.Jcc(condB, lt2)
		m.LoadU16(r2, r5, 0)
		m.Store16(r4, 0, r2)
		m.Op(aluAdd, r5, r6, true)
		m.Op(aluAdd, r4, r6, true)
		m.LoadU16(r2, r5, -2)
		m.Store16(r4, -2, r2)
		m.Jmp(next)

		m.Bind(lt2)
		m.Op(aluTest, r6, r6, true)
		m.Jcc(condE, next)
		m.LoadU8(r2, r5, 0)
		m.Store8(r4, 0, r2)
		m.OpImm(aluAdd, r4, 1, true)
		m.Jmp(next)
	}

	// r0 = cageBase, r11 = curPtr = elemsPtr, r10 = endPtr = elemsPtr + n*8.
	e.emitLoadCageBase(r0)
	m.MovRR(r11, r1)
	m.ShiftImm(shiftLeft, r10, 3, true)
	m.Op(aluAdd, r10, r1, true)

	p2FastSep1 := m.NewLabel()
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condNE, p2FastSep1)

	// --- Fast ASCII Pass 2, sepBytes == 0 (.join('')) ---
	p2F0Loop := m.NewLabel()
	p2F0Next := m.NewLabel()
	m.Bind(p2F0Loop)
	m.LoadU32(r3, r11, 0) // low 32 bits of 8-byte String Value = sRef
	emitInlineCopyStr(p2F0Next)
	m.Bind(p2F0Next)
	m.OpImm(aluAdd, r11, 8, true)
	m.Op(aluCmp, r11, r10, true)
	m.Jcc(condB, p2F0Loop)
	m.Jmp(p2Done)

	// --- Fast ASCII Pass 2, sepBytes == 1 (.join(','), .join(), .join('\n'), ...) ---
	m.Bind(p2FastSep1)
	m.LoadU8(r7, r9, 0) // r7 = single separator byte
	// Copy elems[0] first (unrolled so the loop has zero i==0 check).
	p2F1LoopStart := m.NewLabel()
	m.LoadU32(r3, r11, 0)
	emitInlineCopyStr(p2F1LoopStart)
	m.Bind(p2F1LoopStart)
	m.OpImm(aluAdd, r11, 8, true)
	m.Op(aluCmp, r11, r10, true)
	m.Jcc(condAE, p2Done)

	p2F1Loop := m.NewLabel()
	p2F1Next := m.NewLabel()
	m.Bind(p2F1Loop)
	m.Store8(r4, 0, r7)
	m.OpImm(aluAdd, r4, 1, true)
	m.LoadU32(r3, r11, 0)
	emitInlineCopyStr(p2F1Next)
	m.Bind(p2F1Next)
	m.OpImm(aluAdd, r11, 8, true)
	m.Op(aluCmp, r11, r10, true)
	m.Jcc(condB, p2F1Loop)
	m.Jmp(p2Done)

	// --- General Pass 2 (UTF-16, int32, nullish, or multi-byte separator) ---
	m.Bind(p2General)
	m.MovImm(r11, 0)

	p2Loop := m.NewLabel()
	p2Next := m.NewLabel()
	m.Bind(p2Loop)
	m.Op(aluCmp, r11, r10, true)
	m.Jcc(condAE, p2Done)

	// Write separator if i > 0 && sepBytes > 0.
	p2SepDone := m.NewLabel()
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condE, p2SepDone)
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, p2SepDone)
	p2SepMulti := m.NewLabel()
	m.OpImm(aluCmp, r7, 1, true)
	m.Jcc(condNE, p2SepMulti)
	m.LoadU8(r2, r9, 0)
	m.Store8(r4, 0, r2)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(p2SepDone)
	m.Bind(p2SepMulti)
	m.MovRR(r5, r9)
	m.MovRR(r6, r7)
	p2SepCp := m.NewLabel()
	m.LeaLabel(r8, p2SepCp)
	m.Jmp(e.copyBytesSub)
	m.Bind(p2SepCp)
	m.Bind(p2SepDone)

	// Load 8-byte Value elems[i] at r1 + i*8.
	m.MovRR(r3, r11)
	m.ShiftImm(shiftLeft, r3, 3, true)
	m.Op(aluAdd, r3, r1, true)
	m.Load(r2, r3, 0)

	p2NotStr := m.NewLabel()
	m.MovRR(r3, r2)
	m.MovImm(r5, e.stringBits)
	m.Op(aluXor, r3, r5, true)
	m.MovRR(r5, r3)
	m.ShiftImm(shiftRight, r5, 32, true)
	m.Op(aluTest, r5, r5, true)
	m.Jcc(condNE, p2NotStr)

	// --- Copy flat String element (r3 = sRef) ---
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r3, r3, r2) // r3 = sPtr
	m.LoadU32(r6, r3, e.offStrByteLen)
	m.Op(aluTest, r6, r6, false)
	m.Jcc(condE, p2Next)
	// Resolve sData into r5 (fast path for KindFlatASCIIString).
	p2GotData := m.NewLabel()
	p2SlowData := m.NewLabel()
	m.LoadU8(r5, r3, e.offStrKind)
	m.OpImm(aluCmp, r5, int32(heap.KindFlatASCIIString), false)
	m.Jcc(condNE, p2SlowData)
	m.Lea(r5, r3, heap.StringHdrSize)
	m.Jmp(p2GotData)
	m.Bind(p2SlowData)
	p2DataBack := m.NewLabel()
	m.LeaLabel(r8, p2DataBack)
	m.Jmp(e.strDataSub)
	m.Bind(p2DataBack)
	m.LoadU32(r6, r3, e.offStrByteLen) // strDataSub clobbers r6
	m.Bind(p2GotData)

	p2StrMulti := m.NewLabel()
	m.OpImm(aluCmp, r6, 1, true)
	m.Jcc(condNE, p2StrMulti)
	m.LoadU8(r2, r5, 0)
	m.Store8(r4, 0, r2)
	m.OpImm(aluAdd, r4, 1, true)
	m.Jmp(p2Next)
	m.Bind(p2StrMulti)
	p2StrCp := m.NewLabel()
	m.LeaLabel(r8, p2StrCp)
	m.Jmp(e.copyBytesSub)
	m.Bind(p2StrCp)
	m.Jmp(p2Next)

	// --- Undefined/null skip, or int32 format & copy ---
	m.Bind(p2NotStr)
	m.MovImm(r5, e.undefBits)
	m.Op(aluCmp, r2, r5, true)
	m.Jcc(condE, p2Next)
	m.MovImm(r5, e.nullBits)
	m.Op(aluCmp, r2, r5, true)
	m.Jcc(condE, p2Next)

	// Exact int32 (already validated in Pass 1). Save dst (r4) in saveSlot while formatting;
	// r7 (sepBytes) is reloaded from r0 after formatInt32Sub.
	m.Store(rS, e.offSsSaveSlot, r4)
	m.MovGPRToF(f0, r2)
	m.CvtFToI64Trunc(r4, f0)
	m.Lea(r5, rS, e.offSsNumBuf+16)
	p2FmtBack := m.NewLabel()
	m.LeaLabel(r8, p2FmtBack)
	m.Jmp(e.formatInt32Sub)
	m.Bind(p2FmtBack)
	// r4 = dptr, r5 = dlen.
	m.MovRR(r6, r5)                 // len
	m.MovRR(r5, r4)                 // src
	m.Load(r4, rS, e.offSsSaveSlot) // dst
	p2IntCp := m.NewLabel()
	m.LeaLabel(r8, p2IntCp)
	m.Jmp(e.copyBytesSub)
	m.Bind(p2IntCp)
	m.LoadU32(r7, r0, e.offStrByteLen) // restore sepBytes

	m.Bind(p2Next)
	m.OpImm(aluAdd, r11, 1, true)
	m.Jmp(p2Loop)

	// =========================================================================
	// Finalize output String metadata, store in ctx.Keep, release pool/joinOut,
	// decrement interruptCounter, return via finishLeafReturn.
	// =========================================================================
	m.Bind(p2Done)
	// Reload outRef into r11 (from strPools[cls] or ss.joinOut).
	m.Load(r7, rS, e.offSsSaveFlags)
	p2FromJoinOut := m.NewLabel()
	p2HaveOut := m.NewLabel()
	m.OpImm(aluTest, r7, joinFlagPooled, false)
	m.Jcc(condE, p2FromJoinOut)
	m.MovRR(r2, r7)
	m.ShiftImm(shiftRight, r2, flagClassShift, true)
	m.OpImm(aluAnd, r2, 7, true)
	m.Lea(r3, rS, e.offSsStrPools)
	m.LoadIdx64(r9, r3, r2)
	e.emitPeekPoolRef(r11, r9) // r11 = outRef
	m.Jmp(p2HaveOut)
	m.Bind(p2FromJoinOut)
	m.LoadU32(r11, rS, e.offSsJoinOut)

	m.Bind(p2HaveOut)
	e.emitLoadCageBase(r2)
	e.emitDerefRef(r10, r11, r2) // r10 = outPtr
	m.MovRR(r2, r7)
	m.OpImm(aluAnd, r2, joinFlagASCII|joinFlagEndsH|joinFlagStartsL, false)
	m.Store16(r10, e.offStrAux16, r2)
	m.MovImm(r2, 0)
	m.Store32(r10, e.offStrAux32, r2)
	m.Load(r2, rS, e.offSsSaveUnits)
	m.Store32(r10, e.offStrLength, r2)
	m.Load(r2, rS, e.offSsSaveTotal)
	m.Store32(r10, e.offStrByteLen, r2)
	p2OutASCII := m.NewLabel()
	m.OpImm(aluTest, r7, joinFlagASCII, false)
	m.Jcc(condNE, p2OutASCII)
	m.MovImm(r2, uint64(heap.KindFlatUTF8String))
	m.Store8(r10, e.offStrKind, r2)
	m.StoreImm(r10, heap.StringHdrSize, 0) // Units16 = RefNull
	m.Bind(p2OutASCII)

	// Store outRef in ctx.KeepWord(st.Keep) first!
	e.emitStoreKeepResult(r11)

	// Pop strPools[cls] or clear ss.joinOut (uint32, no Go write barrier).
	m.Load(r7, rS, e.offSsSaveFlags)
	p2ClearJoinOut := m.NewLabel()
	p2Released := m.NewLabel()
	m.OpImm(aluTest, r7, joinFlagPooled, false)
	m.Jcc(condE, p2ClearJoinOut)
	m.ShiftImm(shiftRight, r7, flagClassShift, true)
	m.OpImm(aluAnd, r7, 7, true)
	m.Lea(r2, rS, e.offSsStrPools)
	m.LoadIdx64(r9, r2, r7)
	e.emitPopPoolRef(r9)
	m.Jmp(p2Released)

	m.Bind(p2ClearJoinOut)
	m.MovImm(r1, 0)
	m.Store32(rS, e.offSsJoinOut, r1)

	m.Bind(p2Released)
	// Decrement r.interruptCounter -= n.
	m.Load(r2, rS, e.offSsRt)
	m.Load(r3, rS, e.offSsSaveN)
	m.Load(r4, r2, e.offRtInterrupt)
	m.Op(aluSub, r4, r3, true)
	m.Store(r2, e.offRtInterrupt, r4)
	m.Jmp(e.finishLeafReturn)
}

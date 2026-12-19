package stringgen

// emitRoutineSubstring emits RoutineSubstring for abi.GoStubSubstring: a
// leaf's call of String.prototype.slice, substring or substr (the method in
// the call's op's high half), of a flat ASCII string and arguments that are
// integers or undefined, made as the built-in makes it and with the string
// it would return -- the empty string, the runtime's string of one
// character (abi.Context.CharStrings), the string itself where the cut is
// all of it, and otherwise a view of its bytes, a String of the routines'
// pool of 48-byte ones (jitStringScratch.ropePool), as String.Substring
// cuts an ASCII string. An empty pool is filled by Go (jitStrRefillRope);
// one Go does not fill, any other string or argument, a runtime's hook or
// meter, goes on to the leaf's call in Go (jitLeafFast), which makes the
// call as it found it. Every pointer the routine stores goes through
// emitStorePtr, the write barrier's routine while the collector marks, so
// that it does the same work then.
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

	// The receiver, GoArgs[1]: a flat ASCII string, r4, of length r5.
	m.MovImm(r5, e.stringBits)
	m.Load(r3, rS, e.offCtxGoArgs+16+e.offValNum)
	m.Op(aluCmp, r3, r5, true)
	m.Jcc(condNE, bail)
	m.Load(r4, rS, e.offCtxGoArgs+16+e.offValRef)
	m.Load(r3, r4, e.offStrLeft)
	m.Op(aluTest, r3, r3, true)
	m.Jcc(condNE, bail)
	m.LoadU8(r3, r4, e.offStrASCII)
	m.Op(aluTest, r3, r3, false)
	m.Jcc(condE, bail)
	m.Load(r5, r4, e.offStrLength)

	// The arguments' count, r6, and the method, r7.
	m.Load(r7, r1, e.offStOp)
	m.MovRR(r6, r7)
	m.ShiftImm(shiftRight, r6, e.goOpArgcShift, true)
	m.OpImm(aluAnd, r6, 0xff, true)
	m.ShiftImm(shiftRight, r7, e.goOpIndexShift, true)

	// The first argument, r9, 0 where undefined; the second, r10, and r11
	// 1 where it is undefined.
	startUndef, startDone := m.NewLabel(), m.NewLabel()
	e.emitSubstringArg(e.offCtxGoArgs+32+e.offValNum, 0, r9, startUndef)
	m.Jmp(startDone)
	m.Bind(startUndef)
	m.MovImm(r9, 0)
	m.Bind(startDone)
	m.MovImm(r11, 0)
	endUndef, endDone := m.NewLabel(), m.NewLabel()
	e.emitSubstringArg(e.offCtxGoArgs+48+e.offValNum, 1, r10, endUndef)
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
	// the string, or a view.
	m.Bind(cut)
	m.MovRR(r11, r10)
	m.Op(aluSub, r11, r9, true)
	empty, one, view, result := m.NewLabel(), m.NewLabel(), m.NewLabel(), m.NewLabel()
	m.Op(aluTest, r11, r11, true)
	m.Jcc(condLE, empty)
	m.OpImm(aluCmp, r11, 1, true)
	m.Jcc(condE, one)
	m.Op(aluTest, r9, r9, true)
	m.Jcc(condNE, view)
	m.Op(aluCmp, r10, r5, true)
	m.Jcc(condNE, view)
	m.MovRR(r10, r4) // all of it: the string itself
	m.Jmp(result)

	// One character, ASCII: the runtime's string of it.
	m.Bind(one)
	m.Load(r2, rS, e.offCtxCharStrings)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, bail)
	m.Load(r3, r4, e.offStrS)
	m.LoadIdx8(r3, r3, r9)
	m.ShiftImm(shiftLeft, r3, 4, true)
	m.Op(aluAdd, r2, r3, true)
	m.Load(r10, r2, e.offValRef)
	m.Jmp(result)

	m.Bind(empty)
	e.emitScratchOf(r2)
	m.Load(r10, r2, e.offSsEmptyStr)

	// r10, made with nothing allocated, to the keep cell.
	m.Bind(result)
	e.emitSwitchToScratch()
	e.emitStoreKeepResult(r10)
	m.Jmp(e.finishLeafReturn)

	// A view: a String of the pool, its bytes s's from the start, r9, the
	// cut's length, r11, ASCII.
	m.Bind(view)
	e.emitSwitchToScratch()
	m.Store(rS, e.offSsSaveN, r9)
	m.Store(rS, e.offSsSaveTotal, r11)
	refill, have := m.NewLabel(), m.NewLabel()
	m.Load(r7, rS, e.offSsRopePool)
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, refill)
	m.Load(r2, r7, e.offPoolCount)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condNE, have)
	m.Bind(refill)
	e.emitCallRefillImm(e.jitStrRefillRope)
	m.Load(r7, rS, e.offSsRopePool)
	m.Op(aluTest, r7, r7, true)
	m.Jcc(condE, e.bailJoin)
	m.Load(r2, r7, e.offPoolCount)
	m.Op(aluTest, r2, r2, true)
	m.Jcc(condE, e.bailJoin)
	m.Bind(have)

	// The view's bytes, through the barrier: the pool keeps the String
	// until it is taken.
	e.emitRopePoolTop(r7)
	m.Load(r2, rS, e.offSsSaveCtx)
	m.Load(r3, r2, e.offCtxGoArgs+16+e.offValRef)
	m.Load(r1, r3, e.offStrS)
	m.Load(r2, rS, e.offSsSaveN)
	m.Op(aluAdd, r1, r2, true)
	m.Lea(r0, r7, e.offStrS)
	e.emitStorePtr(r0, r1)

	// Its lengths and ASCII mark; the rest of a pool's String is zero.
	e.emitRopePoolTop(r7)
	m.Load(r2, rS, e.offSsSaveTotal)
	m.Store(r7, e.offStrS+8, r2)
	m.Store(r7, e.offStrLength, r2)
	m.MovImm(r2, 1)
	m.Store8(r7, e.offStrASCII, r2)

	// To the keep cell, then taken from the pool.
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
	m.Jmp(e.finishLeafReturn)
}

// emitSubstringArg reads argument idx of RoutineSubstring's call, whose
// number word is at the context's off, into dst as an integer: undefined,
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

// emitRopePoolTop loads the String at the top of the routines' pool of
// them into dst, rS the scratch and the pool not empty. Clobbers r2 and
// r11.
func (e *emitter) emitRopePoolTop(dst vreg) {
	m := e.m
	m.Load(dst, rS, e.offSsRopePool)
	m.Load(r11, dst, e.offPoolCount)
	m.OpImm(aluSub, r11, 1, true)
	m.Lea(r2, dst, e.offPoolObjects)
	m.LoadIdx64(dst, r2, r11)
}

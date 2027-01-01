package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"

	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

func (g *armGen) call(method bool) {
	a := g.a
	miss, tmpl, hitKind, builtin, enterFrame, leafCheck, upLeaf, leafStore, notLeaf :=
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(),
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()

	// e := &calls[C]
	a.ShiftImm(Lsr, rC, rW, 48, true)
	a.Load(r9, rCtx, ncCC)
	a.Load(rT, r9, offCCRegCalls+8)
	a.Cmp(rC, rT, true)
	a.BCond(HS, g.exit)
	a.MovImm(r8, uint64(sizeE))
	a.Mul(rC, rC, r8)
	a.Load(rT, r9, offCCRegCalls)
	a.Op(Add, rC, rT, rC, true)

	// win := &regs[A]; check win[0] is TagObject with ref == e.callee.
	g.regA(rS)
	a.Load(r9, rS, 0)
	a.Op(Eor, rT, r9, rObjBits, true)
	a.ShiftImm(Lsr, rD, rT, 32, true)
	a.Cbnz(rD, g.exit, true)
	a.MovRR32(rD, rT)
	a.LoadU32(r8, rC, offECallee)
	a.Cmp(rD, r8, false)
	a.BCond(NE, tmpl)

	// Check kind.
	a.Bind(hitKind)
	a.LoadU8(r9, rC, offEKind)
	a.TstImm(r9, uint64(regCallLeaf), false)
	a.BCond(NE, leafCheck)

	a.Bind(notLeaf)
	a.AndImm(r9, r9, uint64(^uint32(regCallOut)), false)
	a.CmpImm(r9, int64(regCallEnter), false)
	a.BCond(EQ, enterFrame)
	a.CmpImm(r9, int64(regCallThis), false)
	a.BCond(EQ, enterFrame)
	a.CmpImm(r9, int64(regCallObjThis), false)
	a.BCond(NE, builtin)
	// Verify win[1] is TagObject.
	a.Load(r8, rS, 8)
	a.Op(Eor, rT, r8, rObjBits, true)
	a.ShiftImm(Lsr, rT, rT, 32, true)
	a.Cbnz(rT, g.exit, true)
	a.B(enterFrame)

	// Builtin cached: inline Array.prototype.push/pop, str/more intrinsics,
	// genNext, and Reflect.construct, else nativeBuiltin.
	a.Bind(builtin)
	a.CmpImm(r9, int64(regCallNative), false)
	a.BCond(NE, g.exit)
	var pushFast, popFast Label
	builtinSlow := a.NewLabel()
	if method {
		var intrinsic, notPush Label
		pushFast, popFast, intrinsic, notPush = a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.LoadU8(r8, rC, offEElemOp)
		a.CmpImm(r8, int64(elemPush), false)
		a.BCond(EQ, pushFast)
		a.CmpImm(r8, int64(elemPop), false)
		a.BCond(EQ, popFast)
		a.B(intrinsic)
		g.calls = append(g.calls, func() {
			a.Bind(intrinsic)
			g.strIntrinsic(notPush, builtinSlow)
			a.Bind(notPush)
			if !g.owned {
				notNext := a.NewLabel()
				g.genNext(notNext, g.genObj)
				a.Bind(notNext)
			}
			g.reflectConstruct(builtinSlow)
		})
	} else {
		g.reflectConstruct(builtinSlow)
	}
	a.Bind(builtinSlow)
	g.lightCall(ncBuiltinFn)

	if method {
		g.calls = append(g.calls, func() {
			// Array.prototype.push (1 arg) on a clean dense array.
			a.Bind(pushFast)
			a.Ubfx(r8, rW, 8, 8)
			a.CmpImm(r8, 1, false)
			a.BCond(NE, builtinSlow)
			a.Load(rT, rCtx, ncRT)
			a.Load(rT, rT, offRtMeter)
			a.Cbnz(rT, builtinSlow, true)
			// win[1] must be a plain dense extensible writable-length ClassArray.
			a.Load(r9, rS, 8)
			a.Op(Eor, rT, r9, rObjBits, true)
			a.ShiftImm(Lsr, rD, rT, 32, true)
			a.Cbnz(rD, builtinSlow, true)
			a.MovRR32(rD, rT) // arrRef in rD
			a.Cbz(rD, builtinSlow, false)
			a.AddUxtw(r8, rCage, rD, 3) // arrPtr in r8
			a.LoadU8(rT, r8, offHdrKind)
			a.CmpImm(rT, int64(ClassArray), false)
			a.BCond(NE, builtinSlow)
			wantPush := objExtensible | objArrayLengthWritable | objHasExt
			forbidPush := objHasSparseElements | objMappedArguments | objSharedElems | objPolyProto | objElemsWatched
			a.LoadU16(rT, r8, offHdrAux16)
			a.AndImm(rT, rT, uint64(wantPush|forbidPush), false)
			a.CmpImm(rT, int64(wantPush), false)
			a.BCond(NE, builtinSlow)
			// Check prototype chain has no elements or index keys (noInheritedIndices).
			a.MovRR(rJ, r8)
			pLoop, pDone := a.NewLabel(), a.NewLabel()
			a.Bind(pLoop)
			a.LoadU32(r9, rJ, offHdrAux32)
			a.Load(rV0, rCtx, ncRT)
			a.Load(rJ, rV0, offRtShapeTable+8)
			a.Cmp(r9, rJ, true)
			a.BCond(HS, builtinSlow)
			a.Load(rV0, rV0, offRtShapeTable)
			a.LoadIdx(rV0, rV0, r9, true)
			a.Cbz(rV0, pDone, true)
			a.Load(r9, rV0, offShapeProto)
			a.MovRR32(r9, r9)
			a.Cbz(r9, pDone, false)
			a.AddUxtw(rJ, rCage, r9, 3)
			a.LoadU8(r9, rJ, offHdrKind)
			pKindOK := a.NewLabel()
			a.CmpImm(r9, int64(ClassObject), false)
			a.BCond(EQ, pKindOK)
			a.CmpImm(r9, int64(ClassArray), false)
			a.BCond(NE, builtinSlow)
			a.Bind(pKindOK)
			a.LoadU16(r9, rJ, offHdrAux16)
			a.TstImm(r9, uint64(objPolyProto), false)
			a.BCond(NE, builtinSlow)
			noExtP := a.NewLabel()
			a.TstImm(r9, uint64(objHasExt), false)
			a.BCond(EQ, noExtP)
			a.LoadU32(r9, rJ, offArrLen)
			a.Cbnz(r9, builtinSlow, false)
			a.Bind(noExtP)
			// Check proto's own shape has no index keys.
			a.LoadU32(r9, rJ, offHdrAux32)
			a.Load(rV0, rCtx, ncRT)
			a.Load(rK, rV0, offRtShapeTable+8)
			a.Cmp(r9, rK, true)
			a.BCond(HS, builtinSlow)
			a.Load(rV0, rV0, offRtShapeTable)
			a.LoadIdx(rV0, rV0, r9, true)
			a.Cbz(rV0, pDone, true)
			a.Load(r9, rV0, offShapeIndex)
			pNoIdx, pIdxOK := a.NewLabel(), a.NewLabel()
			a.Cbz(r9, pNoIdx, true)
			a.LoadU8(r9, r9, offIdxIndexKeys)
			a.Cbnz(r9, builtinSlow, false)
			a.B(pIdxOK)
			a.Bind(pNoIdx)
			a.LoadS32(r9, rV0, offShapeN)
			a.Cbnz(r9, builtinSlow, false)
			a.Bind(pIdxOK)
			a.B(pLoop)
			a.Bind(pDone)

			// Check arr.Elems: if 0, bump-alloc 4-elem ValueArray (48 bytes).
			pushAlloc, pushDone, pushBar, pushObjBar := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
			a.LoadU32(r9, r8, offArrElems)
			a.Cbz(r9, pushAlloc, false)
			a.LoadU32(rJ, r8, offArrLen)
			a.AddUxtw(rK, rCage, r9, 3)
			a.AddImm(rK, rK, -int64(heapValueArrayHdrSize), true)
			a.LoadU32(rT, rK, offVAAllocCap)
			a.Cmp(rJ, rT, false)
			a.BCond(HS, builtinSlow)
			// Store win[2] at elems[len], update InitLen and arr.Length.
			a.Load(rT, rS, 16) // val = win[2]
			a.AddLsl(rV0, rK, rJ, 3)
			a.Store(rV0, int32(heapValueArrayHdrSize), rT)
			a.AddImm(rV0, rJ, 1, false)
			a.LoadU32(rC, rK, offVAInitLen)
			skipInit := a.NewLabel()
			a.Cmp(rC, rV0, false)
			a.BCond(HS, skipInit)
			a.Store32(rK, offVAInitLen, rV0)
			a.Bind(skipInit)
			a.Store32(r8, offArrLen, rV0)
			a.Cmp(rT, rTag, true)
			a.BCond(HS, pushBar)
			a.Bind(pushDone)
			a.Ucvtf(0, rV0, true)
			g.regB(rD)
			a.StoreF(rD, 0, 0)
			g.next()

			a.Bind(pushBar)
			// Save newLen (rV0) in scr(sV1), run elemBarrier(storePtr=rK, storeRef=r9-2, idx=rJ, val=rT).
			a.Store(rCtx, scr(sV1), rV0)
			a.AddImm(r9, r9, -int64(heapValueArrayHdrSize>>3), false)
			barDone := a.NewLabel()
			g.elemBarrier(rK, r9, rJ, rT, barDone)
			a.Bind(barDone)
			a.Load(rW, rIP, 0)
			a.Load(rV0, rCtx, scr(sV1))
			a.B(pushDone)

			a.Bind(pushAlloc)
			// Bump-alloc 48-byte ValueArray (AllocCap=4, InitLen=1) for empty [].
			const pushInitCap = 4
			const pushVASize = 16 + pushInitCap*8
			a.Load(rK, rCtx, ncHeapCursor)
			a.Load(rC, rK, 0) // cur
			a.Load(rT, rCtx, ncHeapLimit)
			a.Load(rT, rT, 0) // lim
			a.Op(Sub, rT, rT, rC, true)
			a.CmpImm(rT, pushVASize, true)
			a.BCond(LO, builtinSlow)
			a.AddImm(rT, rC, pushVASize, true)
			a.Store(rK, 0, rT)
			a.Op(Sub, rV0, rC, rCage, true)
			a.ShiftImm(Lsr, rV0, rV0, 3, true) // vaRef
			vaHdr0 := uint64(heapKindValueArray) | uint64(heapColorYoung|heapFlagLogged)<<8
			a.MovImm(rT, vaHdr0)
			a.Store(rC, 0, rT)
			vaHdr1 := uint64(pushInitCap) | uint64(1)<<32 // AllocCap=4, InitLen=1
			a.MovImm(rT, vaHdr1)
			a.Store(rC, 8, rT)
			a.Load(rT, rS, 16) // win[2]
			a.Store(rC, 16, rT)
			a.AddImm(rT, rV0, 2, false)
			a.Store32(r8, offArrElems, rT)
			a.MovImm(rT, 1)
			a.Store32(r8, offArrLen, rT)
			// Object barrier if arr (r8, ref in rD) is old (FlagLogged == 0).
			a.LoadU8(rT, r8, offHdrFlags)
			a.TstImm(rT, uint64(heapFlagLogged), false)
			a.BCond(EQ, pushObjBar)
			pushOne := a.NewLabel()
			a.Bind(pushOne)
			a.Load(r9, rCtx, ncOne)
			g.regB(rD)
			a.Store(rD, 0, r9)
			g.next()

			a.Bind(pushObjBar)
			objBarRet := a.NewLabel()
			g.callRememberObj(rD, objBarRet)
			a.Bind(objBarRet)
			a.Load(rW, rIP, 0)
			a.B(pushOne)

			// Array.prototype.pop (0 args) on a non-empty dense array.
			a.Bind(popFast)
			a.Ubfx(r8, rW, 8, 8)
			a.Cbnz(r8, builtinSlow, false)
			a.Load(rT, rCtx, ncRT)
			a.Load(rT, rT, offRtMeter)
			a.Cbnz(rT, builtinSlow, true)
			a.Load(r9, rS, 8)
			a.Op(Eor, rT, r9, rObjBits, true)
			a.ShiftImm(Lsr, rD, rT, 32, true)
			a.Cbnz(rD, builtinSlow, true)
			a.MovRR32(rD, rT)
			a.Cbz(rD, builtinSlow, false)
			a.AddUxtw(r8, rCage, rD, 3)
			a.LoadU8(rT, r8, offHdrKind)
			a.CmpImm(rT, int64(ClassArray), false)
			a.BCond(NE, builtinSlow)
			wantPop := objArrayLengthWritable | objHasExt
			forbidPop := objHasSparseElements | objMappedArguments | objSharedElems
			a.LoadU16(rT, r8, offHdrAux16)
			a.AndImm(rT, rT, uint64(wantPop|forbidPop), false)
			a.CmpImm(rT, int64(wantPop), false)
			a.BCond(NE, builtinSlow)
			a.LoadU32(r9, r8, offArrElems)
			a.Cbz(r9, builtinSlow, false)
			a.LoadU32(rJ, r8, offArrLen)
			a.Cbz(rJ, builtinSlow, false)
			a.AddImm(rJ, rJ, -1, false)
			a.AddUxtw(rK, rCage, r9, 3)
			a.AddLsl(rK, rK, rJ, 3)
			a.Load(r9, rK, 0)
			a.Load(rT, rCtx, ncHole)
			a.Cmp(r9, rT, true)
			a.BCond(EQ, builtinSlow)
			a.Load(rT, rCtx, ncUndef)
			a.Store(rK, 0, rT)
			a.Store32(r8, offArrLen, rJ)
			g.regB(rD)
			a.Store(rD, 0, r9)
			g.next()
		})
	}

	g.calls = append(g.calls, func() {
		a.Bind(leafCheck)
		a.Load(r8, rC, offERC)
		a.LoadU8(rD, r8, offRCLeaf)
		a.CmpImm(rD, int64(regLeafCode), false)
		a.BCond(EQ, upLeaf)
		a.CmpImm(rD, int64(regLeafArg), false)
		enterLeaf := a.NewLabel()
		thisLeaf := enterLeaf
		if g.leaves() {
			thisLeaf = upLeaf
		}
		a.BCond(LO, thisLeaf)
		a.Load(r9, r8, offRCLeafVal)
		a.BCond(NE, leafStore)
		a.Load(r9, rCtx, ncUndef)
		a.LoadS32(rD, r8, offRCLeafArg)
		a.Ubfx(r8, rW, 8, 8)
		a.Cmp(rD, r8, true)
		a.BCond(GE, leafStore)
		a.AddLsl(rT, rS, rD, 3)
		a.Load(r9, rT, 16)
		a.Bind(leafStore)
		g.regB(rD)
		a.Store(rD, 0, r9)
		g.next()

		a.Bind(upLeaf)
		a.LoadS32(rD, r8, offRCLeafUp)
		a.SubsImm(rD, rD, 1, true)
		mathLeaf := enterLeaf
		if g.leaves() {
			mathLeaf = a.NewLabel()
			g.late = append(g.late, func() { g.binaryLeaf(mathLeaf, enterLeaf) })
		}
		a.BCond(LT, mathLeaf)
		a.LoadU32(r9, rC, offECallee)
		g.refToPtr(r9, r9, rT)
		a.AddLsl(r9, r9, rD, 2)
		a.LoadU32(rD, r9, heap.FunctionHdrSize)
		a.Cbz(rD, g.exit, false)
		g.refToPtr(r9, rD, r8)
		a.LoadU32(rD, r9, offHdrAux32)
		g.refToPtr(r9, rD, r8)
		a.Load(r9, r9, 0)
		a.B(leafStore)

		a.Bind(enterLeaf)
		a.LoadU8(r9, rC, offEKind)
		a.AndImm(r9, r9, uint64(^uint32(regCallOut|regCallLeaf)), false)
		a.B(notLeaf)

		// Same-template closure check: if win[0] (oRef in rD) is a plain closure
		// of the cached closureCode/regCode/realm, update e.callee & e.cl and enter.
		a.Bind(tmpl)
		if method {
			throughL := a.NewLabel()
			a.LoadU8(r8, rC, offEKind)
			a.TstImm(r8, uint64(regCallThrough), false)
			a.BCond(NE, throughL)
			g.outOfLine(func() {
				a.Bind(throughL)
				g.through()
			})
		}
		a.Cbz(rD, miss, false)
		a.LoadU8(r8, rC, offEKind)
		a.AndImm(r8, r8, uint64(^uint32(regCallOut|regCallLeaf)&0xff), false)
		a.CmpImm(r8, int64(regCallEnter), false)
		a.BCond(LO, miss)
		a.CmpImm(r8, int64(regCallObjThis), false)
		a.BCond(HI, miss)
		g.refToPtr(r9, rD, r8)
		a.LoadU8(r8, r9, offHdrKind)
		a.CmpImm(r8, int64(ClassFunction), false)
		a.BCond(NE, miss)
		a.Load(r9, r9, offFuncExtern)
		a.Cbz(r9, miss, true)
		a.Load(r8, r9, offESData)
		a.Load(rT, rCtx, ncFuncType)
		a.Cmp(r8, rT, true)
		a.BCond(NE, miss)
		a.Load(r9, r9, offESData+8)
		a.LoadU8(r8, r9, offFDBound)
		a.Cbnz(r8, miss, false)
		a.LoadU8(r8, r9, offFDArrow)
		a.Cbnz(r8, miss, false)
		a.Load(r8, r9, offFDExtra)
		a.Cbnz(r8, miss, true)
		a.Load(r9, r9, offFDClosure)
		a.Cbz(r9, miss, true)
		a.Load(r8, rC, offECl)
		a.Cbz(r8, miss, true)
		a.Load(rT, r9, offClCode)
		a.Load(rJ, r8, offClCode)
		a.Cmp(rT, rJ, true)
		a.BCond(NE, miss)
		a.Load(rT, r9, offClRealm)
		a.Load(rJ, r8, offClRealm)
		a.Cmp(rT, rJ, true)
		a.BCond(NE, miss)
		a.Load(rT, r9, offClCode)
		a.Load(rJ, rCtx, ncCCBase)
		a.Op(Add, rT, rT, rJ, true)
		a.Load(rT, rT, offCCReg)
		a.Load(rJ, rC, offERC)
		a.Cmp(rT, rJ, true)
		a.BCond(NE, miss)
		// Match. The entry takes the closure only in a template that the next
		// minor collection looks through: the first since the last one goes
		// to Go, which lists the template (regCallsHold).
		a.Load(rT, rCtx, ncCl)
		a.Load(rT, rT, offClCode)
		a.Load(rJ, rCtx, ncCCBase)
		a.Op(Add, rT, rT, rJ, true)
		a.LoadU8(rT, rT, ccRel(off("closureCode.regCallsYoung")))
		a.Cbz(rT, miss, false)
		// Update e.callee = oRef, e.cl = cl (via ptrStore), then retry hitKind.
		a.Store32(rC, offECallee, rD)
		a.Store(rCtx, scr(sE), rC)
		a.Store(rCtx, scr(sWin), rS)
		a.AddImm(rW, rC, int64(offECl), true)
		a.MovRR(rC, r9)
		g.ptrStore()
		a.Load(rC, rCtx, scr(sE))
		a.Load(rS, rCtx, scr(sWin))
		a.Load(rW, rIP, 0)
		a.B(hitKind)

		a.Bind(miss)
		g.storeImm(rCtx, ncMiss, 1)
		a.B(g.exit)
	})

	jitCall := a.NewLabel()
	a.Bind(enterFrame)
	g.enter(enterCall, jitCall)
	g.outOfLine(func() {
		a.Bind(jitCall)
		g.bridgeCall()
		g.lightCall(ncJITCallFn)
	})
}

// lightCall calls the Go handler at nativeCtx offset fn via nativeCallH without
// leaving the native loop when ncTopOK is set, or exits to Go otherwise.
func (g *armGen) lightCall(fn int32) { g.lightCallW(fn, false) }

// lightCallW is lightCall, keeping rW as given when given is true (used by
// through() when invoking a builtin via Function.prototype.call with adjusted A/X).
func (g *armGen) lightCallW(fn int32, given bool) {
	a := g.a
	a.Load(rT, rCtx, ncTopOK)
	a.Cbz(rT, g.exit, true)
	if given {
		a.Store(rCtx, scr(sV0), rW)
	}
	g.exitState()
	if given {
		a.Load(rW, rCtx, scr(sV0))
	}
	a.Load(rD, rCtx, ncRT)
	a.Store(rD, offRtBackEdges, rBud)
	a.Adr(r8, g.exitAfter)
	a.Store(rCtx, ncAfter, r8)
	// nativeBuiltin/nativeJITCall(st.regs, w, pc, st): w in rC, pc in rD.
	a.MovRR(rD, rC)
	a.MovRR(rC, rW)
	a.Load(rS, rCtx, ncTop)
	a.Load(rW, rS, offStRegs)
	a.Load(rFn, rCtx, fn)
	a.Load(rJ, rCtx, ncCallH)
	a.Br(rJ)
}

// enter enters a cached callee in rC with window in rS, kind in r9, and
// instruction word (argc in bits 8..15) in rW. Supports plain, owned,
// bridging, in-place, jitting, and linking modes.
func (g *armGen) enter(mode int, jitCall Label) {
	a := g.a
	bail := g.exit
	if g.jitting {
		bail = jitCall
	}
	if !g.bridging && !g.jitting && !g.inPlace {
		a.Load(r8, rC, offECl)
		a.Load(rD, r8, offClCode)
		a.Load(rT, rCtx, ncCCBase)
		a.Op(Add, rD, rD, rT, true)
		a.LoadU8(rT, rD, offCCJITEnters)
		a.Cbnz(rT, jitCall, false)
	}
	a.Load(rD, rC, offERC)
	ctorMode := mode == enterNew || mode == enterSuper || mode == enterReflect
	if !ctorMode {
		a.LoadU8(rT, rD, offRCNewTarget)
		a.Cbnz(rT, bail, false)
	}

	a.Store(rCtx, scr(sE), rC)
	a.Store(rCtx, scr(sWin), rS)
	a.Store(rCtx, scr(sRC), rD)
	a.Store(rCtx, scr(sKind), r9)

	// argc: already stored in sArgc by through/applyW/superW/reflect, else X(w).
	if mode != enterThrough && mode != enterApply && mode != enterSuper && mode != enterReflect {
		a.Ubfx(r8, rW, 8, 8)
		a.Store(rCtx, scr(sArgc), r8)
	}

	// base = (win - r.stack.ptr)/8; top = base + rc.numRegs.
	a.Load(r9, rCtx, ncRT)
	a.Load(r8, r9, offRtStack)
	a.Op(Sub, rC, rS, r8, true)
	a.ShiftImm(Lsr, rC, rC, 3, true)
	a.Store(rCtx, scr(sBase), rC)
	a.LoadS32(r8, rD, offRCNumRegs)
	a.Op(Add, rC, rC, r8, true)
	a.Store(rCtx, scr(sTop), rC)

	// Check top <= r.stackEnd.
	a.Load(r8, r9, offRtStackEnd)
	a.Cmp(rC, r8, true)
	a.BCond(HI, bail)

	// Check frameDepth < maxFrames and interrupt > 1.
	a.Load(rC, r9, offRtFrameDepth)
	a.Load(rT, r9, offRtMaxFrames)
	a.Cmp(rC, rT, true)
	a.BCond(GE, bail)
	a.Load(r8, r9, offRtInterrupt)
	a.CmpImm(r8, 1, true)
	a.BCond(LE, bail)

	frameless := g.bridging
	if !frameless {
		// Check frame block room and compute nf = &r.cur[off] (or otherBlock).
		other, slot := a.NewLabel(), a.NewLabel()
		a.Load(r8, r9, offRtFrameBase)
		a.Op(Sub, rC, rC, r8, true)
		a.Load(rT, r9, offRtCur+8)
		a.Cmp(rC, rT, true)
		a.BCond(HS, other)
		a.MovImm(r8, uint64(sizeFrame))
		a.Mul(rC, rC, r8)
		a.Load(rT, r9, offRtCur)
		a.Op(Add, rC, rT, rC, true)
		a.Bind(slot)
		a.Store(rCtx, scr(sNF), rC)
		g.outOfLine(func() { g.otherBlock(other, slot, bail) })
	}

	// If !rc.args: if argc > rc.keep, exit only under WithNodeQuirks (regKeepWindow).
	// If rc.args (or ctorMode): verify nf has no stale fields (when !frameless) and
	// argStack has room when rc.args != 0. What keeps no arguments, as most calls
	// do, falls through to the commit point.
	stale := func() {
		a.Load(rT, rC, offFThisRef)
		a.Cbnz(rT, bail, true)
		a.Load(rT, rC, offFWith)
		a.Cbnz(rT, bail, true)
		a.LoadU32(rT, rC, offFEvalVars)
		a.Cbnz(rT, bail, false)
		a.Load(rT, rC, offFNative+8)
		a.Cbnz(rT, bail, true)
	}
	argsPre, manyArgs, keepDone, setUp, commit := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	if ctorMode && !frameless {
		stale()
	}
	a.LoadU8(rT, rD, offRCArgs)
	a.Cbnz(rT, argsPre, false)
	a.Load(r8, rCtx, scr(sArgc))
	a.LoadU16(rT, rD, offRCKeep)
	a.Cmp(r8, rT, true)
	a.BCond(GT, manyArgs)
	a.Bind(keepDone)
	g.outOfLine(func() {
		a.Bind(manyArgs)
		a.LoadU8(rT, r9, offRtNodeQuirks)
		a.Cbnz(rT, bail, false)
		a.B(keepDone)
	})
	if ctorMode || frameless {
		a.Store(rCtx, scr(sI), ZR)
	}

	// setUpFrame populates nf where rc.args != 0 or mode == enterNew, its
	// arguments' copy in sI, and leaves rS = win, rD = rc and r9 = rt.
	setUpFrame := func() {
		// nf.cl = e.cl (ptrStore: slot in rW, ptr in rC).
		a.Load(rW, rCtx, scr(sNF))
		if offFCl != 0 {
			a.AddImm(rW, rW, int64(offFCl), true)
		}
		a.Load(rC, rCtx, scr(sE))
		a.Load(rC, rC, offECl)
		g.ptrStore()
		// nf.args.ptr = scr(sI).
		a.Load(rW, rCtx, scr(sNF))
		a.AddImm(rW, rW, int64(offFArgs), true)
		a.Load(rC, rCtx, scr(sI))
		g.ptrStore()
		// nf.locals.ptr = win + 16.
		a.Load(rW, rCtx, scr(sNF))
		a.AddImm(rW, rW, int64(offFLocals), true)
		a.Load(rC, rCtx, scr(sWin))
		a.AddImm(rC, rC, 16, true)
		g.ptrStore()
		if ctorMode {
			// nf.thisRef = scr(sThisRef); ctx.thisRef = nil.
			a.Load(rW, rCtx, scr(sNF))
			a.AddImm(rW, rW, int64(offFThisRef), true)
			a.Load(rC, rCtx, scr(sThisRef))
			g.ptrStore()
			a.AddImm(rW, rCtx, int64(ncThisRef), true)
			a.MovImm(rC, 0)
			g.ptrStore()
		}
		// Reload nf, rc, winReg and fill non-pointer fields of nf.
		a.Load(rC, rCtx, scr(sNF))
		a.Load(rD, rCtx, scr(sRC))
		a.Load(rS, rCtx, scr(sWin))
		if ctorMode {
			// Only record args len when rc.args != 0 (otherwise 0).
			a.MovImm(r8, 0)
			a.LoadU8(rT, rD, offRCArgs)
			argsLenDone := a.NewLabel()
			a.Cbz(rT, argsLenDone, false)
			a.Load(r8, rCtx, scr(sArgc))
			a.Bind(argsLenDone)
		} else {
			a.Load(r8, rCtx, scr(sArgc))
		}
		a.Store(rC, offFArgs+8, r8)
		a.Store(rC, offFArgs+16, r8)
		a.LoadS32(r8, rD, offRCParams)
		a.Store(rC, offFLocals+8, r8)
		a.Store(rC, offFLocals+16, r8)
		a.Load(r8, rCtx, scr(sE))
		a.LoadU32(r8, r8, offECallee)
		a.Store32(rC, offFCallee, r8)
		a.Load(r8, rCtx, scr(sBase))
		a.Store(rC, offFBase, r8)
		if ctorMode {
			// nf.this = win[1], nf.newTarget = win[0] (or scr(sNewTgt) for super/reflect).
			a.Load(r8, rS, 8)
			a.Store(rC, offFThis, r8)
			if mode == enterSuper || mode == enterReflect {
				a.Load(r8, rCtx, scr(sNewTgt))
			} else {
				a.Load(r8, rS, 0)
			}
			a.Store(rC, offFNewTgt, r8)
		} else {
			a.Load(r8, rCtx, ncUndef)
			a.Store(rC, offFThis, r8)
			a.Store(rC, offFNewTgt, r8)
		}
		a.Load(r9, rCtx, ncRT)
	}
	if ctorMode && !frameless {
		a.Bind(setUp)
		setUpFrame()
	}

	g.outOfLine(func() {
		a.Bind(argsPre)
		if !frameless && !ctorMode {
			stale()
		}
		argsRoom, argsCopied := a.NewLabel(), a.NewLabel()
		a.Load(r8, rCtx, scr(sArgc))
		a.Cbz(r8, argsRoom, true)
		a.Load(rT, r9, offRtArgStack+8)
		a.Op(Add, rT, rT, r8, true)
		a.Load(rJ, r9, offRtArgStack+16)
		a.Cmp(rT, rJ, true)
		a.BCond(HI, bail)
		a.Bind(argsRoom)

		// No exits past here: copy argc args to r.argStack before the locals
		// are zeroed, saving old len in sKa (for bridgeIn) and args ptr in sI
		// (preserving sV0/sThisRef for enterNew).
		a.Store(rCtx, scr(sI), ZR)
		a.Load(rT, r9, offRtArgStack+8)
		a.Store(rCtx, scr(sKa), rT)
		a.Cbz(r8, argsCopied, true)
		a.Load(rC, r9, offRtArgStack)
		a.AddLsl(rC, rC, rT, 3)
		a.Store(rCtx, scr(sI), rC)
		a.Op(Add, rT, rT, r8, true)
		a.Store(r9, offRtArgStack+8, rT)
		a.MovImm(rT, 0)
		copyLoop := a.NewLabel()
		a.Bind(copyLoop)
		a.AddLsl(rJ, rS, rT, 3)
		a.Load(r9, rJ, 16)
		a.AddLsl(rJ, rC, rT, 3)
		a.Store(rJ, 0, r9)
		a.AddImm(rT, rT, 1, true)
		a.Cmp(rT, r8, true)
		a.BCond(LO, copyLoop)
		a.Load(r9, rCtx, ncRT)
		a.Bind(argsCopied)

		switch {
		case frameless:
		case ctorMode:
			a.B(setUp)
			return
		default:
			setUpFrame()
			framedDone := a.NewLabel()
			a.Load(r8, rCtx, ncDepth)
			a.Load(rT, rCtx, ncFramed)
			a.Cmp(r8, rT, true)
			a.BCond(NE, framedDone)
			g.incMem(rCtx, ncFramed, 1)
			a.Bind(framedDone)
		}
		a.B(commit)
	})

	// --- Commit point ---
	a.Bind(commit)
	g.incMem(r9, offRtInterrupt, -1)

	// The caller's pc + 1 on its Go frame, which a stack trace reads: a
	// level's call's from its description, as amd64's.
	if g.jitting {
		a.Load(rT, rCtx, off("nativeCtx.jitL"))
		a.Load(rT, rT, abi.OffGoState)
		a.LoadU32(rT, rT, offGoCallPC)
	} else {
		a.Load(rT, rCtx, ncCodeBase)
		a.Op(Sub, rT, rIP, rT, true)
		a.ShiftImm(Lsr, rT, rT, 3, true)
	}
	a.AddImm(rT, rT, 1, true)
	a.Load(r8, rCtx, ncNF)
	a.Store32(r8, offFPC, rT)

	// Update stackTop / stackHigh.
	a.Load(rT, rCtx, scr(sTop))
	a.Load(r8, r9, offRtStackTop)
	a.Cmp(rT, r8, true)
	topOK, high, this, thisOK := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.BCond(LE, topOK)
	a.Store(r9, offRtStackTop, rT)
	a.Load(r8, r9, offRtStackHigh)
	a.Cmp(rT, r8, true)
	a.BCond(GT, high)
	a.Bind(topOK)

	// If kind == regCallThis, win[1] = e.this.
	a.Load(r8, rCtx, scr(sKind))
	a.CmpImm(r8, int64(regCallThis), false)
	a.BCond(EQ, this)
	a.Bind(thisOK)
	g.outOfLine(func() {
		a.Bind(high)
		a.Store(r9, offRtStackHigh, rT)
		a.B(topOK)
		a.Bind(this)
		a.Load(rT, rCtx, scr(sE))
		a.Load(rT, rT, offEThis)
		a.Store(rS, 8, rT)
		a.B(thisOK)
	})

	// Zero-init missing params + locals to Undefined.
	a.Load(r8, rCtx, scr(sArgc))
	a.LoadS32(rT, rD, offRCParams)
	past, minOK, initLoop, initDone := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Cmp(r8, rT, true)
	a.BCond(GT, past)
	a.Bind(minOK)
	a.LoadS32(r9, rD, offRCInits)
	a.Op(Add, rT, rT, r9, true)
	a.Cmp(r8, rT, true)
	a.BCond(LT, initLoop)
	a.Bind(initDone)
	g.outOfLine(func() {
		a.Bind(past)
		a.MovRR(r8, rT)
		a.B(minOK)
		a.Bind(initLoop)
		a.Load(r9, rCtx, ncUndef)
		again := a.NewLabel()
		a.Bind(again)
		a.AddLsl(rJ, rS, r8, 3)
		a.Store(rJ, 16, r9)
		a.AddImm(r8, r8, 1, true)
		a.Cmp(r8, rT, true)
		a.BCond(LT, again)
		a.B(initDone)
	})

	// Write 4-slot nativeRecord below winReg.
	switch {
	case g.linking:
		a.Adr(rT, g.linkBackL)
	case g.jitting:
		a.Adr(rT, g.jitBackL)
	case g.owned:
		a.Load(rT, rCtx, off("nativeCtx.blRet"))
	case mode == enterApply:
		a.Adr(rT, g.contA)
	case mode == enterSuper:
		a.Adr(rT, g.contSuper)
	default:
		a.Adr(rT, g.contB)
	}
	a.Store(rS, recRet, rT)
	a.Load(rT, rCtx, ncCl)
	a.Store(rS, recClos, rT)
	a.Store(rS, recPC, rIP)
	a.Store(rS, recBase, rRegs)

	if frameless {
		// Bridge entry: record levelKept / levelCtor, leave win in rRegs,
		// and jump to bridgeIn (marking jitCall if jitting).
		keptDone := a.NewLabel()
		a.MovImm(rC, 0)
		a.LoadU8(rT, rD, offRCArgs)
		a.Cbz(rT, keptDone, false)
		a.Load(rC, rCtx, scr(sArgc))
		a.AddImm(rC, rC, 1, true)
		a.Bind(keptDone)
		a.Store(rCtx, off("nativeCtx.levelKept"), rC)
		if ctorMode {
			g.storeImm(rCtx, off("nativeCtx.levelCtor"), 1)
		} else {
			a.Store(rCtx, off("nativeCtx.levelCtor"), ZR)
		}
		a.MovRR(rRegs, rS)
		if g.jitting {
			g.jitMark()
		}
		g.bridgeEnter()
		return
	}

	// Increment frameDepth / frameHigh and mark nf.regKind.
	a.Load(rC, rCtx, scr(sNF))
	a.Load(r9, rCtx, ncRT)
	a.Load(rT, r9, offRtFrameDepth)
	a.AddImm(rT, rT, 1, true)
	a.Store(r9, offRtFrameDepth, rT)
	a.Load(r8, r9, offRtFrameHigh)
	a.Cmp(rT, r8, true)
	fhUp, fhOK := a.NewLabel(), a.NewLabel()
	a.BCond(GT, fhUp)
	a.Bind(fhOK)
	g.outOfLine(func() {
		a.Bind(fhUp)
		a.Store(r9, offRtFrameHigh, rT)
		a.B(fhOK)
	})
	switch {
	case mode == enterSuper:
		a.MovImm(rT, uint64(regFrameSuper))
	case ctorMode:
		a.MovImm(rT, uint64(regFrameConstruct))
	default:
		// regFrameEnter where rc.args, a bool, says so.
		if regFrameEnter != regFrameCall+1 {
			panic("nativegen: regFrameEnter is not regFrameCall's next")
		}
		a.LoadU8(rT, rD, offRCArgs)
		a.AddImm(rT, rT, int64(regFrameCall), false)
	}
	a.Store8(rC, offFRegKind, rT)
	a.Store32(rC, offFPC, ZR)
	a.Store(rC, offFOpenUp+8, ZR)

	// Switch context & pinned registers to callee.
	if ctorMode {
		framedDone := a.NewLabel()
		a.Load(r8, rCtx, ncDepth)
		a.Load(rT, rCtx, ncFramed)
		a.Cmp(r8, rT, true)
		a.BCond(NE, framedDone)
		g.incMem(rCtx, ncFramed, 1)
		a.Bind(framedDone)
	}
	g.incMem(rCtx, ncDepth, 1)
	g.incMem(rCtx, ncMade, 1)
	a.Store(rCtx, ncTopOK, ZR)
	a.Store(rCtx, ncNF, rC)
	a.Store(rCtx, ncRC, rD)
	a.Load(rT, rCtx, scr(sE))
	a.Load(r8, rT, offECl)
	a.Store(rCtx, ncCl, r8)
	a.Load(r8, r8, offClCode)
	a.Load(rT, rCtx, ncCCBase)
	a.Op(Add, r8, r8, rT, true)
	a.Store(rCtx, ncCC, r8)
	a.MovImm(rIC, 0)
	a.Load(rT, r8, offCCIC+8)
	noIC := a.NewLabel()
	a.Cbz(rT, noIC, true)
	a.Load(rIC, r8, offCCIC)
	a.Bind(noIC)
	a.Store(rCtx, ncIC, rIC)
	a.LoadS32(r8, rD, offRCLocals)
	a.ShiftImm(Lsl, r8, r8, 3, true)
	a.Op(Sub, rRegs, rS, r8, true)
	a.Store(rCtx, ncRegs, rRegs)
	a.Load(rIP, rD, offRCCode)
	a.Store(rCtx, ncCodeBase, rIP)

	switch {
	case g.jitting:
		g.jitEnter()
	case g.inPlace:
		g.inPlaceIn()
	case g.owned:
		noCode := a.NewLabel()
		a.Load(rJ, rCtx, ncCC)
		a.Load(rJ, rJ, ccRel(off("closureCode.jitBLEntry")))
		a.Cbz(rJ, noCode, true)
		a.Load(rTab, rCtx, off("nativeCtx.disp"))
		a.Load(rTab, rTab, off("nativeTable.addr"))
		a.Load(rTab, rTab, 8*int32(blSlotBL()))
		a.Store(rCtx, ncTable, rTab)
		a.Br(rJ)
		a.Bind(noCode)
		a.Load(rTab, rCtx, off("nativeCtx.disp"))
		a.Load(rTab, rTab, off("nativeTable.addr"))
		a.Store(rCtx, ncTable, rTab)
		g.dispatch()
	default:
		g.dispatch()
	}
}

func (g *armGen) ret(undef bool) {
	a := g.a
	baseRet := a.NewLabel()
	if undef {
		a.Load(rV0, rCtx, ncUndef)
	} else {
		g.regA(rD)
		a.Load(rV0, rD, 0)
	}

	a.Load(rT, rCtx, ncDepth)
	a.Cbz(rT, baseRet, true)

	a.Load(rS, rCtx, ncNF)
	a.LoadU8(rC, rS, offFRegKind)
	checkOpen, closeUps, popEnter, popFrame, ctorCheck, superCheck :=
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	// A plain call's frame falls through to popFrame.
	notCall := a.NewLabel()
	a.CmpImm(rC, int64(regFrameCall), false)
	a.BCond(NE, notCall)
	a.Load(rT, rS, offFOpenUp+8)
	a.Cbnz(rT, closeUps, true)

	g.late = append(g.late, func() {
		a.Bind(notCall)
		a.CmpImm(rC, int64(regFrameEnter), false)
		a.BCond(EQ, checkOpen)
		a.CmpImm(rC, int64(regFrameConstruct), false)
		a.BCond(EQ, ctorCheck)
		a.CmpImm(rC, int64(regFrameSuper), false)
		a.BCond(EQ, superCheck)
		a.CmpImm(rC, int64(regFrameGenStep), false)
		a.BCond(EQ, g.genRet)
		a.B(g.exit)

		a.Bind(superCheck)
		g.superRet(undef)
		a.Bind(ctorCheck)
		// Derived constructor (nf.thisRef != nil): returning non-object leaves to Go.
		plainCtor, haveObj := a.NewLabel(), a.NewLabel()
		a.Load(rT, rS, offFThisRef)
		a.Cbz(rT, plainCtor, true)
		if undef {
			a.B(g.exit)
		} else {
			a.Load(rT, rCtx, ncObjBits)
			a.Op(Eor, rT, rV0, rT, true)
			a.ShiftImm(Lsr, rT, rT, 32, true)
			a.Cbnz(rT, g.exit, true)
		}
		// Clear nf.thisRef (and thisBinding.value if cellThis) before returning.
		a.Store(rCtx, scr(sV0), rV0)
		a.Load(r8, rCtx, ncRC)
		a.LoadU8(r9, r8, off("regCode.cellThis"))
		noCell := a.NewLabel()
		a.Cbz(r9, noCell, false)
		a.Load(rW, rS, offFThisRef)
		a.Load(r8, rCtx, ncUndef)
		a.Store(rW, off("thisBinding.value"), r8)
		a.Bind(noCell)
		a.AddImm(rW, rS, int64(offFThisRef), true)
		a.MovImm(rC, 0)
		g.ptrStore()
		a.Load(rV0, rCtx, scr(sV0))
		a.Load(rS, rCtx, ncNF)
		a.Bind(plainCtor)
		// Non-object return from a base constructor returns win[1] (this).
		if !undef {
			a.Load(rT, rCtx, ncObjBits)
			a.Op(Eor, rT, rV0, rT, true)
			a.ShiftImm(Lsr, rT, rT, 32, true)
			a.Cbz(rT, haveObj, true)
		}
		a.Load(rD, rCtx, ncRC)
		a.LoadS32(rC, rD, offRCLocals)
		a.AddLsl(r8, rRegs, rC, 3)
		a.Load(rV0, r8, 8)
		a.Bind(haveObj)
		a.MovImm(rC, uint64(regFrameEnter))
		a.Store8(rS, offFRegKind, rC)

		a.Bind(checkOpen)
		a.Load(rT, rS, offFOpenUp+8)
		a.Cbnz(rT, closeUps, true)

		a.Bind(popEnter)
		a.LoadU8(rC, rS, offFRegKind)
		a.CmpImm(rC, int64(regFrameEnter), false)
		a.BCond(NE, popFrame)

		// regFrameEnter: pop r.argStack.len -= len(nf.args) and clear nf.args len/cap
		// without ptrStore (r.argStack holds non-pointer 8-byte Values; nativeMakeCall
		// clears f.args when materializing regFrameCall).
		a.Load(r8, rS, offFArgs+8)
		a.Load(rD, rCtx, ncRT)
		a.Load(rC, rD, offRtArgStack+8)
		a.Op(Sub, rC, rC, r8, true)
		a.Store(rD, offRtArgStack+8, rC)
		a.Store(rS, offFArgs+8, ZR)
		a.Store(rS, offFArgs+16, ZR)
		a.B(popFrame)
	})

	a.Bind(popFrame)
	a.Store8(rS, offFRegKind, ZR)
	a.Load(r8, rCtx, ncRT)
	g.incMem(r8, offRtFrameDepth, -1)

	a.Load(rD, rCtx, ncRC)
	a.LoadS32(rC, rD, offRCLocals)
	a.AddLsl(r8, rRegs, rC, 3)

	a.Load(rC, rCtx, ncDepth)
	a.AddImm(rC, rC, -1, true)
	a.Store(rCtx, ncDepth, rC)
	a.Load(rT, rCtx, ncFramed)
	a.Cmp(rC, rT, true)
	frOK := a.NewLabel()
	a.BCond(GE, frOK)
	a.Store(rCtx, ncFramed, rC)
	a.Bind(frOK)
	a.Store(rCtx, ncTopOK, ZR)

	// Unified continuation ABI (matching MIR returnTail):
	// r8 = ended window, rC = caller window, r9 = 0 (not a JIT level),
	// rV0 = return Value, branch to [r8 + recRet].
	a.Load(rC, r8, recBase)
	a.MovImm(r9, 0)
	a.Load(rJ, r8, recRet)
	a.Br(rJ)

	a.Bind(baseRet)
	a.Store(rCtx, scr(sV0), rV0)
	g.storeImm(rCtx, ncRetDone, 1)
	a.Store(rCtx, ncBudget, rBud)
	a.Ret()

	// Out-of-line: close all open upvalues on nf (Heap.CloseCell) and return to popEnter.
	g.late = append(g.late, func() {
		a.Bind(closeUps)
		a.Store(rCtx, scr(sV0), rV0)
		a.Store(rCtx, scr(sEnd), rT)
		a.Load(rC, rS, offFOpenUp)
		a.Store(rCtx, scr(sI), rC)
		a.Store(rCtx, scr(sSaved), ZR)
		loop, nextUp, doneUp := a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.Bind(loop)
		a.Load(rW, rCtx, scr(sSaved))
		a.Load(rT, rCtx, scr(sEnd))
		a.Cmp(rW, rT, true)
		a.BCond(HS, doneUp)
		a.Load(rC, rCtx, scr(sI))
		a.AddLsl(rC, rC, rW, 2)
		a.LoadU32(rD, rC, 0) // cellRef
		a.Cbz(rD, nextUp, false)
		g.refToPtr(rS, rD, r8) // cellPtr in rS
		a.LoadU16(r8, rS, offHdrAux16)
		a.TstImm(r8, uint64(heapCellOpen), false)
		a.BCond(EQ, nextUp)
		a.LoadU32(rC, rS, offHdrAux32)
		g.refToPtr(rC, rC, r8)
		a.Load(r9, rC, 0)
		a.Store(rS, offCellValue, r9)
		a.AddImm(rC, rD, 1, false)
		a.Store32(rS, offHdrAux32, rC)
		a.LoadU16(r8, rS, offHdrAux16)
		a.AndImm(r8, r8, uint64(^uint16(heapCellOpen)), false)
		a.Store16(rS, offHdrAux16, r8)
		g.objBarrier(rS, rD, r9, nextUp)
		a.Bind(nextUp)
		g.incMem(rCtx, scr(sSaved), 1)
		a.B(loop)
		a.Bind(doneUp)
		a.Load(rS, rCtx, ncNF)
		a.Store(rS, offFOpenUp+8, ZR)
		a.Load(rV0, rCtx, scr(sV0))
		a.B(popEnter)
	})
}

// contIn unpacks the unified continuation ABI: rV0 holds the 8-byte return
// Value, r8 the ended window, rC the caller's window, and r9 the ended JIT
// level's context (0 when returning from an interpreter frame). When after !=
// nil and r9 != 0, it hands off to nativeCtx.levelEnd to pop the bridge entry
// before continuing at *after (or at state if the bridged level was framed).
// Preserves X8 (blCont's return address).
func (g *armGen) contIn(after *Label) {
	a := g.a
	in := func() {
		a.Store(rCtx, scr(sV0), rV0)
		a.MovRR(rRegs, rC)
		a.Load(rIP, r8, recPC)
	}
	if after == nil {
		in()
		return
	}
	*after = a.NewLabel()
	ended, back, state := a.NewLabel(), *after, a.NewLabel()
	a.Cbnz(r9, ended, true)
	in()
	a.Bind(state)
	g.outOfLine(func() {
		a.Bind(ended)
		a.MovRR(rD, r9)
		a.Load(rCtx, rD, abi.OffNative)
		in()
		a.Adr(rT, state)
		a.Store(rCtx, scr(sI), rT)
		a.Adr(r9, back)
		a.Load(rJ, rCtx, off("nativeCtx.levelEnd"))
		a.Br(rJ)
	})
}

// callerState restores the caller frame whose window is rRegs (with the ended
// window in r8) as the top frame in rCtx. Reloads rIC. Preserves X8. step is
// how many Go frames the top frame's end popped (amd64's).
func (g *armGen) callerState(step int) {
	a := g.a
	toBase, have, rcOK := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Store(rCtx, ncRegs, rRegs)
	a.Store(rCtx, ncFV, ZR)
	a.Load(r9, rCtx, ncRT)
	a.Load(rT, rCtx, ncDepth)
	a.Cbz(rT, toBase, true)

	a.Load(rC, r8, recClos)
	a.Store(rCtx, ncCl, rC)
	a.Load(rC, rC, offClCode)
	g.addMem(rC, rCtx, ncCCBase)
	a.Load(rD, rCtx, ncRCOff)
	a.LoadIdx(r8, rC, rD, false)
	a.Cbnz(r8, rcOK, true)
	a.Load(r8, rC, offCCReg)
	a.Bind(rcOK)
	// stackTop = (callerWin - stack.ptr)/8 + rc.numRegs.
	a.Load(rW, r9, offRtStack)
	a.Op(Sub, rW, rRegs, rW, true)
	a.ShiftImm(Lsr, rW, rW, 3, true)
	a.LoadS32(rD, r8, offRCNumRegs)
	a.Op(Add, rW, rW, rD, true)
	g.storeStackTop(r9, rW, rT)
	// nf = frameAt(frameDepth - 1).
	a.Load(rS, r9, offRtFrameDepth)
	byDepth := func() {
		a.AddImm(rS, rS, -1, true)
		a.Store(rCtx, scr(sI), rC)
		g.goFrame(rS)
		a.Load(rC, rCtx, scr(sI))
		a.B(have)
	}
	if step == 1 {
		block := a.NewLabel()
		a.TstImm(rS, uint64(frameBlockSize-1), false)
		a.BCond(EQ, block)
		a.Load(rS, rCtx, ncNF)
		a.AddImm(rS, rS, -int64(sizeFrame), true)
		g.outOfLine(func() {
			a.Bind(block)
			byDepth()
		})
	} else {
		byDepth()
	}
	g.outOfLine(func() { g.baseState(toBase, have) })

	a.Bind(have)
	a.Store(rCtx, ncNF, rS)
	a.Store(rCtx, ncRC, r8)
	a.Load(rD, r8, offRCCode)
	a.Store(rCtx, ncCodeBase, rD)
	a.Store(rCtx, ncCC, rC)
	a.MovImm(rIC, 0)
	a.Load(rT, rC, offCCIC+8)
	noIC := a.NewLabel()
	a.Cbz(rT, noIC, true)
	a.Load(rIC, rC, offCCIC)
	a.Bind(noIC)
	a.Store(rCtx, ncIC, rIC)
}

// baseState is callerState's for the run's base frame, at depth 0, from its
// state: on at have with its Go frame in rS, its regCode in r8 and its
// closureCode in rC.
func (g *armGen) baseState(toBase, have Label) {
	a := g.a
	a.Bind(toBase)
	a.Load(rW, rCtx, ncBaseTop)
	g.storeStackTop(r9, rW, rT)
	a.Load(rD, rCtx, ncSt)
	a.Load(r8, rD, offStC)
	a.Load(rS, rD, offStF)
	a.Load(rC, rS, offFCl)
	a.Store(rCtx, ncCl, rC)
	a.Load(rC, rC, offClCode)
	g.addMem(rC, rCtx, ncCCBase)
	a.B(have)
}

func (g *armGen) emitCont() {
	emit := func(lbl Label, dstA bool) {
		a := g.a
		g.throwPrefix(lbl)
		var after Label
		g.contIn(&after)
		g.callerState(1)
		a.Bind(after)
		a.Load(rW, rIP, 0)
		if dstA {
			g.regA(rD)
		} else {
			g.regB(rD)
		}
		a.Load(rV0, rCtx, scr(sV0))
		a.Store(rD, 0, rV0)
		g.next()
	}
	emit(g.contB, false)
	emit(g.contA, true)
	// contSuper: return from a super() constructor call.
	{
		a := g.a
		g.throwPrefix(g.contSuper)
		var after Label
		g.contIn(&after)
		g.callerState(1)
		a.Bind(after)
		g.superPost()
		g.next()
	}
}

// newSite loads the call cache entry e into rC and the window into rS for
// RNewW, checking that win[0] is TagObject with Ref == e.callee.
func (g *armGen) newSite() {
	a := g.a
	a.ShiftImm(Lsr, rC, rW, 48, true)
	a.Load(r9, rCtx, ncCC)
	a.Load(rT, r9, offCCRegCalls+8)
	a.Cmp(rC, rT, true)
	a.BCond(HS, g.exit)
	a.MovImm(r8, uint64(sizeE))
	a.Mul(rC, rC, r8)
	a.Load(rT, r9, offCCRegCalls)
	a.Op(Add, rC, rT, rC, true)
	g.regA(rS)
	a.Load(r9, rS, 0)
	a.Load(rT, rCtx, ncObjBits)
	a.Op(Eor, rT, r9, rT, true)
	a.ShiftImm(Lsr, rD, rT, 32, true)
	a.Cbnz(rD, g.exit, true)
	a.MovRR32(rD, rT)
	a.LoadU32(r8, rC, offECallee)
	a.Cmp(rD, r8, false)
	a.BCond(NE, g.exit)
}

// newW emits RNewW: checks the cached constructor entry (and bridge eligibility
// before allocating the instance when jitEnters is set), bump-allocates the
// instance natively when the constructor cache is steady-state (and runs
// LeafSetThis initializers inline), falling back to nativeNew via nativeCallH
// otherwise, and enters the constructor (or bridges into its JIT code).
func (g *armGen) newW() {
	a := g.a
	after, done, slowNew, enterCtor, leafInit := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	tryInit := a.NewLabel()
	g.newSite()
	a.LoadU8(r9, rC, offEKind)
	a.CmpImm(r9, int64(regCallConstruct), false)
	a.BCond(NE, g.exit)
	a.Load(r8, rC, offECl)
	a.Load(r8, r8, offClCode)
	g.addMem(r8, rCtx, ncCCBase)
	a.LoadU8(rD, r8, offCCJITEnters)
	if !g.owned {
		// Ask the bridge check before allocating the object.
		checkBridge, toJIT := a.NewLabel(), a.NewLabel()
		a.Cbnz(rD, checkBridge, false)
		a.Bind(toJIT)
		g.outOfLine(func() {
			a.Bind(checkBridge)
			back := a.NewLabel()
			a.Adr(rK, back)
			a.Load(rJ, rCtx, off("nativeCtx.bridge"))
			a.Br(rJ)
			a.Bind(back)
			a.Cbz(rD, g.exit, false)
			a.Load(rW, rIP, 0)
			a.Load(rC, rCtx, scr(sE))
			a.Load(rS, rCtx, scr(sWin))
			a.B(toJIT)
		})
	} else {
		// In owned (baseline) handlers, bail before allocating unless the
		// constructor has bridgeable JIT code ready.
		toJIT := a.NewLabel()
		a.Cbz(rD, toJIT, false)
		a.Load(rD, r8, ccRel(off("closureCode.jitReg")))
		a.Cbz(rD, g.exit, true)
		a.Load(r9, rD, off("jitRegEntry.in"))
		a.Cbz(r9, g.exit, true)
		a.Load(r9, rD, off("jitRegEntry.code"))
		a.Cbz(r9, g.exit, true)
		a.Bind(toJIT)
	}

	// Native bump-allocation fast path when e.ctor is populated.
	a.Load(r9, rC, offECtor)
	a.Cbz(r9, slowNew, true)
	// Verify e.callee's shape == e.protoShape (not dropped) and prototype == cf.proto.
	a.Load(r8, rC, offEProtoShape)
	a.Cbz(r8, slowNew, true)
	a.LoadU8(rT, r8, offShapeMarks)
	a.TstImm(rT, uint64(shapeDropped), false)
	a.BCond(NE, slowNew)
	a.LoadU32(rD, r8, offShapeRecordID)
	a.Cbz(rD, slowNew, false)
	a.LoadU32(rT, rC, offECallee)
	a.AddUxtw(r8, rCage, rT, 3)
	a.LoadU32(rT, r8, offHdrAux32)
	a.Cmp(rT, rD, false)
	a.BCond(NE, slowNew)
	a.LoadU32(rD, r8, offObjVals)
	a.LoadS32(rT, rC, offEProtoIdx)
	a.AddUxtw(r8, rCage, rD, 3)
	a.LoadIdx(rD, r8, rT, true)
	a.LoadU32(rT, r9, offCFProto)
	a.Op(Orr, rT, rObjBits, rT, true)
	a.Cmp(rD, rT, true)
	a.BCond(NE, slowNew)

	// LeafSetThis fast path vs ordinary constructor entry (r9 = cf).
	a.LoadU8(r8, r9, offCFInitN)
	a.Cbnz(r8, leafInit, false)

	// Ordinary/forwarder/pure constructor: require cf.enterDirect != 0 and non-dropped cf.root.
	a.LoadU8(rD, r9, offCFEnterDirect)
	a.Cbz(rD, slowNew, false)
	a.LoadU8(rD, r9, offCFRoom)
	a.Cbz(rD, slowNew, false)
	a.Load(r9, r9, offCFRoot)
	a.Cbz(r9, slowNew, true)
	a.LoadU8(rT, r9, offShapeMarks)
	a.TstImm(rT, uint64(shapeDropped), false)
	a.BCond(NE, slowNew)
	a.LoadU32(r9, r9, offShapeRecordID)
	a.Cbz(r9, slowNew, false)
	a.AddImm(rJ, rD, 2, true)
	a.ShiftImm(Lsl, rJ, rJ, 3, true)
	a.Load(rK, rCtx, ncHeapCursor)
	a.Load(r8, rK, 0) // cur
	a.Load(rT, rCtx, ncHeapLimit)
	a.Load(rT, rT, 0) // lim
	a.Op(Sub, rT, rT, r8, true)
	a.Cmp(rT, rJ, true)
	a.BCond(LO, slowNew)
	a.Op(Add, rJ, r8, rJ, true)
	a.Store(rK, 0, rJ)
	// ref = (cur - cageBase) >> 3 in rV0.
	a.Op(Sub, rV0, r8, rCage, true)
	a.ShiftImm(Lsr, rV0, rV0, 3, true)
	hdrLo := uint64(heapKindObject) | uint64(heapColorYoung|heapFlagLogged)<<8 | uint64(objExtensible|objInlineProps)<<16
	a.MovImm(rT, hdrLo)
	a.ShiftImm(Lsl, r9, r9, 32, true)
	a.Op(Orr, rT, rT, r9, true)
	a.Store(r8, 0, rT)
	a.AddImm(rT, rV0, 2, true)
	a.ShiftImm(Lsl, rD, rD, 32, true)
	a.Op(Orr, rT, rT, rD, true)
	a.Store(r8, 8, rT)
	// regs[w.A()+1] = Obj(ref); ctx.scratch[sThisRef] = 0.
	a.Op(Orr, rT, rObjBits, rV0, true)
	a.Store(rS, 8, rT)
	a.Store(rCtx, scr(sThisRef), ZR)
	a.Load(r8, rC, offECtor)
	a.LoadU8(r8, r8, offCFEnterDirect)
	a.CmpImm(r8, 1, false)
	a.BCond(NE, tryInit)

	a.Bind(enterCtor)
	a.MovImm(r9, uint64(regCallEnter))
	jitNew := a.NewLabel()
	g.enter(enterNew, jitNew)
	g.outOfLine(func() {
		a.Bind(leafInit)
		// r9 = cf, r8 = initN (> 0), rS = &regs[w.A()], rW = w.
		// The frames its bodies would have had, one or a forwarder's two,
		// are within the limit, or Go says what is done (nativeNew).
		oneFrame := a.NewLabel()
		a.Load(rK, rCtx, ncRT)
		a.Load(rD, rK, offRtFrameDepth)
		a.LoadU32(rJ, r9, offCFInitFn)
		a.Cbz(rJ, oneFrame, false)
		a.AddImm(rD, rD, 1, true)
		a.Bind(oneFrame)
		g.cmpMem(rD, rK, offRtMaxFrames)
		a.BCond(GE, slowNew)
		// No interrupt, as amd64's.
		checkProto := func(offP, offS int32) {
			skip := a.NewLabel()
			a.LoadU32(rD, r9, offP)
			a.Cbz(rD, skip, false)
			a.Load(rT, r9, offS)
			a.Cbz(rT, slowNew, true)
			a.LoadU8(rJ, rT, offShapeMarks)
			a.TstImm(rJ, uint64(shapeDropped), false)
			a.BCond(NE, slowNew)
			a.LoadU32(rJ, rT, offShapeRecordID)
			a.Cbz(rJ, slowNew, false)
			a.AddUxtw(rT, rCage, rD, 3)
			a.LoadU32(rK, rT, offHdrAux32)
			a.Cmp(rK, rJ, false)
			a.BCond(NE, slowNew)
			a.Bind(skip)
		}
		checkProto(offCFP1, offCFS1)
		checkProto(offCFP2, offCFS2)
		// Forwarder check (Class.create -> proto.initialize.apply): when cf.initFn != 0,
		// verify initCC.jitEnters == 0, proto.Vals[initMethodIdx] == Obj(initFn),
		// initFn.shape == initFnShape, fnProto.shape == fnProtoShape,
		// and fnProto.Vals[applyIdx] == Obj(applyFn).
		fwdOK := a.NewLabel()
		a.LoadU32(rD, r9, offCFInitFn)
		a.Cbz(rD, fwdOK, false)
		a.Load(rT, r9, offCFInitCC)
		a.Cbz(rT, slowNew, true)
		a.LoadU8(rJ, rT, off("closureCode.jitEnters"))
		a.Cbnz(rJ, slowNew, false)
		// proto.Vals[initMethodIdx] == Obj(initFn)
		a.LoadU32(rT, r9, offCFProto)
		a.AddUxtw(rT, rCage, rT, 3)
		a.LoadU32(rT, rT, offObjVals)
		a.AddUxtw(rT, rCage, rT, 3)
		a.LoadS32(rJ, r9, offCFInitMethodIdx)
		a.LoadIdx(rK, rT, rJ, true)
		a.Op(Orr, rT, rObjBits, rD, true)
		a.Cmp(rK, rT, true)
		a.BCond(NE, slowNew)
		// initFn.shape == initFnShape (non-dropped)
		a.Load(rT, r9, offCFInitFnShape)
		a.Cbz(rT, slowNew, true)
		a.LoadU8(rJ, rT, offShapeMarks)
		a.TstImm(rJ, uint64(shapeDropped), false)
		a.BCond(NE, slowNew)
		a.LoadU32(rJ, rT, offShapeRecordID)
		a.Cbz(rJ, slowNew, false)
		a.AddUxtw(rT, rCage, rD, 3)
		a.LoadU32(rK, rT, offHdrAux32)
		a.Cmp(rK, rJ, false)
		a.BCond(NE, slowNew)
		// fnProto.shape == fnProtoShape (non-dropped) and fnProto.Vals[applyIdx] == Obj(applyFn)
		a.LoadU32(rD, r9, offCFFnProto)
		a.Cbz(rD, slowNew, false)
		a.Load(rT, r9, offCFFnProtoShape)
		a.Cbz(rT, slowNew, true)
		a.LoadU8(rJ, rT, offShapeMarks)
		a.TstImm(rJ, uint64(shapeDropped), false)
		a.BCond(NE, slowNew)
		a.LoadU32(rJ, rT, offShapeRecordID)
		a.Cbz(rJ, slowNew, false)
		a.AddUxtw(rT, rCage, rD, 3)
		a.LoadU32(rK, rT, offHdrAux32)
		a.Cmp(rK, rJ, false)
		a.BCond(NE, slowNew)
		a.LoadU32(rT, rT, offObjVals)
		a.AddUxtw(rT, rCage, rT, 3)
		a.LoadS32(rJ, r9, offCFApplyIdx)
		a.LoadIdx(rK, rT, rJ, true)
		a.LoadU32(rD, r9, offCFApplyFn)
		a.Op(Orr, rT, rObjBits, rD, true)
		a.Cmp(rK, rT, true)
		a.BCond(NE, slowNew)
		a.Bind(fwdOK)

		a.Load(rC, r9, offCFFinal)
		a.Cbz(rC, slowNew, true)
		a.LoadU8(rT, rC, offShapeMarks)
		a.TstImm(rT, uint64(shapeDropped), false)
		a.BCond(NE, slowNew)
		a.LoadU32(rC, rC, offShapeRecordID)
		a.Cbz(rC, slowNew, false)
		a.LoadU8(rD, r9, offCFRoom)
		a.Cbz(rD, slowNew, false)

		// If zeroMask != 0, pre-check that every defaulted present argument is a
		// number, undefined, null, boolean, or object (bail before allocating on
		// string/symbol/bigint).
		zeroPreDone := a.NewLabel()
		a.LoadU8(rV0, r9, offCFZeroMask)
		a.Cbz(rV0, zeroPreDone, false)
		a.Load(rJ, r9, offCFArgIdx)
		a.Ubfx(rK, rW, 8, 8) // argc
		zPreLoop, zPreNext := a.NewLabel(), a.NewLabel()
		a.Bind(zPreLoop)
		a.TstImm(rV0, 1, false)
		a.BCond(EQ, zPreNext)
		a.Ubfx(rT, rJ, 0, 8)
		a.Cmp(rT, rK, false)
		a.BCond(HS, zPreNext)
		a.AddLsl(rT, rS, rT, 3)
		a.Load(rT, rT, 16)
		a.Cmp(rT, rTag, true)
		a.BCond(LO, zPreNext)
		for _, nc := range []int32{ncUndef, ncNull, ncFalse, ncTrue} {
			a.Store(rCtx, scr(sV1), rC)
			a.Load(rC, rCtx, nc)
			a.Cmp(rT, rC, true)
			a.Load(rC, rCtx, scr(sV1))
			a.BCond(EQ, zPreNext)
		}
		// An object is true, but document.all's stand-in, whose body
		// decides.
		a.Op(Eor, rT, rT, rObjBits, true)
		a.Store(rCtx, scr(sV1), rC)
		a.ShiftImm(Lsr, rC, rT, 32, true)
		a.Cbnz(rC, slowNew, true)
		a.AddUxtw(rT, rCage, rT, 3)
		a.LoadU16(rT, rT, offHdrAux16)
		a.Load(rC, rCtx, scr(sV1))
		a.TstImm(rT, uint64(objHTMLDDA), false)
		a.BCond(NE, slowNew)
		a.Bind(zPreNext)
		a.ShiftImm(Lsr, rJ, rJ, 8, true)
		a.ShiftImm(Lsr, rV0, rV0, 1, false)
		a.Cbnz(rV0, zPreLoop, false)
		a.Bind(zeroPreDone)

		a.AddImm(rJ, rD, 2, true)
		a.ShiftImm(Lsl, rJ, rJ, 3, true)
		a.Load(rK, rCtx, ncHeapCursor)
		a.Load(rT, rK, 0) // cur
		a.Load(rV0, rCtx, ncHeapLimit)
		a.Load(rV0, rV0, 0) // lim
		a.Op(Sub, rV0, rV0, rT, true)
		a.Cmp(rV0, rJ, true)
		a.BCond(LO, slowNew)
		a.Op(Add, rJ, rT, rJ, true)
		a.Store(rK, 0, rJ)
		// cur in rT, sid in rC, room in rD, initN in r8, cf in r9.
		// Stash zeroMask in scr(sI), load argMask into r9.
		a.LoadU8(rK, r9, offCFZeroMask)
		a.Store(rCtx, scr(sI), rK)
		a.Load(r9, r9, offCFArgIdx)
		a.Op(Sub, rV0, rT, rCage, true)
		a.ShiftImm(Lsr, rV0, rV0, 3, true)
		a.MovImm(rJ, hdrLo)
		a.ShiftImm(Lsl, rC, rC, 32, true)
		a.Op(Orr, rJ, rJ, rC, true)
		a.Store(rT, 0, rJ)
		a.AddImm(rJ, rV0, 2, true)
		a.ShiftImm(Lsl, rD, rD, 32, true)
		a.Op(Orr, rJ, rJ, rD, true)
		a.ShiftImm(Lsl, rC, r8, 40, true)
		a.Op(Orr, rJ, rJ, rC, true)
		a.Store(rT, 8, rJ)
		// Copy initN args according to argMask (r9) and zeroMask (rC) from rS+16 into cur+16.
		a.Load(rC, rCtx, scr(sI))
		a.Ubfx(rJ, rW, 8, 8) // argc = w.X()
		a.AddImm(rS, rS, 16, true)
		a.AddImm(rD, rT, int64(heapObjectHdrSize), true)
		a.Load(rK, rCtx, ncUndef)
		initLoop, useUndef, storeArg, chkZero, zNotNum, zSetZero := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.Bind(initLoop)
		a.Ubfx(rT, r9, 0, 8)
		a.ShiftImm(Lsr, r9, r9, 8, true)
		a.Cmp(rT, rJ, false)
		a.BCond(HS, useUndef)
		a.LoadIdx(rT, rS, rT, true)
		a.TstImm(rC, 1, false)
		a.BCond(NE, chkZero)
		a.B(storeArg)
		a.Bind(useUndef)
		a.MovRR(rT, rK)
		a.TstImm(rC, 1, false)
		a.BCond(EQ, storeArg)
		a.MovImm(rT, 0) // +0.0
		a.B(storeArg)
		a.Bind(chkZero)
		a.Cmp(rT, rTag, true)
		a.BCond(HS, zNotNum)
		a.FMovToF(0, rT)
		a.FMovToF(1, ZR)
		a.FCmp(0, 1)
		a.BCond(EQ, zSetZero)
		a.BCond(VC, storeArg)
		a.B(zSetZero)
		a.Bind(zNotNum)
		a.Cmp(rT, rK, true) // ncUndef
		a.BCond(EQ, zSetZero)
		a.Store(rCtx, scr(sV1), rK)
		a.Load(rK, rCtx, ncNull)
		a.Cmp(rT, rK, true)
		a.BCond(EQ, zSetZero)
		a.Load(rK, rCtx, ncFalse)
		a.Cmp(rT, rK, true)
		a.Load(rK, rCtx, scr(sV1))
		a.BCond(NE, storeArg)
		a.Bind(zSetZero)
		a.Load(rK, rCtx, ncUndef)
		a.MovImm(rT, 0)
		a.Bind(storeArg)
		a.Store(rD, 0, rT)
		a.AddImm(rD, rD, 8, true)
		a.ShiftImm(Lsr, rC, rC, 1, false)
		a.AddImm(r8, r8, -1, false)
		a.Cbnz(r8, initLoop, false)
		// regs[w.B()] = Obj(ref) and next().
		a.Op(Orr, r9, rObjBits, rV0, true)
		g.regB(rD)
		a.Store(rD, 0, r9)
		a.B(done)

		a.Bind(slowNew)
		// Call nativeNew(regs, w, pc, ctx) via nativeCallH.
		g.light(ncNewFn, after)
		a.Bind(after)
		g.reload(false)
		// 0: Go's; 1: enter constructor; 2: leafCall answered; 3: native initRun/forwardInit.
		a.Cbz(rW, g.exit, true)
		hook, resume := a.NewLabel(), a.NewLabel()
		a.CmpImm(rW, 2, true)
		a.BCond(HS, hook)
		a.Bind(resume)
		a.Load(rW, rIP, 0)
		g.newSite()
		a.B(enterCtor)
		g.newInit(hook, resume, done)

		// The object made here, of a constructor with a plan or a
		// forwarder: the native initializer first, on nativeNew's terms --
		// an interrupt not due, and the frames it saves within the limit.
		a.Bind(tryInit)
		oneMore := a.NewLabel()
		a.Load(rK, rCtx, ncRT)
		g.cmpMemImm(rK, offRtInterrupt, 1)
		a.BCond(LE, enterCtor)
		a.Load(rD, rK, offRtFrameDepth)
		a.Load(r8, rC, offERC)
		a.LoadU32(r8, r8, off("regCode.fwdKind"))
		a.Cbz(r8, oneMore, false)
		a.AddImm(rD, rD, 1, true)
		a.Bind(oneMore)
		g.cmpMem(rD, rK, offRtMaxFrames)
		a.BCond(GE, enterCtor)
		a.MovImm(rJ, 3)
		a.CmpImm(rJ, 2, true)
		a.B(hook)

		a.Bind(jitNew)
		g.bridgeCallAs(enterNew)
		if g.owned {
			a.Load(r8, rCtx, ncRT)
			a.Load(r8, r8, rtRel(off("Runtime.jit")))
			g.incMem(r8, off("jitState.bridgeNewToGo"), 1)
		}
		a.B(g.exit)
	})
	a.Bind(done)
	g.next()
}

// through emits call_method_w of the realm's Function.prototype.call whose
// target callee is cached in e (regCallThrough): verifies win[0] == r.Realm.callFn
// and win[1] == e.callee, shifts the window past win[0], decrements argc by 1,
// and enters the target (bridging into JIT code in owned handlers).
func (g *armGen) through() {
	a := g.a
	miss, ok := a.NewLabel(), a.NewLabel()
	// rD already holds win[0]'s Object Ref from call().
	a.Load(r8, rCtx, ncRT)
	a.Load(r8, r8, offRtRealm)
	g.addMem(r8, rCtx, ncCallFn)
	a.LoadU32(r8, r8, 0)
	a.Cmp(rD, r8, false)
	a.BCond(NE, miss)
	// win[1] must be TagObject with Ref == e.callee.
	a.Load(r9, rS, 8)
	a.Load(rT, rCtx, ncObjBits)
	a.Op(Eor, rT, r9, rT, true)
	a.ShiftImm(Lsr, rD, rT, 32, true)
	a.Cbnz(rD, miss, true)
	a.MovRR32(rD, rT)
	a.LoadU32(r8, rC, offECallee)
	a.Cmp(rD, r8, false)
	a.BCond(NE, miss)
	// argc = X(w) - 1; must be >= 0.
	a.Load(rW, rIP, 0)
	a.Ubfx(rD, rW, 8, 8)
	a.SubsImm(rD, rD, 1, true)
	a.BCond(MI, miss)
	a.Store(rCtx, scr(sArgc), rD)
	a.LoadU8(r8, rC, offEKind)
	a.AndImm(r9, r8, uint64(^regCallThrough&0xff), false)
	notNative := a.NewLabel()
	a.CmpImm(r9, int64(regCallNative), false)
	a.BCond(NE, notNative)
	a.MovImm(rT, 0x10000-0x100)
	a.Op(Add, rW, rW, rT, true)
	g.lightCallW(ncBuiltinFn, true)
	a.Bind(notNative)
	a.CmpImm(r9, int64(regCallEnter), false)
	a.BCond(EQ, ok)
	a.CmpImm(r9, int64(regCallThis), false)
	a.BCond(EQ, ok)
	a.CmpImm(r9, int64(regCallObjThis), false)
	a.BCond(NE, miss)
	// Verify win[2] (new this) is TagObject.
	a.Load(r8, rS, 16)
	a.Load(rT, rCtx, ncObjBits)
	a.Op(Eor, rT, r8, rT, true)
	a.ShiftImm(Lsr, rT, rT, 32, true)
	a.Cbnz(rT, miss, true)
	a.Bind(ok)
	a.AddImm(rS, rS, 8, true)
	if !g.owned {
		g.enter(enterThrough, g.exit)
	} else {
		jitThrough := a.NewLabel()
		g.enter(enterThrough, jitThrough)
		g.outOfLine(func() {
			a.Bind(jitThrough)
			g.bridgeCallAs(enterThrough)
			a.B(g.exit)
		})
	}
	a.Bind(miss)
	g.storeImm(rCtx, ncMiss, 1)
	a.B(g.exit)
}

// applyW emits RApplyArgs: checks that the target at regs[B] is a closure,
// calls nativeApply via nativeCallH to stage the callee window and arguments,
// and enters the target natively.
func (g *armGen) applyW() {
	a := g.a
	after, slowApply, enterReady := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.regB(rS)
	a.Load(r9, rS, 0) // target = regs[b]
	g.valToFuncData(rD, r9, r8, g.exit)
	a.Load(rC, rD, offFDClosure) // cl
	a.Cbz(rC, g.exit, true)

	// Fast native path when !nodeQuirks && !jitOn && nf is already materialized (regKind != regFrameCall).
	a.LoadU8(rT, rCtx, ncNoFastApply)
	a.Cbnz(rT, slowApply, false)
	// regs[c] must hold no arguments object: it may have been changed, and
	// what it holds is what apply passes (nativeApply).
	g.regC(r8)
	a.Load(r8, r8, 0)
	a.Op(Eor, r8, r8, rObjBits, true)
	a.ShiftImm(Lsr, r8, r8, 32, true)
	a.Cbz(r8, slowApply, true)
	a.Load(r8, rCtx, ncNF)
	a.LoadU8(rT, r8, offFRegKind)
	a.CmpImm(rT, int64(regFrameCall), false)
	a.BCond(EQ, slowApply)
	// Caller must not have mapped parameters (ParamCount == 0 || !MappedArguments).
	callerOK := a.NewLabel()
	a.Load(r8, rCtx, ncCl)
	a.Load(r8, r8, offClFn)
	a.LoadU8(rT, r8, offFnMappedArgs)
	a.Cbz(rT, callerOK, false)
	a.Load(rT, r8, offFnParamCount)
	a.Cbnz(rT, slowApply, true)
	a.Bind(callerOK)
	// Target must be plain non-bound, no extra, same realm, applyFast regCode.
	a.LoadU8(rT, rD, offFDBound)
	a.Cbnz(rT, slowApply, false)
	a.Load(rT, rD, offFDExtra)
	a.Cbnz(rT, slowApply, true)
	a.Load(r8, rCtx, ncRT)
	a.Load(r8, r8, offRtRealm)
	a.Load(rT, rC, offClRealm)
	a.Cmp(rT, r8, true)
	a.BCond(NE, slowApply)
	a.Load(rD, rC, offClCode)
	g.addMem(rD, rCtx, ncCCBase)
	a.Load(rD, rD, offCCReg) // rc
	a.Cbz(rD, slowApply, true)
	a.LoadU8(rT, rD, offRCApplyFast)
	a.Cbz(rT, slowApply, false)
	// regs[b+1] (apply) must be r.Realm.applyFn.
	a.Load(rT, rCtx, ncApplyAt)
	a.Op(Add, rT, r8, rT, true)
	a.LoadU32(rT, rT, 0)
	a.Op(Orr, rT, rObjBits, rT, true)
	a.Load(rJ, rS, 8)
	a.Cmp(rJ, rT, true)
	a.BCond(NE, slowApply)
	// regs[b+2] (this) must be TagObject.
	a.Load(rJ, rS, 16)
	a.Op(Eor, rT, rJ, rObjBits, true)
	a.ShiftImm(Lsr, rT, rT, 32, true)
	a.Cbnz(rT, slowApply, true)
	// Check next frame slot is clean (no thisRef/withScopes/evalVars/native).
	a.Load(r8, rCtx, ncRT)
	a.Load(rK, r8, offRtFrameDepth)
	a.Load(rT, r8, offRtFrameBase)
	a.Op(Sub, rK, rK, rT, true)
	a.Load(rT, r8, offRtCur+8)
	frameClean := a.NewLabel()
	a.Cmp(rK, rT, true)
	a.BCond(HS, frameClean)
	a.MovImm(rT, uint64(sizeFrame))
	a.Mul(rK, rK, rT)
	a.Load(rT, r8, offRtCur)
	a.Op(Add, rK, rT, rK, true)
	a.Load(rT, rK, offFThisRef)
	a.Cbnz(rT, slowApply, true)
	a.Load(rT, rK, offFWith)
	a.Cbnz(rT, slowApply, true)
	a.LoadU32(rT, rK, offFEvalVars)
	a.Cbnz(rT, slowApply, false)
	a.Load(rT, rK, offFNative+8)
	a.Cbnz(rT, slowApply, true)
	a.Bind(frameClean)
	// wb = r.stackTop + RFrameRecRegs (4); argc = nf.args.len; end = wb + 2 + argc.
	a.Load(rK, rCtx, ncNF)
	a.Load(rV0, rK, offFArgs+8) // argc
	a.Load(rT, r8, offRtStackTop)
	a.AddImm(rT, rT, 4, true)    // wb
	a.AddImm(rK, rT, 2, true)    // wb + 2
	a.Op(Add, rK, rK, rV0, true) // end = wb + 2 + argc
	a.Load(rS, r8, offRtStackEnd)
	a.Cmp(rK, rS, true)
	a.BCond(GT, slowApply)
	// Raise r.stackHigh if end > stackHigh.
	a.Load(rS, r8, offRtStackHigh)
	hiOK := a.NewLabel()
	a.Cmp(rK, rS, true)
	a.BCond(LE, hiOK)
	a.Store(r8, offRtStackHigh, rK)
	a.Bind(hiOK)
	// win = &r.stack[wb] in rS; save scr(sWin), scr(sArgc), scr(sV0)=cl, scr(sV1)=rc.
	a.Load(rS, r8, offRtStack)
	a.AddLsl(rS, rS, rT, 3)
	a.Store(rCtx, scr(sWin), rS)
	a.Store(rCtx, scr(sArgc), rV0)
	a.Store(rCtx, scr(sV0), rC)
	a.Store(rCtx, scr(sV1), rD)
	// win[0] = target (r9), win[1] = this (rJ), copy nf.args[0..argc) to win[2..].
	a.Store(rS, 0, r9)
	a.Store(rS, 8, rJ)
	copyDone := a.NewLabel()
	a.Cbz(rV0, copyDone, true)
	a.Load(r8, rCtx, ncNF)
	a.Load(r8, r8, offFArgs)
	a.AddImm(rS, rS, 16, true)
	copyLoop := a.NewLabel()
	a.Bind(copyLoop)
	a.Load(rT, r8, 0)
	a.Store(rS, 0, rT)
	a.AddImm(r8, r8, 8, true)
	a.AddImm(rS, rS, 8, true)
	a.AddImm(rV0, rV0, -1, true)
	a.Cbnz(rV0, copyLoop, true)
	a.Bind(copyDone)
	// Populate ctx.super = {callee: uint32(r9), cl, rc, kind: regCallEnter}.
	a.AddImm(r8, rCtx, int64(ncSuper), true)
	a.Store(rCtx, scr(sE), r8)
	a.Store32(r8, offECallee, r9)
	a.MovImm(rT, uint64(regCallEnter))
	a.Store8(r8, offEKind, rT)
	// ctx.super.cl = cl (ptrStore: slot in rW, ptr in rC).
	a.AddImm(rW, r8, int64(offECl), true)
	a.Load(rC, rCtx, scr(sV0))
	g.ptrStore()
	// ctx.super.rc = rc.
	a.AddImm(rW, rCtx, int64(ncSuper+offERC), true)
	a.Load(rC, rCtx, scr(sV1))
	g.ptrStore()

	a.Bind(enterReady)
	a.Load(rW, rIP, 0)
	a.Load(rC, rCtx, scr(sE))
	a.Load(rS, rCtx, scr(sWin))
	a.MovImm(r9, uint64(regCallEnter))
	g.enter(enterApply, g.exit)

	g.outOfLine(func() {
		a.Bind(slowApply)
		g.light(ncApplyFn, after)
		a.Bind(after)
		g.reload(false)
		hook := a.NewLabel()
		a.CmpImm(rW, 1, true)
		a.BCond(NE, hook)
		a.B(enterReady)
		g.applyInit(hook, enterReady)
	})
}

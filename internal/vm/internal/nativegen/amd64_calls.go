package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"

	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// call emits call_w / call_method_w fast paths on the 8-byte engine heap:
// - cached callee hit (regCallEnter, regCallThis, regCallObjThis, no args/leaf)
// - cached leaf hit (regLeafArg, regLeafConst, leafUp)
// - cached builtin hit (regCallNative -> nativeBuiltin via nativeCallH)
// - Function.prototype.call forwarding (regCallThrough)
// - cache miss on object callee (sets ncMiss=1 -> nativeCallMiss)
func (g *nativeGen) call(method bool) {
	a := g.a
	miss, tmpl, hitKind, builtin, checkKind, enterFrame, leafCheck, upLeaf, leafStore, notLeaf :=
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(),
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()

	// e := &calls[C]
	a.MovRR(RCX, RAX)
	a.ShiftImm(Shr, RCX, 48, true)
	a.Load(R9, RDI, ncCC)
	a.CmpMem(RCX, R9, offCCRegCalls+8, true)
	a.Jcc(CondAE, g.exit)
	a.MovImm(R8, uint64(sizeE))
	a.Imul(RCX, R8)
	a.AddMem(RCX, R9, offCCRegCalls)

	// win := &regs[A]; check win[0] is TagObject with ref == e.callee.
	g.decA(RDX)
	a.LeaIdx(RSI, R12, RDX, 1, 0)
	a.Load(R9, RSI, 0)
	g.checkTagRef(RDX, R9, R8, objTagHigh, g.exit)
	a.LoadU32(R8, RCX, offECallee)
	a.Op(Cmp, RDX, R8, false)
	a.Jcc(CondNE, tmpl)

	// Check kind.
	a.Bind(hitKind)
	a.LoadU8(R9, RCX, offEKind)
	a.MovRR32(R8, R9)
	a.OpImm(And, R8, regCallLeaf, false)
	a.Jcc(CondNE, leafCheck)

	a.Bind(notLeaf)
	a.OpImm(And, R9, ^regCallOut, false)
	a.OpImm(Cmp, R9, regCallEnter, false)
	a.Jcc(CondE, enterFrame)
	a.OpImm(Cmp, R9, regCallThis, false)
	a.Jcc(CondE, enterFrame)
	a.Bind(checkKind)
	a.OpImm(Cmp, R9, regCallObjThis, false)
	a.Jcc(CondNE, builtin)
	// Verify receiver win[1] is TagObject.
	a.Load(R8, RSI, 8)
	g.checkTagRef(R8, R8, RDX, objTagHigh, g.exit)
	a.Jmp(enterFrame)

	// Builtin cached: inline Array.prototype.push/pop, str/more intrinsics,
	// genNext, and Reflect.construct, else nativeBuiltin.
	a.Bind(builtin)
	a.OpImm(Cmp, R9, regCallNative, false)
	a.Jcc(CondNE, g.exit)
	var pushFast, popFast Label
	builtinSlow := a.NewLabel()
	if method {
		var intrinsic, notPush Label
		pushFast, popFast, intrinsic, notPush = a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.LoadU8(R8, RCX, offEElemOp)
		a.OpImm(Cmp, R8, elemPush, false)
		a.Jcc(CondE, pushFast)
		a.OpImm(Cmp, R8, elemPop, false)
		a.Jcc(CondE, popFast)
		a.Jmp(intrinsic)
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
			pushSlow := a.NewLabel()
			a.Bind(pushSlow)
			a.Load(RAX, RBX, 0)
			a.Jmp(builtinSlow)

			// Array.prototype.push (1 arg) on a clean dense array.
			a.Bind(pushFast)
			a.MovRR32(R8, RAX)
			a.ShiftImm(Shr, R8, 8, false)
			a.OpImm(And, R8, 0xFF, false)
			a.OpImm(Cmp, R8, 1, false)
			a.Jcc(CondNE, builtinSlow)
			a.Load(R8, RDI, ncRT)
			a.Load(R8, R8, offRtMeter)
			a.Op(Test, R8, R8, true)
			a.Jcc(CondNE, builtinSlow)
			a.Load(R9, RSI, 8) // win[1]
			g.checkTagRef(R8, R9, RDX, objTagHigh, builtinSlow)
			a.Store(RDI, scr(sE), R8) // arrRef
			a.Store(RDI, scr(sWin), RSI)
			base := g.cage(RCX)
			a.LeaIdx(RSI, base, R8, 8, 0) // arrPtr in RSI
			a.LoadU8(R9, RSI, offHdrKind)
			a.OpImm(Cmp, R9, int32(ClassArray), false)
			a.Jcc(CondNE, builtinSlow)
			wantPush := objExtensible | objArrayLengthWritable | objHasExt
			forbidPush := objHasSparseElements | objMappedArguments | objSharedElems | objPolyProto | objElemsWatched
			a.LoadU16(R9, RSI, offHdrAux16)
			a.OpImm(And, R9, int32(wantPush|forbidPush), false)
			a.OpImm(Cmp, R9, int32(wantPush), false)
			a.Jcc(CondNE, builtinSlow)
			// Check prototype chain has no elements or index keys (noInheritedIndices).
			a.MovRR(RCX, RSI)
			pLoop, pDone := a.NewLabel(), a.NewLabel()
			a.Bind(pLoop)
			a.LoadU32(R9, RCX, offHdrAux32)
			a.Load(RDX, RDI, ncRT)
			a.CmpMem(R9, RDX, offRtShapeTable+8, true)
			a.Jcc(CondAE, pushSlow)
			a.Load(RDX, RDX, offRtShapeTable)
			a.LoadIdx(RDX, RDX, R9, 8, 0)
			a.Op(Test, RDX, RDX, true)
			a.Jcc(CondE, pDone)
			a.LoadU32(R9, RDX, offShapeProto)
			a.Op(Test, R9, R9, false)
			a.Jcc(CondE, pDone)
			base = g.cage(RAX)
			a.LeaIdx(RCX, base, R9, 8, 0)
			a.LoadU8(R9, RCX, offHdrKind)
			pKindOK := a.NewLabel()
			a.OpImm(Cmp, R9, int32(ClassObject), false)
			a.Jcc(CondE, pKindOK)
			a.OpImm(Cmp, R9, int32(ClassArray), false)
			a.Jcc(CondNE, pushSlow)
			a.Bind(pKindOK)
			a.LoadU16(R9, RCX, offHdrAux16)
			a.OpImm(And, R9, int32(objPolyProto), false)
			a.Jcc(CondNE, pushSlow)
			noExtP := a.NewLabel()
			a.LoadU16(R9, RCX, offHdrAux16)
			a.OpImm(And, R9, int32(objHasExt), false)
			a.Jcc(CondE, noExtP)
			a.LoadU32(R9, RCX, offArrLen)
			a.Op(Test, R9, R9, false)
			a.Jcc(CondNE, pushSlow)
			a.Bind(noExtP)
			a.LoadU32(R9, RCX, offHdrAux32)
			a.Load(RDX, RDI, ncRT)
			a.CmpMem(R9, RDX, offRtShapeTable+8, true)
			a.Jcc(CondAE, pushSlow)
			a.Load(RDX, RDX, offRtShapeTable)
			a.LoadIdx(RDX, RDX, R9, 8, 0)
			a.Op(Test, RDX, RDX, true)
			a.Jcc(CondE, pDone)
			a.Load(R9, RDX, offShapeIndex)
			pNoIdx, pIdxOK := a.NewLabel(), a.NewLabel()
			a.Op(Test, R9, R9, true)
			a.Jcc(CondE, pNoIdx)
			a.TestMem8(R9, offIdxIndexKeys, 0xFF)
			a.Jcc(CondNE, pushSlow)
			a.Jmp(pIdxOK)
			a.Bind(pNoIdx)
			a.LoadS32(R9, RDX, offShapeN)
			a.Op(Test, R9, R9, false)
			a.Jcc(CondNE, pushSlow)
			a.Bind(pIdxOK)
			a.Jmp(pLoop)
			a.Bind(pDone)

			pushAlloc, pushDone, pushBar, pushObjBar := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
			a.LoadU32(RDX, RSI, offArrElems)
			a.Op(Test, RDX, RDX, false)
			a.Jcc(CondE, pushAlloc)
			a.LoadU32(R8, RSI, offArrLen)
			base = g.cage(RCX)
			a.LeaIdx(RCX, base, RDX, 8, -heapValueArrayHdrSize) // storePtr in RCX
			a.CmpMem(R8, RCX, offVAAllocCap, false)
			a.Jcc(CondAE, pushSlow)
			a.Load(RAX, RDI, scr(sWin))
			a.Load(R9, RAX, 16) // val = win[2]
			a.StoreIdx(RCX, R8, 8, heapValueArrayHdrSize, R9)
			a.Lea(RAX, R8, 1) // newLen
			skipInit := a.NewLabel()
			a.CmpMem(RAX, RCX, offVAInitLen, false)
			a.Jcc(CondBE, skipInit)
			a.Store32(RCX, offVAInitLen, RAX)
			a.Bind(skipInit)
			a.Store32(RSI, offArrLen, RAX)
			a.Op(Cmp, R9, R10, true)
			a.Jcc(CondAE, pushBar)
			a.Bind(pushDone)
			a.Cvtsi2sd(0, RAX, true)
			a.Load(RAX, RBX, 0)
			g.decB(RDX)
			a.StoreSDIdx(R12, RDX, 1, 0, 0)
			g.next()

			a.Bind(pushBar)
			a.Store(RDI, scr(sV1), RAX)
			a.OpImm(Sub, RDX, heapValueArrayHdrSize>>3, false)
			barDone := a.NewLabel()
			g.elemBarrier(RCX, RDX, R8, R9, RSI, barDone)
			a.Bind(barDone)
			a.Load(RAX, RDI, scr(sV1))
			a.Jmp(pushDone)

			a.Bind(pushAlloc)
			const pushInitCap = 4
			const pushVASize = 16 + pushInitCap*8
			a.Load(RDX, RDI, ncHeapCursor)
			a.Load(RCX, RDX, 0) // cur
			a.Load(RAX, RDI, ncHeapLimit)
			a.Load(RAX, RAX, 0) // lim
			a.Op(Sub, RAX, RCX, true)
			a.OpImm(Cmp, RAX, pushVASize, true)
			a.Jcc(CondB, pushSlow)
			a.Lea(RAX, RCX, pushVASize)
			a.Store(RDX, 0, RAX)
			// vaRef = (cur - cageBase) >> 3 in RDX.
			a.MovRR(RDX, RCX)
			base = g.cage(RAX)
			a.Op(Sub, RDX, base, true)
			a.ShiftImm(Shr, RDX, 3, true)
			vaHdr0 := uint64(heapKindValueArray) | uint64(heapColorYoung|heapFlagLogged)<<8
			a.MovImm(RAX, vaHdr0)
			a.Store(RCX, 0, RAX)
			vaHdr1 := uint64(pushInitCap) | uint64(1)<<32
			a.MovImm(RAX, vaHdr1)
			a.Store(RCX, 8, RAX)
			a.Load(RAX, RDI, scr(sWin))
			a.Load(R9, RAX, 16) // win[2]
			a.Store(RCX, 16, R9)
			a.Lea(RAX, RDX, 2)
			a.Store32(RSI, offArrElems, RAX)
			a.MovImm(RAX, 1)
			a.Store32(RSI, offArrLen, RAX)
			a.TestMem8(RSI, offHdrFlags, heapFlagLogged)
			a.Jcc(CondE, pushObjBar)
			pushOne := a.NewLabel()
			a.Bind(pushOne)
			a.Load(RAX, RBX, 0)
			a.Load(R9, RDI, ncOne)
			g.decB(RDX)
			a.StoreIdx(R12, RDX, 1, 0, R9)
			g.next()

			a.Bind(pushObjBar)
			a.Load(R8, RDI, scr(sE))
			g.callRememberObj(R8, pushOne)
			a.Jmp(pushOne)

			// Array.prototype.pop (0 args) on a non-empty dense array.
			a.Bind(popFast)
			a.MovRR32(R8, RAX)
			a.ShiftImm(Shr, R8, 8, false)
			a.OpImm(And, R8, 0xFF, false)
			a.Op(Test, R8, R8, false)
			a.Jcc(CondNE, builtinSlow)
			a.Load(R8, RDI, ncRT)
			a.Load(R8, R8, offRtMeter)
			a.Op(Test, R8, R8, true)
			a.Jcc(CondNE, builtinSlow)
			a.Load(R9, RSI, 8)
			g.checkTagRef(R8, R9, RDX, objTagHigh, builtinSlow)
			base = g.cage(RCX)
			a.LeaIdx(RSI, base, R8, 8, 0)
			a.LoadU8(R9, RSI, offHdrKind)
			a.OpImm(Cmp, R9, int32(ClassArray), false)
			a.Jcc(CondNE, builtinSlow)
			wantPop := objArrayLengthWritable | objHasExt
			forbidPop := objHasSparseElements | objMappedArguments | objSharedElems
			a.LoadU16(R9, RSI, offHdrAux16)
			a.OpImm(And, R9, int32(wantPop|forbidPop), false)
			a.OpImm(Cmp, R9, int32(wantPop), false)
			a.Jcc(CondNE, builtinSlow)
			a.LoadU32(RDX, RSI, offArrElems)
			a.Op(Test, RDX, RDX, false)
			a.Jcc(CondE, builtinSlow)
			a.LoadU32(R8, RSI, offArrLen)
			a.Op(Test, R8, R8, false)
			a.Jcc(CondE, builtinSlow)
			a.OpImm(Sub, R8, 1, false)
			a.LeaIdx(RCX, base, RDX, 8, 0)
			a.LoadIdx(R9, RCX, R8, 8, 0)
			a.CmpMem(R9, RDI, ncHole, true)
			a.Jcc(CondE, builtinSlow)
			a.Load(RDX, RDI, ncUndef)
			a.StoreIdx(RCX, R8, 8, 0, RDX)
			a.Store32(RSI, offArrLen, R8)
			g.decB(RDX)
			a.StoreIdx(R12, RDX, 1, 0, R9)
			g.next()
		})
	}

	// Leaf answers without a frame (regLeafArg, regLeafConst, leafUp).
	g.calls = append(g.calls, func() {
		a.Bind(leafCheck)
		a.Load(R8, RCX, offERC)
		a.LoadU8(RDX, R8, offRCLeaf)
		a.OpImm(Cmp, RDX, regLeafCode, false)
		a.Jcc(CondE, upLeaf)
		a.OpImm(Cmp, RDX, regLeafArg, false)
		enterLeaf := a.NewLabel()
		thisLeaf := enterLeaf
		if g.leaves() {
			thisLeaf = upLeaf
		}
		a.Jcc(CondB, thisLeaf)
		// regLeafConst if != regLeafArg
		a.Load(R9, R8, offRCLeafVal)
		a.Jcc(CondNE, leafStore)
		// regLeafArg: param if leafArg < argc else Undefined.
		a.Load(R9, RDI, ncUndef)
		a.LoadS32(RDX, R8, offRCLeafArg)
		a.LoadU8(R8, RBX, 1)
		a.Op(Cmp, RDX, R8, true)
		a.Jcc(CondGE, leafStore)
		a.LoadIdx(R9, RSI, RDX, 8, 16)
		a.Bind(leafStore)
		g.decB(RDX)
		a.StoreIdx(R12, RDX, 1, 0, R9)
		g.next()

		a.Bind(upLeaf)
		a.LoadS32(RDX, R8, offRCLeafUp)
		a.OpImm(Sub, RDX, 1, true)
		mathLeaf := enterLeaf
		if g.leaves() {
			mathLeaf = a.NewLabel()
			g.late = append(g.late, func() { g.binaryLeaf(mathLeaf, enterLeaf) })
		}
		a.Jcc(CondS, mathLeaf)
		a.LoadU32(R9, RCX, offECallee)
		g.refToPtr(R9, R9, R8)
		a.LeaIdx(R9, R9, RDX, 4, heap.FunctionHdrSize)
		a.LoadU32(RDX, R9, 0)
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondE, g.exit)
		g.refToPtr(R9, RDX, R8)
		a.LoadU32(RDX, R9, offHdrAux32)
		g.refToPtr(R9, RDX, R8)
		a.Load(R9, R9, 0)
		a.Jmp(leafStore)

		a.Bind(enterLeaf)
		a.LoadU8(R9, RCX, offEKind)
		a.OpImm(And, R9, ^(regCallOut | regCallLeaf), false)
		a.Jmp(notLeaf)

		// Same-template closure check: if win[0] (oRef in RDX) is a plain closure
		// of the cached closureCode/regCode/realm, update e.callee & e.cl and enter.
		a.Bind(tmpl)
		if method {
			throughL := a.NewLabel()
			a.TestMem8(RCX, offEKind, uint8(regCallThrough))
			a.Jcc(CondNE, throughL)
			g.outOfLine(func() {
				a.Bind(throughL)
				g.through()
			})
		}
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondE, miss)
		a.LoadU8(R8, RCX, offEKind)
		a.OpImm(And, R8, int32(^(regCallOut|regCallLeaf)&0xff), false)
		a.OpImm(Cmp, R8, regCallEnter, false)
		a.Jcc(CondB, miss)
		a.OpImm(Cmp, R8, regCallObjThis, false)
		a.Jcc(CondA, miss)
		g.refToPtr(R9, RDX, R8)
		a.LoadU8(R8, R9, offHdrKind)
		a.OpImm(Cmp, R8, int32(ClassFunction), false)
		a.Jcc(CondNE, miss)
		a.Load(R9, R9, offFuncExtern)
		a.Op(Test, R9, R9, true)
		a.Jcc(CondE, miss)
		a.Load(R8, R9, offESData)
		a.CmpMem(R8, RDI, ncFuncType, true)
		a.Jcc(CondNE, miss)
		a.Load(R9, R9, offESData+8)
		a.LoadU8(R8, R9, offFDBound)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondNE, miss)
		a.LoadU8(R8, R9, offFDArrow)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondNE, miss)
		a.Load(R8, R9, offFDExtra)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondNE, miss)
		a.Load(R9, R9, offFDClosure)
		a.Op(Test, R9, R9, true)
		a.Jcc(CondE, miss)
		a.Load(R8, RCX, offECl)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, miss)
		a.Load(RAX, R9, offClCode)
		a.CmpMem(RAX, R8, offClCode, true)
		a.Jcc(CondNE, miss)
		a.Load(RAX, R9, offClRealm)
		a.CmpMem(RAX, R8, offClRealm, true)
		a.Jcc(CondNE, miss)
		a.Load(RAX, R9, offClCode)
		a.AddMem(RAX, RDI, ncCCBase)
		a.Load(RAX, RAX, offCCReg)
		a.CmpMem(RAX, RCX, offERC, true)
		a.Jcc(CondNE, miss)
		// Match. The entry takes the closure only in a template that the next
		// minor collection looks through: the first since the last one goes
		// to Go, which lists the template (regCallsHold).
		a.Load(RAX, RDI, ncCl)
		a.Load(RAX, RAX, offClCode)
		a.AddMem(RAX, RDI, ncCCBase)
		a.TestMem8(RAX, ccRel(off("closureCode.regCallsYoung")), 0xFF)
		a.Jcc(CondE, miss)
		// Update e.callee = oRef, e.cl = cl (via ptrStore), then retry hitKind.
		a.Store32(RCX, offECallee, RDX)
		a.Store(RDI, scr(sE), RCX)
		a.Store(RDI, scr(sWin), RSI)
		a.MovRR(RAX, RCX)
		a.OpImm(Add, RAX, offECl, true)
		a.MovRR(RCX, R9)
		g.ptrStore()
		a.Load(RCX, RDI, scr(sE))
		a.Load(RSI, RDI, scr(sWin))
		a.Load(RAX, RBX, 0)
		a.Jmp(hitKind)

		// Cache miss: ask exitStub to call nativeCallMiss.
		a.Bind(miss)
		a.Load(RAX, RBX, 0)
		a.StoreImm(RDI, ncMiss, 1)
		a.Jmp(g.exit)
	})

	// Enter callee frame natively: RCX = &calls[C], RSI = win, R9 = kind.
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
func (g *nativeGen) lightCall(fn int32) { g.lightCallW(fn, false) }

// lightCallW is lightCall, keeping RAX as given when given is true (used by
// through() when invoking a builtin via Function.prototype.call with adjusted A/X).
func (g *nativeGen) lightCallW(fn int32, given bool) {
	a := g.a
	a.CmpMemImm8(RDI, ncTopOK, 0)
	a.Jcc(CondE, g.exit)
	if given {
		a.Store(RDI, scr(sV0), RAX)
	}
	g.exitState()
	if given {
		a.Load(RAX, RDI, scr(sV0))
	}
	a.Load(RDX, RDI, ncRT)
	a.Store(RDX, offRtBackEdges, R11)
	a.LeaLabel(R8, g.exitAfter)
	a.Store(RDI, ncAfter, R8)
	// nativeBuiltin/nativeJITCall(st.regs, w, pc, st): w in RBX, pc in RCX.
	a.MovRR(RBX, RAX)
	a.Load(RSI, RDI, ncTop)
	a.Load(RAX, RSI, offStRegs)
	a.Load(RDX, RDI, fn)
	a.JmpMem(RDI, ncCallH)
}

// enter enters a cached callee in RCX with window in RSI, kind in R9, and
// instruction word (argc in bits 8..15) in RAX. Supports plain, owned,
// bridging, in-place, jitting, and linking modes.
func (g *nativeGen) enter(mode int, jitCall Label) {
	a := g.a
	bail := g.exit
	if g.jitting {
		bail = jitCall
	}
	if !g.bridging && !g.jitting && !g.inPlace {
		a.Load(R8, RCX, offECl)
		a.Load(RDX, R8, offClCode)
		a.AddMem(RDX, RDI, ncCCBase)
		a.TestMem8(RDX, offCCJITEnters, 0xFF)
		a.Jcc(CondNE, jitCall)
	}
	a.Load(RDX, RCX, offERC)
	ctorMode := mode == enterNew || mode == enterSuper || mode == enterReflect
	if !ctorMode {
		a.TestMem8(RDX, offRCNewTarget, 0xFF)
		a.Jcc(CondNE, bail)
	}

	// Save e, win, rc, kind in scratch.
	a.Store(RDI, scr(sE), RCX)
	a.Store(RDI, scr(sWin), RSI)
	a.Store(RDI, scr(sRC), RDX)
	a.Store(RDI, scr(sKind), R9)

	// argc: already stored in sArgc by through/applyW/superW/reflect, else X(w).
	if mode != enterThrough && mode != enterApply && mode != enterSuper && mode != enterReflect {
		a.MovRR32(R8, RAX)
		a.ShiftImm(Shr, R8, 8, false)
		a.OpImm(And, R8, 0xFF, false)
		a.Store(RDI, scr(sArgc), R8)
	}

	// base = (win - r.stack.ptr) / 8; top = base + rc.numRegs.
	a.Load(R9, RDI, ncRT)
	a.MovRR(RCX, RSI)
	a.Load(R8, R9, offRtStack)
	a.Op(Sub, RCX, R8, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.Store(RDI, scr(sBase), RCX)
	a.LoadS32(R8, RDX, offRCNumRegs)
	a.Op(Add, RCX, R8, true)
	a.Store(RDI, scr(sTop), RCX)

	// Check top <= r.stackEnd.
	a.CmpMem(RCX, R9, offRtStackEnd, true)
	a.Jcc(CondA, bail)

	// Check frameDepth < maxFrames and interrupt counter > 1.
	a.Load(RCX, R9, offRtFrameDepth)
	a.CmpMem(RCX, R9, offRtMaxFrames, true)
	a.Jcc(CondGE, bail)
	a.Load(R8, R9, offRtInterrupt)
	a.OpImm(Cmp, R8, 1, true)
	a.Jcc(CondLE, bail)

	frameless := g.bridging
	if !frameless {
		// Check frame block room and compute nf = &r.cur[off] (or otherBlock).
		other, slot := a.NewLabel(), a.NewLabel()
		a.Load(R8, R9, offRtFrameBase)
		a.Op(Sub, RCX, R8, true)
		a.CmpMem(RCX, R9, offRtCur+8, true)
		a.Jcc(CondAE, other)
		a.MovImm(R8, uint64(sizeFrame))
		a.Imul(RCX, R8)
		a.AddMem(RCX, R9, offRtCur)
		a.Bind(slot)
		a.Store(RDI, scr(sNF), RCX)
		g.outOfLine(func() { g.otherBlock(other, slot, bail) })
	}

	// If !rc.args: if argc > rc.keep, exit only under WithNodeQuirks (regKeepWindow).
	// If rc.args (or ctorMode): verify nf has no stale fields (when !frameless) and
	// argStack has room when rc.args != 0. What keeps no arguments, as most calls
	// do, falls through to the commit point.
	stale := func() {
		a.Load(RAX, RCX, offFThisRef)
		a.Op(Test, RAX, RAX, true)
		a.Jcc(CondNE, bail)
		a.Load(RAX, RCX, offFWith)
		a.Op(Test, RAX, RAX, true)
		a.Jcc(CondNE, bail)
		a.LoadU32(RAX, RCX, offFEvalVars)
		a.Op(Test, RAX, RAX, false)
		a.Jcc(CondNE, bail)
		a.Load(RAX, RCX, offFNative+8)
		a.Op(Test, RAX, RAX, true)
		a.Jcc(CondNE, bail)
	}
	argsPre, manyArgs, keepDone, setUp, commit := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	if ctorMode && !frameless {
		stale()
	}
	a.TestMem8(RDX, offRCArgs, 0xFF)
	a.Jcc(CondNE, argsPre)
	a.Load(R8, RDI, scr(sArgc))
	a.LoadU16(RAX, RDX, offRCKeep)
	a.Op(Cmp, R8, RAX, true)
	a.Jcc(CondG, manyArgs)
	a.Bind(keepDone)
	g.outOfLine(func() {
		a.Bind(manyArgs)
		a.LoadU8(RAX, R9, offRtNodeQuirks)
		a.Op(Test, RAX, RAX, false)
		a.Jcc(CondNE, bail)
		a.Jmp(keepDone)
	})
	if ctorMode || frameless {
		a.StoreImm(RDI, scr(sI), 0)
	}

	// setUpFrame populates nf where rc.args != 0 or mode == enterNew, its
	// arguments' copy in sI, and leaves RSI = win, RDX = rc and R9 = rt.
	setUpFrame := func() {
		// nf.cl = e.cl (ptrStore).
		a.Load(RAX, RDI, scr(sNF))
		if offFCl != 0 {
			a.OpImm(Add, RAX, offFCl, true)
		}
		a.Load(RCX, RDI, scr(sE))
		a.Load(RCX, RCX, offECl)
		g.ptrStore()
		// nf.args.ptr = scr(sI) (ptrStore).
		a.Load(RAX, RDI, scr(sNF))
		a.OpImm(Add, RAX, offFArgs, true)
		a.Load(RCX, RDI, scr(sI))
		g.ptrStore()
		// nf.locals.ptr = win + 16 (ptrStore).
		a.Load(RAX, RDI, scr(sNF))
		a.OpImm(Add, RAX, offFLocals, true)
		a.Load(RCX, RDI, scr(sWin))
		a.OpImm(Add, RCX, 16, true)
		g.ptrStore()
		if ctorMode {
			// nf.thisRef = scr(sThisRef); ctx.thisRef = nil.
			a.Load(RAX, RDI, scr(sNF))
			a.OpImm(Add, RAX, offFThisRef, true)
			a.Load(RCX, RDI, scr(sThisRef))
			g.ptrStore()
			a.Lea(RAX, RDI, ncThisRef)
			a.Op(Xor, RCX, RCX, false)
			g.ptrStore()
		}
		// Reload nf, rc, win and fill non-pointer fields of nf.
		a.Load(RCX, RDI, scr(sNF))
		a.Load(RDX, RDI, scr(sRC))
		a.Load(RSI, RDI, scr(sWin))
		if ctorMode {
			// Only record args len when rc.args != 0 (otherwise 0).
			a.Op(Xor, R8, R8, false)
			a.TestMem8(RDX, offRCArgs, 0xFF)
			argsLenDone := a.NewLabel()
			a.Jcc(CondE, argsLenDone)
			a.Load(R8, RDI, scr(sArgc))
			a.Bind(argsLenDone)
		} else {
			a.Load(R8, RDI, scr(sArgc))
		}
		a.Store(RCX, offFArgs+8, R8)
		a.Store(RCX, offFArgs+16, R8)
		a.LoadS32(R8, RDX, offRCParams)
		a.Store(RCX, offFLocals+8, R8)
		a.Store(RCX, offFLocals+16, R8)
		a.Load(R8, RDI, scr(sE))
		a.LoadU32(R8, R8, offECallee)
		a.Store32(RCX, offFCallee, R8)
		a.Load(R8, RDI, scr(sBase))
		a.Store(RCX, offFBase, R8)
		if ctorMode {
			// nf.this = win[1], nf.newTarget = win[0] (or scr(sNewTgt) for super/reflect).
			a.Load(R8, RSI, 8)
			a.Store(RCX, offFThis, R8)
			if mode == enterSuper || mode == enterReflect {
				a.Load(R8, RDI, scr(sNewTgt))
			} else {
				a.Load(R8, RSI, 0)
			}
			a.Store(RCX, offFNewTgt, R8)
		} else {
			a.Load(R8, RDI, ncUndef)
			a.Store(RCX, offFThis, R8)
			a.Store(RCX, offFNewTgt, R8)
		}
		a.Load(R9, RDI, ncRT)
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
		a.Load(R8, RDI, scr(sArgc))
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, argsRoom)
		a.Load(RAX, R9, offRtArgStack+8)
		a.Op(Add, RAX, R8, true)
		a.CmpMem(RAX, R9, offRtArgStack+16, true)
		a.Jcc(CondA, bail)
		a.Bind(argsRoom)

		// No exits past here: copy argc args to r.argStack before the locals
		// are zeroed, saving old len in sKa (for bridgeIn) and args ptr in sI
		// (preserving sV0/sThisRef for enterNew).
		a.StoreImm(RDI, scr(sI), 0)
		a.Load(RAX, R9, offRtArgStack+8)
		a.Store(RDI, scr(sKa), RAX)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, argsCopied)
		a.Load(RCX, R9, offRtArgStack)
		a.LeaIdx(RCX, RCX, RAX, 8, 0)
		a.Store(RDI, scr(sI), RCX)
		a.Op(Add, RAX, R8, true)
		a.Store(R9, offRtArgStack+8, RAX)
		a.Op(Xor, RAX, RAX, false)
		copyLoop := a.NewLabel()
		a.Bind(copyLoop)
		a.LoadIdx(R9, RSI, RAX, 8, 16)
		a.StoreIdx(RCX, RAX, 8, 0, R9)
		a.OpImm(Add, RAX, 1, true)
		a.Op(Cmp, RAX, R8, true)
		a.Jcc(CondB, copyLoop)
		a.Load(R9, RDI, ncRT)
		a.Bind(argsCopied)

		switch {
		case frameless:
		case ctorMode:
			a.Jmp(setUp)
			return
		default:
			setUpFrame()
			framedDone := a.NewLabel()
			a.Load(R8, RDI, ncDepth)
			a.CmpMem(R8, RDI, ncFramed, true)
			a.Jcc(CondNE, framedDone)
			a.IncMem(RDI, ncFramed)
			a.Bind(framedDone)
		}
		a.Jmp(commit)
	})

	// --- Commit point: no exits past here ---
	a.Bind(commit)

	// Decrement interruptCounter.
	a.DecMem(R9, offRtInterrupt)

	// The caller's pc + 1 on its Go frame, which a stack trace reads. For a
	// call a level of optimized code makes (jitting) the pc is the call's
	// description's, and RBX, which the callee's record keeps, the start of
	// the frame's code (jitSetUp): an address in it, but no call's. No number
	// is taken from it: the frame's return goes on in the level's code
	// (jitBack, linkBack), and Go ends it by the level's context (vm's
	// jitInEnd, before nativePop's pc is read).
	if g.jitting {
		// The run's own level's, whose frame this is; a native callee's
		// level's is of the callee's code, and Go gives the run's frame
		// its own call's before it reads it (vm's jitInMakeFrames).
		a.Load(RAX, RDI, off("nativeCtx.jitL"))
		a.Load(RAX, RAX, abi.OffGoState)
		a.LoadU32(RAX, RAX, offGoCallPC)
	} else {
		a.MovRR(RAX, RBX)
		a.Load(R8, RDI, ncCodeBase)
		a.Op(Sub, RAX, R8, true)
		a.ShiftImm(Shr, RAX, 3, true)
	}
	a.OpImm(Add, RAX, 1, true)
	a.Load(R8, RDI, ncNF)
	a.Store32(R8, offFPC, RAX)

	// Update stackTop / stackHigh.
	a.Load(RAX, RDI, scr(sTop))
	a.Load(R8, R9, offRtStackTop)
	a.Op(Cmp, RAX, R8, true)
	topOK, high, this, thisOK := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Jcc(CondLE, topOK)
	a.Store(R9, offRtStackTop, RAX)
	a.CmpMem(RAX, R9, offRtStackHigh, true)
	a.Jcc(CondG, high)
	a.Bind(topOK)

	// If kind == regCallThis, write win[1] = e.this.
	a.Load(R8, RDI, scr(sKind))
	a.OpImm(Cmp, R8, regCallThis, false)
	a.Jcc(CondE, this)
	a.Bind(thisOK)
	g.outOfLine(func() {
		a.Bind(high)
		a.Store(R9, offRtStackHigh, RAX)
		a.Jmp(topOK)
		a.Bind(this)
		a.Load(RAX, RDI, scr(sE))
		a.Load(RAX, RAX, offEThis)
		a.Store(RSI, 8, RAX)
		a.Jmp(thisOK)
	})

	// Zero-init missing params + locals to Undefined:
	// i = min(argc, params); end = params + inits; win[2+i .. 2+end) = Undefined.
	a.Load(R8, RDI, scr(sArgc))
	a.LoadS32(RAX, RDX, offRCParams)
	past, minOK, initLoop, initDone := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Op(Cmp, R8, RAX, true)
	a.Jcc(CondG, past)
	a.Bind(minOK)
	a.LoadS32(R9, RDX, offRCInits)
	a.Op(Add, RAX, R9, true)
	a.Op(Cmp, R8, RAX, true)
	a.Jcc(CondL, initLoop)
	a.Bind(initDone)
	g.outOfLine(func() {
		a.Bind(past)
		a.MovRR(R8, RAX)
		a.Jmp(minOK)
		a.Bind(initLoop)
		a.Load(R9, RDI, ncUndef)
		again := a.NewLabel()
		a.Bind(again)
		a.StoreIdx(RSI, R8, 8, 16, R9)
		a.OpImm(Add, R8, 1, true)
		a.Op(Cmp, R8, RAX, true)
		a.Jcc(CondL, again)
		a.Jmp(initDone)
	})

	// Write 4-slot nativeRecord below win (offsets -32, -24, -16, -8).
	switch {
	case g.linking:
		a.LeaLabel(RAX, g.linkBackL)
	case g.jitting:
		a.LeaLabel(RAX, g.jitBackL)
	case g.owned:
		a.Load(RAX, RDI, off("nativeCtx.blRet"))
	case mode == enterApply:
		a.LeaLabel(RAX, g.contA)
	case mode == enterSuper:
		a.LeaLabel(RAX, g.contSuper)
	default:
		a.LeaLabel(RAX, g.contB)
	}
	a.Store(RSI, recRet, RAX)
	a.Load(RAX, RDI, ncCl)
	a.Store(RSI, recClos, RAX)
	a.Store(RSI, recPC, RBX)
	a.Store(RSI, recBase, R12)

	if frameless {
		// Bridge entry: record levelKept / levelCtor, leave win in R12,
		// and jump to bridgeIn (marking jitCall if jitting).
		keptDone := a.NewLabel()
		a.Op(Xor, RCX, RCX, false)
		a.TestMem8(RDX, offRCArgs, 0xFF)
		a.Jcc(CondE, keptDone)
		a.Load(RCX, RDI, scr(sArgc))
		a.OpImm(Add, RCX, 1, true)
		a.Bind(keptDone)
		a.Store(RDI, off("nativeCtx.levelKept"), RCX)
		if ctorMode {
			a.StoreImm(RDI, off("nativeCtx.levelCtor"), 1)
		} else {
			a.StoreImm(RDI, off("nativeCtx.levelCtor"), 0)
		}
		a.MovRR(R12, RSI)
		if g.jitting {
			g.jitMark()
		}
		g.bridgeEnter()
		return
	}

	// Increment frameDepth / frameHigh and mark nf.regKind.
	a.Load(RCX, RDI, scr(sNF))
	a.Load(R9, RDI, ncRT)
	a.Load(RAX, R9, offRtFrameDepth)
	a.OpImm(Add, RAX, 1, true)
	a.Store(R9, offRtFrameDepth, RAX)
	a.CmpMem(RAX, R9, offRtFrameHigh, true)
	fhUp, fhOK := a.NewLabel(), a.NewLabel()
	a.Jcc(CondG, fhUp)
	a.Bind(fhOK)
	g.outOfLine(func() {
		a.Bind(fhUp)
		a.Store(R9, offRtFrameHigh, RAX)
		a.Jmp(fhOK)
	})
	switch {
	case mode == enterSuper:
		a.MovImm(RAX, uint64(regFrameSuper))
	case ctorMode:
		a.MovImm(RAX, uint64(regFrameConstruct))
	default:
		// regFrameEnter where rc.args, a bool, says so.
		if regFrameEnter != regFrameCall+1 {
			panic("nativegen: regFrameEnter is not regFrameCall's next")
		}
		a.LoadU8(RAX, RDX, offRCArgs)
		a.OpImm(Add, RAX, regFrameCall, false)
	}
	a.Store8(RCX, offFRegKind, RAX)
	a.Op(Xor, RAX, RAX, false)
	a.Store32(RCX, offFPC, RAX)
	a.Store(RCX, offFOpenUp+8, RAX)

	// Switch context & pinned registers to callee.
	if ctorMode {
		framedDone := a.NewLabel()
		a.Load(R8, RDI, ncDepth)
		a.CmpMem(R8, RDI, ncFramed, true)
		a.Jcc(CondNE, framedDone)
		a.IncMem(RDI, ncFramed)
		a.Bind(framedDone)
	}
	a.IncMem(RDI, ncDepth)
	a.IncMem(RDI, ncMade)
	a.StoreImm(RDI, ncTopOK, 0)
	a.Store(RDI, ncNF, RCX)
	a.Store(RDI, ncRC, RDX)
	a.Load(RAX, RDI, scr(sE))
	a.Load(R8, RAX, offECl)
	a.Store(RDI, ncCl, R8)
	a.Load(R8, R8, offClCode)
	a.AddMem(R8, RDI, ncCCBase)
	a.Store(RDI, ncCC, R8)
	// ic = len(cc.ic) > 0 ? &cc.ic[0] : 0
	a.Op(Xor, R15, R15, false)
	a.Load(R9, R8, offCCIC+8)
	a.Op(Test, R9, R9, true)
	noIC := a.NewLabel()
	a.Jcc(CondE, noIC)
	a.Load(R15, R8, offCCIC)
	a.Bind(noIC)
	a.Store(RDI, ncIC, R15)
	// regs = win - locals*8
	a.LoadS32(R8, RDX, offRCLocals)
	a.ShiftImm(Shl, R8, 3, true)
	a.MovRR(R12, RSI)
	a.Op(Sub, R12, R8, true)
	a.Store(RDI, ncRegs, R12)
	// ip = codeBase = rc.code
	a.Load(RBX, RDX, offRCCode)
	a.Store(RDI, ncCodeBase, RBX)

	switch {
	case g.jitting:
		g.jitEnter()
	case g.inPlace:
		g.inPlaceIn()
	case g.owned:
		noCode := a.NewLabel()
		a.Load(RDX, RDI, ncCC)
		a.Load(RDX, RDX, ccRel(off("closureCode.jitBLEntry")))
		a.Op(Test, RDX, RDX, true)
		a.Jcc(CondE, noCode)
		a.Load(R13, RDI, off("nativeCtx.disp"))
		a.Load(R13, R13, off("nativeTable.addr"))
		a.Load(R13, R13, 8*int32(blSlotBL()))
		a.Store(RDI, ncTable, R13)
		a.JmpReg(RDX)
		a.Bind(noCode)
		a.Load(R13, RDI, off("nativeCtx.disp"))
		a.Load(R13, R13, off("nativeTable.addr"))
		a.Store(RDI, ncTable, R13)
		g.dispatch()
	default:
		g.dispatch()
	}
}

// ret emits ret (undef=false) and ret_undef (undef=true).
func (g *nativeGen) ret(undef bool) {
	a := g.a
	baseRet := a.NewLabel()
	// Load return value into R9.
	if undef {
		a.Load(R9, RDI, ncUndef)
	} else {
		g.decA(RDX)
		a.LoadIdx(R9, R12, RDX, 1, 0)
	}

	// If depth == 0, return to nativeRun via retDone = 1.
	a.Load(RCX, RDI, ncDepth)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, baseRet)

	// Natively pop regFrameCall, regFrameEnter, regFrameConstruct, regFrameSuper,
	// and regFrameGenStep frames; close any open upvalues natively.
	a.Load(RSI, RDI, ncNF)
	a.LoadU8(RCX, RSI, offFRegKind)
	checkOpen, closeUps, popEnter, popFrame, ctorCheck, superCheck :=
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	// A plain call's frame falls through to popFrame.
	notCall := a.NewLabel()
	a.OpImm(Cmp, RCX, regFrameCall, false)
	a.Jcc(CondNE, notCall)
	a.Load(RDX, RSI, offFOpenUp+8)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondNE, closeUps)

	g.late = append(g.late, func() {
		a.Bind(notCall)
		a.OpImm(Cmp, RCX, regFrameEnter, false)
		a.Jcc(CondE, checkOpen)
		a.OpImm(Cmp, RCX, regFrameConstruct, false)
		a.Jcc(CondE, ctorCheck)
		a.OpImm(Cmp, RCX, regFrameSuper, false)
		a.Jcc(CondE, superCheck)
		a.OpImm(Cmp, RCX, regFrameGenStep, false)
		a.Jcc(CondE, g.genRet)
		a.Jmp(g.exit)

		a.Bind(superCheck)
		g.superRet(undef)
		a.Bind(ctorCheck)
		// Derived constructor (nf.thisRef != nil): returning non-object leaves to Go.
		plainCtor, haveObj := a.NewLabel(), a.NewLabel()
		a.Load(RAX, RSI, offFThisRef)
		a.Op(Test, RAX, RAX, true)
		a.Jcc(CondE, plainCtor)
		if undef {
			a.Jmp(g.exit)
		} else {
			g.checkTagRef(RDX, R9, RAX, objTagHigh, g.exit)
		}
		// Clear nf.thisRef (and thisBinding.value if cellThis) before returning.
		a.Store(RDI, scr(sV0), R9)
		a.Load(R8, RDI, ncRC)
		a.TestMem8(R8, off("regCode.cellThis"), 0xFF)
		noCell := a.NewLabel()
		a.Jcc(CondE, noCell)
		a.Load(RAX, RSI, offFThisRef)
		a.Load(R8, RDI, ncUndef)
		a.Store(RAX, off("thisBinding.value"), R8)
		a.Bind(noCell)
		a.Lea(RAX, RSI, offFThisRef)
		a.Op(Xor, RCX, RCX, false)
		g.ptrStore()
		a.Load(R9, RDI, scr(sV0))
		a.Load(RSI, RDI, ncNF)
		a.Bind(plainCtor)
		// Non-object return from a base constructor returns win[1] (this).
		if !undef {
			g.tagged(RAX, R9, objTagHigh)
			a.Jcc(CondE, haveObj)
		}
		a.Load(RDX, RDI, ncRC)
		a.LoadS32(RCX, RDX, offRCLocals)
		a.LeaIdx(R8, R12, RCX, 8, 0)
		a.Load(R9, R8, 8)
		a.Bind(haveObj)
		a.MovImm(RCX, uint64(regFrameEnter))
		a.Store8(RSI, offFRegKind, RCX)

		a.Bind(checkOpen)
		a.Load(RDX, RSI, offFOpenUp+8)
		a.Op(Test, RDX, RDX, true)
		a.Jcc(CondNE, closeUps)

		a.Bind(popEnter)
		a.LoadU8(RCX, RSI, offFRegKind)
		a.OpImm(Cmp, RCX, regFrameEnter, false)
		a.Jcc(CondNE, popFrame)

		// regFrameEnter: pop r.argStack.len -= len(nf.args) and clear nf.args len/cap
		// without ptrStore (r.argStack holds non-pointer 8-byte Values; nativeMakeCall
		// clears f.args when materializing regFrameCall).
		a.Load(R8, RSI, offFArgs+8)
		a.Load(RDX, RDI, ncRT)
		a.Load(RCX, RDX, offRtArgStack+8)
		a.Op(Sub, RCX, R8, true)
		a.Store(RDX, offRtArgStack+8, RCX)
		a.Op(Xor, RCX, RCX, false)
		a.Store(RSI, offFArgs+8, RCX)
		a.Store(RSI, offFArgs+16, RCX)
		a.Jmp(popFrame)
	})

	// Clear regKind and pop Go frameDepth.
	a.Bind(popFrame)
	a.Op(Xor, RCX, RCX, false)
	a.Store8(RSI, offFRegKind, RCX)
	a.Load(R8, RDI, ncRT)
	a.DecMem(R8, offRtFrameDepth)

	// Compute ended window R8 = regs + rc.locals*8 (nativeRecord at R8-32..R8-8).
	a.Load(RDX, RDI, ncRC)
	a.LoadS32(RCX, RDX, offRCLocals)
	a.LeaIdx(R8, R12, RCX, 8, 0)

	// Decrement depth; clamp framed = min(framed, depth); topOK = 0.
	a.Load(RCX, RDI, ncDepth)
	a.OpImm(Sub, RCX, 1, true)
	a.Store(RDI, ncDepth, RCX)
	a.CmpMem(RCX, RDI, ncFramed, true)
	frOK := a.NewLabel()
	a.Jcc(CondGE, frOK)
	a.Store(RDI, ncFramed, RCX)
	a.Bind(frOK)
	a.StoreImm(RDI, ncTopOK, 0)

	// Unified continuation ABI (matching MIR returnTail):
	// RAX = return Value, R8 = ended window, RSI = caller window,
	// R9 = 0 (not a JIT level), jump to [R8 + recRet].
	a.MovRR(RAX, R9)
	a.Load(RSI, R8, recBase)
	a.Op(Xor, R9, R9, false)
	a.JmpMem(R8, recRet)

	// Base frame return: put Value in scr(sV0), retDone = 1, budget, RET.
	a.Bind(baseRet)
	a.Store(RDI, scr(sV0), R9)
	a.StoreImm(RDI, ncRetDone, 1)
	a.Store(RDI, ncBudget, R11)
	a.Ret()

	// Out-of-line: close all open upvalues on nf (Heap.CloseCell) and return to popEnter.
	g.late = append(g.late, func() {
		a.Bind(closeUps)
		a.Store(RDI, scr(sV0), R9)
		a.Store(RDI, scr(sEnd), RDX)
		a.Load(RCX, RSI, offFOpenUp)
		a.Store(RDI, scr(sI), RCX)
		a.Op(Xor, RAX, RAX, false)
		a.Store(RDI, scr(sSaved), RAX)
		loop, nextUp, doneUp := a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.Bind(loop)
		a.Load(RAX, RDI, scr(sSaved))
		a.CmpMem(RAX, RDI, scr(sEnd), true)
		a.Jcc(CondAE, doneUp)
		a.Load(RCX, RDI, scr(sI))
		a.LeaIdx(RCX, RCX, RAX, 4, 0)
		a.LoadU32(RDX, RCX, 0) // cellRef
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondE, nextUp)
		g.refToPtr(RSI, RDX, R8) // cellPtr in RSI
		a.LoadU16(R8, RSI, offHdrAux16)
		a.OpImm(And, R8, int32(heapCellOpen), false)
		a.Jcc(CondE, nextUp)
		// val = *(cageBase + cellPtr.Aux32*8)
		a.LoadU32(RCX, RSI, offHdrAux32)
		g.refToPtr(RCX, RCX, R8)
		a.Load(R9, RCX, 0)
		a.Store(RSI, offCellValue, R9)
		// cellPtr.Aux32 = cellRef + 1; cellPtr.Aux16 &^= heapCellOpen
		a.MovRR32(RCX, RDX)
		a.OpImm(Add, RCX, 1, false)
		a.Store32(RSI, offHdrAux32, RCX)
		a.LoadU16(R8, RSI, offHdrAux16)
		a.OpImm(And, R8, int32(^heapCellOpen), false)
		a.Store16(RSI, offHdrAux16, R8)
		// Object barrier on cell if val is a heap ref.
		g.objBarrier(RSI, RDX, R9, RCX, nextUp)
		a.Bind(nextUp)
		a.IncMem(RDI, scr(sSaved))
		a.Jmp(loop)
		a.Bind(doneUp)
		a.Load(RSI, RDI, ncNF)
		a.Op(Xor, RCX, RCX, false)
		a.Store(RSI, offFOpenUp+8, RCX)
		a.Load(R9, RDI, scr(sV0))
		a.Jmp(popEnter)
	})
}

// contIn unpacks the unified continuation ABI: RAX holds the 8-byte return
// Value, R8 the ended window, RSI the caller's window, and R9 the ended JIT
// level's context (0 when returning from an interpreter frame). When after !=
// nil and R9 != 0, it hands off to nativeCtx.levelEnd to pop the bridge entry
// before continuing at *after (or at state if the bridged level was framed).
// Preserves R14 (blCont's return address), or has it hold the cage's base
// (cageReg) where the variant is not the owned one.
func (g *nativeGen) contIn(after *Label) {
	a := g.a
	in := func() {
		a.Store(RDI, scr(sV0), RAX)
		a.MovRR(R12, RSI)
		a.Load(RBX, R8, recPC)
	}
	if after == nil {
		in()
		return
	}
	*after = a.NewLabel()
	ended, back, state := a.NewLabel(), *after, a.NewLabel()
	a.Op(Test, R9, R9, true)
	a.Jcc(CondNE, ended)
	in()
	a.Bind(state)
	g.outOfLine(func() {
		a.Bind(ended)
		a.MovRR(RDX, R9)
		a.Load(RDI, RDX, abi.OffNative)
		in()
		at := func(l Label) Label { return l }
		if !g.owned {
			// The level's code leaves cageReg as Go does.
			at = func(l Label) Label {
				from := a.NewLabel()
				g.outOfLine(func() {
					a.Bind(from)
					a.Load(cageReg, RDI, ncCageBase)
					a.Jmp(l)
				})
				return from
			}
		}
		a.LeaLabel(RCX, at(state))
		a.Store(RDI, scr(sI), RCX)
		a.LeaLabel(R9, at(back))
		a.JmpMem(RDI, off("nativeCtx.levelEnd"))
	})
}

// callerState restores the caller frame whose window is R12 (with the ended
// window in R8) as the top frame in RDI. Reloads R15 (ic). Preserves R14.
// step is how many Go frames the top frame's end popped, a return's one and
// a generator's step's two: after one, the caller's is the frame before the
// context's, which is still the callee's, but where the callee's was the
// first of its block.
func (g *nativeGen) callerState(step int) {
	a := g.a
	toBase, have, rcOK := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Store(RDI, ncRegs, R12)
	a.StoreImm(RDI, ncFV, 0)
	a.Load(R9, RDI, ncRT)
	a.CmpMemImm8(RDI, ncDepth, 0)
	a.Jcc(CondE, toBase)

	// depth > 0: cl = [R8 + recClos], rc = *(cc + ccBase + rcOff) (or cc.reg).
	a.Load(RCX, R8, recClos)
	a.Store(RDI, ncCl, RCX)
	a.Load(RCX, RCX, offClCode)
	a.AddMem(RCX, RDI, ncCCBase)
	a.Load(RDX, RDI, ncRCOff)
	a.LoadIdx(R8, RCX, RDX, 1, 0)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondNE, rcOK)
	a.Load(R8, RCX, offCCReg)
	a.Bind(rcOK)
	// stackTop = (callerWin - stack.ptr)/8 + rc.numRegs.
	a.MovRR(RAX, R12)
	a.Load(RDX, R9, offRtStack)
	a.Op(Sub, RAX, RDX, true)
	a.ShiftImm(Shr, RAX, 3, true)
	a.LoadS32(RDX, R8, offRCNumRegs)
	a.Op(Add, RAX, RDX, true)
	g.storeStackTop(R9, RAX)
	// nf = frameAt(frameDepth - 1).
	a.Load(RSI, R9, offRtFrameDepth)
	byDepth := func() {
		a.OpImm(Sub, RSI, 1, true)
		a.Store(RDI, scr(sI), RCX)
		g.goFrame(RSI, R9, RAX, RDX)
		a.Load(RCX, RDI, scr(sI))
		a.Jmp(have)
	}
	if step == 1 {
		block := a.NewLabel()
		a.TestImm(RSI, frameBlockSize-1, false)
		a.Jcc(CondE, block)
		a.Load(RSI, RDI, ncNF)
		a.OpImm(Sub, RSI, sizeFrame, true)
		g.outOfLine(func() {
			a.Bind(block)
			byDepth()
		})
	} else {
		byDepth()
	}
	g.outOfLine(func() { g.baseState(toBase, have) })

	a.Bind(have)
	a.Store(RDI, ncNF, RSI)
	a.Store(RDI, ncRC, R8)
	a.Load(RDX, R8, offRCCode)
	a.Store(RDI, ncCodeBase, RDX)
	a.Store(RDI, ncCC, RCX)
	a.Op(Xor, R15, R15, false)
	a.Load(RAX, RCX, offCCIC+8)
	a.Op(Test, RAX, RAX, true)
	noIC := a.NewLabel()
	a.Jcc(CondE, noIC)
	a.Load(R15, RCX, offCCIC)
	a.Bind(noIC)
	a.Store(RDI, ncIC, R15)
}

// baseState is callerState's for the run's base frame, at depth 0, from its
// state: on at have with its Go frame in RSI, its regCode in R8 and its
// closureCode in RCX.
func (g *nativeGen) baseState(toBase, have Label) {
	a := g.a
	a.Bind(toBase)
	a.Load(RAX, RDI, ncBaseTop)
	g.storeStackTop(R9, RAX)
	a.Load(RDX, RDI, ncSt)
	a.Load(R8, RDX, offStC)
	a.Load(RSI, RDX, offStF)
	a.Load(RCX, RSI, offFCl)
	a.Store(RDI, ncCl, RCX)
	a.Load(RCX, RCX, offClCode)
	a.AddMem(RCX, RDI, ncCCBase)

	a.Jmp(have)
}

// emitCont emits caller continuations contB (store to R[B]) and contA (store
// to R[A]), each preceded by its throwPrefix.
func (g *nativeGen) emitCont() {
	emit := func(lbl Label, dstA bool) {
		a := g.a
		a.Align(16)
		g.throwPrefix(lbl)
		var after Label
		g.contIn(&after)
		g.callerState(1)
		a.Bind(after)
		a.Load(RAX, RBX, 0)
		if dstA {
			g.decA(RDX)
		} else {
			g.decB(RDX)
		}
		a.Load(R9, RDI, scr(sV0))
		a.StoreIdx(R12, RDX, 1, 0, R9)
		g.next()
	}
	emit(g.contB, false)
	emit(g.contA, true)
	// contSuper: return from a super() constructor call.
	{
		a := g.a
		a.Align(16)
		g.throwPrefix(g.contSuper)
		var after Label
		g.contIn(&after)
		g.callerState(1)
		a.Bind(after)
		g.superPost()
		g.next()
	}
}

// newSite loads the call cache entry e into RCX and the window into RSI for
// RNewW, checking that win[0] is TagObject with Ref == e.callee.
func (g *nativeGen) newSite() {
	a := g.a
	a.MovRR(RCX, RAX)
	a.ShiftImm(Shr, RCX, 48, true)
	a.Load(R9, RDI, ncCC)
	a.CmpMem(RCX, R9, offCCRegCalls+8, true)
	a.Jcc(CondAE, g.exit)
	a.MovImm(R8, uint64(sizeE))
	a.Imul(RCX, R8)
	a.AddMem(RCX, R9, offCCRegCalls)
	g.decA(RDX)
	a.LeaIdx(RSI, R12, RDX, 1, 0)
	a.Load(R9, RSI, 0)
	g.checkTagRef(RDX, R9, R8, objTagHigh, g.exit)
	a.LoadU32(R8, RCX, offECallee)
	a.Op(Cmp, RDX, R8, false)
	a.Jcc(CondNE, g.exit)
}

// newW emits RNewW: checks the cached constructor entry (and bridge eligibility
// before allocating the instance when jitEnters is set), bump-allocates the
// instance natively when the constructor cache is steady-state (and runs
// LeafSetThis initializers inline), falling back to nativeNew via nativeCallH
// otherwise, and enters the constructor (or bridges into its JIT code).
func (g *nativeGen) newW() {
	a := g.a
	after, done, slowNew, enterCtor, leafInit := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	tryInit := a.NewLabel()
	g.newSite()
	a.LoadU8(R9, RCX, offEKind)
	a.OpImm(Cmp, R9, regCallConstruct, false)
	a.Jcc(CondNE, g.exit)
	a.Load(R8, RCX, offECl)
	a.Load(R8, R8, offClCode)
	a.AddMem(R8, RDI, ncCCBase)
	a.LoadU8(RDX, R8, offCCJITEnters)
	if !g.owned {
		// Ask the bridge check before allocating the object.
		checkBridge, toJIT := a.NewLabel(), a.NewLabel()
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondNE, checkBridge)
		a.Bind(toJIT)
		g.outOfLine(func() {
			a.Bind(checkBridge)
			back := a.NewLabel()
			a.LeaLabel(R8, back)
			a.JmpMem(RDI, off("nativeCtx.bridge"))
			a.Bind(back)
			a.Op(Test, RDX, RDX, false)
			a.Jcc(CondE, g.exit)
			a.Load(RAX, RBX, 0)
			a.Load(RCX, RDI, scr(sE))
			a.Load(RSI, RDI, scr(sWin))
			a.Jmp(toJIT)
		})
	} else {
		// In owned (baseline) handlers, bail before allocating unless the
		// constructor has bridgeable JIT code ready.
		toJIT := a.NewLabel()
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondE, toJIT)
		a.Load(RDX, R8, ccRel(off("closureCode.jitReg")))
		a.Op(Test, RDX, RDX, true)
		a.Jcc(CondE, g.exit)
		a.Load(R9, RDX, off("jitRegEntry.in"))
		a.Op(Test, R9, R9, true)
		a.Jcc(CondE, g.exit)
		a.Load(R9, RDX, off("jitRegEntry.code"))
		a.Op(Test, R9, R9, true)
		a.Jcc(CondE, g.exit)
		a.Bind(toJIT)
	}

	// Native bump-allocation fast path when e.ctor is populated.
	a.Load(R9, RCX, offECtor)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, slowNew)
	a.Load(R8, RCX, offEProtoShape)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, slowNew)
	a.TestMem8(R8, offShapeMarks, shapeDropped)
	a.Jcc(CondNE, slowNew)
	a.LoadU32(RDX, R8, offShapeRecordID)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, slowNew)
	a.LoadU32(R8, RCX, offECallee)
	base := g.cage(RAX)
	a.LeaIdx(R8, base, R8, 8, 0)
	a.CmpMem(RDX, R8, offHdrAux32, false)
	a.Jcc(CondNE, slowNew)
	a.LoadU32(RDX, R8, offObjVals)
	a.LeaIdx(R8, base, RDX, 8, 0)
	a.LoadS32(RDX, RCX, offEProtoIdx)
	a.LoadIdx(RDX, R8, RDX, 8, 0)
	a.LoadU32(R8, R9, offCFProto)
	a.Load(RAX, RDI, ncObjBits)
	a.Op(Or, R8, RAX, true)
	a.Op(Cmp, RDX, R8, true)
	a.Jcc(CondNE, slowNew)

	// LeafSetThis fast path vs ordinary constructor entry (R9 = cf).
	a.LoadU8(R8, R9, offCFInitN)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondNE, leafInit)

	// Ordinary/forwarder/pure constructor: require cf.enterDirect != 0 and non-dropped cf.root.
	a.LoadU8(RDX, R9, offCFEnterDirect)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, slowNew)
	a.LoadU8(RDX, R9, offCFRoom)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, slowNew)
	a.Load(R9, R9, offCFRoot)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, slowNew)
	a.TestMem8(R9, offShapeMarks, shapeDropped)
	a.Jcc(CondNE, slowNew)
	a.LoadU32(R9, R9, offShapeRecordID)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, slowNew)
	// Preserve e in scr(sE), win in scr(sWin).
	a.Store(RDI, scr(sE), RCX)
	a.Store(RDI, scr(sWin), RSI)
	a.Lea(RAX, RDX, 2)
	a.ShiftImm(Shl, RAX, 3, true) // sz
	a.Load(RSI, RDI, ncHeapCursor)
	a.Load(RCX, RSI, 0) // cur
	a.Load(RSI, RDI, ncHeapLimit)
	a.Load(RSI, RSI, 0) // lim
	a.Op(Sub, RSI, RCX, true)
	a.Op(Cmp, RSI, RAX, true)
	a.Jcc(CondB, slowNew)
	a.Op(Add, RAX, RCX, true)
	a.Load(RSI, RDI, ncHeapCursor)
	a.Store(RSI, 0, RAX)
	// ref = (cur - cageBase) >> 3 in RSI.
	a.MovRR(RSI, RCX)
	base = g.cage(RAX)
	a.Op(Sub, RSI, base, true)
	a.ShiftImm(Shr, RSI, 3, true)
	hdrLo := uint64(heapKindObject) | uint64(heapColorYoung|heapFlagLogged)<<8 | uint64(objExtensible|objInlineProps)<<16
	a.ShiftImm(Shl, R9, 32, true)
	a.MovImm(RAX, hdrLo)
	a.Op(Or, RAX, R9, true)
	a.Store(RCX, 0, RAX)
	a.Lea(RAX, RSI, 2)
	a.ShiftImm(Shl, RDX, 32, true)
	a.Op(Or, RAX, RDX, true)
	a.Store(RCX, 8, RAX)
	// regs[w.A()+1] = Obj(ref); ctx.scratch[sThisRef] = 0.
	a.Load(R9, RDI, ncObjBits)
	a.Op(Or, R9, RSI, true)
	a.Load(RSI, RDI, scr(sWin))
	a.Store(RSI, 8, R9)
	a.StoreImm(RDI, scr(sThisRef), 0)
	a.Load(RCX, RDI, scr(sE))
	a.Load(RAX, RBX, 0)
	a.Load(R8, RCX, offECtor)
	a.LoadU8(R8, R8, offCFEnterDirect)
	a.OpImm(Cmp, R8, 1, false)
	a.Jcc(CondNE, tryInit)

	a.Bind(enterCtor)
	a.MovImm(R9, uint64(regCallEnter))
	jitNew := a.NewLabel()
	g.enter(enterNew, jitNew)
	g.outOfLine(func() {
		a.Bind(leafInit)
		// R9 = cf, R8 = initN (> 0), RSI = &regs[w.A()]. Move cf into RCX.
		// The frames its bodies would have had, one or a forwarder's two,
		// are within the limit, or Go says what is done (nativeNew).
		a.MovRR(RCX, R9)
		oneFrame := a.NewLabel()
		a.Load(RDX, RDI, ncRT)
		a.Load(R9, RDX, offRtFrameDepth)
		a.LoadU32(RAX, RCX, offCFInitFn)
		a.Op(Test, RAX, RAX, false)
		a.Jcc(CondE, oneFrame)
		a.OpImm(Add, R9, 1, true)
		a.Bind(oneFrame)
		a.CmpMem(R9, RDX, offRtMaxFrames, true)
		a.Jcc(CondGE, slowNew)
		// No interrupt is looked for or counted: a body that calls nothing
		// is over before the loop or the call it is in looks for one. Counted
		// here, the calls' counter came to 1, and stayed there where nothing
		// else called: Go, which made every object from then on, counts none
		// for such a body either.
		checkProto := func(offP, offS int32) {
			skip := a.NewLabel()
			a.LoadU32(RDX, RCX, offP)
			a.Op(Test, RDX, RDX, false)
			a.Jcc(CondE, skip)
			a.Load(R9, RCX, offS)
			a.Op(Test, R9, R9, true)
			a.Jcc(CondE, slowNew)
			a.TestMem8(R9, offShapeMarks, shapeDropped)
			a.Jcc(CondNE, slowNew)
			a.LoadU32(R9, R9, offShapeRecordID)
			a.Op(Test, R9, R9, false)
			a.Jcc(CondE, slowNew)
			base := g.cage(RAX)
			a.LeaIdx(RAX, base, RDX, 8, 0)
			a.CmpMem(R9, RAX, offHdrAux32, false)
			a.Jcc(CondNE, slowNew)
			a.Bind(skip)
		}
		checkProto(offCFP1, offCFS1)
		checkProto(offCFP2, offCFS2)
		// Forwarder check (Class.create -> proto.initialize.apply): when cf.initFn != 0.
		fwdOK := a.NewLabel()
		a.LoadU32(RDX, RCX, offCFInitFn)
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondE, fwdOK)
		a.Load(R9, RCX, offCFInitCC)
		a.Op(Test, R9, R9, true)
		a.Jcc(CondE, slowNew)
		a.LoadU8(R9, R9, off("closureCode.jitEnters"))
		a.Op(Test, R9, R9, false)
		a.Jcc(CondNE, slowNew)
		// proto.Vals[initMethodIdx] == Obj(initFn)
		a.LoadU32(R9, RCX, offCFProto)
		g.refToPtr(RAX, R9, RAX)
		a.LoadU32(R9, RAX, offObjVals)
		g.refToPtr(RAX, R9, RAX)
		a.LoadS32(R9, RCX, offCFInitMethodIdx)
		a.LoadIdx(R9, RAX, R9, 8, 0)
		a.Load(RAX, RDI, ncObjBits)
		a.Op(Or, RAX, RDX, true)
		a.Op(Cmp, R9, RAX, true)
		a.Jcc(CondNE, slowNew)
		// initFn.shape == initFnShape (non-dropped)
		a.Load(R9, RCX, offCFInitFnShape)
		a.Op(Test, R9, R9, true)
		a.Jcc(CondE, slowNew)
		a.TestMem8(R9, offShapeMarks, shapeDropped)
		a.Jcc(CondNE, slowNew)
		a.LoadU32(R9, R9, offShapeRecordID)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, slowNew)
		g.refToPtr(RAX, RDX, RAX)
		a.CmpMem(R9, RAX, offHdrAux32, false)
		a.Jcc(CondNE, slowNew)
		// fnProto.shape == fnProtoShape (non-dropped) and fnProto.Vals[applyIdx] == Obj(applyFn)
		a.LoadU32(RDX, RCX, offCFFnProto)
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondE, slowNew)
		a.Load(R9, RCX, offCFFnProtoShape)
		a.Op(Test, R9, R9, true)
		a.Jcc(CondE, slowNew)
		a.TestMem8(R9, offShapeMarks, shapeDropped)
		a.Jcc(CondNE, slowNew)
		a.LoadU32(R9, R9, offShapeRecordID)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, slowNew)
		g.refToPtr(RAX, RDX, RAX)
		a.CmpMem(R9, RAX, offHdrAux32, false)
		a.Jcc(CondNE, slowNew)
		a.LoadU32(RDX, RAX, offObjVals)
		g.refToPtr(RAX, RDX, RAX)
		a.LoadS32(R9, RCX, offCFApplyIdx)
		a.LoadIdx(R9, RAX, R9, 8, 0)
		a.LoadU32(RDX, RCX, offCFApplyFn)
		a.Load(RAX, RDI, ncObjBits)
		a.Op(Or, RAX, RDX, true)
		a.Op(Cmp, R9, RAX, true)
		a.Jcc(CondNE, slowNew)
		a.Bind(fwdOK)

		a.Load(R9, RCX, offCFFinal)
		a.Op(Test, R9, R9, true)
		a.Jcc(CondE, slowNew)
		a.TestMem8(R9, offShapeMarks, shapeDropped)
		a.Jcc(CondNE, slowNew)
		a.LoadU32(R9, R9, offShapeRecordID)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, slowNew)
		a.LoadU8(RDX, RCX, offCFRoom)
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondE, slowNew)
		a.Load(RAX, RCX, offCFArgIdx)
		a.Store(RDI, scr(sI), RAX)
		a.LoadU8(RAX, RCX, offCFZeroMask)
		a.Store(RDI, scr(sV1), RAX)
		a.Store(RDI, scr(sWin), RSI)

		// Pre-validate zeroMask defaulted arguments BEFORE bumping HeapCursor.
		zeroPreDone := a.NewLabel()
		a.Op(Test, RAX, RAX, false)
		a.Jcc(CondE, zeroPreDone)
		a.Store(RDI, scr(sE), R9)    // save finalShapeID
		a.Store(RDI, scr(sTop), RDX) // save room
		a.Load(RCX, RBX, 0)
		a.ShiftImm(Shr, RCX, 8, true)
		a.MovZX8(RCX, RCX)        // argc
		a.Load(RDX, RDI, scr(sI)) // argIdx
		zPreLoop, zPreNext := a.NewLabel(), a.NewLabel()
		a.Bind(zPreLoop)
		a.TestImm(RAX, 1, false)
		a.Jcc(CondE, zPreNext)
		a.MovZX8(R9, RDX)
		a.Op(Cmp, R9, RCX, false)
		a.Jcc(CondAE, zPreNext)
		a.LoadIdx(R9, RSI, R9, 8, 16)
		a.Op(Cmp, R9, R10, true)
		a.Jcc(CondB, zPreNext)
		for _, nc := range []int32{ncUndef, ncNull, ncFalse, ncTrue} {
			a.CmpMem(R9, RDI, nc, true)
			a.Jcc(CondE, zPreNext)
		}
		// An object is true, but document.all's stand-in, whose body
		// decides.
		a.OpMem(Xor, R9, RDI, ncObjBits, true)
		a.Store(RDI, scr(sV0), RCX)
		a.MovRR(RCX, R9)
		a.ShiftImm(Shr, RCX, 32, true)
		a.Jcc(CondNE, slowNew)
		base := g.cage(RCX)
		a.LeaIdx(R9, base, R9, 8, 0)
		a.LoadU16(R9, R9, offHdrAux16)
		a.Load(RCX, RDI, scr(sV0))
		a.OpImm(And, R9, int32(objHTMLDDA), false)
		a.Jcc(CondNE, slowNew)
		a.Bind(zPreNext)
		a.ShiftImm(Shr, RDX, 8, true)
		a.ShiftImm(Shr, RAX, 1, false)
		a.Op(Test, RAX, RAX, false)
		a.Jcc(CondNE, zPreLoop)
		a.Load(R9, RDI, scr(sE))
		a.Load(RDX, RDI, scr(sTop))
		a.Bind(zeroPreDone)

		a.Lea(RAX, RDX, 2)
		a.ShiftImm(Shl, RAX, 3, true)
		a.Load(RSI, RDI, ncHeapCursor)
		a.Load(RCX, RSI, 0)
		a.Load(RSI, RDI, ncHeapLimit)
		a.Load(RSI, RSI, 0)
		a.Op(Sub, RSI, RCX, true)
		a.Op(Cmp, RSI, RAX, true)
		a.Jcc(CondB, slowNew)
		a.Op(Add, RAX, RCX, true)
		a.Load(RSI, RDI, ncHeapCursor)
		a.Store(RSI, 0, RAX)
		// ref = (cur - cageBase) >> 3 in RSI.
		a.MovRR(RSI, RCX)
		base = g.cage(RAX)
		a.Op(Sub, RSI, base, true)
		a.ShiftImm(Shr, RSI, 3, true)
		a.ShiftImm(Shl, R9, 32, true)
		a.MovImm(RAX, hdrLo)
		a.Op(Or, RAX, R9, true)
		a.Store(RCX, 0, RAX)
		a.Lea(RAX, RSI, 2)
		a.ShiftImm(Shl, RDX, 32, true)
		a.Op(Or, RAX, RDX, true)
		a.MovRR(R9, R8)
		a.ShiftImm(Shl, R9, 40, true)
		a.Op(Or, RAX, R9, true)
		a.Store(RCX, 8, RAX)
		// Save ref in scr(sV0), argc in scr(sArgc), argMask in RDX.
		a.Store(RDI, scr(sV0), RSI)
		a.Load(RAX, RBX, 0)
		a.MovRR32(R9, RAX)
		a.ShiftImm(Shr, R9, 8, false)
		a.OpImm(And, R9, 0xFF, false)
		a.Store(RDI, scr(sArgc), R9)
		a.Load(RDX, RDI, scr(sI))
		a.Load(RSI, RDI, scr(sWin))
		a.OpImm(Add, RSI, 16, true)
		a.OpImm(Add, RCX, heapObjectHdrSize, true)
		initLoop, useUndef, storeArg, chkZero, zNotNum, zSetZero := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.Bind(initLoop)
		a.MovZX8(RAX, RDX)
		a.ShiftImm(Shr, RDX, 8, true)
		a.CmpMem(RAX, RDI, scr(sArgc), false)
		a.Jcc(CondAE, useUndef)
		a.LoadIdx(R9, RSI, RAX, 8, 0)
		a.Load(RAX, RDI, scr(sV1))
		a.TestImm(RAX, 1, false)
		a.Jcc(CondNE, chkZero)
		a.Jmp(storeArg)
		a.Bind(useUndef)
		a.Load(R9, RDI, ncUndef)
		a.Load(RAX, RDI, scr(sV1))
		a.TestImm(RAX, 1, false)
		a.Jcc(CondNE, zSetZero)
		a.Jmp(storeArg)
		a.Bind(chkZero)
		a.Op(Cmp, R9, R10, true)
		a.Jcc(CondAE, zNotNum)
		a.MovQToX(0, R9)
		a.SSEOp(XorPD, 1, 1)
		a.SSEOp(UcomiSD, 0, 1)
		a.Jcc(CondE, zSetZero)
		a.Jcc(CondP, zSetZero)
		a.Jmp(storeArg)
		a.Bind(zNotNum)
		for _, nc := range []int32{ncUndef, ncNull, ncFalse} {
			a.CmpMem(R9, RDI, nc, true)
			a.Jcc(CondE, zSetZero)
		}
		a.Jmp(storeArg)
		a.Bind(zSetZero)
		a.Op(Xor, R9, R9, false) // +0.0
		a.Bind(storeArg)
		a.Store(RCX, 0, R9)
		a.OpImm(Add, RCX, 8, true)
		a.Load(RAX, RDI, scr(sV1))
		a.ShiftImm(Shr, RAX, 1, false)
		a.Store(RDI, scr(sV1), RAX)
		a.OpImm(Sub, R8, 1, false)
		a.Jcc(CondNE, initLoop)
		// regs[w.B()] = Obj(ref).
		a.Load(RAX, RBX, 0)
		a.Load(R9, RDI, ncObjBits)
		a.Load(RSI, RDI, scr(sV0))
		a.Op(Or, R9, RSI, true)
		g.decB(RDX)
		a.StoreIdx(R12, RDX, 1, 0, R9)
		a.Jmp(done)

		a.Bind(slowNew)
		a.Load(RAX, RBX, 0)
		// Call nativeNew(regs, w, pc, ctx) via nativeCallH.
		g.light(ncNewFn, after)
		a.Bind(after)
		g.reload(false)
		// 0: Go's; 1: enter constructor; 2: leafCall answered; 3: native initRun/forwardInit.
		a.Op(Test, RAX, RAX, true)
		a.Jcc(CondE, g.exit)
		hook, resume := a.NewLabel(), a.NewLabel()
		a.OpImm(Cmp, RAX, 2, true)
		a.Jcc(CondAE, hook)
		a.Bind(resume)
		a.Load(RAX, RBX, 0)
		g.newSite()
		a.Jmp(enterCtor)
		g.newInit(hook, resume, done)

		// The object made here, of a constructor with a plan or a
		// forwarder: the native initializer first, on nativeNew's terms --
		// an interrupt not due, and the frames it saves within the limit.
		a.Bind(tryInit)
		oneMore := a.NewLabel()
		a.Load(RDX, RDI, ncRT)
		a.Load(R8, RDX, offRtInterrupt)
		a.OpImm(Cmp, R8, 1, true)
		a.Jcc(CondLE, enterCtor)
		a.Load(R9, RDX, offRtFrameDepth)
		a.Load(R8, RCX, offERC)
		a.LoadU32(R8, R8, off("regCode.fwdKind"))
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, oneMore)
		a.OpImm(Add, R9, 1, true)
		a.Bind(oneMore)
		a.CmpMem(R9, RDX, offRtMaxFrames, true)
		a.Jcc(CondGE, enterCtor)
		a.MovImm(RAX, 3)
		a.OpImm(Cmp, RAX, 2, true)
		a.Jmp(hook)

		a.Bind(jitNew)
		g.bridgeCallAs(enterNew)
		if g.owned {
			a.Load(R8, RDI, ncRT)
			a.Load(R8, R8, rtRel(off("Runtime.jit")))
			a.IncMem(R8, off("jitState.bridgeNewToGo"))
		}
		a.Jmp(g.exit)
	})
	a.Bind(done)
	g.next()
}

// through emits call_method_w of the realm's Function.prototype.call whose
// target callee is cached in e (regCallThrough): verifies win[0] == r.Realm.callFn
// and win[1] == e.callee, shifts the window past win[0], decrements argc by 1,
// and enters the target (bridging into JIT code in owned handlers).
func (g *nativeGen) through() {
	a := g.a
	miss, ok := a.NewLabel(), a.NewLabel()
	// RDX already holds win[0]'s Object Ref from call().
	a.Load(R8, RDI, ncRT)
	a.Load(R8, R8, offRtRealm)
	a.AddMem(R8, RDI, ncCallFn)
	a.LoadU32(R8, R8, 0)
	a.Op(Cmp, RDX, R8, false)
	a.Jcc(CondNE, miss)
	// win[1] must be TagObject with Ref == e.callee.
	a.Load(R9, RSI, 8)
	g.checkTagRef(RDX, R9, R8, objTagHigh, miss)
	a.LoadU32(R8, RCX, offECallee)
	a.Op(Cmp, RDX, R8, false)
	a.Jcc(CondNE, miss)
	// argc = X(w) - 1; must be >= 0.
	a.Load(RAX, RBX, 0)
	a.MovRR32(RDX, RAX)
	a.ShiftImm(Shr, RDX, 8, false)
	a.OpImm(And, RDX, 0xFF, false)
	a.OpImm(Sub, RDX, 1, true)
	a.Jcc(CondS, miss)
	a.Store(RDI, scr(sArgc), RDX)
	a.LoadU8(R9, RCX, offEKind)
	a.OpImm(And, R9, int32(^regCallThrough&0xff), false)
	notNative := a.NewLabel()
	a.OpImm(Cmp, R9, regCallNative, false)
	a.Jcc(CondNE, notNative)
	a.MovImm(R8, 0x10000-0x100)
	a.Op(Add, RAX, R8, true)
	g.lightCallW(ncBuiltinFn, true)
	a.Bind(notNative)
	a.OpImm(Cmp, R9, regCallEnter, false)
	a.Jcc(CondE, ok)
	a.OpImm(Cmp, R9, regCallThis, false)
	a.Jcc(CondE, ok)
	a.OpImm(Cmp, R9, regCallObjThis, false)
	a.Jcc(CondNE, miss)
	// Verify win[2] (new this) is TagObject.
	a.Load(R8, RSI, 16)
	g.checkTagRef(R8, R8, RDX, objTagHigh, miss)
	a.Bind(ok)
	a.OpImm(Add, RSI, 8, true)
	if !g.owned {
		g.enter(enterThrough, g.exit)
	} else {
		jitThrough := a.NewLabel()
		g.enter(enterThrough, jitThrough)
		g.outOfLine(func() {
			a.Bind(jitThrough)
			g.bridgeCallAs(enterThrough)
			a.Jmp(g.exit)
		})
	}
	a.Bind(miss)
	a.Load(RAX, RBX, 0)
	a.StoreImm(RDI, ncMiss, 1)
	a.Jmp(g.exit)
}

// applyW emits RApplyArgs: checks that the target at regs[B] is a closure,
// calls nativeApply via nativeCallH to stage the callee window and arguments,
// and enters the target natively.
func (g *nativeGen) applyW() {
	a := g.a
	after, slowApply, enterReady := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.decB(RSI)
	a.LeaIdx(RSI, R12, RSI, 1, 0)
	a.Load(R9, RSI, 0) // target = regs[b]
	g.valToFuncData(RDX, R9, R8, g.exit)
	a.Load(RCX, RDX, offFDClosure) // cl
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, g.exit)

	// Fast native path when !nodeQuirks && !jitOn && nf is already materialized (regKind != regFrameCall).
	a.TestMem8(RDI, ncNoFastApply, 0xFF)
	a.Jcc(CondNE, slowApply)
	// regs[c] must hold no arguments object: it may have been changed, and
	// what it holds is what apply passes (nativeApply).
	g.decC(R8)
	a.LeaIdx(R8, R12, R8, 1, 0)
	a.Load(R8, R8, 0)
	a.Load(RAX, RDI, ncObjBits)
	a.Op(Xor, R8, RAX, true)
	a.ShiftImm(Shr, R8, 32, true)
	a.Jcc(CondE, slowApply)
	a.Load(R8, RDI, ncNF)
	a.LoadU8(R8, R8, offFRegKind)
	a.OpImm(Cmp, R8, regFrameCall, false)
	a.Jcc(CondE, slowApply)
	// Caller must not have mapped parameters (ParamCount == 0 || !MappedArguments).
	callerOK := a.NewLabel()
	a.Load(R8, RDI, ncCl)
	a.Load(R8, R8, offClFn)
	a.TestMem8(R8, offFnMappedArgs, 0xFF)
	a.Jcc(CondE, callerOK)
	a.Load(R8, R8, offFnParamCount)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondNE, slowApply)
	a.Bind(callerOK)
	// Target must be plain non-bound, no extra, same realm, applyFast regCode.
	a.TestMem8(RDX, offFDBound, 0xFF)
	a.Jcc(CondNE, slowApply)
	a.Load(R8, RDX, offFDExtra)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondNE, slowApply)
	a.Load(R8, RDI, ncRT)
	a.Load(R8, R8, offRtRealm)
	a.CmpMem(R8, RCX, offClRealm, true)
	a.Jcc(CondNE, slowApply)
	a.Load(RDX, RCX, offClCode)
	a.AddMem(RDX, RDI, ncCCBase)
	a.Load(RDX, RDX, offCCReg) // rc
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, slowApply)
	a.TestMem8(RDX, offRCApplyFast, 0xFF)
	a.Jcc(CondE, slowApply)
	// Save target (R9), cl (RCX), rc (RDX).
	a.Store(RDI, scr(sV0), RCX)
	a.Store(RDI, scr(sV1), RDX)
	// regs[b+1] (apply) must be r.Realm.applyFn.
	a.Load(RCX, RDI, ncApplyAt)
	a.Op(Add, RCX, R8, true)
	a.LoadU32(RCX, RCX, 0)
	a.Load(RAX, RDI, ncObjBits)
	a.Op(Or, RCX, RAX, true)
	a.CmpMem(RCX, RSI, 8, true)
	a.Jcc(CondNE, slowApply)
	// regs[b+2] (this) must be TagObject.
	a.Load(RDX, RSI, 16)
	a.MovRR(RCX, RDX)
	a.Op(Xor, RCX, RAX, true)
	a.MovRR32(R8, RCX)
	a.Op(Cmp, RCX, R8, true)
	a.Jcc(CondNE, slowApply)
	// Save target in scr(sI) and this in scr(sEnd).
	a.Store(RDI, scr(sI), R9)
	a.Store(RDI, scr(sEnd), RDX)
	// Check next frame slot is clean.
	a.Load(R8, RDI, ncRT)
	a.Load(RCX, R8, offRtFrameDepth)
	a.Load(RDX, R8, offRtFrameBase)
	a.Op(Sub, RCX, RDX, true)
	frameClean := a.NewLabel()
	a.CmpMem(RCX, R8, offRtCur+8, true)
	a.Jcc(CondAE, frameClean)
	a.ImulImm(RCX, RCX, sizeFrame, true)
	a.AddMem(RCX, R8, offRtCur)
	a.Load(RDX, RCX, offFThisRef)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondNE, slowApply)
	a.Load(RDX, RCX, offFWith)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondNE, slowApply)
	a.LoadU32(RDX, RCX, offFEvalVars)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, slowApply)
	a.Load(RDX, RCX, offFNative+8)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondNE, slowApply)
	a.Bind(frameClean)
	// wb = r.stackTop + 4; argc = nf.args.len; end = wb + 2 + argc.
	a.Load(RSI, RDI, ncNF)
	a.Load(R9, RSI, offFArgs+8) // argc
	a.Load(RCX, R8, offRtStackTop)
	a.OpImm(Add, RCX, 4, true) // wb
	a.Lea(RDX, RCX, 2)         // wb + 2
	a.Op(Add, RDX, R9, true)   // end
	a.CmpMem(RDX, R8, offRtStackEnd, true)
	a.Jcc(CondA, slowApply)
	hiOK := a.NewLabel()
	a.CmpMem(RDX, R8, offRtStackHigh, true)
	a.Jcc(CondBE, hiOK)
	a.Store(R8, offRtStackHigh, RDX)
	a.Bind(hiOK)
	// win = &r.stack[wb] in RDX.
	a.Load(RAX, R8, offRtStack)
	a.LeaIdx(RDX, RAX, RCX, 8, 0)
	a.Store(RDI, scr(sWin), RDX)
	a.Store(RDI, scr(sArgc), R9)
	a.Load(RCX, RDI, scr(sI))
	a.Store(RDX, 0, RCX)
	a.Load(RAX, RDI, scr(sEnd))
	a.Store(RDX, 8, RAX)
	copyDone := a.NewLabel()
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, copyDone)
	a.Load(RSI, RSI, offFArgs)
	a.OpImm(Add, RDX, 16, true)
	copyLoop := a.NewLabel()
	a.Bind(copyLoop)
	a.Load(RAX, RSI, 0)
	a.Store(RDX, 0, RAX)
	a.OpImm(Add, RSI, 8, true)
	a.OpImm(Add, RDX, 8, true)
	a.OpImm(Sub, R9, 1, true)
	a.Jcc(CondNE, copyLoop)
	a.Bind(copyDone)
	// Populate ctx.super = {callee, cl, rc, kind: regCallEnter}.
	a.Lea(RSI, RDI, ncSuper)
	a.Store(RDI, scr(sE), RSI)
	a.Load(RCX, RDI, scr(sI))
	a.Store32(RSI, offECallee, RCX)
	a.MovImm(RCX, uint64(regCallEnter))
	a.Store8(RSI, offEKind, RCX)
	a.Lea(RAX, RSI, offECl)
	a.Load(RCX, RDI, scr(sV0))
	g.ptrStore()
	a.Lea(RAX, RDI, ncSuper+offERC)
	a.Load(RCX, RDI, scr(sV1))
	g.ptrStore()

	a.Bind(enterReady)
	a.Load(RAX, RBX, 0)
	a.Load(RCX, RDI, scr(sE))
	a.Load(RSI, RDI, scr(sWin))
	a.MovImm(R9, uint64(regCallEnter))
	g.enter(enterApply, g.exit)

	g.outOfLine(func() {
		a.Bind(slowApply)
		a.Load(RAX, RBX, 0)
		g.light(ncApplyFn, after)
		a.Bind(after)
		g.reload(false)
		hook := a.NewLabel()
		a.OpImm(Cmp, RAX, 1, true)
		a.Jcc(CondNE, hook)
		a.Jmp(enterReady)
		g.applyInit(hook, enterReady)
	})
}

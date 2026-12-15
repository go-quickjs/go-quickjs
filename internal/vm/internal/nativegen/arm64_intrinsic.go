package nativegen

import (
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
	"github.com/go-quickjs/go-quickjs/internal/jit/stringunit"
)

// strIntrinsic is amd64's (amd64_intrinsic.go): call_method_w's call of
// a String.prototype method its site cached, known by its elemOp and
// answered by its kernel. r9 is the funcData and rD its elemOp (push),
// rS the window, rW the instruction.
func (g *armGen) strIntrinsic(other, light Label) {
	a := g.a
	strIntrinsicOps()
	code, more := a.NewLabel(), a.NewLabel()
	a.LoadU8(r8, r9, offFDCallOp)
	a.Cbz(r8, other, false)
	a.AddImm(r8, r8, -int64(callOpStrUnit), false)
	a.CmpImm(r8, int64(elemStrCodePointAt-elemStrAt), false)
	a.BCond(HI, more)
	// A callOp is a built-in's own, never a bound function's, whose data
	// bind makes anew.
	// The receiver a string, the argument a number.
	a.Load(rD, rS, 16)
	g.cmpMem(rD, rCtx, ncStrBits)
	a.BCond(NE, light)
	a.Load(rD, rS, 24)
	a.Store(rCtx, scr(sV0), rD)
	a.AddImm(rD, rS, 32, true)
	g.numOr(0, rD, light)
	a.CmpImm(r8, int64(elemStrCharCodeAt-elemStrAt), false)
	a.BCond(NE, code)
	g.charCodeUnit(light, g.storeB)
	a.Bind(code)
	point, char := a.NewLabel(), a.NewLabel()
	a.CmpImm(r8, int64(elemStrCodePointAt-elemStrAt), false)
	a.BCond(EQ, point)
	a.CmpImm(r8, int64(elemStrCharAt-elemStrAt), false)
	a.BCond(EQ, char)
	g.strUnitCall(elemStrAt, light)
	a.Bind(char)
	g.strUnitCall(elemStrCharAt, light)
	a.Bind(point)
	g.strUnitCall(elemStrCodePointAt, light)
	g.outOfLine(func() {
		a.Bind(more)
		g.moreIntrinsics(other, light)
	})
}

// moreIntrinsics is amd64's: 1-argument calls to String.prototype.{indexOf,
// includes,startsWith,endsWith,search}, RegExp.prototype.test, and
// Array.prototype.join (0/1-element dense arrays) out of line in g.end.
// Entry: r9=*funcData, rD=elemOp, r8=its callOp less callOpStrUnit
// (32 bits), rS=win, rC=*regCallCache, rW=w.
func (g *armGen) moreIntrinsics(other, light Label) {
	a := g.a
	strSearchIntrinsicOps()

	chkRegExp := a.NewLabel()
	chkZero := a.NewLabel()
	rxRun := a.NewLabel()
	retTrue := a.NewLabel()
	retFalse := a.NewLabel()
	retEmptyStr := a.NewLabel()

	// ---- 1. String.prototype.{indexOf,includes,startsWith,endsWith} ----
	a.CmpImm(r8, int64(callOpStrSearch-callOpStrUnit), false)
	a.BCond(NE, chkRegExp)
	a.AddImm(r8, rD, -int64(elemStrIndexOf), false)
	a.LoadU8(rD, r9, offFDBound)
	a.Cbnz(rD, other, false)

	// Require flat ASCII receiver (win[1]) and flat ASCII needle (win[2]).
	a.Load(rD, rS, 16)
	g.cmpMem(rD, rCtx, ncStrBits)
	a.BCond(NE, light)
	a.Load(rD, rS, 24) // subj
	g.cmpMemImm(rD, offStrLeft, 0)
	a.BCond(NE, light)
	a.LoadU8(rC, rD, offStrASCII)
	a.Cbz(rC, light, false)

	a.Load(rC, rS, 32)
	g.cmpMem(rC, rCtx, ncStrBits)
	a.BCond(NE, light)
	a.Load(rC, rS, 40) // needle
	g.cmpMemImm(rC, offStrLeft, 0)
	a.BCond(NE, light)
	a.LoadU8(r9, rC, offStrASCII)
	a.Cbz(r9, light, false)

	doSearch := a.NewLabel()
	a.CmpImm(r8, int64(elemStrStartsWith-elemStrIndexOf), false)
	a.BCond(LO, doSearch)

	// startsWith (r8==3) / endsWith (r8==4).
	a.Load(r9, rC, offStrLen) // nLen
	a.Load(rS, rD, offStrLen) // sLen
	a.Cbz(r9, retTrue, true)
	a.Cmp(r9, rS, true)
	a.BCond(HI, retFalse)
	a.CmpImm(r9, 128, true)
	a.BCond(HI, light)
	a.Load(rD, rD, offStrS) // sPtr
	a.Load(rC, rC, offStrS) // nPtr
	swCmp := a.NewLabel()
	a.CmpImm(r8, int64(elemStrStartsWith-elemStrIndexOf), false)
	a.BCond(EQ, swCmp)
	a.Op(Sub, rS, rS, r9, true)
	a.Op(Add, rD, rD, rS, true)
	a.Bind(swCmp)
	a.MovImm(rW, 0) // i = 0
	swLoop := a.NewLabel()
	a.Bind(swLoop)
	a.LoadU8Idx(rS, rD, rW)
	a.LoadU8Idx(r8, rC, rW)
	a.Cmp(rS, r8, false)
	a.BCond(NE, retFalse)
	a.AddImm(rW, rW, 1, true)
	a.Cmp(rW, r9, true)
	a.BCond(LO, swLoop)
	a.B(retTrue)

	// indexOf (r8==0) / includes (r8==2).
	a.Bind(doSearch)
	a.Store(rCtx, scr(sKind), r8)
	a.Load(r9, rC, offStrLen) // nLen
	a.Load(rS, rD, offStrLen) // sLen
	strNonEmpty := a.NewLabel()
	strFound := a.NewLabel()
	strNotFound := a.NewLabel()
	a.Cbnz(r9, strNonEmpty, true)
	a.MovImm(rC, 0)
	a.B(strFound)

	a.Bind(strNonEmpty)
	a.Cmp(r9, rS, true)
	a.BCond(HI, strNotFound)
	// Hand long subjects to Go's SIMD strings.Index rather than scanning byte-by-byte.
	a.CmpImm(rS, 128, true)
	a.BCond(HI, light)
	a.Op(Sub, rS, rS, r9, true) // last = sLen - nLen
	a.Store(rCtx, scr(sEnd), rS)
	a.Store(rCtx, scr(sI), r9) // nLen
	a.Load(rD, rD, offStrS)    // sPtr
	a.Load(rC, rC, offStrS)    // nPtr
	a.MovImm(r8, 0)            // pos = 0
	a.LoadU8(r9, rC, 0)        // firstByte
	sOuter := a.NewLabel()
	sInner := a.NewLabel()
	sNext := a.NewLabel()
	sHit := a.NewLabel()
	a.Bind(sOuter)
	g.cmpMem(r8, rCtx, scr(sEnd))
	a.BCond(HI, strNotFound)
	a.LoadU8Idx(rW, rD, r8)
	a.Cmp(rW, r9, false)
	a.BCond(NE, sNext)
	a.MovImm(rS, 1)
	a.Bind(sInner)
	g.cmpMem(rS, rCtx, scr(sI))
	a.BCond(HS, sHit)
	a.Op(Add, rW, r8, rS, true)
	a.LoadU8Idx(rW, rD, rW)
	a.LoadU8Idx(rT, rC, rS)
	a.Cmp(rW, rT, false)
	a.BCond(NE, sNext)
	a.AddImm(rS, rS, 1, true)
	a.B(sInner)
	a.Bind(sNext)
	a.AddImm(r8, r8, 1, true)
	a.B(sOuter)
	a.Bind(sHit)
	a.MovRR(rC, r8)

	a.Bind(strFound)
	g.cmpMemImm(rCtx, scr(sKind), 0)
	a.BCond(NE, retTrue)
	a.Scvtf(0, rC, true)
	a.Load(rW, rIP, 0)
	g.storeB(0)

	a.Bind(strNotFound)
	g.cmpMemImm(rCtx, scr(sKind), 0)
	a.BCond(NE, retFalse)
	a.MovImm(rC, ^uint64(0))
	a.Scvtf(0, rC, true)
	a.Load(rW, rIP, 0)
	g.storeB(0)

	// ---- 2. RegExp.prototype.test ----
	a.Bind(chkRegExp)
	a.CmpImm(r8, int64(callOpRegExpTest-callOpStrUnit), false)
	a.BCond(NE, chkZero)
	a.LoadU8(rD, r9, offFDBound)
	a.Cbnz(rD, other, false)
	// win[1] = RegExp Object, win[2] = flat ASCII String.
	a.Load(rD, rS, 16)
	g.cmpMem(rD, rCtx, ncObjBits)
	a.BCond(NE, light)
	a.Load(rD, rS, 24) // ro
	a.Store(rCtx, scr(sV1), rD)
	a.Load(rC, rS, 32)
	g.cmpMem(rC, rCtx, ncStrBits)
	a.BCond(NE, light)
	a.Load(rC, rS, 40) // subj
	g.cmpMemImm(rC, offStrLeft, 0)
	a.BCond(NE, light)
	a.LoadU8(r8, rC, offStrASCII)
	a.Cbz(r8, light, false)
	a.Store(rCtx, scr(sV0), rC)

	// Validate intrinsic RegExp, pristine RegExp.prototype, same realm, numeric lastIndex.
	g.regexpClass(rD, light)
	a.Load(r8, rCtx, ncRT)
	a.Load(r8, r8, rtRel(0)) // realm
	a.Load(rS, rD, offObjShape)
	g.cmpMem(rS, r8, offRealmInitS)
	a.BCond(NE, light)
	a.Load(rS, r8, offRealmProtoR)
	a.Load(rS, rS, offObjShape)
	a.LoadU8(rS, rS, offShapePrist)
	a.Cbz(rS, light, false)
	g.cmpMem(r8, rD, offRORdRealm)
	a.BCond(NE, light)
	a.Load(rS, rD, offObjValp)
	a.Load(rS, rS, 0) // lastIndex bits
	a.Cmp(rS, rTag, true)
	a.BCond(HS, light)

	a.Load(r9, rD, offRORdRe)
	a.Load(r9, r9, 0)
	a.AddImm(r9, r9, int64(nativeFastOffset), true)
	a.LoadU32(r8, r9, offFastFlags)
	a.MovImm(rT, uint64(rxFlagSticky))
	a.Tst(r8, rT, false)
	a.BCond(NE, light)
	testGlobal := a.NewLabel()
	a.MovImm(rT, uint64(rxFlagGlobal))
	a.Tst(r8, rT, false)
	a.BCond(NE, testGlobal)
	a.Store(rCtx, scr(sKind), ZR)
	a.Store(rCtx, scr(sI), ZR)
	a.B(rxRun)

	a.Bind(testGlobal)
	g.storeImm(rCtx, scr(sKind), 1)
	testGINonZero, testGRun := a.NewLabel(), a.NewLabel()
	a.Cbnz(rS, testGINonZero, true)
	a.Store(rCtx, scr(sI), ZR)
	a.B(testGRun)
	a.Bind(testGINonZero)
	a.FMovToF(0, rS)
	a.Fcvtzs(rS, 0)
	a.CmpImm(rS, 0, true)
	a.BCond(LT, light)
	a.Scvtf(1, rS, true)
	a.FCmp(0, 1)
	a.BCond(NE, light)
	g.cmpMem(rS, rC, offStrLen)
	a.BCond(HI, light)
	a.Store(rCtx, scr(sI), rS)
	a.Bind(testGRun)
	g.goCallRoom(testTicks, testFrames, light)
	a.B(rxRun)

	// ---- 3. elemOp == 0: String.prototype.search and Array.prototype.join ----
	a.Bind(chkZero)
	chkJoin := a.NewLabel()
	a.CmpImm(r8, int64(callOpArrJoin-callOpStrUnit), false)
	a.BCond(EQ, chkJoin)
	a.CmpImm(r8, int64(callOpStrSearchRe-callOpStrUnit), false)
	a.BCond(NE, other)
	a.Load(r8, rCtx, ncRT)
	a.Load(r8, r8, rtRel(0)) // realm

	// String.prototype.search(re).
	a.LoadU8(rD, r9, offFDBound)
	a.Cbnz(rD, other, false)
	g.goCallRoom(searchTicks, searchFrames, light)
	a.Load(rC, rS, 16)
	g.cmpMem(rC, rCtx, ncStrBits)
	a.BCond(NE, light)
	a.Load(rC, rS, 24) // subj
	g.cmpMemImm(rC, offStrLeft, 0)
	a.BCond(NE, light)
	a.LoadU8(rD, rC, offStrASCII)
	a.Cbz(rD, light, false)
	a.Store(rCtx, scr(sV0), rC)

	a.Load(rD, rS, 32)
	g.cmpMem(rD, rCtx, ncObjBits)
	a.BCond(NE, light)
	a.Load(rD, rS, 40) // ro
	a.Store(rCtx, scr(sV1), rD)
	g.regexpClass(rD, light)

	a.Load(rS, rD, offObjShape)
	g.cmpMem(rS, r8, offRealmInitS)
	a.BCond(NE, light)
	a.Load(rS, r8, offRealmProtoR)
	a.Load(rS, rS, offObjShape)
	a.LoadU8(rS, rS, offShapePrist)
	a.Cbz(rS, light, false)
	g.cmpMem(r8, rD, offRORdRealm)
	a.BCond(NE, light)
	a.Load(rS, rD, offObjValp)
	a.Load(rS, rS, 0)
	a.Cmp(rS, rTag, true)
	a.BCond(HS, light)

	a.Load(r9, rD, offRORdRe)
	a.Load(r9, r9, 0)
	a.AddImm(r9, r9, int64(nativeFastOffset), true)
	a.LoadU32(r8, r9, offFastFlags)
	a.MovImm(rT, uint64(rxFlagSticky))
	a.Tst(r8, rT, false)
	a.BCond(NE, light)
	g.storeImm(rCtx, scr(sKind), 2)
	a.Store(rCtx, scr(sI), ZR)
	a.B(rxRun)

	// Array.prototype.join(sep) for 0- or 1-element dense arrays.
	a.Bind(chkJoin)
	a.LoadU8(rD, r9, offFDBound)
	a.Cbnz(rD, other, false)
	a.Load(rD, rCtx, ncRT)
	g.cmpMemImm(rD, offRtJoining+8, 0)
	a.BCond(NE, light)
	a.Load(rD, rS, 16)
	g.cmpMem(rD, rCtx, ncObjBits)
	a.BCond(NE, light)
	a.Load(rD, rS, 24) // arr
	a.LoadU8(r8, rD, offObjClass)
	a.CmpImm(r8, int64(ClassArray), false)
	a.BCond(NE, light)
	a.LoadU16(r8, rD, offObjFlags)
	a.MovImm(rT, uint64(objHasSparseElements))
	a.Tst(r8, rT, false)
	a.BCond(NE, light)
	sepOK := a.NewLabel()
	a.Load(r9, rS, 32)
	g.cmpMem(r9, rCtx, ncStrBits)
	a.BCond(EQ, sepOK)
	g.cmpMem(r9, rCtx, ncUndef)
	a.BCond(NE, light)
	a.Bind(sepOK)
	join0, joinEmpty1 := a.NewLabel(), a.NewLabel()
	a.MovImm(rT, uint64(objHasExt))
	a.Tst(r8, rT, false)
	a.BCond(EQ, join0)
	a.Load(rC, rD, sizeObj+8) // len(elems)
	a.Cbz(rC, join0, true)
	a.CmpImm(rC, 1, true)
	a.BCond(NE, light)
	a.Load(rD, rD, sizeObj) // elems.ptr
	a.Load(r9, rD, 0)
	a.Load(r8, rD, 8)
	joinNotStr := a.NewLabel()
	g.cmpMem(r9, rCtx, ncStrBits)
	a.BCond(NE, joinNotStr)
	g.goCallSpend(joinTicks+1, joinFrames, light)
	a.Load(rW, rIP, 0)
	g.regB(rW)
	g.storeValue()
	a.Bind(joinNotStr)
	g.cmpMem(r9, rCtx, ncUndef)
	a.BCond(EQ, joinEmpty1)
	g.cmpMem(r9, rCtx, ncNull)
	a.BCond(NE, light)
	a.Bind(joinEmpty1)
	g.goCallSpend(joinTicks+1, joinFrames, light)
	a.B(retEmptyStr)
	a.Bind(join0)
	g.goCallSpend(joinTicks, joinFrames, light)

	a.Bind(retEmptyStr)
	a.Load(r9, rCtx, ncStrBits)
	a.Load(r8, rCtx, ncEmptyStr)
	a.Load(rW, rIP, 0)
	g.regB(rW)
	g.storeValue()

	a.Bind(retTrue)
	a.Load(rW, rIP, 0)
	a.LoadF(0, rCtx, ncTrue)
	g.storeB(0)

	a.Bind(retFalse)
	a.Load(rW, rIP, 0)
	a.LoadF(0, rCtx, ncFalse)
	g.storeB(0)

	a.Bind(rxRun)
	g.regexpMatchASCII(light)
}

// goCallRoom is amd64's (amd64_intrinsic.go). It writes rD and rC.
func (g *armGen) goCallRoom(ticks, frames int32, fail Label) {
	a := g.a
	a.Load(rD, rCtx, ncRT)
	g.cmpMemImm(rD, offRtInterrupt, int64(ticks))
	a.BCond(LE, fail)
	a.Load(rC, rD, offRtFrameDepth)
	a.AddImm(rC, rC, int64(frames), true)
	g.cmpMem(rC, rD, offRtMaxFrames)
	a.BCond(GT, fail)
}

// goCallSpent is amd64's. It writes rD.
func (g *armGen) goCallSpent(ticks int32) {
	g.a.Load(rD, rCtx, ncRT)
	g.incMem(rD, offRtInterrupt, -int64(ticks))
}

// goCallSpend is amd64's.
func (g *armGen) goCallSpend(ticks, frames int32, fail Label) {
	g.goCallRoom(ticks, frames, fail)
	g.goCallSpent(ticks)
}

// regexpClass is amd64's (amd64_intrinsic.go). It writes rS.
func (g *armGen) regexpClass(obj Reg, fail Label) {
	a := g.a
	a.LoadU8(rS, obj, offObjClass)
	a.CmpImm(rS, int64(ClassRegExp), false)
	a.BCond(NE, fail)
}

// regexpMatchASCII is amd64's shared ASCII NativeFast match & legacyRegExp
// commit kernel for RegExp.prototype.test, String.prototype.search, and RLit.
func (g *armGen) regexpMatchASCII(fail Label) {
	a := g.a
	rxHit := a.NewLabel()
	rxMiss := a.NewLabel()
	chkClass := a.NewLabel()
	chkFold := a.NewLabel()
	chkCode := a.NewLabel()

	a.LoadU8(rW, r9, offFastKind)
	a.CmpImm(rW, int64(rxKindLitNonASCII), false)
	a.BCond(EQ, rxMiss)

	// ---- NativeKindLitASCII ----
	a.CmpImm(rW, int64(rxKindLitASCII), false)
	a.BCond(NE, chkClass)
	a.Load(rC, r9, offFastLitLen)
	litNonEmpty := a.NewLabel()
	a.Cbnz(rC, litNonEmpty, true)
	a.Load(r8, rCtx, scr(sI))
	a.Store(rCtx, scr(sEnd), r8)
	a.B(rxHit)

	a.Bind(litNonEmpty)
	a.Load(rD, rCtx, scr(sV0)) // subj
	a.Load(rS, rD, offStrLen)  // sLen
	a.Load(r8, rCtx, scr(sI))  // pos = start
	a.Op(Add, rW, r8, rC, true)
	a.Cmp(rW, rS, true)
	a.BCond(HI, rxMiss)
	// Hand long subjects to Go's SIMD scanner.
	a.Op(Sub, rW, rS, r8, true)
	a.CmpImm(rW, 128, true)
	a.BCond(HI, fail)
	a.Op(Sub, rS, rS, rC, true) // last = sLen - litLen
	a.Store(rCtx, scr(sEnd), rS)
	a.Store(rCtx, scr(sE), rC) // litLen
	a.Load(rD, rD, offStrS)    // sPtr
	a.Load(rC, r9, offFastLitPtr)
	a.LoadU8(r9, rC, 0) // firstByte
	lOuter := a.NewLabel()
	lInner := a.NewLabel()
	lNext := a.NewLabel()
	lHit := a.NewLabel()
	a.Bind(lOuter)
	g.cmpMem(r8, rCtx, scr(sEnd))
	a.BCond(HI, rxMiss)
	a.LoadU8Idx(rW, rD, r8)
	a.Cmp(rW, r9, false)
	a.BCond(NE, lNext)
	a.MovImm(rS, 1)
	a.Bind(lInner)
	g.cmpMem(rS, rCtx, scr(sE))
	a.BCond(HS, lHit)
	a.Op(Add, rW, r8, rS, true)
	a.LoadU8Idx(rW, rD, rW)
	a.LoadU8Idx(rT, rC, rS)
	a.Cmp(rW, rT, false)
	a.BCond(NE, lNext)
	a.AddImm(rS, rS, 1, true)
	a.B(lInner)
	a.Bind(lNext)
	a.AddImm(r8, r8, 1, true)
	a.B(lOuter)
	a.Bind(lHit)
	a.Store(rCtx, scr(sI), r8)
	g.addMem(r8, rCtx, scr(sE))
	a.Store(rCtx, scr(sEnd), r8)
	a.B(rxHit)

	// ---- NativeKindClassASCII ----
	a.Bind(chkClass)
	a.CmpImm(rW, int64(rxKindClassASCII), false)
	a.BCond(NE, chkFold)
	a.Load(rD, rCtx, scr(sV0))
	a.Load(rS, rD, offStrLen)
	a.Load(r8, rCtx, scr(sI))
	a.Op(Sub, rW, rS, r8, true)
	a.CmpImm(rW, 128, true)
	a.BCond(HI, fail)
	a.Load(rD, rD, offStrS)
	a.Load(rC, r9, offFastClsBits)
	a.Load(r9, r9, offFastClsBits+8)
	cLoop := a.NewLabel()
	cHi := a.NewLabel()
	cNext := a.NewLabel()
	cHit := a.NewLabel()
	a.Bind(cLoop)
	a.Cmp(r8, rS, true)
	a.BCond(HS, rxMiss)
	a.LoadU8Idx(rW, rD, r8)
	a.CmpImm(rW, 64, false)
	a.BCond(HS, cHi)
	a.ShiftReg(Lsr, rT, rC, rW, true)
	a.TstImm(rT, 1, true)
	a.BCond(NE, cHit)
	a.B(cNext)
	a.Bind(cHi)
	a.ShiftReg(Lsr, rT, r9, rW, true)
	a.TstImm(rT, 1, true)
	a.BCond(NE, cHit)
	a.Bind(cNext)
	a.AddImm(r8, r8, 1, true)
	a.B(cLoop)
	a.Bind(cHit)
	a.Store(rCtx, scr(sI), r8)
	a.AddImm(r8, r8, 1, true)
	a.Store(rCtx, scr(sEnd), r8)
	a.B(rxHit)

	// ---- NativeKindFoldASCII ----
	a.Bind(chkFold)
	a.CmpImm(rW, int64(rxKindFoldASCII), false)
	a.BCond(NE, chkCode)
	a.Load(rC, r9, offFastLitLen)
	a.Load(rD, rCtx, scr(sV0))
	a.Load(rS, rD, offStrLen)
	a.Load(r8, rCtx, scr(sI))
	a.Op(Add, rW, r8, rC, true)
	a.Cmp(rW, rS, true)
	a.BCond(HI, rxMiss)
	// Hand long case-insensitive scans to Go's SIMD pair scanner.
	a.Op(Sub, rW, rS, r8, true)
	a.CmpImm(rW, 64, true)
	a.BCond(HI, fail)
	a.Op(Sub, rS, rS, rC, true) // last = sLen - litLen
	a.Store(rCtx, scr(sEnd), rS)
	a.Store(rCtx, scr(sE), rC) // litLen
	a.Load(rD, rD, offStrS)
	a.Load(rC, r9, offFastLitPtr)
	fOuter := a.NewLabel()
	fInner := a.NewLabel()
	fNextK := a.NewLabel()
	fNextPos := a.NewLabel()
	fHit := a.NewLabel()
	a.Bind(fOuter)
	g.cmpMem(r8, rCtx, scr(sEnd))
	a.BCond(HI, rxMiss)
	a.MovImm(rS, 0)
	a.Bind(fInner)
	g.cmpMem(rS, rCtx, scr(sE))
	a.BCond(HS, fHit)
	a.Op(Add, rW, r8, rS, true)
	a.LoadU8Idx(rW, rD, rW) // c
	a.LoadU8Idx(r9, rC, rS) // l (lowercase)
	a.Cmp(rW, r9, false)
	a.BCond(EQ, fNextK)
	a.AddImm(rW, rW, 32, false)
	a.Cmp(rW, r9, false)
	a.BCond(NE, fNextPos)
	a.AddImm(r9, r9, -'a', false)
	a.CmpImm(r9, 'z'-'a', false)
	a.BCond(HI, fNextPos)
	a.Bind(fNextK)
	a.AddImm(rS, rS, 1, true)
	a.B(fInner)
	a.Bind(fNextPos)
	a.AddImm(r8, r8, 1, true)
	a.B(fOuter)
	a.Bind(fHit)
	a.Store(rCtx, scr(sI), r8)
	g.addMem(r8, rCtx, scr(sE))
	a.Store(rCtx, scr(sEnd), r8)
	a.B(rxHit)

	// ---- NativeKindCode: fast anchored-start and required-literal miss ----
	a.Bind(chkCode)
	chkReqLit := a.NewLabel()
	a.LoadU8(rW, r9, offFastAnchored)
	a.CmpImm(rW, 2, false)
	a.BCond(NE, chkReqLit)
	g.cmpMemImm(rCtx, scr(sI), 0)
	a.BCond(NE, chkReqLit)
	a.Load(rD, rCtx, scr(sV0))
	g.cmpMemImm(rD, offStrLen, 0)
	a.BCond(EQ, rxMiss)
	a.Load(rD, rD, offStrS)
	a.LoadU8(rW, rD, 0)
	anchHi := a.NewLabel()
	a.CmpImm(rW, 64, false)
	a.BCond(HS, anchHi)
	a.Load(rC, r9, offFastClsBits)
	a.ShiftReg(Lsr, rT, rC, rW, true)
	a.TstImm(rT, 1, true)
	a.BCond(EQ, rxMiss)
	a.B(chkReqLit)
	a.Bind(anchHi)
	a.Load(rC, r9, offFastClsBits+8)
	a.ShiftReg(Lsr, rT, rC, rW, true)
	a.TstImm(rT, 1, true)
	a.BCond(EQ, rxMiss)

	a.Bind(chkReqLit)
	a.LoadU8(rW, r9, offFastHasReq)
	a.CmpImm(rW, 2, false)
	a.BCond(EQ, rxMiss) // non-ASCII required literal can never match ASCII subject
	a.CmpImm(rW, 1, false)
	a.BCond(NE, fail)
	a.Load(rD, rCtx, scr(sV0)) // subj
	a.Load(rS, rD, offStrLen)  // sLen
	a.Load(r8, rCtx, scr(sI))  // start
	a.LoadU32(rW, r9, offFastReqMin)
	a.Op(Add, r8, r8, rW, true) // from = start + reqMinOff (non-negative)
	a.Load(rC, r9, offFastReqLen)
	a.Op(Add, rW, r8, rC, true)
	a.Cmp(rW, rS, true)
	a.BCond(HI, rxMiss)
	a.Op(Sub, rW, rS, r8, true)
	a.CmpImm(rW, 128, true)
	a.BCond(HI, fail)
	a.Op(Sub, rS, rS, rC, true) // last = sLen - reqLen
	a.Store(rCtx, scr(sEnd), rS)
	a.Store(rCtx, scr(sE), rC) // reqLen
	a.Load(rD, rD, offStrS)    // sPtr
	a.Load(rC, r9, offFastReqPtr)
	a.LoadU8(r9, rC, 0) // firstByte
	rOuter := a.NewLabel()
	rInner := a.NewLabel()
	rNext := a.NewLabel()
	a.Bind(rOuter)
	g.cmpMem(r8, rCtx, scr(sEnd))
	a.BCond(HI, rxMiss)
	a.LoadU8Idx(rW, rD, r8)
	a.Cmp(rW, r9, false)
	a.BCond(NE, rNext)
	a.MovImm(rS, 1)
	a.Bind(rInner)
	g.cmpMem(rS, rCtx, scr(sE))
	a.BCond(HS, fail) // required literal present -> let matcher run
	a.Op(Add, rW, r8, rS, true)
	a.LoadU8Idx(rW, rD, rW)
	a.LoadU8Idx(rT, rC, rS)
	a.Cmp(rW, rT, false)
	a.BCond(NE, rNext)
	a.AddImm(rS, rS, 1, true)
	a.B(rInner)
	a.Bind(rNext)
	a.AddImm(r8, r8, 1, true)
	a.B(rOuter)

	// ---- Hit: commit legacyRegExp, update lastIndex if global, return ----
	a.Bind(rxHit)
	a.Load(rD, rCtx, ncRT)
	a.Load(rD, rD, rtRel(0)) // realm
	a.LoadU8(rC, rD, offRealmLegWh)
	a.MovImm(rT, 1)
	a.Op(Eor, rC, rC, rT, false)
	a.MovImm(rT, 24)
	a.Mul(rS, rC, rT)
	a.Op(Add, rS, rD, rS, true)
	a.AddImm(rS, rS, int64(offRealmLegBuf), true)
	// Require cap(bufs[target]) >= 2 before mutating any state.
	g.cmpMemImm(rS, 16, 2)
	a.BCond(LO, fail)
	a.Load(r8, rS, 0) // SliceData(bufs[target])
	a.Load(r9, rCtx, scr(sI))
	a.Store(r8, 0, r9)
	a.Load(r9, rCtx, scr(sEnd))
	a.Store(r8, 8, r9)
	g.storeImm(rS, 8, 2) // len(bufs[target]) = 2
	a.Store8(rD, offRealmLegWh, rC)
	g.storeImm(rD, offRealmLegN, 2)
	a.Store8(rD, offRealmLegInv, ZR)

	// legacyRegExp.input = subj (via ptrStore if changed).
	a.Load(rC, rCtx, scr(sV0))
	inSame := a.NewLabel()
	g.cmpMem(rC, rD, offRealmLegIn)
	a.BCond(EQ, inSame)
	a.AddImm(rW, rD, int64(offRealmLegIn), true)
	g.ptrStore()
	a.Load(rD, rCtx, ncRT)
	a.Load(rD, rD, rtRel(0))
	a.Load(rC, rCtx, scr(sV0))
	a.Bind(inSame)

	// legacyRegExp.subject = subj (via ptrStore if changed).
	subSame := a.NewLabel()
	g.cmpMem(rC, rD, offRealmLegSub)
	a.BCond(EQ, subSame)
	a.AddImm(rW, rD, int64(offRealmLegSub), true)
	g.ptrStore()
	a.Bind(subSame)

	hitSearch := a.NewLabel()
	hitGlobal := a.NewLabel()
	g.cmpMemImm(rCtx, scr(sKind), 1)
	a.BCond(EQ, hitGlobal)
	a.BCond(HI, hitSearch)
	a.Load(rW, rIP, 0)
	a.LoadF(0, rCtx, ncTrue)
	g.storeB(0)

	a.Bind(hitGlobal)
	g.goCallSpent(testTicks)
	a.Load(rD, rCtx, scr(sV1))
	a.Load(rD, rD, offObjValp)
	a.Load(rC, rCtx, scr(sEnd))
	a.Scvtf(0, rC, true)
	a.StoreF(rD, 0, 0)
	a.Load(rW, rIP, 0)
	a.LoadF(0, rCtx, ncTrue)
	g.storeB(0)

	a.Bind(hitSearch)
	g.goCallSpent(searchTicks)
	a.Load(rC, rCtx, scr(sI))
	a.Scvtf(0, rC, true)
	a.Load(rW, rIP, 0)
	g.storeB(0)

	// ---- Miss: reset lastIndex if global, return False or -1 ----
	a.Bind(rxMiss)
	missSearch := a.NewLabel()
	missGlobal := a.NewLabel()
	g.cmpMemImm(rCtx, scr(sKind), 1)
	a.BCond(EQ, missGlobal)
	a.BCond(HI, missSearch)
	a.Load(rW, rIP, 0)
	a.LoadF(0, rCtx, ncFalse)
	g.storeB(0)

	a.Bind(missGlobal)
	g.goCallSpent(testTicks)
	a.Load(rD, rCtx, scr(sV1))
	a.Load(rD, rD, offObjValp)
	a.Store(rD, 0, ZR)
	a.Load(rW, rIP, 0)
	a.LoadF(0, rCtx, ncFalse)
	g.storeB(0)

	a.Bind(missSearch)
	g.goCallSpent(searchTicks)
	a.MovImm(rC, ^uint64(0))
	a.Scvtf(0, rC, true)
	a.Load(rW, rIP, 0)
	g.storeB(0)
}

// regexpLitTest is amd64's RLit out-of-line fast path for /pattern/.test(s).
func (g *armGen) regexpLitTest() {
	a := g.a
	// Require RLitTest | RLitCall.
	a.Ubfx(rD, rW, 8, 8)
	a.MovImm(rT, uint64(rLitTest|rLitCall))
	a.Op(And, rD, rD, rT, false)
	a.Cmp(rD, rT, false)
	a.BCond(NE, g.exit)

	// Require pristine RegExp.prototype at its initial shape.
	a.Load(r8, rCtx, ncRT)
	a.Load(r9, r8, rtRel(0)) // realm
	a.Load(rD, r9, offRealmProtoR)
	a.Load(rD, rD, offObjShape)
	g.cmpMem(rD, r9, offRealmProtoS)
	a.BCond(NE, g.exit)
	a.LoadU8(rD, rD, offShapePrist)
	a.Cbz(rD, g.exit, false)

	// Argument regs[A+2] must be a flat ASCII string.
	g.regA(rD)
	a.Load(rC, rD, 32)
	g.cmpMem(rC, rCtx, ncStrBits)
	a.BCond(NE, g.exit)
	a.Load(rC, rD, 40) // subj
	g.cmpMemImm(rC, offStrLeft, 0)
	a.BCond(NE, g.exit)
	a.LoadU8(rS, rC, offStrASCII)
	a.Cbz(rS, g.exit, false)
	a.Store(rCtx, scr(sV0), rC)

	// Resolve c = &regConsts(cl.fn, rc)[w.C()].
	a.Load(rS, rCtx, ncRC)
	a.Load(rS, rS, offRCRC)
	a.Load(rS, rS, offBCRCConsts) // rc.Constants.ptr
	haveConsts := a.NewLabel()
	a.Cbnz(rS, haveConsts, true)
	a.Load(rS, rCtx, ncCl)
	a.Load(rS, rS, offClFn)
	a.Load(rS, rS, offFnConsts) // fn.Constants.ptr
	a.Bind(haveConsts)
	a.ShiftImm(Lsr, rD, rW, 48, true) // w.C()
	a.MovImm(rT, uint64(sizeConst))
	a.Mul(rD, rD, rT)
	a.Op(Add, rS, rS, rD, true) // c = &consts[kc]

	// Look up r.regexpLits[(uintptr(c) >> 5) & (regexpLitCount - 1)].
	a.ShiftImm(Lsr, rD, rS, 5, true)
	a.MovImm(rT, uint64(regexpLitCount-1))
	a.Op(And, rD, rD, rT, true)
	a.MovImm(rT, uint64(sizeRegLit))
	a.Mul(rD, rD, rT)
	a.Op(Add, rD, r8, rD, true)
	a.AddImm(rD, rD, int64(offRtRegExpLits), true)
	g.cmpMem(rS, rD, offRegLitC)
	a.BCond(NE, g.exit)
	a.Load(r9, rD, offRegLitRe)
	a.Load(r9, r9, 0)
	a.AddImm(r9, r9, int64(nativeFastOffset), true)
	a.LoadU32(rD, r9, offFastFlags)
	a.MovImm(rT, uint64(rxFlagSticky))
	a.Tst(rD, rT, false)
	a.BCond(NE, g.exit)

	a.Store(rCtx, scr(sKind), ZR)
	a.Store(rCtx, scr(sI), ZR)
	g.regexpMatchASCII(g.exit)
}

// directUnit reads a flat string with three bytes per unit when
// it has no cached UTF-16. The one-character string tables stop at
// Latin-1, so only numeric results can use this path.
func (g *armGen) directUnit(miss, have Label) {
	a := g.a
	direct := a.NewLabel()
	a.Cbz(rD, direct, true)
	g.final = append(g.final, func() {
		a.Bind(direct)
		stringunit.ARM64(a, rS, rC, rD, offStrS, offStrLen, miss)
		a.B(have)
	})
}

// charCodeUnit is amd64's: the code unit of the flat string in the
// scratch's sV0 at the position the number in D0 gives, stored by store,
// or NaN; anything else goes to miss.
func (g *armGen) charCodeUnit(miss Label, store func(FReg)) {
	a := g.a
	nan, wide, have, idx := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.FCmp(0, 0)
	a.BCond(VC, idx)
	a.FMovToF(0, ZR)
	a.Bind(idx)
	a.Fcvtzs(rC, 0)
	a.Load(rS, rCtx, scr(sV0))
	g.cmpMem(rC, rS, offStrLen)
	a.BCond(HS, nan)
	g.cmpMemImm(rS, offStrLeft, 0)
	a.BCond(NE, miss)
	a.LoadU8(rD, rS, offStrASCII)
	a.Cbz(rD, wide, false)
	a.Load(rD, rS, offStrS)
	a.Op(Add, rD, rD, rC, true)
	a.LoadU8(rC, rD, 0)
	a.B(have)
	a.Bind(wide)
	a.Load(rD, rS, offStrAux)
	g.directUnit(miss, have)
	a.AddLsl(rD, rD, rC, 1)
	a.LoadU16(rC, rD, 0)
	a.Bind(have)
	a.Scvtf(0, rC, true)
	store(0)
	a.Bind(nan)
	a.LoadF(0, rCtx, ncNaN)
	store(0)
}

// strUnitCall is amd64's: codePointAt's, at's or charAt's answer, by op,
// at the position the number in D0 gives of the flat string in the
// scratch's sV0, stored to register B; anything else goes to miss.
// FCVTZS saturates, so a position of no int64 is past the string either
// way, at's below zero too.
func (g *armGen) strUnitCall(op int32, miss Label) {
	a := g.a
	out, wide, have, idx := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.FCmp(0, 0)
	a.BCond(VC, idx)
	a.FMovToF(0, ZR)
	a.Bind(idx)
	a.Fcvtzs(rC, 0)
	a.Load(rS, rCtx, scr(sV0))
	if op == elemStrAt {
		pos := a.NewLabel()
		a.CmpImm(rC, 0, true)
		a.BCond(GE, pos)
		g.addMem(rC, rS, offStrLen)
		a.Bind(pos)
	}
	g.cmpMem(rC, rS, offStrLen)
	a.BCond(HS, out)
	g.cmpMemImm(rS, offStrLeft, 0)
	a.BCond(NE, miss)
	a.LoadU8(rD, rS, offStrASCII)
	a.Cbz(rD, wide, false)
	a.Load(rD, rS, offStrS)
	a.Op(Add, rD, rD, rC, true)
	a.LoadU8(rC, rD, 0)
	a.B(have)
	a.Bind(wide)
	a.Load(rD, rS, offStrAux)
	if op == elemStrCodePointAt {
		g.directUnit(miss, have)
	} else {
		a.Cbz(rD, miss, true)
	}
	a.AddLsl(rD, rD, rC, 1)
	if op == elemStrCodePointAt {
		// A high surrogate and a low one after it are a pair's code
		// point.
		a.AddImm(r9, rC, 1, true)
		a.LoadU16(rC, rD, 0)
		a.AddImm(r8, rC, -0xD800, false)
		a.CmpImm(r8, 0x400, false)
		a.BCond(HS, have)
		g.cmpMem(r9, rS, offStrLen)
		a.BCond(HS, have)
		a.LoadU16(r9, rD, 2)
		a.AddImm(r9, r9, -0xDC00, false)
		a.CmpImm(r9, 0x400, false)
		a.BCond(HS, have)
		a.ShiftImm(Lsl, r8, r8, 10, false)
		a.Op(Add, rC, r8, r9, true)
		a.AddImm(rC, rC, 0x10000, true)
	} else {
		a.LoadU16(rC, rD, 0)
	}
	a.Bind(have)
	if op == elemStrCodePointAt {
		a.Scvtf(0, rC, true)
		g.storeB(0)
		a.Bind(out)
		a.LoadF(0, rCtx, ncUndef)
		g.storeB(0)
		return
	}
	// The string of the code unit in rC, the runtime's.
	latin1, table := a.NewLabel(), a.NewLabel()
	a.Load(rD, rCtx, ncRT)
	a.CmpImm(rC, 128, false)
	a.BCond(HS, latin1)
	a.Load(rD, rD, offRtCharStrs)
	a.B(table)
	a.Bind(latin1)
	a.CmpImm(rC, 256, false)
	a.BCond(HS, miss)
	a.Load(rD, rD, offRtLatin1Strs)
	a.AddImm(rC, rC, -128, true)
	a.Bind(table)
	a.Cbz(rD, miss, true)
	a.LoadIdx(r8, rD, rC, true)
	a.Cbz(r8, miss, true)
	a.Load(r9, rCtx, ncStrBits)
	g.regB(rW)
	g.storeValue()
	a.Bind(out)
	if op == elemStrCharAt {
		a.Load(r9, rCtx, ncStrBits)
		a.Load(r8, rCtx, ncEmptyStr)
		g.regB(rW)
		g.storeValue()
		return
	}
	a.LoadF(0, rCtx, ncUndef)
	g.storeB(0)
}

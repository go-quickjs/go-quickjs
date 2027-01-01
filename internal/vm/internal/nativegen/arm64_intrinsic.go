package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/heap"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

func (g *armGen) storeB(x FReg) {
	g.regB(rD)
	g.a.StoreF(rD, 0, x)
	g.next()
}

func (g *armGen) storeRegB(src Reg) {
	g.regB(rD)
	g.a.Store(rD, 0, src)
	g.next()
}

// flatASCIICheck jumps to fail unless the string whose address is in hdrPtr
// is of ASCII and no rope: one whose text strText finds. Clobbers tmp.
func (g *armGen) flatASCIICheck(hdrPtr, tmp Reg, fail Label) {
	a := g.a
	a.LoadU16(tmp, hdrPtr, offHdrAux16)
	a.TstImm(tmp, uint64(strFlagASCII), false)
	a.BCond(EQ, fail)
	a.LoadU8(tmp, hdrPtr, offHdrKind)
	a.CmpImm(tmp, int64(heapKindConsString), false)
	a.BCond(EQ, fail)
}

// flatASCIIData puts in p, the address of a string flatASCIICheck took, that
// of its text's first byte and in n its length. tmp is its scratch.
func (g *armGen) flatASCIIData(p, n, tmp Reg) {
	g.strText(p, n, tmp, offStrLength, g.exit)
}

// loadRegExpData resolves *regexpData from a ClassRegExp ExoticHeader at
// objPtr into dst, jumping to fail if absent.
// tmp is neither dst nor objPtr.
func (g *armGen) loadRegExpData(dst, objPtr, tmp Reg, fail Label) {
	a := g.a
	a.Load(tmp, objPtr, offExoticExtern)
	a.Cbz(tmp, fail, true)
	a.Load(dst, tmp, offESData+8)
}

// checkRegExpProtoPristine checks that realm.proto.regexp still has
// realm.regexpProtoShape with pristine != 0. Clobbers tmp1, tmp2, rT.
func (g *armGen) checkRegExpProtoPristine(realm, tmp1, tmp2 Reg, fail Label) {
	a := g.a
	offRealmProtoR := off("Realm.proto") + off("intrinsics.regexp")
	offRealmProtoS := off("Realm.regexpProtoShape")
	offShapePrist := off("shape.pristine")
	a.LoadU32(tmp1, realm, offRealmProtoR)
	a.Cbz(tmp1, fail, false)
	a.Load(tmp2, realm, offRealmProtoS)
	a.Cbz(tmp2, fail, true)
	a.LoadU8(rT, tmp2, offShapePrist)
	a.Cbz(rT, fail, false)
	a.LoadU32(tmp2, tmp2, offShapeRecordID)
	a.Cbz(tmp2, fail, false)
	g.refToPtrFast(tmp1, tmp1)
	a.LoadU32(rT, tmp1, offHdrAux32)
	a.Cmp(rT, tmp2, false)
	a.BCond(NE, fail)
}

// strIntrinsic is amd64's (amd64_intrinsic.go): call_method_w's call of
// a String.prototype method its site cached, known by its callOp/elemOp and
// answered by its kernel.
// Entry: rC=*regCallCache, rS=win, rW=w. Preserves rW on jumps to other.
func (g *armGen) strIntrinsic(other, light Label) {
	a := g.a
	strIntrinsicOps()
	code, more := a.NewLabel(), a.NewLabel()
	// Require argc == 1 (X(w) == 1).
	a.Ubfx(rD, rW, 8, 8)
	a.CmpImm(rD, 1, false)
	a.BCond(NE, other)
	// Resolve *funcData of win[0] into r9 and its elemOp into rD.
	a.Load(r8, rS, 0)
	g.valToFuncData(r9, r8, rD, other)
	a.LoadU8(rD, r9, offFDElemOp)
	a.LoadU8(r8, r9, off("funcData.callOp"))
	a.Cbz(r8, other, false)
	a.AddImm(r8, r8, -int64(callOpStrUnit), false)
	a.CmpImm(r8, int64(elemStrCodePointAt-elemStrAt), false)
	a.BCond(HI, more)
	// A callOp is a built-in's own, never a bound function's, whose data
	// bind makes anew.
	// The receiver (win[1]) a non-null string, the argument (win[2]) a number.
	a.Load(r9, rS, 8)
	a.Load(rT, rCtx, ncStrBits)
	a.Op(Eor, rT, r9, rT, true)
	a.ShiftImm(Lsr, rJ, rT, 32, true)
	a.Cbnz(rJ, light, true)
	a.Cbz(rT, light, false)
	g.refToPtrFast(rD, rT)
	a.Store(rCtx, scr(sV0), rD)
	a.AddImm(rD, rS, 16, true)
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
// Array.prototype.join (0/1-element dense arrays) out of line.
// Entry: r9=*funcData, rD=elemOp, r8=its callOp less callOpStrUnit
// (32 bits), rS=win, rC=*regCallCache, rW=w.
func (g *armGen) moreIntrinsics(other, light Label) {
	a := g.a
	strSearchIntrinsicOps()

	offRealmInitS := off("Realm.regexpInitShape")
	offRdRe := off("regexpData.re")
	offRdRealm := off("regexpData.realm")
	offFastFlags := off("NativeFast.Flags")
	offRtJoining := rtRel(off("Runtime.joining"))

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
	a.Load(r9, rS, 8)
	a.Load(rT, rCtx, ncStrBits)
	a.Op(Eor, rJ, r9, rT, true)
	a.ShiftImm(Lsr, rK, rJ, 32, true)
	a.Cbnz(rK, light, true)
	a.Cbz(rJ, light, false)
	g.refToPtrFast(rD, rJ) // subjPtr
	g.flatASCIICheck(rD, rK, light)

	a.Load(r9, rS, 16)
	a.Op(Eor, rJ, r9, rT, true)
	a.ShiftImm(Lsr, rK, rJ, 32, true)
	a.Cbnz(rK, light, true)
	a.Cbz(rJ, light, false)
	g.refToPtrFast(rC, rJ) // needlePtr
	g.flatASCIICheck(rC, rK, light)

	doSearch := a.NewLabel()
	a.CmpImm(r8, int64(elemStrStartsWith-elemStrIndexOf), false)
	a.BCond(LO, doSearch)

	// startsWith (r8==3) / endsWith (r8==4).
	a.LoadU32(r9, rC, offStrLength) // nLen
	a.LoadU32(rS, rD, offStrLength) // sLen
	a.Cbz(r9, retTrue, true)
	a.Cmp(r9, rS, true)
	a.BCond(HI, retFalse)
	a.CmpImm(r9, 128, true)
	a.BCond(HI, light)
	g.flatASCIIData(rD, rS, rT) // sPtr, sLen
	g.flatASCIIData(rC, r9, rT) // nPtr, nLen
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
	a.LoadU32(r9, rC, offStrLength) // nLen
	a.LoadU32(rS, rD, offStrLength) // sLen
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
	g.flatASCIIData(rD, rS, rT) // sPtr, sLen
	g.flatASCIIData(rC, r9, rT) // nPtr, nLen
	a.Op(Sub, rS, rS, r9, true) // last = sLen - nLen
	a.Store(rCtx, scr(sEnd), rS)
	a.Store(rCtx, scr(sI), r9) // nLen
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
	a.Load(r9, rS, 8)
	g.objectFromVal(rD, rC, r9, light) // roPtr in rD
	a.Store(rCtx, scr(sV1), rD)
	a.Load(r9, rS, 16)
	a.Load(rT, rCtx, ncStrBits)
	a.Op(Eor, rT, r9, rT, true)
	a.ShiftImm(Lsr, rJ, rT, 32, true)
	a.Cbnz(rJ, light, true)
	a.Cbz(rT, light, false)
	a.MovRR32(rJ, rT)
	a.Store(rCtx, scr(sV0), rJ) // subjRef (uint32)
	g.refToPtrFast(rC, rJ)      // subjPtr
	g.flatASCIICheck(rC, rJ, light)

	// Validate intrinsic RegExp, pristine RegExp.prototype, same realm, numeric lastIndex.
	g.regexpClass(rD, light)
	a.Load(r8, rCtx, ncRT)
	a.Load(r8, r8, offRtRealm) // realm
	a.Load(rS, r8, offRealmInitS)
	a.Cbz(rS, light, true)
	a.LoadU32(rS, rS, offShapeRecordID)
	a.LoadU32(rT, rD, offHdrAux32)
	a.Cmp(rT, rS, false)
	a.BCond(NE, light)
	g.checkRegExpProtoPristine(r8, rS, rJ, light)
	g.loadRegExpData(r9, rD, rS, light)
	g.cmpMem(r8, r9, offRdRealm)
	a.BCond(NE, light)
	// lastIndex is at ro.Vals[0]; must be a number (< rTag).
	a.LoadU32(rS, rD, offObjVals)
	a.Cbz(rS, light, false)
	g.refToPtrFast(rS, rS)
	a.Load(rS, rS, 0) // lastIndex Value bits
	a.Cmp(rS, rTag, true)
	a.BCond(HS, light)

	a.Load(r9, r9, offRdRe)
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
	a.LoadU32(rT, rC, offStrLength)
	a.Cmp(rS, rT, true)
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
	a.Load(r8, r8, offRtRealm) // realm

	// String.prototype.search(re).
	a.LoadU8(rD, r9, offFDBound)
	a.Cbnz(rD, other, false)
	g.goCallRoom(searchTicks, searchFrames, light)
	// win[1] = flat ASCII String (subj), win[2] = RegExp Object (ro).
	a.Load(r9, rS, 8)
	a.Load(rT, rCtx, ncStrBits)
	a.Op(Eor, rT, r9, rT, true)
	a.ShiftImm(Lsr, rJ, rT, 32, true)
	a.Cbnz(rJ, light, true)
	a.Cbz(rT, light, false)
	a.MovRR32(rJ, rT)
	a.Store(rCtx, scr(sV0), rJ) // subjRef (uint32)
	g.refToPtrFast(rC, rJ)      // subjPtr
	g.flatASCIICheck(rC, rJ, light)

	a.Load(r9, rS, 16)
	g.objectFromVal(rD, rC, r9, light) // roPtr in rD
	a.Store(rCtx, scr(sV1), rD)
	g.regexpClass(rD, light)

	a.Load(rS, r8, offRealmInitS)
	a.Cbz(rS, light, true)
	a.LoadU32(rS, rS, offShapeRecordID)
	a.LoadU32(rT, rD, offHdrAux32)
	a.Cmp(rT, rS, false)
	a.BCond(NE, light)
	g.checkRegExpProtoPristine(r8, rS, rJ, light)
	g.loadRegExpData(r9, rD, rS, light)
	g.cmpMem(r8, r9, offRdRealm)
	a.BCond(NE, light)
	a.LoadU32(rS, rD, offObjVals)
	a.Cbz(rS, light, false)
	g.refToPtrFast(rS, rS)
	a.Load(rS, rS, 0)
	a.Cmp(rS, rTag, true)
	a.BCond(HS, light)

	a.Load(r9, r9, offRdRe)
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
	a.Load(r9, rS, 8)
	g.objectFromVal(rD, rC, r9, light) // arrPtr in rD
	a.LoadU8(r8, rD, offHdrKind)
	a.CmpImm(r8, int64(ClassArray), false)
	a.BCond(NE, light)
	a.LoadU16(r8, rD, offHdrAux16)
	a.MovImm(rT, uint64(objHasSparseElements))
	a.Tst(r8, rT, false)
	a.BCond(NE, light)
	sepOK := a.NewLabel()
	a.Load(r9, rS, 16)
	g.cmpMem(r9, rCtx, ncUndef)
	a.BCond(EQ, sepOK)
	a.Load(rT, rCtx, ncStrBits)
	a.Op(Eor, rT, r9, rT, true)
	a.ShiftImm(Lsr, rT, rT, 32, true)
	a.Cbnz(rT, light, true)
	a.Bind(sepOK)
	join0, joinEmpty1 := a.NewLabel(), a.NewLabel()
	a.MovImm(rT, uint64(objHasExt))
	a.Tst(r8, rT, false)
	a.BCond(EQ, join0)
	a.LoadU32(rC, rD, offArrLen) // len(elems)
	a.Cbz(rC, join0, false)
	a.CmpImm(rC, 1, false)
	a.BCond(NE, light)
	a.LoadU32(rD, rD, offArrElems)
	a.Cbz(rD, light, false)
	g.refToPtrFast(rD, rD)
	a.Load(r9, rD, 0) // elems[0]
	joinNotStr := a.NewLabel()
	a.Load(rT, rCtx, ncStrBits)
	a.Op(Eor, rT, r9, rT, true)
	a.ShiftImm(Lsr, rT, rT, 32, true)
	a.Cbnz(rT, joinNotStr, true)
	g.goCallSpend(joinTicks+1, joinFrames, light)
	a.Load(rW, rIP, 0)
	g.storeRegB(r9)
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
	a.Load(r9, rCtx, ncEmptyStrVal)
	a.Load(rW, rIP, 0)
	g.storeRegB(r9)

	a.Bind(retTrue)
	a.Load(rW, rIP, 0)
	a.Load(r9, rCtx, ncTrue)
	g.storeRegB(r9)

	a.Bind(retFalse)
	a.Load(rW, rIP, 0)
	a.Load(r9, rCtx, ncFalse)
	g.storeRegB(r9)

	a.Bind(rxRun)
	g.regexpMatchASCII(light)
}

// goCallRoom is amd64's (amd64_intrinsic.go). It writes rD, rC, and rT.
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

// goCallSpent is amd64's. It writes rD and rT.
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
	a.LoadU8(rS, obj, offHdrKind)
	a.CmpImm(rS, int64(ClassRegExp), false)
	a.BCond(NE, fail)
}

// regexpMatchASCII is amd64's shared ASCII NativeFast match & legacyRegExp
// commit kernel for RegExp.prototype.test, String.prototype.search, and RLit.
func (g *armGen) regexpMatchASCII(fail Label) {
	a := g.a
	offFastKind := off("NativeFast.Kind")
	offFastLitPtr := off("NativeFast.LitPtr")
	offFastLitLen := off("NativeFast.LitLen")
	offFastClsBits := off("NativeFast.ClassBits")
	offFastAnchored := off("NativeFast.Anchored")
	offFastHasReq := off("NativeFast.HasReqLit")
	offFastReqMin := off("NativeFast.ReqLitMinOff")
	offFastReqPtr := off("NativeFast.ReqLitPtr")
	offFastReqLen := off("NativeFast.ReqLitLen")
	leg := off("Realm.legacyRegExp")
	offRealmLegInv := leg + off("legacyRegExpStatics.invalid")
	offRealmLegIn := leg + off("legacyRegExpStatics.input")
	offRealmLegSub := leg + off("legacyRegExpStatics.subject")
	offRealmLegBuf := leg + off("legacyRegExpStatics.bufs")
	offRealmLegWh := leg + off("legacyRegExpStatics.which")
	offRealmLegN := leg + off("legacyRegExpStatics.n")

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
	a.Load(rD, rCtx, scr(sV0))
	g.refToPtrFast(rD, rD)
	g.flatASCIIData(rD, rS, rT) // sPtr in rD, sLen in rS
	a.Load(r8, rCtx, scr(sI))   // pos = start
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
	g.refToPtrFast(rD, rD)
	g.flatASCIIData(rD, rS, rT) // sPtr in rD, sLen in rS
	a.Load(r8, rCtx, scr(sI))
	a.Op(Sub, rW, rS, r8, true)
	a.CmpImm(rW, 128, true)
	a.BCond(HI, fail)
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
	g.refToPtrFast(rD, rD)
	g.flatASCIIData(rD, rS, rT) // sPtr in rD, sLen in rS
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
	g.refToPtrFast(rD, rD)
	g.flatASCIIData(rD, rS, rT)
	a.Cbz(rS, rxMiss, false)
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
	a.Load(rD, rCtx, scr(sV0))
	g.refToPtrFast(rD, rD)
	g.flatASCIIData(rD, rS, rT) // sPtr in rD, sLen in rS
	a.Load(r8, rCtx, scr(sI))   // start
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
	a.Load(rD, rD, offRtRealm) // realm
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
	// legacyRegExp.input and .subject are 32-bit String Refs (no Go write barrier).
	a.Load(rC, rCtx, scr(sV0))
	a.Store32(rD, offRealmLegIn, rC)
	a.Store32(rD, offRealmLegSub, rC)

	hitSearch := a.NewLabel()
	hitGlobal := a.NewLabel()
	g.cmpMemImm(rCtx, scr(sKind), 1)
	a.BCond(EQ, hitGlobal)
	a.BCond(HI, hitSearch)
	a.Load(rW, rIP, 0)
	a.Load(r9, rCtx, ncTrue)
	g.storeRegB(r9)

	a.Bind(hitGlobal)
	g.goCallSpent(testTicks)
	a.Load(rD, rCtx, scr(sV1)) // roPtr
	a.LoadU32(rD, rD, offObjVals)
	g.refToPtrFast(rD, rD)
	a.Load(rC, rCtx, scr(sEnd))
	a.Scvtf(0, rC, true)
	a.StoreF(rD, 0, 0)
	a.Load(rW, rIP, 0)
	a.Load(r9, rCtx, ncTrue)
	g.storeRegB(r9)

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
	a.Load(r9, rCtx, ncFalse)
	g.storeRegB(r9)

	a.Bind(missGlobal)
	g.goCallSpent(testTicks)
	a.Load(rD, rCtx, scr(sV1)) // roPtr
	a.LoadU32(rD, rD, offObjVals)
	g.refToPtrFast(rD, rD)
	a.Store(rD, 0, ZR)
	a.Load(rW, rIP, 0)
	a.Load(r9, rCtx, ncFalse)
	g.storeRegB(r9)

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
	offRCRC := off("regCode.rc")
	offBCRCConsts := off("RegCode.Constants")
	offFnConsts := off("Function.Constants")
	sizeConst := size("Constant")
	offRtRegExpLits := rtRel(off("Runtime.regexpLits"))
	sizeRegLit := size("regexpLiteral")
	offRegLitC := off("regexpLiteral.c")
	offRegLitRe := off("regexpLiteral.re")
	offFastFlags := off("NativeFast.Flags")

	// Require RLitTest | RLitCall.
	a.Ubfx(rD, rW, 8, 8)
	a.MovImm(rT, uint64(rLitTest|rLitCall))
	a.Op(And, rD, rD, rT, false)
	a.Cmp(rD, rT, false)
	a.BCond(NE, g.exit)

	// Require pristine RegExp.prototype at its initial shape.
	a.Load(r8, rCtx, ncRT)
	a.Load(r9, r8, offRtRealm) // realm
	g.checkRegExpProtoPristine(r9, rD, rC, g.exit)

	// Argument regs[A+2] (8-byte Value at A*8 + 16) must be a flat ASCII string.
	g.regA(rD)
	a.Load(r9, rD, 16)
	a.Load(rT, rCtx, ncStrBits)
	a.Op(Eor, rT, r9, rT, true)
	a.ShiftImm(Lsr, rJ, rT, 32, true)
	a.Cbnz(rJ, g.exit, true)
	a.Cbz(rT, g.exit, false)
	a.MovRR32(rJ, rT)
	a.Store(rCtx, scr(sV0), rJ) // subjRef (uint32)
	g.refToPtrFast(rC, rJ)      // subjPtr
	g.flatASCIICheck(rC, rS, g.exit)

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

// charCodeUnit is amd64's: the code unit of the flat string in the
// scratch's sV0 (cage pointer) at the position the number in D0 gives,
// stored by store, or NaN; anything else goes to miss.
func (g *armGen) charCodeUnit(miss Label, store func(FReg)) {
	a := g.a
	nan, have, idx := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.FCmp(0, 0)
	a.BCond(VC, idx)
	a.FMovToF(0, ZR)
	a.Bind(idx)
	a.Fcvtzs(rC, 0)
	a.Load(rS, rCtx, scr(sV0))
	a.LoadU32(rD, rS, offStrLength)
	a.Cmp(rC, rD, true)
	a.BCond(HS, nan)
	g.strUnit(false, miss, have)

	a.Bind(have)
	a.Scvtf(0, rC, true)
	store(0)
	a.Bind(nan)
	a.LoadF(0, rCtx, ncNaN)
	store(0)
}

// strUnitCall is amd64's: codePointAt's, at's or charAt's answer, by op,
// at the position the number in D0 gives of the flat string in the
// scratch's sV0 (cage pointer), stored to register B; anything else goes to
// miss. FCVTZS saturates, so a position of no int64 is past the string either
// way, at's below zero too.
func (g *armGen) strUnitCall(op int32, miss Label) {
	a := g.a
	out, have, idx := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.FCmp(0, 0)
	a.BCond(VC, idx)
	a.FMovToF(0, ZR)
	a.Bind(idx)
	a.Fcvtzs(rC, 0)
	a.Load(rS, rCtx, scr(sV0))
	a.LoadU32(rD, rS, offStrLength)
	if op == elemStrAt {
		pos := a.NewLabel()
		a.CmpImm(rC, 0, true)
		a.BCond(GE, pos)
		a.Op(Add, rC, rC, rD, true)
		a.Bind(pos)
	}
	a.Cmp(rC, rD, true)
	a.BCond(HS, out)
	if op == elemStrCodePointAt {
		a.Store(rCtx, scr(sEnd), rD)
	}
	g.strUnit(op == elemStrCodePointAt, miss, have)

	a.Bind(have)
	if op == elemStrCodePointAt {
		a.Scvtf(0, rC, true)
		g.storeB(0)
		a.Bind(out)
		a.Load(r9, rCtx, ncUndef)
		g.storeRegB(r9)
		return
	}
	// The 1-char string Ref of the code unit in rC, from Runtime.charStrings /
	// Runtime.latin1Strings (*[128]String, 4-byte Refs).
	latin1, table := a.NewLabel(), a.NewLabel()
	a.Load(rD, rCtx, ncRT)
	a.CmpImm(rC, 128, false)
	a.BCond(HS, latin1)
	a.Load(rD, rD, rtRel(off("Runtime.charStrings")))
	a.B(table)
	a.Bind(latin1)
	a.CmpImm(rC, 256, false)
	a.BCond(HS, miss)
	a.Load(rD, rD, rtRel(off("Runtime.latin1Strings")))
	a.AddImm(rC, rC, -128, true)
	a.Bind(table)
	a.Cbz(rD, miss, true)
	a.AddLsl(rD, rD, rC, 2)
	a.LoadU32(r8, rD, 0)
	a.Cbz(r8, miss, false)
	a.Load(r9, rCtx, ncStrBits)
	a.Op(Orr, r9, r9, r8, true)
	g.storeRegB(r9)

	a.Bind(out)
	if op == elemStrCharAt {
		a.Load(r9, rCtx, ncEmptyStrVal)
		g.storeRegB(r9)
		return
	}
	a.Load(r9, rCtx, ncUndef)
	g.storeRegB(r9)
}

// appendStr emits RAppend (R[A] = R[A] + R[B], X == 0) on the engine heap,
// matching amd64's: bump-allocates a flat ASCII string when both operands are
// FlatASCIIString with combined length <= appendMax (64B), or a 24-byte
// ConsStringObj for longer ASCII strings and ropes without leaving native code.
func (g *armGen) appendStr() {
	a := g.a
	consPath, doneEmptyB := a.NewLabel(), a.NewLabel()
	// Reject RAppendPrefix (X != 0) and metered runtimes.
	a.Ubfx(rD, rW, 8, 8)
	a.Cbnz(rD, g.exit, false)
	a.Load(rS, rCtx, ncRT)
	a.Load(rC, rS, offRtMeter)
	a.Cbnz(rC, g.exit, true)

	// Validate R[A] is a non-null TagString -> refA in rV0, ptrA in rS.
	g.regA(rD)
	a.Load(r9, rD, 0)
	a.Load(rT, rCtx, ncStrBits)
	a.Op(Eor, rJ, r9, rT, true)
	a.ShiftImm(Lsr, rK, rJ, 32, true)
	a.Cbnz(rK, g.exit, true)
	a.Cbz(rJ, g.exit, false)
	a.MovRR32(rV0, rJ)
	g.refToPtrFast(rS, rV0)

	// Validate R[B] is a non-null TagString -> refB in rK, ptrB in rD.
	g.regB(rD)
	a.Load(r9, rD, 0)
	a.Op(Eor, rJ, r9, rT, true)
	a.ShiftImm(Lsr, rK, rJ, 32, true)
	a.Cbnz(rK, g.exit, true)
	a.Cbz(rJ, g.exit, false)
	a.MovRR32(rK, rJ)
	g.refToPtrFast(rD, rK)

	// Fast empty checks: R[B] == "" is a no-op; R[A] == "" stores R[B].
	a.LoadU32(r8, rD, offStrLength) // lenB
	a.Cbz(r8, doneEmptyB, false)
	a.LoadU32(rC, rS, offStrLength) // lenA
	notEmptyA := a.NewLabel()
	a.Cbnz(rC, notEmptyA, false)
	g.storeRegA(r9)

	a.Bind(notEmptyA)
	// Require both strings to have StrFlagASCII (no surrogate join, Length == ByteLen).
	a.LoadU16(r9, rS, offHdrAux16)
	a.TstImm(r9, uint64(strFlagASCII), false)
	a.BCond(EQ, g.exit)
	a.LoadU16(r9, rD, offHdrAux16)
	a.TstImm(r9, uint64(strFlagASCII), false)
	a.BCond(EQ, g.exit)

	// totalLen = lenA + lenB <= appendLimit.
	a.Op(Add, r9, rC, r8, true)
	a.MovImm(rT, appendLimit)
	a.Cmp(r9, rT, true)
	a.BCond(HI, g.exit)

	// If totalLen <= appendMax and both are KindFlatASCIIString, bump-alloc a flat ASCII string.
	a.CmpImm(r9, int64(appendMax), true)
	a.BCond(HI, consPath)
	a.LoadU8(rT, rS, offHdrKind)
	a.CmpImm(rT, int64(heapKindFlatASCII), false)
	a.BCond(NE, consPath)
	a.LoadU8(rT, rD, offHdrKind)
	a.CmpImm(rT, int64(heapKindFlatASCII), false)
	a.BCond(NE, consPath)

	// allocSize = alignUp(heapStringHdrSize + totalLen, 8) in rJ.
	a.AddImm(rJ, r9, int64(heapStringHdrSize+7), true)
	a.AndImm(rJ, rJ, ^uint64(7), true)
	a.Load(rV0, rCtx, ncHeapCursor)
	a.Load(rK, rV0, 0) // cur
	a.Load(rT, rCtx, ncHeapLimit)
	a.Load(rT, rT, 0) // lim
	a.Op(Sub, rT, rT, rK, true)
	a.Cmp(rT, rJ, true)
	a.BCond(LO, g.exit)
	a.Op(Add, rT, rK, rJ, true)
	a.Store(rV0, 0, rT)
	// Zero the last 8-byte word for clean alignment padding.
	a.Store(rT, -8, ZR)
	// Write FlatASCIIString header.
	hdr0 := uint64(heapKindFlatASCII) | uint64(heapColorYoung|heapFlagLogged)<<8 | uint64(strFlagASCII)<<16
	a.MovImm(rT, hdr0)
	a.Store(rK, 0, rT)
	a.ShiftImm(Lsl, rT, r9, 32, true)
	a.Op(Orr, rT, rT, r9, true)
	a.Store(rK, 8, rT)
	// Copy ptrA's bytes (lenA in rC) then ptrB's bytes (lenB in r8) into cur + 16.
	a.AddImm(rJ, rK, int64(heapStringHdrSize), true)
	a.AddImm(rS, rS, int64(heapStringHdrSize), true)
	copyA := a.NewLabel()
	a.Bind(copyA)
	a.LoadU8(rT, rS, 0)
	a.Store8(rJ, 0, rT)
	a.AddImm(rS, rS, 1, true)
	a.AddImm(rJ, rJ, 1, true)
	a.SubsImm(rC, rC, 1, true)
	a.BCond(NE, copyA)
	a.AddImm(rD, rD, int64(heapStringHdrSize), true)
	copyB := a.NewLabel()
	a.Bind(copyB)
	a.LoadU8(rT, rD, 0)
	a.Store8(rJ, 0, rT)
	a.AddImm(rD, rD, 1, true)
	a.AddImm(rJ, rJ, 1, true)
	a.SubsImm(r8, r8, 1, true)
	a.BCond(NE, copyB)
	// Tag new Ref = (cur - cageBase) >> 3 and store in R[A].
	a.Op(Sub, rK, rK, rCage, true)
	a.ShiftImm(Lsr, rK, rK, 3, true)
	a.Load(r9, rCtx, ncStrBits)
	a.Op(Orr, r9, r9, rK, true)
	g.storeRegA(r9)

	// Bump-allocate a 24-byte ConsStringObj for longer ASCII strings or ropes.
	a.Bind(consPath)
	a.Load(rD, rCtx, ncHeapCursor)
	a.Load(rC, rD, 0) // cur
	a.Load(rT, rCtx, ncHeapLimit)
	a.Load(rT, rT, 0) // lim
	a.Op(Sub, rT, rT, rC, true)
	a.CmpImm(rT, int64(heap.ConsStringSize), true)
	a.BCond(LO, g.exit)
	a.AddImm(rT, rC, int64(heap.ConsStringSize), true)
	a.Store(rD, 0, rT)
	consHdr0 := uint64(heapKindConsString) | uint64(heapColorYoung|heapFlagLogged)<<8 | uint64(strFlagASCII)<<16
	a.MovImm(rT, consHdr0)
	a.Store(rC, 0, rT)
	a.ShiftImm(Lsl, rT, r9, 32, true)
	a.Op(Orr, rT, rT, r9, true)
	a.Store(rC, 8, rT)
	a.Store32(rC, off("ConsStringObj.Left"), rV0)
	a.Store32(rC, off("ConsStringObj.Right"), rK)
	a.Op(Sub, rC, rC, rCage, true)
	a.ShiftImm(Lsr, rC, rC, 3, true)
	a.Load(r9, rCtx, ncStrBits)
	a.Op(Orr, r9, r9, rC, true)
	g.storeRegA(r9)

	a.Bind(doneEmptyB)
	g.next()
}

// reflectConstruct is a call of the realm's Reflect.construct, as amd64's:
// nativeReflect called through callH with no exit, then the constructor
// entered; anything else the built-in's call, at light.
func (g *armGen) reflectConstruct(light Label) {
	a := g.a
	after, done := a.NewLabel(), a.NewLabel()
	a.ShiftImm(Lsr, rC, rW, 48, true)
	a.Load(r9, rCtx, ncCC)
	a.MovImm(r8, uint64(sizeE))
	a.Mul(rC, rC, r8)
	g.addMem(rC, r9, offCCRegCalls)
	a.LoadU32(r8, rC, offECallee)
	a.Load(rD, rCtx, ncRT)
	a.Load(rD, rD, offRtRealm)
	g.addMem(rD, rCtx, off("nativeCtx.reflect"))
	a.LoadU32(rT, rD, 0)
	a.Cmp(r8, rT, false)
	a.BCond(NE, light)
	a.Store(rCtx, ncIP, rIP)
	a.Store(rCtx, ncBudget, rBud)
	a.Load(rD, rCtx, ncRT)
	a.Store(rD, offRtBackEdges, rBud)
	a.Adr(r8, after)
	a.Store(rCtx, ncAfter, r8)
	a.MovRR(rC, rW)
	a.Load(rD, rCtx, ncCodeBase)
	a.Op(Sub, rD, rIP, rD, true)
	a.ShiftImm(Lsr, rD, rD, 3, true)
	a.MovRR(rS, rCtx)
	a.MovRR(rW, rRegs)
	a.Load(rFn, rCtx, off("nativeCtx.reflectFn"))
	a.Load(rJ, rCtx, ncCallH)
	a.Br(rJ)
	a.Bind(after)
	g.reload(false)
	a.MovRR(rC, rW)
	a.Load(rW, rIP, 0)
	a.Cbz(rC, light, true)
	a.CmpImm(rC, 2, true)
	a.BCond(EQ, done)
	a.Load(rC, rCtx, scr(sE))
	a.Load(rS, rCtx, scr(sWin))
	a.MovImm(r9, uint64(regCallEnter))
	g.enter(enterReflect, g.exit)
	a.Bind(done)
	g.next()
}

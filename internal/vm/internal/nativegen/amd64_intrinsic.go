package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/heap"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// enterReflect is a construction Reflect.construct makes (reflectConstruct),
// its argument count in scr(sArgc), its new.target Value in scr(sNewTgt), and
// its derived-class thisBinding in scr(sThisRef), as nativeReflect leaves them.
const enterReflect = enterSuper + 1

func (g *nativeGen) storeB(x XReg) {
	g.decB(RDX)
	g.a.StoreSDIdx(R12, RDX, 1, 0, x)
	g.next()
}

func (g *nativeGen) storeRegB(src Reg) {
	g.decB(RDX)
	g.a.StoreIdx(R12, RDX, 1, 0, src)
	g.next()
}

// flatASCIICheck jumps to fail unless the string whose address is in hdrPtr
// is of ASCII and no rope: one whose text strText finds. Clobbers tmp.
func (g *nativeGen) flatASCIICheck(hdrPtr, tmp Reg, fail Label) {
	a := g.a
	a.TestMem8(hdrPtr, offHdrAux16, uint8(strFlagASCII))
	a.Jcc(CondE, fail)
	a.LoadU8(tmp, hdrPtr, offHdrKind)
	a.OpImm(Cmp, tmp, int32(heapKindConsString), false)
	a.Jcc(CondE, fail)
}

// flatASCIIData puts in p, the address of a string flatASCIICheck took, that
// of its text's first byte and in n its length. tmp is its scratch.
func (g *nativeGen) flatASCIIData(p, n, tmp Reg) {
	g.strText(p, n, tmp, offStrLength, g.exit)
}

// loadRegExpData resolves *regexpData from a ClassRegExp ExoticHeader at
// objPtr into dst, jumping to fail if absent.
// tmp is neither dst nor objPtr.
func (g *nativeGen) loadRegExpData(dst, objPtr, tmp Reg, fail Label) {
	a := g.a
	a.Load(tmp, objPtr, offExoticExtern)
	a.Op(Test, tmp, tmp, true)
	a.Jcc(CondE, fail)
	a.Load(dst, tmp, offESData+8)
}

// checkRegExpProtoPristine checks that realm.proto.regexp still has
// realm.regexpProtoShape with pristine != 0. tmp1, tmp2, and tmp3 must be
// pairwise distinct.
func (g *nativeGen) checkRegExpProtoPristine(realm, tmp1, tmp2, tmp3 Reg, fail Label) {
	a := g.a
	offRealmProtoR := off("Realm.proto") + off("intrinsics.regexp")
	offRealmProtoS := off("Realm.regexpProtoShape")
	offShapePrist := off("shape.pristine")
	a.LoadU32(tmp1, realm, offRealmProtoR)
	a.Op(Test, tmp1, tmp1, false)
	a.Jcc(CondE, fail)
	a.Load(tmp2, realm, offRealmProtoS)
	a.Op(Test, tmp2, tmp2, true)
	a.Jcc(CondE, fail)
	a.LoadU8(tmp3, tmp2, offShapePrist)
	a.Op(Test, tmp3, tmp3, false)
	a.Jcc(CondE, fail)
	a.LoadU32(tmp2, tmp2, offShapeRecordID)
	a.Op(Test, tmp2, tmp2, false)
	a.Jcc(CondE, fail)
	g.refToPtr(tmp1, tmp1, tmp3)
	a.CmpMem(tmp2, tmp1, offHdrAux32, false)
	a.Jcc(CondNE, fail)
}

// strIntrinsic is call_method_w's call, of one argument, of a built-in
// its site cached that is one of String.prototype's methods the handlers
// answer themselves, on a string: the target, the site's cache entry,
// decides, as V8's call feedback does, not the instruction, so the call
// is the one call_method_w every other callee has -- the method read
// before the argument was evaluated, a script override or another
// built-in the cache's like any other callee -- and the JIT reads the
// same feedback. Each method is known by its elemOp, the built-in's own
// mark of a frameless application (setElemOp): charCodeAt answered by
// the kernel its fused form has (charCodeUnit), codePointAt, at and
// charAt by their own (strUnitCall), whose four elemOps are in a row,
// so that any other built-in is told by one compare. Another built-in,
// or a non-1-arg call, goes on to other; a receiver that is not a string,
// an argument that is not a number or anything the kernel does not answer,
// to light, nativeBuiltin's call of the built-in.
// Entry: RCX=*regCallCache, RSI=win, RAX=w. Preserves RAX on jumps to other.
func (g *nativeGen) strIntrinsic(other, light Label) {
	a := g.a
	strIntrinsicOps()
	code, miss := a.NewLabel(), a.NewLabel()
	// Require argc == 1 (X(w) == 1).
	a.MovRR32(RDX, RAX)
	a.ShiftImm(Shr, RDX, 8, false)
	a.OpImm(And, RDX, 0xFF, false)
	a.OpImm(Cmp, RDX, 1, false)
	a.Jcc(CondNE, other)
	// Resolve *funcData of win[0] into R9 and its elemOp into RDX.
	a.Load(R8, RSI, 0)
	g.valToFuncData(R9, R8, RDX, other)
	a.LoadU8(RDX, R9, offFDElemOp)
	// The built-in's callOp: none for every built-in but those the
	// handlers answer, which goes on at once; less callOpStrUnit, the
	// at family's place in it, as its elemOps' had been, past it for
	// the others (moreIntrinsics).
	a.LoadU8(R8, R9, off("funcData.callOp"))
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, other)
	a.OpImm(Sub, R8, callOpStrUnit, false)
	a.OpImm(Cmp, R8, elemStrCodePointAt-elemStrAt, false)
	a.Jcc(CondA, miss)
	// A callOp is a built-in's own, never a bound function's, whose
	// data bind makes anew.
	// The receiver (win[1]) a non-null string, the argument (win[2]) a number.
	a.Load(R9, RSI, 8)
	g.checkTagRef(RDX, R9, RCX, ncStrBits, light)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, light)
	g.refToPtr(RDX, RDX, RCX)
	a.Store(RDI, scr(sV0), RDX)
	a.Load(R9, RSI, 16)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondAE, light)
	a.LoadSD(0, RSI, 16)
	a.OpImm(Cmp, R8, elemStrCharCodeAt-elemStrAt, false)
	a.Jcc(CondNE, code)
	g.charCodeUnit(light, g.storeB)
	a.Bind(code)
	point, char := a.NewLabel(), a.NewLabel()
	a.OpImm(Cmp, R8, elemStrCodePointAt-elemStrAt, false)
	a.Jcc(CondE, point)
	a.OpImm(Cmp, R8, elemStrCharAt-elemStrAt, false)
	a.Jcc(CondE, char)
	g.strUnitCall(elemStrAt, light)
	a.Bind(char)
	g.strUnitCall(elemStrCharAt, light)
	a.Bind(point)
	g.strUnitCall(elemStrCodePointAt, light)
	g.outOfLine(func() {
		a.Bind(miss)
		g.moreIntrinsics(other, light)
	})
}

// strSearchIntrinsicOps checks the ordering of indexOf, lastIndexOf,
// includes, startsWith and endsWith elemOps.
func strSearchIntrinsicOps() {
	if elemStrLastIndexOf != elemStrIndexOf+1 || elemStrIncludes != elemStrIndexOf+2 ||
		elemStrStartsWith != elemStrIndexOf+3 || elemStrEndsWith != elemStrIndexOf+4 {
		panic("nativegen: String.prototype search elemOps not in expected order")
	}
}

// moreIntrinsics handles 1-argument calls to String.prototype.{indexOf,
// includes,startsWith,endsWith,search}, RegExp.prototype.test, and
// Array.prototype.join (0/1-element dense arrays) out of line.
// Entry: R9=*funcData, RDX=elemOp, R8=its callOp less callOpStrUnit
// (32 bits), RSI=win, RCX=*regCallCache, RAX=w.
func (g *nativeGen) moreIntrinsics(other, light Label) {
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
	a.OpImm(Cmp, R8, callOpStrSearch-callOpStrUnit, false)
	a.Jcc(CondNE, chkRegExp)
	a.MovRR(R8, RDX)
	a.OpImm(Sub, R8, elemStrIndexOf, false)
	a.LoadU8(RDX, R9, offFDBound)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, other)

	// Require flat ASCII receiver (win[1]) and flat ASCII needle (win[2]).
	a.Load(R9, RSI, 8)
	g.checkTagRef(RDX, R9, RCX, ncStrBits, light)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, light)
	g.refToPtr(RDX, RDX, RCX) // subjPtr
	g.flatASCIICheck(RDX, RCX, light)

	a.Load(R9, RSI, 16)
	g.checkTagRef(RCX, R9, RAX, ncStrBits, light)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, light)
	g.refToPtr(RCX, RCX, RAX) // needlePtr
	g.flatASCIICheck(RCX, RAX, light)

	doSearch := a.NewLabel()
	a.OpImm(Cmp, R8, elemStrStartsWith-elemStrIndexOf, false)
	a.Jcc(CondB, doSearch)

	// startsWith (R8==3) / endsWith (R8==4).
	a.LoadU32(R9, RCX, offStrLength)  // nLen
	a.LoadU32(RSI, RDX, offStrLength) // sLen
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, retTrue)
	a.Op(Cmp, R9, RSI, true)
	a.Jcc(CondA, retFalse)
	a.OpImm(Cmp, R9, 128, true)
	a.Jcc(CondA, light)
	g.flatASCIIData(RDX, RSI, RAX) // sPtr, sLen
	g.flatASCIIData(RCX, R9, RAX)  // nPtr, nLen
	swCmp := a.NewLabel()
	a.OpImm(Cmp, R8, elemStrStartsWith-elemStrIndexOf, false)
	a.Jcc(CondE, swCmp)
	a.Op(Sub, RSI, R9, true) // sLen - nLen
	a.Op(Add, RDX, RSI, true)
	a.Bind(swCmp)
	a.Op(Xor, RAX, RAX, false) // i = 0
	swLoop := a.NewLabel()
	a.Bind(swLoop)
	a.LoadU8Idx(RSI, RDX, RAX, 0)
	a.LoadU8Idx(R8, RCX, RAX, 0)
	a.Op(Cmp, RSI, R8, false)
	a.Jcc(CondNE, retFalse)
	a.OpImm(Add, RAX, 1, true)
	a.Op(Cmp, RAX, R9, true)
	a.Jcc(CondB, swLoop)
	a.Jmp(retTrue)

	// indexOf (R8==0) / includes (R8==2).
	a.Bind(doSearch)
	a.Store(RDI, scr(sKind), R8)
	a.LoadU32(R9, RCX, offStrLength)  // nLen
	a.LoadU32(RSI, RDX, offStrLength) // sLen
	strNonEmpty := a.NewLabel()
	strFound := a.NewLabel()
	strNotFound := a.NewLabel()
	a.Op(Test, R9, R9, true)
	a.Jcc(CondNE, strNonEmpty)
	a.Op(Xor, RCX, RCX, false)
	a.Jmp(strFound)

	a.Bind(strNonEmpty)
	a.Op(Cmp, R9, RSI, true)
	a.Jcc(CondA, strNotFound)
	// Hand long subjects to Go's SIMD strings.Index rather than scanning byte-by-byte.
	a.OpImm(Cmp, RSI, 128, true)
	a.Jcc(CondA, light)
	g.flatASCIIData(RDX, RSI, RAX) // sPtr, sLen
	g.flatASCIIData(RCX, R9, RAX)  // nPtr, nLen
	a.Op(Sub, RSI, R9, true)       // last = sLen - nLen
	a.Store(RDI, scr(sEnd), RSI)
	a.Store(RDI, scr(sI), R9) // nLen
	a.Op(Xor, R8, R8, false)  // pos = 0
	a.LoadU8(R9, RCX, 0)      // firstByte
	sOuter := a.NewLabel()
	sInner := a.NewLabel()
	sReload := a.NewLabel()
	sNext := a.NewLabel()
	sHit := a.NewLabel()
	a.Bind(sOuter)
	a.CmpMem(R8, RDI, scr(sEnd), true)
	a.Jcc(CondA, strNotFound)
	a.LoadU8Idx(RAX, RDX, R8, 0)
	a.Op(Cmp, RAX, R9, false)
	a.Jcc(CondNE, sNext)
	a.MovImm(RSI, 1)
	a.Bind(sInner)
	a.CmpMem(RSI, RDI, scr(sI), true)
	a.Jcc(CondAE, sHit)
	a.LeaIdx(RAX, R8, RSI, 1, 0)
	a.LoadU8Idx(RAX, RDX, RAX, 0)
	a.LoadU8Idx(R9, RCX, RSI, 0)
	a.Op(Cmp, RAX, R9, false)
	a.Jcc(CondNE, sReload)
	a.OpImm(Add, RSI, 1, true)
	a.Jmp(sInner)
	a.Bind(sReload)
	a.LoadU8(R9, RCX, 0)
	a.Bind(sNext)
	a.OpImm(Add, R8, 1, true)
	a.Jmp(sOuter)
	a.Bind(sHit)
	a.MovRR(RCX, R8)

	a.Bind(strFound)
	a.CmpMemImm8(RDI, scr(sKind), 0)
	a.Jcc(CondNE, retTrue)
	a.Cvtsi2sd(0, RCX, true)
	a.Load(RAX, RBX, 0)
	g.storeB(0)

	a.Bind(strNotFound)
	a.CmpMemImm8(RDI, scr(sKind), 0)
	a.Jcc(CondNE, retFalse)
	a.MovImm(RCX, ^uint64(0))
	a.Cvtsi2sd(0, RCX, true)
	a.Load(RAX, RBX, 0)
	g.storeB(0)

	// ---- 2. RegExp.prototype.test ----
	a.Bind(chkRegExp)
	a.OpImm(Cmp, R8, callOpRegExpTest-callOpStrUnit, false)
	a.Jcc(CondNE, chkZero)
	a.LoadU8(RDX, R9, offFDBound)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, other)
	// win[1] = RegExp Object, win[2] = flat ASCII String.
	a.Load(R9, RSI, 8)
	g.objectFromVal(RDX, RCX, R9, light) // roPtr in RDX
	a.Store(RDI, scr(sV1), RDX)
	a.Load(R9, RSI, 16)
	g.checkTagRef(RCX, R9, RAX, ncStrBits, light) // subjRef in RCX
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, light)
	a.Store(RDI, scr(sV0), RCX) // subjRef (uint32)
	g.refToPtr(RCX, RCX, RAX)   // subjPtr
	g.flatASCIICheck(RCX, RAX, light)

	// Validate intrinsic RegExp, pristine RegExp.prototype, same realm, numeric lastIndex.
	g.regexpClass(RDX, light)
	a.Load(R8, RDI, ncRT)
	a.Load(R8, R8, offRtRealm) // realm
	a.Load(RSI, R8, offRealmInitS)
	a.Op(Test, RSI, RSI, true)
	a.Jcc(CondE, light)
	a.LoadU32(RSI, RSI, offShapeRecordID)
	a.CmpMem(RSI, RDX, offHdrAux32, false)
	a.Jcc(CondNE, light)
	g.checkRegExpProtoPristine(R8, RSI, RAX, R9, light)
	g.loadRegExpData(R9, RDX, RSI, light)
	a.CmpMem(R8, R9, offRdRealm, true)
	a.Jcc(CondNE, light)
	// lastIndex is at ro.Vals[0]; must be a number (< R10).
	a.LoadU32(RSI, RDX, offObjVals)
	a.Op(Test, RSI, RSI, false)
	a.Jcc(CondE, light)
	g.refToPtr(RSI, RSI, RAX)
	a.Load(RSI, RSI, 0) // lastIndex Value bits
	a.Op(Cmp, RSI, R10, true)
	a.Jcc(CondAE, light)

	a.Load(R9, R9, offRdRe)
	a.Load(R9, R9, 0)
	a.Lea(R9, R9, nativeFastOffset) // *regexp.NativeFast
	a.LoadU32(R8, R9, offFastFlags)
	a.TestImm(R8, rxFlagSticky, false)
	a.Jcc(CondNE, light)
	testGlobal := a.NewLabel()
	a.TestImm(R8, rxFlagGlobal, false)
	a.Jcc(CondNE, testGlobal)
	a.StoreImm(RDI, scr(sKind), 0)
	a.StoreImm(RDI, scr(sI), 0)
	a.Jmp(rxRun)

	a.Bind(testGlobal)
	a.StoreImm(RDI, scr(sKind), 1)
	testGINonZero, testGRun := a.NewLabel(), a.NewLabel()
	a.Op(Test, RSI, RSI, true)
	a.Jcc(CondNE, testGINonZero)
	a.StoreImm(RDI, scr(sI), 0)
	a.Jmp(testGRun)
	a.Bind(testGINonZero)
	a.MovQToX(0, RSI)
	a.Cvttsd2si(RSI, 0)
	a.Op(Test, RSI, RSI, true)
	a.Jcc(CondS, light)
	a.Cvtsi2sd(1, RSI, true)
	a.SSEOp(UcomiSD, 0, 1)
	a.Jcc(CondNE, light)
	a.Jcc(CondP, light)
	a.LoadU32(RAX, RCX, offStrLength)
	a.Op(Cmp, RSI, RAX, true)
	a.Jcc(CondA, light)
	a.Store(RDI, scr(sI), RSI)
	// A global RegExp's test is Go's call of the built-in, not its leaf's.
	a.Bind(testGRun)
	g.goCallRoom(testTicks, testFrames, light)
	a.Jmp(rxRun)

	// ---- 3. elemOp == 0: String.prototype.search and Array.prototype.join ----
	a.Bind(chkZero)
	chkJoin := a.NewLabel()
	a.OpImm(Cmp, R8, callOpArrJoin-callOpStrUnit, false)
	a.Jcc(CondE, chkJoin)
	a.OpImm(Cmp, R8, callOpStrSearchRe-callOpStrUnit, false)
	a.Jcc(CondNE, other)
	a.Load(R8, RDI, ncRT)
	a.Load(R8, R8, offRtRealm) // realm

	// String.prototype.search(re).
	a.LoadU8(RDX, R9, offFDBound)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, other)
	g.goCallRoom(searchTicks, searchFrames, light)
	// win[1] = flat ASCII String (subj), win[2] = RegExp Object (ro).
	a.Load(R9, RSI, 8)
	g.checkTagRef(RCX, R9, RAX, ncStrBits, light) // subjRef
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, light)
	a.Store(RDI, scr(sV0), RCX)
	g.refToPtr(RCX, RCX, RAX) // subjPtr
	g.flatASCIICheck(RCX, RAX, light)

	a.Load(R9, RSI, 16)
	g.objectFromVal(RDX, RCX, R9, light) // roPtr in RDX
	a.Store(RDI, scr(sV1), RDX)
	g.regexpClass(RDX, light)

	a.Load(RSI, R8, offRealmInitS)
	a.Op(Test, RSI, RSI, true)
	a.Jcc(CondE, light)
	a.LoadU32(RSI, RSI, offShapeRecordID)
	a.CmpMem(RSI, RDX, offHdrAux32, false)
	a.Jcc(CondNE, light)
	g.checkRegExpProtoPristine(R8, RSI, RAX, R9, light)
	g.loadRegExpData(R9, RDX, RSI, light)
	a.CmpMem(R8, R9, offRdRealm, true)
	a.Jcc(CondNE, light)
	a.LoadU32(RSI, RDX, offObjVals)
	a.Op(Test, RSI, RSI, false)
	a.Jcc(CondE, light)
	g.refToPtr(RSI, RSI, RAX)
	a.Load(RSI, RSI, 0)
	a.Op(Cmp, RSI, R10, true)
	a.Jcc(CondAE, light)

	a.Load(R9, R9, offRdRe)
	a.Load(R9, R9, 0)
	a.Lea(R9, R9, nativeFastOffset)
	a.LoadU32(R8, R9, offFastFlags)
	a.TestImm(R8, rxFlagSticky, false)
	a.Jcc(CondNE, light)
	a.StoreImm(RDI, scr(sKind), 2)
	a.StoreImm(RDI, scr(sI), 0)
	a.Jmp(rxRun)

	// Array.prototype.join(sep) for 0- or 1-element dense arrays.
	a.Bind(chkJoin)
	a.LoadU8(RDX, R9, offFDBound)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, other)
	a.Load(RDX, RDI, ncRT)
	a.CmpMemImm8(RDX, offRtJoining+8, 0)
	a.Jcc(CondNE, light)
	a.Load(R9, RSI, 8)
	g.objectFromVal(RDX, RCX, R9, light) // arrPtr in RDX
	a.LoadU8(R8, RDX, offHdrKind)
	a.OpImm(Cmp, R8, int32(ClassArray), false)
	a.Jcc(CondNE, light)
	a.LoadU16(R8, RDX, offHdrAux16)
	a.TestImm(R8, int32(objHasSparseElements), false)
	a.Jcc(CondNE, light)
	// Require sep (win[2]) to be String or Undefined (no ToString side effects).
	sepOK := a.NewLabel()
	a.Load(R9, RSI, 16)
	a.CmpMem(R9, RDI, ncUndef, true)
	a.Jcc(CondE, sepOK)
	g.checkTagRef(RCX, R9, RAX, ncStrBits, light)
	a.Bind(sepOK)
	// The call's tick in Go and one for each element it reads
	// (arrayLike.get), spent at the answer.
	join0, joinEmpty1 := a.NewLabel(), a.NewLabel()
	a.TestImm(R8, int32(objHasExt), false)
	a.Jcc(CondE, join0)
	a.LoadU32(RCX, RDX, offArrLen) // len(elems)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, join0)
	a.OpImm(Cmp, RCX, 1, false)
	a.Jcc(CondNE, light)
	a.LoadU32(RDX, RDX, offArrElems)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, light)
	g.refToPtr(RDX, RDX, RCX)
	a.Load(R9, RDX, 0) // elems[0]
	joinNotStr := a.NewLabel()
	g.checkTagRef(R8, R9, RCX, ncStrBits, joinNotStr)
	g.goCallSpend(joinTicks+1, joinFrames, light)
	a.Load(RAX, RBX, 0)
	g.storeRegB(R9)
	a.Bind(joinNotStr)
	a.CmpMem(R9, RDI, ncUndef, true)
	a.Jcc(CondE, joinEmpty1)
	a.CmpMem(R9, RDI, ncNull, true)
	a.Jcc(CondNE, light)
	a.Bind(joinEmpty1)
	g.goCallSpend(joinTicks+1, joinFrames, light)
	a.Jmp(retEmptyStr)
	a.Bind(join0)
	g.goCallSpend(joinTicks, joinFrames, light)

	a.Bind(retEmptyStr)
	a.Load(R9, RDI, ncEmptyStrVal)
	a.Load(RAX, RBX, 0)
	g.storeRegB(R9)

	a.Bind(retTrue)
	a.Load(RAX, RBX, 0)
	a.Load(R9, RDI, ncTrue)
	g.storeRegB(R9)

	a.Bind(retFalse)
	a.Load(RAX, RBX, 0)
	a.Load(R9, RDI, ncFalse)
	g.storeRegB(R9)

	// Shared ASCII RegExp match & commit for RegExp.prototype.test and String.prototype.search.
	a.Bind(rxRun)
	g.regexpMatchASCII(light)
}

// The ticks and frames of the calls in Go the intrinsics answer that take
// them: String.prototype.search's call of the built-in (regNative), its
// call of RegExp.prototype[Symbol.search] (callObject) and that one's of
// exec (execMatch), a tick and a frame each; Array.prototype.join's call,
// a tick and a frame, and a tick for each element it reads (arrayLike.get);
// a global RegExp's test, which is no leaf's (regexpLeaf), its call's tick
// and frame. The startsWith, endsWith, indexOf, includes and other test
// the intrinsics answer, and a literal's test, Go answers without a frame
// or a tick (pureElemOp, leafChecks, regexpLitMethod).
const (
	searchTicks, searchFrames = 3, 3
	joinTicks, joinFrames     = 1, 1
	testTicks, testFrames     = 1, 1
)

// goCallRoom goes to fail unless the runtime's interrupt counter is past
// ticks and frames more frames are within its limit: the call in Go takes
// that many ticks, any of which may make the check, and frames, which meet
// the limit's error, so that the intrinsic answers only where Go's call
// would have made neither, and leaves the counter where Go leaves it
// (goCallSpent). It writes RDX and RCX.
func (g *nativeGen) goCallRoom(ticks, frames int32, fail Label) {
	a := g.a
	a.Load(RDX, RDI, ncRT)
	a.CmpMemImm8(RDX, offRtInterrupt, int8(ticks))
	a.Jcc(CondLE, fail)
	a.Load(RCX, RDX, offRtFrameDepth)
	a.OpImm(Add, RCX, frames, true)
	a.CmpMem(RCX, RDX, offRtMaxFrames, true)
	a.Jcc(CondG, fail)
}

// goCallSpent spends the ticks of the call in Go the intrinsic answered,
// its room found (goCallRoom). It writes RDX and RCX.
func (g *nativeGen) goCallSpent(ticks int32) {
	a := g.a
	a.Load(RDX, RDI, ncRT)
	a.Load(RCX, RDX, offRtInterrupt)
	a.OpImm(Sub, RCX, ticks, true)
	a.Store(RDX, offRtInterrupt, RCX)
}

// goCallSpend is goCallRoom and goCallSpent at once, for an intrinsic
// that answers once it has looked.
func (g *nativeGen) goCallSpend(ticks, frames int32, fail Label) {
	g.goCallRoom(ticks, frames, fail)
	g.goCallSpent(ticks)
}

// regexpClass goes to fail where obj, an object pointer, is not a RegExp.
// It writes RSI.
func (g *nativeGen) regexpClass(obj Reg, fail Label) {
	a := g.a
	a.LoadU8(RSI, obj, offHdrKind)
	a.OpImm(Cmp, RSI, int32(ClassRegExp), false)
	a.Jcc(CondNE, fail)
}

// regexpMatchASCII runs an ASCII NativeFast match for RegExp.prototype.test,
// String.prototype.search, or RLit (/pattern/.test(s)).
// Inputs: R9=*regexp.NativeFast, sV0=subjRef (uint32 String Ref, flat ASCII),
// sV1=roPtr (cage pointer to RegExp Object, needed when sKind==1),
// sI=start (0<=start<=subjLen), sKind=0 (test non-global/RLit), 1 (test global), 2 (search).
func (g *nativeGen) regexpMatchASCII(fail Label) {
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

	a.LoadU8(RAX, R9, offFastKind)
	a.OpImm(Cmp, RAX, rxKindLitNonASCII, false)
	a.Jcc(CondE, rxMiss)

	// ---- NativeKindLitASCII ----
	a.OpImm(Cmp, RAX, rxKindLitASCII, false)
	a.Jcc(CondNE, chkClass)
	a.Load(RCX, R9, offFastLitLen)
	litNonEmpty := a.NewLabel()
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondNE, litNonEmpty)
	a.Load(R8, RDI, scr(sI))
	a.Store(RDI, scr(sEnd), R8)
	a.Jmp(rxHit)

	a.Bind(litNonEmpty)
	a.Load(RDX, RDI, scr(sV0)) // subjRef
	g.refToPtr(RDX, RDX, RAX)
	g.flatASCIIData(RDX, RSI, RAX) // sPtr in RDX, sLen in RSI
	a.Load(R8, RDI, scr(sI))       // pos = start
	a.MovRR(RAX, R8)
	a.Op(Add, RAX, RCX, true) // pos + litLen
	a.Op(Cmp, RAX, RSI, true)
	a.Jcc(CondA, rxMiss)
	// Hand long subjects to Go's SIMD scanner.
	a.MovRR(RAX, RSI)
	a.Op(Sub, RAX, R8, true)
	a.OpImm(Cmp, RAX, 128, true)
	a.Jcc(CondA, fail)
	a.Op(Sub, RSI, RCX, true) // last = sLen - litLen
	a.Store(RDI, scr(sEnd), RSI)
	a.Store(RDI, scr(sE), RCX) // litLen
	a.Load(RCX, R9, offFastLitPtr)
	a.LoadU8(R9, RCX, 0) // firstByte
	lOuter := a.NewLabel()
	lInner := a.NewLabel()
	lReload := a.NewLabel()
	lNext := a.NewLabel()
	lHit := a.NewLabel()
	a.Bind(lOuter)
	a.CmpMem(R8, RDI, scr(sEnd), true)
	a.Jcc(CondA, rxMiss)
	a.LoadU8Idx(RAX, RDX, R8, 0)
	a.Op(Cmp, RAX, R9, false)
	a.Jcc(CondNE, lNext)
	a.MovImm(RSI, 1)
	a.Bind(lInner)
	a.CmpMem(RSI, RDI, scr(sE), true)
	a.Jcc(CondAE, lHit)
	a.LeaIdx(RAX, R8, RSI, 1, 0)
	a.LoadU8Idx(RAX, RDX, RAX, 0)
	a.LoadU8Idx(R9, RCX, RSI, 0)
	a.Op(Cmp, RAX, R9, false)
	a.Jcc(CondNE, lReload)
	a.OpImm(Add, RSI, 1, true)
	a.Jmp(lInner)
	a.Bind(lReload)
	a.LoadU8(R9, RCX, 0)
	a.Bind(lNext)
	a.OpImm(Add, R8, 1, true)
	a.Jmp(lOuter)
	a.Bind(lHit)
	a.Store(RDI, scr(sI), R8)
	a.AddMem(R8, RDI, scr(sE))
	a.Store(RDI, scr(sEnd), R8)
	a.Jmp(rxHit)

	// ---- NativeKindClassASCII ----
	a.Bind(chkClass)
	a.OpImm(Cmp, RAX, rxKindClassASCII, false)
	a.Jcc(CondNE, chkFold)
	a.Load(RDX, RDI, scr(sV0))
	g.refToPtr(RDX, RDX, RAX)
	g.flatASCIIData(RDX, RSI, RAX) // sPtr in RDX, sLen in RSI
	a.Load(R8, RDI, scr(sI))
	a.MovRR(RAX, RSI)
	a.Op(Sub, RAX, R8, true)
	a.OpImm(Cmp, RAX, 128, true)
	a.Jcc(CondA, fail)
	a.Load(RCX, R9, offFastClsBits)
	a.Load(R9, R9, offFastClsBits+8)
	cLoop := a.NewLabel()
	cHi := a.NewLabel()
	cNext := a.NewLabel()
	cHit := a.NewLabel()
	a.Bind(cLoop)
	a.Op(Cmp, R8, RSI, true)
	a.Jcc(CondAE, rxMiss)
	a.LoadU8Idx(RAX, RDX, R8, 0)
	a.OpImm(Cmp, RAX, 64, false)
	a.Jcc(CondAE, cHi)
	a.Bt(RCX, RAX)
	a.Jcc(CondB, cHit)
	a.Jmp(cNext)
	a.Bind(cHi)
	a.Bt(R9, RAX)
	a.Jcc(CondB, cHit)
	a.Bind(cNext)
	a.OpImm(Add, R8, 1, true)
	a.Jmp(cLoop)
	a.Bind(cHit)
	a.Store(RDI, scr(sI), R8)
	a.OpImm(Add, R8, 1, true)
	a.Store(RDI, scr(sEnd), R8)
	a.Jmp(rxHit)

	// ---- NativeKindFoldASCII ----
	a.Bind(chkFold)
	a.OpImm(Cmp, RAX, rxKindFoldASCII, false)
	a.Jcc(CondNE, chkCode)
	a.Load(RCX, R9, offFastLitLen)
	a.Load(RDX, RDI, scr(sV0))
	g.refToPtr(RDX, RDX, RAX)
	g.flatASCIIData(RDX, RSI, RAX) // sPtr in RDX, sLen in RSI
	a.Load(R8, RDI, scr(sI))
	a.MovRR(RAX, R8)
	a.Op(Add, RAX, RCX, true)
	a.Op(Cmp, RAX, RSI, true)
	a.Jcc(CondA, rxMiss)
	// Hand long case-insensitive scans to Go's AVX2 pair scanner.
	a.MovRR(RAX, RSI)
	a.Op(Sub, RAX, R8, true)
	a.OpImm(Cmp, RAX, 64, true)
	a.Jcc(CondA, fail)
	a.Op(Sub, RSI, RCX, true) // last = sLen - litLen
	a.Store(RDI, scr(sEnd), RSI)
	a.Store(RDI, scr(sE), RCX) // litLen
	a.Load(RCX, R9, offFastLitPtr)
	fOuter := a.NewLabel()
	fInner := a.NewLabel()
	fNextK := a.NewLabel()
	fNextPos := a.NewLabel()
	fHit := a.NewLabel()
	a.Bind(fOuter)
	a.CmpMem(R8, RDI, scr(sEnd), true)
	a.Jcc(CondA, rxMiss)
	a.Op(Xor, RSI, RSI, false)
	a.Bind(fInner)
	a.CmpMem(RSI, RDI, scr(sE), true)
	a.Jcc(CondAE, fHit)
	a.LeaIdx(RAX, R8, RSI, 1, 0)
	a.LoadU8Idx(RAX, RDX, RAX, 0) // c
	a.LoadU8Idx(R9, RCX, RSI, 0)  // l (lowercase)
	a.Op(Cmp, RAX, R9, false)
	a.Jcc(CondE, fNextK)
	a.OpImm(Add, RAX, 32, false)
	a.Op(Cmp, RAX, R9, false)
	a.Jcc(CondNE, fNextPos)
	a.OpImm(Sub, R9, 'a', false)
	a.OpImm(Cmp, R9, 'z'-'a', false)
	a.Jcc(CondA, fNextPos)
	a.Bind(fNextK)
	a.OpImm(Add, RSI, 1, true)
	a.Jmp(fInner)
	a.Bind(fNextPos)
	a.OpImm(Add, R8, 1, true)
	a.Jmp(fOuter)
	a.Bind(fHit)
	a.Store(RDI, scr(sI), R8)
	a.AddMem(R8, RDI, scr(sE))
	a.Store(RDI, scr(sEnd), R8)
	a.Jmp(rxHit)

	// ---- NativeKindCode: fast anchored-start and required-literal miss ----
	a.Bind(chkCode)
	chkReqLit := a.NewLabel()
	a.LoadU8(RAX, R9, offFastAnchored)
	a.OpImm(Cmp, RAX, 2, false)
	a.Jcc(CondNE, chkReqLit)
	a.CmpMemImm8(RDI, scr(sI), 0)
	a.Jcc(CondNE, chkReqLit)
	a.Load(RDX, RDI, scr(sV0))
	g.refToPtr(RDX, RDX, RAX)
	g.flatASCIIData(RDX, RSI, RAX)
	a.Op(Test, RSI, RSI, false)
	a.Jcc(CondE, rxMiss)
	a.LoadU8(RAX, RDX, 0)
	anchHi := a.NewLabel()
	a.OpImm(Cmp, RAX, 64, false)
	a.Jcc(CondAE, anchHi)
	a.Load(RCX, R9, offFastClsBits)
	a.Bt(RCX, RAX)
	a.Jcc(CondAE, rxMiss)
	a.Jmp(chkReqLit)
	a.Bind(anchHi)
	a.Load(RCX, R9, offFastClsBits+8)
	a.Bt(RCX, RAX)
	a.Jcc(CondAE, rxMiss)

	a.Bind(chkReqLit)
	a.LoadU8(RAX, R9, offFastHasReq)
	a.OpImm(Cmp, RAX, 2, false)
	a.Jcc(CondE, rxMiss) // non-ASCII required literal can never match ASCII subject
	a.OpImm(Cmp, RAX, 1, false)
	a.Jcc(CondNE, fail)
	a.Load(RDX, RDI, scr(sV0))
	g.refToPtr(RDX, RDX, RAX)
	g.flatASCIIData(RDX, RSI, RAX) // sPtr in RDX, sLen in RSI
	a.Load(R8, RDI, scr(sI))       // start
	a.LoadU32(RAX, R9, offFastReqMin)
	a.Op(Add, R8, RAX, true) // from = start + reqMinOff (non-negative)
	a.Load(RCX, R9, offFastReqLen)
	a.MovRR(RAX, R8)
	a.Op(Add, RAX, RCX, true) // from + reqLen
	a.Op(Cmp, RAX, RSI, true)
	a.Jcc(CondA, rxMiss)
	a.MovRR(RAX, RSI)
	a.Op(Sub, RAX, R8, true)
	a.OpImm(Cmp, RAX, 128, true)
	a.Jcc(CondA, fail)
	a.Op(Sub, RSI, RCX, true) // last = sLen - reqLen
	a.Store(RDI, scr(sEnd), RSI)
	a.Store(RDI, scr(sE), RCX) // reqLen
	a.Load(RCX, R9, offFastReqPtr)
	a.LoadU8(R9, RCX, 0) // firstByte
	rOuter := a.NewLabel()
	rInner := a.NewLabel()
	rReload := a.NewLabel()
	rNext := a.NewLabel()
	a.Bind(rOuter)
	a.CmpMem(R8, RDI, scr(sEnd), true)
	a.Jcc(CondA, rxMiss)
	a.LoadU8Idx(RAX, RDX, R8, 0)
	a.Op(Cmp, RAX, R9, false)
	a.Jcc(CondNE, rNext)
	a.MovImm(RSI, 1)
	a.Bind(rInner)
	a.CmpMem(RSI, RDI, scr(sE), true)
	a.Jcc(CondAE, fail) // required literal present -> let matcher run
	a.LeaIdx(RAX, R8, RSI, 1, 0)
	a.LoadU8Idx(RAX, RDX, RAX, 0)
	a.LoadU8Idx(R9, RCX, RSI, 0)
	a.Op(Cmp, RAX, R9, false)
	a.Jcc(CondNE, rReload)
	a.OpImm(Add, RSI, 1, true)
	a.Jmp(rInner)
	a.Bind(rReload)
	a.LoadU8(R9, RCX, 0)
	a.Bind(rNext)
	a.OpImm(Add, R8, 1, true)
	a.Jmp(rOuter)

	// ---- Hit: commit legacyRegExp, update lastIndex if global, return ----
	a.Bind(rxHit)
	a.Load(RDX, RDI, ncRT)
	a.Load(RDX, RDX, offRtRealm) // realm
	a.LoadU8(RCX, RDX, offRealmLegWh)
	a.OpImm(Xor, RCX, 1, false)
	a.LeaIdx(RSI, RCX, RCX, 2, 0) // target * 3
	a.ShiftImm(Shl, RSI, 3, true) // target * 24
	a.LeaIdx(RSI, RDX, RSI, 1, offRealmLegBuf)
	// Require cap(bufs[target]) >= 2 before mutating any state.
	a.CmpMemImm8(RSI, 16, 2)
	a.Jcc(CondB, fail)
	a.Load(R8, RSI, 0) // SliceData(bufs[target])
	a.Load(R9, RDI, scr(sI))
	a.Store(R8, 0, R9)
	a.Load(R9, RDI, scr(sEnd))
	a.Store(R8, 8, R9)
	a.StoreImm(RSI, 8, 2) // len(bufs[target]) = 2
	a.Store8(RDX, offRealmLegWh, RCX)
	a.StoreImm(RDX, offRealmLegN, 2)
	a.Op(Xor, R8, R8, false)
	a.Store8(RDX, offRealmLegInv, R8)
	// legacyRegExp.input and .subject are 32-bit String Refs (no Go write barrier).
	a.Load(RCX, RDI, scr(sV0))
	a.Store32(RDX, offRealmLegIn, RCX)
	a.Store32(RDX, offRealmLegSub, RCX)

	hitSearch := a.NewLabel()
	hitGlobal := a.NewLabel()
	a.CmpMemImm8(RDI, scr(sKind), 1)
	a.Jcc(CondE, hitGlobal)
	a.Jcc(CondA, hitSearch)
	a.Load(RAX, RBX, 0)
	a.Load(R9, RDI, ncTrue)
	g.storeRegB(R9)

	a.Bind(hitGlobal)
	g.goCallSpent(testTicks)
	a.Load(RDX, RDI, scr(sV1)) // roPtr
	a.LoadU32(RDX, RDX, offObjVals)
	g.refToPtr(RDX, RDX, RCX)
	a.Load(RCX, RDI, scr(sEnd))
	a.Cvtsi2sd(0, RCX, true)
	a.StoreSD(RDX, 0, 0)
	a.Load(RAX, RBX, 0)
	a.Load(R9, RDI, ncTrue)
	g.storeRegB(R9)

	a.Bind(hitSearch)
	g.goCallSpent(searchTicks)
	a.Load(RCX, RDI, scr(sI))
	a.Cvtsi2sd(0, RCX, true)
	a.Load(RAX, RBX, 0)
	g.storeB(0)

	// ---- Miss: reset lastIndex if global, return False or -1 ----
	a.Bind(rxMiss)
	missSearch := a.NewLabel()
	missGlobal := a.NewLabel()
	a.CmpMemImm8(RDI, scr(sKind), 1)
	a.Jcc(CondE, missGlobal)
	a.Jcc(CondA, missSearch)
	a.Load(RAX, RBX, 0)
	a.Load(R9, RDI, ncFalse)
	g.storeRegB(R9)

	a.Bind(missGlobal)
	g.goCallSpent(testTicks)
	a.Load(RDX, RDI, scr(sV1)) // roPtr
	a.LoadU32(RDX, RDX, offObjVals)
	g.refToPtr(RDX, RDX, RCX)
	a.StoreImm(RDX, 0, 0)
	a.Load(RAX, RBX, 0)
	a.Load(R9, RDI, ncFalse)
	g.storeRegB(R9)

	a.Bind(missSearch)
	g.goCallSpent(searchTicks)
	a.MovImm(RCX, ^uint64(0))
	a.Cvtsi2sd(0, RCX, true)
	a.Load(RAX, RBX, 0)
	g.storeB(0)
}

// regexpLitTest is RLit's out-of-line fast path for /pattern/.test(s):
// skips allocating or borrowing a RegExp object when RegExp.prototype is
// pristine, the literal's compiled pattern is cached in Runtime.regexpLits,
// and the argument is a flat ASCII string.
func (g *nativeGen) regexpLitTest() {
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
	a.MovRR(RDX, RAX)
	a.ShiftImm(Shr, RDX, 8, true)
	a.OpImm(And, RDX, rLitTest|rLitCall, false)
	a.OpImm(Cmp, RDX, rLitTest|rLitCall, false)
	a.Jcc(CondNE, g.exit)

	// Require pristine RegExp.prototype at its initial shape (so both
	// RegExp.prototype.test and RegExp.prototype.exec are the built-ins).
	a.Load(R8, RDI, ncRT)
	a.Load(R9, R8, offRtRealm) // realm
	g.checkRegExpProtoPristine(R9, RDX, RCX, RSI, g.exit)

	// Argument regs[A+2] (8-byte Value at A*8 + 16) must be a flat ASCII string.
	g.decA(RDX)
	a.LoadIdx(R9, R12, RDX, 1, 16)
	g.checkTagRef(RCX, R9, RSI, ncStrBits, g.exit)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, g.exit)
	a.Store(RDI, scr(sV0), RCX) // subjRef (uint32)
	g.refToPtr(RCX, RCX, RSI)   // subjPtr
	g.flatASCIICheck(RCX, RSI, g.exit)

	// Resolve c = &regConsts(cl.fn, rc)[w.C()].
	a.Load(RSI, RDI, ncRC)
	a.Load(RSI, RSI, offRCRC)
	a.Load(RSI, RSI, offBCRCConsts) // rc.Constants.ptr
	haveConsts := a.NewLabel()
	a.Op(Test, RSI, RSI, true)
	a.Jcc(CondNE, haveConsts)
	a.Load(RSI, RDI, ncCl)
	a.Load(RSI, RSI, offClFn)
	a.Load(RSI, RSI, offFnConsts) // fn.Constants.ptr
	a.Bind(haveConsts)
	a.MovRR(RDX, RAX)
	a.ShiftImm(Shr, RDX, 48, true) // w.C()
	a.ImulImm(RDX, RDX, sizeConst, true)
	a.Op(Add, RSI, RDX, true) // c = &consts[kc]

	// Look up r.regexpLits[(uintptr(c) >> 5) & (regexpLitCount - 1)].
	a.MovRR(RDX, RSI)
	a.ShiftImm(Shr, RDX, 5, true)
	a.OpImm(And, RDX, regexpLitCount-1, false)
	a.ImulImm(RDX, RDX, sizeRegLit, true)
	a.LeaIdx(RDX, R8, RDX, 1, offRtRegExpLits)
	a.CmpMem(RSI, RDX, offRegLitC, true)
	a.Jcc(CondNE, g.exit)
	a.Load(R9, RDX, offRegLitRe)
	a.Load(R9, R9, 0)
	a.Lea(R9, R9, nativeFastOffset) // *regexp.NativeFast
	a.LoadU32(RDX, R9, offFastFlags)
	a.TestImm(RDX, rxFlagSticky, false)
	a.Jcc(CondNE, g.exit)

	a.StoreImm(RDI, scr(sKind), 0)
	a.StoreImm(RDI, scr(sI), 0)
	g.regexpMatchASCII(g.exit)
}

// strIntrinsicOps checks that at's, charAt's, charCodeAt's and
// codePointAt's elemOps are in a row, in that order, as strIntrinsic
// tells them apart.
func strIntrinsicOps() {
	if elemStrCharAt != elemStrAt+1 || elemStrCharCodeAt != elemStrAt+2 || elemStrCodePointAt != elemStrAt+3 {
		panic("nativegen: String.prototype's at, charAt, charCodeAt and codePointAt not in a row")
	}
}

// charCodeUnit is charCodeAt's kernel: the code unit of the flat string
// in the scratch's sV0 (cage pointer) at the position the number in X0 gives,
// NaN as 0, truncated, stored by store as a number, or NaN past the string's
// length; what strUnit does not find goes to miss, before anything is written.
func (g *nativeGen) charCodeUnit(miss Label, store func(XReg)) {
	a := g.a
	nan, have, idx := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.SSEOp(UcomiSD, 0, 0)
	a.Jcc(CondNP, idx)
	a.SSEOp(XorPD, 0, 0)
	a.Bind(idx)
	a.Cvttsd2si(RCX, 0)
	a.Load(RSI, RDI, scr(sV0))
	a.LoadU32(RDX, RSI, offStrLength)
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondAE, nan)
	g.strUnit(false, miss, have)

	a.Bind(have)
	a.Cvtsi2sd(0, RCX, true)
	store(0)
	a.Bind(nan)
	a.LoadSD(0, RDI, ncNaN)
	store(0)
}

// strUnitCall is the kernel of codePointAt, at or charAt, by op, as the
// built-in answers it: the position the number in X0 gives, NaN as 0,
// truncated -- for at, one below zero counted from the end -- of the
// flat string in the scratch's sV0 (cage pointer); at it codePointAt's code
// point, a surrogate pair's where one starts there, and at's and charAt's
// string of the code unit, the runtime's own of a character below 256
// (unitString's); past the string undefined, or charAt's empty string.
// Stored to register B. What strUnit does not find, a code unit of 256 or
// more for a string or one whose string the runtime has not made yet, go to
// miss, before anything is written.
func (g *nativeGen) strUnitCall(op int32, miss Label) {
	a := g.a
	out, have, idx := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.SSEOp(UcomiSD, 0, 0)
	a.Jcc(CondNP, idx)
	a.SSEOp(XorPD, 0, 0)
	a.Bind(idx)
	a.Cvttsd2si(RCX, 0)
	a.Load(RSI, RDI, scr(sV0))
	a.LoadU32(RDX, RSI, offStrLength)
	if op == elemStrAt {
		// A position below zero is the length's past it; one of no int64
		// is 2^63's bits, below zero, past it as well.
		pos := a.NewLabel()
		a.Op(Test, RCX, RCX, true)
		a.Jcc(CondNS, pos)
		a.Op(Add, RCX, RDX, true)
		a.Bind(pos)
	}
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondAE, out)
	if op == elemStrCodePointAt {
		a.Store(RDI, scr(sEnd), RDX)
	}
	g.strUnit(op == elemStrCodePointAt, miss, have)

	a.Bind(have)
	if op == elemStrCodePointAt {
		a.Cvtsi2sd(0, RCX, true)
		g.storeB(0)
		a.Bind(out)
		a.Load(R9, RDI, ncUndef)
		g.storeRegB(R9)
		return
	}
	// The 1-char string Ref of the code unit in RCX, from Runtime.charStrings /
	// Runtime.latin1Strings (*[128]String, 4-byte Refs).
	latin1, table := a.NewLabel(), a.NewLabel()
	a.Load(RDX, RDI, ncRT)
	a.OpImm(Cmp, RCX, 128, false)
	a.Jcc(CondAE, latin1)
	a.Load(RDX, RDX, rtRel(off("Runtime.charStrings")))
	a.Jmp(table)
	a.Bind(latin1)
	a.OpImm(Cmp, RCX, 256, false)
	a.Jcc(CondAE, miss)
	a.Load(RDX, RDX, rtRel(off("Runtime.latin1Strings")))
	a.OpImm(Sub, RCX, 128, false)
	a.Bind(table)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, miss)
	a.LeaIdx(RDX, RDX, RCX, 4, 0)
	a.LoadU32(R8, RDX, 0)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, miss)
	a.Load(R9, RDI, ncStrBits)
	a.Op(Or, R9, R8, true)
	g.storeRegB(R9)

	a.Bind(out)
	if op == elemStrCharAt {
		a.Load(R9, RDI, ncEmptyStrVal)
		g.storeRegB(R9)
		return
	}
	a.Load(R9, RDI, ncUndef)
	g.storeRegB(R9)
}

// appendStr emits RAppend (R[A] = R[A] + R[B], X == 0) on the engine heap:
// bump-allocates a flat ASCII string when both operands are FlatASCIIString
// with combined length <= appendMax (64B), or a 24-byte ConsStringObj for
// longer ASCII strings and ropes without leaving native code.
func (g *nativeGen) appendStr() {
	a := g.a
	consPath, doneEmptyB := a.NewLabel(), a.NewLabel()
	// Reject RAppendPrefix (X != 0) and metered runtimes.
	a.MovRR32(RDX, RAX)
	a.OpImm(And, RDX, 0xff00, false)
	a.Jcc(CondNE, g.exit)
	a.Load(R9, RDI, ncRT)
	a.Load(R9, R9, offRtMeter)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondNE, g.exit)

	// Validate R[A] is a non-null TagString -> refA in sV0, ptrA in RSI.
	g.decA(RDX)
	a.LoadIdx(R9, R12, RDX, 1, 0)
	g.checkTagRef(R8, R9, RCX, ncStrBits, g.exit)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, g.exit)
	a.Store(RDI, scr(sV0), R8)
	g.refToPtr(RSI, R8, RCX)

	// Validate R[B] is a non-null TagString -> refB in sV1, ptrB in RDX.
	g.decB(RDX)
	a.LoadIdx(R9, R12, RDX, 1, 0)
	g.checkTagRef(R8, R9, RCX, ncStrBits, g.exit)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, g.exit)
	a.Store(RDI, scr(sV1), R8)
	g.refToPtr(RDX, R8, RCX)

	// Fast empty checks: R[B] == "" is a no-op; R[A] == "" stores R[B].
	a.LoadU32(R8, RDX, offStrLength) // lenB
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, doneEmptyB)
	a.LoadU32(RCX, RSI, offStrLength) // lenA
	a.Op(Test, RCX, RCX, false)
	notEmptyA := a.NewLabel()
	a.Jcc(CondNE, notEmptyA)
	g.storeRegA(R9)

	a.Bind(notEmptyA)
	// Require both strings to have StrFlagASCII (no surrogate join, Length == ByteLen).
	a.LoadU16(R9, RSI, offHdrAux16)
	a.OpImm(And, R9, int32(strFlagASCII), false)
	a.Jcc(CondE, g.exit)
	a.LoadU16(R9, RDX, offHdrAux16)
	a.OpImm(And, R9, int32(strFlagASCII), false)
	a.Jcc(CondE, g.exit)

	// totalLen = lenA + lenB <= appendLimit.
	a.LeaIdx(R9, RCX, R8, 1, 0) // totalLen in R9
	a.MovImm(RAX, appendLimit)
	a.Op(Cmp, R9, RAX, true)
	a.Jcc(CondA, g.exit)

	// If totalLen <= appendMax and both are KindFlatASCIIString, bump-alloc a flat ASCII string.
	a.OpImm(Cmp, R9, int32(appendMax), true)
	a.Jcc(CondA, consPath)
	a.LoadU8(RAX, RSI, offHdrKind)
	a.OpImm(Cmp, RAX, int32(heapKindFlatASCII), false)
	a.Jcc(CondNE, consPath)
	a.LoadU8(RAX, RDX, offHdrKind)
	a.OpImm(Cmp, RAX, int32(heapKindFlatASCII), false)
	a.Jcc(CondNE, consPath)

	// allocSize = alignUp(heapStringHdrSize + totalLen, 8) in RAX.
	a.Lea(RAX, R9, heapStringHdrSize+7)
	a.OpImm(And, RAX, ^7, true)
	a.Store(RDI, scr(sI), RCX)   // lenA
	a.Store(RDI, scr(sEnd), R8)  // lenB
	a.Store(RDI, scr(sV0), RSI)  // ptrA
	a.Store(RDI, scr(sV1), RDX)  // ptrB
	a.Store(RDI, scr(sKind), R9) // totalLen
	a.Load(RDX, RDI, ncHeapCursor)
	a.Load(RCX, RDX, 0) // cur
	a.Load(R8, RDI, ncHeapLimit)
	a.Load(R8, R8, 0) // lim
	a.Op(Sub, R8, RCX, true)
	a.Op(Cmp, R8, RAX, true)
	a.Jcc(CondB, g.exit)
	a.LeaIdx(R8, RCX, RAX, 1, 0)
	a.Store(RDX, 0, R8)
	// Zero the last 8-byte word for clean alignment padding.
	a.Op(Xor, RDX, RDX, false)
	a.Store(R8, -8, RDX)
	// Write FlatASCIIString header: Kind, ColorYoung|FlagLogged, StrFlagASCII, Aux32=0, Length=ByteLen=totalLen.
	hdr0 := uint64(heapKindFlatASCII) | uint64(heapColorYoung|heapFlagLogged)<<8 | uint64(strFlagASCII)<<16
	a.MovImm(RAX, hdr0)
	a.Store(RCX, 0, RAX)
	a.MovRR(RAX, R9)
	a.ShiftImm(Shl, RAX, 32, true)
	a.Op(Or, RAX, R9, true)
	a.Store(RCX, 8, RAX)
	// Copy ptrA's bytes then ptrB's bytes into cur + heapStringHdrSize.
	a.Store(RDI, scr(sE), RCX) // save cur
	a.OpImm(Add, RCX, heapStringHdrSize, true)
	a.Load(RSI, RDI, scr(sV0))
	a.OpImm(Add, RSI, heapStringHdrSize, true)
	a.Load(R8, RDI, scr(sI)) // lenA (> 0)
	copyA := a.NewLabel()
	a.Bind(copyA)
	a.LoadU8(RAX, RSI, 0)
	a.Store8(RCX, 0, RAX)
	a.OpImm(Add, RSI, 1, true)
	a.OpImm(Add, RCX, 1, true)
	a.OpImm(Sub, R8, 1, true)
	a.Jcc(CondNE, copyA)
	a.Load(RSI, RDI, scr(sV1))
	a.OpImm(Add, RSI, heapStringHdrSize, true)
	a.Load(R8, RDI, scr(sEnd)) // lenB (> 0)
	copyB := a.NewLabel()
	a.Bind(copyB)
	a.LoadU8(RAX, RSI, 0)
	a.Store8(RCX, 0, RAX)
	a.OpImm(Add, RSI, 1, true)
	a.OpImm(Add, RCX, 1, true)
	a.OpImm(Sub, R8, 1, true)
	a.Jcc(CondNE, copyB)
	// Tag new Ref = (cur - cageBase) >> 3 and store in R[A].
	a.Load(RCX, RDI, scr(sE))
	a.Load(RDX, RDI, ncCageBase)
	a.Op(Sub, RCX, RDX, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.Load(R9, RDI, ncStrBits)
	a.Op(Or, R9, RCX, true)
	a.Load(RAX, RBX, 0)
	g.storeRegA(R9)

	// Bump-allocate a 24-byte ConsStringObj for longer ASCII strings or ropes.
	a.Bind(consPath)
	a.Load(RDX, RDI, ncHeapCursor)
	a.Load(RCX, RDX, 0) // cur
	a.Load(R8, RDI, ncHeapLimit)
	a.Load(R8, R8, 0) // lim
	a.Op(Sub, R8, RCX, true)
	a.OpImm(Cmp, R8, heap.ConsStringSize, true)
	a.Jcc(CondB, g.exit)
	a.Lea(R8, RCX, heap.ConsStringSize)
	a.Store(RDX, 0, R8)
	consHdr0 := uint64(heapKindConsString) | uint64(heapColorYoung|heapFlagLogged)<<8 | uint64(strFlagASCII)<<16
	a.MovImm(RAX, consHdr0)
	a.Store(RCX, 0, RAX)
	a.MovRR(RAX, R9)
	a.ShiftImm(Shl, RAX, 32, true)
	a.Op(Or, RAX, R9, true)
	a.Store(RCX, 8, RAX)
	a.Load(R8, RDI, scr(sV0))
	a.Store32(RCX, off("ConsStringObj.Left"), R8)
	a.Load(R8, RDI, scr(sV1))
	a.Store32(RCX, off("ConsStringObj.Right"), R8)
	a.Load(RDX, RDI, ncCageBase)
	a.Op(Sub, RCX, RDX, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.Load(R9, RDI, ncStrBits)
	a.Op(Or, R9, RCX, true)
	a.Load(RAX, RBX, 0)
	g.storeRegA(R9)

	a.Bind(doneEmptyB)
	g.next()
}

// reflectConstruct is call_w's and call_method_w's call of the realm's
// Reflect.construct, the built-in its site cached: nativeReflect, called
// through callH with no exit, makes the construction's object and its
// window at the stack's top, and the constructor is entered as new_w
// enters one (enterReflect), its new.target the one given in scr(sNewTgt).
// Another built-in, and a construction nativeReflect leaves to Go: the
// built-in's call (light).
func (g *nativeGen) reflectConstruct(light Label) {
	a := g.a
	after, done := a.NewLabel(), a.NewLabel()
	a.MovRR(RCX, RAX)
	a.ShiftImm(Shr, RCX, 48, true)
	a.Load(R9, RDI, ncCC)
	a.MovImm(R8, uint64(sizeE))
	a.Imul(RCX, R8)
	a.AddMem(RCX, R9, offCCRegCalls)
	a.LoadU32(R8, RCX, offECallee)
	a.Load(RDX, RDI, ncRT)
	a.Load(RDX, RDX, offRtRealm)
	a.AddMem(RDX, RDI, off("nativeCtx.reflect"))
	a.CmpMem(R8, RDX, 0, false)
	a.Jcc(CondNE, light)
	a.Store(RDI, ncIP, RBX)
	a.Store(RDI, ncBudget, R11)
	a.Load(RDX, RDI, ncRT)
	a.Store(RDX, offRtBackEdges, R11)
	a.LeaLabel(R8, after)
	a.Store(RDI, ncAfter, R8)
	a.MovRR(RCX, RBX)
	a.Load(RDX, RDI, ncCodeBase)
	a.Op(Sub, RCX, RDX, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.MovRR(RBX, RAX)
	a.MovRR(RSI, RDI)
	a.MovRR(RAX, R12)
	a.Load(RDX, RDI, off("nativeCtx.reflectFn"))
	a.JmpMem(RDI, ncCallH)
	a.Bind(after)
	g.reload(false)
	a.MovRR(RCX, RAX)
	a.Load(RAX, RBX, 0)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, light)
	a.OpImm(Cmp, RCX, 2, true)
	a.Jcc(CondE, done)
	a.Load(RCX, RDI, scr(sE))
	a.Load(RSI, RDI, scr(sWin))
	a.MovImm(R9, uint64(regCallEnter))
	g.enter(enterReflect, g.exit)
	a.Bind(done)
	g.next()
}

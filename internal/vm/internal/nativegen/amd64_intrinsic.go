package nativegen

import (
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
	"github.com/go-quickjs/go-quickjs/internal/jit/stringunit"
)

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
// or a bound one, goes on to other, push's own way on; a receiver that
// is not a string, an argument that is not a number or anything the
// kernel does not answer, to light, nativeBuiltin's call of the
// built-in. R9 is the funcData and RDX its elemOp (push), RSI the
// window, RAX the instruction, which other and the kernels' stores read
// as the call left it.
func (g *nativeGen) strIntrinsic(other, light Label) {
	a := g.a
	strIntrinsicOps()
	code := a.NewLabel()
	miss := other
	if g.s == nil {
		// The built-in's callOp: none for every built-in but those the
		// handlers answer, which goes on at once; less callOpStrUnit, the
		// at family's place in it, as its elemOps' had been, past it for
		// the others (moreIntrinsics).
		miss = a.NewLabel()
		a.LoadU8(R8, R9, offFDCallOp)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, other)
		a.OpImm(Sub, R8, callOpStrUnit, false)
	} else {
		a.MovRR(R8, RDX)
		a.OpImm(Sub, R8, elemStrAt, false)
	}
	a.OpImm(Cmp, R8, elemStrCodePointAt-elemStrAt, false)
	a.Jcc(CondA, miss)
	if g.s != nil {
		// A callOp is a built-in's own, never a bound function's, whose
		// data bind makes anew; an elemOp is told bound apart here.
		a.LoadU8(RDX, R9, offFDBound)
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondNE, other)
	}
	// The receiver a string, the argument a number.
	a.Load(RDX, RSI, 16)
	a.CmpMem(RDX, RDI, ncStrBits, true)
	a.Jcc(CondNE, light)
	a.Load(RDX, RSI, 24)
	a.Store(RDI, scr(sV0), RDX)
	a.Load(R9, RSI, 32)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondAE, light)
	a.MovQToX(0, R9)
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
	if g.s == nil {
		g.outOfLine(func() {
			a.Bind(miss)
			g.moreIntrinsics(other, light)
		})
	}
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
// Array.prototype.join (0/1-element dense arrays) out of line in g.end.
// Entry: R9=*funcData, RDX=elemOp, R8=its callOp less callOpStrUnit
// (32 bits), RSI=win, RCX=*regCallCache, RAX=w.
func (g *nativeGen) moreIntrinsics(other, light Label) {
	a := g.a
	strSearchIntrinsicOps()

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
	a.Load(RDX, RSI, 16)
	a.CmpMem(RDX, RDI, ncStrBits, true)
	a.Jcc(CondNE, light)
	a.Load(RDX, RSI, 24) // subj
	a.CmpMemImm8(RDX, offStrLeft, 0)
	a.Jcc(CondNE, light)
	a.LoadU8(RCX, RDX, offStrASCII)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, light)

	a.Load(RCX, RSI, 32)
	a.CmpMem(RCX, RDI, ncStrBits, true)
	a.Jcc(CondNE, light)
	a.Load(RCX, RSI, 40) // needle
	a.CmpMemImm8(RCX, offStrLeft, 0)
	a.Jcc(CondNE, light)
	a.LoadU8(R9, RCX, offStrASCII)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, light)

	doSearch := a.NewLabel()
	a.OpImm(Cmp, R8, elemStrStartsWith-elemStrIndexOf, false)
	a.Jcc(CondB, doSearch)

	// startsWith (R8==3) / endsWith (R8==4).
	a.Load(R9, RCX, offStrLen)  // nLen
	a.Load(RSI, RDX, offStrLen) // sLen
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, retTrue)
	a.Op(Cmp, R9, RSI, true)
	a.Jcc(CondA, retFalse)
	a.OpImm(Cmp, R9, 128, true)
	a.Jcc(CondA, light)
	a.Load(RDX, RDX, offStrS) // sPtr
	a.Load(RCX, RCX, offStrS) // nPtr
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
	a.Load(R9, RCX, offStrLen)  // nLen
	a.Load(RSI, RDX, offStrLen) // sLen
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
	a.Op(Sub, RSI, R9, true) // last = sLen - nLen
	a.Store(RDI, scr(sEnd), RSI)
	a.Store(RDI, scr(sI), R9) // nLen
	a.Load(RDX, RDX, offStrS) // sPtr
	a.Load(RCX, RCX, offStrS) // nPtr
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
	if g.s == nil {
		a.Load(RAX, RBX, 0)
	}
	g.storeB(0)

	a.Bind(strNotFound)
	a.CmpMemImm8(RDI, scr(sKind), 0)
	a.Jcc(CondNE, retFalse)
	a.MovImm(RCX, ^uint64(0))
	a.Cvtsi2sd(0, RCX, true)
	if g.s == nil {
		a.Load(RAX, RBX, 0)
	}
	g.storeB(0)

	// ---- 2. RegExp.prototype.test ----
	a.Bind(chkRegExp)
	a.OpImm(Cmp, R8, callOpRegExpTest-callOpStrUnit, false)
	a.Jcc(CondNE, chkZero)
	a.LoadU8(RDX, R9, offFDBound)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, other)
	// win[1] = RegExp Object, win[2] = flat ASCII String.
	a.Load(RDX, RSI, 16)
	a.CmpMem(RDX, RDI, ncObjBits, true)
	a.Jcc(CondNE, light)
	a.Load(RDX, RSI, 24) // ro
	a.Store(RDI, scr(sV1), RDX)
	a.Load(RCX, RSI, 32)
	a.CmpMem(RCX, RDI, ncStrBits, true)
	a.Jcc(CondNE, light)
	a.Load(RCX, RSI, 40) // subj
	a.CmpMemImm8(RCX, offStrLeft, 0)
	a.Jcc(CondNE, light)
	a.LoadU8(R8, RCX, offStrASCII)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, light)
	a.Store(RDI, scr(sV0), RCX)

	// Validate intrinsic RegExp, pristine RegExp.prototype, same realm, numeric lastIndex.
	g.regexpClass(RDX, light)
	a.Load(R8, RDI, ncRT)
	a.Load(R8, R8, rtRel(0)) // realm
	a.Load(RSI, RDX, offObjShape)
	a.CmpMem(RSI, R8, offRealmInitS, true)
	a.Jcc(CondNE, light)
	a.Load(RSI, R8, offRealmProtoR)
	a.Load(RSI, RSI, offObjShape)
	a.LoadU8(RSI, RSI, offShapePrist)
	a.Op(Test, RSI, RSI, false)
	a.Jcc(CondE, light)
	a.CmpMem(R8, RDX, offRORdRealm, true)
	a.Jcc(CondNE, light)
	a.Load(RSI, RDX, offObjValp)
	a.Load(RSI, RSI, 0) // lastIndex bits
	a.Op(Cmp, RSI, R10, true)
	a.Jcc(CondAE, light)

	a.Load(R9, RDX, offRORdRe)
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
	a.CmpMem(RSI, RCX, offStrLen, true)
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
	a.Load(R8, R8, rtRel(0)) // realm

	// String.prototype.search(re).
	a.LoadU8(RDX, R9, offFDBound)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, other)
	g.goCallRoom(searchTicks, searchFrames, light)
	// win[1] = flat ASCII String (subj), win[2] = RegExp Object (ro).
	a.Load(RCX, RSI, 16)
	a.CmpMem(RCX, RDI, ncStrBits, true)
	a.Jcc(CondNE, light)
	a.Load(RCX, RSI, 24) // subj
	a.CmpMemImm8(RCX, offStrLeft, 0)
	a.Jcc(CondNE, light)
	a.LoadU8(RDX, RCX, offStrASCII)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, light)
	a.Store(RDI, scr(sV0), RCX)

	a.Load(RDX, RSI, 32)
	a.CmpMem(RDX, RDI, ncObjBits, true)
	a.Jcc(CondNE, light)
	a.Load(RDX, RSI, 40) // ro
	a.Store(RDI, scr(sV1), RDX)
	g.regexpClass(RDX, light)

	a.Load(RSI, RDX, offObjShape)
	a.CmpMem(RSI, R8, offRealmInitS, true)
	a.Jcc(CondNE, light)
	a.Load(RSI, R8, offRealmProtoR)
	a.Load(RSI, RSI, offObjShape)
	a.LoadU8(RSI, RSI, offShapePrist)
	a.Op(Test, RSI, RSI, false)
	a.Jcc(CondE, light)
	a.CmpMem(R8, RDX, offRORdRealm, true)
	a.Jcc(CondNE, light)
	a.Load(RSI, RDX, offObjValp)
	a.Load(RSI, RSI, 0)
	a.Op(Cmp, RSI, R10, true)
	a.Jcc(CondAE, light)

	a.Load(R9, RDX, offRORdRe)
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
	a.Load(RDX, RSI, 16)
	a.CmpMem(RDX, RDI, ncObjBits, true)
	a.Jcc(CondNE, light)
	a.Load(RDX, RSI, 24) // arr
	a.LoadU8(R8, RDX, offObjClass)
	a.OpImm(Cmp, R8, int32(ClassArray), false)
	a.Jcc(CondNE, light)
	a.LoadU16(R8, RDX, offObjFlags)
	a.TestImm(R8, int32(objHasSparseElements), false)
	a.Jcc(CondNE, light)
	// Require sep (win[2]) to be String or Undefined (no ToString side effects).
	sepOK := a.NewLabel()
	a.Load(R9, RSI, 32)
	a.CmpMem(R9, RDI, ncStrBits, true)
	a.Jcc(CondE, sepOK)
	a.CmpMem(R9, RDI, ncUndef, true)
	a.Jcc(CondNE, light)
	a.Bind(sepOK)
	// The call's tick in Go and one for each element it reads
	// (arrayLike.get), spent at the answer.
	join0, joinEmpty1 := a.NewLabel(), a.NewLabel()
	a.TestImm(R8, int32(objHasExt), false)
	a.Jcc(CondE, join0)
	a.Load(RCX, RDX, sizeObj+8) // len(elems)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, join0)
	a.OpImm(Cmp, RCX, 1, true)
	a.Jcc(CondNE, light)
	a.Load(RDX, RDX, sizeObj) // elems.ptr
	a.Load(R9, RDX, 0)
	a.Load(R8, RDX, 8)
	joinNotStr := a.NewLabel()
	a.CmpMem(R9, RDI, ncStrBits, true)
	a.Jcc(CondNE, joinNotStr)
	g.goCallSpend(joinTicks+1, joinFrames, light)
	if g.s == nil {
		a.Load(RAX, RBX, 0)
	}
	g.decB(RDX)
	a.LeaIdx(RAX, R12, RDX, 1, 0)
	g.storeValue()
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
	a.Load(R9, RDI, ncStrBits)
	a.Load(R8, RDI, ncEmptyStr)
	if g.s == nil {
		a.Load(RAX, RBX, 0)
	}
	g.decB(RDX)
	a.LeaIdx(RAX, R12, RDX, 1, 0)
	g.storeValue()

	a.Bind(retTrue)
	if g.s == nil {
		a.Load(RAX, RBX, 0)
	}
	a.LoadSD(0, RDI, ncTrue)
	g.storeB(0)

	a.Bind(retFalse)
	if g.s == nil {
		a.Load(RAX, RBX, 0)
	}
	a.LoadSD(0, RDI, ncFalse)
	g.storeB(0)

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

// regexpClass goes to fail where obj, an object, is not a RegExp. The
// shape compares after it say a RegExp's layout only of a RegExp: the
// realm's intrinsic RegExp layout (Realm.regexpInitShape) is nil until the
// realm makes its first RegExp, as the layout of an object with no
// prototype and no property is, whose fields past its end the compares
// would go on to read. It writes RSI.
func (g *nativeGen) regexpClass(obj Reg, fail Label) {
	a := g.a
	a.LoadU8(RSI, obj, offObjClass)
	a.OpImm(Cmp, RSI, int32(ClassRegExp), false)
	a.Jcc(CondNE, fail)
}

// regexpMatchASCII runs an ASCII NativeFast match for RegExp.prototype.test,
// String.prototype.search, or RLit (/pattern/.test(s)).
// Inputs: R9=*regexp.NativeFast, sV0=subj (*String, flat ASCII),
// sV1=ro (*regexpObject, needed when sKind==1), sI=start (0<=start<=subjLen),
// sKind=0 (test non-global/RLit), 1 (test global), 2 (search).
func (g *nativeGen) regexpMatchASCII(fail Label) {
	a := g.a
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
	a.Load(RDX, RDI, scr(sV0))  // subj
	a.Load(RSI, RDX, offStrLen) // sLen
	a.Load(R8, RDI, scr(sI))    // pos = start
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
	a.Load(RDX, RDX, offStrS)  // sPtr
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
	a.Load(RSI, RDX, offStrLen)
	a.Load(R8, RDI, scr(sI))
	a.MovRR(RAX, RSI)
	a.Op(Sub, RAX, R8, true)
	a.OpImm(Cmp, RAX, 128, true)
	a.Jcc(CondA, fail)
	a.Load(RDX, RDX, offStrS)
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
	a.Load(RSI, RDX, offStrLen)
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
	a.Load(RDX, RDX, offStrS)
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
	a.CmpMemImm8(RDX, offStrLen, 0)
	a.Jcc(CondE, rxMiss)
	a.Load(RDX, RDX, offStrS)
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
	a.Load(RDX, RDI, scr(sV0))  // subj
	a.Load(RSI, RDX, offStrLen) // sLen
	a.Load(R8, RDI, scr(sI))    // start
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
	a.Load(RDX, RDX, offStrS)  // sPtr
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
	a.Load(RDX, RDX, rtRel(0)) // realm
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

	// legacyRegExp.input = subj (via ptrStore if changed).
	a.Load(RCX, RDI, scr(sV0))
	inSame := a.NewLabel()
	a.CmpMem(RCX, RDX, offRealmLegIn, true)
	a.Jcc(CondE, inSame)
	a.Lea(RAX, RDX, offRealmLegIn)
	g.ptrStore()
	a.Load(RDX, RDI, ncRT)
	a.Load(RDX, RDX, rtRel(0))
	a.Load(RCX, RDI, scr(sV0))
	a.Bind(inSame)

	// legacyRegExp.subject = subj (via ptrStore if changed).
	subSame := a.NewLabel()
	a.CmpMem(RCX, RDX, offRealmLegSub, true)
	a.Jcc(CondE, subSame)
	a.Lea(RAX, RDX, offRealmLegSub)
	g.ptrStore()
	a.Bind(subSame)

	hitSearch := a.NewLabel()
	hitGlobal := a.NewLabel()
	a.CmpMemImm8(RDI, scr(sKind), 1)
	a.Jcc(CondE, hitGlobal)
	a.Jcc(CondA, hitSearch)
	if g.s == nil {
		a.Load(RAX, RBX, 0)
	}
	a.LoadSD(0, RDI, ncTrue)
	g.storeB(0)

	a.Bind(hitGlobal)
	g.goCallSpent(testTicks)
	a.Load(RDX, RDI, scr(sV1))
	a.Load(RDX, RDX, offObjValp)
	a.Load(RCX, RDI, scr(sEnd))
	a.Cvtsi2sd(0, RCX, true)
	a.StoreSD(RDX, 0, 0)
	if g.s == nil {
		a.Load(RAX, RBX, 0)
	}
	a.LoadSD(0, RDI, ncTrue)
	g.storeB(0)

	a.Bind(hitSearch)
	g.goCallSpent(searchTicks)
	a.Load(RCX, RDI, scr(sI))
	a.Cvtsi2sd(0, RCX, true)
	if g.s == nil {
		a.Load(RAX, RBX, 0)
	}
	g.storeB(0)

	// ---- Miss: reset lastIndex if global, return False or -1 ----
	a.Bind(rxMiss)
	missSearch := a.NewLabel()
	missGlobal := a.NewLabel()
	a.CmpMemImm8(RDI, scr(sKind), 1)
	a.Jcc(CondE, missGlobal)
	a.Jcc(CondA, missSearch)
	if g.s == nil {
		a.Load(RAX, RBX, 0)
	}
	a.LoadSD(0, RDI, ncFalse)
	g.storeB(0)

	a.Bind(missGlobal)
	g.goCallSpent(testTicks)
	a.Load(RDX, RDI, scr(sV1))
	a.Load(RDX, RDX, offObjValp)
	a.StoreImm(RDX, 0, 0)
	if g.s == nil {
		a.Load(RAX, RBX, 0)
	}
	a.LoadSD(0, RDI, ncFalse)
	g.storeB(0)

	a.Bind(missSearch)
	g.goCallSpent(searchTicks)
	a.MovImm(RCX, ^uint64(0))
	a.Cvtsi2sd(0, RCX, true)
	if g.s == nil {
		a.Load(RAX, RBX, 0)
	}
	g.storeB(0)
}

// regexpLitTest is RLit's out-of-line fast path for /pattern/.test(s):
// skips allocating or borrowing a regexpObject when RegExp.prototype is
// pristine, the literal's compiled pattern is cached in Runtime.regexpLits,
// and the argument is a flat ASCII string.
func (g *nativeGen) regexpLitTest() {
	a := g.a
	// Require RLitTest | RLitCall.
	a.MovRR(RDX, RAX)
	a.ShiftImm(Shr, RDX, 8, true)
	a.OpImm(And, RDX, rLitTest|rLitCall, false)
	a.OpImm(Cmp, RDX, rLitTest|rLitCall, false)
	a.Jcc(CondNE, g.exit)

	// Require pristine RegExp.prototype at its initial shape (so both
	// RegExp.prototype.test and RegExp.prototype.exec are the built-ins).
	a.Load(R8, RDI, ncRT)
	a.Load(R9, R8, rtRel(0)) // realm
	a.Load(RDX, R9, offRealmProtoR)
	a.Load(RDX, RDX, offObjShape)
	a.CmpMem(RDX, R9, offRealmProtoS, true)
	a.Jcc(CondNE, g.exit)
	a.LoadU8(RDX, RDX, offShapePrist)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, g.exit)

	// Argument regs[A+2] must be a flat ASCII string.
	g.decA(RDX)
	a.LoadIdx(RCX, R12, RDX, 1, 32)
	a.CmpMem(RCX, RDI, ncStrBits, true)
	a.Jcc(CondNE, g.exit)
	a.LoadIdx(RCX, R12, RDX, 1, 40) // subj
	a.CmpMemImm8(RCX, offStrLeft, 0)
	a.Jcc(CondNE, g.exit)
	a.LoadU8(RSI, RCX, offStrASCII)
	a.Op(Test, RSI, RSI, false)
	a.Jcc(CondE, g.exit)
	a.Store(RDI, scr(sV0), RCX)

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

// directUnit reads a flat string with three bytes per unit when
// it has no cached UTF-16. The one-character string tables stop at
// Latin-1, so only numeric results can use this path.
func (g *nativeGen) directUnit(miss, have Label) {
	a := g.a
	direct := a.NewLabel()
	a.Jcc(CondE, direct)
	g.final = append(g.final, func() {
		a.Bind(direct)
		stringunit.AMD64(a, RSI, RCX, RDX, offStrS, offStrLen, miss)
		a.Jmp(have)
	})
}

// charCodeUnit is charCodeAt's kernel: the code unit of the flat string
// in the scratch's sV0 at the position the number in X0 gives, NaN as 0,
// truncated, stored by store as a number, or NaN past the string's
// length; a rope, or the code units of a string not ASCII not made yet,
// go to miss, before anything is written.
func (g *nativeGen) charCodeUnit(miss Label, store func(XReg)) {
	a := g.a
	nan, wide, have, idx := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.SSEOp(UcomiSD, 0, 0)
	a.Jcc(CondNP, idx)
	a.SSEOp(XorPD, 0, 0)
	a.Bind(idx)
	a.Cvttsd2si(RCX, 0)
	a.Load(RSI, RDI, scr(sV0))
	a.CmpMem(RCX, RSI, offStrLen, true)
	a.Jcc(CondAE, nan)
	a.CmpMemImm8(RSI, offStrLeft, 0)
	a.Jcc(CondNE, miss)
	a.LoadU8(RDX, RSI, offStrASCII)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, wide)
	a.Load(RDX, RSI, offStrS)
	a.LeaIdx(RDX, RDX, RCX, 1, 0)
	a.LoadU8(RCX, RDX, 0)
	a.Jmp(have)
	a.Bind(wide)
	a.Load(RDX, RSI, offStrAux)
	a.Op(Test, RDX, RDX, true)
	g.directUnit(miss, have)
	a.LeaIdx(RDX, RDX, RCX, 2, 0)
	a.LoadU16(RCX, RDX, 0)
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
// flat string in the scratch's sV0; at it codePointAt's code point, a
// surrogate pair's where one starts there, and at's and charAt's string
// of the code unit, the runtime's own of a character below 256
// (unitString's); past the string undefined, or charAt's empty string.
// Stored to register B. A rope, the code units of a string not ASCII not
// made yet, a code unit of 256 or more for a string or one whose string
// the runtime has not made yet, go to miss, before anything is written.
func (g *nativeGen) strUnitCall(op int32, miss Label) {
	a := g.a
	out, wide, have, idx := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.SSEOp(UcomiSD, 0, 0)
	a.Jcc(CondNP, idx)
	a.SSEOp(XorPD, 0, 0)
	a.Bind(idx)
	a.Cvttsd2si(RCX, 0)
	a.Load(RSI, RDI, scr(sV0))
	if op == elemStrAt {
		// A position below zero is the length's past it; one of no int64
		// is 2^63's bits, below zero, past it as well.
		pos := a.NewLabel()
		a.Op(Test, RCX, RCX, true)
		a.Jcc(CondNS, pos)
		a.AddMem(RCX, RSI, offStrLen)
		a.Bind(pos)
	}
	a.CmpMem(RCX, RSI, offStrLen, true)
	a.Jcc(CondAE, out)
	a.CmpMemImm8(RSI, offStrLeft, 0)
	a.Jcc(CondNE, miss)
	a.LoadU8(RDX, RSI, offStrASCII)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, wide)
	a.Load(RDX, RSI, offStrS)
	a.LeaIdx(RDX, RDX, RCX, 1, 0)
	a.LoadU8(RCX, RDX, 0)
	a.Jmp(have)
	a.Bind(wide)
	a.Load(RDX, RSI, offStrAux)
	a.Op(Test, RDX, RDX, true)
	if op == elemStrCodePointAt {
		g.directUnit(miss, have)
	} else {
		a.Jcc(CondE, miss)
	}
	if op == elemStrCodePointAt {
		// A high surrogate and a low one after it are a pair's code
		// point.
		a.MovRR(R9, RCX)
		a.LeaIdx(RDX, RDX, RCX, 2, 0)
		a.LoadU16(RCX, RDX, 0)
		a.MovRR(R8, RCX)
		a.OpImm(Sub, R8, 0xD800, false)
		a.OpImm(Cmp, R8, 0x400, false)
		a.Jcc(CondAE, have)
		a.Lea(R9, R9, 1)
		a.CmpMem(R9, RSI, offStrLen, true)
		a.Jcc(CondAE, have)
		a.LoadU16(R9, RDX, 2)
		a.OpImm(Sub, R9, 0xDC00, false)
		a.OpImm(Cmp, R9, 0x400, false)
		a.Jcc(CondAE, have)
		a.ShiftImm(Shl, R8, 10, false)
		a.LeaIdx(RCX, R8, R9, 1, 0x10000)
	} else {
		a.LeaIdx(RDX, RDX, RCX, 2, 0)
		a.LoadU16(RCX, RDX, 0)
	}
	a.Bind(have)
	if op == elemStrCodePointAt {
		a.Cvtsi2sd(0, RCX, true)
		g.storeB(0)
		a.Bind(out)
		a.LoadSD(0, RDI, ncUndef)
		g.storeB(0)
		return
	}
	// The string of the code unit in RCX, the runtime's.
	latin1, table := a.NewLabel(), a.NewLabel()
	a.Load(RDX, RDI, ncRT)
	a.OpImm(Cmp, RCX, 128, false)
	a.Jcc(CondAE, latin1)
	a.Load(RDX, RDX, offRtCharStrs)
	a.Jmp(table)
	a.Bind(latin1)
	a.OpImm(Cmp, RCX, 256, false)
	a.Jcc(CondAE, miss)
	a.Load(RDX, RDX, offRtLatin1Strs)
	a.OpImm(Sub, RCX, 128, false)
	a.Bind(table)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, miss)
	a.LoadIdx(R8, RDX, RCX, 8, 0)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, miss)
	a.Load(R9, RDI, ncStrBits)
	g.decB(RDX)
	a.LeaIdx(RAX, R12, RDX, 1, 0)
	g.storeValue()
	a.Bind(out)
	if op == elemStrCharAt {
		a.Load(R9, RDI, ncStrBits)
		a.Load(R8, RDI, ncEmptyStr)
		g.decB(RDX)
		a.LeaIdx(RAX, R12, RDX, 1, 0)
		g.storeValue()
		return
	}
	a.LoadSD(0, RDI, ncUndef)
	g.storeB(0)
}

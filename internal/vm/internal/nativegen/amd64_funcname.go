package nativegen

import . "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"

// A function's name and length while it answers them itself, no properties
// of its table (vm's funcData.propsMaterialized): the same for a function of
// any layout, so that no cache has an entry for each.

// ownName is where a read's site goes whose entries say nothing of the
// object, from readSlot at name, the object in RSI and the instruction in
// RAX: at a site that has read a function's name (vm's siteOwnNames), the
// name of a function that answers it itself and has made its string (vm's
// funcName), back at ret with its address in RCX. A name not made yet exits,
// and Go makes it; any other object, and another site, goes on at other
// (megaRead). RCX, R8 and R9 are its scratch.
func (g *nativeGen) ownName(name, other, ret Label) {
	a := g.a
	a.Bind(name)
	g.site(RCX)
	a.LoadU16(R8, RCX, off("propCache.instanceProto"))
	a.OpImm(Cmp, R8, siteOwnNames, false)
	a.Jcc(CondNE, other)
	g.ownPropsFunc(R9, RSI, R8, other, other)
	a.Load(R8, R9, offFDName)
	a.CmpMem(R8, RDI, ncStrBits, true)
	a.Jcc(CondNE, g.exit)
	a.Lea(RCX, R9, offFDName)
	a.Jmp(ret)
}

// ownPropsFunc puts in fd the function data of the object in o, a function
// that answers its name and length itself; any other object goes to not, and
// a function that has made them properties to made. t is its scratch.
func (g *nativeGen) ownPropsFunc(fd, o, t Reg, not, made Label) {
	a := g.a
	a.LoadU8(t, o, offObjClass)
	a.OpImm(Cmp, t, int32(ClassFunction), false)
	a.Jcc(CondNE, not)
	a.LoadU16(t, o, offObjFlags)
	a.OpImm(And, t, int32(objHasData), false)
	a.Jcc(CondE, not)
	a.Load(t, o, sizeObj+offExtData)
	a.CmpMem(t, RDI, ncFuncT, true)
	a.Jcc(CondNE, not)
	a.Load(fd, o, sizeObj+offExtData+8)
	a.LoadU8(t, fd, offFDOwnProps)
	a.Op(Test, t, t, false)
	a.Jcc(CondNE, made)
}

// ownLength is get_length's read of a function's length, from fn, the object
// in R8: on at num with it in RCX, where the function answers it itself; or
// at word with a number in X0, where it is a property of its table, which is
// then the first (vm's materializeFunctionProp). Anything else exits: a
// length deleted, one that is no number or an accessor, another object's.
// RCX and R9 are its scratch.
func (g *nativeGen) ownLength(fn, num, word Label) {
	a := g.a
	made := a.NewLabel()
	a.Bind(fn)
	g.ownPropsFunc(R9, R8, RCX, g.exit, made)
	a.LoadS32(RCX, R9, off("funcData.length"))
	a.Jmp(num)
	a.Bind(made)
	a.Load(RCX, R8, offObjShape)
	a.Load(RCX, RCX, off("shape.keys"))
	a.LoadU32(R9, RCX, off("propKey.key"))
	a.OpImm(Cmp, R9, atomLength, false)
	a.Jcc(CondNE, g.exit)
	a.LoadU8(R9, RCX, off("propKey.flags"))
	a.OpImm(And, R9, propOddKey, false)
	a.Jcc(CondNE, g.exit)
	a.Load(R9, R8, off("Object.valp"))
	a.Load(R9, R9, 0)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondAE, g.exit)
	a.MovQToX(0, R9)
	a.Jmp(word)
}

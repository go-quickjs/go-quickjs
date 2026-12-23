package nativegen

import . "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"

// ownName is amd64's: the object in rS, back at ret with the name's address in
// rC. r8 and r9 are its scratch.
func (g *armGen) ownName(name, other, ret Label) {
	a := g.a
	a.Bind(name)
	g.site(rC)
	a.LoadU16(r8, rC, off("propCache.instanceProto"))
	a.MovImm(r9, uint64(siteOwnNames))
	a.Cmp(r8, r9, false)
	a.BCond(NE, other)
	g.ownPropsFunc(r9, rS, r8, other, other)
	a.Load(r8, r9, offFDName)
	g.cmpMem(r8, rCtx, ncStrBits)
	a.BCond(NE, g.exit)
	a.AddImm(rC, r9, int64(offFDName), true)
	a.B(ret)
}

// ownPropsFunc is amd64's.
func (g *armGen) ownPropsFunc(fd, o, t Reg, not, made Label) {
	a := g.a
	a.LoadU8(t, o, offObjClass)
	a.CmpImm(t, int64(ClassFunction), false)
	a.BCond(NE, not)
	a.LoadU16(t, o, offObjFlags)
	a.TstImm(t, uint64(objHasData), false)
	a.BCond(EQ, not)
	a.Load(t, o, sizeObj+offExtData)
	g.cmpMem(t, rCtx, ncFuncT)
	a.BCond(NE, not)
	a.Load(fd, o, sizeObj+offExtData+8)
	a.LoadU8(t, fd, offFDOwnProps)
	a.Cbnz(t, made, false)
}

// ownLength is amd64's: the object in r8, on at num with the length in rC,
// or at word with it in F0. r9 is its scratch.
func (g *armGen) ownLength(fn, num, word Label) {
	a := g.a
	made := a.NewLabel()
	a.Bind(fn)
	g.ownPropsFunc(r9, r8, rC, g.exit, made)
	a.LoadS32(rC, r9, off("funcData.length"))
	a.B(num)
	a.Bind(made)
	a.Load(rC, r8, offObjShape)
	a.Load(rC, rC, off("shape.keys"))
	a.LoadU32(r9, rC, off("propKey.key"))
	a.CmpImm(r9, int64(atomLength), false)
	a.BCond(NE, g.exit)
	a.LoadU8(r9, rC, off("propKey.flags"))
	a.TstImm(r9, uint64(uint8(propOddKey)), false)
	a.BCond(NE, g.exit)
	a.Load(r9, r8, off("Object.valp"))
	a.Load(r9, r9, 0)
	a.Cmp(r9, rTag, true)
	a.BCond(HS, g.exit)
	a.FMovToF(0, r9)
	a.B(word)
}

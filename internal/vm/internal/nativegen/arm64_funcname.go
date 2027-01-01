package nativegen

import . "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"

// ownName is amd64's: the object in rS, back at ret with the name's address in
// rC. r8 and r9 are its scratch.
func (g *armGen) ownName(name, ret Label) {
	a := g.a
	a.Bind(name)
	g.site(rC)
	a.LoadU16(r8, rC, off("propCache.instanceProto"))
	a.MovImm(r9, uint64(siteOwnNames))
	a.Cmp(r8, r9, false)
	a.BCond(NE, g.exit)
	g.ownPropsFunc(r9, rS, r8, g.exit, g.exit)
	a.Load(r8, r9, offFDNameV)
	a.Cbz(r8, g.exit, true)
	a.AddImm(rC, r9, int64(offFDNameV), true)
	a.B(ret)
}

// ownPropsFunc is amd64's.
func (g *armGen) ownPropsFunc(fd, o, t Reg, not, made Label) {
	a := g.a
	a.LoadU8(t, o, offHdrKind)
	a.CmpImm(t, int64(ClassFunction), false)
	a.BCond(NE, not)
	g.funcDataOf(fd, o, t, not)
	a.LoadU8(t, fd, offFDOwnProps)
	a.Cbnz(t, made, false)
}

// ownLength is amd64's: the object at rC, on at num with the length in rC,
// or at word with it in F0. r8, r9 and rD are its scratch.
func (g *armGen) ownLength(fn, num, word Label) {
	a := g.a
	made := a.NewLabel()
	a.Bind(fn)
	a.MovRR(r8, rC)
	g.ownPropsFunc(r9, r8, rC, g.exit, made)
	a.LoadS32(rC, r9, off("funcData.length"))
	a.B(num)
	a.Bind(made)
	g.loadShape(rC, r8, r9, rD, g.exit)
	a.Load(rC, rC, offShapeKeys)
	a.LoadU32(r9, rC, off("propKey.key"))
	a.CmpImm(r9, int64(atomLength), false)
	a.BCond(NE, g.exit)
	a.LoadU8(r9, rC, off("propKey.flags"))
	a.TstImm(r9, uint64(uint8(propOddKey)), false)
	a.BCond(NE, g.exit)
	a.LoadU32(r9, r8, offObjVals)
	g.refToPtr(r9, r9, rC)
	a.Load(r9, r9, 0)
	a.Cmp(r9, rTag, true)
	a.BCond(HS, g.exit)
	a.FMovToF(0, r9)
	a.B(word)
}

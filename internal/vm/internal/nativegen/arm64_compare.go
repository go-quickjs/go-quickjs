package nativegen

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"

	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// jitCompare is amd64's (amd64_compare.go): x0 the level's context, x17
// (rK) the comparison's description and x15 where its code goes on, as
// vm's jitCompareStub came; rK holds the level's context and rCtx the
// native context while it runs. What it leaves to Go goes to the native
// context's jitCmpGo with x0, x17 and x15 as the routine came; R30, as
// native code left it, untouched.
func (g *armGen) jitCompare() {
	a := g.a
	toGo, checked, rebind := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(g.cmpL)
	a.Load(rCtx, Reg(0), abi.OffRegion)
	a.Store(rCtx, off("nativeCtx.jitCmpSt"), Reg(17))
	a.Store(Reg(0), abi.OffGoSite, Reg(15))
	a.Store(Reg(0), abi.OffGoResume, Reg(15))
	a.MovRR(rK, Reg(0))
	a.Store(rCtx, off("nativeCtx.jitL"), rK)
	g.storeImm(rCtx, off("nativeCtx.jitLive"), 1)
	a.Store(rCtx, off("nativeCtx.jitCmpStage"), ZR)
	// The level the native context was given for, or rebound to it, as
	// amd64's.
	a.Load(rT, rK, abi.OffNative)
	a.Cbnz(rT, toGo, true)
	a.Load(r8, rK, abi.OffCode)
	g.cmpMem(r8, rCtx, off("nativeCtx.jitCode"))
	a.BCond(NE, toGo)
	a.Load(r8, rK, abi.OffLocals)
	g.cmpMem(r8, rCtx, off("nativeCtx.jitLocals"))
	a.BCond(NE, rebind)
	a.Load(r8, rCtx, ncRT)
	a.Load(r9, r8, offRtFrameDepth)
	g.cmpMem(r9, rCtx, off("nativeCtx.jitFrom"))
	a.BCond(NE, rebind)
	a.Load(r8, r8, rtRel(off("Runtime.jit")))
	a.Load(r9, r8, off("jitState.regRunAt"))
	g.cmpMem(r9, rCtx, off("nativeCtx.jitRunAt"))
	a.BCond(NE, rebind)
	a.Bind(checked)
	g.cmpMemImm(rCtx, ncDepth, 0)
	a.BCond(NE, toGo)
	a.Load(rC, rCtx, off("nativeCtx.jitCmpSt"))
	a.Load(rT, rC, int32(unsafe.Offsetof(abi.GoCallState{}.Inline)))
	a.Cbnz(rT, toGo, true)
	a.Load(rT, rC, int32(unsafe.Offsetof(abi.GoCallState{}.LeafForm)))
	a.Cbz(rT, toGo, true)
	// Each operand a number or an object; a loose equality's not both
	// objects.
	a.MovImm(rS, 0)
	for i := range 2 {
		num, next := a.NewLabel(), a.NewLabel()
		a.Load(r8, rK, abi.OffGoArgs+16*int32(i))
		g.cmpMem(r8, rCtx, ncObjBits)
		a.BCond(NE, num)
		a.AddImm(rS, rS, 1, true)
		a.B(next)
		a.Bind(num)
		g.cmpNumber(r8, r9, toGo)
		a.Bind(next)
	}
	notEq := a.NewLabel()
	a.Load(rD, rC, int32(unsafe.Offsetof(abi.GoCallState{}.Op)))
	a.Ubfx(rD, rD, uint8(abi.GoOpIndexShift), 8)
	for _, op := range []ir.Operator{ir.Lt, ir.Le, ir.Gt, ir.Ge} {
		a.CmpImm(rD, int64(op), true)
		a.BCond(EQ, notEq)
	}
	a.CmpImm(rS, 2, true)
	a.BCond(EQ, toGo)
	a.Bind(notEq)
	for i := range 2 {
		done := a.NewLabel()
		a.Load(r8, rK, abi.OffGoArgs+16*int32(i))
		g.cmpMem(r8, rCtx, ncObjBits)
		a.BCond(NE, done)
		g.cmpConvert(i, toGo)
		a.Bind(done)
	}
	g.cmpNumbers()
	// Go's: x0, x17 and x15 as the routine came.
	a.Bind(toGo)
	a.MovRR(Reg(0), rK)
	a.Load(rCtx, Reg(0), abi.OffRegion)
	a.Load(Reg(15), Reg(0), abi.OffGoSite)
	a.Load(rK, rCtx, off("nativeCtx.jitCmpSt"))
	a.Load(rJ, rCtx, off("nativeCtx.jitCmpGo"))
	a.Br(rJ)
	g.jitInFailL, g.jitRebindL, g.jitCheckedL = toGo, rebind, checked
	g.jitRebind()
}

// cmpNumber is amd64's: on past it where x is a number's word, to fail
// where not, t its scratch, rCtx the native context.
func (g *armGen) cmpNumber(x, t Reg, fail Label) {
	a := g.a
	a.Load(t, rCtx, ncTagBase)
	a.AndImm(t, t, ^uint64(1), true)
	a.Cmp(x, t, true)
	a.BCond(HS, fail)
}

// cmpConvert is amd64's: operand i converted by its valueOf, rK the
// level's context and rCtx its native context; rJ holds the comparison's
// caches while they are read.
func (g *armGen) cmpConvert(i int, fail Label) {
	a := g.a
	sym, val := off("jitCmpCache.sym0"), off("jitCmpCache.val0")
	if i == 1 {
		sym, val = off("jitCmpCache.sym1"), off("jitCmpCache.val1")
	}
	pc := func(c int32, f string) int32 { return c + off("propCache."+f) }
	noCell, proto1, haveH := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(rS, rK, abi.OffGoArgs+16*int32(i)+8)
	a.Load(r8, rS, off("Object.shape"))
	a.Cbz(r8, fail, true)
	a.Load(rC, rCtx, off("nativeCtx.jitCmpSt"))
	a.Load(rJ, rC, int32(unsafe.Offsetof(abi.GoCallState{}.LeafForm)))
	g.cmpMem(r8, rJ, pc(sym, "shape"))
	a.BCond(NE, fail)
	a.Load(r9, rJ, pc(sym, "cell"))
	a.Cbz(r9, fail, true)
	a.LoadU8(rT, r9, off("protoCell.valid"))
	a.Cbz(rT, fail, false)
	g.cmpMem(r8, rJ, pc(val, "shape"))
	a.BCond(NE, fail)
	a.Load(r9, rJ, pc(val, "cell"))
	a.Cbz(r9, noCell, true)
	a.LoadU8(rT, r9, off("protoCell.valid"))
	a.Cbz(rT, fail, false)
	a.Load(rD, rJ, pc(val, "p2"))
	a.B(haveH)
	a.Bind(noCell)
	a.Load(rD, rJ, pc(val, "p1"))
	a.Cbnz(rD, proto1, true)
	a.MovRR(rD, rS)
	a.B(haveH)
	a.Bind(proto1)
	a.Load(r9, rD, off("Object.shape"))
	g.cmpMem(r9, rJ, pc(val, "s1"))
	a.BCond(NE, fail)
	a.Load(r9, rJ, pc(val, "p2"))
	a.Cbz(r9, haveH, true)
	a.Load(r8, r9, off("Object.shape"))
	g.cmpMem(r8, rJ, pc(val, "s2"))
	a.BCond(NE, fail)
	a.MovRR(rD, r9)
	a.Bind(haveH)
	a.Load(rC, rD, off("Object.valp"))
	a.LoadS32(r8, rJ, pc(val, "idx"))
	a.AddLsl(rC, rC, r8, 4)
	cont, gotNum, leaf := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.jitCall(jitCallSpec{
		desc:  off("nativeCtx.jitCmpSt"),
		recv:  abi.OffGoArgs + 16*int32(i),
		stage: off("nativeCtx.jitCmpStage"), stageAs: int32(i + 1),
		count: off("nativeCtx.jitCmpCalls"),
	}, cont, leaf, fail)
	// A leaf, as amd64's: a constant's number the operand's.
	a.Bind(leaf)
	a.BCond(EQ, fail)
	a.Load(r8, r9, offRCLeafVal)
	g.cmpNumber(r8, rD, fail)
	a.MovRR(r9, r8)
	a.B(gotNum)
	a.Bind(cont)
	a.MovRR(rK, Reg(0))
	a.Load(rCtx, rK, abi.OffRegion)
	a.Load(rC, rCtx, off("nativeCtx.jitCmpSt"))
	a.Load(r8, rC, int32(unsafe.Offsetof(abi.GoCallState{}.Keep)))
	a.AddLsl(r8, rK, r8, 4)
	a.Load(r9, r8, abi.OffKeep)
	g.cmpNumber(r9, rD, fail)
	a.Store(rCtx, off("nativeCtx.jitCmpStage"), ZR)
	a.Bind(gotNum)
	a.Store(rK, abi.OffGoArgs+16*int32(i), r9)
	a.Store(rK, abi.OffGoArgs+16*int32(i)+8, ZR)
	a.Load(rT, rK, abi.OffGoSite)
	a.Store(rK, abi.OffGoResume, rT)
}

// cmpNumbers is amd64's: rK the level's context, rCtx its native
// context.
func (g *armGen) cmpNumbers() {
	a := g.a
	yes, no, store := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.LoadF(0, rK, abi.OffGoArgs)
	a.LoadF(1, rK, abi.OffGoArgs+16)
	a.Load(rC, rCtx, off("nativeCtx.jitCmpSt"))
	a.Load(rD, rC, int32(unsafe.Offsetof(abi.GoCallState{}.Op)))
	a.Ubfx(rD, rD, uint8(abi.GoOpIndexShift), 8)
	for _, c := range []struct {
		op   ir.Operator
		n, m FReg
		cond Cond
	}{
		// After FCMP an unordered pair is below and not equal, which
		// neither GT nor GE holds for.
		{ir.Lt, 1, 0, GT}, {ir.Le, 1, 0, GE}, {ir.Gt, 0, 1, GT}, {ir.Ge, 0, 1, GE},
	} {
		next := a.NewLabel()
		a.CmpImm(rD, int64(c.op), true)
		a.BCond(NE, next)
		a.FCmp(c.n, c.m)
		a.BCond(c.cond, yes)
		a.B(no)
		a.Bind(next)
	}
	a.FCmp(0, 1)
	a.BCond(EQ, yes)
	a.Bind(no)
	a.Load(r9, rCtx, ncFalse)
	a.B(store)
	a.Bind(yes)
	a.Load(r9, rCtx, ncTrue)
	a.Bind(store)
	a.Load(r8, rC, int32(unsafe.Offsetof(abi.GoCallState{}.Keep)))
	a.AddLsl(r8, rK, r8, 4)
	a.Store(r8, abi.OffKeep, r9)
	a.AddImm(rW, r8, int64(abi.OffKeep+8), true)
	// The pointer word through the barrier, in the handlers' state.
	a.Load(rWB, rCtx, ncWB)
	a.LoadU8(rWB, rWB, 0)
	a.Load(rIP, rCtx, ncIP)
	a.Load(rBud, rCtx, ncBudget)
	a.MovImm(rC, 0)
	g.ptrTo()
	g.incMem(rCtx, off("nativeCtx.jitCmps"), 1)
	a.Load(rC, rCtx, off("nativeCtx.jitCmpSt"))
	a.Load(rK, rCtx, off("nativeCtx.jitL"))
	a.Store(rK, abi.OffGoLast, rC)
	a.Store(rK, abi.OffGoStatus, ZR)
	a.Load(rT, rK, abi.OffGoSite)
	a.MovRR(Reg(0), rK)
	a.Br(rT)
}

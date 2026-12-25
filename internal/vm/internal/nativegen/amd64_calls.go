package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// entJump is a jump to l on the scratch's sEnt, which says the frame
// entered keeps its arguments, by cond (CondE: none kept), with sEnt
// tested; in a fast entry (entFast), where none are kept, a jump to l or
// nothing.
func (g *nativeGen) entJump(cond Cond, l Label) {
	a := g.a
	if g.entFast {
		if cond == CondE {
			a.Jmp(l)
		}
		return
	}
	a.CmpMemImm8(RDI, scr(sEnt), 0)
	a.Jcc(cond, l)
}

// keepArgs puts an entered frame's arguments, the window's argc from
// register 2, on the runtime's argument stack, as regEnterW appends them,
// and its length past them; sKa is where they start.
func (g *nativeGen) keepArgs() {
	a := g.a
	done, loop, end := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.entJump(CondE, done)
	a.Load(R9, RDI, ncRT)
	a.Load(RCX, R9, offRtArgStack+8)
	a.Store(RDI, scr(sKa), RCX)
	a.Op(Xor, RCX, RCX, true)
	a.Bind(loop)
	a.CmpMem(RCX, RDI, scr(sArgc), true)
	a.Jcc(CondGE, end)
	// The word of the number, plainly; the pointer word by ptrStore
	// where it differs.
	a.Store(RDI, scr(sI), RCX)
	a.MovRR(RDX, RCX)
	a.ShiftImm(Shl, RDX, 4, true)
	a.AddMem(RDX, RDI, scr(sWin))
	a.Load(R9, RDI, ncRT)
	a.Load(RAX, R9, offRtArgStack+8)
	a.Op(Add, RAX, RCX, true)
	a.ShiftImm(Shl, RAX, 4, true)
	a.AddMem(RAX, R9, offRtArgStack)
	a.Load(R8, RDX, 32)
	a.Store(RAX, 0, R8)
	a.Load(RCX, RDX, 40)
	a.Lea(RAX, RAX, 8)
	g.ptrTo()
	a.Load(RCX, RDI, scr(sI))
	a.OpImm(Add, RCX, 1, true)
	a.Jmp(loop)
	a.Bind(end)
	a.Load(R9, RDI, ncRT)
	a.Load(RCX, RDI, scr(sKa))
	a.AddMem(RCX, RDI, scr(sArgc))
	a.Store(R9, offRtArgStack+8, RCX)
	a.Bind(done)
}

// frameArgs writes the frame record's args: an entered frame's those
// keepArgs kept, its locals its parameters' registers, its new.target
// undefined and its kind regEnterW's; any other frame's cleared, as
// regClearFrame clears what a frame's last user left.
func (g *nativeGen) frameArgs() {
	a := g.a
	ent, done, zero, haveP, cleared := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.entJump(CondNE, ent)
	a.Load(RSI, RDI, scr(sNF))
	a.CmpMemImm8(RSI, offFArgs, 0)
	a.Jcc(CondE, done)
	a.Op(Xor, RCX, RCX, true)
	a.Store(RSI, offFArgs+8, RCX)
	a.Store(RSI, offFArgs+16, RCX)
	a.Lea(RAX, RSI, offFArgs)
	g.ptrStore()
	a.Jmp(done)
	a.Bind(ent)
	a.Load(RSI, RDI, scr(sNF))
	a.MovImm(RCX, uint64(regFrameEnter))
	a.Store8(RSI, offFRegKind, RCX)
	// args: the argument stack from sKa, argc of them; a slice of no
	// room is the stack's own pointer, as Go makes it.
	a.Load(RCX, RDI, scr(sArgc))
	a.Store(RSI, offFArgs+8, RCX)
	a.Store(RSI, offFArgs+16, RCX)
	a.Load(R9, RDI, ncRT)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, zero)
	a.Load(RCX, RDI, scr(sKa))
	a.ShiftImm(Shl, RCX, 4, true)
	a.AddMem(RCX, R9, offRtArgStack)
	a.Jmp(cleared)
	a.Bind(zero)
	a.Load(RCX, R9, offRtArgStack)
	a.Bind(cleared)
	a.Lea(RAX, RSI, offFArgs)
	g.ptrTo()
	// locals: the stack from base+2, params of them.
	a.Load(RSI, RDI, scr(sNF))
	a.Load(R8, RDI, scr(sRC))
	a.LoadS32(RCX, R8, offRCParams)
	a.Store(RSI, offFLocals+8, RCX)
	a.Store(RSI, offFLocals+16, RCX)
	a.Load(R9, RDI, ncRT)
	a.Op(Test, RCX, RCX, true)
	a.Load(RCX, R9, offRtStack)
	a.Jcc(CondE, haveP)
	a.Load(RDX, RDI, scr(sBase))
	a.OpImm(Add, RDX, 2, true)
	a.ShiftImm(Shl, RDX, 4, true)
	a.Op(Add, RCX, RDX, true)
	a.Bind(haveP)
	a.Lea(RAX, RSI, offFLocals)
	g.ptrTo()
	// new.target: undefined.
	a.Load(RSI, RDI, scr(sNF))
	a.Load(R8, RDI, ncUndef)
	a.Store(RSI, offFNewTgt, R8)
	a.Op(Xor, RCX, RCX, true)
	a.Lea(RAX, RSI, offFNewTgt+8)
	g.ptrTo()
	a.Bind(done)
}

// addProp is set_prop's addition of the property by the transition the
// site at RCX remembers, as rsSetProp makes it: the object in RSI of the
// site's shape, extensible, with room for one more value, and nothing up
// the prototype chain the site found changed; the value at the address in
// RDX appended, the shape the transition's. Anything else exits: a full
// table, an index to build, a setter's entry.
func (g *nativeGen) addProp(add, own Label) {
	a := g.a
	poly, polyCheck, exitNear, length := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	// A site that has given up, past an array's length: megaWrite, by the
	// realm's cache of additions, its store addTransition's.
	mega, store := a.NewLabel(), a.NewLabel()
	g.tail = append(g.tail, func() { g.polyOwnStore(poly, own, add, length) }, func() { g.arrayLength(length, mega) })
	indexed, deep := a.NewLabel(), a.NewLabel()
	g.noteMegaEntry(mega)
	g.mega = append(g.mega, func() { g.megaWrite(mega, store, indexed, deep) })
	g.megaIdx = append(g.megaIdx, func() { g.megaWriteIndexed(indexed, deep) })
	// A miss of the entry's shape goes to the probe of the site's entries
	// for other shapes where it has some, and else to an array's length
	// (arrayLength), which no entry holds; both are laid out after every
	// handler. This is before add, which the store before it never falls
	// into, and the early exits share its jump to the exit stub, which
	// keeps set_prop within its 16 bytes and every handler after it where
	// it was.
	a.Bind(polyCheck)
	a.CmpMemImm8(RCX, off("propCache.poly"), 0)
	a.Jcc(CondNE, poly)
	a.Jmp(length)
	a.Bind(exitNear)
	a.Jmp(g.exit)
	a.Bind(add)
	a.Load(R8, RCX, off("propCache.shape"))
	a.CmpMem(R8, RSI, off("Object.shape"), true)
	a.Jcc(CondNE, polyCheck)
	g.addTransition(exitNear, store)
}

// addTransition is addProp's addition once the object is known to be of
// the shape of the entry at RCX: the entry's transition, which a keyed
// store's entry of the object's shape and key takes too (keyedStore). Its
// first checks leave by early, a jump to the exit stub near them.
//
// With store, it binds there its store, the object in RSI, the next shape
// in R8 and the value's address in RDX: megaWrite's addition from the
// realm's cache takes it.
func (g *nativeGen) addTransition(early Label, store ...Label) {
	a := g.a
	p1ok, p2ok, idxok := a.NewLabel(), a.NewLabel(), a.NewLabel()
	shapeOff := off("Object.shape")
	a.Load(R8, RCX, off("propCache.next"))
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, early)
	a.CmpMem(R8, RDI, ncSetterNx, true)
	a.Jcc(CondE, early)
	a.LoadU16(R9, RSI, offObjFlags)
	a.OpImm(And, R9, int32(objExtensible), false)
	a.Jcc(CondE, early)
	a.Load(R9, RCX, off("propCache.p1"))
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, p1ok)
	a.Load(R9, R9, shapeOff)
	a.CmpMem(R9, RCX, off("propCache.s1"), true)
	a.Jcc(CondE, p1ok)
	a.Load(R9, RCX, off("propCache.cell"))
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, g.exit)
	a.LoadU8(R9, R9, offCellValid)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, g.exit)
	a.Bind(p1ok)
	a.Load(R9, RCX, off("propCache.p2"))
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, p2ok)
	a.Load(R9, R9, shapeOff)
	a.CmpMem(R9, RCX, off("propCache.s2"), true)
	a.Jcc(CondNE, g.exit)
	a.Bind(p2ok)
	if len(store) != 0 {
		a.Bind(store[0])
	}
	// Room for the value; a shape of no index past linearScanLimit
	// values is given one by Go.
	a.LoadU32(R9, RSI, off("Object.valn"))
	a.LoadU32(RCX, RSI, off("Object.valc"))
	a.Op(Cmp, R9, RCX, true)
	a.Jcc(CondAE, g.exit)
	a.CmpMemImm8(R8, off("shape.index"), 0)
	a.Jcc(CondNE, idxok)
	a.OpImm(Cmp, R9, linearScanLimit, true)
	a.Jcc(CondAE, g.exit)
	a.Bind(idxok)
	a.Store(RDI, scr(sE), RSI)
	a.Store(RDI, scr(sRC), R8)
	// The value at valn, then valn past it, then the shape.
	a.MovRR(RAX, R9)
	a.ShiftImm(Shl, RAX, 4, true)
	a.AddMem(RAX, RSI, off("Object.valp"))
	a.OpImm(Add, R9, 1, true)
	a.Load(RCX, RDX, 0)
	a.Store(RAX, 0, RCX)
	a.Load(RCX, RDX, 8)
	a.Store32(RSI, off("Object.valn"), R9)
	a.Lea(RAX, RAX, 8)
	g.ptrStore()
	a.Load(RSI, RDI, scr(sE))
	a.Load(RCX, RDI, scr(sRC))
	a.Lea(RAX, RSI, shapeOff)
	g.ptrStore()
	g.next()
}

// ptrTo stores the pointer in RCX at the address in RAX, by ptrStore,
// where the word there differs.
func (g *nativeGen) ptrTo() {
	a := g.a
	same := a.NewLabel()
	a.CmpMem(RCX, RAX, 0, true)
	a.Jcc(CondE, same)
	g.ptrStore()
	a.Bind(same)
}

// call is call_w and call_method_w: a callee the site's cache knows,
// entered as regCallW enters it -- its this, the frame record, the stack
// top and depth -- and run here, its caller's state pushed on the native
// frame stack. Anything regCallW does not answer at once (a leaf, a
// built-in, a generator, a frame that keeps its arguments or reads
// new.target, a first call), a full stack or frame stack, an interrupt
// due, a frame record its last user left set: Go's, by an exit before
// anything is written.
func (g *nativeGen) call() {
	a := g.a
	plainV, method := g.v == plain, g.argsNear
	ok := a.NewLabel()
	start, tmpl, builtin, miss := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(start)

	// e := &calls[C].
	a.MovRR(RCX, RAX)
	a.ShiftImm(Shr, RCX, 48, true)
	a.Load(R9, RDI, ncCC)
	a.CmpMem(RCX, R9, offCCRegCalls+8, true)
	a.Jcc(CondAE, g.ex(1))
	a.MovImm(R8, uint64(sizeE))
	a.Imul(RCX, R8)
	a.AddMem(RCX, R9, offCCRegCalls)
	// The window, its callee the cache's.
	g.decA(RDX)
	a.LeaIdx(RSI, R12, RDX, 1, 0)
	a.Load(R9, RSI, 0)
	a.CmpMem(R9, RDI, ncObjBits, true)
	a.Jcc(CondNE, g.ex(2))
	a.Load(R9, RSI, 8)
	a.CmpMem(R9, RCX, offECallee, true)
	a.Jcc(CondNE, tmpl)
	// A leaf that returns a parameter, a constant or an upvalue first
	// thing: its answer read from the window, the code or the callee's
	// closure, as regCallW and regLeafRun read it, with no frame.
	notLeaf, leafStore := a.NewLabel(), a.NewLabel()
	a.LoadU8(R9, RCX, offEKind)
	a.OpImm(And, R9, regCallLeaf, false)
	a.Jcc(CondE, notLeaf)
	a.Load(R8, RCX, offERC)
	a.LoadU8(R9, R8, offRCLeaf)
	upLeaf := a.NewLabel()
	a.OpImm(Cmp, R9, regLeafCode, false)
	a.Jcc(CondE, upLeaf)
	a.OpImm(Cmp, R9, regLeafArg, false)
	thisLeaf := notLeaf
	if g.leaves() {
		thisLeaf = upLeaf
	}
	a.Jcc(CondB, thisLeaf)
	a.Load(RDX, R8, offRCLeafVal+8)
	a.Load(RCX, R8, offRCLeafVal)
	a.Jcc(CondNE, leafStore)
	// regLeafArg: the parameter where the call gave it, else undefined.
	a.Load(RCX, RDI, ncUndef)
	a.Op(Xor, RDX, RDX, false)
	a.LoadS32(R9, R8, offRCLeafArg)
	// The byte load leaves room for the far binary-leaf branch without
	// moving the following handlers when the assembler shortens jumps.
	a.LoadU8(R8, RBX, 1)
	a.Op(Cmp, R9, R8, true)
	a.Jcc(CondGE, leafStore)
	a.ShiftImm(Shl, R9, 4, true)
	a.Op(Add, R9, RSI, true)
	a.Load(RCX, R9, 32)
	a.Load(RDX, R9, 40)
	a.Bind(leafStore)
	a.MovRR(R9, RCX)
	a.MovRR(R8, RDX)
	g.decB(RDX)
	a.LeaIdx(RAX, R12, RDX, 1, 0)
	g.storeValue()
	// A regLeafCode body that returns an upvalue first thing (leafUp):
	// the callee's upvalue, as regLeafRun reads it.
	a.Bind(upLeaf)
	a.Load(R9, RCX, offECl)
	a.LoadS32(RDX, R8, offRCLeafUp)
	a.OpImm(Sub, RDX, 1, true)
	mathLeaf := notLeaf
	if g.leaves() {
		mathLeaf = a.NewLabel()
		g.after = append(g.after, func() { g.binaryLeaf(mathLeaf, notLeaf) })
	}
	a.Jcc(CondS, mathLeaf)
	a.CmpMem(RDX, R9, offClUpvals+8, true)
	a.Jcc(CondAE, notLeaf)
	a.Load(R9, R9, offClUpvals)
	a.LoadIdx(R9, R9, RDX, 8, 0)
	a.Load(R9, R9, offUpSlot)
	a.Load(RCX, R9, 0)
	a.Load(RDX, R9, 8)
	a.Jmp(leafStore)
	a.Bind(notLeaf)
	// Not a leaf, which goes first: a callee the cache holds entered as it
	// is or with the cache's this, of no mark -- no leaf, no kept
	// arguments, no code of another kind -- the cache's kind its entry:
	// enter's, knowing that much (entFast).
	fast, kinds := a.NewLabel(), a.NewLabel()
	a.LoadU8(R9, RCX, offEKind)
	a.OpImm(Cmp, R9, regCallThis, false)
	a.Jcc(CondE, fast)
	a.OpImm(Cmp, R9, regCallEnter, false)
	a.Jcc(CondNE, kinds)
	jitCall := a.NewLabel()
	a.Bind(fast)
	g.entFast = true
	g.enter(enterCall, jitCall)
	g.entFast = false
	a.Bind(kinds)
	// A callee rhCallW leaves to regCallMiss (regCallOut): one that keeps
	// its arguments, entered here as regEnterW enters it (sEnt), and a
	// leaf Go answers without a frame (regCallLeaf), a pure body or one
	// that reads or writes its this, which a frame here costs less than
	// an exit; its kind the cache's without the marks.
	plain := a.NewLabel()
	a.StoreImm(RDI, scr(sEnt), 0)
	a.LoadU8(R9, RCX, offEKind)
	a.MovRR(R8, R9)
	a.OpImm(And, R8, regCallOut|regCallLeaf, false)
	a.Jcc(CondE, plain)
	a.OpImm(And, R9, ^(regCallOut|regCallLeaf)&0xff, false)
	a.Load(R8, RCX, offERC)
	a.LoadU8(RDX, R8, offRCArgs)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, plain)
	a.StoreImm(RDI, scr(sEnt), 1)
	a.Bind(plain)
	// Entered as it is, with the cache's this, or with an object this.
	a.OpImm(Cmp, R9, regCallEnter, false)
	a.Jcc(CondE, ok)
	a.OpImm(Cmp, R9, regCallThis, false)
	a.Jcc(CondE, ok)
	a.OpImm(Cmp, R9, regCallObjThis, false)
	a.Jcc(CondNE, builtin)
	a.Load(R8, RSI, 16)
	a.CmpMem(R8, RDI, ncObjBits, true)
	a.Jcc(CondNE, g.ex(5))
	a.Bind(ok)
	g.enter(enterCall, jitCall)

	// Another closure of the template of the callee the site cached, as
	// rhCallW's regSameTemplate finds it: a function of the cached one's
	// closureCode, register code and realm, neither bound nor an arrow
	// nor with more of its own (extra), at a site whose kind is the
	// template's. The cache is made the new callee's, the closure stored
	// with the barrier's routine while the collector marks, and the call
	// made again, which the cache now answers; anything else exits, before
	// anything is written. A closure made anew each time its maker runs
	// is called with no exit.
	// Out of line (outOfLine), so that the handler keeps its place.
	g.outOfLine(func() {
		a.Bind(tmpl)
		a.LoadU8(R8, RCX, offEKind)
		a.OpImm(And, R8, int32(^(regCallOut|regCallLeaf)&0xff), false)
		a.OpImm(Cmp, R8, regCallEnter, false)
		a.Jcc(CondB, miss)
		a.OpImm(Cmp, R8, regCallObjThis, false)
		a.Jcc(CondA, miss)
		a.LoadU16(RDX, R9, offObjFlags)
		a.OpImm(And, RDX, int32(objHasData), false)
		a.Jcc(CondE, miss)
		a.Load(RDX, R9, sizeObj+offExtData)
		a.CmpMem(RDX, RDI, ncFuncT, true)
		a.Jcc(CondNE, miss)
		a.Load(RDX, R9, sizeObj+offExtData+8)
		a.LoadU8(R8, RDX, offFDBound)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondNE, miss)
		a.LoadU8(R8, RDX, off("funcData.arrow"))
		a.Op(Test, R8, R8, false)
		a.Jcc(CondNE, miss)
		a.Load(R8, RDX, off("funcData.extra"))
		a.Op(Test, R8, R8, true)
		a.Jcc(CondNE, miss)
		a.Load(RDX, RDX, off("funcData.closure"))
		a.Op(Test, RDX, RDX, true)
		a.Jcc(CondE, miss)
		a.Load(R8, RCX, offECl)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, miss)
		a.Load(RAX, RDX, offClCode)
		a.CmpMem(RAX, R8, offClCode, true)
		a.Jcc(CondNE, miss)
		a.Load(RAX, RDX, off("closure.realm"))
		a.CmpMem(RAX, R8, off("closure.realm"), true)
		a.Jcc(CondNE, miss)
		// Its register code, its closureCode's, the cached one.
		a.Load(RAX, RDX, offClCode)
		a.AddMem(RAX, RDI, ncCCBase)
		a.Load(RAX, RAX, offCCReg)
		a.Op(Test, RAX, RAX, true)
		a.Jcc(CondE, miss)
		a.CmpMem(RAX, RCX, offERC, true)
		a.Jcc(CondNE, miss)
		a.Store(RDI, scr(sE), RCX)
		a.Store(RDI, scr(sV0), RDX)
		a.Lea(RAX, RCX, offECallee)
		a.MovRR(RCX, R9)
		g.ptrTo()
		a.Load(RAX, RDI, scr(sE))
		a.Lea(RAX, RAX, offECl)
		a.Load(RCX, RDI, scr(sV0))
		g.ptrTo()
		a.Load(RAX, RBX, 0)
		a.Jmp(start)
	})

	// A built-in the site cached (regCallNative): Array.prototype.push of
	// one argument is the code's own (push); any other is called in Go
	// with no exit (light).
	light := a.NewLabel()
	a.Bind(builtin)
	a.OpImm(Cmp, R9, regCallNative, false)
	a.Jcc(CondNE, g.ex(4))
	notPush, intrinsic := a.NewLabel(), a.NewLabel()
	g.push(notPush, intrinsic)
	a.Bind(light)
	g.light(ncBuiltinFn)
	g.end = append(g.end, func() {
		a.Bind(intrinsic)
		g.strIntrinsic(notPush, light)
	})
	// Another callee than the cache's, of another template: the exit, its
	// Go function nativeCallMiss (ncMiss), which makes the cache the
	// callee's where the code enters it with a frame and has the call made
	// again.
	// A call of Function.prototype.call whose callee the cache holds
	// (through) goes first. The store after the jump is never run: it
	// keeps the handler the size it was, so that no handler after it
	// moves.
	through := a.NewLabel()
	a.Bind(miss)
	a.Jmp(through)
	a.StoreImm(RDI, ncMiss, 1)
	g.late = append(g.late, func() {
		reflect := a.NewLabel()
		if method && plainV && g.s == nil {
			// call_method_w's way to its built-ins but push, which every
			// such call runs, at its place (amd64BuiltinAt): code never
			// run before it.
			for n := g.builtinFill; n > 0; n -= min(n, 9) {
				a.Nop(min(n, 9))
			}
			g.builtinAt = notPush
		}
		a.Bind(notPush)
		g.genNext(reflect)
		a.Bind(reflect)
		g.reflect(light)
		rest := func() {
			a.Bind(jitCall)
			if g.s == nil {
				g.bridgeCall()
			}
			g.light(ncJITCallFn)
			a.Bind(through)
			g.through()
		}
		if method && plainV && g.s == nil {
			// The rest past every handler, to make the room.
			g.outOfLine(rest)
		} else {
			rest()
		}
	})
}

// through is call_method_w of the realm's Function.prototype.call,
// f.call(t, ...), of f the site's cache holds marked regCallThrough: f
// entered in the window one register on, as call_w enters the callee its
// cache holds -- f its callee, t its this, the arguments after -- with no
// frame of call's, as regCallThrough enters it. RCX is the site's cache
// entry and RSI the window. No this given, a callee the cache does not
// hold, or anything else: the exit to nativeCallMiss, as any other callee
// the cache does not hold.
func (g *nativeGen) through() {
	a := g.a
	miss, ok := a.NewLabel(), a.NewLabel()
	a.LoadU8(R8, RCX, offEKind)
	a.MovRR(R9, R8)
	a.OpImm(And, R9, regCallThrough, false)
	a.Jcc(CondE, miss)
	// The realm running now's call, at the offset the context gives.
	a.Load(RDX, RDI, ncRT)
	a.Load(RDX, RDX, rtRel(0))
	a.AddMem(RDX, RDI, ncCallFn)
	a.Load(RDX, RDX, 0)
	a.CmpMem(RDX, RSI, 8, true)
	a.Jcc(CondNE, miss)
	a.Load(R9, RSI, 16)
	a.CmpMem(R9, RDI, ncObjBits, true)
	a.Jcc(CondNE, miss)
	a.Load(R9, RSI, 24)
	a.CmpMem(R9, RCX, offECallee, true)
	a.Jcc(CondNE, miss)
	a.Load(RAX, RBX, 0)
	a.MovRR(RDX, RAX)
	a.ShiftImm(Shr, RDX, 8, true)
	a.MovZX8(RDX, RDX)
	a.OpImm(Sub, RDX, 1, true)
	a.Jcc(CondL, miss)
	a.Store(RDI, scr(sArgc), RDX)
	// Its kind, the marks none: entered as it is, with an object this, or
	// with the cache's; a built-in called as the site would call it, the
	// instruction one register on and of one argument fewer (nativeBuiltin).
	a.MovRR(R9, R8)
	a.OpImm(And, R9, ^regCallThrough&0xff, false)
	notNative := a.NewLabel()
	a.OpImm(Cmp, R9, regCallNative, false)
	a.Jcc(CondNE, notNative)
	a.OpImm(Add, RAX, 0x10000-0x100, true)
	g.lightW(ncBuiltinFn, true)
	a.Bind(notNative)
	a.OpImm(Cmp, R9, regCallEnter, false)
	a.Jcc(CondE, ok)
	a.OpImm(Cmp, R9, regCallThis, false)
	a.Jcc(CondE, ok)
	a.OpImm(Cmp, R9, regCallObjThis, false)
	a.Jcc(CondNE, miss)
	a.Load(R8, RSI, 32)
	a.CmpMem(R8, RDI, ncObjBits, true)
	a.Jcc(CondNE, miss)
	// A callee that keeps its arguments, entered as regEnterW enters it.
	a.Bind(ok)
	a.Load(R8, RCX, offERC)
	a.LoadU8(RDX, R8, offRCArgs)
	a.Store(RDI, scr(sEnt), RDX)
	a.Lea(RSI, RSI, 16)
	if !g.throughBridges() {
		g.enter(enterThrough, g.exit)
	} else {
		// A callee whose calls go to the JIT: entered by the bridge, as
		// call_w's, where its check lets it, else Go's (the exit).
		jitThrough := a.NewLabel()
		g.enter(enterThrough, jitThrough)
		g.outOfLine(func() {
			a.Bind(jitThrough)
			g.bridgeCallAs(enterThrough)
			a.Jmp(g.exit)
		})
	}
	a.Bind(miss)
	a.StoreImm(RDI, ncMiss, 1)
	a.Jmp(g.exit)
}

// throughBridges says through's callee whose calls go to the JIT is
// entered by the bridge: in the owned variant's handlers, baseline code's
// calls, not plain's, which the interpreter's calls are made by with the
// JIT built in or not, its hot set left as it is.
func (g *nativeGen) throughBridges() bool { return g.s == nil && g.owned }

// enter is the call handler's entry of the callee its site's cache knows,
// RCX the cache's entry, RSI the window, R9 the kind it is entered as and
// the scratch's sEnt whether it keeps its arguments: its frame made as
// regCallW makes it, its frame record written in the two registers below
// its window (record), and its code run. A callee whose calls go to the JIT goes to jitCall.
// A construction's (new_w's, enterNew) is regEnterW's frame of a
// construction: regFrameConstruct, whose return ret makes the
// construction's, its new.target the callee; a super()'s (enterSuper)
// regFrameSuper, its argument count in the scratch's sArgc and its
// new.target in sV1, both nativeSuper's. Either's frame is given the this
// binding in the scratch's sV0 where it is a derived class's, and the
// window's this as the frame's.
func (g *nativeGen) enter(mode int, jitCall Label) {
	a := g.a
	g.farBarrier = true
	defer func() { g.farBarrier = false }()
	noThis, noTop, loop, loopEnd, skip, high := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	// A callee whose calls go to the JIT (closureCode's jitEnters): one
	// with native code, or whose runs spent what was left of its budget,
	// entered by nativeJITCall, called with no exit (light) -- or by the
	// bridge (bridgeTry), whose copy of this goes on past it.
	if !g.bridging && !g.jitting && !g.inPlace {
		a.Load(R8, RCX, offECl)
		a.Load(R8, R8, offClCode)
		a.AddMem(R8, RDI, ncCCBase)
		a.LoadU8(RDX, R8, offCCJITEnters)
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondNE, jitCall)
	}
	a.Store(RDI, scr(sE), RCX)
	a.Store(RDI, scr(sWin), RSI)
	a.Store(RDI, scr(sKind), R9)
	a.Load(R8, RCX, offERC)
	a.Store(RDI, scr(sRC), R8)
	// The arguments where they lie: none past the parameters it keeps,
	// and no new.target.
	if mode == enterSuper || mode == enterThrough || mode == enterApply || mode == enterReflect {
		a.Load(RDX, RDI, scr(sArgc))
	} else {
		a.MovRR(RDX, RAX)
		a.ShiftImm(Shr, RDX, 8, true)
		a.MovZX8(RDX, RDX)
		a.Store(RDI, scr(sArgc), RDX)
	}
	kept := a.NewLabel()
	g.entJump(CondNE, kept)
	a.LoadU16(R9, R8, offRCKeep)
	a.Op(Cmp, RDX, R9, true)
	if g.s == nil {
		// More arguments than the callee keeps: Go's only under
		// WithNodeQuirks, where f.arguments reads those past the
		// parameters (regKeepWindow); nothing else does. Out of line, so
		// that no handler's path moves.
		checkQuirks := a.NewLabel()
		a.Jcc(CondA, checkQuirks)
		g.outOfLine(func() {
			a.Bind(checkQuirks)
			a.Load(R9, RDI, ncRT)
			a.LoadU8(R9, R9, rtRel(off("Runtime.nodeQuirks")))
			a.Op(Test, R9, R9, false)
			a.Jcc(CondNE, g.ex(6))
			a.Jmp(kept)
		})
	} else {
		a.Jcc(CondA, g.ex(6))
	}
	a.Bind(kept)
	if mode == enterCall || mode == enterThrough || mode == enterApply {
		a.LoadU8(R9, R8, offRCNewTarget)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondNE, g.ex(7))
	}
	// The window's base, and the frame's top, in the stack.
	a.Load(R9, RDI, ncRT)
	a.MovRR(RDX, RSI)
	a.Load(RCX, R9, offRtStack)
	a.Op(Sub, RDX, RCX, true)
	a.ShiftImm(Shr, RDX, 4, true)
	a.Store(RDI, scr(sBase), RDX)
	a.LoadS32(RCX, R8, offRCNumRegs)
	a.Op(Add, RCX, RDX, true)
	a.CmpMem(RCX, R9, offRtStack+8, true)
	a.Jcc(CondA, g.ex(8))
	a.Store(RDI, scr(sTop), RCX)
	// The depth, the interrupt budget, the frame record.
	a.Load(RDX, R9, offRtFrameDepth)
	a.CmpMem(RDX, R9, offRtMaxFrames, true)
	a.Jcc(CondGE, g.ex(9))
	a.CmpMemImm8(R9, offRtInterrupt, 1)
	a.Jcc(CondLE, g.ex(10))
	// The bridge's copy makes no frame of the handlers': the callee's code
	// is entered with the frame record alone, as a native caller enters
	// it, the level's frame its own (frameless), which Go makes a frame of
	// the handlers' only where it takes the level over (vm's
	// jitBridgeTake).
	frameless := g.bridging
	if !frameless {
		// The Go frame at the depth: in the block at hand, or in a later
		// one Go has made (otherBlock).
		other, slot := a.NewLabel(), a.NewLabel()
		a.MovRR(RSI, RDX)
		a.Load(R8, R9, offRtFrameBase)
		a.Op(Sub, RSI, R8, true)
		a.CmpMem(RSI, R9, offRtCur+8, true)
		a.Jcc(CondAE, other)
		a.MovImm(R8, uint64(sizeFrame))
		a.Imul(RSI, R8)
		a.AddMem(RSI, R9, offRtCur)
		a.Bind(slot)
		g.late = append(g.late, func() { g.otherBlock(other, slot) })
	}
	// A call's frame that keeps no arguments, whose Go frame Go makes from
	// its record when it needs it (nativeMake): nothing of it read here.
	// A frame that keeps them, a call's other kind, has its Go frame made
	// here (args), as is the rest of what it alone needs -- its arguments
	// kept and its Go frame written: in call_w's handler, out of line in
	// call_method_w's (argsNear), whose built-ins' paths keep their places
	// so; a fast entry has none of it.
	lazy := mode == enterCall || mode == enterThrough || mode == enterApply
	if frameless {
		lazy = false
	}
	args := func(at, back Label, f func()) {
		switch {
		case !lazy:
			f()
		case g.entFast:
		case g.argsNear:
			g.entJump(CondNE, at)
			a.Bind(back)
			g.outOfLineNear(func() {
				a.Bind(at)
				f()
				a.Jmp(back)
			})
		default:
			g.entJump(CondE, back)
			f()
			a.Bind(back)
		}
	}
	if lazy {
		a.Store(RDI, scr(sNF), RSI)
	}
	if frameless {
		// The kept arguments' room on the argument stack, which Go grows.
		noKeep := a.NewLabel()
		g.entJump(CondE, noKeep)
		a.Load(R9, RDI, ncRT)
		a.CmpMemImm8(R9, offRtArgStack, 0)
		a.Jcc(CondE, g.ex(14))
		a.Load(RCX, R9, offRtArgStack+8)
		a.AddMem(RCX, RDI, scr(sArgc))
		a.CmpMem(RCX, R9, offRtArgStack+16, true)
		a.Jcc(CondA, g.ex(14))
		a.Bind(noKeep)
	} else {
		args(a.NewLabel(), a.NewLabel(), func() {
			// What a frame's last user left set: one test of the five words
			// or'd.
			a.Load(R8, RSI, offFThisRef)
			for _, off := range []int32{offFEvalVars, offFWith, offFNative} {
				a.Load(R9, RSI, off)
				a.Op(Or, R8, R9, true)
			}
			a.Op(Test, R8, R8, true)
			a.Jcc(CondNE, g.ex(12))
			a.Store(RDI, scr(sNF), RSI)
			// The arguments an entered frame keeps go on the runtime's
			// argument stack, which must have the room: Go grows it.
			noKeep := a.NewLabel()
			g.entJump(CondE, noKeep)
			a.Load(R9, RDI, ncRT)
			a.CmpMemImm8(R9, offRtArgStack, 0)
			a.Jcc(CondE, g.ex(14))
			a.Load(RCX, R9, offRtArgStack+8)
			a.AddMem(RCX, RDI, scr(sArgc))
			a.CmpMem(RCX, R9, offRtArgStack+16, true)
			a.Jcc(CondA, g.ex(14))
			a.Bind(noKeep)
		})
	}

	// Nothing is written before here.
	//
	// The this the cache gives.
	a.Load(R9, RDI, scr(sKind))
	a.OpImm(Cmp, R9, regCallThis, false)
	a.Jcc(CondNE, noThis)
	a.Load(RCX, RDI, scr(sE))
	a.Load(R8, RCX, offEThis)
	a.Load(R9, RCX, offEThis+8)
	a.Load(RAX, RDI, scr(sWin))
	a.Store(RAX, 16, R8)
	a.Lea(RAX, RAX, 24)
	// The pointer word, where the window does not hold it already.
	a.CmpMem(R9, RAX, 0, true)
	a.Jcc(CondE, noThis)
	a.MovRR(RCX, R9)
	g.ptrStore()
	a.Bind(noThis)
	// The interrupt budget, the stack top.
	a.Load(R9, RDI, ncRT)
	a.DecMem(R9, offRtInterrupt)
	a.Load(RCX, R9, offRtStackTop)
	a.Store(RDI, scr(sSaved), RCX)
	a.Load(RDX, RDI, scr(sTop))
	a.Op(Cmp, RDX, RCX, true)
	a.Jcc(CondLE, noTop)
	a.Store(R9, offRtStackTop, RDX)
	a.CmpMem(RDX, R9, offRtStackHigh, true)
	a.Jcc(CondLE, noTop)
	a.Store(R9, offRtStackHigh, RDX)
	a.Bind(noTop)
	if lazy && !g.entFast {
		at, back := a.NewLabel(), a.NewLabel()
		g.entJump(CondNE, at)
		a.Bind(back)
		g.outOfLineNear(func() {
			a.Bind(at)
			g.keepArgs()
			a.Jmp(back)
		})
	} else if !lazy {
		g.keepArgs()
	}
	// Parameters no argument was given for, and the bindings past them:
	// undefined, from min(argc, params) to params+inits.
	a.Load(R8, RDI, scr(sRC))
	a.LoadS32(RCX, R8, offRCParams)
	a.Load(RDX, RDI, scr(sArgc))
	a.Op(Cmp, RDX, RCX, true)
	from := a.NewLabel()
	a.Jcc(CondGE, from)
	a.MovRR(RCX, RDX)
	a.Bind(from)
	a.LoadS32(R9, R8, offRCParams)
	a.LoadS32(RSI, R8, offRCInits)
	a.Op(Add, R9, RSI, true)
	// i in RCX and the end in R9, kept in the scratch only across a
	// store of a pointer word.
	a.Bind(loop)
	a.Op(Cmp, RCX, R9, true)
	a.Jcc(CondGE, loopEnd)
	a.MovRR(RAX, RCX)
	a.ShiftImm(Shl, RAX, 4, true)
	a.AddMem(RAX, RDI, scr(sWin))
	a.Load(R8, RDI, ncUndef)
	a.Store(RAX, 32, R8)
	a.CmpMemImm8(RAX, 40, 0)
	a.Jcc(CondE, skip)
	a.Store(RDI, scr(sI), RCX)
	a.Store(RDI, scr(sEnd), R9)
	a.Lea(RAX, RAX, 40)
	a.Op(Xor, RCX, RCX, true)
	g.ptrStore()
	a.Load(RCX, RDI, scr(sI))
	a.Load(R9, RDI, scr(sEnd))
	a.Bind(skip)
	a.OpImm(Add, RCX, 1, true)
	a.Jmp(loop)
	a.Bind(loopEnd)
	if frameless {
		g.enterLevel(mode)
		return
	}
	// The depth.
	a.Load(R9, RDI, ncRT)
	a.IncMem(R9, offRtFrameDepth)
	a.Load(RCX, R9, offRtFrameDepth)
	a.CmpMem(RCX, R9, offRtFrameHigh, true)
	a.Jcc(CondLE, high)
	a.Store(R9, offRtFrameHigh, RCX)
	a.Bind(high)
	// A call's Go frame, which Go makes: its kind, no open upvalues and no
	// arguments, which the handlers read. A frame that keeps them, its Go
	// frame whole (args).
	written := a.NewLabel()
	if lazy && !g.entFast && g.argsNear {
		a.Load(RSI, RDI, scr(sNF))
		a.Op(Xor, RCX, RCX, false)
		a.Store(RSI, offFOpenUp+8, RCX)
		a.Store(RSI, offFArgs+8, RCX)
		a.MovImm(RCX, uint64(regFrameCall))
		a.Store8(RSI, offFRegKind, RCX)
		args(a.NewLabel(), written, func() { g.wholeFrame(mode) })
	} else if lazy && !g.entFast {
		full := a.NewLabel()
		g.entJump(CondNE, full)
		a.Load(RSI, RDI, scr(sNF))
		a.Op(Xor, RCX, RCX, false)
		a.Store(RSI, offFOpenUp+8, RCX)
		a.Store(RSI, offFArgs+8, RCX)
		a.MovImm(RCX, uint64(regFrameCall))
		a.Store8(RSI, offFRegKind, RCX)
		a.Jmp(written)
		a.Bind(full)
		g.wholeFrame(mode)
		a.Bind(written)
	} else if lazy {
		a.Load(RSI, RDI, scr(sNF))
		a.Op(Xor, RCX, RCX, false)
		a.Store(RSI, offFOpenUp+8, RCX)
		a.Store(RSI, offFArgs+8, RCX)
		a.MovImm(RCX, uint64(regFrameCall))
		a.Store8(RSI, offFRegKind, RCX)
	}
	if !lazy {
		g.wholeFrame(mode)
	}
	g.record(mode, scr(sWin))
	// The callee's, the top frame's: its window, its closure's caches,
	// constants, epochs and call sites, its code and frame record.
	a.Load(R12, RDI, scr(sWin))
	a.Store(RDI, ncRegs, R12)
	a.Load(RCX, RDI, scr(sE))
	a.Load(R8, RCX, offECl)
	a.Store(RDI, ncCl, R8)
	a.Load(R8, R8, offClCode)
	a.AddMem(R8, RDI, ncCCBase)
	a.Store(RDI, ncCC, R8)
	a.Load(R15, R8, offCCIC)
	a.Store(RDI, ncIC, R15)
	a.Load(R8, RDI, scr(sRC))
	a.Store(RDI, ncRC, R8)
	a.Load(RBX, R8, offRCCode)
	a.Store(RDI, ncCodeBase, RBX)
	a.Load(RCX, RDI, scr(sNF))
	a.Store(RDI, ncNF, RCX)
	// The callee's feedback vector: none yet.
	a.StoreImm(RDI, ncFV, 0)
	// Run it, counted (made).
	a.IncMem(RDI, ncMade)
	g.enterDispatch()
}

// newW is new_w of the constructor its site's cache holds
// (regCallConstruct): its object made by nativeNew, called through callH
// with no exit as closure_w calls nativeClosure, in R[A+1], and the
// constructor entered as call_w enters a callee (enter), its frame a
// construction's. A constructor whose calls go to the JIT, another
// callee, an object nativeNew leaves to Go: Go's (rsNewW), by an exit
// before anything is written but R[A+1], a register of the window.
func (g *nativeGen) newW() {
	a := g.a
	after, done := a.NewLabel(), a.NewLabel()
	g.newSite()
	a.LoadU8(R9, RCX, offEKind)
	a.OpImm(Cmp, R9, regCallConstruct, false)
	a.Jcc(CondNE, g.exit)
	a.Load(R8, RCX, offECl)
	a.Load(R8, R8, offClCode)
	a.AddMem(R8, RDI, ncCCBase)
	a.LoadU8(RDX, R8, offCCJITEnters)
	a.Op(Test, RDX, RDX, false)
	if !g.throughBridges() {
		if g.s == nil {
			// A constructor whose calls go to the JIT (set only in a build
			// with it): the bridge asked before the object is made, a
			// refusal Go's with nothing made, out of line, so that no
			// handler's path moves; entered by the bridge below.
			checkBridge, toJIT := a.NewLabel(), a.NewLabel()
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
				a.Jmp(toJIT)
			})
		} else {
			// A constructor whose calls go to the JIT: Go's.
			a.Jcc(CondNE, g.exit)
		}
	} else {
		// A constructor whose calls go to the JIT: baseline code's (the
		// owned variant's) makes its object first and enters its code by
		// the bridge where its check lets it (below), but one that has no
		// code to enter -- its compile not done, queued in the background
		// -- is Go's before its object is made, as the plain variant's:
		// its object made, the bridge's check would send the construction
		// to Go, which makes its object again.
		toJIT := a.NewLabel()
		a.Jcc(CondE, toJIT)
		a.Load(RDX, R8, ccRel(off("closureCode.jitReg")))
		a.Op(Test, RDX, RDX, true)
		a.Jcc(CondE, g.exit)
		a.CmpMemImm8(RDX, off("jitRegEntry.in"), 0)
		a.Jcc(CondE, g.exit)
		a.CmpMemImm8(RDX, off("jitRegEntry.code"), 0)
		a.Jcc(CondE, g.exit)
		a.Bind(toJIT)
	}
	// nativeNew(regs, w, pc, ctx): the func value in DX.
	a.Store(RDI, ncIP, RBX)
	a.Store(RDI, ncBudget, R11)
	a.LeaLabel(R8, after)
	a.Store(RDI, ncAfter, R8)
	a.MovRR(RBX, RAX)
	a.Load(RCX, RDI, ncIP)
	a.Load(RDX, RDI, ncCodeBase)
	a.Op(Sub, RCX, RDX, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.MovRR(RSI, RDI)
	a.MovRR(RAX, R12)
	a.Load(RDX, RDI, ncNewFn)
	a.JmpMem(RDI, ncCallH)
	a.Bind(after)
	g.reload()
	// 0: Go's; 2: done, a body leafCall answered; 3: the native
	// initializer's to try first (newInit); 1: entered.
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondE, g.exit)
	a.OpImm(Cmp, RAX, 2, true)
	hook, resume := a.NewLabel(), a.NewLabel()
	a.Jcc(CondAE, hook)
	g.after = append(g.after, func() { g.newInit(hook, resume, done) })
	a.Bind(resume)
	a.Load(RAX, RBX, 0)
	g.newSite()
	plain := a.NewLabel()
	a.StoreImm(RDI, scr(sEnt), 0)
	a.Load(R8, RCX, offERC)
	a.LoadU8(RDX, R8, offRCArgs)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, plain)
	a.StoreImm(RDI, scr(sEnt), 1)
	a.Bind(plain)
	a.MovImm(R9, uint64(regCallEnter))
	if !g.throughBridges() && g.s != nil {
		g.enter(enterNew, g.exit)
	} else {
		// A base constructor whose calls go to the JIT, its object made:
		// entered by the bridge, a construction, whose result the level's
		// end makes (contIn's levelEnd); else Go's, by the
		// exit, as before the object was made.
		jitNew := a.NewLabel()
		g.enter(enterNew, jitNew)
		g.outOfLine(func() {
			a.Bind(jitNew)
			g.bridgeCallAs(enterNew)
			if g.throughBridges() {
				// Refused, its object made: counted (JITBridgeNewToGo).
				a.Load(R8, RDI, ncRT)
				a.Load(R8, R8, rtRel(off("Runtime.jit")))
				a.IncMem(R8, off("jitState.bridgeNewToGo"))
			}
			a.Jmp(g.exit)
		})
	}
	a.Bind(done)
	g.next()
}

// wholeFrame writes the Go frame of a frame entered as mode whole -- its
// base, pc 0, no open upvalues, its kind, arguments and new.target, its
// closure and function -- and counts it made (framedUp): every entry's
// but that of a call that keeps no arguments, which Go makes (nativeMake).
func (g *nativeGen) wholeFrame(mode int) {
	a := g.a
	// The frame record: its base, pc 0, no open upvalues, a call's kind;
	// its closure and callee, written where they differ.
	a.Load(RSI, RDI, scr(sNF))
	a.Load(RCX, RDI, scr(sBase))
	a.Store(RSI, offFBase, RCX)
	a.Op(Xor, RCX, RCX, false)
	a.Store32(RSI, offFPC, RCX)
	a.Store(RSI, offFOpenUp+8, RCX)
	a.MovImm(RCX, uint64(regFrameCall))
	a.Store8(RSI, offFRegKind, RCX)
	g.frameArgs()
	if mode == enterNew || mode == enterSuper || mode == enterReflect {
		// A construction's or a super()'s: its kind, its new.target the
		// callee or super()'s, and a derived class's this binding, with
		// the frame's this.
		kind := regFrameConstruct
		if mode == enterSuper {
			kind = regFrameSuper
		}
		a.Load(RSI, RDI, scr(sNF))
		a.MovImm(RCX, uint64(kind))
		a.Store8(RSI, offFRegKind, RCX)
		a.Load(R8, RDI, ncObjBits)
		a.Store(RSI, offFNewTgt, R8)
		if mode == enterSuper || mode == enterReflect {
			a.Load(RCX, RDI, scr(sV1))
		} else {
			a.Load(RCX, RDI, scr(sE))
			a.Load(RCX, RCX, offECallee)
		}
		a.Lea(RAX, RSI, offFNewTgt+8)
		g.ptrTo()
		noRef := a.NewLabel()
		a.CmpMemImm8(RDI, scr(sV0), 0)
		a.Jcc(CondE, noRef)
		a.Load(RSI, RDI, scr(sNF))
		a.Load(RCX, RDI, scr(sV0))
		a.Lea(RAX, RSI, offFThisRef)
		g.ptrStore()
		a.Load(RSI, RDI, scr(sNF))
		a.Load(RDX, RDI, scr(sWin))
		a.Load(R8, RDX, 16)
		a.Store(RSI, offFThis, R8)
		a.Load(RCX, RDX, 24)
		a.Lea(RAX, RSI, offFThis+8)
		g.ptrTo()
		a.Bind(noRef)
	}
	for _, f := range [][2]int32{{offECl, offFCl}, {offECallee, offFCallee}} {
		same := a.NewLabel()
		a.Load(RCX, RDI, scr(sE))
		a.Load(R8, RCX, f[0])
		a.Load(RSI, RDI, scr(sNF))
		a.Lea(RAX, RSI, f[1])
		a.CmpMem(R8, RAX, 0, true)
		a.Jcc(CondE, same)
		a.MovRR(RCX, R8)
		g.ptrStore()
		a.Bind(same)
	}
	g.framedUp()
}

// The entries enter makes.
const (
	enterCall = iota
	enterNew
	enterSuper
	// enterThrough is a call's of Function.prototype.call's callee
	// (through), its argument count in the scratch's sArgc.
	enterThrough
	// enterApply is apply_args's of its target (applyW), its argument
	// count in the scratch's sArgc, its value R[A].
	enterApply
	// enterReflect is a construction's Reflect.construct makes (reflect),
	// its argument count in the scratch's sArgc and its new.target in
	// sV1, nativeReflect's.
	enterReflect
	// enterGen is a generator's step (genStep), whose frame record's
	// closure is the generator's, in the scratch's sE.
	enterGen
)

// reflect is call_w's and call_method_w's call of the realm's
// Reflect.construct, the built-in its site cached: nativeReflect, called
// through callH with no exit, makes the construction's object and its
// window at the stack's top, and the constructor is entered as new_w
// enters one (enter), its new.target the one given. Another built-in, and
// a construction nativeReflect leaves to Go: the built-in's call (light).
func (g *nativeGen) reflect(light Label) {
	a := g.a
	after, done := a.NewLabel(), a.NewLabel()
	a.MovRR(RCX, RAX)
	a.ShiftImm(Shr, RCX, 48, true)
	a.Load(R9, RDI, ncCC)
	a.MovImm(R8, uint64(sizeE))
	a.Imul(RCX, R8)
	a.AddMem(RCX, R9, offCCRegCalls)
	a.Load(R8, RCX, offECallee)
	a.Load(RDX, RDI, ncRT)
	a.Load(RDX, RDX, rtRel(0))
	a.AddMem(RDX, RDI, ncReflect)
	a.CmpMem(R8, RDX, 0, true)
	a.Jcc(CondNE, light)
	a.Store(RDI, ncIP, RBX)
	a.Store(RDI, ncBudget, R11)
	a.LeaLabel(R8, after)
	a.Store(RDI, ncAfter, R8)
	a.MovRR(RBX, RAX)
	a.Load(RCX, RDI, ncIP)
	a.Load(RDX, RDI, ncCodeBase)
	a.Op(Sub, RCX, RDX, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.MovRR(RSI, RDI)
	a.MovRR(RAX, R12)
	a.Load(RDX, RDI, ncReflectFn)
	a.JmpMem(RDI, ncCallH)
	a.Bind(after)
	g.reload()
	a.MovRR(RCX, RAX)
	a.Load(RAX, RBX, 0)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, light)
	a.OpImm(Cmp, RCX, 2, true)
	a.Jcc(CondE, done)
	a.Load(RCX, RDI, scr(sE))
	a.Load(RSI, RDI, scr(sWin))
	a.Load(R8, RCX, offERC)
	a.LoadU8(RDX, R8, offRCArgs)
	a.Store(RDI, scr(sEnt), RDX)
	a.MovImm(R9, uint64(regCallEnter))
	g.enter(enterReflect, g.exit)
	a.Bind(done)
	g.next()
}

// applyW is apply_args, f.apply(this, arguments) by the realm's
// Function.prototype.apply: nativeApply, called through callH with no
// exit, makes f's window at the stack's top and its entry, which is
// entered as call_w enters a callee (enter), its value R[A]. Anything
// nativeApply leaves to Go, and a callee whose calls go to the JIT:
// rsApplyArgs's, by an exit before anything is written but the stack past
// the frame's top.
func (g *nativeGen) applyW() {
	a := g.a
	after := a.NewLabel()
	// A target of no closure -- a built-in, a bound function -- exits at
	// once, nativeApply's to refuse.
	g.decB(RDX)
	g.object(RSI, RDX)
	a.LoadU16(RDX, RSI, offObjFlags)
	a.OpImm(And, RDX, int32(objHasData), false)
	a.Jcc(CondE, g.exit)
	a.Load(RDX, RSI, sizeObj+offExtData)
	a.CmpMem(RDX, RDI, ncFuncT, true)
	a.Jcc(CondNE, g.exit)
	a.Load(RDX, RSI, sizeObj+offExtData+8)
	a.CmpMemImm8(RDX, off("funcData.closure"), 0)
	a.Jcc(CondE, g.exit)
	a.Store(RDI, ncIP, RBX)
	a.Store(RDI, ncBudget, R11)
	a.LeaLabel(R8, after)
	a.Store(RDI, ncAfter, R8)
	a.MovRR(RBX, RAX)
	a.Load(RCX, RDI, ncIP)
	a.Load(RDX, RDI, ncCodeBase)
	a.Op(Sub, RCX, RDX, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.MovRR(RSI, RDI)
	a.MovRR(RAX, R12)
	a.Load(RDX, RDI, ncApplyFn)
	a.JmpMem(RDI, ncCallH)
	a.Bind(after)
	g.reload()
	if g.v == plain {
		// 0: Go's; 3: the native initializer's to try first
		// (applyInit); 1: entered.
		hook, resume := a.NewLabel(), a.NewLabel()
		a.OpImm(Cmp, RAX, 1, false)
		a.Jcc(CondNE, hook)
		g.after = append(g.after, func() { g.applyInit(hook, resume) })
		a.Bind(resume)
	} else {
		a.Op(Test, RAX, RAX, true)
		a.Jcc(CondE, g.exit)
	}
	a.Load(RAX, RBX, 0)
	a.Load(RCX, RDI, scr(sE))
	a.Load(RSI, RDI, scr(sWin))
	a.Load(R8, RCX, offERC)
	a.LoadU8(RDX, R8, offRCArgs)
	a.Store(RDI, scr(sEnt), RDX)
	a.MovImm(R9, uint64(regCallEnter))
	g.enter(enterApply, g.exit)
	if g.s == nil {
		// The continuation of an interpreted caller that takes the value
		// in its register A, apply's, in its handler, its second address
		// before it.
		g.throwPrefix(g.contA)
		g.cont(true, nil)
	}
}

// superW is super_call and super_forward of a derived class's
// constructor: nativeSuper, called through callH with no exit, makes the
// parent constructor's window at the stack's top and its entry, which is
// entered as call_w enters a callee (enter), its frame a super()'s, whose
// return Go ends, binding this (nativeEnd). Anything nativeSuper leaves to
// Go, and a parent whose calls go to the JIT: rhSuperCall's, by an exit
// before anything is written but the stack past the frame's top.
func (g *nativeGen) superW() {
	a := g.a
	after, plain := a.NewLabel(), a.NewLabel()
	a.Store(RDI, ncIP, RBX)
	a.Store(RDI, ncBudget, R11)
	a.LeaLabel(R8, after)
	a.Store(RDI, ncAfter, R8)
	a.MovRR(RBX, RAX)
	a.Load(RCX, RDI, ncIP)
	a.Load(RDX, RDI, ncCodeBase)
	a.Op(Sub, RCX, RDX, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.MovRR(RSI, RDI)
	a.MovRR(RAX, R12)
	a.Load(RDX, RDI, ncSuperFn)
	a.JmpMem(RDI, ncCallH)
	a.Bind(after)
	g.reload()
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondE, g.exit)
	a.Load(RAX, RBX, 0)
	a.Load(RCX, RDI, scr(sE))
	a.Load(RSI, RDI, scr(sWin))
	a.StoreImm(RDI, scr(sEnt), 0)
	a.Load(R8, RCX, offERC)
	a.LoadU8(RDX, R8, offRCArgs)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, plain)
	a.StoreImm(RDI, scr(sEnt), 1)
	a.Bind(plain)
	a.MovImm(R9, uint64(regCallEnter))
	g.enter(enterSuper, g.exit)
}

// newSite puts in RCX new_w's site's cache entry and in RSI its window,
// whose callee is the entry's, or exits.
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
	a.CmpMem(R9, RDI, ncObjBits, true)
	a.Jcc(CondNE, g.exit)
	a.Load(R9, RSI, 8)
	a.CmpMem(R9, RCX, offECallee, true)
	a.Jcc(CondNE, g.exit)
}

// light is call_w's and call_method_w's call of the built-in its site
// cached, made by nativeBuiltin, a Go function of a handler's form,
// called through callH as the exit stub calls a handler and returning
// to the stub's code after its call (exitAfter), which goes on at the pc
// it gives or ends the frame: the exit's protocol but none of its work
// before the call -- no state to make, no count, no handler to look up,
// and no search of the site's cache again in rhCallW. A frame whose
// state Go has not made yet (topOK) exits.
func (g *nativeGen) light(fn int32) { g.lightW(fn, false) }

// lightW is light, the instruction its Go function is given RAX where
// given, not the one at RBX: through's of a built-in, one register on.
func (g *nativeGen) lightW(fn int32, given bool) {
	a := g.a
	a.CmpMemImm8(RDI, ncTopOK, 0)
	a.Jcc(CondE, g.exit)
	a.Store(RDI, ncIP, RBX)
	a.Store(RDI, ncBudget, R11)
	if given {
		a.Load(R8, RBX, 0)
		a.Store(RDI, ncW, R8)
	} else {
		a.Load(RAX, RBX, 0)
		a.Store(RDI, ncW, RAX)
	}
	a.MovRR(RCX, RBX)
	a.Load(RDX, RDI, ncCodeBase)
	a.Op(Sub, RCX, RDX, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.Store(RDI, ncPC, RCX)
	a.Load(RDX, RDI, ncRT)
	a.Store(RDX, offRtBackEdges, R11)
	a.LeaLabel(R8, g.exitAfter)
	a.Store(RDI, ncAfter, R8)
	// nativeBuiltin(st.regs, w, pc, st), or fn's: the func value in DX.
	a.MovRR(RBX, RAX)
	a.Load(RDX, RDI, fn)
	a.Load(RSI, RDI, ncTop)
	a.Load(RAX, RSI, offStRegs)
	a.JmpMem(RDI, ncCallH)
}

// push is call_method_w of Array.prototype.push, the built-in its site
// cached, of one argument, on an array with room for it, as pureElemOp's
// push appends it: the receiver an array an element appended at its
// length is stored in as arrayAppend stores one (appendRoom), the
// argument at elems[len], the length past it, and R[B] the new length. A
// bound function, another count of arguments, a full array or anything
// else goes to light, before anything is written; another built-in, of
// one argument, to other, the funcData in R9 and its elemOp in RDX
// (strIntrinsic). RCX is the site's cache entry, RSI the window, RAX the
// instruction.
func (g *nativeGen) push(light, other Label) {
	a := g.a
	a.MovZX8(RDX, RAX)
	a.OpImm(Cmp, RDX, int32(bytecode.RCallMW), false)
	a.Jcc(CondNE, light)
	a.MovRR(RDX, RAX)
	a.ShiftImm(Shr, RDX, 8, true)
	a.MovZX8(RDX, RDX)
	a.OpImm(Cmp, RDX, 1, false)
	a.Jcc(CondNE, light)
	// The callee: push itself, not bound.
	a.Load(R9, RCX, offECallee)
	a.LoadU16(RDX, R9, offObjFlags)
	a.OpImm(And, RDX, int32(objHasData), false)
	a.Jcc(CondE, light)
	a.Load(RDX, R9, sizeObj+offExtData)
	a.CmpMem(RDX, RDI, ncFuncT, true)
	a.Jcc(CondNE, light)
	a.Load(R9, R9, sizeObj+offExtData+8)
	a.LoadU8(RDX, R9, offFDElemOp)
	a.OpImm(Cmp, RDX, int32(elemPush), false)
	a.Jcc(CondNE, other)
	a.LoadU8(RDX, R9, offFDBound)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, light)
	// The receiver, an array with room.
	a.Load(R9, RSI, 16)
	a.CmpMem(R9, RDI, ncObjBits, true)
	a.Jcc(CondNE, light)
	a.Store(RDI, scr(sWin), RSI)
	a.Load(RSI, RSI, 24)
	g.appendRoom(RSI, RCX, light, light, true)
	// The argument at elems[len], then the length past it.
	a.Lea(R9, RCX, 1)
	a.Store(RDI, scr(sI), R9)
	a.ShiftImm(Shl, RCX, 4, true)
	a.Load(RAX, RSI, sizeObj)
	a.Op(Add, RAX, RCX, true)
	a.Store(RSI, sizeObj+8, R9)
	a.Load(RDX, RDI, scr(sWin))
	a.Load(R9, RDX, 32)
	a.Store(RAX, 0, R9)
	a.Load(RCX, RDX, 40)
	a.Lea(RAX, RAX, 8)
	g.ptrStore()
	// R[B], the new length.
	a.Load(RAX, RBX, 0)
	a.Load(RCX, RDI, scr(sI))
	a.Cvtsi2sd(0, RCX, true)
	g.storeB(0)
}

// ret is ret and ret_undef of a frame the code entered itself: its
// caller's state off the native frame stack, the value in the caller's
// register, and the caller goes on; the upvalues open on it closed first
// (closeUps), as nativeEnd closes them. The base frame's return is Go's.
func (g *nativeGen) ret(undef bool) {
	a := g.a
	noCap, base := a.NewLabel(), a.NewLabel()
	a.CmpMemImm8(RDI, ncDepth, 0)
	a.Jcc(CondE, base)
	// A generator's step ends by genReturn, and a construction's frame
	// as constructed (ctorRet): kinds past the others.
	ctor := a.NewLabel()
	a.Load(RSI, RDI, ncNF)
	a.LoadU8(R8, RSI, offFRegKind)
	a.OpImm(Cmp, R8, regFrameGenStep, false)
	a.Jcc(CondAE, ctor)
	// Upvalues open on the frame are closed here, as nativeEnd closes
	// them: a frame of captured registers, or an entered one's, whose
	// arguments object a sloppy body maps onto its parameters.
	// The closing out of line where the code has its handler's place to
	// keep (ret's continuation in its handler); the test of whether any
	// is open in line, every return of such a frame's.
	closeAt, test := a.NewLabel(), a.NewLabel()
	a.Load(RCX, RDI, ncRC)
	a.LoadS32(R8, RCX, offRCNcap)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondNE, test)
	a.LoadU8(R8, RSI, offFRegKind)
	a.OpImm(Cmp, R8, regFrameEnter, false)
	a.Jcc(CondNE, noCap)
	a.Bind(test)
	a.CmpMemImm8(RSI, offFOpenUp+8, 0)
	a.Jcc(CondNE, closeAt)
	a.Bind(noCap)
	closing := func() {
		a.Bind(closeAt)
		a.StoreImm(RDI, scr(sV0), 0)
		a.StoreImm(RDI, scr(sV1), -1)
		g.closeUps()
		a.Load(RAX, RBX, 0)
		a.Jmp(noCap)
	}
	if g.s == nil {
		g.outOfLine(closing)
	} else {
		g.late = append(g.late, closing)
	}
	// The value, in RAX and RCX, where every tier's return leaves it.
	if undef {
		a.Load(RAX, RDI, ncUndef)
		a.Op(Xor, RCX, RCX, false)
	} else {
		g.decA(RDX)
		a.LoadIdx(RCX, R12, RDX, 1, 8)
		a.LoadIdx(RAX, R12, RDX, 1, 0)
	}
	valued := a.NewLabel()
	a.Bind(valued)
	g.retPop()
	if !undef && g.s == nil {
		// The continuation of an interpreted caller that takes the value
		// in its register B, in ret's handler, every return's; its second
		// address before it.
		g.throwPrefix(g.contB)
		g.cont(false, nil)
	}
	// The base frame's return: its value in the scratch, retDone set, and
	// nativeRun returns it, as runReg would.
	a.Bind(base)
	if undef {
		a.Load(R8, RDI, ncUndef)
		a.Op(Xor, R9, R9, false)
	} else {
		g.decA(RDX)
		a.LoadIdx(R8, R12, RDX, 1, 0)
		a.LoadIdx(R9, R12, RDX, 1, 8)
	}
	a.Store(RDI, scr(sV0), R8)
	a.Store(RDI, scr(sV1), R9)
	a.StoreImm(RDI, ncRetDone, 1)
	a.Jmp(g.exitRet)
	g.late = append(g.late, func() {
		superRet := a.NewLabel()
		a.Bind(ctor)
		a.Jcc(CondE, g.genRet)
		g.ctorRet(undef, valued, superRet)
		a.Bind(superRet)
		g.superRet(undef)
		if !undef && g.s == nil {
			// The other continuations of an interpreted caller, once.
			g.outOfLine(func() {
				a.Align(16)
				g.throwPrefix(g.contSuper)
				g.cont(true, g.superPost)
			})
		}
	})
}

// retPop is ret's end of a frame the code entered, its value in RAX and
// RCX, where every tier's return leaves it (mir's returnTail too): the
// frame closed -- an entered one's arguments given back to the argument
// stack, as regEnterW gives them -- the depth one less, and on at the
// continuation its frame record holds, R8 the window that ended and RSI
// the caller's window, the value as it was, and R9 0: no level of
// optimized code ended (contIn).
func (g *nativeGen) retPop() {
	a := g.a
	// The frame closed; an entered frame's arguments given back to the
	// argument stack, as regEnterW gives them.
	a.Load(RSI, RDI, ncNF)
	a.Load(R9, RDI, ncRT)
	notEnt := a.NewLabel()
	a.LoadU8(R8, RSI, offFRegKind)
	a.OpImm(Cmp, R8, regFrameEnter, false)
	a.Jcc(CondNE, notEnt)
	a.Load(R8, RSI, offFArgs+8)
	a.Load(RDX, R9, offRtArgStack+8)
	a.Op(Sub, RDX, R8, true)
	a.Store(R9, offRtArgStack+8, RDX)
	a.Bind(notEnt)
	a.Op(Xor, R8, R8, false)
	a.Store8(RSI, offFRegKind, R8)
	a.DecMem(R9, offRtFrameDepth)
	g.popDepth()
	// The frame record: the caller's window, in RSI, as every return
	// leaves it (mir's returnTail too), and on at its continuation, which
	// reads the record's call itself (contIn).
	a.MovRR(R8, R12)
	a.Load(RSI, R8, recBase)
	a.Op(Xor, R9, R9, false)
	a.JmpMem(R8, recRet)
}

// otherBlock is the Go frame at the depth in RDX past the runtime's block
// at hand (cur), R9 the context's rt: in its block where Go has made it,
// then back at slot with the frame in RSI; a block Go has not made, Go's
// (an exit). Go's next frame of its own finds the block as it is
// (seekFrameBlock).
func (g *nativeGen) otherBlock(other, slot Label) {
	a := g.a
	a.Bind(other)
	a.MovRR(RSI, RDX)
	a.ShiftImm(Shr, RSI, uint8(frameBlockShift), true)
	a.CmpMem(RSI, R9, offRtFrames+8, true)
	a.Jcc(CondAE, g.ex(11))
	a.MovRR(RSI, RDX)
	g.goFrame(RSI)
	a.Jmp(slot)
}

// framedUp is a frame the code makes whole as it enters it -- every kind
// but a call's -- counted among those Go has made where every one below it
// is (ctx.framed).
func (g *nativeGen) framedUp() {
	a := g.a
	not := a.NewLabel()
	a.Load(R8, RDI, ncDepth)
	a.CmpMem(R8, RDI, ncFramed, true)
	a.Jcc(CondNE, not)
	a.IncMem(RDI, ncFramed)
	a.Bind(not)
}

// popDepth is the depth one less, and the frames Go has made no more than
// it; the top frame's state Go's to make again.
func (g *nativeGen) popDepth() {
	a := g.a
	low := a.NewLabel()
	a.Load(R8, RDI, ncDepth)
	a.OpImm(Sub, R8, 1, true)
	a.Store(RDI, ncDepth, R8)
	a.CmpMem(R8, RDI, ncFramed, true)
	a.Jcc(CondGE, low)
	a.Store(RDI, ncFramed, R8)
	a.Bind(low)
	a.StoreImm(RDI, ncTopOK, 0)
}

// record writes the caller's pc into its Go frame, and the frame record of
// the frame entered as mode, its window at the scratch word win: the
// continuation of the caller its mode's (contB, contA, contSuper), the
// caller's closure (the context's), the call's address and the caller's
// window, each pointer word where it differs; then the depth one more.
//
// For a call a level of optimized code makes (jitting) the pc is the
// call's description's, and RBX, which the record keeps, the start of the
// frame's code (jitSetUp): an address in it, but no call's. No number is
// taken from it: the frame's return goes on in the level's code (jitBack,
// linkBack), and Go ends it by the level's context (vm's jitInEnd, before
// nativePop's pc is read).
func (g *nativeGen) record(mode int, win int32) {
	a := g.a
	// The caller's pc, which a stack trace reads, as rhCallW writes it
	// before runReg.
	if g.jitting {
		// The run's own level's, whose frame this is; a native callee's
		// level's is of the callee's code, and Go gives the run's frame
		// its own call's before it reads it (vm's jitInMakeFrames).
		a.Load(RCX, RDI, off("nativeCtx.jitL"))
		a.Load(RCX, RCX, abi.OffGoState)
		a.LoadU32(RCX, RCX, offGoCallPC)
	} else {
		a.MovRR(RCX, RBX)
		a.OpMem(Sub, RCX, RDI, ncCodeBase, true)
		a.ShiftImm(Shr, RCX, 3, true)
	}
	a.OpImm(Add, RCX, 1, false)
	a.Load(RSI, RDI, ncNF)
	a.Store32(RSI, offFPC, RCX)
	cont := g.contB
	switch mode {
	case enterApply:
		cont = g.contA
	case enterSuper:
		cont = g.contSuper
	}
	a.Load(RSI, RDI, win)
	if g.linking {
		// The level's native call's way back to its continuation
		// (linkIn's linkBack).
		a.LeaLabel(R8, g.linkBackL)
	} else if g.jitting {
		// The level's way back into its code (jitIn's jitBack).
		a.LeaLabel(R8, g.jitBackL)
	} else if g.owned {
		// The caller's continuation in its baseline code.
		a.Load(R8, RDI, ncBLRet)
	} else {
		a.LeaLabel(R8, cont)
	}
	a.Store(RSI, recRet, R8)
	a.Store(RSI, recPC, RBX)
	a.Lea(RAX, RSI, recBase)
	a.MovRR(RCX, R12)
	g.ptrTo()
	a.Load(RSI, RDI, win)
	a.Lea(RAX, RSI, recClos)
	a.Load(RCX, RDI, ncCl)
	g.ptrTo()
	if g.bridging {
		// No frame of the handlers' (enterLevel): their depth as it was.
		return
	}
	a.IncMem(RDI, ncDepth)
	a.StoreImm(RDI, ncTopOK, 0)
}

// enterLevel is enter's end in the bridge's copy (frameless): the frame
// record written, the callee's code entered with it alone, as a native
// caller enters it -- no frame of the handlers', their depth and top frame
// as they were, the runtime's frame depth not raised: the level counts as
// one frame in the bounds its entry makes (bridgeIn) -- R12 its window.
// The native context says what the level's end (contIn's levelEnd) or
// Go's take-over of it (vm's jitBridgeTake) makes of it: the arguments it
// keeps on the argument stack, one more than their count where it keeps
// them (levelKept), whether it is a construction (levelCtor).
func (g *nativeGen) enterLevel(mode int) {
	a := g.a
	g.record(mode, scr(sWin))
	kept := a.NewLabel()
	a.Op(Xor, RCX, RCX, false)
	g.entJump(CondE, kept)
	a.Load(RCX, RDI, scr(sArgc))
	a.Lea(RCX, RCX, 1)
	a.Bind(kept)
	a.Store(RDI, off("nativeCtx.levelKept"), RCX)
	if mode == enterNew {
		a.StoreImm(RDI, off("nativeCtx.levelCtor"), 1)
	} else {
		a.StoreImm(RDI, off("nativeCtx.levelCtor"), 0)
	}
	a.Load(R12, RDI, scr(sWin))
	g.enterDispatch()
}

// cont is an interpreted caller's continuation (contB, contA, contSuper),
// where a return from a frame the code entered goes on, the depth one less:
// the value, the caller's window and its call where it reads them (contIn),
// its state made the top frame's again (callerState), the value stored in
// R[A] where dstA says, else in R[B], post's code, if any, and on past the
// call.
func (g *nativeGen) cont(dstA bool, post func()) {
	a := g.a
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
	a.LeaIdx(RAX, R12, RDX, 1, 0)
	a.Load(RCX, RDI, scr(sV0))
	a.Store(RAX, 0, RCX)
	a.Lea(RAX, RAX, 8)
	a.Load(RCX, RDI, scr(sV1))
	g.ptrTo()
	if post != nil {
		post()
	}
	g.next()
}

// contIn is a continuation's start, from what every return leaves (retPop,
// mir's returnTail): the value in RAX and RCX kept in the scratch's sV0 and
// sV1, where the continuation reads it past the state it makes, which uses
// both; the caller's window, in RSI, in R12; and the record's call, below
// R8, the window that ended, in RBX.
//
// A level of optimized code the handlers entered with no frame of their
// own (enterLevel) returns here too, R9 its context (mir's returnTail;
// the handlers' return leaves it 0) and RDI the context before it: then,
// and only then, the level's end (levelEnd), the native context that
// entered it its context's Native, which goes on at after, past the
// caller's state, which the level left as it was -- the continuation
// binds after right past its callerState. after nil: a continuation no
// such level returns to.
func (g *nativeGen) contIn(after *Label) {
	a := g.a
	in := func() {
		a.Store(RDI, scr(sV0), RAX)
		a.Store(RDI, scr(sV1), RCX)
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
		a.LeaLabel(RCX, state)
		a.Store(RDI, scr(sI), RCX)
		a.LeaLabel(R9, back)
		a.JmpMem(RDI, off("nativeCtx.levelEnd"))
	})
}

// callerState makes the frame whose window is R12 the top frame again, the
// depth already its, R8 the window of the frame that ended, whose record
// holds the frame's closure: its window, its closure's caches and
// constants, its code (the context's rcOff of its closureCode, its reg
// where that is nil), its Go frame and the stack top -- its Go frame the
// runtime's top one, the stack top past its registers; the base frame's,
// at depth 0, from its state, the stack top its run's (baseTop). step is
// how many Go frames the top frame's end popped: a return's one, a
// generator's step's two. R15 is its caches; RAX, RCX, RDX, RSI, R8 and
// R9 are its scratch.
func (g *nativeGen) callerState(step int) {
	a := g.a
	base, have, rcOK := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Store(RDI, ncRegs, R12)
	a.StoreImm(RDI, ncFV, 0)
	a.Load(R9, RDI, ncRT)
	a.CmpMemImm8(RDI, ncDepth, 0)
	a.Jcc(CondE, base)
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
	// The stack top past its registers.
	a.MovRR(RAX, R12)
	a.OpMem(Sub, RAX, R9, offRtStack, true)
	a.ShiftImm(Shr, RAX, 4, true)
	a.LoadS32(RDX, R8, offRCNumRegs)
	a.Op(Add, RAX, RDX, true)
	a.Store(R9, offRtStackTop, RAX)
	// Its Go frame, the runtime's top one: after a return's, the one
	// before the callee's, the context's still, in the callee's block.
	a.Load(RSI, R9, offRtFrameDepth)
	if step == 1 {
		block := a.NewLabel()
		a.MovRR(RDX, RSI)
		a.OpImm(And, RDX, frameBlockSize-1, true)
		a.Jcc(CondE, block)
		a.Load(RSI, RDI, ncNF)
		a.OpImm(Sub, RSI, sizeFrame, true)
		a.Jmp(have)
		a.Bind(block)
	}
	a.OpImm(Sub, RSI, 1, true)
	g.goFrame(RSI)
	a.Jmp(have)
	a.Bind(base)
	a.Load(RAX, RDI, ncBaseTop)
	a.Store(R9, offRtStackTop, RAX)
	a.Load(RDX, RDI, ncSt)
	a.Load(R8, RDX, offStC)
	a.Load(RSI, RDX, offStF)
	a.Load(RCX, RSI, offFCl)
	a.Store(RDI, ncCl, RCX)
	a.Load(RCX, RCX, offClCode)
	a.AddMem(RCX, RDI, ncCCBase)
	a.Bind(have)
	a.Store(RDI, ncCC, RCX)
	a.Load(R15, RCX, offCCIC)
	a.Store(RDI, ncIC, R15)
	a.Store(RDI, ncRC, R8)
	a.Load(RDX, R8, offRCCode)
	a.Store(RDI, ncCodeBase, RDX)
	a.Store(RDI, ncNF, RSI)
}

// goFrame puts in d the address of the runtime's Go frame at the depth in
// d, frames[d/64][d%64] (frameAt), R9 the context's rt, which it leaves
// set; RDX is its scratch.
func (g *nativeGen) goFrame(d Reg) {
	a := g.a
	a.MovRR(RDX, d)
	a.ShiftImm(Shr, RDX, uint8(frameBlockShift), true)
	a.LeaIdx(RDX, RDX, RDX, 2, 0)
	a.ShiftImm(Shl, RDX, 3, true)
	a.AddMem(RDX, R9, offRtFrames)
	a.Load(RDX, RDX, 0)
	a.OpImm(And, d, frameBlockSize-1, true)
	a.ImulImm(d, d, sizeFrame, true)
	a.Op(Add, d, RDX, true)
}

// ctorRet is ret's of a construction's frame (regFrameConstruct), RSI its
// frame record: the upvalues open on it closed, its value what it returns
// where that is an object, its this, register 1, where not, as
// constructWithTarget makes it, and the frame closed as an entered one
// from valued on.
func (g *nativeGen) ctorRet(undef bool, valued, superRet Label) {
	a := g.a
	noCap, this, have, plain := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.OpImm(Cmp, R8, regFrameSuper, false)
	a.Jcc(CondE, superRet)
	// A derived class's, with its this binding: what it returns an
	// object, which its derived_ret has made sure of; anything else Go's
	// to throw for (nativeEnd), before anything is written.
	a.CmpMemImm8(RSI, offFThisRef, 0)
	a.Jcc(CondE, plain)
	if undef {
		a.Jmp(g.exit)
	} else {
		g.decA(RDX)
		a.LoadIdx(R8, R12, RDX, 1, 0)
		a.CmpMem(R8, RDI, ncObjBits, true)
		a.Jcc(CondNE, g.exit)
	}
	a.Bind(plain)
	a.CmpMemImm8(RSI, offFOpenUp+8, 0)
	a.Jcc(CondE, noCap)
	a.StoreImm(RDI, scr(sV0), 0)
	a.StoreImm(RDI, scr(sV1), -1)
	g.closeUps()
	a.Load(RAX, RBX, 0)
	a.Bind(noCap)
	g.endThisRef()
	if !undef {
		g.decA(RDX)
		a.LoadIdx(R8, R12, RDX, 1, 0)
		a.LoadIdx(R9, R12, RDX, 1, 8)
		a.CmpMem(R8, RDI, ncObjBits, true)
		a.Jcc(CondE, have)
	}
	a.Bind(this)
	a.Load(R8, R12, 16)
	a.Load(R9, R12, 24)
	a.Bind(have)
	a.Load(RSI, RDI, ncNF)
	a.MovImm(RCX, uint64(regFrameEnter))
	a.Store8(RSI, offFRegKind, RCX)
	a.MovRR(RAX, R8)
	a.MovRR(RCX, R9)
	a.Jmp(valued)
}

// endThisRef lets go of the top frame's this binding, a derived class's
// constructor's, where it has one, as regEndThisRef does: the runtime's
// cell's object where it is the runtime's cell (cellThis), and the
// frame's binding. RAX is the instruction after it.
func (g *nativeGen) endThisRef() {
	a := g.a
	none, noCell := a.NewLabel(), a.NewLabel()
	a.Load(RSI, RDI, ncNF)
	a.CmpMemImm8(RSI, offFThisRef, 0)
	a.Jcc(CondE, none)
	a.Load(R8, RDI, ncRC)
	a.LoadU8(R9, R8, off("regCode.cellThis"))
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, noCell)
	a.Load(RAX, RSI, offFThisRef)
	a.Load(R8, RDI, ncUndef)
	a.Store(RAX, off("thisBinding.value"), R8)
	a.Lea(RAX, RAX, off("thisBinding.value")+8)
	a.Op(Xor, RCX, RCX, true)
	g.ptrTo()
	a.Bind(noCell)
	a.Load(RSI, RDI, ncNF)
	a.Lea(RAX, RSI, offFThisRef)
	a.Op(Xor, RCX, RCX, true)
	g.ptrStore()
	a.Load(RAX, RBX, 0)
	a.Bind(none)
}

// superRet is ret's of a super()'s frame (regFrameSuper), RSI its frame
// record: the parent's construction ended as a construction's -- its
// upvalues closed, its this binding let go of where it is a derived
// class's -- and the caller's this bound as superBind binds it, to what
// the parent returned where that is an object other than the this it
// was given: its binding's value, its frame record's this, initialized,
// and super_call's R[A] and the caller's register 1 the this
// (regSuperBound). A caller whose this binding is bound already throws:
// Go's, by an exit before anything is written.
func (g *nativeGen) superRet(undef bool) {
	a := g.a
	noCap, have, base := a.NewLabel(), a.NewLabel(), a.NewLabel()
	// The caller's Go frame: the base frame's, or the one below the top's.
	a.CmpMemImm8(RDI, ncDepth, 1)
	a.Jcc(CondE, base)
	a.Load(R9, RDI, ncRT)
	a.Load(R8, R9, offRtFrameDepth)
	a.OpImm(Sub, R8, 2, true)
	g.goFrame(R8)
	a.Jmp(have)
	a.Bind(base)
	a.Load(R8, RDI, ncSt)
	a.Load(R8, R8, offStF)
	a.Bind(have)
	a.Load(R8, R8, offFThisRef)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, g.exit)
	a.LoadU8(R9, R8, off("thisBinding.init"))
	a.Op(Test, R9, R9, false)
	a.Jcc(CondNE, g.exit)
	a.CmpMemImm8(RSI, offFOpenUp+8, 0)
	a.Jcc(CondE, noCap)
	a.StoreImm(RDI, scr(sV0), 0)
	a.StoreImm(RDI, scr(sV1), -1)
	g.closeUps()
	a.Load(RAX, RBX, 0)
	a.Bind(noCap)
	g.endThisRef()
	if undef {
		a.Load(R8, RDI, ncUndef)
		a.Op(Xor, R9, R9, false)
	} else {
		g.decA(RDX)
		a.LoadIdx(R8, R12, RDX, 1, 0)
		a.LoadIdx(R9, R12, RDX, 1, 8)
	}
	a.Load(RSI, RDI, ncNF)
	a.MovImm(RCX, uint64(regFrameEnter))
	a.Store8(RSI, offFRegKind, RCX)
	a.MovRR(RAX, R8)
	a.MovRR(RCX, R9)
	g.retPop()
}

// superPost is super()'s continuation's end, the parent's value stored in
// R[A]: the caller's this bound to what the parent returned, an object
// other than the this it was given, its binding's value and initialized,
// and R[A] and register 1 the this (regSuperBound).
func (g *nativeGen) superPost() {
	a := g.a
	keep := a.NewLabel()
	// The caller's this: what the parent returned, an object other than
	// the this it was given.
	a.Load(RSI, RDI, ncNF)
	a.Load(R8, RDI, scr(sV0))
	a.CmpMem(R8, RDI, ncObjBits, true)
	a.Jcc(CondNE, keep)
	a.Load(RCX, RDI, scr(sV1))
	a.CmpMem(RCX, RSI, offFThis+8, true)
	a.Jcc(CondE, keep)
	a.Store(RSI, offFThis, R8)
	a.Lea(RAX, RSI, offFThis+8)
	g.ptrStore()
	a.Bind(keep)
	// Its binding's value and initialized.
	a.Load(RSI, RDI, ncNF)
	a.Load(RAX, RSI, offFThisRef)
	a.Load(R8, RSI, offFThis)
	a.Store(RAX, off("thisBinding.value"), R8)
	a.Load(RCX, RSI, offFThis+8)
	a.Lea(RAX, RAX, off("thisBinding.value")+8)
	g.ptrTo()
	a.Load(RSI, RDI, ncNF)
	a.Load(RAX, RSI, offFThisRef)
	a.MovImm(RCX, 1)
	a.Store8(RAX, off("thisBinding.init"), RCX)
	// R[A] and register 1 the this.
	for _, dst := range []bool{true, false} {
		a.Load(RAX, RBX, 0)
		if dst {
			g.decA(RDX)
		} else {
			a.MovImm(RDX, 16)
		}
		a.Load(RSI, RDI, ncNF)
		a.Load(R8, RSI, offFThis)
		a.StoreIdx(R12, RDX, 1, 0, R8)
		a.Load(RCX, RSI, offFThis+8)
		a.LeaIdx(RAX, R12, RDX, 1, 8)
		g.ptrTo()
	}
}

// tailTo is tail_call_w's and tail_call_method_w's call once the stack is
// tailCallDepth deep, made by a frame the code entered itself by call_w:
// the frame given to the callee in place, as regTailTo gives it -- the
// arguments moved to the parameters, the rest of the bindings undefined,
// the frame record the callee's -- and the callee's code run in it, its
// caller's state on the native frame stack where call_w put it, so that
// its return goes to the frame's caller. The callee is the one the site's
// cache knows, entered as call_w enters it (regCallEnter, regCallThis),
// whose code may take a frame in place (regCode.tailTo). The frame must
// be call_w's, which has no new.target, with nothing of its own set --
// no this binding, arguments, with or eval scope, or captures open on it
// -- as regTailTo requires. Anything else exits before anything is written: Go gives the
// frame up or makes the call (rhCallWT).
func (g *nativeGen) tailTo() {
	a := g.a
	thisOK, loop, loopEnd, undef, undefEnd, skip, noTop := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.CmpMemImm8(RDI, ncDepth, 0)
	a.Jcc(CondE, g.exit)
	// The frame's Go frame: a call's, keeping no arguments and with no
	// upvalues open on it -- what every entry writes, a lazily made
	// frame's too (enter), and the closure that opens one keeps.
	a.Load(RSI, RDI, ncNF)
	a.LoadU8(R8, RSI, offFRegKind)
	a.OpImm(Cmp, R8, regFrameCall, false)
	a.Jcc(CondNE, g.exit)
	a.Load(R8, RSI, offFArgs+8)
	a.Load(R9, RSI, offFOpenUp+8)
	a.Op(Or, R8, R9, true)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondNE, g.exit)
	// No this binding, with scopes nor eval scope, its fields read only
	// where Go has made the frame (depth <= ctx.framed): a frame past
	// ctx.framed has none, its slot holding what an earlier frame left.
	// Three invariants make that so, which the package's tests check
	// (vm's stacktop_check_test.go, native_maketop_test.go): a this
	// binding is only on a frame of another kind than a call's, which the
	// kind check above stops; with_push, which alone sets the other two,
	// runs where Go has made every frame (nativeTop); and nativeMakeTop,
	// which makes a top frame alone above frames Go has not made, clears
	// all three.
	made := a.NewLabel()
	a.Load(R8, RDI, ncDepth)
	a.CmpMem(R8, RDI, ncFramed, true)
	a.Jcc(CondG, made)
	a.Load(R8, RSI, offFThisRef)
	for _, o := range []int32{offFWith, offFEvalVars} {
		a.Load(R9, RSI, o)
		a.Op(Or, R8, R9, true)
	}
	a.Op(Test, R8, R8, true)
	a.Jcc(CondNE, g.exit)
	a.Bind(made)
	// e := &calls[C], its callee the window's.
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
	a.CmpMem(R9, RDI, ncObjBits, true)
	a.Jcc(CondNE, g.exit)
	a.Load(R9, RSI, 8)
	a.CmpMem(R9, RCX, offECallee, true)
	a.Jcc(CondNE, g.exit)
	// The this: the receiver as it is, or the cache's.
	a.Load(R8, RSI, 16)
	a.Load(R9, RSI, 24)
	a.LoadU8(RDX, RCX, offEKind)
	a.OpImm(Cmp, RDX, regCallEnter, false)
	a.Jcc(CondE, thisOK)
	a.OpImm(Cmp, RDX, regCallThis, false)
	a.Jcc(CondNE, g.exit)
	a.Load(R8, RCX, offEThis)
	a.Load(R9, RCX, offEThis+8)
	a.Bind(thisOK)
	// Its code, taking the frame in place, and the stack's room for it.
	a.Load(RDX, RCX, offERC)
	a.Store(RDI, scr(sE), RCX)
	a.LoadU8(RCX, RDX, offRCTailTo)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, g.exit)
	a.Store(RDI, scr(sWin), RSI)
	a.Store(RDI, scr(sRC), RDX)
	a.Store(RDI, scr(sV0), R8)
	a.Store(RDI, scr(sV1), R9)
	// The frame's window, its base in the stack, as makeOne writes it:
	// the registers', never a Go frame's, which Go may not have made.
	a.Load(RSI, RDI, ncNF)
	a.Load(RCX, RDI, ncRT)
	a.MovRR(R9, R12)
	a.OpMem(Sub, R9, RCX, offRtStack, true)
	a.ShiftImm(Shr, R9, 4, true)
	a.MovRR(RCX, R9)
	a.LoadS32(R9, RDX, offRCNumRegs)
	a.Op(Add, R9, RCX, true)
	a.Load(RCX, RDI, ncRT)
	a.CmpMem(R9, RCX, offRtStack+8, true)
	a.Jcc(CondA, g.exit)
	a.Store(RDI, scr(sTop), R9)
	a.CmpMemImm8(RCX, offRtInterrupt, 1)
	a.Jcc(CondLE, g.exit)
	// The arguments the parameters take: min(argc, params).
	a.MovRR(R8, RAX)
	a.ShiftImm(Shr, R8, 8, true)
	a.MovZX8(R8, R8)
	a.LoadS32(R9, RDX, offRCParams)
	argc := a.NewLabel()
	a.Op(Cmp, R8, R9, true)
	a.Jcc(CondLE, argc)
	a.MovRR(R8, R9)
	a.Bind(argc)
	a.Store(RDI, scr(sArgc), R8)
	if g.owned {
		// Baseline code's call (the owned variant's), which counts its
		// calls itself, past the feedback dispatcher's note: the site
		// noted as one that ran deep (countDeepAMD64), as the
		// dispatcher's own part notes it (feedbackDeepAMD64).
		noSite := a.NewLabel()
		counts := feedbackCounts()
		a.MovRR(RCX, RAX)
		a.ShiftImm(Shr, RCX, 48, true)
		a.OpImm(Add, RCX, 1, true)
		a.Load(R9, RDI, ncCC)
		a.CmpMem(RCX, R9, counts+8, true)
		a.Jcc(CondAE, noSite)
		a.Load(R8, R9, counts)
		a.LeaIdx(R8, R8, RCX, 8, 0)
		countDeepAMD64(a, R8)
		a.Bind(noSite)
	}

	// Nothing is written before here but that note, which holds of the
	// call whatever it goes on to.
	//
	// The run the frame ends here counted, where the context counts
	// runs, as regTickTail counts it: its counts' runs; its work, the
	// call's position plus one (RCX), of the budget's work left, its next
	// call Go's at none; and of the baseline budget's (blLeft), added as a
	// return adds it. The add that overflows has spent it: with the baseline tier
	// alone (blDuePoll 1) the function's next call is Go's, whose check
	// asks for the template's code (jitRegCallTier, blDueOf); beside the
	// optimizing tier, the next check of that tier's asks.
	noTick, noCount, blCount := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(RDX, RDI, ncTickAt)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, noTick)
	a.Load(R9, RDI, ncCC)
	a.Load(R8, RDI, ncCountsAt)
	a.LoadIdx(RCX, R9, R8, 1, 8)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, noCount)
	a.LoadIdx(RCX, R9, R8, 1, 0)
	a.IncMem(RCX, 0)
	a.Bind(noCount)
	blRunWorkAMD64(a)
	a.LoadIdx(R8, R9, RDX, 1, 0)
	a.Op(Sub, R8, RCX, true)
	a.StoreIdx(R9, RDX, 1, 0, R8)
	a.Jcc(CondG, blCount)
	a.MovImm(R8, 1)
	a.Store8(R9, offCCJITEnters, R8)
	a.Bind(blCount)
	a.Load(RDX, RDI, ncBLAt)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, noTick)
	a.LoadIdx(R8, R9, RDX, 1, 0)
	a.Op(Add, R8, RCX, true)
	a.StoreIdx(R9, RDX, 1, 0, R8)
	a.Jcc(CondNO, noTick)
	a.Load(RDX, RDI, ncBLPollAt)
	a.Load(R8, RDI, ncRT)
	a.LoadIdx(RCX, R8, RDX, 1, 0)
	a.OpImm(Cmp, RCX, 1, true)
	a.Jcc(CondNE, noTick)
	a.MovImm(RCX, 1)
	a.Store8(R9, offCCJITEnters, RCX)
	a.Bind(noTick)
	// The arguments moved down to the parameters, in order: each source
	// lies past its destination (the window is the frame's or past it),
	// read before anything at or past it is written.
	a.Op(Xor, RCX, RCX, true)
	a.Bind(loop)
	a.CmpMem(RCX, RDI, scr(sArgc), true)
	a.Jcc(CondGE, loopEnd)
	a.Store(RDI, scr(sI), RCX)
	a.ShiftImm(Shl, RCX, 4, true)
	a.Load(RSI, RDI, scr(sWin))
	a.Op(Add, RSI, RCX, true)
	a.LeaIdx(RAX, R12, RCX, 1, 32)
	a.Load(R8, RSI, 32)
	a.Store(RAX, 0, R8)
	a.Load(RCX, RSI, 40)
	a.Lea(RAX, RAX, 8)
	g.ptrTo()
	a.Load(RCX, RDI, scr(sI))
	a.OpImm(Add, RCX, 1, true)
	a.Jmp(loop)
	a.Bind(loopEnd)
	// Register 0 the callee, 1 the this.
	a.Load(R8, RDI, ncObjBits)
	a.Store(R12, 0, R8)
	a.Load(RCX, RDI, scr(sE))
	a.Load(RCX, RCX, offECallee)
	a.Lea(RAX, R12, 8)
	g.ptrTo()
	a.Load(R8, RDI, scr(sV0))
	a.Store(R12, 16, R8)
	a.Load(RCX, RDI, scr(sV1))
	a.Lea(RAX, R12, 24)
	g.ptrTo()
	// Parameters no argument was given for, and the bindings past them:
	// undefined, from min(argc, params) to params+inits.
	a.Load(RCX, RDI, scr(sArgc))
	a.Load(R8, RDI, scr(sRC))
	a.LoadS32(R9, R8, offRCParams)
	a.LoadS32(RSI, R8, offRCInits)
	a.Op(Add, R9, RSI, true)
	a.Bind(undef)
	a.Op(Cmp, RCX, R9, true)
	a.Jcc(CondGE, undefEnd)
	a.MovRR(RAX, RCX)
	a.ShiftImm(Shl, RAX, 4, true)
	a.Op(Add, RAX, R12, true)
	a.Load(R8, RDI, ncUndef)
	a.Store(RAX, 32, R8)
	a.CmpMemImm8(RAX, 40, 0)
	a.Jcc(CondE, skip)
	a.Store(RDI, scr(sI), RCX)
	a.Store(RDI, scr(sEnd), R9)
	a.Lea(RAX, RAX, 40)
	a.Op(Xor, RCX, RCX, true)
	g.ptrStore()
	a.Load(RCX, RDI, scr(sI))
	a.Load(R9, RDI, scr(sEnd))
	a.Bind(skip)
	a.OpImm(Add, RCX, 1, true)
	a.Jmp(undef)
	a.Bind(undefEnd)
	// The stack's top, the interrupt budget.
	a.Load(R9, RDI, ncRT)
	a.DecMem(R9, offRtInterrupt)
	a.Load(RDX, RDI, scr(sTop))
	a.CmpMem(RDX, R9, offRtStackTop, true)
	a.Jcc(CondLE, noTop)
	a.Store(R9, offRtStackTop, RDX)
	a.CmpMem(RDX, R9, offRtStackHigh, true)
	a.Jcc(CondLE, noTop)
	a.Store(R9, offRtStackHigh, RDX)
	a.Bind(noTop)
	// The Go frame the callee's, a call's, which Go makes from the record
	// and the window when it needs it (nativeMake): the frames Go has made
	// no more than the ones below it.
	low := a.NewLabel()
	a.Load(R8, RDI, ncDepth)
	a.OpImm(Sub, R8, 1, true)
	a.CmpMem(R8, RDI, ncFramed, true)
	a.Jcc(CondGE, low)
	a.Store(RDI, ncFramed, R8)
	a.Bind(low)
	// new.target undefined, where the callee reads it, as call_w's.
	nt := a.NewLabel()
	a.Load(R8, RDI, scr(sRC))
	a.LoadU8(RCX, R8, offRCNewTarget)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, nt)
	a.Load(RSI, RDI, ncNF)
	a.Load(R8, RDI, ncUndef)
	a.Store(RSI, offFNewTgt, R8)
	a.Op(Xor, RCX, RCX, true)
	a.Lea(RAX, RSI, offFNewTgt+8)
	g.ptrTo()
	a.Bind(nt)
	// The callee's code, caches and constants the top frame's; Go makes
	// the frame's state again at its next exit (topOK).
	a.Load(RCX, RDI, scr(sE))
	a.Load(R8, RCX, offECl)
	a.Store(RDI, ncCl, R8)
	a.Load(R8, R8, offClCode)
	a.AddMem(R8, RDI, ncCCBase)
	a.Store(RDI, ncCC, R8)
	a.Load(R15, R8, offCCIC)
	a.Store(RDI, ncIC, R15)
	a.Load(R8, RDI, scr(sRC))
	a.Store(RDI, ncRC, R8)
	a.Load(RBX, R8, offRCCode)
	a.Store(RDI, ncCodeBase, RBX)
	a.StoreImm(RDI, ncFV, 0)
	a.StoreImm(RDI, ncTopOK, 0)
	g.enterDispatch()
}

// pop handles a cached zero-argument method call of Array.prototype.pop
// on a dense array whose last element is its own: the element, taken
// out and replaced by undefined, its pointer word cleared and stored in
// R[B] through the write barrier's routine while the collector marks.
// All checks precede the length change.
func (g *nativeGen) pop(miss Label) {
	a := g.a
	a.LoadU16(RDX, R9, offObjFlags)
	a.OpImm(And, RDX, int32(objHasData), false)
	a.Jcc(CondE, miss)
	a.Load(RDX, R9, sizeObj+offExtData)
	a.CmpMem(RDX, RDI, ncFuncT, true)
	a.Jcc(CondNE, miss)
	a.Load(R9, R9, sizeObj+offExtData+8)
	a.LoadU8(RDX, R9, offFDElemOp)
	a.OpImm(Cmp, RDX, int32(elemPop), false)
	a.Jcc(CondNE, miss)
	a.LoadU8(RDX, R9, offFDBound)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondNE, miss)
	a.Load(R8, RSI, 16)
	a.CmpMem(R8, RDI, ncObjBits, true)
	a.Jcc(CondNE, miss)
	a.Load(R8, RSI, 24)
	a.LoadU8(RDX, R8, offObjClass)
	a.OpImm(Cmp, RDX, int32(ClassArray), false)
	a.Jcc(CondNE, miss)
	want := objHasExt | objArrayLengthWritable
	a.LoadU16(RDX, R8, offObjFlags)
	a.OpImm(And, RDX, int32(want|objHasSparseElements|objSharedElems), false)
	a.OpImm(Cmp, RDX, int32(want), false)
	a.Jcc(CondNE, miss)
	a.Load(RDX, R8, sizeObj+8)
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, miss)
	a.Lea(RDX, RDX, -1)
	a.MovRR(R9, RDX)
	a.ShiftImm(Shl, R9, 4, true)
	a.Load(RCX, R8, sizeObj)
	a.Op(Add, R9, RCX, true)
	a.Load(RCX, R9, 0)
	a.CmpMem(RCX, RDI, ncHole, true)
	a.Jcc(CondE, miss)
	// The element's words kept in the scratch words across the barrier's
	// routine, which the clearing of a pointer word may call.
	a.Store(RDI, scr(sI), RCX)
	a.Load(RCX, R9, 8)
	a.Store(RDI, scr(sWin), RCX)
	a.Load(RCX, RDI, ncUndef)
	a.Store(R9, 0, RCX)
	a.Store(R8, sizeObj+8, RDX)
	cleared := a.NewLabel()
	a.CmpMemImm8(R9, 8, 0)
	a.Jcc(CondE, cleared)
	a.Lea(RAX, R9, 8)
	a.Op(Xor, RCX, RCX, false)
	g.ptrStore()
	a.Bind(cleared)
	// R[B], the element: its pointer word by the barrier's routine too.
	a.Load(RAX, RBX, 0)
	g.decB(RDX)
	a.LeaIdx(RAX, R12, RDX, 1, 0)
	a.Load(R9, RDI, scr(sI))
	a.Load(R8, RDI, scr(sWin))
	g.storeValue()
}

// leaves reports whether the call handlers answer every kind of leaf
// themselves -- a constant's, a binary operation's (binaryLeaf) -- as
// plain's and the owned variant's do; the typed variant's enter those
// callees with a frame.
func (g *nativeGen) leaves() bool { return g.v == plain || g.owned }

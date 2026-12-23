package nativegen

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// armEmit makes arm64's handlers' code for variant v, as nativeEmit makes
// amd64's: position-independent, every address it needs given by the
// context in R25. plain's is the handlers' block
// (native_handlers_arm64.s): the entry, the exit stub and every
// handler, in handlerOps' order. Another variant's is its own handlers
// alone, which reach plain's code through the variant's table, R21, by a
// load into R16 and a jump through it: arm64 has no jump through memory.
func armEmit(v *variant) (*block, error) {
	if v != plain {
		return armEmitWith(&armGen{a: &Asm{}, v: v})
	}
	// Each handler at its place (arm64HandlerAt), as amd64's: emitted
	// again with the NOPs before each that put it there.
	fill := map[bytecode.ROp]int{}
	at := map[bytecode.ROp]int{}
	for op := range 256 {
		if o, ok := arm64HandlerAt[bytecode.ROp(op).String()]; ok {
			at[bytecode.ROp(op)] = o
		}
	}
	for pass := 0; ; pass++ {
		b, err := armEmitWith(&armGen{a: &Asm{}, v: v, fill: fill})
		if err != nil {
			return nil, err
		}
		shift, moved := 0, false
		for _, op := range b.order {
			want, ok := at[op]
			if !ok {
				continue
			}
			if d := want - (b.at[op] + shift); d != 0 {
				fill[op] += d
				shift += d
				moved = true
				if fill[op] < 0 {
					return nil, fmt.Errorf("arm64: %s's handler %d bytes past its place %d (arm64HandlerAt): the code before it has grown, which goes out of line", op, -fill[op], want)
				}
			}
		}
		if !moved {
			return b, nil
		}
		if pass == 8 {
			return nil, fmt.Errorf("arm64: the handlers' places not met after %d passes", pass+1)
		}
	}
}

// ownedARM64 makes the owned variant's handlers (variant.go's owned).
func ownedARM64(v *variant) (*block, error) {
	return armEmitWith(&armGen{a: &Asm{}, v: v, owned: true})
}

// armEmitWith is armEmit's work with g.
func armEmitWith(g *armGen) (*block, error) {
	v := g.v
	a := g.a
	g.exit, g.exitRet, g.exitAfter = a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.genRet, g.genObj = g.exit, g.exit
	if v.has(bytecode.RYield) {
		g.genRet, g.genObj = a.NewLabel(), a.NewLabel()
	}
	g.contB, g.contA, g.contSuper = a.NewLabel(), a.NewLabel(), a.NewLabel()
	labels := map[bytecode.ROp]Label{}
	var order []bytecode.ROp
	h := func(op bytecode.ROp, body func()) {
		if !v.has(op) {
			return
		}
		// What a handler before it no longer takes of its place
		// (arm64HandlerAt): NOPs, never run.
		for n := g.fill[op]; n > 0; n -= 4 {
			a.Data([]byte{0x1f, 0x20, 0x03, 0xd5})
		}
		l := a.NewLabel()
		a.Bind(l)
		labels[op] = l
		order = append(order, op)
		g.op = op
		body()
	}
	var far []bytecode.ROp
	farLabels := map[bytecode.ROp]Label{}
	var missing []bytecode.ROp
	label := func(op bytecode.ROp) Label {
		if l, ok := labels[op]; ok {
			return l
		}
		if v.has(op) {
			missing = append(missing, op)
			return a.NewLabel()
		}
		if l, ok := farLabels[op]; ok {
			return l
		}
		farLabels[op] = a.NewLabel()
		far = append(far, op)
		return farLabels[op]
	}

	if v == plain {
		// The entry, at the code's start: the pinned registers from the
		// context, and the first dispatch.
		g.reload(true)
		g.dispatch()
		g.exitStub()
	}

	extra := func() {
		h(bytecode.RBitOr, func() { g.bitReg(func() { a.Op(Orr, r9, r9, rC, false) }) })
		h(bytecode.RBitXor, func() { g.bitReg(func() { a.Op(Eor, r9, r9, rC, false) }) })
		h(bytecode.RShl, func() { g.bitReg(func() { a.ShiftReg(Lsl, r9, r9, rC, false) }) })
		h(bytecode.RShr, func() { g.bitReg(func() { a.ShiftReg(Asr, r9, r9, rC, false) }) })
		h(bytecode.RUShr, func() {
			g.bitReg(func() { a.ShiftReg(Lsr, r9, r9, rC, false) }, true)
		})
		h(bytecode.RXorI, func() { g.bitImm(func() { a.Op(Eor, r9, r9, rC, false) }) })
		h(bytecode.RUShrI, func() { g.bitImm(func() { a.ShiftReg(Lsr, r9, r9, rC, false) }, true) })
		h(bytecode.RJLe, func() { g.cmp(false, true, ccAE, false) })
		h(bytecode.RJNLe, func() { g.cmp(false, true, ccB, false) })
		h(bytecode.RJGt, func() { g.cmp(false, false, ccA, false) })
	}

	h(bytecode.RNop, func() { g.next() })
	h(bytecode.RMove, func() {
		// Any value: its pointer word by storeValue.
		g.regB(rS)
		g.loadValue(rS)
		g.regA(rW)
		g.storeValue()
	})
	h(bytecode.RLoadConst, func() {
		a.ShiftImm(Lsr, rC, rW, 32, true)
		a.ShiftImm(Lsl, rC, rC, 4, true)
		a.Load(r8, rCtx, ncCC)
		g.addMem(rC, r8, offCCConsts)
		g.loadValue(rC)
		g.regA(rW)
		g.storeValue()
	})
	// The slot a global site remembers, in rC, or an exit.
	siteSlot := func() {
		g.site(rC)
		a.Load(rS, rC, off("propCache.p1"))
		a.LoadS32(rC, rC, off("propCache.idx"))
		a.LoadU32(r8, rS, off("Object.valn"))
		a.Cmp(rC, r8, true)
		a.BCond(HS, g.exit)
		a.ShiftImm(Lsl, rC, rC, 4, true)
		g.addMem(rC, rS, off("Object.valp"))
	}
	// That slot, in rC, while the global epoch is the site's; other
	// otherwise, with the site's epoch in rC and the global one, plus one,
	// in rS.
	globalSlot := func(other Label) {
		a.ShiftImm(Lsr, rC, rW, 48, true)
		a.Load(r8, rCtx, ncCC)
		g.cmpMem(rC, r8, offCCRegEpochs+8)
		a.BCond(HS, g.exit)
		a.ShiftImm(Lsl, rC, rC, 3, true)
		g.addMem(rC, r8, offCCRegEpochs)
		a.Load(rC, rC, 0)
		a.Load(rS, rCtx, ncEpoch)
		a.Load(rS, rS, 0)
		a.AddImm(rS, rS, 1, true)
		a.Cmp(rC, rS, true)
		a.BCond(NE, other)
		siteSlot()
	}
	h(bytecode.RGetGlobal, func() {
		globalSlot(g.exit)
		g.loadValue(rC)
		g.regA(rW)
		g.storeValue()
	})
	h(bytecode.RLoadInt, func() {
		a.ShiftImm(Asr, rC, rW, 32, true)
		a.Scvtf(0, rC, true)
		g.storeA(0)
	})
	h(bytecode.RLoadUndef, func() { a.LoadF(0, rCtx, ncUndef); g.storeA(0) })
	h(bytecode.RLoadNull, func() { a.LoadF(0, rCtx, ncNull); g.storeA(0) })
	h(bytecode.RLoadTrue, func() { a.LoadF(0, rCtx, ncTrue); g.storeA(0) })
	h(bytecode.RLoadFalse, func() { a.LoadF(0, rCtx, ncFalse); g.storeA(0) })
	h(bytecode.RLoadUninit, func() { a.LoadF(0, rCtx, ncUninit); g.storeA(0) })
	h(bytecode.RLoadEmpty, func() {
		a.Load(r9, rCtx, ncStrBits)
		a.Load(r8, rCtx, ncEmptyStr)
		g.regA(rW)
		g.storeValue()
	})
	h(bytecode.RGetUpval, func() {
		a.ShiftImm(Lsr, rC, rW, 32, true)
		g.upval(rS, rC)
		g.loadValue(rS)
		g.regA(rW)
		g.storeValue()
	})
	h(bytecode.RSetUpval, func() {
		g.regA(rD)
		g.loadValue(rD)
		a.ShiftImm(Lsr, rC, rW, 32, true)
		g.upval(rW, rC)
		g.storeValue()
	})
	h(bytecode.RJLtU, func() { g.cmpU(ccA) })
	h(bytecode.RSetGlobal, func() {
		// Written; or, of a constant binding, whose epoch the site has
		// negated (closureCode's regEpochs), compared.
		same := a.NewLabel()
		g.final = append(g.final, func() {
			a.Bind(same)
			a.Op(Adds, rC, rC, rS, true)
			a.BCond(NE, g.exit)
			siteSlot()
			g.loadValue(rC)
			g.regA(rD)
			a.Load(rS, rD, 0)
			a.Cmp(r9, rS, true)
			a.BCond(NE, g.exit)
			a.Load(rS, rD, 8)
			a.Cmp(r8, rS, true)
			a.BCond(NE, g.exit)
			g.next()
		})
		globalSlot(same)
		g.regA(rD)
		g.loadValue(rD)
		a.MovRR(rW, rC)
		g.storeValue()
	})
	// o.n += R[B] and o.n += SB of an own number the site remembers: its
	// word alone written.
	for _, imm := range []bool{false, true} {
		op := bytecode.RAddProp
		if imm {
			op = bytecode.RAddPropI
		}
		h(op, func() {
			g.regA(rD)
			g.object(rS, rD)
			if imm {
				g.immSB(r9)
				a.Scvtf(1, r9, true)
			} else {
				g.regB(rD)
				g.num(1, rD)
			}
			g.site(rC)
			g.ownSlot(rD, rS)
			a.Load(r9, rD, 0)
			a.Cmp(r9, rTag, true)
			a.BCond(HS, g.exit)
			a.FMovToF(0, r9)
			a.FArith(FAdd, 0, 0, 1)
			g.canon(0)
			a.StoreF(rD, 0, 0)
			g.next()
		})
	}
	h(bytecode.RJNLtU, func() { g.cmpU(ccBE) })
	h(bytecode.RJLeU, func() { g.cmpU(ccAE) })
	h(bytecode.RJNLeU, func() { g.cmpU(ccB) })
	h(bytecode.RJEq, func() { g.looseEq(true) })
	h(bytecode.RJNe, func() { g.looseEq(false) })
	h(bytecode.RKeyOfBase, func() {
		// A string, a number or a symbol is its own key.
		key := a.NewLabel()
		g.regC(rS)
		a.Load(r9, rS, 0)
		a.Cmp(r9, rTag, true)
		a.BCond(LO, key)
		g.tagged(r9, g.exit)
		a.CmpImm(rC, int64(KindString), false)
		a.BCond(EQ, key)
		a.CmpImm(rC, int64(KindSymbol), false)
		a.BCond(NE, g.exit)
		a.Bind(key)
		a.Load(r8, rS, 8)
		g.regA(rW)
		g.storeValue()
	})
	h(bytecode.RAdd, func() { g.arith(FAdd, 0) })
	h(bytecode.RSub, func() { g.arith(FSub, 0) })
	h(bytecode.RMul, func() { g.arith(FMul, 0) })
	h(bytecode.RAddI, func() { g.arith(FAdd, 1) })
	h(bytecode.RSubI, func() { g.arith(FSub, 1) })
	h(bytecode.RInc, func() { g.arith(FAdd, 2) })
	h(bytecode.RDec, func() { g.arith(FSub, 2) })
	h(bytecode.RPostInc, func() { g.postStep(FAdd) })
	h(bytecode.RAndI, func() { g.bitImm(func() { a.Op(And, r9, r9, rC, false) }) })
	h(bytecode.ROrI, func() { g.bitImm(func() { a.Op(Orr, r9, r9, rC, false) }) })
	h(bytecode.RShlI, func() { g.bitImm(func() { a.ShiftReg(Lsl, r9, r9, rC, false) }) })
	h(bytecode.RShrI, func() { g.bitImm(func() { a.ShiftReg(Asr, r9, r9, rC, false) }) })
	h(bytecode.RBitAnd, func() { g.bitReg(func() { a.Op(And, r9, r9, rC, false) }) })
	h(bytecode.RJmp, func() {
		a.ShiftImm(Asr, rC, rW, 32, true)
		g.taken(rC)
	})
	// Compares: A op B is FCMP A, B (swap false) or B, A (swap true).
	h(bytecode.RJLt, func() { g.cmp(false, true, ccA, false) })
	h(bytecode.RJNLt, func() { g.cmp(false, true, ccBE, false) })
	h(bytecode.RJNGt, func() { g.cmp(false, false, ccBE, false) })
	h(bytecode.RJGe, func() { g.cmp(false, false, ccAE, false) })
	h(bytecode.RJNGe, func() { g.cmp(false, false, ccB, false) })
	h(bytecode.RJLtI, func() { g.cmp(true, true, ccA, false) })
	h(bytecode.RJNLtI, func() { g.cmp(true, true, ccBE, false) })
	h(bytecode.RJLeI, func() { g.cmp(true, true, ccAE, false) })
	h(bytecode.RJNLeI, func() { g.cmp(true, true, ccB, false) })
	h(bytecode.RJGtI, func() { g.cmp(true, false, ccA, false) })
	h(bytecode.RJNGtI, func() { g.cmp(true, false, ccBE, false) })
	h(bytecode.RJGeI, func() { g.cmp(true, false, ccAE, false) })
	h(bytecode.RJNGeI, func() { g.cmp(true, false, ccB, false) })
	h(bytecode.RJNeI, func() { g.cmp(true, false, ccNE, true) })
	for _, op := range []bytecode.ROp{bytecode.RJmpF, bytecode.RJmpT} {
		jumpIf := op == bytecode.RJmpT
		h(op, func() {
			// ToBoolean of a boolean, an object or a number, else Go's.
			isTrue, isFalse, notBool, notObj := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
			g.regA(rD)
			a.Load(r9, rD, 0)
			g.cmpMem(r9, rCtx, ncTrue)
			a.BCond(NE, notBool)
			a.B(isTrue)
			a.Bind(notBool)
			g.cmpMem(r9, rCtx, ncFalse)
			a.BCond(EQ, isFalse)
			g.cmpMem(r9, rCtx, ncObjBits)
			a.BCond(NE, notObj)
			a.Load(r9, rD, 8)
			a.LoadU16(rC, r9, off("Object.flags"))
			a.TstImm(rC, uint64(objHTMLDDA), false)
			a.BCond(NE, isFalse)
			a.B(isTrue)
			a.Bind(notObj)
			tagged := a.NewLabel()
			a.Cmp(r9, rTag, true)
			a.BCond(HS, tagged)
			a.FMovToF(0, r9)
			a.FMovToF(1, ZR)
			a.FCmp(0, 1)
			a.BCond(VS, isFalse)
			a.BCond(EQ, isFalse)
			a.Bind(isTrue)
			if jumpIf {
				a.ShiftImm(Asr, rC, rW, 32, true)
				g.taken(rC)
				a.Bind(isFalse)
				g.next()
			} else {
				g.next()
				a.Bind(isFalse)
				a.ShiftImm(Asr, rC, rW, 32, true)
				g.taken(rC)
			}
			// undefined and null are false, a string true unless empty;
			// anything else is Go's.
			a.Bind(tagged)
			g.nullish(r9, isFalse)
			g.tagged(r9, g.exit)
			a.CmpImm(rC, int64(KindString), false)
			a.BCond(NE, g.exit)
			a.Load(r9, rD, 8)
			g.cmpMemImm(r9, offStrLen, 0)
			a.BCond(EQ, isFalse)
			a.B(isTrue)
		})
	}
	// == of the immediate SB: a number's, else Go's.
	h(bytecode.RJEqI, func() {
		ne := a.NewLabel()
		g.regA(rD)
		g.num(0, rD)
		g.immSB(rC)
		a.Scvtf(1, rC, true)
		a.FCmp(0, 1)
		a.BCond(NE, ne)
		g.immSC(rC)
		g.taken(rC)
		a.Bind(ne)
		g.next()
	})
	// -x, +x and ~x of a number; anything else, and !x, Go's.
	h(bytecode.RUnary, func() {
		pos, not := a.NewLabel(), a.NewLabel()
		g.regB(rS)
		g.num(0, rS)
		a.Ubfx(r8, rW, 8, 8)
		a.CmpImm(r8, int64(bytecode.OpPos), false)
		a.BCond(EQ, pos)
		a.CmpImm(r8, int64(bytecode.OpToNumeric), false)
		a.BCond(EQ, pos)
		a.CmpImm(r8, int64(bytecode.OpBitNot), false)
		a.BCond(EQ, not)
		a.CmpImm(r8, int64(bytecode.OpNeg), false)
		a.BCond(NE, g.exit)
		a.FNeg(0, 0)
		a.Bind(pos)
		g.canon(0)
		g.storeA(0)
		a.Bind(not)
		g.toInt32(r9, 0)
		a.Mvn(r9, r9, false)
		a.Scvtf(0, r9, false)
		g.storeA(0)
	})
	for _, op := range []bytecode.ROp{bytecode.RJNull, bytecode.RJNotNull} {
		jumpIfNull := op == bytecode.RJNull
		h(op, func() {
			isNull, notNull, notObj := a.NewLabel(), a.NewLabel(), a.NewLabel()
			// Keep the old body and its size: the strict and loose tests
			// share a shorter path after the handlers.
			check := a.NewLabel()
			a.B(check)
			a.AddLsl(rD, rRegs, rD, 4)
			g.after = append(g.after, func() {
				a.Bind(check)
				g.nullJump(isNull, notNull)
			})
			a.Load(r9, rD, 0)
			g.cmpMem(r9, rCtx, ncObjBits)
			a.BCond(NE, notObj)
			a.Load(r9, rD, 8)
			a.LoadU16(rC, r9, off("Object.flags"))
			a.TstImm(rC, uint64(objHTMLDDA), false)
			a.BCond(NE, g.exit)
			a.B(notNull)
			a.Bind(notObj)
			g.tagged(r9, notNull)
			a.CmpImm(rC, int64(KindNull), false)
			a.BCond(EQ, isNull)
			a.CmpImm(rC, int64(KindUndefined), false)
			a.BCond(EQ, isNull)
			a.B(notNull)
			if jumpIfNull {
				a.Bind(notNull)
				g.next()
				a.Bind(isNull)
			} else {
				a.Bind(isNull)
				g.next()
				a.Bind(notNull)
			}
			g.immSC(rC)
			g.taken(rC)
		})
	}
	getProp := func() {
		g.regB(rS)
		g.object(rS, rS)
		g.site(rC)
		// As amd64's: a site that has given up, megaRead's.
		g.megaReadSlot()
		g.loadValue(rC)
		g.regA(rW)
		g.storeValue()
	}
	h(bytecode.RGetMethodW, func() {
		// R[A] = the method, R[A+1] = the receiver: two stores of
		// pointers, the receiver kept across the first. A string's or a
		// number's method is primMethod's.
		prim := a.NewLabel()
		g.regB(rS)
		a.Load(r9, rS, 0)
		g.cmpMem(r9, rCtx, ncObjBits)
		a.BCond(NE, prim)
		a.Load(rS, rS, 8)
		a.Store(rCtx, scr(sV0), rS)
		g.site(rC)
		g.megaReadSlot()
		g.loadValue(rC)
		g.regA(rW)
		a.Store(rW, 0, r9)
		a.AddImm(rW, rW, 8, true)
		a.MovRR(rC, r8)
		g.ptrStore()
		a.Load(rW, rIP, 0)
		g.regA(rW)
		a.AddImm(rW, rW, 16, true)
		a.Load(r9, rCtx, ncObjBits)
		a.Store(rW, 0, r9)
		a.AddImm(rW, rW, 8, true)
		a.Load(rC, rCtx, scr(sV0))
		g.ptrStore()
		g.next()
		a.Bind(prim)
		g.primMethod()
	})
	// === against an immediate: only a number is equal to one.
	h(bytecode.RJSEqI, func() {
		notNum := a.NewLabel()
		g.regA(rD)
		a.Load(r9, rD, 0)
		a.Cmp(r9, rTag, true)
		a.BCond(HS, notNum)
		a.FMovToF(0, r9)
		g.immSB(rC)
		a.Scvtf(1, rC, true)
		a.FCmp(0, 1)
		a.BCond(NE, notNum)
		g.immSC(rC)
		g.taken(rC)
		a.Bind(notNum)
		g.next()
	})
	// === and !== of two numbers, or of two values one of which is
	// undefined, null, a boolean, a symbol or an object, equal only if
	// their words are; two strings by identity, length and flat text.
	for _, op := range []bytecode.ROp{bytecode.RJSEq, bytecode.RJSNe} {
		jumpIfEq := op == bytecode.RJSEq
		h(op, func() {
			eq, ne, words, same := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
			g.regA(rD)
			g.regB(rS)
			a.Load(r9, rD, 0)
			a.Load(r8, rS, 0)
			a.Cmp(r9, rTag, true)
			a.BCond(HS, words)
			a.Cmp(r8, rTag, true)
			a.BCond(HS, words)
			a.FMovToF(0, r9)
			a.FMovToF(1, r8)
			a.FCmp(0, 1)
			a.BCond(NE, ne)
			a.B(eq)
			a.Bind(words)
			// A word kind: tagged, below the BigInts, of a kind in the
			// mask. rW is scratch, the instruction read again after.
			for _, x := range []Reg{r9, r8} {
				notWord := a.NewLabel()
				g.kindIn(x, 1<<KindUndefined|1<<KindNull|1<<KindBool|1<<KindSymbol|1<<KindObject, same, notWord)
				a.Bind(notWord)
			}
			// Two strings: the same one, of different lengths, or two
			// flat ones compared by their text (flatEq); two BigInts held
			// in their Values, equal only if their words are; any other
			// pair Go's.
			nonStr, strs := a.NewLabel(), a.NewLabel()
			for _, x := range []Reg{r9, r8} {
				g.tagged(x, nonStr)
				a.CmpImm(rC, int64(KindString), false)
				a.BCond(NE, nonStr)
			}
			a.B(strs)
			a.Bind(nonStr)
			a.MovImm(rC, shortBigBase)
			a.Cmp(r9, rC, true)
			a.BCond(LO, g.exit)
			a.Cmp(r8, rC, true)
			a.BCond(HS, same)
			a.B(g.exit)
			a.Bind(strs)
			a.Load(rW, rIP, 0)
			a.Load(r9, rD, 8)
			a.Load(r8, rS, 8)
			a.Cmp(r9, r8, true)
			a.BCond(EQ, eq)
			a.Load(rC, r9, offStrLen)
			g.cmpMem(rC, r8, offStrLen)
			a.BCond(NE, ne)
			g.flatEq(eq, ne)
			a.Bind(same)
			a.Load(rW, rIP, 0)
			a.Cmp(r9, r8, true)
			a.BCond(NE, ne)
			a.Load(r9, rD, 8)
			a.Load(r8, rS, 8)
			a.Cmp(r9, r8, true)
			a.BCond(NE, ne)
			a.B(eq)
			if jumpIfEq {
				a.Bind(eq)
				g.immSC(rC)
				g.taken(rC)
				a.Bind(ne)
				g.next()
			} else {
				a.Bind(ne)
				g.immSC(rC)
				g.taken(rC)
				a.Bind(eq)
				g.next()
			}
		})
	}
	h(bytecode.RJSNeI, func() {
		tk := a.NewLabel()
		g.regA(rD)
		a.Load(r9, rD, 0)
		a.Cmp(r9, rTag, true)
		a.BCond(HS, tk)
		a.FMovToF(0, r9)
		g.immSB(rC)
		a.Scvtf(1, rC, true)
		a.FCmp(0, 1)
		a.BCond(NE, tk)
		g.next()
		a.Bind(tk)
		g.immSC(rC)
		g.taken(rC)
	})
	h(bytecode.RGetProp, getProp)
	h(bytecode.RGetMethod, getProp)
	h(bytecode.RSetProp, func() {
		add, own := a.NewLabel(), a.NewLabel()
		g.regA(rD)
		g.object(rS, rD)
		g.regB(rD)
		g.site(rC)
		// The own slot's address in rW, the instruction's last use past.
		a.Load(r8, rC, off("propCache.ownShape"))
		g.cmpMem(r8, rS, off("Object.shape"))
		a.BCond(NE, add)
		a.Bind(own)
		a.LoadS32(rW, rC, off("propCache.idx"))
		a.ShiftImm(Lsl, rW, rW, 4, true)
		g.addMem(rW, rS, off("Object.valp"))
		g.loadValue(rD)
		g.storeValue()
		a.Bind(add)
		g.addProp(own)
	})
	// An element read: a number of a dense array's where the register
	// holds none, any value of one by storeValue, a typed array's.
	getElem := func(miss Label) {
		ref := a.NewLabel()
		a.Load(r9, rC, 0)
		g.cmpMemImm(rC, 8, 0)
		a.BCond(NE, ref)
		g.regA(rD)
		a.Load(rT, rD, 8)
		a.Cbnz(rT, ref, true)
		a.Store(rD, 0, r9)
		g.next()
		a.Bind(ref)
		a.Load(r8, rC, 8)
		g.regA(rW)
		g.storeValue()
		a.Bind(miss)
		big := a.NewLabel()
		g.typedRead(rS, rC, &big)
		g.storeA(0)
		a.Bind(big)
		g.typedBigRead()
	}
	h(bytecode.RGetIndex, func() {
		// A key string a for-in handed out names its index (keyIndex).
		miss, str, have := a.NewLabel(), a.NewLabel(), a.NewLabel()
		g.regB(rS)
		g.object(rS, rS)
		g.regC(r8)
		g.numOr(0, r8, str)
		g.element(rC, rS, 0, objMappedArguments, miss)
		a.Bind(have)
		getElem(miss)
		a.Bind(str)
		g.keyIndex(r8)
		g.dense(rC, rS, objMappedArguments, g.exit)
		a.B(have)
	})
	h(bytecode.RGetIndexI, func() {
		miss := a.NewLabel()
		g.regB(rS)
		g.object(rS, rS)
		a.ShiftImm(Lsr, rC, rW, 48, true)
		g.dense(rC, rS, objMappedArguments, miss)
		getElem(miss)
	})
	h(bytecode.RGetIndexPre, func() {
		// The key stepped by X, a signed byte, then the read at it.
		g.regB(rS)
		g.object(rS, rS)
		g.regC(r8)
		g.num(0, r8)
		a.Sbfx(rC, rW, 8, 8)
		a.Scvtf(1, rC, true)
		a.FArith(FAdd, 1, 1, 0)
		g.element(rC, rS, 1, objMappedArguments, g.exit)
		g.cmpMemImm(rC, 8, 0)
		a.BCond(NE, g.exit)
		g.regA(rD)
		g.noRef(rD)
		g.regC(r8)
		a.StoreF(r8, 0, 1)
		a.Load(r9, rC, 0)
		a.Store(rD, 0, r9)
		g.next()
	})
	h(bytecode.RGetIndexPost, func() {
		g.regB(rS)
		g.object(rS, rS)
		g.regC(r8)
		g.num(0, r8)
		g.element(rC, rS, 0, objMappedArguments, g.exit)
		g.cmpMemImm(rC, 8, 0)
		a.BCond(NE, g.exit)
		g.regA(rD)
		g.noRef(rD)
		// The key stepped by X, a signed byte.
		a.Sbfx(rS, rW, 8, 8)
		a.Scvtf(1, rS, true)
		a.FArith(FAdd, 1, 1, 0)
		a.StoreF(r8, 0, 1)
		a.Load(r9, rC, 0)
		a.Store(rD, 0, r9)
		g.next()
	})
	// An element write: any value over a dense array's element, a number
	// to a typed array.
	setElem := func(miss Label) {
		// Any value over a dense array's element, its pointer word by
		// storeValue.
		g.regC(r8)
		g.loadValue(r8)
		a.MovRR(rW, rC)
		g.storeValue()
		a.Bind(miss)
		bigW, typed := a.NewLabel(), a.NewLabel()
		g.arrayAppend(rS, rC, typed)
		a.Bind(typed)
		g.regC(r8)
		g.numOr(1, r8, bigW)
		g.typedWrite(rS, rC)
		g.next()
		a.Bind(bigW)
		g.typedBigWrite(rS, rC)
		g.next()
	}
	// A key that is no number: a string stored by the site's keyed store
	// cache (keyedStore), laid out after every handler, as amd64's.
	keyed := a.NewLabel()
	h(bytecode.RSetIndex, func() {
		miss := a.NewLabel()
		g.tail = append(g.tail, func() {
			a.Bind(keyed)
			g.keyedStore()
		})
		g.regA(rD)
		g.object(rS, rD)
		g.regB(r8)
		g.numOr(0, r8, keyed)
		g.element(rC, rS, 0, objMappedArguments|objSharedElems, miss)
		setElem(miss)
	})
	h(bytecode.RSetIndexI, func() {
		miss := a.NewLabel()
		g.regA(rD)
		g.object(rS, rD)
		a.Ubfx(rC, rW, 32, 16)
		g.dense(rC, rS, objMappedArguments|objSharedElems, miss)
		setElem(miss)
	})
	h(bytecode.RTypeof, func() {
		// typeof's string, the runtime's (typeofStrs) where it has made
		// it: of a number, a primitive, an object but a proxy and
		// document.all's kind.
		g.regB(rS)
		g.typeIndex(rS)
		a.Load(r8, rCtx, ncTypeofs)
		a.LoadIdx(r8, r8, rC, true)
		a.Cbz(r8, g.exit, true)
		a.Load(r9, rCtx, ncStrBits)
		g.regA(rW)
		g.storeValue()
	})
	h(bytecode.RIn, func() {
		// R[A] = R[B] in R[C]: a string key's answer the realm's in
		// cache remembers of an object's layout and chain (hasCached);
		// anything else Go's, which fills the cache.
		found, index := a.NewLabel(), a.NewLabel()
		g.regC(rS)
		g.object(rS, rS)
		g.regB(rD)
		a.Load(r9, rD, 0)
		a.Cmp(r9, rTag, true)
		a.BCond(LO, index)
		g.kindIs(r9, KindString)
		a.Load(r8, rD, 8)
		a.LoadU16(rC, rS, offObjFlags)
		a.TstImm(rC, uint64(objPolyProto), false)
		a.BCond(NE, g.exit)
		a.Load(r9, rS, offObjShape)
		a.Cbz(r9, g.exit, true)
		// The cache of the realm running now, the Runtime's first word,
		// at the offset the context gives (ncHas).
		a.Load(rC, rCtx, ncRT)
		a.Load(rC, rC, rtRel(0))
		g.addMem(rC, rCtx, ncHas)
		a.Load(rC, rC, 0)
		a.Cbz(rC, g.exit, true)
		// The set: ((key>>4) ^ (layout>>4)) * hasCacheMul, its top bits,
		// of hasCacheWays entries, the newest first; rW, the instruction,
		// read again after.
		a.ShiftImm(Lsr, rD, r8, 4, true)
		a.ShiftImm(Lsr, rW, r9, 4, true)
		a.Op(Eor, rD, rD, rW, true)
		a.MovImm(rW, hasCacheMul)
		a.Mul(rD, rD, rW)
		a.ShiftImm(Lsr, rD, rD, 64-hasCacheBits+hasCacheWaysLog, true)
		a.MovImm(rW, uint64(hasCacheWays*sizeH))
		a.Mul(rD, rD, rW)
		a.Op(Add, rC, rC, rD, true)
		for i := int32(0); i < hasCacheWays; i++ {
			next := a.NewLabel()
			e := i * sizeH
			g.cmpMem(r8, rC, e+offHKey)
			a.BCond(NE, next)
			g.cmpMem(r9, rC, e+offHShape)
			a.BCond(NE, next)
			a.Load(rW, rC, e+offHCell)
			a.LoadU8(rW, rW, offCellValid)
			a.Cbz(rW, next, false)
			a.Load(rW, r9, offShapeProto)
			g.cmpMem(rW, rC, e+offHProto)
			a.BCond(NE, next)
			a.LoadU8(rD, rC, e+offHHas)
			a.B(found)
			a.Bind(next)
		}
		a.B(g.exit)
		a.Bind(found)
		store := a.NewLabel()
		a.LoadF(0, rCtx, ncFalse)
		a.Cbz(rD, store, false)
		a.LoadF(0, rCtx, ncTrue)
		a.Bind(store)
		a.Load(rW, rIP, 0)
		g.storeA(0)
		// A number key, an index an atom holds, as amd64's.
		yes, no, loop, noElems := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		a.Bind(index)
		a.FMovToF(0, r9)
		a.Fcvtzs(rC, 0)
		a.CmpImm(rC, 0, true)
		a.BCond(LT, g.exit)
		a.MovImm(rD, uint64(atomIndexTag))
		a.Cmp(rC, rD, true)
		a.BCond(HS, g.exit)
		a.Scvtf(1, rC, true)
		a.FCmp(0, 1)
		a.BCond(NE, g.exit)
		a.MovRR(r8, rS)
		a.Bind(loop)
		a.LoadU8(rD, r8, offObjClass)
		a.CmpImm(rD, int64(ClassArray), false)
		a.BCond(HI, g.exit)
		a.LoadU16(rD, r8, offObjFlags)
		a.TstImm(rD, uint64(objPolyProto), false)
		a.BCond(NE, g.exit)
		a.TstImm(rD, uint64(objHasExt), false)
		a.BCond(EQ, noElems)
		g.cmpMem(rC, r8, sizeObj+8)
		a.BCond(HS, noElems)
		a.Load(r9, r8, sizeObj)
		a.AddLsl(r9, r9, rC, 4)
		a.Load(r9, r9, 0)
		g.cmpMem(r9, rCtx, ncHole)
		a.BCond(NE, yes)
		a.Bind(noElems)
		g.noIndexKeys(r8)
		a.Load(r8, r8, offObjShape)
		a.Cbz(r8, no, true)
		a.Load(r8, r8, offShapeProto)
		a.Cbz(r8, no, true)
		a.B(loop)
		a.Bind(yes)
		a.MovImm(rD, 1)
		a.B(found)
		a.Bind(no)
		a.MovImm(rD, 0)
		a.B(found)
	})
	h(bytecode.RGetLength, func() {
		// An array's length but a sparse one's, a string's; a function's
		// is ownLength's.
		str, num, fn, word := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
		g.regB(rS)
		a.Load(r9, rS, 0)
		a.Load(r8, rS, 8)
		g.cmpMem(r9, rCtx, ncObjBits)
		a.BCond(NE, str)
		a.LoadU8(rC, r8, offObjClass)
		a.CmpImm(rC, int64(ClassArray), false)
		a.BCond(NE, fn)
		a.LoadU16(rC, r8, offObjFlags)
		a.AndImm(rC, rC, uint64(objHasSparseElements|objHasExt), false)
		a.CmpImm(rC, int64(objHasExt), false)
		a.BCond(NE, g.exit)
		a.Load(rC, r8, sizeObj+8)
		a.B(num)
		a.Bind(str)
		g.kindIs(r9, KindString)
		a.Load(rC, r8, offStrLen)
		a.Bind(num)
		a.Scvtf(0, rC, true)
		a.Bind(word)
		g.storeA(0)
		g.final = append(g.final, func() { g.ownLength(fn, num, word) })
	})
	{
		h(bytecode.RCallW, g.call)
		h(bytecode.RCallMW, g.call)
		h(bytecode.RRet, func() { g.ret(false) })
		h(bytecode.RRetUndef, func() { g.ret(true) })
	}
	// The bitwise operations and the compares of no kernel's, after the
	// others.
	extra()
	// What came later goes last, as on amd64.
	h(bytecode.RPostDec, func() { g.postStep(FSub) })
	genStep, mapStep := a.NewLabel(), a.NewLabel()
	h(bytecode.RIterNext, func() {
		// A for-of's step over a dense array by the intrinsic iterator
		// (iterState.arr): its next element but a hole, the cursor's
		// index stepped; over a generator, genStep's (arm64_gen.go).
		// A Map or Set iterator's keys and values are mapStep's.
		g.regB(rS)
		g.object(rS, rS)
		a.LoadU8(rC, rS, offObjClass)
		a.CmpImm(rC, int64(ClassCursor), false)
		a.BCond(NE, g.exit)
		a.LoadU8(rC, rS, offItDone)
		a.Cbnz(rC, g.exit, false)
		a.Load(r8, rS, offItArr)
		a.Cbz(r8, genStep, true)
		a.Load(rC, rS, offItIdx)
		// Past the end of an array of no sparse elements, its length: the
		// cursor done and the loop left, as iterNext leaves it.
		end := a.NewLabel()
		a.LoadU16(rD, r8, offObjFlags)
		a.AndImm(rD, rD, uint64(objHasExt|objHasSparseElements), false)
		a.CmpImm(rD, int64(objHasExt), false)
		a.BCond(NE, g.exit)
		g.cmpMem(rC, r8, sizeObj+8)
		a.BCond(HS, end)
		g.dense(rC, r8, 0, g.exit)
		g.incMem(rS, offItIdx, 1)
		g.loadValue(rC)
		g.regA(rW)
		g.storeValue()
		a.Bind(end)
		a.MovImm(rC, 1)
		a.Store8(rS, offItDone, rC)
		g.immSC(rC)
		g.taken(rC)
	})
	// A call in tail position while the stack is shallow is call_w's or
	// call_method_w's (rhCallWT); deeper, the frame given to the callee in
	// place (tailTo), or Go's.
	tailIn := a.NewLabel()
	for i, op := range []bytecode.ROp{bytecode.RCallWT, bytecode.RCallMWT} {
		h(op, func() {
			a.Load(r9, rCtx, ncRT)
			a.Load(rC, r9, offRtFrameDepth)
			a.CmpImm(rC, int64(tailCallDepth), true)
			a.BCond(GE, tailIn)
			a.B(label(bytecode.RCallW))
			if i == 0 {
				a.Bind(tailIn)
				g.tailTo()
			}
		})
	}
	h(bytecode.RCharCodeAt, func() {
		// s.charCodeAt(i) of a flat string, the method the built-in read
		// from the realm's cache of String.prototype's properties and i a
		// number, as regCharCodeAt reads it; a rope, the code units of a
		// string not ASCII not made yet, anything else Go's.
		g.regB(rS)
		a.Load(r9, rS, 0)
		g.kindIs(r9, KindString)
		a.Load(rS, rS, 8)
		a.Store(rCtx, scr(sV0), rS)
		a.Load(rD, rCtx, ncRT)
		a.Load(rD, rD, rtRel(0))
		a.Load(r8, rCtx, ncProtoStr)
		a.LoadIdx(r8, rD, r8, false)
		a.Cbz(r8, g.exit, true)
		g.primSlot()
		// The built-in itself, not bound.
		a.Load(r9, rC, 0)
		g.cmpMem(r9, rCtx, ncObjBits)
		a.BCond(NE, g.exit)
		a.Load(r9, rC, 8)
		a.LoadU16(rD, r9, offObjFlags)
		a.TstImm(rD, uint64(objHasData), false)
		a.BCond(EQ, g.exit)
		a.Load(rD, r9, sizeObj+offExtData)
		g.cmpMem(rD, rCtx, ncFuncT)
		a.BCond(NE, g.exit)
		a.Load(r9, r9, sizeObj+offExtData+8)
		a.LoadU8(rD, r9, offFDElemOp)
		a.CmpImm(rD, int64(elemStrCharCodeAt), false)
		a.BCond(NE, g.exit)
		a.LoadU8(rD, r9, offFDBound)
		a.Cbnz(rD, g.exit, false)
		// The position, NaN as 0, truncated: one below the length, or NaN.
		g.regX(rD)
		g.num(0, rD)
		g.charCodeUnit(g.exit, g.storeA)
	})
	// o[k] += v of a dense array's number element, as amd64's: the object
	// in rS, the value in D1, the key in D0 or rC.
	elemAdd := func() {
		a.Load(r9, rC, 0)
		a.Cmp(r9, rTag, true)
		a.BCond(HS, g.exit)
		a.FMovToF(0, r9)
		a.FArith(FAdd, 0, 0, 1)
		g.canon(0)
		a.StoreF(rC, 0, 0)
		g.next()
	}
	elemMask := objMappedArguments | objSharedElems
	h(bytecode.RAddIndex, func() {
		g.regA(rD)
		g.object(rS, rD)
		g.regC(rD)
		g.num(1, rD)
		g.regB(r8)
		g.num(0, r8)
		g.element(rC, rS, 0, elemMask, g.exit)
		elemAdd()
	})
	h(bytecode.RAddIndexK, func() {
		g.regA(rD)
		g.object(rS, rD)
		g.regB(rD)
		g.num(1, rD)
		a.ShiftImm(Lsr, rC, rW, 48, true)
		g.dense(rC, rS, elemMask, g.exit)
		elemAdd()
	})
	h(bytecode.RAddIndexI, func() {
		g.regA(rD)
		g.object(rS, rD)
		g.immSC(r9)
		a.Scvtf(1, r9, true)
		g.regB(r8)
		g.num(0, r8)
		g.element(rC, rS, 0, elemMask, g.exit)
		elemAdd()
	})
	// A private member by its cache site, as amd64's: privSlot puts the
	// slot's address in rD, the object in rS; anything else exits.
	privSlot := func() {
		a.Load(r8, rCtx, ncRC)
		a.Load(r8, r8, offRCAux)
		a.Cbz(r8, g.exit, true)
		a.Load(r9, rCtx, ncCodeBase)
		a.Op(Sub, rC, rIP, r9, true)
		a.ShiftImm(Lsr, rC, rC, 1, true)
		a.Op(Add, r8, r8, rC, true)
		a.LoadU32(rC, r8, 0)
		a.ShiftImm(Lsr, rC, rC, 16, false)
		a.Cbz(rC, g.exit, false)
		a.MovImm(rT, uint64(size("propCache")))
		a.Mul(rC, rC, rT)
		a.Op(Add, rC, rC, rIC, true)
		g.ownSlot(rD, rS)
		g.regC(r8)
		a.Load(r9, r8, 0)
		a.MovImm(rT, tagBase|uint64(KindSymbol))
		a.Cmp(r9, rT, true)
		a.BCond(NE, g.exit)
		a.Load(r9, r8, 8)
		a.Load(r8, r9, offSymAtoms)
		a.Load(rJ, rCtx, ncRT)
		g.cmpMem(r8, rJ, offRtAtoms)
		a.BCond(NE, g.exit)
		a.LoadU32(r8, r9, offSymAtom)
		a.Load(r9, rS, off("Object.shape"))
		a.Load(r9, r9, off("shape.keys"))
		a.LoadS32(rT, rC, off("propCache.idx"))
		a.MovImm(rJ, uint64(size("propKey")))
		a.Mul(rT, rT, rJ)
		a.Op(Add, r9, r9, rT, true)
		a.LoadU32(rT, r9, off("propKey.key"))
		a.Cmp(r8, rT, false)
		a.BCond(NE, g.exit)
	}
	h(bytecode.RGetPrivate, func() {
		g.regB(rD)
		g.object(rS, rD)
		privSlot()
		a.Load(r9, rD, 0)
		a.Load(r8, rD, 8)
		g.regA(rW)
		g.storeValue()
	})
	h(bytecode.RSetPrivate, func() {
		g.regA(rD)
		g.object(rS, rD)
		privSlot()
		g.regB(r8)
		a.Load(r9, r8, 0)
		a.Load(r8, r8, 8)
		a.MovRR(rW, rD)
		g.storeValue()
	})
	// A generator's yield in a frame iter_next entered, and that step,
	// after it (arm64_gen.go).
	h(bytecode.RYield, func() {
		g.genYield()
		a.Bind(genStep)
		g.genStep(mapStep)
		g.outOfLine(func() {
			a.Bind(g.genRet)
			g.genReturn()
		})
	})
	// Closures and the upvalues they capture (arm64_closure.go).
	h(bytecode.RCloseRegs, g.closeRegs)
	h(bytecode.RClosureW, g.closureW)
	// A switch's case found by its table (arm64_switch.go).
	h(bytecode.RSwitch, g.switchW)
	// A division or a remainder of numbers (arm64_bin.go).
	h(bytecode.RBin, g.bin)
	// str_freeze, as amd64's.
	h(bytecode.RNewObjectLit, g.litCall)
	h(bytecode.RNewArrayE, g.litCall)
	h(bytecode.RStrFreeze, func() {
		done := a.NewLabel()
		g.regA(rD)
		a.Load(r9, rD, 0)
		a.Op(Eor, rC, r9, rTag, true)
		a.ShiftImm(Lsr, rC, rC, 16, true)
		a.Cbnz(rC, done, true)
		a.Ubfx(rC, r9, 0, 8)
		a.CmpImm(rC, int64(KindString), false)
		a.BCond(NE, done)
		a.Load(rS, rD, 8)
		a.LoadU8(rC, rS, offStrBuilding)
		a.Cbz(rC, done, false)
		a.Store8(rS, offStrBuilding, ZR)
		a.Bind(done)
		g.next()
	})
	// jtypeof and str_part, as amd64's.
	h(bytecode.RJTypeof, func() {
		take, ne, eq := a.NewLabel(), a.NewLabel(), a.NewLabel()
		g.regA(rS)
		g.typeIndex(rS)
		a.Ubfx(r8, rW, 8, 8)
		a.AndImm(r9, r8, uint64(^bytecode.RCmpTrue&0xFF), false)
		a.AndImm(r8, r8, uint64(bytecode.RCmpTrue), false)
		a.Cmp(rC, r9, true)
		a.BCond(EQ, eq)
		a.Cbz(r8, take, false)
		a.B(ne)
		a.Bind(eq)
		a.Cbz(r8, ne, false)
		a.Bind(take)
		g.immSC(rC)
		g.taken(rC)
		a.Bind(ne)
		g.next()
	})
	h(bytecode.RStrPart, func() {
		done := a.NewLabel()
		g.regA(rD)
		a.Load(r9, rD, 0)
		a.Cmp(r9, rTag, true)
		a.BCond(LO, done)
		a.Op(Eor, rC, r9, rTag, true)
		a.ShiftImm(Lsr, rC, rC, 16, true)
		a.Cbnz(rC, g.exit, true)
		a.Ubfx(rC, r9, 0, 8)
		a.CmpImm(rC, int64(KindString), false)
		a.BCond(NE, g.exit)
		a.Bind(done)
		g.next()
	})
	// gen_entry of a frame's first run, as amd64's.
	h(bytecode.RGenEntry, func() {
		a.Load(rS, rCtx, ncNF)
		a.Load(rC, rS, offFSavedSP)
		a.CmpImm(rC, 0, true)
		a.BCond(LT, g.exit)
		a.Store(rS, offFSavedSP, ZR)
		g.next()
	})
	// The step-and-branches (arm64_step.go), each its partner's compare.
	h(bytecode.RStepJLt, func() { g.stepJ(stepReg, true, ccA) })
	h(bytecode.RStepJLe, func() { g.stepJ(stepReg, true, ccAE) })
	h(bytecode.RStepJLtI, func() { g.stepJ(stepImm, true, ccA) })
	h(bytecode.RStepJGtI, func() { g.stepJ(stepImm, false, ccA) })
	h(bytecode.RStepJGeI, func() { g.stepJ(stepImm, false, ccAE) })
	h(bytecode.RStepJLeU, func() { g.stepJ(stepUpval, true, ccAE) })
	h(bytecode.RMulI, func() { g.arith(FMul, 1) })
	h(bytecode.RAddI32, func() { g.int32Of(FAdd, false) })
	h(bytecode.RSubI32, func() { g.int32Of(FSub, false) })
	h(bytecode.RAddII32, func() { g.int32Of(FAdd, true) })
	h(bytecode.RNewW, g.newW)
	h(bytecode.RInstanceOf, g.instanceOf)
	h(bytecode.RSuperCall, g.superW)
	h(bytecode.RSuperForward, g.superW)
	h(bytecode.RDerivedRet, g.derivedRet)
	h(bytecode.RApplyArgs, g.applyW)
	h(bytecode.RArgsIndex, g.argsIndex)
	// A cursor's close and a destructuring's step (arm64_cursor.go).
	h(bytecode.RIterClose, g.iterClose)
	h(bytecode.RIterStep, g.iterStep)
	h(bytecode.RGetPropNext, g.getPropNext)

	for i := 0; i < len(g.after); i++ {
		g.after[i]()
	}
	// The calls' code out of line that runs most, nearer the handlers
	// (near), as amd64's.
	for i := 0; i < len(g.near); i++ {
		g.near[i]()
	}
	for _, emit := range g.last {
		emit()
	}
	exitsBound := len(g.exits)
	for n, l := range g.exits {
		if n == 0 {
			continue
		}
		a.Bind(l)
		g.storeImm(rCtx, scr(15), int64(n))
		a.B(g.exit)
	}
	for _, emit := range g.end {
		emit()
	}
	for _, emit := range g.reloads {
		emit()
	}
	// The handlers added since the code above was laid out, after all of
	// it, so that none of it moves, each followed by the out-of-line code
	// it leaves in last.
	for _, x := range []struct {
		op   bytecode.ROp
		emit func()
	}{
		{bytecode.RInstanceOfNext, func() { g.instanceOfMode(true) }},
		{bytecode.RJBool, g.jBool},
		// A computed key's define by the site's keyed store cache, as
		// amd64's.
		{bytecode.RDefineIndex, func() {
			g.regA(rD)
			g.object(rS, rD)
			g.regB(r8)
			a.Load(r9, r8, 0)
			a.B(keyed)
		}},
	} {
		n := len(g.last)
		h(x.op, x.emit)
		for _, emit := range g.last[n:] {
			emit()
		}
	}
	// Out-of-line code of handlers laid out before the appended ones,
	// added since: after every handler, so that it moves none.
	for _, emit := range g.tail {
		emit()
	}
	// The megamorphic paths of get_prop and set_prop, last of all.
	for _, emit := range g.mega {
		emit()
	}
	for _, emit := range g.megaIdx {
		emit()
	}
	h(bytecode.RGetGlobalInstanceOf, func() {
		globalSlot(g.exit)
		g.object(rS, rC)
		a.AddImm(rIP, rIP, 8, true)
		a.Load(rW, rIP, 0)
		miss := a.NewLabel()
		saved := g.exit
		// No register has changed: a miss replays the global read so
		// the ordinary instanceof receives its constructor in C.
		g.exit = miss
		g.instanceOfBody(true, true)
		g.exit = saved
		a.Bind(miss)
		a.AddImm(rIP, rIP, -8, true)
		a.B(g.exit)
	})
	h(bytecode.RArgsLen, func() {
		g.regB(rD)
		a.Load(r9, rD, 0)
		g.cmpMem(r9, rCtx, ncObjBits)
		a.BCond(EQ, g.exit)
		a.Load(rS, rCtx, ncNF)
		a.Load(rC, rS, offFArgs+8)
		a.Scvtf(0, rC, true)
		g.storeA(0)
	})
	// Append up to 64 ASCII bytes to an owned ASCII tail with spare capacity.
	// Its backing address stays fixed. Only the byte and lengths change.
	h(bytecode.RAppend, func() {
		a.Ubfx(rD, rW, 8, 8)
		a.Cbnz(rD, g.exit, false)
		a.Load(rS, rCtx, ncRT)
		a.Load(rC, rS, offRtMeter)
		a.Cbnz(rC, g.exit, true)
		g.regA(rD)
		a.Load(r9, rD, 0)
		g.cmpMem(r9, rCtx, ncStrBits)
		a.BCond(NE, g.exit)
		a.Load(rS, rD, 8)
		a.Load(rC, rS, offStrLeft)
		a.Cbz(rC, g.exit, true)
		for _, flag := range []int32{offStrBuilding, offStrTailed, offStrASCII} {
			a.LoadU8(rC, rS, flag)
			a.Cbz(rC, g.exit, false)
		}
		a.Load(rC, rS, offStrLen)
		a.MovImm(rD, uint64(appendLimit-appendMax+1))
		a.Cmp(rC, rD, true)
		a.BCond(HS, g.exit)
		g.regB(rD)
		a.Load(r9, rD, 0)
		g.cmpMem(r9, rCtx, ncStrBits)
		a.BCond(NE, g.exit)
		a.Load(rD, rD, 8)
		a.Load(r9, rD, offStrLeft)
		a.Cbnz(r9, g.exit, true)
		a.LoadU8(r9, rD, offStrASCII)
		a.Cbz(r9, g.exit, false)
		a.Load(r9, rD, offStrS+8)
		a.AddImm(rC, r9, -1, true)
		a.CmpImm(rC, int64(appendMax-1), true)
		a.BCond(HI, g.exit)
		a.Load(r8, rS, offStrAux)
		a.Load(rC, r8, offTailBuf+8)
		a.Op(Add, r9, r9, rC, true)
		g.cmpMem(r9, r8, offTailBuf+16)
		a.BCond(HI, g.exit)
		a.Store(r8, offTailBuf+8, r9)
		a.Store(r8, offStrS+8, r9)
		a.Store(r8, offStrLen, r9)
		a.Load(rT, rS, offStrLen)
		a.Load(rJ, rD, offStrS+8)
		a.Op(Add, rT, rT, rJ, true)
		a.Store(rS, offStrLen, rT)
		a.Load(rD, rD, offStrS)
		a.Load(rS, r8, offTailBuf)
		copyByte := a.NewLabel()
		a.Bind(copyByte)
		a.LoadU8(rT, rD, 0)
		a.Store8Idx(rS, rC, rT)
		a.AddImm(rD, rD, 1, true)
		a.AddImm(rC, rC, 1, true)
		a.Cmp(rC, r9, true)
		a.BCond(NE, copyByte)
		g.next()
	})
	h(bytecode.RLit, func() {
		body := a.NewLabel()
		a.B(body)
		g.calls = append(g.calls, func() {
			g.end = append(g.end, func() {
				a.Bind(body)
				g.regexpLitTest()
			})
		})
	})
	for _, emit := range g.final {
		emit()
	}
	if g.owned {
		// blCont, as amd64's, its way back in X8: X15 and X17 hold the
		// value (rV0 and rV1) until contIn keeps it.
		g.blCont = a.NewLabel()
		a.Bind(g.blCont)
		var after Label
		g.contIn(&after)
		g.callerState(1)
		a.Bind(after)
		a.Br(8)
		g.afterTail()
	}

	// The calls' code, and what it leaves out of line itself, as amd64's.
	lists := []*[]func(){&g.calls, &g.after, &g.last, &g.end, &g.tail, &g.reloads, &g.near, &g.final}
	done := make([]int, len(lists))
	for i := 1; i < len(lists); i++ {
		done[i] = len(*lists[i])
	}
	for more := true; more; {
		more = false
		for i, l := range lists {
			for ; done[i] < len(*l); done[i]++ {
				(*l)[done[i]]()
				more = true
			}
		}
	}
	for n := max(exitsBound, 1); n < len(g.exits); n++ {
		a.Bind(g.exits[n])
		g.storeImm(rCtx, scr(15), int64(n))
		a.B(g.exit)
	}
	// Keep the calls and their out-of-line code at their offsets too.
	withMiss := a.NewLabel()
	h(bytecode.RWithGetThis, func() { a.B(withMiss) })
	h(bytecode.RWithGet, func() {
		a.Bind(withMiss)
		g.withAbsent()
	})
	// Like regWithPop, shorten the slice without changing a scope
	// captured by a closure. At the last scope clear both roots.
	h(bytecode.RWithPop, func() {
		more := a.NewLabel()
		a.Load(r8, rCtx, ncDepth)
		g.cmpMem(r8, rCtx, ncFramed)
		a.BCond(GT, g.exit)
		a.Load(rS, rCtx, ncNF)
		a.Load(rC, rS, offFWith+8)
		a.Cbz(rC, g.exit, true)
		a.AddImm(rC, rC, -1, true)
		a.Store(rS, offFWith+8, rC)
		a.Cbnz(rC, more, true)
		a.Store(rCtx, scr(sNF), rS)
		g.genNil(sNF, offFWith, 3)
		g.genNil(sNF, off("frame.scope"), 1)
		a.Bind(more)
		g.next()
	})
	// Keep the earlier handlers and their out-of-line code in place.
	if v.has(bytecode.RYield) {
		a.Bind(mapStep)
		g.mapStep()
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%s: a jump to %v before its handler", v.name, missing)
	}
	b := &block{at: map[bytecode.ROp]int{}, order: order}
	if g.owned && len(far) > 0 {
		return nil, fmt.Errorf("%s: jumps to other operations' handlers %v", v.name, far)
	}
	if v != plain {
		if len(order) == 0 {
			// No handler of its own: its table is plain's.
			return b, nil
		}
		// The jumps to plain's code, through the table.
		far1 := func(slot int32) {
			a.Load(rJ, rTab, 8*slot)
			a.Br(rJ)
		}
		a.Bind(g.exit)
		far1(slotExit)
		a.Bind(g.exitRet)
		far1(slotExitRet)
		for _, op := range far {
			a.Bind(farLabels[op])
			far1(int32(op))
		}
	}
	code, err := a.Finish()
	if err != nil {
		return nil, err
	}
	b.code, b.exit, b.exitRet = code, a.Offset(g.exit), a.Offset(g.exitRet)
	if g.owned {
		b.blCont = a.Offset(g.blCont)
	}

	for _, op := range order {
		b.at[op] = a.Offset(labels[op])
	}
	for i, l := range g.megaEntry {
		b.megaEntries[i] = -1
		if v == plain && l != 0 {
			b.megaEntries[i] = a.Offset(l)
		}
	}
	return b, nil
}

// withAbsent is the single-scope miss of with_get and with_get_this,
// as on amd64.
func (g *armGen) withAbsent() {
	a := g.a
	a.ShiftImm(Lsr, rC, rW, 48, true)
	a.Cbz(rC, g.exit, false)
	a.Load(r8, rCtx, ncDepth)
	g.cmpMem(r8, rCtx, ncFramed)
	a.BCond(GT, g.exit)
	a.Load(rS, rCtx, ncNF)
	g.cmpMemImm(rS, offFWith+8, 1)
	a.BCond(NE, g.exit)
	a.Load(rS, rS, offFWith)
	a.Load(rS, rS, 0)
	a.Ubfx(rC, rW, 32, 16)
	a.CmpImm(rC, bytecode.RNameFar, false)
	a.BCond(EQ, g.exit)
	a.Load(r9, rCtx, ncCC)
	a.Load(r9, r9, offCCNames)
	a.AddLsl(r9, r9, rC, 2)
	a.LoadU32(rC, r9, 0)
	a.TstImm(rC, uint64(atomIndexTag), false)
	a.BCond(NE, g.exit)

	loop, next, absent := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(loop)
	a.LoadU8(rD, rS, offObjClass)
	a.CmpImm(rD, int64(ClassObject), false)
	a.BCond(NE, g.exit)
	a.LoadU16(rD, rS, offObjFlags)
	a.TstImm(rD, uint64(objPolyProto), false)
	a.BCond(NE, g.exit)
	a.Load(r8, rS, offObjShape)
	a.LoadU32(rD, rS, off("Object.valn"))
	a.Cbz(rD, next, false)
	a.Cbz(r8, g.exit, true)
	a.Load(r9, r8, offShapeIndex)
	a.Cbz(r9, g.exit, true)
	a.AndImm(rD, rC, 15, false)
	a.AddLsl(r9, r9, rD, 3)
	a.LoadU32(rD, r9, off("propIndex.recent")+off("recentKey.key"))
	a.Cmp(rD, rC, false)
	a.BCond(NE, g.exit)
	a.LoadU32(rD, r9, off("propIndex.recent")+off("recentKey.idx"))
	a.CmpImm(rD, 0, false)
	a.BCond(GE, g.exit)
	a.Bind(next)
	a.Cbz(r8, absent, true)
	a.Load(rS, r8, offShapeProto)
	a.Cbnz(rS, loop, true)

	a.Bind(absent)
	a.Load(r8, rCtx, ncRC)
	a.Load(r8, r8, offRCAux)
	a.Load(r9, rCtx, ncCodeBase)
	a.Op(Sub, rC, rIP, r9, true)
	a.ShiftImm(Lsr, rC, rC, 1, true)
	a.Op(Add, r8, r8, rC, true)
	a.LoadU32(rW, r8, 0)
	a.ShiftImm(Lsl, rW, rW, 16, true)
	a.LoadF(0, rCtx, ncFalse)
	g.storeA(0)
}

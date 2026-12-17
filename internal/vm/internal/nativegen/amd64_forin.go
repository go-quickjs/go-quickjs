package nativegen

import (
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// A for-in's step and the read of an element by the key it hands out,
// natively (docs/register-interpreter.md, "Exceptions": for-of and for-in
// loops), as iterNext steps a for-in's cursor and stringKeyRead reads.

// forInStep is iter_next's step of a for-in's cursor, the cursor object in
// RSI, the instruction in RAX: an array's index key, walked by index
// (forInState.indexKeys), whose element is still in its dense storage
// and whose string the runtime keeps (intStrings), handed out as keyString
// hands it out -- remembered in keyAtoms, where stringKeyRead finds it --
// or the snapshot's next key: one of an ordinary object's record's
// indices (forInState.rec) while the record has it among its dense
// values, or while a record of one word is still the word the keys were
// made of, a name while its object keeps the shape the keys came from;
// past both, the cursor done and the loop left. A cursor whose keys hold
// no record's index walks them all before layoutEnd (forInState); a
// record's keys are told apart past it, out of line. Anything else
// -- an element gone, a key to look up again, an index of no string yet
// -- exits before anything is written.
func (g *nativeGen) forInStep() {
	a := g.a
	keys, same, store, end := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(RCX, RSI, offItIdx)
	a.CmpMem(RCX, RSI, offFiIndexKeys, true)
	a.Jcc(CondGE, keys)
	// An index key: the element there in the dense storage, no hole.
	a.Load(R8, RSI, offFiObj)
	a.MovRR(R9, RCX)
	g.dense(R9, R8, 0, g.exit)
	// Its string, made already.
	a.MovImm(RDX, intStringsLen)
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondAE, g.exit)
	a.Load(R9, RDI, ncRT)
	a.Load(R9, R9, offRtIntStrs)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, g.exit)
	a.LoadIdx(R9, R9, RCX, 8, 0)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, g.exit)
	// keyAtoms' entry of s, {s, the index's atom}, where it is not: its
	// atom written where its set has it, else the way the set's next says,
	// which moves on (keyPut).
	g.keySet(R8, R9, RDX)
	a.MovImm(RDX, uint64(uint32(atomIndexTag)))
	a.Op(Or, RDX, RCX, true)
	fix := a.NewLabel()
	g.keyFind(R8, R9, store)
	a.LoadU32(RCX, R8, offKAAtom)
	a.Op(Cmp, RCX, RDX, false)
	a.Jcc(CondNE, fix)
	a.LoadU8(RCX, R8, offKANone)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, same)
	// Nothing is written before here.
	a.Bind(fix)
	a.Store32(R8, offKAAtom, RDX)
	a.Op(Xor, RCX, RCX, false)
	a.Store8(R8, offKANone, RCX)
	a.Jmp(same)
	a.Bind(store)
	a.LoadU8(RCX, R8, offKANext)
	a.OpImm(Add, RCX, 1, false)
	a.OpImm(And, RCX, 1<<keyWaysLog-1, false)
	a.Store8(R8, offKANext, RCX)
	a.OpImm(Add, RCX, 1<<keyWaysLog-1, false)
	a.OpImm(And, RCX, 1<<keyWaysLog-1, false)
	a.ShiftImm(Shl, RCX, uint8(log2(int(sizeKA))), true)
	a.Op(Add, R8, RCX, true)
	a.Store32(R8, offKAAtom, RDX)
	a.Op(Xor, RCX, RCX, false)
	a.Store8(R8, offKANone, RCX)
	a.Store(RDI, scr(sE), RSI)
	a.Store(RDI, scr(sI), R9)
	a.Lea(RAX, R8, offKAS)
	a.MovRR(RCX, R9)
	g.ptrStore()
	a.Load(RSI, RDI, scr(sE))
	a.Load(R9, RDI, scr(sI))
	a.Load(RAX, RBX, 0)
	a.Bind(same)
	// The cursor stepped; R[A] the string.
	a.IncMem(RSI, offItIdx)
	a.MovRR(R8, R9)
	a.Load(R9, RDI, ncStrBits)
	g.decA(RDX)
	a.LeaIdx(RAX, R12, RDX, 1, 0)
	g.storeValue()

	// The snapshot's next key. Before layoutEnd, where no key is a record's
	// index, a name of its object's layout, while the object keeps the
	// shape the keys came from, where they are its own: nothing deleted
	// from it.
	a.Bind(keys)
	other, have := a.NewLabel(), a.NewLabel()
	a.CmpMem(RCX, RSI, offFiLayoutEnd, true)
	a.Jcc(CondGE, other)
	a.Load(R8, RSI, offFiObj)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, have)
	a.Load(R9, RSI, offFiShape)
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, g.exit)
	a.CmpMem(R9, R8, offObjShape, true)
	a.Jcc(CondNE, g.exit)
	a.Bind(have)
	a.ShiftImm(Shl, RCX, 4, true)
	a.AddMem(RCX, RSI, offFiKeys)
	a.IncMem(RSI, offItIdx)
	g.loadValue(RCX)
	g.decA(RDX)
	a.LeaIdx(RAX, R12, RDX, 1, 0)
	g.storeValue()

	// Past the end: the cursor done and the loop left.
	a.Bind(end)
	a.MovImm(RCX, 1)
	a.Store8(RSI, offItDone, RCX)
	g.immSC(RCX)
	g.taken(RCX)

	// Past layoutEnd: the end, or a key of an ordinary object's record's
	// keys, whose shape is never nil -- one of its names, while it keeps
	// the shape, or one of its record's indices, walked before them.
	a.Bind(other)
	// At layoutEnd, the flags still its compare's: the end of a cursor of no
	// record's index (a record's cursor's layoutEnd, -1, is no index).
	a.Jcc(CondE, end)
	rec, ord := a.NewLabel(), a.NewLabel()
	a.CmpMem(RCX, RSI, offFiRecKeys, true)
	a.Jcc(CondL, rec)
	a.CmpMem(RCX, RSI, offFiKeys+8, true)
	a.Jcc(CondGE, end)
	a.Load(R8, RSI, offFiObj)
	a.Load(R9, RSI, offFiShape)
	a.CmpMem(R9, R8, offObjShape, true)
	a.Jcc(CondNE, g.exit)
	a.Jmp(have)
	// A record's index: of a record of one word, its key while the object
	// keeps the shape and the word at recAt in its table is the word the
	// keys were made of (recWord); asked first, with no test of which kind
	// the record is. Of an ordElems record, whose recWord no slot holds (a
	// record's slot holds its tag there), on to ord; of one word, past its
	// word, the cursor goes to Go.
	a.Bind(rec)
	a.Load(R8, RSI, offFiObj)
	a.Load(RDX, RSI, offFiShape)
	a.CmpMem(RDX, R8, offObjShape, true)
	a.Jcc(CondNE, ord)
	a.Load(R8, R8, offObjValp)
	a.AddMem(R8, RSI, offFiRecAt)
	a.Load(R8, R8, 0)
	a.CmpMem(R8, RSI, offFiRecWord, true)
	a.Jcc(CondNE, ord)
	a.Jmp(have)
	// An index of an ordElems record: its key while the record has it
	// among its dense values, no hole, whatever the object's shape.
	a.Bind(ord)
	a.CmpMemImm8(RSI, offFiRec, 0)
	a.Jcc(CondE, g.exit)
	// The step's only read of the keys' atoms: below recKeys, so the walk
	// has keys, and the atoms are theirs (none is read at no keys).
	a.MovRR(R9, RCX)
	a.ShiftImm(Shl, R9, 2, true)
	a.AddMem(R9, RSI, offFiAtoms)
	a.LoadU32(R9, R9, 0)
	a.OpImm(And, R9, 1<<31-1, false)
	a.Load(R8, RSI, offFiRec)
	a.CmpMem(R9, R8, offRecDense+8, true)
	a.Jcc(CondAE, g.exit)
	a.ShiftImm(Shl, R9, 4, true)
	a.AddMem(R9, R8, offRecDense)
	a.Load(RDX, R9, 0)
	a.CmpMem(RDX, RDI, ncHole, true)
	a.Jcc(CondE, g.exit)
	a.Jmp(have)
}

// keySet puts in dst the address of the first entry of the set of the
// runtime's keyAtoms where the string s is, if anywhere (keySet). tmp is
// its scratch; s is kept.
func (g *nativeGen) keySet(dst, s, tmp Reg) {
	a := g.a
	a.MovRR(dst, s)
	a.ShiftImm(Shr, dst, keyAddrShift, true)
	a.MovImm(tmp, keySlotMul)
	a.Imul(dst, tmp)
	a.ShiftImm(Shr, dst, keySetShift, true)
	a.ShiftImm(Shl, dst, keyWaysLog+uint8(log2(int(sizeKA))), true)
	a.Load(tmp, RDI, ncRT)
	a.LeaIdx(dst, tmp, dst, 1, offRtKeyAtoms)
}

// keyFind moves set, the first entry of a set of keyAtoms (keySet), to
// the entry of the string s, or goes to miss, set as it was, where none of
// the set's is (keyFind).
func (g *nativeGen) keyFind(set, s Reg, miss Label) {
	a := g.a
	ways := 1 << keyWaysLog
	hit := make([]Label, ways)
	found := a.NewLabel()
	for w := range ways {
		hit[w] = a.NewLabel()
		a.CmpMem(s, set, int32(w)*sizeKA+offKAS, true)
		a.Jcc(CondE, hit[w])
	}
	a.Jmp(miss)
	for w := range ways {
		a.Bind(hit[w])
		if w > 0 {
			a.OpImm(Add, set, int32(w)*sizeKA, true)
		}
		if w < ways-1 {
			a.Jmp(found)
		}
	}
	a.Bind(found)
}

// keyIndex puts in RCX the index that the string whose words are R9 (num)
// and at the window's offset off+8 names: a flat ASCII string of up to
// nine digits, the first not 0 but in "0" itself -- the canonical form of
// an array index, whose property key is that index, as a for-in's key is
// -- read digit by digit, so that the answer depends on the string's text
// alone, never on where it lies (keyAtoms is by address). Anything else
// exits. RDX, R8 and R9 are its scratch; RSI is kept.
func (g *nativeGen) keyIndex(off Reg) {
	a := g.a
	digits, loop := a.NewLabel(), a.NewLabel()
	a.MovRR(RCX, R9)
	a.Op(Xor, RCX, R10, true)
	a.ShiftImm(Shr, RCX, 16, true)
	a.Jcc(CondNE, g.exit)
	a.MovZX8(RCX, R9)
	a.OpImm(Cmp, RCX, int32(KindString), false)
	a.Jcc(CondNE, g.exit)
	a.LoadIdx(R9, R12, off, 1, 8)
	a.Load(RCX, R9, offStrLen)
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, g.exit)
	a.OpImm(Cmp, RCX, 9, true)
	a.Jcc(CondA, g.exit)
	a.CmpMemImm8(R9, offStrLeft, 0)
	a.Jcc(CondNE, g.exit)
	a.LoadU8(RDX, R9, offStrASCII)
	a.Op(Test, RDX, RDX, false)
	a.Jcc(CondE, g.exit)
	a.Load(R8, R9, offStrS)
	// No leading zero but "0" itself.
	a.LoadU8(R9, R8, 0)
	a.OpImm(Cmp, R9, '0', false)
	a.Jcc(CondNE, digits)
	a.OpImm(Cmp, RCX, 1, true)
	a.Jcc(CondNE, g.exit)
	a.Bind(digits)
	a.Op(Xor, RDX, RDX, false)
	a.Bind(loop)
	a.LoadU8(R9, R8, 0)
	a.OpImm(Sub, R9, '0', true)
	a.OpImm(Cmp, R9, 9, true)
	a.Jcc(CondA, g.exit)
	a.LeaIdx(RDX, RDX, RDX, 4, 0)
	a.LeaIdx(RDX, R9, RDX, 2, 0)
	a.Lea(R8, R8, 1)
	a.OpImm(Sub, RCX, 1, true)
	a.Jcc(CondNE, loop)
	a.MovRR(RCX, RDX)
}

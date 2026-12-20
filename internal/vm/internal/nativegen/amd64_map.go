package nativegen

import . "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"

// mapStep steps a Map or Set iterator whose first step regStepNext
// made with the intrinsic next. The iterator and its kind are fixed,
// but another call of next may have advanced it or finished it, and
// the collection may have changed. Leave a compaction, a deleted
// entry, the end and a due interrupt to Go before changing anything.
func (g *nativeGen) mapStep() {
	a := g.a
	a.LoadU8(RCX, RSI, offItMapStep)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, g.exit)
	a.Load(RSI, RSI, offItIter+8)
	a.Load(RSI, RSI, sizeObj+offExtData+8)
	a.LoadU8(RCX, RSI, offMapIterDone)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondNE, g.exit)
	a.Load(R8, RSI, offMapIterMap)
	a.LoadU32(RCX, RSI, offMapIterGen)
	a.CmpMem(RCX, R8, offMapGen, false)
	a.Jcc(CondNE, g.exit)
	a.Load(RDX, RSI, offMapIterAt)
	a.CmpMem(RDX, R8, offMapEntries+8, true)
	a.Jcc(CondAE, g.exit)
	a.ImulImm(RCX, RDX, sizeMapEntry, true)
	a.Load(R8, R8, offMapEntries)
	a.Op(Add, RCX, R8, true)
	a.MovImm(R9, mapDeleted)
	a.CmpMem(R9, RCX, offMapKey, true)
	a.Jcc(CondE, g.exit)
	a.Load(R8, RDI, ncRT)
	a.CmpMemImm8(R8, offRtInterrupt, 1)
	a.Jcc(CondLE, g.exit)
	a.DecMem(R8, offRtInterrupt)
	a.OpImm(Add, RDX, 1, true)
	a.Store(RSI, offMapIterAt, RDX)
	a.Load(RDX, RCX, offMapSeq)
	a.Store(RSI, offMapIterLast, RDX)
	key := a.NewLabel()
	a.LoadU8(RDX, RSI, offMapIterKind)
	a.OpImm(Cmp, RDX, int32(mapIterKeys), false)
	a.Jcc(CondE, key)
	a.OpImm(Add, RCX, offMapValue-offMapKey, true)
	a.Bind(key)
	a.Lea(RCX, RCX, offMapKey)
	g.loadValue(RCX)
	g.decA(RDX)
	a.LeaIdx(RAX, R12, RDX, 1, 0)
	g.storeValue()
}

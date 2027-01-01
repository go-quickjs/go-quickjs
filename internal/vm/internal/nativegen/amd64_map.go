package nativegen

import . "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"

// mapStep steps a Map or Set iterator whose first step regStepNext
// made with the intrinsic next. The iterator and its kind are fixed,
// but another call of next may have advanced it or finished it, and
// the collection may have changed. Leave a compaction, a deleted
// entry, the end and a due interrupt to Go before changing anything.
// Entry: RSI holds *iterState, RAX holds the RIterNext instruction word.
func (g *nativeGen) mapStep() {
	a := g.a
	a.Load(RSI, RSI, off("iterState.mapStep"))
	a.Op(Test, RSI, RSI, true)
	a.Jcc(CondE, g.exit)
	a.LoadU8(RCX, RSI, off("mapIterData.done"))
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondNE, g.exit)
	a.Load(R8, RSI, off("mapIterData.m"))
	a.LoadU32(RCX, RSI, off("mapIterData.at")+off("mapCursor.gen"))
	a.CmpMem(RCX, R8, off("jsMap.gen"), false)
	a.Jcc(CondNE, g.exit)
	a.Load(RDX, RSI, off("mapIterData.at")+off("mapCursor.i"))
	a.CmpMem(RDX, R8, off("jsMap.entriesLen"), true)
	a.Jcc(CondAE, g.exit)
	a.CmpMem(RDX, R8, off("jsMap.seqs")+8, true)
	a.Jcc(CondAE, g.exit)
	a.LoadU32(RCX, R8, off("jsMap.entriesRef"))
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, g.exit)
	// Entries live in a KindValueArray as interleaved [key0, val0, key1, val1, ...].
	g.refToPtr(RCX, RCX, R9)
	a.LeaIdx(R9, RDX, RDX, 1, 0)
	a.LeaIdx(RCX, RCX, R9, 8, heapValueArrayHdrSize)
	a.MovImm(R9, mapDeleted)
	a.CmpMem(R9, RCX, 0, true)
	a.Jcc(CondE, g.exit)
	a.Load(R9, RDI, ncRT)
	a.CmpMemImm8(R9, offRtInterrupt, 1)
	a.Jcc(CondLE, g.exit)
	a.DecMem(R9, offRtInterrupt)
	a.Lea(R9, RDX, 1)
	a.Store(RSI, off("mapIterData.at")+off("mapCursor.i"), R9)
	a.Load(R9, R8, off("jsMap.seqs"))
	a.LoadIdx(R9, R9, RDX, 8, 0)
	a.Store(RSI, off("mapIterData.at")+off("mapCursor.last"), R9)
	key := a.NewLabel()
	a.LoadU8(RDX, RSI, off("mapIterData.kind"))
	a.Load(R9, RCX, 0)
	a.OpImm(Cmp, RDX, int32(mapIterKeys), false)
	a.Jcc(CondE, key)
	a.Load(R9, RCX, 8)
	a.Bind(key)
	g.storeRegA(R9)
}

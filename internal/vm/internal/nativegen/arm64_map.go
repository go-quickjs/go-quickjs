package nativegen

import . "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"

// mapStep is amd64's step of a Map or Set iterator (amd64_map.go).
// Entry: rS holds *iterState, rW holds the RIterNext instruction word.
func (g *armGen) mapStep() {
	a := g.a
	a.Load(rS, rS, off("iterState.mapStep"))
	a.Cbz(rS, g.exit, true)
	a.LoadU8(rC, rS, off("mapIterData.done"))
	a.Cbnz(rC, g.exit, false)
	a.Load(r8, rS, off("mapIterData.m"))
	a.LoadU32(rC, rS, off("mapIterData.at")+off("mapCursor.gen"))
	a.LoadU32(rD, r8, off("jsMap.gen"))
	a.Cmp(rC, rD, false)
	a.BCond(NE, g.exit)
	a.Load(rD, rS, off("mapIterData.at")+off("mapCursor.i"))
	g.cmpMem(rD, r8, off("jsMap.entriesLen"))
	a.BCond(HS, g.exit)
	g.cmpMem(rD, r8, off("jsMap.seqs")+8)
	a.BCond(HS, g.exit)
	a.LoadU32(rC, r8, off("jsMap.entriesRef"))
	a.Cbz(rC, g.exit, false)
	// Entries live in a KindValueArray as interleaved [key0, val0, key1, val1, ...].
	g.refToPtrFast(rC, rC)
	a.AddImm(rC, rC, int64(heapValueArrayHdrSize), true)
	a.AddLsl(rC, rC, rD, 4)
	a.MovImm(r9, mapDeleted)
	g.cmpMem(r9, rC, 0)
	a.BCond(EQ, g.exit)
	a.Load(r9, rCtx, ncRT)
	g.cmpMemImm(r9, offRtInterrupt, 1)
	a.BCond(LE, g.exit)
	g.incMem(r9, offRtInterrupt, -1)
	a.AddImm(rT, rD, 1, true)
	a.Store(rS, off("mapIterData.at")+off("mapCursor.i"), rT)
	a.Load(r9, r8, off("jsMap.seqs"))
	a.LoadIdx(r9, r9, rD, true)
	a.Store(rS, off("mapIterData.at")+off("mapCursor.last"), r9)
	key := a.NewLabel()
	a.LoadU8(rD, rS, off("mapIterData.kind"))
	a.Load(r9, rC, 0)
	a.CmpImm(rD, int64(mapIterKeys), false)
	a.BCond(EQ, key)
	a.Load(r9, rC, 8)
	a.Bind(key)
	g.storeRegA(r9)
}

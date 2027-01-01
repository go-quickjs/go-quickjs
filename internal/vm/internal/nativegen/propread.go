package nativegen

import "github.com/go-quickjs/go-quickjs/internal/jit/propread"

// propLayout is propread's view of vm's layout, which the handlers' own
// reads and dictionary reads are emitted from (propread), as baseline
// code's are from baseline's Layout.
func propLayout() *propread.Layout {
	return &propread.Layout{
		CacheShape: offPCShape, CacheP1: offPCP1, CacheS1: offPCS1,
		CacheP2: offPCP2, CacheS2: offPCS2, CacheIdx: offPCIdx,
		ObjShape: offHdrAux32, ObjValp: offObjVals, ObjValn: offObjValn,
		ObjClass: offHdrKind, ObjFlags: offHdrAux16,
		ShapeKeys: offShapeKeys, ShapeIndex: offShapeIndex, ShapeProto: offShapeProto,
		ShapeUnique: off("shape.unique"), ShapeLoose: off("shape.loose"), ShapePristine: off("shape.pristine"),
		KeySize: sizePropKey, KeyKey: offPKKey, KeyFlags: offPKFlags,
		IdxRecent: off("propIndex.recent"), IdxSlots: off("propIndex.slots") + off("slotTable.e"),
		RecentSize: size("recentKey"), RecentKey: off("recentKey.key"), RecentIdx: off("recentKey.idx"),
		SlotSize: size("slotEntry"), SlotKey: off("slotEntry.key"), SlotIdx: off("slotEntry.idx"),
		SlotHomeMul: slotHomeMul, SlotHomeShift: slotHomeShift, SlotEmpty: slotEmpty,
		RealmGlobal: off("Realm.global"), CtxDictShape: off("nativeCtx.dictShape"), CtxScratchKey: scr(sEnd),
		CtxCageBase: ncCageBase, CtxRT: ncRT, RtShapeTable: offRtShapeTable, ShapeRecordID: offShapeRecordID,
		VAHdrSize: heapValueArrayHdrSize, VAInitLen: offVAInitLen,
		ClassObject: int32(ClassObject), PolyProto: int32(objPolyProto), OddKey: propOddKey, Deleted: propDeleted, Writable: propWritable, Taken: propTaken,
	}
}

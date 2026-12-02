package nativegen

import "github.com/go-quickjs/go-quickjs/internal/jit/propread"

// propLayout is propread's view of vm's layout, which the handlers' own
// reads and dictionary reads are emitted from (propread), as baseline
// code's are from baseline's Layout.
func propLayout() *propread.Layout {
	return &propread.Layout{
		CacheShape: off("propCache.shape"), CacheP1: off("propCache.p1"), CacheS1: off("propCache.s1"),
		CacheP2: off("propCache.p2"), CacheS2: off("propCache.s2"), CacheIdx: off("propCache.idx"),
		ObjShape: off("Object.shape"), ObjValp: off("Object.valp"), ObjValn: off("Object.valn"),
		ObjClass: offObjClass, ObjFlags: offObjFlags,
		ShapeKeys: off("shape.keys"), ShapeIndex: offShapeIndex, ShapeProto: off("shape.proto"),
		ShapeUnique: off("shape.unique"), ShapeLoose: off("shape.loose"), ShapePristine: off("shape.pristine"),
		KeySize: size("propKey"), KeyKey: off("propKey.key"), KeyFlags: off("propKey.flags"),
		IdxRecent: off("propIndex.recent"), IdxSlots: off("propIndex.slots") + off("slotTable.e"),
		RecentSize: size("recentKey"), RecentKey: off("recentKey.key"), RecentIdx: off("recentKey.idx"),
		SlotSize: size("slotEntry"), SlotKey: off("slotEntry.key"), SlotIdx: off("slotEntry.idx"),
		SlotHomeMul: slotHomeMul, SlotHomeShift: slotHomeShift, SlotEmpty: slotEmpty,
		RealmGlobal: offRealmGlobal, CtxDictShape: ncDictShape, CtxScratchKey: scr(sEnd),
		ClassObject: int32(ClassObject), PolyProto: int32(objPolyProto), OddKey: propOddKey, Deleted: propDeleted, Writable: propWritable,
	}
}

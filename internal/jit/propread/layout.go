// Package propread emits the property reads that look in an object's own
// table -- a key found by its table's keys or its index -- and the read of
// a site's entry for dictionary objects, the objects whose layout is their
// own, for the native handlers (vm's nativegen) and for baseline code
// (jit/baseline) alike: one definition of each, which each emitter calls
// with its own way to the site, the realm and a miss.
package propread

// Layout is what the reads need of vm's layout: its fields' offsets and
// the constants they test, as each emitter learns them (nativegen's
// NativeLayout, baseline's Layout).
type Layout struct {
	// A site's cache entry (vm's propCache): the shape it remembers, the
	// prototypes it names and their shapes, and the holder's index.
	CacheShape, CacheP1, CacheS1, CacheP2, CacheS2, CacheIdx int32
	// An object's shape, values, count of values, class and flags.
	ObjShape, ObjValp, ObjValn, ObjClass, ObjFlags int32
	// A shape's keys, index, prototype, its unique and loose marks, and
	// its mark of a layout whose writes Go is told of (pristine).
	ShapeKeys, ShapeIndex, ShapeProto, ShapeUnique, ShapeLoose, ShapePristine int32
	// A key's size, its atom and its flags (vm's propKey).
	KeySize, KeyKey, KeyFlags int32
	// An index's recent entries and its slots' entries (vm's propIndex:
	// recent, and slots' e, a slice), and the recent and slot entries'
	// sizes and fields (recentKey, slotEntry).
	IdxRecent, IdxSlots              int32
	RecentSize, RecentKey, RecentIdx int32
	SlotSize, SlotKey, SlotIdx       int32
	SlotHomeMul                      uint64
	SlotHomeShift                    int32
	SlotEmpty                        int32
	// The realm's global object, and the context's words of the shape of a
	// site's entry for dictionary objects (vm's dictShape) and of the
	// scratch an index's probe keeps the key in.
	RealmGlobal, CtxDictShape, CtxScratchKey int32
	// Engine-heap fields: the context's cage base and runtime pointer, the
	// runtime's shape table (past rtBase), a shape's record ID, and an
	// out-of-line PropStore's ValueArrayHeader size and InitLen offset.
	CtxCageBase, CtxRT, RtShapeTable, ShapeRecordID int32
	VAHdrSize, VAInitLen                            int32
	// An ordinary object's class, the flag of an object whose prototype is
	// in its table (objPolyProto), and a key's flags of an odd property --
	// an accessor, a private name, deleted, uninitialized -- of a deleted
	// one, of a writable one and of one compiled code took as constant (vm's
	// propTaken), whose writes are Go's.
	ClassObject, PolyProto, OddKey, Deleted, Writable, Taken int32
}

// check panics unless the entries an index's probe reads are as it reads
// them: 8 bytes each, the key first, a slot's index after it.
func (l *Layout) check() {
	if l.RecentSize != 8 || l.SlotSize != 8 || l.KeySize != 8 ||
		l.RecentKey != 0 || l.SlotKey != 0 || l.SlotIdx != 4 {
		panic("propread: an index's entries are not as indexFind reads them")
	}
}

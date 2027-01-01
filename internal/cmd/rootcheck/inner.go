package main

// innerFar is every reference the engine makes by arithmetic or of an
// address, by its function and expression, and where it may lead. That none
// but a function's leads far into its object is what lets the scan of the
// goroutine's stack take half a word for a reference to a large object's
// first few kilobytes alone (heap's largeHead).
var innerFar = map[string]far{
	"heap.AllocArrayBatch: ref":                                                                  next,
	"heap.AllocArrayBatch: ref + elemsDelta":                                                     header,
	"heap.AllocArrayBatch: Ref(off >> refShift)":                                                 start,
	"heap.AllocArrayBatch: Ref(pairSz >> refShift)":                                              step,
	"heap.allocArraySlow: h.cage.refOf(h.cage.addrOf(ref) + ArrayHdrSize)":                       header,
	"heap.AllocArrayWithFlags: h.cage.refOf(addr)":                                               start,
	"heap.AllocArrayWithFlags: h.cage.refOf(addr + ArrayHdrSize)":                                header,
	"heap.AllocCell: h.cage.refOf(addr)":                                                         start,
	"heap.AllocCell: h.cage.refOf(addr + 8)":                                                     header,
	"heap.AllocCell: h.cage.refOf(h.cage.addrOf(ref) + 8)":                                       header,
	"heap.AllocClosure: h.cage.refOf(addr)":                                                      start,
	"heap.AllocExotic: h.cage.refOf(addr)":                                                       start,
	"heap.AllocFunctionWithExtern: h.cage.refOf(addr)":                                           start,
	"heap.AllocWithExtern: h.cage.refOf(addr)":                                                   start,
	"heap.AllocExotic: h.cage.refOf(addr + ExoticHdrSize)":                                       header,
	"heap.allocExoticSlow: h.cage.refOf(h.cage.addrOf(ref) + ExoticHdrSize)":                     header,
	"heap.AllocFlatASCIIBatch: ref":                                                              next,
	"heap.AllocFlatASCIIBatch: Ref(off >> refShift)":                                             start,
	"heap.AllocFlatASCIIBatch: Ref(sz >> refShift)":                                              step,
	"heap.AllocFlatASCIIString: h.cage.refOf(addr)":                                              start,
	"heap.allocFromOverflow: h.cage.refOf(ptr)":                                                  start,
	"heap.AllocFunction: h.cage.refOf(addr)":                                                     start,
	"heap.AllocFunction: h.cage.refOf(addr + FunctionHdrSize + capBytes)":                        captures,
	"heap.AllocFunction: h.cage.refOf(h.cage.addrOf(ref) + FunctionHdrSize + capBytes)":          captures,
	"heap.AllocFunctionWithFlags: h.cage.refOf(h.cage.addrOf(ref) + FunctionHdrSize + capBytes)": captures,
	"heap.AllocHeapBigIntWord: h.cage.refOf(h.cursor)":                                           start,
	"heap.AllocConsStringFlags: h.cage.refOf(h.cursor)":                                          start,
	"heap.AllocImmix: h.cage.refOf(ptr)":                                                         start,
	"heap.allocLOSSpan: Ref(off >> refShift)":                                                    start,
	"heap.AllocArrayOf: h.cage.refOf(addr)":                                                      start,
	"heap.AllocArrayOf: h.cage.refOf(addr + ArrayHdrSize)":                                       header,
	"heap.AllocArrayOf: h.cage.refOf(addr + head + ValueArrayHdrSize)":                           header,
	"heap.AllocStringBatch: h.cage.refOf(h.cursor)":                                              start,
	"heap.AllocStringBatch: ref":                                                                 next,
	"heap.AllocStringBatch: Ref(size >> refShift)":                                               step,
	"heap.AllocObjectBatch: h.cage.refOf(addr)":                                                  start,
	"heap.AllocObjectBatch: h.cage.refOf(addr + ObjectHdrSize)":                                  header,
	"heap.AllocObjectBatch: h.cage.refOf(h.cage.addrOf(ref) + ObjectHdrSize)":                    header,
	"heap.AllocObjectBatch: ref":                                                                 next,
	"heap.AllocObjectBatch: ref + valsDelta":                                                     header,
	"heap.AllocObjectBatch: Ref(off >> refShift)":                                                start,
	"heap.AllocObjectBatch: Ref(sz >> refShift)":                                                 step,
	"heap.AllocObject: h.cage.refOf(addr)":                                                       start,
	"heap.AllocObject: h.cage.refOf(addr + ObjectHdrSize)":                                       header,
	"heap.AllocObject: h.cage.refOf(h.cage.addrOf(ref) + ObjectHdrSize)":                         header,
	"heap.AllocSharedArrayBatch: ref":                                                            next,
	"heap.AllocSharedArrayBatch: Ref(off >> refShift)":                                           start,
	"heap.AllocValueArray: h.cage.refOf(addr)":                                                   start,
	"heap.checkGaps: h.cage.refOf(at)":                                                           walk,
	"heap.checkGaps: h.cage.refOf(g.end)":                                                        walk,
	"heap.checkGaps: h.cage.refOf(g.start)":                                                      walk,
	"heap.CloseCell: h.cage.refOf(h.cage.addrOf(cell) + 8)":                                      header,
	"heap.drainWorklistFast: ah.Elems - (ValueArrayHdrSize >> refShift)":                         start,
	"heap.drainWorklistFast: cah.Elems - (ValueArrayHdrSize >> refShift)":                        start,
	"heap.drainWorklistFast: h.cage.refOf(h.cage.addrOf(ah.Elems) - ValueArrayHdrSize)":          start,
	"heap.drainWorklistFast: h.cage.refOf(h.cage.addrOf(fn.Elems) - ValueArrayHdrSize)":          start,
	"heap.drainWorklistFast: ref + (ObjectHdrSize >> refShift)":                                  header,
	"heap.markSpan: h.cage.refOf(span[0])":                                                       start,
	"heap.tenure: h.cage.refOf(at)":                                                              start,
	"heap.eachObject: h.cage.refOf(at)":                                                          start,
	"heap.ElemStoreRef: elems - Ref(ValueArrayHdrSize >> refShift)":                              start,
	"heap.gapsOf: h.cage.refOf(blk.baseAddr)":                                                    walk,
	"heap.initImmortal32: Ref(base + uintptr(off))":                                              start,
	"heap.initImmortal64: Ref((ImmortalOffset + off) >> refShift)":                               start,
	"heap.inOldBlock: ref - h.cage.firstRef":                                                     step,
	"heap.noteStart: ref - h.cage.firstRef":                                                      step,
	"heap.parseFresh: h.cage.refOf(span[0])":                                                     start,
	"heap.parseFresh: ref":                                                                       next,
	"heap.parseFresh: Ref(size >> refShift)":                                                     step,
	"heap.ObjElemsStore: h.cage.refOf(h.cage.addrOf(*ep) - ValueArrayHdrSize)":                   start,
	"heap.ObjInsertProp: h.cage.refOf(h.cage.addrOf(oh.Vals) - ValueArrayHdrSize)":               start,
	"heap.ObjPropStoreRef: h.cage.refOf(valsAddr - ValueArrayHdrSize)":                           start,
	"heap.propStoreOf: h.cage.refOf(at - ValueArrayHdrSize)":                                     start,
	"heap.ObjSetElems: h.cage.refOf(h.cage.addrOf(store) + ValueArrayHdrSize)":                   header,
	"heap.ObjSetElemsLen: h.cage.refOf(h.cage.addrOf(*ep) - ValueArrayHdrSize)":                  start,
	"heap.ObjSetValn: h.cage.refOf(h.cage.addrOf(oh.Vals) - ValueArrayHdrSize)":                  start,
	"heap.ObjStoreProp: h.cage.refOf(h.cage.addrOf(oh.Vals) - ValueArrayHdrSize)":                start,
	"heap.OwnArrayElems: h.cage.refOf(h.cage.addrOf(ah.Elems) - ValueArrayHdrSize)":              start,
	"heap.OwnArrayElems: h.cage.refOf(h.cage.addrOf(newStore) + ValueArrayHdrSize)":              header,
	"heap.refAt: Ref(place >> refShift)":                                                         given,
	"heap.RefOf: h.cage.refOf(addr)":                                                             given,
	"heap.refOf: Ref((addr - c.baseAddr) >> refShift)":                                           given,
	"heap.reserveStackRegion: Ref(off >> refShift)":                                              slot,
	"heap.scan: h.cage.refOf(h.cage.addrOf(ah.Elems) - ValueArrayHdrSize)":                       start,
	"heap.scan: h.cage.refOf(h.cage.addrOf(ex.Elems) - ValueArrayHdrSize)":                       start,
	"heap.scan: h.cage.refOf(h.cage.addrOf(fn.Elems) - ValueArrayHdrSize)":                       start,
	"heap.scanObjectVals: h.cage.refOf(valsAddr - ValueArrayHdrSize)":                            start,
	"heap.scanReady: c.refOf(ch.base)":                                                           walk,
	"heap.scanReady: c.refOf(f[0])":                                                              walk,
	"heap.SetObjectPropStore: h.cage.refOf(h.cage.addrOf(propStore) + ValueArrayHdrSize)":        header,
	"heap.SlotRef: s.h.cage.refOf(s.baseAddr + uintptr(idx) * ValueSize)":                        slot,
	"heap.slowAlloc: h.cage.refOf(ptr)":                                                          start,
	"heap.trimTables: h.cage.refOf(ch.base)":                                                     walk,
	"heap.start: Ref(c.first >> refShift)":                                                       walk,
	"vm.captureLocal: r.heap.RefOf(uintptr(unsafe.Pointer(target)))":                             slot,
	"vm.openOn: r.heap.RefOf(uintptr(unsafe.Pointer(slot)))":                                     slot,
}

// far says how far from its object's beginning a reference may lead.
type far int

const (
	start    far = iota // an object's beginning
	next                // the beginning of a batch's next object
	header              // past the object's header, where what lies in it begins
	captures            // a function's properties, past its captures: anywhere, and so the scan takes it (KindFunction)
	slot                // a slot of the value stack, which is no object
	step                // a distance, not a reference
	walk                // a block or a gap of one, in a collection or a check
	given               // where its caller says: the function's own callers are listed
)

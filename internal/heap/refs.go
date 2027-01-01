package heap

import "unsafe"

// maxValues is more values than one allocation holds: a slice of them made of
// an array of as many is checked by two comparisons, which unsafe.Slice takes
// more for. The array is asked whether it is nil, by a load in a program built
// without optimizations, so it is made only where memory is mapped: at the
// address of one value at least, or of one byte of text (maxTextBytes).
const maxValues = MaxValueArrayCap

// maxTextBytes is maxValues for the bytes of a string: no less than three for
// each unit of the longest.
const maxTextBytes = 3 << 29

// SliceWords is a slice as Go lays one out. One written so and read as a slice
// takes no instruction and reads nothing at its address: that of an array's
// elements need not be mapped where it has none, whose Ref is 0 or whose store
// ends where the heap's memory does.
type SliceWords struct {
	At       unsafe.Pointer
	Len, Cap int
}

// stringWords is a string as Go lays one out. One written so and read as a
// string takes no instruction, where unsafe.String takes six to see that the
// text does not run past the end of the address space, which none of the
// heap's does: a leaf of the string built-ins reads three or four texts.
type stringWords struct {
	at unsafe.Pointer
	n  int
}

// textAt is the n bytes at p, a string's text in the heap, without a copy.
func textAt(p unsafe.Pointer, n uint32) string {
	s := stringWords{p, int(n)}
	return *(*string)(unsafe.Pointer(&s))
}

// Refs reaches the objects of one heap by their Refs, as Heap.Ptr and
// Heap.ObjectHeader do: the copy of where its cage begins, which does not
// change while the heap is open, saves whoever keeps one the loads of the heap
// and of its cage at every object it reads.
type Refs struct {
	base  unsafe.Pointer
	first uintptr // the address base is at, where a Ref is an address (32-bit)
}

// Refs is the heap's, good until it is closed.
func (h *Heap) Refs() Refs {
	if is64Bit == 1 {
		return Refs{base: h.cage.basePtr}
	}
	return Refs{h.cage.firstChunkPtr, h.cage.firstChunkAddr}
}

// Ptr is where ref's object is.
func (b *Refs) Ptr(ref Ref) unsafe.Pointer {
	if is64Bit == 1 {
		return unsafe.Add(b.base, uintptr(ref)<<refShift)
	}
	return unsafe.Add(b.base, int(uintptr(ref)-b.first))
}

// Object is the header of ref, an object.
func (b *Refs) Object(ref Ref) *ObjectHeader {
	return (*ObjectHeader)(b.Ptr(ref))
}

// Capture is the reference of capture i of the function fn, which has as many
// (Heap.FuncCaptures).
func (b *Refs) Capture(fn Ref, i uint32) Ref {
	return *(*Ref)(unsafe.Add(b.Ptr(fn), FunctionHdrSize+uintptr(i)*CaptureRefSize))
}

// CellValue is where the value of cell is now: the stack's slot of the variable
// while cell is open, and then cell's own word (CellHeader).
func (b *Refs) CellValue(cell Ref) *Value {
	return (*Value)(b.Ptr(Ref((*CellHeader)(b.Ptr(cell)).Aux32)))
}

// FlatASCII is the bytes of ref, a string, if it is of flat ASCII text that is
// not empty, and else "". A poisoned string is of no kind, and has none.
func (b *Refs) FlatASCII(ref Ref) string {
	h := (*StringHeader)(b.Ptr(ref))
	if h.Kind != KindFlatASCIIString {
		return ""
	}
	return textAt(unsafe.Add(unsafe.Pointer(h), StringHdrSize), h.ByteLen)
}

// FlatASCIILen is len(FlatASCII(ref)).
func (b *Refs) FlatASCIILen(ref Ref) int {
	h := (*StringHeader)(b.Ptr(ref))
	if h.Kind != KindFlatASCIIString {
		return 0
	}
	return int(h.ByteLen)
}

// FlatASCIIWord is the first eight bytes of FlatASCII's text and its length, 0
// where that gives none. A string's words are whole: of a shorter text, what
// follows it in the word is no part of it.
func (b *Refs) FlatASCIIWord(ref Ref) (word uint64, n int) {
	h := (*StringHeader)(b.Ptr(ref))
	if h.Kind != KindFlatASCIIString || h.ByteLen == 0 {
		return 0, 0
	}
	return *(*uint64)(unsafe.Add(unsafe.Pointer(h), StringHdrSize)), int(h.ByteLen)
}

// FlatText is FlatASCII for flat text that is not all ASCII too.
func (b *Refs) FlatText(ref Ref) string {
	h := (*StringHeader)(b.Ptr(ref))
	at := uintptr(StringHdrSize)
	if h.Kind != KindFlatASCIIString {
		if h.Kind != KindFlatUTF8String {
			return ""
		}
		at = FlatUTF8DataOffset
	}
	return textAt(unsafe.Add(unsafe.Pointer(h), at), h.ByteLen)
}

// FlatNoUnits says that ref, a string, is of flat text not all ASCII whose
// UTF-16 code units have not been made: CachedUnits16View has none.
func (b *Refs) FlatNoUnits(ref Ref) bool {
	p := b.Ptr(ref)
	return (*Header)(p).Kind == KindFlatUTF8String && *(*Ref)(unsafe.Add(p, StringHdrSize)) == RefNull
}

// StringMeta is the length of ref, a string, in UTF-16 units and in bytes, and
// its flags.
func (b *Refs) StringMeta(ref Ref) (utf16Len, byteLen uint32, flags uint16) {
	h := (*StringHeader)(b.Ptr(ref))
	return h.Length, h.ByteLen, h.Aux16
}

// PropsLen is how many properties the object of the header oh has.
func (b *Refs) PropsLen(oh *ObjectHeader) uint32 {
	if oh.Valn != 255 {
		return uint32(oh.Valn)
	}
	return b.propStore(oh).InitLen
}

// Props is the values of oh's object's properties, and no more of the room
// they have (Heap.ObjValsSlice).
func (b *Refs) Props(oh *ObjectHeader) []Value {
	if oh.Vals == RefNull {
		return nil
	}
	n := b.PropsLen(oh)
	return (*[maxValues]Value)(b.Ptr(oh.Vals))[:n:n]
}

// Payload is the Go payload of oh's object, or nil: the header has its slot's
// address, or 0 (setExtern). The object is a function, a typed array, a
// regexp, a proxy, or another exotic one whose header says it has a payload
// (HasExtern): native code writes an array's length there in an arguments
// object, which has none.
func (b *Refs) Payload(oh *ObjectHeader) any {
	if s := slotAt(&(*ExoticHeader)(unsafe.Pointer(oh)).Extern); s != nil {
		return s.Data
	}
	return nil
}

// PayloadAddr is the pointer that Payload's value is, with no look at its type,
// of an object that has one. Where a class has payloads of more than one type,
// what the caller takes it for must be what each of them begins with.
func (b *Refs) PayloadAddr(oh *ObjectHeader) unsafe.Pointer {
	return (*eface)(unsafe.Pointer(slotAt(&(*ExoticHeader)(unsafe.Pointer(oh)).Extern))).data
}

// eface is how an interface lies in memory: its type and its pointer.
type eface struct {
	_    unsafe.Pointer
	data unsafe.Pointer
}

// A slot begins with its payload (PayloadAddr).
var _ [0]struct{} = [unsafe.Offsetof(ExternSlot{}.Data)]struct{}{}

// A function's payload is where an exotic object's is.
var _ [unsafe.Offsetof(FunctionHeader{}.Extern) - unsafe.Offsetof(ExoticHeader{}.Extern)]struct{} = [0]struct{}{}

// propStore is the header of the values of oh's object, which are not in its
// own allocation.
func (b *Refs) propStore(oh *ObjectHeader) *ValueArrayHeader {
	return (*ValueArrayHeader)(unsafe.Add(b.Ptr(oh.Vals), -ValueArrayHdrSize))
}

// ElemsLen is how many elements oh's object has, which has room for them
// (ObjFlagHasExt): 0 where it has no store of them.
func (b *Refs) ElemsLen(oh *ObjectHeader) uint32 {
	return (*ArrayHeader)(unsafe.Pointer(oh)).Length
}

// ElemsWords is the words of Elems, to be read as a slice of the heap's values or
// of the VM's.
func (b *Refs) ElemsWords(oh *ObjectHeader) SliceWords {
	ah := (*ArrayHeader)(unsafe.Pointer(oh))
	return SliceWords{b.Ptr(ah.Elems), int(ah.Length), int(ah.Length)}
}

// Elems is the elements of oh's object, which has room for them
// (ObjFlagHasExt), and no more of the room in their store (ElemsRoom).
func (b *Refs) Elems(oh *ObjectHeader) []Value {
	w := b.ElemsWords(oh)
	return *(*[]Value)(unsafe.Pointer(&w))
}

// Slot is where the value at i of the array of values ref lies, which has it.
func (b *Refs) Slot(ref Ref, i uint32) *Value {
	return (*Value)(unsafe.Add(b.Ptr(ref), ValueArrayHdrSize+uintptr(i)*ValueSize))
}

// Slots is the slots of the array of values, or the ephemeron table, ref, which
// is not null and has room for one: those it has written, up to its InitLen.
func (b *Refs) Slots(ref Ref) (*ValueArrayHeader, []Value) {
	va := (*ValueArrayHeader)(b.Ptr(ref))
	return va, (*[maxValues]Value)(unsafe.Add(unsafe.Pointer(va), ValueArrayHdrSize))[:va.InitLen:va.InitLen]
}

// Elem is the element at i of oh's object, which has as many (ElemsLen).
func (b *Refs) Elem(oh *ObjectHeader, i uint32) Value {
	ah := (*ArrayHeader)(unsafe.Pointer(oh))
	return *(*Value)(unsafe.Add(b.Ptr(ah.Elems), uintptr(i)*ValueSize))
}

// ElemsStore is the store of the elements of oh's object, which has some.
func (b *Refs) ElemsStore(oh *ObjectHeader) Ref {
	return (*ArrayHeader)(unsafe.Pointer(oh)).Elems - Ref(ValueArrayHdrSize>>refShift)
}

// ElemsEnd is the store of the elements of oh's object, an array or another
// with room for them (ObjFlagHasExt), where it is the object's own and has
// room for one more, for AppendElem; else nil.
func (b *Refs) ElemsEnd(oh *ObjectHeader) *ValueArrayHeader {
	ah := (*ArrayHeader)(unsafe.Pointer(oh))
	if ah.Elems == RefNull {
		return nil
	}
	va := (*ValueArrayHeader)(unsafe.Add(b.Ptr(ah.Elems), -ValueArrayHdrSize))
	if va.IsShared() || ah.Length >= va.AllocCap {
		return nil
	}
	return va
}

// AppendElem writes val past the last element of oh's object, whose store va
// is (ElemsEnd), and returns its index. Of a val that is a heap's value the
// caller tells the barrier (Heap.ElementBarrier of ElemsStore).
func AppendElem(oh *ObjectHeader, va *ValueArrayHeader, val Value) uint32 {
	ah := (*ArrayHeader)(unsafe.Pointer(oh))
	n := ah.Length
	*(*Value)(unsafe.Add(unsafe.Pointer(va), ValueArrayHdrSize+uintptr(n)*ValueSize)) = val
	va.InitLen, ah.Length = n+1, n+1
	return n
}

// CutElems leaves oh's object the first n of its elements, of which it has
// more, and reports whether it did: not where it shares their store. What the
// slots held is overwritten: past a store's InitLen there is no reference. No
// barrier is told, which nothing that takes a reference away needs (Marking in
// steps in docs/engine-heap-design.md): what the caller keeps of the values it
// has on the stack, a root, and the others are dead or held elsewhere.
func (b *Refs) CutElems(oh *ObjectHeader, n uint32) bool {
	ah := (*ArrayHeader)(unsafe.Pointer(oh))
	va := (*ValueArrayHeader)(unsafe.Add(b.Ptr(ah.Elems), -ValueArrayHdrSize))
	if va.IsShared() {
		return false
	}
	for i := n; i < va.InitLen; i++ {
		*(*Value)(unsafe.Add(unsafe.Pointer(va), ValueArrayHdrSize+uintptr(i)*ValueSize)) = Undefined
	}
	va.InitLen, ah.Length = n, n
	return true
}

// ElemsRoom is Elems of the capacity of the elements' store
// (Heap.ObjElemsSlice).
func (b *Refs) ElemsRoom(oh *ObjectHeader) []Value {
	ah := (*ArrayHeader)(unsafe.Pointer(oh))
	if ah.Elems == RefNull {
		return nil
	}
	p := b.Ptr(ah.Elems)
	va := (*ValueArrayHeader)(unsafe.Add(p, -ValueArrayHdrSize))
	return *(*[]Value)(unsafe.Pointer(&SliceWords{p, int(ah.Length), int(va.AllocCap)}))
}

// No freed string is taken for a flat one.
var (
	_ [poisonLittle&0xff ^ uint64(KindFlatASCIIString) - 1]struct{}
	_ [poisonLittle&0xff ^ uint64(KindFlatUTF8String) - 1]struct{}
	_ [poisonBig>>56 ^ uint64(KindFlatASCIIString) - 1]struct{}
	_ [poisonBig>>56 ^ uint64(KindFlatUTF8String) - 1]struct{}
)

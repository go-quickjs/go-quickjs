package heap

import (
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/amxtest"
)

// TestGoStack is of what the scan of a goroutine's stack relies on of Go
// (gostack_check.go). Where it fails, with a new version of Go or on an
// architecture, it names what does not hold; the collector is safe there, and
// collects less often (ScansStack).
func TestGoStack(t *testing.T) {
	t.Parallel()
	if !hasGoRecord {
		t.Skipf("no way to the goroutine's record on %s", runtime.GOARCH)
	}
	if err := goStackError(); err != nil {
		t.Fatal(err)
	}
	for _, depth := range []uintptr{0, 1, 10, 500, 5000, 100_000} {
		if err := checkGoStack(depth); err != nil {
			t.Fatalf("%d calls deep: %v", depth, err)
		}
	}
	if Goroutine() == 0 {
		t.Error("the goroutine has no number")
	}
	c := make(chan uintptr)
	go func() { c <- Goroutine() }()
	if <-c == Goroutine() {
		t.Error("two goroutines have one number")
	}
}

// BenchmarkGoStackCheck is what a process spends on the check as its first
// heap is made.
func BenchmarkGoStackCheck(b *testing.B) {
	for range b.N {
		onNewStack(func() { findBounds() })
		if err := checkGoStack(500); err != nil {
			b.Fatal(err)
		}
	}
}

type scanPayload struct {
	pad  [4]uint64
	refs [2]Value
}

func (p *scanPayload) TracePayload(v *Visitor) { v.VisitValue(p.refs[0]); v.VisitValue(p.refs[1]) }

//go:noinline
func scanMake(h *Heap, s string) Ref {
	ref, err := h.AllocFlatASCIIString(s)
	if err != nil {
		panic(err)
	}
	return ref
}

// heapsApart counts what apart has given.
var heapsApart atomic.Uint32

// apart is a number for newScanned, another for each that asks in turn, for a thousand.
func apart() uint32 { return heapsApart.Add(1) % 1000 }

// newScanned is a heap whose collections read the stack, with what is dead poisoned, for a
// test that something is not held. The first objects of every heap have the same
// references, and a goroutine's stack may lie where one did that had these of another's.
// Some frames have a word there that is not written, or in part: that of a function with
// deferred calls has one byte that says which are due, and testing.tRunner, which every
// test runs under, is one. A collection takes what is left beside it for a reference, as
// it has to. So this heap's objects lie behind others, which stay, as many as at says
// (apart). Each of those is a line long, by which one of the test's lies to the next as in
// any heap: one that begins where another ends is named by the address of that end. A test
// of many heaps has one number for all: with one for each it would come by whatever such a
// word has.
func newScanned(t *testing.T, at uint32) *Heap {
	t.Helper()
	h, err := New(Config{Checks: Checks{Poison: true}})
	if err != nil {
		t.Fatal(err)
	}
	h.InFrame = func() bool { return true }
	line := strings.Repeat("-", LineSize-StringHdrSize)
	for i := range at + 3 {
		if r := scanMake(h, line); i <= at { // the others die: what shares a line with one that stays is not poisoned
			h.PinValue(StringValue(r))
		}
	}
	return h
}

//go:noinline
func scanTag(h *Heap) Value { return StringValue(scanMake(h, "valuevalue")) }

//go:noinline
func scanField(h *Heap) *byte {
	return (*byte)(unsafe.Add(h.cage.ptrAt(scanMake(h, "fieldfield")), StringHdrSize+3))
}

//go:noinline
func scanEnd(h *Heap) unsafe.Pointer {
	return unsafe.Add(h.cage.ptrAt(scanMake(h, "endendendendendx")), StringHdrSize+16)
}

//go:noinline
func scanShift(h *Heap) uintptr { return placeOf(scanMake(h, "shiftshift")) }

//go:noinline
func scanShiftField(h *Heap) uintptr { return placeOf(scanMake(h, "shiftshift")) + StringHdrSize }

// scanDelta is what ptrAt takes a reference's address apart into. On 386 the
// compiler spills it, once for the reads of an object on either side of a call
// (SUBL of the reference and the first chunk's address, in ObjSetElems and
// OwnArrayElems among others); the test's caller holds it in the same way.
// arm and mips have the subtraction of the same generic rules, so the same
// word. On 64-bit systems the base is added to a place, and the distance is
// that place.
//
//go:noinline
func scanDelta(h *Heap) uintptr {
	at := h.cage.addrOf(scanMake(h, "deltadelta"))
	if is64Bit == 1 {
		return at - h.cage.baseAddr
	}
	return at - h.cage.firstChunkAddr
}

type scanRefs struct{ refs [4]Ref }

//go:noinline
func scanFour(h *Heap) (four scanRefs) {
	a, b := scanPair(h), scanPair(h)
	return scanRefs{[4]Ref{a[0], a[1], b[0], b[1]}}
}

type scanNumbered struct {
	n   uint32
	ref Ref
}

//go:noinline
func scanBesideNumber(h *Heap) scanNumbered { return scanNumbered{6, scanMake(h, "beside")} }

//go:noinline
func scanLoop(h *Heap) (p unsafe.Pointer, n int, s string) {
	return h.Ptr(scanMake(h, "looploop") + StringHdrSize>>refShift), 8, ""
}

//go:noinline
func scanPair(h *Heap) [2]Ref { return [2]Ref{scanMake(h, "pair0pair0"), scanMake(h, "pair1pair1")} }

//go:noinline
func scanLarge(h *Heap) Ref {
	ref, err := h.AllocRawArray(1 << 20)
	if err != nil {
		panic(err)
	}
	copy(unsafe.Slice((*byte)(h.Ptr(ref+100)), 5), "large")
	return ref + 100
}

//go:noinline
func scanPay(h *Heap) *scanPayload {
	p := &scanPayload{}
	p.refs[0], p.refs[1] = scanTag(h), scanTag(h)
	o, err := h.AllocExotic(KindExotic, 0, 0, 0)
	if err != nil {
		panic(err)
	}
	h.AttachExtern(o, p, 0)
	return p
}

//go:noinline
func scanPayField(h *Heap) *Value { return &scanPay(h).refs[1] }

// scanWipe overwrites what calls that have returned left below the caller.
//
//go:noinline
func scanWipe() {
	var a [4096]uintptr
	scanWiped(&a)
}

//go:noinline
func scanWiped(a *[4096]uintptr) {
	for i := range a {
		a[i] = 0
	}
}

// scanRead is the string r names, unless it was freed.
func scanRead(h *Heap, r Ref) string {
	if !scanHas(h, h.cage.ptrAt(r)) || h.Poisoned(r) {
		return "freed"
	}
	return h.CopyGo(r)
}

// scanText is the n bytes at p, unless they are no memory of the heap's any more.
func scanText(h *Heap, p unsafe.Pointer, n int) string {
	if !scanHas(h, p) {
		return "freed"
	}
	return unsafe.String((*byte)(p), n)
}

// scanHas reports whether p is in h's memory. With 32 bits a mapping whose objects are
// all dead goes back to the system in the collection that finds them so, and another heap
// of the process may have the address at once: TestStackScanRandom's, whose objects have
// the same words in them.
func scanHas(h *Heap, p unsafe.Pointer) bool {
	if is64Bit == 1 {
		return true // the addresses are the heap's until it closes
	}
	return h.cage.dir.has(uintptr(p), 1)
}

// scanForms are the forms a variable of Go may hold a reference in, the only
// one there is over a collection, and what is read through it after.
var scanForms = []struct {
	name, want string
	run        func(h *Heap, collect func()) string
}{
	{"a value", "valuevalue", func(h *Heap, collect func()) string { v := scanTag(h); collect(); return scanRead(h, v.Ref()) }},
	{"a reference", "refrefref", func(h *Heap, collect func()) string {
		r := scanMake(h, "refrefref")
		collect()
		return scanRead(h, r)
	}},
	{"references in either half of a word", "pair0pair0pair1pair1", func(h *Heap, collect func()) string {
		p := scanPair(h)
		collect()
		return scanRead(h, p[0]) + scanRead(h, p[1])
	}},
	{"a reference into an object", "insi", func(h *Heap, collect func()) string {
		o := scanMake(h, "insi") + StringHdrSize>>refShift
		collect()
		return scanText(h, h.Ptr(o), 4)
	}},
	{"a reference into a large object", "large", func(h *Heap, collect func()) string {
		o := scanLarge(h)
		collect()
		return scanText(h, h.Ptr(o), 5)
	}},
	{"a field's address", "ldfi", func(h *Heap, collect func()) string {
		p := scanField(h)
		collect()
		return scanText(h, unsafe.Pointer(p), 4)
	}},
	{"the address of an object's end", "endendendendendx", func(h *Heap, collect func()) string {
		p := scanEnd(h)
		collect()
		return scanText(h, unsafe.Add(p, -16), 16)
	}},
	{"a reference as a byte offset", "shiftshift", func(h *Heap, collect func()) string {
		o := scanShift(h)
		collect()
		return scanText(h, h.Ptr(refAt(o+StringHdrSize)), 10)
	}},
	{"a field's byte offset", "shiftshift", func(h *Heap, collect func()) string {
		o := scanShiftField(h)
		collect()
		return scanText(h, h.Ptr(refAt(o)), 10)
	}},
	{"the distance from the heap's base", "deltadelta", func(h *Heap, collect func()) string {
		d := scanDelta(h)
		collect()
		if is64Bit == 1 {
			return scanRead(h, h.cage.refOf(h.cage.baseAddr+d))
		}
		return scanRead(h, h.cage.refOf(h.cage.firstChunkAddr+d))
	}},
	{"a payload's address", "valuevaluevaluevalue", func(h *Heap, collect func()) string {
		p := scanPay(h)
		collect()
		return scanRead(h, p.refs[0].Ref()) + scanRead(h, p.refs[1].Ref())
	}},
	{"four references copied whole", "pair0pair1pair0pair1", func(h *Heap, collect func()) string {
		four := scanFour(h)
		kept := four
		collect()
		s := ""
		for _, r := range kept.refs {
			s += scanRead(h, r)[:5]
		}
		return s
	}},
	{"a reference beside a number", "besidebeside", func(h *Heap, collect func()) string {
		b := scanBesideNumber(h)
		collect()
		return scanRead(h, b.ref) + scanRead(h, b.ref)[:b.n]
	}},
	{"a value taken apart", "valuevalue", func(h *Heap, collect func()) string {
		v := scanTag(h)
		tag, ref := uint64(v)>>32, uint32(v)
		collect()
		return scanRead(h, Value(tag<<32|uint64(ref)).Ref())
	}},
	{"an address and an index", "looploop", func(h *Heap, collect func()) string {
		p, n, s := scanLoop(h)
		for i := range n {
			collect()
			s += scanText(h, unsafe.Add(p, i), 1)
		}
		return s
	}},
	{"an address that a loop moves", "looploop", func(h *Heap, collect func()) string {
		p, n, s := scanLoop(h)
		for end := unsafe.Add(p, n); p != end; p = unsafe.Add(p, 1) {
			collect()
			s += scanText(h, p, 1)
		}
		return s
	}},
	{"an address in a payload", "valuevalue", func(h *Heap, collect func()) string {
		p := scanPayField(h)
		collect()
		return scanRead(h, p.Ref())
	}},
}

// TestStackScanForms: each form is found by a minor and by a major collection,
// by a second one too, for which the word is as it was, and without a scan
// none is, which shows that nothing else holds it.
func TestStackScanForms(t *testing.T) {
	t.Parallel()
	if goStackError() != nil {
		t.Skip("the stack is not scanned here")
	}
	if fencesDefault {
		amxtest.Skip(t) // what was freed is read
	}
	for _, f := range scanForms {
		for _, c := range []struct {
			name  string
			major [2]bool
		}{{"minor", [2]bool{false, false}}, {"major", [2]bool{true, true}}, {"minor, major", [2]bool{false, true}}} {
			run := func(on bool) (got string) {
				h, err := New(Config{NoStackScan: !on, Checks: Checks{Poison: true}})
				if err != nil {
					t.Fatal(err)
				}
				defer h.Close()
				h.InFrame = func() bool { return true }
				defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
				defer func() {
					if recover() != nil {
						got = "freed"
					}
				}()
				return strings.Clone(f.run(h, func() {
					scanWipe()
					for _, major := range c.major {
						if major {
							h.CollectMajor()
						} else {
							h.CollectMinor()
						}
					}
				}))
			}
			if got := run(true); got != f.want {
				t.Errorf("%s, %s: got %q, want %q", f.name, c.name, got, f.want)
			}
			if got := run(false); got == f.want {
				t.Errorf("%s, %s: held without a scan", f.name, c.name)
			}
		}
	}
}

// TestStackScanValuesNameNothing: a value that is no reference, a small
// negative number, an instruction of register code that jumps back and an
// address outside the heap, each in a frame of the engine's, keep no large
// object, which lie from the cage's end down.
func TestStackScanValuesNameNothing(t *testing.T) {
	t.Parallel()
	if goStackError() != nil {
		t.Skip("the stack is not scanned here")
	}
	if is64Bit == 0 {
		t.Skip("a 32-bit system's references are addresses")
	}
	for _, w := range []uint64{
		uint64(Undefined), uint64(True), uint64(FloatValue(7)), uint64(RecordValue(RecordCode, 1)), VirtualWordPrefix << 48,
		ShortBigIntBase | 5, math.Float64bits(math.Inf(-1)), ^uint64(0), uint64(math.MaxUint64 - 1<<19), 0xFFFF_FFF3,
		0xFFF3_0008_0007_003A, 0x7F3A_FC12_3458, 0xFE00_0000_0000_0000,
	} {
		if n, err := scanValue(w); err != nil {
			t.Fatal(err)
		} else if n != 0 {
			t.Errorf("%#x on the stack keeps %d bytes of large objects", w, n)
		}
	}
}

// scanValue returns how many bytes of large objects the word w on the stack
// keeps of a heap that has all the references from the cage's end down to
// 0xFF00_0000.
func scanValue(w uint64) (uint64, error) {
	h, err := New(Config{})
	if err != nil {
		return 0, err
	}
	defer h.Close()
	h.InFrame = func() bool { return true }
	if err := scanFill(h); err != nil {
		return 0, err
	}
	return scanKeeps(h, w), nil
}

// TestStackScanNumberBesideAddress: a number of 32 bits in a word whose upper
// half is that of an address of the value stack, or of the first chunk, keeps
// no large object and no small one.
func TestStackScanNumberBesideAddress(t *testing.T) {
	t.Parallel()
	if goStackError() != nil {
		t.Skip("the stack is not scanned here")
	}
	h, err := New(Config{Checks: Checks{Poison: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if h.cage.reservedSize < 2*halfWord {
		t.Skip("a small cage lies anywhere")
	}
	h.InFrame = func() bool { return true }
	stack, err := h.NewValueStack(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []uintptr{stack.baseAddr, h.cage.baseAddr + uintptr(h.cage.first)} {
		for _, n := range []int32{0, 1, 0xEE0101, 1 << 30, -1, -5000, -1 << 30} {
			if err := scanFill(h); err != nil {
				t.Fatal(err)
			}
			w := uint64(at)&^(halfWord-1) | uint64(uint32(n))
			if off := uintptr(w) - h.cage.baseAddr; off < uintptr(h.cage.reservedSize) && !h.cage.noObjects(off) && !h.cage.unused(off) {
				t.Errorf("%#x, %d beside %#x, is an address in the heap", w, n, at)
			}
			if n := scanKeeps(h, w); n != 0 {
				t.Errorf("%#x on the stack keeps %d bytes of large objects", w, n)
			}
		}
	}
}

// TestStackScanPartOfAStackAddress: what is left of an address of the value stack once a
// variable of one or two bytes has been written over its lowest ones keeps no large object,
// and neither does the address of the stack's first slot, where one that ends at a page's
// end lies as near to it as any can.
func TestStackScanPartOfAStackAddress(t *testing.T) {
	t.Parallel()
	if goStackError() != nil {
		t.Skip("the stack is not scanned here")
	}
	if is64Bit == 0 {
		t.Skip("a region begins at the page the system gives")
	}
	for _, slots := range []uint32{1 << 20, 1<<20 + 1, 5000} {
		h, err := New(Config{Checks: Checks{Poison: true}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		h.InFrame = func() bool { return true }
		for range 2 { // the second lies below the first
			stack, err := h.NewValueStack(slots)
			if err != nil {
				t.Fatal(err)
			}
			words := []uint64{uint64(stack.baseAddr)}
			for _, slot := range []uint32{0, 1, 35, slots / 2, slots - 1} {
				at := uint64(stack.baseAddr) + uint64(slot)*ValueSize
				for _, n := range []uint64{0, 1, 0x7F, 0xFF} {
					words = append(words, at&^0xFF|n, at&^0xFFFF|n, at&^0xFFFF|n<<8)
				}
			}
			for _, w := range words {
				if err := scanFillPages(h); err != nil {
					t.Fatal(err)
				}
				if n := scanKeeps(h, w); n != 0 {
					t.Errorf("a stack of %d slots at %#x: %#x on Go's stack keeps %d bytes of large objects", slots, stack.baseAddr, w, n)
				}
			}
		}
	}
}

// scanFillPages is scanFill with an object of 128 KiB that ends where its pages do.
//
//go:noinline
func scanFillPages(h *Heap) error {
	_, err := h.AllocRawArray(128<<10 - RawArrayHdrSize)
	return err
}

// scanFill allocates 128 MiB and drops the reference, which without
// optimizations stays in the frame of the call.
//
//go:noinline
func scanFill(h *Heap) error {
	_, err := h.AllocRawArray(128 << 20)
	return err
}

// TestStackScanRefBesideWhatWasThere: a reference in the lower half of a word
// whose upper half is that of an address in the heap, or of a value, left
// there by what had the word before, keeps its object, wherever in it the
// reference leads: the word reads as the address or the value.
func TestStackScanRefBesideWhatWasThere(t *testing.T) {
	t.Parallel()
	if goStackError() != nil {
		t.Skip("the stack is not scanned here")
	}
	if wide == 0 {
		t.Skip("a 32-bit system's words are one reference")
	}
	h, err := New(Config{Checks: Checks{Poison: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.InFrame = func() bool { return true }
	uppers := []uint64{TagObject >> 32, TagString >> 32}
	if is64Bit == 1 {
		first, end := uint64(h.cage.baseAddr), uint64(h.cage.baseAddr)+h.cage.reservedSize
		for hi := first >> 32; hi <= end>>32; hi++ {
			uppers = append(uppers, hi)
		}
	} else {
		// Half an address of WebAssembly's, or a small number.
		uppers = append(uppers, 0, 1, uint64(h.cage.firstChunkAddr))
	}
	addresses := 0
	for _, hi := range uppers {
		for _, major := range []bool{false, true} {
			for _, inside := range []uint64{0, 3} {
				kept, address := scanRefBeside(t, h, hi, inside, major)
				if address {
					addresses++
				}
				if !kept {
					t.Errorf("major %v: the object of a reference %d words into it beside %#x was collected", major, inside, hi)
				}
			}
		}
	}
	if addresses == 0 && is64Bit == 1 {
		t.Error("no word was an address of the heap: the test tests nothing")
	}
}

// scanRefBeside collects with a reference to a new object, or to the word
// inside of it, in the lower half of a word whose upper half is hi, and nowhere
// else. It returns whether the object was kept and whether the word is an
// address of the heap.
//
//go:noinline
func scanRefBeside(t *testing.T, h *Heap, hi, inside uint64, major bool) (kept, address bool) {
	var held [4]uint64
	scanNewRef(t, h, &held, hi, inside)
	scanWipe()
	if major {
		h.CollectMajor()
	} else {
		h.CollectMinor()
	}
	scanHold(&held)
	w := held[1]
	return !h.Poisoned(Ref(uint32(w) - uint32(inside<<(3-refShift)))), uintptr(w)-h.cage.baseAddr <= uintptr(h.cage.reservedSize)
}

//go:noinline
func scanNewRef(t *testing.T, h *Heap, held *[4]uint64, hi, inside uint64) {
	ref, err := h.AllocRawArray(64)
	if err != nil {
		t.Fatal(err)
	}
	held[1] = hi<<32 | (uint64(ref) + inside<<(3-refShift))
}

// TestStackScanAtomBesideAValuesTag: an atom in the lower half of a word whose
// upper half is a value's is told to StackAtom, as one beside anything else is.
func TestStackScanAtomBesideAValuesTag(t *testing.T) {
	t.Parallel()
	if goStackError() != nil {
		t.Skip("the stack is not scanned here")
	}
	if wide == 0 {
		t.Skip("a 32-bit system's words are one atom")
	}
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.InFrame = func() bool { return true }
	const atom = 0x00c0ffe5
	seen := false
	h.StackAtom = func(_ *Visitor, id uint32) { seen = seen || id == atom }
	for _, hi := range []uint64{0, TagObject >> 32, TagString >> 32} {
		seen = false
		var held [4]uint64
		held[1] = hi<<32 | atom
		h.CollectMajor()
		scanHold(&held)
		if !seen {
			t.Errorf("the atom beside %#x was not met", hi)
		}
	}
}

// scanBeside collects with w in a variable, and returns the bytes of the large
// objects left.
//
//go:noinline
func scanBeside(h *Heap, w uint64) uint64 {
	held := [4]uint64{0, w, w, 0}
	scanHold(&held)
	h.CollectMajor()
	scanHold(&held)
	return h.largeObjectBytes
}

//go:noinline
func scanHold(*[4]uint64) {}

// scanKeeps is how many bytes of h's large objects w keeps wherever it is asked.
// One collection may keep them for another word: Go may move a stack once it is
// wiped, as its collector halves one, to memory that has their reference, the
// same in every heap, and a frame has slots that are not written when the scan
// reads them. So it is asked again after another wipe, and on other goroutines,
// which wipe where the frame that asks will be. Their own first frame no wipe
// reaches, and it may lie on such memory too: each of them stays until the last has
// answered, for the next would else have its stack, and the same words in it.
func scanKeeps(h *Heap, w uint64) (n uint64) {
	out := make(chan uint64)
	end := make(chan struct{})
	defer close(end)
	for range 3 {
		go func() {
			scanWipe()
			scanAsk(h, w, out)
			<-end
		}()
		if n = <-out; n == 0 {
			break
		}
	}
	return n
}

// scanAsk has no slot that it does not write, and wipes where the frames of what
// it calls will be.
//
//go:noinline
func scanAsk(h *Heap, w uint64, out chan uint64) {
	scanWipe()
	out <- scanAsked(h, w)
}

//go:noinline
func scanAsked(h *Heap, w uint64) (n uint64) {
	for range 3 {
		scanWipe()
		if n = scanBeside(h, w); n == 0 {
			break
		}
	}
	return n
}

// TestStackScanSpare: a reference in the words above the goroutine's outermost
// frame, where what ran on that memory before has left it, keeps nothing, and
// one in a frame does.
func TestStackScanSpare(t *testing.T) {
	t.Parallel()
	if goStackError() != nil {
		t.Skip("the stack is not scanned here")
	}
	for _, major := range []bool{false, true} {
		scanWipe()
		scanSpareLeft(t, major)
	}
}

// TestStackSpareIsAll: the words a scan leaves out are all that Go does not
// write above a goroutine's outermost frame. New goroutines on memory full of
// a probe have it in the last of those words and in none that a scan reads
// first. A word too few keeps, on arm64 by chance in one of thousands of
// collections, what another runtime's reference there names.
//
// A goroutine that has ended leaves its stack to the next, so those of every
// round stay until the last: each round's are made of memory anew, and not of
// the stacks of the round before, or of a test's that ran before this one,
// which hold no probe. Where Go had other memory at hand for all of them, as
// stacks that the tests before have left, they end, a cycle of Go's takes those
// that nobody has from it, and it begins again.
func TestStackSpareIsAll(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	if goStackError() != nil {
		t.Skip("the stack is not scanned here")
	}
	left, read := 0, 0
	for tries := 0; tries < 100 && left == 0; tries++ {
		l, r := stackSpareLeft()
		if left, read = left+l, read+r; left == 0 {
			runtime.GC()
		}
	}
	if read != 0 {
		t.Errorf("the first word a scan reads was not written by Go in %d goroutines", read)
	}
	if left == 0 {
		t.Error("no goroutine had memory that another left: the test shows nothing")
	}
}

// stackSpareLeft returns how many of 6,000 new goroutines have the probe in the
// last word a scan leaves out, and how many in the first it reads.
func stackSpareLeft() (left, read int) {
	var ended sync.WaitGroup
	end := make(chan struct{})
	for range 20 {
		together(32, stackFill)
		var l, r atomic.Int32
		stay(300, end, &ended, func() { // the race detector takes 8,128 in all
			var buf [stackSpare + 1]uintptr
			copyStack(buf[:], 0, len(buf))
			if buf[stackSpare-1] == stackProbe {
				l.Add(1)
			}
			if buf[stackSpare] == stackProbe {
				r.Add(1)
			}
		})
		left, read = left+int(l.Load()), read+int(r.Load())
	}
	close(end)
	ended.Wait()
	return left, read
}

// together runs f on n goroutines, none of which ends before all have run it.
func together(n int, f func()) {
	var ended sync.WaitGroup
	end := make(chan struct{})
	stay(n, end, &ended, f)
	close(end)
	ended.Wait()
}

// stay runs f on n goroutines, which end, as ended has it, when end is closed.
func stay(n int, end <-chan struct{}, ended *sync.WaitGroup, f func()) {
	var ran sync.WaitGroup
	ran.Add(n)
	ended.Add(n)
	for range n {
		go func() {
			defer ended.Done()
			f()
			ran.Done()
			<-end
		}()
	}
	ran.Wait()
}

// stackFill fills 64 KB of the stack with the probe.
//
//go:noinline
func stackFill() {
	var a [8192]uintptr
	for i := range a {
		a[i] = stackProbe
	}
	runtime.KeepAlive(&a)
}

// scanSpareLeft has a frame of its own, made where the stack is wiped: the
// goroutine may have the stack of one that ran this test before, whose
// references were the same.
//
//go:noinline
func scanSpareLeft(t *testing.T, major bool) {
	h := newScanned(t, apart())
	defer h.Close()
	spare, held := scanSpare(h)
	scanWipe()
	if major {
		h.CollectMajor()
	} else {
		h.CollectMinor()
	}
	if !spareThere(&spare) {
		t.Fatalf("major %v: the words above the outermost frame are not what was written there: the test shows nothing", major)
	}
	if n := scanSpareKept(h, &spare); n != 0 {
		t.Errorf("major %v: %d of %d words above the outermost frame keep an object", major, n, len(spare))
	}
	if h.Poisoned(held) {
		t.Errorf("major %v: the reference in a variable was freed", major)
	}
}

// scanSpare writes a reference in each of the stack's spare words, and
// returns their complements, which no scan takes for them, and one more.
//
//go:noinline
func scanSpare(h *Heap) (spare [stackSpare]uintptr, held Ref) {
	for i := range spare {
		spare[i] = ^uintptr(scanMake(h, "sparespare"))
	}
	writeSpare(&spare)
	// On a 32-bit system a reference is an address, and so may be that of the
	// end of the object before it.
	scanMake(h, "between")
	return spare, scanMake(h, "heldheld")
}

// writeSpare writes the complements of spare's words to the stack's spare
// ones, the first to the outermost. It finds the stack's end itself and calls
// nothing by which the stack could move before all are written: any other call
// may have Go move it, and the end of before is then memory that Go has given
// to something else.
//
//go:noinline
//go:nosplit
//go:nocheckptr
//go:norace
func writeSpare(spare *[stackSpare]uintptr) {
	_, top := goStackTop()
	for i := range spare {
		*(*uintptr)(unsafe.Add(unsafe.Pointer(nil), top-uintptr(i+1)*wordSize)) = ^spare[i]
	}
}

// spareThere reports whether the stack's spare words are the complements of
// spare's: Go takes them with it as it moves the stack.
func spareThere(spare *[stackSpare]uintptr) bool {
	var words [stackSpare]uintptr
	copyStack(words[:], 0, len(words))
	for i, w := range words {
		if w != ^spare[i] {
			return false
		}
	}
	return true
}

// TestClearStack: what a call that is over left on the stack is gone after
// ClearStack, once for each collection, and what its caller's frames have is
// not, on a stack that is small, one that is large and one that was deep.
func TestClearStack(t *testing.T) {
	t.Parallel()
	if goStackError() != nil {
		t.Skip("the stack is not scanned here")
	}
	h, err := New(Config{Checks: Checks{Poison: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.InFrame = func() bool { return true }
	for _, depth := range []uintptr{0, 10, 500, 5000, 100_000} {
		// Between two steps Go may stop the goroutine, which lays the
		// registers it had, a probe among them, on the stack, or move the
		// stack to memory that has no probe. That is one in some thousands,
		// and what is wrong is so each time.
		said := clearAt(h, depth)
		for i := 0; i < 2 && said != ""; i++ {
			said = clearAt(h, depth)
		}
		if said != "" {
			t.Errorf("%d calls deep: %s", depth, said)
		}
	}
}

// clearAt is TestClearStack's on a goroutine of its own, depth calls deep: it
// returns what is wrong, or "".
func clearAt(h *Heap, depth uintptr) string {
	c := make(chan string)
	go func() {
		// The probes of the frames under way are there after the clears, or
		// stackProbes returns another sum.
		said := ""
		if got := stackProbes(depth, stackProbe, func() {
			stackProbes(100, stackProbe<<1, func() {})
			if !leftBelow() {
				said = "a call that is over left nothing: the test shows nothing"
				return
			}
			h.ClearStack()
			if !leftBelow() {
				said = "cleared with no collection made"
				return
			}
			h.CollectMinor()
			stackProbes(100, stackProbe<<1, func() {})
			h.ClearStack()
			if leftBelow() {
				said = "what a call that is over left is still there"
			}
		}); got != depth*(depth+1)/2 && said == "" {
			said = "a frame under way was written"
		}
		c <- said
	}()
	return <-c
}

// leftBelow reports whether one of the probes stackProbes(100, stackProbe<<1)
// leaves, or their base, is on the stack below its caller.
//
//go:noinline
//go:nosplit
//go:nocheckptr
//go:norace
func leftBelow() bool {
	var here uintptr
	p := uintptr(unsafe.Pointer(&here))
	low := goStackLow() + stackGuard // what is below, no clear touches
	for i := uintptr(16); i < 512 && p-i*wordSize > low; i++ {
		if w := *(*uintptr)(unsafe.Add(unsafe.Pointer(&here), -int(i*wordSize))); w-stackProbe<<1 <= 100 {
			return true
		}
	}
	return false
}

// scanSpareKept is how many of the objects spare has the complements of are
// kept. It has the references in its own frame, not in the test's, where the
// next heap, whose objects have the same ones, would find them.
//
//go:noinline
func scanSpareKept(h *Heap, spare *[stackSpare]uintptr) (n int) {
	for _, r := range spare {
		if !h.Poisoned(Ref(^r)) {
			n++
		}
	}
	return n
}

// TestStackScanLaterObject: a word that leads to no object is looked at again
// once one may have been allocated there.
func TestStackScanLaterObject(t *testing.T) {
	t.Parallel()
	if goStackError() != nil {
		t.Skip("the stack is not scanned here")
	}
	h, err := New(Config{Checks: Checks{Poison: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.InFrame = func() bool { return true }
	h.CollectMinor()
	// Where strings will be, in a variable over a collection before.
	var at [64]uint32
	first := uint32(scanMake(h, "first")) + 1000
	for i := range at {
		at[i] = first + uint32(i)
	}
	h.CollectMinor()
	found := -1
	for r := uint32(0); r < at[63]; {
		r = uint32(scanMake(h, "after"))
		if i := int(r) - int(first); i >= 0 && i < len(at) {
			found = i
		}
	}
	if found < 0 {
		t.Fatalf("nothing was allocated at %#x", first)
	}
	scanWipe()
	h.CollectMinor()
	if r := Ref(at[found]); h.Poisoned(r) || h.CopyGo(r) != "after" {
		t.Error("the string is gone")
	}
}

// scanLeave makes a string and leaves its reference in the 32 KB below its
// caller's frame, but for the first 512 bytes: there the small frames lie that ask
// for the collection (goStack.enter), which are read, and arm64's have a word
// not written. It returns the reference's complement, which is none.
//
//go:noinline
func scanLeave(h *Heap) Ref {
	var a [4096]uintptr
	r := scanMake(h, "left")
	for i := range a[:len(a)-64] {
		a[i] = uintptr(r)
	}
	runtime.KeepAlive(&a)
	return ^r
}

// TestStackScanSkipsItsFrames: what a call that is over left where the
// collection's own frames now are holds nothing. A frame of theirs is some
// kilobytes, most of them not written before the stack is read.
func TestStackScanSkipsItsFrames(t *testing.T) {
	t.Parallel()
	if goStackError() != nil {
		t.Skip("the stack is not scanned here")
	}
	for _, major := range []bool{false, true} {
		h := newScanned(t, apart())
		defer h.Close()
		h.CollectMinor()
		not := scanLeave(h)
		if major {
			h.CollectMajor()
		} else {
			h.CollectMinor()
		}
		if !h.Poisoned(^not) {
			t.Errorf("major %v: a word left below the collection's caller held a string", major)
		}
	}
}

// TestMinorScanListsNoOldLarge has a minor collection look at the large objects
// allocated since the last one alone, and keep of those what the stack has.
func TestMinorScanListsNoOldLarge(t *testing.T) {
	t.Parallel()
	if goStackError() != nil {
		t.Skip("the stack is not scanned here")
	}
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.InFrame = func() bool { return true }
	var old []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range old {
			v.VisitRef(r)
		}
	}
	for range 50 {
		r, err := h.AllocFlatASCIIString(strings.Repeat("old", 10_000))
		if err != nil {
			t.Fatal(err)
		}
		old = append(old, r)
	}
	h.CollectMinor()
	young := scanMake(h, strings.Repeat("young", 10_000))
	h.CollectMinor()
	if n := len(h.goStack.los); n != 1 {
		t.Errorf("a minor collection looks at %d large objects, want the one made since the last", n)
	}
	if n := len(h.oldLOS); n != 51 {
		t.Errorf("%d large objects are left, want 51", n)
	}
	if got := h.CopyGo(young); !strings.HasPrefix(got, "youngyoung") {
		t.Errorf("a large string held by a variable is %.10q", got)
	}
	h.CollectMajor()
	if n := len(h.goStack.los); n != 51 {
		t.Errorf("a major collection looks at %d large objects, want 51", n)
	}
	runtime.KeepAlive(young)
}

// TestDeepStackWaits: a stack that costs a minor collection much makes the
// next wait, and one that is flat again does not.
func TestDeepStackWaits(t *testing.T) {
	t.Parallel()
	if goStackError() != nil {
		t.Skip("the stack is not scanned here")
	}
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.InFrame = func() bool { return true }
	flat := h.trigger()
	stackProbes(50_000, stackProbe, func() {
		h.CollectMinor()
		if h.trigger() <= flat {
			t.Errorf("after a scan of %d words the next collection waits for %d bytes", len(h.goStack.words), h.trigger())
		}
	})
	h.CollectMinor()
	if h.trigger() != flat {
		t.Errorf("from a flat stack a collection waits for %d bytes, want %d", h.trigger(), flat)
	}
}

// TestStackScanRandom holds references in the forms of scanForms, one in the
// frame of another, up to 40 deep, on a stack that has other words from calls
// before, and collects at each: what a slot that nothing wrote had before, and
// where a frame lies, change what a word is read as. CI runs it with each
// version of Go, and built without optimization, since what the compiler makes
// of a reference is its own choice.
func TestStackScanRandom(t *testing.T) {
	t.Parallel()
	if goStackError() != nil {
		t.Skip("the stack is not scanned here")
	}
	rounds := 400
	if testing.Short() {
		rounds = 60
	}
	seed := uint64(time.Now().UnixNano())
	if s := os.Getenv("QJS_TEST_SEED"); s != "" {
		seed, _ = strconv.ParseUint(s, 10, 64)
	}
	for round := range rounds {
		rng := rand.New(rand.NewPCG(seed, uint64(round)))
		if err := scanRandomRound(rng); err != "" {
			t.Fatalf("round %d of QJS_TEST_SEED=%d: %s", round, seed, err)
		}
	}
}

func scanRandomRound(rng *rand.Rand) (failed string) {
	h, err := New(Config{Checks: Checks{Poison: true}})
	if err != nil {
		return err.Error()
	}
	defer h.Close()
	h.InFrame = func() bool { return true }
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	path := ""
	defer func() {
		if e := recover(); e != nil {
			failed = fmt.Sprintf("%s: %v", path, e)
		}
	}()
	budget := 60 // collections
	collect := func() {
		for range 1 + rng.IntN(2) {
			if budget--; budget < 0 {
				return
			}
			scanSoil(h, rng, 1+rng.IntN(8))
			if rng.IntN(3) == 0 {
				h.CollectMajor()
			} else {
				h.CollectMinor()
			}
			for range rng.IntN(20) {
				scanMake(h, "another in its place")
			}
		}
	}
	var nest func(depth int)
	nest = func(depth int) {
		if depth == 0 || failed != "" {
			return
		}
		f := &scanForms[rng.IntN(len(scanForms))]
		was := path
		path += "/" + f.name
		scanSoil(h, rng, 1+rng.IntN(8))
		first := true
		if got := f.run(h, func() {
			if first {
				first = false
				nest(depth - 1)
			}
			collect()
		}); got != f.want && failed == "" {
			failed = fmt.Sprintf("%s: got %q, want %q", path, got, f.want)
		}
		path = was
	}
	nest(1 + rng.IntN(40))
	return failed
}

// scanSoil leaves in the stack below its caller, n frames deep, words like
// those the engine's calls leave: addresses of the heap and of the process,
// values, places and halves of them.
//
//go:noinline
func scanSoil(h *Heap, rng *rand.Rand, n int) {
	var a [128]uint64
	base := uint64(uintptr(h.Ptr(scanMake(h, "soil"))))
	for i := range a {
		at := base + uint64(rng.IntN(1<<20))&^7
		switch rng.IntN(6) {
		case 0:
			a[i] = at
		case 1:
			a[i] = TagObject | uint64(uint32(rng.Uint64()))
		case 2:
			a[i] = TagString | at>>3&0xffff_ffff
		case 3:
			a[i] = rng.Uint64()
		case 4:
			a[i] = at &^ 0xffff_ffff
		}
	}
	if n > 1 {
		scanSoil(h, rng, n-1)
	}
	scanSoiled(&a)
}

//go:noinline
func scanSoiled(*[128]uint64) {}

// TestNoScanNoTable: the table of the places a scan has met is made for the first scan, and
// a heap that is closed before one has had none.
func TestNoScanNoTable(t *testing.T) {
	t.Parallel()
	h := newScanned(t, 0)
	if h.goStack.seen != nil {
		t.Error("a heap that has not scanned has the table")
	}
	if h.CollectMajor(); h.goStack.scans == 0 || h.goStack.seen == nil {
		t.Errorf("%d scans, and the table is %p", h.goStack.scans, h.goStack.seen)
	}
}

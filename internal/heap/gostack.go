package heap

import (
	"cmp"
	"fmt"
	"math/bits"
	"reflect"
	"slices"
	"sort"
	"unsafe"
)

// The Go code of the engine holds references in variables, which are words of
// the goroutine's stack: a value, a reference, an address in an object or in
// a payload. A collection made while such code waits for script it called
// reads the stack's words, every one, and keeps what one may refer to. It
// cannot know which words are references, so that it keeps a little more than
// is held (docs/engine-heap-design.md, "Go code and the collector"); it moves
// nothing, so that no word needs to change.
//
// What it relies on of Go is in gostack_check.go, which a process checks as its
// first heap is made. Where it does not hold no heap scans (ScansStack).
//
// References that are in Go's own heap are not found by this: who holds one
// there says so (package vm's heldrefs.go).

// goStack is what the scans of a heap keep from one to the next.
type goStack struct {
	on    bool   // this heap scans
	raw   bool   // its slots may hold what is no value (HoldsRawWords)
	scans int    // the scans made
	work  uint64 // about what the last cost, in instructions
	floor uint64 // the bytes to allocate before the next minor collection

	// The stack as the last scan found it, from its outermost word down. The
	// first words are mostly as they were: frames that have not run since.
	words []uintptr
	kept  bool // words' references were kept by the last collection
	stale bool // a collection has been made since ClearStack
	depth int  // the words above the frames of the collection that runs

	// The words above the outermost entry of the host's, which are not read (HostEnters), 0
	// for none, and the goroutine it is on; and how many the last scan did not read.
	hostEnd int
	host    uintptr
	past    int

	// open are the words that lead to a place of the heap where no object
	// was: one allocated there since may be what they refer to.
	open, found []openWord
	at          int32 // the word looked at

	// Go addresses among the words, which may be of payloads.
	pointers []uintptr
	sorted   bool
	pages    [64]uint64 // the pages of 8 KB they lie on, by their low bits
	owned    []ownedSpan
	sizes    map[uintptr]uintptr // a payload's size by its type's word
	// lastSizes are the last ones asked for, by the word's low bits.
	lastSizes [8][2]uintptr
	near      []Ref // the owners scanOwners is to look at

	// Where objects start, a bit for each reference from the first chunk on:
	// those the marks since the last major collection met and, while one
	// runs, those of the marks before it.
	starts, before []uint64
	// spare is, where addresses have 32 bits, the table that the next mark of the whole
	// heap notes in (roomForChunk).
	spare []uint64
	// young has those allocated since the last collection, for each block
	// with scanParsed at youngAt.
	young       []uint64
	blocks      []uint8 // by block: scanBlock and the like
	youngAt     []int32
	first, next []int32 // the spans of a block: its last, and each one's next
	los         []objSpan

	// The places looked for in this scan, by their low bits: 32 KB, made as the first scan
	// begins. Many a runtime ends without one.
	seen *[4096]uint64
	gen  uint64

	ready bool // scanReady has been called in this collection
}

// openWord is a word that leads to a place with no object.
type openWord struct {
	at   int32
	ref  Ref // the place
	form wordForm
}

// wordForm is what a word is read as, and so how much of an object it may
// refer to.
type wordForm uint8

const (
	wordAddress wordForm = iota // an address, or a place in bytes: any part of it
	wordRef                     // a reference in half a word: its beginning, or near it (largeHead)
)

// largeHead is how far into a large object a reference in half a word is taken
// to refer to it. Go code holds a reference to an object's beginning, or to a
// field of its header, and reaches the rest by an address: no reference is
// one into the middle but a function's to its properties, which follow its
// captures. That is not a matter of taste but a list: internal/cmd/rootcheck
// has every reference the engine makes by arithmetic or of an address, with
// how far from its object's beginning it may lead, and its test fails for one
// that is not there (TestInnerReferences). Half of any address of the process
// looks like one: taken for it, a return address into compiled code kept a
// string of 400 MB, an eightieth of all references, wherever it lay so, for as
// long as its frame was there.
const largeHead = 4096

// ownedSpan is where a payload, or a record's Go side, lies, and whose it is.
type ownedSpan struct {
	at, end uintptr
	most    uintptr // the furthest end of the spans up to this one
	ref     Ref     // the owner, or the record's number
	table   RecordTable
	record  bool
	hit     bool
}

// What a scan knows of a block.
const (
	scanBlock  = 1 << iota // it is committed
	scanFresh              // objects were allocated in it since the last collection
	scanParsed             // and young has where
)

// stackSpare is the words above a goroutine's outermost frame, which are no
// frame's: Go leaves them there and writes none, so that they have, for as
// long as the goroutine lives, what the last one on that memory left. Its
// references may be of another runtime, whose objects have the same. They are
// four words (runtime.newproc1) and what the size and the alignment of the
// architecture's smallest frame add (frameSpare).
const stackSpare = 4 + frameSpare

// stackGuard is what ClearStack leaves alone at a stack's low end, which Go
// keeps free for functions that do not ask for room.
const stackGuard = 928

// About the instructions a scan spends on a word that is as it was, on one
// that is not, and on a place of the heap looked at.
const (
	scanSameCost = 22
	scanWordCost = 250
	scanLookCost = 60
)

// ScansStack reports whether h's collections read the stack of the goroutine
// they run on. Where they do not, one is made only while no Go code holds a
// reference in a variable alone, which the runtime finds out.
func (h *Heap) ScansStack() bool { return h.goStack.on }

// Goroutine is which goroutine runs: a number that no other has at the same
// time, 0 where it cannot be told.
func Goroutine() uintptr { return goRecord() }

// copyStack copies the outermost words of the goroutine's stack, as many as
// most or all down to its caller's frame, to buf, the outermost first, where
// buf has room for them, and returns how many there are and how many of the
// first old are as they were.
// It reads the stack whatever is there, and calls nothing by which the stack
// could move.
//
//go:nosplit
//go:norace
//go:nocheckptr
func copyStack(buf []uintptr, old, most int) (n, same int) {
	var here uintptr
	_, top := goStackTop()
	all := int((top - uintptr(unsafe.Pointer(&here))) / wordSize)
	last := unsafe.Add(unsafe.Pointer(&here), (all-1)*int(wordSize)) // the outermost word
	n = min(all, most)
	old = min(old, n)
	for same < old && *(*uintptr)(unsafe.Add(last, -same*int(wordSize))) == buf[same] {
		same++
	}
	if n <= len(buf) {
		for i := same; i < n; i++ {
			buf[i] = *(*uintptr)(unsafe.Add(last, -i*int(wordSize)))
		}
	}
	return n, same
}

// readStack makes words the stack's, and returns how many of the first are
// what they were.
func (s *goStack) readStack() int {
	for {
		n, same := copyStack(s.words[:cap(s.words)], len(s.words), s.depth)
		if n <= cap(s.words) {
			s.words = s.words[:n]
			return same
		}
		grown := make([]uintptr, n+n/2+512)
		copy(grown, s.words)
		s.words = grown[:len(s.words)]
	}
}

// scanGoStack, once all else is marked, keeps what the words of the goroutine's
// stack may refer to, if Go code may wait on it for script: InFrame says.
// scanOwners then keeps the owners of the payloads they may point into. The mark
// that checkSteps compares with one in steps goes by the words that this one
// read: the stack may have been moved since to grow, and every address in it
// with it, which looks like another reference then.
func (h *Heap) scanGoStack(v *Visitor) {
	s := &h.goStack
	if !s.on || h.InFrame == nil || !h.InFrame() {
		s.work, s.pointers, s.kept = 0, s.pointers[:0], false
		return
	}
	s.scans++
	same, again := 0, h.steps.known != nil
	if !again {
		s.work, s.pointers = 0, s.pointers[:0]
		same = s.readStack()
	}
	past := s.unread()
	if v.isMajor || !s.kept || past != s.past {
		same = 0 // what is as it was may not have been read
	}
	s.past = past
	s.kept, s.sorted = true, false
	h.scanReady(v.isMajor)
	if s.seen == nil {
		s.seen = new([4096]uint64)
	}
	s.work = uint64(same)*scanSameCost + uint64(max(len(s.words)-max(same, past), 0))*scanWordCost
	// What a word that is as it was refers to was kept, and is old. Where
	// there was no object, one may be now.
	open := s.open[:0]
	for _, o := range s.open {
		if int(o.at) >= same || int(o.at) < past {
			continue
		}
		place := placeOf(o.ref)
		if b := h.cage.blockOf(place); b < uintptr(len(s.blocks)) && s.blocks[b]&(scanBlock|scanFresh) == scanBlock || h.cage.unused(place) {
			open = append(open, o)
			continue
		}
		s.at, s.found = o.at, open
		h.scanPlace(v, place, o.form)
		open = s.found
	}
	_, top := goStackTop()
	low := top - uintptr(len(s.words))*wordSize
	for i := max(same, stackSpare, past); i < len(s.words); i++ {
		w := s.words[i]
		if w == 0 {
			continue
		}
		s.at, s.found = int32(i), open
		h.scanWord(v, w)
		open = s.found
		if !again && w > 1<<16 && uint64(w)>>48 == 0 && !h.cage.reserved(w) && (w >= top || w < low) {
			s.pointers = append(s.pointers, w)
		}
	}
	s.open = open
}

// HoldsRawWords says that compiled code may leave the bits of a number in h's
// value stack from now on (Visitor.VisitLoose).
func (h *Heap) HoldsRawWords() { h.goStack.raw = true }

// VisitLoose is VisitValue for a slot that may hold what is no value: the
// bits of a number or an integer that compiled code put there, or left there
// before the slot was another's. Script chooses such bits, and can choose
// those of a reference. It keeps the object that begins where val says, if
// one does. Where there are none (HoldsRawWords), and in a heap that does not
// scan, it takes the word as it is.
func (v *Visitor) VisitLoose(val Value) {
	h := v.h
	if !val.IsHeapRef() || !h.goStack.on || !h.goStack.raw {
		v.VisitValue(val)
		return
	}
	if (v.remembered != nil || v.asMajor) && h.listed(val.Ref()) {
		v.VisitRef(val.Ref())
	}
	if v.onVisitRef != nil {
		return
	}
	if v.skipsOld && h.inOldBlock(val.Ref()) {
		return
	}
	h.loose = append(h.loose, val.Ref())
}

// visitLoose visits what VisitLoose was given, once all else that was found is
// marked: most of what a stack names is by then, as something else names it too,
// and of the blocks of those alone is it to be found out where objects begin.
func (h *Heap) visitLoose(v *Visitor) {
	h.scanReady(v.isMajor)
	for i := 0; i < len(h.loose); i++ {
		if ref := h.loose[i]; !h.markedAt(ref) && h.beginsAt(ref, v.isMajor) && !h.IsLive(ref) {
			v.VisitRef(ref)
			h.drainMarks(v)
		}
	}
	h.loose = h.loose[:0]
}

// markedAt reports whether the word that ref names reads as the header of an
// object that is marked, or old. If an object begins there it is one; and if
// none does, VisitLoose has nothing to keep there. Most values on a stack are
// such, for whose block the objects are then not looked for one by one.
func (h *Heap) markedAt(ref Ref) bool {
	b := h.cage.blockOf(placeOf(ref))
	return b < uintptr(len(h.goStack.blocks)) && h.goStack.blocks[b] != 0 && h.IsLive(ref)
}

// beginsAt reports whether an object that findObject finds begins at ref.
func (h *Heap) beginsAt(ref Ref, major bool) bool {
	place := placeOf(ref)
	if h.cage.noObjects(place) || h.cage.unused(place) {
		return false
	}
	o := h.findObject(place, major)
	h.checkFound(place, o, major)
	return o == ref
}

// Begins returns a function that reports whether an object of h's, or an
// immortal one, begins at a reference: for who reads, between two
// collections, slots that may hold what is no value (VisitLoose). It holds
// until h allocates. Where VisitLoose takes any word it says yes of any.
func (h *Heap) Begins() func(Ref) bool {
	s := &h.goStack
	if !s.on || !s.raw {
		return func(Ref) bool { return true }
	}
	ready := false
	return func(ref Ref) bool {
		if !ready {
			ready = true
			h.reconcileConsumed()
			s.before, s.ready = s.starts, false
			h.scanReady(true)
		}
		return h.beginsAt(ref, true) || immortalAt(ref)
	}
}

// A place is where a byte of the heap is, as references count: its offset in
// the cage or, on a 32-bit system, whose references are addresses, its
// address. Every reference has room for refShift bits to its left there.

// placeOf is the place ref refers to.
func placeOf(ref Ref) uintptr { return uintptr(ref) << refShift }

// refAt is the reference to a place.
func refAt(place uintptr) Ref { return Ref(place >> refShift) }

// scanWord keeps what w may refer to. Every word is read in the same way,
// whatever it looks like: as an address, as a place in bytes and, where a word
// has 64 bits, as a reference in either half, which a value has in its lower
// one. What a word looks like says nothing of what it holds: a variable of
// half a word lies beside one that nothing may have written, which has the
// upper half of the address or the value that was there before. On a 32-bit
// system a value is two words, which need not lie side by side, and its
// reference, which is an address, is one of them; there the compiler also
// keeps how far a reference is from the first chunk, which is what ptrAt adds.
// WebAssembly has both: addresses of 32 bits in words of 64.
func (h *Heap) scanWord(v *Visitor, w uintptr) {
	lo, hi := uint32(w), uint32(uint64(w)>>32)
	if v.isMajor && h.StackAtom != nil {
		h.StackAtom(v, lo)
		if wide == 1 {
			h.StackAtom(v, hi)
		}
	}
	h.scanPlace(v, w, wordAddress) // on a 32-bit system an address, on others a place
	if is64Bit == 0 {
		off := w + h.cage.firstChunkAddr // a distance from there (ptrAt)
		h.scanPlace(v, off, wordAddress)
		if w&7 == 0 {
			h.scanPlace(v, w-1, wordAddress) // an object's end
			h.scanPlace(v, off-1, wordAddress)
		}
		if wide == 1 {
			h.scanPlace(v, placeOf(Ref(lo)), wordRef)
			h.scanPlace(v, placeOf(Ref(hi)), wordRef)
		}
		return
	}
	h.scanPlace(v, placeOf(Ref(lo)), wordRef)
	h.scanPlace(v, placeOf(Ref(hi)), wordRef)
	if off := w - h.cage.baseAddr; off <= uintptr(h.cage.reservedSize) {
		h.scanPlace(v, off, wordAddress)
		if off&7 == 0 {
			h.scanPlace(v, off-1, wordAddress)
		}
	}
}

// scanPlace keeps the object that place is in, if a word of the form may refer
// to that part of it, and notes in found a place where there is none yet: an object made
// there later may be what the word refers to then, though the word is as it
// was, and so also one that chance led to a place that no object has had.
func (h *Heap) scanPlace(v *Visitor, place uintptr, form wordForm) {
	if h.cage.noObjects(place) {
		return
	}
	s := &h.goStack
	// A place met before is kept, or open for a word further out, which lives
	// longer.
	key := s.gen<<38 | uint64(form)<<36 | uint64(place)
	e := &s.seen[(place>>3^place>>15)&4095]
	if *e == key {
		return
	}
	*e = key
	s.work += scanLookCost
	if h.cage.unused(place) {
		s.found = append(s.found, openWord{s.at, refAt(place), form})
		return
	}
	if h.inMarked(place) {
		return
	}
	o := h.findObject(place, v.isMajor)
	h.checkFound(place, o, v.isMajor)
	if o == 0 {
		if !h.lineKept(place) {
			s.found = append(s.found, openWord{s.at, refAt(place), form})
		}
		return
	}
	if h.IsLive(o) || form == wordRef && place-placeOf(o) >= largeHead && h.Header(o).IsLarge() && h.Header(o).Kind != KindFunction {
		return
	}
	v.VisitRef(o)
}

// inMarked reports whether place is in an object that the marks since the last
// major collection met, by where those begin. The scan comes once all else is
// marked, so that of a block of new objects it is seldom to be found out where
// each begins.
func (h *Heap) inMarked(place uintptr) bool {
	at := h.cage.blockOf(place) * blockStarts
	s := h.goStack.starts
	return at < uintptr(len(s)) && h.startBefore(s[at:min(at+blockStarts, uintptr(len(s)))], place) != 0
}

// checkFound fails, in a heap that knows its objects one by one, where o is
// not what findObject is to find.
func (h *Heap) checkFound(place uintptr, o Ref, major bool) {
	if !h.spans.whole || h.cage.blockOf(place) >= uintptr(h.cage.numBlocks()) {
		return
	}
	if want := h.objectOf(place); want != o && (want == 0 || major || !h.IsLive(want)) {
		panic(fmt.Sprintf("heap: a scan of the stack finds byte %#x in object %#x, which is in %#x (major %v)", place, o, want, major))
	}
}

// lineKept reports whether the line of place has an object that a collection
// kept: no other is allocated on it before the next major one, but where the
// blocks' gaps are filled.
func (h *Heap) lineKept(place uintptr) bool {
	if h.gapped {
		return false
	}
	b := h.cage.blockOf(place)
	if s := &h.goStack; b >= uintptr(len(s.blocks)) || s.blocks[b]&scanBlock == 0 {
		return false
	}
	blk := (*blockHeader)(h.cage.ptrAt(refAt(place &^ BlockMask)))
	return blk.lineMarks[(place&BlockMask)>>LineShift] != 0
}

// enter notes that what its caller calls is a collection. The frames of one
// are not scanned: they hold no reference for another, and a slot of a frame
// not yet written has what an earlier call left there, or, on a stack that
// has just grown, another goroutine.
//
//go:noinline
//go:nocheckptr
func (s *goStack) enter() {
	var here uintptr
	_, top := goStackTop()
	s.depth = int((top - uintptr(unsafe.Pointer(&here))) / wordSize)
}

// ClearStack clears the goroutine's stack below its caller, if a collection
// has been made since it last did. A frame has slots that its function does
// not write -- a variable of a branch not taken, the home of an argument that
// stays in its register -- and a call laid where a deeper one was has that
// one's words there, which would keep what they refer to for as long as the
// call, or the loop that makes it, runs. The caller is a safepoint, below
// which nothing is under way and to which a loop comes back, so that what one
// collection was kept from by such a word the next is not.
func (h *Heap) ClearStack() {
	if s := &h.goStack; s.stale {
		s.stale = false
		if s.on {
			clearBelow(goStackLow() + stackGuard)
		}
	}
}

// beginGoStack is before the marks of a collection.
func (h *Heap) beginGoStack(major bool) {
	s := &h.goStack
	s.ready = false
	if !s.on {
		return
	}
	if major {
		s.before, s.starts = s.starts, nil
	}
	// A collection makes no chunk.
	if n := h.cage.numBlocks() * blockStarts; n > len(s.starts) {
		if is64Bit == 0 && major {
			if s.starts = h.spareStarts(n); s.starts != nil {
				return
			}
		}
		b := make([]uint64, n+n/8)
		copy(b, s.starts)
		s.starts = b
	}
}

// roomForChunk has the tables of where objects begin have room for the blocks of one more
// chunk, where addresses have 32 bits: the one in use, and the one that the next mark of the
// whole heap notes in, which is the one that the last left. A table is a sixty-fourth of the
// heap in one piece. Go ends the process where the system has no such piece, and within a
// collection there is no other way: so it is asked for before the chunk is, and the chunk
// refused where it is not to be had.
func (h *Heap) roomForChunk() error {
	s, m := &h.goStack, &h.steps
	if !s.on {
		return nil
	}
	n := (len(h.cage.slots.bases) + 1) * (ChunkSize / BlockSize) * blockStarts
	next := &s.spare
	if len(m.starts) != 0 {
		next = &m.starts
	}
	for _, table := range []*[]uint64{&s.starts, next} {
		if n <= len(*table) {
			continue
		}
		longer := MakeForGo[uint64](h, n+n/8, n+n/8, true)
		if longer == nil {
			if err := h.cage.refusal; err != nil {
				return err
			}
			return ErrMemoryLimit
		}
		copy(longer, *table)
		*table = longer
	}
	return nil
}

// spareStarts is the table that a mark of the whole heap notes in, all zero, for n words of
// blocks where addresses have 32 bits: nil where there is none.
func (h *Heap) spareStarts(n int) (table []uint64) {
	s, m := &h.goStack, &h.steps
	if n <= len(s.spare) {
		table, s.spare = s.spare, nil
	} else if !m.on && n <= len(m.starts) {
		table, m.starts = m.starts, nil // of a mark that was given up
	}
	clear(table)
	return table
}

// trimStarts lets go of what the tables of where objects begin have past their first n
// words, which are all that have blocks, and returns its bytes. Where addresses have 32
// bits they stay if there is no room for shorter ones beside them.
func (h *Heap) trimStarts(n int) (dead uint64) {
	s := &h.goStack
	if is64Bit == 1 {
		dead = uint64(len(s.starts)-n) * 8
		s.starts = slices.Clone(s.starts[:n])
		return dead
	}
	h.cage.slots.trim() // or the next collection has blocks past them
	for _, table := range []*[]uint64{&s.starts, &s.spare} {
		if n < len(*table) {
			if shorter := MakeForGo[uint64](h, n, n, false); shorter != nil {
				copy(shorter, *table)
				dead += uint64(len(*table)-n) * 8
				*table = shorter
			}
		}
	}
	return dead
}

// endGoStack is after a collection's marks: the next minor one waits until
// what this one spent on the stack is about a twentieth of the program's work
// since, which is some 16 instructions for each byte it allocates where it
// does little else. A stack thousands of calls deep would else be read each
// 4 MB, for as long as the program stands so deep.
func (h *Heap) endGoStack() {
	s := &h.goStack
	s.stale = true
	if len(s.before) != 0 && len(s.starts) != 0 && &s.before[0] != &s.starts[0] { // Begins has them be one
		if is64Bit == 0 {
			s.spare = s.before
		} else if h.lists() {
			h.spans.look.spare = s.before
		}
	}
	s.before = nil
	if !h.lists() {
		h.spans.fresh = h.spans.fresh[:0]
	}
	s.floor = 0
	if h.minorTrigger != 0 && h.cfg.Stress == 0 {
		s.floor = min(s.work*20/16, 32<<20)
	}
}

// startNoted reports whether a collection has noted where ref begins.
func (h *Heap) startNoted(ref Ref) bool {
	s, i := h.goStack.starts, uint64(ref-h.cage.firstRef)
	if is64Bit == 0 {
		place := placeOf(ref)
		i = uint64(h.cage.blockOf(place)*blockStarts)<<6 + uint64(place&BlockMask>>3)
	}
	return i>>6 < uint64(len(s)) && s[i>>6]&(1<<(i&63)) != 0
}

// trigger is the bytes allocated that make a minor collection due, 0 for
// none.
func (h *Heap) trigger() uint64 { return max(h.minorTrigger, h.goStack.floor) }

// noteStart is that a collection marked the object ref. A large one lies past
// starts, or in no block, and needs no note.
func (h *Heap) noteStart(ref Ref) {
	if is64Bit == 0 {
		place := placeOf(ref)
		if b := h.cage.blockOf(place); b != noBlock {
			h.goStack.starts[b*blockStarts+place&BlockMask>>9] |= 1 << (place >> 3 & 63)
		}
		return
	}
	if s, i := h.goStack.starts, uint32(ref-h.cage.firstRef)>>6; int(i) < len(s) {
		s[i] |= 1 << (ref & 63)
	}
}

// committedChunk is what blocks has of a committed chunk.
var committedChunk = func() (b [ChunkSize / BlockSize]uint8) {
	for i := range b {
		b[i] = scanBlock
	}
	return b
}()

// scanReady has findObject know of each block whether objects were allocated
// in it since the last collection, and of the large objects it is to find where
// they are, once in each collection. A minor one does nothing here for each of
// the old: a heap may hold tens of thousands.
func (h *Heap) scanReady(major bool) {
	s, c := &h.goStack, h.cage
	if s.ready {
		return
	}
	s.ready = true
	if s.gen = (s.gen + 1) & (1<<26 - 1); s.gen == 0 && s.seen != nil {
		clear(s.seen[:])
	}
	s.los = s.los[:0]
	lists := [2][]*losEntry{h.youngLOS}
	if major {
		lists[1] = h.oldLOS
	}
	for _, l := range lists {
		for _, e := range l {
			s.los = append(s.los, objSpan{e.ref, uint32(e.allocSz >> 3)})
		}
	}
	slices.SortFunc(s.los, func(a, b objSpan) int { return cmp.Compare(a.ref, b.ref) })
	n := c.numBlocks()
	if n > cap(s.blocks) {
		s.blocks, s.first, s.youngAt = make([]uint8, n+n/2), make([]int32, n+n/2), make([]int32, n+n/2)
	}
	s.blocks, s.first, s.youngAt = s.blocks[:n], s.first[:n], s.youngAt[:n]
	s.next, s.young = s.next[:0], s.young[:0]
	clear(s.blocks)
	for _, ch := range c.chunks {
		if ch.committed {
			copy(s.blocks[c.blockOf(placeOf(c.refOf(ch.base))):], committedChunk[:])
		}
	}
	c.fences.unseen(s.blocks, c)
	for i, f := range h.spans.fresh {
		b, next := c.blockOf(placeOf(c.refOf(f[0]))), int32(-1)
		if s.blocks[b]&scanFresh != 0 {
			next = s.first[b]
		}
		s.blocks[b] |= scanFresh
		s.next = append(s.next, next)
		s.first[b] = int32(i)
	}
}

// findObject is the object that place is in: one allocated since the last
// collection or, for a major collection, any. A minor one keeps the others as
// it is, and does no work for them.
func (h *Heap) findObject(place uintptr, major bool) Ref {
	s := &h.goStack
	if b := h.cage.blockOf(place); b < uintptr(len(s.blocks)) {
		if s.blocks[b]&(scanFresh|scanParsed) == scanFresh {
			h.parseFresh(b)
		}
		if s.blocks[b]&scanFresh != 0 {
			at := s.youngAt[b]
			if o := h.startBefore(s.young[at:at+blockStarts], place); o != 0 {
				return o
			}
		}
		if at := b * blockStarts; major && s.blocks[b] != 0 && at < uintptr(len(s.before)) {
			return h.startBefore(s.before[at:min(at+blockStarts, uintptr(len(s.before)))], place)
		}
		return 0
	}
	i := sort.Search(len(s.los), func(i int) bool { return placeOf(s.los[i].ref) > place }) - 1
	if i >= 0 && (place-placeOf(s.los[i].ref))>>3 < uintptr(s.los[i].size) {
		return s.los[i].ref
	}
	return 0
}

// blockStarts is the words of starts for one block.
const blockStarts = BlockSize >> 9

// startBefore is the object that place is in, of those that starts has, the
// bits of its block.
func (h *Heap) startBefore(starts []uint64, place uintptr) Ref {
	at := place & BlockMask >> 3
	i := int(at >> 6)
	if i >= len(starts) {
		i, at = len(starts)-1, uintptr(len(starts))<<6-1
	}
	w := starts[i] & (1<<(at&63+1) - 1)
	for w == 0 {
		if i--; i < 0 {
			return 0
		}
		w = starts[i]
	}
	from := place&^BlockMask + uintptr(i<<6+63-bits.LeadingZeros64(w))<<3
	if o := refAt(from); place < from+uintptr(h.AllocSize(o)) {
		return o
	}
	return 0
}

// parseFresh finds where the objects allocated since the last collection start
// in block b. It is eachObject's walk, written out: of all that the scan of a
// stack does, this is the most.
func (h *Heap) parseFresh(b uintptr) {
	s := &h.goStack
	s.blocks[b] |= scanParsed
	n := len(s.young)
	s.young = slices.Grow(s.young, blockStarts)[:n+blockStarts]
	starts := s.young[n:]
	clear(starts)
	s.youngAt[b] = int32(n)
	for i := s.first[b]; i >= 0; i = s.next[i] {
		span := h.spans.fresh[i]
		ref := h.cage.refOf(span[0])
		ptr := h.cage.ptrAt(ref)
		for left := span[1] - span[0]; left != 0; {
			size := uintptr(8)
			if w := *(*uint64)(ptr); w != 0 && w != poisonWord() {
				at := placeOf(ref) & BlockMask >> 3
				starts[at>>6] |= 1 << (at & 63)
				if size = uintptr(h.AllocSize(ref)); left < size {
					h.eachObject(span, func(Ref, uint64) {}) // which fails
				}
			}
			ref += Ref(size >> refShift)
			ptr = unsafe.Add(ptr, size)
			left -= size
		}
	}
}

// onPage reports whether one of pointers may be on the page of p.
func (s *goStack) onPage(p uintptr) bool { return s.pages[p>>19&63]>>(p>>13&63)&1 != 0 }

// youngExtern is an object with a payload, made since the last collection,
// and the pages its payload is on (pagesOf).
type youngExtern struct {
	owner Ref
	pages uint32
}

// What pagesOf's word has: the pages of a payload's first and last byte, by
// their low bits, that there is a payload to point into, and that it may be
// larger than a page, on others between.
const (
	pageBits   = 12
	pagesKnown = 1 << 24
	pagesLarge = 1 << 25
)

// pagesOf is where the payload data lies, as scanOwners asks, 0 for one that
// is no pointer.
func (s *goStack) pagesOf(data any) uint32 {
	if !s.on {
		return 0
	}
	w := (*[2]uintptr)(unsafe.Pointer(&data)) // an interface's: its type, its pointer
	last := &s.lastSizes[w[0]>>5&7]
	if last[0] != w[0] {
		last[0], last[1] = w[0], s.sizeOf(w[0], data)
	}
	if last[1] == 0 {
		return 0
	}
	return pagesAt(w[1], last[1])
}

// pagesAt is pagesOf of the size bytes at p.
func pagesAt(p, size uintptr) uint32 {
	if size > 1<<13 {
		return pagesKnown | pagesLarge
	}
	return uint32(p>>13&(1<<pageBits-1)|(p+size-1)>>13&(1<<pageBits-1)<<pageBits) | pagesKnown
}

// nearPages reports whether one of pointers may be on one of pagesOf's pages.
func (s *goStack) nearPages(pages uint32) bool {
	a, b := pages&(1<<pageBits-1), pages>>pageBits&(1<<pageBits-1)
	return (s.pages[a>>6]>>(a&63)|s.pages[b>>6]>>(b&63)|uint64(pages>>25))&1 != 0
}

// scanOwners marks the owner of each payload, and each record, whose Go side
// a word of the stack points into: Go code uses the payload, and not its
// object, whose references are the payload's to visit. All else is marked.
func (h *Heap) scanOwners(v *Visitor, live func(Ref) bool) {
	s := &h.goStack
	if len(s.pointers) == 0 {
		return
	}
	s.pages = [64]uint64{}
	for _, w := range s.pointers {
		s.pages[w>>19&63] |= 1 << (w >> 13 & 63)
	}
	// The payloads that may be pointed into. That does not change as more is
	// marked, so that one look is enough.
	s.owned = s.owned[:0]
	// Of the young ones, whose objects and slots the caches do not have, only
	// those are looked at whose payloads are on such a page.
	s.near = append(s.near[:0], h.replacedExterns...)
	for _, e := range h.youngExterns {
		if e.pages != 0 && s.nearPages(e.pages) {
			s.near = append(s.near, e.owner)
		}
	}
	lists := [2][]Ref{s.near}
	if m := &h.steps; v.isMajor && m.on && m.known == nil {
		s.near = slices.Grow(s.near, len(m.externs))
		for _, i := range m.externs {
			s.near = append(s.near, h.oldExterns[i])
		}
		lists[0], lists[1] = s.near, h.oldExterns[m.lookExtern:]
	} else if v.isMajor {
		lists[1] = h.oldExterns
	}
	typ, size := uintptr(0), uintptr(0)
	for _, list := range lists {
		for _, owner := range list {
			if live(owner) {
				continue
			}
			slot := h.externOf(owner, h.Header(owner))
			if slot == nil {
				continue
			}
			data := &slot.Data
			w := (*[2]uintptr)(unsafe.Pointer(data)) // an interface's: its type, its pointer
			if w[0] != typ {
				typ, size = w[0], s.sizeOf(w[0], *data)
			}
			// Few of them are on a page the stack points into.
			if size != 0 && (size > 1<<13 || s.onPage(w[1]) || s.onPage(w[1]+size-1)) {
				s.owned = append(s.owned, ownedSpan{at: w[1], end: w[1] + size, ref: owner})
			}
		}
	}
	if v.isMajor {
		h.scanRecords()
	}
	if len(s.owned) == 0 {
		return
	}
	if len(s.owned) > len(s.pointers) {
		for i := range s.owned {
			if o := &s.owned[i]; s.pointed(o.at, o.end) {
				h.scanHit(v, o)
			}
		}
	} else {
		slices.SortFunc(s.owned, func(a, b ownedSpan) int { return cmp.Compare(a.at, b.at) })
		most := uintptr(0)
		for i := range s.owned {
			most = max(most, s.owned[i].end)
			s.owned[i].most = most
		}
		low := s.owned[0].at
		for _, w := range s.pointers {
			if w-low >= most-low {
				continue
			}
			// Two owners may share a payload, and one payload lie in another.
			i := sort.Search(len(s.owned), func(i int) bool { return s.owned[i].at > w })
			for i--; i >= 0 && w < s.owned[i].most; i-- {
				if o := &s.owned[i]; w < o.end && !o.hit {
					o.hit = true
					h.scanHit(v, o)
				}
			}
		}
	}
	if !v.stepping {
		h.drainWorklist(v)
	}
}

// scanRecords adds the records no mark has reached to owned: a template, a
// layout or a module that Go code has a pointer to. Compiled code is reached
// by its template, or its frame.
func (h *Heap) scanRecords() {
	s := &h.goStack
	var of recordRef // the record asked: one closure does for all
	side := func(p unsafe.Pointer, size uintptr) {
		at := uintptr(p)
		if at != 0 && (s.onPage(at) || s.onPage(at+size-1)) {
			s.owned = append(s.owned, ownedSpan{at: at, end: at + size, ref: Ref(of.id), table: of.table, record: true})
		}
	}
	for tbl := range RecordTable(numRecordTables) {
		slots := h.records[tbl].slots
		for id := 1; id < len(slots); id++ {
			sl := &slots[id]
			if !sl.inUse || sl.mark == h.recordMarkGen {
				continue
			}
			if rec, ok := sl.rec.(GoSided); ok {
				of = recordRef{table: tbl, id: uint32(id)}
				rec.GoSides(side)
			}
		}
	}
}

func (h *Heap) scanHit(v *Visitor, o *ownedSpan) {
	if o.record {
		h.visitRecord(o.table, uint32(o.ref), v)
	} else {
		v.VisitRef(o.ref)
	}
}

// sizeOf is the bytes that data, of the type whose word is typ, points to: 0
// if it is no pointer.
func (s *goStack) sizeOf(typ uintptr, data any) uintptr {
	size, ok := s.sizes[typ]
	if !ok {
		if t := reflect.TypeOf(data); t != nil && t.Kind() == reflect.Pointer {
			size = t.Elem().Size()
		}
		if s.sizes == nil {
			s.sizes = map[uintptr]uintptr{}
		}
		s.sizes[typ] = size
	}
	return size
}

// pointed reports whether one of pointers is in at..end.
func (s *goStack) pointed(at, end uintptr) bool {
	if !s.sorted {
		slices.Sort(s.pointers)
		s.pointers = slices.Compact(s.pointers)
		s.sorted = true
	}
	i, _ := slices.BinarySearch(s.pointers, at)
	return i < len(s.pointers) && s.pointers[i] < end
}

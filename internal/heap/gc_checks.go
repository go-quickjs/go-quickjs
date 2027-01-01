package heap

import (
	"fmt"
	"math/bits"
	"sync/atomic"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// Checks are what a heap checks of the code around it: that whatever is used
// after a safepoint was held at it. Each may be set for a heap as it is made
// (Config) or while it stands (SetChecks).
type Checks struct {
	// Stress, where not 0, collects at every safepoint, and has the runtime
	// make as many as Every says (OnDue).
	Stress Stress
	// Every, where Stress is set, is how many back edges, or calls, the
	// runtime may run from one collection to the next (OnDue). 0 is one, up to
	// stressWhole collections, from where on each further stressWhole double
	// it, so that a long program ends.
	Every int
	// Poison overwrites every object a collection finds dead, and every line
	// it frees, so that what a reference no root held leads to is no object.
	// Stress does too. Its heap also says at each allocation past the trigger
	// that the collection asked for before has not been made (OnOverdue).
	Poison bool
	// Fences has the blocks and the large objects' memory that the heap frees be
	// unreadable, and out of use for a while (fences). It goes with Poison and
	// without: the collector's ways are those of a heap that checks nothing then.
	Fences bool
	// Gaps has the blocks filled in the gaps between their objects from the
	// first collection on, whatever is alive in them (gapsWanted).
	Gaps bool
	// Leaves has Stress overwrite nothing: a collection at every safepoint, and what
	// died as it was, but listed as dead, so that a reference to it is found though
	// its tracer passes over what is overwritten (CheckRef).
	Leaves bool
	// VerifyMinor runs an independent full-trace inclusion check before weak
	// clearing.
	VerifyMinor bool
	// Remembered, where not 0, has one of each so many minor collections begin
	// with a look at every old object, record and traced reference for a young
	// one that no barrier told of, whether or not something else keeps it
	// alive (Unremembered). Only a heap made with it, or with Poison or
	// Stress, knows its objects one by one, as that needs. One that does fails at
	// a reference to where no object begins as it is marked (CheckRef): with this
	// alone, and N large, though what died is as it was.
	Remembered int
	// VerifyHeap checks heap invariants after every collection.
	VerifyHeap bool
}

// CheckRuns counts how often each of Checks did its work, in all heaps of the
// process.
type CheckRuns struct {
	StressMinor, StressMajor atomic.Uint64 // collections a safepoint made for Stress alone
	Poison                   atomic.Uint64 // collections that overwrote a dead object
	Gaps                     atomic.Uint64 // blocks given holes between their objects
	Fences                   atomic.Uint64 // blocks and large objects made unreadable as they were freed
	FencesRefused            atomic.Uint64 // and those that were not, for too many waiting or the system's refusal
	VerifyMinor, VerifyHeap  atomic.Uint64
	Remembered               atomic.Uint64 // minor collections that began with a look at every old object
	New                      atomic.Uint64 // collections that began with a look at every new object
	Steps, StepLooks         atomic.Uint64 // marks in steps that were compared with one at a stroke, and steps after which all that was reached was looked at
	StepsKept, StepsMore     atomic.Uint64 // the objects those marks kept, and those of them that the stroke did not find
	Lists                    atomic.Uint64 // no runs, but the bytes of Go's heap that the lists of objects took as they grew, for who counts what a script has allocated there

	WeakPairs atomic.Uint64 // collections after which every pair of a weak table was looked at

	// With the fences' two counts, New, Lists and WeakPairs 64 bytes, so that the variables of Go's runtime
	// that the linker lays out after these stay where the layout lock has them.
	_ [3]uint64
}

// Ran are the process's. A run of tests that is to have a check prints them at
// its end, and one where a check it names ran not once has shown nothing of
// what the check looks for.
var Ran CheckRuns

// FencesQuiet says so, "" else, where a heap with Fences left more than a tenth of what
// it freed readable: a run of tests that found no use of it has shown little.
func (c *CheckRuns) FencesQuiet() string {
	done, refused := c.Fences.Load(), c.FencesRefused.Load()
	if refused <= (done+refused)/10 {
		return ""
	}
	return fmt.Sprintf("fences: %d parts of what was freed were fenced and %d were not, more than a tenth", done, refused)
}

// String is the counts in one line, each after its check's name.
func (c *CheckRuns) String() string {
	return fmt.Sprintf("stress-minor %d, stress-major %d, poison %d, gaps %d, fences %d, fences-refused %d, verify-minor %d, verify-heap %d, remembered %d, steps %d, step-looks %d, steps-kept %d, steps-kept-dead %d, new %d, weak-pairs %d",
		c.StressMinor.Load(), c.StressMajor.Load(), c.Poison.Load(), c.Gaps.Load(), c.Fences.Load(), c.FencesRefused.Load(), c.VerifyMinor.Load(), c.VerifyHeap.Load(), c.Remembered.Load(), c.Steps.Load(), c.StepLooks.Load(), c.StepsKept.Load(), c.StepsMore.Load(), c.New.Load(), c.WeakPairs.Load())
}

// Stress is the kind of collection a heap makes at every safepoint.
type Stress uint8

const (
	// StressMinor finds a missing root or barrier of what is young.
	StressMinor Stress = 1 + iota
	// StressMajor finds a missing root whatever its age.
	StressMajor
)

// stressWhole is how many collections Checks.Stress makes before it makes
// them half as often.
const stressWhole = 500

// dueIn is how many back edges, or calls, the runtime may run before a
// collection that is due. A major one that is wanted for more than Checks'
// Stress is due at once in every heap: where the cage's reserve is being spent
// (spaceSpent), a script has not a thousand more of them.
func (h *Heap) dueIn() int {
	switch {
	case h.cfg.Stress == 0, h.gcDue, h.majorDue, h.markDue:
		return 1
	case h.cfg.Every != 0:
		return h.cfg.Every
	}
	return 1 << min(h.stressed/stressWhole, 20)
}

// Checked reports whether h checks the code around it at all.
func (h *Heap) Checked() bool { return h.cfg.Checks != (Checks{}) }

// Stressed reports whether h collects at safepoints for Checks' Stress alone.
func (h *Heap) Stressed() bool { return h.cfg.Stress != 0 }

// Forced reports whether collections come at so many safepoints, or marks in steps
// at so many collections, that a test or its lane asks for: Checks' Stress, or
// StepMode's Every. Whoever makes fewer safepoints than the turns call for is not to.
func (h *Heap) Forced() bool { return h.cfg.Stress != 0 || h.cfg.Steps.Every != 0 }

// Due reports whether a Safepoint would collect, or let go of what the host
// dropped, or break up groups of its values, for a caller whose safepoints are
// not brought about (OnDue). In a heap under Checks' Stress it honors dueIn and
// returns true immediately for any real collection trigger.
func (h *Heap) Due() bool {
	if h.gcDue || h.majorDue || h.markDue || h.quietDue || h.stepDue() || h.hostRoots.groups.left != 0 || h.bgGoGCDone.Load() {
		return true
	}
	if h.cfg.Stress != 0 {
		n := h.dueIn()
		if n <= 1 {
			return true
		}
		h.asked++
		if h.asked%n == 0 {
			h.stressSteps = n
			return true
		}
	}
	return false
}

// DueAtEnd is Due as a call of the host's ends that Quiet says may have something to do. An
// open mark's steps go by the clock, of which the first no holds for a turn (stepDue). But a
// host that only reads comes to no turn, and one that calls short functions seldom to one; and
// each read enters for as long as the mark is open. So every quietTurns calls are as good
// as a turn: as many as Polled lets go by between two looks at the clock, and for the same
// reason, that a call may be hardly longer than the look. Whatever the call was counts, a
// read of a number too, which leaves nothing that could be counted instead.
func (h *Heap) DueAtEnd() bool {
	if m := &h.steps; m.on {
		if m.calls++; m.calls%quietTurns == 0 {
			m.noTurn = h.turns - 1
		}
	}
	return h.Due()
}

// OfGos is how much of Go's heap is h's memory, where it is taken from there
// (goMemory), or the lists by which h checks itself: Go's figures have them,
// and whoever asks what a script holds takes them off.
func (h *Heap) OfGos() uint64 {
	n := uint64(0)
	if s := &h.spans; h.lists() {
		n = uint64(cap(s.objs))*uint64(unsafe.Sizeof(objSpan{})) + uint64(cap(s.fresh))*16 + s.starts.bytes() + s.look.bytes()
	}
	n += h.verified.refs.bytes() + h.named.bytes()
	if !goMemory {
		return n
	}
	n += h.cage.committedBytes
	if is64Bit == 0 {
		n += uint64(len(h.cage.chunks)) * BlockSize // what they are aligned by
	}
	return n
}

// Quiet reports that nothing waits for a safepoint, nor may come to: no collection is
// asked for, no mark is open that steps are due of, no groups of the host's values are to
// be broken up, and no check wants its turns. It is asked by a call of the host's that
// ends without one, and notes that call (CalledSince).
func (h *Heap) Quiet() bool {
	h.called = true
	return !(h.gcDue || h.majorDue || h.markDue || h.quietDue || h.steps.on || h.idleWanted || h.hostRoots.asks.late || h.hostRoots.groups.left != 0) && h.cfg.Stress == 0 && !h.bgGoGCDone.Load()
}

// Waits reports whether anything may wait for a safepoint, for a call of the host's that
// ends within another: whatever Quiet asks about says so once it is there (wait), but for a
// look at the runtime at rest, and it stands until Waited finds it done.
func (h *Heap) Waits() bool { return h != nil && h.waits.Load() }

// wait says that something waits for a safepoint. It may be called on any goroutine.
func (h *Heap) wait() {
	if !h.waits.Load() {
		h.waits.Store(true)
	}
}

// Waited is called after the safepoint that Waits brought about, or where none could be
// made. It looks at what may wait once it has said that nothing does, so that what comes
// meanwhile, a cycle of Go's, is not missed.
func (h *Heap) Waited() {
	h.waits.Store(false)
	if h.gcDue || h.majorDue || h.markDue || h.quietDue || h.steps.on || h.hostRoots.groups.left != 0 || h.cfg.Stress != 0 || h.bgGoGCDone.Load() {
		h.waits.Store(true)
	}
}

// Makes is Quiet for a call that makes one object and its value for the host: NewHostRoot
// itself sees to the groups that are to be broken up. One made within another's need not
// ask for a look at the runtime at rest, which the other's end does; and where collections
// are held off none is made at its end.
func (h *Heap) Makes(outermost bool) bool {
	h.called = true
	return h.noGC != 0 || !(h.gcDue || h.majorDue || h.markDue || h.quietDue || h.steps.on || outermost && (h.idleWanted || h.hostRoots.asks.late)) && h.cfg.Stress == 0 && !h.bgGoGCDone.Load()
}

// Asked reports whether a Safepoint would collect, or let go of what the host
// dropped, now. Unlike Due it counts nothing.
func (h *Heap) Asked() bool {
	return h.gcDue || h.majorDue || h.markDue || h.quietDue || h.stepDue() || h.cfg.Stress != 0 || h.bgGoGCDone.Load()
}

// Wants reports whether the heap has asked for a collection that the next
// safepoint would make, and none has been made since. Within EnterNoGC and
// LeaveNoGC none would, and the last LeaveNoGC asks again. It is not said of what
// only a safepoint made anyway is to do: a step that has its time (stepDue),
// what the host dropped, Checks' Stress.
func (h *Heap) Wants() bool {
	if !h.wants() {
		return false
	}
	if h.noGC > 0 {
		h.noGCReconcile = true
		return false
	}
	return true
}

func (h *Heap) wants() bool { return h.gcDue || h.majorDue || h.markDue }

// AskAgain says that the runtime could not collect at a safepoint: in a heap
// under Checks' Stress the next one is wanted too. In any other the next slow
// allocation asks.
func (h *Heap) AskAgain() {
	if h.cfg.Stress != 0 {
		h.askStress()
	}
}

// Checks is what h checks (Config, SetChecks).
func (h *Heap) Checks() Checks { return h.cfg.Checks }

// SetChecks changes h's checks. The objects made before Poison is turned on
// are poisoned by whole lines alone.
func (h *Heap) SetChecks(c Checks) {
	h.askTaken()
	h.reconcileConsumed()
	h.cfg.Checks = c
	h.Waited()
	h.stressSteps = 0
	if c.Fences {
		h.cage.startFences(h)
	}
	h.gapped = h.gapped || c.Gaps && h.goStack.on
	if !h.lists() {
		h.spans = spanSet{fresh: h.spans.fresh}
	}
	if c.Stress != 0 {
		h.askStress()
	}
	h.reconcileLimit()
}

// TracedRefsLiveCount returns the number of slots of traced references in use.
func (h *Heap) TracedRefsLiveCount() int { return h.tracedRefs.liveCount }

// SetSteps changes how h's major collections mark, for a test of a heap that
// stands. A mark that is open is ended.
func (h *Heap) SetSteps(m StepMode) {
	if h.steps.on {
		h.CollectMajor()
	}
	h.cfg.Steps = m
}

// Poisons reports whether h overwrites what dies (Checks' Poison), and so
// whether what holds references checks them after each collection.
func (h *Heap) Poisons() bool { return h.poisons() }

// poisons reports whether h overwrites what dies.
func (h *Heap) poisons() bool { return h.cfg.Poison || h.cfg.Stress != 0 && !h.cfg.Leaves }

// Poisoned reports whether h has overwritten what ref referred to. It asks
// only of a heap that poisons (Checks), and of one that does not says no.
func (h *Heap) Poisoned(ref Ref) bool {
	return h.poisons() && (h.cage.fenced(ref) || *(*uint64)(h.cage.ptrAt(ref)) == poisonWord())
}

// OnStack reports whether a word of the goroutine's stack, as the last
// collection read it, names the object whose reference's complement not is, in
// any form that keeps it (scanWord): for a test of what is let go of, which a
// word that a call has left there may keep for as long as nothing writes over it.
// The reference itself or a place in the object, handed in or reckoned here,
// would be such a word: all is reckoned from the complement. It is of a 64-bit
// heap, and an object that has no more than its header.
func (h *Heap) OnStack(not Ref) bool {
	// The complement of the object's place: p less the place is p+comp+1.
	comp := uint64(not)<<refShift | (1<<refShift - 1) | ^uint64(1<<(32+refShift)-1)
	in := func(p uint64) bool { return p+comp+1 < ArrayHdrSize }
	for _, word := range h.goStack.words {
		w := uint64(word)
		off := w - uint64(h.cage.baseAddr)
		if in(w) || in(w<<32>>32<<refShift) || in(w>>32<<refShift) || in(off) || off&7 == 0 && in(off-1) {
			return true
		}
	}
	return false
}

// lists reports whether h keeps a list of its objects (spanSet's objs).
func (h *Heap) lists() bool { return h.cfg.Poison || h.cfg.Stress != 0 || h.cfg.Remembered != 0 }

// spanSet is where the objects of the blocks lie, which nothing else says:
// the stretches allocated since the last collection, and, while the heap
// poisons or looks at what is remembered, the objects that one left alive.
type spanSet struct {
	fresh [][2]uintptr
	objs  []objSpan
	// settled is how many of fresh objs has, but for what the last of them
	// has grown by past settledTo.
	settled   int
	settledTo uintptr
	old       int // how many of objs the last collection left

	// starts has each ref an object of a block begins at. whole says that it
	// has them all: the heap has listed its objects since it was made.
	starts refSet
	whole  bool

	look stepLook // what the looks at a mark in steps note
}

// refSet is a set of references, a bit for each, by startsShift refs a table.
type refSet struct {
	tables []*[1 << (startsShift - 6)]uint64
}

const startsShift = 18

func (s *refSet) has(ref Ref) bool {
	i := uint(ref >> startsShift)
	return i < uint(len(s.tables)) && s.tables[i] != nil && s.tables[i][ref&(1<<startsShift-1)>>6]&(1<<(ref&63)) != 0
}

func (s *refSet) add(ref Ref) {
	i := int(ref >> startsShift)
	if i >= len(s.tables) {
		s.tables = append(s.tables, make([]*[1 << (startsShift - 6)]uint64, i+1-len(s.tables))...)
	}
	if s.tables[i] == nil {
		s.tables[i] = new([1 << (startsShift - 6)]uint64)
		Ran.Lists.Add(uint64(unsafe.Sizeof(*s.tables[i])))
	}
	s.tables[i][ref&(1<<startsShift-1)>>6] |= 1 << (ref & 63)
}

func (s *refSet) remove(ref Ref) {
	if i := int(ref >> startsShift); i < len(s.tables) && s.tables[i] != nil {
		s.tables[i][ref&(1<<startsShift-1)>>6] &^= 1 << (ref & 63)
	}
}

// last is the greatest of the set from low, the first of a word's 64, up to
// ref, or RefNull.
func (s *refSet) last(low, ref Ref) Ref {
	at := uint32(ref)
	for mask := uint64(1)<<(at&63+1) - 1; ; mask = ^uint64(0) {
		word := at &^ 63
		if i := int(at >> startsShift); i < len(s.tables) && s.tables[i] != nil {
			if w := s.tables[i][at&(1<<startsShift-1)>>6] & mask; w != 0 {
				at = word + uint32(63-bits.LeadingZeros64(w))
				return Ref(at)
			}
		}
		if word <= uint32(low) {
			return RefNull
		}
		at = word - 1
	}
}

// bytes is what the set takes of Go's heap.
func (s *refSet) bytes() uint64 {
	n := uint64(cap(s.tables)) * uint64(unsafe.Sizeof(uintptr(0)))
	for _, t := range s.tables {
		if t != nil {
			n += uint64(unsafe.Sizeof(*t))
		}
	}
	return n
}

// CheckRef says what is wrong with ref, of a heap that knows its objects one by
// one (lists), whether or not it poisons what dies: an object a collection has
// freed, or an address at which none begins, which a word that is no reference
// comes to where a map or a slot says it is one. Of any other heap it knows
// nothing, and finds nothing wrong.
func (h *Heap) CheckRef(ref Ref) error {
	if !h.lists() || ref == RefNull {
		return nil
	}
	s := &h.spans
	if !s.whole {
		if h.Poisoned(ref) {
			return fmt.Errorf("heap: visited poisoned ref %#x (dangling reference)", ref)
		}
		return nil
	}
	if isImmortal(ref) {
		return nil
	}
	h.settleSpans()
	if h.listed(ref) {
		return nil
	}
	return fmt.Errorf("heap: visited ref %#x, at which no object begins: a dangling reference, or a word that is none", ref)
}

// listed reports whether an object begins at ref, once settleSpans has listed
// all there are.
func (h *Heap) listed(ref Ref) bool {
	if h.spans.starts.has(ref) {
		return true
	}
	for _, l := range [2][]*losEntry{h.youngLOS, h.oldLOS} {
		for _, e := range l {
			if e.ref == ref {
				return true
			}
		}
	}
	return false
}

type objSpan struct {
	ref  Ref
	size uint32
}

// checkNew panics, as a collection of a heap that lists its objects begins, where an
// object made since the last one, dead or alive, counts a slot that nobody has
// written: one that refers to where no object begins, or that has what overwrote the
// memory's last object. What was made since then was given only what was alive, and
// none of that has died yet. A root leads to such an object only once it is the
// program's, with its slots written; a word that a call has left on the goroutine's
// stack leads to any, one that waits in a pool of the JIT's too, and the collection
// follows what its slots hold.
//
// It looks at the slots in the heap's own memory. What an object has on Go's was
// zero before it was written.
func (h *Heap) checkNew() {
	if !h.lists() || !h.spans.whole {
		return
	}
	start := h.spanNow()
	h.settleSpans()
	for _, o := range h.spans.objs[h.spans.old:] {
		h.checkSlots(o.ref)
	}
	for _, e := range h.youngLOS {
		h.checkSlots(e.ref)
	}
	Ran.New.Add(1)
	h.notCounted(start)
}

// checkInlineFlag panics where the object ref says that its values lie in it, and they lie
// apart (ObjFlagInlineProps).
func (h *Heap) checkInlineFlag(ref Ref) {
	if o := h.ObjectHeader(ref); o.Valn == 255 && o.Aux16&ObjFlagInlineProps != 0 {
		panic(fmt.Sprintf("heap: the values of object %#x lie apart, and it says that they lie in it", uint32(ref)))
	}
}

// checkSlots is checkNew of the object ref.
func (h *Heap) checkSlots(ref Ref) {
	hdr, p := h.Header(ref), h.cage.ptrAt(ref)
	var vals []Value // a table's or a store's are its own (KindPropStore, KindValueArray)
	var refs []Ref
	switch {
	case hasLayout(hdr.Kind):
		h.checkInlineFlag(ref)
		if oh := h.ObjectHeader(ref); oh.Vals != RefNull && oh.Valn != 255 {
			vals = unsafe.Slice((*Value)(h.cage.ptrAt(oh.Vals)), int(oh.Valn))
		}
		if hdr.Kind == KindFunction {
			fn := h.FunctionHeader(ref)
			refs = unsafe.Slice((*Ref)(unsafe.Add(p, FunctionHdrSize)), FunctionCaptures(fn.FuncFlags, fn.Extra16))
			for _, val := range h.FuncValues(ref) {
				h.checkSlot(ref, val)
			}
		}
	case hdr.Kind == KindValueArray || hdr.Kind == KindPropStore:
		vals = unsafe.Slice((*Value)(unsafe.Add(p, ValueArrayHdrSize)), int(h.ValueArrayHeader(ref).InitLen))
	case hdr.Kind == KindRecordWord:
		vals = unsafe.Slice((*Value)(unsafe.Add(p, RecordWordHdrSize)), int(hdr.Aux16))
	case hdr.Kind == KindCell:
		if c := h.CellHeader(ref); c.Aux16&CellOpen == 0 {
			h.checkSlot(ref, c.Value)
		}
	case hdr.Kind == KindConsString || hdr.Kind == KindThinString:
		c := (*ConsStringObj)(p)
		h.checkSlotRef(ref, c.Left)
		h.checkSlotRef(ref, c.Right)
	case hdr.Kind == KindSliceString:
		h.checkSlotRef(ref, (*SliceStringObj)(p).Parent)
	}
	for _, val := range vals {
		h.checkSlot(ref, val)
	}
	for _, r := range refs {
		h.checkSlotRef(ref, r)
	}
}

func (h *Heap) checkSlot(owner Ref, val Value) {
	if val.IsHeapRef() {
		h.checkSlotRef(owner, val.Ref())
	} else if uint64(val) == poisonWord() && h.poisons() {
		h.unwritten(owner, "it has what overwrites the dead")
	}
}

func (h *Heap) checkSlotRef(owner, ref Ref) {
	if ref == RefNull || h.spans.starts.has(ref) {
		return
	}
	if err := h.CheckRef(ref); err != nil {
		h.unwritten(owner, err)
	}
}

func (h *Heap) unwritten(owner Ref, what any) {
	panic(fmt.Sprintf("heap: the new object %#x (kind %d, %d bytes) counts a slot that nobody has written: %v", owner, h.Header(owner).Kind, h.AllocSize(owner), what))
}

// noteSpan notes the objects allocated one after another from from up to to.
func (h *Heap) noteSpan(from, to uintptr) {
	s := &h.spans
	if n := len(s.fresh); n != 0 && s.fresh[n-1][1] == from {
		s.fresh[n-1][1] = to
		return
	}
	s.fresh = append(s.fresh, [2]uintptr{from, to})
}

// eachObject calls f with each object of a span of fresh, and its size.
func (h *Heap) eachObject(span [2]uintptr, f func(ref Ref, size uint64)) {
	for at := span[0]; at < span[1]; {
		ref := h.cage.refOf(at)
		if w := *(*uint64)(h.cage.ptrAt(ref)); w == 0 || w == poisonWord() {
			// Never written: a string the JIT's code made in a block of
			// a fixed size, which it does not fill.
			at += 8
			continue
		}
		size := h.AllocSize(ref)
		if uint64(span[1]-at) < size {
			panic(fmt.Sprintf("heap: what was allocated at %#x, %d bytes from its end, is no object: %d bytes of kind %d",
				ref, span[1]-at, size, h.Header(ref).Kind))
		}
		f(ref, size)
		at += uintptr(size)
	}
}

// settleSpans takes the objects of what was allocated since it last did into
// those it knows one by one. fresh stays as it is, for the scan of the
// goroutine's stack, until the collection's end.
func (h *Heap) settleSpans() {
	// Asked for each reference that a collection visits.
	if s := &h.spans; len(s.fresh) != s.settled || s.settled != 0 && s.fresh[s.settled-1][1] != s.settledTo {
		h.settleNew()
	}
}

func (h *Heap) settleNew() {
	s := &h.spans
	for i := max(s.settled-1, 0); i < len(s.fresh); i++ {
		f := s.fresh[i]
		if i == s.settled-1 {
			f[0] = s.settledTo
		}
		h.eachObject(f, func(ref Ref, size uint64) {
			full := len(s.objs) == cap(s.objs)
			s.objs = append(s.objs, objSpan{ref, uint32(size)})
			if full {
				Ran.Lists.Add(uint64(cap(s.objs)) * uint64(unsafe.Sizeof(objSpan{})))
			}
			s.starts.add(ref)
		})
	}
	if s.settled = len(s.fresh); s.settled != 0 {
		s.settledTo = s.fresh[s.settled-1][1]
	}
}

// poisonDead overwrites each object the collection now ending found dead,
// among live ones on a line that stays, too: sweepLines overwrites the lines
// that go. Its marks are made and what it had to release is released. A heap
// that only lists its objects forgets the dead. None of those that the one before
// left dies in a minor collection.
func (h *Heap) poisonDead(major bool) {
	h.settleSpans()
	poison := h.poisons()
	s := &h.spans
	from := s.old
	if major {
		from = 0
	}
	live, all := s.objs[:from], len(s.objs)
	for _, o := range s.objs[from:] {
		if h.IsLive(o.ref) {
			live = append(live, o)
			continue
		}
		s.starts.remove(o.ref)
		if poison {
			poisonRegion(h.cage.ptrAt(o.ref), uintptr(h.sizeNow(o)))
		}
	}
	if poison && len(live) != all {
		Ran.Poison.Add(1)
	}
	s.objs, s.old = live, len(live)
	s.fresh, s.settled = s.fresh[:0], 0
}

// freeLarge gives back the memory of a large object that died. A reference
// used past that faults, but where the memory is Go's.
func (h *Heap) freeLarge(e *losEntry, warm uint64) {
	if goMemory && h.poisons() {
		poisonRegion(h.cage.ptrAt(e.ref), uintptr(e.allocSz))
	}
	e.hold = memHold{} // a list of large objects may have e past its end still
	h.cage.freeLOSSpan(e.ref, e.spanSize, warm)
	if h.GoMarks == nil || !h.GoMarks() {
		warmOver()
	}
}

// sizeNow is the size of o, which was noted as it was made. A string the JIT's
// code makes in a block of a fixed size becomes smaller as it is written, and
// another object may lie in what it left (gapsOf).
func (h *Heap) sizeNow(o objSpan) uint32 { return min(o.size, uint32(h.AllocSize(o.ref))) }

// objectOf is the object of a block that place is in, of all that the heap has
// listed: what the scan of the goroutine's stack finds in ways of its own.
func (h *Heap) objectOf(place uintptr) Ref {
	h.settleSpans()
	// None reaches past its block.
	o := h.spans.starts.last(refAt(place&^BlockMask), refAt(place))
	if o == RefNull || place-placeOf(o) >= uintptr(h.AllocSize(o)) {
		return RefNull
	}
	return o
}

// SetMajorMinBytes has growth start no major collection below n bytes in
// use (Config.MajorMinBytes), for a test that compares two runs' caches,
// which a major collection empties wherever it lands.
func (h *Heap) SetMajorMinBytes(n uint64) { h.cfg.MajorMinBytes = n }

// HoldCycles has CycleMissed tell of no cycle until CycleSeen is called next, for a test
// that says itself which cycles a runtime hears of.
func (h *Heap) HoldCycles() { h.hostRoots.missedAt = uint32(gopace.Passed()) + 1<<30 }

// SetFreshBlocks has h allocate from empty blocks alone, not from the holes a
// collection leaves in others (Config.FreshBlocks), for a test
// that counts how often native code runs out of room and calls Go: once a
// hole, which lie where the objects that died did.
func (h *Heap) SetFreshBlocks(on bool) { h.cfg.FreshBlocks = on }

// SetMaxElems has a storage of h hold n values at the most, CardThreshold or more, for
// a test of what a longer one comes to.
func (h *Heap) SetMaxElems(n uint32) { h.maxElems = n }

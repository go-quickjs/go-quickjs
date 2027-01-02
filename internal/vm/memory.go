package vm

import (
	"errors"
	"fmt"
	"reflect"
	"runtime/metrics"
	"sync/atomic"
	"unsafe"

	"github.com/go-quickjs/go-intl/date"

	"github.com/go-quickjs/go-quickjs/internal/allocsize"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
)

// Memory limits.
//
// What a script makes is on a heap of its runtime's own (internal/heap),
// which counts what it holds, dead or alive, and beside it on Go's, one for
// all of a program's runtimes, whose collector cannot say which of them the
// memory it holds belongs to. So a runtime with a limit measures what is
// alive of both, as QuickJS's JS_ComputeMemoryUsage does: it walks what is
// reachable from its roots -- its realms, its stack and frames, its job queue
// -- and adds up what each object, string and buffer takes. The walk costs as
// much as the heap is large, so it is made when Go's heap and the runtime's
// have allocated a quarter of the limit since the last one, which the
// interrupt check asks: the cost is proportional to what the script allocates,
// as a collector's is. An allocation large enough to cross the limit at once
// -- a buffer, a repeated string -- is checked before it is made.
//
// The measurement is an estimate. What a Go closure captured is invisible to
// it, and so is anything a host holds; the sizes are the engine's own layout.
// It is not what the process uses, but it grows as the script's heap grows,
// which is what a limit has to stop.

// ErrMemoryLimit is a script having used more memory than its runtime's
// limit. Like a cancelled context, it stops the script: a try/catch that
// swallowed it would leave the memory held and the limit exceeded.
var ErrMemoryLimit = errors.New("out of memory: the runtime's memory limit was exceeded")

// memoryMeter measures a runtime's heap against its limit. Between walks it
// keeps what the last one marked with, for the next, which is not counted: a
// bit for each eight bytes of the engine's heap that hold something, the parts
// of which a walk finds unused are let go of at the walk after; the table of
// what it met on Go's heap, let go of once it is hardly used; and short lists.
type memoryMeter struct {
	limit int64
	// baseline is what the runtime's built-ins take, measured when it was
	// made, which is not the script's to pay for.
	baseline int64
	// live is the script's heap at the last measurement, and what has been
	// reserved since.
	live int64
	// allocsAt is the process's allocations at the last measurement.
	allocsAt uint64
	sample   []metrics.Sample
	reads    uint64 // how often sample was read
	// fruitless is how many measurements in a row that were made for the
	// limit being met left less than meterRoom of it free.
	fruitless int

	// seenRefs is what the walk has visited of the engine's heap, so that
	// each object, string and BigInt is counted once.
	rt       *Runtime
	epoch    uint16
	total    int64
	seenRefs refSet
	// seen is what it has visited of Go's.
	seen addrSet
	// objects, strings and parts are what it has met and not yet gone
	// through: objects, strings made of others, and runs of Go's values or of
	// the engine's. A run stays until its last is reached, and what each of it
	// leads to goes first, so that a list is as long as the heap is deep and
	// not as it is wide.
	objects []Object
	strings []String
	parts   []meterPart
	// plans says where in each type there is something to visit, and known what
	// it said of the types that interfaces last had.
	plans *meterPlans
	known [16]meterKnown
	// suspended is what of each place generators are suspended at is live,
	// for a walk that lets go of the rest (letGoSuspended), nil for others.
	suspended map[suspendedAt][]uint64
	// generators says that the last walk met a generator, or an async function.
	generators bool
	// begins reports whether an object begins at a reference (heap.Begins).
	begins func(heap.Ref) bool
	// seenLayouts is which layouts the walk has counted, by their numbers, and
	// layout the one of the last object that has none of its own, which that of
	// the next most often is.
	seenLayouts refSet
	layout      *shape
	// dictShape and dictRec are the layout and the record of the last keys a
	// for...in listed (Runtime.dictKeys), until the walk meets the object that
	// has them: what is left of them is alive by those keys alone (dictKept).
	dictShape *shape
	dictRec   *ordElems
	// realm is the realm of the function the walk counted last, which that of
	// the next most often is.
	realm *Realm
	// from is the root whose reach the walk is in, and in the last Go value
	// it looked into, which checkHeld says.
	from    string
	in      *meterPlan
	poisons bool // whether the heap can say so
	// visit is what a walk made for other than the measure asks of each
	// object, nil for none (ApartHeap).
	visit func(Object)
}

// setMemoryLimit gives the runtime a limit, measuring what its built-ins take
// so that the limit is on what the script adds.
func (r *Runtime) setMemoryLimit(limit int64) {
	if limit <= 0 {
		return
	}
	m := &memoryMeter{
		limit:  limit,
		sample: []metrics.Sample{{Name: "/gc/heap/allocs:bytes"}},
	}
	r.meter = m
	m.baseline = m.walk(r)
	m.allocsAt = m.allocated(r)
}

// allocated is how much the process (Go heap + engine heap) has allocated
// since it began.
func (m *memoryMeter) allocated(r *Runtime) uint64 {
	var goBytes uint64
	m.reads++
	metrics.Read(m.sample)
	if m.sample[0].Value.Kind() == metrics.KindUint64 {
		goBytes = m.sample[0].Value.Uint64()
	}
	if r != nil && r.heap != nil && !r.heapClosed {
		goBytes += r.heap.TotalAllocatedBytes()
	}
	return goBytes
}

// checkMemory measures the heap once enough has been allocated since it was
// last measured.
func (r *Runtime) checkMemory() error {
	m := r.meter
	if int64(m.allocated(r)-m.allocsAt) < m.apart() {
		return nil
	}
	return r.measureMemory(0)
}

// apart is how much is allocated from one measurement to the next, if the limit is not met.
func (m *memoryMeter) apart() int64 { return max(m.limit/4, 1<<20) }

// measureMemory measures the heap, reporting ErrMemoryLimit if it and need
// more bytes would be over the limit.
func (r *Runtime) measureMemory(need int64) error {
	if !r.measure(need, Undefined, 0, r.meter.live+need > r.meter.limit) {
		return r.stop(ErrMemoryLimit)
	}
	r.meter.live += need
	return nil
}

// measure measures the heap, and v, all of which holds held bytes, with it
// where the walk does not reach v, and reports whether need more bytes fit
// under the limit. Where they do not, what may be done without goes, one
// kind at a time, and where there was any of it the heap is measured anew
// (TestMeasuredAnewForWhatWentAlone): what the runtime keeps only to find it
// again, as the compiled patterns of regular expressions (cachesLetGo), what the
// functions under way are done with, and what the host has dropped its Values of,
// which is alive until Go's collector has found that and for which it is
// run. What the sites' caches and the JIT refer to needs no letting go of: they
// hold it weakly. met says that the limit was met, and not that the script has
// allocated some since the last measurement (checkMemory): a script that meets
// it again and again with next to none of it free is stopped though need fits
// (worn). What the host has dropped goes before such a measurement counts,
// since it is not the script's: a host that reads and drops a value in a loop
// was stopped with nothing alive, where Go's collector had not run for a while.
//
// It is called in the midst of built-ins, which hold what no root names, and
// collects nothing of the engine's heap: the walk counts what is alive
// alone. Over the limit it asks for a major collection, which the next
// safepoint makes, so that what is dead leaves the process too.
func (r *Runtime) measure(need int64, v Value, held int64, met bool) bool {
	m := r.meter
	defer func() { m.suspended = nil }()
	r.heap.SweepDroppedHostRoots()
	asked := false
	dropped := func() bool {
		if asked || r.heap.HostRootsLiveCount() == 0 {
			return false
		}
		asked = true
		r.findDropped()
		return true
	}
	for spare := 0; ; {
		m.live = max(0, m.walk(r)-m.baseline)
		// Read after the walk, whose own allocations are not the script's.
		m.allocsAt = m.allocated(r)
		if held != 0 && !m.reached(v) {
			m.live += held
		}
		if m.live+need <= m.limit {
			if met && m.limit-m.live < m.limit/meterRoom && dropped() {
				continue
			}
			if m.worn(met) {
				r.heap.RequestMajorGC()
				return false
			}
			if r.heap.FoundDropped(uint64(max(0, m.limit-m.apart()))) {
				// What those led to does not count. The process would have it beside all that
				// the script may have, and be over the limit before it is measured again.
				r.heap.RequestMajorGC()
			}
			return true
		}
		for more := false; !more; spare++ {
			switch spare {
			case 0:
				more = r.cachesLetGo()
			case 1:
				more = r.letGoOfDeadRegisters()
				if m.generators { // which the walk lets go of what they are done with
					m.suspended = map[suspendedAt][]uint64{}
					more = true
				}
			case 2:
				more = dropped()
			default:
				r.heap.RequestMajorGC()
				return false
			}
		}
	}
}

// cachesLetGo lets go of what the runtime keeps only to find it again, of which
// a script can have it keep as much as it likes: the patterns it has compiled,
// with the RegExps its literals may evaluate to next, the keys of the last
// object a for...in listed them of, the strings of property names, and the syntax
// trees of evaluated code that no call has run since a collection (evalTrees). It
// reports whether there was any: the heap is measured anew only then. What is cleared
// here and not asked about is there only with something that is: a literal's spares with
// its RegExp, the new key strings with the others.
func (r *Runtime) cachesLetGo() bool {
	had := len(r.regexpCache) != 0 || r.dictKeys.keys != nil || len(r.keyStrings) != 0 || len(r.evalTrees) != 0
	r.dropEvalTrees()
	r.regexpCache = nil
	for i := range r.regexpLits {
		had = had || r.regexpLits[i].re != nil
	}
	clear(r.regexpLits[:])
	for _, re := range r.realmTable {
		if re != nil && !re.recordDead {
			clear(re.regexpSpares[:])
		}
	}
	r.dictKeys = dictKeys{}
	r.keyStrings, r.keyStringsNew = nil, nil
	return had
}

// meterRoom is the part of its limit a script is to leave free, one in so
// many, to go on for good, and meterFruitless how many measurements in a row
// that find less it is let go on after.
const (
	meterRoom      = 32
	meterFruitless = 4
)

// worn reports whether the script is to stop though what it asked for would
// fit, m having just measured the heap: the limit was met and less than a
// 32nd of it was free, for the fourth time in a row. The next measurement
// comes once what this one left free is used up, so that a script living just
// under its limit had its whole heap measured, and Go's collector run for
// what its host had dropped, every few allocations.
func (m *memoryMeter) worn(met bool) bool {
	if m.limit-m.live >= m.limit/meterRoom {
		m.fruitless = 0
		return false
	}
	if met {
		m.fruitless++
	}
	return met && m.fruitless >= meterFruitless
}

// What is charged.
//
// The walk runs when the interrupt check finds enough allocated, once every
// thousand back edges or so, which is too seldom for an operation that
// writes out as much as its inputs hold: doubling a string or an array
// twenty times takes twenty turns of a loop. So what the engine itself makes
// at the script's bidding is charged as it is made, in three ways:
//
//   - An allocation whose size the script chose -- a buffer, a repeated
//     string, a join -- is reserved before it is made (reserveMemory), and
//     so are the elements of an array a built-in writes as many of as a
//     length the script gave says -- Array.from of an array-like, fill,
//     the change-by-copy methods (reserveElems).
//   - A builder, whose output can be far larger than the memory its inputs
//     hold -- a join or a template repeating one string, JSON of an array
//     holding one object many times -- reserves as it writes, in chunks,
//     everything it holds (heldMeter), since nothing the walk can reach
//     holds it yet; and an array a built-in fills from an iterator, whose
//     count it cannot know before, is charged as it grows (chargeElems).
//   - What a built-in returns is charged by its size once it is made
//     (chargeResult), and so is what a spread appends to an array
//     (chargeGrowth): an output no more than a few times its inputs cannot
//     run away in one call, only by repetition, which this stops.
//
// A charge that takes the estimate past the limit measures the heap, so
// that what the script has let go of is not held against it.

// builderChunk is how much a builder writes, and how large a result is,
// before it is charged: smaller ones are left to the walk.
const builderChunk = 64 << 10

// reserveMemory is called before allocating n bytes at once, the size of
// which the script chose: a buffer, a repeated string. One too large for
// what is left of the limit is refused before it is allocated, rather than
// noticed after.
func (r *Runtime) reserveMemory(n int) error {
	m := r.meter
	if m == nil || n <= 0 {
		return nil
	}
	if m.live+int64(n) <= m.limit {
		m.live += int64(n)
		return nil
	}
	// What was reserved may since have been let go of.
	return r.measureMemory(int64(n))
}

// matchRoom is reserveMemory for what a RegExp's match works with, before it
// grows to n bytes: how much it comes to is the pattern's and the subject's to
// say. What it grew from is counted with it, as it is there until the larger one
// is filled. It is reckoned in 64 bits, as reserveElems does.
func (r *Runtime) matchRoom(n int64) error {
	if r.stopped != nil {
		return r.stopped
	}
	m := r.meter
	if m.live+n <= m.limit {
		m.live += n
		return nil
	}
	return r.measureMemory(n)
}

// reserveInHeap is reserveMemory of what is to lie in the engine's heap, a
// string: one that finds no room there is refused too, limit or none.
func (r *Runtime) reserveInHeap(n int) error {
	if n > 0 && !r.heap.Fits(uint64(n)) {
		return r.stop(ErrMemoryLimit)
	}
	return r.reserveMemory(n)
}

// reserveElems is reserveMemory for n elements of an array a built-in is
// about to write, n a count the script chose. Under a 16 MB limit,
// Array.from({length: 2e8}) had made its 3.2 GB of elements, and a
// 32-bit process run out of address space, before its result was charged.
// What they take is reckoned in 64 bits: a length runs to 2^53, past what
// an int holds on a 32-bit platform.
func (r *Runtime) reserveElems(n int64) error {
	m := r.meter
	if m == nil || n <= 0 {
		return nil
	}
	need := n * valueSize
	if m.live+need <= m.limit {
		m.live += need
		return nil
	}
	return r.measureMemory(need)
}

// elemsCharged is what chargeElems has charged of a result: its first n
// elements, as of the measurement of the heap numbered epoch.
type elemsCharged struct {
	n     int64
	epoch uint16
}

// chargeElems charges the elements a built-in has written to o, a result
// it is filling from an iterator, whose count it cannot know before: n
// written, c what was charged of them. Each builderChunk more is charged;
// a measurement made for it adds all n where the walk does not reach o,
// which only the built-in holds. A measurement made since, by the
// interrupt check, did not reach o either, and let go of what had been
// charged for it, which is charged again: forgotten so, Array.from of an
// array's keys had run to 5 million elements under a 16 MB limit.
func (r *Runtime) chargeElems(o Object, n int64, c *elemsCharged) error {
	m := r.meter
	if m == nil || (n-c.n)*valueSize < builderChunk {
		return nil
	}
	from := c.n
	if c.epoch != m.epoch && !m.reached(Obj(o)) {
		from = 0
	}
	err := r.chargeValue(Obj(o), (n-from)*valueSize, n*valueSize)
	c.n, c.epoch = n, m.epoch
	return err
}

// heldMeter is what a builder of the script's output keeps to charge what
// it writes: its runtime, and how much of what it holds it has reserved.
// A builder made without its runtime panics the first time it charges, so
// that one cannot be left out of the count unnoticed.
type heldMeter struct {
	r    *Runtime
	paid int
}

// charge is called as a builder writes, with n the bytes it holds. Each
// builderChunk more is reserved; a measurement made for it adds all n, which
// is in no value the walk can reach.
func (h *heldMeter) charge(n int) error {
	r := h.r
	if r == nil {
		panic("vm: a builder of script output made without its runtime")
	}
	m := r.meter
	if m == nil || n-h.paid < builderChunk {
		return nil
	}
	delta := n - h.paid
	h.paid = n
	if m.live+int64(delta) <= m.limit {
		m.live += int64(delta)
		return nil
	}
	return r.measureMemory(int64(n))
}

// chargeResult charges a string or an array a built-in returned, at its
// size, where that is at least builderChunk. One the script already held --
// the array sort returns, a string returned as it was -- is charged again,
// but a measurement finds it reachable and does not count it twice.
func (r *Runtime) chargeResult(v Value) error {
	var n int64
	switch {
	case v.IsString():
		s := v.String()
		if r.heap.StringKind(heap.Ref(s)) == heap.KindConsString {
			return nil
		}
		n = int64(r.strByteLen(s))
		if r.heap.CachedUnits16View(heap.Ref(s)) != nil {
			n += int64(r.strLen(s)) * 2
		}
	case v.IsObject():
		n = int64(cap(r.objElemsRoom(v.Object()))) * valueSize
	default:
		return nil
	}
	if n < builderChunk {
		return nil
	}
	return r.chargeValue(v, n, n)
}

// chargeGrowth charges n bytes an array has grown by in one step, as a
// spread appending another array's elements grows it.
func (r *Runtime) chargeGrowth(o Object, n int64) error {
	if n < builderChunk {
		return nil
	}
	return r.chargeValue(Obj(o), n, n)
}

// chargeValue adds n more bytes that v holds to the estimate, measuring the
// heap if that takes it over the limit. A v the walk reaches is counted by
// the walk; one it does not, a result not yet stored anywhere, is added to
// it at held, all that it holds.
func (r *Runtime) chargeValue(v Value, n, held int64) error {
	m := r.meter
	if m.live+n <= m.limit {
		m.live += n
		return nil
	}
	if !r.measure(0, v, held, true) {
		return r.stop(ErrMemoryLimit)
	}
	return nil
}

// reached reports whether the walk just made visited v's object or string.
func (m *memoryMeter) reached(v Value) bool {
	return v.IsHeapRef() && m.seenRefs.has(v.HeapValue().Ref())
}

// reserveBigInt reserves the bytes a BigInt result of up to bits bits takes,
// before it is computed: a product or a power of large operands is made in
// one step, which can take far longer than the script's limit allows and
// would only be noticed after. The size limit bounds bits, so the bytes fit
// an int.
func (r *Runtime) reserveBigInt(bits int64) error {
	if r.meter == nil || bits < 1<<16 {
		return nil
	}
	return r.reserveMemory(int(bits / 8))
}

// concat joins two strings as the + operator does. The join itself is a rope
// node, but writing the rope out costs its whole length -- and a string
// joined to itself, again and again, is a rope far longer than the memory it
// holds. So the shorter side is reserved: over a string doubled n times,
// what is reserved adds up to what writing it out will take.
func (r *Runtime) concat(a, b String) (String, error) {
	al, ab, af := r.refs.StringMeta(heap.Ref(a))
	bl, bb, bf := r.refs.StringMeta(heap.Ref(b))
	if int(al)+int(bl) > maxStringLength {
		return 0, r.throwStringLength()
	}
	if r.meter != nil {
		short := a
		if bl < al {
			short = b
		}
		if err := r.reserveMemory(r.stringBytes(short)); err != nil {
			return 0, err
		}
	}
	if int(ab)+int(bb) < ropeThreshold && af&heap.StrFlagASCII != 0 && bf&heap.StrFlagASCII != 0 {
		return r.concatShort(a, b), nil
	}
	if ab+bb < ropeThreshold || al == 0 || bl == 0 || af&heap.StrFlagEndsHigh != 0 && bf&heap.StrFlagStartsLow != 0 {
		return r.strConcat(a, b), nil
	}
	// strConcat's rope, of the lengths and flags read here.
	flags := af&heap.StrFlagStartsLow | bf&heap.StrFlagEndsHigh | af&bf&heap.StrFlagASCII
	ref, err := r.heap.AllocConsStringFlags(heap.Ref(a), heap.Ref(b), al+bl, ab+bb, flags)
	if err != nil {
		panic(err)
	}
	return String(ref), nil
}

// stringBytes is what a string takes written out: a byte per code unit of
// ASCII, and up to three of anything else.
func (r *Runtime) stringBytes(s String) int {
	ul, _, f := r.heap.StringMeta(heap.Ref(s))
	if f&heap.StrFlagASCII != 0 {
		return int(ul)
	}
	return 3 * int(ul)
}

// Sizes of the engine's own structures, as the walk counts them.
var (
	objectSize  = int64(heap.ObjectHdrSize)
	propKeySize = int64(unsafe.Sizeof(propKey{}))
	shapeSize   = int64(unsafe.Sizeof(shape{}))
	// propIndexSize is an index's own struct; its table's entries are
	// slotEntrySize each, of as many as the table has room for.
	propIndexSize = int64(unsafe.Sizeof(propIndex{}))
	slotEntrySize = int64(unsafe.Sizeof(slotEntry{}))
	valueSize     = int64(unsafe.Sizeof(Value(0)))
)

// Types the walk treats specially.
var (
	objectType     = reflect.TypeOf(Object(0))
	stringType     = reflect.TypeOf(String(0))
	valueType      = reflect.TypeOf(Value(0))
	runtimePtrType = reflect.TypeOf((*Runtime)(nil))
	meterPtrType   = reflect.TypeOf((*memoryMeter)(nil))
	// The JIT's state, baseline code, and cache are not the script's memory:
	// see jitBudget. A function's register code's entry is reached from its
	// closure's code (closureCode's jitReg, jitBL), past which the walk had
	// counted the code's learned state, the script's measured memory then
	// depending on whether the JIT compiled it.
	upvalueType         = reflect.TypeOf(upvalue(0))
	closurePtrType      = reflect.TypeOf((*closure)(nil))
	closureCodePtrType  = reflect.TypeOf((*closureCode)(nil))
	jitStatePtrType     = reflect.TypeOf((*jitState)(nil))
	jitEntryPtrType     = reflect.TypeOf((*jitEntry)(nil))
	jitRegEntryPtrType  = reflect.TypeOf((*jitRegEntry)(nil))
	jitBaselinePtrType  = reflect.TypeOf((*jitBaseline)(nil))
	sharedMemoryPtrType = reflect.TypeOf((*SharedMemory)(nil))
	regexpPtrType       = reflect.TypeOf((*regexp.Regexp)(nil))
	datePtrType         = reflect.TypeOf((*date.Date)(nil))
	generatorPtrType    = reflect.TypeOf((*generator)(nil))
	valueSliceType      = reflect.TypeOf([]Value(nil))
	framePtrType        = reflect.TypeOf((*frame)(nil))
	vmPackage           = reflect.TypeOf(Runtime{}).PkgPath()
)

// What the measure leaves out.
//
// The limit is on what the script holds, its functions among it: the code
// compiled for the runtime alone and the caches its sites have (code, sites).
// Of a program that runtimes share, the code is the host's, who compiled it, and
// only what the runtime makes to run it is the script's. The text of code is
// counted with it, but for one the host gave to be run.
//
// What else the engine keeps to run a script faster is left out, in every tier:
// native code and what it is made from, what it learns for that, samples and
// pools of objects to come.  Else a script's memory depended on the tier that ran
// it: 600 small functions measured 422 KB more with the JIT on.  Native code has a
// budget of its own (jitBudget); the rest is of a fixed size.
//
// The patterns the runtime has compiled (regexpCache, regexpLits) and the keys
// it has listed (dictKeys) are of no such size: a script makes them as long as
// it likes. They are measured, and let go of before a script is held to be over
// its limit (cachesLetGo).

// keptForSpeed are the fields the measure leaves out so.
var keptForSpeed = map[string]bool{
	"Runtime.jitFields":        true,
	"Runtime.absentObj":        true, // what native code reads of a property found nowhere
	"Runtime.arraySamples":     true, // layouts of array literals to come
	"Runtime.siteSamples":      true, // object literals', and the pools native code takes them from
	"Runtime.concats":          true, // what strings were last joined
	"Runtime.concatMemo":       true,
	"Runtime.caseMemo":         true,
	"Runtime.numberStrings":    true, // numbers' strings and strings' numbers
	"Runtime.keyStrings":       true, // property names' strings, held weakly; walk counts the list's room
	"dictKeys.rec":             true, // counted with its object, or by dictKept
	"Runtime.forInLast":        true, // iterators to use again
	"Runtime.ofLast":           true,
	"runtimeTail.genLast":      true,
	"Runtime.ctorsKnown":       true,
	"Runtime.typedNative":      true,
	"Runtime.typedRuns":        true,
	"Runtime.asmHeaps":         true,
	"Runtime.nativeCounts":     true,
	"Runtime.splitBuf":         true,
	"Runtime.comma":            true, // strings the engine makes once
	"Runtime.intStrings":       true,
	"Runtime.charStrings":      true,
	"Runtime.latin1Strings":    true,
	"Runtime.wordStrings":      true,
	"Runtime.typeofStrs":       true,
	"Realm.jitRealmFields":     true,
	"Realm.spanBuf":            true,
	"legacyRegExpStatics.bufs": true,
}

// collectorsOwn are the fields that no walk visits: the atoms' free and marks,
// the major collection's bookkeeping, which grows as collections are made.
var collectorsOwn = map[string]bool{"atomTable.free": true, "atomTable.marks": true}

// typesForSpeed are the types of the package it leaves out wherever they are:
// register code, which is counted with its function (code), what a layout has
// beside its keys, which all is caches, what says whether a prototype chain is as
// a cache or a compile found it, the code that relies on something, and the
// regular expressions' results to use again. Layouts are among them, and their
// tree, since a layout is counted by its objects (layouts).
var typesForSpeed = map[string]bool{
	"shape":          true,
	"shapeTree":      true,
	"regCode":        true,
	"protoCell":      true,
	"shapeSide":      true,
	"jitDeps":        true,
	"insideDeps":     true,
	"globalCells":    true,
	"elemsWatch":     true,
	"execReuseTable": true,
	"jitRegExpRealm": true,
}

// closureCode counts what a function's template in the runtime holds: its names
// and constants, the caches its sites have, and, of code compiled for the
// runtime alone, the code.
func (m *memoryMeter) closureCode(cc *closureCode) {
	if m.has(unsafe.Pointer(cc)) {
		return
	}
	m.total += int64(unsafe.Sizeof(*cc)) + int64(cap(cc.names))*int64(unsafe.Sizeof(Atom(0)))
	m.look(m.plans.consts, unsafe.Pointer(&cc.consts))
	m.value(cc.name.v)
	m.addObject(cc.env)
	if s := cc.sharedFn; s != nil {
		m.total += int64(unsafe.Sizeof(*s)) + int64(unsafe.Sizeof(heap.ExternSlot{}))
	}
	if m.plans.all {
		return // of the runtime's objects alone
	}
	if cc.recordID == 0 {
		return
	}
	m.total += int64(templateBytes) - int64(unsafe.Sizeof(*cc))
	cl := m.rt.templateTable[cc.recordID]
	if cl == nil {
		return
	}
	m.sites(cc, cl.fn)
	if s := cl.fn.Script; s != nil && s.Own {
		m.code(cl.fn, false)
	}
}

// sites counts the caches of the sites of cc's function, fn, once it has run.
// Those of its calls and its globals' epochs, which a turn's end lets go and some
// tiers do not make, count as if they were there: a script is held to have the
// same in every tier.
func (m *memoryMeter) sites(cc *closureCode, fn *bytecode.Function) {
	n := cap(cc.ic) * (int(unsafe.Sizeof(propCache{})) + 8)
	for i := range cc.ic {
		p := cc.ic[i].poly
		if p == nil || p.n == 0 && p.mega == nil {
			continue // none, or what the JIT alone has seen there (jitNoteSeen)
		}
		n += int(unsafe.Sizeof(*p) - unsafe.Sizeof(p.seen))
		if p.mega != nil {
			n += int(unsafe.Sizeof(*p.mega))
			if p.mega.own != nil {
				n += int(unsafe.Sizeof(*p.mega.own))
			}
		}
	}
	if c := fn.RegCompiled(); c != nil && (cc.names != nil || cc.consts != nil || cc.ic != nil || cc.reg != nil || cc.regTaken) {
		n += c.CallSites * int(unsafe.Sizeof(regCallCache{}))
	}
	if cc.fwd != nil {
		n += int(unsafe.Sizeof(*cc.fwd))
	}
	if cc.ctorInit != nil {
		n += int(unsafe.Sizeof(*cc.ctorInit))
	}
	if a := cc.arrays; a != nil {
		n += cap(*a) * int(unsafe.Sizeof((*arrayRoom)(nil))+unsafe.Sizeof(arrayRoom{}))
	}
	m.total += int64(n)
}

// code counts fn, a function of code compiled for the runtime alone, with its
// text and the functions in it, which it keeps whether or not they were ever
// made. tree says that the syntax tree fn has is counted with that of a
// function it is in.
func (m *memoryMeter) code(fn *bytecode.Function, tree bool) {
	if m.has(unsafe.Pointer(fn)) {
		return
	}
	m.total += int64(fn.Kept())
	if s := fn.Script; s != nil && !m.has(unsafe.Pointer(s)) {
		m.total += int64(s.Kept())
	}
	if c := (*regCode)(atomic.LoadPointer(&fn.VMCode)); c != nil {
		m.total += c.size()
	} else if !tree {
		if n := fn.Reg.EvalAST(); n != 0 {
			m.total += int64(n)
			tree = true
		} else if b := fn.Block(); b != nil && !m.has(unsafe.Pointer(b)) {
			m.total += int64(b.Bytes)
			for _, in := range b.Kept {
				m.code(in, false)
			}
		}
	}
	fn.EachKept(func(in *bytecode.Function) { m.code(in, tree) })
}

// size is what c takes, without the register code it was made of.
func (c *regCode) size() int64 {
	const word = unsafe.Sizeof(uintptr(0))
	n := unsafe.Sizeof(*c) + uintptr(cap(c.leafOps))*unsafe.Sizeof(regLeafOp{}) + uintptr(cap(c.reuse)+cap(c.switches))*word +
		uintptr(cap(c.initPlan))*4 + uintptr(cap(c.fwdArgs))*unsafe.Sizeof(fwdArg{})
	for _, s := range c.reuse {
		for ; s != nil; s = s.native {
			n += unsafe.Sizeof(*s)
		}
	}
	for _, t := range c.switches {
		n += unsafe.Sizeof(*t) + uintptr(cap(t.dense))*4 + uintptr(cap(t.few))*8 + uintptr(cap(t.fewTo))*4 + uintptr(len(t.nums))*32 +
			uintptr(cap(t.byLen))*4 + uintptr(cap(t.flat))*unsafe.Sizeof(bytecode.SwitchCase{})
	}
	return int64(n)
}

// function counts a script's function of data fd, a function object's own, as
// a plan of its type would, but looks up none of its parts among what the walk
// has seen: a program makes functions by the hundred thousand. What is a
// function's own is its object's to count, once: its closure and its captures
// are found by nothing else but what runs it (closure).
func (m *memoryMeter) function(fd *funcData) {
	cl := fd.closure
	m.total += int64(funcPayloadSize) + int64(cl.captureBytes()) + int64(len(fd.name.s))
	m.value(fd.name.v)
	m.closure(cl)
	if fd.realm != nil && fd.realm != m.realm {
		m.pointer(m.plans.realm, unsafe.Pointer(fd.realm))
	}
	if fd.cls != nil {
		m.pointer(m.plans.funcClass, unsafe.Pointer(fd.cls))
	}
	if fd.ctorRoot != nil {
		m.addObject(fd.ctorRoot.proto) // the last construction's, which it keeps
	}
	if e := fd.extra; e != nil {
		if e.lexThisRef != nil {
			m.pointer(m.plans.thisBinding, unsafe.Pointer(e.lexThisRef))
		}
		if e.rare != nil {
			m.pointer(m.plans.funcRare, unsafe.Pointer(e.rare))
		}
	}
}

// closure visits what cl refers to, whose own size is its function's
// (function): a frame's, or a generator's.
func (m *memoryMeter) closure(cl *closure) {
	for _, u := range cl.upvalues {
		m.cell(u)
	}
	if cl.closureCode != nil {
		m.closureCode(cl.closureCode)
	}
	if cl.realm != nil && cl.realm != m.realm {
		m.realm = cl.realm
		m.pointer(m.plans.realm, unsafe.Pointer(cl.realm))
	}
}

// cell counts the cell of a captured variable, with what the variable holds:
// an open one's is a register of a frame's, which the frame has.
func (m *memoryMeter) cell(u upvalue) {
	if u == 0 || !m.seenRefs.add(heap.Ref(u)) {
		return
	}
	m.checkHeld(heap.Ref(u))
	m.total += int64(m.rt.heap.AllocSize(heap.Ref(u)))
	if !m.rt.upvalIsOpen(u) {
		m.value(m.rt.getUpval(u))
	}
}

// walk measures the heap reachable from the runtime's roots.
func (m *memoryMeter) walk(r *Runtime) int64 {
	defer m.letGo()
	m.rt = r
	m.epoch++
	if m.epoch == 0 || m.epoch == processMark {
		m.epoch = 1
	}
	m.total, m.realm, m.layout, m.generators = 0, nil, nil, false
	m.dictShape, m.dictRec = r.dictKeys.shape, r.dictKeys.rec
	if plans := meterPlansFor(m.visit != nil); m.plans != plans {
		m.plans, m.known = plans, [16]meterKnown{}
	}
	m.poisons = r.heap.Poisons()
	m.seenRefs.clear()
	m.seenLayouts.clear()

	// The live part of the stack and of the call stack. What lies past them
	// is stale, and is not the script's. Active JIT frames skip dead/raw
	// frame holes just as traceActiveStack does.
	m.begins = r.heap.Begins()
	r.meterActiveStack(m)
	for d := 0; d < r.frameDepth; d++ {
		m.frame(r.frameAt(d))
	}
	// What native code holds outside the frames while it is suspended,
	// the frames' registers it keeps elsewhere (jitMeterValues).
	r.jitMeterValues(m)
	m.drain("the stack or a frame")
	// Everything else the runtime holds: its realms, jobs, modules, atoms
	// (meterRootsSkipped).
	for _, root := range m.plans.roots {
		base := unsafe.Pointer(r)
		if root.tail {
			base = unsafe.Pointer(&r.runtimeTail)
		}
		m.look(root.plan, unsafe.Add(base, root.at))
		m.drain(root.name)
		if root.name == "held" {
			// What it holds counts, the list does not: the engine's to
			// work with, it keeps the length it has once grown to.
			m.total -= int64(cap(r.held)) * int64(unsafe.Sizeof(heldEntry{}))
		}
	}
	for _, sym := range r.symbolRegistry {
		m.value(Sym(sym)) // its key, on Go's heap, is a text of its own
	}
	m.drain("a registered symbol")
	for mem := range r.holds {
		meterData(m, mem) // though no object of it is left
	}
	m.drain("memory the host was given the bytes of")
	// What the host still holds through public Values (HostRoots) counts
	// against WithMemoryLimit (TestHeapDroppedHostValues).
	if r.heap != nil && !r.heapClosed {
		r.heap.ForEachHostRoot(func(hv heap.Value) {
			if hv.IsObject() || hv.IsString() || hv.IsHeapBigInt() || hv.IsSymbol() {
				m.value(Value(hv))
			}
		})
	}
	m.drain("a host's root")
	if r.heap != nil && !r.heapClosed {
		m.total += r.heap.ScopeBytes()
	}
	m.total += int64(cap(r.keyStrings)) * int64(unsafe.Sizeof(String(0)))
	m.dictKept()
	return m.total
}

// letGo empties the walk's lists as it ends, by a panic too: what they last held, and what
// the walk saw, must not stay alive by it, uncounted.
func (m *memoryMeter) letGo() {
	m.seen.clear()
	m.objects = emptied(m.objects)
	m.strings = emptied(m.strings)
	m.parts = emptied(m.parts)
	m.in, m.layout, m.dictShape, m.dictRec = nil, nil, nil, nil
}

// dictKept counts the layout and the record of the keys a for...in listed last
// where no object the walk has met has them: the object is gone, or has others
// since. Their keys themselves are counted as any field's.
func (m *memoryMeter) dictKept() {
	if s := m.dictShape; s != nil {
		if s.unique {
			m.ownLayout(s)
		} else {
			m.layouts(s)
		}
	}
	if e := m.dictRec; e != nil {
		m.elemRecord(e)
		m.drain("the keys a for...in listed last")
	}
}

// ownLayout counts s, a layout of one object's own.
func (m *memoryMeter) ownLayout(s *shape) {
	m.total += shapeSize + int64(cap(s.keys))*propKeySize
	if s.index != nil && !s.borrowed {
		m.total += propIndexSize + int64(cap(s.index.slots.e))*slotEntrySize
	}
}

// emptied is list for the next walk, with nothing in it, or none where that has
// grown past what most need: that is cleared too (memoryMeter.run).
func emptied[T any](list []T) []T {
	list = list[:cap(list)]
	clear(list)
	if len(list) > 1<<12 {
		return nil
	}
	return list[:0]
}

// drain visits what is listed and all it refers to, the first of it reached
// from the root of r's called from.
func (m *memoryMeter) drain(from string) {
	m.from = from
	m.listed()
	for len(m.parts) > 0 {
		m.step()
		m.listed()
	}
}

// listed visits the objects and the strings that are listed, and those that
// they lead to.
func (m *memoryMeter) listed() {
	r := m.rt
	for {
		if n := len(m.objects); n > 0 {
			o := m.objects[n-1]
			m.objects = m.objects[:n-1]
			m.object(r, o)
		} else if n := len(m.strings); n > 0 {
			s := m.strings[n-1]
			m.strings = m.strings[:n-1]
			m.string(r, s)
		} else {
			return
		}
	}
}

// checkHeld panics where the walk reached ref, which a collection has found
// dead since: a field of the runtime's refers to it that the collector does
// not know. Known only of a heap that poisons what dies.
func (m *memoryMeter) checkHeld(ref heap.Ref) {
	if m.poisons && m.rt.heap.Poisoned(ref) {
		in := "value of the stack's"
		if m.in != nil {
			in = m.in.typ.String()
		}
		panic(fmt.Sprintf("vm: the memory meter reached the dead ref %#x from %s, last in a %s", ref, m.from, in))
	}
}

// frame visits what the frame f refers to, of the fields its maker wrote.
func (m *memoryMeter) frame(f *frame) {
	this, newTarget := f.wrote()
	for _, field := range m.plans.frame {
		read := true
		switch field.name {
		case "this":
			read = this
		case "newTarget":
			read = newTarget
		case "locals", "thisRef", "evalVars", "withScopes":
			read = f.cl != nil
		}
		if read {
			m.look(field.plan, unsafe.Add(unsafe.Pointer(f), field.at))
		}
	}
}

// value visits one value.
func (m *memoryMeter) value(v Value) {
	switch {
	case v.IsString():
		m.addString(v.String())
	case v.IsObject():
		m.addObject(v.Object())
	case v.isHeapBig():
		b := v.heapBigInt()
		if b != 0 && m.seenRefs.add(heap.Ref(b)) {
			m.checkHeld(heap.Ref(b))
			m.total += int64(m.rt.heap.AllocSize(heap.Ref(b)))
		}
	case v.IsSymbol():
		s := v.Symbol()
		if m.seenRefs.add(heap.Ref(s)) {
			m.checkHeld(heap.Ref(s))
			m.total += int64(m.rt.heap.AllocSize(heap.Ref(s)))
			m.addString(String(m.rt.heap.SymbolHeader(heap.Ref(s)).Desc))
		}
	default:
		if a := v.accessorPair(); a != 0 && m.seenRefs.add(heap.Ref(a)) {
			m.checkHeld(heap.Ref(a))
			m.total += int64(m.rt.heap.AllocSize(heap.Ref(a)))
			m.addObject(m.rt.accessorGetter(a))
			m.addObject(m.rt.accessorSetter(a))
		}
	}
}

// untagged visits the object native code holds without a tag in a spill slot
// or a register, by the kind its header says, 0 for none. An array's
// elements or an object's properties, which it may hold beside the object,
// are the object's to count.
func (m *memoryMeter) untagged(ref heap.Ref) {
	if ref == 0 {
		return
	}
	m.checkHeld(ref)
	switch k := m.rt.heap.Header(ref).Kind; {
	case k <= heap.KindExotic || k.IsExoticKind():
		m.addObject(Object(ref))
	case k == heap.KindCell:
		m.cell(upvalue(ref))
	case k == heap.KindHeapBigInt:
		m.value(Value(heap.HeapBigIntValue(ref)))
	case k == heap.KindAccessor:
		m.value(Value(heap.AccessorValue(ref)))
	case k == heap.KindSymbol:
		m.value(Value(heap.SymbolValue(ref)))
	case k >= heap.KindFlatASCIIString && k <= heap.KindPrefixString:
		m.addString(String(ref))
	}
}

// loose visits what a slot holds that may hold what is no value, a number's
// bits as compiled code left them (heap.Visitor's VisitLoose).
func (m *memoryMeter) loose(v Value) {
	if v.meterVisit() && (m.begins == nil || m.begins(heap.Ref(uint32(v)))) {
		m.value(v)
	}
}

func (v Value) meterVisit() bool { return v.IsHeapRef() }

// valueSlice visits values in a slice, counting its capacity when it owns
// its array: a frame's locals are a window on the stack, whose capacity runs
// to the stack's end.
func (m *memoryMeter) valueSlice(vs []Value, owned bool) {
	n := len(vs)
	if owned {
		n = cap(vs)
	}
	m.total += int64(n) * valueSize
	m.values(vs)
}

// meterFew is how many values are visited at once, and not listed as a run.
const meterFew = 16

// values visits values that lie in a row.
func (m *memoryMeter) values(vs []Value) {
	if len(vs) > meterFew {
		m.run(m.plans.value, unsafe.Pointer(unsafe.SliceData(vs)), len(vs))
		return
	}
	for _, v := range vs {
		if v.meterVisit() {
			m.value(v)
		}
	}
}

const processMark = ^uint16(0)

func (m *memoryMeter) addObject(o Object) {
	if o == 0 || o == absentHolder {
		return
	}
	if m.seenRefs.add(heap.Ref(o)) {
		m.checkHeld(heap.Ref(o))
		m.objects = append(m.objects, o)
	}
}

// addString lists a string made of others, and counts any other at once.
func (m *memoryMeter) addString(s String) {
	if s != 0 && s != emptyString && m.seenRefs.add(heap.Ref(s)) {
		m.checkHeld(heap.Ref(s))
		switch m.rt.heap.Header(heap.Ref(s)).Kind {
		case heap.KindFlatASCIIString:
			m.total += int64(m.rt.heap.AllocSize(heap.Ref(s)))
		case heap.KindFlatUTF8String:
			m.string(m.rt, s)
		default:
			m.strings = append(m.strings, s)
		}
	}
}

// object counts an object and what it refers to.
func (m *memoryMeter) object(r *Runtime, o Object) {
	if m.visit != nil {
		m.visit(o)
	}
	h := r.head(o)
	flags := headFlags(h)
	if h.Kind == heap.KindObject && flags&objHasExt == 0 {
		m.total += int64(heap.ObjectAllocSize(h.InlineCap)) // what AllocSize says, for most
	} else {
		m.total += int64(r.heap.AllocSize(heap.Ref(o)))
	}
	if h.HasExtern() {
		// Its payload has a slot of the heap's table, and the object 4 bytes
		// of the list of its age.
		m.total += int64(unsafe.Sizeof(heap.ExternSlot{})) + 4
	}
	if ps := r.heap.ObjPropStoreRef(heap.Ref(o)); ps != heap.RefNull {
		m.total += int64(r.heap.AllocSize(ps))
	}
	if s := r.headShape(h); s == nil || s.unique || s != m.layout {
		if s != nil && s.unique {
			if s == m.dictShape {
				m.dictShape = nil
			}
			m.ownLayout(s)
		} else {
			m.layout = s
			m.layouts(s)
		}
		m.addObject(r.headProto(h, s))
	}
	m.values(r.objVals(o))
	if flags&objHasExt != 0 {
		if e := r.objElemsRoom(o); cap(e) > 0 && (flags&objSharedElems == 0 || !m.has(unsafe.Pointer(unsafe.SliceData(e)))) {
			m.total += int64(heap.ValueArrayHdrSize)
			m.valueSlice(e, true)
		}
	}
	if flags&objElemRecord != 0 {
		if _, vals, ok := r.objRecWord(o); ok {
			m.valueSlice(vals, true)
		} else if e := r.objOrdElems(o); e != nil {
			if e == m.dictRec {
				m.dictRec = nil
			}
			m.elemRecord(e)
		}
	}
	if c := headClass(h); h.HasExtern() || c != ClassObject && c != ClassArray {
		m.data(r, o)
	}
}

// layouts counts the layout s, which its object shares or may come to share,
// and those it grew from, each once: what is alive of the tree of layouts, by
// the objects that keep it so. The tree itself, which holds layouts of no
// object too until it is swept, is not looked into. A root without keys is the
// engine's. An array of keys, and an index of them, is counted with the oldest
// of the layouts that have it, from which the others grew in place (child).
func (m *memoryMeter) layouts(s *shape) {
	for ; s != nil && !s.unique && (s.parent != nil || s.n != 0); s = s.parent {
		if s.recordID == 0 {
			if m.has(unsafe.Pointer(s)) {
				return
			}
		} else if !m.seenLayouts.add(heap.Ref(s.recordID) << refIdle) {
			return
		}
		m.total += int64(shapeBytes)
		p := s.parent
		if cap(s.keys) != 0 && (p == nil || unsafe.SliceData(p.keys) != unsafe.SliceData(s.keys)) {
			m.total += int64(cap(s.keys)) * propKeySize
		}
		if s.index != nil && (p == nil || p.index != s.index) {
			m.total += propIndexSize + int64(cap(s.index.slots.e))*slotEntrySize
		}
	}
}

// elemRecord visits an ordinary object's record of its index keys.
//
//go:noinline
func (m *memoryMeter) elemRecord(e *ordElems) {
	m.total += int64(unsafe.Sizeof(ordElems{})) + int64(e.room)*valueSize
	inline := false
	if e.room != 0 {
		inline = unsafe.Pointer(unsafe.SliceData(e.dense)) == unsafe.Add(unsafe.Pointer(e), unsafe.Sizeof(ordElems{}))
	}
	if !inline {
		m.valueSlice(e.dense, true)
	} else {
		m.values(e.dense)
	}
	m.total += int64(len(e.dict)) * (valueSize + 8)
	if w := e.wrote; w != nil {
		m.total += int64(unsafe.Sizeof(*w)) + int64(cap(*w))*4
	}
	for _, v := range e.dict {
		if v.meterVisit() {
			m.value(v)
		}
	}
}

// data visits o's internal slots.
//
//go:noinline
func (m *memoryMeter) data(r *Runtime, o Object) {
	switch r.objClass(o) {
	case ClassGenerator:
		if g := r.genOf(o); g != nil {
			if g.room {
				m.total += int64(unsafe.Sizeof(iterObject{}))
			}
			// Its block has room for more values than it uses (genAlloc).
			if n := len(g.vals); n <= genValsMost {
				m.total += int64(max((n+genValsStep-1)/genValsStep, 1)*genValsStep-n) * valueSize
			}
			m.pointer(m.plans.generator, unsafe.Pointer(g))
		}
	case ClassCursor:
		st := r.cursorAny(Obj(o))
		if st == nil {
			return
		}
		m.total += int64(unsafe.Sizeof(iterObject{})) - int64(unsafe.Sizeof(iterState{}))
		if st.forIn {
			in := st.forInOf()
			// Its atoms before what points at the first of them.
			if atoms := in.keyAtoms(); cap(atoms) != 0 && !m.has(unsafe.Pointer(unsafe.SliceData(atoms))) {
				m.total += int64(cap(atoms)) * int64(unsafe.Sizeof(Atom(0)))
			}
			m.look(m.plans.looseValues, unsafe.Pointer(&in.keys))
			m.addObject(in.obj)
			m.pointer(m.plans.ordElems, unsafe.Pointer(in.rec))
			m.pointer(m.plans.forInState, unsafe.Pointer(in))
		}
		m.pointer(m.plans.iterState, unsafe.Pointer(st))
	case ClassArray:
	case ClassMap, ClassSet:
		if jm, ok := r.objData(o).(*jsMap); ok && jm != nil {
			m.total += int64(unsafe.Sizeof(*jm))
			if cap(jm.index) > 0 {
				m.total += int64(allocsize.Of(cap(jm.index) * int(unsafe.Sizeof(mapSlot{}))))
			}
			if cap(jm.seqs) > 0 {
				m.total += int64(allocsize.Of(cap(jm.seqs) * 8))
			}
			if jm.entriesRef != heap.RefNull {
				m.total += int64(r.heap.AllocSize(jm.entriesRef))
				m.run(m.plans.mapPair, unsafe.Pointer(r.refs.Slot(jm.entriesRef, 0)), jm.entriesLen)
			}
		}
	case ClassSymbolWrapper:
		if b, ok := r.objData(o).(*symbolBox); ok && b != nil {
			m.total += int64(unsafe.Sizeof(*b))
			m.value(Sym(b.sym))
		}
	case ClassWeakRef:
		// Its target is no reason to keep what it is.
		m.total += int64(unsafe.Sizeof(weakRefData{}))
	case ClassFinalizationRegistry:
		if d, ok := r.objData(o).(*finalizationData); ok && d != nil {
			m.total += int64(unsafe.Sizeof(*d)) + int64(cap(d.cells))*int64(unsafe.Sizeof((*finalizationCell)(nil)))
			m.value(d.cleanup)
			m.value(d.ctx)
			for _, c := range d.cells {
				if c != nil {
					m.total += int64(unsafe.Sizeof(*c))
					if !c.unregistered {
						m.value(c.held)
					}
				}
			}
		}
	case ClassWeakMap, ClassWeakSet:
		wm, _ := r.objData(o).(*weakMap)
		if ws, ok := r.objData(o).(*weakSet); ok && ws != nil {
			wm = &ws.m
		}
		if wm != nil {
			m.total += int64(unsafe.Sizeof(*wm))
			if wm.tbl != heap.RefNull {
				m.total += int64(r.heap.AllocSize(wm.tbl))
				va := r.heap.ValueArrayHeader(wm.tbl)
				m.run(m.plans.weakPair, unsafe.Pointer(r.heap.ValueArraySlotPtr(wm.tbl, 0)), int(va.InitLen/2))
			}
		}
	default:
		if fd := r.objFn(o); fd != nil && fd.closure != nil && m.visit == nil {
			for _, u := range r.captures(o) {
				m.cell(u)
			}
			if fd.arrow {
				m.value(r.arrowThis(o))
			}
			if fd.shared {
				m.closureCode(fd.closure.closureCode)
			} else {
				m.function(fd)
			}
			return
		} else if fd != nil && fd.closure == nil {
			for _, v := range r.heap.FuncValues(heap.Ref(o)) {
				m.value(Value(v))
			}
		}
		d := r.objData(o)
		if b, ok := d.(*arrayBufferData); ok && b.block != nil && b.block.host != nil {
			m.total += int64(unsafe.Sizeof(*b))
			m.pointer(m.plans.block, unsafe.Pointer(b.block))
			return
		}
		if d != nil {
			meterData(m, d)
		}
	}
}

// string counts a string in r.heap: a flat one's bytes, a slice's parent, a
// rope's nodes, or, of a rope written out, its node and the text it was
// written to. The UTF-16 code units are counted where they lie: a slice reads
// its parent's, and the node its text's.
func (m *memoryMeter) string(r *Runtime, s String) {
	m.total += int64(r.heap.AllocSize(heap.Ref(s))) + int64(r.heap.PayloadBytes(heap.Ref(s)))
	if text, ok := r.heap.ThinStringText(heap.Ref(s)); ok {
		m.addString(String(text))
		return
	}
	if units := r.heap.Units16Of(heap.Ref(s)); units != heap.RefNull {
		m.total += int64(r.heap.AllocSize(units))
	}
	if parent, ok := r.heap.StringSliceParent(heap.Ref(s)); ok {
		m.addString(String(parent))
	}
	if left, right := r.heap.StringConsParts(heap.Ref(s)); right != heap.RefNull {
		m.addString(String(left))
		m.addString(String(right))
	}
}

// refSet is a set of the engine heap's refs: a bit for each that the pages of
// it that hold one can hold, 32 KB of the heap to a page. The heap's memory is
// one stretch of addresses, or on a 32-bit system lies where Go found room for
// it, so the pages are found by a table of tables.
type refSet struct {
	dirs []*[1 << refDirBits]*refPage
	// last is the page asked for last, at lastAt.
	last   *refPage
	lastAt uint32
}

const (
	// refIdle is the bits at a ref's low end that say nothing: one counts eight
	// bytes, or on a 32-bit system bytes, of which each object begins at an
	// eighth.
	refIdle     = 3 * (1 - unsafe.Sizeof(uintptr(0))/8)
	refPageBits = 12
	refDirBits  = 9
)

type refPage [(1 << refPageBits) / 64]uint64

// clear empties the set. The pages it used it keeps, for a set that is filled
// alike again and again, and lets go of those it did not.
func (s *refSet) clear() {
	for i, d := range s.dirs {
		if d == nil {
			continue
		}
		used := false
		for j, p := range d {
			if p == nil {
				continue
			}
			if *p == (refPage{}) {
				d[j] = nil
				continue
			}
			*p, used = refPage{}, true
		}
		if !used {
			s.dirs[i] = nil
		}
	}
	s.last = nil
}

func (s *refSet) has(ref heap.Ref) bool {
	n := uint32(ref) >> refIdle
	at, i := n>>refPageBits, n&(1<<refPageBits-1)
	if int(at>>refDirBits) >= len(s.dirs) || s.dirs[at>>refDirBits] == nil {
		return false
	}
	p := s.dirs[at>>refDirBits][at&(1<<refDirBits-1)]
	return p != nil && p[i/64]&(1<<(i%64)) != 0
}

// add adds ref, reporting whether it was not there.
func (s *refSet) add(ref heap.Ref) bool {
	n := uint32(ref) >> refIdle
	p := s.last
	if at := n >> refPageBits; p == nil || at != s.lastAt {
		p = s.page(at)
		s.last, s.lastAt = p, at
	}
	i := n & (1<<refPageBits - 1)
	if p[i/64]&(1<<(i%64)) != 0 {
		return false
	}
	p[i/64] |= 1 << (i % 64)
	return true
}

func (s *refSet) page(at uint32) *refPage {
	if n := int(at>>refDirBits) + 1; n > len(s.dirs) {
		s.dirs = append(s.dirs, make([]*[1 << refDirBits]*refPage, n-len(s.dirs))...)
	}
	d := s.dirs[at>>refDirBits]
	if d == nil {
		d = new([1 << refDirBits]*refPage)
		s.dirs[at>>refDirBits] = d
	}
	p := d[at&(1<<refDirBits-1)]
	if p == nil {
		p = new(refPage)
		d[at&(1<<refDirBits-1)] = p
	}
	return p
}

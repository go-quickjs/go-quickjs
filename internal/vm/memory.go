package vm

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"runtime/metrics"
	"unsafe"

	"github.com/go-quickjs/go-intl/date"

	"github.com/go-quickjs/go-quickjs/internal/allocsize"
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

// memoryMeter measures a runtime's heap against its limit.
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
	objects  []Object
	strings  []String
	seenRefs refSet
	values   []reflect.Value
	seen     map[unsafe.Pointer]struct{}
	// fields is fieldsOf's answers, for a walk that measures and for one
	// that visits.
	fields map[bool]map[reflect.Type][]int
	// suspended is what of each place generators are suspended at is live,
	// for a walk that lets go of the rest (letGoSuspended), nil for others.
	suspended map[suspendedAt][]uint64
	// begins reports whether an object begins at a reference (heap.Begins).
	begins func(heap.Ref) bool
	// seenLayouts is which layouts the walk has counted, by their numbers, and
	// layout the one of the last object that has none of its own, which that of
	// the next most often is.
	seenLayouts refSet
	layout      *shape
	// realm is the realm of the function the walk counted last, which that of
	// the next most often is.
	realm *Realm
	// from is the root whose reach the walk is in, and in the last Go value
	// it looked into, which checkHeld says.
	from string
	in   reflect.Value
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
		seen:   map[unsafe.Pointer]struct{}{},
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
	if int64(m.allocated(r)-m.allocsAt) < max(m.limit/4, 1<<20) {
		return nil
	}
	return r.measureMemory(0)
}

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
// kind at a time, and the heap is measured anew: the compiled patterns of
// regular expressions, what the functions under way are done with, and what
// the host has dropped its Values of, which is alive until Go's collector has
// found that and for which it is run. What the sites' caches and the JIT hold
// needs no letting go of: they hold it weakly, and it is not counted
// (keptForSpeed). met says that the limit was met, and not that the script has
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
		runtime.GC()
		r.heap.SweepDroppedSinceCycle()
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
			return true
		}
		for more := false; !more; spare++ {
			switch spare {
			case 0:
				more = len(r.regexpCache) > 0
				r.regexpCache = nil
			case 1:
				r.letGoOfDeadRegisters()
				m.suspended = map[suspendedAt][]uint64{}
				more = true
			case 2:
				more = dropped()
			default:
				r.heap.RequestMajorGC()
				return false
			}
		}
	}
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
	atomTableType  = reflect.TypeOf(atomTable{})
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
	frameType           = reflect.TypeOf(frame{})
	framePtrType        = reflect.TypeOf((*frame)(nil))
	vmPackage           = reflect.TypeOf(Runtime{}).PkgPath()
)

// What the measure leaves out.
//
// The limit is on what the script holds.  What the engine keeps to run it
// faster is left out, in every tier: native code and what it is made from,
// the interpreter's caches and counts, register code made for the runtime,
// samples and pools of objects to come.  Else a script's memory depended on
// the tier that ran it: 600 small functions measured 422 KB more with the
// JIT on.  Native code has a budget of its own (jitBudget); the rest is
// bounded by the functions the script has, whose code is not counted
// either, or is of a fixed size.
//
// The patterns the runtime has compiled (regexpCache) are of no such size: a
// script makes them as long as it likes. They are measured, and let go of
// before a script is held to be over its limit.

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
	"Runtime.keyStrings":       true,
	"Runtime.regexpLits":       true,
	"Runtime.dictKeys":         true, // the last enumeration's keys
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

// typesForSpeed are the types of the package it leaves out wherever they are:
// register code, what a layout has beside its keys, which all is caches, what
// says whether a prototype chain is as a cache or a compile found it, the
// code that relies on something, and the regular expressions' results to use
// again. Layouts are among them, and their tree, since a layout is counted by
// its objects (layouts).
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

// closureCode counts what a function's template in the runtime holds for the
// script: its names and constants. The rest of it is caches, and code.
func (m *memoryMeter) closureCode(cc *closureCode) {
	if m.has(unsafe.Pointer(cc)) {
		return
	}
	m.total += int64(unsafe.Sizeof(*cc)) + int64(cap(cc.names))*int64(unsafe.Sizeof(Atom(0)))
	m.values = append(m.values, reflect.ValueOf(&cc.consts).Elem())
	m.value(cc.name.v)
	m.addObject(cc.env)
	if s := cc.sharedFn; s != nil {
		m.total += int64(unsafe.Sizeof(*s)) + int64(unsafe.Sizeof(heap.ExternSlot{}))
	}
}

// function counts a script's function of data fd, a function object's own, as
// generic would, but for what each of them has: a program makes them by the
// hundred thousand, and by reflection, with each part looked up among what the
// walk has seen, a measurement of a heap of closures took ten times as long.
// What is a function's own is its object's to count, once: its closure and its
// captures are found by nothing else but what runs it (closure).
func (m *memoryMeter) function(fd *funcData) {
	cl := fd.closure
	m.total += int64(funcPayloadSize) + int64(len(fd.name.s))
	m.value(fd.name.v)
	m.closure(cl)
	if fd.realm != nil && fd.realm != m.realm {
		m.values = append(m.values, reflect.ValueOf(fd.realm))
	}
	if fd.cls != nil {
		m.values = append(m.values, reflect.ValueOf(fd.cls))
	}
	if fd.ctorRoot != nil {
		m.addObject(fd.ctorRoot.proto) // the last construction's, which it keeps
	}
	if e := fd.extra; e != nil {
		if e.lexThisRef != nil {
			m.values = append(m.values, reflect.ValueOf(e.lexThisRef))
		}
		if e.rare != nil {
			m.values = append(m.values, reflect.ValueOf(e.rare))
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
		m.values = append(m.values, reflect.ValueOf(cl.realm))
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
	m.rt = r
	m.epoch++
	if m.epoch == 0 || m.epoch == processMark {
		m.epoch = 1
	}
	m.total, m.realm, m.layout = 0, nil, nil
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
	// Everything else the runtime holds: its realms, jobs, modules, atoms.
	// Engine-heap bookkeeping tables on runtimeTail are excluded so shapes,
	// templates, and weak caches are not double-counted. idle is no memory of the
	// script's, and other goroutines write it (droppedAtRest, lookIdle).
	walkStruct := func(sv reflect.Value) {
		st := sv.Type()
		for i := 0; i < sv.NumField(); i++ {
			switch st.Field(i).Name {
			case "stack", "frames", "cur", "meter", "hostJobs", "weakMaps",
				"regFree", "regFreeTyped", "cbFree", "nativeCtxs",
				"heap", "refs", "scratch", "heapStack", "shapeTable", "templateTable", "realmTable", "moduleTable", "codeTable",
				"mainRealm", "realmStack", "strConsts", "weakRefs", "finalizers", "pendingCleanups", "objFinalizers", "young",
				"hostHeld", "runtimeTail", "filled", "cachedShapes", "unboundThis", "idle":
				continue
			}
			if m.visit == nil && keptForSpeed["Runtime."+st.Field(i).Name] {
				continue
			}
			m.values = append(m.values, sv.Field(i))
			m.drain(st.Field(i).Name)
			if st.Field(i).Name == "held" {
				// What it holds counts, the list does not: the engine's to
				// work with, it keeps the length it has once grown to.
				m.total -= int64(cap(r.held)) * int64(unsafe.Sizeof(heldEntry{}))
			}
		}
	}
	walkStruct(reflect.ValueOf(r).Elem())
	walkStruct(reflect.ValueOf(&r.runtimeTail).Elem())
	for _, sym := range r.symbolRegistry {
		m.value(Sym(sym)) // its key, on Go's heap, is a text of its own
	}
	m.drain("a registered symbol")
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
	// What the walk saw and its lists, empty and kept, last held must not
	// stay alive by it, uncounted.
	clear(m.seen)
	clear(m.objects[:cap(m.objects)])
	clear(m.strings[:cap(m.strings)])
	clear(m.values[:cap(m.values)])
	m.in, m.layout = reflect.Value{}, nil
	return m.total
}

// drain visits what is listed and all it refers to, the first of it reached
// from the root of r's called from.
func (m *memoryMeter) drain(from string) {
	r := m.rt
	m.from = from
	for len(m.values) > 0 || len(m.objects) > 0 || len(m.strings) > 0 {
		switch {
		case len(m.objects) > 0:
			o := m.objects[len(m.objects)-1]
			m.objects = m.objects[:len(m.objects)-1]
			m.object(r, o)
		case len(m.strings) > 0:
			s := m.strings[len(m.strings)-1]
			m.strings = m.strings[:len(m.strings)-1]
			m.string(r, s)
		default:
			v := m.values[len(m.values)-1]
			m.values = m.values[:len(m.values)-1]
			m.in = v
			m.generic(v)
		}
	}
}

// checkHeld panics where the walk reached ref, which a collection has found
// dead since: a field of the runtime's refers to it that the collector does
// not know. Known only of a heap that poisons what dies.
func (m *memoryMeter) checkHeld(ref heap.Ref) {
	if m.rt.heap.Poisoned(ref) {
		in := "value of the stack's"
		if m.in.IsValid() {
			in = m.in.Type().String()
		}
		panic(fmt.Sprintf("vm: the memory meter reached the dead ref %#x from %s, last in a %s", ref, m.from, in))
	}
}

// frame visits what the frame f refers to, of the fields its maker wrote.
func (m *memoryMeter) frame(f *frame) {
	this, newTarget := f.wrote()
	fv := reflect.ValueOf(f).Elem()
	for i := 0; i < fv.NumField(); i++ {
		read := true
		switch frameType.Field(i).Name {
		case "this":
			read = this
		case "newTarget":
			read = newTarget
		case "scope":
			// withScopes has it, where the frame is in one.
			read = false
		case "locals", "thisRef", "evalVars", "withScopes":
			read = f.cl != nil
		}
		if read {
			m.values = append(m.values, fv.Field(i))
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

func (m *memoryMeter) addString(s String) {
	if s != 0 && s != emptyString && m.seenRefs.add(heap.Ref(s)) {
		m.checkHeld(heap.Ref(s))
		m.strings = append(m.strings, s)
	}
}

// object counts an object and what it refers to.
func (m *memoryMeter) object(r *Runtime, o Object) {
	if m.visit != nil {
		m.visit(o)
	}
	m.total += int64(r.heap.AllocSize(heap.Ref(o)))
	if r.heap.Header(heap.Ref(o)).HasExtern() {
		// Its payload has a slot of the heap's table, and the object 4 bytes
		// of the list of its age.
		m.total += int64(unsafe.Sizeof(heap.ExternSlot{})) + 4
	}
	if ps := r.heap.ObjPropStoreRef(heap.Ref(o)); ps != heap.RefNull {
		m.total += int64(r.heap.AllocSize(ps))
	}
	if s := r.objShape(o); s != nil && s.unique {
		m.total += shapeSize + int64(cap(s.keys))*propKeySize
		if s.index != nil && !s.borrowed {
			m.total += propIndexSize + int64(cap(s.index.slots.e))*slotEntrySize
		}
	} else if s != m.layout {
		m.layout = s
		m.layouts(s)
	}
	m.addObject(r.objProto(o))
	for _, v := range r.objVals(o) {
		if v.meterVisit() {
			m.value(v)
		}
	}
	if e := r.objElemsRoom(o); cap(e) > 0 {
		if r.objFlags(o)&objSharedElems == 0 {
			m.total += int64(heap.ValueArrayHdrSize)
			m.valueSlice(e, true)
		} else if !m.has(unsafe.Pointer(unsafe.SliceData(e))) {
			m.total += int64(heap.ValueArrayHdrSize)
			m.valueSlice(e, true)
		}
	}
	if r.objHasRecord(o) {
		if _, vals, ok := r.objRecWord(o); ok {
			m.valueSlice(vals, true)
		} else if e := r.objOrdElems(o); e != nil {
			m.elemRecord(e)
		}
	}
	m.data(r, o)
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
		} else if !m.seenLayouts.add(heap.Ref(s.recordID)) {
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
		for _, v := range e.dense {
			if v.meterVisit() {
				m.value(v)
			}
		}
	}
	m.total += int64(len(e.dict)) * (valueSize + 8)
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
			m.values = append(m.values, reflect.ValueOf(g))
		}
	case ClassCursor:
		st := r.cursorAny(Obj(o))
		if st == nil {
			return
		}
		m.total += int64(unsafe.Sizeof(iterObject{})) - int64(unsafe.Sizeof(iterState{}))
		m.values = append(m.values, reflect.ValueOf(st))
		if st.forIn {
			in := st.forInOf()
			m.values = append(m.values, reflect.ValueOf(in), reflect.ValueOf(&in.keys).Elem(), reflect.ValueOf(in.keyAtoms()),
				reflect.ValueOf(in.obj), reflect.ValueOf(r.shapeByID(in.shapeID)), reflect.ValueOf(in.rec))
		}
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
				for i := 0; i < jm.entriesLen; i++ {
					k := jm.entryKey(i)
					if k.sameBits(deletedKey) {
						continue
					}
					if k.meterVisit() {
						m.value(k)
					}
					if v := jm.entryVal(i); v.meterVisit() {
						m.value(v)
					}
				}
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
				pairs := va.InitLen / 2
				for i := uint32(0); i < pairs; i++ {
					k := Value(*r.heap.ValueArraySlotPtr(wm.tbl, 2*i))
					if k.IsHeapRef() {
						v := Value(*r.heap.ValueArraySlotPtr(wm.tbl, 2*i+1))
						if v.meterVisit() {
							m.value(v)
						}
					}
				}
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
		}
		d := r.objData(o)
		if b, ok := d.(*arrayBufferData); ok && b.block != nil && b.block.host != nil {
			m.total += int64(unsafe.Sizeof(*b))
			m.values = append(m.values, reflect.ValueOf(b.block))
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

// generic visits anything else the engine holds, by reflection: its own
// types, and the slices, maps and pointers that hold them. A type of another
// package -- Intl's formatters, the compiled bytecode -- is shared or the
// program's rather than the script's heap, and is not counted.
func (m *memoryMeter) generic(v reflect.Value) {
	switch v.Kind() {
	case reflect.Uint32:
		switch v.Type() {
		case objectType:
			m.addObject(Object(v.Uint()))
		case stringType:
			m.addString(String(v.Uint()))
		case upvalueType:
			m.cell(upvalue(v.Uint()))
		}
		return
	case reflect.Uint64:
		if v.Type() == valueType {
			m.value(Value(v.Uint()))
		}
		return
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		switch v.Type() {
		case closureCodePtrType:
			if m.visit == nil {
				m.closureCode((*closureCode)(v.UnsafePointer()))
				return
			}
		case closurePtrType:
			if m.visit == nil {
				if !m.has(v.UnsafePointer()) {
					m.closure((*closure)(v.UnsafePointer()))
				}
				return
			}
		case framePtrType:
			// The walk looks into each frame under way, by the fields its
			// maker wrote (frame). What names one besides, as the levels of
			// native code Go goes on with do (jitUnwind), may name one whose
			// this is what the frame before it at its depth had.
			if m.visit == nil {
				return
			}
		case runtimePtrType, meterPtrType, jitStatePtrType, jitEntryPtrType, jitRegEntryPtrType, jitBaselinePtrType:
			return
		case sharedMemoryPtrType:
			// Other agents change it as it is read, so only its size is
			// counted, which does not move: what is reserved -- or, of
			// memory a host owns, which reserves address space that is not
			// memory, what is in use.
			sm := (*SharedMemory)(v.UnsafePointer())
			if sm.host != nil {
				m.total += sm.length.Load()
			} else {
				m.total += int64(cap(sm.mem))
			}
			return
		case regexpPtrType:
			// A pattern is the regexp package's, which says what it takes:
			// the compiled program, shared by the RegExps made from one
			// pattern and counted once, what each holds of its own, and the
			// pattern a RegExp was cloned from, which it keeps.
			for re := (*regexp.Regexp)(v.UnsafePointer()); re != nil && !m.has(unsafe.Pointer(re)); {
				prog, progBytes, own, lender := re.Footprint()
				m.total += int64(own)
				if prog != nil && !m.has(prog) {
					m.total += int64(progBytes)
				}
				if a, ok := re.Annex().(*regexpAnnex); ok && a.r == m.rt {
					// The text its source getter made.
					if s, ok := m.rt.heap.ReadTracedRef(a.source); ok {
						m.value(Value(s))
					}
				}
				re = lender
			}
			return
		case datePtrType:
			// A Date's state is go-intl's, a fixed size; what it refers to
			// is the time zone's, which every Date shares.
			if p := v.UnsafePointer(); !m.has(p) {
				m.total += int64(unsafe.Sizeof(date.Date{})+7) &^ 7 // as Go allocates it
			}
			return
		case generatorPtrType:
			// A generator object's, or an async function's, which the
			// promise it waits for names.
			if m.suspended != nil {
				m.letGoSuspended((*generator)(v.UnsafePointer()))
			}
		}
		elem := v.Type().Elem()
		if elem.PkgPath() != vmPackage || m.visit == nil && typesForSpeed[elem.Name()] {
			return
		}
		p := v.UnsafePointer()
		if _, ok := m.seen[p]; ok {
			return
		}
		m.seen[p] = struct{}{}
		m.total += int64(elem.Size())
		m.values = append(m.values, v.Elem())
	case reflect.Interface:
		if !v.IsNil() {
			m.generic(v.Elem())
		}
	case reflect.Struct:
		if v.Type().PkgPath() != vmPackage || m.visit == nil && typesForSpeed[v.Type().Name()] {
			return
		}
		for _, i := range m.fieldsOf(v.Type()) {
			m.values = append(m.values, v.Field(i))
		}
	case reflect.Slice:
		if v.IsNil() {
			return
		}
		if v.Type() == valueSliceType && v.CanAddr() {
			// Among them the registers a suspended generator keeps, and a
			// frame's window on the stack.
			vs := *(*[]Value)(unsafe.Pointer(v.UnsafeAddr()))
			m.total += int64(len(vs)) * valueSize
			for _, v := range vs {
				m.loose(v)
			}
			return
		}
		elem := v.Type().Elem()
		// A backing array is counted once, as a pointer's target is: the
		// closures of one function share its names, constants and caches
		// (closure.ic), which had been counted for each.
		if p := v.UnsafePointer(); v.Cap() > 0 {
			if _, ok := m.seen[p]; ok {
				return
			}
			m.seen[p] = struct{}{}
		}
		m.total += int64(v.Cap()) * int64(elem.Size())
		if mayHoldHeap(elem.Kind()) {
			for i := 0; i < v.Len(); i++ {
				m.values = append(m.values, v.Index(i))
			}
		}
	case reflect.Array:
		if mayHoldHeap(v.Type().Elem().Kind()) {
			for i := 0; i < v.Len(); i++ {
				m.values = append(m.values, v.Index(i))
			}
		}
	case reflect.Map:
		if v.IsNil() {
			return
		}
		t := v.Type()
		m.total += int64(v.Len()) * int64(t.Key().Size()+t.Elem().Size()) * 3 / 2
		keys, elems := mayHoldHeap(t.Key().Kind()), mayHoldHeap(t.Elem().Kind())
		if !keys && !elems {
			return
		}
		for it := v.MapRange(); it.Next(); {
			if keys {
				m.values = append(m.values, it.Key())
			}
			if elems {
				m.values = append(m.values, it.Value())
			}
		}
	case reflect.String:
		m.total += int64(v.Len())
	}
}

// fieldsOf is the fields of the struct type t that the walk looks into.
func (m *memoryMeter) fieldsOf(t reflect.Type) []int {
	all := m.visit != nil
	if fields, ok := m.fields[all][t]; ok {
		return fields
	}
	var fields []int
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		// The atoms' free and marks are the major collection's bookkeeping,
		// which grows as collections are made.
		if !mayHoldHeap(f.Type.Kind()) || !all && keptForSpeed[t.Name()+"."+f.Name] ||
			t == atomTableType && (f.Name == "free" || f.Name == "marks") {
			continue
		}
		fields = append(fields, i)
	}
	if m.fields == nil {
		m.fields = map[bool]map[reflect.Type][]int{false: {}, true: {}}
	}
	m.fields[all][t] = fields
	return fields
}

// has reports whether the walk has visited p, marking it visited.
func (m *memoryMeter) has(p unsafe.Pointer) bool {
	if _, ok := m.seen[p]; ok {
		return true
	}
	m.seen[p] = struct{}{}
	return false
}

// mayHoldHeap reports whether a value of a kind can refer to more of the
// heap, and so is worth visiting.
func mayHoldHeap(k reflect.Kind) bool {
	switch k {
	case reflect.Pointer, reflect.Interface, reflect.Struct, reflect.Slice,
		reflect.Array, reflect.Map, reflect.String, reflect.Uint32, reflect.Uint64:
		return true
	}
	return false
}

// refSet is a set of the engine heap's refs: a bit for each a page of the
// heap can hold, for the pages that hold one.
type refSet struct {
	pages map[heap.Ref]*refPage
	// last is the page asked for last, at lastAt.
	last   *refPage
	lastAt heap.Ref
}

const refPageBits = 15

type refPage [(1 << refPageBits) / 64]uint64

func (s *refSet) clear() { *s = refSet{} }

func (s *refSet) has(ref heap.Ref) bool {
	p := s.pages[ref>>refPageBits]
	i := ref & (1<<refPageBits - 1)
	return p != nil && p[i/64]&(1<<(i%64)) != 0
}

// add adds ref, reporting whether it was not there.
func (s *refSet) add(ref heap.Ref) bool {
	p := s.last
	if at := ref >> refPageBits; p == nil || at != s.lastAt {
		if p = s.pages[at]; p == nil {
			if s.pages == nil {
				s.pages = map[heap.Ref]*refPage{}
			}
			p = new(refPage)
			s.pages[at] = p
		}
		s.last, s.lastAt = p, at
	}
	i := ref & (1<<refPageBits - 1)
	if p[i/64]&(1<<(i%64)) != 0 {
		return false
	}
	p[i/64] |= 1 << (i % 64)
	return true
}

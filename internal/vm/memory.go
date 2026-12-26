package vm

import (
	"errors"
	"math/bits"
	"reflect"
	"runtime/metrics"
	"unsafe"

	"github.com/go-quickjs/go-intl/date"

	"github.com/go-quickjs/go-quickjs/internal/allocsize"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
)

// Memory limits.
//
// A Go program has one heap for all of its runtimes, and the collector cannot
// say which of them the memory it holds belongs to. So a runtime with a limit
// measures its own, as QuickJS's JS_ComputeMemoryUsage does: it walks what is
// reachable from its roots -- its realms, its stack and frames, its job queue
// -- and adds up what each object, string and buffer takes. The walk costs as
// much as the heap is large, so it is made when the process has allocated a
// quarter of the limit since the last one, which the interrupt check reads
// from the Go runtime: the cost is proportional to what the script allocates,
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

	// epoch marks what the walk now running has visited, so that an object
	// or a string is counted once however many references it has. It is
	// neither 0, what is made is marked, nor processMark.
	epoch uint16
	total int64
	// The walk's work lists, kept to be reused.
	objects []*Object
	strings []*String
	values  []reflect.Value
	seen    map[unsafe.Pointer]struct{}
	// visit is what a walk made for other than the measure asks of each
	// object, nil for none (ApartHeap).
	visit func(*Object)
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
	m.allocsAt = m.allocated()
}

// allocated is how much the process has allocated since it began.
func (m *memoryMeter) allocated() uint64 {
	metrics.Read(m.sample)
	if m.sample[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return m.sample[0].Value.Uint64()
}

// checkMemory measures the heap once enough has been allocated since it was
// last measured.
func (r *Runtime) checkMemory() error {
	m := r.meter
	if int64(m.allocated()-m.allocsAt) < max(m.limit/4, 1<<20) {
		return nil
	}
	return r.measureMemory(0)
}

// measureMemory measures the heap, reporting ErrMemoryLimit if it and need
// more bytes would be over the limit.
func (r *Runtime) measureMemory(need int64) error {
	if !r.measure(need, Undefined, 0) {
		return r.stop(ErrMemoryLimit)
	}
	r.meter.live += need
	return nil
}

// measure measures the heap, and v, all of which holds held bytes, with it
// where the walk does not reach v, and reports whether need more bytes fit
// under the limit. Where they do not, the JIT lets go of what it keeps of
// functions that may not run again (jitLimitLook), which the walk counted,
// and the heap is measured anew.
func (r *Runtime) measure(need int64, v Value, held int64) bool {
	m := r.meter
	for looked := !jitBuilt; ; looked = true {
		m.allocsAt = m.allocated()
		m.live = max(0, m.walk(r)-m.baseline)
		if held != 0 && !m.reached(v) {
			m.live += held
		}
		if m.live+need <= m.limit {
			return true
		}
		if looked || !r.jitLimitLook() {
			return false
		}
	}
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
func (r *Runtime) chargeElems(o *Object, n int64, c *elemsCharged) error {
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
	case v.isTag(KindString):
		s := v.String()
		if s.left != nil {
			// A rope's nodes are small; what writing it out takes was
			// reserved when it was joined.
			return nil
		}
		n = int64(len(s.s))
		if s.units16() != nil {
			n += int64(s.length) * 2
		}
	case v.IsObject():
		n = int64(cap(v.Object().elemsOf())) * valueSize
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
func (r *Runtime) chargeGrowth(o *Object, n int64) error {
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
	if !r.measure(0, v, held) {
		return r.stop(ErrMemoryLimit)
	}
	return nil
}

// reached reports whether the walk just made visited v's object or string.
func (m *memoryMeter) reached(v Value) bool {
	switch {
	case v.IsObject():
		return v.Object().mark == m.epoch
	case v.isTag(KindString):
		return v.String().mark == m.epoch
	}
	return false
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
func (r *Runtime) concat(a, b *String) (*String, error) {
	if a.length+b.length > maxStringLength {
		return nil, r.throwStringLength()
	}
	if r.meter != nil {
		short := a
		if b.length < a.length {
			short = b
		}
		if err := r.reserveMemory(stringBytes(short)); err != nil {
			return nil, err
		}
	}
	if a.byteLenShallow()+b.byteLenShallow() < ropeThreshold {
		return r.concatShort(a, b), nil
	}
	return a.Concat(b), nil
}

// stringBytes is what a string takes written out: a byte per code unit of
// ASCII, and up to three of anything else.
func stringBytes(s *String) int {
	if s.ascii {
		return s.length
	}
	return 3 * s.length
}

// Sizes of the engine's own structures, as the walk counts them.
var (
	objectSize   = int64(unsafe.Sizeof(Object{}))
	extSize      = int64(unsafe.Sizeof(objectExt{}))
	arrayExtSize = int64(unsafe.Sizeof(arrayExt{}))
	propKeySize  = int64(unsafe.Sizeof(propKey{}))
	shapeSize    = int64(unsafe.Sizeof(shape{}))
	// propIndexSize is an index's own struct; its table's entries are
	// slotEntrySize each, of as many as the table has room for.
	propIndexSize = int64(unsafe.Sizeof(propIndex{}))
	slotEntrySize = int64(unsafe.Sizeof(slotEntry{}))
	valueSize     = int64(unsafe.Sizeof(Value{}))
	stringSize    = int64(unsafe.Sizeof(String{}))
)

// Types the walk treats specially.
var (
	objectPtrType  = reflect.TypeOf((*Object)(nil))
	stringPtrType  = reflect.TypeOf((*String)(nil))
	runtimePtrType = reflect.TypeOf((*Runtime)(nil))
	meterPtrType   = reflect.TypeOf((*memoryMeter)(nil))
	// The JIT's state and cache are not the script's memory: see jitBudget.
	// A function's register code's entry is reached from its closure's
	// code (closureCode's jitReg), past which the walk had counted the
	// code's learned state, the script's measured memory then depending
	// on whether the JIT compiled it.
	jitStatePtrType     = reflect.TypeOf((*jitState)(nil))
	jitEntryPtrType     = reflect.TypeOf((*jitEntry)(nil))
	jitRegEntryPtrType  = reflect.TypeOf((*jitRegEntry)(nil))
	bigIntPtrType       = reflect.TypeOf((*BigInt)(nil))
	sharedMemoryPtrType = reflect.TypeOf((*SharedMemory)(nil))
	regexpPtrType       = reflect.TypeOf((*regexp.Regexp)(nil))
	datePtrType         = reflect.TypeOf((*date.Date)(nil))
	funcNameType        = reflect.TypeOf(funcName{})
	valueSliceType      = reflect.TypeOf([]Value(nil))
	vmPackage           = reflect.TypeOf(Object{}).PkgPath()
)

// walk measures the heap reachable from the runtime's roots.
func (m *memoryMeter) walk(r *Runtime) int64 {
	m.epoch++
	if m.epoch == 0 || m.epoch == processMark {
		m.epoch = 1
	}
	m.total = 0

	// The live part of the stack and of the call stack. What lies past them
	// is stale, and is not the script's.
	m.valueSlice(r.stack[:r.stackTop], false)
	for d := 0; d < r.frameDepth; d++ {
		m.values = append(m.values, reflect.ValueOf(r.frameAt(d)).Elem())
	}
	// What native code holds outside the frames while it is suspended,
	// the frames' registers it keeps elsewhere (jitMeterValues).
	r.jitMeterValues(m.value)
	// Everything else the runtime holds: its realms, jobs, modules, atoms.
	// The host's job queue and the queue of WeakMaps that have gone are
	// written by other goroutines; the one holds only Go functions, and what
	// the other's maps hold is on their keys, which are counted there; the
	// list beside them of the templates whose call caches the turn filled
	// (weakMapRegistry's calls) is the engine's bookkeeping, none of it the
	// script's.
	rv := reflect.ValueOf(r).Elem()
	for i := 0; i < rv.NumField(); i++ {
		switch rv.Type().Field(i).Name {
		case "stack", "frames", "cur", "meter", "hostJobs", "weakMaps":
			continue
		}
		m.values = append(m.values, rv.Field(i))
	}

	for len(m.values) > 0 || len(m.objects) > 0 || len(m.strings) > 0 {
		switch {
		case len(m.objects) > 0:
			o := m.objects[len(m.objects)-1]
			m.objects = m.objects[:len(m.objects)-1]
			m.object(o)
		case len(m.strings) > 0:
			s := m.strings[len(m.strings)-1]
			m.strings = m.strings[:len(m.strings)-1]
			m.string(s)
		default:
			v := m.values[len(m.values)-1]
			m.values = m.values[:len(m.values)-1]
			m.generic(v)
		}
	}
	// What the walk saw and its lists, empty and kept, last held must not
	// stay alive by it, uncounted.
	clear(m.seen)
	clear(m.objects[:cap(m.objects)])
	clear(m.strings[:cap(m.strings)])
	clear(m.values[:cap(m.values)])
	return m.total
}

// value visits one value.
func (m *memoryMeter) value(v Value) {
	switch {
	case v.ref == nil:
	case v.IsObject():
		m.addObject(v.Object())
	case v.isTag(KindString):
		m.addString(v.String())
	default:
		if ref := v.refAny(); ref != nil {
			m.values = append(m.values, reflect.ValueOf(ref))
		}
	}
}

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
		if v.ref != nil {
			m.value(v)
		}
	}
}

// weakMapRefs counts a key's WeakMap values, which the key holds rather than
// the maps (see weakmap.go). A symbol's are found by reflection.
func (m *memoryMeter) weakMapRefs(refs *weakMapRefs) {
	m.total += int64(unsafe.Sizeof(*refs))
	if refs.first.value.ref != nil {
		m.value(refs.first.value)
	}
	if more := refs.more; more != nil {
		m.total += int64(unsafe.Sizeof(*more)) + int64(cap(more.entries))*int64(unsafe.Sizeof(weakMapEntry{}))
		for _, e := range more.entries {
			if e.value.ref != nil {
				m.value(e.value)
			}
		}
	}
}

// processMark is the mark of an object that is the process's, not a
// runtime's (absentHolder): made with it, as a literal, and never marked
// otherwise. No walk counts it or goes through it. Two runtimes' walks may
// meet it at once, each with its own epoch.
const processMark = ^uint16(0)

func (m *memoryMeter) addObject(o *Object) {
	if o != nil && o.mark != m.epoch && o.mark != processMark {
		o.mark = m.epoch
		m.objects = append(m.objects, o)
	}
}

func (m *memoryMeter) addString(s *String) {
	// The empty string is shared by every runtime, and is nothing.
	if s != nil && s != emptyString && s.mark != m.epoch {
		s.mark = m.epoch
		m.strings = append(m.strings, s)
	}
}

// object counts an object and what it refers to.
func (m *memoryMeter) object(o *Object) {
	if m.visit != nil {
		m.visit(o)
	}
	// An object made with room for its record (newRecordBlock) has it in
	// its allocation, used or not.
	m.total += objectSize + int64(int(o.valc)+int(o.recBlock))*valueSize
	switch {
	case o.flags&objHasData != 0:
		m.total += extSize
	case o.class == ClassDate && o.flags&objHasExt != 0:
		m.total += int64(unsafe.Sizeof(dateObject{})) - objectSize
	case o.flags&objHasExt != 0:
		m.total += arrayExtSize
	}
	// A shared layout's index is the layout's, not the object's, and so is
	// one an object borrows from it.
	if s := o.shape; s != nil && s.unique && s.index != nil && !s.borrowed {
		// The table is a power of two past twice its keys (slotTable),
		// which counted as sixteen bytes a key had been half of a
		// dictionary's: 1,203 bytes counted of 1,973 held for one of 17.
		m.total += propIndexSize + int64(cap(s.index.slots.e))*slotEntrySize
	}
	// So are a shared layout's keys, and the layout; the object's own
	// layout is its, a dictionary object's (dictShape).
	if s := o.shape; s != nil && s.unique {
		m.total += shapeSize + int64(cap(s.keys))*propKeySize
	}
	m.addObject(o.proto())
	for _, v := range o.vals() {
		if v.ref != nil {
			m.value(v)
		}
	}
	// An array literal's shared constants (objSharedElems) are counted
	// once, with the count word before them, however many of its arrays --
	// and the site's own array of them -- hold them.
	if e := o.elemsOf(); o.flags&objSharedElems == 0 {
		m.valueSlice(e, true)
	} else if !m.has(unsafe.Pointer(unsafe.SliceData(e))) {
		m.total += valueSize
		m.valueSlice(e, true)
	}
	if refs := o.weakMapRefsOf(); refs != nil {
		m.weakMapRefs(refs)
	}
	if o.hasRecord() {
		if _, vals, ok := o.recWordOf(); ok {
			// A record of one word: its values, in their own room, or in
			// the object's, counted with it. The object's room is asked
			// for only where it has some: an address past an allocation
			// is one checkptr refuses.
			in := false
			if o.recBlock != 0 {
				at, p := uintptr(o.recordBlockAt()), uintptr(unsafe.Pointer(unsafe.SliceData(vals)))
				in = p >= at && p < at+uintptr(o.recBlock)*uintptr(valueSize)
			}
			if in {
				for _, v := range vals {
					if v.ref != nil {
						m.value(v)
					}
				}
			} else {
				m.valueSlice(vals, true)
			}
		} else {
			m.elemRecord((*ordElems)(o.recordSlot().ref))
		}
	}
	m.data(o)
}

// elemRecord visits an ordinary object's record of its index keys
// (ordelems.go): the record, its dense values, or its dictionary's entries,
// each an index and a value, as the record's value in the object's table
// says nothing a walk of its values follows.
//
//go:noinline
func (m *memoryMeter) elemRecord(e *ordElems) {
	// Made with the room of its first dense values (newRecordRoom).
	m.total += int64(unsafe.Sizeof(ordElems{})) + int64(e.room)*valueSize
	inline := false
	if e.room != 0 {
		// The room follows the record in its allocation.
		inline = unsafe.Pointer(unsafe.SliceData(e.dense)) == unsafe.Add(unsafe.Pointer(e), unsafe.Sizeof(ordElems{}))
	}
	if !inline {
		m.valueSlice(e.dense, true)
	} else {
		for _, v := range e.dense {
			if v.ref != nil {
				m.value(v)
			}
		}
	}
	m.total += int64(len(e.dict)) * (valueSize + 8)
	for _, v := range e.dict {
		if v.ref != nil {
			m.value(v)
		}
	}
}

// data visits o's internal slots: its data, or what a cursor or a
// generator keeps in its allocation instead -- a cursor's state, and a
// for-in's snapshot after it, or a generator.
//
//go:noinline
func (m *memoryMeter) data(o *Object) {
	switch o.class {
	case ClassGenerator:
		m.values = append(m.values, reflect.ValueOf(genOf(o)))
	case ClassCursor:
		st := &(*iterObject)(unsafe.Pointer(o)).st
		m.values = append(m.values, reflect.ValueOf(st))
		if st.forIn {
			// The snapshot, and what it points at: its atoms as the slice
			// of one a key they are (keyAtoms), none where there are no
			// keys, whose atoms' address is not the cursor's own.
			in := st.forInOf()
			m.total += int64(unsafe.Sizeof(*in))
			m.values = append(m.values, reflect.ValueOf(&in.keys).Elem(), reflect.ValueOf(in.keyAtoms()),
				reflect.ValueOf(in.obj), reflect.ValueOf(in.shape), reflect.ValueOf(in.rec))
		}
	case ClassArray:
	default:
		d := o.dataOf()
		if b, ok := d.(*arrayBufferData); ok && b.block != nil && b.block.host != nil {
			// The bytes are of memory a host owns, which may reserve far more
			// than they are: the memory counts what is in use.
			m.total += int64(unsafe.Sizeof(*b))
			m.values = append(m.values, reflect.ValueOf(b.block))
			return
		}
		if d != nil {
			meterData(m, d)
		}
	}
}

// string counts a string: a flat one's bytes, or a rope's nodes.
func (m *memoryMeter) string(s *String) {
	m.total += stringBlock(s)
	if s.units16() != nil {
		m.total += int64(allocsize.Of(s.length * 2))
	}
	m.addString(s.left)
	if s.left != nil {
		m.addString(s.rightSide())
	}
}

// generic visits anything else the engine holds, by reflection: its own
// types, and the slices, maps and pointers that hold them. A type of another
// package -- Intl's formatters, the compiled bytecode -- is shared or the
// program's rather than the script's heap, and is not counted.
func (m *memoryMeter) generic(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		switch v.Type() {
		case objectPtrType:
			m.addObject((*Object)(v.UnsafePointer()))
			return
		case stringPtrType:
			m.addString((*String)(v.UnsafePointer()))
			return
		case runtimePtrType, meterPtrType, jitStatePtrType, jitEntryPtrType, jitRegEntryPtrType:
			return
		case bigIntPtrType:
			m.total += bigBlock((*BigInt)(v.UnsafePointer()))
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
				re = lender
			}
			return
		case datePtrType:
			// A Date's state is go-intl's, a fixed size; what it refers to
			// is the time zone's, which every Date shares.
			if p := v.UnsafePointer(); !m.has(p) {
				m.total += int64(unsafe.Sizeof(date.Date{}))
			}
			return
		}
		elem := v.Type().Elem()
		if elem.PkgPath() != vmPackage {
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
		if v.Type() == reflect.TypeOf(Value{}) {
			if v.CanAddr() {
				m.value(*(*Value)(unsafe.Pointer(v.UnsafeAddr())))
			} else {
				m.value(Value{num: v.Field(0).Float(), ref: v.Field(1).UnsafePointer()})
			}
			return
		}
		if v.Type() == funcNameType && v.CanAddr() {
			// A name not made is its text, whose words say nothing the walk
			// of a value follows, counted once for the functions of one
			// template; one made is the string value.
			if n := (*funcName)(unsafe.Pointer(v.UnsafeAddr())); n.made() {
				m.value(n.v)
			} else if s := n.text(); s != "" && !m.has(unsafe.Pointer(unsafe.StringData(s))) {
				m.total += int64(len(s))
			}
			return
		}
		if v.Type().PkgPath() != vmPackage {
			return
		}
		for i := 0; i < v.NumField(); i++ {
			if f := v.Field(i); mayHoldHeap(f.Kind()) {
				m.values = append(m.values, f)
			}
		}
	case reflect.Slice:
		if v.IsNil() {
			return
		}
		if v.Type() == valueSliceType && v.CanAddr() {
			m.valueSlice(*(*[]Value)(unsafe.Pointer(v.UnsafeAddr())), false)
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

// stringBlock is what a string takes of its own and its text: the String
// and the bytes newStringBytes made in the same allocation, which on a
// 64-bit platform fill one of the allocator's size classes and on a 32-bit
// one fall short of it by up to 20 bytes; or the String alone, as the
// allocator rounds it, and bytes that may be another string's too. A short
// string had been counted at its struct's and its text's sizes, which on a
// 32-bit platform is seven tenths of what it takes.
func stringBlock(s *String) int64 {
	// The text's address is compared as a number: a pointer just past the
	// String, where the text is not, points past its allocation, which
	// checkptr refuses.
	if n := len(s.s); n > 0 && n <= 80 && uintptr(unsafe.Pointer(unsafe.StringData(s.s))) == uintptr(unsafe.Pointer(s))+uintptr(stringSize) {
		return int64(allocsize.Of(int(stringSize) + (n+15)&^15))
	}
	return int64(allocsize.Of(int(stringSize)) + len(s.s))
}

// bigBlock is what a BigInt on the heap takes: its header and the words of
// its room, as the allocator rounds them. A 64-bit header holds the room;
// a 32-bit one has no bits for it, and its room is taken to be a word past
// its digits, what a result an operation made in place has for its carry
// (bigInPlace).
func bigBlock(b *BigInt) int64 {
	room := b.digits() + 1
	if bits.UintSize == 64 {
		room = max(b.digits(), int(uint32(b.hdr>>bigCapShift)&bigLenMask))
	}
	return int64(allocsize.Of((1 + room) * int(bigWordSize)))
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
		reflect.Array, reflect.Map, reflect.String:
		return true
	}
	return false
}

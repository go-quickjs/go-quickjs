package vm

import (
	"reflect"
	"sync"
	"unsafe"

	"github.com/go-quickjs/go-intl/date"

	"github.com/go-quickjs/go-quickjs/internal/regexp"
)

// What the memory limit's walk does with each of the engine's own types.
//
// The engine keeps on Go's heap what a hundred types of its own describe, and
// the walk has to follow every reference in them, those of a field added
// tomorrow too. So what there is to visit in a type is found by reflection, but
// once: a plan of it says at which offsets what lies, and the walk goes by the
// plan. A type of another package -- Intl's formatters, the compiled bytecode
// -- is shared or the program's rather than the script's heap, and has nothing
// to visit, nor has a type with no name. What is left out of the measure
// besides is said at keptForSpeed, typesForSpeed and meterRootsSkipped.
//
// The plans are the process's: made as the walks of its runtimes need them,
// under a lock, and not changed once another can find them.

// meterOp is what the walk does with a value of a type.
type meterOp uint8

const (
	meterNone     meterOp = iota // nothing
	meterObject                  // an Object
	meterString                  // a String
	meterUpvalue                 // the cell of a captured variable
	meterValue                   // a Value
	meterText                    // a Go string, whose bytes it counts
	meterPointer                 // a pointer: it counts and visits the target, once
	meterCode                    // a *closureCode
	meterClosure                 // a *closure
	meterShared                  // a *SharedMemory
	meterRegexp                  // a *regexp.Regexp
	meterDate                    // a *date.Date
	meterIface                   // an interface: it visits what is in it, by its type
	meterStruct                  // a struct: it visits the fields that have something
	meterArray                   // an array, visited element by element
	meterSlice                   // a slice: it counts and visits the array under it, once
	meterValues                  // a []Value in place, whose array another may count
	meterMap                     // a map
	meterMapPair                 // a key and value of a Map's, next to each other
	meterWeakPair                // a key and value of a WeakMap's
)

// meterPlan is what there is to visit in a value of the type typ.
type meterPlan struct {
	typ  reflect.Type
	op   meterOp
	made bool
	// inPlace says the value is where a []Value may lie that is a window on
	// values counted elsewhere: not in a map or an interface.
	inPlace bool
	n       int        // an array's length
	size    uintptr    // of the type
	elem    *meterPlan // what a pointer, slice, array or map leads to
	key     *meterPlan // a map's keys
	fields  []meterField
}

// meterField is a field with something to visit, those of a struct within a
// struct among the outer one's.
type meterField struct {
	name string
	at   uintptr
	plan *meterPlan
}

// meterRoot is a field of the runtime's, or of its tail, that the walk
// starts from.
type meterRoot struct {
	_ [0]func() // nothing compares two
	meterField
	tail bool
}

// meterPart is n values of a plan's type in a row, the first at at.
type meterPart struct {
	plan *meterPlan
	at   unsafe.Pointer
	n    int
}

// meterPlans are the plans of a walk that measures, or of one that visits every
// object (memoryMeter's visit).
type meterPlans struct {
	all    bool
	byType [2]sync.Map // reflect.Type to *meterPlan, each made: the second's inPlace
	mu     sync.Mutex

	roots []meterRoot
	frame []meterField

	value, mapPair, weakPair *meterPlan
	consts, looseValues      *meterPlan
	realm, funcClass         *meterPlan
	thisBinding, funcRare    *meterPlan
	generator, ordElems      *meterPlan
	forInState, iterState    *meterPlan
	block                    *meterPlan
}

var (
	measurePlans = sync.OnceValue(func() *meterPlans { return newMeterPlans(false) })
	visitPlans   = sync.OnceValue(func() *meterPlans { return newMeterPlans(true) })
)

func meterPlansFor(all bool) *meterPlans {
	if all {
		return visitPlans()
	}
	return measurePlans()
}

// meterRootsSkipped are the fields of the runtime, and of its tail, that no
// walk starts from: what it visits by itself first (the stack and the frames),
// the tables of the engine's heap, so that layouts, templates and what is held
// weakly are counted by what keeps them, and what is of no script. someFns and
// evalTrees are lists of templates that a collection has something to do for,
// which hold none of them: walked, they had a script that makes functions and
// drops them counted as holding all it made since the last. idle other goroutines
// write (lookAtRest, lookIdle). What holds has the walk asks by itself.
var meterRootsSkipped = map[string]bool{
	"stack": true, "frames": true, "cur": true, "meter": true, "hostJobs": true, "weakMaps": true,
	"regFree": true, "regFreeTyped": true, "cbFree": true, "nativeCtxs": true, "regStates": true,
	"heap": true, "refs": true, "scratch": true, "heapStack": true, "shapeTable": true, "templateTable": true,
	"realmTable": true, "moduleTable": true, "codeTable": true,
	"mainRealm": true, "realmStack": true, "strConsts": true, "weakRefs": true, "finalizers": true,
	"pendingCleanups": true, "objFinalizers": true, "young": true,
	"hostHeld": true, "runtimeTail": true, "filled": true, "cachedShapes": true, "unboundThis": true, "idle": true,
	"someFns": true, "evalTrees": true, "holds": true,
}

func newMeterPlans(all bool) *meterPlans {
	ps := &meterPlans{all: all}
	b := meterPlanner{ps: ps}
	field := func(t reflect.Type, name string) *meterPlan {
		f, ok := t.FieldByName(name)
		if !ok {
			panic("vm: no field " + name + " in " + t.String())
		}
		return b.of(f.Type, true)
	}
	ps.value = b.of(valueType, true)
	pair := func(op meterOp) *meterPlan {
		return &meterPlan{typ: reflect.TypeFor[[2]Value](), op: op, made: true, size: 2 * unsafe.Sizeof(Value(0))}
	}
	ps.mapPair, ps.weakPair = pair(meterMapPair), pair(meterWeakPair)
	ps.consts = field(reflect.TypeFor[closureCode](), "consts")
	ps.looseValues = b.of(valueSliceType, true)
	ps.realm = b.of(reflect.TypeFor[*Realm](), true)
	ps.funcClass = field(reflect.TypeFor[funcData](), "cls")
	ps.thisBinding = b.of(reflect.TypeOf(funcExtra{}.lexThisRef), true)
	ps.funcRare = b.of(reflect.TypeOf(funcExtra{}.rare), true)
	ps.generator = b.of(generatorPtrType, true)
	ps.ordElems = b.of(reflect.TypeFor[*ordElems](), true)
	ps.forInState = b.of(reflect.TypeFor[*forInState](), true)
	ps.iterState = b.of(reflect.TypeFor[*iterState](), true)
	ps.block = field(reflect.TypeFor[arrayBufferData](), "block")

	for i, t := range []reflect.Type{reflect.TypeFor[Runtime](), reflect.TypeFor[runtimeTail]()} {
		for j := range t.NumField() {
			f := t.Field(j)
			if meterRootsSkipped[f.Name] || !all && keptForSpeed["Runtime."+f.Name] {
				continue
			}
			ps.roots = append(ps.roots, meterRoot{meterField: meterField{f.Name, f.Offset, b.of(f.Type, true)}, tail: i == 1})
		}
	}
	for i, t := 0, reflect.TypeFor[frame](); i < t.NumField(); i++ {
		f := t.Field(i)
		// withScopes has scope, where the frame is in one.
		if f.Name != "scope" {
			ps.frame = append(ps.frame, meterField{f.Name, f.Offset, b.of(f.Type, true)})
		}
	}
	b.finish()
	ps.roots = keptPlans(ps.roots, func(f meterRoot) *meterPlan { return f.plan })
	ps.frame = keptPlans(ps.frame, func(f meterField) *meterPlan { return f.plan })
	return ps
}

// keptPlans is those of fs that have something to visit.
func keptPlans[F any](fs []F, plan func(F) *meterPlan) []F {
	kept := fs[:0]
	for _, f := range fs {
		if plan(f).op != meterNone {
			kept = append(kept, f)
		}
	}
	return kept
}

// of is the plan of a value of the type t that an interface or a host's
// object has.
func (ps *meterPlans) of(t reflect.Type) *meterPlan {
	if p, ok := ps.byType[0].Load(t); ok {
		return p.(*meterPlan)
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	b := meterPlanner{ps: ps}
	p := b.of(t, false)
	b.finish()
	return p
}

// meterPlanner makes plans, and those of the types they lead to, and gives them
// to the others once all are made.
type meterPlanner struct {
	ps    *meterPlans
	plans [2]map[reflect.Type]*meterPlan // as meterPlans' byType
	left  []*meterPlan
}

// of is t's plan, which finish makes where it is new: a type may lead to
// itself.
func (b *meterPlanner) of(t reflect.Type, inPlace bool) *meterPlan {
	i := 0
	if inPlace {
		i = 1
	}
	if p, ok := b.ps.byType[i].Load(t); ok {
		return p.(*meterPlan)
	}
	if p := b.plans[i][t]; p != nil {
		return p
	}
	if b.plans[i] == nil {
		b.plans[i] = map[reflect.Type]*meterPlan{}
	}
	p := &meterPlan{typ: t, size: t.Size(), inPlace: inPlace}
	b.plans[i][t] = p
	b.left = append(b.left, p)
	return p
}

func (b *meterPlanner) finish() {
	for len(b.left) > 0 {
		p := b.left[len(b.left)-1]
		b.left = b.left[:len(b.left)-1]
		b.make(p)
	}
	for i, plans := range b.plans {
		for t, p := range plans {
			b.ps.byType[i].Store(t, p)
		}
	}
}

// make makes the plan p, and that of any type p's has within it.
func (b *meterPlanner) make(p *meterPlan) *meterPlan {
	if p.made {
		return p
	}
	p.made = true
	t := p.typ
	switch t.Kind() {
	case reflect.Uint32:
		switch t {
		case objectType:
			p.op = meterObject
		case stringType:
			p.op = meterString
		case upvalueType:
			p.op = meterUpvalue
		}
	case reflect.Uint64:
		if t == valueType {
			p.op = meterValue
		}
	case reflect.String:
		p.op = meterText
	case reflect.Interface:
		p.op = meterIface
	case reflect.Pointer:
		b.pointer(p)
	case reflect.Struct:
		b.fields(p)
	case reflect.Array:
		p.elem, p.n = b.make(b.of(t.Elem(), p.inPlace)), t.Len()
		if p.elem.op != meterNone && p.n != 0 {
			p.op = meterArray
		}
	case reflect.Slice:
		p.op, p.elem = meterSlice, b.of(t.Elem(), true)
		if t == valueSliceType && p.inPlace {
			p.op = meterValues
		}
	case reflect.Map:
		p.op, p.key, p.elem = meterMap, b.of(t.Key(), false), b.of(t.Elem(), false)
	}
	return p
}

func (b *meterPlanner) pointer(p *meterPlan) {
	switch p.typ {
	case closureCodePtrType:
		if !b.ps.all {
			p.op = meterCode
			return
		}
	case closurePtrType:
		if !b.ps.all {
			p.op = meterClosure
			return
		}
	case framePtrType:
		// The walk looks into each frame under way, by the fields its
		// maker wrote (frame). What names one besides, as the levels of
		// native code Go goes on with do (jitUnwind), may name one whose
		// this is what the frame before it at its depth had.
		if !b.ps.all {
			return
		}
	case runtimePtrType, meterPtrType, jitStatePtrType, jitEntryPtrType, jitRegEntryPtrType, jitBaselinePtrType:
		return
	case sharedMemoryPtrType:
		p.op = meterShared
		return
	case regexpPtrType:
		p.op = meterRegexp
		return
	case datePtrType:
		p.op = meterDate
		return
	}
	if elem := p.typ.Elem(); b.looksInto(elem) {
		p.op, p.elem = meterPointer, b.of(elem, true)
	}
}

// looksInto reports whether the walk looks into the named type t: the package's
// own, but for those that no measure counts.
func (b *meterPlanner) looksInto(t reflect.Type) bool {
	return t.PkgPath() == vmPackage && (b.ps.all || !typesForSpeed[t.Name()])
}

func (b *meterPlanner) fields(p *meterPlan) {
	t := p.typ
	if !b.looksInto(t) {
		return
	}
	for i := range t.NumField() {
		f := t.Field(i)
		if !b.ps.all && keptForSpeed[t.Name()+"."+f.Name] || collectorsOwn[t.Name()+"."+f.Name] {
			continue
		}
		in := b.make(b.of(f.Type, p.inPlace))
		switch in.op {
		case meterNone:
		case meterStruct:
			for _, g := range in.fields {
				p.fields = append(p.fields, meterField{f.Name + "." + g.name, f.Offset + g.at, g.plan})
			}
		default:
			p.fields = append(p.fields, meterField{f.Name, f.Offset, in})
		}
	}
	if len(p.fields) != 0 {
		p.op = meterStruct
	}
}

// look visits the value of plan's type at at. What it leads to is listed, not
// visited, so that at need not outlive the call.
func (m *memoryMeter) look(plan *meterPlan, at unsafe.Pointer) {
	switch plan.op {
	case meterNone:
	case meterObject:
		m.addObject(*(*Object)(at))
	case meterString:
		m.addString(*(*String)(at))
	case meterUpvalue:
		m.cell(*(*upvalue)(at))
	case meterValue:
		if v := *(*Value)(at); v.meterVisit() {
			m.value(v)
		}
	case meterText:
		m.total += int64(len(*(*string)(at)))
	case meterStruct:
		for i := range plan.fields {
			f := &plan.fields[i]
			m.look(f.plan, unsafe.Add(at, f.at))
		}
	case meterArray:
		for i := range plan.n {
			m.look(plan.elem, unsafe.Add(at, uintptr(i)*plan.elem.size))
		}
	case meterSlice:
		// A backing array is counted once, as a pointer's target is: the
		// closures of one function share its names, constants and caches
		// (closure.ic), which had been counted for each. A slice of any type
		// is an address, a length and a room, which one of bytes reads.
		s := *(*[]byte)(at)
		if cap(s) == 0 || m.has(unsafe.Pointer(unsafe.SliceData(s))) {
			return
		}
		m.total += int64(cap(s)) * int64(plan.elem.size)
		m.run(plan.elem, unsafe.Pointer(unsafe.SliceData(s)), len(s))
	case meterValues:
		// Among them the registers a suspended generator keeps, and a
		// frame's window on the stack.
		vs := *(*[]Value)(at) // elems: a measurement runs no script
		m.total += int64(len(vs)) * valueSize
		for _, v := range vs {
			m.loose(v)
		}
	case meterMap:
		m.goMap(plan, at)
	case meterIface:
		m.any(reflect.NewAt(plan.typ, at).Elem().Interface())
	case meterMapPair:
		if kv := (*[2]Value)(at); !kv[0].sameBits(deletedKey) {
			m.values(kv[:])
		}
	case meterWeakPair:
		if kv := (*[2]Value)(at); kv[0].IsHeapRef() && kv[1].meterVisit() {
			m.value(kv[1])
		}
	default:
		m.pointer(plan, *(*unsafe.Pointer)(at))
	}
}

// run lists n values of a plan's type that lie in a row. The list grows here alone, and the
// array that it has outgrown is cleared: Go's collector may be led to that, dead as it is,
// when the memory of the engine's heap that it has pointers into is Go's own (package
// addrwait).
func (m *memoryMeter) run(plan *meterPlan, at unsafe.Pointer, n int) {
	if n <= 0 || plan.op == meterNone {
		return
	}
	if has := len(m.parts); has == cap(m.parts) {
		was := m.parts
		m.parts = append(make([]meterPart, 0, max(16, 2*has)), was...)
		clear(was)
	}
	m.parts = append(m.parts, meterPart{plan, at, n})
}

// step visits what comes next of the run listed last, up to the first that leads
// to another run. One is not listed while its last is visited: a list linked by
// pointers would have a run left for each.
func (m *memoryMeter) step() {
	last := len(m.parts) - 1
	p := m.parts[last]
	m.in = p.plan
	if p.plan.op == meterValue {
		m.stepValues(last, unsafe.Slice((*Value)(p.at), p.n)) // elems: a measurement runs no script
		return
	}
	if p.n > 1 {
		m.parts[last] = meterPart{p.plan, unsafe.Add(p.at, p.plan.size), p.n - 1}
	} else {
		m.parts[last] = meterPart{}
		m.parts = m.parts[:last]
	}
	m.look(p.plan, p.at)
}

// stepValues is step for the values vs, the run listed at last.
func (m *memoryMeter) stepValues(last int, vs []Value) {
	for i, v := range vs {
		if i == len(vs)-1 {
			m.parts[last] = meterPart{}
			m.parts = m.parts[:last]
		}
		if !v.meterVisit() {
			continue
		}
		m.value(v)
		if len(m.objects) == 0 && len(m.strings) == 0 {
			continue
		}
		m.listed()
		if i < len(vs)-1 && len(m.parts) > last+1 {
			m.parts[last].at, m.parts[last].n = unsafe.Pointer(&vs[i+1]), len(vs)-i-1
			return
		}
	}
}

// meterKnown is the plan of a type, by the address that an interface has for it.
type meterKnown struct {
	typ  unsafe.Pointer
	plan *meterPlan
}

// any visits what is in an interface, by its type.
func (m *memoryMeter) any(v any) {
	if v == nil {
		return
	}
	typ := *(*unsafe.Pointer)(unsafe.Pointer(&v))
	k := &m.known[uintptr(typ)>>5%uintptr(len(m.known))]
	if k.typ != typ {
		*k = meterKnown{typ, m.plans.of(reflect.TypeOf(v))}
	}
	switch plan := k.plan; {
	case plan.op == meterNone:
	case plan.typ.Kind() == reflect.Pointer:
		m.pointer(plan, reflect.ValueOf(v).UnsafePointer())
	default:
		at := reflect.New(plan.typ)
		at.Elem().Set(reflect.ValueOf(v))
		m.look(plan, at.UnsafePointer())
	}
}

// goMap visits the map of plan's type at at.
func (m *memoryMeter) goMap(plan *meterPlan, at unsafe.Pointer) {
	v := reflect.NewAt(plan.typ, at).Elem()
	n := v.Len()
	m.total += int64(n) * int64(plan.key.size+plan.elem.size) * 3 / 2
	keys, elems := plan.key.op != meterNone, plan.elem.op != meterNone
	if n == 0 || !keys && !elems {
		return
	}
	var key, elem reflect.Value
	if keys {
		key = reflect.New(plan.key.typ)
	}
	if elems {
		elem = reflect.New(plan.elem.typ)
	}
	for it := v.MapRange(); it.Next(); {
		if keys {
			key.Elem().SetIterKey(it)
			m.look(plan.key, key.UnsafePointer())
		}
		if elems {
			elem.Elem().SetIterValue(it)
			m.look(plan.elem, elem.UnsafePointer())
		}
	}
}

// pointer visits what p, of plan's type, points to.
func (m *memoryMeter) pointer(plan *meterPlan, p unsafe.Pointer) {
	if p == nil {
		return
	}
	switch plan.op {
	case meterPointer:
		if plan.typ == generatorPtrType {
			// A generator object's, or an async function's, which the
			// promise it waits for names.
			if m.generators = true; m.suspended != nil {
				m.letGoSuspended((*generator)(p))
			}
		}
		if !m.has(p) {
			m.total += int64(plan.elem.size)
			m.run(plan.elem, p, 1)
		}
	case meterCode:
		m.closureCode((*closureCode)(p))
	case meterClosure:
		if !m.has(p) {
			m.closure((*closure)(p))
		}
	case meterShared:
		// Other agents change it as it is read, so only its size is
		// counted, which does not move: what is reserved -- or, of
		// memory a host owns, which reserves address space that is not
		// memory, what is in use.
		sm := (*SharedMemory)(p)
		if sm.host != nil {
			m.total += sm.length.Load()
		} else {
			m.total += int64(cap(sm.mem))
		}
	case meterRegexp:
		m.regexp((*regexp.Regexp)(p))
	case meterDate:
		// A Date's state is go-intl's, a fixed size; what it refers to
		// is the time zone's, which every Date shares.
		if !m.has(p) {
			m.total += int64(unsafe.Sizeof(date.Date{})+7) &^ 7 // as Go allocates it
		}
	}
}

// regexp counts a pattern, which is the regexp package's to say what it takes:
// the compiled program, shared by the RegExps made from one pattern and counted
// once, what each holds of its own, and the pattern a RegExp was cloned from,
// which it keeps.
func (m *memoryMeter) regexp(re *regexp.Regexp) {
	for re != nil && !m.has(unsafe.Pointer(re)) {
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
}

// has reports whether the walk has visited p, marking it visited.
func (m *memoryMeter) has(p unsafe.Pointer) bool { return !m.seen.add(uintptr(p)) }

// addrSet is a set of addresses on Go's heap: a bit for each eight
// bytes of the kilobytes that hold one, in a table of open addressing. What it is asked for
// lies close together, as a program allocates it. It keeps nothing alive.
type addrSet struct {
	table []addrBits
	n     int
	// last is the entry asked for last.
	last *addrBits
	// odd are those that do not lie at an eighth byte.
	odd map[uintptr]struct{}
}

const (
	addrWordShift = 3 // Go allocates by eight bytes
	addrPageShift = addrWordShift + 7
	addrTableMin  = 1 << 8
)

type addrBits struct {
	page uintptr // its number and one, 0 for an entry not in use
	bits [2]uint64
}

// add adds p, reporting whether it was not there.
func (s *addrSet) add(p uintptr) bool {
	if p&(1<<addrWordShift-1) != 0 {
		if _, ok := s.odd[p]; ok {
			return false
		}
		if s.odd == nil {
			s.odd = map[uintptr]struct{}{}
		}
		s.odd[p] = struct{}{}
		return true
	}
	page := p>>addrPageShift + 1
	e := s.last
	if e == nil || e.page != page {
		e = s.entry(page)
		s.last = e
	}
	i := p >> addrWordShift & 127
	if e.bits[i/64]&(1<<(i%64)) != 0 {
		return false
	}
	e.bits[i/64] |= 1 << (i % 64)
	return true
}

// entry is the entry of page, made if there is none.
func (s *addrSet) entry(page uintptr) *addrBits {
	if s.n >= len(s.table)/4*3 {
		old := s.table
		s.table = make([]addrBits, max(2*len(old), addrTableMin))
		for i := range old {
			if e := &old[i]; e.page != 0 {
				*s.place(e.page) = *e
			}
		}
	}
	e := s.place(page)
	if e.page == 0 {
		e.page = page
		s.n++
	}
	return e
}

// place is where the entry of page is, or is to be.
func (s *addrSet) place(page uintptr) *addrBits {
	mask := uintptr(len(s.table) - 1)
	for i := uintptr(uint32(page)*0x9e3779b1>>7) & mask; ; i = (i + 1) & mask {
		if e := &s.table[i]; e.page == page || e.page == 0 {
			return e
		}
	}
}

// clear empties the set. It keeps its table for as many again, but not one that
// was hardly used.
func (s *addrSet) clear() {
	if len(s.table) > addrTableMin && s.n < len(s.table)/8 {
		s.table = nil
	}
	clear(s.table)
	s.n, s.last, s.odd = 0, nil, nil
}

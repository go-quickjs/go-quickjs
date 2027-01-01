package vm

import (
	"fmt"
	"math"
	"sync/atomic"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Record tables for shapes, closure templates, realms, modules, and regCode
// units backed directly by Runtime.heap's five RecordTables (docs/engine-heap-design.md,
// "Records").
//
// Each table is a strong Go slice indexed by 1-based record ID. During major
// GC, unreachable records are killed (zeroed and cleared from the slice so
// their Go-side allocations are collected and their IDs are reused).

// shapeRecord is a shape of a tree as its own record: a realm makes some
// 660 of them, each a map's.
type shapeRecord shape

// looseShapeRecord is the record of a shape of no tree, which would tell
// it its runtime.
type looseShapeRecord struct {
	rt *Runtime
	*shape
}

// GoSides implements heap.GoSided.
func (rec *shapeRecord) GoSides(add func(unsafe.Pointer, uintptr)) {
	add(unsafe.Pointer(rec), unsafe.Sizeof(*rec))
}

// GoSides implements heap.GoSided.
func (rec *looseShapeRecord) GoSides(add func(unsafe.Pointer, uintptr)) {
	add(unsafe.Pointer(rec.shape), unsafe.Sizeof(*rec.shape))
}

func (rec *shapeRecord) TraceRecord(v *heap.Visitor) { (*shape)(rec).traceRecord(v) }

func (rec *shapeRecord) SweepRecordWeak(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	(*shape)(rec).sweepRecordWeak(rec.tree.rt, isMajor, isLive, isRecordLive)
}

// String is for the message of a check of the heap's.
func (rec *shapeRecord) String() string      { return (*shape)(rec).describe() }
func (rec *looseShapeRecord) String() string { return rec.describe() }

func (s *shape) describe() string {
	return fmt.Sprintf("unique %v, root %v of class %v, prototype %#x", s.unique, s.parent == nil, s.rootClass, uint32(s.proto))
}

// CountRecord implements heap.Counted.
func (rec *shapeRecord) CountRecord() { rec.tree.rt.layoutTables.live += (*shape)(rec).tableBytes() }

func (rec *shapeRecord) KillRecord() { (*shape)(rec).killRecord(rec.tree.rt) }

func (rec *looseShapeRecord) TraceRecord(v *heap.Visitor) { rec.traceRecord(v) }

func (rec *looseShapeRecord) SweepRecordWeak(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	rec.sweepRecordWeak(rec.rt, isMajor, isLive, isRecordLive)
}

// CountRecord implements heap.Counted.
func (rec *looseShapeRecord) CountRecord() { rec.rt.layoutTables.live += rec.tableBytes() }

func (rec *looseShapeRecord) KillRecord() { rec.killRecord(rec.rt) }

func (s *shape) traceRecord(v *heap.Visitor) {
	if s.recordDead {
		return
	}
	if s.proto != 0 {
		v.VisitRef(heap.Ref(s.proto))
	}
	if s.key != 0 {
		v.VisitAtom(uint32(s.key))
	}
	own := 0
	for p := s.parent; p != nil; p = p.parent {
		if p.recordID != 0 {
			v.VisitRecord(heap.RecordShape, p.recordID)
			if n := int(p.n); !s.unique && !s.loose && !p.unique && !p.loose && !p.recordDead && n > 0 && n <= int(s.n) &&
				p.keys[n-1].key == s.keys[n-1].key {
				// The keys it has from a layout it grew from are that one's
				// to visit: a chain of layouts would else have each visited
				// as often as there are layouts past it. A shared layout's
				// never change, so that one a minor collection does not look
				// at has names whose symbols are old.
				own = n
			}
			break
		}
		if p.proto != 0 {
			v.VisitRef(heap.Ref(p.proto))
		}
	}
	if !v.SkipsAtoms() {
		for _, k := range s.keys[s.unvisited(v.Mark(), own):s.n] {
			v.VisitAtom(uint32(k.key))
		}
	}
	if s.side != nil {
		for _, pr := range s.side.roots {
			if pr != nil && pr.recordID != 0 {
				v.VisitRecord(heap.RecordShape, pr.recordID)
			}
		}
		if s.side.elems != nil {
			s.side.elems.trace(v)
		}
		if s.side.forIn != nil {
			for _, k := range s.side.forIn.keys {
				v.VisitValue(k.HeapValue())
			}
			for _, a := range s.side.forIn.atoms {
				v.VisitAtom(uint32(a))
			}
		}
		if s.side.recNames != nil {
			for _, k := range s.side.recNames.keys {
				v.VisitValue(k.HeapValue())
			}
			for _, a := range s.side.recNames.atoms {
				v.VisitAtom(uint32(a))
			}
		}
		s.side.traceRests(v)
		if s.side.programs != nil {
			traceKept[struct{}](s.side.programs, v)
		}
	}
	s.traceJIT(v)
}

func (s *shape) sweepRecordWeak(r *Runtime, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	if s.recordDead {
		return
	}
	if s.side != nil && s.side.info != nil {
		s.askProtoNoted(r)
	}
	if r.heap.Looking() {
		if s.side != nil {
			pools := false
			for e := s.side.rest; e != nil; e = e.next {
				pools = pools || e.pool != nil
			}
			if pools || s.side.programs != nil {
				// The sweep has more to do here than to let go of what is dead.
				isRecordLive(heap.RecordShape, 0)
				return
			}
			if s.side.info != nil && len(s.side.info.users) > 0 {
				for _, u := range s.side.info.users {
					if u != 0 {
						isLive(heap.Ref(u))
					}
				}
			}
			if s.side.spread != nil {
				sp := s.side.spread
				for i := range sp.from {
					f, to := sp.from[i], sp.to[i]
					if f != nil || to != nil {
						_ = f.dead(isRecordLive)
						_ = to.dead(isRecordLive)
					}
				}
			}
		}
		if s.next != nil {
			_ = s.next.dead(isRecordLive)
		}
		return
	}
	if s.side != nil && s.side.info != nil && len(s.side.info.users) > 0 {
		users := s.side.info.users
		kept := users[:0]
		for _, u := range users {
			if u != 0 && isLive(heap.Ref(u)) {
				kept = append(kept, u)
			}
		}
		clear(users[len(kept):])
		s.side.info.users = kept
	}
	if s.side != nil {
		for e := s.side.rest; e != nil; e = e.next {
			if e.pool != nil {
				r.jitDrainRest(e)
			}
		}
	}
	if !isMajor {
		return
	}
	if s.side != nil && s.side.programs != nil {
		sweepKept[struct{}](s.side.programs, isRecordLive)
	}
	s.dropDeadNext(isRecordLive)
	if s.side != nil && s.side.spread != nil {
		sp := s.side.spread
		for i := range sp.from {
			f, to := sp.from[i], sp.to[i]
			if f == nil && to == nil {
				continue
			}
			if f.dead(isRecordLive) || to.dead(isRecordLive) {
				sp.from[i] = nil
				sp.to[i] = nil
			}
		}
	}
}

// waits reports whether s is a layout that has no number yet.
func (s *shape) waits() bool {
	return s != nil && s.recordID == 0 && !s.recordDead && s != noShape && s != dictShape && s != setterNext
}

// dead reports whether s, if it is any, is a layout that a major collection has
// found dead, by what that says is alive. It asks of one that an earlier one did
// too: that has no number any more, and no record has the number 0.
func (s *shape) dead(isRecordLive func(heap.RecordTable, uint32) bool) bool {
	return s != nil && (s.recordDead || s.recordID != 0) && !isRecordLive(heap.RecordShape, s.recordID)
}

// dropDeadNext lets go of the first transition out of s where a major collection
// found its shape dead. That may be another's child (ctorChild), so that s asks;
// the others out of s are taken out as they die (letGo). One of those is the first
// from when it is next taken (takeAgain).
//
// The dead first's keys, and those of what grew from it, were in the room past
// s's in one array, and in one index (extendKeys, child). No layout reads that
// room in the array any more: a shape grown from the first holds it, and a
// loose or a unique layout has a copy. But an object that left such a layout by
// a delete or a change of an attribute reads the index still (borrowed), where
// a key's place is overwritten by the next shape to give that key another. So s
// is lent (shapeLent): no later child extends either in place.
func (s *shape) dropDeadNext(isRecordLive func(heap.RecordTable, uint32) bool) {
	if s.next != nil && s.next.dead(isRecordLive) {
		s.next = nil
		s.marks |= shapeLent
	}
}

// stays reports whether s, which has had a number, lives, or outlives the collection
// that is sweeping, whether or not that has come to it yet. A layout that has died asks it
// of its parent as its number is taken, and again as it is taken out of the parent's
// transitions, after that sweep or a later one (letGoSome).
func (s *shape) stays(h *heap.Heap) bool { return h.IsRecordLive(heap.RecordShape, s.recordID) }

func (s *shape) killRecord(r *Runtime) {
	id := s.recordID
	s.recordDead = true
	atomic.StoreUint32(&s.recordID, 0)
	s.proto = 0
	if !s.unique && s.tree != nil {
		s.tree.count--
		if p := s.parent; p != nil && (p.more != nil || p.keptOut != 0) && p.stays(r.heap) {
			if s.marks&(shapeSeen|shapeProgram) != 0 && p.keptOut > 0 {
				p.keptOut--
			}
			if p.more != nil {
				s.tree.gone = append(s.tree.gone, s)
				s.tree.goneNew++
			}
		}
	}
	if int(id) < len(r.shapeTable) {
		r.shapeTable[id] = nil
	}
	r.heap.RecordFreed(shapeBytes)
}

// layoutTables is what the heap has counted for the tables of layouts besides
// the layouts themselves (shapeBytes): the indexes of their keys, and the keys
// of a layout that is one object's own. A layout lives until a major collection
// finds it dead, and a script that uses objects as dictionaries makes one, with
// both, for each: uglify-js had 19 MB of indexes wait, uncounted. They grow
// where nothing knows the heap, so that each major collection counts those that
// live anew.
type layoutTables struct{ counted, live uint64 }

// layoutGrew counts n bytes of a layout's tables, just made.
func (r *Runtime) layoutGrew(n uint64) {
	if r.heap == nil || r.heapClosed {
		return
	}
	r.layoutTables.counted += n
	r.heap.RecordKept(n)
}

// recount ends a major collection's count, which the sweep of the layouts has
// made, and gives the bytes of those that died.
func (t *layoutTables) recount(h *heap.Heap) uint64 {
	h.RecordLet(t.counted)
	h.RecordKept(t.live)
	died := t.counted - min(t.counted, t.live)
	t.counted, t.live = t.live, 0
	return died
}

// tableBytes is what s's tables take: not those it has of another layout,
// whose keys its own begin with, or whose object it was given to (borrowed).
func (s *shape) tableBytes() uint64 {
	n := uint64(0)
	if x := s.index; x != nil && !s.borrowed && (s.unique || s.parent == nil || s.parent.index != x) {
		n = x.bytes()
	}
	if s.unique {
		n += uint64(cap(s.keys)) * uint64(unsafe.Sizeof(propKey{}))
	}
	return n
}

// bytes is what x takes.
func (x *propIndex) bytes() uint64 {
	return uint64(unsafe.Sizeof(*x)) + uint64(cap(x.slots.e))*uint64(unsafe.Sizeof(slotEntry{}))
}

type templateRecord struct {
	rt *Runtime
	id uint32
	// bytes is what the template's tables take with itself, as the heap has
	// counted it (templateGrew).
	bytes uint32
	// tree is what the heap has counted besides for the syntax tree that the
	// function of evaluated code keeps until its first call, with those of
	// the functions in it (treeKept).
	tree uint32
	cl   *closure
	cc   *closureCode
}

// GoSides implements heap.GoSided.
func (rec *templateRecord) GoSides(add func(unsafe.Pointer, uintptr)) {
	add(unsafe.Pointer(rec.cl), unsafe.Sizeof(*rec.cl))
	add(unsafe.Pointer(rec.cc), unsafe.Sizeof(*rec.cc))
}

func (rec *templateRecord) TraceRecord(v *heap.Visitor) {
	cc := rec.cc
	if cc == nil || cc.recordDead {
		return
	}
	if rec.cl != nil && rec.cl.realm != nil && rec.cl.realm.recordID != 0 {
		v.VisitRecord(heap.RecordRealm, rec.cl.realm.recordID)
	}
	if cc.env != 0 {
		v.VisitRef(heap.Ref(cc.env))
	}
	for _, a := range cc.names {
		v.VisitAtom(uint32(a))
	}
	v.VisitValue(cc.name.v.HeapValue())
	for _, c := range cc.consts {
		if tid := c.templateID(); tid != 0 {
			v.VisitRecord(heap.RecordTemplate, tid)
		} else {
			v.VisitValue(c.HeapValue())
		}
	}
	if cc.codeRecordID != 0 {
		v.VisitRecord(heap.RecordCode, cc.codeRecordID)
	}
	for i := range cc.ic {
		// All else a cache names, the initializer's too, it holds weakly
		// (cacheSweep), its layouts for as long as their prototypes live
		// (askCachedShapes).
		rec.rt.traceShared(v, &cc.ic[i])
		if v.PassesCaches() {
			continue // the sweep clears what a cache names of the dead
		}
		if cc.ic[i].shape.waits() && rec.rt.heap.MarkOpen() {
			// A literal's root that its program's sites were given, which is
			// named once it has a number: read again by the last step.
			rec.rt.cacheListed(&cc.ic[i])
		}
	}
	if v.IsMajor() {
		rec.rt.askCachedShapes(cc)
	}
	if asksShared(v) {
		cc.askSharedCaches()
	}
	cc.traceCallFeed(v)
	cc.traceJIT(rec.rt, v)
}

func (rec *templateRecord) SweepRecordWeak(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	cc := rec.cc
	if cc == nil || cc.recordDead {
		return
	}
	gone := isMajor && rec.tree != 0 && rec.cl != nil && rec.cl.fn.Reg.EvalAST() == 0 // let go of by its age
	if h := rec.rt.heap; gone && h.Looking() && h.MarkOpen() {
		isRecordLive(heap.RecordShape, 0) // it has something to do here
		return
	}
	if cc.someFn != 0 && !isLive(heap.Ref(cc.someFn)) {
		cc.someFn = 0
	}
	cc.sweepCaches(isMajor, isLive, isRecordLive)
	cc.sweepJITWeak(isMajor, isLive, isRecordLive)
	if gone {
		rec.treeGone()
	}
}

// treeKept has the heap count the syntax tree of rec's function, one of
// evaluated code that no call has run. Nothing but the function's template
// keeps it, which only a major collection frees, and it takes several times
// what the template does: a program that makes a function of a text again and
// again had 150 MB of them wait for the next one, and Go's heap grow by as
// much again. (A program's functions are the host's to keep, with their trees.)
// It is counted until the function is compiled, whose own functions' templates
// have theirs counted then, or the tree is let go of.
func (rec *templateRecord) treeKept() {
	if n := rec.cl.fn.Reg.EvalAST(); n != 0 {
		rec.tree = uint32(min(n, math.MaxInt32))
		rec.rt.heap.RecordKept(uint64(rec.tree))
		rec.rt.evalTrees = append(rec.rt.evalTrees, rec)
	}
}

// dropEvalTrees has evaluated code let go of the syntax trees of what no call has
// run yet (treeKept), as a major collection begins to mark. Which of it is dead is
// known only as a mark ends, and one in steps ends some megabytes later, of what a
// program that evaluates allocates: a cycle of Go's that ran meanwhile marked the
// trees of the dead with those of the living, and let its heap grow by as much
// again. What is called later is parsed again, a function at a time, as after
// ASTAge cycles.
func (r *Runtime) dropEvalTrees() {
	for _, rec := range r.evalTrees {
		if rec.tree == 0 || rec.cl == nil {
			continue
		}
		l := rec.cl.fn.Reg
		l.DropEvalASTs() // all of its text's, which have nothing left for the others here
		if l.EvalAST() == 0 {
			rec.treeGone()
		}
	}
	clear(r.evalTrees)
	r.evalTrees = r.evalTrees[:0]
}

// treeGone ends treeKept's count.
func (rec *templateRecord) treeGone() {
	rec.rt.heap.RecordLet(uint64(rec.tree))
	rec.tree = 0
}

// sweepCaches forgets what of cc's sites' caches died.
func (cc *closureCode) sweepCaches(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	w := cacheSweep{isMajor: isMajor, looking: isMajor && cc.recordRT.heap.Looking(), isLive: isLive, isRecordLive: isRecordLive}
	if cc.ctorInit != nil {
		w.init(cc)
	}
	for i := range cc.ic {
		w.prop(&cc.ic[i])
	}
	if cc.fwd != nil {
		for i := range cc.fwd {
			w.prop(&cc.fwd[i])
		}
	}
	w.calls(cc)
	if cc.arrays != nil {
		for _, ar := range *cc.arrays {
			if ar != nil && ar.shapeID != 0 && !isRecordLive(heap.RecordShape, ar.shapeID) {
				ar.shapeID = 0
			}
		}
	}
}

// forgetCaches empties cc's sites' caches, as sweepCaches does where all has
// died, without a look at what they hold, and has cc name no slot of the JIT's
// hint table, which may be another function's by now (regForgetHints).
func (cc *closureCode) forgetCaches() {
	cc.forgetHint()
	if ci := cc.ctorInit; ci != nil {
		ci.forget()
	}
	for i := range cc.ic {
		cc.ic[i] = propCache{shape: noShape, ownShape: noShape}
	}
	if cc.fwd != nil {
		for i := range cc.fwd {
			cc.fwd[i] = propCache{shape: noShape, ownShape: noShape}
		}
	}
	clear(cc.regCalls)
	if cc.regSeen != nil {
		for i := range *cc.regSeen {
			(*cc.regSeen)[i] = regCallSeen{kind: regSeenDied}
		}
	}
	if cc.arrays != nil {
		for _, ar := range *cc.arrays {
			if ar != nil {
				ar.shapeID = 0
			}
		}
	}
}

func (rec *templateRecord) KillRecord() {
	id := rec.id
	if cc := rec.cc; cc != nil {
		// Its sites' caches name what died with it, and are left as they are:
		// nothing runs a template without a record, and few are ever given
		// another, which empties them (registerTemplateClosure). To empty all
		// was the most of what the pause that finds many dead took for them. Its
		// function has died with it (someFn), of which no list tells.
		cc.someFn = 0
		cc.recordDead = true
		cc.recordID = 0
		cc.codeRecordID = 0
		if s := cc.sharedFn; s != nil {
			// No function that shares it is left.
			rec.rt.heap.FreeShared(s.slot)
			cc.sharedFn = nil
		}
		rec.cc = nil
	}
	rec.cl = nil
	rec.rt.heap.RecordFreed(uint64(rec.bytes))
	rec.treeGone()
	if rec.rt != nil && int(id) < len(rec.rt.templateTable) {
		rec.rt.templateTable[id] = nil
	}
}

type realmRecord struct {
	rt *Runtime
	id uint32
	re *Realm
}

// GoSides implements heap.GoSided.
func (rec *realmRecord) GoSides(add func(unsafe.Pointer, uintptr)) {
	add(unsafe.Pointer(rec.re), unsafe.Sizeof(*rec.re))
}

// traceTemplateObjects visits the arrays of strings the realm's tagged templates
// have, of those whose code may still run.
func (re *Realm) traceTemplateObjects(v *heap.Visitor) {
	for _, ts := range re.templateCache {
		if ts == nil || goneFn(ts.fn, &ts.dead) {
			continue
		}
		for _, o := range ts.objects {
			if o != 0 {
				v.VisitRef(heap.Ref(o))
			}
		}
	}
}

func (rec *realmRecord) TraceRecord(v *heap.Visitor) {
	re := rec.re
	if re == nil || re.recordDead {
		return
	}
	visitObj := func(o Object) {
		if o != 0 {
			v.VisitRef(heap.Ref(o))
		}
	}
	visitObj(re.scope)
	visitObj(re.sandbox)
	visitObj(re.global)
	for a, e := range re.lazyGlobals {
		v.VisitAtom(uint32(a))
		if e != nil {
			visitObj(e.getter)
		}
	}
	for _, o := range re.intlProtos {
		visitObj(o)
	}
	if re.intlFallback != 0 {
		v.VisitRef(heap.Ref(re.intlFallback))
	}
	visitObj(re.intlNamespace)
	visitObj(re.temporalNamespace)
	visitObj(re.temporalDurationProto)
	visitObj(re.temporalInstantProto)
	visitObj(re.temporalPlainDateProto)
	visitObj(re.temporalPlainDateTimeProto)
	visitObj(re.temporalPlainMonthDayProto)
	visitObj(re.temporalPlainTimeProto)
	visitObj(re.temporalPlainYearMonthProto)
	visitObj(re.temporalZonedDateTimeProto)
	visitObj(re.globalLex)
	v.VisitValue(re.stackAccessor.HeapValue())
	visitObj(re.stackGetter)
	visitObj(re.stackSetter)
	for _, o := range re.frameless {
		visitObj(o)
	}
	v.VisitValue(re.globalThis.HeapValue())
	visitObj(re.genFuncProto)
	visitObj(re.asyncFuncProto)
	visitObj(re.asyncGenFuncProto)
	visitObj(re.typedArrayCtor)
	for _, o := range re.typedArrayProtos {
		visitObj(o)
	}
	for _, o := range re.typedArrayCtors {
		visitObj(o)
	}
	for k, o := range re.collectionCtors {
		visitObj(o)
		visitObj(re.collectionProtos[k])
	}
	visitObj(re.promiseCtor)
	visitObj(re.promiseThenFn)
	visitObj(re.promiseResolveFn)
	visitObj(re.promiseSpecies)
	visitObj(re.throwTypeErrorFn)
	visitObj(re.hasInstanceFn)
	visitObj(re.regexpExecFn)
	visitObj(re.applyFn)
	visitObj(re.typedLengthFn)
	visitObj(re.callFn)
	visitObj(re.reflectConstructFn)
	visitObj(re.objectToStringFn)
	visitObj(re.arrayValuesFn)
	visitObj(re.arrayIterNextFn)
	visitObj(re.uint8Proto)
	visitObj(re.iteratorCtor)
	visitObj(re.helperProto)
	visitObj(re.wrapProto)
	visitObj(re.evalFn)
	visitObj(re.arrayBufferProto)
	visitObj(re.sharedArrayBufferCtor)
	visitObj(re.abstractModuleSource)
	visitObj(re.arrayBufferCtor)
	visitObj(re.typedArrayProto)
	visitObj(re.genIterFn)
	v.VisitValue(re.throwTypeErrorPair.HeapValue())
	visitObj(re.genReturnFn)
	visitObj(re.regexpTestFn)
	visitObj(re.strReplaceFn)
	visitObj(re.strSplitFn)
	visitObj(re.strMatchFn)
	visitObj(re.genNextFn)
	for i := range re.mapWalks {
		visitObj(re.mapWalks[i].iterFn)
		visitObj(re.mapWalks[i].next)
	}
	visitObj(re.powFn)
	visitObj(re.atan2Fn)
	visitObj(re.hypotFn)
	visitObj(re.randomFn)
	for _, o := range re.leafFns {
		visitObj(o)
	}
	for _, o := range re.callerAccessors {
		visitObj(o)
	}
	visitObj(re.strReplaceAllFn)
	visitObj(re.strSearchFn)
	visitObj(re.arrJoinFn)
	for _, sp := range re.regexpSpares {
		visitObj(sp.obj)
	}
	for _, e := range re.names {
		visitObj(e.proto)
	}
	// The built-ins' properties as the realm made them, which a script may
	// have replaced since: what is there now is told from them by its bits,
	// which another function's are where one lies where a dead one did.
	for _, l := range [...][]builtinProp{
		re.regexpFlagProps, re.regexpExecProps, re.regexpReplaceProps, re.regexpSplitProps, re.regexpSpeciesProps,
		re.regexpTestProps, re.regexpSymSplitProps, re.regexpSymMatchProps, re.regexpSymSearchProps,
	} {
		for i := range l {
			v.VisitAtom(uint32(l[i].p.key))
			v.VisitValue(l[i].p.value.HeapValue())
			visitObj(l[i].getter)
			visitObj(l[i].setter)
		}
	}
	visitStrRef(v, re.legacyRegExp.input)
	visitStrRef(v, re.legacyRegExp.subject)
	// Trace intrinsics.
	p := &re.proto
	visitObj(p.object)
	visitObj(p.function)
	visitObj(p.array)
	visitObj(p.str)
	visitObj(p.number)
	visitObj(p.boolean)
	visitObj(p.symbol)
	visitObj(p.bigint)
	visitObj(p.err)
	visitObj(p.date)
	visitObj(p.regexp)
	visitObj(p.mapProto)
	visitObj(p.setProto)
	visitObj(p.promise)
	visitObj(p.generator)
	visitObj(p.asyncGenerator)
	visitObj(p.iterator)
	visitObj(p.asyncIterator)
	visitObj(p.arrayIter)
	visitObj(p.stringIter)
	visitObj(p.mapIter)
	visitObj(p.setIter)
	visitObj(p.regexpStringIter)
	visitObj(p.regexpCtor)
	visitObj(p.arrayCtor)
	visitObj(p.arraySpecies)
	for _, o := range p.nativeErrors {
		visitObj(o)
	}
	for _, o := range p.errorCtors {
		visitObj(o)
	}
	visitObj(p.sharedArrayBuffer)
	visitObj(p.callSite)
	visitObj(p.hostIter)
	if v.PassesSeen() {
		re.realmRootsNew.visit(v) // and no module, whose record a minor collection does not free
	} else {
		for o := range re.finalizing {
			visitObj(o)
		}
		re.traceTemplateObjects(v)
		for _, m := range re.modules {
			if m != nil && m.recordID != 0 {
				v.VisitRecord(heap.RecordModule, m.recordID)
			}
		}
	}
	for _, sh := range re.argsLayouts {
		if sh != nil && sh.recordID != 0 {
			v.VisitRecord(heap.RecordShape, sh.recordID)
		}
	}
	if re.matchLayout != nil && re.matchLayout.recordID != 0 {
		v.VisitRecord(heap.RecordShape, re.matchLayout.recordID)
	}
	if re.iterResultShape != nil && re.iterResultShape.recordID != 0 {
		v.VisitRecord(heap.RecordShape, re.iterResultShape.recordID)
	}
	if re.regexpInitShape != nil && re.regexpInitShape.recordID != 0 {
		v.VisitRecord(heap.RecordShape, re.regexpInitShape.recordID)
	}
	if re.regexpProtoShape != nil && re.regexpProtoShape.recordID != 0 {
		v.VisitRecord(heap.RecordShape, re.regexpProtoShape.recordID)
	}
	if re.regexpExecDead != nil && traceRegexpExecLeafHook != nil {
		traceRegexpExecLeafHook(re.regexpExecDead, v)
	}
	re.traceJIT(rec.rt, v)
	if asksShared(v) {
		re.askSharedRealm()
	}
}

func (rec *realmRecord) SweepRecordWeak(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	re := rec.re
	if re == nil || re.recordDead {
		return
	}
	deadObj := func(o Object) bool {
		return o != 0 && o != absentHolder && !isLive(heap.Ref(o))
	}
	deadShape := func(sh *shape) bool {
		return isMajor && sh != nil && (sh.recordDead || (sh.recordID != 0 && !isRecordLive(heap.RecordShape, sh.recordID)))
	}
	if isMajor {
		for k, ts := range re.templateCache {
			if ts == nil || goneFn(ts.fn, &ts.dead) {
				delete(re.templateCache, k)
			}
		}
		if re.jsonHints != nil {
			for i, sh := range re.jsonHints {
				if deadShape(sh) {
					re.jsonHints[i] = nil
				}
			}
		}
	}
	for i := range re.primProps {
		if deadShape(re.primProps[i].shape) || deadObj(re.primProps[i].proto) {
			re.primProps[i] = primEntry{}
		}
	}
	if re.shared != nil {
		for i := range re.shared {
			e := &re.shared[i]
			if deadShape(e.shape) || deadShape(e.s1) || deadShape(e.s2) || deadObj(e.p1) || deadObj(e.p2) {
				*e = sharedEntry{}
			}
		}
	}
	if re.deep != nil {
		for i := range re.deep {
			e := &re.deep[i]
			if deadShape(e.from) || deadShape(e.next) {
				*e = deepAdd{}
				continue
			}
			for j := int32(0); j < e.n && j < deepAddDepth; j++ {
				if deadObj(e.up[j]) || deadShape(e.shapes[j]) {
					*e = deepAdd{}
					break
				}
			}
		}
	}
	if re.has != nil && re.has != &hasNone {
		for i := range re.has {
			e := &re.has[i]
			if deadShape(e.shape) || deadObj(e.proto) || (e.key != 0 && !isLive(heap.Ref(e.key))) {
				*e = hasEntry{}
			}
		}
	}
	if re.regexpExecDead != nil && sweepRegexpExecLeafHook != nil {
		sweepRegexpExecLeafHook(re.regexpExecDead, isLive)
	}
}

func (rec *realmRecord) KillRecord() {
	id := rec.id
	if re := rec.re; re != nil {
		rec.rt.heap.RecordFreed(realmBytes)
		re.recordDead = true
		re.recordID = 0
		rec.re = nil
	}
	if rec.rt != nil && int(id) < len(rec.rt.realmTable) {
		rec.rt.realmTable[id] = nil
	}
}

type moduleRecord struct {
	rt *Runtime
	id uint32
	m  *Module
}

// GoSides implements heap.GoSided.
func (rec *moduleRecord) GoSides(add func(unsafe.Pointer, uintptr)) {
	add(unsafe.Pointer(rec.m), unsafe.Sizeof(*rec.m))
}

func (rec *moduleRecord) TraceRecord(v *heap.Visitor) {
	m := rec.m
	if m == nil || m.recordDead {
		return
	}
	if m.env != 0 {
		v.VisitRef(heap.Ref(m.env))
	}
	for _, a := range m.hostLocals {
		v.VisitAtom(uint32(a))
	}
	if m.ns != 0 {
		v.VisitRef(heap.Ref(m.ns))
	}
	if m.deferredNS != 0 {
		v.VisitRef(heap.Ref(m.deferredNS))
	}
	visitThrown(v, m.err)
	if m.topLevel != nil {
		if m.topLevel.promise != 0 {
			v.VisitRef(heap.Ref(m.topLevel.promise))
		}
		v.VisitValue(m.topLevel.resolve.HeapValue())
		v.VisitValue(m.topLevel.reject.HeapValue())
	}
	for _, p := range m.asyncParents {
		if p != nil && p.recordID != 0 {
			v.VisitRecord(heap.RecordModule, p.recordID)
		}
	}
	if m.cycleRoot != nil && m.cycleRoot.recordID != 0 {
		v.VisitRecord(heap.RecordModule, m.cycleRoot.recordID)
	}
}

func (rec *moduleRecord) SweepRecordWeak(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
}

func (rec *moduleRecord) KillRecord() {
	id := rec.id
	if m := rec.m; m != nil {
		m.recordDead = true
		m.recordID = 0
		rec.m = nil
	}
	if rec.rt != nil && int(id) < len(rec.rt.moduleTable) {
		rec.rt.moduleTable[id] = nil
	}
}

// codeRecord wraps a regCode in the heap's RecordCode table without changing
// unsafe.Sizeof(regCode{}).
type codeRecord struct {
	rt         *Runtime
	w          weak.Pointer[regCode]
	recordID   uint32
	recordDead bool
}

func (c *codeRecord) TraceRecord(v *heap.Visitor) {}

func (c *codeRecord) SweepRecordWeak(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
}

func (c *codeRecord) KillRecord() {
	if c == nil {
		return
	}
	id := c.recordID
	c.recordDead = true
	c.recordID = 0
	if c.rt != nil {
		c.rt.heap.RecordFreed(codeBytes)
	}
	if c.rt != nil && int(id) < len(c.rt.codeTable) && c.rt.codeTable[id] == c {
		c.rt.codeTable[id] = nil
	}
}

func traceClosure(cl *closure, v *heap.Visitor) {
	if cl == nil {
		return
	}
	if cl.realm != nil && cl.realm.recordID != 0 {
		v.VisitRecord(heap.RecordRealm, cl.realm.recordID)
	}
	if cl.closureCode != nil {
		traceTemplateOf(cl.closureCode, v)
	}
	for _, u := range cl.upvalues { // typed code's
		if u != 0 {
			v.VisitRef(heap.Ref(u))
		}
	}
}

// traceTemplateOf visits the template cc for one of the functions made of it.
// Its record traces what it names, once for all of them; or, in a minor
// collection, has nothing young unless it is touched, and then is looked at
// itself. A verifier's walk goes by records only where it says so (VisitRecord).
func traceTemplateOf(cc *closureCode, v *heap.Visitor) {
	if cc.recordID != 0 {
		if v.VisitRecord(heap.RecordTemplate, cc.recordID); !v.IsVerifying() || v.Skips(heap.RecordTemplate, cc.recordID) {
			return
		}
	}
	if cc.env != 0 {
		v.VisitRef(heap.Ref(cc.env))
	}
	for _, a := range cc.names {
		v.VisitAtom(uint32(a))
	}
	for _, c := range cc.consts {
		if tid := c.templateID(); tid != 0 {
			v.VisitRecord(heap.RecordTemplate, tid)
		} else {
			v.VisitValue(c.HeapValue())
		}
	}
}

// visitedWhole names the records and the payloads that traceHeapRoots has each
// minor collection look at whether or not a barrier told of them: code writes
// into them for as long as they are there. Each is written once more, or
// touched, as it leaves (popRealm, regGenRun, settleAwaitState).
func (r *Runtime) visitedWhole(record func(heap.RecordTable, uint32), payload func(heap.Payload)) {
	for _, re := range append([]*Realm{r.Realm, r.mainRealm}, r.realmStack...) {
		if re != nil && re.recordID != 0 {
			record(heap.RecordRealm, re.recordID)
		}
	}
	for _, h := range r.hostHeld {
		payload(h.Payload)
	}
	for i := range r.held {
		if p, ok := r.held[i].refs.(heldPayload); ok {
			payload(p.Payload)
		}
	}
	for j := r.jobNow; j != nil; j = j.next {
		if j.gen != nil {
			payload(j.gen)
		}
	}
	if r.forInLast != nil {
		payload(r.forInLast)
		if sp := r.forInLast.spare; sp != nil {
			payload(sp)
		}
	}
	if r.ofLast != nil {
		payload(r.ofLast)
	}
	if r.genLast != nil {
		payload(r.genLast)
	}
	if r.usingFree != nil {
		payload(r.usingFree)
	}
}

// seenCount is how many entries of a list, from its first, the last collection
// visited. What they name is old since then: whatever gives a color, a minor
// collection, with a mark open or without, or the marking a major one ends with,
// leaves nothing young that it was given, and a step of a mark is none that counts
// here. So a minor collection passes over them, whose work would else grow with all
// that the list has: a script that queues jobs without end had each of its minor
// collections look at every one of them, and one that has many wait for a promise,
// which is told of with each. Who takes entries from the front, empties the list or
// writes one again says so here. A heap that checks what is remembered looks at what
// was passed over.
type seenCount uint32

// from is where v begins with a list of have entries, all of which the
// collections after this one have seen, if v is one's.
func (s *seenCount) from(v *heap.Visitor, have int) int {
	seen := int(*s)
	if v.Sweeps() {
		*s = seenCount(have)
	}
	switch {
	case v.PassesAll():
		return have
	case v.PassesSeen():
		return seen
	}
	return 0
}

// gone is that the first n entries were taken from the list.
func (s *seenCount) gone(n int) { *s -= min(*s, seenCount(n)) }

// wrote is that the entry i was written again.
func (s *seenCount) wrote(i int) { *s = min(*s, seenCount(i)) }

// writtenAt is which entries of an owner's many were given a reference since the
// last collection, where they are written in no order, or nil for any of them.
type writtenAt []uint32

// writtenLeast is how many entries an owner has for which that is noted.
const writtenLeast = 64

// note is that the entry i, of have, was given a reference.
func (w *writtenAt) note(i uint32, have int) {
	if len(*w) >= have {
		*w = nil // as many as looking at all
	} else if *w != nil {
		*w = append(*w, i)
	}
}

// from is which entries v has to be given, if not all, of have, all of which the
// collections after this one have seen, if v is one's. A few are looked at whole.
func (w *writtenAt) from(v *heap.Visitor, have int) (at []uint32, some bool) {
	at = *w
	if v.Sweeps() {
		if *w = nil; have >= writtenLeast {
			*w = make([]uint32, 0, 8)
		}
	}
	if v.PassesAll() {
		return nil, true
	}
	return at, at != nil && v.PassesSeen()
}

// newRoots is what was added to a table of roots since the last collection, for a
// table that is no list with its newest last: all that a minor collection needs of
// it. sweepWeakCollections empties it, after a collection of either kind.
type newRoots []heap.Ref

func (n *newRoots) add(ref heap.Ref) { *n = append(*n, ref) }

func (n *newRoots) forget() {
	if cap(*n) > 1024 {
		*n = nil
	}
	*n = (*n)[:0]
}

func (n newRoots) visit(v *heap.Visitor) {
	for _, ref := range n {
		v.VisitRef(ref)
	}
}

// traceHeapRoots visits all strong VM roots on every heap collection.
func (r *Runtime) traceHeapRoots(v *heap.Visitor) {
	if r == nil {
		return
	}
	if r.bigFree != nil {
		r.bigFree.clear()
	}
	if r.shapes != nil {
		r.shapes.flushPendingShapes()
	}
	if r.frameDepth != 0 {
		// The frames that calls of Go from native code put off, which a read
		// of one makes: before all that is walked here, as it writes some of
		// it (thisCells).
		r.frameAt(0)
	}
	if r.Realm != nil {
		if r.Realm.recordID != 0 {
			v.VisitRecord(heap.RecordRealm, r.Realm.recordID)
		}
		// Always trace the active realm's objects during minor GC as well
		// (since RecordTable only traces records touched since last GC).
		(&realmRecord{rt: r, re: r.Realm}).TraceRecord(v)
	}
	if r.mainRealm != nil && r.mainRealm != r.Realm {
		if r.mainRealm.recordID != 0 {
			v.VisitRecord(heap.RecordRealm, r.mainRealm.recordID)
		}
		(&realmRecord{rt: r, re: r.mainRealm}).TraceRecord(v)
	}
	for _, re := range r.realmStack {
		if re != nil && re != r.Realm && re != r.mainRealm {
			if re.recordID != 0 {
				v.VisitRecord(heap.RecordRealm, re.recordID)
			}
			(&realmRecord{rt: r, re: re}).TraceRecord(v)
		}
	}
	if r.shapes != nil {
		if asksShared(v) {
			r.shapes.askSharedTree()
		}
		for _, sh := range r.shapes.roots {
			if sh != nil && sh.recordID != 0 {
				v.VisitRecord(heap.RecordShape, sh.recordID)
			}
		}
		if r.shapes.poly != nil && r.shapes.poly.recordID != 0 {
			v.VisitRecord(heap.RecordShape, r.shapes.poly.recordID)
		}
	}
	// Well-known and registered symbols.
	wk := &r.wellKnown
	for _, sym := range [...]Symbol{
		wk.iterator, wk.asyncIterator, wk.hasInstance, wk.toPrimitive,
		wk.toStringTag, wk.species, wk.isConcatSpreadable, wk.unscopables,
		wk.match, wk.matchAll, wk.replace, wk.search, wk.split,
		wk.dispose, wk.asyncDispose,
	} {
		if sym != 0 {
			v.VisitRef(heap.Ref(sym))
		}
	}
	if v.PassesSeen() {
		r.rootsNew.visit(v)
		if r.atoms != nil {
			for _, sym := range r.atoms.symbolsNew {
				v.VisitPassing(sym)
			}
		}
	} else {
		for _, sym := range r.symbolRegistry {
			v.VisitRef(heap.Ref(sym))
		}
		for _, o := range r.waitAsyncPromises {
			v.VisitRef(heap.Ref(o))
		}
		if r.atoms != nil && !v.IsMajor() {
			for sym := range r.atoms.bySymbol {
				v.VisitPassing(heap.Ref(sym))
			}
		}
	}
	v.VisitAtom(uint32(r.stackSlot))
	v.VisitAtom(uint32(r.hasInstanceAtom))
	v.VisitAtom(uint32(r.disposeAtom))
	for _, a := range r.regexpFlagAtoms {
		v.VisitAtom(uint32(a))
	}
	traceRegExp := func(re *regexp.Regexp) {
		if re == nil {
			return
		}
		if annex, ok := re.Annex().(*regexpAnnex); ok && annex != nil && annex.r == r {
			v.VisitTracedRef(annex.source)
			if annex.groups != nil {
				annex.groups.trace(v)
			}
		}
	}
	if v.IsMajor() || v.IsVerifying() {
		// A minor collection has each source that is young from the traced
		// references made since the last, and frees neither atom nor layout.
		for _, re := range r.regexpCache {
			traceRegExp(re)
		}
		for i := range r.regexpLits {
			traceRegExp(r.regexpLits[i].re)
		}
	}
	if v.IsMajor() || v.IsVerifying() || v.Notes() {
		for _, g := range r.groupsMade {
			g.trace(v)
		}
	}
	// Cached runtime strings.
	if r.comma != 0 {
		v.VisitRef(heap.Ref(r.comma))
	}
	for _, s := range r.wordStrings {
		if s != 0 {
			v.VisitRef(heap.Ref(s))
		}
	}
	for _, s := range r.typeofStrs {
		if s != 0 {
			v.VisitRef(heap.Ref(s))
		}
	}
	if r.intStrings != nil {
		for _, s := range r.intStrings {
			if s != 0 {
				v.VisitRef(heap.Ref(s))
			}
		}
	}
	visitObjRef(v, r.absentObj)
	if r.charStrings != nil {
		for _, s := range r.charStrings {
			if s != 0 {
				v.VisitRef(heap.Ref(s))
			}
		}
	}
	if r.latin1Strings != nil {
		for _, s := range r.latin1Strings {
			if s != 0 {
				v.VisitRef(heap.Ref(s))
			}
		}
	}
	switch {
	case v.IsMajor():
		// Swept: a major collection lets go of the strings nothing else has.
	case v.IsVerifying():
		for _, s := range r.keyStrings {
			if s != 0 {
				v.VisitRef(heap.Ref(s))
			}
		}
	default:
		for _, a := range r.keyStringsNew {
			v.VisitPassing(heap.Ref(r.keyStrings[a]))
		}
	}
	for _, e := range r.numberStrings {
		if e.text != 0 {
			v.VisitRef(heap.Ref(e.text))
		}
	}
	if !v.IsMajor() {
		for _, ka := range r.keyAtoms {
			if ka.s != 0 {
				v.VisitPassing(heap.Ref(ka.s))
			}
		}
	}
	// Runtime queues, buffers, and transient state.
	for _, val := range r.keptAlive[r.keptSeen.from(v, len(r.keptAlive)):] {
		v.VisitValue(val.HeapValue())
	}
	r.traceHeld(v)
	r.traceUnboundThis(v)
	for _, o := range r.maybeUnhandled[r.unhandledSeen.from(v, len(r.maybeUnhandled)):] {
		v.VisitRef(heap.Ref(o))
	}
	for _, j := range r.microtasks[max(r.jobHead, r.jobsSeen.from(v, len(r.microtasks))):] {
		j.trace(v)
	}
	for j := r.jobNow; j != nil; j = j.next {
		if j.trace(v); j.gen != nil {
			j.gen.TracePayload(v) // which its run writes into
		}
	}
	v.VisitValue(r.asyncCtx.HeapValue())
	for _, o := range r.joining {
		if o != 0 {
			v.VisitRef(heap.Ref(o))
		}
	}
	for _, val := range r.argStack {
		v.VisitValue(val.HeapValue())
	}
	for _, val := range r.splitBuf {
		v.VisitValue(val.HeapValue())
	}
	for _, val := range r.tailArgs {
		v.VisitValue(val.HeapValue())
	}
	if r.caught != nil {
		v.VisitValue(r.caught.Value.HeapValue())
	}
	v.VisitValue(r.pendingTail.callee.HeapValue())
	v.VisitValue(r.pendingTail.this.HeapValue())
	for _, a := range r.pendingTail.args {
		v.VisitValue(a.HeapValue())
	}
	for _, tc := range r.thisCells {
		v.VisitValue(tc.value.HeapValue())
	}
	for _, re := range r.regExtras {
		for _, val := range re.vals {
			v.VisitValue(val.HeapValue())
		}
	}
	// Cached cursors, scopes, string memos, and literal samples.
	if fo := r.forInLast; fo != nil {
		visitObjRef(v, fo.obj)
		fo.TracePayload(v)
		if sp := fo.spare; sp != nil {
			visitObjRef(v, sp.obj)
			sp.TracePayload(v)
		}
	}
	if r.ofLast != nil {
		visitObjRef(v, r.ofLast.obj)
		r.ofLast.TracePayload(v)
	}
	if r.genLast != nil {
		visitObjRef(v, r.genLast.obj)
		r.genLast.TracePayload(v)
	}
	if r.usingFree != nil {
		r.usingFree.TracePayload(v)
	}
	if r.dictKeys.shape != nil && r.dictKeys.shape.recordID != 0 {
		v.VisitRecord(heap.RecordShape, r.dictKeys.shape.recordID)
	}
	if r.dictKeys.keys != nil {
		for _, k := range r.dictKeys.keys.keys {
			v.VisitValue(k.HeapValue())
		}
		for _, a := range r.dictKeys.keys.atoms {
			v.VisitAtom(uint32(a))
		}
	}
	if r.dictKeys.rec != nil && r.dictKeys.rec.owner != heap.RefNull {
		v.VisitRef(r.dictKeys.rec.owner)
	}
	if r.caseMemo != nil {
		for i := range r.caseMemo.sets {
			for j := range r.caseMemo.sets[i] {
				visitStrRef(v, r.caseMemo.sets[i][j])
			}
		}
	}
	if r.concats != nil {
		for i := range r.concats.strs {
			for j := range r.concats.strs[i] {
				visitStrRef(v, r.concats.strs[i][j])
			}
		}
		for i := range r.concats.recent {
			visitStrRef(v, r.concats.recent[i].a)
			visitStrRef(v, r.concats.recent[i].b)
			visitStrRef(v, r.concats.recent[i].s)
		}
		for i := range r.concats.repeats {
			visitStrRef(v, r.concats.repeats[i])
		}
	}
	if r.concatMemo != nil {
		for i := range r.concatMemo.slots {
			visitStrRef(v, r.concatMemo.slots[i])
		}
		visitStrRef(v, r.concatMemo.recent.s)
		for i := range r.concatMemo.recent.refs {
			visitStrRef(v, r.concatMemo.recent.refs[i])
		}
	}
	for _, s := range r.arraySamples {
		visitObjRef(v, s.sample)
	}
	for _, s := range r.siteSamples {
		visitObjRef(v, s.o)
		for _, o := range s.pool {
			visitObjRef(v, o)
		}
	}
	v.VisitValue(r.treeSig.value.HeapValue())
	if r.modfetch != nil {
		for _, gf := range r.modfetch.fetches {
			if gf != nil {
				gf.traceHeld(v)
			}
		}
	}
	// Active call frames.
	for i := 0; i < r.frameDepth; i++ {
		f := r.frameAt(i)
		traceClosure(f.cl, v)
		this, newTarget := f.wrote()
		if this {
			v.VisitValue(f.this.HeapValue())
		}
		if newTarget {
			v.VisitValue(f.newTarget.HeapValue())
		}
		if f.callee != 0 {
			v.VisitRef(heap.Ref(f.callee))
		}
		for _, a := range f.args {
			v.VisitValue(a.HeapValue())
		}
		for _, u := range f.openUpvalues {
			if u != 0 {
				v.VisitRef(heap.Ref(u))
			}
		}
		if f.cl == nil {
			continue
		}
		for _, w := range f.withScopes {
			if w != 0 {
				v.VisitRef(heap.Ref(w))
			}
		}
		if f.evalVars != 0 {
			v.VisitRef(heap.Ref(f.evalVars))
		}
		if t := f.thisRef; t != nil {
			v.VisitValue(t.value.HeapValue())
			if t.arrows && !t.init && !t.listed && v.Sweeps() {
				r.listUnboundThis(t)
			}
		}
	}
	r.traceJITRoots(v)
}

//go:noinline
func (t *shapeTree) flushPendingShapes() {
	if t == nil || len(t.pendingShapes) == 0 {
		return
	}
	pending := t.pendingShapes
	t.pendingShapes = t.pendingShapes[:0]
	for i, p := range pending {
		pending[i] = pendingRoot{}
		t.registerShapeOne(p.root)
		if r := t.rt; r != nil && r.heap != nil && r.heap.MarkOpen() {
			r.cacheListed(p.site) // which names the root from here on
		}
	}
}

// pendingRoot is a site's root that has no number yet (siteRoot), and the site.
type pendingRoot struct {
	root *shape
	site *propCache
}

//go:noinline
func (t *shapeTree) registerShape(s *shape) {
	if t == nil {
		return
	}
	if len(t.pendingShapes) > 0 {
		t.flushPendingShapes()
	}
	t.registerShapeOne(s)
}

// registerNewShape is registerShape of a layout just made, which no other
// goroutine has yet: its number need not be stored atomically, which waits for
// all the stores before it, most of them of the new layout, to be done.
func (t *shapeTree) registerNewShape(s *shape) {
	if s.recordID == 0 && s.tree == t && (s.parent == nil || s.parent.recordID != 0 || s.parent.tree != t) && len(t.pendingShapes) == 0 {
		if r := t.rt; r != nil && r.heap != nil && !r.heapClosed {
			s.recordID = r.shapeNumbered(s, (*shapeRecord)(s))
			return
		}
	}
	t.registerShape(s)
}

func (t *shapeTree) registerShapeOne(s *shape) {
	if t == nil || t.rt == nil || s == nil || s.recordID != 0 {
		return
	}
	if s.parent != nil && s.parent.recordID == 0 && s.parent.tree == t {
		t.registerShapeOne(s.parent)
	}
	r := t.rt
	if r.heap == nil || r.heapClosed {
		return
	}
	if s.tree == t {
		r.shapeRegistered(s, (*shapeRecord)(s))
	} else {
		r.shapeRegistered(s, &looseShapeRecord{r, s})
	}
}

// registerShapeDirect registers a standalone shape (such as a loose shape with
// s.tree == nil) in r's RecordShape table.
//
//go:noinline
func (r *Runtime) registerShapeDirect(s *shape) {
	if r == nil || r.heap == nil || r.heapClosed || s == nil || s.recordID != 0 {
		return
	}
	r.shapeRegistered(s, &looseShapeRecord{r, s})
}

// shapeRegistered gives s its number in the table of shapes, as rec. A root
// that has waited for it may be kept by its prototype's own layout -- a
// literal's, by its program's sites (programSites); a loose one, among the
// roots -- which names it to the collector from here on: that one is told
// of. No other holder is given a layout without a number.
func (r *Runtime) shapeRegistered(s *shape, rec heap.Record) {
	atomic.StoreUint32(&s.recordID, r.shapeNumbered(s, rec))
	s.recordDead = false
	if s.parent == nil && !s.unique && s.proto != 0 {
		if ps := r.objShape(s.proto); ps != nil && ps.unique {
			r.keyTold(ps)
		}
	}
}

// shapeNumbered is the number s has in the table of shapes from here on.
func (r *Runtime) shapeNumbered(s *shape, rec heap.Record) uint32 {
	id := r.heap.RegisterRecord(heap.RecordShape, rec)
	if int(id) >= len(r.shapeTable) {
		grown := make([]*shape, max(int(id)+1, len(r.shapeTable)*2, realmShapes))
		copy(grown, r.shapeTable)
		r.shapeTable = grown
		r.jitShapeTableGrew()
	}
	r.shapeTable[id] = s
	if t := s.tree; t != nil && !s.unique {
		t.count++
		t.stats.Made++
		t.stats.High = max(t.stats.High, t.count)
	}
	r.heap.RecordGrew(shapeBytes)
	return id
}

// ensureShapeRecord returns s's RecordShape ID, registering s lazily if it was
// created on an inline hot path or without a shapeTree.
func (r *Runtime) ensureShapeRecord(s *shape) uint32 {
	if s == nil || s == noShape || s == dictShape {
		return 0
	}
	if s.recordID == 0 {
		if s.recordDead && r.atoms.keepDead {
			// Its prototype and its transitions went with its record: a
			// stressed heap says which cache kept it.
			panic("vm: an object is given a layout whose record is dead")
		}
		if s.tree != nil {
			s.tree.registerShape(s)
		} else {
			r.registerShapeDirect(s)
		}
	}
	return s.recordID
}

// shapeByID is the layout of the number id, or nil: the numbers 0 and
// heap.NoLayout are given to none.
func (r *Runtime) shapeByID(id uint32) *shape {
	if t := r.shapeTable; uint(id) < uint(len(t)) {
		return t[id]
	}
	return nil
}

//go:noinline
func (r *Runtime) registerTemplateClosure(cl *closure) uint32 {
	if r == nil || r.heap == nil || r.heapClosed || cl == nil || cl.closureCode == nil {
		return 0
	}
	cc := cl.closureCode
	if cc.recordID != 0 {
		if int(cc.recordID) < len(r.templateTable) && r.templateTable[cc.recordID] == nil {
			r.templateTable[cc.recordID] = cl
		}
		return cc.recordID
	}
	r.checkRevived(cc)
	if cc.recordDead {
		// What they name died with it. What the JIT learned went with its code.
		cc.forgetCaches()
		// Native code fills the initializer's cache again, so minor collections
		// are to look at it. The collection that found the template dead took it
		// off the list (cachesForget).
		if cc.ctorInit != nil {
			r.young.inits = append(r.young.inits, cc)
		}
	}
	rec := &templateRecord{rt: r, cl: cl, cc: cc}
	id := r.heap.RegisterRecord(heap.RecordTemplate, rec)
	rec.id = id
	cc.recordID = id
	cc.recordRT = r
	cc.recordDead = false
	if int(id) >= len(r.templateTable) {
		grown := make([]*closure, max(int(id)+1, len(r.templateTable)*2))
		copy(grown, r.templateTable)
		r.templateTable = grown
	}
	r.templateTable[id] = cl
	r.templateGrew(cc, templateBytes)
	rec.treeKept()
	return id
}

// What the heap counts for a record of each kind, its slot and the entry in
// the runtime's table included.
const (
	recordBytes   = 24 + 8
	shapeBytes    = uint64(unsafe.Sizeof(shape{})) + recordBytes
	templateBytes = int(unsafe.Sizeof(closure{})+unsafe.Sizeof(closureCode{})+unsafe.Sizeof(templateRecord{})) + recordBytes
	codeBytes     = uint64(unsafe.Sizeof(codeRecord{})) + recordBytes
)

// templateGrew counts n more bytes of cc's tables as what the engine heap
// keeps, since only its major collections free a template: a host that runs a
// small script again and again makes one a run, whose tables are most of
// what the run allocates (TestDeadTemplatesAreCollected).
//
//go:noinline
func (r *Runtime) templateGrew(cc *closureCode, n int) {
	if cc.recordID == 0 || r.heap == nil || r.heapClosed {
		return
	}
	if rec, ok := r.heap.GetRecord(heap.RecordTemplate, cc.recordID).(*templateRecord); ok {
		n = min(n, math.MaxInt32-int(rec.bytes))
		rec.bytes += uint32(n)
		r.heap.RecordGrew(uint64(n))
	}
}

// templateCompiled counts cl's function's code c, just compiled, in place of
// its syntax tree.
func (r *Runtime) templateCompiled(cl *closure, c *regCode) {
	r.templateGrew(cl.closureCode, codeSize(cl.fn, c.rc))
	if cl.recordID == 0 || r.heap == nil || r.heapClosed {
		return
	}
	if rec, ok := r.heap.GetRecord(heap.RecordTemplate, cl.recordID).(*templateRecord); ok && rec.tree != 0 {
		rec.treeGone()
	}
}

// checkRevived panics, in a stressed heap, where the template cc is given a
// record again after a collection found it dead.
func (r *Runtime) checkRevived(cc *closureCode) {
	if cc.recordDead && r.atoms.keepDead {
		panic("vm: a function is made of a template a collection found dead")
	}
}

// templateClosureByID looks up a *closure template by its RecordTemplate ID.
func (r *Runtime) templateClosureByID(id uint32) *closure {
	if int(id) >= len(r.templateTable) {
		return nil
	}
	return r.templateTable[id]
}

//go:noinline
func (r *Runtime) attachCodeRecord(cc *closureCode, rc *regCode) uint32 {
	if r == nil || r.heap == nil || r.heapClosed || cc == nil || rc == nil {
		return 0
	}
	if cc.codeRecordID != 0 {
		return cc.codeRecordID
	}
	rec := &codeRecord{rt: r, w: weak.Make(rc)}
	id := r.heap.RegisterRecord(heap.RecordCode, rec)
	rec.recordID = id
	cc.codeRecordID = id
	if cc.recordID != 0 {
		r.heap.TouchRecord(heap.RecordTemplate, cc.recordID)
	}
	if int(id) >= len(r.codeTable) {
		grown := make([]*codeRecord, max(int(id)+1, len(r.codeTable)*2))
		copy(grown, r.codeTable)
		r.codeTable = grown
	}
	r.codeTable[id] = rec
	r.heap.RecordGrew(codeBytes)
	return id
}

// realmBytes is what a realm takes itself, without its objects' payloads and
// its layouts, which are counted for themselves.
const realmBytes = uint64(unsafe.Sizeof(Realm{})) + realmNames*uint64(unsafe.Sizeof(namedIntrinsic{}))

//go:noinline
func (r *Runtime) registerRealmRecord(re *Realm) uint32 {
	if r == nil || r.heap == nil || r.heapClosed || re == nil {
		return 0
	}
	if re.recordID != 0 {
		return re.recordID
	}
	rec := &realmRecord{rt: r, re: re}
	id := r.heap.RegisterRecord(heap.RecordRealm, rec)
	rec.id = id
	re.recordID = id
	re.recordDead = false
	if int(id) >= len(r.realmTable) {
		grown := make([]*Realm, max(int(id)+1, len(r.realmTable)*2))
		copy(grown, r.realmTable)
		r.realmTable = grown
	}
	r.realmTable[id] = re
	r.heap.RecordGrew(realmBytes)
	return id
}

// touchModule marks m's RecordModule dirty for the next minor GC after a Go
// field of m receives a new heap reference (m.ns, m.deferredNS, m.topLevel).
func (r *Runtime) touchModule(m *Module) {
	if r != nil && r.heap != nil && m != nil && m.recordID != 0 {
		r.heap.TouchRecord(heap.RecordModule, m.recordID)
	}
}

// touchRealm marks re's RecordRealm dirty for the next minor GC so any young
// references written into re while it was active are traced after switching
// back to another realm (TestHeapRealmSwitch).
func (r *Runtime) touchRealm(re *Realm) {
	if r != nil && r.heap != nil && re != nil && re.recordID != 0 {
		r.heap.TouchRecord(heap.RecordRealm, re.recordID)
	}
}

//go:noinline
func (r *Runtime) registerModuleRecord(m *Module) uint32 {
	if r == nil || r.heap == nil || r.heapClosed || m == nil {
		return 0
	}
	if m.recordID != 0 {
		return m.recordID
	}
	rec := &moduleRecord{rt: r, m: m}
	id := r.heap.RegisterRecord(heap.RecordModule, rec)
	rec.id = id
	m.recordID = id
	m.recordRT = r
	m.recordDead = false
	if int(id) >= len(r.moduleTable) {
		grown := make([]*Module, max(int(id)+1, len(r.moduleTable)*2))
		copy(grown, r.moduleTable)
		r.moduleTable = grown
	}
	r.moduleTable[id] = m
	return id
}

// listUnboundThis has the next collection visit what t is bound to: an arrow
// made before super() keeps t, and super() binds it without a word to the
// arrow's owner, so that a minor collection would not look at an arrow it has
// promoted.
//
// A binding is listed as an arrow takes it, by each collection that finds it
// in a frame, unbound (traceHeapRoots), and by a super() that binds one
// that is not (superBind). So the list holds what is new and what the frames
// hold, not every binding that was never bound. Native code binds only the
// this of its constructor's own frame (nativeSuper), which was there at the
// last collection or is newer than it: it need tell nobody.
//
//go:noinline
func (r *Runtime) listUnboundThis(t *thisBinding) {
	t.listed = true
	r.unboundThis = append(r.unboundThis, weak.Make(t))
}

// traceUnboundThis visits the listed bindings and empties the list: what they
// are bound to is promoted by this collection, or is old, of which a mark that is
// open is told by the visit alone (Visitor.VisitRef's noteRoot). It comes before the
// frames in traceHeapRoots, which list again what they hold unbound: after them it
// would lose those.
func (r *Runtime) traceUnboundThis(v *heap.Visitor) {
	for _, p := range r.unboundThis {
		if t := p.Value(); t != nil {
			v.VisitValue(t.value.HeapValue())
			t.listed = t.listed && !v.Sweeps()
		}
	}
	if v.Sweeps() {
		clear(r.unboundThis)
		r.unboundThis = r.unboundThis[:0]
	}
}

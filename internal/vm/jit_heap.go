//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"sync"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Engine-heap GC root tracing and weak sweeping for JIT structures
// (docs/engine-heap-design.md, "Maps of native frames", "Background
// compiles", "Compiled code").

// jitRememberObj and jitElemBarrier are non-collecting StickyImmix barrier
// trampolines jumped to by JIT-compiled code (jit_heap_{amd64,arm64}.s).
func jitRememberObj()
func jitRememberObjAddr() uintptr
func jitElemBarrier()
func jitElemBarrierAddr() uintptr

//go:nocheckptr
func jitRememberObjGo(ctx *abi.Context, owner uint64) {
	r := (*Runtime)(ctx.Host)
	r.heap.RememberOwner(heap.Ref(owner))
}

//go:nocheckptr
func jitElemBarrierGo(ctx *abi.Context, store, idx uint64) {
	r := (*Runtime)(ctx.Host)
	r.heap.ElementBarrierRef(heap.Ref(store), uint32(idx))
}

// traceJIT visits engine-heap values held in s's JIT global cells.
func (s *shape) traceJIT(v *heap.Visitor) {
	if s == nil || s.side == nil || s.side.globals == nil {
		return
	}
	for _, c := range s.side.globals.cells {
		if c != nil {
			v.VisitValue(c.value.HeapValue())
		}
	}
}

// traceJIT visits engine-heap values and objects held in re's JIT realm fields.
func (re *Realm) traceJIT(r *Runtime, v *heap.Visitor) {
	if re == nil {
		return
	}
	var s *jitState
	if r != nil {
		s = r.jit
	}
	v.VisitValue(re.jitCharCodeAt.HeapValue())
	v.VisitValue(re.jitFromCharCode.HeapValue())
	v.VisitValue(re.jitSubstring.HeapValue())
	v.VisitValue(re.jitSlice.HeapValue())
	v.VisitValue(re.jitSubstr.HeapValue())
	v.VisitValue(re.jitCharAt.HeapValue())
	for _, o := range re.jitLoops {
		visitObjRef(v, o)
	}
	for _, o := range re.jitTypedLoops {
		visitObjRef(v, o)
	}
	visitObjRef(v, re.jitTypedSpecies)
	visitObjRef(v, re.jitParseInt)
	visitObjRef(v, re.jitBigToString)
	visitObjRef(v, re.objectValueOfFn)
	for _, o := range re.jitSearches {
		visitObjRef(v, o)
	}
	for _, o := range re.jitMapNexts {
		visitObjRef(v, o)
	}
	if re.rx != nil {
		visitObjRef(v, re.rx.dummy)
		for _, s := range [...]*shape{re.rx.initShape, re.rx.protoShape} {
			// Compared by their numbers, which another layout is given once
			// they have died.
			if s != nil && s.recordID != 0 {
				v.VisitRecord(heap.RecordShape, s.recordID)
			}
		}
		for i := range re.rx.matchPools {
			traceObjectPool(s, v, &re.rx.matchPools[i])
		}
		for i := range re.rx.arrPools {
			traceObjectPool(s, v, &re.rx.arrPools[i])
		}
		for i := range re.rx.groupsPools {
			traceObjectPool(s, v, &re.rx.groupsPools[i])
		}
	}
}

// traceCallFeed visits the templates that cc's calls know functions by
// (jitCallTarget's tmpl).
func (cc *closureCode) traceCallFeed(v *heap.Visitor) {
	for i := range cc.jitCallFB {
		for j := range cc.jitCallFB[i].targets {
			traceClosure((*closure)(cc.jitCallFB[i].targets[j].tmpl), v)
		}
	}
}

// traceJIT visits strong engine-heap roots owned by cc's installed, cached,
// parked, OSR, and learned JIT state.
func (cc *closureCode) traceJIT(r *Runtime, v *heap.Visitor) {
	if cc == nil {
		return
	}
	var s *jitState
	if r != nil {
		s = r.jit
	}
	if !v.IsMajor() && !v.IsVerifying() {
		// A minor collection goes by what is listed of the code (jitYoung).
		return
	}
	if cc.jitReg != nil && (s == nil || !s.tracingKept) {
		traceJITRegEntryStrong(s, v, cc.jitReg)
	}
	if s == nil || cc.jitRegKey == (jitKey{}) || s.tracingKept {
		return
	}
	if v.IsMajor() {
		// What its sites learned at exits is as weak as their caches are.
		learned := s.regLearned[cc.jitRegKey]
		if learned != nil && learned.jitLearned != nil {
			learned.shapes(r.askCachedShape)
		}
		for _, e := range [...]*jitRegEntry{cc.jitReg, s.regCache[cc.jitRegKey]} {
			if e != nil && e.life != nil && e.life != learned && e.life.jitLearned != nil {
				e.life.shapes(r.askCachedShape)
				learned = e.life
			}
		}
	}
	if e := s.regCache[cc.jitRegKey]; e != nil && e != cc.jitReg {
		traceJITRegEntryStrong(s, v, e)
	}
	if e := s.regParked[cc.jitRegKey]; e != nil && e != cc.jitReg {
		traceJITRegEntryStrong(s, v, e)
	}
	if l := s.regLearned[cc.jitRegKey]; l != nil {
		if v.IsMajor() {
			l.majorTraceGen = s.majorTraceGen
		}
		traceJITLearnedStrong(s, v, l.jitLearned)
		for _, osr := range l.osr {
			if osr != nil && osr != cc.jitReg {
				traceJITRegEntryStrong(s, v, osr)
			}
		}
	}
}

// sweepJITWeak sweeps weak engine-heap references in cc's JIT call feedback
// and learning.
func (cc *closureCode) sweepJITWeak(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	if cc == nil {
		return
	}
	cc.sweepJITCallsWeak(isLive)
	if cc.jitReg == nil || !isMajor {
		return
	}
	if h := cc.recordRT.heap; h.Looking() {
		if h.MarkOpen() { // else the JIT's own check looks at it (checkJITSwept)
			cc.sweepJITApartWeak(isLive, isRecordLive)
		}
		return
	}
	gen := ^uint64(0)
	if s := cc.recordRT.jit; s != nil { // not let go of yet
		gen = s.majorTraceGen
	}
	sweepJITRegEntryWeak(cc.jitReg, gen, isLive, isRecordLive)
}

// sweepJITApartWeak asks for a look ahead what sweepJITWeak is to sweep of code that
// the look at the cache does not come to (jitApart). It sweeps nothing: what the
// function learns after the look is swept with this at the end of the mark, once
// (jitLearned's sweptAt).
func (cc *closureCode) sweepJITApartWeak(isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	s := cc.recordRT.jit
	if s == nil || !cc.jitApart() {
		return
	}
	was := s.young.looking
	s.young.looking = true
	sweepJITRegEntryWeak(cc.jitReg, ^uint64(0), isLive, isRecordLive)
	s.young.looking = was
}

// jitNamesTold is namesTold's part for the JIT: the call feedback, where calls says
// that it is listed, and what the look at the caches does not come to.
func (cc *closureCode) jitNamesTold(calls bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	if calls {
		cc.sweepJITCallsWeak(isLive)
	}
	cc.sweepJITApartWeak(isLive, isRecordLive)
}

// sweepJITCallsWeak is sweepJITWeak's for the call feedback.
func (cc *closureCode) sweepJITCallsWeak(isLive func(heap.Ref) bool) {
	isLive32 := func(id uint32) bool { return isLive(heap.Ref(id)) }
	for i := range cc.jitCallFB {
		for j := range cc.jitCallFB[i].targets {
			t := &cc.jitCallFB[i].targets[j]
			if t.obj.sweep(isLive32) {
				t.cl.kill()
			} else {
				t.cl.sweep(isLive32)
			}
		}
	}
}

// jitCallFeedRefs calls f with each object cc's call feedback names, the
// variables of the closures it met among them, and its call site.
func (cc *closureCode) jitCallFeedRefs(f func(int, Object)) {
	for i := range cc.jitCallFB {
		for j := range cc.jitCallFB[i].targets {
			t := &cc.jitCallFB[i].targets[j]
			f(i, Object(t.obj.obj))
			if cl := t.cl.get(); cl != nil {
				for _, u := range cl.upvalues {
					f(i, Object(u))
				}
			}
		}
	}
}

// seenRefs calls f with each object that what the JIT has a site keep
// names.
func (p *propPoly) seenRefs(f func(Object)) {
	s := p.seen
	if s == nil {
		return
	}
	for i := range s.entries[:s.n] {
		f(s.entries[i].p1)
		f(s.entries[i].p2)
	}
	for i := range s.deep {
		f(s.deep[i].proto)
	}
	for i := range s.reads {
		for _, o := range s.reads[i].up {
			f(o)
		}
	}
	for i := range s.accessors {
		f(s.accessors[i].fn)
		for _, o := range s.accessors[i].up {
			f(o)
		}
	}
}

// seenShapes calls f with each shape that what the JIT has a site keep knows
// a receiver by, or gives it.
func (p *propPoly) seenShapes(f func(*shape)) {
	s := p.seen
	if s == nil {
		return
	}
	for i := range s.entries[:s.n] {
		f(s.entries[i].shape)
		f(s.entries[i].next)
	}
	for i := range s.deep {
		f(s.deep[i].from)
		f(s.deep[i].next)
	}
	for i := range s.reads {
		f(s.reads[i].shape)
	}
	for i := range s.accessors {
		f(s.accessors[i].shape)
	}
}

// shapes calls f with each shape l's property sites know a receiver by, or
// give it.
func (l *jitLearned) shapes(f func(*shape)) {
	for i := range l.poly {
		p := &l.poly[i]
		for j := range p.cases {
			f(p.cases[j].shape)
			f(p.cases[j].next)
		}
		for j := range p.reads {
			f(p.reads[j].shape)
		}
		for j := range p.adds {
			f(p.adds[j].from)
			f(p.adds[j].next)
		}
		for j := range p.accessors {
			f(p.accessors[j].shape)
		}
	}
}

// drainPool takes from pool, at a collection, the objects no code has taken,
// which die with it. The next filling makes as many as were taken since the last
// collection: they come every few megabytes, and a site that takes a few objects
// between two would otherwise leave most of a filling to each. Sites in
// uglify-js had dropped every third function made for them.
func drainPool(pool *abi.ObjectPool) {
	n := min(pool.Count, abi.PoolCapacity)
	clear(pool.Refs[:n])
	if pool.Cells != 0 {
		clear(pool.Objects[:n])
	}
	pool.Count = 0
	if pool.Filled == 0 {
		return // drained by the one before
	}
	pool.Size = min(max(uint64(pool.Filled)-min(n, uint64(pool.Filled)), 1), abi.PoolCapacity)
	pool.Filled, pool.Drained = 0, abi.PoolDrained
}

// poolGrown is how many objects pool, run out, is filled with next: twice as
// many as the last time, up to abi.PoolCapacity. The first filling after a
// collection has as many as drainPool says, and the second a quarter of that:
// a site that takes about as many between any two collections takes few of it,
// and one that has come to take more has its fillings double from there.
func poolGrown(pool *abi.ObjectPool) uint64 {
	if pool.Size == 0 {
		return abi.PoolSize
	}
	switch pool.Drained {
	case abi.PoolDrained:
		pool.Drained = abi.PoolFilledAgain
		return pool.Size
	case abi.PoolFilledAgain:
		pool.Drained = 0
		return max(pool.Size/4, 1)
	}
	return min(2*pool.Size, abi.PoolCapacity)
}

// poolKeeps reports whether pool keeps its objects through a collection: a regular
// expression literal's, which are given back to it. Native code takes no object of
// such a pool for a new one (ssa.LiteralSite's Reused).
func poolKeeps(pool *abi.ObjectPool) bool {
	return pool.Source != nil && (*jitPoolSource)(pool.Source).lit != nil
}

// traceObjectPool visits metadata roots of pool and drains idle pre-allocated
// objects so GC never promotes unused pooled objects into old gen (which would
// clear FlagLogged and force write-barrier traps on first field initialization):
// a function's cells too, most of whose first values are young, so that each
// old cell taken was one that the next minor collection had to look at. A pool
// being filled (s.fillingPool) keeps its entries, and so does one of a regular
// expression literal's objects, which are given back to it. The check of a mark in
// steps visits what a pool has: the steps have drained it, but for one given
// something that they were not told of.
func traceObjectPool(s *jitState, v *heap.Visitor, pool *abi.ObjectPool) {
	if pool == nil {
		return
	}
	if s != nil && s.young.probe != nil {
		s.young.probe(pool)
		return
	}
	n := int(pool.Count)
	if n > abi.PoolCapacity {
		n = abi.PoolCapacity
	}
	keep := (s != nil && pool == s.fillingPool) || poolKeeps(pool)
	if keep || v.IsVerifying() || v.IsChecking() {
		for i := 0; i < n; i++ {
			if ref := heap.Ref(pool.Refs[i]); ref != 0 {
				v.VisitRef(ref)
			}
			if pool.Cells > 0 && pool.Objects[i] != nil {
				cells := unsafe.Slice((*upvalue)(pool.Objects[i]), int(pool.Cells))
				for _, u := range cells {
					if u != 0 {
						v.VisitRef(heap.Ref(u))
					}
				}
			}
		}
	} else {
		drainPool(pool)
	}
	if pool.ProtoRef != 0 {
		v.VisitRef(heap.Ref(pool.ProtoRef))
	}
	if pool.Source != nil {
		src := (*jitPoolSource)(pool.Source)
		visitObjRef(v, src.ctor)
		v.VisitValue(src.tmpl.HeapValue())
		visitObjRef(v, src.sample)
		for _, o := range src.samples {
			visitObjRef(v, o)
		}
		visitObjRef(v, src.gen)
		if src.sharedOf != nil {
			if src.sharedOf.recordID != 0 {
				v.VisitRecord(heap.RecordTemplate, src.sharedOf.recordID)
			}
			if int(src.sharedPC) < len(src.sharedOf.ic) {
				visitObjRef(v, src.sharedOf.ic[src.sharedPC].p1)
			}
		}
		if src.root != nil && src.root.recordID != 0 {
			if asksShared(v) {
				askShared("jitPoolSource.root", src.root)
			}
			v.VisitRecord(heap.RecordShape, src.root.recordID)
		}
		if src.realm != nil && src.realm.recordID != 0 {
			v.VisitRecord(heap.RecordRealm, src.realm.recordID)
		}
	}
}

// visitJITValue visits val unless it holds the absentHolder sentinel.
func visitJITValue(v *heap.Visitor, val Value) {
	hv := val.HeapValue()
	if hv.IsHeapRef() && hv.Ref() == heap.Ref(absentHolder) {
		return
	}
	v.VisitValue(hv)
}

// traceJITFeedbackStrong visits strong engine-heap roots pinned by fb.
func traceJITFeedbackStrong(s *jitState, v *heap.Visitor, fb *jitFeedback) {
	if fb == nil {
		return
	}
	for _, a := range fb.learned {
		v.VisitAtom(uint32(a))
	}
	for _, o := range fb.holders {
		visitObjRef(v, o)
	}
	for _, cell := range fb.cells {
		if cell != nil {
			visitJITValue(v, *cell)
		}
	}
	for i := range fb.cellSlab {
		visitJITValue(v, fb.cellSlab[i])
	}
	for _, pool := range fb.pools {
		traceObjectPool(s, v, pool)
	}
	for _, sh := range fb.shapes {
		if sh != nil && sh.recordID != 0 {
			v.VisitRecord(heap.RecordShape, sh.recordID)
		}
	}
	traceClosure(fb.cl, v)
	for _, cl := range fb.inlined {
		traceClosure(cl, v)
	}
	for _, cl := range fb.regSeen {
		traceClosure(cl, v)
	}
	for _, cl := range fb.made {
		traceClosure(cl, v)
	}
	for _, cl := range fb.linked {
		traceClosure(cl, v)
	}
	for _, rf := range fb.regCallees {
		if rf != nil {
			if rf.fb != nil {
				traceClosure(rf.fb.cl, v)
			}
			if rf.fwd != nil {
				visitObjRef(v, rf.fwd.ctor)
			}
		}
	}
	for i := range fb.virtualRoots {
		if sh := fb.virtualRoots[i].root; sh != nil && sh.recordID != 0 {
			v.VisitRecord(heap.RecordShape, sh.recordID)
		}
		visitObjRef(v, fb.virtualRoots[i].proto)
	}
}

// traceJITLearnedStrong visits strong engine-heap roots owned by l (pools,
// literals, generator steps/makes, and closures kept alive for compiled code).
func traceJITLearnedStrong(s *jitState, v *heap.Visitor, l *jitLearned) {
	if l == nil {
		return
	}
	traceObjectPool(s, v, l.cellsPool)
	for i := range l.literals {
		lit := &l.literals[i]
		traceObjectPool(s, v, lit.pool)
		v.VisitValue(lit.tmpl.HeapValue())
	}
	for i := range l.madePools {
		traceObjectPool(s, v, l.madePools[i].pool)
	}
	for i := range l.genSteps {
		for _, cl := range l.genSteps[i].cls {
			traceClosure(cl, v)
		}
	}
	for i := range l.genResults {
		traceObjectPool(s, v, l.genResults[i].pool)
	}
	for i := range l.genMakes {
		visitObjRef(v, l.genMakes[i].obj)
		traceObjectPool(s, v, l.genMakes[i].pool)
	}
	for i := range l.creates {
		traceObjectPool(s, v, l.creates[i].pool)
	}
	for i := range l.viaLeaves {
		visitObjRef(v, l.viaLeaves[i].obj)
	}
	for _, list := range [...][]jitInline{l.nativeCalls, l.inlines, l.settling} {
		for i := range list {
			traceObjectPool(s, v, list[i].pool)
		}
	}
	if asksShared(v) {
		l.askSharedLayouts()
	}
	traceJITLearnedTemplates(v, l)
}

// askSharedLayouts is askShared of what l's literals begin with and its writes give
// their receivers.
//
//go:noinline
func (l *jitLearned) askSharedLayouts() {
	for i := range l.literals {
		askShared("jitLiteral.root", l.literals[i].root)
	}
	for i := range l.poly {
		p := &l.poly[i]
		for j := range p.cases {
			p.cases[j].askShared()
		}
		for j := range p.adds {
			askShared("jitDeepAdd.next", p.adds[j].next)
		}
	}
}

// askSharedSeen is askShared of what p's site saw besides its entries.
func (p *propPoly) askSharedSeen() {
	if p.seen == nil {
		return
	}
	for i := range p.seen.entries[:p.seen.n] {
		p.seen.entries[i].askShared()
	}
	for i := range p.seen.deep {
		askShared("jitDeepSeen.next", p.seen.deep[i].next)
	}
}

// askSharedTables is askShared of what the JIT's tables give, those that native code
// reads: of the megamorphic cache's additions and the copies by layout.
//
//go:noinline
func (s *jitState) askSharedTables() {
	if s.mega != nil {
		for i := range s.mega {
			e := &s.mega[i]
			if e.Shape != 0 && e.Next != 0 && e.Index&(abi.MegaCell|abi.MegaNear) == 0 {
				askShared("MegaEntry.Next", megaAdded(e))
			}
		}
	}
	if s.copies != nil {
		for i := range s.copies {
			askShared("jitCopyEntry.to", s.copies[i].to)
		}
	}
}

// traceJITLearnedTemplates visits the code l's calls learned (jitInline's
// tmpl), and its accessors' (jitAccessorFn's), which a site is compiled for
// whichever closure of it is alive.
func traceJITLearnedTemplates(v *heap.Visitor, l *jitLearned) {
	l.templates(func(t *closure) bool { traceClosure(t, v); return true })
}

// templates gives f each template l holds until f says no, and reports
// whether it said none.
func (l *jitLearned) templates(f func(t *closure) bool) bool {
	for _, list := range [...][]jitInline{l.nativeCalls, l.inlines, l.settling} {
		for i := range list {
			if t := (*closure)(list[i].tmpl); t != nil && !f(t) {
				return false
			}
		}
	}
	for i := range l.poly {
		p := &l.poly[i]
		for j := range p.accessors {
			if t := (*closure)(p.accessors[j].tmpl); t != nil && !f(t) {
				return false
			}
		}
		for j := range p.accessorFns {
			if t := (*closure)(p.accessorFns[j].tmpl); t != nil && !f(t) {
				return false
			}
		}
	}
	return true
}

// traceJITRegEntryStrong visits strong engine-heap roots pinned by e and its
// OSR entries.
func traceJITRegEntryStrong(s *jitState, v *heap.Visitor, e *jitRegEntry) {
	if e == nil {
		return
	}
	if s != nil && !v.IsVerifying() {
		s.young.looked++ // what collections look at, not the check after one
	}
	if v.IsMajor() && s != nil {
		e.majorTraceGen = s.majorTraceGen
		if e.life != nil {
			e.life.majorTraceGen = s.majorTraceGen
		}
		if e.parked != nil {
			// Parked code holds its targets weakly on major GC so dead objects
			// can be reclaimed; sweepJITWeak marks e.parked.heapDead if any
			// target died.
			if e.life != nil {
				traceJITLearnedStrong(s, v, e.life.jitLearned)
			}
			return
		}
	}
	if e.parked != nil && e.parked.heapDead {
		return
	}
	traceJITRegEntryOwn(s, v, e)
	if e.life != nil {
		traceJITLearnedStrong(s, v, e.life.jitLearned)
		for _, osr := range e.life.osr {
			if osr != nil && osr != e {
				if v.IsMajor() && s != nil {
					osr.majorTraceGen = s.majorTraceGen
				}
				traceJITFeedbackStrong(s, v, osr.keep)
			}
		}
	}
}

// traceJITRegEntryOwn visits what e's code names itself -- its keep's, and,
// parked, what parking holds of its function's state -- and nothing of what
// its function learned otherwise.
func traceJITRegEntryOwn(s *jitState, v *heap.Visitor, e *jitRegEntry) {
	if e.parked != nil && e.parked.heapDead {
		return
	}
	traceJITFeedbackStrong(s, v, e.keep)
	if e.parked == nil {
		return
	}
	traceJITLearnedStrong(s, v, e.parked.learned)
	for _, sl := range e.parked.slots {
		if sl.kind == jitParkSlotClosure {
			if ptr := sl.w.Value(); ptr != nil {
				traceClosure((*closure)(unsafe.Pointer(ptr)), v)
			}
		}
	}
}

// sweepJITLearnedWeak sweeps weak object references and stale pool samples in l.
func sweepJITLearnedWeak(l *jitLearned, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	if l == nil {
		return
	}
	if y := l.lists; isMajor && y != nil {
		// Nothing dies between two sweeps of one collection.
		if !y.looking {
			if l.sweptAt == y.major || l.clean == y.major {
				return
			}
			l.sweptAt = y.major
			y.swept++
		}
	}
	isLive32 := func(id uint32) bool { return isLive(heap.Ref(id)) }
	// What a function no template of which is alive learned holds its calls'
	// templates no longer where their realm has died (traceJITKeptTemplates).
	var gone func(*jitTemplate) bool
	if isMajor {
		gone = func(t *jitTemplate) bool { return jitClosureDead((*closure)(t), isLive, isRecordLive) }
	}
	l.inlines = sweepJITLearnedCalls(l.inlines, isLive32, gone)
	l.nativeCalls = sweepJITLearnedCalls(l.nativeCalls, isLive32, gone)
	l.settling = sweepJITLearnedCalls(l.settling, isLive32, gone)
	for i := range l.literals {
		sweepPoolSourceWeak(l.literals[i].pool, isLive)
		if isMajor {
			sweepObjectPoolMajor(l.literals[i].pool, isLive, isRecordLive)
			if hv := l.literals[i].tmpl.HeapValue(); (hv.IsHeapRef() && !isLive(hv.Ref())) || (hv.IsRecordNumber() && !isRecordLive(hv.Record())) {
				l.literals[i].tmpl = Undefined
			}
		}
	}
	for i := range l.creates {
		sweepPoolSourceWeak(l.creates[i].pool, isLive)
		if isMajor {
			sweepObjectPoolMajor(l.creates[i].pool, isLive, isRecordLive)
		}
	}
	if isMajor {
		sweepObjectPoolMajor(l.cellsPool, isLive, isRecordLive)
		for i := range l.madePools {
			sweepObjectPoolMajor(l.madePools[i].pool, isLive, isRecordLive)
		}
		for i := range l.genResults {
			sweepObjectPoolMajor(l.genResults[i].pool, isLive, isRecordLive)
		}
		sweepJITGenMakes(l, isLive, isRecordLive)
		for i := range l.nativeCalls {
			sweepObjectPoolMajor(l.nativeCalls[i].pool, isLive, isRecordLive)
		}
		for i := range l.inlines {
			sweepObjectPoolMajor(l.inlines[i].pool, isLive, isRecordLive)
		}
		for i := range l.settling {
			sweepObjectPoolMajor(l.settling[i].pool, isLive, isRecordLive)
		}
	}
	l.viaLeaves = sweepJITViaLeaves(l.viaLeaves, isLive)
	sweepJITLearnedPropWeak(l, isMajor, isLive, isRecordLive)
}

func sweepJITDeadObj(o Object, isLive func(heap.Ref) bool) bool {
	return o != 0 && o != absentHolder && !isLive(heap.Ref(o))
}

func sweepJITDeadShape(sh *shape, isMajor bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	return isMajor && sh.dead(isRecordLive)
}

func sweepJITCacheDead(c *propCache, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if c == nil {
		return false
	}
	return sweepJITDeadShape(c.shape, isMajor, isRecordLive) ||
		sweepJITDeadShape(c.ownShape, isMajor, isRecordLive) ||
		sweepJITDeadShape(c.next, isMajor, isRecordLive) ||
		sweepJITDeadShape(c.s1, isMajor, isRecordLive) ||
		sweepJITDeadShape(c.s2, isMajor, isRecordLive) ||
		sweepJITDeadObj(c.p1, isLive) ||
		sweepJITDeadObj(c.p2, isLive)
}

func sweepJITDeepReadDead(d *jitDeepRead, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if sweepJITDeadShape(d.shape, isMajor, isRecordLive) {
		return true
	}
	for _, o := range d.up {
		if sweepJITDeadObj(o, isLive) {
			return true
		}
	}
	for _, sh := range d.shapes {
		if sweepJITDeadShape(sh, isMajor, isRecordLive) {
			return true
		}
	}
	return false
}

func sweepJITDeepAddDead(d *jitDeepAdd, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if sweepJITDeadShape(d.from, isMajor, isRecordLive) || sweepJITDeadShape(d.next, isMajor, isRecordLive) {
		return true
	}
	for i := 0; i < int(d.n); i++ {
		if sweepJITDeadObj(d.up[i], isLive) || sweepJITDeadShape(d.shapes[i], isMajor, isRecordLive) {
			return true
		}
	}
	return false
}

// jitSweptFns is list, a site's accessors or their functions, without what
// died, and whether that changes it -- in an array of its own then, the one
// a snapshot may read left as it was. of is an element's function, and
// whether the element is dead whatever its function is; one whose function
// alone died stays by its template (jitAccessorFn), if that is alive.
func jitSweptFns[T any](list []T, of func(*T) (*jitAccessorFn, bool), isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) ([]T, bool) {
	dead := func(f *jitAccessorFn) (fn, tmpl bool) {
		return sweepJITDeadObj(f.fn, isLive), isMajor && f.tmpl != nil && jitClosureDead((*closure)(f.tmpl), isLive, isRecordLive)
	}
	for i := range list {
		f, gone := of(&list[i])
		if fn, tmpl := dead(f); !gone && !fn && !tmpl {
			continue
		}
		kept := append(make([]T, 0, len(list)), list[:i]...)
		for j := i; j < len(list); j++ {
			x := list[j]
			f, gone := of(&x)
			fn, tmpl := dead(f)
			if tmpl {
				f.tmpl = nil
			}
			if fn {
				f.fn = 0
			}
			if !gone && (!fn && !tmpl || f.fn != 0 || f.tmpl != nil) {
				kept = append(kept, x)
			}
		}
		return kept, true
	}
	return list, false
}

// sweepJITAccessorDead reports whether a names what died: its function, or
// what the case is of (sweepJITAccessorGone).
func sweepJITAccessorDead(a *jitAccessorCase, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	return sweepJITDeadObj(a.fn, isLive) || sweepJITAccessorGone(a, isMajor, isLive, isRecordLive)
}

// sweepJITAccessorGone reports whether a layout or a prototype of a died.
func sweepJITAccessorGone(a *jitAccessorCase, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if sweepJITDeadShape(a.shape, isMajor, isRecordLive) {
		return true
	}
	for _, o := range a.up {
		if sweepJITDeadObj(o, isLive) {
			return true
		}
	}
	for _, sh := range a.shapes {
		if sweepJITDeadShape(sh, isMajor, isRecordLive) {
			return true
		}
	}
	return false
}

func (p *propPoly) sweepSeenWeak(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if p == nil || p.seen == nil {
		return false
	}
	changed := sweepPropSeenWeak(p.seen, isMajor, isLive, isRecordLive)
	if changed && p.seen.n == 0 && !p.seen.prim && len(p.seen.deep) == 0 && len(p.seen.reads) == 0 && len(p.seen.accessors) == 0 {
		p.seen = nil
	}
	return changed
}

func sweepPropSeenWeak(seen *propSeen, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if seen == nil {
		return false
	}
	changed := false
	n := 0
	for i := 0; i < int(seen.n); i++ {
		e := seen.entries[i]
		if sweepJITCacheDead(&e, isMajor, isLive, isRecordLive) {
			changed = true
			continue
		}
		seen.entries[n] = e
		n++
	}
	for i := n; i < int(seen.n); i++ {
		seen.entries[i] = propCache{}
	}
	seen.n = uint8(n)
	// A snapshot's copy of the site shares these with it, which a worker reads
	// (jitCopyCaches).
	var c bool
	seen.deep, c = sweptApart(seen.deep, func(d *jitDeepSeen) bool {
		return sweepJITDeadShape(d.from, isMajor, isRecordLive) || sweepJITDeadShape(d.next, isMajor, isRecordLive) || sweepJITDeadObj(d.proto, isLive)
	})
	changed = changed || c
	seen.reads, c = sweptApart(seen.reads, func(d *jitDeepRead) bool { return sweepJITDeepReadDead(d, isMajor, isLive, isRecordLive) })
	changed = changed || c
	seen.accessors, c = sweptApart(seen.accessors, func(a *jitAccessorCase) bool { return sweepJITAccessorDead(a, isMajor, isLive, isRecordLive) })
	return changed || c
}

// sweptApart is l without what dead says is, and whether that was any: in an
// array of its own then, with nothing written into l's, which others may read.
func sweptApart[T any](l []T, dead func(*T) bool) ([]T, bool) {
	for i := range l {
		if !dead(&l[i]) {
			continue
		}
		var kept []T
		kept = append(kept, l[:i]...)
		for j := i + 1; j < len(l); j++ {
			if !dead(&l[j]) {
				kept = append(kept, l[j])
			}
		}
		return kept, true
	}
	return l, false
}

// sweepJITLearnedPropWeak evicts dead shapes and engine-heap objects from l's
// learned property feedback (poly, regLitReads, and stepResults) so later
// compiles never read or revive a swept shapeRecord or dangling Object Ref.
func sweepJITLearnedPropWeak(l *jitLearned, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	if len(l.poly) > 0 {
		cow := func(i int) *jitPolySite {
			if l.polyTaken {
				cloned := make([]jitPolySite, len(l.poly))
				copy(cloned, l.poly)
				l.poly, l.polyTaken = cloned, false
			}
			return &l.poly[i]
		}
		for i := range l.poly {
			p := &l.poly[i]
			if len(p.cases) > 0 {
				dead := false
				for j := range p.cases {
					if sweepJITCacheDead(&p.cases[j], isMajor, isLive, isRecordLive) {
						dead = true
						break
					}
				}
				if dead {
					p = cow(i)
					kept := make([]propCache, 0, len(p.cases))
					for j := range p.cases {
						if !sweepJITCacheDead(&p.cases[j], isMajor, isLive, isRecordLive) {
							kept = append(kept, p.cases[j])
						}
					}
					p.cases = kept
				}
			}
			if len(p.reads) > 0 {
				dead := false
				for j := range p.reads {
					if sweepJITDeepReadDead(&p.reads[j], isMajor, isLive, isRecordLive) {
						dead = true
						break
					}
				}
				if dead {
					p = cow(i)
					kept := make([]jitDeepRead, 0, len(p.reads))
					for j := range p.reads {
						if !sweepJITDeepReadDead(&p.reads[j], isMajor, isLive, isRecordLive) {
							kept = append(kept, p.reads[j])
						}
					}
					p.reads = kept
				}
			}
			if len(p.adds) > 0 {
				dead := false
				for j := range p.adds {
					if sweepJITDeepAddDead(&p.adds[j], isMajor, isLive, isRecordLive) {
						dead = true
						break
					}
				}
				if dead {
					p = cow(i)
					kept := make([]jitDeepAdd, 0, len(p.adds))
					for j := range p.adds {
						if !sweepJITDeepAddDead(&p.adds[j], isMajor, isLive, isRecordLive) {
							kept = append(kept, p.adds[j])
						}
					}
					p.adds = kept
				}
			}
			// An accessor whose function died stays, by its code (jitAccessorFn).
			if l, changed := jitSweptFns(p.accessors, func(a *jitAccessorCase) (*jitAccessorFn, bool) {
				return &a.jitAccessorFn, sweepJITAccessorGone(a, isMajor, isLive, isRecordLive)
			}, isMajor, isLive, isRecordLive); changed {
				p = cow(i)
				p.accessors = l
			}
			if l, changed := jitSweptFns(p.accessorFns, func(a *jitAccessorFn) (*jitAccessorFn, bool) {
				return a, false
			}, isMajor, isLive, isRecordLive); changed {
				p = cow(i)
				p.accessorFns = l
			}
			if isMajor && len(p.missed) > 0 {
				dead := false
				for j := range p.missed {
					if sweepJITDeadShape(p.missed[j].shape, isMajor, isRecordLive) {
						dead = true
						break
					}
				}
				if dead {
					p = cow(i)
					kept := make([]jitMissed, 0, len(p.missed))
					for j := range p.missed {
						if !sweepJITDeadShape(p.missed[j].shape, isMajor, isRecordLive) {
							kept = append(kept, p.missed[j])
						}
					}
					p.missed = kept
				}
			}
		}
	}
	for pc, c := range l.regLitReads {
		if c == nil && !isLive(0) || sweepJITCacheDead(c, isMajor, isLive, isRecordLive) {
			delete(l.regLitReads, pc)
			continue
		}
		if c != nil && c.poly != nil {
			n, changed := 0, false
			for j := 0; j < int(c.poly.n); j++ {
				e := c.poly.entries[j]
				if sweepJITCacheDead(&e, isMajor, isLive, isRecordLive) {
					continue
				}
				c.poly.entries[n] = e
				n++
			}
			changed = n != int(c.poly.n)
			clear(c.poly.entries[n:c.poly.n])
			c.poly.n = uint8(n)
			if c.poly.seen != nil {
				if sweepPropSeenWeak(c.poly.seen, isMajor, isLive, isRecordLive) {
					changed = true
				}
				if changed && c.poly.seen.n == 0 && !c.poly.seen.prim && len(c.poly.seen.deep) == 0 && len(c.poly.seen.reads) == 0 && len(c.poly.seen.accessors) == 0 {
					c.poly.seen = nil
				}
			}
			if changed && n == 0 && !c.poly.hasSeen() {
				c.poly = nil
			}
		}
	}
	if isMajor && len(l.stepResults) > 0 {
		l.stepResults, _ = sweptApart(l.stepResults, func(x *jitStepResult) bool { return sweepJITDeadShape(x.shape, isMajor, isRecordLive) })
	}
}

// sweepObjectPoolMajor empties pool if any pre-allocated object, cell, proto,
// or source reference in pool died during major GC (e.g. a pool owned by a
// parked or untraced regLearned entry), preventing dangling Refs on the next
// minor GC while letting the pool refill cleanly when next used.
func sweepObjectPoolMajor(pool *abi.ObjectPool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	if pool == nil {
		return
	}
	sweepPoolSourceWeak(pool, isLive)
	itemsDead := false
	sourceDead := false
	n := int(pool.Count)
	if n > abi.PoolCapacity {
		n = abi.PoolCapacity
	}
	for i := 0; i < n; i++ {
		if ref := heap.Ref(pool.Refs[i]); ref != 0 && !isLive(ref) {
			itemsDead = true
			break
		}
		if pool.Cells > 0 && pool.Objects[i] != nil {
			cells := unsafe.Slice((*upvalue)(pool.Objects[i]), int(pool.Cells))
			for _, u := range cells {
				if u != 0 && !isLive(heap.Ref(u)) {
					itemsDead = true
					break
				}
			}
			if itemsDead {
				break
			}
		}
	}
	if pool.ProtoRef != 0 && !isLive(heap.Ref(pool.ProtoRef)) {
		sourceDead = true
	}
	if pool.Source != nil {
		src := (*jitPoolSource)(pool.Source)
		if src.ctor != 0 && !isLive(heap.Ref(src.ctor)) {
			src.ctor = 0
			sourceDead = true
		}
		if hv := src.tmpl.HeapValue(); (hv.IsHeapRef() && !isLive(hv.Ref())) || (hv.IsRecordNumber() && !isRecordLive(hv.Record())) {
			src.tmpl = Undefined
			sourceDead = true
		}
		if src.gen != 0 && !isLive(heap.Ref(src.gen)) {
			src.gen = 0
			sourceDead = true
		}
		if src.root.dead(isRecordLive) {
			src.root = nil
			sourceDead = true
		}
		if src.realm != nil && recordGone(src.realm.recordDead, heap.RecordRealm, src.realm.recordID, isRecordLive) {
			src.realm = nil
			sourceDead = true
		}
		if src.sharedOf != nil {
			if recordGone(src.sharedOf.recordDead || int(src.sharedPC) >= len(src.sharedOf.ic), heap.RecordTemplate, src.sharedOf.recordID, isRecordLive) {
				src.sharedOf = nil
				sourceDead = true
			} else if int(src.sharedPC) >= len(src.sharedOf.ic) {
				// Asked by a look ahead, which has noted it.
			} else if p1 := src.sharedOf.ic[src.sharedPC].p1; p1 != 0 && !isLive(heap.Ref(p1)) {
				src.sharedOf.ic[src.sharedPC].p1 = 0
				src.sharedOf = nil
				sourceDead = true
			}
		}
	}
	if itemsDead || sourceDead {
		clear(pool.Refs[:])
		clear(pool.Objects[:])
		pool.Count = 0
	}
	if sourceDead {
		pool.Proto = nil
		pool.ProtoRef = 0
		pool.Source = nil
	}
}

func sweepPoolSourceWeak(pool *abi.ObjectPool, isLive func(heap.Ref) bool) {
	if pool == nil || pool.Source == nil {
		return
	}
	src := (*jitPoolSource)(pool.Source)
	if src.sample != 0 && !isLive(heap.Ref(src.sample)) {
		src.sample = 0
	}
	for i := range src.samples {
		if src.samples[i] != 0 && !isLive(heap.Ref(src.samples[i])) {
			src.samples[i] = 0
		}
	}
}

// sweepJITTargetsWeak lets go of the functions e's code calls that died.
func sweepJITTargetsWeak(e *jitRegEntry, isLive func(heap.Ref) bool) {
	isLive32 := func(id uint32) bool { return isLive(heap.Ref(id)) }
	for i := range e.targets {
		if e.targets[i].obj.sweep(isLive32) {
			e.targets[i].cl.kill()
		} else {
			e.targets[i].cl.sweep(isLive32)
		}
	}
}

// sweepJITRegEntryWeak lets go, in the major collection gen, of the weak names of
// e and of what its function learned.
func sweepJITRegEntryWeak(e *jitRegEntry, gen uint64, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	if e == nil {
		return
	}
	if e.clean != gen {
		sweepJITTargetsWeak(e, isLive)
	}
	if e.life == nil {
		return
	}
	sweepJITLearnedWeak(e.life.jitLearned, true, isLive, isRecordLive)
}

// jitSpentArg is the word a checked heap's contexts hold in the GoArgs no
// call of Go's operands are in -- those a call has been done with, those past
// the operands of the call a collection comes in, all of a context no call
// was made in: an object's tag and a reference no object begins at. Native
// code and Go write a call's operands before the call and none reads one
// after it, so that only a collection that takes a context to be in a call
// of Go it is not in, or its call to have more operands than it wrote, comes
// to one, and panics there (heap.CheckRef) whether or not what the words held
// before had died.
const jitSpentArg = heap.TagObject | 0xFFFF_FFFD

// jitGoArgsHeld is how many of c's GoArgs, the first, hold values at a
// collection: the operands of the call of Go its code is making, where that
// is a call or an instruction Go makes whole (ssa.GoCall). Every other call
// of Go reads its operands and is done with them before anything collects.
// What lies past them is no value's: native code keeps a BigInt's 64 bits
// there, a double's, a register over a stub. Nor has a native call the
// handlers make (linkIn, linkTail: InLinkRet) any there, though GoState
// describes it as a call of Go's: its operands are its callee's window's,
// and GoArgs holds what the code before the call left.
func jitGoArgsHeld(r *Runtime, c *abi.Context) int {
	word := &c.FrameMap
	if *word == 0 {
		if c.In != 0 && c.Ins().InLinkRet != 0 {
			return 0
		}
		word = &c.GoState
	}
	if *word == 0 {
		return 0
	}
	op := (*abi.GoCallState)(nativePtr(word)).Op
	if c.GoOp == op&^abi.GoOpWindow {
		// Go has read them back from the callee's window (jitGoWindowArgs).
		op = c.GoOp
	}
	if o := ssa.GoOp(op & 0xff); o != ssa.GoCall {
		if o != ssa.GoPoll && r.atoms.keepDead {
			// A stressed heap collects wherever one may: what the
			// comment above says is then checked.
			panic(fmt.Sprintf("vm: a collection within native code's call %d of Go, whose operands nothing names", o))
		}
		return 0
	}
	if op&abi.GoOpWindow != 0 {
		return 0
	}
	return min(abi.GoCallOperands(op), len(c.GoArgs))
}

// jitCtxArgsHeld is how many of a context's Args, or RootArgs, the first, hold
// arguments where argc is their count beside them (Argc, RootArgc): none where
// it says that they are elsewhere, being more than there is room for or in the
// callee's window (abi.ArgcInPlace). Whoever writes a count that fits writes
// that many with it -- mir's callSetup, windowArgsTo, frameArgsCopy, its stub's
// calls and those it links, the handlers' bridge, jitViewArgs, jitForwardEntry
// -- and none reads past it: what lies there may name what has died. A checked
// heap's collections write jitSpentArg there (spendArgs).
func jitCtxArgsHeld(argc uint64) uint64 {
	if argc > abi.MaxGoArgs {
		return 0
	}
	return argc
}

// spendArgs has places of a context's arguments that hold none name, in a heap
// that is checked, what a collection that visits one panics at, and any use as
// a value comes to: a count written without its arguments, or a read past the
// count.
func (s *jitState) spendArgs(places []abi.GoArg) {
	if s.spentArg != 0 {
		for i := range places {
			places[i].Num = s.spentArg
		}
	}
}

// jitContextIdle reports whether no run uses c, whose fields then hold what
// the last that did left there: a word of native code's, which may be a raw
// number, or what has died since.
func (r *Runtime) jitContextIdle(c *abi.Context) bool {
	return r.frameDepth == 0 || jitLevelOf(c).Live() == 0 && c.GoState == 0 && c.FrameMap == 0 && c.CallState == 0
}

// traceJITContext visits live engine-heap values, refs, and SafepointMap-described
// registers/spills on an active abi.Context.
func traceJITContext(r *Runtime, v *heap.Visitor, c *abi.Context) {
	if c == nil {
		return
	}
	// Shared realm refs (pinned by Realm, traced safely if nonzero).
	if c.Global != 0 {
		v.VisitRef(heap.Ref(c.Global))
	}
	if c.GlobalLex != 0 {
		v.VisitRef(heap.Ref(c.GlobalLex))
	}
	if c.StringMethods != 0 {
		v.VisitRef(heap.Ref(c.StringMethods))
	}
	if c.StringProto != 0 {
		v.VisitRef(heap.Ref(c.StringProto))
	}
	v.VisitValue(heap.Value(c.CharCodeAt.Num))
	if r.jitContextIdle(c) {
		return
	}
	if c.ExitKind == abi.ExitReturn {
		v.VisitValue(heap.Value(c.Ret))
	}
	v.VisitValue(heap.Value(c.RetValue.Num))
	v.VisitValue(heap.Value(c.This.Num))
	v.VisitValue(heap.Value(c.Instance.Num))
	v.VisitValue(heap.Value(c.GenSent.Num))
	if c.NewTarget != 0 {
		v.VisitRef(heap.Ref(c.NewTarget))
	}
	if c.Function != 0 {
		v.VisitRef(heap.Ref(c.Function))
	}
	for i := range jitCtxArgsHeld(c.Argc) {
		v.VisitValue(heap.Value(c.Args[i].Num))
	}
	for i := range jitGoArgsHeld(r, c) {
		v.VisitValue(heap.Value(c.GoArgs[i].Num))
	}
	if c.In != 0 {
		in := c.Ins()
		for i := range jitCtxArgsHeld(in.RootArgc) {
			v.VisitValue(heap.Value(in.RootArgs[i].Num))
		}
		if in.Kept.Valid != 0 {
			if jitKeptCheck != nil {
				jitKeptCheck(c)
			}
			traceJITKeptHeader(r, v, c, &in.Kept)
		}
	}
	// The registers a call of Go saved, by its map (the spills: traceActiveStack).
	if base := jitLevelOf(c).Stack(); base != nil {
		if c.FrameMap != 0 {
			st := (*abi.GoCallState)(nativePtr(&c.FrameMap))
			if m := st.Safepoint; st.Saved && st.Frame != nil && m != nil {
				for mask := m.RegMask; mask != 0; mask &= mask - 1 {
					n := trailingZeros32(mask)
					word, ok := abi.SnapshotRead(base, st.Frame, n, false)
					if !ok {
						continue
					}
					if m.RawRefMask&(1<<uint(n)) != 0 {
						r.visitUntagged(v, c, m, "register", n, word)
					} else {
						// Its value may be a copy of a register of the frame that
						// nothing has written, and no value (walkActiveStack):
						// one that names a place, though, is no old one, which
						// a collection clears. The handlers' tag word, 0's
						// reference, is such a copy: they have it in a register
						// that code they enter saves before it writes it.
						ref := heap.Ref(uint32(word))
						r.checkMapped(c, "register", n, word, heap.Value(word).IsHeapRef() && ref != 0 && !mir.IsSpillPoison(word), ref)
						v.VisitLoose(heap.Value(word))
					}
				}
			}
		}
	}
}

// ownGoMap reports whether the call of Go c describes (FrameMap, GoState) is
// one of the level whose window and operands' first c names. It is not in a
// run's context while Go has views of the levels past the run's own: the call
// is the top level's, whose view has it too, and the context names the run's
// level (jitLevelViewsWalk), whose own call its callee's record names. The
// context has no map then, but its GoState stays.
func (s *jitState) ownGoMap(c *abi.Context) bool {
	if s.viewRunsUp == 0 {
		return true
	}
	i := int(jitLevelOf(c).Index())
	return i >= len(s.viewRuns) || s.viewRuns[i].top <= i || i >= len(s.ssaCtxs) || s.ssaCtxs[i] != c
}

// visitUntagged visits the reference that a safepoint's map m says slot n of
// what holds without a tag (abi.UntagRef), of the level c is of, or none, 0.
func (r *Runtime) visitUntagged(v *heap.Visitor, c *abi.Context, m *abi.SafepointMap, what string, n int, word uint64) {
	ref := heap.Ref(abi.UntagRef(word, uint64(r.heap.Base())))
	r.checkMapped(c, what, n, word, word != 0, ref)
	if ref != 0 {
		v.VisitRef(ref)
	}
}

// checkMapped fails, in a heap that checks (heap.Checks' Poison), where word,
// what a safepoint's map says holds a reference, ref -- slot n of what, of
// the level c is of, nil where the level has no context of its own -- does
// not name an object: the map is wrong, or the code has let the object go.
// is says whether word is a reference at all, as a value need not be.
func (r *Runtime) checkMapped(c *abi.Context, what string, n int, word uint64, is bool, ref heap.Ref) {
	if !is || !r.heap.Poisons() {
		return
	}
	err := errors.New("no reference")
	if ref != 0 {
		if err = r.heap.CheckRef(ref); err == nil {
			return
		}
	}
	name := "a level's"
	if c != nil {
		if cl := r.jitCtxClosure(c); cl != nil {
			name = cl.fn.Name + "'s"
		}
	}
	at := ""
	if c != nil && c.FrameMap != 0 {
		st := (*abi.GoCallState)(nativePtr(&c.FrameMap))
		at = fmt.Sprintf(", at the call %#x of Go of pc %d", st.Op, st.PC)
	}
	panic(fmt.Sprintf("vm: %s %d of %s code%s holds %#x, which its map says is a reference: %v", what, n, name, at, word, err)) // noscript: err is the heap's
}

func visitRawRefWord(v *heap.Visitor, word uint64) {
	if word != 0 && word>>32 == 0 {
		v.VisitRef(heap.Ref(uint32(word)))
	}
}

func traceGenWord(v *heap.Visitor, w uint64) {
	if w > 1 {
		g := *(**generator)(unsafe.Pointer(&w))
		g.TracePayload(v)
	}
}

func traceGenCursorWord(v *heap.Visitor, w uint64) {
	if w != 0 {
		st := *(**iterState)(unsafe.Pointer(&w))
		st.trace(v)
	}
}

// jitPinCellsSlab pins a Go-heap []upvalue backing array, made to fill pool
// (nil for none), on jitState so Go's GC cannot reclaim it while active
// native frames hold pointers into it in LevelCells on the off-heap mmap
// ValueStack, nor while a block of it waits in the pool: the frame that takes
// it later is all that refers to it then. The list is gone through once it is
// twice as long as after the last time, 128 at least.
func (r *Runtime) jitPinCellsSlab(slab []upvalue, pool *abi.ObjectPool) {
	s := r.jit
	if s == nil || len(slab) == 0 {
		return
	}
	if len(s.cellsSlabs) >= max(cellsSlabsLeast, 2*s.cellsSlabsKept) {
		r.jitLetCellsSlabsGo()
	}
	s.cellsSlabs = append(s.cellsSlabs, cellsSlab{slab, pool})
}

// cellsSlabsLeast is how many slabs are kept without a look at them.
const cellsSlabsLeast = 128

// jitLetCellsSlabsGo lets go of the slabs that no active native frame refers
// to and no pool has a block of.
func (r *Runtime) jitLetCellsSlabsGo() {
	s := r.jit
	var live []uintptr
	pinned := func(l jitScanLevel) bool {
		if l.e == nil || l.e.code == nil {
			return true
		}
		f := l.e.code.Frame()
		if f == nil {
			return true
		}
		if si, ok := r.jitStackIndex(l.region); ok {
			if p := jitStackHeaderAt(r, si, f, abi.LevelCells); p != nil && *p != 0 {
				live = append(live, uintptr(*p))
			}
		}
		return true
	}
	r.jitScanLevels(pinned)
	r.jitWaiting(func(l jitScanLevel, _ *abi.CallState) { pinned(l) })
	for _, c := range s.ssaCtxs {
		if c.LevelCellsKeep != nil {
			live = append(live, uintptr(c.LevelCellsKeep))
		}
		if c.In != 0 {
			if p := c.Ins().Kept.Refs[abi.LevelCells]; p != nil {
				live = append(live, uintptr(p))
			}
		}
	}
	slices.Sort(live)
	kept := s.cellsSlabs[:0]
	for _, sl := range s.cellsSlabs {
		lo := uintptr(unsafe.Pointer(unsafe.SliceData(sl.cells)))
		hi := lo + uintptr(len(sl.cells))*unsafe.Sizeof(upvalue(0))
		i, _ := slices.BinarySearch(live, lo)
		keep := i < len(live) && live[i] < hi
		if !keep && sl.pool != nil {
			keep = slices.ContainsFunc(sl.pool.Objects[:sl.pool.Count], func(p unsafe.Pointer) bool {
				return uintptr(p) >= lo && uintptr(p) < hi
			})
		}
		if keep {
			kept = append(kept, sl)
		}
	}
	clear(s.cellsSlabs[len(kept):])
	s.cellsSlabs, s.cellsSlabsKept = kept, len(kept)
}

// cellsSlab is a backing array of cells' blocks, and the pool it was made to
// fill, if any.
type cellsSlab struct {
	cells []upvalue
	pool  *abi.ObjectPool
}

// jitCellsCheck, which the package's tests set, is told, at each collection,
// of the blocks of cells the active native frames' headers name.
var jitCellsCheck func(s *jitState, blocks []uintptr)

// jitKeptCheck, which the package's tests set, is told, at each collection,
// each context with a header an exit kept, which the collection reads.
var jitKeptCheck func(c *abi.Context)

func jitEntryCellsCount(e *jitRegEntry, cl *closure) int {
	if e != nil && e.p != nil {
		n := 0
		for _, captured := range e.p.Captured {
			if captured {
				n++
			}
		}
		return n
	}
	if cl != nil && cl.fn != nil {
		return jitCaptured(cl.fn)
	}
	return 0
}

// jitCellsAt are the cells of the captured bindings of a level whose code is
// e, or cl's where that is not known, at p, what its header names (abi.LevelCells),
// nil for none: 0 is one not made yet.
func jitCellsAt(p unsafe.Pointer, e *jitRegEntry, cl *closure) []upvalue {
	if p == nil {
		return nil
	}
	return unsafe.Slice((*upvalue)(p), jitEntryCellsCount(e, cl))
}

// jitExpandedWindows adds to at the windows of the levels whose headers their
// contexts keep (jitExpanded).
func (s *jitState) jitExpandedWindows(at []uintptr) []uintptr {
	for _, c := range s.ssaCtxs {
		if jitLevelOf(c).Code()&abi.CodeKept != 0 && jitExpanded(c, nil) {
			at = append(at, uintptr(jitLevelOf(c).Locals()))
		}
	}
	return at
}

func traceJITKeptHeader(r *Runtime, v *heap.Visitor, c *abi.Context, k *abi.HeaderKept) {
	var cl *closure
	if p := k.Refs[abi.LevelClosure]; p != nil {
		cl = (*closure)(p)
		traceClosure(cl, v)
	}
	e := r.jitCodeOf(c)
	for _, u := range jitCellsAt(k.Refs[abi.LevelCells], e, cl) {
		if u != 0 {
			v.VisitRef(heap.Ref(u))
		}
	}
	v.VisitValue(heap.Value(k.Nums[abi.LevelThisNum]))
	v.VisitValue(heap.Value(k.Nums[abi.LevelInstanceNum]))
	visitRawRefWord(v, k.Nums[abi.LevelNewTarget])
	visitRawRefWord(v, k.Nums[abi.LevelFunction])
	// LevelCallCallee is intentionally NOT traced here: traceJITActiveLevels
	// roots it only if its function object matches an active callee closure, so
	// a callee whose frame was given away by a tail call is not retained.
	if cl != nil && cl.fn != nil && cl.fn.Generator {
		traceGenWord(v, k.Nums[abi.LevelGenObject])
		traceGenCursorWord(v, k.Nums[abi.LevelGenCursor])
	}
}

// traceRunning visits what the code of e, which a level runs, names. A minor
// collection goes by what is listed of the code (jitYoung), running or not,
// and a major looks at each function's code once, however many levels run it:
// at a recursion of hundreds of levels, each had visited all that its code
// names again, at every collection.
func (s *jitState) traceRunning(v *heap.Visitor, e *jitRegEntry) {
	switch {
	case v.IsVerifying():
	case !v.IsMajor(), e.majorTraceGen == s.majorTraceGen:
		return
	}
	traceJITRegEntryStrong(s, v, e)
}

// traceJITActiveLevels walks every active native JIT frame across all runs and
// bridged stretches via their frame records, tracing Go-pointer header slots
// (LevelClosure, LevelCells), raw-Ref header slots (LevelNewTarget,
// LevelFunction, LevelCallCallee, LevelGenObject, LevelGenCursor), running code
// and entries. Their spills are traceActiveStack's.
func (r *Runtime) traceJITActiveLevels(v *heap.Visitor) {
	s := r.jit
	var activeClsBuf [32]*closure
	activeCls := activeClsBuf[:0]
	// The words that name functions these levels' calls found. Those of a
	// scan that a sweep follows are for that (sweepJITWeak): after any other a
	// level may leave, and its frame be another's.
	var calleesBuf [32]*uint64
	callees := calleesBuf[:0]
	var blocks []uintptr // for jitCellsCheck alone
	// expanded are the windows of the levels whose headers their contexts
	// keep, few of a deep stack's: looked for among the contexts at each
	// level, a collection's work grew with the square of the levels.
	var expandedBuf [32]uintptr
	expanded := s.jitExpandedWindows(expandedBuf[:0])
	for _, c := range s.ssaCtxs {
		if c != nil && c.In != 0 && c.Ins().Kept.Valid != 0 {
			k := &c.Ins().Kept
			if p := k.Refs[abi.LevelClosure]; p != nil {
				activeCls = append(activeCls, (*closure)(p))
			}
			if p := &k.Nums[abi.LevelCallCallee]; *p != 0 && *p>>32 == 0 {
				callees = append(callees, p)
			}
		}
	}
	level := func(l jitScanLevel) bool {
		if l.e == nil || l.e.code == nil {
			return true
		}
		s.traceRunning(v, l.e)
		f := l.e.code.Frame()
		if f != nil && !slices.Contains(expanded, l.window) {
			if si, ok := r.jitStackIndex(l.region); ok {
				var cl *closure
				if p := jitStackHeaderAt(r, si, f, abi.LevelClosure); p != nil {
					if cp := *(**closure)(unsafe.Pointer(p)); cp != nil {
						cl = cp
						activeCls = append(activeCls, cl)
						traceClosure(cl, v)
					}
				}
				if p := jitStackHeaderAt(r, si, f, abi.LevelCells); p != nil {
					if cp := *(*unsafe.Pointer)(unsafe.Pointer(p)); cp != nil {
						if jitCellsCheck != nil {
							blocks = append(blocks, uintptr(cp))
						}
						for _, u := range jitCellsAt(cp, l.e, cl) {
							if u != 0 {
								v.VisitRef(heap.Ref(u))
							}
						}
					}
				}
				for _, w := range [2]abi.LevelWord{
					abi.LevelNewTarget,
					abi.LevelFunction,
				} {
					if p := jitStackHeaderAt(r, si, f, w); p != nil {
						visitRawRefWord(v, *p)
					}
				}
				if p := jitStackHeaderAt(r, si, f, abi.LevelCallCallee); p != nil && *p != 0 && *p>>32 == 0 {
					callees = append(callees, p)
				}
				if cl != nil && cl.fn != nil && cl.fn.Generator {
					if p := jitStackHeaderAt(r, si, f, abi.LevelGenObject); p != nil {
						traceGenWord(v, *p)
					}
					if p := jitStackHeaderAt(r, si, f, abi.LevelGenCursor); p != nil {
						traceGenCursorWord(v, *p)
					}
				}
			}
		}
		return true
	}
	r.jitScanLevels(level)
	// The levels waiting for what Go finishes above them, which no record
	// leads the walk to.
	r.jitWaiting(func(l jitScanLevel, _ *abi.CallState) { level(l) })
	if jitCellsCheck != nil {
		jitCellsCheck(s, blocks)
	}
	// Root LevelCallCallee only when its function object still matches an
	// actively running callee closure: a callee whose frame was given away by
	// a tail call is no longer in activeCls and must be collectable. That a
	// closure runs does not say that this function does: those of a template
	// have one closure (sharedFunc). So a word must name none that has died,
	// whose memory would be marked, and what it held followed: once it is
	// known what lives, the words of the others are taken away
	// (sweepJITWeak).
	byAddress := func(a, b *closure) int {
		return cmp.Compare(uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(b)))
	}
	slices.SortFunc(activeCls, byAddress)
	runs := func(cl *closure) bool {
		_, ok := slices.BinarySearchFunc(activeCls, cl, byAddress)
		return ok && cl != nil
	}
	for _, p := range callees {
		if cl, twin := r.calleeClosures(Object(uint32(*p))); runs(cl) || runs(twin) {
			v.VisitRef(heap.Ref(uint32(*p)))
		}
	}
	if v.Sweeps() {
		s.calleeWords = append(s.calleeWords[:0], callees...)
	}
}

func trailingZeros32(x uint32) int {
	n := 0
	for x&1 == 0 {
		x >>= 1
		n++
	}
	return n
}

// jitStackRegion describes one active JIT level's pastStack region on r.stack
// for precise GC stack scanning in traceActiveStack.
type jitStackRegion struct {
	ri        int
	end       int
	snapEnd   int
	fr        *abi.ExitFrame
	sp        *abi.SafepointMap
	snapState *abi.GoCallState
	recRefs   int
	self      uint32
	// deadValues says the level's value slots, all inlined frames', hold
	// nothing: its native call is made from none of them. unlessMade is said
	// of a call made from one, whose slots hold what Go wrote as it made the
	// frames (jitMadeWindows), and nothing where it has not.
	deadValues, unlessMade bool
}

// traceActiveStack replaces conservative [0, top) ValueStack scanning when the
// JIT is enabled. For every active JIT level suspended at a native call or Go
// call safepoint, it skips dead spill slots (via SafepointMap), unused
// call-record slots, dead keep cells, number-only call records, level headers / frame
// records (traced precisely by traceJITActiveLevels), and active register
// snapshots (traced precisely via SafepointMap.RegMask / RawRefMask in
// traceJITContext). This prevents dead objects left in unwritten frame holes
// from pinning garbage across cycles and lets savingCall store full 64-bit
// register words directly without 32-bit half-slot splitting.
//
// Native code spills numbers and BigInts there as their bits, and saves its
// registers past its frame. A slot that a later frame has not written holds
// such a word still, which may have a reference's tag: a script chooses a
// NaN's bits. So in a runtime with the JIT only what a map says holds a
// reference is taken as one, and any other word as one that may be none
// (heap.Visitor's VisitLoose), as are the slots Go keeps a copy of.
func (r *Runtime) traceActiveStack(st *heap.ValueStack, v *heap.Visitor) {
	r.walkActiveStack(int(st.Top()), st.BasePtr(), !v.IsVerifying(), false, v.VisitLoose, func(m *abi.SafepointMap, slot int, word uint64) {
		r.visitUntagged(v, nil, m, "spill", slot, word)
	})
}

// meterActiveStack visits live Values on the active stack for the memory meter,
// skipping dead/raw JIT frame holes via the same region walk as traceActiveStack.
func (r *Runtime) meterActiveStack(m *memoryMeter) {
	top := r.stackTop
	m.total += int64(top) * valueSize
	if top == 0 || len(r.stack) == 0 {
		return
	}
	r.walkActiveStack(top, unsafe.Pointer(&r.stack[0]), false, true, func(hv heap.Value) {
		m.loose(Value(hv))
	}, func(_ *abi.SafepointMap, _ int, word uint64) {
		m.untagged(heap.Ref(abi.UntagRef(word, uint64(r.heap.Base()))))
	})
}

// walkActiveStack gives visit each slot below top but those that a map says
// hold no value: it may hold what is none (traceActiveStack). raw is given
// each that a map says holds a reference without a tag (abi.UntagRef).
func (r *Runtime) walkActiveStack(top int, base unsafe.Pointer, canClear, visitSnap bool, visit func(heap.Value), raw func(*abi.SafepointMap, int, uint64)) {
	s := r.jit
	if s == nil || top == 0 || (s.ctxTop == 0 && s.bridged == 0 && len(s.waits) == 0 && len(r.nativeCtxs) == 0) {
		for i := 0; i < top; i++ {
			visit(*(*heap.Value)(unsafe.Add(base, uintptr(i)*8)))
		}
		return
	}

	// Of a recursion thousands of levels deep these are half a megabyte, at
	// each collection: they are kept while they are of use.
	regions := s.stackRegions[:0]
	s.stackRegions = nil
	defer func() {
		if n := len(regions); cap(regions) <= max(4*n, 32) {
			clear(regions)
			s.stackRegions = regions[:0]
		}
	}()
	addRegion := func(region uintptr, e *jitRegEntry, sp *abi.SafepointMap, recRefs int, snapSt *abi.GoCallState, native *abi.CallState) {
		if e == nil || e.code == nil {
			return
		}
		fr := e.code.Frame()
		if fr == nil || fr.SnapAt <= 0 {
			return
		}
		ri, ok := r.jitStackIndex(region)
		if !ok || ri >= top {
			return
		}
		end := ri + int(fr.SnapAt)
		if end > top {
			end = top
		}
		snapEnd := end
		if snapSt != nil && snapSt.Saved && snapSt.Frame != nil && len(snapSt.Frame.Snapshot) > 0 {
			snapEnd = ri + int(fr.SnapAt) + len(snapSt.Frame.Snapshot) + 1
			if snapEnd > top {
				snapEnd = top
			}
		}
		if recRefs < 0 || recRefs > int(fr.RecRefs) {
			recRefs = int(fr.RecRefs)
		}
		regions = append(regions, jitStackRegion{
			ri:         ri,
			end:        end,
			snapEnd:    snapEnd,
			fr:         fr,
			sp:         sp,
			snapState:  snapSt,
			recRefs:    recRefs,
			self:       e.self,
			deadValues: native != nil && native.InlineN == 0 && fr.InlineOnly,
			unlessMade: native != nil && native.InlineN != 0 && fr.InlineOnly,
		})
	}

	if regRunWalkCheck != nil {
		sorted := s.regCalls.runsSorted
		regRunWalkCheck(s)
		defer func() { s.regCalls.runsSorted = sorted }()
	}
	r.jitRegLevelTops(func(t jitRegTop) bool {
		l := jitScanLevel{region: t.region, window: t.window, e: t.e}
		if c := t.ctx; c != nil {
			if (c.FrameMap != 0 || c.GoState != 0) && s.ownGoMap(c) {
				// Top level inside a Go call / builtin stub / poll (not ApplyExit):
				// HomesEnd, InlineCallsEnd, recNums, and Header/frameRecord are dead.
				var snapSt, st *abi.GoCallState
				if c.FrameMap != 0 {
					snapSt = (*abi.GoCallState)(nativePtr(&c.FrameMap))
					st = snapSt
				} else {
					st = (*abi.GoCallState)(nativePtr(&c.GoState))
				}
				addRegion(l.region, l.e, st.Safepoint, -1, snapSt, nil)
			}
		}
		at, begins := t.at, false
		for {
			wb, in := r.jitScanRecordAt(l)
			if !in {
				return true
			}
			// Down the runs as down the levels: asked of all of them at each
			// level, two thirds of a deep stack's walk had gone there.
			if begins, at = s.regRunDownTo(wb, at); begins {
				return true
			}
			w, ok := r.jitRegWalk(wb)
			if !ok {
				return true
			}
			if w.st != nil {
				addRegion(w.stack, w.e, w.st.Safepoint, int(w.st.RecRefs), nil, w.st)
			}
			l = jitScanLevel{region: w.stack, window: w.window, e: w.e}
		}
	})

	r.jitWaiting(func(l jitScanLevel, st *abi.CallState) {
		addRegion(l.region, l.e, st.Safepoint, int(st.RecRefs), nil, st)
	})

	if len(regions) == 0 {
		for i := 0; i < top; i++ {
			visit(*(*heap.Value)(unsafe.Add(base, uintptr(i)*8)))
		}
		return
	}

	// Each stretch's were found from its top down, thousands of a deep stack's,
	// and the stretches mostly from the outermost in: turned round, one by
	// one, they are in order.
	for i := 0; i < len(regions); {
		j := i + 1
		for j < len(regions) && regions[j].ri < regions[j-1].ri {
			j++
		}
		slices.Reverse(regions[i:j])
		i = j
	}
	byPlace := func(a, b jitStackRegion) int { return cmp.Compare(a.ri, b.ri) }
	if !slices.IsSortedFunc(regions, byPlace) {
		slices.SortStableFunc(regions, byPlace)
	}

	visitRange := func(lo, hi int) {
		if lo < 0 {
			lo = 0
		}
		if hi > top {
			hi = top
		}
		for i := lo; i < hi; i++ {
			visit(*(*heap.Value)(unsafe.Add(base, uintptr(i)*8)))
		}
	}

	clearDeadRefs := func(lo, hi int) {
		if !canClear {
			return
		}
		if lo < 0 {
			lo = 0
		}
		if hi > top {
			hi = top
		}
		for i := lo; i < hi; i++ {
			p := (*heap.Value)(unsafe.Add(base, uintptr(i)*8))
			if p.IsHeapRef() {
				*p = heap.Undefined
			}
		}
	}

	poisoned := r.heap.Poisons()
	pos := 0
	var made []int
	madeAsked := false
	for i := range regions {
		reg := &regions[i]
		if reg.ri < pos {
			// Unexpected overlap: fall back conservatively past pos.
			if reg.end > pos {
				visitRange(pos, reg.end)
				pos = reg.end
			}
			continue
		}
		if pos < reg.ri {
			visitRange(pos, reg.ri)
		}
		ri, end, fr := reg.ri, reg.end, reg.fr
		// 1. Operand and loop slots, 2. and those only an exit's or a made
		//    frame's values are in, all in [0, ValuesEnd). Go makes an
		//    inlined callee's frame there while the code waits for a call
		//    made from it, and script reads it: its arguments, its receiver,
		//    a stack trace.
		// A call outside an inlined frame leaves its slots unwritten, and
		// so does one from inside until Go makes the frames.
		// Tracing what an earlier frame left there can keep a removed
		// tree node and everything it ever comes to reach.
		dead := reg.deadValues
		if reg.unlessMade && s.showing == 0 {
			if !madeAsked {
				made, madeAsked = r.jitMadeWindows(), true
			}
			k, _ := slices.BinarySearch(made, ri)
			dead = k == len(made) || made[k] >= ri+int(fr.ValuesEnd)
		}
		if dead {
			clearDeadRefs(ri, min(ri+int(fr.ValuesEnd), end))
		} else {
			visitRange(ri, min(ri+int(fr.ValuesEnd), end))
		}
		// 3. RegHomes: [ValuesEnd, SpillBase).
		visitRange(ri+int(fr.ValuesEnd), min(ri+int(fr.SpillBase), end))
		// 4. Spills: [SpillBase, KeepBase), those its call's map names and no
		//    other: every call the code makes has a full one (mir's
		//    finishCalls). What such a slot holds may still be no value: the
		//    code copies the frame's registers to them, one that nothing has
		//    written too (TestJITSpillOfUnwrittenRegister).
		if reg.sp == nil {
			panic("vm: a frame of native code waits at a call with no map of what is live")
		}
		spillLo := ri + int(fr.SpillBase)
		for k := range min(ri+int(fr.KeepBase), end) - spillLo {
			p := (*heap.Value)(unsafe.Add(base, uintptr(spillLo+k)*8))
			if reg.sp.SpillLive(k) {
				if !reg.sp.SpillRaw(k) {
					if poisoned && uint64(*p) == mir.SpillPoison(uint64(reg.self), k) {
						panic(fmt.Sprintf("vm: a call's map names spill slot %d of code %d, which the code has not written", k, reg.self))
					}
					visit(*p)
				} else {
					raw(reg.sp, k, uint64(*p))
				}
			} else if canClear && p.IsHeapRef() {
				*p = heap.Undefined
			}
		}
		// 5. Keep cells: [KeepBase, RecordsBase), those the map names, past
		//    its spill slots. Another holds the word of a value read no more.
		keepLo, recLo := ri+int(fr.KeepBase), ri+int(fr.RecordsBase)
		for i := keepLo; i < min(recLo, end); i++ {
			if reg.sp.SpillLive(i - spillLo) {
				visitRange(i, i+1)
			} else {
				clearDeadRefs(i, i+1)
			}
		}
		// Active ref call records: [RecordsBase, RecordsBase + recRefs).
		recHi := min(recLo+reg.recRefs, end)
		visitRange(recLo, recHi)
		// 6. Skip and clear stale HeapRefs in unused recRefs and recNums:
		//    [RecordsBase + recRefs, HeaderBase).
		hdrLo := ri + int(fr.HeaderBase)
		clearDeadRefs(recHi, min(hdrLo, end))
		// 7. Trace level header and trailing frame-record slots [HeaderBase, SnapAt).
		//    Header words and native frame records hold tagged ints or Go pointers
		//    (ignored by VisitValue), while an interpreted caller's live registers
		//    may occupy untouched trailing slots when a leaf JIT callee runs inside
		//    the caller's stack extent (e.g. under QJS_NONATIVE=1).
		hdrHi := min(ri+int(fr.SnapAt), end)
		if hdrLo < hdrHi {
			visitRange(hdrLo, hdrHi)
		}
		// 8. Active register snapshot [SnapAt, snapEnd): traced precisely via
		//    SafepointMap in traceJITContext; skip raw 64-bit register words
		//    and the link word here, visiting the live registers only when
		//    called from meterActiveStack (visitSnap == true).
		if reg.snapEnd > end {
			if visitSnap && reg.snapState != nil {
				m := reg.snapState.Safepoint
				for mask := m.RegMask; mask != 0; mask &= mask - 1 {
					rn := trailingZeros32(mask)
					if word, ok := abi.SnapshotRead(unsafe.Add(base, uintptr(ri)*8), reg.snapState.Frame, rn, false); !ok {
						continue
					} else if m.RawRefMask&(1<<uint(rn)) != 0 {
						raw(m, rn, word)
					} else {
						visit(heap.Value(word))
					}
				}
			}
			pos = reg.snapEnd
		} else {
			pos = end
		}
	}
	if pos < top {
		visitRange(pos, top)
	}
}

// jitMadeWindows is where in the VM's stack the windows of the register frames
// that Go has made begin, in order: those of inlined frames among them, which
// it makes in the slots of the level they are inlined in and writes as it does
// (jitRegCallFrames; showing is not 0 meanwhile). A frame that is made no more
// may be among them, in the room of one put off, but none that is made is
// missing.
func (r *Runtime) jitMadeWindows() []int {
	s := r.jit
	made := s.madeWindows[:0]
	for i := range uint(r.frameDepth) {
		if i/frameBlockSize >= uint(len(r.frames)) {
			break
		}
		// Not by frameAt, which makes those put off.
		f := &r.frames[i/frameBlockSize][i%frameBlockSize]
		if f.regKind != 0 && f.cl != nil && f.cl.reg != nil {
			made = append(made, f.base-int(f.cl.reg.locals))
		}
	}
	slices.Sort(made)
	if s.madeWindows = made[:0]; cap(made) > max(4*len(made), 1024) {
		s.madeWindows = nil // a deep recursion's, which is over
	}
	return made
}

// jitMajorStarts is told that a major collection begins, which may read the
// roots many times (heap's stepMark).
func (r *Runtime) jitMajorStarts() {
	if s := r.jit; s != nil {
		s.majorTraceGen++
		s.young.major = s.majorTraceGen
	}
}

// jitApart reports whether cc has code that the cache does not, so that no look
// ahead at the cache comes to it (jitLookPart). A template is told of as it is
// given code (setJITReg).
func (cc *closureCode) jitApart() bool { return cc.jitReg != nil && !cc.jitReg.cached }

// jitCodeOfTemplate tells an open mark in steps that cc was given code, or came
// to its key, by which it has the code and the learning that an earlier template
// of its function left.
func (r *Runtime) jitCodeOfTemplate(cc *closureCode) {
	r.heap.NamesWeakly(heap.RecordTemplate, cc.recordID)
	if e := cc.jitReg; r.heap.Poisons() && e != nil && e.keep != nil && !slices.Equal(cc.names, e.keep.names) {
		panic("vm: a function's optimized code is given to a template whose names have other numbers than the code's")
	}
}

// traceJITFilled visits, in the last step of a mark in steps, the code, the
// learning and the pools that took anything since the mark was opened, which may
// have been at their functions before (traceFilledCaches).
func (r *Runtime) traceJITFilled(v *heap.Visitor, ask func(*shape)) {
	s := r.jit
	if s == nil {
		return
	}
	f := &s.young.filled
	for _, e := range f.entries {
		if e.keep == nil && e.parked == nil {
			continue // closed since
		}
		traceJITRegEntryStrong(s, v, e)
		if e.life != nil && e.life.jitLearned != nil {
			e.life.shapes(ask)
		}
	}
	for _, l := range f.learned {
		if !l.parked {
			traceJITLearnedStrong(s, v, l)
			l.shapes(ask)
		}
	}
	for _, pool := range f.pools {
		if rp := s.parkedPools[pool]; rp == nil || !rp.heapDead {
			traceObjectPool(s, v, pool)
		}
	}
}

// jitLook is a look ahead at the JIT's state, each function's by itself (heap's
// lookAhead): what it has still to be at and, once it is done, what it left to the
// last step, which passes by all else but what was given anything since (jitYoung's
// filled). In a program of ten thousand functions that is nearly all.
type jitLook struct {
	units []jitUnit
	pools []*abi.ObjectPool
	// done is the collection (majorTraceGen) whose look has been at everything.
	done uint64
	// made is what came under a key since the look began (unitMade), and again that
	// the last step is to go over everything all the same (lookAgain).
	made      []jitUnit
	again     bool
	left      []jitLeft
	leftPools []*abi.ObjectPool
}

// jitUnit names what the maps of the code, of what is parked and of the learning
// have by one key: which is asked for anew, since it may have changed.
type jitUnit struct {
	_   [0]func() // not comparable: no equality function (docs/optimizing.md)
	key jitKey
	of  uint8 // unitCode, unitParked or unitLearned
}

// jitLeft is a unit with the code and the learning a look found something in, which
// may be under its key no longer, but still some function's.
type jitLeft struct {
	jitUnit
	e *jitRegEntry
	l *jitEntry
}

const (
	unitCode = iota
	unitParked
	unitLearned
)

// lookAgain has the last step of an open mark go through everything: what was
// parked, or taken back, is under another key's list, or none, since a look.
func (s *jitState) lookAgain() { s.look.done, s.look.again = 0, true }

// unitMade tells an open mark in steps of code, or learning, that is under its key
// only now: what it names the last step hears of as of anything filled, but not
// whether its function and its realm still live, which nothing it names has to keep.
func (s *jitState) unitMade(key jitKey, of uint8) {
	if s.rt.heap.MarkOpen() {
		s.look.made = append(s.look.made, jitUnit{key: key, of: of})
	}
}

// leaves is what the look leaves to the last step, with what was made since.
func (k *jitLook) leaves(s *jitState) []jitLeft {
	for _, u := range k.made {
		k.left = append(k.left, s.leftOf(u))
	}
	k.made = nil
	return k.left
}

func (s *jitState) leftOf(u jitUnit) jitLeft {
	left := jitLeft{jitUnit: u, l: s.regLearned[u.key]}
	switch u.of {
	case unitCode:
		left.e = s.regCache[u.key]
	case unitParked:
		left.e = s.regParked[u.key]
	}
	return left
}

// jitLookPart looks at one of them and reports whether there are more; first
// begins the look.
func (r *Runtime) jitLookPart(_ *heap.Visitor, first bool) (more bool) {
	s := r.jit
	if s == nil {
		return false
	}
	k := &s.look
	if first {
		*k = jitLook{units: make([]jitUnit, 0, len(s.regCache)+len(s.regParked)+len(s.regLearned))}
		for key := range s.regCache {
			k.units = append(k.units, jitUnit{key: key, of: unitCode})
		}
		for key := range s.regParked {
			k.units = append(k.units, jitUnit{key: key, of: unitParked})
		}
		for key := range s.regLearned {
			k.units = append(k.units, jitUnit{key: key, of: unitLearned})
		}
		for pool := range s.parkedPools {
			k.pools = append(k.pools, pool)
		}
	}
	gen := s.majorTraceGen
	switch {
	case len(k.pools) != 0:
		pool := k.pools[len(k.pools)-1]
		k.pools = k.pools[:len(k.pools)-1]
		if rp := s.parkedPools[pool]; rp != nil && !rp.heapDead && s.askPool(pool, rp) == "" {
			rp.clean = gen
		} else {
			k.leftPools = append(k.leftPools, pool)
		}
	case len(k.units) != 0:
		u := k.units[len(k.units)-1]
		k.units = k.units[:len(k.units)-1]
		if !s.lookAtUnit(u, gen) {
			k.left = append(k.left, s.leftOf(u))
		}
	default:
		if k.units, k.pools = nil, nil; !k.again {
			k.done = gen
		}
		return false
	}
	return true
}

// lookAtUnit asks u's code, and what u learned, and reports whether the last step
// may pass by: all is clean, the function and its realm are alive, and the
// templates that the learning keeps are reached.
func (s *jitState) lookAtUnit(u jitUnit, gen uint64) bool {
	entry := func(e *jitRegEntry) bool {
		if e != nil && e.clean != gen && e.young == 0 && s.askEntry(e) == "" {
			e.clean = gen
		}
		return e != nil && e.clean == gen
	}
	learned := func(l *jitLearned) bool {
		if l != nil && l.clean != gen && l.young == 0 && !l.parked && s.askLearned(l) == "" {
			l.clean = gen
		}
		return l == nil || (l.clean == gen || l.parked) && s.keepsReached(l)
	}
	life := func(l *jitEntry) bool {
		ok := l == nil || learned(l.jitLearned)
		if l != nil {
			for _, e := range l.osr {
				ok = entry(e) && ok
			}
		}
		return ok
	}
	ok := false
	switch u.of {
	case unitCode:
		if e := s.regCache[u.key]; e != nil {
			ok = entry(e)
			ok = life(e.life) && ok
		}
	case unitParked:
		if e := s.regParked[u.key]; e != nil {
			ok = entry(e)
			ok = life(e.life) && ok && (e.parked == nil || s.keepsReached(e.parked.learned))
		}
	case unitLearned:
		if l := s.regLearned[u.key]; l != nil {
			ok = life(l)
		}
	}
	return ok && !u.key.gone() && s.realmLives(u.key.realm.Value())
}

// realmLives reports whether a mark that is ending has reached re.
func (s *jitState) realmLives(re *Realm) bool {
	return re != nil && !re.recordDead && (re.recordID == 0 || s.rt.heap.IsRecordReached(heap.RecordRealm, re.recordID))
}

// keptTemplates gives f the templates that l keeps (traceJITKeptTemplates) until f
// says no.
func (s *jitState) keptTemplates(l *jitLearned, f func(t *closure) bool) bool {
	if l == nil {
		return true
	}
	return l.templates(func(t *closure) bool { return !s.realmLives(t.realm) || f(t) })
}

// keepsReached reports whether the mark has reached all that l keeps.
func (s *jitState) keepsReached(l *jitLearned) bool {
	return s.keptTemplates(l, func(t *closure) bool {
		cc := t.closureCode
		return len(t.upvalues) == 0 && (cc == nil || cc.recordID != 0 && s.rt.heap.IsRecordReached(heap.RecordTemplate, cc.recordID))
	})
}

// checkJITSwept panics where something that a major collection leaves of the JIT's
// names what has died: the last step of a mark in steps has passed it by, and
// nobody told it.
func (s *jitState) checkJITSwept() {
	fail := func(what string, key jitKey, dead string) {
		name := ""
		if fn := key.Value(); fn != nil {
			name = fn.Name
		}
		panic(fmt.Sprintf("vm: a major collection leaves %s of %q with a name of what has died, %s", what, name, dead))
	}
	learned := func(key jitKey, l *jitLearned) {
		if l != nil && !l.parked {
			if dead := s.askLearned(l); dead != "" {
				fail("the learning", key, dead)
			}
		}
	}
	entry := func(key jitKey, e *jitRegEntry) {
		if e == nil || e.busy != 0 || e.parked != nil && e.parked.heapDead {
			return
		}
		// What parked code held Go's collector may free at any time.
		if dead := s.askEntry(e); dead != "" && (dead != heap.GoneBefore || e.parked == nil) {
			fail("the code", key, dead)
		}
	}
	life := func(key jitKey, l *jitEntry) {
		if l != nil {
			learned(key, l.jitLearned)
			for _, e := range l.osr {
				entry(key, e)
			}
		}
	}
	alive := func(key jitKey) {
		if !s.realmLives(key.realm.Value()) {
			fail("the code or the learning", key, "its realm")
		}
	}
	for _, cache := range [...]map[jitKey]*jitRegEntry{s.regCache, s.regParked} {
		for key, e := range cache {
			if e != nil && e.busy == 0 {
				alive(key)
				entry(key, e)
				life(key, e.life)
			}
		}
	}
	for key, l := range s.regLearned {
		alive(key)
		life(key, l)
	}
	for _, cl := range s.rt.templateTable {
		if cl != nil && cl.closureCode.jitApart() {
			e := cl.jitReg
			entry(e.key, e)
			life(e.key, e.life)
		}
	}
	for pool, rp := range s.parkedPools {
		if rp != nil && !rp.heapDead {
			if dead := s.askPool(pool, rp); dead != "" && dead != heap.GoneBefore {
				fail("a parked pool", jitKey{}, dead)
			}
		}
	}
}

// askEntry, askLearned and askPool ask what the sweep of a major collection does
// of e, of l and of a parked pool, whether it would let go of anything, and name
// the first.
func (s *jitState) ask(sweep func(isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool)) string {
	s.young.looking = true
	defer func() { s.young.looking = false }()
	return s.rt.heap.Ask(sweep)
}

func (s *jitState) askEntry(e *jitRegEntry) string {
	if e.busy != 0 || e.parked != nil && e.parked.heapDead {
		return "code that is in use, or dead"
	}
	other := false
	dead := s.ask(func(isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
		if e.parked != nil {
			sweepJITParkedMajor(s, e, isLive, isRecordLive)
			if e.parked.learned != nil {
				sweepJITLearnedWeakTargets(e.parked.learned, isLive)
			}
		} else if e.majorTraceGen != s.majorTraceGen {
			if other = jitRegKeepHasDead(e, isLive, isRecordLive); e.keep != nil {
				for _, pool := range e.keep.pools {
					sweepObjectPoolMajor(pool, isLive, isRecordLive)
				}
			}
		}
		sweepJITTargetsWeak(e, isLive)
	})
	if dead == "" && other {
		dead = heap.GoneBefore
	}
	return dead
}

func (s *jitState) askLearned(l *jitLearned) string {
	return s.ask(func(isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
		sweepJITLearnedMajor(l, isLive, isRecordLive)
		sweepJITLearnedWeak(l, true, isLive, isRecordLive)
	})
}

func (s *jitState) askPool(pool *abi.ObjectPool, rp *jitParked) string {
	other := false
	dead := s.ask(func(isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
		other = jitParkedSlotsDead(rp, isLive, isRecordLive) || jitPoolSourceHasDead(pool, isLive, isRecordLive)
		sweepObjectPoolMajor(pool, isLive, isRecordLive)
	})
	if dead == "" && other {
		dead = heap.GoneBefore
	}
	return dead
}

// checkJITClean panics where a look ahead found something of the JIT's clean that
// names what has died since: a write that listed nothing (took, entry).
func (s *jitState) checkJITClean() {
	fail := func(what string, key jitKey, dead string) {
		if dead != "" {
			name := ""
			if fn := key.Value(); fn != nil {
				name = fn.Name
			}
			panic(fmt.Sprintf("vm: %s of %q names what has died, %s, which it was given since a look ahead with no word to anyone", what, name, dead))
		}
	}
	gen := s.majorTraceGen
	learned := func(key jitKey, l *jitLearned) {
		if l != nil && l.clean == gen && !l.parked {
			fail("the learning", key, s.askLearned(l))
		}
	}
	entry := func(key jitKey, e *jitRegEntry) {
		if e == nil {
			return
		}
		if e.clean == gen && e.busy == 0 {
			if dead := s.askEntry(e); dead != heap.GoneBefore || e.parked == nil {
				// What parked code held Go's collector may free at any time.
				fail("the code", key, dead)
			}
		}
		if e.life != nil {
			learned(key, e.life.jitLearned)
		}
	}
	for key, e := range s.regCache {
		entry(key, e)
	}
	for key, e := range s.regParked {
		entry(key, e)
	}
	for key, l := range s.regLearned {
		if l != nil {
			learned(key, l.jitLearned)
			for _, e := range l.osr {
				entry(key, e)
			}
		}
	}
	for pool, rp := range s.parkedPools {
		if rp != nil && rp.clean == gen && !rp.heapDead {
			if dead := s.askPool(pool, rp); dead != heap.GoneBefore {
				fail("a parked pool", jitKey{}, dead)
			}
		}
	}
}

// unparkedNow lists e, code just put back as it was before it was parked, for an
// open mark in steps, which knows nothing of what it holds again.
func (s *jitState) unparkedNow(e *jitRegEntry, pools []*abi.ObjectPool) {
	s.lookAgain()
	if e.clean = 0; !s.rt.heap.MarkOpen() {
		return
	}
	s.young.entry(e)
	if e.life != nil && e.life.jitLearned != nil {
		e.life.took()
	}
	for _, pool := range pools {
		s.young.pool(pool)
	}
}

// holdNames keeps names, a template's, for code compiled of it, or being
// compiled, until letGoNames: the code has their numbers in it, and a number
// whose name a major collection finds dead is given to another name. Code is
// its function's and is run by templates made after the one it was compiled
// from has died, so that the names live as long as the code does, whether a
// template has them or not. The optimizing tier's code and the baseline
// tier's hold theirs alike.
func (s *jitState) holdNames(names []Atom) {
	t := s.rt.atoms
	base := t.baseLen()
	for _, a := range names {
		if t.keeps(uint32(a)) {
			continue
		}
		at := int(a - base)
		if at >= len(s.namesHeld) {
			s.namesHeld = append(s.namesHeld, make([]uint32, max(len(t.entries), at+1)-len(s.namesHeld))...)
		}
		s.namesHeld[at]++
	}
}

// letGoNames is for names, once each time they were held.
func (s *jitState) letGoNames(names []Atom) {
	t := s.rt.atoms
	base := t.baseLen()
	for _, a := range names {
		if t.keeps(uint32(a)) {
			continue
		}
		if s.namesHeld[a-base] == 0 && s.rt.heap.Poisons() {
			panic("vm: a name is let go of more often than code has held it")
		}
		s.namesHeld[a-base]--
	}
}

// letGoJobNames is letGoNames for each function of a baseline batch.
func (s *jitState) letGoJobNames(j *blJob) {
	for i := range j.ins {
		if u := j.ins[i].u; u != nil {
			s.letGoNames(u.names)
		}
	}
}

// visitHeldNames visits the names that code holds, for a major collection.
func (s *jitState) visitHeldNames(v *heap.Visitor) {
	base := s.rt.atoms.baseLen()
	for at, n := range s.namesHeld {
		if n != 0 {
			v.VisitAtom(uint32(base) + uint32(at))
		}
	}
}

// codeName is a name whose number compiled code has, as the number stood for
// it when the code was installed.
type codeName struct {
	_    [0]func() // nothing compares two
	atom Atom
	was  atomEntry
}

// jitNamesIn lists the names of the numbers that code made of f has in it
// (ssa.Func's Names), each once, but those no collection frees.
func (r *Runtime) jitNamesIn(f *ssa.Func) []Atom {
	var buf [64]Atom
	l := buf[:0]
	f.Names(func(key uint32) {
		if !r.atoms.keeps(key) {
			l = append(l, Atom(key))
		}
	})
	slices.Sort(l)
	return slices.Clone(slices.Compact(l))
}

// heldName reports whether installed code holds the name a (holdNames).
func (s *jitState) heldName(a Atom) bool {
	at := int(a - s.rt.atoms.baseLen())
	return s.rt.atoms.keeps(uint32(a)) || at < len(s.namesHeld) && s.namesHeld[at] != 0
}

// codeNamed adds the name of the number a to l.
func (r *Runtime) codeNamed(l []codeName, a Atom) []codeName {
	if r.atoms.keeps(uint32(a)) || slices.ContainsFunc(l, func(n codeName) bool { return n.atom == a }) {
		return l
	}
	return append(l, codeName{atom: a, was: *r.atoms.at(a)})
}

// checkCodeNames panics, in a heap with checks after a major collection has
// freed the names nobody has, where one whose number is in code that may run
// is not held (holdNames), is among them, or the number is another name's.
// Whose code it is it asks a weak pointer, which Go's collector may have wait,
// once it has found one.
func (r *Runtime) checkCodeNames() {
	s := r.jit
	if s == nil {
		return
	}
	dead := func(l []codeName) *codeName {
		for i := range l {
			n := &l[i]
			if is := r.atoms.at(n.atom); is.dead || is.name != n.was.name || is.sym != n.was.sym || !s.heldName(n.atom) {
				return n
			}
		}
		return nil
	}
	fail := func(tier string, fn *bytecode.Function, n *codeName) {
		is, name := r.atoms.at(n.atom), "a function that is gone"
		if fn != nil {
			name = fmt.Sprintf("%q", fn.Name)
		}
		panic(fmt.Sprintf("vm: the %s code of %s has the number %d for the name %q (a symbol: %v), which is held: %v, dead: %v, or now %q's (a symbol: %v)",
			tier, name, n.atom, n.was.name, n.was.sym != 0, s.heldName(n.atom), is.dead, is.name, is.sym != 0))
	}
	for k, u := range s.blCodes {
		if u.b == nil {
			continue
		}
		if n := dead(u.baked); n != nil {
			if c := k.Value(); c != nil { // or nothing runs it any more
				fail("baseline", c.fn, n)
			}
		}
	}
	code := func(e *jitRegEntry) *codeName {
		if e == nil || e.code == nil || e.keep == nil {
			return nil
		}
		return dead(e.keep.baked)
	}
	for k, e := range s.regCache {
		if n := code(e); n != nil {
			fail("optimized", k.Value(), n)
		}
	}
	for k, e := range s.regParked {
		if e.parked == nil || !e.parked.heapDead { // or it is let go of at its next use (jitParked's take)
			if n := code(e); n != nil {
				fail("optimized", k.Value(), n)
			}
		}
	}
	for _, e := range s.regRetired {
		if n := code(e); n != nil {
			fail("optimized", nil, n)
		}
	}
	for k, l := range s.regLearned {
		for _, e := range l.osr {
			if n := code(e); n != nil {
				fail("optimized", k.Value(), n)
			}
		}
	}
}

// traceJITRoots visits all strong JIT roots owned by r on every collection.
// A minor collection keeps what the code and what it learned name that is
// young, by the lists of what took it (jitYoung); a major traces only live
// template records and active running/in-flight code, so that unreachable
// code <-> heap cycles are reclaimed.
func (r *Runtime) traceJITRoots(v *heap.Visitor) {
	if r == nil {
		return
	}
	s := r.jit
	traceObjectPool(s, v, r.jitNumbers)
	if s == nil {
		return
	}
	if s.fillingPool != nil {
		traceObjectPool(s, v, s.fillingPool)
	}
	if s.charStrings != nil {
		for i := range s.charStrings {
			v.VisitValue(s.charStrings[i].HeapValue())
		}
	}
	if s.typeofCells != nil {
		for i := range s.typeofCells {
			v.VisitValue(s.typeofCells[i].HeapValue())
		}
	}
	for _, b := range s.builders {
		visitStrRef(v, b)
	}
	for i := range s.searchArgs {
		v.VisitValue(s.searchArgs[i].HeapValue())
	}
	v.VisitValue(s.lazyRecv.HeapValue())
	v.VisitValue(s.cmpResume.v.HeapValue())
	traceJITCmps(s, v)
	for _, ops := range s.calleeOpen {
		for _, u := range ops {
			if u != 0 {
				v.VisitRef(heap.Ref(u))
			}
		}
	}
	v.VisitValue(s.regPending.v.HeapValue())
	v.VisitValue(s.regPending.old.HeapValue())
	visitThrown(v, s.regPending.err)
	for i := range s.inLeft {
		v.VisitValue(s.inLeft[i].v.HeapValue())
		if s.inLeft[i].cell != nil {
			v.VisitValue(s.inLeft[i].cell.HeapValue())
		}
	}
	visitObjRef(v, s.ssaShared.charCodeAt)
	visitObjRef(v, s.ssaShared.strProto)
	if asksShared(v) {
		s.askSharedTables()
	}
	if s.copies != nil {
		for i := range s.copies {
			traceObjectPool(s, v, s.copies[i].pool)
		}
	}
	if s.roomPools != nil {
		for _, pool := range s.roomPools.pools {
			traceObjectPool(s, v, pool)
		}
	}
	if s.rx != nil && s.rx.inRefill {
		visitStrRef(v, s.rx.saveOut)
		visitObjRef(v, s.rx.saveArrObj)
		visitObjRef(v, s.rx.saveGrpObj)
		visitRawRefWord(v, uint64(s.rx.saveRec))
		visitRawRefWord(v, uint64(s.rx.saveSubj))
		visitRawRefWord(v, uint64(s.rx.saveArr))
		visitRawRefWord(v, uint64(s.rx.saveGrp))
	}
	if s.str != nil {
		visitStrRef(v, s.str.commaStr)
		visitStrRef(v, s.str.joinOut)
		for _, pool := range s.str.strPools {
			traceObjectPool(s, v, pool)
		}
		traceObjectPool(s, v, s.str.ropePool)
		traceObjectPool(s, v, s.str.slicePool)
	}
	traceClosure(s.entryFromCl, v)
	traceClosure(s.regGoCallee, v)
	traceClosure(s.regGoEntered, v)
	for i := range s.regNestLevels {
		lv := &s.regNestLevels[i]
		v.VisitValue(lv.this.HeapValue())
		for _, a := range lv.args {
			v.VisitValue(a.HeapValue())
		}
		visitObjRef(v, lv.called)
		visitObjRef(v, lv.class)
	}
	for i := range s.regLazyLevels {
		lv := &s.regLazyLevels[i]
		v.VisitValue(lv.this.HeapValue())
		for _, a := range lv.args {
			v.VisitValue(a.HeapValue())
		}
		visitObjRef(v, lv.called)
		visitObjRef(v, lv.class)
	}
	for _, u := range s.unwinds {
		if u == nil {
			continue
		}
		for i := range u.under {
			v.VisitLoose(u.under[i][0].HeapValue())
			v.VisitLoose(u.under[i][1].HeapValue())
		}
		for i := range u.levels {
			u.levels[i].trace(v)
		}
		if u.top {
			u.nested.l.trace(v)
		}
		if u.below != nil {
			u.below.trace(v)
		}
		// The top's record holds what the stack held where no caller
		// wrote it, and goes back there (jitUnwindTopEnd).
		for _, w := range u.rec {
			v.VisitLoose(w.HeapValue())
		}
	}
	// Active native execution contexts (including bridged contexts) and runtime context.
	traceJITContext(r, v, s.rtCtx)
	for _, c := range s.ssaCtxs {
		traceJITContext(r, v, c)
	}
	r.traceJITActiveLevels(v)
	if v.IsMajor() || v.IsVerifying() {
		s.visitHeldNames(v)
		// Active bridge entries pin their running jitRegEntry.
		for i := range s.bridges {
			if s.bridges[i].e != 0 {
				e := (*jitRegEntry)(nativePtr(&s.bridges[i].e))
				traceJITRegEntryStrong(s, v, e)
			}
		}
		// Retired entries still running on the stack or in regGiveHeld.
		for _, e := range s.regRetired {
			traceJITRegEntryStrong(s, v, e)
		}
		for _, e := range s.regGiveHeld {
			traceJITRegEntryStrong(s, v, e)
		}
	}
	// In-flight background compile jobs: ONLY read the immutable list
	// captured on the runtime goroutine before handover (zero data race with
	// background compile workers; TestHeapCompileJobRoots).
	for _, j := range s.regJobs {
		if j == nil {
			continue
		}
		traceClosure(j.cl, v)
		if j.realm != nil && j.realm.recordID != 0 {
			v.VisitRecord(heap.RecordRealm, j.realm.recordID)
		}
		if l := j.list; l != nil {
			for _, val := range l.refs {
				v.VisitValue(val.HeapValue())
			}
			for _, pool := range l.pools {
				traceObjectPool(s, v, pool)
			}
			for _, a := range l.names {
				v.VisitAtom(uint32(a))
			}
		}
	}
	// Synchronous builds in progress on the runtime's goroutine.
	for _, fbp := range s.regBuilds {
		if fbp != nil && *fbp != nil {
			traceJITFeedbackStrong(s, v, (*fbp).fb)
		}
	}
	switch {
	case v.IsMajor():
		// Only live templates and running code keep their code alive, so
		// that unreachable cycles of code and heap are reclaimed.
		s.traceHeldCode(v)
	case !v.IsVerifying():
		s.young.trace(s, v)
	default:
		// All that the lists above are to have had what is young of.
		for _, e := range s.regCache {
			traceJITRegEntryStrong(s, v, e)
		}
		for _, e := range s.regParked {
			traceJITRegEntryStrong(s, v, e)
		}
		for pool, rp := range s.parkedPools {
			if rp == nil || !rp.heapDead {
				traceObjectPool(s, v, pool)
			}
		}
		for _, l := range s.regLearned {
			if l != nil {
				traceJITLearnedStrong(s, v, l.jitLearned)
				for _, osr := range l.osr {
					if osr != nil {
						traceJITRegEntryStrong(s, v, osr)
					}
				}
			}
		}
	}
}

// traceJITKeptTemplates visits, at the end of a major collection, the code
// that calls learned (jitInline's tmpl) of functions the collection did not
// reach: between two runs of a program the host keeps nothing reaches them,
// the learning is what the next run's code is compiled from, and a call that
// forgot its callee's code would learn the next run's closure by its object,
// code compiled for that run alone. The learning keeps it for as long as the
// runtime keeps the learning (jitState's flush), but not in a realm that
// died, and keeps none of what the callee's own compiled code names
// (closureCode's traceJIT): that code may name the function that calls it,
// which would then never die.
func (r *Runtime) traceJITKeptTemplates(v *heap.Visitor, mark func()) {
	s := r.jit
	if s == nil {
		return
	}
	keep := func(l *jitLearned) {
		s.keptTemplates(l, func(t *closure) bool { traceClosure(t, v); return true })
	}
	entry := func(e *jitRegEntry) {
		if e == nil {
			return
		}
		if e.life != nil {
			keep(e.life.jitLearned)
		}
		if e.parked != nil {
			keep(e.parked.learned)
		}
	}
	unit := func(u jitUnit) {
		if !s.realmLives(u.key.realm.Value()) {
			return
		}
		switch u.of {
		case unitCode:
			entry(s.regCache[u.key])
		case unitParked:
			entry(s.regParked[u.key])
		case unitLearned:
			if l := s.regLearned[u.key]; l != nil {
				keep(l.jitLearned)
			}
		}
	}
	if s.look.done == s.majorTraceGen {
		for _, u := range s.look.leaves(s) {
			unit(u.jitUnit)
		}
		for _, e := range s.young.filled.entries {
			entry(e)
		}
		for _, l := range s.young.filled.learned {
			keep(l)
		}
	} else {
		realm, lives := weak.Pointer[Realm]{}, false // nearly always the one
		of := func(key jitKey) bool {
			if key.realm != realm {
				realm, lives = key.realm, s.realmLives(key.realm.Value())
			}
			return lives
		}
		for key, e := range s.regCache {
			if of(key) {
				entry(e)
			}
		}
		for key, e := range s.regParked {
			if of(key) {
				entry(e)
			}
		}
		for key, l := range s.regLearned {
			if l != nil && of(key) {
				keep(l.jitLearned)
			}
		}
	}
	s.tracingKept = true
	mark()
	s.tracingKept = false
}

// trace visits what l names itself: its arguments are its frame's.
func (l *jitRegLevel) trace(v *heap.Visitor) {
	v.VisitValue(l.this.HeapValue())
	visitObjRef(v, l.called)
	visitObjRef(v, l.class)
}

// traceHeld visits what the levels of u name, which Go goes on with one
// after the other (jitRegUnwindFrom).
func (u *jitUnwind) traceHeld(v *heap.Visitor) {
	for i := range u.levels {
		u.levels[i].trace(v)
	}
}

// traceJITCmps visits the hints of the comparisons' and operators' caches
// (jitCmpCache), the one thing of the heap they keep alive.
func traceJITCmps(s *jitState, v *heap.Visitor) {
	for _, w := range s.cmpCaches {
		if c := w.Value(); c != nil {
			v.VisitValue(heap.Value(c.hint))
		}
	}
}

// sweepJITCmps empties the operands of the comparisons' and operators'
// caches that name an object or a shape the collection found dead, and
// forgets the caches whose code is gone.
func sweepJITCmps(s *jitState, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	dead := func(x Value) bool { return x.IsHeapRef() && !isLive(x.HeapValue().Ref()) }
	kept := s.cmpCaches[:0]
	for _, w := range s.cmpCaches {
		c := w.Value()
		if c == nil {
			continue
		}
		kept = append(kept, w)
		if dead(c.valueOf) {
			// No operand's toString is called but past it (jitCmpToString).
			c.valueOf = 0
		}
		for _, p := range [2]*jitCmpOperand{&c.op0, &c.op1} {
			if dead(p.toPrim) || dead(p.method) || sweepJITDeadShape(p.none, isMajor, isRecordLive) ||
				sweepJITCacheDead(&p.sym, isMajor, isLive, isRecordLive) ||
				sweepJITCacheDead(&p.val, isMajor, isLive, isRecordLive) ||
				sweepJITCacheDead(&p.str, isMajor, isLive, isRecordLive) {
				*p = jitCmpOperand{}
			}
		}
	}
	clear(s.cmpCaches[len(kept):])
	s.cmpCaches = kept
}

// traceHeldCode visits, in a major collection, the code the cache could not
// close were it to let go of it (regClose): what a pin or a run is on, and
// what a compile of its function reads or replaces. The sweep drops code of
// which an object has died, and such code would stay among the retired,
// which the next collection visits, with that object's place in it.
func (s *jitState) traceHeldCode(v *heap.Visitor) {
	called := s.regCalledFns()
	held := func(e *jitRegEntry) {
		if e != nil && (e.pins != 0 || s.regInUseOf(e, called)) {
			traceJITRegEntryStrong(s, v, e)
		}
	}
	loops := func(l *jitEntry) {
		if l != nil {
			for _, e := range l.osr {
				held(e)
			}
		}
	}
	for _, e := range s.regCache {
		held(e)
		if e != nil {
			loops(e.life)
		}
	}
	for _, e := range s.regParked {
		if e != nil {
			loops(e.life)
		}
	}
	for _, l := range s.regLearned {
		loops(l)
	}
}

// megaEntryDead reports whether what e, an entry of the megamorphic cache,
// names is gone.
func megaEntryDead(e *abi.MegaEntry, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	far := e.Index & (abi.MegaFar | abi.MegaCell | abi.MegaNear | abi.MegaAbsent)
	if !isMajor {
		return far == abi.MegaFar|abi.MegaCell && !isLive(heap.Ref(e.Next))
	}
	dead := func(id uint32) bool { return !isRecordLive(heap.RecordShape, id) }
	if dead(e.Shape) {
		return true
	}
	switch {
	case far == 0:
		return false
	case far&abi.MegaNear != 0:
		return dead(uint32(e.Next>>32)) || !isLive(heap.Ref(uint32(e.Next)))
	case far&abi.MegaCell != 0:
		return far&abi.MegaAbsent == 0 && !isLive(heap.Ref(e.Next))
	}
	if e.Next != 0 {
		if next := megaAdded(e); next.recordDead || next.recordID != 0 && dead(next.recordID) {
			return true
		}
	}
	for _, id := range (*abi.MegaChain)(e.Chain) {
		if id == 0 {
			break
		}
		if dead(id) {
			return true
		}
	}
	return false
}

// megaAdded is the shape that an addition's entry gives its receivers.
func megaAdded(e *abi.MegaEntry) *shape { return *(**shape)(unsafe.Pointer(&e.Next)) }

// sweepJITWeak sweeps weak JIT caches (MegaCache, weak object guards, array
// room samples, and unreachable learned/cached entries on major GC).
func (r *Runtime) sweepJITWeak(isMajor bool, isLive func(heap.Ref) bool) {
	s := r.jit
	if s == nil {
		return
	}
	isRecordLive := func(heap.RecordTable, uint32) bool { return true }
	if isMajor && r.heap != nil {
		isRecordLive = r.heap.IsRecordLive
	}
	// Sweep megamorphic cache entries one of whose shapes died -- the
	// receiver's, a prototype's, or, for an addition, the one added to --
	// or whose prototype did: another shape is given its number, and another
	// object its place. A minor collection frees no shape, and does not look
	// at any.
	if s.mega != nil {
		for i := range s.mega {
			if e := &s.mega[i]; e.Shape != 0 && megaEntryDead(e, isMajor, isLive, isRecordLive) {
				*e = abi.MegaEntry{}
			}
		}
	} else if isMajor {
		// The one that a turn's end let go of, and a turn may take back.
		s.megaAwayClear()
	}
	// And the object spreads made by layouts one of which died.
	if s.copies != nil && isMajor {
		dead := func(sh *shape) bool {
			return sh != nil && (sh.recordDead || sh.recordID != 0 && !isRecordLive(heap.RecordShape, sh.recordID))
		}
		for i := range s.copies {
			if e := &s.copies[i]; e.src != nil && (dead(e.src) || dead(e.from) || dead(e.to)) {
				*e = jitCopyEntry{}
			}
		}
	}
	sweepJITCmps(s, isMajor, isLive, isRecordLive)
	// How the arrays of a realm that is gone iterate: its cells say unchanged for good.
	if it := &s.arrayIter; it.proto != 0 && (!isLive(heap.Ref(it.proto)) || !isLive(heap.Ref(it.nexts))) {
		*it = jitArrayIter{}
	}
	if isMajor {
		s.sweepWeakMajor(isLive, isRecordLive)
	} else {
		s.young.sweep(isLive, isRecordLive)
	}
	// The callers' words of functions that gave their frames away and died:
	// those traceJITActiveLevels has just met, at every level there is.
	for _, p := range s.calleeWords {
		if !isLive(heap.Ref(uint32(*p))) {
			*p = 0
		}
	}
	clear(s.calleeWords)
	s.calleeWords = s.calleeWords[:0]
	scrubJITContext(r, s.rtCtx, isLive)
	for _, c := range s.ssaCtxs {
		scrubJITContext(r, c, isLive)
	}
	if s.rx != nil && !s.rx.inRefill {
		s.rx.saveOut = 0
		s.rx.saveArrObj = 0
		s.rx.saveGrpObj = 0
		s.rx.saveRec = 0
		s.rx.saveSubj = 0
		s.rx.saveArr = 0
		s.rx.saveGrp = 0
	}
	if !isMajor && r.heap.MarkOpen() {
		s.young.handOn()
	}
	s.young.forget(s.fillingPool)
	if r.heap.Checked() {
		s.young.checkPools(isMajor)
	}
}

// jitCodeLost notes that code of l's function is gone and its learning stays, a
// collection having let go of the code, or parking of code that was invalid by then
// (regUnpark): the next run's code is made from it. It names the code of
// the functions the function calls (traceJITKeptTemplates), themselves among
// them where they recur, and nothing but the flush lets go of that.
func (l *jitEntry) jitCodeLost() {
	if l != nil {
		l.codeLost = true
	}
}

// sweepWeakMajor lets go, in the code and in what it learned, of what a major
// collection found dead, and of the code and the learning no template that
// lives leads to.
func (s *jitState) sweepWeakMajor(isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	for _, wp := range s.arrayRooms {
		sweepPoolSourceWeak(wp.Value(), isLive)
	}
	for _, wp := range s.arraySampled {
		sweepPoolSourceWeak(wp.Value(), isLive)
	}
	gen := s.majorTraceGen
	passes := s.look.done == gen // all but what is left, and what was filled
	if s.rt.heap.Poisons() {
		s.checkJITClean()
	}
	seesGC := s.seesCollections()
	realm, lives := weak.Pointer[Realm]{}, false // nearly always the one
	keyDead := func(key jitKey) bool {
		if key.realm != realm {
			re := key.realm.Value()
			realm, lives = key.realm, re != nil && !re.recordDead && (re.recordID == 0 || isRecordLive(heap.RecordRealm, re.recordID))
		}
		return !lives || seesGC && key.Value() == nil
	}
	code := func(key jitKey, e *jitRegEntry) {
		if e != nil && e.busy != 0 {
			return
		}
		if e == nil || keyDead(key) || (e.majorTraceGen != gen && e.clean != gen && jitRegKeepHasDead(e, isLive, isRecordLive)) {
			s.dropReg(key, e)
			if e != nil {
				e.life.jitCodeLost()
			}
			return
		}
		if e.majorTraceGen != gen {
			if e.keep != nil && e.clean != gen {
				// Empty any dead pre-allocated scratch Refs in untraced pools
				// while preserving the pool's live source for future refills.
				for _, pool := range e.keep.pools {
					sweepObjectPoolMajor(pool, isLive, isRecordLive)
				}
			}
			if e.life != nil {
				if e.life.majorTraceGen != gen {
					sweepJITLearnedMajor(e.life.jitLearned, isLive, isRecordLive)
				}
				e.life.osr = sweepJITOSRMajor(s, e.life.osr, gen, isLive, isRecordLive)
			}
		}
	}
	parked := func(key jitKey, e *jitRegEntry) {
		if e == nil || keyDead(key) {
			s.regUnparkFailed(key, e)
			return
		}
		if e.life != nil {
			if e.life.majorTraceGen != gen {
				sweepJITLearnedMajor(e.life.jitLearned, isLive, isRecordLive)
			}
			e.life.osr = sweepJITOSRMajor(s, e.life.osr, gen, isLive, isRecordLive)
		}
	}
	learned := func(key jitKey, l *jitEntry) {
		if l == nil || keyDead(key) {
			s.regDropLife(key, l)
			return
		}
		if l.majorTraceGen != gen {
			sweepJITLearnedMajor(l.jitLearned, isLive, isRecordLive)
		}
		if n := len(l.osr); n != 0 {
			if l.osr = sweepJITOSRMajor(s, l.osr, gen, isLive, isRecordLive); len(l.osr) < n {
				l.jitCodeLost()
			}
		}
	}
	parkedPool := func(pool *abi.ObjectPool, rp *jitParked) {
		if rp != nil && rp.clean == gen {
			return
		}
		if rp != nil && !rp.heapDead {
			if jitParkedSlotsDead(rp, isLive, isRecordLive) || jitPoolSourceHasDead(pool, isLive, isRecordLive) {
				rp.heapDead = true
			}
		}
		sweepObjectPoolMajor(pool, isLive, isRecordLive)
	}
	parkedWeak := func(e *jitRegEntry) {
		if e != nil && e.parked != nil && !e.parked.heapDead && e.clean != gen {
			sweepJITParkedMajor(s, e, isLive, isRecordLive)
			if !e.parked.heapDead && e.parked.learned != nil {
				sweepJITLearnedWeakTargets(e.parked.learned, isLive)
			}
		}
		sweepJITRegEntryWeak(e, gen, isLive, isRecordLive)
	}
	f := &s.young.filled
	if passes {
		for _, u := range s.look.leaves(s) {
			switch u.of {
			case unitCode:
				if e, ok := s.regCache[u.key]; ok {
					code(u.key, e)
				}
			case unitParked:
				if e, ok := s.regParked[u.key]; ok {
					parked(u.key, e)
				}
			case unitLearned:
				if l, ok := s.regLearned[u.key]; ok {
					learned(u.key, l)
				}
			}
		}
		// What was filled has been visited since (traceJITFilled): only what it
		// names weakly may have died.
		for _, l := range f.learned {
			if !l.parked {
				sweepJITLearnedWeak(l, true, isLive, isRecordLive)
			}
		}
		for _, u := range s.look.left {
			if u.l != nil {
				sweepJITLearnedWeak(u.l.jitLearned, true, isLive, isRecordLive)
			}
			sweepJITRegEntryWeak(u.e, gen, isLive, isRecordLive)
		}
	} else {
		for key, e := range s.regCache {
			code(key, e)
		}
		for key, e := range s.regParked {
			parked(key, e)
		}
		for key, l := range s.regLearned {
			learned(key, l)
		}
		for _, l := range s.regLearned {
			if l != nil {
				sweepJITLearnedWeak(l.jitLearned, true, isLive, isRecordLive)
			}
		}
		for _, e := range s.regCache {
			sweepJITRegEntryWeak(e, gen, isLive, isRecordLive)
		}
	}
	for _, l := range [...][]*jitRegEntry{s.regRetired, s.regGiveHeld} {
		for _, e := range l {
			sweepJITRegEntryWeak(e, gen, isLive, isRecordLive)
		}
	}
	for _, pool := range f.pools {
		if rp := s.parkedPools[pool]; rp == nil {
			sweepObjectPoolMajor(pool, isLive, isRecordLive)
		}
	}
	if passes {
		for _, pools := range [...][]*abi.ObjectPool{s.look.leftPools, f.pools} {
			for _, pool := range pools {
				if rp, ok := s.parkedPools[pool]; ok {
					parkedPool(pool, rp)
				}
			}
		}
		for _, u := range s.look.left {
			if u.of == unitParked {
				parkedWeak(s.regParked[u.key])
			}
		}
		for _, e := range f.entries {
			parkedWeak(e)
		}
	} else {
		for pool, rp := range s.parkedPools {
			parkedPool(pool, rp)
		}
		for _, e := range s.regParked {
			parkedWeak(e)
		}
	}
	if s.rt.heap.Poisons() {
		s.checkJITSwept()
	}
	s.look = jitLook{}
	clear(f.entries)
	clear(f.learned)
	clear(f.pools)
	f.entries, f.learned, f.pools = f.entries[:0], f.learned[:0], f.pools[:0]
}

// sweepJITParkedMinor lets go of what a minor collection found dead in e,
// parked, whose learned state's pointers parking holds places of
// (jitParked's slots): the code is dead with one of the objects it names,
// and only the calls' targets are written, anew.
func sweepJITParkedMinor(e *jitRegEntry, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	p := e.parked
	if p == nil || p.heapDead || p.learned == nil {
		return
	}
	if !jitLearnedHasDead(p.learned, false, isLive, isRecordLive, nil) {
		sweepJITLearnedWeakTargets(p.learned, isLive)
		return
	}
	p.heapDead = true
	if fb := e.keep; fb != nil {
		clear(fb.holders)
		clear(fb.cells)
		clear(fb.cellSlab)
	}
}

// jitRegKeepHasDead reports whether any engine-heap reference pinned in e.keep
// (or its pools' sources/objects) died during major GC. Used when an unparked
// entry in regCache was not reached via a live templateRecord during major GC
// (e.g. a kept host *bytecode.Function between runs): if all pinned targets
// survived, the entry remains valid; if any died, it must be dropped.
func jitRegKeepHasDead(e *jitRegEntry, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if e == nil || e.keep == nil {
		return false
	}
	fb := e.keep
	refAlive := func(o Object) bool {
		return o == 0 || o == absentHolder || isLive(heap.Ref(o))
	}
	valAlive := func(v Value) bool {
		hv := v.HeapValue()
		if hv.IsRecordNumber() {
			tbl, id := hv.Record()
			return isRecordLive(tbl, id)
		}
		if !hv.IsHeapRef() {
			return true
		}
		ref := hv.Ref()
		return ref == heap.Ref(absentHolder) || isLive(ref)
	}
	shapeAlive := func(sh *shape) bool {
		return !sh.dead(isRecordLive)
	}
	for _, o := range fb.holders {
		if !refAlive(o) {
			return true
		}
	}
	for _, cell := range fb.cells {
		if cell != nil && !valAlive(*cell) {
			return true
		}
	}
	for i := range fb.cellSlab {
		if !valAlive(fb.cellSlab[i]) {
			return true
		}
	}
	for _, sh := range fb.shapes {
		if !shapeAlive(sh) {
			return true
		}
	}
	if jitClosureDead(fb.cl, isLive, isRecordLive) {
		return true
	}
	for _, cl := range fb.inlined {
		if jitClosureDead(cl, isLive, isRecordLive) {
			return true
		}
	}
	for _, cl := range fb.regSeen {
		if jitClosureDead(cl, isLive, isRecordLive) {
			return true
		}
	}
	for _, cl := range fb.made {
		if jitClosureDead(cl, isLive, isRecordLive) {
			return true
		}
	}
	for _, cl := range fb.linked {
		if jitClosureDead(cl, isLive, isRecordLive) {
			return true
		}
	}
	for i := range fb.virtualRoots {
		if !shapeAlive(fb.virtualRoots[i].root) || !refAlive(fb.virtualRoots[i].proto) {
			return true
		}
	}
	for _, pool := range fb.pools {
		if pool == nil {
			continue
		}
		if pool.ProtoRef != 0 && !refAlive(Object(pool.ProtoRef)) {
			return true
		}
		if pool.Source != nil {
			src := (*jitPoolSource)(pool.Source)
			if !refAlive(src.ctor) || !valAlive(src.tmpl) || !refAlive(src.gen) ||
				(src.sharedOf != nil && (recordGone(src.sharedOf.recordDead, heap.RecordTemplate, src.sharedOf.recordID, isRecordLive) || int(src.sharedPC) >= len(src.sharedOf.ic) || !refAlive(src.sharedOf.ic[src.sharedPC].p1))) ||
				!shapeAlive(src.root) ||
				(src.realm != nil && recordGone(src.realm.recordDead, heap.RecordRealm, src.realm.recordID, isRecordLive)) {
				return true
			}
		}
	}
	return false
}

// recordGone reports whether a record that is dead, or has the number id in
// table, is not alive. It asks of a dead one too, by the number 0, which no
// record has: a look ahead takes note of it (heap's recordLook).
func recordGone(dead bool, table heap.RecordTable, id uint32, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if dead {
		id = 0
	}
	return (dead || id != 0) && !isRecordLive(table, id)
}

// jitClosureDead reports whether any engine-heap reference or tracked record
// reachable through cl (matching traceClosure) died during major GC.
func jitClosureDead(cl *closure, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if cl == nil {
		return false
	}
	if re := cl.realm; re != nil && recordGone(re.recordDead, heap.RecordRealm, re.recordID, isRecordLive) {
		return true
	}
	if cc := cl.closureCode; cc != nil {
		if recordGone(cc.recordDead, heap.RecordTemplate, cc.recordID, isRecordLive) {
			return true
		}
		if cl.closureCode.env != 0 && !isLive(heap.Ref(cl.closureCode.env)) {
			return true
		}
		for _, c := range cl.closureCode.consts {
			if tid := c.templateID(); tid != 0 {
				if !isRecordLive(heap.RecordTemplate, tid) {
					return true
				}
			} else if hv := c.HeapValue(); (hv.IsHeapRef() && !isLive(hv.Ref())) || (hv.IsRecordNumber() && !isRecordLive(hv.Record())) {
				return true
			}
		}
	}
	for _, u := range cl.upvalues {
		if u != 0 && !isLive(heap.Ref(u)) {
			return true
		}
	}
	return false
}

// jitParkedSlotsDead reports whether any Go pointer held weakly in p.slots
// (*shape, *closure, or collected Go object) died on the engine heap or Go heap.
func jitParkedSlotsDead(p *jitParked, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if p == nil {
		return false
	}
	for _, sl := range p.slots {
		ptr := sl.w.Value()
		if ptr == nil {
			return true
		}
		switch sl.kind {
		case jitParkSlotShape:
			sh := (*shape)(unsafe.Pointer(ptr))
			if sh.dead(isRecordLive) {
				return true
			}
		case jitParkSlotClosure:
			if jitClosureDead((*closure)(unsafe.Pointer(ptr)), isLive, isRecordLive) {
				return true
			}
		}
	}
	return false
}

// jitPoolSourceHasDead reports whether pool's proto or source references any
// dead engine-heap object, shape, or template.
func jitPoolSourceHasDead(pool *abi.ObjectPool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if pool == nil {
		return false
	}
	refAlive := func(o Object) bool {
		return o == 0 || o == absentHolder || isLive(heap.Ref(o))
	}
	valAlive := func(v Value) bool {
		hv := v.HeapValue()
		if hv.IsRecordNumber() {
			tbl, id := hv.Record()
			return isRecordLive(tbl, id)
		}
		if !hv.IsHeapRef() {
			return true
		}
		ref := hv.Ref()
		return ref == heap.Ref(absentHolder) || isLive(ref)
	}
	shapeAlive := func(sh *shape) bool {
		return !sh.dead(isRecordLive)
	}
	if pool.ProtoRef != 0 && !refAlive(Object(pool.ProtoRef)) {
		return true
	}
	if pool.Source != nil {
		src := (*jitPoolSource)(pool.Source)
		if !refAlive(src.ctor) || !valAlive(src.tmpl) || !refAlive(src.gen) ||
			(src.sharedOf != nil && (recordGone(src.sharedOf.recordDead, heap.RecordTemplate, src.sharedOf.recordID, isRecordLive) || int(src.sharedPC) >= len(src.sharedOf.ic) || !refAlive(src.sharedOf.ic[src.sharedPC].p1))) ||
			!shapeAlive(src.root) ||
			(src.realm != nil && recordGone(src.realm.recordDead, heap.RecordRealm, src.realm.recordID, isRecordLive)) {
			return true
		}
	}
	return false
}

// jitLearnedHasDead reports whether a parked jitLearned holds any dead
// engine-heap object, value, or record without mutating any slice backing
// pointers referenced by jitParked.slots. It does not ask of the caches but has.
func jitLearnedHasDead(l *jitLearned, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool, but []*propCache) bool {
	if l == nil {
		return false
	}
	if isMajor {
		if !l.templates(func(t *closure) bool { return !jitClosureDead(t, isLive, isRecordLive) }) {
			return true
		}
		for i := range l.literals {
			lit := &l.literals[i]
			if hv := lit.tmpl.HeapValue(); (hv.IsHeapRef() && !isLive(hv.Ref())) || (hv.IsRecordNumber() && !isRecordLive(hv.Record())) {
				return true
			}
		}
		for i := range l.genMakes {
			if l.genMakes[i].obj != 0 && !isLive(heap.Ref(l.genMakes[i].obj)) {
				return true
			}
		}
	}
	for i := range l.viaLeaves {
		if l.viaLeaves[i].obj != 0 && !isLive(heap.Ref(l.viaLeaves[i].obj)) {
			return true
		}
	}
	for i := range l.poly {
		p := &l.poly[i]
		for j := range p.cases {
			if sweepJITCacheDead(&p.cases[j], isMajor, isLive, isRecordLive) {
				return true
			}
		}
		for j := range p.reads {
			if sweepJITDeepReadDead(&p.reads[j], isMajor, isLive, isRecordLive) {
				return true
			}
		}
		for j := range p.adds {
			if sweepJITDeepAddDead(&p.adds[j], isMajor, isLive, isRecordLive) {
				return true
			}
		}
		for j := range p.accessors {
			if sweepJITAccessorDead(&p.accessors[j], isMajor, isLive, isRecordLive) {
				return true
			}
		}
		for j := range p.accessorFns {
			if sweepJITDeadObj(p.accessorFns[j].fn, isLive) {
				return true
			}
		}
		if isMajor {
			for j := range p.missed {
				if sweepJITDeadShape(p.missed[j].shape, true, isRecordLive) {
					return true
				}
			}
		}
	}
	for _, c := range l.regLitReads {
		if c == nil || slices.Contains(but, c) {
			continue
		}
		if sweepJITCacheDead(c, isMajor, isLive, isRecordLive) {
			return true
		}
		if c.poly != nil {
			for j := 0; j < int(c.poly.n); j++ {
				if sweepJITCacheDead(&c.poly.entries[j], isMajor, isLive, isRecordLive) {
					return true
				}
			}
		}
	}
	if isMajor {
		for _, sr := range l.stepResults {
			if sweepJITDeadShape(sr.shape, true, isRecordLive) {
				return true
			}
		}
	}
	return false
}

// sweepJITLearnedWeakTargets is what sweepJITLearnedWeak does of the calls a
// surviving parked jitLearned has learned.
func sweepJITLearnedWeakTargets(l *jitLearned, isLive func(heap.Ref) bool) {
	isLive32 := func(id uint32) bool { return isLive(heap.Ref(id)) }
	l.inlines = sweepJITLearnedCalls(l.inlines, isLive32, nil)
	l.nativeCalls = sweepJITLearnedCalls(l.nativeCalls, isLive32, nil)
	l.settling = sweepJITLearnedCalls(l.settling, isLive32, nil)
}

// The lists of a function's learning are taken by a snapshot by their
// headers, for the compile in the background to read
// (TestJITLearnedListsPersist): a sweep that finds something dead in one
// makes the list anew and leaves the old as it was.

// sweepJITLearnedCalls is list with what is dead of its calls let go of. A
// call whose template is gone, as gone says where it is not nil, has learned
// nothing any more, its code neither: it is dead (jitInline's), and no compile
// asks it for a closure.
func sweepJITLearnedCalls(list []jitInline, isLive func(uint32) bool, gone func(*jitTemplate) bool) []jitInline {
	made := false
	for i := range list {
		noTmpl := gone != nil && list[i].tmpl != nil && gone(list[i].tmpl)
		if !noTmpl && !list[i].holdsDead(isLive) {
			continue
		}
		if !made {
			list, made = slices.Clone(list), true
		}
		in := &list[i]
		if noTmpl {
			in.tmpl = nil
			in.cl.kill()
			in.cb.kill()
		}
		if in.obj.sweep(isLive) {
			in.cl.kill()
		} else {
			in.cl.sweep(isLive)
		}
		if in.cbObj.sweep(isLive) {
			in.cb.kill()
		} else {
			in.cb.sweep(isLive)
		}
		in.proto.sweep(isLive)
		in.parent.sweep(isLive)
	}
	return list
}

// holdsDead says a sweep of in finds something to let go of.
func (in *jitInline) holdsDead(isLive func(uint32) bool) bool {
	for _, w := range [...]jitWeakObj{in.obj, in.cbObj, in.proto, in.parent} {
		if w.obj != 0 && !isLive(uint32(w.obj)) {
			return true
		}
	}
	for _, w := range [...]*jitWeakClosure{&in.cl, &in.cb} {
		if w.at == 0 {
			continue
		}
		if was, now := w.p, *w; was != (weak.Pointer[closure]{}) {
			// sharecheck: one field before and after its own sweep, which only
			// empties it (TestJITLearnedClosureOfDeadCellLetGo).
			if now.sweep(isLive); now.p != was {
				return true
			}
		}
	}
	return false
}

// sweepJITViaLeaves is list without the leaves that are dead.
func sweepJITViaLeaves(list []jitViaLeaf, isLive func(heap.Ref) bool) []jitViaLeaf {
	dead := func(vl jitViaLeaf) bool { return !isLive(heap.Ref(vl.obj)) }
	if !slices.ContainsFunc(list, dead) {
		return list
	}
	return slices.DeleteFunc(slices.Clone(list), dead)
}

// sweepJITGenMakes lets go of the generators' functions that a major
// collection found dead, and of what their pools hold.
func sweepJITGenMakes(l *jitLearned, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	made := false
	for i := range l.genMakes {
		sweepObjectPoolMajor(l.genMakes[i].pool, isLive, isRecordLive)
		if o := l.genMakes[i].obj; o != 0 && !isLive(heap.Ref(o)) {
			if !made {
				l.genMakes, made = slices.Clone(l.genMakes), true
			}
			l.genMakes[i].obj = 0
		}
	}
}

// sweepJITParkedMajor checks whether any engine-heap object, shape, closure,
// cell, learned target, or parked pool pinned by parked entry e died during
// major GC. If any died, e.parked.heapDead is set so regUnpark will drop and
// recompile e.
func sweepJITParkedMajor(s *jitState, e *jitRegEntry, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	refAlive := func(o Object) bool {
		return o == 0 || o == absentHolder || isLive(heap.Ref(o))
	}
	valAlive := func(v Value) bool {
		hv := v.HeapValue()
		if hv.IsRecordNumber() {
			tbl, id := hv.Record()
			return isRecordLive(tbl, id)
		}
		if !hv.IsHeapRef() {
			return true
		}
		ref := hv.Ref()
		return ref == heap.Ref(absentHolder) || isLive(ref)
	}
	shapeAlive := func(sh *shape) bool {
		return !sh.dead(isRecordLive)
	}
	dead := jitParkedSlotsDead(e.parked, isLive, isRecordLive)
	if !dead {
		for _, pool := range e.parked.pools {
			if rp := s.parkedPools[pool]; rp != nil && rp.heapDead {
				dead = true
				break
			}
		}
	}
	if !dead && e.parked.learned != nil && jitLearnedHasDead(e.parked.learned, true, isLive, isRecordLive, nil) {
		dead = true
	}
	if fb := e.keep; fb != nil {
		if !dead {
			for _, o := range fb.holders {
				if !refAlive(o) {
					dead = true
					break
				}
			}
		}
		if !dead {
			for _, cell := range fb.cells {
				if cell != nil && !valAlive(*cell) {
					dead = true
					break
				}
			}
		}
		if !dead {
			for i := range fb.cellSlab {
				if !valAlive(fb.cellSlab[i]) {
					dead = true
					break
				}
			}
		}
		if !dead {
			for _, sh := range fb.shapes {
				if !shapeAlive(sh) {
					dead = true
					break
				}
			}
		}
		for _, pool := range fb.pools {
			if !dead {
				if rp := s.parkedPools[pool]; rp != nil && rp.heapDead {
					dead = true
				} else if jitPoolSourceHasDead(pool, isLive, isRecordLive) {
					dead = true
				}
			}
			sweepObjectPoolMajor(pool, isLive, isRecordLive)
		}
	}
	if dead && s.young.looking {
		isLive(0)
		return
	}
	if dead {
		e.parked.heapDead = true
		if fb := e.keep; fb != nil {
			clear(fb.holders)
			clear(fb.cells)
			clear(fb.cellSlab)
		}
	}
}

// sweepJITLearnedMajor sweeps dead engine-heap Refs from an untraced
// jitLearned structure after major GC so the next minor GC never visits a
// swept object.
func sweepJITLearnedMajor(l *jitLearned, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	if l == nil || l.lists != nil && l.clean == l.lists.major && !l.lists.looking {
		return
	}
	sweepObjectPoolMajor(l.cellsPool, isLive, isRecordLive)
	for i := range l.literals {
		lit := &l.literals[i]
		sweepObjectPoolMajor(lit.pool, isLive, isRecordLive)
		if hv := lit.tmpl.HeapValue(); (hv.IsHeapRef() && !isLive(hv.Ref())) || (hv.IsRecordNumber() && !isRecordLive(hv.Record())) {
			lit.tmpl = Undefined
		}
	}
	for i := range l.madePools {
		sweepObjectPoolMajor(l.madePools[i].pool, isLive, isRecordLive)
	}
	dead := func(cl *closure) bool {
		return cl == nil && !isRecordLive(heap.RecordTemplate, 0) || jitClosureDead(cl, isLive, isRecordLive)
	}
	made := false
	for i := range l.genSteps {
		if cls := l.genSteps[i].cls; slices.ContainsFunc(cls, dead) {
			if !made {
				l.genSteps, made = slices.Clone(l.genSteps), true
			}
			l.genSteps[i].cls = slices.DeleteFunc(slices.Clone(cls), dead)
		}
	}
	for i := range l.genResults {
		sweepObjectPoolMajor(l.genResults[i].pool, isLive, isRecordLive)
	}
	sweepJITGenMakes(l, isLive, isRecordLive)
	for i := range l.creates {
		sweepObjectPoolMajor(l.creates[i].pool, isLive, isRecordLive)
	}
	l.viaLeaves = sweepJITViaLeaves(l.viaLeaves, isLive)
	for i := range l.nativeCalls {
		sweepObjectPoolMajor(l.nativeCalls[i].pool, isLive, isRecordLive)
	}
	for i := range l.inlines {
		sweepObjectPoolMajor(l.inlines[i].pool, isLive, isRecordLive)
	}
	for i := range l.settling {
		sweepObjectPoolMajor(l.settling[i].pool, isLive, isRecordLive)
	}
}

// sweepJITOSRMajor drops untraced OSR entries whose pinned targets died during
// major GC and sweeps pre-allocated scratch Refs from surviving untraced OSR
// pools. A kept one lets go of the functions its code calls that died, as a
// function's entry does: a dead one's place is another object's before long.
func sweepJITOSRMajor(s *jitState, osr []*jitRegEntry, gen uint64, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) []*jitRegEntry {
	kept := osr[:0]
	for _, e := range osr {
		if e == nil {
			continue
		}
		if e.clean == gen {
			kept = append(kept, e)
			continue
		}
		if e.majorTraceGen == gen || e.busy != 0 {
			sweepJITTargetsWeak(e, isLive)
			kept = append(kept, e)
			continue
		}
		if jitRegKeepHasDead(e, isLive, isRecordLive) {
			s.regDropLoopCode(e)
			continue
		}
		if e.keep != nil {
			for _, pool := range e.keep.pools {
				sweepObjectPoolMajor(pool, isLive, isRecordLive)
			}
		}
		sweepJITTargetsWeak(e, isLive)
		kept = append(kept, e)
	}
	clear(osr[len(kept):])
	return kept
}

// scrubJITContext clears any dead engine-heap references left in transient
// fields of c (from finished calls or idle contexts) before the sweep phase
// poisons or reuses their memory, ensuring a future reuse of c never exposes
// stale dangling Refs to the collector.
func scrubJITContext(r *Runtime, c *abi.Context, isLive func(heap.Ref) bool) {
	if c == nil {
		return
	}
	scrubVal := func(p *uint64) {
		hv := heap.Value(*p)
		if hv.IsHeapRef() && hv.Ref() != heap.Ref(absentHolder) && !isLive(hv.Ref()) {
			*p = 0
		}
	}
	scrubRef := func(p *uint64) {
		if w := *p; w != 0 && w>>32 == 0 && w != uint64(absentHolder) && !isLive(heap.Ref(uint32(w))) {
			*p = 0
		}
	}
	scrubVal(&c.Ret)
	scrubVal(&c.RetValue.Num)
	scrubVal(&c.This.Num)
	scrubVal(&c.Instance.Num)
	scrubVal(&c.GenSent.Num)
	scrubRef(&c.NewTarget)
	scrubRef(&c.Function)
	held := jitCtxArgsHeld(c.Argc)
	for i := range held {
		scrubVal(&c.Args[i].Num)
	}
	r.jit.spendArgs(c.Args[held:])
	goHeld := 0
	if !r.jitContextIdle(c) {
		// As many as the collection visited (traceJITContext).
		goHeld = jitGoArgsHeld(r, c)
	}
	for i := goHeld; i < len(c.GoArgs); i++ {
		c.GoArgs[i].Num = r.jit.spentArg
	}
	if c.In != 0 {
		in := c.Ins()
		held := jitCtxArgsHeld(in.RootArgc)
		for i := range held {
			scrubVal(&in.RootArgs[i].Num)
		}
		r.jit.spendArgs(in.RootArgs[held:])
	}
}

// jitRefList is the list of what a compile handed to a worker names, for the
// collections meanwhile (jitRegJob's list). It is used again for later ones
// (jitRefLists): a compile's holds some hundreds of references.
type jitRefList struct {
	refs []Value
	// pools are the pools it names, by themselves: a collection that visited the
	// objects waiting in one, as it does refs, would make them old where they
	// wait, and the code, once installed, takes them for new (mir's isTold).
	// The compile may be all that has a pool still: its site's learning may
	// have come to another meanwhile.
	pools []*abi.ObjectPool
	// names are the names its sites have learned (jitFeedback's learned).
	names []Atom
	// seen is what was listed last at each place a reference hashes to, and
	// walked the structure whose references were, by its address: most are
	// named many times over, by the snapshot's caches, its lists and those of
	// each callee it looked at. What has lost its place is listed again, which
	// does no harm.
	seen   [512]Value
	walked [256]unsafe.Pointer
}

var jitRefLists = sync.Pool{New: func() any { return new(jitRefList) }}

func (l *jitRefList) add(v Value) {
	if at := &l.seen[uint64(v)*0x9E3779B97F4A7C15>>(64-9)]; *at != v {
		*at = v
		l.refs = append(l.refs, v)
	}
}

// met reports whether the structure at p has been walked, and notes it.
func (l *jitRefList) met(p unsafe.Pointer) bool {
	at := &l.walked[uint64(uintptr(p))*0x9E3779B97F4A7C15>>(64-8)]
	if *at == p {
		return true
	}
	*at = p
	return false
}

// refsDone gives back the list of what j names, once the collector no longer
// asks for it: j is none of the runtime's compiles under way (regJobs).
func (j *jitRegJob) refsDone() {
	if l := j.list; l != nil {
		j.list = nil
		clear(l.pools)
		l.pools = l.pools[:0]
		jitRefLists.Put(l)
	}
}

// collectRefs captures every engine-heap reference and record number named by
// j's closure, realm, entry, and snapshot into j's list on the runtime
// goroutine before handing j to a background worker (TestHeapCompileJobRoots).
func (j *jitRegJob) collectRefs() {
	if j == nil {
		return
	}
	l := jitRefLists.Get().(*jitRefList)
	l.refs, l.names, l.seen = l.refs[:0], l.names[:0], [512]Value{}
	defer clear(l.walked[:]) // it keeps none of them alive
	addVal := func(v Value) {
		hv := v.HeapValue()
		if (hv.IsHeapRef() && hv.Ref() != heap.Ref(absentHolder)) || hv.IsRecordNumber() {
			l.add(v)
		}
	}
	addObj := func(o Object) {
		if o != 0 && o != absentHolder {
			l.add(Obj(o))
		}
	}
	addStr := func(s String) {
		if s != 0 {
			l.add(Str(s))
		}
	}
	addSym := func(sym Symbol) {
		if sym != 0 {
			l.add(Sym(sym))
		}
	}
	addBig := func(b BigInt) {
		if b != 0 {
			l.add(Value(heapBigBits | uint64(b)))
		}
	}
	addRealm := func(re *Realm) {
		if re != nil && re.recordID != 0 {
			l.add(Value(heap.RecordValue(heap.RecordRealm, re.recordID)))
		}
	}
	addShape := func(sh *shape) {
		if sh != nil && sh.recordID != 0 {
			l.add(Value(heap.RecordValue(heap.RecordShape, sh.recordID)))
		}
	}
	addClosure := func(cl *closure) {
		if cl == nil || l.met(unsafe.Pointer(cl)) {
			return
		}
		addRealm(cl.realm)
		if cl.closureCode != nil {
			if id := cl.closureCode.recordID; id != 0 {
				l.add(templateValueID(id))
			}
			addObj(cl.closureCode.env)
			for _, c := range cl.closureCode.consts {
				addVal(c)
			}
		}
		for _, u := range cl.upvalues {
			if u != 0 {
				l.add(Value(heap.ObjectValue(heap.Ref(u))))
			}
		}
	}
	addPool := func(pool *abi.ObjectPool) {
		if pool == nil || l.met(unsafe.Pointer(pool)) {
			return
		}
		l.pools = append(l.pools, pool)
		if pool.ProtoRef != 0 {
			addObj(Object(pool.ProtoRef))
		}
		if pool.Source != nil {
			src := (*jitPoolSource)(pool.Source)
			addObj(src.ctor)
			addVal(src.tmpl)
			addObj(src.gen)
			addShape(src.root)
			if src.sharedOf != nil && int(src.sharedPC) < len(src.sharedOf.ic) {
				addObj(src.sharedOf.ic[src.sharedPC].p1)
			}
		}
	}
	addLists := func(sl *jitSnapLists) {
		if sl == nil {
			return
		}
		for _, o := range sl.holders {
			addObj(o)
		}
		for _, c := range sl.cells {
			if c != nil {
				addVal(*c)
			}
		}
		for _, pool := range sl.pools {
			addPool(pool)
		}
		for _, sh := range sl.shapes {
			addShape(sh)
		}
		for _, cl := range sl.inlined {
			addClosure(cl)
		}
		for _, cl := range sl.made {
			addClosure(cl)
		}
		for _, cl := range sl.linked {
			addClosure(cl)
		}
	}
	addFeedback := func(fb *jitFeedback) {
		if fb == nil || l.met(unsafe.Pointer(fb)) {
			return
		}
		l.names = append(l.names, fb.learned...)
		for _, o := range fb.holders {
			addObj(o)
		}
		for _, c := range fb.cells {
			if c != nil {
				addVal(*c)
			}
		}
		for _, pool := range fb.pools {
			addPool(pool)
		}
		for _, sh := range fb.shapes {
			addShape(sh)
		}
		for _, cl := range fb.inlined {
			addClosure(cl)
		}
		for _, cl := range fb.made {
			addClosure(cl)
		}
		for _, cl := range fb.linked {
			addClosure(cl)
		}
	}
	addInlineEntry := func(x *jitInline) {
		addObj(x.object())
		addObj(x.cbObj.get())
		addObj(x.typedProto())
		addObj(x.parentClass())
		addClosure(x.closure())
		addClosure(x.callback())
		addClosure((*closure)(x.tmpl))
		addPool(x.pool)
	}
	addCache := func(c *propCache) {
		if c == nil || c.poly == nil && c.p1 == 0 && (c.shape == nil || c.shape == noShape) && c.next == nil && (c.ownShape == nil || c.ownShape == noShape) {
			return
		}
		addShape(c.shape)
		addShape(c.ownShape)
		addShape(c.next)
		addShape(c.s1)
		addShape(c.s2)
		addObj(c.p1)
		addObj(c.p2)
		if c.poly != nil {
			for i := 0; i < int(c.poly.n); i++ {
				e := &c.poly.entries[i]
				addShape(e.shape)
				addShape(e.next)
				addShape(e.s1)
				addShape(e.s2)
				addObj(e.p1)
				addObj(e.p2)
			}
			if seen := c.poly.seen; seen != nil {
				for i := 0; i < int(seen.n); i++ {
					e := &seen.entries[i]
					addShape(e.shape)
					addShape(e.next)
					addShape(e.s1)
					addShape(e.s2)
					addObj(e.p1)
					addObj(e.p2)
				}
				for _, d := range seen.deep {
					addShape(d.from)
					addShape(d.next)
					addObj(d.proto)
				}
				for _, rd := range seen.reads {
					addShape(rd.shape)
					for _, o := range rd.up {
						addObj(o)
					}
					for _, sh := range rd.shapes {
						addShape(sh)
					}
				}
				for _, a := range seen.accessors {
					addShape(a.shape)
					addObj(a.fn)
					for _, o := range a.up {
						addObj(o)
					}
					for _, sh := range a.shapes {
						addShape(sh)
					}
				}
			}
		}
	}
	addCellAdd := func(ca *jitPropCellAdd) {
		addShape(ca.from)
		addShape(ca.next)
		addObj(ca.p1)
		addShape(ca.add.from)
		addShape(ca.add.next)
		for m := 0; m < int(ca.add.n); m++ {
			addObj(ca.add.up[m])
			addShape(ca.add.shapes[m])
		}
	}
	addClosureCopy := func(cc *jitClosureCopy) {
		if cc == nil || l.met(unsafe.Pointer(cc)) {
			return
		}
		for i := range cc.ic {
			addCache(&cc.ic[i])
		}
		for i := range cc.calls {
			rc := &cc.calls[i]
			addObj(rc.callee)
			addVal(rc.this)
			addShape(rc.protoShape)
			addClosure(rc.cl)
		}
		for i := range cc.callFB {
			fb := &cc.callFB[i]
			for k := 0; k < int(fb.n); k++ {
				fe := &fb.entries[k]
				addObj(fe.o)
				addClosure(fe.cl)
			}
		}
		for i := range cc.sites {
			st := &cc.sites[i]
			addObj(st.now)
			addClosure(st.cl)
			for _, sc := range st.seen {
				addObj(sc.o)
				addClosure(sc.cl)
			}
		}
	}
	addRealmCallees := func(rc *jitRealmCallees) {
		if rc == nil {
			return
		}
		addObj(rc.callFn)
		addObj(rc.parseInt)
		addObj(rc.bigToString)
		addObj(rc.randomFn)
		addObj(rc.powFn)
		addObj(rc.atan2Fn)
		addObj(rc.hypotFn)
		addVal(rc.charCodeAt)
		addVal(rc.fromCharCode)
		addVal(rc.substring)
		addVal(rc.slice)
		addVal(rc.substr)
		addVal(rc.charAt)
		for _, o := range rc.searches {
			addObj(o)
		}
	}
	addCallRealm := func(cr *jitCallRealm) {
		if cr == nil {
			return
		}
		addObj(cr.callFn)
		addObj(cr.applyFn)
		addObj(cr.arrayCtor)
		addObj(cr.global)
		addObj(cr.array)
		addObj(cr.genNextFn)
		addObj(cr.genIterFn)
		addRealm(cr.realm)
	}
	addSnapNode := func(node *jitSnapshot) {
		if node == nil || l.met(unsafe.Pointer(node)) {
			return
		}
		addFeedback(node.fb)
		for _, c := range node.d.consts.consts {
			addVal(c)
		}
		for s := range node.d.consts.strs {
			addStr(s)
		}
		for b := range node.d.consts.bigs {
			addBig(b)
		}
		for _, c := range node.d.closure.consts {
			addVal(c)
		}
		for _, lit := range node.d.closure.lits {
			addClosure(lit.tpl)
			addPool(lit.pool)
		}
		addPool(node.d.cells.pool)
		addPool(node.d.cells.made)
		addRealm(node.d.leaf.realm)
		addObj(node.d.leaf.strReplace)
		addObj(node.d.leaf.execFn)
		addObj(node.d.leaf.lit[0])
		addObj(node.d.leaf.lit[1])
		for _, cr := range node.d.leaf.creates {
			addObj(cr.fn)
		}
		for i := range node.d.prop.ic {
			addCache(&node.d.prop.ic[i])
		}
		for _, cp := range node.d.prop.lit {
			addCache(cp.c)
		}
		for _, cp := range node.d.prop.known {
			addCache(cp.c)
		}
		for i := range node.d.prop.poly {
			p := &node.d.prop.poly[i]
			for k := range p.cases {
				addCache(&p.cases[k])
			}
			for k := range p.reads {
				addShape(p.reads[k].shape)
				for _, o := range p.reads[k].up {
					addObj(o)
				}
				for _, sh := range p.reads[k].shapes {
					addShape(sh)
				}
			}
			for k := range p.adds {
				a := &p.adds[k]
				addShape(a.from)
				addShape(a.next)
				for m := 0; m < int(a.n); m++ {
					addObj(a.up[m])
					addShape(a.shapes[m])
				}
			}
			for k := range p.accessors {
				a := &p.accessors[k]
				addShape(a.shape)
				addObj(a.fn)
				addClosure((*closure)(a.tmpl))
				for _, o := range a.up {
					addObj(o)
				}
				for _, sh := range a.shapes {
					addShape(sh)
				}
			}
			for k := range p.accessorFns {
				addObj(p.accessorFns[k].fn)
				addClosure((*closure)(p.accessorFns[k].tmpl))
			}
			for k := range p.missed {
				addShape(p.missed[k].shape)
			}
		}
		for _, sym := range node.d.prop.syms {
			addSym(sym)
		}
		for i := range node.d.prop.cells {
			addCellAdd(&node.d.prop.cells[i])
		}
		for sh := range node.d.prop.unindex {
			addShape(sh)
		}
		for i := range node.d.kstore.ic {
			addCache(&node.d.kstore.ic[i])
		}
		for sh := range node.d.kstore.unindex {
			addShape(sh)
		}
		for i := range node.d.kstore.cells {
			addCellAdd(&node.d.kstore.cells[i])
		}
		addClosure(node.d.native.cl)
		addClosure(node.d.calls.cl)
		addClosureCopy(node.d.calls.cc)
		addRealmCallees(node.d.calls.realm)
		for o := range node.d.calls.fns {
			addObj(o)
		}
		tg := &node.d.calls.tg
		if tg.learned != nil && tg.learned.jitLearned != nil && !l.met(unsafe.Pointer(tg.learned.jitLearned)) {
			for i := range tg.learned.nativeCalls {
				addInlineEntry(&tg.learned.nativeCalls[i])
			}
			for i := range tg.learned.inlines {
				addInlineEntry(&tg.learned.inlines[i])
			}
		}
		for i := range tg.lateNative {
			addInlineEntry(&tg.lateNative[i])
		}
		for i := range tg.lateInline {
			addInlineEntry(&tg.lateInline[i])
		}
		for i := range tg.lits {
			addPool(tg.lits[i].pool)
		}
		for i := range tg.gens {
			for _, cl := range tg.gens[i].cls {
				addClosure(cl)
			}
			addPool(tg.gens[i].pool)
		}
		for i := range tg.genMakes {
			addObj(tg.genMakes[i].o)
			addPool(tg.genMakes[i].m.pool)
		}
		for i := range tg.supers {
			su := &tg.supers[i]
			addObj(su.p)
			addObj(su.skip)
			addClosure(su.of)
			addClosure(su.cl)
		}
		addObj(tg.protos.ap)
		addObj(tg.protos.op)
		addShape(tg.protos.apShape)
		addShape(tg.protos.opShape)
		for i := range tg.facts {
			addObj(tg.facts[i].k.o)
			addClosure(tg.facts[i].k.cl)
		}
		for i := range tg.regs {
			addClosure(tg.regs[i].cl)
			addObj(tg.regs[i].o)
		}
		for i := range tg.sites {
			st := &tg.sites[i]
			addObj(st.now)
			addClosure(st.cl)
			for _, sc := range st.seen {
				addObj(sc.o)
				addClosure(sc.cl)
			}
		}
		addCallRealm(tg.realm)
		for i := range tg.constructs {
			ct := &tg.constructs[i]
			addObj(ct.o)
			addClosure(ct.c.cl)
			addObj(ct.c.parent)
		}
		for i := range tg.rooms {
			addPool(tg.rooms[i].pool)
		}
		for i := range node.d.inline.loops {
			lf := &node.d.inline.loops[i]
			addObj(lf.obj)
			addObj(lf.proto)
		}
		for i := range node.d.inline.keptTargets {
			kt := &node.d.inline.keptTargets[i]
			addObj(kt.obj)
			addClosure(kt.cl)
		}
		addLists(node.d.inline.keptLists)
		for v, cl := range node.d.inline.templates {
			addVal(v)
			addClosure(cl)
		}
	}
	addClosure(j.cl)
	addRealm(j.realm)
	if j.e != nil {
		addFeedback(j.e.keep)
	}
	if j.rf != nil && j.rf.fb != nil && (j.e == nil || j.rf.fb != j.e.keep) {
		addFeedback(j.rf.fb)
	}
	if j.snap != nil && j.snap.s != nil {
		sn := j.snap.s
		if sn.jitSnapRoot != nil {
			for o := range sn.chains {
				addObj(o)
			}
			for o, p := range sn.protoNow {
				addObj(o)
				addShape(p.shape)
				for _, v := range p.methods {
					addVal(v)
				}
			}
			for sh := range sn.inside {
				addShape(sh)
			}
			addLists(&sn.gained)
			for _, pool := range sn.pools {
				addPool(pool)
			}
			addRealmCallees(&sn.realmFns)
			addCallRealm(&sn.callRealm)
			addObj(sn.strMatch)
			addObj(sn.strSplit)
			addObj(sn.strSearch)
			addObj(sn.strReplaceAll)
			addObj(sn.arrJoin)
			for i := range sn.copied {
				addClosure(sn.copied[i].cl)
				addClosureCopy(sn.copied[i].c)
			}
			for cl, cc := range sn.copies {
				addClosure(cl)
				addClosureCopy(cc)
			}
			if sn.walk != nil {
				addVal(sn.walk.global)
				for i := range sn.walk.found {
					addObj(sn.walk.found[i].obj)
					addClosure(sn.walk.found[i].cl)
				}
				for _, n := range sn.walk.nodes {
					if n == nil {
						continue
					}
					addClosure(n.cl)
					for _, fa := range n.notForwarded {
						addObj(fa.ctor)
					}
					n.callees(func(x *jitWalkCallee) {
						addObj(x.callee)
						addSnapNode(x.s)
					})
				}
				for _, n := range sn.walk.order {
					if n == nil {
						continue
					}
					addClosure(n.cl)
					n.callees(func(x *jitWalkCallee) {
						addObj(x.callee)
						addSnapNode(x.s)
					})
				}
				for cl := range sn.walk.counts {
					addClosure(cl)
				}
			}
			addSnapNode(sn)
			for _, node := range sn.nodes {
				addSnapNode(node)
			}
			for k, c := range sn.callees {
				addClosure(k.cl)
				addObj(k.ctor)
				addObj(k.callee)
				addSnapNode(c)
			}
		}
	}
	j.list = l
}

// jitWindows returns what tells whether a frame, its window at wb, is one of
// optimized code's -- a level's, or one inlined in a level's code -- and
// whether every level was found.
func (r *Runtime) jitWindows() (native func(f *frame, wb int) bool, ok bool) {
	s := r.jit
	if s == nil {
		return func(*frame, int) bool { return false }, true
	}
	var spans [][2]int
	ok = true
	level := func(l jitScanLevel) bool {
		if l.e == nil || l.e.code == nil || l.e.code.Frame() == nil {
			ok = false
			return false
		}
		if at, in := r.jitStackIndex(l.region); in {
			end := at + int(l.e.code.Frame().SnapAt)
			if wb, in := r.jitScanRecordAt(l); in {
				at = min(at, wb)
			}
			spans = append(spans, [2]int{at, end})
		}
		return true
	}
	r.jitScanLevels(level)
	r.jitWaiting(func(l jitScanLevel, _ *abi.CallState) { level(l) })
	return func(f *frame, wb int) bool {
		for i := range s.regRuns {
			if s.regRuns[i].f == f {
				return true
			}
		}
		if slices.Contains(s.regLazyFrames, f) || slices.Contains(s.regNestFrames, f) {
			return true
		}
		return slices.ContainsFunc(spans, func(x [2]int) bool { return x[0] <= wb && wb < x[1] })
	}, ok
}

// abi's description of the forms of strings is package heap's.
const (
	_ = -uint(abi.StrKindThin ^ uint(heap.KindThinString))
	_ = -uint(abi.StrKindExtern ^ uint(heap.KindExternString))
	_ = -uint(abi.StrKindSlice ^ uint(heap.KindSliceString))
	_ = -uint(abi.StrFlagASCII ^ uint(heap.StrFlagASCII))
	_ = -uint(abi.StrThinTo ^ unsafe.Offsetof(heap.ConsStringObj{}.Left))
	_ = -uint(abi.StrSliceParent ^ unsafe.Offsetof(heap.SliceStringObj{}.Parent))
	_ = -uint(abi.StrSliceUnits ^ unsafe.Offsetof(heap.SliceStringObj{}.Units16))
	_ = -uint(abi.StrSliceByteOffset ^ unsafe.Offsetof(heap.SliceStringObj{}.ByteOffset))
	_ = -uint(abi.StrSliceUnitOffset ^ unsafe.Offsetof(heap.SliceStringObj{}.UnitOffset))
	_ = -uint(abi.StrExternData ^ unsafe.Offsetof(heap.ExternStringObj{}.DataPtr))
	_ = -uint(abi.StrExternUnits ^ unsafe.Offsetof(heap.ExternStringObj{}.Units16))
)

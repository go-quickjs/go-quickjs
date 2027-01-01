//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"slices"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitYoung lists the JIT's state that may name a young object: what a minor
// collection looks at of it, since a minor frees young objects alone and
// leaves what survives it old. The state is Go's, kept by the function's key
// (regCache, regParked, regLearned) and no old object's field, so no write
// barrier sees what is stored there: the store lists it here instead -- code
// as it is installed or parked, what a function learned as it takes a
// reference (jitLearned's took), a pool as it is filled or given an object
// back. Walking all of it in place of these lists, a minor's work had grown
// with the functions compiled: a program of thousands had it look at some
// twenty-six thousand references, nearly none of them young.
//
// A major goes by the templates that live, and starts the lists anew as a
// minor does (sweepJITWeak). A heap that poisons what it frees walks all of
// it before each minor (of a large program's, some: checksAll), where a young
// object in what is not listed is a panic (checkJITListed), and a verifying walk (heap's VerifyMinor) visits all of
// it as well.
type jitYoung struct {
	entries []*jitRegEntry
	learned []*jitLearned
	pools   []*abi.ObjectPool
	// filled is what has been listed since a mark in steps was opened, which
	// each minor collection hands on (filledCaches).
	filled struct {
		entries []*jitRegEntry
		learned []*jitLearned
		pools   []*abi.ObjectPool
	}
	// looking is that a look ahead asks what a sweep would do, which writes
	// nothing (jitState's ask).
	looking bool
	// looked counts what the collections looked at of the JIT's -- a minor
	// one what is listed here, any the code with all its function learned
	// (traceJITRegEntryStrong) -- for tests.
	looked uint64
	// major numbers the major collections (jitState's majorTraceGen), and
	// swept counts, for tests, the times one swept what a function learned.
	major, swept uint64
	// probe is told each pool of the walk under way, checkJITListed's, in
	// place of visiting it.
	probe func(*abi.ObjectPool)
	// all is every pool there is that was given objects, of a heap that is checked
	// (checkPools).
	all map[weak.Pointer[abi.ObjectPool]]struct{}
}

// took lists l for the next minor collection, as it takes a reference to an
// object, a closure or a pool, weak or not. What a compile in the background
// learns in is a copy, listed nowhere (jitLearnedCopy).
func (l *jitLearned) took() {
	l.clean = 0
	if y := l.lists; y != nil && l.young == 0 {
		y.learned = append(y.learned, l)
		l.young = int32(len(y.learned))
	}
}

// dropped takes l, let go of, off the list, which had kept it, and what it
// holds of Go's, until the next collection.
func (l *jitLearned) dropped() {
	if l != nil && l.young != 0 {
		l.lists.learned[l.young-1], l.young = nil, 0
	}
}

// entry lists e, code installed, with the objects its keep names, or parked.
func (y *jitYoung) entry(e *jitRegEntry) {
	e.clean = 0
	if e.young == 0 {
		y.entries = append(y.entries, e)
		e.young = int32(len(y.entries))
	}
}

// closed takes e, whose code is closed, off the list, as dropped does.
func (y *jitYoung) closed(e *jitRegEntry) {
	if e.young != 0 {
		y.entries[e.young-1], e.young = nil, 0
	}
}

// pool lists pool, given objects.
func (y *jitYoung) pool(pool *abi.ObjectPool) {
	if !pool.Listed {
		pool.Listed = true
		y.pools = append(y.pools, pool)
		if y.all != nil {
			y.all[weak.Make(pool)] = struct{}{}
		}
	}
}

// fill begins a filling of pool, which a collection meanwhile keeps the
// objects of, and returns the pool a filling was under way of, for filled.
func (s *jitState) fill(pool *abi.ObjectPool) *abi.ObjectPool {
	prev := s.fillingPool
	s.fillingPool = pool
	s.young.pool(pool)
	return prev
}

// filled ends the filling fill began: the pool is listed anew, a collection
// meanwhile having emptied the lists.
func (s *jitState) filled(prev *abi.ObjectPool) {
	pool := s.fillingPool
	s.young.pool(pool)
	if prev != pool { // no filling within one of its own
		pool.Filled = uint16(min(uint64(pool.Filled)+pool.Count, math.MaxUint16))
	}
	s.fillingPool = prev
}

// trace visits what is listed, in a minor collection.
func (y *jitYoung) trace(s *jitState, v *heap.Visitor) {
	y.looked += uint64(len(y.entries) + len(y.learned) + len(y.pools))
	for _, e := range y.entries {
		if e != nil {
			traceJITRegEntryOwn(s, v, e)
		}
	}
	for _, l := range y.learned {
		if l != nil && !l.parked {
			traceJITLearnedStrong(s, v, l)
		}
	}
	for _, pool := range y.pools {
		if rp := s.parkedPools[pool]; rp == nil || !rp.heapDead {
			traceObjectPool(s, v, pool)
		}
	}
}

// sweep lets go, in what is listed, of what a minor collection found dead.
// The pools' samples it visits with the pools: none has died.
func (y *jitYoung) sweep(isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	for _, l := range y.learned {
		if l != nil && !l.parked {
			sweepJITLearnedWeak(l, false, isLive, isRecordLive)
		}
	}
	for _, e := range y.entries {
		if e != nil {
			sweepJITParkedMinor(e, isLive, isRecordLive)
			sweepJITTargetsWeak(e, isLive)
		}
	}
}

// handOn has what is listed looked at again by the last step of the open mark in
// steps, in a minor collection, which forgets it.
func (y *jitYoung) handOn() {
	f := &y.filled
	for _, e := range y.entries {
		if e != nil {
			f.entries = append(f.entries, e)
		}
	}
	for _, l := range y.learned {
		if l != nil {
			f.learned = append(f.learned, l)
		}
	}
	f.pools = append(f.pools, y.pools...)
}

// forget empties the lists, once a collection has looked at what they name, and
// the pools, but for filling, under way: a major collection comes only to those
// of what is alive, and code kept all the same, or a compile, may still have
// one. Native code takes what is in a pool for new (mir's isTold), and what has
// been through a collection is old, or dead.
func (y *jitYoung) forget(filling *abi.ObjectPool) {
	for _, e := range y.entries {
		if e != nil {
			e.young = 0
		}
	}
	for _, l := range y.learned {
		if l != nil {
			l.young = 0
		}
	}
	clear(y.entries)
	clear(y.learned)
	for i, pool := range y.pools {
		if pool.Count != 0 && pool != filling && !poolKeeps(pool) {
			drainPool(pool)
		}
		pool.Listed, y.pools[i] = false, nil
	}
	y.entries, y.learned, y.pools = y.entries[:0], y.learned[:0], y.pools[:0]
}

// knowPools has y know every pool from now on, for checkPools.
func (y *jitYoung) knowPools() { y.all = map[weak.Pointer[abi.ObjectPool]]struct{}{} }

// checkPools panics where a collection leaves a pool with objects in it: given
// them with no word to the lists (pool), or in the middle of a filling, where no
// collection begins. One that keeps its objects (poolKeeps) is left with them, and
// one of blocks of cells, which a call gives back with no word to the lists: native
// code takes neither's for new.
func (y *jitYoung) checkPools(isMajor bool) {
	for w := range y.all {
		pool := w.Value()
		if pool == nil {
			delete(y.all, w)
			continue
		}
		if pool.Count != 0 && pool.Cells == 0 && !poolKeeps(pool) {
			panic(fmt.Sprintf("vm: a collection (major %v) leaves %d objects in a pool, which native code takes for new ones", isMajor, pool.Count))
		}
	}
}

// checkJITListed panics where the JIT's state names a young object and is not
// among what the minor collection about to run looks at (jitYoung): a store
// that did not list it, found whether the object is about to die or not.
func (r *Runtime) checkJITListed() {
	if l := r.jitUnlisted(); len(l) != 0 {
		panic("vm: " + l[0] + " took a young object and no store listed it (jitYoung)")
	}
}

// jitUnlisted names the JIT's state that names a young object and is not
// listed.
func (r *Runtime) jitUnlisted() (l []string) {
	s := r.jit
	if s == nil {
		return nil
	}
	y := &s.young
	listed := make(map[*abi.ObjectPool]bool, len(y.pools))
	for _, pool := range y.pools {
		listed[pool] = true
	}
	young := false
	v := r.heap.Probe(func(ref heap.Ref) { young = young || ref != heap.Ref(absentHolder) && r.heap.IsYoung(ref) })
	old := func(ref heap.Ref) bool { return !r.heap.IsYoung(ref) }
	records := func(heap.RecordTable, uint32) bool { return true }
	// The pools of what is listed are looked at with it.
	y.probe = func(pool *abi.ObjectPool) { listed[pool] = true }
	looked := y.looked
	y.trace(s, v)
	y.looked, y.probe, young = looked, nil, false
	note := func(what string, key jitKey) {
		if young {
			name := ""
			if fn := key.Value(); fn != nil {
				name = fn.Name
			}
			l = append(l, fmt.Sprintf("%s of %q", what, name))
		}
		young = false
	}
	// Each pool met is asked of itself, a listed one of nothing.
	pools := func(key jitKey, walk func()) {
		var met []*abi.ObjectPool
		y.probe = func(pool *abi.ObjectPool) { met = append(met, pool) }
		walk()
		y.probe = nil
		note("the code or the learning", key)
		for _, pool := range met {
			if !listed[pool] {
				listed[pool] = true
				traceObjectPool(s, v, pool)
				note("a pool", key)
			}
		}
	}
	learned := func(key jitKey, x *jitLearned) {
		if x == nil || x.young != 0 {
			return
		}
		pools(key, func() { traceJITLearnedStrong(s, v, x) })
		young = r.jitLearnedYoung(x, old, records)
		note("the calls or the properties learned", key)
	}
	entry := func(key jitKey, e *jitRegEntry) {
		if e == nil {
			return
		}
		if e.young == 0 {
			pools(key, func() { traceJITRegEntryOwn(s, v, e) })
			for i := range e.targets {
				t := &e.targets[i]
				young = young || t.obj.obj != 0 && !old(heap.Ref(t.obj.obj)) || t.cl.holds(old)
			}
			note("the targets of the code", key)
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
	for key, x := range s.regLearned {
		if x == nil {
			continue
		}
		learned(key, x.jitLearned)
		for _, e := range x.osr {
			entry(key, e)
		}
	}
	for pool, rp := range s.parkedPools {
		if rp == nil || !rp.heapDead {
			pools(jitKey{}, func() { traceObjectPool(s, v, pool) })
		}
	}
	return l
}

// jitLearnedYoung reports whether what l holds weakly is young, old being
// the liveness it is asked by: its calls' targets, and its properties'
// objects, but those of the caches that are listed themselves (youngCaches).
func (r *Runtime) jitLearnedYoung(l *jitLearned, old func(heap.Ref) bool, records func(heap.RecordTable, uint32) bool) bool {
	old32 := func(id uint32) bool { return old(heap.Ref(id)) }
	for _, list := range [...][]jitInline{l.nativeCalls, l.inlines, l.settling} {
		for i := range list {
			if list[i].holdsDead(old32) {
				return true
			}
		}
	}
	return jitLearnedHasDead(l, false, old, records, r.young.props)
}

// holds reports whether w's closure is alive and names what isLive says is
// not.
func (w *jitWeakClosure) holds(isLive func(heap.Ref) bool) bool {
	cl := w.p.Value()
	return cl != nil && slices.ContainsFunc(cl.upvalues, func(u upvalue) bool { return u != 0 && !isLive(heap.Ref(u)) })
}

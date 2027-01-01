package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Weak references and FinalizationRegistry backed directly by Runtime.heap's
// weak-sweeper phase (docs/engine-heap-design.md, "Weak references").
//
// No Go weak.Pointer, runtime.AddCleanup, background goroutines, or mutexes
// are used. During Step 4 of every minor and major collection on Runtime.heap,
// sweepWeakCollections inspects registered WeakRef and FinalizationRegistry
// objects, clears dead targets, and queues finalization callbacks for targets
// that died, to be drained between jobs by runCleanups.

// keepDuringJob holds a value strongly until the next time the job queue
// drains (ClearKeptObjects in the specification).
func (r *Runtime) keepDuringJob(v Value) {
	r.keptAlive = append(r.keptAlive, v)
}

// releaseKeptValues drops the values held for the current job so targets can
// be collected once nothing else refers to them.
func (r *Runtime) releaseKeptValues() {
	if len(r.keptAlive) > 0 {
		clear(r.keptAlive)
		r.keptAlive, r.keptSeen = r.keptAlive[:0], 0
	}
}

// objFinalizer invokes fn when engine-heap object o is collected.
type objFinalizer struct {
	o  Object
	fn func()
}

// OnObjectCollected registers fn to run if engine-heap object o is reclaimed
// by the runtime's collector.
func (r *Runtime) OnObjectCollected(o Object, fn func()) {
	if o == 0 || fn == nil {
		return
	}
	r.objFinalizers = append(r.objFinalizers, objFinalizer{o: o, fn: fn})
}

// pendingCleanup is a finalization registration whose target has been
// collected, waiting to be delivered between jobs, or one that no collection has
// looked at yet (runtimeTail's registered).
type pendingCleanup struct {
	registry Object
	cell     *finalizationCell
}

// sweepWeakCollections runs during Step 4 of every minor and major collection
// on Runtime.heap (after ephemeron fixed-point, before sweeping).
func (r *Runtime) sweepWeakCollections(isMajor bool, isLive func(heap.Ref) bool) {
	// 1. Sweep WeakRef objects.
	if r.shapes != nil && r.shapes.keyed != 0 && !isLive(heap.Ref(r.shapes.keyed)) {
		r.shapes.keyed = 0
	}
	r.sweepSomeFns(isLive)
	r.sweepCtorsKnown(isMajor, isLive)
	if r.heapProf != nil {
		r.heapProf.ids.sweep(isMajor, isLive)
	}
	r.openIndex.reset(isMajor)
	r.cursorIs, r.cursorAt = noCursor, 0
	if r.cursorTurn != 0 {
		for _, last := range [2]**iterObject{&r.ofLast, &r.genLast} {
			if *last != nil && (*last).st.released {
				r.cursorGone(last)
			}
		}
	}
	if r.conversions != nil {
		*r.conversions = conversions{}
	}
	tables := uint64(0)
	if isMajor {
		tables = r.layoutTables.recount(r.heap)
	}
	if r.shapes != nil && len(r.shapes.gone) != 0 {
		r.shapes.letGoSome(r.heap, tables)
	}
	if r.heap.Checked() && (isMajor || r.checksAll()) {
		r.verifyShared()
	}
	r.sweepJITWeak(isMajor, isLive)
	if len(r.asmHeaps) > 0 {
		r.sweepAsmHeaps(isLive)
	}
	// Of these lists, whose length a script decides, a minor collection looks at what
	// they were given since the last one alone. It frees what is young, and what an
	// entry names was there as it was made: all that the last collection left is old.
	if isMajor {
		r.weakRefsSeen, r.finalizersSeen, r.objFinalizersSeen = 0, 0, 0
	}
	r.weakRefs = keepSince(r.weakRefs, &r.weakRefsSeen, func(o Object) bool {
		if o == 0 || !isLive(heap.Ref(o)) {
			return false
		}
		d, ok := r.objData(o).(*weakRefData)
		if ok && d.target.IsHeapRef() && !isLive(d.target.HeapValue().Ref()) {
			d.target = Undefined
		}
		return ok && !d.target.IsUndefined()
	})

	// 2. Sweep FinalizationRegistry objects.
	sweepCell := func(o Object, c *finalizationCell) {
		if c.unregistered {
			return
		}
		if !c.queued && c.target.IsHeapRef() && !isLive(c.target.HeapValue().Ref()) {
			c.queued = true
			c.target = Undefined
			r.pendingCleanups = append(r.pendingCleanups, pendingCleanup{registry: o, cell: c})
		}
		if c.hasTok && c.token.IsHeapRef() && !isLive(c.token.HeapValue().Ref()) {
			c.token = Undefined
			c.hasTok = false
		}
	}
	r.finalizers = keepSince(r.finalizers, &r.finalizersSeen, func(o Object) bool {
		if o == 0 || !isLive(heap.Ref(o)) {
			return false
		}
		if d, ok := r.objData(o).(*finalizationData); ok && isMajor {
			for _, c := range d.cells {
				sweepCell(o, c)
			}
		}
		return true
	})
	if !isMajor {
		for _, p := range r.registered {
			if isLive(heap.Ref(p.registry)) {
				sweepCell(p.registry, p.cell)
			}
		}
	}
	clear(r.registered)
	r.registered = r.registered[:0]

	// 2b. Drop queued cleanups whose registry died so a dead FinalizationRegistry
	// never keeps a dropped realm alive before runCleanups drains. It was alive at the
	// collection that queued them, and so is old.
	if isMajor {
		seen := 0
		r.pendingCleanups = keepSince(r.pendingCleanups, &seen, func(p pendingCleanup) bool {
			return p.registry != 0 && isLive(heap.Ref(p.registry))
		})
	}

	// 3. Sweep host object finalizers (e.g. Go iterator sequence stops).
	r.objFinalizers = keepSince(r.objFinalizers, &r.objFinalizersSeen, func(f objFinalizer) bool {
		live := f.o != 0 && isLive(heap.Ref(f.o))
		if !live && f.fn != nil {
			f.fn()
		}
		return live
	})

	// 4. Sweep weak array literal samples, the functions' caches, and the realms'.
	for _, s := range r.arraySamples {
		if s.weak != 0 && !isLive(heap.Ref(s.weak)) {
			s.weak = 0
		}
	}
	deadObj := func(o Object) bool {
		return o != 0 && o != absentHolder && !isLive(heap.Ref(o))
	}
	// Nothing asked of it goes on past a collection.
	r.scratch = propCache{}
	if isMajor {
		// Every function's caches have been looked through, with its record
		// (templateRecord's SweepRecordWeak).
		r.young.cachesForget()
	} else {
		r.sweepYoungCaches(isLive)
		if r.heap.Poisons() && r.checksAll() {
			r.checkCachesSwept(isLive)
		}
	}
	deadAtom := func(a Atom) bool {
		return isMajor && r.atoms != nil && !r.atoms.isLiveAtom(a, isLive)
	}
	if isMajor {
		// A minor one has kept the strings of both, and frees no atom.
		for i := range r.keyAtoms {
			ka := &r.keyAtoms[i]
			if (ka.s != 0 && !isLive(heap.Ref(ka.s))) || (!ka.none && deadAtom(ka.atom)) {
				*ka = keyAtom{}
			}
		}
		for i := range r.keyStrings {
			if r.keyStrings[i] != 0 && (!isLive(heap.Ref(r.keyStrings[i])) || deadAtom(Atom(i))) {
				r.keyStrings[i] = 0
			}
		}
	}
	r.keyStringsNew = r.keyStringsNew[:0]
	r.rootsNew.forget()
	if r.atoms != nil {
		r.atoms.symbolsNew.forget()
	}
	if r.json != nil && isMajor {
		for i := range r.json.keys {
			if r.json.keys[i] != 0 && deadAtom(r.json.keys[i]) {
				r.json.keys[i] = 0
			}
		}
	}
	for _, re := range r.realmTable {
		if re == nil || re.recordDead {
			continue
		}
		re.realmRootsNew.forget()
		if !isMajor && re.regexpExecDead != nil && sweepRegexpExecLeafHook != nil {
			// A major's is its record's (realmRecord's SweepRecordWeak).
			sweepRegexpExecLeafHook(re.regexpExecDead, isLive)
		}
		for i := range re.primProps {
			if deadObj(re.primProps[i].proto) || deadAtom(re.primProps[i].key) {
				re.primProps[i] = primEntry{}
			}
		}
		if re.primAbsent != nil {
			for i := range re.primAbsent {
				if deadObj(re.primAbsent[i].proto) || deadAtom(re.primAbsent[i].key) {
					re.primAbsent[i] = primAbsentEntry{}
				}
			}
		}
		for i := range re.forInChains {
			if deadObj(re.forInChains[i].proto) {
				re.forInChains[i] = forInChain{}
			}
		}
		if deadObj(re.genIteration.from) {
			re.genIteration = genIterationCache{}
		}
		if re.usingFree != nil && deadObj(re.usingFree.self) {
			re.usingFree = nil
		}
		re.sweepExecReuse(isLive)
		if re.shared != nil {
			for i := range re.shared {
				e := &re.shared[i]
				if deadObj(e.p1) || deadObj(e.p2) || deadAtom(e.key) {
					*e = sharedEntry{}
				}
			}
		}
		if re.deep != nil {
			for i := range re.deep {
				e := &re.deep[i]
				if deadAtom(e.key) {
					*e = deepAdd{}
					continue
				}
				for j := int32(0); j < e.n && j < deepAddDepth; j++ {
					if deadObj(e.up[j]) {
						*e = deepAdd{}
						break
					}
				}
			}
		}
		if re.has != nil && re.has != &hasNone {
			for i := range re.has {
				e := &re.has[i]
				if deadObj(e.proto) || (e.key != 0 && !isLive(heap.Ref(e.key))) {
					*e = hasEntry{}
				}
			}
		}
	}
	if m := r.weakMaps; m != nil {
		// Drop any detached turnCaches held weakly across a GC so stale Object,
		// String, or shape refs from before the collection cannot be restored.
		if m.turn.held == nil {
			m.turn.away = weak.Pointer[turnCaches]{}
		} else if isMajor {
			if len(m.turn.held.owns) != 0 {
				m.turn.gens++
				m.turn.held.gen = m.turn.gens
				clear(m.turn.held.owns)
				m.turn.held.owns = m.turn.held.owns[:0]
			}
			if len(m.calls.megas) != 0 {
				r.megaOwnsAway()
			}
		}
	}
	if isMajor && len(r.strConsts) > 0 {
		r.sweepConsts(isLive)
	}
	if isMajor && r.shapes != nil {
		r.shapes.swept(r)
	}
	if isMajor {
		r.looked = tablesLook{}
	}
	if isMajor && r.atoms != nil {
		clear(r.groupsMade)
		r.groupsMade = r.groupsMade[:0]
		r.atoms.sweepDead(isLive)
		if r.heap.Poisons() {
			r.checkCodeNames()
		}
	}
}

// keepSince lets go of the entries of l from *seen on that keep says no of, and sets
// *seen to how many are left.
func keepSince[T any](l []T, seen *int, keep func(T) bool) []T {
	if *seen == len(l) {
		return l
	}
	kept := l[:*seen] // gcroot: this is a part of a collection, in which no other begins
	for _, e := range l[*seen:] {
		if keep(e) {
			kept = append(kept, e)
		}
	}
	clear(l[len(kept):])
	*seen = len(kept)
	return kept
}

// runCleanups invokes queued finalization callbacks between jobs.
func (r *Runtime) runCleanups() {
	if len(r.pendingCleanups) == 0 {
		return
	}
	pending := r.pendingCleanups
	r.pendingCleanups = nil
	// The callbacks run script, and what is taken off the list is no root's
	// any longer: a registry goes with its realm (keepRegistry), and what it
	// holds for a target that died with the next look at its cells (prune).
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	for _, p := range pending {
		r.heap.PinRef(heap.Ref(p.registry))
		r.heap.PinValue(p.cell.held.HeapValue())
	}
	for _, p := range pending {
		c := p.cell
		if c.unregistered {
			continue
		}
		held := c.held
		c.held = Undefined
		c.token = Undefined
		c.hasTok = false
		c.unregistered = true
		d, ok := r.objData(p.registry).(*finalizationData)
		if !ok {
			continue
		}
		d.retired++
		if !r.isCallable(d.cleanup) {
			continue
		}
		prev := r.asyncCtx
		r.asyncCtx = d.ctx
		_, err := r.call(d.cleanup, Undefined, []Value{held})
		r.asyncCtx = prev
		if err != nil {
			r.reportUncaught(err)
		}
	}
	for _, p := range pending {
		if d, ok := r.objData(p.registry).(*finalizationData); ok {
			d.prune(r, p.registry)
		}
	}
}

// reportUncaught hands the host an exception a job threw that nothing can
// catch.
func (r *Runtime) reportUncaught(err error) {
	if r.onUncaughtException != nil && isThrown(err) {
		r.onUncaughtException(err)
	}
}

// watchForCollection registers a FinalizationRegistry cell for engine-heap
// weak sweeping and keeps the registry alive while its callback's realm is live.
func (r *Runtime) watchForCollection(reg Object, cell *finalizationCell, _ Value) {
	cell.registry = reg
	r.registered = append(r.registered, pendingCleanup{registry: reg, cell: cell})
	keepRegistry[struct{}](r, reg)
	r.heap.ObjectBarrier(heap.Ref(reg))
}

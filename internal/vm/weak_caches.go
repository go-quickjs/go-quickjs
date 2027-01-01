package vm

import (
	"fmt"
	"math/rand/v2"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// youngCaches are the functions' caches that may name a young object: what
// a minor collection looks for dead objects in, since a minor frees young
// objects alone and leaves what survives it old. A cache holds its objects
// weakly and is no old object's field, so no write barrier sees its stores
// and none may keep its object alive; the store lists the cache here
// instead. A full search of every function's caches in place of these lists
// had been four fifths of a minor's work on a program of thousands of
// functions.
//
// A major looks through every cache of what lives (templateRecord's
// SweepRecordWeak) and starts the lists anew, as a minor does. A heap that
// poisons what it frees makes the full search too: before a minor, where a
// young object in a cache not listed is a panic (checkCachesListed), and
// after it, where a dead one is (checkCachesSwept).
type youngCaches struct {
	// props are the property sites' caches (closureCode's ic and fwd),
	// their other entries (poly) and what the JIT has them keep (seen)
	// with them. A site is listed at each store of a young object, so at
	// most maxCacheFills times, less those in a row.
	props []*propCache
	// calls are the templates whose call caches were filled, or their
	// JIT's call feedback, each once for each turn (closureCode's
	// regCallsYoung, which the turn's end takes back with the caches).
	calls []*closureCode
	// consts are the string constants made (strConsts).
	consts []string
	// inits are all templates that have an initializer's cache (ctorInit),
	// which native code fills and so nothing lists: a minor looks at each,
	// two references. Every collection lets go of the dead (cachesForget).
	inits []*closureCode
}

// filledCaches are the caches that have been filled since a mark in steps was
// opened, with whatever it was: each minor collection hands on what it had
// listed (youngCaches). A mark reads a template once, and a look ahead finds
// most of them to name nothing that will die (heap's lookAhead), before the
// last step, which looks at these as they are then.
type filledCaches struct {
	props []*propCache
	calls []*closureCode
}

// tablesLook is the look ahead at the tables whose entries a major collection lets
// go of one by one. Programs of a few megabytes have some 13,000 string constants.
type tablesLook struct {
	done bool // it has been at the runtime's tables
	jit  bool // it is at what the JIT has
	// consts are those of the string constants that the mark had not reached,
	// which the last step asks again, with made, those made since.
	consts, made []string
}

// lookPart is a part of a look ahead of the last step of a mark in steps, and
// reports whether there is more: the tables first, then what the JIT has.
func (r *Runtime) lookPart(v *heap.Visitor, first bool) (more bool) {
	switch l := &r.looked; {
	case first:
	default:
		first, l.jit = !l.jit, true
		return r.jitLookPart(v, first)
	}
	r.looked = tablesLook{done: true}
	for k, s := range r.strConsts {
		if !r.heap.IsReached(heap.Ref(s)) {
			r.looked.consts = append(r.looked.consts, k)
		}
	}
	return true
}

// sweepConsts lets go of the string constants that a major collection found dead.
func (r *Runtime) sweepConsts(isLive func(heap.Ref) bool) {
	if !r.looked.done {
		for k, s := range r.strConsts {
			if s == 0 || !isLive(heap.Ref(s)) {
				delete(r.strConsts, k)
			}
		}
		return
	}
	for _, l := range [...][]string{r.looked.consts, r.looked.made, r.young.consts} {
		for _, k := range l {
			if s, ok := r.strConsts[k]; ok && !isLive(heap.Ref(s)) {
				delete(r.strConsts, k)
			}
		}
	}
	if r.heap.Poisons() {
		for k, s := range r.strConsts {
			if !isLive(heap.Ref(s)) {
				panic(fmt.Sprintf("vm: the constant %q died, and nobody told the last step of it (tablesLook)", k))
			}
		}
	}
}

// cacheTook lists c, a property site's cache, for the next minor collection
// where what it was just filled with is young, and for the last step of an open
// mark in steps whatever it is.
func (r *Runtime) cacheTook(c *propCache) {
	if r.isYoungHolder(c.p1) || r.isYoungHolder(c.p2) || r.heap.MarkOpen() {
		r.cacheListed(c)
	}
}

// isYoungHolder reports whether o, a cache's reference, is an object the
// next minor collection may free.
func (r *Runtime) isYoungHolder(o Object) bool {
	return o != 0 && o != absentHolder && r.heap.IsYoung(heap.Ref(o))
}

// cacheListed lists c for the next minor collection whatever it holds.
//
//go:noinline
func (r *Runtime) cacheListed(c *propCache) {
	l := r.young.props
	if n := len(l); n != 0 && l[n-1] == c {
		return
	}
	r.young.props = append(l, c)
}

// cacheMoved lists c, a cache copied from another, whose stores listed that
// one.
func (r *Runtime) cacheMoved(c *propCache) {
	if c.poly != nil || r.isYoungHolder(c.p1) || r.isYoungHolder(c.p2) || r.heap.MarkOpen() {
		r.cacheListed(c)
	}
}

// callsListed lists cc's call caches, and its JIT's call feedback, for the
// next minor collection. A fill lists them with regCallsHold; this alone is
// for what is moved or kept of them where they are not held, and may list a
// template twice.
//
//go:noinline
func (r *Runtime) callsListed(cc *closureCode) {
	r.young.calls = append(r.young.calls, cc)
}

// cacheGlobal remembers in site, a global name's, the object env it found
// the name in.
func (r *Runtime) cacheGlobal(site *propCache, env Object) {
	site.p1 = env
	r.cacheTook(site)
}

// cachesForget empties the lists, once a collection has looked through
// what they name, or through every cache, and lets go of the dead templates
// in inits.
func (y *youngCaches) cachesForget() {
	y.inits = slices.DeleteFunc(y.inits, func(cc *closureCode) bool { return cc.recordDead || cc.ctorInit == nil })
	for _, cc := range y.calls {
		cc.regCallsYoung = false
	}
	clear(y.props)
	clear(y.calls)
	clear(y.consts)
	y.props, y.calls, y.consts = y.props[:0], y.calls[:0], y.consts[:0]
}

// sweepYoungCaches empties the caches a minor collection's dead are in.
func (r *Runtime) sweepYoungCaches(isLive func(heap.Ref) bool) {
	w := cacheSweep{isLive: isLive, isRecordLive: func(heap.RecordTable, uint32) bool { return true }}
	for _, c := range r.young.props {
		w.prop(c)
	}
	for _, cc := range r.young.calls {
		w.calls(cc)
		if h := cc.regSeenOf(); h != cc {
			w.calls(h)
		}
		cc.sweepJITWeak(false, w.isLive, w.isRecordLive)
	}
	for _, cc := range r.young.inits {
		if !cc.recordDead && cc.ctorInit != nil {
			w.init(cc)
		}
	}
	for _, k := range r.young.consts {
		if s, ok := r.strConsts[k]; ok && !isLive(heap.Ref(s)) {
			delete(r.strConsts, k)
		}
	}
	if r.heap.MarkOpen() {
		if r.looked.done {
			r.looked.made = append(r.looked.made, r.young.consts...)
		}
		r.filled.props = append(r.filled.props, r.young.props...)
		r.filled.calls = append(r.filled.calls, r.young.calls...)
	}
	r.young.cachesForget()
}

// traceFilledCaches visits, in the last step of a mark in steps, what a template
// visits of its caches (templateRecord's TraceRecord), of those filled since the
// mark was opened. Whether the mark has reached the template that a site is of
// is not known: a shape that one no longer alive has met may live once longer.
func (r *Runtime) traceFilledCaches(v *heap.Visitor) {
	ask := r.askCachedShape
	// The sites whose roots have waited for their number until now are listed as
	// these get it.
	r.shapes.flushPendingShapes()
	r.filled.props = append(r.filled.props, r.young.props...)
	r.filled.calls = append(r.filled.calls, r.young.calls...)
	for _, c := range r.filled.props {
		r.traceShared(v, c)
		c.shapes(ask)
	}
	for _, cc := range r.filled.calls {
		cc.callShapes(ask)
	}
	for _, cc := range r.young.inits {
		if r.heap.IsRecordLive(heap.RecordTemplate, cc.recordID) {
			cc.initShapes(ask)
		}
	}
	r.traceJITFilled(v, ask)
}

// sweepFilledCaches empties, in a major collection, those of the caches filled
// since a mark in steps was opened that name what died: a look ahead may have
// found their templates to name nothing of the kind.
func (r *Runtime) sweepFilledCaches(isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	w := cacheSweep{isMajor: true, isLive: isLive, isRecordLive: isRecordLive}
	for _, c := range r.filled.props {
		w.prop(c)
	}
	for _, cc := range r.filled.calls {
		w.calls(cc)
		if h := cc.regSeenOf(); h != cc {
			w.calls(h)
		}
	}
	for _, cc := range r.young.inits {
		if !cc.recordDead && cc.ctorInit != nil {
			w.init(cc)
		}
	}
	if r.heap.Noted() {
		r.told = toldBy(&r.filled)
	}
	clear(r.filled.props)
	clear(r.filled.calls)
	r.filled.props, r.filled.calls = r.filled.props[:0], r.filled.calls[:0]
}

// toldCaches are the caches that were on the lists of the last step under way, in a
// heap that poisons, for its check of those that were on none (namesTold).
type toldCaches struct {
	props  map[*propCache]bool
	calls  map[*closureCode]bool
	tables map[*regCallCache]bool // those of calls, which a typed twin shares
}

func toldBy(f *filledCaches) *toldCaches {
	t := &toldCaches{map[*propCache]bool{}, map[*closureCode]bool{}, map[*regCallCache]bool{}}
	for _, c := range f.props {
		t.props[c] = true
	}
	for _, listed := range f.calls {
		for _, cc := range [...]*closureCode{listed, listed.regSeenOf()} {
			t.calls[cc] = true
			if len(cc.regCalls) != 0 {
				t.tables[&cc.regCalls[0]] = true
			}
		}
	}
	return t
}

// namesTold asks isLive and isRecordLive of all that a template names by those of
// its caches that were listed for the last step, or that it looks at always. What
// the JIT has learned apart from them has its own check (checkJITSwept).
func (r *Runtime) namesTold(rec heap.Record, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	if rec == nil {
		r.told = nil
		return
	}
	t, ok := rec.(*templateRecord)
	if !ok || t.cc == nil {
		return
	}
	cc := t.cc
	w := cacheSweep{isMajor: true, looking: true, isLive: isLive, isRecordLive: isRecordLive}
	if cc.ctorInit != nil {
		w.init(cc)
	}
	for i := range cc.ic {
		if r.told.props[&cc.ic[i]] {
			w.prop(&cc.ic[i])
		}
	}
	if cc.fwd != nil {
		for i := range cc.fwd {
			if r.told.props[&cc.fwd[i]] {
				w.prop(&cc.fwd[i])
			}
		}
	}
	calls := r.told.calls[cc] || len(cc.regCalls) != 0 && r.told.tables[&cc.regCalls[0]]
	if calls {
		w.calls(cc)
	}
	cc.jitNamesTold(calls, isLive, isRecordLive)
}

// namedWhere says which of the caches of rec, a template, names what is or isRecord
// says yes to, for the message of a check that found a name nobody had told of.
func (r *Runtime) namedWhere(rec heap.Record, is func(heap.Ref) bool, isRecord func(heap.RecordTable, uint32) bool) string {
	t, ok := rec.(*templateRecord)
	if !ok || t.cc == nil {
		return ""
	}
	cc, found := t.cc, false
	isLive := func(ref heap.Ref) bool { found = found || is(ref); return true }
	isRecordLive := func(table heap.RecordTable, id uint32) bool { found = found || isRecord(table, id); return true }
	w := cacheSweep{isMajor: true, looking: true, isLive: isLive, isRecordLive: isRecordLive}
	where := func(format string, i int) string {
		name := "a function"
		if t.cl != nil && t.cl.fn != nil {
			name = t.cl.fn.Name
		}
		return fmt.Sprintf(": "+format+" of %q", i, name)
	}
	if cc.ctorInit != nil {
		if w.init(cc); found {
			return where("the initializer's cache (%d)", 0)
		}
	}
	for i := range cc.ic {
		if w.deadEntry(&cc.ic[i]); found {
			return where("the property site %d, its entry", i)
		}
		if w.prop(&cc.ic[i]); found {
			return where("the property site %d, one of its other entries", i)
		}
	}
	if cc.fwd != nil {
		for i := range cc.fwd {
			if w.prop(&cc.fwd[i]); found {
				return where("the forwarder's site %d", i)
			}
		}
	}
	if w.calls(cc); found {
		return where("a call's cache (%d there are)", len(cc.regCalls))
	}
	for i, ar := range cc.arraySites() {
		if ar != nil && ar.shapeID != 0 {
			if isRecordLive(heap.RecordShape, ar.shapeID); found {
				return where("the empty array's site %d", i)
			}
		}
	}
	if cc.someFn != 0 {
		if isLive(heap.Ref(cc.someFn)); found {
			return where("one of its functions (%d)", 0)
		}
	}
	return where("what the JIT learned (%d)", 0)
}

// askCachedShapes lists, for the end of the major collection under way, the
// shapes the caches of cc, a function it reached, know objects by: those of
// its property sites, with the shape an addition gives, and those its
// constructions and its initializer's stores start and end at.
//
// A cache is weak in what it names, but the shape of what a function makes
// and drops has no object at most moments a collection comes at: a
// constructor's sites then lost all they had learned at each one, their next
// construction made the shapes anew, and code compiled between the two knew
// nothing of the constructor. So a shape a cache names lives for as long as
// its prototype does without it (keepCachedShapes), which keeps no object
// alive; V8 keeps such a map for some collections (Heap::AddRetainedMaps).
// They are as many as the caches have entries.
func (r *Runtime) askCachedShapes(cc *closureCode) {
	ask := r.askCachedShape
	cc.initShapes(ask)
	for i := range cc.ic {
		cc.ic[i].shapes(ask)
	}
	if cc.fwd != nil {
		for i := range cc.fwd {
			cc.fwd[i].shapes(ask)
		}
	}
	cc.callShapes(ask)
}

// shapes calls f with each shape the property site c knows a receiver by, or
// gives it.
func (c *propCache) shapes(f func(*shape)) {
	f(c.shape)
	f(c.next)
	if c.poly != nil {
		for i := range c.poly.n {
			f(c.poly.entries[i].shape)
			f(c.poly.entries[i].next)
		}
		c.poly.seenShapes(f)
	}
}

// callShapes calls f with the shapes that the constructions of cc's call caches
// start and end at, and initShapes with those of its initializer's stores.
func (cc *closureCode) callShapes(f func(*shape)) {
	for i := range cc.regCalls {
		if cf := cc.regCalls[i].ctor; cf != nil {
			f(cf.root)
			f(cf.final)
		}
	}
}

func (cc *closureCode) initShapes(f func(*shape)) {
	if ci := cc.ctorInit; ci != nil {
		f(ci.from)
		f(ci.to)
	}
}

// askCachedShape lists sh, unless the collection has reached it, or it is
// one object's own, which no other object will have.
func (r *Runtime) askCachedShape(sh *shape) {
	if sh != nil && sh.recordID != 0 && !sh.unique && !r.heap.IsRecordLive(heap.RecordShape, sh.recordID) {
		r.cachedShapes = append(r.cachedShapes, sh)
	}
}

// keepCachedShapes visits, at the end of a major collection's marking, the
// shapes the functions' caches name whose prototype is alive. A shape
// reaches others and their prototypes, which are asked again, and after two
// rounds what is left waits for its prototype. Before a look ahead it is not
// the last time: a prototype may yet be found alive.
func (r *Runtime) keepCachedShapes(v *heap.Visitor, mark func(), last bool) {
	again := true
	for n := 0; again && n < 2; n++ {
		again = false
		shapes := r.cachedShapes
		r.cachedShapes = nil
		left := shapes[:0]
		for _, sh := range shapes {
			switch {
			case r.heap.IsRecordLive(heap.RecordShape, sh.recordID):
			case sh.proto == 0 || r.heap.IsLive(heap.Ref(sh.proto)):
				v.VisitRecord(heap.RecordShape, sh.recordID)
				again = true
			default:
				left = append(left, sh)
			}
		}
		if again {
			mark()
		}
		// What marking met of further functions' caches joins them.
		r.cachedShapes = append(left, r.cachedShapes...)
	}
	isLive := func(sh *shape) bool { return r.heap.IsRecordLive(heap.RecordShape, sh.recordID) }
	if again {
		for i := 0; i < len(r.cachedShapes); mark() {
			for ; i < len(r.cachedShapes); i++ {
				if sh := r.cachedShapes[i]; !isLive(sh) {
					v.Await(heap.Ref(sh.proto), heap.RecordValue(heap.RecordShape, sh.recordID))
				}
			}
		}
	}
	if last {
		clear(r.cachedShapes)
		r.cachedShapes = r.cachedShapes[:0]
	} else if again {
		r.cachedShapes = slices.DeleteFunc(r.cachedShapes, isLive)
	}
}

// cacheSweep empties the caches that name what a collection found dead:
// objects, and in a major, whose records can die too, shapes.
type cacheSweep struct {
	isMajor      bool
	looking      bool // it is a look ahead, which writes nothing (heap's Looking)
	isLive       func(heap.Ref) bool
	isRecordLive func(heap.RecordTable, uint32) bool
}

func (w *cacheSweep) deadObj(o Object) bool {
	return o != 0 && o != absentHolder && !w.isLive(heap.Ref(o))
}

func (w *cacheSweep) deadShape(sh *shape) bool {
	return w.isMajor && sh.dead(w.isRecordLive)
}

func (w *cacheSweep) deadEntry(c *propCache) bool {
	return w.deadObj(c.p1) || w.deadObj(c.p2) || w.isMajor && (w.deadShape(c.shape) || w.deadShape(c.ownShape) ||
		w.deadShape(c.next) || w.deadShape(c.s1) || w.deadShape(c.s2))
}

// prop sweeps c, a property site's cache: its entries that name what died
// go, and nothing else of what the site learned. How often it was filled
// stays, and with it that it gave up (maxCacheFills), as do its marks
// (siteOwnNames, jitNotePrimWrite) and its entries for other shapes, the
// newest of which takes a dead entry's place. A site that started anew with
// an entry of it gave up its cache once more after every collection, each of
// its fills a change of what its function learned that code was compiled
// again for.
//
// Nor is the sweep itself such a change (jitLearned): it teaches the
// function nothing, and one that warmed up toward its compile began its
// budget again at each collection. V8's collector clears a feedback slot's
// dead map without a word to the tiering (FeedbackNexus is told at a miss
// alone).
//
// A site that has met more layouts than code is compiled for (maxPolyEntries
// and the entry) and loses one here has given up: layouts come and go at it.
// Filled on, it held the last four of them, and code compiled then named
// them, and so their prototypes and all their methods captured, for as long
// as it ran: of classes made for a turn, four of each function's turns
// before its compile. V8's sites hold no map once they are past four.
func (w *cacheSweep) prop(c *propCache) {
	p, lost := c.poly, false
	if p != nil {
		n := 0
		for j := 0; j < int(p.n); j++ {
			if e := &p.entries[j]; !w.deadEntry(e) {
				if n != j {
					p.entries[n] = *e
				}
				n++
			}
		}
		clear(p.entries[n:p.n]) // the memory meter walks them all
		lost = n != int(p.n)
		p.n = uint8(n)
		p.sweepSeenWeak(w.isMajor, w.isLive, w.isRecordLive)
	}
	if w.deadEntry(c) {
		was := *c
		lost = true
		*c = propCache{shape: noShape, ownShape: noShape}
		if p != nil && p.n != 0 {
			p.n--
			*c = p.entries[p.n]
			p.entries[p.n] = propCache{}
		}
		c.fills, c.poly = was.fills, p
		if was.instanceProto == siteOwnNames {
			c.instanceProto = siteOwnNames
		}
	}
	if p != nil && p.n == 0 && p.mega == nil && !p.hasSeen() && !w.looking {
		c.poly = nil
	}
	if lost && c.fills > 1+maxPolyEntries {
		c.fills = maxCacheFills
	}
}

// init sweeps cc's initializer's cache.
func (w *cacheSweep) init(cc *closureCode) {
	ci := cc.ctorInit
	if w.deadObj(ci.p1) || w.deadObj(ci.p2) || w.deadShape(ci.from) || w.deadShape(ci.to) || w.deadShape(ci.s1) || w.deadShape(ci.s2) {
		ci.forget()
	}
}

func (ci *initCache) forget() {
	ci.from, ci.to = nil, nil
	ci.p1, ci.p2 = 0, 0
	ci.s1, ci.s2 = nil, nil
	ci.cell = nil
}

// calls sweeps cc's call caches and what an earlier turn left of them.
func (w *cacheSweep) calls(cc *closureCode) {
	for i := range cc.regCalls {
		rc := &cc.regCalls[i]
		if w.deadObj(rc.callee) || (rc.this.IsHeapRef() && !w.isLive(rc.this.HeapValue().Ref())) || w.deadShape(rc.protoShape) {
			if jitBuilt && rc.kind != 0 {
				cc.regCallDied(i)
			}
			*rc = regCallCache{}
			continue
		}
		if cf := rc.ctor; cf != nil && (w.deadObj(cf.proto) || w.deadShape(cf.root) || w.deadShape(cf.final) ||
			w.deadObj(cf.p1) || w.deadShape(cf.s1) || w.deadObj(cf.p2) || w.deadShape(cf.s2) ||
			w.deadObj(cf.initFn) || w.deadShape(cf.initFnShape) || w.deadObj(cf.fnProto) || w.deadShape(cf.fnProtoShape) ||
			w.deadObj(cf.applyFn)) {
			rc.ctor = nil
		}
	}
	if cc.regSeen != nil {
		for i, seen := range *cc.regSeen {
			if w.deadObj(seen.callee) {
				(*cc.regSeen)[i] = regCallSeen{kind: regSeenDied}
			}
		}
	}
}

// The kinds of cache of a function's table of call caches (regCalls).
const (
	callCacheKind = "the call cache"
	ctorCacheKind = "the construction cache"
)

// cacheRefs calls f with every object the functions' caches name, each with
// the kind of its cache, the function's closure, the cache's number there
// and, of a property site, the cache.
func (r *Runtime) cacheRefs(f func(kind string, cl *closure, i int, c *propCache, o Object)) {
	prop := func(kind string, cl *closure, i int, c *propCache) {
		ref := func(o Object) { f(kind, cl, i, c, o) }
		ref(c.p1)
		ref(c.p2)
		if c.poly == nil {
			return
		}
		for j := 0; j < int(c.poly.n); j++ {
			ref(c.poly.entries[j].p1)
			ref(c.poly.entries[j].p2)
		}
		c.poly.seenRefs(ref)
	}
	for _, cl := range r.templateTable {
		if cl == nil || cl.closureCode == nil || cl.recordDead {
			continue
		}
		cc := cl.closureCode
		for i := range cc.ic {
			prop("the property cache", cl, i, &cc.ic[i])
		}
		if cc.fwd != nil {
			for i := range cc.fwd {
				prop("the forwarder's cache", cl, i, &cc.fwd[i])
			}
		}
		for i := range cc.regCalls {
			rc := &cc.regCalls[i]
			f(callCacheKind, cl, i, nil, rc.callee)
			if rc.this.IsHeapRef() {
				f(callCacheKind, cl, i, nil, Object(rc.this.HeapValue().Ref()))
			}
			if cf := rc.ctor; cf != nil {
				for _, o := range [...]Object{cf.proto, cf.p1, cf.p2, cf.initFn, cf.fnProto, cf.applyFn} {
					f(ctorCacheKind, cl, i, nil, o)
				}
			}
		}
		if cc.regSeen != nil {
			for i, seen := range *cc.regSeen {
				f("the record of an earlier turn's calls", cl, i, nil, seen.callee)
			}
		}
		if ci := cc.ctorInit; ci != nil {
			f("the initializer's cache", cl, 0, nil, ci.p1)
			f("the initializer's cache", cl, 0, nil, ci.p2)
		}
		cc.jitCallFeedRefs(func(i int, o Object) { f("the JIT's call feedback", cl, i, nil, o) })
	}
}

// checksAll reports whether a check that goes over what every function has
// learned is made at the minor collection under way. A runtime with many
// functions makes each such check at one of so many collections, drawn anew at
// each, so that its time does not grow with both: a test of 23,000 functions
// spent half its time on them. A heap under stress makes them all.
//
// So a run without stress that finds nothing says less of a large program.
// With a store planted that now and then did not list its property cache, 60 of
// 102 runtimes with many functions found it before they ended, and each of the
// small ones; what the JIT learned and did not list no large one had, so that
// nothing is shown of checkJITListed there.
func (r *Runtime) checksAll() bool {
	n := len(r.templateTable) / 256
	return n < 2 || r.heap.Stressed() || rand.IntN(n) == 0
}

// checkCachesListed panics where a function's cache names a young object
// and is not among those the minor collection about to run looks through
// (youngCaches): a store that did not list its cache, found whether the
// object is about to die or not. It names the cache's kind.
func (r *Runtime) checkCachesListed() {
	if l := r.cachesUnlisted(); len(l) != 0 {
		panic("vm: " + l[0] + " took a young object and no store listed it (youngCaches)")
	}
}

// cachesUnlisted are the caches that name a young object and are not listed.
func (r *Runtime) cachesUnlisted() (l []string) {
	props := make(map[*propCache]bool, len(r.young.props))
	for _, c := range r.young.props {
		props[c] = true
	}
	codes := make(map[*closureCode]bool, len(r.young.calls))
	// A linked asm.js function and its typed twin have one table of call
	// caches (asmTwin): a store in it lists whichever's code ran.
	tables := make(map[*regCallCache]bool)
	for _, cc := range r.young.calls {
		codes[cc] = true
		if len(cc.regCalls) != 0 {
			tables[&cc.regCalls[0]] = true
		}
	}
	inits := make(map[*closureCode]bool, len(r.young.inits))
	for _, cc := range r.young.inits {
		inits[cc] = true
	}
	r.cacheRefs(func(kind string, cl *closure, i int, c *propCache, o Object) {
		if !r.isYoungHolder(o) {
			return
		}
		listed := codes[cl.closureCode]
		if kind == callCacheKind || kind == ctorCacheKind {
			listed = listed || tables[&cl.regCalls[0]]
		}
		if c != nil {
			listed = props[c]
		} else if cl.ctorInit != nil && (o == cl.ctorInit.p1 || o == cl.ctorInit.p2) {
			listed = listed || inits[cl.closureCode]
		}
		if !listed {
			l = append(l, fmt.Sprintf("%s %d of %q", kind, i, cacheOwnerName(cl)))
		}
	})
	consts := make(map[string]bool, len(r.young.consts))
	for _, k := range r.young.consts {
		consts[k] = true
	}
	for k, s := range r.strConsts {
		if !consts[k] && r.heap.IsYoung(heap.Ref(s)) {
			l = append(l, fmt.Sprintf("the constant %q", k))
		}
	}
	return l
}

// checkCachesSwept panics where a function's cache names a dead object
// after a minor collection swept those listed. It names the cache's kind.
func (r *Runtime) checkCachesSwept(isLive func(heap.Ref) bool) {
	r.cacheRefs(func(kind string, cl *closure, i int, _ *propCache, o Object) {
		if o != 0 && o != absentHolder && !isLive(heap.Ref(o)) {
			panic(fmt.Sprintf("vm: a minor collection left a dead object in %s %d of %q (youngCaches)", kind, i, cacheOwnerName(cl)))
		}
	})
	for _, s := range r.strConsts {
		if !isLive(heap.Ref(s)) {
			panic("vm: a minor collection left a dead string among the constants (youngCaches)")
		}
	}
}

func cacheOwnerName(cl *closure) string {
	if cl.fn == nil {
		return ""
	}
	return cl.fn.Name
}

package vm

import (
	"maps"
	"math/bits"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Literals with the same keys, in any code of a realm, have one root.
//
// V8 keeps, for each native context, a map for each count of an object
// literal's properties (Factory::ObjectLiteralMapFromCache), and a literal's
// keys take the transitions out of it, whatever script it is in. Here what
// reads and makes a layout counts on each layout's first transition being the
// one its objects take (shape.next), which a root shared by literals of
// different keys has for one key of its own: tried, a root for each count had
// object_spread 2.7x and prop_clone 2.9x slower with the JIT, and nothing to
// show for them that this has not. So a literal's root is shared with the
// literals of its keys alone, whose objects take the one chain of transitions
// out of it, and which share what room their objects came to need. A realm
// keeps the roots by a hash of those keys, which the compiler says
// (bytecode.RegCode.ObjKeysHash): a root starts empty, and each key takes its
// transition, so that the hash need only tell literals apart, and two lists of
// one hash, sharing a root, have their right layouts and lose only the first
// transition, as a root for each count did. A script's literals start from
// them as it is prepared (prepareRun), a Program's as it first runs in the
// realm (keyProgramSites), and a function's literal as it first makes its
// object (regLiteralKeyedRoot), or native code as it is compiled for it
// (keySite). Code new for each request then makes none of the shapes its
// literals need, and what reads their objects, kept or not, has read them
// before.
//
// {} names no keys, and its root is the realm's for no keys, in any code:
// V8's empty literal is made of its context's Object function's initial
// map, every site's (CreateEmptyObjectLiteral), which the keys given it
// then leave by transitions. A root of each site's own had grown a chain
// for each site's objects: Octane's CodeLoad, which evaluates a library
// anew some thousands of times and keeps each copy's namespace, {} given
// some fifty keys, had a chain of fifty for each copy kept, until the
// tree was full and every object made after it was of a layout of its
// own. The root's room is fixed, as that map's is (V8's
// kInitialGlobalObjectUnusedPropertiesCount): learned on the root, one {}
// grown to a table of hundreds of keys had sized every {} of the realm.
// The room a site's objects are made with is the site's own, learned from
// its own objects (emptySiteMake). It is not the root new Object() and Object.create take
// (rootFor), which their prototype's layout keeps for as long as the
// realm, with every transition out of it: V8 shares the two, whose
// transitions are weak.
//
// A literal with a spread, an accessor, a computed key or __proto__, which
// says no list of keys, has a root of its own, as before.
//
// A root is the realm's for as long as something has it -- a literal's
// cache, a Program's sites, an object of a layout grown from it -- and the
// realm's table holds it weakly, so that code a host evaluates once, with
// keys of its own, leaves no root behind when it and its objects have gone.
// What
// grows from a root is held by the objects of its layouts, and by its
// transitions until a sweep makes them weak (sweepShapes): what keys a
// program makes up for a literal's objects goes with them. A root is never
// let go while it lives. The realm had started again with new roots once
// 16,384 shapes had grown from them, while the code made before went on with
// the old: a second chain for each literal that code shared, 12,100 of the
// 49,400 shapes Web Tooling's tools held after loading.

// noKeysHash is the hash of no keys (bytecode.HashLiteralKeys), {}'s, which
// keysOf says for a new_object.
var noKeysHash = bytecode.HashLiteralKeys(nil)

// emptyRootClass is the rootClass of the realm's root for {}: no object's
// class, so that outgrowProps and noteGrowth, which learn a root's room,
// leave its room as it is made (emptyLiteralRoom).
const emptyRootClass = ClassCursor + 2

// emptyLiteralRoom is the room of the objects {} makes, fixed: V8's
// kInitialGlobalObjectUnusedPropertiesCount, the in-object properties of
// its Object function's initial map.
const emptyLiteralRoom = 4

// literalRoots is the roots of a realm's literals.
type literalRoots struct {
	// byKeys is by the hash of the keys (RegCode.ObjKeysHash), each root
	// held weakly.
	byKeys map[uint64]weak.Pointer[shape]
	// at is how many entries byKeys is to have before those of roots
	// collected are dropped, each time twice those left.
	at int
}

// literalRootsAt is the fewest entries literalRoots' table is let have
// before it drops those of roots collected.
const literalRootsAt = 64

// keysOf is the hash of the keys of rc's object literal at pc, a
// new_object_lit's (bytecode.RegCode.ObjKeysHash), a new_object's of names
// alone (its X), or {}'s, a new_object of no properties, which has none
// (noKeysHash); 0 if it does not say them: a new_object of a spread, a
// computed key or __proto__, which say no list of keys.
func keysOf[_ any](rc *bytecode.RegCode, pc int) uint64 {
	if rc != nil && pc >= 0 && pc < len(rc.Code) && rc.Code[pc].Op() == bytecode.RNewObject {
		w := rc.Code[pc]
		switch {
		case w.B() == 0:
			return noKeysHash
		case w.X() != 0 && pc < len(rc.Aux) && int(rc.Aux[pc]) < len(rc.ObjKeysHash):
			return rc.ObjKeysHash[rc.Aux[pc]]
		}
		return 0
	}
	if rc == nil || pc < 0 || pc >= len(rc.Code) || rc.Code[pc].Op() != bytecode.RNewObjectLit ||
		pc >= len(rc.Aux) || int(rc.Aux[pc]) >= len(rc.ObjKeysHash) {
		return 0
	}
	return rc.ObjKeysHash[rc.Aux[pc]]
}

// siteHeld is what an object literal's site's cache holds of what its
// function's count of learnings counts (jitHeld): the root its objects
// start from and the layout its keys led to from that root, nothing while
// it holds no root.
type siteHeld struct{ root, layout, from *shape }

func siteHeldOf(ic *propCache) siteHeld {
	if s := ic.shape; s == nil || s == noShape {
		return siteHeld{}
	}
	return siteHeld{ic.shape, ic.next, ic.s1}
}

// keySite is regLiteralKeyedRoot for the site of cl's literal at pc of its
// register code, for native code about to make its objects, whose root is
// the site's for good: what the interpreter then asks for is that root. A
// root it gives the site is a learning of cl's function (siteLearned).
func keySite[_ any](r *Runtime, cl *closure, pc int, site uint32) {
	ic := &cl.ic[site]
	if s := ic.shape; s != nil && s.untaken() && (s == noShape || s.proto == r.proto.object) {
		if keys := keysOf[struct{}](cl.fn.RegCompiled(), pc); keys != 0 {
			was := siteHeldOf(ic)
			keyedRoot[struct{}](r, keys, ic)
			cl.siteLearned(ic, was)
		}
	}
}

// prepareRun is prepare for fn, a script to run once, the caches of its
// literals started from the realm's roots for their keys. A function it
// makes asks for one as it needs it (regLiteralKeyedRoot).
//
//go:noinline
func prepareRun[_ any](r *Runtime, fn *bytecode.Function) *closure {
	cl := r.prepare(fn)
	if rc := fn.RegCompiled(); rc != nil {
		for pc, w := range rc.Code {
			if keys := keysOf[struct{}](rc, pc); keys != 0 && int(w.C()) < len(cl.ic) {
				keyedRoot[struct{}](r, keys, &cl.ic[w.C()])
			}
		}
	}
	return cl
}

// keyEmptySite is regLiteralKeyedRoot for a new_object's site, whose cache
// is as the code was prepared (noShape): started from the realm's root for
// {}.
//
//go:noinline
func keyEmptySite[_ any](r *Runtime, ic *propCache) {
	keyedRoot[struct{}](r, noKeysHash, ic)
}

// keyObjectSite is regLiteralKeyedRoot for the site of a new_object of
// names alone, at pc of cl's register code, whose cache is as the code was
// prepared (noShape): started from the realm's root for its keys, as a
// new_object_lit's of the same keys is -- a literal with a method, an
// accessor or a key twice had grown from a root of its site's own, each
// closure's, in each run.
//
//go:noinline
func keyObjectSite[_ any](r *Runtime, cl *closure, pc int, ic *propCache) {
	if keys := keysOf[struct{}](cl.fn.RegCompiled(), pc); keys != 0 {
		keyedRoot[struct{}](r, keys, ic)
	}
}

// keyedRoot starts ic from the realm's root for the literal's keys, of that
// hash.
func keyedRoot[_ any](r *Runtime, keys uint64, ic *propCache) {
	if root := rootOfKeys[struct{}](r, keys); root != nil {
		ic.shape = root
		ic.shapeID = root.recordID
		r.cacheTook(ic)
		if keys == noKeysHash && ic.idx == 0 {
			siteStart[struct{}](ic)
		}
	}
}

// A {} site's room.
//
// The realm's root for {} is every {} site's, and its room is fixed
// (emptyLiteralRoom); the room a site's objects are made with is the
// site's, kept in its own cache entry, as V8 keeps a literal's
// AllocationSite in its function's feedback vector, a slot for each
// literal (runtime-literals.cc:520-560), the map shared and the site its
// own. The entry of a {} site holds the root alone, and its record takes
// two of the fields no literal's entry uses: idx is the room, from
// emptyLiteralRoom up to maxRoom, and fills how many samples the site has
// left to take, slackTracking+1 before its first object, 0 once settled.
// No literal's entry is filled again, and jitFeedbackMark leaves both
// out: the room of every new_object site's (below).
//
// The site learns what its own objects came to hold, as a constructor's
// root does (noteBuilt) and as V8's slack tracking settles a map's room
// from what its objects reached, over kSlackTrackingCounterStart (7)
// constructions (MapUpdater::CompleteInobjectSlackTracking,
// map-updater.cc:469-497, Map::ComputeMinObjectSlack, map.cc:2421). A {}
// object has no end of construction, but its site's next execution is
// one: by then the object it made before is, almost always, as large as
// it will get. So each execution while the site learns reads the
// object the one before made, its sample, and the room is the most any
// sample held, of a layout of the tree's -- a dictionary, which a table
// of names becomes (soft limit), teaches nothing, and the soft limit
// counts the root's fixed room, not the site's, so a table's keys never
// size a site's objects. The new object is the next sample. After
// slackTracking samples the room is settled, as a constructor's is, and
// later objects that grow past it grow by doubling, as V8's past the
// slack it settled. An object taken early -- a recursive builder makes
// its child's {} before its own is filled -- can only teach too little,
// never too much.
//
// A site learns its objects' index keys alike: the room their records of one
// word (ordelems_word.go) are made with at their first index
// (newShapedRecord) is the most indices a sample's record held, and a first
// store's room once a sample has no record of one word. It is kept in idx
// past the names' room, which is at most maxRoom (emptySiteNames,
// siteRecord).
//
// Every new_object site learns its record so, not {} alone: a literal of
// names alone, of a spread or of a computed key, whose entry no literal's
// cache fills either. Such a site's names' room is its root's, which its
// objects' growth teaches (noteGrowth), and what its samples teach of
// names it does not read (siteNames); its record's room is its own, as a
// {}'s. A {} site starts learning when it is given its root (keyedRoot),
// another at its first object (siteLearns), where idx is still 0, which a
// site that has started never has again: its names' part starts at
// emptyLiteralRoom. Such a site has learned all it reads at its first
// sample with no record, which settles it (siteObserve): its objects are
// then the ones it made before, behind one test of idx (regNewObject),
// and any other object it makes is made out of line (siteObject).
//
// The first execution takes no sample, so that code run once holds
// nothing. The sample is the Runtime's (siteSamples), one for a site at
// most, by its entry: no object points at its site. A sweep after a
// collection and the turn's end (clearReturnedFrames) read each sample a
// last time, as a sample, and let it go (siteSamplesLetGo), so that a
// sample is held until its site's next execution, the next sweep or the
// turn's end, whichever is first. Native code's pools of a literal learn
// into the same record: each fill reads the sample and samples as many of
// the objects the pool is to give as the site has samples left to take,
// past the first it gives out at the site's first fill (jitFillLiteral).
// Native code keeps no object it has given out, and one the pool still
// holds shows nothing of what the site's code puts in its objects: such a
// sample is read once given out, by the next fill, a sweep or the turn's
// end, and one the pool still holds is kept till then, or dropped where
// the site's next object is the interpreter's (siteRead). A Program keeps its {} sites'
// records from run to run (programSites' rooms); its other sites learn in
// each run.

// siteRecShift is where a site's idx keeps its record room, past its
// names' room (siteRecord); siteRecNone, past that, says a sample had no
// record of one word, so that the site's objects carry no room for one.
const (
	siteRecShift = 16
	siteRecNone  = 1 << 23
)

// emptySiteNames is the room for names the {} site ic's objects are made
// with.
func emptySiteNames(ic *propCache) int { return int(ic.idx & (1<<siteRecShift - 1)) }

// siteNames is the room for names the objects of the new_object site ic,
// of root, are made with, m the room the literal and its root say: of the
// realm's root for {}, what the site learned too.
func siteNames(ic *propCache, root *shape, m int) int {
	if root.rootClass == emptyRootClass {
		return max(m, emptySiteNames(ic))
	}
	return m
}

// siteRecord is the room for a record of one word the new_object site
// ic's objects are made with, none until a sample has one.
func siteRecord(ic *propCache) int {
	if ic.idx&siteRecNone != 0 {
		return 0
	}
	return int(ic.idx>>siteRecShift) & (1<<7 - 1)
}

// siteStart starts the record of the new_object site ic, before its first
// object.
func siteStart[_ any](ic *propCache) {
	ic.idx, ic.fills = emptyLiteralRoom, slackTracking+1
}

// siteLearns reports whether the new_object site ic learns from the
// object it is about to make: before its first object, which starts it,
// or while it has samples left to take.
func siteLearns(ic *propCache) bool { return ic.fills != 0 || ic.idx == 0 }

// siteMake is regNewObject's object of root, m the room the literal and
// its root say, at site ic while it learns (siteLearns): the sample before
// it read, the object made with the room, and kept as the next.
//
//go:noinline
func siteMake[_ any](r *Runtime, ic *propCache, root *shape, m int) Object {
	sample := siteLearn[struct{}](r, ic)
	o := r.newShapedRecord(root, ClassObject, siteNames(ic, root, m), siteRecord(ic))
	if sample {
		siteSample[struct{}](r, ic, o)
	}
	return o
}

// siteObject is regNewObject's object of root at the new_object site ic,
// other than a {} and not settled with no record, m the room the literal
// and its root say: made as the site learns, or with the room for a
// record it learned.
//
//go:noinline
func siteObject[_ any](r *Runtime, ic *propCache, root *shape, m int) Object {
	if siteLearns(ic) {
		return siteMake[struct{}](r, ic, root, m)
	}
	return r.newShapedRecord(root, ClassObject, m, siteRecord(ic))
}

// siteLearn has the new_object site ic, about to make an object while it
// learns (siteLearns), read its sample, and reports whether it is to
// sample the object it makes.
func siteLearn[_ any](r *Runtime, ic *propCache) bool {
	if ic.idx == 0 {
		siteStart[struct{}](ic)
	}
	if ic.fills > slackTracking {
		// The first: no sample.
		ic.fills = slackTracking
		return false
	}
	if s, ok := r.siteSamples[ic]; ok {
		siteRead[struct{}](r, ic, s.given())
		if ic.fills == 0 {
			delete(r.siteSamples, ic)
		}
	}
	return ic.fills != 0
}

// siteSampleOf is a new_object site's sample: the interpreter's object, or
// objects of native code's pool (jitFillLiteral), lo its index in the
// pool's of the first, in the order of their indices, which the pool gives
// out from the highest, and held the pool's count of those it holds.
type siteSampleOf struct {
	o    Object
	pool []Object
	lo   int
	held *uint64
}

// given is the objects of s given out: the interpreter's, or those of a
// pool's at or past the count it holds.
func (s siteSampleOf) given() []Object {
	if s.pool == nil {
		return []Object{s.o}
	}
	return s.pool[s.unused():]
}

// unused is how many of a pool's sample's objects the pool holds still.
func (s siteSampleOf) unused() int {
	if s.pool == nil {
		return 0
	}
	return min(max(int(*s.held)-s.lo, 0), len(s.pool))
}

// siteRead counts each of objs as a sample of the new_object site ic, till
// it has taken all it takes.
func siteRead[_ any](r *Runtime, ic *propCache, objs []Object) {
	for _, o := range objs {
		siteObserve[struct{}](r, ic, o)
		if ic.fills == 0 {
			return
		}
	}
}

// siteSample keeps o as the new_object site ic's sample.
func siteSample[_ any](r *Runtime, ic *propCache, o Object) {
	if r.siteSamples == nil {
		r.siteSamples = map[*propCache]siteSampleOf{}
	}
	r.siteSamples[ic] = siteSampleOf{o: o}
}

// sitePoolSample keeps objs, the objects of a pool from index lo, held the
// pool's count of those it holds, as the new_object site ic's sample.
func sitePoolSample[_ any](r *Runtime, ic *propCache, objs []Object, lo int, held *uint64) {
	if r.siteSamples == nil {
		r.siteSamples = map[*propCache]siteSampleOf{}
	}
	r.siteSamples[ic] = siteSampleOf{pool: objs, lo: lo, held: held}
}

// siteObserve counts o as a sample of the new_object site ic: the names'
// room is the most a sample of a layout of the tree's held, up to maxRoom,
// and the record's the most indices a sample's record of one word held.
func siteObserve[_ any](r *Runtime, ic *propCache, o Object) {
	if s := r.objShape(o); s != nil && !s.unique && !s.loose {
		ic.idx = ic.idx&^(1<<siteRecShift-1) | int32(max(emptySiteNames(ic), min(int(r.objValn(o)), maxRoom)))
	}
	if b, _, ok := r.objRecWord(o); ok {
		ic.idx = ic.idx&^((1<<7-1)<<siteRecShift) | int32(max(siteRecord(ic), bits.OnesCount64(b)))<<siteRecShift
	} else {
		ic.idx |= siteRecNone
		if s := ic.shape; s != nil && s.rootClass != emptyRootClass {
			ic.fills = 0
		}
	}
	if ic.fills != 0 {
		ic.fills--
	}
}

// siteSamplesLetGo is clearReturnedFrames' release of the new_object
// sites' samples, each read a last time.
//
//go:noinline
func siteSamplesLetGo[_ any](r *Runtime) {
	for ic, s := range r.siteSamples {
		if n := s.unused(); n != 0 {
			siteRead[struct{}](r, ic, s.pool[n:])
			if ic.fills != 0 {
				s.pool = s.pool[:n]
				r.siteSamples[ic] = s
				continue
			}
			delete(r.siteSamples, ic)
			continue
		}
		siteRead[struct{}](r, ic, s.given())
		delete(r.siteSamples, ic)
	}
	if len(r.siteSamples) == 0 {
		r.siteSamples = nil
	}
}

// rootOfKeys is the realm's root for the keys of that hash, or nil where there
// is none to be had.
func rootOfKeys[_ any](r *Runtime, keys uint64) *shape {
	t, p := r.shapes, r.proto.object
	if t.building {
		return nil
	}
	own := r.ownLayout(p)
	side := sideOf[struct{}](own)
	ps := side.programs
	if ps == nil {
		ps = &programTable{}
		side.programs = ps
		r.keyTold(own)
	}
	l := ps.roots
	if l == nil {
		r.objAddFlags(p, objProtoMet)
		l = &literalRoots{byKeys: map[uint64]weak.Pointer[shape]{}, at: literalRootsAt}
		ps.roots = l
	}
	if w, ok := l.byKeys[keys]; ok {
		if root := w.Value(); root != nil && !root.recordDead {
			return root
		}
	} else if len(l.byKeys) >= l.at {
		maps.DeleteFunc(l.byKeys, func(_ uint64, w weak.Pointer[shape]) bool {
			s := w.Value()
			return s == nil || s.recordDead
		})
		l.at = max(literalRootsAt, 2*len(l.byKeys))
	}
	if !takeShape[struct{}](t, 0) {
		return nil
	}
	root := &shape{tree: t, num: t.nextNum(), proto: p}
	if keys == noKeysHash {
		root.rootClass, root.slack = emptyRootClass, emptyLiteralRoom
	}
	l.byKeys[keys] = weak.Make(root)
	return root
}

// literalMapCacheSize is the most keys a literal's objects take one shape a
// key for: a literal of as many or more has one layout of its site's own,
// which every object the site makes has (literalLayout).
const literalMapCacheSize = 128

// literalLayout is new_object_lit's object for a literal of
// literalMapCacheSize keys or more, made at a site that has none yet: a
// layout of the site's own, with every key, which the site keeps (its
// cache's next, from root) for the objects it makes after. Grown one shape a
// key, as a literal of fewer is, the module tables of bundled code -- a
// compiler's diagnostic messages, 988 keys; a list of a browser's globals;
// an HTML entity table in each tool that has one -- had held 7,800 shapes of
// Web Tooling's 49,400 after loading, in 22 literals. The layout grows from
// no root: its parent is nil, its keys its own, and a transition out of it
// makes it a root the tree's sweeps walk from (noteRoot), as any root.
//
//go:noinline
func literalLayout[_ any](r *Runtime, cl *closure, ic *propCache, root *shape, keys []uint32, vals []Value) Object {
	t, proto := r.shapes, r.proto.object
	n := len(keys)
	ks := make([]propKey, n)
	for i, key := range keys {
		ks[i] = propKey{cl.names[key], propDefault}
	}
	s := &shape{tree: t, num: t.nextNum(), proto: proto, n: int32(n), keys: ks, key: ks[n-1].key, flags: propDefault}
	chargeShape[struct{}](t, proto)
	o := r.newShapedLiteral(s, ClassObject, n)
	r.heap.ObjSetValn(heap.Ref(o), uint32(n))
	for i, v := range vals {
		r.storeProp(o, int32(i), v)
	}
	r.objBuildIndex(o)
	ic.next, ic.s1 = s, root
	r.cacheTook(ic)
	return o
}

// literalOwnTable is new_object's object for a literal of
// literalMapCacheSize properties or more that new_object_lit does not make
// -- of more keys than it takes, or of computed keys, methods, accessors
// or spreads -- with room for n: a layout of its own, which its
// properties' definitions append to in place, as to a dictionary. Each
// object the site makes has its own, such literals being, nearly always, a
// module's tables, made once.
//
//go:noinline
func literalOwnTable[_ any](r *Runtime, n int) Object {
	return r.newShapedLiteral(newUniqueShape(r.shapes, r.proto.object, nil, nil), ClassObject, n)
}

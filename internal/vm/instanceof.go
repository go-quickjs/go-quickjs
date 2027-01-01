package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// instanceOfEntry is a constructor instanceof has answered for by
// OrdinaryHasInstance, with what proves it still would be: its layout as it
// was then, and where its prototype property is in it.
//
// The layout proves it all. The constructor is an ordinary function, not
// bound and no proxy, which an object never stops being. Its layout names
// its prototype, Function.prototype, whose Symbol.hasInstance is the
// realm's and can never be another, being neither writable nor
// configurable; and its own keys, none of them Symbol.hasInstance, and its
// prototype property a data property. Any change to those -- a
// Symbol.hasInstance of its own, another prototype, an accessor or a
// deletion -- gives it another layout, since the entry remembers this one
// (remember). The prototype property's value is read anew each time, so a
// script assigning it is seen, and the instance's chain is walked as it is.
//
// V8 answers the same with a map check; the entries are the runtime's, by
// the constructor, rather than a site's: a program tests the same few
// constructors at many sites (a Lisp's pairs, at 48). They keep nothing: a
// collection forgets those it finds dead, and a major one, in which layouts
// die too, all of them (sweepCtorsKnown).
type instanceOfEntry struct {
	ctor  Object
	shape *shape
	idx   int32
}

// instanceOfEntries is how many constructors the runtime remembers.
const instanceOfEntries = 8

// instanceOfSlot is the entry c would be remembered in.
func instanceOfSlot(c Object) uintptr {
	return uintptr(c) >> 2 & (instanceOfEntries - 1)
}

// instanceOfKnown answers v instanceof c from the entry remembered for c, in
// ok, or reports false there for instanceOfAt to answer.
func (r *Runtime) instanceOfKnown(c Object, v Value) (yes, ok bool) {
	e := &r.ctorsKnown[instanceOfSlot(c)]
	if e.ctor != c || r.objShape(c) != e.shape {
		return false, false
	}
	if !v.IsObject() {
		return false, true
	}
	p := r.objVals(c)[e.idx]
	if !p.IsObject() {
		// A TypeError, which instanceOfAt throws.
		return false, false
	}
	target := p.Object()
	// A proxy in the chain runs its getPrototypeOf trap, which instanceOfAt
	// calls.
	for o := v.Object(); r.objClass(o) != ClassProxy; {
		if o = r.objProto(o); o == 0 {
			return false, true
		}
		if o == target {
			return true, true
		}
	}
	return false, false
}

// sweepCtorsKnown forgets, in a collection, the constructors remembered that it
// has found dead. In a major one it forgets all, which are remembered again when
// next met: their layouts die in it, or change their numbers' owners.
func (r *Runtime) sweepCtorsKnown(isMajor bool, isLive func(heap.Ref) bool) {
	for i := range r.ctorsKnown {
		if e := &r.ctorsKnown[i]; e.ctor != 0 && (isMajor || !isLive(heap.Ref(e.ctor))) {
			*e = instanceOfEntry{}
		}
	}
}

// noteInstanceOf remembers c, whose instanceof has just been answered by the
// realm's Symbol.hasInstance found on its prototype, if it is an ordinary
// function and its layout is one that proves it (instanceOfEntry).
func (r *Runtime) noteInstanceOf(c Object) {
	s := r.objShape(c)
	if s == nil || s == dictShape || s.loose || r.objFlags(c)&objPolyProto != 0 {
		return
	}
	if fd := r.objFn(c); fd == nil || fd.bound {
		return
	}
	if r.objFindOwn(c, r.hasInstanceAtom) >= 0 {
		return
	}
	// Its prototype's Symbol.hasInstance is the realm's, for good.
	h := s.proto
	if h == 0 || r.objClass(h) == ClassProxy {
		return
	}
	hi := r.objFindOwn(h, r.hasInstanceAtom)
	if hi < 0 || r.objShape(h).keys[hi].flags&(propAccessor|propWritable|propConfigurable|propDeleted|propUninit) != 0 {
		return
	}
	if hv := r.objVals(h)[hi]; !hv.IsObject() || hv.Object() != r.hasInstanceFn {
		return
	}
	i := r.objFindOwn(c, atomPrototype)
	if i < 0 || s.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
		return
	}
	r.ctorsKnown[instanceOfSlot(c)] = instanceOfEntry{ctor: c, shape: remember(s), idx: i}
}

// noteInstanceOfSite keeps the prototype slot at the operator's property
// site too. Unlike the runtime's small constructor cache it survives a
// collection, without keeping any constructor or realm beyond what the
// property cache already holds. refill clears it on a change of shape.
func (r *Runtime) noteInstanceOfSite(ic *propCache, c Object) {
	if ic == nil || ic.instanceProto != 0 || ic.shape != r.objShape(c) {
		return
	}
	e := &r.ctorsKnown[instanceOfSlot(c)]
	if e.ctor == c && e.shape == r.objShape(c) {
		if uint32(e.idx) < uint32(siteDerived-1) {
			ic.instanceProto = siteSlot(e.idx + 1)
		}
		return
	}
	r.noteDerivedSite(ic, c)
}

// noteDerivedSite is noteInstanceOfSite for a constructor c whose prototype
// inherits Symbol.hasInstance in its turn, a derived class: c's layout, which
// is ic's, names its prototype and no more, and ic's entry says what proves
// the chain from there to the property's holder, the layout of the one object
// between them or the chain's validity cell. While that holds, no object
// before the holder has a Symbol.hasInstance, and the holder's is the realm's
// for good, being neither writable nor configurable.
func (r *Runtime) noteDerivedSite(ic *propCache, c Object) {
	if ic.p1 == 0 || ic.p2 == 0 && ic.cell == nil || ic.getter || ic.next != nil {
		return
	}
	s := ic.shape
	if s == dictShape || s.loose || r.objFlags(c)&objPolyProto != 0 {
		return
	}
	if fd := r.objFn(c); fd == nil || fd.bound {
		return
	}
	h := r.cacheHeld(ic, c)
	if h == 0 || h == absentHolder || r.objClass(h) == ClassProxy {
		return
	}
	k := &r.objShape(h).keys[ic.idx]
	if k.key != r.hasInstanceAtom || k.flags&(propAccessor|propWritable|propConfigurable|propDeleted|propUninit) != 0 {
		return
	}
	if hv := r.objValAt(h, int(ic.idx)); !hv.IsObject() || hv.Object() != r.hasInstanceFn {
		return
	}
	i := r.objFindOwn(c, atomPrototype)
	if i < 0 || uint32(i) >= uint32(siteDerived-2) || s.keys[i].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
		return
	}
	ic.instanceProto = siteSlot(i+1) | siteDerived
}

//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"unsafe"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// A construction known by its function's code: which of the closures of one
// code a site constructs with it learns so, and the pools their objects are
// from.

// jitRegNewOfCode learns the construction at register pc rpc of f's code,
// e's, whose learning is l and whose call site is site, of o, cl's function
// object, where it is to be known by cl's code: done says it is, or that
// nothing of it is left to learn, and learned that the code is to be
// compiled again. A site knows a code so from the second closure of it, as a
// call does (jitLearnsByCode): one target however many closures there are,
// their objects from the runtime's pools of blank ones (jitRoomPools), each
// given the layout of the function met (mir's constructRoot). From the first
// closure native code meets, where the interpreter had met two there
// (jitFeedNewMet). The construction is Go's where the code's closures look
// made for one object each (jitNewsByCode). Not a class with no constructor
// of its own, cl's that of parent, which it extends (jitRegDerivedBase).
func (r *Runtime) jitRegNewOfCode(f *frame, e *jitRegEntry, l *jitEntry, rpc int, site uint16, o, parent Object, cl *closure) (learned, done bool) {
	if parent != 0 {
		return false, false
	}
	same := -1
	for i := range l.nativeCalls {
		x := &l.nativeCalls[i]
		if int(x.pc) == rpc && x.pool != nil && !x.byCode && x.obj.is(o) {
			return false, false // known by its object
		}
		if x.newOfCode(int32(rpc), cl) {
			same = i
		}
	}
	switch {
	case same >= 0 && l.nativeCalls[same].byCode:
		r.jitCodeRoom(o)
		r.jitRegKnownCallee(o, cl, f.cl, rpc)
		return false, true
	case same < 0 && (!cl.sharedProtos || int(site) >= len(f.cl.jitCallFB) || f.cl.jitCallFB[site].flags&jitFeedNewMet == 0):
		return false, false
	case r.jitNewsByCode(l, int32(rpc), o, cl):
	case same < 0:
		return false, false
	default:
		if !jitRegGenericNew(l, rpc) {
			return false, true
		}
		r.jitRegFreshNew(l, rpc, cl)
	}
	r.jitRegReopt(f.cl, e)
	return true, true
}

// jitRegNewKnown reports whether the construction at register pc rpc of
// e's code knows callee, which Go has just constructed with for it, by its
// code, with nothing of it left to learn (jitRegCallSeen): its code one
// native callers call. The first object of each closure of the code is
// Go's (constructRoot).
func (r *Runtime) jitRegNewKnown(e *jitRegEntry, rpc int, callee Value) bool {
	if e == nil || e.life == nil || !callee.IsObject() {
		return false
	}
	o := callee.Object()
	fd := r.objFn(o)
	if fd == nil || fd.closure == nil || fd.closure.closureCode == nil {
		return false
	}
	ce := fd.closure.jitReg
	if ce == nil || ce.invalid || ce.code == nil || !ce.cached || ce.life == nil || ce.life.notNative {
		return false
	}
	for i := range e.life.nativeCalls {
		if x := &e.life.nativeCalls[i]; x.byCode && x.newOfCode(int32(rpc), fd.closure) {
			r.jitCodeRoom(o)
			return true
		}
	}
	return false
}

// jitRegNewsMet has the constructions of c, cl's register code, that met a
// second constructor of one code in the interpreter (jitFeedNewMet) know it
// by its code (jitNewsByCode) in the code compiled next, or be Go's.
func (r *Runtime) jitRegNewsMet(cl *closure, c *regCode, l *jitEntry) {
	if !slices.ContainsFunc(cl.jitCallFB, func(s jitCallFeed) bool { return s.flags&jitFeedNewMet != 0 }) {
		return
	}
	for rpc := range c.rc.Code {
		w := regAt(c.code, rpc)
		if w.Op() != bytecode.RNewW || int(w.C()) >= len(cl.jitCallFB) || cl.jitCallFB[w.C()].flags&jitFeedNewMet == 0 || slices.Contains(l.genericCalls, int32(rpc)) ||
			slices.ContainsFunc(l.nativeCalls, func(x jitInline) bool { return int(x.pc) == rpc && x.pool != nil && x.byCode }) {
			continue
		}
		if int(w.C()) >= len(cl.regCalls) || cl.regCalls[w.C()].callee == 0 {
			// A collection had the site forget its constructor: the next it
			// constructs with says the code (jitRegNewOfCode).
			continue
		}
		o := cl.regCalls[w.C()].callee
		if ncl, parent, ok := r.jitRegConstructTarget(o, int(w.X())); ok && parent == 0 {
			if r.jitNewsByCode(l, int32(rpc), o, ncl) {
				continue
			}
			r.jitRegFreshNew(l, rpc, ncl)
		}
		jitRegGenericNew(l, rpc)
	}
}

// jitFreshNew is a construction given up as Go's (jitRegGenericNew) at a
// closure of code, whose closures had constructed one object each
// (closureCode's freshProtos): the function's whose learning is l, at
// register pc rpc. Both are held weakly.
type jitFreshNew struct {
	_    [0]func()
	code weak.Pointer[closureCode]
	l    weak.Pointer[jitLearned]
	rpc  int32
}

// jitFreshNewsMost is how many of them a runtime keeps: past it one given up
// is Go's for good.
const jitFreshNewsMost = 64

// jitRegFreshNew notes that the construction at register pc
// rpc of the function whose learning is l is given up at cl, where cl is a
// closure of a code whose classes look made for one object each, for
// jitCodeKept.
func (r *Runtime) jitRegFreshNew(l *jitEntry, rpc int, cl *closure) {
	if cl.closureCode == nil || !cl.freshProtos || l.jitLearned == nil {
		return
	}
	news := &r.jit.freshNews
	if len(*news) == jitFreshNewsMost {
		*news = slices.DeleteFunc(*news, func(x jitFreshNew) bool { return x.code.Value() == nil || x.l.Value() == nil })
	}
	if len(*news) < jitFreshNewsMost {
		*news = append(*news, jitFreshNew{code: weak.Make(cl.closureCode), l: weak.Make(l.jitLearned), rpc: int32(rpc)})
	}
}

// jitCodeKept has the constructions given up at a closure of cl's code
// while its closures had constructed one object each (freshNews) learn
// again what they construct with, now that one has constructed a second
// (sharedProtos): a dozen classes of one code used in turn each construct a
// first object before any its second. Once for a code, whose closures' first
// objects are made as any's from here on.
func (r *Runtime) jitCodeKept(cl *closure) {
	if r.jit == nil || len(r.jit.freshNews) == 0 {
		return
	}
	code := weak.Make(cl.closureCode)
	r.jit.freshNews = slices.DeleteFunc(r.jit.freshNews, func(x jitFreshNew) bool {
		if x.code != code {
			return false
		}
		if l := x.l.Value(); l != nil && slices.Contains(l.genericCalls, x.rpc) {
			// Written anew: a snapshot may hold the list.
			l.genericCalls = slices.DeleteFunc(slices.Clone(l.genericCalls), func(pc int32) bool { return pc == x.rpc })
		}
		return true
	})
}

// jitNewsByCode has l's construction at register pc rpc know the closures
// of the code of cl, function object o, by their code from here, those it
// knew by their objects among them, and reports whether it does. Not a code
// whose closures have constructed one object each (closureCode's
// freshProtos): such an object keeps its prototype in its own table, and
// Go, which makes it so, makes no layout for the function -- until one
// constructs a second (jitCodeKept).
func (r *Runtime) jitNewsByCode(l *jitEntry, rpc int32, o Object, cl *closure) bool {
	if cl.closureCode == nil || cl.freshProtos {
		return false
	}
	x := jitLearn(rpc, cl, o)
	if x.tmpl == nil {
		return false
	}
	x.byCode, x.pool = true, r.jitCodePool(int32(r.objFindOwn(o, atomPrototype)))
	r.jitCodeRoom(o)
	// Written anew, never in place, as a snapshot may hold the list.
	out := make([]jitInline, 0, len(l.nativeCalls)+1)
	for i := range l.nativeCalls {
		if y := &l.nativeCalls[i]; !y.newOfCode(rpc, cl) {
			out = append(out, *y)
		}
	}
	l.took()
	l.nativeCalls = append(out, x)
	return true
}

// newOfCode reports whether x is the construction at register pc rpc of a
// closure of cl's code, by its object or its code.
func (x *jitInline) newOfCode(rpc int32, cl *closure) bool {
	return x.pc == rpc && x.pool != nil && !x.parent.set() && x.sameCode(cl)
}

// jitRoomPools are a runtime's pools of blank objects, by the room each has
// for properties: what the constructions known by their function's code take
// their objects from, each of the room its constructor's own objects come to
// need, whichever sites they are at. A blank object differs from another of
// its room in nothing: it has the layout of an object of no prototype and no
// properties, and native code writes that of the function it constructs with
// over it (mir's constructRoot). The constructor's root says the pool, by
// its index (shape's poolRoom), so that code compiled while the root's room
// was another takes its objects from the pool of the room it has now. Go
// sets the index at the first object of a constructor it makes for such a
// construction (jitCodeRoom), and again as the room is settled
// (jitBlankLearn) or grows (growRoom).
//
// A collection empties them, as every pool (drainPool).
type jitRoomPools struct {
	// pools are the pools by one more than their objects' room, which native
	// code reads (ssa.CallSite's Rooms); nil, the first always, for one that
	// is not made: the construction is Go's, which makes it.
	pools [maxBlockRoom + 2]*abi.ObjectPool
	// marks are what a construction known by its function's code has for its
	// pool, which holds nothing, by the index of the prototype property in
	// the table of every closure of the code (jitPoolSource's protoIndex).
	marks map[int32]*abi.ObjectPool
}

// jitCodePool is what marks a construction known by its function's code
// (jitInline's pool), whose closures' prototype property is at index i.
func (r *Runtime) jitCodePool(i int32) *abi.ObjectPool {
	s := r.jit
	if s.roomPools == nil {
		s.roomPools = &jitRoomPools{marks: map[int32]*abi.ObjectPool{}}
	}
	p := s.roomPools.marks[i]
	if p == nil {
		p = &abi.ObjectPool{Source: unsafe.Pointer(&jitPoolSource{byCode: true, protoIndex: i})}
		s.roomPools.marks[i] = p
	}
	return p
}

// jitCodeRoom has the objects of the constructor o, which Go has just made
// one of for a construction that knows it by its code, made natively from
// here on: its root says the pool they are from, which is made if it is not.
// Their room is the root's own (roomFor), which until it is settled is what
// the constructor's body and those of the classes it extends name and
// spareRoom -- or, in place of that, as much more as the objects of the
// code's closures were found to come to (ctorSpare), once enough have been
// looked at: a class made anew for a few objects at a time never settles a
// root of its own. Objects with more room than one allocation has
// (maxBlockRoom) are Go's.
func (r *Runtime) jitCodeRoom(o Object) {
	fd, s := r.objFn(o), r.jit
	if fd == nil || fd.closure == nil || s == nil || s.roomPools == nil {
		return
	}
	root := fd.ctorShape()
	if root == nil {
		return
	}
	if root.poolRoom == 0 || root.tracked() {
		room := root.roomFor(fd)
		if c := fd.closure.closureCode; !root.tracked() && c != nil && c.ctorSeen >= slackTracking {
			room -= spareRoom - int(c.ctorSpare)
		}
		if room > maxBlockRoom {
			root.poolRoom = 0
			return
		}
		r.layoutNumber(root) // which native code writes
		root.poolRoom = uint8(room + 1)
	}
	if p := s.roomPools; p.pools[root.poolRoom] == nil {
		p.pools[root.poolRoom] = &abi.ObjectPool{Room: uint64(root.poolRoom - 1), Source: unsafe.Pointer(&jitPoolSource{blank: true})}
	}
}

// jitGoRefill is a call of Go to fill a pool run out (ssa's GoRefill), whose
// address is the first operand: a constant of the code's, which keeps it, or,
// of blank objects, the one a construction known by its function's code
// found, the function the second. Of that one's objects Go learns the room
// (jitBlankLearn), and fills the pool they are from now.
func (r *Runtime) jitGoRefill(ctx *abi.Context) bool {
	pool := *(**abi.ObjectPool)(unsafe.Pointer(&ctx.GoArgs[0].Ref))
	if src := (*jitPoolSource)(pool.Source); src != nil && src.blank {
		o := Object(ctx.GoArgs[1].Ref)
		r.jitBlankLearn(o)
		if p := r.jit.roomPools.pools[r.objFn(o).ctorShape().poolRoom]; p != nil {
			pool = p
		}
	}
	return r.jitRefillPool(pool)
}

// jitFillBlank fills pool, one of a runtime's of blank objects
// (jitRoomPools), and reports whether it has one now: objects as
// jitFillObjectPool makes them, room for three where a constructor's come to
// have no property, of no layout.
func (r *Runtime) jitFillBlank(pool *abi.ObjectPool) bool {
	if pool.Count != 0 {
		return true
	}
	pool.Size = poolGrown(pool)
	defer r.jit.filled(r.jit.fill(pool))
	room := uint8(pool.Room)
	if room == 0 {
		room = 3
	}
	if err := r.heap.AllocObjectBatch(heap.NoLayout, room, uint16(objExtensible|objInlineProps), pool.Refs[:pool.Size], &pool.Count); err != nil {
		pool.Count = 0
	}
	return pool.Count != 0
}

// jitBlankLearn learns, as a pool of blank objects has run out for the
// constructor o, how much room its objects come to need: the filling counts
// as one built for the constructor's root (noteBuilt), as one of a pool of
// its own does (jitFillPool), and says for the constructor's code how much
// more than the properties its body and those of the classes it extends name
// they came to.
func (r *Runtime) jitBlankLearn(o Object) {
	fd := r.objFn(o)
	root := fd.ctorShape()
	if c := fd.closure.closureCode; c != nil && c.ctorSeen < slackTracking {
		more := root.deepest() - (firstRoom[struct{}](&jitNoRoot, fd) - spareRoom)
		c.ctorSpare = uint8(max(int(c.ctorSpare), min(more, spareRoom)))
		c.ctorSeen++
	}
	if !root.tracked() {
		root.noteBuilt(fd, 0)
		if root.tracked() {
			r.jitCodeRoom(o)
		}
	}
}

// jitNoRoot is a root nothing was learned of: what firstRoom makes the first
// objects of a constructor with is by the names alone, and spareRoom.
var jitNoRoot shape

// roomPoolsIdle lets go of the pools of blank objects that have had no
// filling since the last collection, as a flush age ends (flush): the next
// construction that asks for one has it made again.
func (s *jitState) roomPoolsIdle() {
	for i, p := range s.roomPools.pools {
		if p != nil && p.Filled == 0 && p.Count == 0 {
			s.roomPools.pools[i] = nil
		}
	}
}

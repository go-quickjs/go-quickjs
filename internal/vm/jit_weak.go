//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"unsafe"

	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// The calls' targets the learning holds weakly (jitInline, jitTarget):
// past jit_ssa.go's anchor of the layout lock, whose range they had grown
// past a page.

// jitLearn is the learning of a call at pc of o, cl's function object.
func jitLearn(pc int32, cl *closure, o Object) jitInline {
	return jitInline{pc: pc, cl: jitWeakClosureOf(cl), obj: jitWeakObjOf(o), tmpl: jitTemplateOf(cl)}
}

// jitLearnIn is jitLearn where cl's register code is known to be rc: of a
// compile's derivation, whose snapshot took it (jitCallSrc's reg).
func jitLearnIn(pc int32, cl *closure, rc *regCode, o Object) jitInline {
	return jitInline{pc: pc, cl: jitWeakClosureOf(cl), obj: jitWeakObjOf(o), tmpl: jitTemplateIn(cl, rc)}
}

// jitTemplateOf is jitTemplateClosure of cl, nil of nil, and nil of a
// typed function's twin (asmTwin): its function is one linked module's,
// so that no closure of it is met again once the one the learning holds
// weakly has died, and what was learned of it goes with that closure (a
// learning with no template is learned by its object: dead, retirable
// never); and its function, a copy whose code is the module's typed code,
// holds the module's heap, which a template the learning kept had kept for
// as long as the caller's function lived -- Octane's zlib its 128 MB
// buffer, long after the program had let it go.
func jitTemplateOf(cl *closure) *jitTemplate {
	if cl == nil {
		return nil
	}
	return jitTemplateIn(cl, cl.reg)
}

// jitTemplateIn is jitTemplateOf where cl's register code is t.
func jitTemplateIn(cl *closure, t *regCode) *jitTemplate {
	if t != nil && t.typed && t.typedExt().twin == cl {
		return nil
	}
	return (*jitTemplate)(jitTemplateClosure(cl))
}

// The learned call's objects, each nil once it has died, or where it was
// learned without one: its function's closure and object, its loop's
// callback's closure and object, its typed arrays' prototype, and the
// classes of a construction with an inherited constructor and of a
// super().
// object is x's function object: none of one learned by its code, whose
// closure is its template's (closure), any closure of it.
func (x *jitInline) object() Object {
	if x.byCode && !x.forEach && x.tmpl != nil {
		return 0
	}
	return x.obj.get()
}

// closure is x's function's closure: of one learned by its code, the
// closure it met last where that lives, else its template's (tmpl) --
// which is there whatever the collector has found dead.
func (x *jitInline) closure() *closure {
	if c := x.cl.get(); c != nil || !x.byCode || x.forEach || x.tmpl == nil {
		return c
	}
	return (*closure)(x.tmpl)
}

// callback is a loop's callback's closure, as closure is a call's.
func (x *jitInline) callback() *closure {
	if c := x.cb.get(); c != nil || !x.byCode || !x.forEach || x.tmpl == nil {
		return c
	}
	return (*closure)(x.tmpl)
}

// target is what x answers a compile that asks for its function -- a
// loop's for its callback (forEach) -- as it is at this one read: the
// closure, its object, and whether the code is to know it by its code
// (byCode), none of an object then; no closure where x answers nothing.
// One learned by its object that has died answers by its code from then
// on, where it may be kept so (retirable), not only once the next prune
// has marked it (jitLearnedLive): passed over as never learned, it had
// used up the compile that was asked for it (jitRegReopt), and, marked by
// a prune since, was taken for known at the calls after, which asked for
// none -- a loop's built-in was Go's call from then on. One that cannot be
// kept so is let go of, and the next call Go makes learns it anew.
//
// The three are one read's, so that a call known by its code has no object
// to check, nor one known by its object the code's checks: a question reads
// x through this once, and hands on what it got. The questions of one
// compile agree, as nothing they found alive dies before its end: on the
// runtime's goroutine the code's keep holds the object of a site they made
// (callSite's holders); a snapshot's gather holds, in its facts
// (jitTargetsData's facts and regs), the closure and the object it read,
// and the template's beside them, for as long as the worker derives and
// builds from it. The template (tmpl) is x's own, which holds it strongly:
// the list the compile reads, the function's learning or the snapshot's
// copy of it (jitLearnedCopy), holds x to its end. It holds the function's
// code, environment and realm, which x held as long before, and no closure
// the program made.
func (x *jitInline) target() (cl *closure, o Object, byCode bool) {
	c, w := x.cl, x.obj
	if x.forEach {
		c, w = x.cb, x.cbObj
	}
	cl = c.get()
	if x.byCode && x.tmpl != nil {
		if cl == nil {
			cl = (*closure)(x.tmpl)
		}
		return cl, 0, true
	}
	o = w.get()
	if (cl == nil && c.set() || o == 0 && w.set()) && x.retirable() {
		return (*closure)(x.tmpl), 0, true
	}
	return cl, o, x.byCode
}
func (x *jitInline) typedProto() Object  { return x.proto.get() }
func (x *jitInline) parentClass() Object { return x.parent.get() }

// sameCode reports whether x's function is a closure of cl's code,
// environment and realm (jitRegSameClosureCode), alive or not.
func (x *jitInline) sameCode(cl *closure) bool { return x.cl.sameCode(cl) }

// dead reports whether something x was learned with has died -- of one
// learned by its code, but its function's closure and object, which it
// keeps by its template (tmpl).
func (x *jitInline) dead() bool {
	if !(x.byCode && x.tmpl != nil) && (x.cl.dead() || x.obj.dead() || x.cb.dead() || x.cbObj.dead()) {
		return true
	}
	return x.proto.dead() || x.parent.dead()
}

// retirable reports whether x, once what it was learned with has died, is
// kept as what the call learned of its function's code (byCode) -- a call
// of a function, or a loop's of a callback, the program makes anew --
// rather than let go: let go, the next closure the call met was learned by
// its object, as the call's first, whenever the collector had found the
// one before it dead, and never by its code -- a callback made at each
// call of its maker, which dies at once, had the call learn, and its code
// compiled again for, each closure the collector outran (AWFY's
// DeltaBlue's Vector.forEach, twice as slow in the runs where it did). What
// it keeps is the function's code, environment and realm, by their
// addresses (jitWeakClosure's): nothing of a closure, nor of what it
// captured. Not a construction's learned by its object (pool), whose place
// the next function takes; a call through
// Function.prototype.call's (via), nor one of a class with no constructor
// of its own (parent), which their objects name.
func (x *jitInline) retirable() bool {
	if x.pool != nil && !x.byCode || x.via || x.parent.set() || x.tmpl == nil {
		return false
	}
	if x.forEach {
		return x.cb.set() && !x.obj.dead() && !x.proto.dead()
	}
	return x.cl.set()
}

// learned reports whether x is one of its call's learning (jitCountAt): a
// target alive, or one learned by its code (retirable).
func (x *jitInline) learned() bool { return !x.dead() || x.retirable() }

// jitWeakObj is an engine-heap object held weakly by the JIT's learning
// (jitInline, jitTarget, jitCallTarget). When an engine-heap collection sweeps
// the owning template record, dead refs are cleared to 0 while used stays true,
// so dead() reports true and a newly allocated object reusing the same Ref slot
// cannot falsely match is().
type jitWeakObj struct {
	obj  Object
	used bool
}

// jitWeakObjOf is o held weakly; 0, none.
func jitWeakObjOf(o Object) jitWeakObj {
	if o == 0 {
		return jitWeakObj{}
	}
	return jitWeakObj{obj: o, used: true}
}

// get is the object, 0 if it has died or there is none.
func (w jitWeakObj) get() Object { return w.obj }

// is reports whether w is o, alive: none, of 0.
func (w jitWeakObj) is(o Object) bool {
	if o == 0 {
		return !w.used
	}
	return w.used && w.obj == o
}

// set reports whether w was made of an object, dead or alive.
func (w jitWeakObj) set() bool { return w.used }

// dead reports whether w was made of an object that has died.
func (w jitWeakObj) dead() bool { return w.used && w.obj == 0 }

// sweep clears w.obj if it is no longer live in the engine heap and reports
// whether a previously set object died.
func (w *jitWeakObj) sweep(isLive func(uint32) bool) bool {
	if w.obj != 0 && !isLive(uint32(w.obj)) {
		w.obj = 0
		return true
	}
	return false
}

// kill clears w's weak closure pointer while preserving its identity metadata
// (at, fn, env, realm) so dead() and sameCode() remain accurate when the
// engine heap reclaims a closure's owning function object before Go's GC.
func (w *jitWeakClosure) kill() {
	w.p = weak.Pointer[closure]{}
}

// sweep clears w's weak closure pointer if its template or any captured
// upvalue cell has died in the engine heap.
func (w *jitWeakClosure) sweep(isLive func(uint32) bool) {
	cl := w.p.Value()
	if cl == nil {
		return
	}
	if cl.closureCode != nil && cl.closureCode.recordDead && !isLive(0) {
		w.p = weak.Pointer[closure]{}
		return
	}
	for _, u := range cl.upvalues {
		if u != 0 && !isLive(uint32(u)) {
			w.p = weak.Pointer[closure]{}
			return
		}
	}
}

// jitWeakClosure is jitWeakObj's of a closure, with what a closure of the
// same code is known by whether this one lives or not: its function, its
// template's environment and its realm (jitRegSameClosureCode), by their
// addresses -- the template's, which outlive its closures; one at an
// address after they went only has a call learn by its code, which code
// compiled for it checks against a closure alive.
type jitWeakClosure struct {
	p              weak.Pointer[closure]
	at             uintptr
	fn, env, realm uintptr
}

// jitWeakClosureOf is cl held weakly; nil, none.
func jitWeakClosureOf(cl *closure) jitWeakClosure {
	if cl == nil {
		return jitWeakClosure{}
	}
	w := jitWeakClosure{p: weak.Make(cl), at: uintptr(unsafe.Pointer(cl)), fn: uintptr(unsafe.Pointer(cl.fn)), realm: uintptr(unsafe.Pointer(cl.realm))}
	if cl.closureCode != nil {
		w.env = uintptr(cl.env)
	}
	return w
}

// sameCode reports whether w was made of a closure of cl's code,
// environment and realm, alive or not.
func (w jitWeakClosure) sameCode(cl *closure) bool {
	return w.at != 0 && cl != nil && cl.closureCode != nil && w.fn == uintptr(unsafe.Pointer(cl.fn)) && w.env == uintptr(cl.env) && w.realm == uintptr(unsafe.Pointer(cl.realm))
}

// get is the closure, nil if it has died or there is none.
func (w jitWeakClosure) get() *closure { return w.p.Value() }

// is reports whether w is cl, alive: none, of nil.
func (w jitWeakClosure) is(cl *closure) bool {
	return w.at == uintptr(unsafe.Pointer(cl)) && (cl == nil || w.p.Value() == cl)
}

// set reports whether w was made of a closure, dead or alive.
func (w jitWeakClosure) set() bool { return w.at != 0 }

// dead reports whether w was made of a closure that has died.
func (w jitWeakClosure) dead() bool { return w.at != 0 && w.p.Value() == nil }

// jitLearnedLive is list without the calls whose targets died
// (jitInline's dead), but those kept as learned by their code (retirable,
// byCode): list itself where nothing changes, a list of its own otherwise
// -- never written in place, since a snapshot may hold it
// (jitLearnedByCode).
func jitLearnedLive(list []jitInline) []jitInline {
	// first is, of each site's calls learned by their code, the first's
	// index, by the site and the code (jitByCodeKey), found in one walk:
	// each entry's own walk of the list had made a prune of n entries n²
	// steps, and a function of 539 learned sites (one of Web Tooling's
	// prettier's) spent a third of its steady runs pruning.
	var first map[jitByCodeKey]int
	for i := range list {
		if y := &list[i]; y.byCode && !y.forEach && y.cl.set() {
			if first == nil {
				first = map[jitByCodeKey]int{}
			}
			if k := y.byCodeKey(); first[k] == 0 {
				first[k] = i + 1
			}
		}
	}
	// superseded reports whether list[i] is a call's learning of its
	// function by its object, or again by its code, where an entry before
	// it, or one by its code, learned the call by its code: there or not as
	// the collector had found the closure it named dead or not -- kept, what
	// the JIT learns had depended on when the collector ran.
	superseded := func(i int) bool {
		x := &list[i]
		if first == nil || x.forEach || x.pool != nil || x.via || x.parent.set() || !x.cl.set() {
			return false
		}
		// The first by its code of x's key, x's own or one before it where
		// x is by its code itself.
		j := first[x.byCodeKey()] - 1
		return j >= 0 && j != i
	}
	changes := func(i int) bool {
		x := &list[i]
		return x.dead() && (!x.retirable() || !x.byCode) || superseded(i)
	}
	for i := range list {
		if changes(i) {
			out := slices.Clone(list[:i])
			for j := i; j < len(list); j++ {
				x := list[j]
				switch {
				case superseded(j):
					continue
				case !x.dead():
				case x.retirable():
					x.byCode = true
				default:
					continue
				}
				out = append(out, x)
			}
			return out
		}
	}
	return list
}

// jitInlinedLive is list, a function's inlined calls, as jitLearnedLive has
// it, one of a closure by its object by its code where calls, its native
// calls, learned the call's code so since: inlined before the call met a
// second closure, it had stayed by its object until the collector found
// that closure dead.
func jitInlinedLive(list, calls []jitInline) []jitInline {
	var codes map[jitByCodeKey]bool
	if len(list) != 0 {
		for i := range calls {
			if y := &calls[i]; y.byCode && !y.forEach && y.cl.set() {
				if codes == nil {
					codes = map[jitByCodeKey]bool{}
				}
				codes[y.byCodeKey()] = true
			}
		}
	}
	if codes != nil {
		cloned := false
		for i := range list {
			x := &list[i]
			if x.byCode || x.forEach || x.pool != nil || x.via || !x.cl.set() || !codes[x.byCodeKey()] {
				continue
			}
			if !cloned {
				list, cloned = slices.Clone(list), true
			}
			list[i].byCode = true
		}
	}
	return jitLearnedLive(list)
}

// jitByCodeKey is a learned call's site and the code it calls, of a call
// learned by its code (jitInline's byCode): its closures' function,
// environment and realm.
type jitByCodeKey struct {
	// pc is the site's, a word wide: a key with no padding hole is
	// compared as memory, with no equality function of its own.
	pc             uintptr
	fn, env, realm uintptr
}

// byCodeKey is x's site and code.
func (x *jitInline) byCodeKey() jitByCodeKey {
	return jitByCodeKey{uintptr(x.pc), x.cl.fn, x.cl.env, x.cl.realm}
}

// jitPruneMark is what a function's learned calls were as they were last
// pruned (jitEntry's pruneTargets): the collector's cycle (gcEpoch) and
// each list's array and length. A target dies only in a cycle, and an
// entry is superseded only by one added since, which a list adds to its
// end or makes anew -- an entry is never changed in place, nor a list
// shortened in place, so that an array's length only grows: the same
// cycle and the same lists have nothing to prune.
type jitPruneMark struct {
	_     [0]func()
	set   bool
	epoch uint32
	lists [3]struct {
		p *jitInline
		n int
	}
}

// of reports whether m is l's lists' mark at epoch, and marks them so.
func (m *jitPruneMark) of(l *jitEntry, epoch uint32) bool {
	same := m.set && m.epoch == epoch
	for i, list := range [3][]jitInline{l.nativeCalls, l.inlines, l.settling} {
		p, n := unsafe.SliceData(list), len(list)
		same = same && m.lists[i].p == p && m.lists[i].n == n
		m.lists[i].p, m.lists[i].n = p, n
	}
	m.set, m.epoch = true, epoch
	return same
}

// jitByCodes is how many of list's calls are called by their code.
func jitByCodes(list []jitInline) int {
	n := 0
	for i := range list {
		if list[i].byCode {
			n++
		}
	}
	return n
}

// pruneTargets lets go of the calls l learned whose targets died
// (jitLearnedLive): its native calls, inlined calls and calls settling.
// It is asked where the learning is read for a compile and before a
// call's learning is added to, so that a target the program let go of
// takes none of a call's jitCallTargets -- a loop's at each of its calls
// of a built-in with a callback, which is why a prune of what has not
// changed since the last is none (jitPruneMark): the loop of prettier's
// printer, with 539 learned sites, had pruned them at every call. s
// counts the prunes and their entries (RegNativeStats' LearnedPrunes).
func (l *jitEntry) pruneTargets(s *jitState) {
	if l == nil || l.jitLearned == nil || l.pruned.of(l, gcEpoch.Load()) {
		return
	}
	s.learnedPrunes++
	s.learnedPruneSteps += uint64(len(l.nativeCalls) + len(l.inlines) + len(l.settling))
	had, byCode := len(l.nativeCalls), jitByCodes(l.nativeCalls)
	l.nativeCalls = jitLearnedLive(l.nativeCalls)
	// What the code learned (jitLearnedCount) never falls: a call let go of,
	// and one called by its code now that its closure died, are learning,
	// which code compiled before had less of.
	l.letGo += uint32(had - len(l.nativeCalls))
	l.byCodes += uint32(max(0, jitByCodes(l.nativeCalls)-byCode))
	l.inlines = jitInlinedLive(l.inlines, l.nativeCalls)
	l.settling = jitLearnedLive(l.settling)
	l.pruned.of(l, l.pruned.epoch)
}

// jitTargetsOf is what e's calls are decided to make, natively or inlined,
// as a compile from now would be given them (jitEntry's ssaTargets).
func jitTargetsOf(e *jitEntry) []jitTarget {
	if e == nil || len(e.nativeCalls)+len(e.inlines) == 0 {
		return nil
	}
	t := make([]jitTarget, 0, len(e.nativeCalls)+len(e.inlines))
	for _, xs := range [2][]jitInline{e.nativeCalls, e.inlines} {
		for i := range xs {
			x := &xs[i]
			if x.learned() {
				t = append(t, jitTarget{pc: x.pc, byCode: x.byCode, obj: x.obj, cl: x.cl})
			}
		}
	}
	return t
}

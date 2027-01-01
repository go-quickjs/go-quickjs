package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// elemsWatch is a realm's no-elements protector: its Array.prototype, ap,
// and Object.prototype, op, hold no element, no sparse elements and no
// index in their tables, and ap's prototype is op, whose is none, for as
// long as they are watched (objElemsWatched). A store of an element an
// array has not asks the flag of the array's prototype in place of walking
// the chain (chainWatched, noInheritedIndices). With the JIT, code that
// pushes, appends, stores into a hole or answers the in operator of an
// index without checking the two (jit.SSACode's NoElements) depends on it
// (deps). What gives either an element, an index or a new prototype breaks
// it first (elemsBroken), for good: each such store then walks the chain,
// and the realm's code is compiled without the prototypes
// (jitArrayProtos), and its arrays' elements so added in Go.
type elemsWatch struct {
	ap, op Object
	deps   jitDeps
}

// trace visits the two prototypes: a layout whose side has the protector
// names both, and elemsBroken comes from either to the other.
func (w *elemsWatch) trace(v *heap.Visitor) {
	v.VisitRef(heap.Ref(w.ap))
	v.VisitRef(heap.Ref(w.op))
}

// armElemsWatch watches the current realm's Array.prototype and
// Object.prototype, just built, if they hold no element and their chain is
// as the protector says: each on a layout of its own, whose side, which
// goes with the layout's new identities (passSide), finds the protector
// from either.
func (r *Runtime) armElemsWatch() {
	ap, op := r.proto.array, r.proto.object
	if ap == 0 || op == 0 {
		return
	}
	aps, ops := r.objShape(ap), r.objShape(op)
	if aps == nil || ops == nil || !aps.unique || !ops.unique ||
		r.objProto(ap) != op || r.objProto(op) != 0 || len(r.objElems(ap)) != 0 || len(r.objElems(op)) != 0 ||
		(r.objFlags(ap)|r.objFlags(op))&objHasSparseElements != 0 || !r.objNoIndexKeys(ap) || !r.objNoIndexKeys(op) {
		return
	}
	w := &elemsWatch{ap: ap, op: op, deps: r.newDeps()}
	r.keyTold(aps)
	r.keyTold(ops)
	sideOf[struct{}](aps).elems = w
	sideOf[struct{}](ops).elems = w
	r.objAddFlags(ap, objElemsWatched)
	r.objAddFlags(op, objElemsWatched)
}

// elemsBroken breaks the no-elements protector of o, a watched prototype
// (objElemsWatched) about to be given an element, an index or a new
// prototype: neither prototype is watched after it nor names the
// protector, and the code that depends on it is invalidated, its
// activations under way sent to Go where they go on (jitDepsBreak).
//
//go:noinline
func (r *Runtime) elemsBroken(o Object) {
	w := r.objShape(o).side.elems
	for _, p := range [...]Object{w.ap, w.op} {
		r.objClearFlags(p, objElemsWatched)
		r.objShape(p).side.elems = nil
	}
	r.jitDepsBreak(&w.deps, "no elements")
}

// chainWatched reports whether h's object, an array, has no key of its own
// and a prototype that is watched: there is then no index, and no element but
// its own, in it or up its chain. It answers at once for an array as a
// literal makes it; where it says no, arrayUnindexed looks.
func (r *Runtime) chainWatched(h *heap.ObjectHeader) bool {
	s := r.headShape(h)
	return h.Valn == 0 && s != nil && s.proto != 0 && headFlags(r.head(s.proto))&objElemsWatched != 0
}

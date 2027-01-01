package vm

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// References that Go code holds in memory of Go's own -- a list a built-in
// gathers, a structure it fills, an exception on its way out -- are found by
// no collection: the collector reads the value stack, the frames, the
// handles and what it has of its own, records and payloads. What holds one
// over a call that may run script, or reaches a safepoint, says so here, and
// is read at each collection until the scope it said it in is closed.
//
// Who holds something opens a scope for it (openHeld) and closes it on every
// way out, a built-in too: who calls it has none for it. A value in a variable
// of its own is held by a handle (heap.PinValue), in the same scope.
// internal/cmd/rootcheck finds what holds references and does not say so, and
// what comes back with something held (-scopes).

// heldRefs is a structure that holds references in Go's memory: traceHeld
// visits those it has as the collection comes.
type heldRefs interface {
	traceHeld(v *heap.Visitor)
}

// heldPayload is the state of an object that is not made yet.
type heldPayload struct{ heap.Payload }

func (p heldPayload) traceHeld(v *heap.Visitor) { p.Payload.TracePayload(v) }

// heldEntry is one thing held: a list, or a structure. Of a list a minor
// collection is given what is new since the last one saw it (seenCount), unless
// its values are written while it is held, and so a structure that is complete.
type heldEntry struct {
	values   []Value
	refs     heldRefs
	seen     seenCount // of values, or whether refs was visited
	written  bool      // values change
	complete bool      // refs does not
}

// heldScope is how much was held as a scope was opened.
type heldScope struct {
	handles heap.HandleScope
	n       int
}

// openHeld opens a scope for handles and for what is held.
func (r *Runtime) openHeld() heldScope {
	return heldScope{handles: r.heap.OpenHandleScope(), n: len(r.held)}
}

// heldNow is how many values, atoms and lists are held: to look at, and no scope.
func (r *Runtime) heldNow() [3]int {
	vals, atoms := r.heap.HandleMarks()
	return [3]int{vals, atoms, len(r.held)}
}

// closeHeld lets go of what has been held since s was opened.
func (r *Runtime) closeHeld(s heldScope) {
	r.heap.CloseHandleScope(s.handles)
	if s.n < len(r.held) {
		r.dropHeld(s.n)
	}
}

// dropHeld keeps the first n of what is held, and nothing of the rest: it
// would keep Go's memory alive.
func (r *Runtime) dropHeld(n int) {
	if n == len(r.held)-1 {
		r.held[n] = heldEntry{} // most: no call to clear memory
	} else {
		clear(r.held[n:])
	}
	r.held = r.held[:n]
}

// hold has the collector read h until the scope is closed.
func (r *Runtime) hold(h heldRefs) { r.newHeld().refs = h }

// holdComplete is hold for what is all there, with nothing written into it while it
// is held.
func (r *Runtime) holdComplete(h heldRefs) {
	e := r.newHeld()
	e.refs, e.complete = h, true
}

// newHeld is a new entry of what is held, of nothing yet: written where it is,
// since one made on the stack and copied is read before its writes are done.
func (r *Runtime) newHeld() *heldEntry {
	n := len(r.held)
	if n < cap(r.held) {
		r.held = r.held[:n+1] // dropHeld left it empty
	} else {
		r.held = append(r.held, heldEntry{})
	}
	return &r.held[n]
}

// holdValues holds a list that does not grow, and is given no value while it is
// held but one that is held in such a list already: a sort moves them about.
func (r *Runtime) holdValues(vs []Value) {
	if len(vs) != 0 {
		r.newHeld().values = vs
	}
}

// holdPayload holds what an object's state has before there is an object.
func (r *Runtime) holdPayload(p heap.Payload) { r.hold(heldPayload{p}) }

// heldList is a list of values that grows, held until the scope is closed.
type heldList struct {
	r *Runtime
	i int
}

// newHeldList is an empty list, which costs nothing until it is added to. A value stays
// where it was added: put in another order, one that came since the last collection could
// lie where that has looked, and be passed over. What sorts holds what it sorts with
// holdValues (internal/cmd/rootcheck, -args).
func (r *Runtime) newHeldList() heldList {
	r.newHeld()
	return heldList{r, len(r.held) - 1}
}

// newHeldListFor is newHeldList with room for n values. n is what a script says it is
// and may be 2**53-1, so that the room made at once is for 1024 at most.
func (r *Runtime) newHeldListFor(n int64) heldList {
	l := r.newHeldList()
	r.held[l.i].values = make([]Value, 0, min(n, 1024))
	return l
}

func (l heldList) add(v Value) {
	e := &l.r.held[l.i]
	e.values = append(e.values, v)
}

// values is the list so far.
func (l heldList) values() []Value { return l.r.held[l.i].values }

// holdThrown holds the value err throws, which nothing else has while the
// exception is on its way.
func (r *Runtime) holdThrown(err error) {
	if t, ok := err.(*Thrown); ok {
		r.heap.PinValue(t.Value.HeapValue())
	}
}

// visitThrown visits what err throws, if it is an exception: nothing in this package wraps
// one, and an error of the host's is not to be asked what it wraps in a collection.
func visitThrown(v *heap.Visitor, err error) {
	if t, ok := err.(*Thrown); ok {
		t.TracePayload(v)
	}
}

// pinKey is pinKeys of one key.
func (r *Runtime) pinKey(k Atom) {
	if !k.IsIndex() {
		r.heap.PinAtom(uint32(k))
	}
}

// HeldScope is a scope of what a host package has the collector keep.
type HeldScope = heldScope

// OpenHeld opens a scope for the values and handles a host package holds
// (HoldValue, HoldValues, heap.PinValue) where it is not a built-in the
// runtime called, which has one: a job, a module's evaluation.
func (r *Runtime) OpenHeld() HeldScope { return r.openHeld() }

// CloseHeld lets go of what has been held since s was opened.
func (r *Runtime) CloseHeld(s HeldScope) { r.closeHeld(s) }

// HoldValue keeps v until the scope that is open is closed.
func (r *Runtime) HoldValue(v Value) { r.heap.PinValue(v.HeapValue()) }

// HoldValues keeps the values of a list that does not grow, whichever they
// are as a collection comes, until the scope that is open is closed.
func (r *Runtime) HoldValues(vs []Value) {
	if len(vs) != 0 {
		e := r.newHeld()
		e.values, e.written = vs, true
	}
}

// HoldKeys keeps the names of a list of keys, which are numbers used again
// once nothing has the names, until the scope that is open is closed.
func (r *Runtime) HoldKeys(keys []Atom) { r.pinKeys(keys) }

// IterateValues is what iterating v gives, kept until the scope that is open
// is closed.
func (r *Runtime) IterateValues(v Value) ([]Value, error) {
	defer r.hostLeave(r.hostEnter())
	l := r.newHeldList()
	err := r.iterate(v, func(v Value) error {
		l.add(v)
		return nil
	})
	return l.values(), err
}

// HoldUntil has p's references kept until release is called, or for good. p is
// read whole at every collection, so that what is stored in it needs no
// barrier. It is not counted against the script's memory limit.
func (r *Runtime) HoldUntil(p heap.Payload) (release func()) {
	h := &hostHeld{p}
	r.hostHeld = append(r.hostHeld, h)
	return func() {
		if i := slices.Index(r.hostHeld, h); i >= 0 {
			r.hostHeld = slices.Delete(r.hostHeld, i, i+1)
		}
	}
}

// hostHeld is what one HoldUntil keeps.
type hostHeld struct{ heap.Payload }

func visitValues(v *heap.Visitor, vs []Value) {
	for _, x := range vs {
		v.VisitValue(x.HeapValue())
	}
}

// traceHeld visits what is held. It is a root, so that no store into it needs a
// barrier.
func (r *Runtime) traceHeld(v *heap.Visitor) {
	for _, p := range r.hostHeld {
		p.TracePayload(v)
	}
	for i := range r.held {
		switch e := &r.held[i]; {
		case e.complete && e.seen.from(v, 1) != 0:
		case e.refs != nil:
			e.refs.traceHeld(v)
		case e.written:
			visitValues(v, e.values)
		default:
			visitValues(v, e.values[e.seen.from(v, len(e.values)):])
		}
	}
}

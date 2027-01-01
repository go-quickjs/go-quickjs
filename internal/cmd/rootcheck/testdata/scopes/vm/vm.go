// Package vm has each way a built-in, or what native code calls, can leave something kept
// as it returns, on the lines that end in "want" with what it puts there, and beside them
// what is in order.
package vm

type (
	Runtime struct {
		kept []Value
		held []*entry
		jobs []func()
		code func(r *Runtime) Value
		host func(r *Runtime)
	}
	Value  uint64
	Object uint64
	scope  struct{ n int }
	entry  struct{ values []Value }

	NativeFunc func(r *Runtime, this Value, args []Value) (Value, error)
	maker      interface{ make(r *Runtime) Value }
)

func (r *Runtime) Pin(v Value)           { r.kept = append(r.kept, v) }
func (r *Runtime) newHeld() *entry       { r.held = append(r.held, &entry{}); return r.held[0] }
func (r *Runtime) OpenHandleScope() int  { return len(r.kept) }
func (r *Runtime) CloseHandleScope(int)  {}
func (r *Runtime) openHeld() scope       { return scope{len(r.held)} }
func (r *Runtime) closeHeld(scope)       {}
func (r *Runtime) hold(l []Value)        { r.newHeld().values = l }
func (r *Runtime) boxed(v Value) Value   { r.Pin(v); return v }
func (r *Runtime) EnqueueJob(job func()) { r.jobs = append(r.jobs, job) }

func (r *Runtime) scoped(v Value) Value {
	sc := r.openHeld()
	v = r.boxed(v)
	r.closeHeld(sc)
	return v
}

func pins(r *Runtime, this Value, args []Value) (Value, error) {
	r.Pin(this) // want pins
	return 0, nil
}

func byAnother(r *Runtime, this Value, args []Value) (Value, error) {
	return r.boxed(this), nil // want pins
}

func holds(r *Runtime, this Value, args []Value) (Value, error) {
	r.hold(args) // want holds
	return 0, nil
}

// A scope of the handles is none of what is held.
func holdsInHandles(r *Runtime, this Value, args []Value) (Value, error) {
	sc := r.OpenHandleScope()
	defer r.CloseHandleScope(sc)
	r.Pin(this)
	r.hold(args) // want holds
	return 0, nil
}

func inScope(r *Runtime, this Value, args []Value) (Value, error) {
	sc := r.openHeld()
	r.hold(args)
	v := r.boxed(this)
	r.closeHeld(sc)
	return r.scoped(v), nil
}

func deferred(r *Runtime, this Value, args []Value) (Value, error) {
	defer r.closeHeld(r.openHeld())
	r.hold(args)
	return r.boxed(this), nil
}

// A scope of one block is none behind it.
func deferredInBlock(r *Runtime, this Value, args []Value) (Value, error) {
	if this != 0 {
		defer r.closeHeld(r.openHeld())
		r.hold(args)
	}
	return r.boxed(this), nil // want pins
}

func afterwards(r *Runtime, this Value, args []Value) (Value, error) {
	sc := r.openHeld()
	r.hold(args)
	r.closeHeld(sc)
	return r.boxed(this), nil // want pins
}

func before(r *Runtime, this Value, args []Value) (Value, error) {
	v := r.boxed(this) // want pins
	sc := r.openHeld()
	r.Pin(v)
	r.closeHeld(sc)
	return v, nil
}

// A way out on which the scope is closed is none for what comes after it.
func eachWayOut(r *Runtime, this Value, args []Value) (Value, error) {
	sc := r.openHeld()
	if this == 0 {
		r.closeHeld(sc)
		return 0, nil
	}
	for _, a := range args {
		if a == 0 {
			r.closeHeld(sc)
			return 0, nil
		}
		r.Pin(a)
	}
	r.closeHeld(sc)
	return 0, nil
}

func onOneWayOut(r *Runtime, this Value, args []Value) (Value, error) {
	sc := r.openHeld()
	if this == 0 {
		return 0, nil // want holds pins
	}
	r.Pin(this)
	r.closeHeld(sc)
	return 0, nil
}

// Closed on one way that goes on.
func closedForSome(r *Runtime, this Value, args []Value) (Value, error) {
	sc := r.openHeld()
	if this == 0 {
		r.closeHeld(sc)
	}
	r.Pin(this) // want pins
	return 0, nil
}

// What a built-in calls of another is that one's to let go of.
func another(r *Runtime, this Value, args []Value) (Value, error) {
	v, err := pins(r, this, args)
	if err != nil {
		return 0, err
	}
	return call(r, v), nil
}

func call(r *Runtime, f Value) Value {
	v, _ := table[f](r, f, nil)
	return v
}

var table []NativeFunc

func init() {
	table = []NativeFunc{pins, byAnother, holds, holdsInHandles, inScope, deferred, deferredInBlock, afterwards, before, eachWayOut, onOneWayOut,
		closedForSome, another, (*Runtime).method, unknown, unknownMaker, later, hostsOwn, known, knownNot, loop}
}

// A method is a built-in as what it is made a value of.
func (r *Runtime) method(this Value, args []Value) (Value, error) {
	r.Pin(this) // want pins
	return 0, nil
}

// Nothing says what these call: each may keep something.
func unknown(r *Runtime, this Value, args []Value) (Value, error) {
	return r.code(r), nil // want holds pins
}

func unknownMaker(r *Runtime, this Value, args []Value) (Value, error) {
	return this.maker().make(r), nil // want holds pins
}

func (v Value) maker() maker { return nil }

// A job has a scope of its own.
func later(r *Runtime, this Value, args []Value) (Value, error) {
	r.EnqueueJob(func() { r.Pin(this) })
	return 0, nil
}

// Code of the host's that a built-in calls itself.
func hostsOwn(r *Runtime, this Value, args []Value) (Value, error) {
	r.host(r) // want holds pins
	return 0, nil
}

// A reason is given for what step calls, that it is not pinning, and for what stepped
// does, that it is not leaving, which says nothing of pinning.
func known(r *Runtime, this Value, args []Value) (Value, error) {
	return step(r, this), nil
}

func knownNot(r *Runtime, this Value, args []Value) (Value, error) {
	return stepped(r, this), nil // want pins
}

func step(r *Runtime, v Value) Value    { return next(r, v) }
func stepped(r *Runtime, v Value) Value { return next(r, v) }

var next = pinning

func pinning(r *Runtime, v Value) Value { r.Pin(v); return v }

// The handlers' table, whose loop a built-in comes to as it calls a script.
var handlers = []func(v Value, r *Runtime) Value{handled, leaving}

func handled(v Value, r *Runtime) Value { return r.scoped(v) }

func leaving(v Value, r *Runtime) Value { return v }

func loop(r *Runtime, this Value, args []Value) (Value, error) {
	return handlers[this](this, r), nil
}

// fromNative is called by assembly alone, as is scopedLeaf.
func fromNative(r *Runtime, v Value) {
	r.Pin(v) // want pins
}

func scopedLeaf(r *Runtime, v Value) {
	r.scoped(v)
}

// hosts is always in a scope, whatever it is given.
func hosts(fn NativeFunc) NativeFunc {
	return func(r *Runtime, this Value, args []Value) (Value, error) {
		return fn(r, this, args) // want holds pins
	}
}

func hostsInScope(fn NativeFunc) NativeFunc {
	return func(r *Runtime, this Value, args []Value) (Value, error) {
		sc := r.openHeld()
		v, err := fn(r, this, args)
		r.closeHeld(sc)
		return v, err
	}
}

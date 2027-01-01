package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// WeakRef and FinalizationRegistry backed by Runtime.heap's weak-sweeper phase.

// weakRefData is a WeakRef's target (held weakly; not traced in TracePayload).
type weakRefData struct {
	target Value
}

// finalizationCell is one registration in a FinalizationRegistry.
// Target and token are held weakly (not traced); held is traced strongly so
// it survives to be passed to the cleanup callback (TestHeapFinalizationStrongHolding).
type finalizationCell struct {
	registry     Object
	target       Value
	held         Value
	token        Value
	hasTok       bool
	unregistered bool
	queued       bool
}

// finalizationData is a FinalizationRegistry's state.
type finalizationData struct {
	cleanup Value
	cells   []*finalizationCell
	ctx     Value
	// seen is how many of cells the last collection visited, which writes
	// nothing into a cell but undefined.
	seen seenCount
	// retired is how many of cells have had their callback, whose cells are left
	// until they are half of all (prune).
	retired int
}

// prune lets go of the retired registrations of the registry reg once they are half of
// all: a look at every cell after each callback would be one for each pair of them.
func (d *finalizationData) prune(r *Runtime, reg Object) {
	if d.retired != 0 && 2*d.retired >= len(d.cells) {
		d.retired = 0
		d.drop(r, reg, func(c *finalizationCell) bool { return c.unregistered })
	}
}

// drop takes the cells that gone says from the list of the registry reg.
func (d *finalizationData) drop(r *Runtime, reg Object, gone func(*finalizationCell) bool) {
	kept, seen := d.cells[:0], seenCount(0)
	for i, c := range d.cells {
		if gone(c) {
			continue
		}
		if kept = append(kept, c); i < int(d.seen) {
			seen++
		}
	}
	clear(d.cells[len(kept):])
	d.cells, d.seen = kept, seen
	r.heap.ObjectBarrier(heap.Ref(reg))
}

// TracePayload traces the cleanup callback, async context, and every active
// cell's held value strongly (never tracing target or unregister token).
func (d *finalizationData) TracePayload(v *heap.Visitor) {
	if d == nil {
		return
	}
	v.VisitValue(d.cleanup.HeapValue())
	v.VisitValue(d.ctx.HeapValue())
	for _, c := range d.cells[d.seen.from(v, len(d.cells)):] {
		if c != nil && !c.unregistered {
			v.VisitValue(c.held.HeapValue())
		}
	}
}

// canBeWeak reports whether a value may be a weak target: an object or an
// unregistered symbol.
func (r *Runtime) canBeWeak(v Value) bool {
	if v.IsObject() {
		return true
	}
	if v.IsSymbol() {
		return !r.isRegisteredSymbol(v.Symbol())
	}
	return false
}

func weakRefCtorFn(rt *Runtime, _ Value, args []Value) (Value, error) {
	if !rt.Constructing() {
		return Undefined, rt.throwTypeError("WeakRef requires new")
	}
	target := arg(args, 0)
	if !rt.canBeWeak(target) {
		return Undefined, rt.throwTypeError("a WeakRef target must be an object or an unregistered symbol")
	}
	wrProto := rt.objFn(rt.currentCallee()).capture(0).Object()
	o := rt.newObj(wrProto, ClassWeakRef)
	rt.objSetData(o, &weakRefData{target: target})
	rt.weakRefs = append(rt.weakRefs, o)
	rt.keepDuringJob(target)
	return Obj(o), nil
}

func finalizationRegistryCtorFn(rt *Runtime, _ Value, args []Value) (Value, error) {
	if !rt.Constructing() {
		return Undefined, rt.throwTypeError("FinalizationRegistry requires new")
	}
	cleanup := arg(args, 0)
	if !rt.isCallable(cleanup) {
		return Undefined, rt.throwTypeError("a FinalizationRegistry requires a cleanup callback")
	}
	frProto := rt.objFn(rt.currentCallee()).capture(0).Object()
	o := rt.newObj(frProto, ClassFinalizationRegistry)
	rt.objSetData(o, &finalizationData{cleanup: cleanup, ctx: rt.asyncCtx})
	rt.finalizers = append(rt.finalizers, o)
	return Obj(o), nil
}

func (r *Runtime) initWeakRefBuiltins() {
	wrProto := r.newObj(r.proto.object, ClassObject)
	r.newCtorWith("WeakRef", 1, wrProto, weakRefCtorFn, Obj(wrProto))

	r.defMethod(wrProto, "deref", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if !this.IsObject() || rt.objClass(this.Object()) != ClassWeakRef {
			return Undefined, rt.throwTypeError("WeakRef.prototype.deref called on an incompatible receiver")
		}
		d, ok := rt.objData(this.Object()).(*weakRefData)
		if !ok {
			return Undefined, rt.throwTypeError("WeakRef.prototype.deref called on an uninitialized WeakRef")
		}
		if d.target.IsUndefined() {
			return Undefined, nil
		}
		rt.keepDuringJob(d.target)
		return d.target, nil
	})
	r.defToStringTag(wrProto, "WeakRef")

	frProto := r.newObj(r.proto.object, ClassObject)
	r.newCtorWith("FinalizationRegistry", 1, frProto, finalizationRegistryCtorFn, Obj(frProto))

	registryOf := func(rt *Runtime, this Value, name string) (*finalizationData, error) {
		if !this.IsObject() || rt.objClass(this.Object()) != ClassFinalizationRegistry {
			return nil, rt.throwTypeError("%s called on an incompatible receiver", name)
		}
		d, ok := rt.objData(this.Object()).(*finalizationData)
		if !ok {
			return nil, rt.throwTypeError("%s called on an uninitialized FinalizationRegistry", name)
		}
		return d, nil
	}

	r.defMethod(frProto, "register", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		d, err := registryOf(rt, this, "FinalizationRegistry.prototype.register")
		if err != nil {
			return Undefined, err
		}
		target, held, token := arg(args, 0), arg(args, 1), arg(args, 2)
		if !rt.canBeWeak(target) {
			return Undefined, rt.throwTypeError("the target must be an object or an unregistered symbol")
		}
		if rt.StrictEquals(target, held) {
			return Undefined, rt.throwTypeError("the held value cannot be the target itself")
		}
		hasTok := !token.IsUndefined()
		if hasTok && !rt.canBeWeak(token) {
			return Undefined, rt.throwTypeError("the unregister token must be an object or an unregistered symbol")
		}
		cell := &finalizationCell{
			target: target,
			held:   held,
			hasTok: hasTok,
		}
		if hasTok {
			cell.token = token
		}
		d.cells = append(d.cells, cell)
		rt.watchForCollection(this.Object(), cell, target)
		return Undefined, nil
	})

	r.defMethod(frProto, "unregister", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		d, err := registryOf(rt, this, "FinalizationRegistry.prototype.unregister")
		if err != nil {
			return Undefined, err
		}
		token := arg(args, 0)
		if !rt.canBeWeak(token) {
			return Undefined, rt.throwTypeError("the unregister token must be an object or an unregistered symbol")
		}
		removed := false
		d.drop(rt, this.Object(), func(c *finalizationCell) bool {
			if !c.hasTok || c.token.IsUndefined() || !rt.StrictEquals(c.token, token) {
				return false
			}
			c.unregistered = true
			c.held = Undefined
			c.token = Undefined
			c.hasTok = false
			removed = true
			return true
		})
		return Bool(removed), nil
	})

	r.defToStringTag(frProto, "FinalizationRegistry")
}

// isRegisteredSymbol reports whether a symbol came from Symbol.for.
func (r *Runtime) isRegisteredSymbol(sym Symbol) bool {
	if sym == 0 {
		return false
	}
	return r.symbolRegistered(sym)
}

package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// Proxy and Reflect.
//
// A proxy intercepts the internal methods of an object. Every property path in
// the engine therefore has to ask, before doing anything else, whether the
// object it is about to operate on is a proxy -- which is why proxyData is
// checked at the top of getProp, setProp and their relatives rather than being
// handled as an exotic class alongside Array.
//
// Reflect exposes the same internal methods as ordinary functions. It exists
// mainly so that a proxy trap can forward to the default behaviour without
// reimplementing it, which is why the two are defined together.

// proxyData holds a proxy's target and handler.
type proxyData struct {
	target  Object
	handler Object
	// revoked proxies throw on every operation, which is what the revoke
	// function produced by Proxy.revocable turns on.
	revoked bool
	// sandbox is set for a context's global scope, which forwards to it
	// rather than to a handler; see contextify.go.
	sandbox Object
	// callable and constructor are whether the target was, when the proxy
	// was made, which is what decides whether the proxy is: asked of a chain
	// of proxies it is one question, not one per link.
	callable, constructor bool
}

// TracePayload traces every engine-heap reference held by a proxy.
func (p *proxyData) TracePayload(v *heap.Visitor) {
	if p == nil {
		return
	}
	if p.target != 0 {
		v.VisitRef(heap.Ref(p.target))
	}
	if p.handler != 0 {
		v.VisitRef(heap.Ref(p.handler))
	}
	if p.sandbox != 0 {
		v.VisitRef(heap.Ref(p.sandbox))
	}
}

// proxyOf returns an object's proxy state, or nil if it is not a proxy.
func (r *Runtime) proxyOf(o Object) *proxyData {
	if o == 0 {
		return nil
	}
	h := r.head(o)
	if headClass(h) != ClassProxy {
		return nil
	}
	p, _ := r.refs.Payload(h).(*proxyData)
	return p
}

// trap looks up a handler method, reporting whether the proxy defines one.
func (r *Runtime) trap(p *proxyData, name string) (Value, bool, error) {
	if p.revoked {
		return Undefined, false, r.throwTypeError("cannot perform an operation on a revoked proxy")
	}
	// A context's global has no handler: what it does not forward to its
	// sandbox is the realm's global object's to answer.
	if p.sandbox != 0 {
		return Undefined, false, nil
	}
	v, err := r.getProp(p.handler, r.atoms.intern(name), Obj(p.handler))
	if err != nil {
		return Undefined, false, err
	}
	if v.IsNullish() {
		return Undefined, false, nil
	}
	if !r.isCallable(v) {
		return Undefined, false, r.throwTypeError("the %q trap is not a function", name)
	}
	return v, true, nil
}

// proxyGet implements the get trap.
func (r *Runtime) proxyGet(p *proxyData, key Atom, receiver Value) (Value, error) {
	if err := r.nest(); err != nil {
		return Undefined, err
	}
	defer r.unnest()
	if p.sandbox != 0 {
		return r.sandboxGet(p, key, receiver)
	}
	fn, ok, err := r.trap(p, "get")
	if err != nil {
		return Undefined, err
	}
	if !ok {
		return r.getProp(p.target, key, receiver)
	}
	res, err := r.call(fn, Obj(p.handler), []Value{
		Obj(p.target), r.keyToValue(key), receiver,
	})
	if err != nil {
		return Undefined, err
	}
	// A property the target has promised not to change is one the trap may not
	// report differently: that promise is what other code is entitled to rely
	// on, and a proxy may not break it.
	cur, err := r.ownPropDesc(p.target, key)
	if err != nil || cur == nil || cur.configurable {
		return res, err
	}
	switch {
	case cur.isData() && !cur.writable && !r.SameValue(res, cur.value):
		return Undefined, r.throwTypeError(
			"the proxy \"get\" trap reported a different value for the "+
				"non-writable, non-configurable property %q", r.atoms.name(key))
	case cur.isAccessor() && cur.getter == 0 && !res.IsUndefined():
		return Undefined, r.throwTypeError(
			"the proxy \"get\" trap reported a value for %q, which has no getter",
			r.atoms.name(key))
	}
	return res, nil
}

// proxySet implements the set trap.
func (r *Runtime) proxySet(p *proxyData, key Atom, val, receiver Value, strict bool) (bool, error) {
	if err := r.nest(); err != nil {
		return false, err
	}
	defer r.unnest()
	if p.sandbox != 0 {
		return r.sandboxSet(p, key, val, strict)
	}
	fn, ok, err := r.trap(p, "set")
	if err != nil {
		return false, err
	}
	if !ok {
		// The receiver stays what it was: an ordinary set on the target ends
		// by defining the property on the receiver, which is this proxy, and
		// that goes through its traps again.
		return r.setProp(p.target, key, val, receiver, strict)
	}
	res, err := r.call(fn, Obj(p.handler), []Value{
		Obj(p.target), r.keyToValue(key), val, receiver,
	})
	if err != nil {
		return false, err
	}
	// A set trap that reports failure is a TypeError in strict mode, which is
	// the only way an assignment learns it did not happen.
	if !r.Truthy(res) {
		if strict {
			return false, r.throwTypeError("the proxy \"set\" trap returned false for %q",
				r.atoms.name(key))
		}
		return false, nil
	}
	cur, err := r.ownPropDesc(p.target, key)
	if err != nil || cur == nil || cur.configurable {
		return err == nil, err
	}
	switch {
	case cur.isData() && !cur.writable && !r.SameValue(val, cur.value):
		return false, r.throwTypeError(
			"the proxy \"set\" trap claimed to write the non-writable, "+
				"non-configurable property %q", r.atoms.name(key))
	case cur.isAccessor() && cur.setter == 0:
		return false, r.throwTypeError(
			"the proxy \"set\" trap claimed to write %q, which has no setter",
			r.atoms.name(key))
	}
	return true, nil
}

// proxyHas implements the has trap.
func (r *Runtime) proxyHas(p *proxyData, key Atom) (bool, error) {
	if err := r.nest(); err != nil {
		return false, err
	}
	defer r.unnest()
	if p.sandbox != 0 {
		return r.sandboxHas(p, key)
	}
	fn, ok, err := r.trap(p, "has")
	if err != nil {
		return false, err
	}
	if !ok {
		// Forwarded to the target, whose own trap -- or the recursion a
		// cycle makes -- may fail, which is the answer's to report.
		return r.hasPropErr(p.target, key)
	}
	res, err := r.call(fn, Obj(p.handler), []Value{Obj(p.target), r.keyToValue(key)})
	if err != nil {
		return false, err
	}
	if !r.Truthy(res) {
		// A property that cannot be deleted cannot be denied either, nor any
		// of a target that may not change. The target is asked as anything
		// would ask it -- an array for its length, a string for its
		// characters, a proxy through its traps -- not read off its table.
		desc, err := r.ownPropDesc(p.target, key)
		if err != nil {
			return false, err
		}
		if desc != nil {
			if !desc.configurable {
				return false, r.throwTypeError(
					"the proxy \"has\" trap denied the non-configurable property %q",
					r.atoms.name(key))
			}
			ext, err := r.isExtensibleOf(p.target)
			if err != nil {
				return false, err
			}
			if !ext {
				return false, r.throwTypeError(
					"the proxy \"has\" trap denied the property %q of a non-extensible target",
					r.atoms.name(key))
			}
		}
	}
	return r.Truthy(res), nil
}

// proxyDelete implements the deleteProperty trap.
func (r *Runtime) proxyDelete(p *proxyData, key Atom, strict bool) (bool, error) {
	if err := r.nest(); err != nil {
		return false, err
	}
	defer r.unnest()
	if p.sandbox != 0 {
		return r.sandboxDelete(p, key)
	}
	fn, ok, err := r.trap(p, "deleteProperty")
	if err != nil {
		return false, err
	}
	if !ok {
		return r.deleteProp(p.target, key, strict)
	}
	res, err := r.call(fn, Obj(p.handler), []Value{Obj(p.target), r.keyToValue(key)})
	if err != nil {
		return false, err
	}
	if !r.Truthy(res) {
		// A trap that refuses is a delete that failed, which strict mode
		// reports the same way as any other.
		return false, r.assignFailed(key, strict, "cannot delete property %q")
	}
	cur, err := r.ownPropDesc(p.target, key)
	if err != nil {
		return false, err
	}
	if cur == nil {
		return true, nil
	}
	if !cur.configurable {
		return false, r.throwTypeError(
			"the proxy \"deleteProperty\" trap deleted the non-configurable property %q",
			r.atoms.name(key))
	}
	// Nothing may be removed from a target that has been sealed against it.
	ext, err := r.isExtensibleOf(p.target)
	if err != nil {
		return false, err
	}
	if !ext {
		return false, r.throwTypeError(
			"the proxy \"deleteProperty\" trap deleted %q from a non-extensible target",
			r.atoms.name(key))
	}
	return true, nil
}

// proxyOwnKeys implements the ownKeys trap.
func (r *Runtime) proxyOwnKeys(p *proxyData) ([]Atom, error) {
	if err := r.nest(); err != nil {
		return nil, err
	}
	defer r.unnest()
	if p.sandbox != 0 {
		return r.sandboxOwnKeys(p)
	}
	fn, ok, err := r.trap(p, "ownKeys")
	if err != nil {
		return nil, err
	}
	if !ok {
		return r.ownKeysOf(p.target, true)
	}
	res, err := r.call(fn, Obj(p.handler), []Value{Obj(p.target)})
	if err != nil {
		return nil, err
	}
	items, err := r.arrayToSlice(res)
	if err != nil {
		return nil, err
	}
	sc := r.openHeld()
	defer r.closeHeld(sc)
	r.holdValues(items)
	keys := make([]Atom, 0, len(items))
	seen := make(map[Atom]bool, len(items))
	for _, it := range items {
		// Only a property key is a property key: a number in the list is a
		// mistake rather than something to coerce.
		if !it.IsString() && !it.IsSymbol() {
			return nil, r.throwTypeError(
				"the proxy \"ownKeys\" trap must return strings and symbols")
		}
		k, err := r.toPropertyKey(it)
		if err != nil {
			return nil, err
		}
		if seen[k] {
			return nil, r.throwTypeError(
				"the proxy \"ownKeys\" trap returned %q twice", r.atoms.name(k))
		}
		r.pinKey(k)
		seen[k] = true
		keys = append(keys, k)
	}

	// A key that cannot be deleted has to be listed, and a non-extensible
	// target's list has to be exactly its own. The target is asked, in the
	// standard's order, as anything would ask it: its keys and their
	// descriptors are an array's length, a string's characters, a lazy
	// prototype, and a proxy's traps' answers, not its table.
	targetExt, err := r.isExtensibleOf(p.target)
	if err != nil {
		return nil, err
	}
	targetKeys, err := r.ownKeysOf(p.target, true)
	if err != nil {
		return nil, err
	}
	r.pinKeys(targetKeys)
	var fixed, loose []Atom
	for _, k := range targetKeys {
		desc, err := r.ownPropDesc(p.target, k)
		if err != nil {
			return nil, err
		}
		if desc != nil && !desc.configurable {
			fixed = append(fixed, k)
		} else {
			loose = append(loose, k)
		}
	}
	if targetExt && len(fixed) == 0 {
		return keys, nil
	}
	unchecked := make(map[Atom]bool, len(keys))
	for _, k := range keys {
		unchecked[k] = true
	}
	for _, k := range fixed {
		if !unchecked[k] {
			return nil, r.throwTypeError(
				"the proxy \"ownKeys\" trap omitted the non-configurable property %q",
				r.atoms.name(k))
		}
		delete(unchecked, k)
	}
	if targetExt {
		return keys, nil
	}
	for _, k := range loose {
		if !unchecked[k] {
			return nil, r.throwTypeError(
				"the proxy \"ownKeys\" trap omitted a property of a non-extensible target")
		}
		delete(unchecked, k)
	}
	for _, k := range keys {
		if unchecked[k] {
			return nil, r.throwTypeError(
				"the proxy \"ownKeys\" trap invented %q on a non-extensible target",
				r.atoms.name(k))
		}
	}
	return keys, nil
}

// The invariants.
//
// A trap may lie, but not about anything a caller could already have observed
// and relied on. A non-configurable property cannot be made to disappear, a
// non-extensible object cannot gain one, and a prototype that cannot change
// cannot be reported as something else. Enforcing that is most of what
// separates a proxy from an object with clever getters, and is why each trap
// below compares its answer against the target before returning it.

// proxyGetPrototypeOf implements the getPrototypeOf trap.
func (r *Runtime) proxyGetPrototypeOf(p *proxyData) (Value, error) {
	if err := r.nest(); err != nil {
		return Undefined, err
	}
	defer r.unnest()
	fn, ok, err := r.trap(p, "getPrototypeOf")
	if err != nil {
		return Undefined, err
	}
	if !ok {
		return r.protoOf(p.target)
	}
	res, err := r.call(fn, Obj(p.handler), []Value{Obj(p.target)})
	if err != nil {
		return Undefined, err
	}
	if !res.IsObject() && !res.IsNull() {
		return Undefined, r.throwTypeError(
			"the proxy \"getPrototypeOf\" trap must return an object or null")
	}
	// A target that can still change its prototype may be reported as
	// anything; one that cannot must be reported truthfully.
	ext, err := r.isExtensibleOf(p.target)
	if err != nil {
		return Undefined, err
	}
	if !ext {
		want, err := r.protoOf(p.target)
		if err != nil {
			return Undefined, err
		}
		if !r.SameValue(res, want) {
			return Undefined, r.throwTypeError(
				"the proxy \"getPrototypeOf\" trap disagrees with a non-extensible target")
		}
	}
	return res, nil
}

// proxySetPrototypeOf implements the setPrototypeOf trap.
func (r *Runtime) proxySetPrototypeOf(p *proxyData, proto Value) (bool, error) {
	if err := r.nest(); err != nil {
		return false, err
	}
	defer r.unnest()
	fn, ok, err := r.trap(p, "setPrototypeOf")
	if err != nil {
		return false, err
	}
	if !ok {
		if pp := r.proxyOf(p.target); pp != nil {
			return r.proxySetPrototypeOf(pp, proto)
		}
		// The ordinary path, cycle check and all: forwarding to the target is
		// forwarding to what the target would have done itself.
		return r.setProtoOfChecked(p.target, proto), nil
	}
	res, err := r.call(fn, Obj(p.handler), []Value{Obj(p.target), proto})
	if err != nil {
		return false, err
	}
	if !r.Truthy(res) {
		return false, nil
	}
	ext, err := r.isExtensibleOf(p.target)
	if err != nil {
		return false, err
	}
	if !ext {
		want, err := r.protoOf(p.target)
		if err != nil {
			return false, err
		}
		if !r.SameValue(proto, want) {
			return false, r.throwTypeError(
				"the proxy \"setPrototypeOf\" trap changed the prototype of a non-extensible target")
		}
	}
	return true, nil
}

// proxyIsExtensible implements the isExtensible trap.
func (r *Runtime) proxyIsExtensible(p *proxyData) (bool, error) {
	if err := r.nest(); err != nil {
		return false, err
	}
	defer r.unnest()
	fn, ok, err := r.trap(p, "isExtensible")
	if err != nil {
		return false, err
	}
	if !ok {
		return r.isExtensibleOf(p.target)
	}
	res, err := r.call(fn, Obj(p.handler), []Value{Obj(p.target)})
	if err != nil {
		return false, err
	}
	targetExt, err := r.isExtensibleOf(p.target)
	if err != nil {
		return false, err
	}
	// Extensibility is not something a proxy may misreport at all: a caller
	// that saw an object as sealed must not later see it as open.
	if r.Truthy(res) != targetExt {
		return false, r.throwTypeError(
			"the proxy \"isExtensible\" trap disagrees with its target")
	}
	return r.Truthy(res), nil
}

// proxyPreventExtensions implements the preventExtensions trap.
func (r *Runtime) proxyPreventExtensions(p *proxyData) (bool, error) {
	if err := r.nest(); err != nil {
		return false, err
	}
	defer r.unnest()
	fn, ok, err := r.trap(p, "preventExtensions")
	if err != nil {
		return false, err
	}
	if !ok {
		if pp := r.proxyOf(p.target); pp != nil {
			return r.proxyPreventExtensions(pp)
		}
		if !r.canPreventExtensions(p.target) {
			return false, nil
		}
		r.objClearFlags(p.target, objExtensible)
		return true, nil
	}
	res, err := r.call(fn, Obj(p.handler), []Value{Obj(p.target)})
	if err != nil {
		return false, err
	}
	targetExt, err := r.isExtensibleOf(p.target)
	if err != nil {
		return false, err
	}
	if r.Truthy(res) && targetExt {
		return false, r.throwTypeError(
			"the proxy \"preventExtensions\" trap reported success on an extensible target")
	}
	return r.Truthy(res), nil
}

// proxyGetOwnPropertyDescriptor implements the getOwnPropertyDescriptor trap.
func (r *Runtime) proxyGetOwnPropertyDescriptor(p *proxyData, key Atom) (Value, error) {
	if err := r.nest(); err != nil {
		return Undefined, err
	}
	defer r.unnest()
	if p.sandbox != 0 {
		return r.sandboxOwnDescriptor(p, key)
	}
	fn, ok, err := r.trap(p, "getOwnPropertyDescriptor")
	if err != nil {
		return Undefined, err
	}
	if !ok {
		return r.ownDescriptorOf(p.target, key)
	}
	res, err := r.call(fn, Obj(p.handler), []Value{Obj(p.target), r.keyToValue(key)})
	if err != nil {
		return Undefined, err
	}
	if !res.IsObject() && !res.IsUndefined() {
		return Undefined, r.throwTypeError(
			"the proxy \"getOwnPropertyDescriptor\" trap must return an object or undefined")
	}
	target, err := r.ownPropDesc(p.target, key)
	if err != nil {
		return Undefined, err
	}
	sc := r.openHeld()
	defer r.closeHeld(sc)
	r.heap.PinValue(res.HeapValue())
	r.hold(target)
	ext, err := r.isExtensibleOf(p.target)
	if err != nil {
		return Undefined, err
	}
	if res.IsUndefined() {
		// A property that cannot be deleted cannot be hidden either, and one
		// cannot be removed from a non-extensible object.
		if target != nil && !target.configurable {
			return Undefined, r.throwTypeError(
				"the proxy \"getOwnPropertyDescriptor\" trap hid the non-configurable property %q",
				r.atoms.name(key))
		}
		if target != nil && !ext {
			return Undefined, r.throwTypeError(
				"the proxy \"getOwnPropertyDescriptor\" trap hid a property of a non-extensible target")
		}
		return Undefined, nil
	}
	if target == nil && !ext {
		return Undefined, r.throwTypeError(
			"the proxy \"getOwnPropertyDescriptor\" trap invented a property on a non-extensible target")
	}
	d, err := r.toDescriptor(res)
	if err != nil {
		return Undefined, err
	}
	completeDescriptor(d)
	// With no property on the target there is nothing to be incompatible with;
	// an extensible target may grow one.
	if target != nil && !r.validateRedefine(target, d) {
		return Undefined, r.throwTypeError(
			"the proxy \"getOwnPropertyDescriptor\" trap reported %q incompatibly "+
				"with the target", r.atoms.name(key))
	}
	if !d.configurable {
		// A property the trap calls permanent has to be one the target agrees
		// is permanent, or the promise is the proxy's to break.
		if target == nil || target.configurable {
			return Undefined, r.throwTypeError(
				"the proxy \"getOwnPropertyDescriptor\" trap reported %q as "+
					"non-configurable, which the target does not",
				r.atoms.name(key))
		}
		if d.hasWritable && !d.writable && target.isData() && target.writable {
			return Undefined, r.throwTypeError(
				"the proxy \"getOwnPropertyDescriptor\" trap reported %q as "+
					"non-writable, which the target does not", r.atoms.name(key))
		}
	}
	return res, nil
}

// proxyDefineProperty implements the defineProperty trap.
func (r *Runtime) proxyDefineProperty(p *proxyData, key Atom, desc Value) (bool, error) {
	if err := r.nest(); err != nil {
		return false, err
	}
	defer r.unnest()
	if p.sandbox != 0 {
		return r.sandboxDefine(p, key, desc)
	}
	fn, ok, err := r.trap(p, "defineProperty")
	if err != nil {
		return false, err
	}
	if !ok {
		if pp := r.proxyOf(p.target); pp != nil {
			return r.proxyDefineProperty(pp, key, desc)
		}
		d, err := r.toDescriptor(desc)
		if err != nil {
			return false, err
		}
		// A refusal is reported rather than thrown: what the caller does about
		// it is the caller's to decide, and Reflect.defineProperty answers
		// false where Object.defineProperty throws.
		return r.defineHeld(p.target, key, d)
	}
	res, err := r.call(fn, Obj(p.handler), []Value{Obj(p.target), r.keyToValue(key), desc})
	if err != nil {
		return false, err
	}
	if !r.Truthy(res) {
		return false, nil
	}
	d, err := r.toDescriptor(desc)
	if err != nil {
		return false, err
	}
	sc := r.openHeld()
	defer r.closeHeld(sc)
	r.hold(d)
	target, err := r.ownPropDesc(p.target, key)
	if err != nil {
		return false, err
	}
	r.hold(target)
	ext, err := r.isExtensibleOf(p.target)
	if err != nil {
		return false, err
	}
	settingPermanent := d.hasConfigurable && !d.configurable
	if target == nil {
		if !ext {
			return false, r.throwTypeError(
				"the proxy \"defineProperty\" trap added a property to a non-extensible target")
		}
		if settingPermanent {
			return false, r.throwTypeError(
				"the proxy \"defineProperty\" trap made %q non-configurable on a "+
					"target that does not have it", r.atoms.name(key))
		}
		return true, nil
	}
	if !r.validateRedefine(target, d) {
		return false, r.throwTypeError(
			"the proxy \"defineProperty\" trap redefined %q incompatibly with the target",
			r.atoms.name(key))
	}
	if settingPermanent && target.configurable {
		return false, r.throwTypeError(
			"the proxy \"defineProperty\" trap made the configurable property %q permanent",
			r.atoms.name(key))
	}
	if target.isData() && !target.configurable && target.writable &&
		d.hasWritable && !d.writable {
		return false, r.throwTypeError(
			"the proxy \"defineProperty\" trap made the writable, non-configurable "+
				"property %q read-only", r.atoms.name(key))
	}
	return true, nil
}

// ownPropDesc describes an object's own property, asking a proxy's trap when
// the object is one.
func (r *Runtime) ownPropDesc(o Object, key Atom) (*propDesc, error) {
	pp := r.proxyOf(o)
	if pp == nil {
		if r.objClass(o) == ClassModuleNamespace {
			if err := r.touchDeferred(o, key); err != nil {
				return nil, err
			}
		}
		// A function's prototype and caller are made when first asked for,
		// and this is asking.
		switch key {
		case atomPrototype:
			r.materializeFunctionProto(o)
		case atomCaller:
			r.materializeCaller(o)
		}
		return r.currentDescriptor(o, key)
	}
	v, err := r.proxyGetOwnPropertyDescriptor(pp, key)
	if err != nil || !v.IsObject() {
		return nil, err
	}
	d, err := r.toDescriptor(v)
	if err != nil {
		return nil, err
	}
	completeDescriptor(d)
	return d, nil
}

// isExtensibleOf reports whether an object is extensible, asking a proxy's trap
// when the object is one.
func (r *Runtime) isExtensibleOf(o Object) (bool, error) {
	if pp := r.proxyOf(o); pp != nil {
		return r.proxyIsExtensible(pp)
	}
	return r.objIsExtensible(o), nil
}

// completeDescriptor fills in the fields a partial descriptor left out, which
// the invariant checks compare against.
func completeDescriptor(d *propDesc) {
	if d.isAccessor() {
		d.hasGet, d.hasSet = true, true
	} else {
		d.hasValue, d.hasWritable = true, true
	}
	d.hasEnumerable, d.hasConfigurable = true, true
}

// protoOf returns an object's prototype, asking a proxy's trap when the object
// is one.
func (r *Runtime) protoOf(o Object) (Value, error) {
	if pp := r.proxyOf(o); pp != nil {
		return r.proxyGetPrototypeOf(pp)
	}
	return r.protoValue(o), nil
}

// protoValue renders an object's prototype as the null-or-object a trap sees.
func (r *Runtime) protoValue(o Object) Value {
	p := r.objProto(o)
	if p == 0 {
		return Null
	}
	return Obj(p)
}

// setProtoOf assigns a prototype, refusing when the object is sealed against it.
func (r *Runtime) setProtoOf(o Object, proto Value) bool {
	if !r.objIsExtensible(o) {
		return r.SameValue(proto, r.protoValue(o))
	}
	if info := infoOf[struct{}](r.objShape(o)); info != nil {
		// The chains through o change: their cells are invalid, and o is
		// registered with its new prototype when next asked (chainCell).
		info.invalidate()
	}
	switch {
	case proto.IsObject():
		r.objSetProto(o, proto.Object())
	case proto.IsNull():
		r.objSetProto(o, 0)
	default:
		return false
	}
	return true
}

// keyToValue converts an atom back to the string or symbol a trap receives.
func (r *Runtime) keyToValue(key Atom) Value {
	if sym := r.atoms.symbol(key); sym != 0 {
		return Sym(sym)
	}
	return Str(r.newString(r.atoms.name(key)))
}

// proxyCall implements the apply trap.
func (r *Runtime) proxyCall(p *proxyData, this Value, args []Value) (Value, error) {
	if err := r.nest(); err != nil {
		return Undefined, err
	}
	defer r.unnest()
	// The list may be one that only the caller's Go code has.
	sc := r.openHeld()
	defer r.closeHeld(sc)
	r.holdValues(args)
	fn, ok, err := r.trap(p, "apply")
	if err != nil {
		return Undefined, err
	}
	if !ok {
		return r.callObject(p.target, this, args, Undefined)
	}
	return r.call(fn, Obj(p.handler), []Value{
		Obj(p.target), this, Obj(r.newArrayFrom(args)),
	})
}

// proxyConstruct implements the construct trap.
func (r *Runtime) proxyConstruct(p *proxyData, args []Value, newTarget Value) (Value, error) {
	if err := r.nest(); err != nil {
		return Undefined, err
	}
	defer r.unnest()
	sc := r.openHeld()
	defer r.closeHeld(sc)
	r.holdValues(args)
	fn, ok, err := r.trap(p, "construct")
	if err != nil {
		return Undefined, err
	}
	if !ok {
		return r.constructWithTarget(Obj(p.target), args, newTarget)
	}
	res, err := r.call(fn, Obj(p.handler), []Value{
		Obj(p.target), Obj(r.newArrayFrom(args)), newTarget,
	})
	if err != nil {
		return Undefined, err
	}
	if !res.IsObject() {
		return Undefined, r.throwTypeError("the proxy \"construct\" trap must return an object")
	}
	return res, nil
}

// makeProxy is a proxy of args' target and handler. It has no prototype, as
// far as its layout says: that is its handler's to answer, and native code that
// walks a chain finds a proxy at its end (instanceOf of package mir).
func makeProxy(rt *Runtime, args []Value) (Object, error) {
	target, handler := arg(args, 0), arg(args, 1)
	if !target.IsObject() || !handler.IsObject() {
		return 0, rt.throwTypeError("Proxy requires an object target and handler")
	}
	o := rt.newObj(0, ClassProxy)
	rt.objSetData(o, &proxyData{target: target.Object(), handler: handler.Object(),
		callable: rt.objIsCallable(target.Object()), constructor: rt.isConstructor(target)})
	return o, nil
}

func proxyCtorFn(rt *Runtime, _ Value, args []Value) (Value, error) {
	if err := rt.requireNew("Proxy"); err != nil {
		return Undefined, err
	}
	o, err := makeProxy(rt, args)
	if err != nil {
		return Undefined, err
	}
	// Which is why new.target's prototype is not read, for the proxy to
	// be given.
	rt.usedNewTargetProto = true
	return Obj(o), nil
}

func proxyRevokeFn(rt *Runtime, _ Value, _ []Value) (Value, error) {
	if v := rt.capture(0); v.IsObject() {
		rt.objData(v.Object()).(*proxyData).revoked = true
		// Undefined is no reference, and the mark is told of those alone.
		rt.heap.FuncValues(heap.Ref(rt.currentCallee()))[0] = heap.Undefined
	}
	return Undefined, nil
}

func proxyRevocableFn(rt *Runtime, _ Value, args []Value) (Value, error) {
	o, err := makeProxy(rt, args)
	if err != nil {
		return Undefined, err
	}
	// The revocation function is anonymous, which a script can check.
	revoke := rt.newNativeFuncWith("", 0, proxyRevokeFn, Obj(o))
	res := rt.newObj(rt.proto.object, ClassObject)
	rt.objSetOwnRaw(res, rt.atoms.intern("proxy"), Obj(o), propDefault)
	rt.objSetOwnRaw(res, rt.atoms.intern("revoke"), Obj(revoke), propDefault)
	return Obj(res), nil
}

func (r *Runtime) initProxyBuiltins() {
	ctor := r.newCtorWith("Proxy", 2, r.newObj(r.proto.object, ClassObject), proxyCtorFn)
	// A proxy has no prototype of its own -- what `new Proxy(...)` returns is
	// the proxy, never an instance of anything -- so the constructor has no
	// prototype property to hand out.
	if pr := r.objGetOwn(ctor, atomPrototype); pr.ok() {
		pr.setFlags(pr.flags() | propConfigurable)
	}
	r.objDeleteOwn(ctor, atomPrototype)

	r.defMethod(ctor, "revocable", 2, proxyRevocableFn)
}

func (r *Runtime) initReflectBuiltins() {
	rf := r.newObj(r.proto.object, ClassObject)
	keyOrder[struct{}](r, rf, 0, "Reflect")
	r.defValue(r.global, "Reflect", Obj(rf))
	r.defToStringTag(rf, "Reflect")

	r.defMethod(rf, "get", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		if !target.IsObject() {
			return Undefined, rt.throwTypeError("Reflect.get requires an object")
		}
		key, err := rt.toPropertyKey(arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		receiver := target
		if len(args) > 2 {
			receiver = args[2]
		}
		return rt.getProp(target.Object(), key, receiver)
	})

	r.defMethod(rf, "set", 3, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		if !target.IsObject() {
			return Undefined, rt.throwTypeError("Reflect.set requires an object")
		}
		key, err := rt.toPropertyKey(arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		receiver := target
		if len(args) > 3 {
			receiver = args[3]
		}
		// Reflect.set reports success rather than throwing, which is what a
		// set trap forwards.
		ok, err := rt.setProp(target.Object(), key, arg(args, 2), receiver, false)
		if err != nil {
			return Undefined, err
		}
		return Bool(ok), nil
	})

	r.defMethod(rf, "has", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		if !target.IsObject() {
			return Undefined, rt.throwTypeError("Reflect.has requires an object")
		}
		key, err := rt.toPropertyKey(arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		has, err := rt.hasPropErr(target.Object(), key)
		return Bool(has), err
	})

	r.defMethod(rf, "deleteProperty", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		if !target.IsObject() {
			return Undefined, rt.throwTypeError("Reflect.deleteProperty requires an object")
		}
		key, err := rt.toPropertyKey(arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		ok, err := rt.deleteProp(target.Object(), key, false)
		if err != nil {
			return Undefined, err
		}
		return Bool(ok), nil
	})

	r.defMethod(rf, "ownKeys", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		if !target.IsObject() {
			return Undefined, rt.throwTypeError("Reflect.ownKeys requires an object")
		}
		var keys []Atom
		if p := rt.proxyOf(target.Object()); p != nil {
			var err error
			if keys, err = rt.proxyOwnKeys(p); err != nil {
				return Undefined, err
			}
		} else {
			var err error
			if keys, err = rt.ownKeysOf(target.Object(), true); err != nil {
				return Undefined, err
			}
		}
		out := make([]Value, len(keys))
		for i, k := range keys {
			if err := rt.tick(); err != nil {
				return Undefined, err
			}
			out[i] = rt.keyToValue(k)
		}
		return rt.arrayOf(out)
	})

	r.defMethod(rf, "getPrototypeOf", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		if !target.IsObject() {
			return Undefined, rt.throwTypeError("Reflect.getPrototypeOf requires an object")
		}
		if p := rt.proxyOf(target.Object()); p != nil {
			return rt.proxyGetPrototypeOf(p)
		}
		return rt.protoValue(target.Object()), nil
	})

	r.defMethod(rf, "setPrototypeOf", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		if !target.IsObject() {
			return Undefined, rt.throwTypeError("Reflect.setPrototypeOf requires an object")
		}
		proto := arg(args, 1)
		if !proto.IsObject() && !proto.IsNull() {
			return Undefined, rt.throwTypeError("the prototype must be an object or null")
		}
		if p := rt.proxyOf(target.Object()); p != nil {
			ok, err := rt.proxySetPrototypeOf(p, proto)
			return Bool(ok), err
		}
		return Bool(rt.setProtoOfChecked(target.Object(), proto)), nil
	})

	r.defMethod(rf, "defineProperty", 3, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		if !target.IsObject() {
			return Undefined, rt.throwTypeError("Reflect.defineProperty requires an object")
		}
		key, err := rt.toPropertyKey(arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		if p := rt.proxyOf(target.Object()); p != nil {
			ok, err := rt.proxyDefineProperty(p, key, arg(args, 2))
			return Bool(ok), err
		}
		rt.materializeFunctionProp(target.Object(), key)
		// Reading the descriptor may throw -- an attribute can be a getter --
		// and that error is the caller's, unlike a refusal to define, which is
		// the false this returns.
		d, err := rt.toDescriptor(arg(args, 2))
		if err != nil {
			return Undefined, err
		}
		ok, err := rt.defineHeld(target.Object(), key, d)
		return Bool(ok), err
	})

	r.defMethod(rf, "getOwnPropertyDescriptor", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		if !target.IsObject() {
			return Undefined, rt.throwTypeError("Reflect.getOwnPropertyDescriptor requires an object")
		}
		key, err := rt.toPropertyKey(arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		if p := rt.proxyOf(target.Object()); p != nil {
			return rt.proxyGetOwnPropertyDescriptor(p, key)
		}
		return rt.describeProperty(target.Object(), key)
	})

	r.defMethod(rf, "isExtensible", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		if !target.IsObject() {
			return Undefined, rt.throwTypeError("Reflect.isExtensible requires an object")
		}
		if p := rt.proxyOf(target.Object()); p != nil {
			ok, err := rt.proxyIsExtensible(p)
			return Bool(ok), err
		}
		return Bool(rt.objIsExtensible(target.Object())), nil
	})

	r.defMethod(rf, "preventExtensions", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		if !target.IsObject() {
			return Undefined, rt.throwTypeError("Reflect.preventExtensions requires an object")
		}
		if p := rt.proxyOf(target.Object()); p != nil {
			ok, err := rt.proxyPreventExtensions(p)
			return Bool(ok), err
		}
		if !rt.canPreventExtensions(target.Object()) {
			return False, nil
		}
		rt.objClearFlags(target.Object(), objExtensible)
		return True, nil
	})

	r.defMethod(rf, "apply", 3, func(rt *Runtime, this Value, args []Value) (Value, error) {
		// Unlike Function.prototype.apply, there is no shorthand for "no
		// arguments" here: the list is read as an array-like whatever it is,
		// and a primitive is refused.
		return rt.callArgumentList(arg(args, 0), arg(args, 1), arg(args, 2))
	})

	r.reflectConstructFn = r.defMethod(rf, "construct", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		if !rt.isConstructor(target) {
			return Undefined, rt.throwTypeError("Reflect.construct requires a constructor")
		}
		// new.target defaults to the constructor being run, which is what makes
		// the two-argument form behave like new.
		newTarget := target
		if len(args) > 2 {
			newTarget = args[2]
			if !rt.isConstructor(newTarget) {
				return Undefined, rt.throwTypeError(
					"the new.target given to Reflect.construct is not a constructor")
			}
		}
		callArgs, err := rt.argumentList(arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		defer rt.closeHeld(rt.openHeld())
		rt.holdValues(callArgs)
		return rt.constructWithTarget(target, callArgs, newTarget)
	})
}

// ownKeysOf lists an object's own keys, asking a proxy's trap when the object
// is one.
//
// Every operation that enumerates keys has to go through here rather than
// reading the property table: a proxy's own table is empty, and what it reports
// is whatever its trap says -- or, with no trap, whatever its target reports,
// which may be another proxy.
func (r *Runtime) ownKeysOf(o Object, includeSymbols bool) ([]Atom, error) {
	p := r.proxyOf(o)
	if p == nil {
		if r.objClass(o) == ClassModuleNamespace {
			if err := r.touchDeferredKeys(o); err != nil {
				return nil, err
			}
		}
		r.materializeFunctionProto(o)
		if r.objClass(o) == ClassFunction {
			r.materializeCaller(o)
		}
		keys := r.objOwnKeys(o, includeSymbols, r.atoms)
		return keys, r.countWalk(int64(len(keys)))
	}
	keys, err := r.proxyOwnKeys(p)
	if err != nil {
		return nil, err
	}
	if includeSymbols {
		return keys, nil
	}
	out := keys[:0:0]
	for _, k := range keys {
		if !r.atoms.IsSymbol(k) {
			out = append(out, k)
		}
	}
	return out, nil
}

// pinKeys makes the names of keys roots of the handle scope that is open:
// what lists an object's keys and then runs script -- a getter, a proxy's
// trap -- before it is done with them holds them in Go's memory, where the
// collector finds no atom.
func (r *Runtime) pinKeys(keys []Atom) {
	for _, k := range keys {
		if !k.IsIndex() {
			r.heap.PinAtom(uint32(k))
		}
	}
}

// ownDescriptorOf describes an own property, asking a proxy's trap when the
// object is one.
func (r *Runtime) ownDescriptorOf(o Object, key Atom) (Value, error) {
	if p := r.proxyOf(o); p != nil {
		return r.proxyGetOwnPropertyDescriptor(p, key)
	}
	return r.describeProperty(o, key)
}

// hasOwnPropOf reports whether an object has an own property, asking a proxy's
// getOwnPropertyDescriptor trap when the object is one.
func (r *Runtime) hasOwnPropOf(o Object, key Atom) (bool, error) {
	switch r.objClass(o) {
	case ClassProxy:
		if p := r.proxyOf(o); p != nil {
			desc, err := r.proxyGetOwnPropertyDescriptor(p, key)
			if err != nil {
				return false, err
			}
			return desc.IsObject(), nil
		}
	case ClassModuleNamespace:
		if err := r.touchDeferred(o, key); err != nil {
			return false, err
		}
		// Asking whether a namespace has an export reads it, since the
		// answer comes from the module's environment rather than from a
		// property table.
		d, err := r.namespaceDescriptor(o, key)
		if err != nil || d != nil {
			return d != nil, err
		}
	}
	return r.hasOwnProp(o, key), nil
}

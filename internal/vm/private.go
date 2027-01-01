package vm

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Private class members.
//
// A private name is not a string. Two classes may spell one the same way
// without sharing it, and neither may two evaluations of the same class:
//
//	function make() { return class { #x = 1; static read(o) { return o.#x } } }
//	const A = make(), B = make();
//	A.read(new B())                  // TypeError, not 1
//
// So the key is minted when the class is evaluated and kept in a hidden binding
// the class body closes over, which the compiler arranges. What is stored here
// is only what a key is and how a member reached through one behaves.
//
// The member itself is an ordinary property under that key, marked private so
// that no reflective operation reports it. A private method is stored on each
// instance rather than on the prototype: an object that merely inherits from
// the prototype is not an instance, and asking it for a private member has to
// fail.

// newPrivateName mints the key for one private name of one class evaluation.
//
// It is a symbol, so that it can be a property key without colliding with
// anything: no two calls return the same one, and nothing a script can write
// produces one at all.
func (r *Runtime) newPrivateName(name Atom) Value {
	return Sym(r.newSymbol(r.atoms.name(name), true))
}

// definePrivateAccessor adds a private getter or setter, joining it to the
// other half if that is already there.
func (r *Runtime) definePrivateAccessor(target Object, key Atom, fn Object, getter bool) {
	var get, set Object
	if p := r.objGetOwn(target, key); p.ok() && p.isAccessor() {
		if a := p.getterSetter(); a != 0 {
			get, set = r.accessorGetter(a), r.accessorSetter(a)
		}
	}
	if getter {
		get = fn
	} else {
		set = fn
	}
	r.objSetOwnRaw(target, key, r.newAccessor(get, set), propAccessor|propPrivate)
}

// privateMethods is the list of private methods and accessors an instance of a
// class carries.
//
// The functions are made once, when the class is evaluated, and shared by every
// instance -- two instances of a class have the same private method, not two
// equal ones -- so the list is built as the class body runs and copied onto
// each object as it is constructed.
type privateMethods struct {
	entries []privateMethod
}

func (m *privateMethods) TracePayload(v *heap.Visitor) {
	if m == nil {
		return
	}
	for _, e := range m.entries {
		v.VisitAtom(uint32(e.key))
		v.VisitValue(e.value.HeapValue())
	}
}

// privateMethod is one member: its key, the attributes and the value its
// property has in every instance. An accessor is one member, its two halves
// in one value.
type privateMethod struct {
	key   Atom
	flags propFlags
	value Value
}

// newPrivateMethods returns an empty list, wrapped so that it can live in a
// binding like any other value. Nothing a script can write reaches it.
func (r *Runtime) newPrivateMethods() Value {
	o := r.newObjExt(0, ClassObject, objExtensible)
	r.objSetData(o, &privateMethods{})
	return Obj(o)
}

func (r *Runtime) privateMethodsOf(v Value) *privateMethods {
	if !v.IsObject() {
		return nil
	}
	m, _ := r.objData(v.Object()).(*privateMethods)
	return m
}

// addPrivateMethod records one member of a class as the class body evaluates
// it: a method, or an accessor's half, joined to the other where the list has
// it.
func (r *Runtime) addPrivateMethod(list Value, key Atom, fn Value, op bytecode.Op) {
	m := r.privateMethodsOf(list)
	if m == nil || !fn.IsObject() {
		return
	}
	defer r.heap.ObjectBarrier(heap.Ref(list.Object()))
	if op == bytecode.OpAddPrivateMethod {
		m.entries = append(m.entries, privateMethod{key: key, flags: propPrivate, value: fn})
		return
	}
	var get, set Object
	i := slices.IndexFunc(m.entries, func(e privateMethod) bool { return e.key == key })
	if i >= 0 && m.entries[i].flags&propAccessor != 0 {
		old := m.entries[i].value.accessorPair()
		get, set = r.accessorGetter(old), r.accessorSetter(old)
	}
	if op == bytecode.OpAddPrivateGetter {
		get = fn.Object()
	} else {
		set = fn.Object()
	}
	pair := r.newAccessor(get, set)
	if i < 0 {
		i = len(m.entries)
		m.entries = append(m.entries, privateMethod{key: key, flags: propAccessor | propPrivate})
	}
	m.entries[i].value = pair
}

// installPrivateMethods gives one instance the private members of its class.
//
// It runs where the specification installs them: once `this` exists, which in a
// derived class is after super() has returned, and before any field
// initializer. A method is not writable, so assigning to one fails the way
// assigning to any method of a frozen shape would.
//
// A class gives every instance the same members in the same order, so each is
// added as the realm's cache of additions says an object of that layout was
// given it (deepStore), and the long way the first time.
func (r *Runtime) installPrivateMethods(this Value, list Value) error {
	m := r.privateMethodsOf(list)
	if m == nil || !this.IsObject() {
		return nil
	}
	o := this.Object()
	r.objUndrop(o)
	for i := range m.entries {
		e := &m.entries[i]
		if r.objFlags(o)&objPolyProto == 0 && r.deepStore(o, e.key, e.value) {
			continue
		}
		before := r.objShape(o)
		if before == nil || before.loose && before.generic {
			before = r.ensureShape(o)
		}
		if err := r.addPrivateField(o, e.key, e.value, e.flags); err != nil {
			return err
		}
		if before != nil && !before.loose && r.objFlags(o)&objPolyProto == 0 && r.keyedCacheable(o, e.key) {
			r.fillDeepAdd(o, before, e.key, e.flags)
		}
	}
	return nil
}

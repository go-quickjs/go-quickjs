package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/fdlibm"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jsnum"
	"github.com/go-quickjs/go-quickjs/internal/ucd"
	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

func nan() float64         { return math.NaN() }
func inf(sign int) float64 { return math.Inf(sign) }

// ---------------------------------------------------------------------------
// Object
// ---------------------------------------------------------------------------

func (r *Runtime) initObjectBuiltins() {
	p := r.proto.object
	// Its keys in V8's order (keyorder.go).
	keyOrder[struct{}](r, 0, p, "Object")

	r.defMethod(p, "hasOwnProperty", 1, objectHasOwnProperty)

	r.defMethod(p, "isPrototypeOf", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		// Anything but an object has no prototype chain to be on, and that is
		// answered before the receiver is coerced -- which is where a nullish
		// one is reported.
		v := arg(args, 0)
		if !v.IsObject() {
			return False, nil
		}
		target, err := rt.toObject(this)
		if err != nil {
			return Undefined, err
		}
		// The walk asks each object for its prototype rather than reading the
		// field, so a proxy in the chain runs its trap.
		for o := v.Object(); ; {
			next, err := rt.protoOf(o)
			if err != nil {
				return Undefined, err
			}
			if !next.IsObject() {
				return False, nil
			}
			o = next.Object()
			if o == target {
				return True, nil
			}
		}
	})

	r.defMethod(p, "propertyIsEnumerable", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		key, err := rt.toPropertyKey(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		o, err := rt.toObject(this)
		if err != nil {
			return Undefined, err
		}
		// A proxy answers for itself, through the descriptor its trap reports.
		if pp := rt.proxyOf(o); pp != nil {
			desc, err := rt.proxyGetOwnPropertyDescriptor(pp, key)
			if err != nil || !desc.IsObject() {
				return False, err
			}
			v, err := rt.getValueProp(desc, atomEnumerable)
			return Bool(rt.Truthy(v)), err
		}
		yes, err := rt.isEnumerable(o, key)
		return Bool(yes), err
	})

	r.objectToStringFn = r.defMethod(p, "toString", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		switch {
		case this.IsUndefined():
			return Str(rt.newString("[object Undefined]")), nil
		case this.IsNull():
			return Str(rt.newString("[object Null]")), nil
		}
		o, err := rt.toObject(this)
		if err != nil {
			return Undefined, err
		}
		tag, err := rt.classTag(o)
		if err != nil {
			return Undefined, err
		}
		return Str(rt.newString("[object " + tag + "]")), nil
	})

	r.defMethod(p, "toLocaleString", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		fn, err := rt.getValueProp(this, atomToString)
		if err != nil {
			return Undefined, err
		}
		return rt.call(fn, this, nil)
	})

	r.jitRecordObjectValueOf(r.defMethod(p, "valueOf", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		o, err := rt.toObject(this)
		if err != nil {
			return Undefined, err
		}
		return Obj(o), nil
	}))

	ctor := r.newCtor("Object", 1, p, func(rt *Runtime, this Value, args []Value) (Value, error) {
		// Subclassed, this builds an instance of the subclass and ignores what
		// it was given: `new O(x)` for `class O extends Object {}` is an O, not
		// x. Only Object itself, and calling it as a function, convert.
		if nt := rt.newTarget(); nt.IsObject() && nt.Object() != rt.currentCallee() {
			proto, err := rt.protoFromNewTargetErr(rt.proto.object)
			if err != nil {
				return Undefined, err
			}
			return Obj(rt.newObj(proto, ClassObject)), nil
		}
		v := arg(args, 0)
		if v.IsNullish() {
			return Obj(rt.newObj(rt.proto.object, ClassObject)), nil
		}
		o, err := rt.toObject(v)
		if err != nil {
			return Undefined, err
		}
		return Obj(o), nil
	})

	r.defMethod(ctor, "keys", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.objectKeysLike(arg(args, 0), keysOnly)
	})
	r.defMethod(ctor, "values", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.objectKeysLike(arg(args, 0), valuesOnly)
	})
	r.defMethod(ctor, "entries", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.objectKeysLike(arg(args, 0), keysAndValues)
	})

	r.defMethod(ctor, "assign", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target, err := rt.toObject(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		for _, src := range args[min(1, len(args)):] {
			if src.IsNullish() {
				continue
			}
			so, err := rt.toObject(src)
			if err != nil {
				return Undefined, err
			}
			// A plain object of a layout objects share, whose enumerable
			// properties all hold data under string keys, gives its values
			// from the places its layout has them -- for as long as it keeps
			// the layout: a setter on the target may change it, and the keys
			// left are then taken the long way, from the same list.
			var keys []Atom
			c := rt.shapeKeys(so) // gcroot: s has it, which is asked after each call below, and so held
			s := rt.objShape(so)
			if rt.objHasRecord(so) {
				// Its record's indices first, as its keys come, then its
				// names so, from the layout they were taken from.
				if c = rt.recordNames(so); c != nil && c.copyable {
					if err := rt.assignRecord(target, so); err != nil {
						return Undefined, err
					}
				}
			}
			if c != nil && c.copyable {
				// s is compared as a pointer, not by its number: it is what holds
				// the names in c over the calls, assignRecord's above too, since a
				// scan of Go's stack finds the layout by it.
				i := 0
				for ; i < len(c.atoms) && rt.objShape(so) == s; i++ {
					if _, err := rt.setProp(target, c.atoms[i], rt.objVals(so)[c.slots[i]], Obj(target), true); err != nil {
						return Undefined, err
					}
				}
				if i == len(c.atoms) {
					continue
				}
				keys = c.atoms[i:]
			} else if keys, err = rt.ownKeysOf(so, true); err != nil {
				return Undefined, err
			}
			if len(keys) > 0 {
				asc := rt.heap.OpenHandleScope()
				for _, k := range keys {
					rt.heap.PinAtom(uint32(k))
				}
				for _, k := range keys {
					if err := rt.tick(); err != nil {
						rt.heap.CloseHandleScope(asc)
						return Undefined, err
					}
					enumerable, err := rt.isEnumerable(so, k)
					if err != nil {
						rt.heap.CloseHandleScope(asc)
						return Undefined, err
					}
					if !enumerable {
						continue
					}
					v, err := rt.getProp(so, k, src)
					if err != nil {
						rt.heap.CloseHandleScope(asc)
						return Undefined, err
					}
					if _, err := rt.setProp(target, k, v, Obj(target), true); err != nil {
						rt.heap.CloseHandleScope(asc)
						return Undefined, err
					}
				}
				rt.heap.CloseHandleScope(asc)
			}
		}
		return Obj(target), nil
	})

	r.defMethod(ctor, "create", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		protoArg := arg(args, 0)
		var proto Object
		switch {
		case protoArg.IsObject():
			proto = protoArg.Object()
		case protoArg.IsNull():
			proto = 0
		default:
			return Undefined, rt.throwTypeError("Object.create requires an object or null")
		}
		o := rt.newCreated(proto)
		if props := arg(args, 1); !props.IsUndefined() {
			if err := rt.defineProperties(o, props); err != nil {
				return Undefined, err
			}
		}
		return Obj(o), nil
	})

	r.defMethod(ctor, "getPrototypeOf", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		o, err := rt.toObject(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		if p := rt.proxyOf(o); p != nil {
			return rt.proxyGetPrototypeOf(p)
		}
		return rt.protoValue(o), nil
	})

	r.defMethod(ctor, "setPrototypeOf", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		proto := arg(args, 1)
		// The target has to be something a prototype could be set on, which
		// null and undefined are not -- and that is checked before the
		// prototype, so the more obvious mistake is the one reported.
		if target.IsNullish() {
			return Undefined, rt.throwTypeError(
				"Object.setPrototypeOf called on %s", target.Kind())
		}
		if !proto.IsObject() && !proto.IsNull() {
			return Undefined, rt.throwTypeError("the prototype must be an object or null")
		}
		if !target.IsObject() {
			return target, nil
		}
		if p := rt.proxyOf(target.Object()); p != nil {
			ok, err := rt.proxySetPrototypeOf(p, proto)
			if err != nil {
				return Undefined, err
			}
			if !ok {
				return Undefined, rt.throwTypeError("cannot set the prototype of this object")
			}
			return target, nil
		}
		if !rt.setProtoOfChecked(target.Object(), proto) {
			return Undefined, rt.throwTypeError("cannot set the prototype of this object")
		}
		return target, nil
	})

	r.defMethod(ctor, "defineProperty", 3, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		if !target.IsObject() {
			return Undefined, rt.throwTypeError("Object.defineProperty requires an object")
		}
		key, err := rt.toPropertyKey(arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		if p := rt.proxyOf(target.Object()); p != nil {
			ok, err := rt.proxyDefineProperty(p, key, arg(args, 2))
			if err != nil {
				return Undefined, err
			}
			if !ok {
				return Undefined, rt.throwTypeError(
					"the proxy \"defineProperty\" trap returned false for %q",
					rt.atoms.name(key))
			}
			return target, nil
		}
		// A function's name and length are synthesized on demand, so they have
		// to exist before a redefinition can be checked against them.
		rt.materializeFunctionProp(target.Object(), key)
		if err := rt.definePropertyFromDescriptor(target.Object(), key, arg(args, 2)); err != nil {
			return Undefined, err
		}
		return target, nil
	})

	r.defMethod(ctor, "defineProperties", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		target := arg(args, 0)
		if !target.IsObject() {
			return Undefined, rt.throwTypeError("Object.defineProperties requires an object")
		}
		if err := rt.defineProperties(target.Object(), arg(args, 1)); err != nil {
			return Undefined, err
		}
		return target, nil
	})

	r.defMethod(ctor, "getOwnPropertyNames", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		o, err := rt.toObject(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		rt.heap.PinValue(Obj(o).HeapValue())
		keys, err := rt.ownKeysOf(o, false)
		if err != nil {
			return Undefined, err
		}
		res := rt.newArrayFrom(nil)
		rt.heap.PinValue(Obj(res).HeapValue())
		if len(keys) > 0 {
			if err := rt.elemsFit(int64(len(keys))); err != nil {
				return Undefined, err
			}
			rt.objEnsureElemsCap(res, len(keys))
		}
		for _, k := range keys {
			if err := rt.tick(); err != nil {
				return Undefined, err
			}
			rt.objAppendElem(res, Str(rt.newString(rt.atoms.name(k))))
		}
		return Obj(res), nil
	})

	r.defMethod(ctor, "getOwnPropertyDescriptor", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		o, err := rt.toObject(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		key, err := rt.toPropertyKey(arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		if p := rt.proxyOf(o); p != nil {
			return rt.proxyGetOwnPropertyDescriptor(p, key)
		}
		return rt.describeProperty(o, key)
	})

	r.defMethod(ctor, "freeze", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v := arg(args, 0)
		if !v.IsObject() {
			return v, nil
		}
		return v, rt.setIntegrity(v.Object(), true)
	})

	r.defMethod(ctor, "isFrozen", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v := arg(args, 0)
		if !v.IsObject() {
			return True, nil
		}
		ok, err := rt.testIntegrity(v.Object(), true)
		return Bool(ok), err
	})

	r.defMethod(ctor, "preventExtensions", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v := arg(args, 0)
		if !v.IsObject() {
			return v, nil
		}
		if p := rt.proxyOf(v.Object()); p != nil {
			ok, err := rt.proxyPreventExtensions(p)
			if err != nil {
				return Undefined, err
			}
			if !ok {
				return Undefined, rt.throwTypeError("cannot prevent extensions on this object")
			}
			return v, nil
		}
		if !rt.canPreventExtensions(v.Object()) {
			return Undefined, rt.throwTypeError("cannot prevent extensions on this object")
		}
		rt.objClearFlags(v.Object(), objExtensible)
		return v, nil
	})

	r.defMethod(ctor, "isExtensible", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v := arg(args, 0)
		if !v.IsObject() {
			return False, nil
		}
		if p := rt.proxyOf(v.Object()); p != nil {
			ok, err := rt.proxyIsExtensible(p)
			return Bool(ok), err
		}
		return Bool(rt.objIsExtensible(v.Object())), nil
	})

	r.defMethod(ctor, "is", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return Bool(rt.SameValue(arg(args, 0), arg(args, 1))), nil
	})

	r.defMethod(ctor, "fromEntries", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		o := rt.newObj(rt.proto.object, ClassObject)
		err := rt.iterate(arg(args, 0), func(entry Value) error {
			// An entry is a pair, and only an object can be one. A string has
			// a [0] and a [1] and would otherwise pass for one silently.
			if !entry.IsObject() {
				return rt.throwTypeError("an entry must be an object, not %s", entry.Kind())
			}
			k, err := rt.getIndexed(entry, Int(0))
			if err != nil {
				return err
			}
			v, err := rt.getIndexed(entry, Int(1))
			if err != nil {
				return err
			}
			key, err := rt.toPropertyKey(k)
			if err != nil {
				return err
			}
			return rt.defineOwnProp(o, key, v, propDefault)
		})
		if err != nil {
			return Undefined, err
		}
		return Obj(o), nil
	})
}

// classTag returns the tag Object.prototype.toString reports for an object.
//
// It can fail twice over: deciding whether the object is an array asks a proxy
// for its target, which a revoked one no longer has, and Symbol.toStringTag may
// be a getter that throws.
func (r *Runtime) classTag(o Object) (string, error) {
	builtin, err := r.builtinTag(o)
	if err != nil {
		return "", err
	}
	// A Symbol.toStringTag property overrides the built-in tag, but only when
	// it is a string: anything else is ignored rather than coerced.
	v, err := r.getProp(o, r.atoms.internSymbol(r.wellKnown.toStringTag), Obj(o))
	if err != nil {
		return "", err
	}
	if v.IsString() {
		return r.strGo(v.String()), nil
	}
	return builtin, nil
}

// builtinTag is the tag an object has before Symbol.toStringTag is consulted.
func (r *Runtime) builtinTag(o Object) (string, error) {
	// A proxy answers for its target: whether something is an array or is
	// callable is a question about behaviour, and a proxy of an array behaves
	// like one.
	isArr, err := r.isArray(Obj(o))
	if err != nil {
		return "", err
	}
	if isArr {
		return "Array", nil
	}
	if r.objIsCallable(o) {
		return "Function", nil
	}
	switch r.objClass(o) {
	case ClassError:
		return "Error", nil
	case ClassBooleanWrapper:
		return "Boolean", nil
	case ClassNumberWrapper:
		return "Number", nil
	case ClassStringWrapper:
		return "String", nil
	case ClassDate:
		return "Date", nil
	case ClassRegExp:
		return "RegExp", nil
	case ClassArguments:
		return "Arguments", nil
	}
	return "Object", nil
}

// isEnumerable reports whether a key is an enumerable own property.
//
// It can fail, because an object may compute the answer: a proxy runs a trap,
// and a module namespace reads the binding behind the export -- which is a
// ReferenceError while that binding is in its dead zone.
func (r *Runtime) isEnumerable(o Object, key Atom) (bool, error) {
	// A proxy answers through its getOwnPropertyDescriptor trap; reading the
	// property table would see the proxy object itself, which has none.
	switch r.objClass(o) {
	case ClassProxy:
		if p := r.proxyOf(o); p != nil {
			desc, err := r.proxyGetOwnPropertyDescriptor(p, key)
			if err != nil || !desc.IsObject() {
				return false, err
			}
			v, err := r.getValueProp(desc, atomEnumerable)
			return r.Truthy(v), err
		}
	case ClassModuleNamespace:
		if err := r.touchDeferred(o, key); err != nil {
			return false, err
		}
		d, err := r.namespaceDescriptor(o, key)
		if err != nil || d != nil {
			return d != nil && d.enumerable, err
		}
	}
	if key.IsIndex() {
		if _, ok := r.objGetElem(o, key.Index()); ok {
			return true, nil
		}
		// A typed array's elements live in a buffer rather than in the
		// property table, but they are enumerable own properties. So are a
		// String object's characters.
		if r.objClass(o) == ClassTypedArray {
			if t, ok := r.objData(o).(*typedArrayData); ok && int(key.Index()) < t.count() {
				return true, nil
			}
		}
		if r.objClass(o) == ClassStringWrapper {
			if str, ok := r.stringWrapperOf(o); ok && int(key.Index()) < r.strLen(str) {
				return true, nil
			}
		}
	}
	if p := r.objGetOwnVisible(o, key); p.ok() {
		return p.flags()&propEnumerable != 0, nil
	}
	return false, nil
}

// keysMode selects what Object.keys, values and entries produce.
type keysMode uint8

const (
	keysOnly keysMode = iota
	valuesOnly
	keysAndValues
)

func (r *Runtime) objectKeysLike(v Value, mode keysMode) (Value, error) {
	o, err := r.toObject(v)
	if err != nil {
		return Undefined, err
	}
	if mode == keysOnly {
		if c := r.shapeKeys(o); c != nil {
			return r.arrayOf(c.keys)
		}
		if r.objHasRecord(o) {
			if c, _ := r.recordForIn(o); c != nil {
				return r.arrayOf(c.keys)
			}
		}
	} else if a := r.recordValues(o, mode != valuesOnly); a != 0 {
		return Obj(a), nil
	}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.heap.PinValue(Obj(o).HeapValue())
	r.heap.PinValue(v.HeapValue())
	keys, err := r.ownKeysOf(o, false)
	if err != nil {
		return Undefined, err
	}
	r.pinKeys(keys)
	proxied := r.proxyOf(o) != nil
	res := r.newArrayFrom(nil)
	r.heap.PinValue(Obj(res).HeapValue())
	if len(keys) > 0 {
		if err := r.elemsFit(int64(len(keys))); err != nil {
			return Undefined, err
		}
		r.objEnsureElemsCap(res, len(keys))
	}
	for _, k := range keys {
		if proxied {
			// A proxy says whether a key is enumerable through the descriptor
			// its trap reports, not through a property table it does not have.
			desc, err := r.ownDescriptorOf(o, k)
			if err != nil {
				return Undefined, err
			}
			if !desc.IsObject() {
				continue
			}
			e, err := r.getValueProp(desc, atomEnumerable)
			if err != nil {
				return Undefined, err
			}
			if !r.Truthy(e) {
				continue
			}
		} else {
			enumerable, err := r.isEnumerable(o, k)
			if err != nil {
				return Undefined, err
			}
			if !enumerable {
				continue
			}
		}
		if err := r.tick(); err != nil {
			return Undefined, err
		}
		switch mode {
		case keysOnly:
			r.objAppendElem(res, Str(r.keyString(k)))
		case valuesOnly:
			val, err := r.getProp(o, k, v)
			if err != nil {
				return Undefined, err
			}
			r.objAppendElem(res, val)
		default:
			val, err := r.getProp(o, k, v)
			if err != nil {
				return Undefined, err
			}
			psc := r.heap.OpenHandleScope()
			r.heap.PinValue(val.HeapValue())
			ks := Str(r.newString(r.atoms.name(k)))
			r.heap.PinValue(ks.HeapValue())
			pair := r.newArrayFrom([]Value{ks, val})
			r.heap.CloseHandleScope(psc)
			r.objAppendElem(res, Obj(pair))
		}
	}
	return Obj(res), nil
}

// describeProperty builds a property descriptor object.
func (r *Runtime) describeProperty(o Object, key Atom) (Value, error) {
	r.materializeFunctionProp(o, key)
	pd, err := r.currentDescriptor(o, key)
	if err != nil || pd == nil {
		return Undefined, err
	}
	d := r.newObj(r.proto.object, ClassObject)
	if pd.isAccessor() {
		get, set := Undefined, Undefined
		if pd.getter != 0 {
			get = Obj(pd.getter)
		}
		if pd.setter != 0 {
			set = Obj(pd.setter)
		}
		r.setDescField(d, "get", get)
		r.setDescField(d, "set", set)
	} else {
		r.setDescField(d, "value", pd.value)
		r.setDescField(d, "writable", Bool(pd.writable))
	}
	r.setDescField(d, "enumerable", Bool(pd.enumerable))
	r.setDescField(d, "configurable", Bool(pd.configurable))
	return Obj(d), nil
}

func (r *Runtime) setDescField(d Object, name string, v Value) {
	r.objSetOwnRaw(d, r.atoms.intern(name), v, propDefault)
}

// defineProperties applies a map of descriptors.
func (r *Runtime) defineProperties(target Object, props Value) error {
	src, err := r.toObject(props)
	if err != nil {
		return err
	}
	keys, err := r.ownKeysOf(src, true)
	if err != nil {
		return err
	}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.pinKeys(keys)
	for _, k := range keys {
		enumerable, err := r.isEnumerable(src, k)
		if err != nil {
			return err
		}
		if !enumerable {
			continue
		}
		desc, err := r.getProp(src, k, props)
		if err != nil {
			return err
		}
		if err := r.definePropertyFromDescriptor(target, k, desc); err != nil {
			return err
		}
	}
	return nil
}

// definePropertyFromDescriptor applies one descriptor object.

// ---------------------------------------------------------------------------
// Function
// ---------------------------------------------------------------------------

func (r *Runtime) initFunctionBuiltins() {
	p := r.proto.function
	r.reserveFunctionProtoKeys(p)

	r.initLegacyReflection()

	r.callFn = r.defMethod(p, "call", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		rest := args
		if len(rest) > 0 {
			rest = rest[1:]
		}
		return rt.call(this, arg(args, 0), rest)
	})

	r.applyFn = r.defMethod(p, "apply", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		list := arg(args, 1)
		if list.IsNullish() {
			return rt.call(this, arg(args, 0), nil)
		}
		return rt.callArgumentList(this, arg(args, 0), list)
	})

	r.defMethod(p, "bind", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if !rt.isCallable(this) {
			return Undefined, rt.throwTypeError("Function.prototype.bind requires a function")
		}
		target := this.Object()
		var bound []Value
		if len(args) > 1 {
			bound = append(bound, args[1:]...)
		}
		// The bound function's length is what remains of the target's after the
		// arguments already supplied, which is what makes it still describe how
		// many the caller has left to give. Only an own length counts, and only
		// a number: anything else leaves it at zero.
		//
		// The target's prototype is asked for before either, and is the
		// bound function's (BoundFunctionCreate).
		protoVal, err := rt.protoOf(target)
		if err != nil {
			return Undefined, err
		}
		length := Int(0)
		if own, err := rt.hasOwnPropOf(target, atomLength); err != nil {
			return Undefined, err
		} else if own {
			targetLen, err := rt.getProp(target, atomLength, this)
			if err != nil {
				return Undefined, err
			}
			if targetLen.IsNumber() {
				n := targetLen.Number()
				switch {
				case math.IsInf(n, 1):
					length = Float(n)
				case math.IsInf(n, -1) || math.IsNaN(n):
				default:
					if left := math.Trunc(n) - float64(len(bound)); left > 0 {
						length = Float(left)
					}
				}
			}
		}
		name := emptyString
		if n, err := rt.getProp(target, atomName, this); err != nil {
			return Undefined, err
		} else if n.IsString() {
			name = n.String()
		}
		// The name is a rope over the target's, and what the engine shows
		// in a message or a trace is its start: a chain of binds copied
		// "bound bound ..." in full at each.
		boundName, err := rt.concat(rt.newString("bound "), name)
		if err != nil {
			return Undefined, err
		}

		// It constructs where its target does: a proxy, which has no
		// function's data of its own, where its target is a constructor.
		kind := ctorNone
		if fd := rt.objFn(target); fd != nil {
			kind = fd.ctorKind
		} else if rt.isConstructor(this) {
			kind = ctorBase
		}

		var proto Object
		if protoVal.IsObject() {
			proto = protoVal.Object()
		}
		o := rt.newObj(proto, ClassFunction)
		be := &boundExtra{r: funcRare{boundTarget: target, boundThis: arg(args, 0), boundArgs: bound}}
		be.rare = &be.r
		rt.objSetData(o, &funcData{
			bound:    true,
			extra:    &be.funcExtra,
			name:     nameOf(rt.strPrefix(boundName, maxShownName)),
			ctorKind: kind,
		})
		// Both are settled here rather than synthesized on demand, because a
		// length of infinity is not something the synthesized form can hold.
		rt.objSetOwnRaw(o, atomLength, length, propConfigurable)
		rt.objSetOwnRaw(o, atomName, Str(boundName), propConfigurable)
		rt.objFn(o).propsMaterialized = true
		return Obj(o), nil
	})

	r.defMethod(p, "toString", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if !rt.isCallable(this) {
			return Undefined, rt.throwTypeError("Function.prototype.toString requires a function")
		}
		fd := rt.objFn(this.Object())
		// A proxy is callable when its target is, but carries no function data
		// of its own and no source text either. The native form is the answer
		// the specification requires for anything without source.
		if fd == nil {
			return Str(rt.newString("function () { [native code] }")), nil
		}
		if fd.closure != nil && fd.closure.fn.Text != "" {
			return Str(ownString[struct{}](rt, fd.closure.fn.Text)), nil
		}
		return Str(rt.newString("function " + nativeFunctionName(fd.nameOr("")) + "() { [native code] }")), nil
	})

	// The method is neither writable nor configurable, which is what lets a
	// script rely on `instanceof` meaning what it says.
	defer func() {
		if pd := r.objGetOwn(p, r.atoms.internSymbol(r.wellKnown.hasInstance)); pd.ok() {
			pd.setFlags(pd.flags() &^ (propWritable | propConfigurable))
		}
	}()
	r.hasInstanceFn = r.defSymbolMethod(p, r.wellKnown.hasInstance, "[Symbol.hasInstance]", 1,
		func(rt *Runtime, this Value, args []Value) (Value, error) {
			// The default implementation is the ordinary prototype-chain walk,
			// expressed without recursing back through instanceOf.
			v := arg(args, 0)
			if !rt.isCallable(this) {
				return False, nil
			}
			// A bound function has no prototype property of its own, and is
			// not what its instances were built from: the question is about
			// the function it was bound from, asked afresh so that a
			// Symbol.hasInstance there is honoured.
			if fd := rt.objFn(this.Object()); fd != nil && fd.bound {
				yes, err := rt.instanceOf(v, Obj(fd.extra.rare.boundTarget))
				return Bool(yes), err
			}
			if !v.IsObject() {
				return False, nil
			}
			protoVal, err := rt.getProp(this.Object(), atomPrototype, this)
			if err != nil {
				return Undefined, err
			}
			if !protoVal.IsObject() {
				return Undefined, rt.throwTypeError("the prototype is not an object")
			}
			target := protoVal.Object()
			// The chain is walked by asking each object for its prototype, so
			// a proxy in it runs its trap rather than being read around.
			for o := v.Object(); ; {
				next, err := rt.protoOf(o)
				if err != nil {
					return Undefined, err
				}
				if !next.IsObject() {
					return False, nil
				}
				o = next.Object()
				if o == target {
					return True, nil
				}
			}
		})

	r.newCtor("Function", 1, p, func(rt *Runtime, this Value, args []Value) (Value, error) {
		// Compiling a function from a string needs the parser, which would make
		// this package depend on it. The host can supply the capability instead.
		return Undefined, rt.throwTypeError("the Function constructor is disabled")
	})
}

// callArgumentList shares the dense argument snapshot path with spread.
func (r *Runtime) callArgumentList(target, this, list Value) (Value, error) {
	if o := r.plainArray(list); o != 0 && r.meter == nil {
		elems := r.objElems(o) // gcroot: the array has them
		n := len(elems)
		if n <= r.stackMax-r.stackTop &&
			n <= interruptCheckInterval && !slices.ContainsFunc(elems, isHole) {
			return callDenseArgs[struct{}](r, target, this, o, elems) // elems: a script's function binds them as it is entered, and another is given a copy
		}
	}
	args, err := r.argumentList(list)
	if err != nil {
		return Undefined, err
	}
	sc := r.openHeld()
	r.holdValues(args)
	v, err := r.call(target, this, args)
	r.closeHeld(sc)
	return v, err
}

// argumentList reads an array-like as a list of arguments, which requires it to
// be an object: apply and its relatives refuse a primitive rather than treating
// it as an empty list or reading indices off a wrapper.
//
// A list longer than the stack has room for could never be passed, so it is
// refused as soon as its length is known, as V8 refuses it, rather than read
// element by element into memory first.
func (r *Runtime) argumentList(v Value) ([]Value, error) {
	if !v.IsObject() {
		return nil, r.throwTypeError("an argument list must be an object, not %s", v.Kind())
	}
	return r.arrayLikeToSlice(v, int64(r.stackMax-r.stackTop))
}

// arrayToSlice reads an array-like into a Go slice.
func (r *Runtime) arrayToSlice(v Value) ([]Value, error) {
	return r.arrayLikeToSlice(v, -1)
}

// arrayLikeToSlice reads an array-like into a Go slice, refusing one longer
// than limit when limit is not negative.
func (r *Runtime) arrayLikeToSlice(v Value, limit int64) ([]Value, error) {
	o, err := r.toObject(v)
	if err != nil {
		return nil, err
	}
	lenVal, err := r.getProp(o, atomLength, v)
	if err != nil {
		return nil, err
	}
	n, err := r.toLength(lenVal)
	if err != nil {
		return nil, err
	}
	if limit >= 0 && n > limit {
		// Past the longest array there is, V8 says so rather than blaming the
		// stack.
		if n >= 1<<32-1 {
			return nil, r.throwRangeError("Invalid array length")
		}
		return nil, r.throwRangeError("maximum call stack size exceeded")
	}
	// A dense list with no holes needs no property reads. Copy it before
	// the callee can change the array. Only batch reads up to the next
	// interrupt check, which may give control to a debugger.
	if r.objClass(o) == ClassArray && r.meter == nil && n > 0 && n < int64(r.interruptCounter) {
		if elems := r.objElems(o); int64(len(elems)) == n && !slices.ContainsFunc(elems, isHole) {
			r.interruptCounter -= int(n)
			return slices.Clone(elems), nil
		}
	}
	sc := r.openHeld()
	defer r.closeHeld(sc)
	r.heap.PinRef(heap.Ref(o))
	held := r.newHeldListFor(n)
	// The memory meter's walk finds the list, which is held. It is charged as
	// a builder's output is too, for a measurement to come as it grows and not
	// at an interrupt check alone.
	meter := heldMeter{r: r}
	for i := int64(0); i < n; i++ {
		// A length is whatever the object says it is, and may be 2**53-1 with
		// nothing behind it, so the walk has to stay interruptible.
		if err := r.tick(); err != nil {
			return nil, err
		}
		if err := meter.charge(cap(held.values()) * int(valueSize)); err != nil {
			return nil, err
		}
		el, err := r.getProp(o, r.atoms.indexAtom(uint32(i)), v)
		if err != nil {
			return nil, err
		}
		held.add(el)
	}
	if n == 0 {
		return []Value{}, nil
	}
	return held.values(), nil
}

// ---------------------------------------------------------------------------
// Array
// ---------------------------------------------------------------------------

// isArrayLength reports whether n is a length an array may have.
func isArrayLength(n float64) bool {
	return n >= 0 && n <= math.MaxUint32 && n == math.Trunc(n)
}

// arrayOfArgs is what the Array constructor makes of args, an array of proto.
func (r *Runtime) arrayOfArgs(proto Object, args []Value) (Value, error) {
	// A single numeric argument gives the length rather than one element.
	if len(args) == 1 && args[0].IsNumber() {
		n, err := r.toArrayLength(args[0])
		if err != nil {
			return Undefined, err
		}
		if n <= min(1<<16, r.heap.MaxElems()) {
			// Its holes in dense storage, up to the modest length
			// newArrayOfLength preallocates, as V8 makes new Array(n)
			// holey rather than a dictionary: past a run of holes,
			// setArrayLength makes the array sparse, and every element
			// written to it after a property -- AWFY's Havlak sizes its
			// tables so, and Dictionary its buckets. The storage is
			// made for n, in the object's allocation up to sixteen
			// (newArrayStorage): made empty and grown, Storage's new
			// Array(1..10) had been two.
			a := r.newArrObj(proto, int(n))
			e := r.objElems(a)
			for i := range e {
				e[i] = elemHole
			}
			return Obj(a), nil
		}
		a := r.newArrObj(proto, 0)
		r.objSetArrayLen(a, n)
		return Obj(a), nil
	}
	a := r.newArrObj(proto, len(args))
	copy(r.objElems(a), args)
	return Obj(a), nil
}

func (r *Runtime) initArrayBuiltins() {
	p := r.proto.array

	ctor := r.newCtor("Array", 1, p, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if len(args) == 1 && args[0].IsNumber() && !isArrayLength(args[0].Number()) {
			// new.target's prototype is read before the length is refused;
			// of any other arguments the order is not seen, and construct
			// reads it.
			if _, err := rt.protoFromNewTargetErr(rt.proto.array); err != nil {
				return Undefined, err
			}
		}
		return rt.arrayOfArgs(rt.proto.array, args)
	})

	setArrayCtor(r, ctor)

	r.defMethod(ctor, "isArray", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		yes, err := rt.isArray(arg(args, 0))
		return Bool(yes), err
	})

	r.defMethod(ctor, "of", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		n := int64(len(args))
		// Called on a constructor -- which it is on Array itself, and may be on
		// a subclass -- the result is what that constructor makes.
		var o Object
		if rt.isConstructor(this) {
			v, err := rt.construct(this, []Value{Float(float64(n))})
			if err != nil {
				return Undefined, err
			}
			if !v.IsObject() {
				return Undefined, rt.throwTypeError("the constructor did not return an object")
			}
			o = v.Object()
		} else {
			o = rt.newArrayOfLength(n)
		}
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		rt.heap.PinRef(heap.Ref(o))
		for i, v := range args {
			if err := rt.createIndexed(o, int64(i), v); err != nil {
				return Undefined, err
			}
		}
		a := arrayLike{r: rt, o: o}
		if err := a.setLength(rt, n); err != nil {
			return Undefined, err
		}
		return Obj(o), nil
	})

	r.initArrayFromAsync(ctor)
	r.proto.arraySpecies = r.defSpecies(ctor)

	r.defMethod(ctor, "from", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		src, mapFn, thisArg := arg(args, 0), arg(args, 1), arg(args, 2)
		mapping := false
		if !mapFn.IsUndefined() {
			if !rt.isCallable(mapFn) {
				return Undefined, rt.throwTypeError("the map function is not callable")
			}
			mapping = true
		}
		// Called on a constructor -- which it is, on Array itself, and may be
		// on a subclass -- the result is what that constructor makes.
		build := func(n int64) (Object, error) {
			if rt.isConstructor(this) {
				var ctorArgs []Value
				if n >= 0 {
					ctorArgs = []Value{Float(float64(n))}
				}
				v, err := rt.construct(this, ctorArgs)
				if err != nil {
					return 0, err
				}
				if !v.IsObject() {
					return 0, rt.throwTypeError("the constructor did not return an object")
				}
				return v.Object(), nil
			}
			if n < 0 {
				n = 0
			}
			return rt.newArrayOfLength(n), nil
		}

		// The iterator method is read once, and one that is neither absent
		// nor callable is refused, as GetMethod refuses it, rather than
		// taken for an array-like's absence of one.
		method := Undefined
		defer rt.closeHeld(rt.openHeld())
		if !src.IsNullish() {
			m, err := rt.getValueProp(src, rt.atoms.internSymbol(rt.wellKnown.iterator))
			if err != nil {
				return Undefined, err
			}
			if !m.IsNullish() && !rt.isCallable(m) {
				return Undefined, rt.throwTypeError("%s is not iterable", rt.describe(src))
			}
			method = m
		}
		if !method.IsNullish() {
			o, err := build(-1)
			if err != nil {
				return Undefined, err
			}
			rt.heap.PinRef(heap.Ref(o))
			rt.heap.PinValue(method.HeapValue())
			a := arrayLike{r: rt, o: o}
			k := int64(0)
			var charged elemsCharged
			var argv [2]Value
			err = rt.iterateWith(src, method, func(v Value) error {
				if mapping {
					argv[0], argv[1] = v, Float(float64(k))
					mapped, err := rt.callDirect(mapFn, thisArg, argv[:])
					if err != nil {
						return err
					}
					v = mapped
				}
				if err := rt.createIndexed(o, k, v); err != nil {
					return err
				}
				k++
				// An iterator says nothing of how many elements it has, and
				// the result, which only this call holds, is not what a
				// measurement of the heap reaches.
				return rt.chargeElems(o, k, &charged)
			})
			if err != nil {
				return Undefined, err
			}
			if err := a.setLength(rt, k); err != nil {
				return Undefined, err
			}
			return Obj(o), nil
		}

		from, err := rt.viewArrayLike(src)
		if err != nil {
			return Undefined, err
		}
		o, err := build(from.n)
		if err != nil {
			return Undefined, err
		}
		rt.heap.PinRef(heap.Ref(from.o))
		rt.heap.PinRef(heap.Ref(o))
		// Every index below the length is defined, a hole read as undefined.
		if err := rt.reserveElems(from.n); err != nil {
			return Undefined, err
		}
		a := arrayLike{r: rt, o: o}
		// One list for the mapper's arguments, refilled per element.
		var argv [2]Value
		for k := int64(0); k < from.n; k++ {
			v, err := from.get(rt, k)
			if err != nil {
				return Undefined, err
			}
			if mapping {
				argv[0], argv[1] = v, Float(float64(k))
				mapped, err := rt.callDirect(mapFn, thisArg, argv[:])
				if err != nil {
					return Undefined, err
				}
				v = mapped
			}
			if err := rt.createIndexed(o, k, v); err != nil {
				return Undefined, err
			}
		}
		if err := a.setLength(rt, from.n); err != nil {
			return Undefined, err
		}
		return Obj(o), nil
	})

	// push, pop, shift and unshift work through the view rather than the dense
	// elements, so that they apply to an array-like, honour a frozen array's
	// refusal to be written, and see a length that is a number rather than a
	// count of what is present; each first takes the dense elements of an
	// array where nothing the view would ask could tell the difference.
	r.defMethod(p, "push", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if o := rt.plainArray(this); o != 0 && rt.noInheritedIndices(o) &&
			rt.objFlags(o)&(objExtensible|objArrayLengthWritable) == objExtensible|objArrayLengthWritable &&
			int64(len(rt.objElems(o)))+int64(len(args)) <= maxArrayLength {
			// A dense array of its own, extensible and with its length
			// writable, whose prototypes have no element a setter could be
			// asked about: each value is an element added at the end, and the
			// length is how many there are.
			if err := rt.elemsFit(int64(len(rt.objElems(o))) + int64(len(args))); err != nil {
				return Undefined, err
			}
			rt.objOwnElems(o)
			for _, v := range args {
				rt.objAppendElem(o, v)
			}
			return Float(float64(len(rt.objElems(o)))), nil
		}
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		if a.n+int64(len(args)) > maxArrayLength {
			return Undefined, rt.throwTypeError("the array would be too long")
		}
		for i, v := range args {
			if err := a.set(rt, a.n+int64(i), v); err != nil {
				return Undefined, err
			}
		}
		n := a.n + int64(len(args))
		if err := a.setLength(rt, n); err != nil {
			return Undefined, err
		}
		return Float(float64(n)), nil
	})

	r.defMethod(p, "pop", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if o := rt.plainArray(this); o != 0 {
			if v, ok := rt.popDense(o); ok {
				return v, nil
			}
		}
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		if a.n == 0 {
			// The length is still assigned, which is observable when it was
			// not already zero.
			return Undefined, a.setLength(rt, 0)
		}
		v, err := a.get(rt, a.n-1)
		if err != nil {
			return Undefined, err
		}
		if err := a.remove(rt, a.n-1); err != nil {
			return Undefined, err
		}
		if err := a.setLength(rt, a.n-1); err != nil {
			return Undefined, err
		}
		return v, nil
	})

	// A pure body may call push and pop without a frame.
	for name, op := range map[string]uint8{"push": elemPush, "pop": elemPop} {
		setElemOp(r, r.objGetOwn(p, r.atoms.intern(name)).value().Object(), op)
	}

	r.defMethod(p, "shift", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if v, ok, err := rt.shiftDense(this); ok || err != nil {
			return v, err
		}
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		if a.n == 0 {
			return Undefined, a.setLength(rt, 0)
		}
		first, err := a.get(rt, 0)
		if err != nil {
			return Undefined, err
		}
		for i := int64(1); i < a.n; i++ {
			v, present, err := a.at(rt, i)
			if err != nil {
				return Undefined, err
			}
			if err := a.put(rt, i-1, v, present); err != nil {
				return Undefined, err
			}
		}
		if err := a.remove(rt, a.n-1); err != nil {
			return Undefined, err
		}
		if err := a.setLength(rt, a.n-1); err != nil {
			return Undefined, err
		}
		return first, nil
	})

	r.defMethod(p, "unshift", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if v, ok, err := rt.unshiftDense(this, args); ok || err != nil {
			return v, err
		}
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		add := int64(len(args))
		if a.n+add > maxArrayLength {
			return Undefined, rt.throwTypeError("the array would be too long")
		}
		// Nothing to make room for means nothing to move: unshifting no
		// arguments only writes the length back, however long the receiver
		// claims to be.
		if add > 0 {
			// Backwards, so that an element is never overwritten before it is
			// read.
			for i := a.n - 1; i >= 0; i-- {
				v, present, err := a.at(rt, i)
				if err != nil {
					return Undefined, err
				}
				if err := a.put(rt, i+add, v, present); err != nil {
					return Undefined, err
				}
			}
		}
		for i, v := range args {
			if err := a.set(rt, int64(i), v); err != nil {
				return Undefined, err
			}
		}
		n := a.n + add
		if err := a.setLength(rt, n); err != nil {
			return Undefined, err
		}
		return Float(float64(n)), nil
	})

	r.defMethod(p, "slice", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if v, ok, err := rt.sliceDense(this, args); ok || err != nil {
			return v, err
		}
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		start, err := rt.relativeIndex64(arg(args, 0), a.n, 0)
		if err != nil {
			return Undefined, err
		}
		end, err := rt.relativeIndex64(arg(args, 1), a.n, a.n)
		if err != nil {
			return Undefined, err
		}
		count := end - start
		if count < 0 {
			count = 0
		}
		out, err := rt.arraySpeciesCreate(this, count)
		if err != nil {
			return Undefined, err
		}
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		rt.heap.PinRef(heap.Ref(a.o))
		rt.heap.PinRef(heap.Ref(out.o))
		for i := start; i < end; i++ {
			v, present, err := a.at(rt, i)
			if err != nil {
				return Undefined, err
			}
			if !present {
				// A hole in the source stays a hole in the result.
				if err := out.pushHole(); err != nil {
					return Undefined, err
				}
				continue
			}
			if err := out.push(rt, v); err != nil {
				return Undefined, err
			}
		}
		if err := out.setLength(rt, count); err != nil {
			return Undefined, err
		}
		return out.value(), nil
	})

	r.defMethod(p, "indexOf", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		if a.n == 0 {
			// An empty search converts nothing: the starting point cannot
			// matter, so its valueOf is never called.
			return Float(-1), nil
		}
		target := arg(args, 0)
		from, err := rt.relativeIndex64(arg(args, 1), a.n, 0)
		if err != nil {
			return Undefined, err
		}
		if o := rt.plainArray(this); o != 0 && rt.noInheritedIndices(o) {
			// Its elements, compared where they are.
			i, err := rt.searchElems(o, a.n, from, target, false, false)
			return Float(float64(i)), err
		}
		for i := from; i < a.n; i++ {
			el, present, err := a.at(rt, i)
			if err != nil {
				return Undefined, err
			}
			// indexOf skips holes and compares with ===, so NaN is never found.
			if present && rt.StrictEquals(el, target) {
				return Float(float64(i)), nil
			}
		}
		return Int(-1), nil
	})

	r.defMethod(p, "lastIndexOf", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		if a.n == 0 {
			// An empty array answers before the second argument is converted,
			// which a valueOf on it can tell.
			return Int(-1), nil
		}
		target := arg(args, 0)
		from := a.n - 1
		if len(args) > 1 {
			n, err := rt.toInteger(args[1])
			if err != nil {
				return Undefined, err
			}
			if n < 0 {
				n += float64(a.n)
				if n < 0 {
					return Int(-1), nil
				}
			}
			// Anything at or beyond the end means the whole array, which is
			// what the starting point already is.
			if n < float64(from) {
				from = int64(n)
			}
		}
		if o := rt.plainArray(this); o != 0 && rt.noInheritedIndices(o) {
			i, err := rt.searchElems(o, a.n, from, target, true, false)
			return Float(float64(i)), err
		}
		for i := from; i >= 0; i-- {
			el, present, err := a.at(rt, i)
			if err != nil {
				return Undefined, err
			}
			if present && rt.StrictEquals(el, target) {
				return Float(float64(i)), nil
			}
		}
		return Int(-1), nil
	})

	r.defMethod(p, "includes", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		if a.n == 0 {
			// Nothing to search, and nothing to convert either: the starting
			// point is left alone, so its valueOf is never called.
			return False, nil
		}
		target := arg(args, 0)
		from, err := rt.relativeIndex64(arg(args, 1), a.n, 0)
		if err != nil {
			return Undefined, err
		}
		if o := rt.plainArray(this); o != 0 && rt.noInheritedIndices(o) {
			i, err := rt.searchElems(o, a.n, from, target, false, true)
			if err != nil {
				return Undefined, err
			}
			// An index below the length read past the elements, which the
			// start's conversion removed, reads as undefined.
			return Bool(i >= 0 || target.IsUndefined() && max(from, int64(len(rt.objElems(o)))) < a.n), nil
		}
		for i := from; i < a.n; i++ {
			// includes compares with SameValueZero, so NaN is found, and it
			// reads holes as undefined rather than skipping them.
			el, err := a.get(rt, i)
			if err != nil {
				return Undefined, err
			}
			if rt.SameValueZero(el, target) {
				return True, nil
			}
		}
		return False, nil
	})

	// Every tier calls the searches without a frame where their check
	// passes: on an array whose elements are all there is to its indices,
	// from a start that converts without calling anything.
	for name, op := range map[string]uint8{"indexOf": elemArrIndexOf, "lastIndexOf": elemArrLastIndexOf, "includes": elemArrIncludes} {
		setElemOp(r, r.objGetOwn(p, r.atoms.intern(name)).value().Object(), op)
	}

	r.arrJoinFn = r.defMethod(p, "join", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if s := rt.joinStrings(this, arg(args, 0)); s != 0 {
			return Str(s), nil
		}
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		s := arg(args, 0)
		switch {
		case s.IsUndefined():
			return rt.joinWith(a, rt.commaString())
		case s.IsString():
			return rt.joinWith(a, s.String())
		}
		sc := rt.openHeld() // of the string made of it
		sep, err := rt.toString(s)
		if err != nil {
			rt.closeHeld(sc)
			return Undefined, err
		}
		rt.heap.PinRef(heap.Ref(sep))
		v, err := rt.joinWith(a, sep)
		rt.closeHeld(sc)
		return v, err
	})
	r.objFn(r.arrJoinFn).callOp = callOpArrJoin

	r.defMethod(p, "toString", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		o, err := rt.toObject(this)
		if err != nil {
			return Undefined, err
		}
		fn, err := rt.getProp(o, rt.atoms.intern("join"), this)
		if err != nil {
			return Undefined, err
		}
		if rt.isCallable(fn) {
			return rt.call(fn, this, nil)
		}
		// Whatever this is has no join to call, so it falls back to the
		// ordinary object description -- the real one, tag and all, not a
		// fixed string: the receiver need not be an array.
		tag, err := rt.classTag(o)
		if err != nil {
			return Undefined, err
		}
		return Str(rt.newString("[object " + tag + "]")), nil
	})

	r.defMethod(p, "concat", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		o, err := rt.toObject(this)
		if err != nil {
			return Undefined, err
		}
		out, err := rt.arraySpeciesCreate(Obj(o), 0)
		if err != nil {
			return Undefined, err
		}
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		rt.heap.PinRef(heap.Ref(o))
		rt.heap.PinRef(heap.Ref(out.o))
		srcH := rt.heap.PinValue(heap.Value(Undefined))
		// The receiver counts as the first argument: it is spread when it is an
		// array and appended whole otherwise, just like the rest: only what is
		// spread is asked for its length.
		items := append([]Value{Obj(o)}, args...)
		for _, item := range items {
			spread, err := rt.isConcatSpreadable(item)
			if err != nil {
				return Undefined, err
			}
			if !spread {
				if err := out.push(rt, item); err != nil {
					return Undefined, err
				}
				continue
			}
			src, err := rt.viewArrayLike(item)
			if err != nil {
				return Undefined, err
			}
			srcH.Set(rt.heap, heap.Value(Obj(src.o)))
			if out.n+src.n > maxArrayLength {
				return Undefined, rt.throwTypeError("the result would be too long")
			}
			for i := int64(0); i < src.n; i++ {
				v, present, err := src.at(rt, i)
				if err != nil {
					return Undefined, err
				}
				if !present {
					if err := out.pushHole(); err != nil {
						return Undefined, err
					}
					continue
				}
				if err := out.push(rt, v); err != nil {
					return Undefined, err
				}
			}
		}
		n := out.n
		if err := out.setLength(rt, n); err != nil {
			return Undefined, err
		}
		return out.value(), nil
	})

	r.defMethod(p, "reverse", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		for lo, hi := int64(0), a.n-1; lo < hi; lo, hi = lo+1, hi-1 {
			loVal, loHas, err := a.at(rt, lo)
			if err != nil {
				return Undefined, err
			}
			hiVal, hiHas, err := a.at(rt, hi)
			if err != nil {
				return Undefined, err
			}
			if !loHas && !hiHas {
				// Two holes swapped are two holes: nothing is written, and
				// nothing is deleted either.
				continue
			}
			// A hole swapped in has to be deleted rather than written, or it
			// would become an element holding undefined.
			if err := a.put(rt, lo, hiVal, hiHas); err != nil {
				return Undefined, err
			}
			if err := a.put(rt, hi, loVal, loHas); err != nil {
				return Undefined, err
			}
		}
		// The coerced receiver is what comes back, so reversing a primitive
		// hands back the wrapper it was reversed through.
		return Obj(a.o), nil
	})

	// The iteration methods share a shape, so they are defined from a table.
	// Every one of these captures the length once before iterating, as the
	// specification requires: an element the callback appends is not visited,
	// and one it removes is skipped. Re-reading the length each step would
	// also let a callback that pushes loop forever.
	r.saysOpen(r.defMethod(p, "forEach", 1, arrayForEach))

	r.defIterationMethod(p, "map", func(rt *Runtime, a *arrayLike, cb Value, thisArg Value) (Value, error) {
		out, err := rt.arraySpeciesCreate(Obj(a.o), a.n)
		if err != nil {
			return Undefined, err
		}
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		rt.heap.PinRef(heap.Ref(out.o))
		ready := rt.regCallbackOf(cb, thisArg)
		if ready != nil {
			defer ready.end()
		}
		argv, direct := elementArgs(ready, Obj(a.o))
		for i := int64(0); i < a.n; i++ {
			// An element of the dense storage read at once, the step
			// counted by the callback's call.
			el, present := a.dense(i)
			var err error
			if !present {
				if el, present, err = a.at(rt, i); err != nil {
					return Undefined, err
				}
			}
			if !present {
				// A hole in the source stays a hole in the result.
				if err := out.pushHole(); err != nil {
					return Undefined, err
				}
				continue
			}
			var v Value
			if ready != nil {
				argv[0] = el
				if ready.reads > 1 {
					argv[1] = Float(float64(i))
				}
				v, err = ready.call(argv[:])
			} else {
				direct[0], direct[1], direct[2] = el, Float(float64(i)), Obj(a.o)
				v, err = rt.callDirect(cb, thisArg, direct[:])
			}
			if err != nil {
				return Undefined, err
			}
			if err := out.push(rt, v); err != nil {
				return Undefined, err
			}
		}
		return out.value(), nil
	})

	r.defIterationMethod(p, "filter", func(rt *Runtime, a *arrayLike, cb Value, thisArg Value) (Value, error) {
		out, err := rt.arraySpeciesCreate(Obj(a.o), 0)
		if err != nil {
			return Undefined, err
		}
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		rt.heap.PinRef(heap.Ref(out.o))
		elH := rt.heap.PinValue(heap.Value(Undefined))
		ready := rt.regCallbackOf(cb, thisArg)
		if ready != nil {
			defer ready.end()
		}
		argv, direct := elementArgs(ready, Obj(a.o))
		for i := int64(0); i < a.n; i++ {
			// An element of the dense storage read at once, the step
			// counted by the callback's call.
			el, present := a.dense(i)
			var err error
			if !present {
				if el, present, err = a.at(rt, i); err != nil {
					return Undefined, err
				}
			}
			if !present {
				continue
			}
			elH.Set(rt.heap, heap.Value(el))
			var keep Value
			if ready != nil {
				argv[0] = el
				if ready.reads > 1 {
					argv[1] = Float(float64(i))
				}
				keep, err = ready.call(argv[:])
			} else {
				direct[0], direct[1], direct[2] = el, Float(float64(i)), Obj(a.o)
				keep, err = rt.callDirect(cb, thisArg, direct[:])
			}
			if err != nil {
				return Undefined, err
			}
			if rt.Truthy(keep) {
				if err := out.push(rt, el); err != nil {
					return Undefined, err
				}
			}
		}
		return out.value(), nil
	})

	r.defIterationMethod(p, "find", func(rt *Runtime, a *arrayLike, cb Value, thisArg Value) (Value, error) {
		v, _, err := rt.findIn(a, cb, thisArg, false)
		return v, err
	})

	r.defIterationMethod(p, "findIndex", func(rt *Runtime, a *arrayLike, cb Value, thisArg Value) (Value, error) {
		_, i, err := rt.findIn(a, cb, thisArg, false)
		return Float(float64(i)), err
	})

	r.defIterationMethod(p, "findLast", func(rt *Runtime, a *arrayLike, cb Value, thisArg Value) (Value, error) {
		v, _, err := rt.findIn(a, cb, thisArg, true)
		return v, err
	})

	r.defIterationMethod(p, "findLastIndex", func(rt *Runtime, a *arrayLike, cb Value, thisArg Value) (Value, error) {
		_, i, err := rt.findIn(a, cb, thisArg, true)
		return Float(float64(i)), err
	})

	r.defIterationMethod(p, "some", func(rt *Runtime, a *arrayLike, cb Value, thisArg Value) (Value, error) {
		ready := rt.regCallbackOf(cb, thisArg)
		if ready != nil {
			defer ready.end()
		}
		argv, direct := elementArgs(ready, Obj(a.o))
		for i := int64(0); i < a.n; i++ {
			// An element of the dense storage read at once, the step
			// counted by the callback's call.
			el, present := a.dense(i)
			var err error
			if !present {
				if el, present, err = a.at(rt, i); err != nil {
					return Undefined, err
				}
			}
			if !present {
				continue
			}
			var res Value
			if ready != nil {
				argv[0] = el
				if ready.reads > 1 {
					argv[1] = Float(float64(i))
				}
				res, err = ready.call(argv[:])
			} else {
				direct[0], direct[1], direct[2] = el, Float(float64(i)), Obj(a.o)
				res, err = rt.callDirect(cb, thisArg, direct[:])
			}
			if err != nil {
				return Undefined, err
			}
			if rt.Truthy(res) {
				return True, nil
			}
		}
		return False, nil
	})

	r.defIterationMethod(p, "every", func(rt *Runtime, a *arrayLike, cb Value, thisArg Value) (Value, error) {
		ready := rt.regCallbackOf(cb, thisArg)
		if ready != nil {
			defer ready.end()
		}
		argv, direct := elementArgs(ready, Obj(a.o))
		for i := int64(0); i < a.n; i++ {
			// An element of the dense storage read at once, the step
			// counted by the callback's call.
			el, present := a.dense(i)
			var err error
			if !present {
				if el, present, err = a.at(rt, i); err != nil {
					return Undefined, err
				}
			}
			if !present {
				continue
			}
			var res Value
			if ready != nil {
				argv[0] = el
				if ready.reads > 1 {
					argv[1] = Float(float64(i))
				}
				res, err = ready.call(argv[:])
			} else {
				direct[0], direct[1], direct[2] = el, Float(float64(i)), Obj(a.o)
				res, err = rt.callDirect(cb, thisArg, direct[:])
			}
			if err != nil {
				return Undefined, err
			}
			if !rt.Truthy(res) {
				return False, nil
			}
		}
		return True, nil
	})

	r.defMethod(p, "reduce", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.reduceArray(this, args, false)
	})

	r.defMethod(p, "sort", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		cmp := arg(args, 0)
		// The comparator is checked before the receiver is even coerced, so a
		// bad one is reported whatever it was going to be applied to.
		if !cmp.IsUndefined() && !rt.isCallable(cmp) {
			return Undefined, rt.throwTypeError("the comparator is not a function")
		}
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		sc := rt.openHeld()
		defer rt.closeHeld(sc)
		rt.heap.PinRef(heap.Ref(a.o))
		sorted, err := rt.sortIndexed(a, cmp)
		if err != nil {
			return Undefined, err
		}
		rt.holdValues(sorted)
		// The present elements go back at the front and the rest of the
		// positions are emptied, which is what moves holes to the end and
		// keeps them holes.
		i := int64(0)
		for ; i < int64(len(sorted)); i++ {
			if err := a.set(rt, i, sorted[i]); err != nil {
				return Undefined, err
			}
		}
		for ; i < a.n; i++ {
			if err := a.remove(rt, i); err != nil {
				return Undefined, err
			}
		}
		return Obj(a.o), nil
	})

	// Symbol.iterator is set alongside values, which it has to be the very same
	// function as.
}

// arrayForEach is Array.prototype.forEach. The array, the callback and its this are
// pinned over the calls, and of an element and of what a call returns it has nothing
// any more as the next is made.
func arrayForEach(rt *Runtime, this Value, args []Value) (Value, error) {
	open := rt.calledOpen()
	sc := rt.heap.OpenHandleScope()
	defer rt.heap.CloseHandleScope(sc)
	a, err := rt.viewArrayLike(this)
	if err != nil {
		return Undefined, err
	}
	cb, thisArg := arg(args, 0), arg(args, 1)
	if !rt.isCallable(cb) {
		return Undefined, rt.throwTypeError("%s requires a function", "forEach")
	}
	rt.heap.PinRef(heap.Ref(a.o))
	rt.heap.PinValue(heap.Value(cb))
	rt.heap.PinValue(heap.Value(thisArg))
	ready := rt.regCallbackOf(cb, thisArg)
	if ready != nil {
		defer ready.end()
		if open {
			ready.open()
		}
	}
	argv, direct := elementArgs(ready, Obj(a.o))
	for i := int64(0); i < a.n; i++ {
		// An element of the dense storage read at once, the step
		// counted by the callback's call.
		el, present := a.dense(i)
		var err error
		if !present {
			if el, present, err = a.at(rt, i); err != nil {
				return Undefined, err
			}
		}
		if !present {
			continue
		}
		if ready != nil {
			argv[0] = el
			if ready.reads > 1 {
				argv[1] = Float(float64(i))
			}
			_, err = ready.call(argv[:])
		} else if open {
			direct[0], direct[1], direct[2] = el, Float(float64(i)), Obj(a.o)
			_, err = rt.callOpen(cb, thisArg, direct[:])
		} else {
			direct[0], direct[1], direct[2] = el, Float(float64(i)), Obj(a.o)
			_, err = rt.callDirect(cb, thisArg, direct[:])
		}
		if err != nil {
			return Undefined, err
		}
	}
	return Undefined, nil
}

// joinWith is join of a's elements, with sep between them, which the caller holds.
func (rt *Runtime) joinWith(a *arrayLike, sep String) (Value, error) {
	if !rt.joinOnce(a.o) {
		return Str(rt.newString("")), nil
	}
	defer rt.joinDone()
	// The pieces are joined rather than merely appended: two elements can
	// end and begin with the halves of one character.
	sb := rt.newParts()
	if err := sb.Grow(joinSize(rt, a, sep)); err != nil {
		return Undefined, err
	}
	ascii := rt.strASCII(sep)
	// The separator is asked what it is once, not at each element.
	between, high, low := rt.strFlatView(sep), rt.strEndsHigh(sep), rt.strStartsLow(sep)
	for i := int64(0); i < a.n; i++ {
		if i > 0 && between != "" {
			sb.write(between, high, low)
		}
		el, err := a.get(rt, i)
		if err != nil {
			return Undefined, err
		}
		// null and undefined contribute nothing, unlike String(el), but
		// the separator before them is written all the same, and asked.
		if el.IsNullish() {
			if err := sb.check(); err != nil {
				return Undefined, err
			}
			continue
		}
		s, err := rt.toString(el)
		if err != nil {
			return Undefined, err
		}
		sb.WriteStr(s)
		ascii = ascii && rt.strASCII(s)
		if err := sb.check(); err != nil {
			return Undefined, err
		}
	}
	if ascii {
		// Every piece was ASCII, so the result is.
		out := sb.String()
		if err := sb.failed(); err != nil {
			return Undefined, err
		}
		return Str(rt.asciiString(textBytes(out))), nil
	}
	return sb.built()
}

// iterationFn is the body of an array method that takes a callback.
type iterationFn func(rt *Runtime, a *arrayLike, cb Value, thisArg Value) (Value, error)

// defIterationMethod defines an array method that takes a callback and an
// optional `this` argument, which is the shape most of them share.
func (r *Runtime) defIterationMethod(p Object, name string, body iterationFn) {
	r.defMethod(p, name, 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		// The receiver is coerced and its length read before the callback is
		// checked, which is the order the specification observes: a getter on
		// length runs even when the callback turns out to be missing.
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		cb := arg(args, 0)
		if !rt.isCallable(cb) {
			return Undefined, rt.throwTypeError("%s requires a function", name)
		}
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		rt.heap.PinRef(heap.Ref(a.o))
		rt.heap.PinValue(heap.Value(cb))
		thisArg := arg(args, 1)
		rt.heap.PinValue(heap.Value(thisArg))
		return body(rt, a, cb, thisArg)
	})
}

// findIn backs find, findIndex, findLast and findLastIndex, which differ only
// in the direction they walk and what they report.
//
// All four visit holes, unlike filter and forEach, reporting them as undefined:
// they are looking for a position, and a hole is a position.
func (r *Runtime) findIn(a *arrayLike, cb, thisArg Value, backwards bool) (Value, int64, error) {
	ready := r.regCallbackOf(cb, thisArg)
	if ready != nil {
		defer ready.end()
	}
	argv, direct := elementArgs(ready, Obj(a.o))
	for k := int64(0); k < a.n; k++ {
		i := k
		if backwards {
			i = a.n - 1 - k
		}
		// An element of the dense storage read at once, the step counted
		// by the callback's call.
		el, present := a.dense(i)
		var err error
		if !present {
			if el, err = a.get(r, i); err != nil {
				return Undefined, -1, err
			}
		}
		var ok Value
		if ready != nil {
			argv[0] = el
			if ready.reads > 1 {
				argv[1] = Float(float64(i))
			}
			ok, err = ready.call(argv[:])
		} else {
			direct[0], direct[1], direct[2] = el, Float(float64(i)), Obj(a.o)
			ok, err = r.callDirect(cb, thisArg, direct[:])
		}
		if err != nil {
			return Undefined, -1, err
		}
		if r.Truthy(ok) {
			return el, i, nil
		}
	}
	return Undefined, -1, nil
}

// reduceArray backs reduce and reduceRight.
func (r *Runtime) reduceArray(this Value, args []Value, backwards bool) (Value, error) {
	name := "reduce"
	if backwards {
		name = "reduceRight"
	}
	a, err := r.viewReceiver(this)
	if err != nil {
		return r.onPrimitive(this, args, err)
	}
	cb := arg(args, 0)
	if !r.isCallable(cb) {
		return Undefined, r.throwTypeError("%s requires a function", name)
	}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.heap.PinRef(heap.Ref(a.o))
	r.heap.PinValue(heap.Value(cb))
	accH := r.heap.PinValue(heap.Value(Undefined))

	k := int64(0)
	var acc Value
	seeded := len(args) > 1
	if seeded {
		acc = args[1]
		accH.Set(r.heap, heap.Value(acc))
	}
	// Without an initial value the first present element seeds the
	// accumulator, and a list with none at all is an error rather than
	// undefined -- the one case where reduce refuses to guess.
	for !seeded && k < a.n {
		i := k
		if backwards {
			i = a.n - 1 - k
		}
		// An element of the dense storage read at once, the step
		// counted by the callback's call.
		el, present := a.dense(i)
		var err error
		if !present {
			if el, present, err = a.at(r, i); err != nil {
				return Undefined, err
			}
		}
		k++
		if present {
			acc, seeded = el, true
			accH.Set(r.heap, heap.Value(acc))
		}
	}
	if !seeded {
		return Undefined, r.throwTypeError("%s of an empty array with no initial value", name)
	}

	ready := r.regCallbackOf(cb, Undefined)
	if ready != nil {
		defer ready.end()
	}
	argv, direct := reduceArgs(ready, Obj(a.o))
	for ; k < a.n; k++ {
		i := k
		if backwards {
			i = a.n - 1 - k
		}
		// An element of the dense storage read at once, the step
		// counted by the callback's call.
		el, present := a.dense(i)
		var err error
		if !present {
			if el, present, err = a.at(r, i); err != nil {
				return Undefined, err
			}
		}
		if !present {
			continue
		}
		if ready != nil {
			argv[0], argv[1] = acc, el
			if ready.reads > 2 {
				argv[2] = Float(float64(i))
			}
			acc, err = ready.call(argv[:])
		} else {
			acc, err = r.reduceDirect(cb, direct, acc, el, i, Obj(a.o))
		}
		if err != nil {
			return Undefined, err
		}
		accH.Set(r.heap, heap.Value(acc))
	}
	return acc, nil
}

// relativeIndex resolves an index argument that may be negative, as slice and
// its relatives accept.
func (r *Runtime) relativeIndex(v Value, length, def int) (int, error) {
	if v.IsUndefined() {
		return def, nil
	}
	n, err := r.toInteger(v)
	if err != nil {
		return 0, err
	}
	if n < 0 {
		n += float64(length)
	}
	switch {
	case n < 0:
		return 0, nil
	case n > float64(length):
		return length, nil
	}
	return int(n), nil
}

// ---------------------------------------------------------------------------
// Iteration protocol
// ---------------------------------------------------------------------------

// iterate drives the iteration protocol, calling fn for each value.
func (r *Runtime) iterate(v Value, fn func(Value) error) error {
	if v.IsObject() && r.objClass(v.Object()) == ClassGenerator {
		// As startForOf: a generator whose iterator method and next are
		// this realm's intrinsics, found as data properties of ordinary
		// objects, is its own iterator, and that next is what is called:
		// nothing could see them looked up, or the iterator method called.
		if next := r.generatorIteration(v.Object()); next != 0 {
			return r.iterateSteps(v, Obj(next), fn)
		}
	}
	method, err := r.iteratorMethod(v)
	if err != nil {
		return err
	}
	if !r.isCallable(method) {
		return r.throwTypeError("%s is not iterable", r.describe(v))
	}
	return r.iterateWith(v, method, fn)
}

// iterateWith is iterate with v's Symbol.iterator method, method, already
// read, which a caller that decides by it -- an iterable or an array-like
// -- reads once.
func (r *Runtime) iterateWith(v, method Value, fn func(Value) error) error {
	if n := r.genIterFn; n != 0 && v.IsObject() && method.IsObject() && method.Object() == n && r.objClass(v.Object()) == ClassGenerator {
		// The intrinsic method, which hands back the generator, on one
		// whose next is the intrinsic one, which is what is called.
		if next := r.generatorIteration(v.Object()); next != 0 {
			return r.iterateSteps(v, Obj(next), fn)
		}
	}
	iter, err := r.call(method, v, nil)
	if err != nil {
		return err
	}
	next, err := r.iteratorNext(iter)
	if err != nil {
		return err
	}
	return iterateArraySteps[struct{}](r, iter, next, fn)
}

// iterateArraySteps is iterateSteps, with an array iterator of this
// realm's walked in place: its cursor resolved once, and each present dense
// element read where fn is called (canReadDense), the rest stepped by
// stepIter. The type parameter lays it out with the collection adders,
// apart from the interpreter's hot code.
func iterateArraySteps[_ any](r *Runtime, iter, next Value, fn func(Value) error) error {
	// The iterator record keeps next throughout the walk. Resolve its
	// array cursor once, but read the position and elements again after
	// each callback: it may advance the iterator or change the array.
	var d *arrayIterData
	if next.IsObject() && next.Object() == r.arrayIterNextFn && iter.IsObject() {
		d, _ = r.objData(iter.Object()).(*arrayIterData)
	}
	if d == nil {
		return r.iterateSteps(iter, next, fn)
	}
	for {
		var val Value
		var ok bool
		if d.canReadDense(r) {
			val, ok = d.a.dense(d.i)
			if ok {
				d.advanceDense(r)
			}
		}
		if !ok {
			var err error
			val, ok, err = r.stepIter(iter, next)
			if err != nil || !ok {
				return err
			}
		}
		if err := fn(val); err != nil {
			// An error from the body closes the iterator, giving it a chance
			// to release resources.
			r.closeIterator(iter, err)
			return err
		}
	}
}

// iterateSteps steps iter with next, its next method, to its end, calling
// fn for each value.
func (r *Runtime) iterateSteps(iter, next Value, fn func(Value) error) error {
	// The iterator record keeps next, even if fn replaces it. Resolve
	// a generator once, but let regGenStep check its state each time:
	// fn can resume it or close it between steps.
	var st iterState
	var g *generator
	if next.IsObject() && next.Object() == r.genNextFn {
		st.iter, st.next = iter, next
		g = r.regGenCursor(&st)
	}
	for {
		var val Value
		var ok bool
		var err error
		if g != nil {
			val, ok, err = r.regGenStep(&st, g)
		} else {
			val, ok, err = r.stepIter(iter, next)
		}
		if err != nil || !ok {
			return err
		}
		if err := fn(val); err != nil {
			// An error from the body closes the iterator, giving it a chance
			// to release resources.
			r.closeIterator(iter, err)
			return err
		}
	}
}

// closeIterator calls an iterator's return method because of cause, ignoring
// any error since the original failure is what matters. Nothing but cause,
// if it is an exception, may have the value it throws, so it is held.
func (r *Runtime) closeIterator(iter Value, cause error) {
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.holdThrown(cause)
	// The error is discarded: this form is for closing during an abrupt
	// completion, where the completion already in flight is the one that
	// matters.
	_ = r.closeIteratorErr(iter)
}

// closeIteratorErr closes an iterator and reports what went wrong.
//
// Closing during an ordinary completion -- a helper's own return(), or take
// reaching its limit -- has nothing else in flight, so a failure there is the
// result rather than something to swallow.
func (r *Runtime) closeIteratorErr(iter Value) error {
	ret, err := r.getValueProp(iter, atomReturn)
	if err != nil {
		return err
	}
	if ret.IsUndefined() || ret.IsNull() {
		return nil
	}
	if !r.isCallable(ret) {
		return r.throwTypeError("the iterator's return is not a function")
	}
	ok, err := r.iterReturn(ret, iter)
	if err != nil {
		return err
	}
	if !ok {
		return r.throwTypeError("the iterator's return did not give an object")
	}
	return nil
}

// arrayIterKind says what an array iterator yields.
type arrayIterKind uint8

const (
	iterValues arrayIterKind = iota
	iterKeys
	iterEntries
)

// newArrayIterator builds an iterator over an array's elements.
func (r *Runtime) newArrayIterator(target Value) (Value, error) {
	return r.newArrayIteratorKind(target, iterValues)
}

// newArrayIteratorKind builds an iterator over an array's indices, elements or
// both.
//
// It reads length and each element as it goes rather than taking a snapshot,
// because an array that grows or shrinks during iteration is meant to be seen
// doing so. Reading through the property table rather than the dense elements
// is what makes a frozen or sparse array iterate at all: freezing moves the
// elements out of the dense slice.
func (r *Runtime) newArrayIteratorKind(target Value, kind arrayIterKind) (Value, error) {
	o, err := r.toObject(target)
	if err != nil {
		return Undefined, err
	}
	d := &arrayIterData{a: arrayLike{r: r, o: o}, kind: kind}
	return Obj(r.newObjWith(r.proto.arrayIter, ClassIterator, objExtensible, d, unsafe.Sizeof(*d))), nil
}

// arrayIterData is where an array iterator is in its array.
type arrayIterData struct {
	a    arrayLike
	kind arrayIterKind
	i    int64
	done bool
}

// initArrayIteratorProto fills in %ArrayIteratorPrototype%.
//
// The next method lives here rather than on each iterator, so that every array
// iterator has the same one -- which a script can check, and which is what
// makes the prototype worth having.
func (r *Runtime) initArrayIteratorProto() {
	p := r.proto.arrayIter
	r.arrayIterNextFn = r.defMethod(p, "next", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		d, ok := rt.arrayIterOf(this)
		if !ok {
			return Undefined, rt.throwTypeError(
				"Array Iterator.prototype.next called on an incompatible receiver")
		}
		v, ok, err := rt.arrayIterStep(d)
		if err != nil {
			return Undefined, err
		}
		return Obj(rt.iterResult(v, !ok)), nil
	})
	r.arrayNextSlot = r.objFindOwn(p, atomNext)
	r.objFn(r.arrayIterNextFn).iterNext = iterNextArray
	r.objSetOwnRaw(p, r.atoms.internSymbol(r.wellKnown.toStringTag), Str(r.newString("Array Iterator")), propConfigurable)
}

// arrayIterStep is an array iterator's next, as its value and false once it
// is done, without the result object: the length read, and the element, as
// the iterator reads them, through whatever getters there are.
func (r *Runtime) arrayIterStep(d *arrayIterData) (Value, bool, error) {
	if d.done {
		return Undefined, false, nil
	}
	var n int64
	var err error
	if r.objClass(d.a.o) == ClassTypedArray {
		// A typed array's is how many elements its view has, whatever its
		// length property says. One whose buffer was detached mid-iteration
		// is a TypeError rather than a silent end: its count is zero, which
		// would otherwise look like exhaustion.
		var t *typedArrayData
		if t, err = r.typedArrayOf(Obj(d.a.o), "Array Iterator.prototype.next"); err == nil {
			n = int64(t.count())
		}
	} else {
		n, err = r.lengthOf(d.a.o)
	}
	if err != nil {
		d.done = true
		return Undefined, false, err
	}
	if d.i >= n {
		d.done = true
		return Undefined, false, nil
	}
	idx := d.i
	d.i++
	if d.kind == iterKeys {
		return Float(float64(idx)), true, nil
	}
	v, err := d.a.get(r, idx)
	if err != nil {
		d.done = true
		return Undefined, false, err
	}
	if d.kind == iterEntries {
		v = Obj(r.newArrayFrom([]Value{Float(float64(idx)), v}))
	}
	return v, true, nil
}

func (r *Runtime) arrayIterOf(v Value) (*arrayIterData, bool) {
	if !v.IsObject() {
		return nil, false
	}
	d, ok := r.objData(v.Object()).(*arrayIterData)
	return d, ok
}

// ---------------------------------------------------------------------------
// Number, Boolean, Symbol
// ---------------------------------------------------------------------------

func (r *Runtime) initNumberBuiltins() {
	p := r.proto.number

	ctor := r.newCtor("Number", 1, p, func(rt *Runtime, this Value, args []Value) (Value, error) {
		n := float64(0)
		if len(args) > 0 {
			// Number is the one place a BigInt converts to a Number without
			// complaint: it is what a program asking for the conversion
			// explicitly has written, as opposed to one mixing the two kinds
			// by accident.
			prim, err := rt.toPrimitive(args[0], hintNumber)
			if err != nil {
				return Undefined, err
			}
			if prim.IsBigInt() {
				n = rt.bigValFloat(prim)
			} else {
				v, err := rt.toNumber(prim)
				if err != nil {
					return Undefined, err
				}
				n = v
			}
		}
		if !rt.Constructing() {
			return Float(n), nil
		}
		o := rt.newObj(rt.proto.number, ClassNumberWrapper)
		rt.objSetData(o, n)
		return Obj(o), nil
	})

	setElemOp(r, ctor, elemNumberOf)

	r.defConst(ctor, "MAX_SAFE_INTEGER", Float(maxSafeInteger))
	r.defConst(ctor, "MIN_SAFE_INTEGER", Float(-maxSafeInteger))
	r.defConst(ctor, "MAX_VALUE", Float(math.MaxFloat64))
	r.defConst(ctor, "MIN_VALUE", Float(5e-324))
	r.defConst(ctor, "EPSILON", Float(2.220446049250313e-16))
	r.defConst(ctor, "POSITIVE_INFINITY", Float(inf(1)))
	r.defConst(ctor, "NEGATIVE_INFINITY", Float(inf(-1)))
	r.defConst(ctor, "NaN", Float(nan()))

	r.defMethod(ctor, "isInteger", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v := arg(args, 0)
		return Bool(v.IsNumber() && isFiniteInteger(v.Number())), nil
	})
	r.defMethod(ctor, "isSafeInteger", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v := arg(args, 0)
		return Bool(v.IsNumber() && isFiniteInteger(v.Number()) &&
			math.Abs(v.Number()) <= maxSafeInteger), nil
	})
	r.defMethod(ctor, "isFinite", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		// Unlike the global isFinite, this does not coerce its argument.
		v := arg(args, 0)
		return Bool(v.IsNumber() && !math.IsNaN(v.Number()) && !math.IsInf(v.Number(), 0)), nil
	})
	r.defMethod(ctor, "isNaN", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v := arg(args, 0)
		return Bool(v.IsNumber() && math.IsNaN(v.Number())), nil
	})
	for name, op := range map[string]uint8{"isInteger": elemNumIsInteger, "isSafeInteger": elemNumIsSafeInteger,
		"isFinite": elemNumIsFinite, "isNaN": elemNumIsNaN} {
		setElemOp(r, r.objGetOwn(ctor, r.atoms.intern(name)).value().Object(), op)
	}

	r.defMethod(p, "toString", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if len(args) == 0 && this.IsNumber() {
			return Str(rt.numberString(this.Number())), nil
		}
		n, err := rt.thisNumber(this)
		if err != nil {
			return Undefined, err
		}
		radix := 10
		if rv := arg(args, 0); !rv.IsUndefined() {
			ri, err := rt.toInteger(rv)
			if err != nil {
				return Undefined, err
			}
			if ri < 2 || ri > 36 {
				return Undefined, rt.throwRangeError("the radix must be between 2 and 36")
			}
			radix = int(ri)
		}
		if radix == 10 {
			return Str(rt.numberString(n)), nil
		}
		return Str(rt.newString(jsnum.FormatRadix(n, radix))), nil
	})

	r.defMethod(p, "valueOf", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		n, err := rt.thisNumber(this)
		if err != nil {
			return Undefined, err
		}
		return Float(n), nil
	})

	r.defMethod(p, "toFixed", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		n, err := rt.thisNumber(this)
		if err != nil {
			return Undefined, err
		}
		digits, err := rt.toInteger(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		if digits < 0 || digits > 100 {
			return Undefined, rt.throwRangeError("toFixed() digits must be between 0 and 100")
		}
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return Str(rt.newString(jsnum.FormatFloat(n))), nil
		}
		// Below 1e21 the digits are at most 21 before the point and 100
		// after it.
		var buf [128]byte
		return Str(rt.asciiString(appendFixed(buf[:0], n, int(digits)))), nil
	})
	for name, op := range map[string]uint8{"toString": elemNumToString, "valueOf": elemNumValueOf, "toFixed": elemNumToFixed} {
		setElemOp(r, r.objGetOwn(p, r.atoms.intern(name)).value().Object(), op)
	}
}

// thisNumber unwraps the receiver of a Number method.
func (r *Runtime) thisNumber(this Value) (float64, error) {
	if this.IsNumber() {
		return this.Number(), nil
	}
	if this.IsObject() && r.objClass(this.Object()) == ClassNumberWrapper {
		if n, ok := r.objData(this.Object()).(float64); ok {
			return n, nil
		}
	}
	return 0, r.throwTypeError("this is not a number")
}

func isFiniteInteger(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0) && f == math.Trunc(f)
}

func (r *Runtime) initBooleanBuiltins() {
	p := r.proto.boolean
	boolCtor := r.newCtor("Boolean", 1, p, func(rt *Runtime, this Value, args []Value) (Value, error) {
		b := rt.Truthy(arg(args, 0))
		if !rt.Constructing() {
			return Bool(b), nil
		}
		// Called with new, the result is a wrapper object whose valueOf gives
		// the primitive back.
		o := rt.newObj(rt.proto.boolean, ClassBooleanWrapper)
		rt.objSetData(o, b)
		return Obj(o), nil
	})
	setElemOp(r, boolCtor, elemBooleanOf)
	r.defMethod(p, "toString", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		b, err := rt.thisBool(this)
		if err != nil {
			return Undefined, err
		}
		if b {
			return Str(rt.newString("true")), nil
		}
		return Str(rt.newString("false")), nil
	})
	r.defMethod(p, "valueOf", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		b, err := rt.thisBool(this)
		if err != nil {
			return Undefined, err
		}
		return Bool(b), nil
	})
}

func (r *Runtime) thisBool(this Value) (bool, error) {
	if this.IsBool() {
		return this.BoolValue(), nil
	}
	if this.IsObject() && r.objClass(this.Object()) == ClassBooleanWrapper {
		if b, ok := r.objData(this.Object()).(bool); ok {
			return b, nil
		}
	}
	return false, r.throwTypeError("this is not a boolean")
}

func (r *Runtime) initSymbolBuiltins() {
	p := r.proto.symbol

	ctor := r.newCtor("Symbol", 0, p, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if rt.Constructing() {
			// Symbol refuses to construct, so that every symbol is a
			// primitive. It is still a constructor, which is why a class may
			// extend it -- the refusal happens when the subclass is built.
			return Undefined, rt.throwTypeError("Symbol is not a constructor")
		}
		d := arg(args, 0)
		if d.IsUndefined() {
			return Sym(rt.newSymbol("", false)), nil
		}
		s, err := rt.toString(d)
		if err != nil {
			return Undefined, err
		}
		return Sym(rt.newSymbol(ownGo[struct{}](rt, s), true)), nil
	})
	r.defMethod(ctor, "for", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := rt.toString(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		key := ownGo[struct{}](rt, s)
		if sym, ok := rt.symbolRegistry[key]; ok {
			return Sym(sym), nil
		}
		sym := rt.newRegisteredSymbol(key)
		rt.symbolRegistry[key] = sym
		rt.rootsNew.add(heap.Ref(sym))
		return Sym(sym), nil
	})

	r.defMethod(ctor, "keyFor", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v := arg(args, 0)
		if !v.IsSymbol() {
			return Undefined, rt.throwTypeError("Symbol.keyFor requires a symbol")
		}
		if s := v.Symbol(); rt.symbolRegistered(s) {
			return Str(rt.newString(rt.symbolDesc(s))), nil
		}
		return Undefined, nil
	})

	// In V8's order, which Object.getOwnPropertyNames(Symbol) shows; a map
	// ranged over here made it, and the atoms' numbers, differ by the run.
	wk := r.wellKnown
	for _, s := range [...]struct {
		name string
		sym  Symbol
	}{
		{"asyncIterator", wk.asyncIterator}, {"hasInstance", wk.hasInstance},
		{"isConcatSpreadable", wk.isConcatSpreadable}, {"iterator", wk.iterator},
		{"match", wk.match}, {"matchAll", wk.matchAll}, {"replace", wk.replace},
		{"search", wk.search}, {"species", wk.species}, {"split", wk.split},
		{"toPrimitive", wk.toPrimitive}, {"toStringTag", wk.toStringTag},
		{"unscopables", wk.unscopables}, {"dispose", wk.dispose},
		{"asyncDispose", wk.asyncDispose},
	} {
		r.defConst(ctor, s.name, Sym(s.sym))
	}

	r.defMethod(p, "toString", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := rt.thisSymbol(this)
		if err != nil {
			return Undefined, err
		}
		return Str(rt.newString(rt.symbolString(s))), nil
	})
	r.defMethod(p, "valueOf", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := rt.thisSymbol(this)
		if err != nil {
			return Undefined, err
		}
		return Sym(s), nil
	})
	r.defToStringTag(p, "Symbol")

	r.defGetter(p, "description", func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := rt.thisSymbol(this)
		if err != nil {
			return Undefined, err
		}
		if !rt.symbolHasDesc(s) {
			return Undefined, nil
		}
		return Str(rt.newString(rt.symbolDesc(s))), nil
	})

	// A symbol wrapper coerces to the symbol it wraps rather than throwing the
	// way an implicit conversion of a symbol does, which is what makes
	// `Object(sym) == sym` true. The hint is ignored: there is nothing else it
	// could produce.
	r.defSymbolMethod(p, r.wellKnown.toPrimitive, "[Symbol.toPrimitive]", 1,
		func(rt *Runtime, this Value, args []Value) (Value, error) {
			s, err := rt.thisSymbol(this)
			if err != nil {
				return Undefined, err
			}
			return Sym(s), nil
		})
	// The method is not writable, which is how a script can tell it apart from
	// one a program installed.
	if pd := r.objGetOwn(p, r.atoms.internSymbol(r.wellKnown.toPrimitive)); pd.ok() {
		pd.setFlags(pd.flags() &^ propWritable)
	}
}

func (r *Runtime) thisSymbol(this Value) (Symbol, error) {
	if this.IsSymbol() {
		return this.Symbol(), nil
	}
	if this.IsObject() && r.objClass(this.Object()) == ClassSymbolWrapper {
		if sb, ok := r.objData(this.Object()).(*symbolBox); ok {
			return sb.sym, nil
		}
	}
	return 0, r.throwTypeError("this is not a symbol")
}

// ---------------------------------------------------------------------------
// Error
// ---------------------------------------------------------------------------

func (r *Runtime) initErrorBuiltins() {
	for k := errorKind(0); k < errorKindCount; k++ {
		kind := k
		proto := r.proto.nativeErrors[k]
		name := errorKindNames[k]

		// The prototype's keys in V8's order (keyorder.go).
		keyOrder[struct{}](r, 0, proto, name)
		r.objSetOwnRaw(proto, atomName, Str(r.newString(name)), propWritable|propConfigurable)
		r.objSetOwnRaw(proto, atomMessage, Str(emptyString), propWritable|propConfigurable)

		// AggregateError takes the list of errors before the message, so it has
		// one more parameter than the rest, and SuppressedError the error and
		// what it suppressed, and no options.
		arity := 1
		switch kind {
		case errAggregate:
			arity = 2
		case errSuppressed:
			arity = 3
		}
		ctor := r.newCtor(name, arity, proto, func(rt *Runtime, this Value, args []Value) (Value, error) {
			// Its prototype, new.target's, is read before the message is made
			// a string.
			made, err := rt.protoFromNewTargetErr(rt.proto.nativeErrors[kind])
			if err != nil {
				return Undefined, err
			}
			// An error is given its message and its stack, and perhaps a
			// cause, before anything else sees it: the table is made with room
			// for them rather than grown twice on the way.
			o := rt.newErrorObject(made)
			// Under WithNodeQuirks the own stack comes first, as V8 lists an
			// error's keys. The trace leaves out the constructor itself,
			// and a subclass's constructors too: everything up to and
			// including new.target's.
			var until Object
			if f := rt.topFrame(); f != nil && f.newTarget.IsObject() && f.newTarget.Object() != f.callee {
				until = f.newTarget.Object()
			}
			rt.attachStack(o, rt.captureTrace(until, true))
			// AggregateError takes the list of causes first, so its message is
			// the second argument rather than the first.
			msgArg, optsArg := arg(args, 0), arg(args, 1)
			switch kind {
			case errAggregate:
				msgArg, optsArg = arg(args, 1), arg(args, 2)
			case errSuppressed:
				msgArg, optsArg = arg(args, 2), Undefined
			}
			if m := msgArg; !m.IsUndefined() {
				s, err := rt.toString(m)
				if err != nil {
					return Undefined, err
				}
				rt.objSetOwnRaw(o, atomMessage, Str(s), propWritable|propConfigurable)
			}
			// The cause option, when present, is attached as an own property.
			if opts := optsArg; opts.IsObject() {
				causeKey := rt.atoms.intern("cause")
				// The options object is asked whether it has one before it is
				// asked for it, and a proxy that refuses to answer is refusing
				// the construction rather than saying no.
				has, err := rt.hasPropErr(opts.Object(), causeKey)
				if err != nil {
					return Undefined, err
				}
				if has {
					cause, err := rt.getProp(opts.Object(), causeKey, opts)
					if err != nil {
						return Undefined, err
					}
					rt.objSetOwnRaw(o, causeKey, cause, propWritable|propConfigurable)
				}
			}
			// A SuppressedError holds the error and what it suppressed, set
			// after the message.
			if kind == errSuppressed {
				rt.objSetOwnRaw(o, rt.atoms.intern("error"), arg(args, 0), propWritable|propConfigurable)
				rt.objSetOwnRaw(o, rt.atoms.intern("suppressed"), arg(args, 1), propWritable|propConfigurable)
			}
			// The list of errors is drained last, after the message and the
			// options have been read: the iterator may run user code, and it
			// runs after they do.
			if kind == errAggregate {
				defer rt.closeHeld(rt.openHeld())
				errs := rt.newHeldList()
				if err := rt.iterate(arg(args, 0), func(v Value) error {
					errs.add(v)
					return nil
				}); err != nil {
					return Undefined, err
				}
				list, err := rt.arrayOf(errs.values())
				if err != nil {
					return Undefined, err
				}
				rt.objSetOwnRaw(o, rt.atoms.intern("errors"), list, propWritable|propConfigurable)
			}
			return Obj(o), nil
		})
		r.proto.errorCtors[k] = ctor

		// The native error constructors inherit from Error itself.
		if k != errError {
			r.objSetProto(ctor, r.proto.errorCtors[errError])
		}
	}

	r.defMethod(r.proto.err, "toString", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if !this.IsObject() {
			return Undefined, rt.throwTypeError("Error.prototype.toString requires an object")
		}
		s, err := rt.errorToString(this.Object())
		if err != nil {
			return Undefined, err
		}
		return Str(rt.newString(s)), nil
	})
}

// ---------------------------------------------------------------------------
// Math
// ---------------------------------------------------------------------------

func (r *Runtime) initMathBuiltins() {
	m := r.newObj(r.proto.object, ClassMathObject)
	keyOrder[struct{}](r, m, 0, "Math")
	r.defToStringTag(m, "Math")
	r.defValue(r.global, "Math", Obj(m))

	r.defConst(m, "PI", Float(math.Pi))
	r.defConst(m, "E", Float(math.E))
	r.defConst(m, "LN2", Float(math.Ln2))
	r.defConst(m, "LN10", Float(math.Log(10)))
	r.defConst(m, "LOG2E", Float(1/math.Ln2))
	r.defConst(m, "LOG10E", Float(1/math.Log(10)))
	r.defConst(m, "SQRT2", Float(math.Sqrt2))
	r.defConst(m, "SQRT1_2", Float(math.Sqrt(0.5)))

	// The single-argument functions differ only in which Go function they
	// call; see unaryMathFuncs.
	for i, name := range unaryMathNames {
		f := unaryMath[i+1]
		fo := r.defMethod(m, name, 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
			n, err := rt.toNumber(arg(args, 0))
			if err != nil {
				return Undefined, err
			}
			return Float(f(n)), nil
		})
		r.objFn(fo).mathOp = uint8(i + 1)
	}

	pow := r.defMethod(m, "pow", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		a, err := rt.toNumber(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		b, err := rt.toNumber(arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		return Float(jsPow(a, b)), nil
	})

	atan2 := r.defMethod(m, "atan2", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		a, err := rt.toNumber(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		b, err := rt.toNumber(arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		return Float(fdlibm.Atan2(a, b)), nil
	})

	r.objFn(r.defMethod(m, "max", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.mathExtremum(args, true)
	})).mathOp = mathMax
	r.objFn(r.defMethod(m, "min", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.mathExtremum(args, false)
	})).mathOp = mathMin

	hypot := r.defMethod(m, "hypot", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		nums, err := rt.coerceAll(args)
		if err != nil {
			return Undefined, err
		}
		return Float(jsHypot(nums)), nil
	})

	r.objFn(pow).mathOp, r.objFn(atan2).mathOp, r.objFn(hypot).mathOp = mathPow, mathAtan2, mathHypot

	r.randomFn = r.defMethod(m, "random", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return Float(rt.random()), nil
	})
	// It calls nothing and cannot throw: a call applies it without a frame
	// (collectionOp).
	setElemOp(r, r.randomFn, elemRandom)
	setMathFns[struct{}](r.Realm, pow, atan2, hypot)
}

// coerceAll converts every argument to a number, in the order they were
// written.
//
// Math.max and its relatives convert the whole list before they look at any of
// it, so an argument whose valueOf has a side effect has it even when an
// earlier argument has already settled the answer.
func (r *Runtime) coerceAll(args []Value) ([]float64, error) {
	nums := make([]float64, len(args))
	for i, a := range args {
		n, err := r.toNumber(a)
		if err != nil {
			return nil, err
		}
		nums[i] = n
	}
	return nums, nil
}

// extremum2 is Math.max or Math.min of two numbers: NaN if either is, and -0
// below +0.
// mathMax and mathMin are funcData.mathOp for Math.max and Math.min, past
// every index of unaryMath.
const (
	mathMax = 254
	mathMin = 255
)

// mathAsIntN and mathAsUintN are funcData.mathOp for BigInt.asIntN and
// BigInt.asUintN, which mathCall applies to a BigInt and a width of at
// most 64 bits (bigAsNCall).
const (
	mathAsIntN  = 252
	mathAsUintN = 253
)

// mathBigInt is funcData.mathOp for BigInt called as a function, which
// mathCall applies to an integral number of the int64 range, or a BigInt
// (bigIntCall).
const mathBigInt = 251

// mathHypot, mathAtan2, mathPow and mathImul are funcData.mathOp for
// Math.hypot, Math.atan2, Math.pow and Math.imul, which mathCall applies to
// two numbers.
const (
	mathHypot = 247
	mathAtan2 = 248
	mathPow   = 249
	mathImul  = 250
)

// mathCall applies the Math function op marks to args, where they are what
// it takes without a conversion that could call anything: a number for a
// function of one, two numbers for max and min. It reports false otherwise,
// for the function to be called.
func (r *Runtime) mathCall(op uint8, args []Value) (Value, bool) {
	if op >= mathHypot && op < mathMax {
		switch op {
		case mathBigInt:
			return r.bigIntCall(args)
		case mathAsIntN, mathAsUintN:
			return r.bigAsNCall(op == mathAsIntN, args)
		}
		if len(args) != 2 || !args[0].IsNumber() || !args[1].IsNumber() {
			return Undefined, false
		}
		x, y := args[0].Number(), args[1].Number()
		switch op {
		case mathImul:
			return Int32(toInt32(x) * toInt32(y)), true
		case mathPow:
			return Float(jsPow(x, y)), true
		case mathAtan2:
			return Float(fdlibm.Atan2(x, y)), true
		}
		return Float(jsHypot([]float64{x, y})), true
	}
	if op < mathMax {
		if len(args) != 0 && args[0].IsNumber() {
			return Float(unaryMath[op](args[0].Number())), true
		}
		return Undefined, false
	}
	if len(args) == 2 && args[0].IsNumber() && args[1].IsNumber() {
		return Float(extremum2(args[0].Number(), args[1].Number(), op == mathMax)), true
	}
	return Undefined, false
}

func extremum2(a, b float64, wantMax bool) float64 {
	switch {
	case a != a || b != b:
		return nan()
	case a == b:
		// Only the zeros' signs can differ.
		if wantMax == math.Signbit(a) {
			return b
		}
		return a
	case (a > b) == wantMax:
		return a
	}
	return b
}

// mathExtremum implements Math.max and Math.min, which return NaN if any
// argument is NaN and treat -0 as less than +0.
func (r *Runtime) mathExtremum(args []Value, wantMax bool) (Value, error) {
	if len(args) == 2 && args[0].IsNumber() && args[1].IsNumber() {
		// Two numbers, the usual call, need no list converted first.
		return Float(extremum2(args[0].Number(), args[1].Number(), wantMax)), nil
	}
	nums, err := r.coerceAll(args)
	if err != nil {
		return Undefined, err
	}
	best := inf(-1)
	if !wantMax {
		best = inf(1)
	}
	for _, n := range nums {
		if math.IsNaN(n) {
			return Float(nan()), nil
		}
		switch {
		case wantMax && (n > best || (n == 0 && best == 0 && !math.Signbit(n))):
			best = n
		case !wantMax && (n < best || (n == 0 && best == 0 && math.Signbit(n))):
			best = n
		}
	}
	return Float(best), nil
}

// jsRound rounds half toward positive infinity, which differs from math.Round
// for negative halves: Math.round(-0.5) is -0, not -1.
//
// The sign of a zero result is the sign of the argument, so Math.round(-0.2) is
// -0 as well -- visible through 1/x, which is where a program notices.
func jsRound(f float64) float64 {
	switch {
	case math.IsNaN(f), math.IsInf(f, 0), f == 0:
		return f
	case f > 0 && f < 0.5:
		return 0
	case f < 0 && f >= -0.5:
		return math.Copysign(0, -1)
	case math.Abs(f) >= 1<<52:
		// Past this every double is already a whole number, and adding a half
		// to one would round rather than carry.
		return f
	}
	return math.Floor(f + 0.5)
}

// jsHypot is Math.hypot of numbers.
func jsHypot(nums []float64) float64 {
	// An infinity wins over a NaN here, unlike everywhere else: the length
	// of a vector with an infinite side is infinite whatever the other
	// sides are, including unknown.
	sawNaN, largest := false, 0.0
	for _, n := range nums {
		switch {
		case math.IsInf(n, 0):
			return inf(1)
		case math.IsNaN(n):
			sawNaN = true
		default:
			if a := math.Abs(n); a > largest {
				largest = a
			}
		}
	}
	if sawNaN {
		return nan()
	}
	if largest == 0 {
		return 0
	}
	// The squares are scaled by the largest term, so that a vector of large
	// or small components neither overflows nor underflows on the way, and
	// summed with Kahan's compensation, as V8's MathHypot sums them: the
	// plain sum made Math.hypot(7, 1, 2) 7.348469228349535, the last bit
	// past √54's and V8's.
	sum, compensation := 0.0, 0.0
	for _, n := range nums {
		q := n / largest
		// Each step rounded, which arm64 would fuse.
		summand := float64(q*q) - compensation
		preliminary := sum + summand
		compensation = float64(preliminary-sum) - summand
		sum = preliminary
	}
	return math.Sqrt(sum) * largest
}

func jsSign(f float64) float64 {
	switch {
	case math.IsNaN(f):
		return f
	case f > 0:
		return 1
	case f < 0:
		return -1
	}
	// Preserves -0 and +0.
	return f
}

// ---------------------------------------------------------------------------
// Global functions
// ---------------------------------------------------------------------------

func (r *Runtime) initGlobalFunctions() {
	// Number.parseInt and Number.parseFloat are the global functions
	// themselves rather than copies, which is what makes Number.parseInt ===
	// parseInt. They are installed once the globals exist.
	defer func() {
		ctor, ok := r.globalObj("Number")
		if !ok {
			return
		}
		for _, name := range []string{"parseInt", "parseFloat"} {
			key := r.atoms.intern(name)
			if p := r.objGetOwn(r.global, key); p.ok() {
				r.objSetOwnRaw(ctor, key, p.value(), propWritable|propConfigurable)
			}
		}
	}()

	r.defMethod(r.global, "parseInt", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.globalParseInt(args)
	})
	r.defMethod(r.global, "parseFloat", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.globalParseFloat(args)
	})
	r.defMethod(r.global, "isNaN", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		n, err := rt.toNumber(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		return Bool(math.IsNaN(n)), nil
	})
	r.defMethod(r.global, "isFinite", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		n, err := rt.toNumber(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		return Bool(!math.IsNaN(n) && !math.IsInf(n, 0)), nil
	})
	for name, op := range map[string]uint8{"parseInt": elemParseInt, "parseFloat": elemParseFloat, "isNaN": elemIsNaN, "isFinite": elemIsFinite} {
		setElemOp(r, r.objGetOwn(r.global, r.atoms.intern(name)).value().Object(), op)
	}
}

func (r *Runtime) globalParseInt(args []Value) (Value, error) {
	s, err := r.toString(arg(args, 0))
	if err != nil {
		return Undefined, err
	}
	radix := 0
	if rv := arg(args, 1); !rv.IsUndefined() {
		n, err := r.toInt32(rv)
		if err != nil {
			return Undefined, err
		}
		radix = int(n)
	}
	return Float(jsnum.ParseIntPrefix(r.strFlatView(s), radix)), nil
}

func (r *Runtime) globalParseFloat(args []Value) (Value, error) {
	s, err := r.toString(arg(args, 0))
	if err != nil {
		return Undefined, err
	}
	return Float(jsnum.ParseFloatPrefix(r.strFlatView(s))), nil
}

// wtf8 is used by the string built-ins.
var _ = wtf8.Count

// mathRandomCache is how many numbers Math.random's cache holds, as V8's.
const mathRandomCache = 64

// mathRandom is Math.random's state, kept as V8 keeps it for each context:
// the numbers xorshift128+ made last, taken from the end of the cache, and
// the generator's two words. Native code takes a number from the cache
// itself (abi.Encoding's RandomCount and RandomNumbers) and calls Go only
// to fill it again (refillRandom).
type mathRandom struct {
	// count is how many numbers are left: numbers[count-1] is the next.
	count   int64
	s0, s1  uint64
	numbers [mathRandomCache]float64
	source  *rand.Rand
	// cell is the validity of the code that takes its numbers from the
	// cache itself (ssa.OpRandomF64, Intrinsic's Valid): a host's source,
	// not trusted to run no script (hostRandom), ends it
	// (jitRandomSourced), the code compiled again to call the built-in.
	cell randomCell
}

// hostRandom reports whether Math.random draws from a source of the host's
// (SetRandomSource). It must never run script or use the runtime in any
// other way, nor may a host's clock (SetClock); the engine does not trust
// either to keep to that. So no leaf draws a number then -- the
// interpreter's, native code's (ssa.GoRandom) -- and the call is the
// built-in's, with a frame, after which compiled code reads again what
// script run against the rule had written.
func (r *Runtime) hostRandom() bool { return r.rnd != nil && r.rnd.source != nil }

// random returns a pseudo-random number in [0, 1): the next in the cache,
// filled again when it is empty.
func (r *Runtime) random() float64 {
	m := r.rnd
	if m == nil || m.count == 0 {
		m = r.refillRandom()
	}
	m.count--
	return m.numbers[m.count]
}

// refillRandom fills Math.random's cache with the generator's next
// mathRandomCache numbers, as V8's MathRandom::RefillCache does, making
// the state at the first use. The generator is seeded from the
// process-wide source, so that two runtimes in a process do not draw the
// same sequence, and building a runtime does nothing for it.
func (r *Runtime) refillRandom() *mathRandom {
	m := r.mathRandom()
	if m.source != nil {
		if verifyWindows {
			verifyScriptEntered(r, "the host's random source")
		}
		// A host source advances once per call, including calls from native code.
		m.numbers[0] = m.source.Float64()
		m.count = 1
		return m
	}
	s0, s1 := m.s0, m.s1
	for i := range m.numbers {
		// xorshift128+, V8's XorShift128.
		x, y := s0, s1
		s0 = y
		x ^= x << 23
		x ^= x >> 17
		x ^= y
		x ^= y >> 26
		s1 = x
		// The top 53 bits of the generator's output, s0 + s1, over 2^53,
		// an exact division: V8's ToDouble of XorShift128's result, so that
		// a seed's numbers are V8's to the bit (WithRandomSeed).
		m.numbers[i] = float64((s0+s1)>>11) / (1 << 53)
	}
	m.s0, m.s1 = s0, s1
	m.count = mathRandomCache
	return m
}

// mathRandom is the runtime's Math.random state, made and seeded the first
// time it is needed, its cache empty.
func (r *Runtime) mathRandom() *mathRandom {
	if r.rnd == nil {
		m := new(mathRandom)
		// xorshift128+ never leaves a state of two zero words.
		for m.s0 == 0 && m.s1 == 0 {
			m.s0, m.s1 = rand.Uint64(), rand.Uint64()
		}
		jitRandomSourced(m)
		r.rnd = m
	}
	return r.rnd
}

// seedRandom sets Math.random's generator to the state seed gives, the
// state V8 starts a context's generator in under --random-seed
// (MathRandom::RefillCache): each word MurmurHash3's finalizer of the seed
// and of its complement, which are never both zero. Its cache starts
// empty, so that the first number is the first the state makes.
func (r *Runtime) seedRandom(seed uint64) {
	m := &mathRandom{s0: murmurMix(seed), s1: murmurMix(^seed)}
	jitRandomSourced(m)
	r.rnd = m
}

// murmurMix is MurmurHash3's 64-bit finalizer, V8's
// RandomNumberGenerator::MurmurHash3.
func murmurMix(h uint64) uint64 {
	h ^= h >> 33
	h *= 0xFF51AFD7ED558CCD
	h ^= h >> 33
	h *= 0xC4CEB9FE1A85EC53
	h ^= h >> 33
	return h
}

// SetRandomSource changes the generator without moving the cache that native
// code holds. Discard any numbers drawn before the switch. src must never run
// script or use the runtime in any other way (hostRandom).
func (r *Runtime) SetRandomSource(src rand.Source) {
	if src == nil && r.rnd == nil {
		return
	}
	m := r.mathRandom()
	m.count = 0
	if src == nil {
		m.source = nil
	} else {
		m.source = rand.New(src) // noscript: it keeps it
	}
	jitRandomSourced(m)
}

// initArrayExtras defines the array methods that take a relative index or are
// otherwise recent additions.
func (r *Runtime) initArrayExtras() {
	p := r.proto.array

	// at is generic like the rest: the length is the length property and the
	// element whatever reading it gives, so it works on an array-like, a
	// frozen array whose elements have left the dense storage, and a typed
	// array alike.
	r.defMethod(p, "at", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		i, err := rt.toInteger(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		// A negative index counts back from the end.
		if i < 0 {
			i += float64(a.n)
		}
		if i < 0 || i >= float64(a.n) {
			return Undefined, nil
		}
		return a.get(rt, int64(i))
	})

	r.defMethod(p, "fill", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		// The length comes from the property, not from the dense storage:
		// freezing an array moves its elements out of that storage, and a
		// frozen array is exactly where fill has to report that it cannot
		// write.
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		v := arg(args, 0)
		start, err := rt.relativeIndex64(arg(args, 1), a.n, 0)
		if err != nil {
			return Undefined, err
		}
		end, err := rt.relativeIndex64(arg(args, 2), a.n, a.n)
		if err != nil {
			return Undefined, err
		}
		if start, err = rt.fillArray(a.o, start, end, v); err != nil {
			return Undefined, err
		}
		for i := start; i < end && i < a.n; i++ {
			// Through the property protocol, so that a read-only element is
			// the TypeError it should be rather than a silent write.
			if err := a.set(rt, i, v); err != nil {
				return Undefined, err
			}
		}
		// The object, not the receiver: called on a primitive, what was filled
		// is the wrapper.
		return Obj(a.o), nil
	})

	r.defMethod(p, "flat", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		depth := 1.0
		if d := arg(args, 0); !d.IsUndefined() {
			if depth, err = rt.toInteger(d); err != nil {
				return Undefined, err
			}
		}
		out, err := rt.arraySpeciesCreate(this, 0)
		if err != nil {
			return Undefined, err
		}
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		rt.heap.PinRef(heap.Ref(a.o))
		rt.heap.PinRef(heap.Ref(out.o))
		// Any depth past what Go's stack is allowed is as deep; and an int
		// may be 32 bits.
		if err := rt.flatten(a, int(min(depth, math.MaxInt32)), out); err != nil {
			return Undefined, err
		}
		return out.value(), nil
	})
}

// flatten appends the elements of nested arrays up to the given depth.
//
// It reads through the view rather than the dense elements, so that it works on
// an array-like and sees an element a getter produces; a hole contributes
// nothing at any depth.
func (r *Runtime) flatten(a *arrayLike, depth int, out *arrayOut) error {
	if err := r.nest(); err != nil {
		return err
	}
	defer r.unnest()
	for i := int64(0); i < a.n; i++ {
		if err := r.tick(); err != nil {
			return err
		}
		v, present, err := a.at(r, i)
		if err != nil {
			return err
		}
		if !present {
			continue
		}
		if depth > 0 {
			isArr, err := r.isArray(v)
			if err != nil {
				return err
			}
			if isArr {
				inner, err := r.viewArrayLike(v)
				if err != nil {
					return err
				}
				sc := r.heap.OpenHandleScope()
				r.heap.PinValue(v.HeapValue())
				err = r.flatten(inner, depth-1, out)
				r.heap.CloseHandleScope(sc)
				if err != nil {
					return err
				}
				continue
			}
		}
		if err := out.push(r, v); err != nil {
			return err
		}
	}
	return nil
}

// sortIndexed collects an array-like's present elements and sorts them.
//
// The elements are taken out, sorted and put back rather than moved in place,
// because a comparator is arbitrary code: it may shorten the array, replace its
// elements or throw, and none of that may be allowed to corrupt what is being
// sorted or to reach outside it.
//
// Holes are left out entirely -- they are not values to compare, and they end
// up at the end because the caller puts nothing there -- while undefined sorts
// after everything, without the comparator being asked.
func (r *Runtime) sortIndexed(a *arrayLike, cmp Value) ([]Value, error) {
	items := make([]Value, 0, int(min(a.n, 1024)))
	for i := int64(0); i < a.n; i++ {
		v, present, err := a.at(r, i)
		if err != nil {
			return nil, err
		}
		if present {
			if v.IsHeapRef() {
				r.heap.PinValue(v.HeapValue())
			}
			items = append(items, v)
		}
	}
	if err := r.sortValues(items, cmp); err != nil {
		return nil, err
	}
	return items, nil
}

// sortValues sorts a list of values in place, by the comparator or, when it
// is undefined, by their string forms. The list must be one the comparator
// cannot reach.
func (r *Runtime) sortValues(items []Value, cmp Value) error {
	sc := r.openHeld()
	defer r.closeHeld(sc)
	r.holdValues(items)
	// A comparator of register code uses its own window. Only a call
	// through callDirect needs an argument list kept across comparisons.
	if cb := r.regCallbackOf(cmp, Undefined); cb != nil {
		defer cb.end()
		return (&sorter{keep: r, cb: cb}).run(items)
	}
	return (&sorter{keep: r, r: r, cmp: cmp}).run(items)
}

// plainArray is this when it is an array in dense storage -- not a proxy, not
// sparse, not an array subclass's -- and nil otherwise.
func (r *Runtime) plainArray(this Value) Object {
	if !this.IsObject() {
		return 0
	}
	h := r.head(this.object())
	if headClass(h) != ClassArray || headFlags(h)&objHasSparseElements != 0 {
		return 0
	}
	if s := r.headShape(h); s == nil || s.proto != r.proto.array {
		return 0
	}
	return this.object()
}

// noInheritedIndices reports whether an array's prototypes are the realm's
// own two, as they came, with no element or indexed property that an
// assignment to one of the array's indices would have to consult.
func (r *Runtime) noInheritedIndices(o Object) bool {
	h := r.head(r.proto.array)
	f := headFlags(h)
	if f&objElemsWatched != 0 {
		return true // nor has Object.prototype (elemsWatch)
	}
	// The two as they mostly are, each with an index of its keys, looked at
	// together: every push asks this.
	up := r.head(r.proto.object)
	uf := headFlags(up)
	if (f|uf)&(objHasSparseElements|objElemRecord) != 0 {
		return false
	}
	s, us := r.headShape(h), r.headShape(up)
	if s != nil && us != nil && s.index != nil && us.index != nil &&
		s.proto == r.proto.object && us.proto == 0 {
		return !s.index.indexKeys && !us.index.indexKeys &&
			(f&objHasExt == 0 || r.refs.ElemsLen(h) == 0) && (uf&objHasExt == 0 || r.refs.ElemsLen(up) == 0)
	}
	return r.noInheritedIndicesOf()
}

// noInheritedIndicesOf is noInheritedIndices of prototypes of any layout, one
// after the other.
//
//go:noinline
func (r *Runtime) noInheritedIndicesOf() bool {
	for p, up := r.proto.array, r.proto.object; ; p, up = up, 0 {
		h := r.head(p)
		if headFlags(h)&objElemsWatched != 0 {
			return true // nor has what is above it (elemsWatch)
		}
		s := r.headShape(h)
		f := headFlags(h)
		if f&objHasSparseElements != 0 {
			return false
		}
		if s != nil && s.index != nil {
			// unindexed, of an object with an index of its keys, as these
			// two are.
			if f&objElemRecord != 0 || f&objHasExt != 0 && r.refs.ElemsLen(h) != 0 || s.index.indexKeys {
				return false
			}
		} else if !r.unindexed(h, s) {
			return false
		}
		if s == nil || up == 0 {
			// The array's prototype's prototype is Object.prototype, and
			// that has none.
			return up == 0 && (s == nil || s.proto == 0)
		}
		if s.proto != up {
			return false
		}
	}
}

// searchElems is indexOf, lastIndexOf or includes of target in o, an array
// of the realm's in dense storage whose prototypes have no index of their
// own (plainArray, noInheritedIndices), from from on, or, back, from from
// down, within n, the length the search read at its start: the index found,
// or -1. Its elements are then all there is to o's indices, and reading one
// runs nothing, so the search compares them where they are, one loop of
// the target's kind, rather than asking HasProperty and Get of each through
// arrayLike's at. A hole, which no prototype fills, is absent: indexOf and
// lastIndexOf skip it, and includes (zero, SameValueZero's comparison) reads
// it as undefined -- as it does an index below n past the elements, which a
// conversion of the start removed: the caller's to answer. Each element
// looked at counts towards the next check for an interrupt, as at's do.
func (r *Runtime) searchElems(o Object, n, from int64, target Value, back, zero bool) (int64, error) {
	e := r.objElems(o)
	lo, hi := from, min(n, int64(len(e)))
	if back {
		lo, hi = 0, min(from+1, hi)
	}
	for lo < hi {
		k := min(hi-lo, r.walkTurn())
		var i int64
		if back {
			i = r.lastElem(e[hi-k:hi], target)
		} else {
			i = r.firstElem(e[lo:lo+k], target, zero)
		}
		if i >= 0 {
			if back {
				r.interruptCounter -= int(k - i)
				return hi - k + i, nil
			}
			r.interruptCounter -= int(i + 1)
			return lo + i, nil
		}
		if r.interruptCounter -= int(k); r.interruptCounter <= 0 {
			if err := r.checkInterruptWithin(); err != nil {
				return -1, err
			}
		}
		if back {
			hi -= k
		} else {
			lo += k
		}
	}
	return -1, nil
}

// firstElem is the index of the first of e that is target, as === compares
// or, zero, SameValueZero, a hole read as undefined; or -1. A number but 0 and
// NaN has one word, which nothing else has (firstSame).
func (r *Runtime) firstElem(e []Value, target Value, zero bool) int64 {
	switch {
	case target.IsNumber():
		x := target.Number()
		if x != x {
			if zero {
				for i := range e {
					if v := e[i]; v.IsNaN() {
						return int64(i)
					}
				}
			}
			return -1
		}
		if x != 0 {
			return firstSame(e, target)
		}
		for i := range e {
			if e[i].isZero() {
				return int64(i)
			}
		}
	case target.IsString():
		s := target.String()
		if s == 0 {
			break
		}
		units, bytes, _ := r.heap.StringMeta(heap.Ref(s))
		for i := range e {
			v := e[i]
			if v.sameBits(target) {
				return int64(i)
			}
			if !v.IsString() || v.String() == 0 {
				continue
			}
			// Mostly told by its length, with no call.
			if h := (*heap.StringHeader)(r.refs.Ptr(heap.Ref(v.String()))); h.Length == units && h.ByteLen == bytes && r.strFlatView(v.String()) == r.strFlatView(s) {
				return int64(i)
			}
		}
	case target.IsBigInt() && !target.isShortBig():
		for i := range e {
			if r.StrictEquals(e[i], target) {
				return int64(i)
			}
		}
	case zero && target.IsUndefined():
		for i := range e {
			if v := e[i]; v.sameBits(target) || isHole(v) {
				return int64(i)
			}
		}
	default:
		// undefined, null, a boolean, a symbol, a BigInt held in the value
		// or an object: the same value is the same bits.
		return firstSame(e, target)
	}
	return -1
}

// firstSame is the index of the first of e that is target's word, or -1. It
// compares four a turn, a search of an array being this loop and little else.
func firstSame(e []Value, target Value) int64 {
	i := 0
	for ; i <= len(e)-4; i += 4 {
		p := (*[4]Value)(e[i : i+4])
		if p[0] == target || p[1] == target || p[2] == target || p[3] == target {
			break
		}
	}
	for ; i < len(e); i++ {
		if e[i] == target {
			return int64(i)
		}
	}
	return -1
}

// lastElem is the index of the last of e that is target, as === compares,
// or -1: lastIndexOf's firstElem.
func (r *Runtime) lastElem(e []Value, target Value) int64 {
	switch {
	case target.IsNumber():
		x := target.Number()
		if x != x {
			return -1
		}
		if x != 0 {
			return lastSame(e, target)
		}
		for i := len(e) - 1; i >= 0; i-- {
			if e[i].isZero() {
				return int64(i)
			}
		}
	case target.IsString(), target.IsBigInt() && !target.isShortBig():
		for i := len(e) - 1; i >= 0; i-- {
			if r.StrictEquals(e[i], target) {
				return int64(i)
			}
		}
	default:
		return lastSame(e, target)
	}
	return -1
}

// lastSame is the index of the last of e that is target's word, or -1.
func lastSame(e []Value, target Value) int64 {
	for i := len(e) - 1; i >= 0; i-- {
		if e[i] == target {
			return int64(i)
		}
	}
	return -1
}

// fillArray writes v to o's elements from start up to end in place, where
// the property protocol would make them data properties and call nothing
// -- an array of the realm's, extensible, whose prototypes have no element
// a setter could be asked about (noInheritedIndices), as push's fast path
// -- and returns where it stopped, or an interrupt, for fill to write the
// rest through the protocol: past a dense array's elements, which a valueOf may have
// shortened, or anywhere in one that is not such an array. A hole becomes
// the element, as the protocol makes it: those of a new Array(5000), which
// AWFY's Sieve fills at each run. An array sparse only for its length -- a
// new Array(100000), past the holes a dense one holds -- whose table has no
// index, holds nothing past its elements: they are appended, and once they
// reach its length it is dense again.
func (r *Runtime) fillArray(o Object, start, end int64, v Value) (int64, error) {
	if r.objClass(o) != ClassArray || r.objProto(o) != r.proto.array || !r.noInheritedIndices(o) || r.objFlags(o)&objExtensible == 0 {
		return start, nil
	}
	sparse := r.objFlags(o)&objHasSparseElements != 0
	arrLen := r.objArrayLen(o)
	if sparse && (arrLen >= 1<<31 || !r.objNoIndexKeys(o)) {
		// An index past what an atom carries is a key noIndexKeys does
		// not look for.
		return start, nil
	}
	if n := int64(len(r.objElems(o))); sparse && start <= n && start < end {
		if err := r.elemsFit(max(n, min(end, int64(arrLen)))); err != nil {
			return start, err
		}
	}
	start, err := r.fillElems(o, start, min(end, int64(len(r.objElems(o)))), v)
	if err != nil || !sparse || start != int64(len(r.objElems(o))) {
		return start, err
	}
	if end = min(end, int64(arrLen)); start >= end {
		return start, nil
	}
	// Grown once, to what is filled: appended one at a time, a slice grows
	// and is copied a dozen times on its way to thousands of elements. As
	// many as the script's end says, which are reserved first.
	if !r.heap.Fits(uint64(end * valueSize)) {
		return start, r.stop(r.SpentError())
	}
	if err := r.reserveElems(end - start); err != nil {
		return start, err
	}
	r.objOwnElems(o)
	r.objEnsureElemsCap(o, int(end))
	if start, err = r.fillElems(o, start, end, v); err != nil {
		return start, err
	}
	if uint32(len(r.objElems(o))) >= r.objArrayLen(o) {
		r.objClearFlags(o, objHasSparseElements)
	}
	return start, nil
}

// walkTurn is how many elements a built-in's own walk takes until it next
// counts them: what is left until a check, whether or not the heap has a
// safepoint come sooner (fillCalls).
func (r *Runtime) walkTurn() int64 { return int64(max(r.interruptCounter, r.callsHeld, 1)) }

// fillElems writes v to the elements of o, an array, from start up to end,
// which are in its storage or are added to it, in the room it has, as they
// are written, and returns where it stopped.
func (r *Runtime) fillElems(o Object, start, end int64, v Value) (int64, error) {
	for start < end {
		r.objOwnElems(o)
		e := r.objElemsRoom(o)
		k := min(end-start, r.walkTurn())
		if start > int64(len(e)) || start+k > int64(cap(e)) {
			return start, nil
		}
		if start+k > int64(len(e)) {
			r.objSetElemsLen(o, int(start+k))
			e = r.objElems(o)
		}
		if v.IsHeapRef() {
			for i := int64(0); i < k; i++ {
				r.storeElem(o, uint32(start+i), v)
			}
		} else {
			fillValues(e[start:start+k], v)
		}
		start += k
		if r.interruptCounter -= int(k); r.interruptCounter <= 0 {
			if err := r.checkInterruptWithin(); err != nil {
				return start, err
			}
		}
	}
	return start, nil
}

// fillValues sets each of e to v. It is a function of its own so that the
// loop is compiled the same whatever is around its callers: within
// fillArray, a change elsewhere in the function had moved it to where its
// every turn ran padding, and Array.prototype.fill took 1.3 times as long.
//
//go:noinline
func fillValues(e []Value, v Value) {
	for i := range e {
		e[i] = v
	}
}

// compareForSort reports whether x sorts before y by the default
// comparison or a comparator called through callDirect.
func (r *Runtime) compareForSort(x, y, cmp Value, list **[2]Value) (bool, error) {
	// undefined sorts after everything, and the comparator is not consulted
	// about it -- which is what lets a comparator assume its arguments are
	// values it put there.
	switch {
	case x.IsUndefined():
		return false, nil
	case y.IsUndefined():
		return true, nil
	}
	if r.isCallable(cmp) {
		argv := *list
		if argv == nil {
			argv = new([2]Value)
			*list = argv
		}
		argv[0], argv[1] = x, y
		res, err := r.callDirect(cmp, Undefined, argv[:])
		if err != nil {
			return false, err
		}
		n, err := r.toNumber(res)
		if err != nil {
			return false, err
		}
		// A comparator returning NaN says nothing, which a stable sort turns
		// into "leave them as they are".
		return n < 0, nil
	}
	// The default comparison is by the string form, which is why [10, 9].sort()
	// gives [10, 9].
	sx, err := r.toString(x)
	if err != nil {
		return false, err
	}
	sy, err := r.toString(y)
	if err != nil {
		return false, err
	}
	return r.strCompare(sx, sy) < 0, nil
}

// createIndexed defines one element of a result the caller promised to produce,
// so a define the object refuses is an error rather than something to ignore.
func (r *Runtime) createIndexed(o Object, i int64, v Value) error {
	h := r.head(o)
	if headClass(h) == ClassArray && i == int64(r.heap.ObjElemsLen(heap.Ref(o))) && i < math.MaxUint32-1 && r.meter == nil &&
		headFlags(h)&(objExtensible|objArrayLengthWritable|objHasSparseElements|objElemsWatched) == objExtensible|objArrayLengthWritable {
		// An element defined at the end of an extensible array's dense
		// storage, whose length is writable, is appended, as the definition
		// would append it: Array.from's result, built from an iterable, is
		// made so, element after element.
		if r.heap.ObjAppendElem(heap.Ref(o), v.HeapValue()) {
			return nil
		}
		return r.appendResult(o, v)
	}
	if headClass(h) == ClassArray &&
		headFlags(h)&(objExtensible|objHasSparseElements|objSharedElems|objElemsWatched) == objExtensible {
		if elems := r.objElems(o); uint64(i) < uint64(len(elems)) && IsHole(elems[i]) {
			// One the array has only room for is written there, as the
			// definition of a property it does not have would write it:
			// Array.from's result of an array-like is made with its length.
			r.storeElem(o, uint32(i), v)
			return nil
		}
	}
	ok, err := r.defineProperty(o, r.indexKey(i), &propDesc{
		value: v, hasValue: true,
		writable: true, hasWritable: true,
		enumerable: true, hasEnumerable: true,
		configurable: true, hasConfigurable: true,
	})
	if err != nil {
		return err
	}
	if !ok {
		return r.throwTypeError("cannot create index %d of the result", i)
	}
	return nil
}

// maxShownName is the most of a bound function's name that a message or a
// stack trace shows.
const maxShownName = 1 << 10

// nativeFunctionName renders a built-in's name where Function.prototype.toString
// puts it, which has to be a property name the grammar accepts: an identifier,
// a computed [Symbol.x], or failing both -- RegExp's "$&" getter, say -- a
// computed string, after the get or set an accessor's name begins with. A
// bound function's name is left as it is.
func nativeFunctionName(name string) string {
	if strings.HasPrefix(name, "bound ") {
		return name
	}
	prefix := ""
	for _, p := range []string{"get ", "set "} {
		if strings.HasPrefix(name, p) {
			prefix, name = p, name[len(p):]
			break
		}
	}
	if name == "" || strings.HasPrefix(name, "[") || isIdentifierName(name) {
		return prefix + name
	}
	return prefix + "[" + strconv.Quote(name) + "]"
}

// isIdentifierName reports whether a name could be written as an identifier.
func isIdentifierName(name string) bool {
	for i, c := range name {
		switch {
		case c == '$' || c == '_' || ucd.IsIDStart(c):
		case i > 0 && (c == 0x200C || c == 0x200D || ucd.IsIDContinue(c)):
		default:
			return false
		}
	}
	return true
}

// joinStrings is Array.prototype.join of this, an array of the elements it
// holds alone, all of them flat ASCII strings, with sep, one too or undefined;
// or 0, having done nothing, for any other, and for one being joined (joinOnce).
func (r *Runtime) joinStrings(this, sep Value) String {
	if !this.IsObject() || r.meter != nil || slices.Contains(r.joining, this.object()) {
		return 0
	}
	h := r.head(this.object())
	if headClass(h) != ClassArray || headFlags(h)&objHasSparseElements != 0 {
		return 0
	}
	by := ","
	if sep.IsString() {
		if !r.strASCII(sep.String()) {
			return 0
		}
		by = r.strFlatView(sep.String())
	} else if !sep.IsUndefined() {
		return 0
	}
	elems := r.headElems(h)
	if len(elems) >= r.interruptCounter {
		return 0
	}
	s := r.joinASCII("", elems, by)
	if s != 0 {
		r.interruptCounter -= len(elems)
	}
	return s
}

// joinOnce begins a join, or a toLocaleString, of o, as V8's
// CycleProtectedArrayJoin and SpiderMonkey's cycle detector do: it reports
// false where one of o is under way already, and the join is then "", so
// that an array that holds itself writes "1," rather than recursing until
// the stack runs out. The standard has no such check, and would write an
// element whose toString joins the array once more as that join; every
// engine writes it as "" instead. A join that began is ended with joinDone.
func (r *Runtime) joinOnce(o Object) bool {
	for _, j := range r.joining {
		if j == o {
			return false
		}
	}
	r.joining = append(r.joining, o)
	return true
}

// joinDone ends the join joinOnce began last.
func (r *Runtime) joinDone() {
	r.joining = r.joining[:len(r.joining)-1]
}

// The single-argument functions differ only in which Go function they call.
// The transcendental ones are V8's, fdlibm's, which answer to the last bit
// as V8 does, where Go's differ there and further in places.
var unaryMathFuncs = map[string]func(float64) float64{
	"abs": math.Abs, "floor": math.Floor, "ceil": math.Ceil,
	"sqrt": math.Sqrt, "cbrt": fdlibm.Cbrt, "sin": fdlibm.Sin, "cos": fdlibm.Cos,
	"tan": fdlibm.Tan, "asin": fdlibm.Asin, "acos": fdlibm.Acos, "atan": fdlibm.Atan,
	"sinh": fdlibm.Sinh, "cosh": fdlibm.Cosh, "tanh": fdlibm.Tanh,
	"asinh": fdlibm.Asinh, "acosh": fdlibm.Acosh, "atanh": fdlibm.Atanh,
	"log": fdlibm.Log, "log2": fdlibm.Log2, "log10": fdlibm.Log10,
	"log1p": fdlibm.Log1p, "exp": fdlibm.Exp, "expm1": fdlibm.Expm1,
	"trunc": math.Trunc,
	// JavaScript rounds half away from zero for positive values but half
	// up overall, which is neither math.Round nor math.Floor.
	"round":  jsRound,
	"sign":   jsSign,
	"fround": func(f float64) float64 { return float64(float32(f)) },
	// The half-precision counterpart, which is how a script sees what a
	// Float16Array would store without allocating one.
	"f16round": func(f float64) float64 { return float16frombits(float16bits(f)) },
}

// unaryMathNames is unaryMathFuncs' names in order, and unaryMath their
// functions in the same order from index 1, which is what a function's
// unary field indexes. Both are made once and never changed, so the
// runtimes that share them do so safely.
var unaryMathNames = func() []string {
	names := make([]string, 0, len(unaryMathFuncs))
	for name := range unaryMathFuncs {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}()

var unaryMath = func() []func(float64) float64 {
	fns := []func(float64) float64{nil}
	for _, name := range unaryMathNames {
		fns = append(fns, unaryMathFuncs[name])
	}
	return append(fns, mathClz32Of)
}()

// mathClz32 is funcData.mathOp for Math.clz32, a function of one number the
// table holds past unaryMathNames' (unaryMath's last), as it is defined
// after them (initMathExtras), in its place among Math's properties.
var mathClz32 = uint8(len(unaryMathNames) + 1)

// unaryMathName is the name of the function of one number of mathOp op.
func unaryMathName(op uint8) string {
	if op == mathClz32 {
		return "clz32"
	}
	return unaryMathNames[op-1]
}

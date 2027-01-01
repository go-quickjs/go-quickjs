package vm

import (
	"bytes"
	"math"
	"math/bits"
	"strconv"
	"strings"
	"unicode/utf8"

	intl "github.com/go-quickjs/go-intl"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jsnum"
	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// The remainder of the standard library.
//
// These are split out from builtins.go only for size. Each is an ordinary
// method; the ones with behaviour worth explaining carry a comment where the
// surprise is.

func (r *Runtime) initExtraBuiltins() {
	r.initArrayExtras2()
	r.initObjectExtras()
	r.initStringExtras()
	r.initNumberExtras()
	r.initMathExtras()
	r.initURIFunctions()
	r.initPromiseExtras()
}

// ---------------------------------------------------------------------------
// Array
// ---------------------------------------------------------------------------

func (r *Runtime) initArrayExtras2() {
	p := r.proto.array

	r.defMethod(p, "splice", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if v, ok, err := rt.spliceDense(this, args); ok || err != nil {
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
		// With no second argument splice removes everything from start; with
		// one it removes that many. The difference is observable, so the
		// argument count is checked rather than the value.
		var removeCount int64
		var inserted []Value
		switch {
		case len(args) == 0:
			removeCount = 0
		case len(args) == 1:
			removeCount = a.n - start
		default:
			c, err := rt.toInteger(args[1])
			if err != nil {
				return Undefined, err
			}
			removeCount = clampCount64(c, a.n-start)
			inserted = args[2:]
		}
		if a.n+int64(len(inserted))-removeCount > maxArrayLength {
			return Undefined, rt.throwTypeError("the result would be too long")
		}

		out, err := rt.arraySpeciesCreate(this, removeCount)
		if err != nil {
			return Undefined, err
		}
		sc := rt.openHeld()
		rt.heap.PinRef(heap.Ref(out.o))
		v, err := rt.spliceInto(a, out, start, removeCount, inserted)
		rt.closeHeld(sc)
		return v, err
	})

	r.defMethod(p, "copyWithin", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		target, err := rt.relativeIndex64(arg(args, 0), a.n, 0)
		if err != nil {
			return Undefined, err
		}
		start, err := rt.relativeIndex64(arg(args, 1), a.n, 0)
		if err != nil {
			return Undefined, err
		}
		end, err := rt.relativeIndex64(arg(args, 2), a.n, a.n)
		if err != nil {
			return Undefined, err
		}
		count := end - start
		if n := a.n - target; n < count {
			count = n
		}
		if count <= 0 {
			return Obj(a.o), nil
		}
		// Copying backwards when the ranges overlap the other way is what stops
		// an element being overwritten before it has been read.
		step := int64(1)
		if start < target && target < start+count {
			start += count - 1
			target += count - 1
			step = -1
		}
		for ; count > 0; count-- {
			v, present, err := a.at(rt, start)
			if err != nil {
				return Undefined, err
			}
			if err := a.put(rt, target, v, present); err != nil {
				return Undefined, err
			}
			start += step
			target += step
		}
		// The object, not the receiver: called on a primitive, what was copied
		// within is the wrapper.
		return Obj(a.o), nil
	})

	r.defMethod(p, "reduceRight", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.reduceArray(this, args, true)
	})

	r.defIterationMethod(p, "flatMap", func(rt *Runtime, a *arrayLike, cb Value, thisArg Value) (Value, error) {
		out, err := rt.arraySpeciesCreate(Obj(a.o), 0)
		if err != nil {
			return Undefined, err
		}
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		rt.heap.PinRef(heap.Ref(out.o))
		vH := rt.heap.PinValue(heap.Value(Undefined))
		// The arguments are the same three every time, so the list they go in
		// is made once rather than per element: a callee may not keep it, any
		// more than it may keep the interpreter's own stack.
		var argv [3]Value
		for i := int64(0); i < a.n; i++ {
			el, present, err := a.at(rt, i)
			if err != nil {
				return Undefined, err
			}
			if !present {
				continue
			}
			argv[0], argv[1], argv[2] = el, Float(float64(i)), Obj(a.o)
			v, err := rt.callDirect(cb, thisArg, argv[:])
			if err != nil {
				return Undefined, err
			}
			vH.Set(rt.heap, heap.Value(v))
			// flatMap flattens exactly one level, never more.
			isArr, err := rt.isArray(v)
			if err != nil {
				return Undefined, err
			}
			if isArr {
				inner, err := rt.viewArrayLike(v)
				if err != nil {
					return Undefined, err
				}
				for j := int64(0); j < inner.n; j++ {
					iv, present, err := inner.at(rt, j)
					if err != nil {
						return Undefined, err
					}
					if present {
						if err := out.push(rt, iv); err != nil {
							return Undefined, err
						}
					}
				}
				continue
			}
			if err := out.push(rt, v); err != nil {
				return Undefined, err
			}
		}
		return out.value(), nil
	})

	// The iteration-protocol methods.
	// Array.prototype[Symbol.unscopables] lists the methods added after `with`
	// existed, so that `with (arr) { values }` still means whatever `values`
	// meant outside. It is what lets the language keep adding array methods
	// without breaking code that happens to use the same name.
	unscopables := r.newObj(0, ClassObject)
	for _, name := range []string{
		"at", "copyWithin", "entries", "fill", "find", "findIndex", "findLast",
		"findLastIndex", "flat", "flatMap", "includes", "keys", "toReversed",
		"toSorted", "toSpliced", "values",
	} {
		r.objSetOwnRaw(unscopables, r.atoms.intern(name), True, propDefault)
	}
	r.objSetOwnRaw(p, r.atoms.internSymbol(r.wellKnown.unscopables), Obj(unscopables), propConfigurable)

	// Array.prototype[Symbol.iterator] is not merely equivalent to values, it is
	// the same function object, which a script can check and which the
	// iteration fast paths rely on to decide that an array still iterates the
	// way they assume.
	values := r.defMethod(p, "values", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.newArrayIterator(this)
	})
	r.arrayValuesFn = values
	key := r.atoms.internSymbol(r.wellKnown.iterator)
	r.objSetOwnRaw(p, key, Obj(values), propWritable|propConfigurable)
	r.arrayIteratorSlot = r.objFindOwn(p, key)
	r.defMethod(p, "keys", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.newArrayIteratorKind(this, iterKeys)
	})
	r.defMethod(p, "entries", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.newArrayIteratorKind(this, iterEntries)
	})

	// toLocaleString asks each element how it would like to be written, which
	// is the only difference from join -- and the whole point, since what a
	// number or a date looks like is a per-element question.
	r.defMethod(p, "toLocaleString", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.arrayToLocaleString(this, args)
	})

	// The change-by-copy methods, which return a new array rather than
	// mutating the receiver.
	// The change-by-copy methods all read through the view and write a fresh
	// plain array -- deliberately plain, since the point of them is to leave
	// the receiver alone, and a species that did something else would defeat
	// that. Each writes every element of the length it was given, which it
	// reserves under a memory limit before writing them (reserveElems).
	r.defMethod(p, "toReversed", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		out, err := rt.arrayCreate(a.n)
		if err != nil {
			return Undefined, err
		}
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		rt.heap.PinRef(heap.Ref(a.o))
		rt.heap.PinRef(heap.Ref(out))
		if err := rt.reserveElems(a.n); err != nil {
			return Undefined, err
		}
		for i := int64(0); i < a.n; i++ {
			v, err := a.get(rt, a.n-1-i)
			if err != nil {
				return Undefined, err
			}
			if err := rt.appendResult(out, v); err != nil {
				return Undefined, err
			}
		}
		return Obj(out), nil
	})

	r.defMethod(p, "toSorted", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if cmp := arg(args, 0); !cmp.IsUndefined() && !rt.isCallable(cmp) {
			return Undefined, rt.throwTypeError("the comparator is not a function")
		}
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		out, err := rt.arrayCreate(a.n)
		if err != nil {
			return Undefined, err
		}
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		rt.heap.PinRef(heap.Ref(a.o))
		rt.heap.PinRef(heap.Ref(out))
		if err := rt.reserveElems(a.n); err != nil {
			return Undefined, err
		}
		for i := int64(0); i < a.n; i++ {
			v, err := a.get(rt, i)
			if err != nil {
				return Undefined, err
			}
			if err := rt.appendResult(out, v); err != nil {
				return Undefined, err
			}
		}
		// The copy is sorted as it is, not by calling its sort method: a
		// script that replaces Array.prototype.sort has not changed toSorted.
		// Holes were read as undefined, so there are none to keep.
		//
		// Values none of which is a reference are sorted where they are, in the array's
		// own storage: a sort writes only the list's own values, whatever the comparator
		// does and however it ends, and the collector asks nothing of a value that is no
		// reference. Where one is, what is sorted is a list of Go's, put back at once: in
		// the storage the values would change their places with nothing telling the
		// collector of it (StoreElemRange), which may have been through it by then.
		refs := false
		for _, v := range rt.objElems(out) {
			if v.IsHeapRef() {
				refs = true
				break
			}
		}
		if !refs {
			if err := rt.sortValues(rt.objElems(out), arg(args, 0)); err != nil { // elems: no script has out yet // store: no value of the list is a reference (refs)
				return Undefined, err
			}
			return Obj(out), nil
		}
		if err := rt.reserveElems(a.n); err != nil {
			return Undefined, err
		}
		// A short list is the runtime's, lent to one sort at a time: a comparator that
		// sorts a copy too finds none, and has one made.
		vals := append(rt.sortList[:0], rt.objElems(out)...)
		rt.sortList = nil
		if err := rt.sortValues(vals, arg(args, 0)); err != nil {
			return Undefined, err
		}
		copy(rt.objElems(out), vals)
		rt.heap.StoreElemRange(rt.heap.ObjElemsStore(heap.Ref(out)), 0, uint32(len(vals)))
		if cap(vals) <= 32 {
			clear(vals)
			rt.sortList = vals
		}
		return Obj(out), nil
	})

	r.defMethod(p, "toSpliced", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		start, err := rt.relativeIndex64(arg(args, 0), a.n, 0)
		if err != nil {
			return Undefined, err
		}
		var removeCount int64
		var inserted []Value
		switch {
		case len(args) == 0:
			removeCount = 0
		case len(args) == 1:
			removeCount = a.n - start
		default:
			c, err := rt.toInteger(args[1])
			if err != nil {
				return Undefined, err
			}
			removeCount = clampCount64(c, a.n-start)
			inserted = args[2:]
		}
		n := a.n + int64(len(inserted)) - removeCount
		if n > maxArrayLength {
			return Undefined, rt.throwTypeError("the result would be too long")
		}
		out, err := rt.arrayCreate(n)
		if err != nil {
			return Undefined, err
		}
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		rt.heap.PinRef(heap.Ref(a.o))
		rt.heap.PinRef(heap.Ref(out))
		if err := rt.reserveElems(n); err != nil {
			return Undefined, err
		}
		for i := int64(0); i < start; i++ {
			v, err := a.get(rt, i)
			if err != nil {
				return Undefined, err
			}
			if err := rt.appendResult(out, v); err != nil {
				return Undefined, err
			}
		}
		for _, v := range inserted {
			if err := rt.appendResult(out, v); err != nil {
				return Undefined, err
			}
		}
		for i := start + removeCount; i < a.n; i++ {
			v, err := a.get(rt, i)
			if err != nil {
				return Undefined, err
			}
			if err := rt.appendResult(out, v); err != nil {
				return Undefined, err
			}
		}
		return Obj(out), nil
	})

	r.defMethod(p, "with", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		a, err := rt.viewReceiver(this)
		if err != nil {
			return rt.onPrimitive(this, args, err)
		}
		i, err := rt.toInteger(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		if i < 0 {
			i += float64(a.n)
		}
		if !(i >= 0) || i >= float64(a.n) {
			return Undefined, rt.throwRangeError("invalid index")
		}
		out, err := rt.arrayCreate(a.n)
		if err != nil {
			return Undefined, err
		}
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		rt.heap.PinRef(heap.Ref(a.o))
		rt.heap.PinRef(heap.Ref(out))
		if err := rt.reserveElems(a.n); err != nil {
			return Undefined, err
		}
		for k := int64(0); k < a.n; k++ {
			if k == int64(i) {
				if err := rt.appendResult(out, arg(args, 1)); err != nil {
					return Undefined, err
				}
				continue
			}
			v, err := a.get(rt, k)
			if err != nil {
				return Undefined, err
			}
			if err := rt.appendResult(out, v); err != nil {
				return Undefined, err
			}
		}
		return Obj(out), nil
	})
}

// ---------------------------------------------------------------------------
// Object
// ---------------------------------------------------------------------------

func (r *Runtime) initObjectExtras() {
	ctorVal, err := r.getProp(r.global, r.atoms.intern("Object"), Obj(r.global))
	if err != nil || !ctorVal.IsObject() {
		return
	}
	ctor := ctorVal.Object()

	r.defMethod(ctor, "hasOwn", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		o, err := rt.toObject(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		var name propertyName
		if err := rt.toPropertyName(arg(args, 1), &name); err != nil {
			return Undefined, err
		}
		key, known := rt.keyFor(o, &name)
		if !known {
			return False, nil
		}
		// A proxy's getOwnPropertyDescriptor trap may throw, which is the
		// answer's to report.
		has, err := rt.hasOwnPropOf(o, key)
		if err != nil {
			return Undefined, err
		}
		return Bool(has), nil
	})

	r.defMethod(ctor, "getOwnPropertySymbols", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		o, err := rt.toObject(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		keys, err := rt.ownKeysOf(o, true)
		if err != nil {
			return Undefined, err
		}
		var out []Value
		for _, k := range keys {
			if sym := rt.atoms.symbol(k); sym != 0 {
				out = append(out, Sym(sym))
			}
		}
		return rt.arrayOf(out)
	})

	r.defMethod(ctor, "getOwnPropertyDescriptors", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		o, err := rt.toObject(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		keys, err := rt.ownKeysOf(o, true)
		if err != nil {
			return Undefined, err
		}
		out := rt.newObj(rt.proto.object, ClassObject)
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		rt.heap.PinRef(heap.Ref(o))
		rt.heap.PinRef(heap.Ref(out))
		rt.pinKeys(keys)
		for _, k := range keys {
			if err := rt.tick(); err != nil {
				return Undefined, err
			}
			d, err := rt.ownDescriptorOf(o, k)
			if err != nil {
				return Undefined, err
			}
			if d.IsUndefined() {
				continue
			}
			rt.objSetOwnRaw(out, k, d, propDefault)
		}
		return Obj(out), nil
	})

	r.defMethod(ctor, "seal", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v := arg(args, 0)
		if !v.IsObject() {
			return v, nil
		}
		return v, rt.setIntegrity(v.Object(), false)
	})

	r.defMethod(ctor, "isSealed", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v := arg(args, 0)
		if !v.IsObject() {
			return True, nil
		}
		ok, err := rt.testIntegrity(v.Object(), false)
		return Bool(ok), err
	})

	r.defMethod(ctor, "groupBy", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		cb := arg(args, 1)
		if !rt.isCallable(cb) {
			return Undefined, rt.throwTypeError("Object.groupBy requires a function")
		}
		// The result has a null prototype, so a group named "toString" does not
		// collide with an inherited method.
		out := rt.newObj(0, ClassObject)
		sc := rt.heap.OpenHandleScope()
		defer rt.heap.CloseHandleScope(sc)
		rt.heap.PinRef(heap.Ref(out))
		i := 0
		// One list for the callback's arguments, refilled per element.
		var argv [2]Value
		err := rt.iterate(arg(args, 0), func(v Value) error {
			argv[0], argv[1] = v, Int(i)
			keyVal, err := rt.callDirect(cb, Undefined, argv[:])
			i++
			if err != nil {
				return err
			}
			key, err := rt.toPropertyKey(keyVal)
			if err != nil {
				return err
			}
			// An index's group is in the object's record of them
			// (ordelems.go), any other in its table.
			gv, has := Undefined, false
			if key.IsIndex() {
				gv, has = rt.objGetElem(out, key.Index())
			}
			if !has {
				if group := rt.objGetOwn(out, key); group.ok() {
					gv, has = group.value(), true
				}
			}
			if !has {
				arr := rt.newArrayFrom([]Value{v})
				rt.objSetOwnRaw(out, key, Obj(arr), propDefault)
				return nil
			}
			if gv.IsObject() {
				g := gv.Object()
				return rt.appendResult(g, v)
			}
			return nil
		})
		if err != nil {
			return Undefined, err
		}
		return Obj(out), nil
	})

	// The legacy accessor helpers, which predate Object.defineProperty.
	p := r.proto.object
	r.defMethod(p, "__defineGetter__", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		o, err := rt.toObject(this)
		if err != nil {
			return Undefined, err
		}
		// The function is checked before the key is converted, so a key whose
		// toString counts its calls sees none.
		fn := arg(args, 1)
		if !rt.isCallable(fn) {
			return Undefined, rt.throwTypeError("__defineGetter__ requires a function")
		}
		key, err := rt.toPropertyKey(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		// Through the object's own define, so that a proxy sees it and a
		// refusal is reported rather than ignored.
		return Undefined, rt.defineAccessorOrThrow(o, key, fn, Undefined)
	})
	r.defMethod(p, "__defineSetter__", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		o, err := rt.toObject(this)
		if err != nil {
			return Undefined, err
		}
		// The function is checked before the key is converted, so a key whose
		// toString counts its calls sees none.
		fn := arg(args, 1)
		if !rt.isCallable(fn) {
			return Undefined, rt.throwTypeError("__defineSetter__ requires a function")
		}
		key, err := rt.toPropertyKey(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		return Undefined, rt.defineAccessorOrThrow(o, key, Undefined, fn)
	})
	r.defMethod(p, "__lookupGetter__", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.lookupAccessor(this, arg(args, 0), true)
	})
	r.defMethod(p, "__lookupSetter__", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.lookupAccessor(this, arg(args, 0), false)
	})

	// __proto__ as an accessor, which is how it is specified.
	getProto := r.newNativeFunc("get __proto__", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		o, err := rt.toObject(this)
		if err != nil {
			return Undefined, err
		}
		if p := rt.proxyOf(o); p != nil {
			return rt.proxyGetPrototypeOf(p)
		}
		return rt.protoValue(o), nil
	})
	setProto := r.newNativeFunc("set __proto__", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if this.IsNullish() {
			return Undefined, rt.throwTypeError("cannot set __proto__ of %s", rt.describe(this))
		}
		proto := arg(args, 0)
		// Anything that is not an object or null is simply ignored, which is
		// the one place assigning a prototype is not an error.
		if !proto.IsObject() && !proto.IsNull() {
			return Undefined, nil
		}
		if !this.IsObject() {
			return Undefined, nil
		}
		if p := rt.proxyOf(this.Object()); p != nil {
			ok, err := rt.proxySetPrototypeOf(p, proto)
			if err != nil {
				return Undefined, err
			}
			if !ok {
				return Undefined, rt.throwTypeError("cannot set the prototype of this object")
			}
			return Undefined, nil
		}
		// The chain is checked first: a cycle would make every property lookup
		// walk it forever.
		if !rt.setProtoOfChecked(this.Object(), proto) {
			return Undefined, rt.throwTypeError("cannot set the prototype of this object")
		}
		return Undefined, nil
	})
	r.defineAccessor(p, atomProto, getProto, setProto, propConfigurable)
}

// defineAccessorOrThrow defines one half of an accessor through the object's own
// machinery, which for a proxy is its trap.
func (r *Runtime) defineAccessorOrThrow(o Object, key Atom, getter, setter Value) error {
	d := &propDesc{
		enumerable: true, hasEnumerable: true,
		configurable: true, hasConfigurable: true,
	}
	if r.isCallable(getter) {
		d.getter, d.hasGet = getter.Object(), true
	}
	if r.isCallable(setter) {
		d.setter, d.hasSet = setter.Object(), true
	}
	ok, err := r.defineProperty(o, key, d)
	if err != nil {
		return err
	}
	if !ok {
		return r.throwTypeError("cannot redefine property %q", r.atoms.name(key))
	}
	return nil
}

// lookupAccessor walks the prototype chain for one half of an accessor, asking
// each object what it has rather than reading its table -- so a proxy along the
// way answers through its traps.
func (r *Runtime) lookupAccessor(this, key Value, wantGetter bool) (Value, error) {
	o, err := r.toObject(this)
	if err != nil {
		return Undefined, err
	}
	k, err := r.toPropertyKey(key)
	if err != nil {
		return Undefined, err
	}
	for cur := o; cur != 0; {
		d, err := r.ownPropDesc(cur, k)
		if err != nil {
			return Undefined, err
		}
		if d != nil {
			if !d.isAccessor() {
				return Undefined, nil
			}
			if wantGetter && d.getter != 0 {
				return Obj(d.getter), nil
			}
			if !wantGetter && d.setter != 0 {
				return Obj(d.setter), nil
			}
			return Undefined, nil
		}
		next, err := r.protoOf(cur)
		if err != nil {
			return Undefined, err
		}
		if !next.IsObject() {
			return Undefined, nil
		}
		cur = next.Object()
	}
	return Undefined, nil
}

// ---------------------------------------------------------------------------
// String
// ---------------------------------------------------------------------------

func (r *Runtime) initStringExtras() {
	p := r.proto.str

	thisStr := func(rt *Runtime, this Value) (String, error) {
		if this.IsNullish() {
			return 0, rt.throwTypeError("String.prototype method called on %s", this.Kind())
		}
		return rt.toString(this)
	}

	r.defMethod(p, "substr", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		start, err := rt.relativeIndex(arg(args, 0), rt.strLen(s), 0)
		if err != nil {
			return Undefined, err
		}
		// substr takes a length, not an end index, which is what distinguishes
		// it from the substring it is so easily confused with.
		length := rt.strLen(s) - start
		if lv := arg(args, 1); !lv.IsUndefined() {
			n, err := rt.toInteger(lv)
			if err != nil {
				return Undefined, err
			}
			// Clamped as a number first: an infinite length converts to no
			// int at all.
			length = int(math.Max(0, math.Min(n, float64(rt.strLen(s)-start))))
		}
		if length == 1 {
			return Str(rt.unitString(s, start)), nil
		}
		return Str(rt.kept(s, rt.strSubstring(s, start, start+length))), nil
	})

	// trimLeft and trimRight are the older names, kept as aliases.
	for _, pair := range [][2]string{{"trimLeft", "trimStart"}, {"trimRight", "trimEnd"}} {
		alias, target := pair[0], pair[1]
		if v, err := r.getProp(p, r.atoms.intern(target), Obj(p)); err == nil && r.isCallable(v) {
			r.objSetOwnRaw(p, r.atoms.intern(alias), v, propWritable|propConfigurable)
		}
	}

	setElemOp(r, r.objGetOwn(p, r.atoms.intern("substr")).value().Object(), elemStrSubstr)

	r.defMethod(p, "normalize", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		form := intl.NFC
		if f := arg(args, 0); !f.IsUndefined() {
			fs, err := rt.toString(f)
			if err != nil {
				return Undefined, err
			}
			var ok bool
			if form, ok = normalizationForms[rt.strFlatView(fs)]; !ok {
				return Undefined, rt.throwRangeError("invalid normalization form")
			}
		}
		n, err := rt.normalizer()
		if err != nil {
			return Undefined, err
		}
		if rt.normalizedTooLong(n, s, form) {
			return Undefined, rt.throwStringLength()
		}
		v, err := rt.builtString(normalizeString(n, rt.strFlatView(s), form))
		if err != nil {
			return v, err
		}
		return Str(rt.kept(s, v.String())), nil
	})

	r.defMethod(p, "localeCompare", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		o, err := rt.toString(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		// This is Intl.Collator by another name: it sorts the way the
		// language sorts, and takes the same locale and options.
		var rest []Value
		if len(args) > 1 {
			rest = args[1:]
		}
		c, err := rt.collatorFor("String.prototype.localeCompare", rest)
		if err != nil {
			return Undefined, err
		}
		return Int(c.compare(rt.strFlatView(s), rt.strFlatView(o))), nil
	})
	for name, op := range map[string]uint8{"normalize": elemStrNormalize, "localeCompare": elemStrLocaleCompare} {
		setElemOp(r, r.objGetOwn(p, r.atoms.intern(name)).value().Object(), op)
	}

	// The locale-sensitive pair, which differ from the others in the handful
	// of languages that have rules of their own about it.
	r.defMethod(p, "toLocaleUpperCase", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		language, err := rt.caseLanguage(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		n, err := rt.normalizer()
		if err != nil {
			return Undefined, err
		}
		return Str(rt.newString(localeUpper(rt.strFlatView(s), language, n))), nil
	})
	r.defMethod(p, "toLocaleLowerCase", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		language, err := rt.caseLanguage(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		n, err := rt.normalizer()
		if err != nil {
			return Undefined, err
		}
		return Str(rt.newString(localeLower(rt.strFlatView(s), language, n))), nil
	})
}

// ---------------------------------------------------------------------------
// Number
// ---------------------------------------------------------------------------

func (r *Runtime) initNumberExtras() {
	p := r.proto.number

	r.defMethod(p, "toExponential", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		n, err := rt.thisNumber(this)
		if err != nil {
			return Undefined, err
		}
		// The digit count is coerced before the value is looked at, so a
		// valueOf that throws is seen even for a NaN.
		digits, hasDigits := -1, false
		if d := arg(args, 0); !d.IsUndefined() {
			v, err := rt.toInteger(d)
			if err != nil {
				return Undefined, err
			}
			digits, hasDigits = int(v), true
		}
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return Str(rt.newString(jsnum.FormatFloat(n))), nil
		}
		if hasDigits && (digits < 0 || digits > 100) {
			return Undefined, rt.throwRangeError("toExponential() argument must be between 0 and 100")
		}
		if !hasDigits {
			// No count given: as few digits as round-trip, which is what the
			// shortest representation is. -0 is no less than 0, and has no
			// sign written.
			if n == 0 {
				n = 0
			}
			var buf [32]byte
			return Str(rt.asciiString(appendShortestExponential(buf[:0], n))), nil
		}
		// One digit, a point, a hundred more, and an exponent.
		var buf [128]byte
		return Str(rt.asciiString(appendExponential(buf[:0], n, digits))), nil
	})

	r.defMethod(p, "toPrecision", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		n, err := rt.thisNumber(this)
		if err != nil {
			return Undefined, err
		}
		d := arg(args, 0)
		if d.IsUndefined() {
			return Str(rt.newString(jsnum.FormatFloat(n))), nil
		}
		// The precision is coerced before the value is looked at, so a valueOf
		// that throws is seen even for a NaN.
		v, err := rt.toInteger(d)
		if err != nil {
			return Undefined, err
		}
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return Str(rt.newString(jsnum.FormatFloat(n))), nil
		}
		if v < 1 || v > 100 {
			return Undefined, rt.throwRangeError("toPrecision() argument must be between 1 and 100")
		}
		// A sign, 0., six zeros and a hundred digits, at the most.
		var buf [128]byte
		return Str(rt.asciiString(appendPrecision(buf[:0], n, int(v)))), nil
	})
	for name, op := range map[string]uint8{"toExponential": elemNumToExponential, "toPrecision": elemNumToPrecision} {
		setElemOp(r, r.objGetOwn(p, r.atoms.intern(name)).value().Object(), op)
	}

	// toLocaleString is Intl.NumberFormat under another name, which is what
	// ECMA-402 says it is.
	r.defMethod(p, "toLocaleString", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		n, err := rt.thisNumber(this)
		if err != nil {
			return Undefined, err
		}
		text, err := rt.formatNumberFor(args, n)
		if err != nil {
			return Undefined, err
		}
		return Str(rt.newString(text)), nil
	})
}

// exactDecimal returns the exact decimal digits of a finite number and the
// exponent of the first of them: x is 0.d1d2... shifted so that x = d1.d2... ×
// 10**exp.
//
// It is exact because a double's decimal expansion is finite -- around 750
// digits at worst -- and asking for more than that many leaves only zeros to
// trim. The exact digits are what the rounding rules are written against: a
// value a hair under a half must round down even though the shortest
// representation of it reads as a half.
func exactDecimal(x float64) (digits string, exp int) {
	s := strconv.FormatFloat(x, 'e', 1100, 64)
	i := strings.IndexByte(s, 'e')
	mant := strings.Replace(s[:i], ".", "", 1)
	e, err := strconv.Atoi(s[i+1:])
	if err != nil {
		return "0", 0
	}
	mant = strings.TrimRight(mant, "0")
	if mant == "" {
		return "0", 0
	}
	return mant, e
}

// roundSignificant rounds a digit string to n significant digits, taking the
// larger value on a tie -- which is what the specification asks for, and not
// what the round-to-even that formats a float would do.
//
// It reports whether the rounding carried past the leading digit, which moves
// the exponent: 999 to three digits is 100 one decade up.
func roundSignificant(digits string, n int) (string, bool) {
	if len(digits) <= n {
		return digits + strings.Repeat("0", n-len(digits)), false
	}
	keep := []byte(digits[:n])
	if digits[n] < '5' {
		return string(keep), false
	}
	for i := n - 1; i >= 0; i-- {
		if keep[i] != '9' {
			keep[i]++
			return string(keep), false
		}
		keep[i] = '0'
	}
	return "1" + string(keep[:n-1]), true
}

// significantDigits renders a number as n significant digits and the exponent
// of the first of them.
func significantDigits(x float64, n int) (digits string, exp int) {
	var buf [128]byte
	d, e := appendSignificant(buf[:0], x, n)
	return string(d), e
}

// appendSignificant is significantDigits appending the digits to dst, for a
// caller that writes them where the string will keep them. It returns dst
// with the digits, and the exponent.
func appendSignificant(dst []byte, x float64, n int) ([]byte, int) {
	if x == 0 {
		for range n {
			dst = append(dst, '0')
		}
		return dst, 0
	}
	if q, e, ok := significandHalfUp(x, n); ok {
		return strconv.AppendUint(dst, q, 10), e
	}
	// strconv rounds correctly too, except that it breaks a tie to even.
	// What it writes is d.ddde±xx: the point is taken out where it stands.
	at := len(dst)
	dst = strconv.AppendFloat(dst, x, 'e', n-1, 64)
	i := at + bytes.IndexByte(dst[at:], 'e')
	exp := 0
	for _, c := range dst[i+2:] {
		exp = exp*10 + int(c-'0')
	}
	if dst[i+1] == '-' {
		exp = -exp
	}
	if mayTie(x, n, exp) {
		d, e := significantDigitsExact(x, n)
		return append(dst[:at], d...), e
	}
	if n == 1 {
		return dst[:at+1], exp
	}
	copy(dst[at+1:], dst[at+2:i])
	return dst[:i-1], exp
}

// significandHalfUp is a positive finite x rounded to n significant digits,
// n at most 17, as the integer q of them and the exponent e of the first:
// x is about q*10**(e-n+1). It works in integers -- x is m*2**p exactly,
// and q is x*10**k rounded, k = n-1-e, the larger on a tie, which is
// what the specification asks for -- and reports false for an x whose
// scaling does not fit in them, which is then left to strconv: one far from
// 1, below about 10**-3 or above about 10**21.
func significandHalfUp(x float64, n int) (q uint64, e int, ok bool) {
	if n > 17 {
		return 0, 0, false
	}
	m, p := binaryParts(x)
	// floor(log10(x)), from floor(log2(x)): low by one at most, and put
	// right by the loop below.
	e = ((bits.Len64(m) - 1 + p) * 78913) >> 18
	lo10, hi10 := pow10Uint64[n-1], pow10Uint64[n]
	for range 3 {
		// t is x*10**k rounded down; up says the part dropped is a half or
		// more.
		var t uint64
		var up bool
		k := n - 1 - e
		switch {
		case k >= 0 && k <= maxFixedIntDigits && p >= 0:
			if bits.Len64(m)+p > 64 {
				return 0, 0, false
			}
			hi, lo := bits.Mul64(m<<p, pow10Uint64[k])
			if hi != 0 {
				return 0, 0, false
			}
			t = lo
		case k >= 0 && k <= maxFixedIntDigits:
			// m*10**k is below 2**117: shifted down s places, its bit s-1
			// is the half.
			s := uint(-p)
			hi, lo := bits.Mul64(m, pow10Uint64[k])
			switch {
			case s >= 118:
				t = 0
			case s > 64:
				t, up = hi>>(s-64), hi>>(s-65)&1 != 0
			case s == 64:
				t, up = hi, lo>>63 != 0
			case hi>>s != 0:
				// Past 64 bits, and so past n digits.
				t = math.MaxUint64
			default:
				t, up = lo>>s|hi<<(64-s), lo>>(s-1)&1 != 0
			}
		case k < 0 && -k <= maxFixedIntDigits && p >= 0:
			d := pow10Uint64[-k]
			if bits.Len64(m)+p > 128 {
				return 0, 0, false
			}
			var hi, lo uint64
			if p >= 64 {
				hi = m << (p - 64)
			} else {
				hi, lo = m>>(64-p), m<<p
			}
			if hi >= d {
				return 0, 0, false
			}
			var r uint64
			t, r = bits.Div64(hi, lo, d)
			up = r >= d/2
		case k < 0 && -k <= maxFixedIntDigits:
			s := uint(-p)
			if bits.Len64(pow10Uint64[-k])+int(s) > 63 {
				return 0, 0, false
			}
			d := pow10Uint64[-k] << s
			t = m / d
			up = m%d >= d/2
		default:
			return 0, 0, false
		}
		switch {
		case t < lo10:
			e--
		case t >= hi10:
			e++
		default:
			if up {
				t++
				if t == hi10 {
					t, e = lo10, e+1
				}
			}
			return t, e, true
		}
	}
	return 0, 0, false
}

// mayTie reports whether rounding a positive x to n significant digits could
// be a tie, which is the one case strconv's rounding to even and the larger
// value JavaScript takes differ on: an exact expansion of n+1 digits whose
// last is a 5. e is the exponent of the rounded result's first digit, which a
// carry may have put one above x's own.
func mayTie(x float64, n, e int) bool {
	m, p := binaryParts(x)
	if p < 0 {
		// m*2**p ends -p places after the point, ending in a 5, so it has
		// e+1-p digits from its first, or one fewer after a carry.
		return e+1-p == n+1 || e-p == n+1
	}
	if x >= 1<<63 {
		return true
	}
	// An integer: count its digits up to the last that is not a zero.
	v := m << p
	for v%10 == 0 {
		v /= 10
	}
	return v%10 == 5 && len(strconv.FormatUint(v, 10)) == n+1
}

// binaryParts splits a finite, non-zero x into an odd integer and a power of
// two: |x| = m * 2**p.
func binaryParts(x float64) (m uint64, p int) {
	b := math.Float64bits(x) &^ (1 << 63)
	e := int(b >> 52)
	m = b & (1<<52 - 1)
	if e == 0 {
		e = 1
	} else {
		m |= 1 << 52
	}
	if m == 0 {
		return 0, 0
	}
	tz := bits.TrailingZeros64(m)
	return m >> tz, e - 1075 + tz
}

// significantDigitsExact is significantDigits from all of a positive x's
// digits, which is where a tie is broken upward.
func significantDigitsExact(x float64, n int) (digits string, exp int) {
	d, e := exactDecimal(x)
	rounded, carried := roundSignificant(d, n)
	if carried {
		e++
	}
	return rounded, e
}

// appendExponential renders a number as one digit, f fractional digits and
// an exponent, appending to dst.
func appendExponential(dst []byte, n float64, f int) []byte {
	if n < 0 {
		// Negative zero has no sign here: the test is on the value, not on the
		// bit, so (-0).toExponential(0) is "0e+0".
		dst, n = append(dst, '-'), -n
	}
	at := len(dst)
	dst, e := appendSignificant(dst, n, f+1)
	if f > 0 {
		dst = insertPoint(dst, at+1)
	}
	return appendExponent(dst, e)
}

// appendPrecision renders a number with exactly p significant digits,
// appending to dst.
//
// Go's %g drops the trailing zeros of the mantissa, where JavaScript keeps
// them: (100).toPrecision(2) is "1.0e+2", not "1e+2". So the digits are taken
// from the exponential form and the decimal point is placed by hand.
func appendPrecision(dst []byte, n float64, p int) []byte {
	if n < 0 {
		dst, n = append(dst, '-'), -n
	}
	at := len(dst)
	dst, e := appendSignificant(dst, n, p)
	switch {
	case e < -6 || e >= p:
		// Too far from the decimal point to write out, so the exponent says
		// where it went.
		if p > 1 {
			dst = insertPoint(dst, at+1)
		}
		return appendExponent(dst, e)
	case e == p-1:
		return dst
	case e >= 0:
		return insertPoint(dst, at+e+1)
	default:
		// 0. and -(e+1) zeros go ahead of the digits.
		k := 2 - (e + 1)
		for range k {
			dst = append(dst, 0)
		}
		copy(dst[at+k:], dst[at:len(dst)-k])
		dst[at], dst[at+1] = '0', '.'
		for i := at + 2; i < at+k; i++ {
			dst[i] = '0'
		}
		return dst
	}
}

// insertPoint puts a decimal point at i of dst, moving what follows along.
func insertPoint(dst []byte, i int) []byte {
	dst = append(dst, 0)
	copy(dst[i+1:], dst[i:])
	dst[i] = '.'
	return dst
}

// appendExponent appends e as JavaScript writes an exponent: e, its sign
// always, and no zero padding.
func appendExponent(dst []byte, e int) []byte {
	dst = append(dst, 'e', '+')
	if e < 0 {
		dst[len(dst)-1], e = '-', -e
	}
	return strconv.AppendInt(dst, int64(e), 10)
}

// appendShortestExponential is toExponential with no digit count: as few
// digits as round-trip, which is what the shortest representation is, with
// Go's exponent rewritten as JavaScript writes one -- 1e+05 is 1e+5.
func appendShortestExponential(dst []byte, n float64) []byte {
	at := len(dst)
	dst = strconv.AppendFloat(dst, n, 'e', -1, 64)
	i := at + bytes.IndexByte(dst[at:], 'e')
	e := 0
	for _, c := range dst[i+2:] {
		e = e*10 + int(c-'0')
	}
	if dst[i+1] == '-' {
		e = -e
	}
	return appendExponent(dst[:i], e)
}

// ---------------------------------------------------------------------------
// Math
// ---------------------------------------------------------------------------

func (r *Runtime) initMathExtras() {
	mVal, err := r.getProp(r.global, r.atoms.intern("Math"), Obj(r.global))
	if err != nil || !mVal.IsObject() {
		return
	}
	m := mVal.Object()

	r.objFn(r.defMethod(m, "clz32", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		n, err := rt.toUint32(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		return Int(bits.LeadingZeros32(n)), nil
	})).mathOp = mathClz32

	r.objFn(r.defMethod(m, "imul", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		a, err := rt.toInt32(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		b, err := rt.toInt32(arg(args, 1))
		if err != nil {
			return Undefined, err
		}
		// The product wraps to 32 bits, which is the whole point of imul.
		return Int32(a * b), nil
	})).mathOp = mathImul
}

// ---------------------------------------------------------------------------
// URI handling
// ---------------------------------------------------------------------------

func (r *Runtime) initURIFunctions() {
	// The four URI functions differ only in which characters they leave alone.
	const (
		uriReserved  = ";/?:@&=+$,#"
		uriUnescaped = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.!~*'()"
	)

	encode := func(name, keep string) {
		r.defMethod(r.global, name, 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
			s, err := rt.toString(arg(args, 0))
			if err != nil {
				return Undefined, err
			}
			out, ok := encodeURIWith(rt.strFlatView(s), keep)
			if !ok {
				return Undefined, rt.throwError(errURI, "URI malformed")
			}
			return Str(rt.newString(out)), nil
		})
	}
	encode("encodeURI", uriUnescaped+uriReserved)
	encode("encodeURIComponent", uriUnescaped)

	decode := func(name, keep string) {
		r.defMethod(r.global, name, 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
			s, err := rt.toString(arg(args, 0))
			if err != nil {
				return Undefined, err
			}
			out, ok := decodeURIWith(rt.strFlatView(s), keep)
			if !ok {
				return Undefined, rt.throwError(errURI, "URI malformed")
			}
			return Str(rt.newString(out)), nil
		})
	}
	decode("decodeURI", uriReserved)
	decode("decodeURIComponent", "")

	r.defMethod(r.global, "queueMicrotask", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		fn := arg(args, 0)
		if !rt.isCallable(fn) {
			return Undefined, rt.throwTypeError("queueMicrotask requires a function")
		}
		j := rt.newJob()
		j.kind, j.realm, j.ctx, j.value = jobMicrotask, rt.Realm, rt.asyncCtx, fn
		return Undefined, nil
	})
}

// encodeURIWith percent-encodes every character outside keep.
//
// A lone surrogate has no UTF-8 encoding, so it is rejected, which is what
// makes encodeURIComponent("\uD800") throw.
func encodeURIWith(s, keep string) (string, bool) {
	var sb strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if strings.IndexByte(keep, c) >= 0 {
				sb.WriteByte(c)
			} else {
				writePercent(&sb, c)
			}
			i++
			continue
		}
		if _, isSurrogate := wtf8.DecodeSurrogateAt(s, i); isSurrogate {
			return "", false
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		for j := 0; j < size; j++ {
			writePercent(&sb, s[i+j])
		}
		i += size
	}
	return sb.String(), true
}

func writePercent(sb *strings.Builder, c byte) {
	const hex = "0123456789ABCDEF"
	sb.WriteByte('%')
	sb.WriteByte(hex[c>>4])
	sb.WriteByte(hex[c&0xF])
}

// decodeURIWith reverses the encoding, leaving the characters in keep encoded.
//
// Only what the escapes spell is decoded. Every other character is copied
// through untouched, whatever it is -- a lone surrogate in the input is not a
// malformed URI, it is a character decodeURI has nothing to say about, and only
// the bytes an escape sequence produces have to be well-formed UTF-8.
func decodeURIWith(s, keep string) (string, bool) {
	var buf []byte
	readEscape := func(i int) (byte, bool) {
		if i+2 >= len(s) || s[i] != '%' {
			return 0, false
		}
		v, err := strconv.ParseUint(s[i+1:i+3], 16, 8)
		if err != nil {
			return 0, false
		}
		return byte(v), true
	}
	for i := 0; i < len(s); {
		if s[i] != '%' {
			buf = append(buf, s[i])
			i++
			continue
		}
		b, ok := readEscape(i)
		if !ok {
			return "", false
		}
		i += 3
		if b < utf8.RuneSelf {
			// A reserved character stays in its encoded form for decodeURI,
			// which is what keeps a decoded URI still parseable.
			if strings.IndexByte(keep, b) >= 0 {
				buf = append(buf, '%', s[i-2], s[i-1])
				continue
			}
			buf = append(buf, b)
			continue
		}
		// A byte outside ASCII opens a sequence, whose length its top bits
		// give. The continuation bytes must be escapes too: a literal one
		// would be a character of its own rather than part of this.
		n := 0
		switch {
		case b&0xE0 == 0xC0:
			n = 2
		case b&0xF0 == 0xE0:
			n = 3
		case b&0xF8 == 0xF0:
			n = 4
		default:
			return "", false
		}
		seq := []byte{b}
		for j := 1; j < n; j++ {
			c, ok := readEscape(i)
			if !ok || c&0xC0 != 0x80 {
				return "", false
			}
			seq = append(seq, c)
			i += 3
		}
		// The sequence has to be the shortest form of a real code point, which
		// rules out an overlong encoding and a surrogate half: what the escapes
		// spell is a character, not a code unit.
		rn, size := utf8.DecodeRune(seq)
		if rn == utf8.RuneError && size <= 1 {
			return "", false
		}
		buf = utf8.AppendRune(buf, rn)
	}
	return string(buf), true
}

// ---------------------------------------------------------------------------
// Promise
// ---------------------------------------------------------------------------

func (r *Runtime) initPromiseExtras() {
	ctorVal, err := r.getProp(r.global, r.atoms.intern("Promise"), Obj(r.global))
	if err != nil || !ctorVal.IsObject() {
		return
	}
	ctor := ctorVal.Object()

	r.defMethod(ctor, "withResolvers", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		// The promise is built with the constructor the method was reached
		// through, so a subclass's withResolvers hands back one of its own.
		defer rt.closeHeld(rt.openHeld())
		cap, err := rt.newPromiseCapability(this)
		if err != nil {
			return Undefined, err
		}
		out := rt.newObj(rt.proto.object, ClassObject)
		rt.objSetOwnRaw(out, rt.atoms.intern("promise"), Obj(cap.promise), propDefault)
		rt.objSetOwnRaw(out, rt.atoms.intern("resolve"), cap.resolve, propDefault)
		rt.objSetOwnRaw(out, rt.atoms.intern("reject"), cap.reject, propDefault)
		return Obj(out), nil
	})
}

// spliceInto is splice of a from start on, which puts the removeCount elements it takes
// away into out and inserted in their place.
func (rt *Runtime) spliceInto(a *arrayLike, out *arrayOut, start, removeCount int64, inserted []Value) (Value, error) {
	for k := int64(0); k < removeCount; k++ {
		v, present, err := a.at(rt, start+k)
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
	if err := out.setLength(rt, removeCount); err != nil {
		return Undefined, err
	}

	// The tail moves by the difference between what went and what came,
	// left or right depending on the sign, so that the elements it passes
	// over are never overwritten before they are read.
	add := int64(len(inserted))
	switch {
	case add < removeCount:
		for k := start; k < a.n-removeCount; k++ {
			v, present, err := a.at(rt, k+removeCount)
			if err != nil {
				return Undefined, err
			}
			if err := a.put(rt, k+add, v, present); err != nil {
				return Undefined, err
			}
		}
		for k := a.n; k > a.n-removeCount+add; k-- {
			if err := a.remove(rt, k-1); err != nil {
				return Undefined, err
			}
		}
	case add > removeCount:
		for k := a.n - removeCount; k > start; k-- {
			v, present, err := a.at(rt, k+removeCount-1)
			if err != nil {
				return Undefined, err
			}
			if err := a.put(rt, k+add-1, v, present); err != nil {
				return Undefined, err
			}
		}
	}
	for i, v := range inserted {
		if err := a.set(rt, start+int64(i), v); err != nil {
			return Undefined, err
		}
	}
	if err := a.setLength(rt, a.n-removeCount+add); err != nil {
		return Undefined, err
	}
	return out.value(), nil
}

// arrayToLocaleString joins an array-like by asking each element for its own
// locale form.
//
// A hole or an element that is null or undefined contributes nothing, which is
// what makes the result of [1, , 2] two separators and two numbers.
func (r *Runtime) arrayToLocaleString(this Value, locale []Value) (Value, error) {
	a, err := r.viewReceiver(this)
	if err != nil {
		return r.onPrimitive(this, locale, err)
	}
	return r.arrayLikeToLocaleString(this, a.n, locale)
}

// arrayLikeToLocaleString is arrayToLocaleString over a length settled by the
// caller, which is what a typed array needs: its length is the view's own and
// not a property a script could have defined over it.
func (r *Runtime) arrayLikeToLocaleString(this Value, n int64, locale []Value) (Value, error) {
	o, err := r.toObject(this)
	if err != nil {
		return Undefined, err
	}
	a := &arrayLike{r: r, o: o, n: n}
	if !r.joinOnce(o) {
		return Str(r.newString("")), nil
	}
	defer r.joinDone()
	var sb strings.Builder
	for i := int64(0); i < a.n; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		v, err := a.get(r, i)
		if err != nil {
			return Undefined, err
		}
		if v.IsNullish() {
			continue
		}
		fn, err := r.getValueProp(v, r.atoms.intern("toLocaleString"))
		if err != nil {
			return Undefined, err
		}
		if !r.isCallable(fn) {
			return Undefined, r.throwTypeError("toLocaleString is not a function")
		}
		// The locales and the options are handed on, since each element is
		// asked to write itself the same way as the last. Both are passed
		// whether or not they were given, which a script can see.
		res, err := r.call(fn, v, []Value{arg(locale, 0), arg(locale, 1)})
		if err != nil {
			return Undefined, err
		}
		s, err := r.toString(res)
		if err != nil {
			return Undefined, err
		}
		sb.WriteString(r.strFlatView(s))
	}
	return Str(r.newString(sb.String())), nil
}

// spliceDense is splice where it is a move of a dense array's elements: an
// array of the realm's (plainArray), extensible and with its length
// writable, whose prototypes have no element a setter could be asked about
// (noInheritedIndices), whose species makes a plain array (plainSpecies),
// and whose start and count are numbers, which converting runs nothing.
// What it removes is the new array's elements, holes as they were, and the
// rest move over by as many as it inserts, in one copy: element by element
// through the property protocol, each of PDF.js's charstring splices, which
// replace one element with two or three, had cost a couple of
// microseconds. It reports false for any other, which the protocol makes.
// The elements it moves count towards the next check for an interrupt
// (countWalk), checked before it moves them.
func (r *Runtime) spliceDense(this Value, args []Value) (Value, bool, error) {
	o := r.plainArray(this)
	if o == 0 || len(args) < 2 || !args[0].IsNumber() || !args[1].IsNumber() ||
		r.objFlags(o)&(objExtensible|objArrayLengthWritable) != objExtensible|objArrayLengthWritable ||
		!r.noInheritedIndices(o) || !r.plainSpecies(o) {
		return Undefined, false, nil
	}
	r.objOwnElems(o)
	elems := r.objElemsRoom(o) // gcroot: the array has them, and converting a number runs nothing
	n := int64(len(elems))
	start, err := r.relativeIndex64(args[0], n, 0) // elems: converting a number runs nothing
	if err != nil {
		return Undefined, false, nil
	}
	c, err := r.toInteger(args[1]) // elems: converting a number runs nothing
	if err != nil {
		return Undefined, false, nil
	}
	remove := int64(clampFloatIndex(c, int(n-start)))
	inserted := args[2:]
	if n+int64(len(inserted))-remove > maxArrayLength {
		return Undefined, false, nil
	}
	// What it removes is copied, what it inserts written, and, where the
	// two differ in number, the rest moved.
	walk := remove + int64(len(inserted))
	if int64(len(inserted)) != remove {
		walk = n - start + int64(len(inserted))
	}
	if err := r.countWalk(walk); err != nil {
		return Undefined, true, err
	}
	out := r.newArrayFrom(elems[start : start+remove])
	newLen := int(n) - int(remove) + len(inserted)
	if newLen == 0 {
		r.objSetElemsLen(o, 0)
		return Obj(out), true, nil
	}
	var store heap.Ref
	if newLen > cap(elems) {
		if err := r.elemsFit(int64(newLen)); err != nil {
			return Undefined, true, err
		}
		sc := r.heap.OpenHandleScope()
		r.heap.PinRef(heap.Ref(out))
		var gerr error
		store, gerr = r.heap.ObjEnsureElemsCap(heap.Ref(o), uint32(newLen))
		r.heap.CloseHandleScope(sc)
		if gerr != nil {
			panic(gerr)
		}
		elems = r.objElemsRoom(o)
	} else {
		store = r.heap.ObjElemsStore(heap.Ref(o))
	}
	buf := elems[:max(int(n), newLen)]
	copy(buf[int(start)+len(inserted):newLen], buf[int(start)+int(remove):int(n)])
	copy(buf[int(start):int(start)+len(inserted)], inserted)
	r.objSetElemsLen(o, newLen)
	r.heap.StoreElemRange(store, uint32(start), uint32(newLen))
	return Obj(out), true, nil
}

// movableDense is this where shift and unshift may move its elements at
// once: an array of the realm's in dense storage (plainArray), extensible
// and with its length writable, whose prototypes have no element
// (noInheritedIndices). Each index below its length is then an element or
// a hole that nothing inherited fills, each element a writable data
// property, and moving the storage is what the protocol's Get, Set and
// DeletePropertyOrThrow of index after index would leave, holes moved as
// holes. Its elements are its own (ownElems) when it is not nil.
func (r *Runtime) movableDense(this Value) Object {
	o := r.plainArray(this)
	if o == 0 || r.objFlags(o)&(objExtensible|objArrayLengthWritable) != objExtensible|objArrayLengthWritable ||
		!r.noInheritedIndices(o) {
		return 0
	}
	r.objOwnElems(o)
	return o
}

// shiftDense is shift of a movableDense array with elements: the first,
// undefined where it is a hole, and the rest moved down by one in one
// copy. Walked index by index through the protocol, each shift of a long
// array had been a Set of every element after the first: JSHint's lexer,
// shifting its lines, spent two fifths of its time there. It reports false
// for any other array, which the protocol shifts. The elements it moves
// count towards the next check for an interrupt (countWalk), checked
// before it moves them.
func (r *Runtime) shiftDense(this Value) (Value, bool, error) {
	o := r.movableDense(this)
	if o == 0 || len(r.objElems(o)) == 0 {
		return Undefined, false, nil
	}
	elems := r.objElems(o)
	n := len(elems)
	if err := r.countWalk(int64(n - 1)); err != nil {
		return Undefined, true, err
	}
	first := elems[0]
	if isHole(first) {
		first = Undefined
	}
	copy(elems, elems[1:]) // store: of one element nothing is moved
	r.objSetElemsLen(o, n-1)
	if n > 1 {
		r.heap.StoreElemRange(r.heap.ObjElemsStore(heap.Ref(o)), 0, uint32(n-1))
	}
	return first, true, nil
}

// unshiftDense is unshift of a movableDense array: args put before its
// elements, which move up by as many in one copy. It reports false for
// any other array, which the protocol unshifts, and where the length
// would pass an array's largest, 2^32 - 1, which the protocol refuses
// after writing what it can. The elements it moves count towards the
// next check for an interrupt (countWalk), checked before it moves them.
func (r *Runtime) unshiftDense(this Value, args []Value) (Value, bool, error) {
	o := r.movableDense(this)
	if o == 0 {
		return Undefined, false, nil
	}
	elems := r.objElemsRoom(o)
	n := int64(len(elems)) + int64(len(args))
	if n > math.MaxUint32 {
		return Undefined, false, nil
	}
	if err := r.countWalk(n); err != nil {
		return Undefined, true, err
	}
	if len(args) == 0 {
		return Float(float64(len(elems))), true, nil
	}
	oldLen := len(elems)
	ins := len(args)
	newLen := int(n)
	var store heap.Ref
	if newLen > cap(elems) {
		if err := r.elemsFit(n); err != nil {
			return Undefined, true, err
		}
		var gerr error
		store, gerr = r.heap.ObjEnsureElemsCap(heap.Ref(o), uint32(newLen))
		if gerr != nil {
			panic(gerr)
		}
		elems = r.objElemsRoom(o)
	} else {
		store = r.heap.ObjElemsStore(heap.Ref(o))
	}
	buf := elems[:newLen]
	copy(buf[ins:newLen], buf[:oldLen])
	copy(buf[:ins], args)
	r.objSetElemsLen(o, newLen)
	r.heap.StoreElemRange(store, 0, uint32(newLen))
	return Float(float64(n)), true, nil
}

// sliceDense is slice where it is a copy of a dense array's elements: an
// array of the realm's (plainArray) whose prototypes have no element
// (noInheritedIndices) and whose species makes a plain array
// (plainSpecies), with a start and an end that are numbers or absent,
// which converting runs nothing. Each index of the range is then either an
// element or a hole that nothing inherited fills, which the result keeps
// as a hole, so the range is copied at once rather than asked HasProperty
// and Get of index by index and pushed one at a time. It reports false for
// any other, which the protocol makes. The elements it copies count towards
// the next check for an interrupt (countWalk), checked before it copies
// them.
func (r *Runtime) sliceDense(this Value, args []Value) (Value, bool, error) {
	o := r.plainArray(this)
	if o == 0 || !numberOrAbsent(args, 0) || !numberOrAbsent(args, 1) ||
		!r.noInheritedIndices(o) || !r.plainSpecies(o) {
		return Undefined, false, nil
	}
	elems := r.objElems(o) // gcroot: the array has them, and converting a number runs nothing
	n := int64(len(elems))
	start, err := r.relativeIndex64(arg(args, 0), n, 0) // elems: converting a number runs nothing
	if err != nil {
		return Undefined, false, nil
	}
	end, err := r.relativeIndex64(arg(args, 1), n, n) // elems: converting a number runs nothing
	if err != nil {
		return Undefined, false, nil
	}
	if end < start {
		end = start
	}
	if err := r.countWalk(end - start); err != nil {
		return Undefined, true, err
	}
	if r.objFlags(o)&objSharedElems != 0 && start == 0 && end == n {
		return Obj(r.arrayOverShared(o)), true, nil
	}
	return Obj(r.newArrayFrom(elems[start:end])), true, nil
}

// countWalk counts n elements that a dense array's fast path walks at once
// -- copies, moves -- towards the next check for an interrupt, as the
// protocol's walk counts each one it reads (arrayLike's at), and checks
// once they run the count out. Counted as one step, a script calling
// a.slice() of 100,000 elements in a loop ran a thousand of them, seconds,
// past a stop that only the counted checks notice, as they alone do in a
// build with the race detector.
func (r *Runtime) countWalk(n int64) error {
	if r.interruptCounter -= int(min(max(n, 0), interruptCheckInterval)); r.interruptCounter <= 0 {
		return r.checkInterruptWithin()
	}
	return nil
}

// numberOrAbsent reports whether args' i'th argument is a number or not
// there, which ToIntegerOrInfinity converts without running anything.
func numberOrAbsent(args []Value, i int) bool {
	return i >= len(args) || args[i].IsNumber() || args[i].IsUndefined()
}

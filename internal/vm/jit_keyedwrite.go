//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitKeyedWrite is o[k] = v where storing it runs nothing and throws nothing
// (ssa.GoKeyedWrite), made if store is set, or only asked: an array's or a
// typed array's element as native code's call of Go stores it
// (jitStoreElem), and an Array's that its dense storage does not hold, in
// its table (jitStoreSparse), asked as well; or an Array's property by a
// name (jitArrayName); or an ordinary object's
// property by a key that is a number, a string or a symbol -- converted with
// nothing called -- as setIndexed stores it: its own element or writable
// data property, or a new property of an object that may be extended, where
// nothing up its chain -- ordinary objects and arrays, no proxy among them
// -- has the key as an accessor or a property not to be written, or an
// element or a synthesized length to say anything about it. It reports false
// for any other, which it leaves as it was, and Go stores after an exit: a
// mapped arguments object's element among them, a store to its function's
// parameter, a captured variable, which the code that called, holding the
// variable's value, takes this for no store to.
// named says the key is a name the code knows, one of a site's few: stored
// as a named write stores it (jitStoreProp), and the megamorphic cache told
// of it, for the code to make it next time.
func (r *Runtime) jitKeyedWrite(o, k, v Value, store, named bool) bool {
	if !o.IsObject() {
		return false
	}
	obj := o.Object()
	h := r.head(obj)
	cls := headClass(h)
	if cls != ClassObject {
		if cls == ClassArray && k.IsNumber() {
			return store && r.jitStoreElem(obj, k.Number(), v) || r.jitStoreSparse(obj, k.Number(), v, store)
		}
		if key, ok := r.jitArrayName(obj, k); ok {
			return r.jitStoreProp(obj, key, v, store, true, -1, heap.RefNull)
		}
		return cls == ClassTypedArray && store && k.IsNumber() && r.jitStoreElem(obj, k.Number(), v)
	}
	if !k.IsNumber() && !k.IsString() && !k.IsSymbol() {
		return false
	}
	key, err := r.toPropertyKey(k)
	if err != nil {
		return false
	}
	slotIdx := int32(-1)
	var recRef heap.Ref
	if key.IsIndex() {
		f, i := headFlags(h), key.Index()
		if f&objElemsWatched != 0 {
			// An index of a prototype the no-elements protector watches,
			// which has none: the store would break it under the code that
			// called (jitStoreElem). The interpreter's, at the code's exit.
			return false
		}
		if f&objHasExt != 0 && i < r.refs.ElemsLen(h) && !isHole(Value(r.refs.Elem(h, i))) {
			if store {
				r.objOwnElems(obj)
				r.storeElem(obj, i, v)
			}
			return true
		}
		if f&objElemRecord != 0 {
			// A plain index of its record (ordelems.go), whose place is
			// found once: an index the record has not is added there
			// (jitStoreProp).
			slotIdx = r.recordSlotIn(obj, r.headShape(h))
			recRef = r.headVal(h, slotIdx).HeapValue().Ref()
			if store {
				if r.recSetRef(recRef, i, v) {
					return true
				}
			} else if r.recHas(obj, i) {
				return true
			}
		}
	}
	if !r.jitStoreProp(obj, key, v, store, !named, slotIdx, recRef) {
		return false
	}
	if named && store {
		// A property it had, in a table too large for native code to
		// search: an addition's entry stays (jitMegaFillAdd).
		r.jit.megaFill(obj, key)
	}
	return true
}

// jitArrayName is the name k, a string or a symbol, gives a property of o,
// an Array, that is one like an ordinary object's (jitStoreProp): any but
// length, which is no property of its table, and an index, however it is
// spelled, which is an element's.
func (r *Runtime) jitArrayName(o Object, k Value) (Atom, bool) {
	if r.objClass(o) != ClassArray || !k.IsString() && !k.IsSymbol() {
		return 0, false
	}
	key, err := r.toPropertyKey(k)
	if err != nil || key == atomLength {
		return 0, false
	}
	_, index := r.atoms.arrayIndex(key)
	return key, !index
}

// jitStoreProp is obj.key = v, obj an Array and key a name (jitArrayName),
// or an ordinary object (ClassObject) whose
// elements jitKeyedWrite has asked for an index key, where storing it runs
// nothing and throws nothing, made if store is set, or only asked, as
// jitKeyedWrite says: its own writable data property, or a new property of
// an object that may be extended, nothing up its chain saying anything of
// the key but a writable data property it shadows. A keyed store's addition
// makes the object a dictionary past the soft limit (shapeAdded), as
// setIndexed's does; a named one's, set_prop's, takes the shared
// transition. It reports false for any other, which it leaves as it was.
// slotIdx/recRef is the place of obj's record where the caller found it,
// -1/0 where it did not look: nothing before the addition changes obj's
// table, so the place is the record's still.
func (r *Runtime) jitStoreProp(obj Object, key Atom, v Value, store, keyed bool, slotIdx int32, recRef heap.Ref) bool {
	const plain = propAccessor | propPrivate | propDeleted | propUninit | propWritable
	h := r.head(obj)
	s, flags := r.headShape(h), headFlags(h)
	if (flags&(objElemsWatched|objGlobalBindings) != 0 || s != nil && s.side != nil && s.side.info != nil) && r.jitWriteBreaks(obj, key) {
		// A write of a prototype that breaks code -- an addition, which
		// invalidates the cells of the chains through it, or gives the
		// no-elements protector's prototypes an index -- which may be the
		// code that asks: made by Go's call with a frame, after which code
		// it broke leaves (jitRegGoCallOn), where native code would go on
		// in it after a call without one (jitGoCallPlain).
		return false
	}
	index := key.IsIndex()
	if !index || s.mayHaveIndex() {
		// An index is looked for in a table that may have one.
		if i := s.find(int(r.refs.PropsLen(h)), key); i >= 0 {
			if s.keys[i].flags&plain != propWritable {
				return false
			}
			if store {
				r.written(obj, i, v)
				r.storeProp(obj, i, v)
				if !keyed {
					r.jit.megaFill(obj, key)
				}
			}
			return true
		}
	}
	if flags&objExtensible == 0 {
		return false
	}
	for p := r.headProto(h, s); p != 0; {
		ph := r.head(p)
		ps, pcls := r.headShape(ph), headClass(ph)
		if pcls != ClassObject && pcls != ClassArray {
			return false
		}
		if index {
			if !r.unindexed(ph, ps) {
				return false
			}
		} else if pcls == ClassArray && key == atomLength {
			return false
		} else if i := ps.find(int(r.refs.PropsLen(ph)), key); i >= 0 {
			if ps.keys[i].flags&plain != propWritable {
				return false
			}
			// An inherited writable data property, which the new one
			// shadows.
			break
		}
		p = r.headProto(ph, ps)
	}
	if !store {
		return true
	}
	record := index && headClass(h) == ClassObject && flags&objHasExt == 0
	if recRef == heap.RefNull && (flags&objInlineProps == 0 || r.objValn(obj) == r.objValc(obj)) {
		// A record there is takes an index with no change of layout.
		edge := shapeEdge{key, propDefault}
		if record {
			edge = recordEdge
		}
		if (!record || flags&objElemRecord == 0) && r.jitAddApart(obj, edge) {
			// An addition that takes obj's values out of it at a layout code
			// relies on, which may be the code that asks: Go's call with a
			// frame makes it, as above.
			return false
		}
	}
	// What createOwnProp adds to an ordinary object: an element of the
	// dense storage it has, or a property, its keyed store past the soft
	// limit making it a dictionary (shapeAdded), as setIndexed's does --
	// appended, the object having been found not to have it.
	if record {
		// Its record's, which has none (jitKeyedWrite).
		if recRef == heap.RefNull && flags&objElemRecord != 0 {
			recRef, slotIdx = r.recordRefOf(obj)
		}
		r.recordAdd(obj, slotIdx, recRef, key.Index(), v)
		return true
	}
	if index {
		if n := len(r.objElems(obj)); n > 0 && uint(key.Index()) <= uint(n) && r.objSetElem(obj, key.Index(), v) {
			return true
		}
		if r.stopped != nil {
			// As in setIndexed's way: no property is made after the stop. No
			// script is known that brings an ordinary object's elements here.
			return false
		}
	}
	if t := r.shapes; t != nil && !index && keyed {
		was := t.keyed
		t.keyed = obj
		r.objAppendProp(obj, Property{key: key, flags: propDefault, value: v})
		t.keyed = was
		return true
	}
	r.objAppendProp(obj, Property{key: key, flags: propDefault, value: v})
	if !keyed {
		// Natively next time, by the megamorphic cache's entry.
		r.jitMegaFillAdd(obj, s, key)
	}
	return true
}

// jitGoAddProp is ssa.GoAddProp: a write's addition of its property along
// its transition to an object whose table native code found full. The code
// has checked what an addition to one with room asks, and nothing has run
// since: the object is of the transition's shape, which has not the key,
// is extensible, and its prototypes are those the write's cache found to
// let the key pass. So the property goes along the transition as a cached
// write of the interpreter's puts it (appendTransition): the object given
// room (outgrowProps), its values leaving the room its allocation carries
// for a table of their own where they were there, the root of its layout
// noting the room its objects come to need. The key is not looked for
// again, on it or up its chain, and the megamorphic cache is given no
// entry, which would not serve the next object of the shape: it has no
// room either.
//
// It refuses, changing nothing, an object that is no ordinary one, a key
// that is an index, which goes to an object's elements, a shape whose
// transition by the key is not to the next shape the code adds along,
// which the code takes the object to have after the write, and what would
// break code that the call, without a frame, may go back into: a change to
// an object code depends on (jitBreaksCode), or an object's values leaving
// it at a layout code relies on (jitApartBreaks), as jitAddApart answers.
func (r *Runtime) jitGoAddProp(ctx *abi.Context) bool {
	o := r.jitGoHeldObj(ctx, 0)
	if o == 0 || r.objClass(o) != ClassObject || r.objFlags(o)&objExtensible == 0 || o == r.global {
		return false
	}
	s, edge := r.objShape(o), shapeEdge{Atom(uint32(ctx.GoOp >> abi.GoOpIndexShift)), propDefault}
	if s == nil || s.unique || s.loose || edge.key.IsIndex() {
		return false
	}
	next := s.peek(edge)
	if next == nil || uintptr(unsafe.Pointer(next)) != uintptr(ctx.GoArgs[2].Num) || s.marks&shapeDropped != 0 || r.jitBreaksCode(o) || jitApartBreaks(next) {
		return false
	}
	if verifyShapes {
		r.verifyStoreCache(&propCache{shape: s, next: next}, o, edge.key)
		if r.objFindOwn(o, edge.key) >= 0 {
			panic("native code adds " + r.atoms.name(edge.key) + " to an object that has it")
		}
	}
	r.appendTransition(o, jitGoArg(ctx, 1), next)
	return true
}

// jitKeyFill is ssa.GoKeyFill: a keyed store's test of its key, the string
// in ctx's first operand, which keyAtoms has no entry for or one of none,
// converted as a property read converts it (toPropertyName), which looks
// its atom up, making none, and remembers the answer; then whether it
// names the atom of the second operand -- with the call's index
// ssa.KeyIsAny, any atom but an index's -- 1 or 0 in the first's number
// word. The entry an eviction took is so filled and gone on from, and
// what the store does is what the key names, wherever the table's sets
// fall.
func (r *Runtime) jitKeyFill(ctx *abi.Context) bool {
	is := false
	if s := jitGoStrArg(ctx, 0); s != 0 {
		var p propertyName
		if err := r.toPropertyName(Str(s), &p); err == nil && p.hasAtom {
			if ctx.GoOp>>abi.GoOpIndexShift&ssa.KeyIsAny != 0 {
				is = !p.atom.IsIndex()
			} else {
				is = p.atom == Atom(uint32(ctx.GoArgs[1].Num))
			}
		}
	}
	ctx.GoArgs[0].Num = 0
	if is {
		ctx.GoArgs[0].Num = 1
	}
	return true
}

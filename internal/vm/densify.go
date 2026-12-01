package vm

import (
	"math"
	"slices"
)

// A sparse array filled in.
//
//	a = []
//	for (i = 4095; i >= 0; i--) a[i] = i
//
//	b = new Array(100000)
//	for (i = 0; i < b.length; i++) b[i] = i
//
// a[4095] is too far past a's length for the holes to be written in
// (setElem's run of 1024), so it went to the property table, the array
// sparse (noteArrayIndex), and so did the indices after it. b's length was
// too long for its holes (setArrayLength). A sparse array's elements are
// slow: every read of an index in the table is a search of it, 80 ns where
// an element is 4, and every write to a sparse array takes the slow path,
// 120 ns where a dense array's is 40. So a sparse array is made dense
// again -- its table's indices moved into dense storage, the rest of its
// length holes (objHasSparseElements cleared) -- by a V8-like memory rule,
// of ShouldConvertToFastElements' kind, asked as an element is added, with
// our sizes, so a threshold of our own, not V8's: once dense storage of its
// length took no more than twice what it holds. An element of dense storage is
// 16 bytes; one in the table 40: its key and attributes 8, its value 16,
// and the two slots of 8 the table's index keeps a key at (slotTable,
// sized to twice its keys). So a sparse array of n elements in dense
// storage and k in the table is made dense once its length is at most
// 2n + 5k: a filled from its end down at its 821st store, where it had
// been at its 3,073rd, once dense storage reached the indices the table
// held, the store at 1,023 its first there; b by its 50,000th, as before.
// V8, whose dictionary's entry is three words at one and a half to three
// times its elements' count, against one word an element, makes a dense
// at its 342nd. The idea is from a port of QuickJS that measured Octane's
// Crypto by it (github.com/bellard/quickjs/issues/602), whose arrays here
// never go sparse: a write past the end writes a run of up to 1024 holes
// in.
//
// It is asked as an element is added to a sparse array: in dense storage,
// as it grows by an element or a run of holes (setElem), and too far past
// it for one, where the element would go to the table (densifyAdd: an
// assignment, a definition, native code's store by Go), which it then
// goes to only if the array is not made dense with it. The array must have only plain
// elements in its table -- data, writable, enumerable and configurable --
// as V8's dictionary must not require slow elements: one whose table holds
// an index of other attributes stays sparse, and so does one that is a
// prototype, or whose layout has a side: its layout is what caches and its
// objects know it by. One that may not be made dense now is looked at
// again once its measure, 2n + 5k, has doubled (densifyAt), so that growing
// it element by element looks at its table a logarithmic number of times.
//
// Its functions are generic, instantiated with struct{} alone: Go lays a
// generic function's instantiations out after every function and closure
// of the package (docs/optimizing.md, "The layout lock"). setElem asks
// densify as before, within the padding that rounds it to 32 bytes; the
// table's additions are asked at their callers, which would have grown
// setElem past it, and moved the code after it.

// densify makes o, an object whose dense storage setElem has just grown
// past a run of holes or while it was sparse, dense again, where it is a
// sparse array that may be (see above).
//
//go:noinline
func densify[_ any](o *Object) { densifyTo[struct{}](o, 0) }

// densifyAdd makes o, an object that is to have element i added too far
// past its dense storage for a run of holes (setElem), dense again with
// it, where it is a sparse array that may be, and stores v there. It
// reports whether it did; where not, the element goes to the table.
//
//go:noinline
func densifyAdd[_ any](o *Object, i uint32, v Value) bool {
	if !densifyTo[struct{}](o, uint64(i)+1) {
		return false
	}
	o.extOf().elems[i] = v
	return true
}

// densifyTo is densify of a length of at least least: dense storage as
// long as the array's length, or least if longer. It reports whether it
// made the array dense.
func densifyTo[_ any](o *Object, least uint64) bool {
	if o.flags&(objHasSparseElements|objExtensible|objArrayLengthWritable|objProtoMet|objSharedElems|objInlineProps) !=
		objHasSparseElements|objExtensible|objArrayLengthWritable || o.class != ClassArray || o.shape == nil || o.shape.side != nil {
		return false
	}
	ext := o.arrayExt()
	// A sparse array's length is its recorded one or its dense storage's,
	// whichever is longer (arrayLength), or least, the element's to be
	// added.
	n := uint64(len(ext.elems))
	length := max(uint64(ext.arrayLen), n, least)
	// The table's keys counted as indices, its other keys among them, until
	// they are told apart.
	measure := 2*n + 5*uint64(o.valn)
	if measure < uint64(ext.densifyAt) || measure < length {
		return false
	}
	keys, vals := o.keys(), o.vals()
	moved, kept := uint64(0), false
	for _, k := range keys {
		switch {
		case k.flags&propDeleted != 0 || !k.key.IsIndex():
		case k.flags == propDefault && uint64(k.key.Index()) < length:
			moved++
		default:
			kept = true
		}
	}
	if kept || 2*n+5*moved < length || length >= atomIndexTag || length > math.MaxInt {
		// Not now: looked at again once its measure has doubled.
		ext.densifyAt = uint32(min(2*measure, math.MaxUint32))
		return false
	}
	e := slices.Grow(ext.elems, int(length-n))[:length]
	for i := n; i < length; i++ {
		e[i] = elemHole
	}
	if moved > 0 {
		rest := make([]Property, 0, len(keys)-int(moved))
		for i, k := range keys {
			switch {
			case k.flags&propDeleted != 0:
			case k.key.IsIndex():
				e[k.key.Index()] = vals[i]
			default:
				rest = append(rest, Property{key: k.key, flags: k.flags, value: vals[i]})
			}
		}
		proto := o.shape.proto
		clear(vals)
		o.setVals(make([]Value, 0, len(rest)))
		o.shape = rootFor(ClassArray, proto)
		for _, p := range rest {
			o.appendProp(p)
		}
	}
	ext.elems, ext.densifyAt = e, 0
	o.flags &^= objHasSparseElements
	if verifyShapes {
		checkShape(o)
	}
	return true
}

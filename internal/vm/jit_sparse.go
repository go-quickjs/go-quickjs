//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

// jitSparseStoreAt reports whether a store to o at k is one native code
// leaves to Go for want of dense storage -- o an Array whose elements are
// sparse, or k so far past its end that the element is to be a property
// (setElem's run of holes) -- which Go stores from native code
// (jitStoreSparse).
func (r *Runtime) jitSparseStoreAt(o Object, k Value) bool {
	if r.objClass(o) != ClassArray || !k.IsNumber() {
		return false
	}
	return r.objFlags(o)&objHasSparseElements != 0 || k.Number() > float64(len(r.objElems(o)))+maxHoleRun
}

// jitStoreSparse is o[n] = v, o an Array, where storing it runs nothing
// and throws nothing, made if store is set, or only asked: an element of
// its dense storage; an index its property table holds as a plain data
// property, written over; or a new index, of an array that may grow and
// whose length may change, nothing up its chain -- ordinary objects and
// arrays with no elements and no index of their own -- to take the store,
// added as createOwnProp adds it: to the dense storage where setElem
// takes it, else to the table, the array sparse past its old length
// (noteArrayIndex). An index past those an atom carries, a mapped
// arguments object's, any other, it reports false for, leaving o as it
// was. Native code leaves a store to Go there (jitStoreElem refuses a
// sparse array), and a site that met one stores by Go from then on
// (jitRegElemSeen's keyedWrites), as V8's keyed store of a dictionary's
// elements calls its stub: an array filled from its end down stored each
// of its first 3,072 elements so at an exit.
func (r *Runtime) jitStoreSparse(o Object, n float64, v Value, store bool) bool {
	i := uint32(n)
	// A watched prototype (objElemsWatched) is refused, as jitStoreElem
	// refuses it: the store would break the no-elements protector under
	// the code that called.
	h := r.head(o)
	s := r.headShape(h)
	flags := headFlags(h)
	if float64(i) != n || i >= atomIndexTag || headClass(h) != ClassArray || flags&(objMappedArguments|objElemsWatched) != 0 || s == nil {
		return false
	}
	el := r.headElems(h)
	if uint(i) < uint(len(el)) && !isHole(el[i]) {
		if store {
			r.objOwnElems(o)
			r.storeElem(o, i, v)
		}
		return true
	}
	const plain = propAccessor | propPrivate | propDeleted | propUninit | propWritable
	key := indexAtomOf(i)
	if x := s.find(int(r.refs.PropsLen(h)), key); x >= 0 {
		if s.keys[x].flags&plain != propWritable {
			return false
		}
		if store {
			r.written(o, x, v)
			r.storeProp(o, x, v)
		}
		return true
	}
	const want = objExtensible | objArrayLengthWritable
	if flags&want != want || !r.noneIndexed(r.headProto(h, s)) {
		return false
	}
	if store && !r.objSetElem(o, i, v) {
		if r.stopped != nil {
			return false
		}
		if r.densifyAdd(o, i, v) {
			return true
		}
		r.objNoteArrayIndex(o, i)
		r.objSetOwnRaw(o, key, v, propDefault)
	}
	return true
}

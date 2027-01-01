package vm

import "math"

// DataView accessors are leaves of their own (leafOps). A separate
// leafChecks check would have to find the same bytes as the access
// itself. Give each type its own pair so the interpreter and the JIT
// can do both together. The built-in handles anything that can throw,
// call script or touch shared memory.
// Keep the accessors and their method values at the two generic
// anchors of the layout lock.
type dataViewLeaf[_ any] struct{ dataViewType }

// initDataViewLeaves gives each of dataViewTypes its two leaves, the getter's
// and then the setter's, from elemViewFirst in the types' order.
func initDataViewLeaves() {
	for i := range dataViewTypes {
		l := &dataViewLeaf[struct{}]{dataViewTypes[i]}
		op := elemViewFirst + 2*uint8(i)
		leafOps[op], leafOps[op+1] = l.get, l.put
	}
}

// dataViewLeaves defines the accessors on proto, a realm's
// DataView.prototype, each declared its leaf, and then the toStringTag.
func dataViewLeaves[_ any](r *Runtime, proto Object) {
	for i, spec := range dataViewTypes {
		// The declared length stops at the first optional parameter, so every
		// getter reports one and every setter two however many bytes it moves
		// and whether or not it takes an endianness flag.
		op := elemViewFirst + 2*uint8(i)
		setElemOp(r, r.defMethod(proto, "get"+spec.name, 1, r.dataViewGetter(spec)), op)
		setElemOp(r, r.defMethod(proto, "set"+spec.name, 2, r.dataViewSetter(spec)), op+1)
	}

	r.defToStringTag(proto, "DataView")
}

// dataViewBytes is the buffer of this's view and the offset in it of the
// size bytes at args' index, where this is a DataView whose buffer, not
// shared memory, is there under it, and the index, undefined or a number,
// is one of the view's with size bytes from it in the view, as the
// accessor's ToIndex and bounds checks would find it -- false for
// anything else.
func dataViewBytes[_ any](r *Runtime, this Value, args []Value, size int) (*arrayBufferData, int, bool) {
	if !this.IsObject() {
		return nil, 0, false
	}
	h := r.head(this.Object())
	if headClass(h) != ClassDataView {
		return nil, 0, false
	}
	d, ok := r.refs.Payload(h).(*dataViewData)
	if !ok || d.buffer == 0 {
		return nil, 0, false
	}
	b, ok := r.refs.Payload(r.head(d.buffer)).(*arrayBufferData)
	if !ok || b.detached || b.block != nil {
		return nil, 0, false
	}
	i := 0.0
	if len(args) > 0 {
		switch a := args[0]; {
		case a.IsNumber():
			// ToIntegerOrInfinity: NaN is 0, and -0 and what truncates to
			// it are 0 too, which the comparisons below take as 0.
			if i = math.Trunc(a.Number()); i != i {
				i = 0
			}
		case !a.IsUndefined():
			return nil, 0, false
		}
	}
	n := len(b.bytes)
	length := d.byteLength
	if d.tracking {
		length = n - d.byteOffset
	}
	if d.byteOffset > n || length < 0 || d.byteOffset+length > n || !(i >= 0) || i+float64(size) > float64(length) {
		return nil, 0, false
	}
	return b, d.byteOffset + int(i), true
}

// get is the getter's leaf (leafFunc): it answers where the bytes are there
// to read and nothing the read converts runs script.
func (spec *dataViewLeaf[_]) get(r *Runtime, this Value, args []Value, _ bool) (Value, bool) {
	if r.meter != nil {
		return Undefined, false
	}
	b, off, ok := dataViewBytes[struct{}](r, this, args, spec.size)
	if !ok {
		return Undefined, false
	}
	little := spec.argc == 2 && len(args) > 1 && (args[1] == True || r.Truthy(args[1]))
	return r.decodeView(b.bytes[off:off+spec.size], spec.kind, little), true
}

// put is the setter's leaf (leafFunc): it stores a number, or a BigInt for a
// BigInt's type, which its conversion takes as it is.
func (spec *dataViewLeaf[_]) put(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
	// A pure body may be tried again with a frame. Refuse before
	// writing if it could have to repeat the store.
	if !mayStore || r.meter != nil || len(args) < 2 {
		return Undefined, false
	}
	big := spec.kind == elemBigInt64 || spec.kind == elemBigUint64
	if big && !args[1].IsBigInt() || !big && !args[1].IsNumber() {
		return Undefined, false
	}
	b, off, ok := dataViewBytes[struct{}](r, this, args, spec.size)
	if !ok || b.immutable {
		return Undefined, false
	}
	little := spec.argc == 2 && len(args) > 2 && (args[2] == True || r.Truthy(args[2]))
	var bv Value
	if big {
		bv = args[1]
	}
	r.encodeView(b.bytes[off:off+spec.size], spec.kind, little, args[1].Number(), bv)
	return Undefined, true
}

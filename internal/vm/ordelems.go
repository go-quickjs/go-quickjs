package vm

import (
	"cmp"
	"math/bits"
	"slices"
	"strconv"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// An ordinary object's plain index keys, stored under atomElemsSlot as either
// a KindRecordWord (indices < 63) or a KindExotic carrying an *ordElems extern.

const maxRecordGap = 1024
const recordDenseFactor = 6
const recordFirstRoom = 16

type ordElems struct {
	owner heap.Ref
	dense []Value
	dict  map[uint32]Value
	n     int32
	top   uint32
	ver   uint32
	room  int32
	wrote *writtenAt // the indices, or nil for any
}

// noteAt is that i was given a reference.
func (e *ordElems) noteAt(i uint32) {
	if e.wrote != nil {
		e.wrote.note(i, int(e.n))
	}
}

// TracePayload traces all values stored inside an ordElems record.
func (e *ordElems) TracePayload(v *heap.Visitor) {
	if e == nil {
		return
	}
	if e.wrote == nil && e.n >= writtenLeast && v.Sweeps() {
		e.wrote = new(writtenAt)
	}
	if e.wrote != nil {
		if at, some := e.wrote.from(v, int(e.n)); some {
			for _, i := range at {
				if val, ok := e.get(i); ok {
					v.VisitValue(val.HeapValue())
				}
			}
			return
		}
	}
	for _, val := range e.dense {
		if !isHole(val) {
			v.VisitValue(val.HeapValue())
		}
	}
	for _, val := range e.dict {
		v.VisitValue(val.HeapValue())
	}
}

func (r *Runtime) recordable(o Object) bool {
	h := r.head(o)
	return headClass(h) == ClassObject && headFlags(h)&objHasExt == 0
}

func (r *Runtime) objHasIndexed(o Object) bool {
	h := r.head(o)
	f := headFlags(h)
	return f&(objHasExt|objElemRecord) != 0 && (f&objElemRecord != 0 || r.refs.ElemsLen(h) != 0)
}

func (r *Runtime) allocOrdElemsBox(e *ordElems) heap.Ref {
	ref, err := r.heap.AllocExotic(heap.Kind(ClassCursor), heap.NoLayout, 0, uint16(objHasExt|objHasData))
	if err != nil {
		return heap.RefNull
	}
	e.owner = ref
	r.heap.AttachExtern(ref, e, payloadSize(e))
	return ref
}

// giveRecord gives o, recordable and with none, the record of its index keys
// that ref is.
func (r *Runtime) giveRecord(o Object, ref heap.Ref) {
	v := elemsRecordValue(ref)
	if s := r.objShape(o); s != nil && !s.unique && !s.loose && s.recordChild() != nil {
		next := s.recordChild()
		r.appendTransition(o, v, next)
	} else {
		r.objAppendProp(o, Property{key: atomElemsSlot, flags: propPrivate, value: v})
	}
	r.objAddFlags(o, objElemRecord)
}

func (r *Runtime) holdRecord(o Object, e *ordElems) heap.Ref {
	ref := r.allocOrdElemsBox(e)
	r.giveRecord(o, ref)
	return ref
}

func recordRoomFor(n int) int {
	switch {
	case n <= 4:
		return 4
	case n <= 8:
		return 8
	case n <= 12:
		return 12
	}
	return recordFirstRoom
}

func newRecordRoom(n int) *ordElems {
	if n < 4 {
		n = 4
	}
	return &ordElems{dense: make([]Value, 0, n)}
}

func (e *ordElems) get(i uint32) (Value, bool) {
	if e.dict != nil {
		v, ok := e.dict[i]
		return v, ok
	}
	if uint(i) >= uint(len(e.dense)) || isHole(e.dense[i]) {
		return Undefined, false
	}
	return e.dense[i], true
}

func (e *ordElems) has(i uint32) bool {
	_, ok := e.get(i)
	return ok
}

func (e *ordElems) set(r *Runtime, i uint32, v Value) bool {
	if e.dict != nil {
		if _, ok := e.dict[i]; ok {
			e.dict[i] = v
			if v.IsHeapRef() && e.owner != heap.RefNull {
				e.noteAt(i)
				r.heap.ObjectBarrier(e.owner)
			}
			return true
		}
		return false
	}
	if uint(i) >= uint(len(e.dense)) || isHole(e.dense[i]) {
		return false
	}
	e.dense[i] = v
	if v.IsHeapRef() && e.owner != heap.RefNull {
		e.noteAt(i)
		r.heap.ObjectBarrier(e.owner)
	}
	return true
}

func (e *ordElems) put(r *Runtime, i uint32, v Value) {
	if v.IsHeapRef() && e.owner != heap.RefNull {
		e.noteAt(i)
		r.heap.ObjectBarrier(e.owner)
	}
	if e.dict != nil {
		if _, ok := e.dict[i]; !ok {
			e.n++
			e.ver++
			e.dict[i] = v
			e.maybeDense(i)
			r.payloadResized(Object(e.owner), e)
			return
		}
		e.dict[i] = v
		return
	}
	if uint(i) < uint(len(e.dense)) {
		if isHole(e.dense[i]) {
			e.n++
			e.ver++
		}
		e.dense[i] = v
		return
	}
	if uint(i)-uint(len(e.dense)) > maxRecordGap {
		e.toDict()
		e.dict[i] = v
		e.n++
		e.ver++
		if i+1 > e.top {
			e.top = i + 1
		}
		r.payloadResized(Object(e.owner), e)
		return
	}
	old := len(e.dense)
	need := int(i) + 1
	if need > cap(e.dense) {
		grown := make([]Value, need, max(need, cap(e.dense)+cap(e.dense)/2+recordFirstRoom))
		copy(grown, e.dense)
		e.dense = grown
		r.payloadResized(Object(e.owner), e)
	} else {
		e.dense = e.dense[:need]
	}
	for k := old; k < int(i); k++ {
		e.dense[k] = elemHole
	}
	e.dense[i] = v
	e.n++
	e.ver++
}

func (e *ordElems) toDict() {
	e.dict = make(map[uint32]Value, int(e.n)+4)
	e.top = 0
	for i, v := range e.dense {
		if !isHole(v) {
			e.dict[uint32(i)] = v
			e.top = uint32(i) + 1
		}
	}
	e.dense = nil
}

func (e *ordElems) maybeDense(i uint32) {
	if i+1 > e.top {
		e.top = i + 1
	}
	if uint64(e.top) > uint64(recordDenseFactor)*uint64(e.n) || e.top > 1<<24 {
		return
	}
	dense := make([]Value, e.top)
	for k := range dense {
		dense[k] = elemHole
	}
	for k, v := range e.dict {
		dense[k] = v
	}
	e.dense = dense
	e.dict = nil
}

func (e *ordElems) remove(i uint32) bool {
	if e.dict != nil {
		if _, ok := e.dict[i]; !ok {
			return false
		}
		delete(e.dict, i)
		e.n--
		e.ver++
		return true
	}
	if uint(i) >= uint(len(e.dense)) || isHole(e.dense[i]) {
		return false
	}
	e.dense[i] = elemHole
	e.n--
	e.ver++
	for n := len(e.dense); n > 0 && isHole(e.dense[n-1]); n-- {
		e.dense = e.dense[:n-1]
	}
	return true
}

func (e *ordElems) indices(dst []uint32) []uint32 {
	if e.dict != nil {
		mark := len(dst)
		for k := range e.dict {
			dst = append(dst, k)
		}
		slices.SortFunc(dst[mark:], cmp.Compare)
		return dst
	}
	for i, v := range e.dense {
		if !isHole(v) {
			dst = append(dst, uint32(i))
		}
	}
	return dst
}

func (r *Runtime) recordKeyCount(o Object) (int, bool) {
	n := r.recCount(o)
	for _, p := range r.objKeys(o) {
		if p.flags&propDeleted != 0 {
			continue
		}
		if p.key.IsIndex() {
			return 0, false
		}
		if p.flags&(propEnumerable|propPrivate) != propEnumerable || r.atoms.IsSymbol(p.key) {
			continue
		}
		if _, ok := r.atoms.arrayIndex(p.key); ok {
			return 0, false
		}
		n++
	}
	return n, true
}

func (r *Runtime) recordKeys(o Object, keys []Value, atoms []Atom) {
	var buf [64]uint32
	j := 0
	for _, i := range r.recIndices(o, buf[:0]) {
		a := indexAtomOf(i)
		keys[j] = Str(r.keyString(a))
		if atoms != nil {
			atoms[j] = a
		}
		j++
	}
	for _, p := range r.objKeys(o) {
		if p.flags&(propEnumerable|propPrivate|propDeleted) != propEnumerable || r.atoms.IsSymbol(p.key) {
			continue
		}
		keys[j] = Str(r.keyString(p.key))
		if atoms != nil {
			atoms[j] = p.key
		}
		j++
	}
}

func (r *Runtime) recordForIn(o Object) (*forInKeys, *shape) {
	ref, slotIdx := r.recordRefOf(o)
	return r.recordForInAt(o, slotIdx, ref)
}

//go:noinline
func (r *Runtime) recordForInAt(o Object, slotIdx int32, ref heap.Ref) (*forInKeys, *shape) {
	s := r.objShape(o)
	held := !s.unique || !s.loose
	word := r.isRecordWordRef(ref)
	var e *ordElems
	var b uint64
	if word {
		b = r.heap.RecordWordHeader(ref).Mask
	} else {
		e = r.ordElemsOfRef(ref)
	}
	if d := &r.dictKeys; held && d.shape == s && (!s.unique || s.seen()) &&
		(word && d.word && d.bits == b || !word && d.rec == e && d.ver == e.ver) {
		return d.keys, s
	}
	n, ok := r.recordKeyCount(o)
	if !ok {
		return nil, nil
	}
	c := &forInKeys{keys: make([]Value, n), atoms: make([]Atom, n)}
	r.recordKeys(o, c.keys, c.atoms)
	if !held {
		return c, nil
	}
	if word {
		at := -1
		if !s.loose && slotIdx >= 0 {
			at = int(slotIdx) * heap.ValueSize
		}
		r.dictKeys = dictKeys{shape: remember(s), keys: c, word: true, bits: b, at: at, n: bits.OnesCount64(b)}
	} else {
		r.dictKeys = dictKeys{shape: remember(s), keys: c, rec: e, ver: e.ver}
	}
	return c, s
}

var noRecordNames = &forInKeys{}

func (r *Runtime) recordNames(o Object) *forInKeys {
	s := r.objShape(o)
	if r.objClass(o) != ClassObject || s == nil || s.unique || s.loose {
		return nil
	}
	if sd := s.side; sd == nil || sd.recNames == nil {
		keepRecordNames[struct{}](r, s, r.makeRecordNames(o))
	}
	if c := s.side.recNames; c != noRecordNames {
		return c
	}
	return nil
}

//go:noinline
func (r *Runtime) makeRecordNames(o Object) *forInKeys {
	c := &forInKeys{copyable: true}
	for i, p := range r.objKeys(o) {
		if p.flags&propDeleted != 0 {
			continue
		}
		if p.key.IsIndex() {
			return noRecordNames
		}
		if p.flags&propPrivate != 0 {
			continue
		}
		if r.atoms.IsSymbol(p.key) {
			if p.flags&propEnumerable != 0 {
				c.copyable = false
			}
			continue
		}
		if _, ok := r.atoms.arrayIndex(p.key); ok {
			return noRecordNames
		}
		if p.flags&propEnumerable == 0 {
			continue
		}
		if p.flags&propAccessor != 0 {
			c.copyable = false
		}
		c.keys = append(c.keys, Str(r.keyString(p.key)))
		c.atoms = append(c.atoms, p.key)
		c.slots = append(c.slots, int32(i))
	}
	return c
}

//go:noinline
func keepRecordNames[_ any](r *Runtime, s *shape, c *forInKeys) {
	sideOf[struct{}](s).recNames = c
	if s.recordID != 0 {
		r.heap.TouchRecord(heap.RecordShape, s.recordID)
	}
}

// copyFrom fills the new record e, of which no collection has seen anything:
// it notes no places (e.wrote), and all of e is read.
func (e *ordElems) copyFrom(f *ordElems) {
	if f.dict != nil {
		e.dict = make(map[uint32]Value, len(f.dict))
		for k, v := range f.dict {
			e.dict[k] = v
		}
		e.dense = nil
	} else if len(f.dense) <= cap(e.dense) {
		e.dense = append(e.dense[:0], f.dense...)
	} else {
		e.dense = slices.Clone(f.dense)
	}
	e.n, e.top = f.n, f.top
	e.ver++
}

func (r *Runtime) copyRecord(t Object, so Object) error {
	ref, _ := r.recordRefOf(so)
	if ref == heap.RefNull {
		return nil
	}
	word := r.isRecordWordRef(ref)
	var n int
	if word {
		n = bits.OnesCount64(r.heap.RecordWordHeader(ref).Mask)
	} else {
		n = int(r.ordElemsOfRef(ref).n)
	}
	if n == 0 {
		return nil
	}
	if r.recordable(t) && r.objFlags(t)&(objExtensible|objElemRecord|objElemsWatched) == objExtensible && !r.tableHasIndex(t) {
		if word {
			b := r.heap.RecordWordHeader(ref).Mask
			src := r.recordWordVals(ref)[:n]
			dstRef := r.newWordRecord(t, n)
			dst := r.recordWordVals(dstRef)
			copy(dst, src)
			r.heap.RecordWordHeader(dstRef).Mask = b
			return nil
		}
		e := r.ordElemsOfRef(ref)
		d := newRecordRoom(len(e.dense))
		d.copyFrom(e)
		r.holdRecord(t, d)
		return nil
	}
	var buf [64]uint32
	for _, i := range r.recIndices(so, buf[:0]) {
		if v, ok := r.recGet(so, i); ok {
			if err := r.defineOwnProp(t, indexAtomOf(i), v, propDefault); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Runtime) tableHasIndex(o Object) bool {
	if r.objNoIndexKeys(o) {
		return false
	}
	for _, p := range r.objKeys(o) {
		if p.key.IsIndex() && p.flags&propDeleted == 0 {
			return true
		}
	}
	return false
}

func (r *Runtime) assignRecord(t, so Object) error {
	var buf [64]uint32
	for _, i := range r.recIndices(so, buf[:0]) {
		k := indexAtomOf(i)
		v, ok := Undefined, false
		if r.objHasRecord(so) {
			v, ok = r.recGet(so, i)
		}
		if !ok {
			en, err := r.isEnumerable(so, k)
			if err != nil {
				return err
			}
			if !en {
				continue
			}
			if v, err = r.getProp(so, k, Obj(so)); err != nil {
				return err
			}
		}
		if _, err := r.setProp(t, k, v, Obj(t), true); err != nil {
			return err
		}
	}
	return nil
}

//go:noinline
func (r *Runtime) recordValues(o Object, entries bool) Object {
	if !r.objHasRecord(o) {
		return 0
	}
	c := r.recordNames(o)
	if c == nil || !c.copyable {
		return 0
	}
	n := r.recCount(o) + len(c.atoms)
	if r.elemsFit(int64(n)) != nil {
		return 0
	}
	a := r.newArrObj(r.proto.array, n)
	j := uint32(0)
	var buf [64]uint32
	for _, i := range r.recIndices(o, buf[:0]) {
		v, _ := r.recGet(o, i)
		if entries {
			v = Obj(r.newArrayFrom([]Value{Str(r.keyString(indexAtomOf(i))), v}))
		}
		r.storeElem(a, j, v)
		j++
	}
	for i := range c.atoms {
		v := r.objValAt(o, int(c.slots[i]))
		if entries {
			v = Obj(r.newArrayFrom([]Value{c.keys[i], v}))
		}
		r.storeElem(a, j, v)
		j++
	}
	return a
}

func (r *Runtime) reviveRecordKeys(o Object) *forInKeys {
	if r.objHasRecord(o) {
		c, _ := r.recordForIn(o)
		return c
	}
	return nil
}

func (e *jsonEncoder) writeRecord(buf []byte, v Value, o Object, inner []byte, l *jsonLayout) ([]byte, bool, error) {
	ref, _ := e.rt.recordRefOf(o)
	if e.rt.isRecordWordRef(ref) && inner == nil {
		return e.writeWordRecord(buf, v, o, e.rt.heap.RecordWordHeader(ref).Mask, ref, l)
	}
	written := false
	var ibuf [64]uint32
	idx := ibuf[:0]
	var rec *ordElems
	var rwRef heap.Ref
	if e.rt.isRecordWordRef(ref) {
		rwRef = ref
		for b := e.rt.heap.RecordWordHeader(ref).Mask; b != 0; b &= b - 1 {
			idx = append(idx, uint32(bits.TrailingZeros64(b)))
		}
	} else {
		rec = e.rt.ordElemsOfRef(ref)
		idx = rec.indices(idx)
	}
	for j, i := range idx {
		if err := e.rt.tick(); err != nil {
			return buf, written, err
		}
		if len(buf) >= e.limit {
			if err := e.charged(len(buf)); err != nil {
				return buf, written, err
			}
		}
		k := indexAtomOf(i)
		val, ok := Undefined, false
		switch {
		case rwRef != heap.RefNull:
			val, ok = e.rt.recordWordVals(rwRef)[j], true
		case rec != nil:
			val, ok = rec.get(i)
		case e.rt.objHasRecord(o):
			val, ok = e.rt.recGet(o, i)
		}
		var err error
		if !ok {
			if val, err = e.rt.getProp(o, k, v); err != nil {
				return buf, written, err
			}
		}
		if e.needsApply(val) {
			rwRef = heap.RefNull
			if val, err = e.apply(v, k, val); err != nil {
				return buf, written, err
			}
		}
		mark := len(buf)
		if written {
			buf = append(buf, ',')
			buf = append(buf, inner...)
		}
		buf = appendIndexKey(buf, i)
		if inner != nil {
			buf = append(buf, ' ')
		}
		if buf, ok, err = e.encode(buf, val); err != nil {
			return buf, written, err
		}
		if !ok {
			buf = buf[:mark]
			continue
		}
		written = true
	}
	return buf, written, nil
}

func appendIndexKey(buf []byte, i uint32) []byte {
	if i < 10 {
		return append(buf, '"', byte('0'+i), '"', ':')
	}
	buf = append(buf, '"')
	buf = strconv.AppendUint(buf, uint64(i), 10)
	return append(buf, '"', ':')
}

func (e *jsonEncoder) writeWordRecord(buf []byte, v Value, o Object, b uint64, rwRef heap.Ref, l *jsonLayout) ([]byte, bool, error) {
	if l.recBits != b || l.recText == "" {
		var t []byte
		ends := l.recEnds[:0]
		for x := b; x != 0; x &= x - 1 {
			t = append(t, ',')
			t = appendIndexKey(t, uint32(bits.TrailingZeros64(x)))
			ends = append(ends, uint32(len(t)))
		}
		l.recBits, l.recText, l.recEnds = b, string(t), ends
	}
	text, ends := l.recText, l.recEnds
	// The record's values, read where they are until a script may have run.
	var vals []Value // gcroot: pinned; o, which the encoder holds, has the record
	if rwRef != heap.RefNull {
		vals = e.rt.recordWordVals(rwRef)
	}
	written := false
	from := 0
	j := 0
	for x := b; x != 0; x &= x - 1 {
		end := int(ends[j])
		key := text[from:end]
		from = end
		if err := e.rt.tick(); err != nil {
			return buf, written, err
		}
		if len(buf) >= e.limit {
			if err := e.charged(len(buf)); err != nil {
				return buf, written, err
			}
		}
		var val Value
		var err error
		ok := false
		if j < len(vals) {
			val, ok = vals[j], true
		} else if e.rt.objHasRecord(o) {
			val, ok = e.rt.recGet(o, uint32(bits.TrailingZeros64(x)))
		}
		j++
		if !ok {
			if val, err = e.rt.getProp(o, indexAtomOf(uint32(bits.TrailingZeros64(x))), v); err != nil { // elems: vals is nil here, or has a value for each index
				return buf, written, err
			}
		}
		if e.needsApply(val) {
			vals = nil
			if val, err = e.apply(v, indexAtomOf(uint32(bits.TrailingZeros64(x))), val); err != nil {
				return buf, written, err
			}
		}
		mark := len(buf)
		if written {
			buf = append(buf, key...)
		} else {
			buf = append(buf, key[1:]...)
		}
		if buf, ok, err = e.encode(buf, val); err != nil { // elems: val is an object only where vals is nil (needsApply)
			return buf, written, err
		}
		if !ok {
			buf = buf[:mark]
			continue
		}
		written = true
	}
	return buf, written, nil
}

type jsonIndexed struct {
	index uint32
	_     [0]func()
	v     Value
}

func jsonIndexKey(key string) (uint32, bool) {
	if len(key) == 0 || key[0] > '9' {
		return 0, false
	}
	i, ok := arrayIndexOf(key)
	return i, ok && i < atomIndexTag
}

//go:noinline
func (p *jsonParser) parseObjectStopped(cur *shape, mark int, ctx uint32, key string) (Value, error) {
	if _, isIndex := jsonIndexKey(key); isIndex {
		return p.parseObjectFrom(cur, mark, ctx, key)
	}
	return p.parseEntries(p.objectOf(cur, mark, jsonRoomLeft), nil, key)
}

//go:noinline
func (p *jsonParser) parseObjectFrom(cur *shape, mark int, ctx uint32, key string) (Value, error) {
	imark, n := len(p.indices), uint32(len(p.scratch)-mark)
	for {
		index, isIndex := jsonIndexKey(key)
		if !isIndex {
			c := p.nextShape(cur, key)
			if c == nil {
				o := p.objectOf(cur, mark, jsonRoomLeft)
				p.putIndices(o, imark)
				return p.parseEntries(o, nil, key)
			}
			cur = c
		}
		p.skipSpace()
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return Undefined, p.rt.throwSyntaxError("expected ':' in JSON at position %d", p.pos)
		}
		p.pos++
		p.skipSpace()
		if !isIndex {
			n++
			p.ctx = (ctx + n) * 0x9E3779B1
		}
		if p.pos >= p.ask {
			if err := p.asked(); err != nil {
				return Undefined, err
			}
		}
		v, err := p.parseValueAt()
		if err != nil {
			return Undefined, err
		}
		if isIndex {
			if p.indices == nil {
				p.indices, p.st.indices = p.st.indices, nil
			}
			p.indices = append(p.indices, jsonIndexed{index: index, v: v})
		} else {
			p.scratch = append(p.scratch, v)
		}
		p.skipSpace()
		if p.pos >= len(p.src) {
			return Undefined, p.rt.throwSyntaxError("unexpected end of JSON input")
		}
		switch p.src[p.pos] {
		case ',':
			p.pos++
		case '}':
			p.pos++
			if slot := &p.hints[ctx>>(32-jsonHintBits)]; cur != *slot {
				*slot = cur
			}
			if len(p.indices) == imark {
				return Obj(p.objectPair(cur, mark)), nil
			}
			return Obj(p.objectWithIndices(cur, mark, imark)), nil
		default:
			return Undefined, p.rt.throwSyntaxError(
				"expected ',' or '}' in JSON at position %d", p.pos)
		}
		p.skipSpace()
		if p.pos >= len(p.src) || p.src[p.pos] != '"' {
			return Undefined, p.rt.throwSyntaxError(
				"expected a property name in JSON at position %d", p.pos)
		}
		if key, err = p.parseString(); err != nil {
			return Undefined, err
		}
	}
}

func (p *jsonParser) putIndices(o Object, mark int) {
	ix := p.indices[mark:]
	if len(ix) == 0 {
		return
	}
	top := uint32(0)
	for _, x := range ix {
		top = max(top, x.index)
	}
	if top < recordWordLimit {
		var b uint64
		for _, x := range ix {
			b |= 1 << x.index
		}
		p.fillWordRecord(o, b, mark, false)
		return
	}
	room := recordFirstRoom
	if need := int(top) + 1; need <= recordDenseFactor*len(ix) {
		room = need
	}
	ref := p.rt.holdRecord(o, newRecordRoom(room))
	slotIdx := int32(p.rt.objValn(o) - 1)
	for _, x := range ix {
		p.rt.recPutAt(o, slotIdx, ref, x.index, x.v)
	}
	clear(ix)
	p.indices = p.indices[:mark]
}

func (p *jsonParser) fillWordRecord(o Object, b uint64, mark int, ascending bool) {
	ix := p.indices[mark:]
	k := len(ix)
	if !ascending {
		k = bits.OnesCount64(b)
	}
	ref := p.rt.newWordRecord(o, k)
	if ref == heap.RefNull {
		// No memory for it, and nobody to say so (heap.Heap.OnExhausted): the
		// script does not go on without what the text has.
		p.rt.stop(p.rt.SpentError())
		clear(ix)
		p.indices = p.indices[:mark]
		return
	}
	hdr := p.rt.heap.RecordWordHeader(ref)
	slots := hdr.Vals()
	if ascending {
		for i, x := range ix {
			slots[i] = x.v.HeapValue()
		}
	} else {
		for _, x := range ix {
			slots[wordRank(b, x.index)] = x.v.HeapValue()
		}
	}
	hdr.Mask = b
	if hdr.Flags&heap.FlagLogged == 0 {
		p.rt.heap.ObjectBarrier(ref)
	}
	clear(ix)
	p.indices = p.indices[:mark]
}

// recordAdd gives o, recordable and extensible, the index i, which it has not:
// in its record, of the reference ref and in the place slotIdx of o's table, or
// in one made for it where ref is null.
func (r *Runtime) recordAdd(o Object, slotIdx int32, ref heap.Ref, i uint32, v Value) {
	if r.objFlags(o)&objElemsWatched != 0 {
		r.elemsBroken(o)
	}
	if ref != heap.RefNull {
		r.recPutAt(o, slotIdx, ref, i, v)
		return
	}
	// The first index of o's: a record of one word where it is below
	// recordWordLimit, with the room o's site learned (newShapedRecord) or a
	// first store's, and a dense ordElems otherwise.
	if i >= recordWordLimit {
		e := newRecordRoom(recordFirstRoom)
		r.holdRecord(o, e)
		e.put(r, i, v)
		return
	}
	room := cmp.Or(int(r.heap.ObjRecordRoom(heap.Ref(o))), recordFirstRoom)
	if ref, err := r.heap.AllocRecordWordOf(1<<i, v.HeapValue(), min(room, recordWordRoom)); err == nil {
		r.giveRecord(o, ref)
	}
}

func (r *Runtime) recordDelete(o Object, i uint32) bool {
	if r.objFlags(o)&objElemRecord != 0 {
		return r.recRemove(o, i)
	}
	return false
}

func (r *Runtime) recordTake(o Object, i uint32) (Value, bool) {
	if r.objFlags(o)&objElemRecord == 0 {
		return Undefined, false
	}
	v, ok := r.recGet(o, i)
	if ok {
		r.recRemove(o, i)
	}
	return v, ok
}

//go:noinline
func (r *Runtime) setOwnRecord(o Object, i uint32, v Value, flags propFlags) bool {
	if flags == propDefault {
		h := r.head(o)
		s := r.headShape(h)
		slotIdx, ref := int32(-1), heap.RefNull
		if headFlags(h)&objElemRecord != 0 {
			slotIdx = r.recordSlotIn(o, s)
			ref = r.headVal(h, slotIdx).HeapValue().Ref()
			if r.recSetRef(ref, i, v) {
				return true
			}
		}
		if s.find(int(r.refs.PropsLen(h)), indexAtomOf(i)) >= 0 {
			return false
		}
		r.recordAdd(o, slotIdx, ref, i, v)
		return true
	}
	r.recordTake(o, i)
	return false
}

// mayHaveIndex reports whether an object of the layout s may have a key in its
// table that is an index: false only where a shared layout's keys were read
// and have none.
func (s *shape) mayHaveIndex() bool {
	return s == nil || s.marks&(shapeKeysRead|shapeIndexKey) != shapeKeysRead && s.readIndexKeys()
}

//go:noinline
func (s *shape) readIndexKeys() bool {
	if s.unique || s.loose {
		return true
	}
	if s.marks&shapeKeysRead == 0 {
		s.marks |= shapeKeysRead
		for _, k := range s.keys[:s.n] {
			if k.key.IsIndex() {
				s.marks |= shapeIndexKey
				break
			}
		}
	}
	return s.marks&shapeIndexKey != 0
}

func indexAtomOf(i uint32) Atom { return Atom(atomIndexTag | i) }

// setRecordIndex stores v as the index i of o, recordable, whose header is h
// and whose layout is s, in its record, as an assignment would, where that is
// all it is: o has the index in the record already, or has it nowhere, may be
// extended, and nothing up its chain has an index.
func (r *Runtime) setRecordIndex(o Object, h *heap.ObjectHeader, s *shape, i uint32, v Value) bool {
	f := headFlags(h)
	slotIdx, ref := int32(-1), heap.RefNull
	if f&objElemRecord != 0 {
		slotIdx = r.recordSlotIn(o, s)
		ref = r.headVal(h, slotIdx).HeapValue().Ref()
		if r.recSetRef(ref, i, v) {
			return true
		}
	}
	if f&objExtensible == 0 || s.mayHaveIndex() && s.find(int(r.refs.PropsLen(h)), indexAtomOf(i)) >= 0 ||
		!r.noneIndexed(r.headProto(h, s)) {
		return false
	}
	r.recordAdd(o, slotIdx, ref, i, v)
	return true
}

func (r *Runtime) setRecordOrdinary(o Object, key Atom, v Value) bool {
	h := r.head(o)
	return r.setRecordIndex(o, h, r.headShape(h), key.Index(), v)
}

// indexData reads the element i of o along a chain of ordinary prototypes, where
// the read runs nothing: what an object there has in a record (objElemRecord),
// among its dense elements, or in a table whose layout may have an index key. It is
// false, and the read for getProp to make, at any other object and at an accessor.
// It is one loop over the chain, which a script makes as long as it likes: what it
// calls looks at one object and comes back. Nothing of the loop but r and i lives
// over a call, so that an object with nothing to call for has none of it written to
// memory.
func (r *Runtime) indexData(o Object, i uint32) (Value, bool) {
	for o != 0 {
		h := r.head(o)
		f := headFlags(h)
		if f&objElemRecord != 0 {
			v, next, ok := r.indexDataRecord(o, i)
			if next == 0 {
				return v, ok
			}
			o = next
			continue
		}
		if cls := headClass(h); cls != ClassObject && cls != ClassArray {
			return Undefined, false
		}
		if f&objHasExt != 0 && i < r.refs.ElemsLen(h) {
			if v := Value(r.refs.Elem(h, i)); !isHole(v) {
				return v, true
			}
		}
		s := r.headShape(h)
		if s == nil {
			return Undefined, true // no layout, no property and no prototype
		}
		if s.marks&(shapeKeysRead|shapeIndexKey) != shapeKeysRead { // mayHaveIndex
			v, next, ok := r.indexDataTable(o, i)
			if next == 0 {
				return v, ok
			}
			o = next
			continue
		}
		if o = s.proto; f&objPolyProto != 0 {
			o = r.headProto(h, s)
		}
	}
	return Undefined, true
}

// indexDataRecord is indexData's look at o, which has a record: what indexData returns,
// with no object, or the prototype it goes on from.
func (r *Runtime) indexDataRecord(o Object, i uint32) (v Value, next Object, ok bool) {
	h := r.head(o)
	j := int32(r.headShape(h).recSlot) - 1 // recordSlotIn
	if j < 0 {
		j = r.findRecordSlotIdx(o)
	}
	if v, ok := r.recGetRef(r.headVal(h, j).HeapValue().Ref(), i); ok {
		return v, 0, true
	}
	return r.indexDataTable(o, i)
}

// indexDataTable is indexDataRecord's answer at o, an ordinary object or an array with a
// layout, which has i in its table or not at all. The global object is getProp's.
func (r *Runtime) indexDataTable(o Object, i uint32) (v Value, next Object, ok bool) {
	h := r.head(o)
	s := r.headShape(h)
	if s.marks&(shapeKeysRead|shapeIndexKey) != shapeKeysRead { // mayHaveIndex
		if headFlags(h)&objGlobalBindings != 0 {
			return Undefined, 0, false
		}
		if s.mayHaveIndex() {
			if j := s.find(int(r.refs.PropsLen(h)), indexAtomOf(i)); j >= 0 {
				if s.keys[j].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
					return Undefined, 0, false
				}
				return r.headVal(h, j), 0, true
			}
		}
	}
	return Undefined, r.headProto(h, s), true
}

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// JSON.parse's objects by their layouts, after parseValueAt: the layout
// lock's position JO (docs/optimizing.md), so that what changes in the
// parser before it moves none of this. The objects past their layouts and
// the arrays, parseEntries and parseArray, are PE's
// (builtins_json_parse_object_e.go).

// parseObject parses an object by walking the shape tree (see jsonParser).
func (p *jsonParser) parseObject() (Value, error) {
	root := p.root
	if root == nil {
		return p.parseObjectEntries()
	}
	p.pos++ // consume '{'
	p.skipSpace()
	if p.pos < len(p.src) && p.src[p.pos] == '}' {
		p.pos++
		return Obj(p.rt.newShapedLiteral(root, ClassObject, 0)), nil
	}
	sc := p.rt.heap.OpenHandleScope()
	defer p.rt.heap.CloseHandleScope(sc)
	ctx := p.ctx
	slot := &p.hints[ctx>>(32-jsonHintBits)]
	hint := *slot
	if hint != nil && (hint.recordDead || hint.marks&shapeDropped != 0) {
		// A layout a sweep dropped: no object is given it again.
		hint, *slot = nil, nil
	}
	if hint != nil && hint.recordID != 0 {
		p.rt.heap.PinRecord(heap.RecordShape, hint.recordID)
	}
	cur := root
	var curHandle heap.Handle
	hasCurHandle := false
	pinCur := func(s *shape) {
		if s == nil || s.recordID == 0 {
			return
		}
		rv := heap.RecordValue(heap.RecordShape, s.recordID)
		if !hasCurHandle {
			curHandle = p.rt.heap.PinValue(rv)
			hasCurHandle = true
		} else {
			curHandle.Set(p.rt.heap, rv)
		}
	}
	pinCur(cur)
	mark := len(p.scratch)
	n := int32(0)
	for {
		p.skipSpace()
		if p.pos >= len(p.src) || p.src[p.pos] != '"' {
			return Undefined, p.rt.throwSyntaxError(
				"expected a property name in JSON at position %d", p.pos)
		}
		key, err := p.parseString()
		if err != nil {
			return Undefined, err
		}
		// While the object is the hint's, the hint says the shape, and cur
		// stands still. A hint is only a guess, and nothing it says is
		// taken on trust: each key is compared with the name in its place,
		// so that the keys so far are the hint's first n, and its ancestor
		// of n properties the shape they make, the one a walk by
		// transitions would have come to.
		if hint != nil && (n >= hint.n || !p.rt.atoms.names(hint.keys[n].key, key)) {
			cur = hint.ancestorAt(n)
			pinCur(cur)
			hint = nil
			if key != "" && key[0]-'0' <= 9 {
				// It may be an index, which no hint has.
				return p.parseObjectFrom(cur, mark, ctx, key)
			}
		}
		if hint == nil {
			c := p.nextShape(cur, key)
			if c == nil {
				// The key is still to come, and any after it: such an object
				// is given room, or the first of them would move it. A key
				// that may be an index goes on in parseObjectFrom.
				if key != "" && key[0]-'0' <= 9 {
					return p.parseObjectStopped(cur, mark, ctx, key)
				}
				return p.parseEntries(p.objectOf(cur, mark, jsonRoomLeft), nil, key)
			}
			cur = c
			pinCur(cur)
		}
		p.skipSpace()
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return Undefined, p.rt.throwSyntaxError("expected ':' in JSON at position %d", p.pos)
		}
		p.pos++
		p.skipSpace()
		n++
		p.ctx = (ctx + uint32(n)) * 0x9E3779B1
		v, err := p.parseValueAt()
		if err != nil {
			return Undefined, err
		}
		if v.IsHeapRef() {
			p.rt.heap.PinValue(v.HeapValue())
		}
		p.scratch = append(p.scratch, v)
		p.skipSpace()
		if p.pos >= len(p.src) {
			return Undefined, p.rt.throwSyntaxError("unexpected end of JSON input")
		}
		switch p.src[p.pos] {
		case ',':
			p.pos++
		case '}':
			p.pos++
			s := cur
			if hint != nil {
				s = hint.ancestorAt(n)
			}
			if s != *slot {
				*slot = s
			} else {
				s.marks |= shapeTaken
			}
			return Obj(p.objectPair(s, mark)), nil
		default:
			return Undefined, p.rt.throwSyntaxError(
				"expected ',' or '}' in JSON at position %d", p.pos)
		}
	}
}

// nextShape is the shape of an object of shape s given key as its next
// property, or nil if the walk cannot go there: s has the key, the tree
// will not hold the shape, or the key is an index, which an ordinary
// object keeps in its record (ordelems.go), not in its layout.
func (p *jsonParser) nextShape(s *shape, key string) *shape {
	atoms := p.rt.atoms
	if s.next != nil && s.nextFlags == propDefault && atoms.isName(s.nextKey, key) {
		s.next.marks |= shapeTaken
		return s.next
	}
	at := &p.st.keys[jsonKeyHash(key)]
	a := *at
	if !atoms.isName(a, key) {
		if a = p.internMissed(at, key); a.IsIndex() {
			return nil
		}
	}
	e := shapeEdge{a, propDefault}
	if s.next != nil {
		if s.nextEdge() == e {
			s.next.marks |= shapeTaken
			return s.next
		}
		if c := s.more[e.word()]; c != nil {
			c.marks |= shapeTaken
			return c
		}
	}
	// No transition: s may have the key. A table long enough to want an
	// index is asked by the object, which has one.
	if s.n > linearScanLimit {
		return nil
	}
	for _, k := range s.keys[:s.n] {
		if k.key == a {
			return nil
		}
	}
	return s.child(e)
}

// internKey is the atom of a key, which may be a slice of the document.
func (p *jsonParser) internKey(key string) Atom {
	at := &p.st.keys[jsonKeyHash(key)]
	if p.rt.atoms.isName(*at, key) {
		return *at
	}
	return p.internMissed(at, key)
}

// internMissed is the atom of a key that is not the one at has, its slot of
// jsonState.keys, which it is then kept in. An index is not: it is told
// from its text as fast, and no atom found in a slot is one.
//
//go:noinline
func (p *jsonParser) internMissed(at *Atom, key string) Atom {
	a := p.rt.atoms.internCopy(key)
	if !a.IsIndex() {
		*at = a
	}
	return a
}

// jsonKeyHash is a slot of jsonState.keys for a key, from its length and its
// ends, which is where the keys of a document differ.
func jsonKeyHash(key string) uint32 {
	n := len(key)
	var h uint64
	switch {
	case n >= 8:
		h = wtf8.Load64(key, 0) ^ wtf8.Load64(key, n-8)<<1
	case n > 0:
		h = uint64(key[0]) | uint64(key[n/2])<<8 | uint64(key[n-1])<<16
	}
	return uint32((h + uint64(n)) * 0x9E3779B97F4A7C15 >> (64 - jsonKeyBits))
}

// jsonRoomLeft is the room an object is made with for keys the walk could not
// take.
const jsonRoomLeft = 2

// initJSONProps bulk-copies vals into a freshly allocated object from
// newShapedLiteral (capacity >= len(vals), zero initialized properties)
// and updates the write barrier once per owner (or per card if carded).
func (r *Runtime) initJSONProps(o Object, vals []Value) {
	if len(vals) == 0 {
		return
	}
	h := r.heap
	ref := heap.Ref(o)
	oh := h.ObjectHeader(ref)
	dst := unsafe.Slice((*Value)(h.Ptr(oh.Vals)), len(vals))
	copy(dst, vals)
	if oh.Valn != 255 {
		oh.Valn = uint8(len(vals))
		if oh.Flags&heap.FlagLogged == 0 {
			h.RememberOwner(ref)
		}
		return
	}
	store := h.ElemStoreRef(oh.Vals)
	va := h.ValueArrayHeader(store)
	va.InitLen = uint32(len(vals))
	if va.IsCarded() {
		for i, v := range vals {
			if v.IsHeapRef() {
				h.ElementBarrier(store, va, uint32(i))
			}
		}
		return
	}
	if oh.Flags&heap.FlagLogged == 0 {
		h.RememberOwner(ref)
	}
}

// objectOf makes the object of shape s whose values are those on scratch from
// mark, and takes them off it, with room for more.
func (p *jsonParser) objectOf(s *shape, mark, more int) Object {
	vals := p.scratch[mark:]
	n := len(vals)
	o := p.rt.newShapedLiteral(s, ClassObject, n+more)
	p.rt.initJSONProps(o, vals)
	if n > linearScanLimit && s.index == nil {
		p.rt.objBuildIndex(o)
	}
	clear(vals)
	p.scratch = p.scratch[:mark]
	if verifyShapes {
		p.rt.checkShape(o)
	}
	return o
}

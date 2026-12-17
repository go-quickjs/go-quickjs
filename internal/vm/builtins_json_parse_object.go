package vm

import (
	"math/bits"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// JSON.parse's objects and arrays, after parseValueAt: the layout lock's
// position JO (docs/optimizing.md), so that what changes in the parser
// before it moves none of this.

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
		return Obj(newShapedLiteral(root, ClassObject, 0)), nil
	}
	ctx := p.ctx
	slot := &p.hints[ctx>>(32-jsonHintBits)]
	hint := *slot
	cur := root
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
				*slot = remember(s)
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
			return s.next
		}
		if c := s.more[e.word()]; c != nil {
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

// objectOf makes the object of shape s whose values are those on scratch from
// mark, and takes them off it, with room for more.
func (p *jsonParser) objectOf(s *shape, mark, more int) *Object {
	vals := p.scratch[mark:]
	n := len(vals)
	o := newShapedLiteral(s, ClassObject, n+more)
	copy(o.vals()[:n], vals)
	o.valn = uint32(n)
	if n > linearScanLimit && s.index == nil {
		o.buildIndex()
	}
	clear(vals)
	p.scratch = p.scratch[:mark]
	if verifyShapes {
		checkShape(o)
	}
	return o
}

// objectWithIndices is objectOf for an object whose index keys are those
// on p.indices from imark up, its record's, which it takes off. Where each
// is below recordWordLimit the object is made with room for the record's
// values past its names and the record's slot, in one allocation
// (newShapedRecord), and the record is filled there; else it is made as
// objectOf makes it, and its record apart (putIndices).
func (p *jsonParser) objectWithIndices(s *shape, mark, imark int) *Object {
	// The indices' bits, and whether they came ascending, once each, as a
	// document JSON.stringify wrote has them: then each value's rank is its
	// place among them.
	ix := p.indices[imark:]
	var b uint64
	ascending, prev := true, -1
	for i := range ix {
		x := ix[i].index
		if x >= recordWordLimit {
			o := p.objectOf(s, mark, 1)
			p.putIndices(o, imark)
			return o
		}
		if int(x) <= prev {
			ascending = false
		}
		prev = int(x)
		b |= 1 << x
	}
	k := len(ix)
	if !ascending {
		k = bits.OnesCount64(b)
	}
	vals := p.scratch[mark:]
	n := len(vals)
	o := newShapedRecord(s, ClassObject, n+1, k)
	copy(o.vals()[:n], vals)
	o.valn = uint32(n)
	if n > linearScanLimit && s.index == nil {
		o.buildIndex()
	}
	clear(vals)
	p.scratch = p.scratch[:mark]
	if c := s.recordChild(); c != nil && int(o.recBlock) >= k && n < linearScanLimit {
		// The layout has a transition to its record's key, as the objects
		// before this one took it -- of a root, seldom its first: the
		// record's slot and layout set here, its values placed by rank in
		// the object's room for them, as fillWordRecord places them.
		at := (*Value)(o.recordBlockAt())
		o.recRoom = o.recBlock
		o.putVal(wordValue(b, at))
		o.shape = c
		o.flags |= objElemRecord
		rec := unsafe.Slice(at, int(o.recRoom))
		if ascending {
			for i := range ix {
				rec[i] = ix[i].v
			}
		} else {
			for i := range ix {
				rec[wordRank(b, ix[i].index)] = ix[i].v
			}
		}
		clear(ix)
		p.indices = p.indices[:imark]
	} else {
		p.fillWordRecord(o, b, imark)
	}
	if verifyShapes {
		checkShape(o)
	}
	return o
}

// parseObjectEntries is parseObject for an object built by the table: all of
// them while a reviver wants records of what they hold.
func (p *jsonParser) parseObjectEntries() (Value, error) {
	// How many properties there are is not known without parsing them, and
	// growing the table from nothing costs an allocation per doubling. Room
	// for a few, in the object's own allocation, pays for itself by the second
	// key.
	o := newLiteralObject(p.rt.proto.object, ClassObject, 0)
	var rec *jsonRecord
	if p.records {
		rec = &jsonRecord{value: Obj(o), entries: make(map[Atom]*jsonRecord)}
	}
	p.pos++ // consume '{'
	p.skipSpace()
	if p.pos < len(p.src) && p.src[p.pos] == '}' {
		p.pos++
		p.last = rec
		return Obj(o), nil
	}
	key, err := p.parseKey()
	if err != nil {
		return Undefined, err
	}
	return p.parseEntries(o, rec, key)
}

// parseKey parses a property name.
func (p *jsonParser) parseKey() (string, error) {
	p.skipSpace()
	if p.pos >= len(p.src) || p.src[p.pos] != '"' {
		return "", p.rt.throwSyntaxError(
			"expected a property name in JSON at position %d", p.pos)
	}
	return p.parseString()
}

// parseEntries parses what is left of an object, from the colon after key.
func (p *jsonParser) parseEntries(o *Object, rec *jsonRecord, key string) (Value, error) {
	for {
		p.skipSpace()
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return Undefined, p.rt.throwSyntaxError("expected ':' in JSON at position %d", p.pos)
		}
		p.pos++
		p.skipSpace()
		v, err := p.parseValue()
		if err != nil {
			return Undefined, err
		}
		atom := p.internKey(key)
		o.setOwnRaw(atom, v, propDefault)
		if rec != nil {
			rec.entries[atom] = p.last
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
			p.last = rec
			return Obj(o), nil
		default:
			return Undefined, p.rt.throwSyntaxError(
				"expected ',' or '}' in JSON at position %d", p.pos)
		}
		if key, err = p.parseKey(); err != nil {
			return Undefined, err
		}
	}
}

func (p *jsonParser) parseArray() (Value, error) {
	p.pos++ // consume '['
	p.skipSpace()
	if p.pos < len(p.src) && p.src[p.pos] == ']' {
		p.pos++
		a := Obj(p.rt.newArrayFrom(nil))
		if p.records {
			p.last = &jsonRecord{value: a}
		}
		return a, nil
	}
	ctx := p.ctx
	mark := len(p.scratch)
	recMark := len(p.recScratch)
	for {
		p.skipSpace()
		p.ctx = ctx
		var v Value
		var err error
		if p.records {
			v, err = p.parseValue()
			p.recScratch = append(p.recScratch, p.last)
		} else {
			v, err = p.parseValueAt()
		}
		if err != nil {
			return Undefined, err
		}
		p.scratch = append(p.scratch, v)
		p.skipSpace()
		if p.pos >= len(p.src) {
			return Undefined, p.rt.throwSyntaxError("unexpected end of JSON input")
		}
		switch p.src[p.pos] {
		case ',':
			p.pos++
		case ']':
			p.pos++
			elems := p.scratch[mark:]
			a := Obj(p.rt.newArrayFrom(elems))
			clear(elems)
			p.scratch = p.scratch[:mark]
			if p.records {
				recs := make([]*jsonRecord, len(p.recScratch)-recMark)
				copy(recs, p.recScratch[recMark:])
				clear(p.recScratch[recMark:])
				p.recScratch = p.recScratch[:recMark]
				p.last = &jsonRecord{value: a, elements: recs}
			}
			return a, nil
		default:
			return Undefined, p.rt.throwSyntaxError(
				"expected ',' or ']' in JSON at position %d", p.pos)
		}
	}
}

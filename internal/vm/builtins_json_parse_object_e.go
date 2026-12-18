package vm

import (
	"math/bits"
	"unsafe"
)

// JSON.parse's objects past their layouts and its arrays, parseEntries
// first, then parseArray: the layout lock's position PE
// (docs/optimizing.md), which holds them against parseObject (JO) and the
// strings (PS) they run with, so that what grows in the parser's object
// code before it moves none of this. The objects with index keys
// (objectWithIndices) come last, past the hot functions.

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

// parseArray parses an array.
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
		c.marks |= shapeTaken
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

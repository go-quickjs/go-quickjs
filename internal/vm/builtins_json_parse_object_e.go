package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// JSON.parse's objects past their layouts and its arrays, parseEntries
// first, then parseArray: the layout lock's position PE
// (docs/optimizing.md), which holds them against parseObject (JO) and the
// strings (PS) they run with, so that what grows in the parser's object
// code before it moves none of this. The objects with index keys
// (objectWithIndices) come last, past the hot functions.

// parseEntries parses what is left of an object, from the colon after key.
func (p *jsonParser) parseEntries(o Object, rec *jsonRecord, key string) (Value, error) {
	sc := p.rt.heap.OpenHandleScope()
	defer p.rt.heap.CloseHandleScope(sc)
	p.rt.heap.PinValue(Obj(o).HeapValue())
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
		p.rt.objSetOwnRaw(o, atom, v, propDefault)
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
	sc := p.rt.heap.OpenHandleScope()
	defer p.rt.heap.CloseHandleScope(sc)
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
	o := p.rt.newLiteralObject(p.rt.proto.object, ClassObject, 0)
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
// is below recordWordLimit the object is made with room for its names and
// the record's slot, and the record with room for its values alone; else the
// object is made as objectOf makes it, and its record by putIndices.
func (p *jsonParser) objectWithIndices(s *shape, mark, imark int) Object {
	var b uint64
	for _, x := range p.indices[imark:] {
		if x.index >= recordWordLimit {
			o := p.objectOf(s, mark, 1)
			p.putIndices(o, imark)
			return o
		}
		b |= 1 << x.index
	}
	vals := p.scratch[mark:]
	n := len(vals)
	o := p.rt.newShapedLiteral(s, ClassObject, n+1)
	p.rt.heap.ObjSetValn(heap.Ref(o), uint32(n))
	for i, v := range vals {
		p.rt.storeProp(o, int32(i), v)
	}
	if n > linearScanLimit && s.index == nil {
		p.rt.objBuildIndex(o)
	}
	clear(vals)
	p.scratch = p.scratch[:mark]
	p.fillWordRecord(o, b, imark)
	if verifyShapes {
		p.rt.checkShape(o)
	}
	return o
}

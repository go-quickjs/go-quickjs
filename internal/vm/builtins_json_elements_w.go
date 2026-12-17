package vm

import "math"

// JSON.stringify's writing of an object by its layout's jsonLayout:
// writeLayout, with lacksToJSON before it. The file is the layout lock's
// position JW (docs/optimizing.md), which holds writeLayout where the
// encode, encodeObject and jsonLayoutOf it runs with are held, so that
// what changes in builtins_json_elements.go before it moves none of
// this against them.

// lacksToJSON reports whether o is known to have no toJSON, without looking
// one up, which walks its prototypes.
func (r *Runtime) lacksToJSON(o *Object) bool {
	if o.class != ClassObject && o.class != ClassArray {
		return false
	}
	l := r.jsonLayoutOf(o)
	if l == nil {
		return false
	}
	if c := l.cell; c == nil || !c.valid {
		r.lookForToJSON(l, o.shape)
	}
	return !l.asks
}

// writeLayout is writeKeys for an object of a layout with a jsonLayout.
func (e *jsonEncoder) writeLayout(buf []byte, v Value, o *Object, l *jsonLayout) ([]byte, error) {
	if !l.ascii {
		e.rescan = true
	}
	var inner []byte
	if e.indent != "" {
		inner = e.margin(e.depth)
	}
	s := o.shape
	start := len(buf)
	buf = append(buf, '{')
	buf = append(buf, inner...)
	written := false
	if o.flags&objElemRecord != 0 {
		var err error
		// A call of few arguments, out of line, so that the frame of
		// the loop below stays as it is.
		if buf, written, err = e.writeLayoutRecord(buf, o, l); err != nil {
			return buf, err
		}
	}
	from := 0
	for i := range l.keys {
		k := &l.keys[i]
		text := l.text[from:k.end]
		from = int(k.end)
		if err := e.rt.tick(); err != nil {
			return buf, err
		}
		if len(buf) >= e.limit {
			if err := e.charged(len(buf)); err != nil {
				return buf, err
			}
		}
		var val Value
		var err error
		if k.data && o.shape == s {
			val = o.valAt(int(k.slot))
		} else if val, err = e.rt.getProp(o, k.atom, v); err != nil {
			return buf, err
		}
		if e.needsApply(val) {
			if val, err = e.apply(v, k.atom, val); err != nil {
				return buf, err
			}
		}
		// As in writeKeys, a value with no JSON form takes its key back.
		mark := len(buf)
		if inner != nil {
			if written {
				buf = append(buf, ',')
				buf = append(buf, inner...)
			}
			buf = append(buf, text[1:len(text)-1]...)
			buf = append(buf, ": "...)
		} else if written {
			buf = append(buf, text...)
		} else {
			buf = append(buf, text[1:]...)
		}
		var ok bool
		buf, ok, err = e.encode(buf, val)
		if err != nil {
			return buf, err
		}
		if !ok {
			buf = buf[:mark]
			continue
		}
		written = true
	}
	if !written {
		return append(buf[:start], "{}"...), nil
	}
	if inner != nil {
		buf = append(buf, e.margin(e.depth-1)...)
	}
	return append(buf, '}'), nil
}

// writeLayoutRecord is writeLayout's start of o, an object with a record of
// its index keys: the record's indices and values, and whether it wrote any.
// It finds o's value and margin again, which writeLayout has, so that its
// call passes six words where writeRecord's passes eleven.
//
//go:noinline
func (e *jsonEncoder) writeLayoutRecord(buf []byte, o *Object, l *jsonLayout) ([]byte, bool, error) {
	v := Obj(o)
	var inner []byte
	if e.indent != "" {
		inner = e.margin(e.depth)
	}
	if rs := o.shape.recSlot; rs > 0 && inner == nil {
		// The record's place as its layout knows it: a record of one
		// word written from the layout's text at once.
		rv := &o.vals()[rs-1]
		if b := math.Float64bits(rv.num); b>>63 == 0 {
			return e.writeWordRecord(buf, v, o, b, rv.ref, l)
		}
	}
	return e.writeRecord(buf, v, o, inner, l)
}

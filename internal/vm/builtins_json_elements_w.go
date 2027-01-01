package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// JSON.stringify's writing of an object by its layout's jsonLayout:
// writeLayout, with lacksToJSON before it. The file is the layout lock's
// position JW (docs/optimizing.md), which holds writeLayout where the
// encode, encodeObject and jsonLayoutOf it runs with are held, so that
// what changes in builtins_json_elements.go before it moves none of
// this against them.

// lacksToJSON is the jsonLayout of o's layout, if o is known by it to have no
// toJSON, without looking one up, which walks its prototypes; or nil.
func (r *Runtime) lacksToJSON(o Object) *jsonLayout {
	h := r.head(o)
	if c := headClass(h); c != ClassObject && c != ClassArray {
		return nil
	}
	l := r.jsonLayoutOf(o, h)
	if l == nil {
		return nil
	}
	if c := l.cell; c == nil || !c.valid {
		r.lookForToJSON(l, r.headShape(h))
	}
	if l.asks {
		return nil
	}
	return l
}

// writeLayout is writeKeys for an object of a layout with a jsonLayout.
func (e *jsonEncoder) writeLayout(buf []byte, v Value, o Object, l *jsonLayout) ([]byte, error) {
	if !l.ascii {
		e.rescan = true
	}
	var inner []byte
	if e.indent != "" {
		inner = e.margin(e.depth)
	}
	h := e.rt.head(o)
	s := e.rt.headShape(h)
	start := len(buf)
	buf = append(buf, '{')
	buf = append(buf, inner...)
	written := false
	if headFlags(h)&objElemRecord != 0 {
		var err error
		// A call of few arguments, out of line, so that the frame of
		// the loop below stays as it is.
		if buf, written, err = e.writeLayoutRecord(buf, h, o, l); err != nil {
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
		if k.data && e.rt.headShape(h) == s {
			val = e.rt.headVal(h, int32(k.slot))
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
// call passes seven words where writeRecord's passes eleven.
//
//go:noinline
func (e *jsonEncoder) writeLayoutRecord(buf []byte, h *heap.ObjectHeader, o Object, l *jsonLayout) ([]byte, bool, error) {
	v := Obj(o)
	var inner []byte
	if e.indent != "" {
		inner = e.margin(e.depth)
	} else if rs := e.rt.headShape(h).recSlot; rs > 0 {
		ref := e.rt.headVal(h, int32(rs-1)).HeapValue().Ref()
		if ref != heap.RefNull {
			if rw := e.rt.recordWord(ref); rw.Kind == heap.KindRecordWord {
				return e.writeWordRecord(buf, v, o, rw.Mask, ref, l)
			}
		}
	}
	return e.writeRecord(buf, v, o, inner, l)
}

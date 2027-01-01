package vm

import (
	"math"
	"slices"
	"strings"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jsnum"
	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// JSON.stringify and JSON.parse.
//
// These are written against the engine's own value model rather than Go's
// encoding/json, because the two disagree in ways that matter: JavaScript
// distinguishes undefined from null, drops undefined-valued properties,
// preserves property insertion order, and escapes lone surrogates rather than
// replacing them.

// encodeBigIntWrapper is encodeObject for a BigInt's wrapper, which stands
// for the BigInt it wraps, which has no JSON form -- so the wrapper does not
// serialize as an empty object, and stringify throws. It is out of line
// because it always ends in that error: encodeObject, which every object
// written runs, keeps its length with the check for a host's opaque proxies
// (hostNoJSON), and the encoder's code after it keeps its place.
func (e *jsonEncoder) encodeBigIntWrapper(buf []byte, v Value) ([]byte, bool, error) {
	bi, err := e.rt.toBigIntValue(v)
	if err != nil {
		return buf, false, err
	}
	return e.encode(buf, bi)
}

func (r *Runtime) initJSONBuiltins() {
	j := r.newObj(r.proto.object, ClassJSONObject)
	keyOrder[struct{}](r, j, 0, "JSON")
	r.defValue(r.global, "JSON", Obj(j))
	r.defToStringTag(j, "JSON")

	r.defMethod(j, "stringify", 3, func(rt *Runtime, this Value, args []Value) (Value, error) {
		st := rt.jsonCaches()
		enc := st.enc
		st.enc = nil
		if enc == nil {
			enc = new(jsonEncoder)
		}
		sc := rt.openHeld()
		rt.hold(enc)
		v, err := enc.stringify(rt, arg(args, 0), arg(args, 1), arg(args, 2))
		rt.closeHeld(sc)
		enc.finish()
		st.enc = enc
		return v, err
	})

	r.defMethod(j, "parse", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := rt.toString(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		reviver := arg(args, 1)
		// A reviver is told the source text of each primitive it is handed,
		// so the parse keeps a record of it; without one, or with one that
		// cannot see the context it is told it in, there is nothing to keep.
		context := rt.isCallable(reviver) && rt.seesThirdArg(reviver)
		v, rec, err := parseJSONOf[struct{}](rt, s, context)
		if err != nil || !rt.isCallable(reviver) {
			return v, err
		}
		// The reviver walks the result bottom-up, so a nested value is already
		// revived by the time its parent sees it.
		defer rt.closeHeld(rt.openHeld())
		root := rt.newObj(rt.proto.object, ClassObject)
		rt.objSetOwnRaw(root, rt.atoms.intern(""), v, propDefault)
		if rec != nil {
			rt.holdComplete(rec)
		}
		rv := &jsonReviver{fn: reviver, context: context}
		if !context {
			rv.cb = rt.regCallbackOf(reviver, Obj(root))
			if rv.cb != nil {
				defer rv.cb.end()
			}
		}
		return rt.reviveJSON(root, Str(emptyString), rv, rec)
	})

	// JSON.rawJSON makes a value stringify emits as the text it was given,
	// which is what lets a number too precise for a double, or a BigInt, be
	// written into JSON. The text must be one JSON primitive with no space
	// around it.
	r.defMethod(j, "rawJSON", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := rt.toString(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		text := rt.strFlatView(s)
		if text == "" || isJSONSpace(text[0]) || isJSONSpace(text[len(text)-1]) {
			return Undefined, rt.throwSyntaxError("JSON.rawJSON requires text with no space around it")
		}
		if text[0] == '{' || text[0] == '[' {
			return Undefined, rt.throwSyntaxError("JSON.rawJSON requires a primitive, not an object or an array")
		}
		p := &jsonParser{rt: rt, src: text, ask: math.MaxInt}
		if _, err := p.parseValue(); err != nil {
			return Undefined, err
		}
		if p.pos != len(text) {
			return Undefined, rt.throwSyntaxError("unexpected trailing content in JSON at position %d", p.pos)
		}
		o := rt.newObjExt(0, ClassObject, objExtensible)
		rt.objSetData(o, rawJSON{})
		rt.objSetOwnRaw(o, rt.atoms.intern("rawJSON"), Str(s), propEnumerable)
		rt.objClearFlags(o, objExtensible)
		return Obj(o), nil
	})

	r.defMethod(j, "isRawJSON", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return Bool(rt.isRawJSON(arg(args, 0))), nil
	})
}

// rawJSON marks an object JSON.rawJSON made, which is the only thing that
// makes stringify emit its text rather than serialize it. An object that
// merely looks the same is serialized as the object it is.
type rawJSON struct{}

func (r *Runtime) isRawJSON(v Value) bool {
	if !v.IsObject() {
		return false
	}
	_, ok := r.objData(v.Object()).(rawJSON)
	return ok
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// jsonIndent resolves the space argument into the indent string it denotes.
func (r *Runtime) jsonIndent(v Value) (string, error) {
	// A Number or String object stands for the primitive it wraps, which is
	// what makes JSON.stringify(x, null, new Number(2)) indent by two.
	if v.IsObject() {
		switch r.objClass(v.Object()) {
		case ClassNumberWrapper:
			n, err := r.toNumber(v)
			if err != nil {
				return "", err
			}
			v = Float(n)
		case ClassStringWrapper:
			sv, err := r.toString(v)
			if err != nil {
				return "", err
			}
			v = Str(sv)
		}
	}
	switch {
	case v.IsNumber():
		n, err := r.toInteger(v)
		if err != nil {
			return "", err
		}
		if n > 10 {
			n = 10
		}
		if n <= 0 {
			return "", nil
		}
		return strings.Repeat(" ", int(n)), nil
	case v.IsString():
		// Ten code units, not ten bytes: a non-ASCII indent would otherwise be
		// cut in the middle of a character.
		s := v.String()
		if r.strLen(s) > 10 {
			s = r.strSubstring(s, 0, 10)
		}
		return r.strGo(s), nil
	}
	return "", nil
}

type jsonEncoder struct {
	rt     *Runtime
	indent string
	// pad is a newline and the indent as many times as any depth has wanted
	// (margin).
	pad []byte
	// meter charges the text as it is written: an array holding one object
	// many times is written out in full each time.
	meter heldMeter
	// depth is how deeply the walk has descended, which is bounded for the
	// same reason the parser's is: the stack cannot grow for ever, and running
	// out of it would take the host down rather than the script.
	depth int
	// stack is the objects being written, innermost last, the first depth of
	// them, 0 the rest, and deep those past jsonStackScan, which detect the
	// cycles that would otherwise recurse forever.
	stack [jsonStackScan]Object
	deep  map[Object]bool
	// seen has a bit for each object of stack, by its reference, and was, for
	// each, the word its bit is in as it was before: where an object's bit is
	// not set the stack need not be looked through for it (enter).
	seen [jsonSeenWords]uint64
	was  [jsonStackScan]uint64
	// limit is the length of the text at which charged is to be called.
	limit int
	// buf is the buffer kept for the next call, empty.
	buf []byte
	// wide says the text has strings wider than ASCII, and excess by how many
	// bytes the strings are longer than their code units, so that the text's
	// length is known without its being read. A string's own bytes are all
	// that could be: what the walk writes around it is ASCII, and starts and
	// ends the text, which has no surrogate left unpaired to join anything.
	wide   bool
	excess int
	// rescan says the text has what is not counted so: a key, an indent or
	// raw text wider than ASCII.
	rescan bool

	// layouts are the numbers of those of the objects being written whose
	// keys writeLayout reads.
	layouts []uint32

	// met is the object apply gave back last, and metLayout its layout's
	// jsonLayout, or 0: encodeObject comes next, for the same object, and
	// takes both.
	met       Object
	metLayout *jsonLayout

	// replacer is the function form, called for every key.
	replacer Value
	hasFn    bool
	// argv is the arguments of a toJSON or a replacer, which a call copies,
	// as those of Array.prototype.forEach's callback are.
	argv [2]Value
	// allowed is the array form: the property names to keep, in the order they
	// were listed, which becomes the order of the output.
	allowed    []Atom
	hasAllowed bool
}

// traceHeld visits the keys a list of them asks for, which are gathered
// while the list's getters run, and what a cycle is found by: a getter may
// take an object being written out of the one that has it.
func (e *jsonEncoder) traceHeld(v *heap.Visitor) {
	if !v.PassesSeen() { // which frees no atom
		for _, a := range e.allowed {
			v.VisitAtom(uint32(a))
		}
	}
	for _, o := range e.stack[:min(e.depth, jsonStackScan)] {
		visitObjRef(v, o)
	}
	for o := range e.deep {
		visitObjRef(v, o)
	}
	for _, id := range e.layouts {
		if id != 0 {
			v.VisitRecord(heap.RecordShape, id)
		}
	}
}

// stringify is JSON.stringify.
func (e *jsonEncoder) stringify(rt *Runtime, value, replacer, space Value) (Value, error) {
	e.rt, e.meter, e.limit = rt, heldMeter{r: rt}, builderChunk
	e.wide, e.excess = false, 0
	// In this order, which a script can see: a replacer's proxy or getters,
	// then the valueOf of a Number object given as the space.
	if err := e.setReplacer(replacer); err != nil {
		return Undefined, err
	}
	indent, err := rt.jsonIndent(space)
	if err != nil {
		return Undefined, err
	}
	e.indent, e.rescan = indent, !wtf8.IsASCII(indent)
	// The levels the walk enters it leaves as it returns, but for an error,
	// which ends the walk.
	nesting := rt.nesting
	defer func() { rt.nesting = nesting }()
	// The value is presented to the replacer as a property of a wrapper
	// object under the empty key, which is what gives the top-level call a
	// holder to pass along. Nothing else can observe that object, so it is
	// built only when there is a replacer to see it.
	holder := Undefined
	if e.hasFn {
		root := rt.newObj(rt.proto.object, ClassObject)
		rt.objSetOwnRaw(root, rt.atoms.intern(""), value, propDefault)
		holder = Obj(root)
	}
	v, err := e.apply(holder, atomEmpty, value)
	if err != nil {
		return Undefined, err
	}
	buf := e.buf
	if buf == nil {
		buf = make([]byte, 0, 64)
	}
	e.buf = nil
	buf, ok, err := e.encode(buf, v)
	if err != nil {
		return Undefined, err
	}
	if !ok {
		// A value with no JSON form, such as undefined or a function,
		// stringifies to undefined rather than to a string.
		e.buf = buf[:0]
		return Undefined, nil
	}
	// The string is a copy in the engine's heap, and the buffer the next
	// call's, or let go of (finish).
	e.buf = buf[:0]
	if e.rescan || e.wide && e.excess == 0 {
		return rt.builtString(unsafe.String(unsafe.SliceData(buf), len(buf)))
	}
	length := len(buf) - e.excess
	if length > maxStringLength {
		return Undefined, rt.throwStringLength()
	}
	if !e.wide {
		return Str(rt.asciiString(buf)), nil
	}
	out, room := rt.newFlatUTF8(len(buf), length, 0)
	copy(room, buf)
	return Str(out), nil
}

// charged is called as the text reaches limit: what it holds is charged, and
// it may have grown past what a string can be. A few values may have written all of it,
// long strings, which are counted towards the next check for the host's stop.
func (e *jsonEncoder) charged(n int) error {
	if n > 3*maxStringLength {
		return e.rt.throwStringLength()
	}
	if err := e.rt.countMove(n - e.limit + builderChunk); err != nil {
		return err
	}
	e.limit = n + builderChunk
	return e.meter.charge(n)
}

// finish leaves the encoder ready for the next call, holding nothing of this
// one's.
func (e *jsonEncoder) finish() {
	if cap(e.buf) > jsonKeepBytes {
		e.buf = nil
	}
	// What leave has not undone, since an error ended the call.
	clear(e.stack[:min(e.depth, jsonStackScan)])
	clear(e.seen[:])
	e.deep, e.depth = nil, 0
	e.pad, e.indent = e.pad[:0], ""
	e.replacer, e.hasFn, e.allowed, e.hasAllowed = Undefined, false, nil, false
	e.argv = [2]Value{}
	e.met, e.metLayout = 0, nil
	e.meter = heldMeter{}
	e.rt = nil
	e.layouts = e.layouts[:0]
}

// setReplacer resolves the second argument, which is either a function called
// for every key or a list of the keys to keep.
func (e *jsonEncoder) setReplacer(v Value) error {
	if e.rt.isCallable(v) {
		e.replacer, e.hasFn = v, true
		return nil
	}
	isArr, err := e.rt.isArray(v)
	if err != nil {
		return err
	}
	if !isArr {
		return nil
	}
	a, err := e.rt.viewArrayLike(v)
	if err != nil {
		return err
	}
	e.hasAllowed = true
	seen := map[Atom]bool{} // gcroot: the encoder has each name too, and is held
	for i := int64(0); i < a.n; i++ {
		item, err := a.get(e.rt, i)
		if err != nil {
			return err
		}
		// Only strings and numbers name a property here; a Number or String
		// wrapper counts too, which is why the check is on the unwrapped kind.
		if item.IsObject() {
			switch e.rt.objClass(item.Object()) {
			case ClassStringWrapper, ClassNumberWrapper:
				item, err = e.rt.toPrimitive(item, hintString)
				if err != nil {
					return err
				}
			}
		}
		if !item.IsString() && !item.IsNumber() {
			continue
		}
		key, err := e.rt.toPropertyKey(item)
		if err != nil {
			return err
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		e.allowed = append(e.allowed, key)
	}
	return nil
}

// needsApply reports whether apply could do anything to v, which saves
// building the key string for the values it would hand straight back: a
// string, a number, a boolean or null has no toJSON to look up, so only a
// replacer can take an interest in it.
func (e *jsonEncoder) needsApply(v Value) bool {
	return v.IsObject() || v.IsBigInt() || e.hasFn
}

// reviveJSON walks a parsed value bottom-up, handing each entry to the reviver.
//
// A value the reviver returns undefined for is deleted, which is how a reviver
// prunes what it does not want.
//
// Each call is given a context object as well, which holds the source text of
// a primitive the parse produced. A value the reviver has replaced by then --
// by changing a property it has yet to reach -- has no source, since the text
// is not the text of that value.
func (r *Runtime) reviveJSON(holder Object, key Value, reviver *jsonReviver, rec *jsonRecord) (Value, error) {
	val, err := r.getProp(holder, atomEmpty, Obj(holder))
	if err != nil {
		return Undefined, err
	}
	return r.reviveJSONAt(holder, key, val, reviver, rec, 0)
}

// jsonReviver is a reviver as JSON.parse calls it: context says it is
// given the context object, which a reviver that cannot see a third
// argument is not (seesThirdArg), nor has the parse kept records for; cb
// is such a reviver kept ready for its calls (regCallback), or nil; argv
// the list its arguments go in, made once, as the array methods' are.
type jsonReviver struct {
	fn      Value
	context bool
	cb      *regCallback
	argv    [3]Value
}

// seesThirdArg reports whether fn, called with three arguments, may see
// the third: anything but a function of this realm's code that declares
// fewer than three parameters, none of them a rest parameter, and reads
// no arguments object, in a runtime with no debugger, where f.arguments
// reads nothing (Node's quirks), no frame of it is inspected, and nothing
// else reads what a call was passed.
func (r *Runtime) seesThirdArg(fn Value) bool {
	if !fn.IsObject() || r.nodeQuirks || r.debug != nil {
		return true
	}
	fd := r.objFn(fn.Object())
	if fd == nil || fd.native != nil || fd.bound || fd.closure == nil || fd.closure.realm != r.Realm {
		return true
	}
	b := fd.closure.fn
	return b == nil || b.ParamCount >= 3 || b.HasRest || b.UsesArguments || b.ForwardsArguments || b.HasDirectEval
}

// reviveJSONAt is reviveJSON with the depth it has reached, which is bounded
// for the same reason the parser's is (jsonLevelsPerNest), and with val, what holder
// has at key.
func (r *Runtime) reviveJSONAt(holder Object, key, val Value, reviver *jsonReviver, rec *jsonRecord, depth int) (Value, error) {
	if depth%jsonLevelsPerNest == 0 {
		if err := r.nest(); err != nil {
			return Undefined, err
		}
		defer r.unnest()
	}
	var context Object
	if reviver.context {
		context = r.newObj(r.proto.object, ClassObject)
	}
	if rec == nil || !r.SameValue(rec.value, val) {
		rec = nil
	} else if !val.IsObject() {
		r.objSetOwnRaw(context, atomSource, Str(r.newString(r.ownText(rec.source))), propDefault)
	}
	if val.IsObject() {
		o := val.Object()
		isArr, err := r.isArray(val)
		if err != nil {
			return Undefined, err
		}
		if isArr {
			a, err := r.viewArrayLike(val)
			if err != nil {
				return Undefined, err
			}
			for i := int64(0); i < a.n; i++ {
				var child *jsonRecord // gcroot: a part of rec, which the call of JSON.parse holds
				if rec != nil && i < int64(len(rec.elements)) {
					child = rec.elements[i]
				}
				ik := r.indexKey(i)
				el, err := r.getProp(o, ik, val)
				if err != nil {
					return Undefined, err
				}
				el, err = r.reviveJSONAt(o, Str(r.keyText(ik)), el, reviver, child, depth+1)
				if err != nil {
					return Undefined, err
				}
				if err := r.reviveWrite(o, ik, el); err != nil {
					return Undefined, err
				}
			}
		} else {
			// The keys are settled before the walk starts, so a property the
			// reviver deletes is still visited -- and then read through the
			// prototype chain, which is what Get does.
			// Of a layout that objects share, slots has their places in it: while o
			// is of it still, a value is read and put back there.
			var keys []Atom
			var s *shape
			var slots []int32
			if c := r.shapeKeys(o); c != nil {
				keys = c.atoms
				s, slots = r.objShape(o), c.slots
			} else if c := r.reviveRecordKeys(o); c != nil {
				keys = c.atoms
			} else {
				pks, err := r.ownKeysOf(o, false)
				if err != nil {
					return Undefined, err
				}
				pksc := r.heap.OpenHandleScope()
				for _, pk := range pks {
					r.heap.PinAtom(uint32(pk))
				}
				keys = make([]Atom, 0, len(pks))
				for _, pk := range pks {
					if r.atoms.symbol(pk) != 0 {
						continue
					}
					enumerable, err := r.isEnumerable(o, pk)
					if err != nil {
						r.heap.CloseHandleScope(pksc)
						return Undefined, err
					}
					if enumerable {
						keys = append(keys, pk)
					}
				}
				r.heap.CloseHandleScope(pksc)
			}
			sc := r.heap.OpenHandleScope()
			r.heap.PinValue(val.HeapValue())
			for _, pk := range keys {
				r.heap.PinAtom(uint32(pk))
			}
			for j, pk := range keys {
				var child *jsonRecord // gcroot: a part of rec, which the call of JSON.parse holds
				if rec != nil {
					child = rec.entries[pk]
				}
				var el Value
				var err error
				at := -1
				if s != nil && s.keys[slots[j]].flags == propDefault && r.objShape(o) == s {
					at = int(slots[j])
					el = r.objValAt(o, at)
				} else if el, err = r.getProp(o, pk, val); err != nil {
					r.heap.CloseHandleScope(sc)
					return Undefined, err
				}
				el, err = r.reviveJSONAt(o, Str(r.keyText(pk)), el, reviver, child, depth+1)
				if err != nil {
					r.heap.CloseHandleScope(sc)
					return Undefined, err
				}
				if at >= 0 && !el.IsUndefined() && r.objShape(o) == s {
					// To define a property that has every attribute as one that has
					// changes its value alone (reviveWrite).
					if r.objValAt(o, at) != el {
						r.storeProp(o, int32(at), el)
					}
					continue
				}
				if err := r.reviveWrite(o, pk, el); err != nil {
					r.heap.CloseHandleScope(sc)
					return Undefined, err
				}
			}
			r.heap.CloseHandleScope(sc)
		}
	}
	if !reviver.context {
		// A reviver that cannot see the context is given none.
		argv := reviver.argv[:2] // gcroot: the call has them in its frame
		argv[0], argv[1] = key, val
		if cb := reviver.cb; cb != nil {
			return cb.callWith(Obj(holder), argv)
		}
		return r.callDirect(reviver.fn, Obj(holder), argv)
	}
	return r.callDirect(reviver.fn, Obj(holder), []Value{key, val, Obj(context)})
}

// reviveWrite puts back what the reviver returned, or removes the property
// when it returned undefined -- which is how a reviver prunes what it does not
// want.
//
// A refusal is ignored: a property that cannot be redefined simply keeps its
// value. A trap that throws is not, since that is user code failing rather than
// the object declining.
func (r *Runtime) reviveWrite(o Object, key Atom, v Value) error {
	if v.IsUndefined() {
		_, err := r.deleteProp(o, key, false)
		return err
	}
	// What is there already, as the parse left it, takes the value in place:
	// to define a property that has every attribute as one with every
	// attribute changes nothing else, whatever kind of data property it is.
	// An array's dense element has every attribute: one that is frozen, sealed or
	// given others has left for the table.
	if key.IsIndex() && r.objClass(o) == ClassArray {
		if els := r.objElems(o); uint(key.Index()) < uint(len(els)) && !isHole(els[key.Index()]) {
			if els[key.Index()] != v {
				r.objSetElem(o, key.Index(), v)
			}
			return nil
		}
	}
	if r.objClass(o) == ClassObject && !key.IsIndex() {
		if i := r.objFindOwn(o, key); i >= 0 && r.objShape(o).keys[i].flags == propDefault {
			r.objWritten(o, i, v)
			r.storeProp(o, i, v)
			return nil
		}
	}
	_, err := r.defineProperty(o, key, &propDesc{
		value: v, hasValue: true,
		writable: true, hasWritable: true,
		enumerable: true, hasEnumerable: true,
		configurable: true, hasConfigurable: true,
	})
	return err
}

// encode appends v's JSON text to buf and reports whether v has any.
//
// Everything is written into the one buffer the top-level call starts, rather
// than each value building a string its parent then joins: the output of a
// nested structure is the same either way, but the intermediates are not
// allocated.
//
// A value with no JSON form -- undefined, a function, a symbol -- appends
// nothing and reports false, so a caller that has already written a key can
// take it back by truncating to the length it saw.
//
// toJSON and the replacer have already run: apply does both, and does it
// before the value is inspected, so that what they return is what gets
// encoded.
func (e *jsonEncoder) encode(buf []byte, v Value) ([]byte, bool, error) {
	switch v.Kind() {
	case KindNumber:
		n := v.Number()
		// A non-finite number has no JSON form and becomes null.
		if math.Float64bits(n)>>52&0x7FF == 0x7FF {
			return append(buf, "null"...), true, nil
		}
		return jsnum.AppendFloat(buf, n), true, nil
	case KindString:
		return e.appendString(buf, v.String()), true, nil
	case KindNull:
		return append(buf, "null"...), true, nil
	case KindBool:
		if v.BoolValue() {
			return append(buf, "true"...), true, nil
		}
		return append(buf, "false"...), true, nil
	case KindUndefined, KindSymbol:
		return buf, false, nil
	case KindBigInt:
		return buf, false, e.rt.throwTypeError("a BigInt cannot be serialized to JSON")
	}
	return e.encodeObject(buf, v)
}

// appendString writes a string that is a value, whose length it knows: each
// of a string's bytes past its code units stays in the text, but for a lone
// surrogate's, which its escape replaces.
func (e *jsonEncoder) appendString(buf []byte, s String) []byte {
	// The text is read where it lies in the engine's heap, a rope made flat
	// for the next time: nothing here collects.
	if s == 0 {
		return append(buf, `""`...)
	}
	hdr := (*heap.StringHeader)(e.rt.refs.Ptr(heap.Ref(s)))
	if hdr.Kind == heap.KindFlatASCIIString {
		text := unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(hdr), heap.StringHdrSize)), hdr.Length)
		buf, _ = appendJSONString(buf, text, true)
		return buf
	}
	text := e.rt.refs.FlatText(heap.Ref(s))
	if text == "" {
		text = e.rt.strFlatView(s)
	}
	units, _, flags := e.rt.refs.StringMeta(heap.Ref(s))
	if flags&heap.StrFlagASCII != 0 {
		buf, _ = appendJSONString(buf, text, true)
		return buf
	}
	buf, surrogates := appendJSONString(buf, text, false)
	e.wide = true
	e.excess += len(text) - int(units) - 2*surrogates
	return buf
}

// encodeObject is encode for an object.
func (e *jsonEncoder) encodeObject(buf []byte, v Value) ([]byte, bool, error) {
	o := v.Object()
	var l *jsonLayout
	if e.met == o {
		l = e.metLayout
	}
	e.met = 0
	h := e.rt.head(o)
	cls := headClass(h)
	plain := cls == ClassObject && headFlags(h)&objHasExt == 0
	if !plain && cls != ClassArray {
		if buf, ok, err, done := e.encodeExotic(buf, v, o, h); done {
			return buf, ok, err
		}
	}
	if e.enter(o) {
		return buf, false, e.rt.throwTypeError("converting a circular structure to JSON")
	}
	// The walk's levels are bounded as the parser's are (jsonLevelsPerNest).
	if (e.depth-1)%jsonLevelsPerNest == 0 {
		if err := e.rt.nest(); err != nil {
			return buf, false, err
		}
	}
	var err error
	isArr := cls == ClassArray
	if cls == ClassProxy {
		if isArr, err = e.rt.isArrayOfProxy(o); err != nil {
			return buf, false, err
		}
	}
	switch {
	case isArr:
		buf, err = e.encodeElements(buf, v, o)
	case plain && !e.hasAllowed:
		if l == nil {
			l = e.rt.jsonLayoutOf(o, h)
		}
		if l != nil && l.ordinary {
			// The layout's keys are read after what a value's getter or
			// toJSON runs, which may give o another and drop this one.
			e.layouts = append(e.layouts, h.Aux32)
			buf, err = e.writeLayout(buf, v, o, l)
			e.layouts = e.layouts[:len(e.layouts)-1]
			break
		}
		fallthrough
	default:
		buf, err = e.encodeProps(buf, v, o)
	}
	if err != nil {
		// stringify undoes the rest: this call is over.
		return buf, false, err
	}
	e.leave(o)
	if e.depth%jsonLevelsPerNest == 0 {
		e.rt.unnest()
	}
	return buf, true, nil
}

// encodeExotic is encodeObject's start for an object that is neither a plain
// one nor an array: it writes what stands for a primitive or has no JSON form,
// and says in done whether that was all of it.
func (e *jsonEncoder) encodeExotic(buf []byte, v Value, o Object, h *heap.ObjectHeader) (_ []byte, ok bool, err error, done bool) {
	cls := headClass(h)
	switch cls {
	case ClassObject:
		// What JSON.rawJSON made is its text, and is written as it is.
		if headFlags(h)&objHasExt != 0 && e.rt.isRawJSON(v) {
			text, err := e.rt.getValueProp(v, e.rt.atoms.intern("rawJSON"))
			if err != nil {
				return buf, false, err, true
			}
			s := e.rt.strFlatView(text.String())
			if !wtf8.IsASCII(s) {
				e.rescan = true
			}
			return append(buf, s...), true, nil, true
		}
	// A wrapper object stands for its primitive, which is what makes
	// JSON.stringify(new Number(1)) produce 1 rather than {}.
	case ClassNumberWrapper:
		n, err := e.rt.toNumber(v)
		if err != nil {
			return buf, false, err, true
		}
		buf, ok, err = e.encode(buf, Float(n))
		return buf, ok, err, true
	case ClassStringWrapper:
		sv, err := e.rt.toString(v)
		if err != nil {
			return buf, false, err, true
		}
		buf, ok, err = e.encode(buf, Str(sv))
		return buf, ok, err, true
	case ClassBooleanWrapper:
		b, _ := e.rt.objData(o).(bool)
		buf, ok, err = e.encode(buf, Bool(b))
		return buf, ok, err, true
	case ClassBigIntWrapper:
		buf, ok, err = e.encodeBigIntWrapper(buf, v)
		return buf, ok, err, true
	}

	if cls == ClassFunction || cls == ClassProxy && (e.rt.objIsCallable(o) || hostNoJSON(e.rt, o)) {
		return buf, false, nil, true
	}
	return buf, false, nil, false
}

// jsonStackScan is how many of the objects being written are compared with
// each object met. Real documents nest less, and for one that does not the
// rest are in a map.
const jsonStackScan = 64

// jsonSeenWords is the words of jsonEncoder's seen, whose 512 bits are eight for
// each object of a full stack.
const jsonSeenWords = 8

// jsonSeen is where o's bit is in seen.
func jsonSeen(o Object) (word int, bit uint64) {
	h := uint32(o) * 0x9E3779B1
	return int(h >> 29), 1 << (h >> 23 & 63)
}

// enter has o be written, a level further down, or reports that it is under way
// already: a cycle. Most objects are told apart from all those under way by one
// bit; a look through these for each had made the walk of a deep document
// quadratic in its depth.
func (e *jsonEncoder) enter(o Object) (cycle bool) {
	n := uint(e.depth)
	if n >= jsonStackScan {
		return e.enterDeep(o)
	}
	w, bit := jsonSeen(o)
	seen := &e.seen[w&(jsonSeenWords-1)]
	was := *seen
	if was&bit != 0 && slices.Contains(e.stack[:n], o) {
		return true
	}
	e.stack[n], e.was[n], *seen = o, was, was|bit
	e.depth = int(n) + 1
	return false
}

// enterDeep is enter past the objects stack has room for.
func (e *jsonEncoder) enterDeep(o Object) (cycle bool) {
	w, bit := jsonSeen(o)
	if e.seen[w&(jsonSeenWords-1)]&bit != 0 && slices.Contains(e.stack[:], o) || e.deep[o] {
		return true
	}
	if e.deep == nil {
		e.deep = map[Object]bool{}
	}
	e.deep[o] = true
	e.depth++
	return false
}

// leave ends what enter began.
func (e *jsonEncoder) leave(o Object) {
	n := uint(e.depth - 1)
	e.depth = int(n)
	if n < jsonStackScan {
		w, _ := jsonSeen(o)
		e.seen[w&(jsonSeenWords-1)] = e.was[n]
		e.stack[n] = 0
		return
	}
	delete(e.deep, o)
}

// margin is a newline and the indent of the object or array at depth levels,
// the last byte of which is written first: what comes before a line of it.
func (e *jsonEncoder) margin(depth int) []byte {
	n := 1 + depth*len(e.indent)
	for len(e.pad) < n {
		if len(e.pad) == 0 {
			e.pad = append(e.pad, '\n')
		}
		e.pad = append(e.pad, e.indent...)
	}
	return e.pad[:n]
}

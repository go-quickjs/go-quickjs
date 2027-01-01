package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// Structured serialization, as HTML defines it for postMessage and
// structuredClone.
//
// A value is serialized into a form that belongs to no runtime -- Go strings,
// numbers and byte slices, with every object a node that others refer to by
// index, so that cycles and shared references come out as they went in -- and
// deserialized in any runtime, the one it came from or another on another
// goroutine. What the engine knows of an object is read from its internal
// slots rather than guessed from what it says about itself, so a plain object
// that calls itself a Date is cloned as the plain object it is.
//
// The host's own objects -- a MessagePort, a DOMException -- are the host's to
// serialize, through a Codec.

// Serialized is a value serialized to be deserialized elsewhere, once.
type Serialized struct {
	nodes []snode
	root  int
}

// Copy is another serialization of the same value, which can be deserialized
// as this one can, once: deserializing moves an ArrayBuffer's bytes, and a
// value sent to many -- a broadcast -- is serialized once and copied for each.
// A transferred buffer's bytes are copied like any other's; a shared memory
// is shared, as it is.
func (s *Serialized) Copy() *Serialized {
	out := &Serialized{nodes: make([]snode, len(s.nodes)), root: s.root}
	for i, n := range s.nodes {
		if n.bytes != nil {
			n.bytes = append([]byte(nil), n.bytes...)
		}
		out.nodes[i] = n
	}
	return out
}

// DataCloneError is a value that cannot be serialized, with V8's message for
// it. The host turns it into the DOMException it is.
type DataCloneError struct{ Message string }

// CloneBrand says how a host's object clones. It is kept as the internal
// slot of an ordinary object, which has none of its own.
type CloneBrand uint8

const (
	// CloneHost is asked of the host's codec, whatever its prototype.
	CloneHost CloneBrand = iota + 1
	// CloneOpaque clones as an empty object: its state is not in its
	// properties.
	CloneOpaque
	// CloneUnsupported cannot be cloned.
	CloneUnsupported
	// CloneNeedsTransfer can only be transferred, as a stream is.
	CloneNeedsTransfer
)

// SetCloneBrand brands an ordinary object with how it clones. It reports
// false for any other.
func (r *Runtime) SetCloneBrand(v Value, b CloneBrand) bool {
	if !v.IsObject() {
		return false
	}
	o := v.Object()
	if r.objClass(o) != ClassObject || r.objData(o) != nil {
		return false
	}
	// The brand is a private property, as a WeakMap's entries are: an
	// ordinary object made without side fields has nowhere else for it,
	// and no script sees one.
	r.objSetOwnRaw(o, atomCloneBrand, Int(int(b)), propPrivate)
	return true
}

// cloneBrand is the brand SetCloneBrand gave o, if it gave one.
func (r *Runtime) cloneBrand(o Object) (CloneBrand, bool) {
	if r.objValn(o) == 0 {
		return 0, false
	}
	if p := r.objGetOwn(o, atomCloneBrand); p.ok() {
		return CloneBrand(p.value().Number()), true
	}
	return 0, false
}

func (e *DataCloneError) Error() string { return e.Message }

// Codec lets the host serialize objects of its own.
type Codec struct {
	// Serialize returns a token for a host object that can be cloned, and
	// whether v is one. It is asked about errors and about objects whose
	// prototype is not Object.prototype, which is what a host's own objects
	// are, and never about an object literal.
	Serialize func(v Value) (token any, ok bool, err error)
	// Transfer returns a token for a host object in the transfer list, and
	// whether v is one that can be transferred. It is asked about each entry
	// once, and turns down one listed twice.
	Transfer func(v Value) (token any, ok bool, err error)
	// Revive makes the host object a token stands for.
	Revive func(token any) (Value, error)
}

type snodeKind uint8

const (
	snPrimitive snodeKind = iota
	snObject
	snArray
	snBooleanObject
	snNumberObject
	snStringObject
	snBigIntObject
	snDate
	snRegExp
	snMap
	snSet
	snArrayBuffer
	snSharedArrayBuffer
	snView
	snError
	snHost
)

// snode is one serialized value.
type snode struct {
	kind snodeKind
	// prim is a primitive's kind, and num, str and big its value -- also a
	// wrapper's, a Date's time, a RegExp's source.
	prim Kind
	num  float64
	str  string
	flag string
	// bigNeg and bigWords hold a serialized BigInt's sign and 64-bit magnitude
	// limbs, completely independent of any runtime's engine heap.
	bigNeg   bool
	bigWords []uint64
	// props are an object's or an array's enumerable string-keyed
	// properties, and length an array's length.
	props  []sprop
	length uint32
	// items are a Map's keys and values in turn, or a Set's values.
	items []int
	// bytes are an ArrayBuffer's, moved rather than copied when it was
	// transferred; resizable and max are its growth.
	bytes     []byte
	resizable bool
	max       int64
	mem       *SharedMemory
	// A view's buffer, element type (or a DataView), offset, length, and
	// whether it tracks a resizable buffer's length.
	buffer   int
	elem     elemType
	dataView bool
	offset   int
	count    int
	tracking bool
	// An error's kind, and which of message, stack and cause it has; the
	// cause is items[0].
	errKind              errorKind
	hasMessage, hasStack bool
	stack                string
	hasCause             bool
	// token is a host object's.
	token any
}

type sprop struct {
	key string
	val int
}

// serializer is one serialization in progress.
type serializer struct {
	r      *Runtime
	codec  *Codec
	out    *Serialized
	memory map[Object]int
	met    []Object // what memory was given since the last collection
	depth  int
}

// meet notes that o is the node i.
func (s *serializer) meet(o Object, i int) {
	s.memory[o] = i
	s.met = append(s.met, o)
}

// traceHeld visits the objects met: a getter may drop one, and another made
// in its memory would be taken for it.
func (s *serializer) traceHeld(v *heap.Visitor) {
	if v.PassesSeen() {
		for _, o := range s.met {
			visitObjRef(v, o)
		}
	} else {
		for o := range s.memory {
			visitObjRef(v, o)
		}
	}
	if v.Sweeps() {
		s.met = s.met[:0]
	}
}

// maxCloneDepth bounds how deeply nested a serialized value may be, which the
// recursion that walks it would otherwise not.
const maxCloneDepth = 10000

// Serialize serializes v, transferring what transfer lists: an ArrayBuffer's
// bytes move, and it is detached; a host object is the codec's to transfer.
// A value that cannot be serialized is a *DataCloneError.
func (r *Runtime) Serialize(v Value, transfer []Value, codec *Codec) (*Serialized, error) {
	defer r.hostLeave(r.hostEnter())
	s := &serializer{r: r, codec: codec, out: &Serialized{}, memory: map[Object]int{}}
	sc := r.openHeld()
	defer r.closeHeld(sc)
	r.hold(s)
	r.holdValues(transfer) // the codec may run code of the host's for one before the rest are met
	var buffers []Object   // gcroot: each is met
	for _, t := range transfer {
		if !t.IsObject() {
			return nil, &DataCloneError{"Found invalid value in transferList."}
		}
		o := t.Object()
		if b, ok := r.objData(o).(*arrayBufferData); ok && r.objClass(o) == ClassArrayBuffer && !b.shared {
			if _, dup := s.memory[o]; dup {
				return nil, &DataCloneError{"Transfer list contains duplicate ArrayBuffer"}
			}
			if b.detached || b.immutable || b.external {
				return nil, &DataCloneError{"Cannot transfer object of unsupported type."}
			}
			s.meet(o, s.add(snode{kind: snArrayBuffer}))
			buffers = append(buffers, o)
			continue
		}
		if codec != nil && codec.Transfer != nil {
			token, ok, err := codec.Transfer(t)
			if err != nil {
				return nil, err
			}
			if ok {
				s.meet(o, s.add(snode{kind: snHost, token: token}))
				continue
			}
		}
		return nil, &DataCloneError{"Found invalid value in transferList."}
	}
	root, err := s.value(v)
	if err != nil {
		return nil, err
	}
	s.out.root = root
	// Only once everything is serialized are the buffers taken: a failure
	// leaves them where they were.
	for _, o := range buffers {
		b := r.objData(o).(*arrayBufferData)
		n := &s.out.nodes[s.memory[o]]
		n.bytes, n.resizable, n.max = b.bytes, b.resizable, b.maxByteLength
		b.bytes, b.detached = nil, true
		s.r.bufferChanged(o, b)
	}
	return s.out, nil
}

func (s *serializer) add(n snode) int {
	s.out.nodes = append(s.out.nodes, n)
	return len(s.out.nodes) - 1
}

func (s *serializer) value(v Value) (int, error) {
	switch v.Kind() {
	case KindUndefined, KindNull, KindBool, KindNumber:
		return s.add(snode{prim: v.Kind(), num: v.Number(), str: boolString(v)}), nil
	case KindString:
		return s.add(snode{prim: KindString, str: s.r.strGo(v.String())}), nil
	case KindBigInt:
		neg, words := s.r.cloneBigIntParts(v)
		return s.add(snode{prim: KindBigInt, bigNeg: neg, bigWords: words}), nil
	case KindSymbol:
		return 0, &DataCloneError{s.r.symbolString(v.Symbol()) + " could not be cloned."}
	}
	o := v.Object()
	if i, ok := s.memory[o]; ok {
		return i, nil
	}
	if s.depth >= maxCloneDepth {
		return 0, s.r.throwRangeError("maximum call stack size exceeded")
	}
	s.depth++
	defer func() { s.depth-- }()

	if p := s.r.proxyOf(o); p != nil {
		if p.target != 0 && s.r.objClass(p.target) == ClassArray {
			return 0, &DataCloneError{"[object Array] could not be cloned."}
		}
		// A proxy of a function is named by the function, as V8 names it.
		for t := p.target; t != 0; {
			if tp := s.r.proxyOf(t); tp != nil {
				t = tp.target
				continue
			}
			if s.r.objIsCallable(t) {
				return 0, &DataCloneError{s.r.functionText(t) + " could not be cloned."}
			}
			// Any other is named by the object it stands for.
			return 0, &DataCloneError{hostDescribeTarget(s.r, t) + " could not be cloned."}
		}
		return 0, &DataCloneError{"#<Object> could not be cloned."}
	}
	if s.r.objIsCallable(o) {
		return 0, &DataCloneError{s.r.functionText(o) + " could not be cloned."}
	}
	// A host object is branded with how it clones, which its prototype --
	// that a script may change -- cannot say.
	brand, branded := s.r.cloneBrand(o)
	if branded && s.r.objClass(o) == ClassObject {
		switch brand {
		case CloneUnsupported:
			return 0, &DataCloneError{"Cannot clone object of unsupported type."}
		case CloneNeedsTransfer:
			return 0, &DataCloneError{"Object that needs transfer was found in message but not listed in transferList"}
		case CloneOpaque:
			// Its state is its own, and none of it is cloned.
			i := s.add(snode{kind: snObject})
			s.meet(o, i)
			return i, nil
		}
	}
	// A host package's object that says how it clones is cloned so, and one
	// that says it cannot be is refused, before the host's codec is asked.
	if hc, ok := s.r.objData(o).(HostCloneable); ok && s.r.objClass(o) == ClassObject {
		token, ok := hc.CloneToken()
		if !ok {
			return 0, s.uncloneable(o)
		}
		i := s.add(snode{kind: snHost, token: token})
		s.meet(o, i)
		return i, nil
	}
	if s.codec != nil && s.codec.Serialize != nil && (branded ||
		s.r.objClass(o) == ClassError || s.r.objClass(o) == ClassObject && s.r.objProto(o) != s.r.proto.object && s.r.objProto(o) != 0) {
		token, ok, err := s.codec.Serialize(v)
		if err != nil {
			return 0, err
		}
		if ok {
			i := s.add(snode{kind: snHost, token: token})
			s.meet(o, i)
			return i, nil
		}
	}
	if branded && s.r.objClass(o) == ClassObject {
		// A host object its host did not serialize has nothing else to it.
		return 0, &DataCloneError{"Cannot clone object of unsupported type."}
	}

	i := s.add(snode{})
	s.meet(o, i)
	n := snode{}
	switch s.r.objClass(o) {
	case ClassBooleanWrapper, ClassNumberWrapper, ClassStringWrapper, ClassBigIntWrapper:
		prim := s.r.primitiveOf(o)
		n.kind = map[Class]snodeKind{
			ClassBooleanWrapper: snBooleanObject, ClassNumberWrapper: snNumberObject,
			ClassStringWrapper: snStringObject, ClassBigIntWrapper: snBigIntObject,
		}[s.r.objClass(o)]
		n.prim, n.num, n.str = prim.Kind(), prim.Number(), boolString(prim)
		switch prim.Kind() {
		case KindString:
			n.str = s.r.strGo(prim.String())
		case KindBigInt:
			n.bigNeg, n.bigWords = s.r.cloneBigIntParts(prim)
		}
	case ClassSymbolWrapper:
		return 0, &DataCloneError{"[object Symbol] could not be cloned."}
	case ClassDate:
		n.kind = snDate
		d := s.r.inlineDate(o)
		if d == nil {
			return 0, s.uncloneable(o)
		}
		n.num = d.Value()
	case ClassRegExp:
		d, ok := s.r.objData(o).(*regexpData)
		if !ok {
			return 0, s.uncloneable(o)
		}
		n.kind, n.str, n.flag = snRegExp, d.re.Source(), d.re.Flags().String()
	case ClassArrayBuffer:
		b, ok := s.r.objData(o).(*arrayBufferData)
		if !ok {
			return 0, s.uncloneable(o)
		}
		if b.block != nil {
			mem, _, err := s.r.SharedMemoryOf(v)
			if err != nil {
				return 0, &DataCloneError{err.Error()}
			}
			n.kind, n.mem = snSharedArrayBuffer, mem
			break
		}
		if b.detached {
			return 0, &DataCloneError{"An ArrayBuffer is detached and could not be cloned."}
		}
		n.kind = snArrayBuffer
		n.bytes = append([]byte(nil), b.bytes...)
		n.resizable, n.max = b.resizable, b.maxByteLength
	case ClassTypedArray, ClassDataView:
		var buf Object
		switch d := s.r.objData(o).(type) {
		case *typedArrayData:
			buf, n.elem, n.offset, n.count, n.tracking = d.buffer, d.kind, d.byteOffset, d.fixedLength, d.tracking
		case *dataViewData:
			buf, n.dataView, n.offset, n.count, n.tracking = d.buffer, true, d.byteOffset, d.byteLength, d.tracking
		default:
			return 0, s.uncloneable(o)
		}
		if b, ok := s.r.objData(buf).(*arrayBufferData); ok && b.detached {
			return 0, &DataCloneError{"An ArrayBuffer is detached and could not be cloned."}
		}
		// A view its buffer has shrunk out from under is refused, as V8
		// refuses it, rather than cloned out of bounds.
		switch d := s.r.objData(o).(type) {
		case *typedArrayData:
			if d.outOfBounds() {
				return 0, s.uncloneable(o)
			}
		case *dataViewData:
			if d.outOfBounds() {
				return 0, s.uncloneable(o)
			}
		}
		n.kind = snView
		bi, err := s.value(Obj(buf))
		if err != nil {
			return 0, err
		}
		n.buffer = bi
	case ClassMap, ClassSet:
		m, ok := s.r.objData(o).(*jsMap)
		if !ok {
			return 0, s.uncloneable(o)
		}
		// The entries are copied first: serializing one may run a getter
		// that changes the collection.
		sc := s.r.heap.OpenHandleScope()
		defer s.r.heap.CloseHandleScope(sc)
		var entries []mapEntry // gcroot: each is pinned
		for i := 0; i < m.entriesLen; i++ {
			if !m.entryDeleted(i) {
				s.r.heap.PinValue(m.entryKey(i).HeapValue())
				s.r.heap.PinValue(m.entryVal(i).HeapValue())
				entries = append(entries, mapEntry{key: m.entryKey(i), value: m.entryVal(i)})
			}
		}
		n.kind = snMap
		if s.r.objClass(o) == ClassSet {
			n.kind = snSet
		}
		for _, e := range entries {
			k, err := s.value(e.key)
			if err != nil {
				return 0, err
			}
			n.items = append(n.items, k)
			if s.r.objClass(o) == ClassMap {
				val, err := s.value(e.value)
				if err != nil {
					return 0, err
				}
				n.items = append(n.items, val)
			}
		}
	case ClassError:
		if err := s.errorNode(o, &n); err != nil {
			return 0, err
		}
	case ClassArray:
		n.kind = snArray
		l, err := s.r.getProp(o, atomLength, v)
		if err != nil {
			return 0, err
		}
		length, err := s.r.toUint32(l)
		if err != nil {
			return 0, err
		}
		n.length = length
		if n.props, err = s.properties(o); err != nil {
			return 0, err
		}
	case ClassObject, ClassMathObject, ClassJSONObject:
		// Math and JSON are ordinary objects, as far as a clone can tell.
		if s.r.objClass(o) == ClassObject && s.r.objData(o) != nil && !branded {
			return 0, s.uncloneable(o)
		}
		n.kind = snObject
		var err error
		if n.props, err = s.properties(o); err != nil {
			return 0, err
		}
	default:
		return 0, s.uncloneable(o)
	}
	s.out.nodes[i] = n
	return i, nil
}

// uncloneable is the DataCloneError for an object with internal slots
// nothing knows how to serialize, named as V8 names it.
func (s *serializer) uncloneable(o Object) error {
	return &DataCloneError{s.r.describeReceiver(o) + " could not be cloned."}
}

// describeReceiver names an object as V8 does where it may run no code: by
// its constructor, "#<Promise>", when it would be converted to a string by
// Object.prototype.toString, and otherwise as that would, "[object
// Generator]" -- in both cases reading data properties only.
func (r *Runtime) describeReceiver(o Object) string {
	data := func(key Atom) Value {
		for p := o; p != 0; p = r.objProto(p) {
			if r.proxyOf(p) != nil {
				return Undefined
			}
			if d := r.objGetOwnVisible(p, key); d.ok() {
				if d.isAccessor() {
					return Undefined
				}
				return d.value()
			}
		}
		return Undefined
	}
	if ts := data(r.atoms.intern("toString")); ts.IsObject() && ts.Object() == r.objectToStringFn {
		// The constructor's own name, as it was made, whatever its name
		// property now says.
		if c := data(atomConstructor); c.IsObject() {
			if fd := r.objFn(c.Object()); fd != nil && fd.name.text() != "" {
				return "#<" + fd.name.text() + ">"
			}
		}
	}
	tag, err := r.builtinTag(o)
	if err != nil {
		tag = "Object"
	}
	if t := data(r.atoms.internSymbol(r.wellKnown.toStringTag)); t.IsString() {
		tag = r.strGo(t.String())
	}
	return "[object " + tag + "]"
}

// properties serializes an object's own enumerable string-keyed properties,
// each read as a script would read it.
func (s *serializer) properties(o Object) ([]sprop, error) {
	keys, err := s.r.ownKeysOf(o, false)
	if err != nil {
		return nil, err
	}
	sc := s.r.heap.OpenHandleScope()
	defer s.r.heap.CloseHandleScope(sc)
	s.r.pinKeys(keys)
	// Which keys are enumerable is settled once, before any is read, as
	// EnumerableOwnProperties settles it: a getter that makes a later key
	// non-enumerable does not take it out.
	var enumerable []Atom
	for _, k := range keys {
		e, err := s.r.isEnumerable(o, k)
		if err != nil {
			return nil, err
		}
		if e {
			enumerable = append(enumerable, k)
		}
	}
	var props []sprop
	for _, k := range enumerable {
		// A getter run for an earlier property may have removed this one.
		if !s.r.hasOwnProp(o, k) {
			continue
		}
		v, err := s.r.getProp(o, k, Obj(o))
		if err != nil {
			return nil, err
		}
		vi, err := s.value(v)
		if err != nil {
			return nil, err
		}
		props = append(props, sprop{key: s.r.atoms.name(k), val: vi})
	}
	return props, nil
}

// clonedErrorKinds are the errors a clone keeps the kind of; any other is an
// Error.
var clonedErrorKinds = map[string]errorKind{
	"Error": errError, "EvalError": errEval, "RangeError": errRange,
	"ReferenceError": errReference, "SyntaxError": errSyntax,
	"TypeError": errType, "URIError": errURI,
}

// errorNode serializes an error: its kind as its name says, and its message,
// stack and cause.
func (s *serializer) errorNode(o Object, n *snode) error {
	n.kind = snError
	this := Obj(o)
	name, err := s.r.getProp(o, atomName, this)
	if err != nil {
		return err
	}
	if name.IsString() {
		n.errKind = clonedErrorKinds[s.r.strGo(name.String())]
	}
	if p := s.r.objGetOwn(o, atomMessage); p.ok() && !p.isAccessor() {
		msg, err := s.r.toString(p.value())
		if err != nil {
			return err
		}
		n.hasMessage, n.str = true, s.r.strGo(msg)
	}
	stack, err := s.r.getProp(o, atomStack, this)
	if err != nil {
		return err
	}
	if stack.IsString() {
		n.hasStack, n.stack = true, s.r.strGo(stack.String())
	}
	causeKey := s.r.atoms.intern("cause")
	if p := s.r.objGetOwn(o, causeKey); p.ok() && !p.isAccessor() {
		ci, err := s.value(p.value())
		if err != nil {
			return err
		}
		n.hasCause, n.items = true, []int{ci}
	}
	return nil
}

func boolString(v Value) string {
	if v.Kind() == KindBool && v.BoolValue() {
		return "true"
	}
	return ""
}

// --- Deserializing -------------------------------------------------------------

// deserializer is one deserialization in progress.
type deserializer struct {
	r     *Runtime
	codec *Codec
	in    *Serialized
	made  []Value
	done  []bool
}

// Deserialize makes in this runtime, in the realm running now, the value s
// holds. A serialized value is deserialized once: the bytes of a transferred
// buffer go with it.
func (r *Runtime) Deserialize(s *Serialized, codec *Codec) (Value, error) {
	defer r.hostLeave(r.hostEnter())
	d := &deserializer{r: r, codec: codec, in: s, made: make([]Value, len(s.nodes)), done: make([]bool, len(s.nodes))}
	defer r.closeHeld(r.openHeld())
	r.HoldValues(d.made) // while the codec runs the host's code
	return d.value(s.root)
}

func (d *deserializer) value(i int) (Value, error) {
	if d.done[i] {
		return d.made[i], nil
	}
	n := &d.in.nodes[i]
	r := d.r
	var o Object
	switch n.kind {
	case snPrimitive:
		v := primitiveValue(r, n)
		d.made[i], d.done[i] = v, true
		return v, nil
	case snBooleanObject, snNumberObject, snStringObject, snBigIntObject:
		w, err := r.toObject(primitiveValue(r, n))
		if err != nil {
			return Undefined, err
		}
		o = w
	case snDate:
		o = r.newDateObjectAt(r.proto.date, n.num)
	case snRegExp:
		v, err := r.newRegExp(n.str, n.flag)
		if err != nil {
			return Undefined, err
		}
		o = v.Object()
	case snArrayBuffer:
		o = d.r.newObj(r.arrayBufferProto, ClassArrayBuffer)
		bytes := n.bytes
		if bytes == nil {
			bytes = []byte{}
		}
		d.r.objSetData(o, &arrayBufferData{bytes: bytes, resizable: n.resizable, maxByteLength: n.max})
		// Moved bytes belong to this buffer now, and nothing else.
		n.bytes = nil
	case snSharedArrayBuffer:
		if r.nodeQuirks && n.mem.host != nil && n.mem.max >= 0 {
			// With Node's quirks, a growable buffer over memory a host owns
			// -- a WebAssembly memory's toResizableBuffer() -- is refused.
			return Undefined, r.throwError(errError, "Unable to deserialize cloned data.")
		}
		o = r.NewSharedArrayBuffer(n.mem).Object()
	case snHost:
		if t, ok := n.token.(HostCloneToken); ok {
			v, err := t.Revive(r)
			if err != nil {
				return Undefined, err
			}
			d.made[i], d.done[i] = v, true
			return v, nil
		}
		if d.codec == nil || d.codec.Revive == nil {
			return Undefined, &DataCloneError{"the value cannot be deserialized here"}
		}
		v, err := d.codec.Revive(n.token)
		if err != nil {
			return Undefined, err
		}
		d.made[i], d.done[i] = v, true
		return v, nil
	case snView:
		bv, err := d.value(n.buffer)
		if err != nil {
			return Undefined, err
		}
		buf := bv.Object()
		if n.dataView {
			o = d.r.newObj(r.intrinsicNamed("DataView"), ClassDataView)
			d.r.objSetData(o, &dataViewData{rt: d.r, buffer: buf, byteOffset: n.offset, byteLength: n.count, tracking: n.tracking})
		} else {
			o = d.r.newViewOf(r.typedArrayProtos[n.elem], &typedArrayData{buffer: buf, kind: n.elem, byteOffset: n.offset, fixedLength: n.count, tracking: n.tracking})
		}
	case snError:
		o = d.r.newErrorObject(r.proto.nativeErrors[n.errKind])
		if n.hasStack {
			d.r.objSetOwnRaw(o, atomStack, Str(d.r.newString(n.stack)), propWritable|propConfigurable)
		}
		if n.hasMessage {
			d.r.objSetOwnRaw(o, atomMessage, Str(d.r.newString(r.ownText(n.str))), propWritable|propConfigurable)
		}
	case snMap:
		o = d.r.newObj(r.proto.mapProto, ClassMap)
		d.r.objSetData(o, newJSMap(d.r))
	case snSet:
		o = d.r.newObj(r.proto.setProto, ClassSet)
		d.r.objSetData(o, newJSMap(d.r))
	case snArray:
		o = r.newArrayOfLength(0)
	default:
		o = d.r.newObj(r.proto.object, ClassObject)
	}
	d.made[i], d.done[i] = Obj(o), true

	// What an object holds is made once the object is, so that a cycle back
	// to it finds it.
	switch n.kind {
	case snError:
		if n.hasCause {
			c, err := d.value(n.items[0])
			if err != nil {
				return Undefined, err
			}
			d.r.objSetOwnRaw(o, r.atoms.intern("cause"), c, propWritable|propConfigurable)
		}
	case snMap, snSet:
		m := d.r.objData(o).(*jsMap)
		step := 1
		if n.kind == snMap {
			step = 2
		}
		for j := 0; j < len(n.items); j += step {
			k, err := d.value(n.items[j])
			if err != nil {
				return Undefined, err
			}
			v := k
			if step == 2 {
				if v, err = d.value(n.items[j+1]); err != nil {
					return Undefined, err
				}
			}
			if m.set(r, k, v); r.stopped != nil {
				return Undefined, r.stopped
			}
		}
	case snArray:
		if _, err := r.setProp(o, atomLength, Float(float64(n.length)), Obj(o), true); err != nil {
			return Undefined, err
		}
		fallthrough
	case snObject:
		for _, p := range n.props {
			v, err := d.value(p.val)
			if err != nil {
				return Undefined, err
			}
			if err := r.createDataProperty(o, r.atoms.intern(p.key), v, propDefault); err != nil {
				return Undefined, err
			}
		}
	}
	return Obj(o), nil
}

// primitiveValue is the primitive a node holds.
func primitiveValue(r *Runtime, n *snode) Value {
	switch n.prim {
	case KindUndefined:
		return Undefined
	case KindNull:
		return Null
	case KindBool:
		return Bool(n.str == "true")
	case KindNumber:
		return Float(n.num)
	case KindString:
		return Str(r.newString(r.ownText(n.str)))
	case KindBigInt:
		return r.restoreBigIntParts(n.bigNeg, n.bigWords)
	}
	return Undefined
}

func (r *Runtime) cloneBigIntParts(v Value) (bool, []uint64) {
	if v.isShortBig() {
		neg, mag := v.shortBigParts()
		if mag == 0 {
			return false, nil
		}
		return neg, []uint64{mag}
	}
	neg, src := r.heap.HeapBigIntParts(heap.Ref(v.heapBigInt()))
	out := make([]uint64, len(src))
	copy(out, src)
	return neg, out
}

func (r *Runtime) restoreBigIntParts(neg bool, words []uint64) Value {
	if len(words) == 0 {
		return shortBigConst(0)
	}
	if len(words) == 1 {
		return r.shortBigMag(neg, words[0])
	}
	ref, err := r.heap.AllocHeapBigInt(neg, words)
	if err != nil {
		panic(err)
	}
	return heapBig(BigInt(ref))
}

// primitiveOf is the primitive a wrapper object holds.
func (r *Runtime) primitiveOf(o Object) Value {
	switch d := r.objData(o).(type) {
	case *stringBox:
		return Str(d.s)
	case float64:
		return Float(d)
	case bool:
		return Bool(d)
	case *symbolBox:
		return Sym(d.sym)
	case *bigIntBox:
		return d.v
	}
	return Undefined
}

// functionText is what Function.prototype.toString says of a function.
func (r *Runtime) functionText(o Object) string {
	fd := r.objFn(o)
	switch {
	case fd == nil:
		return "function () { [native code] }"
	case fd.closure != nil && fd.closure.fn.Text != "":
		return fd.closure.fn.Text
	}
	return "function " + nativeFunctionName(fd.nameOr("")) + "() { [native code] }"
}

// intrinsicNamed is the current realm's intrinsic prototype of a name.
func (r *Runtime) intrinsicNamed(name string) Object {
	for _, in := range r.names {
		if in.name == name {
			return in.proto
		}
	}
	return 0
}

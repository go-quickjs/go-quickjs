package vm

import (
	"math"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// JSON.parse's parser.

// jsonParser is a recursive-descent parser for JSON text.
//
// An object is not built as its keys are read, as an object made one property
// at a time would be: its values wait on scratch while the parser walks the
// shape tree, and it is made once, at its last key, in the size it needs.
// Which shape comes next is guessed, as V8's parser takes its guess from the
// object before: the last object parsed in the same place in a document says
// each key to expect (hints), and past that a shape's first transition does,
// so that a key that was expected costs a comparison of its text with a name,
// where any other is hashed. A transition out of a shape is for a key the
// shape does not have, which is what shows the keys of an object made this
// way to be different: a key given twice is met where no transition leads, and
// takes the place its first value has on scratch. An object of keys that the walk
// cannot follow is built by the table (parseEntries).
//
// Neither the parser nor what it calls comes to a safepoint, so no collection comes
// before the text's end, and nothing it makes needs a root until then.
type jsonParser struct {
	rt  *Runtime
	src string
	pos int
	// room is how many levels more the parser may descend, which is
	// bounded: the stack it recurses on cannot grow for ever (parseJSON).
	room int
	// scratch collects the elements of the arrays and the values of the
	// objects being parsed, each above its parent's. Each is copied out at
	// exactly its own length when it closes, so growing this one buffer
	// replaces growing a slice per array. Above its length it is zero, so
	// that it holds nothing once it is empty.
	scratch []Value

	// st is what is kept from one parse to the next. root is the shape an
	// object starts from, or nil where objects are built by the table: for
	// a reviver's records, and where the runtime's objects share no layout.
	st    *jsonState
	hints *jsonHints
	root  *shape
	// ctx says where in the document the next value is: the keys' positions
	// that lead to it, whichever array it is an element of.
	ctx uint32
	// esc is the buffer a string with an escape is built in, and text the
	// batch it goes on to (keepText).
	esc  []byte
	text []byte

	// records asks for a jsonRecord of each value, which a reviver needs;
	// last is the record of the value parsed most recently, and recScratch
	// is scratch for the records of arrays' elements.
	records    bool
	last       *jsonRecord
	recScratch []*jsonRecord

	// doc is the document, in a runtime with a memory limit, and nil
	// otherwise: its strings then go by the rule of kept, and none shares
	// an allocation with another (jsonKept).
	doc String

	// from is the document where it is ASCII and has no limit: a string of
	// its text goes by AllocSliceString's rule then, a long one that is much
	// of it a slice of it (parseStringValue). It is 0 otherwise.
	from String

	// ask is where in the text the parser next asks for the host's stop (asked): past
	// the end of a short one. watched says that an array's elements are to be looked at
	// one by one, for the text is long or records is set.
	ask     int
	watched bool

	// indices collects, as scratch does, the index keys of the objects
	// being parsed and their values, which go to each one's record of its
	// index keys (ordelems.go) rather than its layout (putIndices). It is
	// taken from jsonState at the document's first index key
	// (parseObjectFrom).
	indices []jsonIndexed
}

// jsonHintBits sizes jsonHints, and jsonKeyBits jsonState.keys. A
// document has few places objects are made in, each of few layouts; the
// names a program's documents use are more, and each is one word.
const (
	jsonHintBits = 7
	jsonKeyBits  = 8
)

// jsonLong is what the parser of a long text knows besides, of which a short one makes
// nothing: what the heap had allocated as it began, what of the parse's own the memory
// limit has been told of, as of the measurement epoch, and the levels it may enter,
// less those it is in: its room is 0 at the text's outside, so that each object and
// array comes to deep.
type jsonLong struct {
	_       [0]func() // nothing compares two
	made    uint64
	charged int64
	epoch   uint16
	levels  int
}

// jsonState is what JSON keeps from one call to the next, made at its first
// use: a runtime that uses no JSON pays one word for it.
type jsonState struct {
	// keys is the atoms of the keys hashed lately, by their text. An entry
	// is only a guess, which is compared with the name of the atom it holds.
	keys [1 << jsonKeyBits]Atom
	// values is a parser's scratch between calls, empty.
	values []Value
	// metOn is the address of the object whose layout metBefore noted
	// last, which holds no object.
	metOn uintptr
	// enc is an encoder between calls: a call made from a toJSON, a
	// replacer or a getter, while another is out, makes its own.
	enc *jsonEncoder
	// long is of the parse under way, if its text is long. Another does not begin before
	// it ends.
	long jsonLong
	// indices is a parser's indices between calls, as values its scratch,
	// where a parse had any.
	indices []jsonIndexed
}

// jsonKeepValues and jsonKeepBytes are the most of a parser's scratch, in
// values, and of an encoder's buffer, in bytes, kept between calls. A document
// past them is large enough to pay for its buffer, and is not left holding it.
const (
	jsonKeepValues = 1 << 14
	jsonKeepBytes  = 1 << 16
)

// jsonHints is, for each place in a document (jsonParser.ctx), the shape of
// the last object parsed there, which was reached from the realm's root by
// transitions of plain data properties, and stays valid: a shape in the tree
// never changes, and a place that two kinds of object share is a guess that
// fails at a key (parseObject). It is a realm's, so that its prototype is the
// one a parse there makes objects of: a shape holds its prototype, and a
// runtime's table would hold the realm of the last object parsed.
type jsonHints [1 << jsonHintBits]*shape

// jsonCaches is the runtime's jsonState.
func (r *Runtime) jsonCaches() *jsonState {
	if r.json == nil {
		r.json = new(jsonState)
	}
	return r.json
}

// parseJSON parses the whole of src.
func (r *Runtime) parseJSON(src string, records bool, doc, from String) (Value, *jsonRecord, error) {
	st := r.jsonCaches()
	p := jsonParser{rt: r, src: src, st: st, records: records, scratch: st.values, doc: doc, from: from}
	// No script runs while the text is parsed, so the levels the parser may
	// enter are known when it starts: jsonLevelsPerNest to each level of the
	// Go recursion left, past which nest would refuse the next.
	p.room = (maxGoRecursion - r.nesting) * jsonLevelsPerNest
	p.watched = records
	st.values = nil
	if p.ask = math.MaxInt; len(src) > jsonAskEvery {
		st.long = jsonLong{made: r.heap.TotalAllocatedBytes(), levels: p.room}
		if r.meter != nil {
			st.long.epoch = r.meter.epoch
		}
		p.ask, p.watched, p.room = jsonAskEvery, true, 0
	}
	if !records {
		if root := r.rootFor(ClassObject, r.proto.object); root != nil && !root.unique && !root.loose && root.tree != nil {
			p.root = root
			if r.Realm.jsonHints == nil {
				r.Realm.jsonHints = new(jsonHints)
			}
			p.hints = r.Realm.jsonHints
		}
	}
	v, err := p.parseText()
	clear(p.scratch)
	if cap(p.scratch) <= jsonKeepValues {
		st.values = p.scratch[:0]
	}
	if p.indices != nil {
		clear(p.indices)
		if cap(p.indices) <= jsonKeepValues {
			st.indices = p.indices[:0]
		}
	}
	return v, p.last, err
}

// deep is called at an object or an array where room is spent: the levels are, which
// is nest's error, that of runaway recursion, or the text is a long one.
//
//go:noinline
func (p *jsonParser) deep() error {
	if p.ask == math.MaxInt || p.st.long.levels+p.room <= 0 {
		return p.rt.throwRangeError("maximum call stack size exceeded")
	}
	if p.pos >= p.ask {
		return p.asked()
	}
	return nil
}

// jsonAskEvery is how much text is parsed between two checks for the host's stop, some
// 100 us of work. A text no longer than that asks nothing.
const jsonAskEvery = 64 << 10

// asked is called at a value past p.ask: it asks for a deadline, an abort and the memory
// limit, and collects nothing. An error ends the parse, and what it has made is garbage:
// only the parser names it. Until the parse ends no walk of the heap's reaches that, so
// the limit is told of all that was allocated since it began (heldMeter).
//
//go:noinline
func (p *jsonParser) asked() error {
	r := p.rt
	p.ask = p.pos + jsonAskEvery
	if err := r.countWalk(interruptCheckInterval); err != nil {
		return err
	}
	m := r.meter
	if m == nil {
		return nil
	}
	l := &p.st.long
	held := int64(r.heap.TotalAllocatedBytes()-l.made) + int64(cap(p.scratch))*valueSize
	more := held - l.charged
	if m.epoch != l.epoch {
		more = held // a measurement since has let go of what was charged
	}
	if m.live+more <= m.limit {
		m.live += more
	} else if err := r.measureMemory(held); err != nil {
		return err
	}
	l.charged, l.epoch = held, m.epoch
	return nil
}

// parseText parses one value and the space around it.
func (p *jsonParser) parseText() (Value, error) {
	p.skipSpace()
	v, err := p.parseValue()
	if err != nil {
		return Undefined, err
	}
	p.skipSpace()
	if p.pos != len(p.src) {
		return Undefined, p.rt.throwSyntaxError("unexpected trailing content in JSON at position %d", p.pos)
	}
	return v, nil
}

// jsonRecord is what JSON.parse remembers of a value for a reviver: the value
// itself, and for a primitive the text it was parsed from, or for an array or
// object the records of what it holds. A key given twice keeps the record of
// the value it ended up with, the last.
type jsonRecord struct {
	value    Value
	source   string
	elements []*jsonRecord
	entries  map[Atom]*jsonRecord
}

// traceHeld visits what the record is compared by as the reviver walks: a
// value the reviver has replaced is another one, not a new one in the memory
// of the old.
func (j *jsonRecord) traceHeld(v *heap.Visitor) {
	v.VisitValue(j.value.HeapValue())
	for _, e := range j.elements {
		if e != nil {
			e.traceHeld(v)
		}
	}
	for k, e := range j.entries {
		v.VisitAtom(uint32(k))
		if e != nil {
			e.traceHeld(v)
		}
	}
}

// skipSpace steps over white space, of which minified text has none.
func (p *jsonParser) skipSpace() {
	if p.pos < len(p.src) && p.src[p.pos] > ' ' {
		return
	}
	p.skipSpaces()
}

func (p *jsonParser) skipSpaces() {
	for p.pos < len(p.src) {
		switch p.src[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

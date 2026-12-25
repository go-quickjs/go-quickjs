package vm

import (
	"math"
	"slices"
	"strconv"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jsnum"
)

// This file implements the abstract operations that define JavaScript's
// coercion rules. Most of the language's surprising behaviour lives here, so
// each operation follows the specification's algorithm step for step rather
// than taking shortcuts that happen to agree on common inputs.

// hint guides ToPrimitive, which tries valueOf and toString in an order that
// depends on what the caller wants.
type hint uint8

const (
	hintDefault hint = iota
	hintNumber
	hintString
)

func (h hint) String() string {
	switch h {
	case hintNumber:
		return "number"
	case hintString:
		return "string"
	}
	return "default"
}

// toPrimitive converts a value to a primitive, consulting Symbol.toPrimitive
// first and then falling back to valueOf and toString in hint order.
func (r *Runtime) toPrimitive(v Value, h hint) (Value, error) {
	if !v.IsObject() {
		return v, nil
	}
	o := v.Object()

	// A Symbol.toPrimitive method overrides the whole algorithm.
	symKey := r.atoms.internSymbol(r.wellKnown.toPrimitive)
	if method, ok := plainConversion[struct{}](o, symKey, h); ok {
		return r.convertMethods(v, h, method, true)
	}
	exotic, err := r.getProp(o, symKey, v)
	if err != nil {
		return Undefined, err
	}
	if !exotic.IsNullish() {
		if !isCallable(exotic) {
			return Undefined, r.throwTypeError("Symbol.toPrimitive is not a function")
		}
		res, err := r.call(exotic, v, []Value{Str(NewString(h.String()))})
		if err != nil {
			return Undefined, err
		}
		if res.IsObject() {
			return Undefined, r.throwTypeError("Symbol.toPrimitive returned an object")
		}
		return res, nil
	}

	return r.ordinaryToPrimitive(v, h)
}

// plainConversion reads an ordinary object's first conversion method
// while checking that no Symbol.toPrimitive overrides it. Even after
// finding the method the symbol must be absent up to the end of the
// chain. An accessor or an exotic object leaves both reads to getProp.
func plainConversion[_ any](o *Object, sym Atom, h hint) (Value, bool) {
	name := atomValueOf
	if h == hintString {
		name = atomToString
	}
	for ; o != nil; o = o.proto() {
		if o.class != ClassObject {
			return Undefined, false
		}
		i := int32(-1)
		if o.shapeIndex() == nil {
			for j, p := range o.keys() {
				if p.key == sym {
					return Undefined, false
				}
				if p.key == name && p.flags&propDeleted == 0 {
					i = int32(j)
				}
			}
		} else {
			if o.findOwn(sym) >= 0 {
				return Undefined, false
			}
			i = o.findOwn(name)
		}
		if i < 0 {
			continue
		}
		if o.shape.keys[i].flags&(propAccessor|propPrivate|propUninit) != 0 {
			return Undefined, false
		}
		for p := o.proto(); p != nil; p = p.proto() {
			if p.class != ClassObject || p.findOwn(sym) >= 0 {
				return Undefined, false
			}
		}
		return o.vals()[i], true
	}
	return Undefined, false
}

// ordinaryToPrimitive is the fallback conversion: try valueOf and toString in
// the order the hint implies, taking the first that returns a primitive.
//
// Date's Symbol.toPrimitive calls it directly, because Date differs only in
// treating the default hint as string rather than as number.
func (r *Runtime) ordinaryToPrimitive(v Value, h hint) (Value, error) {
	return r.convertMethods(v, h, Undefined, false)
}

// Only the first lookup can be shared with the symbol check. Its call
// may replace the second method or change the prototype.
func (r *Runtime) convertMethods(v Value, h hint, method Value, known bool) (Value, error) {
	o := v.Object()
	order := [2]Atom{atomValueOf, atomToString}
	if h == hintString {
		order = [2]Atom{atomToString, atomValueOf}
	}
	for i, name := range order {
		if i != 0 || !known {
			var err error
			method, err = r.getProp(o, name, v)
			if err != nil {
				return Undefined, err
			}
		}
		if !isCallable(method) {
			continue
		}
		res, err := callConversion[struct{}](r, method, v)
		if err != nil {
			return Undefined, err
		}
		if !res.IsObject() {
			return res, nil
		}
	}
	return Undefined, r.throwTypeError("cannot convert an object to a primitive value")
}

// toNumber implements the ToNumber abstract operation.
func (r *Runtime) toNumber(v Value) (float64, error) {
	switch v.Kind() {
	case KindNumber:
		return v.Number(), nil
	case KindUndefined:
		return math.NaN(), nil
	case KindNull:
		return 0, nil
	case KindBool:
		if v.BoolValue() {
			return 1, nil
		}
		return 0, nil
	case KindString:
		return jsnum.ToNumber(v.String().Go()), nil
	case KindSymbol:
		return 0, r.throwTypeError("cannot convert a symbol to a number")
	case KindBigInt:
		return 0, r.throwTypeError("cannot convert a BigInt to a number")
	}
	p, err := r.toPrimitive(v, hintNumber)
	if err != nil {
		return 0, err
	}
	if p.Kind() == v.Kind() {
		// As in toString: a kind the switch does not handle -- the engine's
		// own hole, say -- would otherwise recur for ever. Nothing a script
		// can name reaches here; an engine bug might.
		return 0, r.throwTypeError("cannot convert %s to a number", r.describe(v))
	}
	return r.toNumber(p)
}

// toNumeric is ToNumber except that a BigInt passes through, which the
// arithmetic operators need in order to stay in the BigInt domain.
func (r *Runtime) toNumeric(v Value) (Value, error) {
	if v.IsObject() {
		p, err := r.toPrimitive(v, hintNumber)
		if err != nil {
			return Undefined, err
		}
		v = p
	}
	if v.IsBigInt() {
		return v, nil
	}
	n, err := r.toNumber(v)
	if err != nil {
		return Undefined, err
	}
	return Float(n), nil
}

// toString implements the ToString abstract operation.
// numberString is ToString of a number.
func (r *Runtime) numberString(f float64) *String {
	// -0 is "0" as much as 0 is, so it may take 0's string.
	if i := uint32(f); float64(i) == f && i < 1024 {
		return r.intString(i)
	}
	if r.meter != nil {
		return formatNumber(f)
	}
	// Any other number a program formats again comes from the number
	// string cache, V8-like (src/objects/number-string-cache-inl.h): a
	// safe integer is placed by its low bits, as V8's SmiStringCache
	// places a Smi, any other number by its two words xored, as its
	// DoubleStringCache does, and the key is the number's bits, one
	// compare for both kinds. What differs: one table of 64 entries in the
	// Runtime itself, where V8 keeps two and grows each from 128 entries to
	// thousands; the xored words spread over those 64 by a multiplicative
	// step, as V8's few thousand do not need -- decimals alike in their low
	// mantissa bits, 0.1 to 9.1, fell on two entries by their low bits;
	// and a number takes its entry on its second visit (the entry's
	// candidate), where V8 stores every miss, so that a stream of numbers
	// each formatted once leaves the recurring ones in place.
	bits := math.Float64bits(f)
	var at uint32
	if i := int64(f); float64(i) == f && f > -1<<53 && f < 1<<53 {
		at = uint32(i) & (numberStringsSize - 1)
	} else {
		at = (uint32(bits) ^ uint32(bits>>32)) * 0x9E3779B9 >> (32 - numberStringsBits)
	}
	e := &r.numberStrings[at]
	if e.text != nil && e.key == bits {
		return e.text
	}
	s := formatNumber(f)
	if e.candidate == bits {
		e.key, e.text = bits, s
	} else {
		e.candidate = bits
	}
	return s
}

// numberStringsBits sizes the number string cache: 64 entries.
const (
	numberStringsBits = 6
	numberStringsSize = 1 << numberStringsBits
)

// numberStringEntry is an entry of the number string cache: the string of
// the number whose bits are key, and the last number that missed, which a
// second miss admits.
type numberStringEntry struct {
	candidate, key uint64
	text           *String
}

// formatNumber is ToString of a number, written into a String of its own.
func formatNumber(f float64) *String {
	// A safe integer is written into the String's own allocation. Anything
	// else is formatted as a Go string, which the String keeps; either is
	// ASCII, with nothing to scan for.
	if i := int64(f); float64(i) == f && f > -1<<53 && f < 1<<53 {
		// A safe integer has at most sixteen digits and a sign.
		// Format it directly into the bytes beside its string header.
		roomSize := 16
		if i <= -1_000_000_000_000_000 {
			roomSize++
		}
		s, room := newStringBytes(roomSize)
		b := jsnum.IntDigits(room, i)
		s.setBytes(b)
		s.length, s.ascii = len(b), true
		return s
	}
	// Anything else is written the same way, into the String's own room.
	var buf [32]byte
	return asciiString(jsnum.AppendFloat(buf[:0], f))
}

// asciiString is a String of ASCII bytes, which are copied: into the String's
// own allocation when they are few enough, as a number's always are. Nothing
// about them has to be found out by a scan.
func asciiString(b []byte) *String {
	n := len(b)
	if n == 0 {
		return emptyString
	}
	if n > 72 {
		return &String{s: string(b), length: n, ascii: true}
	}
	out, room := newStringBytes(n)
	copy(room, b)
	out.s = unsafe.String(unsafe.SliceData(room), n)
	out.length, out.ascii = n, true
	return out
}

// keyString is the string of a key a script is handed to read the property
// by -- what for-in and Object.keys give it -- remembered with its atom, so
// that reading the property by it, o[k], finds the atom without looking
// the name up.
func (r *Runtime) keyString(k Atom) *String {
	s := r.keyText(k)
	r.keyPut(keyAtom{s: s, atom: k})
	return s
}

// keyText is the string of key k, not remembered in keyAtoms: the key a
// replacer, a reviver or a toJSON is given, which reads no property by it
// as a rule. Remembering it costs a look through its set, a likely miss
// of a line of the table for every key of the document, where a direct
// mapped table's write had cost nothing; a key such a function does read
// a property by is remembered at that read, as any string is.
func (r *Runtime) keyText(k Atom) *String {
	var s *String
	switch {
	case k.IsIndex() && k.Index() < 1024:
		s = r.intString(k.Index())
	case k.IsIndex():
		s = NewString(r.atoms.name(k))
	default:
		if i := int(k); i < len(r.keyStrings) {
			s = r.keyStrings[i]
		}
		if s == nil {
			s = NewString(r.atoms.name(k))
			if int(k) >= len(r.keyStrings) {
				r.keyStrings = slices.Grow(r.keyStrings, int(k)+1-len(r.keyStrings))[:int(k)+1]
			}
			r.keyStrings[k] = s
		}
	}
	return s
}

// keyAtom is a string a runtime handed out as a key, and the atom it names.
// The entry holds the string, so its address names it for as long as the
// entry is there.
//
// With none, the string is a key that named no atom when the table had
// atom of them (atomTable.next): it names none while the table has no
// more -- atoms are only ever added -- and so is the key of no property.
//
// next is, in the first entry of a set, the way the set's next new entry
// takes (keyPut); in the others, nothing. It is in the padding after none.
type keyAtom struct {
	s    *String
	atom Atom
	none bool
	next uint8
}

// keyAtoms is a runtime's table of key strings and their atoms, in sets of
// keyWays entries, a string's set found by its address (keySet), as
// hasCache's are. A set's entries are found by comparing each one's
// string, and a new one takes the way its first entry's next says, which
// then moves on: the set's oldest leaves, so that up to keyWays keys whose
// strings share a set keep their entries however their addresses fall,
// and a key is looked up anew only where more than that are used in turn.
// Direct-mapped, two hot keys sharing a slot had each evicted the other at
// every conversion -- o.hasOwnProperty(k) of four keys, prop_in_keyed's
// keys 13 runs in 60 -- and their work had differed from run to run with
// where the strings were. Native code and the JIT's find and fill the
// entries so too (abi.KeyAtomsWaysLog).
const (
	// keyAtomsBits is the bits of an entry's index: 256 entries.
	keyAtomsBits = 8
	// keyWaysLog is log2 of keyWays, the entries of a set.
	keyWaysLog = 2
	keyWays    = 1 << keyWaysLog
	// keySetShift is how far keySet shifts the hash down to a set's
	// number.
	keySetShift = 64 - keyAtomsBits + keyWaysLog
	// keyAddrShift is how far keySet shifts a string's address down,
	// to its 16-byte granule, before it multiplies it (keySetOf).
	keyAddrShift = 4
)

// keySet is the index in keyAtoms of the first entry of key string s's set,
// by its address (keySetOf).
func keySet(s *String) uint64 {
	return keySetOf(uint64(uintptr(unsafe.Pointer(s))))
}

// keySetOf is keySet of a string at address p: its 16-byte granule
// multiplied by keySlotMul, the product's top bits the set's number. The
// address itself multiplied, strings 144 bytes apart -- one size class's
// neighbours, a span's strings made one after another, as after a
// collection -- had their sets' numbers 63 apart, the same set but for
// the first: five keys a site used in turn had shared a set of four
// ways, each evicting another at every conversion, and native code had
// found none of them. The granule multiplied keeps what Fibonacci's
// multiplier is chosen for, neighbours spread evenly over the sets, at
// every multiple of 16 bytes up to 2 KiB (TestKeySetStrides): a mix that
// spread them as a random hash does had put more than four of 24 key
// strings a program made in one set in 1 runtime in 20 or so.
func keySetOf(p uint64) uint64 {
	return (p >> keyAddrShift) * keySlotMul >> keySetShift << keyWaysLog
}

// keyFind is s's entry in keyAtoms, or nil where it has none. The way an
// entry has follows from the addresses of the strings remembered before it,
// which differ from process to process: each way is compared by itself, not
// in a loop, so that a way further costs a load and a compare alone.
func (r *Runtime) keyFind(s *String) *keyAtom {
	w := (*[keyWays]keyAtom)(r.keyAtoms[keySet(s):])
	switch s {
	case w[0].s:
		return &w[0]
	case w[1].s:
		return &w[1]
	case w[2].s:
		return &w[2]
	case w[3].s:
		return &w[3]
	}
	return nil
}

// keyFind compares every way of a set.
var _ [0]struct{} = [keyWays - 4]struct{}{}

// keyPut remembers k in keyAtoms: in the entry of its string, where it has
// one, or in the way its set's next new entry takes, the oldest's, which
// leaves. The set's next is not changed by the entry written.
func (r *Runtime) keyPut(k keyAtom) {
	w := (*[keyWays]keyAtom)(r.keyAtoms[keySet(k.s):])
	e := (*keyAtom)(nil)
	for i := range w {
		if w[i].s == k.s {
			e = &w[i]
			break
		}
	}
	if e == nil {
		i := w[0].next & (keyWays - 1)
		w[0].next = (i + 1) & (keyWays - 1)
		e = &w[i]
	}
	e.atom, e.none, e.s = k.atom, k.none, k.s
}

// keySlotMul is keySet's multiplier, which native code's is too
// (abi.KeyAtomsMul), as keyAddrShift is (abi.KeyAtomsAddrShift).
const keySlotMul = 0x9E3779B97F4A7C15

// intString is the string of an integer below 1024. A small integer becomes a
// string over and over -- an index for-in hands out, a counter joined to a
// name -- so each is made once per runtime; a string is never changed, so it
// can be shared.
func (r *Runtime) intString(i uint32) *String {
	if r.intStrings != nil && r.intStrings[i] != nil {
		return r.intStrings[i]
	}
	return r.makeIntString(i)
}

func (r *Runtime) makeIntString(i uint32) *String {
	if r.intStrings == nil {
		r.intStrings = new([1024]*String)
	}
	s := NewString(strconv.FormatUint(uint64(i), 10))
	r.intStrings[i] = s
	return s
}

// words are the strings wordString makes, by their index.
var words = [4]string{"undefined", "null", "false", "true"}

// wordString is the string of undefined, null, false or true, by its index
// in words, made once per runtime: `"" + flag` and String(x) of these are
// common enough that a string each time showed.
func (r *Runtime) wordString(i int) *String {
	s := r.wordStrings[i]
	if s == nil {
		s = NewString(words[i])
		r.wordStrings[i] = s
	}
	return s
}

// unitString is the string of the code unit at i of s, which is in range: one
// of the runtime's own for an ASCII character, made the first time each is
// asked for -- s[i], charAt and split("") make them over and over -- and a
// substring otherwise.
func (r *Runtime) unitString(s *String, i int) *String {
	if !s.ascii && s.length > 1 && (i == 0 || i == s.length-1) && s.units16() == nil {
		u := s.edgeUnit(i == 0)
		if u < 128 {
			return r.asciiCharString(byte(u))
		}
		if u < 256 {
			return r.latin1CharString(byte(u))
		}
		return fromUnits([]uint16{u})
	}
	switch u := s.CharCodeAt(i); {
	case u < 128:
		return r.asciiCharString(byte(u))
	case u < 256:
		return r.latin1CharString(byte(u))
	}
	return r.kept(s, s.Substring(i, i+1))
}

// asciiCharString is the runtime's string of one ASCII character.
func (r *Runtime) asciiCharString(b byte) *String {
	if r.charStrings == nil {
		r.charStrings = new([128]*String)
	}
	s := r.charStrings[b]
	if s == nil {
		s = asciiString([]byte{b})
		r.charStrings[b] = s
	}
	return s
}

// latin1CharString is the runtime's string of one Latin-1 character past
// ASCII, code unit u from 128 to 255, as V8 keeps its single-character
// strings: a script that makes strings of bytes, a character at a time --
// PDF.js's decrypted fonts, String.fromCharCode(eexec[i]) -- had a string
// made for each.
func (r *Runtime) latin1CharString(u byte) *String {
	if r.latin1Strings == nil {
		r.latin1Strings = new([128]*String)
	}
	s := r.latin1Strings[u-128]
	if s == nil {
		s = fromUnits([]uint16{uint16(u)})
		r.latin1Strings[u-128] = s
	}
	return s
}

func (r *Runtime) toString(v Value) (*String, error) {
	switch v.Kind() {
	case KindString:
		return v.String(), nil
	case KindNumber:
		return r.numberString(v.num), nil
	case KindUndefined:
		return r.wordString(0), nil
	case KindNull:
		return r.wordString(1), nil
	case KindBool:
		if v.BoolValue() {
			return r.wordString(3), nil
		}
		return r.wordString(2), nil
	case KindSymbol:
		// A symbol must be converted explicitly with String(), never
		// implicitly, so that a typo in a template literal is caught.
		return nil, r.throwTypeError("cannot convert a symbol to a string")
	case KindBigInt:
		return r.bigStringOf(v, 10)
	}
	p, err := r.toPrimitive(v, hintString)
	if err != nil {
		return nil, err
	}
	if p.Kind() == v.Kind() {
		// toPrimitive returns anything that is not an object unchanged, so a
		// kind the switch above does not handle would recur forever. Nothing a
		// script can name reaches here; an engine bug might.
		return nil, r.throwTypeError("cannot convert %s to a string", r.describe(v))
	}
	return r.toString(p)
}

// toPropertyKey converts a value to an atom usable as a property key.
func (r *Runtime) toPropertyKey(v Value) (Atom, error) {
	switch v.Kind() {
	case KindNumber:
		// A numeric key that is a canonical index avoids interning entirely.
		return r.numberToAtom(v.Number()), nil
	case KindString:
		return r.stringKey(v.String()), nil
	case KindSymbol:
		return r.atoms.internSymbol(v.Symbol()), nil
	}
	p, err := r.toPrimitive(v, hintString)
	if err != nil {
		return 0, err
	}
	if p.IsSymbol() {
		return r.atoms.internSymbol(p.Symbol()), nil
	}
	s, err := r.toString(p)
	if err != nil {
		return 0, err
	}
	return r.atoms.intern(s.Go()), nil
}

// stringKey is the atom of key string s, made where it has none: the one
// keyAtoms remembers with s, as toPropertyName finds it, or interned and
// then remembered, so that a key a define or a keyed write converts at
// every evaluation -- { [k]: v }, o[k] = v -- is not looked up in the atom
// table's maps each time. An entry that says s names no atom is written
// over by keyPut, which finds it: interning has made one.
func (r *Runtime) stringKey(s *String) Atom {
	if e := r.keyFind(s); e != nil && !e.none {
		return e.atom
	}
	a := r.atoms.intern(s.Go())
	r.keyPut(keyAtom{s: s, atom: a})
	return a
}

// A propertyName is a key as ToPropertyKey makes it, before an atom is made
// for it: an atom lasts as long as the runtime, and a key that is only read
// -- o["k" + i], o[Symbol()] -- need not have one. A name no atom was ever
// made for is no object's key, so reading it finds nothing.
type propertyName struct {
	atom    Atom
	hasAtom bool
	// noAtom says name was looked up and is no atom's (toPropertyName), so
	// that keyFor does not look again.
	noAtom bool
	name   string
	sym    *Symbol
}

// toPropertyName converts a key as toPropertyKey does, with the same calls
// to toString and valueOf, but makes no atom for it.
func (r *Runtime) toPropertyName(v Value) (propertyName, error) {
	switch v.Kind() {
	case KindNumber:
		f := v.Number()
		if i := uint32(f); float64(i) == f && i < atomIndexTag {
			return propertyName{atom: Atom(atomIndexTag | i), hasAtom: true}, nil
		}
		return propertyName{name: jsnum.FormatFloat(f)}, nil
	case KindString:
		s := v.String()
		if e := r.keyFind(s); e != nil {
			if !e.none {
				return propertyName{atom: e.atom, hasAtom: true}, nil
			}
			if e.atom == r.atoms.next() {
				return propertyName{name: s.Go(), noAtom: true}, nil
			}
		}
		// Its atom remembered with the string, for its next conversion: a
		// constant key, as "a" in o converts at every evaluation, had been
		// a lookup of the atom table's map each time, a third of the in
		// operator's time. So is a key that has none, while the table gains
		// no atom: k in o, o[k], of keys no object has.
		name := s.Go()
		if a, ok := r.atoms.lookup(name); ok {
			r.keyPut(keyAtom{s: s, atom: a})
			return propertyName{atom: a, hasAtom: true}, nil
		}
		r.keyPut(keyAtom{s: s, atom: r.atoms.next(), none: true})
		return propertyName{name: name, noAtom: true}, nil
	case KindSymbol:
		return propertyName{sym: v.Symbol()}, nil
	}
	p, err := r.toPrimitive(v, hintString)
	if err != nil {
		return propertyName{}, err
	}
	if p.IsSymbol() {
		return propertyName{sym: p.Symbol()}, nil
	}
	s, err := r.toString(p)
	if err != nil {
		return propertyName{}, err
	}
	return propertyName{name: s.Go()}, nil
}

// keyFor is the atom a name has, for reading, testing or deleting a property
// of o; false means it has none, and so o has no such property. A proxy on
// o's chain is asked about any key at all, and a deferred module namespace
// is evaluated by any string key, so there one is made.
func (r *Runtime) keyFor(o *Object, n propertyName) (Atom, bool) {
	if n.hasAtom {
		return n.atom, true
	}
	var a Atom
	var ok bool
	switch {
	case n.sym != nil:
		a, ok = r.atoms.bySymbol[n.sym]
	case !n.noAtom:
		a, ok = r.atoms.lookup(n.name)
	}
	if ok {
		return a, true
	}
	for p := o; p != nil; p = p.proto() {
		if proxyOf(p) != nil || p.class == ClassModuleNamespace {
			if n.sym != nil {
				return r.atoms.internSymbol(n.sym), true
			}
			return r.atoms.intern(n.name), true
		}
	}
	return 0, false
}

// protoOfPrimitive is where a property of a primitive is looked for.
func (r *Runtime) protoOfPrimitive(v Value) *Object {
	switch v.Kind() {
	case KindString:
		return r.proto.str
	case KindNumber:
		return r.proto.number
	case KindBool:
		return r.proto.boolean
	case KindSymbol:
		return r.proto.symbol
	case KindBigInt:
		return r.proto.bigint
	}
	return nil
}

// toObject implements ToObject, wrapping a primitive in its object form.
func (r *Runtime) toObject(v Value) (*Object, error) {
	switch v.Kind() {
	case KindObject:
		return v.Object(), nil
	case KindString:
		o := newObject(r.proto.str, ClassStringWrapper)
		o.setData(v.String())
		return o, nil
	case KindNumber:
		o := newObject(r.proto.number, ClassNumberWrapper)
		o.setData(v.Number())
		return o, nil
	case KindBool:
		o := newObject(r.proto.boolean, ClassBooleanWrapper)
		o.setData(v.BoolValue())
		return o, nil
	case KindSymbol:
		o := newObject(r.proto.symbol, ClassSymbolWrapper)
		o.setData(v.Symbol())
		return o, nil
	case KindBigInt:
		o := newObject(r.proto.bigint, ClassBigIntWrapper)
		o.setData(v.BigInt())
		return o, nil
	}
	return nil, r.throwTypeError("cannot convert %s to an object", v.Kind())
}

// toInt32, toUint32 and toInteger are the numeric conversions the operators
// use. They report any error from coercing an object operand.

func (r *Runtime) toInt32(v Value) (int32, error) {
	// A number operand is by far the common case and skips the conversion.
	if v.IsNumber() {
		return jsnum.ToInt32(v.Number()), nil
	}
	n, err := r.toNumber(v)
	if err != nil {
		return 0, err
	}
	return jsnum.ToInt32(n), nil
}

func (r *Runtime) toUint32(v Value) (uint32, error) {
	if v.IsNumber() {
		return jsnum.ToUint32(v.Number()), nil
	}
	n, err := r.toNumber(v)
	if err != nil {
		return 0, err
	}
	return jsnum.ToUint32(n), nil
}

// toInteger is ToIntegerOrInfinity. An integral number within an int64,
// which a built-in's index or count mostly is, is its own, found where
// toInteger is called, rather than by a call to toInteger and from there to
// toNumber's switch of every kind. Any other value's number is
// a NaN, or not integral, or past an int64, whose conversion to one comes
// back as another number.
//
// It is written to be inlined: with two returns it costs more than the
// compiler inlines.
func (r *Runtime) toInteger(v Value) (f float64, err error) {
	if f = v.num; float64(int64(f)) != f {
		f, err = r.toIntegerOf(v)
	}
	return
}

// toIntegerOf is toInteger of anything but an integral number within an
// int64.
func (r *Runtime) toIntegerOf(v Value) (float64, error) {
	n, err := r.toNumber(v)
	if err != nil {
		return 0, err
	}
	return jsnum.ToInteger(n), nil
}

// toLength clamps to the range a length may take, as the array methods require.
func (r *Runtime) toLength(v Value) (int64, error) {
	n, err := r.toInteger(v)
	if err != nil {
		return 0, err
	}
	switch {
	case n <= 0:
		return 0, nil
	case n > maxSafeInteger:
		return maxSafeInteger, nil
	}
	return int64(n), nil
}

// maxSafeInteger is 2^53 - 1, the largest integer a float64 represents exactly.
const maxSafeInteger = 9007199254740991

// toIndex converts a value used as an offset, rejecting negatives and
// non-integers.
func (r *Runtime) toIndex(v Value) (int64, error) {
	if v.IsUndefined() {
		return 0, nil
	}
	n, err := r.toInteger(v)
	if err != nil {
		return 0, err
	}
	if n < 0 || n > maxSafeInteger {
		return 0, r.throwRangeError("invalid index")
	}
	return int64(n), nil
}

// isCallable reports whether a value can be called.
func isCallable(v Value) bool {
	return v.IsObject() && v.Object().IsCallable()
}

// ---------------------------------------------------------------------------
// Comparison
// ---------------------------------------------------------------------------

// looseEquals implements the == operator.
//
// The algorithm is deliberately spelled out rather than compressed, because
// every asymmetry in it is deliberate: null equals undefined but nothing else,
// NaN equals nothing, and an object is compared by converting it to a primitive
// rather than by converting the other side to an object.
func (r *Runtime) looseEquals(a, b Value) (bool, error) {
	ak, bk := a.Kind(), b.Kind()
	if ak == bk {
		return a.StrictEquals(b), nil
	}

	switch {
	case (ak == KindNull && bk == KindUndefined) ||
		(ak == KindUndefined && bk == KindNull):
		return true, nil
	// Annex B: document.all is == to null and undefined, and to nothing
	// else it would not otherwise be.
	case ak == KindObject && (bk == KindNull || bk == KindUndefined):
		return a.Object().flags&objHTMLDDA != 0, nil
	case bk == KindObject && (ak == KindNull || ak == KindUndefined):
		return b.Object().flags&objHTMLDDA != 0, nil

	case ak == KindNumber && bk == KindString:
		return a.Number() == jsnum.ToNumber(b.String().Go()), nil
	case ak == KindString && bk == KindNumber:
		return jsnum.ToNumber(a.String().Go()) == b.Number(), nil

	case ak == KindBigInt && bk == KindString:
		o, ok, err := r.stringToBigInt(b.String().Go())
		return ok && a.BigInt().Cmp(o) == 0, err
	case ak == KindString && bk == KindBigInt:
		o, ok, err := r.stringToBigInt(a.String().Go())
		return ok && o.Cmp(b.BigInt()) == 0, err

	case ak == KindBool:
		n, err := r.toNumber(a)
		if err != nil {
			return false, err
		}
		return r.looseEquals(Float(n), b)
	case bk == KindBool:
		n, err := r.toNumber(b)
		if err != nil {
			return false, err
		}
		return r.looseEquals(a, Float(n))

	case (ak == KindNumber || ak == KindBigInt) && bk == KindObject,
		ak == KindString && bk == KindObject,
		ak == KindSymbol && bk == KindObject:
		p, err := r.toPrimitive(b, hintDefault)
		if err != nil {
			return false, err
		}
		return r.looseEquals(a, p)

	case ak == KindObject && (bk == KindNumber || bk == KindBigInt),
		ak == KindObject && bk == KindString,
		ak == KindObject && bk == KindSymbol:
		p, err := r.toPrimitive(a, hintDefault)
		if err != nil {
			return false, err
		}
		return r.looseEquals(p, b)

	case ak == KindBigInt && bk == KindNumber:
		return bigIntEqualsFloat(a.BigInt(), b.Number()), nil
	case ak == KindNumber && bk == KindBigInt:
		return bigIntEqualsFloat(b.BigInt(), a.Number()), nil
	}
	return false, nil
}

// bigIntEqualsFloat compares a BigInt with a number without losing precision,
// which matters because a BigInt can exceed the exactly representable range.
func bigIntEqualsFloat(b *BigInt, f float64) bool {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return false
	}
	other, ok := bigIntFromFloat(f)
	return ok && b.Cmp(other) == 0
}

// compare implements the relational operators.
//
// It returns the three-way result plus an "undefined" flag for the NaN case,
// which the four operators interpret differently: `a < b` and `a > b` are false
// when either operand is NaN, and so are `a <= b` and `a >= b`.
type cmpResult uint8

const (
	cmpLess cmpResult = iota
	cmpEqual
	cmpGreater
	cmpUndefined
)

func (r *Runtime) compare(a, b Value) (cmpResult, error) {
	pa, err := r.toPrimitive(a, hintNumber)
	if err != nil {
		return cmpUndefined, err
	}
	pb, err := r.toPrimitive(b, hintNumber)
	if err != nil {
		return cmpUndefined, err
	}

	// Two strings compare by code unit, not numerically, which is why
	// "10" < "9" is true.
	if pa.IsString() && pb.IsString() {
		switch c := pa.String().Compare(pb.String()); {
		case c < 0:
			return cmpLess, nil
		case c > 0:
			return cmpGreater, nil
		}
		return cmpEqual, nil
	}

	if pa.IsBigInt() || pb.IsBigInt() {
		return r.compareBigInt(pa, pb)
	}

	na, err := r.toNumber(pa)
	if err != nil {
		return cmpUndefined, err
	}
	nb, err := r.toNumber(pb)
	if err != nil {
		return cmpUndefined, err
	}
	switch {
	case math.IsNaN(na) || math.IsNaN(nb):
		return cmpUndefined, nil
	case na < nb:
		return cmpLess, nil
	case na > nb:
		return cmpGreater, nil
	}
	return cmpEqual, nil
}

// compareBigInt orders a BigInt against another BigInt, a number or a string.
func (r *Runtime) compareBigInt(a, b Value) (cmpResult, error) {
	// A string is read as a BigInt literal rather than as a number: "0." is a
	// number and not an integer, so there is nothing to compare it with and
	// every relational operator on it is false.
	if a.IsString() || b.IsString() {
		s, other := a, b
		reverse := false
		if b.IsString() {
			s, other, reverse = b, a, true
		}
		// Nothing but whitespace is an empty integer literal, which is zero;
		// anything that is not an integer literal at all compares with nothing.
		n, ok, err := r.stringToBigInt(s.String().Go())
		if err != nil {
			return cmpUndefined, err
		}
		if !ok {
			return cmpUndefined, nil
		}
		c := cmpFromInt(n.Cmp(other.BigInt()))
		if !reverse {
			return c, nil
		}
		switch c {
		case cmpLess:
			return cmpGreater, nil
		case cmpGreater:
			return cmpLess, nil
		}
		return cmpEqual, nil
	}
	switch {
	case a.isInt64Big() && b.isInt64Big():
		x, y := a.int64Big(), b.int64Big()
		if x < y {
			return cmpLess, nil
		} else if x > y {
			return cmpGreater, nil
		}
		return cmpEqual, nil
	case a.IsBigInt() && b.IsBigInt():
		return cmpFromInt(a.BigInt().Cmp(b.BigInt())), nil
	case a.IsBigInt():
		n, err := r.toNumber(b)
		if err != nil {
			return cmpUndefined, err
		}
		if math.IsNaN(n) {
			return cmpUndefined, nil
		}
		return cmpBigIntFloat(a.BigInt(), n), nil
	default:
		n, err := r.toNumber(a)
		if err != nil {
			return cmpUndefined, err
		}
		if math.IsNaN(n) {
			return cmpUndefined, nil
		}
		// Reverse the comparison, since the BigInt is on the right.
		switch cmpBigIntFloat(b.BigInt(), n) {
		case cmpLess:
			return cmpGreater, nil
		case cmpGreater:
			return cmpLess, nil
		}
		return cmpEqual, nil
	}
}

func cmpFromInt(c int) cmpResult {
	switch {
	case c < 0:
		return cmpLess
	case c > 0:
		return cmpGreater
	}
	return cmpEqual
}

// cmpBigIntFloat compares a BigInt with a finite or infinite number.
func cmpBigIntFloat(b *BigInt, f float64) cmpResult {
	switch {
	case math.IsInf(f, 1):
		return cmpLess
	case math.IsInf(f, -1):
		return cmpGreater
	}
	// Compare against the truncated value, then break a tie using the
	// fractional part, so that 1n < 1.5 is correct.
	trunc := math.Trunc(f)
	other, ok := bigIntFromFloat(trunc)
	if !ok {
		return cmpUndefined
	}
	if c := b.Cmp(other); c != 0 {
		return cmpFromInt(c)
	}
	switch {
	case f > trunc:
		return cmpLess
	case f < trunc:
		return cmpGreater
	}
	return cmpEqual
}

// callConversion uses the direct callback path for script methods.
// Keep the framed call at the depth limit and when metering.
// The instantiation keeps the helper outside the hot VM code.
func callConversion[_ any](r *Runtime, method, receiver Value) (Value, error) {
	if r.frameDepth < r.maxFrames && r.meter == nil {
		if fd := method.Object().fn(); fd != nil && fd.closure != nil {
			return r.callDirect(method, receiver, nil)
		}
	}
	return r.call(method, receiver, nil)
}

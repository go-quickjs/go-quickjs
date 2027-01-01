package vm

import (
	"math"
	"slices"
	"strconv"

	"github.com/go-quickjs/go-quickjs/internal/heap"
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

// atom is the atom of the hint's name.
func (h hint) atom() Atom {
	switch h {
	case hintNumber:
		return atomNumber
	case hintString:
		return atomString
	}
	return atomDefault
}

// toPrimitive converts a value to a primitive, consulting Symbol.toPrimitive
// first and then falling back to valueOf and toString in hint order.
func (r *Runtime) toPrimitive(v Value, h hint) (Value, error) {
	if !v.IsObject() {
		return v, nil
	}
	// One method's call, or a getter's, comes before the read of the next.
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(v.HeapValue())
	var err error
	method, plain := Undefined, false
	if o := v.Object(); r.objClass(o) == ClassObject {
		if k := r.conversionOf(o); k == nil {
			method, plain = plainConversion[struct{}](r, o, r.atoms.internSymbol(r.wellKnown.toPrimitive), h)
		} else if k.plain {
			method, plain = k.method(r, o, h == hintString), true
		}
	}
	if plain {
		v, err = r.convertMethods(v, h, method, true)
	} else {
		// A Symbol.toPrimitive method overrides the whole algorithm.
		symKey := r.atoms.internSymbol(r.wellKnown.toPrimitive)
		v, err = r.exoticToPrimitive(v, symKey, h)
	}
	r.heap.CloseHandleScope(sc)
	return v, err
}

// conversion is how the ordinary objects of a layout are converted to a
// primitive, for as long as no prototype on their chain changes.
type conversion struct {
	_     [0]func() // compared by nobody: no equality function
	shape *shape
	cell  *protoCell // the chain's
	// plain says that nothing on the chain has Symbol.toPrimitive, and that
	// valueOf and toString are data there: each the property at of holder, or
	// of the object itself where that is 0.
	plain  bool
	holder [2]Object // valueOf's and toString's
	at     [2]int32
}

// conversions are the conversions of the layouts met last, each at its number.
// A collection forgets them (sweepWeakCollections), so that they name nothing
// that died and keep nothing.
type conversions [8]conversion

// conversionOf is the conversion of o, of ClassObject, or nil where it is none
// to keep: that of an object whose layout is loose, changed in place, or whose
// chain has a prototype no cell is made for, such as a proxy. It is o's until
// anything is run: a method may change o, a prototype or, by a collection or a
// conversion of its own, what is remembered.
func (r *Runtime) conversionOf(o Object) *conversion {
	if k := r.knownConversion(o); k != nil {
		return k
	}
	return r.newConversion(o)
}

// knownConversion is the conversion of o, of ClassObject, where it is
// remembered and holds, or nil.
func (r *Runtime) knownConversion(o Object) *conversion {
	if s := r.objShape(o); s != nil && r.conversions != nil {
		if k := &r.conversions[s.num%uint32(len(r.conversions))]; k.shape == s && k.cell.valid {
			return k
		}
	}
	return nil
}

// method is the value of o's toString, or of its valueOf.
func (k *conversion) method(r *Runtime, o Object, toString bool) Value {
	i := 0
	if toString {
		i = 1
	}
	if h := k.holder[i]; h != 0 {
		o = h
	}
	return r.objValAt(o, int(k.at[i]))
}

//go:noinline
func (r *Runtime) newConversion(o Object) *conversion {
	if s := r.objShape(o); s == nil || s.loose || r.objFlags(o)&objPolyProto != 0 {
		return nil
	}
	cell := r.chainCell(r.objProto(o))
	if cell == nil {
		return nil
	}
	s := remember(r.rememberObj(o))
	k := conversion{shape: s, cell: cell, at: [2]int32{-1, -1}}
	sym := r.atoms.internSymbol(r.wellKnown.toPrimitive)
	k.plain = true
	for q := o; q != 0 && k.plain; q = r.objProto(q) {
		if r.objClass(q) != ClassObject || r.objFindOwn(q, sym) >= 0 {
			k.plain = false
		}
		for i, name := range [2]Atom{atomValueOf, atomToString} {
			if k.at[i] >= 0 {
				continue
			}
			at := r.objFindOwn(q, name)
			if at < 0 {
				continue
			}
			if r.objShape(q).keys[at].flags&(propAccessor|propPrivate|propUninit) != 0 {
				k.plain = false
			}
			if k.at[i] = at; q != o {
				k.holder[i] = q
			}
		}
	}
	k.plain = k.plain && k.at[0] >= 0 && k.at[1] >= 0
	if r.conversions == nil {
		r.conversions = new(conversions)
	}
	at := &r.conversions[s.num%uint32(len(r.conversions))]
	*at = k
	return at
}

// exoticToPrimitive is toPrimitive of an object v that may have a method under
// symKey, Symbol.toPrimitive's.
func (r *Runtime) exoticToPrimitive(v Value, symKey Atom, h hint) (Value, error) {
	exotic, err := r.getProp(v.Object(), symKey, v)
	if err != nil {
		return Undefined, err
	}
	if !exotic.IsNullish() {
		if !r.isCallable(exotic) {
			return Undefined, r.throwTypeError("Symbol.toPrimitive is not a function")
		}
		res, err := r.call(exotic, v, []Value{Str(r.keyText(h.atom()))})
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

// toPrimitives converts the operands of an operator, a and then b. The
// conversion of one may run script, and so a collection, while only Go
// holds the other: b before its turn, and what a became.
func (r *Runtime) toPrimitives(a, b Value, h hint) (pa, pb Value, err error) {
	if !b.IsHeapRef() {
		// Nothing of b to hold, nor of what a became, b converting to itself.
		pa, err = r.toPrimitive(a, h)
		return pa, b, err
	}
	if !a.IsHeapRef() {
		pb, err = r.toPrimitive(b, h)
		return a, pb, err
	}
	if !a.IsObject() && !b.IsObject() {
		return a, b, nil
	}
	pb = b
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(b.HeapValue())
	if pa, err = r.toPrimitive(a, h); err == nil {
		r.heap.PinValue(pa.HeapValue())
		pb, err = r.toPrimitive(b, h)
	}
	r.heap.CloseHandleScope(sc)
	if err != nil {
		return Undefined, Undefined, err
	}
	return pa, pb, nil
}

// toNumerics is toNumeric of an operator's operands, a and then b, held as
// toPrimitives holds them.
func (r *Runtime) toNumerics(a, b Value) (na, nb Value, err error) {
	nb = b
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(b.HeapValue())
	if na, err = r.toNumeric(a); err == nil {
		r.heap.PinValue(na.HeapValue())
		nb, err = r.toNumeric(b)
	}
	r.heap.CloseHandleScope(sc)
	if err != nil {
		return Undefined, Undefined, err
	}
	return na, nb, nil
}

// plainConversion reads an ordinary object's first conversion method
// while checking that no Symbol.toPrimitive overrides it. Even after
// finding the method the symbol must be absent up to the end of the
// chain. An accessor or an exotic object leaves both reads to getProp.
func plainConversion[_ any](r *Runtime, o Object, sym Atom, h hint) (Value, bool) {
	name := atomValueOf
	if h == hintString {
		name = atomToString
	}
	found := Undefined
	ok := false
	for o != 0 {
		oh := r.head(o)
		s := r.headShape(oh)
		if headClass(oh) != ClassObject {
			return Undefined, false
		}
		i := int32(-1)
		if s != nil && s.index == nil {
			for j, p := range r.headKeys(oh, s) {
				if p.key == sym {
					return Undefined, false
				}
				if p.key == name && p.flags&propDeleted == 0 {
					i = int32(j)
				}
			}
		} else if n := int(r.refs.PropsLen(oh)); n != 0 {
			if s.find(n, sym) >= 0 {
				return Undefined, false
			}
			if !ok {
				i = s.find(n, name)
			}
		}
		if i >= 0 && !ok {
			if s.keys[i].flags&(propAccessor|propPrivate|propUninit) != 0 {
				return Undefined, false
			}
			found, ok = r.headVal(oh, i), true
		}
		o = r.headProto(oh, s)
	}
	return found, ok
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
// may replace the second method or change the prototype: the second is read by
// what is remembered then, or looked up.
func (r *Runtime) convertMethods(v Value, h hint, method Value, known bool) (Value, error) {
	o := v.Object()
	order := [2]Atom{atomValueOf, atomToString}
	if h == hintString {
		order = [2]Atom{atomToString, atomValueOf}
	}
	for i, name := range order {
		if i != 0 && known {
			if k := r.knownConversion(o); k != nil && k.plain {
				method = k.method(r, o, name == atomToString)
			} else {
				known = false
			}
		}
		if !known {
			var err error
			method, err = r.getProp(o, name, v)
			if err != nil {
				return Undefined, err
			}
		}
		if !r.isCallable(method) {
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
		return jsnum.ToNumber(r.strFlatView(v.String())), nil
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
func (r *Runtime) numberString(f float64) String {
	// -0 is "0" as much as 0 is, so it may take 0's string.
	if i := uint32(f); float64(i) == f && i < 1024 {
		return r.intString(i)
	}
	if r.meter != nil {
		return r.formatNumber(f)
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
	if e.text != 0 && e.key == bits {
		return e.text
	}
	s := r.formatNumber(f)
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
	text           String
}

// formatNumber is ToString of a number, written into a FlatASCIIString in r.heap.
func (r *Runtime) formatNumber(f float64) String {
	if i := int64(f); float64(i) == f && f > -1<<53 && f < 1<<53 {
		var buf [24]byte
		return r.asciiString(jsnum.IntDigits(buf[:], i))
	}
	var buf [32]byte
	return r.asciiString(jsnum.AppendFloat(buf[:0], f))
}

// asciiString returns a String in r.heap for ASCII bytes b (using immortal
// refs for len <= 1, otherwise allocating a FlatASCIIString).
func (r *Runtime) asciiString(b []byte) String {
	n := len(b)
	if n == 0 {
		return r.emptyStr()
	}
	if n == 1 {
		return String(r.heap.ImmortalRefs().Chars[b[0]])
	}
	out, room := r.newFlatASCII(n)
	copy(room, b)
	return out
}

// keyString is the string of a key a script is handed to read the property
// by -- what for-in and Object.keys give it -- remembered with its atom, so
// that reading the property by it, o[k], finds the atom without looking
// the name up.
func (r *Runtime) keyString(k Atom) String {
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
func (r *Runtime) keyText(k Atom) String {
	var s String
	switch {
	case k.IsIndex() && k.Index() < 1024:
		s = r.intString(k.Index())
	case k.IsIndex():
		s = r.newString(r.atoms.name(k))
	default:
		if i := int(k); i < len(r.keyStrings) {
			s = r.keyStrings[i]
		}
		if s == 0 {
			s = r.newString(r.atoms.name(k))
			if int(k) >= len(r.keyStrings) {
				r.keyStrings = slices.Grow(r.keyStrings, int(k)+1-len(r.keyStrings))[:int(k)+1]
			}
			r.keyStrings[k] = s
			r.keyStringsNew = append(r.keyStringsNew, k)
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
	s    String
	_pad uint32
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
	// keyAddrShift is how far a string's offset in the heap, in bytes, is
	// shifted down, to its 16-byte granule, before keySet multiplies it;
	// refShift how far a Ref is shifted up to be one.
	keyAddrShift = 4
	refShift     = 3
)

// keySet is the index in keyAtoms of the first entry of key string s's set,
// by where it is in the engine's heap: its 16-byte granule multiplied by
// keySlotMul, the product's top bits the set's number. The offset itself
// multiplied, strings 144 bytes apart, made one after another, had their
// sets' numbers 63 apart, the same set but for the first: five keys a site
// used in turn had shared a set of four ways, each evicting another at
// every conversion, and native code had found none of them. The granule
// multiplied keeps what Fibonacci's multiplier is chosen for, neighbours
// spread evenly over the sets, at every multiple of 8 bytes up to 2 KiB
// (TestKeySetStrides): a mix that spread them as a random hash does had put
// more than four of 24 key strings a program made in one set in 1 runtime
// in 20 or so.
func keySet(s String) uint64 {
	return uint64(s) >> (keyAddrShift - refShift) * keySlotMul >> keySetShift << keyWaysLog
}

// keyFind is s's entry in keyAtoms, or nil where it has none. The way an
// entry has follows from the addresses of the strings remembered before it,
// which differ from process to process: each way is compared by itself, not
// in a loop, so that a way further costs a load and a compare alone.
func (r *Runtime) keyFind(s String) *keyAtom {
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
func (r *Runtime) intString(i uint32) String {
	if r.intStrings != nil && r.intStrings[i] != 0 {
		return r.intStrings[i]
	}
	return r.makeIntString(i)
}

func (r *Runtime) makeIntString(i uint32) String {
	if r.intStrings == nil {
		r.intStrings = new([1024]String)
	}
	s := r.newString(strconv.FormatUint(uint64(i), 10))
	r.intStrings[i] = s
	return s
}

// words are the strings wordString makes, by their index.
var words = [4]string{"undefined", "null", "false", "true"}

// wordString is the string of undefined, null, false or true, by its index
// in words, made once per runtime: `"" + flag` and String(x) of these are
// common enough that a string each time showed.
func (r *Runtime) wordString(i int) String {
	s := r.wordStrings[i]
	if s == 0 {
		s = r.newString(words[i])
		r.wordStrings[i] = s
	}
	return s
}

// unitString is the string of the code unit at i of s, which is in range: one
// of the runtime's own for an ASCII character, made the first time each is
// asked for -- s[i], charAt and split("") make them over and over -- and a
// substring otherwise.
func (r *Runtime) unitString(s String, i int) String {
	if !r.strASCII(s) && r.strLen(s) > 1 && (i == 0 || i == r.strLen(s)-1) && r.heap.CachedUnits16View(heap.Ref(s)) == nil {
		u := r.strEdgeUnit(s, i == 0)
		if u < 128 {
			return r.asciiCharString(byte(u))
		}
		if u < 256 {
			return r.latin1CharString(byte(u))
		}
		return r.fromUnits([]uint16{u})
	}
	switch u := r.strCharCodeAt(s, i); {
	case u < 128:
		return r.asciiCharString(byte(u))
	case u < 256:
		return r.latin1CharString(byte(u))
	}
	return r.kept(s, r.strSubstring(s, i, i+1))
}

// asciiCharString returns the process-wide immortal String of one ASCII byte.
func (r *Runtime) asciiCharString(b byte) String {
	return String(r.heap.ImmortalRefs().Chars[b])
}

// latin1CharString returns the process-wide immortal String of one Latin-1 byte (128..255).
func (r *Runtime) latin1CharString(u byte) String {
	return String(r.heap.ImmortalRefs().Chars[u])
}

func (r *Runtime) toString(v Value) (String, error) {
	if v.IsString() {
		return v.stringUnsafe(), nil
	}
	return r.toStringOf(v)
}

// toStringOf is toString for a value that is no string.
func (r *Runtime) toStringOf(v Value) (String, error) {
	switch v.Kind() {
	case KindNumber:
		return r.numberString(v.Number()), nil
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
		return 0, r.throwTypeError("cannot convert a symbol to a string")
	case KindBigInt:
		return r.bigStringOf(v, 10)
	}
	p, err := r.toPrimitive(v, hintString)
	if err != nil {
		return 0, err
	}
	if p.Kind() == v.Kind() {
		// toPrimitive returns anything that is not an object unchanged, so a
		// kind the switch above does not handle would recur forever. Nothing a
		// script can name reaches here; an engine bug might.
		return 0, r.throwTypeError("cannot convert %s to a string", r.describe(v))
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
	return r.atoms.internCopy(r.strFlatView(s)), nil
}

// stringKey is the atom of key string s, made where it has none: the one
// keyAtoms remembers with s, as toPropertyName finds it, or interned and
// then remembered, so that a key a define or a keyed write converts at
// every evaluation -- { [k]: v }, o[k] = v -- is not looked up in the atom
// table's maps each time. An entry that says s names no atom is written
// over by keyPut, which finds it: interning has made one.
func (r *Runtime) stringKey(s String) Atom {
	if e := r.keyFind(s); e != nil && !e.none {
		return e.atom
	}
	a := r.atoms.internCopy(r.strFlatView(s))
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
	// noAtom says the name was looked up and is no atom's (toPropertyName), so
	// that keyFor does not look again.
	noAtom bool
	// str is the name, a string's, or 0 where it is name: its text is copied
	// for a new atom alone.
	str  String
	name string
	sym  Symbol
}

// lookup is the atom of a name that says none, if there is one.
func (n *propertyName) lookup(r *Runtime) (Atom, bool) {
	switch {
	case n.noAtom:
		return 0, false
	case n.str != 0:
		return r.atoms.lookup(r.strFlatView(n.str))
	}
	return r.atoms.lookup(n.name)
}

// toPropertyName converts a key as toPropertyKey does, with the same calls
// to toString and valueOf, but makes no atom for it: into n, which is zero, a
// word at a time. A result of so many words is put together from registers and
// copied in pairs of them, a read that waits for the writes just made, which had
// been most of what a call of hasOwnProperty took.
func (r *Runtime) toPropertyName(v Value, n *propertyName) error {
	if v.IsString() { // most keys, asked before the kind, which many tests tell
		s := v.String()
		if e := r.keyFind(s); e != nil {
			if !e.none {
				n.atom, n.hasAtom = e.atom, true
				return nil
			}
			if e.atom == r.atoms.version() {
				n.str, n.noAtom = s, true
				return nil
			}
		}
		// Its atom remembered with the string, for its next conversion: a
		// constant key, as "a" in o converts at every evaluation, had been
		// a lookup of the atom table's map each time, a third of the in
		// operator's time. So is a key that has none, while the table gains
		// no atom: k in o, o[k], of keys no object has.
		if a, ok := r.atoms.lookup(r.strFlatView(s)); ok {
			r.keyPut(keyAtom{s: s, atom: a})
			n.atom, n.hasAtom = a, true
			return nil
		}
		r.keyPut(keyAtom{s: s, atom: r.atoms.version(), none: true})
		n.str, n.noAtom = s, true
		return nil
	}
	switch v.Kind() {
	case KindNumber:
		f := v.Number()
		if i := uint32(f); float64(i) == f && i < atomIndexTag {
			n.atom, n.hasAtom = Atom(atomIndexTag|i), true
			return nil
		}
		n.name = jsnum.FormatFloat(f)
		return nil
	case KindSymbol:
		n.sym = v.Symbol()
		return nil
	}
	p, err := r.toPrimitive(v, hintString)
	if err != nil {
		return err
	}
	if p.IsSymbol() {
		n.sym = p.Symbol()
		return nil
	}
	s, err := r.toString(p)
	if err != nil {
		return err
	}
	n.str = s
	return nil
}

// keyFor is the atom a name has, for reading, testing or deleting a property
// of o; false means it has none, and so o has no such property. A proxy on
// o's chain is asked about any key at all, and a deferred module namespace
// is evaluated by any string key, so there one is made.
func (r *Runtime) keyFor(o Object, n *propertyName) (Atom, bool) {
	if n.hasAtom {
		return n.atom, true
	}
	var a Atom
	var ok bool
	switch {
	case n.sym != 0:
		a, ok = r.atoms.ofSymbol(n.sym)
	default:
		a, ok = n.lookup(r)
	}
	if ok {
		return a, true
	}
	for p := o; p != 0; p = r.objProto(p) {
		if r.proxyOf(p) != nil || r.objClass(p) == ClassModuleNamespace {
			if n.sym != 0 {
				return r.atoms.internSymbol(n.sym), true
			}
			if n.str != 0 {
				return r.atoms.internCopy(r.strFlatView(n.str)), true
			}
			return r.atoms.intern(n.name), true
		}
	}
	return 0, false
}

// protoOfPrimitive is where a property of a primitive is looked for.
func (r *Runtime) protoOfPrimitive(v Value) Object {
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
	return 0
}

// toObject implements ToObject, wrapping a primitive in its object form.
func (r *Runtime) toObject(v Value) (Object, error) {
	switch v.Kind() {
	case KindObject:
		return v.Object(), nil
	case KindString:
		o := r.newObj(r.proto.str, ClassStringWrapper)
		r.setStringWrapper(o, v.String())
		return o, nil
	case KindNumber:
		o := r.newObj(r.proto.number, ClassNumberWrapper)
		r.objSetData(o, v.Number())
		return o, nil
	case KindBool:
		o := r.newObj(r.proto.boolean, ClassBooleanWrapper)
		r.objSetData(o, v.BoolValue())
		return o, nil
	case KindSymbol:
		o := r.newObj(r.proto.symbol, ClassSymbolWrapper)
		r.objSetData(o, &symbolBox{sym: v.Symbol()})
		return o, nil
	case KindBigInt:
		o := r.newObj(r.proto.bigint, ClassBigIntWrapper)
		r.objSetData(o, &bigIntBox{v: v})
		return o, nil
	}
	return 0, r.throwTypeError("cannot convert %s to an object", v.Kind())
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
	// One return, and no call of rawFloat, keep it inlined (intendedInlining).
	f = math.Float64frombits(uint64(v))
	if float64(int64(f)) != f {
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
		return r.StrictEquals(a, b), nil
	}

	switch {
	case (ak == KindNull && bk == KindUndefined) ||
		(ak == KindUndefined && bk == KindNull):
		return true, nil
	// Annex B: document.all is == to null and undefined, and to nothing
	// else it would not otherwise be.
	case ak == KindObject && (bk == KindNull || bk == KindUndefined):
		return r.objFlags(a.Object())&objHTMLDDA != 0, nil
	case bk == KindObject && (ak == KindNull || ak == KindUndefined):
		return r.objFlags(b.Object())&objHTMLDDA != 0, nil

	case ak == KindNumber && bk == KindString:
		return a.Number() == jsnum.ToNumber(r.strFlatView(b.String())), nil
	case ak == KindString && bk == KindNumber:
		return jsnum.ToNumber(r.strFlatView(a.String())) == b.Number(), nil

	case ak == KindBigInt && bk == KindString:
		o, ok, err := r.strToBigInt(b.String())
		return ok && r.bigValCmp(a, o) == 0, err
	case ak == KindString && bk == KindBigInt:
		o, ok, err := r.strToBigInt(a.String())
		return ok && r.bigValCmp(o, b) == 0, err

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
		pa, pb, err := r.toPrimitives(a, b, hintDefault)
		if err != nil {
			return false, err
		}
		return r.looseEquals(pa, pb)

	case ak == KindObject && (bk == KindNumber || bk == KindBigInt),
		ak == KindObject && bk == KindString,
		ak == KindObject && bk == KindSymbol:
		pa, pb, err := r.toPrimitives(a, b, hintDefault)
		if err != nil {
			return false, err
		}
		return r.looseEquals(pa, pb)

	case ak == KindBigInt && bk == KindNumber:
		return r.bigIntEqualsFloat(a, b.Number()), nil
	case ak == KindNumber && bk == KindBigInt:
		return r.bigIntEqualsFloat(b, a.Number()), nil
	}
	return false, nil
}

// bigIntEqualsFloat compares a BigInt with a number without losing precision,
// which matters because a BigInt can exceed the exactly representable range.
func (r *Runtime) bigIntEqualsFloat(b Value, f float64) bool {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return false
	}
	other, ok := r.bigIntValFromFloat(f)
	return ok && r.bigValCmp(b, other) == 0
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
	pa, pb, err := r.toPrimitives(a, b, hintNumber)
	if err != nil {
		return cmpUndefined, err
	}

	// Two strings compare by code unit, not numerically, which is why
	// "10" < "9" is true.
	if pa.IsString() && pb.IsString() {
		switch c := r.strCompare(pa.String(), pb.String()); {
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
		n, ok, err := r.strToBigInt(s.String())
		if err != nil {
			return cmpUndefined, err
		}
		if !ok {
			return cmpUndefined, nil
		}
		c := cmpFromInt(r.bigValCmp(n, other))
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
		return cmpFromInt(r.bigValCmp(a, b)), nil
	case a.IsBigInt():
		n, err := r.toNumber(b)
		if err != nil {
			return cmpUndefined, err
		}
		if math.IsNaN(n) {
			return cmpUndefined, nil
		}
		return r.cmpBigIntFloat(a, n), nil
	default:
		n, err := r.toNumber(a)
		if err != nil {
			return cmpUndefined, err
		}
		if math.IsNaN(n) {
			return cmpUndefined, nil
		}
		// Reverse the comparison, since the BigInt is on the right.
		switch r.cmpBigIntFloat(b, n) {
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
func (r *Runtime) cmpBigIntFloat(b Value, f float64) cmpResult {
	switch {
	case math.IsInf(f, 1):
		return cmpLess
	case math.IsInf(f, -1):
		return cmpGreater
	}
	// Compare against the truncated value, then break a tie using the
	// fractional part, so that 1n < 1.5 is correct.
	trunc := math.Trunc(f)
	other, ok := r.bigIntValFromFloat(trunc)
	if !ok {
		return cmpUndefined
	}
	if c := r.bigValCmp(b, other); c != 0 {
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
		if fd := r.objFn(method.Object()); fd != nil && fd.closure != nil {
			return r.callDirect(method, receiver, nil)
		}
	}
	return r.call(method, receiver, nil)
}

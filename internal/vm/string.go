package vm

import (
	"math"
	"math/bits"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bignum"
	"github.com/go-quickjs/go-quickjs/internal/jsnum"
	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// String is a JavaScript string.
//
// Two representation choices matter here.
//
// First, a string is stored as UTF-8 with a flag recording whether it is pure
// ASCII. JavaScript strings are sequences of UTF-16 code units, so indexing and
// length must be in code units; for ASCII, byte offsets and code-unit offsets
// coincide. Three-byte units also have a fixed stride. Indexing a variable-
// width string builds a UTF-16 side table on first access and caches it.
//
// Second, concatenation builds a rope rather than copying. Repeated `s += x` is
// the single most common way a script builds a large string, and copying on
// each step makes that quadratic. A rope defers the copy until something
// actually needs the bytes, at which point the whole tree is flattened once.
type String struct {
	// s is the flattened UTF-8 form. It is valid only when left is nil.
	s string
	// left is non-nil for an unflattened rope, whose right side is aux's
	// (rightSide).
	left *String
	// aux is a rope's right side, *String, or a flat string's code units,
	// *uint16, once units or codeUnits has made them, length of them
	// (units16): its own, or, for a cut by Substring, those of the string
	// it was cut from, from where it begins (withUnitsOf). One word for the
	// two, which no string has both of. Kept apart, a String took 56 bytes,
	// Go's size class of 64; one word, 48, the class below -- every string,
	// and the node every += makes.
	aux unsafe.Pointer
	// length is the length in UTF-16 code units, and is always valid, rope or
	// not, so that .length never forces a flatten.
	length int
	// ascii reports that every code unit is below 0x80, which makes indexing a
	// byte index. It is always valid.
	ascii bool
	// endsHigh and startsLow record an unpaired surrogate at either end.
	//
	// Joining a high surrogate to a low one makes a code point, and WTF-8
	// spells a code point one way -- so a concatenation across such a boundary
	// has to combine them, or the same string would have two encodings and
	// comparing them by bytes would say they differ. Both are always valid,
	// rope or not, so the check costs nothing on the ordinary path.
	endsHigh, startsLow bool
	// building marks a string an append makes, which appends grow in place
	// while nothing else can see it. There are two kinds, told apart by
	// tailed and by jitBuilder's list. One is native code's loop's (GoAppend,
	// jitAppend) until it freezes it (OpFreeze), or Go does, at any exit
	// from native code (jitFreezeBuilders). The other is a binding's
	// (strAppend) until a read of the binding freezes it (strFreeze).
	building bool
	// mark is the memory meter's, which it sets on a string it has counted.
	mark uint16
	// tailed says a string's right side is a strTail, which appends grow
	// while it is building, and which stays when it is read; ropes is how
	// many appends in a row have made a rope (strAppend) or, past strRooted,
	// the size of the root of a cut under a memory limit (keptCut), which is
	// never building. On a flat string with neither use it can count
	// the first reads near an end (nearPoint). The fields fill the struct to
	// the 48 bytes aux's comment is about.
	tailed bool
	ropes  uint8
}

// rightSide is a rope's right side.
func (s *String) rightSide() *String { return (*String)(s.aux) }

// units16 is a flat string's code units, if made, or nil, and nil for a
// rope, whose aux is its right side.
func (s *String) units16() *uint16 {
	if s.left != nil {
		return nil
	}
	return (*uint16)(s.aux)
}

// emptyString is shared, since scripts produce it constantly.
var emptyString = &String{ascii: true}

// maxStringLength is the longest a string may be, in code units: V8's,
// 2^29 - 24 -- or on a 32-bit platform 2^28 - 16 -- beyond which making one
// throws "Invalid string length". It keeps every length within an int, and
// a string doubled again and again from growing until writing it out
// exhausts the process, or a 32-bit one's address space.
const maxStringLength = is64Bit*(1<<29-24) + (1-is64Bit)*(1<<28-16)

// is64Bit is 1 where an int has 64 bits, and 0 where it has 32.
const is64Bit = math.MaxInt >> 62 & 1

// throwStringLength refuses a string longer than maxStringLength.
func (r *Runtime) throwStringLength() error {
	return r.throwRangeError("Invalid string length")
}

// builtString is the string a builder made, refused if it is too long.
func (r *Runtime) builtString(s string) (Value, error) {
	out := NewString(s)
	if out.length > maxStringLength {
		return Undefined, r.throwStringLength()
	}
	return Str(out), nil
}

// NewString returns a String for a Go string. A Go string may hold any
// bytes; a String's are canonical WTF-8, which every walk over them relies
// on, so a byte no UTF-8 sequence takes becomes U+FFFD, one for each such
// byte, as ranging over the Go string decodes it, and surrogates encoded
// one by one that make a pair become the pair's code point.
func NewString(s string) *String {
	if s == "" {
		return emptyString
	}
	i := wtf8.ASCIIPrefix(s)
	if i == len(s) {
		return &String{s: s, length: len(s), ascii: true}
	}
	n, canonical := wtf8.Scan(s[i:])
	if !canonical {
		s = s[:i] + wtf8.Canonical(s[i:])
	}
	ascii, length := false, i+n
	out := &String{s: s, length: length, ascii: ascii}
	if !ascii {
		out.endsHigh, out.startsLow = wtf8.UnpairedEnds(s)
	}
	return out
}

// scanString reports whether s is pure ASCII and how many UTF-16 code units it
// encodes. The two are computed together because both need one pass.
func scanString(s string) (ascii bool, length int) {
	// The common case is all-ASCII, so that is checked first.
	i := wtf8.ASCIIPrefix(s)
	if i == len(s) {
		return true, len(s)
	}
	return false, i + wtf8.Count(s[i:])
}

// Len returns the length in UTF-16 code units.
func (s *String) Len() int { return s.length }

// IsEmpty reports whether the string has no code units.
func (s *String) IsEmpty() bool { return s.length == 0 }

// Go returns the string as a Go string, flattening a rope if necessary.
func (s *String) Go() string {
	s.flatten()
	return s.s
}

// flatten collapses a rope into a single contiguous string.
//
// The tree is walked iteratively rather than recursively, because a rope built
// by repeated appends is a left-leaning chain as deep as the number of appends,
// and recursion would overflow the goroutine stack on a long enough loop. Such
// a chain is walked down its left spine, its buffer filled from the end, each
// node's right side written before its left: a stack of the nodes still to be
// written, which held every right side the spine had passed, had cost 40
// bytes a character of a string built a character at a time, and byteLen's
// as much again. Only a right side that is a rope itself is walked with one.
func (s *String) flatten() {
	if s.left == nil {
		return
	}
	b := make([]byte, s.byteLen())
	end := len(b)
	n := s
	for ; n.left != nil; n = n.left {
		end -= n.rightSide().writeTo(b[:end])
	}
	copy(b, n.s)
	s.s = unsafe.String(unsafe.SliceData(b), len(b))
	s.left, s.aux = nil, nil
}

// writeTo writes s at the end of b, which has room for it, and reports how
// many bytes it wrote.
func (s *String) writeTo(b []byte) int {
	if s.left == nil {
		return copy(b[len(b)-len(s.s):], s.s)
	}
	// From its last piece back: right before left.
	end := len(b)
	stack := make([]*String, 0, 16)
	stack = append(stack, s)
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if n.left == nil {
			end -= copy(b[end-len(n.s):end], n.s)
			continue
		}
		stack = append(stack, n.left, n.rightSide())
	}
	return len(b) - end
}

// byteLen sizes the flattening buffer. ASCII has one byte per code unit;
// other strings need the byte lengths of their leaves.
func (s *String) byteLen() int {
	if s.ascii {
		return s.length
	}
	total := 0
	n := s
	for ; n.left != nil; n = n.left {
		r := n.rightSide()
		if r.left == nil {
			total += len(r.s)
			continue
		}
		stack := make([]*String, 0, 16)
		stack = append(stack, r)
		for len(stack) > 0 {
			m := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if m.left == nil {
				total += len(m.s)
				continue
			}
			stack = append(stack, m.rightSide(), m.left)
		}
	}
	return total + len(n.s)
}

// ropeThreshold is the length in bytes from which a concatenation is a rope
// rather than a copy.
const ropeThreshold = 64

// Concat returns the concatenation of two strings.
//
// Short results are copied immediately; only a result long enough for the
// deferred copy to pay off becomes a rope. This keeps small concatenations from
// paying for a node they will flatten on the next operation anyway.
func (s *String) Concat(t *String) *String {
	switch {
	case s.length == 0:
		return t
	case t.length == 0:
		return s
	}
	if s.endsHigh && t.startsLow {
		// The join makes a code point out of two halves, which WTF-8 spells as
		// one sequence rather than two. The halves come off the ends and go
		// back as one, leaving the rest of either rope as it is: flattening
		// both made building a string a half at a time quadratic.
		hi, lo := s.lastLeaf().s, t.firstLeaf().s
		pair := NewString(wtf8.Join(hi[len(hi)-3:], lo[:3]))
		return s.withoutLast().Concat(pair).Concat(t.withoutFirst())
	}
	ascii := s.ascii && t.ascii
	length := s.length + t.length

	if n := s.byteLenShallow() + t.byteLenShallow(); n < ropeThreshold {
		out, b := newStringBytes(n)
		out.length, out.ascii, out.endsHigh, out.startsLow = length, ascii, t.endsHigh, s.startsLow
		copy(b[copy(b, s.Go()):], t.Go())
		out.s = unsafe.String(unsafe.SliceData(b), n)
		return out
	}
	out := &String{length: length, ascii: ascii,
		endsHigh: t.endsHigh, startsLow: s.startsLow}
	out.left, out.aux = s, unsafe.Pointer(t)
	return out
}

// newStringBytes makes a String with room for n bytes in the same
// allocation, n at most 80, and returns them to be filled before the String
// is given them: a short string is then one allocation rather than two. Each
// room fills its String up to one of Go's size classes, on a 64-bit platform.
func newStringBytes(n int) (*String, []byte) {
	switch {
	case n <= 16:
		x := new(struct {
			String
			b [16]byte
		})
		return &x.String, x.b[:n]
	case n <= 32:
		x := new(struct {
			String
			b [32]byte
		})
		return &x.String, x.b[:n]
	case n <= 48:
		x := new(struct {
			String
			b [48]byte
		})
		return &x.String, x.b[:n]
	case n <= 64:
		x := new(struct {
			String
			b [64]byte
		})
		return &x.String, x.b[:n]
	}
	x := new(struct {
		String
		b [80]byte
	})
	return &x.String, x.b[:n]
}

// newFlatBytes makes a flat String of n bytes, n > 0, and returns them to be
// filled before the String is given them (setBytes): in one allocation where
// n is at most 80 (newStringBytes), and otherwise the String and the bytes.
// The caller sets the String's length and flags.
func newFlatBytes(n int) (*String, []byte) {
	if n <= 80 {
		return newStringBytes(n)
	}
	return new(String), make([]byte, n)
}

// setBytes gives s the bytes newFlatBytes made it, which are not written
// again.
func (s *String) setBytes(b []byte) { s.s = unsafe.String(unsafe.SliceData(b), len(b)) }

// fillRepeat fills b with copies of t, the last cut where b ends: doubling
// what it has written, as strings.Repeat does, a copy at a time.
func fillRepeat(b []byte, t string) {
	if len(t) == 1 {
		for i := range b {
			b[i] = t[0]
		}
		return
	}
	n := copy(b, t)
	for n < len(b) {
		n += copy(b[n:], b[:n])
	}
}

// A lone surrogate is three bytes of WTF-8, and the four functions below find
// and take off the one at either end of a string without flattening it.

// lastLeaf is the piece of a rope its last code unit is in.
func (s *String) lastLeaf() *String {
	for s.left != nil {
		s = s.rightSide()
	}
	return s
}

// firstLeaf is the piece of a rope its first code unit is in.
func (s *String) firstLeaf() *String {
	for s.left != nil {
		s = s.left
	}
	return s
}

// trimSurrogate drops a lone surrogate from a flat leaf, from the start
// when from is 3 and otherwise from the end. Its three bytes account for
// one code unit, so neither the length nor the ASCII test needs a scan.
func (s *String) trimSurrogate(from int) *String {
	if s.length == 1 {
		return emptyString
	}
	n := len(s.s) - 3
	return s.cut(new(String), from, from+n, s.length-1, n == s.length-1)
}

// withoutLast is s without the lone high surrogate it ends with.
func (s *String) withoutLast() *String {
	var spine []*String
	for s.left != nil {
		spine = append(spine, s)
		s = s.rightSide()
	}
	out := s.trimSurrogate(0)
	for i := len(spine) - 1; i >= 0; i-- {
		out = spine[i].left.Concat(out)
	}
	return out
}

// withoutFirst is s without the lone low surrogate it starts with.
func (s *String) withoutFirst() *String {
	var spine []*String
	for s.left != nil {
		spine = append(spine, s)
		s = s.left
	}
	out := s.trimSurrogate(3)
	for i := len(spine) - 1; i >= 0; i-- {
		out = out.Concat(spine[i].rightSide())
	}
	return out
}

// prefix is at most the first max bytes of s, cut where a character begins,
// read off a rope without flattening it.
func (s *String) prefix(max int) string {
	if s.left == nil && len(s.s) <= max {
		return s.s
	}
	var sb strings.Builder
	stack := []*String{s}
	for len(stack) > 0 && sb.Len() < max {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if n.left == nil {
			sb.WriteString(n.s[:min(len(n.s), max-sb.Len())])
			continue
		}
		stack = append(stack, n.rightSide(), n.left)
	}
	// A character cut short is left out.
	out := sb.String()
	i := len(out) - 1
	for i > 0 && out[i]&0xC0 == 0x80 {
		i--
	}
	if i >= 0 && i+utf8SeqLen(out[i]) > len(out) {
		out = out[:i]
	}
	return out
}

// utf8SeqLen is how long a UTF-8 sequence is that begins with b.
func utf8SeqLen(b byte) int {
	switch {
	case b < 0xC0:
		return 1
	case b < 0xE0:
		return 2
	case b < 0xF0:
		return 3
	}
	return 4
}

// partsBuilder assembles a string out of pieces a script can see, joining the
// halves of a surrogate pair that meet at a boundary.
//
// A string is its code units, so two halves that meet are the character the
// pair spells -- and a character has one WTF-8 spelling, without which two
// strings with the same code units would not compare equal. The last piece is
// held back rather than written, so that the one after it can still be joined
// to it; everything before is already settled.
//
// What it writes is charged to its runtime's memory limit as it goes (see
// heldMeter), so it is made by Runtime.newParts.
type partsBuilder struct {
	meter heldMeter
	sb    strings.Builder
	last  string
	// endsHigh records that the piece held back ends with an unpaired high
	// surrogate, which is the only thing the next piece could complete.
	endsHigh bool
	// counting records that what has been written is long enough for its
	// code units to be counted, and units is how many sb holds.
	counting bool
	units    int
}

// newParts is a builder whose output is charged to r.
func (r *Runtime) newParts() partsBuilder { return partsBuilder{meter: heldMeter{r: r}} }

// Grow makes room for n more bytes, charging them first.
func (b *partsBuilder) Grow(n int) error {
	if err := b.meter.charge(b.sb.Len() + len(b.last) + n); err != nil {
		return err
	}
	b.sb.Grow(n)
	return nil
}

// check reports a builder that has written more than a string may hold, or
// more than its runtime's memory limit allows, which a builder asks as it
// goes so that it gives up before it has built what could never be
// returned.
func (b *partsBuilder) check() error {
	if b.overlong() {
		return b.meter.r.throwStringLength()
	}
	return b.meter.charge(b.sb.Len() + len(b.last))
}

// overlong reports whether what has been written is already too long to be
// a string, which a builder asks as it goes so that it gives up before it has
// built what could never be returned. A code unit takes at least a byte, so
// nothing is counted until there are more bytes than a string may have code
// units; from then on the code units are counted as they are written.
func (b *partsBuilder) overlong() bool {
	if b.sb.Len()+len(b.last) <= maxStringLength {
		return false
	}
	if !b.counting {
		b.counting = true
		_, b.units = scanString(b.sb.String())
	}
	_, last := scanString(b.last)
	return b.units+last > maxStringLength
}

// flush writes the piece held back.
func (b *partsBuilder) flush() {
	b.sb.WriteString(b.last)
	if b.counting {
		_, n := scanString(b.last)
		b.units += n
	}
}

// WriteString adds a piece.
func (b *partsBuilder) WriteString(s string) {
	if s == "" {
		return
	}
	endsHigh, startsLow := wtf8.UnpairedEnds(s)
	b.write(s, endsHigh, startsLow)
}

// WriteStr adds a String, whose unpaired ends it knows already.
func (b *partsBuilder) WriteStr(s *String) {
	if s.length != 0 {
		b.write(s.Go(), s.endsHigh, s.startsLow)
	}
}

// write adds a piece that is not empty, with its unpaired ends.
func (b *partsBuilder) write(s string, endsHigh, startsLow bool) {
	if b.endsHigh && startsLow {
		// Only the two boundary units can change. Commit the prefix and
		// their pair now so a chain of joins copies each piece once.
		at := len(b.last) - 3
		hi, _ := wtf8.DecodeSurrogateAt(b.last, at)
		lo, _ := wtf8.DecodeSurrogateAt(s, 0)
		b.last = b.last[:at]
		b.flush()
		b.sb.WriteRune(utf16.DecodeRune(hi, lo))
		if b.counting {
			b.units += 2
		}
		b.last, b.endsHigh = s[3:], endsHigh
		return
	}
	b.flush()
	b.last, b.endsHigh = s, endsHigh
}

// String returns what has been written.
func (b *partsBuilder) String() string {
	b.flush()
	b.last, b.endsHigh = "", false
	return b.sb.String()
}

// copyJoinPart copies short pieces with fixed-width loads and stores.
func copyJoinPart(dst []byte, s string) int {
	switch len(s) {
	case 1:
		dst[0] = s[0]
	case 2:
		copy(dst[:2], s[:2])
	case 3:
		copy(dst[:3], s[:3])
	case 4:
		copy(dst[:4], s[:4])
	default:
		return copy(dst, s)
	}
	return len(s)
}

// joinASCII copies flat ASCII pieces into one result. Keeping each piece
// short leaves a concat around a long string free to build a rope. The
// bound on the number also bounds the size calculation on 32-bit hosts.
func joinASCII(prefix string, parts []Value, sep string) *String {
	if len(parts) == 0 || len(parts) > 1<<16 || len(prefix) >= longJoinPart || len(sep) >= longJoinPart {
		return nil
	}
	size := len(prefix) + (len(parts)-1)*len(sep)
	for _, v := range parts {
		s := v.String()
		if s == nil || !s.ascii || s.left != nil || len(s.s) >= longJoinPart {
			return nil
		}
		size += len(s.s)
	}
	if size == 0 {
		return emptyString
	}
	out, b := newFlatBytes(size)
	// The size pass checked each payload, and copying calls no script.
	n := copy(b, prefix)
	if len(sep) == 0 {
		for _, v := range parts {
			n += copyJoinPart(b[n:], (*String)(v.ref).s)
		}
	} else {
		for i, v := range parts {
			if i > 0 {
				n += copy(b[n:], sep)
			}
			n += copyJoinPart(b[n:], (*String)(v.ref).s)
		}
	}
	out.length, out.ascii = size, true
	out.setBytes(b)
	return out
}

// joinParts is joinValues, the join charged to r's memory limit first: a
// template can repeat one string any number of times, and writes out all
// of them.
//
// A join with a long part is made as + makes it, a pair at a time, which
// for a long string is a rope over it rather than a copy of it: a loop
// that wraps a string, s = '(' + s + ')', would otherwise copy all of it
// every time round.
func (r *Runtime) joinParts(parts []Value) (*String, error) {
	for _, p := range parts {
		if p.IsString() && p.String().byteLenShallow() >= longJoinPart {
			return r.joinPairwise(parts)
		}
	}
	if r.meter != nil {
		n := 0
		for _, p := range parts {
			if p.IsString() {
				n += guessBytes(p.String())
			} else {
				n += 24
			}
		}
		h := heldMeter{r: r}
		if err := h.charge(n); err != nil {
			return nil, err
		}
	}
	return r.joinMemoized(parts), nil
}

// longJoinPart is the length in bytes from which a part of a join is
// joined to the others as a rope rather than copied with them.
const longJoinPart = 4 * ropeThreshold

// joinPairwise is joinParts for parts of which one is long: each is joined
// to what the ones before it made as + joins two strings, charged as it
// charges them.
func (r *Runtime) joinPairwise(parts []Value) (*String, error) {
	out := emptyString
	for _, p := range parts {
		var s *String
		if p.IsString() {
			s = p.String()
		} else {
			s = r.numberString(p.Number())
		}
		var err error
		if out, err = r.concat(out, s); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// joinValues builds the string a template literal produces.
//
// The pieces go into one buffer rather than being concatenated in turn: a
// template with k substitutions would otherwise build k intermediate strings,
// and a number among them would cost a string of its own before being copied
// into the next. Every part must already be a string or a number -- the caller
// converts anything else first, because a toString may run user code and when
// it does is fixed.
func joinValues(parts []Value) *String {
	if len(parts) == 0 {
		return emptyString
	}

	// A join that pairs a trailing high surrogate with a leading low one makes
	// one code point out of two halves, which WTF-8 spells as a single
	// sequence. It is rare, and Concat already knows how.
	size, prevHigh := 0, false
	for _, p := range parts {
		if !p.IsString() {
			// A number's text is short and ASCII, so it can neither pair with
			// a surrogate nor be worth measuring exactly.
			size += 24
			prevHigh = false
			continue
		}
		s := p.String()
		if s.length == 0 {
			// Nothing of it keeps the halves of a pair apart.
			continue
		}
		if prevHigh && s.startsLow {
			return concatPairwise(parts)
		}
		size += s.byteLenShallow()
		prevHigh = s.endsHigh
	}

	if size <= 72 {
		return joinShort(parts)
	}
	var sb strings.Builder
	sb.Grow(size)
	units, ascii, startsLow, endsHigh := 0, true, false, false
	var tmp [32]byte
	for _, p := range parts {
		if !p.IsString() {
			b := jsnum.AppendFloat(tmp[:0], p.Number())
			sb.Write(b)
			units += len(b)
			endsHigh = false
			continue
		}
		s := p.String()
		if units == 0 {
			// The first part with text starts the join (joinShort).
			startsLow = s.startsLow
		}
		if s.length != 0 {
			endsHigh = s.endsHigh
		}
		sb.WriteString(s.Go())
		units += s.length
		ascii = ascii && s.ascii
	}
	if units == 0 {
		return emptyString
	}
	return &String{s: sb.String(), length: units, ascii: ascii, startsLow: startsLow, endsHigh: endsHigh}
}

// joinShort is joinValues for a join of at most 72 bytes, as most are: the
// text is put together on the stack and copied into the String's own
// allocation, one allocation where a builder and the String are two.
func joinShort(parts []Value) *String {
	var buf [72]byte
	b := buf[:0]
	units, ascii, startsLow, endsHigh := 0, true, false, false
	for _, p := range parts {
		if !p.IsString() {
			n := len(b)
			b = jsnum.AppendFloat(b, p.Number())
			units += len(b) - n
			endsHigh = false
			continue
		}
		s := p.String()
		if len(b) == 0 {
			// The first part with text starts the join; an empty one
			// before it has no unpaired half.
			startsLow = s.startsLow
		}
		if s.length != 0 {
			endsHigh = s.endsHigh
		}
		b = append(b, s.Go()...)
		units += s.length
		ascii = ascii && s.ascii
	}
	if units == 0 {
		return emptyString
	}
	var out *String
	if len(b) <= 72 {
		var room []byte
		out, room = newStringBytes(len(b))
		copy(room, b)
		out.s = unsafe.String(unsafe.SliceData(room), len(b))
	} else {
		// The measure joinValues made is an upper bound, so this is not
		// reached; it is here so that it cannot go wrong if it ever were.
		out = &String{s: string(b)}
	}
	out.length, out.ascii = units, ascii
	out.startsLow, out.endsHigh = startsLow, endsHigh
	return out
}

// concatPairwise joins the parts one at a time, which is what a join across a
// surrogate pair needs.
func concatPairwise(parts []Value) *String {
	out := emptyString
	for i, p := range parts {
		s := p.String()
		if !p.IsString() {
			s = NewString(jsnum.FormatFloat(p.Number()))
		}
		if i == 0 {
			out = s
			continue
		}
		out = out.Concat(s)
	}
	return out
}

// byteLenShallow returns the byte length without walking a rope, which is all
// Concat needs for its size heuristic.
func (s *String) byteLenShallow() int {
	if s.left == nil {
		return len(s.s)
	}
	// A rope is already at least the threshold, so any large value works.
	return 1 << 20
}

// units returns the UTF-16 code units, building and caching them for a
// non-ASCII string.
func (s *String) units() []uint16 {
	if s.ascii {
		return nil
	}
	return s.cachedUnits()
}

// cachedUnits is the string's code units, which are made the first time
// they are asked for and kept. The string is not empty.
func (s *String) cachedUnits() []uint16 {
	if s.units16() == nil {
		u := wtf8.DecodeUTF16(s.Go(), s.length)
		s.aux = unsafe.Pointer(unsafe.SliceData(u))
	}
	return unsafe.Slice(s.units16(), s.length)
}

// codeUnits returns the UTF-16 code units of the string, caching them.
//
// It differs from units in answering for an ASCII string too: indexing one does
// not need the units, but matching a pattern against it does, and matching the
// same string over and over is what a program does with a pattern. The slice is
// the string's own and must not be written to.
func (s *String) codeUnits() []uint16 {
	if s.length == 0 {
		// Nothing to cache -- and the empty string is shared by every
		// runtime, which a write to it would race between.
		return nil
	}
	return s.cachedUnits()
}

// edgeUnit reads either end without making a UTF-16 copy of the
// string. The last character begins at most four bytes from the end.
func (s *String) edgeUnit(first bool) uint16 {
	// Read just the child at the requested end. Flatten it once rather
	// than walking the spine again on every read.
	if s.left != nil {
		edge := s.left
		if !first {
			edge = s.rightSide()
		}
		if edge.length != 0 {
			s = edge
		}
	}
	text := s.Go()
	if !first {
		i := len(text) - 1
		for !utf8.RuneStart(text[i]) {
			i--
		}
		text = text[i:]
	}
	c, _ := wtf8.DecodeRune(text)
	if c <= 0xffff {
		return uint16(c)
	}
	hi, lo := utf16.EncodeRune(c)
	if first {
		return uint16(hi)
	}
	return uint16(lo)
}

// threeByteUnits reports whether each code unit of a nonempty flat
// string occupies three bytes. This is the most any one unit takes:
// even a surrogate pair takes only four bytes for its two units.
// A lone surrogate takes three, just like any other unit above 0x7ff.
func (s *String) threeByteUnits() bool {
	return s.left == nil && len(s.s) == 3*s.length
}

func (s *String) threeByteUnit(i int) int {
	b := s.s[3*i : 3*i+3]
	return int(b[0]&15)<<12 | int(b[1]&63)<<6 | int(b[2]&63)
}

// CharCodeAt returns the UTF-16 code unit at i, or -1 if i is out of range.
func (s *String) CharCodeAt(i int) int {
	if i < 0 || i >= s.length {
		return -1
	}
	if s.ascii {
		s.flatten()
		return int(s.s[i])
	}
	// Flatten a rope: the handlers and compiled code read the units after
	// this one themselves, but only in a flat string.
	s.flatten()
	if s.threeByteUnits() {
		return s.threeByteUnit(i)
	}
	if s.aux == nil {
		if c := s.nearPoint(i); c >= 0 {
			if c > 0xffff {
				c, _ = utf16.EncodeRune(c)
			}
			return int(c)
		}
	}
	return int(s.cachedUnits()[i])
}

// CodePointAt returns the code point beginning at i, combining a surrogate pair
// when one starts there.
func (s *String) CodePointAt(i int) rune {
	if i < 0 || i >= s.length {
		return -1
	}
	s.flatten()
	if s.ascii {
		return rune(s.s[i])
	}
	if s.threeByteUnits() {
		return rune(s.threeByteUnit(i))
	}
	if s.aux == nil {
		if c := s.nearPoint(i); c >= 0 {
			return c
		}
	}
	u := s.units()
	c := rune(u[i])
	if utf16.IsSurrogate(c) && i+1 < len(u) {
		if r := utf16.DecodeRune(c, rune(u[i+1])); r != utf8.RuneError {
			return r
		}
	}
	return c
}

// Substring returns the code units in [start, end).
func (s *String) Substring(start, end int) *String {
	if start < 0 {
		start = 0
	}
	if end > s.length {
		end = s.length
	}
	if start >= end {
		return emptyString
	}
	if start == 0 && end == s.length {
		return s
	}
	if s.ascii {
		s.flatten()
		return &String{s: s.s[start:end], length: end - start, ascii: true}
	}
	if from, to, ascii, ok := s.sharedSubstring(start, end); ok {
		return s.cut(new(String), from, to, end-start, ascii).withUnitsOf(s, start)
	}
	if s.threeByteUnits() {
		// Keep a distant cut independent of the original allocation,
		// as fromUnits does for a variable-width string.
		out, b := newFlatBytes(3 * (end - start))
		copy(b, s.s[3*start:3*end])
		out.setBytes(b)
		out.length = end - start
		out.endsHigh, out.startsLow = wtf8.UnpairedEnds(out.s)
		return out
	}
	// Slicing UTF-16 can split a surrogate pair, which is legal in JavaScript
	// and produces a lone surrogate. utf16.Decode maps those to U+FFFD, so the
	// pieces are re-encoded unit by unit to preserve them.
	return fromUnits(s.units()[start:end])
}

// substringInto is Substring written into dst where it would make a String
// of its own, which is then dst; a caller with room for one in an allocation
// it makes anyway saves the String one. A cut so, a piece of a match's
// result, does not take s's code units (withUnitsOf): pieces are short and
// many to a match, and each pointer would keep all of s's units alive for
// its few and be one more for the collector to mark -- a split of text not
// ASCII into its pieces ran 6% slower so, for no copy saved in any suite.
func (s *String) substringInto(dst *String, start, end int) *String {
	if start < 0 || end > s.length || start >= end || start == 0 && end == s.length {
		return s.Substring(start, end)
	}
	if s.ascii {
		s.flatten()
		*dst = String{s: s.s[start:end], length: end - start, ascii: true}
		return dst
	}
	if from, to, ascii, ok := s.sharedSubstring(start, end); ok {
		return s.cut(dst, from, to, end-start, ascii)
	}
	return s.Substring(start, end)
}

// withUnitsOf has c, a cut of s not ASCII that begins at s's code unit
// start, share s's code units, where s has made them: a pointer into them,
// which every reader of c's units, native code's too, reads as c's own
// length of them. A lexer's chunk = code.slice(i), matched by a pattern,
// takes the source's so, rather than make a copy of all of the rest of the
// source for each token. They keep s's alive, as c's bytes keep s's bytes.
func (c *String) withUnitsOf(s *String, start int) *String {
	if u := s.units16(); u != nil && !c.ascii {
		c.aux = unsafe.Pointer(&unsafe.Slice(u, s.length)[start])
	}
	return c
}

// cut makes dst bytes [from, to) of s, length code units long, as
// sharedSubstring found them.
func (s *String) cut(dst *String, from, to, length int, ascii bool) *String {
	*dst = String{s: s.s[from:to], length: length, ascii: ascii}
	if !ascii {
		dst.endsHigh, dst.startsLow = wtf8.UnpairedEnds(dst.s)
	}
	return dst
}

// shareableStart says whether a cut is to share its string's bytes, which
// keeps them alive: a piece far from the start, and short, is made anew
// from the code units instead, rather than keep the whole string for it.
func shareableStart(start, end int) bool { return start <= 4*(end-start)+64 }

// sharedSubstring finds where in the bytes of a string that is not all ASCII
// code units [start, end) are, so that Substring can cut them from its bytes
// as it does an ASCII one's rather than encode them again from its code
// units, and whether they are all ASCII. It cannot where either end falls
// between the halves of a pair, which WTF-8 spells as one code point, and
// will not share a short piece far from the start (shareableStart). It is
// given 0 <= start < end <= s.length, and flattens s. On failure to is zero
// unless only the end splits a pair, in which case [from, to) includes the
// whole pair.
func (s *String) sharedSubstring(start, end int) (from, to int, ascii, ok bool) {
	if end <= 8 {
		// A cut that ends in the text's first eight units, which is near
		// enough the start to share (shareableStart), is stepped to from
		// there.
		s.flatten()
		if b := s.s; len(b) != 3*s.length {
			return substringNear(b, 0, 0, start, end)
		}
		return 3 * start, 3 * end, false, true
	}
	if !shareableStart(start, end) {
		return 0, 0, false, false
	}
	s.flatten()
	if s.threeByteUnits() {
		return 3 * start, 3 * end, false, true
	}
	return s.sharedFar(start, end)
}

// sharedFar is sharedSubstring of a cut that ends past the text's first
// eight units: each end counted to from the nearer known position, the
// text's start or end, or for the cut's end its start.
func (s *String) sharedFar(start, end int) (from, to int, ascii, ok bool) {
	b, n := s.s, s.length
	i, u := 0, 0
	if start > n-start {
		i, u = unitsBack(b, len(b), n, start)
	}
	if end-start <= n-end {
		return substringFar(b, i, u, start, end)
	}
	if from, ok = seekUnit(b, i, u, start); !ok {
		return 0, 0, false, false
	}
	to = len(b)
	if end < n {
		if to, ok = seekUnitBack(b, len(b), n, end); !ok {
			return from, to + 4, false, false
		}
	}
	return from, to, to-from == end-start, true
}

// substringBounds locates a cut in flat text, starting at a known
// character boundary, byte i and code unit u: a sequence at a time from
// the leads, where its end is near, eight units on at most (substringNear);
// a word at a time first where it is not (substringFar). Success leaves
// the next boundary at byte to and code unit end. Text whose bytes are as
// many as its units is all ASCII: any other unit takes two bytes at least.
func substringBounds(b string, i, u, start, end int) (from, to int, ascii, ok bool) {
	if end-u > 8 {
		return substringFar(b, i, u, start, end)
	}
	return substringNear(b, i, u, start, end)
}

// substringNear is substringBounds of a cut whose end is eight units on
// at most, which calls nothing.
func substringNear(b string, i, u, start, end int) (from, to int, ascii, ok bool) {
	for u < start {
		switch c := b[i]; {
		case c < 0x80:
			i++
		case c < 0xE0:
			i += 2
		case c < 0xF0:
			i += 3
		default:
			if u+1 == start {
				return 0, 0, false, false
			}
			i += 4
			u++
		}
		u++
	}
	from = i
	for u < end {
		switch c := b[i]; {
		case c < 0x80:
			i++
		case c < 0xE0:
			i += 2
		case c < 0xF0:
			i += 3
		default:
			if u+1 == end {
				return from, i + 4, false, false
			}
			i += 4
			u++
		}
		u++
	}
	return from, i, i-from == end-start, true
}

// substringFar is substringBounds of a cut whose end is more than eight
// units on: words counted to each end while it is far (unitsOn), and the
// units left stepped over a sequence at a time.
func substringFar(b string, i, u, start, end int) (from, to int, ascii, ok bool) {
	if start-u > 8 {
		i, u = unitsOn(b, i, u, start)
	}
	for u < start {
		switch c := b[i]; {
		case c < 0x80:
			i++
		case c < 0xE0:
			i += 2
		case c < 0xF0:
			i += 3
		default:
			if u+1 == start {
				return 0, 0, false, false
			}
			i += 4
			u++
		}
		u++
	}
	from = i
	if end-u > 8 {
		i, u = unitsOn(b, i, u, end)
	}
	for u < end {
		switch c := b[i]; {
		case c < 0x80:
			i++
		case c < 0xE0:
			i += 2
		case c < 0xF0:
			i += 3
		default:
			if u+1 == end {
				return from, i + 4, false, false
			}
			i += 4
			u++
		}
		u++
	}
	return from, i, i-from == end-start, true
}

// unitSlice is the WTF-8 text of code units [i, j) of s, whose code units are
// units. Text that is all ASCII is its own code units, and is cut rather than
// encoded again.
func (s *String) unitSlice(units []uint16, i, j int) string {
	if s.ascii {
		return s.Go()[i:j]
	}
	return wtf8.FromUTF16(units[i:j])
}

// fromUnits builds a String from UTF-16 code units.
//
// Slicing between the halves of a surrogate pair is legal in JavaScript and
// yields a lone surrogate, so the encoder must preserve one rather than
// substituting U+FFFD.
func fromUnits(u []uint16) *String {
	s, ascii := wtf8.FromUTF16ASCII(u)
	out := &String{s: s, length: len(u), ascii: ascii}
	if !out.ascii {
		// Which halves are unpaired is what a concatenation looks at, so a
		// string built here has to know as much about itself as one built by
		// NewString does.
		out.endsHigh, out.startsLow = wtf8.UnpairedEnds(s)
	}
	return out
}

// hasAt reports whether code units [i, i+t.Len()) of s are t's, where
// 0 <= i and i+t.Len() <= s.Len(): Substring(i, i+t.Len()).Equals(t),
// as startsWith and endsWith ask it, without making the substring. A
// piece of s whose ends fall between characters is its bytes, which are
// t's if their code units are: WTF-8 spells code units one way.
func (s *String) hasAt(t *String, i int) bool {
	n := t.length
	switch {
	case n == 0:
		return true
	case s.ascii:
		return t.ascii && s.Go()[i:i+n] == t.Go()
	case i == 0 && n == s.length:
		return s.Equals(t)
	}
	if from, to, _, ok := s.sharedSubstring(i, i+n); ok {
		return s.s[from:to] == t.Go()
	}
	u := s.units()[i : i+n]
	if t.ascii {
		g := t.Go()
		for k, c := range u {
			if c != uint16(g[k]) {
				return false
			}
		}
		return true
	}
	for k, c := range t.units() {
		if c != u[k] {
			return false
		}
	}
	return true
}

// Equals reports whether two strings have the same code units.
func (s *String) Equals(t *String) bool {
	if s == t {
		return true
	}
	if t == nil || s.length != t.length {
		return false
	}
	// Two flat strings, as a character a parser compares with a literal
	// mostly is, are compared as they are: Json's tokenizer had spent half
	// its comparisons calling flatten to find nothing to flatten.
	if s.left == nil && t.left == nil {
		if len(s.s) == 1 && len(t.s) == 1 {
			return s.s[0] == t.s[0]
		}
		return s.s == t.s
	}
	// Both are flattened for the comparison, which is what any subsequent use
	// would force anyway.
	return s.Go() == t.Go()
}

// Compare orders two strings by code unit, as the relational operators require.
func (s *String) Compare(t *String) int {
	if s.ascii && t.ascii {
		// For ASCII, byte order and code-unit order agree.
		return strings.Compare(s.Go(), t.Go())
	}
	a, b := s.forCompare(), t.forCompare()
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}

// forCompare returns the code units of a string for ordering purposes.
func (s *String) forCompare() []uint16 {
	if !s.ascii {
		return s.units()
	}
	s.flatten()
	u := make([]uint16, len(s.s))
	for i := 0; i < len(s.s); i++ {
		u[i] = uint16(s.s[i])
	}
	return u
}

// A match of canonical WTF-8 is a match of code units. The converse
// holds unless a low half at the start or a high half at the end of
// the needle could match inside a supplementary character.
func (t *String) byteSearchable() bool {
	return !t.startsLow && !t.endsHigh
}

// lastByte skips words without the byte and leaves the last word
// that contains it to the byte loop. Subtracting one from each lane
// sets a high bit in a zero lane whose high bit was clear.
func lastByte(text string, c byte) int {
	const ones = 0x0101010101010101
	pattern := uint64(c) * ones
	for len(text) >= 8 {
		w := wtf8.Load64(text, len(text)-8) ^ pattern
		if (w-ones)&^w&(ones<<7) != 0 {
			break
		}
		text = text[:len(text)-8]
	}
	return strings.LastIndexByte(text, c)
}

// A single code unit cannot cross the join. Search the children
// in order, flattening each child before searching it so a chain of
// appends never recurses down the spine.
func (s *String) searchUnit(t *String, back bool) int {
	l, r := s.left, s.rightSide()
	if back {
		r.flatten()
		if i := r.LastIndexOf(t, r.length); i >= 0 {
			return l.length + i
		}
		l.flatten()
		return l.LastIndexOf(t, l.length)
	}
	l.flatten()
	if i := l.IndexOf(t, 0); i >= 0 {
		return i
	}
	r.flatten()
	if i := r.IndexOf(t, 0); i >= 0 {
		return l.length + i
	}
	return -1
}

// A match must end in the needle's last byte. Leading bytes repeat
// often in text written in one script. If the last byte is common too,
// hand the search back to the linear code-unit matcher.
func (s *String) searchText(t *String, back bool) (int, bool) {
	text, needle := s.Go(), t.Go()
	if len(needle) > len(text) {
		return -1, true
	}
	if !back && t.ascii {
		return strings.Index(text, needle), true
	}
	last := len(needle) - 1
	start, end := 0, len(text)-last
	for tries := 0; tries < 2 && start < end; tries++ {
		candidates := text[start+last : end+last]
		var i int
		if back {
			i = lastByte(candidates, needle[last])
		} else {
			i = strings.IndexByte(candidates, needle[last])
		}
		if i < 0 {
			return -1, true
		}
		i += start
		if text[i:i+len(needle)] == needle {
			return i, true
		}
		if back {
			end = i
		} else {
			start = i + 1
		}
	}
	return -1, start >= end
}

// textUnits counts code units in canonical WTF-8. Each leading byte
// contributes one, with one more for a four-byte sequence. Count the
// bytes starting with 10 and 1111 in parallel.
func textUnits(text string) int {
	n := len(text)
	const high = 0x8080808080808080
	for len(text) >= 8 {
		w := wtf8.Load64(text, 0)
		n -= bits.OnesCount64(w &^ (w << 1) & high)
		n += bits.OnesCount64(w & (w << 1) & (w << 2) & (w << 3) & high)
		text = text[8:]
	}
	for i := 0; i < len(text); i++ {
		if text[i]&0xc0 == 0x80 {
			n--
		} else if text[i] >= 0xf0 {
			n++
		}
	}
	return n
}

// searchPosition converts a byte match to a code unit position by
// counting the shorter side. The needle's own length is already known.
func (s *String) searchPosition(t *String, at int) int {
	if at <= 0 {
		return at
	}
	end := at + len(t.s)
	if at <= len(s.s)-end {
		return textUnits(s.s[:at])
	}
	return s.length - t.length - textUnits(s.s[end:])
}

// IndexOf returns the code-unit index of the first occurrence of t at or after
// from, or -1.
func (s *String) IndexOf(t *String, from int) int {
	if from < 0 {
		from = 0
	}
	if t.length == 0 {
		if from > s.length {
			return s.length
		}
		return from
	}
	if from >= s.length {
		return -1
	}
	if s.ascii && t.ascii {
		// Byte and code-unit offsets coincide, so strings.Index applies.
		i := strings.Index(s.Go()[from:], t.Go())
		if i < 0 {
			return -1
		}
		return from + i
	}
	if s.ascii || t.length > s.length-from {
		return -1
	}
	if from == 0 && t.length == 1 && s.left != nil {
		return s.searchUnit(t, false)
	}
	if from == 0 && t.byteSearchable() {
		if at, ok := s.searchText(t, false); ok {
			return s.searchPosition(t, at)
		}
	}
	return indexUnits(s.unitsOrCompare(), t.unitsOrCompare(), from)
}

// LastIndexOf returns the last code-unit index at or before end where t
// occurs in s, or -1.
func (s *String) LastIndexOf(t *String, end int) int {
	end = min(end, s.length-t.length)
	if end < 0 {
		return -1
	}
	if s.ascii && t.ascii {
		return strings.LastIndex(s.Go()[:end+t.length], t.Go())
	}
	if s.ascii {
		return -1
	}
	if t.length == 0 {
		return end
	}
	if end == s.length-1 && t.length == 1 && s.left != nil {
		return s.searchUnit(t, true)
	}
	if end == s.length-t.length && t.byteSearchable() {
		if at, ok := s.searchText(t, true); ok {
			return s.searchPosition(t, at)
		}
	}
	return lastIndexUnits(s.unitsOrCompare(), t.unitsOrCompare(), end)
}

// unitsOrCompare is the string's code units, however it holds them.
func (s *String) unitsOrCompare() []uint16 {
	if u := s.units(); u != nil {
		return u
	}
	return s.forCompare()
}

// shortNeedle is the length up to which a search compares at each position:
// linear in practice for a needle this short, and cheaper than a table.
const shortNeedle = 8

// indexUnits finds b in a from position from, in time linear in both: a
// needle past shortNeedle long is searched for by Knuth, Morris and Pratt's
// method, so that one that almost matches everywhere is not compared again
// at every position.
func indexUnits(a, b []uint16, from int) int {
	if len(b) <= shortNeedle {
		for i := from; i+len(b) <= len(a); i++ {
			j := 0
			for j < len(b) && a[i+j] == b[j] {
				j++
			}
			if j == len(b) {
				return i
			}
		}
		return -1
	}
	fail := kmpTable(b, false)
	j := 0
	for i := from; i < len(a); i++ {
		for j > 0 && a[i] != b[j] {
			j = fail[j-1]
		}
		if a[i] == b[j] {
			j++
			if j == len(b) {
				return i - len(b) + 1
			}
		}
	}
	return -1
}

// lastIndexUnits is indexUnits searching backwards from end, the last
// position a match may start at.
func lastIndexUnits(a, b []uint16, end int) int {
	if len(b) <= shortNeedle {
		for i := end; i >= 0; i-- {
			j := 0
			for j < len(b) && a[i+j] == b[j] {
				j++
			}
			if j == len(b) {
				return i
			}
		}
		return -1
	}
	// The needle is matched from its end, against the text read backwards
	// from where a match starting at end would end.
	fail := kmpTable(b, true)
	m, j := len(b), 0
	for i := end + m - 1; i >= 0; i-- {
		for j > 0 && a[i] != b[m-1-j] {
			j = fail[j-1]
		}
		if a[i] == b[m-1-j] {
			j++
			if j == m {
				return i
			}
		}
	}
	return -1
}

// kmpTable is the failure function of b, or of b reversed.
func kmpTable(b []uint16, reversed bool) []int {
	at := func(i int) uint16 {
		if reversed {
			return b[len(b)-1-i]
		}
		return b[i]
	}
	fail := make([]int, len(b))
	k := 0
	for i := 1; i < len(b); i++ {
		for k > 0 && at(i) != at(k) {
			k = fail[k-1]
		}
		if at(i) == at(k) {
			k++
		}
		fail[i] = k
	}
	return fail
}

// ---------------------------------------------------------------------------
// Symbol
// ---------------------------------------------------------------------------

// Symbol is a JavaScript symbol. Symbols are compared by identity, so the
// struct carries only what printing one needs, and what being a WeakMap key
// does.
type Symbol struct {
	Description string
	// weakMapRefs holds the symbol's values in the WeakMaps it is a key of,
	// made when it first becomes one (see weakmap.go). Only an unregistered
	// symbol can be.
	weakMapRefs *weakMapRefs
	// HasDescription distinguishes Symbol() from Symbol(undefined), which
	// differ in what String(sym) produces.
	HasDescription bool
	// Registered marks a symbol obtained from Symbol.for, which
	// Symbol.keyFor can look up.
	Registered bool
	// atom is the symbol's atom in atoms, the table that interned it
	// first, which internSymbol gives without its map: a private name is
	// a symbol, interned at every read and write of the member.
	atom  Atom
	atoms *atomTable
}

// NewSymbol returns a fresh symbol.
func NewSymbol(desc string, has bool) *Symbol {
	return &Symbol{Description: desc, HasDescription: has}
}

// String renders the symbol as Symbol.prototype.toString does.
func (s *Symbol) String() string {
	return "Symbol(" + s.Description + ")"
}

// ---------------------------------------------------------------------------
// BigInt
// ---------------------------------------------------------------------------

// BigInt is an arbitrary-precision integer, on the heap in one allocation
// that holds no pointer, which the collector never scans: a header word --
// how many words of digits follow, how many there is room for on a 64-bit
// machine, and the sign -- then the digits, least significant first,
// normalized. One in the int64 range is held in its Value instead
// (shortBig), but for what Value.BigInt and NewBigInt make.
//
// A BigInt is never changed once made: an operation writes its result
// elsewhere, or in a BigInt it has just made (bigint.go's bigInPlace),
// or one that nothing else has seen, an operand's the interpreter had just
// made for the operation, which it has given back (regBigRelease,
// bigRelease).
type BigInt struct {
	hdr uint
}

const (
	// bigNegBit is a BigInt's header's sign.
	bigNegBit = uint(1) << (bits.UintSize - 1)
	// bigLenMask is its length's bits, and on a 64-bit machine the bits
	// from bigCapShift up to the sign its room's, in words, which a 32-bit
	// one has no bits for.
	bigLenMask  = 1<<31 - 1
	bigCapShift = 31
)

// bigWordSize is a digit word's size in bytes.
const bigWordSize = unsafe.Sizeof(uint(0))

// digits is how many words of digits b has.
func (b *BigInt) digits() int { return int(b.hdr & bigLenMask) }

// negative reports whether b is below zero.
func (b *BigInt) negative() bool { return b.hdr&bigNegBit != 0 }

// words is b's digits, its magnitude's, least significant first: what
// nothing may write to.
func (b *BigInt) words() []uint {
	n := b.digits()
	if n == 0 {
		// Zero's: a pointer past its header would be past its allocation.
		return nil
	}
	return unsafe.Slice((*uint)(unsafe.Add(unsafe.Pointer(b), bigWordSize)), n)
}

// newBigWords is a BigInt of n words of digits, all zero, and the sign neg:
// one allocation of no pointer, the header and the digits.
func newBigWords(n int, neg bool) *BigInt {
	// The sizes most results are of as arrays, which new allocates without
	// make's checks of a slice's length.
	var ws []uint
	switch n {
	case 1:
		ws = new([2]uint)[:]
	case 2:
		ws = new([3]uint)[:]
	case 3:
		ws = new([4]uint)[:]
	case 4:
		ws = new([5]uint)[:]
	case 5:
		ws = new([6]uint)[:]
	case 6, 7:
		ws = new([8]uint)[:n+1]
	default:
		ws = make([]uint, 1+n)
	}
	b := (*BigInt)(unsafe.Pointer(&ws[0]))
	b.hdr = uint(n)
	if bits.UintSize == 64 {
		b.hdr |= uint(n) << bigCapShift
	}
	if neg && n > 0 {
		b.hdr |= bigNegBit
	}
	return b
}

// NewBigInt returns a BigInt with the given value, a BigInt of its own
// whatever its value.
func NewBigInt(v int64) *BigInt {
	var buf bigScratch
	neg, mag := bigParts(shortBig(v), &buf)
	b := newBigWords(len(mag), neg)
	copy(b.words(), mag)
	return b
}

// ParseBigInt parses a BigInt literal, which may carry a 0x, 0o or 0b prefix.
//
// The grammar is narrower than Go's own: a digit separator is not allowed here
// -- the lexer removes the ones a literal in source may have -- a sign belongs
// to a decimal literal only, and a leading zero makes nothing octal. So the
// text is checked before big.Int sees it, which otherwise accepts all three.
func ParseBigInt(s string) (*BigInt, bool) {
	b, ok, _ := parseBigInt(s, nil)
	return b, ok
}

// parseBigInt is ParseBigInt, the digits read by bignum's checked
// conversion with check, nil for none.
func parseBigInt(s string, check func() error) (*BigInt, bool, error) {
	digits, base, neg := s, 10, false
	switch {
	case len(digits) > 1 && digits[0] == '0' && (digits[1] == 'x' || digits[1] == 'X'):
		digits, base = digits[2:], 16
	case len(digits) > 1 && digits[0] == '0' && (digits[1] == 'o' || digits[1] == 'O'):
		digits, base = digits[2:], 8
	case len(digits) > 1 && digits[0] == '0' && (digits[1] == 'b' || digits[1] == 'B'):
		digits, base = digits[2:], 2
	case digits != "" && digits[0] == '+':
		digits = digits[1:]
	case digits != "" && digits[0] == '-':
		digits, neg = digits[1:], true
	}
	if digits == "" {
		return nil, false, nil
	}
	for i := 0; i < len(digits); i++ {
		if bigDigitValue(digits[i]) >= base {
			return nil, false, nil
		}
	}
	if len(digits) > bigStringDigits[16] && bigStringTooLong(digits, base) {
		return nil, false, nil
	}
	mag, ok, err := bignum.ParseChecked(digits, base, check)
	if err != nil || !ok {
		return nil, false, err
	}
	b := newBigWords(len(mag), neg)
	copy(b.words(), mag)
	return b, true, nil
}

// bigStringDigits is, for each base, the most digits past its leading zeros
// a string may have to convert to a BigInt. It is V8's limit: its conversion
// reads a string in parts of 64 bits, each as many whole digits as fit -- 64
// binary, 21 octal, 19 decimal, 16 hexadecimal -- and refuses a string of
// more parts than a BigInt of maxBigIntBits has words, a little below that
// size for the bases of digits that do not fill a part.
var bigStringDigits = [17]int{2: 64 * bigStringParts, 8: 21 * bigStringParts, 10: 19 * bigStringParts, 16: 16 * bigStringParts}

// bigStringParts is the most 64-bit parts a string converted to a BigInt
// may have.
const bigStringParts = maxBigIntBits / 64

// bigStringTooLong reports whether digits, valid in base, are more than a
// string converted to a BigInt may have, which is no BigInt at all, as a
// malformed string is not: BigInt throws a SyntaxError, and a comparison is
// false.
func bigStringTooLong(digits string, base int) bool {
	i := 0
	for i < len(digits) && digits[i] == '0' {
		i++
	}
	return len(digits)-i > bigStringDigits[base]
}

// bigDigitValue is the value of one digit, or a number above every base for a
// character that is not one.
func bigDigitValue(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return 99
}

// StringToBigInt converts a string the way the specification's conversion does:
// the surrounding whitespace is ignored, and a string of nothing but whitespace
// is zero rather than a failure.
func StringToBigInt(s string) (*BigInt, bool) {
	b, ok, _ := stringToBigIntChecked(s, nil)
	return b, ok
}

// stringToBigIntChecked is StringToBigInt, the digits read by bignum's
// checked conversion with check, nil for none.
func stringToBigIntChecked(s string, check func() error) (*BigInt, bool, error) {
	text := jsnum.TrimSpace(s)
	if text == "" {
		return NewBigInt(0), true, nil
	}
	return parseBigInt(text, check)
}

// IsZero reports whether the value is zero.
func (b *BigInt) IsZero() bool { return b.digits() == 0 }

// Cmp compares two BigInts.
func (b *BigInt) Cmp(o *BigInt) int {
	switch an, bn := b.negative(), o.negative(); {
	case an && !bn:
		return -1
	case !an && bn:
		return 1
	case an:
		return bignum.Cmp(o.words(), b.words())
	}
	return bignum.Cmp(b.words(), o.words())
}

// String renders the value in base 10.
func (b *BigInt) String() string { return b.Text(10) }

// Text renders the value in base, 2 to 36.
func (b *BigInt) Text(base int) string {
	return string(bignum.Append(nil, b.negative(), b.words(), base))
}

// Float returns the value as a float64, which may lose precision.
func (b *BigInt) Float() float64 {
	f := bignum.Float64(b.words())
	if b.negative() {
		return -f
	}
	return f
}

// bigIntFromFloat converts an integral float64 to a BigInt exactly, reporting
// false for a value that is not an integer.
//
// The conversion goes through big.Float rather than int64 because a float64 can
// hold integers far beyond the int64 range, and the comparison operators must
// stay exact across that whole range.
func bigIntFromFloat(f float64) (*BigInt, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return nil, false
	}
	if f > -(1<<63) && f < 1<<63 {
		// What an int64 holds converts exactly, and most are this small.
		return NewBigInt(int64(f)), true
	}
	mag, neg, ok := bignum.FromFloat64(f)
	if !ok {
		return nil, false
	}
	b := newBigWords(len(mag), neg)
	copy(b.words(), mag)
	return b, true
}

// padPrefix writes a short result with a truncated filler. A prefix
// always has a byte range, possibly including a final half to drop.
// Neither end of s can form a pair with the filler. Three bytes per
// unit bound the result, including a high surrogate at the cut.
func padPrefix(s, pad *String, need int, start bool) *String {
	_, to, ascii, whole := pad.sharedSubstring(0, need)
	f := pad.s[:to]
	g := s.Go()
	n := len(f) + len(g)
	if !whole {
		n--
	}
	out, b := newStringBytes(n)
	at := 0
	if !start {
		at = copy(b, g)
	}
	if whole {
		at += copy(b[at:], f)
	} else {
		at += copy(b[at:], f[:to-4])
		c, _ := wtf8.DecodeRune(f[to-4:])
		hi, _ := utf16.EncodeRune(c)
		at = len(wtf8.AppendRune(b[:at], hi))
	}
	if start {
		copy(b[at:], g)
	}
	out.setBytes(b)
	out.length, out.ascii = s.length+need, s.ascii && ascii
	out.endsHigh, out.startsLow = wtf8.UnpairedEnds(out.s)
	return out
}

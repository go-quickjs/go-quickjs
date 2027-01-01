package vm

import (
	"encoding/binary"
	"math"
	"math/bits"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bignum"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jsnum"
	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// String is a 32-bit compressed engine-heap reference to a JavaScript string
// inside Runtime.heap (KindFlatASCIIString, KindFlatUTF8String, KindConsString,
// KindThinString, KindSliceString, KindExternString, or an immortal string).
// Zero (String(0)) represents nil/absent; the empty string "" is always the
// process-wide immortal Ref heap.ImmortalEmptyString().
type String uint32

// stringBox is the Go payload of a ClassStringWrapper object (new String("x")),
// storing the wrapped String Ref and tracing it on GC.
type stringBox struct {
	s String
}

func (b *stringBox) TracePayload(v *heap.Visitor) {
	if b != nil && b.s != 0 {
		v.VisitRef(heap.Ref(b.s))
	}
}

func (r *Runtime) stringWrapperOf(o Object) (String, bool) {
	if b, ok := r.objData(o).(*stringBox); ok && b != nil {
		return b.s, true
	}
	return 0, false
}

func (r *Runtime) setStringWrapper(o Object, s String) {
	r.objSetData(o, &stringBox{s: s})
}

// emptyString is the process-wide immortal Ref for "".
var emptyString = String(heap.ImmortalEmptyString())

// emptyStr returns the process-wide immortal Ref for "".
func (r *Runtime) emptyStr() String { return String(r.heap.ImmortalRefs().EmptyString) }

// maxStringLength is the longest a string may be, in code units: V8's,
// 2^29 - 24 -- or on a 32-bit platform 2^28 - 16 -- beyond which making one
// throws "Invalid string length".
const maxStringLength = is64Bit*(1<<29-24) + (1-is64Bit)*(1<<28-16)

// is64Bit is 1 where an int has 64 bits, and 0 where it has 32.
const is64Bit = math.MaxInt >> 62 & 1

// throwStringLength refuses a string longer than maxStringLength.
func (r *Runtime) throwStringLength() error {
	return r.throwRangeError("Invalid string length")
}

// builtString is the string a builder made, refused if it is too long.
func (r *Runtime) builtString(s string) (Value, error) {
	out := r.newString(s)
	if r.strLen(out) > maxStringLength {
		return Undefined, r.throwStringLength()
	}
	return Str(out), nil
}

// newFlatASCII allocates a FlatASCIIString of n bytes in r.heap and returns
// its Ref and writable inline byte buffer.
func (r *Runtime) newFlatASCII(n int) (String, []byte) {
	if n == 0 {
		return r.emptyStr(), nil
	}
	ref, buf, err := r.heap.AllocFlatASCIIBytes(n)
	if err != nil {
		panic(err)
	}
	return String(ref), buf
}

// newFlatUTF8 allocates a FlatUTF8String of byteLen bytes in r.heap and returns
// its Ref and writable inline byte buffer.
func (r *Runtime) newFlatUTF8(byteLen, utf16Len int, flags uint16) (String, []byte) {
	if byteLen == 0 {
		return r.emptyStr(), nil
	}
	ref, buf, err := r.heap.AllocFlatUTF8Bytes(byteLen, uint32(utf16Len), flags)
	if err != nil {
		panic(err)
	}
	return String(ref), buf
}

// newString allocates (or returns an immortal) JavaScript String in r.heap for
// a Go string, canonicalizing WTF-8 so unpaired surrogate pairs join cleanly.
func (r *Runtime) newString(s string) String {
	if s == "" {
		return r.emptyStr()
	}
	if len(s) == 1 && s[0] < 0x80 {
		return String(r.heap.ImmortalRefs().Chars[s[0]])
	}
	i := wtf8.ASCIIPrefix(s)
	if i == len(s) {
		ref, err := r.heap.AllocFlatASCIIString(s)
		if err != nil {
			panic(err)
		}
		return String(ref)
	}
	n, canonical := wtf8.Scan(s[i:])
	if !canonical {
		s = s[:i] + wtf8.Canonical(s[i:])
	}
	length := i + n
	if length == 1 {
		if cp, sz := utf8.DecodeRuneInString(s); sz == len(s) && cp >= 0x80 && cp <= 0xFF {
			return String(r.heap.ImmortalRefs().Chars[cp])
		}
	}
	endsHigh, startsLow := wtf8.UnpairedEnds(s)
	var flags uint16
	if endsHigh {
		flags |= heap.StrFlagEndsHigh
	}
	if startsLow {
		flags |= heap.StrFlagStartsLow
	}
	ref, buf, err := r.heap.AllocFlatUTF8Bytes(len(s), uint32(length), flags)
	if err != nil {
		panic(err)
	}
	copy(buf, s)
	return String(ref)
}

// scanString reports whether s is pure ASCII and how many UTF-16 code units it
// encodes.
func scanString(s string) (ascii bool, length int) {
	i := wtf8.ASCIIPrefix(s)
	if i == len(s) {
		return true, len(s)
	}
	return false, i + wtf8.Count(s[i:])
}

func (r *Runtime) strLen(s String) int {
	if s == 0 {
		return 0
	}
	l, _, _ := r.refs.StringMeta(heap.Ref(s))
	return int(l)
}

func (r *Runtime) strIsEmpty(s String) bool {
	return s == 0 || heap.Ref(s) == r.heap.ImmortalRefs().EmptyString || r.strLen(s) == 0
}

func (r *Runtime) strByteLen(s String) int {
	if s == 0 {
		return 0
	}
	_, bl, _ := r.refs.StringMeta(heap.Ref(s))
	return int(bl)
}

func (r *Runtime) strASCII(s String) bool {
	if s == 0 {
		return true
	}
	_, _, f := r.refs.StringMeta(heap.Ref(s))
	return f&heap.StrFlagASCII != 0
}

func (r *Runtime) strEndsHigh(s String) bool {
	if s == 0 {
		return false
	}
	_, _, f := r.refs.StringMeta(heap.Ref(s))
	return f&heap.StrFlagEndsHigh != 0
}

func (r *Runtime) strStartsLow(s String) bool {
	if s == 0 {
		return false
	}
	_, _, f := r.refs.StringMeta(heap.Ref(s))
	return f&heap.StrFlagStartsLow != 0
}

// strFlatView is s's text, WTF-8, where it lies in r.heap: s is flattened
// first, and nothing is copied. It is for a function's locals, and good for as
// long as those are, whatever runs meanwhile: the heap moves nothing, a
// collection keeps what Go's stack points into or, where it cannot read that,
// waits for the function's end (mayCollect), and a runtime that is closed
// keeps its memory until its script has returned. What is kept anywhere else
// -- in an object, a cache, an atom, go-intl -- or given to the host is a copy
// (strGo, internCopy): rootcheck follows each view and fails on any that is
// not (internal/cmd/rootcheck, views.go, which has the exceptions).
func (r *Runtime) strFlatView(s String) string {
	if s == 0 {
		return ""
	}
	if flat := r.refs.FlatText(heap.Ref(s)); flat != "" {
		return flat
	}
	return r.strFlatViewSlow(s)
}

// strFlatViewSlow is strFlatView of a string that is not flat, or is empty.
//
//go:noinline
func (r *Runtime) strFlatViewSlow(s String) string {
	_, view, err := r.heap.FlattenAndView(heap.Ref(s))
	if err != nil {
		panic(err)
	}
	return view
}

// strGo returns a Go-heap-owned string containing s's canonical WTF-8 bytes.
func (r *Runtime) strGo(s String) string {
	if s == 0 {
		return ""
	}
	return r.heap.CopyGo(heap.Ref(s))
}

// ropeThreshold is the length in bytes from which a concatenation is a rope
// rather than a copy.
const ropeThreshold = 64

// strConcat returns the concatenation of two strings in r.heap.
func (r *Runtime) strConcat(s, t String) String {
	sl, sb, sf := r.refs.StringMeta(heap.Ref(s))
	if sl == 0 {
		return t
	}
	tl, tb, tf := r.refs.StringMeta(heap.Ref(t))
	if tl == 0 {
		return s
	}
	if sf&heap.StrFlagEndsHigh != 0 && tf&heap.StrFlagStartsLow != 0 {
		// Surrogate pair boundary join without flattening entire long ropes.
		hi := r.strFlatView(r.strLastLeaf(s))
		lo := r.strFlatView(r.strFirstLeaf(t))
		pair := r.newString(wtf8.Join(hi[len(hi)-3:], lo[:3]))
		return r.strConcat(r.strConcat(r.strWithoutLast(s), pair), r.strWithoutFirst(t))
	}
	ascii := sf&heap.StrFlagASCII != 0 && tf&heap.StrFlagASCII != 0
	length := sl + tl
	totalBytes := sb + tb
	if totalBytes < ropeThreshold {
		sv := r.strFlatView(s)
		tv := r.strFlatView(t)
		if ascii {
			out, buf := r.newFlatASCII(int(totalBytes))
			n := copy(buf, sv)
			copy(buf[n:], tv)
			return out
		}
		flags := (sf & heap.StrFlagStartsLow) | (tf & heap.StrFlagEndsHigh)
		out, buf := r.newFlatUTF8(int(totalBytes), int(length), flags)
		n := copy(buf, sv)
		copy(buf[n:], tv)
		return out
	}
	flags := (sf & heap.StrFlagStartsLow) | (tf & heap.StrFlagEndsHigh)
	if ascii {
		flags |= heap.StrFlagASCII
	}
	ref, err := r.heap.AllocConsStringFlags(heap.Ref(s), heap.Ref(t), length, totalBytes, flags)
	if err != nil {
		panic(err)
	}
	return String(ref)
}

// fillRepeat fills b with copies of t, doubling what it has written.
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

func (r *Runtime) strLastLeaf(s String) String {
	for {
		_, right := r.heap.StringConsParts(heap.Ref(s))
		if right == heap.RefNull {
			return s
		}
		s = String(right)
	}
}

func (r *Runtime) strFirstLeaf(s String) String {
	for {
		left, right := r.heap.StringConsParts(heap.Ref(s))
		if right == heap.RefNull {
			return s
		}
		s = String(left)
	}
}

func (r *Runtime) strTrimSurrogate(s String, from int) String {
	sl, sb, _ := r.heap.StringMeta(heap.Ref(s))
	if sl <= 1 {
		return r.emptyStr()
	}
	n := int(sb) - 3
	ascii := n == int(sl)-1
	var flags uint16
	if ascii {
		flags = heap.StrFlagASCII
	} else {
		view := r.strFlatView(s)[from : from+n]
		eh, st := wtf8.UnpairedEnds(view)
		if eh {
			flags |= heap.StrFlagEndsHigh
		}
		if st {
			flags |= heap.StrFlagStartsLow
		}
	}
	unitOff := uint32(0)
	if from != 0 {
		unitOff = 1
	}
	ref, err := r.heap.AllocSliceString(heap.Ref(s), uint32(from), uint32(n), unitOff, sl-1, flags)
	if err != nil {
		panic(err)
	}
	return String(ref)
}

func (r *Runtime) strWithoutLast(s String) String {
	var spine []String
	for {
		left, right := r.heap.StringConsParts(heap.Ref(s))
		if right == heap.RefNull {
			break
		}
		spine = append(spine, String(left))
		s = String(right)
	}
	out := r.strTrimSurrogate(s, 0)
	for i := len(spine) - 1; i >= 0; i-- {
		out = r.strConcat(spine[i], out)
	}
	return out
}

func (r *Runtime) strWithoutFirst(s String) String {
	var spine []String
	for {
		left, right := r.heap.StringConsParts(heap.Ref(s))
		if right == heap.RefNull {
			break
		}
		spine = append(spine, String(right))
		s = String(left)
	}
	out := r.strTrimSurrogate(s, 3)
	for i := len(spine) - 1; i >= 0; i-- {
		out = r.strConcat(out, spine[i])
	}
	return out
}

// strPrefix reads at most the first max bytes of s without flattening a long rope.
func (r *Runtime) strPrefix(s String, max int) string {
	if s == 0 {
		return ""
	}
	if view, ok := r.heap.StringFlatView(heap.Ref(s)); ok && len(view) <= max {
		return strings.Clone(view)
	}
	var sb strings.Builder
	stack := []String{s}
	for len(stack) > 0 && sb.Len() < max {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if view, ok := r.heap.StringFlatView(heap.Ref(n)); ok {
			sb.WriteString(view[:min(len(view), max-sb.Len())])
			continue
		}
		left, right := r.heap.StringConsParts(heap.Ref(n))
		stack = append(stack, String(right), String(left))
	}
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

// partsBuilder assembles a string out of pieces, joining surrogate pairs at
// boundaries and charging growth to its runtime's memory limit.
type partsBuilder struct {
	meter heldMeter
	sb    strings.Builder
	// last is the half of a pair that what was written ends with, if endsHigh,
	// which the next piece may complete. No piece is held back, that a
	// collection made before the next one would not see (strFlatView).
	last     string
	endsHigh bool
	// room is up to how many bytes a piece is written with no question: what sb has
	// room for, or 0 where each is one, while units counts what is written and after
	// a refusal.
	room     int
	counting bool
	units    int
	// over is that a piece was one too many for the length of a string, and refused
	// that one was for the memory limit. Neither was written: a copy of what is
	// written already, with the piece, would be made for nothing. Not the error itself:
	// one may have a script's value, and a builder is held while the script runs.
	over, refused bool
}

func (r *Runtime) newParts() partsBuilder { return partsBuilder{meter: heldMeter{r: r}} }

func (b *partsBuilder) Grow(n int) error {
	if err := b.meter.charge(b.sb.Len() + len(b.last) + n); err != nil {
		return err
	}
	b.sb.Grow(n)
	return nil
}

func (b *partsBuilder) check() error {
	if b.overlong() || b.refused {
		return b.failed()
	}
	return b.meter.charge(b.sb.Len() + len(b.last))
}

// failed is why a piece was not written, if one was not.
func (b *partsBuilder) failed() error {
	if b.over {
		return b.meter.r.throwStringLength()
	}
	if b.refused {
		return ErrMemoryLimit
	}
	return nil
}

func (b *partsBuilder) overlong() bool {
	b.over = b.over || b.tooLong()
	return b.over
}

func (b *partsBuilder) tooLong() bool {
	if b.sb.Len()+len(b.last) <= maxStringLength {
		return false
	}
	if !b.counting {
		b.counting, b.room = true, 0
		_, b.units = scanString(b.sb.String())
	}
	_, last := scanString(b.last)
	return b.units+last > maxStringLength
}

func (b *partsBuilder) add(s string) {
	if b.sb.Len()+len(s) <= b.room {
		b.sb.WriteString(s)
	} else {
		b.addAsking(s)
	}
}

// addAsking writes the piece s where the length of a string and the memory limit allow
// it, and counts its code units where there are more bytes than a string may have of
// those.
func (b *partsBuilder) addAsking(s string) {
	b.room = 0
	if b.over || b.refused {
		return
	}
	n := b.sb.Len() + len(s)
	if b.counting || n > maxStringLength {
		if !b.counting {
			b.counting = true
			_, b.units = scanString(b.sb.String())
		}
		_, more := scanString(s)
		if b.over = b.units+more > maxStringLength; b.over {
			return
		}
		b.units += more
	}
	if n > b.sb.Cap() {
		// All that is written is copied into more room. The limit is asked about what is
		// written alone, as check asks: the string made of it has no more.
		if b.refused = b.meter.charge(n) != nil; b.refused {
			return
		}
	}
	b.sb.WriteString(s)
	if !b.counting {
		b.room = min(b.sb.Cap(), maxStringLength)
	}
}

func (b *partsBuilder) WriteString(s string) {
	if s == "" {
		return
	}
	endsHigh, startsLow := wtf8.UnpairedEnds(s)
	b.write(s, endsHigh, startsLow)
}

func (b *partsBuilder) WriteStr(s String) {
	r := b.meter.r
	if s == 0 {
		return
	}
	if n, _, f := r.refs.StringMeta(heap.Ref(s)); n != 0 {
		b.write(r.strFlatView(s), f&heap.StrFlagEndsHigh != 0, f&heap.StrFlagStartsLow != 0)
	}
}

func (b *partsBuilder) write(s string, endsHigh, startsLow bool) {
	if b.endsHigh {
		if startsLow {
			hi, _ := wtf8.DecodeSurrogateAt(b.last, 0)
			lo, _ := wtf8.DecodeSurrogateAt(s, 0)
			b.add(string(utf16.DecodeRune(hi, lo)))
			s = s[3:]
		} else {
			b.add(b.last)
		}
		b.last, b.endsHigh = "", false
	}
	if endsHigh {
		at := len(s) - 3
		b.last, b.endsHigh = strings.Clone(s[at:]), true
		s = s[:at]
	}
	b.add(s)
}

// String is what was written, which is all only if nothing failed.
func (b *partsBuilder) String() string {
	b.add(b.last)
	b.last, b.endsHigh = "", false
	return b.sb.String()
}

// built is the string that the pieces make, or why there is none.
func (b *partsBuilder) built() (Value, error) {
	s := b.String()
	if err := b.failed(); err != nil {
		return Undefined, err
	}
	return b.meter.r.builtString(s)
}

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

// joinASCII copies flat ASCII pieces into one FlatASCIIString in r.heap.
func (r *Runtime) joinASCII(prefix string, parts []Value, sep string) String {
	if len(parts) == 0 || len(parts) > 1<<16 || len(prefix) >= longJoinPart || len(sep) >= longJoinPart {
		return 0
	}
	size := len(prefix) + (len(parts)-1)*len(sep)
	refs := r.refs
	for _, v := range parts {
		if !v.IsString() {
			return 0
		}
		s := v.stringUnsafe()
		n := refs.FlatASCIILen(heap.Ref(s))
		if n == 0 {
			_, bl, f := r.refs.StringMeta(heap.Ref(s))
			if f&heap.StrFlagASCII == 0 {
				return 0
			}
			if _, ok := r.heap.StringFlatView(heap.Ref(s)); !ok {
				return 0
			}
			n = int(bl)
		}
		if n >= longJoinPart {
			return 0
		}
		size += n
	}
	if size == 0 {
		return r.emptyStr()
	}
	if size == 1 {
		if len(prefix) == 1 {
			return String(r.heap.ImmortalRefs().Chars[prefix[0]])
		}
	}
	out, b := r.newFlatASCII(size)
	n := copy(b, prefix)
	for i, v := range parts {
		if len(sep) != 0 && i > 0 {
			if len(sep) == 1 {
				b[n] = sep[0]
				n++
			} else {
				n += copy(b[n:], sep)
			}
		}
		// A short part is its string's first word, written whole: the next
		// part goes over what is not its.
		word, m := refs.FlatASCIIWord(heap.Ref(v.stringUnsafe()))
		if uint(m-1) < 8 && n+8 <= len(b) {
			binary.NativeEndian.PutUint64(b[n:], word)
			n += m
			continue
		}
		view := refs.FlatASCII(heap.Ref(v.stringUnsafe()))
		if view == "" {
			view = r.strFlatView(v.stringUnsafe())
		}
		n += copyJoinPart(b[n:], view)
	}
	return out
}

func (r *Runtime) joinParts(parts []Value) (String, error) {
	for _, p := range parts {
		if p.IsString() && r.strByteLen(p.stringUnsafe()) >= longJoinPart {
			return r.joinPairwise(parts)
		}
	}
	if r.meter != nil {
		n := 0
		for _, p := range parts {
			if p.IsString() {
				n += r.strByteLen(p.stringUnsafe())
			} else {
				n += 24
			}
		}
		h := heldMeter{r: r}
		if err := h.charge(n); err != nil {
			return 0, err
		}
	}
	return r.joinMemoized(parts), nil
}

const longJoinPart = 4 * ropeThreshold

func (r *Runtime) joinPairwise(parts []Value) (String, error) {
	out := r.emptyStr()
	for _, p := range parts {
		var s String
		if p.IsString() {
			s = p.stringUnsafe()
		} else {
			s = r.numberString(p.Number())
		}
		var err error
		if out, err = r.concat(out, s); err != nil {
			return 0, err
		}
	}
	return out, nil
}

func (r *Runtime) joinValues(parts []Value) String {
	if len(parts) == 0 {
		return r.emptyStr()
	}
	size, prevHigh := 0, false
	for _, p := range parts {
		if !p.IsString() {
			size += 24
			prevHigh = false
			continue
		}
		s := p.stringUnsafe()
		ul, bl, f := r.heap.StringMeta(heap.Ref(s))
		if ul == 0 {
			continue
		}
		if prevHigh && f&heap.StrFlagStartsLow != 0 {
			return r.concatPairwise(parts)
		}
		size += int(bl)
		prevHigh = f&heap.StrFlagEndsHigh != 0
	}
	if size <= 72 {
		return r.joinShort(parts)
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
		s := p.stringUnsafe()
		ul, _, f := r.heap.StringMeta(heap.Ref(s))
		if units == 0 {
			startsLow = f&heap.StrFlagStartsLow != 0
		}
		if ul != 0 {
			endsHigh = f&heap.StrFlagEndsHigh != 0
		}
		sb.WriteString(r.strFlatView(s))
		units += int(ul)
		ascii = ascii && f&heap.StrFlagASCII != 0
	}
	if units == 0 {
		return r.emptyStr()
	}
	text := sb.String()
	if ascii {
		return r.asciiString(textBytes(text))
	}
	var flags uint16
	if endsHigh {
		flags |= heap.StrFlagEndsHigh
	}
	if startsLow {
		flags |= heap.StrFlagStartsLow
	}
	out, buf := r.newFlatUTF8(len(text), units, flags)
	copy(buf, text)
	return out
}

func (r *Runtime) joinShort(parts []Value) String {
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
		s := p.stringUnsafe()
		ul, _, f := r.heap.StringMeta(heap.Ref(s))
		if len(b) == 0 {
			startsLow = f&heap.StrFlagStartsLow != 0
		}
		if ul != 0 {
			endsHigh = f&heap.StrFlagEndsHigh != 0
		}
		b = append(b, r.strFlatView(s)...)
		units += int(ul)
		ascii = ascii && f&heap.StrFlagASCII != 0
	}
	if units == 0 {
		return r.emptyStr()
	}
	if ascii {
		return r.asciiString(b)
	}
	var flags uint16
	if endsHigh {
		flags |= heap.StrFlagEndsHigh
	}
	if startsLow {
		flags |= heap.StrFlagStartsLow
	}
	out, room := r.newFlatUTF8(len(b), units, flags)
	copy(room, b)
	return out
}

func (r *Runtime) concatPairwise(parts []Value) String {
	out := r.emptyStr()
	for i, p := range parts {
		var s String
		if p.IsString() {
			s = p.stringUnsafe()
		} else {
			s = r.newString(jsnum.FormatFloat(p.Number()))
		}
		if i == 0 {
			out = s
			continue
		}
		out = r.strConcat(out, s)
	}
	return out
}

// strUnits returns the UTF-16 code units of a non-ASCII string (nil for ASCII),
// caching the KindRawArray in r.heap through the object barrier.
func (r *Runtime) strUnits(s String) []uint16 {
	if s == 0 || r.strASCII(s) {
		return nil
	}
	u, err := r.heap.Units16View(heap.Ref(s))
	if err != nil {
		panic(err)
	}
	return u
}

// strCodeUnits returns the UTF-16 code units of any string (including ASCII).
func (r *Runtime) strCodeUnits(s String) []uint16 {
	if s == 0 || r.strLen(s) == 0 {
		return nil
	}
	if !r.strASCII(s) {
		return r.strUnits(s)
	}
	view := r.strFlatView(s)
	u := make([]uint16, len(view))
	for i := 0; i < len(view); i++ {
		u[i] = uint16(view[i])
	}
	return u
}

func (r *Runtime) strEdgeUnit(s String, first bool) uint16 {
	if left, right := r.heap.StringConsParts(heap.Ref(s)); right != heap.RefNull {
		edge := String(left)
		if !first {
			edge = String(right)
		}
		if r.strLen(edge) != 0 {
			s = edge
		}
	}
	text := r.strFlatView(s)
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

func (r *Runtime) strCharCodeAt(s String, i int) int {
	if s == 0 {
		return -1
	}
	sh := (*heap.StringHeader)(r.refs.Ptr(heap.Ref(s)))
	switch sh.Kind {
	case heap.KindFlatASCIIString:
		if uint(i) >= uint(sh.Length) {
			return -1
		}
		return int(*(*byte)(unsafe.Add(unsafe.Pointer(sh), heap.StringHdrSize+uintptr(i))))
	case heap.KindFlatUTF8String:
		ul := int(sh.Length)
		if uint(i) >= uint(ul) {
			return -1
		}
		view := unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(sh), heap.FlatUTF8DataOffset)), sh.ByteLen)
		if int(sh.ByteLen) == 3*ul {
			b := view[3*i : 3*i+3]
			return int(b[0]&15)<<12 | int(b[1]&63)<<6 | int(b[2]&63)
		}
		if *(*heap.Ref)(unsafe.Add(unsafe.Pointer(sh), heap.StringHdrSize)) == heap.RefNull {
			if c := nearPointHdr(sh, view, ul, i); c >= 0 {
				if c > 0xffff {
					c, _ = utf16.EncodeRune(c)
				}
				return int(c)
			}
		}
		return int(r.strUnits(s)[i])
	}
	ul, bl, f := r.refs.StringMeta(heap.Ref(s))
	if i < 0 || i >= int(ul) {
		return -1
	}
	view := r.strFlatView(s)
	if f&heap.StrFlagASCII != 0 {
		return int(view[i])
	}
	if int(bl) == 3*int(ul) {
		b := view[3*i : 3*i+3]
		return int(b[0]&15)<<12 | int(b[1]&63)<<6 | int(b[2]&63)
	}
	if r.refs.FlatNoUnits(heap.Ref(s)) || r.heap.CachedUnits16View(heap.Ref(s)) == nil {
		if c := r.nearPoint(s, view, int(ul), i); c >= 0 {
			if c > 0xffff {
				c, _ = utf16.EncodeRune(c)
			}
			return int(c)
		}
	}
	return int(r.strUnits(s)[i])
}

func (r *Runtime) strCodePointAt(s String, i int) rune {
	if s == 0 {
		return -1
	}
	sh := (*heap.StringHeader)(r.refs.Ptr(heap.Ref(s)))
	switch sh.Kind {
	case heap.KindFlatASCIIString:
		if uint(i) >= uint(sh.Length) {
			return -1
		}
		return rune(*(*byte)(unsafe.Add(unsafe.Pointer(sh), heap.StringHdrSize+uintptr(i))))
	case heap.KindFlatUTF8String:
		ul := int(sh.Length)
		if uint(i) >= uint(ul) {
			return -1
		}
		view := unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(sh), heap.FlatUTF8DataOffset)), sh.ByteLen)
		if int(sh.ByteLen) == 3*ul {
			b := view[3*i : 3*i+3]
			return rune(int(b[0]&15)<<12 | int(b[1]&63)<<6 | int(b[2]&63))
		}
		if *(*heap.Ref)(unsafe.Add(unsafe.Pointer(sh), heap.StringHdrSize)) == heap.RefNull {
			if c := nearPointHdr(sh, view, ul, i); c >= 0 {
				return c
			}
		}
		u := r.strUnits(s)
		c := rune(u[i])
		if utf16.IsSurrogate(c) && i+1 < len(u) {
			if cp := utf16.DecodeRune(c, rune(u[i+1])); cp != utf8.RuneError {
				return cp
			}
		}
		return c
	}
	ul, bl, f := r.refs.StringMeta(heap.Ref(s))
	if i < 0 || i >= int(ul) {
		return -1
	}
	view := r.strFlatView(s)
	if f&heap.StrFlagASCII != 0 {
		return rune(view[i])
	}
	if int(bl) == 3*int(ul) {
		b := view[3*i : 3*i+3]
		return rune(int(b[0]&15)<<12 | int(b[1]&63)<<6 | int(b[2]&63))
	}
	if r.refs.FlatNoUnits(heap.Ref(s)) || r.heap.CachedUnits16View(heap.Ref(s)) == nil {
		if c := r.nearPoint(s, view, int(ul), i); c >= 0 {
			return c
		}
	}
	u := r.strUnits(s)
	c := rune(u[i])
	if utf16.IsSurrogate(c) && i+1 < len(u) {
		if cp := utf16.DecodeRune(c, rune(u[i+1])); cp != utf8.RuneError {
			return cp
		}
	}
	return c
}

func (r *Runtime) strSubstring(s String, start, end int) String {
	ul, bl, f := r.heap.StringMeta(heap.Ref(s))
	length := int(ul)
	if start < 0 {
		start = 0
	}
	if end > length {
		end = length
	}
	if start >= end {
		return r.emptyStr()
	}
	if start == 0 && end == length {
		return s
	}
	if f&heap.StrFlagASCII != 0 {
		ref, err := r.heap.AllocSliceString(heap.Ref(s), uint32(start), uint32(end-start), uint32(start), uint32(end-start), heap.StrFlagASCII)
		if err != nil {
			panic(err)
		}
		return String(ref)
	}
	if from, to, ascii, ok := r.sharedSubstring(s, start, end); ok {
		var sf uint16
		if ascii {
			sf = heap.StrFlagASCII
		} else {
			view := r.strFlatView(s)[from:to]
			eh, st := wtf8.UnpairedEnds(view)
			if eh {
				sf |= heap.StrFlagEndsHigh
			}
			if st {
				sf |= heap.StrFlagStartsLow
			}
		}
		ref, err := r.heap.AllocSliceString(heap.Ref(s), uint32(from), uint32(to-from), uint32(start), uint32(end-start), sf)
		if err != nil {
			panic(err)
		}
		return String(ref)
	}
	if int(bl) == 3*length {
		view := r.strFlatView(s)
		sub := view[3*start : 3*end]
		eh, st := wtf8.UnpairedEnds(sub)
		var sf uint16
		if eh {
			sf |= heap.StrFlagEndsHigh
		}
		if st {
			sf |= heap.StrFlagStartsLow
		}
		out, buf := r.newFlatUTF8(len(sub), end-start, sf)
		copy(buf, sub)
		return out
	}
	return r.fromUnits(r.strUnits(s)[start:end])
}

func shareableStart(start, end int) bool { return start <= 4*(end-start)+64 }

func (r *Runtime) sharedSubstring(s String, start, end int) (from, to int, ascii, ok bool) {
	ul, _, _ := r.heap.StringMeta(heap.Ref(s))
	if end > 8 && !shareableStart(start, end) {
		return 0, 0, false, false
	}
	return sharedTextRange(r.strFlatView(s), int(ul), start, end)
}

// sharedTextRange is sharedSubstring of the text view, length units long.
func sharedTextRange(view string, length, start, end int) (from, to int, ascii, ok bool) {
	if end <= 8 {
		if len(view) != 3*length {
			return substringNear(view, 0, 0, start, end)
		}
		return 3 * start, 3 * end, false, true
	}
	if !shareableStart(start, end) {
		return 0, 0, false, false
	}
	if len(view) == 3*length {
		return 3 * start, 3 * end, false, true
	}
	return sharedFarText(view, length, start, end)
}

func sharedFarText(b string, n, start, end int) (from, to int, ascii, ok bool) {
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

func (r *Runtime) fromUnits(u []uint16) String {
	if len(u) == 0 {
		return r.emptyStr()
	}
	if len(u) == 1 && u[0] < 0x100 {
		return String(r.heap.ImmortalRefs().Chars[u[0]])
	}
	s, ascii := wtf8.FromUTF16ASCII(u)
	if ascii {
		ref, err := r.heap.AllocFlatASCIIString(s)
		if err != nil {
			panic(err)
		}
		return String(ref)
	}
	eh, st := wtf8.UnpairedEnds(s)
	var flags uint16
	if eh {
		flags |= heap.StrFlagEndsHigh
	}
	if st {
		flags |= heap.StrFlagStartsLow
	}
	out, buf := r.newFlatUTF8(len(s), len(u), flags)
	copy(buf, s)
	return out
}

func (r *Runtime) strHasAt(s, t String, i int) bool {
	if a, b := r.refs.FlatASCII(heap.Ref(s)), r.refs.FlatASCII(heap.Ref(t)); a != "" && b != "" {
		return a[i:i+len(b)] == b
	}
	tl := r.strLen(t)
	sl := r.strLen(s)
	switch {
	case tl == 0:
		return true
	case r.strASCII(s):
		// The first tl bytes of a t that is not ASCII are not all ASCII.
		return r.strFlatView(s)[i:i+tl] == r.strFlatView(t)[:tl]
	case i == 0 && tl == sl:
		return r.strEquals(s, t)
	}
	if from, to, _, ok := r.sharedSubstring(s, i, i+tl); ok {
		return r.strFlatView(s)[from:to] == r.strFlatView(t)
	}
	u := r.strUnits(s)[i : i+tl]
	if r.strASCII(t) {
		g := r.strFlatView(t)
		for k, c := range u {
			if c != uint16(g[k]) {
				return false
			}
		}
		return true
	}
	tu := r.strUnits(t)
	for k, c := range tu {
		if c != u[k] {
			return false
		}
	}
	return true
}

func (r *Runtime) strEquals(s, t String) bool {
	if s == t {
		return true
	}
	if s == 0 || t == 0 {
		return false
	}
	sl, sb, _ := r.heap.StringMeta(heap.Ref(s))
	tl, tb, _ := r.heap.StringMeta(heap.Ref(t))
	if sl != tl || sb != tb {
		return false
	}
	return r.strFlatView(s) == r.strFlatView(t)
}

func (r *Runtime) strCompare(s, t String) int {
	if s == t {
		return 0
	}
	if a, b := r.refs.FlatASCII(heap.Ref(s)), r.refs.FlatASCII(heap.Ref(t)); a != "" && b != "" {
		return strings.Compare(a, b)
	}
	if r.strASCII(s) && r.strASCII(t) {
		return strings.Compare(r.strFlatView(s), r.strFlatView(t))
	}
	a, b := r.strForCompare(s), r.strForCompare(t)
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

func (r *Runtime) strForCompare(s String) []uint16 {
	if !r.strASCII(s) {
		return r.strUnits(s)
	}
	view := r.strFlatView(s)
	u := make([]uint16, len(view))
	for i := 0; i < len(view); i++ {
		u[i] = uint16(view[i])
	}
	return u
}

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

func (r *Runtime) strSearchText(s, t String, back bool) (int, bool) {
	text, needle := r.strFlatView(s), r.strFlatView(t)
	if len(needle) > len(text) {
		return -1, true
	}
	if !back && r.strASCII(t) {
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

func (r *Runtime) strSearchPosition(s, t String, at int) int {
	if at <= 0 {
		return at
	}
	sv := r.strFlatView(s)
	tb := r.strByteLen(t)
	end := at + tb
	if at <= len(sv)-end {
		return textUnits(sv[:at])
	}
	return r.strLen(s) - r.strLen(t) - textUnits(sv[end:])
}

func (r *Runtime) strIndexOf(s, t String, from int) int {
	if from < 0 {
		from = 0
	}
	sl, _, sf := r.heap.StringMeta(heap.Ref(s))
	tl, _, tf := r.heap.StringMeta(heap.Ref(t))
	if tl == 0 {
		if from > int(sl) {
			return int(sl)
		}
		return from
	}
	if from >= int(sl) {
		return -1
	}
	sASCII := sf&heap.StrFlagASCII != 0
	tASCII := tf&heap.StrFlagASCII != 0
	if sASCII && tASCII {
		i := strings.Index(r.strFlatView(s)[from:], r.strFlatView(t))
		if i < 0 {
			return -1
		}
		return from + i
	}
	if sASCII || int(tl) > int(sl)-from {
		return -1
	}
	if from == 0 && tf&(heap.StrFlagStartsLow|heap.StrFlagEndsHigh) == 0 {
		if at, ok := r.strSearchText(s, t, false); ok {
			return r.strSearchPosition(s, t, at)
		}
	}
	return indexUnits(r.strForCompare(s), r.strForCompare(t), from)
}

func (r *Runtime) strLastIndexOf(s, t String, end int) int {
	sl, _, sf := r.heap.StringMeta(heap.Ref(s))
	tl, _, tf := r.heap.StringMeta(heap.Ref(t))
	end = min(end, int(sl)-int(tl))
	if end < 0 {
		return -1
	}
	sASCII := sf&heap.StrFlagASCII != 0
	tASCII := tf&heap.StrFlagASCII != 0
	if sASCII && tASCII {
		return strings.LastIndex(r.strFlatView(s)[:end+int(tl)], r.strFlatView(t))
	}
	if sASCII {
		return -1
	}
	if tl == 0 {
		return end
	}
	if end == int(sl)-int(tl) && tf&(heap.StrFlagStartsLow|heap.StrFlagEndsHigh) == 0 {
		if at, ok := r.strSearchText(s, t, true); ok {
			return r.strSearchPosition(s, t, at)
		}
	}
	return lastIndexUnits(r.strForCompare(s), r.strForCompare(t), end)
}

const shortNeedle = 8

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

// Symbol is a 32-bit compressed engine-heap reference to a 16-byte KindSymbol
// object inside Runtime.heap (docs/engine-heap-design.md, "Values and
// references"). Symbols are compared by identity (uint32 equality).
type Symbol uint32

// symbolBox is the Go payload of a ClassSymbolWrapper object (Object(Symbol())),
// storing the wrapped Symbol and tracing it on GC.
type symbolBox struct {
	sym Symbol
}

func (b *symbolBox) TracePayload(v *heap.Visitor) {
	if b != nil && b.sym != 0 {
		v.VisitRef(heap.Ref(b.sym))
	}
}

// ---------------------------------------------------------------------------
// BigInt
// ---------------------------------------------------------------------------

// BigInt is a 32-bit compressed engine-heap reference to a KindHeapBigInt
// object inside Runtime.heap (docs/engine-heap-design.md, "Values and
// references"). Zero (BigInt(0)) represents nil/zero. BigInts in the 50-bit
// signed range [-2^49, 2^49-1] are held inline in Value without allocation.
type BigInt uint32

// bigIntBox is the Go payload of a ClassBigIntWrapper object (Object(1n)),
// storing the wrapped BigInt Value (short or heap) and tracing it on GC.
type bigIntBox struct {
	v Value
}

func (b *bigIntBox) TracePayload(v *heap.Visitor) {
	if b != nil && b.v.isHeapBig() {
		v.VisitRef(heap.Ref(b.v.heapBigInt()))
	}
}

// bigIntParts returns the sign and normalized []uint magnitude limbs of b.
func (r *Runtime) bigIntParts(b BigInt) (bool, []uint) {
	if b == 0 {
		return false, nil
	}
	return r.heap.HeapBigIntUintParts(heap.Ref(b))
}

func (r *Runtime) bigIntWords(b BigInt) []uint {
	_, w := r.bigIntParts(b)
	return w
}

// newBigWords allocates a HeapBigInt in r.heap with n uint limbs and sign neg.
func (r *Runtime) newBigWords(n int, neg bool) (BigInt, []uint) {
	if n == 0 {
		return 0, nil
	}
	ref, dst, err := r.heap.AllocHeapBigIntCap(n)
	if err != nil {
		panic(err)
	}
	r.heap.FinishHeapBigIntUint(ref, neg, n)
	return BigInt(ref), dst
}

// newBigInt allocates a HeapBigInt in r.heap for v (or 0 for v == 0).
func (r *Runtime) newBigInt(v int64) BigInt {
	if v == 0 {
		return 0
	}
	neg := v < 0
	var mag uint64
	if neg {
		mag = uint64(-v)
	} else {
		mag = uint64(v)
	}
	return r.bigWordMade(neg, mag).heapBigInt()
}

// parseBigIntVal parses a BigInt literal (optional 0x/0o/0b prefix or decimal
// sign) and returns a Value (50-bit ShortBigInt when in range, else HeapBigInt).
func (r *Runtime) parseBigIntVal(s string, check func() error) (Value, bool, error) {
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
		return Undefined, false, nil
	}
	for i := 0; i < len(digits); i++ {
		if bigDigitValue(digits[i]) >= base {
			return Undefined, false, nil
		}
	}
	if len(digits) > bigStringDigits[16] && bigStringTooLong(digits, base) {
		return Undefined, false, nil
	}
	mag, ok, err := bignum.ParseChecked(digits, base, check)
	if err != nil || !ok {
		return Undefined, false, err
	}
	return r.bigOf(neg, mag), true, nil
}

// bigStringDigits is, for each base, the most digits past its leading zeros
// a string may have to convert to a BigInt.
var bigStringDigits = [17]int{2: 64 * bigStringParts, 8: 21 * bigStringParts, 10: 19 * bigStringParts, 16: 16 * bigStringParts}

const bigStringParts = maxBigIntBits / 64

func bigStringTooLong(digits string, base int) bool {
	i := 0
	for i < len(digits) && digits[i] == '0' {
		i++
	}
	return len(digits)-i > bigStringDigits[base]
}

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

// stringToBigIntValChecked converts a string to a BigInt Value according to
// StringToBigInt (whitespace-only string becomes 0n).
func (r *Runtime) stringToBigIntValChecked(s string, check func() error) (Value, bool, error) {
	text := jsnum.TrimSpace(s)
	if text == "" {
		return shortBigConst(0), true, nil
	}
	return r.parseBigIntVal(text, check)
}

func (r *Runtime) bigIntCmp(a, b BigInt) int {
	an, aw := r.bigIntParts(a)
	bn, bw := r.bigIntParts(b)
	switch {
	case an && !bn:
		return -1
	case !an && bn:
		return 1
	case an:
		return bignum.Cmp(bw, aw)
	}
	return bignum.Cmp(aw, bw)
}

// bigValCmp compares two BigInt Values (short or heap) without allocating.
func (r *Runtime) bigValCmp(a, b Value) int {
	if a.isShortBig() && b.isShortBig() {
		x, y := a.int64Big(), b.int64Big()
		if x < y {
			return -1
		}
		if x > y {
			return 1
		}
		return 0
	}
	var abuf, bbuf bigScratch
	an, aw := r.bigParts(a, &abuf)
	bn, bw := r.bigParts(b, &bbuf)
	switch {
	case an && !bn:
		return -1
	case !an && bn:
		return 1
	case an:
		return bignum.Cmp(bw, aw)
	}
	return bignum.Cmp(aw, bw)
}

func (r *Runtime) bigIntText(b BigInt, base int) string {
	neg, w := r.bigIntParts(b)
	return string(bignum.Append(nil, neg, w, base))
}

func (r *Runtime) bigValText(v Value, base int) string {
	var buf bigScratch
	neg, w := r.bigParts(v, &buf)
	return string(bignum.Append(nil, neg, w, base))
}

func (r *Runtime) bigIntFloat(b BigInt) float64 {
	neg, w := r.bigIntParts(b)
	f := bignum.Float64(w)
	if neg {
		return -f
	}
	return f
}

func (r *Runtime) bigValFloat(v Value) float64 {
	if v.isShortBig() {
		return float64(v.int64Big())
	}
	return r.bigIntFloat(v.heapBigInt())
}

// bigIntValFromFloat converts an integral float64 to a BigInt Value exactly.
func (r *Runtime) bigIntValFromFloat(f float64) (Value, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return Undefined, false
	}
	if f > -(1<<63) && f < 1<<63 {
		return r.shortBig(int64(f)), true
	}
	mag, neg, ok := bignum.FromFloat64(f)
	if !ok {
		return Undefined, false
	}
	return r.bigOf(neg, mag), true
}

// padPrefix writes a short result with a truncated filler. A prefix
// always has a byte range, possibly including a final half to drop.
// Neither end of s can form a pair with the filler. Three bytes per
// unit bound the result, including a high surrogate at the cut. sLen and pLen are
// the strings' lengths and sFlags is s's flags, 0 for the empty string's.
func (r *Runtime) padPrefix(s, pad String, sLen, pLen int, sFlags uint16, need int, start bool) String {
	pv := r.strFlatView(pad)
	_, to, ascii, whole := sharedTextRange(pv, pLen, 0, need)
	f := pv[:to]
	g := r.strFlatView(s)
	n := len(f) + len(g)
	if !whole {
		n--
	}
	var out String
	var b []byte
	if ascii && (sLen == 0 || sFlags&heap.StrFlagASCII != 0) {
		out, b = r.newFlatASCII(n)
	} else {
		// The ends are the parts' own: s's at its side, the filler's at the
		// other and, where s is empty, at both.
		flags, sEnd := textEnds(f), uint16(heap.StrFlagEndsHigh)
		if !whole {
			flags |= heap.StrFlagEndsHigh
		}
		if !start {
			sEnd = heap.StrFlagStartsLow
		}
		if sLen != 0 {
			flags = flags&^sEnd | sFlags&sEnd
		}
		out, b = r.newFlatUTF8(n, sLen+need, flags)
	}
	at := 0
	if !start {
		at = copy(b, g)
	}
	if whole {
		at += copy(b[at:], f)
	} else {
		at += copy(b[at:], f[:to-4])
		// The high half of the character of four bytes there: its bits above
		// the tenth, less 0x40, in the three bytes of a surrogate.
		c := f[to-4:]
		hi := (uint32(c[0])&7<<8 | uint32(c[1])&0x3F<<2 | uint32(c[2])&0x3F>>4) - 0x40
		b[at], b[at+1], b[at+2] = 0xED, byte(0xA0|hi>>6), byte(0x80|hi&0x3F)
		at += 3
	}
	if start {
		copy(b[at:], g)
	}
	return out
}

// textEnds is the flags of a string of the text b, not all ASCII, that say an
// end of it is half of a surrogate pair.
func textEnds(b string) uint16 {
	eh, sl := wtf8.UnpairedEnds(b)
	var flags uint16
	if eh {
		flags |= heap.StrFlagEndsHigh
	}
	if sl {
		flags |= heap.StrFlagStartsLow
	}
	return flags
}

package vm

import (
	"math"
	"math/bits"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/go-quickjs/go-quickjs/internal/jsnum"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

func (r *Runtime) initStringBuiltins() {
	p := r.proto.str

	ctor := r.newCtor("String", 1, p, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s := emptyString
		if len(args) > 0 {
			// String(sym) is the only conversion that accepts a symbol; every
			// implicit one throws. Under new, a symbol is still rejected.
			if args[0].IsSymbol() && !rt.Constructing() {
				return Str(NewString(args[0].Symbol().String())), nil
			}
			v, err := rt.toString(args[0])
			if err != nil {
				return Undefined, err
			}
			s = v
		}
		if !rt.Constructing() {
			return Str(s), nil
		}
		o := newObject(rt.proto.str, ClassStringWrapper)
		o.setData(s)
		return Obj(o), nil
	})
	// Called, of a primitive, applied without a frame, by the interpreter
	// and by native code; a
	// construction is never.
	setElemOp(r, ctor, elemStringOf)

	r.defMethod(ctor, "fromCharCode", 1, stringFromCharCode)

	r.defMethod(ctor, "fromCodePoint", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		var buf [64]byte
		b := buf[:0]
		units, ascii := 0, true
		for _, a := range args {
			n := a.num
			if !a.IsNumber() {
				var err error
				n, err = rt.toNumber(a)
				if err != nil {
					return Undefined, err
				}
			}
			cp := uint32(n)
			if cp > utf8.MaxRune || float64(cp) != n {
				return Undefined, rt.throwRangeError("invalid code point %v", n)
			}
			switch {
			case cp > 0xFFFF:
				b = utf8.AppendRune(b, rune(cp))
				units += 2
				ascii = false
			default:
				b = appendUnit(b, uint16(cp))
				units++
				ascii = ascii && cp < 0x80
			}
		}
		return Str(rt.unitsText(b, units, ascii)), nil
	})

	setElemOp(r, ctor.getOwn(r.atoms.intern("fromCharCode")).value().Object(), elemStrFromCharCode)
	setElemOp(r, ctor.getOwn(r.atoms.intern("fromCodePoint")).value().Object(), elemStrFromCodePoint)

	r.defMethod(ctor, "raw", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		strsVal := arg(args, 0)
		rawVal, err := rt.getValueProp(strsVal, atomRaw)
		if err != nil {
			return Undefined, err
		}
		raw, err := rt.viewArrayLike(rawVal)
		if err != nil {
			return Undefined, err
		}
		// A raw piece and the substitution after it may end and begin with the
		// halves of one character, which the builder joins. The pieces are
		// read as they are written, as the standard has it: listed first, a
		// length of billions was billions of values before the string was
		// found too long.
		sb := rt.newParts()
		for i := int64(0); i < raw.n; i++ {
			if err := rt.tick(); err != nil {
				return Undefined, err
			}
			part, err := raw.get(rt, i)
			if err != nil {
				return Undefined, err
			}
			s, err := rt.toString(part)
			if err != nil {
				return Undefined, err
			}
			sb.WriteString(s.Go())
			if i+1 < raw.n && i+1 < int64(len(args)) {
				sub, err := rt.toString(args[i+1])
				if err != nil {
					return Undefined, err
				}
				sb.WriteString(sub.Go())
			}
			if err := sb.check(); err != nil {
				return Undefined, err
			}
		}
		return rt.builtString(sb.String())
	})

	// The receiver of a String method may be a primitive or a wrapper.
	thisStr := stringReceiver

	// Unlike the rest, these two are not generic: they hand back the string a
	// receiver already is or holds, and there is nothing to hand back for a
	// receiver that is neither.
	thisStringValue := func(rt *Runtime, this Value) (*String, error) {
		switch {
		case this.IsString():
			return this.String(), nil
		case this.IsObject() && this.Object().class == ClassStringWrapper:
			if s, ok := this.Object().dataOf().(*String); ok {
				return s, nil
			}
		}
		return nil, rt.throwTypeError("not a string")
	}
	r.defMethod(p, "toString", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStringValue(rt, this)
		if err != nil {
			return Undefined, err
		}
		return Str(s), nil
	})
	r.defMethod(p, "valueOf", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStringValue(rt, this)
		if err != nil {
			return Undefined, err
		}
		return Str(s), nil
	})

	r.defMethod(p, "charAt", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		i, err := rt.toInteger(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		if i < 0 || i >= float64(s.Len()) {
			return Str(emptyString), nil
		}
		return Str(rt.unitString(s, int(i))), nil
	})

	r.defMethod(p, "charCodeAt", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		i, err := rt.toInteger(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		c := -1
		if i >= 0 && i < float64(s.Len()) {
			c = s.CharCodeAt(int(i))
		}
		if c < 0 {
			return Float(nan()), nil
		}
		return Int(c), nil
	})

	r.recordJITStringIntrinsic(ctor)

	r.defMethod(p, "codePointAt", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		i, err := rt.toInteger(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		if i < 0 || i >= float64(s.Len()) {
			return Undefined, nil
		}
		return Int(int(s.CodePointAt(int(i)))), nil
	})

	r.defMethod(p, "at", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		i, err := rt.toInteger(arg(args, 0))
		if err != nil {
			return Undefined, err
		}
		if i < 0 {
			i += float64(s.Len())
		}
		if i < 0 || i >= float64(s.Len()) {
			return Undefined, nil
		}
		return Str(rt.unitString(s, int(i))), nil
	})

	r.defMethod(p, "indexOf", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, needle, err := rt.strAndSearch(thisStr, this, args)
		if err != nil {
			return Undefined, err
		}
		// The position is narrowed while it is still a number: an infinity
		// has no int to convert to, and converting one wraps rather than
		// saturates, which put a search past the end back at the start.
		from, err := rt.clampedPosition(arg(args, 1), s.Len())
		if err != nil {
			return Undefined, err
		}
		return Int(s.IndexOf(needle, from)), nil
	})

	r.defMethod(p, "lastIndexOf", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, needle, err := rt.strAndSearch(thisStr, this, args)
		if err != nil {
			return Undefined, err
		}
		// The starting point is converted after the search string, and NaN --
		// which is what undefined becomes -- means the end of the string
		// rather than the beginning.
		end := s.Len()
		if len(args) > 1 {
			n, err := rt.toNumber(args[1])
			if err != nil {
				return Undefined, err
			}
			if !math.IsNaN(n) {
				switch {
				case n < 0:
					end = 0
				case n < float64(end):
					end = int(n)
				}
			}
		}
		return Int(s.LastIndexOf(needle, end)), nil
	})

	r.defMethod(p, "includes", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, needle, err := rt.strAndPattern(thisStr, this, args, "includes")
		if err != nil {
			return Undefined, err
		}
		from, err := rt.clampedPosition(arg(args, 1), s.Len())
		if err != nil {
			return Undefined, err
		}
		if from == 0 && !s.ascii && needle.length > 0 && needle.length <= s.length && needle.byteSearchable() {
			if needle.length == 1 && s.left != nil {
				return Bool(s.searchUnit(needle, false) >= 0), nil
			}
			if at, ok := s.searchText(needle, false); ok {
				return Bool(at >= 0), nil
			}
			return Bool(indexUnits(s.unitsOrCompare(), needle.unitsOrCompare(), 0) >= 0), nil
		}
		return Bool(s.IndexOf(needle, from) >= 0), nil
	})

	r.defMethod(p, "startsWith", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, needle, err := rt.strAndPattern(thisStr, this, args, "startsWith")
		if err != nil {
			return Undefined, err
		}
		from, err := rt.clampedPosition(arg(args, 1), s.Len())
		if err != nil {
			return Undefined, err
		}
		if from+needle.Len() > s.Len() {
			return False, nil
		}
		return Bool(s.hasAt(needle, from)), nil
	})

	r.defMethod(p, "endsWith", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, needle, err := rt.strAndPattern(thisStr, this, args, "endsWith")
		if err != nil {
			return Undefined, err
		}
		// The position names where the match must end rather than begin, and
		// undefined means the end of the string rather than zero.
		end := s.Len()
		if ev := arg(args, 1); !ev.IsUndefined() {
			var err error
			if end, err = rt.clampedPosition(ev, s.Len()); err != nil {
				return Undefined, err
			}
		}
		start := end - needle.Len()
		if start < 0 {
			return False, nil
		}
		return Bool(s.hasAt(needle, start)), nil
	})

	r.defMethod(p, "slice", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		n := s.Len()
		start, err := rt.relativeIndex(arg(args, 0), n, 0)
		if err != nil {
			return Undefined, err
		}
		end, err := rt.relativeIndex(arg(args, 1), n, n)
		if err != nil {
			return Undefined, err
		}
		if start >= end {
			return Str(emptyString), nil
		}
		if end-start == 1 {
			return Str(rt.unitString(s, start)), nil
		}
		return Str(rt.kept(s, s.Substring(start, end))), nil
	})

	r.defMethod(p, "substring", 2, stringSubstring)

	r.defMethod(p, "toUpperCase", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		if s.ascii {
			return Str(rt.asciiCaseMemo(s, true)), nil
		}
		return Str(NewString(caseConvert(s.Go(), true))), nil
	})
	r.defMethod(p, "toLowerCase", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		if s.ascii {
			return Str(rt.asciiCaseMemo(s, false)), nil
		}
		return Str(NewString(caseConvert(s.Go(), false))), nil
	})

	r.defMethod(p, "trim", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		return Str(rt.kept(s, rt.trimString(s, true, true))), nil
	})
	r.defMethod(p, "trimStart", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		return Str(rt.kept(s, rt.trimString(s, true, false))), nil
	})
	r.defMethod(p, "trimEnd", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		return Str(rt.kept(s, rt.trimString(s, false, true))), nil
	})

	r.defMethod(p, "concat", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		if len(args) == 0 {
			return Str(s), nil
		}
		if len(args) >= 8 && rt.meter == nil && s.ascii && s.left == nil {
			if out := joinASCII(s.s, args, ""); out != nil {
				return Str(out), nil
			}
		}
		// The arguments are converted in order, a length past a string's
		// refused where it is reached. A short result is written once,
		// into its own allocation, as Concat writes one of two parts:
		// joined a pair at a time, each join had made a String. A long one,
		// or one that joins the halves of a pair, is joined a pair at a
		// time as + joins them.
		var buf [8]*String
		parts := buf[:0]
		if len(args) >= len(buf) {
			parts = make([]*String, 0, len(args)+1)
		}
		parts = append(parts, s)
		n, size, pairs := s.length, s.byteLenShallow(), false
		// The end the next part joins: an empty part has none, and leaves
		// the one before it to meet the part after.
		endsHigh := s.endsHigh
		for _, a := range args {
			o, err := rt.toString(a)
			if err != nil {
				return Undefined, err
			}
			if n += o.length; n > maxStringLength {
				return Undefined, rt.throwStringLength()
			}
			if size < ropeThreshold {
				size += o.byteLenShallow()
			}
			if o.length != 0 {
				pairs = pairs || endsHigh && o.startsLow
				endsHigh = o.endsHigh
			}
			parts = append(parts, o)
		}
		if n == 0 {
			return Str(emptyString), nil
		}
		if size >= ropeThreshold || pairs {
			out := s
			for _, o := range parts[1:] {
				if out, err = rt.concat(out, o); err != nil {
					return Undefined, err
				}
			}
			return Str(out), nil
		}
		out, b := newFlatBytes(size)
		w, ascii := 0, true
		for _, o := range parts {
			if o.length == 0 {
				continue
			}
			if w == 0 {
				out.startsLow = o.startsLow
			}
			w += copy(b[w:], o.s)
			out.endsHigh = o.endsHigh
			ascii = ascii && o.ascii
		}
		out.setBytes(b)
		out.length, out.ascii = n, ascii
		return Str(out), nil
	})

	r.defMethod(p, "repeat", 1, stringRepeat)

	r.strSplitFn = r.defMethod(p, "split", 2, stringSplit)

	// One argument each: the padding string is optional, and a function's
	// length counts only what it requires.
	r.defMethod(p, "padStart", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.padString(thisStr, this, args, true)
	})
	r.defMethod(p, "padEnd", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.padString(thisStr, this, args, false)
	})

	r.strReplaceFn = r.defMethod(p, "replace", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.stringReplace(thisStr, this, args, false)
	})
	r.defMethod(p, "replaceAll", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.stringReplace(thisStr, this, args, true)
	})

	r.defMethod(p, "isWellFormed", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		// An ASCII string has no surrogate, and is not flattened to say so.
		return Bool(s.ascii || wtf8.WellFormed(s.Go())), nil
	})
	r.defMethod(p, "toWellFormed", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		// A string that has no lone surrogate is its own answer, not one
		// made of the same text and scanned again.
		if s.ascii || wtf8.WellFormed(s.Go()) {
			return Str(s), nil
		}
		return Str(NewString(wtf8.ToWellFormed(s.Go()))), nil
	})

	// Every tier calls these without a frame where their checks pass: on a
	// string, of arguments that convert without calling anything.
	for name, op := range map[string]uint8{
		"at": elemStrAt, "charAt": elemStrCharAt, "charCodeAt": elemStrCharCodeAt, "codePointAt": elemStrCodePointAt,
		"indexOf": elemStrIndexOf, "lastIndexOf": elemStrLastIndexOf, "includes": elemStrIncludes,
		"startsWith": elemStrStartsWith, "endsWith": elemStrEndsWith, "slice": elemStrSlice, "substring": elemStrSubstring,
		"toUpperCase": elemStrToUpperCase, "toLowerCase": elemStrToLowerCase, "trim": elemStrTrim,
		"trimStart": elemStrTrimStart, "trimEnd": elemStrTrimEnd, "concat": elemStrConcat, "repeat": elemStrRepeat,
		"padStart": elemStrPadStart, "padEnd": elemStrPadEnd, "isWellFormed": elemStrIsWellFormed,
		"toWellFormed": elemStrToWellFormed,
	} {
		setElemOp(r, p.getOwn(r.atoms.intern(name)).value().Object(), op)
	}

	// Strings are iterable by code point, not by code unit, so a surrogate
	// pair yields one element.
	r.defSymbolMethod(p, r.wellKnown.iterator, "[Symbol.iterator]", 0,
		func(rt *Runtime, this Value, args []Value) (Value, error) {
			s, err := thisStr(rt, this)
			if err != nil {
				return Undefined, err
			}
			return rt.newStringIterator(s)
		})
}

// appendUnit appends the WTF-8 text of code unit c to b, the text of the
// code units before it: a low surrogate after a high one makes the pair's
// code point, which WTF-8 spells as one, and any other surrogate is three
// bytes of its own.
func appendUnit(b []byte, c uint16) []byte {
	switch {
	case c < 0x80:
		return append(b, byte(c))
	case c < 0x800:
		return append(b, byte(0xC0|c>>6), byte(0x80|c&0x3F))
	case c >= 0xDC00 && c <= 0xDFFF:
		// A high surrogate's text is 0xED and a byte from 0xA0 to 0xAF;
		// 0xED begins a sequence, so the three bytes are one.
		if n := len(b); n >= 3 && b[n-3] == 0xED && b[n-2] >= 0xA0 && b[n-2] <= 0xAF {
			hi := 0xD000 | rune(b[n-2]&0x3F)<<6 | rune(b[n-1]&0x3F)
			return utf8.AppendRune(b[:n-3], utf16.DecodeRune(hi, rune(c)))
		}
	}
	return append(b, byte(0xE0|c>>12), byte(0x80|(c>>6)&0x3F), byte(0x80|c&0x3F))
}

// unitsText is the string of WTF-8 text b, units code units long, every one
// ASCII where ascii says so, as appendUnit writes it: the runtime's own
// string of a character below 256, and otherwise a copy of b in the
// String's own allocation where it is short.
func (r *Runtime) unitsText(b []byte, units int, ascii bool) *String {
	switch {
	case units == 0:
		return emptyString
	case units == 1 && ascii:
		return r.asciiCharString(b[0])
	case units == 1 && len(b) == 2 && b[0] < 0xC4:
		return r.latin1CharString(b[0]<<6 | b[1]&0x3F)
	}
	out, room := newFlatBytes(len(b))
	copy(room, b)
	out.setBytes(room)
	out.length, out.ascii = units, ascii
	if !ascii {
		out.endsHigh, out.startsLow = wtf8.UnpairedEnds(out.s)
	}
	return out
}

// thisStrFunc is the receiver-unwrapping helper shared by the String methods.
type thisStrFunc func(*Runtime, Value) (*String, error)

// strAndSearch resolves the receiver and the first argument as strings, which
// the search methods all need.
func (r *Runtime) strAndSearch(thisStr thisStrFunc, this Value, args []Value) (*String, *String, error) {
	s, err := thisStr(r, this)
	if err != nil {
		return nil, nil, err
	}
	needle, err := r.toString(arg(args, 0))
	if err != nil {
		return nil, nil, err
	}
	return s, needle, nil
}

// strAndPattern is strAndSearch for the three methods that refuse a regular
// expression outright.
//
// `"a".includes(/a/)` is a TypeError rather than a search for "/a/": these
// three take text, and a pattern given to one is a mistake. What counts as a
// regular expression is what Symbol.match says, which is a read that may throw.
func (r *Runtime) strAndPattern(thisStr thisStrFunc, this Value, args []Value,
	name string) (*String, *String, error) {
	s, err := thisStr(r, this)
	if err != nil {
		return nil, nil, err
	}
	isRe, err := r.isRegExp(arg(args, 0))
	if err != nil {
		return nil, nil, err
	}
	if isRe {
		return nil, nil, r.throwTypeError(
			"String.prototype.%s takes a string, not a regular expression", name)
	}
	needle, err := r.toString(arg(args, 0))
	if err != nil {
		return nil, nil, err
	}
	return s, needle, nil
}

// clampIndex converts an index argument, clamping rather than treating a
// negative value as an offset from the end.
func (r *Runtime) clampIndex(v Value, length, def int) (int, error) {
	if v.IsUndefined() {
		return def, nil
	}
	n, err := r.toInteger(v)
	if err != nil {
		return 0, err
	}
	switch {
	case n < 0 || math.IsNaN(n):
		return 0, nil
	case n > float64(length):
		return length, nil
	}
	return int(n), nil
}

func (r *Runtime) padString(thisStr thisStrFunc, this Value, args []Value, atStart bool) (Value, error) {
	s, err := thisStr(r, this)
	if err != nil {
		return Undefined, err
	}
	target, err := r.toInteger(arg(args, 0))
	if err != nil {
		return Undefined, err
	}
	if target <= float64(s.Len()) {
		return Str(s), nil
	}
	var pad *String
	switch pv := arg(args, 1); {
	case pv.IsString():
		pad = pv.String()
	case pv.IsUndefined():
		pad = r.asciiCharString(' ')
	default:
		pad, err = r.toString(pv)
		if err != nil {
			return Undefined, err
		}
	}
	if pad.Len() == 0 {
		return Str(s), nil
	}
	// Past a string's length only now, as StringPad has it: the filler
	// converted first, and none of it the string itself.
	if target > maxStringLength {
		return Undefined, r.throwStringLength()
	}
	need := int(target) - s.Len()
	if err := r.reserveMemory(need * 3); err != nil {
		return Undefined, err
	}
	if pad.ascii {
		return Str(padASCII(s, pad.Go(), need, atStart)), nil
	}
	return Str(r.padWide(s, pad, need, atStart)), nil
}

// padWide is s with need code units of the filler pad, which is not all
// ASCII, before it, where atStart, or after it.
//
// The filler is counted in code units, as the result is: in runes a lone
// surrogate is three, and the result came out short. It is built with
// the halves of a pair joined where one copy meets the next.
//
//go:noinline
func (r *Runtime) padWide(s, pad *String, need int, atStart bool) *String {
	var filler *String
	if need <= pad.Len() {
		if need < pad.length && need+s.Len() < ropeThreshold/3 && !s.startsLow && !s.endsHigh {
			return padPrefix(s, pad, need, atStart)
		}
		filler = r.kept(pad, pad.Substring(0, need))
	} else {
		n, tail := need/pad.Len(), need%pad.Len()
		// Where the whole copies need new storage anyway, write a
		// short receiver and tail there too. Leave a pair across
		// the receiver's boundary to Concat.
		if n > 1 && tail < ropeThreshold && s.byteLenShallow() < ropeThreshold &&
			!(atStart && s.startsLow || !atStart && s.endsHigh) {
			return padRepeated(s, pad, n, tail, atStart)
		}
		filler = repeatFlatString(pad, pad.Go(), n)
		if tail != 0 {
			filler = filler.Concat(r.kept(pad, pad.Substring(0, tail)))
		}
	}
	if atStart {
		return filler.Concat(s)
	}
	return s.Concat(filler)
}

// padASCII is s with need code units of the ASCII filler f before it, where
// atStart, or after it: f repeated, the last copy cut short, which is its
// bytes. A short result is written once, into its own allocation; a long
// one joins the filler to s as Concat joins them, a rope over s.
func padASCII(s *String, f string, need int, atStart bool) *String {
	if n := s.byteLenShallow() + need; n < ropeThreshold {
		g := s.Go()
		out, b := newFlatBytes(n)
		if atStart {
			fillRepeat(b[:need], f)
			copy(b[need:], g)
			out.endsHigh = s.endsHigh
		} else {
			copy(b, g)
			fillRepeat(b[len(g):], f)
			out.startsLow = s.startsLow
		}
		out.setBytes(b)
		out.length, out.ascii = s.length+need, s.ascii
		return out
	}
	filler, b := newFlatBytes(need)
	fillRepeat(b, f)
	filler.length, filler.ascii = need, true
	filler.setBytes(b)
	if atStart {
		return filler.Concat(s)
	}
	return s.Concat(filler)
}

// stringReplace implements replace and replaceAll for a string pattern.
func (r *Runtime) stringReplace(thisStr thisStrFunc, this Value, args []Value, all bool) (Value, error) {
	if this.IsNullish() {
		return Undefined, r.throwTypeError("String.prototype.replace called on %s", this.Kind())
	}
	// A string replaced in a string, by a RegExp whose replace is the
	// built-in, is replaced by the built-in directly; see replaceDirect.
	// replaceAll's checks first ask whether the pattern is a RegExp, by its
	// Symbol.match, and read its flags, which, the realm's own, run nothing
	// and say what the pattern's flags say.
	if pat := arg(args, 0); this.IsString() && arg(args, 1).IsString() {
		if fl, ok := r.replaceDirect(pat); ok && (!all || propsIntact(r.proto.regexp, r.regexpSymMatchProps)) {
			if all && fl&regexp.FlagGlobal == 0 {
				return Undefined, r.throwTypeError("replaceAll requires a global regular expression")
			}
			return r.regExpReplace(pat, []Value{this, args[1]}, fl, true)
		}
	}
	// The pattern is asked for its symbol method first, so that a subclass --
	// or anything else -- can define how it replaces. Only an object is asked:
	// a primitive cannot carry the method itself, and reaching through to its
	// wrapper prototype would let a change there rewrite every string replace
	// in the program.
	if pat := arg(args, 0); pat.IsObject() {
		// replaceAll additionally insists on the global flag, since replacing
		// once would silently do the wrong thing.
		if all {
			isRe, err := r.isRegExp(pat)
			if err != nil {
				return Undefined, err
			}
			if isRe {
				flags, err := r.getValueProp(pat, atomFlags)
				if err != nil {
					return Undefined, err
				}
				if flags.IsNullish() {
					return Undefined, r.throwTypeError("the pattern has no flags")
				}
				fs, err := r.toString(flags)
				if err != nil {
					return Undefined, err
				}
				if !strings.Contains(fs.Go(), "g") {
					return Undefined, r.throwTypeError(
						"replaceAll requires a global regular expression")
				}
			}
		}
		var m Value
		if pat.IsObject() {
			var err error
			m, err = r.getValueProp(pat, r.atoms.internSymbol(r.wellKnown.replace))
			if err != nil {
				return Undefined, err
			}
		}
		if !m.IsNullish() {
			if !isCallable(m) {
				return Undefined, r.throwTypeError("the pattern's replace method is not callable")
			}
			return r.call2(m, pat, this, arg(args, 1))
		}
	}
	s, err := thisStr(r, this)
	if err != nil {
		return Undefined, err
	}
	pattern, err := r.toString(arg(args, 0))
	if err != nil {
		return Undefined, err
	}
	replVal := arg(args, 1)
	// A replacement that is not a function is converted once, before the
	// search: a toString that counts its calls sees exactly one, however many
	// matches there turn out to be -- including none at all.
	replText := ""
	if !isCallable(replVal) {
		rs, err := r.toString(replVal)
		if err != nil {
			return Undefined, err
		}
		replText = rs.Go()
		replVal = Undefined
	}

	// Everything here counts in code units rather than bytes: the position a
	// replacement function is given, and the text `$\'` and "$`" stand for,
	// are indices into the string as a script sees it.
	patLen := pattern.Len()
	// One list for the replacement function's arguments, refilled per match.
	var argv [3]Value
	if patLen == 0 && !all {
		// An empty pattern matches at the start.
		repl, err := r.replacementFor(replVal, replText, pattern, 0, s, &argv)
		if err != nil {
			return Undefined, err
		}
		out, err := r.concat(NewString(r.ownText(repl)), s)
		if err != nil {
			return Undefined, err
		}
		return Str(out), nil
	}

	// The result goes into one buffer: joined one piece at a time, a string
	// with a million matches would be a million rope nodes.
	sb := r.newParts()
	pos := 0
	for {
		i := s.IndexOf(pattern, pos)
		if i < 0 {
			break
		}
		sb.WriteString(s.Substring(pos, i).Go())
		repl, err := r.replacementFor(replVal, replText, pattern, i, s, &argv)
		if err != nil {
			return Undefined, err
		}
		sb.WriteString(repl)
		if err := sb.check(); err != nil {
			return Undefined, err
		}
		pos = i + patLen
		if !all {
			break
		}
		if patLen == 0 {
			// Avoid looping forever on an empty pattern.
			if pos >= s.Len() {
				break
			}
			sb.WriteString(s.Substring(pos, pos+1).Go())
			pos++
		}
		if err := r.tick(); err != nil {
			return Undefined, err
		}
	}
	sb.WriteString(s.Substring(pos, s.Len()).Go())
	return r.builtString(sb.String())
}

// replacementFor produces the text a single match is replaced with, calling the
// replacement function when one was supplied.
func (r *Runtime) replacementFor(replVal Value, replText string, matched *String,
	offset int, whole *String, argv *[3]Value) (string, error) {
	if isCallable(replVal) {
		argv[0], argv[1], argv[2] = Str(matched), Int(offset), Str(whole)
		res, err := r.callDirect(replVal, Undefined, argv[:])
		if err != nil {
			return "", err
		}
		s, err := r.toString(res)
		if err != nil {
			return "", err
		}
		return s.Go(), nil
	}
	// The replacement may name the match and the text around it, the same way
	// it may for a regular expression -- there are simply no capture groups.
	j := subjectOf(whole)
	return r.getSubstitution(matched, &j, offset, nil, Undefined, replText)
}

// newStringIterator iterates a string by code point.
func (r *Runtime) newStringIterator(s *String) (Value, error) {
	iter := newObject(r.proto.stringIter, ClassIterator)
	iter.setData(&stringIterData{s: s})
	return Obj(iter), nil
}

// stringIterData is where a string iterator is in its string.
type stringIterData struct {
	s *String
	i int
}

// initStringIteratorProto fills in %StringIteratorPrototype%, whose next method
// every string iterator shares.
func (r *Runtime) initStringIteratorProto() {
	p := r.proto.stringIter
	r.defMethod(p, "next", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		var d *stringIterData
		if this.IsObject() {
			d, _ = this.Object().dataOf().(*stringIterData)
		}
		if d == nil {
			return Undefined, rt.throwTypeError(
				"String Iterator.prototype.next called on an incompatible receiver")
		}
		if d.i >= d.s.Len() {
			return Obj(rt.iterResult(Undefined, true)), nil
		}
		// A surrogate pair is one code point and advances by two units.
		width := 1
		if cp := d.s.CodePointAt(d.i); cp > 0xFFFF {
			width = 2
		}
		v := rt.kept(d.s, d.s.Substring(d.i, d.i+width))
		d.i += width
		return Obj(rt.iterResult(Str(v), false)), nil
	})
	p.setOwnRaw(r.atoms.internSymbol(r.wellKnown.toStringTag),
		Str(NewString("String Iterator")), propConfigurable)
}

func asciiTrimSpace(c byte) bool {
	return c == ' ' || c-'\t' <= '\r'-'\t'
}

// trimString is s without the whitespace at its start, where left, and at
// its end, where right: s itself where there is none, and otherwise the
// bytes between, which are s's, in one allocation.
func (r *Runtime) trimString(s *String, left, right bool) *String {
	g := s.Go()
	t := g
	from := 0
	if s.ascii {
		if left {
			for len(t) > 0 && asciiTrimSpace(t[0]) {
				t = t[1:]
			}
		}
		if right {
			for len(t) > 0 && asciiTrimSpace(t[len(t)-1]) {
				t = t[:len(t)-1]
			}
		}
	} else {
		if left {
			t = jsnum.TrimLeftSpace(t)
			from = len(g) - len(t)
		}
		if right {
			t = jsnum.TrimRightSpace(t)
		}
	}
	switch {
	case len(t) == len(g):
		return s
	case t == "":
		return emptyString
	case len(t) == 1:
		return r.asciiCharString(t[0])
	case s.ascii:
		return &String{s: t, length: len(t), ascii: true}
	}
	// Every non-ASCII character in WTF-8 takes more bytes than
	// UTF-16 units. Count only the removed ends, even when the
	// retained text is long.
	out := &String{s: t}
	length := s.length
	if from != 0 {
		length -= wtf8.Count(g[:from])
	}
	if end := from + len(t); end != len(g) {
		length -= wtf8.Count(g[end:])
	}
	out.length, out.ascii = length, len(t) == length
	if !out.ascii {
		out.endsHigh, out.startsLow = wtf8.UnpairedEnds(t)
	}
	return out
}

// formatFixed implements Number.prototype.toFixed.
//
// A magnitude of 10**21 or more is written the way ToString writes it, since
// beyond that a double has no digits left to place after the point. Below it
// the rounding takes the larger value on a tie, which is what the
// specification asks for and not what formatting a float would do.
func formatFixed(n float64, digits int) string {
	return string(appendFixed(nil, n, digits))
}

// appendFixed is formatFixed appending to dst, which lets toFixed write the
// digits where the string will keep them.
func appendFixed(dst []byte, n float64, digits int) []byte {
	if math.Abs(n) >= 1e21 {
		return jsnum.AppendFloat(dst, n)
	}
	if n < 0 {
		dst, n = append(dst, '-'), -n
	}
	if digits <= maxFixedIntDigits {
		return appendFixedInt(dst, n, digits)
	}
	// strconv rounds the exact value correctly, but a tie to even. A tie is
	// an expansion that ends one place past the last digit kept, with a 5,
	// and the expansion of m*2**p ends -p places after the point -- so only
	// that one case needs the digits taken by hand. -0 has no sign here.
	if _, p := binaryParts(n); n == 0 || -p != digits+1 {
		return strconv.AppendFloat(dst, math.Abs(n), 'f', digits, 64)
	}
	return append(dst, formatFixedExact(n, digits)...)
}

// maxFixedIntDigits is the most digits after the point appendFixedInt
// writes: 10**19 is the largest power of ten a uint64 holds.
const maxFixedIntDigits = 19

// pow10Uint64 holds the powers of ten a uint64 holds.
var pow10Uint64 = [20]uint64{
	1, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9,
	1e10, 1e11, 1e12, 1e13, 1e14, 1e15, 1e16, 1e17, 1e18, 1e19,
}

// appendFixedInt is appendFixed of a non-negative x below 10**21 with at most
// maxFixedIntDigits digits after the point, worked out in integers: x is
// m*2**p exactly, so x*10**digits is m*10**digits*2**p, which in 128 bits is
// exact, and the integer the specification asks for -- the nearest, the
// larger on a tie -- is that plus a half, rounded down. It is what strconv
// would do for 'f' with a precision, which is to work through every digit of
// x in a decimal of its own, without the work.
func appendFixedInt(dst []byte, x float64, digits int) []byte {
	m, p := binaryParts(x)
	var hi, lo uint64
	if p >= 0 {
		// An integer, of 70 bits at most below 10**21: its digits, then
		// zeros after the point.
		if p >= 64 {
			hi = m << (p - 64)
		} else {
			hi, lo = m>>(64-p), m<<p
		}
		at := len(dst)
		dst = appendUint128(dst, hi, lo)
		if len(dst) == at {
			dst = append(dst, '0')
		}
		if digits > 0 {
			dst = append(dst, '.')
			for range digits {
				dst = append(dst, '0')
			}
		}
		return dst
	}
	// m is below 2**53 and 10**digits below 2**64, so their product is
	// below 2**117; shifted down by more than that, it and the half added
	// are below one, and the result is zero.
	if s := uint(-p); s <= 117 {
		hi, lo = bits.Mul64(m, pow10Uint64[digits])
		var c uint64
		if s <= 64 {
			lo, c = bits.Add64(lo, 1<<(s-1), 0)
			hi += c
		} else {
			hi += 1 << (s - 65)
		}
		if s >= 64 {
			hi, lo = 0, hi>>(s-64)
		} else {
			hi, lo = hi>>s, lo>>s|hi<<(64-s)
		}
	}
	// The integer's digits, with the point placed digits from the right and
	// zeros ahead where it has fewer.
	at := len(dst)
	dst = appendUint128(dst, hi, lo)
	n := len(dst) - at
	if n <= digits {
		pad := digits + 1 - n
		for range pad {
			dst = append(dst, 0)
		}
		copy(dst[at+pad:], dst[at:at+n])
		for i := at; i < at+pad; i++ {
			dst[i] = '0'
		}
		n += pad
	}
	if digits == 0 {
		return dst
	}
	return insertPoint(dst, at+n-digits)
}

// appendUint128 appends the decimal digits of hi*2**64+lo, and nothing for
// zero.
func appendUint128(dst []byte, hi, lo uint64) []byte {
	if hi == 0 {
		if lo == 0 {
			return dst
		}
		return strconv.AppendUint(dst, lo, 10)
	}
	// Nineteen digits at a time from the bottom, the top first: below 2**128
	// there are three such chunks at most.
	const chunk = 1e19
	var parts [3]uint64
	k := 0
	for hi != 0 {
		var r uint64
		qhi := hi / chunk
		lo, r = bits.Div64(hi%chunk, lo, chunk)
		hi = qhi
		parts[k] = r
		k++
	}
	dst = strconv.AppendUint(dst, lo, 10)
	for k--; k >= 0; k-- {
		var buf [19]byte
		b := strconv.AppendUint(buf[:0], parts[k], 10)
		for range 19 - len(b) {
			dst = append(dst, '0')
		}
		dst = append(dst, b...)
	}
	return dst
}

// formatFixedExact is formatFixed of a non-negative number from all its
// digits, which is where a tie is broken upward.
func formatFixedExact(n float64, digits int) string {
	d, e := exactDecimal(n)
	if n == 0 {
		d, e = "0", 0
	}
	// e is the exponent of the first digit, so e+1+digits of them are kept.
	keep := e + 1 + digits
	if keep <= 0 {
		// Everything rounds away unless the first dropped digit carries, which
		// leaves one unit in the last place.
		if keep == 0 && d[0] >= '5' {
			return withPoint(strings.Repeat("0", digits)+"1", digits)
		}
		return withPoint(strings.Repeat("0", digits+1), digits)
	}
	rounded, carried := roundSignificant(d, keep)
	if carried {
		e++
	}
	// Pad out to e+1 integer digits and then the fractional ones.
	intDigits := e + 1
	if intDigits < 1 {
		rounded = strings.Repeat("0", 1-intDigits) + rounded
		intDigits = 1
	}
	for len(rounded) < intDigits+digits {
		rounded += "0"
	}
	return withPoint(rounded[:intDigits+digits], digits)
}

// withPoint puts the decimal point digits places from the right.
func withPoint(s string, digits int) string {
	if digits == 0 {
		return s
	}
	return s[:len(s)-digits] + "." + s[len(s)-digits:]
}

// splitArray makes split's array of the pieces collected in the runtime's
// buffer, and gives the buffer back for the next split -- unless it grew
// large, which would keep that much memory for as long as the runtime.
func (r *Runtime) splitArray(out []Value) *Object {
	a := r.newArrayFrom(out)
	clear(out)
	if cap(out) <= 1024 {
		r.splitBuf = out[:0]
	} else {
		r.splitBuf = nil
	}
	return a
}

// clampedPosition narrows a position argument into a string, which is what
// makes "word".includes("w", 5) false rather than a search from somewhere
// outside the string.
func (r *Runtime) clampedPosition(v Value, length int) (int, error) {
	n, err := r.toInteger(v)
	if err != nil {
		return 0, err
	}
	return clampFloatIndex(n, length), nil
}

// isRegExp implements the IsRegExp abstract operation.
//
// It asks for Symbol.match rather than checking the class, so that an object
// can present itself as a pattern -- or a real RegExp can disclaim being one.
func (r *Runtime) isRegExp(v Value) (bool, error) {
	if !v.IsObject() {
		return false, nil
	}
	m, err := r.getValueProp(v, r.atoms.internSymbol(r.wellKnown.match))
	if err != nil {
		return false, err
	}
	if !m.IsUndefined() {
		return m.Truthy(), nil
	}
	return v.Object().class == ClassRegExp, nil
}

// stringReceiver is a String method's receiver as a string: a primitive, or
// what any other value converts to -- a String wrapper too, whose own
// Symbol.toPrimitive, toString or valueOf may answer for it (ToString). A named function, not a
// closure of initStringBuiltins, as stringRepeat: the closures are laid out
// after every function, where nothing the layout lock pins holds them, and
// a closure added anywhere before them moves them (docs/optimizing.md,
// "The layout lock").
func stringReceiver(rt *Runtime, this Value) (*String, error) {
	switch {
	case this.IsString():
		return this.String(), nil
	case this.IsNullish():
		return nil, rt.throwTypeError("String.prototype method called on %s", this.Kind())
	}
	return rt.toString(this)
}

// stringRepeat is String.prototype.repeat, which native code calls as a
// leaf (elemStrRepeat): named, at the end of the file, before the typed
// arrays' position (TA), so that the lock holds it and it moves nothing.
func stringRepeat(rt *Runtime, this Value, args []Value) (Value, error) {
	s := this.String()
	var n float64
	v := arg(args, 0)
	// All non-number tags are NaNs. A numeric NaN also takes
	// the coercing path, where ToInteger maps it to zero.
	if s != nil && !math.IsNaN(v.num) {
		n = math.Trunc(v.num)
	} else {
		var err error
		s, n, err = repeatOperands[struct{}](rt, this, args)
		if err != nil {
			return Undefined, err
		}
	}
	if n < 0 || math.IsInf(n, 0) {
		return Undefined, rt.throwRangeError("invalid repeat count")
	}
	length := float64(s.Len()) * n
	if length == 0 {
		return Str(emptyString), nil
	}
	// Guard against a count that would exhaust memory before building it.
	if length > maxStringLength {
		return Undefined, rt.throwStringLength()
	}
	count := int(n)
	if rt.meter != nil {
		if err := rt.reserveMemory(stringBytes(s) * count); err != nil {
			return Undefined, err
		}
	}
	if n == 1 {
		return Str(s), nil
	}
	return Str(repeatMemoized[struct{}](rt, s, count)), nil
}

// repeatOperands is repeat's receiver as a string and its count as an
// integer, coerced in that order, either of which may run script.
func repeatOperands[_ any](r *Runtime, this Value, args []Value) (*String, float64, error) {
	s, err := stringReceiver(r, this)
	if err != nil {
		return nil, 0, err
	}
	n, err := r.toInteger(arg(args, 0))
	return s, n, err
}

// repeatFlatString writes n complete copies of s from its flat text g.
func repeatFlatString(s *String, g string, n int) *String {
	if n == 1 {
		return s
	}
	size := len(g) * n
	joins := s.endsHigh && s.startsLow
	if joins {
		size -= 2 * (n - 1) // Two three-byte halves become one four-byte rune.
	}
	out, b := newFlatBytes(size)
	fillFlatRepeat(b, g, joins)
	out.setBytes(b)
	out.length, out.ascii = s.length*n, s.ascii
	out.endsHigh, out.startsLow = s.endsHigh, s.startsLow
	return out
}

// padRepeated writes n whole copies of a non-ASCII filler and the first
// tail code units of one more, before or after the flat receiver. The tail
// joins the last copy wherever two whole copies join. Its other end may
// split a pair.
func padRepeated(s, pad *String, n, tail int, start bool) *String {
	g := pad.Go()
	full := len(g) * n
	joins := pad.endsHigh && pad.startsLow
	if joins {
		full -= 2 * (n - 1)
	}
	size := full + len(s.s)
	to, whole := 0, true
	if tail != 0 {
		_, to, _, whole = pad.sharedSubstring(0, tail)
		size += to
		if joins {
			size -= 2
		}
		if !whole {
			size-- // three bytes for the high half in place of four
			to -= 4
		}
	}
	out, b := newFlatBytes(size)
	body := b
	if !start {
		body = b[copy(b, s.s):]
	}
	fillFlatRepeat(body[:full], g, joins)
	body = body[:full]
	if tail != 0 {
		body = wtf8.AppendJoin(body, g[:to])
		if !whole {
			c, _ := wtf8.DecodeRune(g[to:])
			hi, _ := utf16.EncodeRune(c)
			body = wtf8.AppendRune(body, hi)
		}
	}
	if start {
		copy(b[len(body):], s.s)
	}
	out.setBytes(b)
	out.length = s.length + pad.length*n + tail
	out.endsHigh, out.startsLow = wtf8.UnpairedEnds(out.s)
	return out
}

// fillFlatRepeat writes at least two copies of g, joining surrogate
// halves between copies where the last and first units form a pair.
func fillFlatRepeat(b []byte, g string, joins bool) {
	if joins {
		end := len(g) - 3
		// Keep the first low half and the last high half. Each interior
		// boundary has the same pair followed by the same middle bytes.
		at := copy(b, g[:end])
		interior := b[at : len(b)-3]
		hi, _ := wtf8.DecodeSurrogateAt(g, end)
		lo, _ := wtf8.DecodeSurrogateAt(g, 0)
		written := utf8.EncodeRune(interior, utf16.DecodeRune(hi, lo))
		written += copy(interior[written:], g[3:end])
		for written < len(interior) {
			written += copy(interior[written:], interior[:written])
		}
		copy(b[len(b)-3:], g[end:])
	} else {
		fillRepeat(b, g)
	}
}

// stringFromCharCode is String.fromCharCode. It and the other String
// methods a regular expression's work calls -- substring, split, match --
// are named functions, not closures of initStringBuiltins, as stringRepeat
// is: the closures are laid out after every function, where the layout
// lock holds none of them, and one grown anywhere before them moves them
// (docs/optimizing.md, "The closure block").
func stringFromCharCode(rt *Runtime, this Value, args []Value) (Value, error) {
	// Each argument becomes one UTF-16 code unit, so this is the usual way
	// a script produces a lone surrogate. The text is written as the
	// units come, on the stack while it is short.
	var buf [64]byte
	b := buf[:0]
	if len(args) > len(buf) {
		b = make([]byte, 0, len(args))
	}
	ascii := true
	for _, a := range args {
		n, err := rt.toUint32(a)
		if err != nil {
			return Undefined, err
		}
		b = appendUnit(b, uint16(n))
		ascii = ascii && uint16(n) < 0x80
	}
	return Str(rt.unitsText(b, len(args), ascii)), nil
}

// stringSubstring is String.prototype.substring, named as
// stringFromCharCode is.
func stringSubstring(rt *Runtime, this Value, args []Value) (Value, error) {
	s, err := stringReceiver(rt, this)
	if err != nil {
		return Undefined, err
	}
	n := s.Len()
	start, err := rt.clampIndex(arg(args, 0), n, 0)
	if err != nil {
		return Undefined, err
	}
	end, err := rt.clampIndex(arg(args, 1), n, n)
	if err != nil {
		return Undefined, err
	}
	// substring swaps its arguments when they are out of order, unlike
	// slice, which returns empty.
	if start > end {
		start, end = end, start
	}
	// One character, as a tokenizer takes them, is the runtime's string
	// of it (unitString), as s[i] is: Json's had made a string for each.
	if end-start == 1 {
		return Str(rt.unitString(s, start)), nil
	}
	return Str(rt.kept(s, s.Substring(start, end))), nil
}

// stringSplit is String.prototype.split, named as stringFromCharCode is.
func stringSplit(rt *Runtime, this Value, args []Value) (Value, error) {
	if this.IsNullish() {
		return Undefined, rt.throwTypeError(
			"String.prototype.split called on %s", this.Kind())
	}
	// An object separator is asked for its symbol method first, so anything
	// can act as one. A primitive is not asked: it would find one on its
	// own prototype, which is not a separator the caller supplied.
	if sep := arg(args, 0); sep.IsObject() {
		m, err := rt.getValueProp(sep, rt.atoms.internSymbol(rt.wellKnown.split))
		if err != nil {
			return Undefined, err
		}
		if !m.IsNullish() {
			if !isCallable(m) {
				return Undefined, rt.throwTypeError(
					"the separator's split method is not callable")
			}
			return rt.call2(m, sep, this, arg(args, 1))
		}
	}
	s, err := stringReceiver(rt, this)
	if err != nil {
		return Undefined, err
	}
	// The limit is settled before the separator is looked at, so a limit of
	// zero produces an empty array whatever the separator is -- including
	// none at all, which otherwise yields the whole string.
	limit := math.MaxInt32
	if lv := arg(args, 1); !lv.IsUndefined() {
		n, err := rt.toUint32(lv)
		if err != nil {
			return Undefined, err
		}
		// No string splits into more pieces than an int32 counts, and
		// an int may be no wider.
		limit = int(min(n, math.MaxInt32))
	}
	// The separator is converted before the limit is looked at, so a
	// toString that throws is heard even for a limit of zero. Undefined is
	// the exception in both directions: converting it has no effect, and
	// with a limit above zero it yields the whole string rather than
	// splitting on "undefined".
	sepVal := arg(args, 0)
	var sep *String
	if !sepVal.IsUndefined() {
		sep, err = rt.toString(sepVal)
		if err != nil {
			return Undefined, err
		}
	}
	if limit == 0 {
		return Obj(rt.newArrayFrom(nil)), nil
	}
	if sepVal.IsUndefined() {
		return Obj(rt.newArrayFrom([]Value{Str(s)})), nil
	}
	// The pieces are collected in the runtime's buffer and copied into
	// the array once there are all of them: nothing in the walk can run
	// a script, which might split as well.
	out := rt.splitBuf[:0]
	if sep.Len() == 0 {
		// An empty separator splits into individual code units.
		for i := 0; i < s.Len() && len(out) < limit; i++ {
			out = append(out, Str(rt.unitString(s, i)))
		}
		return Obj(rt.splitArray(out)), nil
	}
	// The search is over code units rather than bytes: a separator that is
	// half of a surrogate pair matches inside the pair, which shares no
	// bytes with the half on its own.
	for pos := 0; ; {
		if len(out) >= limit {
			break
		}
		i := s.IndexOf(sep, pos)
		if i < 0 {
			out = append(out, Str(rt.kept(s, s.Substring(pos, s.Len()))))
			break
		}
		out = append(out, Str(rt.kept(s, s.Substring(pos, i))))
		pos = i + sep.Len()
	}
	return Obj(rt.splitArray(out)), nil
}

package vm

import (
	"math"
	"math/bits"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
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
				return Str(rt.newString(rt.symbolString(args[0].Symbol()))), nil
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
		o := rt.newObj(rt.proto.str, ClassStringWrapper)
		rt.setStringWrapper(o, s)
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
			n := a.Number()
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

	setElemOp(r, r.objGetOwn(ctor, r.atoms.intern("fromCharCode")).value().Object(), elemStrFromCharCode)
	setElemOp(r, r.objGetOwn(ctor, r.atoms.intern("fromCodePoint")).value().Object(), elemStrFromCodePoint)

	r.defMethod(ctor, "raw", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		strsVal := arg(args, 0)
		rawVal, err := rt.getValueProp(strsVal, atomRaw)
		if err != nil {
			return Undefined, err
		}
		defer rt.closeHeld(rt.openHeld())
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
			sb.WriteString(rt.strFlatView(s))
			if i+1 < raw.n && i+1 < int64(len(args)) {
				sub, err := rt.toString(args[i+1])
				if err != nil {
					return Undefined, err
				}
				sb.WriteString(rt.strFlatView(sub))
			}
			if err := sb.check(); err != nil {
				return Undefined, err
			}
		}
		return sb.built()
	})

	// The receiver of a String method may be a primitive or a wrapper.
	thisStr := stringReceiver

	// Unlike the rest, these two are not generic: they hand back the string a
	// receiver already is or holds, and there is nothing to hand back for a
	// receiver that is neither.
	thisStringValue := func(rt *Runtime, this Value) (String, error) {
		switch {
		case this.IsString():
			return this.String(), nil
		case this.IsObject() && rt.objClass(this.Object()) == ClassStringWrapper:
			if s, ok := rt.stringWrapperOf(this.Object()); ok {
				return s, nil
			}
		}
		return 0, rt.throwTypeError("not a string")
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
		if i < 0 || i >= float64(rt.strLen(s)) {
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
		if i >= 0 && i < float64(rt.strLen(s)) {
			c = rt.strCharCodeAt(s, int(i))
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
		if i < 0 || i >= float64(rt.strLen(s)) {
			return Undefined, nil
		}
		return Int(int(rt.strCodePointAt(s, int(i)))), nil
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
			i += float64(rt.strLen(s))
		}
		if i < 0 || i >= float64(rt.strLen(s)) {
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
		from, err := rt.clampedPosition(arg(args, 1), rt.strLen(s))
		if err != nil {
			return Undefined, err
		}
		return Int(rt.strIndexOf(s, needle, from)), nil
	})

	r.defMethod(p, "lastIndexOf", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, needle, err := rt.strAndSearch(thisStr, this, args)
		if err != nil {
			return Undefined, err
		}
		// The starting point is converted after the search string, and NaN --
		// which is what undefined becomes -- means the end of the string
		// rather than the beginning.
		end := rt.strLen(s)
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
		return Int(rt.strLastIndexOf(s, needle, end)), nil
	})

	r.defMethod(p, "includes", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, needle, err := rt.strAndPattern(thisStr, this, args, "includes")
		if err != nil {
			return Undefined, err
		}
		from, err := rt.clampedPosition(arg(args, 1), rt.strLen(s))
		if err != nil {
			return Undefined, err
		}
		return Bool(rt.strIndexOf(s, needle, from) >= 0), nil
	})

	r.defMethod(p, "startsWith", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, needle, err := rt.strAndPattern(thisStr, this, args, "startsWith")
		if err != nil {
			return Undefined, err
		}
		from, err := rt.clampedPosition(arg(args, 1), rt.strLen(s))
		if err != nil {
			return Undefined, err
		}
		if from+rt.strLen(needle) > rt.strLen(s) {
			return False, nil
		}
		return Bool(rt.strHasAt(s, needle, from)), nil
	})

	r.defMethod(p, "endsWith", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, needle, err := rt.strAndPattern(thisStr, this, args, "endsWith")
		if err != nil {
			return Undefined, err
		}
		// The position names where the match must end rather than begin, and
		// undefined means the end of the string rather than zero.
		end := rt.strLen(s)
		if ev := arg(args, 1); !ev.IsUndefined() {
			var err error
			if end, err = rt.clampedPosition(ev, rt.strLen(s)); err != nil {
				return Undefined, err
			}
		}
		start := end - rt.strLen(needle)
		if start < 0 {
			return False, nil
		}
		return Bool(rt.strHasAt(s, needle, start)), nil
	})

	r.defMethod(p, "slice", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		n := rt.strLen(s)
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
		return Str(rt.kept(s, rt.strSubstring(s, start, end))), nil
	})

	r.defMethod(p, "substring", 2, stringSubstring)

	r.defMethod(p, "toUpperCase", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		if rt.strASCII(s) {
			return Str(rt.asciiCaseMemo(s, true)), nil
		}
		return Str(rt.newString(caseConvert(rt.strFlatView(s), true))), nil
	})
	r.defMethod(p, "toLowerCase", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		if rt.strASCII(s) {
			return Str(rt.asciiCaseMemo(s, false)), nil
		}
		return Str(rt.newString(caseConvert(rt.strFlatView(s), false))), nil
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
		if len(args) >= 8 && rt.meter == nil && rt.strASCII(s) {
			if out := rt.joinASCII(rt.strFlatView(s), args, ""); out != 0 {
				return Str(out), nil
			}
		}
		for _, a := range args {
			if !a.IsString() && !a.IsNumber() {
				return rt.concatConverted(s, args)
			}
		}
		return rt.concatStrings(s, args)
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
		return Bool(rt.strASCII(s) || wtf8.WellFormed(rt.strFlatView(s))), nil
	})
	r.defMethod(p, "toWellFormed", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		s, err := thisStr(rt, this)
		if err != nil {
			return Undefined, err
		}
		// A string that has no lone surrogate is its own answer, not one
		// made of the same text and scanned again.
		if rt.strASCII(s) || wtf8.WellFormed(rt.strFlatView(s)) {
			return Str(s), nil
		}
		return Str(rt.newString(wtf8.ToWellFormed(rt.strFlatView(s)))), nil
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
		setElemOp(r, r.objGetOwn(p, r.atoms.intern(name)).value().Object(), op)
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
func (r *Runtime) unitsText(b []byte, units int, ascii bool) String {
	switch {
	case units == 0:
		return emptyString
	case units == 1 && ascii:
		return r.asciiCharString(b[0])
	case units == 1 && len(b) == 2 && b[0] < 0xC4:
		return r.latin1CharString(b[0]<<6 | b[1]&0x3F)
	}
	if ascii {
		return r.asciiString(b)
	}
	out, room := r.newFlatUTF8(len(b), units, 0)
	copy(room, b)
	r.heap.FinishFlatUTF8(heap.Ref(out), uint32(units), textEnds(r.strFlatView(out)))
	return out
}

// thisStrFunc is the receiver-unwrapping helper shared by the String methods.
type thisStrFunc func(*Runtime, Value) (String, error)

// strAndSearch resolves the receiver and the first argument as strings, which
// the search methods all need.
func (r *Runtime) strAndSearch(thisStr thisStrFunc, this Value, args []Value) (String, String, error) {
	s, err := thisStr(r, this)
	if err != nil {
		return 0, 0, err
	}
	needle, err := r.toString(arg(args, 0))
	if err != nil {
		return 0, 0, err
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
	name string) (String, String, error) {
	s, err := thisStr(r, this)
	if err != nil {
		return 0, 0, err
	}
	isRe, err := r.isRegExp(arg(args, 0))
	if err != nil {
		return 0, 0, err
	}
	if isRe {
		return 0, 0, r.throwTypeError(
			"String.prototype.%s takes a string, not a regular expression", name)
	}
	needle, err := r.toString(arg(args, 0))
	if err != nil {
		return 0, 0, err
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
	if n := arg(args, 0); this.IsString() && n.IsNumber() {
		// Nothing here runs script, so that nothing collects.
		switch pad := arg(args, 1); {
		case pad.IsString():
			return r.padTo(this.String(), pad.String(), jsnum.ToInteger(n.Number()), atStart)
		case pad.IsUndefined():
			return r.padTo(this.String(), r.asciiCharString(' '), jsnum.ToInteger(n.Number()), atStart)
		}
	}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	s, err := thisStr(r, this)
	if err != nil {
		return Undefined, err
	}
	r.heap.PinValue(Str(s).HeapValue())
	target, err := r.toInteger(arg(args, 0))
	if err != nil {
		return Undefined, err
	}
	if target <= float64(r.strLen(s)) {
		return Str(s), nil
	}
	var pad String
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
	r.heap.PinValue(Str(pad).HeapValue())
	return r.padTo(s, pad, target, atStart)
}

// padTo is s padded with pad at its start or its end to target units, s itself
// where it has them.
func (r *Runtime) padTo(s, pad String, target float64, atStart bool) (Value, error) {
	var sLen, sBytes uint32
	var sFlags uint16
	if s != 0 {
		sLen, sBytes, sFlags = r.refs.StringMeta(heap.Ref(s))
	}
	var pLen uint32
	var pFlags uint16
	if pad != 0 {
		pLen, _, pFlags = r.refs.StringMeta(heap.Ref(pad))
	}
	if target <= float64(sLen) || pLen == 0 {
		return Str(s), nil
	}
	// Past a string's length only now, as StringPad has it: the filler
	// converted first, and none of it the string itself.
	if target > maxStringLength {
		return Undefined, r.throwStringLength()
	}
	need := int(target) - int(sLen)
	if err := r.reserveInHeap(need * 3); err != nil {
		return Undefined, err
	}
	if pFlags&heap.StrFlagASCII != 0 {
		return Str(r.padASCII(s, r.strFlatView(pad), need, atStart)), nil
	}
	return Str(r.padWide(s, pad, int(sLen), int(sBytes), sFlags, int(pLen), pFlags, need, atStart)), nil
}

func (r *Runtime) padWide(s, pad String, sLen, sBytes int, sFlags uint16, pLen int, pFlags uint16, need int, atStart bool) String {
	var filler String
	if need <= pLen {
		if need < pLen && need+sLen < ropeThreshold/3 && sFlags&(heap.StrFlagStartsLow|heap.StrFlagEndsHigh) == 0 {
			return r.padPrefix(s, pad, sLen, pLen, sFlags, need, atStart)
		}
		filler = r.kept(pad, r.strSubstring(pad, 0, need))
	} else {
		n, tail := need/pLen, need%pLen
		if n > 1 && tail < ropeThreshold && sBytes < ropeThreshold &&
			!(atStart && sFlags&heap.StrFlagStartsLow != 0 || !atStart && sFlags&heap.StrFlagEndsHigh != 0) {
			return r.padRepeated(s, pad, sLen, pLen, pFlags, n, tail, atStart)
		}
		sc := r.heap.OpenHandleScope()
		defer r.heap.CloseHandleScope(sc)
		filler = r.repeatFlatString(pad, r.strFlatView(pad), n)
		r.heap.PinValue(Str(filler).HeapValue())
		if tail != 0 {
			filler = r.strConcat(filler, r.kept(pad, r.strSubstring(pad, 0, tail)))
			r.heap.PinValue(Str(filler).HeapValue())
		}
	}
	if atStart {
		return r.strConcat(filler, s)
	}
	return r.strConcat(s, filler)
}

func (r *Runtime) padASCII(s String, f string, need int, atStart bool) String {
	if n := r.strByteLen(s) + need; n < ropeThreshold {
		g := r.strFlatView(s)
		if r.strASCII(s) {
			out, b := r.newFlatASCII(n)
			if atStart {
				fillRepeat(b[:need], f)
				copy(b[need:], g)
			} else {
				copy(b, g)
				fillRepeat(b[len(g):], f)
			}
			return out
		}
		var flags uint16
		if atStart && r.strEndsHigh(s) {
			flags |= heap.StrFlagEndsHigh
		}
		if !atStart && r.strStartsLow(s) {
			flags |= heap.StrFlagStartsLow
		}
		out, b := r.newFlatUTF8(n, r.strLen(s)+need, flags)
		if atStart {
			fillRepeat(b[:need], f)
			copy(b[need:], g)
		} else {
			copy(b, g)
			fillRepeat(b[len(g):], f)
		}
		return out
	}
	filler, b := r.newFlatASCII(need)
	fillRepeat(b, f)
	if atStart {
		return r.strConcat(filler, s)
	}
	return r.strConcat(s, filler)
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
		if fl, ok := r.replaceDirect(pat); ok && (!all || r.propsIntact(r.proto.regexp, r.regexpSymMatchProps)) {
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
				if !strings.Contains(r.strFlatView(fs), "g") {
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
			if !r.isCallable(m) {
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
	if !r.isCallable(replVal) {
		rs, err := r.toString(replVal)
		if err != nil {
			return Undefined, err
		}
		replText = r.strFlatView(rs)
		replVal = Undefined
	}

	// Everything here counts in code units rather than bytes: the position a
	// replacement function is given, and the text `$\'` and "$`" stand for,
	// are indices into the string as a script sees it.
	patLen := r.strLen(pattern)
	// One list for the replacement function's arguments, refilled per match.
	var argv [3]Value
	if patLen == 0 && !all {
		// An empty pattern matches at the start.
		repl, err := r.replacementFor(replVal, replText, pattern, 0, s, &argv)
		if err != nil {
			return Undefined, err
		}
		out, err := r.concat(r.newString(r.ownText(repl)), s)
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
		i := r.strIndexOf(s, pattern, pos)
		if i < 0 {
			break
		}
		sb.WriteString(r.strFlatView(r.strSubstring(s, pos, i)))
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
			if pos >= r.strLen(s) {
				break
			}
			sb.WriteString(r.strFlatView(r.strSubstring(s, pos, pos+1)))
			pos++
		}
		if err := r.tick(); err != nil {
			return Undefined, err
		}
	}
	sb.WriteString(r.strFlatView(r.strSubstring(s, pos, r.strLen(s))))
	return sb.built()
}

// replacementFor produces the text a single match is replaced with, calling the
// replacement function when one was supplied.
func (r *Runtime) replacementFor(replVal Value, replText string, matched String,
	offset int, whole String, argv *[3]Value) (string, error) {
	if r.isCallable(replVal) {
		argv[0], argv[1], argv[2] = Str(matched), Int(offset), Str(whole)
		res, err := r.callDirect(replVal, Undefined, argv[:])
		if err != nil {
			return "", err
		}
		s, err := r.toString(res)
		if err != nil {
			return "", err
		}
		return r.strGo(s), nil
	}
	if !strings.ContainsRune(replText, '$') {
		return replText, nil
	}
	// The replacement may name the match and the text around it, the same way
	// it may for a regular expression -- there are simply no capture groups.
	var j subject
	j.read(r, whole)
	return r.getSubstitution(matched, &j, offset, nil, Undefined, replText)
}

// newStringIterator iterates a string by code point.
func (r *Runtime) newStringIterator(s String) (Value, error) {
	sc := r.heap.OpenHandleScope()
	if s != 0 {
		r.heap.PinRef(heap.Ref(s))
	}
	d := &stringIterData{s: s}
	iter := r.newObjWith(r.proto.stringIter, ClassIterator, objExtensible, d, unsafe.Sizeof(*d))
	r.heap.CloseHandleScope(sc)
	return Obj(iter), nil
}

// stringIterData is where a string iterator is in its string.
type stringIterData struct {
	s String
	i int
}

// initStringIteratorProto fills in %StringIteratorPrototype%, whose next method
// every string iterator shares.
func (r *Runtime) initStringIteratorProto() {
	p := r.proto.stringIter
	r.defMethod(p, "next", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		var d *stringIterData
		if this.IsObject() {
			d, _ = rt.objData(this.Object()).(*stringIterData)
		}
		if d == nil {
			return Undefined, rt.throwTypeError(
				"String Iterator.prototype.next called on an incompatible receiver")
		}
		if d.i >= rt.strLen(d.s) {
			return Obj(rt.iterResult(Undefined, true)), nil
		}
		// A surrogate pair is one code point and advances by two units.
		width := 1
		if cp := rt.strCodePointAt(d.s, d.i); cp > 0xFFFF {
			width = 2
		}
		v := rt.kept(d.s, rt.strSubstring(d.s, d.i, d.i+width))
		d.i += width
		return Obj(rt.iterResult(Str(v), false)), nil
	})
	r.objSetOwnRaw(p, r.atoms.internSymbol(r.wellKnown.toStringTag), Str(r.newString("String Iterator")), propConfigurable)
}

func asciiTrimSpace(c byte) bool {
	return c == ' ' || c-'\t' <= '\r'-'\t'
}

// trimString is s without the whitespace at its start, where left, and at
// its end, where right: s itself where there is none, and otherwise the
// bytes between, which are s's, in one allocation.
func (r *Runtime) trimString(s String, left, right bool) String {
	g := r.strFlatView(s)
	t := g
	from := 0
	if r.strASCII(s) {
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
	case r.strASCII(s):
		return r.asciiString(textBytes(t))
	}
	length := r.strLen(s)
	if from != 0 {
		length -= wtf8.Count(g[:from])
	}
	if end := from + len(t); end != len(g) {
		length -= wtf8.Count(g[end:])
	}
	if len(t) == length {
		return r.asciiString(textBytes(t))
	}
	eh, st := wtf8.UnpairedEnds(t)
	var flags uint16
	if eh {
		flags |= heap.StrFlagEndsHigh
	}
	if st {
		flags |= heap.StrFlagStartsLow
	}
	out, room := r.newFlatUTF8(len(t), length, flags)
	copy(room, t)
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
func (r *Runtime) splitArray(out []Value) (Value, error) {
	a, err := r.arrayOf(out)
	clear(out)
	if cap(out) <= 1024 {
		r.splitBuf = out[:0]
	} else {
		r.splitBuf = nil
	}
	return a, err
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
		return r.Truthy(m), nil
	}
	return r.objClass(v.Object()) == ClassRegExp, nil
}

// stringReceiver is a String method's receiver as a string: a primitive, or
// what any other value converts to -- a String wrapper too, whose own
// Symbol.toPrimitive, toString or valueOf may answer for it (ToString). A named function, not a
// closure of initStringBuiltins, as stringRepeat: the closures are laid out
// after every function, where nothing the layout lock pins holds them, and
// a closure added anywhere before them moves them (docs/optimizing.md,
// "The layout lock").
func stringReceiver(rt *Runtime, this Value) (String, error) {
	switch {
	case this.IsString():
		return this.String(), nil
	case this.IsNullish():
		return 0, rt.throwTypeError("String.prototype method called on %s", this.Kind())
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
	if s != 0 && v.IsNumber() && !v.IsNaN() {
		n = math.Trunc(v.Number())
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
	length := float64(rt.strLen(s)) * n
	if length == 0 {
		return Str(emptyString), nil
	}
	// Guard against a count that would exhaust memory before building it.
	if length > maxStringLength {
		return Undefined, rt.throwStringLength()
	}
	count := int(n)
	if rt.meter != nil {
		if err := reserveRepeat[struct{}](rt, s, count); err != nil {
			return Undefined, err
		}
	}
	if n == 1 {
		return Str(s), nil
	}
	return Str(repeatMemoized[struct{}](rt, s, count)), nil
}

// reserveRepeat makes room under the memory limit for s count times over,
// which a collection may be made for.
func reserveRepeat[_ any](r *Runtime, s String, count int) error {
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(Str(s).HeapValue())
	err := r.reserveInHeap(r.stringBytes(s) * count)
	r.heap.CloseHandleScope(sc)
	return err
}

// repeatOperands is repeat's receiver as a string and its count as an
// integer, coerced in that order, either of which may run script.
func repeatOperands[_ any](r *Runtime, this Value, args []Value) (String, float64, error) {
	s, err := stringReceiver(r, this)
	if err != nil {
		return 0, 0, err
	}
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(Str(s).HeapValue())
	n, err := r.toInteger(arg(args, 0))
	r.heap.CloseHandleScope(sc)
	return s, n, err
}

func (r *Runtime) repeatFlatString(s String, g string, n int) String {
	if n == 1 {
		return s
	}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.heap.PinValue(Str(s).HeapValue())
	sl, _, sf := r.heap.StringMeta(heap.Ref(s))
	size := len(g) * n
	joins := sf&heap.StrFlagEndsHigh != 0 && sf&heap.StrFlagStartsLow != 0
	if joins {
		size -= 2 * (n - 1)
	}
	if sf&heap.StrFlagASCII != 0 {
		out, b := r.newFlatASCII(size)
		fillFlatRepeat(b, g, false)
		return out
	}
	out, b := r.newFlatUTF8(size, int(sl)*n, sf&(heap.StrFlagEndsHigh|heap.StrFlagStartsLow))
	fillFlatRepeat(b, g, joins)
	return out
}

func (r *Runtime) padRepeated(s, pad String, sLen, pLen int, pFlags uint16, n, tail int, start bool) String {
	g := r.strFlatView(pad)
	sv := r.strFlatView(s)
	full := len(g) * n
	joins := pFlags&heap.StrFlagEndsHigh != 0 && pFlags&heap.StrFlagStartsLow != 0
	if joins {
		full -= 2 * (n - 1)
	}
	size := full + len(sv)
	to, whole := 0, true
	if tail != 0 {
		_, to, _, whole = r.sharedSubstring(pad, 0, tail)
		size += to
		if joins {
			size -= 2
		}
		if !whole {
			size--
			to -= 4
		}
	}
	outLen := sLen + pLen*n + tail
	out, b := r.newFlatUTF8(size, outLen, 0)
	body := b
	if !start {
		body = b[copy(b, sv):]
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
		copy(b[len(body):], sv)
	}
	r.heap.FinishFlatUTF8(heap.Ref(out), uint32(outLen), textEnds(unsafe.String(unsafe.SliceData(b), len(b))))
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
	n := rt.strLen(s)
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
	return Str(rt.kept(s, rt.strSubstring(s, start, end))), nil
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
			if !rt.isCallable(m) {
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
	var sep String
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
	// a script, which might split as well. Pin s, sep, and every piece in
	// a HandleScope so a minor GC during substring allocation cannot sweep
	// earlier pieces in out.
	sc := rt.heap.OpenHandleScope()
	defer rt.heap.CloseHandleScope(sc)
	rt.heap.PinValue(Str(s).HeapValue())
	rt.heap.PinValue(Str(sep).HeapValue())
	out := rt.splitBuf[:0]
	if rt.strLen(sep) == 0 {
		// An empty separator splits into individual code units.
		for i := 0; i < rt.strLen(s) && len(out) < limit; i++ {
			v := Str(rt.unitString(s, i))
			rt.heap.PinValue(v.HeapValue())
			out = append(out, v)
		}
		return rt.splitArray(out)
	}
	// The search is over code units rather than bytes: a separator that is
	// half of a surrogate pair matches inside the pair, which shares no
	// bytes with the half on its own.
	for pos := 0; ; {
		if len(out) >= limit {
			break
		}
		i := rt.strIndexOf(s, sep, pos)
		if i < 0 {
			v := Str(rt.kept(s, rt.strSubstring(s, pos, rt.strLen(s))))
			rt.heap.PinValue(v.HeapValue())
			out = append(out, v)
			break
		}
		v := Str(rt.kept(s, rt.strSubstring(s, pos, i)))
		rt.heap.PinValue(v.HeapValue())
		out = append(out, v)
		pos = i + rt.strLen(sep)
	}
	return rt.splitArray(out)
}

// concatWalk is what concat has found of its parts, up to one of them.
type concatWalk struct {
	n, size         int  // size past ropeThreshold is not added up
	pairs, endsHigh bool // a surrogate pair has its halves in two parts; the last part ends with a high one
}

// concatStrings is s with args after it, which are strings and numbers. Nothing is held:
// no call from here on collects, that which makes a number's string among them.
func (r *Runtime) concatStrings(s String, args []Value) (Value, error) {
	var buf [8]String
	parts := buf[:0]
	if len(args) >= len(buf) {
		parts = make([]String, 0, len(args)+1)
	}
	parts = append(parts, s)
	w := concatWalk{n: r.strLen(s), size: r.strByteLen(s), endsHigh: r.strEndsHigh(s)}
	for _, a := range args {
		var o String
		if a.IsString() {
			o = a.String()
		} else {
			o = r.numberString(a.Number())
		}
		if !r.concatNext(&w, o) {
			return Undefined, r.throwStringLength()
		}
		parts = append(parts, o)
	}
	return r.concatJoin(parts, w)
}

// concatConverted is s with what args are converted to after it. An argument past the one
// that makes the string too long is converted by nobody.
func (r *Runtime) concatConverted(s String, args []Value) (Value, error) {
	defer r.closeHeld(r.openHeld())
	r.heap.PinRef(heap.Ref(s))
	var buf [8]String
	parts := buf[:0] // gcroot: each is an argument, or pinned as it is made
	if len(args) >= len(buf) {
		parts = make([]String, 0, len(args)+1)
	}
	parts = append(parts, s)
	w := concatWalk{n: r.strLen(s), size: r.strByteLen(s), endsHigh: r.strEndsHigh(s)}
	for _, a := range args {
		o, err := r.toString(a)
		if err != nil {
			return Undefined, err
		}
		if !a.IsString() {
			r.heap.PinRef(heap.Ref(o))
		}
		if !r.concatNext(&w, o) {
			return Undefined, r.throwStringLength()
		}
		parts = append(parts, o)
	}
	return r.concatJoin(parts, w)
}

// concatNext goes on over o, and reports false where the string is too long with it.
func (r *Runtime) concatNext(w *concatWalk, o String) bool {
	n := r.strLen(o)
	if w.n += n; w.n > maxStringLength {
		return false
	}
	if w.size < ropeThreshold {
		w.size += r.strByteLen(o)
	}
	if n != 0 {
		w.pairs = w.pairs || w.endsHigh && r.strStartsLow(o)
		w.endsHigh = r.strEndsHigh(o)
	}
	return true
}

// concatJoin is the string of parts, over which found has gone.
func (r *Runtime) concatJoin(parts []String, found concatWalk) (Value, error) {
	if found.n == 0 {
		return Str(emptyString), nil
	}
	if found.size >= ropeThreshold || found.pairs {
		out := parts[0]
		for _, o := range parts[1:] {
			var err error
			if out, err = r.concat(out, o); err != nil {
				return Undefined, err
			}
		}
		return Str(out), nil
	}
	var tmp [ropeThreshold]byte
	w, ascii := 0, true
	startsLow, outEndsHigh := false, false
	for _, o := range parts {
		if r.strLen(o) == 0 {
			continue
		}
		if w == 0 {
			startsLow = r.strStartsLow(o)
		}
		w += copy(tmp[w:], r.strFlatView(o))
		outEndsHigh = r.strEndsHigh(o)
		ascii = ascii && r.strASCII(o)
	}
	if ascii {
		return Str(r.asciiString(tmp[:w])), nil
	}
	var flags uint16
	if outEndsHigh {
		flags |= heap.StrFlagEndsHigh
	}
	if startsLow {
		flags |= heap.StrFlagStartsLow
	}
	out, b := r.newFlatUTF8(w, found.n, flags)
	copy(b, tmp[:w])
	return Str(out), nil
}

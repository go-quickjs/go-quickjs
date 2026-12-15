package vm

import (
	"errors"
	"strings"

	"github.com/go-quickjs/go-quickjs/internal/regexp"
	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// Replaces and global matches by a RegExp whose methods are the built-ins'
// (replaceDirect), where no script can see the steps between. They skip
// what RegExp.prototype[Symbol.replace] does for a script's sake: the
// flags read again, a result array for each match, and a builder that asks
// before each piece whether the string has grown too long.
//
// By a template without a $ the result is the subject's pieces between the
// matches, each match replaced by the template. Its length is known once
// the matches are, so it is made in one allocation and written with a copy
// for each piece (replacedFlat). A global pattern's matches are collected
// with the matcher borrowed once for them all (execMatchAllASCII), and a
// literal's are looked for in the subject's bytes and counted, a few of
// their offsets kept (replaceLiteral).

// replaceFlat is regExpReplace's replace of s by rx, whose flags are fl,
// with the template tv, called directly (replaceDirect), where s and tv are
// ASCII and tv has no $, without a memory limit: lastIndex, the matches,
// the legacy statics and the errors regExpReplace makes, and its result.
func replaceFlat[_ any](r *Runtime, rx Value, s, tv *String, fl regexp.Flags) (Value, error) {
	o := rx.Object()
	re := o.dataOf().(*regexpData).re
	if fl&regexp.FlagGlobal != 0 {
		if lit := re.LiteralASCII(); lit != "" {
			return replaceLiteral[struct{}](r, rx, s, tv, lit, false, false)
		}
		if s.length > literalSpanLimit/2 {
			if class := re.ClassASCII(); class != nil {
				return replaceClass[struct{}](r, rx, s, tv, class, nil, false, false)
			}
		}
	}
	spans := r.takeSpans()
	var err error
	if fl&regexp.FlagGlobal != 0 {
		if err = r.setLastIndex(o, Int(0)); err == nil {
			spans, err = execMatchAllASCII[struct{}](r, rx, s, spans)
		}
	} else if err = r.tick(); err == nil {
		var caps []int
		if caps, err = r.execMatch(rx, s); err == nil {
			spans = append(spans, caps...)
		}
	}
	v := Undefined
	if err == nil {
		width := 2 * (re.GroupCount() + 1)
		v, err = replacedFlat[struct{}](r, s, tv, spans, width, len(spans)/width)
	}
	r.giveSpans(spans)
	return v, err
}

// replacedFlat is the result of replacing count matches of an ASCII
// subject s, spans of width each, by an ASCII template without a $, tv, as
// regExpReplace makes it: the subject itself where nothing matched, and
// otherwise the pieces between the matches and the template for each. One
// longer than a string may be is a RangeError, as V8's is; n is known
// before anything is written, and the template runs no code, so when the
// error is thrown cannot be seen.
func replacedFlat[_ any](r *Runtime, s, tv *String, spans []int, width, count int) (Value, error) {
	if count == 0 {
		return Str(s), nil
	}
	// In int64: count times tv's length is past an int of 32 bits where
	// either is near a string's longest.
	n64 := int64(s.length) + int64(count)*int64(tv.length)
	for k := 0; k < count; k++ {
		n64 -= int64(spans[k*width+1] - spans[k*width])
	}
	if n64 > maxStringLength {
		return Undefined, r.throwStringLength()
	}
	n := int(n64)
	if n == 0 {
		return Str(emptyString), nil
	}
	src, t := s.Go(), tv.Go()
	if n <= 80 {
		// The String and its bytes in one allocation (newStringBytes).
		out, b := newFlatBytes(n)
		w, next := 0, 0
		for k := 0; k < count; k++ {
			w += copy(b[w:], src[next:spans[k*width]])
			w += copy(b[w:], t)
			next = spans[k*width+1]
		}
		copy(b[w:], src[next:])
		out.setBytes(b)
		out.length, out.ascii = n, true
		return Str(out), nil
	}
	// A builder's room, which, written in full, is not cleared first.
	var b strings.Builder
	b.Grow(n)
	next := 0
	for k := 0; k < count; k++ {
		b.WriteString(src[next:spans[k*width]])
		b.WriteString(t)
		next = spans[k*width+1]
	}
	b.WriteString(src[next:])
	return Str(&String{s: b.String(), length: n, ascii: true}), nil
}

// execMatchAllASCII is execMatchAll for an ASCII subject s: its matches by
// rx, global, collected by regexp's MatchAllASCIIInto, which borrows the
// matcher once for them all and searches for a pattern of nothing but
// characters or of one class where it is, rather than three calls deep for
// each -- in exec's frame, ticking before each match after the first, the
// step budget's error a SyntaxError, and lastIndex and the legacy statics
// written as execMatchAll writes them.
func execMatchAllASCII[_ any](r *Runtime, rx Value, s *String, spans []int) ([]int, error) {
	o := rx.Object()
	d := o.dataOf().(*regexpData)
	re := d.re
	i := len(r.argStack)
	r.argStack = append(r.argStack, Str(s))
	err := r.pushNativeFrame(r.regexpExecFn, rx, r.argStack[i:i+1:i+1], Undefined)
	if err == nil {
		var check func() error
		if r.abort != nil || r.ctx != nil && r.ctx.Done() != nil {
			check = r.checkInterruptNow
		}
		first := len(spans)
		var next int
		if err = r.regexpLoopStop(false); err == nil {
			spans, next, err = regexp.MatchAllASCIIInto[struct{}](re, spans, s.Go(), check, r.tick)
		}
		if errors.Is(err, regexp.ErrComplexity) {
			err = r.throwError(errSyntax, "%s", err.Error())
		}
		if next < 0 {
			// The match that found nothing left lastIndex at 0.
			next = 0
		}
		if serr := r.setLastIndex(o, Int(next)); serr != nil {
			err = serr
		} else if len(spans) > first {
			width := 2 * (re.GroupCount() + 1)
			r.recordLegacyMatch(d.legacy(), s, spans[len(spans)-width:])
		}
		r.frameDepth--
	}
	r.argStack[i] = Undefined
	r.argStack = r.argStack[:i]
	return spans, err
}

// literalSpanLimit is the most capture slots the native matcher keeps
// between calls. A global literal needs two per match. When even the
// tightest packing fits, the leaf can keep using its ordinary loop.
const literalSpanLimit = 16384

// plainReplaceFixed tries a global replace whose matches have fixed
// width and can exhaust the native matcher's room for offsets.
func plainReplaceFixed[_ any](r *Runtime, rx Value, s, tv *String, room *[]int, dead, leaf bool) (Value, bool, error) {
	re := rx.Object().dataOf().(*regexpData).re
	if lit := re.LiteralASCII(); lit != "" && s.length/len(lit) > literalSpanLimit/2 && strings.IndexByte(tv.Go(), '$') < 0 {
		v, err := replaceLiteral[struct{}](r, rx, s, tv, lit, dead, leaf)
		return v, true, err
	}
	if s.ascii && tv.ascii {
		if class := re.ClassASCII(); class != nil && strings.IndexByte(tv.Go(), '$') < 0 {
			v, err := replaceClass[struct{}](r, rx, s, tv, class, room, dead, leaf)
			return v, true, err
		}
	}
	return Undefined, false, nil
}

// matchFixed collects a global match whose offsets could exceed the
// native routine's scratch space. A literal gives the same string every
// time. A single class on ASCII needs only the runtime's character strings.
// Both use replace's scan, with a nil template to request the matches.
func matchFixed[_ any](r *Runtime, rx Value, s *String, leaf bool) (Value, bool, error) {
	re := rx.Object().dataOf().(*regexpData).re
	if lit := re.LiteralASCII(); lit != "" {
		v, err := replaceLiteral[struct{}](r, rx, s, nil, lit, false, leaf)
		return v, true, err
	}
	if s.ascii {
		if class := re.ClassASCII(); class != nil {
			v, err := replaceClass[struct{}](r, rx, s, nil, class, nil, false, leaf)
			return v, true, err
		}
	}
	return Undefined, false, nil
}

// replaceLiteral collects a global ASCII literal for match (tv nil) or
// replaces it by plain text. Its bytes cannot occur inside a multibyte
// character, even on a WTF-8 subject.
// Keep a few matches on the stack so a sparse replace needs only one
// search. Beyond that the count gives the exact output length
// and the last match gives the statics. The leaf has no exec frame and
// has ruled out overflow.
func replaceLiteral[_ any](r *Runtime, rx Value, s, tv *String, lit string, dead, leaf bool) (Value, error) {
	o := rx.Object()
	if err := r.setLastIndex(o, Int(0)); err != nil {
		return Undefined, err
	}
	i := len(r.argStack)
	if !leaf {
		r.argStack = append(r.argStack, Str(s))
		if err := r.pushNativeFrame(r.regexpExecFn, rx, r.argStack[i:i+1:i+1], Undefined); err != nil {
			r.argStack[i] = Undefined
			r.argStack = r.argStack[:i]
			return Undefined, err
		}
	}
	src := s.Go()
	var small [16]int
	last, count := -1, 0
	err := r.regexpLoopStop(false)
	// Each code unit takes at most three bytes. Every ASCII unit in
	// the literal would use two fewer, bounding how many can fit.
	if !s.ascii && 3*s.length-len(src) < 2*len(lit) {
		src = ""
	}
	for pos := 0; err == nil && pos <= len(src)-len(lit); {
		if src[pos] != lit[0] || !literalPrefix(src[pos:], lit) {
			k := strings.Index(src[pos:], lit)
			if k < 0 {
				break
			}
			pos += k
		}
		last = pos
		if count < len(small)/2 {
			small[2*count], small[2*count+1] = last, last+len(lit)
		}
		count++
		pos = last + len(lit)
		err = r.tick()
	}
	if count > 0 {
		// Only the last match needs code unit offsets. Count from the
		// nearer end so a match at either end costs no extra scan.
		index := last
		if !s.ascii {
			if last < len(src)-last-len(lit) {
				_, index = scanString(src[:last])
			} else {
				_, tail := scanString(src[last+len(lit):])
				index = s.length - tail - len(lit)
			}
		}
		if err != nil {
			if e := r.setLastIndex(o, Int(index+len(lit))); e != nil {
				err = e
			}
		}
		r.recordLegacyMatch(o.dataOf().(*regexpData).legacy(), s, []int{index, index + len(lit)})
	}
	if !leaf {
		r.frameDepth--
		r.argStack[i] = Undefined
		r.argStack = r.argStack[:i]
	}
	if err != nil {
		return Undefined, err
	}
	if tv == nil {
		if count == 0 {
			return Null, nil
		}
		arr := newArrayObject(r.proto.array, count)
		var piece *String
		if len(lit) == 1 {
			piece = r.asciiCharString(lit[0])
		} else if len(lit) == len(src) {
			piece = s
		} else {
			// The compiled literal owns exactly these bytes.
			piece = &String{s: lit, length: len(lit), ascii: true}
		}
		elems := arr.elemsOf()
		v := Str(piece)
		for i := range elems {
			elems[i] = v
		}
		return Obj(arr), nil
	}
	if count == 0 {
		return Str(s), nil
	}
	if !dead && s.ascii && tv.ascii && count <= len(small)/2 {
		return replacedFlat[struct{}](r, s, tv, small[:2*count], 2, count)
	}
	n := int64(s.length) + int64(count)*int64(tv.length-len(lit))
	if n > maxStringLength {
		return Undefined, r.throwStringLength()
	}
	if n == 0 {
		return Str(emptyString), nil
	}
	t := tv.Go()
	if dead || t == lit {
		return Str(s), nil
	}
	if !s.ascii || !tv.ascii {
		return Str(replacedWideLiteral[struct{}](src, lit, t, small[:], count, last, int(n))), nil
	}
	// Where the matches cover the subject, there are no gaps.
	out, b := newFlatBytes(int(n))
	if count*len(lit) == len(src) {
		fillRepeat(b, t)
	} else {
		// Copy the matches already found, then search only up to the
		// last match, whose position we know.
		pos, w := 0, 0
		for k := 0; k < len(small); k += 2 {
			w += copy(b[w:], src[pos:small[k]])
			w += copy(b[w:], t)
			pos = small[k+1]
		}
		for k := len(small) / 2; k < count-1; k++ {
			at := pos + strings.Index(src[pos:last], lit)
			w += copy(b[w:], src[pos:at])
			w += copy(b[w:], t)
			pos = at + len(lit)
		}
		w += copy(b[w:], src[pos:last])
		w += copy(b[w:], t)
		copy(b[w:], src[last+len(lit):])
	}
	out.setBytes(b)
	out.length, out.ascii = int(n), true
	return Str(out), nil
}

// replacedWideLiteral writes the gaps and the template in their original
// bytes. Removing a match or inserting an unpaired surrogate may join two
// halves of a pair, shortening the byte string but keeping its unit count.
func replacedWideLiteral[_ any](src, lit, t string, small []int, count, last, units int) *String {
	out, b := newFlatBytes(len(src) - count*len(lit) + count*len(t))
	b = b[:0]
	pos := 0
	for i := 0; i < count; i++ {
		at := last
		if i < len(small)/2 {
			at = small[i*2]
		} else if i < count-1 {
			at = pos + strings.Index(src[pos:last], lit)
		}
		b = wtf8.AppendJoin(b, src[pos:at])
		b = wtf8.AppendJoin(b, t)
		pos = at + len(lit)
	}
	b = wtf8.AppendJoin(b, src[pos:])
	out.setBytes(b)
	out.length, out.ascii = units, len(b) == units
	out.endsHigh, out.startsLow = wtf8.UnpairedEnds(out.s)
	return out
}

// literalPrefix compares a literal whose first byte matched and which
// fits in src. Fixed sizes let short comparisons stay in the search loop.
func literalPrefix(src, lit string) bool {
	switch len(lit) {
	case 1:
		return true
	case 2:
		return src[1] == lit[1]
	case 3:
		return src[1:3] == lit[1:3]
	case 4:
		return src[:4] == lit[:4]
	default:
		return strings.HasPrefix(src, lit)
	}
}

// replaceClass collects a single non-sticky class on ASCII for match
// (tv nil) or replaces it by plain ASCII text. Each match consumes one
// byte. Keep a range for each group of nearby matches, so long gaps are
// searched only once and adjacent hits need no more space than one hit.
func replaceClass[_ any](r *Runtime, rx Value, s, tv *String, class *[2]uint64, room *[]int, dead, leaf bool) (Value, error) {
	o := rx.Object()
	if err := r.setLastIndex(o, Int(0)); err != nil {
		return Undefined, err
	}
	i := len(r.argStack)
	if !leaf {
		r.argStack = append(r.argStack, Str(s))
		if err := r.pushNativeFrame(r.regexpExecFn, rx, r.argStack[i:i+1:i+1], Undefined); err != nil {
			r.argStack[i] = Undefined
			r.argStack = r.argStack[:i]
			return Undefined, err
		}
	}
	src := s.Go()
	d := o.dataOf().(*regexpData)
	// regExpReplaceIn already has the runtime's scratch space.
	var spans []int
	if room != nil {
		spans = *room
	} else {
		spans = r.takeSpans()
	}
	last, count := -1, 0
	err := r.regexpLoopStop(false)
	for pos := 0; err == nil && pos < len(src); {
		// The ordinary search skips a long gap. A single class cannot
		// backtrack or run out of steps.
		var caps []int
		caps, err = d.re.MatchASCIICheckedInto(spans[len(spans):], src, pos, nil)
		if caps == nil {
			break
		}
		// Count adjacent matches directly. Keep the last range open
		// across short gaps, so each further pair of offsets accounts
		// for at least a cache line of input.
		start := caps[0]
		spans = append(spans, caps...)
		if len(spans) > 2 && start-last <= 64 {
			spans = spans[:len(spans)-2]
		}
		pos = start
		for {
			last = pos
			count++
			pos++
			err = r.tick()
			if err != nil || pos == len(src) {
				break
			}
			if u := src[pos]; class[u>>6]&(1<<(u&63)) == 0 {
				break
			}
		}
		spans[len(spans)-1] = pos
	}
	if count != 0 {
		if err != nil {
			if e := r.setLastIndex(o, Int(last+1)); e != nil {
				err = e
			}
		}
		r.recordLegacyMatch(d.legacy(), s, []int{last, last + 1})
	}
	if !leaf {
		r.frameDepth--
		r.argStack[i] = Undefined
		r.argStack = r.argStack[:i]
	}
	if room != nil {
		*room = spans
	} else {
		defer r.giveSpans(spans)
	}
	if err != nil {
		return Undefined, err
	}
	if tv == nil {
		if count == 0 {
			return Null, nil
		}
		arr := newArrayObject(r.proto.array, count)
		elems := arr.elemsOf()
		w := 0
		for k := 0; k < len(spans); k += 2 {
			for j := spans[k]; j < spans[k+1]; j++ {
				u := src[j]
				if class[u>>6]&(1<<(u&63)) != 0 {
					elems[w] = Str(r.asciiCharString(u))
					w++
				}
			}
		}
		return Obj(arr), nil
	}
	if count == 0 {
		return Str(s), nil
	}
	n := int64(len(src)) + int64(count)*int64(tv.length-1)
	if n > maxStringLength {
		return Undefined, r.throwStringLength()
	}
	if n == 0 {
		return Str(emptyString), nil
	}
	if dead {
		return Str(s), nil
	}
	if len(spans) == count*2 {
		return replacedFlat[struct{}](r, s, tv, spans, 2, count)
	}
	t := tv.Go()
	out, b := newFlatBytes(int(n))
	if count == len(src) {
		fillRepeat(b, t)
	} else {
		w, pos := 0, 0
		for k := 0; k < len(spans); k += 2 {
			start, end := spans[k], spans[k+1]
			w += copy(b[w:], src[pos:start])
			for j := start; j < end; j++ {
				u := src[j]
				if class[u>>6]&(1<<(u&63)) != 0 {
					w += copy(b[w:], t)
				} else {
					b[w] = u
					w++
				}
			}
			pos = end
		}
		copy(b[w:], src[pos:])
	}
	out.setBytes(b)
	out.length, out.ascii = int(n), true
	return Str(out), nil
}

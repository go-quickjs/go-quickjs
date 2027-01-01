package vm

import (
	"encoding/binary"
	"strings"

	"github.com/go-quickjs/go-quickjs/internal/heap"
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
func replaceFlat[_ any](r *Runtime, rx Value, s, tv String, fl regexp.Flags) (Value, error) {
	o := rx.Object()
	re := r.objData(o).(*regexpData).re
	if fl&regexp.FlagGlobal != 0 {
		if lit := re.LiteralASCII(); lit != "" {
			return replaceLiteral[struct{}](r, rx, s, tv, lit, nil, false, false)
		}
		if r.strLen(s) > literalSpanLimit/2 {
			if class := re.ClassASCII(); class != nil {
				return replaceClass[struct{}](r, rx, s, tv, class, nil, false, false)
			}
			return replaceMany[struct{}](r, rx, s, tv, nil, false, false)
		}
	}
	spans := r.takeSpans()
	var err error
	if fl&regexp.FlagGlobal != 0 {
		if err = r.setLastIndex(o, Int(0)); err == nil {
			spans, err = execMatchAllASCII[struct{}](r, rx, s, spans, true)
		}
	} else if err = r.tick(); err == nil {
		var caps []int
		if caps, err = r.execMatch(rx, s); err == nil && caps != nil {
			spans = append(spans, caps[:2]...)
		}
	}
	v := Undefined
	if err == nil {
		v, err = replacedFlat[struct{}](r, s, tv, spans, 2, len(spans)/2)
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
func replacedFlat[_ any](r *Runtime, s, tv String, spans []int, width, count int) (Value, error) {
	if count == 0 {
		return Str(s), nil
	}
	// In int64: count times tv's length is past an int of 32 bits where
	// either is near a string's longest.
	n64 := int64(r.strLen(s)) + int64(count)*int64(r.strLen(tv))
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
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(Str(s).HeapValue())
	r.heap.PinValue(Str(tv).HeapValue())
	r.prepareBorrowSubject(s)
	r.prepareBorrowSubject(tv)
	out, b := r.newFlatASCII(n)
	r.heap.CloseHandleScope(sc)
	r.EnterNoGC()
	src, t := r.strBorrowGo(s), r.strBorrowGo(tv)
	w, next := 0, 0
	for k := 0; k < count; k++ {
		w += copy(b[w:], src[next:spans[k*width]])
		w += copy(b[w:], t)
		next = spans[k*width+1]
	}
	copy(b[w:], src[next:])
	r.LeaveNoGC()
	return Str(out), nil
}

// execMatchAllASCII is execMatchAll for an ASCII subject s: its matches by
// rx, global, collected by regexp's MatchAllASCIIInto, which borrows the
// matcher once for them all and searches for a pattern of nothing but
// characters or of one class where it is, rather than three calls deep for
// each -- in exec's frame, ticking before each match after the first, the
// step budget's error a SyntaxError, and lastIndex and the legacy statics
// written as execMatchAll writes them.
func execMatchAllASCII[_ any](r *Runtime, rx Value, s String, spans []int, whole bool) ([]int, error) {
	o := rx.Object()
	d := r.objRegExpData(o)
	re := d.re
	i := len(r.argStack)
	r.argStack = append(r.argStack, Str(s))
	err := r.tick()
	if err == nil {
		fd := r.regexpExecFD
		if fd == nil {
			fd = r.objFn(r.regexpExecFn)
		}
		err = r.nativeFrame(r.regexpExecFn, fd, rx, r.argStack[i:i+1:i+1], Undefined)
	}
	if err == nil {
		var check func() error
		if r.abort != nil || r.ctxDone != nil {
			check = r.checkInterruptInside
		}
		first := len(spans)
		var next int
		if err = r.regexpLoopStop(false); err == nil {
			var j subject
			j.enter(r, s)
			spans, next, err = regexp.MatchAllASCIIInto[struct{}](re, spans, j.bytes, check, r.tick, whole)
			r.LeaveNoGC()
		}
		if err == regexp.ErrComplexity {
			err = r.throwError(errSyntax, "%s", regexp.ErrComplexity.Error())
		}
		if next < 0 {
			// The match that found nothing left lastIndex at 0.
			next = 0
		}
		if serr := r.setLastIndex(o, Int(next)); serr != nil {
			err = serr
		} else if len(spans) > first {
			spans = finishMatches[struct{}](r, d, s, spans, whole)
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

// longLiteral selects a byte search for a global match (tv nil) or a
// plain replacement. Keep the compiled literal in its original form so
// the JIT can ask before preparing the subject without encoding it.
func longLiteral[_ any](r *Runtime, re *regexp.Regexp, s, tv String) (string, []uint16) {
	lit := re.LiteralASCII()
	var units []uint16
	if lit != "" {
		if tv != 0 && r.strLen(s)/len(lit) <= literalSpanLimit/2 {
			return "", nil
		}
	} else {
		if r.strASCII(s) {
			return "", nil
		}
		units = re.WideLiteral()
		if len(units) == 0 || r.strLen(s)/len(units) <= literalSpanLimit/2 {
			return "", nil
		}
		if tv != 0 && r.strLen(tv) > r.strLen(s) {
			return "", nil
		}
	}
	if tv != 0 {
		r.prepareBorrowSubject(tv)
		r.EnterNoGC()
		hasDollar := strings.IndexByte(r.strBorrowGo(tv), '$') >= 0
		r.LeaveNoGC()
		if hasDollar {
			return "", nil
		}
	}
	return lit, units
}

// replaceLong handles global replacements that could exhaust
// the native matcher's retained room for offsets.
func replaceLong[_ any](r *Runtime, rx Value, s, tv String, room *[]int, dead, leaf bool) (Value, error) {
	re := r.objData(rx.Object()).(*regexpData).re
	if lit, u := longLiteral[struct{}](r, re, s, tv); lit != "" || u != nil {
		return replaceLiteral[struct{}](r, rx, s, tv, lit, u, dead, leaf)
	}
	r.prepareBorrowSubject(tv)
	r.EnterNoGC()
	noDollar := strings.IndexByte(r.strBorrowGo(tv), '$') < 0
	r.LeaveNoGC()
	if r.strASCII(s) && r.strASCII(tv) {
		if class := re.ClassASCII(); class != nil && noDollar {
			return replaceClass[struct{}](r, rx, s, tv, class, room, dead, leaf)
		}
	}
	if r.strLen(tv) <= r.strLen(s) && noDollar {
		return replaceMany[struct{}](r, rx, s, tv, room, dead, leaf)
	}
	return replaceCaptures[struct{}](r, rx, s, tv, room, dead, leaf)
}

// matchFixed collects a global match whose offsets could exceed the
// native routine's scratch space. A literal gives the same string every
// time. A single class on ASCII needs only the runtime's character strings.
// Both use replace's scan, with a nil template to request the matches.
func matchFixed[_ any](r *Runtime, rx Value, s String, leaf bool) (Value, bool, error) {
	re := r.objData(rx.Object()).(*regexpData).re
	if lit, u := longLiteral[struct{}](r, re, s, 0); lit != "" || u != nil {
		v, err := replaceLiteral[struct{}](r, rx, s, 0, lit, u, false, leaf)
		return v, true, err
	}
	if r.strASCII(s) {
		if class := re.ClassASCII(); class != nil {
			v, err := replaceClass[struct{}](r, rx, s, 0, class, nil, false, leaf)
			return v, true, err
		}
	}
	return Undefined, false, nil
}

// replaceLiteral collects a global literal for match (tv nil) or
// replaces it by plain text. Search by byte, counting the literal's
// width in code units for the result length and the last match.
// Keep a few matches on the stack so a sparse replace needs only one
// search. Beyond that the count gives the exact output length
// and the last match gives the statics. The leaf has no exec frame and
// has ruled out overflow.
func replaceLiteral[_ any](r *Runtime, rx Value, s, tv String, lit string, units []uint16, dead, leaf bool) (Value, error) {
	width := len(lit)
	if units != nil {
		lit, width = wtf8.FromUTF16(units), len(units)
	}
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
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(Str(s).HeapValue())
	if tv != 0 {
		r.heap.PinValue(Str(tv).HeapValue())
	}
	defer r.heap.CloseHandleScope(sc)
	r.prepareBorrowBytes(s)
	r.EnterNoGC()
	src := r.strBorrowGo(s)
	srcByteLen := len(src)
	var small [16]int
	last, count := -1, 0
	err := r.regexpLoopStop(false)
	// Each code unit takes at most three bytes. The difference
	// from that bound must cover at least the literal's own difference.
	if !r.strASCII(s) && 3*r.strLen(s)-len(src) < 3*width-len(lit) {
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
		r.interruptCounter--
		if r.interruptCounter <= 0 {
			r.LeaveNoGC()
			err = r.checkInterruptInside()
			r.EnterNoGC()
			src = r.strBorrowGo(s)
		}
	}
	index := last
	if count > 0 && !r.strASCII(s) {
		// Only the last match needs code unit offsets. Count from the
		// nearer end so a match at either end costs no extra scan.
		if last < len(src)-last-len(lit) {
			_, index = scanString(src[:last])
		} else {
			_, tail := scanString(src[last+len(lit):])
			index = r.strLen(s) - tail - width
		}
	}
	r.LeaveNoGC()
	if count > 0 {
		if err != nil {
			r.holdThrown(err)
			if e := r.setLastIndex(o, Int(index+width)); e != nil {
				err = e
			}
		}
		r.recordLegacyMatch(r.objData(o).(*regexpData).legacy(), s, []int{index, index + width})
	}
	if !leaf {
		r.frameDepth--
		r.argStack[i] = Undefined
		r.argStack = r.argStack[:i]
	}
	if err != nil {
		return Undefined, err
	}
	if tv == 0 {
		if count == 0 {
			return Null, nil
		}
		if err := r.elemsFit(int64(count)); err != nil {
			return Undefined, err
		}
		arr := r.newArrObj(r.proto.array, count)
		var piece String
		if len(lit) == 1 {
			piece = r.asciiCharString(lit[0])
		} else if len(lit) == len(src) {
			piece = s
		} else {
			piece = r.newString(lit)
		}
		elems := r.objElems(arr)
		v := Str(piece)
		for i := range elems {
			elems[i] = v
		}
		return Obj(arr), nil
	}
	if count == 0 {
		return Str(s), nil
	}
	n := int64(r.strLen(s)) + int64(count)*int64(r.strLen(tv)-width)
	if n > maxStringLength {
		return Undefined, r.throwStringLength()
	}
	if n == 0 {
		return Str(emptyString), nil
	}
	t := r.strFlatView(tv)
	if dead || t == lit {
		return Str(s), nil
	}
	if count*len(lit) == srcByteLen {
		return Str(r.repeatFlatString(tv, t, count)), nil
	}
	if !r.strASCII(s) || !r.strASCII(tv) {
		return Str(replacedWideLiteral[struct{}](r, r.strFlatView(s), lit, t, small[:], count, last, int(n))), nil
	}
	r.prepareBorrowBytes(tv)
	out, b := r.newFlatASCII(int(n))
	r.EnterNoGC()
	src = r.strBorrowGo(s)
	tb := r.strBorrowGo(tv)
	// Copy the matches already found, then search only up to the
	// last match, whose position we know.
	pos, w := 0, 0
	known := min(count, len(small)/2)
	for k := 0; k < 2*known; k += 2 {
		w += copy(b[w:], src[pos:small[k]])
		w += copy(b[w:], tb)
		pos = small[k+1]
	}
	for k := len(small) / 2; k < count-1; k++ {
		at := pos + strings.Index(src[pos:last], lit)
		w += copy(b[w:], src[pos:at])
		w += copy(b[w:], tb)
		pos = at + len(lit)
	}
	if count > known {
		w += copy(b[w:], src[pos:last])
		w += copy(b[w:], tb)
		pos = last + len(lit)
	}
	copy(b[w:], src[pos:])
	r.LeaveNoGC()
	return Str(out), nil
}

// replacedWideLiteral is src with t in place of its count matches of lit, the
// last at last and the first few in small: units code units, more than none. It
// is written where the string made lies, whose length nothing needs to count
// again: a library's text, all but a few characters ASCII, with a word of it
// changed had been read through once more, and copied twice.
func replacedWideLiteral[_ any](r *Runtime, src, lit, t string, small []int, count, last, units int) String {
	size := len(src) - count*len(lit) + count*len(t)
	var out String
	var room []byte
	switch {
	case units == 1:
		room = make([]byte, size) // perhaps a character's own string
	case size == units:
		out, room = r.newFlatASCII(size)
	default:
		out, room = r.newFlatUTF8(size, units, 0)
	}
	b := room[:0]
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
	if units == 1 {
		return r.newString(string(b))
	}
	if size == units {
		return out
	}
	if len(b) != size {
		// The halves of a pair met and are one character, of fewer bytes.
		out, room = r.newFlatUTF8(len(b), units, 0)
		copy(room, b)
	}
	endsHigh, startsLow := wtf8.UnpairedEnds(r.strFlatView(out))
	var flags uint16
	if endsHigh {
		flags |= heap.StrFlagEndsHigh
	}
	if startsLow {
		flags |= heap.StrFlagStartsLow
	}
	if flags != 0 {
		r.heap.FinishFlatUTF8(heap.Ref(out), uint32(units), flags)
	}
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
func replaceClass[_ any](r *Runtime, rx Value, s, tv String, class *[2]uint64, room *[]int, dead, leaf bool) (Value, error) {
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
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(Str(s).HeapValue())
	if tv != 0 {
		r.heap.PinValue(Str(tv).HeapValue())
	}
	defer r.heap.CloseHandleScope(sc)
	r.prepareBorrowSubject(s)
	d := r.objData(o).(*regexpData)
	// regExpReplaceIn already has the runtime's scratch space.
	var spans []int
	if room != nil {
		spans = *room
	} else {
		spans = r.takeSpans()
	}
	last, count := -1, 0
	err := r.regexpLoopStop(false)
	r.EnterNoGC()
	src := r.strBorrowGo(s)
	srcLen := len(src)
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
			r.interruptCounter--
			if r.interruptCounter <= 0 {
				r.LeaveNoGC()
				err = r.checkInterruptInside()
				r.EnterNoGC()
				src = r.strBorrowGo(s)
			}
			if err != nil || pos == len(src) {
				break
			}
			if u := src[pos]; class[u>>6]&(1<<(u&63)) == 0 {
				break
			}
		}
		spans[len(spans)-1] = pos
	}
	r.LeaveNoGC()
	if count != 0 {
		if err != nil {
			r.holdThrown(err)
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
	if tv == 0 {
		if count == 0 {
			return Null, nil
		}
		if err := r.elemsFit(int64(count)); err != nil {
			return Undefined, err
		}
		arr := r.newArrObj(r.proto.array, count)
		elems := r.objElems(arr)
		srcCopy := r.strFlatView(s)
		w := 0
		for k := 0; k < len(spans); k += 2 {
			for j := spans[k]; j < spans[k+1]; j++ {
				u := srcCopy[j]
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
	n := int64(srcLen) + int64(count)*int64(r.strLen(tv)-1)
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
	r.prepareBorrowBytes(tv)
	out, b := r.newFlatASCII(int(n))
	r.EnterNoGC()
	src = r.strBorrowGo(s)
	t := r.strBorrowGo(tv)
	if count == srcLen {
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
	r.LeaveNoGC()
	return Str(out), nil
}

// A plain replacement needs the gaps between matches and how many copies
// of the template go in each run of adjacent hits. Keep those numbers in
// blocks so growing a long replacement never copies the preceding blocks.
// Each run records its gap, its length and its count as unsigned varints.
type replacementRuns struct {
	blocks              [][]byte
	end, matched, count int
	dead                bool
}

func (b *replacementRuns) add(pairs []int) {
	b.count += len(pairs) / 2
	var block []byte
	if n := len(b.blocks); n != 0 {
		block = b.blocks[n-1]
	}
	for len(pairs) > 0 {
		start, end := pairs[0], pairs[1]
		i := 2
		for i < len(pairs) && pairs[i] == end {
			end = pairs[i+1]
			i += 2
		}
		b.matched += end - start
		if !b.dead {
			if cap(block)-len(block) < 3*binary.MaxVarintLen32 {
				if len(b.blocks) != 0 {
					b.blocks[len(b.blocks)-1] = block
				}
				// A sparse last batch can have just one hit.
				block = make([]byte, 0, min(32<<10, len(pairs)/2*(3*binary.MaxVarintLen32)))
				b.blocks = append(b.blocks, block)
			}
			block = binary.AppendUvarint(block, uint64(start-b.end))
			block = binary.AppendUvarint(block, uint64(end-start))
			block = binary.AppendUvarint(block, uint64(i/2))
		}
		b.end = end
		pairs = pairs[i:]
	}
	if !b.dead {
		b.blocks[len(b.blocks)-1] = block
	}
}

// Collect matches in exec's frame or the leaf's own. The last hit
// stays with exec until it has written the legacy statics. The caller
// may read the returned offsets until the next use of the span buffer.
func replacementBatches[_ any](r *Runtime, rx Value, s String, room *[]int, whole, leaf bool, add func([]int)) ([]int, error) {
	o := rx.Object()
	if err := r.setLastIndex(o, Int(0)); err != nil {
		return nil, err
	}
	var spans []int
	if room != nil {
		spans = *room
	} else {
		spans = r.takeSpans()
	}

	unicode := r.objData(o).(*regexpData).re.Flags()&(regexp.FlagUnicode|regexp.FlagUnicodeSets) != 0
	var err error
	if leaf {
		spans, err = r.execMatchAllFrom(o, s, unicode, spans, whole, add, true)
	} else {
		spans, err = r.execMatchAll(rx, s, unicode, spans, whole, add)
	}
	if room != nil {
		*room = spans
	} else {
		r.giveSpans(spans)
	}
	return spans, err
}

func replaceMany[_ any](r *Runtime, rx Value, s, tv String, room *[]int, dead, leaf bool) (Value, error) {
	runs := replacementRuns{dead: dead}
	spans, err := replacementBatches[struct{}](r, rx, s, room, true, leaf, runs.add)
	if err != nil {
		return Undefined, err
	}
	if len(spans) == 0 {
		return Str(s), nil
	}
	if runs.count == 0 && !dead && r.strASCII(s) && r.strASCII(tv) {
		return replacedFlat[struct{}](r, s, tv, spans, 2, len(spans)/2)
	}
	runs.add(spans)
	n := int64(r.strLen(s)-runs.matched) + int64(runs.count)*int64(r.strLen(tv))
	if n > maxStringLength {
		return Undefined, r.throwStringLength()
	}
	if n == 0 {
		return Str(emptyString), nil
	}
	if dead {
		return Str(s), nil
	}
	return runs.result(r, s, tv, int(n))
}

func (b *replacementRuns) result(r *Runtime, s, tv String, n int) (Value, error) {
	if r.strASCII(s) && r.strASCII(tv) {
		sc := r.heap.OpenHandleScope()
		r.heap.PinValue(Str(s).HeapValue())
		r.heap.PinValue(Str(tv).HeapValue())
		r.prepareBorrowSubject(s)
		r.prepareBorrowSubject(tv)
		out, buf := r.newFlatASCII(n)
		r.heap.CloseHandleScope(sc)
		r.EnterNoGC()
		src, t := r.strBorrowGo(s), r.strBorrowGo(tv)
		pos, w := 0, 0
		for _, block := range b.blocks {
			for len(block) > 0 {
				gap, i := binary.Uvarint(block)
				length, k := binary.Uvarint(block[i:])
				count, l := binary.Uvarint(block[i+k:])
				block = block[i+k+l:]
				start := pos + int(gap)
				w += copy(buf[w:], src[pos:start])
				if count == 1 {
					w += copy(buf[w:], t)
				} else if len(t) != 0 {
					end := w + int(count)*len(t)
					fillRepeat(buf[w:end], t)
					w = end
				}
				pos = start + int(length)
			}
		}
		copy(buf[w:], src[pos:])
		r.LeaveNoGC()
		return Str(out), nil
	}
	sb := r.newParts()
	var j subject
	j.read(r, s)
	// A gap takes at most three bytes per unit. For sparse
	// matches allow for all the original bytes but one per
	// matched unit. A cut splitting a pair can still grow.
	gaps := min(3*(r.strLen(s)-b.matched), r.strByteLen(s)-b.matched)
	if err := sb.Grow(gaps + b.count*r.strByteLen(tv)); err != nil {
		return Undefined, err
	}
	pos := 0
	for _, block := range b.blocks {
		for len(block) > 0 {
			gap, i := binary.Uvarint(block)
			length, k := binary.Uvarint(block[i:])
			count, l := binary.Uvarint(block[i+k:])
			block = block[i+k+l:]
			start := pos + int(gap)
			sb.WriteString(j.slice(pos, start))
			for ; count != 0; count-- {
				sb.WriteStr(tv)
			}
			pos = start + int(length)
		}
	}
	sb.WriteString(j.slice(pos, r.strLen(s)))
	return r.builtString(sb.String())
}

// captureReplacement counts the output while the matcher still has the
// captures. Store differences between consecutive offsets in blocks so
// that neither the offsets nor the output have to grow by copying.
type captureReplacement struct {
	j                                  subject
	gl                                 *groupsLayout
	width, end, offset                 int
	units, bytes, textUnits, textBytes int64
	blocks                             [][]byte
	dead                               bool
}

func (b *captureReplacement) measure(lo, hi int) {
	if lo >= hi {
		return
	}
	b.units += int64(hi - lo)
	if b.dead || b.units > maxStringLength {
		return
	}
	if b.j.ascii {
		b.bytes += int64(hi - lo)
		return
	}
	// A cut through a pair leaves a three-byte unpaired surrogate.
	if b.j.inPair(lo) {
		lo++
		b.bytes += 3
	}
	if b.j.inPair(hi) {
		hi--
		b.bytes += 3
	}
	if lo < hi {
		start := b.j.byteAt(lo)
		b.bytes += int64(b.j.byteAt(hi) - start)
	}
}

func (b *captureReplacement) measureHits(spans []int, pieces []templatePiece) {
	for hit := spans; len(hit) > 0; hit = hit[b.width:] {
		if b.units > maxStringLength {
			return
		}
		b.measure(b.end, hit[0])
		b.end = hit[1]
		b.units += b.textUnits
		b.bytes += b.textBytes
		for _, p := range pieces {
			if p.kind != pieceText {
				b.measure(p.span(hit, b.j.len(), b.gl))
			}
		}
	}
}

func (b *captureReplacement) add(spans []int, pieces []templatePiece) {
	b.measureHits(spans, pieces)
	if b.dead || b.units > maxStringLength {
		return
	}
	var block []byte
	if n := len(b.blocks); n != 0 {
		block = b.blocks[n-1]
	}
	for i, pos := range spans {
		if cap(block)-len(block) < binary.MaxVarintLen32 {
			if n := len(b.blocks); n != 0 {
				b.blocks[n-1] = block
			}
			block = make([]byte, 0, min(32<<10, (len(spans)-i)*binary.MaxVarintLen32))
			b.blocks = append(b.blocks, block)
		}
		block = binary.AppendVarint(block, int64(pos-b.offset))
		b.offset = pos
	}
	b.blocks[len(b.blocks)-1] = block
}

func (b *captureReplacement) result(r *Runtime, s, tv String, spans []int, pieces []templatePiece) (Value, error) {
	if len(b.blocks) == 0 && !b.dead && b.units == 0 {
		r.EnterNoGC()
		var bj subject
		bj.borrow(r, s)
		buf, units, ok := replacedPiecesBuf(&bj, spans, b.width, pieces, r.strBorrowGo(tv), b.gl)
		r.LeaveNoGC()
		if ok {
			return Str(r.replacedText(buf, units)), nil
		}
	}
	r.EnterNoGC()
	b.j.borrow(r, s)
	if len(b.blocks) == 0 {
		b.measureHits(spans, pieces)
	} else {
		b.add(spans, pieces)
	}
	b.measure(b.end, r.strLen(s))
	b.j = subject{}
	r.LeaveNoGC()
	if b.units > maxStringLength {
		return Undefined, r.throwStringLength()
	}
	if b.units == 0 {
		return Str(emptyString), nil
	}
	if b.dead {
		return Str(s), nil
	}
	if r.strASCII(s) && r.strASCII(tv) {
		out, buf := r.newFlatASCII(int(b.units))
		r.EnterNoGC()
		src := r.strBorrowGo(s)
		template := r.strBorrowGo(tv)
		sLen := len(src)
		writeASCII := func(w int, caps []int) int {
			for _, p := range pieces {
				if p.kind == pieceText {
					w += copy(buf[w:], template[p.lo:p.hi])
				} else if lo, hi := p.span(caps, sLen, b.gl); lo < hi {
					w += copy(buf[w:], src[lo:hi])
				}
			}
			return w
		}
		next, w := 0, 0
		if len(b.blocks) == 0 {
			for len(spans) > 0 {
				w += copy(buf[w:], src[next:spans[0]])
				w = writeASCII(w, spans[:b.width])
				next = spans[1]
				spans = spans[b.width:]
			}
		} else {
			caps := spans[:b.width]
			i, pos := 0, 0
			for _, block := range b.blocks {
				for len(block) > 0 {
					d, n := captureDelta(block)
					block = block[n:]
					pos += int(d)
					caps[i] = pos
					i++
					if i == len(caps) {
						w += copy(buf[w:], src[next:caps[0]])
						w = writeASCII(w, caps)
						next = caps[1]
						i = 0
					}
				}
			}
		}
		copy(buf[w:], src[next:])
		r.LeaveNoGC()
		return Str(out), nil
	}
	b.j.read(r, s)
	sb := r.newParts()
	if err := sb.Grow(int(b.bytes)); err != nil {
		return Undefined, err
	}
	// The matcher has saved the statics. Reuse its last batch to decode
	// one hit at a time, including hits that straddle a block boundary.
	next := 0
	template := r.strFlatView(tv)
	if len(b.blocks) == 0 {
		for len(spans) > 0 {
			sb.WriteString(b.j.slice(next, spans[0]))
			writeTemplate(&sb, &b.j, spans[:b.width], pieces, template, b.gl)
			next = spans[1]
			spans = spans[b.width:]
		}
	} else {
		caps := spans[:b.width]
		i, pos := 0, 0
		for _, block := range b.blocks {
			for len(block) > 0 {
				d, n := captureDelta(block)
				block = block[n:]
				pos += int(d)
				caps[i] = pos
				i++
				if i == len(caps) {
					sb.WriteString(b.j.slice(next, caps[0]))
					writeTemplate(&sb, &b.j, caps, pieces, template, b.gl)
					next = caps[1]
					i = 0
				}
			}
		}
	}
	sb.WriteString(b.j.slice(next, r.strLen(s)))
	return r.builtString(sb.String())
}

func replaceCaptures[_ any](r *Runtime, rx Value, s, tv String, room *[]int, dead, leaf bool) (Value, error) {
	re := r.objData(rx.Object()).(*regexpData).re
	var pieces []templatePiece
	pieceRoom := make([]templatePiece, 0, 16)
	b := captureReplacement{width: 2 * (re.GroupCount() + 1), dead: dead}
	// Resolve named-group layout and prepare borrow views before
	// replacementBatches enters NoGC.
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(Str(s).HeapValue())
	r.heap.PinValue(Str(tv).HeapValue())
	defer r.heap.CloseHandleScope(sc)
	r.prepareBorrowSubject(s)
	r.prepareBorrowSubject(tv)
	var gl *groupsLayout
	if len(re.GroupNames()) > 0 {
		gl = r.groupsLayoutOf(re)
	}
	// A miss need not parse the template.
	add := func(hits []int) {
		if pieces == nil {
			b.j.borrow(r, s)
			b.gl = gl
			t := r.strBorrowGo(tv)
			pieces = r.templatePieces(pieceRoom, t, re.GroupCount(), b.gl)
			for _, p := range pieces {
				if p.kind == pieceText {
					b.textBytes += int64(p.hi - p.lo)
					b.textUnits += int64(wtf8.Count(t[p.lo:p.hi]))
				}
			}
		}
		if hits != nil {
			b.add(hits, pieces)
		}
	}
	spans, err := replacementBatches[struct{}](r, rx, s, room, false, leaf, add)
	b.j = subject{}
	if err != nil {
		return Undefined, err
	}
	if len(spans) == 0 {
		return Str(s), nil
	}
	if pieces == nil {
		r.EnterNoGC()
		add(nil)
		b.j = subject{}
		r.LeaveNoGC()
	}
	return b.result(r, s, tv, spans, pieces)
}

//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
)

// Native code's call of String.prototype.replace given a RegExp that is no
// literal's and a string, s.replace(re, ""), is a leaf's call (ssa.GoLeaf),
// made without a frame by the VM's routine for leaves, as exec's and
// test's are (jit_regexpleaf.go): compiled a leaf's call of Go of its own
// from the first compile, where its site's cache holds the built-in and
// the template is a string constant (jitRegFeedback's Leaf): Octane's
// runBlocks, each run a few times, had made most of their replaces before
// a compile that learned them at the call of Go. It had been a call of Go
// each time -- jitGoCall, its frame and its tick, the question of whether
// a literal's RegExp was given, the frame of exec that the matches were
// collected in -- about 8% of Octane's RegExp with the JIT, more than half
// the work of a replace of a short string.
//
// The leaf (jitReplaceLeaf) is the built-in's direct replace
// (replaceDirect), of a string by a RegExp whose flags, exec and
// Symbol.replace are the built-ins, its lastIndex writable -- which runs
// nothing of the script's -- by a string, a template with or without a $:
// a function, which is called, never is. Its check passes where that
// replace would throw nothing: the string it makes is shorter than a
// string's limit -- each match's replacement at most the template, each $
// in it the subject, as regexpReplaceDead bounds it -- and lastIndex is a
// number, which ToLength converts calling nothing for a match that is not
// global, and which a global one's write replaces with no pointer lost
// (check). It makes the matches, lastIndex and the legacy
// statics as the replace does, its matches collected without exec's frame
// and without making an error: where a match runs out of its step budget,
// the leaf errs with nothing made (errRegExpLeafAgain), having written at
// most lastIndex 0, which a global replace writes first, and the call is
// made again with a frame, which throws; a match past the step budget is
// then made twice, once each way. Where a tick between matches or a
// match's check finds the runtime stopped, the leaf leaves lastIndex and
// the statics as the replace's own loop does, those of the last match it
// made, and errs with the stop; the call made again with a frame stops at
// its first tick, before any step.
// Where nothing reads the result but, at most, whether it is truthy
// (abi.GoCallState's Unused), the leaf makes no string: one as truthy as
// it would have been stands for it (deadReplaced).
//
// A RegExp literal's replace, whose call makes the literal (RMarkLitArg)
// natively from its pool, is the leaf's, which gives it back (jitLeafForm's
// giveArg).
//
// The functions are generic, each instantiated with struct{} alone, and
// the leaf's check and function are methods of a generic type.

// jitReplaceLeaf is String.prototype.replace's leaf for native code: dead
// says nothing reads the call's result but, at most, whether it is truthy.
type jitReplaceLeaf[_ any] struct {
	dead bool
}

// jitReplaceLeafs are the realm-independent leaves: a call's result read,
// and one whose result nothing reads.
var jitReplaceLeafs = [2]jitReplaceLeaf[struct{}]{{}, {dead: true}}

// native is the leaf's function, its check passed: the replace of this by
// args[0] with the template args[1], as regExpReplace makes it, without a
// frame, erring with nothing made where a match fails (errRegExpLeafAgain)
// and with the stop where the runtime is stopped.
func (l *jitReplaceLeaf[_]) native(r *Runtime, this Value, args []Value) (Value, error) {
	s, rx, tv := this.String(), args[0], args[1].String()
	o := rx.Object()
	d := r.objRegExpData(o)
	re := d.re
	if r.stopped != nil {
		return Undefined, r.jitRxStopped(o, d, s)
	}
	sLenU, _, sFlags := r.heap.StringMeta(heap.Ref(s))
	sLen := int(sLenU)
	sASCII := sFlags&heap.StrFlagASCII != 0
	if sLen > literalSpanLimit/2 && re.Flags()&regexp.FlagGlobal != 0 && r.meter == nil {
		return replaceLong[struct{}](r, rx, s, tv, nil, l.dead, true)
	}
	var check func() error
	if (r.abort != nil || r.ctxDone != nil) && !re.NeverFails(sASCII) {
		check = r.checkInterruptInside
	}
	tvView, tvASCII := r.heap.StringFlatASCII(heap.Ref(tv))
	var tvLen int
	if tvASCII {
		tvLen = len(tvView)
	} else {
		tvView = r.strFlatView(tv)
		tvLen = r.strLen(tv)
	}
	spans := r.takeSpans()
	width := 2 * (re.GroupCount() + 1)
	var err error
	if re.Flags()&regexp.FlagGlobal != 0 {
		whole := width > 2 && tvLen <= sLen && strings.IndexByte(tvView, '$') < 0
		if whole {
			width = 2
		}
		spans, err = jitReplaceMatches[struct{}](r, o, d, s, spans, check, whole)
	} else {
		spans, err = jitReplaceMatch[struct{}](r, o, d, s, spans, check)
	}
	if err != nil {
		r.giveSpans(spans)
		if r.stopped != nil {
			return Undefined, r.stopped
		}
		return Undefined, r.leafAgain()
	}
	var v Value
	switch {
	case l.dead:
		v = deadReplaced[struct{}](r, rx, s, sLen, tv, tvLen, tvView, spans, width)
	case sASCII && tvASCII && strings.IndexByte(tvView, '$') < 0:
		v, err = replacedFlat[struct{}](r, s, tv, spans, width, len(spans)/width)
	default:
		v, err = jitReplacedTemplate[struct{}](r, re, s, tv, spans, width)
	}
	r.giveSpans(spans)
	return v, err
}

// jitReplaceMatches appends to spans the matches of s by o, global, d its
// data, as execMatchAll collects them for a replace -- lastIndex 0 first,
// each match from where the last ended, past an empty one by a unit, or a
// code point under u or v, a tick before each after the first -- but
// without exec's frame and without making an error: a match's or a tick's
// is given back as it is. lastIndex stays 0, where execMatchAll leaves it,
// and the legacy statics are the last match's. Where the runtime is found
// stopped -- by a tick, or by a match's check -- lastIndex and the statics
// are left as execMatchAll leaves them, those of the last match made, and
// the stop given back.
func jitReplaceMatches[_ any](r *Runtime, o Object, d *regexpData, s String, spans []int, check func() error, whole bool) ([]int, error) {
	re := d.re
	if err := r.setLastIndex(o, Int(0)); err != nil {
		return spans, err
	}
	first, next := len(spans), 0
	err := r.regexpLoopStop(false) // gcroot: a stop, which throws nothing, where lastIndex is written after it
	if err == nil && r.strASCII(s) {
		spans, next, err = regexp.MatchAllASCIIInto[struct{}](re, spans, r.strFlatView(s), check, r.tick, whole)
	} else if err == nil {
		unicode := re.Flags()&(regexp.FlagUnicode|regexp.FlagUnicodeSets) != 0
		spans, next, err = regexp.MatchAllInto[struct{}](re, spans, r.strCodeUnits(s), unicode, check, r.tick, whole)
	}
	if err != nil {
		if r.stopped == nil {
			return spans, err
		}
		if serr := r.setLastIndex(o, Int(next)); serr != nil {
			return spans, serr
		}
	}
	if len(spans) > first {
		spans = finishMatches[struct{}](r, d, s, spans, whole)
	}
	return spans, err
}

// jitReplaceMatch appends to spans the match of s by o, not global, d its
// data, as regexpMatch makes it -- from lastIndex, a number, where the
// RegExp is sticky, which it writes back, and otherwise from the start --
// but without making an error: a match's is given back as it is, nothing
// written.
func jitReplaceMatch[_ any](r *Runtime, o Object, d *regexpData, s String, spans []int, check func() error) ([]int, error) {
	re := d.re
	li, err := r.toLength(r.objValAt(o, 0))
	if err != nil {
		return spans, err
	}
	sticky := re.Flags()&regexp.FlagSticky != 0
	start := 0
	if sticky {
		start = int(min(li, maxStringLength+1))
	}
	var j subject
	j.enter(r, s)
	var caps []int
	if start <= j.len() {
		if re.Flags()&(regexp.FlagUnicode|regexp.FlagUnicodeSets) != 0 && j.inPair(start) {
			start--
		}
		if caps, err = j.match(re, r.legacyRegExp.spare(), start, check); err != nil {
			r.LeaveNoGC()
			return spans, err
		}
	}
	r.LeaveNoGC()
	if caps == nil {
		if sticky {
			err = r.setLastIndex(o, Int(0))
		}
		return spans, err
	}
	if sticky {
		if err := r.setLastIndex(o, Int(caps[1])); err != nil {
			return spans, err
		}
	}
	r.takeLegacyMatch(d.legacy(), s, caps)
	return append(spans, caps...), nil
}

// jitReplacedTemplate is the result of replacing the matches of s by re,
// spans of width each, by the template tv, as regExpReplaceIn writes it for
// the built-in exec's matches and a template that is no function -- where
// replacedFlat does not: a subject or a template not all ASCII, or a
// template with a $, expanded from its pieces (templatePieces) -- which
// the leaf's check has bounded shorter than a string's limit.
func jitReplacedTemplate[_ any](r *Runtime, re *regexp.Regexp, s, tv String, spans []int, width int) (Value, error) {
	count := len(spans) / width
	if count == 0 {
		return Str(s), nil
	}
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(Str(s).HeapValue())
	r.heap.PinValue(Str(tv).HeapValue())
	r.prepareBorrowSubject(s)
	r.prepareBorrowSubject(tv)
	gl := r.groupsLayoutOf(re)
	r.heap.CloseHandleScope(sc)

	sASCII := r.strASCII(s)
	tvASCII := r.strASCII(tv)
	tvEndsHigh := !tvASCII && r.strEndsHigh(tv)
	tvStartsLow := !tvASCII && r.strStartsLow(tv)
	sByteLen := r.strByteLen(s)

	r.EnterNoGC()
	var j subject
	j.borrow(r, s)
	size := j.len()
	template := r.strBorrowGo(tv)
	var pieces []templatePiece
	var pieceRoom [16]templatePiece
	if strings.IndexByte(template, '$') >= 0 {
		pieces = r.templatePieces(pieceRoom[:0], template, width/2-1, gl)
	}
	if pieces != nil && r.meter == nil {
		if buf, units, ok := replacedPiecesBuf(&j, spans, width, pieces, template, gl); ok {
			r.LeaveNoGC()
			return Str(r.replacedText(buf, units)), nil
		}
	}
	sb := r.newParts()
	if err := sb.Grow(sByteLen); err != nil {
		r.LeaveNoGC()
		return Undefined, err
	}
	next := 0
	for k := 0; k < count; k++ {
		caps := spans[k*width : (k+1)*width]
		if pieces != nil {
			sb.WriteString(j.slice(next, caps[0]))
			writeTemplate(&sb, &j, caps, pieces, template, gl)
			next = caps[1]
			continue
		}
		if position := caps[0]; position >= next {
			if sASCII {
				if position > next {
					sb.write(j.slice(next, position), false, false)
				}
				if len(template) != 0 {
					sb.write(template, tvEndsHigh, tvStartsLow)
				}
			} else {
				sb.WriteString(j.slice(next, position))
				sb.WriteString(template)
			}
			next = min(caps[1], size)
		}
	}
	if next < size {
		sb.WriteString(j.slice(next, size))
	}
	outStr := sb.String()
	r.LeaveNoGC()
	if err := sb.failed(); err != nil {
		return Undefined, err
	}
	if sASCII && tvASCII {
		return Str(r.newString(outStr)), nil
	}
	return r.builtString(outStr)
}

// jitReplaceLeafForm is jitLeafFormOf's form of the leaf's call st
// describes, of String.prototype.replace, fd its function's data, its
// operands from first, argc of them: replace's leaf -- the one that makes
// no string where nothing reads the result (abi.GoCallState's Unused) --
// kept in st for the calls after; nil for any other function, which has no
// leaf.
func jitReplaceLeafForm[_ any](r *Runtime, st *abi.GoCallState, fd *funcData, first, argc int, method bool) *jitLeafForm {
	o := Object(st.Leaf)
	if fd == nil || !method {
		return nil
	}
	if o == r.arrJoinFn {
		return jitArrayJoinLeafForm[struct{}](r, st, fd, first, argc)
	}
	if o != r.strReplaceFn {
		return jitRegExpStringLeafForm[struct{}](r, st, o, first, argc)
	}
	if argc < 2 {
		return nil
	}
	r.jitRegExpEnsure()
	l := &jitReplaceLeafs[0]
	if st.Unused {
		l = &jitReplaceLeafs[1]
	}
	form := &jitLeafForm{check: l.check, native: l.native, first: first, argc: argc, keep: st.Keep, method: true}
	if st.Give != 0 {
		// A RegExp literal the call made its first argument (RMarkLitArg),
		// from its pool: given back once the leaf has replaced with it,
		// which keeps nothing of it.
		form.give, form.giveArg = (*abi.ObjectPool)(*(*unsafe.Pointer)(unsafe.Pointer(&st.Give))), true
	}
	st.LeafForm = unsafe.Pointer(form)
	return form
}

// check is the leaf's check: this a string, the arguments a RegExp the
// built-in replaces directly (replaceDirect), its lastIndex a number, and a
// string whose replacements cannot make a string too long to be one. A
// global RegExp's lastIndex the replace does not read, but writes: the
// compiler takes a leaf's call to write no cell (ssa's allocOnly), so a
// string or an object there, which native code may have read before the
// call and read the pointer of again after it, is for the call with a frame
// to write over. A number written over a number changes no pointer.
func (l *jitReplaceLeaf[_]) check(r *Runtime, this Value, args []Value) bool {
	if r.Realm.rx == nil {
		r.jitRegExpEnsure()
	}
	if !this.IsString() || len(args) < 2 || !args[0].IsObject() || !args[1].IsString() {
		return false
	}
	if _, ok := r.replaceDirect(args[0]); !ok || !r.objValAt(args[0].Object(), 0).IsNumber() {
		return false
	}
	n, tv := int64(r.strLen(this.String())), args[1].String()
	per := int64(r.strLen(tv))
	if per > 0 {
		per += int64(strings.Count(r.strFlatView(tv), "$")) * n
	}
	return per <= maxStringLength && n+(n+1)*per <= maxStringLength
}

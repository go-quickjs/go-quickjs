//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "unsafe"

// A loop's string builder (internal/jit/ssa's stringBuilders): s += x, at
// each iteration, made by appends to one string (ssa.GoAppend) where
// nothing but those appends sees it in the loop, rather than a string an
// iteration. The string is the builder's while it is building
// (String.building): its tail, a flat string over a buffer with room,
// grows in place, and its length and ends with it. Nothing else holds it
// then -- the loop's code uses it only for its appends, and freezes it
// where it uses it after (ssa.OpFreeze) -- but native code itself, which
// may leave for Go at any exit with it in a slot, where Go freezes every
// builder (jitFreezeBuilders). An append to a string that is not building
// makes a builder of it and what is appended: one flat buffer of the two
// where their join is shorter than ropeThreshold, as concat makes so short
// a join flat, and otherwise a rope whose left side is the string, copied
// nowhere, so that a string a loop goes on building at each entry is not
// copied again at each.

// strJITBuilderMark marks String.ropes on a string owned by jitAppend so
// RoutineAppend and jitAppend recognize a loop builder in O(1) without
// scanning jitState.builders and never confuse it with strAppend's ropes
// (0..strAppendRopes-1), strPrefixMark (0x40), or strRooted (0x80).
const strJITBuilderMark = 0x20

// jitBuilder records a live building string for jitFreezeBuilders.
type jitBuilder struct {
	s, tail *String
}

// jitAppend is ssa.GoAppend's answer for s += x: s grown in place, if it is
// a builder, or a builder of the two; or false for what Go makes after an
// exit -- a string past the length limit, or a lone high surrogate at the
// join meeting a low one, which a join makes one code point of.
func (r *Runtime) jitAppend(s, x *String) (*String, bool) {
	if x.length == 0 {
		return s, true
	}
	if s.length+x.length > maxStringLength-64 {
		return nil, false
	}
	j := r.jit
	if s.building {
		if s.tailed && s.ropes == strJITBuilderMark {
			var t *strTail
			if s.left == nil {
				t = (*strTail)(unsafe.Pointer(s))
			} else {
				t = (*strTail)(s.aux)
			}
			// A flat ASCII builder with spare room keeps its backing address.
			// Its byte count is also its UTF-16 length.
			if &t.String == s && s.ascii && x.left == nil && len(x.s) == 1 && len(t.buf) < cap(t.buf) {
				n := len(t.buf) + 1
				t.buf = t.buf[:n]
				t.buf[n-1] = x.s[0]
				s.s = unsafe.String(unsafe.StringData(s.s), n)
				s.length = n
				j.appended++
				return s, true
			}
			if t.endsHigh && x.startsLow {
				return nil, false
			}
			text := x.Go()
			if len(text) > cap(t.buf)-len(t.buf) {
				t.buf = growStringBuffer(t.buf, text)
			} else {
				t.buf = append(t.buf, text...)
			}
			t.s = unsafe.String(unsafe.SliceData(t.buf), len(t.buf))
			t.length += x.length
			t.ascii = t.ascii && x.ascii
			t.endsHigh = x.endsHigh
			if s != &t.String {
				s.length += x.length
				s.ascii = s.ascii && x.ascii
				s.endsHigh = x.endsHigh
			}
			j.appended++
			return s, true
		}
		// Not one of this runtime's loop builders (e.g. from strAppend): as if frozen.
		s.building = false
	}
	if s.endsHigh && x.startsLow {
		return nil, false
	}
	xs := x.Go()
	head := ""
	if s.left == nil && len(s.s)+len(xs) < ropeThreshold {
		head = s.s
	}
	n := len(head) + len(xs)
	buf := make([]byte, n, max(32, 2*n))
	copy(buf[copy(buf, head):], xs)
	t := &strTail{
		String: String{
			s:         unsafe.String(unsafe.SliceData(buf), n),
			length:    x.length,
			ascii:     x.ascii,
			endsHigh:  x.endsHigh,
			startsLow: x.startsLow,
		},
		buf: buf,
	}
	b := &t.String
	switch {
	case head != "":
		// s begins the buffer: the builder is its tail alone.
		t.length, t.ascii, t.startsLow = s.length+x.length, s.ascii && x.ascii, s.startsLow
	case s.length != 0:
		b = &String{left: s, aux: unsafe.Pointer(&t.String), length: s.length + x.length, ascii: s.ascii && x.ascii,
			endsHigh: x.endsHigh, startsLow: s.startsLow}
	}
	b.building, b.tailed, b.ropes = true, true, strJITBuilderMark
	if len(j.builders) >= 64 {
		// The ones native code has frozen since Go last froze them all.
		kept := j.builders[:0]
		for _, x := range j.builders {
			if x.s.building {
				kept = append(kept, x)
			}
		}
		clear(j.builders[len(kept):])
		j.builders = kept
	}
	j.builders = append(j.builders, jitBuilder{s: b, tail: &t.String})
	return b, true
}

// jitFreezeBuilders freezes every building string: native code has left
// for Go, which may hold any of them now, in a frame.
func (r *Runtime) jitFreezeBuilders() {
	j := r.jit
	for i := range j.builders {
		j.builders[i].s.building = false
	}
	clear(j.builders)
	j.builders = j.builders[:0]
}

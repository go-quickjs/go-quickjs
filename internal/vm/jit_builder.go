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

// jitBuilderTail is a builder's tail with its first buffer in it: a short
// builder, of 32 bytes or fewer at its start, is one allocation, of Go's
// 112-byte size class, rather than its tail's and its buffer's. The tail is
// first, where native code's appends find it (s.aux, or s itself); once
// the builder outgrows the 40 bytes, growStringBuffer gives buf a buffer of
// its own, and what was written in the first stays as it was, for the
// strings already cut from it.
type jitBuilderTail struct {
	strTail
	_ [0]func()
	b [40]byte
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
	if s.length == 0 && !x.building {
		// '' + x is x: no builder before a second append needs one. A loop
		// that starts from '' and appends once -- most of Buble's, in
		// Web Tooling -- had made a builder at each entry, frozen unused,
		// where a copy of its first turn made by peeling had added the
		// two as Go does. A building x, another loop's, is no string to
		// share: its buffer grows in place.
		return x, true
	}
	if s.endsHigh && x.startsLow {
		return nil, false
	}
	if h := r.jitTest.builderMade; h != nil {
		h()
	}
	xs := x.Go()
	head := ""
	if s.left == nil && len(s.s)+len(xs) < ropeThreshold {
		head = s.s
	}
	n := len(head) + len(xs)
	var t *strTail
	if n <= 32 {
		bt := new(jitBuilderTail)
		copy(bt.b[copy(bt.b[:], head):], xs)
		bt.buf = bt.b[:n:len(bt.b)]
		bt.s = unsafe.String(&bt.b[0], n)
		bt.length = x.length
		bt.ascii = x.ascii
		bt.endsHigh = x.endsHigh
		bt.startsLow = x.startsLow
		t = &bt.strTail
	} else {
		buf := make([]byte, n, max(64, 2*n))
		copy(buf[copy(buf, head):], xs)
		t = &strTail{
			String: String{
				s:         unsafe.String(unsafe.SliceData(buf), n),
				length:    x.length,
				ascii:     x.ascii,
				endsHigh:  x.endsHigh,
				startsLow: x.startsLow,
			},
			buf: buf,
		}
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
	if len(j.builders) >= max(64, j.buildersFull) {
		// The ones native code has frozen since Go last froze them all are
		// let go of, once the list is twice what the last look kept:
		// looked through at each new one past 64, a loop that built 300
		// strings looked at some 300 for each.
		kept := j.builders[:0]
		for _, s := range j.builders {
			if s.building {
				kept = append(kept, s)
			}
		}
		clear(j.builders[len(kept):])
		j.builders, j.buildersFull = kept, 2*len(kept)
	}
	j.builders = append(j.builders, b)
	return b, true
}

// jitFreezeBuilders freezes every building string: native code has left
// for Go, which may hold any of them now, in a frame.
func (r *Runtime) jitFreezeBuilders() {
	j := r.jit
	for _, s := range j.builders {
		s.building = false
	}
	clear(j.builders)
	j.builders, j.buildersFull = j.builders[:0], 0
}

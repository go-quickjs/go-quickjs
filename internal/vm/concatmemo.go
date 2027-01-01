package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jsnum"
)

// concatMemo holds short engine-heap strings that joins made, by their text,
// so that a join making the same text again returns the string it made before.
type concatMemo struct {
	slots      [concatMemoSlots]String
	recent     joinRecent
	recentGate memoGate
	seen, hits uint32
	off        uint32
}

// joinRecent remembers a short join's pieces by their Ref/length.
type joinRecent struct {
	s    String
	refs [4]String
	lens [4]uint8
	n    uint8
}

const (
	concatMemoSlots  = 256
	concatMemoJudged = 4096
	concatMemoOff    = 65536
)

func (r *Runtime) joinMemoized(parts []Value) String {
	m := r.concatMemo
	if r.meter != nil {
		return r.joinValues(parts)
	}
	if m == nil {
		m = new(concatMemo)
		r.concatMemo = m
	} else if m.off != 0 {
		m.off--
		return r.joinValues(parts)
	}
	if m.recentGate.skip == 0 {
		if s := m.recent.find(r, parts); s != 0 {
			m.recentGate.hits++
			m.seen++
			m.hits++
			return s
		}
		m.recentGate.miss()
	} else {
		m.recentGate.skip--
	}
	size, prevHigh := 0, false
	for _, p := range parts {
		if !p.IsString() {
			size += 24
			prevHigh = false
			continue
		}
		s := p.stringUnsafe()
		uLen, bLen, flags := r.heap.StringMeta(heap.Ref(s))
		if uLen == 0 {
			continue
		}
		if prevHigh && flags&heap.StrFlagStartsLow != 0 {
			return r.joinValues(parts)
		}
		size += int(bLen)
		prevHigh = flags&heap.StrFlagEndsHigh != 0
	}
	if size > 72 || len(parts) == 0 {
		return r.joinValues(parts)
	}
	s := r.joinMemoShort(parts, m)
	if m.recentGate.skip == 0 && m.off == 0 {
		m.recent.keep(r, parts, s)
	}
	return s
}

func (c *joinRecent) find(r *Runtime, parts []Value) String {
	if len(parts) != int(c.n) || c.s == 0 {
		return 0
	}
	out := r.strFlatView(c.s)
	off := 0
	for i, p := range parts {
		if !p.IsString() {
			return 0
		}
		s := p.stringUnsafe()
		if s != c.refs[i] {
			return 0
		}
		_, bLen, flags := r.heap.StringMeta(heap.Ref(s))
		if flags&(heap.StrFlagASCII|heap.StrFlagBuilding) != heap.StrFlagASCII || bLen != uint32(c.lens[i]) {
			return 0
		}
		n := int(bLen)
		if off+n > len(out) || r.strFlatView(s) != out[off:off+n] {
			return 0
		}
		off += n
	}
	if off != len(out) {
		return 0
	}
	return c.s
}

func (c *joinRecent) keep(r *Runtime, parts []Value, out String) {
	if len(parts) == 0 || len(parts) > len(c.refs) || !r.strASCII(out) {
		return
	}
	var next joinRecent
	for i, p := range parts {
		if !p.IsString() {
			return
		}
		s := p.stringUnsafe()
		_, bLen, flags := r.heap.StringMeta(heap.Ref(s))
		if flags&(heap.StrFlagASCII|heap.StrFlagBuilding) != heap.StrFlagASCII || bLen > 255 {
			return
		}
		next.refs[i] = s
		next.lens[i] = uint8(bLen)
	}
	next.n, next.s = uint8(len(parts)), out
	*c = next
}

func (r *Runtime) joinMemoShort(parts []Value, m *concatMemo) String {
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
		uLen, _, flags := r.heap.StringMeta(heap.Ref(s))
		if len(b) == 0 {
			startsLow = flags&heap.StrFlagStartsLow != 0
		}
		if uLen != 0 {
			endsHigh = flags&heap.StrFlagEndsHigh != 0
		}
		b = append(b, r.strFlatView(s)...)
		units += int(uLen)
		ascii = ascii && flags&heap.StrFlagASCII != 0
	}
	if units == 0 {
		return r.emptyStr()
	}
	s, at := m.find(r, b)
	if s != 0 {
		uLen, _, flags := r.heap.StringMeta(heap.Ref(s))
		if int(uLen) == units && (flags&heap.StrFlagASCII != 0) == ascii &&
			(flags&heap.StrFlagStartsLow != 0) == startsLow && (flags&heap.StrFlagEndsHigh != 0) == endsHigh {
			return s
		}
	}
	var out String
	if ascii {
		out = r.asciiString(b)
	} else {
		var flags uint16
		if endsHigh {
			flags |= heap.StrFlagEndsHigh
		}
		if startsLow {
			flags |= heap.StrFlagStartsLow
		}
		var room []byte
		out, room = r.newFlatUTF8(len(b), units, flags)
		copy(room, b)
	}
	m.keep(at, out)
	return out
}

func (m *concatMemo) find(r *Runtime, b []byte) (String, uint32) {
	at := uint32(memoHash(unsafe.String(unsafe.SliceData(b), len(b)))) & (concatMemoSlots - 1)
	m.seen++
	if s := m.slots[at]; s != 0 {
		if view, ok := r.heap.StringFlatView(heap.Ref(s)); ok && view == string(b) {
			m.hits++
			return s, at
		}
	}
	if m.seen >= concatMemoJudged {
		if m.hits < m.seen/8 {
			m.off = concatMemoOff
			clear(m.slots[:])
			m.recent = joinRecent{}
		}
		m.seen, m.hits = 0, 0
	}
	return 0, at
}

func (m *concatMemo) keep(at uint32, s String) {
	if m.off == 0 {
		m.slots[at] = s
	}
}

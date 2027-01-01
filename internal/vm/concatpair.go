package vm

import (
	"encoding/binary"
	"math/bits"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// pairMemo caches short flat ASCII concatenations in Runtime.heap.
type pairMemo struct {
	tags       [pairMemoSets][pairMemoWays]uint16
	strs       [pairMemoSets][pairMemoWays]String
	recent     [2]pairRecent
	recentNext uint32
	gate       memoGate
	recentGate memoGate

	repeatGate memoGate
	repeats    [8]String
	periods    [8]uint8
}

type pairRecent struct {
	a, b, s String
}

const (
	pairMemoBits  = 7
	pairMemoSets  = 1 << pairMemoBits
	pairMemoWays  = 4
	pairMemoAfter = 1024
)

type memoGate struct {
	hits, misses, skip uint32
}

const (
	memoWindow = 1024
	memoRate   = 8
	memoSkip   = 1 << 16
)

func (g *memoGate) miss() {
	if g.misses++; g.misses == memoWindow {
		g.check()
	}
}

//go:noinline
func (g *memoGate) check() {
	if uint64(g.hits)*(memoRate-1) < uint64(g.misses) {
		g.skip = memoSkip
	}
	g.hits, g.misses = 0, 0
}

func (r *Runtime) concatShort(a, b String) String {
	if r.meter == nil && a != 0 && b != 0 {
		al, ab, af := r.heap.StringMeta(heap.Ref(a))
		bl, bb, bf := r.heap.StringMeta(heap.Ref(b))
		if af&heap.StrFlagASCII != 0 && bf&heap.StrFlagASCII != 0 && al != 0 && bl != 0 && int(ab+bb) < ropeThreshold {
			if m := r.concats; m != nil {
				if m.gate.skip == 0 {
					return m.concat(r, a, b)
				}
				m.gate.skip--
			} else if r.concatCount < pairMemoAfter {
				r.concatCount++
			} else {
				r.concats = new(pairMemo)
				return r.concats.concat(r, a, b)
			}
		}
	}
	return r.strConcat(a, b)
}

func (m *pairMemo) concat(r *Runtime, a, b String) String {
	if g := &m.recentGate; g.skip == 0 {
		for i := range m.recent {
			c := &m.recent[i]
			if c.a == a && c.b == b && c.s != 0 {
				g.hits++
				m.gate.hits++
				return c.s
			}
		}
		g.miss()
	} else {
		g.skip--
	}
	as := r.strFlatView(a)
	bs := r.strFlatView(b)
	n := len(as) + len(bs)
	var t [ropeThreshold]byte
	copy(t[copy(t[:], as):], bs)
	h := concatHash(&t, n)
	set, tag := h>>(64-pairMemoBits), uint16(h>>16)
	for i, s := range &m.strs[set] {
		if m.tags[set][i] == tag && s != 0 {
			if view, ok := r.heap.StringFlatView(heap.Ref(s)); ok && view == string(t[:n]) {
				m.gate.hits++
				m.keepRecent(a, b, s)
				return s
			}
		}
	}
	s := r.asciiString(t[:n])
	i := m.gate.misses % pairMemoWays
	m.tags[set][i], m.strs[set][i] = tag, s
	m.gate.miss()
	m.keepRecent(a, b, s)
	return s
}

func (m *pairMemo) keepRecent(a, b, s String) {
	if m.recentGate.skip != 0 {
		return
	}
	c := &m.recent[m.recentNext&1]
	m.recentNext++
	*c = pairRecent{a: a, b: b, s: s}
}

func concatHash(t *[ropeThreshold]byte, n int) uint64 {
	h := memoSalt ^ uint64(n)
	for i := 0; i < n; i += 8 {
		h = (h ^ binary.LittleEndian.Uint64(t[i&(ropeThreshold-8):])) * 0x9e3779b97f4a7c15
	}
	h ^= h >> 29
	h *= 0xbf58476d1ce4e5b9
	return h ^ h>>32
}

const memoSalt = 0x5851f42d4c957f2d

func memoHash(s string) uint64 {
	h := memoSalt ^ uint64(len(s))
	for ; len(s) >= 8; s = s[8:] {
		h = (h ^ load64(s)) * 0x9e3779b97f4a7c15
	}
	if len(s) != 0 {
		var w uint64
		for i := 0; i < len(s); i++ {
			w |= uint64(s[i]) << (8 * i)
		}
		h = (h ^ w) * 0x9e3779b97f4a7c15
	}
	h ^= h >> 29
	h *= 0xbf58476d1ce4e5b9
	return h ^ h>>32
}

func repeatMemoized[_ any](r *Runtime, s String, n int) String {
	// A short text is its string's first word: hashed and compared as one,
	// where a view of it took a turn of a loop a byte and a call.
	word, short := r.refs.FlatASCIIWord(heap.Ref(s))
	var g string
	var joins bool
	size := short * n
	if uint(short-1) < 8 {
		word = firstBytes(word, short)
	} else {
		short = 0
		if g = r.refs.FlatASCII(heap.Ref(s)); g == "" {
			g, joins = r.strFlatView(s), r.strEndsHigh(s) && r.strStartsLow(s)
		}
		size = len(g) * n
	}
	m := r.concats
	if size >= ropeThreshold || joins || r.meter != nil || m == nil || m.repeatGate.skip > 0 {
		if m = r.repeatMemo(size, joins); m == nil {
			if short != 0 {
				g = r.refs.FlatASCII(heap.Ref(s))
			}
			return r.repeatFlatString(s, g, n)
		}
	}
	var at int
	if short != 0 {
		at = (n + int(memoHashWord(word, short))) & (len(m.repeats) - 1)
		if out := m.repeats[at]; out != 0 && int(m.periods[at]) == short {
			if w, k := r.refs.FlatASCIIWord(heap.Ref(out)); k == size && firstBytes(w, short) == word {
				m.repeatGate.hits++
				return out
			}
		}
		g = r.refs.FlatASCII(heap.Ref(s))
	} else {
		at = (n + int(memoHash(g))) & (len(m.repeats) - 1)
		if out := m.repeats[at]; out != 0 {
			if view := r.refs.FlatText(heap.Ref(out)); len(view) == size && int(m.periods[at]) == len(g) && view[:len(g)] == g {
				m.repeatGate.hits++
				return out
			}
		}
	}
	m.repeatGate.miss()
	out := r.repeatFlatString(s, g, n)
	m.repeats[at], m.periods[at] = out, uint8(len(g))
	return out
}

// repeatMemo is the memo a repeat of size bytes is looked for in, or nil
// where it is made anew: where it is long, joins surrogates at its seams or
// is metered, before the runtime has made pairMemoAfter such strings, and
// while the memo's hits do not pay for it.
//
//go:noinline
func (r *Runtime) repeatMemo(size int, joins bool) *pairMemo {
	if size >= ropeThreshold || joins || r.meter != nil {
		return nil
	}
	m := r.concats
	if m == nil {
		if r.concatCount < pairMemoAfter {
			r.concatCount++
			return nil
		}
		m = new(pairMemo)
		r.concats = m
	}
	if m.repeatGate.skip > 0 {
		m.repeatGate.skip--
		return nil
	}
	return m
}

// firstBytes is the first n bytes, 1 to 8, of the text whose first eight
// bytes in memory are word (heap.Refs' FlatASCIIWord), as memoHash reads
// them: the first in the low byte.
func firstBytes(word uint64, n int) uint64 {
	if heap.BigEndian {
		word = bits.ReverseBytes64(word)
	}
	past := uint(64-8*n) & 63
	return word << past >> past
}

// memoHashWord is memoHash of the text of n bytes, 1 to 8, that word is
// (firstBytes).
func memoHashWord(word uint64, n int) uint64 {
	h := (memoSalt ^ uint64(n) ^ word) * 0x9e3779b97f4a7c15
	h ^= h >> 29
	h *= 0xbf58476d1ce4e5b9
	return h ^ h>>32
}

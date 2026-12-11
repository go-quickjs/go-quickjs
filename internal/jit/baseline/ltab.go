//go:build amd64 || arm64

package baseline

import "github.com/go-quickjs/go-quickjs/internal/jit/zone"

// An ltab is a compile's table of labels by key, in place of a map: open
// addressing over slots that a generation marks as the compile's, so that
// a compile empties it by counting its generation on (reset) rather than
// clearing it, and a lookup is a few compares, not the runtime's map code
// -- a compile touches less code and data. Its slots are a zone's the
// compiler keeps from one compile to the next (Compiler's tz), which the
// table's growth past a function larger than any before takes from: no
// memory of the Go heap. The caller gives each key's hash.
type ltab[K comparable] struct {
	slots []lslot[K]
	gen   uint32
	n     int
	z     *zone.Zone
}

type lslot[K comparable] struct {
	key K
	h   uint32
	gen uint32
	l   Label
}

// reset empties t, whose slots, as it grows, are z's.
func (t *ltab[K]) reset(z *zone.Zone) {
	t.z = z
	t.gen++
	t.n = 0
	if t.gen == 0 {
		// The generation wrapped: every slot cleared, once in 2**32.
		clear(t.slots)
		t.gen = 1
	}
}

// get is the label of k, of hash h, and whether t has it.
func (t *ltab[K]) get(k K, h uint32) (Label, bool) {
	if len(t.slots) == 0 {
		return -1, false
	}
	mask := uint32(len(t.slots) - 1)
	for i := h & mask; ; i = (i + 1) & mask {
		s := &t.slots[i]
		if s.gen != t.gen {
			return -1, false
		}
		if s.h == h && s.key == k {
			return s.l, true
		}
	}
}

// put gives k, of hash h, which t has not, the label l.
func (t *ltab[K]) put(k K, h uint32, l Label) {
	if 2*(t.n+1) > len(t.slots) {
		t.grow()
	}
	t.place(lslot[K]{k, h, t.gen, l})
	t.n++
}

// place puts s in its first free slot from its hash's.
func (t *ltab[K]) place(s lslot[K]) {
	mask := uint32(len(t.slots) - 1)
	i := s.h & mask
	for t.slots[i].gen == t.gen {
		i = (i + 1) & mask
	}
	t.slots[i] = s
}

// grow doubles t's slots, from its zone, its entries placed again.
func (t *ltab[K]) grow() {
	old := t.slots
	n := max(64, 2*len(old))
	t.slots = zone.Alloc[lslot[K]](t.z, n)[:n]
	clear(t.slots)
	if t.gen == 0 {
		t.gen = 1
	}
	for _, s := range old {
		if s.gen == t.gen {
			t.place(s)
		}
	}
}

// hash64 is a hash of v, for an ltab.
func hash64(v uint64) uint32 {
	v *= 0x9E3779B97F4A7C15
	return uint32(v >> 32)
}

// descTab is an ltab keyed by three uint64 words (a packed write-back
// descriptor): comparing the three words directly avoids memeqbody and a
// generated array equality function.
type descTab struct {
	_     [0]func()
	slots []descSlot
	gen   uint32
	n     int
	z     *zone.Zone
}

type descSlot struct {
	_          [0]func()
	w0, w1, w2 uint64
	h          uint32
	gen        uint32
	l          Label
}

func (t *descTab) reset(z *zone.Zone) {
	t.z = z
	t.gen++
	t.n = 0
	if t.gen == 0 {
		clear(t.slots)
		t.gen = 1
	}
}

func (t *descTab) get(w0, w1, w2 uint64, h uint32) (Label, bool) {
	if len(t.slots) == 0 {
		return -1, false
	}
	mask := uint32(len(t.slots) - 1)
	for i := h & mask; ; i = (i + 1) & mask {
		s := &t.slots[i]
		if s.gen != t.gen {
			return -1, false
		}
		if s.h == h && s.w0 == w0 && s.w1 == w1 && s.w2 == w2 {
			return s.l, true
		}
	}
}

func (t *descTab) put(w0, w1, w2 uint64, h uint32, l Label) {
	if 2*(t.n+1) > len(t.slots) {
		t.grow()
	}
	t.place(descSlot{w0: w0, w1: w1, w2: w2, h: h, gen: t.gen, l: l})
	t.n++
}

func (t *descTab) place(s descSlot) {
	mask := uint32(len(t.slots) - 1)
	i := s.h & mask
	for t.slots[i].gen == t.gen {
		i = (i + 1) & mask
	}
	t.slots[i] = s
}

func (t *descTab) grow() {
	old := t.slots
	n := max(64, 2*len(old))
	t.slots = zone.Alloc[descSlot](t.z, n)[:n]
	clear(t.slots)
	if t.gen == 0 {
		t.gen = 1
	}
	for _, s := range old {
		if s.gen == t.gen {
			t.place(s)
		}
	}
}

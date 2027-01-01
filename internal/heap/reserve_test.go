package heap

import (
	"errors"
	"testing"
)

// smallCage is a heap of n bytes of cage.
func smallCage(t *testing.T, n uint64) *Heap {
	t.Helper()
	h, err := New(Config{Hooks: &ReserveHooks{MaxCageBytes: n}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

// TestReserveOpensOnce holds that the allocation that finds the cage full is
// served from its reserve, the heap spent and a collection due; that a major
// that frees what was held closes the reserve again; and that the reserve's
// end is told to OnExhausted, before the allocation returns.
func TestReserveOpensOnce(t *testing.T) {
	t.Parallel()
	for _, big := range []bool{false, true} {
		h := smallCage(t, 64<<20)
		told := 0
		h.OnExhausted = func() { told++ }
		n := uint32(100)
		if big {
			n = 20000
		}
		fill := func() (held uint64, err error) {
			for !h.Spent() {
				if _, err = h.AllocValueArray(KindValueArray, n); err != nil {
					return held, err
				}
				held += uint64(n) * ValueSize
			}
			return held, nil
		}
		for round := range 3 {
			held, err := fill()
			if err != nil || told != 0 {
				t.Fatalf("big %v, round %d: the allocation that opens the reserve: %v, told %d times", big, round, err, told)
			}
			if held < 40<<20 {
				t.Fatalf("big %v, round %d: spent with %d bytes held of 64 MiB", big, round, held)
			}
			if !h.gcDue {
				t.Fatalf("big %v, round %d: no collection is due", big, round)
			}
			h.CollectMajor() // nothing names what was made
			if h.Spent() {
				t.Fatalf("big %v, round %d: still spent once all is freed: %d free", big, round, h.cage.free())
			}
		}
		if _, err := fill(); err != nil {
			t.Fatal(err)
		}
		served := uint64(0)
		for {
			if _, err := h.AllocValueArray(KindValueArray, n); err != nil {
				if !errors.Is(err, ErrMemoryLimit) || told == 0 || !h.Exhausted() {
					t.Fatalf("big %v: the reserve's end: %v, told %d times, Exhausted %v", big, err, told, h.Exhausted())
				}
				break
			}
			served += uint64(n) * ValueSize
		}
		if served < 5<<20 {
			t.Errorf("big %v: the reserve served %d bytes", big, served)
		}
	}
}

// TestCageFreeAccounting holds that what the cage reckons free is what its
// lists hold, as spans are taken, split, given back and joined.
func TestCageFreeAccounting(t *testing.T) {
	t.Parallel()
	h := smallCage(t, 64<<20)
	whole := h.cage.free()
	type span struct {
		ref Ref
		mem []byte
		raw []byte
	}
	var spans []span
	for i := range 40 {
		ref, mem, raw, err := h.cage.allocLOSSpan(uint64(1+i%7)<<16, true)
		if err != nil {
			t.Fatal(err)
		}
		spans = append(spans, span{ref, mem, raw})
	}
	for _, step := range []int{3, 2, 1} {
		for i := 0; i < len(spans); i += step {
			if s := spans[i]; s.mem != nil {
				h.cage.freeLOSSpan(s.ref, s.mem, s.raw, 0)
				spans[i].mem = nil
			}
		}
		var held uint64
		for _, s := range spans {
			held += uint64(len(s.mem))
		}
		if got := h.cage.free(); got != whole-held {
			t.Fatalf("%d bytes free with %d held of %d", got, held, whole)
		}
	}
}

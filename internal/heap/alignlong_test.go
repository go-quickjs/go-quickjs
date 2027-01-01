package heap

import "testing"

// TestLongBytesBeginALine: the bytes of a long flat string or raw array begin a
// cache line, wherever the cursor is and whether they are allocated at it, in
// the overflow block or in a new one, and what lies before them is still found
// by a walk over the objects.
func TestLongBytesBeginALine(t *testing.T) {
	t.Parallel()
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	must := func(ref Ref, err error) Ref {
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	var kept []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range kept {
			v.VisitRef(r)
		}
	}
	sizes := map[Ref]uint64{}
	aligned, all := 0, 0
	for i := range 6000 {
		n := longAligned + i*37%3000
		var ref Ref
		data := uintptr(StringHdrSize)
		switch i % 3 {
		case 0:
			ref = must(h.AllocFlatASCIIString(string(make([]byte, n))))
		case 1:
			ref = must(h.AllocRawArray(uint32(n)))
		case 2:
			var err error
			if ref, _, err = h.AllocFlatUTF8Bytes(n, uint32(n), 0); err != nil {
				t.Fatal(err)
			}
			data = FlatUTF8DataOffset
		}
		if all++; (h.cage.addrOf(ref)+data)&63 == 0 {
			aligned++
		}
		sizes[ref] = h.AllocSize(ref)
		small := must(h.AllocFlatASCIIString("a string of this and that"[:i%25]))
		sizes[small] = h.AllocSize(small)
		if i%7 == 0 {
			kept = append(kept, ref, small)
		}
		if i%500 == 499 {
			found := 0
			h.reconcileConsumed()
			for _, span := range h.spans.fresh {
				h.eachObject(span, func(ref Ref, size uint64) {
					if want, ok := sizes[ref]; !ok || size != want {
						t.Fatalf("an object of %d bytes at %#x, where there is one of %d", size, ref, want)
					}
					found++
				})
			}
			if h.spans.fresh != nil && found != len(sizes) {
				t.Fatalf("%d objects are found, want %d", found, len(sizes))
			}
			h.CollectMinor()
			h.VerifyHeap()
			clear(sizes)
		}
	}
	// One in an end of a hole that has no more room than for itself lies as it
	// can.
	if aligned < all*9/10 {
		t.Errorf("%d of %d begin a line, want nine in ten", aligned, all)
	}
}

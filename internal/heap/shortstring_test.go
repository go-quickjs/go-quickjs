package heap

import (
	"bytes"
	"testing"
	"unsafe"
)

// TestStringsAtTheCursorsEnd: a flat ASCII string that has just the room it
// needs before the cursor's limit, a word less or a word more, short, long
// enough for its bytes to begin a line (512 bytes in all) and one word either
// side of that, has the header any other has, its length and its bytes, and
// touches no neighbour.
func TestStringsAtTheCursorsEnd(t *testing.T) {
	t.Parallel()
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	type kept struct {
		ref  Ref
		fill byte
		n    int
	}
	var all []kept
	h.TraceRoots = func(v *Visitor) {
		for _, k := range all {
			v.VisitRef(k.ref)
		}
	}
	text := func(ref Ref, n int) []byte {
		return unsafe.Slice((*byte)(unsafe.Add(h.cage.ptrAt(ref), StringHdrSize)), n)
	}
	// The header's word as the way that is not the cursor's writes it.
	old, err := h.allocDynamicNoZero(StringHdrSize+8, KindFlatASCIIString)
	if err != nil {
		t.Fatal(err)
	}
	oldHdr := (*StringHeader)(h.cage.ptrAt(old))
	oldHdr.Aux16, oldHdr.Aux32, oldHdr.Length, oldHdr.ByteLen = StrFlagASCII, 0, 8, 8
	word := func(ref Ref) uint64 { return *(*uint64)(h.cage.ptrAt(ref)) }
	want := word(old)
	alloc := func(n int) Ref {
		ref, buf, err := h.AllocFlatASCIIBytes(n)
		if err != nil {
			t.Fatal(err)
		}
		if len(buf) != n || cap(buf) != n {
			t.Fatalf("a string of %d bytes has room for %d, and %d", n, len(buf), cap(buf))
		}
		k := kept{ref, byte('a' + len(all)%26), n}
		for i := range buf {
			buf[i] = k.fill
		}
		all = append(all, k)
		return ref
	}
	const edge = longAligned - StringHdrSize
	atCursor, elsewhere := 0, 0
	for _, n := range []int{1, 7, 8, 9, 24, 200, edge - 9, edge - 8, edge - 7, edge - 1, edge, edge + 1, edge + 8, edge + 9, 2000} {
		size := uintptr(alignUp64(uint64(StringHdrSize+n), 8))
		for _, room := range []uintptr{size - 8, size, size + 8} {
			// Objects before it until just so much room is left.
			for {
				left := h.limit - h.cursor
				if left == room {
					break
				}
				fill := uintptr(HeaderSize)
				if left > room+2*HeaderSize {
					fill = min(left-room, 4096)
					if rest := left - room - fill; rest != 0 && rest < HeaderSize {
						fill -= HeaderSize
					}
				}
				if _, err := h.AllocImmix(uint64(fill), KindRawArray); err != nil {
					t.Fatal(err)
				}
			}
			at := h.cage.refOf(h.cursor)
			ref := alloc(n)
			switch {
			case ref == at && room >= size:
				atCursor++
			case ref == at:
				t.Fatalf("%d bytes at the cursor, %d of the room it has", size, room)
			case size < longAligned && room >= size:
				t.Errorf("%d bytes are not at the cursor, which had room for %d", size, room)
			default:
				elsewhere++
			}
			alloc(5) // its neighbour, written after it
			hdr := (*StringHeader)(h.cage.ptrAt(ref))
			if word(ref) != want || hdr.Kind != KindFlatASCIIString || hdr.Aux16 != StrFlagASCII ||
				hdr.Length != uint32(n) || hdr.ByteLen != uint32(n) || h.AllocSize(ref) != uint64(size) {
				t.Errorf("%d bytes with room for %d: header %+v, %d bytes allocated", n, room, *hdr, h.AllocSize(ref))
			}
		}
	}
	if atCursor == 0 || elsewhere == 0 {
		t.Errorf("%d at the cursor, %d elsewhere, want some of both", atCursor, elsewhere)
	}
	check := func(when string) {
		for _, k := range all {
			if got := text(k.ref, k.n); !bytes.Equal(got, bytes.Repeat([]byte{k.fill}, k.n)) {
				t.Fatalf("%s: a string of %d bytes of %c is %q", when, k.n, k.fill, got)
			}
		}
	}
	check("as written")
	h.CollectMinor()
	h.VerifyHeap()
	check("after a minor collection")
}

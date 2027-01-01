package heap

import (
	"math/bits"
	"testing"
	"unsafe"
)

// Headers written a word at a time are what their fields say, on a machine of
// either byte order.
func TestHeaderWords(t *testing.T) {
	t.Parallel()
	word := func(p unsafe.Pointer) uint64 { return *(*uint64)(p) }
	h := Header{Kind: KindSliceString, Flags: ColorYoung | FlagLogged, Aux16: 0x1234, Aux32: 0x56789abc}
	if got, want := youngWord(h.Kind, h.Aux16, h.Aux32), word(unsafe.Pointer(&h)); got != want {
		t.Errorf("youngWord is %#x, the header %#x", got, want)
	}
	o := ObjectHeader{Vals: 0x12345678, InlineCap: 0x9a}
	if got, want := valsWord(o.Vals, o.InlineCap), word(unsafe.Pointer(&o.Vals)); got != want {
		t.Errorf("valsWord is %#x, the fields %#x", got, want)
	}
	s := StringHeader{Length: 0x12345678, ByteLen: 0x9abcdef0}
	if got, want := pairWord(s.Length, s.ByteLen), word(unsafe.Pointer(&s.Length)); got != want {
		t.Errorf("pairWord is %#x, the fields %#x", got, want)
	}
	hp, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer hp.Close()
	const w = 0x123456789abcdef0
	ref, err := hp.AllocHeapBigIntWord(false, w)
	if err != nil {
		t.Fatal(err)
	}
	_, words := hp.HeapBigIntUintParts(ref)
	var got uint64
	for i, x := range words {
		got |= uint64(x) << (i * bits.UintSize)
	}
	if got != w || hp.HeapBigInt(ref).Word() != w {
		t.Errorf("a BigInt of %#x has the words %#x, and Word is %#x", uint64(w), words, hp.HeapBigInt(ref).Word())
	}
}

// TestPoisonIsNoHeader holds that memory overwritten as dead reads as the
// header of a young object of no kind of string, whatever the byte order.
func TestPoisonIsNoHeader(t *testing.T) {
	t.Parallel()
	w := poisonWord()
	h := (*Header)(unsafe.Pointer(&w))
	if h.Flags&ColorMask != ColorYoung {
		t.Errorf("the poison's flags are %#x: a color other than a young object's", h.Flags)
	}
	if h.Kind == KindFlatASCIIString || h.Kind == KindFlatUTF8String {
		t.Errorf("the poison's kind is %d, a flat string's", h.Kind)
	}
}

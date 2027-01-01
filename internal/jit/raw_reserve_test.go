//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || (darwin && arm64) || (linux && arm64))

package jit

import (
	"errors"
	"os"
	"testing"
	"unsafe"
)

// Code made in a reservation runs where it was made, no copy of it
// placed; code placed the usual way while the reservation is open goes on
// a page past it, so that sealing that code seals no page the reservation
// is still writing; and the reservation's code is released as a batch's.
func TestReserveApart(t *testing.T) {
	t.Parallel()
	if !Supported() {
		t.Skip("no native code")
	}
	a := NewArena()
	r, err := a.ReserveApart(64 << 10)
	if writeWindows {
		if !errors.Is(err, ErrNoReservation) {
			t.Fatalf("a reservation where code is written in a window: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	// No code has been placed, but the reservation owns the range.
	a.ReleaseEmpty()
	if a.Ranges() == 0 {
		t.Fatal("lost the range of an open reservation")
	}
	page := uintptr(os.Getpagesize())
	var codes [][]byte
	var made []uintptr
	var other []*RawCode
	for i := range 6 {
		if !r.Start() {
			t.Fatalf("code %d: no room", i)
		}
		at := len(r.B)
		r.B = append(r.B, storeCode(uint32(10+i), 100+i*900)...)
		codes = append(codes, r.B[at:])
		made = append(made, uintptr(unsafe.Pointer(&r.B[at])))
		if !r.Holds(codes[i]) {
			t.Fatalf("code %d made in the reservation is not held", i)
		}
		// Placed while the reservation is written, and sealed: past its
		// pages, or the next code's write would fault.
		o, err := PlaceRaw(a, storeCode(uint32(100+i), 30))
		if err != nil {
			t.Fatal(err)
		}
		if b, end := o.Base(), uintptr(unsafe.Pointer(unsafe.SliceData(r.room)))+uintptr(len(r.room)); b < (end+page-1)/page*page && b+uintptr(o.Size()) > uintptr(unsafe.Pointer(unsafe.SliceData(r.room))) {
			t.Fatalf("code placed at %#x, on a page of the reservation's, which ends at %#x", b, end)
		}
		other = append(other, o)
	}
	if r.Holds(storeCode(1, 10)) {
		t.Fatal("code made elsewhere is held")
	}
	raws, err := r.Place(codes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Place(codes); err == nil {
		t.Fatal("a reservation placed twice")
	}
	for i, c := range raws {
		if c.Base() != made[i] {
			t.Fatalf("code %d runs at %#x, made at %#x", i, c.Base(), made[i])
		}
		var ctx uint64
		c.Enter(unsafe.Pointer(&ctx))
		if ctx != uint64(10+i) {
			t.Fatalf("code %d stored %d", i, ctx)
		}
	}
	for i, o := range other {
		var ctx uint64
		o.Enter(unsafe.Pointer(&ctx))
		if ctx != uint64(100+i) {
			t.Fatalf("code %d placed the usual way stored %d", i, ctx)
		}
	}
	for _, c := range append(raws, other...) {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(a.chunks); n != 0 {
		t.Fatalf("%d chunks mapped with all their code closed", n)
	}
}

// A reservation cancelled, or placed with code it does not hold, gives
// its room back: a chunk mapped for it is unmapped, and the arena places
// code where it would have.
func TestReserveApartCancel(t *testing.T) {
	t.Parallel()
	if !Supported() {
		t.Skip("no native code")
	}
	if writeWindows {
		t.Skip("code is written in a thread's window")
	}
	a := NewArena()
	r, err := a.ReserveApart(4096)
	if err != nil {
		t.Fatal(err)
	}
	r.Start()
	r.B = append(r.B, storeCode(1, 10)...)
	r.Cancel()
	r.Cancel()
	if n := len(a.chunks); n != 0 {
		t.Fatalf("%d chunks mapped after a cancelled reservation", n)
	}
	r, err = a.ReserveApart(4096)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Place([][]byte{storeCode(1, 10)}); err == nil {
		t.Fatal("code made elsewhere placed")
	}
	if n := len(a.chunks); n != 0 {
		t.Fatalf("%d chunks mapped after a refused placement", n)
	}
	// A reservation in a chunk that holds code gives back its room alone.
	keep, err := PlaceRaw(a, storeCode(2, 10))
	if err != nil {
		t.Fatal(err)
	}
	used := a.open.used
	r, err = a.ReserveApart(4096)
	if err != nil {
		t.Fatal(err)
	}
	if r.c != a.open {
		t.Fatal("the reservation is not in the open chunk")
	}
	r.Cancel()
	if len(a.chunks) != 1 || a.open.used != used {
		t.Fatalf("%d chunks, the open one used to %d, want 1 used to %d", len(a.chunks), a.open.used, used)
	}
	keep.Close()
}

// Batches placed apart one after another, copied or made in a reservation, begin
// at different cache lines of a page of 4 KiB: 64 of them at 64, and each at
// least 10 lines from the four before it and the four after.
func TestBatchesBeginApart(t *testing.T) {
	t.Parallel()
	if !Supported() {
		t.Skip("no native code")
	}
	if writeWindows {
		t.Skip("a batch follows the code before it")
	}
	a := NewArena()
	var lines []int
	for i := range 64 {
		code := storeCode(uint32(i), 30)
		if i%2 == 0 {
			c, err := PlaceRawApart(a, code)
			if err != nil {
				t.Fatal(err)
			}
			defer c[0].Close()
			lines = append(lines, int(c[0].Base()%layoutChunkSpan)/codeAlign)
			continue
		}
		r, err := a.ReserveApart(len(code) + 2*codeAlign)
		if err != nil || !r.Start() {
			t.Fatalf("batch %d: %v", i, err)
		}
		at := len(r.B)
		r.B = append(r.B, code...)
		c, err := r.Place([][]byte{r.B[at:]})
		if err != nil {
			t.Fatal(err)
		}
		defer c[0].Close()
		lines = append(lines, int(c[0].Base()%layoutChunkSpan)/codeAlign)
	}
	at := map[int]int{}
	for i, l := range lines[1:] { // the first lies where the arena begins
		if j, ok := at[l]; ok {
			t.Errorf("batches %d and %d both begin at line %d", j, i+1, l)
		}
		at[l] = i + 1
		for j := max(1, i-3); j <= i; j++ {
			if d := (l - lines[j] + 64) % 64; min(d, 64-d) < 10 {
				t.Errorf("batches %d and %d begin at lines %d and %d", j, i+1, lines[j], l)
			}
		}
	}
}

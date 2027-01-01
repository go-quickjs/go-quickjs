//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package jit

import (
	"bytes"
	"math"
	"os"
	"runtime"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// A release that leaves whole pages of a chunk in use with no code has
// them given back to the system at the next look (DiscardFreed), and only
// those: the pages it shares
// with code still placed stay. The walk still reads them (CodeWord), the
// code around them still runs, no code is placed in them again while
// their chunk is in use, and once the chunk is given back and taken again
// code placed over them runs.
func TestArenaDiscardsFreedPages(t *testing.T) {
	t.Parallel()
	if releaseTraps {
		t.Skip("quickjs_verify fills released code with traps rather than give its pages back")
	}
	page := os.Getpagesize()
	if 6*page > chunkBytes {
		t.Skipf("%d-byte pages: a chunk of %d holds too few", page, chunkBytes)
	}
	a := NewArena()
	run := func(c *SSACode, v float64) {
		t.Helper()
		var ctx abi.Context
		ctx.SetConsts(&testEncoding)
		if err := runFramed(c, 0, &ctx); err != nil || ctx.ExitKind != abi.ExitReturn || ctx.Ret != math.Float64bits(v) {
			t.Fatalf("code %v returned %+v, %v", v, ctx.Ret, err)
		}
	}
	placeValue := func(v float64, n int) *SSACode {
		t.Helper()
		c, err := NewSSACode(a, valueCode(t, v, n))
		if err != nil {
			t.Skipf("no executable memory: %v", err)
		}
		return c
	}
	start := func(c *SSACode) uintptr { return uintptr(unsafe.Pointer(&c.code[0])) }
	before := placeValue(1, 0)
	long := placeValue(2, 3*page)
	after := placeValue(3, 0)
	run(before, 1)
	run(long, 2)
	run(after, 3)
	if a.Chunks() != 1 {
		t.Fatalf("%d chunks, want the three functions in one", a.Chunks())
	}
	// The pages wholly inside the long function's code.
	from, to := alignUp(int(start(long)), page), int(start(long))+long.Size()
	to -= to % page
	want := max(to-from, 0)
	if want < 2*page {
		t.Fatalf("the long function holds %d whole pages, want at least 2", want/page)
	}
	if got := a.Discarded(); got != 0 {
		t.Fatalf("%d bytes given back with all the code placed", got)
	}
	if err := long.Close(); err != nil {
		t.Fatal(err)
	}
	if got := a.Discarded(); got != 0 {
		t.Fatalf("%d bytes given back at the release, before the look", got)
	}
	a.DiscardFreed()
	if got := a.Discarded(); got != want {
		t.Fatalf("%d bytes given back, want the %d of the long function's whole pages", got, want)
	}
	// Read as the walk reads a stale continuation: no fault.
	for at := from; at < to; at += page {
		if _, ok := a.CodeWord(uintptr(at) + 64); !ok {
			t.Fatalf("CodeWord refused %#x, a chunk in use", at+64)
		}
	}
	run(before, 1)
	run(after, 3)
	// Code placed now goes past everything placed, never in those pages.
	next := placeValue(4, 0)
	if at := int(start(next)); at >= from && at < to {
		t.Fatalf("code placed at %#x, in a page given back [%#x, %#x)", at, from, to)
	}
	run(next, 4)
	for _, c := range []*SSACode{before, after, next} {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if a.Chunks() != 0 || a.Discarded() != 0 {
		t.Fatalf("all released: %d chunks, %d bytes given back", a.Chunks(), a.Discarded())
	}
	// The chunk taken again, a spare or committed anew: code placed over
	// the pages given back runs.
	again := placeValue(5, 3*page)
	defer again.Close()
	run(again, 5)
}

// The pages releases leave with no code are given back at the look
// (DiscardFreed), not at the releases: those of two neighbours released
// between two looks in one call of the system, and none at a look with
// nothing released since the last; none of a chunk with a reservation open
// at a look, until the look after it ends; and none of a chunk given back
// before the look.
func TestArenaDiscardsAtTheLook(t *testing.T) {
	t.Parallel()
	if releaseTraps {
		t.Skip("quickjs_verify fills released code with traps rather than give its pages back")
	}
	page := os.Getpagesize()
	if 8*page > chunkBytes {
		t.Skipf("%d-byte pages: a chunk of %d holds too few", page, chunkBytes)
	}
	var calls []int
	arena := func() *Arena {
		a := NewArena()
		a.mem.fault = func(call sysCall, mem []byte) error {
			if call == sysPageDiscard {
				calls = append(calls, len(mem))
			}
			return nil
		}
		return a
	}
	a := arena()
	place := func(a *Arena, n int) *RawCode {
		t.Helper()
		r, err := PlaceRaw(a, make([]byte, n))
		if err != nil {
			t.Skipf("no executable memory: %v", err)
		}
		return r
	}
	first, x, y, last := place(a, 64), place(a, 2*page), place(a, 2*page), place(a, 64)
	x.Close()
	y.Close()
	if len(calls) != 0 {
		t.Fatalf("%d calls of the system at the releases", len(calls))
	}
	a.DiscardFreed()
	if len(calls) != 1 || calls[0] < 3*page || a.Discarded() != calls[0] {
		t.Fatalf("the look: calls of %v bytes, %d given back; want one of at least %d", calls, a.Discarded(), 3*page)
	}
	a.DiscardFreed()
	if len(calls) != 1 {
		t.Fatalf("a look with nothing released since: calls of %v bytes", calls)
	}

	r, err := a.ReserveApart(64)
	if err != nil {
		t.Skipf("no reservation: %v", err)
	}
	if a.Chunks() != 1 {
		t.Fatalf("%d chunks, want the reservation in the code's", a.Chunks())
	}
	held := a.Discarded()
	first.Close()
	a.DiscardFreed()
	if len(calls) != 1 {
		t.Fatalf("a look with a reservation open: calls of %v bytes", calls)
	}
	r.Cancel()
	a.DiscardFreed()
	if len(calls) != 2 || a.Discarded() <= held {
		t.Fatalf("the look after the reservation: calls of %v bytes, %d given back, %d before", calls, a.Discarded(), held)
	}
	last.Close()

	b := arena()
	codes := []*RawCode{place(b, 64), place(b, 3*page), place(b, 64)}
	for _, c := range codes {
		c.Close()
	}
	b.DiscardFreed()
	if b.Chunks() != 0 || len(calls) != 2 {
		t.Fatalf("a chunk given back before the look: %d chunks, calls of %v bytes", b.Chunks(), calls)
	}
}

// A page the system refuses to give back stays as it was, its code
// released, and is not counted as given back.
func TestArenaDiscardRefused(t *testing.T) {
	t.Parallel()
	if releaseTraps {
		t.Skip("quickjs_verify fills released code with traps rather than give its pages back")
	}
	page := os.Getpagesize()
	if 6*page > chunkBytes {
		t.Skipf("%d-byte pages: a chunk of %d holds too few", page, chunkBytes)
	}
	a := NewArena()
	var refused int
	a.mem.fault = func(call sysCall, mem []byte) error {
		if call == sysPageDiscard {
			refused += len(mem)
			return errFaulted
		}
		return nil
	}
	codes := make([]*RawCode, 3)
	for i, n := range []int{64, 3 * page, 64} {
		r, err := PlaceRaw(a, make([]byte, n))
		if err != nil {
			t.Skipf("no executable memory: %v", err)
		}
		codes[i] = r
	}
	if err := codes[1].Close(); err != nil {
		t.Fatal(err)
	}
	a.DiscardFreed()
	if refused < 2*page || a.Discarded() != 0 {
		t.Fatalf("refused %d bytes, %d counted given back", refused, a.Discarded())
	}
	codes[0].Close()
	codes[2].Close()
}

// Under the quickjs_verify build tag a range released in a chunk still in
// use is filled with traps at the next placing, so that a stale jump into
// it faults at once, and its pages are not given back.
func TestJITArenaFillsReleasedWithTraps(t *testing.T) {
	t.Parallel()
	if !releaseTraps {
		t.Skip("only under the quickjs_verify build tag")
	}
	page := os.Getpagesize()
	if 6*page > chunkBytes {
		t.Skipf("%d-byte pages: a chunk of %d holds too few", page, chunkBytes)
	}
	a := NewArena()
	codes := make([]*RawCode, 3)
	for i, n := range []int{64, 3 * page, 64} {
		code := make([]byte, n)
		for j := range code {
			code[j] = 0x90
		}
		r, err := PlaceRaw(a, code)
		if err != nil {
			t.Skipf("no executable memory: %v", err)
		}
		codes[i] = r
	}
	mid := codes[1].code
	if err := codes[1].Close(); err != nil {
		t.Fatal(err)
	}
	next, err := PlaceRaw(a, make([]byte, 64))
	if err != nil {
		t.Fatal(err)
	}
	var trap []byte
	if runtime.GOARCH == "arm64" {
		trap = []byte{0x00, 0x00, 0x20, 0xd4}
	} else {
		trap = []byte{0xcc}
	}
	for i := 0; i < len(mid); i += len(trap) {
		if !bytes.Equal(mid[i:i+len(trap)], trap) {
			t.Fatalf("byte %d of the released code is %#x, not a trap", i, mid[i])
		}
	}
	if a.Discarded() != 0 {
		t.Fatalf("%d bytes given back under the tag", a.Discarded())
	}
	for _, c := range []*RawCode{codes[0], codes[2], next} {
		c.Close()
	}
}

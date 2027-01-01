//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || (darwin && arm64) || (linux && arm64))

package jit

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// chunkCode is code over half a chunk long, so that each is placed in a
// chunk of its own, filled with byte b.
func chunkCode(b byte) []byte {
	code := make([]byte, chunkBytes/2+64)
	for i := range code {
		code[i] = b
	}
	return code
}

// placeRaw places code in a, failing t on an error.
func placeRaw(t *testing.T, a *Arena, code []byte) *RawCode {
	t.Helper()
	r, err := PlaceRaw(a, code)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// An arena keeps at most spareChunks spare chunks of those it lets go of,
// committed, and decommits them at a flush that finds none taken since
// its last.
func TestArenaSparesCap(t *testing.T) {
	t.Parallel()
	if !Supported() {
		t.Skip("no native code")
	}
	a := NewArena()
	var codes []*RawCode
	for range 2 * spareChunks {
		codes = append(codes, placeRaw(t, a, chunkCode(0x90)))
	}
	waitFill(t, a)
	if n := a.Chunks(); n != 2*spareChunks {
		t.Fatalf("%d chunks for %d codes", n, 2*spareChunks)
	}
	for _, r := range codes {
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
	}
	waitFill(t, a)
	a.mem.mu.Lock()
	spares := len(a.mem.spares)
	a.mem.mu.Unlock()
	if spares > spareChunks || prefaults && spares == 0 {
		t.Fatalf("%d spares, want 1 to %d", spares, spareChunks)
	}
	if got := committedOf(a); got != int64(spares)*chunkBytes {
		t.Fatalf("%d bytes committed with the arena empty, %d spares", got, spares)
	}
	// The first flush sees the takes since its last; the second none.
	a.DropIdleSpares()
	a.DropIdleSpares()
	if got := committedOf(a); got != 0 {
		t.Fatalf("%d bytes still committed after an idle flush", got)
	}
}

// A spare chunk holds no code it held before, nor zero bytes: the code
// placed in it is followed by traps to the chunk's end.
func TestArenaSpareTraps(t *testing.T) {
	t.Parallel()
	if !Supported() || !prefaults {
		t.Skip("no spare chunks")
	}
	a := NewArena()
	// A chunk's worth of code that is not a trap, released as a spare.
	old := placeRaw(t, a, make([]byte, chunkBytes-256))
	noSpares(t, a)
	at := old.Base()
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if !spareAt(a, at) {
		t.Fatal("the chunk let go of is not a spare")
	}
	r := placeRaw(t, a, []byte{0x90, 0x90, 0x90, 0x90})
	defer r.Close()
	mem := a.chunks[0].mem
	if unsafePointerOf(mem) != at {
		t.Fatalf("code placed in chunk %#x, not the spare %#x", unsafePointerOf(mem), at)
	}
	start := int(r.Base()-uintptr(unsafePointerOf(mem))) + r.Size()
	for i := (start + 3) &^ 3; i+4 <= len(mem); i += 4 {
		w := binary.LittleEndian.Uint32(mem[i:])
		if runtime.GOARCH == "arm64" && w != 0xD4200000 || runtime.GOARCH == "amd64" && w != 0xCCCCCCCC {
			t.Fatalf("byte %d of the chunk past its code: %#08x, not traps", i, w)
		}
	}
}

// An arena whose range fills -- its budget's twice over, here four chunks
// -- reserves another and places on: no placing fails for the range, and
// the code in each range is read where it lies (CodeWord).
func TestArenaRangeFills(t *testing.T) {
	t.Parallel()
	if !Supported() {
		t.Skip("no native code")
	}
	a := NewArenaFor(2 * chunkBytes)
	var codes []*RawCode
	for i := range 6 {
		codes = append(codes, placeRaw(t, a, chunkCode(byte(0x10+i))))
	}
	defer func() {
		for _, r := range codes {
			r.Close()
		}
	}()
	if n := a.Ranges(); n != 2 {
		t.Fatalf("%d ranges for 6 chunks' code in ranges of 4", n)
	}
	for i, r := range codes {
		w, ok := a.CodeWord(r.Base() + 8)
		if want := uint64(0x10+i) * 0x0101010101010101; !ok || w != want {
			t.Fatalf("code %d: word %#x, %v; want %#x", i, w, ok, want)
		}
	}
}

// The chunks an arena lets go of are placed in again, in its range: a
// flush that decommits them leaves the range reserved, and code placed
// after it commits them anew there, no other range reserved. The four
// codes fill the range's four chunks, each placed once the arena's
// goroutine has made the spare it starts on after the one before
// (waitFill): a chunk it is filling is neither free nor a spare, and a
// code placed meanwhile had a second range reserved for it, on Linux in
// some 40% of runs.
func TestArenaRangeReuse(t *testing.T) {
	t.Parallel()
	if !Supported() {
		t.Skip("no native code")
	}
	a := NewArenaFor(2 * chunkBytes)
	place := func() []*RawCode {
		var codes []*RawCode
		for i := range 4 {
			waitFill(t, a)
			codes = append(codes, placeRaw(t, a, chunkCode(byte(0x20+i))))
		}
		return codes
	}
	codes := place()
	reserved, _ := a.RangeBytes()
	for _, r := range codes {
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
	}
	noSpares(t, a)
	if got := committedOf(a); got != 0 {
		t.Fatalf("%d bytes committed with the arena empty and no spares", got)
	}
	codes = place()
	defer func() {
		for _, r := range codes {
			r.Close()
		}
	}()
	if n := a.Ranges(); n != 1 {
		t.Fatalf("%d ranges after placing again what one held", n)
	}
	if again, _ := a.RangeBytes(); again != reserved {
		t.Fatalf("%d bytes reserved, %d before", again, reserved)
	}
	for i, r := range codes {
		if w, ok := a.CodeWord(r.Base()); !ok || byte(w) != byte(0x20+i) {
			t.Fatalf("code %d placed again: %#x, %v", i, w, ok)
		}
	}
}

// A function longer than a chunk has chunks one after another in the
// range, all of them read as code (CodeWord) while it is placed, and none
// once it is released.
func TestArenaLargeFunction(t *testing.T) {
	t.Parallel()
	if !Supported() {
		t.Skip("no native code")
	}
	a := NewArena()
	code := make([]byte, 2*chunkBytes+chunkBytes/2)
	for i := range code {
		code[i] = byte(i / chunkBytes)
	}
	r := placeRaw(t, a, code)
	base := r.Base()
	for _, off := range []int{0, chunkBytes - 4, chunkBytes, 2*chunkBytes - 4, len(code) - 8} {
		w, ok := a.CodeWord(base + uintptr(off))
		if !ok || byte(w) != code[off] || byte(w>>56) != code[off+7] {
			t.Fatalf("offset %d: %#x, %v", off, w, ok)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	for _, off := range []int{0, chunkBytes, len(code) - 8} {
		if _, ok := a.CodeWord(base + uintptr(off)); ok {
			t.Fatalf("offset %d of released code read as code", off)
		}
	}
}

// Two arenas side by side have ranges of their own: neither reads the
// other's code as its own (CodeWord).
func TestArenaRangesApart(t *testing.T) {
	t.Parallel()
	if !Supported() {
		t.Skip("no native code")
	}
	a, b := NewArena(), NewArena()
	ra := placeRaw(t, a, chunkCode(0x31))
	defer ra.Close()
	rb := placeRaw(t, b, chunkCode(0x32))
	defer rb.Close()
	if _, ok := a.CodeWord(rb.Base()); ok {
		t.Fatal("an arena read the other's code as its own")
	}
	if _, ok := b.CodeWord(ra.Base()); ok {
		t.Fatal("an arena read the other's code as its own")
	}
	if w, ok := a.CodeWord(ra.Base()); !ok || byte(w) != 0x31 {
		t.Fatalf("an arena's own code: %#x, %v", w, ok)
	}
}

// An address in a chunk the arena let go of -- a spare, or decommitted --
// is refused, not read (CodeWord): a stale continuation's read of a
// decommitted page had faulted.
func TestArenaCodeWordReleased(t *testing.T) {
	t.Parallel()
	if !Supported() {
		t.Skip("no native code")
	}
	a := NewArena()
	r := placeRaw(t, a, chunkCode(0x41))
	noSpares(t, a)
	at := r.Base() + 16
	if _, ok := a.CodeWord(at); !ok {
		t.Fatal("placed code not read")
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.CodeWord(at); ok {
		t.Fatal("a spare chunk read as code")
	}
	a.DropIdleSpares()
	a.DropIdleSpares()
	if got := committedOf(a); got != 0 {
		t.Fatalf("%d bytes committed after idle flushes", got)
	}
	if _, ok := a.CodeWord(at); ok {
		t.Fatal("a decommitted chunk read as code")
	}
	if _, ok := a.CodeWord(0); ok {
		t.Fatal("address 0 read as code")
	}
}

// An arena abandoned while its goroutine fills a spare goes all the
// same: the goroutine holds the arena's ranges' state, never the arena,
// so the arena's cleanup runs while it works, and the goroutine gives the
// ranges back as it ends, after the chunk it was filling.
func TestArenaGoneWhileFilling(t *testing.T) {
	// Serial: forces collections (runtime.GC) until the arena's cleanup
	// runs, each a cycle over the whole process's heap.
	if !Supported() || !prefaults {
		t.Skip("no spare chunks")
	}
	gate := make(chan struct{})
	m := func() *arenaMem {
		a := NewArena()
		a.mem.mu.Lock()
		a.mem.fillGate = gate
		a.mem.mu.Unlock()
		r := placeRaw(t, a, chunkCode(0x51))
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		return a.mem
	}()
	state := func() (filling, released bool) {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.filling, m.released
	}
	for deadline := time.Now().Add(10 * time.Second); ; {
		runtime.GC()
		filling, released := state()
		if !filling {
			t.Fatal("the goroutine ended before the gate opened")
		}
		if released {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the arena was not collected while its goroutine waited")
		}
		time.Sleep(time.Millisecond)
	}
	if m.done.Load() {
		t.Fatal("the ranges were given back while the goroutine fills them")
	}
	close(gate)
	for deadline := time.Now().Add(10 * time.Second); !m.done.Load(); {
		if time.Now().After(deadline) {
			t.Fatal("the ranges were not given back 10s after the goroutine went on")
		}
		time.Sleep(time.Millisecond)
	}
	if filling, _ := state(); filling {
		t.Fatal("the goroutine still fills after giving the ranges back")
	}
}

// faultFor fails the first n calls of a's of the kinds calls, n as it is
// when each call is asked about; the arena's calls of the system are made
// as usual otherwise. It is set before a places anything.
func faultFor(a *Arena, n *atomic.Int32, calls ...sysCall) {
	a.mem.fault = func(c sysCall, _ []byte) error {
		for slices.Contains(calls, c) {
			k := n.Load()
			if k <= 0 {
				break
			}
			if n.CompareAndSwap(k, k-1) {
				return errFaulted
			}
		}
		return nil
	}
}

// errFaulted is a call of the system a test failed (sysFault).
var errFaulted = errors.New("a test's failed call")

// sparesOf is how many spare chunks a lists, and how many of its ranges'
// chunks are spares.
func sparesOf(a *Arena) (listed, states int) {
	a.mem.mu.Lock()
	defer a.mem.mu.Unlock()
	for _, r := range a.mem.rangesOf() {
		for _, s := range r.state {
			if s == chunkSpare {
				states++
			}
		}
	}
	return len(a.mem.spares), states
}

// A spare chunk the system does not decommit at an idle flush stays a
// spare, committed and counted, and a later flush decommits it: dropped
// from the spares all the same, it had been neither taken again nor
// decommitted, a chunk the arena counted as committed for good.
func TestArenaSpareDecommitFails(t *testing.T) {
	t.Parallel()
	if !Supported() || !prefaults {
		t.Skip("no spare chunks")
	}
	a := NewArena()
	var failing atomic.Int32
	// A decommit's first step, whichever it is, fails it.
	faultFor(a, &failing, sysNoAccess, sysDiscard)
	a.Prefill()
	waitFill(t, a)
	check := func(when string, spares int) {
		t.Helper()
		listed, states := sparesOf(a)
		if listed != spares || states != spares {
			t.Fatalf("%s: %d spares listed, %d chunks spare, want %d", when, listed, states, spares)
		}
		if got := committedOf(a); got != int64(spares*chunkBytes) {
			t.Fatalf("%s: %d bytes committed, want %d", when, got, spares*chunkBytes)
		}
	}
	check("filled", spareChunks)
	failing.Store(spareChunks)
	a.DropIdleSpares()
	check("every decommit failed", spareChunks)
	failing.Store(1)
	a.DropIdleSpares()
	check("one decommit failed", spareChunks-1)
	a.DropIdleSpares()
	check("none failed", 0)
}

// A chunk whose decommit fails is as it was -- in use, its code as placed,
// which CodeWord reads -- and goes at the next try; or, where the system
// made its pages inaccessible before a later step of the decommit
// failed, it is given back all the same: never in use with its pages
// given back. Their contents discarded before a failed mprotect, a chunk
// had been left in use, CodeWord reading zeros where its code was.
func TestArenaDecommitFailsIntact(t *testing.T) {
	t.Parallel()
	if !Supported() {
		t.Skip("no native code")
	}
	for _, call := range []sysCall{sysNoAccess, sysDiscard} {
		a := NewArena()
		var failing atomic.Int32
		faultFor(a, &failing, call)
		// Longer than a chunk: chunks of its own, decommitted as the code
		// goes, never kept as a spare.
		code := make([]byte, chunkBytes+64)
		for i := range code {
			code[i] = 0x5a
		}
		r := placeRaw(t, a, code)
		at := r.Base() + 16
		const want = 0x5a5a5a5a5a5a5a5a
		if got, ok := a.CodeWord(at); !ok || got != want {
			t.Fatalf("call %d: placed code read as %#x, %v", call, got, ok)
		}
		failing.Store(1)
		if err := r.Close(); err != nil {
			if got, ok := a.CodeWord(at); !ok || got != want {
				t.Fatalf("call %d: a chunk kept after a failed decommit (%v) read as %#x, %v, want %#x", call, err, got, ok, uint64(want))
			}
			if err := r.Close(); err != nil {
				t.Fatalf("call %d: a second close: %v", call, err)
			}
		}
		if _, ok := a.CodeWord(at); ok {
			t.Fatalf("call %d: a chunk given back read as code", call)
		}
		if got := committedOf(a); got != 0 {
			t.Fatalf("call %d: %d bytes committed after the code went", call, got)
		}
	}
}

// A batch placed apart whose seal fails gives its chunks' space back:
// each chunk hands out from where it did before the batch, the chunk two
// of its segments share included, a chunk mapped for it goes, and the
// next batch is placed where the failed one was, its pages written as the
// failed seal left them. Rolled back by the codes' bytes alone, a chunk
// had kept handing out past the failed batch's codes, space that no code
// owned and nothing gave back until the chunk went.
func TestArenaApartRollback(t *testing.T) {
	t.Parallel()
	if !Supported() {
		t.Skip("no native code")
	}
	for _, reuse := range []bool{false, true} {
		a := NewArena()
		if reuse {
			a = NewReusingArena()
		}
		// The batch's segments: the chunk code is packed into, a chunk of
		// the long code's own, and the first chunk again. A segment's
		// seal is its last call of protectCode: the third segment's fails
		// (a seal fails made, as after a failed flush).
		perSegment := int32(1)
		if reuse || writeWindows {
			perSegment = 2
		}
		var calls, failAt atomic.Int32
		a.mem.fault = func(c sysCall, _ []byte) error {
			if c == sysProtect && calls.Add(1) == failAt.Load() {
				return errFaulted
			}
			return nil
		}
		first := placeRaw(t, a, make([]byte, 100))
		// The chunk first took started the arena's goroutine that fills
		// its spares (refill), whose readySpare makes a spare writable by
		// a protect of its own: counted among the batch's, it took the
		// count the third seal was to fail at -- failed in its place, the
		// spare not made -- and the batch was placed, wherever the
		// goroutine was still filling as the batch began (seen on
		// windows). The batch itself starts none: its first and last
		// codes go in the open chunk, its long code in chunks of its own.
		waitFill(t, a)
		a.mem.mu.Lock()
		open, used, free := a.open, a.open.used, slices.Clone(a.open.free)
		chunks := len(a.chunks)
		a.mem.mu.Unlock()
		_, live := a.Mapped()
		small := bytes.Repeat([]byte{0x3c}, 256)
		calls.Store(0)
		failAt.Store(3 * perSegment)
		if _, err := PlaceRawApart(a, small, make([]byte, chunkBytes+64), small); !errors.Is(err, errFaulted) {
			t.Fatalf("reuse %v: the batch placed: %v", reuse, err)
		}
		a.mem.mu.Lock()
		gotUsed, gotFree, gotChunks := open.used, slices.Clone(open.free), len(a.chunks)
		a.mem.mu.Unlock()
		if _, gotLive := a.Mapped(); gotUsed != used || !slices.Equal(gotFree, free) || gotChunks != chunks || gotLive != live {
			t.Fatalf("reuse %v: after the failed batch the chunk hands out from %d (free %v), %d chunks, %d bytes live; before it %d (free %v), %d, %d",
				reuse, gotUsed, gotFree, gotChunks, gotLive, used, free, chunks, live)
		}
		failAt.Store(0)
		again, err := PlaceRawApart(a, small)
		if err != nil {
			t.Fatalf("reuse %v: %v", reuse, err)
		}
		want := first.Base() + 128
		if !writeWindows {
			want = uintptr(alignUp(int(want), os.Getpagesize()))
			if !reuse {
				want += 2 * apartStagger * codeAlign // the second batch, the failed one counted
			}
		}
		if got := again[0].Base(); got != want {
			t.Fatalf("reuse %v: the next batch at %#x, want %#x", reuse, got, want)
		}
		if w, ok := a.CodeWord(again[0].Base() + 8); !ok || w != 0x3c3c3c3c3c3c3c3c {
			t.Fatalf("reuse %v: the next batch read as %#x, %v", reuse, w, ok)
		}
	}
}

// A runtime lets its arena go while a background job can still place
// code. Never unmap a live chunk or its reservation. An empty arena
// gives back its ranges and can be used again.
func TestArenaReleaseEmpty(t *testing.T) {
	t.Parallel()
	if !Supported() {
		t.Skip("no native code")
	}
	a := NewArena()
	for range 2 {
		r := placeRaw(t, a, chunkCode(0x41))
		waitFill(t, a)
		a.ReleaseEmpty()
		if word, ok := a.CodeWord(r.Base()); !ok || word != 0x4141414141414141 {
			t.Fatalf("live code after release: %#x, %v", word, ok)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		a.ReleaseEmpty()
		a.ReleaseEmpty()
		if a.Ranges() != 0 || committedOf(a) != 0 {
			t.Fatalf("empty arena kept %d ranges, %d committed bytes", a.Ranges(), committedOf(a))
		}
	}
}

// Hold a spare's writer while the runtime closes. A later placement
// must cancel the release before the writer goes on.
func TestArenaReleaseWhileFilling(t *testing.T) {
	t.Parallel()
	if !Supported() || !prefaults {
		t.Skip("no spare chunks")
	}
	for _, reuse := range []bool{false, true} {
		a := NewArena()
		gate := make(chan struct{})
		a.mem.fillGate = gate
		a.Prefill()
		a.ReleaseEmpty()
		var r *RawCode
		if reuse {
			r = placeRaw(t, a, chunkCode(0x42))
		}
		close(gate)
		waitFill(t, a)
		if !reuse {
			if a.Ranges() != 0 || committedOf(a) != 0 {
				t.Fatal("writer kept an empty arena")
			}
			continue
		}
		if word, ok := a.CodeWord(r.Base()); !ok || word != 0x4242424242424242 {
			t.Fatalf("new code after release: %#x, %v", word, ok)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		a.ReleaseEmpty()
	}
}

// What an arena let go of has no address of it, of the arena's own things and of
// those that are in none of its lists any more: the memory goes back to the system.
func TestArenaForgetsWhatItGaveBack(t *testing.T) {
	t.Parallel()
	if !Supported() {
		t.Skip("no native code")
	}
	a := NewArena()
	codes := []*RawCode{placeRaw(t, a, chunkCode(0x41)), placeRaw(t, a, chunkCode(0x42)), placeRaw(t, a, chunkCode(0x43))}
	waitFill(t, a)
	chunks, ranges := slices.Clone(a.chunks), a.mem.rangesOf()
	if len(chunks) != 3 || len(ranges) == 0 {
		t.Fatalf("%d chunks in %d ranges, want 3 in one", len(chunks), len(ranges))
	}
	for i, r := range codes {
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		if chunks[i].mem != nil || r.code != nil || r.batch != nil && r.batch.left.codes[r.i].n != 0 {
			t.Errorf("chunk %d, released, has its address", i)
		}
		for j, c := range a.chunks[:3] {
			if past := j >= len(a.chunks); past != (c == nil) {
				t.Errorf("%d chunks left: %p is at %d of their list", len(a.chunks), c, j)
			}
		}
	}
	a.ReleaseEmpty()
	waitFill(t, a)
	for _, r := range ranges {
		if r.mem != nil {
			t.Error("a range given back has its address")
		}
	}
}

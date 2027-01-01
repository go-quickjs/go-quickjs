//go:build quickjs_jit && !android && !ios && (((linux || windows) && amd64) || ((darwin || linux) && arm64))

package jit

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"unsafe"
)

// A Reservation is room in an arena's chunk, on pages no code placed
// before it shares, that a compiler makes its code in where it will run
// (ReserveApart): Place then seals it, where PlaceRawApart copies code
// made elsewhere -- a baseline batch's, written once rather than made in
// a buffer and copied. Code made in it is written while its pages are
// writable and no thread runs them; Place or Cancel ends it, once.
type Reservation struct {
	a    *Arena
	c    *chunk
	from int
	// B is the reservation's room, its length what has been made, its
	// capacity the room: a compiler appends within it, each function
	// started where Start puts it.
	B []byte
	// room is the reservation's memory, whatever a compile did to B.
	room []byte
	// top is the chunk's used mark the reservation set: the page past
	// its room, so that code place puts after it never shares, and
	// seals, a page it writes.
	top int
	// before is the used mark before it, which Cancel restores.
	before int
	shift  int
	done   bool
}

// ErrNoReservation is ReserveApart's where the arena's code is not made
// where it runs: pages written in a thread's window (darwin's MAP_JIT),
// or a reusing arena's.
var ErrNoReservation = errors.New("jit: code is not made in this arena's memory")

// ReserveApart reserves n bytes of a's memory for code made in place,
// where PlaceRawApart would place a batch: past the code before it, on a
// page of its own; or in a chunk mapped for it.
func (a *Arena) ReserveApart(n int) (*Reservation, error) {
	if writeWindows || a.reuse {
		return nil, ErrNoReservation
	}
	if err := executablePolicy(); err != nil {
		return nil, err
	}
	a.mem.mu.Lock()
	defer a.mem.mu.Unlock()
	shift := 0
	if a.line != 0 {
		shift = a.lineShift()
	}
	a.batches++
	page := os.Getpagesize()
	n = alignUp(n, codeAlign)
	var c *chunk
	start := 0
	if o := a.open; o != nil && alignUp(o.used, page)+a.apartPad(n, len(o.mem)-alignUp(o.used, page))+n <= len(o.mem) {
		c = o
		start = alignUp(c.used, page)
		start += a.apartPad(n, len(c.mem)-start)
	} else {
		mem, err := a.takeChunks(alignUp(n, chunkBytes))
		if err != nil {
			return nil, fmt.Errorf("allocate code: %w", err)
		}
		c = &chunk{mem: mem, own: len(mem) > chunkBytes}
		if pad := alignUp(FirstOffset, codeAlign); len(a.chunks) == 0 && pad > 0 && pad+n <= len(mem) {
			start = pad
		} else if len(a.chunks) > 0 {
			start = a.apartPad(n, len(mem))
		}
		a.chunks = append(a.chunks, c)
		if !c.own {
			a.open = c
		}
	}
	before := c.used
	c.used = min(alignUp(start+n, page), len(c.mem))
	c.reserved++
	room := c.mem[start : start+n : start+n]
	return &Reservation{a: a, c: c, from: start, B: room[:0], room: room, top: c.used, before: before, shift: shift}, nil
}

// Start pads r's code to where the next function begins: a cache line,
// past the arena's line offset (LineOffset), as PlaceRawApart places
// each. It reports false where r has no room left for padding, or where B
// is no longer r's memory: a compile that outgrew it.
func (r *Reservation) Start() bool {
	if unsafe.SliceData(r.B) != unsafe.SliceData(r.room) || cap(r.B) != len(r.room) {
		return false
	}
	at := r.from + len(r.B)
	to := alignUp(at, codeAlign) + r.shift
	if to < at {
		to += codeAlign
	}
	if to-r.from > cap(r.B) {
		return false
	}
	pad := r.B[len(r.B) : to-r.from]
	trap := byte(0xCC)
	if runtime.GOARCH == "arm64" {
		trap = 0
	}
	for i := range pad {
		pad[i] = trap
	}
	r.B = r.B[:to-r.from]
	return true
}

// Holds reports whether code lies in r's room, to the end of its last
// cache line.
func (r *Reservation) Holds(code []byte) bool {
	if len(code) == 0 {
		return false
	}
	at := uintptr(unsafe.Pointer(unsafe.SliceData(code)))
	base := uintptr(unsafe.Pointer(unsafe.SliceData(r.room)))
	// The code's last line too, which placing gives it.
	return at >= base && at+uintptr(alignUp(len(code), codeAlign)) <= base+uintptr(len(r.room))
}

// Place seals r's code and returns codes, each lying in r in order (Holds),
// as RawCodes, released as PlaceRawApart's are. It ends r: the chunk's
// room past the last code is the arena's again.
func (r *Reservation) Place(codes [][]byte) ([]*RawCode, error) {
	a, c := r.a, r.c
	if r.done {
		return nil, errors.New("jit: a reservation placed or cancelled already")
	}
	if len(codes) == 0 {
		r.Cancel()
		return nil, nil
	}
	for _, code := range codes {
		if !r.Holds(code) {
			r.Cancel()
			return nil, errors.New("jit: a code placed in a reservation that does not hold it")
		}
	}
	r.done = true
	a.mem.mu.Lock()
	page := os.Getpagesize()
	end := r.from
	for _, code := range codes {
		off := int(uintptr(unsafe.Pointer(unsafe.SliceData(code))) - uintptr(unsafe.Pointer(unsafe.SliceData(c.mem))))
		end = max(end, off+alignUp(len(code), codeAlign))
	}
	if c.used == r.top {
		c.used = end
	}
	c.reserved--
	placed := make([][]byte, len(codes))
	base := uintptr(unsafe.Pointer(unsafe.SliceData(c.mem)))
	for i, code := range codes {
		off := int(uintptr(unsafe.Pointer(unsafe.SliceData(code))) - base)
		size := alignUp(len(code), codeAlign)
		placed[i] = c.mem[off : off+size : off+size]
		c.live += size
		a.ownPages(c, off, size, 1)
	}
	pages := c.mem[r.from/page*page : min(alignUp(end, page), len(c.mem))]
	at, err := a.mem.seal(pages, c.mem[r.from:end])
	a.mem.mu.Unlock()
	if err != nil {
		for _, p := range placed {
			a.release(p)
		}
	} else {
		err = a.synchronize(at, placed...)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: seal code: %w", ErrUnavailable, err)
	}
	return rawCodes(a, flushed[[][]byte]{placed, at}), nil
}

// Cancel ends r with nothing placed: its room is the arena's again, and
// a chunk that then holds nothing is unmapped.
func (r *Reservation) Cancel() {
	a, c := r.a, r.c
	if r.done {
		return
	}
	r.done = true
	a.mem.mu.Lock()
	defer a.mem.mu.Unlock()
	c.reserved--
	if c.used == r.top {
		c.used = r.before
	}
	if c.live == 0 && c.reserved == 0 {
		// Nothing of the chunk's is anyone's: unmapped, as release
		// unmaps a chunk whose last code goes.
		_ = a.unmap(c)
	}
}

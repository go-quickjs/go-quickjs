//go:build quickjs_jit && !android && !ios && (((linux || windows) && amd64) || ((darwin || linux) && arm64))

package jit

import (
	"fmt"
	"runtime"
	"unsafe"
)

// RawCode is machine code another compiler made -- a regular expression's
// (internal/regexp) -- placed in a runtime's arena: entered at its start with
// a context of its maker's own, which it reads and writes as its maker says,
// and returning to Go with a plain return. It keeps the rules the new
// pipeline's code keeps at the execution boundary (see the README): it never
// moves SP, touches the frame pointer or g, or executes a call, and it is
// never a safe point, so it returns to Go often enough for the goroutine to
// be preempted.
type RawCode struct {
	code  []byte
	arena *Arena
	// cleanup releases the code once it is unreachable, for a runtime
	// collected without Close (releaseAbandoned); Close stops it. A code
	// PlaceRawApart placed has none of its own: its batch's (batch, at i)
	// releases it.
	cleanup runtime.Cleanup
	batch   *rawBatch
	i       int
}

// A rawBatch is the codes PlaceRawApart placed together, which a cleanup
// of its own releases once none of their RawCodes is reachable, those
// Close released apart: a cleanup a batch, not a code -- each a
// registration with the collector, which had been a tenth of the
// baseline tier's placing.
type rawBatch struct {
	left *rawLeft
}

// rawLeft is what a batch's cleanup releases: its codes, each no place once
// Close released it. It refers to nothing of the batch's RawCodes.
type rawLeft struct {
	arena *Arena
	codes []codePlace
}

// releaseBatch releases the codes of an abandoned batch that no Close
// released.
func releaseBatch(l *rawLeft) {
	for _, code := range l.codes {
		if code.n != 0 {
			_ = l.arena.releaseAt(code)
		}
	}
}

// newRawCode is the RawCode of code placed in a, released by a cleanup if
// it is abandoned.
func newRawCode(a *Arena, placed flushed[[]byte]) *RawCode {
	codesPlaced.Add(1)
	code := placed.run()
	c := &RawCode{code: code, arena: a}
	c.cleanup = runtime.AddCleanup(c, releaseAbandoned, placedCode{a, codeAt(code)})
	return c
}

// PlaceRaw publishes code in a, written then sealed executable.
func PlaceRaw(a *Arena, code []byte) (*RawCode, error) {
	placed, err := a.place(code)
	if err == nil {
		err = a.synchronize(placed.at, placed.code)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return newRawCode(a, placed), nil
}

// PlaceRawApart publishes codes in a, as PlaceRaw does each, on pages no
// code placed before them shares, so that the arena's other code may run on
// other threads while they are placed; where code is written in a thread's
// window (darwin's MAP_JIT), which leaves every page executable for the
// other threads, right after the code before them.
// The codes are placed together, one after another; on an error none is.
func PlaceRawApart(a *Arena, codes ...[]byte) ([]*RawCode, error) {
	placed, err := a.placeApart(codes)
	if err == nil {
		err = a.synchronize(placed.at, placed.code...)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return rawCodes(a, placed), nil
}

// rawCodes is a batch's placed code as RawCodes, released as one
// (rawBatch).
func rawCodes(a *Arena, placed flushed[[][]byte]) []*RawCode {
	codes := placed.run()
	codesPlaced.Add(int64(len(codes)))
	left := &rawLeft{arena: a, codes: make([]codePlace, len(codes))}
	b := &rawBatch{left: left}
	raws := make([]*RawCode, len(codes))
	for i, p := range codes {
		raws[i] = &RawCode{code: p, arena: a, batch: b, i: i}
		left.codes[i] = codeAt(p)
	}
	clear(codes) // of addresses the codes alone have from here on
	runtime.AddCleanup(b, releaseBatch, left)
	return raws
}

// Base is the address the code begins at, which its maker's addresses in
// it are offsets from.
func (c *RawCode) Base() uintptr { return uintptr(unsafe.Pointer(unsafe.SliceData(c.code))) }

// Size is the memory the code takes in its arena.
func (c *RawCode) Size() int { return len(c.code) }

// Enter runs the code from its start with ctx, which must stay alive and
// unmoved until it returns.
func (c *RawCode) Enter(ctx unsafe.Pointer) {
	enterRaw(&c.code[0], ctx)
	runtime.KeepAlive(c)
}

// EnterAt runs the code from offset off with ctx, as Enter runs it from its
// start: to resume code that returned to Go part way through, at the place
// it said to go on from.
func (c *RawCode) EnterAt(off int, ctx unsafe.Pointer) {
	enterRaw(&c.code[off], ctx)
	runtime.KeepAlive(c)
}

// Close gives the memory back to the arena; it is idempotent.
func (c *RawCode) Close() error {
	if c == nil || len(c.code) == 0 {
		return nil
	}
	if err := c.arena.release(c.code); err != nil {
		return err
	}
	if c.batch != nil {
		c.batch.left.codes[c.i] = codePlace{}
	} else {
		c.cleanup.Stop()
	}
	c.code, c.arena = nil, nil
	return nil
}

// enterRaw is enterSSA for code with a context of its maker's own.
//
//go:noescape
func enterRaw(code *byte, ctx unsafe.Pointer)
